package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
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

// canAccessChannel verifies that uid is a legitimate participant in the DM pair, Saved Messages, or group.
func (g *Gateway) canAccessChannel(ctx context.Context, uid, channelKey string, channelType uint8) bool {
	if uid == "" || channelKey == "" {
		return false
	}
	if channelType == models.ChannelTypeGroup {
		if g.store == nil {
			return false
		}
		return g.store.IsGroupMember(ctx, channelKey, uid)
	}
	if channelKey == uid {
		return true
	}
	if strings.HasPrefix(channelKey, "p:") {
		parts := strings.Split(channelKey, ":")
		if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
			return true
		}
	}
	return false
}

func messagesFilterToMediaFilter(f tg.MessagesFilterClass) (mediaFilter string, isPinned bool, unsupported bool) {
	switch f.(type) {
	case nil, *tg.InputMessagesFilterEmpty:
		return "", false, false
	case *tg.InputMessagesFilterPhotos:
		return "photo", false, false
	case *tg.InputMessagesFilterVideo:
		return "video", false, false
	case *tg.InputMessagesFilterPhotoVideo:
		return "media", false, false
	case *tg.InputMessagesFilterDocument:
		return "document", false, false
	case *tg.InputMessagesFilterURL:
		return "link", false, false
	case *tg.InputMessagesFilterVoice, *tg.InputMessagesFilterRoundVoice:
		return "voice", false, false
	case *tg.InputMessagesFilterMusic:
		return "audio", false, false
	case *tg.InputMessagesFilterRoundVideo:
		return "round", false, false
	case *tg.InputMessagesFilterPinned:
		return "", true, false
	default:
		return "", false, true
	}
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
		return g.buildDialogsResponse(r.ctx, me, &req), true, nil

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

		summaryByKey := map[string]models.DialogSummary{}
		if sums, _, err := g.store.ListDialogs(r.ctx, me.UID, false, "", 200); err == nil {
			for _, s := range sums {
				summaryByKey[strconv.Itoa(int(s.ChannelType))+":"+s.ChannelID] = s
			}
		}

		for _, dp := range req.Peers {
			ipd, ok := dp.(*tg.InputDialogPeer)
			if !ok {
				continue
			}
			rp, err := g.resolveInputPeer(r.ctx, me, ipd.Peer)
			if err != nil {
				continue
			}
			if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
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
			dlg := g.buildTGDialog(rp.TGPeer, topMsgID, summaryByKey[strconv.Itoa(int(rp.ChannelType))+":"+rp.TargetID], rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey)
			dialogs = append(dialogs, dlg)
		}
		return &tg.MessagesPeerDialogs{
			Dialogs:  dialogs,
			Messages: msgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
			State: tg.UpdatesState{
				Pts:  g.currentUserPts(me.UID),
				Qts:  int(g.qtsCounter.Load()),
				Date: int(time.Now().Unix()),
				Seq:  0,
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
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		return g.handleMessagesGetHistory(r.ctx, me, rp, &req), true, nil

	case tg.MessagesGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.fetchMessagesByInputIDs(r.ctx, me, req.ID, "", 0), true, nil

	case tg.ChannelsGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		if gid == "" {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		chPts := g.currentChannelPts(gid)
		res := g.fetchMessagesByInputIDs(r.ctx, me, req.ID, gid, models.ChannelTypeGroup)
		return &tg.MessagesChannelMessages{
			Pts:      chPts,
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
		if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}
		return g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, models.MsgTypeText, payload, req.RandomID)

	case tg.MessagesUploadMediaRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesUploadMediaRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleUploadMedia(r, me, &req)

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
		return g.handleSendMedia(r, me, rp, &req)

	case tg.MessagesSendMultiMediaRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendMultiMediaRequest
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
		return g.handleSendMultiMedia(r, me, rp, &req)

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
		return g.handleForwardMessages(r.ctx, r.session.key(), me, &req)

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
		if gid == "" {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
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
		if sys, err := g.store.GetSettings(r.ctx); err == nil {
			bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
			if !bypass && !sys.Features.AllowMessageEdit {
				return nil, true, tgerr.New(403, "MESSAGE_EDIT_TIME_EXPIRED")
			}
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		orig, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || orig == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if orig.ChannelID != rp.ChannelKey || orig.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if orig.FromUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")
		}
		payload := map[string]any{}
		_ = json.Unmarshal([]byte(orig.PayloadJSON), &payload)
		oldText := payload["text"]
		nowISO := time.Now().UTC().Format(time.RFC3339)

		var hist []map[string]any
		_ = json.Unmarshal([]byte(orig.EditHistoryJSON), &hist)
		if req.Flags.Has(11) {
			hist = append(hist, map[string]any{
				"old_text":  oldText,
				"edited_at": nowISO,
			})
			payload["text"] = req.Message
		}
		if req.Flags.Has(3) {
			if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
				payload["entities"] = ents
			} else {
				delete(payload, "entities")
			}
		} else if req.Flags.Has(11) {
			delete(payload, "entities")
		}
		payload["edited_at"] = nowISO
		newBytes, _ := json.Marshal(payload)
		histBytes, _ := json.Marshal(hist)
		_ = g.store.MarkMessageEdited(r.ctx, goMsgID, string(newBytes), string(histBytes))
		orig.PayloadJSON = string(newBytes)
		orig.EditHistoryJSON = string(histBytes)
		orig.IsEdited = true

		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.nextChannelPts(rp.ChannelKey)
			g.markOriginSession("edit:"+goMsgID, r.session.key(), pts)
		} else {
			pts = g.nextUserPts(me.UID)
			g.markOriginSession("edit:"+goMsgID, r.session.key(), 0)
		}
		if g.hub != nil {
			curText, _ := payload["text"].(string)
			cmd, _ := json.Marshal(map[string]any{
				"type":              models.MsgTypeEdit,
				"target_message_id": goMsgID,
				"target_msg_id":     goMsgID,
				"new_text":          curText,
				"edited_at":         nowISO,
				"operator_uid":      me.UID,
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
		}
		msg, us, cs := g.mapAuditMessage(r.ctx, orig, me.UID)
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
			Seq:     0,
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
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			g.markReadAndNotify(r.ctx, me, rp, req.MaxID)
		}
		return &tg.MessagesAffectedMessages{
			Pts:      g.nextUserPts(me.UID),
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
			if gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID); gid != "" && g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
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
		if !g.isFeatureAllowed(r.ctx, me, "allow_typing_indicator") {
			return &tg.BoolTrue{}, true, nil
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.hub != nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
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
		if sys, err := g.store.GetSettings(r.ctx); err == nil {
			bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
			if !bypass && !sys.Features.AllowReactions {
				return nil, true, tgerr.New(403, "REACTIONS_DISABLED")
			}
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		// Replace-set semantics: compute desired emoji set, remove omitted emojis, add newly requested emojis
		desired := make(map[string]bool, len(req.Reaction))
		for _, rItem := range req.Reaction {
			if re, ok := rItem.(*tg.ReactionEmoji); ok && re.Emoticon != "" {
				desired[re.Emoticon] = true
			}
		}
		currentMine := make(map[string]bool)
		if cur, err := g.store.GetReactions(r.ctx, goMsgID); err == nil {
			for emoji, uids := range cur {
				for _, u := range uids {
					if u == me.UID {
						currentMine[emoji] = true
						break
					}
				}
			}
		}
		for emoji := range currentMine {
			if !desired[emoji] {
				_, _ = g.store.ToggleReaction(r.ctx, goMsgID, me.UID, emoji)
			}
		}
		for emoji := range desired {
			if !currentMine[emoji] {
				_, _ = g.store.ToggleReaction(r.ctx, goMsgID, me.UID, emoji)
			}
		}
		g.markOriginSession("react:"+goMsgID, r.session.key(), 0)
		if g.hub != nil {
			reactionsMap, _ := g.store.GetReactions(r.ctx, goMsgID)
			cmd, _ := json.Marshal(map[string]any{
				"type":              models.MsgTypeReaction,
				"target_message_id": goMsgID,
				"target_msg_id":     goMsgID,
				"reactions":         reactionsMap,
				"actor_uid":         me.UID,
				"operator_uid":      me.UID,
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
		}
		reacts := g.buildMessageReactions(r.ctx, goMsgID, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateMessageReactions{
					Peer:      rp.TGPeer,
					MsgID:     req.MsgID,
					Reactions: reacts,
				},
			},
			Date: int(time.Now().Unix()),
			Seq:  0,
		}, true, nil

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
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		mediaFilter, isPinned, unsupported := messagesFilterToMediaFilter(req.Filter)
		if unsupported {
			return g.wrapSearchResults(r.ctx, me, nil, 0, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil
		}
		if isPinned {
			pins, _ := g.store.ListChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType)
			var pinnedMsgs []models.AuditMessage
			for _, p := range pins {
				if am, err := g.store.GetAuditMessage(r.ctx, p.MessageID); err == nil && am != nil {
					pinnedMsgs = append(pinnedMsgs, *am)
				}
			}
			return g.wrapSearchResults(r.ctx, me, pinnedMsgs, len(pinnedMsgs), rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil
		}
		found, total, _ := g.store.SearchMessagesV34(r.ctx, models.MessageSearchFilter{
			UserUID:     me.UID,
			ChannelKey:  rp.ChannelKey,
			ChannelType: rp.ChannelType,
			Query:       req.Q,
			MediaFilter: mediaFilter,
			Limit:       limit,
		})
		return g.wrapSearchResults(r.ctx, me, found, total, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil

	case tg.MessagesSearchGlobalRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_global_search") {
			return &tg.MessagesMessages{}, true, nil
		}
		var req tg.MessagesSearchGlobalRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 30
		}
		allowed := g.buildAllowedSearchKeys(r.ctx, me.UID)
		if len(allowed) == 0 {
			return &tg.MessagesMessages{}, true, nil
		}
		mediaFilter, _, unsupported := messagesFilterToMediaFilter(req.Filter)
		if unsupported {
			return &tg.MessagesMessages{}, true, nil
		}
		found, total, _ := g.store.SearchMessagesV34(r.ctx, models.MessageSearchFilter{
			UserUID:     me.UID,
			Query:       req.Q,
			MediaFilter: mediaFilter,
			AllowedKeys: allowed,
			Limit:       limit,
		})
		return g.wrapSearchResults(r.ctx, me, found, total, false, ""), true, nil

	case tg.MessagesUpdatePinnedMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_pin_messages") {
			return nil, true, tgerr.New(403, "PIN_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesUpdatePinnedMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
			if err != nil || grp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if req.Unpin {
			_ = g.store.RemoveChannelPin(r.ctx, rp.ChannelKey, rp.ChannelType, goMsgID)
			_ = g.store.ClearPinnedMessage(r.ctx, rp.ChannelKey, rp.ChannelType)
		} else {
			pin := &models.PinnedMessage{
				ChannelID:   rp.ChannelKey,
				ChannelType: rp.ChannelType,
				MessageID:   goMsgID,
				PinnedBy:    me.UID,
			}
			_ = g.store.AddChannelPin(r.ctx, pin)
			_ = g.store.SetPinnedMessage(r.ctx, pin)
		}
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			pts := g.nextChannelPts(rp.ChannelKey)
			g.markOriginSession("pin:"+goMsgID, r.session.key(), pts)
			upd = &tg.UpdatePinnedChannelMessages{
				Pinned:    !req.Unpin,
				ChannelID: g.idMap.GroupID(r.ctx, g.store, rp.TargetID),
				Messages:  []int{req.ID},
				Pts:       pts,
				PtsCount:  1,
			}
		} else {
			g.markOriginSession("pin:"+goMsgID, r.session.key(), 0)
			upd = &tg.UpdatePinnedMessages{
				Pinned:   !req.Unpin,
				Peer:     rp.TGPeer,
				Messages: []int{req.ID},
				Pts:      g.nextUserPts(me.UID),
				PtsCount: 1,
			}
		}
		if g.hub != nil {
			action := "pin"
			if req.Unpin {
				action = "unpin"
			}
			cmd, _ := json.Marshal(map[string]any{
				"type":              models.MsgTypePin,
				"action":            action,
				"target_message_id": goMsgID,
				"target_msg_id":     goMsgID,
				"unpin":             req.Unpin,
				"actor_uid":         me.UID,
				"operator_uid":      me.UID,
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesUnpinAllMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_pin_messages") {
			return nil, true, tgerr.New(403, "PIN_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesUnpinAllMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
			if err != nil || grp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		_ = g.store.ClearAllChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType)
		_ = g.store.ClearPinnedMessage(r.ctx, rp.ChannelKey, rp.ChannelType)
		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.nextChannelPts(rp.ChannelKey)
		} else {
			pts = g.nextUserPts(me.UID)
		}
		return &tg.MessagesAffectedHistory{
			Pts:      pts,
			PtsCount: 1,
			Offset:   0,
		}, true, nil

	case tg.MessagesSaveDraftRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSaveDraftRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			_ = g.store.UpsertDraft(r.ctx, models.UserDraft{
				UserUID:     me.UID,
				ChannelID:   rp.TargetID,
				ChannelType: rp.ChannelType,
				Text:        req.Message,
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetAllDraftsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllDraftsRequest
		_ = req.Decode(r.buf)
		drafts, _ := g.store.ListDrafts(r.ctx, me.UID)
		var upds []tg.UpdateClass
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		for _, dr := range drafts {
			if strings.TrimSpace(dr.Text) == "" {
				continue
			}
			var peer tg.PeerClass
			if dr.ChannelType == models.ChannelTypeGroup {
				if grp, err := g.store.GetGroup(r.ctx, dr.ChannelID); err == nil && grp != nil {
					ch := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[ch.ID] = ch
					peer = &tg.PeerChannel{ChannelID: ch.ID}
				}
			} else {
				if u, err := g.store.GetUserByUID(r.ctx, dr.ChannelID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
					peer = &tg.PeerUser{UserID: tu.ID}
				}
			}
			if peer == nil {
				continue
			}
			dm := &tg.DraftMessage{
				Message: dr.Text,
				Date:    int(dr.UpdatedAt.Unix()),
			}
			if dm.Date <= 0 {
				dm.Date = int(time.Now().Unix())
			}
			upds = append(upds, &tg.UpdateDraftMessage{
				Peer:  peer,
				Draft: dm,
			})
		}
		return &tg.Updates{
			Updates: upds,
			Users:   mapValuesUsers(userMap),
			Chats:   mapValuesChats(chatMap),
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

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
					if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) && strings.TrimSpace(grp.PublicUsername) == "" {
						continue
					}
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
						if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) && strings.TrimSpace(grp.PublicUsername) == "" {
							continue
						}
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
		if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		memberCnt := grp.MemberCount
		if len(grp.MemberUIDs) > memberCnt {
			memberCnt = len(grp.MemberUIDs)
		}
		var chatPhoto tg.PhotoClass = &tg.PhotoEmpty{ID: 0}
		if fid := extractMediaFileIDFromURL(grp.AvatarURL); fid != "" {
			w, h := g.getMediaDims(fid)
			chatPhoto = g.buildPhotoForDC(g.idMap.FileID(fid), grp.CreatedAt, w, h, 0, g.dcFromCtx(r.ctx))
		}
		pref := g.loadChannelPref(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup)
		notify := tg.PeerNotifySettings{ShowPreviews: true, Silent: pref.IsMuted}
		if pref.MuteUntil != nil && pref.MuteUntil.After(time.Now()) {
			notify.SetMuteUntil(int(pref.MuteUntil.Unix()))
		} else if pref.IsMuted {
			notify.SetMuteUntil(2147483647)
		}
		fullChat := &tg.ChannelFull{
			ID:                  ch.ID,
			About:               grp.Description,
			ParticipantsCount:   memberCnt,
			CanViewParticipants: !grp.ParticipantsHidden || g.isGroupManager(r.ctx, grp, me),
			CanSetUsername:      grp.OwnerUID == me.UID || models.IsAdminRole(me.Role),
			NotifySettings:      notify,
			ChatPhoto:           chatPhoto,
			Pts:                 g.currentChannelPts(gid),
		}
		if pins, err := g.store.ListChannelPins(r.ctx, gid, models.ChannelTypeGroup); err == nil && len(pins) > 0 {
			if pid := g.idMap.MsgID(pins[0].MessageID); pid > 0 {
				fullChat.SetPinnedMsgID(pid)
			}
		} else if pin, err := g.store.GetPinnedMessage(r.ctx, gid, models.ChannelTypeGroup); err == nil && pin != nil && pin.MessageID != "" {
			if pid := g.idMap.MsgID(pin.MessageID); pid > 0 {
				fullChat.SetPinnedMsgID(pid)
			}
		}
		return &tg.MessagesChatFull{
			FullChat: fullChat,
			Chats:    []tg.ChatClass{ch},
			Users:    []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
		}, true, nil

	case tg.ChannelsGetSendAsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetSendAsRequest
		_ = req.Decode(r.buf)
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		return &tg.ChannelsSendAsPeers{
			Peers: []tg.SendAsPeer{{Peer: &tg.PeerUser{UserID: meTG.ID}}},
			Users: []tg.UserClass{meTG},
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
		if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		allowViewMembers := g.isFeatureAllowed(r.ctx, me, "allow_view_group_members") || g.isGroupManager(r.ctx, grp, me)
		memberUIDs := g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs)
		var parts []tg.ChannelParticipantClass
		var users []tg.UserClass
		for _, mUID := range memberUIDs {
			isMgr := mUID == grp.OwnerUID || g.store.IsGroupAdminOrOwner(r.ctx, grp.GroupID, mUID)
			if !allowViewMembers && mUID != me.UID && !isMgr {
				continue
			}
			u, err := g.store.GetUserByUID(r.ctx, mUID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(r.ctx, u, me.UID, false)
			users = append(users, tu)
			parts = append(parts, g.mapChannelParticipant(r.ctx, grp, mUID, me, tu))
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
		if req.Broadcast {
			if !g.isFeatureAllowed(r.ctx, me, "allow_create_channel") {
				return nil, true, tgerr.New(403, "CHANNEL_CREATE_DISABLED")
			}
		} else {
			if !g.isFeatureAllowed(r.ctx, me, "allow_create_group") {
				return nil, true, tgerr.New(403, "GROUP_CREATE_DISABLED")
			}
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
			Seq:     0,
		}, true, nil

	case tg.ChannelsInviteToChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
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
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		var addUIDs []string
		for _, in := range req.Users {
			switch iu := in.(type) {
			case *tg.InputUser:
				if uid := g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID); uid != "" {
					addUIDs = append(addUIDs, uid)
				}
			case *tg.InputUserFromMessage:
				if uid := g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID); uid != "" {
					addUIDs = append(addUIDs, uid)
				}
			}
		}
		if len(addUIDs) > 0 {
			_ = g.store.AddGroupMembers(r.ctx, gid, addUIDs)
		}
		return &tg.MessagesInvitedUsers{
			Updates: &tg.Updates{Date: int(time.Now().Unix()), Seq: 0},
		}, true, nil

	// Stickers & GIFs (30 embedded 60fps Lottie .tgs stickers across 3 official packs + animated emoji)
	case tg.MessagesGetAllStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllStickersRequest
		_ = req.Decode(r.buf)
		const allStickersHash int64 = 900130
		if req.Hash == allStickersHash {
			return &tg.MessagesAllStickersNotModified{}, true, nil
		}
		return &tg.MessagesAllStickers{
			Hash: allStickersHash,
			Sets: g.buildAllStickerSets(g.sessionDC(r)),
		}, true, nil

	case tg.MessagesGetStickerSetRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetStickerSetRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if set, ok := g.resolveStickerSetRequest(req.Stickerset, g.sessionDC(r)); ok {
			return set, true, nil
		}
		return nil, true, tgerr.New(400, "STICKERSET_INVALID")

	case tg.MessagesGetStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetStickersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		targetEmoji := strings.TrimSpace(req.Emoticon)
		var matched []tg.DocumentClass
		for _, p := range builtinStickerPacks {
			for _, item := range p.Items {
				if targetEmoji == "" || item.Emoji == targetEmoji {
					matched = append(matched, g.buildStickerDocument(item, dcID))
				}
			}
		}
		return &tg.MessagesStickers{
			Hash:     900130,
			Stickers: matched,
		}, true, nil

	case tg.MessagesGetFeaturedStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFeaturedStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesFeaturedStickers{Hash: 1}, true, nil

	case tg.MessagesGetEmojiStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetEmojiStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesAllStickers{Hash: 1}, true, nil

	case tg.MessagesGetFeaturedEmojiStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFeaturedEmojiStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesFeaturedStickers{Hash: 1}, true, nil

	case tg.MessagesGetArchivedStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetArchivedStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesArchivedStickers{Count: 0}, true, nil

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

	// Live HK & Layer 236 Read Receipts, Search Counters, Views, Reactions List, Saved Dialogs, History TTL, Translate, Report
	case tg.MessagesGetMessageReadParticipantsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessageReadParticipantsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_read_receipts") {
			return &tg.ReadParticipantDateVector{Elems: []tg.ReadParticipantDate{}}, true, nil
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		seen, _ := g.store.ListMessageSeenBy(r.ctx, goMsgID, 100)
		elems := make([]tg.ReadParticipantDate, 0, len(seen))
		for _, s := range seen {
			if s.UID == "" || s.UID == audit.FromUID {
				continue
			}
			elems = append(elems, tg.ReadParticipantDate{
				UserID: g.idMap.UserID(r.ctx, g.store, s.UID),
				Date:   int(s.ReadAt.Unix()),
			})
		}
		return &tg.ReadParticipantDateVector{Elems: elems}, true, nil

	case tg.MessagesGetSearchCountersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSearchCountersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		counters := make([]tg.MessagesSearchCounter, 0, len(req.Filters))
		for _, flt := range req.Filters {
			mf, isPinned, unsupported := messagesFilterToMediaFilter(flt)
			cnt := 0
			if isPinned {
				if pins, err := g.store.ListChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType); err == nil {
					cnt = len(pins)
				}
			} else if !unsupported {
				_, total, _ := g.store.SearchMessagesV34(r.ctx, models.MessageSearchFilter{
					UserUID:     me.UID,
					ChannelKey:  rp.ChannelKey,
					ChannelType: rp.ChannelType,
					MediaFilter: mf,
					Limit:       1,
				})
				cnt = total
			}
			counters = append(counters, tg.MessagesSearchCounter{
				Filter: flt,
				Count:  cnt,
			})
		}
		return &tg.MessagesSearchCounterVector{Elems: counters}, true, nil

	case tg.MessagesGetMessagesViewsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessagesViewsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		views := make([]tg.MessageViews, 0, len(req.ID))
		for _, mid := range req.ID {
			mv := tg.MessageViews{}
			if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
				if audit, err := g.store.GetAuditMessage(r.ctx, goID); err == nil && audit != nil &&
					audit.ChannelID == rp.ChannelKey && audit.ChannelType == rp.ChannelType {
					cnt := audit.ViewsCount
					if req.Increment {
						if inc, err := g.store.IncrementMessageViews(r.ctx, goID); err == nil && inc > cnt {
							cnt = inc
						}
					}
					if cnt <= 0 {
						cnt = 1
					}
					mv.SetViews(cnt)
				}
			}
			views = append(views, mv)
		}
		return &tg.MessagesMessageViews{
			Views: views,
			Chats: []tg.ChatClass{},
			Users: []tg.UserClass{},
		}, true, nil

	case tg.MessagesGetMessageReactionsListRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessageReactionsListRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		emojiFilter := ""
		if re, ok := req.Reaction.(*tg.ReactionEmoji); ok {
			emojiFilter = re.Emoticon
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		details, _ := g.store.ListMessageReactionDetails(r.ctx, goMsgID, emojiFilter, limit)
		peerReacts := make([]tg.MessagePeerReaction, 0, len(details))
		userMap := map[int64]*tg.User{}
		for _, d := range details {
			tgUID := g.idMap.UserID(r.ctx, g.store, d.UID)
			if u, err := g.store.GetUserByUID(r.ctx, d.UID); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, false)
				userMap[tu.ID] = tu
				tgUID = tu.ID
			}
			ts := int(d.ReactedAt.Unix())
			if ts <= 0 {
				ts = int(time.Now().Unix())
			}
			peerReacts = append(peerReacts, tg.MessagePeerReaction{
				My:       d.UID == me.UID,
				PeerID:   &tg.PeerUser{UserID: tgUID},
				Date:     ts,
				Reaction: &tg.ReactionEmoji{Emoticon: d.Emoji},
			})
		}
		return &tg.MessagesMessageReactionsList{
			Count:     len(peerReacts),
			Reactions: peerReacts,
			Chats:     []tg.ChatClass{},
			Users:     mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesGetSavedDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSavedDialogsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return &tg.MessagesSavedDialogs{}, true, nil
		}
		savedKey := auditChannelKey(me.UID, me.UID, models.ChannelTypePerson)
		latest, err := g.store.GetChannelLatestMessage(r.ctx, savedKey, models.ChannelTypePerson)
		if err != nil || latest == nil {
			return &tg.MessagesSavedDialogs{}, true, nil
		}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		topMsg, us, cs := g.mapAuditMessage(r.ctx, latest, me.UID)
		userMap := map[int64]*tg.User{meTG.ID: meTG}
		chatMap := map[int64]*tg.Channel{}
		collectUsersAndChats(userMap, chatMap, us, cs)
		return &tg.MessagesSavedDialogs{
			Dialogs: []tg.SavedDialogClass{
				&tg.SavedDialog{
					Peer:       &tg.PeerUser{UserID: meTG.ID},
					TopMessage: topMsg.ID,
				},
			},
			Messages: []tg.MessageClass{topMsg},
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesSetHistoryTTLRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_auto_delete") {
			return nil, true, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSetHistoryTTLRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
			if err != nil || grp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		ttl := req.Period
		if ttl < 0 {
			ttl = 0
		}
		_ = g.store.SetChannelThemeAndTTL(r.ctx, me.UID, rp.TargetID, rp.ChannelType, nil, &ttl)
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil

	case tg.MessagesTranslateTextRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_message_translate") {
			return nil, true, tgerr.New(403, "TRANSLATE_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesTranslateTextRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var out []tg.TextWithEntities
		if texts, ok := req.GetText(); ok && len(texts) > 0 {
			out = append(out, texts...)
		} else if ids, ok := req.GetID(); ok && len(ids) > 0 {
			var expectedRP *resolvedPeer
			if peerIn, hasPeer := req.GetPeer(); hasPeer && peerIn != nil {
				rp, err := g.resolveInputPeer(r.ctx, me, peerIn)
				if err != nil {
					return nil, true, err
				}
				if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
					return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
				}
				expectedRP = rp
			}
			for _, mid := range ids {
				txt := ""
				if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
					if audit, err := g.store.GetAuditMessage(r.ctx, goID); err == nil && audit != nil &&
						g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) &&
						(expectedRP == nil || (audit.ChannelID == expectedRP.ChannelKey && audit.ChannelType == expectedRP.ChannelType)) {
						var pm map[string]any
						if json.Unmarshal([]byte(audit.PayloadJSON), &pm) == nil {
							txt, _ = pm["text"].(string)
						}
					}
				}
				out = append(out, tg.TextWithEntities{Text: txt})
			}
		}
		return &tg.MessagesTranslateResult{Result: out}, true, nil

	case tg.MessagesReportRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_user_reports") {
			return nil, true, tgerr.New(403, "REPORT_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesReportRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		targetUID := ""
		if rp.ChannelType == models.ChannelTypePerson {
			targetUID = rp.TargetID
		}
		firstMsgID := ""
		snippet := ""
		for _, mid := range req.ID {
			if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
				if audit, err := g.store.GetAuditMessage(r.ctx, goID); err == nil && audit != nil &&
					audit.ChannelID == rp.ChannelKey && audit.ChannelType == rp.ChannelType {
					firstMsgID = goID
					if audit.FromUID != "" {
						targetUID = audit.FromUID
					}
					var pm map[string]any
					if json.Unmarshal([]byte(audit.PayloadJSON), &pm) == nil {
						snippet, _ = pm["text"].(string)
					}
					break
				}
			}
		}
		reason := "other"
		if len(req.Option) > 0 {
			reason = string(req.Option)
		}
		rep := &models.ModerationReport{
			ReportID:       "rep_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
			ReporterUID:    me.UID,
			TargetUID:      targetUID,
			ChannelID:      rp.TargetID,
			ChannelType:    rp.ChannelType,
			MessageID:      firstMsgID,
			Reason:         reason,
			Comment:        strings.TrimSpace(req.Message),
			MessageSnippet: snippet,
			Status:         "pending",
			CreatedAt:      time.Now(),
		}
		_ = g.store.CreateModerationReport(r.ctx, rep)
		return &tg.ReportResultReported{}, true, nil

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
		if !g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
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
		g.markOriginSession("poll:"+pollID, r.session.key(), 0)
		if g.hub != nil {
			targetID := audit.ChannelID
			if audit.ChannelType == models.ChannelTypePerson {
				targetID = peerUIDFromAuditKey(me.UID, audit.ChannelID)
			}
			if targetID != "" {
				cmd, _ := json.Marshal(map[string]any{
					"type":    models.MsgTypePollVote,
					"poll_id": pollID,
					"poll":    updatedPoll,
				})
				_ = g.hub.SendMessage(r.ctx, me.UID, targetID, audit.ChannelType, cmd)
			}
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
			Seq:  0,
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
			if !g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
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
							Seq:  0,
						}, true, nil
					}
				}
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil

	case tg.MessagesGetPollVotesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetPollVotesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(audit.PayloadJSON), &payload)
		pollMap, _ := payload["poll"].(map[string]any)
		pollID, _ := pollMap["poll_id"].(string)
		if pollID == "" {
			return &tg.MessagesVotesList{}, true, nil
		}
		p, err := g.store.GetPoll(r.ctx, pollID)
		if err != nil || p == nil || p.IsAnonymous {
			return &tg.MessagesVotesList{}, true, nil
		}
		optFilter, hasOpt := req.GetOption()
		var votes []tg.MessagePeerVoteClass
		userMap := map[int64]*tg.User{}
		for _, opt := range p.Options {
			optBytes := []byte(strconv.Itoa(opt.Index))
			if hasOpt && len(optFilter) > 0 && string(optFilter) != string(optBytes) {
				continue
			}
			for _, uid := range opt.VoterUIDs {
				tgUID := g.idMap.UserID(r.ctx, g.store, uid)
				if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
					tgUID = tu.ID
				}
				votes = append(votes, &tg.MessagePeerVote{
					Peer:   &tg.PeerUser{UserID: tgUID},
					Option: optBytes,
					Date:   int(p.CreatedAt.Unix()),
				})
			}
		}
		return &tg.MessagesVotesList{
			Count: len(votes),
			Votes: votes,
			Chats: []tg.ChatClass{},
			Users: mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesToggleTodoCompletedRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_todo_lists") {
			return nil, true, tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesToggleTodoCompletedRequest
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
		if !g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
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
			return g.finalizeTodoUpdate(r.ctx, r.session.key(), me, audit, updated), true, nil
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil

	case tg.MessagesAppendTodoListRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_todo_lists") {
			return nil, true, tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesAppendTodoListRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		cur, err := g.store.GetTodoList(r.ctx, goMsgID)
		if err != nil || cur == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if cur.CreatorUID != me.UID && !cur.OthersCanAppend {
			return nil, true, tgerr.New(403, "TODO_APPEND_FORBIDDEN")
		}
		nextItems := append([]models.TodoItem(nil), cur.Items...)
		maxID := 0
		for _, it := range nextItems {
			if it.ItemID > maxID {
				maxID = it.ItemID
			}
		}
		for _, add := range req.List {
			title := strings.TrimSpace(add.Title.Text)
			if title == "" {
				continue
			}
			itemID := add.ID
			if itemID <= maxID {
				maxID++
				itemID = maxID
			} else {
				maxID = itemID
			}
			nextItems = append(nextItems, models.TodoItem{
				ItemID:    itemID,
				Title:     title,
				SortOrder: len(nextItems),
			})
		}
		updated, err := g.store.UpdateTodoList(r.ctx, goMsgID, cur.Title, nextItems)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "TODO_UPDATE_FAILED")
		}
		return g.finalizeTodoUpdate(r.ctx, r.session.key(), me, audit, updated), true, nil
	}
	return nil, false, nil
}

