package appstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func openPhase3AppStore(t *testing.T) (*SQLiteStore, *sqlite.Pools) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "appstore_p3.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		t.Fatalf("Migrate Phase3: %v", err)
	}
	store, err := NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	return store, pools
}

func TestAppStoreAFKLifecycleBoundsAndErrors(t *testing.T) {
	ctx := context.Background()
	store, pools := openPhase3AppStore(t)
	const ownerID int64 = 101

	// 1. Missing AFK row returns Enabled=false.
	st, err := store.GetAFK(ctx, ownerID)
	if err != nil || st.Enabled {
		t.Fatalf("initial GetAFK = (%+v, %v), want Enabled=false", st, err)
	}

	// 2. Enable AFK, then update reason (preserves ActivatedAt), then clear atomically.
	st, err = store.SetAFK(ctx, ownerID, "lunch", 1000)
	if err != nil || !st.Enabled || st.Reason != "lunch" || st.ActivatedAt != 1000 {
		t.Fatalf("SetAFK 1 = (%+v, %v)", st, err)
	}
	st2, err := store.SetAFK(ctx, ownerID, "meeting", 1100)
	if err != nil || !st2.Enabled || st2.Reason != "meeting" || st2.ActivatedAt != 1000 || st2.UpdatedAt != 1100 {
		t.Fatalf("SetAFK 2 = (%+v, %v)", st2, err)
	}
	cleared, err := store.ClearAFKIfEnabled(ctx, ownerID, 1200)
	if err != nil || !cleared {
		t.Fatalf("ClearAFKIfEnabled 1 = (%v, %v), want (true, nil)", cleared, err)
	}
	cleared2, err := store.ClearAFKIfEnabled(ctx, ownerID, 1201)
	if err != nil || cleared2 {
		t.Fatalf("ClearAFKIfEnabled 2 = (%v, %v), want (false, nil)", cleared2, err)
	}

	// 3. Reject oversized reason on write and on read of legacy/corrupt row.
	oversized := strings.Repeat("a", MaxAFKReasonBytes+1)
	if _, err := store.SetAFK(ctx, ownerID, oversized, 1300); !errors.Is(err, ErrAFKReasonTooLong) {
		t.Fatalf("oversized SetAFK = %v, want ErrAFKReasonTooLong", err)
	}
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO afk_state (owner_user_id, enabled, reason, activated_at, updated_at) VALUES (?, 1, ?, 1, 1)`,
		ownerID, oversized,
	); err != nil {
		t.Fatalf("insert corrupt afk row: %v", err)
	}
	if _, err := store.GetAFK(ctx, ownerID); !errors.Is(err, ErrAFKReasonTooLong) {
		t.Fatalf("corrupt GetAFK = %v, want ErrAFKReasonTooLong", err)
	}

	// 4. Context cancellation propagates error.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.GetAFK(cCtx, ownerID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled GetAFK = %v, want context.Canceled", err)
	}
}

func TestAppStorePMPermitLifecycleExpiryPruningAndCap(t *testing.T) {
	ctx := context.Background()
	store, _ := openPhase3AppStore(t)
	const ownerID int64 = 101

	// 1. Config bounds.
	if err := store.SetPMConfig(ctx, ownerID, true, 0, "hi", 100); !errors.Is(err, ErrPMConfigInvalid) {
		t.Fatalf("invalid max_warns = %v, want ErrPMConfigInvalid", err)
	}
	if err := store.SetPMConfig(ctx, ownerID, true, 2, "Please wait", 100); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}
	cfg, found, err := store.GetPMConfig(ctx, ownerID)
	if err != nil || !found || !cfg.Enabled || cfg.MaxWarns != 2 {
		t.Fatalf("GetPMConfig = (%+v, %v, %v)", cfg, found, err)
	}

	// 2. Warning progression -> maxWarns=2 sends 2 warnings, 3rd triggers local blocked.
	// Also verify C2 replay idempotency (replaying same msgID does NOT increment warn_count,
	// and MarkPMWarningSent persists LastWarnSent until a newer msgID is recorded).
	p1, rep1, err := store.RecordPMWarning(ctx, ownerID, 2001, 10, 2, 1000, time.Hour)
	if err != nil || rep1 || p1.Status != PMStatusPending || p1.WarnCount != 1 || p1.LastWarnSent {
		t.Fatalf("warn 1 = (%+v, %v, %v)", p1, rep1, err)
	}
	if err := store.MarkPMWarningSent(ctx, ownerID, 2001, 10, 1001); err != nil {
		t.Fatalf("MarkPMWarningSent(10): %v", err)
	}
	p1Replay, rep1Replay, err := store.RecordPMWarning(ctx, ownerID, 2001, 10, 2, 1002, time.Hour)
	if err != nil || !rep1Replay || p1Replay.Status != PMStatusPending || p1Replay.WarnCount != 1 || !p1Replay.LastWarnSent {
		t.Fatalf("warn 1 replay = (%+v, %v, %v), want replayed=true warn_count=1 LastWarnSent=true", p1Replay, rep1Replay, err)
	}
	// Stale msgID must not overwrite LastWarnSent=true; a newer msgID=11 must reset LastWarnSent=false.
	if err := store.MarkPMWarningSent(ctx, ownerID, 2001, 9, 1002); err != nil {
		t.Fatalf("MarkPMWarningSent(stale 9): %v", err)
	}
	p2, rep2, err := store.RecordPMWarning(ctx, ownerID, 2001, 11, 2, 1003, time.Hour)
	if err != nil || rep2 || p2.Status != PMStatusPending || p2.WarnCount != 2 || p2.LastWarnSent {
		t.Fatalf("warn 2 (msgID=11) = (%+v, %v, %v), want replayed=false warn_count=2 LastWarnSent=false", p2, rep2, err)
	}
	p2Replay, rep2Replay, err := store.RecordPMWarning(ctx, ownerID, 2001, 11, 2, 1010, time.Hour)
	if err != nil || !rep2Replay || p2Replay.Status != PMStatusPending || p2Replay.WarnCount != 2 || p2Replay.LastWarnSent {
		t.Fatalf("warn 2 replay = (%+v, %v, %v)", p2Replay, rep2Replay, err)
	}
	p3, _, err := store.RecordPMWarning(ctx, ownerID, 2001, 12, 2, 1020, time.Hour)
	if err != nil || p3.Status != PMStatusBlocked || p3.WarnCount != 2 || p3.ExpiresAt != 0 {
		t.Fatalf("warn 3 = (%+v, %v)", p3, err)
	}
	// Blocked peer remains suppressed.
	p4, _, err := store.RecordPMWarning(ctx, ownerID, 2001, 13, 2, 1030, time.Hour)
	if err != nil || p4.Status != PMStatusBlocked || p4.WarnCount != 2 {
		t.Fatalf("warn 4 on blocked = (%+v, %v)", p4, err)
	}

	// 3. Approved peer bypasses warnings until expiry; expired approval is treated as unapproved.
	if err := store.SetPMPeerStatus(ctx, ownerID, 2002, PMStatusApproved, 1000, 10*time.Second); err != nil {
		t.Fatalf("approve 2002: %v", err)
	}
	appState, _, err := store.RecordPMWarning(ctx, ownerID, 2002, 20, 2, 1005, time.Hour)
	if err != nil || appState.Status != PMStatusApproved {
		t.Fatalf("unexpired approved = (%+v, %v)", appState, err)
	}
	// After expiry (1015 > 1010), GetPMPeer treats as unapproved (found=false) and RecordPMWarning warns anew.
	if _, found, err := store.GetPMPeer(ctx, ownerID, 2002, 1015); err != nil || found {
		t.Fatalf("expired approval GetPMPeer = (%v, %v), want found=false", found, err)
	}
	reWarn, _, err := store.RecordPMWarning(ctx, ownerID, 2002, 21, 2, 1015, time.Hour)
	if err != nil || reWarn.Status != PMStatusPending || reWarn.WarnCount != 1 {
		t.Fatalf("expired approval RecordPMWarning = (%+v, %v)", reWarn, err)
	}

	// 4. DeletePMPeer (disapprove).
	if err := store.DeletePMPeer(ctx, ownerID, 2002); err != nil {
		t.Fatalf("DeletePMPeer: %v", err)
	}
	if _, found, err := store.GetPMPeer(ctx, ownerID, 2002, 1016); err != nil || found {
		t.Fatalf("after DeletePMPeer found=%v err=%v", found, err)
	}

	// 5. Bounded pruning (<= 64 expired pending & approved rows) + 1000-row cap enforcement.
	store2, pools2 := openPhase3AppStore(t)
	tx, err := pools2.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	for i := 1; i <= 70; i++ {
		stName := "pending"
		if i%2 == 0 {
			stName = "approved"
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, expires_at, updated_at)
			 VALUES (?, ?, ?, 1, 10, 50, 10)`,
			ownerID, i, stName,
		); err != nil {
			t.Fatalf("seed expired %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
	// One RecordPMWarning prunes 64 expired rows and inserts 1 new row -> 70 - 64 + 1 = 7 rows remain.
	if _, _, err := store2.RecordPMWarning(ctx, ownerID, 9999, 1, 3, 100, time.Hour); err != nil {
		t.Fatalf("RecordPMWarning after expired seed: %v", err)
	}
	var remaining int
	if err := pools2.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmpermit_peers WHERE owner_user_id = ?`, ownerID).Scan(&remaining); err != nil {
		t.Fatalf("count remaining: %v", err)
	}
	if remaining != 7 {
		t.Fatalf("remaining after bounded 64-row prune = %d, want 7", remaining)
	}

	// Fill remaining capacity up to MaxPMPeerEntriesPerOwner with non-expired blocked rows
	// (after pruning the remaining 6 expired rows via a second warning call), then verify 1001st fails.
	if _, _, err := store2.RecordPMWarning(ctx, ownerID, 9998, 2, 3, 100, time.Hour); err != nil {
		t.Fatalf("second RecordPMWarning to finish pruning: %v", err)
	}
	var nonExpired int
	if err := pools2.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmpermit_peers WHERE owner_user_id = ?`, ownerID).Scan(&nonExpired); err != nil {
		t.Fatalf("count nonExpired: %v", err)
	}
	tx2, err := pools2.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx tx2: %v", err)
	}
	for i := 10000; i < 10000+MaxPMPeerEntriesPerOwner-nonExpired; i++ {
		if _, err := tx2.ExecContext(ctx,
			`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, expires_at, updated_at)
			 VALUES (?, ?, 'blocked', 3, 10, 0, 10)`,
			ownerID, i,
		); err != nil {
			t.Fatalf("insert blocked peer %d: %v", i, err)
		}
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}
	if _, _, err := store2.RecordPMWarning(ctx, ownerID, 55555, 3, 3, 100, time.Hour); !errors.Is(err, ErrPMPeerLimitExceeded) {
		t.Fatalf("1001st peer RecordPMWarning = %v, want ErrPMPeerLimitExceeded", err)
	}

	// 6. Corrupt status/expiry invariants fail closed with ErrPMCorruptRecord.
	corruptCases := []struct {
		peerID    int64
		status    string
		expiresAt int64
	}{
		{peerID: 70001, status: "approved", expiresAt: 0},
		{peerID: 70002, status: "pending", expiresAt: 0},
		{peerID: 70003, status: "blocked", expiresAt: 999999},
	}
	for _, tc := range corruptCases {
		if _, err := pools2.Writer.ExecContext(ctx,
			`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, expires_at, updated_at)
			 VALUES (?, ?, ?, 1, 10, ?, 10)`,
			ownerID, tc.peerID, tc.status, tc.expiresAt,
		); err != nil {
			t.Fatalf("insert corrupt peer %d: %v", tc.peerID, err)
		}
		if _, _, err := store2.GetPMPeer(ctx, ownerID, tc.peerID, 100); !errors.Is(err, ErrPMCorruptRecord) {
			t.Fatalf("GetPMPeer corrupt (%s, %d) = %v, want ErrPMCorruptRecord", tc.status, tc.expiresAt, err)
		}
		if _, _, err := store2.RecordPMWarning(ctx, ownerID, tc.peerID, 1, 3, 100, time.Hour); !errors.Is(err, ErrPMCorruptRecord) {
			t.Fatalf("RecordPMWarning corrupt (%s, %d) = %v, want ErrPMCorruptRecord", tc.status, tc.expiresAt, err)
		}
	}
}

