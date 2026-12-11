package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/coder/websocket"
)

func TestV3FullRealtimeWSAdminAndTelegramParity(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	snapFile := filepath.Join(tmpDir, "fdb_state.json")

	mem := store.NewMemoryStore()
	if err := mem.EnableSnapshot(snapFile); err != nil {
		t.Fatalf("enable snapshot: %v", err)
	}

	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-v3-test",
		JWTSecret:           "v3-test-secret-key-32-bytes-long",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            filepath.Join(tmpDir, "media"),
		MaxUploadMB:         10,
		RateLimitEnabled:    false,
		ICEServersJSON:      `[{"urls":["stun:stun.l.google.com:19302"]}]`,
	}

	srv := api.NewServer(cfg, mem, nil) // nil external => pure built-in Go WS Hub!
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("seed test accounts: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doJSON := func(method, path, token string, body any) (int, map[string]any) {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Verify /admin/ SPA serves HTTP 200 HTML
	adminResp, err := http.Get(ts.URL + "/admin/")
	if err != nil || adminResp.StatusCode != 200 {
		t.Fatalf("expected /admin/ 200, got err=%v resp=%v", err, adminResp)
	}
	_ = adminResp.Body.Close()

	// 2. Login admin, test01, and test02
	code, adminLogin := doJSON("POST", "/api/v1/auth/login", "", map[string]any{
		"username": "admin", "password": "Admin123456!", "platform": "web",
	})
	if code != 200 {
		t.Fatalf("admin login failed: %d %v", code, adminLogin)
	}
	adminTok := adminLogin["token"].(string)

	code, t1Login := doJSON("POST", "/api/v1/auth/login", "", map[string]any{
		"username": "test01", "password": "Test123456!", "device_name": "Windows PC", "platform": "desktop",
	})
	if code != 200 {
		t.Fatalf("test01 login failed: %d %v", code, t1Login)
	}
	t1Tok := t1Login["token"].(string)
	t1UID := t1Login["user"].(map[string]any)["uid"].(string)

	code, t2Login := doJSON("POST", "/api/v1/auth/login", "", map[string]any{
		"username": "test02", "password": "Test123456!", "device_name": "Friend PC", "platform": "web",
	})
	if code != 200 {
		t.Fatalf("test02 login failed: %d %v", code, t2Login)
	}
	t2Tok := t2Login["token"].(string)
	t2UID := t2Login["user"].(map[string]any)["uid"].(string)

	// Verify test01 already has test02 as mutual friend and shared forum group
	code, t1Contacts := doJSON("GET", "/api/v1/contacts", t1Tok, nil)
	if code != 200 || len(t1Contacts["contacts"].([]any)) == 0 {
		t.Fatalf("expected test01 to have seeded mutual contact test02: %v", t1Contacts)
	}

	// 3. Connect BOTH test01 and test02 to live built-in WebSocket `/ws`
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsCtx, wsCancel := context.WithTimeout(ctx, 10*time.Second)
	defer wsCancel()

	c1, _, err := websocket.Dial(wsCtx, wsBase+"?token="+t1Tok+"&platform=desktop", nil)
	if err != nil {
		t.Fatalf("ws dial test01: %v", err)
	}
	defer c1.CloseNow()

	c2, _, err := websocket.Dial(wsCtx, wsBase+"?token="+t2Tok+"&platform=web", nil)
	if err != nil {
		t.Fatalf("ws dial test02: %v", err)
	}
	defer c2.CloseNow()

	// Drain initial ws.ready frames
	readEvent := func(conn *websocket.Conn, wantType string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, raw, err := conn.Read(rctx)
			cancel()
			if err != nil {
				t.Fatalf("ws read waiting for %s failed: %v", wantType, err)
			}
			var evt map[string]any
			_ = json.Unmarshal(raw, &evt)
			if evt["type"] == wantType {
				return evt
			}
		}
		t.Fatalf("timed out waiting for ws event %s", wantType)
		return nil
	}

	readEvent(c1, "ws.ready")
	readEvent(c2, "ws.ready")

	// Presence check: both users online!
	code, pres := doJSON("GET", "/api/v1/presence?uids="+t1UID+","+t2UID, t1Tok, nil)
	if code != 200 {
		t.Fatalf("presence check failed: %d", code)
	}
	pMap := pres["presence"].(map[string]any)
	if !pMap[t2UID].(map[string]any)["online"].(bool) {
		t.Fatalf("expected test02 online, got %v", pMap)
	}

	// Typing indicator: test01 -> test02 over WS
	code, _ = doJSON("POST", "/api/v1/presence/typing", t1Tok, map[string]any{
		"channel_id": t2UID, "channel_type": 1, "action": "typing",
	})
	if code != 200 {
		t.Fatalf("typing post failed: %d", code)
	}
	typEvt := readEvent(c2, "typing.update")
	if typEvt["from_uid"] != t1UID {
		t.Fatalf("unexpected typing sender: %v", typEvt)
	}

	// Real-time 1v1 chat message: test01 -> test02 over WS!
	code, sendRes := doJSON("POST", "/api/v1/messages/send", t1Tok, map[string]any{
		"channel_id":   t2UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "你好朋友，发电报 v3.0 实时消息秒达！"},
	})
	if code != 200 {
		t.Fatalf("send msg failed: %d %v", code, sendRes)
	}
	msgEvt := readEvent(c2, "message.event")
	if !strings.Contains(string(mustMarshalTest(msgEvt["payload"])), "实时消息秒达") {
		t.Fatalf("unexpected ws message payload: %v", msgEvt)
	}

	// WebRTC 1v1 Video Call Signaling (default hidden in v4.2 -> enable via admin): test01 offer -> test02 receives call.signal!
	code, _ = doJSON("PATCH", "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_voice_call": true, "allow_video_call": true},
	})
	if code != 200 {
		t.Fatalf("enable call flags failed: %d", code)
	}
	code, iceRes := doJSON("GET", "/api/v1/calls/ice-servers", t1Tok, nil)
	if code != 200 || len(iceRes["ice_servers"].([]any)) == 0 {
		t.Fatalf("ice servers failed: %d %v", code, iceRes)
	}
	code, _ = doJSON("POST", "/api/v1/calls/signal", t1Tok, map[string]any{
		"target_uid":  t2UID,
		"signal_type": "offer",
		"is_video":    true,
		"sdp":         "v=0\r\no=- 12345 2 IN IP4 127.0.0.1\r\n",
	})
	if code != 200 {
		t.Fatalf("call signal failed: %d", code)
	}
	callEvt := readEvent(c2, "call.signal")
	if callEvt["from_uid"] != t1UID {
		t.Fatalf("unexpected call signal: %v", callEvt)
	}

	// 4. Multi-Pinned Messages, Auto-Delete Expiry, SSRF Guard, Forum Topics & Channel Comments
	msgID := sendRes["message"].(map[string]any)["message_id"].(string)
	code, pinRes := doJSON("POST", "/api/v1/channels/pins", t1Tok, map[string]any{
		"channel_id": t2UID, "channel_type": 1, "message_id": msgID, "preview_text": "置顶第一条",
	})
	if code != 200 || len(pinRes["pins"].([]any)) != 1 {
		t.Fatalf("multi-pin add failed: %d %v", code, pinRes)
	}

	// SSRF protection must block localhost/private IPs!
	code, _ = doJSON("GET", "/api/v1/links/preview?url=http://127.0.0.1:8080/api/v1/health", t1Tok, nil)
	if code != http.StatusForbidden {
		t.Fatalf("expected SSRF 403 for 127.0.0.1, got %d", code)
	}

	// Broadcast channel + views + comments
	code, chRes := doJSON("POST", "/api/v1/groups", t1Tok, map[string]any{
		"name": "官方公告频道", "kind": models.GroupKindChannel, "member_uids": []string{t2UID},
	})
	if code != 201 {
		t.Fatalf("create channel failed: %d %v", code, chRes)
	}
	chID := chRes["group"].(map[string]any)["group_id"].(string)
	code, postRes := doJSON("POST", "/api/v1/messages/send", t1Tok, map[string]any{
		"channel_id": chID, "channel_type": 2, "payload": map[string]any{"type": 1, "text": "频道第一篇公告"},
	})
	if code != 200 {
		t.Fatalf("channel post failed: %d %v", code, postRes)
	}
	postID := postRes["message"].(map[string]any)["message_id"].(string)

	// Member cannot post in broadcast channel (403)
	code, _ = doJSON("POST", "/api/v1/messages/send", t2Tok, map[string]any{
		"channel_id": chID, "channel_type": 2, "payload": map[string]any{"type": 1, "text": "普通成员发帖应被拦截"},
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for member posting in channel, got %d", code)
	}

	// Views & Comments work
	code, viewRes := doJSON("POST", "/api/v1/channels/views", t2Tok, map[string]any{"message_ids": []string{postID}})
	if code != 200 || int(viewRes["views"].(map[string]any)[postID].(float64)) != 1 {
		t.Fatalf("views increment failed: %d %v", code, viewRes)
	}
	code, _ = doJSON("POST", "/api/v1/channels/"+chID+"/posts/"+postID+"/comments", t2Tok, map[string]any{"text": "沙发评论！"})
	if code != 201 {
		t.Fatalf("add comment failed: %d", code)
	}
	code, cmts := doJSON("GET", "/api/v1/channels/"+chID+"/posts/"+postID+"/comments", t1Tok, nil)
	if code != 200 || len(cmts["comments"].([]any)) != 1 {
		t.Fatalf("list comments failed: %d %v", code, cmts)
	}

	// Auto-delete expiry test
	code, _ = doJSON("POST", "/api/v1/messages/send", t1Tok, map[string]any{
		"channel_id": t2UID, "channel_type": 1, "ttl_sec": 1,
		"payload": map[string]any{"type": 1, "text": "1秒后阅后即焚"},
	})
	if code != 200 {
		t.Fatalf("send ttl msg failed: %d", code)
	}
	expired, err := mem.DeleteExpiredMessages(ctx, time.Now().Add(2*time.Second))
	if err != nil || len(expired) != 1 {
		t.Fatalf("expected 1 expired message, got %d err=%v", len(expired), err)
	}

	// 5. Standalone Admin Console APIs: Dashboard, Batch Test Account Generator, Kick & Audit Logs
	code, dash := doJSON("GET", "/api/v1/admin/dashboard", adminTok, nil)
	if code != 200 {
		t.Fatalf("admin dashboard failed: %d %v", code, dash)
	}
	stats := dash["stats"].(map[string]any)
	if int(stats["online_users"].(float64)) < 2 || stats["engine_mode"] != "builtin_ws" {
		t.Fatalf("unexpected dashboard stats: %v", stats)
	}

	code, batchRes := doJSON("POST", "/api/v1/admin/users/batch-test", adminTok, map[string]any{
		"count": 2, "prefix": "friend", "make_mutual_friends": true, "create_shared_group": true,
	})
	if code != 201 || len(batchRes["accounts"].([]any)) != 2 || batchRes["shared_group"] == nil {
		t.Fatalf("admin batch-test failed: %d %v", code, batchRes)
	}

	// Admin kicks test02 -> test02 receives session.revoked & subsequent API calls return 401
	code, kickRes := doJSON("POST", "/api/v1/admin/users/"+t2UID+"/kick", adminTok, nil)
	if code != 200 || int(kickRes["kicked_sessions"].(float64)) != 1 {
		t.Fatalf("admin kick failed: %d %v", code, kickRes)
	}
	code, _ = doJSON("GET", "/api/v1/auth/me", t2Tok, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected revoked token to get 401, got %d", code)
	}

	// Admin audit logs recorded actions
	code, logsRes := doJSON("GET", "/api/v1/admin/audit/logs", adminTok, nil)
	if code != 200 || len(logsRes["logs"].([]any)) < 2 {
		t.Fatalf("expected admin audit logs, got %d %v", code, logsRes)
	}

	// 6. Snapshot Persistence Check
	mem.Close()
	reloaded := store.NewMemoryStore()
	if err := reloaded.EnableSnapshot(snapFile); err != nil {
		t.Fatalf("reload snapshot failed: %v", err)
	}
	if _, err := reloaded.GetUserByUsernameOrPhone(ctx, "test01"); err != nil {
		t.Fatalf("expected test01 persisted in snapshot: %v", err)
	}
}

func mustMarshalTest(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
