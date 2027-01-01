package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

// Android legacy channels.editCreator#8f38cd1f channel:InputChannel user_id:InputUser password:InputCheckPasswordSRP = Updates
const channelsEditCreatorLegacyTypeID uint32 = 0x8f38cd1f

// handleRound29RPC handles all Round 29 (v4.6.21) Telegram Official Blog Parity & Private AI RPCs.
func (g *Gateway) handleRound29RPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	// ==================== GAP-01: Ephemeral Welcome Messages ====================
	case tg.EphemeralGetWelcomeMessagesRequestTypeID:
		return g.handleEphemeralGetWelcomeMessages(r)
	case tg.EphemeralDeleteWelcomeMessageRequestTypeID:
		return g.handleEphemeralDeleteWelcomeMessage(r)
	case tg.EphemeralDeleteAllWelcomeMessagesRequestTypeID:
		return g.handleEphemeralDeleteAllWelcomeMessages(r)
	case tg.EphemeralSendMessageRequestTypeID:
		return g.handleEphemeralSendMessage(r)
	case tg.EphemeralEditMessageRequestTypeID:
		return g.handleEphemeralEditMessage(r)
	case tg.EphemeralDeleteMessageRequestTypeID:
		return g.handleEphemeralDeleteMessage(r)

	// ==================== GAP-02: Member Tags (Rank) ====================
	case tg.MessagesEditChatParticipantRankRequestTypeID:
		return g.handleMessagesEditChatParticipantRank(r)

	// ==================== GAP-03: Owner Transfer (Layer 236 + Legacy Android) ====================
	case tg.MessagesEditChatCreatorRequestTypeID:
		return g.handleMessagesEditChatCreator(r)
	case channelsEditCreatorLegacyTypeID:
		return g.handleChannelsEditCreatorLegacy(r)

	// ==================== GAP-04: Super Polls Add/Delete Answers ====================
	case tg.MessagesAddPollAnswerRequestTypeID:
		return g.handleMessagesAddPollAnswer(r)
	case tg.MessagesDeletePollAnswerRequestTypeID:
		return g.handleMessagesDeletePollAnswer(r)

	// ==================== GAP-06: Admin Delete Participant Reactions ====================
	case tg.MessagesDeleteParticipantReactionRequestTypeID:
		return g.handleMessagesDeleteParticipantReaction(r)
	case tg.MessagesDeleteParticipantReactionsRequestTypeID:
		return g.handleMessagesDeleteParticipantReactions(r)

	// ==================== GAP-08: Group Call Live Comments ====================
	case tg.PhoneSendGroupCallMessageRequestTypeID:
		return g.handlePhoneSendGroupCallMessage(r)
	case tg.PhoneDeleteGroupCallMessagesRequestTypeID:
		return g.handlePhoneDeleteGroupCallMessages(r)

	// ==================== GAP-09: Suggest Friend Birthday ====================
	case tg.UsersSuggestBirthdayRequestTypeID:
		return g.handleUsersSuggestBirthday(r)

	// ==================== GAP-17: Private AI Summarize / Compose / Tones ====================
	case tg.MessagesSummarizeTextRequestTypeID:
		return g.handleMessagesSummarizeText(r)
	case tg.MessagesComposeMessageWithAIRequestTypeID:
		return g.handleMessagesComposeMessageWithAI(r)
	case tg.MessagesComposeRichMessageWithAIRequestTypeID:
		return g.handleMessagesComposeRichMessageWithAI(r)
	case tg.AicomposeCreateToneRequestTypeID:
		return g.handleAicomposeCreateTone(r)
	case tg.AicomposeUpdateToneRequestTypeID:
		return g.handleAicomposeUpdateTone(r)
	case tg.AicomposeDeleteToneRequestTypeID:
		return g.handleAicomposeDeleteTone(r)
	case tg.AicomposeGetToneRequestTypeID:
		return g.handleAicomposeGetTone(r)
	case tg.AicomposeGetTonesRequestTypeID:
		return g.handleAicomposeGetTones(r)
	case tg.AicomposeGetToneExampleRequestTypeID:
		return g.handleAicomposeGetToneExample(r)
	case tg.AicomposeSaveToneRequestTypeID:
		return g.handleAicomposeSaveTone(r)
	case tg.AicomposeSetChatStyleRequestTypeID:
		return g.handleAicomposeSetChatStyle(r)

	// ==================== GAP-20: Account Takeout Session ====================
	case tg.AccountInitTakeoutSessionRequestTypeID:
		return g.handleAccountInitTakeoutSession(r)
	case tg.AccountFinishTakeoutSessionRequestTypeID:
		return g.handleAccountFinishTakeoutSession(r)
	case tg.MessagesGetSplitRangesRequestTypeID:
		return g.handleMessagesGetSplitRanges(r)
	case tg.ChannelsGetLeftChannelsRequestTypeID:
		return g.handleChannelsGetLeftChannels(r)
	}
	return nil, false, nil
}

// ==================== GAP-01: Welcome Messages ====================

func (g *Gateway) canManageWelcomeMT(ctx context.Context, grp *models.Group, me *models.User) bool {
	if grp == nil || me == nil {
		return false
	}
	if models.IsAdminRole(me.Role) {
		return true
	}
	if !g.store.IsGroupMember(ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(ctx, grp.GroupID, me.UID) {
		return false
	}
	if grp.IsActiveOwner(me.UID) {
		return true
	}
	return g.hasGroupAdminRight(ctx, grp, me, "manage_welcome_messages") || g.hasGroupAdminRight(ctx, grp, me, "change_info")
}

func (g *Gateway) buildTGEphemeralWelcomeMessage(ctx context.Context, groupID string, wm models.GroupWelcomeMessage, receiverUID string, isTemplate bool) tg.EphemeralMessage {
	var body map[string]any
	_ = json.Unmarshal([]byte(wm.PayloadJSON), &body)
	if body == nil {
		body = map[string]any{}
	}
	text, _ := body["text"].(string)
	chTGID := g.idMap.GroupID(ctx, g.store, groupID)
	em := tg.EphemeralMessage{
		WelcomeTemplate: isTemplate,
		ID:              wm.MsgSeq,
		PeerID:          &tg.PeerChannel{ChannelID: chTGID},
		Date:            int(wm.UpdatedAt.Unix()),
		Message:         text,
	}
	if em.Date <= 0 {
		em.Date = int(time.Now().Unix())
	}
	if wm.CreatedBy != "" {
		em.FromID = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, wm.CreatedBy)}
	} else {
		em.FromID = &tg.PeerChannel{ChannelID: chTGID}
	}
	if receiverUID != "" {
		em.ReceiverID = g.idMap.UserID(ctx, g.store, receiverUID)
	}
	if ents := decodeMessageEntities(body["entities"]); len(ents) > 0 {
		em.SetEntities(ents)
	}
	if fileIDStr, _ := body["file_id"].(string); fileIDStr != "" {
		mediaKind, _ := body["media_kind"].(string)
		dcID := g.dcFromCtx(ctx)
		if mediaKind == "photo" || mediaKind == "image" {
			pid := g.idMap.FileID(fileIDStr)
			w := int(asFloat(body["width"]))
			h := int(asFloat(body["height"]))
			if w <= 0 || h <= 0 {
				w, h = g.getMediaDims(fileIDStr)
			}
			em.SetMedia(&tg.MessageMediaPhoto{
				Photo: g.buildPhotoForDC(pid, wm.UpdatedAt, w, h, int(asFloat(body["size_bytes"])), dcID),
			})
		} else {
			did := g.idMap.FileID(fileIDStr)
			mimeType, _ := body["mime_type"].(string)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			fileName, _ := body["file_name"].(string)
			if fileName == "" {
				fileName = "file.bin"
			}
			attrs := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: fileName}}
			w := int(asFloat(body["width"]))
			h := int(asFloat(body["height"]))
			if w > 0 && h > 0 {
				attrs = append(attrs, &tg.DocumentAttributeImageSize{W: w, H: h})
			}
			em.SetMedia(&tg.MessageMediaDocument{
				Document: &tg.Document{
					ID:            did,
					AccessHash:    g.idMap.AccessHash("doc", did),
					FileReference: g.buildCDNFileReference(fileIDStr, "raw"),
					Date:          em.Date,
					MimeType:      mimeType,
					Size:          int64(asFloat(body["size_bytes"])),
					DCID:          dcID,
					Attributes:    attrs,
				},
			})
		}
	}
	return em
}

func inferWelcomeDocMediaKind(mimeType string, attrs []tg.DocumentAttributeClass, mfKind string) string {
	for _, a := range attrs {
		switch at := a.(type) {
		case *tg.DocumentAttributeSticker:
			return "sticker"
		case *tg.DocumentAttributeAnimated:
			return "gif"
		case *tg.DocumentAttributeAudio:
			if at.Voice {
				return "voice"
			}
		case *tg.DocumentAttributeVideo:
			if at.RoundMessage {
				return "video_note"
			}
			return "video"
		}
	}
	switch strings.ToLower(strings.TrimSpace(mfKind)) {
	case "image", "photo":
		return "image"
	case "voice":
		return "voice"
	case "video":
		return "video"
	case "video_note", "roundvideo", "round_video":
		return "video_note"
	case "sticker":
		return "sticker"
	case "gif":
		return "gif"
	}
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	switch {
	case mt == "image/gif":
		return "gif"
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/ogg"):
		return "voice"
	}
	return "file"
}

func (g *Gateway) attachWelcomeMediaToPayload(ctx context.Context, me *models.User, media tg.InputMediaClass, payloadMap map[string]any) error {
	if media == nil {
		return nil
	}
	switch m := media.(type) {
	case *tg.InputMediaEmpty:
		return nil
	case *tg.InputMediaUploadedPhoto:
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return err
		}
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(ctx, me.UID, m.File, nil, "image", "image/jpeg", false, nil, false)
		if err != nil {
			return tgerr.New(400, "PHOTO_INVALID")
		}
		payloadMap["media_kind"] = "photo"
		payloadMap["file_id"] = mf.FileID
		payloadMap["mime_type"] = mf.MimeType
		payloadMap["size_bytes"] = mf.SizeBytes
		if w > 0 {
			payloadMap["width"] = w
		}
		if h > 0 {
			payloadMap["height"] = h
		}
	case *tg.InputMediaPhoto:
		if err := g.checkMediaAllowed(ctx, me, "image"); err != nil {
			return err
		}
		ip, ok := m.ID.(*tg.InputPhoto)
		if !ok || ip == nil || ip.ID <= 0 {
			return tgerr.New(400, "PHOTO_INVALID")
		}
		mf, err := g.authorizeExistingMediaReuse(ctx, me, "photo", ip.ID, ip.AccessHash, true)
		if err != nil {
			return err
		}
		payloadMap["media_kind"] = "photo"
		payloadMap["file_id"] = mf.FileID
		payloadMap["mime_type"] = mf.MimeType
		payloadMap["size_bytes"] = mf.SizeBytes
		if mf.Width > 0 {
			payloadMap["width"] = mf.Width
		}
		if mf.Height > 0 {
			payloadMap["height"] = mf.Height
		}
	case *tg.InputMediaUploadedDocument:
		mimeType := strings.TrimSpace(m.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		docKind := inferWelcomeDocMediaKind(mimeType, m.Attributes, "")
		if err := g.checkMediaAllowed(ctx, me, docKind); err != nil {
			return err
		}
		thumbIn, _ := m.GetThumb()
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(ctx, me.UID, m.File, thumbIn, "file", mimeType, false, nil, false)
		if err != nil {
			return tgerr.New(400, "MEDIA_INVALID")
		}
		payloadMap["media_kind"] = "document"
		payloadMap["file_id"] = mf.FileID
		payloadMap["file_name"] = mf.FileName
		payloadMap["mime_type"] = mf.MimeType
		payloadMap["size_bytes"] = mf.SizeBytes
		if w > 0 {
			payloadMap["width"] = w
		}
		if h > 0 {
			payloadMap["height"] = h
		}
	case *tg.InputMediaDocument:
		idoc, ok := m.ID.(*tg.InputDocument)
		if !ok || idoc == nil || idoc.ID <= 0 {
			return tgerr.New(400, "DOCUMENT_INVALID")
		}
		mf, err := g.authorizeExistingMediaReuse(ctx, me, "doc", idoc.ID, idoc.AccessHash, true)
		if err != nil {
			return err
		}
		docKind := inferWelcomeDocMediaKind(mf.MimeType, nil, mf.Kind)
		if err := g.checkMediaAllowed(ctx, me, docKind); err != nil {
			return err
		}
		payloadMap["media_kind"] = "document"
		payloadMap["file_id"] = mf.FileID
		payloadMap["file_name"] = mf.FileName
		payloadMap["mime_type"] = mf.MimeType
		payloadMap["size_bytes"] = mf.SizeBytes
		if mf.Width > 0 {
			payloadMap["width"] = mf.Width
		}
		if mf.Height > 0 {
			payloadMap["height"] = mf.Height
		}
	}
	return nil
}

