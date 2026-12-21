package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func TestV34FullOfficialParityP0AndP1(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "0",
		JWTSecret:           "test-v34-secret-key-at-least-32-chars!!",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		DefaultRegMode:      models.RegModeOpen,
		MediaDir:            t.TempDir(),
		MaxUploadMB:         20,
		ClusterID:           "test-v34",
		ICEServersJSON:      `[{"urls":["stun:stun.miwifi.com:3478"]}]`,
	}
	srv := NewServer(cfg, st, nil)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("EnsureTestAccounts: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	reqJSON := func(method, path, tok string, body any) (int, map[string]any) {
		var rBody *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rBody = bytes.NewReader(b)
		} else {
			rBody = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rBody)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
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

	// 1. Health (stealth anonymously, full details with X-Watchdog-Token) & Public Config
	stCode, health := reqJSON("GET", "/api/v1/health", "", nil)
	if stCode != 200 || health["status"] != "ok" || health["version"] != nil {
		t.Fatalf("expected minimal stealth health anonymously, got %d %v", stCode, health)
	}
	wdReq, _ := http.NewRequest("GET", ts.URL+"/api/v1/health", nil)
	wdReq.Header.Set("X-Watchdog-Token", srv.EffectiveWatchdogToken())
	wdResp, err := http.DefaultClient.Do(wdReq)
	if err != nil {
		t.Fatalf("auth health failed: %v", err)
	}
	var authHealth map[string]any
	_ = json.NewDecoder(wdResp.Body).Decode(&authHealth)
	wdResp.Body.Close()
	if wdResp.StatusCode != 200 || authHealth["version"] == "" || authHealth["version"] == nil {
		t.Fatalf("expected detailed health with X-Watchdog-Token, got %d %v", wdResp.StatusCode, authHealth)
	}
	stCode, pub := reqJSON("GET", "/api/v1/config/public", "", nil)
	if stCode != 200 || pub["vapid_public_key"] == "" {
		t.Fatalf("expected vapid_public_key in public config, got %d %v", stCode, pub)
	}

	// Login test01, test02, admin
	_, u1Login := reqJSON("POST", "/api/v1/auth/login", "", map[string]any{"login": "test01", "password": "Test123456!"})
	tok1 := u1Login["token"].(string)
	_, u2Login := reqJSON("POST", "/api/v1/auth/login", "", map[string]any{"login": "test02", "password": "Test123456!"})
	tok2 := u2Login["token"].(string)
	_, admLogin := reqJSON("POST", "/api/v1/auth/login", "", map[string]any{"login": "admin", "password": "Admin123456!"})
	admTok := admLogin["token"].(string)

	// 2. Server-side Full-Text & Shared Media Search
	reqJSON("POST", "/api/v1/messages/send", tok1, map[string]any{
		"channel_id": "g_fdb_test_room", "channel_type": 2, "msg_type": 1,
		"payload": map[string]any{"type": 1, "text": "季度财务报表链接 https://example.com/q4"},
	})
	u1User, _ := st.GetUserByUsername(ctx, "test01")
	seedU1UID := "u_test01"
	if u1User != nil {
		seedU1UID = u1User.UID
	}
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f1", UploaderUID: seedU1UID, Kind: "image", MimeType: "image/jpeg"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "wp1", UploaderUID: seedU1UID, Kind: "wallpaper", MimeType: "image/jpeg"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "cp1", UploaderUID: seedU1UID, Kind: "avatar", MimeType: "image/jpeg"})
	reqJSON("POST", "/api/v1/messages/send", tok1, map[string]any{
		"channel_id": "g_fdb_test_room", "channel_type": 2, "msg_type": 2,
		"payload": map[string]any{"type": 2, "caption": "架构图照片", "media_url": "/api/v1/media/f1"},
	})
	stCode, searchRes := reqJSON("GET", "/api/v1/messages/search?channel_id=g_fdb_test_room&channel_type=2&q=%E8%B4%A2%E5%8A%A1", tok1, nil)
	if stCode != 200 || int(searchRes["total_count"].(float64)) != 1 {
		t.Fatalf("text search failed: %d %v", stCode, searchRes)
	}
	stCode, linkRes := reqJSON("GET", "/api/v1/messages/search?channel_id=g_fdb_test_room&channel_type=2&media_filter=link", tok1, nil)
	if stCode != 200 || int(linkRes["total_count"].(float64)) != 1 {
		t.Fatalf("link filter search failed: %d %v", stCode, linkRes)
	}
	stCode, mediaRes := reqJSON("GET", "/api/v1/messages/search?channel_id=g_fdb_test_room&channel_type=2&media_filter=media", tok1, nil)
	if stCode != 200 || int(mediaRes["total_count"].(float64)) != 1 {
		t.Fatalf("media filter search failed: %d %v", stCode, mediaRes)
	}
	stCode, globalRes := reqJSON("GET", "/api/v1/messages/search?q=%E6%9E%B6%E6%9E%84%E5%9B%BE", tok2, nil)
	if stCode != 200 || int(globalRes["total_count"].(float64)) != 1 {
		t.Fatalf("global search failed: %d %v", stCode, globalRes)
	}

	// 3. Privacy, Global Privacy, Notifications, Default TTL, Default Reaction, Birthday, Wallpapers, Contact Photo
	stCode, _ = reqJSON("PUT", "/api/v1/account/privacy", tok1, map[string]any{
		"key": "phoneNumber", "visibility": "contacts", "block_user_ids": []string{"u_test02"},
	})
	if stCode != 200 {
		t.Fatalf("set privacy failed: %d", stCode)
	}
	_, privRes := reqJSON("GET", "/api/v1/account/privacy", tok1, nil)
	rules := privRes["rules"].(map[string]any)
	phoneRule := rules["phoneNumber"].(map[string]any)
	if phoneRule["visibility"] != "contacts" {
		t.Fatalf("privacy not persisted: %v", phoneRule)
	}
	reqJSON("PATCH", "/api/v1/account/global-privacy", tok1, map[string]any{"should_archive_and_mute_new_non_contact": true})
	_, gpRes := reqJSON("GET", "/api/v1/account/global-privacy", tok1, nil)
	if gpRes["global_privacy"].(map[string]any)["should_archive_and_mute_new_non_contact"] != true {
		t.Fatalf("global privacy not persisted: %v", gpRes)
	}
	reqJSON("PATCH", "/api/v1/account/notifications", tok1, map[string]any{"scope": "group", "silent": true})
	_, notifRes := reqJSON("GET", "/api/v1/account/notifications", tok1, nil)
	if notifRes["notifications"].(map[string]any)["group"].(map[string]any)["silent"] != true {
		t.Fatalf("notification settings not persisted: %v", notifRes)
	}
	reqJSON("PUT", "/api/v1/account/default-ttl", tok1, map[string]any{"period": 86400})
	_, ttlRes := reqJSON("GET", "/api/v1/account/default-ttl", tok1, nil)
	if int(ttlRes["period"].(float64)) != 86400 {
		t.Fatalf("default ttl mismatch: %v", ttlRes)
	}
	reqJSON("PUT", "/api/v1/account/default-reaction", tok1, map[string]any{"emoji": "🔥"})
	_, drRes := reqJSON("GET", "/api/v1/account/default-reaction", tok1, nil)
	if drRes["emoji"] != "🔥" {
		t.Fatalf("default reaction mismatch: %v", drRes)
	}
	stCode, _ = reqJSON("POST", "/api/v1/account/wallpapers", tok1, map[string]any{"url": "/api/v1/media/wp1"})
	if stCode != 201 {
		t.Fatalf("add wallpaper failed: %d", stCode)
	}
	stCode, _ = reqJSON("POST", "/api/v1/contacts/u_test02/photo", tok1, map[string]any{"photo_url": "/api/v1/media/cp1"})
	if stCode != 200 {
		t.Fatalf("set contact photo failed: %d", stCode)
	}

	// 4. Account Password Change (verifies current password, NO 2nd login gate!)
	stCode, _ = reqJSON("POST", "/api/v1/account/password", tok1, map[string]any{"current_password": "WrongPassword", "new_password": "NewPassword99!"})
	if stCode != 401 {
		t.Fatalf("expected 401 on wrong current password, got %d", stCode)
	}
	stCode, _ = reqJSON("POST", "/api/v1/account/password", tok1, map[string]any{"current_password": "Test123456!", "new_password": "NewPassword99!"})
	if stCode != 200 {
		t.Fatalf("password change failed: %d", stCode)
	}
	stCode, _ = reqJSON("POST", "/api/v1/auth/login", "", map[string]any{"login": "test01", "password": "NewPassword99!"})
	if stCode != 200 {
		t.Fatalf("direct login with new password failed: %d", stCode)
	}
	// Change back
	reqJSON("POST", "/api/v1/account/password", tok1, map[string]any{"current_password": "NewPassword99!", "new_password": "Test123456!"})

	// 5. Group Public @Username, V34 Settings, Reaction Details & Saved Tags
	stCode, chk := reqJSON("GET", "/api/v1/groups/check-username?username=fdb_official_chat", tok1, nil)
	if stCode != 200 || chk["available"] != true {
		t.Fatalf("check group username failed: %d %v", stCode, chk)
	}
	stCode, _ = reqJSON("PATCH", "/api/v1/groups/g_fdb_test_room/username", admTok, map[string]any{"username": "fdb_official_chat"})
	if stCode != 200 {
		t.Fatalf("set group username failed: %d", stCode)
	}
	stCode, resolved := reqJSON("GET", "/api/v1/groups/resolve/fdb_official_chat", tok2, nil)
	if stCode != 200 || resolved["group"].(map[string]any)["group_id"] != "g_fdb_test_room" {
		t.Fatalf("resolve group username failed: %d %v", stCode, resolved)
	}
	stCode, gSet := reqJSON("PATCH", "/api/v1/groups/g_fdb_test_room/v34-settings", admTok, map[string]any{
		"pre_history_hidden": true,
		"join_to_send":       true,
	})
	if stCode != 200 || gSet["group"].(map[string]any)["pre_history_hidden"] != true {
		t.Fatalf("v34 group settings failed: %d %v", stCode, gSet)
	}
	reqJSON("PUT", "/api/v1/saved/tags", tok1, map[string]any{"emoji": "⭐", "title": "重要合同"})
	_, tagRes := reqJSON("GET", "/api/v1/saved/tags", tok1, nil)
	if len(tagRes["tags"].([]any)) != 1 {
		t.Fatalf("saved reaction tags failed: %v", tagRes)
	}

	// 6. Collaborative Todo Lists
	stCode, todoRes := reqJSON("POST", "/api/v1/todos", tok1, map[string]any{
		"channel_id": "g_fdb_test_room", "channel_type": 2,
		"title": "发版检查清单", "items": []string{"压测通过", "安全扫描"},
	})
	if stCode != 201 {
		t.Fatalf("create todo failed: %d %v", stCode, todoRes)
	}
	todoMsgID := todoRes["message_id"].(string)
	stCode, toggleRes := reqJSON("POST", "/api/v1/todos/"+todoMsgID+"/toggle", tok2, map[string]any{"item_id": 1, "completed": true})
	if stCode != 200 {
		t.Fatalf("toggle todo failed: %d %v", stCode, toggleRes)
	}
	items := toggleRes["todo"].(map[string]any)["items"].([]any)
	if items[0].(map[string]any)["completed_by"] != "u_test02" {
		t.Fatalf("expected item 1 completed by u_test02, got %v", items[0])
	}

	// 7. Shareable Chat Folder Invites
	stCode, invRes := reqJSON("POST", "/api/v1/chatlists/invites", tok1, map[string]any{
		"title": "核心研发群组包", "group_ids": []string{"g_fdb_test_room"},
	})
	if stCode != 201 {
		t.Fatalf("create chatlist invite failed: %d %v", stCode, invRes)
	}
	slug := invRes["invite"].(map[string]any)["slug"].(string)
	stCode, joinInv := reqJSON("POST", "/api/v1/chatlists/invites/"+slug+"/join", tok2, nil)
	if stCode != 200 || len(joinInv["joined_groups"].([]any)) != 1 {
		t.Fatalf("join chatlist invite failed: %d %v", stCode, joinInv)
	}

	// 8. 24h Dynamic Stories (Create -> Feed -> View -> React -> Viewers -> Delete)
	u1UID := u1Login["user"].(map[string]any)["uid"].(string)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "story1", UploaderUID: u1UID, Kind: "image", MimeType: "image/jpeg", SizeBytes: 100,
	})
	stCode, storyRes := reqJSON("POST", "/api/v1/stories", tok1, map[string]any{
		"media_url": "/api/v1/media/story1", "media_type": "photo", "caption": "发电报 v3.4 动态首发",
	})
	if stCode != 201 {
		t.Fatalf("create story failed: %d %v", stCode, storyRes)
	}
	storyID := storyRes["story"].(map[string]any)["story_id"].(string)
	stCode, feedRes := reqJSON("GET", "/api/v1/stories/feed", tok2, nil)
	if stCode != 200 || len(feedRes["stories"].([]any)) != 1 {
		t.Fatalf("stories feed failed: %d %v", stCode, feedRes)
	}
	reqJSON("POST", "/api/v1/stories/"+storyID+"/view", tok2, nil)
	reqJSON("POST", "/api/v1/stories/"+storyID+"/react", tok2, map[string]any{"reaction": "❤️"})
	stCode, viewersRes := reqJSON("GET", "/api/v1/stories/"+storyID+"/viewers", tok1, nil)
	if stCode != 200 || int(viewersRes["count"].(float64)) != 1 {
		t.Fatalf("story viewers failed: %d %v", stCode, viewersRes)
	}

	// 9. Multi-Person Group Call (default hidden in v4.2 -> enable via admin -> Start -> Join -> Signal -> Discard)
	reqJSON("PATCH", "/api/v1/admin/settings", admTok, map[string]any{
		"features": map[string]any{"allow_group_call": true, "allow_video_call": true},
	})
	stCode, callRes := reqJSON("POST", "/api/v1/groups/g_fdb_test_room/call", tok1, map[string]any{"title": "全员语音例会", "is_video": true})
	if stCode != 200 {
		t.Fatalf("start group call failed: %d %v", stCode, callRes)
	}
	callID := callRes["call"].(map[string]any)["call_id"].(string)
	stCode, joinedCall := reqJSON("POST", "/api/v1/calls/group/"+callID+"/join", tok2, map[string]any{"is_muted": false})
	if stCode != 200 || int(joinedCall["call"].(map[string]any)["participant_count"].(float64)) != 2 {
		t.Fatalf("join group call failed: %d %v", stCode, joinedCall)
	}
	stCode, _ = reqJSON("POST", "/api/v1/calls/group/"+callID+"/signal", tok2, map[string]any{
		"to_uid": "u_test01", "signal_type": "offer", "payload": map[string]any{"sdp": "v=0"},
	})
	if stCode != 200 {
		t.Fatalf("group call signal failed: %d", stCode)
	}
	stCode, _ = reqJSON("DELETE", "/api/v1/calls/group/"+callID, tok1, nil)
	if stCode != 200 {
		t.Fatalf("discard group call failed: %d", stCode)
	}

	// 10. Channel Statistics & Web Push Subscription
	stCode, statsRes := reqJSON("GET", "/api/v1/groups/g_fdb_test_room/statistics", admTok, nil)
	if stCode != 200 || int(statsRes["statistics"].(map[string]any)["total_messages"].(float64)) < 2 {
		t.Fatalf("channel statistics failed: %d %v", stCode, statsRes)
	}
	stCode, _ = reqJSON("POST", "/api/v1/push/subscribe", tok1, map[string]any{
		"endpoint": "https://push.example.com/sub/1", "p256dh": "abc", "auth_secret": "xyz",
	})
	if stCode != 200 {
		t.Fatalf("web push subscribe failed: %d", stCode)
	}

	// 11. 37-Flag Admin Hard 403 Enforcement check (allow_stories=false blocks test01!)
	reqJSON("PATCH", "/api/v1/admin/settings", admTok, map[string]any{
		"features": map[string]any{"allow_stories": false, "allow_group_call": false, "allow_todo_lists": false},
	})
	stStory403, _ := reqJSON("POST", "/api/v1/stories", tok1, map[string]any{"media_url": "/api/v1/media/blocked"})
	stCall403, _ := reqJSON("POST", "/api/v1/groups/g_fdb_test_room/call", tok1, map[string]any{"title": "Blocked"})
	stTodo403, _ := reqJSON("POST", "/api/v1/todos", tok1, map[string]any{"channel_id": "g_fdb_test_room", "channel_type": 2, "title": "B", "items": []string{"1"}})
	if stStory403 != 403 || stCall403 != 403 || stTodo403 != 403 {
		t.Fatalf("expected 403 on disabled v3.4 features, got story=%d call=%d todo=%d", stStory403, stCall403, stTodo403)
	}
}
