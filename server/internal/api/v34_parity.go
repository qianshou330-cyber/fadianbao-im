package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

var rxGroupUsername = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{4,31}$`)

func (s *Server) mountPublicV34Routes(r chi.Router) {
	r.Get("/api/v1/push/vapid-key", s.handleGetVAPIDPublicKey)
}

func (s *Server) mountV34Routes(pr chi.Router) {
	// 1. Server-side Full-Text & Shared Media Search
	pr.Get("/api/v1/messages/search", s.handleSearchMessagesV34)

	// 2. User Privacy, Global Privacy, Notifications, Default TTL, Default Reaction, Birthday, Password, Wallpapers & Contact Photos
	pr.Get("/api/v1/account/privacy", s.handleGetPrivacySettings)
	pr.Put("/api/v1/account/privacy", s.handleSetPrivacyRule)
	pr.Get("/api/v1/account/global-privacy", s.handleGetGlobalPrivacy)
	pr.Patch("/api/v1/account/global-privacy", s.handleSetGlobalPrivacy)
	pr.Get("/api/v1/account/notifications", s.handleGetNotificationSettings)
	pr.Patch("/api/v1/account/notifications", s.handleSetNotificationSettings)
	pr.Get("/api/v1/account/default-ttl", s.handleGetDefaultHistoryTTL)
	pr.Put("/api/v1/account/default-ttl", s.handleSetDefaultHistoryTTL)
	pr.Get("/api/v1/account/default-reaction", s.handleGetDefaultReaction)
	pr.Put("/api/v1/account/default-reaction", s.handleSetDefaultReaction)
	pr.Put("/api/v1/account/birthday", s.handleSetBirthday)
	pr.Post("/api/v1/account/password", s.handleChangeOwnPassword)
	pr.Get("/api/v1/account/wallpapers", s.handleListWallpapers)
	pr.Post("/api/v1/account/wallpapers", s.handleAddWallpaper)
	pr.Get("/api/v1/contacts/custom-photos", s.handleListContactCustomPhotos)
	pr.Post("/api/v1/contacts/{uid}/photo", s.handleSetContactCustomPhoto)

	// 3. Group Governance Complete Parity (Public @username, Pre-History, Reactions, Discussion, Dissolve, Wipe Member)
	pr.Get("/api/v1/groups/check-username", s.handleCheckGroupUsername)
	pr.Get("/api/v1/groups/resolve/{username}", s.handleResolveGroupUsername)
	pr.Get("/api/v1/groups/{groupID}", s.handleGetGroup)
	pr.Patch("/api/v1/groups/{groupID}/username", s.handleSetGroupUsername)
	pr.Patch("/api/v1/groups/{groupID}/v34-settings", s.handleUpdateGroupV34Settings)
	pr.Delete("/api/v1/groups/{groupID}", s.handleOwnerDeleteGroup)
	pr.Delete("/api/v1/groups/{groupID}/members/{uid}/messages", s.handleDeleteParticipantHistory)

	// 4. Message Reaction User Details, Real Views & Saved Messages Tags/Dialogs
	pr.Get("/api/v1/messages/{messageID}/reactions", s.handleListMessageReactionDetails)
	pr.Delete("/api/v1/messages/{messageID}/reactions/{uid}", s.handleDeleteParticipantReaction)
	pr.Post("/api/v1/messages/views", s.handleFetchAndIncrementMessageViews)
	pr.Get("/api/v1/saved/tags", s.handleListSavedReactionTags)
	pr.Put("/api/v1/saved/tags", s.handleUpsertSavedReactionTag)
	pr.Get("/api/v1/saved/dialogs", s.handleListSavedDialogs)

	// 5. Collaborative Todo Lists (Checklists)
	pr.Post("/api/v1/todos", s.handleCreateTodoList)
	pr.Get("/api/v1/todos/{messageID}", s.handleGetTodoList)
	pr.Patch("/api/v1/todos/{messageID}", s.handleUpdateTodoList)
	pr.Post("/api/v1/todos/{messageID}/toggle", s.handleToggleTodoItem)

	// 6. Shareable Chat Folder Invites
	pr.Get("/api/v1/chatlists/invites", s.handleListChatlistInvites)
	pr.Post("/api/v1/chatlists/invites", s.handleCreateChatlistInvite)
	pr.Get("/api/v1/chatlists/invites/{slug}", s.handleCheckChatlistInvite)
	pr.Post("/api/v1/chatlists/invites/{slug}/join", s.handleJoinChatlistInvite)
	pr.Delete("/api/v1/chatlists/invites/{slug}", s.handleDeleteChatlistInvite)

	// 7. Channel/Group Real Analytics Statistics (LovelyChart)
	pr.Get("/api/v1/groups/{groupID}/statistics", s.handleGetChannelStatistics)
	pr.Get("/api/v1/messages/{messageID}/statistics", s.handleGetMessageStatistics)

	// 8. Offline Web Push Subscriptions
	pr.Post("/api/v1/push/subscribe", s.handleSubscribeWebPush)
	pr.Delete("/api/v1/push/subscribe", s.handleUnsubscribeWebPush)

	// 9. Stories & Multi-Person Group Voice/Video Calls
	s.mountV34StoriesAndCallsRoutes(pr)
}

// ==================== 1. Server-Side Full-Text & Shared Media Search ====================

func (s *Server) handleSearchMessagesV34(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	targetID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	if targetID == "" && !s.requireFeature(w, r, "allow_global_search") {
		return
	}
	ctRaw, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	mediaFilter := strings.TrimSpace(r.URL.Query().Get("media_filter"))
	fromUID := strings.TrimSpace(r.URL.Query().Get("from_uid"))
	beforeID := strings.TrimSpace(r.URL.Query().Get("before_id"))
	anchorID := strings.TrimSpace(r.URL.Query().Get("anchor_id"))
	direction := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("direction")))
	if anchorID == "" && beforeID != "" {
		anchorID = beforeID
	}
	if direction != "before" && direction != "after" && direction != "around" {
		direction = ""
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 40
	}

	filter := models.MessageSearchFilter{
		UserUID:     claims.UID,
		Query:       q,
		MediaFilter: mediaFilter,
		FromUID:     fromUID,
		BeforeID:    beforeID,
		AnchorID:    anchorID,
		Direction:   direction,
		Limit:       limit,
	}

	if v := strings.TrimSpace(r.URL.Query().Get("min_date")); v != "" {
		if sec, err := strconv.ParseInt(v, 10, 64); err == nil && sec > 0 {
			t := time.Unix(sec, 0).UTC()
			filter.MinDate = &t
		}
	}
	if v := strings.TrimSpace(r.URL.Query().Get("max_date")); v != "" {
		if sec, err := strconv.ParseInt(v, 10, 64); err == nil && sec > 0 {
			t := time.Unix(sec, 0).UTC()
			filter.MaxDate = &t
		}
	}

	if targetID != "" {
		chType := uint8(models.ChannelTypePerson)
		if ctRaw == models.ChannelTypeGroup {
			chType = models.ChannelTypeGroup
			if !s.isUserInGroup(r.Context(), targetID, claims.UID) && !models.IsAdminRole(claims.Role) {
				writeErr(w, http.StatusForbidden, "您不在该群组中，无权检索历史消息")
				return
			}
		}
		filter.ChannelKey = auditChannelKey(claims.UID, targetID, chType)
		filter.ChannelType = chType
	} else {
		// Global search restricted strictly to channels this user participates in
		allowed := make(map[string]struct{})
		// Saved messages
		allowed[fmt.Sprintf("%d:%s", models.ChannelTypePerson, auditChannelKey(claims.UID, claims.UID, models.ChannelTypePerson))] = struct{}{}
		for _, fUID := range s.userFriendUIDs(r.Context(), claims.UID) {
			allowed[fmt.Sprintf("%d:%s", models.ChannelTypePerson, auditChannelKey(claims.UID, fUID, models.ChannelTypePerson))] = struct{}{}
		}
		if gids, err := s.store.ListGroupIDsForUser(r.Context(), claims.UID); err == nil {
			for _, gid := range gids {
				allowed[fmt.Sprintf("%d:%s", models.ChannelTypeGroup, gid)] = struct{}{}
			}
		}
		filter.AllowedKeys = allowed
	}

	msgs, total, err := s.store.SearchMessagesV34(r.Context(), filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msgs == nil {
		msgs = []models.AuditMessage{}
	}
	settings, _ := s.store.GetSettings(r.Context())
	msgs = applyAntiRecallToMessages(msgs, settings, claims.Role)
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	// Collect referenced senders (P1-SRV-1: strictly sanitize phone/presence/CRM fields for viewer!)
	viewer, _ := s.store.GetUserByUID(r.Context(), claims.UID)
	if viewer == nil {
		viewer = &models.User{UID: claims.UID, Role: claims.Role}
	}
	userMap := make(map[string]models.User)
	for _, m := range msgs {
		if m.FromUID != "" {
			if _, ok := userMap[m.FromUID]; !ok {
				if u, err := s.store.GetUserByUID(r.Context(), m.FromUID); err == nil && u != nil {
					cp := *u
					s.sanitizeUserForViewer(r.Context(), viewer, &cp)
					userMap[m.FromUID] = cp
				}
			}
		}
	}
	users := make([]models.User, 0, len(userMap))
	for _, u := range userMap {
		users = append(users, u)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":    msgs,
		"total_count": total,
		"users":       users,
	})
}

// ==================== 2. Privacy, Notifications, Default TTL, Password, Wallpapers ====================

var defaultPrivacyKeys = []string{
	"phoneNumber", "addedByPhone", "lastSeen", "profilePhoto", "forwards",
	"chatInvite", "phoneCall", "voiceMessages", "bio", "birthday",
}

func normalizePrivacyKeyAlias(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "addByPhone" {
		return "addedByPhone"
	}
	return k
}

func fillPrivacyRulesWithAliases(rules map[string]models.PrivacyRule) map[string]models.PrivacyRule {
	if rules == nil {
		rules = make(map[string]models.PrivacyRule)
	}
	// Migrate legacy "addByPhone" into canonical "addedByPhone" if canonical not present
	if legacy, hasLegacy := rules["addByPhone"]; hasLegacy {
		if _, hasCanon := rules["addedByPhone"]; !hasCanon {
			rules["addedByPhone"] = legacy
		}
	}
	for _, k := range defaultPrivacyKeys {
		if _, ok := rules[k]; !ok {
			rules[k] = models.PrivacyRule{Visibility: "everybody"}
		}
	}
	// Mirror canonical "addedByPhone" back to legacy "addByPhone" so older Web/clients read consistent state.
	rules["addByPhone"] = rules["addedByPhone"]
	return rules
}

func (s *Server) handleGetPrivacySettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	rules, err := s.store.GetUserPrivacySettings(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rules = fillPrivacyRulesWithAliases(rules)
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

func (s *Server) handleSetPrivacyRule(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Key          string   `json:"key"`
		Visibility   string   `json:"visibility"`
		AllowUserIDs []string `json:"allow_user_ids"`
		BlockUserIDs []string `json:"block_user_ids"`
		AllowChatIDs []string `json:"allow_chat_ids"`
		BlockChatIDs []string `json:"block_chat_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Key) == "" {
		writeErr(w, http.StatusBadRequest, "key is required")
		return
	}
	vis := strings.TrimSpace(req.Visibility)
	if vis != "everybody" && vis != "contacts" && vis != "nobody" {
		vis = "everybody"
	}
	rule := models.PrivacyRule{
		Visibility:   vis,
		AllowUserIDs: req.AllowUserIDs,
		BlockUserIDs: req.BlockUserIDs,
		AllowChatIDs: req.AllowChatIDs,
		BlockChatIDs: req.BlockChatIDs,
	}
	canonKey := normalizePrivacyKeyAlias(req.Key)
	if err := s.store.SetUserPrivacyRule(r.Context(), claims.UID, canonKey, rule); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyPrivacyUpdated(claims.UID)
	s.pushUserSyncEvent(claims.UID, "privacy.updated", map[string]any{"key": canonKey, "rule": rule})
	writeJSON(w, http.StatusOK, map[string]any{"key": canonKey, "rule": rule})
}

