package tgadapter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/inipew/orvex/internal/store/updatestore"
)

const (
	defaultMaxChannelDiffConcurrency = 4
	defaultBootstrapTimeout          = 15 * time.Second
)

// LifecycleState represents the observable lifecycle state of Runner.
type LifecycleState string

const (
	// StateStopped indicates no updates.Manager.Run execution is active.
	StateStopped LifecycleState = "stopped"
	// StateStarting indicates Manager.Run has been entered and is executing pre-OnStart setup.
	StateStarting LifecycleState = "starting"
	// StateInitialized indicates gotd's OnStart callback has been reached for the active generation.
	// It does not claim gotd's internal state.Run select loop has already entered execution.
	StateInitialized LifecycleState = "initialized"
	// StateStopping indicates shutdown/cancellation has been requested and Runner is waiting for Run to return.
	StateStopping LifecycleState = "stopping"
)

var (
	// ErrRunnerBusy is returned when a lifecycle start/restart is attempted while another
	// incompatible lifecycle state or restart operation is already active.
	ErrRunnerBusy = errors.New("tgadapter: runner is busy or not stopped")
	// ErrShutdownTimeout is returned when StopUpdates or RestartUpdates times out waiting
	// for the active updates.Manager.Run call to exit.
	ErrShutdownTimeout = errors.New("tgadapter: timed out waiting for updates manager shutdown")
)

type updatesRunFunc func(ctx context.Context, mgr *updates.Manager, api updates.API, userID int64, opt updates.AuthOptions) error

// BootstrapStore inspects and atomically commits initial Telegram update
// baselines before updates.Manager.Run is allowed to start.
type BootstrapStore interface {
	InspectBootstrapState(ctx context.Context, userID int64) (updatestore.BootstrapAssessment, error)
	CommitInitialBaseline(ctx context.Context, userID int64, st updates.State, nowUnix int64) error
}

// RunnerConfig configures the thin gotd/td lifecycle adapter.
type RunnerConfig struct {
	AppID            int
	AppHash          string
	SessionStorage   session.Storage
	PeerStorage      peers.Storage
	PeerCache        peers.Cache
	UpdateStorage    updates.StateStorage
	BootstrapStore   BootstrapStore
	BootstrapTimeout time.Duration
	UpdateHandler    telegram.UpdateHandler
	FloodWait        *FloodWaitMW
	Authenticator    auth.UserAuthenticator
	ClientOptions    telegram.Options
	MaxChannelDiffs  int
}

// Runner owns the narrow lifecycle integration between ORVEX and gotd/td's
// telegram.Client, updates.Manager, and peers.Manager.
type Runner struct {
	cfg             RunnerConfig
	client          *telegram.Client
	peers           *peers.Manager
	maxChannelDiffs int
	runMgr          updatesRunFunc

	// mu protects all lifecycle state transitions, readiness flags, generation
	// counters, and active manager publication. mu is never held across
	// updates.Manager.Run or while waiting for activeDone.
	mu                  sync.Mutex
	state               LifecycleState
	dispatcherAccepting bool
	activeGen           uint64
	nextGen             uint64
	activeMgr           *updates.Manager
	initialMgrUsed      bool
	activeCancel        context.CancelFunc
	activeDone          chan struct{}
	restartInProgress   bool
	restartDone         chan struct{}
	stopRequested       bool
}

