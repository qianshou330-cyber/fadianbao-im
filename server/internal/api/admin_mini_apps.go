package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

var (
	rxMiniAppSlug        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,47}$`)
	rxMiniAppBotUsername = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{2,31}$`)
	rxBrandingFilename   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,120}$`)
	rxSHA256Hex          = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func normalizePinnedSSLSHA256(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.ReplaceAll(v, ":", "")
	if v == "" {
		return "", nil
	}
	if !rxSHA256Hex.MatchString(v) {
		return "", errors.New("pinned_ssl_sha256 必须为空或 64 位十六进制 SHA-256 指纹")
	}
	return v, nil
}

// probeMiniAppLeafCertSHA256 connects to an HTTPS Mini App URL through the SSRF-safe dialer
// with a 5-second timeout and returns the lowercase 64-hex SHA-256 fingerprint of its leaf TLS certificate.
func (s *Server) probeMiniAppLeafCertSHA256(ctx context.Context, rawURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", errors.New("仅支持对 https:// 链接探测证书指纹")
	}
	host := parsed.Hostname()
	if host == "" {
		return "", errors.New("缺少有效主机名")
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := s.proxyDialContext(probeCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := probeCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true, // Intentional: pinning self-signed/enterprise leaf certs after admin opt-in.
	})
	if err := tlsConn.HandshakeContext(probeCtx); err != nil {
		return "", err
	}
	defer tlsConn.Close()
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return "", errors.New("对端未提供 TLS 证书")
	}
	sum := sha256.Sum256(state.PeerCertificates[0].Raw)
	return hex.EncodeToString(sum[:]), nil
}

// CollectMiniAppInsecureHosts returns a sorted, deduplicated slice of lowercase hostnames
// from all enabled Mini Apps where AllowInsecureSSL is true (always non-nil so JSON encodes []).
func CollectMiniAppInsecureHosts(ctx context.Context, st store.Store) []string {
	hosts := make([]string, 0)
	if st == nil {
		return hosts
	}
	apps, err := st.ListMiniApps(ctx, false)
	if err != nil {
		return hosts
	}
	seen := make(map[string]struct{}, len(apps))
	for _, app := range apps {
		if !app.Enabled || !app.AllowInsecureSSL {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(app.URL))
		if err != nil {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	return hosts
}

// ValidateMiniAppURL validates that a Mini App URL uses http/https with a valid host
// and rejects dangerous schemes such as javascript:, data:, file:, or control chars.
func ValidateMiniAppURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", errors.New("小程序链接不能为空")
	}
	if len(u) > 2048 {
		return "", errors.New("小程序链接过长")
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("小程序链接包含非法控制字符")
		}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", errors.New("小程序链接格式无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "https" && scheme != "http" {
		return "", errors.New("小程序链接仅支持 https:// 或 http:// 协议")
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("小程序链接缺少有效域名")
	}
	if parsed.User != nil {
		return "", errors.New("小程序链接不允许包含认证信息")
	}
	return parsed.String(), nil
}

func normalizeMiniAppOpenMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "inline_webview":
		return "inline_webview", true
	case "fullscreen":
		return "fullscreen", true
	case "fullscreen_webview":
		return "fullscreen_webview", true
	case "external_browser":
		return "external_browser", true
	default:
		return "", false
	}
}

func normalizeMiniAppVisibility(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "all":
		return "all", true
	case "admin_only":
		return "admin_only", true
	default:
		return "", false
	}
}

func normalizeMiniAppHostingMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "external_url":
		return "external_url", true
	case "oss_static":
		return "oss_static", true
	default:
		return "", false
	}
}

func normalizeMiniAppRouteMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "enterprise_first":
		return "enterprise_first", true
	case "cdn_first":
		return "cdn_first", true
	case "proxy_only":
		return "proxy_only", true
	default:
		return "", false
	}
}

func validateMiniAppFallbackURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", nil
	}
	if strings.HasPrefix(u, "/api/v1/mini-apps/") {
		return u, nil
	}
	return ValidateMiniAppURL(u)
}

func (s *Server) broadcastMiniAppsUpdated(ctx context.Context) {
	if s.hub == nil {
		return
	}
	apps, _ := s.store.ListMiniApps(ctx, false)
	payload, _ := json.Marshal(map[string]any{
		"count":                      len(apps),
		"fdb_miniapp_insecure_hosts": CollectMiniAppInsecureHosts(ctx, s.store),
		"updated_at":                 time.Now().UTC().Format(time.RFC3339),
	})
	s.hub.BroadcastAll(wshub.Event{
		Type:      "mini_apps.updated",
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (s *Server) broadcastConfigUpdated(ctx context.Context, updated models.SystemSettings) {
	if s.hub == nil {
		return
	}
	pubSettings := redactedSettings(updated)
	pubSettings.SMSEnabled = resolveSMSConfig(updated, s.cfg).Enabled
	policy := models.EffectiveVoiceCallPolicy(updated)
	pubSettings.VoiceCallPolicy = policy
	antiRecallMode := models.EffectiveAntiRecallMode(updated)
	pubSettings.AntiRecallMode = antiRecallMode
	cdnBase, cdnURLs, directOSS := s.EffectiveMediaCDNConfig(ctx)
	if cdnURLs == nil {
		cdnURLs = []string{}
	}
	resolvedLogo := s.resolveBrandingURL(ctx, updated.LoginLogoTgsURL)
	pubSettings.LoginLogoTgsURL = resolvedLogo
	pubSettings.MediaCDNURLs = cdnURLs
	pubSettings.MediaCDNDirectOSSEnabled = directOSS
	pubSettings.StoryDailyLimit = models.EffectiveStoryDailyLimit(updated)
	pubSettings.StoryMaxVideoSec = models.EffectiveStoryMaxVideoSec(updated)
	pubSettings.StoryArchiveRetentionDays = models.EffectiveStoryArchiveRetentionDays(updated)
	pubSettings.StoryDefaultNoForwards = updated.StoryDefaultNoForwards
	enableScreenshotNotify := models.EffectiveEnableScreenshotNotify(updated)
	pubSettings.EnableScreenshotNotify = &enableScreenshotNotify

	memberFeatures := models.EffectiveFeatureFlagsForRole(updated, models.RoleMember)
	adminFeatures := models.EffectiveFeatureFlagsForRole(updated, models.RoleAdmin)
	pubSettings.Features = memberFeatures

	directOSSUploadEnabled := models.EffectiveDirectOSSUploadEnabled(updated) && s.MediaObjectStore() != nil
	ossUploadAccelerated := isOSSUploadEndpointAccelerated(strings.TrimSpace(updated.OSSUploadEndpoint))
	allowIncomingAdminCall := models.CanReceiveAdminVoiceCall(updated)

	aiConfigured := models.HasEffectiveAIConfig(updated)
	aiComposeEnabled := memberFeatures.AllowAITools && aiConfigured

	payload, _ := json.Marshal(map[string]any{
		"settings":                         pubSettings,
		"features":                         memberFeatures,
		"effective_member_features":        memberFeatures,
		"effective_admin_features":         adminFeatures,
		"voice_call_policy":                policy,
		"allow_voice_call":                 memberFeatures.AllowVoiceCall,
		"admin_allow_voice_call":           adminFeatures.AllowVoiceCall,
		"allow_incoming_admin_call":        allowIncomingAdminCall,
		"anti_recall_mode":                 antiRecallMode,
		"anti_recall_policy":               updated.AntiRecallPolicy,
		"direct_oss_upload_enabled":        directOSSUploadEnabled,
		"oss_upload_accelerated":           ossUploadAccelerated,
		"enable_screenshot_notify":         enableScreenshotNotify,
		"admin_bypass_flags":               updated.AdminBypassFlags,
		"registration_mode":                updated.RegistrationMode,
		"sms_enabled":                      pubSettings.SMSEnabled,
		"sms_register_required":            IsSMSRegisterRequired(updated, s.cfg),
		"group_message_retention_days":     updated.GroupMessageRetentionDays,
		"private_message_retention_days":   updated.PrivateMessageRetentionDays,
		"story_daily_limit":                pubSettings.StoryDailyLimit,
		"story_max_video_sec":              pubSettings.StoryMaxVideoSec,
		"story_archive_retention_days":     pubSettings.StoryArchiveRetentionDays,
		"story_default_noforwards":         pubSettings.StoryDefaultNoForwards,
		"login_logo_tgs_url":               resolvedLogo,
		"media_cdn_base_url":               cdnBase,
		"media_cdn_urls":                   cdnURLs,
		"media_cdn_direct_oss_enabled":     directOSS,
		"fdb_miniapp_insecure_hosts":       CollectMiniAppInsecureHosts(ctx, s.store),
		"available_effects":                models.BuiltinMessageEffectsIfEnabled(memberFeatures.AllowMessageEffects),
		"ai_api_configured":                aiConfigured,
		"ai_compose_enabled":               aiComposeEnabled,
		"poll_answers_max":                 MaxPollOptions,
		"chat_participant_rank_length_max": models.MaxMemberRankRunes,
		"welcome_messages_max":             models.MaxWelcomeMessagesPerGroup,
	})
	s.hub.BroadcastAll(wshub.Event{
		Type:      "config.updated",
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

// publicMiniAppDTO exposes only client-facing Mini App fields on GET /api/v1/mini-apps,
// concealing internal WebSocket upstream URLs, quota usage counters, connection limits, and package history.
type publicMiniAppDTO struct {
	ID                int64     `json:"id"`
	Slug              string    `json:"slug"`
	Title             string    `json:"title"`
	ShortName         string    `json:"short_name"`
	BotUsername       string    `json:"bot_username"`
	URL               string    `json:"url"`
	IconEmoji         string    `json:"icon_emoji"`
	IconSVG           string    `json:"icon_svg"`
	Description       string    `json:"description"`
	Enabled           bool      `json:"enabled"`
	ShowInSideMenu    bool      `json:"show_in_side_menu"`
	ShowInAttachMenu  bool      `json:"show_in_attach_menu"`
	OpenMode          string    `json:"open_mode"`
	Visibility        string    `json:"visibility"`
	SortOrder         int       `json:"sort_order"`
	UseCompatProxy    bool      `json:"use_compat_proxy"`
	AllowInsecureSSL  bool      `json:"allow_insecure_ssl"`
	PinnedSSLSHA256   string    `json:"pinned_ssl_sha256"`
	BotID             int64     `json:"bot_id"`
	HostingMode       string    `json:"hosting_mode"`
	RouteMode         string    `json:"route_mode"`
	FallbackURL       string    `json:"fallback_url"`
	CurrentPkgVersion int       `json:"current_pkg_version"`
	WSRelayEnabled    bool      `json:"ws_relay_enabled"`
	WSRelayURL        string    `json:"ws_relay_url,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// handleListMiniApps serves GET /api/v1/mini-apps (optional auth; filters admin_only visibility).
