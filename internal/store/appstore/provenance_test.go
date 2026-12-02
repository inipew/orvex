package appstore

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func TestBotSentProvenanceReopenRetentionAndConcurrency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "provenance.db")

	open := func() (*sqlite.Pools, *SQLiteStore) {
		pools, err := sqlite.OpenPools(ctx, dbPath)
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
			t.Fatalf("sqlite.Migrate: %v", err)
		}
		st, err := NewSQLiteStore(pools)
		if err != nil {
			t.Fatalf("NewSQLiteStore: %v", err)
		}
		return pools, st
	}

	const ownerID int64 = 100
	const peerID int64 = 5555
	now := time.Now().Unix()

	// 1. Write provenance and an expired record, then close DB completely.
	pools1, st1 := open()
	expiredAt := now - int64(DefaultBotSentTTL.Seconds()) - 100
	if err := st1.RecordBotSentMessage(ctx, ownerID, 1, peerID, 10, expiredAt); err != nil {
		t.Fatalf("RecordBotSentMessage(expired): %v", err)
	}
	if err := st1.RecordBotSentMessage(ctx, ownerID, 1, peerID, 20, now); err != nil {
		t.Fatalf("RecordBotSentMessage(fresh): %v", err)
	}
	if err := pools1.Close(); err != nil {
		t.Fatalf("pools1.Close: %v", err)
	}

	// 2. Reopen DB from the same file (true restart): fresh record survives, expired record was pruned.
	pools2, st2 := open()
	defer func() { _ = pools2.Close() }()

	okFresh, err := st2.IsBotSentMessage(ctx, ownerID, 1, peerID, 20)
	if err != nil || !okFresh {
		t.Fatalf("IsBotSentMessage(fresh after reopen) = (%v, %v), want (true, nil)", okFresh, err)
	}
	okExpired, err := st2.IsBotSentMessage(ctx, ownerID, 1, peerID, 10)
	if err != nil || okExpired {
		t.Fatalf("IsBotSentMessage(expired after prune) = (%v, %v), want (false, nil)", okExpired, err)
	}

	// 3. Concurrent SQLite provenance writes and reads under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for i := 1; i <= 25; i++ {
				msgID := base*100 + i
				if err := st2.RecordBotSentMessage(ctx, ownerID, 1, peerID, msgID, now); err != nil {
					t.Errorf("concurrent RecordBotSentMessage: %v", err)
				}
				if _, err := st2.IsBotSentMessage(ctx, ownerID, 1, peerID, msgID); err != nil {
					t.Errorf("concurrent IsBotSentMessage: %v", err)
				}
			}
		}(g + 1)
	}
	wg.Wait()
}