func computeWelcomeHash(msgs []models.GroupWelcomeMessage) int64 {
	h := fnv.New64a()
	for _, m := range msgs {
		_, _ = fmt.Fprintf(h, "%d:%s:%d;", m.MsgSeq, m.PayloadJSON, m.UpdatedAt.UnixNano())
	}
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

func (g *Gateway) deliverWelcomeMessagesOnJoin(ctx context.Context, groupID, targetUID string) {
	if g == nil || g.store == nil || groupID == "" || targetUID == "" {
		return
	}
	var targetUser *models.User
	if u, err := g.store.GetUserByUID(ctx, targetUID); err == nil {
		targetUser = u
	}
	if !g.isFeatureAllowed(ctx, targetUser, "allow_welcome_messages") {
		return
	}
	msgs, err := g.store.ListGroupWelcomeMessages(ctx, groupID)
	if err != nil || len(msgs) == 0 {
		return
	}
	g.pushWelcomeMessagesToUser(ctx, groupID, targetUID, msgs)
	if g.hub != nil {
		for _, wm := range msgs {
			var body map[string]any
			_ = json.Unmarshal([]byte(wm.PayloadJSON), &body)
			if body == nil {
				body = map[string]any{}
			}
			txt, _ := body["text"].(string)
			evPayload, _ := json.Marshal(map[string]any{
				"group_id":         groupID,
				"msg_seq":          wm.MsgSeq,
				"id":               wm.MsgSeq,
				"welcome":          true,
				"welcome_template": false,
				"receiver_uid":     targetUID,
				"payload":          body,
				"text":             txt,
				"entities":         body["entities"],
				"created_by":       wm.CreatedBy,
				"updated_at":       wm.UpdatedAt.UTC().Format(time.RFC3339),
			})
			g.hub.PushToUIDs([]string{targetUID}, wshub.Event{
				Type:        "ephemeral.message",
				ChannelID:   groupID,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     wm.CreatedBy,
				TargetUID:   targetUID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
}

func (g *Gateway) pushWelcomeMessagesToUser(ctx context.Context, groupID, targetUID string, msgs []models.GroupWelcomeMessage) {
	if g == nil || len(msgs) == 0 || targetUID == "" {
		return
	}
	nowSec := int(time.Now().Unix())
	g.pushUpdatesToUsers([]string{targetUID}, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		upds := make([]tg.UpdateClass, 0, len(msgs))
		for _, wm := range msgs {
			upds = append(upds, &tg.UpdateNewEphemeralMessage{
				Message: g.buildTGEphemeralWelcomeMessage(sessCtx, groupID, wm, viewerUID, false),
			})
		}
		var chats []tg.ChatClass
		if grp, err := g.store.GetGroup(sessCtx, groupID); err == nil && grp != nil {
			chats = append(chats, g.mapChannel(sessCtx, grp, viewerUID))
		}
		return &tg.Updates{
			Updates: upds,
			Chats:   chats,
			Date:    nowSec,
		}
	})
}

func (g *Gateway) handleEphemeralGetWelcomeMessages(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralGetWelcomeMessagesRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	msgs, err := g.store.ListGroupWelcomeMessages(r.ctx, grp.GroupID)
	if err != nil {
		return nil, true, tgerr.New(500, "WELCOME_LOAD_FAILED")
	}
	hash := computeWelcomeHash(msgs)
	if req.Hash != 0 && req.Hash == hash {
		return &tg.EphemeralWelcomeMessagesNotModified{}, true, nil
	}
	out := make([]tg.EphemeralMessage, 0, len(msgs))
	for _, wm := range msgs {
		out = append(out, g.buildTGEphemeralWelcomeMessage(r.ctx, grp.GroupID, wm, "", true))
	}
	return &tg.EphemeralWelcomeMessages{
		Hash:     hash,
		Messages: out,
	}, true, nil
}

func (g *Gateway) handleEphemeralSendMessage(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralSendMessageRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	if !g.canManageWelcomeMT(r.ctx, grp, me) {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if err := validateMTProtoMessageAndEntities(req.Message, req.Media != nil, req.Entities); err != nil {
		return nil, true, err
	}
	payloadMap := map[string]any{"text": strings.TrimSpace(req.Message)}
	if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
		payloadMap["entities"] = ents
	}
	if mErr := g.attachWelcomeMediaToPayload(r.ctx, me, req.Media, payloadMap); mErr != nil {
		return nil, true, mErr
	}
	raw, _ := json.Marshal(payloadMap)
	if !req.Welcome {
		// Non-welcome ephemeral message: NEVER mutate group_welcome_messages templates!
		targetUID := ""
		if req.ReceiverID != nil {
			if _, isEmpty := req.ReceiverID.(*tg.InputUserEmpty); !isEmpty {
				uid, _, uErr := g.checkUserAccessHash(r.ctx, me, req.ReceiverID)
				if uErr != nil || uid == "" {
					return nil, true, tgerr.New(400, "USER_ID_INVALID")
				}
				if !g.store.IsGroupMember(r.ctx, grp.GroupID, uid) {
					return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
				}
				targetUID = uid
			}
		}
		ephemeralMsg := models.GroupWelcomeMessage{
			GroupID:     grp.GroupID,
			MsgSeq:      int(time.Now().UnixNano() & 0x7fffffff),
			PayloadJSON: string(raw),
			CreatedBy:   me.UID,
			UpdatedAt:   time.Now().UTC(),
		}
		em := g.buildTGEphemeralWelcomeMessage(r.ctx, grp.GroupID, ephemeralMsg, targetUID, false)
		if targetUID != "" && targetUID != me.UID {
			g.pushUpdatesToUsers([]string{targetUID}, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateNewEphemeralMessage{Message: em}},
					Chats:   []tg.ChatClass{g.mapChannel(sessCtx, grp, targetUID)},
					Date:    int(time.Now().Unix()),
				}
			})
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateNewEphemeralMessage{Message: em}},
			Chats:   []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
			Date:    int(time.Now().Unix()),
		}, true, nil
	}
	existing, _ := g.store.ListGroupWelcomeMessages(r.ctx, grp.GroupID)
	if len(existing) >= models.MaxWelcomeMessagesPerGroup {
		return nil, true, tgerr.New(400, "WELCOME_MESSAGES_TOO_MUCH")
	}
	used := map[int]bool{}
	for _, em := range existing {
		used[em.MsgSeq] = true
	}
	seq := 0
	for cand := 1; cand <= models.MaxWelcomeMessagesPerGroup; cand++ {
		if !used[cand] {
			seq = cand
			break
		}
	}
	if seq == 0 {
		return nil, true, tgerr.New(400, "WELCOME_MESSAGES_TOO_MUCH")
	}
	wm := &models.GroupWelcomeMessage{
		GroupID:     grp.GroupID,
		MsgSeq:      seq,
		PayloadJSON: string(raw),
		CreatedBy:   me.UID,
	}
	if err := g.store.UpsertGroupWelcomeMessage(r.ctx, wm); err != nil {
		return nil, true, tgerr.New(500, "WELCOME_SAVE_FAILED")
	}
	em := g.buildTGEphemeralWelcomeMessage(r.ctx, grp.GroupID, *wm, "", true)
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewEphemeralMessage{Message: em}},
		Chats:   []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
		Date:    int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) handleEphemeralEditMessage(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralEditMessageRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	if !g.canManageWelcomeMT(r.ctx, grp, me) {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if !req.Welcome {
		return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	if req.ID <= 0 || req.ID > models.MaxWelcomeMessagesPerGroup {
		return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	if err := validateMTProtoMessageAndEntities(req.Message, req.Media != nil, req.Entities); err != nil {
		return nil, true, err
	}
	payloadMap := map[string]any{"text": strings.TrimSpace(req.Message)}
	if ents := encodeMessageEntities(req.Entities); len(ents) > 0 {
		payloadMap["entities"] = ents
	}
	if mErr := g.attachWelcomeMediaToPayload(r.ctx, me, req.Media, payloadMap); mErr != nil {
		return nil, true, mErr
	}
	raw, _ := json.Marshal(payloadMap)
	wm := &models.GroupWelcomeMessage{
		GroupID:     grp.GroupID,
		MsgSeq:      req.ID,
		PayloadJSON: string(raw),
		CreatedBy:   me.UID,
	}
	if err := g.store.UpsertGroupWelcomeMessage(r.ctx, wm); err != nil {
		return nil, true, tgerr.New(500, "WELCOME_SAVE_FAILED")
	}
	em := g.buildTGEphemeralWelcomeMessage(r.ctx, grp.GroupID, *wm, "", true)
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateEditEphemeralMessage{Message: em}},
		Chats:   []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
		Date:    int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) handleEphemeralDeleteWelcomeMessage(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralDeleteWelcomeMessageRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	if !g.canManageWelcomeMT(r.ctx, grp, me) {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if err := g.store.DeleteGroupWelcomeMessage(r.ctx, grp.GroupID, req.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
		}
		return nil, true, tgerr.New(500, "WELCOME_DELETE_FAILED")
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) handleEphemeralDeleteAllWelcomeMessages(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralDeleteAllWelcomeMessagesRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	if !g.canManageWelcomeMT(r.ctx, grp, me) {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if err := g.store.DeleteAllGroupWelcomeMessages(r.ctx, grp.GroupID); err != nil {
		return nil, true, tgerr.New(500, "WELCOME_DELETE_FAILED")
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) handleEphemeralDeleteMessage(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_welcome_messages") {
		return nil, true, tgerr.New(403, "WELCOME_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.EphemeralDeleteMessageRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	// ephemeral.deleteMessage only dismisses a single delivered ephemeral message;
	// it MUST NEVER delete group_welcome_messages templates (use ephemeral.deleteWelcomeMessage instead).
	if peer, ok := req.GetPeer(); ok && peer != nil {
		rp, pErr := g.resolveInputPeer(r.ctx, me, peer)
		if pErr != nil {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) || g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID)) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
		}
	}
	return &tg.BoolTrue{}, true, nil
}

// ==================== GAP-02: Member Tags (messages.editChatParticipantRank) ====================

func (g *Gateway) broadcastMTProtoParticipantRank(ctx context.Context, groupID, targetUID, rank string) {
	if g == nil || g.store == nil || groupID == "" || targetUID == "" {
		return
	}
	grp, err := g.store.GetGroup(ctx, groupID)
	if err != nil || grp == nil {
		return
	}
	targetUser, _ := g.store.GetUserByUID(ctx, targetUID)
	chID := g.idMap.GroupID(ctx, g.store, groupID)
	targetTGID := g.idMap.UserID(ctx, g.store, targetUID)
	now := int(time.Now().Unix())
	memberUIDs := g.groupMemberUIDs(ctx, groupID, grp.MemberUIDs)
	g.pushUpdatesToUsers(memberUIDs, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		viewer, _ := g.store.GetUserByUID(sessCtx, viewerUID)
		var targetTG *tg.User
		if targetUser != nil {
			targetTG = g.mapUser(sessCtx, targetUser, viewerUID, viewerUID == targetUID)
		} else {
			targetTG = &tg.User{ID: targetTGID}
		}
		newPart := g.mapChannelParticipant(sessCtx, grp, targetUID, viewer, targetTG)
		upd := &tg.UpdateChannelParticipant{
			ChannelID: chID,
			Date:      now,
			ActorID:   targetTGID,
			UserID:    targetTGID,
		}
		if newPart != nil {
			upd.SetPrevParticipant(newPart)
			upd.SetNewParticipant(newPart)
		}
		var users []tg.UserClass
		if targetUser != nil {
			users = append(users, targetTG)
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Chats:   []tg.ChatClass{g.mapChannel(sessCtx, grp, viewerUID)},
			Users:   users,
			Date:    now,
		}
	})
}

func (g *Gateway) handleMessagesEditChatParticipantRank(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_member_tags") {
		return nil, true, tgerr.New(403, "MEMBER_TAGS_DISABLED_BY_ADMIN")
	}
	var req tg.MessagesEditChatParticipantRankRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
	if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	targetUID := targetRP.TargetID
	isTopAuth := grp.IsActiveOwner(me.UID) || models.IsAdminRole(me.Role)
	canManageRanks := isTopAuth || g.hasGroupAdminRight(r.ctx, grp, me, "manage_ranks") || g.hasGroupAdminRight(r.ctx, grp, me, "change_info")
	if targetUID == me.UID {
		if !canManageRanks {
			if !grp.AllowMemberEditRank {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			if mi, mErr := g.store.GetGroupMemberInfo(r.ctx, grp.GroupID, me.UID); mErr == nil && mi != nil {
				if br, restricted := decodeChatBannedRights(mi.BannedRightsJSON, mi.IsMuted, mi.BannedUntil); restricted && br.EditRank {
					return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
				}
			}
		}
	} else {
		if !canManageRanks {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if !isTopAuth && grp.IsActiveOwner(targetUID) {
			return nil, true, tgerr.New(403, "USER_CREATOR")
		}
	}
	if !g.store.IsGroupMember(r.ctx, grp.GroupID, targetUID) {
		return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
	}
	cleanRank, rErr := api.SanitizeMemberRank(req.Rank)
	if rErr != nil {
		return nil, true, tgerr.New(400, "RANK_INVALID")
	}
	targetUser, _ := g.store.GetUserByUID(r.ctx, targetUID)
	targetTGID := g.idMap.UserID(r.ctx, g.store, targetUID)
	actorTGID := g.idMap.UserID(r.ctx, g.store, me.UID)
	var targetTGForMe *tg.User
	if targetUser != nil {
		targetTGForMe = g.mapUser(r.ctx, targetUser, me.UID, targetUID == me.UID)
	} else {
		targetTGForMe = &tg.User{ID: targetTGID}
	}
	prevPart := g.mapChannelParticipant(r.ctx, grp, targetUID, me, targetTGForMe)
	if err := g.store.SetGroupMemberRank(r.ctx, grp.GroupID, targetUID, cleanRank); err != nil {
		return nil, true, tgerr.New(500, "RANK_UPDATE_FAILED")
	}
	newPart := g.mapChannelParticipant(r.ctx, grp, targetUID, me, targetTGForMe)
	chID := g.idMap.GroupID(r.ctx, g.store, grp.GroupID)
	now := int(time.Now().Unix())
	if g.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"group_id":     grp.GroupID,
			"uid":          targetUID,
			"target_uid":   targetUID,
			"actor_uid":    me.UID,
			"custom_title": cleanRank,
			"custom_rank":  cleanRank,
		})
		g.hub.PushToUIDs(g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs), wshub.Event{
			Type:        "group.member_updated",
			ChannelID:   grp.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     me.UID,
			TargetUID:   targetUID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	upd := &tg.UpdateChannelParticipant{
		ChannelID: chID,
		Date:      now,
		ActorID:   actorTGID,
		UserID:    targetTGID,
	}
	if prevPart != nil {
		upd.SetPrevParticipant(prevPart)
	}
	if newPart != nil {
		upd.SetNewParticipant(newPart)
	}
	memberUIDs := g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs)
	g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		viewer, _ := g.store.GetUserByUID(sessCtx, viewerUID)
		var vTargetTG *tg.User
		if targetUser != nil {
			vTargetTG = g.mapUser(sessCtx, targetUser, viewerUID, viewerUID == targetUID)
		} else {
			vTargetTG = &tg.User{ID: targetTGID}
		}
		vNewPart := g.mapChannelParticipant(sessCtx, grp, targetUID, viewer, vTargetTG)
		vUpd := &tg.UpdateChannelParticipant{
			ChannelID: chID,
			Date:      now,
			ActorID:   actorTGID,
			UserID:    targetTGID,
		}
		if prevPart != nil {
			vUpd.SetPrevParticipant(prevPart)
		}
		if vNewPart != nil {
			vUpd.SetNewParticipant(vNewPart)
		}
		uMap := map[int64]*tg.User{}
		if targetUser != nil {
			uMap[vTargetTG.ID] = vTargetTG
		}
		actorTG := g.mapUser(sessCtx, me, viewerUID, viewerUID == me.UID)
		uMap[actorTG.ID] = actorTG
		return &tg.Updates{
			Updates: []tg.UpdateClass{vUpd},
			Chats:   []tg.ChatClass{g.mapChannel(sessCtx, grp, viewerUID)},
			Users:   mapValuesUsers(uMap),
			Date:    now,
		}
	})
	respUsers := map[int64]*tg.User{}
	if targetUser != nil {
		respUsers[targetTGForMe.ID] = targetTGForMe
	}
	meTG := g.mapUser(r.ctx, me, me.UID, true)
	respUsers[meTG.ID] = meTG
	return &tg.Updates{
		Updates: []tg.UpdateClass{upd},
		Chats:   []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
		Users:   mapValuesUsers(respUsers),
		Date:    now,
	}, true, nil
}

