package builtin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
)

const defaultPMWarningMessage = "This account uses PM Permit. Please wait for approval."

const pmExternalRPCTimeout = 15 * time.Second

func finalBlockNoticeForLocale(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "id", "id-id", "in":
		return "Pemberitahuan Pemblokiran\n\nAnda telah mengirim pesan berulang kali tanpa persetujuan dan melewati batas peringatan PMPermit.\n\nAktivitas ini dianggap sebagai spam. Pemberitahuan terakhir telah diberikan dan proses pemblokiran Telegram akan dilakukan."
	default:
		return "Block Notice\n\nYou have repeatedly sent messages without approval and exceeded the PM Permit warning limit.\n\nThis activity is treated as spam. This is the final notice, and a Telegram block will now be initiated."
	}
}

// PMPermitStore is the narrow persistence contract required by the PM Permit
// plugin (implemented by appstore.SQLiteStore).
type PMPermitStore interface {
	SetPMConfig(ctx context.Context, ownerUserID int64, enabled bool, maxWarns int, message string, nowUnix int64) error
	SetPMAutoApprove(ctx context.Context, ownerUserID int64, autoApprove bool, nowUnix int64) error
	GetPMConfig(ctx context.Context, ownerUserID int64) (appstore.PMConfig, bool, error)
	GetPMPeer(ctx context.Context, ownerUserID, peerID, nowUnix int64) (appstore.PMPeerState, bool, error)
	SetPMPeerStatus(ctx context.Context, ownerUserID, peerID int64, status appstore.PMPeerStatus, nowUnix int64, ttl time.Duration) error
	ApprovePMPeerIfNotBlocked(ctx context.Context, ownerUserID, peerID, nowUnix int64, ttl time.Duration) (bool, error)
	ResetPMPeer(ctx context.Context, ownerUserID, peerID, nowUnix int64, ttl time.Duration) (bool, error)
	ListPMPeers(ctx context.Context, ownerUserID, nowUnix int64, limit, offset int) ([]appstore.PMPeerState, bool, error)
	DeletePMPeer(ctx context.Context, ownerUserID, peerID int64) error
	RecordPMWarning(ctx context.Context, ownerUserID, peerID int64, msgID, maxWarns int, nowUnix int64, ttl time.Duration) (appstore.PMPeerState, bool, error)
	MarkPMWarningSent(ctx context.Context, ownerUserID, peerID int64, msgID int, nowUnix int64) error
	SetPMTelegramBlockStatus(ctx context.Context, ownerUserID, peerID int64, status appstore.TelegramBlockStatus, updatedAt int64, safeErr string) error
	ClaimPMTelegramBlock(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (bool, error)
	FinishPMTelegramBlock(ctx context.Context, ownerUserID, peerID int64, claimToken string, nextStatus appstore.TelegramBlockStatus, updatedAt int64, safeErr string) (bool, error)
	ClaimPMBlockNotice(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (bool, error)
	FinishPMBlockNotice(ctx context.Context, ownerUserID, peerID int64, claimToken string, nextStatus appstore.BlockNoticeStatus, updatedAt int64, safeErr string) (bool, error)
	BeginPMUnblock(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (appstore.PMPeerState, error)
	FailPMUnblock(ctx context.Context, ownerUserID, peerID int64, claimToken string, updatedAt int64, safeErr string) (bool, error)
	MarkPMUnblockPersistFailed(ctx context.Context, ownerUserID, peerID int64, claimToken string, nowUnix int64) (bool, error)
	CompletePMUnblock(ctx context.Context, ownerUserID, peerID int64, claimToken string, nowUnix int64) (bool, error)
}

// PMTelegramBlocker performs Telegram-side contacts.block and contacts.unblock RPCs
// for PeerUser targets only.
type PMTelegramBlocker interface {
	BlockUser(ctx context.Context, peer tg.InputPeerClass) error
	UnblockUser(ctx context.Context, peer tg.InputPeerClass) error
}

// TGClientBlocker adapts *tg.Client to PMTelegramBlocker.
type TGClientBlocker struct {
	API *tg.Client
}

// BlockUser calls Telegram contacts.block for the given user peer.
func (b TGClientBlocker) BlockUser(ctx context.Context, peer tg.InputPeerClass) error {
	if b.API == nil {
		return errors.New("pmpermit: nil tg client")
	}
	_, err := b.API.ContactsBlock(ctx, &tg.ContactsBlockRequest{ID: peer})
	return err
}

// UnblockUser calls Telegram contacts.unblock for the given user peer.
func (b TGClientBlocker) UnblockUser(ctx context.Context, peer tg.InputPeerClass) error {
	if b.API == nil {
		return errors.New("pmpermit: nil tg client")
	}
	_, err := b.API.ContactsUnblock(ctx, &tg.ContactsUnblockRequest{ID: peer})
	return err
}

// PMPermitController coordinates PM Permit commands and incoming private-message checks.
type PMPermitController struct {
	reg                *plugins.Registry
	store              PMPermitStore
	policyStore        runtime.PolicyStore
	blocker            PMTelegramBlocker
	noticeAPI          runtime.TGResponderAPI
	onNoticeSent       func(peer runtime.PeerKey, msgID int)
	resolveUser        func(ctx context.Context, userID int64) (tg.InputPeerClass, error)
	resolveBlockedUser func(ctx context.Context, userID int64) (tg.InputPeerClass, error)
	locale             string
	claimSeq           atomic.Uint64
	nowFn              func() time.Time
	logger             *zap.Logger
}

// SetTelegramBlocker configures the Telegram-side block/unblock RPC adapter.
func (p *PMPermitController) SetTelegramBlocker(b PMTelegramBlocker) {
	if p != nil {
		p.blocker = b
	}
}

// SetNoticeAPI configures the TGResponderAPI and optional OnSent provenance hook
// used to send final block notices during explicit .pmpermit retry invocations.
func (p *PMPermitController) SetNoticeAPI(api runtime.TGResponderAPI, onSent ...func(peer runtime.PeerKey, msgID int)) {
	if p != nil {
		p.noticeAPI = api
		if len(onSent) > 0 && onSent[0] != nil {
			p.onNoticeSent = onSent[0]
		}
	}
}

// SetUserPeerResolver configures an optional InputPeer resolver for user IDs.
func (p *PMPermitController) SetUserPeerResolver(fn func(ctx context.Context, userID int64) (tg.InputPeerClass, error)) {
	if p != nil {
		p.resolveUser = fn
	}
}

// SetBlockedUserPeerResolver configures an unblock-specific InputPeer resolver
// (e.g. falling back to Telegram contacts.getBlocked when cache misses).
func (p *PMPermitController) SetBlockedUserPeerResolver(fn func(ctx context.Context, userID int64) (tg.InputPeerClass, error)) {
	if p != nil {
		p.resolveBlockedUser = fn
	}
}

// SetLocale configures the locale used for final block notices ("en" or "id").
func (p *PMPermitController) SetLocale(locale string) {
	if p != nil {
		p.locale = strings.TrimSpace(locale)
	}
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
				Description: "Manage PM Permit policy and local peer suppression (private chats only)",
				Usage:       "pmpermit <on|off|autoapprove on|off|approve|disapprove|reset|block|list|status> [user_id] | a|da|block [user_id]",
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

	case "autoapprove":
		if len(restArgs) == 0 {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: pmpermit autoapprove <on|off>")
			return rErr
		}
		var autoApprove bool
		switch strings.ToLower(strings.TrimSpace(restArgs[0])) {
		case "on":
			autoApprove = true
		case "off":
			autoApprove = false
		default:
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: pmpermit autoapprove <on|off>")
			return rErr
		}
		if err := p.store.SetPMAutoApprove(c.Ctx, c.SelfID, autoApprove, nowUnix); err != nil {
			return p.replyStoreError(c, "set pmpermit autoapprove", err)
		}
		stateWord := "disabled"
		if autoApprove {
			stateWord = "enabled"
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("PM Permit auto-approve %s.", stateWord))
		return rErr

	case "approve", "disapprove", "block", "reset", "unblock", "retry":
		targetID, errMsg := resolveTargetPeerID(c, restArgs)
		if errMsg != "" {
			_, rErr := c.Responder.EditOrReply(c.Ctx, errMsg)
			return rErr
		}
		switch action {
		case "approve":
			approved, err := p.store.ApprovePMPeerIfNotBlocked(c.Ctx, c.SelfID, targetID, nowUnix, appstore.DefaultPMPeerTTL)
			if err != nil {
				return p.replyStoreError(c, "approve peer", err)
			}
			if !approved {
				_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Peer %d is blocked; use .pmpermit unblock %d to unblock.", targetID, targetID))
				return rErr
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Approved PM peer: %d", targetID))
			return rErr
		case "disapprove":
			if err := p.store.DeletePMPeer(c.Ctx, c.SelfID, targetID); err != nil {
				if errors.Is(err, appstore.ErrPMDeleteBlockedByTelegramState) {
					_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Cannot disapprove peer %d while Telegram block/notice state is active; use .pmpermit unblock %d or .pmpermit retry %d first.", targetID, targetID, targetID))
					return rErr
				}
				return p.replyStoreError(c, "disapprove peer", err)
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Disapproved PM peer: %d", targetID))
			return rErr
		case "block":
			if err := p.store.SetPMPeerStatus(c.Ctx, c.SelfID, targetID, appstore.PMStatusBlocked, nowUnix, 0); err != nil {
				return p.replyStoreError(c, "suppress peer", err)
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Locally suppressed PM peer: %d (local suppression only; does not block on Telegram).", targetID))
			return rErr
		case "reset":
			found, err := p.store.ResetPMPeer(c.Ctx, c.SelfID, targetID, nowUnix, appstore.DefaultPMPeerTTL)
			if err != nil {
				if errors.Is(err, appstore.ErrPMOperationInFlight) {
					_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Cannot reset peer %d while a Telegram notice/block/unblock operation is in flight.", targetID))
					return rErr
				}
				return p.replyStoreError(c, "reset peer", err)
			}
			if !found {
				_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("No active PM peer state found for %d.", targetID))
				return rErr
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Reset PM peer %d to pending.", targetID))
			return rErr
		case "unblock":
			return p.handleUnblockCommand(c, targetID, nowUnix)
		case "retry":
			return p.handleRetryCommand(c, targetID, nowUnix)
		}

	case "list":
		const maxPMListPage = appstore.MaxPMPeerEntriesPerOwner / appstore.MaxPMPeerListLimit
		page := 1
		if len(restArgs) > 0 {
			parsedPage, pErr := strconv.Atoi(strings.TrimSpace(restArgs[0]))
			if pErr != nil || parsedPage < 1 || parsedPage > maxPMListPage {
				_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Usage: pmpermit list [page 1-%d]", maxPMListPage))
				return rErr
			}
			page = parsedPage
		}
		offset := (page - 1) * appstore.MaxPMPeerListLimit
		peers, hasMore, err := p.store.ListPMPeers(c.Ctx, c.SelfID, nowUnix, appstore.MaxPMPeerListLimit, offset)
		if err != nil {
			return p.replyStoreError(c, "list pmpermit peers", err)
		}
		if len(peers) == 0 {
			if page == 1 {
				_, rErr := c.Responder.EditOrReply(c.Ctx, "No tracked PM peers.")
				return rErr
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("No tracked PM peers on page %d.", page))
			return rErr
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Tracked PM peers (page %d, showing %d, max %d):", page, len(peers), appstore.MaxPMPeerListLimit)
		for _, peer := range peers {
			tgStatus := peer.TelegramBlockStatus
			if tgStatus == "" {
				tgStatus = appstore.TGBlockNotRequested
			}
			if peer.BlockNoticeStatus != "" && peer.BlockNoticeStatus != appstore.BlockNoticeNotRequired {
				fmt.Fprintf(&b, "\n- %d: local=%s, notice=%s, tg=%s (warns=%d)", peer.PeerID, formatPMStatus(peer.Status), peer.BlockNoticeStatus, tgStatus, peer.WarnCount)
			} else {
				fmt.Fprintf(&b, "\n- %d: local=%s, tg=%s (warns=%d)", peer.PeerID, formatPMStatus(peer.Status), tgStatus, peer.WarnCount)
			}
		}
		if hasMore {
			fmt.Fprintf(&b, "\nUse .pmpermit list %d for the next page.", page+1)
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return rErr

	case "status":
		if targetID, errMsg := resolveTargetPeerID(c, restArgs); errMsg == "" {
			st, foundPeer, pErr := p.store.GetPMPeer(c.Ctx, c.SelfID, targetID, nowUnix)
			if pErr != nil {
				return p.replyStoreError(c, "get peer status", pErr)
			}
			if !foundPeer {
				_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("No active PM peer state found for %d.", targetID))
				return rErr
			}
			lastErr := st.TelegramBlockError
			if lastErr == "" {
				lastErr = st.BlockNoticeError
			}
			if strings.HasPrefix(lastErr, "inflight:") {
				lastErr = "in_flight"
			}
			if lastErr == "" {
				lastErr = "none"
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf(
				"Peer: %d\nLocal: %s (warns=%d)\nFinal notice: %s\nTelegram: %s\nLast error: %s",
				st.PeerID, formatPMStatus(st.Status), st.WarnCount, st.BlockNoticeStatus, st.TelegramBlockStatus, lastErr,
			))
			return rErr
		}
		cfg, found, err := p.store.GetPMConfig(c.Ctx, c.SelfID)
		if err != nil {
			return p.replyStoreError(c, "load pmpermit status", err)
		}
		enabled := found && cfg.Enabled
		var b strings.Builder
		fmt.Fprintf(&b, "PM Permit: enabled=%t, autoapprove=%t, max_warns=%d", enabled, cfg.AutoApprove, cfg.MaxWarns)
		if targetID, _ := resolveTargetPeerID(c, restArgs); targetID > 0 {
			st, peerFound, pErr := p.store.GetPMPeer(c.Ctx, c.SelfID, targetID, nowUnix)
			if pErr != nil {
				return p.replyStoreError(c, "load pmpermit peer", pErr)
			}
			if !peerFound {
				fmt.Fprintf(&b, "\nPeer %d: unapproved", targetID)
			} else {
				fmt.Fprintf(&b, "\nPeer %d: %s (warns=%d)", targetID, formatPMStatus(st.Status), st.WarnCount)
			}
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return rErr
	}

	_, rErr := c.Responder.EditOrReply(c.Ctx, "Usage: pmpermit <on|off|autoapprove on|off|approve|disapprove|reset|block|list|status> [user_id]")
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
	if p == nil || selfID <= 0 || peer.Kind != runtime.PeerUser || peer.ID <= 0 || peer.ID == selfID || senderID <= 0 || senderID == selfID || isBot {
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
		if errors.Is(err, appstore.ErrPMPeerLimitExceeded) {
			if p.logger != nil {
				p.logger.Warn("pmpermit peer limit reached; suppressing new peer locally without warning", zap.Int64("peer_id", senderID))
			}
			return false, nil
		}
		if p.logger != nil {
			p.logger.Warn("pmpermit record warning failed", zap.Error(err))
		}
		return false, err
	}

	switch st.Status {
	case appstore.PMStatusApproved:
		return true, nil
	case appstore.PMStatusBlocked:
		// Locally suppressed peer: enforce Final Notice -> Persist notice_sent -> Telegram contacts.block.
		// If notice fails, hold Telegram block until .pmpermit retry succeeds.
		if st.BlockNoticeStatus == appstore.BlockNoticePending {
			sent := p.executeFinalBlockNotice(ctx, selfID, senderID, nowUnix, func(nCtx context.Context, text string) error {
				if getResponder == nil {
					return errors.New("pmpermit: nil responder getter")
				}
				resp, rErr := getResponder()
				if rErr != nil {
					return rErr
				}
				if resp == nil {
					return errors.New("pmpermit: nil responder")
				}
				_, sErr := resp.Reply(nCtx, text)
				return sErr
			})
			if !sent {
				return false, nil
			}
			st.BlockNoticeStatus = appstore.BlockNoticeSent
		}
		if st.BlockNoticeStatus == appstore.BlockNoticeFailed {
			// Hold Telegram block until explicit .pmpermit retry sends the final notice.
			return false, nil
		}
		if st.TelegramBlockStatus == appstore.TGBlockPending && p.blocker != nil {
			var resolvedPeer tg.InputPeerClass
			if getResponder != nil {
				if resp, rErr := getResponder(); rErr == nil && resp != nil {
					if ipProvider, ok := resp.(interface{ InputPeer() tg.InputPeerClass }); ok {
						if validPeer, vErr := validateInputPeerUser(ipProvider.InputPeer(), senderID); vErr == nil {
							resolvedPeer = validPeer
						}
					}
				}
			}
			p.executeTelegramBlockWithPeer(ctx, selfID, senderID, nowUnix, resolvedPeer)
		}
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

// OnOutgoingPM auto-approves a non-self PeerUser destination when the owner
// sends a new outgoing private message and both PMPermit and autoapprove are
// enabled. Persist-first and idempotent on update replay.
func (p *PMPermitController) OnOutgoingPM(ctx context.Context, selfID int64, peer runtime.PeerKey) error {
	if p == nil || selfID <= 0 || peer.Kind != runtime.PeerUser || peer.ID <= 0 || peer.ID == selfID {
		return nil
	}
	res, ok := p.reg.LookupCommand("pmpermit")
	if !ok || !res.Enabled {
		return nil
	}

	cfg, found, err := p.store.GetPMConfig(ctx, selfID)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit auto-approve config load failed", zap.Error(err))
		}
		return err
	}
	if !found || !cfg.Enabled || !cfg.AutoApprove {
		return nil
	}

	nowUnix := p.nowFn().Unix()
	cur, peerFound, err := p.store.GetPMPeer(ctx, selfID, peer.ID, nowUnix)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit auto-approve peer lookup failed", zap.Error(err))
		}
		return err
	}
	if peerFound && (cur.Status == appstore.PMStatusApproved || cur.Status == appstore.PMStatusBlocked) {
		return nil
	}

	if _, err := p.store.ApprovePMPeerIfNotBlocked(ctx, selfID, peer.ID, nowUnix, appstore.DefaultPMPeerTTL); err != nil {
		if errors.Is(err, appstore.ErrPMPeerLimitExceeded) {
			if p.logger != nil {
				p.logger.Warn("pmpermit auto-approve skipped: peer limit reached", zap.Int64("peer_id", peer.ID))
			}
			return nil
		}
		if p.logger != nil {
			p.logger.Warn("pmpermit auto-approve persist failed", zap.Error(err))
		}
		return err
	}
	return nil
}

func formatPMStatus(st appstore.PMPeerStatus) string {
	if st == appstore.PMStatusBlocked {
		return "suppressed"
	}
	return string(st)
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

func validateInputPeerUser(peer tg.InputPeerClass, expectedUserID int64) (*tg.InputPeerUser, error) {
	if expectedUserID <= 0 {
		return nil, errors.New("pmpermit: invalid user id")
	}
	userPeer, ok := peer.(*tg.InputPeerUser)
	if !ok || userPeer == nil {
		return nil, errors.New("pmpermit: resolved peer is not a valid InputPeerUser")
	}
	if userPeer.UserID != expectedUserID {
		return nil, errors.New("pmpermit: resolved peer user_id mismatch")
	}
	if userPeer.AccessHash == 0 {
		return nil, errors.New("pmpermit: resolved peer access_hash must be non-zero")
	}
	return userPeer, nil
}

func (p *PMPermitController) resolveUserInputPeer(ctx context.Context, userID int64) (tg.InputPeerClass, error) {
	if userID <= 0 {
		return nil, errors.New("pmpermit: invalid user id")
	}
	if p.resolveUser == nil {
		return nil, errors.New("pmpermit: user peer resolver not configured")
	}
	resolved, err := p.resolveUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return validateInputPeerUser(resolved, userID)
}

func (p *PMPermitController) resolveBlockedUserInputPeer(ctx context.Context, userID int64) (tg.InputPeerClass, error) {
	if p.resolveBlockedUser != nil {
		resolved, err := p.resolveBlockedUser(ctx, userID)
		if err == nil {
			if validPeer, vErr := validateInputPeerUser(resolved, userID); vErr == nil {
				return validPeer, nil
			}
		} else if p.resolveUser == nil {
			return nil, err
		}
	}
	return p.resolveUserInputPeer(ctx, userID)
}

func (p *PMPermitController) executeTelegramBlock(ctx context.Context, selfID, peerID, nowUnix int64) (bool, string) {
	return p.executeTelegramBlockWithPeer(ctx, selfID, peerID, nowUnix, nil)
}

func (p *PMPermitController) executeTelegramBlockWithPeer(ctx context.Context, selfID, peerID, nowUnix int64, inputPeer tg.InputPeerClass) (bool, string) {
	claimToken := fmt.Sprintf("%d-%d", nowUnix, p.claimSeq.Add(1))
	claimed, err := p.store.ClaimPMTelegramBlock(ctx, selfID, peerID, nowUnix, claimToken)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram block claim failed", zap.Int64("peer_id", peerID), zap.Error(err))
		}
		return false, "claim_failed"
	}
	if !claimed {
		return false, "already_claimed"
	}

	var validPeer *tg.InputPeerUser
	if inputPeer != nil {
		validPeer, err = validateInputPeerUser(inputPeer, peerID)
	} else {
		var resolved tg.InputPeerClass
		resolved, err = p.resolveUserInputPeer(ctx, peerID)
		if err == nil {
			validPeer, err = validateInputPeerUser(resolved, peerID)
		}
	}
	if err != nil {
		safeErr := sanitizeTGError(err)
		if _, fErr := p.store.FinishPMTelegramBlock(ctx, selfID, peerID, claimToken, appstore.TGBlockFailed, p.nowFn().Unix(), safeErr); fErr != nil && p.logger != nil {
			p.logger.Warn("pmpermit telegram block peer resolve failed and persist failed", zap.Int64("peer_id", peerID), zap.String("err_category", safeErr), zap.Error(err), zap.NamedError("persist_error", fErr))
		} else if p.logger != nil {
			p.logger.Warn("pmpermit telegram block peer resolve failed", zap.Int64("peer_id", peerID), zap.String("err_category", safeErr), zap.Error(err))
		}
		return false, safeErr
	}
	rpcCtx, cancel := context.WithTimeout(ctx, pmExternalRPCTimeout)
	defer cancel()
	if err := p.blocker.BlockUser(rpcCtx, validPeer); err != nil {
		safeErr := sanitizeTGError(err)
		if _, fErr := p.store.FinishPMTelegramBlock(ctx, selfID, peerID, claimToken, appstore.TGBlockFailed, p.nowFn().Unix(), safeErr); fErr != nil && p.logger != nil {
			p.logger.Warn("pmpermit telegram block failed and persist failed", zap.Int64("peer_id", peerID), zap.String("err", safeErr), zap.NamedError("persist_error", fErr))
		} else if p.logger != nil {
			p.logger.Warn("pmpermit telegram block failed", zap.Int64("peer_id", peerID), zap.String("err", safeErr))
		}
		return false, safeErr
	}
	updated, err := p.store.FinishPMTelegramBlock(ctx, selfID, peerID, claimToken, appstore.TGBlockBlocked, p.nowFn().Unix(), "")
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram block succeeded but persist failed", zap.Int64("peer_id", peerID), zap.Error(err))
		}
		return false, "persist_failed"
	}
	if !updated {
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram block completion skipped due to state transition", zap.Int64("peer_id", peerID))
		}
		return false, "stale_claim"
	}
	if p.logger != nil {
		p.logger.Info("pmpermit telegram block confirmed", zap.Int64("peer_id", peerID))
	}
	return true, ""
}

func (p *PMPermitController) handleUnblockCommand(c *runtime.CommandContext, targetID, nowUnix int64) error {
	if p.blocker == nil {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Telegram unblock is not configured.")
		return rErr
	}
	claimToken := fmt.Sprintf("unblock-%d-%d", nowUnix, p.claimSeq.Add(1))
	if _, err := p.store.BeginPMUnblock(c.Ctx, c.SelfID, targetID, nowUnix, claimToken); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Peer %d is not locally blocked (or unblock is already in progress).", targetID))
			return rErr
		}
		return p.replyStoreError(c, "begin unblock", err)
	}
	var inputPeer tg.InputPeerClass
	if c.Peer.Kind == runtime.PeerUser && c.Peer.ID == targetID {
		if ipProvider, ok := c.Responder.(interface{ InputPeer() tg.InputPeerClass }); ok {
			if validPeer, vErr := validateInputPeerUser(ipProvider.InputPeer(), targetID); vErr == nil {
				inputPeer = validPeer
			}
		}
	}
	var err error
	if inputPeer == nil {
		inputPeer, err = p.resolveBlockedUserInputPeer(c.Ctx, targetID)
	}
	if err != nil {
		safeErr := sanitizeTGError(err)
		updated, stateErr := p.store.FailPMUnblock(c.Ctx, c.SelfID, targetID, claimToken, p.nowFn().Unix(), safeErr)
		if stateErr != nil {
			if p.logger != nil {
				p.logger.Warn("pmpermit telegram unblock peer resolution failed and state persist failed", zap.Int64("peer_id", targetID), zap.String("err_category", safeErr), zap.Error(err), zap.NamedError("state_error", stateErr))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock failed for peer %d (%s), and saving the failure state also failed. Local suppression remains active; retry after the pending operation expires.", targetID, safeErr))
			return rErr
		}
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram unblock peer resolve failed", zap.Int64("peer_id", targetID), zap.String("err_category", safeErr), zap.Bool("state_updated", updated), zap.Error(err))
		}
		if !updated {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock attempt for peer %d was superseded by a newer operation.", targetID))
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock failed for peer %d (%s); local suppression remains active.", targetID, safeErr))
		return rErr
	}
	rpcCtx, cancel := context.WithTimeout(c.Ctx, pmExternalRPCTimeout)
	defer cancel()
	if err := p.blocker.UnblockUser(rpcCtx, inputPeer); err != nil && !isAlreadyUnblockedError(err) {
		safeErr := sanitizeTGError(err)
		updated, stateErr := p.store.FailPMUnblock(c.Ctx, c.SelfID, targetID, claimToken, p.nowFn().Unix(), safeErr)
		if stateErr != nil {
			if p.logger != nil {
				p.logger.Warn("pmpermit telegram unblock failed and state persist failed", zap.Int64("peer_id", targetID), zap.String("err_category", safeErr), zap.Error(err), zap.Error(stateErr))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock failed for peer %d (%s), and saving the failure state also failed. Local suppression remains active; retry after the pending operation expires.", targetID, safeErr))
			return rErr
		}
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram unblock failed", zap.Int64("peer_id", targetID), zap.String("err_category", safeErr), zap.Bool("state_updated", updated), zap.Error(err))
		}
		if !updated {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock attempt for peer %d was superseded by a newer operation.", targetID))
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock failed for peer %d (%s); local suppression remains active.", targetID, safeErr))
		return rErr
	}
	completed, err := p.store.CompletePMUnblock(c.Ctx, c.SelfID, targetID, claimToken, p.nowFn().Unix())
	if err != nil {
		marked, markErr := p.store.MarkPMUnblockPersistFailed(c.Ctx, c.SelfID, targetID, claimToken, p.nowFn().Unix())
		if p.logger != nil {
			p.logger.Warn("pmpermit telegram unblock succeeded but complete persist failed", zap.Int64("peer_id", targetID), zap.Error(err), zap.Bool("recovery_marker_saved", marked), zap.NamedError("recovery_marker_error", markErr))
		}
		if markErr != nil {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock was sent for peer %d, but saving local recovery state also failed. Local suppression remains active; retry after the pending operation expires.", targetID))
			return rErr
		}
		if !marked {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock attempt for peer %d was superseded by a newer operation.", targetID))
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock was sent for peer %d, but saving local reset failed; run .pmpermit unblock %d again to reconcile.", targetID, targetID))
		return rErr
	}
	if !completed {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram unblock attempt for peer %d was superseded by a newer operation.", targetID))
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Unblocked peer %d on Telegram and reset local PM Permit status to pending.", targetID))
	return rErr
}

func (p *PMPermitController) executeFinalBlockNotice(ctx context.Context, selfID, peerID, nowUnix int64, sendNotice func(context.Context, string) error) bool {
	claimToken := fmt.Sprintf("notice-%d-%d", nowUnix, p.claimSeq.Add(1))
	claimed, err := p.store.ClaimPMBlockNotice(ctx, selfID, peerID, nowUnix, claimToken)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("pmpermit final block notice claim failed", zap.Int64("peer_id", peerID), zap.Error(err))
		}
		return false
	}
	if !claimed {
		return false
	}
	rpcCtx, cancel := context.WithTimeout(ctx, pmExternalRPCTimeout)
	defer cancel()
	if err := sendNotice(rpcCtx, finalBlockNoticeForLocale(p.locale)); err != nil {
		safeErr := sanitizeTGError(err)
		if _, fErr := p.store.FinishPMBlockNotice(ctx, selfID, peerID, claimToken, appstore.BlockNoticeFailed, p.nowFn().Unix(), safeErr); fErr != nil && p.logger != nil {
			p.logger.Warn("pmpermit final block notice send failed and persist failed", zap.Int64("peer_id", peerID), zap.String("err_category", safeErr), zap.Error(err), zap.NamedError("persist_error", fErr))
		} else if p.logger != nil {
			p.logger.Warn("pmpermit final block notice send failed", zap.Int64("peer_id", peerID), zap.String("err_category", safeErr), zap.Error(err))
		}
		return false
	}
	updated, err := p.store.FinishPMBlockNotice(ctx, selfID, peerID, claimToken, appstore.BlockNoticeSent, p.nowFn().Unix(), "")
	if err != nil || !updated {
		if p.logger != nil {
			p.logger.Warn("pmpermit final block notice sent but persist failed", zap.Int64("peer_id", peerID), zap.Bool("updated", updated), zap.Error(err))
		}
		return false
	}
	return true
}

func (p *PMPermitController) handleRetryCommand(c *runtime.CommandContext, targetID, nowUnix int64) error {
	if p.blocker == nil {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Telegram block is not configured.")
		return rErr
	}
	st, ok, err := p.store.GetPMPeer(c.Ctx, c.SelfID, targetID, nowUnix)
	if err != nil {
		return p.replyStoreError(c, "load peer for retry", err)
	}
	if !ok || st.Status != appstore.PMStatusBlocked {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Peer %d is not locally blocked.", targetID))
		return rErr
	}
	needNotice := st.BlockNoticeStatus == appstore.BlockNoticeFailed || st.BlockNoticeStatus == appstore.BlockNoticePending
	needBlock := st.TelegramBlockStatus == appstore.TGBlockFailed || st.TelegramBlockStatus == appstore.TGBlockPending
	if !needNotice && !needBlock {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Peer %d has notice=%s, tg=%s; nothing to retry.", targetID, st.BlockNoticeStatus, st.TelegramBlockStatus))
		return rErr
	}
	if needNotice {
		sent := p.executeFinalBlockNotice(c.Ctx, c.SelfID, targetID, nowUnix, func(nCtx context.Context, text string) error {
			if c.Peer.Kind == runtime.PeerUser && c.Peer.ID == targetID {
				_, sErr := c.Responder.Reply(nCtx, text)
				return sErr
			}
			if p.noticeAPI == nil {
				return errors.New("pmpermit: notice API not configured")
			}
			inputPeer, rErr := p.resolveUserInputPeer(nCtx, targetID)
			if rErr != nil {
				return rErr
			}
			resp, rErr := runtime.NewTGResponder(runtime.TGResponderConfig{
				API:       p.noticeAPI,
				InputPeer: inputPeer,
				Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: targetID},
				OnSent:    p.onNoticeSent,
			})
			if rErr != nil {
				return rErr
			}
			_, sErr := resp.Reply(nCtx, text)
			return sErr
		})
		if !sent {
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Final block notice retry failed for peer %d; Telegram block held and local suppression remains active.", targetID))
			return rErr
		}
	}
	okBlock, safeErr := p.executeTelegramBlock(c.Ctx, c.SelfID, targetID, nowUnix)
	if !okBlock {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram block retry failed for peer %d (%s); local suppression remains active.", targetID, safeErr))
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Telegram block confirmed for peer %d.", targetID))
	return rErr
}

func isAlreadyUnblockedError(err error) bool {
	return tgerr.Is(err, "USER_NOT_BLOCKED")
}

func sanitizeTGError(err error) string {
	if err == nil {
		return ""
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return rpcErr.Type
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "rpc_error"
}
