package runtime

import "github.com/gotd/td/tg"

// UpdateClass classifies an unpacked Telegram update for Dispatcher admission.
type UpdateClass uint8

const (
	// ClassUnknown indicates an unrecognized/unsupported inner tg.UpdateClass
	// that must not be routed to ClassAHandler or ClassB shard queues.
	ClassUnknown UpdateClass = iota
	// ClassA is high-value interactive/command traffic with bounded synchronous ack.
	ClassA
	// ClassB is ephemeral/telemetry traffic that is shed-only and local-only.
	ClassB
)

// EntityContext preserves the outer tg.UpdatesClass entity slices and metadata
// across envelope unpacking so downstream handlers do not lose sender/chat context.
type EntityContext struct {
	Users    []tg.UserClass
	Chats    []tg.ChatClass
	Date     int
	Seq      int
	SeqStart int
}

// WorkItem represents a single unpacked update ready for shard routing.
type WorkItem struct {
	Class    UpdateClass
	Peer     PeerKey
	Update   tg.UpdateClass
	Entities EntityContext
}

// UnpackEnvelope unpacks a tg.UpdatesClass envelope into classified WorkItems
// while preserving outer EntityContext. If u is *tg.UpdatesTooLong, isTooLong is
// true. If u is an unknown/unsupported tg.UpdatesClass, unknown is true so
// Dispatcher can fail closed.
func UnpackEnvelope(u tg.UpdatesClass) (isTooLong bool, unknown bool, items []WorkItem) {
	if u == nil {
		return false, false, nil
	}

	switch env := u.(type) {
	case *tg.UpdatesTooLong:
		return true, false, nil

	case *tg.Updates:
		entities := EntityContext{
			Users: env.Users,
			Chats: env.Chats,
			Date:  env.Date,
			Seq:   env.Seq,
		}
		items = make([]WorkItem, 0, len(env.Updates))
		for _, inner := range env.Updates {
			if inner == nil {
				continue
			}
			items = append(items, WorkItem{
				Class:    classifyUpdate(inner),
				Peer:     extractUpdatePeer(inner),
				Update:   inner,
				Entities: entities,
			})
		}
		return false, false, items

	case *tg.UpdatesCombined:
		entities := EntityContext{
			Users:    env.Users,
			Chats:    env.Chats,
			Date:     env.Date,
			Seq:      env.Seq,
			SeqStart: env.SeqStart,
		}
		items = make([]WorkItem, 0, len(env.Updates))
		for _, inner := range env.Updates {
			if inner == nil {
				continue
			}
			items = append(items, WorkItem{
				Class:    classifyUpdate(inner),
				Peer:     extractUpdatePeer(inner),
				Update:   inner,
				Entities: entities,
			})
		}
		return false, false, items

	case *tg.UpdateShort:
		if env.Update == nil {
			return false, false, nil
		}
		return false, false, []WorkItem{{
			Class:    classifyUpdate(env.Update),
			Peer:     extractUpdatePeer(env.Update),
			Update:   env.Update,
			Entities: EntityContext{Date: env.Date},
		}}

	case *tg.UpdateShortMessage:
		msg := &tg.Message{
			Out:     env.Out,
			ID:      env.ID,
			PeerID:  &tg.PeerUser{UserID: env.UserID},
			FromID:  &tg.PeerUser{UserID: env.UserID},
			Message: env.Message,
			Date:    env.Date,
		}
		upd := &tg.UpdateNewMessage{
			Message:  msg,
			Pts:      env.Pts,
			PtsCount: env.PtsCount,
		}
		peer := PeerKey{Kind: PeerUser, ID: env.UserID}
		if env.UserID == 0 {
			peer = PeerKey{Kind: PeerGlobal, ID: 0}
		}
		return false, false, []WorkItem{{
			Class:    ClassA,
			Peer:     peer,
			Update:   upd,
			Entities: EntityContext{Date: env.Date},
		}}

	case *tg.UpdateShortChatMessage:
		msg := &tg.Message{
			Out:     env.Out,
			ID:      env.ID,
			PeerID:  &tg.PeerChat{ChatID: env.ChatID},
			FromID:  &tg.PeerUser{UserID: env.FromID},
			Message: env.Message,
			Date:    env.Date,
		}
		upd := &tg.UpdateNewMessage{
			Message:  msg,
			Pts:      env.Pts,
			PtsCount: env.PtsCount,
		}
		peer := PeerKey{Kind: PeerChat, ID: env.ChatID}
		if env.ChatID == 0 {
			peer = PeerKey{Kind: PeerGlobal, ID: 0}
		}
		return false, false, []WorkItem{{
			Class:    ClassA,
			Peer:     peer,
			Update:   upd,
			Entities: EntityContext{Date: env.Date},
		}}

	case *tg.UpdateShortSentMessage:
		msg := &tg.Message{
			Out:  env.Out,
			ID:   env.ID,
			Date: env.Date,
		}
		upd := &tg.UpdateNewMessage{
			Message:  msg,
			Pts:      env.Pts,
			PtsCount: env.PtsCount,
		}
		return false, false, []WorkItem{{
			Class:    ClassA,
			Peer:     PeerKey{Kind: PeerGlobal, ID: 0},
			Update:   upd,
			Entities: EntityContext{Date: env.Date},
		}}

	default:
		return false, true, nil
	}
}

