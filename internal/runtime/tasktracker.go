package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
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

// TaskTrackerConfig configures a bounded TaskTracker.
type TaskTrackerConfig struct {
	MaxConcurrentTasks int
	RootCtx            context.Context
}

var (
	// ErrTooManyTasks is returned when TaskTracker has reached MaxConcurrentTasks.
	ErrTooManyTasks = errors.New("runtime: task tracker capacity exhausted")
	// ErrTaskTrackerClosed is returned when Go is called after Close has started.
	ErrTaskTrackerClosed = errors.New("runtime: task tracker is closed")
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
		active:        make(map[TaskID]*taskEntry),
		closeDone:     make(chan struct{}),
	}, nil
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
	t.active[id] = &taskEntry{
		info: TaskInfo{
			ID:        id,
			Name:      name,
			Peer:      peer,
			StartedAt: time.Now(),
		},
		cancel: cancel,
	}
	// wg.Add(1) MUST happen under t.mu while !t.closing before spawning goroutine.
	t.wg.Add(1)
	t.mu.Unlock()

	go func() {
		defer t.wg.Done()
		defer func() {
			cancel()
			t.mu.Lock()
			delete(t.active, id)
			t.mu.Unlock()
		}()
		_ = fn(taskCtx)
	}()

	return id, nil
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
