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
	OwnerUserID    int64
	Enabled        bool
	Reason         string
	ActivatedAt    int64
	UpdatedAt      int64
	NotifyOnReturn bool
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
	var notifyInt int
	if err := tx.QueryRowContext(ctx,
		`SELECT owner_user_id, enabled, reason, activated_at, updated_at, notify_on_return FROM afk_state WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&out.OwnerUserID, &enabledInt, &out.Reason, &out.ActivatedAt, &out.UpdatedAt, &notifyInt); err != nil {
		return AFKState{}, fmt.Errorf("appstore: read back afk state: %w", err)
	}
	out.Enabled = enabledInt == 1
	out.NotifyOnReturn = notifyInt == 1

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
	var notifyInt int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT owner_user_id, enabled, reason, activated_at, updated_at, notify_on_return FROM afk_state WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&out.OwnerUserID, &enabledInt, &out.Reason, &out.ActivatedAt, &out.UpdatedAt, &notifyInt)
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
	out.NotifyOnReturn = notifyInt == 1
	return out, nil
}

// SetAFKNotify persists the optional return-notification preference for ownerUserID,
// creating an inactive afk_state row if none exists yet.
func (s *SQLiteStore) SetAFKNotify(ctx context.Context, ownerUserID int64, notify bool, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return errors.New("appstore: ownerUserID must be > 0")
	}
	notifyVal := 0
	if notify {
		notifyVal = 1
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO afk_state (owner_user_id, enabled, reason, activated_at, updated_at, notify_on_return)
		 VALUES (?, 0, '', 0, ?, ?)
		 ON CONFLICT(owner_user_id) DO UPDATE SET
			notify_on_return = excluded.notify_on_return,
			updated_at       = excluded.updated_at`,
		ownerUserID, nowUnix, notifyVal,
	); err != nil {
		return fmt.Errorf("appstore: set afk notify: %w", err)
	}
	return nil
}

// ClearAFKWithNotify atomically disables AFK only when it is currently enabled,
// returning whether this call performed the active -> inactive transition and
// whether return notification is enabled.
func (s *SQLiteStore) ClearAFKWithNotify(ctx context.Context, ownerUserID int64, nowUnix int64) (cleared bool, notify bool, err error) {
	if ctx == nil {
		return false, false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return false, false, errors.New("appstore: ownerUserID must be > 0")
	}

	var notifyInt int
	err = s.pools.Writer.QueryRowContext(ctx,
		`UPDATE afk_state
		 SET enabled = 0, reason = '', updated_at = ?
		 WHERE owner_user_id = ? AND enabled = 1
		 RETURNING notify_on_return`,
		nowUnix, ownerUserID,
	).Scan(&notifyInt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("appstore: clear afk state: %w", err)
	}
	return true, notifyInt == 1, nil
}

// ClearAFKIfEnabled atomically disables AFK only when it is currently enabled.
func (s *SQLiteStore) ClearAFKIfEnabled(ctx context.Context, ownerUserID int64, nowUnix int64) (bool, error) {
	cleared, _, err := s.ClearAFKWithNotify(ctx, ownerUserID, nowUnix)
	return cleared, err
}