func (s *Server) handleGetGlobalPrivacy(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	g, err := s.store.GetUserGlobalPrivacy(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"global_privacy": g})
}

func (s *Server) handleSetGlobalPrivacy(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req models.GlobalPrivacySettings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetUserGlobalPrivacy(r.Context(), claims.UID, req); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"global_privacy": req})
}

func (s *Server) handleGetNotificationSettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	n, err := s.store.GetUserNotificationSettings(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": n})
}

func (s *Server) handleSetNotificationSettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	cur, _ := s.store.GetUserNotificationSettings(r.Context(), claims.UID)
	var req struct {
		Scope        string `json:"scope"` // private | group | channels
		ShowPreviews *bool  `json:"show_previews"`
		Silent       *bool  `json:"silent"`
		MuteUntil    *int   `json:"mute_until"`
		Full         *models.NotificationSettings `json:"notifications"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Full != nil {
		cur = *req.Full
	} else {
		apply := func(sc *models.NotificationScopeSetting) {
			if req.ShowPreviews != nil {
				sc.ShowPreviews = *req.ShowPreviews
			}
			if req.Silent != nil {
				sc.Silent = *req.Silent
			}
			if req.MuteUntil != nil {
				sc.MuteUntil = *req.MuteUntil
			}
		}
		switch strings.ToLower(strings.TrimSpace(req.Scope)) {
		case "private":
			apply(&cur.Private)
		case "group":
			apply(&cur.Group)
		case "channels":
			apply(&cur.Channels)
		}
	}
	if err := s.store.SetUserNotificationSettings(r.Context(), claims.UID, cur); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.pushUserSyncEvent(claims.UID, "notifications.updated", map[string]any{"scope": req.Scope, "notifications": cur})
	writeJSON(w, http.StatusOK, map[string]any{"notifications": cur})
}

func (s *Server) handleGetDefaultHistoryTTL(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	sec, _ := s.store.GetUserDefaultHistoryTTL(r.Context(), claims.UID)
	writeJSON(w, http.StatusOK, map[string]any{"period": sec})
}

func (s *Server) handleSetDefaultHistoryTTL(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_auto_delete") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Period int `json:"period"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetUserDefaultHistoryTTL(r.Context(), claims.UID, req.Period); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"period": req.Period})
}

func (s *Server) handleGetDefaultReaction(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	em, _ := s.store.GetUserDefaultReaction(r.Context(), claims.UID)
	writeJSON(w, http.StatusOK, map[string]any{"emoji": em})
}

