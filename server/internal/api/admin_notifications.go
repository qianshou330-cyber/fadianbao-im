package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"fadianbao/server/internal/models"
)

type adminNotificationTargetReq struct {
	TargetMode           string   `json:"target_mode"` // all | keyword | uids
	Keyword              string   `json:"keyword"`
	RemarkOnly           bool     `json:"remark_only"`
	IncludeMemberRemarks bool     `json:"include_member_remarks"`
	UIDs                 []string `json:"uids"`
	ExcludeUIDs          []string `json:"exclude_uids"`
	Limit                int      `json:"limit"`
}

func normalizeNotificationTargetMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "keyword", "search", "filter":
		return "keyword"
	case "uids", "selected", "manual":
		return "uids"
	default:
		return "all"
	}
}

func (s *Server) resolveNotificationRecipients(ctx context.Context, req adminNotificationTargetReq) ([]models.AdminUserCRMRow, string, error) {
	mode := normalizeNotificationTargetMode(req.TargetMode)
	exclude := make(map[string]struct{}, len(req.ExcludeUIDs))
	for _, u := range req.ExcludeUIDs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			exclude[trimmed] = struct{}{}
		}
	}

	filter := models.AdminUserCRMFilter{
		Status: "active",
		Limit:  0, // fetch all matching active accounts
	}
	switch mode {
	case "keyword":
		filter.Q = strings.TrimSpace(req.Keyword)
		filter.RemarkOnly = req.RemarkOnly
		filter.IncludeMemberRemarks = req.IncludeMemberRemarks
	case "uids":
		cleanUIDs := make([]string, 0, len(req.UIDs))
		for _, u := range req.UIDs {
			if trimmed := strings.TrimSpace(u); trimmed != "" {
				cleanUIDs = append(cleanUIDs, trimmed)
			}
		}
		if len(cleanUIDs) == 0 {
			return []models.AdminUserCRMRow{}, mode, nil
		}
		filter.UIDs = cleanUIDs
	}

	rows, _, err := s.store.SearchAdminUsersCRM(ctx, filter)
	if err != nil {
		return nil, mode, err
	}

	matched := make([]models.AdminUserCRMRow, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.UID == "" || models.IsSystemUser(row.UID, row.Role) {
			continue
		}
		if row.Status != "active" {
			continue
		}
		if _, excluded := exclude[row.UID]; excluded {
			continue
		}
		if _, dup := seen[row.UID]; dup {
			continue
		}
		seen[row.UID] = struct{}{}
		matched = append(matched, row)
	}
	return matched, mode, nil
}

// handleAdminPreviewNotification serves POST /api/v1/admin/notifications/preview.
func (s *Server) handleAdminPreviewNotification(w http.ResponseWriter, r *http.Request) {
	var req adminNotificationTargetReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	matched, mode, err := s.resolveNotificationRecipients(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	previewLim := req.Limit
	if previewLim <= 0 {
		previewLim = 200
	}
	if previewLim > 1000 {
		previewLim = 1000
	}
	users := matched
	if len(users) > previewLim {
		users = users[:previewLim]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"target_mode": mode,
		"total":       len(matched),
		"users":       users,
	})
}

// handleAdminSendNotification serves POST /api/v1/admin/notifications/send.
func (s *Server) handleAdminSendNotification(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		adminNotificationTargetReq
		Title        string `json:"title"`
		Text         string `json:"text"`
		Body         string `json:"body"`
		ShowBanner   bool   `json:"show_banner"`
		DeliveryMode string `json:"delivery_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	title := strings.TrimSpace(req.Title)
	body := strings.TrimSpace(req.Text)
	if body == "" {
		body = strings.TrimSpace(req.Body)
	}
	if body == "" {
		writeErr(w, http.StatusBadRequest, "通知正文不能为空")
		return
	}
	if title == "" {
		title = "发电报官方通知"
	}
	deliveryMode := strings.ToLower(strings.TrimSpace(req.DeliveryMode))
	if deliveryMode == "" {
		deliveryMode = "service_777000"
	}

	matched, mode, err := s.resolveNotificationRecipients(r.Context(), req.adminNotificationTargetReq)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var sentCount int64
	var failedCount int64
	if len(matched) > 0 {
		workers := 8
		if len(matched) < workers {
			workers = len(matched)
		}
		jobs := make(chan models.AdminUserCRMRow, len(matched))
		for _, row := range matched {
			jobs <- row
		}
		close(jobs)

		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for row := range jobs {
					if _, sendErr := s.SendServiceNotification(r.Context(), row.UID, title, body, req.ShowBanner); sendErr == nil {
						atomic.AddInt64(&sentCount, 1)
					} else {
						atomic.AddInt64(&failedCount, 1)
					}
				}
			}()
		}
		wg.Wait()
	}

	previewCap := len(matched)
	if previewCap > 20 {
		previewCap = 20
	}
	preview := make([]map[string]any, 0, previewCap)
	for i := 0; i < previewCap; i++ {
		u := matched[i]
		preview = append(preview, map[string]any{
			"uid":          u.UID,
			"username":     u.Username,
			"nickname":     u.Nickname,
			"admin_remark": u.AdminRemark,
		})
	}
	previewBytes, _ := json.Marshal(preview)

	adminUID := ""
	adminUsername := ""
	if claims != nil {
		adminUID = claims.UID
		adminUsername = claims.Username
	}
	task := &models.AdminNotificationTask{
		ID:                   "ntf_" + randomHex(8),
		AdminUID:             adminUID,
		AdminUsername:        adminUsername,
		TargetMode:           mode,
		Keyword:              strings.TrimSpace(req.Keyword),
		RemarkOnly:           req.RemarkOnly,
		DeliveryMode:         deliveryMode,
		Title:                title,
		Body:                 body,
		ShowBanner:           req.ShowBanner,
		MatchedCount:         len(matched),
		SentCount:            int(sentCount),
		FailedCount:          int(failedCount),
		RecipientPreviewJSON: string(previewBytes),
	}
	if err := s.store.CreateAdminNotificationTask(r.Context(), task); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "send_official_notification", "notification_task", task.ID, map[string]any{
		"target_mode":   task.TargetMode,
		"keyword":       task.Keyword,
		"remark_only":   task.RemarkOnly,
		"matched_count": task.MatchedCount,
		"sent_count":    task.SentCount,
		"failed_count":  task.FailedCount,
		"show_banner":   task.ShowBanner,
		"title":         task.Title,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"task": task,
	})
}

// handleAdminNotificationHistory serves GET /api/v1/admin/notifications/history.
func (s *Server) handleAdminNotificationHistory(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	tasks, err := s.store.ListAdminNotificationTasks(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if tasks == nil {
		tasks = []models.AdminNotificationTask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"tasks": tasks,
	})
}
