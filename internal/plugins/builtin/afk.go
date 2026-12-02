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
	// MaxOwnerMsgCacheEntries bounds tracked owner message IDs for reply-to-owner AFK detection.
	MaxOwnerMsgCacheEntries = 512
)

// AFKStore is the narrow persistence contract required by the AFK plugin
// (implemented by appstore.SQLiteStore).
type AFKStore interface {
	SetAFK(ctx context.Context, ownerUserID int64, reason string, nowUnix int64) (appstore.AFKState, error)
	GetAFK(ctx context.Context, ownerUserID int64) (appstore.AFKState, error)
	SetAFKNotify(ctx context.Context, ownerUserID int64, notify bool, nowUnix int64) error
	ClearAFKWithNotify(ctx context.Context, ownerUserID int64, nowUnix int64) (cleared bool, notify bool, err error)
	ClearAFKIfEnabled(ctx context.Context, ownerUserID int64, nowUnix int64) (bool, error)
}

type afkCooldownEntry struct {
	sentAt   time.Time
	inFlight bool
	gen      uint64
}

type ownerMsgKey struct {
	peer  runtime.PeerKey
	msgID int
}

// AFKController coordinates the AFK command and bounded passive AFK replies.
type AFKController struct {
	reg      *plugins.Registry
	store    AFKStore
	cooldown time.Duration
	nowFn    func() time.Time
	logger   *zap.Logger

	mu       sync.Mutex
	nextGen  uint64
	lastSent map[runtime.PeerKey]afkCooldownEntry

	ownerMu       sync.Mutex
	ownerMsgRing  []ownerMsgKey
	ownerMsgIndex map[ownerMsgKey]struct{}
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
		reg:           reg,
		store:         store,
		cooldown:      DefaultAFKCooldownTTL,
		nowFn:         time.Now,
		logger:        logger,
		lastSent:      make(map[runtime.PeerKey]afkCooldownEntry),
		ownerMsgIndex: make(map[ownerMsgKey]struct{}),
	}

	def := plugins.PluginDef{
		Name:           "afk",
		Description:    "Away-From-Keyboard status and cooldown-bounded auto-reply",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "afk",
				Description: "Enable/update AFK with optional reason, configure return notify, or disable AFK",
				Usage:       "afk [--off|-o] [notify <on|off>] [reason...]",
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

	if len(c.Args) > 0 && strings.EqualFold(strings.TrimSpace(c.Args[0]), "notify") {
		if len(c.Args) != 2 {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: afk notify <on|off>")
			return rErr
		}
		var notify bool
		switch strings.ToLower(strings.TrimSpace(c.Args[1])) {
		case "on":
			notify = true
		case "off":
			notify = false
		default:
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: afk notify <on|off>")
			return rErr
		}
		if err := a.store.SetAFKNotify(c.Ctx, c.SelfID, notify, nowUnix); err != nil {
			if a.logger != nil {
				a.logger.Warn("failed to update afk notify", zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update AFK notification setting.")
			return rErr
		}
		stateWord := "disabled"
		if notify {
			stateWord = "enabled"
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("AFK return notification %s.", stateWord))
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
// non-afk message. It returns whether this exact call performed the active ->
// inactive transition, whether return notification is enabled, and any
// persistence error (never swallowed).
func (a *AFKController) OnOwnerActivity(ctx context.Context, selfID int64) (cleared bool, notify bool, err error) {
	if a == nil || selfID <= 0 {
		return false, false, nil
	}
	res, ok := a.reg.LookupCommand("afk")
	if !ok || !res.Enabled {
		return false, false, nil
	}
	cleared, notify, err = a.store.ClearAFKWithNotify(ctx, selfID, a.nowFn().Unix())
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("failed to auto-clear afk", zap.Error(err))
		}
		return false, false, err
	}
	if cleared {
		a.resetCooldowns()
	}
	return cleared, notify, nil
}

// SendReturnNotification makes at most one best-effort return notification
// attempt in PeerUser or PeerChat after AFK transitions active -> inactive.
// Channel posts never emit notifications, failures are logged without retry,
// and AFK is never restored on failure.
func (a *AFKController) SendReturnNotification(
	ctx context.Context,
	peer runtime.PeerKey,
	getResponder func() (runtime.Responder, error),
) {
	if a == nil || (peer.Kind != runtime.PeerUser && peer.Kind != runtime.PeerChat) || getResponder == nil {
		return
	}
	resp, err := getResponder()
	if err != nil || resp == nil {
		if a.logger != nil && err != nil {
			a.logger.Warn("afk return notification responder failed", zap.Error(err))
		}
		return
	}
	if _, err := resp.Reply(ctx, "AFK disabled (returned)."); err != nil && a.logger != nil {
		a.logger.Warn("afk return notification send failed", zap.Error(err))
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
	gen, ok := a.tryBeginCooldown(peer, now)
	if !ok {
		return nil
	}

	resp, err := getResponder()
	if err != nil || resp == nil {
		a.releaseCooldown(peer, gen)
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
	if _, err = resp.Reply(ctx, truncateHelpOutput(msg)); err != nil {
		a.releaseCooldown(peer, gen)
		return err
	}
	a.commitCooldown(peer, gen, a.nowFn())
	return nil
}

// RecordOwnerMessage records an owner-authored message ID in a bounded ring
// so subsequent group/channel replies to that message can trigger AFK.
func (a *AFKController) RecordOwnerMessage(peer runtime.PeerKey, msgID int) {
	if a == nil || msgID <= 0 {
		return
	}
	k := ownerMsgKey{peer: peer, msgID: msgID}
	a.ownerMu.Lock()
	defer a.ownerMu.Unlock()
	if _, exists := a.ownerMsgIndex[k]; exists {
		return
	}
	if len(a.ownerMsgRing) >= MaxOwnerMsgCacheEntries {
		evict := a.ownerMsgRing[0]
		delete(a.ownerMsgIndex, evict)
		copy(a.ownerMsgRing, a.ownerMsgRing[1:])
		a.ownerMsgRing = a.ownerMsgRing[:len(a.ownerMsgRing)-1]
	}
	a.ownerMsgRing = append(a.ownerMsgRing, k)
	a.ownerMsgIndex[k] = struct{}{}
}

// IsOwnerMessage reports whether (peer, msgID) was recently recorded as an owner message.
func (a *AFKController) IsOwnerMessage(peer runtime.PeerKey, msgID int) bool {
	if a == nil || msgID <= 0 {
		return false
	}
	a.ownerMu.Lock()
	_, ok := a.ownerMsgIndex[ownerMsgKey{peer: peer, msgID: msgID}]
	a.ownerMu.Unlock()
	return ok
}

func (a *AFKController) resetCooldowns() {
	a.mu.Lock()
	clear(a.lastSent)
	a.mu.Unlock()
}

func (a *AFKController) tryBeginCooldown(peer runtime.PeerKey, now time.Time) (uint64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if prev, ok := a.lastSent[peer]; ok {
		if prev.inFlight || now.Sub(prev.sentAt) < a.cooldown {
			return 0, false
		}
	}

	// Evict expired non-inflight entries first if at capacity, then oldest non-inflight entry.
	if len(a.lastSent) >= MaxAFKCooldownEntries {
		for k, ent := range a.lastSent {
			if !ent.inFlight && now.Sub(ent.sentAt) >= a.cooldown {
				delete(a.lastSent, k)
			}
		}
	}
	if len(a.lastSent) >= MaxAFKCooldownEntries {
		var oldestKey runtime.PeerKey
		var oldestTime time.Time
		first := true
		for k, ent := range a.lastSent {
			if ent.inFlight {
				continue
			}
			if first || ent.sentAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = ent.sentAt
				first = false
			}
		}
		if !first {
			delete(a.lastSent, oldestKey)
		}
	}
	if len(a.lastSent) >= MaxAFKCooldownEntries {
		return 0, false
	}

	a.nextGen++
	gen := a.nextGen
	a.lastSent[peer] = afkCooldownEntry{inFlight: true, gen: gen}
	return gen, true
}

func (a *AFKController) commitCooldown(peer runtime.PeerKey, gen uint64, sentAt time.Time) {
	a.mu.Lock()
	if cur, ok := a.lastSent[peer]; ok && cur.gen == gen {
		a.lastSent[peer] = afkCooldownEntry{sentAt: sentAt, inFlight: false, gen: gen}
	}
	a.mu.Unlock()
}

func (a *AFKController) releaseCooldown(peer runtime.PeerKey, gen uint64) {
	a.mu.Lock()
	if cur, ok := a.lastSent[peer]; ok && cur.gen == gen {
		delete(a.lastSent, peer)
	}
	a.mu.Unlock()
}
