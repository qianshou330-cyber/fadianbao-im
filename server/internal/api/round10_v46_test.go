package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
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

func newRound10TestAPI(t *testing.T) (*Server, *store.MemoryStore, string, string, string) {
	t.Helper()
	st := store.NewMemoryStore()
	cfg := config.Config{
		JWTSecret:        "round10-super-secret-signing-key-32b",
		AdminUsername:    "admin",
		AdminPassword:    "AdminPass123!",
		MediaDir:         t.TempDir(),
		MaxUploadMB:      500,
		PublicAPIURL:     "https://api.example.invalid",
		SeedTestAccounts: true,
	}
	srv := NewServer(cfg, st, nil)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("EnsureTestAccounts: %v", err)
	}

	login := func(username, password string) (string, string) {
		body, _ := json.Marshal(map[string]any{"username": username, "password": password})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("login %s failed: %d %s", username, w.Code, w.Body.String())
		}
		var resp struct {
			Token string `json:"token"`
			User  struct {
				UID string `json:"uid"`
			} `json:"user"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode login %s: %v", username, err)
		}
		return resp.Token, resp.User.UID
	}

	adminTok, _ := login("admin", "AdminPass123!")
	u1Tok, u1UID := login("test01", "Test123456!")
	return srv, st, adminTok, u1Tok, u1UID
}

func doJSONReq(t *testing.T, h http.Handler, method, path, token string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body *bytes.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(raw)
	} else {
		body = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestRound10AntiRecallHideMemberRevokeDefaultAndModes(t *testing.T) {
	srv, st, adminTok, u1Tok, u1UID := newRound10TestAPI(t)
	ctx := context.Background()
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	if u2 == nil {
		t.Fatal("missing test02")
	}
	// Make test01 and test02 friends
	_ = st.AddFriend(ctx, u1UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1UID, "")

	// 1. Public config MUST default to anti_recall_mode = "hide_member_revoke"
	wCfg := doJSONReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	if wCfg.Code != http.StatusOK {
		t.Fatalf("public config status=%d", wCfg.Code)
	}
	var pubCfg map[string]any
	_ = json.Unmarshal(wCfg.Body.Bytes(), &pubCfg)
	if pubCfg["anti_recall_mode"] != models.AntiRecallModeHideMemberRevoke {
		t.Fatalf("expected default anti_recall_mode=%q, got %v", models.AntiRecallModeHideMemberRevoke, pubCfg["anti_recall_mode"])
	}

	// 2. Send DM from test01 -> test02 and check persistent tg_msg_id is returned!
	wSend := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   u2.UID,
		"channel_type": models.ChannelTypePerson,
		"payload": map[string]any{
			"type": models.MsgTypeText,
			"text": "hello round 10",
		},
	})
	if wSend.Code != http.StatusOK {
		t.Fatalf("send DM failed: %d %s", wSend.Code, wSend.Body.String())
	}
	var sendResp struct {
		Message struct {
			MessageID string `json:"message_id"`
			TGMsgID   int64  `json:"tg_msg_id"`
		} `json:"message"`
		TGMsgID int64 `json:"tg_msg_id"`
	}
	_ = json.Unmarshal(wSend.Body.Bytes(), &sendResp)
	msgID := sendResp.Message.MessageID
	if msgID == "" || sendResp.TGMsgID <= 0 || sendResp.Message.TGMsgID <= 0 {
		t.Fatalf("expected non-empty message_id and positive tg_msg_id, got %+v", sendResp)
	}

	// 3. In default hide_member_revoke mode: member global revoke=true in DM MUST be 403!
	wRevoke := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", u1Tok, map[string]any{"message_id": msgID, "revoke": true})
	if wRevoke.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member global revoke in hide_member_revoke mode, got %d %s", wRevoke.Code, wRevoke.Body.String())
	}

	// 4. Member DM local delete (revoke=false) MUST succeed (200)!
	wLocal := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", u1Tok, map[string]any{"message_id": msgID, "revoke": false})
	if wLocal.Code != http.StatusOK {
		t.Fatalf("expected 200 for member DM local delete, got %d %s", wLocal.Code, wLocal.Body.String())
	}

	// 5. Group message in hide_member_revoke mode:
	//    - member revoke=true MUST be 403 Forbidden;
	//    - v4.6.4: member revoke=false performs local hide (deleted_local) without globally recalling for other members;
	//    - admin revoke=true MUST succeed!
	grp := &models.Group{
		GroupID:    "g_r10_recall",
		Name:       "R10 Group",
		OwnerUID:   "u_admin",
		MemberUIDs: []string{"u_admin", u1UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	wGrpSend := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type": models.MsgTypeText,
			"text": "group msg",
		},
	})
	if wGrpSend.Code != http.StatusOK {
		t.Fatalf("send group msg failed: %d %s", wGrpSend.Code, wGrpSend.Body.String())
	}
	var grpResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(wGrpSend.Body.Bytes(), &grpResp)
	grpMsgID := grpResp.Message.MessageID

	wGrpMemRevoke := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", u1Tok, map[string]any{"message_id": grpMsgID, "revoke": true})
	if wGrpMemRevoke.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member group revoke=true in hide_member_revoke mode, got %d %s", wGrpMemRevoke.Code, wGrpMemRevoke.Body.String())
	}
	wGrpMemLocal := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", u1Tok, map[string]any{"message_id": grpMsgID, "revoke": false})
	if wGrpMemLocal.Code != http.StatusOK || !strings.Contains(wGrpMemLocal.Body.String(), `"deleted_local"`) {
		t.Fatalf("expected 200 deleted_local for member group revoke=false, got %d %s", wGrpMemLocal.Code, wGrpMemLocal.Body.String())
	}
	if checkMsg, _ := st.GetAuditMessage(ctx, grpMsgID); checkMsg == nil || checkMsg.IsRecalled {
		t.Fatalf("expected group revoke=false to stay un-recalled globally")
	}
	wGrpAdminDel := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", adminTok, map[string]any{"message_id": grpMsgID, "revoke": true})
	if wGrpAdminDel.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin group delete, got %d %s", wGrpAdminDel.Code, wGrpAdminDel.Body.String())
	}

	// 6. Switch to keep_with_notice mode -> member recall succeeds and retains audit!
	wPatch := doJSONReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"anti_recall_mode": models.AntiRecallModeKeepWithNotice,
	})
	if wPatch.Code != http.StatusOK {
		t.Fatalf("patch settings failed: %d %s", wPatch.Code, wPatch.Body.String())
	}
	wSend2 := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type": models.MsgTypeText,
			"text": "recallable in keep_with_notice",
		},
	})
	var send2Resp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(wSend2.Body.Bytes(), &send2Resp)
	msg2ID := send2Resp.Message.MessageID
	wKeepRecall := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/recall", u1Tok, map[string]any{"message_id": msg2ID, "revoke": true})
	if wKeepRecall.Code != http.StatusOK {
		t.Fatalf("expected 200 in keep_with_notice mode, got %d %s", wKeepRecall.Code, wKeepRecall.Body.String())
	}
}

func TestRound10OriginalFileFidelityNeverTranscodesKindFile(t *testing.T) {
	srv, st, _, u1Tok, _ := newRound10TestAPI(t)

	// Upload raw GIF bytes with kind="file" -> MUST preserve exact byte-for-byte original (never convert to MP4)!
	origBytes := append([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"), []byte("RAW_EXACT_TRAILER_12345")...)
	origSum := sha256.Sum256(origBytes)
	origSHA := hex.EncodeToString(origSum[:])

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", "file")
	fw, err := mw.CreateFormFile("file", "original_animation.gif")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(origBytes)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+u1Tok)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("upload kind=file failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		File models.MediaFile `json:"file"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode upload resp: %v", err)
	}
	if resp.File.SHA256 != origSHA || resp.File.SizeBytes != int64(len(origBytes)) {
		t.Fatalf("kind=file was mutated! want sha=%s size=%d, got sha=%s size=%d", origSHA, len(origBytes), resp.File.SHA256, resp.File.SizeBytes)
	}
	mf, err := st.GetMediaFile(context.Background(), resp.File.FileID)
	if err != nil || mf == nil {
		t.Fatalf("GetMediaFile: %v", err)
	}
	diskBytes, err := os.ReadFile(filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(mf.StorageKey)))
	if err != nil {
		t.Fatalf("read disk file: %v", err)
	}
	if !bytes.Equal(diskBytes, origBytes) {
		t.Fatalf("disk bytes differ from uploaded original file!")
	}
}

