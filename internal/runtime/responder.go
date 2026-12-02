package runtime

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const defaultResponderRPCTimeout = 10 * time.Second

// ErrAutoDeleteUnavailable is returned in P2-D before TaskTracker is wired in P2-E.
var ErrAutoDeleteUnavailable = errors.New("runtime: AutoDelete requires TaskTracker (wired in P2-E)")

// ReplyOptions configures Reply, Edit, and EditOrReply calls.
type ReplyOptions struct {
	ReplyToMsgID int
	NoWebpage    bool
	Entities     []tg.MessageEntityClass
}

// ReplyOption mutates ReplyOptions.
type ReplyOption func(*ReplyOptions)

// WithNoWebpage disables link previews on outgoing replies/edits.
func WithNoWebpage() ReplyOption {
	return func(o *ReplyOptions) { o.NoWebpage = true }
}

// WithReplyTo overrides the target message ID for Reply.
func WithReplyTo(msgID int) ReplyOption {
	return func(o *ReplyOptions) { o.ReplyToMsgID = msgID }
}

// Responder decouples command/plugin handlers from raw Telegram RPC construction.
type Responder interface {
	Reply(ctx context.Context, text string, opts ...ReplyOption) (int, error)
	Edit(ctx context.Context, msgID int, text string, opts ...ReplyOption) (int, error)
	EditOrReply(ctx context.Context, text string, opts ...ReplyOption) (int, error)
	AutoDelete(ctx context.Context, msgID int, delay time.Duration) error
	React(ctx context.Context, msgID int, emoji string) error
}

// TGResponderAPI is the narrow Telegram RPC subset required by TGResponder.
type TGResponderAPI interface {
	MessagesSendMessage(ctx context.Context, request *tg.MessagesSendMessageRequest) (tg.UpdatesClass, error)
	MessagesEditMessage(ctx context.Context, request *tg.MessagesEditMessageRequest) (tg.UpdatesClass, error)
	MessagesSendReaction(ctx context.Context, request *tg.MessagesSendReactionRequest) (tg.UpdatesClass, error)
	MessagesDeleteMessages(ctx context.Context, request *tg.MessagesDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error)
	ChannelsDeleteMessages(ctx context.Context, request *tg.ChannelsDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error)
}

// TGResponderConfig configures a TGResponder for a single message context.
type TGResponderConfig struct {
	API          TGResponderAPI
	InputPeer    tg.InputPeerClass
	Peer         PeerKey
	TriggerMsgID int
	IsOutgoing   bool
	RPCTimeout   time.Duration
	TaskTracker  *TaskTracker
	// OnSent is invoked synchronously after Reply succeeds with a positive
	// Telegram message ID so callers can track ORVEX-originated outgoing messages.
	OnSent func(peer PeerKey, msgID int)
}

// TGResponder implements Responder over TGResponderAPI.
type TGResponder struct {
	cfg TGResponderConfig
}

// NewTGResponder validates cfg and constructs a TGResponder.
func NewTGResponder(cfg TGResponderConfig) (*TGResponder, error) {
	if cfg.API == nil {
		return nil, errors.New("runtime: Responder API must not be nil")
	}
	if cfg.InputPeer == nil {
		return nil, errors.New("runtime: Responder InputPeer must not be nil")
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultResponderRPCTimeout
	}
	return &TGResponder{cfg: cfg}, nil
}

func (r *TGResponder) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.cfg.RPCTimeout)
}

// InputPeer returns the resolved Telegram InputPeerClass for this responder.
func (r *TGResponder) InputPeer() tg.InputPeerClass {
	if r == nil {
		return nil
	}
	return r.cfg.InputPeer
}

func (r *TGResponder) Reply(ctx context.Context, text string, opts ...ReplyOption) (int, error) {
	o := ReplyOptions{ReplyToMsgID: r.cfg.TriggerMsgID}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	req := &tg.MessagesSendMessageRequest{
		Peer:      r.cfg.InputPeer,
		Message:   text,
		RandomID:  rand.Int64(),
		NoWebpage: o.NoWebpage,
		Entities:  o.Entities,
	}
	if o.ReplyToMsgID > 0 {
		req.ReplyTo = &tg.InputReplyToMessage{ReplyToMsgID: o.ReplyToMsgID}
	}

	rpcCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	upd, err := r.cfg.API.MessagesSendMessage(rpcCtx, req)
	if err != nil {
		return 0, fmt.Errorf("runtime: responder reply: %w", err)
	}
	msgID := extractSentMessageID(upd)
	if msgID > 0 && r.cfg.OnSent != nil {
		r.cfg.OnSent(r.cfg.Peer, msgID)
	}
	return msgID, nil
}

