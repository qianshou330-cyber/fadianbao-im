package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

func (s *Server) mountV41UserRoutes(pr chi.Router) {
	pr.Get("/api/v1/users/{uid}", s.handleGetUserProfile)
	pr.Post("/api/v1/messages/toggle-noforwards", s.handleToggleNoForwards)
}

func (s *Server) viewerUser(ctx context.Context, claims *Claims) *models.User {
	if claims == nil {
		return nil
	}
	u, err := s.store.GetUserByUID(ctx, claims.UID)
	if err == nil && u != nil {
		return u
	}
	return &models.User{UID: claims.UID, Username: claims.Username, Role: claims.Role}
}

func (s *Server) loadUserPrivacyRules(ctx context.Context, targetUID string) map[string]models.PrivacyRule {
	if targetUID == "" {
		return nil
	}
	rules, err := s.store.GetUserPrivacySettings(ctx, targetUID)
	if err != nil {
		return nil
	}
	return rules
}

func (s *Server) canViewUserPhone(ctx context.Context, viewer, target *models.User) bool {
	if target == nil {
		return false
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	isContact := false
	if viewer != nil && viewer.UID != "" {
		if s.store.IsBlocked(ctx, target.UID, viewer.UID) {
			return false
		}
		isContact = s.store.HasContact(ctx, target.UID, viewer.UID)
	}
	rules := s.loadUserPrivacyRules(ctx, target.UID)
	var rulePtr *models.PrivacyRule
	if r, ok := rules[models.PrivacyKeyPhoneNumber]; ok {
		rulePtr = &r
	}
	return models.CanViewUserPhone(viewer, target, isContact, rulePtr)
}

func (s *Server) canViewUserLastSeen(ctx context.Context, viewer, target *models.User) bool {
	if target == nil {
		return false
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	isContact := false
	if viewer != nil && viewer.UID != "" {
		if s.store.IsBlocked(ctx, target.UID, viewer.UID) {
			return false
		}
		isContact = s.store.HasContact(ctx, target.UID, viewer.UID)
	}
	rules := s.loadUserPrivacyRules(ctx, target.UID)
	var rulePtr *models.PrivacyRule
	if r, ok := rules[models.PrivacyKeyLastSeen]; ok {
		rulePtr = &r
	}
	return models.CanViewUserLastSeen(viewer, target, isContact, rulePtr)
}

func (s *Server) canViewUserProfilePhoto(ctx context.Context, viewer, target *models.User) bool {
	if target == nil {
		return false
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	isContact := false
	if viewer != nil && viewer.UID != "" && s.store != nil {
		if s.store.IsBlocked(ctx, target.UID, viewer.UID) {
			return false
		}
		isContact = s.store.HasContact(ctx, target.UID, viewer.UID)
	}
	rules := s.loadUserPrivacyRules(ctx, target.UID)
	var rulePtr *models.PrivacyRule
	if r, ok := rules[models.PrivacyKeyProfilePhoto]; ok {
		cp := r
		rulePtr = &cp
	}
	return models.CanViewUserProfilePhoto(viewer, target, isContact, rulePtr)
}

func (s *Server) sanitizeUserForViewer(ctx context.Context, viewer *models.User, target *models.User) {
	if target == nil {
		return
	}
	models.PopulateUserFdbID(target)
	s.hydrateUserMedia(ctx, target)
	isSelf := viewer != nil && viewer.UID == target.UID
	isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	isAdminOrSelf := isSelf || isAdmin
	if viewer != nil && viewer.UID != "" && !isSelf && s.store != nil {
		target.IsContact = s.store.HasContact(ctx, viewer.UID, target.UID)
		target.IsMutualContact = target.IsContact && s.store.HasContact(ctx, target.UID, viewer.UID)
		if !isAdmin && s.store.IsBlocked(ctx, target.UID, viewer.UID) {
			target.LastSeenAt = nil
		}
	}
	if !s.canViewUserProfilePhoto(ctx, viewer, target) {
		target.AvatarURL = ""
		target.AvatarPhotoID = ""
		target.AvatarVideoURL = ""
		target.VideoFileID = ""
		target.VideoStartTS = 0
		target.HasVideoAvatar = false
	}
	if !s.canViewUserPhone(ctx, viewer, target) {
		target.Phone = ""
	}
	if target.Birthday != "" && !s.canViewUserBirthday(ctx, viewer, target) {
		target.Birthday = ""
	}
	if !isAdminOrSelf {
		showGlobalPresence := s.checkFeature(ctx, &Claims{UID: viewerUIDOf(viewer), Role: viewerRoleOf(viewer)}, "allow_online_presence")
		if !showGlobalPresence || !s.canViewUserLastSeen(ctx, viewer, target) {
			target.LastSeenAt = nil
		}
		target.UsernameLocked = false
		target.MutedUntil = nil
		target.InvitedByUID = ""
		target.InvitedByCode = ""
		target.PersonalInviteCode = ""
		target.DisabledReason = ""
		target.Status = ""
	}
}

func (s *Server) canViewUserBirthday(ctx context.Context, viewer *models.User, target *models.User) bool {
	if target == nil {
		return false
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	if viewer == nil || viewer.UID == "" || s.store == nil {
		return false
	}
	if s.store.IsBlocked(ctx, target.UID, viewer.UID) {
		return false
	}
	rules, err := s.store.GetUserPrivacySettings(ctx, target.UID)
	if err != nil {
		return true
	}
	rule, ok := rules["birthday"]
	if !ok {
		return true
	}
	for _, id := range rule.BlockUserIDs {
		if id == viewer.UID {
			return false
		}
	}
	for _, id := range rule.AllowUserIDs {
		if id == viewer.UID {
			return true
		}
	}
	switch rule.Visibility {
	case "nobody":
		return false
	case "contacts":
		return s.store.HasContact(ctx, target.UID, viewer.UID)
	default:
		return true
	}
}

func (s *Server) sanitizeContactForViewer(ctx context.Context, viewer *models.User, c *models.Contact, showPresenceFlag bool) {
	if c == nil {
		return
	}
	s.hydrateContactMedia(ctx, c)
	target, err := s.store.GetUserByUID(ctx, c.UID)
	if err != nil || target == nil {
		target = &models.User{UID: c.UID, Phone: c.Phone, Role: c.Role, LastSeenAt: c.LastSeenAt}
	}
	if c.FdbID == 0 {
		c.FdbID = models.ComputeUserFdbID(target)
	}
	if viewer != nil && viewer.UID != "" && viewer.UID != c.UID && s.store != nil {
		c.IsMutualContact = s.store.IsMutualContact(ctx, viewer.UID, c.UID)
	}
	if !s.canViewUserProfilePhoto(ctx, viewer, target) {
		c.AvatarURL = ""
		c.AvatarVideoURL = ""
		c.VideoFileID = ""
		c.VideoStartTS = 0
		c.HasVideoAvatar = false
	}
	if !s.canViewUserPhone(ctx, viewer, target) {
		c.Phone = ""
	} else if c.Phone == "" && target.Phone != "" {
		c.Phone = target.Phone
	}
	isAdminOrSelf := viewer != nil && (viewer.UID == c.UID || models.IsAdminRole(viewer.Role))
	if isAdminOrSelf || (showPresenceFlag && s.canViewUserLastSeen(ctx, viewer, target)) {
		c.Online = s.isUserOnline(c.UID)
	} else {
		c.Online = false
		c.LastSeenAt = nil
	}
}

func (s *Server) sanitizeGroupMemberForViewer(ctx context.Context, viewer *models.User, m *models.GroupMemberInfo, showPresenceFlag bool) {
	if m == nil {
		return
	}
	if m.AvatarURL != "" {
		m.AvatarURL = s.SignMediaURLIfLocal(m.AvatarURL)
	}
	target, err := s.store.GetUserByUID(ctx, m.UID)
	if err != nil || target == nil {
		target = &models.User{UID: m.UID, Phone: m.Phone, Role: m.Role, LastSeenAt: m.LastSeenAt}
	}
	if !s.canViewUserProfilePhoto(ctx, viewer, target) {
		m.AvatarURL = ""
	}
	if !s.canViewUserPhone(ctx, viewer, target) {
		m.Phone = ""
	} else if m.Phone == "" && target.Phone != "" {
		m.Phone = target.Phone
	}
	isAdminOrSelf := viewer != nil && (viewer.UID == m.UID || models.IsAdminRole(viewer.Role))
	if isAdminOrSelf || (showPresenceFlag && s.canViewUserLastSeen(ctx, viewer, target)) {
		m.Online = s.isUserOnline(m.UID)
	} else {
		m.Online = false
		m.LastSeenAt = nil
	}
}

func viewerUIDOf(u *models.User) string {
	if u == nil {
		return ""
	}
	return u.UID
}

func viewerRoleOf(u *models.User) string {
	if u == nil {
		return ""
	}
	return u.Role
}

// rejectIfMuted enforces global user mute across all HTTP send paths.
func (s *Server) rejectIfMuted(w http.ResponseWriter, r *http.Request) bool {
	claims := getClaims(r.Context())
	if claims == nil {
		return false
	}
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil || u == nil {
		return false
	}
	now := time.Now()
	if !u.IsMuted(now) {
		return false
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"code":        "USER_MUTED",
		"error":       models.FormatMuteRemaining(u.MutedUntil, now),
		"muted_until": u.MutedUntil.UTC().Format(time.RFC3339),
	})
	return true
}

// writeFrozenAccountError writes the canonical HTTP 403 ACCOUNT_FROZEN response.
func writeFrozenAccountError(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]any{
		"code":  "ACCOUNT_FROZEN",
		"error": "账号已冻结，请联系客服解冻",
	})
}

// get1v1ProtectContentFlags returns (myEnabled, peerEnabled) for a 1v1 conversation.
func (s *Server) get1v1ProtectContentFlags(ctx context.Context, myUID, peerUID string) (bool, bool) {
	if myUID == "" || peerUID == "" || myUID == peerUID {
		return false, false
	}
	var myEnabled, peerEnabled bool
	if prefs, err := s.store.ListChannelPrefs(ctx, myUID); err == nil {
		for _, p := range prefs {
			if p.ChannelID == peerUID && p.ChannelType == models.ChannelTypePerson {
				myEnabled = p.ProtectContent
				break
			}
		}
	}
	if prefs, err := s.store.ListChannelPrefs(ctx, peerUID); err == nil {
		for _, p := range prefs {
			if p.ChannelID == myUID && p.ChannelType == models.ChannelTypePerson {
				peerEnabled = p.ProtectContent
				break
			}
		}
	}
	return myEnabled, peerEnabled
}

// handleGetUserProfile serves GET /api/v1/users/{uid} with viewer-scoped privacy,
// contact remark/note, and 1v1 no-forwards flags.
func (s *Server) handleGetUserProfile(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetUID := strings.TrimSpace(chi.URLParam(r, "uid"))
	if targetUID == "" {
		writeErr(w, http.StatusBadRequest, "uid required")
		return
	}
	target, err := s.store.GetUserByUID(r.Context(), targetUID)
	if err != nil || target == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	s.hydrateUserMedia(r.Context(), target)
	viewer := s.viewerUser(r.Context(), claims)
	isSelf := viewer != nil && viewer.UID == target.UID
	isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)

	remark, note, isContact, _ := s.store.GetFriendship(r.Context(), claims.UID, target.UID)
	isMutual := isContact && s.store.HasContact(r.Context(), target.UID, claims.UID)
	blockedByTarget := !isSelf && !isAdmin && s.store.IsBlocked(r.Context(), target.UID, claims.UID)
	phoneVisible := s.canViewUserPhone(r.Context(), viewer, target)
	phone := ""
	if phoneVisible {
		phone = target.Phone
	}

	username := target.Username
	// Admins ALWAYS see username ignoring admin_bypass_flags; regular non-contacts respect allow_add_contact.
	if !isSelf && !isAdmin && !isContact && !s.checkFeature(r.Context(), claims, "allow_add_contact") && !s.canInteractWithUser(r.Context(), claims, target.UID) {
		username = ""
	}

	noForwardsMy, noForwardsPeer := s.get1v1ProtectContentFlags(r.Context(), claims.UID, target.UID)

	canViewPhoto := !blockedByTarget && s.canViewUserProfilePhoto(r.Context(), viewer, target)
	avatarURL := target.AvatarURL
	if !canViewPhoto {
		avatarURL = ""
	}
	resp := map[string]any{
		"uid":                      target.UID,
		"fdb_id":                   models.ComputeUserFdbID(target),
		"username":                 username,
		"nickname":                 target.Nickname,
		"avatar_url":               avatarURL,
		"bio":                      target.Bio,
		"phone_visible":            phoneVisible,
		"role":                     target.Role,
		"is_contact":               isContact,
		"is_mutual_contact":        isMutual,
		"contact_remark":           remark,
		"contact_note":             note,
		"no_forwards_my_enabled":   noForwardsMy,
		"no_forwards_peer_enabled": noForwardsPeer,
	}
	if canViewPhoto && target.AvatarPhotoID != "" {
		resp["avatar_photo_id"] = target.AvatarPhotoID
	}
	if target.HasVideoAvatar && canViewPhoto {
		resp["has_video_avatar"] = true
		resp["avatar_video_url"] = target.AvatarVideoURL
		resp["video_file_id"] = target.VideoFileID
		if target.VideoStartTS > 0 {
			resp["video_start_ts"] = target.VideoStartTS
		}
	}
	if phone != "" {
		resp["phone"] = phone
	}
	if !blockedByTarget && s.checkFeature(r.Context(), claims, "allow_stories") {
		if userStories, sErr := s.store.ListUserStories(r.Context(), target.UID, claims.UID, false); sErr == nil && len(userStories) > 0 {
			now := time.Now().UTC()
			hasPinned := false
			maxActiveID := 0
			for _, st := range userStories {
				if st.IsPinned {
					hasPinned = true
				}
				if st.ExpiresAt.After(now) {
					if sid, idErr := s.store.GetOrCreateMTProtoMsgID(r.Context(), st.StoryID); idErr == nil && sid > maxActiveID {
						maxActiveID = sid
					}
				}
			}
			resp["has_pinned_stories"] = hasPinned
			if maxActiveID > 0 {
				resp["stories_max_id"] = maxActiveID
			}
		} else {
			resp["has_pinned_stories"] = false
		}
	}

	showPresence := isAdmin || isSelf || (s.checkFeature(r.Context(), claims, "allow_online_presence") && s.canViewUserLastSeen(r.Context(), viewer, target))
	if showPresence {
		resp["online"] = s.isUserOnline(target.UID)
		if target.LastSeenAt != nil && !target.LastSeenAt.IsZero() {
			resp["last_seen_at"] = target.LastSeenAt.UTC().Format(time.RFC3339)
		}
	}
	if isSelf || isAdmin {
		resp["username_locked"] = target.UsernameLocked
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleToggleNoForwards implements POST /api/v1/messages/toggle-noforwards for both
// 1v1 private chats and groups, broadcasting updates to both WebSocket and MTProto clients.
func (s *Server) handleToggleNoForwards(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		Enabled     bool   `json:"enabled"`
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

	if req.ChannelType == models.ChannelTypeGroup {
		grp, err := s.store.GetGroup(r.Context(), req.ChannelID)
		if err != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		if !s.requireGroupAdminRight(w, r, grp.GroupID, "change_info", "仅群主或拥有修改群信息权限的管理员可设置防转发保护") {
			return
		}
		enabled := req.Enabled
		updated, err := s.store.UpdateGroupExtra(r.Context(), grp.GroupID, nil, nil, &enabled)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.broadcastGroupUpdated(r.Context(), updated)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                       true,
			"no_forwards_my_enabled":   req.Enabled,
			"no_forwards_peer_enabled": false,
		})
		return
	}

	// 1v1 private chat protect_content
	if req.ChannelID == claims.UID {
		writeErr(w, http.StatusBadRequest, "不支持对个人收藏夹开启防转发")
		return
	}
	if models.IsSystemUser(req.ChannelID, "") {
		writeErr(w, http.StatusForbidden, "官方服务通知账号不支持防转发保护设置")
		return
	}
	if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
		writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改防转发保护")
		return
	}
	if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
		writeErr(w, http.StatusForbidden, "无权操作该会话")
		return
	}
	var existing models.ChannelPref
	found := false
	if prefs, err := s.store.ListChannelPrefs(r.Context(), claims.UID); err == nil {
		for _, p := range prefs {
			if p.ChannelID == req.ChannelID && p.ChannelType == models.ChannelTypePerson {
				existing = p
				found = true
				break
			}
		}
	}
	if !found {
		existing = models.ChannelPref{
			UserUID:     claims.UID,
			ChannelID:   req.ChannelID,
			ChannelType: models.ChannelTypePerson,
		}
	}
	prevVal := existing.ProtectContent
	existing.ProtectContent = req.Enabled
	if err := s.store.UpsertChannelPref(r.Context(), existing); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, peerEnabled := s.get1v1ProtectContentFlags(r.Context(), claims.UID, req.ChannelID)

	if s.hub != nil {
		nowMS := time.Now().UnixMilli()
		actorPayload, _ := json.Marshal(map[string]any{
			"channel_id":               req.ChannelID,
			"channel_type":             models.ChannelTypePerson,
			"actor_uid":                claims.UID,
			"peer_uid":                 req.ChannelID,
			"prev_value":               prevVal,
			"enabled":                  req.Enabled,
			"no_forwards_my_enabled":   req.Enabled,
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
			"prev_value":               prevVal,
			"enabled":                  req.Enabled,
			"no_forwards_my_enabled":   peerEnabled,
			"no_forwards_peer_enabled": req.Enabled,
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

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                       true,
		"no_forwards_my_enabled":   req.Enabled,
		"no_forwards_peer_enabled": peerEnabled,
	})
}
