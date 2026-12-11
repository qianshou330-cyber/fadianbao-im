package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
)

func (s *Server) mountAdminV3Routes(ar chi.Router) {
	ar.Get("/api/v1/admin/dashboard", s.handleAdminDashboard)
	ar.Post("/api/v1/admin/users/batch-test", s.handleAdminBatchTestUsers)
	ar.Patch("/api/v1/admin/users/{uid}", s.handleAdminUpdateUser)
	ar.Delete("/api/v1/admin/users/{uid}", s.handleAdminDeleteUser)
	ar.Post("/api/v1/admin/users/{uid}/kick", s.handleAdminKickUser)
	ar.Patch("/api/v1/admin/invites/{code}", s.handleAdminToggleInvite)

	ar.Get("/api/v1/admin/groups", s.handleAdminListGroups)
	ar.Patch("/api/v1/admin/groups/{groupID}", s.handleAdminUpdateGroup)
	ar.Delete("/api/v1/admin/groups/{groupID}", s.handleAdminDeleteGroup)
	ar.Delete("/api/v1/admin/groups/{groupID}/members/{uid}", s.handleAdminRemoveGroupMember)
	ar.Post("/api/v1/admin/announcements", s.handleAdminSystemAnnouncement)

	ar.Get("/api/v1/admin/messages/search", s.handleAdminSearchMessages)
	ar.Get("/api/v1/admin/audit/logs", s.handleAdminAuditLogs)
	ar.Get("/api/v1/admin/releases", s.handleAdminListReleases)
	ar.Get("/api/v1/admin/stickers", s.handleAdminListStickers)
	ar.Post("/api/v1/admin/stickers", s.handleAdminUpsertSticker)
	ar.Delete("/api/v1/admin/stickers/{packID}", s.handleAdminDeleteSticker)
}

func (s *Server) recordAdminAction(r *http.Request, action, targetType, targetID string, detail any) {
	claims := getClaims(r.Context())
	if claims == nil {
		return
	}
	_ = s.store.AppendAdminAuditLog(r.Context(), &models.AdminAuditLog{
		AdminUID:      claims.UID,
		AdminUsername: claims.Username,
		Action:        action,
		TargetType:    targetType,
		TargetID:      targetID,
		Detail:        formatAuditDetail(detail),
		IPAddr:        clientIP(r),
	})
}

func (s *Server) handleAdminDashboard(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.GetDashboardStats(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	onlineUsers, onlineSessions := s.totalOnlineStats()
	stats.OnlineUsers = onlineUsers
	stats.OnlineSessions = onlineSessions
	if s.hub.HasExternalCluster() {
		stats.EngineMode = "wukongim_cluster"
	} else {
		stats.EngineMode = "builtin_ws"
	}
	settings, _ := s.store.GetSettings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":      stats,
		"settings":   s.adminViewSettings(settings),
		"cluster_id": s.clusterID(),
		"ws_url":     s.resolvedWSURL(r),
	})
}

