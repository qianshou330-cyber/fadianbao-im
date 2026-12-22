package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"
	"fadianbao/server/internal/store"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

// faultStore wraps MemoryStore to inject transient DB errors for fail-closed / 503 verification.
type faultStore struct {
	*store.MemoryStore
	mu              sync.Mutex
	failRevokedErr  error
	failGetUserErr  error
}

func (f *faultStore) IsSessionRevoked(ctx context.Context, sessionID string) (bool, error) {
	f.mu.Lock()
	err := f.failRevokedErr
	f.mu.Unlock()
	if err != nil {
		return false, err
	}
	return f.MemoryStore.IsSessionRevoked(ctx, sessionID)
}

func (f *faultStore) GetUserByUID(ctx context.Context, uid string) (*models.User, error) {
	f.mu.Lock()
	err := f.failGetUserErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.MemoryStore.GetUserByUID(ctx, uid)
}

func makeSyntheticPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 255) / max(w, 1)), G: uint8((y * 255) / max(h, 1)), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeMP4Atom(typ string, payload []byte) []byte {
	total := uint32(8 + len(payload))
	out := make([]byte, total)
	binary.BigEndian.PutUint32(out[0:4], total)
	copy(out[4:8], typ[:4])
	copy(out[8:], payload)
	return out
}

func TestRound9Module1PersistentLoginJWTRefresh503AndBanned403(t *testing.T) {
	baseStore := store.NewMemoryStore()
	fs := &faultStore{MemoryStore: baseStore}
	cfg := config.Config{
		JWTSecret:     "round9-m1-secret",
		AdminUsername: "admin",
		AdminPassword: "AdminPass123!",
		MediaDir:      t.TempDir(),
	}
	srv := NewServer(cfg, fs, nil)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	pwHash, _ := bcrypt.GenerateFromPassword([]byte("MemberPass123!"), bcrypt.MinCost)
	alice := &models.User{
		UID: "u_m1_alice", Username: "m1_alice", Nickname: "Alice",
		PasswordHash: string(pwHash), Role: models.RoleMember, Status: "active",
	}
	_ = fs.CreateUser(ctx, alice)

	// 1. Login issues 365-day HS256 JWT + active session
	loginRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login": "m1_alice", "password": "MemberPass123!", "device_name": "Chrome", "platform": "web",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginBody struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)
	claims, err := srv.parseHS256Claims(loginBody.Token)
	if err != nil {
		t.Fatalf("parseHS256Claims: %v", err)
	}
	if ttl := time.Until(claims.ExpiresAt.Time); ttl < 360*24*time.Hour {
		t.Fatalf("expected ~365d JWT TTL, got %v", ttl)
	}

	// 2. Reject alg:none forged JWT
	noneTok, _ := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if r := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", noneTok, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for alg=none JWT, got %d", r.Code)
	}

	// 3. Sliding X-Fdb-Refresh-Token header emitted when remaining < 90 days + POST /api/v1/auth/refresh works
	nearExpClaims := &Claims{
		UID:       alice.UID,
		Username:  alice.Username,
		Role:      alice.Role,
		SessionID: claims.SessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   alice.UID,
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-300 * 24 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(30 * 24 * time.Hour)),
		},
	}
	nearTok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, nearExpClaims).SignedString([]byte(cfg.JWTSecret))
	meRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", nearTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on near-expiry token, got %d %s", meRec.Code, meRec.Body.String())
	}
	if refreshedHdr := meRec.Header().Get("X-Fdb-Refresh-Token"); refreshedHdr == "" {
		t.Fatalf("expected sliding X-Fdb-Refresh-Token header when remaining < 90d")
	}

	refRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/refresh", nearTok, nil)
	if refRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/refresh failed: %d %s", refRec.Code, refRec.Body.String())
	}
	var refBody struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(refRec.Body.Bytes(), &refBody)
	refClaims, err := srv.parseHS256Claims(refBody.Token)
	if err != nil || time.Until(refClaims.ExpiresAt.Time) < 360*24*time.Hour {
		t.Fatalf("refreshed token should have fresh 365d expiry, err=%v", err)
	}

	// 4. Transient DB error in IsSessionRevoked or GetUserByUID MUST return 503 (NEVER 401!)
	fs.mu.Lock()
	fs.failRevokedErr = errors.New("pq: connection reset by peer")
	fs.mu.Unlock()
	if r503 := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", loginBody.Token, nil); r503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on DB error in IsSessionRevoked, got %d %s", r503.Code, r503.Body.String())
	}
	fs.mu.Lock()
	fs.failRevokedErr = nil
	fs.failGetUserErr = errors.New("pq: timeout")
	fs.mu.Unlock()
	if r503 := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", loginBody.Token, nil); r503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on DB error in GetUserByUID, got %d %s", r503.Code, r503.Body.String())
	}
	fs.mu.Lock()
	fs.failGetUserErr = nil
	fs.mu.Unlock()

	// 5. Missing session in MemoryStore fails closed (401)
	ghostTok, _ := srv.signJWTWithSession(alice, "sess_does_not_exist")
	if rGhost := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", ghostTok, nil); rGhost.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-existent session (fail-closed), got %d", rGhost.Code)
	}

	// 6. Disabled user receives 403 ACCOUNT_BANNED
	disabled := "disabled"
	_, _ = fs.AdminUpdateUser(ctx, alice.UID, nil, nil, &disabled, nil, nil)
	banRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/auth/me", loginBody.Token, nil)
	if banRec.Code != http.StatusForbidden || !strings.Contains(banRec.Body.String(), "ACCOUNT_BANNED") {
		t.Fatalf("expected 403 ACCOUNT_BANNED for disabled user, got %d %s", banRec.Code, banRec.Body.String())
	}
}

