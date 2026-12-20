package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

var cstLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}()

// SanitizeDeviceDisplay scrubs raw technical runtime/SDK strings (go1.*, linux, Go-http-client,
// curl, python, okhttp, n/a, mtproto, unknown, unknownAndroid, SDK built for, Virtual Machine)
// into clean, user-facing device and system labels for 777000 alerts and Devices lists.
func SanitizeDeviceDisplay(device, system, platform string) (cleanDevice, cleanSystem string) {
	scrubToken := func(raw string) string {
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		low := strings.ToLower(s)
		if low == "unknown" || low == "n/a" || low == "na" || low == "none" || low == "mtproto" {
			return ""
		}
		if strings.HasPrefix(low, "unknownandroid") {
			s = "Android " + strings.TrimSpace(s[len("unknownandroid"):])
			low = strings.ToLower(s)
		} else if strings.HasPrefix(low, "unknown ") {
			s = strings.TrimSpace(s[len("unknown "):])
			low = strings.ToLower(s)
		}
		s = strings.Join(strings.Fields(s), " ")
		low = strings.ToLower(s)
		if strings.Contains(low, "android sdk built for") || strings.Contains(low, "sdk built for") {
			return "Android 设备"
		}
		if strings.Contains(low, "virtual machine") || strings.Contains(low, "vmware") || strings.Contains(low, "qemu") {
			return "桌面设备"
		}
		for _, bad := range []string{"go-http-client", "curl/", "python-requests", "python-urllib", "okhttp", "postmanruntime", "headlesschrome"} {
			if strings.Contains(low, bad) {
				return ""
			}
		}
		if strings.HasPrefix(low, "go1.") || strings.HasPrefix(low, "go2.") || low == "curl" || low == "python" {
			return ""
		}
		// Strip embedded "(go1.xx)" or "go1.xx" runtime suffixes
		if idx := strings.Index(low, "go1."); idx >= 0 {
			s = strings.TrimSpace(strings.TrimRight(s[:idx], "(-/ "))
			low = strings.ToLower(s)
		}
		if low == "linux" || low == "darwin" || low == "amd64" || low == "arm64" {
			return ""
		}
		return s
	}

	pLow := strings.ToLower(strings.TrimSpace(platform))
	cleanDevice = scrubToken(device)
	cleanSystem = scrubToken(system)

	// Map bare platform hints if device/system were scrubbed out
	platformLabel := func() string {
		switch {
		case strings.Contains(pLow, "ios") || strings.Contains(strings.ToLower(system), "ios") || strings.Contains(strings.ToLower(device), "iphone") || strings.Contains(strings.ToLower(device), "ipad"):
			return "iOS"
		case strings.Contains(pLow, "android") || strings.Contains(strings.ToLower(system), "android") || strings.Contains(strings.ToLower(system), "sdk") || strings.Contains(strings.ToLower(device), "android"):
			return "Android"
		case strings.Contains(pLow, "win") || strings.Contains(strings.ToLower(system), "win"):
			return "Windows"
		case strings.Contains(pLow, "mac") || strings.Contains(strings.ToLower(system), "mac") || strings.Contains(strings.ToLower(system), "darwin"):
			return "macOS"
		case strings.Contains(pLow, "web"):
			return "网页端"
		default:
			return ""
		}
	}()

	if cleanDevice == "" {
		switch platformLabel {
		case "iOS":
			cleanDevice = "iOS 设备"
		case "Android":
			cleanDevice = "Android 设备"
		case "Windows":
			cleanDevice = "Windows 电脑"
		case "macOS":
			cleanDevice = "Mac 电脑"
		case "网页端":
			cleanDevice = "发电报网页端"
		default:
			cleanDevice = "发电报客户端"
		}
	}
	if cleanSystem == "" && platformLabel != "" && !strings.Contains(strings.ToLower(cleanDevice), strings.ToLower(platformLabel)) {
		cleanSystem = platformLabel
	}
	return cleanDevice, cleanSystem
}

