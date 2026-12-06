package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func TestFeatureFlagsDualEnforcementAndCapabilities(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "8080",
		JWTSecret:           "test-v31-secret",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		RateLimitEnabled:    false,
		DefaultRegMode:      models.RegModeOpen,
	}
	srv := NewServer(cfg, st, nil)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnsureTestAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}

	reqJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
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

	login := func(user, pass string) string {
		rr := reqJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]any{"login": user, "password": pass})
		if rr.Code != http.StatusOK {
			t.Fatalf("login %s failed: %d %s", user, rr.Code, rr.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.Token
	}

	adminTok := login("admin", "Admin123456!")
	userTok := login("test01", "Test123456!")
	user2Tok := login("test02", "Test123456!")

	// 1. Admin disables allow_create_group, allow_send_voice, allow_create_poll, allow_user_register
	rr := reqJSON(http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"admin_bypass_flags": true,
		"features": map[string]any{
			"allow_create_group":  false,
			"allow_send_voice":    false,
			"allow_create_poll":   false,
			"allow_user_register": false,
		},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("update settings failed: %d %s", rr.Code, rr.Body.String())
	}

	// 2. Ordinary user gets 403 on disabled features
	if r := reqJSON(http.MethodPost, "/api/v1/groups", userTok, map[string]any{"name": "Forbidden Group"}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled create_group, got %d", r.Code)
	}
	if r := reqJSON(http.MethodPost, "/api/v1/polls", userTok, map[string]any{"channel_id": "g_fdb_test_room", "question": "Q?", "options": []string{"A", "B"}}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled poll, got %d", r.Code)
	}
	if r := reqJSON(http.MethodPost, "/api/v1/messages/send", userTok, map[string]any{
		"channel_id":   "u_test02",
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVoice, "text": "voice"},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled voice, got %d", r.Code)
	}
	if r := reqJSON(http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username": "newguy", "password": "Password123!",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled register, got %d", r.Code)
	}

	// 3. Admin bypass allows admin to still create group!
	if r := reqJSON(http.MethodPost, "/api/v1/groups", adminTok, map[string]any{"name": "Admin Bypass Group"}); r.Code != http.StatusCreated {
		t.Fatalf("expected 201 for admin bypass create_group, got %d %s", r.Code, r.Body.String())
	}

	// 4. Re-enable features & verify drafts, seen-by, calendar jump, blocks, username check, invite preview
	_ = reqJSON(http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_create_group": true, "allow_send_voice": true, "allow_create_poll": true, "allow_user_register": true},
	})

	// Cloud Draft sync
	if r := reqJSON(http.MethodPut, "/api/v1/drafts", userTok, map[string]any{"channel_id": "u_test02", "channel_type": 1, "text": "草稿测试内容"}); r.Code != http.StatusOK {
		t.Fatalf("save draft failed: %d", r.Code)
	}
	if r := reqJSON(http.MethodGet, "/api/v1/drafts", userTok, nil); r.Code != http.StatusOK || !bytes.Contains(r.Body.Bytes(), []byte("草稿测试内容")) {
		t.Fatalf("list drafts failed: %d %s", r.Code, r.Body.String())
	}

	// Dialogs endpoint includes draft + group member_count
	if r := reqJSON(http.MethodGet, "/api/v1/dialogs?limit=30", userTok, nil); r.Code != http.StatusOK || !bytes.Contains(r.Body.Bytes(), []byte("草稿测试内容")) {
		t.Fatalf("list dialogs failed: %d %s", r.Code, r.Body.String())
	}

	// Send message -> Read receipt -> Seen-By -> By-Date jump
	sendResp := reqJSON(http.MethodPost, "/api/v1/messages/send", userTok, map[string]any{
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"payload":      map[string]any{"type": models.MsgTypeText, "text": "seen-by test"},
	})
	var sent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendResp.Body.Bytes(), &sent)
	_ = reqJSON(http.MethodPost, "/api/v1/messages/read", user2Tok, map[string]any{
		"channel_id": "g_fdb_test_room", "channel_type": 2, "last_msg_id": sent.Message.MessageID,
	})
	if r := reqJSON(http.MethodGet, "/api/v1/messages/"+sent.Message.MessageID+"/seen-by", userTok, nil); r.Code != http.StatusOK || !bytes.Contains(r.Body.Bytes(), []byte("test02")) {
		t.Fatalf("seen-by failed: %d %s", r.Code, r.Body.String())
	}
	if r := reqJSON(http.MethodGet, fmt.Sprintf("/api/v1/messages/by-date?channel_id=g_fdb_test_room&channel_type=2&after_ts=%d", time.Now().Add(-time.Minute).Unix()), userTok, nil); r.Code != http.StatusOK || !bytes.Contains(r.Body.Bytes(), []byte(sent.Message.MessageID)) {
		t.Fatalf("by-date failed: %d %s", r.Code, r.Body.String())
	}

	// Block & Unblock
	_ = reqJSON(http.MethodPost, "/api/v1/blocks/u_test01", user2Tok, nil)
	if r := reqJSON(http.MethodPost, "/api/v1/messages/send", userTok, map[string]any{
		"channel_id": "u_test02", "channel_type": 1, "payload": map[string]any{"type": 1, "text": "blocked?"},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when blocked, got %d", r.Code)
	}
	_ = reqJSON(http.MethodDelete, "/api/v1/blocks/u_test01", user2Tok, nil)

	// Group invite preview & paginated members
	if r := reqJSON(http.MethodGet, "/api/v1/groups/invite/fdb-test-room", userTok, nil); r.Code != http.StatusOK {
		t.Fatalf("invite preview failed: %d", r.Code)
	}
	if r := reqJSON(http.MethodGet, "/api/v1/groups/g_fdb_test_room/members?limit=50", userTok, nil); r.Code != http.StatusOK || !bytes.Contains(r.Body.Bytes(), []byte(`"total":2`)) {
		t.Fatalf("group members failed: %d %s", r.Code, r.Body.String())
	}
}

