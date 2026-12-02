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
	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin record bot sent tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO bot_sent_messages (owner_user_id, peer_kind, peer_id, msg_id, sent_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(owner_user_id, peer_kind, peer_id, msg_id) DO NOTHING
`, ownerUserID, peerKind, peerID, msgID, sentAt); err != nil {
		return fmt.Errorf("appstore: record bot sent message: %w", err)
	}

	// Enforce bounded retention: prune expired rows and cap per-owner count.
	cutoff := sentAt - int64(DefaultBotSentTTL.Seconds())
	if cutoff > 0 {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM bot_sent_messages
WHERE rowid IN (
	SELECT rowid FROM bot_sent_messages
	WHERE owner_user_id = ? AND sent_at < ?
	LIMIT ?
)`, ownerUserID, cutoff, botSentPruneBatchSize); err != nil {
			return fmt.Errorf("appstore: prune expired bot sent messages: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM bot_sent_messages
WHERE rowid IN (
	SELECT rowid FROM bot_sent_messages
	WHERE owner_user_id = ?
	ORDER BY sent_at DESC, rowid DESC
	LIMIT -1 OFFSET ?
)`, ownerUserID, MaxBotSentMessagesPerOwner); err != nil {
		return fmt.Errorf("appstore: enforce bot sent messages cap: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit record bot sent tx: %w", err)
	}
	return nil
}

// IsBotSentMessage reports whether (owner, peer, msgID) was durably recorded as
// an ORVEX-originated outgoing message within DefaultBotSentTTL.
func (s *SQLiteStore) IsBotSentMessage(ctx context.Context, ownerUserID int64, peerKind int, peerID int64, msgID int) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || msgID <= 0 {
		return false, nil
	}
	cutoff := time.Now().Unix() - int64(DefaultBotSentTTL.Seconds())
	var one int
	err := s.pools.Reader.QueryRowContext(ctx, `
SELECT 1 FROM bot_sent_messages
WHERE owner_user_id = ? AND peer_kind = ? AND peer_id = ? AND msg_id = ? AND sent_at >= ?
`, ownerUserID, peerKind, peerID, msgID, cutoff).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: check bot sent message: %w", err)
	}
	return true, nil
}