func (s *Server) handleSetDefaultReaction(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Emoji string `json:"emoji"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetUserDefaultReaction(r.Context(), claims.UID, strings.TrimSpace(req.Emoji)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"emoji": req.Emoji})
}

func (s *Server) handleSetBirthday(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_change_profile") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Birthday string `json:"birthday"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	bday := strings.TrimSpace(req.Birthday)
	if err := s.store.SetUserBirthday(r.Context(), claims.UID, bday); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyAuthCacheInvalidateUser(claims.UID)
	s.pushUserSyncEvent(claims.UID, "profile.updated", map[string]any{"uid": claims.UID, "birthday": bday})
	writeJSON(w, http.StatusOK, map[string]any{"birthday": bday})
}

// handleChangeOwnPassword verifies current login password and updates password hash (NO 2nd login step!).
func (s *Server) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		OldPassword     string `json:"old_password"`
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	curPW := req.CurrentPassword
	if curPW == "" {
		curPW = req.OldPassword
	}
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(curPW)); err != nil {
		writeErr(w, http.StatusUnauthorized, "当前登录密码不正确")
		return
	}
	// If new_password is empty, act as check-only validation
	if strings.TrimSpace(req.NewPassword) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"verified": true})
		return
	}
	// P0-6 + R25-SRV-09: Fail-closed — require non-empty confirmed session (reject empty/missing/unconfirmed SessionID).
	if _, code, errMsg := s.requireConfirmedActiveSession(r.Context(), claims, "未确认的新设备无权修改登录密码，请先在已确认的旧设备上确认此设备"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if len(req.NewPassword) < 6 {
		writeErr(w, http.StatusBadRequest, "新密码长度至少需要 6 位")
		return
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "密码加密失败")
		return
	}
	if err := s.store.UpdateUserPasswordHash(r.Context(), claims.UID, string(newHash)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Module 3: Atomically revoke and kick all OTHER Web + MTProto sessions on password change!
	_ = s.store.RevokeOtherSessions(r.Context(), claims.UID, claims.SessionID)
	s.notifyAuthCacheInvalidateUser(claims.UID)
	if s.hub != nil {
		s.hub.KickOtherSessions(claims.UID, claims.SessionID, "password_changed")
	}
	keepPermID, _ := parseMTProtoPermKeyFromSessionID(claims.SessionID)
	_ = s.store.DeleteOtherMTProtoKeysByUser(r.Context(), claims.UID, keepPermID)
	_, _ = s.SendServiceNotification(
		r.Context(),
		claims.UID,
		"登录密码已修改",
		"您的发电报账号登录密码已成功修改，其他设备会话已自动下线。\n连接方式：安全加密连接\n\n如非本人操作，请立即联系管理员或重新修改密码并下线异常设备。",
		false,
	)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListWallpapers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if !s.checkFeature(r.Context(), claims, "allow_chat_themes") {
		writeJSON(w, http.StatusOK, map[string]any{"wallpapers": []models.UserWallpaper{}})
		return
	}
	list, err := s.store.ListUserWallpapers(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range list {
		list[i].URL = s.SignMediaURLIfLocal(list[i].URL)
	}
	writeJSON(w, http.StatusOK, map[string]any{"wallpapers": list})
}

func (s *Server) handleAddWallpaper(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_chat_themes") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Slug   string `json:"slug"`
		URL    string `json:"url"`
		IsDark bool   `json:"is_dark"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
		writeErr(w, http.StatusBadRequest, "url is required")
		return
	}
	if _, code, msg := s.authorizeMediaRef(r.Context(), claims, "", req.URL); code != 0 {
		writeErr(w, code, msg)
		return
	}
	wp := &models.UserWallpaper{
		UserUID: claims.UID,
		Slug:    strings.TrimSpace(req.Slug),
		URL:     strings.TrimSpace(req.URL),
		IsDark:  req.IsDark,
	}
	if wp.Slug == "" {
		wp.Slug = "custom_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	if err := s.store.AddUserWallpaper(r.Context(), wp); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	wp.URL = s.SignMediaURLIfLocal(wp.URL)
	writeJSON(w, http.StatusCreated, map[string]any{"wallpaper": wp})
}

func (s *Server) handleListContactCustomPhotos(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	m, err := s.store.ListContactCustomPhotos(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = s.SignMediaURLIfLocal(v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"photos": out})
}

func (s *Server) handleSetContactCustomPhoto(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peerUID := chi.URLParam(r, "uid")
	var req struct {
		PhotoURL string `json:"photo_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	photoURL := strings.TrimSpace(req.PhotoURL)
	if photoURL != "" {
		if _, code, msg := s.authorizeMediaRef(r.Context(), claims, "", photoURL); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	if err := s.store.SetContactCustomPhoto(r.Context(), claims.UID, peerUID, photoURL); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer_uid": peerUID, "photo_url": s.SignMediaURLIfLocal(photoURL)})
}

// ==================== 3. Group Public @Username, Settings, Dissolve & Wipe Member ====================

func (s *Server) handleCheckGroupUsername(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("username")), "@")
	exclude := strings.TrimSpace(r.URL.Query().Get("group_id"))
	if !models.IsValidUsername(username) {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"reason":    "USERNAME_INVALID",
			"message":   "用户名需为 5-32 位字母开头，可含字母、数字或下划线",
		})
		return
	}
	ok, err := s.store.IsGroupUsernameAvailable(r.Context(), username, exclude)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"available": ok}
	if !ok {
		resp["reason"] = "USERNAME_OCCUPIED"
		resp["message"] = "该公开链接已被占用"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResolveGroupUsername(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_global_search") {
		return
	}
	claims := getClaims(r.Context())
	username := strings.TrimPrefix(strings.TrimSpace(chi.URLParam(r, "username")), "@")
	g, err := s.store.GetGroupByPublicUsername(r.Context(), username)
	if err != nil || g == nil {
		if r.URL.Query().Get("strict") == "1" {
			writeErr(w, http.StatusNotFound, "未找到该公开群组或频道")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"group": nil, "found": false})
		return
	}
	s.hydrateGroupMedia(g)
	gCopy := s.sanitizeGroupForViewer(r.Context(), claims, g)
	writeJSON(w, http.StatusOK, map[string]any{"group": gCopy, "found": true})
}

// handleGetGroup serves GET /api/v1/groups/{groupID} returning hydrated group metadata and
// caller-scoped viewer rights (my_role, my_admin_rights, my_is_muted, my_banned_rights).
func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := strings.TrimSpace(chi.URLParam(r, "groupID"))
	if gid == "" {
		writeErr(w, http.StatusBadRequest, "groupID required")
		return
	}
	grp, err := s.store.GetGroup(r.Context(), gid)
	if err != nil || grp == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	isSysAdmin := claims != nil && models.IsAdminRole(claims.Role)
	isMember := claims != nil && s.store.IsGroupMember(r.Context(), gid, claims.UID)
	isPublic := strings.TrimSpace(grp.PublicUsername) != ""
	if !isSysAdmin && !isMember && !isPublic {
		writeErr(w, http.StatusForbidden, "无权访问该私密群组")
		return
	}
	gCopy := s.sanitizeGroupForViewer(r.Context(), claims, grp)
	s.hydrateGroupMedia(gCopy)
	if claims != nil {
		s.attachGroupViewerRights(r.Context(), gCopy, claims.UID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"group": gCopy})
}

