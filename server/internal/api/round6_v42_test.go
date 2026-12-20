package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"golang.org/x/crypto/bcrypt"
)

func makeTestAnimatedGIFBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.RGBA{R: 30, G: 144, B: 255, A: 255}, color.RGBA{R: 255, G: 215, B: 0, A: 255}}
	f1 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	f2 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			f1.SetColorIndex(x, y, 0)
			f2.SetColorIndex(x, y, 1)
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{f1, f2},
		Delay: []int{15, 15},
	}); err != nil {
		t.Fatalf("encode test gif: %v", err)
	}
	return buf.Bytes()
}

func makeValidTGSBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte(`{"v":"5.7.4","fr":60,"ip":0,"op":60,"w":120,"h":120,"layers":[{"ind":1,"ty":4}]}`))
	if err != nil {
		t.Fatalf("gzip tgs: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip tgs: %v", err)
	}
	return buf.Bytes()
}

// decryptAES128GCM verifies RFC 8291 ciphertext end-to-end with the subscriber's private key.
func decryptAES128GCM(t *testing.T, receiverPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < 86+17 {
		t.Fatalf("encrypted webpush body too short: %d", len(body))
	}
	salt := body[0:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs != 4096 {
		t.Fatalf("unexpected record size %d", rs)
	}
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("unexpected keyid len %d", idLen)
	}
	senderPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	senderPub, err := ecdh.P256().NewPublicKey(senderPubBytes)
	if err != nil {
		t.Fatalf("parse sender ephemeral pubkey: %v", err)
	}
	ecdhSecret, err := receiverPriv.ECDH(senderPub)
	if err != nil {
		t.Fatalf("receiver ecdh: %v", err)
	}
	prkKey := hkdfExtractSHA256(authSecret, ecdhSecret)
	var keyInfo []byte
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, receiverPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, senderPubBytes...)
	ikm := hkdfExpandSHA256(prkKey, keyInfo, 32)
	prk := hkdfExtractSHA256(salt, ikm)
	cek := hkdfExpandSHA256(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpandSHA256(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("aes gcm: %v", err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("decrypt aes128gcm failed: %v", err)
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		t.Fatalf("missing 0x02 final record delimiter in decrypted plaintext")
	}
	return plain[:len(plain)-1]
}

func newRound6APITestServer(t *testing.T) (*Server, *store.MemoryStore, string, string, string) {
	t.Helper()
	st := store.NewMemoryStore()
	mediaDir := t.TempDir()
	showcaseDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(showcaseDir, "index.html"), []byte("<html><body>FaDianBao Showcase</body></html>"), 0o644); err != nil {
		t.Fatalf("write showcase index: %v", err)
	}
	cfg := config.Config{
		JWTSecret:       "round6-test-secret",
		AdminUsername:   "admin",
		AdminPassword:   "AdminPass123!",
		MediaDir:        mediaDir,
		MaxUploadMB:     20,
		ShowcaseDistDir: showcaseDir,
	}
	srv := NewServer(cfg, st, nil)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	pwHash, _ := bcrypt.GenerateFromPassword([]byte("MemberPass123!"), bcrypt.MinCost)
	alice := &models.User{
		UID:          "u_r6_alice",
		Username:     "r6_alice",
		Nickname:     "爱丽丝",
		Phone:        "13800138001",
		PasswordHash: string(pwHash),
		Role:         models.RoleMember,
		Status:       "active",
	}
	bob := &models.User{
		UID:          "u_r6_bob",
		Username:     "r6_bob",
		Nickname:     "鲍勃",
		Phone:        "13800138002",
		PasswordHash: string(pwHash),
		Role:         models.RoleMember,
		Status:       "active",
	}
	_ = st.CreateUser(ctx, alice)
	_ = st.CreateUser(ctx, bob)
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	adminUser, _ := st.GetUserByUID(ctx, "u_admin")
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_admin", UID: adminUser.UID, Platform: "admin_web", DeviceName: "AdminTest", LastActiveAt: time.Now()})
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_alice", UID: alice.UID, Platform: "web", DeviceName: "AliceTest", LastActiveAt: time.Now()})
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_bob", UID: bob.UID, Platform: "web", DeviceName: "BobTest", LastActiveAt: time.Now()})
	adminTok, _ := srv.signJWTWithSession(adminUser, "sess_admin")
	aliceTok, _ := srv.signJWTWithSession(alice, "sess_alice")
	bobTok, _ := srv.signJWTWithSession(bob, "sess_bob")
	return srv, st, adminTok, aliceTok, bobTok
}

