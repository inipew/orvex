package builtin

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
)

// ClassAOrchestratorConfig configures the single Class A update orchestrator
// passed to runtime.DispatcherConfig.ClassAHandler.
type ClassAOrchestratorConfig struct {
	SelfID      int64
	Prefixes    []string
	Registry    *plugins.Registry
	API         runtime.TGResponderAPI
	TaskTracker *runtime.TaskTracker
	Logger      *zap.Logger
	// ResolvePeer optionally resolves an InputPeerClass when Entities does not
	// carry the peer's access_hash (e.g. from peerstore).
	ResolvePeer func(ctx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error)
}

// NewClassAHandler returns the single ClassAHandler orchestrator that parses
// commands from WorkItems, builds an immutable CommandContext with a monotonic
// DispatchedAt timestamp captured at update processing entry, and executes
// commands exclusively through Registry.ExecuteCommand.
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

	return func(ctx context.Context, w runtime.WorkItem) error {
		// Capture monotonic dispatch timestamp at the start of update processing.
		dispatchedAt := time.Now()

		upd, ok := w.Update.(*tg.UpdateNewMessage)
		if !ok || upd == nil {
			return nil
		}
		msg, ok := upd.Message.(*tg.Message)
		if !ok || msg == nil || msg.Message == "" {
			return nil
		}

		// Extract command name first, then parse arguments/flags against its FlagSpecs.
		cmdName := runtime.ExtractCommandName(msg.Message, prefixes)
		if cmdName == "" {
			return nil
		}
		res, ok := cfg.Registry.LookupCommand(cmdName)
		if !ok {
			return nil
		}
		parsed, err := runtime.ParseCommand(msg.Message, prefixes, res.Command.Flags)
		if err != nil {
			return err
		}

		inputPeer, err := resolveInputPeer(ctx, w, cfg.ResolvePeer)
		if err != nil || inputPeer == nil {
			return err
		}

		resp, err := runtime.NewTGResponder(runtime.TGResponderConfig{
			API:          cfg.API,
			InputPeer:    inputPeer,
			Peer:         w.Peer,
			TriggerMsgID: msg.ID,
			IsOutgoing:   msg.Out,
			TaskTracker:  cfg.TaskTracker,
		})
		if err != nil {
			return err
		}

		senderID := runtime.SenderIDFromMessage(msg)
		cmdCtx := runtime.NewCommandContext(runtime.CommandContextParams{
			Ctx:          ctx,
			SelfID:       cfg.SelfID,
			Peer:         w.Peer,
			SenderID:     senderID,
			MessageID:    msg.ID,
			IsOutgoing:   msg.Out,
			ChatTitle:    extractChatTitle(w.Peer, w.Entities),
			IsBotSender:  isBotUser(senderID, w.Entities),
			Parsed:       parsed,
			RawText:      msg.Message,
			Entities:     w.Entities,
			DispatchedAt: dispatchedAt,
			Responder:    resp,
			Logger:       cfg.Logger,
		})

		err = cfg.Registry.ExecuteCommand(cmdCtx)
		if errors.Is(err, plugins.ErrCommandNotFound) || errors.Is(err, plugins.ErrPluginDisabled) {
			return nil
		}
		return err
	}, nil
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
