package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

const (
	defaultNumShards          = 8
	maxNumShards              = 64
	defaultShardQueueCapacity = 16
	minShardQueueCapacity     = 4
	maxShardQueueCapacity     = 1024
	defaultClassAAckDeadline  = 10 * time.Second
)

var (
	// ErrDispatcherClosed is returned when Handle is called while Dispatcher is not accepting or closing.
	ErrDispatcherClosed = errors.New("runtime: dispatcher is closed or not accepting")
	// ErrShutdownTimeout is returned when Close(ctx) expires before all shard workers exit.
	ErrShutdownTimeout = errors.New("runtime: timed out waiting for workers to exit")
	// ErrUnknownUpdatesEnvelope is returned when an unrecognized tg.UpdatesClass envelope arrives.
	ErrUnknownUpdatesEnvelope = errors.New("runtime: unknown updates envelope type")
	// ErrUnknownInnerUpdate is returned when an envelope contains an unrecognized inner tg.UpdateClass.
	ErrUnknownInnerUpdate = errors.New("runtime: unknown inner update type")
)

// DispatcherMetrics exposes low-cardinality atomic counters for Dispatcher observability.
type DispatcherMetrics struct {
	ClassAAdmitted            atomic.Uint64
	ClassAFailed              atomic.Uint64
	ClassAAdmissionTimeout    atomic.Uint64
	ClassAQueueExpired        atomic.Uint64
	ClassAHandlerTimeout      atomic.Uint64
	ClassAHandlerError        atomic.Uint64
	ClassADurationNanos       atomic.Uint64
	ClassBAdmitted            atomic.Uint64
	ClassBShed                atomic.Uint64
	ClassBProcessed           atomic.Uint64
	ClassBUnknownShed         atomic.Uint64
	UnexpectedUpdatesTooLong  atomic.Uint64
	UnexpectedEnvelope        atomic.Uint64
	UnknownInnerUpdates       atomic.Uint64
	LastShutdownDurationNanos atomic.Uint64
}

// DispatcherConfig configures the sharded dual-lane Dispatcher.
type DispatcherConfig struct {
	NumShards          int
	ShardQueueCapacity int
	ClassAAckDeadline  time.Duration
	// ClassAHandler executes Class A work items. Because Phase 2 provides
	// at-least-once delivery (partial batch admission failures return an error
	// to halt checkpoint advancement after earlier items may have been admitted),
	// handlers with external side effects must be idempotent across redelivery.
	ClassAHandler func(context.Context, WorkItem) error
	Logger        *zap.Logger
	// OnReadyChange is invoked outside Dispatcher locks on Start/Close transitions
	// with a strictly monotonic transition revision. Receivers must reject
	// publications with rev <= lastReceivedRev so stale Start(true) callbacks
	// delayed past Close(false) cannot restore readiness.
	OnReadyChange func(rev uint64, accepting bool)
}

// Dispatcher routes Telegram updates across bounded dual-lane shards.
type Dispatcher struct {
	cfg     DispatcherConfig
	shards  []*shard
	metrics DispatcherMetrics

	mu        sync.Mutex
	started   bool
	accepting bool
	closed    bool
	readyRev  uint64
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeDone chan struct{}
	closeOnce sync.Once
}

// NewDispatcher validates cfg and constructs a bounded sharded Dispatcher.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	if cfg.ClassAHandler == nil {
		return nil, errors.New("runtime: ClassAHandler must not be nil")
	}
	if cfg.NumShards <= 0 {
		cfg.NumShards = defaultNumShards
	}
	if cfg.NumShards > maxNumShards {
		return nil, fmt.Errorf("runtime: NumShards must be <= %d, got %d", maxNumShards, cfg.NumShards)
	}
	if cfg.ShardQueueCapacity == 0 {
		cfg.ShardQueueCapacity = defaultShardQueueCapacity
	}
	if cfg.ShardQueueCapacity < minShardQueueCapacity || cfg.ShardQueueCapacity > maxShardQueueCapacity {
		return nil, fmt.Errorf("runtime: ShardQueueCapacity must be in [%d, %d], got %d", minShardQueueCapacity, maxShardQueueCapacity, cfg.ShardQueueCapacity)
	}
	if cfg.ClassAAckDeadline <= 0 {
		cfg.ClassAAckDeadline = defaultClassAAckDeadline
	}

	shards := make([]*shard, cfg.NumShards)
	for i := range shards {
		shards[i] = newShard(i, cfg.ShardQueueCapacity)
	}

	return &Dispatcher{
		cfg:       cfg,
		shards:    shards,
		closeDone: make(chan struct{}),
	}, nil
}

