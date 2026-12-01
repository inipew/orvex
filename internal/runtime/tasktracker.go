package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// TaskID uniquely identifies a tracked background task within a TaskTracker.
type TaskID uint64

// TaskInfo is an immutable snapshot of an active background task.
type TaskInfo struct {
	ID        TaskID
	Name      string
	Peer      PeerKey
	StartedAt time.Time
}

// TaskTrackerMetrics exposes low-cardinality atomic outcome counters.
type TaskTrackerMetrics struct {
	TasksSucceeded   atomic.Uint64
	TasksFailed      atomic.Uint64
	TasksPanicked    atomic.Uint64
	TasksCancelled   atomic.Uint64
	CallbackPanicked atomic.Uint64
}

// TaskTrackerConfig configures a bounded TaskTracker.
type TaskTrackerConfig struct {
	MaxConcurrentTasks int
	RootCtx            context.Context
	Logger             *zap.Logger
	// OnTaskDone is invoked synchronously on the task goroutine after metrics
	// and active task tracking are updated, before Close() unblocks. Callbacks
	// must be non-blocking, panic-free (panics are recovered and logged), and
	// MUST NOT call Close() synchronously, which would deadlock waiting for this
	// task goroutine.
	OnTaskDone func(info TaskInfo, duration time.Duration, err error)
}

var (
	// ErrTooManyTasks is returned when TaskTracker has reached MaxConcurrentTasks.
	ErrTooManyTasks = errors.New("runtime: task tracker capacity exhausted")
	// ErrTaskTrackerClosed is returned when Go is called after Close has started.
	ErrTaskTrackerClosed = errors.New("runtime: task tracker is closed")
	// ErrTaskPanicked indicates a background task panicked and was recovered.
	ErrTaskPanicked = errors.New("runtime: background task panicked")
)

type taskEntry struct {
	info   TaskInfo
	cancel context.CancelFunc
}

// TaskTracker manages bounded, observable, cooperatively cancellable
// background tasks. A single mutex guards closing, capacity checks, active
// registration, and wg.Add(1) so Go can never race past Close.
type TaskTracker struct {
	maxConcurrent int
	rootCtx       context.Context
	rootCancel    context.CancelFunc
	logger        *zap.Logger
	onTaskDone    func(info TaskInfo, duration time.Duration, err error)
	metrics       TaskTrackerMetrics

	mu        sync.Mutex
	closing   bool
	nextID    uint64
	active    map[TaskID]*taskEntry
	wg        sync.WaitGroup
	closeDone chan struct{}
	closeOnce sync.Once
}

// NewTaskTracker validates cfg and constructs a bounded TaskTracker.
func NewTaskTracker(cfg TaskTrackerConfig) (*TaskTracker, error) {
	if cfg.MaxConcurrentTasks <= 0 {
		return nil, errors.New("runtime: MaxConcurrentTasks must be > 0")
	}
	parent := cfg.RootCtx
	if parent == nil {
		parent = context.Background()
	}
	rootCtx, rootCancel := context.WithCancel(parent)
	return &TaskTracker{
		maxConcurrent: cfg.MaxConcurrentTasks,
		rootCtx:       rootCtx,
		rootCancel:    rootCancel,
		logger:        cfg.Logger,
		onTaskDone:    cfg.OnTaskDone,
		active:        make(map[TaskID]*taskEntry),
		closeDone:     make(chan struct{}),
	}, nil
}

// Metrics returns the low-cardinality outcome counters for TaskTracker.
func (t *TaskTracker) Metrics() *TaskTrackerMetrics {
	if t == nil {
		return nil
	}
	return &t.metrics
}