func TestRound9Module2InApp777000OTPAndForceSMSFallback(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	_ = aliceTok
	ctx := context.Background()

	// SMS gateway is DISABLED, yet existing logged-in user (alice has sess_alice + phone 13800138001) gets 777000 in-app OTP!
	sendRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/sms/send", "", map[string]any{
		"phone": "13800138001", "scene": "auth",
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for in-app 777000 OTP even with SMS disabled, got %d %s", sendRec.Code, sendRec.Body.String())
	}
	var sendResp struct {
		OK              bool   `json:"ok"`
		DeliveryChannel string `json:"delivery_channel"`
		CanFallbackSMS  bool   `json:"can_fallback_sms"`
		CooldownSec     int    `json:"cooldown_sec"`
	}
	_ = json.Unmarshal(sendRec.Body.Bytes(), &sendResp)
	if sendResp.DeliveryChannel != "app" || sendResp.CanFallbackSMS || sendResp.CooldownSec != 60 {
		t.Fatalf("unexpected app OTP send response: %+v", sendResp)
	}

	// Extract 6-digit OTP from alice's 777000 service chat
	svcChan := canonicalPersonChannel(models.SystemServiceUID, "u_r6_alice")
	msgs, _ := st.ListChannelMessages(ctx, svcChan, models.ChannelTypePerson, 20)
	if len(msgs) == 0 {
		t.Fatalf("expected 777000 OTP message in alice's service chat")
	}
	var otp string
	var pm map[string]any
	_ = json.Unmarshal([]byte(msgs[len(msgs)-1].PayloadJSON), &pm)
	txt, _ := pm["text"].(string)
	for i := 0; i+6 <= len(txt); i++ {
		seg := txt[i : i+6]
		allDigits := true
		for j := 0; j < 6; j++ {
			if seg[j] < '0' || seg[j] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits && seg != "777000" {
			otp = seg
			break
		}
	}
	if otp == "" {
		t.Fatalf("could not extract 6-digit OTP from 777000 message: %s", txt)
	}

	// Verify login succeeds with "app" OTP even while SMS gateway is disabled!
	loginRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/sms/login-or-register", "", map[string]any{
		"phone": "13800138001", "sms_code": otp,
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("expected 200 verifying app-channel OTP with SMS disabled, got %d %s", loginRec.Code, loginRec.Body.String())
	}

	// Enable mock SMS gateway and test immediate force_sms upgrade bypassing app cooldown!
	var smsMu sync.Mutex
	var smsCalled int
	var lastSMSCode string
	smsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		content := r.FormValue("content")
		var extracted string
		for i := 0; i+6 <= len(content); i++ {
			seg := content[i : i+6]
			ok := true
			for j := 0; j < 6; j++ {
				if seg[j] < '0' || seg[j] > '9' {
					ok = false
					break
				}
			}
			if ok {
				extracted = seg
				break
			}
		}
		smsMu.Lock()
		smsCalled++
		lastSMSCode = extracted
		smsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","Message":"ok","RemainPoint":999,"TaskID":"t_r9","SuccessCounts":1}`))
	}))
	defer smsMock.Close()

	srv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.SMSEnabled = true
	sys.SMSGatewayURL = smsMock.URL + "/v2sms.aspx"
	sys.SMSUserID = "100"
	sys.SMSAccount = "demoacct"
	sys.SMSPassword = "demopass"
	sys.SMSTemplate = "【发电报】验证码：{code}"
	_ = st.UpdateSettings(ctx, sys)
	srv.sms.nowFn = func() time.Time { return time.Now().Add(3 * time.Minute) }

	// Step 1: default send -> "app" with can_fallback_sms=true
	rApp := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/sms/send", "", map[string]any{"phone": "13800138001"})
	if rApp.Code != http.StatusOK {
		t.Fatalf("rApp failed: %d %s", rApp.Code, rApp.Body.String())
	}
	_ = json.Unmarshal(rApp.Body.Bytes(), &sendResp)
	smsMu.Lock()
	c1 := smsCalled
	smsMu.Unlock()
	if sendResp.DeliveryChannel != "app" || !sendResp.CanFallbackSMS || c1 != 0 {
		t.Fatalf("expected app delivery without SMS call, got %+v smsCalled=%d", sendResp, c1)
	}

	// Step 2: immediate force_sms=true (within 60s!) MUST upgrade to SMS gateway
	rSMS := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/sms/send", "", map[string]any{"phone": "13800138001", "force_sms": true})
	if rSMS.Code != http.StatusOK {
		t.Fatalf("force_sms fallback failed: %d %s", rSMS.Code, rSMS.Body.String())
	}
	_ = json.Unmarshal(rSMS.Body.Bytes(), &sendResp)
	smsMu.Lock()
	c2, code2 := smsCalled, lastSMSCode
	smsMu.Unlock()
	if sendResp.DeliveryChannel != "sms" || c2 != 1 || len(code2) != 6 {
		t.Fatalf("expected sms fallback delivery, got %+v smsCalled=%d code=%q", sendResp, c2, code2)
	}
}

