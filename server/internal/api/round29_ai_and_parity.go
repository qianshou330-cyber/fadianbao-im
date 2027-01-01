package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// Round29MTProtoHooks bridges REST mutations to live MTProto sessions without import cycles.
type Round29MTProtoHooks struct {
	OnWelcomeDeliver          func(ctx context.Context, groupID, targetUID string, msgs []models.GroupWelcomeMessage)
	OnGroupMemberRank         func(ctx context.Context, groupID, targetUID, rank string)
	OnGroupCallComment        func(ctx context.Context, callID, groupID string, msg *models.GroupCallMessage)
	OnGroupCallCommentDeleted func(ctx context.Context, callID, groupID string, ids []int)
	OnPollUpdated             func(ctx context.Context, poll *models.Poll)
}

func (s *Server) SetRound29MTProtoHooks(h Round29MTProtoHooks) {
	s.round29HookMu.Lock()
	s.round29Hooks = h
	s.round29HookMu.Unlock()
}

func (s *Server) getRound29Hooks() Round29MTProtoHooks {
	s.round29HookMu.RLock()
	defer s.round29HookMu.RUnlock()
	return s.round29Hooks
}

func (s *Server) mountRound29Routes(pr chi.Router) {
	// GAP-01: Group Welcome Messages
	pr.Get("/api/v1/groups/{groupID}/welcome-messages", s.handleGetGroupWelcomeMessages)
	pr.Put("/api/v1/groups/{groupID}/welcome-messages", s.handlePutGroupWelcomeMessages)
	pr.Delete("/api/v1/groups/{groupID}/welcome-messages", s.handleDeleteAllGroupWelcomeMessages)
	pr.Delete("/api/v1/groups/{groupID}/welcome-messages/{seq}", s.handleDeleteGroupWelcomeMessage)

	// GAP-03: Real 2FA SRP password management
	pr.Get("/api/v1/account/2fa", s.handleGetAccount2FA)
	pr.Post("/api/v1/account/2fa", s.handleUpdateAccount2FA)

	// GAP-04: Super Polls answers + real vote timestamps
	pr.Post("/api/v1/polls/{pollID}/answers", s.handleAddPollAnswer)
	pr.Delete("/api/v1/polls/{pollID}/answers/{optionIndex}", s.handleDeletePollAnswer)
	pr.Get("/api/v1/polls/{pollID}/votes", s.handleGetPollVotes)

	// GAP-06: Admin bulk delete member reactions in group
	pr.Delete("/api/v1/groups/{groupID}/members/{uid}/reactions", s.handleBulkDeleteMemberReactions)

	// GAP-08: Group Call live comments
	pr.Get("/api/v1/group-calls/{callID}/comments", s.handleListGroupCallComments)
	pr.Post("/api/v1/group-calls/{callID}/comments", s.handleSendGroupCallComment)
	pr.Delete("/api/v1/group-calls/{callID}/comments/{commentID}", s.handleDeleteGroupCallComment)

	// GAP-09: Suggest friend birthday
	pr.Post("/api/v1/users/{uid}/suggest-birthday", s.handleSuggestBirthday)

	// GAP-17: Private OpenAI-compatible AI tools & custom tones
	pr.Post("/api/v1/ai/summarize", s.handleAISummarize)
	pr.Post("/api/v1/ai/compose", s.handleAICompose)
	pr.Get("/api/v1/ai/tones", s.handleListAITones)
	pr.Post("/api/v1/ai/tones", s.handleCreateAITone)
	pr.Patch("/api/v1/ai/tones/{id}", s.handleUpdateAITone)
	pr.Delete("/api/v1/ai/tones/{id}", s.handleDeleteAITone)
	pr.Get("/api/v1/ai/tones/{id}/example", s.handleGetAIToneExample)
	pr.Post("/api/v1/ai/chat-style", s.handleSetAIChatStyle)
}

func (s *Server) mountAdminRound29Routes(ar chi.Router) {
	ar.Post("/api/v1/admin/ai/test", s.handleAdminTestAI)
}

// ==================== GAP-01: Group Welcome Messages ====================

func (s *Server) canManageGroupWelcome(ctx context.Context, claims *Claims, groupID string) bool {
	if claims == nil {
		return false
	}
	if models.IsAdminRole(claims.Role) {
		return true
	}
	g, err := s.store.GetGroup(ctx, groupID)
	if err != nil || g == nil {
		return false
	}
	if !s.store.IsGroupMember(ctx, groupID, claims.UID) || s.store.IsGroupBanned(ctx, groupID, claims.UID) {
		return false
	}
	if g.IsActiveOwner(claims.UID) {
		return true
	}
	mi, err := s.store.GetGroupMemberInfo(ctx, groupID, claims.UID)
	if err != nil || mi == nil {
		return false
	}
	if mi.Role == "owner" {
		return true
	}
	if mi.Role != "admin" {
		return false
	}
	if len(mi.AdminRights) == 0 {
		return true
	}
	return mi.AdminRights["manage_welcome_messages"] || mi.AdminRights["change_info"]
}

