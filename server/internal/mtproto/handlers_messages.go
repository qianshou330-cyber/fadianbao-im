package mtproto

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type resolvedPeer struct {
	ChannelType uint8  // 1 = person, 2 = group
	TargetID    string // peer UID (for DM) or groupID (for group)
	ChannelKey  string // auditChannelKey ("p:a:b" or groupID)
	TGPeer      tg.PeerClass
}

func (g *Gateway) resolveInputPeer(ctx context.Context, me *models.User, peer tg.InputPeerClass) (*resolvedPeer, error) {
	switch p := peer.(type) {
	case *tg.InputPeerSelf:
		tgID := g.idMap.RegisterUser(me)
		return &resolvedPeer{
			ChannelType: models.ChannelTypePerson,
			TargetID:    me.UID,
			ChannelKey:  auditChannelKey(me.UID, me.UID, models.ChannelTypePerson),
			TGPeer:      &tg.PeerUser{UserID: tgID},
		}, nil
	case *tg.InputPeerUser:
		uid := g.idMap.ResolveUserUID(ctx, g.store, p.UserID)
		if uid == "" {
			return nil, tgerr.New(400, "PEER_ID_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypePerson,
			TargetID:    uid,
			ChannelKey:  auditChannelKey(me.UID, uid, models.ChannelTypePerson),
			TGPeer:      &tg.PeerUser{UserID: p.UserID},
		}, nil
	case *tg.InputPeerUserFromMessage:
		uid := g.idMap.ResolveUserUID(ctx, g.store, p.UserID)
		if uid == "" {
			return nil, tgerr.New(400, "PEER_ID_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypePerson,
			TargetID:    uid,
			ChannelKey:  auditChannelKey(me.UID, uid, models.ChannelTypePerson),
			TGPeer:      &tg.PeerUser{UserID: p.UserID},
		}, nil
	case *tg.InputPeerChannel:
		gid := g.idMap.ResolveGroupID(ctx, g.store, p.ChannelID)
		if gid == "" {
			return nil, tgerr.New(400, "CHANNEL_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypeGroup,
			TargetID:    gid,
			ChannelKey:  gid,
			TGPeer:      &tg.PeerChannel{ChannelID: p.ChannelID},
		}, nil
	case *tg.InputPeerChannelFromMessage:
		gid := g.idMap.ResolveGroupID(ctx, g.store, p.ChannelID)
		if gid == "" {
			return nil, tgerr.New(400, "CHANNEL_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypeGroup,
			TargetID:    gid,
			ChannelKey:  gid,
			TGPeer:      &tg.PeerChannel{ChannelID: p.ChannelID},
		}, nil
	case *tg.InputPeerChat:
		gid := g.idMap.ResolveGroupID(ctx, g.store, p.ChatID)
		if gid == "" {
			return nil, tgerr.New(400, "CHAT_ID_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypeGroup,
			TargetID:    gid,
			ChannelKey:  gid,
			TGPeer:      &tg.PeerChannel{ChannelID: p.ChatID},
		}, nil
	default:
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	}
}

func (g *Gateway) handleMessagesRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.MessagesGetDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetDialogsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 40
		}
		// Avoid duplicate pagination returns when offset_date/offset_id already passed
		if req.OffsetDate > 0 || req.OffsetID > 0 {
			return &tg.MessagesDialogs{
				Dialogs:  []tg.DialogClass{},
				Messages: []tg.MessageClass{},
				Chats:    []tg.ChatClass{},
				Users:    []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
			}, true, nil
		}
		return g.buildDialogsResponse(r.ctx, me, limit), true, nil

	case tg.MessagesGetPeerDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetPeerDialogsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var dialogs []tg.DialogClass
		var msgs []tg.MessageClass
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG

		for _, dp := range req.Peers {
			ipd, ok := dp.(*tg.InputDialogPeer)
			if !ok {
				continue
			}
			rp, err := g.resolveInputPeer(r.ctx, me, ipd.Peer)
			if err != nil {
				continue
			}
			topMsgID := 0
			if latest, err := g.store.GetChannelLatestMessage(r.ctx, rp.ChannelKey, rp.ChannelType); err == nil && latest != nil {
				m, us, cs := g.mapAuditMessage(r.ctx, latest, me.UID)
				topMsgID = m.ID
				msgs = append(msgs, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			if rp.ChannelType == models.ChannelTypeGroup {
				if grp, err := g.store.GetGroup(r.ctx, rp.TargetID); err == nil && grp != nil {
					ch := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[ch.ID] = ch
				}
			} else if u, err := g.store.GetUserByUID(r.ctx, rp.TargetID); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, false)
				userMap[tu.ID] = tu
			}
			dialogs = append(dialogs, &tg.Dialog{
				Peer:           rp.TGPeer,
				TopMessage:     topMsgID,
				ReadInboxMaxID: topMsgID,
				NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				Pts:            int(g.ptsCounter.Load()),
			})
		}
		return &tg.MessagesPeerDialogs{
			Dialogs:  dialogs,
			Messages: msgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
			State: tg.UpdatesState{
				Pts:  int(g.ptsCounter.Load()),
				Qts:  int(g.qtsCounter.Load()),
				Date: int(time.Now().Unix()),
				Seq:  int(g.seqCounter.Load()),
			},
		}, true, nil

	case tg.MessagesGetHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 40
		}
		rawMsgs, _ := g.store.ListChannelMessages(r.ctx, rp.ChannelKey, rp.ChannelType, 200)
		// Assign IDs in chronological order first, then return newest-first per MTProto spec!
		var mapped []*tg.Message
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG
		for i := range rawMsgs {
			m, us, cs := g.mapAuditMessage(r.ctx, &rawMsgs[i], me.UID)
			collectUsersAndChats(userMap, chatMap, us, cs)
			mapped = append(mapped, m)
		}
		// Reverse to newest-first
		var out []tg.MessageClass
		for i := len(mapped) - 1; i >= 0; i-- {
			m := mapped[i]
			if req.OffsetID > 0 && m.ID >= req.OffsetID {
				continue
			}
			if req.MinID > 0 && m.ID <= req.MinID {
				continue
			}
			if req.MaxID > 0 && m.ID >= req.MaxID {
				continue
			}
			out = append(out, m)
			if len(out) >= limit {
				break
			}
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if grp, err := g.store.GetGroup(r.ctx, rp.TargetID); err == nil && grp != nil {
				ch := g.mapChannel(r.ctx, grp, me.UID)
				chatMap[ch.ID] = ch
			}
			return &tg.MessagesChannelMessages{
				Pts:      int(g.ptsCounter.Load()),
				Count:    len(mapped),
				Messages: out,
				Chats:    mapValuesChats(chatMap),
				Users:    mapValuesUsers(userMap),
			}, true, nil
		}
		return &tg.MessagesMessages{
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.fetchMessagesByInputIDs(r.ctx, me, req.ID), true, nil

	case tg.ChannelsGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		res := g.fetchMessagesByInputIDs(r.ctx, me, req.ID)
		return &tg.MessagesChannelMessages{
			Pts:      int(g.ptsCounter.Load()),
			Count:    len(res.Messages),
			Messages: res.Messages,
			Chats:    res.Chats,
			Users:    res.Users,
		}, true, nil

	case tg.MessagesSendMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if err := g.checkCanSend(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		var replyGoID string
		if rt, ok := req.GetReplyTo(); ok {
			if rtm, ok := rt.(*tg.InputReplyToMessage); ok && rtm.ReplyToMsgID > 0 {
				replyGoID = g.idMap.ResolveGoMsgID(rtm.ReplyToMsgID)
			}
		}
		msgID := uuid.NewString()
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"text":          req.Message,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"sent_at":       time.Now().UTC().Format(time.RFC3339),
		}
		if replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		return g.persistAndFanoutMessage(r.ctx, me, rp, msgID, models.MsgTypeText, payload, req.RandomID)

	case tg.MessagesSendMediaRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendMediaRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if err := g.checkCanSend(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		return g.handleSendMedia(r.ctx, r.session.AuthKeyID64, me, rp, &req)

	// PRIORITY #1 FOR NATIVE DRAG MULTI-SELECT: Batch Forward Messages (with DropAuthor & DropMediaCaptions!)
	case tg.MessagesForwardMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesForwardMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleForwardMessages(r.ctx, me, &req)

	// PRIORITY #1 FOR NATIVE DRAG MULTI-SELECT: Batch Delete / Recall Messages (DM + Group)
	case tg.MessagesDeleteMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleBatchDelete(r.ctx, me, "", models.ChannelTypePerson, req.ID)

	case tg.ChannelsDeleteMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsDeleteMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var gid string
		if ic, ok := req.Channel.(*tg.InputChannel); ok {
			gid = g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		}
		return g.handleBatchDelete(r.ctx, me, gid, models.ChannelTypeGroup, req.ID)

	case tg.MessagesEditMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesEditMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		orig, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || orig == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if orig.FromUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")
		}
		newText, _ := req.GetMessage()
		payload := map[string]any{}
		_ = json.Unmarshal([]byte(orig.PayloadJSON), &payload)
		payload["text"] = newText
		payload["edited_at"] = time.Now().UTC().Format(time.RFC3339)
		newBytes, _ := json.Marshal(payload)
		_ = g.store.MarkMessageEdited(r.ctx, goMsgID, string(newBytes), orig.EditHistoryJSON)
		orig.PayloadJSON = string(newBytes)
		orig.IsEdited = true

		if g.hub != nil {
			cmd, _ := json.Marshal(map[string]any{
				"type":              models.MsgTypeEdit,
				"target_message_id": goMsgID,
				"new_text":          newText,
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
		}
		msg, us, cs := g.mapAuditMessage(r.ctx, orig, me.UID)
		pts := int(g.ptsCounter.Add(1))
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: pts, PtsCount: 1}
		} else {
			upd = &tg.UpdateEditMessage{Message: msg, Pts: pts, PtsCount: 1}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Users:   us,
			Chats:   cs,
			Date:    int(time.Now().Unix()),
			Seq:     int(g.seqCounter.Add(1)),
		}, true, nil

	case tg.MessagesReadHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReadHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil {
			g.markReadAndNotify(r.ctx, me, rp, req.MaxID)
		}
		return &tg.MessagesAffectedMessages{
			Pts:      int(g.ptsCounter.Add(1)),
			PtsCount: 1,
		}, true, nil

	case tg.ChannelsReadHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsReadHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if ic, ok := req.Channel.(*tg.InputChannel); ok {
			if gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID); gid != "" {
				g.markReadAndNotify(r.ctx, me, &resolvedPeer{
					ChannelType: models.ChannelTypeGroup,
					TargetID:    gid,
					ChannelKey:  gid,
					TGPeer:      &tg.PeerChannel{ChannelID: ic.ChannelID},
				}, req.MaxID)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesSetTypingRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSetTypingRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.hub != nil {
			act := "typing"
			if _, isCancel := req.Action.(*tg.SendMessageCancelAction); isCancel {
				act = "cancel"
			}
			tPayload, _ := json.Marshal(map[string]any{"from_uid": me.UID, "action": act})
			tEvt := wshub.Event{
				Type:        "typing.update",
				ChannelID:   rp.TargetID,
				ChannelType: rp.ChannelType,
				FromUID:     me.UID,
				Payload:     tPayload,
				Timestamp:   time.Now().UnixMilli(),
			}
			if rp.ChannelType == models.ChannelTypeGroup {
				g.hub.PushToGroupOnline(rp.TargetID, me.UID, tEvt)
			} else if rp.TargetID != me.UID {
				g.hub.PushToUIDs([]string{rp.TargetID}, tEvt)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesSendReactionRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendReactionRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID != "" && len(req.Reaction) > 0 {
			if re, ok := req.Reaction[0].(*tg.ReactionEmoji); ok {
				_, _ = g.store.ToggleReaction(r.ctx, goMsgID, me.UID, re.Emoticon)
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))}, true, nil

	case tg.MessagesSearchRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSearchRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		found, total, _ := g.store.SearchMessagesV34(r.ctx, models.MessageSearchFilter{
			UserUID:     me.UID,
			ChannelKey:  rp.ChannelKey,
			ChannelType: rp.ChannelType,
			Query:       req.Q,
			Limit:       limit,
		})
		return g.wrapSearchResults(r.ctx, me, found, total, rp.ChannelType == models.ChannelTypeGroup), true, nil

	case tg.MessagesSearchGlobalRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSearchGlobalRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		found, total, _ := g.store.SearchMessagesV34(r.ctx, models.MessageSearchFilter{
			UserUID: me.UID,
			Query:   req.Q,
			Limit:   limit,
		})
		return g.wrapSearchResults(r.ctx, me, found, total, false), true, nil

	case tg.MessagesUpdatePinnedMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesUpdatePinnedMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil {
			if goMsgID := g.idMap.ResolveGoMsgID(req.ID); goMsgID != "" {
				if req.Unpin {
					_ = g.store.RemoveChannelPin(r.ctx, rp.ChannelKey, rp.ChannelType, goMsgID)
				} else {
					_ = g.store.AddChannelPin(r.ctx, &models.PinnedMessage{
						ChannelID:   rp.ChannelKey,
						ChannelType: rp.ChannelType,
						MessageID:   goMsgID,
						PinnedBy:    me.UID,
					})
				}
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))}, true, nil

	case tg.MessagesSaveDraftRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSaveDraftRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil {
			_ = g.store.UpsertDraft(r.ctx, models.UserDraft{
				UserUID:     me.UID,
				ChannelID:   rp.TargetID,
				ChannelType: rp.ChannelType,
				Text:        req.Message,
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetAllDraftsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllDraftsRequest
		_ = req.Decode(r.buf)
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))}, true, nil

	// Groups & Channels
	case tg.MessagesGetChatsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetChatsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var chats []tg.ChatClass
		for _, cid := range req.ID {
			if gid := g.idMap.ResolveGroupID(r.ctx, g.store, cid); gid != "" {
				if grp, err := g.store.GetGroup(r.ctx, gid); err == nil && grp != nil {
					chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
				}
			}
		}
		return &tg.MessagesChats{Chats: chats}, true, nil

	case tg.ChannelsGetChannelsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetChannelsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var chats []tg.ChatClass
		for _, in := range req.ID {
			if ic, ok := in.(*tg.InputChannel); ok {
				if gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID); gid != "" {
					if grp, err := g.store.GetGroup(r.ctx, gid); err == nil && grp != nil {
						chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
					}
				}
			}
		}
		return &tg.MessagesChats{Chats: chats}, true, nil

	case tg.ChannelsGetFullChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetFullChannelRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		memberCnt := grp.MemberCount
		if len(grp.MemberUIDs) > memberCnt {
			memberCnt = len(grp.MemberUIDs)
		}
		return &tg.MessagesChatFull{
			FullChat: &tg.ChannelFull{
				ID:                  ch.ID,
				About:               grp.Description,
				ParticipantsCount:   memberCnt,
				CanViewParticipants: !grp.ParticipantsHidden || models.IsAdminRole(me.Role) || grp.OwnerUID == me.UID,
				CanSetUsername:      grp.OwnerUID == me.UID || models.IsAdminRole(me.Role),
				NotifySettings:      tg.PeerNotifySettings{ShowPreviews: true},
				ChatPhoto:           &tg.PhotoEmpty{ID: 0},
				Pts:                 int(g.ptsCounter.Load()),
			},
			Chats: []tg.ChatClass{ch},
			Users: []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
		}, true, nil

	case tg.ChannelsGetParticipantsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetParticipantsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		var parts []tg.ChannelParticipantClass
		var users []tg.UserClass
		for _, mUID := range grp.MemberUIDs {
			u, err := g.store.GetUserByUID(r.ctx, mUID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(r.ctx, u, me.UID, false)
			users = append(users, tu)
			if mUID == grp.OwnerUID {
				parts = append(parts, &tg.ChannelParticipantCreator{
					UserID:      tu.ID,
					AdminRights: tg.ChatAdminRights{ChangeInfo: true, PostMessages: true, EditMessages: true, DeleteMessages: true, BanUsers: true, InviteUsers: true, PinMessages: true, AddAdmins: true},
				})
			} else {
				parts = append(parts, &tg.ChannelParticipant{UserID: tu.ID, Date: int(grp.CreatedAt.Unix())})
			}
		}
		return &tg.ChannelsChannelParticipants{
			Count:        len(parts),
			Participants: parts,
			Chats:        []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
			Users:        users,
		}, true, nil

	case tg.ChannelsCreateChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsCreateChannelRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		settings, _ := g.store.GetSettings(r.ctx)
		if !settings.Features.AllowCreateGroup && !(models.IsAdminRole(me.Role) && settings.AdminBypassFlags) {
			return nil, true, tgerr.New(403, "GROUP_CREATE_DISABLED")
		}
		kind := "group"
		if req.Broadcast {
			kind = "channel"
		}
		grp := &models.Group{
			GroupID:     "g_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
			Name:        strings.TrimSpace(req.Title),
			Description: strings.TrimSpace(req.About),
			Kind:        kind,
			OwnerUID:    me.UID,
			MemberUIDs:  []string{me.UID},
		}
		if err := g.store.CreateGroup(r.ctx, grp); err != nil {
			return nil, true, tgerr.New(500, "GROUP_CREATE_FAILED")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Users:   []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
			Date:    int(time.Now().Unix()),
			Seq:     int(g.seqCounter.Add(1)),
		}, true, nil

	case tg.ChannelsInviteToChannelRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.ChannelsInviteToChannelRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		var addUIDs []string
		for _, in := range req.Users {
			if iu, ok := in.(*tg.InputUser); ok {
				if uid := g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID); uid != "" {
					addUIDs = append(addUIDs, uid)
				}
			}
		}
		if gid != "" && len(addUIDs) > 0 {
			_ = g.store.AddGroupMembers(r.ctx, gid, addUIDs)
		}
		return &tg.MessagesInvitedUsers{
			Updates: &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))},
		}, true, nil

	// Stickers & GIFs
	case tg.MessagesGetAllStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesAllStickers{Hash: 1, Sets: []tg.StickerSet{}}, true, nil

	case tg.MessagesGetFavedStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFavedStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesFavedStickers{Hash: 1}, true, nil

	case tg.MessagesGetRecentStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetRecentStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesRecentStickers{Hash: 1}, true, nil

	case tg.MessagesGetSavedGifsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSavedGifsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesSavedGifs{Hash: 1}, true, nil

	// Polls & Collaborative TodoLists
	case tg.MessagesSendVoteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendVoteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(audit.PayloadJSON), &payload)
		pollMap, _ := payload["poll"].(map[string]any)
		pollID, _ := pollMap["poll_id"].(string)
		if pollID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_POLL_INVALID")
		}
		var indices []int
		for _, opt := range req.Options {
			if idx, err := strconv.Atoi(string(opt)); err == nil {
				indices = append(indices, idx)
			}
		}
		updatedPoll, err := g.store.VotePoll(r.ctx, pollID, me.UID, indices)
		if err != nil {
			return nil, true, tgerr.New(400, "POLL_VOTE_FAILED")
		}
		tgPoll, tgResults := g.mapPoll(r.ctx, updatedPoll, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateMessagePoll{
					PollID:  tgPoll.ID,
					Poll:    *tgPoll,
					Results: *tgResults,
				},
			},
			Date: int(time.Now().Unix()),
			Seq:  int(g.seqCounter.Add(1)),
		}, true, nil

	case tg.MessagesGetPollResultsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetPollResultsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if audit, err := g.store.GetAuditMessage(r.ctx, goMsgID); err == nil && audit != nil {
			var payload map[string]any
			_ = json.Unmarshal([]byte(audit.PayloadJSON), &payload)
			if pollMap, ok := payload["poll"].(map[string]any); ok {
				if pid, _ := pollMap["poll_id"].(string); pid != "" {
					if p, err := g.store.GetPoll(r.ctx, pid); err == nil && p != nil {
						tgPoll, tgResults := g.mapPoll(r.ctx, p, me.UID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{
								&tg.UpdateMessagePoll{PollID: tgPoll.ID, Poll: *tgPoll, Results: *tgResults},
							},
							Date: int(time.Now().Unix()),
							Seq:  int(g.seqCounter.Add(1)),
						}, true, nil
					}
				}
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))}, true, nil

	case tg.MessagesToggleTodoCompletedRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesToggleTodoCompletedRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		var updated *models.TodoList
		for _, itemID := range req.Completed {
			if t, err := g.store.ToggleTodoItem(r.ctx, goMsgID, itemID, me.UID, true); err == nil {
				updated = t
			}
		}
		for _, itemID := range req.Incompleted {
			if t, err := g.store.ToggleTodoItem(r.ctx, goMsgID, itemID, me.UID, false); err == nil {
				updated = t
			}
		}
		if updated != nil {
			if audit, err := g.store.GetAuditMessage(r.ctx, goMsgID); err == nil && audit != nil {
				msg, us, cs := g.mapAuditMessage(r.ctx, audit, me.UID)
				pts := int(g.ptsCounter.Add(1))
				var upd tg.UpdateClass = &tg.UpdateEditMessage{Message: msg, Pts: pts, PtsCount: 1}
				if audit.ChannelType == models.ChannelTypeGroup {
					upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: pts, PtsCount: 1}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Users:   us,
					Chats:   cs,
					Date:    int(time.Now().Unix()),
					Seq:     int(g.seqCounter.Add(1)),
				}, true, nil
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: int(g.seqCounter.Add(1))}, true, nil
	}
	return nil, false, nil
}

