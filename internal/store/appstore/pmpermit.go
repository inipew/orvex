package appstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultPMMaxWarns is the default warning threshold before local suppression.
	DefaultPMMaxWarns = 3
	// MinPMMaxWarns is the minimum allowed max_warns configuration.
	MinPMMaxWarns = 1
	// MaxPMMaxWarns is the maximum allowed max_warns configuration.
	MaxPMMaxWarns = 10
	// MaxPMMessageBytes bounds custom PM Permit warning messages.
	MaxPMMessageBytes = 1024
	// MaxPMPeerEntriesPerOwner bounds the number of tracked peers per owner.
	MaxPMPeerEntriesPerOwner = 1000
	// DefaultPMPeerTTL is the default 30-day retention TTL for pending/approved peers.
	DefaultPMPeerTTL = 30 * 24 * time.Hour

	pmPruneBatchSize = 64
)

// PMPeerStatus represents the ORVEX-local PM Permit state for a peer.
// PMStatusBlocked is a local suppression state only (not a Telegram BlockUser RPC).
type PMPeerStatus string

const (
	PMStatusPending  PMPeerStatus = "pending"
	PMStatusApproved PMPeerStatus = "approved"
	PMStatusBlocked  PMPeerStatus = "blocked"
)

// TelegramBlockStatus represents the Telegram-side block operation state,
// tracked separately from the ORVEX-local PMPeerStatus.
type TelegramBlockStatus string

const (
	TGBlockNotRequested TelegramBlockStatus = "not_requested"
	TGBlockPending      TelegramBlockStatus = "block_pending"
	TGBlockBlocked      TelegramBlockStatus = "telegram_blocked"
	TGBlockFailed       TelegramBlockStatus = "block_failed"
	TGUnblockPending    TelegramBlockStatus = "unblock_pending"
	TGUnblockFailed     TelegramBlockStatus = "unblock_failed"
)

// BlockNoticeStatus represents the final block notice delivery state,
// tracked separately from local PMPeerStatus and TelegramBlockStatus.
type BlockNoticeStatus string

const (
	BlockNoticeNotRequired BlockNoticeStatus = "not_required"
	BlockNoticePending     BlockNoticeStatus = "notice_pending"
	BlockNoticeSent        BlockNoticeStatus = "notice_sent"
	BlockNoticeFailed      BlockNoticeStatus = "notice_failed"
)

var (
	// ErrPMConfigInvalid is returned when PM Permit configuration violates bounds.
	ErrPMConfigInvalid = errors.New("appstore: invalid pmpermit configuration")
	// ErrPMPeerLimitExceeded is returned when MaxPMPeerEntriesPerOwner is reached.
	ErrPMPeerLimitExceeded = errors.New("appstore: pmpermit peer tracking limit exceeded")
	// ErrPMCorruptRecord is returned when a persisted PM Permit row violates invariants.
	ErrPMCorruptRecord = errors.New("appstore: corrupt pmpermit record")
	// ErrPMOperationInFlight is returned when reset/delete conflicts with an active external RPC claim.
	ErrPMOperationInFlight = errors.New("appstore: pmpermit external operation in flight")
	// ErrPMDeleteBlockedByTelegramState is returned when disapprove/delete is blocked by pending/active Telegram state.
	ErrPMDeleteBlockedByTelegramState = errors.New("appstore: cannot delete peer with active or pending Telegram block state")
)

// PMConfig holds durable PM Permit policy settings for an owner account.
type PMConfig struct {
	OwnerUserID int64
	Enabled     bool
	MaxWarns    int
	Message     string
	AutoApprove bool
	UpdatedAt   int64
}

// MaxPMPeerListLimit caps the number of rows returned by ListPMPeers per call.
const MaxPMPeerListLimit = 50

// PMPeerState holds the durable per-peer PM Permit tracking state.
type PMPeerState struct {
	OwnerUserID            int64
	PeerID                 int64
	Status                 PMPeerStatus
	WarnCount              int
	LastWarnAt             int64
	LastWarnMsgID          int
	LastWarnSent           bool
	ExpiresAt              int64
	UpdatedAt              int64
	TelegramBlockStatus    TelegramBlockStatus
	TelegramBlockUpdatedAt int64
	TelegramBlockError     string
	BlockNoticeStatus      BlockNoticeStatus
	BlockNoticeUpdatedAt   int64
	BlockNoticeError       string
}

func isValidPMStatus(st PMPeerStatus) bool {
	return st == PMStatusPending || st == PMStatusApproved || st == PMStatusBlocked
}

func isValidTelegramBlockStatus(st TelegramBlockStatus) bool {
	switch st {
	case "", TGBlockNotRequested, TGBlockPending, TGBlockBlocked, TGBlockFailed, TGUnblockPending, TGUnblockFailed:
		return true
	default:
		return false
	}
}

func isValidBlockNoticeStatus(st BlockNoticeStatus) bool {
	switch st {
	case "", BlockNoticeNotRequired, BlockNoticePending, BlockNoticeSent, BlockNoticeFailed:
		return true
	default:
		return false
	}
}