func TestRound10MultiDeviceConfirmedImmunityAndMultiTabWSBridge(t *testing.T) {
	srv, st, _, _, u1UID := newRound10TestAPI(t)
	ctx := context.Background()

	// 1. Create a confirmed session, then 60 unconfirmed sessions -> confirmed session MUST NEVER be evicted!
	now := time.Now()
	confirmed := &models.UserSession{
		SessionID:    "sess_confirmed_vip",
		UID:          u1UID,
		DeviceName:   "MacBook Pro",
		ConfirmedAt:  &now,
		Unconfirmed:  false,
		LastActiveAt: now.Add(-48 * time.Hour),
		CreatedAt:    now.Add(-48 * time.Hour),
	}
	if err := st.CreateSession(ctx, confirmed); err != nil {
		t.Fatalf("CreateSession confirmed: %v", err)
	}
	for i := 0; i < 60; i++ {
		_ = st.CreateSession(ctx, &models.UserSession{
			SessionID:    fmt.Sprintf("sess_unconf_%02d", i),
			UID:          u1UID,
			DeviceName:   "Unconfirmed Device",
			Unconfirmed:  true,
			LastActiveAt: now.Add(time.Duration(i) * time.Second),
			CreatedAt:    now.Add(time.Duration(i) * time.Second),
		})
	}
	revoked, err := st.IsSessionRevoked(ctx, confirmed.SessionID)
	if err != nil || revoked {
		t.Fatalf("confirmed session must NEVER be evicted! revoked=%v err=%v", revoked, err)
	}

	// 2. Hub PushToOtherSessions MUST bridge to eventListeners (native clients receive Web new-login banners!)
	bridgedCh := make(chan wshub.Event, 4)
	srv.Hub().AddEventListener(func(_ []string, ev wshub.Event) {
		bridgedCh <- ev
	})
	srv.Hub().PushToOtherSessions(u1UID, "sess_web_new", wshub.Event{
		Type:      "session.new_authorization",
		ChannelID: u1UID,
		Payload:   json.RawMessage(`{"session_id":"sess_web_new","device_name":"Chrome Web"}`),
		Timestamp: time.Now().UnixMilli(),
	})
	select {
	case ev := <-bridgedCh:
		if ev.Type != "session.new_authorization" {
			t.Fatalf("expected session.new_authorization, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for PushToOtherSessions to bridge event to listeners")
	}

	// 3. Call bridge: BuildCallConnections splits STUN & TURN, ReceivedCall guards active state!
	srv.cfg.TURNHost = "turn.example.invalid"
	srv.cfg.TURNPort = 3478
	srv.cfg.TURNSecret = "secret123"
	conns := srv.BuildCallConnections(u1UID)
	var stunCnt, turnCnt int
	for _, c := range conns {
		if c.Stun && c.Turn {
			t.Fatalf("STUN and TURN must be split into separate entries, got %+v", c)
		}
		if c.Stun {
			stunCnt++
		}
		if c.Turn {
			turnCnt++
		}
	}
	if stunCnt == 0 || turnCnt == 0 {
		t.Fatalf("expected both split STUN (%d) and TURN (%d) entries", stunCnt, turnCnt)
	}

	fb := srv.activeCallBridge()
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	callDTO, err := fb.RequestCall(ctx, "u_admin", models.RoleAdmin, u2.UID, []byte("hash"), false)
	if err != nil {
		t.Fatalf("RequestCall: %v", err)
	}
	if _, err := fb.AcceptCall(ctx, u2.UID, callDTO.CallID, []byte("gb")); err != nil {
		t.Fatalf("AcceptCall: %v", err)
	}
	if _, err := fb.ConfirmCall(ctx, "u_admin", callDTO.CallID, []byte("ga"), 12345); err != nil {
		t.Fatalf("ConfirmCall: %v", err)
	}
	// Late ReceivedCall after active MUST NOT regress state to ringing!
	if err := fb.ReceivedCall(ctx, u2.UID, callDTO.CallID); err != nil {
		t.Fatalf("ReceivedCall: %v", err)
	}
	srv.fallbackCallBridge.mu.Lock()
	gotState := srv.fallbackCallBridge.calls[callDTO.CallID].dto.State
	srv.fallbackCallBridge.mu.Unlock()
	if gotState != "active" {
		t.Fatalf("expected call to remain 'active' after late ReceivedCall, got state=%q", gotState)
	}
}

func TestRound10ForumModeRESTTopicFilterAndFlagGuard(t *testing.T) {
	srv, st, adminTok, u1Tok, u1UID := newRound10TestAPI(t)
	ctx := context.Background()
	grp := &models.Group{
		GroupID:    "g_r10_forum",
		Name:       "R10 Forum",
		OwnerUID:   u1UID,
		MemberUIDs: []string{u1UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)

	// 1. Disable allow_forum_topics -> member switching group kind to "forum" MUST get 403!
	wOff := doJSONReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_forum_topics": false},
	})
	if wOff.Code != http.StatusOK {
		t.Fatalf("disable forum flag: %d %s", wOff.Code, wOff.Body.String())
	}
	wDenied := doJSONReq(t, srv.Handler(), http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", u1Tok, map[string]any{
		"kind": models.GroupKindForum,
	})
	if wDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_forum_topics=false, got %d %s", wDenied.Code, wDenied.Body.String())
	}

	// Re-enable allow_forum_topics -> succeeds
	_ = doJSONReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_forum_topics": true},
	})
	wAllowed := doJSONReq(t, srv.Handler(), http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", u1Tok, map[string]any{
		"kind": models.GroupKindForum,
	})
	if wAllowed.Code != http.StatusOK {
		t.Fatalf("expected 200 when allow_forum_topics=true, got %d %s", wAllowed.Code, wAllowed.Body.String())
	}

	// 2. Save untagged legacy message + t_sub1 message + top_sub1 alias message
	baseT := time.Now().Add(-5 * time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_legacy", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1UID, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"legacy untagged"}`, CreatedAt: baseT,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_sub_web", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1UID, MsgType: models.MsgTypeText, TopicID: "t_sub1", PayloadJSON: `{"text":"web sub"}`, CreatedAt: baseT.Add(time.Second),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_sub_native", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1UID, MsgType: models.MsgTypeText, TopicID: "top_sub1", PayloadJSON: `{"text":"native sub"}`, CreatedAt: baseT.Add(2 * time.Second),
	})

	// Subtopic query MUST include BOTH t_sub1 & top_sub1, and MUST EXCLUDE m_legacy!
	wSub := doJSONReq(t, srv.Handler(), http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&topic_id=t_sub1", grp.GroupID), u1Tok, nil)
	if wSub.Code != http.StatusOK {
		t.Fatalf("subtopic history: %d %s", wSub.Code, wSub.Body.String())
	}
	var subResp struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(wSub.Body.Bytes(), &subResp)
	if len(subResp.Messages) != 2 {
		t.Fatalf("expected 2 messages in t_sub1 (web+native aliases, excluding legacy), got %d: %+v", len(subResp.Messages), subResp.Messages)
	}

	// General topic query MUST include m_legacy!
	wGen := doJSONReq(t, srv.Handler(), http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&topic_id=t_general", grp.GroupID), u1Tok, nil)
	var genResp struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(wGen.Body.Bytes(), &genResp)
	if len(genResp.Messages) != 1 || genResp.Messages[0].MessageID != "m_legacy" {
		t.Fatalf("expected general topic to include m_legacy, got %+v", genResp.Messages)
	}
}

func startMockUDPSTUNServer(t *testing.T) (string, int, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 512)
		for {
			_ = pc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				select {
				case <-done:
					return
				default:
					continue
				}
			}
			if n >= 20 && binary.BigEndian.Uint16(buf[0:2]) == stunBindingRequest && binary.BigEndian.Uint32(buf[4:8]) == stunMagicCookie {
				resp := make([]byte, 20)
				binary.BigEndian.PutUint16(resp[0:2], stunBindingSuccess)
				binary.BigEndian.PutUint16(resp[2:4], 0)
				binary.BigEndian.PutUint32(resp[4:8], stunMagicCookie)
				copy(resp[8:20], buf[8:20])
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}()
	udpAddr := pc.LocalAddr().(*net.UDPAddr)
	return udpAddr.IP.String(), udpAddr.Port, func() {
		close(done)
		_ = pc.Close()
	}
}