func (g *Gateway) checkCanSend(ctx context.Context, me *models.User, rp *resolvedPeer) error {
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if rp.ChannelType == models.ChannelTypeGroup {
		grp, err := g.store.GetGroup(ctx, rp.TargetID)
		if err != nil || grp == nil {
			return tgerr.New(400, "CHANNEL_INVALID")
		}
		if grp.IsMutedAll && grp.OwnerUID != me.UID && !adminBypass {
			return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		if g.store.IsGroupMemberMuted(ctx, rp.TargetID, me.UID) && !adminBypass {
			return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		return nil
	}
	if rp.TargetID == me.UID {
		return nil
	}
	if g.store.IsBlocked(ctx, rp.TargetID, me.UID) {
		return tgerr.New(403, "USER_IS_BLOCKED")
	}
	if !settings.Features.AllowAddContact && !adminBypass && !g.store.IsFriend(ctx, me.UID, rp.TargetID) {
		return tgerr.New(403, "PEER_STRANGER_DM_DISABLED")
	}
	return nil
}

func (g *Gateway) persistAndFanoutMessage(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgID string,
	msgType int,
	payload map[string]any,
	randomID int64,
) (*tg.Updates, bool, error) {
	rawBytes, _ := json.Marshal(payload)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   rp.ChannelKey,
		ChannelType: rp.ChannelType,
		FromUID:     me.UID,
		MsgType:     msgType,
		PayloadJSON: string(rawBytes),
		CreatedAt:   time.Now(),
	}
	if err := g.store.SaveAuditMessage(ctx, audit); err != nil {
		return nil, true, tgerr.New(500, "MESSAGE_SAVE_FAILED")
	}

	// Fan out via shared wshub.Hub (delivers to Web Client + other online Desktop sessions!)
	if g.hub != nil {
		_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, rawBytes)
	}

	tgMsg, users, chats := g.mapAuditMessage(ctx, audit, me.UID)
	pts := int(g.ptsCounter.Add(1))
	var newUpd tg.UpdateClass
	if rp.ChannelType == models.ChannelTypeGroup {
		newUpd = &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: pts, PtsCount: 1}
	} else {
		newUpd = &tg.UpdateNewMessage{Message: tgMsg, Pts: pts, PtsCount: 1}
	}
	updates := []tg.UpdateClass{}
	if randomID != 0 {
		updates = append(updates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: randomID})
	}
	updates = append(updates, newUpd)
	return &tg.Updates{
		Updates: updates,
		Users:   users,
		Chats:   chats,
		Date:    int(time.Now().Unix()),
		Seq:     int(g.seqCounter.Add(1)),
	}, true, nil
}

