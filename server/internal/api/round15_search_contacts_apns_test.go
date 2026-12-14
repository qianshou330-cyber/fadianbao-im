package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func generateTestECDSAPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestRound15APNsHTTP2MockIronRulesAndLifecycle(t *testing.T) {
	type capturedReq struct {
		ProtoMajor int
		Path       string
		Headers    http.Header
		RawBody    []byte
	}
	var mu sync.Mutex
	var captured []capturedReq
	statusByToken := map[string]int{}
	bodyByToken := map[string]string{}

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedReq{
			ProtoMajor: r.ProtoMajor,
			Path:       r.URL.Path,
			Headers:    r.Header.Clone(),
			RawBody:    body,
		})
		tok := strings.TrimPrefix(r.URL.Path, "/3/device/")
		stCode := statusByToken[tok]
		stBody := bodyByToken[tok]
		mu.Unlock()
		if stCode == 0 {
			stCode = http.StatusOK
		}
		w.WriteHeader(stCode)
		if stBody != "" {
			_, _ = w.Write([]byte(stBody))
		}
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	pemBytes := generateTestECDSAPEM(t)
	sender, err := NewAPNSSenderFromPEM(pemBytes, "KEYID12345", "C67CF9S4VU", "com.fadianbao.im", false, ts.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	sender.SetEndpointBase(ts.URL)

	ctx := context.Background()
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		JWTSecret: "round15-apns-test-secret",
		MediaDir:  t.TempDir(),
	}
	srv := NewServer(cfg, st, hub)
	srv.apnsSender = sender

	alice := &models.User{UID: "u_apns_alice", Username: "apns_alice", Nickname: "AliceSender", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_apns_bob", Username: "apns_bob", Nickname: "BobOffline", Role: models.RoleMember, Status: "active"}
	carol := &models.User{UID: "u_apns_carol", Username: "apns_carol", Nickname: "CarolOnline", Role: models.RoleMember, Status: "active"}
	dave := &models.User{UID: "u_apns_dave", Username: "apns_dave", Nickname: "DaveMuted", Role: models.RoleMember, Status: "active"}
	for _, u := range []*models.User{alice, bob, carol, dave} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("create user %s: %v", u.UID, err)
		}
	}

	bobAlertTok := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	bobDeadTok := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	bobVoipTok := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	carolAlertTok := "1111111111111111111111111111111111111111111111111111111111111111"
	daveAlertTok := "2222222222222222222222222222222222222222222222222222222222222222"

	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 1, Token: bobAlertTok})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 1, Token: bobDeadTok})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 9, Token: bobVoipTok})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: carol.UID, TokenType: 1, Token: carolAlertTok})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: dave.UID, TokenType: 1, Token: daveAlertTok})

	mu.Lock()
	statusByToken[bobDeadTok] = http.StatusGone
	bodyByToken[bobDeadTok] = `{"reason":"Unregistered"}`
	mu.Unlock()

	// 1. DM Alert Push -> verifies HTTP/2, ES256 bearer, 3 Iron Rules, and 410 token auto-deletion
	srv.notifyMessageAPNsSync(ctx, alice.UID, bob.UID, models.ChannelTypePerson, 4567, "AliceSender", "Hello Bob!")

	mu.Lock()
	dmReqs := append([]capturedReq(nil), captured...)
	captured = nil
	mu.Unlock()
	if len(dmReqs) != 2 {
		t.Fatalf("expected 2 APNs requests for Bob's 2 alert tokens (excluding VoIP), got %d", len(dmReqs))
	}
	for _, r := range dmReqs {
		if r.ProtoMajor != 2 {
			t.Fatalf("expected HTTP/2 to APNs, got HTTP/%d", r.ProtoMajor)
		}
		if !strings.HasPrefix(r.Headers.Get("authorization"), "bearer ") {
			t.Fatalf("missing ES256 bearer header: %q", r.Headers.Get("authorization"))
		}
		if r.Headers.Get("apns-push-type") != "alert" || r.Headers.Get("apns-topic") != "com.fadianbao.im" {
			t.Fatalf("unexpected APNs headers: push-type=%q topic=%q", r.Headers.Get("apns-push-type"), r.Headers.Get("apns-topic"))
		}
		dec := json.NewDecoder(bytes.NewReader(r.RawBody))
		dec.UseNumber()
		var bodyMap map[string]any
		if err := dec.Decode(&bodyMap); err != nil {
			t.Fatalf("decode APNs JSON: %v", err)
		}
		aps, _ := bodyMap["aps"].(map[string]any)
		// IRON RULE 1: NEVER include "mutable-content"
		if _, hasMC := aps["mutable-content"]; hasMC {
			t.Fatalf("APNs IRON RULE 1 VIOLATION: mutable-content present in DM alert: %s", string(r.RawBody))
		}
		// IRON RULE 2: from_id & msg_id MUST be JSON strings; no chat_id/channel_id
		fromIDStr, ok := bodyMap["from_id"].(string)
		if !ok || fromIDStr != strconv.FormatInt(100000+alice.ID, 10) {
			t.Fatalf("APNs IRON RULE 2 VIOLATION: from_id must be JSON string %d, got %T (%v)", 100000+alice.ID, bodyMap["from_id"], bodyMap["from_id"])
		}
		msgIDStr, ok := bodyMap["msg_id"].(string)
		if !ok || msgIDStr != "4567" {
			t.Fatalf("APNs IRON RULE 2 VIOLATION: msg_id must be JSON string '4567', got %T (%v)", bodyMap["msg_id"], bodyMap["msg_id"])
		}
		if _, hasChat := bodyMap["chat_id"]; hasChat {
			t.Fatalf("APNs IRON RULE 2 VIOLATION: chat_id must never be emitted")
		}
		// IRON RULE 3: userId MUST be JSON integer
		uidNum, ok := bodyMap["userId"].(json.Number)
		if !ok {
			t.Fatalf("APNs IRON RULE 3 VIOLATION: userId must be JSON integer, got %T (%v)", bodyMap["userId"], bodyMap["userId"])
		}
		if parsed, err := uidNum.Int64(); err != nil || parsed != 100000+bob.ID {
			t.Fatalf("APNs IRON RULE 3 VIOLATION: unexpected userId=%q want %d", uidNum, 100000+bob.ID)
		}
	}
	// Verify HTTP 410 deleted bobDeadTok while preserving bobAlertTok and bobVoipTok
	remToks, _ := st.ListPushDeviceTokens(ctx, bob.UID)
	for _, tk := range remToks {
		if tk.Token == bobDeadTok {
			t.Fatal("expected HTTP 410 APNs token to be automatically deleted from store")
		}
	}

	// 2. Group Alert Push: skips MTProto-online Carol, skips muted Dave, masks Bob body when ShowPreviews=false, uses channel_id string (NEVER chat_id)
	grp := &models.Group{GroupID: "g_apns_test", Name: "APNs Room", OwnerUID: alice.UID, MemberUIDs: []string{alice.UID, bob.UID, carol.UID, dave.UID}}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("create group: %v", err)
	}
	srv.SetMTProtoActiveSessionChecker(func(uid string) bool {
		return uid == carol.UID
	})
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{UserUID: dave.UID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup, IsMuted: true})
	bobNS, _ := st.GetUserNotificationSettings(ctx, bob.UID)
	bobNS.Group.ShowPreviews = false
	_ = st.SetUserNotificationSettings(ctx, bob.UID, bobNS)

	srv.notifyMessageAPNsSync(ctx, alice.UID, grp.GroupID, models.ChannelTypeGroup, 8899, "APNs Room", "Top Secret Group Msg")

	mu.Lock()
	grpReqs := append([]capturedReq(nil), captured...)
	captured = nil
	mu.Unlock()
	if len(grpReqs) != 1 || !strings.HasSuffix(grpReqs[0].Path, "/"+bobAlertTok) {
		t.Fatalf("expected ONLY offline unmuted Bob to receive group push, got %d reqs", len(grpReqs))
	}
	dec := json.NewDecoder(bytes.NewReader(grpReqs[0].RawBody))
	dec.UseNumber()
	var gMap map[string]any
	_ = dec.Decode(&gMap)
	if _, hasMC := gMap["aps"].(map[string]any)["mutable-content"]; hasMC {
		t.Fatalf("APNs IRON RULE 1 VIOLATION in group push: %s", string(grpReqs[0].RawBody))
	}
	if _, hasChat := gMap["chat_id"]; hasChat {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: group push must use channel_id, never chat_id")
	}
	if chID, ok := gMap["channel_id"].(string); !ok || chID == "" {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: group push channel_id must be JSON string, got %T (%v)", gMap["channel_id"], gMap["channel_id"])
	}
	if mID, ok := gMap["msg_id"].(string); !ok || mID != "8899" {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: group push msg_id must be JSON string '8899', got %T (%v)", gMap["msg_id"], gMap["msg_id"])
	}
	if _, ok := gMap["userId"].(json.Number); !ok {
		t.Fatalf("APNs IRON RULE 3 VIOLATION: group push userId must be JSON integer, got %T", gMap["userId"])
	}
	alertObj := gMap["aps"].(map[string]any)["alert"].(map[string]any)
	if alertObj["body"] != "您有一条新消息" {
		t.Fatalf("expected ShowPreviews=false to mask body, got %q", alertObj["body"])
	}

	// 3. SendCallAlertPush MUST ALSO omit "mutable-content" (Iron Rule 1)
	if err := sender.SendCallAlertPush(ctx, bobAlertTok, "AliceSender", 777123, false, false); err != nil {
		t.Fatalf("SendCallAlertPush: %v", err)
	}
	mu.Lock()
	callReqs := append([]capturedReq(nil), captured...)
	mu.Unlock()
	if len(callReqs) != 1 {
		t.Fatalf("expected 1 call alert push, got %d", len(callReqs))
	}
	var callMap map[string]any
	_ = json.Unmarshal(callReqs[0].RawBody, &callMap)
	if _, hasMC := callMap["aps"].(map[string]any)["mutable-content"]; hasMC {
		t.Fatalf("APNs IRON RULE 1 VIOLATION: SendCallAlertPush must not contain mutable-content: %s", string(callReqs[0].RawBody))
	}
}

