package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func newV341TestEnv(t *testing.T, webDistDir string) (*Server, *store.MemoryStore, string) {
	t.Helper()
	st := store.NewMemoryStore()
	cfg := config.Config{
		JWTSecret:     "test-secret-v341",
		AdminUsername: "admin",
		AdminPassword: "AdminPassword123!",
		MediaDir:      t.TempDir(),
		WebDistDir:    webDistDir,
	}
	hub := wshub.NewHub(nil)
	srv := NewServer(cfg, st, hub)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    "admin",
		"password": "AdminPassword123!",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", rec.Code, rec.Body.String())
	}
	var loginRes struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &loginRes)
	return srv, st, loginRes.Token
}

func createAndLoginUser(t *testing.T, srv *Server, adminTok, username, phone, nickname string) (models.User, string) {
	t.Helper()
	rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/users", adminTok, map[string]any{
		"username": username,
		"phone":    phone,
		"nickname": nickname,
		"password": "Password123!",
		"role":     models.RoleMember,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user %s failed: %d %s", username, rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    username,
		"password": "Password123!",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s failed: %d %s", username, rec.Code, rec.Body.String())
	}
	var res struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	return res.User, res.Token
}

func TestV341VoiceSearchDirections(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, "")
	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "v_alice", "13800001001", "Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "v_bob", "13800001002", "Bob")
	_ = st.AddFriend(context.Background(), alice.UID, bob.UID, "")

	sendVoice := func(id string) {
		_ = st.SaveMediaFile(context.Background(), &models.MediaFile{FileID: "f_" + id, UploaderUID: alice.UID, Kind: "voice", MimeType: "audio/ogg"})
		rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"message_id":   id,
			"channel_id":   bob.UID,
			"channel_type": 1,
			"payload": map[string]any{
				"type":     models.MsgTypeVoice,
				"file_id":  "f_" + id,
				"duration": 4,
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("sendVoice %s failed: %d %s", id, rec.Code, rec.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Single voice message: direction=around MUST include anchor itself (prevents infinite voice search loop!)
	sendVoice("voice-1")
	rec := doReq(t, srv.Handler(), http.MethodGet,
		"/api/v1/messages/search?channel_id="+bob.UID+"&channel_type=1&media_filter=voice&anchor_id=voice-1&direction=around&limit=20",
		aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search around failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Messages []models.AuditMessage `json:"messages"`
		Total    int                   `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Messages) != 1 || resp.Messages[0].MessageID != "voice-1" {
		t.Fatalf("expected single voice anchor returned on around, got %+v", resp.Messages)
	}

	// Add 2 more voices and verify before / after / around
	sendVoice("voice-2")
	sendVoice("voice-3")

	rec = doReq(t, srv.Handler(), http.MethodGet,
		"/api/v1/messages/search?channel_id="+bob.UID+"&channel_type=1&media_filter=voice&anchor_id=voice-2&direction=after&limit=10",
		aliceTok, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Messages) != 1 || resp.Messages[0].MessageID != "voice-3" {
		t.Fatalf("expected voice-3 after voice-2, got %+v", resp.Messages)
	}

	rec = doReq(t, srv.Handler(), http.MethodGet,
		"/api/v1/messages/search?channel_id="+bob.UID+"&channel_type=1&media_filter=voice&anchor_id=voice-2&direction=before&limit=10",
		aliceTok, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Messages) != 1 || resp.Messages[0].MessageID != "voice-1" {
		t.Fatalf("expected voice-1 before voice-2, got %+v", resp.Messages)
	}

	rec = doReq(t, srv.Handler(), http.MethodGet,
		"/api/v1/messages/search?channel_id="+bob.UID+"&channel_type=1&media_filter=voice&anchor_id=voice-2&direction=around&limit=10",
		aliceTok, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Messages) != 3 {
		t.Fatalf("expected all 3 voices around voice-2, got %d", len(resp.Messages))
	}
}

func TestV341RestrictAddContactAndGroupStrangerDM(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, "")
	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r_alice", "13900002001", "Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r_bob", "13900002002", "BobFriend")
	charlie, _ := createAndLoginUser(t, srv, adminTok, "r_charlie", "13900002003", "CharlieStranger")

	// Alice & Bob are existing friends; Alice & Charlie are NOT friends, only in same group
	_ = st.AddFriend(context.Background(), alice.UID, bob.UID, "")
	_ = st.AddFriend(context.Background(), bob.UID, alice.UID, "")
	rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups", adminTok, map[string]any{
		"name":        "Restricted Group",
		"member_uids": []string{alice.UID, bob.UID, charlie.UID},
	})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create group failed: %d %s", rec.Code, rec.Body.String())
	}
	var grpRes struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &grpRes)

	// 1. Admin turns OFF allow_add_contact & allow_stranger_dm -> Alice CANNOT add or DM Charlie
	disableRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_add_contact": false, "allow_stranger_dm": false},
	})
	if disableRec.Code != http.StatusOK {
		t.Fatalf("admin disable allow_add_contact failed: %d %s", disableRec.Code, disableRec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", aliceTok, map[string]any{
		"target_uid": charlie.UID,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on add contact by member, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Alice searching users CANNOT discover Charlie, CAN still see Bob (friend) & admin
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/search?q=r_charlie", aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search failed: %d", rec.Code)
	}
	var searchRes struct {
		Users []models.User `json:"users"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &searchRes)
	if len(searchRes.Users) != 0 {
		t.Fatalf("expected stranger hidden from search, got %+v", searchRes.Users)
	}

	// 3. Phone lookup for stranger -> 403
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/users/by-phone?phone=13900002003", aliceTok, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on stranger phone lookup, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Group member list masks Charlie's username for Alice, preserves Bob's username
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/groups/"+grpRes.Group.GroupID+"/members?limit=50", aliceTok, nil)
	var memRes struct {
		Members []models.GroupMemberInfo `json:"members"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &memRes)
	for _, m := range memRes.Members {
		if m.UID == charlie.UID && m.Username != "" {
			t.Fatalf("expected stranger username masked in group members, got %q", m.Username)
		}
		if m.UID == bob.UID && m.Username != "r_bob" {
			t.Fatalf("expected friend username intact in group members, got %q", m.Username)
		}
	}

	// 5. Alice CANNOT DM Charlie, CANNOT fetch DM history with Charlie, CANNOT call Charlie
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   charlie.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "hey stranger"},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on stranger DM send, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+charlie.UID+"&channel_type=1", aliceTok, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on stranger DM history, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/signal", aliceTok, map[string]any{
		"target_uid":  charlie.UID,
		"signal_type": "offer",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on stranger call offer, got %d %s", rec.Code, rec.Body.String())
	}

	// 6. Alice CAN DM existing friend Bob AND CAN DM system admin (u_admin)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "hi friend"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected friend DM allowed, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_admin",
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "hi support"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected admin DM allowed, got %d %s", rec.Code, rec.Body.String())
	}

	// 7. System admin bypasses restriction and CAN add Charlie
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", adminTok, map[string]any{
		"target_uid": charlie.UID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected admin add contact bypass, got %d %s", rec.Code, rec.Body.String())
	}

	// 8. Admin turns allow_add_contact=true -> Alice immediately CAN add & DM Charlie
	rec = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_add_contact": true},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin enable allow_add_contact failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/contacts/add", aliceTok, map[string]any{
		"target_uid": charlie.UID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected Alice add contact to succeed once re-enabled, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestV341ProfileAndAvatarRealtimeSync(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, "")
	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "p_alice", "13700003001", "OldAlice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "p_bob", "13700003002", "BobPeer")
	_ = st.AddFriend(context.Background(), alice.UID, bob.UID, "")

	// Register mock WS receiver for Bob and Alice's second device
	bobCh := srv.Hub().RegisterMockOnlineForTest(bob.UID, "sess_bob", nil)
	aliceDev2Ch := srv.Hub().RegisterMockOnlineForTest(alice.UID, "sess_alice2", nil)

	// 1. Set bio & nickname
	rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"nickname": "NewAlice",
		"bio":      "Keep my bio safe",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update profile failed: %d %s", rec.Code, rec.Body.String())
	}

	// Verify WS user.updated delivered to both Bob and Alice device 2
	checkWS := func(ch chan []byte, label string, expectNick string) {
		t.Helper()
		select {
		case raw := <-ch:
			var evt struct {
				Type    string `json:"type"`
				Payload struct {
					User models.User `json:"user"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(raw, &evt); err != nil {
				t.Fatalf("%s invalid ws json: %v", label, err)
			}
			if evt.Type != "user.updated" || evt.Payload.User.Nickname != expectNick {
				t.Fatalf("%s expected user.updated(%s), got type=%s nick=%s", label, expectNick, evt.Type, evt.Payload.User.Nickname)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s timed out waiting for user.updated", label)
		}
	}
	checkWS(bobCh, "bob", "NewAlice")
	checkWS(aliceDev2Ch, "aliceDev2", "NewAlice")

	// 2. Partial PATCH updating ONLY avatar_url MUST NOT wipe bio!
	_ = st.SaveMediaFile(context.Background(), &models.MediaFile{FileID: "new_avatar_999", UploaderUID: alice.UID, Kind: "avatar", MimeType: "image/jpeg"})
	rec = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"avatar_url": "/api/v1/media/new_avatar_999",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("avatar patch failed: %d %s", rec.Code, rec.Body.String())
	}
	var profRes struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &profRes)
	if profRes.User.Bio != "Keep my bio safe" {
		t.Fatalf("expected bio preserved on avatar patch, got %q", profRes.User.Bio)
	}
	if !strings.Contains(profRes.User.AvatarURL, "/api/v1/media/new_avatar_999") {
		t.Fatalf("expected updated avatar_url, got %q", profRes.User.AvatarURL)
	}
	checkWS(bobCh, "bob-avatar", "NewAlice")

	// 3. Explicit empty bio "" clears bio cleanly
	rec = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"bio": "",
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &profRes)
	if profRes.User.Bio != "" {
		t.Fatalf("expected explicit empty bio cleared, got %q", profRes.User.Bio)
	}
}