func (s *Server) handleSetGroupUsername(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "change_info", "仅群主或拥有修改群信息权限的管理员可修改公开群链接") {
		return
	}
	var req struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	clean := strings.TrimPrefix(strings.TrimSpace(req.Username), "@")
	if clean != "" {
		if !rxGroupUsername.MatchString(clean) {
			writeErr(w, http.StatusBadRequest, "用户名需为 4-32 位字母/数字/下划线且以字母开头")
			return
		}
		avail, _ := s.store.IsGroupUsernameAvailable(r.Context(), clean, gid)
		if !avail {
			writeErr(w, http.StatusConflict, "该公开群链接已被占用")
			return
		}
	}
	g, err := s.store.SetGroupPublicUsername(r.Context(), gid, clean)
	if err != nil {
		writeErr(w, http.StatusConflict, "更新公开群链接失败")
		return
	}
	gCopy := s.sanitizeGroupForViewer(r.Context(), claims, g)
	s.hydrateGroupMedia(gCopy)
	writeJSON(w, http.StatusOK, map[string]any{"group": gCopy})
}

func (s *Server) handleUpdateGroupV34Settings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "change_info", "仅群主或拥有修改群信息权限的管理员可修改群设置") {
		return
	}
	bGrp, bErr := s.store.GetGroup(r.Context(), gid)
	if bErr != nil || bGrp == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	var req struct {
		PreHistoryHidden        *bool   `json:"pre_history_hidden"`
		EnabledReactionsJSON    *string `json:"enabled_reactions_json"`
		LinkedDiscussionGroupID *string `json:"linked_discussion_group_id"`
		JoinToSend              *bool   `json:"join_to_send"`
		ViewForumAsMessages     *bool   `json:"view_forum_as_messages"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	var targetDiscID string
	prevLinkedID := strings.TrimSpace(bGrp.LinkedDiscussionGroupID)
	prevDiscOwner := ""
	hasLinkUpdate := req.LinkedDiscussionGroupID != nil
	if hasLinkUpdate {
		targetDiscID = strings.TrimSpace(*req.LinkedDiscussionGroupID)
		req.LinkedDiscussionGroupID = &targetDiscID
		if targetDiscID != "" {
			if !s.requireFeature(w, r, "allow_channel_comments") {
				return
			}
			if bGrp.Kind != models.GroupKindChannel {
				writeErr(w, http.StatusBadRequest, "仅广播频道可关联讨论群组")
				return
			}
			if targetDiscID == gid {
				writeErr(w, http.StatusBadRequest, "不能将频道关联为自身的讨论组")
				return
			}
			discGrp, dErr := s.store.GetGroup(r.Context(), targetDiscID)
			if dErr != nil || discGrp == nil {
				writeErr(w, http.StatusNotFound, "目标讨论群组不存在")
				return
			}
			if discGrp.Kind == models.GroupKindChannel {
				writeErr(w, http.StatusBadRequest, "讨论组必须是普通群组或超级群组，不能是广播频道")
				return
			}
			if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), targetDiscID, claims.UID) {
				writeErr(w, http.StatusForbidden, "您已被目标讨论群组封禁")
				return
			}
			if !s.requireGroupAdminRight(w, r, targetDiscID, "change_info", "您没有目标讨论群组的管理权限（需具备修改群信息权限）") {
				return
			}
			prevDiscOwner = strings.TrimSpace(discGrp.LinkedDiscussionGroupID)
		}
	}

	g, err := s.store.UpdateGroupV34Settings(r.Context(), gid, req.PreHistoryHidden, req.EnabledReactionsJSON, req.LinkedDiscussionGroupID, req.JoinToSend, req.ViewForumAsMessages)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if hasLinkUpdate {
		emptyStr := ""
		if targetDiscID != "" {
			updatedDisc, dUpdErr := s.store.UpdateGroupV34Settings(r.Context(), targetDiscID, nil, nil, &gid, nil, nil)
			if dUpdErr != nil {
				// Revert gid's LinkedDiscussionGroupID back to prevLinkedID so no half-linked unidirectional state remains.
				revertID := prevLinkedID
				if revGrp, revErr := s.store.UpdateGroupV34Settings(r.Context(), gid, nil, nil, &revertID, nil, nil); revErr == nil && revGrp != nil {
					s.broadcastGroupUpdated(r.Context(), revGrp)
				}
				writeErr(w, http.StatusInternalServerError, dUpdErr.Error())
				return
			}
			if updatedDisc != nil {
				s.broadcastGroupUpdated(r.Context(), updatedDisc)
			}
			// Clean up stale bidirectional peers now that both sides of the new link succeeded.
			if prevLinkedID != "" && prevLinkedID != targetDiscID {
				if pg, pErr := s.store.GetGroup(r.Context(), prevLinkedID); pErr == nil && pg != nil && strings.TrimSpace(pg.LinkedDiscussionGroupID) == gid {
					if upPrev, uErr := s.store.UpdateGroupV34Settings(r.Context(), prevLinkedID, nil, nil, &emptyStr, nil, nil); uErr == nil && upPrev != nil {
						s.broadcastGroupUpdated(r.Context(), upPrev)
					}
				}
			}
			if prevDiscOwner != "" && prevDiscOwner != gid {
				if pb, pErr := s.store.GetGroup(r.Context(), prevDiscOwner); pErr == nil && pb != nil && strings.TrimSpace(pb.LinkedDiscussionGroupID) == targetDiscID {
					if upPrev, uErr := s.store.UpdateGroupV34Settings(r.Context(), prevDiscOwner, nil, nil, &emptyStr, nil, nil); uErr == nil && upPrev != nil {
						s.broadcastGroupUpdated(r.Context(), upPrev)
					}
				}
			}
		} else if prevLinkedID != "" && prevLinkedID != gid {
			if pg, pErr := s.store.GetGroup(r.Context(), prevLinkedID); pErr == nil && pg != nil && strings.TrimSpace(pg.LinkedDiscussionGroupID) == gid {
				if upPrev, uErr := s.store.UpdateGroupV34Settings(r.Context(), prevLinkedID, nil, nil, &emptyStr, nil, nil); uErr == nil && upPrev != nil {
					s.broadcastGroupUpdated(r.Context(), upPrev)
				}
			}
		}
	}
	s.broadcastGroupUpdated(r.Context(), g)
	gCopy := s.sanitizeGroupForViewer(r.Context(), claims, g)
	s.hydrateGroupMedia(gCopy)
	writeJSON(w, http.StatusOK, map[string]any{"group": gCopy})
}

func (s *Server) handleOwnerDeleteGroup(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主可解散该群组")
		return
	}
	memberUIDs := s.groupMemberUIDs(r.Context(), gid)
	if err := s.store.DeleteGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.hub != nil {
		if len(memberUIDs) > 0 {
			delPayload, _ := json.Marshal(map[string]any{
				"group_id":   gid,
				"deleted":    true,
				"deleted_by": claims.UID,
			})
			s.hub.PushToUIDs(memberUIDs, wshub.Event{
				Type:        "group.deleted",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     claims.UID,
				Payload:     delPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		s.hub.RemoveGroup(gid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "group_id": gid})
}

func (s *Server) handleDeleteParticipantHistory(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	targetUID := chi.URLParam(r, "uid")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil || g == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	isOwner := g.IsActiveOwner(claims.UID)
	if !isOwner && !isSysAdmin {
		if !s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) {
			writeErr(w, http.StatusForbidden, "仅群管理员可清除成员发言")
			return
		}
		if actorInfo, _ := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); actorInfo != nil && len(actorInfo.AdminRights) > 0 && !actorInfo.AdminRights["delete_messages"] {
			writeErr(w, http.StatusForbidden, "您没有清除成员发言（delete_messages）的权限")
			return
		}
	}
	if !isOwner && !isSysAdmin && targetUID != claims.UID {
		if g.IsActiveOwner(targetUID) {
			writeErr(w, http.StatusForbidden, "普通管理员无权清除群主发言")
			return
		}
		if targetInfo, _ := s.store.GetGroupMemberInfo(r.Context(), gid, targetUID); targetInfo != nil && (targetInfo.Role == "owner" || targetInfo.Role == "admin") {
			writeErr(w, http.StatusForbidden, "普通管理员无权清除其他管理员发言")
			return
		}
	}
	ids, err := s.store.DeleteParticipantMessages(r.Context(), gid, targetUID, claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, msgID := range ids {
		recallPayload, _ := json.Marshal(map[string]any{
			"type":              models.MsgTypeRecall,
			"target_message_id": msgID,
			"recalled_by":       claims.UID,
		})
		_ = s.hub.SendMessage(r.Context(), claims.UID, gid, models.ChannelTypeGroup, recallPayload)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted_count": len(ids), "message_ids": ids})
}

// ==================== 4. Reaction Peer Details, Real Views & Saved Tags ====================

func (s *Server) handleListMessageReactionDetails(w http.ResponseWriter, r *http.Request) {
	msgID := chi.URLParam(r, "messageID")
	if _, ok := s.requireMessageAccess(w, r, msgID); !ok {
		return
	}
	emoji := strings.TrimSpace(r.URL.Query().Get("emoji"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.store.ListMessageReactionDetails(r.Context(), msgID, emoji, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reactions": list, "count": len(list)})
}

func (s *Server) handleDeleteParticipantReaction(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_reactions") {
		return
	}
	claims := getClaims(r.Context())
	msgID := chi.URLParam(r, "messageID")
	targetUID := chi.URLParam(r, "uid")
	emoji := strings.TrimSpace(r.URL.Query().Get("emoji"))
	origMsg, ok := s.requireMessageAccess(w, r, msgID)
	if !ok {
		return
	}
	if !models.IsAdminRole(claims.Role) && origMsg.IsRecalled {
		writeErr(w, http.StatusForbidden, "已撤回的消息无法操作表情回应")
		return
	}
	if targetUID != claims.UID && !models.IsAdminRole(claims.Role) {
		if origMsg.ChannelType != models.ChannelTypeGroup || !s.hasGroupAdminRight(r.Context(), claims, origMsg.ChannelID, "delete_messages") {
			writeErr(w, http.StatusForbidden, "无权移除他人回应")
			return
		}
	}
	if err := s.store.RemoveUserMessageReaction(r.Context(), msgID, targetUID, emoji); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	reactions, _ := s.store.GetReactions(r.Context(), msgID)
	if s.messenger != nil {
		cmd, _ := json.Marshal(map[string]any{
			"type":              models.MsgTypeReaction,
			"target_msg_id":     msgID,
			"target_message_id": msgID,
			"emoji":             emoji,
			"reactions":         reactions,
			"operator_uid":      claims.UID,
			"removed_uid":       targetUID,
		})
		if origMsg.ChannelType == models.ChannelTypeGroup {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, origMsg.ChannelID, models.ChannelTypeGroup, cmd)
		} else if peer := personChannelPeerUID(origMsg.ChannelID, claims.UID); peer != "" {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, peer, models.ChannelTypePerson, cmd)
		} else if a, b, pOk := parsePersonChannelParticipants(origMsg.ChannelID); pOk {
			_ = s.messenger.SendMessage(r.Context(), a, b, models.ChannelTypePerson, cmd)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reactions": reactions})
}

func (s *Server) handleFetchAndIncrementMessageViews(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims != nil && !models.IsAdminRole(claims.Role) {
		if !allowSlidingWindowRate(&s.viewsRateMu, &s.viewsRateMap, claims.UID, 120, time.Minute) {
			writeErr(w, http.StatusTooManyRequests, "浏览量查询过于频繁，请稍后再试")
			return
		}
	}
	var req struct {
		MessageIDs []string `json:"message_ids"`
		Increment  bool     `json:"increment"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if len(req.MessageIDs) > 100 {
		req.MessageIDs = req.MessageIDs[:100]
	}
	views := make(map[string]int, len(req.MessageIDs))
	for _, rawID := range req.MessageIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		m, err := s.store.GetMessageByID(r.Context(), id)
		if err != nil || m == nil {
			continue
		}
		if !s.canAccessChannel(r.Context(), claims, m.ChannelID, m.ChannelType) {
			continue
		}
		if req.Increment && claims != nil && s.allowViewIncrement(claims.UID, id) {
			if cnt, incErr := s.store.IncrementMessageViews(r.Context(), id); incErr == nil {
				views[id] = maxIntAPI(cnt, 1)
				continue
			}
		}
		views[id] = maxIntAPI(m.ViewsCount, 1)
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": views})
}

