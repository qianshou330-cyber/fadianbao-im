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
			s.SettlePendingGroupCreators(ctx, time.Now().UTC())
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
		if intFromAny(payload["ttl_seconds"]) <= 0 {
			if mt := intFromAny(payload["media_ttl"]); mt > 0 {
				payload["ttl_seconds"] = mt
			}
		}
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
		isGIFFlagPayload, _ := payload["is_gif"].(bool)
		payloadMime, _ := payload["mime_type"].(string)
		payloadKind, _ := payload["kind"].(string)
		payloadBuiltinGIF, _ := payload["builtin_gif_id"].(string)
		attachedMF, _ := s.resolvePayloadMapMediaFile(ctx, payload)
		payloadURL, _ := payload["url"].(string)
		payloadMediaURL, _ := payload["media_url"].(string)
		hasBuiltinGIFRef := hasPayloadBuiltinGIFRef(payload)
		isGIFPayload := s.isAuthoritativeGIFMedia(ctx, msgType, attachedMF, isAnimatedPayload || isGIFFlagPayload, payloadKind, payloadMime, payloadBuiltinGIF, payloadURL, payloadMediaURL, payload)
		if !isGIFPayload {
			if attachedMF != nil && strings.TrimSpace(attachedMF.MimeType) != "" {
				if strings.EqualFold(strings.TrimSpace(payloadMime), "image/gif") && !strings.EqualFold(strings.TrimSpace(attachedMF.MimeType), "image/gif") {
					payload["mime_type"] = attachedMF.MimeType
				}
			}
			delete(payload, "is_gif")
			delete(payload, "builtin_gif_id")
			if msgType != models.MsgTypeSticker {
				delete(payload, "is_animated")
			}
			if strings.EqualFold(strings.TrimSpace(payloadKind), "gif") {
				delete(payload, "kind")
			}
		}

		isRoundPayload, _ := payload["is_round"].(bool)
		if !isRoundPayload {
			isRoundPayload, _ = payload["round_message"].(bool)
		}
		if !isRoundPayload && (isRoundVideoKindStringAPI(payloadKind) || isRoundVideoMediaFileKindAPI(attachedMF)) {
			isRoundPayload = true
		}
		if msgType == models.MsgTypeVideoNote && isRoundPayload {
			payload["is_round"] = true
			payload["round_message"] = true
			payload["kind"] = "video_note"
		}
		isOrigImage, _ := payload["is_original"].(bool)
		effMime := authoritativeEffectiveMime(attachedMF, payloadMime)
		mediaKindLower := strings.ToLower(strings.TrimSpace(firstStringField(payload, "media_kind")))
		kindLower := strings.ToLower(strings.TrimSpace(payloadKind))
		_, hasGeoMap := payload["geo"].(map[string]any)
		_, hasLocMap := payload["location"].(map[string]any)
		_, hasContactMap := payload["contact"].(map[string]any)
		isLocPayload := hasGeoMap || hasLocMap || kindLower == "location" || kindLower == "geo" || kindLower == "geo_live" || kindLower == "venue" ||
			mediaKindLower == "geo" || mediaKindLower == "geo_live" || mediaKindLower == "venue"
		isContactPayload := hasContactMap || kindLower == "contact" || mediaKindLower == "contact"

		senderClaims := &Claims{UID: sender.UID, Role: sender.Role}
		flagBlocked := false
		for _, feat := range s.requiredBroadcastFeatureFlags(msgType, isGIFPayload, isRoundPayload, isLocPayload, isContactPayload, isOrigImage, effMime) {
			if !s.checkFeature(ctx, senderClaims, feat) {
				flagBlocked = true
				break
			}
		}
		if !flagBlocked && !isGIFPayload && hasBuiltinGIFRef && !s.checkFeature(ctx, senderClaims, "allow_stickers_and_gif") {
			flagBlocked = true
		}
		if !flagBlocked {
			for _, feat := range s.requiredSecondaryPayloadFeatureFlags(ctx, msgType, payload, attachedMF) {
				if !s.checkFeature(ctx, senderClaims, feat) {
					flagBlocked = true
					break
				}
			}
		}
		if !flagBlocked && (intFromAny(payload["ttl_seconds"]) > 0 || intFromAny(payload["media_ttl"]) > 0) && !s.checkFeature(ctx, senderClaims, "allow_auto_delete") {
			flagBlocked = true
		}
		if !flagBlocked && strings.TrimSpace(firstStringField(payload, "effect_id")) != "" && !s.checkFeature(ctx, senderClaims, "allow_message_effects") {
			flagBlocked = true
		}
		if flagBlocked {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "feature disabled by admin")
			continue
		}
		var targetGrp *models.Group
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
				grp, gErr := s.store.GetGroup(ctx, sm.ChannelID)
				if gErr != nil || grp == nil {
					_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "group lookup failed")
					continue
				}
				targetGrp = grp
			}
		}
		var resolvedPoll *models.Poll
		if msgType == models.MsgTypePoll {
			var pErr error
			resolvedPoll, pErr = s.resolveAndAuthorizeScheduledPoll(ctx, senderClaims, sm.ChannelID, sm.ChannelType, sm.OwnerUID, payload)
			if pErr != nil {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", pErr.Error())
				continue
			}
		}
		if sm.ChannelType == models.ChannelTypeGroup && !models.IsAdminRole(sender.Role) && targetGrp != nil {
			_, hasLP := payload["link_preview"]
			hasLink := hasLP || textOrEntitiesContainURL(firstStringField(payload, "text"), payload["entities"]) || (resolvedPoll != nil && PollContainsLink(resolvedPoll))
			if code, msg := s.checkGroupStructuredMediaAndLinksAllowed(ctx, senderClaims, targetGrp, isLocPayload || isContactPayload, hasLink); code != 0 {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
				continue
			}
			if code, msg := s.checkGroupSendRestrictions(ctx, senderClaims, targetGrp, msgType, isGIFPayload, false); code != 0 {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
				continue
			}
			if code, msg := s.checkGroupPayloadMediaRestrictions(ctx, senderClaims, targetGrp, payload, attachedMF, hasBuiltinGIFRef); code != 0 {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
				continue
			}
		}
		if code, msg := s.authorizePayloadMediaRefsForScheduled(ctx, senderClaims, payload, sm.ID); code != 0 {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
			continue
		}
		if code, msg := s.validatePayloadMediaKindCompatibility(ctx, msgType, isGIFPayload, payload, attachedMF); code != 0 {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", msg)
			continue
		}
		if sm.RepeatPeriodSec > 0 && !s.checkFeature(ctx, senderClaims, "allow_repeat_scheduled") {
			_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", "repeat scheduled disabled by admin")
			continue
		}
		prevTodoMsgID := firstStringField(payload, "message_id")
		sanitizeClientMessagePayload(payload, sender.Nickname)
		msgID := uuid.NewString()
		payload["message_id"] = msgID
		payload["from_uid"] = sm.OwnerUID
		payload["scheduled_id"] = sm.ID
		payload["sent_at"] = time.Now().UTC().Format(time.RFC3339)
		if sm.Silent {
			payload["silent"] = true
			payload["is_silent"] = true
		}

		if msgType == models.MsgTypeTodoList {
			if _, tErr := s.cloneOrCreateTodoListForDelivery(ctx, prevTodoMsgID, msgID, sm.ChannelID, sm.ChannelType, sm.OwnerUID, payload, false); tErr != nil {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", tErr.Error())
				continue
			}
		}
		if msgType == models.MsgTypePoll {
			if _, pErr := s.createClonedPollForDelivery(ctx, resolvedPoll, msgID, sm.ChannelID, sm.ChannelType, sm.OwnerUID, payload); pErr != nil {
				_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "failed", pErr.Error())
				continue
			}
		}

		var expiresAt *time.Time
		if effTTL := s.resolveEffectiveAutoDeleteTTL(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, 0); effTTL > 0 {
			exp := time.Now().Add(time.Duration(effTTL) * time.Second)
			expiresAt = &exp
			payload["expires_at"] = exp.UTC().Format(time.RFC3339)
		}

		rawBytes, _ := json.Marshal(payload)
		topicID, _ := payload["topic_id"].(string)
		topicID = strings.TrimSpace(topicID)
		linkPreviewJSON := ""
		if lpRaw, ok := payload["link_preview"]; ok && lpRaw != nil {
			if lpBytes, lErr := json.Marshal(lpRaw); lErr == nil {
				linkPreviewJSON = string(lpBytes)
			}
		}
		audit := &models.AuditMessage{
			MessageID:       msgID,
			ChannelID:       auditChannelKey(sm.OwnerUID, sm.ChannelID, sm.ChannelType),
			ChannelType:     sm.ChannelType,
			TopicID:         topicID,
			FromUID:         sm.OwnerUID,
			MsgType:         msgType,
			PayloadJSON:     string(rawBytes),
			LinkPreviewJSON: linkPreviewJSON,
			ExpiresAt:       expiresAt,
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
		if intFromAny(payload["ttl_seconds"]) > 0 || intFromAny(payload["media_ttl"]) > 0 {
			s.markTTLMediaPayloadFiles(ctx, sm.OwnerUID, payload)
		}
		_ = s.store.MarkScheduledMessageResult(ctx, sm.ID, "sent", "")
		// Round 29 (GAP-05) / Round 30 (SRV-P1-12): Atomic next-occurrence renewal for repeating scheduled messages (>=86400s).
		var renewedSM *models.ScheduledMessage
		if sm.RepeatPeriodSec > 0 && models.IsAllowedRepeatPeriod(sm.RepeatPeriodSec) && s.checkFeature(ctx, senderClaims, "allow_repeat_scheduled") {
			nextSendAt := sm.SendAt.Add(time.Duration(sm.RepeatPeriodSec) * time.Second)
			nowUTC := time.Now().UTC()
			for !nextSendAt.After(nowUTC) {
				nextSendAt = nextSendAt.Add(time.Duration(sm.RepeatPeriodSec) * time.Second)
			}
			nextSM := &models.ScheduledMessage{
				ID:              "sch_" + randomHex(6),
				OwnerUID:        sm.OwnerUID,
				ChannelID:       sm.ChannelID,
				ChannelType:     sm.ChannelType,
				PayloadJSON:     sm.PayloadJSON,
				SendAt:          nextSendAt,
				RepeatPeriodSec: sm.RepeatPeriodSec,
				Silent:          sm.Silent,
				Status:          "pending",
			}
			if rErr := s.store.CreateScheduledMessage(ctx, nextSM); rErr != nil {
				log.Printf("repeat scheduled renew error id=%s: %v", sm.ID, rErr)
			} else {
				renewedSM = nextSM
			}
		}
		if s.hub != nil {
			evMap := map[string]any{
				"scheduled_id": sm.ID,
				"message_id":   msgID,
				"channel_id":   sm.ChannelID,
				"channel_type": sm.ChannelType,
				"silent":       sm.Silent,
			}
			if topicID != "" {
				evMap["topic_id"] = topicID
			}
			if renewedSM != nil {
				evMap["next_scheduled_id"] = renewedSM.ID
				evMap["next_send_at"] = renewedSM.SendAt.Unix()
				evMap["repeat_period_sec"] = renewedSM.RepeatPeriodSec
			}
			evPayload, _ := json.Marshal(evMap)
			s.hub.PushToUIDs([]string{sm.OwnerUID}, wshub.Event{
				Type:        "scheduled.sent",
				ChannelID:   sm.ChannelID,
				ChannelType: sm.ChannelType,
				FromUID:     sm.OwnerUID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
			if renewedSM != nil {
				createdPayload, _ := json.Marshal(map[string]any{
					"scheduled_id":      renewedSM.ID,
					"channel_id":        renewedSM.ChannelID,
					"channel_type":      renewedSM.ChannelType,
					"send_at":           renewedSM.SendAt.Unix(),
					"repeat_period_sec": renewedSM.RepeatPeriodSec,
					"silent":            renewedSM.Silent,
				})
				s.hub.PushToUIDs([]string{sm.OwnerUID}, wshub.Event{
					Type:        "scheduled.created",
					ChannelID:   renewedSM.ChannelID,
					ChannelType: renewedSM.ChannelType,
					FromUID:     renewedSM.OwnerUID,
					Payload:     createdPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		}
		isSilentDelivery := sm.Silent
		if !isSilentDelivery {
			if b, ok := payload["silent"].(bool); ok && b {
				isSilentDelivery = true
			} else if b, ok := payload["is_silent"].(bool); ok && b {
				isSilentDelivery = true
			}
		}
		if !isSilentDelivery {
			pushPreview, _ := payload["text"].(string)
			if s.ShouldRedactPushPreview(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, payload) {
				pushPreview = "您有一条新消息"
			}
			s.NotifyWebPushMessage(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, sender.Nickname, pushPreview)
			s.NotifyMessageAPNs(ctx, sm.OwnerUID, sm.ChannelID, sm.ChannelType, audit.TGMsgID, sender.Nickname, pushPreview)
		}
		dispatched++
	}
	return dispatched
}

func (s *Server) cloneOrCreateTodoListForDelivery(
	ctx context.Context,
	srcMsgID, newMsgID, targetChannelID string,
	targetChannelType uint8,
	creatorUID string,
	payload map[string]any,
	resetCompletion bool,
) (*models.TodoList, error) {
	if s == nil || s.store == nil || strings.TrimSpace(newMsgID) == "" {
		return nil, nil
	}
	var src *models.TodoList
	if id := strings.TrimSpace(srcMsgID); id != "" {
		if t, err := s.store.GetTodoList(ctx, id); err == nil && t != nil {
			src = t
		}
	}
	if src == nil && payload != nil {
		if todoMap, ok := payload["todo"].(map[string]any); ok && todoMap != nil {
			if oldID := strings.TrimSpace(firstStringField(todoMap, "message_id")); oldID != "" && oldID != srcMsgID {
				if t, err := s.store.GetTodoList(ctx, oldID); err == nil && t != nil {
					src = t
				}
			}
			if src == nil {
				if b, err := json.Marshal(todoMap); err == nil {
					var parsed models.TodoList
					if uErr := json.Unmarshal(b, &parsed); uErr == nil && (len(parsed.Items) > 0 || strings.TrimSpace(parsed.Title) != "") {
						src = &parsed
					}
				}
			}
		}
	}
	if src == nil || len(src.Items) == 0 {
		return nil, nil
	}
	items := make([]models.TodoItem, 0, len(src.Items))
	for i, it := range src.Items {
		itemID := it.ItemID
		if itemID <= 0 {
			itemID = i + 1
		}
		cp := models.TodoItem{
			ItemID:    itemID,
			Title:     it.Title,
			SortOrder: i,
		}
		if !resetCompletion {
			cp.CompletedBy = it.CompletedBy
			if it.CompletedAt != nil {
				ts := *it.CompletedAt
				cp.CompletedAt = &ts
			}
		}
		items = append(items, cp)
	}
	cloned := &models.TodoList{
		MessageID:         newMsgID,
		ChannelID:         targetChannelID,
		ChannelType:       targetChannelType,
		CreatorUID:        creatorUID,
		Title:             src.Title,
		OthersCanAppend:   src.OthersCanAppend,
		OthersCanComplete: src.OthersCanComplete,
		Items:             items,
		CreatedAt:         time.Now().UTC(),
	}
	if err := s.store.CreateTodoList(ctx, cloned); err != nil {
		return nil, err
	}
	if payload != nil {
		payload["todo"] = cloned
		if strings.TrimSpace(firstStringField(payload, "text")) == "" && strings.TrimSpace(cloned.Title) != "" {
			payload["text"] = "📋 " + cloned.Title
		}
	}
	return cloned, nil
}

func (s *Server) resolveAndAuthorizeScheduledPoll(
	ctx context.Context,
	senderClaims *Claims,
	targetChannelID string,
	targetChannelType uint8,
	creatorUID string,
	payload map[string]any,
) (*models.Poll, error) {
	if s == nil || s.store == nil || payload == nil {
		return nil, errors.New("invalid scheduled poll payload")
	}
	targetCanonChID := auditChannelKey(creatorUID, targetChannelID, targetChannelType)
	srcPollID := ""
	var pollMap map[string]any
	seenPoll := false
	for k, v := range payload {
		folded := models.FoldJSONKeyASCII(k)
		if folded == "poll_id" {
			if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
				srcPollID = strings.TrimSpace(sv)
			}
		} else if folded == "poll" {
			if seenPoll {
				return nil, errors.New("invalid scheduled poll payload")
			}
			seenPoll = true
			if v != nil {
				pm, ok := v.(map[string]any)
				if !ok {
					return nil, errors.New("invalid scheduled poll payload")
				}
				pollMap = pm
			}
		}
	}
	if srcPollID == "" && pollMap != nil {
		for k, v := range pollMap {
			if models.FoldJSONKeyASCII(k) == "poll_id" {
				if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
					srcPollID = strings.TrimSpace(sv)
					break
				}
			}
		}
	}
	allowPollExt := senderClaims != nil && s.checkFeature(ctx, senderClaims, "allow_poll_extensions")
	var srcPoll *models.Poll
	if srcPollID != "" {
		p, err := s.store.GetPoll(ctx, srcPollID)
		if err != nil || p == nil {
			return nil, errors.New("source poll not found")
		}
		srcCanonChID := pollCanonicalChannelID(p)
		// Restrict the unsent-template creator fast-path STRICTLY to a genuine unsent scheduled
		// template targeting the exact same channel (whose membership, !IsGroupBanned, and send
		// permissions were already verified on this delivery; preserves unlimited GAP-05 renewals).
		isUnsentSameChannelTemplate := false
		if p.CreatorUID == creatorUID &&
			srcCanonChID != "" &&
			srcCanonChID == targetCanonChID &&
			p.ChannelType == targetChannelType &&
			strings.TrimSpace(p.MessageID) != "" {
			if _, mErr := s.store.GetMessageByID(ctx, p.MessageID); errors.Is(mErr, store.ErrNotFound) {
				isUnsentSameChannelTemplate = true
			}
		}
		if !isUnsentSameChannelTemplate {
			if senderClaims == nil {
				return nil, errors.New("unauthorized source poll")
			}
			if _, status, _ := s.checkPollAccess(ctx, senderClaims, p, ""); status != 0 {
				return nil, errors.New("unauthorized source poll")
			}
			isCrossChannel := srcCanonChID != targetCanonChID || p.ChannelType != targetChannelType
			if isCrossChannel && !models.IsAdminRole(senderClaims.Role) {
				if s.isGlobalProtectContentActive(ctx, senderClaims) {
					return nil, errors.New("CHAT_FORWARDS_RESTRICTED")
				}
				if p.ChannelType == models.ChannelTypeGroup {
					srcGrp, gErr := s.store.GetGroup(ctx, srcCanonChID)
					if gErr != nil || srcGrp == nil || srcGrp.ProtectContent {
						return nil, errors.New("CHAT_FORWARDS_RESTRICTED")
					}
				} else if p.ChannelType == models.ChannelTypePerson {
					if peerUID := personChannelPeerUID(srcCanonChID, creatorUID); peerUID != "" && peerUID != creatorUID {
						myProt, peerProt := s.get1v1ProtectContentFlags(ctx, creatorUID, peerUID)
						if myProt || peerProt {
							return nil, errors.New("CHAT_FORWARDS_RESTRICTED")
						}
					}
				}
			}
		}
		srcPoll = p
	} else if pollMap != nil {
		hasRawOptMeta := false
		for k, v := range pollMap {
			if models.FoldJSONKeyASCII(k) == "option_meta_json" && v != nil {
				sv, ok := v.(string)
				if !ok {
					return nil, errors.New("invalid scheduled poll payload")
				}
				if trimmed := strings.TrimSpace(sv); trimmed != "" && trimmed != "{}" {
					hasRawOptMeta = true
				}
			}
		}
		parsed, _, err := ValidateAndNormalizeInlinePoll(pollMap, MaxPollOptions)
		if err != nil {
			return nil, err
		}
		if hasRawOptMeta && !allowPollExt {
			return nil, errors.New("poll extensions disabled by admin")
		}
		if code, msg := s.authorizeInlinePollPayloadMedia(ctx, senderClaims, pollMap); code != 0 {
			return nil, errors.New(msg)
		}
		if code, msg := s.authorizeInlinePollMedia(ctx, senderClaims, parsed); code != 0 {
			return nil, errors.New(msg)
		}
		srcPoll = parsed
	}
	if srcPoll == nil || len(srcPoll.Options) < 2 {
		return nil, errors.New("source poll not found")
	}
	if len(srcPoll.Options) > MaxPollOptions {
		return nil, errors.New("poll options exceed limit")
	}
	if PollHasExtensions(srcPoll) && !allowPollExt {
		return nil, errors.New("poll extensions disabled by admin")
	}
	return srcPoll, nil
}

// validateAndAuthorizeScheduledInlinePollPayload mirrors delivery-time resolveAndAuthorizeScheduledPoll
// at scheduled-message creation time so mixed-case keys, malformed option_meta_json/options, or
// unauthorized/protected/TTL inline poll media are rejected immediately (HTTP 400/403) before persistence.
func (s *Server) validateAndAuthorizeScheduledInlinePollPayload(ctx context.Context, claims *Claims, payload map[string]any) (int, string, string) {
	if payload == nil {
		return 0, "", ""
	}
	var pollMap map[string]any
	seenPoll := false
	hasPollID := false
	seenPollID := false
	for k, v := range payload {
		folded := models.FoldJSONKeyASCII(k)
		if folded == "poll_id" {
			if seenPollID || k != "poll_id" {
				return http.StatusBadRequest, "MESSAGE_POLL_INVALID", "无效的投票数据"
			}
			seenPollID = true
			if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
				hasPollID = true
			}
			continue
		}
		if folded == "poll" {
			if seenPoll || k != "poll" {
				return http.StatusBadRequest, "MESSAGE_POLL_INVALID", "无效的投票数据"
			}
			seenPoll = true
			if v == nil {
				continue
			}
			pm, ok := v.(map[string]any)
			if !ok {
				return http.StatusBadRequest, "MESSAGE_POLL_INVALID", "无效的投票数据"
			}
			pollMap = pm
		}
	}
	if pollMap == nil {
		return 0, "", ""
	}
	if code, msg := s.authorizeInlinePollPayloadMedia(ctx, claims, pollMap); code != 0 {
		return code, "", msg
	}
	seenNestedPollID := false
	for k, v := range pollMap {
		if models.FoldJSONKeyASCII(k) == "poll_id" {
			if seenNestedPollID || k != "poll_id" {
				return http.StatusBadRequest, "MESSAGE_POLL_INVALID", "无效的投票数据"
			}
			seenNestedPollID = true
			if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
				hasPollID = true
			}
		}
	}
	if hasPollID {
		return 0, "", ""
	}
	parsed, errCode, err := ValidateAndNormalizeInlinePoll(pollMap, MaxPollOptions)
	if err != nil {
		return http.StatusBadRequest, errCode, err.Error()
	}
	if code, msg := s.authorizeInlinePollMedia(ctx, claims, parsed); code != 0 {
		return code, "", msg
	}
	if strings.TrimSpace(parsed.OptionMetaJSON) != "" && parsed.OptionMetaJSON != "{}" {
		pollMap["option_meta_json"] = parsed.OptionMetaJSON
	}
	return 0, "", ""
}

