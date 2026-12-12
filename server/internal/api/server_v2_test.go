package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func TestV2FeaturesEndToEnd(t *testing.T) {
	cfg := config.Config{
		Port:          "8080",
		PublicWSURL:   "ws://127.0.0.1:5200",
		PublicAPIURL:  "http://127.0.0.1:8080",
		JWTSecret:     "test-v2-secret",
		AdminUsername: "admin",
		AdminPassword: "AdminPassword123",
		MediaDir:      t.TempDir(),
		MaxUploadMB:   10,
	}
	st := store.NewMemoryStore()
	wk := newFakeMessenger()
	srv := NewServer(cfg, st, wk)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	rec := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login": "admin", "password": "AdminPassword123",
	})
	var adm struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adm)

	// Create group
	rec = doReq(t, h, http.MethodPost, "/api/v1/groups", adm.Token, map[string]any{
		"name": "发电报 v2 核心群",
	})
	var grpResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &grpResp)
	gid := grpResp.Group.GroupID
	_ = st.SaveAuditMessage(context.Background(), &models.AuditMessage{
		MessageID:   "msg-pin-1",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     adm.User.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"重要群公告：周五升级 v2.0"}`,
		CreatedAt:   time.Now(),
	})

	// 1. Pin & Get & Unpin message
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/pin", adm.Token, map[string]any{
		"channel_id":   gid,
		"channel_type": 2,
		"message_id":   "msg-pin-1",
		"preview_text": "重要群公告：周五升级 v2.0",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("pin failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/messages/pin?channel_id="+gid+"&channel_type=2", adm.Token, nil)
	if !strings.Contains(rec.Body.String(), "重要群公告") {
		t.Fatalf("expected pinned preview, got: %s", rec.Body.String())
	}
	rec = doReq(t, h, http.MethodDelete, "/api/v1/messages/pin?channel_id="+gid+"&channel_type=2", adm.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unpin failed: %d", rec.Code)
	}

	// 2. Toggle Reaction (add -> remove)
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/react", adm.Token, map[string]any{
		"message_id": "msg-pin-1", "channel_id": gid, "channel_type": 2, "emoji": "🔥",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "u_admin") {
		t.Fatalf("react add failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/react", adm.Token, map[string]any{
		"message_id": "msg-pin-1", "channel_id": gid, "channel_type": 2, "emoji": "🔥",
	})
	if strings.Contains(rec.Body.String(), "u_admin") {
		t.Fatalf("expected reaction toggled off, got: %s", rec.Body.String())
	}

	// 3. Merged Forward Card & Hide-Sender Forward
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/forward", adm.Token, map[string]any{
		"targets":      []map[string]any{{"channel_id": gid, "channel_type": 2}},
		"source_title": "项目讨论",
		"hide_sender":  true,
		"merge_card":   true,
		"messages": []map[string]any{
			{"from_name": "林默", "text": "第一条结论", "msg_type": 1},
			{"from_name": "陈安", "text": "第二条确认", "msg_type": 1},
		},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "forwarded_ids") {
		t.Fatalf("merged forward failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Group Poll (Create -> Vote -> Close)
	rec = doReq(t, h, http.MethodPost, "/api/v1/polls", adm.Token, map[string]any{
		"channel_id":     gid,
		"channel_type":   2,
		"question":       "下周例会改到哪天？",
		"options":        []string{"周二上午", "周三下午", "周五全天"},
		"allow_multiple": true,
		"is_anonymous":   false,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create poll failed: %d %s", rec.Code, rec.Body.String())
	}
	var pollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pollResp)
	pid := pollResp.Poll.PollID

	rec = doReq(t, h, http.MethodPost, "/api/v1/polls/"+pid+"/vote", adm.Token, map[string]any{
		"option_indices": []int{0, 2},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total_voters":1`) {
		t.Fatalf("vote poll failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodPost, "/api/v1/polls/"+pid+"/close", adm.Token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"is_closed":true`) {
		t.Fatalf("close poll failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Server-side Scheduled Message (past due -> DispatchDueScheduled delivers it!)
	pastDue := time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339)
	rec = doReq(t, h, http.MethodPost, "/api/v1/scheduled", adm.Token, map[string]any{
		"channel_id":   gid,
		"channel_type": 2,
		"send_at":      pastDue,
		"payload":      map[string]any{"type": 1, "text": "关机也能准时送达的定时消息"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create scheduled failed: %d %s", rec.Code, rec.Body.String())
	}
	dispatched := srv.DispatchDueScheduled(context.Background())
	if dispatched != 1 {
		t.Fatalf("expected 1 scheduled message dispatched, got %d", dispatched)
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+gid+"&channel_type=2", adm.Token, nil)
	if !strings.Contains(rec.Body.String(), "关机也能准时送达的定时消息") {
		t.Fatalf("expected scheduled message in channel history, got: %s", rec.Body.String())
	}

	// 6. Channel Mute & Archive Preferences
	rec = doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", adm.Token, map[string]any{
		"channel_id": gid, "channel_type": 2, "is_muted": true, "is_archived": true, "is_pinned": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert prefs failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/channels/prefs", adm.Token, nil)
	if !strings.Contains(rec.Body.String(), `"is_archived":true`) {
		t.Fatalf("expected archived pref returned, got: %s", rec.Body.String())
	}
}