func (s *Server) deliverGroupWelcomeMessages(ctx context.Context, groupID, targetUID string) {
	if s == nil || s.store == nil || strings.TrimSpace(groupID) == "" || strings.TrimSpace(targetUID) == "" {
		return
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return
	}
	role := models.RoleMember
	if u, uErr := s.store.GetUserByUID(ctx, targetUID); uErr == nil && u != nil {
		role = u.Role
	}
	if !models.EffectiveFeatureFlagsForRole(settings, role).AllowWelcomeMessages {
		return
	}
	msgs, err := s.store.ListGroupWelcomeMessages(ctx, groupID)
	if err != nil || len(msgs) == 0 {
		return
	}
	if s.hub != nil {
		for _, wm := range msgs {
			var body map[string]any
			_ = json.Unmarshal([]byte(wm.PayloadJSON), &body)
			if body == nil {
				body = map[string]any{}
			}
			evPayload, _ := json.Marshal(map[string]any{
				"group_id":         groupID,
				"msg_seq":          wm.MsgSeq,
				"id":               wm.MsgSeq,
				"welcome":          true,
				"welcome_template": false,
				"receiver_uid":     targetUID,
				"payload":          body,
				"text":             firstStringField(body, "text"),
				"entities":         body["entities"],
				"created_by":       wm.CreatedBy,
				"updated_at":       wm.UpdatedAt.UTC().Format(time.RFC3339),
			})
			s.hub.PushToUIDs([]string{targetUID}, wshub.Event{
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
	if h := s.getRound29Hooks(); h.OnWelcomeDeliver != nil {
		h.OnWelcomeDeliver(ctx, groupID, targetUID, msgs)
	}
}

func (s *Server) handleGetGroupWelcomeMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_welcome_messages") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !models.IsAdminRole(claims.Role) && (!s.store.IsGroupMember(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID)) {
		writeErr(w, http.StatusForbidden, "无权查看该群组欢迎消息")
		return
	}
	msgs, err := s.store.ListGroupWelcomeMessages(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"max":      models.MaxWelcomeMessagesPerGroup,
	})
}

func (s *Server) handlePutGroupWelcomeMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_welcome_messages") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.canManageGroupWelcome(r.Context(), claims, gid) {
		writeErr(w, http.StatusForbidden, "仅群主或具欢迎消息权限的管理员可编辑入群欢迎消息")
		return
	}
	if _, err := s.store.GetGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	var req struct {
		Messages []struct {
			MsgSeq      int            `json:"msg_seq"`
			Text        string         `json:"text"`
			Entities    []any          `json:"entities,omitempty"`
			Payload     map[string]any `json:"payload,omitempty"`
			PayloadJSON string         `json:"payload_json,omitempty"`
		} `json:"messages"`
		// Single-item shorthand
		MsgSeq      int            `json:"msg_seq"`
		Text        string         `json:"text"`
		Entities    []any          `json:"entities,omitempty"`
		Payload     map[string]any `json:"payload,omitempty"`
		PayloadJSON string         `json:"payload_json,omitempty"`
		ReplaceAll  bool           `json:"replace_all"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	// Single item mode when req.Messages is omitted
	if len(req.Messages) == 0 && (strings.TrimSpace(req.Text) != "" || len(req.Payload) > 0 || strings.TrimSpace(req.PayloadJSON) != "") {
		existing, _ := s.store.ListGroupWelcomeMessages(r.Context(), gid)
		seq := req.MsgSeq
		if seq <= 0 {
			used := map[int]bool{}
			for _, em := range existing {
				used[em.MsgSeq] = true
			}
			for cand := 1; cand <= models.MaxWelcomeMessagesPerGroup; cand++ {
				if !used[cand] {
					seq = cand
					break
				}
			}
		}
		if seq <= 0 || seq > models.MaxWelcomeMessagesPerGroup {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("每个群组最多设置 %d 条欢迎消息", models.MaxWelcomeMessagesPerGroup))
			return
		}
		// Check total count cap if inserting a new seq
		isUpdate := false
		for _, em := range existing {
			if em.MsgSeq == seq {
				isUpdate = true
				break
			}
		}
		if !isUpdate && len(existing) >= models.MaxWelcomeMessagesPerGroup {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("每个群组最多设置 %d 条欢迎消息", models.MaxWelcomeMessagesPerGroup))
			return
		}
		pJSON, pCode, pMsg := s.buildAndAuthorizeWelcomePayloadJSON(r.Context(), claims, req.Text, req.Entities, req.Payload, req.PayloadJSON)
		if pCode != 0 {
			writeErr(w, pCode, pMsg)
			return
		}
		wm := &models.GroupWelcomeMessage{
			GroupID:     gid,
			MsgSeq:      seq,
			PayloadJSON: pJSON,
			CreatedBy:   claims.UID,
		}
		if err := s.store.UpsertGroupWelcomeMessage(r.Context(), wm); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		list, _ := s.store.ListGroupWelcomeMessages(r.Context(), gid)
		s.broadcastGroupWelcomeUpdated(r.Context(), gid, claims.UID, list)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": wm, "messages": list})
		return
	}

	if len(req.Messages) > models.MaxWelcomeMessagesPerGroup {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("每个群组最多设置 %d 条欢迎消息", models.MaxWelcomeMessagesPerGroup))
		return
	}
	prepared := make([]*models.GroupWelcomeMessage, 0, len(req.Messages))
	seenSeq := make(map[int]bool, len(req.Messages))
	for i, item := range req.Messages {
		seq := item.MsgSeq
		if seq <= 0 {
			seq = i + 1
		}
		if seq > models.MaxWelcomeMessagesPerGroup {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("欢迎消息序号不能超过 %d", models.MaxWelcomeMessagesPerGroup))
			return
		}
		if seenSeq[seq] {
			writeErr(w, http.StatusBadRequest, "欢迎消息序号不能重复")
			return
		}
		seenSeq[seq] = true
		pJSON, pCode, pMsg := s.buildAndAuthorizeWelcomePayloadJSON(r.Context(), claims, item.Text, item.Entities, item.Payload, item.PayloadJSON)
		if pCode != 0 {
			writeErr(w, pCode, pMsg)
			return
		}
		prepared = append(prepared, &models.GroupWelcomeMessage{
			GroupID:     gid,
			MsgSeq:      seq,
			PayloadJSON: pJSON,
			CreatedBy:   claims.UID,
		})
	}
	if req.ReplaceAll || len(prepared) > 0 {
		if err := s.store.DeleteAllGroupWelcomeMessages(r.Context(), gid); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	for _, wm := range prepared {
		if err := s.store.UpsertGroupWelcomeMessage(r.Context(), wm); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	list, _ := s.store.ListGroupWelcomeMessages(r.Context(), gid)
	s.broadcastGroupWelcomeUpdated(r.Context(), gid, claims.UID, list)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": list})
}

func (s *Server) broadcastGroupWelcomeUpdated(ctx context.Context, groupID, actorUID string, list []models.GroupWelcomeMessage) {
	if s.hub == nil || groupID == "" {
		return
	}
	// SRV-R31-11: Use s.groupMemberUIDs so >200-member Postgres groups receive real-time welcome sync.
	members := s.groupMemberUIDs(ctx, groupID)
	if len(members) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"group_id": groupID,
		"actor":    actorUID,
		"count":    len(list),
	})
	s.hub.PushToUIDs(members, wshub.Event{
		Type:        "group.welcome_updated",
		ChannelID:   groupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     actorUID,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
}

func (s *Server) buildAndAuthorizeWelcomePayloadJSON(ctx context.Context, claims *Claims, text string, entities []any, payload map[string]any, rawJSON string) (string, int, string) {
	m := map[string]any{}
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &m); err != nil {
			return "", http.StatusBadRequest, "invalid payload_json"
		}
		if m == nil {
			m = map[string]any{}
		}
	}
	for k, v := range payload {
		m[k] = v
	}
	if strings.TrimSpace(text) != "" {
		m["text"] = strings.TrimSpace(text)
	}
	if len(entities) > 0 {
		m["entities"] = entities
	}
	t := strings.TrimSpace(firstStringField(m, "text"))
	if utf8.RuneCountInString(t) > MaxMessageTextRunes {
		return "", http.StatusBadRequest, "欢迎消息文本超过长度上限"
	}
	if t == "" && m["media"] == nil && firstStringField(m, "file_id") == "" {
		return "", http.StatusBadRequest, "欢迎消息内容不能为空"
	}
	if rawEnts, hasEnts := m["entities"]; hasEnts && rawEnts != nil {
		entList, ok := rawEnts.([]any)
		if !ok {
			return "", http.StatusBadRequest, "无效的消息格式实体"
		}
		entityText := firstStringField(m, "text", "caption")
		if code, detail := ValidateEntityList(entList, entityText); code != "" {
			return "", http.StatusBadRequest, detail
		}
		if err := validatePollEntityURLs(entList); err != nil {
			return "", http.StatusBadRequest, err.Error()
		}
	}
	if err := validateStrictMediaJSONKeys(m, 0); err != nil {
		return "", http.StatusBadRequest, err.Error()
	}
	// SRV-R31-02: Enforce media ACL, DLP ProtectContent, and TTL reuse guards on top-level & nested media.
	if code, msg := s.authorizeNestedMediaValue(ctx, claims, m, 0); code != 0 {
		return "", code, msg
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", http.StatusBadRequest, err.Error()
	}
	return string(b), 0, ""
}

func (s *Server) handleDeleteGroupWelcomeMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_welcome_messages") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.canManageGroupWelcome(r.Context(), claims, gid) {
		writeErr(w, http.StatusForbidden, "仅群主或具欢迎消息权限的管理员可删除欢迎消息")
		return
	}
	seq, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, "seq")))
	if err != nil || seq <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid seq")
		return
	}
	if err := s.store.DeleteGroupWelcomeMessage(r.Context(), gid, seq); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "欢迎消息不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	list, _ := s.store.ListGroupWelcomeMessages(r.Context(), gid)
	s.broadcastGroupWelcomeUpdated(r.Context(), gid, claims.UID, list)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": list})
}

func (s *Server) handleDeleteAllGroupWelcomeMessages(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_welcome_messages") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.canManageGroupWelcome(r.Context(), claims, gid) {
		writeErr(w, http.StatusForbidden, "仅群主或具欢迎消息权限的管理员可清空欢迎消息")
		return
	}
	if err := s.store.DeleteAllGroupWelcomeMessages(r.Context(), gid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastGroupWelcomeUpdated(r.Context(), gid, claims.UID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []models.GroupWelcomeMessage{}})
}

// ==================== GAP-02: Member Tags (Sanitization & Broadcast) ====================

var memberRankForbiddenSubstrings = []string{
	"telegram", "cocoon", "官方客服", "系统管理员", "超级管理员",
	"诈骗", "博彩", "赌博", "洗钱", "色情", "毒品", "terrorist",
}

// SanitizeMemberRank validates a member custom tag/rank against the 16-rune cap,
// control-char / BiDi-override spoofing check, and sensitive-word filter.
func SanitizeMemberRank(raw string) (string, error) {
	// Reject raw ASCII control characters, Unicode control chars, and all Unicode Format (Cf) chars (ZWSP/ZWNJ/ZWJ/BOM/BiDi).
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", errors.New("标签包含非法控制字符")
		}
	}
	clean := strings.TrimSpace(raw)
	if utf8.RuneCountInString(clean) > models.MaxMemberRankRunes {
		return "", fmt.Errorf("标签长度不能超过 %d 个字符", models.MaxMemberRankRunes)
	}
	lower := strings.ToLower(clean)
	for _, bad := range memberRankForbiddenSubstrings {
		if strings.Contains(lower, bad) {
			return "", errors.New("标签包含受限敏感词")
		}
	}
	return clean, nil
}

func isMemberEditRankRestricted(mi *models.GroupMemberInfo) bool {
	if mi == nil || strings.TrimSpace(mi.BannedRightsJSON) == "" {
		return false
	}
	if mi.BannedUntil != nil && !mi.BannedUntil.IsZero() && time.Now().After(*mi.BannedUntil) {
		return false
	}
	var br map[string]any
	if err := json.Unmarshal([]byte(mi.BannedRightsJSON), &br); err != nil {
		return false
	}
	restricted, _ := br["edit_rank"].(bool)
	return restricted
}

func (s *Server) broadcastGroupMemberRankUpdated(ctx context.Context, grp *models.Group, actorUID, targetUID, rank string) {
	if grp == nil {
		return
	}
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"group_id":     grp.GroupID,
			"uid":          targetUID,
			"target_uid":   targetUID,
			"actor_uid":    actorUID,
			"custom_title": rank,
			"custom_rank":  rank,
		})
		s.pushGroupEvent(ctx, grp.GroupID, wshub.Event{
			Type:        "group.member_updated",
			ChannelID:   grp.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     actorUID,
			TargetUID:   targetUID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	if h := s.getRound29Hooks(); h.OnGroupMemberRank != nil {
		h.OnGroupMemberRank(ctx, grp.GroupID, targetUID, rank)
	}
}

func (s *Server) pushGroupEvent(ctx context.Context, groupID string, evt wshub.Event) {
	if s == nil || s.hub == nil || groupID == "" {
		return
	}
	if uids, err := s.store.ListGroupMemberUIDs(ctx, groupID); err == nil && len(uids) > 0 {
		s.hub.PushToUIDs(uids, evt)
		return
	}
	s.hub.PushToGroupOnline(groupID, "", evt)
}

// ==================== GAP-03: Account 2FA SRP & 7-Day Pending Creator ====================

func (s *Server) handleGetAccount2FA(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pw, err := s.store.GetUser2FAPassword(r.Context(), claims.UID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "failed to load 2fa state")
		return
	}
	if err != nil || pw == nil || !pw.Enabled || len(pw.Verifier) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":      false,
			"has_password": false,
			"hint":         "",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":      true,
		"has_password": true,
		"hint":         pw.Hint,
		"updated_at":   pw.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleUpdateAccount2FA(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
		Hint            string `json:"hint"`
		Disable         bool   `json:"disable"`
		CheckOnly       bool   `json:"check_only"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	// SRV-R31-04 / R25-SRV-09: Fail-closed — unconfirmed or sessionless JWT MUST NOT probe (check_only),
	// enable, change, or disable 2FA!
	if _, code, errMsg := s.requireConfirmedActiveSession(r.Context(), claims, "未确认的新设备无权校验或修改二步验证密码，请先在已确认的旧设备上确认此设备"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	existing, err := s.store.GetUser2FAPassword(r.Context(), claims.UID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "failed to load 2fa state")
		return
	}
	hasExisting := err == nil && existing != nil && existing.Enabled && len(existing.Verifier) > 0
	if req.CheckOnly {
		if !hasExisting {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "valid": true, "enabled": false, "has_password": false})
			return
		}
		uidTok, ok := s.reserve2FAUIDAttempt(claims.UID)
		if !ok {
			write2FAFloodWaitError(w)
			return
		}
		matched := strings.TrimSpace(req.CurrentPassword) != "" && models.VerifyTelegramSRPPlaintextPassword(existing, req.CurrentPassword)
		s.finalize2FAUIDAttempt(claims.UID, uidTok, matched)
		if !matched {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "PASSWORD_HASH_INVALID",
				"code":    "PASSWORD_HASH_INVALID",
				"message": "当前二步验证密码不正确",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "valid": true, "enabled": true, "has_password": true})
		return
	}
	if hasExisting {
		uidTok, ok := s.reserve2FAUIDAttempt(claims.UID)
		if !ok {
			write2FAFloodWaitError(w)
			return
		}
		matched := strings.TrimSpace(req.CurrentPassword) != "" && models.VerifyTelegramSRPPlaintextPassword(existing, req.CurrentPassword)
		s.finalize2FAUIDAttempt(claims.UID, uidTok, matched)
		if !matched {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "PASSWORD_HASH_INVALID",
				"code":    "PASSWORD_HASH_INVALID",
				"message": "当前二步验证密码不正确",
			})
			return
		}
	}
	// SRV-P1-9: ONLY disable/delete 2FA when req.Disable == true (NEVER on empty NewPassword!).
	if req.Disable {
		if !hasExisting {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "has_password": false, "hint": ""})
			return
		}
		if err := s.store.DeleteUser2FAPassword(r.Context(), claims.UID); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "has_password": false, "hint": ""})
		return
	}
	hint := strings.TrimSpace(req.Hint)
	if utf8.RuneCountInString(hint) > 64 {
		hint = models.TruncateRunes(hint, 64)
	}
	// Hint-only update when Disable == false && NewPassword == ""!
	if strings.TrimSpace(req.NewPassword) == "" {
		if !hasExisting {
			writeErr(w, http.StatusBadRequest, "二步验证密码长度须在 4-128 位之间")
			return
		}
		rec := &models.User2FAPassword{
			UserUID:  claims.UID,
			Salt1:    append([]byte(nil), existing.Salt1...),
			Salt2:    append([]byte(nil), existing.Salt2...),
			Verifier: append([]byte(nil), existing.Verifier...),
			Hint:     hint,
			Enabled:  true,
		}
		if err := s.store.UpsertUser2FAPassword(r.Context(), rec); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":      true,
			"has_password": true,
			"hint":         rec.Hint,
			"updated_at":   rec.UpdatedAt.UTC().Format(time.RFC3339),
		})
		return
	}
	if len(req.NewPassword) < 4 || len(req.NewPassword) > 128 {
		writeErr(w, http.StatusBadRequest, "二步验证密码长度须在 4-128 位之间")
		return
	}
	salt1, salt2, sErr := models.GenerateTelegramSRPSalts()
	if sErr != nil {
		writeErr(w, http.StatusInternalServerError, "srp salt generation failed")
		return
	}
	verifier, vErr := models.ComputeTelegramSRPVerifier([]byte(req.NewPassword), salt1, salt2)
	if vErr != nil {
		writeErr(w, http.StatusInternalServerError, "srp verifier generation failed")
		return
	}
	rec := &models.User2FAPassword{
		UserUID:  claims.UID,
		Salt1:    salt1,
		Salt2:    salt2,
		Verifier: verifier,
		Hint:     hint,
		Enabled:  true,
	}
	if err := s.store.UpsertUser2FAPassword(r.Context(), rec); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":      true,
		"has_password": true,
		"hint":         rec.Hint,
		"updated_at":   rec.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) emitGroupCreatorServiceMessage(ctx context.Context, groupID, actorUID, newCreatorUID, serviceAction string) {
	if s == nil || s.store == nil || groupID == "" || newCreatorUID == "" {
		return
	}
	msgID := uuid.NewString()
	now := time.Now().UTC()
	text := "群主权限已转让"
	if serviceAction == "new_creator_pending" {
		text = "原群主已退群，7 天后群主权限将自动移交"
	}
	payloadMap := map[string]any{
		"type":            models.MsgTypeService,
		"message_id":      msgID,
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
		CreatedAt:   now,
	}
	_ = s.store.SaveAuditMessage(ctx, audit)
	if s.messenger != nil {
		_ = s.messenger.SendMessage(ctx, actorUID, groupID, models.ChannelTypeGroup, raw)
	}
}

// SettlePendingGroupCreators finalizes any 7-day pending group ownership handovers whose grace window elapsed.
func (s *Server) SettlePendingGroupCreators(ctx context.Context, now time.Time) int {
	if s == nil || s.store == nil {
		return 0
	}
	cutoff := now.Add(-models.PendingCreatorGracePeriod)
	due, err := s.store.ListDuePendingCreatorGroups(ctx, cutoff, 50)
	if err != nil || len(due) == 0 {
		return 0
	}
	settled := 0
	for _, g := range due {
		pendingUID := strings.TrimSpace(g.PendingCreatorUID)
		if pendingUID == "" {
			continue
		}
		targetUID := pendingUID
		activeTarget := s.store.IsGroupMember(ctx, g.GroupID, targetUID) && !s.store.IsGroupBanned(ctx, g.GroupID, targetUID)
		if !activeTarget {
			// Fallback to next eligible active member if original pending successor left or was banned.
			if nextUID, fErr := s.store.GetFutureGroupCreator(ctx, g.GroupID); fErr == nil && nextUID != "" &&
				s.store.IsGroupMember(ctx, g.GroupID, nextUID) && !s.store.IsGroupBanned(ctx, g.GroupID, nextUID) {
				targetUID = nextUID
				activeTarget = true
			}
		}
		if activeTarget {
			oldOwner := g.OwnerUID
			if oldOwner == targetUID {
				// Already owned by target: simply clear stale pending marker without emitting self-transfer!
				_ = s.store.ClearGroupPendingCreator(ctx, g.GroupID)
				settled++
				continue
			}
			if settleErr := s.store.TransferGroupOwner(ctx, g.GroupID, oldOwner, targetUID); settleErr == nil {
				_ = s.store.AppendChannelAdminLog(ctx, &models.ChannelAdminLog{
					GroupID:   g.GroupID,
					ActorUID:  oldOwner,
					Action:    "change_creator",
					TargetUID: targetUID,
					PrevValue: oldOwner,
					NewValue:  targetUID,
				})
				s.emitGroupCreatorServiceMessage(ctx, g.GroupID, oldOwner, targetUID, "change_creator")
				if upd, uErr := s.store.GetGroup(ctx, g.GroupID); uErr == nil && upd != nil {
					s.broadcastGroupUpdatedForTarget(ctx, upd, targetUID)
				}
				settled++
				continue
			}
		}
		_ = s.store.ClearGroupPendingCreator(ctx, g.GroupID)
		settled++
	}
	return settled
}

// ==================== GAP-04: Super Polls Answers & Real Vote Timestamps ====================