// NewRunner validates cfg and constructs the gotd Client and initial updates.Manager
// with BeforeRunDrop and StopOnApplyError: true.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.AppID <= 0 {
		return nil, errors.New("tgadapter: AppID must be > 0")
	}
	if cfg.AppHash == "" {
		return nil, errors.New("tgadapter: AppHash must not be empty")
	}
	if cfg.SessionStorage == nil {
		return nil, errors.New("tgadapter: SessionStorage must not be nil")
	}
	if cfg.PeerStorage == nil {
		return nil, errors.New("tgadapter: PeerStorage must not be nil")
	}
	if cfg.PeerCache == nil {
		return nil, errors.New("tgadapter: PeerCache must not be nil (bounded cache required)")
	}
	if cfg.UpdateStorage == nil {
		return nil, errors.New("tgadapter: UpdateStorage must not be nil")
	}
	if cfg.UpdateHandler == nil {
		return nil, errors.New("tgadapter: UpdateHandler must not be nil")
	}

	maxChDiff := cfg.MaxChannelDiffs
	if maxChDiff <= 0 {
		maxChDiff = defaultMaxChannelDiffConcurrency
	}

	r := &Runner{
		cfg:             cfg,
		maxChannelDiffs: maxChDiff,
		state:           StateStopped,
		runMgr: func(ctx context.Context, mgr *updates.Manager, api updates.API, userID int64, opt updates.AuthOptions) error {
			return mgr.Run(ctx, api, userID, opt)
		},
	}

	opts := cfg.ClientOptions
	opts.SessionStorage = cfg.SessionStorage
	if cfg.FloodWait != nil {
		opts.Middlewares = append([]telegram.Middleware{cfg.FloodWait}, opts.Middlewares...)
	}
	opts.UpdateHandler = telegram.UpdateHandlerFunc(r.dispatchIncoming)

	r.client = telegram.NewClient(cfg.AppID, cfg.AppHash, opts)

	peersMgr := peers.Options{
		Storage: cfg.PeerStorage,
		Cache:   cfg.PeerCache,
	}.Build(r.client.API())
	r.peers = peersMgr

	r.activeMgr = updates.New(NewUpdatesConfig(cfg.UpdateHandler, cfg.UpdateStorage, peersMgr, maxChDiff))

	return r, nil
}

// NewUpdatesConfig builds the approved gotd updates.Config with BeforeRunDrop
// and StopOnApplyError: true.
func NewUpdatesConfig(
	handler telegram.UpdateHandler,
	storage updates.StateStorage,
	peersMgr *peers.Manager,
	maxChannelDiffs int,
) updates.Config {
	if maxChannelDiffs <= 0 {
		maxChannelDiffs = defaultMaxChannelDiffConcurrency
	}
	cfg := updates.Config{
		Handler:                         handler,
		Storage:                         storage,
		BeforeRun:                       updates.BeforeRunDrop,
		StopOnApplyError:                true,
		MaxChannelDifferenceConcurrency: maxChannelDiffs,
	}
	if peersMgr != nil {
		cfg.AccessHasher = peersMgr
		cfg.UserAccessHasher = peersMgr
	}
	return cfg
}

// State returns the current observable Runner lifecycle state.
func (r *Runner) State() LifecycleState {
	if r == nil {
		return StateStopped
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Generation returns the active published updates.Manager generation.
func (r *Runner) Generation() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeGen
}

// SetDispatcherAccepting sets the Dispatcher readiness half of the combined
// incoming-update gate (runnerState == initialized && dispatcherAccepting).
func (r *Runner) SetDispatcherAccepting(accepting bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.dispatcherAccepting = accepting
	r.mu.Unlock()
}

// IsReady reports whether both Runner (StateInitialized) and Dispatcher
// (dispatcherAccepting) are ready to accept incoming updates.
func (r *Runner) IsReady() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state == StateInitialized && r.dispatcherAccepting
}

func (r *Runner) dispatchIncoming(ctx context.Context, u tg.UpdatesClass) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	ready := r.state == StateInitialized && r.dispatcherAccepting
	mgr := r.activeMgr
	r.mu.Unlock()

	if !ready || mgr == nil {
		// Drop updates arriving while stopped, starting, stopping, or before
		// Dispatcher readiness, preserving BeforeRunDrop semantics.
		return nil
	}
	return mgr.Handle(ctx, u)
}

// UpdatesManager returns a race-safe snapshot of the current updates.Manager.
func (r *Runner) UpdatesManager() *updates.Manager {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeMgr
}

// Client returns the underlying gotd telegram.Client.
func (r *Runner) Client() *telegram.Client {
	if r == nil {
		return nil
	}
	return r.client
}

// PeersManager returns the gotd peers.Manager owned by this Runner.
func (r *Runner) PeersManager() *peers.Manager {
	if r == nil {
		return nil
	}
	return r.peers
}