// ==================== GAP-03: Real 2FA SRP & Strict Owner Transfer ====================

func (g *Gateway) handleAccountGetPassword(r *reqCtx) (bin.Encoder, bool, error) {
	var req tg.AccountGetPasswordRequest
	_ = req.Decode(r.buf)

	salt1 := make([]byte, 8)
	salt2 := make([]byte, 16)
	secSalt := make([]byte, 8)
	secRandom := make([]byte, 32)
	if _, err := rand.Read(salt1); err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	if _, err := rand.Read(salt2); err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	if _, err := rand.Read(secSalt); err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	if _, err := rand.Read(secRandom); err != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	pBytes := models.TelegramSRPPrime()
	newAlgo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: salt1,
		Salt2: salt2,
		G:     models.TelegramSRPG,
		P:     pBytes,
	}
	res := &tg.AccountPassword{
		NewAlgo:       newAlgo,
		NewSecureAlgo: &tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000{Salt: secSalt},
		SecureRandom:  secRandom,
	}
	var targetUID string
	if me, err := g.requireAuth(r); err == nil && me != nil {
		targetUID = me.UID
	} else if pendingUID := r.session.getPending2FAUID(); pendingUID != "" {
		targetUID = pendingUID
	}
	if targetUID == "" {
		return res, true, nil
	}
	pw, pErr := g.store.GetUser2FAPassword(r.ctx, targetUID)
	if pErr != nil && !errors.Is(pErr, store.ErrNotFound) {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	if pErr != nil || pw == nil || !pw.Enabled || len(pw.Verifier) == 0 {
		return res, true, nil
	}
	if g.srpCache == nil {
		g.srpCache = models.NewSRPChallengeCache()
	}
	srpID, srpB, cErr := g.srpCache.Issue(pw, 10*time.Minute)
	if cErr != nil {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	res.HasPassword = true
	res.SetCurrentAlgo(&tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: append([]byte(nil), pw.Salt1...),
		Salt2: append([]byte(nil), pw.Salt2...),
		G:     models.TelegramSRPG,
		P:     pBytes,
	})
	res.SetSRPB(srpB)
	res.SetSRPID(srpID)
	if strings.TrimSpace(pw.Hint) != "" {
		res.SetHint(strings.TrimSpace(pw.Hint))
	}
	return res, true, nil
}

func isEmptySRPPassword(pw tg.InputCheckPasswordSRPClass) bool {
	if pw == nil {
		return true
	}
	_, ok := pw.(*tg.InputCheckPasswordEmpty)
	return ok
}

