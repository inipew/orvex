package appstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MaxAFKReasonBytes bounds the persisted AFK reason text.
const MaxAFKReasonBytes = 512

// ErrAFKReasonTooLong is returned when an AFK reason exceeds MaxAFKReasonBytes.
var ErrAFKReasonTooLong = errors.New("appstore: afk reason exceeds size limit")

// AFKState represents the durable AFK state for a single owner account.
type AFKState struct {
	OwnerUserID int64
	Enabled     bool
	Reason      string
	ActivatedAt int64
	UpdatedAt   int64
}

// SetAFK enables or updates AFK state for ownerUserID inside a Writer transaction.
func (s *SQLiteStore) SetAFK(ctx context.Context, ownerUserID int64, reason string, nowUnix int64) (AFKState, error) {
	if ctx == nil {
		return AFKState{}, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return AFKState{}, errors.New("appstore: ownerUserID must be > 0")
	}
	if len(reason) > MaxAFKReasonBytes {
		return AFKState{}, ErrAFKReasonTooLong
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return AFKState{}, fmt.Errorf("appstore: begin set afk tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO afk_state (owner_user_id, enabled, reason, activated_at, updated_at)
		 VALUES (?, 1, ?, ?, ?)
		 ON CONFLICT(owner_user_id) DO UPDATE SET
			enabled      = 1,
			reason       = excluded.reason,
			activated_at = CASE WHEN afk_state.enabled = 1 THEN afk_state.activated_at ELSE excluded.activated_at END,
			updated_at   = excluded.updated_at`,
		ownerUserID, reason, nowUnix, nowUnix,
	); err != nil {
		return AFKState{}, fmt.Errorf("appstore: upsert afk state: %w", err)
	}

	var out AFKState
	var enabledInt int
	if err := tx.QueryRowContext(ctx,
		`SELECT owner_user_id, enabled, reason, activated_at, updated_at FROM afk_state WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&out.OwnerUserID, &enabledInt, &out.Reason, &out.ActivatedAt, &out.UpdatedAt); err != nil {
		return AFKState{}, fmt.Errorf("appstore: read back afk state: %w", err)
	}
	out.Enabled = enabledInt == 1

	if err := tx.Commit(); err != nil {
		return AFKState{}, fmt.Errorf("appstore: commit set afk tx: %w", err)
	}
	return out, nil
}

// GetAFK loads the durable AFK state for ownerUserID, failing closed if the
// persisted reason exceeds MaxAFKReasonBytes.
func (s *SQLiteStore) GetAFK(ctx context.Context, ownerUserID int64) (AFKState, error) {
	if ctx == nil {
		return AFKState{}, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return AFKState{}, errors.New("appstore: ownerUserID must be > 0")
	}

	var out AFKState
	var enabledInt int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT owner_user_id, enabled, reason, activated_at, updated_at FROM afk_state WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&out.OwnerUserID, &enabledInt, &out.Reason, &out.ActivatedAt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AFKState{OwnerUserID: ownerUserID}, nil
	}
	if err != nil {
		return AFKState{}, fmt.Errorf("appstore: get afk state: %w", err)
	}
	if len(out.Reason) > MaxAFKReasonBytes {
		return AFKState{}, ErrAFKReasonTooLong
	}
	out.Enabled = enabledInt == 1
	return out, nil
}

// ClearAFKIfEnabled atomically disables AFK only when it is currently enabled.
func (s *SQLiteStore) ClearAFKIfEnabled(ctx context.Context, ownerUserID int64, nowUnix int64) (bool, error) {
	if ctx == nil {
		return false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return false, errors.New("appstore: ownerUserID must be > 0")
	}

	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE afk_state SET enabled = 0, reason = '', updated_at = ? WHERE owner_user_id = ? AND enabled = 1`,
		nowUnix, ownerUserID,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: clear afk state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: clear afk rows affected: %w", err)
	}
	return n > 0, nil
}
