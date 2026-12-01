package runtime

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	defaultAdminCacheTTL        = 10 * time.Second
	defaultAdminCacheRPCTimeout = 10 * time.Second
)

// AdminCheckFunc queries whether userID is an admin in peer.
type AdminCheckFunc func(ctx context.Context, peer PeerKey, userID int64) (bool, error)

// AdminCacheConfig configures the bounded, singleflight-deduplicated AdminCache.
type AdminCacheConfig struct {
	TTL        time.Duration
	MaxEntries int
	RPCTimeout time.Duration
	RootCtx    context.Context
	Check      AdminCheckFunc
	Now        func() time.Time
}

type adminCacheKey struct {
	peer   PeerKey
	userID int64
}

type adminCacheEntry struct {
	isAdmin   bool
	expiresAt time.Time
}

type adminInflightCall struct {
	done    chan struct{}
	isAdmin bool
	err     error
	stale   bool
	waiters int
}

// AdminCache caches per-(PeerKey, UserID) admin checks with bounded capacity,
// fixed TTL (default 10s), singleflight deduplication using a detached bounded
// RPC context, and stale-write protection across invalidations.
type AdminCache struct {
	ttl        time.Duration
	maxEntries int
	rpcTimeout time.Duration
	rootCtx    context.Context
	check      AdminCheckFunc
	now        func() time.Time

	mu       sync.Mutex
	entries  map[adminCacheKey]adminCacheEntry
	order    []adminCacheKey
	inflight map[adminCacheKey]*adminInflightCall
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
		ttl:        cfg.TTL,
		maxEntries: cfg.MaxEntries,
		rpcTimeout: cfg.RPCTimeout,
		rootCtx:    cfg.RootCtx,
		check:      cfg.Check,
		now:        cfg.Now,
		entries:    make(map[adminCacheKey]adminCacheEntry, cfg.MaxEntries),
		order:      make([]adminCacheKey, 0, cfg.MaxEntries),
		inflight:   make(map[adminCacheKey]*adminInflightCall),
	}, nil
}

// Len returns the current number of cached entries.
func (c *AdminCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// InflightWaiters returns the number of callers currently awaiting an in-flight
// lookup for (peer, userID).
func (c *AdminCache) InflightWaiters(peer PeerKey, userID int64) int {
	key := adminCacheKey{peer: peer, userID: userID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.inflight[key]; ok {
		return call.waiters
	}
	return 0
}

// Invalidate removes any cached entry for (peer, userID) and marks any
// currently in-flight lookup for that key as stale so it will not repopulate
// the cache.
func (c *AdminCache) Invalidate(peer PeerKey, userID int64) {
	key := adminCacheKey{peer: peer, userID: userID}
	c.mu.Lock()
	delete(c.entries, key)
	if call, ok := c.inflight[key]; ok {
		call.stale = true
	}
	c.mu.Unlock()
}

// InvalidatePeer removes all cached entries for peer and marks any in-flight
// lookups for peer as stale.
func (c *AdminCache) InvalidatePeer(peer PeerKey) {
	c.mu.Lock()
	for k := range c.entries {
		if k.peer == peer {
			delete(c.entries, k)
		}
	}
	for k, call := range c.inflight {
		if k.peer == peer {
			call.stale = true
		}
	}
	c.mu.Unlock()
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
			c.mu.Unlock()
			return ent.isAdmin, nil
		}
		delete(c.entries, key)
	}

	call, exists := c.inflight[key]
	if !exists {
		call = &adminInflightCall{done: make(chan struct{}), waiters: 1}
		c.inflight[key] = call
		c.mu.Unlock()

		// Execute the singleflight RPC with a detached bounded context derived from
		// rootCtx so caller 1 cancellation does not abort caller 2.
		go func() {
			rpcCtx, cancel := context.WithTimeout(c.rootCtx, c.rpcTimeout)
			defer cancel()

			isAdmin, err := c.check(rpcCtx, peer, userID)

			c.mu.Lock()
			call.isAdmin = isAdmin
			call.err = err
			if err == nil && !call.stale {
				c.putLocked(key, isAdmin, c.now().Add(c.ttl))
			}
			delete(c.inflight, key)
			close(call.done)
			c.mu.Unlock()
		}()
	} else {
		call.waiters++
		c.mu.Unlock()
	}

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-call.done:
		return call.isAdmin, call.err
	}
}

func (c *AdminCache) putLocked(key adminCacheKey, isAdmin bool, expiresAt time.Time) {
	if _, exists := c.entries[key]; !exists {
		for len(c.entries) >= c.maxEntries && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
		c.order = append(c.order, key)
	}
	c.entries[key] = adminCacheEntry{
		isAdmin:   isAdmin,
		expiresAt: expiresAt,
	}
}
