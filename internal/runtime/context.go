package runtime

import (
	"context"

	"go.uber.org/zap"
)

// CommandContext is the immutable request-scoped context constructed for a
// dispatched command invocation.
type CommandContext struct {
	Ctx         context.Context
	SelfID      int64
	Peer        PeerKey
	SenderID    int64
	MessageID   int
	IsOutgoing  bool
	ChatTitle   string
	IsBotSender bool
	Command     string
	Prefix      string
	Args        []string
	Flags       map[string]FlagValue
	RawText     string
	Entities    EntityContext
	Responder   Responder
	Logger      *zap.Logger

	outcome commandOutcome
}
