package peerstore

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"

	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func TestSQLiteStoragePersistenceAndConcurrency(t *testing.T) {
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "peers.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer pools.Close()

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase1()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	st, err := NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}

	k := peers.Key{Prefix: "users_", ID: 1001}
	if _, found, err := st.Find(ctx, k); err != nil || found {
		t.Fatalf("expected not found initially, got found=%v err=%v", found, err)
	}

	if err := st.Save(ctx, k, peers.Value{AccessHash: 777}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.Save(ctx, k, peers.Value{AccessHash: 888}); err != nil {
		t.Fatalf("Save update: %v", err)
	}

	val, found, err := st.Find(ctx, k)
	if err != nil || !found || val.AccessHash != 888 {
		t.Fatalf("Find = (%+v, %v, %v), want (888, true, nil)", val, found, err)
	}

	if err := st.SavePhone(ctx, "+15550001", k); err != nil {
		t.Fatalf("SavePhone: %v", err)
	}
	pk, pv, found, err := st.FindPhone(ctx, "+15550001")
	if err != nil || !found || pk != k || pv.AccessHash != 888 {
		t.Fatalf("FindPhone = (%+v, %+v, %v, %v)", pk, pv, found, err)
	}

	if err := st.SaveContactsHash(ctx, 4242); err != nil {
		t.Fatalf("SaveContactsHash: %v", err)
	}
	h, err := st.GetContactsHash(ctx)
	if err != nil || h != 4242 {
		t.Fatalf("GetContactsHash = (%d, %v), want (4242, nil)", h, err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			gk := peers.Key{Prefix: "channel_", ID: 2000 + id}
			if err := st.Save(ctx, gk, peers.Value{AccessHash: 9000 + id}); err != nil {
				t.Errorf("concurrent Save: %v", err)
			}
			if _, ok, err := st.Find(ctx, gk); err != nil || !ok {
				t.Errorf("concurrent Find: ok=%v err=%v", ok, err)
			}
		}(int64(i))
	}
	wg.Wait()
}

func TestBoundedCacheEvictionTTLAndStorageIsolation(t *testing.T) {
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "peers_iso.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer pools.Close()

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase1()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	st, err := NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}

	// Persist peer 1 in SQLiteStorage.
	k1 := peers.Key{Prefix: "users_", ID: 1}
	if err := st.Save(ctx, k1, peers.Value{AccessHash: 111}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	now := time.Unix(1000, 0)
	cache := NewBoundedCache(2, 10*time.Second)
	cache.now = func() time.Time { return now }

	_ = cache.SaveUsers(ctx, &tg.User{ID: 1, AccessHash: 111})
	_ = cache.SaveUsers(ctx, &tg.User{ID: 2, AccessHash: 222})
	// Touch ID 1 so ID 2 becomes LRU.
	if _, ok, _ := cache.FindUser(ctx, 1); !ok {
		t.Fatal("expected user 1 in cache")
	}
	// Adding ID 3 must evict ID 2, keeping Len() == 2.
	_ = cache.SaveUsers(ctx, &tg.User{ID: 3, AccessHash: 333})
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2", cache.Len())
	}
	if _, ok, _ := cache.FindUser(ctx, 2); ok {
		t.Fatal("expected user 2 to be LRU-evicted")
	}

	// Advance clock past TTL; user 1 and 3 must expire from cache.
	now = now.Add(11 * time.Second)
	if _, ok, _ := cache.FindUser(ctx, 1); ok {
		t.Fatal("expected user 1 to be TTL-expired from cache")
	}

	// Persistent SQLiteStorage record for peer 1 MUST still exist!
	v, found, err := st.Find(ctx, k1)
	if err != nil || !found || v.AccessHash != 111 {
		t.Fatalf("persistent storage lost record after cache eviction/expiry: (%+v, %v, %v)", v, found, err)
	}
}

func TestBoundedCacheConcurrency(t *testing.T) {
	ctx := context.Background()
	cache := NewBoundedCache(16, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for j := int64(0); j < 20; j++ {
				uid := (id*20 + j) % 32
				_ = cache.SaveUsers(ctx, &tg.User{ID: uid})
				_, _, _ = cache.FindUser(ctx, uid)
				_ = cache.SaveChannels(ctx, &tg.Channel{ID: uid})
				_, _, _ = cache.FindChannel(ctx, uid)
			}
		}(int64(i))
	}
	wg.Wait()
	if cache.Len() > 16 {
		t.Fatalf("cache exceeded maxEntries: %d > 16", cache.Len())
	}
}