func TestRound9Module3SessionBannerMaskedIPAndAtomicWSKick4001And4003(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// 1. Login device 1 and connect real WebSocket
	l1 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login": "r6_alice", "password": "MemberPass123!", "device_name": "Device-1", "platform": "web",
	})
	if l1.Code != http.StatusOK {
		t.Fatalf("login1: %d %s", l1.Code, l1.Body.String())
	}
	var lr1 struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(l1.Body.Bytes(), &lr1)

	waitWSReady := func(conn *websocket.Conn, label string) {
		t.Helper()
		for i := 0; i < 6; i++ {
			rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
			_, raw, rerr := conn.Read(rctx)
			rcancel()
			if rerr != nil {
				t.Fatalf("%s wait ws.ready failed: %v", label, rerr)
			}
			if strings.Contains(string(raw), `"ws.ready"`) {
				return
			}
		}
		t.Fatalf("%s did not receive ws.ready", label)
	}

	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ws1, _, err := websocket.Dial(dialCtx, wsURL+"?token="+lr1.Token, nil)
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()
	waitWSReady(ws1, "ws1")

	// 2. Login device 2 -> marks session unconfirmed=true and pushes session.new_authorization to ws1!
	l2 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login": "r6_alice", "password": "MemberPass123!", "device_name": "Device-2", "platform": "web",
	})
	if l2.Code != http.StatusOK {
		t.Fatalf("login2: %d %s", l2.Code, l2.Body.String())
	}
	var lr2 struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(l2.Body.Bytes(), &lr2)
	c2, _ := srv.parseHS256Claims(lr2.Token)

	// Read events on ws1 until session.new_authorization arrives
	gotBanner := false
	for i := 0; i < 6; i++ {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		_, raw, rerr := ws1.Read(rctx)
		rcancel()
		if rerr != nil {
			break
		}
		if strings.Contains(string(raw), "session.new_authorization") {
			gotBanner = true
			break
		}
	}
	if !gotBanner {
		t.Fatalf("expected existing ws1 device to receive session.new_authorization banner event")
	}

	// 3. List sessions masks IP as 安全加密连接 & shows Device-2 unconfirmed=true
	listRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/account/sessions", lr1.Token, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list sessions: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Sessions []models.UserSession `json:"sessions"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	foundD2Unconfirmed := false
	for _, s := range listResp.Sessions {
		if s.IPAddr != "安全加密连接" {
			t.Fatalf("expected masked IP 安全加密连接, got %q", s.IPAddr)
		}
		if s.SessionID == c2.SessionID && s.Unconfirmed {
			foundD2Unconfirmed = true
		}
	}
	if !foundD2Unconfirmed {
		t.Fatalf("expected Device-2 session %s to be unconfirmed=true", c2.SessionID)
	}

	// 4. P0-6: Unconfirmed device MUST NOT self-confirm; primary confirmed device (aliceTok) confirms Device-2!
	selfConfRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/sessions/"+c2.SessionID, lr2.Token, map[string]any{"confirmed": true})
	if selfConfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unconfirmed self-confirmation, got %d %s", selfConfRec.Code, selfConfRec.Body.String())
	}
	confRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/sessions/"+c2.SessionID, aliceTok, map[string]any{"confirmed": true})
	if confRec.Code != http.StatusOK {
		t.Fatalf("confirm session failed: %d %s", confRec.Code, confRec.Body.String())
	}
	dbS2, _ := st.GetSessionByID(ctx, c2.SessionID)
	if dbS2 == nil || dbS2.Unconfirmed {
		t.Fatalf("expected Device-2 unconfirmed=false after confirm, got %+v", dbS2)
	}

	// 5. Connect ws2, wait for ws.ready, then revoke Device-2 from primary device -> ws2 MUST receive session.revoked + CloseCode 4001!
	ws2, _, err := websocket.Dial(dialCtx, wsURL+"?token="+lr2.Token, nil)
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()
	waitWSReady(ws2, "ws2")

	delRec := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/account/sessions/"+c2.SessionID, aliceTok, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("revoke session failed: %d %s", delRec.Code, delRec.Body.String())
	}
	sawRevoked := false
	var closeStatus websocket.StatusCode
	for i := 0; i < 6; i++ {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		_, raw, rerr := ws2.Read(rctx)
		rcancel()
		if rerr != nil {
			closeStatus = websocket.CloseStatus(rerr)
			break
		}
		if strings.Contains(string(raw), "session.revoked") {
			sawRevoked = true
		}
	}
	if !sawRevoked || closeStatus != websocket.StatusCode(4001) {
		t.Fatalf("expected ws2 to receive session.revoked and close code 4001, got sawRevoked=%v closeStatus=%d", sawRevoked, closeStatus)
	}

	// 6. Admin bans alice -> ws1 MUST receive session.revoked + CloseCode 4003!
	banRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{"status": "disabled"})
	if banRec.Code != http.StatusOK {
		t.Fatalf("admin ban alice failed: %d %s", banRec.Code, banRec.Body.String())
	}
	sawBanEvent := false
	var banCloseStatus websocket.StatusCode
	for i := 0; i < 6; i++ {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		_, raw, rerr := ws1.Read(rctx)
		rcancel()
		if rerr != nil {
			banCloseStatus = websocket.CloseStatus(rerr)
			break
		}
		if strings.Contains(string(raw), "session.revoked") {
			sawBanEvent = true
		}
	}
	if !sawBanEvent || banCloseStatus != websocket.StatusCode(4003) {
		t.Fatalf("expected ws1 to receive session.revoked and close code 4003 on ban, got sawBanEvent=%v closeStatus=%d", sawBanEvent, banCloseStatus)
	}
}