func TestRound6CallsHiddenGloballyIncludingAdminsAndLiveToggle(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	grp := &models.Group{
		GroupID:    "g_r6_calls",
		Name:       "通话测试群",
		OwnerUID:   "u_admin",
		MemberUIDs: []string{"u_admin", "u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	// 1. Public config defaults have voice_call_policy=admin_to_member (public allow_voice_call=false, video/group=false)
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config/public status %d", rec.Code)
	}
	var pub map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &pub)
	feats := pub["features"].(map[string]any)
	if feats["allow_voice_call"].(bool) || feats["allow_video_call"].(bool) || feats["allow_group_call"].(bool) {
		t.Fatalf("expected public call flags false by default, got voice=%v video=%v group=%v",
			feats["allow_voice_call"], feats["allow_video_call"], feats["allow_group_call"])
	}
	if pub["voice_call_policy"] != models.VoiceCallPolicyAdminToMember {
		t.Fatalf("expected default voice_call_policy=admin_to_member, got %v", pub["voice_call_policy"])
	}

	// 2a. Under default admin_to_member: member is blocked (403), admin can initiate 1v1 voice call!
	if rMem := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", aliceTok, map[string]any{
		"target_uid": "u_r6_bob", "signal_type": "offer", "is_video": false,
	}); rMem.Code != http.StatusForbidden {
		t.Fatalf("member voice call should be 403 under admin_to_member, got %d %s", rMem.Code, rMem.Body.String())
	}
	if rAdm := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", adminTok, map[string]any{
		"target_uid": "u_r6_bob", "signal_type": "offer", "is_video": false,
	}); rAdm.Code != http.StatusOK {
		t.Fatalf("admin voice call should succeed under admin_to_member, got %d %s", rAdm.Code, rAdm.Body.String())
	}

	// 2b. Set voice_call_policy=disabled -> BOTH member AND admin are blocked (403) from voice/video/group calls!
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"voice_call_policy": models.VoiceCallPolicyDisabled,
	})
	for _, tc := range []struct {
		who string
		tok string
	}{{"member", aliceTok}, {"admin", adminTok}} {
		r1 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", tc.tok, map[string]any{
			"target_uid": "u_r6_bob", "signal_type": "offer", "is_video": false,
		})
		if r1.Code != http.StatusForbidden {
			t.Fatalf("%s voice call should be 403 when disabled globally, got %d %s", tc.who, r1.Code, r1.Body.String())
		}
		r2 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", tc.tok, map[string]any{
			"target_uid": "u_r6_bob", "signal_type": "offer", "is_video": true,
		})
		if r2.Code != http.StatusForbidden {
			t.Fatalf("%s video call should be 403 when hidden globally, got %d %s", tc.who, r2.Code, r2.Body.String())
		}
		r3 := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/g_r6_calls/call", tc.tok, map[string]any{
			"title": "群语音", "is_video": false,
		})
		if r3.Code != http.StatusForbidden {
			t.Fatalf("%s group call should be 403 when hidden globally, got %d %s", tc.who, r3.Code, r3.Body.String())
		}
	}

	// 3. Admin toggles call flags ON -> both member and admin immediately succeed!
	upd := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"voice_call_policy": models.VoiceCallPolicyAllUsers,
		"features": map[string]any{
			"allow_voice_call": true,
			"allow_video_call": true,
			"allow_group_call": true,
		},
	})
	if upd.Code != http.StatusOK {
		t.Fatalf("toggle calls ON failed: %d %s", upd.Code, upd.Body.String())
	}
	rVoice := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", aliceTok, map[string]any{
		"target_uid": "u_r6_bob", "signal_type": "offer", "is_video": false,
	})
	if rVoice.Code != http.StatusOK {
		t.Fatalf("member voice call should succeed once enabled, got %d %s", rVoice.Code, rVoice.Body.String())
	}
	rGrp := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/g_r6_calls/call", adminTok, map[string]any{
		"title": "开启后群通话", "is_video": true,
	})
	if rGrp.Code != http.StatusOK {
		t.Fatalf("admin group call should succeed once enabled, got %d %s", rGrp.Code, rGrp.Body.String())
	}
}