func classifyUpdate(u tg.UpdateClass) UpdateClass {
	switch u.(type) {
	case *tg.UpdateNewMessage,
		*tg.UpdateEditMessage,
		*tg.UpdateNewChannelMessage,
		*tg.UpdateEditChannelMessage,
		*tg.UpdateBotCallbackQuery:
		return ClassA
	case *tg.UpdateUserTyping,
		*tg.UpdateChatUserTyping,
		*tg.UpdateChannelUserTyping,
		*tg.UpdateReadHistoryInbox,
		*tg.UpdateReadHistoryOutbox,
		*tg.UpdateReadChannelInbox,
		*tg.UpdateReadChannelOutbox,
		*tg.UpdateReadMessagesContents,
		*tg.UpdateUserStatus:
		return ClassB
	default:
		return ClassUnknown
	}
}

func extractUpdatePeer(u tg.UpdateClass) PeerKey {
	switch v := u.(type) {
	case *tg.UpdateNewMessage:
		return peerFromMessage(v.Message)
	case *tg.UpdateEditMessage:
		return peerFromMessage(v.Message)
	case *tg.UpdateNewChannelMessage:
		return peerFromMessage(v.Message)
	case *tg.UpdateEditChannelMessage:
		return peerFromMessage(v.Message)
	case *tg.UpdateUserTyping:
		return PeerKey{Kind: PeerUser, ID: v.UserID}
	case *tg.UpdateChatUserTyping:
		return PeerKey{Kind: PeerChat, ID: v.ChatID}
	case *tg.UpdateChannelUserTyping:
		return PeerKey{Kind: PeerChannel, ID: v.ChannelID}
	case *tg.UpdateReadHistoryInbox:
		return peerFromTGPeer(v.Peer)
	case *tg.UpdateReadHistoryOutbox:
		return peerFromTGPeer(v.Peer)
	case *tg.UpdateReadChannelInbox:
		return PeerKey{Kind: PeerChannel, ID: v.ChannelID}
	case *tg.UpdateReadChannelOutbox:
		return PeerKey{Kind: PeerChannel, ID: v.ChannelID}
	case *tg.UpdateBotCallbackQuery:
		return peerFromTGPeer(v.Peer)
	case *tg.UpdateUserStatus:
		return PeerKey{Kind: PeerUser, ID: v.UserID}
	default:
		return PeerKey{Kind: PeerGlobal, ID: 0}
	}
}

func peerFromMessage(m tg.MessageClass) PeerKey {
	if msg, ok := m.(*tg.Message); ok && msg != nil {
		return peerFromTGPeer(msg.PeerID)
	}
	if svc, ok := m.(*tg.MessageService); ok && svc != nil {
		return peerFromTGPeer(svc.PeerID)
	}
	return PeerKey{Kind: PeerGlobal, ID: 0}
}

func peerFromTGPeer(p tg.PeerClass) PeerKey {
	switch v := p.(type) {
	case *tg.PeerUser:
		return PeerKey{Kind: PeerUser, ID: v.UserID}
	case *tg.PeerChat:
		return PeerKey{Kind: PeerChat, ID: v.ChatID}
	case *tg.PeerChannel:
		return PeerKey{Kind: PeerChannel, ID: v.ChannelID}
	default:
		return PeerKey{Kind: PeerGlobal, ID: 0}
	}
}