func (g *Gateway) verifyInputCheckPasswordSRP(ctx context.Context, userUID string, pwClass tg.InputCheckPasswordSRPClass) error {
	rec, err := g.store.GetUser2FAPassword(ctx, userUID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return tgerr.New(400, "PASSWORD_MISSING")
		}
		return tgerr.New(500, "INTERNAL")
	}
	if rec == nil || !rec.Enabled || len(rec.Verifier) == 0 {
		return tgerr.New(400, "PASSWORD_MISSING")
	}
	if pwClass == nil {
		return tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	srpIn, ok := pwClass.(*tg.InputCheckPasswordSRP)
	if !ok || srpIn == nil || srpIn.SRPID == 0 || len(srpIn.A) == 0 || len(srpIn.A) > 256 || len(srpIn.M1) != 32 {
		return tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	if g.srpCache == nil {
		return tgerr.New(400, "SRP_ID_INVALID")
	}
	switch g.srpCache.VerifyAndConsumeStatus(userUID, srpIn.SRPID, rec, srpIn.A, srpIn.M1) {
	case models.SRPVerifyOK:
		return nil
	case models.SRPVerifyIDInvalid:
		return tgerr.New(400, "SRP_ID_INVALID")
	default:
		return tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
}

func (g *Gateway) handleAccountGetPasswordSettings(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AccountGetPasswordSettingsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, req.Password); vErr != nil {
		return nil, true, vErr
	}
	return &tg.AccountPasswordSettings{}, true, nil
}

func (g *Gateway) handleAccountUpdatePasswordSettings(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AccountUpdatePasswordSettingsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	// P0-6 / P0-MTP-3: Fail-closed — unconfirmed or missing session MUST NOT change password or kick older devices!
	if _, _, cErr := g.requireConfirmedSession(r.ctx, r.session, me.UID, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN"); cErr != nil {
		return nil, true, cErr
	}

	// Preserve existing FaDianBao login-password-change shim (`Hint == "fdb-change-pw"`) 100% intact!
	if req.NewSettings.Hint == "fdb-change-pw" {
		oldPw := req.NewSettings.Email
		if bcrypt.CompareHashAndPassword([]byte(me.PasswordHash), []byte(oldPw)) != nil {
			return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
		newPw := string(req.NewSettings.NewPasswordHash)
		if len(newPw) < 6 {
			return nil, true, tgerr.New(400, "PASSWORD_TOO_SHORT")
		}
		hashed, err := bcrypt.GenerateFromPassword([]byte(newPw), bcrypt.DefaultCost)
		if err != nil {
			return nil, true, tgerr.New(500, "PASSWORD_UPDATE_FAILED")
		}
		if err := g.store.UpdateUserPasswordHash(r.ctx, me.UID, string(hashed)); err != nil {
			return nil, true, tgerr.New(500, "PASSWORD_UPDATE_FAILED")
		}
		_, _, _, _, _, _, curDBSid := r.session.getClientMeta()
		curPermKey := g.permKeyForAuthKey(r.session.AuthKeyID64)
		if curDBSid == "" && curPermKey != 0 {
			curDBSid = mtSessionIDForPermKey(curPermKey)
		}
		_ = g.store.RevokeOtherSessions(r.ctx, me.UID, curDBSid)
		g.InvalidateAuthCacheForUser(me.UID)
		if g.srpCache != nil {
			g.srpCache.InvalidateUser(me.UID)
		}
		if g.hub != nil {
			g.hub.KickOtherSessions(me.UID, curDBSid, "password_changed")
		}
		g.kickOtherUserSessionsByPermKey(r.ctx, me.UID, curPermKey, r.session)
		g.sendServiceNotification(
			r.ctx,
			me.UID,
			"登录密码已修改",
			"您的发电报账号登录密码已成功修改，其他设备的登录会话已自动下线。\n连接方式：安全加密连接\n\n如非本人操作，请立即联系管理员或重新修改密码并下线异常设备。",
			false,
		)
		return &tg.BoolTrue{}, true, nil
	}

	// Real Telegram 2FA SRP setup / update / disable flow:
	existing, exErr := g.store.GetUser2FAPassword(r.ctx, me.UID)
	if exErr != nil && !errors.Is(exErr, store.ErrNotFound) {
		return nil, true, tgerr.New(500, "INTERNAL")
	}
	hasExisting := exErr == nil && existing != nil && existing.Enabled && len(existing.Verifier) > 0
	if hasExisting {
		if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, req.Password); vErr != nil {
			return nil, true, vErr
		}
	}

	// Non-password settings updates (email-only Flags=1<<1, secure-settings-only Flags=1<<2) have bit 0 clear
	// and MUST preserve any existing 2FA password intact instead of deleting it!
	if !req.NewSettings.Flags.Has(0) && req.NewSettings.NewAlgo == nil && len(req.NewSettings.NewPasswordHash) == 0 {
		if hasExisting || req.NewSettings.Flags.Has(1) || req.NewSettings.Flags.Has(2) {
			return &tg.BoolTrue{}, true, nil
		}
		return nil, true, tgerr.New(400, "NEW_SETTINGS_INVALID")
	}

	// Disabling 2FA ONLY when bit 0 is explicitly set (or NewAlgo is PasswordKdfAlgoUnknown) and NewPasswordHash is empty.
	_, isUnknownAlgo := req.NewSettings.NewAlgo.(*tg.PasswordKdfAlgoUnknown)
	if (req.NewSettings.Flags.Has(0) || isUnknownAlgo) && len(req.NewSettings.NewPasswordHash) == 0 {
		if !hasExisting {
			return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
		if err := g.store.DeleteUser2FAPassword(r.ctx, me.UID); err != nil {
			return nil, true, tgerr.New(500, "PASSWORD_UPDATE_FAILED")
		}
		if g.srpCache != nil {
			g.srpCache.InvalidateUser(me.UID)
		}
		return &tg.BoolTrue{}, true, nil
	}

	algo, ok := req.NewSettings.NewAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
	if !ok || algo == nil {
		return nil, true, tgerr.New(400, "NEW_SETTINGS_INVALID")
	}
	if algo.G != models.TelegramSRPG || !bytes.Equal(algo.P, models.TelegramSRPPrime()) ||
		len(algo.Salt1) < 8 || len(algo.Salt1) > 256 || len(algo.Salt2) < 8 || len(algo.Salt2) > 256 {
		return nil, true, tgerr.New(400, "NEW_SALT_INVALID")
	}
	validVerifier, vErr := models.ValidateTelegramSRPVerifier(req.NewSettings.NewPasswordHash)
	if vErr != nil {
		return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	hint := strings.TrimSpace(req.NewSettings.Hint)
	if utf8.RuneCountInString(hint) > 64 {
		hint = models.TruncateRunes(hint, 64)
	}
	rec := &models.User2FAPassword{
		UserUID:  me.UID,
		Salt1:    append([]byte(nil), algo.Salt1...),
		Salt2:    append([]byte(nil), algo.Salt2...),
		Verifier: validVerifier,
		Hint:     hint,
		Enabled:  true,
	}
	if err := g.store.UpsertUser2FAPassword(r.ctx, rec); err != nil {
		return nil, true, tgerr.New(500, "PASSWORD_UPDATE_FAILED")
	}
	if g.srpCache != nil {
		g.srpCache.InvalidateUser(me.UID)
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) handleMessagesEditChatCreator(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.MessagesEditChatCreatorRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	// iOS preflight sends InputPeerEmpty + InputCheckPasswordEmpty before showing confirmation/2FA prompt.
	if isEmptySRPPassword(req.Password) {
		if _, isEmptyPeer := req.Peer.(*tg.InputPeerEmpty); isEmptyPeer || req.Peer == nil {
			if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, req.Password); vErr != nil {
				return nil, true, vErr
			}
			return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	return g.executeMTProtoEditCreator(r, me, rp.TargetID, req.UserID, req.Password)
}

func (g *Gateway) handleChannelsEditCreatorLegacy(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := r.buf.ConsumeID(channelsEditCreatorLegacyTypeID); err != nil {
		return nil, true, err
	}
	chIn, err := tg.DecodeInputChannel(r.buf)
	if err != nil {
		return nil, true, err
	}
	userIn, err := tg.DecodeInputUser(r.buf)
	if err != nil {
		return nil, true, err
	}
	pwIn, err := tg.DecodeInputCheckPasswordSRP(r.buf)
	if err != nil {
		return nil, true, err
	}
	// Android basic-group preflight sends InputChannelEmpty + InputCheckPasswordEmpty.
	if isEmptySRPPassword(pwIn) {
		if _, isEmptyCh := chIn.(*tg.InputChannelEmpty); isEmptyCh || chIn == nil {
			if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, pwIn); vErr != nil {
				return nil, true, vErr
			}
			return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
	}
	ic, ok := chIn.(*tg.InputChannel)
	if !ok {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
	return g.executeMTProtoEditCreator(r, me, gid, userIn, pwIn)
}

func (g *Gateway) executeMTProtoEditCreator(r *reqCtx, me *models.User, gid string, userIn tg.InputUserClass, pwIn tg.InputCheckPasswordSRPClass) (bin.Encoder, bool, error) {
	grp, err := g.store.GetGroup(r.ctx, gid)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !grp.IsActiveOwner(me.UID) {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, gid, me.UID) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	// Windows preflight sends valid Peer + InputUserEmpty + InputCheckPasswordEmpty.
	if isEmptySRPPassword(pwIn) {
		if _, isEmptyUser := userIn.(*tg.InputUserEmpty); isEmptyUser || userIn == nil {
			if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, pwIn); vErr != nil {
				return nil, true, vErr
			}
			return nil, true, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
	}
	targetUID, _, uErr := g.checkUserAccessHash(r.ctx, me, userIn)
	if uErr != nil || targetUID == "" {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	if grp.IsActiveOwner(targetUID) {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	if !g.store.IsGroupMember(r.ctx, gid, targetUID) || g.store.IsGroupBanned(r.ctx, gid, targetUID) {
		return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
	}
	// Strict 2FA SRP enforcement (Contract C):
	// - No 2FA enabled -> 400 PASSWORD_MISSING
	// - 2FA enabled & empty/invalid SRP -> 400 PASSWORD_HASH_INVALID
	if vErr := g.verifyInputCheckPasswordSRP(r.ctx, me.UID, pwIn); vErr != nil {
		return nil, true, vErr
	}
	oldOwnerUID := grp.OwnerUID
	if err := g.store.TransferGroupOwner(r.ctx, gid, oldOwnerUID, targetUID); err != nil {
		return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
	}
	_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
		GroupID:   gid,
		ActorUID:  me.UID,
		Action:    "change_creator",
		TargetUID: targetUID,
		PrevValue: oldOwnerUID,
		NewValue:  targetUID,
	})
	svcAudit, chPts := g.emitMTProtoCreatorServiceMessage(r.ctx, r.session.key(), gid, me.UID, targetUID, "change_creator")
	updatedGrp, _ := g.store.GetGroup(r.ctx, gid)
	if updatedGrp == nil {
		updatedGrp = grp
	}
	g.broadcastChannelUpdateWithTarget(r.ctx, updatedGrp, targetUID)
	ch := g.mapChannel(r.ctx, updatedGrp, me.UID)
	upds := []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}}
	var users []tg.UserClass
	if svcAudit != nil {
		svcMsg, svcUsers, _ := g.mapAuditMessageClass(r.ctx, svcAudit, me.UID)
		upds = append(upds, &tg.UpdateNewChannelMessage{
			Message:  svcMsg,
			Pts:      chPts,
			PtsCount: 1,
		})
		users = append(users, svcUsers...)
	}
	return &tg.Updates{
		Updates: upds,
		Chats:   []tg.ChatClass{ch},
		Users:   users,
		Date:    int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) emitMTProtoCreatorServiceMessage(ctx context.Context, originSK sessionKey, groupID, actorUID, newCreatorUID, serviceAction string) (*models.AuditMessage, int) {
	if g == nil || g.store == nil || groupID == "" || newCreatorUID == "" {
		return nil, 0
	}
	now := time.Now().UTC()
	msgID := uuid.NewString()
	tgMsgID := g.idMap.MsgID(msgID)
	text := "群主权限已转让"
	if serviceAction == "new_creator_pending" {
		text = "原群主已退群，7 天后群主权限将自动移交"
	}
	payloadMap := map[string]any{
		"type":            models.MsgTypeService,
		"message_id":      msgID,
		"tg_msg_id":       tgMsgID,
		"from_uid":        actorUID,
		"service_action":  serviceAction,
		"new_creator_uid": newCreatorUID,
		"text":            text,
		"sent_at":         now.Format(time.RFC3339),
	}
	raw, _ := json.Marshal(payloadMap)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   groupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     actorUID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(raw),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	}
	_ = g.store.SaveAuditMessage(ctx, audit)
	chPts := g.logChannelPtsMessage(ctx, groupID, "new_message", audit)
	g.markOriginSession(msgID, originSK, chPts)
	if g.hub != nil {
		_ = g.hub.SendMessage(ctx, actorUID, groupID, models.ChannelTypeGroup, raw)
	} else {
		memberUIDs := g.groupMemberUIDs(ctx, groupID, nil)
		g.pushUpdatesToUsers(memberUIDs, originSK, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			svcMsg, svcUsers, svcChats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateNewChannelMessage{
						Message:  svcMsg,
						Pts:      chPts,
						PtsCount: 1,
					},
				},
				Users: svcUsers,
				Chats: svcChats,
				Date:  int(now.Unix()),
			}
		})
	}
	return audit, chPts
}

// ==================== GAP-04: Super Polls Add/Delete Answers ====================

func (g *Gateway) broadcastMTProtoPollUpdated(ctx context.Context, poll *models.Poll) {
	if g == nil || poll == nil {
		return
	}
	var targets []string
	if poll.ChannelType == models.ChannelTypeGroup {
		targets = g.groupMemberUIDs(ctx, poll.ChannelID, nil)
	} else if strings.HasPrefix(poll.ChannelID, "p:") {
		parts := strings.Split(poll.ChannelID, ":")
		if len(parts) == 3 {
			if parts[1] != "" {
				targets = append(targets, parts[1])
			}
			if parts[2] != "" && parts[2] != parts[1] {
				targets = append(targets, parts[2])
			}
		}
	}
	if len(targets) == 0 {
		return
	}
	nowSec := int(time.Now().Unix())
	g.pushUpdatesToUsers(targets, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		tp, tr := g.mapPoll(sessCtx, poll, viewerUID)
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

func (g *Gateway) resolvePollFromMsg(ctx context.Context, me *models.User, peer tg.InputPeerClass, tgMsgID int) (*models.AuditMessage, *models.Poll, error) {
	rp, err := g.resolveInputPeer(ctx, me, peer)
	if err != nil {
		return nil, nil, err
	}
	if !models.IsAdminRole(me.Role) {
		if !g.canAccessChannel(ctx, me.UID, rp.ChannelKey, rp.ChannelType) ||
			(rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupBanned(ctx, rp.ChannelKey, me.UID)) {
			return nil, nil, tgerr.New(403, "CHANNEL_PRIVATE")
		}
	}
	goMsgID := g.idMap.ResolveGoMsgID(tgMsgID)
	if goMsgID == "" {
		return nil, nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	audit, err := g.store.GetAuditMessage(ctx, goMsgID)
	if err != nil || audit == nil || audit.ChannelID != rp.ChannelKey || audit.ChannelType != rp.ChannelType {
		return nil, nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (audit.IsRecalled || g.isAuditHiddenForViewer(ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
		return nil, nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	p, err := g.resolveBoundAuditPoll(ctx, audit, nil)
	if err != nil || p == nil {
		return nil, nil, tgerr.New(400, "MESSAGE_POLL_INVALID")
	}
	return audit, p, nil
}

func (g *Gateway) handleMessagesAddPollAnswer(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_poll_extensions") {
		return nil, true, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
	}
	if me.IsMuted(time.Now()) {
		return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	var req tg.MessagesAddPollAnswerRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	audit, p, err := g.resolvePollFromMsg(r.ctx, me, req.Peer, req.MsgID)
	if err != nil {
		return nil, true, err
	}
	pollCanonCh := mtprotoPollCanonicalChannelID(p)
	isMgr := p.CreatorUID == me.UID || models.IsAdminRole(me.Role) ||
		(p.ChannelType == models.ChannelTypeGroup && pollCanonCh != "" && g.store.IsGroupAdminOrOwner(r.ctx, pollCanonCh, me.UID))
	if !p.OpenAnswers && !isMgr {
		return nil, true, tgerr.New(403, "POLL_ANSWERS_FORBIDDEN")
	}
	var rawOptText string
	var optEntities []tg.MessageEntityClass
	var linkURL string
	var mediaHasLink bool
	switch pa := req.Answer.(type) {
	case *tg.PollAnswer:
		rawOptText = pa.Text.Text
		optEntities = pa.Text.Entities
		if m, ok := pa.GetMedia(); ok && m != nil {
			if wp, okW := m.(*tg.MessageMediaWebPage); okW {
				mediaHasLink = true
				if web, okWeb := wp.Webpage.(*tg.WebPage); okWeb && strings.TrimSpace(web.URL) != "" {
					u := strings.TrimSpace(web.URL)
					if !api.ValidateTextURLScheme(u) {
						return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
					}
					linkURL = u
				}
			}
		}
	case *tg.InputPollAnswer:
		rawOptText = pa.Text.Text
		optEntities = pa.Text.Entities
		if m, ok := pa.GetMedia(); ok && m != nil {
			switch mm := m.(type) {
			case *tg.InputMediaWebPage:
				mediaHasLink = true
				if u := strings.TrimSpace(mm.URL); u != "" {
					if !api.ValidateTextURLScheme(u) {
						return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
					}
					linkURL = u
				}
			case *tg.InputMediaPhotoExternal:
				mediaHasLink = true
				if u := strings.TrimSpace(mm.URL); u != "" && !api.ValidateTextURLScheme(u) {
					return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
				}
			case *tg.InputMediaDocumentExternal:
				mediaHasLink = true
				if u := strings.TrimSpace(mm.URL); u != "" && !api.ValidateTextURLScheme(u) {
					return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
				}
			}
		}
	}
	if vErr := validateMTProtoMessageAndEntities(rawOptText, false, optEntities); vErr != nil {
		return nil, true, vErr
	}
	optText := strings.TrimSpace(rawOptText)
	if optText == "" {
		return nil, true, tgerr.New(400, "POLL_ANSWER_EMPTY")
	}
	if utf8.RuneCountInString(optText) > 200 {
		return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
	}
	if linkURL == "" {
		for _, ent := range optEntities {
			if tu, ok := ent.(*tg.MessageEntityTextURL); ok && strings.TrimSpace(tu.URL) != "" {
				linkURL = strings.TrimSpace(tu.URL)
				break
			}
		}
	}
	if p.ChannelType == models.ChannelTypeGroup && !models.IsAdminRole(me.Role) {
		pollRP := &resolvedPeer{
			ChannelKey:  pollCanonCh,
			ChannelType: models.ChannelTypeGroup,
			TargetID:    pollCanonCh,
		}
		if sErr := g.checkCanSendBase(r.ctx, me, pollRP); sErr != nil {
			return nil, true, sErr
		}
		optionHasLink := mediaHasLink || linkURL != "" || messageHasLinkOrTextURL(rawOptText, optEntities) || api.TextOrEntitiesContainURL(rawOptText, nil)
		if gErr := g.checkGroupGranularMediaAllowed(r.ctx, me, pollRP, "poll", optionHasLink); gErr != nil {
			return nil, true, gErr
		}
	}
	now := time.Now().UTC()
	optEntitiesJSON := ""
	if encodedEnts := encodeMessageEntities(optEntities); len(encodedEnts) > 0 {
		if b, mErr := json.Marshal(encodedEnts); mErr == nil {
			optEntitiesJSON = string(b)
		}
	}
	updated, err := g.store.AddPollOption(r.ctx, p.PollID, models.PollOption{
		Text:         optText,
		AddedBy:      me.UID,
		AddedAt:      &now,
		LinkURL:      linkURL,
		EntitiesJSON: optEntitiesJSON,
	}, api.MaxPollOptions)
	if err != nil {
		if errors.Is(err, store.ErrPollClosed) {
			return nil, true, tgerr.New(400, "MESSAGE_POLL_CLOSED")
		}
		return nil, true, tgerr.New(400, "POLL_ANSWERS_TOO_MUCH")
	}
	g.markOriginSession("poll:"+p.PollID, r.session.key(), 0)
	if g.hub != nil {
		targetID := audit.ChannelID
		if audit.ChannelType == models.ChannelTypePerson {
			targetID = peerUIDFromAuditKey(me.UID, audit.ChannelID)
		}
		if targetID != "" {
			cmd, _ := json.Marshal(map[string]any{
				"type":    models.MsgTypePollVote,
				"poll_id": p.PollID,
				"poll":    models.SanitizePollForViewer(updated, "", ""),
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, targetID, audit.ChannelType, cmd)
			isClosed := updated.IsClosed || (updated.CloseDate != nil && !updated.CloseDate.IsZero() && !time.Now().Before(*updated.CloseDate))
			if updated.HideResultsUntilClose && !isClosed && updated.CreatorUID != "" {
				creatorCmd, _ := json.Marshal(map[string]any{
					"type":     models.MsgTypePollVote,
					"poll_id":  p.PollID,
					"only_uid": updated.CreatorUID,
					"poll":     models.SanitizePollForViewer(updated, updated.CreatorUID, ""),
				})
				g.hub.PushToUIDs([]string{updated.CreatorUID}, wshub.Event{
					Type:        "message.event",
					ChannelID:   targetID,
					ChannelType: audit.ChannelType,
					FromUID:     me.UID,
					TargetUID:   updated.CreatorUID,
					Payload:     creatorCmd,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		}
	} else {
		g.broadcastMTProtoPollUpdated(r.ctx, updated)
	}
	tp, tr := g.mapPoll(r.ctx, updated, me.UID)
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessagePoll{PollID: tp.ID, Poll: *tp, Results: *tr},
		},
		Date: int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) handleMessagesDeletePollAnswer(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_poll_extensions") {
		return nil, true, tgerr.New(403, "POLL_EXTENSIONS_DISABLED_BY_ADMIN")
	}
	var req tg.MessagesDeletePollAnswerRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	audit, p, err := g.resolvePollFromMsg(r.ctx, me, req.Peer, req.MsgID)
	if err != nil {
		return nil, true, err
	}
	optIdx, cErr := strconv.Atoi(string(req.Option))
	if cErr != nil || optIdx < 0 {
		return nil, true, tgerr.New(400, "OPTION_INVALID")
	}
	pollCanonCh := mtprotoPollCanonicalChannelID(p)
	canDel := p.CreatorUID == me.UID || models.IsAdminRole(me.Role) ||
		(p.ChannelType == models.ChannelTypeGroup && pollCanonCh != "" && g.store.IsGroupAdminOrOwner(r.ctx, pollCanonCh, me.UID))
	if !canDel {
		for _, opt := range p.Options {
			if opt.Index == optIdx && opt.AddedBy == me.UID {
				canDel = true
				break
			}
		}
	}
	if !canDel {
		return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}
	updated, err := g.store.DeletePollOption(r.ctx, p.PollID, optIdx)
	if err != nil {
		if errors.Is(err, store.ErrPollClosed) {
			return nil, true, tgerr.New(400, "MESSAGE_POLL_CLOSED")
		}
		return nil, true, tgerr.New(400, "OPTION_INVALID")
	}
	g.markOriginSession("poll:"+p.PollID, r.session.key(), 0)
	if g.hub != nil {
		targetID := audit.ChannelID
		if audit.ChannelType == models.ChannelTypePerson {
			targetID = peerUIDFromAuditKey(me.UID, audit.ChannelID)
		}
		if targetID != "" {
			cmd, _ := json.Marshal(map[string]any{
				"type":    models.MsgTypePollVote,
				"poll_id": p.PollID,
				"poll":    models.SanitizePollForViewer(updated, "", ""),
			})
			_ = g.hub.SendMessage(r.ctx, me.UID, targetID, audit.ChannelType, cmd)
			isClosed := updated.IsClosed || (updated.CloseDate != nil && !updated.CloseDate.IsZero() && !time.Now().Before(*updated.CloseDate))
			if updated.HideResultsUntilClose && !isClosed && updated.CreatorUID != "" {
				creatorCmd, _ := json.Marshal(map[string]any{
					"type":     models.MsgTypePollVote,
					"poll_id":  p.PollID,
					"only_uid": updated.CreatorUID,
					"poll":     models.SanitizePollForViewer(updated, updated.CreatorUID, ""),
				})
				g.hub.PushToUIDs([]string{updated.CreatorUID}, wshub.Event{
					Type:        "message.event",
					ChannelID:   targetID,
					ChannelType: audit.ChannelType,
					FromUID:     me.UID,
					TargetUID:   updated.CreatorUID,
					Payload:     creatorCmd,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		}
	} else {
		g.broadcastMTProtoPollUpdated(r.ctx, updated)
	}
	tp, tr := g.mapPoll(r.ctx, updated, me.UID)
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessagePoll{PollID: tp.ID, Poll: *tp, Results: *tr},
		},
		Date: int(time.Now().Unix()),
	}, true, nil
}

// ==================== GAP-06: Admin Delete Participant Reactions ====================

func (g *Gateway) handleMessagesDeleteParticipantReaction(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_reactions") {
		return nil, true, tgerr.New(403, "REACTIONS_DISABLED_BY_ADMIN")
	}
	var req tg.MessagesDeleteParticipantReactionRequest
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
	targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
	if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	if targetRP.TargetID != me.UID && !models.IsAdminRole(me.Role) {
		if rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		grp, _ := g.store.GetGroup(r.ctx, rp.TargetID)
		if grp == nil || !g.hasGroupAdminRight(r.ctx, grp, me, "delete_messages") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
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
	if err := g.store.RemoveUserMessageReaction(r.ctx, goMsgID, targetRP.TargetID, ""); err != nil {
		return nil, true, tgerr.New(500, "REACTION_DELETE_FAILED")
	}
	reactions, _ := g.store.GetReactions(r.ctx, goMsgID)
	upd := g.buildMTProtoReactionUpdate(r.ctx, rp, me.UID, req.MsgID, reactions, me.UID)
	g.pushReactionUpdateToChannel(r.ctx, r.session.key(), rp, me.UID, req.MsgID, reactions)
	if g.hub != nil {
		evPayload, _ := json.Marshal(map[string]any{
			"message_id":   goMsgID,
			"reactions":    reactions,
			"operator_uid": me.UID,
			"removed_uid":  targetRP.TargetID,
		})
		var wsTargets []string
		if rp.ChannelType == models.ChannelTypeGroup {
			wsTargets = g.groupMemberUIDs(r.ctx, rp.TargetID, nil)
		} else {
			wsTargets = []string{me.UID}
			if rp.TargetID != "" && rp.TargetID != me.UID {
				wsTargets = append(wsTargets, rp.TargetID)
			}
		}
		g.hub.PushToUIDs(wsTargets, wshub.Event{
			Type:        "message.reactions_updated",
			ChannelID:   rp.TargetID,
			ChannelType: rp.ChannelType,
			FromUID:     me.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{upd},
		Date:    int(time.Now().Unix()),
	}, true, nil
}

func (g *Gateway) handleMessagesDeleteParticipantReactions(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_reactions") {
		return nil, true, tgerr.New(403, "REACTIONS_DISABLED_BY_ADMIN")
	}
	var req tg.MessagesDeleteParticipantReactionsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil || rp.ChannelType != models.ChannelTypeGroup {
		return nil, true, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
	if err != nil || grp == nil {
		return nil, true, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
	}
	targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
	if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	if targetRP.TargetID != me.UID && !models.IsAdminRole(me.Role) {
		if !g.hasGroupAdminRight(r.ctx, grp, me, "delete_messages") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
	}
	affected, err := g.store.RemoveUserChannelReactions(r.ctx, grp.GroupID, models.ChannelTypeGroup, targetRP.TargetID)
	if err != nil {
		return nil, true, tgerr.New(500, "REACTION_DELETE_FAILED")
	}
	for _, goMsgID := range affected {
		reactions, _ := g.store.GetReactions(r.ctx, goMsgID)
		tgMsgID := g.idMap.MsgID(goMsgID)
		g.pushReactionUpdateToChannel(r.ctx, sessionKey{}, rp, me.UID, tgMsgID, reactions)
		if g.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"message_id":   goMsgID,
				"reactions":    reactions,
				"operator_uid": me.UID,
				"removed_uid":  targetRP.TargetID,
			})
			g.hub.PushToUIDs(g.groupMemberUIDs(r.ctx, grp.GroupID, grp.MemberUIDs), wshub.Event{
				Type:        "message.reactions_updated",
				ChannelID:   grp.GroupID,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     me.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) buildMTProtoReactionUpdate(ctx context.Context, rp *resolvedPeer, actorUID string, tgMsgID int, reactions map[string][]string, viewerUID string) *tg.UpdateMessageReactions {
	var peer tg.PeerClass
	if rp.ChannelType == models.ChannelTypeGroup {
		peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(ctx, g.store, rp.TargetID)}
	} else {
		peerUID := rp.TargetID
		if viewerUID != "" && viewerUID == rp.TargetID && actorUID != "" {
			peerUID = actorUID
		}
		peer = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, peerUID)}
	}
	results := make([]tg.ReactionCount, 0, len(reactions))
	for emo, uids := range reactions {
		if len(uids) == 0 {
			continue
		}
		rc := tg.ReactionCount{
			Reaction: decodeReactionKeyR27(emo),
			Count:    len(uids),
		}
		for i, u := range uids {
			if u == viewerUID {
				rc.SetChosenOrder(i)
				break
			}
		}
		results = append(results, rc)
	}
	return &tg.UpdateMessageReactions{
		Peer:      peer,
		MsgID:     tgMsgID,
		Reactions: tg.MessageReactions{Results: results},
	}
}

func (g *Gateway) pushReactionUpdateToChannel(ctx context.Context, excludeSK sessionKey, rp *resolvedPeer, actorUID string, tgMsgID int, reactions map[string][]string) {
	var targets []string
	if rp.ChannelType == models.ChannelTypeGroup {
		targets = g.groupMemberUIDs(ctx, rp.TargetID, nil)
	} else {
		if rp.TargetID != "" {
			targets = append(targets, rp.TargetID)
		}
		if actorUID != "" && actorUID != rp.TargetID {
			targets = append(targets, actorUID)
		}
	}
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers(targets, excludeSK, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		return &tg.Updates{
			Updates: []tg.UpdateClass{g.buildMTProtoReactionUpdate(sessCtx, rp, actorUID, tgMsgID, reactions, viewerUID)},
			Date:    now,
		}
	})
}

// ==================== GAP-08: Group Call Live Comments ====================

func (g *Gateway) allowMTGroupCallCommentRate(uid string) bool {
	g.mtGroupCallCommentRateMu.Lock()
	defer g.mtGroupCallCommentRateMu.Unlock()
	if g.mtGroupCallCommentRate == nil {
		g.mtGroupCallCommentRate = make(map[string][]time.Time)
	}
	now := time.Now()
	cutoff := now.Add(-10 * time.Second)
	kept := pruneTimestamps(g.mtGroupCallCommentRate[uid], cutoff)
	if len(kept) >= 10 {
		g.mtGroupCallCommentRate[uid] = kept
		return false
	}
	g.mtGroupCallCommentRate[uid] = append(kept, now)
	return true
}

func (g *Gateway) buildTGGroupCallMessage(ctx context.Context, msg *models.GroupCallMessage) tg.GroupCallMessage {
	var rawEnts []any
	if strings.TrimSpace(msg.EntitiesJSON) != "" && msg.EntitiesJSON != "[]" {
		_ = json.Unmarshal([]byte(msg.EntitiesJSON), &rawEnts)
	}
	return tg.GroupCallMessage{
		FromAdmin: msg.FromAdmin,
		ID:        msg.ID,
		FromID:    &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, msg.FromUID)},
		Date:      int(msg.CreatedAt.Unix()),
		Message: tg.TextWithEntities{
			Text:     msg.MessageText,
			Entities: decodeMessageEntities(rawEnts),
		},
	}
}

func (g *Gateway) broadcastMTProtoGroupCallComment(ctx context.Context, callID, groupID string, msg *models.GroupCallMessage) {
	if g == nil || msg == nil {
		return
	}
	gc, err := g.store.GetGroupCall(ctx, callID)
	if err != nil || gc == nil {
		return
	}
	msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
	g.groupCallsMu.Lock()
	meta := g.ensureGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	g.groupCallsMu.Unlock()

	memberUIDs := g.groupMemberUIDs(ctx, groupID, nil)
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers(memberUIDs, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		var users []tg.UserClass
		if u, uErr := g.store.GetUserByUID(sessCtx, msg.FromUID); uErr == nil && u != nil {
			users = append(users, g.mapUser(sessCtx, u, viewerUID, u.UID == viewerUID))
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallMessage{
					Call:    inCall,
					Message: g.buildTGGroupCallMessage(sessCtx, msg),
				},
			},
			Users: users,
			Date:  now,
		}
	})
}

func (g *Gateway) broadcastMTProtoGroupCallCommentDeleted(ctx context.Context, callID, groupID string, ids []int) {
	if g == nil || len(ids) == 0 {
		return
	}
	gc, err := g.store.GetGroupCall(ctx, callID)
	if err != nil || gc == nil {
		return
	}
	msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
	g.groupCallsMu.Lock()
	meta := g.ensureGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	g.groupCallsMu.Unlock()

	memberUIDs := g.groupMemberUIDs(ctx, groupID, nil)
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers(memberUIDs, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateDeleteGroupCallMessages{
					Call:     inCall,
					Messages: ids,
				},
			},
			Date: now,
		}
	})
}

func isActiveGroupCallParticipant(gc *models.GroupCall, uid string) bool {
	if gc == nil || uid == "" {
		return false
	}
	for _, p := range gc.Participants {
		if p.UID == uid {
			return true
		}
	}
	return false
}

func (g *Gateway) handlePhoneSendGroupCallMessage(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
		return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_group_call_comments") {
		return nil, true, tgerr.New(403, "GROUPCALL_MESSAGES_DISABLED_BY_ADMIN")
	}
	if !models.IsAdminRole(me.Role) && me.IsMuted(time.Now()) {
		return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	}
	var req tg.PhoneSendGroupCallMessageRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
	if err != nil {
		return nil, true, err
	}
	grp, gErr := g.store.GetGroup(r.ctx, gc.GroupID)
	if gErr != nil || grp == nil {
		return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
	}
	if !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
		return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
	}
	if !isActiveGroupCallParticipant(gc, me.UID) {
		return nil, true, tgerr.New(403, "GROUPCALL_JOIN_MISSING")
	}
	g.groupCallsMu.RLock()
	callMsgsEnabled := meta.MessagesEnabled
	g.groupCallsMu.RUnlock()
	if !callMsgsEnabled {
		return nil, true, tgerr.New(403, "GROUPCALL_MESSAGES_DISABLED")
	}
	if !g.isGroupManager(r.ctx, grp, me) {
		if grp.IsMutedAll || g.store.IsGroupMemberMuted(r.ctx, grp.GroupID, me.UID) {
			return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		if defBR, hasDef := decodeChatBannedRights(grp.DefaultBannedRightsJSON, grp.IsMutedAll, nil); hasDef && (defBR.SendMessages || defBR.SendPlain) {
			return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
		if info, mErr := g.store.GetGroupMemberInfo(r.ctx, grp.GroupID, me.UID); mErr == nil && info != nil {
			if mbr, hasM := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); hasM && (mbr.SendMessages || mbr.SendPlain) {
				return nil, true, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
			}
		}
	}
	if !g.allowMTGroupCallCommentRate(me.UID) {
		return nil, true, tgerr.New(420, "FLOOD_WAIT_10")
	}
	text := strings.TrimSpace(req.Message.Text)
	if text == "" {
		return nil, true, tgerr.New(400, "MESSAGE_EMPTY")
	}
	if utf8.RuneCountInString(text) > 256 {
		return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
	}
	if err := validateMTProtoMessageAndEntities(text, false, req.Message.Entities); err != nil {
		return nil, true, err
	}
	entJSON := "[]"
	if ents := encodeMessageEntities(req.Message.Entities); len(ents) > 0 {
		if raw, mErr := json.Marshal(ents); mErr == nil {
			entJSON = string(raw)
		}
	}
	fromAdmin := models.IsAdminRole(me.Role) || g.isGroupManager(r.ctx, grp, me)
	msg := &models.GroupCallMessage{
		CallID:       gc.CallID,
		GroupID:      gc.GroupID,
		FromUID:      me.UID,
		FromAdmin:    fromAdmin,
		MessageText:  text,
		EntitiesJSON: entJSON,
		CreatedAt:    time.Now().UTC(),
	}
	if err := g.store.CreateGroupCallMessage(r.ctx, msg); err != nil {
		return nil, true, tgerr.New(500, "GROUPCALL_MESSAGE_FAILED")
	}
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	tgMsg := g.buildTGGroupCallMessage(r.ctx, msg)
	now := int(time.Now().Unix())
	memberUIDs := g.groupMemberUIDs(r.ctx, gc.GroupID, nil)
	if g.hub != nil {
		evPayload, _ := json.Marshal(map[string]any{
			"call_id":  gc.CallID,
			"group_id": gc.GroupID,
			"comment":  msg,
		})
		g.hub.PushToUIDs(memberUIDs, wshub.Event{
			Type:        "group_call.comment",
			ChannelID:   gc.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     me.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateGroupCallMessage{Call: inCall, Message: tgMsg}},
			Users:   []tg.UserClass{g.mapUser(sessCtx, me, viewerUID, me.UID == viewerUID)},
			Date:    now,
		}
	})
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateGroupCallMessage{Call: inCall, Message: tgMsg}},
		Users:   []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
		Date:    now,
	}, true, nil
}

