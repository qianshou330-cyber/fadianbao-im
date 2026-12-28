package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

// buildHugeHeaderPNG crafts a tiny ~67-byte valid PNG header declaring (w x h) dimensions
// to test P0-API-2 image bomb protection without allocating a huge bitmap.
func buildHugeHeaderPNG(w, h uint32) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	writeChunk := func(typ string, data []byte) {
		_ = binary.Write(&out, binary.BigEndian, uint32(len(data)))
		out.WriteString(typ)
		out.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		_ = binary.Write(&out, binary.BigEndian, crc.Sum32())
	}
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	writeChunk("IHDR", ihdr[:])
	writeChunk("IEND", nil)
	return out.Bytes()
}

func makeTestAPNSPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestRound19APISecurityHardeningAndPushDiagnostics(t *testing.T) {
	ctx := context.Background()
	webDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<!doctype html><html><body>SPA</body></html>"), 0o644)
	_ = os.MkdirAll(filepath.Join(webDir, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(webDir, "assets", "app.js"), []byte("console.log('ok');"), 0o644)

	srv, st, adminTok := newV341TestEnv(t, webDir)
	srv.cfg.MaxUploadMB = 50
	srv.cfg.APNSBundleID = "com.fadianbao.test"
	srv.cfg.APNSSandbox = true
	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r19_alice", "13919000001", "Alice19")
	bob, bobTok := createAndLoginUser(t, srv, adminTok, "r19_bob", "13919000002", "Bob19")
	carol, carolTok := createAndLoginUser(t, srv, adminTok, "r19_carol", "13919000003", "Carol19")

	// ---- 1. P0-API-1: broadcast/tasks media oracle, blocked user, system user, muted group member ----
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "f_bob_secret_r19",
		UploaderUID: bob.UID,
		Kind:        "image",
		MimeType:    "image/png",
		StorageKey:  "f_bob_secret_r19.png",
	})
	// Attacker Alice tries to broadcast Bob's private media_file_id -> 403
	rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "stolen",
		"media_type":    models.MsgTypeImage,
		"media_file_id": "f_bob_secret_r19",
		"targets":       []map[string]any{{"channel_id": carol.UID, "channel_type": models.ChannelTypePerson}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("P0-API-1 REGRESSION: expected 403 for stolen media_file_id in broadcast, got %d %s", rec.Code, rec.Body.String())
	}

	// Broadcast to system user 777000 -> 403
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "spam sys",
		"targets":       []map[string]any{{"channel_id": models.SystemServiceUID, "channel_type": models.ChannelTypePerson}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("P0-API-1 REGRESSION: expected 403 broadcasting to sys_777000, got %d %s", rec.Code, rec.Body.String())
	}

	// Blocked target -> 403
	_ = st.BlockUser(ctx, bob.UID, alice.UID)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "blocked ping",
		"targets":       []map[string]any{{"channel_id": bob.UID, "channel_type": models.ChannelTypePerson}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("P0-API-1 REGRESSION: expected 403 broadcasting to user who blocked sender, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UnblockUser(ctx, bob.UID, alice.UID)

	// ---- 2. P0-API-2: Image bomb (20000x20000 PNG header) rejected with 400 instantly ----
	bombPNG := buildHugeHeaderPNG(20000, 20000)
	if err := ValidateImageDimensions(bombPNG); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("P0-API-2 REGRESSION: ValidateImageDimensions expected ErrImageTooLarge, got %v", err)
	}
	var mpBuf bytes.Buffer
	mpWriter := multipart.NewWriter(&mpBuf)
	_ = mpWriter.WriteField("kind", "image")
	part, _ := mpWriter.CreateFormFile("file", "bomb.png")
	_, _ = part.Write(bombPNG)
	_ = mpWriter.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mpBuf)
	upReq.Header.Set("Content-Type", mpWriter.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upRR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upRR, upReq)
	if upRR.Code != http.StatusBadRequest {
		t.Fatalf("P0-API-2 REGRESSION: expected 400 on 20000x20000 PNG bomb upload, got %d %s", upRR.Code, upRR.Body.String())
	}

	// ---- 3. P0-API-3: polls/{pollID}/close authorization ----
	grp := &models.Group{
		GroupID:    "g_r19_poll",
		Name:       "PollGroup",
		OwnerUID:   alice.UID,
		MemberUIDs: []string{alice.UID, bob.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	poll := &models.Poll{
		PollID:      "poll_r19_1",
		MessageID:   "m_poll_r19_1",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		CreatorUID:  alice.UID,
		Question:    "Pick one",
		Options:     []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		CreatedAt:   time.Now(),
	}
	_ = st.CreatePoll(ctx, poll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   poll.MessageID,
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypePoll,
		PayloadJSON: `{"type":12,"poll":{"poll_id":"poll_r19_1"}}`,
		CreatedAt:   poll.CreatedAt,
	})
	// Non-member Carol -> 403
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/polls/poll_r19_1/close", carolTok, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("P0-API-3 REGRESSION: expected 403 for outsider closing poll, got %d %s", rec.Code, rec.Body.String())
	}
	// Non-admin member Bob -> 403
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/polls/poll_r19_1/close", bobTok, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("P0-API-3 REGRESSION: expected 403 for non-creator member closing poll, got %d %s", rec.Code, rec.Body.String())
	}
	// Creator Alice -> 200
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/polls/poll_r19_1/close", aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for creator closing poll, got %d %s", rec.Code, rec.Body.String())
	}

	// ---- 4. P0-API-4: Group kick sends targeted group.updated(action="kicked") to victim BEFORE LeaveGroupOnline ----
	bobKickCh := srv.Hub().RegisterMockOnlineForTest(bob.UID, "sess_bob_kick", []string{grp.GroupID})
	rec = doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/groups/"+grp.GroupID+"/members/"+bob.UID, aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("kick bob failed: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case raw := <-bobKickCh:
		var evt struct {
			Type    string `json:"type"`
			Payload struct {
				Action    string `json:"action"`
				TargetUID string `json:"target_uid"`
				GroupID   string `json:"group_id"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(raw, &evt)
		if evt.Type != "group.updated" || evt.Payload.Action != "kicked" || evt.Payload.TargetUID != bob.UID {
			t.Fatalf("P0-API-4 REGRESSION: unexpected kick event for victim: %s", string(raw))
		}
	case <-time.After(time.Second):
		t.Fatalf("P0-API-4 REGRESSION: kicked member did not receive targeted group.updated event!")
	}

	// ---- 5. P0-API-5: handleRevokeSession returns 404 on unknown session & never deletes another user's MTProto perm key ----
	_ = st.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{
		AuthKeyID: 778899,
		UserUID:   bob.UID,
		AuthKey:   []byte("bob-secret-key"),
	})
	rec = doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/account/sessions/mt_778899", aliceTok, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("P0-API-5 REGRESSION: expected 404 for nonexistent/foreign session ID, got %d %s", rec.Code, rec.Body.String())
	}
	if k, err := st.GetMTProtoAuthKey(ctx, 778899); err != nil || k == nil {
		t.Fatalf("P0-API-5 REGRESSION: foreign MTProto key 778899 was deleted via crafted session URL!")
	}

	// ---- 6. P0-API-6: web_static.go returns 404 + Cache-Control: no-store for missing static assets ----
	missJS := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missJS, httptest.NewRequest(http.MethodGet, "/assets/does-not-exist-abc.js", nil))
	if missJS.Code != http.StatusNotFound || !strings.Contains(missJS.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("P0-API-6 REGRESSION: missing JS asset got code=%d cc=%q", missJS.Code, missJS.Header().Get("Cache-Control"))
	}
	missSticker := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missSticker, httptest.NewRequest(http.MethodGet, "/stickers/missing.tgs", nil))
	if missSticker.Code != http.StatusNotFound {
		t.Fatalf("P0-API-6 REGRESSION: missing sticker got code=%d", missSticker.Code)
	}
	spaRoute := httptest.NewRecorder()
	srv.Handler().ServeHTTP(spaRoute, httptest.NewRequest(http.MethodGet, "/chat/12345", nil))
	if spaRoute.Code != http.StatusOK || !strings.Contains(spaRoute.Body.String(), "SPA") {
		t.Fatalf("expected SPA route fallback 200 index.html, got %d", spaRoute.Code)
	}

	// ---- 7. P0-MTP-5: user.updated never broadcasts phone/avatar_url and excludes blocked viewers ----
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, alice.UID, carol.UID, "")
	_ = st.BlockUser(ctx, alice.UID, carol.UID)
	bobProfCh := srv.Hub().RegisterMockOnlineForTest(bob.UID, "sess_bob_prof", nil)
	carolProfCh := srv.Hub().RegisterMockOnlineForTest(carol.UID, "sess_carol_prof", nil)
	rec = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"nickname": "AliceSanitized",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update profile failed: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case raw := <-bobProfCh:
		s := string(raw)
		if strings.Contains(s, "13919000001") || strings.Contains(s, `"phone"`) || strings.Contains(s, `"avatar_url"`) {
			t.Fatalf("P0-MTP-5 REGRESSION: user.updated leaked phone or avatar_url: %s", s)
		}
		if !strings.Contains(s, "AliceSanitized") {
			t.Fatalf("expected nickname in user.updated, got %s", s)
		}
	case <-time.After(time.Second):
		t.Fatalf("bob did not receive user.updated")
	}
	select {
	case raw := <-carolProfCh:
		t.Fatalf("P0-MTP-5 REGRESSION: blocked user carol received user.updated: %s", string(raw))
	case <-time.After(150 * time.Millisecond):
	}
	_ = st.UnblockUser(ctx, alice.UID, carol.UID)

	// ---- 8. P1-API-3: translate/test SSRF block & cross-origin key non-leak ----
	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = "https://saved-origin.example.com/v1"
	sys.TranslateAPIKey = "SUPER_SECRET_KEY_R19"
	_ = st.UpdateSettings(ctx, sys)

	// SSRF attempt -> 400
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/translate/test", adminTok, map[string]any{
		"translate_api_url": "http://127.0.0.1:19999/ssrf",
		"text":              "hi",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("P1-API-3 REGRESSION: expected 400 SSRF block on 127.0.0.1, got %d %s", rec.Code, rec.Body.String())
	}

	// Cross-origin test server MUST NOT receive saved TranslateAPIKey!
	var leakedAuth, leakedQuery string
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		leakedQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"translatedText":"ok"}`))
	}))
	defer evilSrv.Close()
	srv.allowLocalProxyTargetsForTest.Store(true)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/translate/test", adminTok, map[string]any{
		"translate_api_url": evilSrv.URL + "/translate",
		"translate_api_key": "********",
		"text":              "hello",
	})
	srv.allowLocalProxyTargetsForTest.Store(false)
	if strings.Contains(leakedAuth, "SUPER_SECRET_KEY_R19") || strings.Contains(leakedQuery, "SUPER_SECRET_KEY_R19") {
		t.Fatalf("P1-API-3 REGRESSION: stored TranslateAPIKey leaked to cross-origin URL! auth=%q q=%q", leakedAuth, leakedQuery)
	}

	// ---- 9. P1-API-4: admin_embed CSP & X-Frame-Options + missing asset 404 ----
	adminIdx := httptest.NewRecorder()
	srv.Handler().ServeHTTP(adminIdx, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if adminIdx.Code == http.StatusOK {
		csp := adminIdx.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-ancestors 'none'") || adminIdx.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("P1-API-4 REGRESSION: missing strict admin CSP/XFO: csp=%q xfo=%q", csp, adminIdx.Header().Get("X-Frame-Options"))
		}
		adminMiss := httptest.NewRecorder()
		srv.Handler().ServeHTTP(adminMiss, httptest.NewRequest(http.MethodGet, "/admin/assets/missing-chunk.js", nil))
		if adminMiss.Code != http.StatusNotFound {
			t.Fatalf("P1-API-4 REGRESSION: missing /admin/assets/ file got %d", adminMiss.Code)
		}
	}

	// ---- 10. R19-M5: MiniApp pinned_ssl_sha256 validation + leaf cert probe ----
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":              "badpin",
		"title":             "Bad Pin",
		"url":               "https://example.com",
		"pinned_ssl_sha256": "not-valid-hex",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("R19-M5 REGRESSION: expected 400 on invalid pinned_ssl_sha256, got %d %s", rec.Code, rec.Body.String())
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()
	wantSum := sha256.Sum256(tlsSrv.Certificate().Raw)
	wantFP := hex.EncodeToString(wantSum[:])

	srv.allowLocalProxyTargetsForTest.Store(true)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":               "selfsigned19",
		"title":              "Self Signed 19",
		"url":                tlsSrv.URL,
		"allow_insecure_ssl": true,
	})
	srv.allowLocalProxyTargetsForTest.Store(false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create mini app with auto SSL probe failed: %d %s", rec.Code, rec.Body.String())
	}
	var createdAppResp struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createdAppResp)
	if createdAppResp.MiniApp.PinnedSSLSHA256 != wantFP {
		t.Fatalf("R19-M5 REGRESSION: auto-probed pinned_ssl_sha256=%q want %q", createdAppResp.MiniApp.PinnedSSLSHA256, wantFP)
	}

	// ---- 11. R19-M2: Admin push status (zero secrets) & push test (3 APNs iron rules + badge + thread-id + silent) ----
	var apnsMu sync.Mutex
	var capturedPayloads []map[string]any
	mockAPNS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		apnsMu.Lock()
		capturedPayloads = append(capturedPayloads, p)
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockAPNS.Close()

	pemBytes := makeTestAPNSPEM(t)
	apnsSender, err := NewAPNSSenderFromPEM(pemBytes, "SECRET_KEY_ID_99", "SECRET_TEAM_ID_88", "com.fadianbao.test", true, mockAPNS.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	apnsSender.SetEndpointBase(mockAPNS.URL)
	srv.apnsSender = apnsSender

	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{
		UID:        bob.UID,
		TokenType:  1,
		Token:      "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567",
		AppSandbox: true,
	})

	// Non-admin -> 403
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/push/status", aliceTok, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin /admin/push/status, got %d", rec.Code)
	}
	// Admin -> 200 with zero secrets
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/push/status", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/push/status failed: %d %s", rec.Code, rec.Body.String())
	}
	statusBody := rec.Body.String()
	if strings.Contains(statusBody, "SECRET_KEY_ID_99") || strings.Contains(statusBody, "SECRET_TEAM_ID_88") || strings.Contains(statusBody, "PRIVATE KEY") {
		t.Fatalf("R19-M2 SECURITY VIOLATION: /admin/push/status leaked secret: %s", statusBody)
	}
	var pushStatus struct {
		APNSEnabled       bool           `json:"apns_enabled"`
		APNSBundleID      string         `json:"apns_bundle_id"`
		AndroidOEMEnabled bool           `json:"android_oem_enabled"`
		TokenCountsByType map[string]int `json:"token_counts_by_type"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pushStatus)
	if !pushStatus.APNSEnabled || pushStatus.APNSBundleID != "com.fadianbao.test" || pushStatus.AndroidOEMEnabled || pushStatus.TokenCountsByType["1"] != 1 {
		t.Fatalf("unexpected /admin/push/status: %+v", pushStatus)
	}

	// Admin push test -> delivers APNs push obeying all 3 iron rules + badge + thread-id
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/push/test", adminTok, map[string]any{
		"uid":   bob.UID,
		"title": "Test Title",
		"body":  "Test Body",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/push/test failed: %d %s", rec.Code, rec.Body.String())
	}
	apnsMu.Lock()
	if len(capturedPayloads) != 1 {
		apnsMu.Unlock()
		t.Fatalf("expected 1 APNs push delivered, got %d", len(capturedPayloads))
	}
	p0 := capturedPayloads[0]
	apnsMu.Unlock()
	aps0, _ := p0["aps"].(map[string]any)
	if _, hasMutable := aps0["mutable-content"]; hasMutable {
		t.Fatalf("APNs IRON RULE 1 VIOLATION: mutable-content present in payload: %+v", p0)
	}
	if _, ok := p0["from_id"].(string); !ok {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: from_id must be string, got %T (%v)", p0["from_id"], p0["from_id"])
	}
	if _, ok := p0["msg_id"].(string); !ok {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: msg_id must be string, got %T (%v)", p0["msg_id"], p0["msg_id"])
	}
	if _, ok := p0["userId"].(float64); !ok {
		t.Fatalf("APNs IRON RULE 3 VIOLATION: userId must be number, got %T (%v)", p0["userId"], p0["userId"])
	}
	if aps0["badge"] == nil || aps0["thread-id"] != "admin_test_push" || aps0["sound"] != "default" {
		t.Fatalf("expected badge, thread-id, sound in alert aps, got %+v", aps0)
	}

	// Silent APNs alert MUST omit sound while keeping badge/thread-id and obeying all 3 iron rules
	if err := apnsSender.SendMessageAlertPush(ctx, "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567", true, APNSMessageAlert{
		Title:         "Silent",
		Body:          "Shh",
		IsGroup:       true,
		PeerTGID:      1001,
		TGMsgID:       42,
		RecipientTGID: 2002,
		Silent:        true,
		Badge:         5,
		ThreadID:      "grp_1",
	}); err != nil {
		t.Fatalf("SendMessageAlertPush silent: %v", err)
	}
	apnsMu.Lock()
	pSilent := capturedPayloads[1]
	apnsMu.Unlock()
	apsS, _ := pSilent["aps"].(map[string]any)
	if _, hasSound := apsS["sound"]; hasSound {
		t.Fatalf("expected Silent APNs push to omit aps.sound, got %+v", apsS)
	}
	if _, ok := pSilent["channel_id"].(string); !ok || fmt.Sprint(apsS["badge"]) != "5" || apsS["thread-id"] != "grp_1" {
		t.Fatalf("unexpected silent group APNs payload: %+v", pSilent)
	}
}
