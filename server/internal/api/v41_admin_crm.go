package api

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

func (s *Server) mountAdminV41Routes(ar chi.Router) {
	ar.Get("/api/v1/admin/users/export", s.handleAdminExportUsers)
	ar.Post("/api/v1/admin/users/batch", s.handleAdminBatchUsers)
}

func parseBoolQuery(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "true" || v == "1" || v == "yes"
}

func parseAdminCRMFilterFromQuery(r *http.Request) models.AdminUserCRMFilter {
	q := r.URL.Query()
	var uids []string
	if rawUIDs := strings.TrimSpace(q.Get("uids")); rawUIDs != "" {
		for _, part := range strings.Split(rawUIDs, ",") {
			if p := strings.TrimSpace(part); p != "" {
				uids = append(uids, p)
			}
		}
	}
	return models.AdminUserCRMFilter{
		Q:                    strings.TrimSpace(q.Get("q")),
		Role:                 strings.TrimSpace(q.Get("role")),
		Status:               strings.TrimSpace(q.Get("status")),
		RemarkOnly:           parseBoolQuery(q.Get("remark_only")),
		IncludeMemberRemarks: parseBoolQuery(q.Get("include_member_remarks")),
		UIDs:                 uids,
	}
}

// handleAdminListUsersCRM serves GET /api/v1/admin/users with multi-keyword CRM search,
// status/role/remark filters, pagination, and aggregated staff_remarks.
func (s *Server) handleAdminListUsersCRM(w http.ResponseWriter, r *http.Request) {
	filter := parseAdminCRMFilterFromQuery(r)
	page, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page")))
	if page <= 0 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page_size")))
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}
	filter.Limit = pageSize
	filter.Offset = (page - 1) * pageSize

	rows, total, err := s.store.SearchAdminUsersCRM(r.Context(), filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range rows {
		rows[i].Online = s.isUserOnline(rows[i].UID)
		if models.IsAdminRole(rows[i].Role) {
			if inv, err := s.store.EnsureAdminInviteCode(r.Context(), rows[i].UID); err == nil && inv != nil {
				rows[i].PersonalInviteCode = inv.Code
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users":     rows,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func sanitizeCSVCell(cell string) string {
	return sanitizeSpreadsheetFormula(cell)
}

var adminExportHeaders = []string{
	"UID",
	"用户名",
	"用户名已锁定",
	"手机号",
	"昵称",
	"角色",
	"账号状态",
	"禁言截止时间",
	"禁言原因",
	"后台备注",
	"客服/管理员备注汇总(备注人: 备注名 | 备注栏)",
	"邀请码",
	"邀请人UID",
	"注册时间",
	"最后上线",
}

func formatAdminExportRole(role string) string {
	switch role {
	case models.RoleSuperAdmin:
		return "超级管理员"
	case models.RoleAdmin:
		return "管理员"
	default:
		return "普通成员"
	}
}

func formatAdminExportStatus(status string) string {
	switch status {
	case models.UserStatusFrozen:
		return "已冻结"
	case "disabled":
		return "已停用"
	default:
		return "正常"
	}
}

func formatAdminExportTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatAdminExportMuteUntil(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	if t.Year() >= 9999 {
		return "永久禁言"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatStaffRemarksSummary(remarks []models.StaffRemark) string {
	if len(remarks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(remarks))
	for _, sr := range remarks {
		author := strings.TrimSpace(sr.AuthorNickname)
		if author == "" {
			author = strings.TrimSpace(sr.AuthorUsername)
		}
		if author == "" {
			author = sr.AuthorUID
		}
		parts = append(parts, fmt.Sprintf("%s: %s | %s", author, sr.Remark, sr.Note))
	}
	return strings.Join(parts, "; ")
}

func adminRowToExportCells(row models.AdminUserCRMRow) []string {
	lockText := "可修改"
	if row.UsernameLocked {
		lockText = "已锁定"
	}
	return []string{
		row.UID,
		row.Username,
		lockText,
		row.Phone,
		row.Nickname,
		formatAdminExportRole(row.Role),
		formatAdminExportStatus(row.Status),
		formatAdminExportMuteUntil(row.MutedUntil),
		row.MutedReason,
		row.AdminRemark,
		formatStaffRemarksSummary(row.StaffRemarks),
		row.InvitedByCode,
		row.InvitedByUID,
		row.CreatedAt.UTC().Format(time.RFC3339),
		formatAdminExportTime(row.LastSeenAt),
	}
}

// handleAdminExportUsers serves GET /api/v1/admin/users/export?format=csv|xlsx&...
// with zero 200-row cap, UTF-8 BOM CSV and spec-compliant pure-Go XLSX.
func (s *Server) handleAdminExportUsers(w http.ResponseWriter, r *http.Request) {
	filter := parseAdminCRMFilterFromQuery(r)
	filter.Limit = 0 // Export all matching users (no 200 cap)
	filter.Offset = 0

	rows, _, err := s.store.SearchAdminUsersCRM(r.Context(), filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	tableRows := make([][]string, len(rows))
	for i, row := range rows {
		tableRows[i] = adminRowToExportCells(row)
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}
	tsTag := time.Now().UTC().Format("20060102_150405")

	s.recordAdminAction(r, "export_users", "user", format, map[string]any{
		"format": format,
		"q":      filter.Q,
		"count":  len(rows),
	})

	if format == "xlsx" {
		var buf bytes.Buffer
		if err := writeXLSX(&buf, "用户CRM导出", adminExportHeaders, tableRows); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="fadianbao_users_%s.xlsx"`, tsTag))
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
		return
	}

	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM for Excel Chinese compatibility
	cw := csv.NewWriter(&buf)
	_ = cw.Write(adminExportHeaders)
	for _, tr := range tableRows {
		safeRow := make([]string, len(tr))
		for j, cell := range tr {
			safeRow[j] = sanitizeCSVCell(cell)
		}
		_ = cw.Write(safeRow)
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="fadianbao_users_%s.csv"`, tsTag))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// handleAdminBatchUsers serves POST /api/v1/admin/users/batch supporting both
// select_mode "uids" and "filter", skipping super_admin and acting admin, and
// recording every batch operation into admin_audit_logs.
func (s *Server) handleAdminBatchUsers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		SelectMode string                    `json:"select_mode"`
		UIDs       []string                  `json:"uids"`
		Filter     models.AdminUserCRMFilter `json:"filter"`
		Action     string                    `json:"action"`
		Params     struct {
			DurationMinutes int    `json:"duration_minutes"`
			Permanent       bool   `json:"permanent"`
			Reason          string `json:"reason"`
			Scope           string `json:"scope"`
			KeepAudit       *bool  `json:"keep_audit"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "mute", "unmute", "freeze", "unfreeze", "clear_history", "lock_username", "unlock_username", "kick":
	default:
		writeErr(w, http.StatusBadRequest, "不支持的批量操作类型")
		return
	}

	// Resolve target user records based on select_mode.
	var candidates []*models.User
	seen := make(map[string]struct{})
	if strings.EqualFold(strings.TrimSpace(req.SelectMode), "filter") {
		req.Filter.Limit = 0
		req.Filter.Offset = 0
		rows, _, err := s.store.SearchAdminUsersCRM(r.Context(), req.Filter)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, row := range rows {
			if _, dup := seen[row.UID]; dup {
				continue
			}
			seen[row.UID] = struct{}{}
			if u, err := s.store.GetUserByUID(r.Context(), row.UID); err == nil && u != nil {
				candidates = append(candidates, u)
			}
		}
	} else {
		for _, uid := range req.UIDs {
			uid = strings.TrimSpace(uid)
			if uid == "" {
				continue
			}
			if _, dup := seen[uid]; dup {
				continue
			}
			seen[uid] = struct{}{}
			if u, err := s.store.GetUserByUID(r.Context(), uid); err == nil && u != nil {
				candidates = append(candidates, u)
			}
		}
	}

	type skippedItem struct {
		UID    string `json:"uid"`
		Reason string `json:"reason"`
	}
	skipped := make([]skippedItem, 0)
	eligible := make([]*models.User, 0, len(candidates))
	eligibleUIDs := make([]string, 0, len(candidates))

	for _, u := range candidates {
		if models.IsSystemUser(u.UID, u.Role) {
			skipped = append(skipped, skippedItem{UID: u.UID, Reason: "不能对官方系统服务通知账号执行批量操作"})
			continue
		}
		if u.Role == models.RoleSuperAdmin {
			skipped = append(skipped, skippedItem{UID: u.UID, Reason: "不能对超级管理员执行批量操作"})
			continue
		}
		if u.Role == models.RoleAdmin && (claims == nil || claims.Role != models.RoleSuperAdmin) {
			skipped = append(skipped, skippedItem{UID: u.UID, Reason: "普通管理员无权对其他管理员执行批量操作"})
			continue
		}
		if claims != nil && u.UID == claims.UID {
			skipped = append(skipped, skippedItem{UID: u.UID, Reason: "不能对自己执行批量操作"})
			continue
		}
		eligible = append(eligible, u)
		eligibleUIDs = append(eligibleUIDs, u.UID)
	}

	matched := len(candidates)
	affected := 0

	switch action {
	case "mute":
		var until time.Time
		if req.Params.Permanent {
			until = models.PermanentMuteUntil
		} else {
			mins := req.Params.DurationMinutes
			if mins <= 0 {
				mins = 1440
			}
			until = time.Now().UTC().Add(time.Duration(mins) * time.Minute)
		}
		n, err := s.store.BatchSetUserMute(r.Context(), eligibleUIDs, &until, req.Params.Reason)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			s.notifyAuthCacheInvalidateUser(uid)
		}
		s.pushUserMutedEvents(eligibleUIDs, &until, req.Params.Reason)
		reasonText := strings.TrimSpace(req.Params.Reason)
		if reasonText == "" {
			reasonText = "违反社区管理规范"
		}
		durLabel := FormatMuteDurationCN(&until, time.Now().UTC())
		for _, uid := range eligibleUIDs {
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"账号禁言通知",
				fmt.Sprintf("您的账号已被管理员禁言。\n禁言时长：%s\n禁言原因：%s\n\n禁言期间暂无法发送消息，如有疑问请联系管理员。", durLabel, reasonText),
				false,
			)
		}

	case "unmute":
		n, err := s.store.BatchSetUserMute(r.Context(), eligibleUIDs, nil, "")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			s.notifyAuthCacheInvalidateUser(uid)
		}
		s.pushUserMutedEvents(eligibleUIDs, nil, "")
		for _, uid := range eligibleUIDs {
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"账号已解除禁言",
				"您的账号禁言限制已被管理员解除，现在可以正常发送消息。",
				false,
			)
		}

	case "freeze":
		n, err := s.store.BatchSetUserStatus(r.Context(), eligibleUIDs, models.UserStatusFrozen, req.Params.Reason)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			_ = s.store.RevokeAllUserSessions(r.Context(), uid)
			s.notifyAuthCacheInvalidateUser(uid)
			if s.hub != nil {
				s.hub.KickUser(uid, "account_frozen_by_admin")
			}
			_ = s.store.DeleteMTProtoKeysByUser(r.Context(), uid)
		}

	case "unfreeze":
		n, err := s.store.BatchSetUserStatus(r.Context(), eligibleUIDs, "active", "")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			s.notifyAuthCacheInvalidateUser(uid)
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"账号已解冻恢复",
				"您的账号已被管理员恢复为正常状态，现可正常使用发电报全部功能。",
				false,
			)
		}

	case "lock_username":
		n, err := s.store.BatchSetUsernameLock(r.Context(), eligibleUIDs, true)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			s.notifyAuthCacheInvalidateUser(uid)
		}
		s.notifyUsersConfigChanged(eligibleUIDs)

	case "unlock_username":
		n, err := s.store.BatchSetUsernameLock(r.Context(), eligibleUIDs, false)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = n
		for _, uid := range eligibleUIDs {
			s.notifyAuthCacheInvalidateUser(uid)
		}
		s.notifyUsersConfigChanged(eligibleUIDs)
		for _, uid := range eligibleUIDs {
			_, _ = s.SendServiceNotification(
				r.Context(),
				uid,
				"用户名已解锁",
				"管理员已为您解除用户名锁定限制，您现在可以前往「设置 → 编辑资料」重新设置用户名。",
				false,
			)
		}

	case "kick":
		for _, uid := range eligibleUIDs {
			_ = s.store.RevokeAllUserSessions(r.Context(), uid)
			s.notifyAuthCacheInvalidateUser(uid)
			if s.hub != nil {
				s.hub.KickUser(uid, "kicked_by_admin")
			}
			_ = s.store.DeleteMTProtoKeysByUser(r.Context(), uid)
			affected++
		}

	case "clear_history":
		scope := strings.ToLower(strings.TrimSpace(req.Params.Scope))
		if scope != "private" && scope != "group" {
			scope = "all"
		}
		keepAudit := true
		if req.Params.KeepAudit != nil {
			keepAudit = *req.Params.KeepAudit
		}
		clearedBy := ""
		if claims != nil {
			clearedBy = claims.UID
		}
		clearedChannels, err := s.store.BatchClearUserChatHistory(r.Context(), eligibleUIDs, scope, keepAudit, clearedBy, req.Params.Reason)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		affected = len(eligibleUIDs)
		s.broadcastHistoryCleared(clearedChannels, scope)
	}

	s.recordAdminAction(r, "batch_"+action, "user", req.SelectMode, map[string]any{
		"action":   action,
		"mode":     req.SelectMode,
		"q":        req.Filter.Q,
		"matched":  matched,
		"affected": affected,
		"skipped":  len(skipped),
		"scope":    req.Params.Scope,
		"reason":   req.Params.Reason,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"action":   action,
		"matched":  matched,
		"affected": affected,
		"skipped":  skipped,
	})
}

func (s *Server) pushUserMutedEvents(uids []string, mutedUntil *time.Time, reason string) {
	if s.hub == nil || len(uids) == 0 {
		return
	}
	var untilVal any
	if mutedUntil != nil {
		untilVal = mutedUntil.UTC().Format(time.RFC3339)
	}
	payload, _ := json.Marshal(map[string]any{
		"muted_until": untilVal,
		"reason":      strings.TrimSpace(reason),
	})
	nowMS := time.Now().UnixMilli()
	for _, uid := range uids {
		s.hub.PushToUIDs([]string{uid}, wshub.Event{
			Type:      "user.muted",
			TargetUID: uid,
			Payload:   payload,
			Timestamp: nowMS,
		})
	}
}

func (s *Server) notifyUsersConfigChanged(uids []string) {
	if s.hub == nil || len(uids) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{"username_lock_changed": true})
	s.hub.PushToUIDs(uids, wshub.Event{
		Type:      "config.updated",
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (s *Server) broadcastHistoryCleared(channels []models.ClearedChannel, scope string) {
	if s.hub == nil || len(channels) == 0 {
		return
	}
	nowMS := time.Now().UnixMilli()
	for _, ch := range channels {
		if ch.ChannelType == models.ChannelTypePerson {
			var uidA, uidB string
			if strings.HasPrefix(ch.ChannelID, "p:") {
				parts := strings.Split(ch.ChannelID, ":")
				if len(parts) == 3 {
					uidA, uidB = parts[1], parts[2]
				}
			}
			for _, participant := range ch.Participants {
				peerUID := ""
				if participant == uidA {
					peerUID = uidB
				} else if participant == uidB {
					peerUID = uidA
				}
				viewChannelID := peerUID
				if viewChannelID == "" {
					viewChannelID = ch.ChannelID
				}
				payload, _ := json.Marshal(map[string]any{
					"channel_id":       viewChannelID,
					"audit_channel_id": ch.ChannelID,
					"channel_type":     models.ChannelTypePerson,
					"peer_uid":         peerUID,
					"scope":            scope,
					"message_ids":      ch.MessageIDs,
					"clear_all":        ch.ClearAll,
				})
				s.hub.PushToUIDs([]string{participant}, wshub.Event{
					Type:        "history.cleared",
					ChannelID:   viewChannelID,
					ChannelType: models.ChannelTypePerson,
					TargetUID:   participant,
					Payload:     payload,
					Timestamp:   nowMS,
				})
			}
			continue
		}

		// Group channel: notify every participant in the group.
		payload, _ := json.Marshal(map[string]any{
			"channel_id":   ch.ChannelID,
			"channel_type": models.ChannelTypeGroup,
			"peer_uid":     "",
			"scope":        scope,
			"message_ids":  ch.MessageIDs,
			"clear_all":    ch.ClearAll,
		})
		s.hub.PushToUIDs(ch.Participants, wshub.Event{
			Type:        "history.cleared",
			ChannelID:   ch.ChannelID,
			ChannelType: models.ChannelTypeGroup,
			Payload:     payload,
			Timestamp:   nowMS,
		})
	}
}
