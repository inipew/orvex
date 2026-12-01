package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func openTestDB(t *testing.T) (context.Context, string) {
	t.Helper()
	return context.Background(), filepath.Join(t.TempDir(), "test.db")
}

func TestMigrateLifecycle(t *testing.T) {
	ctx, dbPath := openTestDB(t)
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	// Fresh initialization with no migrations.
	applied, err := Migrate(ctx, db, nil)
	if err != nil {
		t.Fatalf("Migrate(nil) failed: %v", err)
	}
	if applied != 0 {
		t.Fatalf("expected 0 applied, got %d", applied)
	}
	ver, err := CurrentVersion(ctx, db)
	if err != nil || ver != 0 {
		t.Fatalf("CurrentVersion = (%d, %v), want (0, nil)", ver, err)
	}

	// Apply first migration.
	m1 := []Migration{
		{Version: 1, Name: "create_items", SQL: `CREATE TABLE items (id INTEGER PRIMARY KEY, val TEXT NOT NULL);`},
	}
	applied, err = Migrate(ctx, db, m1)
	if err != nil || applied != 1 {
		t.Fatalf("first Migrate = (%d, %v), want (1, nil)", applied, err)
	}

	// Repeat initialization: already-applied migration must not re-run.
	applied, err = Migrate(ctx, db, m1)
	if err != nil || applied != 0 {
		t.Fatalf("repeat Migrate = (%d, %v), want (0, nil)", applied, err)
	}

	// Apply multiple migrations in order.
	m12 := append(m1,
		Migration{Version: 2, Name: "insert_seed", SQL: `INSERT INTO items (id, val) VALUES (1, 'ok');`},
		Migration{Version: 3, Name: "add_index", SQL: `CREATE INDEX idx_items_val ON items(val);`},
	)
	applied, err = Migrate(ctx, db, m12)
	if err != nil || applied != 2 {
		t.Fatalf("multi Migrate = (%d, %v), want (2, nil)", applied, err)
	}
	ver, err = CurrentVersion(ctx, db)
	if err != nil || ver != 3 {
		t.Fatalf("CurrentVersion = (%d, %v), want (3, nil)", ver, err)
	}
}

func TestMigrateFailureRollsBack(t *testing.T) {
	ctx, dbPath := openTestDB(t)
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	migrations := []Migration{
		{Version: 1, Name: "create_t1", SQL: `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`},
		{Version: 2, Name: "partial_fail", SQL: `INSERT INTO t1 (id) VALUES (99); INVALID SQL SYNTAX HERE;`},
	}

	applied, err := Migrate(ctx, db, migrations)
	if err == nil {
		t.Fatal("expected migration 2 to fail, got nil")
	}
	if applied != 1 {
		t.Fatalf("expected 1 migration applied before failure, got %d", applied)
	}

	ver, err := CurrentVersion(ctx, db)
	if err != nil || ver != 1 {
		t.Fatalf("CurrentVersion after failed migration = (%d, %v), want (1, nil)", ver, err)
	}

	// Verify the valid statement inside failed migration 2 was rolled back.
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t1`).Scan(&count); err != nil {
		t.Fatalf("query t1 failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 rows in t1 after rollback, got %d", count)
	}
}

func TestMigrateValidationErrors(t *testing.T) {
	ctx, dbPath := openTestDB(t)
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	cases := []struct {
		name       string
		migrations []Migration
	}{
		{"zero version", []Migration{{Version: 0, Name: "bad", SQL: "SELECT 1;"}}},
		{"negative version", []Migration{{Version: -1, Name: "bad", SQL: "SELECT 1;"}}},
		{"duplicate version", []Migration{
			{Version: 1, Name: "a", SQL: "SELECT 1;"},
			{Version: 1, Name: "b", SQL: "SELECT 1;"},
		}},
		{"out of order", []Migration{
			{Version: 2, Name: "b", SQL: "SELECT 1;"},
			{Version: 1, Name: "a", SQL: "SELECT 1;"},
		}},
		{"empty name", []Migration{{Version: 1, Name: "", SQL: "SELECT 1;"}}},
		{"empty sql", []Migration{{Version: 1, Name: "a", SQL: ""}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Migrate(ctx, db, tc.migrations); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestMigrateRejectsNewerDatabaseVersion(t *testing.T) {
	ctx, dbPath := openTestDB(t)
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	// Simulate a database migrated by a newer binary up to version 5.
	if _, err := Migrate(ctx, db, []Migration{
		{Version: 1, Name: "v1", SQL: `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`},
		{Version: 5, Name: "v5", SQL: `CREATE TABLE t5 (id INTEGER PRIMARY KEY);`},
	}); err != nil {
		t.Fatalf("seed Migrate failed: %v", err)
	}

	// An older binary knowing only up to version 3 must fail closed.
	if _, err := Migrate(ctx, db, []Migration{
		{Version: 1, Name: "v1", SQL: `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`},
		{Version: 3, Name: "v3", SQL: `CREATE TABLE t3 (id INTEGER PRIMARY KEY);`},
	}); err == nil {
		t.Fatal("expected error when database version (5) exceeds supported version (3), got nil")
	}
}
