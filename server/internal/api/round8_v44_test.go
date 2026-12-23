package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/coder/websocket"
)

func buildTestZipBytes(t *testing.T, entries []struct {
	Name    string
	Content string
	Mode    os.FileMode
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.Name,
			Method: zip.Deflate,
		}
		if e.Mode != 0 {
			hdr.SetMode(e.Mode)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip header %s: %v", e.Name, err)
		}
		if _, err := w.Write([]byte(e.Content)); err != nil {
			t.Fatalf("write zip entry %s: %v", e.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func doMultipartZipUpload(t *testing.T, handler http.Handler, path, token, filename string, zipBytes []byte, note string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(zipBytes); err != nil {
		t.Fatalf("write zip bytes: %v", err)
	}
	if note != "" {
		_ = mw.WriteField("note", note)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestRound8TelemetryScrubbingDedupAlertsAndWatchdog(t *testing.T) {
	srv, st, adminTok, _, _ := newRound6APITestServer(t)

	// 1. Report an error containing sensitive secrets, JWT, Bearer, phone, password, private IPs
	secretPayload := map[string]any{
		"platform":    "web",
		"app_version": "4.4.0",
		"category":    "js_error",
		"severity":    "P0",
		"message":     "ChunkLoadError: Loading chunk 1001 failed with Bearer my_secret_bearer_token_999 phone=13812345678 password=SuperSecret99! host=192.168.10.22",
		"stack":       "at fetch (https://app.example.com/main.js?token=abcSecret123456)\nJWT eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJ1aWQiOiJ1XzEyMyJ9.sig_abcdef1234567890 from 10.0.1.5",
		"route_hint":  "/chat?token=leakMe999&uid=12",
	}
	rec1 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/telemetry/report", "", secretPayload)
	if rec1.Code != http.StatusOK {
		t.Fatalf("telemetry report 1 failed: %d %s", rec1.Code, rec1.Body.String())
	}
	var rep1 struct {
		OK    bool                  `json:"ok"`
		IsNew bool                  `json:"is_new"`
		Issue models.TelemetryIssue `json:"issue"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &rep1); err != nil {
		t.Fatal(err)
	}
	if !rep1.OK || !rep1.IsNew || rep1.Issue.Occurrences != 1 || rep1.Issue.ID <= 0 {
		t.Fatalf("unexpected report 1 result: %+v", rep1)
	}
	if !rep1.Issue.HotUpdatable || rep1.Issue.SuggestedFix == "" {
		t.Fatalf("expected hot_updatable=true and non-empty suggested_fix for web ChunkLoadError, got %+v", rep1.Issue)
	}

	// Verify PII & secrets were completely scrubbed
	allStored := rep1.Issue.Message + "\n" + rep1.Issue.StackSample + "\n" + rep1.Issue.RouteHint
	for _, secret := range []string{
		"my_secret_bearer_token_999",
		"13812345678",
		"SuperSecret99",
		"192.168.10.22",
		"10.0.1.5",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		"abcSecret123456",
		"leakMe999",
	} {
		if strings.Contains(allStored, secret) {
			t.Fatalf("secret %q leaked into stored telemetry issue: %s", secret, allStored)
		}
	}
	if !strings.Contains(rep1.Issue.Message, "[REDACTED_PHONE]") ||
		!strings.Contains(rep1.Issue.Message, "[REDACTED_IP]") ||
		!strings.Contains(rep1.Issue.StackSample, "[REDACTED_JWT]") {
		t.Fatalf("expected redaction markers in scrubbed telemetry, got msg=%q stack=%q", rep1.Issue.Message, rep1.Issue.StackSample)
	}

	// Round 9: Telemetry & Watchdog alerts stay in Admin Console and MUST emit ZERO sys_777000 messages!
	svcChan := canonicalPersonChannel(models.SystemServiceUID, "u_admin")
	svcMsgs, err := st.ListChannelMessages(context.Background(), svcChan, models.ChannelTypePerson, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(svcMsgs) != 0 {
		t.Fatalf("expected ZERO 777000 messages from telemetry P0 alert in v4.5, got %d", len(svcMsgs))
	}

	// 2. Deduplication with different dynamic chunk number (1001 vs 2002)
	dupPayload := map[string]any{
		"platform":    "web",
		"app_version": "4.4.1",
		"category":    "js_error",
		"severity":    "P0",
		"message":     "ChunkLoadError: Loading chunk 2002 failed with Bearer other_bearer_token_888 phone=13987654321 password=OtherPass88! host=192.168.99.55",
		"route_hint":  "/chat?token=otherSecret&uid=12",
	}
	rec2 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/telemetry/report", "", dupPayload)
	if rec2.Code != http.StatusOK {
		t.Fatalf("telemetry report 2 failed: %d %s", rec2.Code, rec2.Body.String())
	}
	var rep2 struct {
		IsNew bool                  `json:"is_new"`
		Issue models.TelemetryIssue `json:"issue"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &rep2)
	if rep2.IsNew || rep2.Issue.ID != rep1.Issue.ID || rep2.Issue.Fingerprint != rep1.Issue.Fingerprint || rep2.Issue.Occurrences != 2 {
		t.Fatalf("expected dedup increment to 2 on same issue ID/fingerprint, got rep1=%+v rep2=%+v", rep1.Issue, rep2.Issue)
	}

	// 3. Native iOS AVAudioSession crash -> hot_updatable must be false
	iosRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/telemetry/report", "", map[string]any{
		"platform": "ios",
		"category": "native_crash",
		"severity": "P1",
		"message":  "AVAudioSession setCategory failed with error -50",
	})
	if iosRec.Code != http.StatusOK {
		t.Fatalf("ios report failed: %d", iosRec.Code)
	}
	var iosRep struct {
		Issue models.TelemetryIssue `json:"issue"`
	}
	_ = json.Unmarshal(iosRec.Body.Bytes(), &iosRep)
	if iosRep.Issue.HotUpdatable {
		t.Fatalf("expected native iOS AVAudioSession issue to have hot_updatable=false")
	}

	// 4. Spike milestone (10 occurrences of a P2 issue recorded in telemetry_issues with ZERO 777000 spam)
	for i := 0; i < 10; i++ {
		r := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/telemetry/report", "", map[string]any{
			"platform": "admin",
			"category": "api_error",
			"severity": "P2",
			"message":  "Unexpected 500 on /api/v1/admin/users",
		})
		if r.Code != http.StatusOK {
			t.Fatalf("spike report %d failed: %d", i, r.Code)
		}
	}
	afterSpikeMsgs, _ := st.ListChannelMessages(context.Background(), svcChan, models.ChannelTypePerson, 100)
	if len(afterSpikeMsgs) != 0 {
		t.Fatalf("expected ZERO 777000 messages even on 10x spike, got %d", len(afterSpikeMsgs))
	}

	// 5. Watchdog runs & 5-minute alert dedup cooldown (Admin Console only, ZERO 777000 spam)
	wdOK := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/health/watchdog-run", adminTok, map[string]any{
		"probe_type": "protocol_5m",
		"status":     "ok",
		"latency_ms": 42,
		"checks": []map[string]any{
			{"name": "health", "ok": true, "latency_ms": 10},
			{"name": "ws_ping", "ok": true, "latency_ms": 32},
		},
		"summary": "all green",
	})
	if wdOK.Code != http.StatusCreated {
		t.Fatalf("watchdog ok run failed: %d %s", wdOK.Code, wdOK.Body.String())
	}

	wdFail1 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/health/watchdog-run", adminTok, map[string]any{
		"probe_type": "playwright_30m",
		"status":     "fail",
		"latency_ms": 8500,
		"checks": []map[string]any{
			{"name": "login_render", "ok": false, "detail": "timeout waiting for #login-btn"},
		},
		"summary": "web login probe timed out",
	})
	if wdFail1.Code != http.StatusCreated {
		t.Fatalf("watchdog fail1 failed: %d %s", wdFail1.Code, wdFail1.Body.String())
	}
	var wdFail1Resp struct {
		AlertSent     bool               `json:"alert_sent"`
		AlertRecorded bool               `json:"alert_recorded"`
		Run           models.WatchdogRun `json:"run"`
	}
	_ = json.Unmarshal(wdFail1.Body.Bytes(), &wdFail1Resp)
	if wdFail1Resp.AlertSent || !wdFail1Resp.AlertRecorded {
		t.Fatalf("expected alert_sent=false & alert_recorded=true on first failing watchdog run, got %+v", wdFail1Resp)
	}
	afterWDMsgs, _ := st.ListChannelMessages(context.Background(), svcChan, models.ChannelTypePerson, 100)
	if len(afterWDMsgs) != 0 {
		t.Fatalf("expected ZERO 777000 messages after watchdog fail, got %d", len(afterWDMsgs))
	}

	// Immediate second failing run for same probe_type must be deduplicated by 5m cooldown
	wdFail2 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/health/watchdog-run", adminTok, map[string]any{
		"probe_type": "playwright_30m",
		"status":     "fail",
		"latency_ms": 9100,
		"summary":    "still failing",
	})
	var wdFail2Resp struct {
		AlertSent     bool `json:"alert_sent"`
		AlertRecorded bool `json:"alert_recorded"`
	}
	_ = json.Unmarshal(wdFail2.Body.Bytes(), &wdFail2Resp)
	if wdFail2Resp.AlertSent || wdFail2Resp.AlertRecorded {
		t.Fatalf("expected second failing watchdog run within 5m cooldown to skip duplicate alert, got %+v", wdFail2Resp)
	}

	// 6. Admin overview & issue list/resolve
	ovRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/health/overview", adminTok, nil)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("health overview failed: %d %s", ovRec.Code, ovRec.Body.String())
	}
	var ov struct {
		Status             string              `json:"status"`
		Uptime24hPct       float64             `json:"uptime_24h_pct"`
		OpenP0             int                 `json:"open_p0"`
		OpenP1             int                 `json:"open_p1"`
		OpenP2             int                 `json:"open_p2"`
		TotalOpenIssues    int                 `json:"total_open_issues"`
		LatestProtocolRun  *models.WatchdogRun `json:"latest_protocol_run"`
		LatestPlaywrightRun *models.WatchdogRun `json:"latest_playwright_run"`
		RecentRuns         []models.WatchdogRun `json:"recent_runs"`
		Components         map[string]any      `json:"components"`
	}
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Status != "critical" || ov.OpenP0 != 1 || ov.OpenP1 != 1 || ov.OpenP2 != 1 || ov.TotalOpenIssues != 3 {
		t.Fatalf("unexpected overview counts/status: %+v", ov)
	}
	if ov.LatestProtocolRun == nil || ov.LatestProtocolRun.Status != "ok" {
		t.Fatalf("expected latest_protocol_run ok, got %+v", ov.LatestProtocolRun)
	}
	if ov.LatestPlaywrightRun == nil || ov.LatestPlaywrightRun.Status != "fail" {
		t.Fatalf("expected latest_playwright_run fail, got %+v", ov.LatestPlaywrightRun)
	}
	if len(ov.RecentRuns) != 3 {
		t.Fatalf("expected 3 recent runs, got %d", len(ov.RecentRuns))
	}
	if ov.Uptime24hPct < 33.0 || ov.Uptime24hPct > 34.0 {
		t.Fatalf("expected ~33.33%% uptime (1 ok / 3 runs), got %.2f", ov.Uptime24hPct)
	}

	// Filter issues by severity=P0
	listRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/health/issues?status=open&severity=P0", adminTok, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list issues failed: %d", listRec.Code)
	}
	var listRes struct {
		Issues []models.TelemetryIssue `json:"issues"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listRes)
	if len(listRes.Issues) != 1 || listRes.Issues[0].ID != rep1.Issue.ID {
		t.Fatalf("expected 1 P0 issue, got %+v", listRes.Issues)
	}

	// Resolve P0 issue
	patchRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/health/issues/"+strconv.FormatInt(rep1.Issue.ID, 10), adminTok, map[string]any{
		"status": "resolved",
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("resolve issue failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	var resolvedResp struct {
		OK    bool                  `json:"ok"`
		Issue models.TelemetryIssue `json:"issue"`
	}
	_ = json.Unmarshal(patchRec.Body.Bytes(), &resolvedResp)
	if !resolvedResp.OK || resolvedResp.Issue.Status != "resolved" || resolvedResp.Issue.ResolvedAt == nil {
		t.Fatalf("expected resolved status and resolved_at timestamp, got %+v", resolvedResp)
	}
}

func TestRound8RateLimiterAliCDNHeaderAndExemptions(t *testing.T) {
	// P0-D4: Without explicit TRUSTED_CDN_HEADER, Ali-CDN-Real-IP MUST NOT override X-Real-IP/XFF!
	rlDefault := NewIPRateLimiter(1, 2, "")
	r1 := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
	r1.RemoteAddr = "172.18.0.5:51234"
	r1.Header.Set("Ali-CDN-Real-IP", "198.51.100.10")
	r1.Header.Set("X-Real-IP", "198.51.100.20")
	r1.Header.Set("X-Forwarded-For", "198.51.100.30")
	if got := rlDefault.clientIP(r1); got != "198.51.100.20" {
		t.Fatalf("without TRUSTED_CDN_HEADER, expected X-Real-IP 198.51.100.20 (ignoring spoofed Ali-CDN-Real-IP), got %q", got)
	}

	// With explicit TRUSTED_CDN_HEADER + matching X-Origin-Auth, trusted proxy honors Ali-CDN-Real-IP.
	rlCDN := NewIPRateLimiterWithCDN(1, 2, "", "Ali-CDN-Real-IP", "origin-secret-123")
	r1.Header.Set("X-Origin-Auth", "origin-secret-123")
	if got := rlCDN.clientIP(r1); got != "198.51.100.10" {
		t.Fatalf("with TRUSTED_CDN_HEADER + valid X-Origin-Auth, expected Ali-CDN-Real-IP 198.51.100.10, got %q", got)
	}

	// From untrusted public IP, proxy headers must be ignored.
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
	r2.RemoteAddr = "203.0.113.77:51234"
	r2.Header.Set("Ali-CDN-Real-IP", "198.51.100.10")
	r2.Header.Set("X-Real-IP", "198.51.100.20")
	if got := rlCDN.clientIP(r2); got != "203.0.113.77" {
		t.Fatalf("expected untrusted peer IP 203.0.113.77, got %q", got)
	}

	// Verify /api/v1/health stays exempt while /api/v1/media/ enforces independent 60/s (burst 200) rate limit (P1-D4).
	st := store.NewMemoryStore()
	srv := NewServer(config.Config{
		JWTSecret:         "test-rl-secret",
		AdminUsername:     "admin",
		AdminPassword:     "Admin123456!",
		MediaDir:          t.TempDir(),
		RateLimitEnabled:  true,
		MiniAppCDNBaseURL: "https://app.aiwl2027.com",
	}, st, nil)
	_ = srv.EnsureDefaultAdmin(context.Background())

	for i := 0; i < 650; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = "172.18.0.5:40000"
		req.Header.Set("X-Real-IP", "198.51.100.99")
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("/api/v1/health should be exempt from genLimiter, got 429 on request %d", i)
		}
	}
	mediaLimited := false
	for i := 0; i < 250; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/media/nonexistent-id", nil)
		req.RemoteAddr = "172.18.0.5:40001"
		req.Header.Set("X-Real-IP", "198.51.100.99")
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			mediaLimited = true
			break
		}
	}
	if !mediaLimited {
		t.Fatalf("P1-D4: expected /api/v1/media/ to trigger 429 after burst 200")
	}
}

func TestRound8MiniAppZipSecurityUploadAndRollback(t *testing.T) {
	srv, _, adminTok, aliceTok, _ := newRound6APITestServer(t)
	srv.cfg.MiniAppCDNBaseURL = "https://app.aiwl2027.com"

	// Create Mini App in oss_static mode with empty initial URL
	createRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":         "game_hosted",
		"title":        "托管游戏中心",
		"bot_username": "game_hosted_bot",
		"hosting_mode": "oss_static",
		"route_mode":   "cdn_first",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create oss_static mini app failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	appID := strconv.FormatInt(created.MiniApp.ID, 10)
	uploadURL := "/api/v1/admin/mini-apps/" + appID + "/upload-package"

	// 1. Security rejections: Zip-Slip (..), .php, symlink, missing index.html
	badCases := []struct {
		name    string
		entries []struct {
			Name    string
			Content string
			Mode    os.FileMode
		}
	}{
		{
			name: "zip-slip traversal",
			entries: []struct {
				Name    string
				Content string
				Mode    os.FileMode
			}{
				{Name: "../evil.html", Content: "<html>bad</html>"},
				{Name: "index.html", Content: "<html>ok</html>"},
			},
		},
		{
			name: "forbidden php extension",
			entries: []struct {
				Name    string
				Content string
				Mode    os.FileMode
			}{
				{Name: "index.html", Content: "<html>ok</html>"},
				{Name: "shell.php", Content: "<?php phpinfo(); ?>"},
			},
		},
		{
			name: "symlink rejected",
			entries: []struct {
				Name    string
				Content string
				Mode    os.FileMode
			}{
				{Name: "index.html", Content: "<html>ok</html>"},
				{Name: "link.txt", Content: "/etc/passwd", Mode: os.ModeSymlink | 0o777},
			},
		},
		{
			name: "missing index.html",
			entries: []struct {
				Name    string
				Content string
				Mode    os.FileMode
			}{
				{Name: "app.js", Content: "console.log(1);"},
			},
		},
	}

	for _, tc := range badCases {
		zb := buildTestZipBytes(t, tc.entries)
		rec := doMultipartZipUpload(t, srv.Handler(), uploadURL, adminTok, "bad.zip", zb, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("case %q: expected 400 Bad Request, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Valid nested-folder ZIP upload with injectable OSS uploader hook
	var uploadedMu sync.Mutex
	uploaded := make(map[string]string) // objectKey -> contentType
	srv.ossUploader = func(_ context.Context, objectKey, contentType string, _ []byte) error {
		uploadedMu.Lock()
		uploaded[objectKey] = contentType
		uploadedMu.Unlock()
		return nil
	}

	zipV1 := buildTestZipBytes(t, []struct {
		Name    string
		Content string
		Mode    os.FileMode
	}{
		{Name: "dist/index.html", Content: "<!doctype html><h1>v1</h1>"},
		{Name: "dist/assets/app.js", Content: "console.log('v1');"},
		{Name: "dist/assets/style.css", Content: "body{color:#fff;}"},
		{Name: "__MACOSX/dist/._index.html", Content: "junk"},
	})
	up1 := doMultipartZipUpload(t, srv.Handler(), uploadURL, adminTok, "bundle-v1.zip", zipV1, "initial release")
	if up1.Code != http.StatusOK {
		t.Fatalf("upload v1 failed: %d %s", up1.Code, up1.Body.String())
	}
	var up1Res struct {
		OK        bool           `json:"ok"`
		Version   int            `json:"version"`
		URL       string         `json:"url"`
		SHA256    string         `json:"sha256"`
		FileCount int            `json:"file_count"`
		SizeBytes int64          `json:"size_bytes"`
		MiniApp   models.MiniApp `json:"mini_app"`
	}
	if err := json.Unmarshal(up1.Body.Bytes(), &up1Res); err != nil {
		t.Fatal(err)
	}
	wantV1URL := "https://app.aiwl2027.com/miniapps/game_hosted/v1/index.html"
	if !up1Res.OK || up1Res.Version != 1 || up1Res.FileCount != 3 || up1Res.URL != wantV1URL || len(up1Res.SHA256) != 64 {
		t.Fatalf("unexpected v1 upload response: %+v", up1Res)
	}
	if up1Res.MiniApp.URL != wantV1URL || up1Res.MiniApp.FallbackURL != wantV1URL || up1Res.MiniApp.CurrentPkgVersion != 1 {
		t.Fatalf("expected mini_app URL & FallbackURL set to v1, got %+v", up1Res.MiniApp)
	}
	uploadedMu.Lock()
	if uploaded["miniapps/game_hosted/v1/index.html"] != "text/html; charset=utf-8" ||
		uploaded["miniapps/game_hosted/v1/assets/app.js"] != "application/javascript; charset=utf-8" ||
		uploaded["miniapps/game_hosted/v1/assets/style.css"] != "text/css; charset=utf-8" {
		t.Fatalf("unexpected uploaded OSS keys/content-types: %+v", uploaded)
	}
	uploadedMu.Unlock()

	// 3. Upload v2 -> version increments to 2
	zipV2 := buildTestZipBytes(t, []struct {
		Name    string
		Content string
		Mode    os.FileMode
	}{
		{Name: "index.html", Content: "<!doctype html><h1>v2</h1>"},
		{Name: "game.wasm", Content: "\x00asm"},
	})
	up2 := doMultipartZipUpload(t, srv.Handler(), uploadURL, adminTok, "bundle-v2.zip", zipV2, "hotfix v2")
	if up2.Code != http.StatusOK {
		t.Fatalf("upload v2 failed: %d %s", up2.Code, up2.Body.String())
	}
	var up2Res struct {
		Version int            `json:"version"`
		URL     string         `json:"url"`
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(up2.Body.Bytes(), &up2Res)
	wantV2URL := "https://app.aiwl2027.com/miniapps/game_hosted/v2/index.html"
	if up2Res.Version != 2 || up2Res.URL != wantV2URL || len(up2Res.MiniApp.PkgHistory) != 2 {
		t.Fatalf("unexpected v2 upload response: %+v", up2Res)
	}

	// 4. Rollback to v1
	rbRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps/"+appID+"/rollback", adminTok, map[string]any{
		"version": 1,
	})
	if rbRec.Code != http.StatusOK {
		t.Fatalf("rollback v1 failed: %d %s", rbRec.Code, rbRec.Body.String())
	}
	var rbRes struct {
		OK      bool           `json:"ok"`
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(rbRec.Body.Bytes(), &rbRes)
	if !rbRes.OK || rbRes.MiniApp.CurrentPkgVersion != 1 || rbRes.MiniApp.FallbackURL != wantV1URL || rbRes.MiniApp.URL != wantV1URL {
		t.Fatalf("expected rollback to restore v1 URL/FallbackURL, got %+v", rbRes.MiniApp)
	}

	// 5. Launch endpoint returns full routing metadata
	launchRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps/"+appID+"/launch", aliceTok, nil)
	if launchRec.Code != http.StatusOK {
		t.Fatalf("launch failed: %d %s", launchRec.Code, launchRec.Body.String())
	}
	var launchData map[string]any
	_ = json.Unmarshal(launchRec.Body.Bytes(), &launchData)
	launchURLStr, _ := launchData["url"].(string)
	tgWebAppDataStr, _ := launchData["tg_web_app_data"].(string)
	if !strings.HasPrefix(launchURLStr, wantV1URL+"#tgWebAppData=") || tgWebAppDataStr == "" || launchData["fallback_url"] != wantV1URL ||
		launchData["route_mode"] != "cdn_first" || launchData["hosting_mode"] != "oss_static" ||
		int(launchData["current_pkg_version"].(float64)) != 1 {
		t.Fatalf("unexpected launch metadata: %+v", launchData)
	}

	// 6. Local fallback hosting when OSS is not configured
	srv.ossUploader = nil
	srv.cfg.OSSSyncEnvFile = ""
	up3 := doMultipartZipUpload(t, srv.Handler(), uploadURL, adminTok, "bundle-v3.zip", zipV2, "local fallback")
	if up3.Code != http.StatusOK {
		t.Fatalf("local fallback upload failed: %d %s", up3.Code, up3.Body.String())
	}
	hostedRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps/"+appID+"/hosted/v3/index.html", "", nil)
	if hostedRec.Code != http.StatusOK || !strings.Contains(hostedRec.Body.String(), "<h1>v2</h1>") {
		t.Fatalf("expected local hosted v3 index.html 200, got %d %s", hostedRec.Code, hostedRec.Body.String())
	}
	if hostedRec.Header().Get("X-Frame-Options") != "" {
		t.Fatalf("expected X-Frame-Options removed on hosted mini-app, got %q", hostedRec.Header().Get("X-Frame-Options"))
	}
}

func TestRound8MiniAppWSRelayEchoMeteringConcurrencyAndQuota(t *testing.T) {
	// 1. Local upstream WebSocket echo server
	var lastUpstreamPath, lastUpstreamQuery string
	var upMu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		lastUpstreamPath = r.URL.Path
		lastUpstreamQuery = r.URL.RawQuery
		upMu.Unlock()
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "bye")
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), mt, data); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	wsUpstreamURL := "ws" + strings.TrimPrefix(upstream.URL, "http") + "/game"

	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	srv.allowLocalProxyTargetsForTest.Store(true)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Create Mini App with WSS relay enabled, ws_max_conns = 2, monthly_quota_gb = 1
	createRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":             "ws_game",
		"title":            "实时联机游戏",
		"bot_username":     "ws_game_bot",
		"url":              "https://game.example.com/",
		"ws_relay_enabled": true,
		"ws_upstream_url":  wsUpstreamURL,
		"ws_max_conns":     2,
		"monthly_quota_gb": 1,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create ws mini app failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	appID := created.MiniApp.ID
	appIDStr := strconv.FormatInt(appID, 10)

	// Verify launch exposes ws_relay_url
	launchRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps/"+appIDStr+"/launch", aliceTok, nil)
	var launchData map[string]any
	_ = json.Unmarshal(launchRec.Body.Bytes(), &launchData)
	if launchData["ws_relay_url"] != "/api/v1/mini-apps/"+appIDStr+"/ws/" {
		t.Fatalf("expected ws_relay_url in launch, got %+v", launchData)
	}

	// Unauthenticated WS attempt -> 401
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/mini-apps/" + appIDStr + "/ws/room42?mode=ranked"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, respUnauth, errUnauth := websocket.Dial(ctx, wsBase, nil)
	if errUnauth == nil || respUnauth == nil || respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated WS relay, err=%v resp=%v", errUnauth, respUnauth)
	}

	// Open connection 1 (token in query param -> must be stripped before reaching upstream)
	c1, _, err := websocket.Dial(ctx, wsBase+"&token="+aliceTok, nil)
	if err != nil {
		t.Fatalf("ws dial c1 failed: %v", err)
	}

	// Verify bidirectional text & binary echo
	if err := c1.Write(ctx, websocket.MessageText, []byte("hello-relay")); err != nil {
		t.Fatalf("c1 write text: %v", err)
	}
	mt, msg, err := c1.Read(ctx)
	if err != nil || mt != websocket.MessageText || string(msg) != "hello-relay" {
		t.Fatalf("unexpected text echo: mt=%v msg=%q err=%v", mt, string(msg), err)
	}

	binPayload := []byte{0xde, 0xad, 0xbe, 0xef, 0x42}
	if err := c1.Write(ctx, websocket.MessageBinary, binPayload); err != nil {
		t.Fatalf("c1 write binary: %v", err)
	}
	mt2, msg2, err := c1.Read(ctx)
	if err != nil || mt2 != websocket.MessageBinary || !bytes.Equal(msg2, binPayload) {
		t.Fatalf("unexpected binary echo: mt=%v msg=%x err=%v", mt2, msg2, err)
	}

	upMu.Lock()
	gotPath, gotQuery := lastUpstreamPath, lastUpstreamQuery
	upMu.Unlock()
	if gotPath != "/game/room42" || strings.Contains(gotQuery, "token=") || !strings.Contains(gotQuery, "mode=ranked") {
		t.Fatalf("unexpected upstream path/query: path=%q query=%q", gotPath, gotQuery)
	}

	// Open connection 2 via Authorization Bearer header -> hits ws_max_conns = 2
	c2, _, err := websocket.Dial(ctx, wsBase, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + aliceTok}},
	})
	if err != nil {
		t.Fatalf("ws dial c2 failed: %v", err)
	}

	// Admin list must expose live ws_active_conns == 2
	adminListRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/mini-apps", adminTok, nil)
	var adminApps struct {
		MiniApps []models.MiniApp `json:"mini_apps"`
	}
	_ = json.Unmarshal(adminListRec.Body.Bytes(), &adminApps)
	foundActive := -1
	for _, a := range adminApps.MiniApps {
		if a.ID == appID {
			foundActive = a.WSActiveConns
		}
	}
	if foundActive != 2 {
		t.Fatalf("expected live ws_active_conns == 2, got %d", foundActive)
	}

	// Connection 3 exceeds ws_max_conns = 2 -> 429 Too Many Requests
	_, resp3, err3 := websocket.Dial(ctx, wsBase+"&token="+aliceTok, nil)
	if err3 == nil || resp3 == nil || resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd concurrent WS connection, err=%v resp=%v", err3, resp3)
	}

	// Close c1 and c2 -> metered bytes flushed & active conns drop to 0
	_ = c1.Close(websocket.StatusNormalClosure, "done")
	_ = c2.Close(websocket.StatusNormalClosure, "done")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.getMiniAppWSActiveConns(appID) == 0 {
			appNow, _ := st.GetMiniAppByID(context.Background(), appID)
			if appNow != nil && appNow.UsedBytesMonth >= int64(2*(len("hello-relay")+len(binPayload))) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	appNow, _ := st.GetMiniAppByID(context.Background(), appID)
	wantMinBytes := int64(2 * (len("hello-relay") + len(binPayload)))
	if appNow == nil || appNow.UsedBytesMonth < wantMinBytes {
		t.Fatalf("expected metered UsedBytesMonth >= %d, got %+v", wantMinBytes, appNow)
	}
	if active := srv.getMiniAppWSActiveConns(appID); active != 0 {
		t.Fatalf("expected ws_active_conns == 0 after close, got %d", active)
	}

	// SSRF protection blocks loopback upstream when test bypass is disabled
	srv.allowLocalProxyTargetsForTest.Store(false)
	_, respSSRF, errSSRF := websocket.Dial(ctx, wsBase+"&token="+aliceTok, nil)
	if errSSRF == nil || respSSRF == nil || respSSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 SSRF block on loopback WS upstream, err=%v resp=%v", errSSRF, respSSRF)
	}
	srv.allowLocalProxyTargetsForTest.Store(true)

	// Monthly traffic quota exceeded -> 429 + 777000 admin alert
	monthKey := time.Now().UTC().Format("2006-01")
	if _, err := st.AddMiniAppRelayBytes(context.Background(), appID, monthKey, 1<<30); err != nil {
		t.Fatal(err)
	}
	_, respQuota, errQuota := websocket.Dial(ctx, wsBase+"&token="+aliceTok, nil)
	if errQuota == nil || respQuota == nil || respQuota.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when monthly quota reached, err=%v resp=%v", errQuota, respQuota)
	}
	svcChan := canonicalPersonChannel(models.SystemServiceUID, "u_admin")
	svcMsgs, _ := st.ListChannelMessages(context.Background(), svcChan, models.ChannelTypePerson, 50)
	if len(svcMsgs) != 0 {
		t.Fatalf("expected ZERO 777000 messages on miniapp monthly quota alert in v4.5, got %d", len(svcMsgs))
	}
	issues, _ := st.ListTelemetryIssues(context.Background(), "open", "", "", 50)
	foundQuotaIssue := false
	for _, iss := range issues {
		if strings.Contains(iss.Message, "流量配额") || strings.Contains(iss.Category, "quota") {
			foundQuotaIssue = true
			break
		}
	}
	if !foundQuotaIssue {
		t.Fatalf("expected monthly quota alert to be persisted in telemetry_issues, got %+v", issues)
	}
}

func TestRound8OSSV4SignatureOfficialVectorAndEnvLoader(t *testing.T) {
	// Official Alibaba Cloud OSS V4 signature test vector:
	// Timestamp: 20250411T064124Z, Region: cn-hangzhou, Bucket: examplebucket, Object: exampleobject
	ts, err := time.Parse("20060102T150405Z", "20250411T064124Z")
	if err != nil {
		t.Fatal(err)
	}
	res := buildOSSV4Signature(ossV4SignInput{
		Method:    http.MethodPut,
		Bucket:    "examplebucket",
		ObjectKey: "exampleobject",
		Headers: map[string]string{
			"content-disposition":  "attachment",
			"content-length":       "3",
			"content-md5":          "ICy5YqxZB1uWSwcVLSNLcA==",
			"content-type":         "text/plain",
			"x-oss-content-sha256": "UNSIGNED-PAYLOAD",
			"x-oss-date":           "20250411T064124Z",
		},
		AdditionalHeaders: []string{"content-disposition", "content-length"},
		Region:            "oss-cn-hangzhou", // verifies "oss-" prefix normalization
		AccessKeyID:       "LTAI_TEST_ONLY_KEY",
		AccessKeySecret:   "yourAccessKeySecret",
		TimestampUTC:      ts,
	})
	if res.CanonicalHash != "c46d96390bdbc2d739ac9363293ae9d710b14e48081fcb22cd8ad54b63136eca" {
		t.Fatalf("canonical hash mismatch:\ngot:  %s\nwant: c46d96390bdbc2d739ac9363293ae9d710b14e48081fcb22cd8ad54b63136eca\ncanonical:\n%q", res.CanonicalHash, res.CanonicalRequest)
	}
	if res.SigningKeyHex != "8a01ff4efcc65ca2cbc75375045c61ab5f3fa8b9a2d84f0add27ef16a25feb3c" {
		t.Fatalf("signing key mismatch: got %s", res.SigningKeyHex)
	}
	if res.Signature != "d3694c2dfc5371ee6acd35e88c4871ac95a7ba01d3a2f476768fe61218590097" {
		t.Fatalf("signature mismatch: got %s", res.Signature)
	}
	wantAuth := "OSS4-HMAC-SHA256 Credential=LTAI_TEST_ONLY_KEY/20250411/cn-hangzhou/oss/aliyun_v4_request,AdditionalHeaders=content-disposition;content-length,Signature=d3694c2dfc5371ee6acd35e88c4871ac95a7ba01d3a2f476768fe61218590097"
	if res.Authorization != wantAuth {
		t.Fatalf("authorization header mismatch:\ngot:  %s\nwant: %s", res.Authorization, wantAuth)
	}

	// Test env file loader + ossV4PutObject against a local mock OSS server
	var gotAuth, gotDate, gotSHA, gotCT, gotPath, gotBody string
	mockOSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotDate = r.Header.Get("x-oss-date")
		gotSHA = r.Header.Get("x-oss-content-sha256")
		gotCT = r.Header.Get("Content-Type")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer mockOSS.Close()

	envFile := filepath.Join(t.TempDir(), "oss-sync.env")
	envContent := strings.Join([]string{
		"# mock test env file (no real credentials)",
		`export OSS_BUCKET="test-miniapps"`,
		`OSS_REGION=oss-cn-hongkong`,
		`OSS_ENDPOINT="` + mockOSS.URL + `"`,
		`OSS_ACCESS_KEY_ID='MOCK_AK_123'`,
		`OSS_ACCESS_KEY_SECRET='MOCK_SK_456'`,
	}, "\n")
	if err := os.WriteFile(envFile, []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadOSSConfigFromEnvFile(envFile)
	if err != nil {
		t.Fatalf("loadOSSConfigFromEnvFile failed: %v", err)
	}
	if loaded.Bucket != "test-miniapps" || loaded.Region != "cn-hongkong" || loaded.AccessKeyID != "MOCK_AK_123" {
		t.Fatalf("unexpected loaded OSS config: %+v", loaded)
	}

	// Use custom RoundTripper that routes virtual-hosted test-miniapps.127.0.0.1 -> mockOSS directly
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Scheme = "http"
			clone.URL.Host = strings.TrimPrefix(mockOSS.URL, "http://")
			return http.DefaultTransport.RoundTrip(clone)
		}),
	}
	if err := ossV4PutObject(context.Background(), loaded, mockClient, "miniapps/demo/v1/index.html", "text/html; charset=utf-8", []byte("<h1>ok</h1>")); err != nil {
		t.Fatalf("ossV4PutObject failed: %v", err)
	}
	if !strings.HasPrefix(gotAuth, "OSS4-HMAC-SHA256 Credential=MOCK_AK_123/") ||
		!strings.Contains(gotAuth, "/cn-hongkong/oss/aliyun_v4_request,AdditionalHeaders=host,Signature=") ||
		gotSHA != "UNSIGNED-PAYLOAD" || gotDate == "" || gotCT != "text/html; charset=utf-8" ||
		gotPath != "/miniapps/demo/v1/index.html" || gotBody != "<h1>ok</h1>" {
		t.Fatalf("unexpected OSS PUT capture: auth=%q date=%q sha=%q ct=%q path=%q body=%q", gotAuth, gotDate, gotSHA, gotCT, gotPath, gotBody)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
