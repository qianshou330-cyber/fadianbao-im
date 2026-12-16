package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func newRound3APIServer(t *testing.T) (*Server, *store.MemoryStore) {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemoryStore()
	cfg := config.Config{
		JWTSecret:           "test-secret-round3",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		DefaultRegMode:      models.RegModeInviteOnly,
	}
	srv := NewServer(cfg, st, nil)
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	return srv, st
}

func TestRound3SMSFailClosedAndWebhookFreshness(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)

	// Switch registration mode to sms_open while SMS is disabled -> MUST fail closed with 503 SMS_DISABLED!
	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeSMSOpen
	sys.SMSEnabled = false
	_ = st.UpdateSettings(ctx, sys)

	body := `{"username":"smsuser01","password":"Password123!","phone":"13800138001","sms_code":"123456"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 SMS_DISABLED fail-closed when sms_open & SMS disabled, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Send SMS code while mode is invite_only -> MUST reject (403)
	sys.RegistrationMode = models.RegModeInviteOnly
	sys.SMSEnabled = true
	_ = st.UpdateSettings(ctx, sys)
	rrSend := httptest.NewRecorder()
	reqSend := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/send", bytes.NewBufferString(`{"phone":"13800138001"}`))
	reqSend.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrSend, reqSend)
	if rrSend.Code == http.StatusOK {
		t.Fatalf("expected SMS send rejected under invite_only mode, got 200")
	}

	// Webhook freshness window (±10 minutes)
	now := time.Now()
	if isFreshSMSWebhookTime("1700000000", now) {
		t.Fatalf("expected stale timestamp 1700000000 to be rejected")
	}
	if !isFreshSMSWebhookTime(now.In(chinaTimeZone).Format("20060102150405"), now) {
		t.Fatalf("expected current China 14-digit timestamp to be accepted")
	}
	if !isFreshSMSWebhookTime(now.UTC().Format(time.RFC3339), now) {
		t.Fatalf("expected current RFC3339 timestamp to be accepted")
	}

	// SMSManager.Prune cleans expired entries safely
	srv.sms.mu.Lock()
	srv.sms.phoneDaily["old_phone"] = []time.Time{now.Add(-48 * time.Hour)}
	srv.sms.mu.Unlock()
	srv.sms.Prune()
	srv.sms.mu.Lock()
	_, stillThere := srv.sms.phoneDaily["old_phone"]
	srv.sms.mu.Unlock()
	if stillThere {
		t.Fatalf("expected SMSManager.Prune to evict stale phoneDaily entry")
	}
}

func TestRound3PhoneNormalizationLogoutPasswordAndAdminMasking(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)

	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeOpen
	sys.TranslateAPIKey = "sk-real-secret-translate-key-999"
	_ = st.UpdateSettings(ctx, sys)

	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(`{"username":"normuser","password":"OldPassword123","phone":"+86 139 1234 5678"}`))
	regReq.Header.Set("Content-Type", "application/json")
	regRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(regRR, regReq)
	if regRR.Code != http.StatusOK {
		t.Fatalf("register failed: %d %s", regRR.Code, regRR.Body.String())
	}
	var regResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(regRR.Body.Bytes(), &regResp)
	if regResp.Token == "" {
		t.Fatalf("empty token on register")
	}

	// Login with 0086 / 86 / spaced phone variants
	for _, variant := range []string{"13912345678", "+8613912345678", "0086 139 1234 5678", "86-139-1234-5678"} {
		loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"`+variant+`","password":"OldPassword123"}`))
		loginReq.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, loginReq)
		if rr.Code != http.StatusOK {
			t.Fatalf("login with phone variant %q failed: %d %s", variant, rr.Code, rr.Body.String())
		}
	}

	// Unconfirmed new device login MUST be rejected (403) when attempting to change password (P0-6 / P0-API-5).
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"normuser","password":"OldPassword123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRR, loginReq)
	var loginResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginResp)
	if loginResp.Token == "" {
		t.Fatalf("empty token on login")
	}
	unconfPwReq := httptest.NewRequest(http.MethodPost, "/api/v1/account/password", bytes.NewBufferString(`{"old_password":"OldPassword123","new_password":"NewPassword456"}`))
	unconfPwReq.Header.Set("Content-Type", "application/json")
	unconfPwReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	unconfPwRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unconfPwRR, unconfPwReq)
	if unconfPwRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unconfirmed session password change, got %d %s", unconfPwRR.Code, unconfPwRR.Body.String())
	}

	// Confirmed original session changes password with old_password, then logs out cleanly.
	pwReq := httptest.NewRequest(http.MethodPost, "/api/v1/account/password", bytes.NewBufferString(`{"old_password":"OldPassword123","new_password":"NewPassword456"}`))
	pwReq.Header.Set("Content-Type", "application/json")
	pwReq.Header.Set("Authorization", "Bearer "+regResp.Token)
	pwRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pwRR, pwReq)
	if pwRR.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/account/password with old_password failed: %d %s", pwRR.Code, pwRR.Body.String())
	}

	// Logout MUST revoke current session so subsequent authenticated call gets 401
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+regResp.Token)
	logoutRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(logoutRR, logoutReq)
	if logoutRR.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/logout failed: %d %s", logoutRR.Code, logoutRR.Body.String())
	}
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+regResp.Token)
	meRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(meRR, meReq)
	if meRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", meRR.Code)
	}

	// Verify TranslateAPIKey is masked in adminViewSettings
	masked := srv.adminViewSettings(sys)
	if masked.TranslateAPIKey == sys.TranslateAPIKey || masked.TranslateAPIKey == "" {
		t.Fatalf("expected TranslateAPIKey masked, got %q", masked.TranslateAPIKey)
	}
}