func (s *Server) handleListMiniApps(w http.ResponseWriter, r *http.Request) {
	claims, hasAuth := s.parseOptionalMediaClaims(r)
	isAdmin := hasAuth && claims != nil && models.IsAdminRole(claims.Role)
	if !s.checkFeature(r.Context(), claims, "allow_mini_apps") {
		writeJSON(w, http.StatusOK, map[string]any{"mini_apps": []publicMiniAppDTO{}})
		return
	}

	apps, err := s.store.ListMiniApps(r.Context(), false)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	visible := make([]publicMiniAppDTO, 0, len(apps))
	for _, app := range apps {
		if !app.Enabled {
			continue
		}
		if strings.EqualFold(app.Visibility, "admin_only") && !isAdmin {
			continue
		}
		wsRelayURL := ""
		if app.WSRelayEnabled && strings.TrimSpace(app.WSUpstreamURL) != "" {
			wsRelayURL = fmt.Sprintf("/api/v1/mini-apps/%d/ws/", app.ID)
		}
		visible = append(visible, publicMiniAppDTO{
			ID:                app.ID,
			Slug:              app.Slug,
			Title:             app.Title,
			ShortName:         app.ShortName,
			BotUsername:       app.BotUsername,
			URL:               app.URL,
			IconEmoji:         app.IconEmoji,
			IconSVG:           app.IconSVG,
			Description:       app.Description,
			Enabled:           app.Enabled,
			ShowInSideMenu:    app.ShowInSideMenu,
			ShowInAttachMenu:  app.ShowInAttachMenu,
			OpenMode:          app.OpenMode,
			Visibility:        app.Visibility,
			SortOrder:         app.SortOrder,
			UseCompatProxy:    app.UseCompatProxy,
			AllowInsecureSSL:  app.AllowInsecureSSL,
			PinnedSSLSHA256:   app.PinnedSSLSHA256,
			BotID:             app.BotID,
			HostingMode:       app.HostingMode,
			RouteMode:         app.RouteMode,
			FallbackURL:       app.FallbackURL,
			CurrentPkgVersion: app.CurrentPkgVersion,
			WSRelayEnabled:    app.WSRelayEnabled,
			WSRelayURL:        wsRelayURL,
			CreatedAt:         app.CreatedAt,
			UpdatedAt:         app.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"mini_apps": visible})
}

// handleAdminListMiniApps serves GET /api/v1/admin/mini-apps (returns enabled + disabled + live ws_active_conns).
func (s *Server) handleAdminListMiniApps(w http.ResponseWriter, r *http.Request) {
	apps, err := s.store.ListMiniApps(r.Context(), true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range apps {
		apps[i].WSActiveConns = s.getMiniAppWSActiveConns(apps[i].ID)
		if apps[i].WSRelayEnabled && strings.TrimSpace(apps[i].WSUpstreamURL) != "" {
			apps[i].WSRelayURL = fmt.Sprintf("/api/v1/mini-apps/%d/ws/", apps[i].ID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"mini_apps": apps})
}

// handleAdminCreateMiniApp serves POST /api/v1/admin/mini-apps.
func (s *Server) handleAdminCreateMiniApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slug             string `json:"slug"`
		Title            string `json:"title"`
		ShortName        string `json:"short_name"`
		BotUsername      string `json:"bot_username"`
		URL              string `json:"url"`
		IconEmoji        string `json:"icon_emoji"`
		IconSVG          string `json:"icon_svg"`
		Description      string `json:"description"`
		Enabled          *bool  `json:"enabled"`
		ShowInSideMenu   *bool  `json:"show_in_side_menu"`
		ShowInAttachMenu *bool  `json:"show_in_attach_menu"`
		OpenMode         string `json:"open_mode"`
		Visibility       string `json:"visibility"`
		SortOrder        *int   `json:"sort_order"`
		UseCompatProxy   *bool  `json:"use_compat_proxy"`
		AllowInsecureSSL *bool  `json:"allow_insecure_ssl"`
		PinnedSSLSHA256  string `json:"pinned_ssl_sha256"`
		BotID            *int64 `json:"bot_id"`
		HostingMode      string `json:"hosting_mode"`
		RouteMode        string `json:"route_mode"`
		FallbackURL      string `json:"fallback_url"`
		WSRelayEnabled   *bool  `json:"ws_relay_enabled"`
		WSUpstreamURL    string `json:"ws_upstream_url"`
		WSMaxConns       *int   `json:"ws_max_conns"`
		MonthlyQuotaGB   *int   `json:"monthly_quota_gb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	slug := strings.ToLower(strings.TrimSpace(req.Slug))
	if slug == "" {
		slug = "app_" + randomHex(4)
	}
	if !rxMiniAppSlug.MatchString(slug) {
		writeErr(w, http.StatusBadRequest, "slug 仅支持 2-48 位字母、数字、下划线或短横线")
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		writeErr(w, http.StatusBadRequest, "应用名称不能为空")
		return
	}
	shortName := strings.TrimSpace(req.ShortName)
	if shortName == "" {
		shortName = title
	}
	botUsername := strings.TrimPrefix(strings.TrimSpace(req.BotUsername), "@")
	if botUsername == "" {
		cand := strings.ReplaceAll(slug, "-", "_")
		if len(cand) == 0 || !((cand[0] >= 'a' && cand[0] <= 'z') || (cand[0] >= 'A' && cand[0] <= 'Z')) {
			cand = "app_" + cand
		}
		if len(cand) > 28 {
			cand = cand[:28]
		}
		botUsername = cand + "_bot"
	}
	if !rxMiniAppBotUsername.MatchString(botUsername) {
		writeErr(w, http.StatusBadRequest, "bot_username 需为 3-32 位字母开头、仅含字母/数字/下划线")
		return
	}
	hostingMode, ok := normalizeMiniAppHostingMode(req.HostingMode)
	if !ok {
		writeErr(w, http.StatusBadRequest, "hosting_mode 仅支持 external_url / oss_static")
		return
	}
	routeMode, ok := normalizeMiniAppRouteMode(req.RouteMode)
	if !ok {
		writeErr(w, http.StatusBadRequest, "route_mode 仅支持 enterprise_first / cdn_first / proxy_only")
		return
	}
	var validURL string
	if strings.TrimSpace(req.URL) != "" {
		u, err := ValidateMiniAppURL(req.URL)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		validURL = u
	} else if hostingMode != "oss_static" {
		writeErr(w, http.StatusBadRequest, "小程序链接不能为空")
		return
	}
	fallbackURL, fbErr := validateMiniAppFallbackURL(req.FallbackURL)
	if fbErr != nil {
		writeErr(w, http.StatusBadRequest, fbErr.Error())
		return
	}
	wsUpstreamURL, wsErr := ValidateMiniAppWSURL(req.WSUpstreamURL)
	if wsErr != nil {
		writeErr(w, http.StatusBadRequest, wsErr.Error())
		return
	}
	openMode, ok := normalizeMiniAppOpenMode(req.OpenMode)
	if !ok {
		writeErr(w, http.StatusBadRequest, "open_mode 仅支持 inline_webview / fullscreen_webview / external_browser")
		return
	}
	visibility, ok := normalizeMiniAppVisibility(req.Visibility)
	if !ok {
		writeErr(w, http.StatusBadRequest, "visibility 仅支持 all / admin_only")
		return
	}
	pinnedSSL, pinErr := normalizePinnedSSLSHA256(req.PinnedSSLSHA256)
	if pinErr != nil {
		writeErr(w, http.StatusBadRequest, pinErr.Error())
		return
	}
	iconEmoji := strings.TrimSpace(req.IconEmoji)
	if iconEmoji == "" {
		iconEmoji = "🚀"
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	showSide := true
	if req.ShowInSideMenu != nil {
		showSide = *req.ShowInSideMenu
	}
	showAttach := true
	if req.ShowInAttachMenu != nil {
		showAttach = *req.ShowInAttachMenu
	}
	sortOrder := 10
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	useCompatProxy := true
	if req.UseCompatProxy != nil {
		useCompatProxy = *req.UseCompatProxy
	}
	allowInsecureSSL := false
	if req.AllowInsecureSSL != nil {
		allowInsecureSSL = *req.AllowInsecureSSL
	}
	if allowInsecureSSL && pinnedSSL == "" && strings.HasPrefix(strings.ToLower(validURL), "https://") {
		if probed, pErr := s.probeMiniAppLeafCertSHA256(r.Context(), validURL); pErr == nil && probed != "" {
			pinnedSSL = probed
		}
	}
	var botID int64
	if req.BotID != nil && *req.BotID > 0 {
		botID = *req.BotID
	}
	wsRelayEnabled := false
	if req.WSRelayEnabled != nil {
		wsRelayEnabled = *req.WSRelayEnabled
	}
	wsMaxConns := 200
	if req.WSMaxConns != nil && *req.WSMaxConns > 0 {
		wsMaxConns = *req.WSMaxConns
	}
	monthlyQuotaGB := 50
	if req.MonthlyQuotaGB != nil && *req.MonthlyQuotaGB > 0 {
		monthlyQuotaGB = *req.MonthlyQuotaGB
	}

	app := &models.MiniApp{
		Slug:             slug,
		Title:            title,
		ShortName:        shortName,
		BotUsername:      botUsername,
		BotID:            botID,
		URL:              validURL,
		IconEmoji:        iconEmoji,
		IconSVG:          strings.TrimSpace(req.IconSVG),
		Description:      strings.TrimSpace(req.Description),
		Enabled:          enabled,
		ShowInSideMenu:   showSide,
		ShowInAttachMenu: showAttach,
		OpenMode:         openMode,
		Visibility:       visibility,
		SortOrder:        sortOrder,
		UseCompatProxy:   useCompatProxy,
		AllowInsecureSSL: allowInsecureSSL,
		PinnedSSLSHA256:  pinnedSSL,
		HostingMode:      hostingMode,
		RouteMode:        routeMode,
		FallbackURL:      fallbackURL,
		PkgHistory:       []models.MiniAppPkgVersion{},
		WSRelayEnabled:   wsRelayEnabled,
		WSUpstreamURL:    wsUpstreamURL,
		WSMaxConns:       wsMaxConns,
		MonthlyQuotaGB:   monthlyQuotaGB,
	}
	if err := s.store.CreateMiniApp(r.Context(), app); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "slug 或 bot_username 已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	app.WSActiveConns = s.getMiniAppWSActiveConns(app.ID)
	s.recordAdminAction(r, "create_mini_app", "mini_app", strconv.FormatInt(app.ID, 10), app)
	s.broadcastMiniAppsUpdated(r.Context())
	writeJSON(w, http.StatusCreated, map[string]any{"mini_app": app})
}

// handleAdminUpdateMiniApp serves PATCH /api/v1/admin/mini-apps/{id}.
func (s *Server) handleAdminUpdateMiniApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	existing, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}
	var req struct {
		Slug             *string `json:"slug"`
		Title            *string `json:"title"`
		ShortName        *string `json:"short_name"`
		BotUsername      *string `json:"bot_username"`
		BotID            *int64  `json:"bot_id"`
		URL              *string `json:"url"`
		IconEmoji        *string `json:"icon_emoji"`
		IconSVG          *string `json:"icon_svg"`
		Description      *string `json:"description"`
		Enabled          *bool   `json:"enabled"`
		ShowInSideMenu   *bool   `json:"show_in_side_menu"`
		ShowInAttachMenu *bool   `json:"show_in_attach_menu"`
		OpenMode         *string `json:"open_mode"`
		Visibility       *string `json:"visibility"`
		SortOrder        *int    `json:"sort_order"`
		UseCompatProxy   *bool   `json:"use_compat_proxy"`
		AllowInsecureSSL *bool   `json:"allow_insecure_ssl"`
		PinnedSSLSHA256  *string `json:"pinned_ssl_sha256"`
		HostingMode      *string `json:"hosting_mode"`
		RouteMode        *string `json:"route_mode"`
		FallbackURL      *string `json:"fallback_url"`
		WSRelayEnabled   *bool   `json:"ws_relay_enabled"`
		WSUpstreamURL    *string `json:"ws_upstream_url"`
		WSMaxConns       *int    `json:"ws_max_conns"`
		MonthlyQuotaGB   *int    `json:"monthly_quota_gb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	patched := *existing
	if req.Slug != nil {
		slug := strings.ToLower(strings.TrimSpace(*req.Slug))
		if !rxMiniAppSlug.MatchString(slug) {
			writeErr(w, http.StatusBadRequest, "slug 仅支持 2-48 位字母、数字、下划线或短横线")
			return
		}
		patched.Slug = slug
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeErr(w, http.StatusBadRequest, "应用名称不能为空")
			return
		}
		patched.Title = title
	}
	if req.ShortName != nil {
		sn := strings.TrimSpace(*req.ShortName)
		if sn == "" {
			sn = patched.Title
		}
		patched.ShortName = sn
	}
	if req.BotUsername != nil {
		bu := strings.TrimPrefix(strings.TrimSpace(*req.BotUsername), "@")
		if !rxMiniAppBotUsername.MatchString(bu) {
			writeErr(w, http.StatusBadRequest, "bot_username 需为 3-32 位字母开头、仅含字母/数字/下划线")
			return
		}
		patched.BotUsername = bu
	}
	if req.BotID != nil {
		if *req.BotID < 0 {
			writeErr(w, http.StatusBadRequest, "bot_id 不能为负数")
			return
		}
		patched.BotID = *req.BotID
	}
	if req.HostingMode != nil {
		hm, ok := normalizeMiniAppHostingMode(*req.HostingMode)
		if !ok {
			writeErr(w, http.StatusBadRequest, "hosting_mode 仅支持 external_url / oss_static")
			return
		}
		patched.HostingMode = hm
	}
	if req.RouteMode != nil {
		rm, ok := normalizeMiniAppRouteMode(*req.RouteMode)
		if !ok {
			writeErr(w, http.StatusBadRequest, "route_mode 仅支持 enterprise_first / cdn_first / proxy_only")
			return
		}
		patched.RouteMode = rm
	}
	if req.URL != nil {
		rawURL := strings.TrimSpace(*req.URL)
		if rawURL == "" && patched.HostingMode == "oss_static" {
			patched.URL = ""
		} else {
			validURL, uErr := ValidateMiniAppURL(rawURL)
			if uErr != nil {
				writeErr(w, http.StatusBadRequest, uErr.Error())
				return
			}
			patched.URL = validURL
		}
	}
	if req.FallbackURL != nil {
		fb, fbErr := validateMiniAppFallbackURL(*req.FallbackURL)
		if fbErr != nil {
			writeErr(w, http.StatusBadRequest, fbErr.Error())
			return
		}
		patched.FallbackURL = fb
	}
	if req.IconEmoji != nil {
		em := strings.TrimSpace(*req.IconEmoji)
		if em == "" {
			em = "🚀"
		}
		patched.IconEmoji = em
	}
	if req.IconSVG != nil {
		patched.IconSVG = strings.TrimSpace(*req.IconSVG)
	}
	if req.Description != nil {
		patched.Description = strings.TrimSpace(*req.Description)
	}
	if req.Enabled != nil {
		patched.Enabled = *req.Enabled
	}
	if req.ShowInSideMenu != nil {
		patched.ShowInSideMenu = *req.ShowInSideMenu
	}
	if req.ShowInAttachMenu != nil {
		patched.ShowInAttachMenu = *req.ShowInAttachMenu
	}
	if req.OpenMode != nil {
		om, ok := normalizeMiniAppOpenMode(*req.OpenMode)
		if !ok {
			writeErr(w, http.StatusBadRequest, "open_mode 仅支持 inline_webview / fullscreen_webview / external_browser")
			return
		}
		patched.OpenMode = om
	}
	if req.Visibility != nil {
		vis, ok := normalizeMiniAppVisibility(*req.Visibility)
		if !ok {
			writeErr(w, http.StatusBadRequest, "visibility 仅支持 all / admin_only")
			return
		}
		patched.Visibility = vis
	}
	if req.SortOrder != nil {
		patched.SortOrder = *req.SortOrder
	}
	if req.UseCompatProxy != nil {
		patched.UseCompatProxy = *req.UseCompatProxy
	}
	if req.AllowInsecureSSL != nil {
		patched.AllowInsecureSSL = *req.AllowInsecureSSL
	}
	if req.PinnedSSLSHA256 != nil {
		pin, pinErr := normalizePinnedSSLSHA256(*req.PinnedSSLSHA256)
		if pinErr != nil {
			writeErr(w, http.StatusBadRequest, pinErr.Error())
			return
		}
		patched.PinnedSSLSHA256 = pin
	}
	if patched.AllowInsecureSSL && patched.PinnedSSLSHA256 == "" && strings.HasPrefix(strings.ToLower(patched.URL), "https://") {
		if probed, pErr := s.probeMiniAppLeafCertSHA256(r.Context(), patched.URL); pErr == nil && probed != "" {
			patched.PinnedSSLSHA256 = probed
		}
	}
	if req.WSRelayEnabled != nil {
		patched.WSRelayEnabled = *req.WSRelayEnabled
	}
	if req.WSUpstreamURL != nil {
		wsURL, wsErr := ValidateMiniAppWSURL(*req.WSUpstreamURL)
		if wsErr != nil {
			writeErr(w, http.StatusBadRequest, wsErr.Error())
			return
		}
		patched.WSUpstreamURL = wsURL
	}
	if req.WSMaxConns != nil {
		if *req.WSMaxConns <= 0 {
			writeErr(w, http.StatusBadRequest, "ws_max_conns 必须大于 0")
			return
		}
		patched.WSMaxConns = *req.WSMaxConns
	}
	if req.MonthlyQuotaGB != nil {
		if *req.MonthlyQuotaGB <= 0 {
			writeErr(w, http.StatusBadRequest, "monthly_quota_gb 必须大于 0")
			return
		}
		patched.MonthlyQuotaGB = *req.MonthlyQuotaGB
	}

	updated, err := s.store.UpdateMiniApp(r.Context(), &patched)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "slug 或 bot_username 已存在")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "mini app not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated.WSActiveConns = s.getMiniAppWSActiveConns(updated.ID)
	s.recordAdminAction(r, "update_mini_app", "mini_app", strconv.FormatInt(updated.ID, 10), updated)
	s.broadcastMiniAppsUpdated(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"mini_app": updated})
}

