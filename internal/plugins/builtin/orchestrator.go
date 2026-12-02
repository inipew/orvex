package builtin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
)

// ProvenanceStore durably records and queries ORVEX-originated outgoing messages
// so provenance survives process restarts and in-memory cache evictions.
type ProvenanceStore interface {
	RecordBotSentMessage(ctx context.Context, ownerUserID int64, peerKind int, peerID int64, msgID int, sentAt int64) error
	IsBotSentMessage(ctx context.Context, ownerUserID int64, peerKind int, peerID int64, msgID int) (bool, error)
}

// ClassAOrchestratorConfig configures the single Class A update orchestrator
// passed to runtime.DispatcherConfig.ClassAHandler.
type ClassAOrchestratorConfig struct {
	SelfID      int64
	Prefixes    []string
	Registry    *plugins.Registry
	API         runtime.TGResponderAPI
	TaskTracker *runtime.TaskTracker
	Logger      *zap.Logger
	AFK         *AFKController
	PMPermit    *PMPermitController
	Provenance  ProvenanceStore
	// ResolvePeer optionally resolves an InputPeerClass when Entities does not
	// carry the peer's access_hash (e.g. from peerstore).
	ResolvePeer func(ctx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error)
}

// NewClassAHandler returns the single ClassAHandler orchestrator that enforces
// P3-A passive-message and command ordering, builds an immutable CommandContext
// with a monotonic DispatchedAt timestamp captured at update processing entry,
// and executes commands exclusively through Registry.ExecuteCommand.
func NewClassAHandler(cfg ClassAOrchestratorConfig) (func(context.Context, runtime.WorkItem) error, error) {
	if cfg.Registry == nil {
		return nil, errors.New("builtin: registry must not be nil")
	}
	if cfg.API == nil {
		return nil, errors.New("builtin: responder API must not be nil")
	}
	prefixes := cfg.Prefixes
	if len(prefixes) == 0 {
		prefixes = []string{"."}
	}
	botSent := newBotSentTracker(1024)
	recordBotSent := func(peer runtime.PeerKey, msgID int) {
		botSent.Record(peer, msgID)
		if cfg.Provenance != nil {
			writeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := cfg.Provenance.RecordBotSentMessage(writeCtx, cfg.SelfID, int(peer.Kind), peer.ID, msgID, time.Now().Unix()); err != nil && cfg.Logger != nil {
				cfg.Logger.Warn("failed to durably record bot-sent provenance", zap.Error(err))
			}
		}
	}
	if cfg.PMPermit != nil && cfg.API != nil {
		cfg.PMPermit.SetNoticeAPI(cfg.API, recordBotSent)
	}

	return func(ctx context.Context, w runtime.WorkItem) error {
		// Capture monotonic dispatch timestamp at the start of update processing.
		dispatchedAt := time.Now()

		msg := extractNewMessage(w.Update)
		if msg == nil {
			return nil
		}

		senderID := runtime.SenderIDFromMessage(msg)
		if msg.Out && cfg.SelfID > 0 {
			// Normalize outgoing owner identity across private, group, and channel scopes.
			senderID = cfg.SelfID
		}
		isOwner := senderID == cfg.SelfID && cfg.SelfID > 0
		isBot := isBotUser(senderID, w.Entities)

		cmdName := ""
		if msg.Message != "" {
			cmdName = runtime.ExtractCommandName(msg.Message, prefixes)
		}

		var cachedResp runtime.Responder
		getResponder := func() (runtime.Responder, error) {
			if cachedResp != nil {
				return cachedResp, nil
			}
			inputPeer, err := resolveInputPeer(ctx, w, cfg.ResolvePeer)
			if err != nil {
				return nil, err
			}
			if inputPeer == nil {
				return nil, errors.New("builtin: unable to resolve InputPeer")
			}
			resp, err := runtime.NewTGResponder(runtime.TGResponderConfig{
				API:          cfg.API,
				InputPeer:    inputPeer,
				Peer:         w.Peer,
				TriggerMsgID: msg.ID,
				IsOutgoing:   msg.Out,
				RPCTimeout:   0,
				TaskTracker:  cfg.TaskTracker,
				OnSent:       recordBotSent,
			})
			if err != nil {
				return nil, err
			}
			cachedResp = resp
			return resp, nil
		}

		if isOwner {
			isBotSent := false
			if msg.Out {
				isBotSent = botSent.IsBotSent(w.Peer, msg.ID)
				if !isBotSent && cfg.Provenance != nil {
					durableHit, err := cfg.Provenance.IsBotSentMessage(ctx, cfg.SelfID, int(w.Peer.Kind), w.Peer.ID, msg.ID)
					if err != nil {
						return err
					}
					if durableHit {
						isBotSent = true
						botSent.Record(w.Peer, msg.ID)
					}
				}
			}
			if msg.Out && !isBotSent && cfg.PMPermit != nil {
				if err := cfg.PMPermit.OnOutgoingPM(ctx, cfg.SelfID, w.Peer); err != nil {
					return err
				}
			}
			if cfg.AFK != nil {
				if msg.Out && !isBotSent {
					cfg.AFK.RecordOwnerMessage(w.Peer, msg.ID)
				}
				// Clear AFK on manual outgoing owner activity except the .afk command
				// itself and ORVEX-originated automatic replies.
				if msg.Out && !isBotSent && cmdName != "afk" {
					cleared, notify, err := cfg.AFK.OnOwnerActivity(ctx, cfg.SelfID)
					if err != nil {
						return err
					}
					if cleared && notify {
						cfg.AFK.SendReturnNotification(ctx, w.Peer, getResponder)
					}
				}
			}
		} else {
			// Incoming private message: PM Permit runs BEFORE command execution or AFK.
			if w.Peer.Kind == runtime.PeerUser && cfg.PMPermit != nil {
				allowed, err := cfg.PMPermit.CheckIncomingPM(ctx, cfg.SelfID, senderID, msg.ID, isBot, w.Peer, getResponder)
				if err != nil || !allowed {
					return err
				}
			}
		}

		if cmdName != "" {
			if res, found := cfg.Registry.LookupCommand(cmdName); found {
				parsed, err := runtime.ParseCommand(msg.Message, prefixes, res.Command.Flags)
				if err != nil {
					if isExpectedCommandError(err) {
						if cfg.Logger != nil {
							cfg.Logger.Debug("ignored expected command parse error", zap.String("command", cmdName), zap.Error(err))
						}
						return nil
					}
					return err
				}
				resp, err := getResponder()
				if err != nil {
					return err
				}
				cmdCtx := runtime.NewCommandContext(runtime.CommandContextParams{
					Ctx:          ctx,
					SelfID:       cfg.SelfID,
					Peer:         w.Peer,
					SenderID:     senderID,
					MessageID:    msg.ID,
					IsOutgoing:   msg.Out,
					ChatTitle:    extractChatTitle(w.Peer, w.Entities),
					IsBotSender:  isBot,
					Parsed:       parsed,
					RawText:      msg.Message,
					Entities:     w.Entities,
					DispatchedAt: dispatchedAt,
					Responder:    resp,
					Logger:       cfg.Logger,
				})
				err = cfg.Registry.ExecuteCommand(cmdCtx)
				if isExpectedCommandError(err) {
					return nil
				}
				return err
			}
		}

		// Passive AFK auto-reply for non-owner, non-command messages.
		if !isOwner && !isBot && cfg.AFK != nil {
			if w.Peer.Kind == runtime.PeerUser || ((w.Peer.Kind == runtime.PeerChat || w.Peer.Kind == runtime.PeerChannel) && isMentionOrReplyToOwner(msg, w.Peer, cfg.SelfID, cfg.AFK)) {
				return cfg.AFK.OnIncomingMessage(ctx, cfg.SelfID, w.Peer, getResponder)
			}
		}
		return nil
	}, nil
}