func isValidPMRecord(st PMPeerStatus, warnCount int, expiresAt int64) bool {
	if warnCount < 0 {
		return false
	}
	switch st {
	case PMStatusPending, PMStatusApproved:
		return expiresAt > 0
	case PMStatusBlocked:
		return expiresAt == 0
	default:
		return false
	}
}

func isExpiredPMPeer(st PMPeerStatus, expiresAt, nowUnix int64) bool {
	return st != PMStatusBlocked && expiresAt <= nowUnix
}

// SetPMConfig persists PM Permit configuration for ownerUserID.
func (s *SQLiteStore) SetPMConfig(ctx context.Context, ownerUserID int64, enabled bool, maxWarns int, message string, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return errors.New("appstore: ownerUserID must be > 0")
	}
	if maxWarns < MinPMMaxWarns || maxWarns > MaxPMMaxWarns {
		return fmt.Errorf("%w: max_warns must be in [%d, %d]", ErrPMConfigInvalid, MinPMMaxWarns, MaxPMMaxWarns)
	}
	if len(message) > MaxPMMessageBytes {
		return fmt.Errorf("%w: message exceeds %d bytes", ErrPMConfigInvalid, MaxPMMessageBytes)
	}

	val := 0
	if enabled {
		val = 1
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO pmpermit_config (owner_user_id, enabled, max_warns, message, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(owner_user_id) DO UPDATE SET
			enabled    = excluded.enabled,
			max_warns  = excluded.max_warns,
			message    = excluded.message,
			updated_at = excluded.updated_at`,
		ownerUserID, val, maxWarns, message, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: upsert pmpermit config: %w", err)
	}
	return nil
}

// GetPMConfig loads PM Permit configuration for ownerUserID, failing closed if
// persisted values violate bounds.
func (s *SQLiteStore) GetPMConfig(ctx context.Context, ownerUserID int64) (PMConfig, bool, error) {
	if ctx == nil {
		return PMConfig{}, false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return PMConfig{}, false, errors.New("appstore: ownerUserID must be > 0")
	}

	var out PMConfig
	var enabledInt int
	var autoApproveInt int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT owner_user_id, enabled, max_warns, message, autoapprove, updated_at FROM pmpermit_config WHERE owner_user_id = ?`,
		ownerUserID,
	).Scan(&out.OwnerUserID, &enabledInt, &out.MaxWarns, &out.Message, &autoApproveInt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PMConfig{OwnerUserID: ownerUserID, MaxWarns: DefaultPMMaxWarns, AutoApprove: true}, false, nil
	}
	if err != nil {
		return PMConfig{}, false, fmt.Errorf("appstore: get pmpermit config: %w", err)
	}
	if out.MaxWarns < MinPMMaxWarns || out.MaxWarns > MaxPMMaxWarns || len(out.Message) > MaxPMMessageBytes {
		return PMConfig{}, false, ErrPMConfigInvalid
	}
	out.Enabled = enabledInt == 1
	out.AutoApprove = autoApproveInt == 1
	return out, true, nil
}

// SetPMAutoApprove persists the auto-approve setting for outgoing owner PMs,
// preserving existing enabled/max_warns/message or initializing defaults.
func (s *SQLiteStore) SetPMAutoApprove(ctx context.Context, ownerUserID int64, autoApprove bool, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return errors.New("appstore: ownerUserID must be > 0")
	}
	val := 0
	if autoApprove {
		val = 1
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO pmpermit_config (owner_user_id, enabled, max_warns, message, autoapprove, updated_at)
		 VALUES (?, 0, ?, '', ?, ?)
		 ON CONFLICT(owner_user_id) DO UPDATE SET
			autoapprove = excluded.autoapprove,
			updated_at  = excluded.updated_at`,
		ownerUserID, DefaultPMMaxWarns, val, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: set pmpermit autoapprove: %w", err)
	}
	return nil
}

// GetPMPeer returns the tracking state for (ownerUserID, peerID). Expired
// pending or approved rows are treated as unapproved (found=false) on read.
func (s *SQLiteStore) GetPMPeer(ctx context.Context, ownerUserID, peerID, nowUnix int64) (PMPeerState, bool, error) {
	if ctx == nil {
		return PMPeerState{}, false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 {
		return PMPeerState{}, false, errors.New("appstore: ownerUserID and peerID must be > 0")
	}

	var out PMPeerState
	var statusStr, tgStatusStr, noticeStatusStr string
	var lastWarnSentInt int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at, telegram_block_status, telegram_block_updated_at, telegram_block_error, block_notice_status, block_notice_updated_at, block_notice_error
		 FROM pmpermit_peers
		 WHERE owner_user_id = ? AND peer_id = ?`,
		ownerUserID, peerID,
	).Scan(&out.OwnerUserID, &out.PeerID, &statusStr, &out.WarnCount, &out.LastWarnAt, &out.LastWarnMsgID, &lastWarnSentInt, &out.ExpiresAt, &out.UpdatedAt, &tgStatusStr, &out.TelegramBlockUpdatedAt, &out.TelegramBlockError, &noticeStatusStr, &out.BlockNoticeUpdatedAt, &out.BlockNoticeError)
	out.TelegramBlockStatus = TelegramBlockStatus(tgStatusStr)
	out.BlockNoticeStatus = BlockNoticeStatus(noticeStatusStr)
	out.LastWarnSent = lastWarnSentInt == 1
	if errors.Is(err, sql.ErrNoRows) {
		return PMPeerState{}, false, nil
	}
	if err != nil {
		return PMPeerState{}, false, fmt.Errorf("appstore: get pmpermit peer: %w", err)
	}
	out.Status = PMPeerStatus(statusStr)
	if !isValidPMRecord(out.Status, out.WarnCount, out.ExpiresAt) || !isValidTelegramBlockStatus(out.TelegramBlockStatus) || !isValidBlockNoticeStatus(out.BlockNoticeStatus) {
		return PMPeerState{}, false, ErrPMCorruptRecord
	}
	if isExpiredPMPeer(out.Status, out.ExpiresAt, nowUnix) {
		return PMPeerState{}, false, nil
	}
	return out, true, nil
}