// handleAdminProbeMiniAppSSL serves POST /api/v1/admin/mini-apps/{id}/probe-ssl to probe & persist leaf cert SHA-256 (R19-M5).
func (s *Server) handleAdminProbeMiniAppSSL(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	existing, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}
	fp, err := s.probeMiniAppLeafCertSHA256(r.Context(), existing.URL)
	if err != nil {
		if errors.Is(err, errProxySSRFBlocked) {
			writeErr(w, http.StatusBadRequest, "禁止探测内网或受限地址")
			return
		}
		writeErr(w, http.StatusBadGateway, "证书指纹探测失败: "+err.Error())
		return
	}
	patched := *existing
	patched.PinnedSSLSHA256 = fp
	updated, uErr := s.store.UpdateMiniApp(r.Context(), &patched)
	if uErr != nil {
		writeErr(w, http.StatusInternalServerError, uErr.Error())
		return
	}
	updated.WSActiveConns = s.getMiniAppWSActiveConns(updated.ID)
	s.recordAdminAction(r, "probe_mini_app_ssl", "mini_app", strconv.FormatInt(updated.ID, 10), map[string]any{"pinned_ssl_sha256": fp})
	s.broadcastMiniAppsUpdated(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"pinned_ssl_sha256": fp,
		"mini_app":          updated,
	})
}

