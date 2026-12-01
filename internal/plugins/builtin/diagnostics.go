package builtin

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/inipew/orvex/internal/observability"
	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
)

const (
	// DefaultLogsCommandLines is the default number of lines returned by logs.
	DefaultLogsCommandLines = 20
	// MaxLogsCommandLines caps the number of lines returned by logs.
	MaxLogsCommandLines = 50
)

// DiagnosticsConfig configures the compile-time diagnostics plugin.
type DiagnosticsConfig struct {
	AtomicLevel zap.AtomicLevel
	RingBuffer  *observability.RingBuffer
	TaskTracker *runtime.TaskTracker
}

// NewDiagnosticsPlugin constructs the compile-time diagnostics plugin
// (ping, id, info, logs, setlvl, cancel).
func NewDiagnosticsPlugin(cfg DiagnosticsConfig) (plugins.PluginDef, error) {
	return plugins.PluginDef{
		Name:           "diagnostics",
		Description:    "Runtime diagnostics, log inspection, and cooperative task cancellation",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "ping",
				Aliases:     []string{"p"},
				Description: "Report local command dispatch processing latency",
				Usage:       "ping",
				Policy: runtime.CommandPolicy{
					Name:          "ping",
					AllowedScopes: runtime.ScopeAll,
				},
				Handler: handlePing,
			},
			{
				Name:        "id",
				Description: "Show canonical peer, sender, and message identifiers",
				Usage:       "id",
				Policy: runtime.CommandPolicy{
					Name:          "id",
					AllowedScopes: runtime.ScopeAll,
				},
				Handler: handleID,
			},
			{
				Name:        "info",
				Description: "Show permitted Telegram entity summary from update context",
				Usage:       "info [user_id]",
				Policy: runtime.CommandPolicy{
					Name:          "info",
					AllowedScopes: runtime.ScopeAll,
				},
				Handler: handleInfo,
			},
			{
				Name:        "logs",
				Description: "Show recent redacted structured log lines",
				Usage:       "logs [--lines|-n <count>]",
				Flags: []runtime.FlagSpec{
					{Name: "lines", Short: "n", Kind: runtime.FlagString},
				},
				Policy: runtime.CommandPolicy{
					Name:          "logs",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleLogs(c, cfg.RingBuffer)
				},
			},
			{
				Name:        "setlvl",
				Description: "Update process-local structured log level",
				Usage:       "setlvl <debug|info|warn|error>",
				Policy: runtime.CommandPolicy{
					Name:          "setlvl",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleSetLevel(c, cfg.AtomicLevel)
				},
			},
			{
				Name:        "cancel",
				Description: "List active background tasks or request cooperative cancellation",
				Usage:       "cancel [--list|-l] [task_id]",
				Flags: []runtime.FlagSpec{
					{Name: "list", Short: "l", Kind: runtime.FlagBool},
				},
				Policy: runtime.CommandPolicy{
					Name:          "cancel",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleCancel(c, cfg.TaskTracker)
				},
			},
		},
	}, nil
}

func handlePing(c *runtime.CommandContext) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if c.DispatchedAt.IsZero() {
		_, err := c.Responder.EditOrReply(c.Ctx, "Pong! Local dispatch processing time: unavailable (no dispatch timestamp).")
		return err
	}
	// Monotonic elapsed time from dispatch entry until handler execution (not Telegram RTT).
	elapsed := time.Since(c.DispatchedAt)
	_, err := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Pong! Local dispatch processing time: %s", elapsed.Round(time.Microsecond)))
	return err
}

func peerKindName(k runtime.PeerKind) string {
	switch k {
	case runtime.PeerUser:
		return "user"
	case runtime.PeerChat:
		return "chat"
	case runtime.PeerChannel:
		return "channel"
	case runtime.PeerGlobal:
		return "global"
	default:
		return "unknown"
	}
}

func handleID(c *runtime.CommandContext) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	text := fmt.Sprintf("Peer: %s (%d)\nSender ID: %d\nMessage ID: %d",
		peerKindName(c.Peer.Kind), c.Peer.ID, c.SenderID, c.MessageID)
	_, err := c.Responder.EditOrReply(c.Ctx, text)
	return err
}