// pruneExpiredPMPeersTx deletes up to pmPruneBatchSize (64) expired pending or
// approved rows for ownerUserID using explicit key selection rather than DELETE LIMIT.
func pruneExpiredPMPeersTx(ctx context.Context, tx *sql.Tx, ownerUserID, nowUnix int64) (int, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT peer_id FROM pmpermit_peers
		 WHERE owner_user_id = ? AND status IN ('pending', 'approved') AND expires_at > 0 AND expires_at <= ?
		 ORDER BY expires_at ASC
		 LIMIT ?`,
		ownerUserID, nowUnix, pmPruneBatchSize,
	)
	if err != nil {
		return 0, fmt.Errorf("appstore: select expired pmpermit peers: %w", err)
	}
	var peerIDs []int64
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("appstore: scan expired pmpermit peer: %w", err)
		}
		peerIDs = append(peerIDs, pid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("appstore: iterate expired pmpermit peers: %w", err)
	}
	_ = rows.Close()

	for _, pid := range peerIDs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id = ?`,
			ownerUserID, pid,
		); err != nil {
			return 0, fmt.Errorf("appstore: delete expired pmpermit peer: %w", err)
		}
	}
	return len(peerIDs), nil
}

// SetPMPeerStatus sets a peer's local PM Permit status (approved or blocked),
// opportunistically pruning expired rows and enforcing MaxPMPeerEntriesPerOwner.
func (s *SQLiteStore) SetPMPeerStatus(ctx context.Context, ownerUserID, peerID int64, status PMPeerStatus, nowUnix int64, ttl time.Duration) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 {
		return errors.New("appstore: ownerUserID and peerID must be > 0")
	}
	if !isValidPMStatus(status) {
		return fmt.Errorf("%w: invalid status %q", ErrPMConfigInvalid, status)
	}

	var expiresAt int64
	if status != PMStatusBlocked {
		if ttl <= 0 {
			ttl = DefaultPMPeerTTL
		}
		expiresAt = nowUnix + int64(ttl.Seconds())
		if expiresAt <= 0 {
			return fmt.Errorf("%w: invalid expiry timestamp", ErrPMConfigInvalid)
		}
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin set pmpermit peer tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := pruneExpiredPMPeersTx(ctx, tx, ownerUserID, nowUnix); err != nil {
		return err
	}

	var otherCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id != ?`,
		ownerUserID, peerID,
	).Scan(&otherCount); err != nil {
		return fmt.Errorf("appstore: count pmpermit peers: %w", err)
	}
	if otherCount+1 > MaxPMPeerEntriesPerOwner {
		return ErrPMPeerLimitExceeded
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at)
		 VALUES (?, ?, ?, 0, 0, 0, 0, ?, ?)
		 ON CONFLICT(owner_user_id, peer_id) DO UPDATE SET
			status           = excluded.status,
			warn_count       = 0,
			last_warn_at     = 0,
			last_warn_msg_id = 0,
			last_warn_sent   = 0,
			expires_at       = excluded.expires_at,
			updated_at       = excluded.updated_at`,
		ownerUserID, peerID, string(status), expiresAt, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: upsert pmpermit peer: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit set pmpermit peer tx: %w", err)
	}
	return nil
}

