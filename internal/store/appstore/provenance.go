package appstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultBotSentTTL is the retention window for durable bot-sent provenance.
	DefaultBotSentTTL = 30 * 24 * time.Hour
	// MaxBotSentMessagesPerOwner caps durable provenance rows per owner.
	MaxBotSentMessagesPerOwner = 10000
	botSentPruneBatchSize      = 64
)

// RecordBotSentMessage durably records a (owner, peer, msgID) tuple sent by ORVEX
// so outgoing update echoes and replays remain identifiable across restarts and
// in-memory cache evictions, while enforcing bounded TTL and per-owner retention.
func (s *SQLiteStore) RecordBotSentMessage(ctx context.Context, ownerUserID int64, peerKind int, peerID int64, msgID int, sentAt int64) error {
	if ownerUserID <= 0 || peerID == 0 || msgID <= 0 {
		return nil
	}
	if _, err := s.pools.Writer.ExecContext(ctx, `
INSERT INTO bot_sent_messages (owner_user_id, peer_kind, peer_id, msg_id, sent_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(owner_user_id, peer_kind, peer_id, msg_id) DO NOTHING
`, ownerUserID, peerKind, peerID, msgID, sentAt); err != nil {
		return fmt.Errorf("appstore: record bot sent message: %w", err)
	}

	// Best-effort bounded retention: prune expired rows and cap per-owner count.
	cutoff := sentAt - int64(DefaultBotSentTTL.Seconds())
	if cutoff > 0 {
		_, _ = s.pools.Writer.ExecContext(ctx, `
DELETE FROM bot_sent_messages
WHERE rowid IN (
	SELECT rowid FROM bot_sent_messages
	WHERE owner_user_id = ? AND sent_at < ?
	LIMIT ?
)`, ownerUserID, cutoff, botSentPruneBatchSize)
	}
	_, _ = s.pools.Writer.ExecContext(ctx, `
DELETE FROM bot_sent_messages
WHERE rowid IN (
	SELECT rowid FROM bot_sent_messages
	WHERE owner_user_id = ?
	ORDER BY sent_at DESC, rowid DESC
	LIMIT -1 OFFSET ?
)`, ownerUserID, MaxBotSentMessagesPerOwner)

	return nil
}

// IsBotSentMessage reports whether (owner, peer, msgID) was durably recorded as
// an ORVEX-originated outgoing message.
func (s *SQLiteStore) IsBotSentMessage(ctx context.Context, ownerUserID int64, peerKind int, peerID int64, msgID int) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || msgID <= 0 {
		return false, nil
	}
	var one int
	err := s.pools.Reader.QueryRowContext(ctx, `
SELECT 1 FROM bot_sent_messages
WHERE owner_user_id = ? AND peer_kind = ? AND peer_id = ? AND msg_id = ?
`, ownerUserID, peerKind, peerID, msgID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: check bot sent message: %w", err)
	}
	return true, nil
}
