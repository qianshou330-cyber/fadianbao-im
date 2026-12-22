package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func TestV33ChinaNetworkAndOfficialParity(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-v33-test",
		JWTSecret:           "v33-test-secret-key-32-bytes-long",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		MaxUploadMB:         10,
		RateLimitEnabled:    false,
		ICEServersJSON:      `[{"urls":["stun:stun.miwifi.com:3478","stun:stun.qq.com:3478"]}]`,
	}
	srv := NewServer(cfg, st, nil)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("seed tests: %v", err)
	}

	// Enable open registration so we can create a 3rd test user
	curSet, _ := st.GetSettings(ctx)
	curSet.RegistrationMode = models.RegModeOpen
	_ = st.UpdateSettings(ctx, curSet)

	reqJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	login := func(u, p string) (string, string) {
		rr := reqJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": u, "password": p})
		if rr.Code != 200 {
			t.Fatalf("login %s failed: %d %s", u, rr.Code, rr.Body.String())
		}
		var out struct {
			Token string      `json:"token"`
			User  models.User `json:"user"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.Token, out.User.UID
	}

	adminTok, _ := login("admin", "Admin123456!")
	t1Tok, t1UID := login("test01", "Test123456!")
	t2Tok, t2UID := login("test02", "Test123456!")

	// Register user 3 for join request & ban test
	rrReg := reqJSON(http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username": "test03",
		"password": "Test123456!",
		"nickname": "测试三号",
	})
	if rrReg.Code != 200 && rrReg.Code != 201 {
		t.Fatalf("register test03 failed: %d %s", rrReg.Code, rrReg.Body.String())
	}
	t3Tok, t3UID := login("test03", "Test123456!")

	// 1. Default test group MUST be standard group (not forum) + China STUN (no google.com!)
	gTest, err := st.GetGroup(ctx, "g_fdb_test_room")
	if err != nil || gTest.Kind != models.GroupKindGroup {
		t.Fatalf("expected standard group for g_fdb_test_room, got %+v err=%v", gTest, err)
	}
	rrICE := reqJSON(http.MethodGet, "/api/v1/calls/ice-servers", t1Tok, nil)
	if rrICE.Code != 200 || strings.Contains(rrICE.Body.String(), "google.com") || !strings.Contains(rrICE.Body.String(), "miwifi") {
		t.Fatalf("expected China STUN servers without google.com, got: %s", rrICE.Body.String())
	}

	// 2. Single-RTT /api/v1/channels/bootstrap returns messages + pins + scheduled in 1 round-trip
	rrSend := reqJSON(http.MethodPost, "/api/v1/messages/send", t1Tok, map[string]any{
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"payload":      map[string]any{"type": 1, "text": "Hello @test02 欢迎来到 v3.3.0 单RTT加速群！"},
	})
	if rrSend.Code != 200 {
		t.Fatalf("send group msg failed: %d %s", rrSend.Code, rrSend.Body.String())
	}
	var sent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(rrSend.Body.Bytes(), &sent)

	rrBoot := reqJSON(http.MethodGet, "/api/v1/channels/bootstrap?channel_id=g_fdb_test_room&channel_type=2&limit=40", t2Tok, nil)
	if rrBoot.Code != 200 || !strings.Contains(rrBoot.Body.String(), "单RTT加速群") {
		t.Fatalf("bootstrap failed: %d %s", rrBoot.Code, rrBoot.Body.String())
	}

	// 3. Unread @mentions & mark read
	rrMentions := reqJSON(http.MethodGet, "/api/v1/channels/unread-mentions?channel_id=g_fdb_test_room&channel_type=2", t2Tok, nil)
	if rrMentions.Code != 200 || !strings.Contains(rrMentions.Body.String(), sent.Message.MessageID) {
		t.Fatalf("expected unread mention for test02, got: %d %s", rrMentions.Code, rrMentions.Body.String())
	}
	_ = reqJSON(http.MethodPost, "/api/v1/channels/read-mentions", t2Tok, map[string]any{"channel_id": "g_fdb_test_room", "channel_type": 2})
	rrMentionsAfter := reqJSON(http.MethodGet, "/api/v1/channels/unread-mentions?channel_id=g_fdb_test_room&channel_type=2", t2Tok, nil)
	if strings.Contains(rrMentionsAfter.Body.String(), sent.Message.MessageID) {
		t.Fatalf("expected mentions cleared after read-mentions: %s", rrMentionsAfter.Body.String())
	}

	// 4. Multi-admin rights + join approval queue + multi-link invite with usage limit
	rrAdmin := reqJSON(http.MethodPut, "/api/v1/groups/g_fdb_test_room/admins/"+t2UID, t1Tok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"ban_users": true, "invite_users": true},
		"custom_title": "值班管理员",
	})
	if rrAdmin.Code != 200 {
		t.Fatalf("set group admin failed: %d %s", rrAdmin.Code, rrAdmin.Body.String())
	}
	// Create multi-invite with request_needed=true & usage_limit=5
	rrInv := reqJSON(http.MethodPost, "/api/v1/groups/g_fdb_test_room/invites", t2Tok, map[string]any{
		"title":          "华东审批专链",
		"usage_limit":    5,
		"request_needed": true,
	})
	if rrInv.Code != 201 {
		t.Fatalf("create invite failed: %d %s", rrInv.Code, rrInv.Body.String())
	}
	var invRes struct {
		Invite models.GroupInvite `json:"invite"`
	}
	_ = json.Unmarshal(rrInv.Body.Bytes(), &invRes)

	// test03 joins via approval-required invite -> 202 pending_approval
	rrJoin := reqJSON(http.MethodPost, "/api/v1/groups/join/"+invRes.Invite.Slug, t3Tok, nil)
	if rrJoin.Code != http.StatusAccepted || !strings.Contains(rrJoin.Body.String(), "pending_approval") {
		t.Fatalf("expected 202 pending_approval, got: %d %s", rrJoin.Code, rrJoin.Body.String())
	}
	rrReqs := reqJSON(http.MethodGet, "/api/v1/groups/g_fdb_test_room/join-requests", t2Tok, nil)
	if rrReqs.Code != 200 || !strings.Contains(rrReqs.Body.String(), t3UID) {
		t.Fatalf("expected test03 in join requests, got: %d %s", rrReqs.Code, rrReqs.Body.String())
	}
	rrApprove := reqJSON(http.MethodPost, "/api/v1/groups/g_fdb_test_room/join-requests/review", t2Tok, map[string]any{
		"user_uid": t3UID,
		"approve":  true,
	})
	if rrApprove.Code != 200 {
		t.Fatalf("approve join request failed: %d %s", rrApprove.Code, rrApprove.Body.String())
	}

	// 5. Built-in Zero-Wall Animated GIFs (valid GIF89a header + immutable cache) & Saved GIFs
	rrGifSearch := reqJSON(http.MethodGet, "/api/v1/gifs/search?q=ok", t1Tok, nil)
	if rrGifSearch.Code != 200 || !strings.Contains(rrGifSearch.Body.String(), "/api/v1/gifs/builtin/ok_pulse.gif") {
		t.Fatalf("gif search failed: %d %s", rrGifSearch.Code, rrGifSearch.Body.String())
	}
	rrGifBin := reqJSON(http.MethodGet, "/api/v1/gifs/builtin/ok_pulse.gif", "", nil)
	if rrGifBin.Code != 200 || !bytes.HasPrefix(rrGifBin.Body.Bytes(), []byte("GIF89a")) {
		t.Fatalf("expected valid GIF89a binary, got code=%d len=%d", rrGifBin.Code, rrGifBin.Body.Len())
	}
	if !strings.Contains(rrGifBin.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable Cache-Control on builtin GIF")
	}

	// 6. Cloud Stickers, Common Groups, Multi-Avatar Gallery & Account TTL
	_ = reqJSON(http.MethodPost, "/api/v1/stickers/user", t1Tok, map[string]any{"sticker_id": "900101", "kind": "fave", "emoji": "🔥"})
	rrSt := reqJSON(http.MethodGet, "/api/v1/stickers/user?kind=fave", t1Tok, nil)
	if rrSt.Code != 200 || !strings.Contains(rrSt.Body.String(), "900101") {
		t.Fatalf("user fave stickers failed: %d %s", rrSt.Code, rrSt.Body.String())
	}
	rrCommon := reqJSON(http.MethodGet, "/api/v1/users/"+t2UID+"/common-chats", t1Tok, nil)
	if rrCommon.Code != 200 || !strings.Contains(rrCommon.Body.String(), "g_fdb_test_room") {
		t.Fatalf("common chats failed: %d %s", rrCommon.Code, rrCommon.Body.String())
	}
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_av1", UploaderUID: t1UID, Kind: "avatar", MimeType: "image/jpeg"})
	_ = reqJSON(http.MethodPost, "/api/v1/users/"+t1UID+"/photos", t1Tok, map[string]any{"url": "/api/v1/media/f_av1"})
	rrPhotos := reqJSON(http.MethodGet, "/api/v1/users/"+t1UID+"/photos", t1Tok, nil)
	if rrPhotos.Code != 200 || !strings.Contains(rrPhotos.Body.String(), "f_av1") {
		t.Fatalf("profile photos failed: %d %s", rrPhotos.Code, rrPhotos.Body.String())
	}
	rrTTL := reqJSON(http.MethodPatch, "/api/v1/account/ttl", t1Tok, map[string]any{"days": 180})
	if rrTTL.Code != 200 || !strings.Contains(rrTTL.Body.String(), "180") {
		t.Fatalf("account ttl failed: %d %s", rrTTL.Code, rrTTL.Body.String())
	}

	// 7. Message Translation (built-in zero-key + custom upstream mock + API key redaction on public config!)
	rrTrBuiltin := reqJSON(http.MethodPost, "/api/v1/messages/translate", t1Tok, map[string]any{
		"text":        "good morning",
		"target_lang": "zh-CN",
	})
	if rrTrBuiltin.Code != 200 || !strings.Contains(rrTrBuiltin.Body.String(), "早上好") {
		t.Fatalf("builtin translation failed: %d %s", rrTrBuiltin.Code, rrTrBuiltin.Body.String())
	}
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"来自自定义翻译引擎的精准译文"}}]}`))
	}))
	defer mockUpstream.Close()

	srv.SetAllowLocalProxyTargetsForTest(true)
	rrSetUp := reqJSON(http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"translate_api_url": mockUpstream.URL + "/v1/chat/completions",
		"translate_api_key": "sk-secret-do-not-leak-12345",
		"translate_model":   "deepseek-chat",
	})
	if rrSetUp.Code != 200 {
		t.Fatalf("update translate config failed: %d %s", rrSetUp.Code, rrSetUp.Body.String())
	}
	// Verify public config NEVER leaks translate_api_key!
	rrPub := reqJSON(http.MethodGet, "/api/v1/config/public", "", nil)
	if strings.Contains(rrPub.Body.String(), "sk-secret-do-not-leak-12345") {
		t.Fatalf("SECURITY FAILURE: translate_api_key leaked in /api/v1/config/public!")
	}
	rrTrCustom := reqJSON(http.MethodPost, "/api/v1/messages/translate", t1Tok, map[string]any{
		"text":        "hello world",
		"target_lang": "zh-CN",
	})
	if rrTrCustom.Code != 200 || !strings.Contains(rrTrCustom.Body.String(), "来自自定义翻译引擎的精准译文") {
		t.Fatalf("custom upstream translation failed: %d %s", rrTrCustom.Code, rrTrCustom.Body.String())
	}

	// 8. Moderation Report Submission -> Admin Queue -> Resolve (delete_and_ban)
	rrMsg3 := reqJSON(http.MethodPost, "/api/v1/messages/send", t3Tok, map[string]any{
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"payload":      map[string]any{"type": 1, "text": "违规广告链接测试消息"},
	})
	var sent3 struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(rrMsg3.Body.Bytes(), &sent3)

	rrRep := reqJSON(http.MethodPost, "/api/v1/reports", t1Tok, map[string]any{
		"target_uid":   t3UID,
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"message_id":   sent3.Message.MessageID,
		"reason":       "spam",
		"comment":      "群内发违规广告",
	})
	if rrRep.Code != 201 {
		t.Fatalf("create report failed: %d %s", rrRep.Code, rrRep.Body.String())
	}
	var repOut struct {
		Report models.ModerationReport `json:"report"`
	}
	_ = json.Unmarshal(rrRep.Body.Bytes(), &repOut)

	rrAdminReps := reqJSON(http.MethodGet, "/api/v1/admin/reports?status=pending", adminTok, nil)
	if rrAdminReps.Code != 200 || !strings.Contains(rrAdminReps.Body.String(), "违规广告链接测试消息") {
		t.Fatalf("admin list reports failed: %d %s", rrAdminReps.Code, rrAdminReps.Body.String())
	}
	rrResolve := reqJSON(http.MethodPost, "/api/v1/admin/reports/"+repOut.Report.ReportID+"/resolve", adminTok, map[string]any{
		"action": "delete_and_ban",
		"reason": "确认违规广告",
	})
	if rrResolve.Code != 200 {
		t.Fatalf("admin resolve report failed: %d %s", rrResolve.Code, rrResolve.Body.String())
	}
	// Verify test03 is now disabled and message recalled
	u3, _ := st.GetUserByUID(ctx, t3UID)
	if u3.Status != "disabled" {
		t.Fatalf("expected test03 disabled after delete_and_ban, got %s", u3.Status)
	}
	m3, m3Err := st.GetMessageByID(ctx, sent3.Message.MessageID)
	if m3 != nil || m3Err == nil {
		t.Fatalf("expected reported message hard-deleted after delete_and_ban, got m3=%+v err=%v", m3, m3Err)
	}

	// 9. Verify new v3.3 feature flags enforce 403 when disabled
	_ = reqJSON(http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]bool{"allow_gif_search": false, "allow_message_translate": false},
	})
	if rr := reqJSON(http.MethodGet, "/api/v1/gifs/search?q=ok", t1Tok, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_gif_search disabled, got %d", rr.Code)
	}
	if rr := reqJSON(http.MethodPost, "/api/v1/messages/translate", t1Tok, map[string]any{"text": "hi"}); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_message_translate disabled, got %d", rr.Code)
	}
}
