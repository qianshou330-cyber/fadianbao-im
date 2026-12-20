package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (s *Server) mountV2Routes(pr chi.Router) {
	// Pinned messages
	pr.Post("/api/v1/messages/pin", s.handlePinMessage)
	pr.Delete("/api/v1/messages/pin", s.handleUnpinMessage)
	pr.Get("/api/v1/messages/pin", s.handleGetPinnedMessage)

	// Reactions
	pr.Post("/api/v1/messages/react", s.handleToggleReaction)

	// Forward (single or merged record card)
	pr.Post("/api/v1/messages/forward", s.handleForwardMessages)

	// Group Polls
	pr.Post("/api/v1/polls", s.handleCreatePoll)
	pr.Get("/api/v1/polls/{pollID}", s.handleGetPoll)
	pr.Post("/api/v1/polls/{pollID}/vote", s.handleVotePoll)
	pr.Post("/api/v1/polls/{pollID}/close", s.handleClosePoll)

	// Server-side Scheduled Messages
	pr.Post("/api/v1/scheduled", s.handleCreateScheduledMessage)
	pr.Get("/api/v1/scheduled", s.handleListScheduledMessages)
	pr.Delete("/api/v1/scheduled/{id}", s.handleCancelScheduledMessage)

	// Channel Mute / Archive / Pin / MarkedUnread preferences
	pr.Put("/api/v1/channels/prefs", s.handleUpsertChannelPref)
	pr.Get("/api/v1/channels/prefs", s.handleListChannelPrefs)

	// v2.2.0: Custom Sticker Packs cross-device sync
	pr.Get("/api/v1/stickers/packs", s.handleListStickerPacks)
	pr.Post("/api/v1/stickers/packs", s.handleUpsertStickerPack)
	pr.Delete("/api/v1/stickers/packs/{packID}", s.handleDeleteStickerPack)
}

// StartScheduler polls pending scheduled messages every 5 seconds and dispatches
// due messages even when the sender's desktop/mobile client is offline.
func (s *Server) StartScheduler(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.DispatchDueScheduled(ctx)
		}
	}
}

// DispatchDueScheduled atomically claims and delivers due scheduled messages whose send_at <= now.
func (s *Server) DispatchDueScheduled(ctx context.Context) int {
	due, err := s.store.ClaimDueScheduledMessages(ctx, 50)
	if err != nil {
		log.Printf("scheduler claim error: %v", err)
		return 0
	}
	dispatched := 0
	for _, sm := range due {
		// Re-verify sender account status, mute, blocklist, and group membership/ban before dispatch!
		sender, uErr := s.store.GetUserByUID(ctx, sm.OwnerUID)
		if uErr != nil || sender == nil || sender.Status != "active" || sender.IsFrozen() {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "sender account inactive")
			continue
		}
		if sender.IsMuted(time.Now().UTC()) && !models.IsAdminRole(sender.Role) {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "sender muted")
			continue
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(sm.PayloadJSON), &payload)
		if payload == nil {
			payload = map[string]any{"type": models.MsgTypeText, "text": ""}
		}
		normalizeMessageTextPayload(payload)
		msgType, okType := parseAndValidateClientMsgType(payload)
		if !okType {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "invalid message type")
			continue
		}
		if code, detail := ValidatePayloadAntiBomb(payload, msgType); code != "" {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", detail)
			continue
		}
		isAnimatedPayload, _ := payload["is_animated"].(bool)
		payloadMime, _ := payload["mime_type"].(string)
		payloadKind, _ := payload["kind"].(string)
		payloadFileID, _ := payload["file_id"].(string)
		payloadBuiltinGIF, _ := payload["builtin_gif_id"].(string)
		var attachedMF *models.MediaFile
		if strings.TrimSpace(payloadFileID) != "" {
			if mf, mErr := s.store.GetMediaFile(ctx, strings.TrimSpace(payloadFileID)); mErr == nil && mf != nil {
				attachedMF = mf
				if strings.EqualFold(mf.Kind, "gif") {
					isAnimatedPayload = true
				}
			}
		}
		isGIFPayload := isAnimatedPayload ||
			strings.EqualFold(strings.TrimSpace(payloadKind), "gif") ||
			strings.EqualFold(strings.TrimSpace(payloadMime), "image/gif") ||
			strings.TrimSpace(payloadBuiltinGIF) != ""

		senderClaims := &Claims{UID: sender.UID, Role: sender.Role}
		if sm.ChannelType == models.ChannelTypePerson {
			if models.IsSystemUser(sm.ChannelID, "") {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "system service channel is read-only")
				continue
			}
			if sm.ChannelID == sender.UID {
				if !s.checkFeature(ctx, senderClaims, "allow_saved_messages") {
					_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "saved messages disabled")
					continue
				}
			} else if s.store.IsBlocked(ctx, sm.ChannelID, sm.OwnerUID) {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "blocked by recipient")
				continue
			}
		} else if sm.ChannelType == models.ChannelTypeGroup {
			if !models.IsAdminRole(sender.Role) {
				if !s.store.IsGroupMember(ctx, sm.ChannelID, sm.OwnerUID) || s.store.IsGroupBanned(ctx, sm.ChannelID, sm.OwnerUID) {
					_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "not a member of group")
					continue
				}
				if grp, gErr := s.store.GetGroup(ctx, sm.ChannelID); gErr == nil && grp != nil {
					if code, msg := s.checkGroupSendRestrictions(ctx, senderClaims, grp, msgType, isGIFPayload, false); code != 0 {
						_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
						continue
					}
				}
			}
		}
		if code, msg := s.authorizePayloadMediaRefs(ctx, senderClaims, payload); code != 0 {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
			continue
		}
		if code, msg := s.validatePayloadMediaKindCompatibility(ctx, msgType, isGIFPayload, payload, attachedMF); code != 0 {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
			continue
		}
		sanitizeClientMessagePayload(payload, sender.Nickname)
		msgID := uuid.NewString()
		payload["message_id"] = msgID
		payload["from_uid"] = sm.OwnerUID
		payload["scheduled_id"] = sm.ID
		payload["sent_at"] = time.Now().UTC().Format(time.RFC3339)

		var expiresAt *time.Time
		if effTTL := s.resolveEffectiveAutoDeleteTTL(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, 0); effTTL > 0 {
			exp := time.Now().Add(time.Duration(effTTL) * time.Second)
			expiresAt = &exp
			payload["expires_at"] = exp.UTC().Format(time.RFC3339)
		}

		rawBytes, _ := json.Marshal(payload)
		audit := &models.AuditMessage{
			MessageID:   msgID,
			ChannelID:   auditChannelKey(sm.OwnerUID, sm.ChannelID, sm.ChannelType),
			ChannelType: sm.ChannelType,
			FromUID:     sm.OwnerUID,
			MsgType:     msgType,
			PayloadJSON: string(rawBytes),
			ExpiresAt:   expiresAt,
		}
		if saveErr := s.store.SaveAuditMessage(ctx, audit); saveErr != nil {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", saveErr.Error())
			continue
		}
		var sendErr error
		if s.messenger != nil {
			sendErr = s.messenger.SendMessage(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, rawBytes)
		}
		if sendErr != nil {
			// Roll back saved audit message so ghost messages don't remain after transport failure!
			_, _ = s.store.HardDeleteAuditMessage(ctx, msgID)
			_ = s.store.DeleteMTProtoMsgID(ctx, msgID)
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", sendErr.Error())
			continue
		}
		_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "sent", "")
		if s.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"scheduled_id": sm.ID,
				"message_id":   msgID,
				"channel_id":   sm.ChannelID,
				"channel_type": sm.ChannelType,
			})
			s.hub.PushToUIDs([]string{sm.OwnerUID}, wshub.Event{
				Type:        "scheduled.sent",
				ChannelID:   sm.ChannelID,
				ChannelType: sm.ChannelType,
				FromUID:     sm.OwnerUID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		pushPreview, _ := payload["text"].(string)
		s.NotifyWebPushMessage(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, sender.Nickname, pushPreview)
		s.NotifyMessageAPNs(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, audit.TGMsgID, sender.Nickname, pushPreview)
		dispatched++
	}
	return dispatched
}

