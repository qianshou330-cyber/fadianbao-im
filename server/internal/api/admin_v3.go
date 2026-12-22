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
	"fadianbao/server/internal/wshub"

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
	ar.Get("/api/v1/admin/stories", s.handleAdminListStories)
	ar.Delete("/api/v1/admin/stories/{storyID}", s.handleAdminDeleteStory)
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
		IPAddr:        s.clientIP(r),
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
	if models.IsSystemUser(target.UID, target.Role) {
		writeErr(w, http.StatusForbidden, "不能修改官方系统服务通知账号")
		return
	}
	isCallerSuperAdmin := claims != nil && claims.Role == models.RoleSuperAdmin
	isSelf := claims != nil && claims.UID == target.UID
	if target.Role == models.RoleSuperAdmin && !isCallerSuperAdmin {
		writeErr(w, http.StatusForbidden, "仅超级管理员可修改超级管理员账号")
		return
	}
	if target.Role == models.RoleAdmin && !isCallerSuperAdmin {
		if !isSelf {
			writeErr(w, http.StatusForbidden, "仅超级管理员可修改其他管理员账号")
			return
		}
		if req.Role != nil || req.Status != nil || len(req.MutedUntil) > 0 {
			writeErr(w, http.StatusForbidden, "普通管理员不可修改自身角色或封禁状态")
			return
		}
	}
	if req.Role != nil && !isCallerSuperAdmin {
		if *req.Role == models.RoleSuperAdmin || *req.Role == models.RoleAdmin || target.Role == models.RoleAdmin {
			writeErr(w, http.StatusForbidden, "仅超级管理员可授予或撤销管理员角色")
			return
		}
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
			writeErr(w, http.StatusBadRequest, "用户名须以字母开头，5-32 位字母、数字或下划线")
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
	prevStatus := target.Status
	prevUsername := target.Username
	prevUsernameLocked := target.UsernameLocked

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
		reason := "session_revoked_by_admin"
		if req.Status != nil && *req.Status == models.UserStatusFrozen {
			reason = "account_frozen_by_admin"
		} else if req.Status != nil && *req.Status != "active" {
			reason = "account_disabled_by_admin"
		}
		if s.hub != nil {
			s.hub.KickUser(uid, reason)
		}
		_ = s.store.DeleteMTProtoKeysByUser(r.Context(), uid)
	}
	// Always invalidate MTProto authCache after any admin user mutation (status, role, mute, username_locked, profile, password).
	s.notifyAuthCacheInvalidateUser(uid)
	if extraPatch.SetMutedUntil {
		s.pushUserMutedEvents([]string{uid}, u.MutedUntil, u.MutedReason)
		if u.MutedUntil != nil && u.MutedUntil.After(time.Now().UTC()) {
			reasonText := strings.TrimSpace(u.MutedReason)
			if reasonText == "" {
				reasonText = "违反社区管理规范"
			}
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"账号禁言通知",
				fmt.Sprintf("您的账号已被管理员禁言。\n禁言时长：%s\n禁言原因：%s\n\n禁言期间暂无法发送消息，如有疑问请联系管理员。", FormatMuteDurationCN(u.MutedUntil, time.Now().UTC()), reasonText),
				false,
			)
		} else {
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"账号已解除禁言",
				"您的账号禁言限制已被管理员解除，现在可以正常发送消息。",
				false,
			)
		}
	}
	if req.Status != nil && *req.Status == "active" && prevStatus != "active" {
		_, _ = s.SendServiceNotification(
			r.Context(),
			uid,
			"账号已解冻恢复",
			"您的账号已被管理员恢复为正常状态，现可正常使用发电报全部功能。",
			false,
		)
	}
	if passHash != nil {
		_, _ = s.SendServiceNotification(
			r.Context(),
			uid,
			"登录密码已重置",
			"管理员已重置您的账号登录密码，其他设备会话已自动下线。请使用新密码重新登录并及时修改为个人专用密码。",
			false,
		)
	}
	if req.Username != nil && !strings.EqualFold(prevUsername, u.Username) {
		_, _ = s.SendServiceNotification(
			r.Context(),
			uid,
			"用户名已更新",
			fmt.Sprintf("管理员已将您的用户名变更为 @%s。", u.Username),
			false,
		)
	}
	if req.UsernameLocked != nil {
		s.notifyUsersConfigChanged([]string{uid})
		if prevUsernameLocked && !*req.UsernameLocked {
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"用户名已解锁",
				"管理员已为您解除用户名锁定限制，您现在可以前往「设置 → 编辑资料」重新设置用户名。",
				false,
			)
		}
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
	if models.IsSystemUser(target.UID, target.Role) {
		writeErr(w, http.StatusForbidden, "不能删除官方系统服务通知账号")
		return
	}
	isCallerSuperAdmin := claims != nil && claims.Role == models.RoleSuperAdmin
	if target.Role == models.RoleSuperAdmin {
		writeErr(w, http.StatusForbidden, "不能删除超级管理员账号")
		return
	}
	if target.Role == models.RoleAdmin && !isCallerSuperAdmin {
		writeErr(w, http.StatusForbidden, "仅超级管理员可删除管理员账号")
		return
	}
	_ = s.store.RevokeAllUserSessions(r.Context(), uid)
	s.notifyAuthCacheInvalidateUser(uid)
	if s.hub != nil {
		s.hub.KickUser(uid, "account_deleted_by_admin")
	}
	_ = s.store.DeleteMTProtoKeysByUser(r.Context(), uid)
	if err := s.store.DeleteUser(r.Context(), uid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "delete_user", "user", uid, map[string]any{"username": target.Username, "role": target.Role})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminKickUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	isCallerSuperAdmin := claims != nil && claims.Role == models.RoleSuperAdmin
	uid := strings.TrimSpace(chi.URLParam(r, "uid"))
	target, _ := s.store.GetUserByUID(r.Context(), uid)
	if models.IsSystemUser(uid, "") || (target != nil && (target.Role == models.RoleSuperAdmin || models.IsSystemUser(target.UID, target.Role))) {
		writeErr(w, http.StatusForbidden, "不能强制踢出超级管理员或系统官方账号")
		return
	}
	if target != nil && target.Role == models.RoleAdmin && !isCallerSuperAdmin {
		writeErr(w, http.StatusForbidden, "仅超级管理员可强制踢出其他管理员账号")
		return
	}
	_ = s.store.RevokeAllUserSessions(r.Context(), uid)
	s.notifyAuthCacheInvalidateUser(uid)
	kicked := 0
	if s.hub != nil {
		kicked = s.hub.KickUser(uid, "kicked_by_admin")
	}
	_ = s.store.DeleteMTProtoKeysByUser(r.Context(), uid)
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
		Name           *string `json:"name"`
		Description    *string `json:"description"`
		Announcement   *string `json:"announcement"`
		InviteSlug     *string `json:"invite_slug"`
		SlowModeSec    *int    `json:"slow_mode_sec"`
		IsMutedAll     *bool   `json:"is_muted_all"`
		Kind           *string `json:"kind"`
		AvatarURL      *string `json:"avatar_url"`
		ProtectContent *bool   `json:"protect_content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Kind != nil {
		k := strings.ToLower(strings.TrimSpace(*req.Kind))
		if k != models.GroupKindGroup && k != models.GroupKindForum && k != models.GroupKindChannel {
			writeErr(w, http.StatusBadRequest, "invalid group kind")
			return
		}
		req.Kind = &k
	}
	g, err := s.store.UpdateGroupSettings(r.Context(), gid, req.Name, req.Description, req.Announcement, req.InviteSlug, req.SlowModeSec, req.IsMutedAll)
	if err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	if req.Kind != nil || req.AvatarURL != nil || req.ProtectContent != nil {
		if ex, exErr := s.store.UpdateGroupExtra(r.Context(), gid, req.AvatarURL, req.Kind, req.ProtectContent); exErr == nil && ex != nil {
			g = ex
		}
	}
	s.broadcastGroupUpdated(r.Context(), g)
	s.recordAdminAction(r, "update_group", "group", gid, req)
	writeJSON(w, http.StatusOK, map[string]any{"group": g})
}

func (s *Server) handleAdminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	memberUIDs := s.groupMemberUIDs(r.Context(), gid)
	if len(memberUIDs) == 0 {
		if grp, err := s.store.GetGroup(r.Context(), gid); err == nil && grp != nil {
			memberUIDs = append([]string(nil), grp.MemberUIDs...)
		}
	}
	if err := s.store.DeleteGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	if s.hub != nil {
		actorUID := ""
		if claims != nil {
			actorUID = claims.UID
		}
		evPayload, _ := json.Marshal(map[string]any{
			"group_id":   gid,
			"channel_id": gid,
			"actor_uid":  actorUID,
			"origin":     "admin",
		})
		if len(memberUIDs) > 0 {
			s.hub.PushToUIDs(memberUIDs, wshub.Event{
				Type:        "group.deleted",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     actorUID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		s.hub.RemoveGroup(gid)
	}
	s.recordAdminAction(r, "delete_group", "group", gid, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRemoveGroupMember(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	uid := chi.URLParam(r, "uid")
	_ = s.store.RemoveGroupMember(r.Context(), gid, uid)
	_ = s.store.AddGroupBan(r.Context(), gid, uid)
	s.notifyGroupMemberRemoved(r.Context(), gid, uid, "kicked", "", false, nil)
	s.hub.LeaveGroupOnline(uid, gid)
	s.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, uid)
	s.recordAdminAction(r, "remove_group_member", "group", gid, map[string]any{"uid": uid})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminSystemAnnouncement(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		GroupID      string   `json:"group_id"`      // optional: empty => all active groups
		Text         string   `json:"text"`
		Title        string   `json:"title"`         // optional announcement title for 777000
		DeliveryMode string   `json:"delivery_mode"` // groups (default) | service_777000 | both
		Channel      string   `json:"channel"`       // alias for delivery_mode
		TargetUIDs   []string `json:"target_uids"`   // optional subset for service_777000
		ShowBanner   bool     `json:"show_banner"`   // optional popup banner for service_777000
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
		writeErr(w, http.StatusBadRequest, "公告内容不能为空")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.DeliveryMode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(req.Channel))
	}
	if mode == "" {
		mode = "groups"
	}
	if mode != "groups" && mode != "service_777000" && mode != "both" {
		writeErr(w, http.StatusBadRequest, "delivery_mode 仅支持 groups / service_777000 / both")
		return
	}

	sentGroups := 0
	if mode == "groups" || mode == "both" {
		var targets []models.Group
		if req.GroupID != "" {
			if g, err := s.store.GetGroup(r.Context(), req.GroupID); err == nil {
				targets = append(targets, *g)
			}
		} else {
			targets, _ = s.store.ListAllGroups(r.Context(), "", 500)
		}
		for _, g := range targets {
			msgID := "sys_" + randomHex(8)
			msgMap := map[string]any{
				"message_id": msgID,
				"from_uid":   claims.UID,
				"from_name":  "系统公告",
				"type":       models.MsgTypeText,
				"msg_type":   models.MsgTypeText,
				"text":       "[官方系统公告] " + strings.TrimSpace(req.Text),
				"created_at": time.Now().UTC().Format(time.RFC3339),
			}
			payloadBytes, _ := json.Marshal(msgMap)
			auditMsg := &models.AuditMessage{
				MessageID:   msgID,
				ChannelID:   g.GroupID,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     claims.UID,
				MsgType:     models.MsgTypeText,
				PayloadJSON: string(payloadBytes),
			}
			_ = s.store.SaveAuditMessage(r.Context(), auditMsg)
			if auditMsg.TGMsgID > 0 {
				msgMap["tg_msg_id"] = auditMsg.TGMsgID
				if updatedBytes, mErr := json.Marshal(msgMap); mErr == nil {
					payloadBytes = updatedBytes
				}
			}
			_ = s.hub.SendMessage(r.Context(), claims.UID, g.GroupID, models.ChannelTypeGroup, payloadBytes)
			sentGroups++
		}
	}

	sentUsers := 0
	if mode == "service_777000" || mode == "both" {
		annTitle := strings.TrimSpace(req.Title)
		if annTitle == "" {
			annTitle = "官方系统公告"
		}
		var recipientUIDs []string
		seen := make(map[string]struct{})
		if len(req.TargetUIDs) > 0 {
			for _, u := range req.TargetUIDs {
				u = strings.TrimSpace(u)
				if u == "" || models.IsSystemUser(u, "") {
					continue
				}
				if _, dup := seen[u]; dup {
					continue
				}
				seen[u] = struct{}{}
				recipientUIDs = append(recipientUIDs, u)
			}
		} else {
			users, _ := s.store.ListUsers(r.Context(), "", 10000)
			for _, u := range users {
				if models.IsSystemUser(u.UID, u.Role) || u.Status != "active" {
					continue
				}
				if _, dup := seen[u.UID]; dup {
					continue
				}
				seen[u.UID] = struct{}{}
				recipientUIDs = append(recipientUIDs, u.UID)
			}
		}
		for _, uid := range recipientUIDs {
			if _, err := s.SendServiceNotification(r.Context(), uid, annTitle, strings.TrimSpace(req.Text), req.ShowBanner); err == nil {
				sentUsers++
			}
		}
	}

	s.recordAdminAction(r, "send_announcement", "system", req.GroupID, map[string]any{
		"delivery_mode": mode,
		"sent_groups":   sentGroups,
		"sent_users":    sentUsers,
		"show_banner":   req.ShowBanner,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"delivery_mode": mode,
		"sent_groups":   sentGroups,
		"sent_users":    sentUsers,
	})
}

func (s *Server) handleAdminSearchMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	fromUID := r.URL.Query().Get("from_uid")
	channelID := r.URL.Query().Get("channel_id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	msgs, total, err := s.store.SearchAllMessagesPaginated(r.Context(), q, fromUID, channelID, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"total":    total,
		"limit":    limit,
		"offset":   offset,
	})
}

func (s *Server) handleAdminAuditLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	action := strings.TrimSpace(r.URL.Query().Get("action"))
	logs, total, err := s.store.ListAdminAuditLogsPaginated(r.Context(), q, action, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logs":   logs,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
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

// handleAdminPushStatus serves GET /api/v1/admin/push/status with zero secret values (R19-M2).
func (s *Server) handleAdminPushStatus(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.CountPushDeviceTokensByType(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	byType := make(map[string]int, len(counts))
	totalTokens := 0
	for tt, cnt := range counts {
		byType[strconv.Itoa(tt)] = cnt
		totalTokens += cnt
	}
	apnsAlertDevices := counts[apnsTokenTypeAlert]
	apnsVoIPDevices := counts[apnsTokenTypeVoIP]
	androidDevices := counts[2] + counts[7] + counts[13]
	apnsEnabled := s.apnsSender != nil
	apnsBundleID := strings.TrimSpace(s.cfg.APNSBundleID)
	apnsSandbox := s.cfg.APNSSandbox
	if s.apnsSender != nil {
		apnsBundleID = s.apnsSender.bundleID
		apnsSandbox = s.apnsSender.sandbox
	}
	webPushDevices, _ := s.store.CountWebPushSubscriptions(r.Context())
	androidEnabled := s.androidPushSender != nil
	writeJSON(w, http.StatusOK, map[string]any{
		"apns_enabled":         apnsEnabled,
		"apns_bundle_id":       apnsBundleID,
		"apns_sandbox":         apnsSandbox,
		"apns_alert_devices":   apnsAlertDevices,
		"apns_voip_devices":    apnsVoIPDevices,
		"webpush_enabled":      s.webPushEnabled(r.Context()),
		"webpush_devices":      webPushDevices,
		"android_enabled":      androidEnabled,
		"android_oem_enabled":  androidEnabled,
		"android_devices":      androidDevices,
		"token_counts_by_type": byType,
		"total_tokens":         totalTokens,
		"total_devices":        totalTokens + webPushDevices,
	})
}

// handleAdminPushTest serves POST /api/v1/admin/push/test to send a diagnostic test push (R19-M2).
func (s *Server) handleAdminPushTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UID       string `json:"uid"`
		TargetUID string `json:"target_uid"`
		Username  string `json:"username"`
		Title     string `json:"title"`
		Body      string `json:"body"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	rawTarget := strings.TrimSpace(req.UID)
	if rawTarget == "" {
		rawTarget = strings.TrimSpace(req.TargetUID)
	}
	if rawTarget == "" {
		rawTarget = strings.TrimSpace(req.Username)
	}
	if rawTarget == "" {
		writeErr(w, http.StatusBadRequest, "目标账号不能为空")
		return
	}
	targetUser, err := s.store.GetUserByUID(r.Context(), rawTarget)
	if err != nil || targetUser == nil {
		targetUser, err = s.store.GetUserByUsername(r.Context(), strings.TrimPrefix(rawTarget, "@"))
	}
	if err != nil || targetUser == nil {
		writeErr(w, http.StatusNotFound, "目标用户不存在")
		return
	}
	uid := targetUser.UID
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "发电报推送测试"
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		body = "这是一条来自管理后台的测试通知"
	}

	userTokens, _ := s.store.ListPushDeviceTokens(r.Context(), uid)
	registeredByType := map[string]int{}
	for _, t := range userTokens {
		k := strconv.Itoa(t.TokenType)
		registeredByType[k]++
	}

	apnsAttempted := 0
	apnsDelivered := 0
	apnsErrors := make([]string, 0)
	if s.apnsSender != nil {
		recipientTGID := s.resolveTGUserID(r.Context(), uid)
		unread, _ := s.store.CountUserTotalUnread(r.Context(), uid)
		if unread <= 0 {
			unread = 1
		}
		for _, tok := range userTokens {
			if tok.TokenType != apnsTokenTypeAlert || strings.TrimSpace(tok.Token) == "" {
				continue
			}
			apnsAttempted++
			err := s.apnsSender.SendMessageAlertPush(r.Context(), tok.Token, tok.AppSandbox, APNSMessageAlert{
				Title:         title,
				Body:          body,
				IsGroup:       false,
				PeerTGID:      777000,
				TGMsgID:       0,
				RecipientTGID: recipientTGID,
				Badge:         unread,
				ThreadID:      "admin_test_push",
			})
			if err != nil {
				apnsErrors = append(apnsErrors, err.Error())
				var apnsErr *APNSError
				if errors.As(err, &apnsErr) && apnsErr.ShouldRemoveToken() {
					_ = s.store.DeletePushDeviceToken(r.Context(), uid, tok.TokenType, tok.Token)
				}
			} else {
				apnsDelivered++
			}
		}
	}

	webPushAttempted := 0
	if subs, subErr := s.store.ListWebPushSubscriptions(r.Context(), uid); subErr == nil && len(subs) > 0 {
		webPushAttempted = len(subs)
		if s.webPushEnabled(r.Context()) {
			s.NotifyWebPushMessageWithOptions(r.Context(), "sys_777000", uid, models.ChannelTypePerson, title, body, false)
		}
	}

	s.recordAdminAction(r, "test_push", "user", uid, map[string]any{
		"apns_attempted":    apnsAttempted,
		"apns_delivered":    apnsDelivered,
		"webpush_attempted": webPushAttempted,
	})
	summaryMsg := fmt.Sprintf("测试推送已执行：APNs 尝试 %d / 成功 %d，WebPush 尝试 %d（已登记设备 %d）", apnsAttempted, apnsDelivered, webPushAttempted, len(userTokens))
	if s.apnsSender == nil {
		summaryMsg += "；当前未配置 APNs .p8 私钥"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                        true,
		"message":                   summaryMsg,
		"uid":                       uid,
		"apns_enabled":              s.apnsSender != nil,
		"apns_attempted":            apnsAttempted,
		"apns_delivered":            apnsDelivered,
		"apns_errors":               apnsErrors,
		"webpush_enabled":           s.webPushEnabled(r.Context()),
		"webpush_attempted":         webPushAttempted,
		"android_oem_enabled":       s.androidPushSender != nil,
		"registered_tokens_by_type": registeredByType,
	})
}
