package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/go-chi/chi/v5"
)

const (
	watchdogAlertCooldown = 5 * time.Minute
	maxTelemetryMsgLen    = 2000
	maxTelemetryStackLen  = 8000
)

var (
	rxTelemetryJWT       = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	rxTelemetryBearer    = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	rxTelemetryQuerySec  = regexp.MustCompile(`(?i)([?&](?:token|fdb_proxy_token|password|passwd|pwd|secret|access_token|api_key|ak|sk)=)([^&\s#]+)`)
	rxTelemetryKVSecret  = regexp.MustCompile(`(?i)(["']?(?:password|passwd|pwd|secret|access_key_secret|access_key_id|api_key|auth_token|refresh_token|authorization)["']?\s*[:=]\s*["']?)([^"'\s,;}\]]+)`)
	rxTelemetryPhone     = regexp.MustCompile(`(^|[^0-9])(?:\+?86[-\s]?)?(1[3-9]\d{9})([^0-9]|$)`)
	rxTelemetryPrivateIP = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|127\.\d{1,3}\.\d{1,3}\.\d{1,3})\b`)
	rxTelemetryAliAK     = regexp.MustCompile(`\bLTAI[A-Za-z0-9]{12,24}\b`)

	rxNormUUID   = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	rxNormHex    = regexp.MustCompile(`(?i)\b0x[0-9a-f]{4,}\b|\b[0-9a-f]{12,}\b`)
	rxNormDigits = regexp.MustCompile(`\b\d{2,}\b`)
	rxNormSpace  = regexp.MustCompile(`\s+`)
)

// scrubTelemetryText strips credentials, JWTs, Bearer tokens, passwords, Chinese mobile phones,
// and private/loopback IPv4 addresses before fingerprinting or persistence.
func scrubTelemetryText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = rxTelemetryJWT.ReplaceAllString(s, "[REDACTED_JWT]")
	s = rxTelemetryBearer.ReplaceAllString(s, "Bearer [REDACTED_TOKEN]")
	s = rxTelemetryAliAK.ReplaceAllString(s, "[REDACTED_AK]")
	s = rxTelemetryQuerySec.ReplaceAllString(s, "${1}[REDACTED]")
	s = rxTelemetryKVSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = rxTelemetryPrivateIP.ReplaceAllString(s, "[REDACTED_IP]")
	// Run twice so adjacent phone numbers separated by a single delimiter are both redacted.
	for i := 0; i < 2; i++ {
		next := rxTelemetryPhone.ReplaceAllString(s, "${1}[REDACTED_PHONE]${3}")
		if next == s {
			break
		}
		s = next
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	// Avoid splitting a multi-byte UTF-8 rune at the cut boundary.
	for len(out) > 0 && (out[len(out)-1]&0xc0) == 0x80 {
		out = out[:len(out)-1]
	}
	if len(out) > 0 && (out[len(out)-1]&0x80) != 0 {
		out = out[:len(out)-1]
	}
	return out
}

func normalizeMessageForFingerprint(scrubbed string) string {
	n := strings.ToLower(strings.TrimSpace(scrubbed))
	n = rxNormUUID.ReplaceAllString(n, "<uuid>")
	n = rxNormHex.ReplaceAllString(n, "<hex>")
	n = rxNormDigits.ReplaceAllString(n, "<num>")
	n = rxNormSpace.ReplaceAllString(n, " ")
	return strings.TrimSpace(n)
}

func computeTelemetryFingerprint(platform, category, scrubbedMessage, scrubbedRoute string) string {
	normMsg := normalizeMessageForFingerprint(scrubbedMessage)
	base := strings.ToLower(strings.TrimSpace(platform)) + "|" +
		strings.ToLower(strings.TrimSpace(category)) + "|" +
		normMsg + "|" +
		strings.ToLower(strings.TrimSpace(scrubbedRoute))
	sum := sha256.Sum256([]byte(base))
	return hex.EncodeToString(sum[:])[:16]
}

func normalizeTelemetrySeverityInput(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "P0", "CRITICAL", "FATAL":
		return "P0"
	case "P1", "ERROR", "HIGH":
		return "P1"
	default:
		return "P2"
	}
}

func diagnoseTelemetryIssue(platform, category, message, stack, route string) (string, bool) {
	pl := strings.ToLower(strings.TrimSpace(platform))
	cat := strings.ToLower(strings.TrimSpace(category))
	combined := strings.ToLower(message + " " + stack + " " + route + " " + cat)

	isNativePlatform := pl == "ios" || pl == "android" || pl == "desktop" || pl == "macos" || pl == "windows"

	// Native-only faults requiring client binary release (hot_updatable = false).
	if strings.Contains(combined, "avaudiosession") || strings.Contains(combined, "callkit") || strings.Contains(combined, "audioengine") {
		return "原生音频会话异常（不可热更新）：请排查 AVAudioSession Category/Mode 切换时机、蓝牙/听筒路由冲突及来电打断恢复逻辑，修复后发布新版原生客户端。", false
	}
	if strings.Contains(combined, "wkwebview") || strings.Contains(combined, "webview") || strings.Contains(combined, "err_cert") || strings.Contains(combined, "sslhandshake") {
		return "原生 WebView 或证书校验异常（客户端逻辑需发版，证书问题可在后台临时处置）：请检查目标小程序 TLS 证书链；如为自签证书可在管理后台开启「放行自签证书」或上传静态包至平台 OSS 托管。", false
	}
	if strings.Contains(cat, "native_crash") || strings.Contains(combined, "sigsegv") || strings.Contains(combined, "sigabrt") ||
		strings.Contains(combined, "exc_bad_access") || strings.Contains(combined, "nullpointerexception") ||
		strings.Contains(combined, "anr") || strings.Contains(combined, "outofmemoryerror") || strings.Contains(combined, "jni") {
		return "原生客户端崩溃（不可热更新）：请结合符号化堆栈定位空指针、野指针、内存溢出或主线程阻塞点，修复并回归测试后发布新版本安装包。", false
	}

	// Web / Admin / Mini-App / Server hot-updatable patterns.
	if strings.Contains(combined, "chunkloaderror") || strings.Contains(combined, "loading chunk") || strings.Contains(combined, "failed to fetch dynamically imported module") {
		return "前端分片资源加载失败（支持热更新）：请检查 CDN/ESA 缓存刷新顺序及旧版哈希资源保留策略，重新构建并推送前端静态资源即可恢复。", true
	}
	if strings.Contains(combined, "429") || strings.Contains(combined, "too many requests") || strings.Contains(combined, "请求过于频繁") {
		return "接口触发限流保护（支持服务端热调优）：请核查反向代理与 ESA 是否正确透传 Ali-CDN-Real-IP / X-Real-IP，必要时在服务端调高限流阈值并滚动重启。", true
	}
	if strings.Contains(cat, "ws") || strings.Contains(combined, "websocket") || strings.Contains(combined, "502") || strings.Contains(combined, "503") || strings.Contains(combined, "504") {
		return "长连接或网关上游波动（支持热修复）：请检查后端容器存活状态、Nginx/ESA WebSocket 超时配置及上游心跳保活，必要时滚动重启服务或切换线路。", true
	}
	if strings.Contains(cat, "miniapp") || strings.Contains(combined, "mini-app") || strings.Contains(combined, "x-frame-options") || strings.Contains(combined, "cors") {
		return "小程序嵌入或跨域加载异常（支持热修复）：请在管理后台将该小程序开启「Web 兼容代理」，或上传前端 ZIP 包至平台 OSS 托管并启用「优先 CDN 兜底」。", true
	}
	if strings.Contains(cat, "api") || strings.Contains(combined, "/api/v1/") {
		return "服务端接口异常（支持热更新）：请根据路由提示核对接口请求参数、鉴权状态与数据库查询日志，修复后端逻辑并滚动发布即可生效。", true
	}
	if pl == "web" || pl == "admin" || pl == "miniapp" || pl == "server" || pl == "h5" {
		return "Web/管理后台/服务端运行异常（支持热更新）：请根据报错堆栈与路由定位空值访问或状态异常，修复后直接热部署对应前端静态包或后端容器即可生效。", true
	}
	if isNativePlatform {
		return "客户端原生侧运行异常（通常需发版修复）：请结合客户端版本号与堆栈排查原生桥接或生命周期状态，修复后推送新版客户端。", false
	}
	return "系统运行异常（支持热更新排查）：请结合堆栈与上下文路由定位问题根因并热更新修复。", true
}

func isTelemetrySpikeMilestone(occ int64) bool {
	return occ == 10 || occ == 50 || occ == 200
}

// handleTelemetryReport serves POST /api/v1/telemetry/report (public, rate-limited 60/min/IP).
func (s *Server) handleTelemetryReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform    string `json:"platform"`
		AppVersion  string `json:"app_version"`
		Version     string `json:"version"`
		Category    string `json:"category"`
		Severity    string `json:"severity"`
		Message     string `json:"message"`
		StackSample string `json:"stack_sample"`
		Stack       string `json:"stack"`
		RouteHint   string `json:"route_hint"`
		Route       string `json:"route"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}

	rawMsg := strings.TrimSpace(req.Message)
	if rawMsg == "" {
		writeErr(w, http.StatusBadRequest, "message is required")
		return
	}

	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	if platform == "" {
		platform = "unknown"
	}
	if len(platform) > 40 {
		platform = platform[:40]
	}
	appVer := strings.TrimSpace(req.AppVersion)
	if appVer == "" {
		appVer = strings.TrimSpace(req.Version)
	}
	appVer = truncateUTF8(scrubTelemetryText(appVer), 64)

	category := strings.ToLower(strings.TrimSpace(req.Category))
	if category == "" {
		category = "runtime_error"
	}
	if len(category) > 64 {
		category = category[:64]
	}

	severity := normalizeTelemetrySeverityInput(req.Severity)
	scrubbedMsg := truncateUTF8(scrubTelemetryText(rawMsg), maxTelemetryMsgLen)

	rawStack := strings.TrimSpace(req.StackSample)
	if rawStack == "" {
		rawStack = strings.TrimSpace(req.Stack)
	}
	scrubbedStack := truncateUTF8(scrubTelemetryText(rawStack), maxTelemetryStackLen)

	rawRoute := strings.TrimSpace(req.RouteHint)
	if rawRoute == "" {
		rawRoute = strings.TrimSpace(req.Route)
	}
	scrubbedRoute := truncateUTF8(scrubTelemetryText(rawRoute), 256)

	fp := computeTelemetryFingerprint(platform, category, scrubbedMsg, scrubbedRoute)
	suggestedFix, hotUpdatable := diagnoseTelemetryIssue(platform, category, scrubbedMsg, scrubbedStack, scrubbedRoute)

	saved, isNew, err := s.store.UpsertTelemetryIssue(r.Context(), &models.TelemetryIssue{
		Fingerprint:  fp,
		Platform:     platform,
		AppVersion:   appVer,
		Category:     category,
		Severity:     severity,
		Message:      scrubbedMsg,
		StackSample:  scrubbedStack,
		RouteHint:    scrubbedRoute,
		SuggestedFix: suggestedFix,
		HotUpdatable: hotUpdatable,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Alert all admins via 777000 Official Service Notification on brand-new P0 or occurrence spikes.
	if (isNew && saved.Severity == "P0") || isTelemetrySpikeMilestone(saved.Occurrences) {
		hotLabel := "否（需客户端发版）"
		if saved.HotUpdatable {
			hotLabel = "是（支持热更新）"
		}
		title := fmt.Sprintf("故障告警 [%s] %s/%s", saved.Severity, saved.Platform, saved.Category)
		if !isNew {
			title = fmt.Sprintf("故障飙升告警 [%s] 累计 %d 次", saved.Severity, saved.Occurrences)
		}
		body := fmt.Sprintf(
			"平台：%s（版本：%s）\n分类：%s｜级别：%s｜累计触发：%d 次\n路由：%s\n摘要：%s\n可热更新：%s\n建议处置：%s",
			saved.Platform,
			nonEmptyOrDash(saved.AppVersion),
			saved.Category,
			saved.Severity,
			saved.Occurrences,
			nonEmptyOrDash(saved.RouteHint),
			truncateUTF8(saved.Message, 240),
			hotLabel,
			saved.SuggestedFix,
		)
		s.pushAdminServiceNotice(r.Context(), title, body, saved.Severity == "P0")
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"is_new": isNew,
		"issue":  saved,
	})
}

func nonEmptyOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// handleAdminHealthOverview serves GET /api/v1/admin/health/overview.
func (s *Server) handleAdminHealthOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	allRuns, err := s.store.ListWatchdogRuns(ctx, 500)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	openIssues, err := s.store.ListTelemetryIssues(ctx, "open", "", "", 500)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var openP0, openP1, openP2 int
	for _, it := range openIssues {
		switch strings.ToUpper(it.Severity) {
		case "P0":
			openP0++
		case "P1":
			openP1++
		default:
			openP2++
		}
	}

	cutoff24h := time.Now().UTC().Add(-24 * time.Hour)
	var runs24h, okRuns24h int
	var latestProtocol *models.WatchdogRun
	var latestPlaywright *models.WatchdogRun

	for i := range allRuns {
		run := allRuns[i]
		if !run.CreatedAt.Before(cutoff24h) {
			runs24h++
			if strings.EqualFold(run.Status, "ok") {
				okRuns24h++
			}
		}
		pt := strings.ToLower(strings.TrimSpace(run.ProbeType))
		if pt == "protocol_5m" && latestProtocol == nil {
			cp := run
			latestProtocol = &cp
		}
		if pt == "playwright_30m" && latestPlaywright == nil {
			cp := run
			latestPlaywright = &cp
		}
	}

	uptime24hPct := 100.0
	if runs24h > 0 {
		uptime24hPct = math.Round((float64(okRuns24h)*10000.0)/float64(runs24h)) / 100.0
	}

	recentRuns := allRuns
	if len(recentRuns) > 48 {
		recentRuns = recentRuns[:48]
	}
	if recentRuns == nil {
		recentRuns = []models.WatchdogRun{}
	}

	status := "healthy"
	if openP0 > 0 ||
		(latestProtocol != nil && strings.EqualFold(latestProtocol.Status, "fail")) ||
		(latestPlaywright != nil && strings.EqualFold(latestPlaywright.Status, "fail")) {
		status = "critical"
	} else if openP1 > 0 ||
		(latestProtocol != nil && strings.EqualFold(latestProtocol.Status, "degraded")) ||
		(latestPlaywright != nil && strings.EqualFold(latestPlaywright.Status, "degraded")) {
		status = "degraded"
	}

	wsState := "ok"
	if s.messenger != nil {
		if err := s.messenger.Ready(ctx); err != nil {
			wsState = "degraded"
		}
	}
	mtprotoState := "disabled"
	if strings.TrimSpace(s.cfg.MTProtoListenAddr) != "" {
		mtprotoState = "enabled"
	}
	ossState := "local_fallback"
	if strings.TrimSpace(s.cfg.OSSSyncEnvFile) != "" || s.ossUploader != nil {
		ossState = "configured"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                status,
		"uptime_24h_pct":        uptime24hPct,
		"open_p0":               openP0,
		"open_p1":               openP1,
		"open_p2":               openP2,
		"total_open_issues":     len(openIssues),
		"latest_protocol_run":   latestProtocol,
		"latest_playwright_run": latestPlaywright,
		"recent_runs":           recentRuns,
		"components": map[string]any{
			"api":          "ok",
			"ws":           wsState,
			"mtproto":      mtprotoState,
			"oss_hosting":  ossState,
			"cdn_base_url": s.cfg.MiniAppCDNBaseURL,
		},
	})
}