// checkPollAccess enforces channel membership, !IsGroupBanned, and recalled/hidden/expired/PreHistoryHidden
// audit visibility for non-system-admins across all REST poll endpoints.
func (s *Server) checkPollAccess(ctx context.Context, claims *Claims, p *models.Poll, forbidMsg string) (string, int, string) {
	if p == nil || claims == nil {
		return "", http.StatusForbidden, forbidMsg
	}
	canonChID := pollCanonicalChannelID(p)
	if canonChID == "" || !s.canAccessChannel(ctx, claims, canonChID, p.ChannelType) {
		return "", http.StatusForbidden, forbidMsg
	}
	if !models.IsAdminRole(claims.Role) {
		if p.ChannelType == models.ChannelTypeGroup && s.store.IsGroupBanned(ctx, canonChID, claims.UID) {
			return "", http.StatusForbidden, "您已被移出或封禁于该群组"
		}
		if strings.TrimSpace(p.MessageID) != "" {
			msg, err := s.store.GetMessageByID(ctx, p.MessageID)
			if err != nil || msg == nil {
				// Fail closed on deleted/orphaned poll message or DB lookup error.
				return "", http.StatusForbidden, forbidMsg
			}
			if msg.IsRecalled || s.isMessageHiddenForViewer(ctx, claims, msg) {
				return "", http.StatusForbidden, forbidMsg
			}
		} else {
			// Fallback visibility check when MessageID is empty: enforce PreHistoryHidden and ClearWatermark
			// against the poll's CreatedAt / CreatorUID metadata.
			synthetic := &models.AuditMessage{
				MessageID:   p.MessageID,
				ChannelID:   canonChID,
				ChannelType: p.ChannelType,
				FromUID:     p.CreatorUID,
				CreatedAt:   p.CreatedAt,
			}
			if s.isMessageHiddenForViewer(ctx, claims, synthetic) {
				return "", http.StatusForbidden, forbidMsg
			}
		}
	}
	return canonChID, 0, ""
}

func isAlwaysExternalLinkMetaKey(k string) bool {
	kl := models.FoldJSONKeyASCII(strings.TrimSpace(k))
	if kl == "" {
		return false
	}
	switch kl {
	case "link_url", "linkurl", "href", "link", "redirect", "website":
		return true
	}
	return strings.HasSuffix(kl, "_href") ||
		strings.HasSuffix(kl, "href") ||
		strings.HasSuffix(kl, "_link") ||
		strings.HasSuffix(kl, "_link_url") ||
		strings.HasSuffix(kl, "linkurl")
}

func isURLMetaKey(k string) bool {
	if isAlwaysExternalLinkMetaKey(k) {
		return true
	}
	kl := models.FoldJSONKeyASCII(strings.TrimSpace(k))
	if kl == "" {
		return false
	}
	return kl == "url" || strings.HasSuffix(kl, "_url") || strings.HasSuffix(kl, "url") ||
		kl == "uri" || strings.HasSuffix(kl, "_uri") || strings.HasSuffix(kl, "uri") ||
		kl == "src" || strings.HasSuffix(kl, "_src") || strings.HasSuffix(kl, "src")
}

func hasDangerousURLSchemePrefix(s string) bool {
	if s == "" {
		return false
	}
	var b strings.Builder
	b.Grow(12)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
		if b.Len() >= 12 {
			break
		}
	}
	norm := b.String()
	return strings.HasPrefix(norm, "javascript:") ||
		strings.HasPrefix(norm, "vbscript:") ||
		strings.HasPrefix(norm, "data:") ||
		strings.HasPrefix(norm, "file:")
}

func validatePollEntityURLs(entities []any) error {
	for _, rawEnt := range entities {
		em, ok := rawEnt.(map[string]any)
		if !ok || em == nil {
			return errors.New("无效的选项链接协议")
		}
		for ek, ev := range em {
			if isURLMetaKey(ek) {
				if ev == nil {
					continue
				}
				u, okStr := ev.(string)
				if !okStr {
					return errors.New("无效的选项链接协议")
				}
				if trimmed := strings.TrimSpace(u); trimmed != "" && !ValidateTextURLScheme(trimmed) {
					return errors.New("无效的选项链接协议")
				}
			}
		}
	}
	return nil
}

const (
	// MaxPollOptionsLegacy is the baseline poll answer limit when allow_poll_extensions is disabled.
	MaxPollOptionsLegacy        = 10
	maxPollOptionMediaJSONBytes = 8192
	maxPollOptionMetaJSONBytes  = 65536
	maxPollClosePeriodSec       = 31536000
	maxPollCloseDateUnix        = int64(253402300799) // 9999-12-31T23:59:59Z (RFC3339 / time.Time.MarshalJSON upper bound)
)