func (g *Gateway) handlePhoneDeleteGroupCallMessages(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
		return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
	}
	if !g.isFeatureAllowed(r.ctx, me, "allow_group_call_comments") {
		return nil, true, tgerr.New(403, "GROUPCALL_MESSAGES_DISABLED_BY_ADMIN")
	}
	var req tg.PhoneDeleteGroupCallMessagesRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
	if err != nil {
		return nil, true, err
	}
	grp, gErr := g.store.GetGroup(r.ctx, gc.GroupID)
	if (gErr != nil || grp == nil) && !models.IsAdminRole(me.Role) {
		return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
	}
	isActiveMember := grp != nil && g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) && !g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)
	isMgr := models.IsAdminRole(me.Role) || (gc.CreatorUID == me.UID && isActiveMember) || (grp != nil && isActiveMember && g.isGroupManager(r.ctx, grp, me))
	if !isMgr {
		if !isActiveMember {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		for _, id := range req.Messages {
			item, gErr := g.store.GetGroupCallMessageByID(r.ctx, gc.CallID, id)
			if gErr != nil || item == nil || item.FromUID != me.UID {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
	}
	deleted, err := g.store.DeleteGroupCallMessages(r.ctx, gc.CallID, req.Messages)
	if err != nil {
		return nil, true, tgerr.New(500, "GROUPCALL_MESSAGE_DELETE_FAILED")
	}
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	now := int(time.Now().Unix())
	memberUIDs := g.groupMemberUIDs(r.ctx, gc.GroupID, nil)
	if g.hub != nil && len(deleted) > 0 {
		evPayload, _ := json.Marshal(map[string]any{
			"call_id":     gc.CallID,
			"group_id":    gc.GroupID,
			"comment_ids": deleted,
		})
		g.hub.PushToUIDs(memberUIDs, wshub.Event{
			Type:        "group_call.comment_deleted",
			ChannelID:   gc.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     me.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	upd := &tg.UpdateDeleteGroupCallMessages{Call: inCall, Messages: deleted}
	g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.Updates{Updates: []tg.UpdateClass{upd}, Date: now}
	})
	return &tg.Updates{
		Updates: []tg.UpdateClass{upd},
		Date:    now,
	}, true, nil
}

// ==================== GAP-09: Suggest Friend Birthday ====================

func (g *Gateway) handleUsersSuggestBirthday(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.UsersSuggestBirthdayRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	targetUID, _, uErr := g.checkUserAccessHash(r.ctx, me, req.ID)
	if uErr != nil || targetUID == "" || targetUID == me.UID || models.IsSystemUser(targetUID, "") {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	targetUser, uErr := g.store.GetUserByUID(r.ctx, targetUID)
	if uErr != nil || targetUser == nil || models.IsSystemUser(targetUser.UID, targetUser.Role) || targetUser.Status != "active" || targetUser.IsFrozen() {
		return nil, true, tgerr.New(400, "USER_ID_INVALID")
	}
	rp := &resolvedPeer{
		ChannelKey:  auditChannelKey(me.UID, targetUID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		TargetID:    targetUID,
	}
	if sErr := g.checkCanSendBase(r.ctx, me, rp); sErr != nil {
		return nil, true, sErr
	}
	if g.store.IsBlocked(r.ctx, targetUID, me.UID) || g.store.IsBlocked(r.ctx, me.UID, targetUID) {
		return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
	}
	year, _ := req.Birthday.GetYear()
	if err := api.ValidateBirthdayDate(req.Birthday.Day, req.Birthday.Month, year); err != nil {
		return nil, true, tgerr.New(400, "BIRTHDAY_INVALID")
	}
	bdayMap := map[string]any{"day": req.Birthday.Day, "month": req.Birthday.Month}
	bdayText := fmt.Sprintf("%02d-%02d", req.Birthday.Month, req.Birthday.Day)
	if year > 0 {
		bdayMap["year"] = year
		bdayText = fmt.Sprintf("%04d-%02d-%02d", year, req.Birthday.Month, req.Birthday.Day)
	}
	now := time.Now().UTC()
	msgID := uuid.NewString()
	tgMsgID := g.idMap.MsgID(msgID)
	chKey := auditChannelKey(me.UID, targetUID, models.ChannelTypePerson)
	payloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     msgID,
		"tg_msg_id":      tgMsgID,
		"from_uid":       me.UID,
		"service_action": "suggest_birthday",
		"birthday":       bdayMap,
		"text":           fmt.Sprintf("建议你将生日设置为 %s", bdayText),
		"sent_at":        now.Format(time.RFC3339),
	}
	raw, _ := json.Marshal(payloadMap)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   chKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     me.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(raw),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	}
	if err := g.store.SaveAuditMessage(r.ctx, audit); err != nil {
		return nil, true, tgerr.New(500, "SUGGEST_BIRTHDAY_FAILED")
	}
	unlock := g.lockUserPush(me.UID)
	ptsMe := g.logUserPtsMessage(r.ctx, me.UID, "new_message", audit)
	g.markOriginSession(msgID, r.session.key(), ptsMe)
	unlock()
	if g.hub != nil {
		_ = g.hub.SendMessage(r.ctx, me.UID, targetUID, models.ChannelTypePerson, raw)
	} else {
		ptsTarget := g.logUserPtsMessage(r.ctx, targetUID, "new_message", audit)
		g.pushUpdatesToUsers([]string{targetUID}, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			svcMsg, svcUsers, _ := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: svcMsg, Pts: ptsTarget, PtsCount: 1}},
				Users:   svcUsers,
				Date:    int(now.Unix()),
			}
		})
	}
	svcMsg, svcUsers, _ := g.mapAuditMessageClass(r.ctx, audit, me.UID)
	return &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: svcMsg, Pts: ptsMe, PtsCount: 1}},
		Users:   svcUsers,
		Date:    int(now.Unix()),
	}, true, nil
}

