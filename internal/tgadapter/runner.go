package tgadapter

import (
	"context"
	"errors"
	"fmt"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
)

const defaultMaxChannelDiffConcurrency = 4

// RunnerConfig configures the thin gotd/td lifecycle adapter.
type RunnerConfig struct {
	AppID           int
	AppHash         string
	SessionStorage  session.Storage
	PeerStorage     peers.Storage
	PeerCache       peers.Cache
	UpdateStorage   updates.StateStorage
	UpdateHandler   telegram.UpdateHandler
	FloodWait       *FloodWaitMW
	Authenticator   auth.UserAuthenticator
	ClientOptions   telegram.Options
	MaxChannelDiffs int
}

// Runner owns the narrow lifecycle integration between ORVEX and gotd/td's
// telegram.Client, updates.Manager, and peers.Manager.
type Runner struct {
	cfg             RunnerConfig
	client          *telegram.Client
	updates         *updates.Manager
	peers           *peers.Manager
	maxChannelDiffs int
}

// NewRunner validates cfg and constructs the gotd Client and updates.Manager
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
	}

	// Build client first so we have *tg.Client to wire peers.Manager.
	opts := cfg.ClientOptions
	opts.SessionStorage = cfg.SessionStorage
	if cfg.FloodWait != nil {
		opts.Middlewares = append([]telegram.Middleware{cfg.FloodWait}, opts.Middlewares...)
	}

	// Placeholder handler replaced once updates.Manager is constructed;
	// telegram.Client reads opt.UpdateHandler in NewClient, so we wrap via a
	// stable delegating handler.
	var updMgr *updates.Manager
	opts.UpdateHandler = telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		if updMgr == nil {
			return nil
		}
		return updMgr.Handle(ctx, u)
	})

	r.client = telegram.NewClient(cfg.AppID, cfg.AppHash, opts)

	peersMgr := peers.Options{
		Storage: cfg.PeerStorage,
		Cache:   cfg.PeerCache,
	}.Build(r.client.API())
	r.peers = peersMgr

	updMgr = updates.New(NewUpdatesConfig(cfg.UpdateHandler, cfg.UpdateStorage, peersMgr, maxChDiff))
	r.updates = updMgr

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

// UpdatesConfig returns a copy of the approved updates.Config settings used by
// this Runner for inspection and verification.
func (r *Runner) UpdatesManager() *updates.Manager {
	if r == nil {
		return nil
	}
	return r.updates
}

// Client returns the underlying gotd telegram.Client.
func (r *Runner) Client() *telegram.Client {
	if r == nil {
		return nil
	}
	return r.client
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

		return r.updates.Run(ctx, r.client.API(), self.ID, updates.AuthOptions{
			IsBot:  self.Bot,
			Forget: false,
		})
	})
}

// PeersManager returns the gotd peers.Manager owned by this Runner.
func (r *Runner) PeersManager() *peers.Manager {
	if r == nil {
		return nil
	}
	return r.peers
}

// RestartUpdates creates and runs a fresh updates.Manager using the Runner's
// persistent UpdateStorage, PeersManager, UpdateHandler, and MaxChannelDiffs
// with BeforeRunDrop, StopOnApplyError: true, and Forget: false.
func (r *Runner) RestartUpdates(
	ctx context.Context,
	api updates.API,
	userID int64,
	isBot bool,
	onStart func(context.Context),
) error {
	if r == nil {
		return errors.New("tgadapter: runner is nil")
	}
	return RestartUpdatesRun(ctx, api, userID, isBot, r.cfg.UpdateHandler, r.cfg.UpdateStorage, r.peers, r.maxChannelDiffs, onStart)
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
