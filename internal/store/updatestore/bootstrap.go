package updatestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gotd/td/telegram/updates"

	"github.com/inipew/orvex/internal/store/sqlite"
)

const bootstrapSchemaSQL = `
CREATE TABLE IF NOT EXISTS update_bootstrap_state (
	user_id        INTEGER PRIMARY KEY,
	init_completed INTEGER NOT NULL CHECK (init_completed IN (0, 1)),
	initialized_at INTEGER NOT NULL
);`

// BootstrapStatus classifies the local update checkpoint and bootstrap marker
// state for a Telegram account.
type BootstrapStatus uint8

const (
	// BootstrapFresh indicates neither a bootstrap marker nor any checkpoint row exists.
	BootstrapFresh BootstrapStatus = iota + 1
	// BootstrapExisting indicates init_completed=1 and a valid durable checkpoint exist.
	BootstrapExisting
)

// BootstrapAssessment is the result of InspectBootstrapState.
type BootstrapAssessment struct {
	Status BootstrapStatus
	State  updates.State
}

var (
	// ErrCorruptBootstrapState indicates a checkpoint exists without a bootstrap marker.
	ErrCorruptBootstrapState = errors.New("updatestore: checkpoint exists without bootstrap marker")
	// ErrIncompleteBootstrap indicates an aborted/incomplete bootstrap marker (init_completed=0).
	ErrIncompleteBootstrap = errors.New("updatestore: bootstrap marker is incomplete (init_completed=0)")
	// ErrMissingCheckpoint indicates init_completed=1 but update_state is missing.
	ErrMissingCheckpoint = errors.New("updatestore: bootstrap marker exists but update_state is missing")
	// ErrInvalidCheckpoint indicates update_state or update_channel_pts failed integrity validation.
	ErrInvalidCheckpoint = errors.New("updatestore: persisted checkpoint failed integrity validation")
	// ErrBootstrapConflict indicates another bootstrap already committed a marker or checkpoint.
	ErrBootstrapConflict = errors.New("updatestore: bootstrap baseline conflict (marker or checkpoint already exists)")
)

// BootstrapMigration returns the Phase 2 updatestore bootstrap marker migration.
func BootstrapMigration(version int) sqlite.Migration {
	return sqlite.Migration{
		Version: version,
		Name:    "create_update_bootstrap_state_table",
		SQL:     bootstrapSchemaSQL,
	}
}

// IsValidState reports whether st satisfies ORVEX's checkpoint invariants:
// Pts >= 0, Qts >= 0, Seq >= 0, and Date > 0.
func IsValidState(st updates.State) bool {
	return st.Pts >= 0 && st.Qts >= 0 && st.Seq >= 0 && st.Date > 0
}

type bootstrapSnapshot struct {
	markerFound   bool
	initCompleted int
	stateFound    bool
	state         updates.State
	channelCount  int
	minChannelPts int
}

