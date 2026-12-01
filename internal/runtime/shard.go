package runtime

import (
	"context"
	"sync"
	"time"
)

type queuedClassA struct {
	ackCtx context.Context
	work   WorkItem
	done   chan error
}

// shard owns a single worker goroutine and two bounded FIFO lanes (classALane
// and classBLane) sharing one total capacity Q >= 4.
type shard struct {
	id        int
	capacity  int
	classBMax int

	mu           sync.Mutex
	cond         *sync.Cond
	closing      bool
	classALane   []*queuedClassA
	classBLane   []WorkItem
	totalQueued  int
	classBQueued int
}

func newShard(id, capacity int) *shard {
	s := &shard{
		id:        id,
		capacity:  capacity,
		classBMax: (capacity * 3) / 4, // floor(0.75 * Q); with Q >= 4, classBMax >= 3 and headroom >= 1.
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *shard) admitClassB(item WorkItem, metrics *DispatcherMetrics) bool {
	s.mu.Lock()
	if s.closing || s.classBQueued >= s.classBMax || s.totalQueued >= s.capacity {
		s.mu.Unlock()
		metrics.ClassBShed.Add(1)
		return false
	}
	s.classBLane = append(s.classBLane, item)
	s.classBQueued++
	s.totalQueued++
	s.cond.Signal()
	s.mu.Unlock()
	metrics.ClassBAdmitted.Add(1)
	return true
}

func (s *shard) admitClassA(ackCtx context.Context, item WorkItem, metrics *DispatcherMetrics) (chan error, error) {
	if err := ackCtx.Err(); err != nil {
		metrics.ClassAAdmissionTimeout.Add(1)
		return nil, err
	}

	// Register zero-goroutine cancellation wakeup so blocked admission unblocks
	// immediately when ackCtx expires or is cancelled.
	stopWatch := context.AfterFunc(ackCtx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stopWatch()

	s.mu.Lock()
	for !s.closing && s.totalQueued >= s.capacity && ackCtx.Err() == nil {
		s.cond.Wait()
	}
	if s.closing {
		s.mu.Unlock()
		return nil, ErrDispatcherClosed
	}
	if err := ackCtx.Err(); err != nil {
		s.mu.Unlock()
		metrics.ClassAAdmissionTimeout.Add(1)
		return nil, err
	}

	done := make(chan error, 1)
	s.classALane = append(s.classALane, &queuedClassA{
		ackCtx: ackCtx,
		work:   item,
		done:   done,
	})
	s.totalQueued++
	s.cond.Signal()
	s.mu.Unlock()
	metrics.ClassAAdmitted.Add(1)
	return done, nil
}

func (s *shard) close() {
	s.mu.Lock()
	s.closing = true
	// Discard queued Class B and release reservations.
	if len(s.classBLane) > 0 {
		s.totalQueued -= len(s.classBLane)
		s.classBQueued -= len(s.classBLane)
		s.classBLane = nil
	}
	// Fail queued Class A items and release reservations.
	pendingA := s.classALane
	if len(pendingA) > 0 {
		s.totalQueued -= len(pendingA)
		s.classALane = nil
	}
	s.cond.Broadcast()
	s.mu.Unlock()

	for _, item := range pendingA {
		item.done <- ErrDispatcherClosed
	}
}

func (s *shard) depths() (classA, classB int) {
	s.mu.Lock()
	classA = len(s.classALane)
	classB = len(s.classBLane)
	s.mu.Unlock()
	return classA, classB
}

func (s *shard) runWorker(
	workerCtx context.Context,
	wg *sync.WaitGroup,
	classAHandler func(context.Context, WorkItem) error,
	metrics *DispatcherMetrics,
	onClassB func(WorkItem),
) {
	defer wg.Done()

	for {
		s.mu.Lock()
		for !s.closing && len(s.classALane) == 0 && len(s.classBLane) == 0 {
			s.cond.Wait()
		}
		if s.closing {
			s.mu.Unlock()
			return
		}

		// Strict priority dequeue: always drain classALane before classBLane.
		if len(s.classALane) > 0 {
			item := s.classALane[0]
			s.classALane[0] = nil
			s.classALane = s.classALane[1:]
			s.totalQueued--
			s.cond.Signal()
			s.mu.Unlock()

			s.executeClassA(workerCtx, item, classAHandler, metrics)
			continue
		}

		itemB := s.classBLane[0]
		s.classBLane[0] = WorkItem{}
		s.classBLane = s.classBLane[1:]
		s.classBQueued--
		s.totalQueued--
		s.cond.Signal()
		s.mu.Unlock()

		// Dispatcher-owned, allowlisted local-only Class B bookkeeping.
		onClassB(itemB)
	}
}

func (s *shard) executeClassA(
	workerCtx context.Context,
	item *queuedClassA,
	handler func(context.Context, WorkItem) error,
	metrics *DispatcherMetrics,
) {
	// Pre-execution expiration guard: never start handler if ackCtx already expired.
	if err := item.ackCtx.Err(); err != nil {
		metrics.ClassAQueueExpired.Add(1)
		metrics.ClassAFailed.Add(1)
		item.done <- err
		return
	}

	// Combine workerCtx cancellation with item.ackCtx deadline without leaking goroutines.
	start := time.Now()
	execCtx, cancel := context.WithCancel(item.ackCtx)
	stopWorkerLink := context.AfterFunc(workerCtx, cancel)
	err := handler(execCtx, item.work)
	stopWorkerLink()
	cancel()
	metrics.ClassADurationNanos.Add(uint64(time.Since(start).Nanoseconds()))

	// Even if handler ignored cancellation and returned nil, never acknowledge
	// success after ackCtx expired or workerCtx was cancelled.
	if ctxErr := item.ackCtx.Err(); ctxErr != nil {
		metrics.ClassAFailed.Add(1)
		metrics.ClassAHandlerTimeout.Add(1)
		item.done <- ctxErr
		return
	}
	if workerCtx.Err() != nil {
		metrics.ClassAFailed.Add(1)
		item.done <- ErrDispatcherClosed
		return
	}

	if err == nil {
		item.done <- nil
		return
	}

	metrics.ClassAFailed.Add(1)
	metrics.ClassAHandlerError.Add(1)
	item.done <- err
}
