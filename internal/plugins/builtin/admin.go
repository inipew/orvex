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

// SudoStore is the narrow persistence contract required by the admin plugin
// for managing sudo users and allowlisted commands (implemented by appstore.SQLiteStore).
type SudoStore interface {
	AddSudoUser(ctx context.Context, userID int64, nowUnix int64) error
	RemoveSudoUser(ctx context.Context, userID int64) error
	ListSudoUsers(ctx context.Context) ([]int64, error)
	AddSudoCommand(ctx context.Context, command string, nowUnix int64) error
	RemoveSudoCommand(ctx context.Context, command string) error
	ListSudoCommands(ctx context.Context) ([]string, error)
}

// NewAdminPlugin constructs the compile-time protected admin plugin
// (status, enable, disable, sudo, addsudo, addscmd).
func NewAdminPlugin(reg *plugins.Registry, sudoStore SudoStore) (plugins.PluginDef, error) {
	if reg == nil {
		return plugins.PluginDef{}, errors.New("builtin: registry must not be nil")
	}
	if sudoStore == nil {
		return plugins.PluginDef{}, errors.New("builtin: sudoStore must not be nil")
	}

	return plugins.PluginDef{
		Name:           "admin",
		Description:    "Plugin lifecycle and least-privilege sudo administration",
		DefaultEnabled: true,
		Protected:      true,
		Commands: []plugins.CommandDef{
			{
				Name:        "status",
				Aliases:     []string{"plugins"},
				Description: "Show registered plugin states and registry revision",
				Usage:       "status [--all|-a]",
				Flags: []runtime.FlagSpec{
					{Name: "all", Short: "a", Kind: runtime.FlagBool},
				},
				Policy: runtime.CommandPolicy{
					Name:          "status",
					AllowedScopes: runtime.ScopeAll,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleStatus(c, reg)
				},
			},
			{
				Name:        "enable",
				Description: "Enable a registered plugin (persist-first)",
				Usage:       "enable <plugin>",
				Policy: runtime.CommandPolicy{
					Name:          "enable",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleSetPluginState(c, reg, true)
				},
			},
			{
				Name:        "disable",
				Description: "Disable a non-protected registered plugin (persist-first)",
				Usage:       "disable <plugin>",
				Policy: runtime.CommandPolicy{
					Name:          "disable",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleSetPluginState(c, reg, false)
				},
			},
			{
				Name:        "sudo",
				Aliases:     []string{"vsudo"},
				Description: "Display current sudo users and allowlisted commands",
				Usage:       "sudo",
				Policy: runtime.CommandPolicy{
					Name:          "sudo",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleSudoList(c, sudoStore)
				},
			},
			{
				Name:        "addsudo",
				Aliases:     []string{"delsudo"},
				Description: "Add or remove a sudo user ID",
				Usage:       "addsudo [--del|-d] <user_id> | delsudo <user_id>",
				Flags: []runtime.FlagSpec{
					{Name: "del", Short: "d", Kind: runtime.FlagBool},
				},
				Policy: runtime.CommandPolicy{
					Name:          "addsudo",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleAddOrDelSudoUser(c, sudoStore)
				},
			},
			{
				Name:        "addscmd",
				Aliases:     []string{"delscmd"},
				Description: "Add or remove a canonical command from the sudo allowlist",
				Usage:       "addscmd [--del|-d] <command> | delscmd <command>",
				Flags: []runtime.FlagSpec{
					{Name: "del", Short: "d", Kind: runtime.FlagBool},
				},
				Policy: runtime.CommandPolicy{
					Name:          "addscmd",
					AllowedScopes: runtime.ScopeAll,
					OwnerOnly:     true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleAddOrDelSudoCmd(c, reg, sudoStore)
				},
			},
		},
	}, nil
}

func handleStatus(c *runtime.CommandContext, reg *plugins.Registry) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	snaps := reg.Snapshot()
	showAll := c.Flags["all"].Bool

	var b strings.Builder
	fmt.Fprintf(&b, "Plugins (%d, rev %d):", len(snaps), reg.Revision())
	for _, s := range snaps {
		state := "disabled"
		if s.Enabled {
			state = "enabled"
		}
		b.WriteByte('\n')
		fmt.Fprintf(&b, "- %s: %s", s.Name, state)
		if s.Protected {
			b.WriteString(" [protected]")
		}
		if showAll && len(s.Commands) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(s.Commands, ", "))
		}
	}
	_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
	return err
}

