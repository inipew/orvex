package appstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const (
	// MaxNoteNameBytes bounds normalized note keys.
	MaxNoteNameBytes = 64
	// MaxNoteContentBytes bounds a single note body.
	MaxNoteContentBytes = 4096
	// MaxNotesPerOwner bounds the total number of notes per owner.
	MaxNotesPerOwner = 100
	// MaxNotesTotalBytesPerOwner bounds total name+content bytes per owner (128 KiB).
	MaxNotesTotalBytesPerOwner = 128 * 1024
	// MaxListNotesLimit bounds paginated ListNotes queries.
	MaxListNotesLimit = 50
)

var (
	// ErrInvalidNoteName indicates an empty, oversized, or non-[a-z0-9_-] note key.
	ErrInvalidNoteName = errors.New("appstore: invalid note name")
	// ErrNoteContentInvalid indicates empty or oversized note content.
	ErrNoteContentInvalid = errors.New("appstore: note content invalid or exceeds size limit")
	// ErrNoteLimitExceeded indicates per-owner note count or total byte budget exceeded.
	ErrNoteLimitExceeded = errors.New("appstore: note entry or total byte limit exceeded")
	// ErrNoteNotFound indicates no note exists for the normalized name.
	ErrNoteNotFound = errors.New("appstore: note not found")
)

// Note represents a durable saved text note owned by an account.
type Note struct {
	OwnerUserID int64
	Name        string
	Content     string
	CreatedAt   int64
	UpdatedAt   int64
}

// NoteMeta represents bounded metadata returned by paginated ListNotes.
type NoteMeta struct {
	Name      string
	CreatedAt int64
	UpdatedAt int64
}

// NormalizeNoteName normalizes and validates a note key ([a-z0-9_-], 1..64 bytes).
func NormalizeNoteName(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if len(norm) == 0 || len(norm) > MaxNoteNameBytes {
		return "", ErrInvalidNoteName
	}
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' {
			return "", ErrInvalidNoteName
		}
	}
	return norm, nil
}

// SaveNote creates or updates a note inside a single Writer transaction while
// enforcing MaxNotesPerOwner and MaxNotesTotalBytesPerOwner.
func (s *SQLiteStore) SaveNote(ctx context.Context, ownerUserID int64, name, content string, nowUnix int64) (Note, error) {
	if ctx == nil {
		return Note{}, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return Note{}, errors.New("appstore: ownerUserID must be > 0")
	}
	normName, err := NormalizeNoteName(name)
	if err != nil {
		return Note{}, err
	}
	if len(content) == 0 || len(content) > MaxNoteContentBytes {
		return Note{}, ErrNoteContentInvalid
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return Note{}, fmt.Errorf("appstore: begin save note tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	var totalBytes int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(name AS BLOB)) + LENGTH(CAST(content AS BLOB))), 0)
		 FROM notes
		 WHERE owner_user_id = ? AND name != ?`,
		ownerUserID, normName,
	).Scan(&count, &totalBytes); err != nil {
		return Note{}, fmt.Errorf("appstore: check note bounds: %w", err)
	}
	if count+1 > MaxNotesPerOwner || totalBytes+len(normName)+len(content) > MaxNotesTotalBytesPerOwner {
		return Note{}, ErrNoteLimitExceeded
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO notes (owner_user_id, name, content, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(owner_user_id, name) DO UPDATE SET
			content    = excluded.content,
			updated_at = excluded.updated_at`,
		ownerUserID, normName, content, nowUnix, nowUnix,
	); err != nil {
		return Note{}, fmt.Errorf("appstore: upsert note: %w", err)
	}

	var out Note
	if err := tx.QueryRowContext(ctx,
		`SELECT owner_user_id, name, content, created_at, updated_at FROM notes WHERE owner_user_id = ? AND name = ?`,
		ownerUserID, normName,
	).Scan(&out.OwnerUserID, &out.Name, &out.Content, &out.CreatedAt, &out.UpdatedAt); err != nil {
		return Note{}, fmt.Errorf("appstore: read back note: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Note{}, fmt.Errorf("appstore: commit save note tx: %w", err)
	}
	return out, nil
}

func (s *SQLiteStore) validateOwnerNotesBudgetReader(ctx context.Context, ownerUserID int64) error {
	var count int
	var totalBytes int
	if err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(name AS BLOB)) + LENGTH(CAST(content AS BLOB))), 0)
		 FROM notes
		 WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&count, &totalBytes); err != nil {
		return fmt.Errorf("appstore: check note read bounds: %w", err)
	}
	if count > MaxNotesPerOwner || totalBytes > MaxNotesTotalBytesPerOwner {
		return ErrNoteLimitExceeded
	}
	return nil
}