// Run starts the gotd Client, ensures authorization, and runs updates.Manager
// with Forget: false until ctx is canceled or an error occurs.
func (r *Runner) Run(ctx context.Context) error {
	if r == nil || r.client == nil {
		return errors.New("tgadapter: runner is not initialized")
	}

	return r.client.Run(ctx, func(ctx context.Context) error {
		if r.cfg.Authenticator != nil {
			flow := auth.NewFlow(r.cfg.Authenticator, auth.SendCodeOptions{})
			if err := r.client.Auth().IfNecessary(ctx, flow); err != nil {
				return fmt.Errorf("tgadapter: auth flow: %w", err)
			}
		} else {
			status, err := r.client.Auth().Status(ctx)
			if err != nil {
				return fmt.Errorf("tgadapter: auth status: %w", err)
			}
			if !status.Authorized {
				return errors.New("tgadapter: session is not authorized and no Authenticator was provided")
			}
		}

		self, err := r.client.Self(ctx)
		if err != nil {
			return fmt.Errorf("tgadapter: fetch self: %w", err)
		}

		return r.StartUpdatesWithBootstrap(ctx, r.client.API(), self.ID, self.Bot, nil)
	})
}

// PrepareBootstrap enforces ORVEX's fail-closed bootstrap gate before
// updates.Manager.Run can execute, preventing gotd's loadState from silently
// calling UpdatesGetState on a missing or corrupt local checkpoint.
func (r *Runner) PrepareBootstrap(ctx context.Context, api updates.API, userID int64) (updatestore.BootstrapAssessment, error) {
	if r == nil {
		return updatestore.BootstrapAssessment{}, errors.New("tgadapter: runner is nil")
	}
	if ctx == nil {
		return updatestore.BootstrapAssessment{}, errors.New("tgadapter: ctx must not be nil")
	}
	if api == nil {
		return updatestore.BootstrapAssessment{}, errors.New("tgadapter: api must not be nil")
	}
	if userID <= 0 {
		return updatestore.BootstrapAssessment{}, errors.New("tgadapter: userID must be > 0")
	}
	if r.cfg.BootstrapStore == nil {
		return updatestore.BootstrapAssessment{}, errors.New("tgadapter: BootstrapStore must not be nil")
	}

	assessment, err := r.cfg.BootstrapStore.InspectBootstrapState(ctx, userID)
	if err != nil {
		return updatestore.BootstrapAssessment{}, err
	}

	switch assessment.Status {
	case updatestore.BootstrapExisting:
		return assessment, nil
	case updatestore.BootstrapFresh:
		timeout := r.cfg.BootstrapTimeout
		if timeout <= 0 {
			timeout = defaultBootstrapTimeout
		}
		bootCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		tgState, err := api.UpdatesGetState(bootCtx)
		if err != nil {
			return updatestore.BootstrapAssessment{}, fmt.Errorf("tgadapter: fetch initial updates state: %w", err)
		}
		if tgState == nil {
			return updatestore.BootstrapAssessment{}, errors.New("tgadapter: received nil initial updates state")
		}

		initial := updates.State{
			Pts:  tgState.Pts,
			Qts:  tgState.Qts,
			Date: tgState.Date,
			Seq:  tgState.Seq,
		}
		if err := r.cfg.BootstrapStore.CommitInitialBaseline(ctx, userID, initial, time.Now().Unix()); err != nil {
			return updatestore.BootstrapAssessment{}, err
		}
		return updatestore.BootstrapAssessment{
			Status: updatestore.BootstrapExisting,
			State:  initial,
		}, nil
	default:
		return updatestore.BootstrapAssessment{}, fmt.Errorf("tgadapter: unsupported bootstrap status %d", assessment.Status)
	}
}

// StartUpdatesWithBootstrap executes PrepareBootstrap and only starts the
// owned updates.Manager if local checkpoint state is verified or atomically
// initialized.
func (r *Runner) StartUpdatesWithBootstrap(
	ctx context.Context,
	api updates.API,
	userID int64,
	isBot bool,
	onStart func(context.Context),
) error {
	if _, err := r.PrepareBootstrap(ctx, api, userID); err != nil {
		return err
	}
	return r.StartUpdates(ctx, api, userID, isBot, onStart)
}

// StartUpdates transitions Runner from stopped -> starting -> initialized (at OnStart)
// and runs an owned updates.Manager with Forget: false. Concurrent StartUpdates calls
// are rejected deterministically with ErrRunnerBusy.
func (r *Runner) StartUpdates(
	ctx context.Context,
	api updates.API,
	userID int64,
	isBot bool,
	onStart func(context.Context),
) error {
	if err := r.validateUpdatesDeps(ctx, api); err != nil {
		return err
	}

	r.mu.Lock()
	if r.state != StateStopped || r.restartInProgress || r.stopRequested {
		r.mu.Unlock()
		return ErrRunnerBusy
	}
	mgr := r.prepareCandidateManagerLocked()
	runCtx, cancel, candGen, done := r.enterStartingLocked(ctx)
	r.mu.Unlock()

	return r.executeManagerRun(runCtx, cancel, mgr, candGen, done, api, userID, isBot, onStart)
}

