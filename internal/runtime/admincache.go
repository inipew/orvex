package runtime

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultAdminCacheTTL         = 10 * time.Second
	defaultAdminCacheRPCTimeout  = 10 * time.Second
	defaultAdminCacheMaxInflight = 64
)

// ErrAdminCacheInflightFull is returned fail-fast when the number of active
// unique in-flight admin lookups reaches MaxInflight.
var ErrAdminCacheInflightFull = errors.New("runtime: admin cache in-flight limit reached")

// AdminCheckFunc queries whether userID is an admin in peer.
type AdminCheckFunc func(ctx context.Context, peer PeerKey, userID int64) (bool, error)

// AdminCacheConfig configures the bounded, singleflight-deduplicated AdminCache.
type AdminCacheConfig struct {
	TTL         time.Duration
	MaxEntries  int
	MaxInflight int
	RPCTimeout  time.Duration
	RootCtx     context.Context
	Check       AdminCheckFunc
	Now         func() time.Time
}

type adminCacheKey struct {
	peer   PeerKey
	userID int64
}

type adminCacheEntry struct {
	isAdmin   bool
	expiresAt time.Time
	elem      *list.Element
}

type adminInflightCall struct {
	done    chan struct{}
	isAdmin bool
	err     error
	stale   bool
	waiters int
}

// AdminCache caches per-(PeerKey, UserID) admin checks with:
//   - bounded cache entries (O(1) eviction via container/list + map, zero stale key accumulation),
//   - bounded unique in-flight lookups (MaxInflight, fail-fast ErrAdminCacheInflightFull),
//   - generation-isolated singleflight where Invalidate/InvalidatePeer detaches
//     stale flights so new callers never join invalidated lookups and stale RPCs
//     never write back or delete newer flights,
//   - detached bounded RPC context so caller 1 cancellation does not abort caller 2.
//
// AdminCacheMetrics exposes low-cardinality atomic cache counters.
type AdminCacheMetrics struct {
	Hits          atomic.Uint64
	Misses        atomic.Uint64
	Errors        atomic.Uint64
	Invalidations atomic.Uint64
}

type AdminCache struct {
	ttl         time.Duration
	maxEntries  int
	maxInflight int
	rpcTimeout  time.Duration
	rootCtx     context.Context
	check       AdminCheckFunc
	now         func() time.Time
	metrics     AdminCacheMetrics

	mu             sync.Mutex
	entries        map[adminCacheKey]adminCacheEntry
	lruList        *list.List
	inflight       map[adminCacheKey]*adminInflightCall
	activeInflight int
}

// NewAdminCache validates cfg and constructs an AdminCache.
func NewAdminCache(cfg AdminCacheConfig) (*AdminCache, error) {
	if cfg.MaxEntries <= 0 {
		return nil, errors.New("runtime: AdminCache MaxEntries must be > 0")
	}
	if cfg.Check == nil {
		return nil, errors.New("runtime: AdminCache Check function must not be nil")
	}
	if cfg.TTL <= 0 {
		cfg.TTL = defaultAdminCacheTTL
	}
	if cfg.MaxInflight <= 0 {
		cfg.MaxInflight = defaultAdminCacheMaxInflight
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultAdminCacheRPCTimeout
	}
	if cfg.RootCtx == nil {
		cfg.RootCtx = context.Background()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &AdminCache{
		ttl:         cfg.TTL,
		maxEntries:  cfg.MaxEntries,
		maxInflight: cfg.MaxInflight,
		rpcTimeout:  cfg.RPCTimeout,
		rootCtx:     cfg.RootCtx,
		check:       cfg.Check,
		now:         cfg.Now,
		entries:     make(map[adminCacheKey]adminCacheEntry, cfg.MaxEntries),
		lruList:     list.New(),
		inflight:    make(map[adminCacheKey]*adminInflightCall),
	}, nil
}

// Metrics returns low-cardinality atomic counters for AdminCache.
func (c *AdminCache) Metrics() *AdminCacheMetrics {
	return &c.metrics
}

// Len returns the current number of cached entries.
func (c *AdminCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// EvictionQueueLen returns the cardinality of the internal eviction list
// (invariant: always equals Len() <= MaxEntries).
func (c *AdminCache) EvictionQueueLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lruList.Len()
}

// ActiveInflight returns the total number of currently executing RPC flights
// (including invalidated-but-still-running flights).
func (c *AdminCache) ActiveInflight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeInflight
}