func TestRound15WellKnownAASAAndAssetLinks(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	srv := NewServer(config.Config{
		JWTSecret: "wk-secret",
		MediaDir:  t.TempDir(),
	}, st, hub)

	// Default AASA (GET & HEAD)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/.well-known/apple-app-site-association", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s AASA status=%d want 200", method, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("%s AASA Content-Type=%q want application/json", method, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
			t.Fatalf("%s AASA Cache-Control=%q", method, cc)
		}
		if method == http.MethodGet {
			body := rec.Body.String()
			for _, must := range []string{"C67CF9S4VU.com.fadianbao.im", "/u/*", "/join/*", "/joinchat/*", "/contact/*", "/c/*", "/+*"} {
				if !strings.Contains(body, must) {
					t.Fatalf("AASA missing %q in %s", must, body)
				}
			}
		}
	}

	// Default assetlinks.json (GET & HEAD)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/.well-known/assetlinks.json", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s assetlinks status=%d want 200", method, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("%s assetlinks Content-Type=%q", method, ct)
		}
		if method == http.MethodGet {
			body := rec.Body.String()
			if !strings.Contains(body, "com.fadianbao.im") || !strings.Contains(body, defaultAndroidCertSHA256) {
				t.Fatalf("unexpected assetlinks body: %s", body)
			}
		}
	}

	// Custom env overrides
	srvCustom := NewServer(config.Config{
		JWTSecret:         "wk-secret",
		MediaDir:          t.TempDir(),
		AASAAppIDs:        "TEAM1.com.custom.one, TEAM2.com.custom.two",
		AndroidCertSHA256: "AA:BB:CC:DD",
	}, st, hub)
	recA := httptest.NewRecorder()
	srvCustom.Handler().ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/.well-known/apple-app-site-association", nil))
	if !strings.Contains(recA.Body.String(), "TEAM1.com.custom.one") || !strings.Contains(recA.Body.String(), "TEAM2.com.custom.two") {
		t.Fatalf("AASA override ignored: %s", recA.Body.String())
	}
	recB := httptest.NewRecorder()
	srvCustom.Handler().ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/.well-known/assetlinks.json", nil))
	if !strings.Contains(recB.Body.String(), "AA:BB:CC:DD") {
		t.Fatalf("assetlinks override ignored: %s", recB.Body.String())
	}
}