func TestRound9Module5WatchdogTokenPurgeLegacy777000AndAdminNotifications(t *testing.T) {
	srv, st, adminTok, _, _ := newRound6APITestServer(t)
	ctx := context.Background()

	// 1. X-Watchdog-Token authenticates /api/v1/admin/health/* WITHOUT creating any login session!
	wdReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/overview", nil)
	wdReq.Header.Set("X-Watchdog-Token", srv.EffectiveWatchdogToken())
	wdRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wdRec, wdReq)
	if wdRec.Code != http.StatusOK {
		t.Fatalf("watchdog token overview failed: %d %s", wdRec.Code, wdRec.Body.String())
	}
	if !strings.Contains(wdRec.Body.String(), "unread_alerts_count") || !strings.Contains(wdRec.Body.String(), "recent_alerts") {
		t.Fatalf("expected unread_alerts_count and recent_alerts in overview, got %s", wdRec.Body.String())
	}
	// Invalid watchdog token rejected with 401
	badWD := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/overview", nil)
	badWD.Header.Set("X-Watchdog-Token", "wrong-token")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badWD)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong X-Watchdog-Token, got %d", badRec.Code)
	}

	// 2. Purge legacy 777000 watchdog/telemetry messages while preserving real login OTP messages
	svcChan := canonicalPersonChannel(models.SystemServiceUID, "u_admin")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "legacy_wd_1", ChannelID: svcChan, ChannelType: models.ChannelTypePerson,
		FromUID: models.SystemServiceUID, MsgType: models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"【故障告警 [P0]】测试巡检告警"}`,
	})
	_, _ = st.GetOrCreateMTProtoMsgID(ctx, "legacy_wd_1")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "legit_otp_1", ChannelID: svcChan, ChannelType: models.ChannelTypePerson,
		FromUID: models.SystemServiceUID, MsgType: models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"【登录验证码】您的登录验证码为 123456"}`,
	})
	purgeRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/health/purge-legacy-777000", adminTok, nil)
	if purgeRec.Code != http.StatusOK {
		t.Fatalf("purge-legacy-777000 failed: %d %s", purgeRec.Code, purgeRec.Body.String())
	}
	var purgeResp struct {
		PurgedCount int `json:"purged_count"`
	}
	_ = json.Unmarshal(purgeRec.Body.Bytes(), &purgeResp)
	if purgeResp.PurgedCount != 1 {
		t.Fatalf("expected exactly 1 legacy watchdog message purged, got %d", purgeResp.PurgedCount)
	}
	if rem, _ := st.ListChannelMessages(ctx, svcChan, models.ChannelTypePerson, 20); len(rem) != 1 || rem[0].MessageID != "legit_otp_1" {
		t.Fatalf("expected legit OTP preserved after purge, got %+v", rem)
	}

	// 3. Admin Official Notification Service: preview -> send -> history
	rem := "VIP高价值会员"
	_, _ = st.AdminUpdateUserExtra(ctx, "u_r6_alice", models.AdminUserExtraPatch{AdminRemark: &rem})
	prevRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/notifications/preview", adminTok, map[string]any{
		"target_mode": "keyword",
		"keyword":     "VIP高价值",
		"remark_only": true,
	})
	if prevRec.Code != http.StatusOK {
		t.Fatalf("preview failed: %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevResp struct {
		Total int `json:"total"`
		Users []struct {
			UID string `json:"uid"`
		} `json:"users"`
	}
	_ = json.Unmarshal(prevRec.Body.Bytes(), &prevResp)
	if prevResp.Total != 1 || prevResp.Users[0].UID != "u_r6_alice" {
		t.Fatalf("expected preview to match only alice by remark_only, got %+v", prevResp)
	}

	sendRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/notifications/send", adminTok, map[string]any{
		"title":        "重要维护通知",
		"text":         "今晚 23:00 升级维护 5 分钟",
		"show_banner":  true,
		"target_mode":  "keyword",
		"keyword":      "VIP高价值",
		"remark_only":  true,
		"exclude_uids": []string{"u_r6_bob"},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("admin notify send failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	var sendOut struct {
		OK   bool                         `json:"ok"`
		Task models.AdminNotificationTask `json:"task"`
	}
	_ = json.Unmarshal(sendRec.Body.Bytes(), &sendOut)
	if !sendOut.OK || sendOut.Task.SentCount != 1 {
		t.Fatalf("unexpected notification task result: %+v", sendOut)
	}
	aliceSvc, _ := st.ListChannelMessages(ctx, canonicalPersonChannel(models.SystemServiceUID, "u_r6_alice"), models.ChannelTypePerson, 20)
	if len(aliceSvc) == 0 || !strings.Contains(aliceSvc[len(aliceSvc)-1].PayloadJSON, "重要维护通知") {
		t.Fatalf("expected 777000 notification delivered to alice, got %+v", aliceSvc)
	}

	histRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/notifications/history", adminTok, nil)
	if histRec.Code != http.StatusOK || !strings.Contains(histRec.Body.String(), "重要维护通知") {
		t.Fatalf("expected task in notification history, got %d %s", histRec.Code, histRec.Body.String())
	}
}