func handleSetPluginState(c *runtime.CommandContext, reg *plugins.Registry, enable bool) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if len(c.Args) != 1 {
		usage := "Usage: disable <plugin>"
		if enable {
			usage = "Usage: enable <plugin>"
		}
		_, err := c.Responder.EditOrReply(c.Ctx, usage)
		return err
	}
	name := strings.ToLower(strings.TrimSpace(c.Args[0]))
	if name == "" {
		_, err := c.Responder.EditOrReply(c.Ctx, "Plugin name must not be empty.")
		return err
	}

	var err error
	if enable {
		err = reg.EnablePlugin(c.Ctx, name)
	} else {
		err = reg.DisablePlugin(c.Ctx, name)
	}
	if err != nil {
		switch {
		case errors.Is(err, plugins.ErrPluginProtected):
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Plugin %q is protected and cannot be disabled.", name))
			return rErr
		case errors.Is(err, plugins.ErrPluginNotFound):
			_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Plugin %q not found.", name))
			return rErr
		default:
			if c.Logger != nil {
				c.Logger.Warn("failed to update plugin state", zap.String("plugin", name), zap.Bool("enable", enable), zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update plugin state.")
			return rErr
		}
	}

	verb := "Disabled"
	if enable {
		verb = "Enabled"
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("%s plugin: %s (rev %d)", verb, name, reg.Revision()))
	return rErr
}

func handleSudoList(c *runtime.CommandContext, sudoStore SudoStore) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	users, err := sudoStore.ListSudoUsers(c.Ctx)
	if err != nil {
		if c.Logger != nil {
			c.Logger.Warn("failed to list sudo users", zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to load sudo configuration.")
		return rErr
	}
	cmds, err := sudoStore.ListSudoCommands(c.Ctx)
	if err != nil {
		if c.Logger != nil {
			c.Logger.Warn("failed to list sudo commands", zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to load sudo configuration.")
		return rErr
	}

	var b strings.Builder
	b.WriteString("Sudo users:")
	if len(users) == 0 {
		b.WriteString(" (none)")
	} else {
		for _, uid := range users {
			fmt.Fprintf(&b, "\n- %d", uid)
		}
	}
	b.WriteString("\nSudo commands:")
	if len(cmds) == 0 {
		b.WriteString(" (none)")
	} else {
		fmt.Fprintf(&b, " %s", strings.Join(cmds, ", "))
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
	return rErr
}

func handleAddOrDelSudoUser(c *runtime.CommandContext, sudoStore SudoStore) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	isDelete := strings.EqualFold(c.Command, "delsudo") || c.Flags["del"].Bool
	if len(c.Args) != 1 {
		_, err := c.Responder.EditOrReply(c.Ctx, "Usage: addsudo [--del|-d] <user_id> | delsudo <user_id>")
		return err
	}
	uid, err := strconv.ParseInt(strings.TrimSpace(c.Args[0]), 10, 64)
	if err != nil || uid <= 0 {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid user ID.")
		return rErr
	}
	if uid == c.SelfID && c.SelfID > 0 {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Cannot modify owner as sudo user.")
		return rErr
	}

	if isDelete {
		if err := sudoStore.RemoveSudoUser(c.Ctx, uid); err != nil {
			if c.Logger != nil {
				c.Logger.Warn("failed to remove sudo user", zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update sudo users.")
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Removed sudo user: %d", uid))
		return rErr
	}

	if err := sudoStore.AddSudoUser(c.Ctx, uid, time.Now().Unix()); err != nil {
		if errors.Is(err, appstore.ErrSudoUserLimitExceeded) {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Sudo user limit exceeded.")
			return rErr
		}
		if c.Logger != nil {
			c.Logger.Warn("failed to add sudo user", zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update sudo users.")
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Added sudo user: %d", uid))
	return rErr
}

func handleAddOrDelSudoCmd(c *runtime.CommandContext, reg *plugins.Registry, sudoStore SudoStore) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	isDelete := strings.EqualFold(c.Command, "delscmd") || c.Flags["del"].Bool
	if len(c.Args) != 1 {
		_, err := c.Responder.EditOrReply(c.Ctx, "Usage: addscmd [--del|-d] <command> | delscmd <command>")
		return err
	}

	res, ok := reg.LookupCommand(c.Args[0])
	if !ok {
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Command not found.")
		return rErr
	}
	primary := res.Command.Name

	if isDelete {
		if err := sudoStore.RemoveSudoCommand(c.Ctx, primary); err != nil {
			if c.Logger != nil {
				c.Logger.Warn("failed to remove sudo command", zap.String("command", primary), zap.Error(err))
			}
			_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update sudo commands.")
			return rErr
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Removed sudo command: %s", primary))
		return rErr
	}

	if res.Command.Policy.OwnerOnly {
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Cannot allowlist owner-only command %q for sudo.", primary))
		return rErr
	}

	if err := sudoStore.AddSudoCommand(c.Ctx, primary, time.Now().Unix()); err != nil {
		if c.Logger != nil {
			c.Logger.Warn("failed to add sudo command", zap.String("command", primary), zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Failed to update sudo commands.")
		return rErr
	}
	_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Added sudo command: %s", primary))
	return rErr
}