func (g *Gateway) finalizeTodoUpdate(ctx context.Context, originKey sessionKey, me *models.User, audit *models.AuditMessage, updated *models.TodoList) *tg.Updates {
	var pm map[string]any
	if json.Unmarshal([]byte(audit.PayloadJSON), &pm) == nil && pm != nil {
		pm["todo"] = updated
		pm["text"] = "📋 " + updated.Title
		if b, err := json.Marshal(pm); err == nil {
			_ = g.store.MarkMessageEdited(ctx, audit.MessageID, string(b), audit.EditHistoryJSON)
			audit.PayloadJSON = string(b)
		}
	}
	var pts int
	if audit.ChannelType == models.ChannelTypeGroup {
		pts = g.nextChannelPts(audit.ChannelID)
		g.markOriginSession("todo:"+audit.MessageID, originKey, pts)
	} else {
		pts = g.nextUserPts(me.UID)
		g.markOriginSession("todo:"+audit.MessageID, originKey, 0)
	}
	if g.hub != nil {
		evBytes, _ := json.Marshal(map[string]any{
			"type":              models.MsgTypeTodoUpdate,
			"message_id":        audit.MessageID,
			"target_message_id": audit.MessageID,
			"target_msg_id":     audit.MessageID,
			"todo":              updated,
		})
		ev := wshub.Event{
			Type:        "todo.updated",
			ChannelID:   audit.ChannelID,
			ChannelType: audit.ChannelType,
			FromUID:     me.UID,
			Payload:     evBytes,
			Timestamp:   time.Now().UnixMilli(),
		}
		if audit.ChannelType == models.ChannelTypeGroup {
			g.hub.PushToUIDs(g.groupMemberUIDs(ctx, audit.ChannelID, nil), ev)
		} else {
			otherUID := peerUIDFromAuditKey(me.UID, audit.ChannelID)
			targets := []string{me.UID}
			if otherUID != "" && otherUID != me.UID {
				targets = append(targets, otherUID)
			}
			g.hub.PushToUIDs(targets, ev)
		}
	}
	msg, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
	var upd tg.UpdateClass
	if audit.ChannelType == models.ChannelTypeGroup {
		upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: pts, PtsCount: 1}
	} else {
		upd = &tg.UpdateEditMessage{Message: msg, Pts: pts, PtsCount: 1}
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{upd},
		Users:   us,
		Chats:   cs,
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}
}

