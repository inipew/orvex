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

const notesPageSize = 20

// NotesStore is the narrow persistence contract required by the Notes plugin
// (implemented by appstore.SQLiteStore).
type NotesStore interface {
	SaveNote(ctx context.Context, ownerUserID int64, name, content string, nowUnix int64) (appstore.Note, error)
	GetNote(ctx context.Context, ownerUserID int64, name string) (appstore.Note, error)
	DeleteNote(ctx context.Context, ownerUserID int64, name string) error
	ListNotes(ctx context.Context, ownerUserID int64, limit, offset int) ([]appstore.NoteMeta, error)
}

// NewNotesPlugin constructs the compile-time Notes plugin.
func NewNotesPlugin(store NotesStore, logger *zap.Logger) (plugins.PluginDef, error) {
	if store == nil {
		return plugins.PluginDef{}, errors.New("builtin: notes store must not be nil")
	}

	return plugins.PluginDef{
		Name:           "notes",
		Description:    "Bounded per-owner saved text notes",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "notes",
				Aliases:     []string{"note", "addnote", "remnote", "listnote"},
				Description: "Manage bounded per-owner saved text notes",
				Usage:       "notes <get|add|del|list> [name] [content...] | addnote|remnote|listnote",
				Policy: runtime.CommandPolicy{
					Name:          "notes",
					AllowedScopes: runtime.ScopeAll,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleNotes(c, store, logger)
				},
			},
		},
	}, nil
}

func handleNotes(c *runtime.CommandContext, store NotesStore, logger *zap.Logger) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}
	if c.SelfID <= 0 {
		_, err := c.Responder.EditOrReply(c.Ctx, "Notes requires a valid owner SelfID.")
		return err
	}

	action, rest := resolveNotesSubcommand(c.Command, c.Args)
	isOwner := c.SenderID == c.SelfID && c.SelfID > 0

	switch action {
	case "add":
		if !isOwner {
			return runtime.ErrUnauthorized
		}
		if len(rest) < 2 {
			_, err := c.Responder.EditOrReply(c.Ctx, "Usage: notes add <name> <content...>")
			return err
		}
		name := rest[0]
		content := strings.TrimSpace(strings.Join(rest[1:], " "))
		note, err := store.SaveNote(c.Ctx, c.SelfID, name, content, time.Now().Unix())
		if err != nil {
			return replyNotesError(c, logger, "save note", err)
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, fmt.Sprintf("Saved note: %s", note.Name))
		return rErr

	case "del":
		if !isOwner {
			return runtime.ErrUnauthorized
		}
		if len(rest) != 1 {
			_, err := c.Responder.EditOrReply(c.Ctx, "Usage: notes del <name>")
			return err
		}
		if err := store.DeleteNote(c.Ctx, c.SelfID, rest[0]); err != nil {
			return replyNotesError(c, logger, "delete note", err)
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Deleted note.")
		return rErr

	case "get":
		if len(rest) != 1 {
			_, err := c.Responder.EditOrReply(c.Ctx, "Usage: notes get <name>")
			return err
		}
		note, err := store.GetNote(c.Ctx, c.SelfID, rest[0])
		if err != nil {
			return replyNotesError(c, logger, "get note", err)
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(fmt.Sprintf("%s:\n%s", note.Name, note.Content)))
		return rErr

	case "list":
		page := 1
		if len(rest) > 0 {
			p, err := strconv.Atoi(strings.TrimSpace(rest[0]))
			if err != nil || p <= 0 {
				_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid page number.")
				return rErr
			}
			page = p
		}
		offset := (page - 1) * notesPageSize
		items, err := store.ListNotes(c.Ctx, c.SelfID, notesPageSize, offset)
		if err != nil {
			return replyNotesError(c, logger, "list notes", err)
		}
		if len(items) == 0 {
			_, rErr := c.Responder.EditOrReply(c.Ctx, "No notes found.")
			return rErr
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Notes (page %d):", page)
		for _, item := range items {
			fmt.Fprintf(&b, "\n- %s", item.Name)
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
		return rErr
	}

	_, err := c.Responder.EditOrReply(c.Ctx, "Usage: notes <get|add|del|list> [name] [content...]")
	return err
}

func resolveNotesSubcommand(cmdSpell string, args []string) (string, []string) {
	switch strings.ToLower(strings.TrimSpace(cmdSpell)) {
	case "addnote":
		return "add", args
	case "remnote":
		return "del", args
	case "listnote":
		return "list", args
	}
	if len(args) == 0 {
		return "", nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "get", "add", "del", "list":
		return sub, args[1:]
	default:
		return "", args
	}
}

func replyNotesError(c *runtime.CommandContext, logger *zap.Logger, op string, err error) error {
	switch {
	case errors.Is(err, appstore.ErrInvalidNoteName):
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Invalid note name (allowed: a-z, 0-9, _, -, max 64 bytes).")
		return rErr
	case errors.Is(err, appstore.ErrNoteContentInvalid):
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Note content must be 1..4096 bytes.")
		return rErr
	case errors.Is(err, appstore.ErrNoteLimitExceeded):
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Note limit exceeded (max 100 notes / 128 KiB).")
		return rErr
	case errors.Is(err, appstore.ErrNoteNotFound):
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Note not found.")
		return rErr
	default:
		if logger != nil {
			logger.Warn("notes operation failed", zap.String("op", op), zap.Error(err))
		}
		_, rErr := c.Responder.EditOrReply(c.Ctx, "Notes operation failed.")
		return rErr
	}
}
