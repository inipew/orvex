package builtin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
)

const defaultPMWarningMessage = "This account uses PM Permit. Please wait for approval."

// PMPermitStore is the narrow persistence contract required by the PM Permit
// plugin (implemented by appstore.SQLiteStore).
type PMPermitStore interface {
	SetPMConfig(ctx context.Context, ownerUserID int64, enabled bool, maxWarns int, message string, nowUnix int64) error
	GetPMConfig(ctx context.Context, ownerUserID int64) (appstore.PMConfig, bool, error)
	GetPMPeer(ctx context.Context, ownerUserID, peerID, nowUnix int64) (appstore.PMPeerState, bool, error)
	SetPMPeerStatus(ctx context.Context, ownerUserID, peerID int64, status appstore.PMPeerStatus, nowUnix int64, ttl time.Duration) error
	DeletePMPeer(ctx context.Context, ownerUserID, peerID int64) error
	RecordPMWarning(ctx context.Context, ownerUserID, peerID int64, msgID, maxWarns int, nowUnix int64, ttl time.Duration) (appstore.PMPeerState, bool, error)
	MarkPMWarningSent(ctx context.Context, ownerUserID, peerID int64, msgID int, nowUnix int64) error
}

// PMPermitController coordinates PM Permit commands and incoming private-message checks.
type PMPermitController struct {
	reg         *plugins.Registry
	store       PMPermitStore
	policyStore runtime.PolicyStore
	nowFn       func() time.Time
	logger      *zap.Logger
}

// NewPMPermitPlugin constructs the compile-time PM Permit plugin and controller.
func NewPMPermitPlugin(
	reg *plugins.Registry,
	store PMPermitStore,
	policyStore runtime.PolicyStore,
	logger *zap.Logger,
) (plugins.PluginDef, *PMPermitController, error) {
	if reg == nil {
		return plugins.PluginDef{}, nil, errors.New("builtin: registry must not be nil")
	}
	if store == nil {
		return plugins.PluginDef{}, nil, errors.New("builtin: pmpermit store must not be nil")
	}
	if policyStore == nil {
		return plugins.PluginDef{}, nil, errors.New("builtin: policyStore must not be nil")
	}

	ctrl := &PMPermitController{
		reg:         reg,
		store:       store,
		policyStore: policyStore,
		nowFn:       time.Now,
		logger:      logger,
	}

	def := plugins.PluginDef{
		Name:           "pmpermit",
		Description:    "Private message permit policy and local peer suppression",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "pmpermit",
				Aliases:     []string{"a", "da", "block"},
				Description: "Manage PM Permit policy and peer approval/block state",
				Usage:       "pmpermit <on|off|approve|disapprove|block|status> [user_id] | a|da|block [user_id]",
				Policy: runtime.CommandPolicy{
					Name:          "pmpermit",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: ctrl.handleCommand,
			},
		},
	}
	return def, ctrl, nil
}