// handleAdminBatchTestUsers generates N ordinary test accounts (default 2),
// optionally makes them mutual friends and places them into a shared test group,
// returning plaintext credentials once so the admin can copy-paste to a friend!
func (s *Server) handleAdminBatchTestUsers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Count             int    `json:"count"`
		Prefix            string `json:"prefix"`
		Password          string `json:"password"`
		MakeMutualFriends bool   `json:"make_mutual_friends"`
		CreateSharedGroup bool   `json:"create_shared_group"`
		GroupName         string `json:"group_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Count <= 0 {
		req.Count = 2
	}
	if req.Count > 20 {
		req.Count = 20
	}
	prefix := strings.TrimSpace(req.Prefix)
	if prefix == "" {
		prefix = "chat"
	}

	type createdAccount struct {
		UID      string `json:"uid"`
		Username string `json:"username"`
		Nickname string `json:"nickname"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}

	created := make([]createdAccount, 0, req.Count)
	var uids []string
	suffixSeed := time.Now().Unix() % 10000

	for i := 1; i <= req.Count; i++ {
		pass := strings.TrimSpace(req.Password)
		if len(pass) < 6 {
			pass = "Fdb" + randomHex(4) + "!"
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "hash error")
			return
		}
		username := fmt.Sprintf("%s_%04d_%02d", prefix, suffixSeed, i)
		nickname := fmt.Sprintf("测试用户 %d", i)
		u := &models.User{
			UID:           "u_" + randomHex(6),
			Username:      username,
			Nickname:      nickname,
			Bio:           "管理员一键生成的普通测试账号",
			PasswordHash:  string(hash),
			Role:          models.RoleMember,
			Status:        "active",
			OnlinePrivacy: "everyone",
		}
		if err := s.store.CreateUser(r.Context(), u); err != nil {
			if errors.Is(err, store.ErrConflict) {
				u.Username = fmt.Sprintf("%s_%s_%02d", prefix, randomHex(2), i)
				if err2 := s.store.CreateUser(r.Context(), u); err2 != nil {
					writeErr(w, http.StatusInternalServerError, err2.Error())
					return
				}
			} else {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		uids = append(uids, u.UID)
		created = append(created, createdAccount{
			UID:      u.UID,
			Username: u.Username,
			Nickname: u.Nickname,
			Password: pass,
			Role:     u.Role,
		})
	}

	if req.MakeMutualFriends && len(uids) >= 2 {
		for i := 0; i < len(uids); i++ {
			for j := i + 1; j < len(uids); j++ {
				_ = s.store.AddFriend(r.Context(), uids[i], uids[j], "")
				_ = s.store.AddFriend(r.Context(), uids[j], uids[i], "")
			}
		}
	}

	var sharedGroup *models.Group
	if req.CreateSharedGroup && len(uids) >= 2 {
		gName := strings.TrimSpace(req.GroupName)
		if gName == "" {
			gName = fmt.Sprintf("联调测试群 #%04d", suffixSeed)
		}
		g := &models.Group{
			GroupID:     "g_" + randomHex(6),
			Name:        gName,
			Kind:        models.GroupKindGroup,
			Description: "由独立管理后台自动创建的测试群组",
			OwnerUID:    uids[0],
			InviteSlug:  "room-" + randomHex(4),
			MemberUIDs:  uids,
		}
		if err := s.store.CreateGroup(r.Context(), g); err == nil {
			_ = s.hub.UpsertChannel(r.Context(), g.GroupID, models.ChannelTypeGroup, uids)
			sharedGroup = g
		}
	}

	s.recordAdminAction(r, "batch_create_test_users", "user", prefix, map[string]any{
		"count": len(created), "mutual_friends": req.MakeMutualFriends,
	})

	writeJSON(w, http.StatusCreated, map[string]any{
		"accounts":     created,
		"shared_group": sharedGroup,
		"ws_url":       s.resolvedWSURL(r),
	})
}

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	var req struct {
		Nickname       *string         `json:"nickname"`
		Role           *string         `json:"role"`
		Status         *string         `json:"status"`
		DisabledReason *string         `json:"disabled_reason"`
		NewPassword    *string         `json:"new_password"`
		Username       *string         `json:"username"`
		UsernameLocked *bool           `json:"username_locked"`
		Phone          *string         `json:"phone"`
		AdminRemark    *string         `json:"admin_remark"`
		MutedUntil     json.RawMessage `json:"muted_until"`
		MutedReason    *string         `json:"muted_reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	target, err := s.store.GetUserByUID(r.Context(), uid)
	if err != nil || target == nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	isCallerSuperAdmin := claims != nil && claims.Role == models.RoleSuperAdmin
	if target.Role == models.RoleSuperAdmin && !isCallerSuperAdmin {
		writeErr(w, http.StatusForbidden, "仅超级管理员可修改超级管理员账号")
		return
	}
	if req.Role != nil && *req.Role == models.RoleSuperAdmin && !isCallerSuperAdmin {
		writeErr(w, http.StatusForbidden, "仅超级管理员可授予超级管理员角色")
		return
	}
	if req.Status != nil {
		st := strings.TrimSpace(*req.Status)
		if st != "" && st != "active" && st != "disabled" && st != models.UserStatusFrozen {
			writeErr(w, http.StatusBadRequest, "账号状态仅支持 active / frozen / disabled")
			return
		}
		*req.Status = st
	}
	if req.Username != nil {
		uname := strings.TrimPrefix(strings.TrimSpace(*req.Username), "@")
		if !models.IsValidUsername(uname) {
			writeErr(w, http.StatusBadRequest, "用户名仅支持 3-32 位字母、数字或下划线")
			return
		}
		*req.Username = uname
	}

	var extraPatch models.AdminUserExtraPatch
	hasExtra := false
	if req.Username != nil {
		extraPatch.Username = req.Username
		hasExtra = true
	}
	if req.UsernameLocked != nil {
		extraPatch.UsernameLocked = req.UsernameLocked
		hasExtra = true
	}
	if req.Phone != nil {
		extraPatch.Phone = req.Phone
		hasExtra = true
	}
	if req.AdminRemark != nil {
		extraPatch.AdminRemark = req.AdminRemark
		hasExtra = true
	}
	if req.MutedReason != nil {
		extraPatch.MutedReason = req.MutedReason
		hasExtra = true
	}
	if len(req.MutedUntil) > 0 {
		raw := strings.TrimSpace(string(req.MutedUntil))
		if raw == "null" || raw == `""` {
			extraPatch.SetMutedUntil = true
			extraPatch.MutedUntil = nil
			hasExtra = true
		} else {
			var tsStr string
			if err := json.Unmarshal(req.MutedUntil, &tsStr); err != nil {
				writeErr(w, http.StatusBadRequest, "muted_until 必须为 RFC3339 时间字符串或 null")
				return
			}
			tsStr = strings.TrimSpace(tsStr)
			if tsStr == "" {
				extraPatch.SetMutedUntil = true
				extraPatch.MutedUntil = nil
				hasExtra = true
			} else {
				parsed, err := time.Parse(time.RFC3339, tsStr)
				if err != nil {
					if parsedNano, err2 := time.Parse(time.RFC3339Nano, tsStr); err2 == nil {
						parsed = parsedNano
					} else {
						writeErr(w, http.StatusBadRequest, "muted_until 时间格式无效")
						return
					}
				}
				extraPatch.SetMutedUntil = true
				extraPatch.MutedUntil = &parsed
				hasExtra = true
			}
		}
	}

	prevRole := target.Role

	var passHash *string
	if req.NewPassword != nil && strings.TrimSpace(*req.NewPassword) != "" {
		if len(*req.NewPassword) < 6 {
			writeErr(w, http.StatusBadRequest, "新密码至少 6 位")
			return
		}
		b, err := bcrypt.GenerateFromPassword([]byte(*req.NewPassword), bcrypt.DefaultCost)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "hash error")
			return
		}
		h := string(b)
		passHash = &h
	}
	u, err := s.store.AdminUpdateUser(r.Context(), uid, req.Nickname, req.Role, req.Status, req.DisabledReason, passHash)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	if hasExtra {
		u, err = s.store.AdminUpdateUserExtra(r.Context(), uid, extraPatch)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				writeErr(w, http.StatusConflict, "用户名或手机号已被其他账号占用")
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if models.IsAdminRole(u.Role) && u.Status == "active" {
		if inv, err := s.store.EnsureAdminInviteCode(r.Context(), u.UID); err == nil && inv != nil {
			u.PersonalInviteCode = inv.Code
		}
	}
	roleDowngraded := req.Role != nil && models.IsAdminRole(prevRole) && !models.IsAdminRole(u.Role)
	if (req.Status != nil && *req.Status != "active") || roleDowngraded || passHash != nil {
		_ = s.store.RevokeAllUserSessions(r.Context(), uid)
		_ = s.store.UnbindMTProtoKeysByUser(r.Context(), uid)
		reason := "session_revoked_by_admin"
		if req.Status != nil && *req.Status == models.UserStatusFrozen {
			reason = "account_frozen_by_admin"
		} else if req.Status != nil && *req.Status != "active" {
			reason = "account_disabled_by_admin"
		}
		s.hub.KickUser(uid, reason)
	}
	if extraPatch.SetMutedUntil {
		s.pushUserMutedEvents([]string{uid}, u.MutedUntil, u.MutedReason)
	}
	if req.UsernameLocked != nil {
		s.notifyUsersConfigChanged([]string{uid})
	}
	s.recordAdminAction(r, "update_user", "user", uid, map[string]any{
		"role": req.Role, "status": req.Status, "password_reset": passHash != nil,
		"username": req.Username, "username_locked": req.UsernameLocked,
		"muted_changed": extraPatch.SetMutedUntil, "admin_remark_set": req.AdminRemark != nil,
	})
	s.broadcastUserUpdated(r.Context(), u)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	if claims != nil && claims.UID == uid {
		writeErr(w, http.StatusBadRequest, "不能删除当前登录账号")
		return
	}
	target, err := s.store.GetUserByUID(r.Context(), uid)
	if err != nil || target == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if target.Role == models.RoleSuperAdmin {
		writeErr(w, http.StatusForbidden, "不能删除超级管理员账号")
		return
	}
	_ = s.store.RevokeAllUserSessions(r.Context(), uid)
	_ = s.store.UnbindMTProtoKeysByUser(r.Context(), uid)
	s.hub.KickUser(uid, "account_deleted_by_admin")
	if err := s.store.DeleteUser(r.Context(), uid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "delete_user", "user", uid, map[string]any{"username": target.Username, "role": target.Role})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminKickUser(w http.ResponseWriter, r *http.Request) {
	uid := chi.URLParam(r, "uid")
	_ = s.store.RevokeAllUserSessions(r.Context(), uid)
	_ = s.store.UnbindMTProtoKeysByUser(r.Context(), uid)
	kicked := s.hub.KickUser(uid, "kicked_by_admin")
	s.recordAdminAction(r, "kick_user", "user", uid, map[string]any{"kicked_sessions": kicked})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kicked_sessions": kicked})
}

func (s *Server) handleAdminToggleInvite(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetInviteEnabled(r.Context(), code, req.Enabled); err != nil {
		writeErr(w, http.StatusNotFound, "invite code not found")
		return
	}
	s.recordAdminAction(r, "toggle_invite", "invite", code, map[string]any{"enabled": req.Enabled})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminListGroups(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	groups, err := s.store.ListAllGroups(r.Context(), q, 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func (s *Server) handleAdminUpdateGroup(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	var req struct {
		Name         *string `json:"name"`
		Description  *string `json:"description"`
		Announcement *string `json:"announcement"`
		InviteSlug   *string `json:"invite_slug"`
		SlowModeSec  *int    `json:"slow_mode_sec"`
		IsMutedAll   *bool   `json:"is_muted_all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	g, err := s.store.UpdateGroupSettings(r.Context(), gid, req.Name, req.Description, req.Announcement, req.InviteSlug, req.SlowModeSec, req.IsMutedAll)
	if err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	s.recordAdminAction(r, "update_group", "group", gid, req)
	writeJSON(w, http.StatusOK, map[string]any{"group": g})
}