// handleAdminDeleteMiniApp serves DELETE /api/v1/admin/mini-apps/{id}.
func (s *Server) handleAdminDeleteMiniApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	if err := s.store.DeleteMiniApp(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "mini app not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "delete_mini_app", "mini_app", strconv.FormatInt(id, 10), nil)
	s.broadcastMiniAppsUpdated(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ==================== Branding Login Logo (.tgs) ====================

const maxLoginLogoTgsBytes = 128 << 10 // 128 KB

func validateTGSBytes(raw []byte) error {
	if len(raw) == 0 {
		return errors.New("上传的 TGS 文件为空")
	}
	if len(raw) > maxLoginLogoTgsBytes {
		return errors.New("TGS 文件大小不能超过 128 KB")
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return errors.New("无效的 TGS 文件：必须为 gzip 压缩的 Lottie JSON")
	}
	defer gz.Close()
	// Bound decompressed size to 2MB to guard against gzip bombs.
	decoded, err := io.ReadAll(io.LimitReader(gz, (2<<20)+1))
	if err != nil {
		return errors.New("TGS 文件解压失败")
	}
	if len(decoded) > (2 << 20) {
		return errors.New("TGS 解压后体积过大")
	}
	var doc map[string]any
	if err := json.Unmarshal(decoded, &doc); err != nil {
		return errors.New("TGS 内含无效 JSON")
	}
	vVal, hasV := doc["v"]
	layersVal, hasLayers := doc["layers"]
	if !hasV || strings.TrimSpace(stringifyAny(vVal)) == "" || !hasLayers {
		return errors.New("TGS 缺少有效的 Lottie 字段 (v / layers)")
	}
	if _, ok := layersVal.([]any); !ok {
		return errors.New("TGS layers 字段必须为数组")
	}
	return nil
}

func stringifyAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

// handleAdminUploadLoginLogo serves POST /api/v1/admin/settings/login-logo.
func (s *Server) handleAdminUploadLoginLogo(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginLogoTgsBytes+(64<<10))
	if err := r.ParseMultipartForm(maxLoginLogoTgsBytes + (32 << 10)); err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "文件大小超过 128KB 或表单无效")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 file 上传字段")
		return
	}
	defer file.Close()

	if header != nil && header.Filename != "" {
		if ext := strings.ToLower(filepath.Ext(header.Filename)); ext != "" && ext != ".tgs" {
			writeErr(w, http.StatusBadRequest, "仅支持上传 .tgs 动画贴纸文件")
			return
		}
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxLoginLogoTgsBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取上传文件失败")
		return
	}
	if err := validateTGSBytes(raw); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	brandingDir := filepath.Join(s.cfg.MediaDir, "branding")
	if err := os.MkdirAll(brandingDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	filename := "login_logo_" + randomHex(8) + ".tgs"
	dstPath := filepath.Join(brandingDir, filename)
	if err := atomicWriteFile(dstPath, raw); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ossStore := s.MediaObjectStore(); ossStore != nil {
		upCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		_ = ossStore.PutRawBytes(upCtx, "branding/"+filename, "application/x-tgsticker", raw)
		cancel()
	}

	cur, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cur.LoginLogoTgsURL = "/uploads/branding/" + filename
	if err := s.store.UpdateSettings(r.Context(), cur); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, _ := s.store.GetSettings(r.Context())
	resolvedLogoURL := s.resolveBrandingURL(r.Context(), cur.LoginLogoTgsURL)
	s.recordAdminAction(r, "upload_login_logo", "system", "login_logo_tgs_url", map[string]any{
		"login_logo_tgs_url": resolvedLogoURL,
		"size_bytes":         len(raw),
	})
	s.broadcastConfigUpdated(r.Context(), updated)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"login_logo_tgs_url": resolvedLogoURL,
		"settings":           s.adminViewSettings(updated),
	})
}