func TestRound6MiniAppsCRUDValidationAndVisibility(t *testing.T) {
	srv, _, adminTok, aliceTok, _ := newRound6APITestServer(t)

	// 1. Default seeded xwl1287 app exists for anonymous & member
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps", aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list mini-apps status %d", rec.Code)
	}
	var listRes struct {
		MiniApps []models.MiniApp `json:"mini_apps"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listRes)
	if len(listRes.MiniApps) != 1 || listRes.MiniApps[0].Slug != "xwl1287" ||
		listRes.MiniApps[0].URL != "https://dasfdjghgkghgd.com" ||
		listRes.MiniApps[0].OpenMode != "inline_webview" {
		t.Fatalf("expected seeded xwl1287 mini app with https://dasfdjghgkghgd.com & inline_webview, got %+v", listRes.MiniApps)
	}

	// 2. Reject XSS / dangerous URL schemes
	for _, badURL := range []string{"javascript:alert(1)", "data:text/html,<script>", "file:///etc/passwd", "ftp://example.com/a"} {
		bad := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
			"slug": "bad_app", "title": "Bad", "bot_username": "bad_app_bot", "url": badURL,
		})
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for dangerous URL %q, got %d %s", badURL, bad.Code, bad.Body.String())
		}
	}

	// 3. Create an admin_only mini app and verify visibility filtering + WS broadcast
	wsCh := srv.Hub().RegisterMockOnlineForTest("u_r6_alice", "sess_alice_ws", nil)
	cr := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":         "ops_panel",
		"title":        "内部工单",
		"short_name":   "工单",
		"bot_username": "ops_panel_bot",
		"url":          "https://ops.example.com/panel",
		"visibility":   "admin_only",
		"open_mode":    "fullscreen_webview",
		"sort_order":   20,
	})
	if cr.Code != http.StatusCreated {
		t.Fatalf("create mini app failed: %d %s", cr.Code, cr.Body.String())
	}
	var created struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(cr.Body.Bytes(), &created)
	if created.MiniApp.ID <= 0 {
		t.Fatalf("expected positive mini app ID")
	}
	// Verify mini_apps.updated WS broadcast fired
	select {
	case raw := <-wsCh:
		if !strings.Contains(string(raw), "mini_apps.updated") {
			t.Fatalf("expected mini_apps.updated event, got %s", string(raw))
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for mini_apps.updated WS event")
	}

	// Member should only see xwl1287 (not admin_only ops_panel), while admin sees both
	mRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps", aliceTok, nil)
	_ = json.Unmarshal(mRec.Body.Bytes(), &listRes)
	if len(listRes.MiniApps) != 1 {
		t.Fatalf("member should see only 1 visible app, got %d", len(listRes.MiniApps))
	}
	aRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps", adminTok, nil)
	_ = json.Unmarshal(aRec.Body.Bytes(), &listRes)
	if len(listRes.MiniApps) != 2 {
		t.Fatalf("admin should see 2 visible apps, got %d", len(listRes.MiniApps))
	}

	// Patch & Delete
	patchRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/mini-apps/"+itoa64(created.MiniApp.ID), adminTok, map[string]any{
		"title": "内部工单 V2", "visibility": "all",
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch mini app failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	delRec := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/admin/mini-apps/"+itoa64(created.MiniApp.ID), adminTok, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete mini app failed: %d %s", delRec.Code, delRec.Body.String())
	}

	// Verify creating with omitted slug & bot_username auto-generates valid identifiers
	autoRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"title":      "快捷入口",
		"short_name": "快捷",
		"url":        "https://quick.example.com",
	})
	if autoRec.Code != http.StatusCreated {
		t.Fatalf("create mini app without slug failed: %d %s", autoRec.Code, autoRec.Body.String())
	}
	var autoCreated struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(autoRec.Body.Bytes(), &autoCreated)
	if autoCreated.MiniApp.Slug == "" || autoCreated.MiniApp.BotUsername == "" || autoCreated.MiniApp.OpenMode != "inline_webview" {
		t.Fatalf("expected auto-generated slug, bot_username & default inline_webview open_mode, got %+v", autoCreated.MiniApp)
	}
}

func TestRound6Service777000AllEventsReadOnlyAndCRMProtection(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()

	// 1. Read-only guard: member cannot send DM to sys_777000
	sendRes := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   models.SystemServiceUID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "trying to reply to 777000"},
	})
	if sendRes.Code != http.StatusForbidden {
		t.Fatalf("expected 403 sending to sys_777000, got %d %s", sendRes.Code, sendRes.Body.String())
	}

	// 2. CRM exclusion & admin protection of sys_777000
	crmRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/users", adminTok, nil)
	if strings.Contains(crmRec.Body.String(), models.SystemServiceUID) {
		t.Fatalf("sys_777000 must be excluded from CRM user list: %s", crmRec.Body.String())
	}
	updSys := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/"+models.SystemServiceUID, adminTok, map[string]any{"nickname": "hacked"})
	if updSys.Code != http.StatusForbidden {
		t.Fatalf("expected 403 patching sys_777000, got %d", updSys.Code)
	}
	delSys := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/admin/users/"+models.SystemServiceUID, adminTok, nil)
	if delSys.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting sys_777000, got %d", delSys.Code)
	}
	batchSys := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/users/batch", adminTok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{models.SystemServiceUID},
		"action":      "mute",
		"params":      map[string]any{"duration_minutes": 30},
	})
	if batchSys.Code != http.StatusOK || !strings.Contains(batchSys.Body.String(), "官方系统服务通知账号") {
		t.Fatalf("expected sys_777000 skipped in batch mute, got %d %s", batchSys.Code, batchSys.Body.String())
	}

	// 3. Event 1: REST Login alert -> no IP exposed, contains 安全加密连接
	loginReqBody, _ := json.Marshal(map[string]any{
		"username":    "r6_alice",
		"password":    "MemberPass123!",
		"device_name": "Chrome 130 Desktop",
		"platform":    "web",
	})
	hreq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginReqBody))
	hreq.Header.Set("Content-Type", "application/json")
	hreq.RemoteAddr = "203.0.113.77:54321"
	hrec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hrec, hreq)
	if hrec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", hrec.Code, hrec.Body.String())
	}

	// 4. Event 2: Login SMS verification code sync for existing user
	mockSMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"returnstatus":"Success","taskID":"t1","remainpoint":"99"}`))
	}))
	defer mockSMS.Close()
	curSet, _ := st.GetSettings(ctx)
	curSet.SMSEnabled = true
	curSet.SMSGatewayURL = mockSMS.URL
	curSet.SMSUserID = "1001"
	curSet.SMSAccount = "acct"
	curSet.SMSPassword = "pw"
	_ = st.UpdateSettings(ctx, curSet)
	if _, smsErr := srv.SendAuthSMSCode(ctx, "203.0.113.77", "13800138001"); smsErr != nil {
		t.Fatalf("SendAuthSMSCode failed: %+v", smsErr)
	}

	// 5. Event 3: Password change & username one-time lock & admin unlock
	pwRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/account/password", aliceTok, map[string]any{
		"current_password": "MemberPass123!",
		"new_password":     "NewMemberPass456!",
	})
	if pwRec.Code != http.StatusOK {
		t.Fatalf("password change failed: %d %s", pwRec.Code, pwRec.Body.String())
	}
	unRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/username", aliceTok, map[string]any{
		"username": "r6_alice_locked",
	})
	if unRec.Code != http.StatusOK {
		t.Fatalf("username update failed: %d %s", unRec.Code, unRec.Body.String())
	}
	unlockRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{
		"username_locked": false,
	})
	if unlockRec.Code != http.StatusOK {
		t.Fatalf("admin unlock username failed: %d %s", unlockRec.Code, unlockRec.Body.String())
	}

	// 6. Event 4: Mute, unmute, freeze & unfreeze
	muteUntil := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{
		"muted_until":  muteUntil,
		"muted_reason": "测试禁言原因",
	})
	doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{
		"muted_until": nil,
	})
	doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{
		"status": "frozen",
	})
	doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/u_r6_alice", adminTok, map[string]any{
		"status": "active",
	})

	// 7. Event 5: Admin system announcement via service_777000 + show_banner
	wsCh := srv.Hub().RegisterMockOnlineForTest("u_r6_alice", "sess_alice_banner", nil)
	annRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/announcements", adminTok, map[string]any{
		"title":         "系统升级维护通知",
		"text":          "今晚 02:00 进行无感热更新",
		"delivery_mode": "service_777000",
		"target_uids":   []string{"u_r6_alice"},
		"show_banner":   true,
	})
	if annRec.Code != http.StatusOK {
		t.Fatalf("admin announcement failed: %d %s", annRec.Code, annRec.Body.String())
	}
	sawBanner := false
	deadline := time.After(time.Second)
	for !sawBanner {
		select {
		case raw := <-wsCh:
			if strings.Contains(string(raw), "service.banner") {
				sawBanner = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for service.banner WS event")
		}
	}

	// Verify ALL 777000 messages persisted cleanly in DM history and NEVER expose IP 203.0.113.77!
	chKey := canonicalPersonChannel(models.SystemServiceUID, "u_r6_alice")
	msgs, err := st.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 50)
	if err != nil {
		t.Fatalf("ListChannelMessages: %v", err)
	}
	var allText strings.Builder
	for _, m := range msgs {
		if m.FromUID != models.SystemServiceUID {
			t.Fatalf("expected all 777000 messages from sys_777000, got %s", m.FromUID)
		}
		allText.WriteString(m.PayloadJSON)
		allText.WriteByte('\n')
	}
	combined := allText.String()
	if strings.Contains(combined, "203.0.113.77") {
		t.Fatalf("SECURITY VIOLATION: client IP address leaked in 777000 notification!")
	}
	for _, want := range []string{
		"新设备登录提醒",
		"安全加密连接",
		"登录验证码",
		"登录密码已修改",
		"用户名已锁定",
		"用户名已解锁",
		"账号禁言通知",
		"测试禁言原因",
		"账号已解除禁言",
		"账号已解冻恢复",
		"系统升级维护通知",
	} {
		if !strings.Contains(combined, want) {
			t.Fatalf("missing expected 777000 notification %q in history:\n%s", want, combined)
		}
	}
}

