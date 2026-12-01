package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
)

const (
	// MaxAFKCooldownEntries bounds the in-memory per-peer AFK reply cooldown cache.
	MaxAFKCooldownEntries = 256
	// DefaultAFKCooldownTTL suppresses repeated AFK replies to the same peer.
	DefaultAFKCooldownTTL = 5 * time.Minute
)

// AFKStore is the narrow persistence contract required by the AFK plugin
// (implemented by appstore.SQLiteStore).
type AFKStore interface {
	SetAFK(ctx context.Context, ownerUserID int64, reason string, nowUnix int64) (appstore.AFKState, error)
	GetAFK(ctx context.Context, ownerUserID int64) (appstore.AFKState, error)
	ClearAFKIfEnabled(ctx context.Context, ownerUserID int64, nowUnix int64) (bool, error)
}

// AFKController coordinates the AFK command and bounded passive AFK replies.
type AFKController struct {
	reg      *plugins.Registry
	store    AFKStore
	cooldown time.Duration
	nowFn    func() time.Time
	logger   *zap.Logger

	mu       sync.Mutex
	lastSent map[runtime.PeerKey]time.Time
}

// NewAFKPlugin constructs the compile-time AFK plugin and its passive controller.
func NewAFKPlugin(reg *plugins.Registry, store AFKStore, logger *zap.Logger) (plugins.PluginDef, *AFKController, error) {
	if reg == nil {
		return plugins.PluginDef{}, nil, errors.New("builtin: registry must not be nil")
	}
	if store == nil {
		return plugins.PluginDef{}, nil, errors.New("builtin: afk store must not be nil")
	}

	ctrl := &AFKController{
		reg:      reg,
		store:    store,
		cooldown: DefaultAFKCooldownTTL,
		nowFn:    time.Now,
		logger:   logger,
		lastSent: make(map[runtime.PeerKey]time.Time),
	}

	def := plugins.PluginDef{
		Name:           "afk",
		Description:    "Away-From-Keyboard status and cooldown-bounded auto-reply",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "afk",
				Description: "Enable/update AFK with optional reason or disable AFK",
				Usage:       "afk [--off|-o] [reason...]",
				Flags: []runtime.FlagSpec{
					{Name: "off", Short: "o", Kind: runtime.FlagBool},
				},
				Policy: runtime.CommandPolicy{
					Name:          "afk",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: ctrl.handleCommand,
			},
		},
	}
	return def, ctrl, nil
}

func (a *AFKController) handleCommand(c *runtime.CommandContext) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if c.SelfID <= 0 {
		_, err := c.Responder.EditOrReply(c.Ctx, "AFK requires a valid owner SelfID.")
		return err
	}

	nowUnix := a.nowFn().Unix()
	if c.Flags["off"].Bool {
		cleared, err := a.store.ClearAFKIfEnabled(c.Ctx, c.SelfID, nowUnix)
		if err != nil {
			if a.logger != nil {
				a.logger.Warn("failed to clear afk", zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update AFK state.")
			return rErr
		}
		a.resetCooldowns()
		if !cleared {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "AFK is not active.")
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "AFK disabled.")
		return rErr
	}

	reason := strings.TrimSpace(strings.Join(c.Args, " "))
	if len(reason) > appstore.MaxAFKReasonBytes {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("AFK reason too long (max %d bytes).", appstore.MaxAFKReasonBytes))
		return rErr
	}

	st, err := a.store.SetAFK(c.Ctx, c.SelfID, reason, nowUnix)
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("failed to set afk", zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update AFK state.")
		return rErr
	}
	a.resetCooldowns()

	if st.Reason != "" {
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(fmt.Sprintf("AFK enabled: %s", st.Reason)))
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, "AFK enabled.")
	return rErr
}

// OnOwnerActivity clears AFK if currently enabled when the owner sends a
// non-afk message.
func (a *AFKController) OnOwnerActivity(ctx context.Context, selfID int64) {
	if a == nil || selfID <= 0 {
		return
	}
	res, ok := a.reg.LookupCommand("afk")
	if !ok || !res.Enabled {
		return
	}
	cleared, err := a.store.ClearAFKIfEnabled(ctx, selfID, a.nowFn().Unix())
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("failed to auto-clear afk", zap.Error(err))
		}
		return
	}
	if cleared {
		a.resetCooldowns()
	}
}

// OnIncomingMessage sends a cooldown-bounded AFK reply for relevant incoming
// messages when AFK is enabled.
func (a *AFKController) OnIncomingMessage(
	ctx context.Context,
	selfID int64,
	peer runtime.PeerKey,
	getResponder func() (runtime.Responder, error),
) error {
	if a == nil || selfID <= 0 {
		return nil
	}
	res, ok := a.reg.LookupCommand("afk")
	if !ok || !res.Enabled {
		return nil
	}

	st, err := a.store.GetAFK(ctx, selfID)
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("failed to load afk state", zap.Error(err))
		}
		return nil
	}
	if !st.Enabled {
		return nil
	}

	now := a.nowFn()
	if !a.tryAcquireCooldown(peer, now) {
		return nil
	}

	resp, err := getResponder()
	if err != nil || resp == nil {
		return err
	}

	elapsed := now.Sub(time.Unix(st.ActivatedAt, 0))
	if elapsed < 0 {
		elapsed = 0
	}
	msg := fmt.Sprintf("I am currently AFK (since %s ago).", elapsed.Round(time.Second))
	if st.Reason != "" {
		msg = fmt.Sprintf("I am currently AFK (since %s ago).\nReason: %s", elapsed.Round(time.Second), st.Reason)
	}
	_, err = resp.Reply(ctx, truncateHelpOutput(msg))
	return err
}

func (a *AFKController) resetCooldowns() {
	a.mu.Lock()
	clear(a.lastSent)
	a.mu.Unlock()
}

func (a *AFKController) tryAcquireCooldown(peer runtime.PeerKey, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if prev, ok := a.lastSent[peer]; ok && now.Sub(prev) < a.cooldown {
		return false
	}

	// Evict expired entries first if at capacity, then oldest entry.
	if len(a.lastSent) >= MaxAFKCooldownEntries {
		for k, ts := range a.lastSent {
			if now.Sub(ts) >= a.cooldown {
				delete(a.lastSent, k)
			}
		}
	}
	if len(a.lastSent) >= MaxAFKCooldownEntries {
		var oldestKey runtime.PeerKey
		var oldestTime time.Time
		first := true
		for k, ts := range a.lastSent {
			if first || ts.Before(oldestTime) {
				oldestKey = k
				oldestTime = ts
				first = false
			}
		}
		if !first {
			delete(a.lastSent, oldestKey)
		}
	}

	a.lastSent[peer] = now
	return true
}