func readBootstrapSnapshot(ctx context.Context, tx *sql.Tx, userID int64) (bootstrapSnapshot, error) {
	var snap bootstrapSnapshot

	err := tx.QueryRowContext(ctx,
		`SELECT init_completed FROM update_bootstrap_state WHERE user_id = ?`,
		userID,
	).Scan(&snap.initCompleted)
	if err == nil {
		snap.markerFound = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return snap, fmt.Errorf("updatestore: query bootstrap marker: %w", err)
	}

	err = tx.QueryRowContext(ctx,
		`SELECT pts, qts, date, seq FROM update_state WHERE user_id = ?`,
		userID,
	).Scan(&snap.state.Pts, &snap.state.Qts, &snap.state.Date, &snap.state.Seq)
	if err == nil {
		snap.stateFound = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return snap, fmt.Errorf("updatestore: query update_state: %w", err)
	}

	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MIN(pts), 0) FROM update_channel_pts WHERE user_id = ?`,
		userID,
	).Scan(&snap.channelCount, &snap.minChannelPts)
	if err != nil {
		return snap, fmt.Errorf("updatestore: query channel pts: %w", err)
	}

	return snap, nil
}

// InspectBootstrapState evaluates the 6-row bootstrap truth table within a
// single read-only snapshot transaction on pools.Reader.
func (s *SQLiteStorage) InspectBootstrapState(ctx context.Context, userID int64) (BootstrapAssessment, error) {
	if s == nil || s.pools == nil || s.pools.Reader == nil {
		return BootstrapAssessment{}, errors.New("updatestore: storage is not initialized")
	}
	if ctx == nil {
		return BootstrapAssessment{}, errors.New("updatestore: ctx must not be nil")
	}
	if userID <= 0 {
		return BootstrapAssessment{}, errors.New("updatestore: userID must be > 0")
	}

	tx, err := s.pools.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return BootstrapAssessment{}, fmt.Errorf("updatestore: begin bootstrap inspection tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	snap, err := readBootstrapSnapshot(ctx, tx, userID)
	if err != nil {
		return BootstrapAssessment{}, err
	}
	if err := tx.Commit(); err != nil {
		return BootstrapAssessment{}, fmt.Errorf("updatestore: commit bootstrap inspection tx: %w", err)
	}

	if !snap.markerFound {
		if !snap.stateFound && snap.channelCount == 0 {
			return BootstrapAssessment{Status: BootstrapFresh}, nil
		}
		return BootstrapAssessment{}, ErrCorruptBootstrapState
	}

	if snap.initCompleted == 0 {
		return BootstrapAssessment{}, ErrIncompleteBootstrap
	}
	if snap.initCompleted != 1 {
		return BootstrapAssessment{}, ErrInvalidCheckpoint
	}

	if !snap.stateFound {
		return BootstrapAssessment{}, ErrMissingCheckpoint
	}
	if !IsValidState(snap.state) || (snap.channelCount > 0 && snap.minChannelPts < 0) {
		return BootstrapAssessment{}, ErrInvalidCheckpoint
	}

	return BootstrapAssessment{
		Status: BootstrapExisting,
		State:  snap.state,
	}, nil
}

// CommitInitialBaseline atomically persists the initial update_state and
// update_bootstrap_state (init_completed=1) within a single Writer transaction,
// serialized per-process by bootstrapMu.
func (s *SQLiteStorage) CommitInitialBaseline(ctx context.Context, userID int64, st updates.State, nowUnix int64) error {
	if s == nil || s.pools == nil || s.pools.Writer == nil {
		return errors.New("updatestore: storage is not initialized")
	}
	if ctx == nil {
		return errors.New("updatestore: ctx must not be nil")
	}
	if userID <= 0 {
		return errors.New("updatestore: userID must be > 0")
	}
	if !IsValidState(st) {
		return fmt.Errorf("%w: initial state pts=%d qts=%d seq=%d date=%d", ErrInvalidCheckpoint, st.Pts, st.Qts, st.Seq, st.Date)
	}

	s.bootstrapMu.Lock()
	defer s.bootstrapMu.Unlock()

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("updatestore: begin bootstrap commit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	snap, err := readBootstrapSnapshot(ctx, tx, userID)
	if err != nil {
		return err
	}
	if snap.markerFound || snap.stateFound || snap.channelCount > 0 {
		return ErrBootstrapConflict
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)`,
		userID, st.Pts, st.Qts, st.Date, st.Seq,
	); err != nil {
		return s.classifyBootstrapWriteErr(ctx, userID, "insert update_state", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, ?)`,
		userID, nowUnix,
	); err != nil {
		return s.classifyBootstrapWriteErr(ctx, userID, "insert update_bootstrap_state", err)
	}

	if err := tx.Commit(); err != nil {
		return s.classifyBootstrapWriteErr(ctx, userID, "commit bootstrap tx", err)
	}
	return nil
}

// classifyBootstrapWriteErr maps write errors to ErrBootstrapConflict only if a
// marker or checkpoint row is confirmed to exist in the database; SQLITE_BUSY
// and I/O errors remain database errors.
func (s *SQLiteStorage) classifyBootstrapWriteErr(ctx context.Context, userID int64, op string, writeErr error) error {
	if s.pools.Reader != nil {
		var exists int
		err := s.pools.Reader.QueryRowContext(ctx,
			`SELECT 1 FROM update_bootstrap_state WHERE user_id = ?
			 UNION ALL
			 SELECT 1 FROM update_state WHERE user_id = ?
			 LIMIT 1`,
			userID, userID,
		).Scan(&exists)
		if err == nil && exists == 1 {
			return fmt.Errorf("%w: %v", ErrBootstrapConflict, writeErr)
		}
	}
	return fmt.Errorf("updatestore: %s: %w", op, writeErr)
}