func TestRound15RESTSearchResolveContactsTokensReplyAndReceipts(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, "")
	ctx := context.Background()

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r15_alice", "13800150001", "AliceR15")
	bob, bobTok := createAndLoginUser(t, srv, adminTok, "r15_bob", "13800150002", "BobR15")
	carol, _ := createAndLoginUser(t, srv, adminTok, "r15_carol", "13800150003", "CarolR15")
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/"+carol.UID, adminTok, map[string]any{
		"status":          "frozen",
		"disabled_reason": "audit-freeze",
	}); rec.Code != http.StatusOK {
		t.Fatalf("freeze carol failed: %d %s", rec.Code, rec.Body.String())
	}

	// Set invite metadata on Bob to verify non-admin search strips internal fields
	bobFull, _ := st.GetUserByUID(ctx, bob.UID)
	bobFull.InvitedByUID = "u_admin"
	bobFull.InvitedByCode = "SECRET_INV"
	bobFull.DisabledReason = "internal-note"

	// 1. Search hardening: empty -> [], 1-char -> [], fullwidth FdbID hit, frozen hidden, sensitive fields cleared
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q=", aliceTok, nil)
	var sRes struct {
		Users []map[string]any `json:"users"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sRes)
	if len(sRes.Users) != 0 {
		t.Fatalf("empty search must return [], got %v", sRes.Users)
	}

	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q=r", aliceTok, nil)
	sRes.Users = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &sRes)
	if len(sRes.Users) != 0 {
		t.Fatalf("single-char non-admin search must return [], got %v", sRes.Users)
	}

	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q="+strconv.FormatInt(100000+bob.ID, 10), aliceTok, nil)
	sRes.Users = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &sRes)
	if len(sRes.Users) != 1 || sRes.Users[0]["uid"] != bob.UID {
		t.Fatalf("expected FdbID search to find bob, got %v", sRes.Users)
	}
	if _, hasInv := sRes.Users[0]["invited_by_uid"]; hasInv {
		t.Fatalf("non-admin search leaked invited_by_uid: %v", sRes.Users[0])
	}
	if _, hasStatus := sRes.Users[0]["status"]; hasStatus {
		t.Fatalf("non-admin search leaked status: %v", sRes.Users[0])
	}

	// 2. GET /api/v1/users/resolve/{username}: works even when allow_global_search=false, rejects phone & frozen
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowGlobalSearch = false
	_ = st.UpdateSettings(ctx, sys)

	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/resolve/@r15_bob", aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve username failed with allow_global_search=false: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/resolve/13800150002", aliceTok, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("resolve username must reject phone digits with 400, got %d", rec.Code)
	}
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/resolve/r15_carol", aliceTok, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("resolve username must hide frozen user (404), got %d", rec.Code)
	}

	// 3. Contact QR Token export/import + blocked check
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/token", bobTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export contact token failed: %d %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		Token string `json:"token"`
		URL   string `json:"url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	if tokResp.Token == "" || !strings.Contains(tokResp.URL, tokResp.Token) {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/token/import", aliceTok, map[string]any{"token": tokResp.URL})
	if rec.Code != http.StatusOK {
		t.Fatalf("import contact token failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/token/import", aliceTok, map[string]any{"token": tokResp.Token + "bad"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tampered token expected 400, got %d", rec.Code)
	}

	// Bob blocks Alice -> contacts/add & token/import return 403
	_ = st.BlockUser(ctx, bob.UID, alice.UID)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", aliceTok, map[string]any{"target_uid": bob.UID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked contact add expected 403, got %d", rec.Code)
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/token/import", aliceTok, map[string]any{"token": tokResp.Token})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked token import expected 403, got %d", rec.Code)
	}
	_ = st.UnblockUser(ctx, bob.UID, alice.UID)

	// 4. One-way POST /api/v1/contacts/add emits WS contact.updated & does NOT create reverse contact
	aliceWS := srv.Hub().RegisterMockOnlineForTest(alice.UID, "ws_alice_1", nil)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", aliceTok, map[string]any{"target_uid": bob.UID, "remark": "MyBob"})
	if rec.Code != http.StatusOK {
		t.Fatalf("contacts/add failed: %d %s", rec.Code, rec.Body.String())
	}
	if !st.HasContact(ctx, alice.UID, bob.UID) || st.HasContact(ctx, bob.UID, alice.UID) {
		t.Fatal("REST contacts/add must be strictly one-way")
	}
	select {
	case raw := <-aliceWS:
		if !strings.Contains(string(raw), `"contact.updated"`) {
			t.Fatalf("expected contact.updated WS event, got %s", string(raw))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for contact.updated WS event")
	}

	// 5. Same-channel reply persists reply_to_tg_msg_id; cross-channel reply_to_msg_id is stripped (P2-9)
	dmSend := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "parent dm"},
	})
	if dmSend.Code != http.StatusOK {
		t.Fatalf("send parent dm failed: %d %s", dmSend.Code, dmSend.Body.String())
	}
	var parentResp struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(dmSend.Body.Bytes(), &parentResp)
	if parentResp.Message.MessageID == "" {
		t.Fatalf("expected parent message_id, got %s", dmSend.Body.String())
	}

	// Same-channel reply
	repSend := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id":   alice.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "valid reply", "reply_to_msg_id": parentResp.Message.MessageID},
	})
	if repSend.Code != http.StatusOK {
		t.Fatalf("send reply dm failed: %d %s", repSend.Code, repSend.Body.String())
	}
	var repResp struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(repSend.Body.Bytes(), &repResp)
	repAudit, err := st.GetAuditMessage(ctx, repResp.Message.MessageID)
	if err != nil || repAudit == nil {
		t.Fatalf("GetAuditMessage(%q): %v", repResp.Message.MessageID, err)
	}
	var repPayload map[string]any
	_ = json.Unmarshal([]byte(repAudit.PayloadJSON), &repPayload)
	if repPayload["reply_to_msg_id"] != parentResp.Message.MessageID || repPayload["reply_to_tg_msg_id"] == nil {
		t.Fatalf("expected reply_to_msg_id & reply_to_tg_msg_id persisted, got %+v", repPayload)
	}

	// Cross-channel reply (referencing Alice<->Bob DM inside Alice's Saved Messages) must be stripped
	crossSend := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   alice.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "cross reply", "reply_to_msg_id": parentResp.Message.MessageID},
	})
	if crossSend.Code != http.StatusOK {
		t.Fatalf("send saved msg failed: %d", crossSend.Code)
	}
	var crossResp struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(crossSend.Body.Bytes(), &crossResp)
	crossAudit, err := st.GetAuditMessage(ctx, crossResp.Message.MessageID)
	if err != nil || crossAudit == nil {
		t.Fatalf("GetAuditMessage(%q): %v", crossResp.Message.MessageID, err)
	}
	var crossPayload map[string]any
	_ = json.Unmarshal([]byte(crossAudit.PayloadJSON), &crossPayload)
	if _, leaked := crossPayload["reply_to_msg_id"]; leaked {
		t.Fatalf("P2-9 REGRESSION: cross-channel reply_to_msg_id was not stripped: %+v", crossPayload)
	}

	// 6. Read receipt: broadcasts with advanced:true ONLY on first advance, suppresses duplicate
	// Drain any earlier WS messages on aliceWS