func (s *Server) handlePinMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_pin_messages") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		MessageID   string `json:"message_id"`
		PreviewText string `json:"preview_text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	req.MessageID = strings.TrimSpace(req.MessageID)
	if req.ChannelID == "" || req.MessageID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id and message_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupPinRights(w, r, req.ChannelID) {
			return
		}
	} else if req.ChannelID != "" && req.ChannelID != claims.UID {
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "对方已屏蔽您的操作")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "无权操作该私聊置顶")
			return
		}
	}
	key := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	// P0-SRV-2: Strictly verify message exists AND belongs to target channel (prevents cross-channel Pin IDOR).
	msg, err := s.store.GetMessageByID(r.Context(), req.MessageID)
	if err != nil || msg == nil {
		writeErr(w, http.StatusNotFound, "消息不存在")
		return
	}
	if msg.ChannelID != key || msg.ChannelType != req.ChannelType {
		writeErr(w, http.StatusForbidden, "消息不属于指定会话")
		return
	}
	pin := &models.PinnedMessage{
		ChannelID:   key,
		ChannelType: req.ChannelType,
		MessageID:   req.MessageID,
		PreviewText: req.PreviewText,
		PinnedBy:    claims.UID,
	}
	if err := s.store.SetPinnedMessage(r.Context(), pin); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":              models.MsgTypePin,
		"action":            "pin",
		"unpin":             false,
		"target_msg_id":     req.MessageID,
		"target_message_id": req.MessageID,
		"preview_text":      req.PreviewText,
		"operator_uid":      claims.UID,
	})
	if s.messenger != nil {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, cmd)
	}
	writeJSON(w, http.StatusOK, map[string]any{"pinned": pin})
}

func (s *Server) handleUnpinMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_pin_messages") {
		return
	}
	claims := getClaims(r.Context())
	chID := r.URL.Query().Get("channel_id")
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	if uint8(chTypeInt) == models.ChannelTypeGroup && !s.requireGroupPinRights(w, r, chID) {
		return
	}
	if uint8(chTypeInt) == models.ChannelTypePerson && chID != "" && chID != claims.UID {
		if s.store.IsBlocked(r.Context(), chID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, chID) {
			writeErr(w, http.StatusForbidden, "已被对方拉黑或已拉黑对方，无法取消置顶")
			return
		}
	}
	key := auditChannelKey(claims.UID, chID, uint8(chTypeInt))
	prevMsgID := ""
	if prev, err := s.store.GetPinnedMessage(r.Context(), key, uint8(chTypeInt)); err == nil && prev != nil {
		prevMsgID = prev.MessageID
	}
	if err := s.store.ClearPinnedMessage(r.Context(), key, uint8(chTypeInt)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":              models.MsgTypePin,
		"action":            "unpin",
		"unpin":             true,
		"target_msg_id":     prevMsgID,
		"target_message_id": prevMsgID,
		"operator_uid":      claims.UID,
	})
	if s.messenger != nil && chID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, chID, uint8(chTypeInt), cmd)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "unpinned"})
}

func (s *Server) handleGetPinnedMessage(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	chID := r.URL.Query().Get("channel_id")
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	if uint8(chTypeInt) == models.ChannelTypeGroup && !s.requireGroupMember(w, r, chID) {
		return
	}
	pin, err := s.store.GetPinnedMessage(r.Context(), auditChannelKey(claims.UID, chID, uint8(chTypeInt)), uint8(chTypeInt))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"pinned": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pinned": pin})
}

func (s *Server) handleToggleReaction(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_reactions") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		MessageID   string `json:"message_id"`
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		Emoji       string `json:"emoji"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.MessageID == "" || strings.TrimSpace(req.Emoji) == "" {
		writeErr(w, http.StatusBadRequest, "message_id and emoji required")
		return
	}
	origMsg, ok := s.requireMessageAccess(w, r, req.MessageID)
	if !ok {
		return
	}
	if origMsg.ChannelType == models.ChannelTypePerson {
		if peer := personChannelPeerUID(origMsg.ChannelID, claims.UID); peer != "" && s.store.IsBlocked(r.Context(), peer, claims.UID) {
			writeErr(w, http.StatusForbidden, "对方已屏蔽您的互动")
			return
		}
	} else if origMsg.ChannelType == models.ChannelTypeGroup {
		if s.store.IsGroupBanned(r.Context(), origMsg.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
			return
		}
	}
	emoji := strings.TrimSpace(req.Emoji)
	reactions, err := s.store.ToggleReaction(r.Context(), req.MessageID, claims.UID, emoji)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":              models.MsgTypeReaction,
		"target_msg_id":     req.MessageID,
		"target_message_id": req.MessageID,
		"emoji":             emoji,
		"reactions":         reactions,
		"operator_uid":      claims.UID,
	})
	if s.messenger != nil {
		if origMsg.ChannelType == models.ChannelTypeGroup {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, origMsg.ChannelID, models.ChannelTypeGroup, cmd)
		} else if peer := personChannelPeerUID(origMsg.ChannelID, claims.UID); peer != "" {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, peer, models.ChannelTypePerson, cmd)
		} else if a, b, ok := parsePersonChannelParticipants(origMsg.ChannelID); ok {
			_ = s.messenger.SendMessage(r.Context(), a, b, models.ChannelTypePerson, cmd)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"reactions": reactions})
}