func validateJSONNestedURLs(v any, depth int) error {
	if depth > maxMediaNestDepth {
		return errors.New("选项媒体元数据嵌套过深")
	}
	switch t := v.(type) {
	case string:
		if hasDangerousURLSchemePrefix(t) {
			return errors.New("无效的选项媒体链接协议")
		}
	case map[string]any:
		for k, val := range t {
			folded := models.FoldJSONKeyASCII(k)
			if isURLMetaKey(k) {
				if val == nil {
					continue
				}
				s, ok := val.(string)
				if !ok {
					return errors.New("无效的选项媒体链接协议")
				}
				if trimmed := strings.TrimSpace(s); trimmed != "" && !ValidateTextURLScheme(trimmed) {
					return errors.New("无效的选项媒体链接协议")
				}
			} else if folded == "entities" {
				if val == nil {
					continue
				}
				entList, ok := val.([]any)
				if !ok {
					return errors.New("无效的选项媒体元数据")
				}
				if err := validatePollEntityURLs(entList); err != nil {
					return err
				}
				if err := validateJSONNestedURLs(entList, depth+1); err != nil {
					return err
				}
			} else if folded == "media_json" {
				if val == nil {
					continue
				}
				rawMedia, ok := val.(string)
				if !ok {
					return errors.New("无效的选项媒体元数据")
				}
				if err := validatePollOptionMediaJSONDepth(rawMedia, depth+1); err != nil {
					return err
				}
			} else if val != nil {
				if err := validateJSONNestedURLs(val, depth+1); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range t {
			if item != nil {
				if err := validateJSONNestedURLs(item, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ValidatePollOptionMediaJSON validates per-option media_json (size <= 8192 bytes,
// valid non-null JSON object, and safe URL schemes on all nested URL/entity keys).
func ValidatePollOptionMediaJSON(raw string) error {
	return validatePollOptionMediaJSON(raw)
}

func validatePollOptionMediaJSON(raw string) error {
	return validatePollOptionMediaJSONDepth(raw, 0)
}

func isStrictLowercaseMediaOrMetaKey(lower string) bool {
	switch lower {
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

// validateStrictMediaJSONKeys rejects non-lowercase case-variants of known media/poll metadata keys
// (e.g. "Media_Json", "MEDIA_JSON", "Option_Meta_Json", "Options", "File_Id", "URL", "Media_Url")
// and any duplicate case-folded keys within the same JSON object, preventing Go encoding/json
// case-insensitive struct canonicalization differentials (SRV-R31-02 / SRV-R31-08).
func validateStrictMediaJSONKeys(v any, depth int) error {
	if v == nil {
		return nil
	}
	if depth > maxMediaNestDepth {
		return errors.New("选项媒体元数据嵌套过深")
	}
	switch t := v.(type) {
	case map[string]any:
		seenFolded := make(map[string]bool, len(t))
		for k, val := range t {
			folded := models.FoldJSONKeyASCII(k)
			if seenFolded[folded] {
				return errors.New("无效的选项媒体元数据")
			}
			seenFolded[folded] = true
			if (isStrictLowercaseMediaOrMetaKey(folded) && k != folded) ||
				((folded == "link_url" || isURLMetaKey(folded)) && !models.IsPureASCII(k)) {
				return errors.New("无效的选项媒体元数据")
			}
			if folded == "media_json" {
				if val == nil {
					continue
				}
				rawMedia, ok := val.(string)
				if !ok {
					return errors.New("无效的选项媒体元数据")
				}
				if trimmed := strings.TrimSpace(rawMedia); trimmed != "" {
					if depth+1 > maxMediaNestDepth {
						return errors.New("选项媒体元数据嵌套过深")
					}
					var sub map[string]any
					if err := json.Unmarshal([]byte(trimmed), &sub); err != nil || sub == nil {
						return errors.New("无效的选项媒体元数据")
					}
					if err := validateStrictMediaJSONKeys(sub, depth+1); err != nil {
						return err
					}
				}
				continue
			}
			if folded == "option_meta_json" {
				if val == nil {
					continue
				}
				rawMeta, ok := val.(string)
				if !ok {
					return errors.New("无效的选项扩展元数据")
				}
				if trimmed := strings.TrimSpace(rawMeta); trimmed != "" && trimmed != "{}" {
					if depth+1 > maxMediaNestDepth {
						return errors.New("选项媒体元数据嵌套过深")
					}
					var sub map[string]any
					if err := json.Unmarshal([]byte(trimmed), &sub); err != nil || sub == nil {
						return errors.New("无效的选项扩展元数据")
					}
					if err := validateStrictMediaJSONKeys(sub, depth+1); err != nil {
						return err
					}
				}
				continue
			}
			if val != nil {
				if err := validateStrictMediaJSONKeys(val, depth+1); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range t {
			if item != nil {
				if err := validateStrictMediaJSONKeys(item, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validatePollOptionMediaJSONDepth(raw string, depth int) error {
	if depth > maxMediaNestDepth {
		return errors.New("选项媒体元数据嵌套过深")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > maxPollOptionMediaJSONBytes {
		return errors.New("选项媒体元数据过大")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return errors.New("无效的选项媒体元数据")
	}
	if err := validateStrictMediaJSONKeys(obj, depth); err != nil {
		return err
	}
	return validateJSONNestedURLs(obj, depth)
}

// ValidatePollOptionMetaJSON validates per-option poll metadata JSON (non-null object,
// recursive URL schemes including media_url/thumb_url, nested objects/arrays & depth<=6,
// strict lowercase media/metadata keys, string media_json & entity URLs).
func ValidatePollOptionMetaJSON(raw string) error {
	return validatePollOptionMetaJSON(raw)
}

func validatePollOptionMetaJSON(raw string) error {
	if len(raw) > maxPollOptionMetaJSONBytes {
		return errors.New("选项扩展元数据过大")
	}
	var metaMap map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &metaMap); err != nil || metaMap == nil {
		return errors.New("无效的选项扩展元数据")
	}
	for _, entry := range metaMap {
		if entry == nil {
			return errors.New("无效的选项扩展元数据")
		}
		if err := validateStrictMediaJSONKeys(entry, 0); err != nil {
			return err
		}
		if err := validateJSONNestedURLs(entry, 0); err != nil {
			return err
		}
	}
	return nil
}

// sanitizePollOptionMetaJSON validates raw option_meta_json, strips client-spoofed
// attribution keys (added_by, added_at, date; case-insensitive), rejects duplicate case-folded keys
// and non-lowercase media/metadata case-variants (e.g. "Media_Json", "MEDIA_JSON", "File_Id", "URL"),
// and canonicalizes link_url so mixed-case keys can never enter polls.option_meta_json.
func sanitizePollOptionMetaJSON(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return "{}", nil
	}
	if err := validatePollOptionMetaJSON(trimmed); err != nil {
		return "", err
	}
	var metaMap map[string]map[string]any
	if err := json.Unmarshal([]byte(trimmed), &metaMap); err != nil || metaMap == nil {
		return "", errors.New("无效的选项扩展元数据")
	}
	cleanedMeta := make(map[string]map[string]any, len(metaMap))
	for idxKey, entry := range metaMap {
		seenFolded := make(map[string]bool, len(entry))
		cleanedEntry := make(map[string]any, len(entry))
		for k, v := range entry {
			folded := models.FoldJSONKeyASCII(k)
			if seenFolded[folded] {
				return "", errors.New("无效的选项扩展元数据")
			}
			seenFolded[folded] = true
			if folded == "added_by" || folded == "added_at" || folded == "date" {
				continue
			}
			if (isStrictLowercaseMediaOrMetaKey(folded) && k != folded) ||
				((folded == "link_url" || isURLMetaKey(folded)) && !models.IsPureASCII(k)) {
				return "", errors.New("无效的选项扩展元数据")
			}
			outKey := k
			if folded == "link_url" {
				outKey = "link_url"
			}
			if folded == "media_json" && v != nil {
				rawMJ, ok := v.(string)
				if !ok {
					return "", errors.New("无效的选项媒体元数据")
				}
				if strings.TrimSpace(rawMJ) != "" {
					if err := validatePollOptionMediaJSONDepth(rawMJ, 1); err != nil {
						return "", err
					}
				}
			} else if v != nil {
				if err := validateStrictMediaJSONKeys(v, 1); err != nil {
					return "", err
				}
			}
			cleanedEntry[outKey] = v
		}
		if len(cleanedEntry) > 0 {
			cleanedMeta[idxKey] = cleanedEntry
		}
	}
	if len(cleanedMeta) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(cleanedMeta)
	if err != nil {
		return "", errors.New("无效的选项扩展元数据")
	}
	return string(b), nil
}

// PollHasExtensions returns true if the poll uses any Round 29 poll extension
// (description, >10 options, open/shuffle/revoting/hide-results flags, option_meta_json,
// or per-option link_url / media_json).
func PollHasExtensions(p *models.Poll) bool {
	if p == nil {
		return false
	}
	if strings.TrimSpace(p.Description) != "" ||
		p.OpenAnswers ||
		p.ShuffleAnswers ||
		p.RevotingDisabled ||
		p.HideResultsUntilClose {
		return true
	}
	trimmedMeta := strings.TrimSpace(p.OptionMetaJSON)
	if trimmedMeta != "" && trimmedMeta != "{}" {
		return true
	}
	if len(p.Options) > MaxPollOptionsLegacy {
		return true
	}
	for _, o := range p.Options {
		if strings.TrimSpace(o.LinkURL) != "" || strings.TrimSpace(o.MediaJSON) != "" {
			return true
		}
	}
	return false
}

// ValidateAndNormalizeInlinePoll strictly validates and normalizes a client-supplied inline
// scheduled poll object with full handleCreatePoll parity, rejecting unsafe URLs/media_json,
// stripping client-spoofed added_by/added_at, bounding lengths/quiz indices, and clamping ClosePeriod.
func ValidateAndNormalizeInlinePoll(pollMap map[string]any, maxOpts int) (*models.Poll, string, error) {
	if pollMap == nil {
		return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
	}
	if maxOpts <= 0 || maxOpts > MaxPollOptions {
		maxOpts = MaxPollOptions
	}
	// Reject non-lowercase / Unicode SimpleFold variants (e.g. "Option_Meta_Json",
	// "option_meta_j\u017fon", "option\u017f", "media_j\u017fon", "lin\u212a_preview", "lin\u212a_url")
	// and duplicate SimpleFold-colliding keys before encoding/json struct unmarshaling.
	seenTop := make(map[string]bool, len(pollMap))
	for k, v := range pollMap {
		folded := models.FoldJSONKeyASCII(k)
		if seenTop[folded] {
			return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
		}
		seenTop[folded] = true
		if (isStrictLowercaseMediaOrMetaKey(folded) && k != folded) ||
			((folded == "link_url" || isURLMetaKey(folded)) && !models.IsPureASCII(k)) {
			return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
		}
		if folded == "option_meta_json" && v != nil {
			if _, ok := v.(string); !ok {
				return nil, "MESSAGE_POLL_INVALID", errors.New("无效的选项扩展元数据")
			}
		}
		if folded == "options" && v != nil {
			rawOpts, ok := v.([]any)
			if !ok {
				return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
			}
			for _, elem := range rawOpts {
				if err := validateStrictMediaJSONKeys(elem, 0); err != nil {
					return nil, "MESSAGE_POLL_INVALID", err
				}
			}
		}
	}
	raw, err := json.Marshal(pollMap)
	if err != nil {
		return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
	}
	var parsed models.Poll
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, "MESSAGE_POLL_INVALID", errors.New("invalid scheduled poll payload")
	}
	parsed.Question = strings.TrimSpace(parsed.Question)
	if parsed.Question == "" {
		return nil, "MESSAGE_POLL_INVALID", errors.New("poll question empty")
	}
	if code, msg := ValidateMessageLength(parsed.Question, false); code != "" {
		return nil, code, errors.New(msg)
	}
	parsed.Description = strings.TrimSpace(parsed.Description)
	if parsed.Description != "" {
		if code, msg := ValidateMessageLength(parsed.Description, false); code != "" {
			return nil, code, errors.New(msg)
		}
	}
	parsed.Solution = strings.TrimSpace(parsed.Solution)
	if utf8.RuneCountInString(parsed.Solution) > 500 {
		return nil, "MESSAGE_TOO_LONG", errors.New("测验解析不能超过 500 字")
	}
	cleanOpts := make([]models.PollOption, 0, len(parsed.Options))
	for _, o := range parsed.Options {
		t := strings.TrimSpace(o.Text)
		if t == "" {
			return nil, "MESSAGE_POLL_INVALID", errors.New("poll option empty")
		}
		if utf8.RuneCountInString(t) > 200 {
			return nil, "MESSAGE_TOO_LONG", errors.New("poll option too long")
		}
		linkURL := strings.TrimSpace(o.LinkURL)
		if linkURL != "" && !ValidateTextURLScheme(linkURL) {
			return nil, "MESSAGE_POLL_INVALID", errors.New("无效的选项链接协议")
		}
		mediaJSON := strings.TrimSpace(o.MediaJSON)
		if mediaJSON != "" {
			if mErr := validatePollOptionMediaJSON(mediaJSON); mErr != nil {
				return nil, "MESSAGE_POLL_INVALID", mErr
			}
		}
		// Never trust client-supplied attribution fields on inline scheduled options.
		cleanOpts = append(cleanOpts, models.PollOption{
			Index:     len(cleanOpts),
			Text:      t,
			VoterUIDs: []string{},
			VoteCount: 0,
			IsChosen:  false,
			AddedBy:   "",
			AddedAt:   nil,
			MediaJSON: mediaJSON,
			LinkURL:   linkURL,
		})
	}
	if len(cleanOpts) < 2 || len(cleanOpts) > maxOpts {
		return nil, "MESSAGE_POLL_INVALID", errors.New("invalid poll options count")
	}
	parsed.Options = cleanOpts
	cleanedMeta, metaErr := sanitizePollOptionMetaJSON(parsed.OptionMetaJSON)
	if metaErr != nil {
		return nil, "MESSAGE_POLL_INVALID", metaErr
	}
	parsed.OptionMetaJSON = cleanedMeta
	parsed.AllowMultiple = parsed.AllowMultiple && !parsed.IsQuiz
	if parsed.IsQuiz {
		_, hasExplicitCorrectOpt := pollMap["correct_option"]
		if len(parsed.CorrectAnswers) > 0 {
			seen := make(map[int]struct{}, len(parsed.CorrectAnswers))
			dedup := make([]int, 0, len(parsed.CorrectAnswers))
			for _, ca := range parsed.CorrectAnswers {
				if ca < 0 || ca >= len(cleanOpts) {
					return nil, "MESSAGE_POLL_INVALID", errors.New("测验正确答案索引无效")
				}
				if _, dup := seen[ca]; !dup {
					seen[ca] = struct{}{}
					dedup = append(dedup, ca)
				}
			}
			parsed.CorrectAnswers = dedup
			if hasExplicitCorrectOpt {
				if parsed.CorrectOption < 0 || parsed.CorrectOption >= len(cleanOpts) {
					return nil, "MESSAGE_POLL_INVALID", errors.New("测验正确答案索引无效")
				}
			} else {
				parsed.CorrectOption = dedup[0]
			}
		} else {
			if parsed.CorrectOption < 0 || parsed.CorrectOption >= len(cleanOpts) {
				return nil, "MESSAGE_POLL_INVALID", errors.New("测验正确答案索引无效")
			}
			parsed.CorrectAnswers = []int{parsed.CorrectOption}
		}
	} else {
		parsed.CorrectOption = -1
		parsed.CorrectAnswers = nil
	}
	if parsed.ClosePeriod < 0 {
		parsed.ClosePeriod = 0
	} else if parsed.ClosePeriod > maxPollClosePeriodSec {
		parsed.ClosePeriod = maxPollClosePeriodSec
	}
	if parsed.CloseDate != nil {
		if parsed.CloseDate.IsZero() {
			parsed.CloseDate = nil
		} else {
			cd := parsed.CloseDate.UTC()
			if cd.Unix() < 0 || cd.Unix() > maxPollCloseDateUnix {
				return nil, "MESSAGE_POLL_INVALID", errors.New("投票截止时间无效")
			}
			parsed.CloseDate = &cd
		}
	}
	return &parsed, "", nil
}

func isStrictSignedMediaQuery(rawQuery string) bool {
	if rawQuery == "" {
		return false
	}
	parts := strings.Split(rawQuery, "&")
	if len(parts) == 0 || len(parts) > 2 {
		return false
	}
	seen := make(map[string]bool, 2)
	for _, part := range parts {
		if part == "" {
			return false
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" || v == "" || strings.Contains(v, "=") {
			return false
		}
		if seen[k] {
			return false
		}
		seen[k] = true
		switch k {
		case "exp":
			if len(v) > 20 {
				return false
			}
			for i := 0; i < len(v); i++ {
				if v[i] < '0' || v[i] > '9' {
					return false
				}
			}
		case "sig":
			if len(v) > 128 {
				return false
			}
			for i := 0; i < len(v); i++ {
				c := v[i]
				if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
					return false
				}
			}
		default:
			return false
		}
	}
	return seen["exp"] && seen["sig"]
}

func isInternalRelativeMediaPath(s string) bool {
	if s == "" {
		return false
	}
	// Reject any ASCII control character anywhere in the raw input (including \x00, \x0b, \x0c, \t, \r, \n, \x7f).
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 512 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c <= 0x20 || c == 0x7f || c == '\\' || c == '%' || c == ':' || c == '#' {
			return false
		}
	}
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "//") {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil ||
		parsed.Scheme != "" || parsed.Host != "" || parsed.Opaque != "" ||
		parsed.User != nil || parsed.Fragment != "" || parsed.ForceQuery ||
		hasUnsafeURLCharsOrTraversalAPI(trimmed, parsed) {
		return false
	}
	if strings.HasSuffix(parsed.Path, "/") {
		return false
	}
	if fid := extractMediaFileIDFromURLAPI(trimmed); fid != "" {
		if strings.Contains(fid, ".") {
			return false
		}
		if strings.Contains(trimmed, "?") {
			if !isStrictSignedMediaQuery(parsed.RawQuery) {
				return false
			}
		}
		return !textOrEntitiesContainURL(trimmed, nil)
	}
	if key := extractOSSStorageKeyFromCleanURLAPI(trimmed); key != "" {
		if strings.Contains(trimmed, "?") || parsed.RawQuery != "" {
			return false
		}
		segs := strings.Split(key, "/")
		for i, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
			if i < len(segs)-1 {
				if strings.Contains(seg, ".") {
					return false
				}
			} else if strings.Contains(seg, ".") {
				if strings.Count(seg, ".") != 1 {
					return false
				}
				base, ext, _ := strings.Cut(seg, ".")
				if base == "" || !nonURLFileExtensions[strings.ToLower(ext)] {
					return false
				}
			}
		}
		return !textOrEntitiesContainURL(trimmed, nil)
	}
	return false
}

func isExternalURLOrLinkValue(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	if !ValidateTextURLScheme(trimmed) {
		return true
	}
	if isInternalRelativeMediaPath(s) {
		return false
	}
	if strings.HasPrefix(trimmed, "//") {
		return true
	}
	if parsed, err := url.Parse(trimmed); err != nil || (parsed != nil && strings.TrimSpace(parsed.Scheme) != "") {
		return true
	}
	if colonIdx := strings.IndexByte(trimmed, ':'); colonIdx >= 0 {
		slashIdx := strings.IndexByte(trimmed, '/')
		if slashIdx < 0 || colonIdx < slashIdx {
			return true
		}
	}
	// On explicit URL-bearing metadata keys, any non-empty value that fails the strict
	// canonical internal media path allowlist is treated as an external/untrusted link.
	return true
}

func jsonValueContainsLink(v any, depth int) bool {
	if depth > maxMediaNestDepth {
		return true
	}
	if v == nil {
		return false
	}
	switch t := v.(type) {
	case string:
		if hasDangerousURLSchemePrefix(t) {
			return true
		}
		return textOrEntitiesContainURL(t, nil)
	case map[string]any:
		for k, val := range t {
			folded := models.FoldJSONKeyASCII(k)
			if isAlwaysExternalLinkMetaKey(k) {
				if s, ok := val.(string); ok {
					if strings.TrimSpace(s) != "" {
						return true
					}
				} else if val != nil {
					return true
				}
			} else if isURLMetaKey(k) {
				if s, ok := val.(string); ok {
					if isExternalURLOrLinkValue(s) {
						return true
					}
				} else if val != nil {
					return true
				}
			} else if folded == "entities" {
				if textOrEntitiesContainURL("", val) || jsonValueContainsLink(val, depth+1) {
					return true
				}
			} else if folded == "media_json" {
				if s, ok := val.(string); ok {
					if jsonStringContainsLinkDepth(s, depth+1) {
						return true
					}
				} else if jsonValueContainsLink(val, depth+1) {
					return true
				}
			} else if jsonValueContainsLink(val, depth+1) {
				return true
			}
		}
	case []any:
		for _, item := range t {
			if jsonValueContainsLink(item, depth+1) {
				return true
			}
		}
	}
	return false
}

func jsonStringContainsLinkDepth(raw string, depth int) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return false
	}
	if depth > maxMediaNestDepth {
		return true
	}
	var obj any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return true
	}
	return jsonValueContainsLink(obj, depth)
}

func jsonStringContainsLink(raw string) bool {
	return jsonStringContainsLinkDepth(raw, 0)
}

// PollContainsLink reports whether any text, option, link_url, media_json, or option_meta_json field
// in a resolved poll contains a link (used to enforce group embed_links / NoLinks restrictions).
func PollContainsLink(p *models.Poll) bool {
	if p == nil {
		return false
	}
	if textOrEntitiesContainURL(p.Question, nil) ||
		textOrEntitiesContainURL(p.Description, nil) ||
		textOrEntitiesContainURL(p.Solution, nil) {
		return true
	}
	for _, o := range p.Options {
		if textOrEntitiesContainURL(o.Text, nil) || strings.TrimSpace(o.LinkURL) != "" {
			return true
		}
		if jsonStringContainsLink(o.MediaJSON) {
			return true
		}
	}
	if trimmedMeta := strings.TrimSpace(p.OptionMetaJSON); trimmedMeta != "" && trimmedMeta != "{}" && trimmedMeta != "null" {
		var metaObj map[string]any
		if err := json.Unmarshal([]byte(trimmedMeta), &metaObj); err != nil || metaObj == nil {
			return true
		}
		if jsonValueContainsLink(metaObj, 0) {
			return true
		}
	}
	return false
}

func (s *Server) handleAddPollAnswer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_poll_extensions") {
		return
	}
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
	canonChID, code, errMsg := s.checkPollAccess(r.Context(), claims, existing, "无权访问该投票")
	if code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	isMgr := existing.CreatorUID == claims.UID || models.IsAdminRole(claims.Role) ||
		(existing.ChannelType == models.ChannelTypeGroup && s.store.IsGroupAdminOrOwner(r.Context(), canonChID, claims.UID))
	if !existing.OpenAnswers && !isMgr {
		writeErr(w, http.StatusForbidden, "该投票未开启允许成员新增选项")
		return
	}
	var req struct {
		Text      string          `json:"text"`
		LinkURL   string          `json:"link_url"`
		MediaJSON string          `json:"media_json"`
		Entities  []any           `json:"entities,omitempty"`
		Media     json.RawMessage `json:"media,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeErr(w, http.StatusBadRequest, "选项内容不能为空")
		return
	}
	if utf8.RuneCountInString(text) > 200 {
		writeValidationErr(w, "MESSAGE_TOO_LONG", "单个投票选项不能超过 200 字")
		return
	}
	if len(req.Entities) > 0 {
		if err := validatePollEntityURLs(req.Entities); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := validateJSONNestedURLs(req.Entities, 0); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	linkURL := strings.TrimSpace(req.LinkURL)
	if linkURL == "" && len(req.Entities) > 0 {
		for _, rawEnt := range req.Entities {
			if m, ok := rawEnt.(map[string]any); ok {
				for ek, ev := range m {
					foldedEK := models.FoldJSONKeyASCII(ek)
					if foldedEK == "url" || foldedEK == "href" {
						if u, okU := ev.(string); okU && strings.TrimSpace(u) != "" {
							linkURL = strings.TrimSpace(u)
							break
						}
					}
				}
				if linkURL != "" {
					break
				}
			}
		}
	}
	if linkURL != "" && !ValidateTextURLScheme(linkURL) {
		writeErr(w, http.StatusBadRequest, "无效的选项链接协议")
		return
	}
	mediaJSON := strings.TrimSpace(req.MediaJSON)
	if mediaJSON == "" && len(req.Media) > 0 && string(req.Media) != "null" {
		mediaJSON = strings.TrimSpace(string(req.Media))
	}
	if mediaJSON != "" {
		if err := validatePollOptionMediaJSON(mediaJSON); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if code, msg := s.authorizePollOptionMediaJSON(r.Context(), claims, mediaJSON); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	if existing.ChannelType == models.ChannelTypeGroup && !models.IsAdminRole(claims.Role) {
		grp, gErr := s.store.GetGroup(r.Context(), canonChID)
		if gErr != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		if code, msg := s.checkGroupSendRestrictions(r.Context(), claims, grp, models.MsgTypePoll, false, false); code != 0 {
			writeErr(w, code, msg)
			return
		}
		optionHasLink := textOrEntitiesContainURL(text, req.Entities) || linkURL != "" || jsonStringContainsLink(mediaJSON) || jsonValueContainsLink(req.Entities, 0)
		if code, msg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, grp, false, optionHasLink); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	entitiesJSON := ""
	if len(req.Entities) > 0 {
		if eb, mErr := json.Marshal(req.Entities); mErr == nil {
			entitiesJSON = string(eb)
		}
	}
	now := time.Now().UTC()
	updated, err := s.store.AddPollOption(r.Context(), pollID, models.PollOption{
		Text:         text,
		AddedBy:      claims.UID,
		AddedAt:      &now,
		LinkURL:      linkURL,
		MediaJSON:    mediaJSON,
		EntitiesJSON: entitiesJSON,
	}, MaxPollOptions)
	if err != nil {
		if errors.Is(err, store.ErrPollClosed) {
			writeErr(w, http.StatusBadRequest, "该投票已截止")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.broadcastPollUpdated(r.Context(), claims.UID, updated)
	writeJSON(w, http.StatusOK, map[string]any{"poll": models.SanitizePollForViewer(updated, claims.UID, claims.Role)})
}

func (s *Server) handleDeletePollAnswer(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_poll_extensions") {
		return
	}
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	optIdx, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, "optionIndex")))
	if err != nil || optIdx < 0 {
		writeErr(w, http.StatusBadRequest, "invalid option index")
		return
	}
	existing, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	canonChID, code, errMsg := s.checkPollAccess(r.Context(), claims, existing, "无权访问该投票")
	if code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	canDel := existing.CreatorUID == claims.UID || models.IsAdminRole(claims.Role) ||
		(existing.ChannelType == models.ChannelTypeGroup && s.store.IsGroupAdminOrOwner(r.Context(), canonChID, claims.UID))
	if !canDel {
		for _, opt := range existing.Options {
			if opt.Index == optIdx && opt.AddedBy == claims.UID {
				canDel = true
				break
			}
		}
	}
	if !canDel {
		writeErr(w, http.StatusForbidden, "仅投票发起人、管理员或该选项添加者可删除选项")
		return
	}
	updated, err := s.store.DeletePollOption(r.Context(), pollID, optIdx)
	if err != nil {
		if errors.Is(err, store.ErrPollClosed) {
			writeErr(w, http.StatusBadRequest, "该投票已截止")
			return
		}
		if errors.Is(err, store.ErrPollCorrectOptionProtected) {
			writeErr(w, http.StatusBadRequest, "无法删除测验的正确答案选项")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "选项不存在")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.broadcastPollUpdated(r.Context(), claims.UID, updated)
	writeJSON(w, http.StatusOK, map[string]any{"poll": models.SanitizePollForViewer(updated, claims.UID, claims.Role)})
}

func (s *Server) handleGetPollVotes(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	pollID := chi.URLParam(r, "pollID")
	p, err := s.store.GetPoll(r.Context(), pollID)
	if err != nil || p == nil {
		writeErr(w, http.StatusNotFound, "poll not found")
		return
	}
	if _, code, errMsg := s.checkPollAccess(r.Context(), claims, p, "无权查看该投票明细"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if p.IsAnonymous {
		writeJSON(w, http.StatusOK, map[string]any{"votes": []any{}, "count": 0})
		return
	}
	if p.HideResultsUntilClose && !p.IsClosed && p.CreatorUID != claims.UID && !models.IsAdminRole(claims.Role) {
		if p.CloseDate == nil || time.Now().Before(*p.CloseDate) {
			writeErr(w, http.StatusForbidden, "该投票在截止前隐藏投票结果")
			return
		}
	}
	var optFilter *int
	if raw := strings.TrimSpace(r.URL.Query().Get("option_index")); raw != "" {
		parsed, pErr := strconv.Atoi(raw)
		if pErr != nil || parsed < 0 {
			writeErr(w, http.StatusBadRequest, "invalid option_index")
			return
		}
		optFilter = &parsed
	}
	recs, err := s.store.ListPollVotes(r.Context(), pollID, optFilter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type voteItem struct {
		UserUID     string `json:"user_uid"`
		Username    string `json:"username,omitempty"`
		Nickname    string `json:"nickname,omitempty"`
		OptionIndex int    `json:"option_index"`
		VotedAt     string `json:"voted_at"`
		VotedAtUnix int64  `json:"voted_at_unix"`
	}
	items := make([]voteItem, 0, len(recs))
	for _, rec := range recs {
		vi := voteItem{
			UserUID:     rec.UserUID,
			OptionIndex: rec.OptionIndex,
			VotedAt:     rec.VotedAt.UTC().Format(time.RFC3339),
			VotedAtUnix: rec.VotedAt.Unix(),
		}
		if u, uErr := s.store.GetUserByUID(r.Context(), rec.UserUID); uErr == nil && u != nil {
			vi.Username = u.Username
			vi.Nickname = u.Nickname
		}
		items = append(items, vi)
	}
	writeJSON(w, http.StatusOK, map[string]any{"votes": items, "count": len(items)})
}

func (s *Server) broadcastPollUpdated(ctx context.Context, actorUID string, poll *models.Poll) {
	if poll == nil {
		return
	}
	sanitized := models.SanitizePollForViewer(poll, "", "")
	cmd, _ := json.Marshal(map[string]any{
		"type":    models.MsgTypePollVote,
		"poll_id": poll.PollID,
		"poll":    sanitized,
	})
	targetID := pollDeliveryTargetID(poll, actorUID)
	if s.messenger != nil && targetID != "" {
		_ = s.messenger.SendMessage(ctx, actorUID, targetID, poll.ChannelType, cmd)
	}
	isClosed := poll.IsClosed || (poll.CloseDate != nil && !poll.CloseDate.IsZero() && !time.Now().Before(*poll.CloseDate))
	if poll.HideResultsUntilClose && !isClosed && poll.CreatorUID != "" && s.hub != nil && targetID != "" {
		creatorCmd, _ := json.Marshal(map[string]any{
			"type":     models.MsgTypePollVote,
			"poll_id":  poll.PollID,
			"poll":     models.SanitizePollForViewer(poll, poll.CreatorUID, ""),
			"only_uid": poll.CreatorUID,
		})
		s.hub.PushToUIDs([]string{poll.CreatorUID}, wshub.Event{
			Type:        "message.event",
			ChannelID:   targetID,
			ChannelType: poll.ChannelType,
			FromUID:     actorUID,
			TargetUID:   poll.CreatorUID,
			Payload:     creatorCmd,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	if s.messenger == nil {
		if h := s.getRound29Hooks(); h.OnPollUpdated != nil {
			h.OnPollUpdated(ctx, poll)
		}
	}
}

// ==================== GAP-06: Admin Bulk Delete Member Reactions ====================

func (s *Server) handleBulkDeleteMemberReactions(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_reactions") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	targetUID := chi.URLParam(r, "uid")
	grp, err := s.store.GetGroup(r.Context(), gid)
	if err != nil || grp == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !models.IsAdminRole(claims.Role) && (!s.store.IsGroupMember(r.Context(), grp.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), grp.GroupID, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可操作群组表情回应")
		return
	}
	if targetUID != claims.UID && !models.IsAdminRole(claims.Role) {
		if !s.hasGroupAdminRight(r.Context(), claims, gid, "delete_messages") {
			writeErr(w, http.StatusForbidden, "仅群主或具删除消息权限的管理员可批量清除成员表情回应")
			return
		}
	}
	affected, err := s.store.RemoveUserChannelReactions(r.Context(), gid, models.ChannelTypeGroup, targetUID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, msgID := range affected {
		reactions, _ := s.store.GetReactions(r.Context(), msgID)
		if s.messenger != nil {
			cmd, _ := json.Marshal(map[string]any{
				"type":              models.MsgTypeReaction,
				"target_msg_id":     msgID,
				"target_message_id": msgID,
				"reactions":         reactions,
				"operator_uid":      claims.UID,
				"removed_uid":       targetUID,
			})
			_ = s.messenger.SendMessage(r.Context(), claims.UID, gid, models.ChannelTypeGroup, cmd)
		}
		if s.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"message_id":   msgID,
				"reactions":    reactions,
				"operator_uid": claims.UID,
				"removed_uid":  targetUID,
			})
			s.pushGroupEvent(r.Context(), gid, wshub.Event{
				Type:        "message.reactions_updated",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     claims.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"affected_messages": affected,
		"affected_count":    len(affected),
	})
}

// ==================== GAP-08: Group Call Live Comments ====================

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

func (s *Server) isGroupCallMessagesEnabled(ctx context.Context, callID string) bool {
	if s == nil || s.store == nil || callID == "" {
		return false
	}
	if val, err := s.store.GetSystemKV(ctx, "group_call_msgs_enabled:"+callID); err == nil && strings.TrimSpace(val) != "" {
		v := strings.TrimSpace(val)
		return v == "true" || v == "1"
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return false
	}
	return settings.Features.AllowGroupCallComments
}

func (s *Server) handleListGroupCallComments(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	if !s.requireFeature(w, r, "allow_group_call_comments") {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || gc == nil {
		writeErr(w, http.StatusNotFound, "群通话不存在")
		return
	}
	if !models.IsAdminRole(claims.Role) && (!s.store.IsGroupMember(r.Context(), gc.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可查看通话弹幕")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	msgs, err := s.store.ListGroupCallMessages(r.Context(), callID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": msgs})
}

func (s *Server) handleSendGroupCallComment(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	if !s.requireFeature(w, r, "allow_group_call_comments") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || gc == nil || !gc.IsActive {
		writeErr(w, http.StatusNotFound, "群通话不存在或已结束")
		return
	}
	grp, gErr := s.store.GetGroup(r.Context(), gc.GroupID)
	if gErr != nil || grp == nil {
		writeErr(w, http.StatusForbidden, "群组不存在或无权发送群通话弹幕")
		return
	}
	if !models.IsAdminRole(claims.Role) && (!s.store.IsGroupMember(r.Context(), grp.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), grp.GroupID, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可发送群通话弹幕")
		return
	}
	if !isActiveGroupCallParticipant(gc, claims.UID) {
		writeErr(w, http.StatusForbidden, "需先加入群通话才能发送弹幕")
		return
	}
	if !s.isGroupCallMessagesEnabled(r.Context(), gc.CallID) {
		writeErr(w, http.StatusForbidden, "当前群通话已关闭弹幕评论")
		return
	}
	if code, reason := s.checkGroupSendRestrictionsEx(r.Context(), claims, grp, models.MsgTypeText, false, false, true); code != 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "CHAT_WRITE_FORBIDDEN",
			"code":    "CHAT_WRITE_FORBIDDEN",
			"message": reason,
		})
		return
	}
	// Anti-flood rate limit: max 10 comments per 10 seconds per user
	if !allowSlidingWindowRate(&s.groupCallCommentRateMu, &s.groupCallCommentRate, claims.UID, 10, 10*time.Second) {
		writeErr(w, http.StatusTooManyRequests, "弹幕发送过于频繁，请稍后再试")
		return
	}
	var req struct {
		Text     string `json:"text"`
		Message  string `json:"message"`
		Entities []any  `json:"entities,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = strings.TrimSpace(req.Message)
	}
	if text == "" {
		writeErr(w, http.StatusBadRequest, "弹幕内容不能为空")
		return
	}
	if utf8.RuneCountInString(text) > 256 {
		writeErr(w, http.StatusBadRequest, "群通话弹幕长度不能超过 256 字")
		return
	}
	entJSON := "[]"
	if len(req.Entities) > 0 {
		if code, detail := ValidateEntityList(req.Entities, text); code != "" {
			writeErr(w, http.StatusBadRequest, detail)
			return
		}
		if err := validatePollEntityURLs(req.Entities); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if raw, mErr := json.Marshal(req.Entities); mErr == nil {
			entJSON = string(raw)
		}
	}
	fromAdmin := models.IsAdminRole(claims.Role) || s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID)
	msg := &models.GroupCallMessage{
		CallID:       gc.CallID,
		GroupID:      gc.GroupID,
		FromUID:      claims.UID,
		FromAdmin:    fromAdmin,
		MessageText:  text,
		EntitiesJSON: entJSON,
	}
	if err := s.store.CreateGroupCallMessage(r.Context(), msg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.hub != nil {
		evPayload, _ := json.Marshal(map[string]any{
			"call_id":  gc.CallID,
			"group_id": gc.GroupID,
			"comment":  msg,
		})
		s.pushGroupEvent(r.Context(), gc.GroupID, wshub.Event{
			Type:        "group_call.comment",
			ChannelID:   gc.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     claims.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	if h := s.getRound29Hooks(); h.OnGroupCallComment != nil {
		h.OnGroupCallComment(r.Context(), gc.CallID, gc.GroupID, msg)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"comment": msg})
}

func (s *Server) handleDeleteGroupCallComment(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	if !s.requireFeature(w, r, "allow_group_call_comments") {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	commentID, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, "commentID")))
	if err != nil || commentID <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid comment id")
		return
	}
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || gc == nil {
		writeErr(w, http.StatusNotFound, "群通话不存在")
		return
	}
	isActiveMember := s.store.IsGroupMember(r.Context(), gc.GroupID, claims.UID) && !s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID)
	isMgr := models.IsAdminRole(claims.Role) || (gc.CreatorUID == claims.UID && isActiveMember) || (isActiveMember && s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID))
	if !isMgr {
		if !isActiveMember {
			writeErr(w, http.StatusForbidden, "仅群成员可操作群通话弹幕")
			return
		}
		existing, gErr := s.store.GetGroupCallMessageByID(r.Context(), callID, commentID)
		if gErr != nil || existing == nil || existing.FromUID != claims.UID {
			writeErr(w, http.StatusForbidden, "仅群管理员或发送者本人可删除群通话弹幕")
			return
		}
	}
	deleted, err := s.store.DeleteGroupCallMessages(r.Context(), callID, []int{commentID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(deleted) == 0 {
		writeErr(w, http.StatusNotFound, "弹幕不存在")
		return
	}
	if s.hub != nil {
		evPayload, _ := json.Marshal(map[string]any{
			"call_id":     gc.CallID,
			"group_id":    gc.GroupID,
			"comment_ids": deleted,
		})
		s.pushGroupEvent(r.Context(), gc.GroupID, wshub.Event{
			Type:        "group_call.comment_deleted",
			ChannelID:   gc.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     claims.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	if h := s.getRound29Hooks(); h.OnGroupCallCommentDeleted != nil {
		h.OnGroupCallCommentDeleted(r.Context(), gc.CallID, gc.GroupID, deleted)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted_ids": deleted})
}

// ==================== GAP-09: Suggest Friend Birthday ====================

func ValidateBirthdayDate(day, month, year int) error {
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return errors.New("生日日期无效")
	}
	checkYear := year
	if checkYear == 0 {
		checkYear = 2000 // leap year so Feb 29 is allowed when year is omitted
	} else if checkYear < 1900 || checkYear > time.Now().Year() {
		return errors.New("生日年份无效")
	}
	t := time.Date(checkYear, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if int(t.Month()) != month || t.Day() != day {
		return errors.New("生日日期无效")
	}
	return nil
}

func (s *Server) handleSuggestBirthday(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	targetUID := strings.TrimSpace(chi.URLParam(r, "uid"))
	if targetUID == "" || targetUID == claims.UID || models.IsSystemUser(targetUID, "") {
		writeErr(w, http.StatusBadRequest, "无效的目标好友")
		return
	}
	target, err := s.store.GetUserByUID(r.Context(), targetUID)
	if err != nil || target == nil {
		writeErr(w, http.StatusNotFound, "目标用户不存在")
		return
	}
	if models.IsSystemUser(target.UID, target.Role) {
		writeErr(w, http.StatusBadRequest, "无效的目标好友")
		return
	}
	if target.Status != "active" || target.IsFrozen() {
		writeErr(w, http.StatusBadRequest, "目标用户账号已被禁用或冻结")
		return
	}
	if s.store.IsBlocked(r.Context(), targetUID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, targetUID) {
		writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法发送生日建议")
		return
	}
	if !s.canInteractWithUser(r.Context(), claims, targetUID) {
		writeErr(w, http.StatusForbidden, "当前暂不支持向非好友发送生日建议")
		return
	}
	var req struct {
		Day   int `json:"day"`
		Month int `json:"month"`
		Year  int `json:"year"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := ValidateBirthdayDate(req.Day, req.Month, req.Year); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	bdayMap := map[string]any{"day": req.Day, "month": req.Month}
	bdayText := fmt.Sprintf("%02d-%02d", req.Month, req.Day)
	if req.Year > 0 {
		bdayMap["year"] = req.Year
		bdayText = fmt.Sprintf("%04d-%02d-%02d", req.Year, req.Month, req.Day)
	}
	msgID := uuid.NewString()
	now := time.Now().UTC()
	payloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     msgID,
		"from_uid":       claims.UID,
		"service_action": "suggest_birthday",
		"birthday":       bdayMap,
		"text":           fmt.Sprintf("建议你将生日设置为 %s", bdayText),
		"sent_at":        now.Format(time.RFC3339),
	}
	raw, _ := json.Marshal(payloadMap)
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   auditChannelKey(claims.UID, targetUID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(raw),
		CreatedAt:   now,
	}
	if err := s.store.SaveAuditMessage(r.Context(), audit); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.messenger != nil {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, targetUID, models.ChannelTypePerson, raw)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"message_id": msgID,
		"tg_msg_id":  audit.TGMsgID,
		"birthday":   bdayMap,
	})
}

// ==================== GAP-17: Private OpenAI-Compatible AI Engine & Tones ====================

var (
	ErrAIDisabledByAdmin    = errors.New("AI_DISABLED_BY_ADMIN")
	ErrAINotConfigured      = errors.New("AI_NOT_CONFIGURED")
	ErrAIRateLimited        = errors.New("AI_RATE_LIMITED")
	ErrAIDailyLimitExceeded = errors.New("AI_DAILY_LIMIT_EXCEEDED")
	ErrAISSRFBlocked        = errors.New("AI_SSRF_BLOCKED")
)

func resolveOpenAICompletionsURL(rawURL string) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", ErrAINotConfigured
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return "", errors.New("无效的 AI 接口地址")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", errors.New("AI 接口地址仅支持 http:// 或 https://")
	}
	trimmed := strings.TrimRight(u, "/")
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "/chat/completions") {
		return trimmed, nil
	}
	if strings.HasSuffix(lower, "/v1") {
		return trimmed + "/chat/completions", nil
	}
	return trimmed + "/v1/chat/completions", nil
}

func (s *Server) newAISafeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           s.proxyDialContext,
			ResponseHeaderTimeout: timeout,
			DisableKeepAlives:     true,
		},
		// Strictly disable HTTP redirects on LLM API calls so Authorization Bearer keys and user text are NEVER forwarded to redirect targets.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func redactSecretFromError(err error, secret string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if s := strings.TrimSpace(secret); s != "" && strings.Contains(msg, s) {
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
	}
	return msg
}

// CallOpenAICompatible sends strictly ONLY systemPrompt + singleUserText (zero chat history!)
// to the configured OpenAI-compatible /v1/chat/completions endpoint with full SSRF enforcement.
func (s *Server) CallOpenAICompatible(ctx context.Context, apiURL, apiKey, model, systemPrompt, singleUserText string) (string, error) {
	endpoint, err := resolveOpenAICompletionsURL(apiURL)
	if err != nil {
		return "", err
	}
	parsed, _ := url.Parse(endpoint)
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(parsed.Hostname()) {
		return "", ErrAISSRFBlocked
	}
	if strings.TrimSpace(model) == "" {
		model = "gpt-4o-mini"
	}
	reqBody, _ := json.Marshal(map[string]any{
		"model":       model,
		"temperature": 0.3,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": singleUserText},
		},
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", errors.New(redactSecretFromError(err, apiKey))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	client := s.newAISafeHTTPClient(25 * time.Second)
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, errProxySSRFBlocked) {
			return "", ErrAISSRFBlocked
		}
		return "", errors.New(redactSecretFromError(err, apiKey))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	var parsedResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsedResp); err != nil || len(parsedResp.Choices) == 0 {
		return "", errors.New("empty ai upstream response")
	}
	out := strings.TrimSpace(parsedResp.Choices[0].Message.Content)
	if out == "" {
		return "", errors.New("empty ai upstream response")
	}
	return out, nil
}

func (s *Server) checkAndConsumeAIQuota(ctx context.Context, userUID, role string) (apiURL, apiKey, model string, usedFallback bool, err error) {
	settings, sErr := s.store.GetSettings(ctx)
	if sErr != nil {
		return "", "", "", false, sErr
	}
	// Global non-bypass: AllowAITools is NEVER bypassed for admins!
	eff := models.EffectiveFeatureFlagsForRole(settings, role)
	if !eff.AllowAITools {
		return "", "", "", false, ErrAIDisabledByAdmin
	}
	apiURL, apiKey, model, usedFallback = models.ResolveEffectiveAIConfig(settings)
	if apiURL == "" || apiKey == "" {
		return "", "", "", false, ErrAINotConfigured
	}
	parsed, pErr := url.Parse(apiURL)
	if pErr != nil || parsed.Host == "" {
		return "", "", "", false, ErrAINotConfigured
	}
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(parsed.Hostname()) {
		return "", "", "", false, ErrAISSRFBlocked
	}
	rpmLimit := models.EffectiveAIRPMLimit(settings)
	if !allowSlidingWindowRate(&s.aiRateMu, &s.aiRateMap, userUID, rpmLimit, time.Minute) {
		return "", "", "", false, ErrAIRateLimited
	}
	dailyLimit := models.EffectiveAIDailyLimit(settings)
	dayKey := time.Now().UTC().Format("2006-01-02")
	_, allowed, dErr := s.store.IncrementAIUsageDaily(ctx, userUID, dayKey, dailyLimit)
	if dErr != nil {
		return "", "", "", false, dErr
	}
	if !allowed {
		return "", "", "", false, ErrAIDailyLimitExceeded
	}
	return apiURL, apiKey, model, usedFallback, nil
}

// RunAISummarize summarizes strictly the single provided targetText via the configured private OpenAI-compatible LLM.
func (s *Server) RunAISummarize(ctx context.Context, userUID, role, targetText, toLang, tone string) (string, bool, error) {
	cleanText := strings.TrimSpace(targetText)
	if cleanText == "" {
		return "", false, errors.New("摘要文本不能为空")
	}
	if utf8.RuneCountInString(cleanText) > MaxMessageTextRunes*2 {
		cleanText = models.TruncateRunes(cleanText, MaxMessageTextRunes*2)
	}
	apiURL, apiKey, model, usedFallback, err := s.checkAndConsumeAIQuota(ctx, userUID, role)
	if err != nil {
		return "", false, err
	}
	langHint := strings.TrimSpace(toLang)
	if langHint == "" {
		langHint = "Simplified Chinese (zh-CN)"
	}
	sysPrompt := fmt.Sprintf("You are a concise private message summarizer. Summarize ONLY the single message provided by the user into clear bullet points in %s. Do not invent facts or reference external history.", langHint)
	if strings.TrimSpace(tone) != "" {
		sysPrompt += " Tone: " + strings.TrimSpace(tone) + "."
	}
	res, err := s.CallOpenAICompatible(ctx, apiURL, apiKey, model, sysPrompt, cleanText)
	return res, usedFallback, err
}

// RunAICompose rewrites/proofreads/translates strictly the single provided inputText via the configured private OpenAI-compatible LLM.
func (s *Server) RunAICompose(ctx context.Context, userUID, role, inputText string, proofread, emojify bool, translateToLang, tonePrompt string) (string, bool, error) {
	cleanText := strings.TrimSpace(inputText)
	if cleanText == "" {
		return "", false, errors.New("待润色文本不能为空")
	}
	if utf8.RuneCountInString(cleanText) > MaxMessageTextRunes {
		cleanText = models.TruncateRunes(cleanText, MaxMessageTextRunes)
	}
	apiURL, apiKey, model, usedFallback, err := s.checkAndConsumeAIQuota(ctx, userUID, role)
	if err != nil {
		return "", false, err
	}
	var instructions []string
	instructions = append(instructions, "You are a private writing assistant. Transform ONLY the single draft text provided by the user and output ONLY the final rewritten text without extra commentary.")
	if proofread {
		instructions = append(instructions, "Fix grammar, spelling, and punctuation while preserving the original meaning.")
	}
	if strings.TrimSpace(translateToLang) != "" {
		instructions = append(instructions, "Translate the text naturally into "+strings.TrimSpace(translateToLang)+".")
	}
	if strings.TrimSpace(tonePrompt) != "" {
		instructions = append(instructions, "Apply this writing style/tone: "+strings.TrimSpace(tonePrompt))
	}
	if emojify {
		instructions = append(instructions, "Add tasteful, relevant emojis where appropriate.")
	}
	res, err := s.CallOpenAICompatible(ctx, apiURL, apiKey, model, strings.Join(instructions, " "), cleanText)
	return res, usedFallback, err
}

func writeAIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAIDisabledByAdmin):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "FEATURE_DISABLED", "code": "FEATURE_DISABLED", "message": "管理员尚未开启 AI 工具功能"})
	case errors.Is(err, ErrAINotConfigured):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI_NOT_CONFIGURED", "code": "AI_NOT_CONFIGURED", "message": "未配置私服 AI 大模型接口或密钥"})
	case errors.Is(err, ErrAISSRFBlocked):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "SSRF_BLOCKED", "code": "SSRF_BLOCKED", "message": "禁止访问内网或受限地址"})
	case errors.Is(err, ErrAIRateLimited):
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "AI_RATE_LIMITED", "code": "AI_RATE_LIMITED", "message": "AI 调用过于频繁（超过每分钟上限），请稍后再试"})
	case errors.Is(err, ErrAIDailyLimitExceeded):
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "AI_DAILY_LIMIT_EXCEEDED", "code": "AI_DAILY_LIMIT_EXCEEDED", "message": "今日 AI 使用次数已达上限，请明天再试"})
	default:
		writeErr(w, http.StatusBadGateway, err.Error())
	}
}

func (s *Server) handleAISummarize(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		MessageID string `json:"message_id"`
		Text      string `json:"text"`
		ToLang    string `json:"to_lang"`
		Tone      string `json:"tone"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	targetText := strings.TrimSpace(req.Text)
	if req.MessageID != "" {
		msg, ok := s.requireMessageAccess(w, r, strings.TrimSpace(req.MessageID))
		if !ok {
			return
		}
		if msg.IsRecalled {
			writeErr(w, http.StatusForbidden, "已撤回的消息无法生成摘要")
			return
		}
		var pm map[string]any
		_ = json.Unmarshal([]byte(msg.PayloadJSON), &pm)
		if extracted := strings.TrimSpace(firstStringField(pm, "text", "caption", "content")); extracted != "" {
			targetText = extracted
		}
	}
	if targetText == "" {
		writeErr(w, http.StatusBadRequest, "摘要文本不能为空")
		return
	}
	summary, usedFallback, err := s.RunAISummarize(r.Context(), claims.UID, claims.Role, targetText, req.ToLang, req.Tone)
	if err != nil {
		writeAIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary":       summary,
		"used_fallback": usedFallback,
	})
}

func isBuiltinDefaultAIToneKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "formal", "casual", "concise", "short", "enthusiastic", "friendly", "business":
		return true
	default:
		return false
	}
}

func defaultAIToneTitle(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "formal":
		return "正式"
	case "casual":
		return "轻松"
	case "concise", "short":
		return "精简"
	case "enthusiastic", "friendly":
		return "友好"
	case "business":
		return "商务"
	default:
		return strings.TrimSpace(key)
	}
}

func defaultAITonesList() []map[string]any {
	keys := []string{"formal", "casual", "concise", "friendly"}
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"is_default": true,
			"type":       "default",
			"tone":       k,
			"slug":       k,
			"title":      defaultAIToneTitle(k),
			"prompt":     DefaultAITonePrompt(k),
			"emoji_id":   int64(0),
		})
	}
	return out
}

func (s *Server) handleAICompose(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Text            string          `json:"text"`
		Proofread       bool            `json:"proofread"`
		Emojify         bool            `json:"emojify"`
		TranslateToLang string          `json:"translate_to_lang"`
		Tone            json.RawMessage `json:"tone"`
		ToneID          int64           `json:"tone_id"`
		ToneSlug        string          `json:"tone_slug"`
		CustomPrompt    string          `json:"custom_prompt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeErr(w, http.StatusBadRequest, "待润色文本不能为空")
		return
	}

	toneKey := ""
	toneID := req.ToneID
	toneSlug := strings.TrimSpace(req.ToneSlug)
	customPrompt := strings.TrimSpace(req.CustomPrompt)

	// Accept BOTH string ("formal") AND structured Web A JSON object ({type:"default"|"id"|"slug"|"single_use", ...}).
	rawTone := strings.TrimSpace(string(req.Tone))
	if rawTone != "" && rawTone != "null" {
		if rawTone[0] == '"' {
			var strTone string
			if err := json.Unmarshal(req.Tone, &strTone); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid tone")
				return
			}
			toneKey = strings.TrimSpace(strTone)
		} else if rawTone[0] == '{' {
			var toneObj struct {
				Type         string          `json:"type"`
				Tone         string          `json:"tone"`
				Slug         string          `json:"slug"`
				ID           json.RawMessage `json:"id"`
				Prompt       string          `json:"prompt"`
				CustomPrompt string          `json:"custom_prompt"`
				CamelPrompt  string          `json:"customPrompt"`
			}
			if err := json.Unmarshal(req.Tone, &toneObj); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid tone object")
				return
			}
			switch strings.ToLower(strings.TrimSpace(toneObj.Type)) {
			case "id", "custom":
				if len(toneObj.ID) > 0 && string(toneObj.ID) != "null" {
					rawID := strings.Trim(strings.TrimSpace(string(toneObj.ID)), `"`)
					if parsed, pErr := strconv.ParseInt(rawID, 10, 64); pErr == nil && parsed > 0 {
						toneID = parsed
					} else if rawID != "" {
						toneSlug = rawID
					}
				} else if sVal := strings.TrimSpace(toneObj.Slug); sVal != "" {
					toneSlug = sVal
				}
			case "slug":
				if sVal := strings.TrimSpace(toneObj.Slug); sVal != "" {
					toneSlug = sVal
				}
			case "single_use", "singleuse":
				for _, cand := range []string{toneObj.Prompt, toneObj.CustomPrompt, toneObj.CamelPrompt} {
					if c := strings.TrimSpace(cand); c != "" {
						customPrompt = c
						break
					}
				}
			case "default", "":
				if tVal := strings.TrimSpace(toneObj.Tone); tVal != "" {
					toneKey = tVal
				} else if sVal := strings.TrimSpace(toneObj.Slug); sVal != "" {
					toneKey = sVal
				}
			default:
				if len(toneObj.ID) > 0 && string(toneObj.ID) != "null" {
					rawID := strings.Trim(strings.TrimSpace(string(toneObj.ID)), `"`)
					if parsed, pErr := strconv.ParseInt(rawID, 10, 64); pErr == nil && parsed > 0 {
						toneID = parsed
					} else if rawID != "" {
						toneSlug = rawID
					}
				} else if tVal := strings.TrimSpace(toneObj.Tone); tVal != "" {
					toneKey = tVal
				} else if sVal := strings.TrimSpace(toneObj.Slug); sVal != "" {
					toneSlug = sVal
				}
			}
		} else {
			writeErr(w, http.StatusBadRequest, "invalid tone")
			return
		}
	}

	tonePrompt := customPrompt
	if tonePrompt == "" && toneID > 0 {
		t, tErr := s.store.GetAIComposeToneByID(r.Context(), toneID)
		if tErr != nil || t == nil || (t.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) && !s.hasSavedAITone(r.Context(), claims.UID, t.ID)) {
			writeErr(w, http.StatusNotFound, "风格不存在")
			return
		}
		tonePrompt = t.Prompt
	}
	if tonePrompt == "" && toneSlug != "" {
		if isBuiltinDefaultAIToneKey(toneSlug) {
			tonePrompt = DefaultAITonePrompt(toneSlug)
		} else {
			t, tErr := s.store.GetAIComposeToneBySlug(r.Context(), toneSlug)
			if tErr != nil || t == nil {
				writeErr(w, http.StatusNotFound, "风格不存在")
				return
			}
			tonePrompt = t.Prompt
		}
	}
	if tonePrompt == "" && toneKey != "" {
		tonePrompt = DefaultAITonePrompt(toneKey)
	}
	result, usedFallback, err := s.RunAICompose(r.Context(), claims.UID, claims.Role, req.Text, req.Proofread, req.Emojify, req.TranslateToLang, tonePrompt)
	if err != nil {
		writeAIError(w, err)
		return
	}
	resp := map[string]any{
		"result_text":   result,
		"used_fallback": usedFallback,
	}
	if req.Proofread && strings.TrimSpace(req.TranslateToLang) == "" && tonePrompt == "" && !req.Emojify {
		resp["diff_text"] = result
	}
	writeJSON(w, http.StatusOK, resp)
}