func (s *Server) resolveBrandingURL(ctx context.Context, rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" || !strings.HasPrefix(u, "/uploads/branding/") {
		return s.SignMediaURLIfLocal(u)
	}
	if cdnBase, _, _ := s.EffectiveMediaCDNConfig(ctx); cdnBase != "" {
		return cdnBase + u
	}
	return u
}

// handleAdminDeleteLoginLogo serves DELETE /api/v1/admin/settings/login-logo.
func (s *Server) handleAdminDeleteLoginLogo(w http.ResponseWriter, r *http.Request) {
	cur, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cur.LoginLogoTgsURL = ""
	if err := s.store.UpdateSettings(r.Context(), cur); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, _ := s.store.GetSettings(r.Context())
	s.recordAdminAction(r, "reset_login_logo", "system", "login_logo_tgs_url", nil)
	s.broadcastConfigUpdated(r.Context(), updated)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"login_logo_tgs_url": "",
		"settings":           s.adminViewSettings(updated),
	})
}

// handleServeBrandingFile serves GET/HEAD /uploads/branding/{filename} publicly for login screen branding assets.
func (s *Server) handleServeBrandingFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Vary")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	name := strings.TrimSpace(chi.URLParam(r, "filename"))
	if name == "" || !rxBrandingFilename.MatchString(name) || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".tgs":
		ct = "application/x-tgsticker"
	case ".svg":
		ct = "image/svg+xml"
	case ".png":
		ct = "image/png"
	case ".json":
		ct = "application/json; charset=utf-8"
	}
	full := filepath.Join(s.cfg.MediaDir, "branding", name)
	if st, err := os.Stat(full); err == nil && !st.IsDir() {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeFile(w, r, full)
		return
	}
	// Fallback to OSS branding/<filename> when local SSD copy is missing.
	if ossStore := s.MediaObjectStore(); ossStore != nil {
		ossKey := "branding/" + name
		if r.Method == http.MethodHead {
			if cl, ossCT, exists, hErr := ossStore.HeadRawObject(r.Context(), ossKey); hErr == nil && exists {
				if ossCT != "" {
					ct = ossCT
				}
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				if cl > 0 {
					w.Header().Set("Content-Length", strconv.FormatInt(cl, 10))
				}
				w.WriteHeader(http.StatusOK)
				return
			}
		} else if resp, gErr := ossStore.GetRawObject(r.Context(), ossKey, ""); gErr == nil && resp != nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				data, rErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
				if rErr == nil {
					_ = atomicWriteFile(full, data)
					w.Header().Set("Content-Type", ct)
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(data)
					return
				}
			}
		}
	}
	http.NotFound(w, r)
}