func TestAppStoreNotesCRUDLimitsAndConcurrency(t *testing.T) {
	ctx := context.Background()
	store, pools := openPhase3AppStore(t)
	const ownerID int64 = 101

	// 1. Normalization & CRUD.
	n, err := store.SaveNote(ctx, ownerID, "  My_Note-1 ", "hello world", 100)
	if err != nil || n.Name != "my_note-1" || n.Content != "hello world" {
		t.Fatalf("SaveNote = (%+v, %v)", n, err)
	}
	got, err := store.GetNote(ctx, ownerID, "MY_NOTE-1")
	if err != nil || got.Content != "hello world" {
		t.Fatalf("GetNote = (%+v, %v)", got, err)
	}
	// Overwrite preserves CreatedAt.
	n2, err := store.SaveNote(ctx, ownerID, "my_note-1", "updated", 200)
	if err != nil || n2.CreatedAt != 100 || n2.UpdatedAt != 200 {
		t.Fatalf("overwrite SaveNote = (%+v, %v)", n2, err)
	}

	// 2. Invalid names & oversized content.
	for _, badName := range []string{"", "bad name", "bad/name", strings.Repeat("a", MaxNoteNameBytes+1)} {
		if _, err := store.SaveNote(ctx, ownerID, badName, "x", 100); !errors.Is(err, ErrInvalidNoteName) {
			t.Fatalf("SaveNote(%q) = %v, want ErrInvalidNoteName", badName, err)
		}
	}
	if _, err := store.SaveNote(ctx, ownerID, "big", strings.Repeat("x", MaxNoteContentBytes+1), 100); !errors.Is(err, ErrNoteContentInvalid) {
		t.Fatalf("oversized content err = %v, want ErrNoteContentInvalid", err)
	}

	// Legacy oversized content fails closed on both GetNote and ListNotes (no partial results).
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT INTO notes (owner_user_id, name, content, created_at, updated_at) VALUES (?, 'corrupt', ?, 1, 1)`,
		ownerID, strings.Repeat("z", MaxNoteContentBytes+1),
	); err != nil {
		t.Fatalf("insert corrupt note: %v", err)
	}
	if _, err := store.GetNote(ctx, ownerID, "corrupt"); !errors.Is(err, ErrNoteContentInvalid) {
		t.Fatalf("corrupt GetNote = %v, want ErrNoteContentInvalid", err)
	}
	if listErr, err := store.ListNotes(ctx, ownerID, 10, 0); !errors.Is(err, ErrNoteContentInvalid) || listErr != nil {
		t.Fatalf("corrupt ListNotes = (%+v, %v), want (nil, ErrNoteContentInvalid)", listErr, err)
	}
	_ = store.DeleteNote(ctx, ownerID, "corrupt")

	// Legacy non-canonical/invalid note name fails closed on ListNotes.
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT INTO notes (owner_user_id, name, content, created_at, updated_at) VALUES (?, 'BadName', 'ok', 1, 1)`,
		ownerID,
	); err != nil {
		t.Fatalf("insert non-canonical note: %v", err)
	}
	if listErr, err := store.ListNotes(ctx, ownerID, 10, 0); !errors.Is(err, ErrInvalidNoteName) || listErr != nil {
		t.Fatalf("non-canonical ListNotes = (%+v, %v), want (nil, ErrInvalidNoteName)", listErr, err)
	}
	if _, err := pools.Writer.ExecContext(ctx, `DELETE FROM notes WHERE owner_user_id = ? AND name = 'BadName'`, ownerID); err != nil {
		t.Fatalf("cleanup BadName: %v", err)
	}

	// 3. Delete & missing error.
	if err := store.DeleteNote(ctx, ownerID, "my_note-1"); err != nil {
		t.Fatalf("DeleteNote: %v", err)
	}
	if err := store.DeleteNote(ctx, ownerID, "my_note-1"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("repeat DeleteNote = %v, want ErrNoteNotFound", err)
	}

	// 4. Total bytes cap (128 KiB) & count cap (100) + paginated ListNotes.
	chunk := strings.Repeat("b", MaxNoteContentBytes)
	for i := 0; i < 31; i++ {
		if _, err := store.SaveNote(ctx, ownerID, fmt.Sprintf("b%02d", i), chunk, 100); err != nil {
			t.Fatalf("SaveNote b%02d: %v", i, err)
		}
	}
	// Updating existing key within budget succeeds; adding 32nd 4 KiB note exceeds 128 KiB (32*4096 + keys > 128 KiB).
	if _, err := store.SaveNote(ctx, ownerID, "b00", chunk, 101); err != nil {
		t.Fatalf("update b00 within budget: %v", err)
	}
	if _, err := store.SaveNote(ctx, ownerID, "b31", chunk, 102); !errors.Is(err, ErrNoteLimitExceeded) {
		t.Fatalf("exceeding 128 KiB note budget = %v, want ErrNoteLimitExceeded", err)
	}

	listPage, err := store.ListNotes(ctx, ownerID, 10, 5)
	if err != nil || len(listPage) != 10 || listPage[0].Name != "b05" {
		t.Fatalf("ListNotes(10, 5) = (%+v, %v)", listPage, err)
	}

	// Count cap on separate owner.
	const owner2 int64 = 202
	for i := 0; i < MaxNotesPerOwner; i++ {
		if _, err := store.SaveNote(ctx, owner2, fmt.Sprintf("n%03d", i), "x", 100); err != nil {
			t.Fatalf("SaveNote n%03d: %v", i, err)
		}
	}
	if _, err := store.SaveNote(ctx, owner2, "overflow", "x", 101); !errors.Is(err, ErrNoteLimitExceeded) {
		t.Fatalf("101st note = %v, want ErrNoteLimitExceeded", err)
	}

	// Legacy >100 notes fails closed on both GetNote and ListNotes.
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT INTO notes (owner_user_id, name, content, created_at, updated_at) VALUES (?, 'legacy_over_count', 'x', 1, 1)`,
		owner2,
	); err != nil {
		t.Fatalf("insert 101st legacy note: %v", err)
	}
	if _, err := store.GetNote(ctx, owner2, "n000"); !errors.Is(err, ErrNoteLimitExceeded) {
		t.Fatalf("legacy >100 GetNote = %v, want ErrNoteLimitExceeded", err)
	}
	if listErr, err := store.ListNotes(ctx, owner2, 10, 0); !errors.Is(err, ErrNoteLimitExceeded) || listErr != nil {
		t.Fatalf("legacy >100 ListNotes = (%+v, %v), want (nil, ErrNoteLimitExceeded)", listErr, err)
	}

	// Legacy >128 KiB total bytes fails closed on both GetNote and ListNotes.
	const owner4 int64 = 404
	for i := 0; i < 32; i++ {
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO notes (owner_user_id, name, content, created_at, updated_at) VALUES (?, ?, ?, 1, 1)`,
			owner4, fmt.Sprintf("leg%02d", i), chunk,
		); err != nil {
			t.Fatalf("insert legacy byte note %d: %v", i, err)
		}
	}
	if _, err := store.GetNote(ctx, owner4, "leg00"); !errors.Is(err, ErrNoteLimitExceeded) {
		t.Fatalf("legacy >128KiB GetNote = %v, want ErrNoteLimitExceeded", err)
	}
	if listErr, err := store.ListNotes(ctx, owner4, 10, 0); !errors.Is(err, ErrNoteLimitExceeded) || listErr != nil {
		t.Fatalf("legacy >128KiB ListNotes = (%+v, %v), want (nil, ErrNoteLimitExceeded)", listErr, err)
	}

	// 5. Concurrent -race across AFK, PM Permit, and Notes.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = store.SetAFK(ctx, 303, fmt.Sprintf("r-%d", idx), int64(idx+1))
			_, _ = store.ClearAFKIfEnabled(ctx, 303, int64(idx+2))
			_, _, _ = store.RecordPMWarning(ctx, 303, int64(500+idx%3), 100+idx, 3, int64(100+idx), time.Hour)
			// Concurrent duplicate msgID replay against same peer must remain idempotent.
			_, _, _ = store.RecordPMWarning(ctx, 303, 599, 9999, 3, 100, time.Hour)
			_, _ = store.SaveNote(ctx, 303, fmt.Sprintf("c%d", idx%4), "val", int64(100+idx))
			_, _ = store.ListNotes(ctx, 303, 10, 0)
		}(i)
	}
	wg.Wait()
}