// DefaultAITonePrompt resolves built-in tone keys into prompt guidance.
func DefaultAITonePrompt(tone string) string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "formal":
		return "Rewrite in a formal, polite, professional tone."
	case "casual":
		return "Rewrite in a friendly, casual, conversational tone."
	case "concise", "short":
		return "Make the message shorter, clearer, and more concise."
	case "enthusiastic", "friendly":
		return "Rewrite in a warm, positive, enthusiastic tone."
	case "business":
		return "Rewrite in clear executive business language."
	default:
		return strings.TrimSpace(tone)
	}
}

func (s *Server) requireAIToolsEnabled(w http.ResponseWriter, r *http.Request) bool {
	claims := getClaims(r.Context())
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return false
	}
	role := models.RoleMember
	if claims != nil {
		role = claims.Role
	}
	if !models.EffectiveFeatureFlagsForRole(settings, role).AllowAITools {
		writeAIError(w, ErrAIDisabledByAdmin)
		return false
	}
	return true
}

func sanitizeAIToneForViewer(t models.AIComposeTone, viewerUID, viewerRole string) models.AIComposeTone {
	if t.OwnerUID == viewerUID || models.IsAdminRole(viewerRole) {
		return t
	}
	t.Prompt = ""
	if !t.DisplayAuthor {
		t.OwnerUID = ""
	}
	return t
}