// handleAdminListTelemetryIssues serves GET /api/v1/admin/health/issues.
func (s *Server) handleAdminListTelemetryIssues(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	platform := strings.TrimSpace(r.URL.Query().Get("platform"))
	severity := strings.TrimSpace(r.URL.Query().Get("severity"))
	limit := 100
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if parsed, err := strconv.Atoi(rawLim); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	issues, err := s.store.ListTelemetryIssues(r.Context(), status, platform, severity, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if issues == nil {
		issues = []models.TelemetryIssue{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"issues": issues})
}

// handleAdminUpdateTelemetryIssue serves PATCH /api/v1/admin/health/issues/{id}.
func (s *Server) handleAdminUpdateTelemetryIssue(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid issue id")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "open" && status != "resolved" && status != "ignored" {
		writeErr(w, http.StatusBadRequest, "status 仅支持 open / resolved / ignored")
		return
	}
	updated, err := s.store.UpdateTelemetryIssueStatus(r.Context(), id, status)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "issue not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "update_telemetry_issue", "telemetry_issue", strconv.FormatInt(id, 10), map[string]any{
		"status": updated.Status,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"issue": updated,
	})
}

func (s *Server) shouldSendWatchdogAlert(probeType string, now time.Time) bool {
	key := strings.ToLower(strings.TrimSpace(probeType))
	if key == "" {
		key = "default"
	}
	s.watchdogAlertMu.Lock()
	defer s.watchdogAlertMu.Unlock()
	if s.watchdogLastAlert == nil {
		s.watchdogLastAlert = make(map[string]time.Time)
	}
	if last, ok := s.watchdogLastAlert[key]; ok && now.Sub(last) < watchdogAlertCooldown {
		return false
	}
	s.watchdogLastAlert[key] = now
	return true
}

