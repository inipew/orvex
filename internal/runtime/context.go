package runtime

import (
	"context"
	"time"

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
