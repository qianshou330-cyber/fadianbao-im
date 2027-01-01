package mtproto

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"math/big"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func capDedupIntIDs(ids []int, limit int) []int {
	if limit <= 0 {
		limit = maxMTProtoBatchIDs
	}
	out := make([]int, 0, min(len(ids), limit))
	seen := make(map[int]struct{}, min(len(ids), limit))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= limit {
			break
		}
	}
	return out
}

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
		return "photo_video", false, false
	case *tg.InputMessagesFilterDocument:
		return "file", false, false
	case *tg.InputMessagesFilterURL:
		return "link", false, false
	case *tg.InputMessagesFilterGif:
		return "gif", false, false
	case *tg.InputMessagesFilterVoice:
		return "voice", false, false
	case *tg.InputMessagesFilterRoundVideo:
		return "round_video", false, false
	case *tg.InputMessagesFilterRoundVoice:
		return "round_voice", false, false
	case *tg.InputMessagesFilterMusic:
		return "audio", false, false
	case *tg.InputMessagesFilterPoll:
		return "polls", false, false
	case *tg.InputMessagesFilterPinned:
		return "", true, false
	case *tg.InputMessagesFilterChatPhotos:
		return "chat_photos", false, false
	case *tg.InputMessagesFilterMyMentions:
		return "my_mentions", false, false
	case *tg.InputMessagesFilterGeo:
		return "geo", false, false
	case *tg.InputMessagesFilterContacts:
		return "contacts", false, false
	case *tg.InputMessagesFilterPhoneCalls:
		return "phone_calls", false, false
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
		uid, tgID, err := g.checkPeerUserAccessHash(ctx, me, p)
		if err != nil || uid == "" {
			return nil, tgerr.New(400, "PEER_ID_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypePerson,
			TargetID:    uid,
			ChannelKey:  auditChannelKey(me.UID, uid, models.ChannelTypePerson),
			TGPeer:      &tg.PeerUser{UserID: tgID},
		}, nil
	case *tg.InputPeerUserFromMessage:
		uid, tgID, err := g.checkPeerUserAccessHash(ctx, me, p)
		if err != nil || uid == "" {
			return nil, tgerr.New(400, "PEER_ID_INVALID")
		}
		return &resolvedPeer{
			ChannelType: models.ChannelTypePerson,
			TargetID:    uid,
			ChannelKey:  auditChannelKey(me.UID, uid, models.ChannelTypePerson),
			TGPeer:      &tg.PeerUser{UserID: tgID},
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
		if len(req.Peers) > 100 {
			return nil, true, tgerr.New(400, "PEERS_TOO_MANY")
		}
		var dialogs []tg.DialogClass
		var msgs []tg.MessageClass
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG

		summaryByKey := map[string]models.DialogSummary{}
		for _, arch := range []bool{false, true} {
			if sums, _, err := g.store.ListDialogs(r.ctx, me.UID, arch, "", 200); err == nil {
				for _, s := range sums {
					summaryByKey[strconv.Itoa(int(s.ChannelType))+":"+s.ChannelID] = s
				}
			}
		}
		allowDrafts := g.isFeatureAllowed(r.ctx, me, "allow_cloud_drafts")
		aiStyles, _ := g.store.ListUserAIChatStyles(r.ctx, me.UID)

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
			var latest *models.AuditMessage
			if visMsgs, err := g.store.ListChannelMessagesForViewer(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType, 25); err == nil && len(visMsgs) > 0 {
				settings, _ := g.store.GetSettings(r.ctx)
				retainRecalled := g.shouldRetainRecalledForViewer(r.ctx, settings, me.UID)
				for idx := len(visMsgs) - 1; idx >= 0; idx-- {
					cand := visMsgs[idx]
					if cand.IsRecalled && !retainRecalled {
						continue
					}
					cp := cand
					latest = &cp
					break
				}
			}
			if latest != nil {
				m, us, cs := g.mapAuditMessageClass(r.ctx, latest, me.UID)
				topMsgID, _ = msgClassIDAndDate(m)
				msgs = append(msgs, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			if rp.ChannelType == models.ChannelTypeGroup {
				if grp, err := g.store.GetGroup(r.ctx, rp.TargetID); err == nil && grp != nil {
					ch := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[ch.ID] = ch
				}
			} else if u, err := g.store.GetUserByUID(r.ctx, rp.TargetID); err == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, u.UID == me.UID)
				userMap[tu.ID] = tu
			}
			summary := summaryByKey[strconv.Itoa(int(rp.ChannelType))+":"+rp.TargetID]
			if !allowDrafts {
				summary.DraftText = ""
				summary.DraftReplyTo = ""
			}
			if summary.LastReadInboxMsgID == "" || summary.LastReadOutboxMsgID == "" {
				if states, err := g.store.GetChannelReadStates(r.ctx, rp.ChannelKey, rp.ChannelType); err == nil {
					var bestOutAt time.Time
					for _, st := range states {
						if st.UserUID == me.UID {
							if summary.LastReadInboxMsgID == "" {
								summary.LastReadInboxMsgID = st.LastReadMsgID
							}
						} else if st.LastReadMsgID != "" && st.LastReadMsgTS.After(bestOutAt) {
							bestOutAt = st.LastReadMsgTS
							if summary.LastReadOutboxMsgID == "" {
								summary.LastReadOutboxMsgID = st.LastReadMsgID
							}
						}
					}
				}
			}
			isSaved := rp.ChannelType == models.ChannelTypePerson && rp.TargetID == me.UID
			dlg := g.buildTGDialog(rp.TGPeer, topMsgID, summary, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey, isSaved)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", rp.ChannelType, rp.TargetID), aiStyles)
			g.populateDialogUnreadMentions(r.ctx, me, dlg, rp.ChannelKey, rp.ChannelType, isSaved)
			dialogs = append(dialogs, dlg)
		}
		return &tg.MessagesPeerDialogs{
			Dialogs:  dialogs,
			Messages: msgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
			State: tg.UpdatesState{
				Pts:  g.currentUserPts(me.UID),
				Qts:  g.currentUserQts(me.UID),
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
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if r.takeoutID != 0 {
			if tErr := g.checkTakeoutHistoryAllowed(r.ctx, me, r.takeoutID, rp); tErr != nil {
				return nil, true, tErr
			}
		}
		res, hErr := g.handleMessagesGetHistory(r.ctx, me, rp, &req)
		if hErr != nil {
			return nil, true, hErr
		}
		return res, true, nil

	case tg.MessagesHidePeerSettingsBarRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesHidePeerSettingsBarRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if len(req.ID) > maxMTProtoBatchIDs {
			return nil, true, tgerr.New(400, "MESSAGES_TOO_MANY")
		}
		return g.fetchMessagesByInputIDs(r.ctx, me, req.ID, "", 0), true, nil

	case 0x4222fa74: // Android legacy messages.getMessages#4222fa74 id:Vector<int>
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if err := r.buf.ConsumeID(0x4222fa74); err != nil {
			return nil, true, err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return nil, true, err
		}
		if n < 0 || n > maxMTProtoBatchIDs {
			return nil, true, tgerr.New(400, "MESSAGES_TOO_MANY")
		}
		inputIDs := make([]tg.InputMessageClass, 0, n)
		for i := 0; i < n; i++ {
			mid, iErr := r.buf.Int()
			if iErr != nil {
				return nil, true, iErr
			}
			inputIDs = append(inputIDs, &tg.InputMessageID{ID: mid})
		}
		return g.fetchMessagesByInputIDs(r.ctx, me, inputIDs, "", 0), true, nil

	case tg.ChannelsGetMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if len(req.ID) > maxMTProtoBatchIDs {
			return nil, true, tgerr.New(400, "MESSAGES_TOO_MANY")
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		if gid == "" {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canReadChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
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

	case 0x93d7b347: // Android legacy channels.getMessages#93d7b347 channel:InputChannel id:Vector<int>
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if err := r.buf.ConsumeID(0x93d7b347); err != nil {
			return nil, true, err
		}
		channelIn, err := tg.DecodeInputChannel(r.buf)
		if err != nil {
			return nil, true, err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return nil, true, err
		}
		if n < 0 || n > maxMTProtoBatchIDs {
			return nil, true, tgerr.New(400, "MESSAGES_TOO_MANY")
		}
		inputIDs := make([]tg.InputMessageClass, 0, n)
		for i := 0; i < n; i++ {
			mid, iErr := r.buf.Int()
			if iErr != nil {
				return nil, true, iErr
			}
			inputIDs = append(inputIDs, &tg.InputMessageID{ID: mid})
		}
		ic, ok := channelIn.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		if gid == "" {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.canReadChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		chPts := g.currentChannelPts(gid)
		res := g.fetchMessagesByInputIDs(r.ctx, me, inputIDs, gid, models.ChannelTypeGroup)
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
		if err := validateMTProtoMessageAndEntities(req.Message, false, req.Entities); err != nil {
			return nil, true, err
		}
		// A3: Save Quick Reply shortcut message when QuickReplyShortcut is provided
		if qrs, hasQR := req.GetQuickReplyShortcut(); hasQR && qrs != nil {
			if !g.isFeatureAllowed(r.ctx, me, "allow_quick_replies") {
				return nil, true, tgerr.New(403, "QUICK_REPLIES_DISABLED")
			}
			title := ""
			switch qv := qrs.(type) {
			case *tg.InputQuickReplyShortcut:
				title = strings.TrimSpace(qv.Shortcut)
			case *tg.InputQuickReplyShortcutID:
				if list, err := g.store.ListQuickReplies(r.ctx, me.UID); err == nil {
					for _, item := range list {
						if quickReplyShortcutID(item.ID) == qv.ShortcutID {
							title = item.Title
							break
						}
					}
				}
			}
			if title == "" {
				title = "quick"
			}
			qr := &models.QuickReply{
				ID:        "qr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
				OwnerUID:  me.UID,
				Category:  "mtproto",
				Title:     title,
				Content:   req.Message,
				CreatedAt: time.Now(),
			}
			_ = g.store.CreateQuickReply(r.ctx, qr)
			sid := quickReplyShortcutID(qr.ID)
			meTG := g.mapUser(r.ctx, me, me.UID, true)
			m := &tg.Message{
				ID:      sid,
				Out:     true,
				PeerID:  &tg.PeerUser{UserID: meTG.ID},
				FromID:  &tg.PeerUser{UserID: meTG.ID},
				Date:    int(time.Now().Unix()),
				Message: qr.Content,
			}
			m.SetQuickReplyShortcutID(sid)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateQuickReplyMessage{Message: m}},
				Users:   []tg.UserClass{meTG},
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}, true, nil
		}

		upd, sendErr := g.doWithRandomID(r.ctx, me.UID, req.RandomID, func() (tg.UpdatesClass, error) {
			rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
			if err != nil {
				return nil, err
			}
			if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
				return nil, err
			}
			hasLink := messageHasLinkOrTextURL(req.Message, req.Entities)
			if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "text", hasLink); err != nil {
				return nil, err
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
			if rt, ok := req.GetReplyTo(); ok {
				g.applyReplyToPayload(payload, rt, rp.ChannelKey, rp.ChannelType)
			}
			if postID, _ := payload["channel_comment_post_id"].(string); postID != "" {
				if !g.isFeatureAllowed(r.ctx, me, "allow_channel_comments") {
					return nil, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
				}
			}
			if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
				payload["entities"] = ents
			}
			if req.Silent {
				payload["silent"] = true
			}
			if eff, ok := req.GetEffect(); ok && eff != 0 {
				if !g.isFeatureAllowed(r.ctx, me, "allow_message_effects") {
					return nil, tgerr.New(403, "MESSAGE_EFFECTS_DISABLED_BY_ADMIN")
				}
				payload["effect_id"] = strconv.FormatInt(eff, 10)
			}
			if req.NoWebpage {
				payload["no_webpage"] = true
			} else if hasLink && g.isFeatureAllowed(r.ctx, me, "allow_link_preview") {
				if targetURL := extractFirstWebPageURL(req.Message, req.Entities); targetURL != "" {
					if lp, ok := g.fetchAndCacheWebPagePreview(r.ctx, me.UID, targetURL, true, webPageSendTimeout); ok && lp != nil {
						payload["link_preview"] = lp.toPayloadMap()
					}
				}
			}
			if schedDate, ok := req.GetScheduleDate(); ok && schedDate > int(time.Now().Unix()) {
				repeatPeriod, _ := req.GetScheduleRepeatPeriod()
				u, _, sErr := g.scheduleMTProtoMessageWithOptions(r.ctx, me, rp, msgID, models.MsgTypeText, payload, schedDate, req.RandomID, repeatPeriod, req.Silent)
				return u, sErr
			}
			if err := g.checkAndConsumeSlowMode(r.ctx, me, rp); err != nil {
				return nil, err
			}
			u, _, sErr := g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, models.MsgTypeText, payload, req.RandomID)
			if sErr == nil {
				g.maybeSyncChannelCommentFromReply(r.ctx, me, rp, msgID, payload)
			}
			return u, sErr
		})
		return upd, true, sendErr

	case tg.MessagesGetWebPagePreviewRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetWebPagePreviewRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleMessagesGetWebPagePreviewV4618(r.ctx, me, &req, g.sessionDC(r)), true, nil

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

	case legacyMessagesUploadMediaRequestTypeID: // Android legacy messages.uploadMedia#519bc2b1 peer:InputPeer media:InputMedia
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if err := r.buf.ConsumeID(legacyMessagesUploadMediaRequestTypeID); err != nil {
			return nil, true, err
		}
		peer, err := tg.DecodeInputPeer(r.buf)
		if err != nil {
			return nil, true, err
		}
		media, err := tg.DecodeInputMedia(r.buf)
		if err != nil {
			return nil, true, err
		}
		req := tg.MessagesUploadMediaRequest{
			Peer:  peer,
			Media: media,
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
		if err := validateMTProtoMessageAndEntities(req.Message, true, req.Entities); err != nil {
			return nil, true, err
		}
		res, sendErr := g.doWithRandomID(r.ctx, me.UID, req.RandomID, func() (tg.UpdatesClass, error) {
			rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
			if err != nil {
				return nil, err
			}
			if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
				return nil, err
			}
			u, _, sErr := g.handleSendMedia(r, me, rp, &req)
			return u, sErr
		})
		return res, true, sendErr

	case tg.MessagesSendMultiMediaRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSendMultiMediaRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if len(req.MultiMedia) > api.MaxAlbumItems {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
		}
		rids := make([]int64, len(req.MultiMedia))
		for i, item := range req.MultiMedia {
			if err := validateMTProtoMessageAndEntities(item.Message, true, item.Entities); err != nil {
				return nil, true, err
			}
			rids[i] = item.RandomID
		}
		batchRandID := batchRandomIDKey(rids)
		res, sendErr := g.doWithRandomID(r.ctx, me.UID, batchRandID, func() (tg.UpdatesClass, error) {
			rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
			if err != nil {
				return nil, err
			}
			if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
				return nil, err
			}
			u, _, sErr := g.handleSendMultiMedia(r, me, rp, &req)
			return u, sErr
		})
		return res, true, sendErr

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
		batchRandID := batchRandomIDKey(req.RandomID)
		res, sendErr := g.doWithRandomID(r.ctx, me.UID, batchRandID, func() (tg.UpdatesClass, error) {
			u, _, fErr := g.handleForwardMessages(r.ctx, r.session.key(), me, &req)
			if fErr != nil {
				return nil, fErr
			}
			if u != nil {
				return u, nil
			}
			return &tg.Updates{Date: int(time.Now().Unix())}, nil
		})
		return res, true, sendErr

	// Round 17 (R17-D2/D3/D4): Mobile 1v1 Screenshot Notification (Layer 236 + legacy Android constructor 0xc97df020)
	case tg.MessagesSendScreenshotNotificationRequestTypeID:
		var req tg.MessagesSendScreenshotNotificationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		replyTGID := 0
		if rtm, ok := req.ReplyTo.(*tg.InputReplyToMessage); ok && rtm.ReplyToMsgID > 0 {
			replyTGID = rtm.ReplyToMsgID
		}
		return g.handleSendScreenshotNotification(r, req.Peer, replyTGID, req.RandomID)

	case 0xc97df020:
		// Legacy Android messages.sendScreenshotNotification#c97df020 peer:InputPeer reply_to_msg_id:int random_id:long = Updates
		if err := r.buf.ConsumeID(0xc97df020); err != nil {
			return nil, true, err
		}
		peer, err := tg.DecodeInputPeer(r.buf)
		if err != nil {
			return nil, true, err
		}
		replyTGID, err := r.buf.Int()
		if err != nil {
			return nil, true, err
		}
		randomID, err := r.buf.Long()
		if err != nil {
			return nil, true, err
		}
		return g.handleSendScreenshotNotification(r, peer, replyTGID, randomID)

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
		return g.handleBatchDelete(r.ctx, r.session.key(), me, "", models.ChannelTypePerson, req.ID, req.Revoke)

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
		return g.handleBatchDelete(r.ctx, r.session.key(), me, gid, models.ChannelTypeGroup, req.ID, true)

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
		if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) || (rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID))) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.ID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		// Round 27 (P0-SRV-4) + Round 28 (SRV-10): Support editing pending scheduled messages across both sched_ and sch_ prefixes.
		if strings.HasPrefix(goMsgID, "sched_") || strings.HasPrefix(goMsgID, "sch_") || req.Flags.Has(15) {
			return g.handleEditScheduledMessage(r.ctx, me, rp, goMsgID, &req)
		}
		orig, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || orig == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if orig.ChannelID != rp.ChannelKey || orig.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		mediaIn, hasMediaReq := req.GetMedia()
		isClosePollReq := hasMediaReq && isInputMediaPollClosed(mediaIn)
		isGroupAdminClosePoll := isClosePollReq && rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupAdminOrOwner(r.ctx, rp.ChannelKey, me.UID)
		if orig.FromUID != me.UID && !models.IsAdminRole(me.Role) && !isGroupAdminClosePoll {
			if orig.IsRecalled || g.isAuditHiddenForViewer(r.ctx, me.UID, orig, map[string]map[string]struct{}{}, map[string]*time.Time{}) {
				return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
			}
			return nil, true, tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")
		}
		if models.IsScreenshotTakenServiceMessage(orig) {
			return nil, true, tgerr.New(400, "MESSAGE_EDIT_TIME_EXPIRED")
		}
		if me.IsMuted(time.Now()) {
			return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if err := g.checkGroupEditAllowed(r.ctx, me, rp.TargetID); err != nil {
				return nil, true, err
			}
		}
		payload := map[string]any{}
		_ = json.Unmarshal([]byte(orig.PayloadJSON), &payload)

		// S9: Close Poll via messages.editMessage(media=InputMediaPoll{Poll.Closed: true});
		// Round 27 (P0-SRV-4): Support photo/document/geolive replacement with full feature-flag & granular rights enforcement.
		if isClosePollReq {
			if !models.IsAdminRole(me.Role) && (orig.IsRecalled || g.isAuditHiddenForViewer(r.ctx, me.UID, orig, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
				return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
			}
			if orig.MsgType != models.MsgTypePoll {
				return nil, true, tgerr.New(400, "MESSAGE_POLL_INVALID")
			}
			p, pErr := g.resolveBoundAuditPoll(r.ctx, orig, payload)
			if pErr != nil || p == nil {
				return nil, true, tgerr.New(400, "MESSAGE_POLL_INVALID")
			}
			pollCanonCh := mtprotoPollCanonicalChannelID(p)
			if !models.IsAdminRole(me.Role) {
				if pollCanonCh == "" || !g.canAccessChannel(r.ctx, me.UID, pollCanonCh, p.ChannelType) {
					return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
				}
				if p.ChannelType == models.ChannelTypeGroup &&
					(!g.store.IsGroupMember(r.ctx, pollCanonCh, me.UID) || g.store.IsGroupBanned(r.ctx, pollCanonCh, me.UID)) {
					return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
				}
			}
			canClose := p.CreatorUID == me.UID || models.IsAdminRole(me.Role) ||
				(p.ChannelType == models.ChannelTypeGroup && pollCanonCh != "" && g.store.IsGroupAdminOrOwner(r.ctx, pollCanonCh, me.UID))
			if !canClose {
				return nil, true, tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")
			}
			closedPoll, err := g.store.ClosePoll(r.ctx, p.PollID, me.UID)
			if err != nil || closedPoll == nil {
				return nil, true, tgerr.New(400, "POLL_CLOSE_FAILED")
			}
			g.markOriginSession("poll:"+p.PollID, r.session.key(), 0)
			if g.hub != nil {
				cmd, _ := json.Marshal(map[string]any{
					"type":    models.MsgTypePollVote,
					"poll_id": p.PollID,
					"poll":    models.SanitizePollForViewer(closedPoll, "", ""),
				})
				_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
			} else {
				g.broadcastMTProtoPollUpdated(r.ctx, closedPoll)
			}
			tgPoll, tgResults := g.mapPoll(r.ctx, closedPoll, me.UID)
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
		}

		if sys, err := g.store.GetSettings(r.ctx); err == nil {
			bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
			if !bypass && !sys.Features.AllowMessageEdit {
				return nil, true, tgerr.New(403, "MESSAGE_EDIT_TIME_EXPIRED")
			}
		}
		if orig.IsRecalled || (!models.IsAdminRole(me.Role) && g.isAuditHiddenForViewer(r.ctx, me.UID, orig, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}

		nowISO := time.Now().UTC().Format(time.RFC3339)
		origOldText, _ := payload["text"].(string)
		effectiveText := origOldText
		if req.Flags.Has(11) {
			effectiveText = req.Message
		}
		var effectiveEntities []tg.MessageEntityClass
		if req.Flags.Has(3) {
			effectiveEntities = req.Entities
		}
		effEntitiesForCheck := effectiveEntities
		if !req.Flags.Has(3) && !req.Flags.Has(11) {
			effEntitiesForCheck = decodeMessageEntities(payload["entities"])
		}

		mediaReplaced := false
		if hasMediaReq {
			switch mIn := mediaIn.(type) {
			case *tg.InputMediaUploadedPhoto, *tg.InputMediaPhoto, *tg.InputMediaUploadedDocument, *tg.InputMediaDocument:
				hasLink := messageHasLinkOrTextURL(effectiveText, effEntitiesForCheck)
				if hasLink {
					if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "", true); err != nil {
						return nil, true, err
					}
				}
				if err := g.checkInputMediaPreCommitGroup(r.ctx, me, rp, mediaIn); err != nil {
					return nil, true, err
				}
				newMsgType, newMP, mErr := g.buildMediaPayloadFromInput(r.ctx, me, rp, goMsgID, effectiveText, mediaIn, nowISO)
				if mErr != nil {
					return nil, true, mErr
				}
				if newMP == nil {
					return nil, true, tgerr.New(400, "MEDIA_EDIT_INVALID")
				}
				if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, mediaKindFromMsgType(newMsgType, newMP), hasLink); err != nil {
					return nil, true, err
				}
				if err := g.checkPostBuildThumbGroupGuard(r.ctx, me, rp, newMsgType, newMP); err != nil {
					return nil, true, err
				}
				// Preserve immutable original metadata while replacing media fields.
				preserveKeys := []string{
					"message_id", "from_uid", "from_name", "from_username", "sent_at",
					"reply_to_msg_id", "reply_to_tg_msg_id", "reply_to_top_id", "topic_id",
					"reply_quote_text", "reply_quote_entities", "reply_quote_offset",
					"reply_to_story_id", "reply_to_story_go_id", "reply_to_story_peer_uid", "reply_to_story_peer_id",
					"grouped_id", "silent", "effect_id", "entities",
					"fwd_from_uid", "fwd_from_name", "fwd_from_channel_id", "fwd_from_is_broadcast", "fwd_post_author", "fwd_date",
				}
				preserved := make(map[string]any, len(preserveKeys))
				for _, k := range preserveKeys {
					if v, ok := payload[k]; ok {
						preserved[k] = v
					}
				}
				payload = newMP
				for k, v := range preserved {
					payload[k] = v
				}
				if !req.Flags.Has(11) {
					payload["text"] = origOldText
					effectiveText = origOldText
				}
				if newMsgType != orig.MsgType {
					payload["edited_msg_type"] = newMsgType
				} else {
					delete(payload, "edited_msg_type")
				}
				g.consumeDirectUploadMediaFromInputMedia(me.UID, mediaIn)
				mediaReplaced = true

			case *tg.InputMediaGeoLive:
				if !g.isFeatureAllowed(r.ctx, me, "allow_location_share") {
					return nil, true, tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
				}
				existingKind, _ := payload["media_kind"].(string)
				if !strings.EqualFold(strings.TrimSpace(existingKind), "geo_live") {
					return nil, true, tgerr.New(400, "MEDIA_EDIT_INVALID")
				}
				geoMap, _ := payload["geo"].(map[string]any)
				if geoMap == nil {
					geoMap = map[string]any{}
				}
				if gp, ok := mIn.GeoPoint.(*tg.InputGeoPoint); ok && gp != nil {
					if err := validateGeoCoords(gp.Lat, gp.Long); err != nil {
						return nil, true, err
					}
					geoMap["lat"] = gp.Lat
					geoMap["long"] = gp.Long
					if acc, okAcc := gp.GetAccuracyRadius(); okAcc && acc > 0 {
						geoMap["accuracy_radius"] = acc
					}
				}
				if h, okH := mIn.GetHeading(); okH {
					geoMap["heading"] = h
				}
				if p, okP := mIn.GetPeriod(); okP {
					geoMap["period"] = p
				}
				if pr, okPR := mIn.GetProximityNotificationRadius(); okPR {
					geoMap["proximity_notification_radius"] = pr
				}
				if mIn.Stopped {
					geoMap["period"] = 0
					geoMap["stopped"] = true
				}
				if rp.ChannelType == models.ChannelTypeGroup && (req.Flags.Has(11) || req.Flags.Has(3)) {
					if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "", messageHasLinkOrTextURL(effectiveText, effEntitiesForCheck)); err != nil {
						return nil, true, err
					}
				}
				payload["media_kind"] = "geo_live"
				payload["geo"] = geoMap
				mediaReplaced = true

			default:
				return nil, true, tgerr.New(400, "MEDIA_EDIT_INVALID")
			}
		}

		effType := effectiveAuditMsgType(*orig, payload)
		if !mediaReplaced && rp.ChannelType == models.ChannelTypeGroup && (req.Flags.Has(11) || req.Flags.Has(3)) {
			hasLink := messageHasLinkOrTextURL(effectiveText, effEntitiesForCheck)
			editKind := ""
			if effType == models.MsgTypeText && payload["media_kind"] == nil {
				editKind = "text"
			}
			if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, editKind, hasLink); err != nil {
				return nil, true, err
			}
		}
		hasMedia := mediaReplaced || (effType != 0 && effType != models.MsgTypeText) || payload["media_kind"] != nil
		if err := validateMTProtoMessageAndEntities(effectiveText, hasMedia, effectiveEntities); err != nil {
			return nil, true, err
		}

		var hist []map[string]any
		_ = json.Unmarshal([]byte(orig.EditHistoryJSON), &hist)
		if req.Flags.Has(11) || mediaReplaced {
			hist = append(hist, map[string]any{
				"old_text":  origOldText,
				"edited_at": nowISO,
			})
			if len(hist) > api.MaxEditHistoryEntries {
				hist = hist[len(hist)-api.MaxEditHistoryEntries:]
			}
			if req.Flags.Has(11) {
				payload["text"] = req.Message
			}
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
		if req.NoWebpage || mediaReplaced {
			delete(payload, "link_preview")
			payload["no_webpage"] = true
			orig.LinkPreviewJSON = ""
		} else if req.Flags.Has(11) && !hasMedia {
			newLPAttached := false
			if g.isFeatureAllowed(r.ctx, me, "allow_link_preview") {
				if targetURL := extractFirstWebPageURL(req.Message, effEntitiesForCheck); targetURL != "" {
					if lp, ok := g.fetchAndCacheWebPagePreview(r.ctx, me.UID, targetURL, true, webPageSendTimeout); ok && lp != nil {
						lpMap := lp.toPayloadMap()
						payload["link_preview"] = lpMap
						delete(payload, "no_webpage")
						if lpRaw, mErr := json.Marshal(lpMap); mErr == nil {
							orig.LinkPreviewJSON = string(lpRaw)
						}
						newLPAttached = true
					}
				}
			}
			if !newLPAttached {
				delete(payload, "link_preview")
				payload["no_webpage"] = true
				orig.LinkPreviewJSON = ""
			}
		}
		payload["edited_at"] = nowISO
		newBytes, _ := json.Marshal(payload)
		histBytes, _ := json.Marshal(hist)
		_ = g.store.MarkMessageEdited(r.ctx, goMsgID, string(newBytes), string(histBytes))
		if mediaReplaced {
			g.markTTLMediaPayloadFiles(r.ctx, me.UID, payload)
		}
		orig.PayloadJSON = string(newBytes)
		orig.EditHistoryJSON = string(histBytes)
		orig.IsEdited = true

		editVer := g.editSeq.Add(1)
		editOriginKey := fmt.Sprintf("edit:%s:%d", goMsgID, editVer)
		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsMessage(r.ctx, rp.ChannelKey, "edit_message", orig)
			g.markOriginSession(editOriginKey, r.session.key(), pts)
			newStr, _ := payload["text"].(string)
			_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
				GroupID:   rp.TargetID,
				ActorUID:  me.UID,
				Action:    "edit_message",
				MessageID: goMsgID,
				PrevValue: origOldText,
				NewValue:  newStr,
			})
		} else {
			unlock := g.lockUserPush(me.UID)
			pts = g.logUserPtsMessage(r.ctx, me.UID, "edit_message", orig)
			g.markOriginSession(editOriginKey, r.session.key(), pts)
			unlock()
		}
		if g.hub != nil {
			curText, _ := payload["text"].(string)
			origTGID := orig.TGMsgID
			if origTGID <= 0 {
				origTGID = g.idMap.MsgID(goMsgID)
			}
			editEvt := map[string]any{
				"type":              models.MsgTypeEdit,
				"target_message_id": goMsgID,
				"target_msg_id":     goMsgID,
				"tg_msg_id":         origTGID,
				"new_text":          curText,
				"edited_at":         nowISO,
				"operator_uid":      me.UID,
				"edit_ver":          editVer,
			}
			if ents, hasEnts := payload["entities"]; hasEnts {
				editEvt["entities"] = ents
			}
			if mediaReplaced {
				editEvt["media_replaced"] = true
				for _, mk := range []string{"file_id", "url", "file_name", "mime_type", "size_bytes", "width", "height", "media_kind", "geo", "edited_msg_type"} {
					if v, ok := payload[mk]; ok {
						editEvt[mk] = v
					}
				}
			}
			cmd, _ := json.Marshal(editEvt)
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
		advanced := false
		readPts := 0
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			advanced, readPts = g.markReadAndNotify(r.ctx, r.session.key(), me, rp, req.MaxID)
		}
		if advanced {
			if readPts <= 0 {
				readPts = g.currentUserPts(me.UID)
			}
			return &tg.MessagesAffectedMessages{
				Pts:      readPts,
				PtsCount: 1,
			}, true, nil
		}
		return &tg.MessagesAffectedMessages{
			Pts:      g.currentUserPts(me.UID),
			PtsCount: 0,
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
				_, _ = g.markReadAndNotify(r.ctx, r.session.key(), me, &resolvedPeer{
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
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			if me.IsMuted(time.Now()) {
				return &tg.BoolTrue{}, true, nil
			}
			if rp.ChannelType == models.ChannelTypeGroup {
				if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil && !g.isGroupManager(r.ctx, grp, me) {
					if grp.Kind == models.GroupKindChannel || grp.IsMutedAll || g.store.IsGroupMemberMuted(r.ctx, rp.TargetID, me.UID) {
						return &tg.BoolTrue{}, true, nil
					}
				}
			} else if rp.TargetID != me.UID {
				if g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) || g.store.IsBlocked(r.ctx, me.UID, rp.TargetID) {
					return &tg.BoolTrue{}, true, nil
				}
			}
			act, emoji := encodeTypingActionNameR27(req.Action)
			topID, hasTopID := req.GetTopMsgID()
			pm := map[string]any{"from_uid": me.UID, "action": act}
			if hasTopID && topID > 0 {
				pm["top_msg_id"] = topID
			}
			if emoji != "" {
				pm["emoji"] = emoji
			}
			if g.hub != nil {
				tPayload, _ := json.Marshal(pm)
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
			} else {
				// Direct MTProto delivery when running standalone gateway without wshub.
				fromID := g.idMap.UserID(r.ctx, g.store, me.UID)
				tgAct := decodeTypingActionClassR27(act, emoji)
				nowSec := int(time.Now().Unix())
				var targetUIDs []string
				if rp.ChannelType == models.ChannelTypeGroup {
					targetUIDs = g.groupMemberUIDs(r.ctx, rp.TargetID, nil)
				} else if rp.TargetID != me.UID {
					targetUIDs = []string{rp.TargetID}
				}
				if len(targetUIDs) > 0 {
					g.pushUpdatesToUsers(targetUIDs, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
						if viewerUID == me.UID {
							return nil
						}
						if rp.ChannelType == models.ChannelTypeGroup {
							upd := &tg.UpdateChannelUserTyping{
								ChannelID: g.idMap.GroupID(sessCtx, g.store, rp.TargetID),
								FromID:    &tg.PeerUser{UserID: fromID},
								Action:    tgAct,
							}
							if hasTopID && topID > 0 {
								upd.SetTopMsgID(topID)
							}
							return &tg.UpdateShort{Update: upd, Date: nowSec}
						}
						upd := &tg.UpdateUserTyping{UserID: fromID, Action: tgAct}
						if hasTopID && topID > 0 {
							upd.SetTopMsgID(topID)
						}
						return &tg.UpdateShort{Update: upd, Date: nowSec}
					})
				}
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
		if me.IsMuted(time.Now()) {
			return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil && !g.isGroupManager(r.ctx, grp, me) {
				if grp.IsMutedAll || g.store.IsGroupMemberMuted(r.ctx, rp.TargetID, me.UID) {
					return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
				}
			}
		} else if rp.TargetID != me.UID && g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) {
			return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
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
			if rk, ok := encodeReactionKey(rItem); ok {
				desired[rk] = true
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
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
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
			settings, _ := g.store.GetSettings(r.ctx)
			retainRecalled := g.shouldRetainRecalledForViewer(r.ctx, settings, me.UID)
			hiddenCache := map[string]map[string]struct{}{}
			clearCache := map[string]*time.Time{}
			qLower := strings.ToLower(strings.TrimSpace(req.Q))
			var pinnedMsgs []models.AuditMessage
			for _, p := range pins {
				if am, err := g.store.GetAuditMessage(r.ctx, p.MessageID); err == nil && am != nil {
					if am.ChannelID != rp.ChannelKey || am.ChannelType != rp.ChannelType {
						continue
					}
					if am.IsRecalled && !retainRecalled {
						continue
					}
					if g.isAuditHiddenForViewer(r.ctx, me.UID, am, hiddenCache, clearCache) {
						continue
					}
					tgID := am.TGMsgID
					if tgID <= 0 {
						tgID = g.idMap.MsgID(am.MessageID)
					}
					if req.OffsetID > 0 && tgID >= req.OffsetID {
						continue
					}
					if req.MaxID > 0 && tgID >= req.MaxID {
						continue
					}
					if req.MinID > 0 && tgID <= req.MinID {
						continue
					}
					if req.MinDate > 0 && int(am.CreatedAt.Unix()) < req.MinDate {
						continue
					}
					if req.MaxDate > 0 && int(am.CreatedAt.Unix()) > req.MaxDate {
						continue
					}
					if qLower != "" {
						var pm map[string]any
						if json.Unmarshal([]byte(am.PayloadJSON), &pm) == nil && pm != nil {
							hay := strings.ToLower(firstNonEmptyString(pm["text"], pm["content"], pm["caption"], pm["file_name"]))
							if !strings.Contains(hay, qLower) {
								continue
							}
						} else if !strings.Contains(strings.ToLower(am.PayloadJSON), qLower) {
							continue
						}
					}
					pinnedMsgs = append(pinnedMsgs, *am)
				}
			}
			totalPinned := len(pinnedMsgs)
			startIdx := 0
			if req.AddOffset > 0 {
				startIdx = req.AddOffset
				if startIdx > len(pinnedMsgs) {
					startIdx = len(pinnedMsgs)
				}
			}
			endIdx := startIdx + limit
			if endIdx > len(pinnedMsgs) {
				endIdx = len(pinnedMsgs)
			}
			return g.wrapSearchResults(r.ctx, me, pinnedMsgs[startIdx:endIdx], totalPinned, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil
		}
		savedPeerIn, hasSavedPeer := req.GetSavedPeerID()
		savedReactionsIn, hasSavedReact := req.GetSavedReaction()
		topMsgID, hasTopMsg := req.GetTopMsgID()
		needIDBounds := req.MinID > 0 || req.MaxID > 0 || req.AddOffset > 0
		needPostFilter := !isStoreSupportedSearchMediaFilter(mediaFilter) ||
			isMediaFilterAffectedByEditOrPostFilter(mediaFilter) ||
			(hasSavedPeer && savedPeerIn != nil) ||
			(hasSavedReact && len(savedReactionsIn) > 0) ||
			(hasTopMsg && topMsgID > 0) ||
			needIDBounds

		storeMediaFilter := mediaFilter
		if needPostFilter {
			storeMediaFilter = ""
		}
		flt := models.MessageSearchFilter{
			UserUID:     me.UID,
			ChannelKey:  rp.ChannelKey,
			ChannelType: rp.ChannelType,
			Query:       req.Q,
			MediaFilter: storeMediaFilter,
		}
		if req.MinDate > 0 {
			t := time.Unix(int64(req.MinDate), 0)
			flt.MinDate = &t
		}
		if req.MaxDate > 0 {
			t := time.Unix(int64(req.MaxDate), 0)
			flt.MaxDate = &t
		}
		if fromPeer, ok := req.GetFromID(); ok && fromPeer != nil {
			if _, isEmpty := fromPeer.(*tg.InputPeerEmpty); !isEmpty {
				if rp.ChannelType == models.ChannelTypeGroup {
					if grp, _ := g.store.GetGroup(r.ctx, rp.TargetID); grp != nil && grp.Kind == models.GroupKindChannel && !g.isGroupManager(r.ctx, grp, me) {
						// Broadcast channel posts hide author FromID from non-admin subscribers;
						// do not allow user FromID filtering to act as an admin-authorship oracle.
						if fromRP, err := g.resolveInputPeer(r.ctx, me, fromPeer); err != nil || fromRP.ChannelType != models.ChannelTypeGroup || fromRP.TargetID != rp.TargetID {
							return g.wrapSearchResults(r.ctx, me, nil, 0, true, rp.ChannelKey), true, nil
						}
					}
				}
				if fromRP, err := g.resolveInputPeer(r.ctx, me, fromPeer); err == nil && fromRP.ChannelType == models.ChannelTypePerson {
					flt.FromUID = fromRP.TargetID
				}
			}
		}
		if req.OffsetID > 0 {
			if anchorGo := g.idMap.ResolveGoMsgID(req.OffsetID); anchorGo != "" {
				flt.AnchorID = anchorGo
				flt.Direction = "before"
			}
		}
		var found []models.AuditMessage
		var total int
		if needPostFilter {
			found, _, _ = g.searchMessagesV34Paginated(r.ctx, flt, 1000)
			if req.MinID > 0 || req.MaxID > 0 {
				bounded := make([]models.AuditMessage, 0, len(found))
				for i := range found {
					tgID := found[i].TGMsgID
					if tgID <= 0 {
						tgID = g.idMap.MsgID(found[i].MessageID)
					}
					if req.MinID > 0 && tgID <= req.MinID {
						continue
					}
					if req.MaxID > 0 && tgID >= req.MaxID {
						continue
					}
					bounded = append(bounded, found[i])
				}
				found = bounded
			}
			fetchLimit := limit
			if req.AddOffset > 0 {
				fetchLimit = limit + req.AddOffset
			}
			found, total = g.postFilterSearchMessages(r.ctx, me, rp, found, req.Filter, savedPeerIn, hasSavedPeer, savedReactionsIn, topMsgID, hasTopMsg, fetchLimit)
			if req.AddOffset > 0 {
				if req.AddOffset >= len(found) {
					found = nil
				} else {
					found = found[req.AddOffset:]
				}
			}
		} else {
			found, total, _ = g.searchMessagesV34Paginated(r.ctx, flt, limit)
		}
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
		folderID, hasFolder := req.GetFolderID()
		if len(allowed) > 0 && (req.BroadcastsOnly || req.GroupsOnly || req.UsersOnly || hasFolder) {
			filtered := make(map[string]struct{}, len(allowed))
			for key := range allowed {
				isPerson := strings.HasPrefix(key, "p:")
				var peerTarget string
				var peerCT uint8
				if isPerson {
					peerCT = models.ChannelTypePerson
					peerTarget = peerUIDFromAuditKey(me.UID, key)
					if req.BroadcastsOnly || req.GroupsOnly {
						continue
					}
				} else {
					peerCT = models.ChannelTypeGroup
					peerTarget = key
					if req.UsersOnly {
						continue
					}
					if req.BroadcastsOnly || req.GroupsOnly {
						grp, gErr := g.store.GetGroup(r.ctx, key)
						if gErr != nil || grp == nil {
							continue
						}
						isBroadcast := grp.Kind == models.GroupKindChannel
						if req.BroadcastsOnly && !isBroadcast {
							continue
						}
						if req.GroupsOnly && isBroadcast {
							continue
						}
					}
				}
				if hasFolder {
					pref := g.loadChannelPref(r.ctx, me.UID, peerTarget, peerCT)
					wantArchived := folderID == 1
					if pref.IsArchived != wantArchived {
						continue
					}
				}
				filtered[key] = struct{}{}
			}
			allowed = filtered
		}
		if len(allowed) == 0 {
			return &tg.MessagesMessages{}, true, nil
		}
		mediaFilter, _, unsupported := messagesFilterToMediaFilter(req.Filter)
		if unsupported {
			return &tg.MessagesMessages{}, true, nil
		}
		needPostFilter := !isStoreSupportedSearchMediaFilter(mediaFilter) ||
			isMediaFilterAffectedByEditOrPostFilter(mediaFilter)
		storeMediaFilter := mediaFilter
		if needPostFilter {
			storeMediaFilter = ""
		}
		flt := models.MessageSearchFilter{
			UserUID:     me.UID,
			Query:       req.Q,
			MediaFilter: storeMediaFilter,
			AllowedKeys: allowed,
		}
		if req.MinDate > 0 {
			t := time.Unix(int64(req.MinDate), 0)
			flt.MinDate = &t
		}
		if req.MaxDate > 0 {
			t := time.Unix(int64(req.MaxDate), 0)
			flt.MaxDate = &t
		}
		if req.OffsetID > 0 {
			if anchorGo := g.idMap.ResolveGoMsgID(req.OffsetID); anchorGo != "" {
				flt.AnchorID = anchorGo
				flt.Direction = "before"
			}
		}
		var found []models.AuditMessage
		var total int
		if needPostFilter {
			found, _, _ = g.searchMessagesV34Paginated(r.ctx, flt, 1000)
			found, total = g.postFilterSearchMessages(r.ctx, me, nil, found, req.Filter, nil, false, nil, 0, false, limit)
		} else {
			found, total, _ = g.searchMessagesV34Paginated(r.ctx, flt, limit)
		}
		return g.wrapSearchResults(r.ctx, me, found, total, false, ""), true, nil

	// Round 27 (P0-SRV-3): Unread Mentions & Unread Reactions RPCs
	case tg.MessagesGetUnreadMentionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetUnreadMentionsRequest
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
			limit = 50
		}
		list, _ := g.store.ListUnreadMentions(r.ctx, me.UID, me.Username, rp.ChannelKey, rp.ChannelType, 100)
		topID, hasTop := req.GetTopMsgID()
		filtered := g.filterUnreadThreadMessages(r.ctx, rp, list, topID, hasTop, nil, false, req.OffsetID, req.MaxID, req.MinID, me)
		total := len(filtered)
		if len(filtered) > limit {
			filtered = filtered[:limit]
		}
		return g.wrapSearchResults(r.ctx, me, filtered, total, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil

	case tg.MessagesGetUnreadReactionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetUnreadReactionsRequest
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
			limit = 50
		}
		list, _ := g.store.ListUnreadReactions(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType, 100)
		topID, hasTop := req.GetTopMsgID()
		savedPeer, hasSaved := req.GetSavedPeerID()
		filtered := g.filterUnreadThreadMessages(r.ctx, rp, list, topID, hasTop, savedPeer, hasSaved, req.OffsetID, req.MaxID, req.MinID, me)
		total := len(filtered)
		if len(filtered) > limit {
			filtered = filtered[:limit]
		}
		return g.wrapSearchResults(r.ctx, me, filtered, total, rp.ChannelType == models.ChannelTypeGroup, rp.ChannelKey), true, nil

	case tg.MessagesReadMentionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReadMentionsRequest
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
		_ = g.store.MarkMentionsRead(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType)
		pts := g.currentUserPts(me.UID)
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.currentChannelPts(rp.ChannelKey)
		}
		g.pushReadBadgeSyncToOtherSessions(r.ctx, r.session.key(), me.UID, rp, pts)
		return &tg.MessagesAffectedHistory{
			Pts:      pts,
			PtsCount: 0,
			Offset:   0,
		}, true, nil

	case tg.MessagesReadReactionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReadReactionsRequest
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
		_ = g.store.MarkReactionsRead(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType)
		pts := g.currentUserPts(me.UID)
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.currentChannelPts(rp.ChannelKey)
		}
		g.pushReadBadgeSyncToOtherSessions(r.ctx, r.session.key(), me.UID, rp, pts)
		return &tg.MessagesAffectedHistory{
			Pts:      pts,
			PtsCount: 0,
			Offset:   0,
		}, true, nil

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
			if !g.hasGroupAdminRight(r.ctx, grp, me, "pin_messages") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		} else if rp.TargetID != me.UID {
			if me.IsMuted(time.Now()) {
				return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			if g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) {
				return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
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
		isOneSideDM := rp.ChannelType == models.ChannelTypePerson && req.PmOneside && rp.TargetID != me.UID
		if !isOneSideDM {
			if req.Unpin {
				_ = g.store.RemoveChannelPin(r.ctx, rp.ChannelKey, rp.ChannelType, goMsgID)
				if remaining, pErr := g.store.ListChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType); pErr == nil && len(remaining) > 0 {
					latest := remaining[0]
					_ = g.store.SetPinnedMessage(r.ctx, &latest)
				} else {
					_ = g.store.ClearPinnedMessage(r.ctx, rp.ChannelKey, rp.ChannelType)
				}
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
		}
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			pts := g.logChannelPtsPin(r.ctx, rp.ChannelKey, []int{req.ID}, !req.Unpin)
			g.markOriginSession("pin:"+goMsgID, r.session.key(), pts)
			pinAct := "pin"
			if req.Unpin {
				pinAct = "unpin"
			}
			_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
				GroupID:   rp.TargetID,
				ActorUID:  me.UID,
				Action:    pinAct,
				MessageID: goMsgID,
			})
			upd = &tg.UpdatePinnedChannelMessages{
				Pinned:    !req.Unpin,
				ChannelID: g.idMap.GroupID(r.ctx, g.store, rp.TargetID),
				Messages:  []int{req.ID},
				Pts:       pts,
				PtsCount:  1,
			}
		} else {
			if isOneSideDM {
				g.pushDMUpdatesSerialized(r.ctx, []string{me.UID}, r.session.key(), func(sessCtx context.Context, viewerUID string, _ bool) tg.UpdatesClass {
					pts := g.logUserPtsPin(sessCtx, viewerUID, rp.TargetID, []int{req.ID}, !req.Unpin)
					g.markOriginSession("pin:"+goMsgID, r.session.key(), pts)
					upd = &tg.UpdatePinnedMessages{
						Pinned:   !req.Unpin,
						Peer:     rp.TGPeer,
						Messages: []int{req.ID},
						Pts:      pts,
						PtsCount: 1,
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{upd},
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				})
			} else {
				unlock := g.lockUserPush(me.UID)
				pts := g.logUserPtsPin(r.ctx, me.UID, rp.TargetID, []int{req.ID}, !req.Unpin)
				g.markOriginSession("pin:"+goMsgID, r.session.key(), pts)
				unlock()
				upd = &tg.UpdatePinnedMessages{
					Pinned:   !req.Unpin,
					Peer:     rp.TGPeer,
					Messages: []int{req.ID},
					Pts:      pts,
					PtsCount: 1,
				}
			}
		}
		if g.hub != nil && !isOneSideDM {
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
			if !g.hasGroupAdminRight(r.ctx, grp, me, "pin_messages") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		} else if rp.TargetID != "" && rp.TargetID != me.UID {
			if g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) || g.store.IsBlocked(r.ctx, me.UID, rp.TargetID) {
				return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
			}
		}
		var unpinnedTGIDs []int
		var unpinnedGoIDs []string
		if existingPins, pErr := g.store.ListChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType); pErr == nil {
			for _, pm := range existingPins {
				if pm.MessageID != "" {
					unpinnedGoIDs = append(unpinnedGoIDs, pm.MessageID)
				}
				if tid := g.idMap.LookupMsgID(pm.MessageID); tid > 0 {
					unpinnedTGIDs = append(unpinnedTGIDs, tid)
				}
			}
		}
		_ = g.store.ClearAllChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType)
		_ = g.store.ClearPinnedMessage(r.ctx, rp.ChannelKey, rp.ChannelType)
		if len(unpinnedTGIDs) == 0 {
			var curPts int
			if rp.ChannelType == models.ChannelTypeGroup {
				curPts = g.currentChannelPts(rp.ChannelKey)
			} else {
				curPts = g.currentUserPts(me.UID)
			}
			return &tg.MessagesAffectedHistory{
				Pts:      curPts,
				PtsCount: 0,
				Offset:   0,
			}, true, nil
		}
		var pts int
		now := int(time.Now().Unix())
		var wsTargets []string
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsPin(r.ctx, rp.ChannelKey, unpinnedTGIDs, false)
			targets := g.groupMemberUIDs(r.ctx, rp.TargetID, nil)
			wsTargets = targets
			chID := g.idMap.GroupID(r.ctx, g.store, rp.TargetID)
			g.pushUpdatesToUsers(targets, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdatePinnedChannelMessages{
						Pinned:    false,
						ChannelID: chID,
						Messages:  unpinnedTGIDs,
						Pts:       pts,
						PtsCount:  1,
					}},
					Date: now,
				}
			})
		} else {
			targets := []string{me.UID}
			if rp.TargetID != "" && rp.TargetID != me.UID {
				targets = append(targets, rp.TargetID)
			}
			wsTargets = targets
			g.pushDMUpdatesSerialized(r.ctx, targets, r.session.key(), func(pctx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
				otherUID := rp.TargetID
				if viewerUID != me.UID {
					otherUID = me.UID
				}
				uPts := g.logUserPtsPin(pctx, viewerUID, otherUID, unpinnedTGIDs, false)
				if viewerUID == me.UID {
					pts = uPts
				}
				if !hasLive {
					return nil
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdatePinnedMessages{
						Pinned:   false,
						Peer:     &tg.PeerUser{UserID: g.idMap.UserID(pctx, g.store, otherUID)},
						Messages: unpinnedTGIDs,
						Pts:      uPts,
						PtsCount: 1,
					}},
					Date: now,
				}
			})
		}
		if g.hub != nil && len(wsTargets) > 0 {
			evPayload, _ := json.Marshal(map[string]any{
				"action":       "unpin_all",
				"channel_id":   rp.TargetID,
				"channel_type": rp.ChannelType,
				"message_ids":  unpinnedGoIDs,
				"actor_uid":    me.UID,
				"origin":       "mtproto",
			})
			g.hub.PushToUIDs(wsTargets, wshub.Event{
				Type:        "pin.updated",
				ChannelID:   rp.ChannelKey,
				ChannelType: rp.ChannelType,
				FromUID:     me.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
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
		_, hasReplyTo := req.GetReplyTo()
		if !g.isFeatureAllowed(r.ctx, me, "allow_cloud_drafts") {
			if strings.TrimSpace(req.Message) == "" && !hasReplyTo {
				return &tg.BoolTrue{}, true, nil
			}
			return nil, true, tgerr.New(403, "CLOUD_DRAFTS_FORBIDDEN")
		}
		if rp, err := g.resolveInputPeer(r.ctx, me, req.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			replyGoID := ""
			replyTGID := 0
			if rt, ok := req.GetReplyTo(); ok {
				if rtm, ok := rt.(*tg.InputReplyToMessage); ok && rtm.ReplyToMsgID > 0 {
					replyTGID = rtm.ReplyToMsgID
					replyGoID = g.idMap.ResolveGoMsgID(rtm.ReplyToMsgID)
				}
			}
			draftRec := models.UserDraft{
				UserUID:      me.UID,
				ChannelID:    rp.TargetID,
				ChannelType:  rp.ChannelType,
				Text:         req.Message,
				ReplyToMsgID: replyGoID,
			}
			_ = g.store.UpsertDraft(r.ctx, draftRec)
			if g.hub != nil {
				wsPayload, _ := json.Marshal(struct {
					models.UserDraft
					Origin string `json:"origin"`
				}{UserDraft: draftRec, Origin: "mtproto"})
				g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
					Type:        "draft.updated",
					ChannelID:   rp.TargetID,
					ChannelType: rp.ChannelType,
					TargetUID:   me.UID,
					Payload:     wsPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
			// S6: Push UpdateDraftMessage to user's other online MTProto devices
			var draftObj tg.DraftMessageClass
			if strings.TrimSpace(req.Message) == "" && replyTGID == 0 {
				draftObj = &tg.DraftMessageEmpty{}
			} else {
				dm := &tg.DraftMessage{
					Message: req.Message,
					Date:    int(time.Now().Unix()),
				}
				if replyTGID > 0 {
					dm.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyTGID})
				}
				draftObj = dm
			}
			originKey := r.session.key()
			g.mu.RLock()
			var others []*liveSession
			for sk, ls := range g.sessionsByUser[me.UID] {
				if sk != originKey && ls != nil {
					others = append(others, ls)
				}
			}
			g.mu.RUnlock()
			if len(others) > 0 {
				upds := &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateDraftMessage{Peer: rp.TGPeer, Draft: draftObj}},
					Date:    int(time.Now().Unix()),
					Seq:     0,
				}
				for _, ls := range others {
					_ = g.sendEncrypted(r.ctx, ls, proto.MessageFromServer, true, upds)
				}
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetAllDraftsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllDraftsRequest
		_ = req.Decode(r.buf)
		if !g.isFeatureAllowed(r.ctx, me, "allow_cloud_drafts") {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		drafts, _ := g.store.ListDrafts(r.ctx, me.UID)
		aiStyles, _ := g.store.ListUserAIChatStyles(r.ctx, me.UID)
		handledStyleKeys := map[string]bool{}
		var upds []tg.UpdateClass
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		for _, dr := range drafts {
			styleKey := fmt.Sprintf("%d:%s", dr.ChannelType, dr.ChannelID)
			rawStyle := aiStyles[styleKey]
			parsedStyle, hasAIStyle := g.decodeStoredAIChatStyle(rawStyle)
			if strings.TrimSpace(dr.Text) == "" && dr.ReplyToMsgID == "" && !hasAIStyle {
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
					tu := g.mapUser(r.ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
					peer = &tg.PeerUser{UserID: tu.ID}
				}
			}
			if peer == nil {
				continue
			}
			handledStyleKeys[styleKey] = true
			dm := &tg.DraftMessage{
				Message: dr.Text,
				Date:    int(dr.UpdatedAt.Unix()),
			}
			if dm.Date <= 0 {
				dm.Date = int(time.Now().Unix())
			}
			if dr.ReplyToMsgID != "" {
				if replyNum := g.idMap.LookupMsgID(dr.ReplyToMsgID); replyNum > 0 {
					dm.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyNum})
				}
			}
			if hasAIStyle && parsedStyle != nil {
				dm.SetAiStyle(*parsedStyle)
			}
			upds = append(upds, &tg.UpdateDraftMessage{
				Peer:  peer,
				Draft: dm,
			})
		}
		for styleKey, rawStyle := range aiStyles {
			if handledStyleKeys[styleKey] {
				continue
			}
			parsedStyle, ok := g.decodeStoredAIChatStyle(rawStyle)
			if !ok || parsedStyle == nil {
				continue
			}
			parts := strings.SplitN(styleKey, ":", 2)
			if len(parts) != 2 || parts[1] == "" {
				continue
			}
			ctInt, pErr := strconv.Atoi(parts[0])
			if pErr != nil {
				continue
			}
			var peer tg.PeerClass
			if uint8(ctInt) == models.ChannelTypeGroup {
				if grp, gErr := g.store.GetGroup(r.ctx, parts[1]); gErr == nil && grp != nil {
					ch := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[ch.ID] = ch
					peer = &tg.PeerChannel{ChannelID: ch.ID}
				}
			} else {
				if u, uErr := g.store.GetUserByUID(r.ctx, parts[1]); uErr == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
					peer = &tg.PeerUser{UserID: tu.ID}
				}
			}
			if peer == nil {
				continue
			}
			dm := &tg.DraftMessage{
				Message: "",
				Date:    int(time.Now().Unix()),
			}
			dm.SetAiStyle(*parsedStyle)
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

	case tg.MessagesClearAllDraftsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesClearAllDraftsRequest
		_ = req.Decode(r.buf)
		drafts, _ := g.store.ListDrafts(r.ctx, me.UID)
		var clearUpds []tg.UpdateClass
		for _, dr := range drafts {
			if strings.TrimSpace(dr.Text) == "" && dr.ReplyToMsgID == "" {
				continue
			}
			emptyDraft := models.UserDraft{
				UserUID:      me.UID,
				ChannelID:    dr.ChannelID,
				ChannelType:  dr.ChannelType,
				Text:         "",
				ReplyToMsgID: "",
			}
			_ = g.store.UpsertDraft(r.ctx, emptyDraft)
			if g.hub != nil {
				wsPayload, _ := json.Marshal(struct {
					models.UserDraft
					Origin string `json:"origin"`
				}{UserDraft: emptyDraft, Origin: "mtproto"})
				g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
					Type:        "draft.updated",
					ChannelID:   dr.ChannelID,
					ChannelType: dr.ChannelType,
					TargetUID:   me.UID,
					Payload:     wsPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
			var peer tg.PeerClass
			if dr.ChannelType == models.ChannelTypeGroup {
				peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, dr.ChannelID)}
			} else {
				peer = &tg.PeerUser{UserID: g.idMap.UserID(r.ctx, g.store, dr.ChannelID)}
			}
			clearUpds = append(clearUpds, &tg.UpdateDraftMessage{
				Peer:  peer,
				Draft: &tg.DraftMessageEmpty{},
			})
		}
		if len(clearUpds) > 0 {
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: clearUpds,
					Date:    nowSec,
				}
			})
		}
		return &tg.BoolTrue{}, true, nil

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
		ids := req.ID
		if len(ids) > maxMTProtoBatchIDs {
			ids = ids[:maxMTProtoBatchIDs]
		}
		seen := make(map[int64]struct{}, len(ids))
		var chats []tg.ChatClass
		for _, cid := range ids {
			if _, dup := seen[cid]; dup {
				continue
			}
			seen[cid] = struct{}{}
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
		ids := req.ID
		if len(ids) > maxMTProtoBatchIDs {
			ids = ids[:maxMTProtoBatchIDs]
		}
		seen := make(map[int64]struct{}, len(ids))
		var chats []tg.ChatClass
		for _, in := range ids {
			if ic, ok := in.(*tg.InputChannel); ok {
				if _, dup := seen[ic.ChannelID]; dup {
					continue
				}
				seen[ic.ChannelID] = struct{}{}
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
		if !g.canReadChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		memberCnt := grp.MemberCount
		if len(grp.MemberUIDs) > memberCnt {
			memberCnt = len(grp.MemberUIDs)
		}
		var chatPhoto tg.PhotoClass = &tg.PhotoEmpty{ID: 0}
		fid := extractMediaFileIDFromURL(grp.AvatarURL)
		if fid == "" {
			fid = strings.TrimSpace(grp.VideoFileID)
		}
		if fid != "" {
			w, h := g.getMediaDims(fid)
			photo := g.buildAvatarPhotoForDC(g.idMap.FileID(fid), grp.CreatedAt, w, h, 0, g.dcFromCtx(r.ctx))
			videoFID := grp.VideoFileID
			if videoFID == "" {
				if mf, err := g.getMediaFileCached(r.ctx, fid); err == nil && mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
					videoFID = mf.FileID
				}
			}
			if vs := g.buildAvatarVideoSizes(r.ctx, videoFID, grp.VideoStartTS, grp.VideoEmojiMarkup); len(vs) > 0 {
				photo.SetVideoSizes(vs)
			}
			chatPhoto = photo
		}
		pref := g.loadChannelPref(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup)
		notify := tg.PeerNotifySettings{}
		notify.SetShowPreviews(true)
		if pref.MuteUntil != nil {
			if pref.MuteUntil.After(time.Now()) {
				notify.SetSilent(true)
				notify.SetMuteUntil(int(pref.MuteUntil.Unix()))
			} else {
				notify.SetSilent(false)
			}
		} else if pref.IsMuted {
			notify.SetSilent(true)
			notify.SetMuteUntil(2147483647)
		} else {
			notify.SetSilent(false)
		}
		fullChat := &tg.ChannelFull{
			ID:                  ch.ID,
			About:               grp.Description,
			ParticipantsCount:   memberCnt,
			CanViewParticipants: !grp.ParticipantsHidden || g.isGroupManager(r.ctx, grp, me),
			CanSetUsername:      grp.IsActiveOwner(me.UID) || models.IsAdminRole(me.Role),
			NotifySettings:      notify,
			ChatPhoto:           chatPhoto,
			Pts:                 g.currentChannelPts(gid),
		}
		// SRV-07: Return explicit group history_ttl_sec when set; otherwise fall back to global retention days (excluding broadcast channels).
		if grp.HistoryTTLSec > 0 {
			fullChat.SetTTLPeriod(grp.HistoryTTLSec)
		} else if grp.Kind != models.GroupKindChannel {
			days := 3
			if sys, err := g.store.GetSettings(r.ctx); err == nil && sys.GroupMessageRetentionDays > 0 {
				days = sys.GroupMessageRetentionDays
			}
			fullChat.SetTTLPeriod(mtprotoTTLFromDays(days))
		}
		if grp.SlowModeSec > 0 {
			fullChat.SetSlowmodeSeconds(grp.SlowModeSec)
		}
		effectiveTheme := strings.TrimSpace(grp.ThemeEmoticon)
		if effectiveTheme == "" {
			effectiveTheme = strings.TrimSpace(pref.ThemeEmoticon)
		}
		if effectiveTheme != "" {
			fullChat.SetThemeEmoticon(effectiveTheme)
		}
		if wp := g.loadChatWallpaper(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup); wp != nil {
			fullChat.SetWallpaper(wp)
		}
		if g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			if activeCall := g.buildActiveChannelInputGroupCall(r.ctx, gid); activeCall != nil {
				fullChat.SetCall(activeCall)
			}
		}
		userMap := map[int64]*tg.User{}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG
		if g.isGroupManager(r.ctx, grp, me) {
			if pendingReqs, err := g.store.ListGroupJoinRequests(r.ctx, gid, "pending", 10); err == nil && len(pendingReqs) > 0 {
				fullChat.SetRequestsPending(len(pendingReqs))
				var recIDs []int64
				for _, jr := range pendingReqs {
					tgUID := g.idMap.UserID(r.ctx, g.store, jr.UserUID)
					if u, err := g.store.GetUserByUID(r.ctx, jr.UserUID); err == nil && u != nil {
						tu := g.mapUser(r.ctx, u, me.UID, false)
						userMap[tu.ID] = tu
						tgUID = tu.ID
					}
					recIDs = append(recIDs, tgUID)
				}
				fullChat.SetRecentRequesters(recIDs)
			}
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
		if grp.ParticipantsHidden {
			fullChat.SetParticipantsHidden(true)
		}
		if grp.PreHistoryHidden {
			fullChat.SetHiddenPrehistory(true)
		}
		chats := []tg.ChatClass{ch}
		if g.isFeatureAllowed(r.ctx, me, "allow_channel_comments") {
			if linkedGrp := g.resolveValidLinkedDiscussionGroup(r.ctx, grp, me.UID, me.Role); linkedGrp != nil {
				linkedCh := g.mapChannel(r.ctx, linkedGrp, me.UID)
				fullChat.SetLinkedChatID(linkedCh.ID)
				chats = append(chats, linkedCh)
			}
		}
		return &tg.MessagesChatFull{
			FullChat: fullChat,
			Chats:    chats,
			Users:    mapValuesUsers(userMap),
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
		isMgr := g.isGroupManager(r.ctx, grp, me)
		allowViewMembers := isMgr || (!grp.ParticipantsHidden && g.isFeatureAllowed(r.ctx, me, "allow_view_group_members"))
		memberUIDs := g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs)
		visibleUIDs := make([]string, 0, len(memberUIDs))
		for _, mUID := range memberUIDs {
			if !allowViewMembers && mUID != me.UID {
				if !grp.IsActiveOwner(mUID) && !g.store.IsGroupAdminOrOwner(r.ctx, grp.GroupID, mUID) {
					continue
				}
			}
			visibleUIDs = append(visibleUIDs, mUID)
		}

		offset := req.Offset
		if offset < 0 {
			offset = 0
		}
		limit := req.Limit
		if limit <= 0 || limit > 200 {
			limit = 200
		}
		matchQuery := func(u *models.User, q string) bool {
			lq := strings.ToLower(strings.TrimSpace(q))
			if lq == "" {
				return true
			}
			return strings.Contains(strings.ToLower(u.Username), lq) ||
				strings.Contains(strings.ToLower(u.Nickname), lq) ||
				strings.Contains(strings.ToLower(u.UID), lq)
		}

		type partEntry struct {
			part tg.ChannelParticipantClass
			user *tg.User
		}
		entries := make([]partEntry, 0, len(visibleUIDs))
		switch flt := req.Filter.(type) {
		case *tg.ChannelParticipantsKicked:
			if isMgr {
				ownerTGID := g.idMap.UserID(r.ctx, g.store, grp.OwnerUID)
				seenBanned := map[string]bool{}
				for _, bUID := range grp.BannedUIDs {
					if bUID == "" || seenBanned[bUID] {
						continue
					}
					seenBanned[bUID] = true
					u, uErr := g.store.GetUserByUID(r.ctx, bUID)
					if uErr != nil || u == nil || !matchQuery(u, flt.Q) {
						continue
					}
					tu := g.mapUser(r.ctx, u, me.UID, false)
					entries = append(entries, partEntry{
						part: &tg.ChannelParticipantBanned{
							Left:     true,
							Peer:     &tg.PeerUser{UserID: tu.ID},
							KickedBy: ownerTGID,
							Date:     int(grp.CreatedAt.Unix()),
							BannedRights: tg.ChatBannedRights{
								ViewMessages: true,
								UntilDate:    2147483647,
							},
						},
						user: tu,
					})
				}
			}
		case *tg.ChannelParticipantsBanned:
			if isMgr {
				for _, mUID := range visibleUIDs {
					info, _ := g.store.GetGroupMemberInfo(r.ctx, grp.GroupID, mUID)
					if info == nil {
						continue
					}
					if _, restricted := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); !restricted {
						continue
					}
					u, uErr := g.store.GetUserByUID(r.ctx, mUID)
					if uErr != nil || u == nil || !matchQuery(u, flt.Q) {
						continue
					}
					tu := g.mapUser(r.ctx, u, me.UID, false)
					entries = append(entries, partEntry{part: g.mapChannelParticipant(r.ctx, grp, mUID, me, tu), user: tu})
				}
			}
		case *tg.ChannelParticipantsAdmins:
			for _, mUID := range visibleUIDs {
				isAdm := grp.IsActiveOwner(mUID) || g.store.IsGroupAdminOrOwner(r.ctx, grp.GroupID, mUID)
				if !isAdm {
					if info, _ := g.store.GetGroupMemberInfo(r.ctx, grp.GroupID, mUID); info != nil && (info.Role == "owner" || info.Role == "admin") {
						isAdm = true
					}
				}
				if !isAdm {
					continue
				}
				u, uErr := g.store.GetUserByUID(r.ctx, mUID)
				if uErr != nil || u == nil {
					continue
				}
				tu := g.mapUser(r.ctx, u, me.UID, false)
				entries = append(entries, partEntry{part: g.mapChannelParticipant(r.ctx, grp, mUID, me, tu), user: tu})
			}
		case *tg.ChannelParticipantsBots:
			for _, mUID := range visibleUIDs {
				u, uErr := g.store.GetUserByUID(r.ctx, mUID)
				if uErr != nil || u == nil {
					continue
				}
				if !strings.EqualFold(u.Role, "bot") && !strings.HasPrefix(u.UID, "bot_") {
					continue
				}
				tu := g.mapUser(r.ctx, u, me.UID, false)
				entries = append(entries, partEntry{part: g.mapChannelParticipant(r.ctx, grp, mUID, me, tu), user: tu})
			}
		case *tg.ChannelParticipantsSearch:
			for _, mUID := range visibleUIDs {
				u, uErr := g.store.GetUserByUID(r.ctx, mUID)
				if uErr != nil || u == nil || !matchQuery(u, flt.Q) {
					continue
				}
				tu := g.mapUser(r.ctx, u, me.UID, false)
				entries = append(entries, partEntry{part: g.mapChannelParticipant(r.ctx, grp, mUID, me, tu), user: tu})
			}
		default:
			for _, mUID := range visibleUIDs {
				u, uErr := g.store.GetUserByUID(r.ctx, mUID)
				if uErr != nil || u == nil {
					continue
				}
				tu := g.mapUser(r.ctx, u, me.UID, false)
				entries = append(entries, partEntry{part: g.mapChannelParticipant(r.ctx, grp, mUID, me, tu), user: tu})
			}
		}

		totalVisible := len(entries)
		if offset > len(entries) {
			entries = nil
		} else {
			entries = entries[offset:]
			if len(entries) > limit {
				entries = entries[:limit]
			}
		}
		parts := make([]tg.ChannelParticipantClass, 0, len(entries))
		users := make([]tg.UserClass, 0, len(entries))
		for _, e := range entries {
			parts = append(parts, e.part)
			users = append(users, e.user)
		}
		return &tg.ChannelsChannelParticipants{
			Count:        totalVisible,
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
			if req.Forum && !g.isFeatureAllowed(r.ctx, me, "allow_forum_topics") {
				return nil, true, tgerr.New(403, "FORUM_TOPICS_DISABLED_BY_ADMIN")
			}
		}
		kind := models.GroupKindGroup
		if req.Broadcast {
			kind = models.GroupKindChannel
		} else if req.Forum {
			kind = models.GroupKindForum
		}
		grp, svcMsg, chPts, users, fErr := g.finalizeGroupCreation(r.ctx, r.session.key(), me, kind, req.Title, req.About, []string{me.UID})
		if fErr != nil {
			return nil, true, fErr
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		upds := []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}}
		if svcMsg != nil {
			upds = append(upds, &tg.UpdateNewChannelMessage{
				Message:  svcMsg,
				Pts:      chPts,
				PtsCount: 1,
			})
		}
		return &tg.Updates{
			Updates: upds,
			Chats:   []tg.ChatClass{ch},
			Users:   users,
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
		res, invErr := g.handleChannelsInviteToChannel(r.ctx, r.session.key(), me, req.Channel, req.Users)
		return res, true, invErr

	case 0x199f3a6c: // Android legacy channels.inviteToChannel#199f3a6c
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if err := r.buf.ConsumeID(0x199f3a6c); err != nil {
			return nil, true, err
		}
		channelIn, err := tg.DecodeInputChannel(r.buf)
		if err != nil {
			return nil, true, err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return nil, true, err
		}
		if n < 0 || n > 200 {
			return nil, true, tgerr.New(400, "USERS_TOO_MUCH")
		}
		usersIn := make([]tg.InputUserClass, 0, n)
		for i := 0; i < n; i++ {
			iu, uErr := tg.DecodeInputUser(r.buf)
			if uErr != nil {
				return nil, true, uErr
			}
			usersIn = append(usersIn, iu)
		}
		res, invErr := g.handleChannelsInviteToChannel(r.ctx, r.session.key(), me, channelIn, usersIn)
		return res, true, invErr

	// Stickers, Custom Emojis, Fave/Recent, GIFs & @gif Inline Search, ReadMessageContents, Scheduled Messages
	case tg.MessagesGetAllStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetAllStickersRequest
		_ = req.Decode(r.buf)
		sets, hashVal := g.buildAllStickerSetsMerged(r.ctx, me.UID, g.sessionDC(r), false)
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesAllStickersNotModified{}, true, nil
		}
		return &tg.MessagesAllStickers{
			Hash: hashVal,
			Sets: sets,
		}, true, nil

	case tg.MessagesGetStickerSetRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetStickerSetRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if set, ok := g.resolveStickerSetRequest(r.ctx, me.UID, req.Stickerset, g.sessionDC(r)); ok {
			return set, true, nil
		}
		return nil, true, tgerr.New(400, "STICKERSET_INVALID")

	case tg.MessagesGetStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetStickersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		targetEmoji := strings.TrimSpace(req.Emoticon)
		var matched []tg.DocumentClass
		h := fnv.New64a()
		for _, p := range builtinStickerPacks {
			for _, item := range p.Items {
				if targetEmoji == "" || item.Emoji == targetEmoji {
					matched = append(matched, g.buildStickerDocument(item, dcID))
					_, _ = h.Write([]byte(strconv.FormatInt(item.DocID, 10) + ","))
				}
			}
		}
		for _, pack := range g.refreshDBStickerCache(r.ctx, me.UID) {
			if pack.IsCustomEmoji {
				continue
			}
			setID := dbStickerSetID(pack.PackID)
			for _, it := range pack.Items {
				if targetEmoji == "" || strings.TrimSpace(it.Emoji) == targetEmoji {
					ref := dbStickerRef{
						DocID:  dbStickerDocID(pack.PackID, it.ID),
						SetID:  setID,
						PackID: pack.PackID,
						Item:   it,
					}
					matched = append(matched, g.buildDBStickerDocument(r.ctx, ref, dcID))
					_, _ = h.Write([]byte(strconv.FormatInt(ref.DocID, 10) + ","))
				}
			}
		}
		hashVal := int64(h.Sum64()&0x7fffffffffffffff) + 1
		return &tg.MessagesStickers{
			Hash:     hashVal,
			Stickers: matched,
		}, true, nil

	case tg.MessagesGetFeaturedStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFeaturedStickersRequest
		_ = req.Decode(r.buf)
		dcID := g.sessionDC(r)
		covered := g.buildCoveredStickerSets(r.ctx, me.UID, dcID, false, "")
		h := hashCoveredSets(covered)
		if req.Hash != 0 && req.Hash == h {
			return &tg.MessagesFeaturedStickersNotModified{Count: len(covered)}, true, nil
		}
		return &tg.MessagesFeaturedStickers{
			Hash:  h,
			Count: len(covered),
			Sets:  covered,
		}, true, nil

	case tg.MessagesSearchStickerSetsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSearchStickerSetsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		covered := g.buildCoveredStickerSets(r.ctx, me.UID, dcID, false, req.Q)
		return &tg.MessagesFoundStickerSets{
			Hash: hashCoveredSets(covered),
			Sets: covered,
		}, true, nil

	case tg.MessagesGetEmojiStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetEmojiStickersRequest
		_ = req.Decode(r.buf)
		sets, hashVal := g.buildAllStickerSetsMerged(r.ctx, me.UID, g.sessionDC(r), true)
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesAllStickersNotModified{}, true, nil
		}
		return &tg.MessagesAllStickers{
			Hash: hashVal,
			Sets: sets,
		}, true, nil

	case tg.MessagesGetFeaturedEmojiStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFeaturedEmojiStickersRequest
		_ = req.Decode(r.buf)
		dcID := g.sessionDC(r)
		covered := g.buildCoveredStickerSets(r.ctx, me.UID, dcID, true, "")
		h := hashCoveredSets(covered)
		if req.Hash != 0 && req.Hash == h {
			return &tg.MessagesFeaturedStickersNotModified{Count: len(covered)}, true, nil
		}
		return &tg.MessagesFeaturedStickers{
			Hash:  h,
			Count: len(covered),
			Sets:  covered,
		}, true, nil

	case tg.MessagesGetCustomEmojiDocumentsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetCustomEmojiDocumentsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		docs := make([]tg.DocumentClass, 0, len(req.DocumentID))
		for _, docID := range req.DocumentID {
			if doc, ok := g.lookupAnyStickerDocument(r.ctx, me.UID, docID, dcID); ok && doc != nil {
				docs = append(docs, doc)
			}
		}
		return &tg.DocumentClassVector{Elems: docs}, true, nil

	case tg.MessagesGetArchivedStickersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetArchivedStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesArchivedStickers{Count: 0}, true, nil

	case tg.MessagesGetFavedStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFavedStickersRequest
		_ = req.Decode(r.buf)
		dcID := g.sessionDC(r)
		list, _ := g.store.ListUserStickers(r.ctx, me.UID, "fave", 50)
		docs := make([]tg.DocumentClass, 0, len(list))
		packs := make([]tg.StickerPack, 0, len(list))
		h := fnv.New64a()
		for _, us := range list {
			docID, err := strconv.ParseInt(strings.TrimSpace(us.StickerID), 10, 64)
			if err != nil || docID <= 0 {
				continue
			}
			if doc, ok := g.lookupAnyStickerDocument(r.ctx, me.UID, docID, dcID); ok && doc != nil {
				docs = append(docs, doc)
				emo := strings.TrimSpace(us.Emoji)
				if emo == "" {
					emo = "⭐"
				}
				packs = append(packs, tg.StickerPack{Emoticon: emo, Documents: []int64{docID}})
				_, _ = h.Write([]byte(us.StickerID + ","))
			}
		}
		hashVal := int64(h.Sum64()&0x7fffffffffffffff) + 1
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesFavedStickersNotModified{}, true, nil
		}
		return &tg.MessagesFavedStickers{
			Hash:     hashVal,
			Packs:    packs,
			Stickers: docs,
		}, true, nil

	case tg.MessagesFaveStickerRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesFaveStickerRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		idoc, ok := req.ID.(*tg.InputDocument)
		if !ok || idoc.ID <= 0 {
			return nil, true, tgerr.New(400, "STICKER_ID_INVALID")
		}
		sid := strconv.FormatInt(idoc.ID, 10)
		if req.Unfave {
			_ = g.store.DeleteUserSticker(r.ctx, me.UID, "fave", sid)
		} else {
			emo := "⭐"
			if item, ok := builtinStickerByID[idoc.ID]; ok {
				emo = item.Emoji
			}
			_ = g.store.UpsertUserSticker(r.ctx, &models.UserSticker{
				UserUID:   me.UID,
				StickerID: sid,
				Kind:      "fave",
				Emoji:     emo,
				UpdatedAt: time.Now(),
			})
		}
		nowFave := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateFavedStickers{}}, Date: nowFave}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetRecentStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetRecentStickersRequest
		_ = req.Decode(r.buf)
		dcID := g.sessionDC(r)
		list, _ := g.store.ListUserStickers(r.ctx, me.UID, "recent", 50)
		docs := make([]tg.DocumentClass, 0, len(list))
		packs := make([]tg.StickerPack, 0, len(list))
		dates := make([]int, 0, len(list))
		h := fnv.New64a()
		for _, us := range list {
			docID, err := strconv.ParseInt(strings.TrimSpace(us.StickerID), 10, 64)
			if err != nil || docID <= 0 {
				continue
			}
			if doc, ok := g.lookupAnyStickerDocument(r.ctx, me.UID, docID, dcID); ok && doc != nil {
				docs = append(docs, doc)
				emo := strings.TrimSpace(us.Emoji)
				if emo == "" {
					emo = "😊"
				}
				packs = append(packs, tg.StickerPack{Emoticon: emo, Documents: []int64{docID}})
				ts := int(us.UpdatedAt.Unix())
				if ts <= 0 {
					ts = int(time.Now().Unix())
				}
				dates = append(dates, ts)
				_, _ = h.Write([]byte(us.StickerID + ","))
			}
		}
		hashVal := int64(h.Sum64()&0x7fffffffffffffff) + 1
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesRecentStickersNotModified{}, true, nil
		}
		return &tg.MessagesRecentStickers{
			Hash:     hashVal,
			Packs:    packs,
			Stickers: docs,
			Dates:    dates,
		}, true, nil

	case tg.MessagesSaveRecentStickerRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSaveRecentStickerRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		idoc, ok := req.ID.(*tg.InputDocument)
		if !ok || idoc.ID <= 0 {
			return nil, true, tgerr.New(400, "STICKER_ID_INVALID")
		}
		sid := strconv.FormatInt(idoc.ID, 10)
		if req.Unsave {
			_ = g.store.DeleteUserSticker(r.ctx, me.UID, "recent", sid)
		} else {
			emo := "😊"
			if item, ok := builtinStickerByID[idoc.ID]; ok {
				emo = item.Emoji
			}
			_ = g.store.UpsertUserSticker(r.ctx, &models.UserSticker{
				UserUID:   me.UID,
				StickerID: sid,
				Kind:      "recent",
				Emoji:     emo,
				UpdatedAt: time.Now(),
			})
		}
		nowRec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateRecentStickers{}}, Date: nowRec}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesClearRecentStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesClearRecentStickersRequest
		_ = req.Decode(r.buf)
		_ = g.store.ClearUserStickers(r.ctx, me.UID, "recent")
		nowClr := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateRecentStickers{}}, Date: nowClr}
		})
		return &tg.BoolTrue{}, true, nil

	// S8: Saved GIFs & @gif Inline Bot Search
	case tg.MessagesGetSavedGifsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSavedGifsRequest
		_ = req.Decode(r.buf)
		dcID := g.sessionDC(r)
		list, _ := g.store.ListUserGIFs(r.ctx, me.UID, 200)
		gifs := make([]tg.DocumentClass, 0, len(list))
		h := fnv.New64a()
		for _, sg := range list {
			if doc := g.buildSavedGIFDocument(r.ctx, sg, dcID); doc != nil {
				gifs = append(gifs, doc)
				_, _ = h.Write([]byte(sg.GifID + ","))
			}
		}
		hashVal := int64(h.Sum64()&0x7fffffffffffffff) + 1
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesSavedGifsNotModified{}, true, nil
		}
		return &tg.MessagesSavedGifs{
			Hash: hashVal,
			Gifs: gifs,
		}, true, nil

	case tg.MessagesSaveGifRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesSaveGifRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		idoc, ok := req.ID.(*tg.InputDocument)
		if !ok || idoc.ID <= 0 {
			return nil, true, tgerr.New(400, "GIF_ID_INVALID")
		}
		gifID := strconv.FormatInt(idoc.ID, 10)
		var builtinItem *models.SavedGIF
		if bi, ok := lookupBuiltinGIFByDocID(idoc.ID); ok {
			builtinItem = &bi
			gifID = bi.GifID
		} else if goFID := g.idMap.ResolveGoFileID(idoc.ID); goFID != "" {
			gifID = goFID
		}
		if req.Unsave {
			_ = g.store.DeleteUserGIF(r.ctx, me.UID, gifID)
		} else if builtinItem != nil {
			cp := *builtinItem
			cp.UserUID = me.UID
			cp.SavedAt = time.Now()
			_ = g.store.SaveUserGIF(r.ctx, &cp)
		} else {
			mf, authErr := g.authorizeExistingMediaReuse(r.ctx, me, "doc", idoc.ID, idoc.AccessHash, true)
			if authErr != nil {
				return nil, true, authErr
			}
			if !isAuthoritativeGIFMediaFile(mf) {
				return nil, true, tgerr.New(400, "GIF_ID_INVALID")
			}
			w, h := g.getMediaDims(mf.FileID)
			if w <= 0 {
				w = 320
			}
			if h <= 0 {
				h = 240
			}
			_ = g.store.SaveUserGIF(r.ctx, &models.SavedGIF{
				UserUID:   me.UID,
				GifID:     mf.FileID,
				Title:     mf.FileName,
				URL:       "/api/v1/media/" + mf.FileID,
				MimeType:  mf.MimeType,
				Width:     w,
				Height:    h,
				SizeBytes: mf.SizeBytes,
				SavedAt:   time.Now(),
			})
		}
		nowGif := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateSavedGifs{}}, Date: nowGif}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetInlineBotResultsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_gif_search") {
			return &tg.MessagesBotResults{Gallery: true, QueryID: time.Now().UnixNano(), CacheTime: 60}, true, nil
		}
		var req tg.MessagesGetInlineBotResultsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		dcID := g.sessionDC(r)
		q := strings.TrimSpace(req.Query)
		items := api.SearchBuiltinGIFs(q)
		seen := make(map[string]bool, len(items))
		results := make([]tg.BotInlineResultClass, 0, len(items)+8)
		for _, item := range items {
			seen[item.GifID] = true
			doc := g.buildBuiltinGIFDocument(item, dcID)
			res := &tg.BotInlineMediaResult{
				ID:          "builtin:" + item.GifID,
				Type:        "gif",
				SendMessage: &tg.BotInlineMessageMediaAuto{},
			}
			res.SetDocument(doc)
			res.SetTitle(item.Title)
			results = append(results, res)
		}
		// Include user's saved GIFs matching query
		if saved, err := g.store.ListUserGIFs(r.ctx, me.UID, 50); err == nil {
			lq := strings.ToLower(q)
			for _, sg := range saved {
				if seen[sg.GifID] {
					continue
				}
				if lq != "" && !strings.Contains(strings.ToLower(sg.Title+" "+sg.Tags), lq) {
					continue
				}
				if doc := g.buildSavedGIFDocument(r.ctx, sg, dcID); doc != nil {
					res := &tg.BotInlineMediaResult{
						ID:          "saved:" + sg.GifID,
						Type:        "gif",
						SendMessage: &tg.BotInlineMessageMediaAuto{},
					}
					res.SetDocument(doc)
					res.SetTitle(sg.Title)
					results = append(results, res)
				}
			}
		}
		return &tg.MessagesBotResults{
			Gallery:   true,
			QueryID:   time.Now().UnixNano(),
			Results:   results,
			CacheTime: 300,
			Users:     []tg.UserClass{g.virtualGifBotUser(r.ctx)},
		}, true, nil

	case tg.MessagesSendInlineBotResultRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if _, sErr := g.store.GetSettings(r.ctx); sErr != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		var req tg.MessagesSendInlineBotResultRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		if err := g.checkMediaAllowed(r.ctx, me, "gif"); err != nil {
			return nil, true, err
		}
		if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "gif", false); err != nil {
			return nil, true, err
		}
		msgID := uuid.NewString()
		nowISO := time.Now().UTC().Format(time.RFC3339)
		var payload map[string]any
		buildBuiltinGIFPayload := func(bi models.SavedGIF) map[string]any {
			url := "/api/v1/gifs/builtin/" + bi.GifID + ".gif"
			mimeStr := "image/gif"
			fileName := bi.GifID + ".gif"
			sizeBytes := bi.SizeBytes
			if data, _, isMP4, ok := g.lookupBuiltinGIFMediaByDocID(builtinGIFDocID(bi.GifID)); ok && len(data) > 0 {
				sizeBytes = int64(len(data))
				if isMP4 {
					mimeStr = "video/mp4"
					fileName = bi.GifID + ".mp4"
				}
			}
			return map[string]any{
				"type":           models.MsgTypeFile,
				"message_id":     msgID,
				"from_uid":       me.UID,
				"from_name":      me.Nickname,
				"from_username":  me.Username,
				"text":           "",
				"builtin_gif_id": bi.GifID,
				"file_id":        "builtin_" + bi.GifID,
				"url":            url,
				"thumb_url":      url,
				"file_name":      fileName,
				"mime_type":      mimeStr,
				"width":          bi.Width,
				"height":         bi.Height,
				"size_bytes":     sizeBytes,
				"is_animated":    true,
				"sent_at":        nowISO,
			}
		}
		if strings.HasPrefix(req.ID, "builtin:") {
			gid := strings.TrimPrefix(req.ID, "builtin:")
			if bi, ok := lookupBuiltinGIFByID(gid); ok {
				payload = buildBuiltinGIFPayload(bi)
			}
		} else if strings.HasPrefix(req.ID, "saved:") {
			fid := strings.TrimSpace(strings.TrimPrefix(req.ID, "saved:"))
			if bi, ok := lookupBuiltinGIFByID(fid); ok {
				payload = buildBuiltinGIFPayload(bi)
			} else {
				mf, gErr := g.store.GetMediaFile(r.ctx, fid)
				if gErr != nil {
					if !errors.Is(gErr, store.ErrNotFound) {
						return nil, true, tgerr.New(500, "INTERNAL")
					}
					mf = nil
				}
				if mf != nil {
					if err := g.checkTTLMediaReuseBlocked(r.ctx, mf.FileID); err != nil {
						return nil, true, err
					}
					// P0-MTP-1 + R28: Prevent arbitrary media exfiltration or PDF/PNG/video laundering via saved:<file_id>!
					if !isAuthoritativeGIFMediaFile(mf) {
						return nil, true, tgerr.New(403, "MEDIA_INVALID")
					}
					settings, sErr := g.store.GetSettings(r.ctx)
					if sErr != nil {
						return nil, true, tgerr.New(500, "INTERNAL")
					}
					isAdmin := models.IsAdminRole(me.Role)
					isUploader := mf.UploaderUID != "" && mf.UploaderUID == me.UID
					if settings.Features.GlobalProtectContent && !isUploader &&
						!(isAdmin && settings.AdminBypassFlags && !models.IsGlobalNonBypassFlag("global_protect_content")) {
						return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
					}
					savedList, lgErr := g.store.ListUserGIFs(r.ctx, me.UID, 500)
					if lgErr != nil {
						return nil, true, tgerr.New(500, "INTERNAL")
					}
					inSavedGIFs := false
					for _, sg := range savedList {
						if sg.GifID == fid || extractMediaFileIDFromURL(sg.URL) == fid {
							inSavedGIFs = true
							break
						}
					}
					if !inSavedGIFs && !isUploader && !isAdmin {
						canAccess, aErr := g.store.CanUserAccessMediaFile(r.ctx, me.UID, mf.FileID)
						if aErr != nil {
							return nil, true, tgerr.New(500, "INTERNAL")
						}
						if !canAccess {
							return nil, true, tgerr.New(403, "MEDIA_INVALID")
						}
					}
					if !(isAdmin && settings.AdminBypassFlags) {
						isProt, pErr := g.store.IsMediaFileProtectedForUser(r.ctx, me.UID, mf.FileID)
						if pErr != nil {
							return nil, true, tgerr.New(500, "INTERNAL")
						}
						if isProt {
							return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
						}
					}
					w, h := g.getMediaDims(mf.FileID)
					payload = map[string]any{
						"type":          models.MsgTypeFile,
						"message_id":    msgID,
						"from_uid":      me.UID,
						"from_name":     me.Nickname,
						"from_username": me.Username,
						"text":          "",
						"file_id":       mf.FileID,
						"url":           g.signBridgedMediaURL(mf.FileID, ""),
						"file_name":     mf.FileName,
						"mime_type":     mf.MimeType,
						"width":         w,
						"height":        h,
						"size_bytes":    mf.SizeBytes,
						"duration_ms":   mf.DurationMS,
						"is_animated":   true,
						"sent_at":       nowISO,
					}
					if mf.ThumbKey != "" {
						payload["thumb_path"] = mf.ThumbKey
						payload["thumb_url"] = g.signBridgedMediaURL(mf.FileID, "m")
					}
				}
			}
		}
		if payload == nil {
			return nil, true, tgerr.New(400, "RESULT_ID_INVALID")
		}
		if rt, ok := req.GetReplyTo(); ok {
			g.applyReplyToPayload(payload, rt, rp.ChannelKey, rp.ChannelType)
		}
		if req.Silent {
			payload["silent"] = true
		}
		if schedDate, ok := req.GetScheduleDate(); ok && schedDate > int(time.Now().Unix()) {
			return g.scheduleMTProtoMessage(r.ctx, me, rp, msgID, models.MsgTypeFile, payload, schedDate, req.RandomID)
		}
		if err := g.checkAndConsumeSlowMode(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		upd, handled, sendErr := g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, models.MsgTypeFile, payload, req.RandomID)
		if sendErr == nil {
			g.recordSentGIF(r.ctx, me.UID, payload)
		}
		return upd, handled, sendErr

	// Round 27 (P0-SRV-1): Get Broadcast Channel Post Discussion Message
	case tg.MessagesGetDiscussionMessageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_channel_comments") {
			return nil, true, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesGetDiscussionMessageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		bGrp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || bGrp == nil || bGrp.Kind != models.GroupKindChannel {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		discGrp := g.resolveValidLinkedDiscussionGroup(r.ctx, bGrp, "", "")
		if discGrp == nil || discGrp.Kind == models.GroupKindChannel {
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, discGrp.GroupID, me.UID) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		postGoID := g.idMap.ResolveGoMsgID(req.MsgID)
		if postGoID == "" {
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		postAudit, aErr := g.store.GetAuditMessage(r.ctx, postGoID)
		if aErr != nil || postAudit == nil || postAudit.ChannelID != bGrp.GroupID || postAudit.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		bCh := g.mapChannel(r.ctx, bGrp, me.UID)
		discCh := g.mapChannel(r.ctx, discGrp, me.UID)
		replyCount, maxReplyID, recentRepliers, commentUsers := g.computeChannelPostRepliesMeta(r.ctx, me.UID, bGrp, discGrp, postAudit)

		starterMsg, us, _ := g.mapAuditMessage(r.ctx, postAudit, me.UID)
		starterMsg.PeerID = &tg.PeerChannel{ChannelID: discCh.ID}
		starterMsg.FromID = &tg.PeerChannel{ChannelID: bCh.ID}
		starterMsg.Post = false
		mr := tg.MessageReplies{
			Comments:   true,
			Replies:    replyCount,
			RepliesPts: g.currentChannelPts(discGrp.GroupID),
		}
		mr.SetChannelID(discCh.ID)
		if len(recentRepliers) > 0 {
			mr.SetRecentRepliers(recentRepliers)
		}
		if maxReplyID > 0 {
			mr.SetMaxID(maxReplyID)
			mr.SetReadMaxID(maxReplyID)
		}
		starterMsg.SetReplies(mr)

		userMap := map[int64]*tg.User{}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG
		collectUsersAndChats(userMap, nil, us, nil)
		collectUsersAndChats(userMap, nil, commentUsers, nil)

		res := &tg.MessagesDiscussionMessage{
			Messages:    []tg.MessageClass{starterMsg},
			UnreadCount: 0,
			Chats:       []tg.ChatClass{bCh, discCh},
			Users:       mapValuesUsers(userMap),
		}
		if maxReplyID > 0 {
			res.SetMaxID(maxReplyID)
			res.SetReadInboxMaxID(maxReplyID)
			res.SetReadOutboxMaxID(maxReplyID)
		}
		return res, true, nil

	// S6 + Round 27 (P0-SRV-6): Read Message Contents (voice / round video / view-once TTL media hard-burn)
	case tg.MessagesReadMessageContentsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReadMessageContentsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ids := req.ID
		if len(ids) > maxMTProtoBatchIDs {
			ids = ids[:maxMTProtoBatchIDs]
		}
		seen := make(map[int]struct{}, len(ids))
		var readTGIDs []int
		readBySender := map[string][]int{}
		for _, mid := range ids {
			if mid <= 0 {
				continue
			}
			if _, dup := seen[mid]; dup {
				continue
			}
			seen[mid] = struct{}{}
			goID := g.idMap.ResolveGoMsgID(mid)
			if goID == "" {
				continue
			}
			audit, err := g.store.GetAuditMessage(r.ctx, goID)
			if err != nil || audit == nil || !g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) {
				continue
			}
			readTGIDs = append(readTGIDs, mid)
			if audit.FromUID != me.UID {
				_ = g.store.RecordMessageRead(r.ctx, audit.MessageID, audit.ChannelID, audit.ChannelType, me.UID)
				burned, _, burnErr := g.burnTTLMediaIfApplicable(r.ctx, audit)
				if burnErr != nil {
					return nil, true, tgerr.New(500, "INTERNAL")
				}
				g.broadcastContentsReadWS(r.ctx, audit, mid, me.UID, burned)
				if audit.FromUID != "" {
					readBySender[audit.FromUID] = append(readBySender[audit.FromUID], mid)
				}
			}
		}
		if len(readTGIDs) > 0 {
			raw, _ := json.Marshal(ptsLogDeletePayload{TGIDs: readTGIDs})
			now := int(time.Now().Unix())
			var pts int
			g.pushDMUpdatesSerialized(r.ctx, []string{me.UID}, r.session.key(), func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
				pts = g.advanceUserPtsLogged(sessCtx, viewerUID, 1, &models.MTProtoPtsLogEntry{
					Kind:        "read_contents",
					ChannelType: models.ChannelTypePerson,
					PtsCount:    1,
					PayloadJSON: string(raw),
				})
				if !hasLive {
					return nil
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateReadMessagesContents{
						Messages: readTGIDs,
						Pts:      pts,
						PtsCount: 1,
						Date:     now,
					}},
					Date: now,
					Seq:  0,
				}
			})
			// P0-SRV-6: Notify every original sender immediately so view-once burn/open reflects in real time!
			for senderUID, senderMsgIDs := range readBySender {
				if senderUID == "" || senderUID == me.UID || len(senderMsgIDs) == 0 {
					continue
				}
				sRaw, _ := json.Marshal(ptsLogDeletePayload{TGIDs: senderMsgIDs})
				sMsgIDsCopy := append([]int(nil), senderMsgIDs...)
				g.pushDMUpdatesSerialized(r.ctx, []string{senderUID}, sessionKey{}, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
					sPts := g.advanceUserPtsLogged(sessCtx, viewerUID, 1, &models.MTProtoPtsLogEntry{
						Kind:        "read_contents",
						ChannelType: models.ChannelTypePerson,
						PtsCount:    1,
						PayloadJSON: string(sRaw),
					})
					if !hasLive {
						return nil
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateReadMessagesContents{
							Messages: sMsgIDsCopy,
							Pts:      sPts,
							PtsCount: 1,
							Date:     now,
						}},
						Date: now,
						Seq:  0,
					}
				})
			}
			return &tg.MessagesAffectedMessages{
				Pts:      pts,
				PtsCount: 1,
			}, true, nil
		}
		return &tg.MessagesAffectedMessages{
			Pts:      g.currentUserPts(me.UID),
			PtsCount: 0,
		}, true, nil

	case tg.ChannelsReadMessageContentsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsReadMessageContentsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		if gid == "" || !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		ids := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		readTGIDs := make([]int, 0, len(ids))
		notifySenders := make(map[string]bool)
		for _, mid := range ids {
			goID := g.idMap.ResolveGoMsgID(mid)
			if goID == "" {
				continue
			}
			audit, aErr := g.store.GetAuditMessage(r.ctx, goID)
			if aErr != nil || audit == nil || audit.ChannelID != gid || audit.ChannelType != models.ChannelTypeGroup {
				continue
			}
			readTGIDs = append(readTGIDs, mid)
			if audit.FromUID != me.UID {
				_ = g.store.RecordMessageRead(r.ctx, audit.MessageID, audit.ChannelID, audit.ChannelType, me.UID)
				burned, _, burnErr := g.burnTTLMediaIfApplicable(r.ctx, audit)
				if burnErr != nil {
					return nil, true, tgerr.New(500, "INTERNAL")
				}
				g.broadcastContentsReadWS(r.ctx, audit, mid, me.UID, burned)
				if audit.FromUID != "" {
					notifySenders[audit.FromUID] = true
				}
			}
		}
		if len(readTGIDs) > 0 {
			nowSec := int(time.Now().Unix())
			upd := &tg.UpdateChannelReadMessagesContents{
				ChannelID: ic.ChannelID,
				Messages:  readTGIDs,
			}
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Date:    nowSec,
				}
			})
			if len(notifySenders) > 0 {
				senderUIDs := make([]string, 0, len(notifySenders))
				for suid := range notifySenders {
					if suid != me.UID {
						senderUIDs = append(senderUIDs, suid)
					}
				}
				if len(senderUIDs) > 0 {
					g.pushUpdatesToUsers(senderUIDs, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
						return &tg.Updates{
							Updates: []tg.UpdateClass{upd},
							Date:    nowSec,
						}
					})
				}
			}
		}
		return &tg.BoolTrue{}, true, nil

	// S7: Scheduled Messages (getScheduledHistory, getScheduledMessages, sendScheduledMessages, deleteScheduledMessages)
	case tg.MessagesGetScheduledHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetScheduledHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_scheduled_messages") {
			return &tg.MessagesMessages{}, true, nil
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		return g.buildScheduledMessagesResponse(r.ctx, me, rp, nil), true, nil

	case tg.MessagesGetScheduledMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetScheduledMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_scheduled_messages") {
			return &tg.MessagesMessages{}, true, nil
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		return g.buildScheduledMessagesResponse(r.ctx, me, rp, req.ID), true, nil

	case tg.MessagesSendScheduledMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_scheduled_messages") {
			return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSendScheduledMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		idSet := make(map[int]bool, len(req.ID))
		for _, id := range req.ID {
			idSet[id] = true
		}
		allSched, _ := g.store.ListScheduledMessages(r.ctx, me.UID)
		var allUpdates []tg.UpdateClass
		var deletedIDs []int
		var sentIDs []int
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		consumedSlowMode := false
		for _, sm := range allSched {
			if sm.Status != "pending" || sm.ChannelType != rp.ChannelType || sm.ChannelID != rp.TargetID {
				continue
			}
			schedTGID := g.idMap.MsgID(sm.ID)
			if len(idSet) > 0 && !idSet[schedTGID] {
				continue
			}
			parseSchedPayload := func(raw string) (map[string]any, int) {
				var m map[string]any
				if json.Unmarshal([]byte(raw), &m) != nil || m == nil {
					m = map[string]any{"type": models.MsgTypeText, "text": raw}
				}
				if int(asFloat(m["ttl_seconds"])) <= 0 {
					if mt := int(asFloat(m["media_ttl"])); mt > 0 {
						m["ttl_seconds"] = mt
					}
				}
				mt := int(asFloat(m["type"]))
				if mt <= 0 {
					mt = models.MsgTypeText
				}
				return m, mt
			}
			pm, msgType := parseSchedPayload(sm.PayloadJSON)
			if vErr := g.validateScheduledPayloadForSend(r.ctx, me, rp, msgType, pm); vErr != nil {
				return nil, true, vErr
			}
			if !consumedSlowMode {
				if err := g.checkAndConsumeSlowMode(r.ctx, me, rp); err != nil {
					return nil, true, err
				}
				consumedSlowMode = true
			}
			claimed, claimErr := g.store.ClaimScheduledMessageByID(r.ctx, me.UID, sm.ID)
			if claimErr != nil || claimed == nil {
				continue
			}
			// Always deliver using the authoritative post-claim snapshot; re-parse & re-validate if concurrently modified
			// (preserving any payload sanitization performed by validateScheduledPayloadForSend when unchanged).
			if claimed.PayloadJSON != sm.PayloadJSON {
				pm, msgType = parseSchedPayload(claimed.PayloadJSON)
				if vErr := g.validateScheduledPayloadForSend(r.ctx, me, rp, msgType, pm); vErr != nil {
					_ = g.store.MarkScheduledMessageResult(r.ctx, claimed.ID, "failed", vErr.Error())
					continue
				}
			}
			origMsgID, _ := pm["message_id"].(string)
			msgID := uuid.NewString()
			pm["message_id"] = msgID
			pm["from_uid"] = me.UID
			pm["from_name"] = me.Nickname
			pm["from_username"] = me.Username
			pm["sent_at"] = time.Now().UTC().Format(time.RFC3339)
			if msgType == models.MsgTypeTodoList {
				if tErr := g.cloneTodoListForNewMessage(r.ctx, me, rp.TargetID, rp.ChannelType, origMsgID, msgID, pm, false); tErr != nil {
					_ = g.store.MarkScheduledMessageResult(r.ctx, claimed.ID, "failed", tErr.Error())
					return nil, true, tErr
				}
			}
			if msgType == models.MsgTypePoll {
				if pErr := g.clonePollForNewMessage(r.ctx, me, rp.ChannelKey, rp.ChannelType, msgID, pm, true, nil); pErr != nil {
					_ = g.store.MarkScheduledMessageResult(r.ctx, claimed.ID, "failed", pErr.Error())
					return nil, true, pErr
				}
			}
			resUpds, _, sendErr := g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, msgType, pm, 0)
			if sendErr == nil && resUpds != nil {
				g.markTTLMediaPayloadFiles(r.ctx, me.UID, pm)
				_ = g.store.MarkScheduledMessageResult(r.ctx, claimed.ID, "sent", "")
				deletedIDs = append(deletedIDs, schedTGID)
				sentIDs = append(sentIDs, g.idMap.MsgID(msgID))
				allUpdates = append(allUpdates, resUpds.Updates...)
				collectUsersAndChats(userMap, chatMap, resUpds.Users, resUpds.Chats)
			} else {
				errMsg := "delivery returned empty updates"
				if sendErr != nil {
					errMsg = sendErr.Error()
				}
				_ = g.store.MarkScheduledMessageResult(r.ctx, claimed.ID, "failed", errMsg)
			}
		}
		if len(deletedIDs) > 0 {
			delUpd := &tg.UpdateDeleteScheduledMessages{
				Peer:     rp.TGPeer,
				Messages: deletedIDs,
			}
			delUpd.SetSentMessages(sentIDs)
			allUpdates = append([]tg.UpdateClass{delUpd}, allUpdates...)
		}
		return &tg.Updates{
			Updates: allUpdates,
			Users:   mapValuesUsers(userMap),
			Chats:   mapValuesChats(chatMap),
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesDeleteScheduledMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteScheduledMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		idSet := make(map[int]bool, len(req.ID))
		for _, id := range req.ID {
			idSet[id] = true
		}
		allSched, _ := g.store.ListScheduledMessages(r.ctx, me.UID)
		var deletedIDs []int
		for _, sm := range allSched {
			if sm.Status != "pending" || sm.ChannelType != rp.ChannelType || sm.ChannelID != rp.TargetID {
				continue
			}
			schedTGID := g.idMap.MsgID(sm.ID)
			if len(idSet) == 0 || idSet[schedTGID] {
				if err := g.store.CancelScheduledMessage(r.ctx, me.UID, sm.ID); err == nil {
					deletedIDs = append(deletedIDs, schedTGID)
				}
			}
		}
		var upds []tg.UpdateClass
		if len(deletedIDs) > 0 {
			upds = append(upds, &tg.UpdateDeleteScheduledMessages{
				Peer:     rp.TGPeer,
				Messages: deletedIDs,
			})
		}
		return &tg.Updates{
			Updates: upds,
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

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
			if s.UID != me.UID {
				if gp, gpErr := g.store.GetUserGlobalPrivacy(r.ctx, s.UID); gpErr == nil && gp.ShouldHideReadMarks {
					continue
				}
			}
			elems = append(elems, tg.ReadParticipantDate{
				UserID: g.idMap.UserID(r.ctx, g.store, s.UID),
				Date:   int(s.ReadAt.Unix()),
			})
		}
		return &tg.ReadParticipantDateVector{Elems: elems}, true, nil

	case tg.MessagesGetOutboxReadDateRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetOutboxReadDateRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" || rp.TargetID == me.UID {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType || audit.FromUID != me.UID {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if time.Since(audit.CreatedAt) > 7*24*time.Hour {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_OLD")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_read_receipts") {
			return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
		}
		settings, sErr := g.store.GetSettings(r.ctx)
		if sErr != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
		if !adminBypass {
			gp, gpErr := g.store.GetUserGlobalPrivacy(r.ctx, rp.TargetID)
			if gpErr != nil && !errors.Is(gpErr, store.ErrNotFound) {
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			if gp.ShouldHideReadMarks {
				return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			}
			myGP, myGPErr := g.store.GetUserGlobalPrivacy(r.ctx, me.UID)
			if myGPErr != nil && !errors.Is(myGPErr, store.ErrNotFound) {
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			if myGP.ShouldHideReadMarks {
				return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			}
			targetUser, uErr := g.store.GetUserByUID(r.ctx, rp.TargetID)
			if uErr != nil {
				if errors.Is(uErr, store.ErrNotFound) {
					return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
				}
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			if targetUser == nil {
				return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			}
			peerRules, prErr := g.store.GetUserPrivacySettings(r.ctx, rp.TargetID)
			if prErr != nil && !errors.Is(prErr, store.ErrNotFound) {
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			var peerLastSeenRule *models.PrivacyRule
			if lr, ok := peerRules[models.PrivacyKeyLastSeen]; ok {
				cp := lr
				peerLastSeenRule = &cp
			}
			if !models.CanViewUserLastSeen(me, targetUser, g.store.HasContact(r.ctx, rp.TargetID, me.UID), peerLastSeenRule) {
				return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			}
			myRules, mrErr := g.store.GetUserPrivacySettings(r.ctx, me.UID)
			if mrErr != nil && !errors.Is(mrErr, store.ErrNotFound) {
				return nil, true, tgerr.New(500, "INTERNAL")
			}
			var myLastSeenRule *models.PrivacyRule
			if lr, ok := myRules[models.PrivacyKeyLastSeen]; ok {
				cp := lr
				myLastSeenRule = &cp
			}
			if !models.CanViewUserLastSeen(targetUser, me, g.store.HasContact(r.ctx, me.UID, rp.TargetID), myLastSeenRule) {
				return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			}
		}
		if seen, sErr := g.store.ListMessageSeenBy(r.ctx, audit.MessageID, 10); sErr == nil {
			for _, item := range seen {
				if item.UID == rp.TargetID && !item.ReadAt.IsZero() {
					return &tg.OutboxReadDate{Date: int(item.ReadAt.Unix())}, true, nil
				}
			}
		}
		if states, stErr := g.store.GetChannelReadStates(r.ctx, rp.ChannelKey, models.ChannelTypePerson); stErr == nil {
			if rs, ok := states[rp.TargetID]; ok && !rs.UpdatedAt.IsZero() &&
				(rs.LastReadMsgID == audit.MessageID || (!rs.LastReadMsgTS.IsZero() && !rs.LastReadMsgTS.Before(audit.CreatedAt))) {
				return &tg.OutboxReadDate{Date: int(rs.UpdatedAt.Unix())}, true, nil
			}
		}
		return nil, true, tgerr.New(400, "MESSAGE_NOT_READ_YET")

	case tg.MessagesGetRecentLocationsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetRecentLocationsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_location_share") {
			return &tg.MessagesMessages{
				Messages: []tg.MessageClass{},
				Chats:    []tg.ChatClass{},
				Users:    []tg.UserClass{},
			}, true, nil
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		rawMsgs, _, _ := g.store.ListChannelMessagesByTGID(r.ctx, models.TGHistoryQuery{
			ChannelID:       rp.ChannelKey,
			ChannelType:     rp.ChannelType,
			Limit:           200,
			ViewerUID:       me.UID,
			ExcludeRecalled: true,
		})
		tgMsgs := make([]tg.MessageClass, 0, min(len(rawMsgs), limit))
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		seenSenders := make(map[string]struct{}, 16)
		for i := range rawMsgs {
			if len(tgMsgs) >= limit {
				break
			}
			m := &rawMsgs[i]
			if _, dup := seenSenders[m.FromUID]; dup {
				continue
			}
			var pm map[string]any
			if json.Unmarshal([]byte(m.PayloadJSON), &pm) != nil || pm == nil {
				continue
			}
			mk := strings.ToLower(strings.TrimSpace(firstNonEmptyString(pm["media_kind"], pm["kind"])))
			isLive := mk == "geo_live"
			if !isLive && (mk == "location" || mk == "geo") {
				if gm, ok := pm["geo"].(map[string]any); ok && int(asFloat(gm["period"])) > 0 {
					isLive = true
				}
			}
			if !isLive {
				continue
			}
			if gm, ok := pm["geo"].(map[string]any); ok {
				if stopped, _ := gm["stopped"].(bool); stopped {
					continue
				}
			}
			seenSenders[m.FromUID] = struct{}{}
			tgM, us, cs := g.mapAuditMessage(r.ctx, m, me.UID)
			tgMsgs = append(tgMsgs, tgM)
			collectUsersAndChats(userMap, chatMap, us, cs)
		}
		return &tg.MessagesMessages{
			Messages: tgMsgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}, true, nil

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
		savedPeerIn, hasSavedPeer := req.GetSavedPeerID()
		topMsgID, hasTopMsg := req.GetTopMsgID()
		filters := req.Filters
		if len(filters) > maxMTProtoBatchIDs {
			filters = filters[:maxMTProtoBatchIDs]
		}
		counters := make([]tg.MessagesSearchCounter, 0, len(filters))
		for _, flt := range filters {
			mf, isPinned, unsupported := messagesFilterToMediaFilter(flt)
			cnt := 0
			if isPinned {
				if pins, err := g.store.ListChannelPins(r.ctx, rp.ChannelKey, rp.ChannelType); err == nil {
					cnt = len(pins)
				}
			} else if !unsupported {
				needPost := !isStoreSupportedSearchMediaFilter(mf) ||
					isMediaFilterAffectedByEditOrPostFilter(mf) ||
					(hasSavedPeer && savedPeerIn != nil) ||
					(hasTopMsg && topMsgID > 0)
				if needPost {
					found, _, _ := g.searchMessagesV34Paginated(r.ctx, models.MessageSearchFilter{
						UserUID:     me.UID,
						ChannelKey:  rp.ChannelKey,
						ChannelType: rp.ChannelType,
						MediaFilter: "",
					}, 1000)
					_, cnt = g.postFilterSearchMessages(r.ctx, me, rp, found, flt, savedPeerIn, hasSavedPeer, nil, topMsgID, hasTopMsg, 1000)
				} else {
					_, cnt, _ = g.searchMessagesV34Paginated(r.ctx, models.MessageSearchFilter{
						UserUID:     me.UID,
						ChannelKey:  rp.ChannelKey,
						ChannelType: rp.ChannelType,
						MediaFilter: mf,
					}, 1)
				}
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
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		// SRV-P1-8: Preserve exact 1:1 positional alignment with req.ID (cap without deduping/reordering).
		reqIDs := req.ID
		if len(reqIDs) > maxMTProtoBatchIDs {
			reqIDs = reqIDs[:maxMTProtoBatchIDs]
		}
		var broadcastGrp, discGrp *models.Group
		var discCh *tg.Channel
		allowComments := g.isFeatureAllowed(r.ctx, me, "allow_channel_comments")
		if rp.ChannelType == models.ChannelTypeGroup && allowComments {
			if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil && grp.Kind == models.GroupKindChannel {
				broadcastGrp = grp
				discGrp = g.resolveValidLinkedDiscussionGroup(r.ctx, grp, me.UID, me.Role)
				if discGrp != nil {
					discCh = g.mapChannel(r.ctx, discGrp, me.UID)
				}
			}
		}
		views := make([]tg.MessageViews, 0, len(reqIDs))
		hiddenCache := map[string]map[string]struct{}{}
		clearCache := map[string]*time.Time{}
		chatMap := map[int64]*tg.Channel{}
		userMap := map[int64]*tg.User{}
		incrementedSeen := map[string]int{}
		for _, mid := range reqIDs {
			mv := tg.MessageViews{}
			if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
				if audit, err := g.store.GetAuditMessage(r.ctx, goID); err == nil && audit != nil &&
					audit.ChannelID == rp.ChannelKey && audit.ChannelType == rp.ChannelType &&
					!g.isAuditHiddenForViewer(r.ctx, me.UID, audit, hiddenCache, clearCache) {
					cnt := audit.ViewsCount
					if cachedCnt, ok := incrementedSeen[goID]; ok {
						cnt = cachedCnt
					} else if req.Increment {
						canInc := true
						if rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID && g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) {
							canInc = false
						}
						if canInc && g.apiSrv != nil && !g.apiSrv.AllowViewIncrement(me.UID, goID) {
							canInc = false
						}
						if canInc {
							if inc, err := g.store.IncrementMessageViews(r.ctx, goID); err == nil && inc > cnt {
								cnt = inc
							}
						}
						incrementedSeen[goID] = cnt
					}
					if cnt <= 0 {
						cnt = 1
					}
					mv.SetViews(cnt)
					if broadcastGrp != nil && discGrp != nil && discCh != nil && audit.MsgType != models.MsgTypeService {
						replyCount, maxReplyID, recentRepliers, replyUsers := g.computeChannelPostRepliesMeta(r.ctx, me.UID, broadcastGrp, discGrp, audit)
						mr := tg.MessageReplies{
							Comments:   true,
							Replies:    replyCount,
							RepliesPts: g.currentChannelPts(discGrp.GroupID),
						}
						mr.SetChannelID(discCh.ID)
						if maxReplyID > 0 {
							mr.SetMaxID(maxReplyID)
						}
						if len(recentRepliers) > 0 {
							mr.SetRecentRepliers(recentRepliers)
						}
						mv.SetReplies(mr)
						chatMap[discCh.ID] = discCh
						collectUsersAndChats(userMap, chatMap, replyUsers, nil)
					}
				}
			}
			views = append(views, mv)
		}
		return &tg.MessagesMessageViews{
			Views: views,
			Chats: mapValuesChats(chatMap),
			Users: mapValuesUsers(userMap),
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
		if req.Reaction != nil {
			if rk, ok := encodeReactionKey(req.Reaction); ok {
				emojiFilter = rk
			}
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		allDetails, _ := g.store.ListMessageReactionDetails(r.ctx, goMsgID, emojiFilter, 500)
		startIdx := 0
		if offStr, hasOff := req.GetOffset(); hasOff && strings.TrimSpace(offStr) != "" {
			if off, pErr := strconv.Atoi(strings.TrimSpace(offStr)); pErr == nil && off > 0 {
				startIdx = off
			}
		}
		if startIdx > len(allDetails) {
			startIdx = len(allDetails)
		}
		endIdx := startIdx + limit
		if endIdx > len(allDetails) {
			endIdx = len(allDetails)
		}
		details := allDetails[startIdx:endIdx]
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
				Reaction: decodeReactionKey(d.Emoji),
			})
		}
		res := &tg.MessagesMessageReactionsList{
			Count:     len(allDetails),
			Reactions: peerReacts,
			Chats:     []tg.ChatClass{},
			Users:     mapValuesUsers(userMap),
		}
		if endIdx < len(allDetails) {
			res.SetNextOffset(strconv.Itoa(endIdx))
		}
		return res, true, nil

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
		return g.buildSavedDialogsResponse(r.ctx, me, false, req.ExcludePinned, req.OffsetID, req.Limit), true, nil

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
			if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		} else if models.IsSystemUser(rp.TargetID, "") {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		ttl := req.Period
		if ttl < 0 {
			ttl = 0
		}
		if err := g.store.SetChannelThemeAndTTL(r.ctx, me.UID, rp.TargetID, rp.ChannelType, nil, &ttl); err != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		now := time.Now().UTC()
		svcMsgID := "svc_ttl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		tgMsgID := g.idMap.MsgID(svcMsgID)
		var svcText string
		if ttl <= 0 {
			svcText = "已关闭消息自动删除计时器"
		} else if ttl%86400 == 0 {
			svcText = fmt.Sprintf("已将消息自动删除设为 %d 天", ttl/86400)
		} else if ttl%3600 == 0 {
			svcText = fmt.Sprintf("已将消息自动删除设为 %d 小时", ttl/3600)
		} else {
			svcText = fmt.Sprintf("已将消息自动删除设为 %d 秒", ttl)
		}
		payloadMap := map[string]any{
			"type":           models.MsgTypeService,
			"message_id":     svcMsgID,
			"tg_msg_id":      tgMsgID,
			"from_uid":       me.UID,
			"from_name":      me.Nickname,
			"service_action": "set_chat_ttl",
			"period":         ttl,
			"text":           svcText,
			"sent_at":        now.Format(time.RFC3339),
		}
		payloadBytes, _ := json.Marshal(payloadMap)
		audit := &models.AuditMessage{
			MessageID:   svcMsgID,
			ChannelID:   rp.ChannelKey,
			ChannelType: rp.ChannelType,
			FromUID:     me.UID,
			MsgType:     models.MsgTypeService,
			PayloadJSON: string(payloadBytes),
			TGMsgID:     tgMsgID,
			CreatedAt:   now,
		}
		_ = g.store.SaveAuditMessage(r.ctx, audit)
		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsMessage(r.ctx, rp.ChannelKey, "new_message", audit)
			g.markOriginSession(svcMsgID, r.session.key(), pts)
		} else {
			unlock := g.lockUserPush(me.UID)
			pts = g.logUserPtsMessage(r.ctx, me.UID, "new_message", audit)
			g.markOriginSession(svcMsgID, r.session.key(), pts)
			unlock()
		}
		if g.hub != nil {
			_ = g.hub.SendMessage(r.ctx, me.UID, rp.TargetID, rp.ChannelType, payloadBytes)
		}
		svcMsg, us, cs := g.mapAuditMessageClass(r.ctx, audit, me.UID)
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			upd = &tg.UpdateNewChannelMessage{Message: svcMsg, Pts: pts, PtsCount: 1}
		} else {
			upd = &tg.UpdateNewMessage{Message: svcMsg, Pts: pts, PtsCount: 1}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Users:   us,
			Chats:   cs,
			Date:    int(now.Unix()),
			Seq:     0,
		}, true, nil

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
		var items []api.TranslateItem
		if texts, ok := req.GetText(); ok && len(texts) > 0 {
			if len(texts) > maxMTProtoBatchIDs {
				texts = texts[:maxMTProtoBatchIDs]
			}
			items = make([]api.TranslateItem, len(texts))
			for i, tw := range texts {
				items[i] = api.TranslateItem{
					Text:     tw.Text,
					Entities: tgEntitiesToTranslateEntities(tw.Entities),
				}
			}
		} else if ids, ok := req.GetID(); ok && len(ids) > 0 {
			ids = capDedupIntIDs(ids, maxMTProtoBatchIDs)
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
			items = make([]api.TranslateItem, len(ids))
			for i, mid := range ids {
				if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
					if audit, err := g.store.GetAuditMessage(r.ctx, goID); err == nil && audit != nil &&
						g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) &&
						(expectedRP == nil || (audit.ChannelID == expectedRP.ChannelKey && audit.ChannelType == expectedRP.ChannelType)) {
						var pm map[string]any
						if json.Unmarshal([]byte(audit.PayloadJSON), &pm) == nil {
							txt := firstNonEmptyString(pm["text"], pm["content"], pm["caption"])
							ents := decodeMessageEntities(pm["entities"])
							items[i] = api.TranslateItem{
								Text:     txt,
								Entities: tgEntitiesToTranslateEntities(ents),
							}
						}
					}
				}
			}
		}
		out := make([]tg.TextWithEntities, len(items))
		if g.apiSrv != nil && len(items) > 0 {
			translated, _ := g.apiSrv.TranslateRichItems(r.ctx, items, req.ToLang)
			for i, res := range translated {
				tw := tg.TextWithEntities{Text: res.Text}
				if ents := translateEntitiesToTG(res.Entities); len(ents) > 0 {
					tw.Entities = ents
				}
				out[i] = tw
			}
		} else {
			for i, it := range items {
				out[i] = tg.TextWithEntities{
					Text:     it.Text,
					Entities: translateEntitiesToTG(it.Entities),
				}
			}
		}
		return &tg.MessagesTranslateResult{Result: out}, true, nil

	case tg.MessagesTogglePeerTranslationsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesTogglePeerTranslationsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if rp, pErr := g.resolveInputPeer(r.ctx, me, req.Peer); pErr == nil && rp != nil && g.store != nil {
			raw, _ := json.Marshal(map[string]any{
				"disabled": req.Disabled,
			})
			_ = g.store.SetSystemKV(r.ctx, api.PeerTranslationKVKey(me.UID, rp.TargetID, rp.ChannelType), string(raw))
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdatePeerSettings{
							Peer:     rp.TGPeer,
							Settings: tg.PeerSettings{},
						},
					},
					Date: nowSec,
				}
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesTranscribeAudioRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_voice_transcription") {
			return nil, true, tgerr.New(403, "TRANSCRIPTION_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesTranscribeAudioRequest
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
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		if audit.IsRecalled || (audit.ExpiresAt != nil && !audit.ExpiresAt.IsZero() && !audit.ExpiresAt.After(time.Now().UTC())) ||
			g.isAuditHiddenForViewer(r.ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{}) {
			return nil, true, tgerr.New(400, "MSG_ID_INVALID")
		}
		var pm map[string]any
		if json.Unmarshal([]byte(audit.PayloadJSON), &pm) == nil && pm != nil {
			if int(asFloat(pm["ttl_seconds"])) > 0 || int(asFloat(pm["media_ttl"])) > 0 {
				return nil, true, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
			}
		}
		if g.transcribeLimiter != nil && !g.transcribeLimiter.Allow(me.UID, time.Minute, 20) {
			return nil, true, tgerr.New(420, "FLOOD_WAIT_60")
		}
		if g.apiSrv == nil {
			return nil, true, tgerr.New(500, "TRANSCRIPTION_FAILED")
		}
		text, _, err := g.apiSrv.TranscribeMessageByID(r.ctx, goMsgID)
		if err != nil {
			log.Printf("[mtproto] transcribeAudio failed uid=%s msg=%d err=%v", me.UID, req.MsgID, err)
			if errors.Is(err, api.ErrTTLMediaBurned) {
				return nil, true, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
			}
			return nil, true, tgerr.New(400, "TRANSCRIPTION_FAILED")
		}
		return &tg.MessagesTranscribedAudio{
			TranscriptionID: int64(req.MsgID),
			Text:            text,
		}, true, nil

	case tg.MessagesRateTranscribedAudioRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesRateTranscribedAudioRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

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
		var rp *resolvedPeer
		if req.Peer != nil {
			var pErr error
			rp, pErr = g.resolveInputPeer(r.ctx, me, req.Peer)
			if pErr != nil {
				return nil, true, pErr
			}
			if !models.IsAdminRole(me.Role) {
				if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) ||
					(rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID)) {
					return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
				}
			}
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if rp != nil {
			if audit.ChannelType != rp.ChannelType {
				return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
			}
			if audit.ChannelType == models.ChannelTypeGroup && audit.ChannelID != rp.ChannelKey {
				return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
			}
		}
		if !models.IsAdminRole(me.Role) {
			if !g.canAccessChannel(r.ctx, me.UID, audit.ChannelID, audit.ChannelType) {
				if rp != nil {
					return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
				}
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			if audit.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(r.ctx, audit.ChannelID, me.UID) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			if audit.IsRecalled || g.isAuditHiddenForViewer(r.ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{}) {
				return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
			}
		}
		boundPoll, pErr := g.resolveBoundAuditPoll(r.ctx, audit, nil)
		if pErr != nil {
			return nil, true, pErr
		}
		pollID := boundPoll.PollID
		var indices []int
		for _, opt := range req.Options {
			idx, parseErr := strconv.Atoi(string(opt))
			if parseErr != nil || idx < 0 {
				return nil, true, tgerr.New(400, "OPTION_INVALID")
			}
			indices = append(indices, idx)
		}
		updatedPoll, err := g.store.VotePoll(r.ctx, pollID, me.UID, indices)
		if err != nil {
			if errors.Is(err, store.ErrPollClosed) {
				return nil, true, tgerr.New(400, "MESSAGE_POLL_CLOSED")
			}
			if errors.Is(err, store.ErrPollRevoteNotAllowed) {
				return nil, true, tgerr.New(400, "REVOTE_NOT_ALLOWED")
			}
			if errors.Is(err, store.ErrPollOptionInvalid) {
				return nil, true, tgerr.New(400, "OPTION_INVALID")
			}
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
					"poll":    models.SanitizePollForViewer(updatedPoll, "", ""),
				})
				_ = g.hub.SendMessage(r.ctx, me.UID, targetID, audit.ChannelType, cmd)
				isClosed := updatedPoll.IsClosed || (updatedPoll.CloseDate != nil && !updatedPoll.CloseDate.IsZero() && !time.Now().Before(*updatedPoll.CloseDate))
				if updatedPoll.HideResultsUntilClose && !isClosed && updatedPoll.CreatorUID != "" {
					creatorCmd, _ := json.Marshal(map[string]any{
						"type":     models.MsgTypePollVote,
						"poll_id":  pollID,
						"only_uid": updatedPoll.CreatorUID,
						"poll":     models.SanitizePollForViewer(updatedPoll, updatedPoll.CreatorUID, ""),
					})
					g.hub.PushToUIDs([]string{updatedPoll.CreatorUID}, wshub.Event{
						Type:        "message.event",
						ChannelID:   targetID,
						ChannelType: audit.ChannelType,
						TargetUID:   updatedPoll.CreatorUID,
						FromUID:     me.UID,
						Payload:     creatorCmd,
						Timestamp:   time.Now().UnixMilli(),
					})
				}
			}
		} else {
			// Standalone MTProto gateway (hub == nil): push UpdateMessagePoll directly to other online sessions!
			var targets []string
			if audit.ChannelType == models.ChannelTypeGroup {
				targets = g.groupMemberUIDs(r.ctx, audit.ChannelID, nil)
			} else if strings.HasPrefix(audit.ChannelID, "p:") {
				parts := strings.Split(audit.ChannelID, ":")
				if len(parts) == 3 {
					if parts[1] != "" {
						targets = append(targets, parts[1])
					}
					if parts[2] != "" && parts[2] != parts[1] {
						targets = append(targets, parts[2])
					}
				}
			}
			if len(targets) > 0 {
				nowSec := int(time.Now().Unix())
				g.pushUpdatesToUsers(targets, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					tp, tr := g.mapPoll(sessCtx, updatedPoll, viewerUID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateMessagePoll{
								PollID:  tp.ID,
								Poll:    *tp,
								Results: *tr,
							},
						},
						Date: nowSec,
					}
				})
			}
		}
		tgPoll, tgResults := g.mapPoll(r.ctx, updatedPoll, me.UID)
		// Round 29 (GAP-04) + Round 30 (SRV-P0-3): Per-user QTS scope + Users list on UpdateMessagePollVote.
		if !updatedPoll.IsAnonymous && updatedPoll.CreatorUID != "" && updatedPoll.CreatorUID != me.UID {
			voterTGID := g.idMap.UserID(r.ctx, g.store, me.UID)
			qtsVal := g.logUserQtsPollVote(r.ctx, updatedPoll.CreatorUID, tgPoll.ID, me.UID, req.Options)
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{updatedPoll.CreatorUID}, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				voterUser := g.mapUser(sessCtx, me, viewerUID, false)
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateMessagePollVote{
							PollID:  tgPoll.ID,
							Peer:    &tg.PeerUser{UserID: voterTGID},
							Options: req.Options,
							Qts:     qtsVal,
						},
					},
					Users: []tg.UserClass{voterUser},
					Date:  nowSec,
				}
			})
		}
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
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !models.IsAdminRole(me.Role) {
			if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) ||
				(rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID)) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
		}
		goMsgID := g.idMap.ResolveGoMsgID(req.MsgID)
		if goMsgID == "" {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		audit, err := g.store.GetAuditMessage(r.ctx, goMsgID)
		if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		if !models.IsAdminRole(me.Role) && (audit.IsRecalled || g.isAuditHiddenForViewer(r.ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		p, pErr := g.resolveBoundAuditPoll(r.ctx, audit, nil)
		if pErr != nil {
			return nil, true, pErr
		}
		tgPoll, tgResults := g.mapPoll(r.ctx, p, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateMessagePoll{PollID: tgPoll.ID, Poll: *tgPoll, Results: *tgResults},
			},
			Date: int(time.Now().Unix()),
			Seq:  0,
		}, true, nil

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
		if !models.IsAdminRole(me.Role) {
			if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) ||
				(rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID)) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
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
		if !models.IsAdminRole(me.Role) && (audit.IsRecalled || g.isAuditHiddenForViewer(r.ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		p, pErr := g.resolveBoundAuditPoll(r.ctx, audit, nil)
		if pErr != nil {
			return nil, true, pErr
		}
		pollID := p.PollID
		if p.IsAnonymous {
			return &tg.MessagesVotesList{}, true, nil
		}
		isClosed := p.IsClosed || (p.CloseDate != nil && !time.Now().Before(*p.CloseDate))
		if p.HideResultsUntilClose && !isClosed && p.CreatorUID != me.UID && !models.IsAdminRole(me.Role) {
			return &tg.MessagesVotesList{}, true, nil
		}
		optFilter, hasOpt := req.GetOption()
		var optIdxPtr *int
		if hasOpt && len(optFilter) > 0 {
			idx, cErr := strconv.Atoi(string(optFilter))
			if cErr != nil || idx < 0 {
				return &tg.MessagesVotesList{
					Count: 0,
					Votes: []tg.MessagePeerVoteClass{},
					Chats: []tg.ChatClass{},
					Users: []tg.UserClass{},
				}, true, nil
			}
			optIdxPtr = &idx
		}
		voteRecs, _ := g.store.ListPollVotes(r.ctx, pollID, optIdxPtr)
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		startIdx := 0
		if offStr, hasOff := req.GetOffset(); hasOff && strings.TrimSpace(offStr) != "" {
			if off, pErr := strconv.Atoi(strings.TrimSpace(offStr)); pErr == nil && off > 0 {
				startIdx = off
			}
		}
		if startIdx > len(voteRecs) {
			startIdx = len(voteRecs)
		}
		endIdx := startIdx + limit
		if endIdx > len(voteRecs) {
			endIdx = len(voteRecs)
		}
		page := voteRecs[startIdx:endIdx]
		votes := make([]tg.MessagePeerVoteClass, 0, len(page))
		userMap := map[int64]*tg.User{}
		for _, rec := range page {
			optBytes := []byte(strconv.Itoa(rec.OptionIndex))
			tgUID := g.idMap.UserID(r.ctx, g.store, rec.UserUID)
			if u, uErr := g.store.GetUserByUID(r.ctx, rec.UserUID); uErr == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, false)
				userMap[tu.ID] = tu
				tgUID = tu.ID
			}
			votes = append(votes, &tg.MessagePeerVote{
				Peer:   &tg.PeerUser{UserID: tgUID},
				Option: optBytes,
				Date:   int(rec.VotedAt.Unix()),
			})
		}
		res := &tg.MessagesVotesList{
			Count: len(voteRecs),
			Votes: votes,
			Chats: []tg.ChatClass{},
			Users: mapValuesUsers(userMap),
		}
		if endIdx < len(voteRecs) {
			res.SetNextOffset(strconv.Itoa(endIdx))
		}
		return res, true, nil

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
		appendHasLink := false
		for _, add := range req.List {
			if messageHasLinkOrTextURL(add.Title.Text, add.Title.Entities) {
				appendHasLink = true
				break
			}
		}
		if appendHasLink {
			if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "", true); err != nil {
				return nil, true, err
			}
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
		pts = g.logChannelPtsMessage(ctx, audit.ChannelID, "edit_message", audit)
		g.markOriginSession("todo:"+audit.MessageID, originKey, pts)
	} else {
		unlock := g.lockUserPush(me.UID)
		pts = g.logUserPtsMessage(ctx, me.UID, "edit_message", audit)
		g.markOriginSession("todo:"+audit.MessageID, originKey, pts)
		unlock()
	}
	if g.hub != nil {
		evBytes, _ := json.Marshal(map[string]any{
			"type":              models.MsgTypeTodoUpdate,
			"message_id":        audit.MessageID,
			"target_message_id": audit.MessageID,
			"target_msg_id":     audit.MessageID,
			"actor_uid":         me.UID,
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
	if err := g.checkCanSendBase(ctx, me, rp); err != nil {
		return err
	}
	return g.checkAndConsumeSlowMode(ctx, me, rp)
}

func (g *Gateway) checkCanSendBase(ctx context.Context, me *models.User, rp *resolvedPeer) error {
	if me != nil && me.IsMuted(time.Now()) {
		return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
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
		isMgr := grp.IsActiveOwner(me.UID) || adminBypass || g.store.IsGroupAdminOrOwner(ctx, rp.TargetID, me.UID)
		if grp.Kind == models.GroupKindChannel {
			if !isMgr || !g.hasGroupAdminRight(ctx, grp, me, "post_messages") {
				return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
		}
		if !isMgr {
			if grp.IsMutedAll {
				return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			if defBR, hasDef := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); hasDef && defBR.SendMessages {
				return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			if g.store.IsGroupMemberMuted(ctx, rp.TargetID, me.UID) {
				return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
			if info, err := g.store.GetGroupMemberInfo(ctx, rp.TargetID, me.UID); err == nil && info != nil {
				if mbr, hasM := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); hasM && mbr.SendMessages {
					return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
				}
			}
		}
		return nil
	}
	if models.IsSystemUser(rp.TargetID, "") {
		return tgerr.New(403, "PEER_ID_INVALID")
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
	if !settings.Features.AllowStrangerDM && !adminBypass &&
		!g.store.HasContact(ctx, rp.TargetID, me.UID) &&
		!g.store.HasConversationHistory(ctx, me.UID, rp.TargetID) {
		if target, err := g.store.GetUserByUID(ctx, rp.TargetID); err == nil && target != nil && models.IsAdminRole(target.Role) {
			return nil
		}
		return tgerr.New(403, "PEER_STRANGER_DM_DISABLED")
	}
	return nil
}

// checkAndConsumeSlowMode enforces and reserves a slow-mode slot ONLY after all feature-flag,
// media, and granular-permission validations have already succeeded so rejected sends never
// burn the user's slow-mode timer.
func (g *Gateway) checkAndConsumeSlowMode(ctx context.Context, me *models.User, rp *resolvedPeer) error {
	if rp == nil || rp.ChannelType != models.ChannelTypeGroup || rp.TargetID == "" || me == nil {
		return nil
	}
	grp, err := g.store.GetGroup(ctx, rp.TargetID)
	if err != nil || grp == nil || grp.SlowModeSec <= 0 {
		return nil
	}
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	if grp.IsActiveOwner(me.UID) || adminBypass || g.store.IsGroupAdminOrOwner(ctx, rp.TargetID, me.UID) {
		return nil
	}
	if g.apiSrv != nil {
		if ok, remain := g.apiSrv.CheckAndRecordSlowMode(grp.GroupID, me.UID, grp.SlowModeSec); !ok {
			return tgerr.New(420, fmt.Sprintf("SLOWMODE_WAIT_%d", remain))
		}
		return nil
	}
	key := grp.GroupID + ":" + me.UID
	now := time.Now()
	limit := time.Duration(grp.SlowModeSec) * time.Second
	g.slowModeMu.Lock()
	if lastSent, hasLast := g.slowModeLastSent[key]; hasLast {
		elapsed := now.Sub(lastSent)
		if elapsed < limit {
			g.slowModeMu.Unlock()
			remain := int((limit - elapsed + time.Second - 1) / time.Second)
			if remain < 1 {
				remain = 1
			}
			return tgerr.New(420, fmt.Sprintf("SLOWMODE_WAIT_%d", remain))
		}
	}
	g.pruneSlowModeLocked(now)
	g.slowModeLastSent[key] = now
	g.slowModeMu.Unlock()
	return nil
}

func (g *Gateway) pruneSlowModeLocked(now time.Time) {
	if len(g.slowModeLastSent) < maxSlowModeEntries {
		return
	}
	cutoff := now.Add(-time.Hour)
	for k, ts := range g.slowModeLastSent {
		if ts.Before(cutoff) {
			delete(g.slowModeLastSent, k)
		}
	}
	if len(g.slowModeLastSent) >= maxSlowModeEntries {
		drop := maxSlowModeEntries / 4
		for k := range g.slowModeLastSent {
			delete(g.slowModeLastSent, k)
			drop--
			if drop <= 0 {
				break
			}
		}
	}
}

func (g *Gateway) recordSlowModeSend(rp *resolvedPeer, uid string) {
	if rp == nil || rp.ChannelType != models.ChannelTypeGroup || rp.TargetID == "" || uid == "" {
		return
	}
	if g.apiSrv != nil {
		g.apiSrv.RecordSlowModeSend(rp.TargetID, uid)
		return
	}
	now := time.Now()
	g.slowModeMu.Lock()
	g.pruneSlowModeLocked(now)
	g.slowModeLastSent[rp.TargetID+":"+uid] = now
	g.slowModeMu.Unlock()
}

func (g *Gateway) checkGroupEditAllowed(ctx context.Context, me *models.User, groupID string) error {
	if me == nil || groupID == "" {
		return nil
	}
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	grp, err := g.store.GetGroup(ctx, groupID)
	if err != nil || grp == nil {
		return tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(ctx, groupID, me.UID) || g.store.IsGroupBanned(ctx, groupID, me.UID)) {
		return tgerr.New(403, "CHANNEL_PRIVATE")
	}
	if grp.IsActiveOwner(me.UID) || adminBypass || g.store.IsGroupAdminOrOwner(ctx, groupID, me.UID) {
		return nil
	}
	if grp.IsMutedAll {
		return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	if defBR, hasDef := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); hasDef && defBR.SendMessages {
		return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	if g.store.IsGroupMemberMuted(ctx, groupID, me.UID) {
		return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	if info, err := g.store.GetGroupMemberInfo(ctx, groupID, me.UID); err == nil && info != nil {
		if mbr, hasM := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); hasM && mbr.SendMessages {
			return tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
	}
	return nil
}

func (g *Gateway) resolveAutoDeleteExpiresAt(ctx context.Context, selfUID string, rp *resolvedPeer) *time.Time {
	if rp == nil || g.store == nil || rp.TargetID == "" {
		return nil
	}
	if rp.ChannelType == models.ChannelTypePerson && (models.IsSystemUser(rp.TargetID, "") || models.IsSystemUser(selfUID, "")) {
		return nil
	}
	prefTTL := func(p models.ChannelPref) int {
		if p.HistoryTTLSec > 0 {
			return p.HistoryTTLSec
		}
		if p.AutoDeleteTTLSec > 0 {
			return p.AutoDeleteTTLSec
		}
		return 0
	}
	var ttl int
	if rp.ChannelType == models.ChannelTypeGroup {
		// Round 25 (R25-SRV-04): grp.HistoryTTLSec is the single source of truth for group auto-delete TTL;
		// never resurrect a disabled (0) group TTL from stale per-user user_channel_prefs.
		if grp, err := g.store.GetGroup(ctx, rp.TargetID); err == nil && grp != nil && grp.HistoryTTLSec > 0 {
			ttl = grp.HistoryTTLSec
		}
	} else {
		ttl = prefTTL(g.loadChannelPref(ctx, selfUID, rp.TargetID, rp.ChannelType))
		if ttl == 0 && rp.TargetID != selfUID {
			ttl = prefTTL(g.loadChannelPref(ctx, rp.TargetID, selfUID, models.ChannelTypePerson))
			if ttl == 0 {
				if defTTL, err := g.store.GetUserDefaultHistoryTTL(ctx, selfUID); err == nil && defTTL > 0 {
					ttl = defTTL
				}
			}
		}
	}
	if ttl <= 0 {
		return nil
	}
	exp := time.Now().UTC().Add(time.Duration(ttl) * time.Second)
	return &exp
}

func messageHasLinkOrTextURL(text string, entities []tg.MessageEntityClass) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(lower, "www.") {
		return true
	}
	for _, ent := range entities {
		switch ent.(type) {
		case *tg.MessageEntityURL, *tg.MessageEntityTextURL:
			return true
		}
	}
	return false
}

func (g *Gateway) checkGroupGranularMediaAllowed(ctx context.Context, me *models.User, rp *resolvedPeer, kind string, hasLink bool) error {
	if rp == nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil
	}
	settings, _ := g.store.GetSettings(ctx)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	grp, err := g.store.GetGroup(ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil
	}
	if grp.IsActiveOwner(me.UID) || adminBypass || g.store.IsGroupAdminOrOwner(ctx, rp.TargetID, me.UID) {
		return nil
	}
	checkBR := func(br tg.ChatBannedRights) error {
		if hasLink && br.EmbedLinks {
			return tgerr.New(403, "CHAT_SEND_WEBPAGE_FORBIDDEN")
		}
		switch kind {
		case "text":
			if br.SendPlain {
				return tgerr.New(403, "CHAT_SEND_PLAIN_FORBIDDEN")
			}
		case "image":
			if br.SendMedia || br.SendPhotos {
				return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		case "video":
			if br.SendMedia || br.SendVideos {
				return tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
			}
		case "roundvideo", "video_note", "round_video":
			if br.SendMedia || br.SendRoundvideos {
				return tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
			}
		case "voice":
			if br.SendMedia || br.SendVoices || br.SendAudios {
				return tgerr.New(403, "CHAT_SEND_VOICES_FORBIDDEN")
			}
		case "file":
			if br.SendMedia || br.SendDocs {
				return tgerr.New(403, "CHAT_SEND_DOCS_FORBIDDEN")
			}
		case "sticker":
			if br.SendStickers {
				return tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
			}
		case "gif":
			if br.SendGifs || br.SendStickers {
				return tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
			}
		case "poll":
			if br.SendPolls {
				return tgerr.New(403, "CHAT_SEND_POLL_FORBIDDEN")
			}
		}
		return nil
	}
	if defBR, ok := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); ok {
		if err := checkBR(defBR); err != nil {
			return err
		}
	}
	if info, err := g.store.GetGroupMemberInfo(ctx, rp.TargetID, me.UID); err == nil && info != nil {
		if mbr, ok := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); ok {
			if err := checkBR(mbr); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *Gateway) applyReplyToPayload(payload map[string]any, rt tg.InputReplyToClass, channelKey string, channelType uint8) {
	if rts, ok := rt.(*tg.InputReplyToStory); ok && rts != nil && rts.StoryID > 0 {
		payload["reply_to_story_id"] = rts.StoryID
		var storyPeerTGID int64
		var storyPeerUID string
		if storyGoID := g.idMap.ResolveGoMsgID(rts.StoryID); storyGoID != "" {
			payload["reply_to_story_go_id"] = storyGoID
			if g.store != nil {
				if st, err := g.store.GetStory(context.Background(), storyGoID); err == nil && st != nil && st.UserUID != "" {
					storyPeerUID = st.UserUID
					storyPeerTGID = g.idMap.UserID(context.Background(), g.store, st.UserUID)
				}
			}
		}
		if storyPeerTGID == 0 && rts.Peer != nil {
			switch p := rts.Peer.(type) {
			case *tg.InputPeerUser:
				storyPeerTGID = p.UserID
			case *tg.InputPeerUserFromMessage:
				storyPeerTGID = p.UserID
			}
		}
		if storyPeerUID == "" && storyPeerTGID > 0 {
			storyPeerUID = g.idMap.ResolveUserUID(context.Background(), g.store, storyPeerTGID)
		}
		if storyPeerUID != "" {
			payload["reply_to_story_peer_uid"] = storyPeerUID
		}
		if storyPeerTGID > 0 {
			payload["reply_to_story_peer_id"] = storyPeerTGID
		}
		return
	}
	rtm, ok := rt.(*tg.InputReplyToMessage)
	if !ok || rtm == nil {
		return
	}
	if rtm.ReplyToMsgID > 0 {
		if replyGoID := g.idMap.ResolveGoMsgID(rtm.ReplyToMsgID); replyGoID != "" {
			if strings.HasPrefix(replyGoID, "top_") || strings.HasPrefix(replyGoID, "t_") {
				payload["reply_to_msg_id"] = replyGoID
				payload["reply_to_tg_msg_id"] = rtm.ReplyToMsgID
				payload["topic_id"] = replyGoID
				payload["reply_to_top_id"] = rtm.ReplyToMsgID
			} else if g.store != nil {
				if repliedMsg, err := g.store.GetMessageByID(context.Background(), replyGoID); err == nil && repliedMsg != nil {
					if channelKey == "" || (repliedMsg.ChannelID == channelKey && repliedMsg.ChannelType == channelType) {
						payload["reply_to_msg_id"] = replyGoID
						payload["reply_to_tg_msg_id"] = rtm.ReplyToMsgID
						if strings.TrimSpace(repliedMsg.TopicID) != "" {
							tID := strings.TrimSpace(repliedMsg.TopicID)
							payload["topic_id"] = tID
							payload["reply_to_top_id"] = g.idMap.MsgID(tID)
							if channelType == models.ChannelTypeGroup && channelKey != "" {
								if grp, gErr := g.store.GetGroup(context.Background(), channelKey); gErr == nil && grp != nil {
									if bGrp := g.resolveValidLinkedDiscussionGroup(context.Background(), grp, "", ""); bGrp != nil && bGrp.Kind == models.GroupKindChannel {
										if postM, pErr := g.store.GetAuditMessage(context.Background(), tID); pErr == nil && postM != nil && postM.ChannelID == bGrp.GroupID {
											payload["channel_comment_post_id"] = postM.MessageID
											payload["channel_comment_channel_id"] = postM.ChannelID
										}
									}
								}
							}
						}
					} else if channelType == models.ChannelTypeGroup && channelKey != "" && repliedMsg.ChannelType == models.ChannelTypeGroup {
						// Linked discussion group reply pointing directly at a bidirectionally linked broadcast channel post!
						if grp, gErr := g.store.GetGroup(context.Background(), channelKey); gErr == nil && grp != nil {
							if bGrp := g.resolveValidLinkedDiscussionGroup(context.Background(), grp, "", ""); bGrp != nil &&
								bGrp.Kind == models.GroupKindChannel &&
								bGrp.GroupID == repliedMsg.ChannelID {
								payload["reply_to_msg_id"] = replyGoID
								payload["reply_to_tg_msg_id"] = rtm.ReplyToMsgID
								payload["topic_id"] = replyGoID
								payload["reply_to_top_id"] = rtm.ReplyToMsgID
								payload["channel_comment_post_id"] = replyGoID
								payload["channel_comment_channel_id"] = repliedMsg.ChannelID
							}
						}
					}
				}
			} else {
				payload["reply_to_msg_id"] = replyGoID
				payload["reply_to_tg_msg_id"] = rtm.ReplyToMsgID
			}
		}
	}
	if topID, ok := rtm.GetTopMsgID(); ok && topID > 0 {
		payload["reply_to_top_id"] = topID
		if topGoID := g.idMap.ResolveGoMsgID(topID); topGoID != "" {
			payload["topic_id"] = topGoID
			if g.store != nil && channelType == models.ChannelTypeGroup && channelKey != "" {
				if grp, gErr := g.store.GetGroup(context.Background(), channelKey); gErr == nil && grp != nil {
					if bGrp := g.resolveValidLinkedDiscussionGroup(context.Background(), grp, "", ""); bGrp != nil && bGrp.Kind == models.GroupKindChannel {
						if postM, pErr := g.store.GetAuditMessage(context.Background(), topGoID); pErr == nil && postM != nil && postM.ChannelID == bGrp.GroupID {
							payload["channel_comment_post_id"] = postM.MessageID
							payload["channel_comment_channel_id"] = postM.ChannelID
						}
					}
				}
			}
		} else if topID == 1 {
			payload["topic_id"] = "t_general"
		} else {
			payload["topic_id"] = "top_" + strconv.Itoa(topID)
		}
	}
	if qt, ok := rtm.GetQuoteText(); ok && qt != "" {
		payload["reply_quote_text"] = qt
		if qEnts, ok := rtm.GetQuoteEntities(); ok && len(qEnts) > 0 {
			if encoded := encodeMessageEntities(qEnts); len(encoded) > 0 {
				payload["reply_quote_entities"] = encoded
			}
		}
		if qOff, ok := rtm.GetQuoteOffset(); ok && qOff > 0 {
			payload["reply_quote_offset"] = qOff
		}
	}
}

func (g *Gateway) scheduleMTProtoMessage(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgID string,
	msgType int,
	payload map[string]any,
	schedDate int,
	randomID int64,
) (*tg.Updates, bool, error) {
	silent, _ := payload["silent"].(bool)
	return g.scheduleMTProtoMessageWithOptions(ctx, me, rp, msgID, msgType, payload, schedDate, randomID, 0, silent)
}

func (g *Gateway) scheduleMTProtoMessageWithOptions(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgID string,
	msgType int,
	payload map[string]any,
	schedDate int,
	randomID int64,
	repeatPeriodSec int,
	silent bool,
) (*tg.Updates, bool, error) {
	if !g.isFeatureAllowed(ctx, me, "allow_scheduled_messages") {
		return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
	}
	if repeatPeriodSec != 0 {
		if !g.isFeatureAllowed(ctx, me, "allow_repeat_scheduled") {
			return nil, true, tgerr.New(403, "REPEAT_SCHEDULE_DISABLED_BY_ADMIN")
		}
		if !models.IsAllowedRepeatPeriod(repeatPeriodSec) {
			return nil, true, tgerr.New(400, "SCHEDULE_REPEAT_PERIOD_INVALID")
		}
		if cnt, err := g.store.CountActiveRepeatingScheduledMessages(ctx, me.UID); err == nil && cnt >= models.MaxActiveRepeatSchedulesPerUser {
			return nil, true, tgerr.New(400, "SCHEDULE_TOO_MUCH")
		}
	}
	if silent {
		payload["silent"] = true
		payload["is_silent"] = true
	}
	payload["type"] = msgType
	rawBytes, _ := json.Marshal(payload)
	sm := &models.ScheduledMessage{
		ID:              "sched_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		OwnerUID:        me.UID,
		ChannelID:       rp.TargetID,
		ChannelType:     rp.ChannelType,
		PayloadJSON:     string(rawBytes),
		SendAt:          time.Unix(int64(schedDate), 0),
		RepeatPeriodSec: repeatPeriodSec,
		Silent:          silent,
		Status:          "pending",
		CreatedAt:       time.Now(),
	}
	if err := g.store.CreateScheduledMessage(ctx, sm); err != nil {
		return nil, true, tgerr.New(500, "SCHEDULE_CREATE_FAILED")
	}
	g.markTTLMediaPayloadFilesForScheduled(ctx, sm.ID, me.UID, payload)
	tgMsg, users, chats := g.mapScheduledMessage(ctx, sm, me, rp)
	var upds []tg.UpdateClass
	if randomID != 0 {
		upds = append(upds, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: randomID})
	}
	upds = append(upds, &tg.UpdateNewScheduledMessage{Message: tgMsg})
	return &tg.Updates{
		Updates: upds,
		Users:   users,
		Chats:   chats,
		Date:    int(time.Now().Unix()),
		Seq:     0,
	}, true, nil
}

func (g *Gateway) mapScheduledMessage(ctx context.Context, sm *models.ScheduledMessage, me *models.User, rp *resolvedPeer) (*tg.Message, []tg.UserClass, []tg.ChatClass) {
	var pm map[string]any
	_ = json.Unmarshal([]byte(sm.PayloadJSON), &pm)
	msgType := int(asFloat(pm["type"]))
	if msgType <= 0 {
		msgType = models.MsgTypeText
	}
	channelKey := rp.ChannelKey
	if channelKey == "" {
		if sm.ChannelType == models.ChannelTypeGroup {
			channelKey = sm.ChannelID
		} else {
			channelKey = auditChannelKey(me.UID, sm.ChannelID, models.ChannelTypePerson)
		}
	}
	fakeAudit := &models.AuditMessage{
		MessageID:   sm.ID,
		ChannelID:   channelKey,
		ChannelType: sm.ChannelType,
		FromUID:     sm.OwnerUID,
		MsgType:     msgType,
		PayloadJSON: sm.PayloadJSON,
		CreatedAt:   sm.SendAt,
	}
	tgMsg, users, chats := g.mapAuditMessage(ctx, fakeAudit, me.UID)
	if msgType == models.MsgTypePoll && tgMsg.Media == nil && me != nil && pm != nil {
		if p, pErr := g.resolveAndAuthorizeScheduledPollForPreview(ctx, me, sm, channelKey, sm.ChannelType, pm); pErr == nil && p != nil {
			tgPoll, tgResults := g.mapPoll(ctx, p, me.UID)
			if tgPoll.ID == 0 {
				tgPoll.ID = fnvPositive64("sched_poll", sm.ID, 3_000_000_000, 900_000_000_000)
			}
			if p.PollID == "" && sm.OwnerUID == me.UID {
				tgPoll.Creator = true
			}
			tgMsg.Media = &tg.MessageMediaPoll{Poll: *tgPoll, Results: *tgResults}
			tgMsg.Message = p.Description
		}
	}
	tgMsg.FromScheduled = true
	tgMsg.Date = int(sm.SendAt.Unix())
	if sm.RepeatPeriodSec > 0 {
		tgMsg.SetScheduleRepeatPeriod(sm.RepeatPeriodSec)
	}
	if sm.Silent {
		tgMsg.SetSilent(true)
	}
	return tgMsg, users, chats
}

func (g *Gateway) buildScheduledMessagesResponse(ctx context.Context, me *models.User, rp *resolvedPeer, filterIDs []int) *tg.MessagesMessages {
	idSet := make(map[int]bool, len(filterIDs))
	for _, id := range filterIDs {
		idSet[id] = true
	}
	allSched, _ := g.store.ListScheduledMessages(ctx, me.UID)
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	for i := range allSched {
		sm := &allSched[i]
		if sm.Status != "pending" || sm.ChannelType != rp.ChannelType || sm.ChannelID != rp.TargetID {
			continue
		}
		tgID := g.idMap.MsgID(sm.ID)
		if len(idSet) > 0 && !idSet[tgID] {
			continue
		}
		m, us, cs := g.mapScheduledMessage(ctx, sm, me, rp)
		msgs = append(msgs, m)
		collectUsersAndChats(userMap, chatMap, us, cs)
	}
	return &tg.MessagesMessages{
		Messages: msgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

func (g *Gateway) buildCoveredStickerSets(ctx context.Context, userUID string, dcID int, customEmojiOnly bool, query string) []tg.StickerSetCoveredClass {
	lq := strings.ToLower(strings.TrimSpace(query))
	var out []tg.StickerSetCoveredClass
	matchPack := func(title, shortName string, emojis []string) bool {
		if lq == "" {
			return true
		}
		if strings.Contains(strings.ToLower(title), lq) || strings.Contains(strings.ToLower(shortName), lq) {
			return true
		}
		for _, em := range emojis {
			if strings.Contains(strings.ToLower(em), lq) {
				return true
			}
		}
		return false
	}
	if customEmojiOnly {
		p := builtinCustomEmojiPack
		if len(p.Items) > 0 {
			out = append(out, &tg.StickerSetCovered{
				Set:   g.buildStickerSetMeta(p, dcID),
				Cover: g.buildStickerDocument(p.Items[0], dcID),
			})
		}
	} else {
		for _, p := range builtinStickerPacks {
			if len(p.Items) == 0 {
				continue
			}
			emos := make([]string, 0, len(p.Items))
			for _, it := range p.Items {
				emos = append(emos, it.Emoji)
			}
			if !matchPack(p.Title, p.ShortName, emos) {
				continue
			}
			out = append(out, &tg.StickerSetCovered{
				Set:   g.buildStickerSetMeta(p, dcID),
				Cover: g.buildStickerDocument(p.Items[0], dcID),
			})
		}
	}
	for _, pack := range g.refreshDBStickerCache(ctx, userUID) {
		if pack.IsCustomEmoji != customEmojiOnly || len(pack.Items) == 0 {
			continue
		}
		emos := make([]string, 0, len(pack.Items))
		for _, it := range pack.Items {
			emos = append(emos, it.Emoji)
		}
		sn := dbStickerShortName(pack)
		if !matchPack(pack.Title, sn, emos) {
			continue
		}
		setID := dbStickerSetID(pack.PackID)
		firstDocID := dbStickerDocID(pack.PackID, pack.Items[0].ID)
		ref := dbStickerRef{
			DocID:         firstDocID,
			SetID:         setID,
			PackID:        pack.PackID,
			Item:          pack.Items[0],
			IsCustomEmoji: pack.IsCustomEmoji,
		}
		out = append(out, &tg.StickerSetCovered{
			Set:   g.buildDBStickerSetMeta(pack, setID, firstDocID, dcID),
			Cover: g.buildDBStickerDocument(ctx, ref, dcID),
		})
	}
	return out
}

func hashCoveredSets(sets []tg.StickerSetCoveredClass) int64 {
	h := fnv.New64a()
	for _, sc := range sets {
		if c, ok := sc.(*tg.StickerSetCovered); ok {
			_, _ = h.Write([]byte(fmt.Sprintf("%d:%d:%d:%s;", c.Set.ID, c.Set.Count, c.Set.Hash, c.Set.Title)))
		}
	}
	return int64(h.Sum64()&0x7fffffffffffffff) + 1
}

const virtualGifBotID int64 = 999001

func (g *Gateway) virtualGifBotUser(ctx context.Context) *tg.User {
	if ctx == nil {
		ctx = context.Background()
	}
	u := &tg.User{
		Bot:        true,
		Verified:   true,
		ID:         virtualGifBotID,
		AccessHash: g.idMap.AccessHash("user", virtualGifBotID),
		FirstName:  "发电报 GIF 动图",
		Username:   "gif",
		Photo:      g.brandUserProfilePhoto(ctx, brandPhotoIDGifBot),
	}
	u.SetPhoto(u.Photo)
	u.SetBotInlinePlaceholder("搜索动图...")
	return u
}

func builtinGIFDocID(gifID string) int64 {
	return fnvPositive64("builtingif", gifID, 9_000_000_000, 900_000_000)
}

func lookupBuiltinGIFByID(gifID string) (models.SavedGIF, bool) {
	for _, item := range api.SearchBuiltinGIFs("") {
		if item.GifID == gifID {
			return item, true
		}
	}
	return models.SavedGIF{}, false
}

func lookupBuiltinGIFByDocID(docID int64) (models.SavedGIF, bool) {
	for _, item := range api.SearchBuiltinGIFs("") {
		if builtinGIFDocID(item.GifID) == docID {
			return item, true
		}
	}
	return models.SavedGIF{}, false
}

func (g *Gateway) lookupBuiltinGIFBytesByDocID(docID int64) ([]byte, bool) {
	item, ok := lookupBuiltinGIFByDocID(docID)
	if !ok {
		return nil, false
	}
	return api.RenderBuiltinGIFBytes(item.GifID)
}

func (g *Gateway) lookupBuiltinGIFMediaByDocID(docID int64) (data []byte, thumbJPEG []byte, isMP4 bool, ok bool) {
	item, found := lookupBuiltinGIFByDocID(docID)
	if !found {
		return nil, nil, false, false
	}
	mediaBytes, thumb, _, _, _, mp4, ok := api.RenderBuiltinGIFMedia(item.GifID)
	if ok && len(mediaBytes) > 0 {
		return mediaBytes, thumb, mp4, true
	}
	if raw, ok2 := api.RenderBuiltinGIFBytes(item.GifID); ok2 && len(raw) > 0 {
		return raw, thumb, false, true
	}
	return nil, thumb, false, false
}

func (g *Gateway) buildBuiltinGIFDocument(item models.SavedGIF, dcID int) *tg.Document {
	if dcID <= 0 {
		dcID = g.dcID
	}
	did := builtinGIFDocID(item.GifID)
	sizeBytes := item.SizeBytes
	mimeType := "image/gif"
	fileName := item.GifID + ".gif"
	w, h := item.Width, item.Height
	var dur float64 = 2.0
	var thumbJPEG []byte
	isMP4 := false

	if mediaBytes, thumb, mw, mh, mdur, mp4, ok := api.RenderBuiltinGIFMedia(item.GifID); ok && len(mediaBytes) > 0 {
		thumbJPEG = thumb
		if mw > 0 && mh > 0 {
			w, h = mw, mh
		}
		if mdur > 0 {
			dur = mdur
		}
		sizeBytes = int64(len(mediaBytes))
		if mp4 {
			mimeType = "video/mp4"
			fileName = item.GifID + ".mp4"
			isMP4 = true
		}
	} else if raw, ok := api.RenderBuiltinGIFBytes(item.GifID); ok && len(raw) > 0 {
		sizeBytes = int64(len(raw))
	}
	if sizeBytes <= 0 {
		sizeBytes = 2048
	}
	if w <= 0 {
		w = 240
	}
	if h <= 0 {
		h = 180
	}
	var attrs []tg.DocumentAttributeClass
	if isMP4 {
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: fileName},
			&tg.DocumentAttributeVideo{W: w, H: h, Duration: dur, SupportsStreaming: true},
			&tg.DocumentAttributeAnimated{},
		}
	} else {
		attrs = []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: fileName},
			&tg.DocumentAttributeImageSize{W: w, H: h},
			&tg.DocumentAttributeAnimated{},
		}
	}
	doc := &tg.Document{
		ID:            did,
		AccessHash:    g.idMap.AccessHash("doc", did),
		FileReference: []byte("fdb-gif"),
		Date:          builtinStickerInstall,
		MimeType:      mimeType,
		Size:          sizeBytes,
		DCID:          dcID,
		Attributes:    attrs,
	}
	if len(thumbJPEG) > 0 {
		mw, mh := scaledThumbDims(w, h)
		doc.SetThumbs([]tg.PhotoSizeClass{
			&tg.PhotoSize{Type: "m", W: mw, H: mh, Size: len(thumbJPEG)},
		})
	}
	return doc
}

func (g *Gateway) buildSavedGIFDocument(ctx context.Context, sg models.SavedGIF, dcID int) *tg.Document {
	if bi, ok := lookupBuiltinGIFByID(sg.GifID); ok {
		return g.buildBuiltinGIFDocument(bi, dcID)
	}
	if dcID <= 0 {
		dcID = g.dcID
	}
	fid := sg.GifID
	if extracted := extractMediaFileIDFromURL(sg.URL); extracted != "" {
		fid = extracted
	}
	if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
		did := g.idMap.FileID(mf.FileID)
		w, h := sg.Width, sg.Height
		if w <= 0 || h <= 0 {
			w, h = g.getMediaDims(mf.FileID)
		}
		if w <= 0 {
			w = 320
		}
		if h <= 0 {
			h = 240
		}
		mime := mf.MimeType
		if mime == "" {
			mime = "video/mp4"
		}
		fn := mf.FileName
		if strings.HasPrefix(strings.ToLower(mime), "video/") && (fn == "" || strings.HasSuffix(strings.ToLower(fn), ".gif")) {
			fn = "animation.mp4"
		}
		if fn == "" {
			fn = "animation.gif"
		}
		dur := float64(mf.DurationMS) / 1000.0
		if dur <= 0 {
			dur = 2
		}
		attrs := []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: fn},
		}
		if strings.HasPrefix(strings.ToLower(mime), "video/") {
			attrs = append(attrs, &tg.DocumentAttributeVideo{Duration: dur, W: w, H: h, SupportsStreaming: mf != nil && mf.FastStartReady})
		} else {
			attrs = append(attrs, &tg.DocumentAttributeImageSize{W: w, H: h})
		}
		attrs = append(attrs, &tg.DocumentAttributeAnimated{})
		doc := &tg.Document{
			ID:            did,
			AccessHash:    g.idMap.AccessHash("doc", did),
			FileReference: []byte("fdb-gif"),
			Date:          int(mf.CreatedAt.Unix()),
			MimeType:      mime,
			Size:          mf.SizeBytes,
			DCID:          dcID,
			Attributes:    attrs,
		}
		if thumbs := g.buildThumbPhotoSizes(mf, w, h); len(thumbs) > 0 {
			doc.SetThumbs(thumbs)
		}
		return doc
	}
	return nil
}

func (g *Gateway) recordSentGIF(ctx context.Context, uid string, payload map[string]any) {
	if g.store == nil || uid == "" || payload == nil {
		return
	}
	gifID, _ := payload["file_id"].(string)
	if bgid, _ := payload["builtin_gif_id"].(string); bgid != "" && (gifID == "" || strings.HasPrefix(gifID, "builtin_")) {
		gifID = bgid
	}
	if strings.TrimSpace(gifID) == "" {
		return
	}
	gifURL, _ := payload["url"].(string)
	thumbURL, _ := payload["thumb_url"].(string)
	mimeStr, _ := payload["mime_type"].(string)
	if mimeStr == "" {
		mimeStr = "video/mp4"
	}
	w := int(asFloat(payload["width"]))
	h := int(asFloat(payload["height"]))
	if w <= 0 {
		w = 320
	}
	if h <= 0 {
		h = 240
	}
	title, _ := payload["file_name"].(string)
	if strings.TrimSpace(title) == "" {
		title = "GIF"
	}
	sizeBytes := int64(asFloat(payload["size_bytes"]))
	_ = g.store.SaveUserGIF(ctx, &models.SavedGIF{
		UserUID:   uid,
		GifID:     strings.TrimSpace(gifID),
		Title:     title,
		URL:       gifURL,
		ThumbURL:  thumbURL,
		MimeType:  mimeStr,
		Width:     w,
		Height:    h,
		SizeBytes: sizeBytes,
	})
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers([]string{uid}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.UpdateShort{
			Update: &tg.UpdateSavedGifs{},
			Date:   now,
		}
	})
}

func (g *Gateway) recordSentSticker(ctx context.Context, uid string, payload map[string]any) {
	if g.store == nil || uid == "" || payload == nil {
		return
	}
	stickerID, _ := payload["sticker_id"].(string)
	if strings.TrimSpace(stickerID) == "" {
		stickerID, _ = payload["db_sticker_doc_id"].(string)
	}
	if strings.TrimSpace(stickerID) == "" {
		stickerID, _ = payload["file_id"].(string)
	}
	if strings.TrimSpace(stickerID) == "" {
		return
	}
	emoji, _ := payload["emoji"].(string)
	setID, _ := payload["pack_id"].(string)
	_ = g.store.UpsertUserSticker(ctx, &models.UserSticker{
		UserUID:   uid,
		StickerID: strings.TrimSpace(stickerID),
		Kind:      "recent",
		SetID:     strings.TrimSpace(setID),
		Emoji:     strings.TrimSpace(emoji),
	})
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers([]string{uid}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.UpdateShort{
			Update: &tg.UpdateRecentStickers{},
			Date:   now,
		}
	})
}

func drawDiceOutcome(emoticon string) (string, int) {
	emo := strings.TrimSpace(emoticon)
	maxVal := 6
	switch emo {
	case "🎲", "🎯", "🎳":
		maxVal = 6
	case "🏀", "⚽":
		maxVal = 5
	case "🎰":
		maxVal = 64
	default:
		emo = "🎲"
		maxVal = 6
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxVal)))
	if err != nil {
		return emo, 1
	}
	return emo, int(n.Int64()) + 1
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
	case "roundvideo", "video_note", "round_video":
		if !settings.Features.AllowVideoNotes {
			return tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
		}
	case "file":
		if !settings.Features.AllowSendFile {
			return tgerr.New(403, "CHAT_SEND_DOCS_FORBIDDEN")
		}
	case "sticker", "gif":
		if !settings.Features.AllowStickersAndGIF {
			return tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
		}
	}
	return nil
}

func (g *Gateway) clearSenderDraftAfterSend(ctx context.Context, originSessionKey sessionKey, uid string, rp *resolvedPeer) {
	if g.store == nil || uid == "" || rp == nil || rp.TargetID == "" {
		return
	}
	cleared := models.UserDraft{
		UserUID:     uid,
		ChannelID:   rp.TargetID,
		ChannelType: rp.ChannelType,
	}
	_ = g.store.UpsertDraft(ctx, cleared)
	if g.hub != nil {
		wsPayload, _ := json.Marshal(struct {
			models.UserDraft
			Origin string `json:"origin"`
		}{UserDraft: cleared, Origin: "mtproto"})
		g.hub.PushToUIDs([]string{uid}, wshub.Event{
			Type:        "draft.updated",
			ChannelID:   rp.TargetID,
			ChannelType: rp.ChannelType,
			TargetUID:   uid,
			Payload:     wsPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	if rp.TGPeer != nil {
		g.pushUpdatesToUsers([]string{uid}, originSessionKey, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDraftMessage{Peer: rp.TGPeer, Draft: &tg.DraftMessageEmpty{}}},
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}
		})
	}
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
	topicID, _ := payload["topic_id"].(string)
	linkPreviewJSON := ""
	if lpRaw, ok := payload["link_preview"]; ok && lpRaw != nil {
		if lpBytes, lErr := json.Marshal(lpRaw); lErr == nil {
			linkPreviewJSON = string(lpBytes)
		}
	}
	audit := &models.AuditMessage{
		MessageID:       msgID,
		ChannelID:       rp.ChannelKey,
		ChannelType:     rp.ChannelType,
		TopicID:         topicID,
		FromUID:         me.UID,
		MsgType:         msgType,
		PayloadJSON:     string(rawBytes),
		LinkPreviewJSON: linkPreviewJSON,
		ExpiresAt:       g.resolveAutoDeleteExpiresAt(ctx, me.UID, rp),
		CreatedAt:       time.Now(),
	}

	// SRV-2b: Hold lockUserPush (DM/Saved) or lockChannelPush (group) strictly across
	// SaveAuditMessage + PTS allocation + markOriginSession so standalone messages never
	// interleave TGMsgID/Pts with concurrent albums, and ALWAYS release BEFORE hub/draft fanout!
	var unlock func()
	if rp.ChannelType == models.ChannelTypeGroup {
		unlock = g.lockChannelPush(rp.ChannelKey)
	} else {
		unlock = g.lockUserPush(me.UID)
	}
	if err := g.store.SaveAuditMessage(ctx, audit); err != nil {
		unlock()
		return nil, true, tgerr.New(500, "MESSAGE_SAVE_FAILED")
	}
	if audit.TGMsgID > 0 {
		payload["tg_msg_id"] = audit.TGMsgID
		if updatedBytes, mErr := json.Marshal(payload); mErr == nil {
			rawBytes = updatedBytes
		}
	}
	var pts int
	if rp.ChannelType == models.ChannelTypeGroup {
		pts = g.logChannelPtsMessage(ctx, rp.ChannelKey, "new_message", audit)
	} else {
		pts = g.logUserPtsMessage(ctx, me.UID, "new_message", audit)
	}
	g.markOriginSession(msgID, originSessionKey, pts)
	unlock()

	// v4.6.4: Atomically clear sender's cloud draft for this chat so no ghost draft remains.
	// R17-D2: Never clear sender's draft for service messages (e.g. screenshot_taken).
	if msgType != models.MsgTypeService {
		g.clearSenderDraftAfterSend(ctx, originSessionKey, me.UID, rp)
	}

	// Fan out via shared wshub.Hub (delivers to Web Client + other online Desktop sessions!)
	if g.hub != nil {
		_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, rawBytes)
	}

	// Trigger asynchronous RFC 8291/8292 WebPush delivery for offline web subscribers
	if g.apiSrv != nil {
		preview, _ := payload["text"].(string)
		if strings.TrimSpace(preview) == "" {
			if anim, _ := payload["is_animated"].(bool); anim {
				preview = "[动图 GIF]"
			} else {
				switch msgType {
				case models.MsgTypeImage, models.MsgTypeAlbum:
					preview = "[图片]"
				case models.MsgTypeVoice:
					preview = "[语音消息]"
				case models.MsgTypeVideoNote:
					preview = "[视频消息]"
				case models.MsgTypeSticker:
					preview = "[贴纸]"
				case models.MsgTypeFile:
					preview = "[文件]"
				case models.MsgTypeService:
					if svcAct, _ := payload["service_action"].(string); svcAct == "screenshot_taken" {
						preview = "截取了屏幕截图"
					} else {
						preview = "系统消息"
					}
				default:
					preview = "您有一条新消息"
				}
			}
		}
		if g.apiSrv.ShouldRedactPushPreview(ctx, me.UID, rp.TargetID, rp.ChannelType, payload) {
			preview = "您有一条新消息"
		}
		silent, _ := payload["silent"].(bool)
		g.apiSrv.NotifyWebPushMessageWithOptions(ctx, me.UID, rp.TargetID, rp.ChannelType, me.Nickname, preview, silent)
		g.apiSrv.NotifyMessageAPNsWithOptions(ctx, me.UID, rp.TargetID, rp.ChannelType, audit.TGMsgID, me.Nickname, preview, api.APNSNotifyOptions{Silent: silent})
	}

	tgMsg, users, chats := g.mapAuditMessageClass(ctx, audit, me.UID)
	var newUpd tg.UpdateClass
	if rp.ChannelType == models.ChannelTypeGroup {
		newUpd = &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: pts, PtsCount: 1}
	} else {
		newUpd = &tg.UpdateNewMessage{Message: tgMsg, Pts: pts, PtsCount: 1}
	}
	updates := []tg.UpdateClass{}
	if randomID != 0 {
		updates = append(updates, &tg.UpdateMessageID{ID: tgMsg.GetID(), RandomID: randomID})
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

// handleSendScreenshotNotification implements Round 17 (R17-D2/D3/D4) mobile 1v1 screenshot alerts:
//   - Respects enable_screenshot_notify hot-switch (silent empty Updates when disabled).
//   - Double-insurance silent exemption for admins (models.IsAdminRole -> 0 DB write, 0 PTS, 0 push).
//   - Strictly 1v1 normal private chats (rejects groups/channels, Saved Messages, system user, blocked pairs).
//   - Never invokes checkCanSend (muted members still notify) and never clears sender draft.
//   - Enforces (uid, channelKey) 3-second debounce + random_id idempotency.
func (g *Gateway) handleSendScreenshotNotification(r *reqCtx, peer tg.InputPeerClass, replyTGID int, randomID int64) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	now := time.Now()
	settings, _ := g.store.GetSettings(r.ctx)
	if !models.EffectiveEnableScreenshotNotify(settings) {
		return &tg.Updates{Date: int(now.Unix())}, true, nil
	}
	if models.IsAdminRole(me.Role) {
		return &tg.Updates{Date: int(now.Unix())}, true, nil
	}
	rp, err := g.resolveInputPeer(r.ctx, me, peer)
	if err != nil {
		return nil, true, err
	}
	if rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" || rp.TargetID == me.UID {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	targetUser, tErr := g.store.GetUserByUID(r.ctx, rp.TargetID)
	if tErr != nil || targetUser == nil || models.IsSystemUser(rp.TargetID, targetUser.Role) {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	if g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) || g.store.IsBlocked(r.ctx, me.UID, rp.TargetID) {
		return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
	}

	res, sendErr := g.doWithRandomID(r.ctx, me.UID, randomID, func() (tg.UpdatesClass, error) {
		debKey := me.UID + "|" + rp.ChannelKey
		nowT := time.Now()
		g.screenshotDebounceMu.Lock()
		if g.screenshotDebounce == nil {
			g.screenshotDebounce = make(map[string]time.Time)
		}
		if last, ok := g.screenshotDebounce[debKey]; ok && nowT.Sub(last) < 3*time.Second {
			g.screenshotDebounceMu.Unlock()
			return &tg.Updates{Date: int(nowT.Unix())}, nil
		}
		if len(g.screenshotDebounce) >= maxSlowModeEntries {
			cutoff := nowT.Add(-10 * time.Second)
			for k, ts := range g.screenshotDebounce {
				if ts.Before(cutoff) {
					delete(g.screenshotDebounce, k)
				}
			}
		}
		g.screenshotDebounce[debKey] = nowT
		g.screenshotDebounceMu.Unlock()

		msgID := "m_" + uuid.NewString()
		payload := map[string]any{
			"type":           models.MsgTypeService,
			"message_id":     msgID,
			"from_uid":       me.UID,
			"from_name":      me.Nickname,
			"from_username":  me.Username,
			"service_action": "screenshot_taken",
			"actor_uid":      me.UID,
			"sent_at":        nowT.UTC().Format(time.RFC3339),
		}
		if replyTGID > 0 {
			payload["reply_to_msg_id"] = replyTGID
			if replyGoID := g.idMap.ResolveGoMsgID(replyTGID); replyGoID != "" {
				payload["reply_to_id"] = replyGoID
			}
		}
		u, _, sErr := g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, models.MsgTypeService, payload, randomID)
		return u, sErr
	})
	return res, true, sendErr
}

func resolveUploadedDocKindMT(media *tg.InputMediaUploadedDocument) string {
	if media == nil {
		return "file"
	}
	if media.ForceFile {
		return "file"
	}
	if strings.EqualFold(strings.TrimSpace(media.MimeType), "application/x-tgsticker") {
		return "sticker"
	}
	isGIF := isGIFUploadedDocument(media)
	isSticker := false
	roundMessage := false
	isVoice := false
	isVideo := false
	for _, attr := range media.Attributes {
		switch a := attr.(type) {
		case *tg.DocumentAttributeSticker:
			isSticker = true
		case *tg.DocumentAttributeAudio:
			if a.Voice {
				isVoice = true
			}
		case *tg.DocumentAttributeVideo:
			isVideo = true
			if a.RoundMessage {
				roundMessage = true
			}
		}
	}
	// R28-Iter9 (BreakJ): Strict sticker precedence regardless of attribute order.
	if isSticker {
		return "sticker"
	}
	if roundMessage {
		return "video_note"
	}
	if isGIF {
		return "gif"
	}
	if isVoice {
		return "voice"
	}
	if isVideo {
		return "video"
	}
	return "file"
}

// checkInputMediaPreCommitGroup enforces group granular media rights (including client Thumb -> SendPhotos
// on ANY non-video/non-gif InputMediaUploadedDocument regardless of ForceFile) BEFORE committing files so
// rejected writes leave 0 DB rows and 0 disk files.
func (g *Gateway) checkInputMediaPreCommitGroup(ctx context.Context, me *models.User, rp *resolvedPeer, mediaIn tg.InputMediaClass) error {
	if rp == nil || rp.ChannelType != models.ChannelTypeGroup || mediaIn == nil {
		return nil
	}
	switch m := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto, *tg.InputMediaPhoto:
		return g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false)
	case *tg.InputMediaUploadedDocument:
		kind := resolveUploadedDocKindMT(m)
		grpKind := kind
		if grpKind == "video_note" {
			grpKind = "roundvideo"
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, grpKind, false); err != nil {
			return err
		}
		if kind == "file" && isImageUploadedDocument(m) {
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
				return err
			}
		}
		if tb, _ := m.GetThumb(); tb != nil && kind != "video" && kind != "video_note" && kind != "gif" {
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *Gateway) checkPostBuildThumbGroupGuard(ctx context.Context, me *models.User, rp *resolvedPeer, msgType int, payload map[string]any) error {
	if rp == nil || rp.ChannelType != models.ChannelTypeGroup || payload == nil {
		return nil
	}
	isNonGIFThumbCarrier := (msgType == models.MsgTypeFile && !boolFromAny(payload["is_animated"]) &&
		!strings.EqualFold(strings.TrimSpace(firstNonEmptyString(payload["kind"])), "gif") &&
		!strings.EqualFold(strings.TrimSpace(firstNonEmptyString(payload["mime_type"])), "image/gif")) ||
		msgType == models.MsgTypeVoice || msgType == models.MsgTypeSticker
	if isNonGIFThumbCarrier && strings.TrimSpace(firstNonEmptyString(payload["thumb_path"])) != "" {
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
			return err
		}
	}
	return nil
}

// batchRandomIDKey deterministically combines a slice of client random_ids into a single
// idempotency key for doWithRandomID: empty -> 0, single -> rids[0], multi-item -> 0 if all
// items are 0, otherwise FNV-1a 64-bit hash clamped so 0 maps to 1 (SRV-2b).
func batchRandomIDKey(rids []int64) int64 {
	if len(rids) == 0 {
		return 0
	}
	if len(rids) == 1 {
		return rids[0]
	}
	hasNonZero := false
	var h uint64 = 14695981039346656037
	for _, rid := range rids {
		if rid != 0 {
			hasNonZero = true
		}
		u := uint64(rid)
		for b := 0; b < 8; b++ {
			h ^= uint64(byte(u >> (8 * b)))
			h *= 1099511628211
		}
	}
	if !hasNonZero {
		return 0
	}
	key := int64(h)
	if key == 0 {
		key = 1
	}
	return key
}

func (g *Gateway) buildMediaPayloadFromInput(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgID string,
	caption string,
	mediaIn tg.InputMediaClass,
	nowISO string,
) (int, map[string]any, error) {
	return g.buildMediaPayloadFromInputOpts(ctx, me, rp, msgID, caption, mediaIn, nowISO, false)
}

func (g *Gateway) buildMediaPayloadFromInputOpts(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgID string,
	caption string,
	mediaIn tg.InputMediaClass,
	nowISO string,
	deferCleanup bool,
) (int, map[string]any, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, nil, errRequestCanceled
	}
	switch media := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto:
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return 0, nil, err
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
			return 0, nil, err
		}
		ttl, hasTTL := media.GetTTLSeconds()
		isTTL := hasTTL && ttl > 0
		if isTTL && !g.isFeatureAllowed(ctx, me, "allow_auto_delete") {
			return 0, nil, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(ctx, me.UID, media.File, nil, "image", "image/jpeg", isTTL, nil, deferCleanup)
		if err != nil {
			if errors.Is(err, errRequestCanceled) || (ctx != nil && ctx.Err() != nil) {
				return 0, nil, errRequestCanceled
			}
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return 0, nil, rpcErr
			}
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		_ = g.idMap.FileIDNotEqual(mf.FileID, inputFileIDOf(media.File))
		payload := map[string]any{
			"type":          models.MsgTypeImage,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           g.signBridgedMediaURL(mf.FileID, ""),
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		if media.Spoiler {
			payload["spoiler"] = true
		}
		if isTTL {
			payload["ttl_seconds"] = ttl
		}
		return models.MsgTypeImage, payload, nil

	case *tg.InputMediaPhoto:
		if ttl, hasTTL := media.GetTTLSeconds(); hasTTL && ttl > 0 {
			return 0, nil, tgerr.New(400, "MEDIA_TTL_INVALID")
		}
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return 0, nil, err
		}
		ip, ok := media.ID.(*tg.InputPhoto)
		if !ok {
			return 0, nil, tgerr.New(400, "PHOTO_INVALID")
		}
		mf, authErr := g.authorizeExistingMediaReuse(ctx, me, "photo", ip.ID, ip.AccessHash, true)
		if authErr != nil {
			return 0, nil, authErr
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
			"url":           g.signBridgedMediaURL(mf.FileID, ""),
			"file_name":     mf.FileName,
			"mime_type":     mf.MimeType,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		if media.Spoiler {
			payload["spoiler"] = true
		}
		return models.MsgTypeImage, payload, nil

	case *tg.InputMediaUploadedDocument:
		kind := "file"
		msgType := models.MsgTypeFile
		var durationMS int64
		var isSticker, isAnimated, roundMessage, isVoice, isAudio, isVideo bool
		var stickerEmoji, audioTitle, audioPerformer string
		var attrW, attrH int
		var audioWaveform []byte
		isGIF := !media.ForceFile && isGIFUploadedDocument(media)
		for _, attr := range media.Attributes {
			switch a := attr.(type) {
			case *tg.DocumentAttributeSticker:
				if !media.ForceFile {
					isSticker = true
					stickerEmoji = strings.TrimSpace(a.Alt)
				}
			case *tg.DocumentAttributeAnimated:
				if !media.ForceFile {
					isAnimated = true
				}
			case *tg.DocumentAttributeImageSize:
				if a.W > 0 && a.H > 0 {
					attrW, attrH = a.W, a.H
				}
			case *tg.DocumentAttributeAudio:
				if !isSticker {
					if a.Voice && !media.ForceFile {
						isVoice = true
					} else if !a.Voice && !media.ForceFile {
						isAudio = true
						if tStr, ok := a.GetTitle(); ok && strings.TrimSpace(tStr) != "" {
							audioTitle = strings.TrimSpace(tStr)
						}
						if pStr, ok := a.GetPerformer(); ok && strings.TrimSpace(pStr) != "" {
							audioPerformer = strings.TrimSpace(pStr)
						}
					}
					durationMS = int64(a.Duration) * 1000
					if wf, ok := a.GetWaveform(); ok && len(wf) > 0 {
						audioWaveform = append([]byte(nil), wf...)
					}
				}
			case *tg.DocumentAttributeVideo:
				if !isSticker {
					if !media.ForceFile {
						isVideo = true
						if a.RoundMessage {
							roundMessage = true
						}
					}
					durationMS = int64(a.Duration * 1000)
					if a.W > 0 && a.H > 0 {
						attrW, attrH = a.W, a.H
					}
				}
			}
		}
		if !media.ForceFile && strings.EqualFold(strings.TrimSpace(media.MimeType), "application/x-tgsticker") {
			isSticker = true
		}
		if media.ForceFile {
			kind = "file"
			msgType = models.MsgTypeFile
			isGIF = false
			isAnimated = false
			isSticker = false
			isVoice = false
			isAudio = false
			isVideo = false
			roundMessage = false
		} else if isSticker {
			// R28-Iter9 (BreakJ): Strict sticker precedence regardless of attribute order.
			kind = "sticker"
			msgType = models.MsgTypeSticker
			roundMessage = false
			isGIF = false
			isVoice = false
			isAudio = false
			audioWaveform = nil
		} else if roundMessage {
			kind = "video_note"
			msgType = models.MsgTypeVideoNote
			isAnimated = false
			isGIF = false
			isVoice = false
			isAudio = false
		} else if isGIF {
			kind = "gif"
			msgType = models.MsgTypeFile
			isAnimated = true
			isVoice = false
			isAudio = false
		} else if isVoice {
			kind = "voice"
			msgType = models.MsgTypeVoice
			isAudio = false
		} else if isVideo {
			kind = "video"
			msgType = models.MsgTypeVideoNote
			isAudio = false
		}
		if !isGIF && !isSticker {
			isAnimated = false
		}
		if err := g.checkMediaAllowed(ctx, me, kind); err != nil {
			return 0, nil, err
		}
		if roundMessage && !g.isFeatureAllowed(ctx, me, "allow_video_notes") {
			return 0, nil, tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
		}
		if (isVoice || roundMessage) && rp != nil && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != "" && rp.TargetID != me.UID && g.store != nil {
			if targetUser, uErr := g.store.GetUserByUID(ctx, rp.TargetID); uErr == nil && targetUser != nil {
				if !g.canSendUserVoiceMessages(ctx, me, targetUser) {
					return 0, nil, tgerr.New(403, "CHAT_SEND_VOICES_FORBIDDEN")
				}
			}
		}
		if kind == "file" && isImageUploadedDocument(media) {
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
				return 0, nil, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return 0, nil, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
				return 0, nil, err
			}
		}
		ttl, hasTTL := media.GetTTLSeconds()
		isTTL := hasTTL && ttl > 0
		if isTTL && !g.isFeatureAllowed(ctx, me, "allow_auto_delete") {
			return 0, nil, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		if isTTL && (isPublicMTProtoMediaKind(kind) || strings.EqualFold(kind, "avatar") || strings.EqualFold(kind, "story")) {
			return 0, nil, tgerr.New(403, "MEDIA_INVALID")
		}
		if err := g.checkInputMediaPreCommitGroup(ctx, me, rp, media); err != nil {
			return 0, nil, err
		}
		thumbIn, _ := media.GetThumb()
		if thumbIn != nil {
			switch kind {
			case "voice":
				if !g.isFeatureAllowed(ctx, me, "allow_send_image") || !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
					return 0, nil, err
				}
				// Voice notes never carry downloadable image thumbnails.
				thumbIn = nil
			case "file", "sticker":
				if !g.isFeatureAllowed(ctx, me, "allow_send_image") || !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
					return 0, nil, err
				}
			}
		}
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(ctx, me.UID, media.File, thumbIn, kind, media.MimeType, isTTL, g.buildFileUploadPreCommitCheck(ctx, me, rp, kind, media), deferCleanup)
		if err != nil {
			if errors.Is(err, errRequestCanceled) || (ctx != nil && ctx.Err() != nil) {
				return 0, nil, errRequestCanceled
			}
			log.Printf("[mtproto] buildMediaPayloadFromInput commitInputFile failed uid=%s kind=%s mime=%s err=%v", me.UID, kind, media.MimeType, err)
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return 0, nil, rpcErr
			}
			return 0, nil, tgerr.New(400, "FILE_INVALID")
		}
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		// Strictly guarantee docID != client's uploaded InputFile.ID so tdesktop documentConvert clears uploadingData!
		_ = g.idMap.FileIDNotEqual(mf.FileID, inputFileIDOf(media.File))

		if w <= 0 && attrW > 0 {
			w, h = attrW, attrH
		}
		if durationMS <= 0 && mf.DurationMS > 0 {
			durationMS = int64(mf.DurationMS)
		}
		fileName := mf.FileName
		mimeType := mf.MimeType
		if msgType == models.MsgTypeVoice {
			fileName = "voice.ogg"
			if !strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
				mimeType = "audio/ogg"
			}
		}
		payload := map[string]any{
			"type":          msgType,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           g.signBridgedMediaURL(mf.FileID, ""),
			"file_name":     fileName,
			"mime_type":     mimeType,
			"size_bytes":    mf.SizeBytes,
			"duration_ms":   durationMS,
			"sent_at":       nowISO,
		}
		if media.ForceFile {
			payload["force_file"] = true
		}
		if mf.ThumbKey != "" {
			payload["thumb_path"] = mf.ThumbKey
			payload["thumb_url"] = g.signBridgedMediaURL(mf.FileID, "m")
		}
		if msgType == models.MsgTypeVoice {
			payload["voice"] = true
			if len(audioWaveform) > 0 {
				payload["waveform"] = base64.StdEncoding.EncodeToString(audioWaveform)
			}
		} else if isAudio && msgType == models.MsgTypeFile {
			payload["is_audio"] = true
			if audioTitle != "" {
				payload["audio_title"] = audioTitle
			}
			if audioPerformer != "" {
				payload["audio_performer"] = audioPerformer
			}
		}
		if isSticker {
			if stickerEmoji == "" {
				stickerEmoji = "😊"
			}
			payload["emoji"] = stickerEmoji
			if caption == "" {
				payload["text"] = stickerEmoji
			}
			isTGS := strings.EqualFold(mf.MimeType, "application/x-tgsticker") || strings.HasSuffix(strings.ToLower(mf.FileName), ".tgs")
			payload["is_tgs"] = isTGS
			payload["is_lottie"] = isTGS
		}
		if isAnimated {
			payload["is_animated"] = true
		}
		if roundMessage || (msgType == models.MsgTypeVideoNote && isRoundVideoMediaFileKindMT(mf)) {
			payload["is_round"] = true
			payload["round_message"] = true
			payload["kind"] = "video_note"
		}
		if media.Spoiler {
			payload["spoiler"] = true
		}
		if ttl, ok := media.GetTTLSeconds(); ok && ttl > 0 {
			payload["ttl_seconds"] = ttl
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return msgType, payload, nil

	case *tg.InputMediaDocument:
		if ttl, hasTTL := media.GetTTLSeconds(); hasTTL && ttl > 0 {
			return 0, nil, tgerr.New(400, "MEDIA_TTL_INVALID")
		}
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
				"sticker_url":   "/api/v1/stickers/builtin/" + item.FileName,
				"is_lottie":     true,
				"sent_at":       nowISO,
			}
			return models.MsgTypeSticker, payload, nil
		}
		// 2. Check Admin/DB sticker packs!
		g.dbStickerMu.RLock()
		dbRef, hasDB := g.dbStickerByDocID[idoc.ID]
		g.dbStickerMu.RUnlock()
		if !hasDB {
			g.refreshDBStickerCache(ctx, me.UID)
			g.dbStickerMu.RLock()
			dbRef, hasDB = g.dbStickerByDocID[idoc.ID]
			g.dbStickerMu.RUnlock()
		}
		if hasDB {
			if err := g.checkMediaAllowed(ctx, me, "sticker"); err != nil {
				return 0, nil, err
			}
			emo := strings.TrimSpace(dbRef.Item.Emoji)
			if emo == "" {
				emo = "😀"
			}
			payload := map[string]any{
				"type":              models.MsgTypeSticker,
				"message_id":        msgID,
				"from_uid":          me.UID,
				"from_name":         me.Nickname,
				"from_username":     me.Username,
				"text":              emo,
				"emoji":             emo,
				"sticker_id":        strconv.FormatInt(dbRef.DocID, 10),
				"db_sticker_doc_id": strconv.FormatInt(dbRef.DocID, 10),
				"pack_id":           dbRef.PackID,
				"sticker_url":       dbRef.Item.MediaURL,
				"is_lottie":         strings.EqualFold(dbRef.Item.Format, "tgs"),
				"sent_at":           nowISO,
			}
			return models.MsgTypeSticker, payload, nil
		}
		// 3. Check built-in GIFs!
		if bi, ok := lookupBuiltinGIFByDocID(idoc.ID); ok {
			if err := g.checkMediaAllowed(ctx, me, "gif"); err != nil {
				return 0, nil, err
			}
			url := "/api/v1/gifs/builtin/" + bi.GifID + ".gif"
			mimeStr := "image/gif"
			fileName := bi.GifID + ".gif"
			sizeBytes := bi.SizeBytes
			if data, _, isMP4, ok2 := g.lookupBuiltinGIFMediaByDocID(idoc.ID); ok2 && len(data) > 0 {
				sizeBytes = int64(len(data))
				if isMP4 {
					mimeStr = "video/mp4"
					fileName = bi.GifID + ".mp4"
				}
			}
			payload := map[string]any{
				"type":           models.MsgTypeFile,
				"message_id":     msgID,
				"from_uid":       me.UID,
				"from_name":      me.Nickname,
				"from_username":  me.Username,
				"text":           caption,
				"builtin_gif_id": bi.GifID,
				"file_id":        "builtin_" + bi.GifID,
				"url":            url,
				"thumb_url":      url,
				"file_name":      fileName,
				"mime_type":      mimeStr,
				"width":          bi.Width,
				"height":         bi.Height,
				"size_bytes":     sizeBytes,
				"is_animated":    true,
				"sent_at":        nowISO,
			}
			if media.Spoiler {
				payload["spoiler"] = true
			}
			return models.MsgTypeFile, payload, nil
		}
		// 4. Pre-uploaded document reference (via messages.uploadMedia, saved GIF re-send, or forward)
		mf, authErr := g.authorizeExistingMediaReuse(ctx, me, "doc", idoc.ID, idoc.AccessHash, true)
		if authErr != nil {
			return 0, nil, authErr
		}
		kind := strings.ToLower(strings.TrimSpace(mf.Kind))
		mfMime := strings.ToLower(strings.TrimSpace(mf.MimeType))
		isGIFCompat := isAuthoritativeGIFMediaFile(mf)
		isAnimatedGIF := isGIFCompat && (kind == "gif" || mfMime == "image/gif")
		if !isAnimatedGIF && isGIFCompat && g.store != nil {
			if savedList, sErr := g.store.ListUserGIFs(ctx, me.UID, 200); sErr == nil {
				for _, sg := range savedList {
					if sg.GifID == mf.FileID || extractMediaFileIDFromURL(sg.URL) == mf.FileID {
						isAnimatedGIF = true
						break
					}
				}
			}
		}
		msgType := models.MsgTypeFile
		if isAnimatedGIF {
			kind = "gif"
			msgType = models.MsgTypeFile
		} else {
			switch kind {
			case "voice":
				msgType = models.MsgTypeVoice
			case "video":
				msgType = models.MsgTypeVideoNote
			case "video_note", "roundvideo", "round_video":
				kind = "roundvideo"
				msgType = models.MsgTypeVideoNote
			case "image":
				msgType = models.MsgTypeImage
			case "sticker":
				msgType = models.MsgTypeSticker
			default:
				kind = "file"
			}
		}
		if err := g.checkMediaAllowed(ctx, me, kind); err != nil {
			return 0, nil, err
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, kind, false); err != nil {
			return 0, nil, err
		}
		mfCat := detectUploadedMediaCategory(nil, mf.FileName, mf.MimeType)
		isGIFFile := kind == "gif" || mfMime == "image/gif" || mfCat == "gif"
		if !isGIFFile && (kind == "file" || kind == "voice" || kind == "sticker") && strings.TrimSpace(mf.ThumbKey) != "" {
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") || !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return 0, nil, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
				return 0, nil, err
			}
		}
		if kind == "file" {
			if mfMime == "image/gif" || mfCat == "gif" {
				if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
				}
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "gif", false); err != nil {
					return 0, nil, err
				}
			} else if strings.HasPrefix(mfMime, "image/") || mfCat == "image" {
				if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
				if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
				}
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
					return 0, nil, err
				}
			}
			if strings.HasPrefix(mfMime, "video/") || mfCat == "video" {
				if !g.isFeatureAllowed(ctx, me, "allow_send_video") {
					return 0, nil, tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
				}
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "video", false); err != nil {
					return 0, nil, err
				}
			}
		}
		w, h := g.getMediaDims(mf.FileID)
		if w <= 0 || h <= 0 {
			w, h = mf.Width, mf.Height
		}
		mimeStr := mf.MimeType
		if isAnimatedGIF && mimeStr == "" {
			mimeStr = "video/mp4"
		}
		payload := map[string]any{
			"type":          msgType,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          caption,
			"file_id":       mf.FileID,
			"url":           g.signBridgedMediaURL(mf.FileID, ""),
			"file_name":     mf.FileName,
			"mime_type":     mimeStr,
			"size_bytes":    mf.SizeBytes,
			"sent_at":       nowISO,
		}
		if mf.DurationMS > 0 {
			payload["duration_ms"] = mf.DurationMS
		}
		if mf.ThumbKey != "" {
			payload["thumb_path"] = mf.ThumbKey
			payload["thumb_url"] = g.signBridgedMediaURL(mf.FileID, "m")
		}
		if isAnimatedGIF {
			payload["is_animated"] = true
		}
		if kind == "roundvideo" || isRoundVideoMediaFileKindMT(mf) {
			payload["is_round"] = true
			payload["round_message"] = true
			payload["kind"] = "video_note"
		}
		if media.Spoiler {
			payload["spoiler"] = true
		}
		if w > 0 && h > 0 {
			payload["width"] = w
			payload["height"] = h
		}
		return msgType, payload, nil
	}
	return 0, nil, nil
}

func isAuthoritativeGIFMediaFile(mf *models.MediaFile) bool {
	if mf == nil {
		return false
	}
	mfKind := strings.ToLower(strings.TrimSpace(mf.Kind))
	mfMime := strings.ToLower(strings.TrimSpace(mf.MimeType))
	if mfKind == "video_note" || mfKind == "roundvideo" || mfKind == "round_video" || mfKind == "sticker" || mfKind == "voice" {
		return false
	}
	if mfMime == "image/gif" {
		return true
	}
	if mfKind == "gif" && (mfMime == "" || strings.HasPrefix(mfMime, "video/")) {
		return true
	}
	return false
}

func isRoundVideoMediaFileKindMT(mf *models.MediaFile) bool {
	if mf == nil {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(mf.Kind))
	return k == "video_note" || k == "roundvideo" || k == "round_video"
}

func isKnownBuiltinGIFIDMT(id string) bool {
	clean := strings.TrimSpace(id)
	clean = strings.TrimSuffix(clean, ".gif")
	for strings.HasPrefix(clean, "builtin_") {
		clean = strings.TrimPrefix(clean, "builtin_")
	}
	if clean == "" {
		return false
	}
	_, ok := lookupBuiltinGIFByID("builtin_" + clean)
	return ok
}

func isKnownBuiltinGIFURLMT(raw string) bool {
	u := strings.TrimSpace(raw)
	if !strings.HasPrefix(u, "/api/v1/gifs/builtin/") {
		return false
	}
	rest := strings.TrimPrefix(u, "/api/v1/gifs/builtin/")
	if strings.ContainsAny(rest, "?#") {
		return false
	}
	return !strings.Contains(rest, "/") && isKnownBuiltinGIFIDMT(rest)
}

func containsBuiltinGIFURLPathMT(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	if strings.Contains(strings.ToLower(u), "/api/v1/gifs/builtin/") {
		return true
	}
	candPath := u
	if parsed, err := url.Parse(u); err == nil && parsed != nil && parsed.Path != "" {
		candPath = parsed.Path
	} else if q := strings.IndexAny(candPath, "?#"); q >= 0 {
		candPath = candPath[:q]
	}
	if unesc, err := url.PathUnescape(candPath); err == nil && unesc != "" {
		candPath = unesc
	}
	cleaned := path.Clean("/" + strings.TrimLeft(strings.ReplaceAll(candPath, "\\", "/"), "/"))
	if strings.Contains(strings.ToLower(cleaned), "/api/v1/gifs/builtin/") {
		return true
	}
	if unescRaw, err := url.PathUnescape(u); err == nil && strings.Contains(strings.ToLower(unescRaw), "/api/v1/gifs/builtin/") {
		return true
	}
	return false
}

func payloadHasBuiltinGIFRefMT(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	if isKnownBuiltinGIFIDMT(firstNonEmptyString(payload["builtin_gif_id"])) {
		return true
	}
	for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url"} {
		if u := strings.TrimSpace(firstNonEmptyString(payload[k])); u != "" && containsBuiltinGIFURLPathMT(u) {
			return true
		}
	}
	for _, arrKey := range []string{"items", "media", "attachments"} {
		if arr, ok := payload[arrKey].([]any); ok {
			for _, elem := range arr {
				if em, ok2 := elem.(map[string]any); ok2 && payloadHasBuiltinGIFRefMT(em) {
					return true
				}
			}
		} else if em, ok := payload[arrKey].(map[string]any); ok && payloadHasBuiltinGIFRefMT(em) {
			return true
		}
	}
	return false
}

func payloadIsRoundVideoMT(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	if boolFromAny(payload["round_message"]) || boolFromAny(payload["is_round"]) {
		return true
	}
	k := strings.ToLower(strings.TrimSpace(firstNonEmptyString(payload["kind"])))
	return k == "video_note" || k == "roundvideo" || k == "round_video"
}

func extractOSSStorageKeyFromURLMT(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || hasUnsafeURLCharsOrTraversalMT(raw, parsed) {
		return ""
	}
	p := parsed.Path
	if !strings.HasPrefix(p, "/oss-media/") ||
		!strings.HasPrefix(parsed.EscapedPath(), "/oss-media/") ||
		(parsed.RawPath != "" && !strings.HasPrefix(parsed.RawPath, "/oss-media/")) {
		return ""
	}
	rest := strings.TrimPrefix(p, "/oss-media/")
	if rest == "" || strings.HasPrefix(rest, "/") {
		return ""
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	return rest
}

func (g *Gateway) isOwnMediaHostMT(ctx context.Context, host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || g == nil {
		return false
	}
	candidates := []string{g.cfg.PublicAPIURL, g.cfg.MediaCDNBaseURL}
	if g.store != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if sys, err := g.store.GetSettings(ctx); err == nil {
			candidates = append(candidates, sys.MediaCDNURLs...)
		}
	}
	for _, base := range candidates {
		base = strings.TrimSpace(base)
		if base == "" {
			continue
		}
		if bu, err := url.Parse(base); err == nil && bu != nil && bu.Host != "" && strings.EqualFold(bu.Host, h) {
			return true
		}
	}
	return false
}

func (g *Gateway) resolvePayloadMediaFileMT(ctx context.Context, pm map[string]any) *models.MediaFile {
	if g == nil || g.store == nil || pm == nil {
		return nil
	}
	for _, k := range []string{"file_id", "media_file_id"} {
		if fid := strings.TrimSpace(firstNonEmptyString(pm[k])); fid != "" {
			if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
				return mf
			}
		}
	}
	for _, k := range []string{"url", "media_url"} {
		u := strings.TrimSpace(firstNonEmptyString(pm[k]))
		if u == "" {
			continue
		}
		if fid := extractMediaFileIDFromURL(u); fid != "" {
			if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
				return mf
			}
		}
		if key := extractOSSStorageKeyFromURLMT(u); key != "" {
			if mf, err := g.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
				return mf
			}
		}
		lowerU := strings.ToLower(u)
		if !strings.HasPrefix(lowerU, "http://") && !strings.HasPrefix(lowerU, "https://") &&
			!strings.Contains(u, "/") && !strings.ContainsAny(u, "?# \t\r\n") {
			if mf, err := g.store.GetMediaFile(ctx, u); err == nil && mf != nil {
				return mf
			}
		}
	}
	return nil
}

func (g *Gateway) resolveSecondaryURLMediaFilesMT(ctx context.Context, raw string) []*models.MediaFile {
	if g == nil || g.store == nil {
		return nil
	}
	u := strings.TrimSpace(raw)
	if u == "" {
		return nil
	}
	var out []*models.MediaFile
	seen := make(map[string]struct{}, 2)
	add := func(mf *models.MediaFile) {
		if mf == nil {
			return
		}
		if _, dup := seen[mf.FileID]; dup {
			return
		}
		seen[mf.FileID] = struct{}{}
		out = append(out, mf)
	}
	if fid := extractMediaFileIDFromURL(u); fid != "" {
		if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			add(mf)
		}
	}
	if key := extractOSSStorageKeyFromURLMT(u); key != "" {
		if mf, err := g.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
			add(mf)
		}
	}
	lowerU := strings.ToLower(u)
	if !strings.HasPrefix(lowerU, "http://") && !strings.HasPrefix(lowerU, "https://") &&
		!strings.Contains(u, "/") && !strings.ContainsAny(u, "?# \t\r\n") {
		if mf, err := g.store.GetMediaFile(ctx, u); err == nil && mf != nil {
			add(mf)
		}
	}
	// Store-parity scan: ensure any URL matching store.extractMediaFileIDFromStoreURL or /oss-media/
	// substring is also evaluated against global flags and group media rights.
	clean := u
	if q := strings.IndexAny(clean, "?#"); q >= 0 {
		clean = clean[:q]
	}
	if idx := strings.Index(clean, "/api/v1/media/"); idx >= 0 {
		rest := clean[idx+len("/api/v1/media/"):]
		if sep := strings.IndexByte(rest, '/'); sep >= 0 {
			rest = rest[:sep]
		}
		if fid := strings.TrimSpace(rest); fid != "" {
			if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
				add(mf)
			}
		}
	}
	if idx := strings.Index(clean, "/oss-media/"); idx >= 0 {
		key := strings.TrimPrefix(strings.TrimSpace(clean[idx+len("/oss-media/"):]), "/")
		if key != "" {
			if mf, err := g.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
				add(mf)
			}
		}
	}
	return out
}

func (g *Gateway) checkSecondaryPayloadMediaMIMEsMT(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	msgType int,
	isRound bool,
	pm map[string]any,
	primaryMF *models.MediaFile,
) error {
	if g == nil || g.store == nil || pm == nil {
		return nil
	}
	topIsOrig := boolFromAny(pm["is_original"])
	var skipPrimaryID string
	if primaryMF != nil {
		pKind := strings.ToLower(strings.TrimSpace(primaryMF.Kind))
		pMime := strings.ToLower(strings.TrimSpace(primaryMF.MimeType))
		if semi := strings.IndexByte(pMime, ';'); semi >= 0 {
			pMime = strings.TrimSpace(pMime[:semi])
		}
		pCat := detectUploadedMediaCategory(nil, primaryMF.FileName, primaryMF.MimeType)
		hasPrimaryThumb := strings.TrimSpace(primaryMF.ThumbKey) != ""
		switch msgType {
		case models.MsgTypeSticker:
			if pKind == "sticker" && !hasPrimaryThumb {
				skipPrimaryID = primaryMF.FileID
			}
		case models.MsgTypeVideoNote:
			if isRound {
				if isRoundVideoMediaFileKindMT(primaryMF) {
					skipPrimaryID = primaryMF.FileID
				}
			} else if pKind == "video" && (strings.HasPrefix(pMime, "video/") || pCat == "video") {
				skipPrimaryID = primaryMF.FileID
			}
		case models.MsgTypeVoice:
			if pKind == "voice" && !hasPrimaryThumb {
				skipPrimaryID = primaryMF.FileID
			}
		case models.MsgTypeImage:
			if strings.HasPrefix(pMime, "image/") && pMime != "image/gif" && pKind != "file" &&
				pKind != "sticker" && pKind != "voice" && pKind != "gif" && pKind != "video" &&
				!isRoundVideoMediaFileKindMT(primaryMF) && !topIsOrig && pCat != "video" && pCat != "gif" {
				skipPrimaryID = primaryMF.FileID
			}
		case models.MsgTypeFile:
			if !isRoundVideoMediaFileKindMT(primaryMF) && pKind != "sticker" && pKind != "voice" &&
				pKind != "gif" && pKind != "video" && pKind != "image" && pKind != "photo" && pKind != "avatar" &&
				pMime != "image/gif" && !strings.HasPrefix(pMime, "image/") &&
				!strings.HasPrefix(pMime, "video/") && pCat == "" && !hasPrimaryThumb {
				skipPrimaryID = primaryMF.FileID
			}
		}
	}

	seenMF := make(map[string]bool, 8)
	checkMF := func(mf *models.MediaFile, isOrig bool) error {
		if mf == nil {
			return nil
		}
		if skipPrimaryID != "" && mf.FileID == skipPrimaryID {
			return nil
		}
		if prevOrig, ok := seenMF[mf.FileID]; ok && (prevOrig || !isOrig) {
			return nil
		}
		seenMF[mf.FileID] = isOrig

		k := strings.ToLower(strings.TrimSpace(mf.Kind))
		m := strings.ToLower(strings.TrimSpace(mf.MimeType))
		if semi := strings.IndexByte(m, ';'); semi >= 0 {
			m = strings.TrimSpace(m[:semi])
		}
		cat := detectUploadedMediaCategory(nil, mf.FileName, mf.MimeType)
		isGIF := k == "gif" || m == "image/gif" || cat == "gif"
		hasClientThumb := strings.TrimSpace(mf.ThumbKey) != ""
		if !isGIF && (k == "file" || k == "voice" || k == "sticker") && hasClientThumb {
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") || !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
				return err
			}
		}
		if isRoundVideoMediaFileKindMT(mf) {
			if !g.isFeatureAllowed(ctx, me, "allow_video_notes") {
				return tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "roundvideo", false)
		}
		if k == "sticker" {
			if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
				return tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "sticker", false)
		}
		if k == "voice" {
			if !g.isFeatureAllowed(ctx, me, "allow_send_voice") {
				return tgerr.New(403, "CHAT_SEND_VOICES_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "voice", false)
		}
		if isGIF {
			if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
				return tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "gif", false)
		}
		if k == "video" || strings.HasPrefix(m, "video/") || cat == "video" {
			if !g.isFeatureAllowed(ctx, me, "allow_send_video") {
				return tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "video", false)
		}
		if k == "image" || k == "photo" || k == "avatar" || strings.HasPrefix(m, "image/") || cat == "image" {
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
				return tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if (msgType == models.MsgTypeFile || k == "file" || isOrig) && !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
			return g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false)
		}
		if !g.isFeatureAllowed(ctx, me, "allow_send_file") {
			return tgerr.New(403, "CHAT_SEND_DOCS_FORBIDDEN")
		}
		return g.checkGroupGranularMediaAllowed(ctx, me, rp, "file", false)
	}

	// Enforce image + group SendPhotos guards whenever a non-GIF file, voice, or sticker payload
	// explicitly carries thumb_path (even if primaryMF is nil or resolved separately).
	isNonGIFThumbCarrier := (msgType == models.MsgTypeFile && !boolFromAny(pm["is_animated"]) &&
		!strings.EqualFold(strings.TrimSpace(firstNonEmptyString(pm["kind"])), "gif") &&
		!strings.EqualFold(strings.TrimSpace(firstNonEmptyString(pm["mime_type"])), "image/gif")) ||
		msgType == models.MsgTypeVoice || msgType == models.MsgTypeSticker
	if isNonGIFThumbCarrier && strings.TrimSpace(firstNonEmptyString(pm["thumb_path"])) != "" {
		if !g.isFeatureAllowed(ctx, me, "allow_send_image") || !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
			return tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
			return err
		}
	}
	if primaryMF != nil {
		if err := checkMF(primaryMF, topIsOrig); err != nil {
			return err
		}
	}

	var walk func(obj map[string]any, depth int) error
	walk = func(obj map[string]any, depth int) error {
		if obj == nil || depth > 8 {
			return nil
		}
		localOrig := topIsOrig || boolFromAny(obj["is_original"])
		for _, k := range []string{"file_id", "media_file_id", "video_file_id", "thumb_file_id", "sticker_id", "gif_id"} {
			if fid := strings.TrimSpace(firstNonEmptyString(obj[k])); fid != "" {
				if mf, err := g.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
					if err := checkMF(mf, localOrig); err != nil {
						return err
					}
				}
			}
		}
		for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url"} {
			if u := strings.TrimSpace(firstNonEmptyString(obj[k])); u != "" {
				for _, mf := range g.resolveSecondaryURLMediaFilesMT(ctx, u) {
					if err := checkMF(mf, localOrig); err != nil {
						return err
					}
				}
			}
		}
		for _, arrKey := range []string{"items", "media", "attachments"} {
			if arr, ok := obj[arrKey].([]any); ok {
				for _, elem := range arr {
					if em, ok2 := elem.(map[string]any); ok2 && em != nil {
						if err := walk(em, depth+1); err != nil {
							return err
						}
					}
				}
			} else if em, ok := obj[arrKey].(map[string]any); ok && em != nil {
				if err := walk(em, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(pm, 0)
}

func payloadHasNonBuiltinSecondaryMediaMT(pm map[string]any) bool {
	if pm == nil {
		return false
	}
	for _, k := range []string{"thumb_file_id", "video_file_id", "sticker_id", "gif_id"} {
		if strings.TrimSpace(firstNonEmptyString(pm[k])) != "" {
			return true
		}
	}
	for _, k := range []string{"file_id", "media_file_id"} {
		if v := strings.TrimSpace(firstNonEmptyString(pm[k])); v != "" && !isKnownBuiltinGIFIDMT(v) {
			return true
		}
	}
	for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url"} {
		if u := strings.TrimSpace(firstNonEmptyString(pm[k])); u != "" && !isKnownBuiltinGIFURLMT(u) {
			return true
		}
	}
	for _, arrKey := range []string{"items", "media", "attachments"} {
		if arr, ok := pm[arrKey].([]any); ok && len(arr) > 0 {
			return true
		}
		if m, ok := pm[arrKey].(map[string]any); ok && len(m) > 0 {
			return true
		}
	}
	return false
}

func isKnownBuiltinGIFPayloadMT(pm map[string]any) bool {
	if pm == nil || payloadHasNonBuiltinSecondaryMediaMT(pm) {
		return false
	}
	u1 := strings.TrimSpace(firstNonEmptyString(pm["url"]))
	u2 := strings.TrimSpace(firstNonEmptyString(pm["media_url"]))
	b1 := isKnownBuiltinGIFURLMT(u1)
	b2 := isKnownBuiltinGIFURLMT(u2)
	if (u1 != "" && !b1) || (u2 != "" && !b2) {
		return false
	}
	return b1 || b2 || isKnownBuiltinGIFIDMT(firstNonEmptyString(pm["builtin_gif_id"]))
}

func (g *Gateway) payloadHasUnrelatedSecondaryMediaMT(ctx context.Context, pm map[string]any, mf *models.MediaFile) bool {
	if pm == nil || mf == nil {
		return false
	}
	for _, k := range []string{"video_file_id", "sticker_id", "gif_id"} {
		if strings.TrimSpace(firstNonEmptyString(pm[k])) != "" {
			return true
		}
	}
	for _, k := range []string{"file_id", "media_file_id", "thumb_file_id"} {
		if fid := strings.TrimSpace(firstNonEmptyString(pm[k])); fid != "" && fid != mf.FileID {
			return true
		}
	}
	matchesMFOSSKey := func(key string) bool {
		if key == "" {
			return false
		}
		return (mf.StorageKey != "" && key == mf.StorageKey) ||
			(mf.TranscodedKey != "" && key == mf.TranscodedKey) ||
			(mf.ThumbKey != "" && key == mf.ThumbKey) ||
			(mf.PreviewKey != "" && key == mf.PreviewKey) ||
			(mf.PosterKey != "" && key == mf.PosterKey)
	}
	for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url"} {
		u := strings.TrimSpace(firstNonEmptyString(pm[k]))
		if u == "" {
			continue
		}
		parsed, pErr := url.Parse(u)
		if pErr != nil || hasUnsafeURLCharsOrTraversalMT(u, parsed) {
			return true
		}
		if parsed.Scheme != "" || parsed.Host != "" {
			if !g.isOwnMediaHostMT(ctx, parsed.Host) {
				return true
			}
		}
		if fid := extractMediaFileIDFromURL(u); fid != "" && fid == mf.FileID {
			continue
		}
		if key := extractOSSStorageKeyFromURLMT(u); matchesMFOSSKey(key) {
			continue
		}
		if u == mf.FileID && parsed.Scheme == "" && parsed.Host == "" && parsed.RawQuery == "" && parsed.Fragment == "" &&
			!strings.ContainsAny(u, "/\\?# \t\r\n:") {
			continue
		}
		return true
	}
	for _, arrKey := range []string{"items", "media", "attachments"} {
		if arr, ok := pm[arrKey].([]any); ok && len(arr) > 0 {
			return true
		}
		if m, ok := pm[arrKey].(map[string]any); ok && len(m) > 0 {
			return true
		}
	}
	return false
}

func nonGIFMediaKindFromMsgType(msgType int, payload map[string]any) string {
	if msgType == models.MsgTypeVideoNote && payloadIsRoundVideoMT(payload) {
		return "roundvideo"
	}
	switch msgType {
	case models.MsgTypeImage, models.MsgTypeAlbum:
		return "image"
	case models.MsgTypeVoice:
		return "voice"
	case models.MsgTypeVideoNote:
		return "video"
	case models.MsgTypeSticker:
		return "sticker"
	case models.MsgTypePoll:
		return "poll"
	case models.MsgTypeFile:
		return "file"
	default:
		return "text"
	}
}

func mediaKindFromMsgType(msgType int, payload map[string]any) string {
	// Round video notes are NEVER classified as GIF (even if payload carries spoofed is_animated: true).
	if msgType == models.MsgTypeVideoNote && payloadIsRoundVideoMT(payload) {
		return "roundvideo"
	}
	if msgType == models.MsgTypeImage || msgType == models.MsgTypeFile || msgType == models.MsgTypeVideoNote || msgType == models.MsgTypeText {
		if payloadHasBuiltinGIFRefMT(payload) {
			return "gif"
		}
		if msgType != models.MsgTypeText {
			if boolFromAny(payload["is_animated"]) || boolFromAny(payload["is_gif"]) {
				return "gif"
			}
		}
	}
	return nonGIFMediaKindFromMsgType(msgType, payload)
}

func (g *Gateway) handleSendMedia(
	r *reqCtx,
	me *models.User,
	rp *resolvedPeer,
	req *tg.MessagesSendMediaRequest,
) (*tg.Updates, bool, error) {
	ctx := r.ctx
	if ctx != nil && ctx.Err() != nil {
		return nil, true, errRequestCanceled
	}
	msgID := uuid.NewString()
	nowISO := time.Now().UTC().Format(time.RFC3339)

	if eff, ok := req.GetEffect(); ok && eff != 0 {
		if !g.isFeatureAllowed(ctx, me, "allow_message_effects") {
			return nil, true, tgerr.New(403, "MESSAGE_EFFECTS_DISABLED_BY_ADMIN")
		}
	}
	if schedDate, ok := req.GetScheduleDate(); ok && schedDate > int(time.Now().Unix()) {
		if !g.isFeatureAllowed(ctx, me, "allow_scheduled_messages") {
			return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
		}
	}

	attachCommon := func(payload map[string]any) {
		if rt, ok := req.GetReplyTo(); ok {
			g.applyReplyToPayload(payload, rt, rp.ChannelKey, rp.ChannelType)
		}
		if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}
		if req.Silent {
			payload["silent"] = true
		}
		if eff, ok := req.GetEffect(); ok && eff != 0 {
			payload["effect_id"] = strconv.FormatInt(eff, 10)
		}
	}

	dispatchOrSchedule := func(msgType int, payload map[string]any) (*tg.Updates, bool, error) {
		attachCommon(payload)
		if postID, _ := payload["channel_comment_post_id"].(string); postID != "" {
			if !g.isFeatureAllowed(ctx, me, "allow_channel_comments") {
				return nil, true, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
			}
		}
		// SRV-1b: Verify client connection is still live immediately before entering Phase 2 persistence.
		if ctx != nil && ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		commitCtx, commitCancel := detachedCommitContext(ctx)
		defer commitCancel()
		if schedDate, ok := req.GetScheduleDate(); ok && schedDate > int(time.Now().Unix()) {
			repeatPeriod, _ := req.GetScheduleRepeatPeriod()
			return g.scheduleMTProtoMessageWithOptions(commitCtx, me, rp, msgID, msgType, payload, schedDate, req.RandomID, repeatPeriod, req.Silent)
		}
		if err := g.checkAndConsumeSlowMode(commitCtx, me, rp); err != nil {
			return nil, true, err
		}
		upd, handled, sendErr := g.persistAndFanoutMessage(commitCtx, r.session.key(), me, rp, msgID, msgType, payload, req.RandomID)
		if sendErr == nil {
			g.markTTLMediaPayloadFiles(commitCtx, me.UID, payload)
			g.maybeSyncChannelCommentFromReply(commitCtx, me, rp, msgID, payload)
			if anim, _ := payload["is_animated"].(bool); anim && msgType != models.MsgTypeSticker {
				g.recordSentGIF(commitCtx, me.UID, payload)
			} else if msgType == models.MsgTypeSticker {
				g.recordSentSticker(commitCtx, me.UID, payload)
			}
		}
		return upd, handled, sendErr
	}

	baseHasLink := messageHasLinkOrTextURL(req.Message, req.Entities)
	if baseHasLink {
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "", true); err != nil {
			return nil, true, err
		}
	}
	if err := g.checkInputMediaPreCommitGroup(ctx, me, rp, req.Media); err != nil {
		return nil, true, err
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, true, errRequestCanceled
	}
	if msgType, payload, err := g.buildMediaPayloadFromInputOpts(ctx, me, rp, msgID, req.Message, req.Media, nowISO, true); err != nil {
		return nil, true, err
	} else if payload != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, mediaKindFromMsgType(msgType, payload), baseHasLink); err != nil {
			return nil, true, err
		}
		if err := g.checkPostBuildThumbGroupGuard(ctx, me, rp, msgType, payload); err != nil {
			return nil, true, err
		}
		upd, handled, sendErr := dispatchOrSchedule(msgType, payload)
		if sendErr == nil {
			g.releaseUploadedInputMedia(me.UID, req.Media)
			g.consumeDirectUploadMediaFromInputMedia(me.UID, req.Media)
		}
		return upd, handled, sendErr
	}

	switch media := req.Media.(type) {
	// S2: Official Interactive Dice / Sports / Slot Machine Games (🎲 🎯 🏀 ⚽ 🎳 🎰)
	case *tg.InputMediaDice:
		if !g.isFeatureAllowed(ctx, me, "allow_dice_games") {
			return nil, true, tgerr.New(403, "CHAT_SEND_GAMES_FORBIDDEN")
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "sticker", baseHasLink); err != nil {
			return nil, true, err
		}
		emo, val := drawDiceOutcome(media.Emoticon)
		payload := map[string]any{
			"type":          models.MsgTypeDice,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"text":          fmt.Sprintf("%s %d", emo, val),
			"dice_emoticon": emo,
			"dice_value":    val,
			"sent_at":       nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeDice, payload)

	case *tg.InputMediaPoll:
		if !g.isFeatureAllowed(ctx, me, "allow_create_poll") {
			return nil, true, tgerr.New(403, "CHAT_SEND_POLL_FORBIDDEN")
		}
		opts := make([]models.PollOption, 0, len(media.Poll.Answers))
		for i, ans := range media.Poll.Answers {
			switch pa := ans.(type) {
			case *tg.PollAnswer:
				entJSON := ""
				if enc := encodeMessageEntities(pa.Text.Entities); len(enc) > 0 {
					if raw, mErr := json.Marshal(enc); mErr == nil {
						entJSON = string(raw)
					}
				}
				opts = append(opts, models.PollOption{Index: i, Text: pa.Text.Text, EntitiesJSON: entJSON})
			case *tg.InputPollAnswer:
				entJSON := ""
				if enc := encodeMessageEntities(pa.Text.Entities); len(enc) > 0 {
					if raw, mErr := json.Marshal(enc); mErr == nil {
						entJSON = string(raw)
					}
				}
				opts = append(opts, models.PollOption{Index: i, Text: pa.Text.Text, EntitiesJSON: entJSON})
			}
		}
		if len(opts) > api.MaxPollOptions {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
		}
		pollDesc := strings.TrimSpace(req.Message)
		hasSuperPollExt := media.Poll.OpenAnswers || media.Poll.ShuffleAnswers || media.Poll.RevotingDisabled || media.Poll.HideResultsUntilClose || pollDesc != "" || len(opts) > api.MaxPollOptionsLegacy
		if hasSuperPollExt && !g.isFeatureAllowed(ctx, me, "allow_poll_extensions") {
			return nil, true, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
		}
		sol, _ := media.GetSolution()
		solEnts, _ := media.GetSolutionEntities()
		pollHasLink := baseHasLink ||
			api.TextOrEntitiesContainURL(pollDesc, nil) ||
			messageHasLinkOrTextURL(media.Poll.Question.Text, media.Poll.Question.Entities) ||
			api.TextOrEntitiesContainURL(media.Poll.Question.Text, nil) ||
			messageHasLinkOrTextURL(sol, solEnts) ||
			api.TextOrEntitiesContainURL(sol, nil)
		if !pollHasLink {
			for _, ans := range media.Poll.Answers {
				switch pa := ans.(type) {
				case *tg.PollAnswer:
					if messageHasLinkOrTextURL(pa.Text.Text, pa.Text.Entities) || api.TextOrEntitiesContainURL(pa.Text.Text, nil) {
						pollHasLink = true
					}
				case *tg.InputPollAnswer:
					if messageHasLinkOrTextURL(pa.Text.Text, pa.Text.Entities) || api.TextOrEntitiesContainURL(pa.Text.Text, nil) {
						pollHasLink = true
					}
				}
				if pollHasLink {
					break
				}
			}
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "poll", pollHasLink); err != nil {
			return nil, true, err
		}
		correctOpt := 0
		var correctAnswers []int
		if corr, ok := media.GetCorrectAnswers(); ok && len(corr) > 0 {
			seenCorr := map[int]bool{}
			for _, cIdx := range corr {
				if cIdx < 0 || cIdx >= len(opts) || seenCorr[cIdx] {
					continue
				}
				seenCorr[cIdx] = true
				correctAnswers = append(correctAnswers, cIdx)
			}
			if len(correctAnswers) > 0 {
				correctOpt = correctAnswers[0]
			}
		} else if media.Poll.Quiz {
			correctAnswers = []int{0}
		}
		closePeriod, _ := media.Poll.GetClosePeriod()
		if closePeriod < 0 {
			closePeriod = 0
		} else if closePeriod > 31536000 {
			closePeriod = 31536000
		}
		var closeDate *time.Time
		if cd, ok := media.Poll.GetCloseDate(); ok && cd > 0 {
			t := time.Unix(int64(cd), 0)
			closeDate = &t
		} else if closePeriod > 0 {
			t := time.Now().Add(time.Duration(closePeriod) * time.Second)
			closeDate = &t
		}
		poll := &models.Poll{
			PollID:                "poll_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8],
			MessageID:             msgID,
			ChannelID:             rp.ChannelKey,
			ChannelType:           rp.ChannelType,
			CreatorUID:            me.UID,
			Question:              media.Poll.Question.Text,
			Description:           pollDesc,
			AllowMultiple:         media.Poll.MultipleChoice && (!media.Poll.Quiz || len(correctAnswers) > 1),
			IsAnonymous:           !media.Poll.PublicVoters,
			IsQuiz:                media.Poll.Quiz,
			OpenAnswers:           media.Poll.OpenAnswers,
			ShuffleAnswers:        media.Poll.ShuffleAnswers,
			RevotingDisabled:      media.Poll.RevotingDisabled,
			HideResultsUntilClose: media.Poll.HideResultsUntilClose,
			CorrectOption:         correctOpt,
			CorrectAnswers:        correctAnswers,
			Solution:              sol,
			ClosePeriod:           closePeriod,
			CloseDate:             closeDate,
			Options:               opts,
			CreatedAt:             time.Now(),
		}
		if err := g.store.CreatePoll(ctx, poll); err != nil {
			return nil, true, tgerr.New(500, "POLL_CREATE_FAILED")
		}
		payload := map[string]any{
			"type":       models.MsgTypePoll,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       "[投票] " + poll.Question,
			"poll_id":    poll.PollID,
			"poll":       poll,
			"sent_at":    nowISO,
		}
		if pollDesc != "" {
			payload["description"] = pollDesc
		}
		return dispatchOrSchedule(models.MsgTypePoll, payload)

	case *tg.InputMediaTodo:
		if !g.isFeatureAllowed(ctx, me, "allow_todo_lists") {
			return nil, true, tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
		}
		todoHasLink := baseHasLink || messageHasLinkOrTextURL(media.Todo.Title.Text, media.Todo.Title.Entities)
		if !todoHasLink {
			for _, it := range media.Todo.List {
				if messageHasLinkOrTextURL(it.Title.Text, it.Title.Entities) {
					todoHasLink = true
					break
				}
			}
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", todoHasLink); err != nil {
			return nil, true, err
		}
		if len(media.Todo.List) > api.MaxTodoItems {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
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
		return dispatchOrSchedule(models.MsgTypeTodoList, payload)

	case *tg.InputMediaEmpty:
		if strings.TrimSpace(req.Message) == "" {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "text", baseHasLink); err != nil {
			return nil, true, err
		}
		payload := map[string]any{
			"type":       models.MsgTypeText,
			"message_id": msgID,
			"from_uid":   me.UID,
			"text":       req.Message,
			"sent_at":    nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeText, payload)

	case *tg.InputMediaGeoPoint:
		if !g.isFeatureAllowed(ctx, me, "allow_location_share") {
			return nil, true, tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", baseHasLink); err != nil {
			return nil, true, err
		}
		gp, ok := media.GeoPoint.(*tg.InputGeoPoint)
		if !ok || gp == nil {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		if err := validateGeoCoords(gp.Lat, gp.Long); err != nil {
			return nil, true, err
		}
		geoObj := map[string]any{
			"lat":  gp.Lat,
			"long": gp.Long,
		}
		if acc, okAcc := gp.GetAccuracyRadius(); okAcc && acc > 0 {
			geoObj["accuracy_radius"] = acc
		}
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"media_kind":    "geo",
			"geo":           geoObj,
			"text":          fmt.Sprintf("[位置] %.5f, %.5f", gp.Lat, gp.Long),
			"sent_at":       nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeText, payload)

	case *tg.InputMediaGeoLive:
		if !g.isFeatureAllowed(ctx, me, "allow_location_share") {
			return nil, true, tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", baseHasLink); err != nil {
			return nil, true, err
		}
		gp, ok := media.GeoPoint.(*tg.InputGeoPoint)
		if !ok || gp == nil {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		if err := validateGeoCoords(gp.Lat, gp.Long); err != nil {
			return nil, true, err
		}
		geoObj := map[string]any{
			"lat":  gp.Lat,
			"long": gp.Long,
		}
		if acc, okAcc := gp.GetAccuracyRadius(); okAcc && acc > 0 {
			geoObj["accuracy_radius"] = acc
		}
		if h, okH := media.GetHeading(); okH {
			geoObj["heading"] = h
		}
		if p, okP := media.GetPeriod(); okP {
			geoObj["period"] = p
		}
		if pr, okPR := media.GetProximityNotificationRadius(); okPR {
			geoObj["proximity_notification_radius"] = pr
		}
		if media.Stopped {
			geoObj["period"] = 0
			geoObj["stopped"] = true
		}
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"media_kind":    "geo_live",
			"geo":           geoObj,
			"text":          fmt.Sprintf("[实时位置] %.5f, %.5f", gp.Lat, gp.Long),
			"sent_at":       nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeText, payload)

	case *tg.InputMediaVenue:
		if !g.isFeatureAllowed(ctx, me, "allow_location_share") {
			return nil, true, tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
		}
		venueHasLink := baseHasLink || messageHasLinkOrTextURL(media.Title, nil) || messageHasLinkOrTextURL(media.Address, nil)
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", venueHasLink); err != nil {
			return nil, true, err
		}
		gp, ok := media.GeoPoint.(*tg.InputGeoPoint)
		if !ok || gp == nil {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		if err := validateGeoCoords(gp.Lat, gp.Long); err != nil {
			return nil, true, err
		}
		geoObj := map[string]any{
			"lat":  gp.Lat,
			"long": gp.Long,
		}
		if acc, okAcc := gp.GetAccuracyRadius(); okAcc && acc > 0 {
			geoObj["accuracy_radius"] = acc
		}
		venueObj := map[string]any{
			"title":      media.Title,
			"address":    media.Address,
			"provider":   media.Provider,
			"venue_id":   media.VenueID,
			"venue_type": media.VenueType,
		}
		label := strings.TrimSpace(media.Title)
		if label == "" {
			label = strings.TrimSpace(media.Address)
		}
		if label == "" {
			label = fmt.Sprintf("%.5f, %.5f", gp.Lat, gp.Long)
		}
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"media_kind":    "venue",
			"geo":           geoObj,
			"venue":         venueObj,
			"text":          "[位置] " + label,
			"sent_at":       nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeText, payload)

	case *tg.InputMediaContact:
		if !g.isFeatureAllowed(ctx, me, "allow_contact_share") {
			return nil, true, tgerr.New(403, "CONTACT_SHARE_FORBIDDEN")
		}
		contactHasLink := baseHasLink || messageHasLinkOrTextURL(media.FirstName+" "+media.LastName+" "+media.Vcard, nil)
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", contactHasLink); err != nil {
			return nil, true, err
		}
		phone := strings.TrimSpace(media.PhoneNumber)
		var contactUserID int64
		if phone != "" && g.store != nil {
			if regUser, uErr := g.store.GetUserByPhone(ctx, phone); uErr == nil && regUser != nil {
				contactUserID = g.idMap.UserID(ctx, g.store, regUser.UID)
			}
		}
		contactObj := map[string]any{
			"phone_number": phone,
			"first_name":   media.FirstName,
			"last_name":    media.LastName,
			"vcard":        media.Vcard,
			"user_id":      contactUserID,
		}
		dispName := strings.TrimSpace(strings.TrimSpace(media.FirstName) + " " + strings.TrimSpace(media.LastName))
		if dispName == "" {
			dispName = phone
		}
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"media_kind":    "contact",
			"contact":       contactObj,
			"text":          "[名片] " + dispName,
			"sent_at":       nowISO,
		}
		return dispatchOrSchedule(models.MsgTypeText, payload)

	case *tg.InputMediaGame,
		*tg.InputMediaStory,
		*tg.InputMediaPaidMedia:
		return nil, true, tgerr.New(400, "MEDIA_INVALID")

	default:
		return nil, true, tgerr.New(400, "MEDIA_INVALID")
	}
}

func (g *Gateway) handleSendMultiMedia(
	r *reqCtx,
	me *models.User,
	rp *resolvedPeer,
	req *tg.MessagesSendMultiMediaRequest,
) (*tg.Updates, bool, error) {
	ctx := r.ctx
	if ctx != nil && ctx.Err() != nil {
		return nil, true, errRequestCanceled
	}
	if len(req.MultiMedia) == 0 {
		return nil, true, tgerr.New(400, "MULTI_MEDIA_EMPTY")
	}
	if len(req.MultiMedia) > api.MaxAlbumItems {
		return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
	}

	if eff, ok := req.GetEffect(); ok && eff != 0 {
		if !g.isFeatureAllowed(ctx, me, "allow_message_effects") {
			return nil, true, tgerr.New(403, "MESSAGE_EFFECTS_DISABLED_BY_ADMIN")
		}
	}
	schedDate, hasSched := req.GetScheduleDate()
	isScheduled := hasSched && schedDate > int(time.Now().Unix())
	if isScheduled {
		if !g.isFeatureAllowed(ctx, me, "allow_scheduled_messages") {
			return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
		}
	}

	replyTo, hasReplyTo := req.GetReplyTo()
	groupedID := time.Now().UnixNano()
	groupedIDStr := strconv.FormatInt(groupedID, 10)
	nowISO := time.Now().UTC().Format(time.RFC3339)

	type preparedAlbumItem struct {
		msgID    string
		msgType  int
		payload  map[string]any
		randomID int64
		mediaIn  tg.InputMediaClass
	}
	prepared := make([]preparedAlbumItem, 0, len(req.MultiMedia))
	var albumPushPreview string
	var albumFirstKind string
	albumHasSpoiler := false

	// Phase 0: Pre-check group granular & Thumb restrictions across ALL items before committing ANY file (0 orphans).
	for _, item := range req.MultiMedia {
		if ctx != nil && ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		if err := g.checkInputMediaPreCommitGroup(ctx, me, rp, item.Media); err != nil {
			return nil, true, err
		}
	}
	// Phase 1: Validate & prepare ALL album items BEFORE persisting or consuming slow-mode.
	// Keep g.uploads buffers intact via deferCleanup=true until Phase 2 commits (SRV-3).
	for i, item := range req.MultiMedia {
		if ctx != nil && ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		mediaKind := "file"
		switch m := item.Media.(type) {
		case *tg.InputMediaUploadedPhoto, *tg.InputMediaPhoto:
			mediaKind = "image"
		case *tg.InputMediaUploadedDocument:
			if m.ForceFile {
				mediaKind = "file"
			} else if isGIFUploadedDocument(m) {
				mediaKind = "gif"
			} else {
				for _, attr := range m.Attributes {
					switch a := attr.(type) {
					case *tg.DocumentAttributeSticker:
						mediaKind = "sticker"
					case *tg.DocumentAttributeAudio:
						if a.Voice {
							mediaKind = "voice"
						}
					case *tg.DocumentAttributeVideo:
						if a.RoundMessage {
							mediaKind = "roundvideo"
						} else if mediaKind != "sticker" {
							mediaKind = "video"
						}
					}
				}
			}
		}
		if mediaKind == "roundvideo" && !g.isFeatureAllowed(ctx, me, "allow_video_notes") {
			return nil, true, tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
		}
		if albumFirstKind == "" {
			albumFirstKind = mediaKind
		}
		hasLink := messageHasLinkOrTextURL(item.Message, item.Entities)
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, mediaKind, hasLink); err != nil {
			return nil, true, err
		}

		msgID := uuid.NewString()
		msgType, payload, err := g.buildMediaPayloadFromInputOpts(ctx, me, rp, msgID, item.Message, item.Media, nowISO, true)
		if err != nil {
			return nil, true, err
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		if payload == nil {
			return nil, true, tgerr.New(400, "MEDIA_INVALID")
		}
		if actualKind := mediaKindFromMsgType(msgType, payload); actualKind != mediaKind {
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, actualKind, hasLink); err != nil {
				return nil, true, err
			}
		}
		if err := g.checkPostBuildThumbGroupGuard(ctx, me, rp, msgType, payload); err != nil {
			return nil, true, err
		}
		// SRV-2b: Omit grouped_id when len(req.MultiMedia) == 1 so 1-item sendMultiMedia degrades cleanly to standalone message.
		if len(req.MultiMedia) > 1 {
			// Store grouped_id as decimal string so encoding/json float64 unmarshaling never loses 64-bit precision
			payload["grouped_id"] = groupedIDStr
		}
		if req.Silent {
			payload["silent"] = true
		}
		if i == 0 {
			if eff, ok := req.GetEffect(); ok && eff != 0 {
				payload["effect_id"] = strconv.FormatInt(eff, 10)
			}
		}
		if hasReplyTo && replyTo != nil {
			g.applyReplyToPayload(payload, replyTo, rp.ChannelKey, rp.ChannelType)
			if i > 0 {
				delete(payload, "reply_to_msg_id")
				delete(payload, "reply_to_tg_msg_id")
				delete(payload, "reply_quote_text")
				delete(payload, "reply_quote_entities")
				delete(payload, "reply_quote_offset")
			}
		}
		if postID, _ := payload["channel_comment_post_id"].(string); postID != "" {
			if !g.isFeatureAllowed(ctx, me, "allow_channel_comments") {
				return nil, true, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
			}
		}
		if ents := encodeMessageEntities(item.Entities); len(ents) > 0 {
			payload["entities"] = ents
		}
		if api.PayloadHasSpoiler(payload) {
			albumHasSpoiler = true
		}
		if albumPushPreview == "" {
			if txt, _ := payload["text"].(string); strings.TrimSpace(txt) != "" {
				albumPushPreview = strings.TrimSpace(txt)
			}
		}
		prepared = append(prepared, preparedAlbumItem{
			msgID:    msgID,
			msgType:  msgType,
			payload:  payload,
			randomID: item.RandomID,
			mediaIn:  item.Media,
		})
	}

	// SRV-1b: Verify client connection is still live immediately before Phase 2 DB/PTS commit.
	// Only after Phase 1 succeeds and connCtx is live do we derive the short 30s detached commitCtx.
	if ctx != nil && ctx.Err() != nil {
		return nil, true, errRequestCanceled
	}
	commitCtx, commitCancel := detachedCommitContext(ctx)
	defer commitCancel()

	var allUpdates []tg.UpdateClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	// Round 27 (P0-SRV-4) / SRV-2b: Schedule every album item sharing grouped_id when schedule_date is in the future,
	// emitting ALL UpdateMessageID before ALL UpdateNewScheduledMessage!
	if isScheduled {
		msgIDUpdates := make([]tg.UpdateClass, 0, len(prepared))
		newMsgUpdates := make([]tg.UpdateClass, 0, len(prepared))
		for _, it := range prepared {
			u, _, sErr := g.scheduleMTProtoMessage(commitCtx, me, rp, it.msgID, it.msgType, it.payload, schedDate, it.randomID)
			if sErr != nil {
				return nil, true, sErr
			}
			if u != nil {
				for _, upd := range u.Updates {
					if _, isMsgID := upd.(*tg.UpdateMessageID); isMsgID {
						msgIDUpdates = append(msgIDUpdates, upd)
					} else {
						newMsgUpdates = append(newMsgUpdates, upd)
					}
				}
				collectUsersAndChats(userMap, chatMap, u.Users, u.Chats)
			}
		}
		for _, it := range prepared {
			g.releaseUploadedInputMedia(me.UID, it.mediaIn)
			g.consumeDirectUploadMediaFromInputMedia(me.UID, it.mediaIn)
		}
		allUpdates = append(msgIDUpdates, newMsgUpdates...)
		return &tg.Updates{
			Updates: allUpdates,
			Users:   mapValuesUsers(userMap),
			Chats:   mapValuesChats(chatMap),
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil
	}

	// Immediate send: consume slow-mode ONCE only after all items validated!
	if err := g.checkAndConsumeSlowMode(commitCtx, me, rp); err != nil {
		return nil, true, err
	}

	type persistedAlbumItem struct {
		it       preparedAlbumItem
		audit    *models.AuditMessage
		rawBytes []byte
		pts      int
	}
	persisted := make([]persistedAlbumItem, 0, len(prepared))
	var albumPushMsgID int

	// SRV-2b: Hold album-level serialization lock ONCE strictly across Phase 2 DB persist + PTS + markOriginSession,
	// guaranteeing contiguous TGMsgID & Pts across albums, and ALWAYS release BEFORE g.hub.SendMessage!
	var unlock func()
	if rp.ChannelType == models.ChannelTypeGroup {
		unlock = g.lockChannelPush(rp.ChannelKey)
	} else {
		unlock = g.lockUserPush(me.UID)
	}
	var saveErr error
	for _, it := range prepared {
		topicIDStr, _ := it.payload["topic_id"].(string)
		rawBytes, _ := json.Marshal(it.payload)
		audit := &models.AuditMessage{
			MessageID:   it.msgID,
			ChannelID:   rp.ChannelKey,
			ChannelType: rp.ChannelType,
			FromUID:     me.UID,
			MsgType:     it.msgType,
			TopicID:     strings.TrimSpace(topicIDStr),
			PayloadJSON: string(rawBytes),
			ExpiresAt:   g.resolveAutoDeleteExpiresAt(commitCtx, me.UID, rp),
			CreatedAt:   time.Now(),
		}
		if err := g.store.SaveAuditMessage(commitCtx, audit); err != nil {
			saveErr = tgerr.New(500, "MESSAGE_SAVE_FAILED")
			break
		}
		g.markTTLMediaPayloadFiles(commitCtx, me.UID, it.payload)
		if audit.TGMsgID > 0 {
			it.payload["tg_msg_id"] = audit.TGMsgID
			if updatedBytes, mErr := json.Marshal(it.payload); mErr == nil {
				rawBytes = updatedBytes
			}
			if albumPushMsgID == 0 {
				albumPushMsgID = audit.TGMsgID
			}
		}

		var pts int
		if rp.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsMessage(commitCtx, rp.ChannelKey, "new_message", audit)
		} else {
			pts = g.logUserPtsMessage(commitCtx, me.UID, "new_message", audit)
		}
		g.markOriginSession(it.msgID, r.session.key(), pts)
		persisted = append(persisted, persistedAlbumItem{
			it:       it,
			audit:    audit,
			rawBytes: rawBytes,
			pts:      pts,
		})
	}
	unlock()
	if saveErr != nil {
		return nil, true, saveErr
	}

	msgIDUpdates := make([]tg.UpdateClass, 0, len(persisted))
	newMsgUpdates := make([]tg.UpdateClass, 0, len(persisted))
	for _, p := range persisted {
		g.releaseUploadedInputMedia(me.UID, p.it.mediaIn)
		g.consumeDirectUploadMediaFromInputMedia(me.UID, p.it.mediaIn)
		if g.hub != nil {
			_ = g.hub.SendMessage(commitCtx, me.UID, rp.TargetID, rp.ChannelType, p.rawBytes)
		}
		tgMsg, us, cs := g.mapAuditMessage(commitCtx, p.audit, me.UID)
		if albumPushMsgID == 0 && tgMsg != nil && tgMsg.ID > 0 {
			albumPushMsgID = tgMsg.ID
		}
		collectUsersAndChats(userMap, chatMap, us, cs)
		if p.it.randomID != 0 {
			msgIDUpdates = append(msgIDUpdates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: p.it.randomID})
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			newMsgUpdates = append(newMsgUpdates, &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: p.pts, PtsCount: 1})
		} else {
			newMsgUpdates = append(newMsgUpdates, &tg.UpdateNewMessage{Message: tgMsg, Pts: p.pts, PtsCount: 1})
		}
	}
	// SRV-2b: Emit ALL UpdateMessageID before ALL UpdateNewMessage / UpdateNewChannelMessage (official Telegram ordering).
	allUpdates = append(msgIDUpdates, newMsgUpdates...)

	// R19-M2: Trigger ONE consolidated push notification for the whole album (never N pushes for N items).
	if g.apiSrv != nil && len(allUpdates) > 0 {
		preview := albumPushPreview
		if preview == "" {
			switch albumFirstKind {
			case "video", "roundvideo":
				preview = "[视频]"
			case "file":
				preview = "[文件]"
			default:
				preview = "[图片]"
			}
		}
		if albumHasSpoiler || g.apiSrv.ShouldRedactPushPreview(commitCtx, me.UID, rp.TargetID, rp.ChannelType, nil) {
			preview = "您有一条新消息"
		}
		g.apiSrv.NotifyWebPushMessageWithOptions(commitCtx, me.UID, rp.TargetID, rp.ChannelType, me.Nickname, preview, req.Silent)
		g.apiSrv.NotifyMessageAPNsWithOptions(commitCtx, me.UID, rp.TargetID, rp.ChannelType, albumPushMsgID, me.Nickname, preview, api.APNSNotifyOptions{Silent: req.Silent})
	}
	g.clearSenderDraftAfterSend(commitCtx, r.session.key(), me.UID, rp)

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
	var fromGrp *models.Group
	if fromRP.ChannelType == models.ChannelTypeGroup {
		grp, gErr := g.store.GetGroup(ctx, fromRP.TargetID)
		if gErr != nil || grp == nil {
			if gErr != nil && !errors.Is(gErr, store.ErrNotFound) {
				return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		fromGrp = grp
		if !adminBypass && grp.ProtectContent {
			return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
		}
	}
	if fromRP.ChannelType == models.ChannelTypePerson && fromRP.TargetID != "" && fromRP.TargetID != me.UID {
		myPref := g.loadChannelPref(ctx, me.UID, fromRP.TargetID, models.ChannelTypePerson)
		peerPref := g.loadChannelPref(ctx, fromRP.TargetID, me.UID, models.ChannelTypePerson)
		if myPref.ProtectContent || peerPref.ProtectContent {
			return nil, true, tgerr.New(400, "CHAT_FORWARDS_RESTRICTED")
		}
	}

	toRP, err := g.resolveInputPeer(ctx, me, req.ToPeer)
	if err != nil {
		return nil, true, err
	}
	if err := g.checkCanSendBase(ctx, me, toRP); err != nil {
		return nil, true, err
	}
	schedDate, hasSched := req.GetScheduleDate()
	repeatPeriodSec, _ := req.GetScheduleRepeatPeriod()
	isScheduled := hasSched && schedDate > int(time.Now().Unix())
	if isScheduled && !g.isFeatureAllowed(ctx, me, "allow_scheduled_messages") {
		return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
	}

	// Resolve target forum topic if TopMsgID was specified on forward request.
	targetTopMsgID, hasTargetTop := req.GetTopMsgID()
	targetTopicID := ""
	if hasTargetTop && targetTopMsgID > 0 {
		if goTop := g.idMap.ResolveGoMsgID(targetTopMsgID); goTop != "" {
			targetTopicID = goTop
		} else if targetTopMsgID == 1 {
			targetTopicID = "t_general"
		} else {
			targetTopicID = "top_" + strconv.Itoa(targetTopMsgID)
		}
	}

	var allUpdates []tg.UpdateClass
	var msgIDUpdates []tg.UpdateClass
	var newMsgUpdates []tg.UpdateClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	denied := 0

	type fwdItem struct {
		srcTGMsgID int
		randID     int64
	}
	fwdItems := make([]fwdItem, 0, min(len(req.ID), maxMTProtoBatchIDs))
	seenFwd := make(map[int]struct{}, min(len(req.ID), maxMTProtoBatchIDs))
	for i, srcTGMsgID := range req.ID {
		if _, dup := seenFwd[srcTGMsgID]; dup {
			continue
		}
		seenFwd[srcTGMsgID] = struct{}{}
		var rid int64
		if i < len(req.RandomID) {
			rid = req.RandomID[i]
		}
		fwdItems = append(fwdItems, fwdItem{srcTGMsgID: srcTGMsgID, randID: rid})
		if len(fwdItems) >= maxMTProtoBatchIDs {
			break
		}
	}

	hiddenCache := map[string]map[string]struct{}{}
	clearCache := map[string]*time.Time{}
	groupIDRemap := map[int64]int64{}

	for _, item := range fwdItems {
		srcTGMsgID := item.srcTGMsgID
		goSrcID := g.idMap.ResolveGoMsgID(srcTGMsgID)
		if goSrcID == "" {
			continue
		}
		srcAudit, err := g.store.GetAuditMessage(ctx, goSrcID)
		if err != nil || srcAudit == nil {
			continue
		}
		// P0-1 IDOR fix + Round 9 + Round 25 (R25-SRV-06): block forwarding recalled, expired,
		// unauthorized, cleared, or pre_history_hidden messages!
		if srcAudit.IsRecalled ||
			(srcAudit.ExpiresAt != nil && !srcAudit.ExpiresAt.IsZero() && !srcAudit.ExpiresAt.After(time.Now().UTC())) ||
			srcAudit.ChannelID != fromRP.ChannelKey || srcAudit.ChannelType != fromRP.ChannelType ||
			!g.canAccessChannel(ctx, me.UID, srcAudit.ChannelID, srcAudit.ChannelType) ||
			g.isAuditHiddenForViewer(ctx, me.UID, srcAudit, hiddenCache, clearCache) {
			denied++
			continue
		}
		var srcPayload map[string]any
		if err := json.Unmarshal([]byte(srcAudit.PayloadJSON), &srcPayload); err != nil || srcPayload == nil {
			srcPayload = map[string]any{"type": models.MsgTypeText, "text": srcAudit.PayloadJSON}
		}
		// View-once (ttl_seconds > 0) media cannot be forwarded to prevent pre-burn exfiltration.
		if int(asFloat(srcPayload["ttl_seconds"])) > 0 {
			return nil, true, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
		}
		if fid, _ := srcPayload["file_id"].(string); strings.TrimSpace(fid) != "" {
			if err := g.checkTTLMediaReuseBlocked(ctx, fid); err != nil {
				return nil, true, err
			}
		}

		// P1-13 / P1-MTP-4 / R27-Iter3 / R28: Check effective post-edit MsgType, authoritative MediaFile,
		// built-in GIF refs, round video, global feature flags, Geo/Contact flags, and destination group granular rights!
		effSrcType := effectiveAuditMsgType(*srcAudit, srcPayload)
		srcHasBuiltinGIF := payloadHasBuiltinGIFRefMT(srcPayload)
		if srcHasBuiltinGIF && !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
			return nil, true, tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
		}
		srcMF := g.resolvePayloadMediaFileMT(ctx, srcPayload)
		srcIsRound := payloadIsRoundVideoMT(srcPayload) || isRoundVideoMediaFileKindMT(srcMF)
		if srcIsRound {
			if !g.isFeatureAllowed(ctx, me, "allow_video_notes") {
				return nil, true, tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
			}
			delete(srcPayload, "is_animated")
			delete(srcPayload, "is_gif")
			delete(srcPayload, "builtin_gif_id")
			if effSrcType == models.MsgTypeVideoNote {
				srcPayload["is_round"] = true
				srcPayload["round_message"] = true
				srcPayload["kind"] = "video_note"
			}
		}
		fwdKind := mediaKindFromMsgType(effSrcType, srcPayload)
		fwdGIFCapable := effSrcType == models.MsgTypeImage || effSrcType == models.MsgTypeFile || effSrcType == models.MsgTypeVideoNote || effSrcType == models.MsgTypeText
		disqualifyFwdGIF := srcIsRound ||
			!fwdGIFCapable ||
			(srcMF != nil && (effSrcType == models.MsgTypeText || !isAuthoritativeGIFMediaFile(srcMF) || g.payloadHasUnrelatedSecondaryMediaMT(ctx, srcPayload, srcMF))) ||
			(srcMF == nil && fwdKind == "gif" && !isKnownBuiltinGIFPayloadMT(srcPayload))
		if disqualifyFwdGIF {
			if effSrcType != models.MsgTypeSticker {
				delete(srcPayload, "is_animated")
			}
			delete(srcPayload, "is_gif")
			delete(srcPayload, "builtin_gif_id")
			if strings.EqualFold(strings.TrimSpace(firstNonEmptyString(srcPayload["kind"])), "gif") {
				delete(srcPayload, "kind")
			}
			fwdKind = nonGIFMediaKindFromMsgType(effSrcType, srcPayload)
		}
		if fwdKind != "gif" {
			delete(srcPayload, "builtin_gif_id")
		}
		if srcIsRound {
			fwdKind = "roundvideo"
		}
		if fwdKind != "" {
			if err := g.checkMediaAllowed(ctx, me, fwdKind); err != nil {
				return nil, true, err
			}
		}
		if effSrcType == models.MsgTypeImage || effSrcType == models.MsgTypeAlbum {
			if boolFromAny(srcPayload["is_original"]) && !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return nil, true, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		}
		if fwdKind == "file" {
			fwdMime := strings.ToLower(strings.TrimSpace(firstNonEmptyString(srcPayload["mime_type"])))
			fwdFileName := firstNonEmptyString(srcPayload["file_name"])
			if srcMF != nil {
				if strings.TrimSpace(srcMF.MimeType) != "" {
					fwdMime = strings.ToLower(strings.TrimSpace(srcMF.MimeType))
				}
				if strings.TrimSpace(srcMF.FileName) != "" {
					fwdFileName = srcMF.FileName
				}
			}
			fwdCat := detectUploadedMediaCategory(nil, fwdFileName, fwdMime)
			if fwdMime == "image/gif" || fwdCat == "gif" {
				if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
					return nil, true, tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
				}
			} else if strings.HasPrefix(fwdMime, "image/") || fwdCat == "image" {
				if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
					return nil, true, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
				if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
					return nil, true, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
				}
			}
			if strings.HasPrefix(fwdMime, "video/") || fwdCat == "video" {
				if !g.isFeatureAllowed(ctx, me, "allow_send_video") {
					return nil, true, tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
				}
			}
		}
		if err := g.checkSecondaryPayloadMediaMIMEsMT(ctx, me, toRP, effSrcType, srcIsRound, srcPayload, srcMF); err != nil {
			return nil, true, err
		}
		var srcBoundPoll *models.Poll
		if effSrcType == models.MsgTypePoll {
			if !g.isFeatureAllowed(ctx, me, "allow_create_poll") {
				return nil, true, tgerr.New(403, "POLLS_DISABLED_BY_ADMIN")
			}
			var pErr error
			srcBoundPoll, pErr = g.resolveBoundAuditPoll(ctx, srcAudit, srcPayload)
			if pErr != nil || srcBoundPoll == nil {
				return nil, true, tgerr.New(400, "MESSAGE_POLL_INVALID")
			}
			if !g.isFeatureAllowed(ctx, me, "allow_poll_extensions") && api.PollHasExtensions(srcBoundPoll) {
				return nil, true, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
			}
		}
		if effSrcType == models.MsgTypeDice {
			if !g.isFeatureAllowed(ctx, me, "allow_dice_games") {
				return nil, true, tgerr.New(403, "CHAT_SEND_GAMES_FORBIDDEN")
			}
			fwdKind = "sticker"
		}
		if effSrcType == models.MsgTypeTodoList {
			if !g.isFeatureAllowed(ctx, me, "allow_todo_lists") {
				return nil, true, tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
			}
			fwdKind = "image"
		}
		srcMediaKind := strings.ToLower(strings.TrimSpace(firstNonEmptyString(srcPayload["media_kind"])))
		switch srcMediaKind {
		case "geo", "geo_live", "venue":
			if !g.isFeatureAllowed(ctx, me, "allow_location_share") {
				return nil, true, tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
			}
			fwdKind = "image"
		case "contact":
			if !g.isFeatureAllowed(ctx, me, "allow_contact_share") {
				return nil, true, tgerr.New(403, "CONTACT_SHARE_FORBIDDEN")
			}
			fwdKind = "image"
		}
		fwdText, _ := srcPayload["text"].(string)
		var fwdEntities []tg.MessageEntityClass
		if req.DropMediaCaptions && effSrcType != models.MsgTypeText {
			fwdText = ""
		} else {
			fwdEntities = decodeMessageEntities(srcPayload["entities"])
		}
		hasLink := messageHasLinkOrTextURL(fwdText, fwdEntities)
		if !hasLink {
			if vm, ok := srcPayload["venue"].(map[string]any); ok {
				hasLink = messageHasLinkOrTextURL(firstNonEmptyString(vm["title"])+" "+firstNonEmptyString(vm["address"]), nil)
			}
		}
		if !hasLink {
			if cm, ok := srcPayload["contact"].(map[string]any); ok {
				hasLink = messageHasLinkOrTextURL(firstNonEmptyString(cm["first_name"])+" "+firstNonEmptyString(cm["last_name"])+" "+firstNonEmptyString(cm["vcard"]), nil)
			}
		}
		if !hasLink && effSrcType == models.MsgTypePoll && srcBoundPoll != nil {
			if api.PollContainsLink(srcBoundPoll) {
				hasLink = true
			}
		}
		if !hasLink && effSrcType == models.MsgTypeTodoList {
			if curTodo, tErr := g.store.GetTodoList(ctx, srcAudit.MessageID); tErr == nil && curTodo != nil {
				if messageHasLinkOrTextURL(curTodo.Title, nil) {
					hasLink = true
				} else {
					for _, it := range curTodo.Items {
						if messageHasLinkOrTextURL(it.Title, nil) {
							hasLink = true
							break
						}
					}
				}
			} else if tm, ok := srcPayload["todo"].(map[string]any); ok {
				if messageHasLinkOrTextURL(firstNonEmptyString(tm["title"]), nil) {
					hasLink = true
				} else if its, ok2 := tm["items"].([]any); ok2 {
					for _, it := range its {
						if im, ok3 := it.(map[string]any); ok3 && messageHasLinkOrTextURL(firstNonEmptyString(im["title"]), nil) {
							hasLink = true
							break
						}
					}
				}
			}
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, toRP, fwdKind, hasLink); err != nil {
			return nil, true, err
		}
		if srcHasBuiltinGIF && fwdKind != "gif" {
			if err := g.checkGroupGranularMediaAllowed(ctx, me, toRP, "gif", hasLink); err != nil {
				return nil, true, err
			}
		}

		newMsgID := uuid.NewString()
		fwdPayload := make(map[string]any, len(srcPayload)+6)
		for k, v := range srcPayload {
			fwdPayload[k] = v
		}
		fwdPayload["type"] = effSrcType
		delete(fwdPayload, "edited_msg_type")
		fwdPayload["message_id"] = newMsgID
		fwdPayload["from_uid"] = me.UID
		fwdPayload["from_name"] = me.Nickname
		fwdPayload["from_username"] = me.Username
		fwdPayload["sent_at"] = time.Now().UTC().Format(time.RFC3339)
		// Round 25 (R25-SRV-22): Strip stale source tg_msg_id and remap source grouped_id per forward batch
		// so forwarded albums never collide with source albums or emit stale source TG IDs over WS.
		delete(fwdPayload, "tg_msg_id")
		if srcGID := asInt64(srcPayload["grouped_id"]); srcGID != 0 {
			newGID, ok := groupIDRemap[srcGID]
			if !ok {
				newGID = (time.Now().UnixNano() & 0x7fffffffffffffff) ^ (g.editSeq.Add(1) * 2654435761)
				if newGID == 0 || newGID == srcGID {
					newGID = srcGID + 1
					if newGID == 0 {
						newGID = 2
					}
				}
				groupIDRemap[srcGID] = newGID
			}
			fwdPayload["grouped_id"] = strconv.FormatInt(newGID, 10)
		}
		if req.Silent {
			fwdPayload["silent"] = true
		}
		delete(fwdPayload, "reply_to_msg_id")
		// P1-13: Strip source forum topic metadata and apply destination TopMsgID if provided.
		delete(fwdPayload, "topic_id")
		delete(fwdPayload, "reply_to_top_id")
		if hasTargetTop && targetTopMsgID > 0 {
			fwdPayload["reply_to_top_id"] = targetTopMsgID
			fwdPayload["topic_id"] = targetTopicID
		}

		// P1-MTP-4: Clone forwarded polls with an independent poll_id so destination votes never mutate source poll!
		if effSrcType == models.MsgTypePoll {
			if pErr := g.clonePollForNewMessage(ctx, me, toRP.ChannelKey, toRP.ChannelType, newMsgID, fwdPayload, false, srcAudit); pErr != nil {
				return nil, true, pErr
			}
		}
		if effSrcType == models.MsgTypeTodoList {
			if tErr := g.cloneTodoListForNewMessage(ctx, me, toRP.TargetID, toRP.ChannelType, srcAudit.MessageID, newMsgID, fwdPayload, true); tErr != nil {
				return nil, true, tErr
			}
		}

		if req.DropMediaCaptions && effSrcType != models.MsgTypeText {
			fwdPayload["text"] = ""
			delete(fwdPayload, "entities")
		}
		if !req.DropAuthor {
			existingFwdName, _ := srcPayload["fwd_from_name"].(string)
			existingFwdCh, _ := srcPayload["fwd_from_channel_id"].(string)
			existingFwdIsBC, _ := srcPayload["fwd_from_is_broadcast"].(bool)
			existingFwdUID, _ := srcPayload["fwd_from_uid"].(string)
			alreadyForwarded := existingFwdName != "" || existingFwdUID != "" || (existingFwdIsBC && existingFwdCh != "")
			if alreadyForwarded {
				// SRV-P1-11: Preserve original forward header on re-forward instead of overwriting with intermediate forwarder.
				if fd, ok := srcPayload["fwd_date"].(float64); !ok || fd <= 0 {
					fwdPayload["fwd_date"] = srcAudit.CreatedAt.Unix()
				}
			} else {
				fwdPayload["fwd_date"] = srcAudit.CreatedAt.Unix()
				if fromGrp != nil && fromGrp.Kind == models.GroupKindChannel {
					// Broadcast channel forward: preserve posting admin anonymity!
					delete(fwdPayload, "fwd_from_uid")
					fwdPayload["fwd_from_channel_id"] = fromGrp.GroupID
					fwdPayload["fwd_from_is_broadcast"] = true
					fwdPayload["fwd_from_name"] = fromGrp.Name
					srcPostID := srcAudit.TGMsgID
					if srcPostID <= 0 {
						srcPostID = srcTGMsgID
					}
					if srcPostID > 0 {
						fwdPayload["fwd_channel_post"] = srcPostID
					}
					if fromGrp.SignaturesEnabled {
						postAuthor := firstNonEmptyString(srcPayload["from_name"], srcAudit.FromNickname, srcAudit.FromUsername)
						if postAuthor == "" && srcAudit.FromUID != "" {
							if origUser, err := g.store.GetUserByUID(ctx, srcAudit.FromUID); err == nil && origUser != nil {
								if strings.TrimSpace(origUser.Nickname) != "" {
									postAuthor = strings.TrimSpace(origUser.Nickname)
								} else {
									postAuthor = strings.TrimSpace(origUser.Username)
								}
							}
						}
						if postAuthor != "" {
							fwdPayload["fwd_post_author"] = postAuthor
						} else {
							delete(fwdPayload, "fwd_post_author")
						}
					} else {
						delete(fwdPayload, "fwd_post_author")
					}
				} else {
					delete(fwdPayload, "fwd_from_is_broadcast")
					delete(fwdPayload, "fwd_post_author")
					delete(fwdPayload, "fwd_channel_post")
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
					if fromRP.ChannelType == models.ChannelTypeGroup && fromRP.TargetID != "" {
						fwdPayload["fwd_from_channel_id"] = fromRP.TargetID
					} else {
						delete(fwdPayload, "fwd_from_channel_id")
					}
				}
			}
			// SRV-P1-11: Populate SavedFromPeer & SavedFromMsgID when forwarding into Saved Messages.
			if toRP.ChannelType == models.ChannelTypePerson && toRP.TargetID == me.UID {
				fwdPayload["saved_from_peer_type"] = int(fromRP.ChannelType)
				fwdPayload["saved_from_peer_id"] = fromRP.TargetID
				savedMsgID := srcAudit.TGMsgID
				if savedMsgID <= 0 {
					savedMsgID = srcTGMsgID
				}
				if savedMsgID > 0 {
					fwdPayload["saved_from_msg_id"] = savedMsgID
				}
				if fromRP.ChannelType == models.ChannelTypeGroup {
					fwdPayload["saved_peer_id"] = "c:" + fromRP.TargetID
				} else {
					fwdPayload["saved_peer_id"] = "u:" + fromRP.TargetID
				}
			} else {
				delete(fwdPayload, "saved_from_peer_type")
				delete(fwdPayload, "saved_from_peer_id")
				delete(fwdPayload, "saved_from_msg_id")
				delete(fwdPayload, "saved_peer_id")
			}
		} else {
			delete(fwdPayload, "fwd_from_uid")
			delete(fwdPayload, "fwd_from_name")
			delete(fwdPayload, "fwd_from_channel_id")
			delete(fwdPayload, "fwd_from_is_broadcast")
			delete(fwdPayload, "fwd_post_author")
			delete(fwdPayload, "fwd_channel_post")
			delete(fwdPayload, "fwd_date")
			delete(fwdPayload, "saved_from_peer_type")
			delete(fwdPayload, "saved_from_peer_id")
			delete(fwdPayload, "saved_from_msg_id")
			delete(fwdPayload, "saved_peer_id")
		}

		if isScheduled {
			u, _, sErr := g.scheduleMTProtoMessageWithOptions(ctx, me, toRP, newMsgID, effSrcType, fwdPayload, schedDate, item.randID, repeatPeriodSec, req.Silent)
			if sErr != nil {
				return nil, true, sErr
			}
			if u != nil {
				for _, upd := range u.Updates {
					if _, isMsgID := upd.(*tg.UpdateMessageID); isMsgID {
						msgIDUpdates = append(msgIDUpdates, upd)
					} else {
						newMsgUpdates = append(newMsgUpdates, upd)
					}
				}
				collectUsersAndChats(userMap, chatMap, u.Users, u.Chats)
			}
			continue
		}

		if len(msgIDUpdates) == 0 && len(newMsgUpdates) == 0 {
			if err := g.checkAndConsumeSlowMode(ctx, me, toRP); err != nil {
				return nil, true, err
			}
		}

		randID := item.randID
		rawBytes, _ := json.Marshal(fwdPayload)
		newAudit := &models.AuditMessage{
			MessageID:   newMsgID,
			ChannelID:   toRP.ChannelKey,
			ChannelType: toRP.ChannelType,
			FromUID:     me.UID,
			MsgType:     effSrcType,
			TopicID:     targetTopicID,
			PayloadJSON: string(rawBytes),
			ExpiresAt:   g.resolveAutoDeleteExpiresAt(ctx, me.UID, toRP),
			CreatedAt:   time.Now(),
		}
		if err := g.store.SaveAuditMessage(ctx, newAudit); err != nil {
			continue
		}
		// Ensure newAudit.TGMsgID is assigned and stamped into the WS payload before broadcasting.
		if newAudit.TGMsgID <= 0 {
			if tid, tErr := g.store.GetOrCreateMTProtoMsgID(ctx, newAudit.MessageID); tErr == nil && tid > 0 {
				newAudit.TGMsgID = tid
			}
		}
		if newAudit.TGMsgID > 0 {
			fwdPayload["tg_msg_id"] = newAudit.TGMsgID
			if updatedBytes, mErr := json.Marshal(fwdPayload); mErr == nil {
				rawBytes = updatedBytes
			}
		}

		var pts int
		if toRP.ChannelType == models.ChannelTypeGroup {
			pts = g.logChannelPtsMessage(ctx, toRP.ChannelKey, "new_message", newAudit)
			g.markOriginSession(newMsgID, originSessionKey, pts)
		} else {
			unlock := g.lockUserPush(me.UID)
			pts = g.logUserPtsMessage(ctx, me.UID, "new_message", newAudit)
			g.markOriginSession(newMsgID, originSessionKey, pts)
			unlock()
		}

		if g.hub != nil {
			_ = g.hub.SendMessage(ctx, me.UID, toRP.TargetID, toRP.ChannelType, rawBytes)
		}

		tgMsg, us, cs := g.mapAuditMessage(ctx, newAudit, me.UID)
		if g.apiSrv != nil {
			preview, _ := fwdPayload["text"].(string)
			preview = strings.TrimSpace(preview)
			if preview == "" {
				switch effSrcType {
				case models.MsgTypeImage:
					preview = "[图片]"
				case models.MsgTypeVoice:
					preview = "[语音消息]"
				case models.MsgTypeVideoNote:
					preview = "[视频消息]"
				case models.MsgTypeSticker:
					preview = "[贴纸]"
				case models.MsgTypeFile:
					preview = "[文件]"
				default:
					preview = "转发了一条消息"
				}
			}
			if g.apiSrv.ShouldRedactPushPreview(ctx, me.UID, toRP.TargetID, toRP.ChannelType, fwdPayload) {
				preview = "您有一条新消息"
			}
			pushMsgID := newAudit.TGMsgID
			if pushMsgID <= 0 && tgMsg != nil {
				pushMsgID = tgMsg.ID
			}
			g.apiSrv.NotifyWebPushMessageWithOptions(ctx, me.UID, toRP.TargetID, toRP.ChannelType, me.Nickname, preview, req.Silent)
			g.apiSrv.NotifyMessageAPNsWithOptions(ctx, me.UID, toRP.TargetID, toRP.ChannelType, pushMsgID, me.Nickname, preview, api.APNSNotifyOptions{Silent: req.Silent})
		}
		collectUsersAndChats(userMap, chatMap, us, cs)
		if randID != 0 {
			msgIDUpdates = append(msgIDUpdates, &tg.UpdateMessageID{ID: tgMsg.ID, RandomID: randID})
		}
		if toRP.ChannelType == models.ChannelTypeGroup {
			newMsgUpdates = append(newMsgUpdates, &tg.UpdateNewChannelMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		} else {
			newMsgUpdates = append(newMsgUpdates, &tg.UpdateNewMessage{Message: tgMsg, Pts: pts, PtsCount: 1})
		}
	}

	allUpdates = append(msgIDUpdates, newMsgUpdates...)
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

func (g *Gateway) handleBatchDelete(ctx context.Context, originSessionKey sessionKey, me *models.User, groupID string, channelType uint8, tgIDs []int, revoke bool) (*tg.MessagesAffectedMessages, bool, error) {
	tgIDs = capDedupIntIDs(tgIDs, maxMTProtoBatchIDs)
	settings, _ := g.store.GetSettings(ctx)
	mode := models.EffectiveAntiRecallMode(settings)
	adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
	// Allow DM local-only delete (!revoke) even if global recall flag is disabled.
	isPureDMLocalDelete := channelType == models.ChannelTypePerson && !revoke
	if !isPureDMLocalDelete && !settings.Features.AllowMessageRecall && !adminBypass {
		return nil, true, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
	}
	if channelType == models.ChannelTypeGroup && groupID != "" {
		if !g.canAccessChannel(ctx, me.UID, groupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
	}
	antiRecallKeepNotice := mode == models.AntiRecallModeKeepWithNotice &&
		(settings.AntiRecallPolicy == models.PolicyAllUsers || settings.AntiRecallPolicy == models.PolicyAdminsOnly)
	isSysAdmin := models.IsAdminRole(me.Role)
	groupAdminCache := map[string]bool{}
	canDeleteInGroup := func(gid string) bool {
		if ok, cached := groupAdminCache[gid]; cached {
			return ok
		}
		grp, err := g.store.GetGroup(ctx, gid)
		ok := err == nil && grp != nil && g.hasGroupAdminRight(ctx, grp, me, "delete_messages")
		groupAdminCache[gid] = ok
		return ok
	}

	type deletedBatch struct {
		channelType uint8
		channelID   string // groupID for group, peerUID for DM
		goIDs       []string
		tgIDs       []int
	}
	batches := map[string]*deletedBatch{}
	var deletedGoIDs []string
	var deletedTGIDs []int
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
		// R17-D3: Non-admins cannot delete or hide screenshot_taken service alerts (anti-tampering).
		if !isSysAdmin && models.IsScreenshotTakenServiceMessage(audit) {
			denied++
			continue
		}
		// v4.6.4: When revoke==false on EITHER 1v1 DM or group chat, persist local hide in user_hidden_messages
		// without globally recalling/deleting for other members!
		if !revoke {
			_ = g.store.HideMessageForUser(ctx, me.UID, audit.ChannelID, goID)
			deletedGoIDs = append(deletedGoIDs, goID)
			deletedTGIDs = append(deletedTGIDs, mid)
			var targetID string
			if audit.ChannelType == models.ChannelTypeGroup {
				targetID = audit.ChannelID
			} else {
				targetID = peerUIDFromAuditKey(me.UID, audit.ChannelID)
				if targetID == "" {
					targetID = me.UID
				}
			}
			bKey := fmt.Sprintf("self:%d:%s", audit.ChannelType, targetID)
			b := batches[bKey]
			if b == nil {
				b = &deletedBatch{channelType: audit.ChannelType, channelID: targetID}
				batches[bKey] = b
			}
			b.goIDs = append(b.goIDs, goID)
			b.tgIDs = append(b.tgIDs, mid)
			continue
		}

		// Round 10 Problem 7 + SRV-10: in hide_member_revoke mode, strictly block non-admin revoke=true and group deletes.
		// System admins and group admins/owners with delete_messages right retain delete/revoke capabilities.
		if mode == models.AntiRecallModeHideMemberRevoke {
			allowedMgr := isSysAdmin || (audit.ChannelType == models.ChannelTypeGroup && canDeleteInGroup(audit.ChannelID))
			if !allowedMgr {
				denied++
				continue
			}
		}

		// P0-2 + SRV-10: global recall (revoke=true) requires message author, group admin with delete_messages right, or system admin.
		allowed := audit.FromUID == me.UID || isSysAdmin
		if !allowed && audit.ChannelType == models.ChannelTypeGroup {
			allowed = canDeleteInGroup(audit.ChannelID)
		}
		if !allowed {
			denied++
			continue
		}

		_ = g.store.MarkMessageRecalled(ctx, goID, me.UID)
		deletedGoIDs = append(deletedGoIDs, goID)
		deletedTGIDs = append(deletedTGIDs, mid)
		if audit.ChannelType == models.ChannelTypeGroup {
			_ = g.store.AppendChannelAdminLog(ctx, &models.ChannelAdminLog{
				GroupID:     audit.ChannelID,
				ActorUID:    me.UID,
				Action:      "delete_message",
				TargetUID:   audit.FromUID,
				MessageID:   goID,
				PayloadJSON: audit.PayloadJSON,
			})
		}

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
		b.tgIDs = append(b.tgIDs, mid)
	}

	if len(deletedGoIDs) == 0 && denied > 0 {
		return nil, true, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
	}
	if len(deletedGoIDs) > 0 {
		if revoke {
			g.invalidateMediaACLCache()
		} else {
			g.invalidateMediaACLForUser(me.UID)
		}
	}

	// Allocate & log PTS ONCE before hub fanout and mark origin session on EVERY deleted goID so onHubEvent never double-increments!
	ptsCount := maxInt(len(deletedGoIDs), 1)
	if len(deletedGoIDs) == 0 {
		ptsCount = 0
	}
	var pts int
	if ptsCount > 0 {
		if revoke && antiRecallKeepNotice {
			// v4.6.5 + SRV-13: Assign independent sequential pts_i (PtsCount=1, kind="edit_message") per recalled message
			// serialized under lockUserPush for DMs so batch anti-recall matches per-message fanout with zero PTS holes!
			ptsCount = 0
			isGroupDel := channelType == models.ChannelTypeGroup && groupID != ""
			var unlock func()
			if !isGroupDel {
				unlock = g.lockUserPush(me.UID)
			}
			for _, goID := range deletedGoIDs {
				audit, _ := g.store.GetAuditMessage(ctx, goID)
				var msgPts int
				if isGroupDel {
					msgPts = g.logChannelPtsMessage(ctx, groupID, "edit_message", audit)
				} else {
					msgPts = g.logUserPtsMessage(ctx, me.UID, "edit_message", audit)
				}
				pts = msgPts
				ptsCount++
				g.markOriginSession("del:"+goID, originSessionKey, msgPts)
			}
			if unlock != nil {
				unlock()
			}
		} else {
			if revoke && channelType == models.ChannelTypeGroup && groupID != "" {
				pts = g.logChannelPtsDelete(ctx, groupID, deletedTGIDs, ptsCount)
				for _, b := range batches {
					for _, gid := range b.goIDs {
						g.markOriginSession("del:"+gid, originSessionKey, pts)
					}
				}
			} else {
				unlock := g.lockUserPush(me.UID)
				pts = g.logUserPtsDelete(ctx, me.UID, deletedTGIDs, ptsCount)
				for _, b := range batches {
					for _, gid := range b.goIDs {
						g.markOriginSession("del:"+gid, originSessionKey, pts)
					}
				}
				unlock()
			}
		}
	} else {
		if channelType == models.ChannelTypeGroup && groupID != "" {
			pts = g.currentChannelPts(groupID)
		} else {
			pts = g.currentUserPts(me.UID)
		}
	}

	if len(deletedGoIDs) > 0 && g.hub != nil {
		for bKey, b := range batches {
			firstTGID := 0
			if len(b.tgIDs) > 0 {
				firstTGID = b.tgIDs[0]
			}
			if strings.HasPrefix(bKey, "self:") {
				payload, _ := json.Marshal(map[string]any{
					"message_ids": b.goIDs,
					"tg_msg_ids":  b.tgIDs,
					"tg_msg_id":   firstTGID,
					"local_only":  true,
				})
				g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
					Type:        "message.deleted",
					ChannelID:   b.channelID,
					ChannelType: b.channelType,
					FromUID:     me.UID,
					Payload:     payload,
					Timestamp:   time.Now().UnixMilli(),
				})
				continue
			}
			if antiRecallKeepNotice {
				// Anti-recall retention: emit MsgTypeRecall (102) with dual target_message_id / target_msg_id + tg_msg_id keys.
				// Preserve each goID's individually assigned pts_i already recorded via markOriginSession above!
				for i, goID := range b.goIDs {
					tgID := 0
					if i < len(b.tgIDs) {
						tgID = b.tgIDs[i]
					}
					cmd, _ := json.Marshal(map[string]any{
						"type":               models.MsgTypeRecall,
						"target_message_id":  goID,
						"target_msg_id":      goID,
						"tg_msg_id":          tgID,
						"recalled_by":        me.UID,
						"anti_recall_mode":   mode,
						"anti_recall_policy": settings.AntiRecallPolicy,
					})
					if b.channelID != "" {
						_ = g.hub.SendMessage(ctx, me.UID, b.channelID, b.channelType, cmd)
					}
				}
			} else {
				payload, _ := json.Marshal(map[string]any{
					"message_ids": b.goIDs,
					"tg_msg_ids":  b.tgIDs,
					"tg_msg_id":   firstTGID,
				})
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
	return &tg.MessagesAffectedMessages{
		Pts:      pts,
		PtsCount: ptsCount,
	}, true, nil
}

func (g *Gateway) markReadAndNotify(ctx context.Context, originSessionKey sessionKey, me *models.User, rp *resolvedPeer, maxID int) (bool, int) {
	// v4.6.4: Always clear manual "mark as unread" badge when user marks history read!
	if rp != nil && rp.TargetID != "" {
		if err := g.store.ClearChannelMarkedUnread(ctx, me.UID, rp.TargetID, rp.ChannelType); err != nil {
			log.Printf("[mtproto] ClearChannelMarkedUnread uid=%s ch=%s type=%d err=%v", me.UID, rp.TargetID, rp.ChannelType, err)
		}
	}
	goMsgID := g.idMap.ResolveGoMsgID(maxID)
	if goMsgID == "" {
		if latest, err := g.store.GetChannelLatestMessage(ctx, rp.ChannelKey, rp.ChannelType); err == nil && latest != nil {
			goMsgID = latest.MessageID
		}
	}
	if goMsgID == "" {
		return false, 0
	}
	msg, err := g.store.GetAuditMessage(ctx, goMsgID)
	if err != nil || msg == nil {
		return false, 0
	}
	if msg.FromUID != me.UID {
		_ = g.store.RecordMessageRead(ctx, msg.MessageID, rp.ChannelKey, rp.ChannelType, me.UID)
	}
	advanced, _ := g.store.UpsertChannelReadState(ctx, rp.ChannelKey, rp.ChannelType, me.UID, msg.MessageID, msg.CreatedAt, msg.FromUID)
	// v4.6.5: When watermark did NOT advance, return immediately without touching PTS or emitting hub MsgTypeRead!
	if !advanced {
		return false, 0
	}
	tgID := msg.TGMsgID
	if tgID <= 0 {
		tgID = g.idMap.MsgID(msg.MessageID)
	}
	var readPts int
	if rp.ChannelType == models.ChannelTypeGroup {
		// v4.6.5: Reading a group NEVER advances shared channel PTS!
		readPts = g.currentChannelPts(rp.ChannelKey)
		if g.hub != nil {
			g.markOriginSession("read:"+me.UID+":"+msg.MessageID, originSessionKey, readPts)
		}
	} else {
		unlock := g.lockUserPush(me.UID)
		readPts = g.logUserPtsRead(ctx, me.UID, "read_inbox", rp.TargetID, tgID)
		if g.hub != nil {
			g.markOriginSession("read:"+me.UID+":"+msg.MessageID, originSessionKey, readPts)
		}
		unlock()
	}
	if g.hub == nil {
		return true, readPts
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":                models.MsgTypeRead,
		"reader_uid":          me.UID,
		"last_msg_id":         msg.MessageID,
		"tg_msg_id":           tgID,
		"advanced":            true,
		"last_msg_created_at": msg.CreatedAt.UTC().Format(time.RFC3339),
	})

	allowReceipts := true
	if sys, err := g.store.GetSettings(ctx); err == nil {
		bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
		if !bypass && !sys.Features.AllowReadReceipts {
			allowReceipts = false
		}
	}
	if allowReceipts {
		_ = g.hub.SendMessage(ctx, me.UID, rp.TargetID, rp.ChannelType, cmd)
	} else {
		// Read watermark advanced but read receipts disabled: sync reader's own other devices only.
		g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
			Type:        "message.event",
			FromUID:     me.UID,
			ChannelID:   rp.TargetID,
			ChannelType: rp.ChannelType,
			Payload:     cmd,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	return true, readPts
}

func (g *Gateway) buildTGDialog(peer tg.PeerClass, topMsgID int, d models.DialogSummary, isGroup bool, channelKey string, isSaved bool) *tg.Dialog {
	readInID := 0
	if d.LastReadInboxMsgID != "" {
		readInID = g.idMap.LookupMsgID(d.LastReadInboxMsgID)
	}
	readOutID := 0
	if d.LastReadOutboxMsgID != "" {
		readOutID = g.idMap.LookupMsgID(d.LastReadOutboxMsgID)
	}
	if topMsgID > 0 {
		if readInID > topMsgID {
			readInID = topMsgID
		}
		if readOutID > topMsgID {
			readOutID = topMsgID
		}
		if isSaved {
			readOutID = topMsgID
		}
	} else {
		readInID = 0
		readOutID = 0
	}
	notify := tg.PeerNotifySettings{}
	notify.SetShowPreviews(true)
	if d.MuteUntil != nil {
		if d.MuteUntil.After(time.Now()) {
			notify.SetSilent(true)
			notify.SetMuteUntil(int(d.MuteUntil.Unix()))
		} else {
			notify.SetSilent(false)
		}
	} else if d.IsMuted {
		notify.SetSilent(true)
		notify.SetMuteUntil(2147483647)
	} else {
		notify.SetSilent(false)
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
	if d.DraftText != "" || d.DraftReplyTo != "" {
		draftTS := 0
		if d.DraftUpdatedAt != nil && !d.DraftUpdatedAt.IsZero() {
			draftTS = int(d.DraftUpdatedAt.Unix())
		} else if !d.LastMessageAt.IsZero() {
			draftTS = int(d.LastMessageAt.Unix())
		}
		if draftTS <= 0 {
			draftTS = int(time.Now().Unix())
		}
		dm := &tg.DraftMessage{Message: d.DraftText, Date: draftTS}
		if d.DraftReplyTo != "" {
			if replyNum := g.idMap.LookupMsgID(d.DraftReplyTo); replyNum > 0 {
				dm.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyNum})
			}
		}
		dlg.SetDraft(dm)
	}
	if isGroup && channelKey != "" {
		dlg.SetPts(g.currentChannelPts(channelKey))
	}
	return dlg
}

func (g *Gateway) attachDialogAiStyle(dlg *tg.Dialog, styleKey string, aiStyles map[string]string) {
	if dlg == nil || styleKey == "" || len(aiStyles) == 0 {
		return
	}
	raw, ok := aiStyles[styleKey]
	if !ok || strings.TrimSpace(raw) == "" {
		return
	}
	st, ok := g.decodeStoredAIChatStyle(raw)
	if !ok || st == nil {
		return
	}
	var dm *tg.DraftMessage
	if existing, hasDraft := dlg.GetDraft(); hasDraft {
		if cur, isDM := existing.(*tg.DraftMessage); isDM && cur != nil {
			dm = cur
		}
	}
	if dm == nil {
		dm = &tg.DraftMessage{
			Message: "",
			Date:    int(time.Now().Unix()),
		}
	}
	dm.SetAiStyle(*st)
	dlg.SetDraft(dm)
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
	aiStyles, _ := g.store.ListUserAIChatStyles(ctx, me.UID)

	type dialogEntry struct {
		dialog   *tg.Dialog
		msg      tg.MessageClass
		users    []tg.UserClass
		chats    []tg.ChatClass
		peerKey  string
		topMsgID int
		date     int
		pinned   bool
	}
	entries := make([]dialogEntry, 0, len(summaries)+16)
	seenPeers := map[string]struct{}{}
	allowDrafts := g.isFeatureAllowed(ctx, me, "allow_cloud_drafts")

	for _, d := range summaries {
		if !allowDrafts {
			d.DraftText = ""
			d.DraftReplyTo = ""
		}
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
			var mappedMsg tg.MessageClass
			var us []tg.UserClass
			cs := []tg.ChatClass{ch}
			topID := 0
			msgDate := int(grp.CreatedAt.Unix())
			if msgDate <= 0 {
				msgDate = 1
			}
			if d.LastMessage != nil {
				m, mus, mcs := g.mapAuditMessageClass(ctx, d.LastMessage, me.UID)
				mappedMsg = m
				topID, msgDate = msgClassIDAndDate(m)
				if msgDate <= 0 {
					msgDate = int(grp.CreatedAt.Unix())
					if msgDate <= 0 {
						msgDate = 1
					}
				}
				us = append(us, mus...)
				cs = append(cs, mcs...)
			}
			dlg := g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ID}, topID, d, true, grp.GroupID, false)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", models.ChannelTypeGroup, grp.GroupID), aiStyles)
			g.populateDialogUnreadMentions(ctx, me, dlg, grp.GroupID, models.ChannelTypeGroup, false)
			entries = append(entries, dialogEntry{
				dialog:   dlg,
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
			var mappedMsg tg.MessageClass
			us := []tg.UserClass{tu}
			var cs []tg.ChatClass
			topID := 0
			msgDate := 0
			if d.LastMessage != nil {
				m, mus, mcs := g.mapAuditMessageClass(ctx, d.LastMessage, me.UID)
				mappedMsg = m
				topID, msgDate = msgClassIDAndDate(m)
				us = append(us, mus...)
				cs = append(cs, mcs...)
			}
			// Skip silent zero-message private dialogs so Windows/Android/iOS show identical chat lists
			// (silent contacts remain accessible via contacts.getContacts).
			if topID == 0 && d.DraftText == "" && !d.IsPinned {
				continue
			}
			isSaved := u.UID == me.UID
			dlg := g.buildTGDialog(&tg.PeerUser{UserID: tu.ID}, topID, d, false, "", isSaved)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", models.ChannelTypePerson, u.UID), aiStyles)
			g.populateDialogUnreadMentions(ctx, me, dlg, auditChannelKey(me.UID, u.UID, models.ChannelTypePerson), models.ChannelTypePerson, isSaved)
			entries = append(entries, dialogEntry{
				dialog:   dlg,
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

	// SRV-P1-1: Append silent zero-message joined groups strictly respecting pref.IsArchived == archived
	// so archived zero-message groups appear in Folder 1 and never leak into Folder 0.
	var joinedGroups []models.Group
	if groups, err := g.store.ListGroupsForUser(ctx, me.UID); err == nil {
		joinedGroups = groups
		for i := range groups {
			if _, ok := seenPeers["g:"+groups[i].GroupID]; ok {
				continue
			}
			pref := g.loadChannelPref(ctx, me.UID, groups[i].GroupID, models.ChannelTypeGroup)
			if pref.IsArchived != archived {
				continue
			}
			if req.ExcludePinned && pref.IsPinned {
				continue
			}
			ch := g.mapChannel(ctx, &groups[i], me.UID)
			zeroSummary := models.DialogSummary{
				ChannelID:    groups[i].GroupID,
				ChannelType:  models.ChannelTypeGroup,
				IsPinned:     pref.IsPinned,
				IsMuted:      pref.IsMuted,
				MuteUntil:    pref.MuteUntil,
				IsArchived:   pref.IsArchived,
				MarkedUnread: pref.MarkedUnread,
			}
			dlg := g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ID}, 0, zeroSummary, true, groups[i].GroupID, false)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", models.ChannelTypeGroup, groups[i].GroupID), aiStyles)
			grpDate := int(groups[i].CreatedAt.Unix())
			if grpDate <= 0 {
				grpDate = 1
			}
			entries = append(entries, dialogEntry{
				dialog:  dlg,
				chats:   []tg.ChatClass{ch},
				peerKey: "c:" + strconv.FormatInt(ch.ID, 10),
				date:    grpDate,
				pinned:  pref.IsPinned,
			})
		}
	}

	// v4.6.5: Strictly sort entries (pinned DESC, date DESC, topMsgID DESC) so OffsetDate/OffsetID pagination never loops!
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].pinned != entries[j].pinned {
			return entries[i].pinned
		}
		if entries[i].date != entries[j].date {
			return entries[i].date > entries[j].date
		}
		return entries[i].topMsgID > entries[j].topMsgID
	})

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

	dialogs := make([]tg.DialogClass, 0, endIdx-startIdx+1)
	messages := make([]tg.MessageClass, 0, endIdx-startIdx+1)
	userMap := map[int64]*tg.User{meTG.ID: meTG}
	chatMap := map[int64]*tg.Channel{}

	// SRV-P1-1: When loading main Folder 0 (first page), inject DialogFolder(ID=1) summary if any archived dialogs exist.
	if !archived && startIdx == 0 && !req.ExcludePinned {
		archSummaries, _, _ := g.store.ListDialogs(ctx, me.UID, true, "", 200)
		archSeen := map[string]struct{}{}
		var archTopPeer tg.PeerClass
		var archTopMsg tg.MessageClass
		var archTopUsers []tg.UserClass
		var archTopChats []tg.ChatClass
		archTopMsgID := 0
		archTopDate := -1
		unreadMutedPeers := 0
		unreadUnmutedPeers := 0
		unreadMutedMsgs := 0
		unreadUnmutedMsgs := 0
		archCount := 0
		now := time.Now()
		for _, ad := range archSummaries {
			if ad.ChannelType == models.ChannelTypeGroup {
				archSeen["g:"+ad.ChannelID] = struct{}{}
			} else {
				archSeen["u:"+ad.ChannelID] = struct{}{}
			}
			isMuted := (ad.MuteUntil != nil && ad.MuteUntil.After(now)) || (ad.MuteUntil == nil && ad.IsMuted)
			if ad.UnreadCount > 0 || ad.MarkedUnread {
				if isMuted {
					unreadMutedPeers++
					unreadMutedMsgs += ad.UnreadCount
				} else {
					unreadUnmutedPeers++
					unreadUnmutedMsgs += ad.UnreadCount
				}
			}
			var peer tg.PeerClass
			var m tg.MessageClass
			var us []tg.UserClass
			var cs []tg.ChatClass
			topID := 0
			mDate := int(ad.LastMessageAt.Unix())
			if ad.ChannelType == models.ChannelTypeGroup {
				grp, gErr := g.store.GetGroup(ctx, ad.ChannelID)
				if gErr != nil || grp == nil {
					continue
				}
				ch := g.mapChannel(ctx, grp, me.UID)
				peer = &tg.PeerChannel{ChannelID: ch.ID}
				cs = append(cs, ch)
				if mDate <= 0 {
					mDate = int(grp.CreatedAt.Unix())
				}
			} else {
				u, uErr := g.store.GetUserByUID(ctx, ad.ChannelID)
				if uErr != nil || u == nil {
					continue
				}
				tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
				peer = &tg.PeerUser{UserID: tu.ID}
				us = append(us, tu)
			}
			if ad.LastMessage != nil {
				mapped, mus, mcs := g.mapAuditMessageClass(ctx, ad.LastMessage, me.UID)
				m = mapped
				tid, dts := msgClassIDAndDate(mapped)
				topID = tid
				if dts > 0 {
					mDate = dts
				}
				us = append(us, mus...)
				cs = append(cs, mcs...)
			}
			archCount++
			if mDate > archTopDate || (mDate == archTopDate && topID > archTopMsgID) {
				archTopDate = mDate
				archTopMsgID = topID
				archTopPeer = peer
				archTopMsg = m
				archTopUsers = us
				archTopChats = cs
			}
		}
		for i := range joinedGroups {
			if _, ok := archSeen["g:"+joinedGroups[i].GroupID]; ok {
				continue
			}
			pref := g.loadChannelPref(ctx, me.UID, joinedGroups[i].GroupID, models.ChannelTypeGroup)
			if !pref.IsArchived {
				continue
			}
			ch := g.mapChannel(ctx, &joinedGroups[i], me.UID)
			archCount++
			if pref.MarkedUnread {
				isMuted := (pref.MuteUntil != nil && pref.MuteUntil.After(now)) || (pref.MuteUntil == nil && pref.IsMuted)
				if isMuted {
					unreadMutedPeers++
				} else {
					unreadUnmutedPeers++
				}
			}
			gDate := int(joinedGroups[i].CreatedAt.Unix())
			if archTopPeer == nil || gDate > archTopDate {
				archTopDate = gDate
				archTopMsgID = 0
				archTopPeer = &tg.PeerChannel{ChannelID: ch.ID}
				archTopMsg = nil
				archTopUsers = nil
				archTopChats = []tg.ChatClass{ch}
			}
		}
		if archCount > 0 && archTopPeer != nil {
			dialogs = append(dialogs, &tg.DialogFolder{
				Folder: tg.Folder{
					ID:    1,
					Title: "Archived Chats",
				},
				Peer:                       archTopPeer,
				TopMessage:                 archTopMsgID,
				UnreadMutedPeersCount:      unreadMutedPeers,
				UnreadUnmutedPeersCount:    unreadUnmutedPeers,
				UnreadMutedMessagesCount:   unreadMutedMsgs,
				UnreadUnmutedMessagesCount: unreadUnmutedMsgs,
			})
			if archTopMsg != nil {
				messages = append(messages, archTopMsg)
			}
			collectUsersAndChats(userMap, chatMap, archTopUsers, archTopChats)
		}
	}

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
	aiStyles, _ := g.store.ListUserAIChatStyles(ctx, me.UID)
	var dialogs []tg.DialogClass
	var messages []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}

	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG
	allowDrafts := g.isFeatureAllowed(ctx, me, "allow_cloud_drafts")

	for _, d := range summaries {
		if !d.IsPinned {
			continue
		}
		if !allowDrafts {
			d.DraftText = ""
			d.DraftReplyTo = ""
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
				m, us, cs := g.mapAuditMessageClass(ctx, d.LastMessage, me.UID)
				topID, _ = msgClassIDAndDate(m)
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			dlg := g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ID}, topID, d, true, grp.GroupID, false)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", models.ChannelTypeGroup, grp.GroupID), aiStyles)
			g.populateDialogUnreadMentions(ctx, me, dlg, grp.GroupID, models.ChannelTypeGroup, false)
			dialogs = append(dialogs, dlg)
		} else {
			u, err := g.store.GetUserByUID(ctx, d.ChannelID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
			userMap[tu.ID] = tu
			topID := 0
			if d.LastMessage != nil {
				m, us, cs := g.mapAuditMessageClass(ctx, d.LastMessage, me.UID)
				topID, _ = msgClassIDAndDate(m)
				messages = append(messages, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
			}
			isSaved := u.UID == me.UID
			dlg := g.buildTGDialog(&tg.PeerUser{UserID: tu.ID}, topID, d, false, "", isSaved)
			g.attachDialogAiStyle(dlg, fmt.Sprintf("%d:%s", models.ChannelTypePerson, u.UID), aiStyles)
			g.populateDialogUnreadMentions(ctx, me, dlg, auditChannelKey(me.UID, u.UID, models.ChannelTypePerson), models.ChannelTypePerson, isSaved)
			dialogs = append(dialogs, dlg)
		}
	}

	return &tg.MessagesPeerDialogs{
		Dialogs:  dialogs,
		Messages: messages,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
		State: tg.UpdatesState{
			Pts:  g.currentUserPts(me.UID),
			Qts:  g.currentUserQts(me.UID),
			Date: int(time.Now().Unix()),
			Seq:  0,
		},
	}
}

func (g *Gateway) fetchMessagesByInputIDs(ctx context.Context, me *models.User, ids []tg.InputMessageClass, expectedChannelID string, expectedChannelType uint8) *tg.MessagesMessages {
	if len(ids) > maxMTProtoBatchIDs {
		ids = ids[:maxMTProtoBatchIDs]
	}
	settings, _ := g.store.GetSettings(ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
	hiddenCache := make(map[string]map[string]struct{})
	clearCache := make(map[string]*time.Time)

	type msgLookupKey struct {
		id        int
		isReplyTo bool
	}
	seen := make(map[msgLookupKey]struct{}, len(ids))
	var msgs []tg.MessageClass
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	bc := g.newAuditMessageBatchCtx(ctx, me.UID)
	for _, in := range ids {
		var msgID int
		isReplyTo := false
		switch im := in.(type) {
		case *tg.InputMessageID:
			msgID = im.ID
		case *tg.InputMessageReplyTo:
			msgID = im.ID
			isReplyTo = true
		}
		if msgID <= 0 {
			continue
		}
		lk := msgLookupKey{id: msgID, isReplyTo: isReplyTo}
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		goID := g.idMap.ResolveGoMsgID(msgID)
		if goID == "" {
			continue
		}
		audit, err := g.store.GetAuditMessage(ctx, goID)
		if err != nil || audit == nil {
			continue
		}
		// P0-1 IDOR fix + SRV-12: verify channel binding (for channels.getMessages) and caller read access.
		if expectedChannelID != "" && (audit.ChannelID != expectedChannelID || audit.ChannelType != expectedChannelType) {
			continue
		}
		if !g.canReadChannel(ctx, me.UID, audit.ChannelID, audit.ChannelType) {
			continue
		}
		if (audit.IsRecalled && !retainRecalled) || g.isAuditHiddenForViewer(ctx, me.UID, audit, hiddenCache, clearCache) {
			continue
		}
		if isReplyTo {
			var pm map[string]any
			if json.Unmarshal([]byte(audit.PayloadJSON), &pm) != nil || pm == nil {
				continue
			}
			parentGoID, _ := pm["reply_to_msg_id"].(string)
			if strings.TrimSpace(parentGoID) == "" {
				continue
			}
			parentAudit, pErr := g.store.GetAuditMessage(ctx, parentGoID)
			if pErr != nil || parentAudit == nil {
				continue
			}
			if expectedChannelID != "" && (parentAudit.ChannelID != expectedChannelID || parentAudit.ChannelType != expectedChannelType) {
				continue
			}
			if !g.canReadChannel(ctx, me.UID, parentAudit.ChannelID, parentAudit.ChannelType) {
				continue
			}
			if (parentAudit.IsRecalled && !retainRecalled) || g.isAuditHiddenForViewer(ctx, me.UID, parentAudit, hiddenCache, clearCache) {
				continue
			}
			audit = parentAudit
		}
		m, us, cs := g.mapAuditMessageClassWithBatch(ctx, audit, me.UID, bc)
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
	bc := g.newAuditMessageBatchCtx(ctx, me.UID)
	for i := range found {
		m, us, cs := g.mapAuditMessageClassWithBatch(ctx, &found[i], me.UID, bc)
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
	fid := extractMediaFileIDFromURL(grp.AvatarURL)
	if fid == "" {
		fid = strings.TrimSpace(grp.VideoFileID)
	}
	if fid != "" {
		hasVideo := grp.VideoFileID != "" || strings.TrimSpace(grp.VideoEmojiMarkup) != ""
		var avatarMF *models.MediaFile
		if g.store != nil {
			avatarMF, _ = g.getMediaFileCached(ctx, fid)
			if avatarMF != nil && strings.HasPrefix(strings.ToLower(avatarMF.MimeType), "video/") {
				hasVideo = true
			}
		}
		cp := &tg.ChatPhoto{
			HasVideo: hasVideo,
			PhotoID:  g.idMap.FileID(fid),
			DCID:     g.dcFromCtx(ctx),
		}
		if stripped := g.avatarStrippedThumb(ctx, avatarMF); len(stripped) > 3 {
			cp.SetStrippedThumb(stripped)
		}
		photo = cp
	}
	noForwards := grp.ProtectContent || g.isGlobalProtectContentActiveForViewer(ctx, viewerUID)
	var viewerUser *models.User
	viewerRole := ""
	if viewerUID != "" && g.store != nil {
		if viewerUser, _ = g.store.GetUserByUID(ctx, viewerUID); viewerUser != nil {
			viewerRole = viewerUser.Role
		}
	}
	allowComments := g.isFeatureAllowed(ctx, viewerUser, "allow_channel_comments")
	hasValidLink := allowComments && g.resolveValidLinkedDiscussionGroup(ctx, grp, viewerUID, viewerRole) != nil
	isActiveOwner := grp.IsActiveOwner(viewerUID)
	ch := &tg.Channel{
		ID:                chID,
		AccessHash:        g.idMap.AccessHash("channel", chID),
		Title:             grp.Name,
		Username:          grp.PublicUsername,
		Creator:           isActiveOwner,
		Megagroup:         !isBroadcast,
		Broadcast:         isBroadcast,
		Signatures:        grp.SignaturesEnabled,
		HasLink:           hasValidLink,
		JoinToSend:        grp.JoinToSend,
		JoinRequest:       grp.JoinRequestRequired,
		Forum:             grp.Kind == models.GroupKindForum,
		Noforwards:        noForwards,
		Date:              int(grp.CreatedAt.Unix()),
		ParticipantsCount: memberCnt,
		Photo:             photo,
	}
	if viewerUID != "" {
		allowGroupCall := g.isFeatureAllowed(ctx, nil, "allow_group_call")
		if isActiveOwner {
			// Match official Telegram: omit restricted admin_rights on creator Channel so
			// Android/iOS/Desktop grant full creator rights and unlock Ownership Transfer (Android BUG-02).
		} else if g.store != nil {
			// v4.6.5: Single GetGroupMemberInfo lookup determines Left, AdminRights, and individual BannedRights.
			info, err := g.store.GetGroupMemberInfo(ctx, grp.GroupID, viewerUID)
			if err != nil || info == nil {
				ch.Left = true
				ch.Creator = false
			} else if info.Role == "owner" {
				ch.Creator = true
			} else if info.Role == "admin" {
				ch.SetAdminRights(adminRightsFromMap(info.AdminRights, false, allowGroupCall))
			} else if mbr, hasMBR := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); hasMBR {
				ch.SetBannedRights(mbr)
			}
		}
	}
	// v4.6.5: ALWAYS attach non-nil DefaultBannedRights on non-broadcast groups so native clients
	// (Android / iOS / tdesktop) never interpret an absent field as default-deny!
	if !isBroadcast {
		if defBR, hasDef := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); hasDef {
			ch.SetDefaultBannedRights(defBR)
		} else {
			ch.SetDefaultBannedRights(tg.ChatBannedRights{
				ChangeInfo:  true,
				PinMessages: true,
				UntilDate:   0,
			})
		}
	} else if defBR, hasDef := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); hasDef {
		ch.SetDefaultBannedRights(defBR)
	}
	return ch
}

func payloadIsAudioMusic(payload map[string]any, mimeType string) bool {
	if isAudio, _ := payload["is_audio"].(bool); isAudio {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "audio/") {
		return true
	}
	return false
}

func (g *Gateway) mapAuditMessage(ctx context.Context, audit *models.AuditMessage, viewerUID string) (*tg.Message, []tg.UserClass, []tg.ChatClass) {
	return g.mapAuditMessageWithBatch(ctx, audit, viewerUID, nil)
}

func (g *Gateway) mapAuditMessageWithBatch(ctx context.Context, audit *models.AuditMessage, viewerUID string, bc *auditMessageBatchCtx) (*tg.Message, []tg.UserClass, []tg.ChatClass) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(audit.PayloadJSON), &payload); err != nil || payload == nil {
		payload = map[string]any{"text": audit.PayloadJSON}
	}

	var users []tg.UserClass
	var chats []tg.ChatClass
	msgID := g.idMap.MsgID(audit.MessageID)

	var peerID tg.PeerClass
	groupProtectContent := false
	dmProtectContent := false
	var groupObj *models.Group
	if audit.ChannelType == models.ChannelTypeGroup {
		chID := g.idMap.GroupID(ctx, g.store, audit.ChannelID)
		peerID = &tg.PeerChannel{ChannelID: chID}
		if grp, ch := g.batchGetGroupAndChannel(ctx, bc, audit.ChannelID, viewerUID); grp != nil {
			groupObj = grp
			groupProtectContent = grp.ProtectContent
			if ch != nil {
				chats = append(chats, ch)
			}
		}
	} else {
		otherUID := peerUIDFromAuditKey(viewerUID, audit.ChannelID)
		if otherUID == "" {
			otherUID = audit.FromUID
		}
		if viewerUID != "" && otherUID != "" && otherUID != viewerUID {
			dmProtectContent = g.batchIsDMProtectContent(ctx, bc, viewerUID, otherUID)
		}
		otherTGID := g.idMap.UserID(ctx, g.store, otherUID)
		peerID = &tg.PeerUser{UserID: otherTGID}
		if otherUID != audit.FromUID {
			if tu := g.batchGetUser(ctx, bc, otherUID, viewerUID); tu != nil {
				users = append(users, tu)
			}
		}
	}

	isBroadcastPost := groupObj != nil && groupObj.Kind == models.GroupKindChannel
	var fromID int64
	if !isBroadcastPost {
		fromID = g.idMap.UserID(ctx, g.store, audit.FromUID)
		if tu := g.batchGetUser(ctx, bc, audit.FromUID, viewerUID); tu != nil {
			users = append(users, tu)
		}
	}

	// P1-6 + SRV-14: Honor AntiRecallPolicy per viewer role (hoisted when bc != nil)!
	var retainRecalled bool
	var globalProtect bool
	if bc != nil && bc.hasSettings {
		retainRecalled = bc.retainRecalled
		globalProtect = bc.globalProtect
	} else {
		settings, _ := g.store.GetSettings(ctx)
		retainRecalled = g.shouldRetainRecalledForViewer(ctx, settings, viewerUID)
		globalProtect = g.isGlobalProtectContentActiveForViewer(ctx, viewerUID)
	}
	recalledHidden := false
	text := firstNonEmptyString(payload["text"], payload["content"], payload["caption"])
	if audit.IsRecalled {
		if retainRecalled {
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

	var msgFromID tg.PeerClass = &tg.PeerUser{UserID: fromID}
	if isBroadcastPost {
		msgFromID = nil
	}
	msg := &tg.Message{
		ID:      msgID,
		Out:     viewerUID != "" && audit.FromUID == viewerUID,
		Post:    isBroadcastPost,
		FromID:  msgFromID,
		PeerID:  peerID,
		Date:    int(audit.CreatedAt.Unix()),
		Message: text,
	}
	if isBroadcastPost {
		if groupObj.SignaturesEnabled {
			authorName := firstNonEmptyString(payload["from_name"], audit.FromNickname, audit.FromUsername)
			if authorName == "" && audit.FromUID != "" && g.store != nil {
				if su, sErr := g.store.GetUserByUID(ctx, audit.FromUID); sErr == nil && su != nil {
					if strings.TrimSpace(su.Nickname) != "" {
						authorName = strings.TrimSpace(su.Nickname)
					} else {
						authorName = strings.TrimSpace(su.Username)
					}
				}
			}
			if authorName != "" {
				msg.SetPostAuthor(authorName)
			}
		}
		if strings.TrimSpace(groupObj.LinkedDiscussionGroupID) != "" {
			var viewerUser *models.User
			viewerRole := ""
			if viewerUID != "" && g.store != nil {
				if viewerUser, _ = g.store.GetUserByUID(ctx, viewerUID); viewerUser != nil {
					viewerRole = viewerUser.Role
				}
			}
			if g.isFeatureAllowed(ctx, viewerUser, "allow_channel_comments") {
				if discGrp := g.resolveValidLinkedDiscussionGroup(ctx, groupObj, viewerUID, viewerRole); discGrp != nil {
					replyCount, maxReplyID, recentRepliers, commentUsers := g.computeChannelPostRepliesMeta(ctx, viewerUID, groupObj, discGrp, audit)
					linkedChID := g.idMap.GroupID(ctx, g.store, discGrp.GroupID)
					mr := tg.MessageReplies{
						Comments:   true,
						Replies:    replyCount,
						RepliesPts: g.currentChannelPts(discGrp.GroupID),
					}
					mr.SetChannelID(linkedChID)
					if len(recentRepliers) > 0 {
						mr.SetRecentRepliers(recentRepliers)
					}
					if maxReplyID > 0 {
						mr.SetMaxID(maxReplyID)
						mr.SetReadMaxID(maxReplyID)
					}
					msg.SetReplies(mr)
					if len(commentUsers) > 0 {
						users = append(users, commentUsers...)
					}
				}
			}
		}
	}
	// Round 27 (P0-SRV-5): Stamp SavedPeerID on messages inside Saved Messages so clients group tabs cleanly.
	if audit.ChannelType == models.ChannelTypePerson && viewerUID != "" && audit.ChannelID == auditChannelKey(viewerUID, viewerUID, models.ChannelTypePerson) {
		pk := savedMessagePeerKey(audit.PayloadJSON, viewerUID)
		if strings.HasPrefix(pk, "c:") {
			gid := strings.TrimPrefix(pk, "c:")
			msg.SetSavedPeerID(&tg.PeerChannel{ChannelID: g.idMap.GroupID(ctx, g.store, gid)})
		} else {
			uid := strings.TrimPrefix(pk, "u:")
			if uid == "" {
				uid = viewerUID
			}
			msg.SetSavedPeerID(&tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, uid)})
		}
	}
	if silent, _ := payload["silent"].(bool); silent {
		msg.SetSilent(true)
	} else if isSilent, _ := payload["is_silent"].(bool); isSilent {
		msg.SetSilent(true)
	}
	if effID := asInt64(payload["effect_id"]); effID != 0 {
		msg.SetEffect(effID)
	}
	// Round 29 (GAP-02): Stamp sender custom rank on group messages when allow_member_tags is active.
	if audit.ChannelType == models.ChannelTypeGroup && !isBroadcastPost && audit.FromUID != "" && g.store != nil {
		if g.isFeatureAllowed(ctx, nil, "allow_member_tags") {
			if mi, mErr := g.store.GetGroupMemberInfo(ctx, audit.ChannelID, audit.FromUID); mErr == nil && mi != nil {
				rank := strings.TrimSpace(mi.CustomRank)
				if rank == "" {
					rank = strings.TrimSpace(mi.CustomTitle)
				}
				if rank != "" {
					msg.SetFromRank(rank)
				}
			}
		}
	}
	// Round 29 (GAP-17): Stamp SummaryFromLanguage on long messages ONLY when allow_ai_tools=true AND private LLM configured.
	if !recalledHidden && len([]rune(text)) >= 120 && g.store != nil {
		if stSet, sErr := g.store.GetSettings(ctx); sErr == nil {
			if stSet.Features.AllowAITools && models.HasEffectiveAIConfig(stSet) {
				msg.SetSummaryFromLanguage("zh")
			}
		}
	}
	ttlSec := int(asFloat(payload["ttl_seconds"]))
	if globalProtect || groupProtectContent || dmProtectContent || ttlSec > 0 {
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
	if g.batchIsMessagePinned(ctx, bc, audit.ChannelID, audit.ChannelType, audit.MessageID) {
		msg.SetPinned(true)
	}
	if gid := asInt64(payload["grouped_id"]); gid != 0 {
		msg.SetGroupedID(gid)
	}
	if replyStoryID := int(asFloat(payload["reply_to_story_id"])); replyStoryID > 0 {
		storyPeerTGID := asInt64(payload["reply_to_story_peer_id"])
		if storyPeerUID, _ := payload["reply_to_story_peer_uid"].(string); storyPeerUID != "" {
			if storyPeerTGID == 0 {
				storyPeerTGID = g.idMap.UserID(ctx, g.store, storyPeerUID)
			}
			if tu := g.batchGetUser(ctx, bc, storyPeerUID, viewerUID); tu != nil {
				users = append(users, tu)
			}
		}
		if storyPeerTGID == 0 {
			if pu, ok := peerID.(*tg.PeerUser); ok {
				storyPeerTGID = pu.UserID
			} else {
				storyPeerTGID = fromID
			}
		}
		msg.ReplyTo = &tg.MessageReplyStoryHeader{
			Peer:    &tg.PeerUser{UserID: storyPeerTGID},
			StoryID: replyStoryID,
		}
	}
	replyGo, _ := payload["reply_to_msg_id"].(string)
	topicGo := strings.TrimSpace(audit.TopicID)
	if topicGo == "" {
		topicGo, _ = payload["topic_id"].(string)
	}
	replyTopID := int(asFloat(payload["reply_to_top_id"]))
	if replyTopID <= 0 && topicGo != "" {
		replyTopID = g.idMap.MsgID(topicGo)
	}
	if msg.ReplyTo == nil && (replyGo != "" || replyTopID > 0) {
		rh := &tg.MessageReplyHeader{}
		hasHeader := false
		if replyGo != "" {
			if replyNum := g.idMap.MsgID(replyGo); replyNum > 0 {
				rh.SetReplyToMsgID(replyNum)
				hasHeader = true
			}
		}
		if replyTopID > 0 {
			rh.SetForumTopic(true)
			rh.SetReplyToTopID(replyTopID)
			if _, hasReplyID := rh.GetReplyToMsgID(); !hasReplyID {
				rh.SetReplyToMsgID(replyTopID)
			}
			hasHeader = true
		}
		if hasHeader {
			if qt, _ := payload["reply_quote_text"].(string); qt != "" {
				rh.SetQuote(true)
				rh.SetQuoteText(qt)
				if qEnts := decodeMessageEntities(payload["reply_quote_entities"]); len(qEnts) > 0 {
					rh.SetQuoteEntities(qEnts)
				}
				if qOff := int(asFloat(payload["reply_quote_offset"])); qOff > 0 {
					rh.SetQuoteOffset(qOff)
				}
			}
			msg.ReplyTo = rh
		}
	}
	if recalledHidden {
		return msg, users, chats
	}
	fwdName, _ := payload["fwd_from_name"].(string)
	fwdChGoID, _ := payload["fwd_from_channel_id"].(string)
	fwdIsBroadcast, _ := payload["fwd_from_is_broadcast"].(bool)
	savedFromID, _ := payload["saved_from_peer_id"].(string)
	savedFromType := int(asFloat(payload["saved_from_peer_type"]))
	savedFromMsgID := int(asFloat(payload["saved_from_msg_id"]))
	if fwdName != "" || (fwdIsBroadcast && fwdChGoID != "") || savedFromID != "" {
		fwdDate := int(audit.CreatedAt.Unix())
		if fd, ok := payload["fwd_date"].(float64); ok && fd > 0 {
			fwdDate = int(fd)
		}
		fwd := tg.MessageFwdHeader{
			FromName: fwdName,
			Date:     fwdDate,
		}
		if fwdIsBroadcast && fwdChGoID != "" {
			fwdChID := g.idMap.GroupID(ctx, g.store, fwdChGoID)
			fwd.SetFromID(&tg.PeerChannel{ChannelID: fwdChID})
			if _, ch := g.batchGetGroupAndChannel(ctx, bc, fwdChGoID, viewerUID); ch != nil {
				chats = append(chats, ch)
			}
			if cp := int(asFloat(payload["fwd_channel_post"])); cp > 0 {
				fwd.SetChannelPost(cp)
			}
			if pa, _ := payload["fwd_post_author"].(string); strings.TrimSpace(pa) != "" {
				fwd.SetPostAuthor(strings.TrimSpace(pa))
			}
		} else if fwdUID, _ := payload["fwd_from_uid"].(string); fwdUID != "" {
			allowFwdLink := true
			var origUser *models.User
			if g.store != nil {
				if u, uErr := g.store.GetUserByUID(ctx, fwdUID); uErr == nil && u != nil {
					origUser = u
					var viewerUser *models.User
					if viewerUID != "" {
						viewerUser, _ = g.store.GetUserByUID(ctx, viewerUID)
					}
					allowFwdLink = g.canViewUserForwards(ctx, viewerUser, origUser)
				}
			}
			if allowFwdLink {
				fwd.SetFromID(&tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, fwdUID)})
				if origUser != nil {
					users = append(users, g.mapUser(ctx, origUser, viewerUID, origUser.UID == viewerUID))
				}
			}
		}
		if savedFromID != "" {
			if savedFromType == int(models.ChannelTypeGroup) {
				sfChID := g.idMap.GroupID(ctx, g.store, savedFromID)
				fwd.SetSavedFromPeer(&tg.PeerChannel{ChannelID: sfChID})
				if _, ch := g.batchGetGroupAndChannel(ctx, bc, savedFromID, viewerUID); ch != nil {
					chats = append(chats, ch)
				}
			} else {
				sfUID := g.idMap.UserID(ctx, g.store, savedFromID)
				fwd.SetSavedFromPeer(&tg.PeerUser{UserID: sfUID})
				if g.store != nil {
					if u, uErr := g.store.GetUserByUID(ctx, savedFromID); uErr == nil && u != nil {
						users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
					}
				}
			}
			if savedFromMsgID > 0 {
				fwd.SetSavedFromMsgID(savedFromMsgID)
			}
		}
		msg.SetFwdFrom(fwd)
	}

	// Map Media attachments (Photo, File, Voice, Video, Sticker, Dice, Poll, TodoList)
	dcID := g.dcFromCtx(ctx)
	fileIDStr, _ := payload["file_id"].(string)
	if fileIDStr == "" {
		if uStr, _ := payload["url"].(string); uStr != "" {
			fileIDStr = extractMediaFileIDFromURL(uStr)
		}
	}
	spoiler := api.PayloadHasSpoiler(payload)
	ttlRead, _ := payload["ttl_read"].(bool)

	effMsgType := effectiveAuditMsgType(*audit, payload)
	switch effMsgType {
	case models.MsgTypeDice:
		emo, _ := payload["dice_emoticon"].(string)
		if emo == "" {
			emo = "🎲"
		}
		val := int(asFloat(payload["dice_value"]))
		if val <= 0 {
			val = 1
		}
		msg.Media = &tg.MessageMediaDice{
			Value:    val,
			Emoticon: emo,
		}
		msg.Message = ""

	case models.MsgTypeImage:
		if ttlSec > 0 && ttlRead {
			mPhoto := &tg.MessageMediaPhoto{}
			mPhoto.SetTTLSeconds(ttlSec)
			msg.Media = mPhoto
		} else if fileIDStr != "" {
			pid := g.idMap.FileID(fileIDStr)
			sizeBytes := int(asFloat(payload["size_bytes"]))
			w := int(asFloat(payload["width"]))
			h := int(asFloat(payload["height"]))
			if w <= 0 || h <= 0 {
				w, h = g.getMediaDims(fileIDStr)
			}
			builtPhoto := g.buildPhotoForDC(pid, audit.CreatedAt, w, h, sizeBytes, dcID)
			if ttlSec > 0 && builtPhoto != nil {
				builtPhoto.FileReference = []byte("fdb-ttl")
			}
			mPhoto := &tg.MessageMediaPhoto{
				Photo: builtPhoto,
			}
			if spoiler {
				mPhoto.SetSpoiler(true)
			}
			if ttlSec > 0 {
				mPhoto.SetTTLSeconds(ttlSec)
				if !msg.Out {
					msg.SetMediaUnread(true)
				}
			}
			msg.Media = mPhoto
		}

	case models.MsgTypeSticker:
		if item, ok := lookupBuiltinStickerByPayload(payload); ok {
			msg.Media = &tg.MessageMediaDocument{
				Document: g.buildStickerDocument(item, dcID),
			}
			msg.Message = ""
		} else if dbDocID := asInt64(payload["db_sticker_doc_id"]); dbDocID > 0 {
			if doc, ok := g.lookupAnyStickerDocument(ctx, viewerUID, dbDocID, dcID); ok && doc != nil {
				msg.Media = &tg.MessageMediaDocument{Document: doc}
				msg.Message = ""
			}
		} else if stkID := asInt64(payload["sticker_id"]); stkID > 0 {
			if doc, ok := g.lookupAnyStickerDocument(ctx, viewerUID, stkID, dcID); ok && doc != nil {
				msg.Media = &tg.MessageMediaDocument{Document: doc}
				msg.Message = ""
			}
		}
		if msg.Media == nil && fileIDStr != "" {
			did := g.idMap.FileID(fileIDStr)
			fileName, _ := payload["file_name"].(string)
			if fileName == "" {
				fileName = "sticker.tgs"
			}
			mimeType, _ := payload["mime_type"].(string)
			isTGS, _ := payload["is_tgs"].(bool)
			if mimeType == "" {
				if isTGS || strings.HasSuffix(strings.ToLower(fileName), ".tgs") {
					mimeType = "application/x-tgsticker"
					isTGS = true
				} else {
					mimeType = "image/webp"
				}
			}
			if strings.EqualFold(mimeType, "application/x-tgsticker") {
				isTGS = true
			}
			emoji, _ := payload["emoji"].(string)
			if emoji == "" {
				emoji = "😊"
			}
			w := int(asFloat(payload["width"]))
			h := int(asFloat(payload["height"]))
			if w <= 0 || h <= 0 {
				w, h = 512, 512
			}
			doc := &tg.Document{
				ID:            did,
				AccessHash:    g.idMap.AccessHash("doc", did),
				FileReference: []byte("fdb-stk"),
				Date:          int(audit.CreatedAt.Unix()),
				MimeType:      mimeType,
				Size:          int64(asFloat(payload["size_bytes"])),
				DCID:          dcID,
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeImageSize{W: w, H: h},
					&tg.DocumentAttributeSticker{Alt: emoji, Stickerset: &tg.InputStickerSetEmpty{}},
					&tg.DocumentAttributeFilename{FileName: fileName},
				},
			}
			if isTGS && len(defaultStickerVectorThumb) > 0 {
				doc.SetThumbs([]tg.PhotoSizeClass{
					&tg.PhotoPathSize{Type: "j", Bytes: append([]byte(nil), defaultStickerVectorThumb...)},
				})
			}
			msg.Media = &tg.MessageMediaDocument{Document: doc}
			msg.Message = ""
		}

	case models.MsgTypeFile, models.MsgTypeVoice, models.MsgTypeVideoNote:
		if ttlSec > 0 && ttlRead {
			mDoc := &tg.MessageMediaDocument{}
			mDoc.SetTTLSeconds(ttlSec)
			msg.Media = mDoc
		} else if bgid, _ := payload["builtin_gif_id"].(string); bgid != "" {
			if bi, ok := lookupBuiltinGIFByID(bgid); ok {
				mDoc := &tg.MessageMediaDocument{Document: g.buildBuiltinGIFDocument(bi, dcID)}
				if spoiler {
					mDoc.SetSpoiler(true)
				}
				if ttlSec > 0 {
					mDoc.SetTTLSeconds(ttlSec)
				}
				msg.Media = mDoc
			}
		} else if fileIDStr != "" {
			did := g.idMap.FileID(fileIDStr)
			mf, _ := g.getMediaFileCached(ctx, fileIDStr)
			fileName, _ := payload["file_name"].(string)
			if fileName == "" && mf != nil {
				fileName = mf.FileName
			}
			if fileName == "" {
				fileName = "file.bin"
			}
			mimeType, _ := payload["mime_type"].(string)
			if (mimeType == "" || mimeType == "application/octet-stream") && mf != nil && mf.MimeType != "" {
				mimeType = mf.MimeType
			}
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			if effMsgType == models.MsgTypeVoice {
				fileName = "voice.ogg"
				if !strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
					mimeType = "audio/ogg"
				}
			}
			sizeBytes := int64(asFloat(payload["size_bytes"]))
			if mf != nil && mf.SizeBytes > 0 {
				sizeBytes = mf.SizeBytes
			}
			isAnimated, _ := payload["is_animated"].(bool)
			if !isAnimated && mf != nil && strings.EqualFold(mf.Kind, "gif") {
				isAnimated = true
			}
			roundMsg := effMsgType == models.MsgTypeVideoNote && (payloadIsRoundVideoMT(payload) || isRoundVideoMediaFileKindMT(mf))
			w := int(asFloat(payload["width"]))
			h := int(asFloat(payload["height"]))
			if (w <= 0 || h <= 0) && mf != nil && mf.Width > 0 && mf.Height > 0 {
				w, h = mf.Width, mf.Height
			}
			var attrs []tg.DocumentAttributeClass
			if isAnimated && effMsgType != models.MsgTypeVoice && !roundMsg {
				if mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
					mimeType = mf.MimeType
				}
				gw, gh := w, h
				if gw <= 0 || gh <= 0 {
					gw, gh = 320, 240
				}
				dur := asFloat(payload["duration_ms"]) / 1000.0
				if dur <= 0 && mf != nil && mf.DurationMS > 0 {
					dur = float64(mf.DurationMS) / 1000.0
				}
				if dur <= 0 {
					dur = 2
				}
				if strings.HasPrefix(strings.ToLower(mimeType), "video/") {
					if fileName == "" || fileName == "file.bin" || strings.HasSuffix(strings.ToLower(fileName), ".gif") {
						fileName = "animation.mp4"
					}
					attrs = []tg.DocumentAttributeClass{
						&tg.DocumentAttributeFilename{FileName: fileName},
						&tg.DocumentAttributeVideo{
							SupportsStreaming: mf != nil && mf.FastStartReady,
							Duration:          dur,
							W:                 gw,
							H:                 gh,
						},
						&tg.DocumentAttributeAnimated{},
					}
				} else {
					if fileName == "" || fileName == "file.bin" {
						fileName = "animation.gif"
					}
					attrs = []tg.DocumentAttributeClass{
						&tg.DocumentAttributeFilename{FileName: fileName},
						&tg.DocumentAttributeImageSize{W: gw, H: gh},
						&tg.DocumentAttributeAnimated{},
					}
				}
			} else {
				attrs = []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: fileName},
				}
				if effMsgType == models.MsgTypeVoice {
					dur := int(asFloat(payload["duration_ms"]) / 1000)
					if dur <= 0 && mf != nil && mf.DurationMS > 0 {
						dur = (mf.DurationMS + 500) / 1000
					}
					if dur <= 0 {
						dur = 2
					}
					audioAttr := &tg.DocumentAttributeAudio{Voice: true, Duration: dur}
					if wf := packWaveform5BitFromAny(payload["waveform"]); len(wf) > 0 {
						audioAttr.SetWaveform(wf)
					}
					attrs = append(attrs, audioAttr)
				} else if effMsgType == models.MsgTypeVideoNote {
					dur := asFloat(payload["duration_ms"]) / 1000
					if dur <= 0 && mf != nil && mf.DurationMS > 0 {
						dur = float64(mf.DurationMS) / 1000.0
					}
					if dur <= 0 {
						dur = 5
					}
					vw, vh := w, h
					if vw <= 0 || vh <= 0 {
						if roundMsg {
							vw, vh = 384, 384
						} else {
							vw, vh = 640, 360
						}
					}
					attrs = append(attrs, &tg.DocumentAttributeVideo{
						RoundMessage:      roundMsg,
						SupportsStreaming: mf != nil && mf.FastStartReady,
						Duration:          dur,
						W:                 vw,
						H:                 vh,
					})
				} else if effMsgType == models.MsgTypeFile && (payloadIsAudioMusic(payload, mimeType)) {
					dur := int(asFloat(payload["duration_ms"]) / 1000)
					if dur <= 0 && mf != nil && mf.DurationMS > 0 {
						dur = (mf.DurationMS + 500) / 1000
					}
					audioAttr := &tg.DocumentAttributeAudio{Voice: false, Duration: dur}
					if titleStr, _ := payload["audio_title"].(string); strings.TrimSpace(titleStr) != "" {
						audioAttr.SetTitle(strings.TrimSpace(titleStr))
					}
					if perfStr, _ := payload["audio_performer"].(string); strings.TrimSpace(perfStr) != "" {
						audioAttr.SetPerformer(strings.TrimSpace(perfStr))
					}
					attrs = append(attrs, audioAttr)
				} else if w > 0 && h > 0 {
					attrs = append(attrs, &tg.DocumentAttributeImageSize{W: w, H: h})
				}
			}
			docFileRef := g.buildCDNFileReference(fileIDStr, "raw")
			if ttlSec > 0 {
				docFileRef = []byte("fdb-ttl")
			}
			doc := &tg.Document{
				ID:            did,
				AccessHash:    g.idMap.AccessHash("doc", did),
				FileReference: docFileRef,
				Date:          int(audit.CreatedAt.Unix()),
				MimeType:      mimeType,
				Size:          sizeBytes,
				DCID:          dcID,
				Attributes:    attrs,
			}
			if mf != nil {
				if thumbs := g.buildThumbPhotoSizes(mf, w, h); len(thumbs) > 0 {
					doc.SetThumbs(thumbs)
				}
			}
			mDoc := &tg.MessageMediaDocument{
				Document: doc,
			}
			if effMsgType == models.MsgTypeVoice {
				mDoc.SetVoice(true)
			}
			if roundMsg {
				mDoc.SetRound(true)
			}
			if spoiler {
				mDoc.SetSpoiler(true)
			}
			if ttlSec > 0 {
				mDoc.SetTTLSeconds(ttlSec)
				if !msg.Out {
					msg.SetMediaUnread(true)
				}
			}
			msg.Media = mDoc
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
		if p, pErr := g.resolveBoundAuditPoll(ctx, audit, payload); pErr == nil && p != nil {
			tgPoll, tgResults := g.mapPoll(ctx, p, viewerUID)
			msg.Media = &tg.MessageMediaPoll{Poll: *tgPoll, Results: *tgResults}
			msg.Message = p.Description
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

	if msg.Media == nil {
		if structured := g.reconstructGeoOrContactMedia(audit.MessageID, payload); structured != nil {
			msg.Media = structured
			if strings.HasPrefix(msg.Message, "[位置] ") || strings.HasPrefix(msg.Message, "[实时位置] ") || strings.HasPrefix(msg.Message, "[名片] ") {
				msg.Message = ""
			}
		}
	}

	if msg.Media == nil && !audit.IsRecalled && !recalledHidden {
		noWebpage, _ := payload["no_webpage"].(bool)
		hasCandidatePreview := payload["link_preview"] != nil || (audit != nil && strings.TrimSpace(audit.LinkPreviewJSON) != "")
		if !noWebpage && hasCandidatePreview && g.isLinkPreviewAllowedForViewer(ctx, viewerUID) {
			if wpMedia := g.buildMessageMediaWebPageFromAudit(ctx, audit, payload, dcID); wpMedia != nil {
				msg.Media = wpMedia
			}
		}
	}

	return msg, users, chats
}

func (g *Gateway) mapPoll(ctx context.Context, p *models.Poll, viewerUID string) (*tg.Poll, *tg.PollResults) {
	tgPollID := g.idMap.PollID(p.PollID)
	answers := make([]tg.PollAnswerClass, 0, len(p.Options))
	results := make([]tg.PollAnswerVoters, 0, len(p.Options))
	uniqueVoters := map[string]struct{}{}
	viewerChosen := map[int]bool{}
	if p.UserVotes != nil && viewerUID != "" {
		for _, idx := range p.UserVotes[viewerUID] {
			viewerChosen[idx] = true
		}
	}
	viewerVoted := len(viewerChosen) > 0
	for _, opt := range p.Options {
		for _, uid := range opt.VoterUIDs {
			uniqueVoters[uid] = struct{}{}
			if uid == viewerUID {
				viewerVoted = true
				viewerChosen[opt.Index] = true
			}
		}
	}
	isClosed := p.IsClosed || (p.CloseDate != nil && !time.Now().Before(*p.CloseDate))
	hideResults := p.HideResultsUntilClose && !isClosed && p.CreatorUID != viewerUID
	revealQuiz := p.IsQuiz && (viewerVoted || isClosed) && !hideResults
	correctSet := map[int]bool{}
	if len(p.CorrectAnswers) > 0 {
		for _, cIdx := range p.CorrectAnswers {
			correctSet[cIdx] = true
		}
	} else if p.IsQuiz {
		correctSet[p.CorrectOption] = true
	}
	for _, opt := range p.Options {
		optBytes := []byte(strconv.Itoa(opt.Index))
		paText := tg.TextWithEntities{Text: opt.Text}
		if strings.TrimSpace(opt.EntitiesJSON) != "" {
			var rawEnts any
			if json.Unmarshal([]byte(opt.EntitiesJSON), &rawEnts) == nil {
				if ents := decodeMessageEntities(rawEnts); len(ents) > 0 {
					paText.Entities = ents
				}
			}
		}
		pa := &tg.PollAnswer{
			Text:   paText,
			Option: optBytes,
		}
		if opt.AddedBy != "" {
			pa.SetAddedBy(&tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, opt.AddedBy)})
		}
		if opt.AddedAt != nil && !opt.AddedAt.IsZero() {
			pa.SetDate(int(opt.AddedAt.Unix()))
		}
		answers = append(answers, pa)
		if hideResults {
			if viewerChosen[opt.Index] {
				// Preserve viewer's own chosen marker while withholding vote counts (Flags.Has(2) == false).
				results = append(results, tg.PollAnswerVoters{
					Chosen: true,
					Option: optBytes,
				})
			}
		} else {
			chosen := viewerChosen[opt.Index]
			voters := opt.VoteCount
			if len(opt.VoterUIDs) > voters {
				voters = len(opt.VoterUIDs)
			}
			pav := tg.PollAnswerVoters{
				Chosen:  chosen,
				Correct: revealQuiz && correctSet[opt.Index],
				Option:  optBytes,
			}
			pav.SetVoters(voters)
			results = append(results, pav)
		}
	}
	totalVoters := len(uniqueVoters)
	if totalVoters == 0 {
		totalVoters = p.TotalVoters
	}
	var recent []tg.PeerClass
	if !p.IsAnonymous && !hideResults {
		for uid := range uniqueVoters {
			recent = append(recent, &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, uid)})
			if len(recent) >= 3 {
				break
			}
		}
	}
	tgPoll := &tg.Poll{
		ID:                    tgPollID,
		Closed:                isClosed,
		PublicVoters:          !p.IsAnonymous,
		MultipleChoice:        p.AllowMultiple,
		Quiz:                  p.IsQuiz,
		OpenAnswers:           p.OpenAnswers,
		RevotingDisabled:      p.RevotingDisabled,
		ShuffleAnswers:        p.ShuffleAnswers,
		HideResultsUntilClose: p.HideResultsUntilClose,
		Creator:               viewerUID != "" && p.CreatorUID == viewerUID,
		Question:              tg.TextWithEntities{Text: p.Question},
		Answers:               answers,
	}
	if p.ClosePeriod > 0 {
		tgPoll.SetClosePeriod(p.ClosePeriod)
	}
	if p.CloseDate != nil {
		tgPoll.SetCloseDate(int(p.CloseDate.Unix()))
	}
	tgRes := &tg.PollResults{}
	if len(results) > 0 {
		tgRes.SetResults(results)
	}
	if !hideResults {
		tgRes.SetTotalVoters(totalVoters)
		if len(recent) > 0 {
			tgRes.SetRecentVoters(recent)
		}
	}
	if revealQuiz && strings.TrimSpace(p.Solution) != "" {
		tgRes.SetSolution(strings.TrimSpace(p.Solution))
		tgRes.SetSolutionEntities([]tg.MessageEntityClass{})
	}
	return tgPoll, tgRes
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

func (g *Gateway) handleMessagesGetHistory(ctx context.Context, me *models.User, rp *resolvedPeer, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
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

	settings, _ := g.store.GetSettings(ctx)
	excludeRecalled := !g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
	q := models.TGHistoryQuery{
		ChannelID:       rp.ChannelKey,
		ChannelType:     rp.ChannelType,
		OffsetID:        req.OffsetID,
		OffsetDate:      req.OffsetDate,
		AddOffset:       addOffset,
		Limit:           limit,
		MaxID:           req.MaxID,
		MinID:           req.MinID,
		ViewerUID:       me.UID,
		ExcludeRecalled: excludeRecalled,
	}
	rawMsgs, totalCount, err := g.store.ListChannelMessagesByTGID(ctx, q)
	if err != nil {
		// Round 10: NEVER return a fake empty history on transient DB error (which causes clients to wipe local chat!).
		return nil, tgerr.New(500, "INTERNAL")
	}

	// Stale-anchor recovery: if a client restarted and requested an "around" load (-limit < add_offset < 0)
	// using an outdated/deleted OffsetID that yielded an empty slice even though the channel has history,
	// return the latest page instead of locking the chat view blank.
	if len(rawMsgs) == 0 && totalCount > 0 && req.OffsetID > 0 && addOffset < 0 && -addOffset < limit && req.MinID == 0 && req.MaxID == 0 {
		if latest, latestTotal, lErr := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
			ChannelID:       rp.ChannelKey,
			ChannelType:     rp.ChannelType,
			Limit:           limit,
			ViewerUID:       me.UID,
			ExcludeRecalled: excludeRecalled,
		}); lErr == nil {
			rawMsgs = latest
			totalCount = latestTotal
		}
	}

	if req.Hash != 0 {
		var acc uint64
		for i := range rawMsgs {
			tid := rawMsgs[i].TGMsgID
			if tid <= 0 {
				tid = g.idMap.MsgID(rawMsgs[i].MessageID)
			}
			acc = combineInt64Hash(acc, uint64(uint32(tid)))
		}
		if int64(acc) == req.Hash {
			return &tg.MessagesMessagesNotModified{Count: totalCount}, nil
		}
	}

	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	out := make([]tg.MessageClass, 0, len(rawMsgs))
	bc := g.newAuditMessageBatchCtx(ctx, me.UID)
	for i := range rawMsgs {
		m, us, cs := g.mapAuditMessageClassWithBatch(ctx, &rawMsgs[i], me.UID, bc)
		collectUsersAndChats(userMap, chatMap, us, cs)
		g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
		out = append(out, m)
	}

	offsetIDOffset := 0
	if len(rawMsgs) > 0 && (req.OffsetID > 0 || addOffset != 0) {
		firstTGID := rawMsgs[0].TGMsgID
		if firstTGID <= 0 {
			firstTGID = g.idMap.MsgID(rawMsgs[0].MessageID)
		}
		if firstTGID > 0 {
			if _, newerTotal, nErr := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
				ChannelID:       rp.ChannelKey,
				ChannelType:     rp.ChannelType,
				MinID:           firstTGID,
				Limit:           1,
				ViewerUID:       me.UID,
				ExcludeRecalled: excludeRecalled,
			}); nErr == nil && newerTotal >= 0 {
				offsetIDOffset = newerTotal
			}
		}
	} else if addOffset > 0 {
		offsetIDOffset = addOffset
	}

	if rp.ChannelType == models.ChannelTypeGroup {
		if grp, err := g.store.GetGroup(ctx, rp.TargetID); err == nil && grp != nil {
			ch := g.mapChannel(ctx, grp, me.UID)
			chatMap[ch.ID] = ch
		}
		chRes := &tg.MessagesChannelMessages{
			Pts:      g.currentChannelPts(rp.ChannelKey),
			Count:    totalCount,
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
		if req.OffsetID > 0 || addOffset != 0 {
			chRes.SetOffsetIDOffset(offsetIDOffset)
		}
		return chRes, nil
	}
	if len(out) < totalCount || req.OffsetID > 0 || addOffset > 0 {
		sliceRes := &tg.MessagesMessagesSlice{
			Count:    totalCount,
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
		if req.OffsetID > 0 || addOffset != 0 {
			sliceRes.SetOffsetIDOffset(offsetIDOffset)
		}
		return sliceRes, nil
	}
	return &tg.MessagesMessages{
		Messages: out,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}, nil
}

// firstNonEmptyString returns the first non-empty string value among vals (preserving original text without trimming internal whitespace).
func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// signBridgedMediaURL signs a media file URL onto the configured CDN for MTProto -> WebSocket bridged payloads.
func (g *Gateway) signBridgedMediaURL(fileID, variant string) string {
	if g != nil && g.apiSrv != nil {
		return g.apiSrv.SignMediaURL(fileID, variant)
	}
	if variant != "" {
		return "/api/v1/media/" + fileID + "/" + variant
	}
	return "/api/v1/media/" + fileID
}

// ProbeTextParity verifies P0-2: REST-format audit messages storing text under payload["content"]
// map cleanly to non-empty tg.Message.Message for native MTProto clients.
func (g *Gateway) ProbeTextParity(ctx context.Context) (bool, string) {
	if g == nil || g.store == nil || g.idMap == nil {
		return false, "mtproto gateway unavailable"
	}
	sample := &models.AuditMessage{
		MessageID:   "probe-text-parity-" + uuid.NewString(),
		FromUID:     "u-probe-a",
		ChannelID:   "p:u-probe-a:u-probe-b",
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"content":"Round12跨端文字对齐探针"}`,
		CreatedAt:   time.Now().UTC(),
	}
	mapped, _, _ := g.mapAuditMessage(ctx, sample, "u-probe-b")
	if mapped == nil || mapped.Message != "Round12跨端文字对齐探针" {
		got := ""
		if mapped != nil {
			got = mapped.Message
		}
		return false, fmt.Sprintf("mapAuditMessage dropped REST content field (got=%q)", got)
	}
	return true, "REST content -> MTProto Message.Message parity verified"
}

func (g *Gateway) handleEditScheduledMessage(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	goMsgID string,
	req *tg.MessagesEditMessageRequest,
) (*tg.Updates, bool, error) {
	if !g.isFeatureAllowed(ctx, me, "allow_scheduled_messages") {
		return nil, true, tgerr.New(403, "SCHEDULE_DISABLED_BY_ADMIN")
	}
	if !g.isFeatureAllowed(ctx, me, "allow_message_edit") {
		return nil, true, tgerr.New(403, "MESSAGE_EDIT_DISABLED_BY_ADMIN")
	}
	if me.IsMuted(time.Now()) {
		return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	if rp.ChannelType == models.ChannelTypeGroup {
		if err := g.checkGroupEditAllowed(ctx, me, rp.TargetID); err != nil {
			return nil, true, err
		}
	}
	sm, err := g.store.GetScheduledMessage(ctx, goMsgID)
	if err != nil || sm == nil || sm.OwnerUID != me.UID || sm.Status != "pending" ||
		sm.ChannelID != rp.TargetID || sm.ChannelType != rp.ChannelType {
		return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(sm.PayloadJSON), &payload); err != nil || payload == nil {
		payload = map[string]any{"type": models.MsgTypeText, "text": sm.PayloadJSON}
	}
	effectiveText, _ := payload["text"].(string)
	if req.Flags.Has(11) {
		effectiveText = req.Message
	}
	var effectiveEntities []tg.MessageEntityClass
	if req.Flags.Has(3) {
		effectiveEntities = req.Entities
	}
	effEntitiesForCheck := effectiveEntities
	if !req.Flags.Has(3) && !req.Flags.Has(11) {
		effEntitiesForCheck = decodeMessageEntities(payload["entities"])
	}
	nowISO := time.Now().UTC().Format(time.RFC3339)

	mediaReplaced := false
	if mediaIn, hasMediaReq := req.GetMedia(); hasMediaReq {
		switch mediaIn.(type) {
		case *tg.InputMediaUploadedPhoto, *tg.InputMediaPhoto, *tg.InputMediaUploadedDocument, *tg.InputMediaDocument:
			hasLink := messageHasLinkOrTextURL(effectiveText, effEntitiesForCheck)
			if hasLink {
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "", true); err != nil {
					return nil, true, err
				}
			}
			if err := g.checkInputMediaPreCommitGroup(ctx, me, rp, mediaIn); err != nil {
				return nil, true, err
			}
			newMsgType, newMP, mErr := g.buildMediaPayloadFromInput(ctx, me, rp, sm.ID, effectiveText, mediaIn, nowISO)
			if mErr != nil {
				return nil, true, mErr
			}
			if newMP == nil {
				return nil, true, tgerr.New(400, "MEDIA_EDIT_INVALID")
			}
			if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, mediaKindFromMsgType(newMsgType, newMP), hasLink); err != nil {
				return nil, true, err
			}
			if err := g.checkPostBuildThumbGroupGuard(ctx, me, rp, newMsgType, newMP); err != nil {
				return nil, true, err
			}
			for _, k := range []string{"grouped_id", "reply_to_msg_id", "reply_to_tg_msg_id", "reply_to_top_id", "topic_id", "silent", "effect_id"} {
				if v, ok := payload[k]; ok {
					newMP[k] = v
				}
			}
			newMP["type"] = newMsgType
			payload = newMP
			g.consumeDirectUploadMediaFromInputMedia(me.UID, mediaIn)
			mediaReplaced = true
		default:
			return nil, true, tgerr.New(400, "MEDIA_EDIT_INVALID")
		}
	}
	msgType := int(asFloat(payload["type"]))
	if msgType <= 0 {
		msgType = models.MsgTypeText
	}
	if !mediaReplaced && rp.ChannelType == models.ChannelTypeGroup && (req.Flags.Has(11) || req.Flags.Has(3)) {
		hasLink := messageHasLinkOrTextURL(effectiveText, effEntitiesForCheck)
		editKind := ""
		if msgType == models.MsgTypeText && payload["media_kind"] == nil {
			editKind = "text"
		}
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, editKind, hasLink); err != nil {
			return nil, true, err
		}
	}
	hasMedia := mediaReplaced || msgType != models.MsgTypeText || payload["media_kind"] != nil
	if err := validateMTProtoMessageAndEntities(effectiveText, hasMedia, effectiveEntities); err != nil {
		return nil, true, err
	}
	if req.Flags.Has(11) {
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

	var newSendAt *time.Time
	if sd, ok := req.GetScheduleDate(); ok && sd > 0 {
		t := time.Unix(int64(sd), 0)
		newSendAt = &t
	}
	var repeatPtr *int
	if repSec, hasRep := req.GetScheduleRepeatPeriod(); hasRep {
		if repSec > 0 {
			if !g.isFeatureAllowed(ctx, me, "allow_repeat_scheduled") {
				return nil, true, tgerr.New(403, "REPEAT_SCHEDULE_DISABLED_BY_ADMIN")
			}
			if !models.IsAllowedRepeatPeriod(repSec) {
				return nil, true, tgerr.New(400, "SCHEDULE_REPEAT_PERIOD_INVALID")
			}
		} else if repSec < 0 {
			repSec = 0
		}
		repeatPtr = &repSec
	}
	newBytes, _ := json.Marshal(payload)
	updatedSM, uErr := g.store.UpdateScheduledMessageOptions(ctx, sm.ID, me.UID, string(newBytes), newSendAt, repeatPtr, nil)
	if uErr != nil || updatedSM == nil {
		return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	if mediaReplaced {
		g.markTTLMediaPayloadFilesForScheduled(ctx, updatedSM.ID, me.UID, payload)
	}
	tgMsg, us, cs := g.mapScheduledMessage(ctx, updatedSM, me, rp)
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewScheduledMessage{Message: tgMsg}},
		Users:   us,
		Chats:   cs,
		Date:    int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) postFilterSearchMessages(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	candidates []models.AuditMessage,
	filter tg.MessagesFilterClass,
	savedPeerIn tg.InputPeerClass,
	hasSavedPeer bool,
	savedReactionsIn []tg.ReactionClass,
	topMsgID int,
	hasTopMsg bool,
	limit int,
) ([]models.AuditMessage, int) {
	var savedPeerKey string
	if hasSavedPeer && savedPeerIn != nil && rp != nil && rp.ChannelType == models.ChannelTypePerson && rp.TargetID == me.UID {
		switch savedPeerIn.(type) {
		case *tg.InputPeerSelf, *tg.InputPeerEmpty:
			savedPeerKey = "u:" + me.UID
		default:
			if sp, err := g.resolveInputPeer(ctx, me, savedPeerIn); err == nil && sp != nil {
				if sp.ChannelType == models.ChannelTypeGroup {
					savedPeerKey = "c:" + sp.TargetID
				} else if sp.TargetID != "" {
					savedPeerKey = "u:" + sp.TargetID
				}
			}
		}
	}

	var requiredReactionKeys []string
	for _, rx := range savedReactionsIn {
		if rk, ok := encodeReactionKey(rx); ok && rk != "" {
			requiredReactionKeys = append(requiredReactionKeys, rk)
		}
	}
	var reactionsByMsg map[string]map[string][]string
	if len(requiredReactionKeys) > 0 && len(candidates) > 0 && g.store != nil {
		ids := make([]string, 0, len(candidates))
		for i := range candidates {
			ids = append(ids, candidates[i].MessageID)
		}
		reactionsByMsg, _ = g.store.GetReactionsForMessages(ctx, ids)
	}

	var topAliasSet map[string]bool
	if hasTopMsg && topMsgID > 0 {
		topAliasSet = map[string]bool{}
		if rp != nil && rp.ChannelType == models.ChannelTypeGroup {
			tid, aliases, _, _ := g.resolveTopicByTopMsgID(ctx, rp.TargetID, topMsgID)
			if tid != "" {
				topAliasSet[tid] = true
			}
			for _, a := range aliases {
				if a != "" {
					topAliasSet[a] = true
				}
			}
		}
		if goTop := g.idMap.ResolveGoMsgID(topMsgID); goTop != "" {
			topAliasSet[goTop] = true
		}
	}

	meTGID := g.idMap.UserID(ctx, g.store, me.UID)
	out := make([]models.AuditMessage, 0, len(candidates))
	for i := range candidates {
		m := candidates[i]
		if !matchSearchFilterForUser(m, filter, me, meTGID) {
			continue
		}
		if savedPeerKey != "" && savedMessagePeerKey(m.PayloadJSON, me.UID) != savedPeerKey {
			continue
		}
		if len(requiredReactionKeys) > 0 {
			rm := reactionsByMsg[m.MessageID]
			matchedAll := true
			for _, rk := range requiredReactionKeys {
				foundUser := false
				for _, uid := range rm[rk] {
					if uid == me.UID {
						foundUser = true
						break
					}
				}
				if !foundUser {
					matchedAll = false
					break
				}
			}
			if !matchedAll {
				continue
			}
		}
		if hasTopMsg && topMsgID > 0 {
			topicMatch := false
			if t := strings.TrimSpace(m.TopicID); t != "" && topAliasSet[t] {
				topicMatch = true
			}
			if !topicMatch {
				var pm map[string]any
				if json.Unmarshal([]byte(m.PayloadJSON), &pm) == nil && pm != nil {
					if pt, _ := pm["topic_id"].(string); strings.TrimSpace(pt) != "" && topAliasSet[strings.TrimSpace(pt)] {
						topicMatch = true
					} else if int(asFloat(pm["reply_to_top_id"])) == topMsgID {
						topicMatch = true
					}
				}
			}
			if !topicMatch {
				continue
			}
		}
		out = append(out, m)
	}
	total := len(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, total
}

func (g *Gateway) filterUnreadThreadMessages(
	ctx context.Context,
	rp *resolvedPeer,
	list []models.AuditMessage,
	topID int,
	hasTop bool,
	savedPeer tg.InputPeerClass,
	hasSaved bool,
	offsetID, maxID, minID int,
	me *models.User,
) []models.AuditMessage {
	var topAliasSet map[string]bool
	if hasTop && topID > 0 {
		topAliasSet = map[string]bool{}
		if rp != nil && rp.ChannelType == models.ChannelTypeGroup {
			tid, aliases, _, _ := g.resolveTopicByTopMsgID(ctx, rp.TargetID, topID)
			if tid != "" {
				topAliasSet[tid] = true
			}
			for _, a := range aliases {
				if a != "" {
					topAliasSet[a] = true
				}
			}
		}
		if goTop := g.idMap.ResolveGoMsgID(topID); goTop != "" {
			topAliasSet[goTop] = true
		}
	}
	var savedPeerKey string
	if hasSaved && savedPeer != nil && me != nil {
		if sp, err := g.resolveInputPeer(ctx, me, savedPeer); err == nil && sp != nil {
			if sp.ChannelType == models.ChannelTypeGroup {
				savedPeerKey = "c:" + sp.TargetID
			} else if sp.TargetID != "" {
				savedPeerKey = "u:" + sp.TargetID
			}
		}
	}
	out := make([]models.AuditMessage, 0, len(list))
	for i := range list {
		m := list[i]
		tgID := m.TGMsgID
		if tgID <= 0 {
			tgID = g.idMap.MsgID(m.MessageID)
		}
		if offsetID > 0 && tgID >= offsetID {
			continue
		}
		if maxID > 0 && tgID >= maxID {
			continue
		}
		if minID > 0 && tgID <= minID {
			continue
		}
		if savedPeerKey != "" && me != nil && savedMessagePeerKey(m.PayloadJSON, me.UID) != savedPeerKey {
			continue
		}
		if hasTop && topID > 0 {
			if t := strings.TrimSpace(m.TopicID); t == "" || !topAliasSet[t] {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// resolveValidLinkedDiscussionGroup resolves the bidirectionally linked peer group/channel
// for grp (broadcast channel <-> non-channel discussion group) and enforces viewer ban checks
// when viewerUID is non-empty. Returns nil for unlinked, self-linked, same-kind, unidirectional,
// missing, or banned cases.
func (g *Gateway) resolveValidLinkedDiscussionGroup(ctx context.Context, grp *models.Group, viewerUID, viewerRole string) *models.Group {
	if g == nil || g.store == nil || grp == nil {
		return nil
	}
	linkedID := strings.TrimSpace(grp.LinkedDiscussionGroupID)
	if linkedID == "" || linkedID == grp.GroupID {
		return nil
	}
	linkedGrp, err := g.store.GetGroup(ctx, linkedID)
	if err != nil || linkedGrp == nil {
		return nil
	}
	if (grp.Kind == models.GroupKindChannel) == (linkedGrp.Kind == models.GroupKindChannel) {
		return nil
	}
	if strings.TrimSpace(linkedGrp.LinkedDiscussionGroupID) != grp.GroupID {
		return nil
	}
	if viewerUID != "" && !models.IsAdminRole(viewerRole) {
		if g.store.IsGroupBanned(ctx, linkedGrp.GroupID, viewerUID) || g.store.IsGroupBanned(ctx, grp.GroupID, viewerUID) {
			return nil
		}
	}
	return linkedGrp
}

func (g *Gateway) computeChannelPostRepliesMeta(
	ctx context.Context,
	viewerUID string,
	broadcastGrp *models.Group,
	discGrp *models.Group,
	postAudit *models.AuditMessage,
) (replyCount int, maxReplyID int, recentRepliers []tg.PeerClass, users []tg.UserClass) {
	if postAudit == nil || discGrp == nil {
		return 0, 0, nil, nil
	}
	postTGID := g.idMap.MsgID(postAudit.MessageID)
	seenGoIDs := map[string]bool{}
	seenRepliers := map[string]bool{}
	userMap := map[int64]*tg.User{}
	addReplier := func(uid string) {
		if uid == "" || seenRepliers[uid] || len(recentRepliers) >= 3 {
			return
		}
		seenRepliers[uid] = true
		tgUID := g.idMap.UserID(ctx, g.store, uid)
		if u, uErr := g.store.GetUserByUID(ctx, uid); uErr == nil && u != nil {
			tu := g.mapUser(ctx, u, viewerUID, uid == viewerUID)
			userMap[tu.ID] = tu
			tgUID = tu.ID
		}
		recentRepliers = append(recentRepliers, &tg.PeerUser{UserID: tgUID})
	}

	aliases := []string{postAudit.MessageID, "post:" + postAudit.MessageID, "top_" + strconv.Itoa(postTGID)}
	discMsgs, _, _ := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
		ChannelID:       discGrp.GroupID,
		ChannelType:     models.ChannelTypeGroup,
		Limit:           200,
		TopicID:         postAudit.MessageID,
		TopicAliases:    aliases,
		ViewerUID:       viewerUID,
		ExcludeRecalled: true,
	})
	for i := range discMsgs {
		seenGoIDs[discMsgs[i].MessageID] = true
		replyCount++
		mid := discMsgs[i].TGMsgID
		if mid <= 0 {
			mid = g.idMap.MsgID(discMsgs[i].MessageID)
		}
		if mid > maxReplyID {
			maxReplyID = mid
		}
		addReplier(discMsgs[i].FromUID)
	}
	if comments, err := g.store.ListChannelComments(ctx, postAudit.MessageID, 200); err == nil {
		for _, c := range comments {
			if c.CommentID != "" {
				if seenGoIDs[c.CommentID] {
					continue
				}
				if cmAudit, aErr := g.store.GetAuditMessage(ctx, c.CommentID); aErr == nil && cmAudit != nil && cmAudit.IsRecalled {
					continue
				}
			}
			replyCount++
			cid := g.idMap.MsgID("comment:" + c.CommentID)
			if cid > maxReplyID {
				maxReplyID = cid
			}
			addReplier(c.FromUID)
		}
	}
	if postAudit.CommentCount > replyCount {
		replyCount = postAudit.CommentCount
	}
	return replyCount, maxReplyID, recentRepliers, mapValuesUsers(userMap)
}

func (g *Gateway) maybeSyncChannelCommentFromReply(ctx context.Context, me *models.User, rp *resolvedPeer, msgID string, payload map[string]any) {
	if g.store == nil || me == nil || rp == nil || rp.ChannelType != models.ChannelTypeGroup {
		return
	}
	postID, _ := payload["channel_comment_post_id"].(string)
	chID, _ := payload["channel_comment_channel_id"].(string)
	if postID == "" || chID == "" {
		return
	}
	discGrp, gErr := g.store.GetGroup(ctx, rp.TargetID)
	if gErr != nil || discGrp == nil {
		return
	}
	bGrp := g.resolveValidLinkedDiscussionGroup(ctx, discGrp, me.UID, me.Role)
	if bGrp == nil || bGrp.Kind != models.GroupKindChannel || bGrp.GroupID != chID {
		return
	}
	text, _ := payload["text"].(string)
	fromName := me.Nickname
	if fromName == "" {
		fromName = me.Username
	}
	_ = g.store.AddChannelComment(ctx, &models.ChannelComment{
		CommentID: msgID,
		ChannelID: chID,
		PostMsgID: postID,
		FromUID:   me.UID,
		FromName:  fromName,
		Text:      text,
		CreatedAt: time.Now(),
	})
}

func validateGeoCoords(lat, lng float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lng) || math.IsInf(lng, 0) ||
		lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return tgerr.New(400, "GEO_POINT_INVALID")
	}
	return nil
}

func (g *Gateway) resolveOSSMediaFileIDFromURL(ctx context.Context, rawURL string) string {
	if g.store == nil {
		return ""
	}
	u := strings.TrimSpace(rawURL)
	idx := strings.Index(u, "/oss-media/")
	if idx < 0 {
		return ""
	}
	rest := u[idx+len("/oss-media/"):]
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	key := strings.TrimPrefix(strings.TrimSpace(rest), "/")
	if key == "" {
		return ""
	}
	if mf, err := g.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
		return mf.FileID
	}
	return ""
}

func isMTProtoTTLMediaDisallowedForSender(mf *models.MediaFile, senderUID string) bool {
	if mf == nil {
		return false
	}
	senderUID = strings.TrimSpace(senderUID)
	if senderUID == "" || mf.UploaderUID != senderUID {
		return true
	}
	if isPublicMTProtoMediaKind(mf.Kind) || strings.EqualFold(mf.Kind, "avatar") || strings.EqualFold(mf.Kind, "story") {
		return true
	}
	return false
}

func (g *Gateway) markTTLMediaPayloadFiles(ctx context.Context, ownerUID string, payload map[string]any) {
	g.markTTLMediaPayloadFilesWithValue(ctx, ownerUID, ownerUID, payload)
}

func (g *Gateway) markTTLMediaPayloadFilesForScheduled(ctx context.Context, smID, ownerUID string, payload map[string]any) {
	smID = strings.TrimSpace(smID)
	ownerUID = strings.TrimSpace(ownerUID)
	if smID == "" || ownerUID == "" {
		return
	}
	g.markTTLMediaPayloadFilesWithValue(ctx, ownerUID, "sched:"+smID+":"+ownerUID, payload)
}

func (g *Gateway) extractAllMediaFileIDsFromPayload(ctx context.Context, payload map[string]any) []string {
	if g.store == nil || payload == nil {
		return nil
	}
	seen := make(map[string]struct{}, 8)
	out := make([]string, 0, 8)
	addID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	extractMap := func(m map[string]any) {
		if m == nil {
			return
		}
		for _, k := range []string{"file_id", "media_file_id", "thumb_file_id", "video_file_id"} {
			if id, _ := m[k].(string); strings.TrimSpace(id) != "" {
				addID(id)
			}
		}
		for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url"} {
			if uStr, _ := m[k].(string); strings.TrimSpace(uStr) != "" {
				if id := extractMediaFileIDFromURL(strings.TrimSpace(uStr)); id != "" {
					addID(id)
				} else if id := g.resolveOSSMediaFileIDFromURL(ctx, uStr); id != "" {
					addID(id)
				}
			}
		}
	}
	extractMap(payload)
	for _, arrKey := range []string{"items", "media", "attachments"} {
		switch typed := payload[arrKey].(type) {
		case []any:
			for _, elem := range typed {
				if em, ok := elem.(map[string]any); ok {
					extractMap(em)
				}
			}
		case map[string]any:
			extractMap(typed)
		}
	}
	return out
}

func scrubMTProtoPayloadMediaFields(payload map[string]any) {
	if payload == nil {
		return
	}
	scrubKeys := []string{
		"url", "thumb_url", "file_id", "thumb_path", "media_url", "preview_url",
		"poster_url", "thumb_file_id", "video_file_id", "display_url",
		"media_file_id", "thumb_data_uri", "transcription",
	}
	scrubOne := func(m map[string]any) {
		if m == nil {
			return
		}
		for _, k := range scrubKeys {
			delete(m, k)
		}
	}
	scrubOne(payload)
	for _, arrKey := range []string{"items", "media", "attachments"} {
		switch typed := payload[arrKey].(type) {
		case []any:
			for _, elem := range typed {
				if em, ok := elem.(map[string]any); ok {
					scrubOne(em)
				}
			}
		case map[string]any:
			scrubOne(typed)
		}
	}
}

func (g *Gateway) markTTLMediaPayloadFilesWithValue(ctx context.Context, expectedSenderUID, kvVal string, payload map[string]any) {
	kvVal = strings.TrimSpace(kvVal)
	expectedSenderUID = strings.TrimSpace(expectedSenderUID)
	if g.store == nil || payload == nil || kvVal == "" {
		return
	}
	if int(asFloat(payload["ttl_seconds"])) <= 0 && int(asFloat(payload["media_ttl"])) <= 0 {
		return
	}
	for _, id := range g.extractAllMediaFileIDsFromPayload(ctx, payload) {
		if mf, mErr := g.store.GetMediaFile(ctx, id); mErr == nil && mf != nil && isMTProtoTTLMediaDisallowedForSender(mf, expectedSenderUID) {
			continue
		}
		_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+id, kvVal)
	}
}

func (g *Gateway) burnTTLMediaIfApplicable(ctx context.Context, audit *models.AuditMessage) (bool, []string, error) {
	if audit == nil || g.store == nil {
		return false, nil, nil
	}
	var pm map[string]any
	if json.Unmarshal([]byte(audit.PayloadJSON), &pm) != nil || pm == nil {
		return false, nil, nil
	}
	ttl := int(asFloat(pm["ttl_seconds"]))
	if ttl <= 0 {
		ttl = int(asFloat(pm["media_ttl"]))
	}
	if ttl <= 0 {
		return false, nil, nil
	}
	fileIDs := g.extractAllMediaFileIDsFromPayload(ctx, pm)
	burnedIDs := make([]string, 0, len(fileIDs))
	for _, fid := range fileIDs {
		if mf, mErr := g.store.GetMediaFile(ctx, fid); mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
			return false, nil, mErr
		} else if mf != nil && isMTProtoTTLMediaDisallowedForSender(mf, audit.FromUID) {
			continue
		}
		if bErr := g.store.MarkTTLMediaBurned(ctx, fid, audit.MessageID); bErr != nil {
			return false, nil, bErr
		}
		burnedIDs = append(burnedIDs, fid)
	}
	scrubMTProtoPayloadMediaFields(pm)
	pm["ttl_read"] = true
	b, mErr := json.Marshal(pm)
	if mErr != nil {
		return false, nil, mErr
	}
	if uErr := g.store.UpdateAuditMessagePayload(ctx, audit.MessageID, string(b)); uErr != nil {
		return false, nil, uErr
	}
	audit.PayloadJSON = string(b)
	return true, burnedIDs, nil
}

func (g *Gateway) broadcastContentsReadWS(ctx context.Context, audit *models.AuditMessage, tgMsgID int, readerUID string, burned bool) {
	if g.hub == nil || audit == nil {
		return
	}
	raw, err := json.Marshal(map[string]any{
		"message_id":   audit.MessageID,
		"tg_msg_id":    tgMsgID,
		"channel_id":   audit.ChannelID,
		"channel_type": audit.ChannelType,
		"reader_uid":   readerUID,
		"burned":       burned,
		"origin":       "mtproto",
	})
	if err != nil {
		return
	}
	seen := make(map[string]struct{}, 4)
	targets := make([]string, 0, 4)
	addTarget := func(uid string) {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			return
		}
		if _, dup := seen[uid]; dup {
			return
		}
		seen[uid] = struct{}{}
		targets = append(targets, uid)
	}
	addTarget(readerUID)
	addTarget(audit.FromUID)
	if burned && audit.ChannelType == models.ChannelTypeGroup && g.store != nil {
		if memberUIDs, mErr := g.store.ListGroupMemberUIDs(ctx, audit.ChannelID); mErr == nil {
			for _, mUID := range memberUIDs {
				addTarget(mUID)
			}
		}
	}
	if len(targets) == 0 {
		return
	}
	g.hub.PushToUIDs(targets, wshub.Event{
		Type:        "message.contents_read",
		ChannelID:   audit.ChannelID,
		ChannelType: audit.ChannelType,
		FromUID:     readerUID,
		Payload:     raw,
		Timestamp:   time.Now().UnixMilli(),
	})
}

func (g *Gateway) cloneTodoListForNewMessage(
	ctx context.Context,
	me *models.User,
	targetChannelID string,
	targetChannelType uint8,
	srcMsgID string,
	newMsgID string,
	payload map[string]any,
	resetCompletions bool,
) error {
	if g.store == nil || me == nil || strings.TrimSpace(newMsgID) == "" {
		return nil
	}
	var srcTodo *models.TodoList
	if id := strings.TrimSpace(srcMsgID); id != "" {
		if t, err := g.store.GetTodoList(ctx, id); err == nil && t != nil {
			srcTodo = t
		}
	}
	if srcTodo == nil && payload != nil {
		if tm, ok := payload["todo"].(map[string]any); ok && tm != nil {
			if oldID := strings.TrimSpace(firstNonEmptyString(tm["message_id"])); oldID != "" && oldID != srcMsgID {
				if t, err := g.store.GetTodoList(ctx, oldID); err == nil && t != nil {
					srcTodo = t
				}
			}
			if srcTodo == nil {
				if rawBytes, err := json.Marshal(tm); err == nil {
					var parsed models.TodoList
					if uErr := json.Unmarshal(rawBytes, &parsed); uErr == nil && (len(parsed.Items) > 0 || strings.TrimSpace(parsed.Title) != "") {
						srcTodo = &parsed
					}
				}
			}
		}
	}
	if srcTodo == nil || len(srcTodo.Items) == 0 {
		return nil
	}
	clonedItems := make([]models.TodoItem, 0, len(srcTodo.Items))
	for i, it := range srcTodo.Items {
		itemID := it.ItemID
		if itemID <= 0 {
			itemID = i + 1
		}
		cp := models.TodoItem{
			ItemID:    itemID,
			Title:     it.Title,
			SortOrder: i,
		}
		if !resetCompletions {
			cp.CompletedBy = it.CompletedBy
			if it.CompletedAt != nil {
				ts := *it.CompletedAt
				cp.CompletedAt = &ts
			}
		}
		clonedItems = append(clonedItems, cp)
	}
	cloned := &models.TodoList{
		MessageID:         newMsgID,
		ChannelID:         targetChannelID,
		ChannelType:       targetChannelType,
		CreatorUID:        me.UID,
		Title:             srcTodo.Title,
		OthersCanAppend:   srcTodo.OthersCanAppend,
		OthersCanComplete: srcTodo.OthersCanComplete,
		Items:             clonedItems,
		CreatedAt:         time.Now(),
	}
	if err := g.store.CreateTodoList(ctx, cloned); err != nil {
		return tgerr.New(500, "TODO_CREATE_FAILED")
	}
	if payload != nil {
		payload["todo"] = cloned
		if strings.TrimSpace(firstNonEmptyString(payload["text"])) == "" && strings.TrimSpace(cloned.Title) != "" {
			payload["text"] = "📋 " + cloned.Title
		}
	}
	return nil
}

func mtprotoPollCanonicalChannelID(p *models.Poll) string {
	if p == nil {
		return ""
	}
	chID := strings.TrimSpace(p.ChannelID)
	if chID == "" {
		return ""
	}
	if p.ChannelType == models.ChannelTypePerson && !strings.HasPrefix(chID, "p:") {
		if strings.TrimSpace(p.CreatorUID) != "" {
			return auditChannelKey(p.CreatorUID, chID, models.ChannelTypePerson)
		}
		return ""
	}
	return chID
}

func extractPollIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	topID := strings.TrimSpace(firstNonEmptyString(payload["poll_id"]))
	nestedID := ""
	if pollMap, ok := payload["poll"].(map[string]any); ok && pollMap != nil {
		nestedID = strings.TrimSpace(firstNonEmptyString(pollMap["poll_id"]))
	} else if pollStruct, ok := payload["poll"].(*models.Poll); ok && pollStruct != nil {
		nestedID = strings.TrimSpace(pollStruct.PollID)
	}
	if topID != "" && nestedID != "" && topID != nestedID {
		return ""
	}
	if nestedID != "" {
		return nestedID
	}
	return topID
}

// pollBoundToAudit verifies strict 1:1 binding between a DB Poll row and its owning AuditMessage
// across message_id, canonical channel_id, and channel_type.
func pollBoundToAudit(p *models.Poll, audit *models.AuditMessage) bool {
	if p == nil || audit == nil {
		return false
	}
	pollMsgID := strings.TrimSpace(p.MessageID)
	auditMsgID := strings.TrimSpace(audit.MessageID)
	if pollMsgID == "" || auditMsgID == "" || pollMsgID != auditMsgID {
		return false
	}
	pollCanonCh := mtprotoPollCanonicalChannelID(p)
	auditCh := strings.TrimSpace(audit.ChannelID)
	if pollCanonCh == "" || auditCh == "" || pollCanonCh != auditCh {
		return false
	}
	return p.ChannelType == audit.ChannelType
}

// resolveBoundAuditPoll extracts poll_id from audit/payload, loads the DB poll, and rejects
// any poll that does not strictly match pollBoundToAudit(p, audit).
func (g *Gateway) resolveBoundAuditPoll(ctx context.Context, audit *models.AuditMessage, payload map[string]any) (*models.Poll, error) {
	if g == nil || g.store == nil || audit == nil {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	if payload == nil {
		_ = json.Unmarshal([]byte(audit.PayloadJSON), &payload)
	}
	pid := extractPollIDFromPayload(payload)
	if pid == "" {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	p, err := g.store.GetPoll(ctx, pid)
	if err != nil || p == nil || !pollBoundToAudit(p, audit) {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	return p, nil
}

func mtprotoPersonChannelPeerUID(canonChID, selfUID string) string {
	if !strings.HasPrefix(canonChID, "p:") {
		return ""
	}
	parts := strings.Split(canonChID, ":")
	if len(parts) != 3 {
		return ""
	}
	if parts[1] == selfUID {
		return parts[2]
	}
	if parts[2] == selfUID {
		return parts[1]
	}
	return ""
}

func isInputMediaPollClosed(mediaIn tg.InputMediaClass) bool {
	imp, ok := mediaIn.(*tg.InputMediaPoll)
	return ok && imp != nil && imp.Poll.Closed
}

func (g *Gateway) resolveAndAuthorizeScheduledPoll(
	ctx context.Context,
	me *models.User,
	targetChannelKey string,
	targetChannelType uint8,
	payload map[string]any,
) (*models.Poll, error) {
	return g.resolveAndAuthorizeScheduledPollEx(ctx, me, nil, targetChannelKey, targetChannelType, payload, true)
}

func (g *Gateway) resolveAndAuthorizeScheduledPollForPreview(
	ctx context.Context,
	me *models.User,
	sm *models.ScheduledMessage,
	targetChannelKey string,
	targetChannelType uint8,
	payload map[string]any,
) (*models.Poll, error) {
	return g.resolveAndAuthorizeScheduledPollEx(ctx, me, sm, targetChannelKey, targetChannelType, payload, false)
}

func (g *Gateway) resolveAndAuthorizeScheduledPollEx(
	ctx context.Context,
	me *models.User,
	sm *models.ScheduledMessage,
	targetChannelKey string,
	targetChannelType uint8,
	payload map[string]any,
	enforcePollExtensions bool,
) (*models.Poll, error) {
	if g.store == nil || me == nil || payload == nil {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	targetCanonChID := strings.TrimSpace(targetChannelKey)
	if targetChannelType == models.ChannelTypePerson && targetCanonChID != "" && !strings.HasPrefix(targetCanonChID, "p:") {
		targetCanonChID = auditChannelKey(me.UID, targetCanonChID, models.ChannelTypePerson)
	}
	topPollID := ""
	var pm map[string]any
	seenPoll := false
	seenPollID := false
	for k, v := range payload {
		folded := models.FoldJSONKeyASCII(k)
		if folded == "poll_id" {
			if seenPollID || k != "poll_id" {
				return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
			}
			seenPollID = true
			if s := strings.TrimSpace(firstNonEmptyString(v)); s != "" {
				topPollID = s
			}
		} else if folded == "poll" {
			if seenPoll || k != "poll" {
				return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
			}
			seenPoll = true
			if v != nil {
				m, ok := v.(map[string]any)
				if !ok {
					return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
				}
				pm = m
			}
		}
	}
	nestedPollID := ""
	if pm != nil {
		seenNestedPollID := false
		for k, v := range pm {
			if models.FoldJSONKeyASCII(k) == "poll_id" {
				if seenNestedPollID || k != "poll_id" {
					return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
				}
				seenNestedPollID = true
				if s := strings.TrimSpace(firstNonEmptyString(v)); s != "" {
					nestedPollID = s
				}
			}
		}
	}
	if topPollID != "" && nestedPollID != "" && topPollID != nestedPollID {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	srcPollID := nestedPollID
	if srcPollID == "" {
		srcPollID = topPollID
	}
	allowPollExt := !enforcePollExtensions || g.isFeatureAllowed(ctx, me, "allow_poll_extensions")
	var srcPoll *models.Poll
	if srcPollID != "" {
		p, err := g.store.GetPoll(ctx, srcPollID)
		if err != nil || p == nil {
			return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
		}
		srcCanonChID := mtprotoPollCanonicalChannelID(p)
		// Restrict the unsent-template fast-path STRICTLY to a genuine unsent scheduled
		// template targeting the exact same channel (checking current access & !IsGroupBanned,
		// supporting creator & same-group admin/owner preview while preserving unlimited GAP-05 renewals).
		isUnsentSameChannelTemplate := false
		if srcCanonChID != "" &&
			srcCanonChID == targetCanonChID &&
			p.ChannelType == targetChannelType &&
			strings.TrimSpace(p.MessageID) != "" {
			canAccessTarget := models.IsAdminRole(me.Role) ||
				(g.canAccessChannel(ctx, me.UID, targetCanonChID, targetChannelType) &&
					(targetChannelType != models.ChannelTypeGroup || !g.store.IsGroupBanned(ctx, targetCanonChID, me.UID)))
			isTemplateOwnerOrCoAdmin := p.CreatorUID == me.UID ||
				(sm != nil && p.CreatorUID == sm.OwnerUID && p.ChannelType == models.ChannelTypeGroup && g.store.IsGroupAdminOrOwner(ctx, targetCanonChID, me.UID))
			if canAccessTarget && isTemplateOwnerOrCoAdmin {
				if _, mErr := g.store.GetAuditMessage(ctx, p.MessageID); errors.Is(mErr, store.ErrNotFound) {
					isUnsentSameChannelTemplate = true
				}
			}
		}
		if !isUnsentSameChannelTemplate && !models.IsAdminRole(me.Role) {
			if srcCanonChID == "" || !g.canAccessChannel(ctx, me.UID, srcCanonChID, p.ChannelType) {
				return nil, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			if p.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(ctx, srcCanonChID, me.UID) {
				return nil, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			if strings.TrimSpace(p.MessageID) != "" {
				audit, aErr := g.store.GetAuditMessage(ctx, p.MessageID)
				if aErr != nil || audit == nil || audit.IsRecalled ||
					g.isAuditHiddenForViewer(ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{}) {
					return nil, tgerr.New(403, "CHANNEL_PRIVATE")
				}
			} else {
				synthetic := &models.AuditMessage{
					MessageID:   p.MessageID,
					ChannelID:   srcCanonChID,
					ChannelType: p.ChannelType,
					FromUID:     p.CreatorUID,
					CreatedAt:   p.CreatedAt,
				}
				if g.isAuditHiddenForViewer(ctx, me.UID, synthetic, map[string]map[string]struct{}{}, map[string]*time.Time{}) {
					return nil, tgerr.New(403, "CHANNEL_PRIVATE")
				}
			}
			isCrossChannel := srcCanonChID != targetCanonChID || p.ChannelType != targetChannelType
			if isCrossChannel {
				settings, sErr := g.store.GetSettings(ctx)
				if sErr != nil {
					return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
				}
				effFlags := models.EffectiveFeatureFlagsForRole(settings, me.Role)
				if effFlags.GlobalProtectContent {
					return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
				}
				if p.ChannelType == models.ChannelTypeGroup {
					srcGrp, gErr := g.store.GetGroup(ctx, srcCanonChID)
					if gErr != nil || srcGrp == nil || srcGrp.ProtectContent {
						return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
					}
				} else if p.ChannelType == models.ChannelTypePerson {
					if peerUID := mtprotoPersonChannelPeerUID(srcCanonChID, me.UID); peerUID != "" && peerUID != me.UID {
						myPref := g.loadChannelPref(ctx, me.UID, peerUID, models.ChannelTypePerson)
						peerPref := g.loadChannelPref(ctx, peerUID, me.UID, models.ChannelTypePerson)
						if myPref.ProtectContent || peerPref.ProtectContent {
							return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
						}
					}
				}
			}
		}
		srcPoll = p
	} else if pm != nil {
		hasRawOptMeta := false
		for k, v := range pm {
			if models.FoldJSONKeyASCII(k) == "option_meta_json" && v != nil {
				sv, ok := v.(string)
				if !ok {
					return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
				}
				if trimmed := strings.TrimSpace(sv); trimmed != "" && trimmed != "{}" {
					hasRawOptMeta = true
				}
			}
		}
		parsed, errCode, err := api.ValidateAndNormalizeInlinePoll(pm, api.MaxPollOptions)
		if err != nil {
			if errCode == "MESSAGE_TOO_LONG" {
				return nil, tgerr.New(400, "MESSAGE_TOO_LONG")
			}
			return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
		}
		if hasRawOptMeta && !allowPollExt {
			return nil, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
		}
		if err := g.authorizeScheduledInlinePollMedia(ctx, me, parsed); err != nil {
			return nil, err
		}
		srcPoll = parsed
	}
	if srcPoll == nil || len(srcPoll.Options) < 2 || len(srcPoll.Options) > api.MaxPollOptions {
		return nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	if api.PollHasExtensions(srcPoll) && !allowPollExt {
		return nil, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
	}
	return srcPoll, nil
}

func isStrictLowercasePollMediaKeyMT(folded string) bool {
	switch folded {
	case "media_json", "option_meta_json", "entities_json", "entities",
		"media", "items", "attachments", "options", "poll", "poll_id", "link_preview",
		"file_id", "media_file_id", "video_file_id", "thumb_file_id", "sticker_id", "gif_id",
		"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url",
		"avatar_url", "avatar_video_url", "image_file_id", "image_url":
		return true
	default:
		return false
	}
}

func (g *Gateway) authorizeScheduledInlinePollMedia(ctx context.Context, me *models.User, p *models.Poll) error {
	if g == nil || g.store == nil || p == nil {
		return nil
	}
	const maxScheduledPollMediaNestDepth = 6
	inspectMediaURL := func(raw string, out map[string]struct{}) error {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil
		}
		fid := ""
		if strings.Contains(s, "/") {
			fid = extractMediaFileIDFromURL(s)
		}
		ossKey := extractOSSStorageKeyFromURLMT(s)
		hasMediaMarker, hasOSSMarker, malformedPath := models.DetectLocalMediaURLMarkers(s)
		hasMediaMarker = hasMediaMarker || fid != ""
		hasOSSMarker = hasOSSMarker || ossKey != ""

		// Fail-closed admission guard mirroring REST authorizeMediaRefForScheduled:
		// reject dual-marker URLs, malformed/prefixed/encoded/bogus-variant /api/v1/media/ URLs
		// (immune to ?x=%ZZ / #%ZZ query/fragment poisoning), and malformed or unresolved /oss-media/ URLs.
		if hasMediaMarker && hasOSSMarker {
			return tgerr.New(403, "CHAT_FORBIDDEN")
		}
		if hasMediaMarker {
			if fid == "" || malformedPath {
				return tgerr.New(403, "CHAT_FORBIDDEN")
			}
			out[fid] = struct{}{}
			return nil
		}
		if hasOSSMarker {
			if ossKey == "" || malformedPath {
				return tgerr.New(403, "CHAT_FORBIDDEN")
			}
			mf, err := g.store.GetMediaFileByStorageKey(ctx, ossKey)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return tgerr.New(500, "INTERNAL")
			}
			if mf != nil {
				out[mf.FileID] = struct{}{}
				return nil
			}
			if me == nil || !models.IsAdminRole(me.Role) {
				return tgerr.New(403, "CHAT_FORBIDDEN")
			}
			return nil
		}
		if !strings.Contains(s, "/") && !strings.ContainsAny(s, " \t\r\n?#\\:") && len(s) >= 6 {
			if mf, err := g.store.GetMediaFile(ctx, s); err == nil && mf != nil {
				out[mf.FileID] = struct{}{}
			}
		}
		return nil
	}

	hasNonCanonicalKey := false
	var collectFromVal func(v any, depth int, out map[string]struct{}) error
	collectFromVal = func(v any, depth int, out map[string]struct{}) error {
		if v == nil {
			return nil
		}
		if depth > maxScheduledPollMediaNestDepth {
			return tgerr.New(400, "MEDIA_INVALID")
		}
		switch typed := v.(type) {
		case map[string]any:
			seenFolded := make(map[string]bool, len(typed))
			for k, val := range typed {
				folded := models.FoldJSONKeyASCII(k)
				if seenFolded[folded] {
					hasNonCanonicalKey = true
				}
				seenFolded[folded] = true
				if isStrictLowercasePollMediaKeyMT(folded) && k != folded {
					hasNonCanonicalKey = true
				} else if folded == "link_url" && !models.IsPureASCII(k) {
					hasNonCanonicalKey = true
				}
				if val == nil {
					continue
				}
				switch folded {
				case "file_id", "media_file_id", "video_file_id", "thumb_file_id":
					if s, ok := val.(string); ok {
						if fid := strings.TrimSpace(s); fid != "" {
							hasMediaMarker, hasOSSMarker, malformedPath := models.DetectLocalMediaURLMarkers(fid)
							urlFID := ""
							if strings.Contains(fid, "/") {
								urlFID = extractMediaFileIDFromURL(fid)
							}
							if hasMediaMarker || hasOSSMarker || malformedPath || urlFID != "" || extractOSSStorageKeyFromURLMT(fid) != "" {
								if err := inspectMediaURL(fid, out); err != nil {
									return err
								}
							} else {
								out[fid] = struct{}{}
							}
						}
					}
				case "sticker_id", "gif_id":
					if s, ok := val.(string); ok {
						if tok := strings.TrimSpace(s); tok != "" {
							if err := inspectMediaURL(tok, out); err != nil {
								return err
							}
							if !strings.Contains(tok, "/") && !strings.ContainsAny(tok, " \t\r\n?#\\:") {
								if mf, err := g.store.GetMediaFile(ctx, tok); err == nil && mf != nil {
									out[mf.FileID] = struct{}{}
								}
							}
						}
					}
				case "url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url":
					if s, ok := val.(string); ok {
						if err := inspectMediaURL(s, out); err != nil {
							return err
						}
					}
				case "media_json":
					rawMJ, ok := val.(string)
					if !ok {
						return tgerr.New(400, "MEDIA_INVALID")
					}
					if strings.TrimSpace(rawMJ) != "" {
						var sub any
						if err := json.Unmarshal([]byte(rawMJ), &sub); err != nil || sub == nil {
							return tgerr.New(400, "MEDIA_INVALID")
						}
						if err := collectFromVal(sub, depth+1, out); err != nil {
							return err
						}
					}
				case "option_meta_json":
					rawOM, ok := val.(string)
					if !ok {
						return tgerr.New(400, "MEDIA_INVALID")
					}
					if trimmed := strings.TrimSpace(rawOM); trimmed != "" && trimmed != "{}" {
						var subMeta map[string]map[string]any
						if err := json.Unmarshal([]byte(trimmed), &subMeta); err != nil || subMeta == nil {
							return tgerr.New(400, "MEDIA_INVALID")
						}
						for _, subEntry := range subMeta {
							if subEntry == nil {
								return tgerr.New(400, "MEDIA_INVALID")
							}
							if err := collectFromVal(subEntry, depth+1, out); err != nil {
								return err
							}
						}
					}
				case "options":
					rawOpts, ok := val.([]any)
					if !ok {
						return tgerr.New(400, "MEDIA_INVALID")
					}
					if err := collectFromVal(rawOpts, depth+1, out); err != nil {
						return err
					}
				case "poll":
					pollMap, ok := val.(map[string]any)
					if !ok {
						return tgerr.New(400, "MEDIA_INVALID")
					}
					if err := collectFromVal(pollMap, depth+1, out); err != nil {
						return err
					}
				case "items", "media", "attachments":
					if err := collectFromVal(val, depth+1, out); err != nil {
						return err
					}
				case "link_preview":
					if lpMap, ok := val.(map[string]any); ok && lpMap != nil {
						seenLP := make(map[string]bool, len(lpMap))
						for lk, lv := range lpMap {
							lpFolded := models.FoldJSONKeyASCII(lk)
							if seenLP[lpFolded] {
								hasNonCanonicalKey = true
							}
							seenLP[lpFolded] = true
							if (lpFolded == "image_file_id" || lpFolded == "image_url") && lk != lpFolded {
								hasNonCanonicalKey = true
							}
							if s, okS := lv.(string); okS && strings.TrimSpace(s) != "" {
								trimmed := strings.TrimSpace(s)
								if lpFolded == "image_file_id" {
									hasMediaMarker, hasOSSMarker, malformedPath := models.DetectLocalMediaURLMarkers(trimmed)
									urlFID := ""
									if strings.Contains(trimmed, "/") {
										urlFID = extractMediaFileIDFromURL(trimmed)
									}
									if hasMediaMarker || hasOSSMarker || malformedPath || urlFID != "" || extractOSSStorageKeyFromURLMT(trimmed) != "" {
										if err := inspectMediaURL(trimmed, out); err != nil {
											return err
										}
									} else {
										out[trimmed] = struct{}{}
									}
								} else if lpFolded == "image_url" {
									if err := inspectMediaURL(trimmed, out); err != nil {
										return err
									}
								}
							}
						}
					}
				}
			}
		case []any:
			for _, elem := range typed {
				if err := collectFromVal(elem, depth+1, out); err != nil {
					return err
				}
			}
		}
		return nil
	}
	fileIDs := make(map[string]struct{})
	if trimmed := strings.TrimSpace(p.OptionMetaJSON); trimmed != "" && trimmed != "{}" {
		var meta map[string]map[string]any
		if err := json.Unmarshal([]byte(trimmed), &meta); err != nil || meta == nil {
			return tgerr.New(400, "MEDIA_INVALID")
		}
		for _, entry := range meta {
			if entry == nil {
				return tgerr.New(400, "MEDIA_INVALID")
			}
			if err := collectFromVal(entry, 0, fileIDs); err != nil {
				return err
			}
		}
	}
	for _, opt := range p.Options {
		if trimmed := strings.TrimSpace(opt.MediaJSON); trimmed != "" {
			var sub any
			if err := json.Unmarshal([]byte(trimmed), &sub); err != nil || sub == nil {
				return tgerr.New(400, "MEDIA_INVALID")
			}
			if err := collectFromVal(sub, 0, fileIDs); err != nil {
				return err
			}
		}
	}
	if len(fileIDs) == 0 {
		if hasNonCanonicalKey {
			return tgerr.New(400, "MEDIA_INVALID")
		}
		return nil
	}
	if me == nil || me.UID == "" {
		return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	isAdmin := models.IsAdminRole(me.Role)
	settings, sErr := g.store.GetSettings(ctx)
	if sErr != nil {
		return tgerr.New(500, "INTERNAL")
	}
	adminBypass := isAdmin && settings.AdminBypassFlags
	for fid := range fileIDs {
		mf, mErr := g.store.GetMediaFile(ctx, fid)
		if mErr != nil || mf == nil {
			if mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
				return tgerr.New(500, "INTERNAL")
			}
			if !isAdmin {
				return tgerr.New(403, "CHAT_FORBIDDEN")
			}
			continue
		}
		if ttlErr := g.checkTTLMediaReuseBlocked(ctx, fid); ttlErr != nil {
			return ttlErr
		}
		isUploader := mf.UploaderUID != "" && mf.UploaderUID == me.UID
		if !isUploader && !isAdmin {
			canAccess, cErr := g.store.CanUserAccessMediaFile(ctx, me.UID, fid)
			if cErr != nil {
				return tgerr.New(500, "INTERNAL")
			}
			if !canAccess {
				return tgerr.New(403, "CHAT_FORBIDDEN")
			}
		}
		if !adminBypass {
			if settings.Features.GlobalProtectContent && !isUploader {
				return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
			protected, pErr := g.store.IsMediaFileProtectedForUser(ctx, me.UID, fid)
			if pErr != nil {
				return tgerr.New(500, "INTERNAL")
			}
			if protected {
				return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
		}
	}
	if hasNonCanonicalKey {
		return tgerr.New(400, "MEDIA_INVALID")
	}
	return nil
}

func (g *Gateway) clonePollForNewMessage(
	ctx context.Context,
	me *models.User,
	targetChannelKey string,
	targetChannelType uint8,
	newMsgID string,
	payload map[string]any,
	isScheduledDelivery bool,
	srcAudit *models.AuditMessage,
) error {
	if g.store == nil || me == nil || strings.TrimSpace(newMsgID) == "" || payload == nil {
		return tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	var srcPoll *models.Poll
	if isScheduledDelivery {
		resolved, err := g.resolveAndAuthorizeScheduledPoll(ctx, me, targetChannelKey, targetChannelType, payload)
		if err != nil {
			return err
		}
		srcPoll = resolved
	} else {
		if srcAudit == nil {
			return tgerr.New(400, "MESSAGE_POLL_INVALID")
		}
		p, err := g.resolveBoundAuditPoll(ctx, srcAudit, payload)
		if err != nil || p == nil || len(p.Options) < 2 || len(p.Options) > api.MaxPollOptions {
			return tgerr.New(400, "MESSAGE_POLL_INVALID")
		}
		srcPoll = p
	}
	clonedPoll := models.ClonePollForDelivery(
		srcPoll,
		"poll_"+strings.ReplaceAll(uuid.NewString(), "-", "")[:8],
		newMsgID,
		targetChannelKey,
		targetChannelType,
		me.UID,
		time.Now().UTC(),
	)
	if err := g.store.CreatePoll(ctx, clonedPoll); err != nil {
		return tgerr.New(500, "POLL_CREATE_FAILED")
	}
	payload["poll_id"] = clonedPoll.PollID
	payload["poll"] = clonedPoll
	if clonedPoll.Description != "" {
		payload["description"] = clonedPoll.Description
	}
	if strings.TrimSpace(firstNonEmptyString(payload["text"])) == "" && strings.TrimSpace(clonedPoll.Question) != "" {
		payload["text"] = "[投票] " + clonedPoll.Question
	}
	return nil
}

func isScheduledImageFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(name))) {
	case ".jpg", ".jpeg", ".png", ".webp", ".bmp", ".heic", ".heif", ".tif", ".tiff", ".avif":
		return true
	default:
		return false
	}
}

func boolFromAny(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		return s == "true" || s == "1" || s == "yes"
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	default:
		return false
	}
}

func (g *Gateway) validateScheduledPayloadForSend(ctx context.Context, me *models.User, rp *resolvedPeer, msgType int, pm map[string]any) error {
	// Unconditionally enforce allow_stickers_and_gif whenever payload references a built-in GIF, regardless of msgType.
	hasBuiltinGIFRef := payloadHasBuiltinGIFRefMT(pm)
	if hasBuiltinGIFRef && !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
		return tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
	}

	// Resolve authoritative MediaFile from file_id/media_file_id/url/media_url (supporting /api/v1/media/, /oss-media/, bare ID).
	attachedMF := g.resolvePayloadMediaFileMT(ctx, pm)

	// Explicitly enforce allow_video_notes on round video payloads (never allow is_animated to downgrade round video to gif).
	isRound := payloadIsRoundVideoMT(pm) || isRoundVideoMediaFileKindMT(attachedMF)
	if isRound {
		if !g.isFeatureAllowed(ctx, me, "allow_video_notes") {
			return tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
		}
		delete(pm, "is_animated")
		delete(pm, "is_gif")
		delete(pm, "builtin_gif_id")
		if msgType == models.MsgTypeVideoNote {
			pm["is_round"] = true
			pm["round_message"] = true
			pm["kind"] = "video_note"
		}
	}

	mediaKind := mediaKindFromMsgType(msgType, pm)

	// Do NOT let spoofed is_animated/is_gif/builtin_gif_id or secondary built-in GIF URLs reclassify a non-GIF
	// MediaFile (e.g. static PNG/PDF/regular video) or secondary-media-smuggling payload as "gif".
	// Strip spoofed GIF keys and fall back strictly to nonGIFMediaKindFromMsgType (never re-triggering "gif").
	gifCapableType := msgType == models.MsgTypeImage || msgType == models.MsgTypeFile || msgType == models.MsgTypeVideoNote || msgType == models.MsgTypeText
	disqualifyGIF := isRound ||
		!gifCapableType ||
		(attachedMF != nil && (msgType == models.MsgTypeText || !isAuthoritativeGIFMediaFile(attachedMF) || g.payloadHasUnrelatedSecondaryMediaMT(ctx, pm, attachedMF))) ||
		(attachedMF == nil && mediaKind == "gif" && !isKnownBuiltinGIFPayloadMT(pm))
	if disqualifyGIF {
		if msgType != models.MsgTypeSticker {
			delete(pm, "is_animated")
		}
		delete(pm, "is_gif")
		delete(pm, "builtin_gif_id")
		if strings.EqualFold(strings.TrimSpace(firstNonEmptyString(pm["kind"])), "gif") {
			delete(pm, "kind")
		}
		mediaKind = nonGIFMediaKindFromMsgType(msgType, pm)
	}
	if mediaKind != "gif" {
		delete(pm, "builtin_gif_id")
	}
	if isRound {
		mediaKind = "roundvideo"
	}

	if mediaKind != "" {
		if err := g.checkMediaAllowed(ctx, me, mediaKind); err != nil {
			return err
		}
	}
	if msgType == models.MsgTypeImage || msgType == models.MsgTypeAlbum {
		if boolFromAny(pm["is_original"]) && !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
			return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
		}
	}
	if mediaKind == "file" {
		mimeLower := strings.ToLower(strings.TrimSpace(firstNonEmptyString(pm["mime_type"])))
		fileName := firstNonEmptyString(pm["file_name"])
		if attachedMF != nil {
			if strings.TrimSpace(attachedMF.MimeType) != "" {
				mimeLower = strings.ToLower(strings.TrimSpace(attachedMF.MimeType))
			}
			if strings.TrimSpace(attachedMF.FileName) != "" {
				fileName = attachedMF.FileName
			}
		}
		forceFile := boolFromAny(pm["force_file"])
		schedCat := detectUploadedMediaCategory(nil, fileName, mimeLower)
		if mimeLower == "image/gif" || schedCat == "gif" {
			if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
				return tgerr.New(403, "CHAT_SEND_STICKERS_FORBIDDEN")
			}
		} else if strings.HasPrefix(mimeLower, "image/") || schedCat == "image" || (forceFile && isScheduledImageFilename(fileName)) {
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
				return tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		}
		if strings.HasPrefix(mimeLower, "video/") || schedCat == "video" {
			if !g.isFeatureAllowed(ctx, me, "allow_send_video") {
				return tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
			}
		}
	}
	if err := g.checkSecondaryPayloadMediaMIMEsMT(ctx, me, rp, msgType, isRound, pm, attachedMF); err != nil {
		return err
	}
	var resolvedPoll *models.Poll
	switch msgType {
	case models.MsgTypePoll:
		if !g.isFeatureAllowed(ctx, me, "allow_create_poll") {
			return tgerr.New(403, "CHAT_SEND_POLL_FORBIDDEN")
		}
		var pErr error
		resolvedPoll, pErr = g.resolveAndAuthorizeScheduledPoll(ctx, me, rp.ChannelKey, rp.ChannelType, pm)
		if pErr != nil {
			return pErr
		}
	case models.MsgTypeDice:
		if !g.isFeatureAllowed(ctx, me, "allow_dice_games") {
			return tgerr.New(403, "CHAT_SEND_GAMES_FORBIDDEN")
		}
		mediaKind = "sticker"
	case models.MsgTypeTodoList:
		if !g.isFeatureAllowed(ctx, me, "allow_todo_lists") {
			return tgerr.New(403, "TODO_DISABLED_BY_ADMIN")
		}
		mediaKind = "image"
	}
	srcMediaKind := strings.ToLower(strings.TrimSpace(firstNonEmptyString(pm["media_kind"], pm["kind"])))
	switch srcMediaKind {
	case "geo", "geo_live", "venue", "location":
		if !g.isFeatureAllowed(ctx, me, "allow_location_share") {
			return tgerr.New(403, "LOCATION_SHARE_FORBIDDEN")
		}
		mediaKind = "image"
	case "contact":
		if !g.isFeatureAllowed(ctx, me, "allow_contact_share") {
			return tgerr.New(403, "CONTACT_SHARE_FORBIDDEN")
		}
		mediaKind = "image"
	}
	if int(asFloat(pm["ttl_seconds"])) > 0 || int(asFloat(pm["media_ttl"])) > 0 {
		if !g.isFeatureAllowed(ctx, me, "allow_auto_delete") {
			return tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
	}
	if strings.TrimSpace(firstNonEmptyString(pm["effect_id"])) != "" {
		if !g.isFeatureAllowed(ctx, me, "allow_message_effects") {
			return tgerr.New(403, "MESSAGE_EFFECTS_DISABLED_BY_ADMIN")
		}
	}
	if strings.TrimSpace(firstNonEmptyString(pm["channel_comment_post_id"])) != "" {
		if !g.isFeatureAllowed(ctx, me, "allow_channel_comments") {
			return tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
		}
	}
	text, _ := pm["text"].(string)
	hasLink := messageHasLinkOrTextURL(text, decodeMessageEntities(pm["entities"]))
	if !hasLink {
		if vm, ok := pm["venue"].(map[string]any); ok {
			hasLink = messageHasLinkOrTextURL(firstNonEmptyString(vm["title"])+" "+firstNonEmptyString(vm["address"]), nil)
		}
	}
	if !hasLink {
		if cm, ok := pm["contact"].(map[string]any); ok {
			hasLink = messageHasLinkOrTextURL(firstNonEmptyString(cm["first_name"])+" "+firstNonEmptyString(cm["last_name"])+" "+firstNonEmptyString(cm["vcard"]), nil)
		}
	}
	if !hasLink && msgType == models.MsgTypePoll {
		if resolvedPoll != nil && api.PollContainsLink(resolvedPoll) {
			hasLink = true
		} else if pollMap, ok := pm["poll"].(map[string]any); ok {
			if messageHasLinkOrTextURL(firstNonEmptyString(pollMap["question"])+" "+firstNonEmptyString(pollMap["description"])+" "+firstNonEmptyString(pollMap["solution"]), nil) {
				hasLink = true
			} else if opts, ok2 := pollMap["options"].([]any); ok2 {
				for _, o := range opts {
					if om, ok3 := o.(map[string]any); ok3 && (messageHasLinkOrTextURL(firstNonEmptyString(om["text"]), nil) || strings.TrimSpace(firstNonEmptyString(om["link_url"])) != "") {
						hasLink = true
						break
					}
				}
			}
		}
	}
	if !hasLink && msgType == models.MsgTypeTodoList {
		if tm, ok := pm["todo"].(map[string]any); ok {
			if messageHasLinkOrTextURL(firstNonEmptyString(tm["title"]), nil) {
				hasLink = true
			} else if its, ok2 := tm["items"].([]any); ok2 {
				for _, it := range its {
					if im, ok3 := it.(map[string]any); ok3 && messageHasLinkOrTextURL(firstNonEmptyString(im["title"]), nil) {
						hasLink = true
						break
					}
				}
			}
		}
	}
	if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, mediaKind, hasLink); err != nil {
		return err
	}
	if hasBuiltinGIFRef && mediaKind != "gif" {
		if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "gif", hasLink); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) reconstructGeoOrContactMedia(msgID string, payload map[string]any) tg.MessageMediaClass {
	kind, _ := payload["media_kind"].(string)
	kindNorm := strings.ToLower(strings.TrimSpace(kind))
	if kindNorm == "" {
		if rk, _ := payload["kind"].(string); strings.TrimSpace(rk) != "" {
			kindNorm = strings.ToLower(strings.TrimSpace(rk))
		} else if rm, _ := payload["media_type"].(string); strings.TrimSpace(rm) != "" {
			kindNorm = strings.ToLower(strings.TrimSpace(rm))
		} else if _, hasLoc := payload["location"].(map[string]any); hasLoc {
			kindNorm = "location"
		} else if _, hasGeo := payload["geo"].(map[string]any); hasGeo {
			kindNorm = "geo"
		} else if _, hasContact := payload["contact"].(map[string]any); hasContact {
			kindNorm = "contact"
		}
	}
	extractCoords := func(m map[string]any) (float64, float64) {
		lat := asFloat(m["lat"])
		if _, ok := m["lat"]; !ok {
			lat = asFloat(m["latitude"])
		}
		lng := asFloat(m["long"])
		if _, ok := m["long"]; !ok {
			if _, okLng := m["lng"]; okLng {
				lng = asFloat(m["lng"])
			} else {
				lng = asFloat(m["longitude"])
			}
		}
		return lat, lng
	}
	switch kindNorm {
	case "geo", "location":
		gm, _ := payload["geo"].(map[string]any)
		lm, _ := payload["location"].(map[string]any)
		src := gm
		if src == nil {
			src = lm
		}
		if src == nil {
			return nil
		}
		lat, lng := extractCoords(src)
		gp := &tg.GeoPoint{
			Lat:        lat,
			Long:       lng,
			AccessHash: g.idMap.AccessHash("geo", int64(g.idMap.MsgID(msgID))),
		}
		if acc := int(asFloat(src["accuracy_radius"])); acc > 0 {
			gp.SetAccuracyRadius(acc)
		}
		if kindNorm == "location" {
			title, _ := src["title"].(string)
			addr, _ := src["address"].(string)
			if strings.TrimSpace(title) != "" || strings.TrimSpace(addr) != "" {
				prov, _ := src["provider"].(string)
				vid, _ := src["venue_id"].(string)
				vtype, _ := src["venue_type"].(string)
				return &tg.MessageMediaVenue{
					Geo:       gp,
					Title:     title,
					Address:   addr,
					Provider:  prov,
					VenueID:   vid,
					VenueType: vtype,
				}
			}
			if period := int(asFloat(src["period"])); period > 0 {
				gl := &tg.MessageMediaGeoLive{
					Geo:    gp,
					Period: period,
				}
				if h := int(asFloat(src["heading"])); h > 0 {
					gl.SetHeading(h)
				}
				if pr := int(asFloat(src["proximity_notification_radius"])); pr > 0 {
					gl.SetProximityNotificationRadius(pr)
				}
				return gl
			}
		}
		return &tg.MessageMediaGeo{Geo: gp}
	case "geo_live":
		gm, _ := payload["geo"].(map[string]any)
		if gm == nil {
			gm, _ = payload["location"].(map[string]any)
		}
		if gm == nil {
			return nil
		}
		lat, lng := extractCoords(gm)
		gp := &tg.GeoPoint{
			Lat:        lat,
			Long:       lng,
			AccessHash: g.idMap.AccessHash("geo", int64(g.idMap.MsgID(msgID))),
		}
		if acc := int(asFloat(gm["accuracy_radius"])); acc > 0 {
			gp.SetAccuracyRadius(acc)
		}
		gl := &tg.MessageMediaGeoLive{
			Geo:    gp,
			Period: int(asFloat(gm["period"])),
		}
		if h := int(asFloat(gm["heading"])); h > 0 {
			gl.SetHeading(h)
		}
		if pr := int(asFloat(gm["proximity_notification_radius"])); pr > 0 {
			gl.SetProximityNotificationRadius(pr)
		}
		return gl
	case "venue":
		gm, _ := payload["geo"].(map[string]any)
		if gm == nil {
			gm, _ = payload["location"].(map[string]any)
		}
		vm, _ := payload["venue"].(map[string]any)
		if vm == nil {
			vm = gm
		}
		if gm == nil {
			return nil
		}
		lat, lng := extractCoords(gm)
		gp := &tg.GeoPoint{
			Lat:        lat,
			Long:       lng,
			AccessHash: g.idMap.AccessHash("geo", int64(g.idMap.MsgID(msgID))),
		}
		if acc := int(asFloat(gm["accuracy_radius"])); acc > 0 {
			gp.SetAccuracyRadius(acc)
		}
		title, _ := vm["title"].(string)
		addr, _ := vm["address"].(string)
		prov, _ := vm["provider"].(string)
		vid, _ := vm["venue_id"].(string)
		vtype, _ := vm["venue_type"].(string)
		return &tg.MessageMediaVenue{
			Geo:       gp,
			Title:     title,
			Address:   addr,
			Provider:  prov,
			VenueID:   vid,
			VenueType: vtype,
		}
	case "contact":
		cm, _ := payload["contact"].(map[string]any)
		if cm == nil {
			return nil
		}
		phone := firstNonEmptyString(cm["phone_number"], cm["phoneNumber"], cm["phone"])
		fn := firstNonEmptyString(cm["first_name"], cm["firstName"], cm["name"])
		ln := firstNonEmptyString(cm["last_name"], cm["lastName"])
		vc, _ := cm["vcard"].(string)
		uidVal := asInt64(cm["user_id"])
		if uidVal == 0 {
			uidVal = asInt64(cm["userId"])
		}
		return &tg.MessageMediaContact{
			PhoneNumber: phone,
			FirstName:   fn,
			LastName:    ln,
			Vcard:       vc,
			UserID:      uidVal,
		}
	default:
		return nil
	}
}

func (g *Gateway) pushReadBadgeSyncToOtherSessions(ctx context.Context, origin sessionKey, uid string, rp *resolvedPeer, curPts int) {
	if g == nil || uid == "" || rp == nil {
		return
	}
	var maxReadID int
	if g.store != nil {
		if states, err := g.store.GetChannelReadStates(ctx, rp.ChannelKey, rp.ChannelType); err == nil {
			for _, st := range states {
				if st.UserUID == uid && st.LastReadMsgID != "" {
					maxReadID = g.idMap.LookupMsgID(st.LastReadMsgID)
					break
				}
			}
		}
	}
	nowSec := int(time.Now().Unix())
	g.pushUpdatesToUsers([]string{uid}, origin, func(_ context.Context, _ string) tg.UpdatesClass {
		var upd tg.UpdateClass
		if rp.ChannelType == models.ChannelTypeGroup {
			chID := g.idMap.GroupID(ctx, g.store, rp.TargetID)
			upd = &tg.UpdateReadChannelInbox{
				ChannelID:        chID,
				MaxID:            maxReadID,
				StillUnreadCount: 0,
				Pts:              curPts,
			}
		} else {
			upd = &tg.UpdateReadHistoryInbox{
				Peer:             rp.TGPeer,
				MaxID:            maxReadID,
				StillUnreadCount: 0,
				Pts:              curPts,
				PtsCount:         0,
			}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Date:    nowSec,
		}
	})
}