// Go registers and launches a bounded background task whose context is derived
// from TaskTracker's root context.
func (t *TaskTracker) Go(name string, peer PeerKey, fn func(ctx context.Context) error) (TaskID, error) {
	if t == nil {
		return 0, ErrTaskTrackerClosed
	}
	if name == "" {
		return 0, errors.New("runtime: task name must not be empty")
	}
	if fn == nil {
		return 0, errors.New("runtime: task function must not be nil")
	}

	t.mu.Lock()
	if t.closing {
		t.mu.Unlock()
		return 0, ErrTaskTrackerClosed
	}
	if len(t.active) >= t.maxConcurrent {
		t.mu.Unlock()
		return 0, ErrTooManyTasks
	}

	t.nextID++
	id := TaskID(t.nextID)
	taskCtx, cancel := context.WithCancel(t.rootCtx)
	info := TaskInfo{
		ID:        id,
		Name:      name,
		Peer:      peer,
		StartedAt: time.Now(),
	}
	t.active[id] = &taskEntry{
		info:   info,
		cancel: cancel,
	}
	// wg.Add(1) MUST happen under t.mu while !t.closing before spawning goroutine.
	t.wg.Add(1)
	t.mu.Unlock()

	go func() {
		defer t.wg.Done()
		var err error
		var panicked bool
		defer func() {
			if rec := recover(); rec != nil {
				panicked = true
				err = fmt.Errorf("%w: %v", ErrTaskPanicked, rec)
				t.metrics.TasksPanicked.Add(1)
				if t.logger != nil {
					t.logger.Error("background task panic recovered",
						zap.String("task", info.Name),
						zap.Uint8("peer_kind", uint8(info.Peer.Kind)),
						zap.Stack("stack"),
					)
				}
			}
			cancel()
			t.mu.Lock()
			delete(t.active, id)
			t.mu.Unlock()

			duration := time.Since(info.StartedAt)
			if !panicked {
				switch {
				case err == nil:
					t.metrics.TasksSucceeded.Add(1)
				case errors.Is(err, context.Canceled):
					t.metrics.TasksCancelled.Add(1)
				default:
					t.metrics.TasksFailed.Add(1)
					if t.logger != nil {
						t.logger.Warn("background task failed",
							zap.String("task", info.Name),
							zap.Uint8("peer_kind", uint8(info.Peer.Kind)),
							zap.Error(err),
						)
					}
				}
			}
			if t.onTaskDone != nil {
				t.invokeOnTaskDone(info, duration, err)
			}
		}()

		err = fn(taskCtx)
	}()

	return id, nil
}

func (t *TaskTracker) invokeOnTaskDone(info TaskInfo, duration time.Duration, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			t.metrics.CallbackPanicked.Add(1)
			if t.logger != nil {
				t.logger.Error("background task OnTaskDone callback panic recovered",
					zap.String("task", info.Name),
					zap.Uint8("peer_kind", uint8(info.Peer.Kind)),
					zap.Stack("stack"),
				)
			}
		}
	}()
	t.onTaskDone(info, duration, err)
}

// Cancel cancels an active task by TaskID, returning true if it was active.
func (t *TaskTracker) Cancel(id TaskID) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	entry, ok := t.active[id]
	var cancel context.CancelFunc
	if ok {
		cancel = entry.cancel
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// ActiveCount returns the number of currently active tracked tasks.
func (t *TaskTracker) ActiveCount() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active)
}

// Snapshot returns a sorted copy of currently active task metadata.
func (t *TaskTracker) Snapshot() []TaskInfo {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	out := make([]TaskInfo, 0, len(t.active))
	for _, entry := range t.active {
		out = append(out, entry.info)
	}
	t.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// Close rejects new tasks, cancels all active task contexts, and waits
// cooperatively for active tasks to exit bounded by ctx.
func (t *TaskTracker) Close(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("runtime: ctx must not be nil")
	}

	t.mu.Lock()
	firstClose := !t.closing
	var cancels []context.CancelFunc
	if firstClose {
		t.closing = true
		cancels = make([]context.CancelFunc, 0, len(t.active))
		for _, entry := range t.active {
			cancels = append(cancels, entry.cancel)
		}
	}
	closeDone := t.closeDone
	t.mu.Unlock()

	if firstClose {
		t.rootCancel()
		for _, cancel := range cancels {
			cancel()
		}
		go func() {
			t.wg.Wait()
			t.closeOnce.Do(func() { close(closeDone) })
		}()
	}

	select {
	case <-closeDone:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %d active task(s) remaining: %w", ErrShutdownTimeout, t.ActiveCount(), ctx.Err())
	}
}
