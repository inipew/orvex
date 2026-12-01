package runtime

import (
	"context"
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

// NewCommandContext constructs a CommandContext and ensures DispatchedAt is
// populated with a monotonic timestamp if the caller did not supply one.
func NewCommandContext(p CommandContextParams) *CommandContext {
	ts := p.DispatchedAt
	if ts.IsZero() {
		ts = time.Now()
	}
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
		Args:         p.Parsed.Args,
		Flags:        p.Parsed.Flags,
		RawText:      p.RawText,
		Entities:     p.Entities,
		DispatchedAt: ts,
		Responder:    p.Responder,
		Logger:       p.Logger,
	}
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