// ==================== GAP-17: Private AI Summarize / Compose / Tones ====================

func (g *Gateway) ensureMTProtoAIAllowed(ctx context.Context, me *models.User) error {
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return tgerr.New(500, "INTERNAL")
	}
	// Global non-bypass: AllowAITools is NEVER bypassed for admins!
	eff := models.EffectiveFeatureFlagsForRole(settings, me.Role)
	if !eff.AllowAITools {
		return tgerr.New(403, "AI_DISABLED_BY_ADMIN")
	}
	return nil
}

func mapAPIErrorToMTProtoAI(err error) error {
	switch {
	case errors.Is(err, api.ErrAIDisabledByAdmin):
		return tgerr.New(403, "AI_DISABLED_BY_ADMIN")
	case errors.Is(err, api.ErrAINotConfigured):
		return tgerr.New(400, "AI_NOT_CONFIGURED")
	case errors.Is(err, api.ErrAISSRFBlocked):
		return tgerr.New(400, "AI_ENDPOINT_INVALID")
	case errors.Is(err, api.ErrAIRateLimited):
		return tgerr.New(420, "FLOOD_WAIT_60")
	case errors.Is(err, api.ErrAIDailyLimitExceeded):
		return tgerr.New(420, "AI_DAILY_LIMIT_EXCEEDED")
	default:
		return tgerr.New(502, "AI_UPSTREAM_FAILED")
	}
}

func (g *Gateway) ensureAPIServer() *api.Server {
	if g.apiSrv != nil {
		return g.apiSrv
	}
	g.fallbackAPISrvOnce.Do(func() {
		g.fallbackAPISrv = api.NewServer(g.cfg, g.store, g.hub)
	})
	return g.fallbackAPISrv
}

func (g *Gateway) runMTProtoAISummarize(ctx context.Context, me *models.User, targetText, toLang, tone string) (string, error) {
	if err := g.ensureMTProtoAIAllowed(ctx, me); err != nil {
		return "", err
	}
	srv := g.ensureAPIServer()
	res, _, err := srv.RunAISummarize(ctx, me.UID, me.Role, targetText, toLang, tone)
	if err != nil {
		return "", mapAPIErrorToMTProtoAI(err)
	}
	return res, nil
}

func (g *Gateway) runMTProtoAICompose(ctx context.Context, me *models.User, text string, proofread, emojify bool, translateToLang, tonePrompt string) (string, error) {
	if err := g.ensureMTProtoAIAllowed(ctx, me); err != nil {
		return "", err
	}
	srv := g.ensureAPIServer()
	res, _, err := srv.RunAICompose(ctx, me.UID, me.Role, text, proofread, emojify, translateToLang, tonePrompt)
	if err != nil {
		return "", mapAPIErrorToMTProtoAI(err)
	}
	return res, nil
}

func (g *Gateway) resolveTonePrompt(ctx context.Context, toneIn tg.InputAiComposeToneClass) (string, error) {
	if toneIn == nil {
		return "", nil
	}
	switch t := toneIn.(type) {
	case *tg.InputAiComposeToneDefault:
		return api.DefaultAITonePrompt(t.Tone), nil
	case *tg.InputAiComposeToneSingleUse:
		return strings.TrimSpace(t.CustomPrompt), nil
	case *tg.InputAiComposeToneID:
		if t.ID <= 0 || t.AccessHash != g.idMap.AccessHash("aitone", t.ID) {
			return "", tgerr.New(400, "TONE_INVALID")
		}
		rec, err := g.store.GetAIComposeToneByID(ctx, t.ID)
		if err != nil || rec == nil {
			return "", tgerr.New(400, "TONE_INVALID")
		}
		return rec.Prompt, nil
	case *tg.InputAiComposeToneSlug:
		rec, err := g.store.GetAIComposeToneBySlug(ctx, t.Slug)
		if err != nil || rec == nil {
			return "", tgerr.New(400, "TONE_INVALID")
		}
		return rec.Prompt, nil
	default:
		return "", tgerr.New(400, "TONE_INVALID")
	}
}

func (g *Gateway) resolveToneRecord(ctx context.Context, toneIn tg.InputAiComposeToneClass) (*models.AIComposeTone, error) {
	if toneIn == nil {
		return nil, store.ErrNotFound
	}
	switch t := toneIn.(type) {
	case *tg.InputAiComposeToneID:
		if t.ID <= 0 || t.AccessHash != g.idMap.AccessHash("aitone", t.ID) {
			return nil, store.ErrNotFound
		}
		return g.store.GetAIComposeToneByID(ctx, t.ID)
	case *tg.InputAiComposeToneSlug:
		return g.store.GetAIComposeToneBySlug(ctx, t.Slug)
	default:
		return nil, store.ErrNotFound
	}
}

func (g *Gateway) mapTGAIComposeTone(ctx context.Context, t *models.AIComposeTone, viewerUID string) *tg.AiComposeTone {
	res := &tg.AiComposeTone{
		Creator:    t.OwnerUID == viewerUID,
		ID:         t.ID,
		AccessHash: g.idMap.AccessHash("aitone", t.ID),
		Slug:       t.Slug,
		Title:      t.Title,
	}
	if t.EmojiID != 0 {
		res.SetEmojiID(t.EmojiID)
	}
	if t.OwnerUID == viewerUID {
		res.SetPrompt(t.Prompt)
	}
	if t.InstallsCount > 0 {
		res.SetInstallsCount(t.InstallsCount)
	}
	if t.DisplayAuthor && t.OwnerUID != "" {
		res.SetAuthorID(g.idMap.UserID(ctx, g.store, t.OwnerUID))
	}
	return res
}

func (g *Gateway) handleMessagesSummarizeText(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.MessagesSummarizeTextRequest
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
	if audit.IsRecalled || (!models.IsAdminRole(me.Role) && g.isAuditHiddenForViewer(r.ctx, me.UID, audit, map[string]map[string]struct{}{}, map[string]*time.Time{})) {
		return nil, true, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(audit.PayloadJSON), &payload)
	text := firstNonEmptyString(payload["text"], payload["caption"], payload["content"])
	if strings.TrimSpace(text) == "" {
		return nil, true, tgerr.New(400, "MESSAGE_EMPTY")
	}
	toLang, _ := req.GetToLang()
	tone, _ := req.GetTone()
	summary, sErr := g.runMTProtoAISummarize(r.ctx, me, text, toLang, tone)
	if sErr != nil {
		return nil, true, sErr
	}
	return &tg.TextWithEntities{Text: summary}, true, nil
}

func (g *Gateway) handleMessagesComposeMessageWithAI(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.MessagesComposeMessageWithAIRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	translateTo, _ := req.GetTranslateToLang()
	toneIn, _ := req.GetTone()
	tonePrompt, tErr := g.resolveTonePrompt(r.ctx, toneIn)
	if tErr != nil {
		return nil, true, tErr
	}
	result, cErr := g.runMTProtoAICompose(r.ctx, me, req.Text.Text, req.Proofread, req.Emojify, translateTo, tonePrompt)
	if cErr != nil {
		return nil, true, cErr
	}
	out := &tg.MessagesComposedMessageWithAI{
		ResultText: tg.TextWithEntities{Text: result},
	}
	if req.Proofread && translateTo == "" && tonePrompt == "" && !req.Emojify {
		out.SetDiffText(tg.TextWithEntities{Text: result})
	}
	return out, true, nil
}