func TestRound10AutoInspector9ProbesSafeRepairAndTickets(t *testing.T) {
	srv, st, adminTok, _, u1UID := newRound10TestAPI(t)
	ctx := context.Background()

	// 1. Start mock UDP RFC 5389 STUN server -> Probe 5 MUST pass!
	host, port, stopSTUN := startMockUDPSTUNServer(t)
	defer stopSTUN()
	srv.cfg.TURNHost = host
	srv.cfg.TURNPort = port

	// 2. Plant 2 auto-repairable anomalies:
	//    (a) Stale temp upload file > 1 hour old in MediaDir/.tmp
	tmpDir := filepath.Join(srv.cfg.MediaDir, ".tmp")
	_ = os.MkdirAll(tmpDir, 0o755)
	staleFile := filepath.Join(tmpDir, "stuck_upload_test.part")
	_ = os.WriteFile(staleFile, []byte("stale-part-data"), 0o644)
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(staleFile, oldTime, oldTime)

	//    (b) Stale unconfirmed session (>48h old) + Confirmed session (MUST be untouched!)
	now := time.Now()
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_keep_confirmed",
		UID:          u1UID,
		DeviceName:   "iPhone Confirmed",
		ConfirmedAt:  &now,
		Unconfirmed:  false,
		CreatedAt:    now.Add(-72 * time.Hour),
		LastActiveAt: now.Add(-72 * time.Hour),
	})
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_stale_unconf",
		UID:          u1UID,
		DeviceName:   "Abandoned Browser",
		Unconfirmed:  true,
		CreatedAt:    now.Add(-48 * time.Hour),
		LastActiveAt: now.Add(-48 * time.Hour),
	})

	// 3. Trigger full 9-probe scan via POST /api/v1/admin/inspector/scan
	wScan := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/inspector/scan", adminTok, map[string]any{})
	if wScan.Code != http.StatusOK {
		t.Fatalf("inspector scan failed: %d %s", wScan.Code, wScan.Body.String())
	}
	var scanResp struct {
		OK      bool                   `json:"ok"`
		Results []InspectorProbeResult `json:"results"`
		Summary models.InspectorSummary `json:"summary"`
	}
	if err := json.Unmarshal(wScan.Body.Bytes(), &scanResp); err != nil {
		t.Fatalf("decode scan resp: %v", err)
	}
	if len(scanResp.Results) != len(inspectorAllProbeKeys) {
		t.Fatalf("expected %d probes, got %d", len(inspectorAllProbeKeys), len(scanResp.Results))
	}
	for _, r := range scanResp.Results {
		if r.ProbeKey == "stun_udp_probe" && !r.Passed {
			t.Fatalf("expected stun_udp_probe to pass against mock RFC 5389 server: %+v", r)
		}
	}
	if scanResp.Summary.AutoRepairableCount < 2 {
		t.Fatalf("expected >=2 auto-repairable findings (stale tmp + stale unconfirmed session), got %+v", scanResp.Summary)
	}

	// Verify ZERO 777000 messages were sent by probes!
	sysMsgs, _ := st.ListChannelMessages(ctx, auditChannelKey(u1UID, models.SystemServiceUID, models.ChannelTypePerson), models.ChannelTypePerson, 50)
	for _, sm := range sysMsgs {
		if strings.Contains(sm.PayloadJSON, "probe") || strings.Contains(sm.PayloadJSON, "inspector") {
			t.Fatalf("inspector MUST NEVER send 777000 messages! found: %+v", sm)
		}
	}

	// 4. Reject non-whitelisted repair action with 400!
	wBad := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/inspector/repair", adminTok, map[string]any{
		"actions": []string{"arbitrary_shell_exec"},
		"dry_run": false,
	})
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-whitelisted action, got %d", wBad.Code)
	}

	// 5. Dry-run preview MUST NOT delete staleFile or stale session!
	wDry := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/inspector/repair", adminTok, map[string]any{
		"actions": []string{"cleanup_stuck_upload_temps", "prune_stale_unconfirmed_sessions"},
		"dry_run": true,
	})
	if wDry.Code != http.StatusOK {
		t.Fatalf("dry-run repair failed: %d %s", wDry.Code, wDry.Body.String())
	}
	if _, err := os.Stat(staleFile); err != nil {
		t.Fatalf("dry-run MUST NOT delete stale temp file: %v", err)
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_stale_unconf"); rev {
		t.Fatalf("dry-run MUST NOT prune stale unconfirmed session")
	}

	// 6. Live repair MUST clean stale temp & stale unconfirmed, PRESERVE confirmed session, and auto-reverify findings -> verified_fixed!
	wLive := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/inspector/repair", adminTok, map[string]any{
		"actions": []string{"cleanup_stuck_upload_temps", "prune_stale_unconfirmed_sessions"},
		"dry_run": false,
	})
	if wLive.Code != http.StatusOK {
		t.Fatalf("live repair failed: %d %s", wLive.Code, wLive.Body.String())
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("live repair should have removed stale temp file")
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_stale_unconf"); !rev {
		t.Fatalf("live repair should have pruned stale unconfirmed session")
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_keep_confirmed"); rev {
		t.Fatalf("live repair MUST NEVER touch confirmed session!")
	}

	// Check GET /api/v1/admin/inspector/summary shows 0 auto-repairable open findings after auto-reverification!
	wSum := doJSONReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/inspector/summary", adminTok, nil)
	if wSum.Code != http.StatusOK {
		t.Fatalf("summary failed: %d", wSum.Code)
	}
	var sumMap map[string]any
	_ = json.Unmarshal(wSum.Body.Bytes(), &sumMap)
	if int(sumMap["auto_repairable_count"].(float64)) != 0 {
		openF, _ := st.ListInspectorFindings(ctx, "open", "", "", 50)
		t.Fatalf("expected 0 open auto-repairable findings after live repair + auto-reverification, got %+v findings=%+v", sumMap, openF)
	}

	// Check GET /api/v1/admin/inspector/jobs recorded both dry-run and live jobs!
	wJobs := doJSONReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/inspector/jobs", adminTok, nil)
	var jobsResp struct {
		Jobs []models.RepairJob `json:"jobs"`
	}
	_ = json.Unmarshal(wJobs.Body.Bytes(), &jobsResp)
	if len(jobsResp.Jobs) < 4 {
		t.Fatalf("expected >=4 repair_jobs (2 dry-run + 2 live), got %d", len(jobsResp.Jobs))
	}

	// 7. Client telemetry -> mirrored into inspector_findings -> ticket generation (zero PII)
	wTel := doJSONReq(t, srv.Handler(), http.MethodPost, "/api/v1/telemetry/report", "", map[string]any{
		"platform": "ios",
		"category": "native_crash",
		"severity": "P0",
		"message":  "SIGABRT in AVAudioSession token=secret123 phone 13800138000",
	})
	if wTel.Code != http.StatusOK {
		t.Fatalf("telemetry report failed: %d %s", wTel.Code, wTel.Body.String())
	}
	wFind := doJSONReq(t, srv.Handler(), http.MethodGet, "/api/v1/admin/inspector/findings?probe_key=client_telemetry", adminTok, nil)
	var findResp struct {
		Findings []models.InspectorFinding `json:"findings"`
	}
	_ = json.Unmarshal(wFind.Body.Bytes(), &findResp)
	if len(findResp.Findings) == 0 {
		t.Fatalf("expected client telemetry mirrored into inspector_findings")
	}
	fid := findResp.Findings[0].ID
	wTkt := doJSONReq(t, srv.Handler(), http.MethodPost, fmt.Sprintf("/api/v1/admin/inspector/findings/%d/ticket", fid), adminTok, nil)
	if wTkt.Code != http.StatusOK {
		t.Fatalf("ticket generation failed: %d %s", wTkt.Code, wTkt.Body.String())
	}
	var tktResp struct {
		OK       bool   `json:"ok"`
		TicketID string `json:"ticket_id"`
		Markdown string `json:"markdown"`
	}
	_ = json.Unmarshal(wTkt.Body.Bytes(), &tktResp)
	if !tktResp.OK || !strings.HasPrefix(tktResp.TicketID, "FDB-INS-") || strings.Contains(tktResp.Markdown, "13800138000") {
		t.Fatalf("unexpected ticket response (or PII leak): %+v", tktResp)
	}
}