// handleAdminCreateWatchdogRun serves POST /api/v1/admin/health/watchdog-run.
func (s *Server) handleAdminCreateWatchdogRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProbeType string                 `json:"probe_type"`
		Status    string                 `json:"status"`
		LatencyMS int                    `json:"latency_ms"`
		Checks    []models.WatchdogCheck `json:"checks"`
		Summary   string                 `json:"summary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	probeType := strings.TrimSpace(req.ProbeType)
	if probeType == "" {
		writeErr(w, http.StatusBadRequest, "probe_type is required")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "ok" && status != "degraded" && status != "fail" {
		writeErr(w, http.StatusBadRequest, "status 仅支持 ok / degraded / fail")
		return
	}
	if req.LatencyMS < 0 {
		req.LatencyMS = 0
	}
	checks := req.Checks
	if checks == nil {
		checks = []models.WatchdogCheck{}
	}
	summary := truncateUTF8(scrubTelemetryText(req.Summary), 1000)

	created, err := s.store.CreateWatchdogRun(r.Context(), &models.WatchdogRun{
		ProbeType: probeType,
		Status:    status,
		LatencyMS: req.LatencyMS,
		Checks:    checks,
		Summary:   summary,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	alertSent := false
	if status != "ok" && s.shouldSendWatchdogAlert(probeType, time.Now().UTC()) {
		failedNames := make([]string, 0)
		for _, c := range checks {
			if !c.OK {
				line := c.Name
				if strings.TrimSpace(c.Detail) != "" {
					line += " (" + truncateUTF8(scrubTelemetryText(c.Detail), 120) + ")"
				}
				failedNames = append(failedNames, line)
			}
		}
		detail := summary
		if len(failedNames) > 0 {
			if detail != "" {
				detail += "\n"
			}
			detail += "失败探针：" + strings.Join(failedNames, "；")
		}
		if detail == "" {
			detail = "请登录管理后台「运维巡检与自愈看板」查看详细巡检记录。"
		}
		title := fmt.Sprintf("巡检告警 [%s] %s", strings.ToUpper(status), probeType)
		body := fmt.Sprintf("探针类型：%s\n巡检状态：%s\n总耗时：%d ms\n详情：%s", probeType, status, created.LatencyMS, detail)
		s.pushAdminServiceNotice(r.Context(), title, body, status == "fail")
		alertSent = true
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":         true,
		"alert_sent": alertSent,
		"run":        created,
	})
}
