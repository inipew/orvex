// Package updatestore implements gotd's updates.StateStorage contract
// backed by SQLite writer/reader WAL pools.
package updatestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gotd/td/telegram/updates"

	"github.com/inipew/orvex/internal/store/sqlite"
)

var (
	_ updates.StateStorage = (*SQLiteStorage)(nil)

	// ErrStateNotFound is returned when a partial state update (SetPts, SetQts,
	// SetDate, SetSeq, SetDateSeq) targets a user with no initialized state row.
	ErrStateNotFound = errors.New("updatestore: user state not found")
)

const updateSchemaSQL = `
CREATE TABLE IF NOT EXISTS update_state (
	user_id INTEGER PRIMARY KEY,
	pts     INTEGER NOT NULL,
	qts     INTEGER NOT NULL,
	date    INTEGER NOT NULL,
	seq     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS update_channel_pts (
	user_id    INTEGER NOT NULL,
	channel_id INTEGER NOT NULL,
	pts        INTEGER NOT NULL,
	PRIMARY KEY (user_id, channel_id)
);`

// SQLiteStorage persists update state and per-channel pts in SQLite.
type SQLiteStorage struct {
	pools *sqlite.Pools
}

// NewSQLiteStorage creates a SQLiteStorage and ensures its schema exists.
func NewSQLiteStorage(ctx context.Context, pools *sqlite.Pools) (*SQLiteStorage, error) {
	if pools == nil || pools.Writer == nil || pools.Reader == nil {
		return nil, errors.New("updatestore: pools must not be nil")
	}
	if _, err := pools.Writer.ExecContext(ctx, updateSchemaSQL); err != nil {
		return nil, fmt.Errorf("updatestore: init schema: %w", err)
	}
	return &SQLiteStorage{pools: pools}, nil
}

// Migration returns the Phase 1 updatestore schema migration.
func Migration(version int) sqlite.Migration {
	return sqlite.Migration{
		Version: version,
		Name:    "create_updatestore_tables",
		SQL:     updateSchemaSQL,
	}
}

func (s *SQLiteStorage) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	var st updates.State
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT pts, qts, date, seq FROM update_state WHERE user_id = ?`,
		userID,
	).Scan(&st.Pts, &st.Qts, &st.Date, &st.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return updates.State{}, false, nil
	}
	if err != nil {
		return updates.State{}, false, fmt.Errorf("updatestore: get state: %w", err)
	}
	return st, true, nil
}

func (s *SQLiteStorage) SetState(ctx context.Context, userID int64, st updates.State) error {
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET
			pts = excluded.pts,
			qts = excluded.qts,
			date = excluded.date,
			seq = excluded.seq`,
		userID, st.Pts, st.Qts, st.Date, st.Seq,
	)
	if err != nil {
		return fmt.Errorf("updatestore: set state: %w", err)
	}
	return nil
}

func (s *SQLiteStorage) updateSingleField(ctx context.Context, query string, args ...any) error {
	res, err := s.pools.Writer.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updatestore: update state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("updatestore: rows affected: %w", err)
	}
	if n == 0 {
		return ErrStateNotFound
	}
	return nil
}

func (s *SQLiteStorage) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.updateSingleField(ctx, `UPDATE update_state SET pts = ? WHERE user_id = ?`, pts, userID)
}

func (s *SQLiteStorage) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.updateSingleField(ctx, `UPDATE update_state SET qts = ? WHERE user_id = ?`, qts, userID)
}

func (s *SQLiteStorage) SetDate(ctx context.Context, userID int64, date int) error {
	return s.updateSingleField(ctx, `UPDATE update_state SET date = ? WHERE user_id = ?`, date, userID)
}

func (s *SQLiteStorage) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.updateSingleField(ctx, `UPDATE update_state SET seq = ? WHERE user_id = ?`, seq, userID)
}

func (s *SQLiteStorage) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.updateSingleField(ctx, `UPDATE update_state SET date = ?, seq = ? WHERE user_id = ?`, date, seq, userID)
}

func (s *SQLiteStorage) GetChannelPts(ctx context.Context, userID, channelID int64) (int, bool, error) {
	var pts int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT pts FROM update_channel_pts WHERE user_id = ? AND channel_id = ?`,
		userID, channelID,
	).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("updatestore: get channel pts: %w", err)
	}
	return pts, true, nil
}

func (s *SQLiteStorage) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO update_channel_pts (user_id, channel_id, pts) VALUES (?, ?, ?)
		 ON CONFLICT(user_id, channel_id) DO UPDATE SET pts = excluded.pts`,
		userID, channelID, pts,
	)
	if err != nil {
		return fmt.Errorf("updatestore: set channel pts: %w", err)
	}
	return nil
}

func (s *SQLiteStorage) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	if f == nil {
		return errors.New("updatestore: callback must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT channel_id, pts FROM update_channel_pts WHERE user_id = ? ORDER BY channel_id`,
		userID,
	)
	if err != nil {
		return fmt.Errorf("updatestore: list channel pts: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var channelID int64
		var pts int
		if err := rows.Scan(&channelID, &pts); err != nil {
			return fmt.Errorf("updatestore: scan channel pts: %w", err)
		}
		if err := f(ctx, channelID, pts); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("updatestore: iterate channel pts: %w", err)
	}
	return nil
}