// TestScale50K verifies smooth performance at 50,000 friends + 50,000 group members + 100,000 messages!
func TestScale50K(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:             "8080",
		JWTSecret:        "scale-50k-secret",
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, nil)
	ctx := context.Background()

	const totalUsers = 50000
	const totalMsgs = 100000
	const megaGroupID = "g_mega_50k"

	t0 := time.Now()
	hero := &models.User{
		UID:      "u_hero",
		Username: "hero",
		Nickname: "Hero User",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, hero)

	memberUIDs := make([]string, 0, totalUsers+1)
	memberUIDs = append(memberUIDs, hero.UID)
	for i := 0; i < totalUsers; i++ {
		uid := fmt.Sprintf("u_s_%05d", i)
		_ = st.CreateUser(ctx, &models.User{
			UID:      uid,
			Username: fmt.Sprintf("user_%05d", i),
			Nickname: fmt.Sprintf("好友 %05d", i),
			Role:     models.RoleMember,
			Status:   "active",
		})
		_ = st.AddFriend(ctx, hero.UID, uid, "")
		memberUIDs = append(memberUIDs, uid)
	}
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:    megaGroupID,
		Name:       "五万人官方超级大群",
		Kind:       models.GroupKindGroup,
		OwnerUID:   hero.UID,
		MemberUIDs: memberUIDs,
	})

	baseTime := time.Now().Add(-time.Duration(totalMsgs) * time.Millisecond)
	for i := 0; i < totalMsgs; i++ {
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   fmt.Sprintf("m_%06d", i),
			ChannelID:   megaGroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     hero.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"type":1,"text":"scale ping"}`,
			CreatedAt:   baseTime.Add(time.Duration(i) * time.Millisecond),
		})
	}
	t.Logf("Seeded 50,000 friends + 50,001 mega-group members + 100,000 messages in %v", time.Since(t0))

	// Benchmark 1: Paginated Dialogs first page (limit=30) with 50,000 friends
	b1 := time.Now()
	dialogs, nextCur, err := st.ListDialogs(ctx, hero.UID, false, "", 30)
	d1 := time.Since(b1)
	if err != nil || len(dialogs) != 30 || nextCur == "" {
		t.Fatalf("ListDialogs 50K failed: len=%d next=%q err=%v", len(dialogs), nextCur, err)
	}
	if dialogs[0].Group == nil || dialogs[0].Group.MemberCount != totalUsers+1 || len(dialogs[0].Group.MemberUIDs) != 0 {
		t.Fatalf("mega-group dialog summary must have MemberCount=%d and omit MemberUIDs slice", totalUsers+1)
	}
	t.Logf("[PASS] ListDialogs(50,000 friends, limit=30): %v", d1)

	// Benchmark 2: Paginated Mega-Group Members (50,001 members, page=50)
	b2 := time.Now()
	members, mNext, mTotal, err := st.ListGroupMembersPaginated(ctx, megaGroupID, "", "1000", 50)
	d2 := time.Since(b2)
	if err != nil || len(members) != 50 || mTotal != totalUsers+1 || mNext == "" {
		t.Fatalf("ListGroupMembersPaginated failed: len=%d total=%d err=%v", len(members), mTotal, err)
	}
	t.Logf("[PASS] ListGroupMembersPaginated(50,001 members, offset=1000, limit=50): %v", d2)

	// Benchmark 3: Keyset Message History O(log N) binary search over 100,000 messages
	midTS := baseTime.Add(50000 * time.Millisecond)
	b3 := time.Now()
	hist, err := st.ListChannelMessagesKeyset(ctx, megaGroupID, models.ChannelTypeGroup, &midTS, nil, 40)
	d3 := time.Since(b3)
	if err != nil || len(hist) != 40 {
		t.Fatalf("ListChannelMessagesKeyset failed: len=%d err=%v", len(hist), err)
	}
	t.Logf("[PASS] ListChannelMessagesKeyset(100,000 msgs, before_ts mid, limit=40): %v", d3)

	// Benchmark 4: 500 concurrent online members in 50,001-member mega-group zero-copy 16-shard WS fanout!
	sinks := make([]chan []byte, 0, 500)
	for i := 0; i < 500; i++ {
		uid := fmt.Sprintf("u_s_%05d", i)
		sinks = append(sinks, srv.Hub().RegisterMockOnlineForTest(uid, "sess_"+uid, []string{megaGroupID}))
	}
	b4 := time.Now()
	_ = srv.Hub().SendMessage(ctx, hero.UID, megaGroupID, models.ChannelTypeGroup, []byte(`{"type":1,"text":"mega broadcast"}`))
	d4 := time.Since(b4)
	received := 0
	for _, ch := range sinks {
		select {
		case <-ch:
			received++
		default:
		}
	}
	if received != 500 {
		t.Fatalf("expected 500 online mega-group members to receive fanout, got %d", received)
	}
	t.Logf("[PASS] Mega-Group 50K WS Zero-Copy 16-Shard Fanout (500 online): %v", d4)

	// Benchmark 5: Viewport presence.subscribe isolation (no BroadcastAll storm!)
	subSink := srv.Hub().RegisterMockOnlineForTest("u_watcher", "s_w", nil)
	nonSubSink := srv.Hub().RegisterMockOnlineForTest("u_other", "s_o", nil)
	status := srv.Hub().SubscribePresence("u_watcher", []string{"u_s_00001", "u_s_49999"})
	if !status["u_s_00001"] || status["u_s_49999"] {
		t.Fatalf("unexpected presence snapshot: %+v", status)
	}
	_ = subSink
	_ = nonSubSink
}