// StopUpdates transitions an active Runner to stopping (immediately making IsReady
// false), cancels the active updates.Manager context, coordinates with any
// in-flight RestartUpdates so no replacement manager starts after stop is
// requested, and waits for Run (and any in-flight restart) to return bounded by ctx.
func (r *Runner) StopUpdates(ctx context.Context) error {
	if r == nil {
		return errors.New("tgadapter: runner is nil")
	}
	if ctx == nil {
		return errors.New("tgadapter: ctx must not be nil")
	}

	// Linearization & channel-ownership invariants:
	// - activeDone is created by enterStartingLocked and closed exactly once by
	//   executeManagerRun's defer after clearing activeCancel/activeDone/activeMgr.
	// - restartDone is created by RestartUpdates and closed exactly once by
	//   RestartUpdates's defer after clearing restartInProgress/restartDone.
	// - stopRequested is set only by StopUpdates and cleared ONLY by a
	//   successfully completed StopUpdates after observing state == StateStopped
	//   and !restartInProgress. RestartUpdates never clears stopRequested.
	r.mu.Lock()
	if r.state == StateStopped && !r.restartInProgress {
		r.stopRequested = false
		r.mu.Unlock()
		return nil
	}
	r.stopRequested = true
	if r.state == StateStarting || r.state == StateInitialized {
		r.state = StateStopping
	}
	cancel := r.activeCancel
	done := r.activeDone
	restartDone := r.restartDone
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
		}
	}
	if restartDone != nil {
		select {
		case <-restartDone:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
		}
	}

	r.mu.Lock()
	// Clear stopRequested only after both active manager and any in-flight
	// restart have completed. If another stop or operation raced, do not clear.
	if r.state == StateStopped && !r.restartInProgress {
		r.stopRequested = false
	}
	r.mu.Unlock()
	return nil
}

// RestartUpdates stops and joins any active updates.Manager, constructs a fresh
// updates.Manager using the Runner's persistent UpdateStorage, PeersManager,
// UpdateHandler, and MaxChannelDiffs, and runs it with BeforeRunDrop,
// StopOnApplyError: true, and Forget: false. Overlapping RestartUpdates calls
// are rejected with ErrRunnerBusy for the entire duration of the restart.
func (r *Runner) RestartUpdates(
	ctx context.Context,
	api updates.API,
	userID int64,
	isBot bool,
	onStart func(context.Context),
) error {
	if err := r.validateUpdatesDeps(ctx, api); err != nil {
		return err
	}

	r.mu.Lock()
	if r.restartInProgress || r.stopRequested {
		r.mu.Unlock()
		return ErrRunnerBusy
	}
	r.restartInProgress = true
	restartDone := make(chan struct{})
	r.restartDone = restartDone

	var cancel context.CancelFunc
	var done chan struct{}
	if r.state != StateStopped {
		if r.state == StateStarting || r.state == StateInitialized {
			r.state = StateStopping
		}
		cancel = r.activeCancel
		done = r.activeDone
	}
	r.mu.Unlock()

	defer r.finishRestart(restartDone)

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
		}
	}

	r.mu.Lock()
	if r.stopRequested {
		r.mu.Unlock()
		return fmt.Errorf("%w: stop requested during restart", ErrRunnerBusy)
	}
	if r.state != StateStopped {
		r.mu.Unlock()
		return ErrRunnerBusy
	}
	mgr := r.prepareCandidateManagerLocked()
	runCtx, cancel, candGen, newDone := r.enterStartingLocked(ctx)
	r.mu.Unlock()

	return r.executeManagerRun(runCtx, cancel, mgr, candGen, newDone, api, userID, isBot, onStart)
}

// finishRestart closes the restartDone channel while holding r.mu before
// publishing restartDone = nil and restartInProgress = false.
// This guarantees no caller can observe !restartInProgress or restartDone == nil
// while the completion channel is still open, and never clears stopRequested.
func (r *Runner) finishRestart(restartDone chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.restartDone == restartDone && restartDone != nil {
		close(restartDone)
		r.restartDone = nil
	}
	r.restartInProgress = false
}