// DeletePMPeer removes a peer tracking entry (used for disapprove).
// DeletePMPeer removes a tracked peer state for an owner unless an active or
// unreconciled Telegram block/notice operation exists.
func (s *SQLiteStore) DeletePMPeer(ctx context.Context, ownerUserID, peerID int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 {
		return errors.New("appstore: ownerUserID and peerID must be > 0")
	}
	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin delete pmpermit peer tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var tgStatusStr, noticeErr string
	err = tx.QueryRowContext(ctx,
		`SELECT telegram_block_status, block_notice_error FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id = ?`,
		ownerUserID, peerID,
	).Scan(&tgStatusStr, &noticeErr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("appstore: query delete pmpermit peer: %w", err)
	}
	tgStatus := TelegramBlockStatus(tgStatusStr)
	if (tgStatus != "" && tgStatus != TGBlockNotRequested) || (len(noticeErr) >= 9 && noticeErr[:9] == "inflight:") {
		return ErrPMDeleteBlockedByTelegramState
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id = ?`,
		ownerUserID, peerID,
	); err != nil {
		return fmt.Errorf("appstore: delete pmpermit peer: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit delete pmpermit peer tx: %w", err)
	}
	return nil
}

// RecordPMWarning atomically checks approval/block state, prunes up to 64
// expired rows, enforces replay idempotency by msgID, increments warn_count for
// unapproved/expired-approval peers, transitions to local blocked status after
// maxWarns warnings, and enforces MaxPMPeerEntriesPerOwner.
func (s *SQLiteStore) RecordPMWarning(ctx context.Context, ownerUserID, peerID int64, msgID, maxWarns int, nowUnix int64, ttl time.Duration) (PMPeerState, bool, error) {
	if ctx == nil {
		return PMPeerState{}, false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 {
		return PMPeerState{}, false, errors.New("appstore: ownerUserID and peerID must be > 0")
	}
	if msgID < 0 {
		return PMPeerState{}, false, errors.New("appstore: msgID must be >= 0")
	}
	if maxWarns < MinPMMaxWarns || maxWarns > MaxPMMaxWarns {
		return PMPeerState{}, false, fmt.Errorf("%w: max_warns must be in [%d, %d]", ErrPMConfigInvalid, MinPMMaxWarns, MaxPMMaxWarns)
	}
	if ttl <= 0 {
		ttl = DefaultPMPeerTTL
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return PMPeerState{}, false, fmt.Errorf("appstore: begin record pm warn tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := pruneExpiredPMPeersTx(ctx, tx, ownerUserID, nowUnix); err != nil {
		return PMPeerState{}, false, err
	}

	var cur PMPeerState
	var statusStr string
	var lastWarnSentInt int
	var tgStatusStr, noticeStatusStr string
	exists := true
	err = tx.QueryRowContext(ctx,
		`SELECT owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at, telegram_block_status, telegram_block_updated_at, telegram_block_error, block_notice_status, block_notice_updated_at, block_notice_error
		 FROM pmpermit_peers
		 WHERE owner_user_id = ? AND peer_id = ?`,
		ownerUserID, peerID,
	).Scan(&cur.OwnerUserID, &cur.PeerID, &statusStr, &cur.WarnCount, &cur.LastWarnAt, &cur.LastWarnMsgID, &lastWarnSentInt, &cur.ExpiresAt, &cur.UpdatedAt, &tgStatusStr, &cur.TelegramBlockUpdatedAt, &cur.TelegramBlockError, &noticeStatusStr, &cur.BlockNoticeUpdatedAt, &cur.BlockNoticeError)
	cur.TelegramBlockStatus = TelegramBlockStatus(tgStatusStr)
	cur.BlockNoticeStatus = BlockNoticeStatus(noticeStatusStr)
	cur.LastWarnSent = lastWarnSentInt == 1
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return PMPeerState{}, false, fmt.Errorf("appstore: select pmpermit peer: %w", err)
	}

	if exists {
		cur.Status = PMPeerStatus(statusStr)
		if !isValidPMRecord(cur.Status, cur.WarnCount, cur.ExpiresAt) {
			return PMPeerState{}, false, ErrPMCorruptRecord
		}
		if cur.Status == PMStatusApproved && !isExpiredPMPeer(cur.Status, cur.ExpiresAt, nowUnix) {
			return cur, false, nil
		}
		if cur.Status == PMStatusBlocked {
			return cur, msgID > 0 && cur.LastWarnMsgID == msgID, nil
		}
		if isExpiredPMPeer(cur.Status, cur.ExpiresAt, nowUnix) {
			cur.WarnCount = 0
			cur.LastWarnMsgID = 0
		} else if msgID > 0 && cur.LastWarnMsgID == msgID {
			// Replayed update for the same incoming message: never increment warn_count again.
			return cur, true, nil
		}
	} else {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pmpermit_peers WHERE owner_user_id = ?`,
			ownerUserID,
		).Scan(&count); err != nil {
			return PMPeerState{}, false, fmt.Errorf("appstore: count pmpermit peers: %w", err)
		}
		if count+1 > MaxPMPeerEntriesPerOwner {
			return PMPeerState{}, false, ErrPMPeerLimitExceeded
		}
	}

	nextWarns := cur.WarnCount + 1
	nextStatus := PMStatusPending
	nextExpires := nowUnix + int64(ttl.Seconds())
	if nextWarns > maxWarns {
		nextWarns = maxWarns
		nextStatus = PMStatusBlocked
		nextExpires = 0
	} else if nextExpires <= 0 {
		return PMPeerState{}, false, fmt.Errorf("%w: invalid expiry timestamp", ErrPMConfigInvalid)
	}

	tgStatus := TGBlockNotRequested
	tgUpdatedAt := int64(0)
	noticeStatus := BlockNoticeNotRequired
	noticeUpdatedAt := int64(0)
	if nextStatus == PMStatusBlocked {
		tgStatus = TGBlockPending
		tgUpdatedAt = nowUnix
		noticeStatus = BlockNoticePending
		noticeUpdatedAt = nowUnix
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at, telegram_block_status, telegram_block_updated_at, telegram_block_error, block_notice_status, block_notice_updated_at, block_notice_error)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, '', ?, ?, '')
		 ON CONFLICT(owner_user_id, peer_id) DO UPDATE SET
			status                    = excluded.status,
			warn_count                = excluded.warn_count,
			last_warn_at              = excluded.last_warn_at,
			last_warn_msg_id          = excluded.last_warn_msg_id,
			last_warn_sent            = 0,
			expires_at                = excluded.expires_at,
			updated_at                = excluded.updated_at,
			telegram_block_status     = excluded.telegram_block_status,
			telegram_block_updated_at = excluded.telegram_block_updated_at,
			telegram_block_error      = '',
			block_notice_status       = excluded.block_notice_status,
			block_notice_updated_at   = excluded.block_notice_updated_at,
			block_notice_error        = ''`,
		ownerUserID, peerID, string(nextStatus), nextWarns, nowUnix, msgID, nextExpires, nowUnix, string(tgStatus), tgUpdatedAt, string(noticeStatus), noticeUpdatedAt,
	); err != nil {
		return PMPeerState{}, false, fmt.Errorf("appstore: upsert pmpermit warn: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return PMPeerState{}, false, fmt.Errorf("appstore: commit record pm warn tx: %w", err)
	}
	return PMPeerState{
		OwnerUserID:            ownerUserID,
		PeerID:                 peerID,
		Status:                 nextStatus,
		WarnCount:              nextWarns,
		LastWarnAt:             nowUnix,
		LastWarnMsgID:          msgID,
		LastWarnSent:           false,
		ExpiresAt:              nextExpires,
		UpdatedAt:              nowUnix,
		TelegramBlockStatus:    tgStatus,
		TelegramBlockUpdatedAt: tgUpdatedAt,
		BlockNoticeStatus:      noticeStatus,
		BlockNoticeUpdatedAt:   noticeUpdatedAt,
	}, false, nil
}

// MarkPMWarningSent records that the warning reply for msgID was successfully
// delivered to Telegram, preventing duplicate warning RPCs on update replay.
func (s *SQLiteStore) MarkPMWarningSent(ctx context.Context, ownerUserID, peerID int64, msgID int, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 || msgID <= 0 {
		return nil
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET last_warn_sent = 1, updated_at = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND last_warn_msg_id = ?`,
		nowUnix, ownerUserID, peerID, msgID,
	); err != nil {
		return fmt.Errorf("appstore: mark pmpermit warning sent: %w", err)
	}
	return nil
}