func (r *TGResponder) Edit(ctx context.Context, msgID int, text string, opts ...ReplyOption) (int, error) {
	if msgID <= 0 {
		return 0, errors.New("runtime: responder edit requires msgID > 0")
	}
	var o ReplyOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	req := &tg.MessagesEditMessageRequest{
		Peer:      r.cfg.InputPeer,
		ID:        msgID,
		Message:   text,
		NoWebpage: o.NoWebpage,
		Entities:  o.Entities,
	}

	rpcCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	if _, err := r.cfg.API.MessagesEditMessage(rpcCtx, req); err != nil {
		if tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
			return msgID, nil
		}
		return 0, fmt.Errorf("runtime: responder edit: %w", err)
	}
	return msgID, nil
}

func (r *TGResponder) EditOrReply(ctx context.Context, text string, opts ...ReplyOption) (int, error) {
	if r.cfg.IsOutgoing && r.cfg.TriggerMsgID > 0 {
		id, err := r.Edit(ctx, r.cfg.TriggerMsgID, text, opts...)
		if err == nil {
			return id, nil
		}
		if !isEditFallbackError(err) {
			return 0, err
		}
	}
	return r.Reply(ctx, text, opts...)
}

func (r *TGResponder) AutoDelete(ctx context.Context, msgID int, delay time.Duration) error {
	if msgID <= 0 {
		return errors.New("runtime: responder autodelete requires msgID > 0")
	}
	if delay < 0 {
		return errors.New("runtime: responder autodelete requires delay >= 0")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r.cfg.TaskTracker == nil {
		return ErrAutoDeleteUnavailable
	}

	_, err := r.cfg.TaskTracker.Go("autodelete", r.cfg.Peer, func(taskCtx context.Context) error {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-taskCtx.Done():
				timer.Stop()
				return taskCtx.Err()
			case <-timer.C:
			}
		} else if err := taskCtx.Err(); err != nil {
			return err
		}

		rpcCtx, cancel := r.withTimeout(taskCtx)
		defer cancel()

		if ch, ok := r.cfg.InputPeer.(*tg.InputPeerChannel); ok {
			_, err := r.cfg.API.ChannelsDeleteMessages(rpcCtx, &tg.ChannelsDeleteMessagesRequest{
				Channel: &tg.InputChannel{
					ChannelID:  ch.ChannelID,
					AccessHash: ch.AccessHash,
				},
				ID: []int{msgID},
			})
			return err
		}
		_, err := r.cfg.API.MessagesDeleteMessages(rpcCtx, &tg.MessagesDeleteMessagesRequest{
			Revoke: true,
			ID:     []int{msgID},
		})
		return err
	})
	return err
}

func (r *TGResponder) React(ctx context.Context, msgID int, emoji string) error {
	if msgID <= 0 {
		return errors.New("runtime: responder react requires msgID > 0")
	}
	if emoji == "" {
		return errors.New("runtime: responder react requires non-empty emoji")
	}

	rpcCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	_, err := r.cfg.API.MessagesSendReaction(rpcCtx, &tg.MessagesSendReactionRequest{
		Peer:  r.cfg.InputPeer,
		MsgID: msgID,
		Reaction: []tg.ReactionClass{
			&tg.ReactionEmoji{Emoticon: emoji},
		},
	})
	if err != nil {
		return fmt.Errorf("runtime: responder react: %w", err)
	}
	return nil
}

func isEditFallbackError(err error) bool {
	return tgerr.Is(err,
		"MESSAGE_ID_INVALID",
		"MESSAGE_AUTHOR_REQUIRED",
		"MESSAGE_EDIT_TIME_EXPIRED",
		"CHAT_ADMIN_REQUIRED",
	)
}

func extractSentMessageID(u tg.UpdatesClass) int {
	switch v := u.(type) {
	case *tg.UpdateShortSentMessage:
		return v.ID
	case *tg.Updates:
		return extractMessageIDFromUpdates(v.Updates)
	case *tg.UpdatesCombined:
		return extractMessageIDFromUpdates(v.Updates)
	}
	return 0
}

func extractMessageIDFromUpdates(updates []tg.UpdateClass) int {
	for _, upd := range updates {
		if nm, ok := upd.(*tg.UpdateNewMessage); ok {
			if msg, ok := nm.Message.(*tg.Message); ok {
				return msg.ID
			}
		}
		if nm, ok := upd.(*tg.UpdateNewChannelMessage); ok {
			if msg, ok := nm.Message.(*tg.Message); ok {
				return msg.ID
			}
		}
		if mid, ok := upd.(*tg.UpdateMessageID); ok {
			return mid.ID
		}
	}
	return 0
}