func (s *Server) createClonedPollForDelivery(
	ctx context.Context,
	srcPoll *models.Poll,
	newMsgID, targetChannelID string,
	targetChannelType uint8,
	creatorUID string,
	payload map[string]any,
) (*models.Poll, error) {
	if s == nil || s.store == nil || srcPoll == nil || strings.TrimSpace(newMsgID) == "" || payload == nil {
		return nil, errors.New("invalid scheduled poll payload")
	}
	canonChannelID := auditChannelKey(creatorUID, targetChannelID, targetChannelType)
	cloned := models.ClonePollForDelivery(
		srcPoll,
		"poll_"+randomHex(6),
		newMsgID,
		canonChannelID,
		targetChannelType,
		creatorUID,
		time.Now().UTC(),
	)
	if err := s.store.CreatePoll(ctx, cloned); err != nil {
		return nil, err
	}
	payload["poll_id"] = cloned.PollID
	payload["poll"] = cloned
	if cloned.Description != "" {
		payload["description"] = cloned.Description
	}
	if strings.TrimSpace(firstStringField(payload, "text")) == "" && strings.TrimSpace(cloned.Question) != "" {
		payload["text"] = "[投票] " + cloned.Question
	}
	return cloned, nil
}

func (s *Server) cloneOrCreatePollForDelivery(
	ctx context.Context,
	senderClaims *Claims,
	newMsgID, targetChannelID string,
	targetChannelType uint8,
	creatorUID string,
	payload map[string]any,
) (*models.Poll, error) {
	srcPoll, err := s.resolveAndAuthorizeScheduledPoll(ctx, senderClaims, targetChannelID, targetChannelType, creatorUID, payload)
	if err != nil {
		return nil, err
	}
	return s.createClonedPollForDelivery(ctx, srcPoll, newMsgID, targetChannelID, targetChannelType, creatorUID, payload)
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持置顶操作")
			return
		}
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法置顶消息")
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
	chID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	if uint8(chTypeInt) == models.ChannelTypeGroup && !s.requireGroupPinRights(w, r, chID) {
		return
	}
	if uint8(chTypeInt) == models.ChannelTypePerson && chID != "" && chID != claims.UID {
		if models.IsSystemUser(chID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持取消置顶")
			return
		}
		if s.store.IsBlocked(r.Context(), chID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, chID) {
			writeErr(w, http.StatusForbidden, "已被对方拉黑或已拉黑对方，无法取消置顶")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, chID) {
			writeErr(w, http.StatusForbidden, "无权操作该私聊置顶")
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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
		if peer := personChannelPeerUID(origMsg.ChannelID, claims.UID); peer != "" && peer != claims.UID {
			if models.IsSystemUser(peer, "") {
				writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持互动回应")
				return
			}
			if s.store.IsBlocked(r.Context(), peer, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, peer) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法互动回应")
				return
			}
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
		FromName           string         `json:"from_name"`
		Text               string         `json:"text"`
		MsgType            int            `json:"msg_type"`
		MediaURL           string         `json:"media_url"`
		URL                string         `json:"url"`
		ThumbURL           string         `json:"thumb_url"`
		FileName           string         `json:"file_name"`
		FileID             string         `json:"file_id"`
		MimeType           string         `json:"mime_type"`
		Kind               string         `json:"kind,omitempty"`
		MediaKind          string         `json:"media_kind,omitempty"`
		IsGIF              bool           `json:"is_gif,omitempty"`
		IsAnimated         bool           `json:"is_animated,omitempty"`
		IsRound            bool           `json:"is_round,omitempty"`
		IsOriginal         bool           `json:"is_original,omitempty"`
		BuiltinGIFID       string         `json:"builtin_gif_id,omitempty"`
		SourceMessageID    string         `json:"-"`
		RawPayload         map[string]any `json:"-"`
		FwdFromIsBroadcast bool           `json:"-"`
		FwdFromChannelID   string         `json:"-"`
		FwdPostAuthor      string         `json:"-"`
		FwdDate            int64          `json:"-"`
		FwdFromPostID      int            `json:"-"`
		IsLocation         bool           `json:"-"`
		IsContact          bool           `json:"-"`
		HasBuiltinGIFRef   bool           `json:"-"`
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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

	const (
		maxForwardTargets  = 50
		maxForwardMessages = 100
	)
	if len(req.Targets) > maxForwardTargets {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次转发目标不能超过 %d 个", maxForwardTargets))
		return
	}
	if len(req.MessageIDs) > maxForwardMessages || len(req.Messages) > maxForwardMessages {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次转发消息条数不能超过 %d 条", maxForwardMessages))
		return
	}
	if len([]rune(strings.TrimSpace(req.SourceTitle))) > 200 {
		writeValidationErr(w, "MESSAGE_TOO_LONG", "合并转发标题不能超过 200 字")
		return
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
			if audit.ExpiresAt != nil && !audit.ExpiresAt.IsZero() && !audit.ExpiresAt.After(time.Now().UTC()) {
				writeErr(w, http.StatusForbidden, "已过期的消息不允许转发")
				return
			}
			if !s.canAccessChannel(r.Context(), claims, audit.ChannelID, audit.ChannelType) || s.isMessageHiddenForViewer(r.Context(), claims, audit) {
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
			if pm == nil {
				pm = map[string]any{}
			}
			if intFromAny(pm["ttl_seconds"]) > 0 || intFromAny(pm["media_ttl"]) > 0 {
				writeErr(w, http.StatusForbidden, "阅后即焚消息禁止转发")
				return
			}
			if ttlRead, _ := pm["ttl_read"].(bool); ttlRead {
				writeErr(w, http.StatusForbidden, "阅后即焚消息禁止转发")
				return
			}
			effMsgType := audit.MsgType
			if emt := intFromAny(pm["edited_msg_type"]); emt > 0 {
				effMsgType = emt
			} else if pt := intFromAny(pm["type"]); pt > 0 && effMsgType == 0 {
				effMsgType = pt
			}

			var fromName, fwdChannelID, fwdPostAuthor string
			var fwdIsBroadcast bool
			var fwdFromPostID int
			if audit.ChannelType == models.ChannelTypeGroup {
				if srcGrp, gErr := s.store.GetGroup(r.Context(), audit.ChannelID); gErr == nil && srcGrp != nil && srcGrp.Kind == models.GroupKindChannel {
					fwdIsBroadcast = true
					fwdChannelID = srcGrp.GroupID
					fromName = srcGrp.Name
					fwdFromPostID = audit.TGMsgID
					if srcGrp.SignaturesEnabled {
						fwdPostAuthor = firstStringField(pm, "post_author", "from_name")
						if fwdPostAuthor == "" {
							if origU, uErr := s.store.GetUserByUID(r.Context(), audit.FromUID); uErr == nil && origU != nil {
								fwdPostAuthor = origU.Nickname
								if fwdPostAuthor == "" {
									fwdPostAuthor = origU.Username
								}
							}
						}
					}
				}
			}
			if !fwdIsBroadcast {
				if prevBcast, _ := pm["fwd_from_is_broadcast"].(bool); prevBcast {
					fwdIsBroadcast = true
					fwdChannelID = firstStringField(pm, "fwd_from_channel_id")
					fromName = firstStringField(pm, "fwd_from_name", "forwarded_from")
					fwdPostAuthor = firstStringField(pm, "fwd_post_author")
					fwdFromPostID = intFromAny(pm["fwd_from_post_id"])
				} else {
					fromName, _ = pm["from_name"].(string)
					if fromName == "" {
						if origU, err := s.store.GetUserByUID(r.Context(), audit.FromUID); err == nil && origU != nil {
							fromName = origU.Nickname
							if fromName == "" {
								fromName = origU.Username
							}
						}
					}
				}
			}

			txt, _ := pm["text"].(string)
			mediaURL := firstStringField(pm, "url", "media_url")
			thumbURL, _ := pm["thumb_url"].(string)
			fileName, _ := pm["file_name"].(string)
			fileID := firstStringField(pm, "file_id", "media_file_id")
			mimeType, _ := pm["mime_type"].(string)
			kindStr := firstStringField(pm, "kind")
			mediaKindStr := firstStringField(pm, "media_kind")
			isGIFVal, _ := pm["is_gif"].(bool)
			isAnimVal, _ := pm["is_animated"].(bool)
			isRoundVal, _ := pm["is_round"].(bool)
			if !isRoundVal {
				isRoundVal, _ = pm["round_message"].(bool)
			}
			isOrigVal, _ := pm["is_original"].(bool)
			loaded = append(loaded, forwardMsg{
				FromName:           fromName,
				Text:               txt,
				MsgType:            effMsgType,
				MediaURL:           mediaURL,
				ThumbURL:           thumbURL,
				FileName:           fileName,
				FileID:             fileID,
				MimeType:           mimeType,
				Kind:               kindStr,
				MediaKind:          mediaKindStr,
				IsGIF:              isGIFVal,
				IsAnimated:         isAnimVal,
				IsRound:            isRoundVal,
				IsOriginal:         isOrigVal,
				SourceMessageID:    audit.MessageID,
				RawPayload:         pm,
				FwdFromIsBroadcast: fwdIsBroadcast,
				FwdFromChannelID:   fwdChannelID,
				FwdPostAuthor:      fwdPostAuthor,
				FwdDate:            audit.CreatedAt.Unix(),
				FwdFromPostID:      fwdFromPostID,
			})
		}
		if len(loaded) > 0 {
			req.Messages = loaded
		}
	}

	if len(req.Targets) == 0 || len(req.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "targets and messages required")
		return
	}
	if len(req.Messages) > maxForwardMessages {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次转发消息条数不能超过 %d 条", maxForwardMessages))
		return
	}

	// P0-R23-SRV-3 + SRV-15: Validate every req.Messages entry against strict client MsgType allowlist,
	// anti-bomb payload rules, feature flags, and media ownership/protect_content authorization.
	type fwdMsgMeta struct {
		mf           *models.MediaFile
		checkPayload map[string]any
	}
	msgMeta := make([]fwdMsgMeta, len(req.Messages))
	for i := range req.Messages {
		m := &req.Messages[i]
		typeCheckMap := map[string]any{}
		if m.MsgType != 0 {
			typeCheckMap["type"] = m.MsgType
		}
		validatedType, okType := parseAndValidateClientMsgType(typeCheckMap)
		if !okType {
			writeErr(w, http.StatusBadRequest, "不支持转发该消息类型")
			return
		}
		m.MsgType = validatedType

		if strings.TrimSpace(m.MediaURL) == "" && strings.TrimSpace(m.URL) != "" {
			m.MediaURL = m.URL
		}
		var attachedMF *models.MediaFile
		if strings.TrimSpace(m.FileID) != "" || strings.TrimSpace(m.MediaURL) != "" {
			mf, code, msg := s.authorizeMediaRef(r.Context(), claims, m.FileID, m.MediaURL)
			if code != 0 {
				writeErr(w, code, msg)
				return
			}
			attachedMF = mf
		}
		checkPayload := map[string]any{
			"type":           m.MsgType,
			"text":           m.Text,
			"file_name":      m.FileName,
			"file_id":        m.FileID,
			"media_url":      m.MediaURL,
			"url":            m.URL,
			"thumb_url":      m.ThumbURL,
			"builtin_gif_id": m.BuiltinGIFID,
		}
		if strings.TrimSpace(m.Kind) != "" {
			checkPayload["kind"] = strings.TrimSpace(m.Kind)
		}
		if m.IsRound {
			checkPayload["is_round"] = true
		}
		if m.IsOriginal {
			checkPayload["is_original"] = true
		}
		if m.RawPayload != nil {
			for _, k := range []string{
				"items", "media", "attachments",
				"media_file_id", "thumb_file_id", "video_file_id", "sticker_id", "gif_id",
				"thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url",
				"builtin_gif_id", "is_round", "round_message",
			} {
				if v, ok := m.RawPayload[k]; ok && v != nil {
					if cur, exists := checkPayload[k]; !exists || cur == "" {
						checkPayload[k] = v
					}
				}
			}
		}
		if code, msg := ValidatePayloadAntiBomb(checkPayload, m.MsgType); code != "" {
			writeValidationErr(w, code, msg)
			return
		}
		if code, msg := s.authorizePayloadMediaRefs(r.Context(), claims, checkPayload); code != 0 {
			writeErr(w, code, msg)
			return
		}
		if attachedMF == nil {
			attachedMF, _ = s.resolvePayloadMediaFile(r.Context(), m.FileID, m.MediaURL)
		}
		if attachedMF == nil && strings.TrimSpace(m.URL) != "" && strings.TrimSpace(m.URL) != strings.TrimSpace(m.MediaURL) {
			attachedMF, _ = s.resolvePayloadMediaFile(r.Context(), "", m.URL)
		}
		if attachedMF == nil && m.RawPayload != nil {
			attachedMF, _ = s.resolvePayloadMapMediaFile(r.Context(), m.RawPayload)
		}

		kindLower := strings.ToLower(strings.TrimSpace(m.Kind))
		mkLower := strings.ToLower(strings.TrimSpace(m.MediaKind))
		effMime := authoritativeEffectiveMime(attachedMF, m.MimeType)
		builtinGIFID := strings.TrimSpace(m.BuiltinGIFID)
		if builtinGIFID == "" && m.RawPayload != nil {
			builtinGIFID = strings.TrimSpace(firstStringField(m.RawPayload, "builtin_gif_id"))
		}
		hasBuiltinGIFRef := hasPayloadBuiltinGIFRef(checkPayload, m.URL, m.MediaURL, m.ThumbURL) || hasPayloadBuiltinGIFRef(m.RawPayload)
		msgMeta[i] = fwdMsgMeta{mf: attachedMF, checkPayload: checkPayload}
		isGIF := s.isAuthoritativeGIFMedia(r.Context(), m.MsgType, attachedMF, m.IsGIF || m.IsAnimated, kindLower, m.MimeType, builtinGIFID, m.URL, m.MediaURL, checkPayload)
		if isGIF && m.RawPayload != nil {
			if (attachedMF == nil && payloadHasNonBuiltinSecondaryMedia(m.RawPayload)) ||
				(attachedMF != nil && s.payloadHasUnrelatedSecondaryMediaForMF(r.Context(), m.RawPayload, attachedMF)) {
				isGIF = false
			}
		}
		if code, msg := s.validatePayloadMediaKindCompatibility(r.Context(), m.MsgType, isGIF, checkPayload, attachedMF); code != 0 {
			writeErr(w, code, msg)
			return
		}
		isRound := m.IsRound || isRoundVideoKindStringAPI(kindLower) || isRoundVideoMediaFileKindAPI(attachedMF) || payloadIsRoundVideoFlag(m.RawPayload, "")
		if isRound {
			checkPayload["is_round"] = true
			checkPayload["round_message"] = true
			checkPayload["kind"] = "video_note"
		}
		isLocation := kindLower == "location" || kindLower == "geo" || kindLower == "geo_live" || kindLower == "venue" ||
			mkLower == "geo" || mkLower == "geo_live" || mkLower == "venue"
		isContact := kindLower == "contact" || mkLower == "contact"
		if m.RawPayload != nil {
			if _, ok := m.RawPayload["geo"].(map[string]any); ok {
				isLocation = true
			}
			if _, ok := m.RawPayload["location"].(map[string]any); ok {
				isLocation = true
			}
			if _, ok := m.RawPayload["contact"].(map[string]any); ok {
				isContact = true
			}
		}
		m.IsGIF = isGIF
		m.HasBuiltinGIFRef = hasBuiltinGIFRef
		if !isGIF {
			m.IsAnimated = false
			m.BuiltinGIFID = ""
		}
		m.IsRound = isRound
		m.IsLocation = isLocation
		m.IsContact = isContact
		if attachedMF != nil && strings.TrimSpace(attachedMF.MimeType) != "" {
			m.MimeType = attachedMF.MimeType
		} else if effMime != "" && m.MimeType == "" {
			m.MimeType = effMime
		}

		if !req.MergeCard {
			for _, feat := range s.requiredBroadcastFeatureFlags(m.MsgType, isGIF, isRound, isLocation, isContact, m.IsOriginal, effMime) {
				if !s.requireFeature(w, r, feat) {
					return
				}
			}
			if !isGIF && hasBuiltinGIFRef {
				if !s.requireFeature(w, r, "allow_stickers_and_gif") {
					return
				}
			}
			if code, errMsg := s.checkSecondaryPayloadMediaFlags(r.Context(), claims, m.MsgType, checkPayload, attachedMF); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
			if m.RawPayload != nil {
				if code, errMsg := s.checkSecondaryPayloadMediaFlags(r.Context(), claims, m.MsgType, m.RawPayload, attachedMF); code != 0 {
					writeErr(w, code, errMsg)
					return
				}
			}
		}
	}

	for i := range req.Targets {
		req.Targets[i].ChannelID = strings.TrimSpace(req.Targets[i].ChannelID)
		t := req.Targets[i]
		if t.ChannelID == "" {
			writeErr(w, http.StatusBadRequest, "目标会话 channel_id 不能为空")
			return
		}
		chType := t.ChannelType
		if chType == 0 {
			chType = models.ChannelTypePerson
		}
		if chType == models.ChannelTypeGroup {
			if !s.requireGroupMember(w, r, t.ChannelID) {
				return
			}
			if grp, err := s.store.GetGroup(r.Context(), t.ChannelID); err == nil && grp != nil {
				mergeTitleHasLink := req.MergeCard && textOrEntitiesContainURL(req.SourceTitle, nil)
				for idx, m := range req.Messages {
					var rawEntities any
					hasLP := false
					if m.RawPayload != nil {
						rawEntities = m.RawPayload["entities"]
						if lp, ok := m.RawPayload["link_preview"]; ok && lp != nil {
							hasLP = true
						}
					}
					hasLink := hasLP || textOrEntitiesContainURL(m.Text, rawEntities) || mergeTitleHasLink
					if req.MergeCard && textOrEntitiesContainURL(m.FromName, nil) {
						hasLink = true
					}
					if code, msg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, grp, m.IsLocation || m.IsContact, hasLink); code != 0 {
						writeErr(w, code, msg)
						return
					}
					if code, msg := s.checkGroupSendRestrictions(r.Context(), claims, grp, m.MsgType, m.IsGIF, false); code != 0 {
						writeErr(w, code, msg)
						return
					}
					if !req.MergeCard {
						if code, msg := s.checkGroupPayloadMediaRestrictions(r.Context(), claims, grp, msgMeta[idx].checkPayload, msgMeta[idx].mf, m.HasBuiltinGIFRef); code != 0 {
							writeErr(w, code, msg)
							return
						}
						if m.RawPayload != nil {
							if code, msg := s.checkGroupPayloadMediaRestrictions(r.Context(), claims, grp, m.RawPayload, msgMeta[idx].mf, m.HasBuiltinGIFRef); code != 0 {
								writeErr(w, code, msg)
								return
							}
						}
					}
				}
			}
		} else {
			if models.IsSystemUser(t.ChannelID, "") {
				writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持转发消息")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, t.ChannelID) {
				writeErr(w, http.StatusForbidden, "当前暂不支持向非好友转发消息")
				return
			}
			if t.ChannelID != claims.UID && (s.store.IsBlocked(r.Context(), t.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, t.ChannelID)) {
				writeErr(w, http.StatusForbidden, "对方已拒收您的消息")
				return
			}
		}
	}

	realNickname := ""
	if u, err := s.store.GetUserByUID(r.Context(), claims.UID); err == nil && u != nil {
		realNickname = u.Nickname
	}

	sentIDs := make([]string, 0)
	for _, tg := range req.Targets {
		chType := tg.ChannelType
		if chType == 0 {
			chType = models.ChannelTypePerson
		}
		var expiresAt *time.Time
		if effectiveTTL := s.resolveEffectiveAutoDeleteTTL(r.Context(), claims.UID, tg.ChannelID, chType, 0); effectiveTTL > 0 {
			exp := time.Now().Add(time.Duration(effectiveTTL) * time.Second)
			expiresAt = &exp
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
			title := strings.TrimSpace(req.SourceTitle)
			if title == "" {
				title = "聊天记录"
			}
			payload := map[string]any{
				"type":           models.MsgTypeMergedForward,
				"message_id":     msgID,
				"from_uid":       claims.UID,
				"from_name":      realNickname,
				"text":           title + "的聊天记录",
				"merged_records": records,
				"sent_at":        time.Now().UTC().Format(time.RFC3339),
			}
			if expiresAt != nil {
				payload["expires_at"] = expiresAt.UTC().Format(time.RFC3339)
			}
			raw, _ := json.Marshal(payload)
			audit := &models.AuditMessage{
				MessageID:   msgID,
				ChannelID:   auditChannelKey(claims.UID, tg.ChannelID, chType),
				ChannelType: chType,
				FromUID:     claims.UID,
				MsgType:     models.MsgTypeMergedForward,
				PayloadJSON: string(raw),
				ExpiresAt:   expiresAt,
			}
			_ = s.store.SaveAuditMessage(r.Context(), audit)
			if audit.TGMsgID > 0 {
				payload["tg_msg_id"] = audit.TGMsgID
				if upd, mErr := json.Marshal(payload); mErr == nil {
					raw = upd
				}
			}
			if s.messenger != nil {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, tg.ChannelID, chType, raw)
			}
			pushPreview := title + "的聊天记录"
			if s.ShouldRedactPushPreview(r.Context(), claims.UID, tg.ChannelID, chType, payload) {
				pushPreview = "您有一条新消息"
			}
			s.NotifyWebPushMessage(r.Context(), claims.UID, tg.ChannelID, chType, realNickname, pushPreview)
			s.NotifyMessageAPNs(r.Context(), claims.UID, tg.ChannelID, chType, audit.TGMsgID, realNickname, pushPreview)
			sentIDs = append(sentIDs, msgID)
			continue
		}

		for _, m := range req.Messages {
			msgID := uuid.NewString()
			mType := m.MsgType
			payload := map[string]any{
				"type":       mType,
				"message_id": msgID,
				"from_uid":   claims.UID,
				"from_name":  realNickname,
				"text":       m.Text,
				"url":        m.MediaURL,
				"file_name":  m.FileName,
				"sent_at":    time.Now().UTC().Format(time.RFC3339),
			}
			if m.RawPayload != nil {
				for _, keepKey := range []string{
					"kind", "media_kind", "is_gif", "is_animated", "no_sound", "is_round", "round_message",
					"geo", "location", "venue", "contact", "dice", "emoji", "value",
					"thumb_url", "preview_url", "display_url", "poster_url",
					"width", "height", "duration_ms", "waveform", "entities",
					"sticker_id", "pack_id", "builtin_gif_id", "todo",
				} {
					if v, exists := m.RawPayload[keepKey]; exists && v != nil {
						payload[keepKey] = v
					}
				}
			}
			if m.ThumbURL != "" {
				payload["thumb_url"] = m.ThumbURL
			}
			if m.FileID != "" {
				payload["file_id"] = m.FileID
			}
			if m.MimeType != "" {
				payload["mime_type"] = m.MimeType
			}
			if m.IsGIF {
				payload["is_gif"] = true
				payload["is_animated"] = true
			} else {
				delete(payload, "is_gif")
				delete(payload, "builtin_gif_id")
				if mType != models.MsgTypeSticker {
					delete(payload, "is_animated")
				}
				if kStr, _ := payload["kind"].(string); strings.EqualFold(strings.TrimSpace(kStr), "gif") {
					delete(payload, "kind")
				}
			}
			if m.IsRound {
				payload["is_round"] = true
				payload["round_message"] = true
				payload["kind"] = "video_note"
			}
			if !req.HideSender {
				if m.FwdFromIsBroadcast {
					payload["fwd_from_is_broadcast"] = true
					if m.FwdFromChannelID != "" {
						payload["fwd_from_channel_id"] = m.FwdFromChannelID
					}
					if m.FromName != "" {
						payload["fwd_from_name"] = m.FromName
						payload["forwarded_from"] = m.FromName
					}
					if m.FwdDate > 0 {
						payload["fwd_date"] = m.FwdDate
					}
					if m.FwdFromPostID > 0 {
						payload["fwd_from_post_id"] = m.FwdFromPostID
					}
					if m.FwdPostAuthor != "" {
						payload["fwd_post_author"] = m.FwdPostAuthor
					}
				} else if m.FromName != "" {
					payload["forwarded_from"] = m.FromName
					payload["fwd_from_name"] = m.FromName
				}
			}
			if expiresAt != nil {
				payload["expires_at"] = expiresAt.UTC().Format(time.RFC3339)
			}
			if mType == models.MsgTypeTodoList {
				if _, tErr := s.cloneOrCreateTodoListForDelivery(r.Context(), m.SourceMessageID, msgID, tg.ChannelID, chType, claims.UID, payload, true); tErr != nil {
					writeErr(w, http.StatusInternalServerError, "待办清单转发克隆失败")
					return
				}
			}
			raw, _ := json.Marshal(payload)
			audit := &models.AuditMessage{
				MessageID:   msgID,
				ChannelID:   auditChannelKey(claims.UID, tg.ChannelID, chType),
				ChannelType: chType,
				FromUID:     claims.UID,
				MsgType:     mType,
				PayloadJSON: string(raw),
				ExpiresAt:   expiresAt,
			}
			_ = s.store.SaveAuditMessage(r.Context(), audit)
			if audit.TGMsgID > 0 {
				payload["tg_msg_id"] = audit.TGMsgID
				if upd, mErr := json.Marshal(payload); mErr == nil {
					raw = upd
				}
			}
			if s.messenger != nil {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, tg.ChannelID, chType, raw)
			}
			pushPreview := strings.TrimSpace(m.Text)
			if pushPreview == "" {
				switch mType {
				case models.MsgTypeImage, models.MsgTypeAlbum:
					pushPreview = "[图片]"
				case models.MsgTypeVoice:
					pushPreview = "[语音消息]"
				case models.MsgTypeVideoNote:
					pushPreview = "[视频消息]"
				case models.MsgTypeSticker:
					pushPreview = "[贴纸]"
				case models.MsgTypeFile:
					pushPreview = "[文件]"
				default:
					pushPreview = "转发了一条消息"
				}
			}
			if s.ShouldRedactPushPreview(r.Context(), claims.UID, tg.ChannelID, chType, payload) {
				pushPreview = "您有一条新消息"
			}
			s.NotifyWebPushMessage(r.Context(), claims.UID, tg.ChannelID, chType, realNickname, pushPreview)
			s.NotifyMessageAPNs(r.Context(), claims.UID, tg.ChannelID, chType, audit.TGMsgID, realNickname, pushPreview)
			sentIDs = append(sentIDs, msgID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"forwarded_ids": sentIDs})
}