func (g *Gateway) handleSendMedia(
	ctx context.Context,
	authKeyID int64,
	me *models.User,
	rp *resolvedPeer,
	req *tg.MessagesSendMediaRequest,
) (*tg.Updates, bool, error) {
	msgID := uuid.NewString()
	nowISO := time.Now().UTC().Format(time.RFC3339)

	switch media := req.Media.(type) {
	case *tg.InputMediaUploadedPhoto:
		mf, err := g.commitInputFile(ctx, authKeyID, me.UID, media.File, "image", "image/jpeg")
		if err != nil {
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
		payload := map[string]any{
			"type":          models.MsgTypeImage,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          req.Message,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		return g.persistAndFanoutMessage(ctx, me, rp, msgID, models.MsgTypeImage, payload, req.RandomID)

	case *tg.InputMediaUploadedDocument:
		kind := "file"
		msgType := models.MsgTypeFile
		var durationMS int64
		for _, attr := range media.Attributes {
			switch a := attr.(type) {
			case *tg.DocumentAttributeAudio:
				if a.Voice {
					kind = "voice"
					msgType = models.MsgTypeVoice
				}
				durationMS = int64(a.Duration) * 1000
			case *tg.DocumentAttributeVideo:
				kind = "video"
				msgType = models.MsgTypeVideoNote
				durationMS = int64(a.Duration * 1000)
			}
		}
		mf, err := g.commitInputFile(ctx, authKeyID, me.UID, media.File, kind, media.MimeType)
		if err != nil {
			return nil, true, tgerr.New(400, "FILE_INVALID")
		}
		payload := map[string]any{
			"type":          msgType,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          req.Message,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"duration_ms":   durationMS,
			"sent_at":       nowISO,
		}
		return g.persistAndFanoutMessage(ctx, me, rp, msgID, msgType, payload, req.RandomID)

	case *tg.InputMediaPoll:
		opts := make([]models.PollOption, 0, len(media.Poll.Answers))
		for i, ans := range media.Poll.Answers {
			if pa, ok := ans.(*tg.PollAnswer); ok {
				opts = append(opts, models.PollOption{Index: i, Text: pa.Text.Text})
			}
		}
		poll := &models.Poll{
			PollID:        "poll_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8],
			MessageID:     msgID,
			ChannelID:     rp.TargetID,
			ChannelType:   rp.ChannelType,
			CreatorUID:    me.UID,
			Question:      media.Poll.Question.Text,
			AllowMultiple: media.Poll.MultipleChoice,
			IsAnonymous:   !media.Poll.PublicVoters,
			Options:       opts,
			CreatedAt:     time.Now(),
		}
		if err := g.store.CreatePoll(ctx, poll); err != nil {
			return nil, true, tgerr.New(500, "POLL_CREATE_FAILED")
		}
		payload := map[string]any{
			"type":       models.MsgTypePoll,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       "[投票] " + poll.Question,
			"poll":       poll,
			"sent_at":    nowISO,
		}
		return g.persistAndFanoutMessage(ctx, me, rp, msgID, models.MsgTypePoll, payload, req.RandomID)

	case *tg.InputMediaTodo:
		items := make([]models.TodoItem, 0, len(media.Todo.List))
		for i, it := range media.Todo.List {
			id := it.ID
			if id <= 0 {
				id = i + 1
			}
			items = append(items, models.TodoItem{ItemID: id, Title: it.Title.Text})
		}
		todo := &models.TodoList{
			MessageID:         msgID,
			ChannelID:         rp.TargetID,
			ChannelType:       rp.ChannelType,
			CreatorUID:        me.UID,
			Title:             media.Todo.Title.Text,
			Items:             items,
			OthersCanAppend:   media.Todo.OthersCanAppend,
			OthersCanComplete: media.Todo.OthersCanComplete,
			CreatedAt:         time.Now(),
		}
		if err := g.store.CreateTodoList(ctx, todo); err != nil {
			return nil, true, tgerr.New(500, "TODO_CREATE_FAILED")
		}
		payload := map[string]any{
			"type":       models.MsgTypeTodoList,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       "📋 " + todo.Title,
			"todo":       todo,
			"sent_at":    nowISO,
		}
		return g.persistAndFanoutMessage(ctx, me, rp, msgID, models.MsgTypeTodoList, payload, req.RandomID)

	default:
		// Graceful fallback to caption text
		payload := map[string]any{
			"type":       models.MsgTypeText,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       req.Message,
			"sent_at":    nowISO,
		}
		return g.persistAndFanoutMessage(ctx, me, rp, msgID, models.MsgTypeText, payload, req.RandomID)
	}
}

func (g *Gateway) handleForwardMessages(ctx context.Context, me *models.User, req *tg.MessagesForwardMessagesRequest) (*tg.Updates, bool, error) {
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if !settings.Features.AllowForwardMessages && !adminBypass {
		return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
	}
	if settings.Features.GlobalProtectContent && !adminBypass {
		return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
	}

	fromRP, err := g.resolveInputPeer(ctx, me, req.FromPeer)
	if err != nil {
		return nil, true, err
	}
	if fromRP.ChannelType == models.ChannelTypeGroup && !adminBypass {
		if grp, err := g.store.GetGroup(ctx, fromRP.TargetID); err == nil && grp != nil && grp.ProtectContent {
			return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
		}
	}

	toRP, err := g.resolveInputPeer(ctx, me, req.ToPeer)
	if err != nil {
		return nil, true, err
	}
	if err := g.checkCanSend(ctx, me, toRP); err != nil {
		return nil, true, err
	}

	var allUpdates []tg.UpdateClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	for i, srcTGMsgID := range req.ID {
		goSrcID := g.idMap.ResolveGoMsgID(srcTGMsgID)
		if goSrcID == "" {
			continue
		}
		srcAudit, err := g.store.GetAuditMessage(ctx, goSrcID)
		if err != nil || srcAudit == nil {
			continue
		}
		var srcPayload map[string]any
		if err := json.Unmarshal([]byte(srcAudit.PayloadJSON), &srcPayload); err != nil || srcPayload == nil {
			srcPayload = map[string]any{"type": models.MsgTypeText, "text": srcAudit.PayloadJSON}
		}

		newMsgID := uuid.NewString()
		fwdPayload := make(map[string]any, len(srcPayload)+6)
		for k, v := range srcPayload {
			fwdPayload[k] = v
		}
		fwdPayload["message_id"] = newMsgID
		fwdPayload["from_uid"] = me.UID
		fwdPayload["from_name"] = me.Nickname
		fwdPayload["from_username"] = me.Username
		fwdPayload["sent_at"] = time.Now().UTC().Format(time.RFC3339)
		delete(fwdPayload, "reply_to_msg_id")

		if req.DropMediaCaptions && srcAudit.MsgType != models.MsgTypeText {
			fwdPayload["text"] = ""
		}
		if !req.DropAuthor {
			origName := srcAudit.FromUID
			if origUser, err := g.store.GetUserByUID(ctx, srcAudit.FromUID); err == nil && origUser != nil {
				if origUser.Nickname != "" {
					origName = origUser.Nickname
				} else {
					origName = origUser.Username
				}
			}
			fwdPayload["fwd_from_uid"] = srcAudit.FromUID
			fwdPayload["fwd_from_name"] = origName
			fwdPayload["fwd_date"] = srcAudit.CreatedAt.Unix()
		} else {
			delete(fwdPayload, "fwd_from_uid")
			delete(fwdPayload, "fwd_from_name")
			delete(fwdPayload, "fwd_date")
		}

		var randID int64
		if i < len(req.RandomID) {
			randID = req.RandomID[i]
		}
		rawBytes, _ := json.Marshal(fwdPayload)
		newAudit := &models.AuditMessage{
			MessageID:   newMsgID,
			ChannelID:   toRP.ChannelKey,
			ChannelType: toRP.ChannelType,
			FromUID:     me.UID,
			MsgType:     srcAudit.MsgType,
			PayloadJSON: string(rawBytes),
			CreatedAt:   time.Now(),
		}
		if err := g.store.SaveAuditMessage(ctx, newAudit); err != nil {
			continue
		}
		if g.hub != nil {
			_ = g.hub.SendMessage(ctx, me.UID, toRP.TargetID, toRP.ChannelType, rawBytes)
		}

		tgMsg, us, cs := g.mapAuditMessage(ctx, newAudit, me.UID)
		collectUsersAndChats(userMap, chatMap, us, cs)
		pts := int(g.ptsCounter.Add(1))
		if randID != 0 {
			allUpdates = append(allUpdates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: randID})
		}
		if toRP.ChannelType == models.ChannelTypeGroup {
			allUpdates = append(allUpdates, &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		} else {
			allUpdates = append(allUpdates, &tg.UpdateNewMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		}
	}

	return &tg.Updates{
		Updates: allUpdates,
		Users:   mapValuesUsers(userMap),
		Chats:   mapValuesChats(chatMap),
		Date:    int(time.Now().Unix()),
		Seq:     int(g.seqCounter.Add(1)),
	}, true, nil
}

func (g *Gateway) handleBatchDelete(ctx context.Context, me *models.User, groupID string, channelType uint8, tgIDs []int) (*tg.MessagesAffectedMessages, bool, error) {
	var deletedGoIDs []string
	var lastTarget string
	for _, mid := range tgIDs {
		goID := g.idMap.ResolveGoMsgID(mid)
		if goID == "" {
			continue
		}
		audit, err := g.store.GetAuditMessage(ctx, goID)
		if err != nil || audit == nil {
			continue
		}
		_ = g.store.MarkMessageRecalled(ctx, goID, me.UID)
		deletedGoIDs = append(deletedGoIDs, goID)
		if audit.ChannelType == models.ChannelTypeGroup {
			groupID = audit.ChannelID
			channelType = models.ChannelTypeGroup
		} else {
			lastTarget = peerUIDFromAuditKey(me.UID, audit.ChannelID)
		}
	}
	if len(deletedGoIDs) > 0 && g.hub != nil {
		payload, _ := json.Marshal(map[string]any{"message_ids": deletedGoIDs})
		if channelType == models.ChannelTypeGroup && groupID != "" {
			if grp, err := g.store.GetGroup(ctx, groupID); err == nil && grp != nil {
				g.hub.PushToUIDs(grp.MemberUIDs, wshub.Event{
					Type:        "message.deleted",
					ChannelID:   groupID,
					ChannelType: models.ChannelTypeGroup,
					FromUID:     me.UID,
					Payload:     payload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		} else {
			targets := []string{me.UID}
			if lastTarget != "" && lastTarget != me.UID {
				targets = append(targets, lastTarget)
			}
			g.hub.PushToUIDs(targets, wshub.Event{
				Type:        "message.deleted",
				ChannelID:   lastTarget,
				ChannelType: models.ChannelTypePerson,
				FromUID:     me.UID,
				Payload:     payload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	return &tg.MessagesAffectedMessages{
		Pts:      int(g.ptsCounter.Add(1)),
		PtsCount: maxInt(len(deletedGoIDs), 1),
	}, true, nil
}

func (g *Gateway) markReadAndNotify(ctx context.Context, me *models.User, rp *resolvedPeer, maxID int) {
	goMsgID := g.idMap.ResolveGoMsgID(maxID)
	if goMsgID == "" {
		if latest, err := g.store.GetChannelLatestMessage(ctx, rp.ChannelKey, rp.ChannelType); err == nil && latest != nil {
			goMsgID = latest.MessageID
		}
	}
	if goMsgID == "" {
		return
	}
	msg, err := g.store.GetAuditMessage(ctx, goMsgID)
	if err != nil || msg == nil {
		return
	}
	advanced, _ := g.store.UpsertChannelReadState(ctx, rp.ChannelKey, rp.ChannelType, me.UID, msg.MessageID, msg.CreatedAt, msg.FromUID)
	if advanced && g.hub != nil {
		cmd, _ := json.Marshal(map[string]any{
			"type":                models.MsgTypeRead,
			"reader_uid":          me.UID,
			"last_msg_id":         msg.MessageID,
			"last_msg_created_at": msg.CreatedAt.UTC().Format(time.RFC3339),
		})
		_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
	}
}

func (g *Gateway) buildDialogsResponse(ctx context.Context, me *models.User, limit int) *tg.MessagesDialogs {
	summaries, _, _ := g.store.ListDialogs(ctx, me.UID, false, "", limit)
	var dialogs []tg.DialogClass
	var messages []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	seenPeers := map[string]struct{}{}
	for _, d := range summaries {
		if d.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(ctx, d.ChannelID)
			if err != nil || grp == nil {
				continue
			}
			ch := g.mapChannel(ctx, grp, me.UID)
			chatMap[ch.ID] = ch
			seenPeers["g:"+grp.GroupID] = struct{}{}
			topID := 0
			if d.LastMessage != nil {
				m, us, cs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				topID = m.ID
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			dialogs = append(dialogs, &tg.Dialog{
				Peer:           &tg.PeerChannel{ChannelID: ch.ID},
				TopMessage:     topID,
				ReadInboxMaxID: topID,
				NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				Pts:            int(g.ptsCounter.Load()),
			})
		} else {
			u, err := g.store.GetUserByUID(ctx, d.ChannelID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(ctx, u, me.UID, false)
			userMap[tu.ID] = tu
			seenPeers["u:"+u.UID] = struct{}{}
			topID := 0
			if d.LastMessage != nil {
				m, us, cs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				topID = m.ID
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			dialogs = append(dialogs, &tg.Dialog{
				Peer:           &tg.PeerUser{UserID: tu.ID},
				TopMessage:     topID,
				ReadInboxMaxID: topID,
				NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				Pts:            int(g.ptsCounter.Load()),
			})
		}
	}

	// Include any contacts or groups that haven't exchanged a message yet so they appear cleanly
	if contacts, err := g.store.ListContacts(ctx, me.UID); err == nil {
		for _, c := range contacts {
			if _, ok := seenPeers["u:"+c.UID]; ok {
				continue
			}
			if u, err := g.store.GetUserByUID(ctx, c.UID); err == nil && u != nil {
				tu := g.mapUser(ctx, u, me.UID, true)
				userMap[tu.ID] = tu
				dialogs = append(dialogs, &tg.Dialog{
					Peer:           &tg.PeerUser{UserID: tu.ID},
					NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				})
			}
		}
	}
	if groups, err := g.store.ListGroupsForUser(ctx, me.UID); err == nil {
		for i := range groups {
			if _, ok := seenPeers["g:"+groups[i].GroupID]; ok {
				continue
			}
			ch := g.mapChannel(ctx, &groups[i], me.UID)
			chatMap[ch.ID] = ch
			dialogs = append(dialogs, &tg.Dialog{
				Peer:           &tg.PeerChannel{ChannelID: ch.ID},
				NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				Pts:            int(g.ptsCounter.Load()),
			})
		}
	}

	return &tg.MessagesDialogs{
		Dialogs:  dialogs,
		Messages: messages,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) fetchMessagesByInputIDs(ctx context.Context, me *models.User, ids []tg.InputMessageClass) *tg.MessagesMessages {
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	for _, in := range ids {
		if im, ok := in.(*tg.InputMessageID); ok {
			if goID := g.idMap.ResolveGoMsgID(im.ID); goID != "" {
				if audit, err := g.store.GetAuditMessage(ctx, goID); err == nil && audit != nil {
					m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
					msgs = append(msgs, m)
					collectUsersAndChats(userMap, chatMap, us, cs)
				}
			}
		}
	}
	return &tg.MessagesMessages{
		Messages: msgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) wrapSearchResults(ctx context.Context, me *models.User, found []models.AuditMessage, total int, isChannel bool) bin.Encoder {
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	for i := range found {
		m, us, cs := g.mapAuditMessage(ctx, &found[i], me.UID)
		msgs = append(msgs, m)
		collectUsersAndChats(userMap, chatMap, us, cs)
	}
	if isChannel {
		return &tg.MessagesChannelMessages{
			Pts:      int(g.ptsCounter.Load()),
			Count:    total,
			Messages: msgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
	}
	return &tg.MessagesMessagesSlice{
		Count:    total,
		Messages: msgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) mapChannel(ctx context.Context, grp *models.Group, viewerUID string) *tg.Channel {
	chID := g.idMap.RegisterGroup(grp)
	isBroadcast := grp.Kind == "channel"
	memberCnt := grp.MemberCount
	if len(grp.MemberUIDs) > memberCnt {
		memberCnt = len(grp.MemberUIDs)
	}
	return &tg.Channel{
		ID:                chID,
		AccessHash:        g.idMap.AccessHash("channel", chID),
		Title:             grp.Name,
		Username:          grp.PublicUsername,
		Creator:           grp.OwnerUID == viewerUID,
		Megagroup:         !isBroadcast,
		Broadcast:         isBroadcast,
		Noforwards:        grp.ProtectContent,
		Date:              int(grp.CreatedAt.Unix()),
		ParticipantsCount: memberCnt,
		Photo:             &tg.ChatPhotoEmpty{},
	}
}

func (g *Gateway) mapAuditMessage(ctx context.Context, audit *models.AuditMessage, viewerUID string) (*tg.Message, []tg.UserClass, []tg.ChatClass) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(audit.PayloadJSON), &payload); err != nil || payload == nil {
		payload = map[string]any{"text": audit.PayloadJSON}
	}

	var users []tg.UserClass
	var chats []tg.ChatClass
	msgID := g.idMap.MsgID(audit.MessageID)
	fromID := g.idMap.UserID(ctx, g.store, audit.FromUID)
	if u, err := g.store.GetUserByUID(ctx, audit.FromUID); err == nil && u != nil {
		users = append(users, g.mapUser(ctx, u, viewerUID, false))
	}

	var peerID tg.PeerClass
	if audit.ChannelType == models.ChannelTypeGroup {
		chID := g.idMap.GroupID(ctx, g.store, audit.ChannelID)
		peerID = &tg.PeerChannel{ChannelID: chID}
		if grp, err := g.store.GetGroup(ctx, audit.ChannelID); err == nil && grp != nil {
			chats = append(chats, g.mapChannel(ctx, grp, viewerUID))
		}
	} else {
		otherUID := peerUIDFromAuditKey(viewerUID, audit.ChannelID)
		if otherUID == "" {
			otherUID = audit.FromUID
		}
		otherTGID := g.idMap.UserID(ctx, g.store, otherUID)
		peerID = &tg.PeerUser{UserID: otherTGID}
		if otherUID != audit.FromUID {
			if u, err := g.store.GetUserByUID(ctx, otherUID); err == nil && u != nil {
				users = append(users, g.mapUser(ctx, u, viewerUID, false))
			}
		}
	}

	text, _ := payload["text"].(string)
	if audit.IsRecalled {
		marker := "🛡️ [对方已尝试撤回 · 发电报防撤回已保留]"
		if !strings.Contains(text, "防撤回已保留") {
			if text != "" {
				text = text + "\n\n" + marker
			} else {
				text = marker
			}
		}
	}

	msg := &tg.Message{
		ID:      msgID,
		Out:     viewerUID != "" && audit.FromUID == viewerUID,
		FromID:  &tg.PeerUser{UserID: fromID},
		PeerID:  peerID,
		Date:    int(audit.CreatedAt.Unix()),
		Message: text,
	}
	if audit.IsEdited {
		msg.EditDate = int(audit.CreatedAt.Unix())
	}
	if replyGo, _ := payload["reply_to_msg_id"].(string); replyGo != "" {
		if replyNum := g.idMap.MsgID(replyGo); replyNum > 0 {
			msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: replyNum}
		}
	}
	if fwdName, _ := payload["fwd_from_name"].(string); fwdName != "" {
		fwdDate := int(audit.CreatedAt.Unix())
		if fd, ok := payload["fwd_date"].(float64); ok && fd > 0 {
			fwdDate = int(fd)
		}
		fwd := tg.MessageFwdHeader{
			FromName: fwdName,
			Date:     fwdDate,
		}
		if fwdUID, _ := payload["fwd_from_uid"].(string); fwdUID != "" {
			fwd.FromID = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, fwdUID)}
		}
		msg.SetFwdFrom(fwd)
	}

	// Map Media attachments (Photo, File, Voice, Video, Poll, TodoList)
	fileIDStr, _ := payload["file_id"].(string)
	if fileIDStr == "" {
		if uStr, _ := payload["url"].(string); uStr != "" {
			fileIDStr = extractMediaFileIDFromURL(uStr)
		}
	}
	switch audit.MsgType {
	case models.MsgTypeImage:
		if fileIDStr != "" {
			pid := g.idMap.FileID(fileIDStr)
			sizeBytes := int(asFloat(payload["size_bytes"]))
			msg.Media = &tg.MessageMediaPhoto{
				Photo: g.buildPhoto(pid, audit.CreatedAt, 1024, 768, sizeBytes),
			}
		}
	case models.MsgTypeFile, models.MsgTypeVoice, models.MsgTypeVideoNote:
		if fileIDStr != "" {
			did := g.idMap.FileID(fileIDStr)
			fileName, _ := payload["file_name"].(string)
			if fileName == "" {
				fileName = "file.bin"
			}
			mimeType, _ := payload["mime_type"].(string)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			sizeBytes := int64(asFloat(payload["size_bytes"]))
			attrs := []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: fileName},
			}
			if audit.MsgType == models.MsgTypeVoice {
				dur := int(asFloat(payload["duration_ms"]) / 1000)
				if dur <= 0 {
					dur = 2
				}
				attrs = append(attrs, &tg.DocumentAttributeAudio{Voice: true, Duration: dur})
			} else if audit.MsgType == models.MsgTypeVideoNote {
				dur := asFloat(payload["duration_ms"]) / 1000
				if dur <= 0 {
					dur = 5
				}
				attrs = append(attrs, &tg.DocumentAttributeVideo{Duration: dur, W: 640, H: 360, SupportsStreaming: true})
			}
			msg.Media = &tg.MessageMediaDocument{
				Document: &tg.Document{
					ID:            did,
					AccessHash:    g.idMap.AccessHash("doc", did),
					FileReference: []byte("fdb"),
					Date:          int(audit.CreatedAt.Unix()),
					MimeType:      mimeType,
					Size:          sizeBytes,
					DCID:          g.dcID,
					Attributes:    attrs,
				},
			}
		}
	case models.MsgTypePoll:
		if pollMap, ok := payload["poll"].(map[string]any); ok {
			if pid, _ := pollMap["poll_id"].(string); pid != "" {
				if p, err := g.store.GetPoll(ctx, pid); err == nil && p != nil {
					tgPoll, tgResults := g.mapPoll(ctx, p, viewerUID)
					msg.Media = &tg.MessageMediaPoll{Poll: *tgPoll, Results: *tgResults}
					msg.Message = ""
				}
			}
		}
	case models.MsgTypeTodoList:
		if todo, err := g.store.GetTodoList(ctx, audit.MessageID); err == nil && todo != nil {
			items := make([]tg.TodoItem, 0, len(todo.Items))
			var completions []tg.TodoCompletion
			for _, it := range todo.Items {
				items = append(items, tg.TodoItem{
					ID:    it.ItemID,
					Title: tg.TextWithEntities{Text: it.Title},
				})
				if it.CompletedBy != "" || it.CompletedAt != nil {
					compDate := int(todo.CreatedAt.Unix())
					if it.CompletedAt != nil {
						compDate = int(it.CompletedAt.Unix())
					}
					completions = append(completions, tg.TodoCompletion{
						ID:          it.ItemID,
						CompletedBy: &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, it.CompletedBy)},
						Date:        compDate,
					})
				}
			}
			mTodo := &tg.MessageMediaToDo{
				Todo: tg.TodoList{
					OthersCanAppend:   todo.OthersCanAppend,
					OthersCanComplete: todo.OthersCanComplete,
					Title:             tg.TextWithEntities{Text: todo.Title},
					List:              items,
				},
			}
			if len(completions) > 0 {
				mTodo.SetCompletions(completions)
			}
			msg.Media = mTodo
			msg.Message = ""
		}
	}

	return msg, users, chats
}

func (g *Gateway) mapPoll(ctx context.Context, p *models.Poll, viewerUID string) (*tg.Poll, *tg.PollResults) {
	tgPollID := g.idMap.PollID(p.PollID)
	answers := make([]tg.PollAnswerClass, 0, len(p.Options))
	results := make([]tg.PollAnswerVoters, 0, len(p.Options))
	uniqueVoters := map[string]struct{}{}
	for _, opt := range p.Options {
		optBytes := []byte(strconv.Itoa(opt.Index))
		answers = append(answers, &tg.PollAnswer{
			Text:   tg.TextWithEntities{Text: opt.Text},
			Option: optBytes,
		})
		chosen := false
		for _, uid := range opt.VoterUIDs {
			uniqueVoters[uid] = struct{}{}
			if uid == viewerUID {
				chosen = true
			}
		}
		voters := opt.VoteCount
		if len(opt.VoterUIDs) > voters {
			voters = len(opt.VoterUIDs)
		}
		results = append(results, tg.PollAnswerVoters{
			Chosen: chosen,
			Option: optBytes,
			Voters: voters,
		})
	}
	totalVoters := len(uniqueVoters)
	if totalVoters == 0 {
		totalVoters = p.TotalVoters
	}
	var recent []tg.PeerClass
	if !p.IsAnonymous {
		for uid := range uniqueVoters {
			recent = append(recent, &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, uid)})
			if len(recent) >= 3 {
				break
			}
		}
	}
	return &tg.Poll{
			ID:             tgPollID,
			Closed:         p.IsClosed,
			PublicVoters:   !p.IsAnonymous,
			MultipleChoice: p.AllowMultiple,
			Question:       tg.TextWithEntities{Text: p.Question},
			Answers:        answers,
		}, &tg.PollResults{
			Results:      results,
			TotalVoters:  totalVoters,
			RecentVoters: recent,
		}
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func collectUsersAndChats(uMap map[int64]*tg.User, cMap map[int64]*tg.Channel, users []tg.UserClass, chats []tg.ChatClass) {
	for _, u := range users {
		if tu, ok := u.(*tg.User); ok {
			uMap[tu.ID] = tu
		}
	}
	for _, c := range chats {
		if ch, ok := c.(*tg.Channel); ok {
			cMap[ch.ID] = ch
		}
	}
}

func mapValuesUsers(m map[int64]*tg.User) []tg.UserClass {
	out := make([]tg.UserClass, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func mapValuesChats(m map[int64]*tg.Channel) []tg.ChatClass {
	out := make([]tg.ChatClass, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