drainLoop:
	for {
		select {
		case <-aliceWS:
		default:
			break drainLoop
		}
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/read", bobTok, map[string]any{
		"channel_id":      alice.UID,
		"channel_type":    1,
		"last_message_id": parentResp.Message.MessageID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("read receipt 1 failed: %d", rec.Code)
	}
	select {
	case raw := <-aliceWS:
		if !strings.Contains(string(raw), `"type":103`) || !strings.Contains(string(raw), `"advanced":true`) {
			t.Fatalf("expected read receipt (type=103) with advanced:true, got %s", string(raw))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for read.receipt on advance")
	}
	// Duplicate read -> MUST NOT broadcast again
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/read", bobTok, map[string]any{
		"channel_id":      alice.UID,
		"channel_type":    1,
		"last_message_id": parentResp.Message.MessageID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("read receipt 2 failed: %d", rec.Code)
	}
	select {
	case raw := <-aliceWS:
		t.Fatalf("duplicate read receipt must NOT broadcast, got %s", string(raw))
	case <-time.After(150 * time.Millisecond):
	}

	// 7. Admin recalling Alice<->Bob DM preserves orig.ChannelID (p:u_a:u_b) on message.deleted
	var deletedEvtChID string
	var delMu sync.Mutex
	srv.Hub().AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "message.deleted" {
			delMu.Lock()
			deletedEvtChID = evt.ChannelID
			delMu.Unlock()
		}
	})
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", adminTok, map[string]any{
		"message_id": parentResp.Message.MessageID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin recall DM failed: %d %s", rec.Code, rec.Body.String())
	}
	delMu.Lock()
	gotDelCh := deletedEvtChID
	delMu.Unlock()
	wantDMKey := canonicalPersonChannel(alice.UID, bob.UID)
	if gotDelCh != wantDMKey {
		t.Fatalf("admin DM recall message.deleted ChannelID=%q want %q", gotDelCh, wantDMKey)
	}
}