func pollCanonicalChannelID(p *models.Poll) string {
	if p == nil {
		return ""
	}
	chID := strings.TrimSpace(p.ChannelID)
	if chID == "" {
		return ""
	}
	if p.ChannelType == models.ChannelTypePerson && !strings.HasPrefix(chID, "p:") {
		if strings.TrimSpace(p.CreatorUID) != "" {
			return canonicalPersonChannel(p.CreatorUID, chID)
		}
		return ""
	}
	return chID
}

func pollDeliveryTargetID(p *models.Poll, actorUID string) string {
	canon := pollCanonicalChannelID(p)
	if canon == "" {
		return ""
	}
	if p.ChannelType == models.ChannelTypeGroup {
		return canon
	}
	if peer := personChannelPeerUID(canon, actorUID); peer != "" {
		return peer
	}
	if a, b, ok := parsePersonChannelParticipants(canon); ok {
		if a != actorUID {
			return a
		}
		return b
	}
	return ""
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
		ChannelID             string   `json:"channel_id"`
		ChannelType           uint8    `json:"channel_type"`
		Question              string   `json:"question"`
		Description           string   `json:"description"`
		Options               []string `json:"options"`
		AllowMultiple         bool     `json:"allow_multiple"`
		MultiSelect           bool     `json:"multi_select"`
		IsAnonymous           *bool    `json:"is_anonymous"`
		Anonymous             *bool    `json:"anonymous"`
		IsQuiz                bool     `json:"is_quiz"`
		OpenAnswers           bool     `json:"open_answers"`
		ShuffleAnswers        bool     `json:"shuffle_answers"`
		RevotingDisabled      bool     `json:"revoting_disabled"`
		HideResultsUntilClose bool     `json:"hide_results_until_close"`
		OptionMetaJSON        string   `json:"option_meta_json"`
		CorrectOption         *int     `json:"correct_option"`
		CorrectAnswers        []any    `json:"correct_answers"`
		Solution              string   `json:"solution"`
		ClosePeriod           int      `json:"close_period"`
		CloseDate             int64    `json:"close_date"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	description := strings.TrimSpace(req.Description)
	rawOptMeta := strings.TrimSpace(req.OptionMetaJSON)
	hasPollExt := description != "" || req.OpenAnswers || req.ShuffleAnswers || req.RevotingDisabled || req.HideResultsUntilClose || (rawOptMeta != "" && rawOptMeta != "{}")
	if hasPollExt && !s.requireFeature(w, r, "allow_poll_extensions") {
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id 不能为空")
		return
	}
	question := strings.TrimSpace(req.Question)
	if question == "" {
		writeErr(w, http.StatusBadRequest, "投票主题不能为空且至少包含 2 个选项")
		return
	}
	if code, msg := ValidateMessageLength(question, false); code != "" {
		writeValidationErr(w, code, msg)
		return
	}
	if description != "" {
		if code, msg := ValidateMessageLength(description, false); code != "" {
			writeValidationErr(w, code, msg)
			return
		}
	}
	opts := make([]models.PollOption, 0, len(req.Options))
	for _, text := range req.Options {
		t := strings.TrimSpace(text)
		if t == "" {
			continue
		}
		if len([]rune(t)) > 200 {
			writeValidationErr(w, "MESSAGE_TOO_LONG", "单个投票选项不能超过 200 字")
			return
		}
		opts = append(opts, models.PollOption{Index: len(opts), Text: t, VoterUIDs: []string{}})
	}
	if len(opts) < 2 {
		writeErr(w, http.StatusBadRequest, "投票主题不能为空且至少包含 2 个有效选项")
		return
	}
	if len(opts) > MaxPollOptions {
		writeValidationErr(w, "MESSAGE_TOO_LONG", fmt.Sprintf("投票选项超过上限（最多 %d 个）", MaxPollOptions))
		return
	}
	if len(opts) > MaxPollOptionsLegacy && !s.requireFeature(w, r, "allow_poll_extensions") {
		return
	}
	solution := strings.TrimSpace(req.Solution)
	if len([]rune(solution)) > 500 {
		writeValidationErr(w, "MESSAGE_TOO_LONG", "测验解析不能超过 500 字")
		return
	}
	isAnonymous := false
	if req.IsAnonymous != nil {
		isAnonymous = *req.IsAnonymous
	} else if req.Anonymous != nil {
		isAnonymous = *req.Anonymous
	}
	allowMultiple := (req.AllowMultiple || req.MultiSelect) && !req.IsQuiz
	correctOpt := -1
	var correctAnswers []int
	if req.IsQuiz {
		correctOpt = 0
		if req.CorrectOption != nil {
			correctOpt = *req.CorrectOption
		} else if len(req.CorrectAnswers) > 0 {
			switch v := req.CorrectAnswers[0].(type) {
			case float64:
				correctOpt = int(v)
			case string:
				if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					correctOpt = parsed
				}
			}
		}
		if correctOpt < 0 || correctOpt >= len(opts) {
			writeErr(w, http.StatusBadRequest, "测验正确答案索引无效")
			return
		}
		correctAnswers = []int{correctOpt}
	}
	closePeriod := req.ClosePeriod
	if closePeriod < 0 {
		closePeriod = 0
	} else if closePeriod > maxPollClosePeriodSec {
		closePeriod = maxPollClosePeriodSec
	}
	var closeDate *time.Time
	if req.CloseDate < 0 || req.CloseDate > maxPollCloseDateUnix {
		writeErr(w, http.StatusBadRequest, "投票截止时间无效")
		return
	}
	if req.CloseDate > 0 {
		t := time.Unix(req.CloseDate, 0).UTC()
		closeDate = &t
	} else if closePeriod > 0 {
		t := time.Now().UTC().Add(time.Duration(closePeriod) * time.Second)
		closeDate = &t
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypeGroup
	}
	if req.ChannelType != models.ChannelTypeGroup && req.ChannelType != models.ChannelTypePerson {
		writeErr(w, http.StatusBadRequest, "无效的会话类型")
		return
	}
	optMetaJSON, metaErr := sanitizePollOptionMetaJSON(rawOptMeta)
	if metaErr != nil {
		writeErr(w, http.StatusBadRequest, metaErr.Error())
		return
	}
	if code, msg := s.authorizePollOptionMetaJSON(r.Context(), claims, optMetaJSON); code != 0 {
		writeErr(w, code, msg)
		return
	}
	canonChannelID := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	msgID := uuid.NewString()
	pollID := "poll_" + randomHex(6)
	poll := &models.Poll{
		PollID:                pollID,
		MessageID:             msgID,
		ChannelID:             canonChannelID,
		ChannelType:           req.ChannelType,
		CreatorUID:            claims.UID,
		Question:              question,
		Description:           description,
		AllowMultiple:         allowMultiple,
		IsAnonymous:           isAnonymous,
		IsQuiz:                req.IsQuiz,
		OpenAnswers:           req.OpenAnswers,
		ShuffleAnswers:        req.ShuffleAnswers,
		RevotingDisabled:      req.RevotingDisabled,
		HideResultsUntilClose: req.HideResultsUntilClose,
		OptionMetaJSON:        optMetaJSON,
		CorrectOption:         correctOpt,
		CorrectAnswers:        correctAnswers,
		Solution:              solution,
		ClosePeriod:           closePeriod,
		CloseDate:             closeDate,
		Options:               opts,
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
		if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
			return
		}
		grp, err := s.store.GetGroup(r.Context(), req.ChannelID)
		if err != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, grp, false, PollContainsLink(poll)); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
		if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, grp, models.MsgTypePoll, false, true); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
	} else {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持发起投票")
			return
		}
		if req.ChannelID != claims.UID && (s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID)) {
			writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法发起投票")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "当前暂不支持向非好友发送投票")
			return
		}
	}
	if err := s.store.CreatePoll(r.Context(), poll); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	realNickname := ""
	if u, err := s.store.GetUserByUID(r.Context(), claims.UID); err == nil && u != nil {
		realNickname = u.Nickname
	}
	payload := map[string]any{
		"type":       models.MsgTypePoll,
		"message_id": msgID,
		"from_uid":   claims.UID,
		"from_name":  realNickname,
		"text":       "[投票] " + poll.Question,
		"poll_id":    poll.PollID,
		"poll":       poll,
		"sent_at":    time.Now().UTC().Format(time.RFC3339),
	}
	var expiresAt *time.Time
	if effectiveTTL := s.resolveEffectiveAutoDeleteTTL(r.Context(), claims.UID, req.ChannelID, req.ChannelType, 0); effectiveTTL > 0 {
		exp := time.Now().Add(time.Duration(effectiveTTL) * time.Second)
		expiresAt = &exp
		payload["expires_at"] = exp.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(payload)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   canonChannelID,
		ChannelType: req.ChannelType,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypePoll,
		PayloadJSON: string(raw),
		ExpiresAt:   expiresAt,
	}
	_ = s.store.SaveAuditMessage(r.Context(), audit)
	if audit.TGMsgID > 0 {
		payload["tg_msg_id"] = audit.TGMsgID
		if upd, mErr := json.Marshal(payload); mErr == nil {
			raw = upd
			audit.PayloadJSON = string(upd)
		}
	}
	if s.messenger != nil {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, raw)
	}
	s.clearUserDraftOnSend(r.Context(), claims.UID, req.ChannelID, req.ChannelType)
	pushPreview := "[投票] " + poll.Question
	if s.ShouldRedactPushPreview(r.Context(), claims.UID, req.ChannelID, req.ChannelType, payload) {
		pushPreview = "您有一条新消息"
	}
	s.NotifyWebPushMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, realNickname, pushPreview)
	s.NotifyMessageAPNs(r.Context(), claims.UID, req.ChannelID, req.ChannelType, audit.TGMsgID, realNickname, pushPreview)
	writeJSON(w, http.StatusCreated, map[string]any{
		"poll":       poll,
		"message_id": msgID,
		"tg_msg_id":  audit.TGMsgID,
		"message":    audit,
	})
}

func (s *Server) handleGetPoll(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	poll, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || poll == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	if _, code, errMsg := s.checkPollAccess(r.Context(), claims, poll, "无权查看该投票"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"poll": models.SanitizePollForViewer(poll, claims.UID, claims.Role)})
}

func (s *Server) handleVotePoll(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	existing, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	canonChID, code, errMsg := s.checkPollAccess(r.Context(), claims, existing, "无权参与该投票")
	if code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if existing.ChannelType != models.ChannelTypeGroup {
		if peer := personChannelPeerUID(canonChID, claims.UID); peer != "" && peer != claims.UID {
			if models.IsSystemUser(peer, "") {
				writeErr(w, http.StatusForbidden, "官方服务通知账号不支持投票互动")
				return
			}
			if s.store.IsBlocked(r.Context(), peer, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, peer) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法参与投票")
				return
			}
		}
	}
	var req struct {
		OptionIndices []int `json:"option_indices"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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
		case errors.Is(err, store.ErrPollOptionInvalid):
			writeErr(w, http.StatusBadRequest, "投票选项无效")
		default:
			writeErr(w, http.StatusNotFound, err.Error())
		}
		return
	}
	s.broadcastPollUpdated(r.Context(), claims.UID, poll)
	writeJSON(w, http.StatusOK, map[string]any{"poll": models.SanitizePollForViewer(poll, claims.UID, claims.Role)})
}