func extractNewMessage(u tg.UpdateClass) *tg.Message {
	var raw tg.MessageClass
	switch v := u.(type) {
	case *tg.UpdateNewMessage:
		if v == nil {
			return nil
		}
		raw = v.Message
	case *tg.UpdateNewChannelMessage:
		if v == nil {
			return nil
		}
		raw = v.Message
	default:
		return nil
	}
	msg, ok := raw.(*tg.Message)
	if !ok || msg == nil {
		return nil
	}
	return msg
}

func isExpectedCommandError(err error) bool {
	return errors.Is(err, runtime.ErrUnauthorized) ||
		errors.Is(err, runtime.ErrScopeDenied) ||
		errors.Is(err, runtime.ErrAdminRequired) ||
		errors.Is(err, runtime.ErrNotACommand) ||
		errors.Is(err, runtime.ErrUnterminatedQuote) ||
		errors.Is(err, runtime.ErrUnknownFlag) ||
		errors.Is(err, runtime.ErrDuplicateFlag) ||
		errors.Is(err, runtime.ErrMissingFlagValue) ||
		errors.Is(err, plugins.ErrCommandNotFound) ||
		errors.Is(err, plugins.ErrPluginDisabled)
}

func isMentionOrReplyToOwner(msg *tg.Message, peer runtime.PeerKey, selfID int64, afk *AFKController) bool {
	if msg == nil {
		return false
	}
	if msg.Mentioned {
		return true
	}
	hdr, ok := msg.ReplyTo.(*tg.MessageReplyHeader)
	if !ok || hdr == nil {
		return false
	}
	if selfID > 0 {
		if replyFrom, ok := hdr.GetReplyFrom(); ok {
			if fromUser, ok := replyFrom.FromID.(*tg.PeerUser); ok && fromUser != nil && fromUser.UserID == selfID {
				return true
			}
		}
	}
	return hdr.ReplyToMsgID > 0 && afk != nil && afk.IsOwnerMessage(peer, hdr.ReplyToMsgID)
}