func TestV341UpdaterCheckAndWsPush(t *testing.T) {
	webDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(webDir, "fdb-version.json"), []byte(`{"version":"3.4.1","changelog":"五合一升级"}`), 0o644)

	srv, _, adminTok := newV341TestEnv(t, webDir)
	alice, _ := createAndLoginUser(t, srv, adminTok, "u_upd", "13600004001", "UpdaterUser")
	wsCh := srv.Hub().RegisterMockOnlineForTest(alice.UID, "sess_upd", nil)

	// 1. Web version check against fdb-version.json
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/updater/check?platform=web&version=3.4.0", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("web updater check failed: %d", rec.Code)
	}
	var webChk struct {
		HasUpdate bool              `json:"has_update"`
		Latest    models.AppRelease `json:"latest"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &webChk)
	if !webChk.HasUpdate || webChk.Latest.VersionName != "3.4.1" {
		t.Fatalf("expected web update 3.4.1 > 3.4.0, got %+v", webChk)
	}

	// Same version -> has_update=false
	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/updater/check?platform=web&version=3.4.1", "", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &webChk)
	if webChk.HasUpdate {
		t.Fatalf("expected has_update=false when already on 3.4.1")
	}

	// 2. Publish Windows release -> broadcasts app.update_available over WebSocket + updater check returns has_update=true
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/releases", adminTok, map[string]any{
		"platform":     "windows",
		"version_name": "3.4.2",
		"version_code": 30402,
		"download_url": "/downloads/FaDianBao-Setup-3.4.2.exe",
		"fallback_url": "https://example.com/FaDianBao-Setup-3.4.2.exe",
		"sha256":       "deadbeef",
		"changelog":    "热更新测试",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create release failed: %d %s", rec.Code, rec.Body.String())
	}

	select {
	case raw := <-wsCh:
		var evt struct {
			Type    string `json:"type"`
			Payload struct {
				Platform string            `json:"platform"`
				Release  models.AppRelease `json:"release"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(raw, &evt)
		if evt.Type != "app.update_available" || evt.Payload.Release.VersionName != "3.4.2" {
			t.Fatalf("expected app.update_available 3.4.2, got %s %+v", evt.Type, evt.Payload)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for app.update_available WS event")
	}

	rec = doReq(t, srv.Handler(), http.MethodGet, "/api/v1/updater/check?platform=windows&version=3.4.1", "", nil)
	var winChk struct {
		HasUpdate bool              `json:"has_update"`
		Latest    models.AppRelease `json:"latest"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &winChk)
	if !winChk.HasUpdate || winChk.Latest.VersionName != "3.4.2" || winChk.Latest.FallbackURL == "" {
		t.Fatalf("expected windows update 3.4.2 with fallback_url, got %+v", winChk)
	}
}