func (s *Server) hasSavedAITone(ctx context.Context, viewerUID string, toneID int64) bool {
	if s == nil || s.store == nil || viewerUID == "" || toneID <= 0 {
		return false
	}
	saved, err := s.store.ListSavedAIComposeTones(ctx, viewerUID)
	if err != nil {
		return false
	}
	for _, st := range saved {
		if st.ID == toneID {
			return true
		}
	}
	return false
}

func (s *Server) handleListAITones(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	ownTones, err := s.store.ListAIComposeTones(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	savedTones, _ := s.store.ListSavedAIComposeTones(r.Context(), claims.UID)
	defaults := defaultAITonesList()
	customTones := make([]models.AIComposeTone, 0, len(ownTones)+len(savedTones))
	combined := make([]any, 0, len(defaults)+len(ownTones)+len(savedTones))
	for _, d := range defaults {
		combined = append(combined, d)
	}
	seenIDs := make(map[int64]bool, len(ownTones)+len(savedTones))
	for _, ct := range ownTones {
		seenIDs[ct.ID] = true
		customTones = append(customTones, ct)
		combined = append(combined, ct)
	}
	for _, st := range savedTones {
		if seenIDs[st.ID] {
			continue
		}
		seenIDs[st.ID] = true
		clean := sanitizeAIToneForViewer(st, claims.UID, claims.Role)
		customTones = append(customTones, clean)
		combined = append(combined, clean)
	}
	if qSlug := strings.TrimSpace(r.URL.Query().Get("slug")); qSlug != "" && !isBuiltinDefaultAIToneKey(qSlug) {
		if t, tErr := s.store.GetAIComposeToneBySlug(r.Context(), qSlug); tErr == nil && t != nil {
			if !seenIDs[t.ID] {
				combined = append(combined, sanitizeAIToneForViewer(*t, claims.UID, claims.Role))
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tones":         combined,
		"default_tones": defaults,
		"custom_tones":  customTones,
		"limit":         models.MaxAIComposeTonesPerUser,
	})
}

func (s *Server) handleCreateAITone(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Title         string `json:"title"`
		Prompt        string `json:"prompt"`
		EmojiID       int64  `json:"emoji_id"`
		DisplayAuthor bool   `json:"display_author"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	title := strings.TrimSpace(req.Title)
	prompt := strings.TrimSpace(req.Prompt)
	if title == "" || prompt == "" {
		writeErr(w, http.StatusBadRequest, "风格名称与提示词不能为空")
		return
	}
	if utf8.RuneCountInString(title) > models.MaxAIComposeToneTitleRunes {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("风格名称不能超过 %d 字", models.MaxAIComposeToneTitleRunes))
		return
	}
	if utf8.RuneCountInString(prompt) > models.MaxAIComposeTonePromptRunes {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("风格提示词不能超过 %d 字", models.MaxAIComposeTonePromptRunes))
		return
	}
	existing, _ := s.store.ListAIComposeTones(r.Context(), claims.UID)
	if len(existing) >= models.MaxAIComposeTonesPerUser {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("已达自定义风格数量上限（最多 %d 个）", models.MaxAIComposeTonesPerUser))
		return
	}
	tone := &models.AIComposeTone{
		OwnerUID:      claims.UID,
		Slug:          "tone_" + randomHex(6),
		Title:         title,
		Prompt:        prompt,
		EmojiID:       req.EmojiID,
		DisplayAuthor: req.DisplayAuthor,
		InstallsCount: 1,
	}
	if err := s.store.CreateAIComposeTone(r.Context(), tone); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"tone": tone})
}

func (s *Server) lookupCustomAIToneByIDOrSlug(ctx context.Context, rawID string) (*models.AIComposeTone, error) {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return nil, store.ErrNotFound
	}
	if id, err := strconv.ParseInt(rawID, 10, 64); err == nil && id > 0 {
		return s.store.GetAIComposeToneByID(ctx, id)
	}
	return s.store.GetAIComposeToneBySlug(ctx, rawID)
}

func (s *Server) handleUpdateAITone(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	rawID := strings.TrimSpace(chi.URLParam(r, "id"))
	if rawID == "" {
		writeErr(w, http.StatusBadRequest, "invalid tone id")
		return
	}
	// SRV-R31-07 / WEB-P1-13: Decode JSON body BEFORE tone lookup to close malformed-JSON
	// 400-vs-404 numeric ID existence oracle and allow save/unsave of shared tones.
	var req struct {
		Title         *string `json:"title"`
		Prompt        *string `json:"prompt"`
		EmojiID       *int64  `json:"emoji_id"`
		DisplayAuthor *bool   `json:"display_author"`
		Save          *bool   `json:"save"`
		Unsave        *bool   `json:"unsave"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	existing, err := s.lookupCustomAIToneByIDOrSlug(r.Context(), rawID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "风格不存在")
		return
	}
	_, parseNumErr := strconv.ParseInt(rawID, 10, 64)
	isNumericID := parseNumErr == nil
	hasFieldEdits := req.Title != nil || req.Prompt != nil || req.EmojiID != nil || req.DisplayAuthor != nil
	if (req.Save != nil || req.Unsave != nil) && !hasFieldEdits {
		doSave := true
		if req.Unsave != nil && *req.Unsave {
			doSave = false
		} else if req.Save != nil && !*req.Save {
			doSave = false
		}
		// SRV-R31-07: Block numeric auto-increment ID enumeration when saving another user's private tone;
		// allow saving via unguessable slug, and allow unsaving by ID ONLY if already saved by viewer.
		if existing.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) && isNumericID {
			if doSave || !s.hasSavedAITone(r.Context(), claims.UID, existing.ID) {
				writeErr(w, http.StatusNotFound, "风格不存在")
				return
			}
		}
		if _, sErr := s.store.SaveAIComposeToneForUser(r.Context(), claims.UID, existing.ID, doSave); sErr != nil {
			writeErr(w, http.StatusInternalServerError, sErr.Error())
			return
		}
		reloaded, rErr := s.store.GetAIComposeToneByID(r.Context(), existing.ID)
		if rErr != nil || reloaded == nil {
			reloaded = existing
		}
		sanitized := sanitizeAIToneForViewer(*reloaded, claims.UID, claims.Role)
		writeJSON(w, http.StatusOK, map[string]any{"tone": sanitized, "saved": doSave, "ok": true})
		return
	}
	if existing.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusNotFound, "风格不存在")
		return
	}
	if req.Save != nil || req.Unsave != nil {
		doSave := true
		if req.Unsave != nil && *req.Unsave {
			doSave = false
		} else if req.Save != nil && !*req.Save {
			doSave = false
		}
		_, _ = s.store.SaveAIComposeToneForUser(r.Context(), claims.UID, existing.ID, doSave)
	}
	nextTitle := existing.Title
	if req.Title != nil {
		trimmed := strings.TrimSpace(*req.Title)
		if trimmed == "" {
			writeErr(w, http.StatusBadRequest, "风格名称不能为空")
			return
		}
		if utf8.RuneCountInString(trimmed) > models.MaxAIComposeToneTitleRunes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("风格名称不能超过 %d 字", models.MaxAIComposeToneTitleRunes))
			return
		}
		nextTitle = trimmed
	}
	nextPrompt := existing.Prompt
	if req.Prompt != nil {
		trimmed := strings.TrimSpace(*req.Prompt)
		if trimmed == "" {
			writeErr(w, http.StatusBadRequest, "风格提示词不能为空")
			return
		}
		if utf8.RuneCountInString(trimmed) > models.MaxAIComposeTonePromptRunes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("风格提示词不能超过 %d 字", models.MaxAIComposeTonePromptRunes))
			return
		}
		nextPrompt = trimmed
	}
	nextEmojiID := existing.EmojiID
	if req.EmojiID != nil {
		nextEmojiID = *req.EmojiID
	}
	nextDisplayAuthor := existing.DisplayAuthor
	if req.DisplayAuthor != nil {
		nextDisplayAuthor = *req.DisplayAuthor
	}
	updated, err := s.store.UpdateAIComposeTone(r.Context(), &models.AIComposeTone{
		ID:            existing.ID,
		OwnerUID:      existing.OwnerUID,
		Title:         nextTitle,
		Prompt:        nextPrompt,
		EmojiID:       nextEmojiID,
		DisplayAuthor: nextDisplayAuthor,
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "风格不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tone": updated})
}