func (g *Gateway) buildAllowedSearchKeys(ctx context.Context, uid string) map[string]struct{} {
	if uid == "" || g.store == nil {
		return nil
	}
	allowed := make(map[string]struct{})
	// 1. Caller's Saved Messages
	allowed[fmt.Sprintf("%d:%s", models.ChannelTypePerson, auditChannelKey(uid, uid, models.ChannelTypePerson))] = struct{}{}
	// 2. Caller's contacts (friends)
	if contacts, err := g.store.ListContacts(ctx, uid); err == nil {
		for _, c := range contacts {
			if c.UID != "" {
				allowed[fmt.Sprintf("%d:%s", models.ChannelTypePerson, auditChannelKey(uid, c.UID, models.ChannelTypePerson))] = struct{}{}
			}
		}
	}
	// 3. Caller's active and archived dialogs (includes non-friend DMs like admin greeting)
	for _, archived := range []bool{false, true} {
		if sums, _, err := g.store.ListDialogs(ctx, uid, archived, "", 100); err == nil {
			for _, d := range sums {
				if d.ChannelType == models.ChannelTypeGroup {
					allowed[fmt.Sprintf("%d:%s", models.ChannelTypeGroup, d.ChannelID)] = struct{}{}
				} else if d.ChannelID != "" {
					allowed[fmt.Sprintf("%d:%s", models.ChannelTypePerson, auditChannelKey(uid, d.ChannelID, models.ChannelTypePerson))] = struct{}{}
				}
			}
		}
	}
	// 4. All joined groups (unbounded)
	if gids, err := g.store.ListGroupIDsForUser(ctx, uid); err == nil {
		for _, gid := range gids {
			if gid != "" {
				allowed[fmt.Sprintf("%d:%s", models.ChannelTypeGroup, gid)] = struct{}{}
			}
		}
	}
	return allowed
}