func (s *Server) handleForwardMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_forward_messages") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	if s.isGlobalProtectContentActive(r.Context(), claims) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"code":  "CHAT_FORWARDS_RESTRICTED",
			"error": "管理员已开启全局防转发保护",
		})
		return
	}
	type forwardTarget struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
	}
	type forwardMsg struct {
		FromName string `json:"from_name"`
		Text     string `json:"text"`
		MsgType  int    `json:"msg_type"`
		MediaURL string `json:"media_url"`
		URL      string `json:"url"`
		ThumbURL string `json:"thumb_url"`
		FileName string `json:"file_name"`
		FileID   string `json:"file_id"`
		MimeType string `json:"mime_type"`
	}
	var req struct {
		Targets     []forwardTarget `json:"targets"`
		Messages    []forwardMsg    `json:"messages"`
		HideSender  bool            `json:"hide_sender"`
		MergeCard   bool            `json:"merge_card"`
		SourceTitle string          `json:"source_title"`
		// Web client schema (v4.1)
		MessageIDs        []string `json:"message_ids"`
		FromChannelID     string   `json:"from_channel_id"`
		FromChannelType   uint8    `json:"from_channel_type"`
		TargetChannelID   string   `json:"target_channel_id"`
		TargetChannelType uint8    `json:"target_channel_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	// Normalize Web schema target into Targets slice.
	if len(req.Targets) == 0 && strings.TrimSpace(req.TargetChannelID) != "" {
		tType := req.TargetChannelType
		if tType == 0 {
			tType = models.ChannelTypePerson
		}
		req.Targets = []forwardTarget{{
			ChannelID:   strings.TrimSpace(req.TargetChannelID),
			ChannelType: tType,
		}}
	}

	settings, _ := s.store.GetSettings(r.Context())
	adminBypass := claims != nil && models.IsAdminRole(claims.Role) && settings.AdminBypassFlags

	// Helper to validate source channel access & content protection (group or either-direction 1v1).
	checkSourceProtected := func(chID string, chType uint8) (bool, string) {
		if chID == "" {
			return false, ""
		}
		if chType == models.ChannelTypeGroup {
			if !s.canAccessChannel(r.Context(), claims, chID, models.ChannelTypeGroup) {
				return true, "无权访问源群组"
			}
			if !adminBypass {
				if grp, err := s.store.GetGroup(r.Context(), chID); err == nil && grp != nil && grp.ProtectContent {
					return true, "该群组已开启防转发保护"
				}
			}
			return false, ""
		}
		peerUID := chID
		if strings.HasPrefix(chID, "p:") {
			parts := strings.Split(chID, ":")
			if len(parts) == 3 {
				if parts[1] == claims.UID {
					peerUID = parts[2]
				} else if parts[2] == claims.UID {
					peerUID = parts[1]
				} else if !models.IsAdminRole(claims.Role) {
					return true, "无权访问源会话"
				}
			}
		}
		myProt, peerProt := s.get1v1ProtectContentFlags(r.Context(), claims.UID, peerUID)
		if myProt || peerProt {
			return true, "该私聊已开启防转发保护"
		}
		return false, ""
	}

	// If FromChannelID is explicitly passed, verify source protection immediately.
	if strings.TrimSpace(req.FromChannelID) != "" {
		fromType := req.FromChannelType
		if fromType == 0 {
			fromType = models.ChannelTypePerson
		}
		if restricted, msg := checkSourceProtected(strings.TrimSpace(req.FromChannelID), fromType); restricted {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"code":  "CHAT_FORWARDS_RESTRICTED",
				"error": msg,
			})
			return
		}
	}

	// Load source messages when Web schema message_ids are supplied.
	if len(req.MessageIDs) > 0 {
		expectedAuditKey := ""
		expectedChType := req.FromChannelType
		if strings.TrimSpace(req.FromChannelID) != "" {
			if expectedChType == 0 {
				expectedChType = models.ChannelTypePerson
			}
			expectedAuditKey = auditChannelKey(claims.UID, strings.TrimSpace(req.FromChannelID), expectedChType)
		}
		loaded := make([]forwardMsg, 0, len(req.MessageIDs))
		for _, mid := range req.MessageIDs {
			mid = strings.TrimSpace(mid)
			if mid == "" {
				continue
			}
			audit, err := s.store.GetAuditMessage(r.Context(), mid)
			if err != nil || audit == nil {
				continue
			}
			if audit.IsRecalled {
				writeErr(w, http.StatusForbidden, "已撤回的消息不允许转发")
				return
			}
			if !s.canAccessChannel(r.Context(), claims, audit.ChannelID, audit.ChannelType) {
				writeErr(w, http.StatusForbidden, "无权转发该消息")
				return
			}
			if expectedAuditKey != "" && (audit.ChannelID != expectedAuditKey || audit.ChannelType != expectedChType) {
				writeErr(w, http.StatusForbidden, "消息不属于指定的源会话")
				return
			}
			if restricted, msg := checkSourceProtected(audit.ChannelID, audit.ChannelType); restricted {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"code":  "CHAT_FORWARDS_RESTRICTED",
					"error": msg,
				})
				return
			}
			var pm map[string]any
			_ = json.Unmarshal([]byte(audit.PayloadJSON), &pm)
			fromName, _ := pm["from_name"].(string)
			if fromName == "" {
				if origU, err := s.store.GetUserByUID(r.Context(), audit.FromUID); err == nil && origU != nil {
					fromName = origU.Nickname
					if fromName == "" {
						fromName = origU.Username
					}
				}
			}
			txt, _ := pm["text"].(string)
			mediaURL, _ := pm["url"].(string)
			thumbURL, _ := pm["thumb_url"].(string)
			fileName, _ := pm["file_name"].(string)
			fileID, _ := pm["file_id"].(string)
			mimeType, _ := pm["mime_type"].(string)
			loaded = append(loaded, forwardMsg{
				FromName: fromName,
				Text:     txt,
				MsgType:  audit.MsgType,
				MediaURL: mediaURL,
				ThumbURL: thumbURL,
				FileName: fileName,
				FileID:   fileID,
				MimeType: mimeType,
			})
		}
		if len(loaded) > 0 {
			req.Messages = loaded
		}
	}

	// P0-2: Validate every media reference in req.Messages (file_id, media_url, url, thumb_url)
	// before persisting or forwarding to prevent forged media oracle / protect_content exfiltration.
	for i := range req.Messages {
		m := &req.Messages[i]
		if strings.TrimSpace(m.MediaURL) == "" && strings.TrimSpace(m.URL) != "" {
			m.MediaURL = m.URL
		}
		if strings.TrimSpace(m.FileID) != "" || strings.TrimSpace(m.MediaURL) != "" {
			if _, code, msg := s.authorizeMediaRef(r.Context(), claims, m.FileID, m.MediaURL); code != 0 {
				writeErr(w, code, msg)
				return
			}
		}
		checkPayload := map[string]any{
			"file_id":   m.FileID,
			"media_url": m.MediaURL,
			"url":       m.URL,
			"thumb_url": m.ThumbURL,
		}
		if code, msg := s.authorizePayloadMediaRefs(r.Context(), claims, checkPayload); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}

	for _, t := range req.Targets {
		chType := t.ChannelType
		if chType == 0 {
			chType = models.ChannelTypePerson
		}
		if chType == models.ChannelTypeGroup {
			if !s.requireGroupMember(w, r, t.ChannelID) {
				return
			}
			if grp, err := s.store.GetGroup(r.Context(), t.ChannelID); err == nil && grp != nil {
				for _, m := range req.Messages {
					mType := m.MsgType
					if mType == 0 {
						mType = models.MsgTypeText
					}
					isGIF := strings.EqualFold(m.MimeType, "image/gif")
					if code, msg := s.checkGroupSendRestrictions(r.Context(), claims, grp, mType, isGIF, false); code != 0 {
						writeErr(w, code, msg)
						return
					}
				}
			}
		} else if t.ChannelID != "" {
			if models.IsSystemUser(t.ChannelID, "") {
				writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持转发消息")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, t.ChannelID) {
				writeErr(w, http.StatusForbidden, "当前暂不支持向非好友转发消息")
				return
			}
			if s.store.IsBlocked(r.Context(), t.ChannelID, claims.UID) {
				writeErr(w, http.StatusForbidden, "对方已拒收您的消息")
				return
			}
		}
	}
	if len(req.Targets) == 0 || len(req.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "targets and messages required")
		return
	}

	sentIDs := make([]string, 0)
	for _, tg := range req.Targets {
		chType := tg.ChannelType
		if chType == 0 {
			chType = models.ChannelTypePerson
		}
		if req.MergeCard {
			msgID := uuid.NewString()
			records := make([]map[string]any, 0, len(req.Messages))
			for _, m := range req.Messages {
				sender := m.FromName
				if req.HideSender {
					sender = "匿名成员"
				}
				records = append(records, map[string]any{
					"from_name": sender,
					"text":      m.Text,
					"msg_type":  m.MsgType,
				})
			}
			title := req.SourceTitle
			if title == "" {
				title = "聊天记录"
			}
			payload := map[string]any{
				"type":           models.MsgTypeMergedForward,
				"message_id":     msgID,
				"from_uid":       claims.UID,
				"text":           title + "的聊天记录",
				"merged_records": records,
				"sent_at":        time.Now().UTC().Format(time.RFC3339),
			}
			raw, _ := json.Marshal(payload)
			_ = s.store.SaveAuditMessage(r.Context(), &models.AuditMessage{
				MessageID:   msgID,
				ChannelID:   auditChannelKey(claims.UID, tg.ChannelID, chType),
				ChannelType: chType,
				FromUID:     claims.UID,
				MsgType:     models.MsgTypeMergedForward,
				PayloadJSON: string(raw),
			})
			if s.messenger != nil {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, tg.ChannelID, chType, raw)
			}
			sentIDs = append(sentIDs, msgID)
			continue
		}

		for _, m := range req.Messages {
			msgID := uuid.NewString()
			mType := m.MsgType
			if mType == 0 {
				mType = models.MsgTypeText
			}
			payload := map[string]any{
				"type":       mType,
				"message_id": msgID,
				"from_uid":   claims.UID,
				"text":       m.Text,
				"url":        m.MediaURL,
				"file_name":  m.FileName,
				"sent_at":    time.Now().UTC().Format(time.RFC3339),
			}
			if m.FileID != "" {
				payload["file_id"] = m.FileID
			}
			if m.MimeType != "" {
				payload["mime_type"] = m.MimeType
			}
			if !req.HideSender && m.FromName != "" {
				payload["forwarded_from"] = m.FromName
			}
			raw, _ := json.Marshal(payload)
			_ = s.store.SaveAuditMessage(r.Context(), &models.AuditMessage{
				MessageID:   msgID,
				ChannelID:   auditChannelKey(claims.UID, tg.ChannelID, chType),
				ChannelType: chType,
				FromUID:     claims.UID,
				MsgType:     mType,
				PayloadJSON: string(raw),
			})
			if s.messenger != nil {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, tg.ChannelID, chType, raw)
			}
			sentIDs = append(sentIDs, msgID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"forwarded_ids": sentIDs})
}

func (s *Server) handleCreatePoll(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_create_poll") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID     string   `json:"channel_id"`
		ChannelType   uint8    `json:"channel_type"`
		Question      string   `json:"question"`
		Options       []string `json:"options"`
		AllowMultiple bool     `json:"allow_multiple"`
		IsAnonymous   bool     `json:"is_anonymous"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Question) == "" || len(req.Options) < 2 {
		writeErr(w, http.StatusBadRequest, "投票主题不能为空且至少包含 2 个选项")
		return
	}
	if len(req.Options) > MaxPollOptions {
		writeValidationErr(w, "MESSAGE_TOO_LONG", fmt.Sprintf("投票选项超过上限（最多 %d 个）", MaxPollOptions))
		return
	}
	if code, msg := ValidateMessageLength(req.Question, false); code != "" {
		writeValidationErr(w, code, msg)
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypeGroup
	}
	if req.ChannelType == models.ChannelTypeGroup && req.ChannelID != "" {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
	} else if req.ChannelType == models.ChannelTypePerson && req.ChannelID != "" && !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
		writeErr(w, http.StatusForbidden, "当前暂不支持向非好友发送投票")
		return
	}
	msgID := uuid.NewString()
	pollID := "poll_" + randomHex(6)
	opts := make([]models.PollOption, 0, len(req.Options))
	for i, text := range req.Options {
		t := strings.TrimSpace(text)
		if t != "" {
			opts = append(opts, models.PollOption{Index: i, Text: t, VoterUIDs: []string{}})
		}
	}
	poll := &models.Poll{
		PollID:        pollID,
		MessageID:     msgID,
		ChannelID:     req.ChannelID,
		ChannelType:   req.ChannelType,
		CreatorUID:    claims.UID,
		Question:      strings.TrimSpace(req.Question),
		AllowMultiple: req.AllowMultiple,
		IsAnonymous:   req.IsAnonymous,
		Options:       opts,
	}
	if err := s.store.CreatePoll(r.Context(), poll); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload := map[string]any{
		"type":       models.MsgTypePoll,
		"message_id": msgID,
		"from_uid":   claims.UID,
		"text":       "[投票] " + poll.Question,
		"poll":       poll,
		"sent_at":    time.Now().UTC().Format(time.RFC3339),
	}
	raw, _ := json.Marshal(payload)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   auditChannelKey(claims.UID, req.ChannelID, req.ChannelType),
		ChannelType: req.ChannelType,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypePoll,
		PayloadJSON: string(raw),
	}
	_ = s.store.SaveAuditMessage(r.Context(), audit)
	if audit.TGMsgID > 0 {
		payload["tg_msg_id"] = audit.TGMsgID
		if upd, mErr := json.Marshal(payload); mErr == nil {
			raw = upd
		}
	}
	if s.messenger != nil && req.ChannelID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, raw)
	}
	if req.ChannelID != "" {
		s.clearUserDraftOnSend(r.Context(), claims.UID, req.ChannelID, req.ChannelType)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"poll": poll, "message_id": msgID})
}