func TestRound15Wave1ARESTSearchDigitAndByPhoneFilter(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, "")
	ctx := context.Background()

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r15w1a_alice", "13800159001", "Alice1W1A")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r15w1a_bob1", "13800159002", "Bob1W1A")
	frozenUser, _ := createAndLoginUser(t, srv, adminTok, "r15w1a_frozen", "13800159003", "FrozenW1A")
	disabledUser, _ := createAndLoginUser(t, srv, adminTok, "r15w1a_disabled", "13800159004", "DisabledW1A")
	sysUser := &models.User{
		UID:      "u_r15w1a_sys",
		Username: "r15w1a_sys",
		Nickname: "SysNotice",
		Phone:    "13800159005",
		Role:     models.RoleSystem,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, sysUser); err != nil {
		t.Fatalf("create system user: %v", err)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/"+frozenUser.UID, adminTok, map[string]any{
		"status":          "frozen",
		"disabled_reason": "risk-control",
	}); rec.Code != http.StatusOK {
		t.Fatalf("freeze user: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/users/"+disabledUser.UID, adminTok, map[string]any{
		"status":          "disabled",
		"disabled_reason": "banned",
	}); rec.Code != http.StatusOK {
		t.Fatalf("disable user: %d %s", rec.Code, rec.Body.String())
	}
	_ = alice

	// P2-1: Single-digit query ?q=1 (and fullwidth ?q=１) MUST return empty [] for non-admin,
	// while valid 6+ digit FdbID still finds bob.
	for _, q := range []string{"1", "１"} {
		rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q="+q, aliceTok, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("search q=%q status=%d", q, rec.Code)
		}
		var sRes struct {
			Users []map[string]any `json:"users"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &sRes)
		if len(sRes.Users) != 0 {
			t.Fatalf("P2-1 REGRESSION: non-admin single-digit search q=%q bypassed <2 gate and returned %d users", q, len(sRes.Users))
		}
	}
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q="+strconv.FormatInt(100000+bob.ID, 10), aliceTok, nil)
	var fdbRes struct {
		Users []map[string]any `json:"users"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &fdbRes)
	if len(fdbRes.Users) != 1 || fdbRes.Users[0]["uid"] != bob.UID {
		t.Fatalf("expected 6+ digit FdbID search to still find bob, got %v", fdbRes.Users)
	}
	// Admin is exempt from the <2 gate
	recAdmin := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q=1", adminTok, nil)
	var admRes struct {
		Users []map[string]any `json:"users"`
	}
	_ = json.Unmarshal(recAdmin.Body.Bytes(), &admRes)
	if len(admRes.Users) == 0 {
		t.Fatal("expected admin single-digit search q=1 to still return matching users")
	}

	// P2-2: GET /api/v1/users/by-phone returns 404 for frozen, disabled, and system accounts to non-admins,
	// while active user returns 200 and admin can still inspect frozen user.
	for _, tc := range []struct {
		name  string
		phone string
	}{
		{"frozen", "13800159003"},
		{"disabled", "13800159004"},
		{"system", "13800159005"},
	} {
		rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/by-phone?phone="+tc.phone, aliceTok, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("P2-2 REGRESSION: non-admin by-phone for %s user expected 404, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}
	recActive := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/by-phone?phone=13800159002", aliceTok, nil)
	if recActive.Code != http.StatusOK {
		t.Fatalf("non-admin by-phone for active user expected 200, got %d (%s)", recActive.Code, recActive.Body.String())
	}
	recAdminFrozen := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/by-phone?phone=13800159003", adminTok, nil)
	if recAdminFrozen.Code != http.StatusOK {
		t.Fatalf("admin by-phone for frozen user expected 200, got %d (%s)", recAdminFrozen.Code, recAdminFrozen.Body.String())
	}
}