func (g *Gateway) checkCanSend(ctx context.Context, me *models.User, rp *resolvedPeer) error {
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if rp.ChannelType == models.ChannelTypeGroup {
		grp, err := g.store.GetGroup(ctx, rp.TargetID)
		if err != nil || grp == nil {
			return tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.store.IsGroupMember(ctx, rp.TargetID, me.UID) {
			return tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if grp.IsMutedAll && grp.OwnerUID != me.UID && !adminBypass && !g.store.IsGroupAdminOrOwner(ctx, rp.TargetID, me.UID) {
			return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		if g.store.IsGroupMemberMuted(ctx, rp.TargetID, me.UID) && !adminBypass {
			return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		return nil
	}
	if rp.TargetID == me.UID {
		if !settings.Features.AllowSavedMessages && !adminBypass {
			return tgerr.New(403, "SAVED_MESSAGES_DISABLED_BY_ADMIN")
		}
		return nil
	}
	if g.store.IsBlocked(ctx, rp.TargetID, me.UID) {
		return tgerr.New(403, "USER_IS_BLOCKED")
	}
	if !settings.Features.AllowStrangerDM && !adminBypass && !g.store.IsFriend(ctx, me.UID, rp.TargetID) {
		if target, err := g.store.GetUserByUID(ctx, rp.TargetID); err == nil && target != nil && models.IsAdminRole(target.Role) {
			return nil
		}
		return tgerr.New(403, "PEER_STRANGER_DM_DISABLED")
	}
	return nil
}

func (g *Gateway) checkMediaAllowed(ctx context.Context, me *models.User, kind string) error {
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if adminBypass {
		return nil
	}
	switch kind {
	case "image":
		if !settings.Features.AllowSendImage {
			return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
		}
	case "voice":
		if !settings.Features.AllowSendVoice {
			return tgerr.New(403, "CHAT_SEND_VOICES_FORBIDDEN")
		}
	case "video":
		if !settings.Features.AllowSendVideo {
			return tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
		}
	case "file":
		if !settings.Features.AllowSendFile {
			return tgerr.New(403, "CHAT_SEND_DOCS_FORBIDDEN")
		}
	case "sticker":
		if !settings.Features.AllowStickersAndGIF {
			return tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
		}
	}
	return nil
}

func (g *Gateway) persistAndFanoutMessage(
	ctx context.Context,
	originSessionKey sessionKey,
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

	// Assign exact monotonic PTS BEFORE fanout and record origin session + channelPts so
	// onHubEvent skips echoing back to this originating session and uses the exact same PTS for receivers.
	var pts int
	if rp.ChannelType == models.ChannelTypeGroup {
		pts = g.nextChannelPts(rp.ChannelKey)
		g.markOriginSession(msgID, originSessionKey, pts)
	} else {
		pts = g.nextUserPts(me.UID)
		g.markOriginSession(msgID, originSessionKey, 0)
	}

	// Fan out via shared wshub.Hub (delivers to Web Client + other online Desktop sessions!)
	if g.hub != nil {
		_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, rawBytes)
	}

	tgMsg, users, chats := g.mapAuditMessage(ctx, audit, me.UID)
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
		Seq:     0,
	}, true, nil
}

func (g *Gateway) buildMediaPayloadFromInput(
	ctx context.Context,
	me *models.User,
	msgID string,
	caption string,
	mediaIn tg.InputMediaClass,
	nowISO string,
) (int, map[string]any, error) {
	switch media := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto:
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return 0, nil, err
		}
		mf, w, h, err := g.commitInputFile(ctx, me.UID, media.File, "image", "image/jpeg")
		if err != nil {
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		payload := map[string]any{
			"type":          models.MsgTypeImage,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return models.MsgTypeImage, payload, nil

	case *tg.InputMediaPhoto:
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return 0, nil, err
		}
		ip, ok := media.ID.(*tg.InputPhoto)
		if !ok {
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		goFileID := g.idMap.ResolveGoFileID(ip.ID)
		if goFileID == "" {
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		mf, err := g.store.GetMediaFile(ctx, goFileID)
		if err != nil || mf == nil {
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		w, h := g.getMediaDims(mf.FileID)
		payload := map[string]any{
			"type":          models.MsgTypeImage,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return models.MsgTypeImage, payload, nil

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
		if err := g.checkMediaAllowed(ctx, me, kind); err != nil {
			return 0, nil, err
		}
		if kind == "file" && isImageUploadedDocument(media) {
			if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return 0, nil, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		}
		mf, w, h, err := g.commitInputFile(ctx, me.UID, media.File, kind, media.MimeType)
		if err != nil {
			return 0, nil, tgerr.New(400, "FILE_INVALID")
		}
		payload := map[string]any{
			"type":          msgType,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"duration_ms":   durationMS,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return msgType, payload, nil

	case *tg.InputMediaDocument:
		idoc, ok := media.ID.(*tg.InputDocument)
		if !ok {
			return 0, nil, tgerr.New(400, "DOCUMENT_INVALID")
		}
		// 1. Check built-in 60fps Lottie animated .tgs sticker packs first!
		if item, ok := builtinStickerByID[idoc.ID]; ok {
			if err := g.checkMediaAllowed(ctx, me, "sticker"); err != nil {
				return 0, nil, err
			}
			payload := map[string]any{
				"type":          models.MsgTypeSticker,
				"message_id":    msgID,
				"from_uid":      me.UID,
				"from_name":     me.Nickname,
				"from_username": me.Username,
				"text":          item.Emoji,
				"emoji":         item.Emoji,
				"sticker_id":    strconv.FormatInt(item.DocID, 10),
				"sticker_url":   "./stickers/tg_placeholder/" + item.FileName,
				"is_lottie":     true,
				"sent_at":       nowISO,
			}
			return models.MsgTypeSticker, payload, nil
		}
		// 2. Pre-uploaded document reference (via messages.uploadMedia or forward)
		goFileID := g.idMap.ResolveGoFileID(idoc.ID)
		if goFileID == "" {
			return 0, nil, tgerr.New(400, "DOCUMENT_INVALID")
		}
		mf, err := g.store.GetMediaFile(ctx, goFileID)
		if err != nil || mf == nil {
			return 0, nil, tgerr.New(400, "DOCUMENT_INVALID")
		}
		kind := mf.Kind
		msgType := models.MsgTypeFile
		switch kind {
		case "voice":
			msgType = models.MsgTypeVoice
		case "video":
			msgType = models.MsgTypeVideoNote
		case "image":
			msgType = models.MsgTypeImage
		default:
			kind = "file"
		}
		if err := g.checkMediaAllowed(ctx, me, kind); err != nil {
			return 0, nil, err
		}
		if kind == "file" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(mf.MimeType)), "image/") {
			if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return 0, nil, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		}
		w, h := g.getMediaDims(mf.FileID)
		payload := map[string]any{
			"type":          msgType,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           "/api/v1/media/" + mf.FileID,
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return msgType, payload, nil
	}
	return 0, nil, nil
}

func (g *Gateway) handleSendMedia(
	r *reqCtx,
	me *models.User,
	rp *resolvedPeer,
	req *tg.MessagesSendMediaRequest,
) (*tg.Updates, bool, error) {
	ctx := r.ctx
	msgID := uuid.NewString()
	nowISO := time.Now().UTC().Format(time.RFC3339)

	var replyGoID string
	if rt, ok := req.GetReplyTo(); ok {
		if rtm, ok := rt.(*tg.InputReplyToMessage); ok && rtm.ReplyToMsgID > 0 {
			replyGoID = g.idMap.ResolveGoMsgID(rtm.ReplyToMsgID)
		}
	}

	if msgType, payload, err := g.buildMediaPayloadFromInput(ctx, me, msgID, req.Message, req.Media, nowISO); err != nil {
		return nil, true, err
	} else if payload != nil {
		if replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}
		return g.persistAndFanoutMessage(ctx, r.session.key(), me, rp, msgID, msgType, payload, req.RandomID)
	}

	switch media := req.Media.(type) {
	case *tg.InputMediaPoll:
		if !g.isFeatureAllowed(ctx, me, "allow_create_poll") {
			return nil, true, tgerr.New(403, "CHAT_SEND_POLL_FORBIDDEN")
		}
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
		if replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		return g.persistAndFanoutMessage(ctx, r.session.key(), me, rp, msgID, models.MsgTypePoll, payload, req.RandomID)

	case *tg.InputMediaTodo:
		if !g.isFeatureAllowed(ctx, me, "allow_todo_lists") {
			return nil, true, tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
		}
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
		if replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		return g.persistAndFanoutMessage(ctx, r.session.key(), me, rp, msgID, models.MsgTypeTodoList, payload, req.RandomID)

	default:
		// Graceful fallback to caption text
		payload := map[string]any{
			"type":       models.MsgTypeText,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       req.Message,
			"sent_at":    nowISO,
		}
		if replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}
		return g.persistAndFanoutMessage(ctx, r.session.key(), me, rp, msgID, models.MsgTypeText, payload, req.RandomID)
	}
}

func (g *Gateway) handleSendMultiMedia(
	r *reqCtx,
	me *models.User,
	rp *resolvedPeer,
	req *tg.MessagesSendMultiMediaRequest,
) (*tg.Updates, bool, error) {
	ctx := r.ctx
	if len(req.MultiMedia) == 0 {
		return nil, true, tgerr.New(400, "MULTI_MEDIA_EMPTY")
	}

	var replyGoID string
	if rt, ok := req.GetReplyTo(); ok {
		if rtm, ok := rt.(*tg.InputReplyToMessage); ok && rtm.ReplyToMsgID > 0 {
			replyGoID = g.idMap.ResolveGoMsgID(rtm.ReplyToMsgID)
		}
	}

	groupedID := time.Now().UnixNano()
	groupedIDStr := strconv.FormatInt(groupedID, 10)
	nowISO := time.Now().UTC().Format(time.RFC3339)

	var allUpdates []tg.UpdateClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	for i, item := range req.MultiMedia {
		msgID := uuid.NewString()
		msgType, payload, err := g.buildMediaPayloadFromInput(ctx, me, msgID, item.Message, item.Media, nowISO)
		if err != nil {
			return nil, true, err
		}
		if payload == nil {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		// Store grouped_id as decimal string so encoding/json float64 unmarshaling never loses 64-bit precision
		payload["grouped_id"] = groupedIDStr
		if i == 0 && replyGoID != "" {
			payload["reply_to_msg_id"] = replyGoID
		}
		if ents := encodeMessageEntities(item.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}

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

		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.nextChannelPts(rp.ChannelKey)
			g.markOriginSession(msgID, r.session.key(), pts)
		} else {
			pts = g.nextUserPts(me.UID)
			g.markOriginSession(msgID, r.session.key(), 0)
		}

		if g.hub != nil {
			_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, rawBytes)
		}

		tgMsg, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
		collectUsersAndChats(userMap, chatMap, us, cs)
		if item.RandomID != 0 {
			allUpdates = append(allUpdates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: item.RandomID})
		}
		if rp.ChannelType == models.ChannelTypeGroup {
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
		Seq:     0,
	}, true, nil
}

func (g *Gateway) handleForwardMessages(ctx context.Context, originSessionKey sessionKey, me *models.User, req *tg.MessagesForwardMessagesRequest) (*tg.Updates, bool, error) {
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
	if !g.canAccessChannel(ctx, me.UID, fromRP.ChannelKey, fromRP.ChannelType) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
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
	denied := 0

	for i, srcTGMsgID := range req.ID {
		goSrcID := g.idMap.ResolveGoMsgID(srcTGMsgID)
		if goSrcID == "" {
			continue
		}
		srcAudit, err := g.store.GetAuditMessage(ctx, goSrcID)
		if err != nil || srcAudit == nil {
			continue
		}
		// P0-1 IDOR fix: source message MUST belong to fromRP AND caller must have access to its channel.
		if srcAudit.ChannelID != fromRP.ChannelKey || srcAudit.ChannelType != fromRP.ChannelType ||
			!g.canAccessChannel(ctx, me.UID, srcAudit.ChannelID, srcAudit.ChannelType) {
			denied++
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

		var pts int
		if toRP.ChannelType == models.ChannelTypeGroup {
			pts = g.nextChannelPts(toRP.ChannelKey)
			g.markOriginSession(newMsgID, originSessionKey, pts)
		} else {
			pts = g.nextUserPts(me.UID)
			g.markOriginSession(newMsgID, originSessionKey, 0)
		}

		if g.hub != nil {
			_ = g.hub.SendMessage(ctx, me.UID, toRP.TargetID, toRP.ChannelType, rawBytes)
		}

		tgMsg, us, cs := g.mapAuditMessage(ctx, newAudit, me.UID)
		collectUsersAndChats(userMap, chatMap, us, cs)
		if randID != 0 {
			allUpdates = append(allUpdates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: randID})
		}
		if toRP.ChannelType == models.ChannelTypeGroup {
			allUpdates = append(allUpdates, &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		} else {
			allUpdates = append(allUpdates, &tg.UpdateNewMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		}
	}

	if len(allUpdates) == 0 && denied > 0 {
		return nil, true, tgerr.New(403, "MESSAGE_ID_INVALID")
	}

	return &tg.Updates{
		Updates: allUpdates,
		Users:   mapValuesUsers(userMap),
		Chats:   mapValuesChats(chatMap),
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}, true, nil
}

func (g *Gateway) handleBatchDelete(ctx context.Context, me *models.User, groupID string, channelType uint8, tgIDs []int) (*tg.MessagesAffectedMessages, bool, error) {
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if !settings.Features.AllowMessageRecall && !adminBypass {
		return nil, true, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
	}
	if channelType == models.ChannelTypeGroup && groupID != "" {
		if !g.canAccessChannel(ctx, me.UID, groupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
	}
	antiRecallActive := settings.AntiRecallPolicy == models.PolicyAllUsers || settings.AntiRecallPolicy == models.PolicyAdminsOnly
	isSysAdmin := models.IsAdminRole(me.Role)
	groupAdminCache := map[string]bool{}

	type deletedBatch struct {
		channelType uint8
		channelID   string // groupID for group, peerUID for DM
		goIDs       []string
	}
	batches := map[string]*deletedBatch{}
	var deletedGoIDs []string
	denied := 0

	for _, mid := range tgIDs {
		goID := g.idMap.ResolveGoMsgID(mid)
		if goID == "" {
			continue
		}
		audit, err := g.store.GetAuditMessage(ctx, goID)
		if err != nil || audit == nil {
			continue
		}
		// P0-2: if called on a specific channel, message MUST belong to that channel.
		if channelType == models.ChannelTypeGroup && groupID != "" {
			if audit.ChannelType != models.ChannelTypeGroup || audit.ChannelID != groupID {
				denied++
				continue
			}
		}
		// P0-2: caller MUST have access to the message's channel.
		if !g.canAccessChannel(ctx, me.UID, audit.ChannelID, audit.ChannelType) {
			denied++
			continue
		}
		// P0-2: caller MUST be message author, group admin/owner, or system admin.
		allowed := audit.FromUID == me.UID || isSysAdmin
		if !allowed && audit.ChannelType == models.ChannelTypeGroup {
			isMgr, ok := groupAdminCache[audit.ChannelID]
			if !ok {
				isMgr = g.store.IsGroupAdminOrOwner(ctx, audit.ChannelID, me.UID)
				groupAdminCache[audit.ChannelID] = isMgr
			}
			allowed = isMgr
		}
		if !allowed {
			denied++
			continue
		}

		_ = g.store.MarkMessageRecalled(ctx, goID, me.UID)
		deletedGoIDs = append(deletedGoIDs, goID)

		var targetID string
		if audit.ChannelType == models.ChannelTypeGroup {
			targetID = audit.ChannelID
		} else {
			targetID = peerUIDFromAuditKey(me.UID, audit.ChannelID)
			if targetID == "" {
				targetID = me.UID
			}
		}
		bKey := strconv.Itoa(int(audit.ChannelType)) + ":" + targetID
		b := batches[bKey]
		if b == nil {
			b = &deletedBatch{channelType: audit.ChannelType, channelID: targetID}
			batches[bKey] = b
		}
		b.goIDs = append(b.goIDs, goID)
	}

	if len(deletedGoIDs) == 0 && denied > 0 {
		return nil, true, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
	}

	if len(deletedGoIDs) > 0 && g.hub != nil {
		if antiRecallActive {
			// Anti-recall retention: emit MsgTypeRecall (102) with dual target_message_id / target_msg_id keys.
			// updates_bridge.go decides per viewer via AntiRecallPolicy whether to push UpdateEditMessage (retained)
			// or UpdateDeleteMessages/UpdateDeleteChannelMessages (hidden).
			for _, b := range batches {
				for _, goID := range b.goIDs {
					cmd, _ := json.Marshal(map[string]any{
						"type":               models.MsgTypeRecall,
						"target_message_id":  goID,
						"target_msg_id":      goID,
						"recalled_by":        me.UID,
						"anti_recall_policy": settings.AntiRecallPolicy,
					})
					if b.channelID != "" {
						_ = g.hub.SendMessage(ctx, me.UID, b.channelID, b.channelType, cmd)
					}
				}
			}
		} else {
			for _, b := range batches {
				payload, _ := json.Marshal(map[string]any{"message_ids": b.goIDs})
				if b.channelType == models.ChannelTypeGroup && b.channelID != "" {
					memberUIDs := g.groupMemberUIDs(ctx, b.channelID, nil)
					if len(memberUIDs) > 0 {
						g.hub.PushToUIDs(memberUIDs, wshub.Event{
							Type:        "message.deleted",
							ChannelID:   b.channelID,
							ChannelType: models.ChannelTypeGroup,
							FromUID:     me.UID,
							Payload:     payload,
							Timestamp:   time.Now().UnixMilli(),
						})
					}
				} else {
					targets := []string{me.UID}
					if b.channelID != "" && b.channelID != me.UID {
						targets = append(targets, b.channelID)
					}
					g.hub.PushToUIDs(targets, wshub.Event{
						Type:        "message.deleted",
						ChannelID:   b.channelID,
						ChannelType: models.ChannelTypePerson,
						FromUID:     me.UID,
						Payload:     payload,
						Timestamp:   time.Now().UnixMilli(),
					})
				}
			}
		}
	}
	ptsCount := maxInt(len(deletedGoIDs), 1)
	var pts int
	if channelType == models.ChannelTypeGroup && groupID != "" {
		pts = g.addChannelPts(groupID, ptsCount)
	} else {
		pts = g.addUserPts(me.UID, ptsCount)
	}
	return &tg.MessagesAffectedMessages{
		Pts:      pts,
		PtsCount: ptsCount,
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
	if msg.FromUID != me.UID {
		_ = g.store.RecordMessageRead(ctx, msg.MessageID, rp.ChannelKey, rp.ChannelType, me.UID)
	}
	advanced, _ := g.store.UpsertChannelReadState(ctx, rp.ChannelKey, rp.ChannelType, me.UID, msg.MessageID, msg.CreatedAt, msg.FromUID)
	if !advanced || g.hub == nil {
		return
	}
	if sys, err := g.store.GetSettings(ctx); err == nil {
		bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
		if !bypass && !sys.Features.AllowReadReceipts {
			return
		}
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":                models.MsgTypeRead,
		"reader_uid":          me.UID,
		"last_msg_id":         msg.MessageID,
		"last_msg_created_at": msg.CreatedAt.UTC().Format(time.RFC3339),
	})
	_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
}

func (g *Gateway) buildTGDialog(peer tg.PeerClass, topMsgID int, d models.DialogSummary, isGroup bool, channelKey string) *tg.Dialog {
	readInID := 0
	if d.LastReadInboxMsgID != "" {
		readInID = g.idMap.MsgID(d.LastReadInboxMsgID)
	}
	readOutID := 0
	if d.LastReadOutboxMsgID != "" {
		readOutID = g.idMap.MsgID(d.LastReadOutboxMsgID)
	}
	notify := tg.PeerNotifySettings{ShowPreviews: true, Silent: d.IsMuted}
	if d.IsMuted {
		notify.SetMuteUntil(2147483647)
	}
	dlg := &tg.Dialog{
		Peer:            peer,
		TopMessage:      topMsgID,
		ReadInboxMaxID:  readInID,
		ReadOutboxMaxID: readOutID,
		UnreadCount:     d.UnreadCount,
		Pinned:          d.IsPinned,
		UnreadMark:      d.MarkedUnread,
		NotifySettings:  notify,
	}
	if d.IsArchived {
		dlg.SetFolderID(1)
	}
	if d.DraftText != "" {
		dlg.SetDraft(&tg.DraftMessage{Message: d.DraftText, Date: int(time.Now().Unix())})
	}
	if isGroup && channelKey != "" {
		dlg.SetPts(g.currentChannelPts(channelKey))
	}
	return dlg
}

func (g *Gateway) buildDialogsResponse(ctx context.Context, me *models.User, req *tg.MessagesGetDialogsRequest) tg.MessagesDialogsClass {
	if req == nil {
		req = &tg.MessagesGetDialogsRequest{Limit: 100}
	}
	archived := req.FolderID == 1
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 200 {
		limit = 200
	}

	summaries, _, _ := g.store.ListDialogs(ctx, me.UID, archived, "", 500)
	meTG := g.mapUser(ctx, me, me.UID, true)

	type dialogEntry struct {
		dialog   *tg.Dialog
		msg      *tg.Message
		users    []tg.UserClass
		chats    []tg.ChatClass
		peerKey  string
		topMsgID int
		date     int
		pinned   bool
	}
	entries := make([]dialogEntry, 0, len(summaries)+16)
	seenPeers := map[string]struct{}{}

	for _, d := range summaries {
		if req.ExcludePinned && d.IsPinned {
			if d.ChannelType == models.ChannelTypeGroup {
				seenPeers["g:"+d.ChannelID] = struct{}{}
			} else {
				seenPeers["u:"+d.ChannelID] = struct{}{}
			}
			continue
		}
		if d.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(ctx, d.ChannelID)
			if err != nil || grp == nil {
				continue
			}
			ch := g.mapChannel(ctx, grp, me.UID)
			seenPeers["g:"+grp.GroupID] = struct{}{}
			var mappedMsg *tg.Message
			var us []tg.UserClass
			cs := []tg.ChatClass{ch}
			topID := 0
			msgDate := 0
			if d.LastMessage != nil {
				m, mus, mcs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				mappedMsg = m
				topID = m.ID
				msgDate = m.Date
				us = append(us, mus...)
				cs = append(cs, mcs...)
			}
			entries = append(entries, dialogEntry{
				dialog:   g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ID}, topID, d, true, grp.GroupID),
				msg:      mappedMsg,
				users:    us,
				chats:    cs,
				peerKey:  "c:" + strconv.FormatInt(ch.ID, 10),
				topMsgID: topID,
				date:     msgDate,
				pinned:   d.IsPinned,
			})
		} else {
			u, err := g.store.GetUserByUID(ctx, d.ChannelID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
			seenPeers["u:"+u.UID] = struct{}{}
			var mappedMsg *tg.Message
			us := []tg.UserClass{tu}
			var cs []tg.ChatClass
			topID := 0
			msgDate := 0
			if d.LastMessage != nil {
				m, mus, mcs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				mappedMsg = m
				topID = m.ID
				msgDate = m.Date
				us = append(us, mus...)
				cs = append(cs, mcs...)
			}
			entries = append(entries, dialogEntry{
				dialog:   g.buildTGDialog(&tg.PeerUser{UserID: tu.ID}, topID, d, false, ""),
				msg:      mappedMsg,
				users:    us,
				chats:    cs,
				peerKey:  "u:" + strconv.FormatInt(tu.ID, 10),
				topMsgID: topID,
				date:     msgDate,
				pinned:   d.IsPinned,
			})
		}
	}

	// Only append silent contacts/groups to the main (non-archived) folder
	if !archived {
		if contacts, err := g.store.ListContacts(ctx, me.UID); err == nil {
			for _, c := range contacts {
				if _, ok := seenPeers["u:"+c.UID]; ok {
					continue
				}
				if u, err := g.store.GetUserByUID(ctx, c.UID); err == nil && u != nil {
					tu := g.mapUser(ctx, u, me.UID, true)
					entries = append(entries, dialogEntry{
						dialog: &tg.Dialog{
							Peer:           &tg.PeerUser{UserID: tu.ID},
							NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
						},
						users:   []tg.UserClass{tu},
						peerKey: "u:" + strconv.FormatInt(tu.ID, 10),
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
				dlg := &tg.Dialog{
					Peer:           &tg.PeerChannel{ChannelID: ch.ID},
					NotifySettings: tg.PeerNotifySettings{ShowPreviews: true},
				}
				dlg.SetPts(g.currentChannelPts(groups[i].GroupID))
				entries = append(entries, dialogEntry{
					dialog:  dlg,
					chats:   []tg.ChatClass{ch},
					peerKey: "c:" + strconv.FormatInt(ch.ID, 10),
				})
			}
		}
	}

	// Compute pagination start index from OffsetPeer / OffsetDate / OffsetID (P1-17 #1).
	var offsetPeerKey string
	switch p := req.OffsetPeer.(type) {
	case *tg.InputPeerSelf:
		offsetPeerKey = "u:" + strconv.FormatInt(meTG.ID, 10)
	case *tg.InputPeerUser:
		offsetPeerKey = "u:" + strconv.FormatInt(p.UserID, 10)
	case *tg.InputPeerUserFromMessage:
		offsetPeerKey = "u:" + strconv.FormatInt(p.UserID, 10)
	case *tg.InputPeerChannel:
		offsetPeerKey = "c:" + strconv.FormatInt(p.ChannelID, 10)
	case *tg.InputPeerChannelFromMessage:
		offsetPeerKey = "c:" + strconv.FormatInt(p.ChannelID, 10)
	case *tg.InputPeerChat:
		offsetPeerKey = "c:" + strconv.FormatInt(p.ChatID, 10)
	}

	computeOffsetByDateID := func() int {
		idx := 0
		for idx < len(entries) {
			e := entries[idx]
			if req.OffsetDate > 0 {
				if e.pinned {
					idx++
					continue
				}
				if e.date > req.OffsetDate {
					idx++
					continue
				}
				if e.date == req.OffsetDate && (req.OffsetID == 0 || e.topMsgID >= req.OffsetID) {
					idx++
					continue
				}
				break
			}
			if req.OffsetID > 0 {
				if e.topMsgID >= req.OffsetID {
					idx++
					continue
				}
				break
			}
			break
		}
		return idx
	}

	startIdx := 0
	if offsetPeerKey != "" {
		foundPeer := false
		for i, e := range entries {
			if e.peerKey == offsetPeerKey {
				startIdx = i + 1
				foundPeer = true
				break
			}
		}
		if !foundPeer && (req.OffsetDate > 0 || req.OffsetID > 0) {
			startIdx = computeOffsetByDateID()
		}
	} else if req.OffsetDate > 0 || req.OffsetID > 0 {
		startIdx = computeOffsetByDateID()
	}

	if startIdx > len(entries) {
		startIdx = len(entries)
	}
	endIdx := startIdx + limit
	if endIdx > len(entries) {
		endIdx = len(entries)
	}

	dialogs := make([]tg.DialogClass, 0, endIdx-startIdx)
	messages := make([]tg.MessageClass, 0, endIdx-startIdx)
	userMap := map[int64]*tg.User{meTG.ID: meTG}
	chatMap := map[int64]*tg.Channel{}

	for _, e := range entries[startIdx:endIdx] {
		dialogs = append(dialogs, e.dialog)
		if e.msg != nil {
			messages = append(messages, e.msg)
		}
		collectUsersAndChats(userMap, chatMap, e.users, e.chats)
	}

	if startIdx > 0 || endIdx < len(entries) {
		return &tg.MessagesDialogsSlice{
			Count:    len(entries),
			Dialogs:  dialogs,
			Messages: messages,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
	}
	return &tg.MessagesDialogs{
		Dialogs:  dialogs,
		Messages: messages,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) buildPinnedDialogsResponse(ctx context.Context, me *models.User, folderID int) *tg.MessagesPeerDialogs {
	archived := folderID == 1
	summaries, _, _ := g.store.ListDialogs(ctx, me.UID, archived, "", 100)
	var dialogs []tg.DialogClass
	var messages []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	for _, d := range summaries {
		if !d.IsPinned {
			continue
		}
		if d.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(ctx, d.ChannelID)
			if err != nil || grp == nil {
				continue
			}
			ch := g.mapChannel(ctx, grp, me.UID)
			chatMap[ch.ID] = ch
			topID := 0
			if d.LastMessage != nil {
				m, us, cs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				topID = m.ID
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			dialogs = append(dialogs, g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ID}, topID, d, true, grp.GroupID))
		} else {
			u, err := g.store.GetUserByUID(ctx, d.ChannelID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
			userMap[tu.ID] = tu
			topID := 0
			if d.LastMessage != nil {
				m, us, cs := g.mapAuditMessage(ctx, d.LastMessage, me.UID)
				topID = m.ID
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			dialogs = append(dialogs, g.buildTGDialog(&tg.PeerUser{UserID: tu.ID}, topID, d, false, ""))
		}
	}

	return &tg.MessagesPeerDialogs{
		Dialogs:  dialogs,
		Messages: messages,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
		State: tg.UpdatesState{
			Pts:  g.currentUserPts(me.UID),
			Qts:  int(g.qtsCounter.Load()),
			Date: int(time.Now().Unix()),
			Seq:  0,
		},
	}
}

func (g *Gateway) fetchMessagesByInputIDs(ctx context.Context, me *models.User, ids []tg.InputMessageClass, expectedChannelID string, expectedChannelType uint8) *tg.MessagesMessages {
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	for _, in := range ids {
		var msgID int
		switch im := in.(type) {
		case *tg.InputMessageID:
			msgID = im.ID
		case *tg.InputMessageReplyTo:
			msgID = im.ID
		}
		if msgID <= 0 {
			continue
		}
		goID := g.idMap.ResolveGoMsgID(msgID)
		if goID == "" {
			continue
		}
		audit, err := g.store.GetAuditMessage(ctx, goID)
		if err != nil || audit == nil {
			continue
		}
		// P0-1 IDOR fix: verify channel binding (for channels.getMessages) and caller channel membership.
		if expectedChannelID != "" && (audit.ChannelID != expectedChannelID || audit.ChannelType != expectedChannelType) {
			continue
		}
		if !g.canAccessChannel(ctx, me.UID, audit.ChannelID, audit.ChannelType) {
			continue
		}
		m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
		msgs = append(msgs, m)
		collectUsersAndChats(userMap, chatMap, us, cs)
	}
	return &tg.MessagesMessages{
		Messages: msgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) wrapSearchResults(ctx context.Context, me *models.User, found []models.AuditMessage, total int, isChannel bool, channelKey string) bin.Encoder {
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	for i := range found {
		m, us, cs := g.mapAuditMessage(ctx, &found[i], me.UID)
		msgs = append(msgs, m)
		collectUsersAndChats(userMap, chatMap, us, cs)
	}
	if isChannel {
		pts := 100
		if channelKey != "" {
			pts = g.currentChannelPts(channelKey)
		}
		return &tg.MessagesChannelMessages{
			Pts:      pts,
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
	var photo tg.ChatPhotoClass = &tg.ChatPhotoEmpty{}
	if fid := extractMediaFileIDFromURL(grp.AvatarURL); fid != "" {
		photo = &tg.ChatPhoto{
			PhotoID: g.idMap.FileID(fid),
			DCID:    g.dcFromCtx(ctx),
		}
	}
	noForwards := grp.ProtectContent || g.isGlobalProtectContentActiveForViewer(ctx, viewerUID)
	ch := &tg.Channel{
		ID:                chID,
		AccessHash:        g.idMap.AccessHash("channel", chID),
		Title:             grp.Name,
		Username:          grp.PublicUsername,
		Creator:           grp.OwnerUID == viewerUID,
		Megagroup:         !isBroadcast,
		Broadcast:         isBroadcast,
		Noforwards:        noForwards,
		Date:              int(grp.CreatedAt.Unix()),
		ParticipantsCount: memberCnt,
		Photo:             photo,
	}
	if viewerUID != "" && (grp.OwnerUID == viewerUID || g.store.IsGroupAdminOrOwner(ctx, grp.GroupID, viewerUID)) {
		ch.SetAdminRights(tg.ChatAdminRights{
			ChangeInfo:     true,
			PostMessages:   true,
			EditMessages:   true,
			DeleteMessages: true,
			BanUsers:       true,
			InviteUsers:    true,
			PinMessages:    true,
			AddAdmins:      grp.OwnerUID == viewerUID,
			ManageCall:     true,
		})
	}
	if grp.IsMutedAll {
		ch.SetDefaultBannedRights(tg.ChatBannedRights{
			SendMessages: true,
			UntilDate:    2147483647,
		})
	}
	return ch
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
	groupProtectContent := false
	if audit.ChannelType == models.ChannelTypeGroup {
		chID := g.idMap.GroupID(ctx, g.store, audit.ChannelID)
		peerID = &tg.PeerChannel{ChannelID: chID}
		if grp, err := g.store.GetGroup(ctx, audit.ChannelID); err == nil && grp != nil {
			groupProtectContent = grp.ProtectContent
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

	// P1-6: Honor AntiRecallPolicy (all_users / admins_only / disabled) per viewer role!
	settings, _ := g.store.GetSettings(ctx)
	recalledHidden := false
	text, _ := payload["text"].(string)
	if audit.IsRecalled {
		if g.shouldRetainRecalledForViewer(ctx, settings, viewerUID) {
			marker := "🛡️ [对方已尝试撤回 · 发电报防撤回已保留]"
			if !strings.Contains(text, "防撤回已保留") {
				if text != "" {
					text = text + "\n\n" + marker
				} else {
					text = marker
				}
			}
		} else {
			recalledHidden = true
			text = "该消息已撤回"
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
	if g.isGlobalProtectContentActiveForViewer(ctx, viewerUID) || groupProtectContent {
		msg.SetNoforwards(true)
	}
	if audit.ViewsCount > 0 {
		msg.SetViews(audit.ViewsCount)
	}
	if audit.IsEdited {
		editTS := int(audit.CreatedAt.Unix())
		if rawEditedAt, ok := payload["edited_at"]; ok && rawEditedAt != nil {
			switch v := rawEditedAt.(type) {
			case string:
				if parsed, err := time.Parse(time.RFC3339, v); err == nil {
					editTS = int(parsed.Unix())
				}
			case float64:
				if v > 0 {
					editTS = int(v)
				}
			case int64:
				if v > 0 {
					editTS = int(v)
				}
			case int:
				if v > 0 {
					editTS = v
				}
			}
		}
		msg.SetEditDate(editTS)
	}
	if !recalledHidden {
		if ents := decodeMessageEntities(payload["entities"]); len(ents) > 0 {
			msg.SetEntities(ents)
		}
	}
	if reacts := g.buildMessageReactions(ctx, audit.MessageID, viewerUID); len(reacts.Results) > 0 {
		msg.SetReactions(reacts)
	}
	if g.store != nil && audit.ChannelID != "" && audit.MessageID != "" {
		if pins, err := g.store.ListChannelPins(ctx, audit.ChannelID, audit.ChannelType); err == nil {
			for _, p := range pins {
				if p.MessageID == audit.MessageID {
					msg.SetPinned(true)
					break
				}
			}
		}
	}
	if gid := asInt64(payload["grouped_id"]); gid != 0 {
		msg.SetGroupedID(gid)
	}
	if replyGo, _ := payload["reply_to_msg_id"].(string); replyGo != "" {
		if replyNum := g.idMap.MsgID(replyGo); replyNum > 0 {
			msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: replyNum}
		}
	}
	if recalledHidden {
		return msg, users, chats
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

	// Map Media attachments (Photo, File, Voice, Video, Sticker, Poll, TodoList)
	dcID := g.dcFromCtx(ctx)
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
			w := int(asFloat(payload["width"]))
			h := int(asFloat(payload["height"]))
			if w <= 0 || h <= 0 {
				w, h = g.getMediaDims(fileIDStr)
			}
			msg.Media = &tg.MessageMediaPhoto{
				Photo: g.buildPhotoForDC(pid, audit.CreatedAt, w, h, sizeBytes, dcID),
			}
		}
	case models.MsgTypeSticker:
		if item, ok := lookupBuiltinStickerByPayload(payload); ok {
			msg.Media = &tg.MessageMediaDocument{
				Document: g.buildStickerDocument(item, dcID),
			}
			msg.Message = ""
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
					DCID:          dcID,
					Attributes:    attrs,
				},
			}
		}
	case models.MsgTypeAlbum:
		if items, ok := payload["items"].([]any); ok && len(items) > 0 {
			for _, raw := range items {
				if it, ok := raw.(map[string]any); ok {
					fid, _ := it["file_id"].(string)
					if fid == "" {
						if uStr, _ := it["url"].(string); uStr != "" {
							fid = extractMediaFileIDFromURL(uStr)
						}
					}
					if fid != "" {
						pid := g.idMap.FileID(fid)
						w := int(asFloat(it["width"]))
						h := int(asFloat(it["height"]))
						if w <= 0 || h <= 0 {
							w, h = g.getMediaDims(fid)
						}
						sz := int(asFloat(it["size_bytes"]))
						msg.Media = &tg.MessageMediaPhoto{
							Photo: g.buildPhotoForDC(pid, audit.CreatedAt, w, h, sz, dcID),
						}
						break
					}
				}
			}
			if len(items) > 1 {
				suffix := "[相册 · 共 " + strconv.Itoa(len(items)) + " 项]"
				if msg.Message == "" {
					msg.Message = suffix
				} else if !strings.Contains(msg.Message, "[相册") {
					msg.Message = msg.Message + "\n" + suffix
				}
			}
		}
	case models.MsgTypeMergedForward:
		// P1-4: Support BOTH "merged_records" (Web client) and "items" (legacy/MTProto).
		var items []any
		if mr, ok := payload["merged_records"].([]any); ok && len(mr) > 0 {
			items = mr
		} else if it, ok := payload["items"].([]any); ok && len(it) > 0 {
			items = it
		}
		if len(items) > 0 {
			title, _ := payload["title"].(string)
			if title == "" {
				title = "聊天记录"
			}
			var sb strings.Builder
			sb.WriteString("📨 [合并转发 · ")
			sb.WriteString(title)
			sb.WriteString("]\n")
			for i, raw := range items {
				if i >= 12 {
					sb.WriteString("... 共 ")
					sb.WriteString(strconv.Itoa(len(items)))
					sb.WriteString(" 条消息")
					break
				}
				if it, ok := raw.(map[string]any); ok {
					who, _ := it["from_name"].(string)
					if who == "" {
						who, _ = it["sender"].(string)
					}
					body, _ := it["text"].(string)
					if body == "" {
						body, _ = it["content"].(string)
					}
					if who != "" {
						sb.WriteString(who)
						sb.WriteString(": ")
					}
					sb.WriteString(body)
					sb.WriteString("\n")
				}
			}
			msg.Message = strings.TrimSpace(sb.String())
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

func asInt64(v any) int64 {
	switch n := v.(type) {
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return parsed
		}
		return 0
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	default:
		return 0
	}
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

func (g *Gateway) fetchOlderMessages(ctx context.Context, channelKey string, channelType uint8, beforeTS *time.Time, need int) []models.AuditMessage {
	if need <= 0 {
		return nil
	}
	var acc []models.AuditMessage
	curBefore := beforeTS
	for len(acc) < need {
		batchSize := need - len(acc)
		if batchSize > 200 {
			batchSize = 200
		}
		batch, err := g.store.ListChannelMessagesKeyset(ctx, channelKey, channelType, curBefore, nil, batchSize)
		if err != nil || len(batch) == 0 {
			break
		}
		// batch is chronological ASC; prepend older batch in front of newer accumulated items
		acc = append(batch, acc...)
		if len(batch) < batchSize {
			break
		}
		nextTS := batch[0].CreatedAt
		if curBefore != nil && !nextTS.Before(*curBefore) {
			break
		}
		curBefore = &nextTS
	}
	return acc
}

func (g *Gateway) fetchNewerMessages(ctx context.Context, channelKey string, channelType uint8, afterTS *time.Time, need int) []models.AuditMessage {
	if need <= 0 {
		return nil
	}
	var acc []models.AuditMessage
	curAfter := afterTS
	for len(acc) < need {
		batchSize := need - len(acc)
		if batchSize > 200 {
			batchSize = 200
		}
		batch, err := g.store.ListChannelMessagesKeyset(ctx, channelKey, channelType, nil, curAfter, batchSize)
		if err != nil || len(batch) == 0 {
			break
		}
		acc = append(acc, batch...)
		if len(batch) < batchSize {
			break
		}
		nextTS := batch[len(batch)-1].CreatedAt
		if curAfter != nil && !nextTS.After(*curAfter) {
			break
		}
		curAfter = &nextTS
	}
	return acc
}

func (g *Gateway) handleMessagesGetHistory(ctx context.Context, me *models.User, rp *resolvedPeer, req *tg.MessagesGetHistoryRequest) tg.MessagesMessagesClass {
	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	addOffset := req.AddOffset
	if addOffset < -200 {
		addOffset = -200
	}
	if addOffset > 1000 {
		addOffset = 1000
	}

	seen := make(map[string]struct{}, limit+64)
	var rawMsgs []models.AuditMessage
	addBatch := func(batch []models.AuditMessage) {
		for _, m := range batch {
			if _, ok := seen[m.MessageID]; ok {
				continue
			}
			seen[m.MessageID] = struct{}{}
			rawMsgs = append(rawMsgs, m)
		}
	}

	posOffset := addOffset
	if posOffset < 0 {
		posOffset = 0
	}
	negOffset := 0
	if addOffset < 0 {
		negOffset = -addOffset
	}

	anchorFound := false
	switch {
	case req.OffsetID > 0:
		var anchor *models.AuditMessage
		for _, candID := range []int{req.OffsetID, req.OffsetID - 1} {
			if candID <= 0 {
				continue
			}
			if goID := g.idMap.ResolveGoMsgID(candID); goID != "" {
				if m, err := g.store.GetAuditMessage(ctx, goID); err == nil && m != nil &&
					m.ChannelID == rp.ChannelKey && m.ChannelType == rp.ChannelType {
					anchor = m
					break
				}
			}
		}
		if anchor != nil {
			anchorFound = true
			addBatch([]models.AuditMessage{*anchor})
			olderNeed := limit + posOffset + 32
			beforeTS := anchor.CreatedAt.Add(time.Second)
			addBatch(g.fetchOlderMessages(ctx, rp.ChannelKey, rp.ChannelType, &beforeTS, olderNeed))
			if negOffset > 0 {
				newerNeed := negOffset + 32
				afterTS := anchor.CreatedAt.Add(-time.Second)
				addBatch(g.fetchNewerMessages(ctx, rp.ChannelKey, rp.ChannelType, &afterTS, newerNeed))
			}
		} else if req.OffsetID == 1 && negOffset > 0 {
			// tdesktop firstLoadFromTheStart: offset_id=1, add_offset=-loadCount/2
			epoch := time.Unix(0, 0)
			addBatch(g.fetchNewerMessages(ctx, rp.ChannelKey, rp.ChannelType, &epoch, negOffset+limit+32))
		} else {
			need := limit + posOffset + 32
			if need < 200 {
				need = 200
			}
			addBatch(g.fetchOlderMessages(ctx, rp.ChannelKey, rp.ChannelType, nil, need))
		}

	case req.OffsetDate > 0:
		anchorTS := time.Unix(int64(req.OffsetDate), 0)
		beforeTS := anchorTS.Add(time.Second)
		addBatch(g.fetchOlderMessages(ctx, rp.ChannelKey, rp.ChannelType, &beforeTS, limit+posOffset+32))
		if negOffset > 0 {
			afterTS := anchorTS.Add(-time.Second)
			addBatch(g.fetchNewerMessages(ctx, rp.ChannelKey, rp.ChannelType, &afterTS, negOffset+32))
		}

	default:
		need := limit + posOffset + 16
		addBatch(g.fetchOlderMessages(ctx, rp.ChannelKey, rp.ChannelType, nil, need))
	}

	// Sort chronologically ASC before mapping so any previously unseen messages receive monotonic IDs
	sort.Slice(rawMsgs, func(i, j int) bool {
		if !rawMsgs[i].CreatedAt.Equal(rawMsgs[j].CreatedAt) {
			return rawMsgs[i].CreatedAt.Before(rawMsgs[j].CreatedAt)
		}
		return rawMsgs[i].MessageID < rawMsgs[j].MessageID
	})

	type mappedItem struct {
		msg   *tg.Message
		users []tg.UserClass
		chats []tg.ChatClass
	}
	items := make([]mappedItem, 0, len(rawMsgs))
	for i := range rawMsgs {
		m, us, cs := g.mapAuditMessage(ctx, &rawMsgs[i], me.UID)
		items = append(items, mappedItem{msg: m, users: us, chats: cs})
	}
	// Sort newest-first (ID DESC) per MTProto messages.getHistory specification
	sort.Slice(items, func(i, j int) bool {
		return items[i].msg.ID > items[j].msg.ID
	})

	anchorIdx := 0
	if req.OffsetID > 0 {
		anchorIdx = len(items)
		for i, it := range items {
			if it.msg.ID < req.OffsetID {
				anchorIdx = i
				break
			}
		}
	} else if req.OffsetDate > 0 {
		anchorIdx = len(items)
		for i, it := range items {
			if it.msg.Date < req.OffsetDate {
				anchorIdx = i
				break
			}
		}
	}

	rawStart := anchorIdx + addOffset
	rawEnd := rawStart + limit
	if rawStart < 0 {
		rawStart = 0
	}
	if rawEnd < 0 {
		rawEnd = 0
	}
	if rawStart > len(items) {
		rawStart = len(items)
	}
	if rawEnd > len(items) {
		rawEnd = len(items)
	}
	if rawStart > rawEnd {
		rawStart = rawEnd
	}

	// Stale-anchor recovery: if a client restarted (e.g., after switching language pack) and
	// requested an "around" load (-limit < add_offset < 0) using an outdated/deleted OffsetID
	// that yielded an empty slice even though the channel has history, return the latest page
	// instead of locking the chat view blank.
	if rawStart == rawEnd && len(items) > 0 && req.OffsetID > 0 && !anchorFound && addOffset < 0 && -addOffset < limit {
		rawStart = 0
		rawEnd = limit
		if rawEnd > len(items) {
			rawEnd = len(items)
		}
	}

	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	out := make([]tg.MessageClass, 0, rawEnd-rawStart)
	for i := rawStart; i < rawEnd; i++ {
		m := items[i].msg
		if req.MinID > 0 && m.ID <= req.MinID {
			continue
		}
		if req.MaxID > 0 && m.ID >= req.MaxID {
			continue
		}
		collectUsersAndChats(userMap, chatMap, items[i].users, items[i].chats)
		out = append(out, m)
	}

	totalCount := len(items)
	if dbTotal, err := g.store.CountChannelMessages(ctx, rp.ChannelKey, rp.ChannelType); err == nil && dbTotal > totalCount {
		totalCount = dbTotal
	}

	if rp.ChannelType == models.ChannelTypeGroup {
		if grp, err := g.store.GetGroup(ctx, rp.TargetID); err == nil && grp != nil {
			ch := g.mapChannel(ctx, grp, me.UID)
			chatMap[ch.ID] = ch
		}
		return &tg.MessagesChannelMessages{
			Pts:      g.currentChannelPts(rp.ChannelKey),
			Count:    totalCount,
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
	}
	if rawStart > 0 || rawEnd < len(items) || len(out) < totalCount {
		return &tg.MessagesMessagesSlice{
			Count:    totalCount,
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
	}
	return &tg.MessagesMessages{
		Messages: out,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