func TestRound9Module6MediaCDNComplianceMultiMdatFastStartAndBackfill(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	srv.cfg.MediaCDNBaseURL = "https://cdn.example.invalid"
	ctx := context.Background()

	// 1. Public config exposes media_cdn_base_url & default route_sign_public_key
	pubRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	var pub map[string]any
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pub)
	if pub["media_cdn_base_url"] != "https://cdn.example.invalid" {
		t.Fatalf("expected media_cdn_base_url in public config, got %v", pub["media_cdn_base_url"])
	}
	if pub["route_sign_public_key"] != config.DefaultRouteSignPublicKey {
		t.Fatalf("expected default route_sign_public_key, got %v", pub["route_sign_public_key"])
	}

	// 2. Upload PNG -> signed CDN download gets Cache-Control public immutable + ACAO *, token-only gets private no-store + ACAO *
	pngData := makeSyntheticPNG(t, 640, 480)
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	p, _ := mw.CreateFormFile("file", "photo.png")
	_, _ = p.Write(pngData)
	_ = mw.WriteField("kind", "image")
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload image failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upResp struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upResp)
	if upResp.File.PreviewURL == "" || upResp.File.DisplayURL == "" || upResp.File.ThumbDataURI == "" {
		t.Fatalf("expected image pyramid PreviewURL/DisplayURL/ThumbDataURI, got %+v", upResp.File)
	}
	if dbMF, _ := st.GetMediaFile(ctx, upResp.File.FileID); dbMF == nil || dbMF.ThumbKey == "" {
		t.Fatalf("expected stored ThumbKey in DB, got %+v", dbMF)
	}

	// Signed URL request
	sigPath := strings.TrimPrefix(upResp.File.URL, "https://cdn.example.invalid")
	sigRec := doReq(t, srv.Handler(), http.MethodGet, sigPath, "", nil)
	if sigRec.Code != http.StatusOK {
		t.Fatalf("signed media download failed: %d", sigRec.Code)
	}
	if cc := sigRec.Header().Get("Cache-Control"); !strings.Contains(cc, "public") || !strings.Contains(cc, "immutable") {
		t.Fatalf("expected public immutable Cache-Control on signed media URL, got %q", cc)
	}
	if acao := sigRec.Header().Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Fatalf("expected ACAO * on signed media URL, got %q", acao)
	}

	// Token-only request (no sig)
	tokRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+upResp.File.FileID, aliceTok, nil)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token-only media download failed: %d", tokRec.Code)
	}
	if cc := tokRec.Header().Get("Cache-Control"); !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
		t.Fatalf("expected private, no-store on token-only media URL, got %q", cc)
	}
	if acao := tokRec.Header().Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Fatalf("expected ACAO * on token-only media URL, got %q", acao)
	}

	// 3. Missing video poster MUST return 404 (NEVER fall through to full MP4 bytes!)
	vidPath := filepath.Join(srv.cfg.MediaDir, "m_vid_noposter.mp4")
	_ = os.WriteFile(vidPath, []byte("fake-mp4-video-bytes-never-return-as-poster"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "m_vid_noposter", UploaderUID: "u_r6_alice", Kind: "video",
		FileName: "clip.mp4", MimeType: "video/mp4", SizeBytes: 42, StorageKey: "m_vid_noposter.mp4",
	})
	posterRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/m_vid_noposter?variant=poster", aliceTok, nil)
	if posterRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when video poster missing (NEVER fall through to MP4), got %d", posterRec.Code)
	}

	// 4. Multi-mdat MP4 FastStart relocation: shifts ONLY chunk offsets < oldMoovOffset!
	ftyp := makeMP4Atom("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdat1 := makeMP4Atom("mdat", []byte("first-mdat-payload-1234567890"))
	mdat2 := makeMP4Atom("mdat", []byte("second-mdat-payload-abcdefghij"))

	oldMdat1DataOff := uint32(len(ftyp) + 8)
	// Build stco payload: version/flags(4) + count(4=2) + offset1(4) + offset2(4)
	// We'll first compute moov size to know exact offset of mdat2 after moov.
	dummyStco := make([]byte, 16)
	binary.BigEndian.PutUint32(dummyStco[4:8], 2)
	stcoAtom := makeMP4Atom("stco", dummyStco)
	stblAtom := makeMP4Atom("stbl", stcoAtom)
	minfAtom := makeMP4Atom("minf", stblAtom)
	mdiaAtom := makeMP4Atom("mdia", minfAtom)
	trakAtom := makeMP4Atom("trak", mdiaAtom)
	moovSize := len(makeMP4Atom("moov", trakAtom))
	oldMoovOff := uint32(len(ftyp) + len(mdat1))
	oldMdat2DataOff := oldMoovOff + uint32(moovSize) + 8

	realStco := make([]byte, 16)
	binary.BigEndian.PutUint32(realStco[4:8], 2)
	binary.BigEndian.PutUint32(realStco[8:12], oldMdat1DataOff)
	binary.BigEndian.PutUint32(realStco[12:16], oldMdat2DataOff)
	moov := makeMP4Atom("moov", makeMP4Atom("trak", makeMP4Atom("mdia", makeMP4Atom("minf", makeMP4Atom("stbl", makeMP4Atom("stco", realStco))))))

	multiPath := filepath.Join(t.TempDir(), "multi_mdat.mp4")
	var mp4Buf bytes.Buffer
	mp4Buf.Write(ftyp)
	mp4Buf.Write(mdat1)
	mp4Buf.Write(moov)
	mp4Buf.Write(mdat2)
	_ = os.WriteFile(multiPath, mp4Buf.Bytes(), 0o644)

	relocated, fsReady, err := RelocateMP4MoovFastStart(multiPath)
	if err != nil || !relocated || !fsReady {
		t.Fatalf("multi-mdat faststart failed: relocated=%v fsReady=%v err=%v", relocated, fsReady, err)
	}
	afterBytes, _ := os.ReadFile(multiPath)
	// Locate stco inside relocated moov (which is now immediately after ftyp)
	stcoIdx := bytes.Index(afterBytes, []byte("stco"))
	if stcoIdx < 0 {
		t.Fatalf("stco missing after faststart relocation")
	}
	newOff1 := binary.BigEndian.Uint32(afterBytes[stcoIdx+12 : stcoIdx+16])
	newOff2 := binary.BigEndian.Uint32(afterBytes[stcoIdx+16 : stcoIdx+20])
	if newOff1 != oldMdat1DataOff+uint32(moovSize) {
		t.Fatalf("expected mdat1 offset shifted by +%d to %d, got %d", moovSize, oldMdat1DataOff+uint32(moovSize), newOff1)
	}
	if newOff2 != oldMdat2DataOff {
		t.Fatalf("expected mdat2 offset (after old moov) UNCHANGED at %d, got %d", oldMdat2DataOff, newOff2)
	}

	// 5. Backfill endpoint populates missing thumbs/dims on legacy image row
	legRel := "m_legacy_img.png"
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, legRel), pngData, 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "m_legacy_img", UploaderUID: "u_r6_alice", Kind: "image",
		FileName: "legacy.png", MimeType: "image/png", SizeBytes: int64(len(pngData)), StorageKey: legRel,
	})
	bfRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/media/backfill", adminTok, map[string]any{"limit": 100})
	if bfRec.Code != http.StatusOK {
		t.Fatalf("media backfill failed: %d %s", bfRec.Code, bfRec.Body.String())
	}
	legAfter, _ := st.GetMediaFile(ctx, "m_legacy_img")
	if legAfter == nil || legAfter.ThumbKey == "" || legAfter.Width != 640 || legAfter.Height != 480 {
		t.Fatalf("expected backfill to populate ThumbKey & dims, got %+v", legAfter)
	}
}