func (d *Dispatcher) publishReadiness(rev uint64, accepting bool) {
	if d.cfg.OnReadyChange == nil {
		return
	}
	if !accepting {
		d.cfg.OnReadyChange(rev, false)
		return
	}

	// Check under d.mu before invoking callback: if Close already won the
	// lifecycle transition, suppress OnReadyChange(true) completely.
	d.mu.Lock()
	active := !d.closed && d.accepting && d.readyRev == rev
	d.mu.Unlock()
	if !active {
		return
	}

	// Invoke callback with NO Dispatcher mutex held (re-entrant safe).
	// Receiver enforces rev monotonicity so even a delayed Start(rev, true)
	// cannot overwrite a newer Close(rev', false).
	d.cfg.OnReadyChange(rev, true)
}

// Start spawns the fixed NumShards worker goroutines and sets DispatcherAccepting = true.
func (d *Dispatcher) Start() error {
	if d == nil {
		return errors.New("runtime: dispatcher is nil")
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDispatcherClosed
	}
	if d.started {
		d.mu.Unlock()
		return errors.New("runtime: dispatcher already started")
	}

	workerCtx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.started = true
	d.accepting = true
	d.readyRev++
	startRev := d.readyRev
	for _, s := range d.shards {
		d.wg.Add(1)
		go s.runWorker(workerCtx, &d.wg, d.cfg.ClassAHandler, &d.metrics, d.processClassBLocal)
	}
	d.mu.Unlock()

	d.publishReadiness(startRev, true)
	return nil
}

// IsAccepting reports whether Dispatcher is currently accepting updates.
func (d *Dispatcher) IsAccepting() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.accepting
}

// Metrics returns a pointer to Dispatcher's low-cardinality atomic counters.
func (d *Dispatcher) Metrics() *DispatcherMetrics {
	if d == nil {
		return nil
	}
	return &d.metrics
}

// QueueDepths returns total queued Class A and Class B items across all shards.
func (d *Dispatcher) QueueDepths() (classA, classB int) {
	if d == nil {
		return 0, 0
	}
	for _, s := range d.shards {
		a, b := s.depths()
		classA += a
		classB += b
	}
	return classA, classB
}

// processClassBLocal is the dispatcher-owned, allowlisted local-only Class B
// handler (no tg.Client, DB, TaskTracker, service container, or context.Context).
func (d *Dispatcher) processClassBLocal(item WorkItem) {
	switch item.Update.(type) {
	case *tg.UpdateUserTyping,
		*tg.UpdateChatUserTyping,
		*tg.UpdateChannelUserTyping,
		*tg.UpdateReadHistoryInbox,
		*tg.UpdateReadHistoryOutbox,
		*tg.UpdateReadChannelInbox,
		*tg.UpdateReadChannelOutbox,
		*tg.UpdateReadMessagesContents,
		*tg.UpdateUserStatus:
		d.metrics.ClassBProcessed.Add(1)
	default:
		d.metrics.ClassBUnknownShed.Add(1)
	}
}

