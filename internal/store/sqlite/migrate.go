// Package sqlite provides minimal SQLite opening and schema migration primitives.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go SQLite driver.
)

// Migration defines a single ordered, forward-only SQL schema migration.
// Migrations must have strictly positive, strictly increasing Version numbers.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// Open opens a SQLite database at path with per-connection WAL and busy_timeout
// pragmas enabled via driver DSN parameters, and verifies connectivity.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	if path == "" {
		return nil, errors.New("sqlite: database path must not be empty")
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %q: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping %q: %w", path, err)
	}
	return db, nil
}

// Migrate initializes schema_migrations metadata and applies any pending
// migrations in deterministic, strictly increasing Version order. Each
// migration executes and records its version inside a single transaction.
func Migrate(ctx context.Context, db *sql.DB, migrations []Migration) (int, error) {
	if db == nil {
		return 0, errors.New("sqlite: db must not be nil")
	}
	if err := validateMigrations(migrations); err != nil {
		return 0, err
	}

	const createMeta = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
	if _, err := db.ExecContext(ctx, createMeta); err != nil {
		return 0, fmt.Errorf("sqlite: init schema_migrations: %w", err)
	}

	applied, err := loadAppliedVersions(ctx, db)
	if err != nil {
		return 0, err
	}

	if len(migrations) > 0 {
		maxKnown := migrations[len(migrations)-1].Version
		for v := range applied {
			if v > maxKnown {
				return 0, fmt.Errorf("sqlite: database schema version %d is newer than supported version %d", v, maxKnown)
			}
		}
	}

	count := 0
	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		if err := applyOne(ctx, db, m); err != nil {
			return count, err
		}
		applied[m.Version] = true
		count++
	}
	return count, nil
}

// CurrentVersion returns the highest applied migration version, or 0 if none.
func CurrentVersion(ctx context.Context, db *sql.DB) (int, error) {
	if db == nil {
		return 0, errors.New("sqlite: db must not be nil")
	}
	var v sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("sqlite: query current version: %w", err)
	}
	if !v.Valid {
		return 0, nil
	}
	return int(v.Int64), nil
}

func validateMigrations(migrations []Migration) error {
	prev := 0
	for i, m := range migrations {
		if m.Version <= 0 {
			return fmt.Errorf("sqlite: migration[%d] version must be > 0, got %d", i, m.Version)
		}
		if m.Version <= prev {
			return fmt.Errorf("sqlite: migration[%d] version %d is out of order or duplicate (previous %d)", i, m.Version, prev)
		}
		if m.Name == "" {
			return fmt.Errorf("sqlite: migration %d name must not be empty", m.Version)
		}
		if m.SQL == "" {
			return fmt.Errorf("sqlite: migration %d sql must not be empty", m.Version)
		}
		prev = m.Version
	}
	return nil
}

func loadAppliedVersions(ctx context.Context, db *sql.DB) (map[int]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: query applied migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[int]bool)
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("sqlite: scan applied version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate applied versions: %w", err)
	}
	return applied, nil
}

func applyOne(ctx context.Context, db *sql.DB, m Migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin tx for migration %d (%s): %w", m.Version, m.Name, err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("sqlite: execute migration %d (%s): %w", m.Version, m.Name, err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		m.Version, m.Name, now,
	); err != nil {
		return fmt.Errorf("sqlite: record migration %d (%s): %w", m.Version, m.Name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit migration %d (%s): %w", m.Version, m.Name, err)
	}
	return nil
}