func (s *Server) handleClosePoll(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	existing, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	canonChID := pollCanonicalChannelID(existing)
	if !models.IsAdminRole(claims.Role) {
		var code int
		var errMsg string
		canonChID, code, errMsg = s.checkPollAccess(r.Context(), claims, existing, "无权访问该投票所在会话")
		if code != 0 {
			writeErr(w, code, errMsg)
			return
		}
	}
	canClose := existing.CreatorUID == claims.UID || models.IsAdminRole(claims.Role)
	if !canClose && existing.ChannelType == models.ChannelTypeGroup && canonChID != "" {
		canClose = s.store.IsGroupAdminOrOwner(r.Context(), canonChID, claims.UID)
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
	s.broadcastPollUpdated(r.Context(), claims.UID, poll)
	writeJSON(w, http.StatusOK, map[string]any{"poll": models.SanitizePollForViewer(poll, claims.UID, claims.Role)})
}

func (s *Server) handleCreateScheduledMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_scheduled_messages") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID          string          `json:"channel_id"`
		ChannelType        uint8           `json:"channel_type"`
		TopicID            string          `json:"topic_id"`
		Payload            map[string]any  `json:"payload"`
		SendAt             string          `json:"send_at"`
		IsRound            bool            `json:"is_round"`
		HasSpoiler         bool            `json:"has_spoiler"`
		TTLSeconds         int             `json:"ttl_seconds"`
		EffectID             json.RawMessage `json:"effect_id"`
		IsSilent             bool            `json:"is_silent"`
		Silent               bool            `json:"silent"`
		ScheduleWhenOnline   bool            `json:"schedule_when_online"`
		RepeatPeriodSec      int             `json:"repeat_period_sec"`
		ScheduleRepeatPeriod int             `json:"schedule_repeat_period"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	repeatPeriod := req.RepeatPeriodSec
	if repeatPeriod == 0 && req.ScheduleRepeatPeriod != 0 {
		repeatPeriod = req.ScheduleRepeatPeriod
	}
	if repeatPeriod != 0 {
		if !s.requireFeature(w, r, "allow_repeat_scheduled") {
			return
		}
		if !models.IsAllowedRepeatPeriod(repeatPeriod) {
			writeErr(w, http.StatusBadRequest, "重复定时周期仅支持每天/每周/每两周/每月/每年（>= 86400 秒）")
			return
		}
		activeRepeat, cntErr := s.store.CountActiveRepeatingScheduledMessages(r.Context(), claims.UID)
		if cntErr == nil && activeRepeat >= models.MaxActiveRepeatSchedulesPerUser {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("活跃重复定时消息已达上限（最多 %d 个）", models.MaxActiveRepeatSchedulesPerUser))
			return
		}
	}
	if strings.TrimSpace(req.ChannelID) == "" || req.Payload == nil {
		writeErr(w, http.StatusBadRequest, "channel_id and payload required")
		return
	}
	if tid := strings.TrimSpace(req.TopicID); tid != "" {
		req.Payload["topic_id"] = tid
	}
	isStructuredMedia, hasLinkPreview, _, okStruct := s.validateAndNormalizeStructuredPayload(w, r, claims, req.Payload)
	if !okStruct {
		return
	}
	isRound, _, mediaTTL, effectID, schedWhenOnline := normalizeParityMessagePayload(
		req.Payload,
		req.IsRound,
		req.HasSpoiler,
		req.IsSilent || req.Silent,
		req.TTLSeconds,
		parseEffectIDRaw(req.EffectID),
		req.ScheduleWhenOnline,
	)
	if mediaTTL <= 0 {
		if mt := intFromAny(req.Payload["media_ttl"]); mt > 0 {
			mediaTTL = mt
			req.Payload["ttl_seconds"] = mt
		}
	}
	var sendAt time.Time
	var err error
	if strings.TrimSpace(req.SendAt) == "" && schedWhenOnline {
		sendAt = time.Now().UTC().Add(7 * 24 * time.Hour)
	} else {
		sendAt, err = time.Parse(time.RFC3339, req.SendAt)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid send_at RFC3339 timestamp")
			return
		}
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
		if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
			return
		}
	}
	if code, msg := s.authorizePayloadMediaRefs(r.Context(), claims, req.Payload); code != 0 {
		writeErr(w, code, msg)
		return
	}
	isAnimatedPayload, _ := req.Payload["is_animated"].(bool)
	isGIFFlagPayload, _ := req.Payload["is_gif"].(bool)
	payloadMime, _ := req.Payload["mime_type"].(string)
	payloadKind, _ := req.Payload["kind"].(string)
	payloadBuiltinGIF, _ := req.Payload["builtin_gif_id"].(string)
	attachedMF, _ := s.resolvePayloadMapMediaFile(r.Context(), req.Payload)
	payloadURL, _ := req.Payload["url"].(string)
	payloadMediaURL, _ := req.Payload["media_url"].(string)
	hasBuiltinGIFRef := hasPayloadBuiltinGIFRef(req.Payload)
	isGIFPayload := s.isAuthoritativeGIFMedia(r.Context(), msgType, attachedMF, isAnimatedPayload || isGIFFlagPayload, payloadKind, payloadMime, payloadBuiltinGIF, payloadURL, payloadMediaURL, req.Payload)
	if !isGIFPayload {
		if attachedMF != nil && strings.TrimSpace(attachedMF.MimeType) != "" {
			if strings.EqualFold(strings.TrimSpace(payloadMime), "image/gif") && !strings.EqualFold(strings.TrimSpace(attachedMF.MimeType), "image/gif") {
				req.Payload["mime_type"] = attachedMF.MimeType
			}
		}
		delete(req.Payload, "is_gif")
		delete(req.Payload, "builtin_gif_id")
		if msgType != models.MsgTypeSticker {
			delete(req.Payload, "is_animated")
		}
		if strings.EqualFold(strings.TrimSpace(payloadKind), "gif") {
			delete(req.Payload, "kind")
		}
	}
	if code, msg := s.validatePayloadMediaKindCompatibility(r.Context(), msgType, isGIFPayload, req.Payload, attachedMF); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if isGIFPayload {
		req.Payload["is_animated"] = true
		if !s.requireFeature(w, r, "allow_stickers_and_gif") {
			return
		}
	} else {
		switch msgType {
		case models.MsgTypeImage, models.MsgTypeAlbum:
			if !s.requireFeature(w, r, "allow_send_image") {
				return
			}
			if orig, _ := req.Payload["is_original"].(bool); orig {
				if !s.requireFeature(w, r, "allow_send_original_image") {
					return
				}
			}
		case models.MsgTypeFile:
			if !s.requireFeature(w, r, "allow_send_file") {
				return
			}
			effMime := authoritativeEffectiveMime(attachedMF, payloadMime)
			if effMime == "image/gif" {
				if !s.requireFeature(w, r, "allow_stickers_and_gif") {
					return
				}
			} else if strings.HasPrefix(effMime, "image/") {
				if !s.requireFeature(w, r, "allow_send_image") {
					return
				}
				if !s.requireFeature(w, r, "allow_send_original_image") {
					return
				}
			}
			if strings.HasPrefix(effMime, "video/") {
				if !s.requireFeature(w, r, "allow_send_video") {
					return
				}
			}
		case models.MsgTypeVoice:
			if !s.requireFeature(w, r, "allow_send_voice") {
				return
			}
		case models.MsgTypeVideoNote:
			isRoundVideo := isRound || isRoundVideoKindStringAPI(payloadKind) || isRoundVideoMediaFileKindAPI(attachedMF)
			if isRoundVideo {
				if !s.requireFeature(w, r, "allow_video_notes") {
					return
				}
				req.Payload["is_round"] = true
				req.Payload["round_message"] = true
				req.Payload["kind"] = "video_note"
			} else {
				if !s.requireFeature(w, r, "allow_send_video") {
					return
				}
			}
		case models.MsgTypeSticker:
			if !s.requireFeature(w, r, "allow_stickers_and_gif") {
				return
			}
		case models.MsgTypeDice:
			if !s.requireFeature(w, r, "allow_dice_games") {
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
		if hasBuiltinGIFRef && !s.requireFeature(w, r, "allow_stickers_and_gif") {
			return
		}
	}
	if msgType == models.MsgTypePoll {
		if !s.requireFeature(w, r, "allow_create_poll") {
			return
		}
		if code, errCode, msg := s.validateAndAuthorizeScheduledInlinePollPayload(r.Context(), claims, req.Payload); code != 0 {
			if errCode == "MESSAGE_TOO_LONG" {
				writeValidationErr(w, errCode, msg)
			} else {
				writeErr(w, code, msg)
			}
			return
		}
	} else {
		for k := range req.Payload {
			folded := models.FoldJSONKeyASCII(k)
			if folded == "poll" || folded == "poll_id" {
				delete(req.Payload, k)
			}
		}
	}
	if code, errMsg := s.checkSecondaryPayloadMediaFlags(r.Context(), claims, msgType, req.Payload, attachedMF); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if effectID != "" && !s.requireFeature(w, r, "allow_message_effects") {
		return
	}
	if mediaTTL > 0 && !s.requireFeature(w, r, "allow_auto_delete") {
		return
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if g, gErr := s.store.GetGroup(r.Context(), req.ChannelID); gErr == nil && g != nil {
			hasLink := hasLinkPreview || textOrEntitiesContainURL(firstStringField(req.Payload, "text"), req.Payload["entities"])
			if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, g, isStructuredMedia, hasLink); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
			if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, msgType, isGIFPayload, false); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
			if code, errMsg := s.checkGroupPayloadMediaRestrictions(r.Context(), claims, g, req.Payload, attachedMF, hasBuiltinGIFRef); code != 0 {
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
	isSilentSched := req.IsSilent || req.Silent
	if isSilentSched {
		req.Payload["silent"] = true
		req.Payload["is_silent"] = true
	}
	raw, _ := json.Marshal(req.Payload)
	sm := &models.ScheduledMessage{
		ID:              "sch_" + randomHex(6),
		OwnerUID:        claims.UID,
		ChannelID:       req.ChannelID,
		ChannelType:     req.ChannelType,
		PayloadJSON:     string(raw),
		SendAt:          sendAt,
		RepeatPeriodSec: repeatPeriod,
		Silent:          isSilentSched,
		Status:          "pending",
	}
	if err := s.store.CreateScheduledMessage(r.Context(), sm); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mediaTTL > 0 {
		s.markTTLMediaPayloadFilesForScheduled(r.Context(), sm.ID, claims.UID, req.Payload)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"scheduled": sm})
}

func (s *Server) handleListScheduledMessages(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if !s.checkFeature(r.Context(), claims, "allow_scheduled_messages") {
		writeJSON(w, http.StatusOK, map[string]any{
			"scheduled_messages": []models.ScheduledMessage{},
			"scheduled":          []models.ScheduledMessage{},
		})
		return
	}
	list, err := s.store.ListScheduledMessages(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	filterChID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	filterChTypeRaw := strings.TrimSpace(r.URL.Query().Get("channel_type"))
	if filterChID != "" {
		filterChType := uint8(0)
		if ct, convErr := strconv.Atoi(filterChTypeRaw); convErr == nil && ct > 0 {
			filterChType = uint8(ct)
		}
		filtered := make([]models.ScheduledMessage, 0, len(list))
		for _, sm := range list {
			if sm.ChannelID != filterChID {
				continue
			}
			if filterChType != 0 && sm.ChannelType != filterChType {
				continue
			}
			filtered = append(filtered, sm)
		}
		list = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scheduled_messages": list,
		"scheduled":          list,
	})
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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

	wantsTTL := req.AutoDeleteTTLSec != nil || req.HistoryTTLSec != nil
	wantsProtect := req.ProtectContent != nil
	wantsTheme := req.ThemeEmoticon != nil
	if req.ChannelType == models.ChannelTypePerson && (models.IsSystemUser(req.ChannelID, "") || req.ChannelID == "777000") {
		if wantsTTL || wantsProtect || wantsTheme {
			writeErr(w, http.StatusForbidden, "官方服务通知账号不支持设置自动删除、防转发保护或会话主题")
			return
		}
	}
	if wantsTTL {
		requestedTTL := 0
		if req.AutoDeleteTTLSec != nil && *req.AutoDeleteTTLSec > requestedTTL {
			requestedTTL = *req.AutoDeleteTTLSec
		}
		if req.HistoryTTLSec != nil && *req.HistoryTTLSec > requestedTTL {
			requestedTTL = *req.HistoryTTLSec
		}
		if requestedTTL > 0 && !s.requireFeature(w, r, "allow_auto_delete") {
			return
		}
		if req.ChannelType == models.ChannelTypeGroup {
			if !s.requireGroupAdminRight(w, r, req.ChannelID, "change_info", "仅群主或拥有修改群信息权限的管理员可设置自动删除") {
				return
			}
		} else if req.ChannelID != claims.UID {
			if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改自动删除设置")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "无权修改该会话的自动删除设置")
				return
			}
		}
	}
	if wantsProtect {
		if req.ChannelType == models.ChannelTypeGroup {
			if !s.requireGroupAdminRight(w, r, req.ChannelID, "change_info", "仅群主或管理员可设置群防转发保护") {
				return
			}
		} else {
			if req.ChannelID == claims.UID {
				writeErr(w, http.StatusBadRequest, "不支持对个人收藏夹开启防转发")
				return
			}
			if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改防转发保护")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "无权修改该会话的防转发保护")
				return
			}
		}
	}
	if wantsTheme {
		if req.ChannelType == models.ChannelTypeGroup {
			if !models.IsAdminRole(claims.Role) {
				if !s.requireGroupMember(w, r, req.ChannelID) {
					return
				}
				if s.store.IsGroupBanned(r.Context(), req.ChannelID, claims.UID) {
					writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
					return
				}
			}
			if !s.requireGroupAdminRight(w, r, req.ChannelID, "change_info", "仅群主或拥有修改群信息权限的管理员可修改群主题") {
				return
			}
		} else if req.ChannelID != claims.UID {
			if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改会话主题")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "无权修改该会话的主题")
				return
			}
		}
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
	prevProtect := pref.ProtectContent
	if req.IsMuted != nil {
		pref.IsMuted = *req.IsMuted
	}
	hasMuteUntil := len(req.MuteUntil) > 0
	if hasMuteUntil {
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
		if req.IsMuted == nil {
			if pref.MuteUntil != nil && pref.MuteUntil.After(time.Now()) {
				pref.IsMuted = true
			} else if pref.MuteUntil == nil {
				pref.IsMuted = false
			}
		}
	} else if req.IsMuted != nil && !*req.IsMuted {
		pref.MuteUntil = nil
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
	var syncedTTL *int
	if req.AutoDeleteTTLSec != nil {
		ttl := *req.AutoDeleteTTLSec
		if ttl < 0 {
			ttl = 0
		}
		pref.AutoDeleteTTLSec = ttl
		pref.HistoryTTLSec = ttl
		v := ttl
		syncedTTL = &v
	}
	if req.ProtectContent != nil {
		pref.ProtectContent = *req.ProtectContent
	}
	if req.ThemeEmoticon != nil {
		if !s.requireFeature(w, r, "allow_chat_themes") {
			return
		}
		pref.ThemeEmoticon = strings.TrimSpace(*req.ThemeEmoticon)
	}
	if req.HistoryTTLSec != nil {
		ttl := *req.HistoryTTLSec
		if ttl < 0 {
			ttl = 0
		}
		pref.HistoryTTLSec = ttl
		pref.AutoDeleteTTLSec = ttl
		v := ttl
		syncedTTL = &v
	}
	if err := s.store.UpsertChannelPref(r.Context(), pref); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if wantsTTL && syncedTTL != nil {
		if err := s.store.SetChannelThemeAndTTL(r.Context(), claims.UID, req.ChannelID, req.ChannelType, nil, syncedTTL); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if req.ChannelType == models.ChannelTypeGroup {
			if grp, gErr := s.store.GetGroup(r.Context(), req.ChannelID); gErr == nil && grp != nil {
				s.hydrateGroupMedia(grp)
				s.broadcastGroupUpdated(r.Context(), grp)
			}
		}
		s.emitSetChatTTLServiceMessage(r.Context(), claims, req.ChannelID, req.ChannelType, *syncedTTL)
	}
	if wantsProtect {
		if req.ChannelType == models.ChannelTypeGroup {
			enabled := *req.ProtectContent
			if updated, gErr := s.store.UpdateGroupExtra(r.Context(), req.ChannelID, nil, nil, &enabled); gErr == nil && updated != nil {
				s.broadcastGroupUpdated(r.Context(), updated)
			}
		} else if s.hub != nil && req.ChannelID != claims.UID {
			_, peerEnabled := s.get1v1ProtectContentFlags(r.Context(), claims.UID, req.ChannelID)
			nowMS := time.Now().UnixMilli()
			actorPayload, _ := json.Marshal(map[string]any{
				"channel_id":               req.ChannelID,
				"channel_type":             models.ChannelTypePerson,
				"actor_uid":                claims.UID,
				"peer_uid":                 req.ChannelID,
				"prev_value":               prevProtect,
				"enabled":                  *req.ProtectContent,
				"no_forwards_my_enabled":   *req.ProtectContent,
				"no_forwards_peer_enabled": peerEnabled,
			})
			s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
				Type:        "noforwards.updated",
				ChannelID:   req.ChannelID,
				ChannelType: models.ChannelTypePerson,
				FromUID:     claims.UID,
				TargetUID:   req.ChannelID,
				Payload:     actorPayload,
				Timestamp:   nowMS,
			})
			peerPayload, _ := json.Marshal(map[string]any{
				"channel_id":               claims.UID,
				"channel_type":             models.ChannelTypePerson,
				"actor_uid":                claims.UID,
				"peer_uid":                 req.ChannelID,
				"prev_value":               prevProtect,
				"enabled":                  *req.ProtectContent,
				"no_forwards_my_enabled":   peerEnabled,
				"no_forwards_peer_enabled": *req.ProtectContent,
				"skip_mtproto_bridge":      true,
			})
			s.hub.PushToUIDs([]string{req.ChannelID}, wshub.Event{
				Type:        "noforwards.updated",
				ChannelID:   claims.UID,
				ChannelType: models.ChannelTypePerson,
				FromUID:     claims.UID,
				TargetUID:   req.ChannelID,
				Payload:     peerPayload,
				Timestamp:   nowMS,
			})
		}
	}
	if req.ThemeEmoticon != nil {
		emo := strings.TrimSpace(*req.ThemeEmoticon)
		if req.ChannelType == models.ChannelTypeGroup {
			_ = s.store.SetGroupTheme(r.Context(), req.ChannelID, emo)
		} else if req.ChannelID != "" && req.ChannelID != claims.UID {
			if peerPref, peerFound, ppErr := s.store.GetChannelPref(r.Context(), req.ChannelID, claims.UID, models.ChannelTypePerson); ppErr == nil {
				if !peerFound {
					peerPref = models.ChannelPref{
						UserUID:     req.ChannelID,
						ChannelID:   claims.UID,
						ChannelType: models.ChannelTypePerson,
					}
				}
				peerPref.ThemeEmoticon = emo
				_ = s.store.UpsertChannelPref(r.Context(), peerPref)
			}
		}
		if s.hub != nil {
			targets := []string{claims.UID}
			if req.ChannelType == models.ChannelTypeGroup {
				if members := s.groupMemberUIDs(r.Context(), req.ChannelID); len(members) > 0 {
					targets = members
				}
			} else if req.ChannelID != "" && req.ChannelID != claims.UID {
				targets = append(targets, req.ChannelID)
			}
			evPayload, _ := json.Marshal(map[string]any{
				"channel_id":     req.ChannelID,
				"channel_type":   req.ChannelType,
				"actor_uid":      claims.UID,
				"theme_emoticon": emo,
			})
			s.hub.PushToUIDs(dedupStrings(targets), wshub.Event{
				Type:        "channel.theme_updated",
				ChannelID:   req.ChannelID,
				ChannelType: req.ChannelType,
				FromUID:     claims.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	if s.hub != nil && (req.IsPinned != nil || req.IsArchived != nil || req.IsMuted != nil || req.MuteUntil != nil || req.MarkedUnread != nil) {
		prefMap := map[string]any{
			"channel_id":    req.ChannelID,
			"channel_type":  req.ChannelType,
			"is_pinned":     pref.IsPinned,
			"is_archived":   pref.IsArchived,
			"is_muted":      pref.IsMuted,
			"marked_unread": pref.MarkedUnread,
			"origin":        "rest",
		}
		if req.IsPinned != nil {
			prefMap["pin_changed"] = true
		}
		if req.IsArchived != nil {
			prefMap["archive_changed"] = true
		}
		if req.IsMuted != nil || req.MuteUntil != nil {
			prefMap["mute_changed"] = true
		}
		if req.MarkedUnread != nil {
			prefMap["unread_changed"] = true
		}
		if pref.MuteUntil != nil {
			prefMap["mute_until"] = pref.MuteUntil.Unix()
		}
		prefRaw, _ := json.Marshal(prefMap)
		s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
			Type:        "channel.pref_updated",
			ChannelID:   req.ChannelID,
			ChannelType: req.ChannelType,
			FromUID:     claims.UID,
			TargetUID:   claims.UID,
			Payload:     prefRaw,
			Timestamp:   time.Now().UnixMilli(),
		})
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
	// Never expose auto-delete TTL on 777000 official service channel.
	for i := range prefs {
		if prefs[i].ChannelType == models.ChannelTypePerson && models.IsSystemUser(prefs[i].ChannelID, "") {
			prefs[i].AutoDeleteTTLSec = 0
			prefs[i].HistoryTTLSec = 0
		}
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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
	} else {
		if strings.HasPrefix(strings.ToLower(packID), "fadianbao_") && !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "无权覆盖官方内置贴纸包")
			return
		}
		if ep, err := s.store.GetStickerPackByID(r.Context(), packID); err == nil && ep != nil {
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
	for i := range items {
		it := &items[i]
		if !isSafeHTTPOrRelativeURL(it.MediaURL) {
			writeErr(w, http.StatusBadRequest, "贴纸资源链接协议不合法")
			return
		}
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
	respPack := *pack
	if len(pack.Items) > 0 {
		signedItems := make([]models.StickerItem, len(pack.Items))
		copy(signedItems, pack.Items)
		for i := range signedItems {
			signedItems[i].MediaURL = s.SignMediaURLIfLocal(signedItems[i].MediaURL)
		}
		respPack.Items = signedItems
	}
	if pack.IsPublic {
		s.broadcastStickerPackEvent("sticker_pack.updated", pack.PackID, &respPack)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"pack": &respPack})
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