// ResetPMPeer resets an existing active PM Permit peer deterministically back
// to pending with zeroed warning counters and refreshed TTL. Unknown or
// already-expired peers are a harmless no-op returning found=false.
func (s *SQLiteStore) ResetPMPeer(ctx context.Context, ownerUserID, peerID, nowUnix int64, ttl time.Duration) (bool, error) {
	if ctx == nil {
		return false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 || peerID <= 0 {
		return false, errors.New("appstore: ownerUserID and peerID must be > 0")
	}
	if ttl <= 0 {
		ttl = DefaultPMPeerTTL
	}
	expiresAt := nowUnix + int64(ttl.Seconds())
	if expiresAt <= 0 {
		return false, fmt.Errorf("%w: invalid expiry timestamp", ErrPMConfigInvalid)
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("appstore: begin reset pmpermit peer tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var statusStr, tgStatusStr, tgErr, noticeStatusStr, noticeErr string
	var warnCount int
	var curExpires, tgUpdatedAt, noticeUpdatedAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT status, warn_count, expires_at, telegram_block_status, telegram_block_updated_at, telegram_block_error, block_notice_status, block_notice_updated_at, block_notice_error FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id = ?`,
		ownerUserID, peerID,
	).Scan(&statusStr, &warnCount, &curExpires, &tgStatusStr, &tgUpdatedAt, &tgErr, &noticeStatusStr, &noticeUpdatedAt, &noticeErr)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: query reset pmpermit peer: %w", err)
	}
	st := PMPeerStatus(statusStr)
	if !isValidPMRecord(st, warnCount, curExpires) {
		return false, ErrPMCorruptRecord
	}
	const claimStaleSeconds = 30
	staleCutoff := nowUnix - claimStaleSeconds
	tgStatus := TelegramBlockStatus(tgStatusStr)
	noticeStatus := BlockNoticeStatus(noticeStatusStr)
	activeNotice := noticeStatus == BlockNoticePending && len(noticeErr) >= 9 && noticeErr[:9] == "inflight:" && noticeUpdatedAt > staleCutoff
	activeTG := (tgStatus == TGBlockPending || tgStatus == TGUnblockPending) && len(tgErr) >= 9 && tgErr[:9] == "inflight:" && tgUpdatedAt > staleCutoff
	if activeNotice || activeTG {
		return false, ErrPMOperationInFlight
	}
	if isExpiredPMPeer(st, curExpires, nowUnix) {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id = ?`,
			ownerUserID, peerID,
		); err != nil {
			return false, fmt.Errorf("appstore: delete expired pmpermit peer on reset: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("appstore: commit reset expired pmpermit peer: %w", err)
		}
		return false, nil
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET status = ?, warn_count = 0, last_warn_at = 0, last_warn_msg_id = 0, last_warn_sent = 0, expires_at = ?, updated_at = ?,
		     block_notice_status = ?, block_notice_updated_at = 0, block_notice_error = ''
		 WHERE owner_user_id = ? AND peer_id = ?`,
		string(PMStatusPending), expiresAt, nowUnix, string(BlockNoticeNotRequired), ownerUserID, peerID,
	); err != nil {
		return false, fmt.Errorf("appstore: update reset pmpermit peer: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("appstore: commit reset pmpermit peer tx: %w", err)
	}
	return true, nil
}

// ListPMPeers returns up to limit (clamped to MaxPMPeerListLimit = 50) active
// PMPermit peer records for ownerUserID starting at offset, ordered
// deterministically, along with hasMore=true when additional rows exist.
func (s *SQLiteStore) ListPMPeers(ctx context.Context, ownerUserID, nowUnix int64, limit, offset int) ([]PMPeerState, bool, error) {
	if ctx == nil {
		return nil, false, errors.New("appstore: ctx must not be nil")
	}
	if ownerUserID <= 0 {
		return nil, false, errors.New("appstore: ownerUserID must be > 0")
	}
	if limit <= 0 || limit > MaxPMPeerListLimit {
		limit = MaxPMPeerListLimit
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at, telegram_block_status, telegram_block_updated_at, telegram_block_error, block_notice_status, block_notice_updated_at, block_notice_error
		 FROM pmpermit_peers
		 WHERE owner_user_id = ? AND (status = ? OR (expires_at > 0 AND expires_at > ?))
		 ORDER BY updated_at DESC, peer_id ASC
		 LIMIT ? OFFSET ?`,
		ownerUserID, string(PMStatusBlocked), nowUnix, limit+1, offset,
	)
	if err != nil {
		return nil, false, fmt.Errorf("appstore: list pmpermit peers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PMPeerState
	for rows.Next() {
		var item PMPeerState
		var statusStr, tgStatusStr, noticeStatusStr string
		var lastWarnSentInt int
		if err := rows.Scan(
			&item.OwnerUserID, &item.PeerID, &statusStr, &item.WarnCount,
			&item.LastWarnAt, &item.LastWarnMsgID, &lastWarnSentInt, &item.ExpiresAt, &item.UpdatedAt,
			&tgStatusStr, &item.TelegramBlockUpdatedAt, &item.TelegramBlockError,
			&noticeStatusStr, &item.BlockNoticeUpdatedAt, &item.BlockNoticeError,
		); err != nil {
			return nil, false, fmt.Errorf("appstore: scan pmpermit peer: %w", err)
		}
		item.Status = PMPeerStatus(statusStr)
		item.TelegramBlockStatus = TelegramBlockStatus(tgStatusStr)
		item.BlockNoticeStatus = BlockNoticeStatus(noticeStatusStr)
		item.LastWarnSent = lastWarnSentInt == 1
		if !isValidPMRecord(item.Status, item.WarnCount, item.ExpiresAt) || !isValidTelegramBlockStatus(item.TelegramBlockStatus) || !isValidBlockNoticeStatus(item.BlockNoticeStatus) {
			return nil, false, ErrPMCorruptRecord
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("appstore: iterate pmpermit peers: %w", err)
	}
	hasMore := false
	if len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	return out, hasMore, nil
}

// SetPMTelegramBlockStatus updates the Telegram-side block status for a peer
// without altering the local PMPeerStatus (local suppression remains active).
func (s *SQLiteStore) SetPMTelegramBlockStatus(ctx context.Context, ownerUserID, peerID int64, status TelegramBlockStatus, updatedAt int64, safeErr string) error {
	if ownerUserID <= 0 || peerID == 0 {
		return fmt.Errorf("%w: invalid owner or peer id", ErrPMConfigInvalid)
	}
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND status = ?`,
		string(status), updatedAt, safeErr, ownerUserID, peerID, string(PMStatusBlocked),
	)
	if err != nil {
		return fmt.Errorf("appstore: set pmpermit telegram block status: %w", err)
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ApprovePMPeerIfNotBlocked atomically approves a peer only if its current status
// is not blocked, returning approved=false when the peer is locally blocked.
func (s *SQLiteStore) ApprovePMPeerIfNotBlocked(ctx context.Context, ownerUserID, peerID, nowUnix int64, ttl time.Duration) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 {
		return false, fmt.Errorf("%w: invalid owner or peer id", ErrPMConfigInvalid)
	}
	if ttl <= 0 {
		ttl = DefaultPMPeerTTL
	}
	nextExpires := nowUnix + int64(ttl.Seconds())

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("appstore: begin approve pmpeer tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pmpermit_peers WHERE owner_user_id = ? AND peer_id != ?`,
		ownerUserID, peerID,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("appstore: count pmpermit peers: %w", err)
	}
	if count >= MaxPMPeerEntriesPerOwner {
		return false, ErrPMPeerLimitExceeded
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO pmpermit_peers (owner_user_id, peer_id, status, warn_count, last_warn_at, last_warn_msg_id, last_warn_sent, expires_at, updated_at)
		 VALUES (?, ?, ?, 0, 0, 0, 0, ?, ?)
		 ON CONFLICT(owner_user_id, peer_id) DO UPDATE SET
			status           = excluded.status,
			warn_count       = 0,
			last_warn_at     = 0,
			last_warn_msg_id = 0,
			last_warn_sent   = 0,
			expires_at       = excluded.expires_at,
			updated_at       = excluded.updated_at
		 WHERE pmpermit_peers.status != ?
		   AND pmpermit_peers.telegram_block_status = ?
		   AND NOT (pmpermit_peers.block_notice_status = ? AND pmpermit_peers.block_notice_error LIKE 'inflight:%')`,
		ownerUserID, peerID, string(PMStatusApproved), nextExpires, nowUnix,
		string(PMStatusBlocked), string(TGBlockNotRequested), string(BlockNoticePending),
	)
	if err != nil {
		return false, fmt.Errorf("appstore: approve pmpeer if not blocked: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: approve pmpeer rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("appstore: commit approve pmpeer tx: %w", err)
	}
	return n > 0, nil
}

// BeginPMUnblock atomically transitions a locally blocked peer's Telegram status
// to unblock_pending while keeping local status = blocked and binding ownership
// to claimToken. It rejects concurrent invocations unless the prior
// unblock_pending state failed persistence or is stale.
// BeginPMUnblock atomically claims the Telegram unblock operation. An active
// block_pending claim cannot be superseded because contacts.block could complete
// after contacts.unblock. A stale claim may be compensated by an explicit
// unblock, but lease expiry does not prove Telegram discarded the old request;
// the unblock is reconciliation of an uncertain remote side effect.
func (s *SQLiteStore) BeginPMUnblock(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (PMPeerState, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return PMPeerState{}, fmt.Errorf("%w: invalid unblock claim parameters", ErrPMConfigInvalid)
	}
	const unblockStaleSeconds = 30
	staleCutoff := nowUnix - unblockStaleSeconds
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = ?
		 WHERE owner_user_id = ? AND peer_id = ?
		   AND (status = ? OR telegram_block_status IN (?, ?, ?, ?, ?))
		   AND (telegram_block_status != ? OR telegram_block_error = 'complete_persist_failed' OR telegram_block_updated_at <= ?)
		   AND (telegram_block_status != ? OR telegram_block_error NOT LIKE 'inflight:%' OR telegram_block_updated_at <= ?)`,
		string(TGUnblockPending), nowUnix, inflightMarker,
		ownerUserID, peerID,
		string(PMStatusBlocked), string(TGBlockBlocked), string(TGBlockPending), string(TGBlockFailed), string(TGUnblockFailed), string(TGUnblockPending),
		string(TGUnblockPending), staleCutoff,
		string(TGBlockPending), staleCutoff,
	)
	if err != nil {
		return PMPeerState{}, fmt.Errorf("appstore: begin pmpermit unblock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return PMPeerState{}, fmt.Errorf("appstore: begin pmpermit unblock rows affected: %w", err)
	}
	if n == 0 {
		return PMPeerState{}, sql.ErrNoRows
	}
	return PMPeerState{
		OwnerUserID:            ownerUserID,
		PeerID:                 peerID,
		Status:                 PMStatusBlocked,
		TelegramBlockStatus:    TGUnblockPending,
		TelegramBlockUpdatedAt: nowUnix,
		TelegramBlockError:     inflightMarker,
	}, nil
}

// FailPMUnblock conditionally records TGUnblockFailed only if claimToken still
// owns the unblock_pending operation.
func (s *SQLiteStore) FailPMUnblock(ctx context.Context, ownerUserID, peerID int64, claimToken string, updatedAt int64, safeErr string) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid unblock fail parameters", ErrPMConfigInvalid)
	}
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND telegram_block_status = ? AND telegram_block_error = ?`,
		string(TGUnblockFailed), updatedAt, safeErr,
		ownerUserID, peerID, string(TGUnblockPending), inflightMarker,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: fail pmpermit unblock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: fail pmpermit unblock rows: %w", err)
	}
	return n > 0, nil
}

// MarkPMUnblockPersistFailed marks an unblock_pending peer owned by claimToken
// so explicit recovery can immediately re-run .pmpermit unblock when CompletePMUnblock
// failed after RPC success.
func (s *SQLiteStore) MarkPMUnblockPersistFailed(ctx context.Context, ownerUserID, peerID int64, claimToken string, nowUnix int64) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid unblock persist-failed parameters", ErrPMConfigInvalid)
	}
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_updated_at = ?, telegram_block_error = 'complete_persist_failed'
		 WHERE owner_user_id = ? AND peer_id = ? AND telegram_block_status = ? AND telegram_block_error = ?`,
		nowUnix, ownerUserID, peerID, string(TGUnblockPending), inflightMarker,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: mark pmpermit unblock persist failed: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: mark pmpermit unblock persist failed rows: %w", err)
	}
	return n > 0, nil
}

// CompletePMUnblock atomically resets a peer from blocked/unblock_pending to pending
// with zeroed warning/replay markers and telegram_block_status = not_requested,
// only if claimToken still owns the unblock_pending operation.
func (s *SQLiteStore) CompletePMUnblock(ctx context.Context, ownerUserID, peerID int64, claimToken string, nowUnix int64) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid unblock complete parameters", ErrPMConfigInvalid)
	}
	nextExpires := nowUnix + int64(DefaultPMPeerTTL.Seconds())
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET status = ?, warn_count = 0, last_warn_at = 0, last_warn_msg_id = 0, last_warn_sent = 0,
		     expires_at = ?, updated_at = ?,
		     telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = '',
		     block_notice_status = ?, block_notice_updated_at = ?, block_notice_error = ''
		 WHERE owner_user_id = ? AND peer_id = ? AND telegram_block_status = ? AND telegram_block_error = ?`,
		string(PMStatusPending), nextExpires, nowUnix,
		string(TGBlockNotRequested), nowUnix,
		string(BlockNoticeNotRequired), nowUnix,
		ownerUserID, peerID, string(TGUnblockPending), inflightMarker,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: complete pmpermit unblock: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: complete pmpermit unblock rows: %w", err)
	}
	return n > 0, nil
}

// ClaimPMTelegramBlock atomically claims the right to execute Telegram contacts.block
// for a locally blocked peer. Only one caller wins the claim token at a time.
func (s *SQLiteStore) ClaimPMTelegramBlock(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid claim parameters", ErrPMConfigInvalid)
	}
	const blockStaleSeconds = 30
	staleCutoff := nowUnix - blockStaleSeconds
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND status = ?
		   AND (
			telegram_block_status = ?
			OR (telegram_block_status = ? AND (telegram_block_error = '' OR telegram_block_error NOT LIKE 'inflight:%' OR telegram_block_updated_at <= ?))
		   )`,
		string(TGBlockPending), nowUnix, inflightMarker,
		ownerUserID, peerID, string(PMStatusBlocked),
		string(TGBlockFailed),
		string(TGBlockPending), staleCutoff,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: claim pmpermit telegram block: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: claim pmpermit telegram block rows: %w", err)
	}
	return n > 0, nil
}