func (g *Gateway) handleMessagesComposeRichMessageWithAI(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.MessagesComposeRichMessageWithAIRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	var parts []string
	if irm, ok := req.Text.(*tg.InputRichMessage); ok && irm != nil {
		for _, blk := range irm.Blocks {
			if p, ok := blk.(*tg.PageBlockParagraph); ok {
				if pt, ok := p.Text.(*tg.TextPlain); ok && strings.TrimSpace(pt.Text) != "" {
					parts = append(parts, pt.Text)
				}
			}
		}
	}
	translateTo, _ := req.GetTranslateToLang()
	toneIn, _ := req.GetTone()
	tonePrompt, tErr := g.resolveTonePrompt(r.ctx, toneIn)
	if tErr != nil {
		return nil, true, tErr
	}
	src := strings.TrimSpace(strings.Join(parts, "\n"))
	if src == "" {
		if strings.TrimSpace(tonePrompt) != "" {
			src = strings.TrimSpace(tonePrompt)
			tonePrompt = ""
		} else {
			return nil, true, tgerr.New(400, "MESSAGE_EMPTY")
		}
	}
	result, cErr := g.runMTProtoAICompose(r.ctx, me, src, req.Proofread, req.Emojify, translateTo, tonePrompt)
	if cErr != nil {
		return nil, true, cErr
	}
	return &tg.MessagesComposedRichMessageWithAI{
		Result: tg.RichMessage{
			Blocks: []tg.PageBlockClass{
				&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: result}},
			},
		},
	}, true, nil
}

func (g *Gateway) handleAicomposeCreateTone(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeCreateToneRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	title := strings.TrimSpace(req.Title)
	prompt := strings.TrimSpace(req.Prompt)
	if title == "" || prompt == "" {
		return nil, true, tgerr.New(400, "TONE_INVALID")
	}
	if utf8.RuneCountInString(title) > models.MaxAIComposeToneTitleRunes || utf8.RuneCountInString(prompt) > models.MaxAIComposeTonePromptRunes {
		return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
	}
	existing, _ := g.store.ListAIComposeTones(r.ctx, me.UID)
	if len(existing) >= models.MaxAIComposeTonesPerUser {
		return nil, true, tgerr.New(400, "AICOMPOSE_TONES_TOO_MUCH")
	}
	var slugBuf [6]byte
	_, _ = rand.Read(slugBuf[:])
	emojiID := req.EmojiID
	tone := &models.AIComposeTone{
		OwnerUID:      me.UID,
		Slug:          "tone_" + hex.EncodeToString(slugBuf[:]),
		Title:         title,
		Prompt:        prompt,
		EmojiID:       emojiID,
		DisplayAuthor: req.DisplayAuthor,
		InstallsCount: 1,
	}
	if err := g.store.CreateAIComposeTone(r.ctx, tone); err != nil {
		return nil, true, tgerr.New(500, "TONE_CREATE_FAILED")
	}
	return g.mapTGAIComposeTone(r.ctx, tone, me.UID), true, nil
}

func (g *Gateway) handleAicomposeUpdateTone(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeUpdateToneRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	existing, err := g.resolveToneRecord(r.ctx, req.Tone)
	if err != nil || existing == nil || existing.OwnerUID != me.UID {
		return nil, true, tgerr.New(400, "TONE_INVALID")
	}
	title := existing.Title
	if t, ok := req.GetTitle(); ok && strings.TrimSpace(t) != "" {
		if utf8.RuneCountInString(strings.TrimSpace(t)) > models.MaxAIComposeToneTitleRunes {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
		}
		title = strings.TrimSpace(t)
	}
	prompt := existing.Prompt
	if p, ok := req.GetPrompt(); ok && strings.TrimSpace(p) != "" {
		if utf8.RuneCountInString(strings.TrimSpace(p)) > models.MaxAIComposeTonePromptRunes {
			return nil, true, tgerr.New(400, "MESSAGE_TOO_LONG")
		}
		prompt = strings.TrimSpace(p)
	}
	emojiID := existing.EmojiID
	if eid, ok := req.GetEmojiID(); ok {
		emojiID = eid
	}
	displayAuthor := existing.DisplayAuthor
	if da, ok := req.GetDisplayAuthor(); ok {
		displayAuthor = da
	}
	updated, err := g.store.UpdateAIComposeTone(r.ctx, &models.AIComposeTone{
		ID:            existing.ID,
		OwnerUID:      me.UID,
		Title:         title,
		Prompt:        prompt,
		EmojiID:       emojiID,
		DisplayAuthor: displayAuthor,
	})
	if err != nil {
		return nil, true, tgerr.New(500, "TONE_UPDATE_FAILED")
	}
	return g.mapTGAIComposeTone(r.ctx, updated, me.UID), true, nil
}

func (g *Gateway) handleAicomposeDeleteTone(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeDeleteToneRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	existing, err := g.resolveToneRecord(r.ctx, req.Tone)
	if err != nil || existing == nil || existing.OwnerUID != me.UID {
		return nil, true, tgerr.New(400, "TONE_INVALID")
	}
	if err := g.store.DeleteAIComposeTone(r.ctx, me.UID, existing.ID); err != nil {
		return nil, true, tgerr.New(500, "TONE_DELETE_FAILED")
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) handleAicomposeGetTone(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeGetToneRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rec, err := g.resolveToneRecord(r.ctx, req.Tone)
	if err != nil || rec == nil {
		return nil, true, tgerr.New(400, "TONE_INVALID")
	}
	var users []tg.UserClass
	if rec.DisplayAuthor && rec.OwnerUID != "" {
		if u, uErr := g.store.GetUserByUID(r.ctx, rec.OwnerUID); uErr == nil && u != nil {
			users = append(users, g.mapUser(r.ctx, u, me.UID, u.UID == me.UID))
		}
	}
	return &tg.AicomposeTones{
		Hash:  rec.ID,
		Tones: []tg.AiComposeToneClass{g.mapTGAIComposeTone(r.ctx, rec, me.UID)},
		Users: users,
	}, true, nil
}

func (g *Gateway) handleAicomposeGetTones(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AicomposeGetTonesRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	// When allow_ai_tools=false, return empty list cleanly so clients don't crash on startup bootstrap!
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return &tg.AicomposeTones{Hash: 0, Tones: []tg.AiComposeToneClass{}, Users: []tg.UserClass{}}, true, nil
	}
	customs, _ := g.store.ListAIComposeTones(r.ctx, me.UID)
	saved, _ := g.store.ListSavedAIComposeTones(r.ctx, me.UID)
	seenID := make(map[int64]bool, len(customs)+len(saved))
	merged := make([]models.AIComposeTone, 0, len(customs)+len(saved))
	for _, t := range customs {
		seenID[t.ID] = true
		merged = append(merged, t)
	}
	for _, t := range saved {
		if !seenID[t.ID] {
			seenID[t.ID] = true
			merged = append(merged, t)
		}
	}
	tones := make([]tg.AiComposeToneClass, 0, len(merged)+4)
	tones = append(tones,
		&tg.AiComposeToneDefault{Tone: "formal", Title: "正式专业"},
		&tg.AiComposeToneDefault{Tone: "casual", Title: "轻松自然"},
		&tg.AiComposeToneDefault{Tone: "concise", Title: "精简干练"},
		&tg.AiComposeToneDefault{Tone: "friendly", Title: "热情友好"},
	)
	userMap := map[int64]*tg.User{}
	meTG := g.mapUser(r.ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG
	h := fnv.New64a()
	for i := range merged {
		t := merged[i]
		tones = append(tones, g.mapTGAIComposeTone(r.ctx, &t, me.UID))
		_, _ = fmt.Fprintf(h, "%d:%s:%s:%v;", t.ID, t.Title, t.Prompt, t.DisplayAuthor)
		if t.DisplayAuthor && t.OwnerUID != "" && t.OwnerUID != me.UID {
			if u, uErr := g.store.GetUserByUID(r.ctx, t.OwnerUID); uErr == nil && u != nil {
				tu := g.mapUser(r.ctx, u, me.UID, false)
				userMap[tu.ID] = tu
			}
		}
	}
	hash := int64(h.Sum64() & 0x7fffffffffffffff)
	if hash == 0 {
		hash = 1
	}
	if req.Hash != 0 && req.Hash == hash {
		return &tg.AicomposeTonesNotModified{}, true, nil
	}
	return &tg.AicomposeTones{
		Hash:  hash,
		Tones: tones,
		Users: mapValuesUsers(userMap),
	}, true, nil
}

func (g *Gateway) handleAicomposeGetToneExample(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeGetToneExampleRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	samples := []string{
		"Hi team, please remember to submit the weekly progress report before Friday 5 PM.",
		"Thanks for your quick help today! Let's catch up tomorrow morning.",
		"Sorry I missed your call earlier, I was in a meeting and will call you back shortly.",
	}
	idx := req.Num
	if idx < 0 {
		idx = 0
	}
	sample := samples[idx%len(samples)]
	prompt, tErr := g.resolveTonePrompt(r.ctx, req.Tone)
	if tErr != nil {
		return nil, true, tErr
	}
	rewritten, cErr := g.runMTProtoAICompose(r.ctx, me, sample, false, false, "", prompt)
	if cErr != nil {
		rewritten = sample
	}
	return &tg.AiComposeToneExample{
		From: tg.TextWithEntities{Text: sample},
		To:   tg.TextWithEntities{Text: rewritten},
	}, true, nil
}

func (g *Gateway) handleAicomposeSaveTone(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeSaveToneRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rec, err := g.resolveToneRecord(r.ctx, req.Tone)
	if err != nil || rec == nil {
		return nil, true, tgerr.New(400, "TONE_INVALID")
	}
	if _, sErr := g.store.SaveAIComposeToneForUser(r.ctx, me.UID, rec.ID, !req.Unsave); sErr != nil {
		return nil, true, tgerr.New(500, "TONE_SAVE_FAILED")
	}
	return &tg.BoolTrue{}, true, nil
}

func encodeStoredAIChatStyleTone(toneIn tg.InputAiComposeToneClass) map[string]any {
	if toneIn == nil {
		return nil
	}
	switch t := toneIn.(type) {
	case *tg.InputAiComposeToneDefault:
		return map[string]any{"type": "default", "tone": strings.TrimSpace(t.Tone)}
	case *tg.InputAiComposeToneID:
		return map[string]any{"type": "id", "id": t.ID, "access_hash": t.AccessHash}
	case *tg.InputAiComposeToneSlug:
		return map[string]any{"type": "slug", "slug": strings.TrimSpace(t.Slug)}
	case *tg.InputAiComposeToneSingleUse:
		return map[string]any{"type": "single_use", "prompt": strings.TrimSpace(t.CustomPrompt)}
	default:
		return nil
	}
}

func (g *Gateway) decodeStoredAIChatStyle(raw string) (*tg.InputAiComposeStyle, bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil, false
	}
	st := &tg.InputAiComposeStyle{}
	if b, ok := m["emojify"].(bool); ok && b {
		st.Emojify = true
	}
	if b, ok := m["proofread"].(bool); ok && b {
		st.Proofread = true
	}
	if tl, ok := m["to_lang"].(string); ok && strings.TrimSpace(tl) != "" {
		st.SetToLang(strings.TrimSpace(tl))
	} else if tl, ok := m["translate_to_lang"].(string); ok && strings.TrimSpace(tl) != "" {
		st.SetToLang(strings.TrimSpace(tl))
	}
	switch tv := m["tone"].(type) {
	case string:
		if s := strings.TrimSpace(tv); s != "" {
			st.SetTone(&tg.InputAiComposeToneDefault{Tone: s})
		}
	case map[string]any:
		kind, _ := tv["type"].(string)
		switch kind {
		case "default":
			if s, _ := tv["tone"].(string); strings.TrimSpace(s) != "" {
				st.SetTone(&tg.InputAiComposeToneDefault{Tone: strings.TrimSpace(s)})
			}
		case "id":
			if id := int64(asFloat(tv["id"])); id > 0 {
				ah := int64(asFloat(tv["access_hash"]))
				if ah == 0 && g != nil && g.idMap != nil {
					ah = g.idMap.AccessHash("aitone", id)
				}
				st.SetTone(&tg.InputAiComposeToneID{ID: id, AccessHash: ah})
			}
		case "slug":
			if sl, _ := tv["slug"].(string); strings.TrimSpace(sl) != "" {
				st.SetTone(&tg.InputAiComposeToneSlug{Slug: strings.TrimSpace(sl)})
			}
		case "single_use":
			if pr, _ := tv["prompt"].(string); strings.TrimSpace(pr) != "" {
				st.SetTone(&tg.InputAiComposeToneSingleUse{CustomPrompt: strings.TrimSpace(pr)})
			}
		}
	}
	if !st.Emojify && !st.Proofread && st.ToLang == "" && st.Tone == nil {
		return nil, false
	}
	return st, true
}