func (s *Server) handleAdminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	if err := s.store.DeleteGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	s.recordAdminAction(r, "delete_group", "group", gid, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRemoveGroupMember(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	uid := chi.URLParam(r, "uid")
	_ = s.store.RemoveGroupMember(r.Context(), gid, uid)
	s.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, uid)
	s.recordAdminAction(r, "remove_group_member", "group", gid, map[string]any{"uid": uid})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminSystemAnnouncement(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		GroupID string `json:"group_id"` // optional: empty => all active groups
		Text    string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
		writeErr(w, http.StatusBadRequest, "公告内容不能为空")
		return
	}
	var targets []models.Group
	if req.GroupID != "" {
		if g, err := s.store.GetGroup(r.Context(), req.GroupID); err == nil {
			targets = append(targets, *g)
		}
	} else {
		targets, _ = s.store.ListAllGroups(r.Context(), "", 500)
	}
	sent := 0
	for _, g := range targets {
		msgID := "sys_" + randomHex(8)
		payloadBytes, _ := json.Marshal(map[string]any{
			"message_id": msgID,
			"from_uid":   claims.UID,
			"from_name":  "系统公告",
			"type":       models.MsgTypeText,
			"msg_type":   models.MsgTypeText,
			"text":       "[官方系统公告] " + strings.TrimSpace(req.Text),
			"created_at": time.Now().UTC().Format(time.RFC3339),
		})
		_ = s.store.SaveAuditMessage(r.Context(), &models.AuditMessage{
			MessageID:   msgID,
			ChannelID:   g.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     claims.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: string(payloadBytes),
		})
		_ = s.hub.SendMessage(r.Context(), claims.UID, g.GroupID, models.ChannelTypeGroup, payloadBytes)
		sent++
	}
	s.recordAdminAction(r, "send_announcement", "group", req.GroupID, map[string]any{"sent_groups": sent})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sent_groups": sent})
}

