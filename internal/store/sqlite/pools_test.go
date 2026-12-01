package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestOpenPoolsSplitReadWriteAndPerConnQueryOnly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pools.db")

	pools, err := OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools failed: %v", err)
	}
	defer func() {
		if err := pools.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()

	if _, err := Migrate(ctx, pools.Writer, []Migration{
		{Version: 1, Name: "init_test_kv", SQL: `CREATE TABLE test_kv (k TEXT PRIMARY KEY, v TEXT NOT NULL);`},
	}); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	if _, err := pools.Writer.ExecContext(ctx, `INSERT INTO test_kv (k, v) VALUES ('alpha', '1');`); err != nil {
		t.Fatalf("writer insert failed: %v", err)
	}

	// Hold 4 distinct reader connections simultaneously to force all 4 pool slots
	// to initialize and verify query_only=ON is applied per-connection.
	conns := make([]*sql.Conn, defaultReadPoolSize)
	for i := range conns {
		c, err := pools.Reader.Conn(ctx)
		if err != nil {
			t.Fatalf("Reader.Conn(%d) failed: %v", i, err)
		}
		conns[i] = c
	}
	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()

	for i, c := range conns {
		var val string
		if err := c.QueryRowContext(ctx, `SELECT v FROM test_kv WHERE k = 'alpha'`).Scan(&val); err != nil {
			t.Fatalf("reader conn %d select failed: %v", i, err)
		}
		if val != "1" {
			t.Fatalf("reader conn %d got %q, want '1'", i, val)
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO test_kv (k, v) VALUES ('bad', '2')`); err == nil {
			t.Fatalf("reader conn %d allowed write query; expected query_only rejection", i)
		}
	}

	// Release held connections so concurrent goroutines can share the reader pool.
	for i, c := range conns {
		_ = c.Close()
		conns[i] = nil
	}

	// Concurrent reads and serialized writes under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var v string
			if err := pools.Reader.QueryRowContext(ctx, `SELECT v FROM test_kv WHERE k = 'alpha'`).Scan(&v); err != nil {
				errs <- fmt.Errorf("concurrent read %d: %w", id, err)
			}
		}(g)
	}
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if _, err := pools.Writer.ExecContext(ctx, `INSERT OR REPLACE INTO test_kv (k, v) VALUES (?, ?)`, fmt.Sprintf("k%d", id), "ok"); err != nil {
				errs <- fmt.Errorf("concurrent write %d: %w", id, err)
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if err := pools.CheckpointPassive(ctx); err != nil {
		t.Fatalf("CheckpointPassive failed: %v", err)
	}
}