func TestAppStorePMAutoApproveResetListAndAFKNotify(t *testing.T) {
	ctx := context.Background()
	store, _ := openPhase3AppStore(t)
	const ownerID int64 = 404

	// 1. Default AutoApprove=true even before config row exists, and preserved across SetPMConfig.
	cfg, found, err := store.GetPMConfig(ctx, ownerID)
	if err != nil || found || !cfg.AutoApprove {
		t.Fatalf("default GetPMConfig = (%+v, %v, %v), want AutoApprove=true", cfg, found, err)
	}
	if err := store.SetPMAutoApprove(ctx, ownerID, false, 100); err != nil {
		t.Fatalf("SetPMAutoApprove(false): %v", err)
	}
	if err := store.SetPMConfig(ctx, ownerID, true, 3, "hi", 101); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}
	cfg, found, err = store.GetPMConfig(ctx, ownerID)
	if err != nil || !found || !cfg.Enabled || cfg.AutoApprove {
		t.Fatalf("GetPMConfig after SetPMConfig = (%+v, %v, %v), want Enabled=true AutoApprove=false", cfg, found, err)
	}

	// 2. ResetPMPeer resets suppressed/approved peer to pending and returns false for unknown/expired.
	if err := store.SetPMPeerStatus(ctx, ownerID, 1001, PMStatusBlocked, 200, 0); err != nil {
		t.Fatalf("SetPMPeerStatus(blocked): %v", err)
	}
	resetFound, err := store.ResetPMPeer(ctx, ownerID, 1001, 205, time.Hour)
	if err != nil || !resetFound {
		t.Fatalf("ResetPMPeer(1001) = (%v, %v), want (true, nil)", resetFound, err)
	}
	st, ok, err := store.GetPMPeer(ctx, ownerID, 1001, 206)
	if err != nil || !ok || st.Status != PMStatusPending || st.WarnCount != 0 || st.LastWarnSent {
		t.Fatalf("peer 1001 after reset = (%+v, %v, %v), want pending warns=0", st, ok, err)
	}
	unknownFound, err := store.ResetPMPeer(ctx, ownerID, 9999, 206, time.Hour)
	if err != nil || unknownFound {
		t.Fatalf("ResetPMPeer(unknown) = (%v, %v), want (false, nil)", unknownFound, err)
	}

	// 3. ListPMPeers is bounded to MaxPMPeerListLimit (50) and excludes expired pending/approved.
	if err := store.SetPMPeerStatus(ctx, ownerID, 2000, PMStatusApproved, 100, time.Second); err != nil {
		t.Fatalf("SetPMPeerStatus(short ttl): %v", err)
	}
	for i := 0; i < 60; i++ {
		if err := store.SetPMPeerStatus(ctx, ownerID, int64(3000+i), PMStatusApproved, int64(300+i), time.Hour); err != nil {
			t.Fatalf("SetPMPeerStatus(%d): %v", i, err)
		}
	}
	list, hasMore, err := store.ListPMPeers(ctx, ownerID, 360, 100, 0)
	if err != nil || !hasMore || len(list) != MaxPMPeerListLimit {
		t.Fatalf("ListPMPeers page 1 = (%d, hasMore=%v, %v), want (%d, true, nil)", len(list), hasMore, err, MaxPMPeerListLimit)
	}
	list2, hasMore2, err := store.ListPMPeers(ctx, ownerID, 360, MaxPMPeerListLimit, MaxPMPeerListLimit)
	if err != nil || hasMore2 || len(list2) != 11 {
		t.Fatalf("ListPMPeers page 2 = (%d, hasMore=%v, %v), want (11, false, nil)", len(list2), hasMore2, err)
	}
	for _, item := range list {
		if item.PeerID == 2000 {
			t.Fatal("expired peer 2000 should not appear in ListPMPeers")
		}
	}

	// 4. AFK NotifyOnReturn preference persists on inactive row, across SetAFK, and ClearAFKWithNotify.
	if err := store.SetAFKNotify(ctx, ownerID, true, 500); err != nil {
		t.Fatalf("SetAFKNotify(true): %v", err)
	}
	afkSt, err := store.GetAFK(ctx, ownerID)
	if err != nil || afkSt.Enabled || !afkSt.NotifyOnReturn {
		t.Fatalf("GetAFK after SetAFKNotify = (%+v, %v), want Enabled=false NotifyOnReturn=true", afkSt, err)
	}
	if _, err := store.SetAFK(ctx, ownerID, "coffee", 501); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	cleared, notify, err := store.ClearAFKWithNotify(ctx, ownerID, 502)
	if err != nil || !cleared || !notify {
		t.Fatalf("ClearAFKWithNotify #1 = (%v, %v, %v), want (true, true, nil)", cleared, notify, err)
	}
	cleared2, notify2, err := store.ClearAFKWithNotify(ctx, ownerID, 503)
	if err != nil || cleared2 || notify2 {
		t.Fatalf("ClearAFKWithNotify #2 = (%v, %v, %v), want (false, false, nil)", cleared2, notify2, err)
	}
	afkSt, err = store.GetAFK(ctx, ownerID)
	if err != nil || afkSt.Enabled || !afkSt.NotifyOnReturn {
		t.Fatalf("GetAFK after clear = (%+v, %v), want NotifyOnReturn preserved", afkSt, err)
	}
}