func (s *Server) isUserInGroup(ctx context.Context, groupID, uid string) bool {
	gids, err := s.store.ListGroupIDsForUser(ctx, uid)
	if err != nil {
		return false
	}
	for _, g := range gids {
		if g == groupID {
			return true
		}
	}
	return false
}

func (s *Server) groupMemberUIDs(ctx context.Context, groupID string) []string {
	members, _, _, err := s.store.ListGroupMembersPaginated(ctx, groupID, "", "", 500)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(members))
	for _, m := range members {
		out = append(out, m.UID)
	}
	return out
}

func (s *Server) userFriendUIDs(ctx context.Context, uid string) []string {
	contacts, _, _, err := s.store.ListContactsPaginated(ctx, uid, "", "", 500)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(contacts))
	for _, c := range contacts {
		out = append(out, c.UID)
	}
	return out
}

func (s *Server) handleListSavedReactionTags(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_saved_messages") {
		return
	}
	claims := getClaims(r.Context())
	tags, err := s.store.ListSavedReactionTags(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

func (s *Server) handleUpsertSavedReactionTag(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_saved_messages") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Emoji string `json:"emoji"`
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Emoji) == "" {
		writeErr(w, http.StatusBadRequest, "emoji is required")
		return
	}
	if err := s.store.UpsertSavedReactionTag(r.Context(), claims.UID, strings.TrimSpace(req.Emoji), strings.TrimSpace(req.Title)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.pushUserSyncEvent(claims.UID, "saved_tags.updated", map[string]any{
		"emoji": strings.TrimSpace(req.Emoji),
		"title": strings.TrimSpace(req.Title),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListSavedDialogs(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_saved_messages") {
		return
	}
	claims := getClaims(r.Context())
	dialogs, err := s.buildGroupedSavedDialogs(r, claims)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dialogs": dialogs})
}

// ==================== 5. Collaborative Todo Lists ====================

func (s *Server) handleCreateTodoList(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_todo_lists") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID         string   `json:"channel_id"`
		ChannelType       uint8    `json:"channel_type"`
		Title             string   `json:"title"`
		Items             []string `json:"items"`
		OthersCanAppend   *bool    `json:"others_can_append"`
		OthersCanComplete *bool    `json:"others_can_complete"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil || strings.TrimSpace(req.ChannelID) == "" || strings.TrimSpace(req.Title) == "" || len(req.Items) == 0 {
		writeErr(w, http.StatusBadRequest, "channel_id, title and at least one item are required")
		return
	}
	if len(req.Items) > MaxTodoItems {
		writeValidationErr(w, "MESSAGE_TOO_LONG", fmt.Sprintf("待办清单条目超过上限（最多 %d 项）", MaxTodoItems))
		return
	}
	if code, msg := ValidateMessageLength(req.Title, false); code != "" {
		writeValidationErr(w, code, msg)
		return
	}
	if req.ChannelType != models.ChannelTypeGroup {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
		grp, gErr := s.store.GetGroup(r.Context(), req.ChannelID)
		if gErr != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, grp, models.MsgTypeTodoList, false, true); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
	} else {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持发送待办清单")
			return
		}
		if req.ChannelID != claims.UID && (s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID)) {
			writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法发送待办清单")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "当前暂不支持向非好友发送待办清单")
			return
		}
	}
	msgID := uuid.NewString()
	todoItems := make([]models.TodoItem, 0, len(req.Items))
	for i, txt := range req.Items {
		clean := strings.TrimSpace(txt)
		if clean == "" {
			continue
		}
		todoItems = append(todoItems, models.TodoItem{
			ItemID:    i + 1,
			Title:     clean,
			SortOrder: i,
		})
	}
	if len(todoItems) == 0 {
		writeErr(w, http.StatusBadRequest, "至少需要一项有效的待办内容")
		return
	}
	canAppend := true
	if req.OthersCanAppend != nil {
		canAppend = *req.OthersCanAppend
	}
	canComplete := true
	if req.OthersCanComplete != nil {
		canComplete = *req.OthersCanComplete
	}
	todo := &models.TodoList{
		MessageID:         msgID,
		ChannelID:         req.ChannelID,
		ChannelType:       req.ChannelType,
		CreatorUID:        claims.UID,
		Title:             strings.TrimSpace(req.Title),
		OthersCanAppend:   canAppend,
		OthersCanComplete: canComplete,
		Items:             todoItems,
	}
	if err := s.store.CreateTodoList(r.Context(), todo); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	u, _ := s.store.GetUserByUID(r.Context(), claims.UID)
	fromName := claims.Username
	if u != nil && u.Nickname != "" {
		fromName = u.Nickname
	}
	payloadMap := map[string]any{
		"type":       models.MsgTypeTodoList,
		"message_id": msgID,
		"from_uid":   claims.UID,
		"from_name":  fromName,
		"text":       "📋 " + todo.Title,
		"todo":       todo,
		"sent_at":    time.Now().UTC().Format(time.RFC3339),
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	channelKey := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	var expiresAt *time.Time
	if ttl := s.resolveEffectiveAutoDeleteTTL(r.Context(), claims.UID, req.ChannelID, req.ChannelType, 0); ttl > 0 {
		exp := time.Now().UTC().Add(time.Duration(ttl) * time.Second)
		expiresAt = &exp
	}
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   channelKey,
		ChannelType: req.ChannelType,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypeTodoList,
		PayloadJSON: string(payloadBytes),
		ExpiresAt:   expiresAt,
	}
	_ = s.store.SaveAuditMessage(r.Context(), audit)
	if audit.TGMsgID > 0 {
		payloadMap["tg_msg_id"] = audit.TGMsgID
		if upd, mErr := json.Marshal(payloadMap); mErr == nil {
			payloadBytes = upd
		}
	}
	_ = s.hub.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, payloadBytes)
	s.clearUserDraftOnSend(r.Context(), claims.UID, req.ChannelID, req.ChannelType)
	writeJSON(w, http.StatusCreated, map[string]any{"todo": todo, "message_id": msgID})
}

func (s *Server) handleGetTodoList(w http.ResponseWriter, r *http.Request) {
	msgID := chi.URLParam(r, "messageID")
	if _, ok := s.requireMessageAccess(w, r, msgID); !ok {
		return
	}
	t, err := s.store.GetTodoList(r.Context(), msgID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "待办清单不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"todo": t})
}

func (s *Server) broadcastTodoUpdated(ctx context.Context, actorUID string, t *models.TodoList) {
	chanID := t.ChannelID
	chanType := t.ChannelType
	var msgAuditChannelID string
	// Update stored message payload JSON so history fetches also get latest todo state
	if msg, err := s.store.GetMessageByID(ctx, t.MessageID); err == nil && msg != nil {
		msgAuditChannelID = msg.ChannelID
		if msg.ChannelType > 0 {
			chanType = msg.ChannelType
		}
		var pm map[string]any
		if json.Unmarshal([]byte(msg.PayloadJSON), &pm) == nil && pm != nil {
			pm["todo"] = t
			pm["text"] = "📋 " + t.Title
			if updated, err := json.Marshal(pm); err == nil {
				_ = s.store.MarkMessageEdited(ctx, t.MessageID, string(updated), msg.EditHistoryJSON)
			}
		}
	}
	if msgAuditChannelID != "" {
		chanID = msgAuditChannelID
	} else if chanType != models.ChannelTypeGroup && chanID != "" && !strings.HasPrefix(chanID, "p:") {
		chanID = auditChannelKey(actorUID, chanID, models.ChannelTypePerson)
	}
	evBytes, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeTodoUpdate,
		"message_id": t.MessageID,
		"todo":       t,
	})
	ev := wshub.Event{
		Type:        "todo.updated",
		ChannelID:   chanID,
		ChannelType: chanType,
		FromUID:     actorUID,
		Payload:     evBytes,
		Timestamp:   time.Now().UnixMilli(),
	}
	if chanType == models.ChannelTypeGroup {
		if uids := s.groupMemberUIDs(ctx, chanID); len(uids) > 0 {
			s.hub.PushToUIDs(uids, ev)
			return
		}
	}
	targets := []string{actorUID, t.CreatorUID}
	if strings.HasPrefix(chanID, "p:") {
		parts := strings.Split(chanID, ":")
		if len(parts) == 3 {
			targets = append(targets, parts[1], parts[2])
		}
	} else if t.ChannelID != "" {
		targets = append(targets, t.ChannelID)
	}
	s.hub.PushToUIDs(dedupStrings(targets), ev)
}

func (s *Server) handleUpdateTodoList(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_todo_lists") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	msgID := chi.URLParam(r, "messageID")
	msg, ok := s.requireMessageAccess(w, r, msgID)
	if !ok {
		return
	}
	cur, err := s.store.GetTodoList(r.Context(), msgID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "待办清单不存在")
		return
	}
	isCreatorOrMgr := cur.CreatorUID == claims.UID ||
		(msg != nil && msg.FromUID == claims.UID) ||
		models.IsAdminRole(claims.Role) ||
		(cur.ChannelType == models.ChannelTypeGroup && s.store.IsGroupAdminOrOwner(r.Context(), cur.ChannelID, claims.UID))
	if !isCreatorOrMgr && !cur.OthersCanAppend {
		writeErr(w, http.StatusForbidden, "仅创建者可编辑该待办清单")
		return
	}
	var req struct {
		Title       string            `json:"title"`
		Items       []models.TodoItem `json:"items"`
		AppendItems []string          `json:"append_items"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	nextTitle := strings.TrimSpace(req.Title)
	var nextItems []models.TodoItem
	if !isCreatorOrMgr {
		// P0-SRV-3: Non-creator/non-group-admin may ONLY append new items when OthersCanAppend=true;
		// modifying title or rewriting/deleting existing items is strictly forbidden.
		if nextTitle != "" && nextTitle != strings.TrimSpace(cur.Title) {
			writeErr(w, http.StatusForbidden, "仅创建者可修改待办清单标题")
			return
		}
		if req.Items != nil {
			writeErr(w, http.StatusForbidden, "仅创建者可修改或删除已有待办项")
			return
		}
		if len(req.AppendItems) == 0 {
			writeErr(w, http.StatusBadRequest, "append_items is required")
			return
		}
		nextTitle = cur.Title
		nextItems = append([]models.TodoItem(nil), cur.Items...)
		maxID := 0
		for _, it := range nextItems {
			if it.ItemID > maxID {
				maxID = it.ItemID
			}
		}
		for _, title := range req.AppendItems {
			clean := strings.TrimSpace(title)
			if clean == "" {
				continue
			}
			maxID++
			nextItems = append(nextItems, models.TodoItem{
				ItemID:    maxID,
				Title:     clean,
				SortOrder: len(nextItems),
			})
		}
		if len(nextItems) > MaxTodoItems {
			writeValidationErr(w, "MESSAGE_TOO_LONG", fmt.Sprintf("待办清单条目超过上限（最多 %d 项）", MaxTodoItems))
			return
		}
	} else {
		if nextTitle == "" {
			nextTitle = cur.Title
		}
		nextItems = req.Items
		if nextItems == nil && len(req.AppendItems) > 0 {
			nextItems = append([]models.TodoItem(nil), cur.Items...)
			maxID := 0
			for _, it := range nextItems {
				if it.ItemID > maxID {
					maxID = it.ItemID
				}
			}
			for _, title := range req.AppendItems {
				clean := strings.TrimSpace(title)
				if clean == "" {
					continue
				}
				maxID++
				nextItems = append(nextItems, models.TodoItem{
					ItemID:    maxID,
					Title:     clean,
					SortOrder: len(nextItems),
				})
			}
		}
		if len(nextItems) > MaxTodoItems {
			writeValidationErr(w, "MESSAGE_TOO_LONG", fmt.Sprintf("待办清单条目超过上限（最多 %d 项）", MaxTodoItems))
			return
		}
	}
	updated, err := s.store.UpdateTodoList(r.Context(), msgID, nextTitle, nextItems)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastTodoUpdated(r.Context(), claims.UID, updated)
	writeJSON(w, http.StatusOK, map[string]any{"todo": updated})
}

func (s *Server) handleToggleTodoItem(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_todo_lists") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	msgID := chi.URLParam(r, "messageID")
	if _, ok := s.requireMessageAccess(w, r, msgID); !ok {
		return
	}
	cur, err := s.store.GetTodoList(r.Context(), msgID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "待办清单不存在")
		return
	}
	if cur.CreatorUID != claims.UID && !cur.OthersCanComplete && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅创建者可勾选该待办清单")
		return
	}
	var req struct {
		ItemID       int   `json:"item_id"`
		Completed    *bool `json:"completed"`
		CompletedIDs []int `json:"completed_ids"`
		Incompleted  []int `json:"incompleted_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	var updated *models.TodoList = cur
	if req.ItemID > 0 && req.Completed != nil {
		updated, err = s.store.ToggleTodoItem(r.Context(), msgID, req.ItemID, claims.UID, *req.Completed)
	} else {
		for _, id := range req.CompletedIDs {
			updated, err = s.store.ToggleTodoItem(r.Context(), msgID, id, claims.UID, true)
		}
		for _, id := range req.Incompleted {
			updated, err = s.store.ToggleTodoItem(r.Context(), msgID, id, claims.UID, false)
		}
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastTodoUpdated(r.Context(), claims.UID, updated)
	writeJSON(w, http.StatusOK, map[string]any{"todo": updated})
}

// ==================== 6. Shareable Chat Folder Invites ====================

const maxChatlistGroupMembers = 200000

func (s *Server) handleListChatlistInvites(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	list, err := s.store.ListChatlistInvites(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if fid := strings.TrimSpace(r.URL.Query().Get("folder_id")); fid != "" {
		mtfID := fmt.Sprintf("mtf:%s:%s", claims.UID, fid)
		legacyID := "mtfolder_" + fid
		filtered := make([]models.ChatlistInvite, 0, len(list))
		for _, inv := range list {
			if inv.FolderID == fid || inv.FolderID == mtfID || inv.FolderID == legacyID || strings.HasSuffix(inv.FolderID, ":"+fid) {
				filtered = append(filtered, inv)
			}
		}
		list = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": list})
}

func (s *Server) handleCreateChatlistInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_shared_folders") {
		return
	}
	if !s.requireFeature(w, r, "allow_group_invite_link") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		FolderID string   `json:"folder_id"`
		Title    string   `json:"title"`
		GroupIDs []string `json:"group_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Title) == "" || len(req.GroupIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "title and group_ids are required")
		return
	}
	isSiteAdmin := models.IsAdminRole(claims.Role)
	dedupedGIDs := make([]string, 0, len(req.GroupIDs))
	seen := make(map[string]struct{}, len(req.GroupIDs))
	for _, rawGID := range req.GroupIDs {
		gid := strings.TrimSpace(rawGID)
		if gid == "" {
			continue
		}
		if _, dup := seen[gid]; dup {
			continue
		}
		seen[gid] = struct{}{}
		if !s.requireGroupMember(w, r, gid) {
			return
		}
		grp, gErr := s.store.GetGroup(r.Context(), gid)
		if gErr != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		// P0-SRV-5: Align with MTProto exportChatlistInvite — private groups require owner/site-admin
		// or group admin with explicit invite_users right.
		if strings.TrimSpace(grp.PublicUsername) == "" && !isSiteAdmin && !grp.IsActiveOwner(claims.UID) {
			isMgr := s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID)
			if !isMgr {
				writeErr(w, http.StatusForbidden, "仅群主或具有邀请权限的管理员可分享私密群组")
				return
			}
			if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil && len(mi.AdminRights) > 0 && !mi.AdminRights["invite_users"] {
				writeErr(w, http.StatusForbidden, "您没有该私密群组的邀请成员权限")
				return
			}
		}
		dedupedGIDs = append(dedupedGIDs, gid)
	}
	if len(dedupedGIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "group_ids are required")
		return
	}
	inv := &models.ChatlistInvite{
		OwnerUID: claims.UID,
		FolderID: strings.TrimSpace(req.FolderID),
		Title:    strings.TrimSpace(req.Title),
		GroupIDs: dedupedGIDs,
	}
	if err := s.store.CreateChatlistInvite(r.Context(), inv); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleCheckChatlistInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_shared_folders") {
		return
	}
	slug := chi.URLParam(r, "slug")
	inv, err := s.store.GetChatlistInvite(r.Context(), slug)
	if err != nil {
		writeErr(w, http.StatusNotFound, "共享文件夹链接无效或已删除")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invite": inv})
}