func (s *Server) handleGetPoll(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	poll, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	if poll.ChannelID != "" && !s.canAccessChannel(r.Context(), claims, poll.ChannelID, poll.ChannelType) {
		writeErr(w, http.StatusForbidden, "无权查看该投票")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"poll": poll})
}

func (s *Server) handleVotePoll(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	existing, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	if existing.ChannelID != "" && !s.canAccessChannel(r.Context(), claims, existing.ChannelID, existing.ChannelType) {
		writeErr(w, http.StatusForbidden, "无权参与该投票")
		return
	}
	var req struct {
		OptionIndices []int `json:"option_indices"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	poll, err := s.store.VotePoll(r.Context(), pollID, claims.UID, req.OptionIndices)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrPollClosed):
			writeErr(w, http.StatusBadRequest, "该投票已截止")
		case errors.Is(err, store.ErrPollRevoteNotAllowed):
			writeErr(w, http.StatusBadRequest, "测验模式下提交后不可修改答案")
		default:
			writeErr(w, http.StatusNotFound, err.Error())
		}
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type": models.MsgTypePollVote,
		"poll": poll,
	})
	if s.messenger != nil && poll.ChannelID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, poll.ChannelID, poll.ChannelType, cmd)
	}
	writeJSON(w, http.StatusOK, map[string]any{"poll": poll})
}

func (s *Server) handleClosePoll(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	existing, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	if existing.ChannelID != "" && !s.canAccessChannel(r.Context(), claims, existing.ChannelID, existing.ChannelType) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "无权访问该投票所在会话")
		return
	}
	canClose := existing.CreatorUID == claims.UID || models.IsAdminRole(claims.Role)
	if !canClose && existing.ChannelType == models.ChannelTypeGroup && existing.ChannelID != "" {
		canClose = s.store.IsGroupAdminOrOwner(r.Context(), existing.ChannelID, claims.UID)
	}
	if !canClose {
		writeErr(w, http.StatusForbidden, "仅投票发起人或管理员可结束投票")
		return
	}
	poll, err := s.store.ClosePoll(r.Context(), pollID, claims.UID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type": models.MsgTypePollVote,
		"poll": poll,
	})
	if s.messenger != nil && poll.ChannelID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, poll.ChannelID, poll.ChannelType, cmd)
	}
	writeJSON(w, http.StatusOK, map[string]any{"poll": poll})
}

func (s *Server) handleCreateScheduledMessage(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string         `json:"channel_id"`
		ChannelType uint8          `json:"channel_type"`
		Payload     map[string]any `json:"payload"`
		SendAt      string         `json:"send_at"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.ChannelID) == "" || req.Payload == nil {
		writeErr(w, http.StatusBadRequest, "channel_id and payload required")
		return
	}
	sendAt, err := time.Parse(time.RFC3339, req.SendAt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid send_at RFC3339 timestamp")
		return
	}
	normalizeMessageTextPayload(req.Payload)
	// P0-SRV-1: Strict client MsgType allowlist — block control-plane (101..107), service (13), call (10), and unknown types!
	msgType, okType := parseAndValidateClientMsgType(req.Payload)
	if !okType {
		writeErr(w, http.StatusBadRequest, "不支持的消息类型")
		return
	}
	if code, detail := ValidatePayloadAntiBomb(req.Payload, msgType); code != "" {
		writeValidationErr(w, code, detail)
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypePerson {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持回复消息")
			return
		}
		if req.ChannelID == claims.UID {
			if !s.checkFeature(r.Context(), claims, "allow_saved_messages") {
				writeErr(w, http.StatusForbidden, "管理员已关闭个人收藏夹功能")
				return
			}
		} else {
			if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "无权向目标非好友创建定时消息")
				return
			}
			if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) {
				writeErr(w, http.StatusForbidden, "对方已拒收您的消息")
				return
			}
		}
	} else if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
	}
	if code, msg := s.authorizePayloadMediaRefs(r.Context(), claims, req.Payload); code != 0 {
		writeErr(w, code, msg)
		return
	}
	isAnimatedPayload, _ := req.Payload["is_animated"].(bool)
	payloadMime, _ := req.Payload["mime_type"].(string)
	payloadKind, _ := req.Payload["kind"].(string)
	payloadFileID, _ := req.Payload["file_id"].(string)
	payloadBuiltinGIF, _ := req.Payload["builtin_gif_id"].(string)
	var attachedMF *models.MediaFile
	if strings.TrimSpace(payloadFileID) != "" {
		if mf, mErr := s.store.GetMediaFile(r.Context(), strings.TrimSpace(payloadFileID)); mErr == nil && mf != nil {
			attachedMF = mf
			if strings.EqualFold(mf.Kind, "gif") {
				isAnimatedPayload = true
			}
		}
	}
	isGIFPayload := isAnimatedPayload ||
		strings.EqualFold(strings.TrimSpace(payloadKind), "gif") ||
		strings.EqualFold(strings.TrimSpace(payloadMime), "image/gif") ||
		strings.TrimSpace(payloadBuiltinGIF) != ""
	if code, msg := s.validatePayloadMediaKindCompatibility(r.Context(), msgType, isGIFPayload, req.Payload, attachedMF); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if isGIFPayload {
		if !s.requireFeature(w, r, "allow_stickers_and_gif") {
			return
		}
	} else {
		switch msgType {
		case models.MsgTypeImage, models.MsgTypeAlbum:
			if !s.requireFeature(w, r, "allow_send_image") {
				return
			}
		case models.MsgTypeFile:
			if !s.requireFeature(w, r, "allow_send_file") {
				return
			}
		case models.MsgTypeVoice:
			if !s.requireFeature(w, r, "allow_send_voice") {
				return
			}
		case models.MsgTypeVideoNote:
			if !s.requireFeature(w, r, "allow_send_video") {
				return
			}
		case models.MsgTypeSticker:
			if !s.requireFeature(w, r, "allow_stickers_and_gif") {
				return
			}
		case models.MsgTypePoll:
			if !s.requireFeature(w, r, "allow_create_poll") {
				return
			}
		case models.MsgTypeTodoList:
			if !s.requireFeature(w, r, "allow_todo_lists") {
				return
			}
		}
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if g, gErr := s.store.GetGroup(r.Context(), req.ChannelID); gErr == nil && g != nil {
			if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, msgType, isGIFPayload, false); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
		}
	}
	realNickname := ""
	if u, uErr := s.store.GetUserByUID(r.Context(), claims.UID); uErr == nil && u != nil {
		realNickname = u.Nickname
	}
	sanitizeClientMessagePayload(req.Payload, realNickname)
	raw, _ := json.Marshal(req.Payload)
	sm := &models.ScheduledMessage{
		ID:          "sch_" + randomHex(6),
		OwnerUID:    claims.UID,
		ChannelID:   req.ChannelID,
		ChannelType: req.ChannelType,
		PayloadJSON: string(raw),
		SendAt:      sendAt,
		Status:      "pending",
	}
	if err := s.store.CreateScheduledMessage(r.Context(), sm); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"scheduled": sm})
}