func (p *PMPermitController) handleCommand(c *runtime.CommandContext) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if c.SelfID <= 0 {
		_, err := c.Responder.EditOrReply(c.Ctx, "PM Permit requires a valid owner SelfID.")
		return err
	}

	action, restArgs := resolvePMSubcommand(c.Command, c.Args)
	nowUnix := p.nowFn().Unix()

	switch action {
	case "on", "off":
		enabled := action == "on"
		cur, found, err := p.store.GetPMConfig(c.Ctx, c.SelfID)
		if err != nil {
			if p.logger != nil {
				p.logger.Warn("failed to load pmpermit config", zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update PM Permit configuration.")
			return rErr
		}
		maxWarns := appstore.DefaultPMMaxWarns
		msg := defaultPMWarningMessage
		if found {
			maxWarns = cur.MaxWarns
			if cur.Message != "" {
				msg = cur.Message
			}
		}
		if err := p.store.SetPMConfig(c.Ctx, c.SelfID, enabled, maxWarns, msg, nowUnix); err != nil {
			if p.logger != nil {
				p.logger.Warn("failed to save pmpermit config", zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update PM Permit configuration.")
			return rErr
		}
		stateWord := "disabled"
		if enabled {
			stateWord = "enabled"
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("PM Permit %s (max warns: %d).", stateWord, maxWarns))
		return rErr

	case "approve", "disapprove", "block":
		targetID, errMsg := resolveTargetPeerID(c, restArgs)
		if errMsg != "" {
			_, rErr := c.Responder.EditOrReply(c.Ctx, errMsg)
			return rErr
		}
		switch action {
		case "approve":
			if err := p.store.SetPMPeerStatus(c.Ctx, c.SelfID, targetID, appstore.PMStatusApproved, nowUnix, appstore.DefaultPMPeerTTL); err != nil {
				return p.replyStoreError(c, "approve peer", err)
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Approved PM peer: %d", targetID))
			return rErr
		case "disapprove":
			if err := p.store.DeletePMPeer(c.Ctx, c.SelfID, targetID); err != nil {
				return p.replyStoreError(c, "disapprove peer", err)
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Disapproved PM peer: %d", targetID))
			return rErr
		case "block":
			if err := p.store.SetPMPeerStatus(c.Ctx, c.SelfID, targetID, appstore.PMStatusBlocked, nowUnix, 0); err != nil {
				return p.replyStoreError(c, "block peer", err)
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Locally suppressed PM peer: %d", targetID))
			return rErr
		}

	case "status":
		cfg, found, err := p.store.GetPMConfig(c.Ctx, c.SelfID)
		if err != nil {
			return p.replyStoreError(c, "load pmpermit status", err)
		}
		enabled := found && cfg.Enabled
		var b strings.Builder
		fmt.Fprintf(&b, "PM Permit: enabled=%t, max_warns=%d", enabled, cfg.MaxWarns)
		if targetID, _ := resolveTargetPeerID(c, restArgs); targetID > 0 {
			st, peerFound, pErr := p.store.GetPMPeer(c.Ctx, c.SelfID, targetID, nowUnix)
			if pErr != nil {
				return p.replyStoreError(c, "load pmpermit peer", pErr)
			}
			if !peerFound {
				fmt.Fprintf(&b, "\nPeer %d: unapproved", targetID)
			} else {
				fmt.Fprintf(&b, "\nPeer %d: %s (warns=%d)", targetID, st.Status, st.WarnCount)
			}
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return rErr
	}

	_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: pmpermit <on|off|approve|disapprove|block|status> [user_id]")
	return rErr
}

func (p *PMPermitController) replyStoreError(c *runtime.CommandContext, op string, err error) error {
	if p.logger != nil {
		p.logger.Warn("pmpermit operation failed", zap.String("op", op), zap.Error(err))
	}
	if errors.Is(err, appstore.ErrPMPeerLimitExceeded) {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "PM Permit peer tracking limit exceeded.")
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, "PM Permit operation failed.")
	return rErr
}

// CheckIncomingPM enforces PM Permit on incoming private messages from non-owner
// users. Returns true if message processing (commands / AFK) may proceed.
//
// Delivery semantics: warning delivery is replay-idempotent once the delivery
// marker (last_warn_sent) is persisted, not universally exactly-once across
// crashes or post-RPC persistence failures. Because Telegram Reply RPC and
// SQLite persistence are separate side effects without a cross-system idempotency
// key:
//   - If Reply fails or getResponder returns nil/error, last_warn_sent stays 0
//     and CheckIncomingPM returns an error so update replay can retry delivery
//     without incrementing warn_count again.
//   - If Reply succeeds and MarkPMWarningSent succeeds, last_warn_sent becomes 1
//     and subsequent replays of the same msgID suppress duplicate Reply RPCs.
//   - If Reply succeeds but MarkPMWarningSent fails, CheckIncomingPM logs and
//     returns the persistence error instead of swallowing it; last_warn_sent
//     remains 0, so a subsequent replay will not increment warn_count again but
//     may send a duplicate warning (at-least-once RPC bias on marker failure).
func (p *PMPermitController) CheckIncomingPM(
	ctx context.Context,
	selfID, senderID int64,
	msgID int,
	isBot bool,
	peer runtime.PeerKey,
	getResponder func() (runtime.Responder, error),
) (bool, error) {
	if p == nil || selfID <= 0 || peer.Kind != runtime.PeerUser || senderID <= 0 || senderID == selfID || isBot {
		return true, nil
	}
	res, ok := p.reg.LookupCommand("pmpermit")
	if !ok || !res.Enabled {
		return true, nil
	}

	isSudo, err := p.policyStore.IsSudoUser(ctx, senderID)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit sudo check failed", zap.Error(err))
		}
		return false, err
	}
	if isSudo {
		return true, nil
	}

	cfg, found, err := p.store.GetPMConfig(ctx, selfID)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit config load failed", zap.Error(err))
		}
		return false, err
	}
	if !found || !cfg.Enabled {
		return true, nil
	}

	nowUnix := p.nowFn().Unix()
	st, replayed, err := p.store.RecordPMWarning(ctx, selfID, senderID, msgID, cfg.MaxWarns, nowUnix, appstore.DefaultPMPeerTTL)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit record warning failed", zap.Error(err))
		}
		return false, err
	}

	switch st.Status {
	case appstore.PMStatusApproved:
		return true, nil
	case appstore.PMStatusBlocked:
		// Locally suppressed peer: do not send reply spam, do not run commands/AFK.
		return false, nil
	default:
		if replayed && st.LastWarnSent {
			// Warning for this exact msgID was already delivered: suppress duplicate RPC.
			return false, nil
		}
		resp, rErr := getResponder()
		if rErr != nil {
			return false, rErr
		}
		if resp == nil {
			return false, errors.New("pmpermit: nil responder")
		}
		notice := cfg.Message
		if notice == "" {
			notice = defaultPMWarningMessage
		}
		reply := fmt.Sprintf("%s\n(Warning %d/%d)", notice, st.WarnCount, cfg.MaxWarns)
		if _, sErr := resp.Reply(ctx, truncateHelpOutput(reply)); sErr != nil {
			return false, sErr
		}
		if mErr := p.store.MarkPMWarningSent(ctx, selfID, senderID, msgID, p.nowFn().Unix()); mErr != nil {
			if p.logger != nil {
				p.logger.Warn("pmpermit mark warning sent failed", zap.Error(mErr))
			}
			return false, fmt.Errorf("pmpermit mark warning sent: %w", mErr)
		}
		return false, nil
	}
}

func resolvePMSubcommand(cmdSpell string, args []string) (string, []string) {
	switch strings.ToLower(strings.TrimSpace(cmdSpell)) {
	case "a":
		return "approve", args
	case "da":
		return "disapprove", args
	case "block":
		return "block", args
	}
	if len(args) == 0 {
		return "", nil
	}
	return strings.ToLower(strings.TrimSpace(args[0])), args[1:]
}

func resolveTargetPeerID(c *runtime.CommandContext, args []string) (int64, string) {
	if len(args) > 0 {
		uid, err := strconv.ParseInt(strings.TrimSpace(args[0]), 10, 64)
		if err != nil || uid <= 0 || uid == c.SelfID {
			return 0, "Invalid target user ID."
		}
		return uid, ""
	}
	if c.Peer.Kind == runtime.PeerUser && c.Peer.ID > 0 && c.Peer.ID != c.SelfID {
		return c.Peer.ID, ""
	}
	return 0, "Target user ID required."
}