// Handle unpacks u, classifies each update, and dispatches Class A (bounded
// synchronous ack under one shared ClassAAckDeadline) and Class B (non-blocking shed-only).
// Unrecognized inner updates (ClassUnknown) are counted in UnknownInnerUpdates,
// debug-logged by type name, and skipped safely without invoking ClassAHandler or
// admitting Class B items so valid MTProto updates not yet modeled by ORVEX do
// not halt updates.Manager.
//
// Delivery semantics: if a multi-item batch fails Class A admission partway
// through, Handle returns an error (fail-closed acknowledgment) so gotd halts
// checkpoint advancement; earlier admitted items may still execute, so
// ClassAHandler must be idempotent across redelivery.
func (d *Dispatcher) Handle(ctx context.Context, u tg.UpdatesClass) error {
	if d == nil {
		return ErrDispatcherClosed
	}
	if ctx == nil {
		return errors.New("runtime: ctx must not be nil")
	}

	d.mu.Lock()
	accepting := d.accepting && !d.closed
	d.mu.Unlock()
	if !accepting {
		return ErrDispatcherClosed
	}

	// Start the single shared ClassAAckDeadline BEFORE unpacking/classification
	// so the entire Handle() call is bounded by ClassAAckDeadline.
	ackCtx, cancel := context.WithTimeout(ctx, d.cfg.ClassAAckDeadline)
	defer cancel()

	isTooLong, unknown, items := UnpackEnvelope(u)
	if unknown {
		d.metrics.UnexpectedEnvelope.Add(1)
		return fmt.Errorf("%w: %T", ErrUnknownUpdatesEnvelope, u)
	}
	if isTooLong {
		// Control/recovery signal: never route tg.UpdatesTooLong to Class B shedding.
		d.metrics.UnexpectedUpdatesTooLong.Add(1)
		if d.cfg.Logger != nil {
			d.cfg.Logger.Warn("unexpected UpdatesTooLong reached Dispatcher.Handle", zap.String("signal", "updates_too_long"))
		}
		return nil
	}
	if len(items) == 0 {
		return nil
	}

	var unknownCount uint64
	hasClassA := false
	hasClassB := false
	for _, item := range items {
		switch item.Class {
		case ClassA:
			hasClassA = true
		case ClassB:
			hasClassB = true
		case ClassUnknown:
			unknownCount++
			if d.cfg.Logger != nil {
				d.cfg.Logger.Debug("ignoring unhandled inner update type", zap.String("update_type", fmt.Sprintf("%T", item.Update)))
			}
		}
	}
	if unknownCount > 0 {
		d.metrics.UnknownInnerUpdates.Add(unknownCount)
	}
	if !hasClassA && !hasClassB {
		return nil
	}

	// Pure Class B batch (with any unhandled ClassUnknown skipped): non-blocking
	// shed-only admission, return nil immediately.
	if !hasClassA {
		for _, item := range items {
			if item.Class != ClassB {
				continue
			}
			s := d.shards[item.Peer.ShardIndex(len(d.shards))]
			_ = s.admitClassB(item, &d.metrics)
		}
		return nil
	}

	// Partial admission failure (e.g. item k+1 fails after items 1..k were
	// admitted) immediately returns a non-nil error so gotd StopOnApplyError
	// halts checkpoint advancement for the batch.
	waitChans := make([]chan error, 0, len(items))
	for _, item := range items {
		if item.Class == ClassUnknown {
			continue
		}
		s := d.shards[item.Peer.ShardIndex(len(d.shards))]
		if item.Class == ClassB {
			_ = s.admitClassB(item, &d.metrics)
			continue
		}
		ch, err := s.admitClassA(ackCtx, item, &d.metrics)
		if err != nil {
			return err
		}
		waitChans = append(waitChans, ch)
	}

	var firstErr error
	for _, ch := range waitChans {
		select {
		case <-ackCtx.Done():
			if firstErr == nil {
				firstErr = ackCtx.Err()
			}
			return firstErr
		case err := <-ch:
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	// Final deadline check ensures Handle never returns nil if ackCtx expired
	// concurrently with handler completion.
	if err := ackCtx.Err(); err != nil {
		if firstErr != nil {
			return firstErr
		}
		return err
	}
	return firstErr
}

// Close stops admission, cancels worker contexts, drains/fails queued items,
// and joins all shard workers bounded by ctx. Concurrent or retried Close calls
// wait on the same completion signal and only return nil once all workers exit.
func (d *Dispatcher) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("runtime: ctx must not be nil")
	}

	d.mu.Lock()
	firstClose := !d.closed
	var cancel context.CancelFunc
	var started bool
	var closeRev uint64
	if firstClose {
		d.closed = true
		d.accepting = false
		d.readyRev++
		closeRev = d.readyRev
		cancel = d.cancel
		started = d.started
	}
	closeDone := d.closeDone
	d.mu.Unlock()

	if firstClose {
		d.publishReadiness(closeRev, false)
		if cancel != nil {
			cancel()
		}
		for _, s := range d.shards {
			s.close()
		}
		if !started {
			d.closeOnce.Do(func() { close(closeDone) })
		} else {
			go func() {
				d.wg.Wait()
				d.closeOnce.Do(func() { close(closeDone) })
			}()
		}
	}

	start := time.Now()
	select {
	case <-closeDone:
		d.metrics.LastShutdownDurationNanos.Store(uint64(time.Since(start).Nanoseconds()))
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
	}
}