func (s *Server) handleAdminSearchMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	fromUID := r.URL.Query().Get("from_uid")
	channelID := r.URL.Query().Get("channel_id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	msgs, err := s.store.SearchAllMessages(r.Context(), q, fromUID, channelID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) handleAdminAuditLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	logs, err := s.store.ListAdminAuditLogs(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleAdminListReleases(w http.ResponseWriter, r *http.Request) {
	rels, err := s.store.ListReleases(r.Context(), 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": rels})
}

func (s *Server) handleAdminListStickers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	dbPacks, err := s.store.ListStickerPacks(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var builtin []models.StickerPack
	if s.builtinStickerPacksFn != nil {
		builtin = s.builtinStickerPacksFn()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"packs":         dbPacks,
		"builtin_packs": builtin,
	})
}

func (s *Server) handleAdminUpsertSticker(w http.ResponseWriter, r *http.Request) {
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
	packID := strings.TrimSpace(req.PackID)
	if packID == "" {
		packID = "pack_" + randomHex(5)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "平台公共贴纸包"
	}
	items := normalizeStickerItems(req.Items)
	if req.AppendItems {
		if existingPacks, err := s.store.ListStickerPacks(r.Context(), claims.UID); err == nil {
			for _, ep := range existingPacks {
				if ep.PackID == packID {
					items = append(ep.Items, items...)
					if req.Title == "" && ep.Title != "" {
						title = ep.Title
					}
					if req.ShortName == "" && ep.ShortName != "" {
						req.ShortName = ep.ShortName
					}
					break
				}
			}
		}
	}
	isPub := true
	if req.IsPublic != nil {
		isPub = *req.IsPublic
	}
	pack := models.StickerPack{
		PackID:        packID,
		OwnerUID:      claims.UID,
		Title:         title,
		ShortName:     strings.TrimSpace(req.ShortName),
		IsPublic:      isPub,
		IsCustomEmoji: req.IsCustomEmoji,
		Items:         items,
	}
	if err := s.store.UpsertStickerPack(r.Context(), &pack); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "upsert_public_sticker_pack", "sticker_pack", pack.PackID, map[string]any{
		"title":           pack.Title,
		"items":           len(pack.Items),
		"is_custom_emoji": pack.IsCustomEmoji,
	})
	s.broadcastStickerPackEvent("sticker_pack.updated", pack.PackID, &pack)
	writeJSON(w, http.StatusOK, map[string]any{"pack": pack})
}

func (s *Server) handleAdminDeleteSticker(w http.ResponseWriter, r *http.Request) {
	packID := chi.URLParam(r, "packID")
	if err := s.store.DeleteStickerPack(r.Context(), "", packID); err != nil {
		writeErr(w, http.StatusNotFound, "pack not found")
		return
	}
	s.recordAdminAction(r, "delete_sticker_pack", "sticker_pack", packID, nil)
	s.broadcastStickerPackEvent("sticker_pack.deleted", packID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