// GetNote loads a note by normalized name, failing closed if persisted data
// or per-owner quotas violate invariants.
func (s *SQLiteStore) GetNote(ctx context.Context, ownerUserID int64, name string) (Note, error) {
	if ctx == nil {
		return Note{}, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return Note{}, errors.New("appstore: ownerUserID must be > 0")
	}
	normName, err := NormalizeNoteName(name)
	if err != nil {
		return Note{}, err
	}
	if err := s.validateOwnerNotesBudgetReader(ctx, ownerUserID); err != nil {
		return Note{}, err
	}

	var out Note
	err = s.pools.Reader.QueryRowContext(ctx,
		`SELECT owner_user_id, name, content, created_at, updated_at
		 FROM notes
		 WHERE owner_user_id = ? AND name = ?`,
		ownerUserID, normName,
	).Scan(&out.OwnerUserID, &out.Name, &out.Content, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, ErrNoteNotFound
	}
	if err != nil {
		return Note{}, fmt.Errorf("appstore: get note: %w", err)
	}
	if normStored, nErr := NormalizeNoteName(out.Name); nErr != nil || normStored != out.Name {
		return Note{}, ErrInvalidNoteName
	}
	if len(out.Content) == 0 || len(out.Content) > MaxNoteContentBytes {
		return Note{}, ErrNoteContentInvalid
	}
	return out, nil
}

// DeleteNote removes a note by normalized name, returning ErrNoteNotFound if missing.
func (s *SQLiteStore) DeleteNote(ctx context.Context, ownerUserID int64, name string) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return errors.New("appstore: ownerUserID must be > 0")
	}
	normName, err := NormalizeNoteName(name)
	if err != nil {
		return err
	}

	res, err := s.pools.Writer.ExecContext(ctx,
		`DELETE FROM notes WHERE owner_user_id = ? AND name = ?`,
		ownerUserID, normName,
	)
	if err != nil {
		return fmt.Errorf("appstore: delete note: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("appstore: delete note rows affected: %w", err)
	}
	if n == 0 {
		return ErrNoteNotFound
	}
	return nil
}

// ListNotes returns bounded paginated note metadata (never note bodies) ordered
// by normalized name ascending.
func (s *SQLiteStore) ListNotes(ctx context.Context, ownerUserID int64, limit, offset int) ([]NoteMeta, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return nil, errors.New("appstore: ownerUserID must be > 0")
	}
	if offset < 0 {
		return nil, errors.New("appstore: offset must be >= 0")
	}
	if limit <= 0 || limit > MaxListNotesLimit {
		limit = MaxListNotesLimit
	}
	if err := s.validateOwnerNotesBudgetReader(ctx, ownerUserID); err != nil {
		return nil, err
	}

	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT name, LENGTH(CAST(content AS BLOB)), created_at, updated_at
		 FROM notes
		 WHERE owner_user_id = ?
		 ORDER BY name ASC
		 LIMIT ? OFFSET ?`,
		ownerUserID, limit, offset,
	)
	if err != nil {
		return nil, fmt.Errorf("appstore: list notes: %w", err)
	}
	defer rows.Close()

	var out []NoteMeta
	for rows.Next() {
		var m NoteMeta
		var contentBytes int
		if err := rows.Scan(&m.Name, &contentBytes, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, fmt.Errorf("appstore: scan note meta: %w", err)
		}
		if normStored, nErr := NormalizeNoteName(m.Name); nErr != nil || normStored != m.Name {
			return nil, ErrInvalidNoteName
		}
		if contentBytes <= 0 || contentBytes > MaxNoteContentBytes {
			return nil, ErrNoteContentInvalid
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate notes: %w", err)
	}
	return out, nil
}