func TestRound3BuiltinStickersHTTPAndAdminUpsert(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)

	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	_, _ = zw.Write([]byte(`{"v":"5.5.2","w":512,"h":512,"tgs":1,"layers":[]}`))
	_ = zw.Close()

	mockFS := fstest.MapFS{
		"demo.tgs": &fstest.MapFile{Data: gzBuf.Bytes()},
	}
	srv.SetBuiltinStickers(mockFS, func() []models.StickerPack {
		return []models.StickerPack{
			{
				PackID:    "builtin_demo",
				Title:     "官方演示",
				ShortName: "demo",
				IsPublic:  true,
				Items:     []models.StickerItem{{ID: "900101", Emoji: "👋", Format: "tgs", MediaURL: "/api/v1/stickers/builtin/demo.tgs"}},
			},
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stickers/builtin/demo.tgs", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/stickers/builtin/demo.tgs failed: %d", rr.Code)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("invalid gzip body: %v", err)
	}
	raw, _ := io.ReadAll(zr)
	_ = zr.Close()
	if !bytes.Contains(raw, []byte(`"tgs":1`)) {
		t.Fatalf("unexpected tgs payload: %s", string(raw))
	}

	// Admin login & list packs should include built-in pack
	adminLoginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"Admin123456!"}`))
	adminLoginReq.Header.Set("Content-Type", "application/json")
	adminLoginRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(adminLoginRR, adminLoginReq)
	var admResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(adminLoginRR.Body.Bytes(), &admResp)
	if admResp.Token == "" {
		t.Fatalf("admin login failed: %d %s", adminLoginRR.Code, adminLoginRR.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/stickers/packs", nil)
	listReq.Header.Set("Authorization", "Bearer "+admResp.Token)
	listRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK || !bytes.Contains(listRR.Body.Bytes(), []byte("builtin_demo")) {
		t.Fatalf("expected builtin_demo in /api/v1/stickers/packs: code=%d body=%s", listRR.Code, listRR.Body.String())
	}

	upsertBody := `{"pack_id":"pack_adm1","title":"企业定制表情","short_name":"ent_emoji","is_public":true,"is_custom_emoji":true,"items":[{"id":"i1","emoji":"🔥","format":"tgs","media_url":"/api/v1/stickers/builtin/demo.tgs"}]}`
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/stickers", bytes.NewBufferString(upsertBody))
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+admResp.Token)
	upRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upRR, upReq)
	if upRR.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/admin/stickers failed: %d %s", upRR.Code, upRR.Body.String())
	}
	packs, _ := st.ListStickerPacks(ctx, "u_admin")
	if len(packs) == 0 || !packs[0].IsCustomEmoji || packs[0].ShortName != "ent_emoji" {
		t.Fatalf("expected persisted short_name & is_custom_emoji, got %+v", packs)
	}
}