func (g *Gateway) handleAicomposeSetChatStyle(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	if err := g.ensureMTProtoAIAllowed(r.ctx, me); err != nil {
		return nil, true, err
	}
	var req tg.AicomposeSetChatStyleRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
	if err != nil {
		return nil, true, err
	}
	if rp.ChannelType == models.ChannelTypeGroup {
		if !models.IsAdminRole(me.Role) && (!g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) || g.store.IsGroupBanned(r.ctx, rp.ChannelKey, me.UID)) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
	} else if rp.ChannelType == models.ChannelTypePerson && rp.TargetID != me.UID {
		if _, uErr := g.store.GetUserByUID(r.ctx, rp.TargetID); uErr != nil {
			return nil, true, tgerr.New(403, "PEER_ID_INVALID")
		}
		if g.store.IsBlocked(r.ctx, rp.TargetID, me.UID) || g.store.IsBlocked(r.ctx, me.UID, rp.TargetID) {
			return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
		}
		if !models.IsAdminRole(me.Role) && !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "PEER_ID_INVALID")
		}
	}
	peerKey := fmt.Sprintf("%d:%s", rp.ChannelType, rp.TargetID)
	style, hasStyle := req.GetStyle()
	if !hasStyle {
		if sErr := g.store.SetAIChatStyle(r.ctx, me.UID, peerKey, ""); sErr != nil {
			return nil, true, tgerr.New(500, "AI_STYLE_SAVE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil
	}
	toLang, _ := style.GetToLang()
	stylePayload := map[string]any{
		"emojify":   style.Emojify,
		"proofread": style.Proofread,
		"to_lang":   toLang,
	}
	if toneIn, ok := style.GetTone(); ok && toneIn != nil {
		if encTone := encodeStoredAIChatStyleTone(toneIn); encTone != nil {
			stylePayload["tone"] = encTone
		}
	}
	raw, mErr := json.Marshal(stylePayload)
	if mErr != nil || len(raw) > 2048 {
		return nil, true, tgerr.New(400, "STYLE_INVALID")
	}
	if sErr := g.store.SetAIChatStyle(r.ctx, me.UID, peerKey, string(raw)); sErr != nil {
		return nil, true, tgerr.New(500, "AI_STYLE_SAVE_FAILED")
	}
	return &tg.BoolTrue{}, true, nil
}

// ==================== GAP-20: Account Takeout Session ====================

const (
	takeoutSessionTTL         = 2 * time.Hour
	maxTakeoutSessionsPerUser = 2
	maxTakeoutSessionsGlobal  = 1024
)

// isTakeoutAllowed strictly enforces allow_media_download && !global_protect_content (fail-closed on store error).
func (g *Gateway) isTakeoutAllowed(ctx context.Context, me *models.User) bool {
	if g == nil || g.store == nil || me == nil {
		return false
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return false
	}
	eff := models.EffectiveFeatureFlagsForRole(settings, me.Role)
	return eff.AllowMediaDownload && !eff.GlobalProtectContent
}

func takeoutKVKey(id int64) string {
	return fmt.Sprintf("takeout_session:%d", id)
}

func (g *Gateway) getTakeoutSession(ctx context.Context, me *models.User, takeoutID int64) (*takeoutSessionEntry, error) {
	if takeoutID == 0 || me == nil {
		return nil, tgerr.New(400, "TAKEOUT_INVALID")
	}
	now := time.Now()
	g.takeoutMu.Lock()
	entry, ok := g.takeoutSessions[takeoutID]
	if ok && now.After(entry.ExpiresAt) {
		delete(g.takeoutSessions, takeoutID)
		ok = false
	}
	g.takeoutMu.Unlock()

	if !ok && g.store != nil {
		if raw, err := g.store.GetSystemKV(ctx, takeoutKVKey(takeoutID)); err == nil && strings.TrimSpace(raw) != "" {
			var persisted takeoutSessionEntry
			if json.Unmarshal([]byte(raw), &persisted) == nil && persisted.UID != "" && !now.After(persisted.ExpiresAt) {
				entry = persisted
				ok = true
				g.takeoutMu.Lock()
				if g.takeoutSessions == nil {
					g.takeoutSessions = make(map[int64]takeoutSessionEntry)
				}
				g.takeoutSessions[takeoutID] = entry
				g.takeoutMu.Unlock()
			}
		}
	}
	if !ok || entry.UID != me.UID {
		return nil, tgerr.New(400, "TAKEOUT_INVALID")
	}
	// Live policy revocation: halt in-flight exports immediately and evict the revoked session.
	if !g.isTakeoutAllowed(ctx, me) {
		g.takeoutMu.Lock()
		delete(g.takeoutSessions, takeoutID)
		g.takeoutMu.Unlock()
		if g.store != nil {
			_ = g.store.SetSystemKV(ctx, takeoutKVKey(takeoutID), "")
		}
		return nil, tgerr.New(403, "TAKEOUT_DISABLED_BY_ADMIN")
	}
	cp := entry
	return &cp, nil
}

func (g *Gateway) validateTakeoutSession(ctx context.Context, me *models.User, takeoutID int64) error {
	_, err := g.getTakeoutSession(ctx, me, takeoutID)
	return err
}

func (e *takeoutSessionEntry) hasAnyScopeFlag() bool {
	if e == nil {
		return false
	}
	return e.Contacts || e.MessageUsers || e.MessageChats || e.MessageMegagroups || e.MessageChannels || e.Files
}

func (g *Gateway) checkTakeoutHistoryAllowed(ctx context.Context, me *models.User, takeoutID int64, rp *resolvedPeer) error {
	if takeoutID == 0 || rp == nil {
		return nil
	}
	entry, err := g.getTakeoutSession(ctx, me, takeoutID)
	if err != nil {
		return err
	}
	if rp.ChannelType == models.ChannelTypeGroup {
		grp, gErr := g.store.GetGroup(ctx, rp.TargetID)
		if gErr != nil || grp == nil {
			return tgerr.New(400, "CHANNEL_INVALID")
		}
		if grp.ProtectContent || g.isGlobalProtectContentActiveForViewer(ctx, me.UID) {
			return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
		}
		if entry.hasAnyScopeFlag() {
			if grp.Kind == models.GroupKindChannel {
				if !entry.MessageChannels {
					return tgerr.New(403, "TAKEOUT_INVALID")
				}
			} else {
				if !entry.MessageMegagroups && !entry.MessageChats {
					return tgerr.New(403, "TAKEOUT_INVALID")
				}
			}
		}
	} else {
		if g.isGlobalProtectContentActiveForViewer(ctx, me.UID) {
			return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
		}
		if rp.TargetID != me.UID {
			myPref := g.loadChannelPref(ctx, me.UID, rp.TargetID, models.ChannelTypePerson)
			peerPref := g.loadChannelPref(ctx, rp.TargetID, me.UID, models.ChannelTypePerson)
			if myPref.ProtectContent || peerPref.ProtectContent {
				return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
		}
		if entry.hasAnyScopeFlag() && !entry.MessageUsers {
			return tgerr.New(403, "TAKEOUT_INVALID")
		}
	}
	return nil
}

func (g *Gateway) checkTakeoutFileAllowed(ctx context.Context, me *models.User, takeoutID int64, goFileID string, fileSize int64) error {
	if takeoutID == 0 {
		return nil
	}
	entry, err := g.getTakeoutSession(ctx, me, takeoutID)
	if err != nil {
		return err
	}
	if g.isGlobalProtectContentActiveForViewer(ctx, me.UID) {
		return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
	}
	if entry.hasAnyScopeFlag() && !entry.Files {
		return tgerr.New(403, "TAKEOUT_INVALID")
	}
	if entry.FileMaxSize > 0 && fileSize > entry.FileMaxSize {
		return tgerr.New(400, "FILE_TOO_BIG")
	}
	if g.store != nil && strings.TrimSpace(goFileID) != "" {
		// SRV-R31-10: Block burned & active view-once (TTL) media in Takeout file downloads (fail-closed on DB error).
		if ttlErr := g.checkTTLMediaReuseBlocked(ctx, goFileID); ttlErr != nil {
			return ttlErr
		}
		// SRV-R31-10: Enforce per-chat/group/story ProtectContent in Takeout file downloads (fail-closed on DB error).
		adminBypass := false
		if me != nil && models.IsAdminRole(me.Role) {
			if settings, sErr := g.store.GetSettings(ctx); sErr == nil && settings.AdminBypassFlags {
				adminBypass = true
			}
		}
		if !adminBypass && me != nil {
			protected, pErr := g.store.IsMediaFileProtectedForUser(ctx, me.UID, goFileID)
			if pErr != nil {
				return tgerr.New(500, "INTERNAL")
			}
			if protected {
				return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
		}
	}
	return nil
}

func (g *Gateway) handleAccountInitTakeoutSession(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AccountInitTakeoutSessionRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	if !g.isTakeoutAllowed(r.ctx, me) {
		return nil, true, tgerr.New(403, "TAKEOUT_DISABLED_BY_ADMIN")
	}
	fileMaxSize, _ := req.GetFileMaxSize()
	now := time.Now()
	var evictedIDs []int64
	g.takeoutMu.Lock()
	if g.takeoutSessions == nil {
		g.takeoutSessions = make(map[int64]takeoutSessionEntry)
	}
	for id, e := range g.takeoutSessions {
		if now.After(e.ExpiresAt) {
			delete(g.takeoutSessions, id)
			evictedIDs = append(evictedIDs, id)
		}
	}
	for {
		userCount := 0
		var oldestUserID int64
		var oldestUserAt time.Time
		for id, e := range g.takeoutSessions {
			if e.UID == me.UID {
				if userCount == 0 || e.CreatedAt.Before(oldestUserAt) {
					oldestUserID = id
					oldestUserAt = e.CreatedAt
				}
				userCount++
			}
		}
		if userCount < maxTakeoutSessionsPerUser {
			break
		}
		delete(g.takeoutSessions, oldestUserID)
		evictedIDs = append(evictedIDs, oldestUserID)
	}
	for len(g.takeoutSessions) >= maxTakeoutSessionsGlobal {
		var oldestID int64
		var oldestAt time.Time
		first := true
		for id, e := range g.takeoutSessions {
			if first || e.CreatedAt.Before(oldestAt) {
				oldestID = id
				oldestAt = e.CreatedAt
				first = false
			}
		}
		if first {
			break
		}
		delete(g.takeoutSessions, oldestID)
		evictedIDs = append(evictedIDs, oldestID)
	}
	var takeoutID int64
	for {
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		takeoutID = int64(binary.BigEndian.Uint64(buf[:]) & 0x7fffffffffffffff)
		if takeoutID == 0 {
			takeoutID = time.Now().UnixNano()
		}
		if _, exists := g.takeoutSessions[takeoutID]; !exists && takeoutID != 0 {
			break
		}
	}
	entry := takeoutSessionEntry{
		UID:               me.UID,
		Contacts:          req.Contacts,
		MessageUsers:      req.MessageUsers,
		MessageChats:      req.MessageChats,
		MessageMegagroups: req.MessageMegagroups,
		MessageChannels:   req.MessageChannels,
		Files:             req.Files,
		FileMaxSize:       fileMaxSize,
		CreatedAt:         now,
		ExpiresAt:         now.Add(takeoutSessionTTL),
	}
	g.takeoutSessions[takeoutID] = entry
	g.takeoutMu.Unlock()
	if g.store != nil {
		for _, eid := range evictedIDs {
			_ = g.store.SetSystemKV(r.ctx, takeoutKVKey(eid), "")
		}
		if raw, mErr := json.Marshal(entry); mErr == nil {
			_ = g.store.SetSystemKV(r.ctx, takeoutKVKey(takeoutID), string(raw))
		}
	}
	return &tg.AccountTakeout{ID: takeoutID}, true, nil
}

func (g *Gateway) handleAccountFinishTakeoutSession(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.AccountFinishTakeoutSessionRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	var clearedIDs []int64
	var checkKVForID int64
	g.takeoutMu.Lock()
	if r.takeoutID != 0 {
		if e, ok := g.takeoutSessions[r.takeoutID]; ok {
			if e.UID == me.UID {
				delete(g.takeoutSessions, r.takeoutID)
				clearedIDs = append(clearedIDs, r.takeoutID)
			}
		} else {
			checkKVForID = r.takeoutID
		}
	} else {
		for id, e := range g.takeoutSessions {
			if e.UID == me.UID {
				delete(g.takeoutSessions, id)
				clearedIDs = append(clearedIDs, id)
			}
		}
	}
	g.takeoutMu.Unlock()
	if checkKVForID != 0 && g.store != nil {
		if raw, kErr := g.store.GetSystemKV(r.ctx, takeoutKVKey(checkKVForID)); kErr == nil && strings.TrimSpace(raw) != "" {
			var persisted takeoutSessionEntry
			if json.Unmarshal([]byte(raw), &persisted) == nil && persisted.UID == me.UID {
				clearedIDs = append(clearedIDs, checkKVForID)
			}
		}
	}
	if g.store != nil {
		for _, id := range clearedIDs {
			_ = g.store.SetSystemKV(r.ctx, takeoutKVKey(id), "")
		}
	}
	if !g.isTakeoutAllowed(r.ctx, me) {
		return nil, true, tgerr.New(403, "TAKEOUT_DISABLED_BY_ADMIN")
	}
	return &tg.BoolTrue{}, true, nil
}

func (g *Gateway) handleMessagesGetSplitRanges(r *reqCtx) (bin.Encoder, bool, error) {
	if _, err := g.requireAuth(r); err != nil {
		return nil, true, err
	}
	var req tg.MessagesGetSplitRangesRequest
	_ = req.Decode(r.buf)
	// Per official Telegram spec, regular accounts return an empty range list so clients export [1..INT_MAX] in one pass.
	return &tg.MessageRangeVector{Elems: []tg.MessageRange{}}, true, nil
}

func (g *Gateway) handleChannelsGetLeftChannels(r *reqCtx) (bin.Encoder, bool, error) {
	me, err := g.requireAuth(r)
	if err != nil {
		return nil, true, err
	}
	var req tg.ChannelsGetLeftChannelsRequest
	if err := req.Decode(r.buf); err != nil {
		return nil, true, err
	}
	if g.store == nil {
		return &tg.MessagesChats{Chats: []tg.ChatClass{}}, true, nil
	}
	groups, err := g.store.ListLeftGroupsForUser(r.ctx, me.UID, req.Offset, 100)
	if err != nil {
		return &tg.MessagesChats{Chats: []tg.ChatClass{}}, true, nil
	}
	chats := make([]tg.ChatClass, 0, len(groups))
	for i := range groups {
		ch := g.mapChannel(r.ctx, &groups[i], me.UID)
		ch.Left = true
		chats = append(chats, ch)
	}
	return &tg.MessagesChats{Chats: chats}, true, nil
}
