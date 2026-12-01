package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
)

// HandlerFunc processes a CommandContext.
type HandlerFunc func(ctx *CommandContext) error

// Middleware wraps a HandlerFunc.
type Middleware func(next HandlerFunc) HandlerFunc

// Chain composes middlewares in order around handler once at startup.
func Chain(handler HandlerFunc, mws ...Middleware) HandlerFunc {
	wrapped := handler
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			wrapped = mws[i](wrapped)
		}
	}
	return wrapped
}

// Scope is a bitmask of allowed Telegram chat scopes for a command.
type Scope uint8

const (
	ScopePrivate Scope = 1 << iota
	ScopeGroup
	ScopeChannel
	ScopeBot

	ScopeAll = ScopePrivate | ScopeGroup | ScopeChannel | ScopeBot
)

// CommandPolicy declares authorization and scope requirements for a command.
type CommandPolicy struct {
	Name          string
	AllowedScopes Scope
	OwnerOnly     bool
	Public        bool
	OnlyAdmins    bool
}

// PolicyStore provides read-only authorization lookups (backed by appstore in P2-E).
type PolicyStore interface {
	IsChatDisabled(ctx context.Context, peer PeerKey) (bool, error)
	IsSudoUser(ctx context.Context, userID int64) (bool, error)
	IsSudoCommandAllowed(ctx context.Context, command string) (bool, error)
}

var (
	// ErrHandlerPanic indicates a command handler panicked and was recovered.
	ErrHandlerPanic = errors.New("runtime: command handler panicked")
	// ErrScopeDenied indicates the command is not allowed in the current chat scope.
	ErrScopeDenied = errors.New("runtime: command not allowed in this chat scope")
	// ErrUnauthorized indicates the sender lacks owner/sudo/public permission.
	ErrUnauthorized = errors.New("runtime: sender is not authorized for this command")
	// ErrAdminRequired indicates the sender lacks required admin privileges.
	ErrAdminRequired = errors.New("runtime: admin privileges required")
	// ErrInvalidCommandPolicy indicates contradictory or invalid CommandPolicy fields.
	ErrInvalidCommandPolicy = errors.New("runtime: invalid command policy")
)

// ValidateCommandPolicy checks that policy has no contradictory access flags.
func ValidateCommandPolicy(policy CommandPolicy) error {
	if policy.Public && policy.OwnerOnly {
		return fmt.Errorf("%w: Public and OwnerOnly cannot both be true", ErrInvalidCommandPolicy)
	}
	return nil
}

// RecoveryMW recovers panics inside downstream handlers and converts them to errors.
func RecoveryMW(logger *zap.Logger) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Error("command handler panic recovered",
							zap.String("command", c.Command),
							zap.Uint8("peer_kind", uint8(c.Peer.Kind)),
						)
					}
					err = fmt.Errorf("%w: %v", ErrHandlerPanic, rec)
				}
			}()
			return next(c)
		}
	}
}

type commandOutcome string

const (
	outcomeExecuted      commandOutcome = "executed"
	outcomeSkippedOptOut commandOutcome = "skipped_opt_out"
	outcomeFailed        commandOutcome = "failed"
)

// LoggingMW emits redacted structured command execution logs.
func LoggingMW(logger *zap.Logger) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) error {
			start := time.Now()
			err := next(c)
			if logger != nil {
				outcome := outcomeExecuted
				if err != nil {
					outcome = outcomeFailed
				} else if c != nil && c.outcome == outcomeSkippedOptOut {
					outcome = outcomeSkippedOptOut
				}
				fields := []zap.Field{
					zap.String("command", c.Command),
					zap.Uint8("peer_kind", uint8(c.Peer.Kind)),
					zap.String("outcome", string(outcome)),
					zap.Duration("duration", time.Since(start)),
				}
				switch outcome {
				case outcomeFailed:
					fields = append(fields, zap.Error(err))
					logger.Warn("command execution failed", fields...)
				case outcomeSkippedOptOut:
					logger.Debug("command skipped due to chat opt-out", fields...)
				default:
					logger.Info("command executed", fields...)
				}
			}
			return err
		}
	}
}

// ChatOptOutMW drops non-owner commands in chats opted out via "#noub" in the
// chat title or marked disabled in PolicyStore.
func ChatOptOutMW(store PolicyStore) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) error {
			if c.SenderID != c.SelfID {
				if strings.Contains(strings.ToLower(c.ChatTitle), "#noub") {
					c.outcome = outcomeSkippedOptOut
					return nil
				}
				if store != nil {
					disabled, err := store.IsChatDisabled(c.Ctx, c.Peer)
					if err != nil {
						return err
					}
					if disabled {
						c.outcome = outcomeSkippedOptOut
						return nil
					}
				}
			}
			return next(c)
		}
	}
}

// ScopeMW enforces CommandPolicy.AllowedScopes before authorization.
func ScopeMW(allowed Scope) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) error {
			var current Scope
			switch c.Peer.Kind {
			case PeerUser:
				if c.IsBotSender {
					current = ScopeBot
				} else {
					current = ScopePrivate
				}
			case PeerChat:
				current = ScopeGroup
			case PeerChannel:
				current = ScopeChannel
			default:
				current = 0
			}
			if current == 0 || (allowed&current) == 0 {
				return ErrScopeDenied
			}
			return next(c)
		}
	}
}

// AuthMW enforces owner vs. least-privilege sudo (addsudo + addscmd) vs. public access.
func AuthMW(policy CommandPolicy, store PolicyStore) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) error {
			if err := ValidateCommandPolicy(policy); err != nil {
				return err
			}
			if c.SenderID == c.SelfID && c.SelfID > 0 {
				return next(c)
			}
			if policy.OwnerOnly {
				return ErrUnauthorized
			}
			if policy.Public {
				return next(c)
			}
			if store == nil {
				return ErrUnauthorized
			}

			isSudo, err := store.IsSudoUser(c.Ctx, c.SenderID)
			if err != nil {
				return err
			}
			if !isSudo {
				return ErrUnauthorized
			}

			// Always check the canonical command policy.Name (never raw alias text).
			cmdName := policy.Name
			if cmdName == "" {
				cmdName = c.Command
			}
			allowed, err := store.IsSudoCommandAllowed(c.Ctx, cmdName)
			if err != nil {
				return err
			}
			if !allowed {
				return ErrUnauthorized
			}
			return next(c)
		}
	}
}

// AdminMW enforces CommandPolicy.OnlyAdmins using AdminCache.
func AdminMW(policy CommandPolicy, cache *AdminCache) Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *CommandContext) error {
			if !policy.OnlyAdmins {
				return next(c)
			}
			if cache == nil {
				return errors.New("runtime: AdminCache must not be nil for OnlyAdmins command")
			}
			ok, err := cache.IsAdmin(c.Ctx, c.Peer, c.SenderID)
			if err != nil {
				return err
			}
			if !ok {
				return ErrAdminRequired
			}
			return next(c)
		}
	}
}

// BuildCommandChain composes the standard Phase 2 middleware pipeline in fixed order:
// RecoveryMW -> LoggingMW -> ChatOptOutMW -> ScopeMW -> AuthMW -> AdminMW -> handler.
func BuildCommandChain(
	policy CommandPolicy,
	store PolicyStore,
	adminCache *AdminCache,
	logger *zap.Logger,
	handler HandlerFunc,
) HandlerFunc {
	return Chain(
		handler,
		RecoveryMW(logger),
		LoggingMW(logger),
		ChatOptOutMW(store),
		ScopeMW(policy.AllowedScopes),
		AuthMW(policy, store),
		AdminMW(policy, adminCache),
	)
}