func (s *Server) handleJoinChatlistInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_shared_folders") {
		return
	}
	claims := getClaims(r.Context())
	slug := chi.URLParam(r, "slug")
	inv, err := s.store.GetChatlistInvite(r.Context(), slug)
	if err != nil {
		writeErr(w, http.StatusNotFound, "共享文件夹链接无效")
		return
	}
	joined := make([]string, 0, len(inv.GroupIDs))
	pending := make([]string, 0)
	banned := make([]string, 0)
	full := make([]string, 0)
	folderItems := make([]models.FolderItem, 0, len(inv.GroupIDs))
	for _, gid := range inv.GroupIDs {
		g, gErr := s.store.GetGroup(r.Context(), gid)
		if gErr != nil || g == nil {
			continue
		}
		// P0-SRV-5: Enforce group ban & group capacity cap before admitting via chatlist invite.
		if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gid, claims.UID) {
			banned = append(banned, gid)
			continue
		}
		if s.store.IsGroupMember(r.Context(), gid, claims.UID) {
			joined = append(joined, gid)
			folderItems = append(folderItems, models.FolderItem{
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
			})
			continue
		}
		memberCnt := g.MemberCount
		if memberCnt == 0 && len(g.MemberUIDs) > 0 {
			memberCnt = len(g.MemberUIDs)
		}
		if !models.IsAdminRole(claims.Role) && memberCnt >= maxChatlistGroupMembers {
			full = append(full, gid)
			continue
		}
		if g.JoinRequestRequired && !models.IsAdminRole(claims.Role) {
			_ = s.store.CreateGroupJoinRequest(r.Context(), &models.GroupJoinRequest{
				GroupID: gid,
				UserUID: claims.UID,
				Bio:     "通过共享文件夹申请加入",
				Status:  "pending",
			})
			pending = append(pending, gid)
			continue
		}
		if err := s.store.AddGroupMembers(r.Context(), gid, []string{claims.UID}); err == nil {
			s.hub.JoinGroupOnline(claims.UID, gid)
			joined = append(joined, gid)
			folderItems = append(folderItems, models.FolderItem{
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
			})
		}
	}
	if len(joined) == 0 && len(pending) == 0 && len(folderItems) == 0 {
		if len(banned) > 0 {
			writeErr(w, http.StatusForbidden, "您已被移出目标群组，无法重新加入")
			return
		}
		if len(full) > 0 {
			writeErr(w, http.StatusBadRequest, "目标群组人数已达上限")
			return
		}
	}
	folder := &models.Folder{
		ID:       "fld_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
		OwnerUID: claims.UID,
		Name:     inv.Title,
		ColorHex: "#3390EC",
		IconName: "folder",
		Items:    folderItems,
	}
	if err := s.store.CreateFolder(r.Context(), folder); err == nil && len(folderItems) > 0 {
		_ = s.store.SetFolderItems(r.Context(), claims.UID, folder.ID, folderItems)
	}
	writeJSON(w, http.StatusOK, map[string]any{"joined_groups": joined, "pending_groups": pending, "banned_groups": banned, "folder": folder})
}