func TestRound9Module7CommercialFixesAndModule8AntiDDoSAndModule9CallsAPNs(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()

	// --- Module 7: >100 dialogs cap raised to 500 ---
	for i := 0; i < 115; i++ {
		gid := fmt.Sprintf("g_dlg_%03d", i)
		_ = st.CreateGroup(ctx, &models.Group{
			GroupID: gid, Name: fmt.Sprintf("Group %03d", i), OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
		})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: fmt.Sprintf("m_dlg_%03d", i), ChannelID: gid, ChannelType: models.ChannelTypeGroup,
			FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"hi"}`,
		})
	}
	dlgs, _, err := st.ListDialogs(ctx, "u_r6_alice", false, "", 200)
	if err != nil || len(dlgs) < 115 {
		t.Fatalf("expected >=115 dialogs (cap raised to 500), got %d err=%v", len(dlgs), err)
	}

	// --- Module 7: Block forwarding recalled messages + anti_recall_policy=disabled hides for admin too ---
	// Explicitly select keep_with_notice mode (Round 10 default is hide_member_revoke).
	sysInit, _ := st.GetSettings(ctx)
	sysInit.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	_ = st.UpdateSettings(ctx, sysInit)
	sentRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "msg_type": 1, "payload": map[string]any{"type": 1, "text": "secret msg"},
	})
	if sentRec.Code != http.StatusOK && sentRec.Code != http.StatusCreated {
		t.Fatalf("send msg failed: %d %s", sentRec.Code, sentRec.Body.String())
	}
	var sentOut struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sentRec.Body.Bytes(), &sentOut)
	// Recall message
	recRecall := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "message_id": sentOut.Message.MessageID,
	})
	if recRecall.Code != http.StatusOK {
		t.Fatalf("recall failed: %d %s", recRecall.Code, recRecall.Body.String())
	}
	// Forwarding recalled message MUST be rejected
	fwdRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"source_message_ids": []string{sentOut.Message.MessageID},
		"targets":            []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	})
	if fwdRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when forwarding recalled message, got %d %s", fwdRec.Code, fwdRec.Body.String())
	}
	// anti_recall_policy=disabled hides recalled messages even for admin!
	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallPolicy = models.PolicyDisabled
	_ = st.UpdateSettings(ctx, sys)
	histAdm := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+canonicalPersonChannel("u_r6_alice", "u_r6_bob")+"&channel_type=1", adminTok, nil)
	if strings.Contains(histAdm.Body.String(), sentOut.Message.MessageID) {
		t.Fatalf("expected recalled message hidden even for admin when anti_recall_policy=disabled, got %s", histAdm.Body.String())
	}

	// --- Module 7: Identical username does NOT burn username_locked ---
	_, _ = st.UpdateUsernameWithLock(ctx, "u_r6_bob", "r6_bob", true)
	bobAfter, _ := st.GetUserByUID(ctx, "u_r6_bob")
	if bobAfter.UsernameLocked {
		t.Fatalf("updating profile with identical username MUST NOT lock username")
	}

	// --- Module 7: Reject adding sys_777000 as contact ---
	_, _ = srv.SendServiceNotification(ctx, "u_r6_alice", "test", "ensure 777000", false)
	if addSys := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", aliceTok, map[string]any{"peer_uid": models.SystemServiceUID}); addSys.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 adding sys_777000 as contact, got %d %s", addSys.Code, addSys.Body.String())
	}

	// --- Module 8: Bounded LRU RateLimiter & strict TRUSTED_PROXY_CIDRS ---
	rl := NewIPRateLimiter(5, 10, "10.88.0.0/24")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rl.Allow(fmt.Sprintf("ip-%d-%d", id, j))
			}
		}(i)
	}
	wg.Wait()
	untrustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	untrustedReq.RemoteAddr = "203.0.113.9:12345"
	untrustedReq.Header.Set("X-Forwarded-For", "198.51.100.77")
	if gotIP := rl.clientIP(untrustedReq); gotIP != "203.0.113.9" {
		t.Fatalf("untrusted peer MUST NOT spoof XFF, got %q", gotIP)
	}
	trustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	trustedReq.RemoteAddr = "10.88.0.5:12345"
	trustedReq.Header.Set("X-Real-IP", "198.51.100.77")
	trustedReq.Header.Set("Ali-CDN-Real-IP", "198.51.100.88")
	if gotIP := rl.clientIP(trustedReq); gotIP != "198.51.100.77" {
		t.Fatalf("trusted proxy without TRUSTED_CDN_HEADER should honor X-Real-IP 198.51.100.77, got %q", gotIP)
	}

	// --- Module 8: Canonical Ed25519 SignedManifest verification ---
	kp, err := routesign.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := routesign.Sign(routesign.RoutePayload{
		Version:   2,
		ClusterID: "fdb-r9",
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		Endpoints: []routesign.Endpoint{{
			ID: "edge-1", APIURL: "https://api.example.invalid", WSURL: "wss://api.example.invalid/ws",
			MTProtoHost: "mt.example.invalid", MTProtoPort: 18802, MTProtoWSURL: "wss://api.example.invalid/mtproto-ws", Priority: 1,
		}},
	}, kp.PrivateKeyB64)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := routesign.Verify(manifest, kp.PublicKeyB64, time.Now().UTC())
	if err != nil || verified.Version != 2 || verified.Endpoints[0].MTProtoWSURL != "wss://api.example.invalid/mtproto-ws" {
		t.Fatalf("canonical Ed25519 verify failed: err=%v verified=%+v", err, verified)
	}

	// --- Module 9: Role-aware /api/v1/features, RFC 8489 TURN, Web Call Bridge & APNs HTTP/2 ES256 mock ---
	admFeatRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/features", adminTok, nil)
	memFeatRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/features", aliceTok, nil)
	var admFeat, memFeat map[string]any
	_ = json.Unmarshal(admFeatRec.Body.Bytes(), &admFeat)
	_ = json.Unmarshal(memFeatRec.Body.Bytes(), &memFeat)
	if admFeat["allow_voice_call"] != true || memFeat["allow_voice_call"] != false || memFeat["allow_incoming_admin_call"] != true {
		t.Fatalf("unexpected role-aware features: admin=%+v member=%+v", admFeat, memFeat)
	}

	// RFC 8489 HMAC-SHA1 TURN credentials verification
	tc := GenerateTURNCredentials("turn.example.invalid", 3478, "super-turn-secret", "u_r6_alice", 3600)
	if tc == nil {
		t.Fatalf("expected non-nil TURN credentials")
	}
	mac := hmac.New(sha1.New, []byte("super-turn-secret"))
	_, _ = mac.Write([]byte(tc.Username))
	if expected := base64.StdEncoding.EncodeToString(mac.Sum(nil)); tc.Password != expected {
		t.Fatalf("TURN RFC 8489 HMAC-SHA1 mismatch: got %q want %q", tc.Password, expected)
	}

	// Web Call Bridge E2E: admin requests -> bob receives/accepts -> admin confirms -> signaling -> missed discard
	srv.cfg.TURNHost = "turn.example.invalid"
	srv.cfg.TURNPort = 3478
	srv.cfg.TURNSecret = "super-turn-secret"
	dhRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/calls/mtproto/dh-config", adminTok, nil)
	if dhRec.Code != http.StatusOK || !strings.Contains(dhRec.Body.String(), `"g":3`) {
		t.Fatalf("dh-config failed: %d %s", dhRec.Code, dhRec.Body.String())
	}
	// Member blocked from initiating under admin_to_member
	if mCall := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/request", aliceTok, map[string]any{
		"target_uid": "u_r6_bob", "g_a_hash_b64": base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}); mCall.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member call request, got %d", mCall.Code)
	}
	// Admin requests call to bob -> succeeds!
	testGA := make([]byte, 256)
	testGAHash := sha256.Sum256(testGA)
	reqRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/request", adminTok, map[string]any{
		"target_uid": "u_r6_bob", "g_a_hash_b64": base64.StdEncoding.EncodeToString(testGAHash[:]),
	})
	if reqRec.Code != http.StatusOK {
		t.Fatalf("admin call request failed: %d %s", reqRec.Code, reqRec.Body.String())
	}
	var callWrap struct {
		OK   bool         `json:"ok"`
		Call CallStateDTO `json:"call"`
	}
	_ = json.Unmarshal(reqRec.Body.Bytes(), &callWrap)
	cid := fmt.Sprintf("%d", callWrap.Call.CallID)
	if r := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/"+cid+"/received", bobTok, nil); r.Code != http.StatusOK {
		t.Fatalf("call received failed: %d", r.Code)
	}
	if r := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/"+cid+"/accept", bobTok, map[string]any{
		"g_b_b64": base64.StdEncoding.EncodeToString(make([]byte, 256)),
	}); r.Code != http.StatusOK {
		t.Fatalf("call accept failed: %d", r.Code)
	}
	confRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/"+cid+"/confirm", adminTok, map[string]any{
		"g_a_b64": base64.StdEncoding.EncodeToString(testGA), "key_fingerprint": int64(998877),
	})
	if confRec.Code != http.StatusOK || !strings.Contains(confRec.Body.String(), "turn.example.invalid") {
		t.Fatalf("call confirm failed: %d %s", confRec.Code, confRec.Body.String())
	}
	if r := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/"+cid+"/signaling", adminTok, map[string]any{
		"data_b64": base64.StdEncoding.EncodeToString([]byte("ice-candidate-bytes")),
	}); r.Code != http.StatusOK {
		t.Fatalf("call signaling failed: %d", r.Code)
	}
	if r := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/mtproto/"+cid+"/discard", adminTok, map[string]any{
		"duration": 0, "reason": "missed",
	}); r.Code != http.StatusOK {
		t.Fatalf("call discard failed: %d", r.Code)
	}
	// Missed admin call MUST deliver 777000 wakeup reminder to bob!
	bobSvc, _ := st.ListChannelMessages(ctx, canonicalPersonChannel(models.SystemServiceUID, "u_r6_bob"), models.ChannelTypePerson, 20)
	if len(bobSvc) == 0 || !strings.Contains(bobSvc[len(bobSvc)-1].PayloadJSON, "未接管理员语音通话提醒") {
		t.Fatalf("expected 777000 missed admin call wakeup reminder to bob, got %+v", bobSvc)
	}

	// APNs HTTP/2 ES256 .p8 mock server test (both voip CallKit & CN time-sensitive alert)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	var apnsMu sync.Mutex
	var gotTypes []string
	var gotTopics []string
	apnsMock := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("authorization"), "bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		apnsMu.Lock()
		gotTypes = append(gotTypes, r.Header.Get("apns-push-type"))
		gotTopics = append(gotTopics, r.Header.Get("apns-topic"))
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer apnsMock.Close()

	sender, err := NewAPNSSenderFromPEM(pemBytes, "KEY1234567", "TEAM987654", "com.fadianbao.ios", false, apnsMock.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	sender.endpointBase = apnsMock.URL
	if err := sender.SendVoIPPush(ctx, strings.Repeat("deadbeef", 8), "超级管理员", 42, true, false); err != nil {
		t.Fatalf("SendVoIPPush: %v", err)
	}
	if err := sender.SendCallAlertPush(ctx, strings.Repeat("cafebabe", 8), "超级管理员", 42, true, false); err != nil {
		t.Fatalf("SendCallAlertPush: %v", err)
	}
	apnsMu.Lock()
	defer apnsMu.Unlock()
	if len(gotTypes) != 2 || gotTypes[0] != "voip" || gotTypes[1] != "alert" || gotTopics[0] != "com.fadianbao.ios.voip" || gotTopics[1] != "com.fadianbao.ios" {
		t.Fatalf("unexpected APNs headers: types=%v topics=%v", gotTypes, gotTopics)
	}
}