func resolveInputPeer(
	ctx context.Context,
	w runtime.WorkItem,
	fallback func(context.Context, runtime.WorkItem) (tg.InputPeerClass, error),
) (tg.InputPeerClass, error) {
	switch w.Peer.Kind {
	case runtime.PeerUser:
		for _, u := range w.Entities.Users {
			if user, ok := u.(*tg.User); ok && user != nil && user.ID == w.Peer.ID {
				return &tg.InputPeerUser{UserID: user.ID, AccessHash: user.AccessHash}, nil
			}
		}
	case runtime.PeerChat:
		return &tg.InputPeerChat{ChatID: w.Peer.ID}, nil
	case runtime.PeerChannel:
		for _, ch := range w.Entities.Chats {
			if channel, ok := ch.(*tg.Channel); ok && channel != nil && channel.ID == w.Peer.ID {
				return &tg.InputPeerChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}, nil
			}
		}
	}
	if fallback != nil {
		return fallback(ctx, w)
	}
	return nil, nil
}

func extractChatTitle(peer runtime.PeerKey, entities runtime.EntityContext) string {
	for _, ch := range entities.Chats {
		switch v := ch.(type) {
		case *tg.Chat:
			if v != nil && peer.Kind == runtime.PeerChat && v.ID == peer.ID {
				return strings.TrimSpace(v.Title)
			}
		case *tg.Channel:
			if v != nil && peer.Kind == runtime.PeerChannel && v.ID == peer.ID {
				return strings.TrimSpace(v.Title)
			}
		}
	}
	return ""
}

func isBotUser(userID int64, entities runtime.EntityContext) bool {
	if userID <= 0 {
		return false
	}
	for _, u := range entities.Users {
		if user, ok := u.(*tg.User); ok && user != nil && user.ID == userID {
			return user.Bot
		}
	}
	return false
}

// botSentTracker is an in-memory, best-effort bounded provenance cache of
// (peer, msgID) pairs sent via TGResponder.Reply. It is safe for concurrent
// access and prevents in-process Out=true update echoes and replays within the
// bounded capacity (1024 entries) from being treated as manual owner activity;
// entries are not persisted across process restarts and oldest entries are
// evicted once capacity is exceeded.
type botSentTracker struct {
	mu    sync.Mutex
	cap   int
	ring  []ownerMsgKey
	index map[ownerMsgKey]struct{}
}

func newBotSentTracker(capacity int) *botSentTracker {
	if capacity <= 0 {
		capacity = 1024
	}
	return &botSentTracker{
		cap:   capacity,
		index: make(map[ownerMsgKey]struct{}, capacity),
	}
}

func (b *botSentTracker) Record(peer runtime.PeerKey, msgID int) {
	if b == nil || msgID <= 0 {
		return
	}
	key := ownerMsgKey{peer: peer, msgID: msgID}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.index[key]; exists {
		return
	}
	if len(b.ring) >= b.cap {
		evict := b.ring[0]
		copy(b.ring, b.ring[1:])
		b.ring[len(b.ring)-1] = key
		delete(b.index, evict)
	} else {
		b.ring = append(b.ring, key)
	}
	b.index[key] = struct{}{}
}

func (b *botSentTracker) IsBotSent(peer runtime.PeerKey, msgID int) bool {
	if b == nil || msgID <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.index[ownerMsgKey{peer: peer, msgID: msgID}]
	return ok
}