func handleInfo(c *runtime.CommandContext) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}

	targetUserID := c.SenderID
	if len(c.Args) > 0 {
		uid, err := strconv.ParseInt(strings.TrimSpace(c.Args[0]), 10, 64)
		if err != nil || uid <= 0 {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid user ID.")
			return rErr
		}
		targetUserID = uid
	}

	var b strings.Builder
	for _, u := range c.Entities.Users {
		user, ok := u.(*tg.User)
		if !ok || user == nil || user.ID != targetUserID {
			continue
		}
		fmt.Fprintf(&b, "User ID: %d", user.ID)
		if name := strings.TrimSpace(strings.Join([]string{user.FirstName, user.LastName}, " ")); name != "" {
			fmt.Fprintf(&b, "\nName: %s", name)
		}
		if user.Username != "" {
			fmt.Fprintf(&b, "\nUsername: @%s", user.Username)
		}
		fmt.Fprintf(&b, "\nBot: %t", user.Bot)
		// Never expose AccessHash, Phone, session keys, or internal storage IDs.
		_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return err
	}

	if len(c.Args) == 0 && (c.Peer.Kind == runtime.PeerChat || c.Peer.Kind == runtime.PeerChannel) {
		for _, ch := range c.Entities.Chats {
			switch v := ch.(type) {
			case *tg.Chat:
				if v != nil && v.ID == c.Peer.ID && c.Peer.Kind == runtime.PeerChat {
					fmt.Fprintf(&b, "Chat ID: %d\nTitle: %s", v.ID, v.Title)
					_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
					return err
				}
			case *tg.Channel:
				if v != nil && v.ID == c.Peer.ID && c.Peer.Kind == runtime.PeerChannel {
					fmt.Fprintf(&b, "Channel ID: %d\nTitle: %s", v.ID, v.Title)
					if v.Username != "" {
						fmt.Fprintf(&b, "\nUsername: @%s", v.Username)
					}
					_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
					return err
				}
			}
		}
	}

	_, err := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("No entity details available in current context for ID %d.", targetUserID))
	return err
}

func handleLogs(c *runtime.CommandContext, ring *observability.RingBuffer) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if ring == nil {
		_, err := c.Responder.EditOrReply(c.Ctx, "Log buffer is not configured.")
		return err
	}

	count := DefaultLogsCommandLines
	if raw := strings.TrimSpace(c.Flags["lines"].String); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid --lines count (must be 1..50).")
			return rErr
		}
		if n > MaxLogsCommandLines {
			n = MaxLogsCommandLines
		}
		count = n
	}

	lines := ring.Tail(count)
	if len(lines) == 0 {
		_, err := c.Responder.EditOrReply(c.Ctx, "No recent log entries.")
		return err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Recent logs (%d):", len(lines))
	for _, line := range lines {
		b.WriteByte('\n')
		b.WriteString(line)
	}
	_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
	return err
}

func handleSetLevel(c *runtime.CommandContext, atomicLvl zap.AtomicLevel) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if atomicLvl == (zap.AtomicLevel{}) {
		_, err := c.Responder.EditOrReply(c.Ctx, "Dynamic log level control is not configured.")
		return err
	}
	if len(c.Args) != 1 {
		_, err := c.Responder.EditOrReply(c.Ctx, "Usage: setlvl <debug|info|warn|error>")
		return err
	}

	lvlText := strings.ToLower(strings.TrimSpace(c.Args[0]))
	var lvl zapcore.Level
	switch lvlText {
	case "debug":
		lvl = zapcore.DebugLevel
	case "info":
		lvl = zapcore.InfoLevel
	case "warn":
		lvl = zapcore.WarnLevel
	case "error":
		lvl = zapcore.ErrorLevel
	default:
		_, err := c.Responder.EditOrReply(c.Ctx, "Unsupported log level. Allowed: debug, info, warn, error.")
		return err
	}

	atomicLvl.SetLevel(lvl)
	_, err := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Log level set to: %s", lvl.String()))
	return err
}

func handleCancel(c *runtime.CommandContext, tracker *runtime.TaskTracker) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if tracker == nil {
		_, err := c.Responder.EditOrReply(c.Ctx, "Task tracker is not configured.")
		return err
	}

	if (c.Flags["list"].Bool && len(c.Args) > 0) || len(c.Args) > 1 {
		_, err := c.Responder.EditOrReply(c.Ctx, "Usage: cancel [--list|-l] | cancel <task_id>")
		return err
	}

	if c.Flags["list"].Bool || len(c.Args) == 0 {
		active := tracker.Snapshot()
		if len(active) == 0 {
			_, err := c.Responder.EditOrReply(c.Ctx, "No active background tasks.")
			return err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Active tasks (%d):", len(active))
		for _, info := range active {
			fmt.Fprintf(&b, "\n- #%d %s (%s:%d, running %s)",
				info.ID, info.Name, peerKindName(info.Peer.Kind), info.Peer.ID,
				time.Since(info.StartedAt).Round(time.Millisecond))
		}
		_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return err
	}

	idVal, err := strconv.ParseUint(strings.TrimSpace(c.Args[0]), 10, 64)
	if err != nil || idVal == 0 {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid task ID.")
		return rErr
	}

	if !tracker.Cancel(runtime.TaskID(idVal)) {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Task %d not found or already completed.", idVal))
		return rErr
	}

	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Cancellation requested for task %d. Cooperative cancellation does not roll back already-completed side effects.", idVal))
	return rErr
}