func (r *Runner) validateUpdatesDeps(ctx context.Context, api updates.API) error {
	if r == nil {
		return errors.New("tgadapter: runner is nil")
	}
	if ctx == nil {
		return errors.New("tgadapter: ctx must not be nil")
	}
	if api == nil {
		return errors.New("tgadapter: api must not be nil")
	}
	if r.cfg.UpdateHandler == nil {
		return errors.New("tgadapter: UpdateHandler must not be nil")
	}
	if r.cfg.UpdateStorage == nil {
		return errors.New("tgadapter: UpdateStorage must not be nil")
	}
	if r.peers == nil {
		return errors.New("tgadapter: PeersManager must not be nil")
	}
	return nil
}

// prepareCandidateManagerLocked returns the initial unstarted manager if it has
// never been run (clearing activeMgr until OnStart publishes it), or constructs
// a fresh updates.Manager. Caller must hold r.mu.
func (r *Runner) prepareCandidateManagerLocked() *updates.Manager {
	if r.activeMgr != nil && !r.initialMgrUsed {
		r.initialMgrUsed = true
		mgr := r.activeMgr
		r.activeMgr = nil
		return mgr
	}
	return updates.New(NewUpdatesConfig(r.cfg.UpdateHandler, r.cfg.UpdateStorage, r.peers, r.maxChannelDiffs))
}

// enterStartingLocked transitions Runner to StateStarting and allocates the
// candidate generation and cancellation/done primitives. Caller must hold r.mu.
func (r *Runner) enterStartingLocked(ctx context.Context) (context.Context, context.CancelFunc, uint64, chan struct{}) {
	r.nextGen++
	candGen := r.nextGen
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.state = StateStarting
	r.activeCancel = cancel
	r.activeDone = done
	return runCtx, cancel, candGen, done
}

func (r *Runner) executeManagerRun(
	runCtx context.Context,
	cancel context.CancelFunc,
	mgr *updates.Manager,
	candGen uint64,
	done chan struct{},
	api updates.API,
	userID int64,
	isBot bool,
	onStart func(context.Context),
) error {
	defer func() {
		cancel()
		r.mu.Lock()
		if r.activeDone == done {
			close(done)
			r.state = StateStopped
			r.activeCancel = nil
			r.activeDone = nil
		}
		// Never retain a stopped manager as active after Run exits.
		if r.activeMgr == mgr {
			r.activeMgr = nil
		}
		r.mu.Unlock()
	}()

	err := r.runMgr(runCtx, mgr, api, userID, updates.AuthOptions{
		IsBot:  isBot,
		Forget: false,
		OnStart: func(cbCtx context.Context) {
			r.mu.Lock()
			if r.state == StateStarting && r.nextGen == candGen && !r.stopRequested {
				r.activeMgr = mgr
				r.activeGen = candGen
				r.state = StateInitialized
			}
			r.mu.Unlock()
			if onStart != nil {
				onStart(cbCtx)
			}
		},
	})
	return err
}

// RestartUpdatesRun restarts an updates.Manager instance with Forget: false on
// an already-connected API client (used after StopOnApplyError recovery).
// It requires non-nil handler, storage, and peersMgr (no in-memory fallback).
func RestartUpdatesRun(
	ctx context.Context,
	api updates.API,
	userID int64,
	isBot bool,
	handler telegram.UpdateHandler,
	storage updates.StateStorage,
	peersMgr *peers.Manager,
	maxChannelDiffs int,
	onStart func(context.Context),
) error {
	if api == nil {
		return errors.New("tgadapter: api must not be nil")
	}
	if handler == nil {
		return errors.New("tgadapter: UpdateHandler must not be nil")
	}
	if storage == nil {
		return errors.New("tgadapter: UpdateStorage must not be nil")
	}
	if peersMgr == nil {
		return errors.New("tgadapter: PeersManager must not be nil")
	}
	mgr := updates.New(NewUpdatesConfig(handler, storage, peersMgr, maxChannelDiffs))
	return mgr.Run(ctx, api, userID, updates.AuthOptions{
		IsBot:   isBot,
		Forget:  false,
		OnStart: onStart,
	})
}
