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

func TestBotSentProvenanceHardCapAndLookupExpiry(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "provenance_cap.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("sqlite.OpenPools: %v", err)
	}
	defer func() { _ = pools.Close() }()
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}
	st, err := NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}

	const ownerID int64 = 200
	const peerID int64 = 7777
	now := time.Now().Unix()

	// DP6-C2: expired row inserted directly without pruning must still be rejected on lookup.
	expiredAt := now - int64(DefaultBotSentTTL.Seconds()) - 60
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT INTO bot_sent_messages (owner_user_id, peer_kind, peer_id, msg_id, sent_at) VALUES (?, 1, ?, 999999, ?)`,
		ownerID, peerID, expiredAt,
	); err != nil {
		t.Fatalf("insert expired row: %v", err)
	}
	hit, err := st.IsBotSentMessage(ctx, ownerID, 1, peerID, 999999)
	if err != nil || hit {
		t.Fatalf("IsBotSentMessage(unpruned expired row) = (%v, %v), want (false, nil)", hit, err)
	}
	// Clean up the expired test row before testing the 10,000 hard cap.
	if _, err := pools.Writer.ExecContext(ctx, `DELETE FROM bot_sent_messages WHERE owner_user_id = ?`, ownerID); err != nil {
		t.Fatalf("cleanup expired row: %v", err)
	}

	// DP6-C1: seed MaxBotSentMessagesPerOwner rows, then add 5 more via RecordBotSentMessage.
	tx, err := pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO bot_sent_messages (owner_user_id, peer_kind, peer_id, msg_id, sent_at) VALUES (?, 1, ?, ?, ?)`,
	)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	for i := 1; i <= MaxBotSentMessagesPerOwner; i++ {
		if _, err := stmt.ExecContext(ctx, ownerID, peerID, i, now+int64(i)); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit seed: %v", err)
	}

	for i := 1; i <= 5; i++ {
		msgID := MaxBotSentMessagesPerOwner + i
		if err := st.RecordBotSentMessage(ctx, ownerID, 1, peerID, msgID, now+int64(msgID)); err != nil {
			t.Fatalf("RecordBotSentMessage(%d): %v", msgID, err)
		}
	}

	var count int
	if err := pools.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM bot_sent_messages WHERE owner_user_id = ?`, ownerID,
	).Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if count != MaxBotSentMessagesPerOwner {
		t.Fatalf("row count = %d, want %d", count, MaxBotSentMessagesPerOwner)
	}
	for i := 1; i <= 5; i++ {
		oldHit, err := st.IsBotSentMessage(ctx, ownerID, 1, peerID, i)
		if err != nil || oldHit {
			t.Fatalf("oldest row %d should be evicted, got (%v, %v)", i, oldHit, err)
		}
		newID := MaxBotSentMessagesPerOwner + i
		newHit, err := st.IsBotSentMessage(ctx, ownerID, 1, peerID, newID)
		if err != nil || !newHit {
			t.Fatalf("newest row %d should remain, got (%v, %v)", newID, newHit, err)
		}
	}
}
