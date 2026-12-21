package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

type sentFrame struct {
	FromUID     string
	ChannelID   string
	ChannelType uint8
	Payload     map[string]any
}

type fakeMessenger struct {
	mu     sync.Mutex
	tokens map[string]string
	sent   []sentFrame
}

func newFakeMessenger() *fakeMessenger {
	return &fakeMessenger{tokens: make(map[string]string)}
}

func (f *fakeMessenger) Ready(_ context.Context) error { return nil }
func (f *fakeMessenger) RegisterUserToken(_ context.Context, uid, token string, _, _ uint8) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[uid] = token
	return nil
}
func (f *fakeMessenger) UpsertChannel(_ context.Context, _ string, _ uint8, _ []string) error {
	return nil
}
func (f *fakeMessenger) AddSubscribers(_ context.Context, _ string, _ uint8, _ []string) error {
	return nil
}
func (f *fakeMessenger) SendMessage(_ context.Context, fromUID, channelID string, channelType uint8, payloadJSON []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var p map[string]any
	_ = json.Unmarshal(payloadJSON, &p)
	f.sent = append(f.sent, sentFrame{
		FromUID:     fromUID,
		ChannelID:   channelID,
		ChannelType: channelType,
		Payload:     p,
	})
	return nil
}

func doReq(t *testing.T, h http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEndToEndBusinessFlows(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := config.Config{
		Port:          "8080",
		PublicWSURL:   "ws://127.0.0.1:5200",
		PublicAPIURL:  "http://127.0.0.1:8080",
		JWTSecret:     "test-secret-key",
		AdminUsername: "admin",
		AdminPassword: "AdminPassword123",
		MediaDir:      tmpDir,
		MaxUploadMB:   10,
	}
	st := store.NewMemoryStore()
	wk := newFakeMessenger()
	srv := NewServer(cfg, st, wk)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Admin login
	rec := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    "admin",
		"password": "AdminPassword123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", rec.Code, rec.Body.String())
	}
	var adminLogin struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adminLogin)

	// 2. Invite-only registration rejected without invite code
	rec = doReq(t, h, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username": "alice",
		"password": "password123",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without invite code, got %d", rec.Code)
	}

	// 3. Fetch admin's personal 6-digit invite code and register Alice
	recInv := doReq(t, h, http.MethodGet, "/api/v1/auth/my-invite-code", adminLogin.Token, nil)
	if recInv.Code != http.StatusOK {
		t.Fatalf("fetch admin invite code failed: %d %s", recInv.Code, recInv.Body.String())
	}
	var adminInvResp struct {
		Invite models.InviteCode `json:"invite"`
	}
	_ = json.Unmarshal(recInv.Body.Bytes(), &adminInvResp)

	rec = doReq(t, h, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username":    "alice",
		"nickname":    "林默",
		"password":    "password123",
		"invite_code": adminInvResp.Invite.Code,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("register alice failed: %d %s", rec.Code, rec.Body.String())
	}
	var aliceAuth struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceAuth)

	// 4. Admin creates Bob directly
	rec = doReq(t, h, http.MethodPost, "/api/v1/admin/users", adminLogin.Token, map[string]any{
		"username": "bob_u1",
		"nickname": "陈安",
		"password": "password123",
		"role":     "member",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create bob failed: %d %s", rec.Code, rec.Body.String())
	}
	var bobResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bobResp)

	// Bob login
	rec = doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    "bob_u1",
		"password": "password123",
	})
	var bobAuth struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bobAuth)
	_ = st.AddFriend(context.Background(), aliceAuth.User.UID, bobResp.User.UID, "")

	// 5. Send message & recall -> verify Anti-Recall policy all_users vs admins_only under keep_with_notice mode
	// (Round 10 default mode is hide_member_revoke, covered in TestRound10AntiRecallHideMemberRevokeDefaultAndModes.)
	rec = doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminLogin.Token, map[string]any{
		"anti_recall_mode": "keep_with_notice",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to keep_with_notice failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceAuth.Token, map[string]any{
		"message_id":   "msg-secret-1",
		"channel_id":   bobResp.User.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type": 1,
			"text": "重要报价 8800 元",
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("send msg failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/recall", aliceAuth.Token, map[string]any{
		"message_id":   "msg-secret-1",
		"channel_id":   bobResp.User.UID,
		"channel_type": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("recall msg failed: %d %s", rec.Code, rec.Body.String())
	}

	// Default policy = all_users -> Bob still sees original text with is_recalled=true
	rec = doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+aliceAuth.User.UID+"&channel_type=1", bobAuth.Token, nil)
	if !strings.Contains(rec.Body.String(), "重要报价 8800 元") {
		t.Fatalf("expected original text retained under all_users policy, got: %s", rec.Body.String())
	}

	// Switch policy to admins_only -> Bob sees redacted, Admin audit still retains original!
	rec = doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminLogin.Token, map[string]any{
		"anti_recall_policy": "admins_only",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update settings failed: %d", rec.Code)
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+aliceAuth.User.UID+"&channel_type=1", bobAuth.Token, nil)
	if strings.Contains(rec.Body.String(), "重要报价 8800 元") {
		t.Fatalf("expected redacted for member under admins_only policy, got: %s", rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/admin/audit/recalled", adminLogin.Token, nil)
	if !strings.Contains(rec.Body.String(), "重要报价 8800 元") {
		t.Fatalf("expected admin audit log to retain original text, got: %s", rec.Body.String())
	}

	// 6. Folders & Broadcast with {nickname} template variable
	rec = doReq(t, h, http.MethodPost, "/api/v1/folders", aliceAuth.Token, map[string]any{
		"name":      "VIP 客户",
		"color_hex": "#16A34A",
		"items":     []map[string]any{{"channel_id": bobResp.User.UID, "channel_type": 1}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create folder failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceAuth.Token, map[string]any{
		"title":         "节日问候",
		"template_text": "你好 {nickname}，发电报已升级！",
		"throttle_ms":   0,
		"targets": []map[string]any{
			{"channel_id": bobResp.User.UID, "channel_type": 1, "target_name": "陈安"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("broadcast failed: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "你好 陈安，发电报已升级！") {
		t.Fatalf("expected rendered nickname in broadcast response, got: %s", rec.Body.String())
	}

	// 7. Media upload & download
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	part, _ := mw.CreateFormFile("file", "hello.txt")
	_, _ = part.Write([]byte("fadianbao-media-bytes"))
	_ = mw.WriteField("kind", "file")
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
	upReq.Header.Set("Authorization", "Bearer "+aliceAuth.Token)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("media upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upResp struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upResp)
	unauthRec := doReq(t, h, http.MethodGet, "/api/v1/media/"+upResp.File.FileID, "", nil)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthenticated media download 401, got %d %s", unauthRec.Code, unauthRec.Body.String())
	}
	dlRec := doReq(t, h, http.MethodGet, upResp.File.URL, "", nil)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "fadianbao-media-bytes" {
		t.Fatalf("signed media download mismatch: %d %s", dlRec.Code, dlRec.Body.String())
	}
	bearerRec := doReq(t, h, http.MethodGet, "/api/v1/media/"+upResp.File.FileID, aliceAuth.Token, nil)
	if bearerRec.Code != http.StatusOK || bearerRec.Body.String() != "fadianbao-media-bytes" {
		t.Fatalf("bearer media download mismatch: %d %s", bearerRec.Code, bearerRec.Body.String())
	}

	// 8. Self-update check
	rec = doReq(t, h, http.MethodPost, "/api/v1/admin/releases", adminLogin.Token, map[string]any{
		"platform":     "windows",
		"version_name": "1.1.0",
		"version_code": 2,
		"download_url": "https://example.com/FaDianBao-Setup-1.1.0.exe",
		"sha256":       "abc123",
		"changelog":    "新增语音波形优化",
		"force_update": false,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create release failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/updater/check?platform=windows&version_code=1", "", nil)
	if !strings.Contains(rec.Body.String(), `"has_update":true`) || !strings.Contains(rec.Body.String(), "1.1.0") {
		t.Fatalf("expected update available, got: %s", rec.Body.String())
	}
}