// FormatLoginAlert builds the official Simplified Chinese new-device login notification
// for UID 777000 ("发电报 服务通知"). By security policy, client IP addresses are NEVER exposed;
// the connection field always displays "安全加密连接".
func FormatLoginAlert(deviceModel, systemVersion string, at time.Time) (string, string) {
	if at.IsZero() {
		at = time.Now()
	}
	ts := at.In(cstLocation).Format("2006年01月02日 15:04:05 (北京时间)")
	dev, sys := SanitizeDeviceDisplay(deviceModel, systemVersion, "")
	var deviceLine string
	switch {
	case dev != "" && sys != "" && !strings.Contains(strings.ToLower(dev), strings.ToLower(sys)):
		deviceLine = dev + " (" + sys + ")"
	case dev != "":
		deviceLine = dev
	case sys != "":
		deviceLine = sys
	default:
		deviceLine = "发电报客户端"
	}
	title := "新设备登录提醒"
	body := fmt.Sprintf(
		"您的发电报账号刚刚在新设备上登录。\n登录时间：%s\n设备信息：%s\n连接方式：安全加密连接\n\n如非本人操作，请立即前往「设置 → 设备」下线该设备并修改登录密码。",
		ts,
		deviceLine,
	)
	return title, body
}

// FormatMuteDurationCN formats a mute expiration timestamp into Simplified Chinese.
func FormatMuteDurationCN(until *time.Time, now time.Time) string {
	if until == nil {
		return "已解除"
	}
	if until.Year() >= 2090 || until.Sub(now) >= 365*10*24*time.Hour {
		return "永久禁言"
	}
	d := until.Sub(now)
	if d <= 0 {
		return "1 分钟"
	}
	mins := int((d + 30*time.Second) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	if mins < 60 {
		return fmt.Sprintf("%d 分钟", mins)
	}
	hours := mins / 60
	if hours < 24 {
		return fmt.Sprintf("%d 小时", hours)
	}
	days := (hours + 12) / 24
	if days < 1 {
		days = 1
	}
	return fmt.Sprintf("%d 天", days)
}

// EnsureSystemServiceUser guarantees canonical user sys_777000 ("发电报") exists in store.
func (s *Server) EnsureSystemServiceUser(ctx context.Context) {
	if s.store == nil {
		return
	}
	if u, err := s.store.GetUserByUID(ctx, models.SystemServiceUID); err == nil && u != nil {
		return
	}
	err := s.store.CreateUser(ctx, &models.User{
		UID:            models.SystemServiceUID,
		Username:       models.SystemServiceUsername,
		UsernameLocked: true,
		Nickname:       models.SystemServiceNickname,
		Bio:            "发电报官方安全与系统服务通知（只读）",
		PasswordHash:   "!system_locked!",
		Role:           models.RoleSystem,
		Status:         "active",
		OnlinePrivacy:  "nobody",
	})
	if err != nil && !errors.Is(err, store.ErrConflict) {
		// Best-effort; ignore duplicate races.
		_ = err
	}
}

// SendServiceNotification persists a canonical DM from sys_777000 ("发电报") to targetUID,
// fans it out in real time via WebSocket + MTProto UpdateNewMessage (and optional popup banner),
// and triggers asynchronous Web Push delivery.
func (s *Server) SendServiceNotification(ctx context.Context, targetUID, title, body string, showBanner bool) (*models.AuditMessage, error) {
	targetUID = strings.TrimSpace(targetUID)
	if targetUID == "" || models.IsSystemUser(targetUID, "") {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.EnsureSystemServiceUser(ctx)

	cleanTitle := strings.TrimSpace(title)
	cleanBody := strings.TrimSpace(body)
	if cleanTitle == "" && cleanBody == "" {
		return nil, errors.New("service notification content is empty")
	}
	fullText := cleanBody
	if cleanTitle != "" && cleanBody != "" {
		fullText = fmt.Sprintf("【%s】\n%s", cleanTitle, cleanBody)
	} else if cleanTitle != "" {
		fullText = cleanTitle
	}

	if IsOTPServiceNotification(cleanTitle, cleanBody) {
		showBanner = false
	}

	now := time.Now().UTC()
	msgID := "svc_" + randomHex(8)
	payloadMap := map[string]any{
		"message_id":    msgID,
		"from_uid":      models.SystemServiceUID,
		"from_name":     models.SystemServiceNickname,
		"type":          models.MsgTypeText,
		"msg_type":      models.MsgTypeText,
		"text":          fullText,
		"title":         cleanTitle,
		"service_notif": true,
		"show_banner":   showBanner,
		"sent_at":       now.Format(time.RFC3339),
		"created_at":    now.Format(time.RFC3339),
	}
	payloadBytes, _ := json.Marshal(payloadMap)

	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   canonicalPersonChannel(models.SystemServiceUID, targetUID),
		ChannelType: models.ChannelTypePerson,
		FromUID:     models.SystemServiceUID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(payloadBytes),
		CreatedAt:   now,
	}
	if err := s.store.SaveAuditMessage(ctx, audit); err != nil {
		return nil, err
	}
	if audit.TGMsgID > 0 {
		payloadMap["tg_msg_id"] = audit.TGMsgID
		if updatedBytes, mErr := json.Marshal(payloadMap); mErr == nil {
			payloadBytes = updatedBytes
			audit.PayloadJSON = string(updatedBytes)
		}
	}

	if s.hub != nil {
		_ = s.hub.SendMessage(ctx, models.SystemServiceUID, targetUID, models.ChannelTypePerson, payloadBytes)
		if showBanner {
			bannerPayload, _ := json.Marshal(map[string]any{
				"type":    "FDB_SERVICE_" + randomHex(4),
				"title":   cleanTitle,
				"message": fullText,
				"popup":   true,
			})
			s.hub.PushToUIDs([]string{targetUID}, wshub.Event{
				Type:      "service.banner",
				Payload:   bannerPayload,
				Timestamp: time.Now().UnixMilli(),
			})
		}
	}

	pushTitle := models.SystemServiceNickname
	pushBody := cleanBody
	if IsOTPServiceNotification(cleanTitle, cleanBody) {
		pushTitle = models.SystemServiceNickname + " · 登录验证码"
		pushBody = "收到一条登录验证码，点击查看"
	} else if cleanTitle != "" {
		pushTitle = models.SystemServiceNickname + " · " + cleanTitle
	}
	s.NotifyWebPushMessage(ctx, models.SystemServiceUID, targetUID, models.ChannelTypePerson, pushTitle, pushBody)
	s.NotifyMessageAPNs(ctx, models.SystemServiceUID, targetUID, models.ChannelTypePerson, audit.TGMsgID, pushTitle, pushBody)
	return audit, nil
}

// IsOTPServiceNotification reports whether a 777000 service notification carries a login or verification OTP code.
func IsOTPServiceNotification(title, body string) bool {
	titleLower := strings.ToLower(strings.TrimSpace(title))
	if strings.Contains(titleLower, "验证码") ||
		strings.Contains(titleLower, "登录码") ||
		strings.Contains(titleLower, "login code") ||
		strings.Contains(titleLower, "verification code") {
		return true
	}
	bodyLower := strings.ToLower(strings.TrimSpace(body))
	hasKeyword := strings.Contains(bodyLower, "验证码") ||
		strings.Contains(bodyLower, "登录码") ||
		strings.Contains(bodyLower, "login code") ||
		strings.Contains(bodyLower, "verification code")
	if !hasKeyword {
		return false
	}
	// Confirm presence of a 5..8 consecutive digit run so generic security reminders without an OTP are untouched.
	run := 0
	for i := 0; i < len(bodyLower); i++ {
		if bodyLower[i] >= '0' && bodyLower[i] <= '9' {
			run++
		} else {
			if run >= 5 && run <= 8 {
				return true
			}
			run = 0
		}
	}
	return run >= 5 && run <= 8
}

// pushAdminServiceNotice dispatches an Official 777000 Service Notification to all active admin accounts.
func (s *Server) pushAdminServiceNotice(ctx context.Context, title, body string, showBanner bool) int {
	if s.store == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	users, err := s.store.ListUsers(ctx, "", 10000)
	if err != nil {
		return 0
	}
	sent := 0
	for _, u := range users {
		if !models.IsAdminRole(u.Role) || u.Status != "active" || u.IsFrozen() {
			continue
		}
		if _, err := s.SendServiceNotification(ctx, u.UID, title, body, showBanner); err == nil {
			sent++
		}
	}
	return sent
}