func (s *Server) handleDeleteChatlistInvite(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	slug := chi.URLParam(r, "slug")
	_ = s.store.DeleteChatlistInvite(r.Context(), claims.UID, slug)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// ==================== 7. Channel / Group Real Statistics (LovelyChart) ====================

func (s *Server) handleGetChannelStatistics(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_channel_stats") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或管理员可查看数据统计")
		return
	}
	stats, err := s.store.GetChannelStatistics(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"statistics": stats})
}

func (s *Server) handleGetMessageStatistics(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_channel_stats") {
		return
	}
	msgID := chi.URLParam(r, "messageID")
	msg, ok := s.requireMessageAccess(w, r, msgID)
	if !ok {
		return
	}
	rxns, _ := s.store.ListMessageReactionDetails(r.Context(), msgID, "", 200)
	writeJSON(w, http.StatusOK, map[string]any{
		"message_id":      msg.MessageID,
		"views_count":     maxIntAPI(msg.ViewsCount, 1),
		"reactions_count": len(rxns),
		"comment_count":   msg.CommentCount,
		"created_at":      msg.CreatedAt,
	})
}

func maxIntAPI(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ==================== 8. Offline Web Push (VAPID P-256 Auto-Keypair) ====================

func (s *Server) ensureVAPIDPublicKey(ctx context.Context) string {
	s.vapidOnce.Do(func() {
		if pub, err := s.store.GetSystemKV(ctx, "vapid_public_key"); err == nil && pub != "" {
			s.vapidPubKey = pub
			return
		}
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return
		}
		// Uncompressed P-256 public key (65 bytes: 0x04 || X(32) || Y(32)) in URL-safe base64 without padding
		pubBytes := make([]byte, 65)
		pubBytes[0] = 0x04
		priv.PublicKey.X.FillBytes(pubBytes[1:33])
		priv.PublicKey.Y.FillBytes(pubBytes[33:65])
		privBytes := make([]byte, 32)
		priv.D.FillBytes(privBytes)

		pubB64 := base64.RawURLEncoding.EncodeToString(pubBytes)
		privB64 := base64.RawURLEncoding.EncodeToString(privBytes)
		_ = s.store.SetSystemKV(ctx, "vapid_public_key", pubB64)
		_ = s.store.SetSystemKV(ctx, "vapid_private_key", privB64)
		s.vapidPubKey = pubB64
	})
	return s.vapidPubKey
}