// InflightWaiters returns the number of callers currently awaiting the active
// non-invalidated flight for (peer, userID).
func (c *AdminCache) InflightWaiters(peer PeerKey, userID int64) int {
	key := adminCacheKey{peer: peer, userID: userID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.inflight[key]; ok {
		return call.waiters
	}
	return 0
}

// Invalidate removes any cached entry for (peer, userID) and detaches any
// currently in-flight lookup for that key so subsequent callers never join the
// stale flight and the stale RPC cannot populate the cache.
func (c *AdminCache) Invalidate(peer PeerKey, userID int64) {
	key := adminCacheKey{peer: peer, userID: userID}
	c.mu.Lock()
	c.deleteEntryLocked(key)
	if call, ok := c.inflight[key]; ok {
		call.stale = true
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	c.metrics.Invalidations.Add(1)
}

// InvalidatePeer removes all cached entries for peer and detaches all in-flight
// lookups for peer.
func (c *AdminCache) InvalidatePeer(peer PeerKey) {
	c.mu.Lock()
	for k := range c.entries {
		if k.peer == peer {
			c.deleteEntryLocked(k)
		}
	}
	for k, call := range c.inflight {
		if k.peer == peer {
			call.stale = true
			delete(c.inflight, k)
		}
	}
	c.mu.Unlock()
	c.metrics.Invalidations.Add(1)
}

// IsAdmin returns whether userID has admin rights in peer, using cached
// results within TTL or deduplicating concurrent lookups via singleflight.
func (c *AdminCache) IsAdmin(ctx context.Context, peer PeerKey, userID int64) (bool, error) {
	if ctx == nil {
		return false, errors.New("runtime: ctx must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	key := adminCacheKey{peer: peer, userID: userID}
	now := c.now()

	c.mu.Lock()
	if ent, ok := c.entries[key]; ok {
		if now.Before(ent.expiresAt) {
			c.lruList.MoveToBack(ent.elem)
			c.mu.Unlock()
			c.metrics.Hits.Add(1)
			return ent.isAdmin, nil
		}
		c.deleteEntryLocked(key)
	}
	c.metrics.Misses.Add(1)

	call, exists := c.inflight[key]
	if !exists {
		if c.activeInflight >= c.maxInflight {
			c.mu.Unlock()
			c.metrics.Errors.Add(1)
			return false, ErrAdminCacheInflightFull
		}
		call = &adminInflightCall{done: make(chan struct{}), waiters: 1}
		c.inflight[key] = call
		c.activeInflight++
		c.mu.Unlock()

		// Execute the singleflight RPC with a detached bounded context derived from
		// rootCtx so caller 1 cancellation does not abort caller 2.
		go func(flight *adminInflightCall) {
			rpcCtx, cancel := context.WithTimeout(c.rootCtx, c.rpcTimeout)
			defer cancel()

			isAdmin, err := c.check(rpcCtx, peer, userID)

			c.mu.Lock()
			c.activeInflight--
			flight.isAdmin = isAdmin
			flight.err = err
			if err == nil && !flight.stale {
				c.putLocked(key, isAdmin, c.now().Add(c.ttl))
			} else if err != nil {
				c.metrics.Errors.Add(1)
			}
			// Only delete c.inflight[key] if it still points to THIS flight;
			// a newer generation flight after Invalidate must not be disturbed.
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			close(flight.done)
			c.mu.Unlock()
		}(call)
	} else {
		call.waiters++
		c.mu.Unlock()
	}

	defer func() {
		c.mu.Lock()
		if call.waiters > 0 {
			call.waiters--
		}
		c.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-call.done:
		return call.isAdmin, call.err
	}
}

func (c *AdminCache) deleteEntryLocked(key adminCacheKey) {
	if ent, ok := c.entries[key]; ok {
		if ent.elem != nil {
			c.lruList.Remove(ent.elem)
		}
		delete(c.entries, key)
	}
}

func (c *AdminCache) putLocked(key adminCacheKey, isAdmin bool, expiresAt time.Time) {
	if ent, exists := c.entries[key]; exists {
		ent.isAdmin = isAdmin
		ent.expiresAt = expiresAt
		c.lruList.MoveToBack(ent.elem)
		c.entries[key] = ent
		return
	}

	for len(c.entries) >= c.maxEntries {
		front := c.lruList.Front()
		if front == nil {
			break
		}
		oldestKey := front.Value.(adminCacheKey)
		c.lruList.Remove(front)
		delete(c.entries, oldestKey)
	}

	elem := c.lruList.PushBack(key)
	c.entries[key] = adminCacheEntry{
		isAdmin:   isAdmin,
		expiresAt: expiresAt,
		elem:      elem,
	}
}
