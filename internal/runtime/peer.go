package runtime

import "encoding/binary"

// PeerKind distinguishes Telegram peer namespaces so identical numeric IDs
// across users, basic chats, and channels never collide in shard routing.
type PeerKind uint8

const (
	PeerUnknown PeerKind = iota
	PeerUser
	PeerChat
	PeerChannel
	PeerGlobal // Updates with no peer scope (e.g., account/auth/config).
)

// PeerKey is the composite sharding key used by Dispatcher.
type PeerKey struct {
	Kind PeerKind
	ID   int64
}

// ShardIndex returns the deterministic shard index in [0, numShards) using
// zero-allocation FNV-1a 64-bit hashing. PeerGlobal always normalizes ID to 0.
func (k PeerKey) ShardIndex(numShards int) int {
	if numShards <= 1 {
		return 0
	}
	id := k.ID
	if k.Kind == PeerGlobal {
		id = 0
	}

	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	h ^= uint64(k.Kind)
	h *= prime64

	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(id))
	for _, b := range buf {
		h ^= uint64(b)
		h *= prime64
	}
	return int(h % uint64(numShards))
}