func (s *Server) handleGetVAPIDPublicKey(w http.ResponseWriter, r *http.Request) {
	pub := s.ensureVAPIDPublicKey(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"vapid_public_key": pub})
}

func (s *Server) handleSubscribeWebPush(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Endpoint   string `json:"endpoint"`
		P256DH     string `json:"p256dh"`
		AuthSecret string `json:"auth_secret"`
		Auth       string `json:"auth"`
		Keys       struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Endpoint) == "" {
		writeErr(w, http.StatusBadRequest, "endpoint is required")
		return
	}
	p256dh := strings.TrimSpace(req.P256DH)
	if p256dh == "" {
		p256dh = strings.TrimSpace(req.Keys.P256DH)
	}
	authSecret := strings.TrimSpace(req.AuthSecret)
	if authSecret == "" {
		authSecret = strings.TrimSpace(req.Auth)
	}
	if authSecret == "" {
		authSecret = strings.TrimSpace(req.Keys.Auth)
	}
	ep := strings.TrimSpace(req.Endpoint)
	if !s.hasCustomWebPushClient() {
		if err := validateWebPushEndpoint(ep); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	sub := &models.WebPushSubscription{
		Endpoint:   ep,
		UserUID:    claims.UID,
		P256DH:     p256dh,
		AuthSecret: authSecret,
		UserAgent:  r.UserAgent(),
	}
	if err := s.store.UpsertWebPushSubscription(r.Context(), sub); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscribed": true})
}

func (s *Server) handleUnsubscribeWebPush(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	ep := strings.TrimSpace(req.Endpoint)
	if ep == "" {
		ep = strings.TrimSpace(r.URL.Query().Get("endpoint"))
	}
	if ep != "" {
		_ = s.store.DeleteWebPushSubscription(r.Context(), claims.UID, ep)
	}
	writeJSON(w, http.StatusOK, map[string]any{"unsubscribed": true})
}