func TestRound6WebPushCompatibilityEncryptionMuteAnd410Cleanup(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()

	// Generate real P-256 ECDH subscriber keypair + 16-byte auth secret
	subPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen ecdh key: %v", err)
	}
	authSecret := make([]byte, 16)
	_, _ = io.ReadFull(rand.Reader, authSecret)
	p256dhB64 := base64.RawURLEncoding.EncodeToString(subPriv.PublicKey().Bytes())
	authB64 := base64.RawURLEncoding.EncodeToString(authSecret)

	type pushHit struct {
		authHdr string
		encHdr  string
		body    []byte
	}
	hits := make(chan pushHit, 4)
	var statusToReturn atomic.Int32
	statusToReturn.Store(http.StatusCreated)
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits <- pushHit{
			authHdr: r.Header.Get("Authorization"),
			encHdr:  r.Header.Get("Content-Encoding"),
			body:    b,
		}
		w.WriteHeader(int(statusToReturn.Load()))
	}))
	defer mockPush.Close()
	srv.SetWebPushHTTPClient(mockPush.Client())

	// Subscribe using Web client's "auth" field (NOT "auth_secret")
	subRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/push/subscribe", bobTok, map[string]any{
		"endpoint": mockPush.URL + "/push/bob",
		"p256dh":   p256dhB64,
		"auth":     authB64,
	})
	if subRec.Code != http.StatusOK {
		t.Fatalf("push subscribe with auth field failed: %d %s", subRec.Code, subRec.Body.String())
	}
	subs, _ := st.ListWebPushSubscriptions(ctx, "u_r6_bob")
	if len(subs) != 1 || subs[0].AuthSecret != authB64 {
		t.Fatalf("expected AuthSecret stored from 'auth' field, got %+v", subs)
	}

	// Send DM from Alice -> Bob; verify encrypted RFC 8291/8292 WebPush arrives and decrypts!
	sendRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "这是一条离线推送加密消息"},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send DM failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	select {
	case h := <-hits:
		if h.encHdr != "aes128gcm" {
			t.Fatalf("expected Content-Encoding aes128gcm, got %q", h.encHdr)
		}
		if !strings.HasPrefix(h.authHdr, "vapid t=") || !strings.Contains(h.authHdr, ", k=") {
			t.Fatalf("invalid VAPID Authorization header: %q", h.authHdr)
		}
		plain := decryptAES128GCM(t, subPriv, authSecret, h.body)
		if !strings.Contains(string(plain), "这是一条离线推送加密消息") {
			t.Fatalf("decrypted webpush payload mismatch: %s", string(plain))
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for WebPush delivery")
	}

	// Mute Alice for Bob -> next DM must NOT trigger WebPush!
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:     "u_r6_bob",
		ChannelID:   "u_r6_alice",
		ChannelType: models.ChannelTypePerson,
		IsMuted:     true,
	})
	doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "静音消息不应推送"},
	})
	select {
	case h := <-hits:
		t.Fatalf("muted channel should not deliver WebPush, got %d bytes", len(h.body))
	case <-time.After(250 * time.Millisecond):
	}

	// Unmute & simulate 410 Gone -> stale subscription deleted automatically!
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:     "u_r6_bob",
		ChannelID:   "u_r6_alice",
		ChannelType: models.ChannelTypePerson,
		IsMuted:     false,
	})
	statusToReturn.Store(http.StatusGone)
	doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "触发 410 清理"},
	})
	select {
	case <-hits:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for 410 push attempt")
	}
	// Give goroutine brief moment to delete stale subscription
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rem, _ := st.ListWebPushSubscriptions(ctx, "u_r6_bob")
		if len(rem) == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if rem, _ := st.ListWebPushSubscriptions(ctx, "u_r6_bob"); len(rem) != 0 {
		t.Fatalf("expected 410 Gone subscription auto-deleted, still have %d", len(rem))
	}
}