func (s *Server) handleDeleteAITone(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	rawID := strings.TrimSpace(chi.URLParam(r, "id"))
	if rawID == "" {
		writeErr(w, http.StatusBadRequest, "invalid tone id")
		return
	}
	existing, err := s.lookupCustomAIToneByIDOrSlug(r.Context(), rawID)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "风格不存在")
		return
	}
	if existing.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusNotFound, "风格不存在")
		return
	}
	if err := s.store.DeleteAIComposeTone(r.Context(), existing.OwnerUID, existing.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "风格不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var aiToneSampleOriginals = []string{
	"Hi team, please remember to submit the weekly progress report before Friday 5 PM.",
	"Thanks for your quick help today! Let's catch up tomorrow morning.",
	"Sorry I missed your call earlier, I was in a meeting and will call you back shortly.",
}

func (s *Server) handleGetAIToneExample(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	rawID := strings.TrimSpace(chi.URLParam(r, "id"))
	if rawID == "" {
		writeErr(w, http.StatusBadRequest, "invalid tone id")
		return
	}
	var toneTitle, tonePrompt string
	if isBuiltinDefaultAIToneKey(rawID) {
		toneTitle = defaultAIToneTitle(rawID)
		tonePrompt = DefaultAITonePrompt(rawID)
	} else {
		_, parseNumErr := strconv.ParseInt(rawID, 10, 64)
		isNumericID := parseNumErr == nil
		tone, err := s.lookupCustomAIToneByIDOrSlug(r.Context(), rawID)
		if err != nil || tone == nil {
			writeErr(w, http.StatusNotFound, "风格不存在")
			return
		}
		if tone.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) && isNumericID && !s.hasSavedAITone(r.Context(), claims.UID, tone.ID) {
			writeErr(w, http.StatusNotFound, "风格不存在")
			return
		}
		toneTitle = tone.Title
		tonePrompt = tone.Prompt
	}
	num, _ := strconv.Atoi(r.URL.Query().Get("num"))
	if num < 0 {
		num = 0
	}
	sample := aiToneSampleOriginals[num%len(aiToneSampleOriginals)]
	rewritten, _, aiErr := s.RunAICompose(r.Context(), claims.UID, claims.Role, sample, false, false, "", tonePrompt)
	if aiErr != nil {
		rewritten = fmt.Sprintf("[%s] %s", toneTitle, sample)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from": sample,
		"to":   rewritten,
		"num":  num % len(aiToneSampleOriginals),
	})
}