// FinishPMTelegramBlock conditionally updates the Telegram block status only if
// the caller's inflight claim token still owns the pending block operation.
func (s *SQLiteStore) FinishPMTelegramBlock(ctx context.Context, ownerUserID, peerID int64, claimToken string, nextStatus TelegramBlockStatus, updatedAt int64, safeErr string) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid finish claim parameters", ErrPMConfigInvalid)
	}
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET telegram_block_status = ?, telegram_block_updated_at = ?, telegram_block_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND status = ? AND telegram_block_status = ? AND telegram_block_error = ?`,
		string(nextStatus), updatedAt, safeErr,
		ownerUserID, peerID, string(PMStatusBlocked), string(TGBlockPending), inflightMarker,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: finish pmpermit telegram block: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: finish pmpermit telegram block rows: %w", err)
	}
	return n > 0, nil
}

// ClaimPMBlockNotice atomically claims the right to send the final block notice
// for a locally blocked peer. Only one caller wins the claim token at a time.
func (s *SQLiteStore) ClaimPMBlockNotice(ctx context.Context, ownerUserID, peerID, nowUnix int64, claimToken string) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid notice claim parameters", ErrPMConfigInvalid)
	}
	const noticeStaleSeconds = 30
	staleCutoff := nowUnix - noticeStaleSeconds
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET block_notice_status = ?, block_notice_updated_at = ?, block_notice_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND status = ?
		   AND (
			block_notice_status = ?
			OR (block_notice_status = ? AND (block_notice_error = '' OR block_notice_error NOT LIKE 'inflight:%' OR block_notice_updated_at <= ?))
		   )`,
		string(BlockNoticePending), nowUnix, inflightMarker,
		ownerUserID, peerID, string(PMStatusBlocked),
		string(BlockNoticeFailed),
		string(BlockNoticePending), staleCutoff,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: claim pmpermit block notice: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: claim pmpermit block notice rows: %w", err)
	}
	return n > 0, nil
}

// FinishPMBlockNotice conditionally updates block_notice_status only if the
// caller's inflight claim token still owns the pending notice operation.
func (s *SQLiteStore) FinishPMBlockNotice(ctx context.Context, ownerUserID, peerID int64, claimToken string, nextStatus BlockNoticeStatus, updatedAt int64, safeErr string) (bool, error) {
	if ownerUserID <= 0 || peerID == 0 || claimToken == "" {
		return false, fmt.Errorf("%w: invalid finish notice parameters", ErrPMConfigInvalid)
	}
	inflightMarker := "inflight:" + claimToken
	res, err := s.pools.Writer.ExecContext(ctx,
		`UPDATE pmpermit_peers
		 SET block_notice_status = ?, block_notice_updated_at = ?, block_notice_error = ?
		 WHERE owner_user_id = ? AND peer_id = ? AND status = ? AND block_notice_status = ? AND block_notice_error = ?`,
		string(nextStatus), updatedAt, safeErr,
		ownerUserID, peerID, string(PMStatusBlocked), string(BlockNoticePending), inflightMarker,
	)
	if err != nil {
		return false, fmt.Errorf("appstore: finish pmpermit block notice: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("appstore: finish pmpermit block notice rows: %w", err)
	}
	return n > 0, nil
}
