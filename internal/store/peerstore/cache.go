package peerstore

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
)

const (
	// DefaultCacheMaxEntries bounds the total number of cached entity records.
	DefaultCacheMaxEntries = 4096
	// DefaultCacheTTL bounds how long cached entity records remain valid.
	DefaultCacheTTL = 15 * time.Minute
)

var _ peers.Cache = (*BoundedCache)(nil)

type entityKind uint8

const (
	kindUser entityKind = iota + 1
	kindUserFull
	kindChat
	kindChatFull
	kindChannel
	kindChannelFull
)

type cacheKey struct {
	kind entityKind
	id   int64
}

type cacheEntry struct {
	key       cacheKey
	val       any
	expiresAt time.Time
}

// BoundedCache implements peers.Cache with a strict maximum entry count,
// LRU eviction, and lazy TTL expiration without background goroutines.
type BoundedCache struct {
	mux        sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	items      map[cacheKey]*list.Element
	order      *list.List
}

// NewBoundedCache creates a bounded peers.Cache. Zero/negative values use defaults.
func NewBoundedCache(maxEntries int, ttl time.Duration) *BoundedCache {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheMaxEntries
	}
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &BoundedCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		items:      make(map[cacheKey]*list.Element, maxEntries),
		order:      list.New(),
	}
}

// Len returns the current number of entries in the cache.
func (c *BoundedCache) Len() int {
	c.mux.Lock()
	defer c.mux.Unlock()
	return len(c.items)
}

func (c *BoundedCache) set(kind entityKind, id int64, val any) {
	if val == nil {
		return
	}
	now := c.now()
	exp := now.Add(c.ttl)
	k := cacheKey{kind: kind, id: id}

	c.mux.Lock()
	defer c.mux.Unlock()

	if elem, ok := c.items[k]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.val = val
		entry.expiresAt = exp
		c.order.MoveToFront(elem)
		return
	}

	// Purge expired entries from the back first before evicting live LRU items.
	for c.order.Len() >= c.maxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*cacheEntry)
		c.order.Remove(back)
		delete(c.items, entry.key)
	}

	elem := c.order.PushFront(&cacheEntry{
		key:       k,
		val:       val,
		expiresAt: exp,
	})
	c.items[k] = elem
}

func (c *BoundedCache) get(kind entityKind, id int64) (any, bool) {
	now := c.now()
	k := cacheKey{kind: kind, id: id}

	c.mux.Lock()
	defer c.mux.Unlock()

	elem, ok := c.items[k]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cacheEntry)
	if !now.Before(entry.expiresAt) {
		c.order.Remove(elem)
		delete(c.items, k)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return entry.val, true
}

func (c *BoundedCache) SaveUsers(_ context.Context, users ...*tg.User) error {
	for _, u := range users {
		if u != nil {
			c.set(kindUser, u.GetID(), u)
		}
	}
	return nil
}

func (c *BoundedCache) SaveUserFulls(_ context.Context, users ...*tg.UserFull) error {
	for _, u := range users {
		if u != nil {
			c.set(kindUserFull, u.GetID(), u)
		}
	}
	return nil
}

func (c *BoundedCache) FindUser(_ context.Context, id int64) (*tg.User, bool, error) {
	v, ok := c.get(kindUser, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.User), true, nil
}

func (c *BoundedCache) FindUserFull(_ context.Context, id int64) (*tg.UserFull, bool, error) {
	v, ok := c.get(kindUserFull, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.UserFull), true, nil
}

func (c *BoundedCache) SaveChats(_ context.Context, chats ...*tg.Chat) error {
	for _, ch := range chats {
		if ch != nil {
			c.set(kindChat, ch.GetID(), ch)
		}
	}
	return nil
}

func (c *BoundedCache) SaveChatFulls(_ context.Context, chats ...*tg.ChatFull) error {
	for _, ch := range chats {
		if ch != nil {
			c.set(kindChatFull, ch.GetID(), ch)
		}
	}
	return nil
}

func (c *BoundedCache) FindChat(_ context.Context, id int64) (*tg.Chat, bool, error) {
	v, ok := c.get(kindChat, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.Chat), true, nil
}

func (c *BoundedCache) FindChatFull(_ context.Context, id int64) (*tg.ChatFull, bool, error) {
	v, ok := c.get(kindChatFull, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.ChatFull), true, nil
}

func (c *BoundedCache) SaveChannels(_ context.Context, channels ...*tg.Channel) error {
	for _, ch := range channels {
		if ch != nil {
			c.set(kindChannel, ch.GetID(), ch)
		}
	}
	return nil
}

func (c *BoundedCache) SaveChannelFulls(_ context.Context, channels ...*tg.ChannelFull) error {
	for _, ch := range channels {
		if ch != nil {
			c.set(kindChannelFull, ch.GetID(), ch)
		}
	}
	return nil
}

func (c *BoundedCache) FindChannel(_ context.Context, id int64) (*tg.Channel, bool, error) {
	v, ok := c.get(kindChannel, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.Channel), true, nil
}

func (c *BoundedCache) FindChannelFull(_ context.Context, id int64) (*tg.ChannelFull, bool, error) {
	v, ok := c.get(kindChannelFull, id)
	if !ok {
		return nil, false, nil
	}
	return v.(*tg.ChannelFull), true, nil
}