func (s *Server) handleSetAIChatStyle(w http.ResponseWriter, r *http.Request) {
	if !s.requireAIToolsEnabled(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string         `json:"channel_id"`
		ChannelType uint8          `json:"channel_type"`
		Style       map[string]any `json:"style"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	chID := strings.TrimSpace(req.ChannelID)
	if chID == "" || len(chID) > 128 {
		writeErr(w, http.StatusBadRequest, "invalid channel_id")
		return
	}
	if req.ChannelType != models.ChannelTypePerson && req.ChannelType != models.ChannelTypeGroup {
		writeErr(w, http.StatusBadRequest, "invalid channel_type")
		return
	}
	peerTarget := chID
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.canAccessChannel(r.Context(), claims, chID, models.ChannelTypeGroup) ||
			(!models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), chID, claims.UID)) {
			writeErr(w, http.StatusForbidden, "无权访问该会话")
			return
		}
	} else {
		otherUID := ""
		if strings.HasPrefix(chID, "p:") {
			a, b, ok := parsePersonChannelParticipants(chID)
			if !ok {
				writeErr(w, http.StatusForbidden, "无权访问该会话")
				return
			}
			if !models.IsAdminRole(claims.Role) && a != claims.UID && b != claims.UID {
				writeErr(w, http.StatusForbidden, "无权访问该会话")
				return
			}
			if a == claims.UID && b == claims.UID {
				peerTarget = claims.UID
			} else if a == claims.UID {
				otherUID = b
				peerTarget = b
			} else if b == claims.UID {
				otherUID = a
				peerTarget = a
			} else {
				if _, errA := s.store.GetUserByUID(r.Context(), a); errA != nil {
					writeErr(w, http.StatusForbidden, "无权访问该会话")
					return
				}
				if _, errB := s.store.GetUserByUID(r.Context(), b); errB != nil {
					writeErr(w, http.StatusForbidden, "无权访问该会话")
					return
				}
			}
		} else if chID != claims.UID {
			otherUID = chID
		}
		if otherUID != "" {
			if _, uErr := s.store.GetUserByUID(r.Context(), otherUID); uErr != nil {
				writeErr(w, http.StatusForbidden, "无权访问该会话")
				return
			}
			if s.store.IsBlocked(r.Context(), otherUID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, otherUID) {
				writeErr(w, http.StatusForbidden, "无权访问该会话")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, otherUID) {
				writeErr(w, http.StatusForbidden, "无权访问该会话")
				return
			}
		}
	}
	styleStr := ""
	if len(req.Style) > 0 {
		raw, mErr := json.Marshal(req.Style)
		if mErr != nil || len(raw) > 1024 {
			writeErr(w, http.StatusBadRequest, "style payload too large")
			return
		}
		styleStr = string(raw)
	}
	peerKey := fmt.Sprintf("%d:%s", req.ChannelType, peerTarget)
	if err := s.store.SetAIChatStyle(r.Context(), claims.UID, peerKey, styleStr); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminTestAI(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AIAPIURL              string `json:"ai_api_url"`
		AIAPIKey              string `json:"ai_api_key"`
		AIModel               string `json:"ai_model"`
		AIFallbackToTranslate *bool  `json:"ai_fallback_to_translate"`
		Sample                string `json:"sample"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req)

	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	reqURL := strings.TrimSpace(req.AIAPIURL)
	savedURL := strings.TrimSpace(settings.AIAPIURL)
	useFallback := models.EffectiveAIFallbackToTranslate(settings)
	if req.AIFallbackToTranslate != nil {
		useFallback = *req.AIFallbackToTranslate
	}

	apiURL := reqURL
	savedOriginURL := savedURL
	savedSecret := strings.TrimSpace(settings.AIAPIKey)
	savedModel := strings.TrimSpace(settings.AIModel)
	fallbackUsed := false
	if apiURL == "" {
		if savedURL != "" {
			apiURL = savedURL
		} else if useFallback && strings.TrimSpace(settings.TranslateAPIURL) != "" {
			apiURL = strings.TrimSpace(settings.TranslateAPIURL)
			savedOriginURL = apiURL
			savedSecret = strings.TrimSpace(settings.TranslateAPIKey)
			fallbackUsed = true
			if savedModel == "" {
				savedModel = strings.TrimSpace(settings.TranslateModel)
			}
		}
	}
	if apiURL == "" {
		writeErr(w, http.StatusBadRequest, "请先填写 AI 大模型 API 地址（或配置翻译模型并开启复用）")
		return
	}
	parsed, pErr := url.Parse(apiURL)
	if pErr != nil || parsed.Host == "" {
		writeErr(w, http.StatusBadRequest, "无效的 AI 接口地址")
		return
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		writeErr(w, http.StatusBadRequest, "AI 接口地址仅支持 http:// 或 https://")
		return
	}
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(parsed.Hostname()) {
		writeErr(w, http.StatusBadRequest, "禁止访问内网或受限地址")
		return
	}

	// P1-API-3 same-origin stored-key rule: NEVER autofill stored AIAPIKey when testing a different custom origin!
	apiKey := strings.TrimSpace(req.AIAPIKey)
	if apiKey == "" || strings.Contains(apiKey, "***") {
		if reqURL == "" || (savedOriginURL != "" && sameURLOrigin(reqURL, savedOriginURL)) {
			apiKey = savedSecret
		} else {
			apiKey = ""
		}
	}
	model := strings.TrimSpace(req.AIModel)
	if model == "" {
		model = savedModel
	}
	sample := strings.TrimSpace(req.Sample)
	if sample == "" {
		sample = "Reply with OK in one word."
	}
	start := time.Now()
	reply, callErr := s.CallOpenAICompatible(r.Context(), apiURL, apiKey, model, "You are a connectivity test responder. Reply concisely.", sample)
	latencyMS := time.Since(start).Milliseconds()
	if callErr != nil {
		if errors.Is(callErr, ErrAISSRFBlocked) {
			writeErr(w, http.StatusBadRequest, "禁止访问内网或受限地址")
			return
		}
		detail := redactSecretFromError(callErr, apiKey)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            false,
			"latency_ms":    latencyMS,
			"detail":        detail,
			"fallback_used": fallbackUsed,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"latency_ms":    latencyMS,
		"reply":         reply,
		"model":         model,
		"detail":        "ok",
		"fallback_used": fallbackUsed,
	})
}