func (s *Server) handleListScheduledMessages(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	list, err := s.store.ListScheduledMessages(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scheduled_messages": list})
}

func (s *Server) handleCancelScheduledMessage(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	id := chi.URLParam(r, "id")
	if err := s.store.CancelScheduledMessage(r.Context(), claims.UID, id); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled"})
}

func (s *Server) handleUpsertChannelPref(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID        string          `json:"channel_id"`
		ChannelType      uint8           `json:"channel_type"`
		IsMuted          *bool           `json:"is_muted"`
		MuteUntil        json.RawMessage `json:"mute_until"`
		IsArchived       *bool           `json:"is_archived"`
		IsPinned         *bool           `json:"is_pinned"`
		MarkedUnread     *bool           `json:"marked_unread"`
		AutoDeleteTTLSec *int            `json:"auto_delete_ttl_sec"`
		ProtectContent   *bool           `json:"protect_content"`
		ThemeEmoticon    *string         `json:"theme_emoticon"`
		HistoryTTLSec    *int            `json:"history_ttl_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	pref, found, err := s.store.GetChannelPref(r.Context(), claims.UID, req.ChannelID, req.ChannelType)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		pref = models.ChannelPref{
			UserUID:     claims.UID,
			ChannelID:   req.ChannelID,
			ChannelType: req.ChannelType,
		}
	}
	if req.IsMuted != nil {
		pref.IsMuted = *req.IsMuted
	}
	if len(req.MuteUntil) > 0 {
		rawMU := strings.TrimSpace(string(req.MuteUntil))
		if rawMU == "null" || rawMU == `""` || rawMU == "0" {
			pref.MuteUntil = nil
		} else {
			var t time.Time
			if err := json.Unmarshal(req.MuteUntil, &t); err == nil && !t.IsZero() {
				pref.MuteUntil = &t
			} else {
				var sec int64
				if err := json.Unmarshal(req.MuteUntil, &sec); err == nil && sec > 0 {
					ts := time.Unix(sec, 0).UTC()
					pref.MuteUntil = &ts
				}
			}
		}
	}
	if req.IsArchived != nil {
		pref.IsArchived = *req.IsArchived
	}
	if req.IsPinned != nil {
		pref.IsPinned = *req.IsPinned
	}
	if req.MarkedUnread != nil {
		pref.MarkedUnread = *req.MarkedUnread
	}
	if req.AutoDeleteTTLSec != nil {
		ttl := *req.AutoDeleteTTLSec
		if ttl < 0 {
			ttl = 0
		}
		pref.AutoDeleteTTLSec = ttl
	}
	if req.ProtectContent != nil {
		pref.ProtectContent = *req.ProtectContent
	}
	if req.ThemeEmoticon != nil {
		pref.ThemeEmoticon = strings.TrimSpace(*req.ThemeEmoticon)
	}
	if req.HistoryTTLSec != nil {
		ttl := *req.HistoryTTLSec
		if ttl < 0 {
			ttl = 0
		}
		pref.HistoryTTLSec = ttl
	}
	if err := s.store.UpsertChannelPref(r.Context(), pref); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pref": pref})
}

func (s *Server) handleListChannelPrefs(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	prefs, err := s.store.ListChannelPrefs(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prefs": prefs})
}

func (s *Server) listAllStickerPacks(ctx context.Context, userUID string) ([]models.StickerPack, error) {
	dbPacks, err := s.store.ListStickerPacks(ctx, userUID)
	if err != nil {
		return nil, err
	}
	out := make([]models.StickerPack, 0, len(dbPacks)+10)
	seen := make(map[string]struct{}, len(dbPacks)+10)
	if s.builtinStickerPacksFn != nil {
		for _, bp := range s.builtinStickerPacksFn() {
			if _, dup := seen[bp.PackID]; dup {
				continue
			}
			seen[bp.PackID] = struct{}{}
			out = append(out, bp)
		}
	}
	for _, dp := range dbPacks {
		if _, dup := seen[dp.PackID]; dup {
			continue
		}
		seen[dp.PackID] = struct{}{}
		if len(dp.Items) > 0 {
			signedItems := make([]models.StickerItem, len(dp.Items))
			copy(signedItems, dp.Items)
			for i := range signedItems {
				signedItems[i].MediaURL = s.SignMediaURLIfLocal(signedItems[i].MediaURL)
			}
			dp.Items = signedItems
		}
		out = append(out, dp)
	}
	return out, nil
}

func (s *Server) broadcastStickerPackEvent(eventType, packID string, pack *models.StickerPack) {
	if s.hub == nil {
		return
	}
	payloadMap := map[string]any{"pack_id": packID}
	if pack != nil {
		payloadMap["pack"] = pack
	}
	payload, _ := json.Marshal(payloadMap)
	s.hub.BroadcastAll(wshub.Event{
		Type:      eventType,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (s *Server) handleListStickerPacks(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	packs, err := s.listAllStickerPacks(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"packs": packs})
}

func normalizeStickerItems(items []models.StickerItem) []models.StickerItem {
	out := make([]models.StickerItem, 0, len(items))
	for i, it := range items {
		it.MediaURL = strings.TrimSpace(it.MediaURL)
		if it.MediaURL == "" {
			continue
		}
		if strings.TrimSpace(it.ID) == "" {
			it.ID = fmt.Sprintf("stk_%s_%d", randomHex(4), i+1)
		}
		if strings.TrimSpace(it.Emoji) == "" {
			it.Emoji = "😀"
		}
		fmtLower := strings.ToLower(strings.TrimSpace(it.Format))
		switch fmtLower {
		case "tgs", "lottie_json", "webp", "png", "webm", "gif":
			it.Format = fmtLower
		default:
			uLower := strings.ToLower(it.MediaURL + " " + it.FileName)
			switch {
			case strings.Contains(uLower, ".tgs"):
				it.Format = "tgs"
			case strings.Contains(uLower, ".webm"):
				it.Format = "webm"
			case strings.Contains(uLower, ".gif"):
				it.Format = "gif"
			case strings.Contains(uLower, ".webp"):
				it.Format = "webp"
			case strings.Contains(uLower, ".json"):
				it.Format = "lottie_json"
			default:
				it.Format = "png"
			}
		}
		out = append(out, it)
	}
	return out
}

func (s *Server) handleUpsertStickerPack(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stickers_and_gif") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		PackID        string               `json:"pack_id"`
		Title         string               `json:"title"`
		ShortName     string               `json:"short_name"`
		IsPublic      *bool                `json:"is_public"`
		IsCustomEmoji bool                 `json:"is_custom_emoji"`
		AppendItems   bool                 `json:"append_items"`
		Items         []models.StickerItem `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		req.Title = "自定义贴纸包"
	}
	packID := strings.TrimSpace(req.PackID)
	ownerUID := claims.UID
	var existingPack *models.StickerPack
	if packID == "" {
		packID = "sp_" + uuid.NewString()[:8]
	} else if ep, err := s.store.GetStickerPackByID(r.Context(), packID); err == nil && ep != nil {
		// P0-SRV-4: Reject overwriting another user's or official sticker pack unless owner or admin.
		if ep.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "无权修改或覆盖他人贴纸包")
			return
		}
		existingPack = ep
		if ep.OwnerUID != "" {
			ownerUID = ep.OwnerUID
		}
	}
	isPub := false
	if models.IsAdminRole(claims.Role) {
		isPub = true
		if req.IsPublic != nil {
			isPub = *req.IsPublic
		} else if existingPack != nil {
			isPub = existingPack.IsPublic
		}
	}
	items := normalizeStickerItems(req.Items)
	for _, it := range items {
		if strings.TrimSpace(it.MediaURL) != "" {
			if _, code, msg := s.authorizeMediaRef(r.Context(), claims, "", it.MediaURL); code != 0 {
				writeErr(w, code, msg)
				return
			}
		}
		if strings.TrimSpace(it.ID) != "" {
			if mf, mErr := s.store.GetMediaFile(r.Context(), strings.TrimSpace(it.ID)); mErr == nil && mf != nil {
				if _, code, msg := s.authorizeMediaRef(r.Context(), claims, it.ID, ""); code != 0 {
					writeErr(w, code, msg)
					return
				}
			}
		}
	}
	if req.AppendItems && existingPack != nil {
		items = append(append([]models.StickerItem(nil), existingPack.Items...), items...)
	}
	pack := &models.StickerPack{
		PackID:        packID,
		OwnerUID:      ownerUID,
		Title:         req.Title,
		ShortName:     strings.TrimSpace(req.ShortName),
		IsPublic:      isPub,
		IsCustomEmoji: req.IsCustomEmoji,
		Items:         items,
	}
	if err := s.store.UpsertStickerPack(r.Context(), pack); err != nil {
		if errors.Is(err, store.ErrForbidden) {
			writeErr(w, http.StatusForbidden, "无权修改或覆盖他人贴纸包")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if pack.IsPublic {
		s.broadcastStickerPackEvent("sticker_pack.updated", pack.PackID, pack)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"pack": pack})
}

func (s *Server) handleDeleteStickerPack(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	packID := chi.URLParam(r, "packID")
	ownerScope := claims.UID
	if models.IsAdminRole(claims.Role) {
		ownerScope = ""
	}
	if err := s.store.DeleteStickerPack(r.Context(), ownerScope, packID); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.broadcastStickerPackEvent("sticker_pack.deleted", packID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}