func TestRound6LoginLogoTGSUploadShowcaseAndRESTGIFHistory(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()

	// 1. Showcase static serving
	scRec := doReq(t, srv.Handler(), http.MethodGet, "/showcase/", "", nil)
	if scRec.Code != http.StatusOK || !strings.Contains(scRec.Body.String(), "FaDianBao Showcase") {
		t.Fatalf("expected showcase index.html, got %d %s", scRec.Code, scRec.Body.String())
	}

	// 2. Reject invalid non-gzip .tgs upload
	uploadMultipart := func(path, token, field, filename string, extraFields map[string]string, data []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for k, v := range extraFields {
			_ = mw.WriteField(k, v)
		}
		part, _ := mw.CreateFormFile(field, filename)
		_, _ = part.Write(data)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, path, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	badTGS := uploadMultipart("/api/v1/admin/settings/login-logo", adminTok, "file", "bad.tgs", nil, []byte("not-gzip"))
	if badTGS.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid .tgs, got %d %s", badTGS.Code, badTGS.Body.String())
	}

	// Upload valid .tgs
	tgsBytes := makeValidTGSBytes(t)
	okTGS := uploadMultipart("/api/v1/admin/settings/login-logo", adminTok, "file", "logo.tgs", nil, tgsBytes)
	if okTGS.Code != http.StatusOK {
		t.Fatalf("valid .tgs upload failed: %d %s", okTGS.Code, okTGS.Body.String())
	}
	var logoResp struct {
		URL string `json:"login_logo_tgs_url"`
	}
	_ = json.Unmarshal(okTGS.Body.Bytes(), &logoResp)
	if !strings.HasPrefix(logoResp.URL, "/uploads/branding/login_logo_") || !strings.HasSuffix(logoResp.URL, ".tgs") {
		t.Fatalf("unexpected login_logo_tgs_url: %q", logoResp.URL)
	}
	// Public GET serves the exact .tgs bytes
	getLogo := doReq(t, srv.Handler(), http.MethodGet, logoResp.URL, "", nil)
	if getLogo.Code != http.StatusOK || !bytes.Equal(getLogo.Body.Bytes(), tgsBytes) {
		t.Fatalf("serve branding logo failed: status=%d len=%d", getLogo.Code, getLogo.Body.Len())
	}
	// Public config exposes login_logo_tgs_url
	pubRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	if !strings.Contains(pubRec.Body.String(), logoResp.URL) {
		t.Fatalf("expected login_logo_tgs_url in public config: %s", pubRec.Body.String())
	}
	// Delete resets to ""
	delLogo := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/admin/settings/login-logo", adminTok, nil)
	if delLogo.Code != http.StatusOK {
		t.Fatalf("delete login logo failed: %d %s", delLogo.Code, delLogo.Body.String())
	}
	if setAfter, _ := st.GetSettings(ctx); setAfter.LoginLogoTgsURL != "" {
		t.Fatalf("expected LoginLogoTgsURL reset to empty, got %q", setAfter.LoginLogoTgsURL)
	}

	// 3. REST GIF upload + SHA-256 kind guard + auto-save to user_saved_gifs
	gifBytes := makeTestAnimatedGIFBytes(t, 160, 120)
	// First upload same bytes as kind=file (must NOT poison subsequent kind=gif!)
	_ = uploadMultipart("/api/v1/media/upload", aliceTok, "file", "raw.bin", map[string]string{"kind": "file"}, gifBytes)
	gifUp := uploadMultipart("/api/v1/media/upload", aliceTok, "file", "funny.gif", map[string]string{"kind": "gif"}, gifBytes)
	if gifUp.Code != http.StatusCreated {
		t.Fatalf("GIF upload failed: %d %s", gifUp.Code, gifUp.Body.String())
	}
	var upResp struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(gifUp.Body.Bytes(), &upResp)
	if upResp.File.Kind != "gif" || upResp.File.Width != 160 || upResp.File.Height != 120 {
		t.Fatalf("unexpected GIF media file metadata: %+v", upResp.File)
	}

	// Disable allow_send_file & allow_send_original_image; GIF must STILL send under allow_stickers_and_gif!
	doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_send_file":           false,
			"allow_send_original_image": false,
			"allow_stickers_and_gif":    true,
		},
	})
	sendGIF := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload": map[string]any{
			"type":        models.MsgTypeFile,
			"file_id":     upResp.File.FileID,
			"url":         upResp.File.URL,
			"file_name":   upResp.File.FileName,
			"mime_type":   upResp.File.MimeType,
			"is_animated": true,
		},
	})
	if sendGIF.Code != http.StatusOK {
		t.Fatalf("GIF send should use allow_stickers_and_gif (not allow_send_file), got %d %s", sendGIF.Code, sendGIF.Body.String())
	}
	savedList, _ := st.ListUserGIFs(ctx, "u_r6_alice", 20)
	if len(savedList) == 0 || savedList[0].GifID != upResp.File.FileID {
		t.Fatalf("expected sent GIF auto-saved to user_saved_gifs, got %+v", savedList)
	}
}

func itoa64(v int64) string {
	return strconv.FormatInt(v, 10)
}
