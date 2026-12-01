package runtime

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

// CommandContext is the immutable request-scoped context constructed for a
// dispatched command invocation.
type CommandContext struct {
	Ctx          context.Context
	SelfID       int64
	Peer         PeerKey
	SenderID     int64
	MessageID    int
	IsOutgoing   bool
	ChatTitle    string
	IsBotSender  bool
	Command      string
	Prefix       string
	Args         []string
	Flags        map[string]FlagValue
	RawText      string
	Entities     EntityContext
	DispatchedAt time.Time
	Responder    Responder
	Logger       *zap.Logger

	outcome commandOutcome
}

// CommandContextParams configures construction of an immutable CommandContext.
type CommandContextParams struct {
	Ctx          context.Context
	SelfID       int64
	Peer         PeerKey
	SenderID     int64
	MessageID    int
	IsOutgoing   bool
	ChatTitle    string
	IsBotSender  bool
	Parsed       ParseResult
	RawText      string
	Entities     EntityContext
	DispatchedAt time.Time
	Responder    Responder
	Logger       *zap.Logger
}

// NewCommandContext constructs a CommandContext with defensive copies of
// mutable slices/maps and ensures DispatchedAt is populated with a monotonic
// timestamp if the caller did not supply one.
func NewCommandContext(p CommandContextParams) *CommandContext {
	ts := p.DispatchedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	var flagsCopy map[string]FlagValue
	if p.Parsed.Flags != nil {
		flagsCopy = make(map[string]FlagValue, len(p.Parsed.Flags))
		for k, v := range p.Parsed.Flags {
			v.Values = slices.Clone(v.Values)
			flagsCopy[k] = v
		}
	}
	entitiesCopy := p.Entities
	entitiesCopy.Users = slices.Clone(p.Entities.Users)
	entitiesCopy.Chats = slices.Clone(p.Entities.Chats)

	return &CommandContext{
		Ctx:          p.Ctx,
		SelfID:       p.SelfID,
		Peer:         p.Peer,
		SenderID:     p.SenderID,
		MessageID:    p.MessageID,
		IsOutgoing:   p.IsOutgoing,
		ChatTitle:    p.ChatTitle,
		IsBotSender:  p.IsBotSender,
		Command:      p.Parsed.Command,
		Prefix:       p.Parsed.Prefix,
		Args:         slices.Clone(p.Parsed.Args),
		Flags:        flagsCopy,
		RawText:      p.RawText,
		Entities:     entitiesCopy,
		DispatchedAt: ts,
		Responder:    p.Responder,
		Logger:       p.Logger,
	}
}

// CloneFlags returns a deep copy of flags for safe downstream inspection.
func CloneFlags(flags map[string]FlagValue) map[string]FlagValue {
	if flags == nil {
		return nil
	}
	out := maps.Clone(flags)
	for k, v := range out {
		v.Values = slices.Clone(v.Values)
		out[k] = v
	}
	return out
}

// SenderIDFromMessage extracts the effective sender user ID from a Telegram
// message, falling back to PeerUser when FromID is omitted in private chats.
func SenderIDFromMessage(msg *tg.Message) int64 {
	if msg == nil {
		return 0
	}
	if from, ok := msg.FromID.(*tg.PeerUser); ok && from != nil {
		return from.UserID
	}
	if peer, ok := msg.PeerID.(*tg.PeerUser); ok && peer != nil {
		return peer.UserID
	}
	return 0
}
