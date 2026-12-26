package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

type r28FailInjectStore struct {
	store.Store
	failTTLChecked     atomic.Bool
	failProtForUser    atomic.Bool
	failProtAny        atomic.Bool
	failGetSettings    atomic.Bool
	failGetSystemKV    atomic.Bool
	failCanAccessMedia atomic.Bool

	v34Mu                  sync.Mutex
	failUpdateV34TargetGID string
}

func (f *r28FailInjectStore) IsTTLMediaBurned(ctx context.Context, fileID string) (bool, error) {
	if f.failTTLChecked.Load() {
		return false, errors.New("simulated db outage")
	}
	return f.Store.IsTTLMediaBurned(ctx, fileID)
}

func (f *r28FailInjectStore) IsMediaFileProtectedForUser(ctx context.Context, uid, fileID string) (bool, error) {
	if f.failProtForUser.Load() {
		return false, errors.New("simulated protection lookup outage")
	}
	return f.Store.IsMediaFileProtectedForUser(ctx, uid, fileID)
}

func (f *r28FailInjectStore) IsMediaFileProtectedAny(ctx context.Context, fileID string) (bool, error) {
	if f.failProtAny.Load() {
		return false, errors.New("simulated anonymous protection lookup outage")
	}
	return f.Store.IsMediaFileProtectedAny(ctx, fileID)
}

func (f *r28FailInjectStore) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	if f.failGetSettings.Load() {
		return models.SystemSettings{}, errors.New("simulated settings db outage")
	}
	return f.Store.GetSettings(ctx)
}

func (f *r28FailInjectStore) GetSystemKV(ctx context.Context, key string) (string, error) {
	if f.failGetSystemKV.Load() {
		return "", errors.New("simulated kv db outage")
	}
	return f.Store.GetSystemKV(ctx, key)
}

func (f *r28FailInjectStore) CanUserAccessMediaFile(ctx context.Context, uid, fileID string) (bool, error) {
	if f.failCanAccessMedia.Load() {
		return false, errors.New("simulated media access db outage")
	}
	return f.Store.CanUserAccessMediaFile(ctx, uid, fileID)
}

func (f *r28FailInjectStore) UpdateGroupV34Settings(ctx context.Context, gid string, preHistoryHidden *bool, enabledReactionsJSON *string, linkedDiscussionGroupID *string, joinToSend *bool, viewForumAsMessages *bool) (*models.Group, error) {
	f.v34Mu.Lock()
	failGID := f.failUpdateV34TargetGID
	f.v34Mu.Unlock()
	if failGID != "" && gid == failGID {
		return nil, errors.New("simulated reverse discussion link write failure")
	}
	return f.Store.UpdateGroupV34Settings(ctx, gid, preHistoryHidden, enabledReactionsJSON, linkedDiscussionGroupID, joinToSend, viewForumAsMessages)
}

func seedR28MediaFile(t *testing.T, srv *Server, st store.Store, fileID, uploaderUID, kind, mimeType, fileName string) {
	t.Helper()
	storageKey := fileID + ".bin"
	fullPath := filepath.Join(srv.cfg.MediaDir, storageKey)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte("r28-media-bytes-"+fileID), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := st.SaveMediaFile(context.Background(), &models.MediaFile{
		FileID:      fileID,
		UploaderUID: uploaderUID,
		Kind:        kind,
		FileName:    fileName,
		MimeType:    mimeType,
		SizeBytes:   int64(len("r28-media-bytes-" + fileID)),
		StorageKey:  storageKey,
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SaveMediaFile(%s): %v", fileID, err)
	}
}

func TestRound28_SRV08_InternalSFUWebhookMountedOutsideJWT(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	enableR28GroupCallFlags(t, srv, adminTok)

	const gid = "g_r28_srv08_route"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "SFU Route Group", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})

	startRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call", aliceTok, map[string]any{"title": "Route Test"})
	if startRec.Code != http.StatusCreated && startRec.Code != http.StatusOK {
		t.Fatalf("start call failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var startOut struct {
		Call struct {
			CallID string `json:"call_id"`
		} `json:"call"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startOut)
	callID := startOut.Call.CallID
	if joinRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", bobTok, map[string]any{}); joinRec.Code != http.StatusOK {
		t.Fatalf("bob join failed: %d %s", joinRec.Code, joinRec.Body.String())
	}

	const secret = "r28-route-mount-secret"
	srv.SetSFUClient(sfu.NewClient("http://127.0.0.1:18811", secret))

	var mu sync.Mutex
	var gotRenegotiate bool
	srv.hub.AddEventListener(func(uids []string, evt wshub.Event) {
		if evt.Type != "group_call.signal" {
			return
		}
		var p map[string]any
		_ = json.Unmarshal(evt.Payload, &p)
		if p["signal_type"] == "sfu_renegotiate" && p["peer_id"] == "u_r6_bob" && p["call_id"] == callID {
			mu.Lock()
			gotRenegotiate = true
			mu.Unlock()
		}
	})

	callRoute := func(sec string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{
			"event":   "renegotiation_needed",
			"room_id": callID,
			"peer_id": "u_r6_bob",
			"reason":  "track_added",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/sfu/events", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if sec != "" {
			req.Header.Set(sfu.HeaderSFUSecret, sec)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Missing / wrong secret without JWT -> 401 (not 404, not 200)
	if rec := callRoute(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 missing secret on mounted route, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := callRoute("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 wrong secret on mounted route, got %d: %s", rec.Code, rec.Body.String())
	}
	// Valid X-SFU-Secret with NO JWT -> 200 OK & relays WS group_call.signal!
	if rec := callRoute(secret); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 valid X-SFU-Secret without JWT, got %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	ok := gotRenegotiate
	mu.Unlock()
	if !ok {
		t.Fatalf("expected mounted /api/v1/internal/sfu/events to emit group_call.signal(sfu_renegotiate)")
	}
}

func TestRound28_SRVP002_DiscussionGroupIDORAndBidirectionalSync(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed broadcast channel owned by Alice, discussion group owned by Bob (Alice NOT admin),
	// another channel owned by Alice, and two discussion groups owned by Alice.
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "ch_r28_1", Name: "Alice Channel", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel})
	_ = st.AddGroupMembers(ctx, "ch_r28_1", []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "ch_r28_2", Name: "Alice Channel 2", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel})
	_ = st.AddGroupMembers(ctx, "ch_r28_2", []string{"u_r6_alice"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_bob_priv", Name: "Bob Private Group", OwnerUID: "u_r6_bob", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, "g_bob_priv", []string{"u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_disc_1", Name: "Alice Disc 1", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, "g_disc_1", []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_disc_2", Name: "Alice Disc 2", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, "g_disc_2", []string{"u_r6_alice", "u_r6_bob"})

	// 1. IDOR: Alice tries to link Bob's group (not admin of g_bob_priv) -> 403!
	rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "g_bob_priv",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("IDOR linking Bob's group expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Self-link, channel-to-channel, and non-channel source -> 400!
	if r := doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{"linked_discussion_group_id": "ch_r28_1"}); r.Code != http.StatusBadRequest {
		t.Fatalf("self-link expected 400, got %d", r.Code)
	}
	if r := doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{"linked_discussion_group_id": "ch_r28_2"}); r.Code != http.StatusBadRequest {
		t.Fatalf("channel-to-channel link expected 400, got %d", r.Code)
	}
	if r := doReq(t, h, http.MethodPatch, "/api/v1/groups/g_disc_1/v34-settings", aliceTok, map[string]any{"linked_discussion_group_id": "g_disc_2"}); r.Code != http.StatusBadRequest {
		t.Fatalf("group-to-group link expected 400, got %d", r.Code)
	}

	// 3. Valid bidirectional link ch_r28_1 <-> g_disc_1 + group.updated broadcast for both!
	var mu sync.Mutex
	updatedGIDs := map[string]bool{}
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "group.updated" {
			mu.Lock()
			updatedGIDs[evt.ChannelID] = true
			mu.Unlock()
		}
	})

	rec = doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "g_disc_1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid link expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	ch, _ := st.GetGroup(ctx, "ch_r28_1")
	d1, _ := st.GetGroup(ctx, "g_disc_1")
	if ch.LinkedDiscussionGroupID != "g_disc_1" || d1.LinkedDiscussionGroupID != "ch_r28_1" {
		t.Fatalf("expected bidirectional link, got ch=%q d1=%q", ch.LinkedDiscussionGroupID, d1.LinkedDiscussionGroupID)
	}
	mu.Lock()
	bothUpdated := updatedGIDs["ch_r28_1"] && updatedGIDs["g_disc_1"]
	mu.Unlock()
	if !bothUpdated {
		t.Fatalf("expected group.updated broadcast for both channel and discussion group")
	}

	// 4. Re-link ch_r28_1 -> g_disc_2 must unlink stale g_disc_1 and link g_disc_2!
	rec = doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "g_disc_2",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-link expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	ch, _ = st.GetGroup(ctx, "ch_r28_1")
	d1, _ = st.GetGroup(ctx, "g_disc_1")
	d2, _ := st.GetGroup(ctx, "g_disc_2")
	if ch.LinkedDiscussionGroupID != "g_disc_2" || d2.LinkedDiscussionGroupID != "ch_r28_1" || d1.LinkedDiscussionGroupID != "" {
		t.Fatalf("stale peer not cleaned: ch=%q d1=%q d2=%q", ch.LinkedDiscussionGroupID, d1.LinkedDiscussionGroupID, d2.LinkedDiscussionGroupID)
	}

	// 5. Unlink ch_r28_1 -> clears both sides!
	rec = doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_r28_1/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unlink expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	ch, _ = st.GetGroup(ctx, "ch_r28_1")
	d2, _ = st.GetGroup(ctx, "g_disc_2")
	if ch.LinkedDiscussionGroupID != "" || d2.LinkedDiscussionGroupID != "" {
		t.Fatalf("unlink failed to clear both sides: ch=%q d2=%q", ch.LinkedDiscussionGroupID, d2.LinkedDiscussionGroupID)
	}
}

func TestRound28_SRVP003_SRV21_ReadContentsBurnFailClosedAndProtectDownload(t *testing.T) {
	srv, baseSt, _, aliceTok, bobTok := newRound6APITestServer(t)
	failSt := &r28FailInjectStore{Store: baseSt}
	srv.store = failSt
	ctx := context.Background()
	h := srv.Handler()

	// Create a third user (Carol) who is NOT in Alice<->Bob DM.
	carol := &models.User{
		UID: "u_r28_carol", Username: "r28carol", Nickname: "Carol", Role: models.RoleMember, Status: "active",
	}
	_ = baseSt.CreateUser(ctx, carol)
	_ = baseSt.CreateSession(ctx, &models.UserSession{SessionID: "sess_r28_carol", UID: carol.UID, Platform: "web", LastActiveAt: time.Now()})
	carolTok, _ := srv.signJWTWithSession(carol, "sess_r28_carol")

	// Seed primary + derivative media files for view-once message.
	for _, fid := range []string{"f_ttl_main", "f_ttl_thumb", "f_ttl_poster", "f_ttl_prev", "f_ttl_nested"} {
		seedR28MediaFile(t, srv, baseSt, fid, "u_r6_alice", "image", "image/jpeg", fid+".jpg")
	}

	msgID := "m_r28_ttl_burn_1"
	payloadMap := map[string]any{
		"type":        models.MsgTypeImage,
		"message_id":  msgID,
		"from_uid":    "u_r6_alice",
		"ttl_seconds": 10,
		"file_id":     "f_ttl_main",
		"url":         "/api/v1/media/f_ttl_main",
		"thumb_url":   "/api/v1/media/f_ttl_thumb",
		"poster_url":  "/api/v1/media/f_ttl_poster",
		"preview_url": "/api/v1/media/f_ttl_prev",
		"items": []any{
			map[string]any{"file_id": "f_ttl_nested", "url": "/api/v1/media/f_ttl_nested"},
		},
	}
	rawPayload, _ := json.Marshal(payloadMap)
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: string(rawPayload),
		TGMsgID:     88001,
	})

	// 1. Outsider Carol calling read-contents -> 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/"+msgID+"/read-contents", carolTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("outsider read-contents expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Capture WS message.contents_read event when Bob consumes view-once message.
	var evMu sync.Mutex
	var wsEvts []wshub.Event
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "message.contents_read" {
			evMu.Lock()
			wsEvts = append(wsEvts, evt)
			evMu.Unlock()
		}
	})

	rec := doReq(t, h, http.MethodPost, "/api/v1/messages/"+msgID+"/read-contents", bobTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob read-contents expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK            bool     `json:"ok"`
		MessageID     string   `json:"message_id"`
		Burned        bool     `json:"burned"`
		BurnedFileIDs []string `json:"burned_file_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode read-contents response: %v", err)
	}
	if !out.OK || out.MessageID != msgID || !out.Burned || len(out.BurnedFileIDs) != 5 {
		t.Fatalf("unexpected read-contents response: %+v", out)
	}

	// Verify SRV-21: is_edited MUST stay false, ttl_read=true, nested media scrubbed!
	afterMsg, _ := baseSt.GetAuditMessage(ctx, msgID)
	if afterMsg.IsEdited {
		t.Fatalf("SRV-21 regression: burned message set is_edited=true")
	}
	if !strings.Contains(afterMsg.PayloadJSON, `"ttl_read":true`) ||
		strings.Contains(afterMsg.PayloadJSON, "f_ttl_main") ||
		strings.Contains(afterMsg.PayloadJSON, "f_ttl_nested") {
		t.Fatalf("expected ttl_read=true and all media refs scrubbed, got %s", afterMsg.PayloadJSON)
	}

	// Verify WS message.contents_read emitted with origin="rest"
	evMu.Lock()
	foundWS := false
	for _, ev := range wsEvts {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		if p["message_id"] == msgID && p["origin"] == "rest" && p["burned"] == true && p["reader_uid"] == "u_r6_bob" && int(p["tg_msg_id"].(float64)) == afterMsg.TGMsgID {
			foundWS = true
		}
	}
	evMu.Unlock()
	if !foundWS {
		t.Fatalf("expected WS message.contents_read(origin=rest, burned=true, tg_msg_id=%d), got %d events", afterMsg.TGMsgID, len(wsEvts))
	}

	// Idempotent second call -> 200, burned=true, burned_file_ids=[] (non-nil JSON array)
	rec2 := doReq(t, h, http.MethodPost, "/api/v1/messages/"+msgID+"/read-contents", bobTok, nil)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"burned_file_ids":[]`) {
		t.Fatalf("idempotent read-contents expected 200 with empty array, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// All 5 burned media files return 410 Gone!
	for _, fid := range []string{"f_ttl_main", "f_ttl_thumb", "f_ttl_poster", "f_ttl_prev", "f_ttl_nested"} {
		dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, aliceTok, nil)
		if dlRec.Code != http.StatusGone {
			t.Fatalf("burned file %s expected 410 Gone, got %d: %s", fid, dlRec.Code, dlRec.Body.String())
		}
	}

	// 3. Fail-closed IsTTLMediaBurned DB error -> 503 Service Unavailable!
	seedR28MediaFile(t, srv, baseSt, "f_normal_1", "u_r6_alice", "image", "image/jpeg", "normal.jpg")
	failSt.failTTLChecked.Store(true)
	if errRec := doReq(t, h, http.MethodGet, "/api/v1/media/f_normal_1", aliceTok, nil); errRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("fail-closed IsTTLMediaBurned error expected 503, got %d: %s", errRec.Code, errRec.Body.String())
	}
	failSt.failTTLChecked.Store(false)

	// 4. Per-chat / group / story protect_content enforcement on ?download=1 / ?dl=1 (JWT AND HMAC-only)
	// 4a. Unprotected file: HMAC-only ?download=1 succeeds (200) for Web A DownloadManager compatibility.
	signedOpen := srv.signMediaURL("f_normal_1", "")
	if openRec := doReq(t, h, http.MethodGet, signedOpen+"&download=1", "", nil); openRec.Code != http.StatusOK {
		t.Fatalf("unprotected HMAC-only ?download=1 expected 200, got %d: %s", openRec.Code, openRec.Body.String())
	}

	// 4b. Protected 1v1 DM file: inline view 200, JWT ?download=1 -> 403, HMAC-only ?download=1 -> 403!
	seedR28MediaFile(t, srv, baseSt, "f_dm_prot", "u_r6_alice", "image", "image/jpeg", "secret.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_dm_prot_1",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_dm_prot","url":"/api/v1/media/f_dm_prot"}`,
	})
	_ = baseSt.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:        "u_r6_alice",
		ChannelID:      "u_r6_bob",
		ChannelType:    models.ChannelTypePerson,
		ProtectContent: true,
	})
	signedDMProt := srv.signMediaURL("f_dm_prot", "")
	if inlineRec := doReq(t, h, http.MethodGet, signedDMProt, bobTok, nil); inlineRec.Code != http.StatusOK {
		t.Fatalf("protected DM inline view expected 200, got %d", inlineRec.Code)
	}
	if jwtDL := doReq(t, h, http.MethodGet, "/api/v1/media/f_dm_prot?download=1", bobTok, nil); jwtDL.Code != http.StatusForbidden {
		t.Fatalf("protected DM JWT ?download=1 expected 403, got %d: %s", jwtDL.Code, jwtDL.Body.String())
	}
	if hmacDL := doReq(t, h, http.MethodGet, signedDMProt+"&dl=1", "", nil); hmacDL.Code != http.StatusForbidden {
		t.Fatalf("protected DM HMAC-only ?dl=1 expected 403, got %d: %s", hmacDL.Code, hmacDL.Body.String())
	}

	// 4c. Protected group file: JWT ?dl=1 -> 403, HMAC-only ?download=1 -> 403!
	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "g_r28_prot", Name: "Prot Group", OwnerUID: "u_r6_alice", ProtectContent: true})
	_ = baseSt.AddGroupMembers(ctx, "g_r28_prot", []string{"u_r6_alice", "u_r6_bob"})
	seedR28MediaFile(t, srv, baseSt, "f_grp_prot", "u_r6_alice", "image", "image/jpeg", "gsecret.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_grp_prot_1",
		ChannelID:   "g_r28_prot",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_grp_prot","url":"/api/v1/media/f_grp_prot"}`,
	})
	signedGrpProt := srv.signMediaURL("f_grp_prot", "")
	if r := doReq(t, h, http.MethodGet, "/api/v1/media/f_grp_prot?dl=1", bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("protected group JWT ?dl=1 expected 403, got %d", r.Code)
	}
	if r := doReq(t, h, http.MethodGet, signedGrpProt+"&download=1", "", nil); r.Code != http.StatusForbidden {
		t.Fatalf("protected group HMAC-only ?download=1 expected 403, got %d", r.Code)
	}

	// 4d. Fail-closed protection store errors -> 503 for both JWT and HMAC-only!
	failSt.failProtForUser.Store(true)
	if r := doReq(t, h, http.MethodGet, "/api/v1/media/f_normal_1?download=1", aliceTok, nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("fail-closed IsMediaFileProtectedForUser expected 503, got %d", r.Code)
	}
	failSt.failProtForUser.Store(false)

	failSt.failProtAny.Store(true)
	if r := doReq(t, h, http.MethodGet, signedOpen+"&download=1", "", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("fail-closed IsMediaFileProtectedAny expected 503, got %d", r.Code)
	}
	failSt.failProtAny.Store(false)
}

func TestRound28_SRV09_EditMessageLinkPreviewRefreshAndClear(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed a verified webpage_thumb media file for refreshed preview.
	seedR28MediaFile(t, srv, st, "wpt_r28_thumb", "u_r6_alice", "webpage_thumb", "image/jpeg", "thumb.jpg")

	msgID := "m_r28_edit_lp"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:       msgID,
		ChannelID:       auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType:     models.ChannelTypePerson,
		FromUID:         "u_r6_alice",
		MsgType:         models.MsgTypeText,
		PayloadJSON:     `{"type":1,"text":"check https://old.example.com","link_preview":{"url":"https://old.example.com","title":"Old"}}`,
		LinkPreviewJSON: `{"url":"https://old.example.com","title":"Old"}`,
	})

	// 1. Edit removing URL -> stale link_preview cleared in both payload_json and link_preview_json!
	rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID,
		"new_text":   "no link anymore",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("edit clear URL expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	msg, _ := st.GetAuditMessage(ctx, msgID)
	if msg.LinkPreviewJSON != "" || strings.Contains(msg.PayloadJSON, `"link_preview"`) {
		t.Fatalf("expected link_preview cleared on URL removal, lp=%q payload=%s", msg.LinkPreviewJSON, msg.PayloadJSON)
	}

	// 2. Edit providing new sanitized link_preview -> updates both payload_json and link_preview_json!
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID,
		"new_text":   "see https://new.example.com",
		"link_preview": map[string]any{
			"url":           "https://new.example.com",
			"title":         "New Site",
			"image_file_id": "wpt_r28_thumb",
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("edit set new link_preview expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	msg, _ = st.GetAuditMessage(ctx, msgID)
	if !strings.Contains(msg.LinkPreviewJSON, "https://new.example.com") || !strings.Contains(msg.LinkPreviewJSON, "wpt_r28_thumb") {
		t.Fatalf("expected updated link_preview_json, got %q", msg.LinkPreviewJSON)
	}

	// 3. Edit with explicit no_webpage=true -> clears preview even when URL stays!
	noWP := true
	rec = doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID,
		"new_text":   "see https://new.example.com",
		"no_webpage": &noWP,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("edit no_webpage expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	msg, _ = st.GetAuditMessage(ctx, msgID)
	if msg.LinkPreviewJSON != "" || strings.Contains(msg.PayloadJSON, `"link_preview"`) {
		t.Fatalf("expected link_preview cleared on no_webpage=true, lp=%q payload=%s", msg.LinkPreviewJSON, msg.PayloadJSON)
	}
}

func TestRound28_SRV11_RESTForwardAndScheduledTodoListClone(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed source todo list in Alice<->Bob DM.
	srcMsgID := "m_r28_todo_src"
	srcTodo := &models.TodoList{
		MessageID:         srcMsgID,
		ChannelID:         "u_r6_bob",
		ChannelType:       models.ChannelTypePerson,
		CreatorUID:        "u_r6_alice",
		Title:             "发布清单",
		OthersCanComplete: true,
		Items: []models.TodoItem{
			{ItemID: 1, Title: "编译服务端", SortOrder: 0, CompletedBy: "u_r6_alice"},
			{ItemID: 2, Title: "运行单测", SortOrder: 1},
		},
	}
	_ = st.CreateTodoList(ctx, srcTodo)
	todoPayload, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeTodoList,
		"message_id": srcMsgID,
		"text":       "📋 发布清单",
		"todo":       srcTodo,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   srcMsgID,
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeTodoList,
		PayloadJSON: string(todoPayload),
	})

	// 1. REST Forward TodoList to Alice's Saved Messages -> creates independent cloned todo_lists row!
	fwdRec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{srcMsgID},
		"from_channel_id":     "u_r6_bob",
		"from_channel_type":   1,
		"target_channel_id":   "u_r6_alice",
		"target_channel_type": 1,
	})
	if fwdRec.Code != http.StatusOK {
		t.Fatalf("forward todo expected 200, got %d: %s", fwdRec.Code, fwdRec.Body.String())
	}
	var fwdOut struct {
		ForwardedIDs []string `json:"forwarded_ids"`
	}
	_ = json.Unmarshal(fwdRec.Body.Bytes(), &fwdOut)
	if len(fwdOut.ForwardedIDs) != 1 {
		t.Fatalf("expected 1 forwarded_id, got %+v", fwdOut)
	}
	clonedTodo, err := st.GetTodoList(ctx, fwdOut.ForwardedIDs[0])
	if err != nil || clonedTodo == nil || clonedTodo.Title != "发布清单" || len(clonedTodo.Items) != 2 {
		t.Fatalf("SRV-11 REST forward: expected cloned todo_lists row, got %+v err=%v", clonedTodo, err)
	}
	if clonedTodo.Items[0].CompletedBy != "" {
		t.Fatalf("forwarded todo should reset completion state, got %q", clonedTodo.Items[0].CompletedBy)
	}
	// GET /api/v1/todos/{newMsgID} succeeds (not 404)!
	if getRec := doReq(t, h, http.MethodGet, "/api/v1/todos/"+fwdOut.ForwardedIDs[0], aliceTok, nil); getRec.Code != http.StatusOK {
		t.Fatalf("GET cloned forwarded todo expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}

	// 2. REST Scheduled Dispatch of TodoList -> clones todo_lists row under delivered message_id!
	schedSM := &models.ScheduledMessage{
		ID:          "sch_r28_todo_1",
		OwnerUID:    "u_r6_alice",
		ChannelID:   "u_r6_bob",
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(todoPayload),
		SendAt:      time.Now().Add(-1 * time.Minute),
		Status:      "pending",
	}
	_ = st.CreateScheduledMessage(ctx, schedSM)
	if n := srv.DispatchDueScheduled(ctx); n != 1 {
		t.Fatalf("expected 1 scheduled todo dispatched, got %d", n)
	}
	// Find newly delivered audit message with scheduled_id == sch_r28_todo_1
	msgs, _ := st.ListChannelMessages(ctx, auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson), models.ChannelTypePerson, 10)
	var deliveredID string
	for _, m := range msgs {
		if strings.Contains(m.PayloadJSON, "sch_r28_todo_1") {
			deliveredID = m.MessageID
			break
		}
	}
	if deliveredID == "" {
		t.Fatalf("could not find delivered scheduled todo message")
	}
	if getRec := doReq(t, h, http.MethodGet, "/api/v1/todos/"+deliveredID, bobTok, nil); getRec.Code != http.StatusOK {
		t.Fatalf("SRV-11 scheduled dispatch: GET delivered todo expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}
}

func TestRound28_SRV13_MiniAppProxyRefererAllowMiniAppsGate(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte("console.log('r28');"))
	}))
	defer upstream.Close()
	srv.allowLocalProxyTargetsForTest.Store(true)
	defer srv.allowLocalProxyTargetsForTest.Store(false)

	h := srv.Handler()
	createRec := doReq(t, h, http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":       "r28srv13",
		"title":      "R28 SRV13",
		"url":        upstream.URL,
		"route_mode": "proxy_only",
	})
	var appWrap struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &appWrap)

	callReferer := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/js/app.js", nil)
		req.Header.Set("Referer", fmt.Sprintf("http://example.com/api/v1/mini-apps/%d/proxy/", appWrap.MiniApp.ID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Enabled -> 200 OK
	if rec := callReferer(); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when allow_mini_apps=true, got %d: %s", rec.Code, rec.Body.String())
	}

	// Disabled -> 403 Forbidden (closes Referer middleware bypass!)
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowMiniApps = false
	_ = st.UpdateSettings(ctx, sys)

	if rec := callReferer(); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-13 regression: expected 403 on Referer proxy when allow_mini_apps=false, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_SRV15_W14_W15_ForwardBroadcastVideoNoteAndChannelAnonymity(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// 1. Contract W1-4: Decouple allow_video_notes from allow_send_video!
	// 1a. allow_video_notes=true, allow_send_video=false -> round video SUCCEEDS (200), regular video FAILS (403)!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = false
	_ = st.UpdateSettings(ctx, sys)

	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "is_round": true, "kind": "video_note", "text": "round"},
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("W1-4: round video expected 200 when allow_video_notes=true && allow_send_video=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "is_round": false, "text": "regular video"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("W1-4: regular video expected 403 when allow_send_video=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1b. allow_video_notes=false, allow_send_video=true -> round video FAILS (403), regular video SUCCEEDS (200)!
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowSendVideo = true
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "is_round": true, "kind": "video_note", "text": "round"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("W1-4: round video expected 403 when allow_video_notes=false, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "is_round": false, "text": "regular"},
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("W1-4: regular video expected 200 when allow_send_video=true && allow_video_notes=false, got %d", rec.Code)
	}

	// Restore flags for forward/broadcast checks
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowDiceGames = false
	sys.Features.AllowSendImage = false
	sys.Features.AllowStickersAndGIF = false
	_ = st.UpdateSettings(ctx, sys)

	// 2. SRV-15: Forward respects edited_msg_type (text edited to image -> blocked when allow_send_image=false!)
	seedR28MediaFile(t, srv, st, "f_r28_edimg", "u_r6_alice", "image", "image/jpeg", "ed.jpg")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_edited_img",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText, // original type was text!
		PayloadJSON: `{"type":2,"edited_msg_type":2,"file_id":"f_r28_edimg","url":"/api/v1/media/f_r28_edimg","text":"edited to photo"}`,
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{"m_r28_edited_img"},
		"target_channel_id":   "u_r6_alice",
		"target_channel_type": 1,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-15: forwarding edited_msg_type=Image expected 403 when allow_send_image=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. SRV-15: Forward dice & GIF blocked when allow_dice_games=false / allow_stickers_and_gif=false
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_dice",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeDice,
		PayloadJSON: `{"type":12,"emoji":"🎲","value":6}`,
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{"m_r28_dice"},
		"target_channel_id":   "u_r6_alice",
		"target_channel_type": 1,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-15: forwarding dice expected 403 when allow_dice_games=false, got %d", rec.Code)
	}
	seedR28MediaFile(t, srv, st, "f_r28_gif", "u_r6_alice", "gif", "image/gif", "a.gif")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"title":         "GIF BC",
		"media_file_id": "f_r28_gif",
		"media_type":    models.MsgTypeFile,
		"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-15: broadcast GIF expected 403 when allow_stickers_and_gif=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Contract W1-5: Broadcast channel forward hides admin name when !SignaturesEnabled, includes fwd_post_author when SignaturesEnabled!
	sys.Features.AllowSendImage = true
	_ = st.UpdateSettings(ctx, sys)

	_ = st.CreateGroup(ctx, &models.Group{GroupID: "ch_unsigned", Name: "官方公告频道", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel, SignaturesEnabled: false})
	_ = st.AddGroupMembers(ctx, "ch_unsigned", []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_ch_unsigned",
		ChannelID:   "ch_unsigned",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"from_name":"SecretAdminAlice","text":"无署名公告"}`,
		TGMsgID:     501,
	})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "ch_signed", Name: "署名新闻频道", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel, SignaturesEnabled: true})
	_ = st.AddGroupMembers(ctx, "ch_signed", []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_ch_signed",
		ChannelID:   "ch_signed",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"post_author":"记者爱丽丝","text":"署名报道"}`,
		TGMsgID:     502,
	})

	fwdUnsig := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{"m_ch_unsigned"},
		"from_channel_id":     "ch_unsigned",
		"from_channel_type":   2,
		"target_channel_id":   "u_r6_bob",
		"target_channel_type": 1,
	})
	if fwdUnsig.Code != http.StatusOK {
		t.Fatalf("forward unsigned channel expected 200, got %d: %s", fwdUnsig.Code, fwdUnsig.Body.String())
	}
	var outU struct{ ForwardedIDs []string `json:"forwarded_ids"` }
	_ = json.Unmarshal(fwdUnsig.Body.Bytes(), &outU)
	audU, _ := st.GetAuditMessage(ctx, outU.ForwardedIDs[0])
	var pmU map[string]any
	_ = json.Unmarshal([]byte(audU.PayloadJSON), &pmU)
	if pmU["fwd_from_is_broadcast"] != true || pmU["fwd_from_channel_id"] != "ch_unsigned" || pmU["fwd_from_name"] != "官方公告频道" {
		t.Fatalf("W1-5 unsigned channel forward metadata wrong: %+v", pmU)
	}
	if _, leaked := pmU["fwd_post_author"]; leaked || strings.Contains(audU.PayloadJSON, "SecretAdminAlice") {
		t.Fatalf("W1-5 anonymity leak in unsigned channel forward: %s", audU.PayloadJSON)
	}

	fwdSig := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{"m_ch_signed"},
		"from_channel_id":     "ch_signed",
		"from_channel_type":   2,
		"target_channel_id":   "u_r6_bob",
		"target_channel_type": 1,
	})
	if fwdSig.Code != http.StatusOK {
		t.Fatalf("forward signed channel expected 200, got %d: %s", fwdSig.Code, fwdSig.Body.String())
	}
	var outS struct{ ForwardedIDs []string `json:"forwarded_ids"` }
	_ = json.Unmarshal(fwdSig.Body.Bytes(), &outS)
	audS, _ := st.GetAuditMessage(ctx, outS.ForwardedIDs[0])
	var pmS map[string]any
	_ = json.Unmarshal([]byte(audS.PayloadJSON), &pmS)
	if pmS["fwd_from_is_broadcast"] != true || pmS["fwd_from_name"] != "署名新闻频道" || pmS["fwd_post_author"] != "记者爱丽丝" {
		t.Fatalf("W1-5 signed channel forward metadata wrong: %+v", pmS)
	}
}

func TestRound28_SRV16_GroupEmbedLinksAcrossAll4RESTEndpoints(t *testing.T) {
	srv, st, _, _, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Alice owns group with embed_links=true (banning links for non-admin Bob).
	const gid = "g_r28_nolinks"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 gid,
		Name:                    "No Links Group",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})

	// 1. Send message: plain URL & text_link entity -> 403; plain text -> 200!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2,
		"payload": map[string]any{"type": 1, "text": "visit https://evil.example.com now"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 send plain URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2,
		"payload": map[string]any{
			"type": 1, "text": "click here",
			"entities": []map[string]any{{"type": "text_link", "offset": 0, "length": 5, "url": "https://evil.example.com"}},
		},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 send text_link entity expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	okSend := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2,
		"payload": map[string]any{"type": 1, "text": "hello clean v4.6.19"},
	})
	if okSend.Code != http.StatusOK && okSend.Code != http.StatusCreated {
		t.Fatalf("SRV-16 send clean text expected 200, got %d: %s", okSend.Code, okSend.Body.String())
	}
	var sendOut struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(okSend.Body.Bytes(), &sendOut)

	// 2. Create scheduled message: plain URL -> 403; clean text -> 201!
	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": 1, "text": "check www.example.com later"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 schedule plain URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	okSched := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": 1, "text": "scheduled clean"},
	})
	if okSched.Code != http.StatusCreated && okSched.Code != http.StatusOK {
		t.Fatalf("SRV-16 schedule clean expected 201, got %d: %s", okSched.Code, okSched.Body.String())
	}
	var schedOut struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(okSched.Body.Bytes(), &schedOut)

	// 3. Edit message (both sent AND scheduled): adding URL -> 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
		"message_id": sendOut.Message.MessageID,
		"new_text":   "edited with https://evil.example.com",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 edit sent message URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
		"scheduled_id": schedOut.Scheduled.ID,
		"new_text":     "edited sched with http://evil.example.com",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 edit scheduled message URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Add channel comment: URL -> 403; clean text -> 201!
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_post_1",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"channel post"}`,
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+gid+"/posts/m_r28_post_1/comments", bobTok, map[string]any{
		"text": "spam https://evil.example.com",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 channel comment URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+gid+"/posts/m_r28_post_1/comments", bobTok, map[string]any{
		"text": "clean comment!",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("SRV-16 clean channel comment expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_SRV17_SRV20_OriginalImageJoinRequestsInvitesQuickRepliesChatlist(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_r28_s17", Name: "OrigName", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, "g_r28_s17", []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroupInvite(ctx, &models.GroupInvite{Slug: "inv_r28_1", GroupID: "g_r28_s17", CreatorUID: "u_r6_alice", Title: "Main"})
	_ = st.CreateChatlistInvite(ctx, &models.ChatlistInvite{Slug: "cl_r28_1", OwnerUID: "u_r6_alice", Title: "Shared", GroupIDs: []string{"g_r28_s17"}})
	seedR28MediaFile(t, srv, st, "f_r28_orig_png", "u_r6_alice", "file", "image/png", "orig.png")
	seedR28MediaFile(t, srv, st, "f_r28_gif_ok", "u_r6_alice", "gif", "image/gif", "anim.gif")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_edit_orig",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"initial"}`,
	})

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowGroupJoinRequests = false
	sys.Features.AllowGroupInviteLink = true
	sys.Features.AllowQuickReplies = false
	sys.Features.AllowSharedFolders = false
	_ = st.UpdateSettings(ctx, sys)

	// 1. SRV-17: Schedule & edit image-as-file blocked when allow_send_original_image=false, GIF still allowed!
	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_r28_orig_png", "mime_type": "image/png", "file_name": "orig.png"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 schedule image-as-file expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_r28_gif_ok", "mime_type": "image/gif", "file_name": "anim.gif"},
	}); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("SRV-17 schedule GIF should remain allowed under allow_stickers_and_gif=true, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": "m_r28_edit_orig",
		"new_text":   "replaced with orig png",
		"file_id":    "f_r28_orig_png",
		"msg_type":   models.MsgTypeFile,
		"mime_type":  "image/png",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 edit image-as-file expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. SRV-17: Group JoinRequestRequired=true blocked BEFORE mutating name!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/g_r28_s17/settings", aliceTok, map[string]any{
		"name":                  "ShouldNotMutate",
		"join_request_required": true,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 PATCH group join_request_required=true expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	gCheck, _ := st.GetGroup(ctx, "g_r28_s17")
	if gCheck.Name != "OrigName" {
		t.Fatalf("SRV-17 partial mutation occurred on 403: name=%q", gCheck.Name)
	}

	// 3. SRV-17: Join request list, invite create/update with request_needed=true blocked!
	if rec := doReq(t, h, http.MethodGet, "/api/v1/groups/g_r28_s17/join-requests", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 list join requests expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/g_r28_s17/invites", aliceTok, map[string]any{
		"title": "ReqNeeded", "request_needed": true,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 create invite request_needed=true expected 403, got %d", rec.Code)
	}
	reqNeededTrue := true
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/g_r28_s17/invites/inv_r28_1", aliceTok, map[string]any{
		"request_needed": &reqNeededTrue,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 update invite request_needed=true expected 403, got %d", rec.Code)
	}

	// 4. SRV-17: allow_group_invite_link=false blocks PATCH /invites/{slug}
	sys.Features.AllowGroupInviteLink = false
	_ = st.UpdateSettings(ctx, sys)
	newTitle := "Renamed"
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/g_r28_s17/invites/inv_r28_1", aliceTok, map[string]any{
		"title": &newTitle,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 update invite with allow_group_invite_link=false expected 403, got %d", rec.Code)
	}

	// 5. SRV-20: allow_quick_replies=false blocks GET /quick-replies; allow_shared_folders=false blocks GET /chatlists/invites/{slug}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/quick-replies", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-20 list quick replies expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/chatlists/invites/cl_r28_1", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-20 check chatlist invite expected 403, got %d", rec.Code)
	}
}

func TestRound28_Iter2_HandleMediaDownloadFailClosedAndJWTHMACBypass(t *testing.T) {
	srv, baseSt, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	failSt := &r28FailInjectStore{Store: baseSt}
	srv.store = failSt
	ctx := context.Background()
	h := srv.Handler()

	// Seed third-party outsider Carol (NOT in Alice<->Bob DM or protected group).
	carol := &models.User{UID: "u_r28_i2_carol", Username: "r28i2carol", Nickname: "Carol", Role: models.RoleMember, Status: "active"}
	_ = baseSt.CreateUser(ctx, carol)
	_ = baseSt.CreateSession(ctx, &models.UserSession{SessionID: "sess_r28_i2_carol", UID: carol.UID, Platform: "web", LastActiveAt: time.Now()})
	carolTok, _ := srv.signJWTWithSession(carol, "sess_r28_i2_carol")

	// 1. Fail-closed GetSettings DB error on authenticated JWT ?download=1 AND JWT+HMAC ?dl=1 -> 503!
	seedR28MediaFile(t, srv, baseSt, "f_i2_settings", "u_r6_alice", "image", "image/jpeg", "s.jpg")
	sys, _ := baseSt.GetSettings(ctx)
	sys.Features.AllowMediaDownload = false
	sys.Features.GlobalProtectContent = true
	_ = baseSt.UpdateSettings(ctx, sys)

	signedSettings := srv.signMediaURL("f_i2_settings", "")
	failSt.failGetSettings.Store(true)
	if r := doReq(t, h, http.MethodGet, "/api/v1/media/f_i2_settings?download=1", aliceTok, nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("Group1: JWT ?download=1 on GetSettings DB error expected 503, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedSettings+"&dl=1", aliceTok, nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("Group1: JWT+HMAC ?dl=1 on GetSettings DB error expected 503, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedSettings+"&download=1", "", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("Group1: HMAC-only ?download=1 on GetSettings DB error expected 503, got %d: %s", r.Code, r.Body.String())
	}
	failSt.failGetSettings.Store(false)

	// Re-enable media download and disable global protect so per-chat/group/story protection is tested.
	sys.Features.AllowMediaDownload = true
	sys.Features.GlobalProtectContent = false
	_ = baseSt.UpdateSettings(ctx, sys)

	// Unprotected HMAC-only ?download=1 still succeeds 200!
	if r := doReq(t, h, http.MethodGet, signedSettings+"&download=1", "", nil); r.Code != http.StatusOK {
		t.Fatalf("Group1: unprotected HMAC-only ?download=1 expected 200, got %d: %s", r.Code, r.Body.String())
	}

	// 2. Protected DM: 3rd-party Carol attaching own JWT to HMAC-signed protected DM URL MUST return 403!
	seedR28MediaFile(t, srv, baseSt, "f_i2_dm_prot", "u_r6_alice", "image", "image/jpeg", "dm.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i2_dm_prot",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i2_dm_prot","url":"/api/v1/media/f_i2_dm_prot"}`,
	})
	_ = baseSt.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson, ProtectContent: true,
	})
	signedDMProt := srv.signMediaURL("f_i2_dm_prot", "")
	if r := doReq(t, h, http.MethodGet, signedDMProt+"&download=1", carolTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: outsider Carol JWT+HMAC protected DM ?download=1 expected 403, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedDMProt+"&dl=1", bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: participant Bob JWT+HMAC protected DM ?dl=1 expected 403, got %d: %s", r.Code, r.Body.String())
	}

	// 3. Protected group: kicked former member Bob attaching Bob's JWT to HMAC-signed URL MUST return 403!
	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "g_i2_prot", Name: "ProtGrp", OwnerUID: "u_r6_alice", ProtectContent: true})
	_ = baseSt.AddGroupMembers(ctx, "g_i2_prot", []string{"u_r6_alice", "u_r6_bob"})
	seedR28MediaFile(t, srv, baseSt, "f_i2_grp_prot", "u_r6_alice", "image", "image/jpeg", "grp.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i2_grp_prot",
		ChannelID:   "g_i2_prot",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i2_grp_prot","url":"/api/v1/media/f_i2_grp_prot"}`,
	})
	_ = baseSt.RemoveGroupMember(ctx, "g_i2_prot", "u_r6_bob")
	signedGrpProt := srv.signMediaURL("f_i2_grp_prot", "")
	if r := doReq(t, h, http.MethodGet, signedGrpProt+"&dl=1", bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: kicked member Bob JWT+HMAC protected group ?dl=1 expected 403, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedGrpProt+"&download=1", carolTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: outsider Carol JWT+HMAC protected group ?download=1 expected 403, got %d: %s", r.Code, r.Body.String())
	}

	// 4. Noforwards story: owner Alice -> 200; viewer Bob -> 403; outsider Carol -> 403!
	seedR28MediaFile(t, srv, baseSt, "f_i2_story_nf", "u_r6_alice", "image", "image/jpeg", "story.jpg")
	_ = baseSt.CreateStory(ctx, &models.UserStory{
		StoryID:     "st_i2_nf",
		UserUID:     "u_r6_alice",
		MediaType:   "photo",
		MediaFileID: "f_i2_story_nf",
		MediaURL:    "/api/v1/media/f_i2_story_nf",
		Privacy:      "selected",
		AllowUserIDs: []string{"u_r6_bob"},
		NoForwards:   true,
		CreatedAt:    time.Now().UTC(),
		ExpiresAt:    time.Now().UTC().Add(24 * time.Hour),
	})
	signedStory := srv.signMediaURL("f_i2_story_nf", "")
	if r := doReq(t, h, http.MethodGet, signedStory+"&download=1", aliceTok, nil); r.Code != http.StatusOK {
		t.Fatalf("Group1: story owner Alice downloading own noforwards story expected 200, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedStory+"&download=1", bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: story viewer Bob downloading noforwards story expected 403, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedStory+"&download=1", carolTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: outsider Carol JWT+HMAC noforwards story expected 403, got %d: %s", r.Code, r.Body.String())
	}

	// 4b. File shared in BOTH a protected group and an unprotected group where Bob is a member:
	// Bob has legitimate unprotected access -> 200; outsider Carol still gets 403!
	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "g_i2_open", Name: "OpenGrp", OwnerUID: "u_r6_alice", ProtectContent: false})
	_ = baseSt.AddGroupMembers(ctx, "g_i2_open", []string{"u_r6_alice", "u_r6_bob"})
	seedR28MediaFile(t, srv, baseSt, "f_i2_dual", "u_r6_alice", "image", "image/jpeg", "dual.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i2_dual_p", ChannelID: "g_i2_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeImage, PayloadJSON: `{"type":2,"file_id":"f_i2_dual"}`,
	})
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i2_dual_o", ChannelID: "g_i2_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeImage, PayloadJSON: `{"type":2,"file_id":"f_i2_dual"}`,
	})
	signedDual := srv.signMediaURL("f_i2_dual", "")
	if r := doReq(t, h, http.MethodGet, signedDual+"&download=1", bobTok, nil); r.Code != http.StatusOK {
		t.Fatalf("Group1: member Bob downloading file also shared in unprotected group expected 200, got %d: %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodGet, signedDual+"&download=1", carolTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Group1: outsider Carol JWT+HMAC dual-shared file expected 403, got %d: %s", r.Code, r.Body.String())
	}

	// 5. Group 7.1: Non-participant site admin calling /read-contents on private DM view-once MUST NOT burn it!
	seedR28MediaFile(t, srv, baseSt, "f_i2_adm_ttl", "u_r6_alice", "image", "image/jpeg", "ttl.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i2_adm_ttl",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"ttl_seconds":10,"file_id":"f_i2_adm_ttl","url":"/api/v1/media/f_i2_adm_ttl"}`,
	})
	admRec := doReq(t, h, http.MethodPost, "/api/v1/messages/m_i2_adm_ttl/read-contents", adminTok, nil)
	if admRec.Code != http.StatusOK {
		t.Fatalf("Group7.1: admin read-contents expected 200, got %d: %s", admRec.Code, admRec.Body.String())
	}
	if burned, _ := baseSt.IsTTLMediaBurned(ctx, "f_i2_adm_ttl"); burned {
		t.Fatalf("Group7.1: non-participant site admin MUST NOT burn private DM view-once media!")
	}
	afterAdm, _ := baseSt.GetAuditMessage(ctx, "m_i2_adm_ttl")
	if strings.Contains(afterAdm.PayloadJSON, `"ttl_read":true`) || !strings.Contains(afterAdm.PayloadJSON, "f_i2_adm_ttl") {
		t.Fatalf("Group7.1: non-participant site admin scrubbed private DM view-once payload: %s", afterAdm.PayloadJSON)
	}
}

func TestRound28_Iter2_SRV16_BareDomainURLAcrossAll4Endpoints(t *testing.T) {
	srv, st, _, _, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	const gid = "g_i2_bare_urls"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 gid,
		Name:                    "No Bare Links",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i2_post",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"post"}`,
	})

	// Seed clean sent & scheduled messages for edit tests.
	okSend := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2,
		"payload": map[string]any{"type": 1, "text": "hello clean v4.6.19"},
	})
	if okSend.Code != http.StatusOK && okSend.Code != http.StatusCreated {
		t.Fatalf("SRV-16 clean version text expected 200, got %d: %s", okSend.Code, okSend.Body.String())
	}
	var sendOut struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(okSend.Body.Bytes(), &sendOut)

	// Emails & filenames remain allowed!
	for _, clean := range []string{"contact user@example.com", "reach first.last@sub.example.com", "see report.pdf"} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2,
			"payload": map[string]any{"type": 1, "text": clean},
		}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("SRV-16 clean text %q should be allowed, got %d: %s", clean, rec.Code, rec.Body.String())
		}
	}

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	okSched := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": 1, "text": "clean scheduled v4.6.19"},
	})
	if okSched.Code != http.StatusCreated && okSched.Code != http.StatusOK {
		t.Fatalf("SRV-16 clean scheduled expected 201, got %d: %s", okSched.Code, okSched.Body.String())
	}
	var schedOut struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(okSched.Body.Bytes(), &schedOut)

	// All bare-domain URL variants blocked 403 across ALL 4 REST endpoints!
	bareURLs := []string{
		"check evil.com/path now",
		"visit phish.org today",
		"join t.me/spam",
		"open sub.phish.org/login?a=1",
	}
	for _, txt := range bareURLs {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-16 send %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "send_at": sendAt, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-16 schedule %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"message_id": sendOut.Message.MessageID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-16 edit-sent %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"scheduled_id": schedOut.Scheduled.ID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-16 edit-sched %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+gid+"/posts/m_i2_post/comments", bobTok, map[string]any{
			"text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-16 comment %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
	}
}

func TestRound28_Iter2_SRV17_SRV15_AuthoritativeMIMEAndRawForwardFlags(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	seedR28MediaFile(t, srv, st, "f_i2_png", "u_r6_alice", "file", "image/png", "orig.png")
	seedR28MediaFile(t, srv, st, "f_i2_jpg", "u_r6_alice", "image", "image/jpeg", "photo.jpg")
	seedR28MediaFile(t, srv, st, "f_i2_real_gif", "u_r6_alice", "gif", "image/gif", "anim.gif")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i2_edit_spoof",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"editable"}`,
	})

	// 1. SRV-17: Disable allow_send_original_image (keep allow_stickers_and_gif=true).
	// Spoofing mime_type="image/gif" / is_animated=true / kind="gif" on real PNG MUST fail 403 across ALL 4 endpoints!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = true
	_ = st.UpdateSettings(ctx, sys)

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i2_png", "mime_type": "image/gif", "is_animated": true, "kind": "gif"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 send spoofed PNG expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i2_png", "mime_type": "image/gif", "is_gif": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 schedule spoofed PNG expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": "m_i2_edit_spoof", "new_text": "spoof",
		"file_id": "f_i2_png", "msg_type": models.MsgTypeFile, "mime_type": "image/gif", "is_animated": true,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 edit spoofed PNG expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeFile, "file_id": "f_i2_png", "mime_type": "image/gif", "is_gif": true}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-17 forward spoofed PNG expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Genuine GIF still succeeds even when allow_send_file=false & allow_send_original_image=false!
	sys.Features.AllowSendFile = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i2_real_gif", "mime_type": "image/gif", "is_animated": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("SRV-17 genuine GIF send expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. SRV-15: Raw forward of JPEG with kind="location", kind="contact", or is_gif=true MUST return 403 when allow_send_image=false!
	sys.Features.AllowSendImage = false
	sys.Features.AllowLocationShare = true
	sys.Features.AllowContactShare = true
	sys.Features.AllowStickersAndGIF = true
	_ = st.UpdateSettings(ctx, sys)

	for _, tc := range []struct {
		name string
		msg  map[string]any
	}{
		{"kind_location", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i2_jpg", "kind": "location"}},
		{"kind_contact", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i2_jpg", "kind": "contact"}},
		{"is_gif_true", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i2_jpg", "is_gif": true}},
		{"spoof_gif_mime", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i2_jpg", "mime_type": "image/gif", "is_animated": true}},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.msg},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-15 raw forward JPEG spoof (%s) expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestRound28_Iter2_UpdateGroupV34SettingsReverseLinkRollback(t *testing.T) {
	srv, baseSt, _, aliceTok, _ := newRound6APITestServer(t)
	failSt := &r28FailInjectStore{Store: baseSt}
	srv.store = failSt
	ctx := context.Background()
	h := srv.Handler()

	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "ch_i2_rb", Name: "RB Channel", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel})
	_ = baseSt.AddGroupMembers(ctx, "ch_i2_rb", []string{"u_r6_alice"})
	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "g_i2_rb_old", Name: "Old Disc", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = baseSt.AddGroupMembers(ctx, "g_i2_rb_old", []string{"u_r6_alice"})
	_ = baseSt.CreateGroup(ctx, &models.Group{GroupID: "g_i2_rb_new", Name: "New Disc", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = baseSt.AddGroupMembers(ctx, "g_i2_rb_new", []string{"u_r6_alice"})

	// Establish valid link ch_i2_rb <-> g_i2_rb_old first.
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_i2_rb/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "g_i2_rb_old",
	}); rec.Code != http.StatusOK {
		t.Fatalf("initial link expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Inject error on reverse write to g_i2_rb_new -> MUST return 500 AND preserve ch_i2_rb <-> g_i2_rb_old cleanly!
	failSt.v34Mu.Lock()
	failSt.failUpdateV34TargetGID = "g_i2_rb_new"
	failSt.v34Mu.Unlock()
	rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/ch_i2_rb/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": "g_i2_rb_new",
	})
	failSt.v34Mu.Lock()
	failSt.failUpdateV34TargetGID = ""
	failSt.v34Mu.Unlock()

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Group7.2 reverse write failure expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
	chAfter, _ := baseSt.GetGroup(ctx, "ch_i2_rb")
	oldAfter, _ := baseSt.GetGroup(ctx, "g_i2_rb_old")
	newAfter, _ := baseSt.GetGroup(ctx, "g_i2_rb_new")
	if chAfter.LinkedDiscussionGroupID != "g_i2_rb_old" || oldAfter.LinkedDiscussionGroupID != "ch_i2_rb" || newAfter.LinkedDiscussionGroupID != "" {
		t.Fatalf("Group7.2 rollback failed: ch=%q old=%q new=%q", chAfter.LinkedDiscussionGroupID, oldAfter.LinkedDiscussionGroupID, newAfter.LinkedDiscussionGroupID)
	}
}

func TestRound28_Iter3_PublicProtectedChannelAndFailClosed503(t *testing.T) {
	srv, baseSt, _, _, bobTok := newRound6APITestServer(t)
	failSt := &r28FailInjectStore{Store: baseSt}
	srv.store = failSt
	ctx := context.Background()
	h := srv.Handler()

	carol := &models.User{UID: "u_r28_i3_carol", Username: "r28i3carol", Nickname: "Carol", Role: models.RoleMember, Status: "active"}
	dave := &models.User{UID: "u_r28_i3_dave", Username: "r28i3dave", Nickname: "Dave", Role: models.RoleMember, Status: "active"}
	_ = baseSt.CreateUser(ctx, carol)
	_ = baseSt.CreateUser(ctx, dave)
	_ = baseSt.CreateSession(ctx, &models.UserSession{SessionID: "sess_r28_i3_carol", UID: carol.UID, Platform: "web", LastActiveAt: time.Now()})
	_ = baseSt.CreateSession(ctx, &models.UserSession{SessionID: "sess_r28_i3_dave", UID: dave.UID, Platform: "web", LastActiveAt: time.Now()})
	carolTok, _ := srv.signJWTWithSession(carol, "sess_r28_i3_carol")
	daveTok, _ := srv.signJWTWithSession(dave, "sess_r28_i3_dave")

	sys, _ := baseSt.GetSettings(ctx)
	sys.Features.AllowMediaDownload = true
	sys.Features.GlobalProtectContent = false
	sys.Features.AllowSendImage = true
	sys.Features.AllowSavedMessages = true
	_ = baseSt.UpdateSettings(ctx, sys)

	// 1. Public ProtectContent=true channel: non-member Carol & left-member Bob MUST get 403!
	_ = baseSt.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_pub_prot",
		Name:             "VIP Public",
		OwnerUID:         "u_r6_alice",
		Kind:             models.GroupKindChannel,
		PublicUsername:   "r28_vip_pub",
		PreHistoryHidden: false,
		ProtectContent:   true,
	})
	_ = baseSt.AddGroupMembers(ctx, "ch_i3_pub_prot", []string{"u_r6_alice", "u_r6_bob"})
	_ = baseSt.AddGroupBan(ctx, "ch_i3_pub_prot", dave.UID)
	seedR28MediaFile(t, srv, baseSt, "f_i3_pub_prot", "u_r6_alice", "image", "image/jpeg", "vip.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_pub_prot", ChannelID: "ch_i3_pub_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_pub_prot","url":"/api/v1/media/f_i3_pub_prot"}`,
	})
	// Bob leaves the public protected channel
	_ = baseSt.RemoveGroupMember(ctx, "ch_i3_pub_prot", "u_r6_bob")

	signedPubProt := srv.signMediaURL("f_i3_pub_prot", "")
	for _, tc := range []struct {
		name string
		url  string
		tok  string
	}{
		{"carol_jwt_only_dl", "/api/v1/media/f_i3_pub_prot?download=1", carolTok},
		{"carol_jwt_hmac_dl", signedPubProt + "&dl=1", carolTok},
		{"bob_left_jwt_only_dl", "/api/v1/media/f_i3_pub_prot?download=1", bobTok},
		{"bob_left_jwt_hmac_dl", signedPubProt + "&dl=1", bobTok},
		{"dave_banned_jwt_only_dl", "/api/v1/media/f_i3_pub_prot?download=1", daveTok},
		{"dave_banned_jwt_hmac_dl", signedPubProt + "&dl=1", daveTok},
	} {
		rec := doReq(t, h, http.MethodGet, tc.url, tc.tok, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Fix1 [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Non-member Carol & left-member Bob cannot reuse protected public channel media via POST /api/v1/messages/send!
	for _, tc := range []struct {
		name string
		uid  string
		tok  string
	}{
		{"carol_send_reuse", carol.UID, carolTok},
		{"bob_left_send_reuse", "u_r6_bob", bobTok},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", tc.tok, map[string]any{
			"channel_id": tc.uid, "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeImage, "file_id": "f_i3_pub_prot"},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Fix1 [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Unprotected public channel: non-member Carol gets 200 on JWT-only & JWT+HMAC ?download=1
	_ = baseSt.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_pub_open",
		Name:             "Open Public",
		OwnerUID:         "u_r6_alice",
		Kind:             models.GroupKindChannel,
		PublicUsername:   "r28_open_pub",
		PreHistoryHidden: false,
		ProtectContent:   false,
	})
	_ = baseSt.AddGroupMembers(ctx, "ch_i3_pub_open", []string{"u_r6_alice"})
	seedR28MediaFile(t, srv, baseSt, "f_i3_pub_open", "u_r6_alice", "image", "image/jpeg", "open.jpg")
	_ = baseSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_pub_open", ChannelID: "ch_i3_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_pub_open","url":"/api/v1/media/f_i3_pub_open"}`,
	})
	signedPubOpen := srv.signMediaURL("f_i3_pub_open", "")
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i3_pub_open?download=1", carolTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("Fix1 unprotected public JWT ?download=1 expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, signedPubOpen+"&dl=1", carolTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("Fix1 unprotected public JWT+HMAC ?dl=1 expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Fix2: GetSystemKV DB error on ?download=1/?dl=1 returns HTTP 503 with Cache-Control: no-store!
	failSt.failGetSystemKV.Store(true)
	for _, tc := range []struct {
		name string
		url  string
		tok  string
	}{
		{"kv_err_jwt", "/api/v1/media/f_i3_pub_open?download=1", carolTok},
		{"kv_err_jwt_hmac", signedPubOpen + "&dl=1", carolTok},
		{"kv_err_hmac_only", signedPubOpen + "&download=1", ""},
	} {
		rec := doReq(t, h, http.MethodGet, tc.url, tc.tok, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("Fix2 [%s] expected 503, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Fatalf("Fix2 [%s] expected Cache-Control: no-store, got %q", tc.name, cc)
		}
	}
	failSt.failGetSystemKV.Store(false)

	// 3. Fix2: JWT-only CanUserAccessMediaFile DB error returns HTTP 503 with Cache-Control: no-store!
	failSt.failCanAccessMedia.Store(true)
	recAccess := doReq(t, h, http.MethodGet, "/api/v1/media/f_i3_pub_open", carolTok, nil)
	failSt.failCanAccessMedia.Store(false)
	if recAccess.Code != http.StatusServiceUnavailable {
		t.Fatalf("Fix2 JWT-only CanUserAccessMediaFile DB err expected 503, got %d: %s", recAccess.Code, recAccess.Body.String())
	}
	if cc := recAccess.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Fix2 JWT-only CanUserAccessMediaFile DB err expected Cache-Control: no-store, got %q", cc)
	}
}

func TestRound28_Iter3_SRV16_EmailAdjacencyBareDomainURLs(t *testing.T) {
	srv, st, _, _, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	const gid = "g_i3_bare_urls"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 gid,
		Name:                    "Strict No Links",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_post", ChannelID: gid, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"post"}`,
	})

	// Clean inputs MUST still return 200!
	cleanInputs := []string{
		"contact user@example.com",
		"reach first.last@sub.example.com",
		"email first.last+tag@example.com",
		"hello clean v4.6.19",
		"see report.pdf",
		"price is 3.14",
	}
	var seedMsgID string
	for i, txt := range cleanInputs {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2,
			"payload": map[string]any{"type": 1, "text": txt},
		})
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("Fix3 clean input %q expected 200, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if i == 0 {
			var out struct {
				Message struct {
					MessageID string `json:"message_id"`
				} `json:"message"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			seedMsgID = out.Message.MessageID
		}
	}

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	schedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": 1, "text": "clean scheduled"},
	})
	if schedRec.Code != http.StatusCreated && schedRec.Code != http.StatusOK {
		t.Fatalf("seed scheduled failed: %d %s", schedRec.Code, schedRec.Body.String())
	}
	var schedOut struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(schedRec.Body.Bytes(), &schedOut)

	// Adversarial @-preceded CJK / punctuated / ASCII-delimited bare-domain URLs MUST fail 403 everywhere!
	attackURLs := []string{
		"找@bob看evil.com/path",
		"找@bot，看evil.com/path",
		"联系a@b.com，请访问evil.com/login",
		"问@admin：evil.com",
		"a@b，evil.com/phish",
		"a@b.com。evil.com",
		"a@b:evil.com/path",
		"hi@me!evil.com/login",
		"foo@bar!evil.com",
		"EVIL.COM:8080/path?q=1#frag",
	}
	for _, txt := range attackURLs {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 send %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "send_at": sendAt, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 schedule %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"message_id": seedMsgID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 edit-sent %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"scheduled_id": schedOut.Scheduled.ID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 edit-sched %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+gid+"/posts/m_i3_post/comments", bobTok, map[string]any{
			"text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 comment %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": gid, "channel_type": 2}},
			"messages": []map[string]any{{"msg_type": models.MsgTypeText, "text": txt}},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 forward %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
	}

	// DispatchDueScheduled MUST also block a pre-seeded due message containing "找@bob看evil.com/path"!
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          "sched_i3_bare_dispatch",
		OwnerUID:    "u_r6_bob",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		PayloadJSON: `{"type":1,"text":"找@bob看evil.com/path"}`,
		SendAt:      time.Now().Add(-1 * time.Minute),
		Status:      "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("Fix3 DispatchDueScheduled expected 0 dispatched for bare-domain URL, got %d", n)
	}
	smAfter, _ := st.GetScheduledMessage(ctx, "sched_i3_bare_dispatch")
	if smAfter == nil || smAfter.Status != "failed" {
		t.Fatalf("Fix3 DispatchDueScheduled expected status='failed', got %+v", smAfter)
	}
}

func TestRound28_Iter3_SRV17_SRV15_OSSBareURL_NonGIFTypes_AndRawForwardKind(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	seedR28MediaFile(t, srv, st, "f_i3_png", "u_r6_alice", "file", "image/png", "orig.png")
	seedR28MediaFile(t, srv, st, "f_i3_pdf", "u_r6_alice", "file", "application/pdf", "doc.pdf")
	seedR28MediaFile(t, srv, st, "f_i3_jpg", "u_r6_alice", "image", "image/jpeg", "photo.jpg")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i3_edit_target",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"editable"}`,
	})

	// Part A (Fix4): /oss-media/<storageKey> and bare file_id in url MUST resolve authoritative PNG and fail 403!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowDiceGames = false
	sys.Features.AllowCreatePoll = false
	sys.Features.AllowTodoLists = false
	_ = st.UpdateSettings(ctx, sys)

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name   string
		rawURL string
	}{
		{"oss_media_url", "/oss-media/f_i3_png.bin"},
		{"bare_file_id_url", "f_i3_png"},
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeFile, "url": tc.rawURL, "mime_type": "image/gif", "is_gif": true, "is_animated": true, "kind": "gif"},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 send [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
			"payload": map[string]any{"type": models.MsgTypeFile, "url": tc.rawURL, "mime_type": "image/gif", "is_gif": true},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 schedule [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
			"message_id": "m_i3_edit_target", "new_text": "spoof",
			"url": tc.rawURL, "msg_type": models.MsgTypeFile, "mime_type": "image/gif", "is_gif": true,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 edit [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{{"msg_type": models.MsgTypeFile, "url": tc.rawURL, "mime_type": "image/gif", "is_gif": true}},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 forward [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		smID := "sched_i3_oss_" + tc.name
		pBytes, _ := json.Marshal(map[string]any{
			"type": models.MsgTypeFile, "url": tc.rawURL, "mime_type": "image/gif", "is_gif": true, "is_animated": true,
		})
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: smID, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pBytes), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Fix4 DispatchDueScheduled [%s] expected 0 dispatched, got %d", tc.name, n)
		}
	}

	// Part B (Fix4): Non-GIF types (MsgTypeAlbum, MsgTypeDice, MsgTypePoll, MsgTypeTodoList) with is_gif=true MUST fail 403!
	nonGIFPayloads := []struct {
		name    string
		msgType int
		payload map[string]any
		fwdMsg  map[string]any
	}{
		{
			name:    "album_is_gif",
			msgType: models.MsgTypeAlbum,
			payload: map[string]any{
				"type": models.MsgTypeAlbum, "is_gif": true, "is_original": true,
				"items": []any{map[string]any{"type": models.MsgTypeImage, "file_id": "f_i3_jpg", "url": "/api/v1/media/f_i3_jpg"}},
			},
			fwdMsg: map[string]any{"msg_type": models.MsgTypeAlbum, "is_gif": true, "is_original": true},
		},
		{
			name:    "dice_is_gif",
			msgType: models.MsgTypeDice,
			payload: map[string]any{"type": models.MsgTypeDice, "emoji": "🎲", "is_gif": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeDice, "is_gif": true},
		},
		{
			name:    "poll_is_gif",
			msgType: models.MsgTypePoll,
			payload: map[string]any{"type": models.MsgTypePoll, "text": "Vote?", "is_gif": true, "is_animated": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypePoll, "text": "Vote?", "is_gif": true},
		},
		{
			name:    "todo_is_gif",
			msgType: models.MsgTypeTodoList,
			payload: map[string]any{"type": models.MsgTypeTodoList, "text": "List", "is_gif": true, "kind": "gif"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeTodoList, "text": "List", "is_gif": true},
		},
	}
	for _, tc := range nonGIFPayloads {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 send [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 schedule [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.fwdMsg},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix4 forward [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		pBytes, _ := json.Marshal(tc.payload)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: "sched_i3_ng_" + tc.name, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pBytes), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Fix4 DispatchDueScheduled [%s] expected 0 dispatched, got %d", tc.name, n)
		}
	}

	// Verify spoofed is_gif / is_animated stripped when allowed type sends (e.g. MsgTypeDice with allow_dice_games=true).
	sys.Features.AllowDiceGames = true
	_ = st.UpdateSettings(ctx, sys)
	diceRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeDice, "emoji": "🎲", "is_gif": true, "is_animated": true},
	})
	if diceRec.Code != http.StatusOK {
		t.Fatalf("Fix4 allowed dice send expected 200, got %d: %s", diceRec.Code, diceRec.Body.String())
	}
	if strings.Contains(diceRec.Body.String(), `"is_gif":true`) || strings.Contains(diceRec.Body.String(), `"is_animated":true`) {
		t.Fatalf("Fix4 spoofed is_gif/is_animated should be stripped on non-GIF message: %s", diceRec.Body.String())
	}

	// Part C (Fix5): Raw forward of PDF or Kind:"file" PNG as MsgTypeImage (2) MUST be rejected by validatePayloadMediaKindCompatibility!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendOriginalImage = false
	_ = st.UpdateSettings(ctx, sys)

	for _, tc := range []struct {
		name string
		msg  map[string]any
	}{
		{"pdf_by_file_id", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i3_pdf"}},
		{"pdf_by_oss_url", map[string]any{"msg_type": models.MsgTypeImage, "url": "/oss-media/f_i3_pdf.bin"}},
		{"png_kind_file_by_id", map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i3_png"}},
		{"png_kind_file_bare_url", map[string]any{"msg_type": models.MsgTypeImage, "url": "f_i3_png"}},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.msg},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Fix5 raw forward [%s] expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Fake builtin_gif_id + external URL MUST NOT bypass allow_send_image=false / allow_send_file=false!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "url": "https://evil.example/secret.pdf", "builtin_gif_id": "ok_pulse", "is_gif": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix4 fake builtin_gif_id + external URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "nonexistent_gif_id", "is_gif": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix4 unknown builtin_gif_id expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// Genuine built-in catalog GIF still succeeds under allow_stickers_and_gif=true!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "ok_pulse", "url": "/api/v1/gifs/builtin/ok_pulse.gif", "is_gif": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix4 genuine built-in GIF expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Legitimate JPEG raw forward as MsgTypeImage still succeeds 200!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeImage, "file_id": "f_i3_jpg"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix5 legitimate JPEG raw forward expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_Iter4_SRV16_BareAtNonDNSAndPathURLs(t *testing.T) {
	srv, st, _, _, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	const gid = "g_i4_nolinks"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 gid,
		Name:                    "Strict No Links I4",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i4_post", ChannelID: gid, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"post"}`,
	})

	// Benign inputs MUST continue returning 200!
	cleanInputs := []string{
		"user@example.com",
		"first.last@sub.example.com",
		"first.last+tag@example.com",
		"hello clean v4.6.19",
		"see report.pdf",
		"price is 3.14",
	}
	var seedMsgID string
	for i, txt := range cleanInputs {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2,
			"payload": map[string]any{"type": 1, "text": txt},
		})
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("FixA clean input %q expected 200, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if i == 0 {
			var out struct {
				Message struct {
					MessageID string `json:"message_id"`
				} `json:"message"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			seedMsgID = out.Message.MessageID
		}
	}

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
	schedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": 1, "text": "clean sched i4"},
	})
	if schedRec.Code != http.StatusCreated && schedRec.Code != http.StatusOK {
		t.Fatalf("seed scheduled failed: %d %s", schedRec.Code, schedRec.Body.String())
	}
	var schedOut struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(schedRec.Body.Bytes(), &schedOut)

	// Adversarial bare-@, non-DNS email-domain chars (+, %), and userinfo+path/port URLs MUST fail 403 across all 7 REST paths!
	attacks := []string{
		"@evil.com/path",
		"click @evil.com/path",
		"点@evil.com/login",
		"a@b+evil.com/path",
		"a@b%evil.com/path",
		"user@evil.com/login",
		"@evil.com",
		"user@evil.com:8080",
	}
	for i, txt := range attacks {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA send %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
			"channel_id": gid, "channel_type": 2, "send_at": sendAt, "payload": map[string]any{"type": 1, "text": txt},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA schedule %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"message_id": seedMsgID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA edit-sent %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"scheduled_id": schedOut.Scheduled.ID, "new_text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA edit-sched %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+gid+"/posts/m_i4_post/comments", bobTok, map[string]any{
			"text": txt,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA comment %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": gid, "channel_type": 2}},
			"messages": []map[string]any{{"msg_type": models.MsgTypeText, "text": txt}},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixA forward-raw %q expected 403, got %d: %s", txt, rec.Code, rec.Body.String())
		}
		pRaw, _ := json.Marshal(map[string]any{"type": models.MsgTypeText, "text": txt})
		sid := fmt.Sprintf("sched_i4_srv16_%d", i)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: "u_r6_bob", ChannelID: gid, ChannelType: models.ChannelTypeGroup,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("FixA DispatchDueScheduled %q expected 0 dispatched, got %d", txt, n)
		}
		smAfter, _ := st.GetScheduledMessage(ctx, sid)
		if smAfter == nil || smAfter.Status != "failed" {
			t.Fatalf("FixA DispatchDueScheduled %q expected status='failed', got %+v", txt, smAfter)
		}
	}
}

func TestRound28_Iter4_BuiltinGIFAndSecondaryMediaHardening(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	// Seed Alice's uploaded PNG & PDF on disk + store.
	seedR28MediaFile(t, srv, st, "f_i4_png", "u_r6_alice", "file", "image/png", "secret.png")
	seedR28MediaFile(t, srv, st, "f_i4_pdf", "u_r6_alice", "file", "application/pdf", "secret.pdf")

	sendAt := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)

	// --- Part 1: allow_stickers_and_gif = false MUST block ALL builtin_gif_id & /api/v1/gifs/builtin/ vectors ---
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = false
	sys.Features.AllowSendVoice = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowForwardMessages = true
	sys.Features.AllowScheduledMessages = true
	_ = st.UpdateSettings(ctx, sys)

	gifDisabledVectors := []struct {
		name    string
		payload map[string]any
		fwdMsg  map[string]any
	}{
		{
			name:    "voice_with_builtin_gif_id",
			payload: map[string]any{"type": models.MsgTypeVoice, "builtin_gif_id": "builtin_ok_pulse"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeVoice, "builtin_gif_id": "builtin_ok_pulse"},
		},
		{
			name:    "file_with_builtin_gif_id_and_ext_url",
			payload: map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "builtin_ok_pulse", "url": "https://example.com/a"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "builtin_gif_id": "builtin_ok_pulse", "url": "https://example.com/a"},
		},
		{
			name:    "img_builtin_url_plus_dummy_media_url",
			payload: map[string]any{"type": models.MsgTypeImage, "url": "/api/v1/gifs/builtin/ok_pulse.gif", "media_url": "https://example.com/dummy"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeImage, "media_url": "/api/v1/gifs/builtin/ok_pulse.gif", "url": "https://example.com/dummy"},
		},
		{
			name:    "img_absolute_builtin_url",
			payload: map[string]any{"type": models.MsgTypeImage, "url": "https://im.example.com/api/v1/gifs/builtin/ok_pulse.gif"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeImage, "url": "https://im.example.com/api/v1/gifs/builtin/ok_pulse.gif"},
		},
	}
	for _, tc := range gifDisabledVectors {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixB send [%s] expected 403 when allow_stickers_and_gif=false, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixB schedule [%s] expected 403 when allow_stickers_and_gif=false, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.fwdMsg},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixB forward [%s] expected 403 when allow_stickers_and_gif=false, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		pRaw, _ := json.Marshal(tc.payload)
		sid := "sched_i4_gifoff_" + tc.name
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("FixB DispatchDueScheduled [%s] expected 0 dispatched, got %d", tc.name, n)
		}
		smAfter, _ := st.GetScheduledMessage(ctx, sid)
		if smAfter == nil || smAfter.Status != "failed" {
			t.Fatalf("FixB DispatchDueScheduled [%s] expected failed, got %+v", tc.name, smAfter)
		}
	}

	// --- Part 2: When allow_stickers_and_gif=true & allow_send_voice=true, non-GIF MsgTypeVoice MUST strip builtin_gif_id! ---
	sys.Features.AllowStickersAndGIF = true
	_ = st.UpdateSettings(ctx, sys)
	voiceRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeVoice, "builtin_gif_id": "builtin_ok_pulse"},
	})
	if voiceRec.Code != http.StatusOK {
		t.Fatalf("FixB allowed voice expected 200, got %d: %s", voiceRec.Code, voiceRec.Body.String())
	}
	if strings.Contains(voiceRec.Body.String(), `"builtin_gif_id"`) {
		t.Fatalf("FixB non-GIF payload MUST strip builtin_gif_id: %s", voiceRec.Body.String())
	}

	// --- Part 3: handleCreateScheduledMessage MUST persist is_animated=true on genuine built-in GIF ---
	schedGIFRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "builtin_ok_pulse", "url": "/api/v1/gifs/builtin/ok_pulse.gif"},
	})
	if schedGIFRec.Code != http.StatusCreated {
		t.Fatalf("FixB genuine scheduled built-in GIF expected 201, got %d: %s", schedGIFRec.Code, schedGIFRec.Body.String())
	}
	if !strings.Contains(schedGIFRec.Body.String(), `\"is_animated\":true`) && !strings.Contains(schedGIFRec.Body.String(), `"is_animated":true`) {
		t.Fatalf("FixB scheduled built-in GIF must set is_animated=true: %s", schedGIFRec.Body.String())
	}

	// --- Part 4: Secondary media smuggling with builtin_gif_id MUST fail 403 when image/file/video flags are false! ---
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	_ = st.UpdateSettings(ctx, sys)

	smuggleVectors := []struct {
		name    string
		payload map[string]any
		fwdMsg  map[string]any
	}{
		{
			name:    "thumb_url_png",
			payload: map[string]any{"type": models.MsgTypeImage, "builtin_gif_id": "laugh_wave", "thumb_url": "/api/v1/media/f_i4_png"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeImage, "url": "/api/v1/gifs/builtin/laugh_wave.gif", "thumb_url": "/api/v1/media/f_i4_png"},
		},
		{
			name:    "thumb_file_id_png",
			payload: map[string]any{"type": models.MsgTypeImage, "builtin_gif_id": "laugh_wave", "thumb_file_id": "f_i4_png"},
		},
		{
			name:    "video_file_id_pdf",
			payload: map[string]any{"type": models.MsgTypeImage, "builtin_gif_id": "laugh_wave", "video_file_id": "f_i4_pdf"},
		},
		{
			name:    "display_url_png",
			payload: map[string]any{"type": models.MsgTypeImage, "builtin_gif_id": "laugh_wave", "display_url": "/api/v1/media/f_i4_png"},
		},
		{
			name:    "preview_url_pdf",
			payload: map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "laugh_wave", "preview_url": "/api/v1/media/f_i4_pdf"},
		},
	}
	for _, tc := range smuggleVectors {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixB smuggle send [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("FixB smuggle schedule [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if tc.fwdMsg != nil {
			if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
				"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
				"messages": []map[string]any{tc.fwdMsg},
			}); rec.Code != http.StatusForbidden {
				t.Fatalf("FixB smuggle forward [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		}
		pRaw, _ := json.Marshal(tc.payload)
		sid := "sched_i4_smuggle_" + tc.name
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("FixB smuggle DispatchDueScheduled [%s] expected 0 dispatched, got %d", tc.name, n)
		}
	}

	// Bob MUST still get 403 when requesting Alice's non-shared PNG/PDF!
	if dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i4_png", bobTok, nil); dlRec.Code != http.StatusForbidden {
		t.Fatalf("FixB Bob should NOT access smuggled PNG, got %d", dlRec.Code)
	}
	if dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i4_pdf", bobTok, nil); dlRec.Code != http.StatusForbidden {
		t.Fatalf("FixB Bob should NOT access smuggled PDF, got %d", dlRec.Code)
	}

	// Positive control: genuine Web A built-in GIF (with builtin thumb_url & poster_url) STILL passes 200!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{
			"type": models.MsgTypeVideoNote, "kind": "gif", "is_gif": true, "is_animated": true,
			"url":        "/api/v1/gifs/builtin/ok_pulse.gif",
			"thumb_url":  "/api/v1/gifs/builtin/ok_pulse.gif",
			"poster_url": "/api/v1/gifs/builtin/ok_pulse.gif",
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("FixB genuine Web A built-in GIF expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_Iter5_Fixes1_2_3_5_QueryFragmentCrossFieldEditSendGifsAndStrictVideoGIF(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	// Seed real media files on disk for Alice (PNG, PDF, genuine image/gif, genuine MP4 GIF, regular video/mp4).
	seedDiskFile := func(fid, kind, name, mimeStr string, body []byte) {
		t.Helper()
		p := filepath.Join(srv.cfg.MediaDir, fid+"_"+name)
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		if err := st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_r6_alice", Kind: kind, FileName: name,
			MimeType: mimeStr, SizeBytes: int64(len(body)), StorageKey: filepath.Base(p), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("SaveMediaFile(%s): %v", fid, err)
		}
	}
	seedDiskFile("f_i5_png", "image", "secret.png", "image/png", []byte("\x89PNG\r\n\x1a\nSECRET-PNG-I5"))
	seedDiskFile("f_i5_pdf", "file", "secret.pdf", "application/pdf", []byte("%PDF-1.4\nSECRET-PDF-I5"))
	seedDiskFile("f_i5_gif", "gif", "real.gif", "image/gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	seedDiskFile("f_i5_mp4gif", "gif", "anim.mp4", "video/mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	seedDiskFile("f_i5_regvid", "video", "clip.mp4", "video/mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))

	// Seed a baseline sent DM message for Alice so we can test edit-sent.
	sentRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "base for i5 edit"},
	})
	if sentRec.Code != http.StatusOK {
		t.Fatalf("seed base DM failed: %d %s", sentRec.Code, sentRec.Body.String())
	}
	var sentResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(sentRec.Body.Bytes(), &sentResp)
	if sentResp.Message.MessageID == "" {
		t.Fatalf("seed base DM returned empty message_id: %s", sentRec.Body.String())
	}

	sendAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	// --- Fix 1: Query/Fragment /api/v1/media/<fid> smuggling through isKnownBuiltinGIFURL MUST fail across ALL 5 REST paths ---
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	_ = st.UpdateSettings(ctx, sys)

	qSmugPNG := "/api/v1/gifs/builtin/laugh_wave.gif?/api/v1/media/f_i5_png"
	hSmugPDF := "/api/v1/gifs/builtin/laugh_wave.gif#/api/v1/media/f_i5_pdf"

	// 1a. send
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "builtin_gif_id": "laugh_wave", "thumb_url": qSmugPNG},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix1 send query-smuggle expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// 1b. schedule
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeFile, "builtin_gif_id": "laugh_wave", "poster_url": hSmugPDF},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix1 schedule fragment-smuggle expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// 1c. DispatchDueScheduled
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sched_i5_qsmug", OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":3,"builtin_gif_id":"laugh_wave","is_animated":true,"poster_url":"` + hSmugPDF + `"}`,
		SendAt:      time.Now().Add(-1 * time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("Fix1 DispatchDueScheduled fragment-smuggle expected 0, got %d", n)
	}
	// 1d. edit-sent
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": sentResp.Message.MessageID, "new_text": "smug",
		"msg_type": models.MsgTypeImage, "url": "/api/v1/gifs/builtin/laugh_wave.gif", "thumb_url": qSmugPNG,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix1 edit-sent query-smuggle expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// 1e. forward-raw
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeFile, "url": "/api/v1/gifs/builtin/laugh_wave.gif", "thumb_url": hSmugPDF}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix1 forward-raw fragment-smuggle expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1f. Encoded / dot-segment built-in GIF paths detected by containsBuiltinGIFURLPath!
	for _, evasiveURL := range []string{
		"/api/v1/gifs/%62uiltin/ok_pulse.gif",
		"/api/v1/gifs/./builtin/ok_pulse.gif",
		"https://im.example.com/api/v1/gifs/x/../builtin/ok_pulse.gif",
	} {
		if !containsBuiltinGIFURLPath(evasiveURL) {
			t.Fatalf("Fix1 containsBuiltinGIFURLPath(%q) = false, want true", evasiveURL)
		}
	}

	// --- Fix 2: Cross-field uploaded GIF file_id + unrelated media_file_id/media_url & map-typed attachments ---
	crossVectors := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "gif_plus_media_file_id_png",
			payload: map[string]any{"type": models.MsgTypeImage, "file_id": "f_i5_gif", "media_file_id": "f_i5_png", "media_url": "/api/v1/media/f_i5_png"},
		},
		{
			name:    "gif_plus_media_file_id_pdf",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i5_gif", "media_file_id": "f_i5_pdf", "media_url": "/api/v1/media/f_i5_pdf"},
		},
		{
			name:    "gif_url_plus_media_url_pdf",
			payload: map[string]any{"type": models.MsgTypeFile, "url": "/api/v1/media/f_i5_gif", "media_url": "/api/v1/media/f_i5_pdf"},
		},
		{
			name:    "gif_plus_bare_media_url_png",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i5_gif", "media_url": "f_i5_png"},
		},
		{
			name:    "gif_plus_map_attachments",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i5_gif", "attachments": map[string]any{"file_id": "f_i5_pdf"}},
		},
	}
	for _, tc := range crossVectors {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
			t.Fatalf("Fix2 send [%s] expected 403/400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
			t.Fatalf("Fix2 schedule [%s] expected 403/400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		pRaw, _ := json.Marshal(tc.payload)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: "sched_i5_" + tc.name, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Fix2 DispatchDueScheduled [%s] expected 0, got %d", tc.name, n)
		}
	}

	// Even if allow_send_file=true (while allow_send_image=false), file_id=gif + media_file_id=png MUST return 403!
	sys.Features.AllowSendFile = true
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i5_gif", "media_file_id": "f_i5_png", "media_url": "/api/v1/media/f_i5_png"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix2 send file=true image=false gif+media_file_id(png) expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	sys.Features.AllowSendFile = false
	_ = st.UpdateSettings(ctx, sys)

	// Bob MUST still get 403 downloading Alice's unshared secret PNG and PDF!
	if dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i5_png", bobTok, nil); dlRec.Code != http.StatusForbidden {
		t.Fatalf("Fix1/2 Bob must get 403 on f_i5_png, got %d", dlRec.Code)
	}
	if dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i5_pdf", bobTok, nil); dlRec.Code != http.StatusForbidden {
		t.Fatalf("Fix1/2 Bob must get 403 on f_i5_pdf, got %d", dlRec.Code)
	}

	// --- Fix 5 (REST parity): Regular video (Kind=video, video/mp4) CANNOT be laundered as GIF, while Kind=gif video/mp4 succeeds! ---
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeVideoNote, "file_id": "f_i5_regvid", "kind": "gif", "is_gif": true, "is_animated": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix5 REST regular video with kind=gif expected 403 when allow_send_video=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeVideoNote, "file_id": "f_i5_mp4gif", "kind": "gif", "is_gif": true, "is_animated": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix5 REST genuine MP4 GIF (Kind=gif) expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// --- Fix 3: handleEditMessage (sent & scheduled) MUST enforce group send_gifs=true ban when !isGIF && hasBuiltinGIFRef ---
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	_ = st.UpdateSettings(ctx, sys)

	const grpNoGifs = "g_i5_nogifs"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoGifs, Name: "NoGIFsGroup", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_gifs":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoGifs, []string{"u_r6_alice", "u_r6_bob"})

	// Non-admin Bob sends a plain text message and schedules a plain text message in g_i5_nogifs.
	grpSentRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "hello group"},
	})
	if grpSentRec.Code != http.StatusOK {
		t.Fatalf("Fix3 seed group sent message failed: %d %s", grpSentRec.Code, grpSentRec.Body.String())
	}
	var grpSentResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(grpSentRec.Body.Bytes(), &grpSentResp)
	if grpSentResp.Message.MessageID == "" {
		t.Fatalf("Fix3 seed group sent message returned empty message_id: %s", grpSentRec.Body.String())
	}

	grpSchedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "hello sched"},
	})
	if grpSchedRec.Code != http.StatusCreated && grpSchedRec.Code != http.StatusOK {
		t.Fatalf("Fix3 seed group sched message failed: %d %s", grpSchedRec.Code, grpSchedRec.Body.String())
	}
	var grpSchedResp struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(grpSchedRec.Body.Bytes(), &grpSchedResp)

	editCases := []struct {
		name string
		url  string
		th   string
	}{
		{"relative_builtin_with_dummy_thumb", "/api/v1/gifs/builtin/ok_pulse.gif", "https://example.com/dummy"},
		{"absolute_builtin_url", "https://im.example.com/api/v1/gifs/builtin/ok_pulse.gif", ""},
	}
	for _, tc := range editCases {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"message_id": grpSentResp.Message.MessageID, "new_text": "",
			"msg_type": models.MsgTypeImage, "url": tc.url, "thumb_url": tc.th,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 edit-sent [%s] in send_gifs=true group expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"scheduled_id": grpSchedResp.Scheduled.ID, "new_text": "",
			"msg_type": models.MsgTypeImage, "url": tc.url, "thumb_url": tc.th,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix3 edit-sched [%s] in send_gifs=true group expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestRound28_Iter6_SecondaryMediaExternalURLAndPatchScheduled(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	seedDiskFile := func(fid, kind, name, mimeStr string, body []byte) {
		t.Helper()
		p := filepath.Join(srv.cfg.MediaDir, fid+"_"+name)
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		if err := st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_r6_alice", Kind: kind, FileName: name,
			MimeType: mimeStr, SizeBytes: int64(len(body)), StorageKey: filepath.Base(p), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("SaveMediaFile(%s): %v", fid, err)
		}
	}
	seedDiskFile("f_i6_png", "image", "secret.png", "image/png", []byte("\x89PNG\r\n\x1a\nSECRET-PNG-I6"))
	seedDiskFile("f_i6_jpg", "image", "photo.jpg", "image/jpeg", []byte("\xff\xd8\xff\xe0SECRET-JPG-I6"))
	seedDiskFile("f_i6_pdf", "file", "secret.pdf", "application/pdf", []byte("%PDF-1.4\nSECRET-PDF-I6"))
	seedDiskFile("f_i6_gif", "gif", "real.gif", "image/gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	seedDiskFile("f_i6_mp4", "video", "secret.mp4", "video/mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	seedDiskFile("f_i6_vn", "video_note", "round.mp4", "video/mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))

	// Seed baseline sent DM & pending scheduled DM for Alice so we can test edit-sent, edit-sched, PATCH /scheduled/{id}.
	sendAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	sentRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "i6 base dm"},
	})
	if sentRec.Code != http.StatusOK {
		t.Fatalf("seed base DM failed: %d %s", sentRec.Code, sentRec.Body.String())
	}
	var sentResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(sentRec.Body.Bytes(), &sentResp)

	schedBaseRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "i6 base sched"},
	})
	if schedBaseRec.Code != http.StatusCreated && schedBaseRec.Code != http.StatusOK {
		t.Fatalf("seed base sched failed: %d %s", schedBaseRec.Code, schedBaseRec.Body.String())
	}
	var schedBaseResp struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(schedBaseRec.Body.Bytes(), &schedBaseResp)

	// --- Root Fix 2: extractMediaFileIDFromURLAPI MUST strip ?/# before /api/v1/media/ ---
	if got := extractMediaFileIDFromURLAPI("https://evil.example/x.png?/api/v1/media/f_i6_gif"); got != "" {
		t.Fatalf("extractMediaFileIDFromURLAPI query smuggle returned %q, want empty", got)
	}
	if got := extractMediaFileIDFromURLAPI("https://evil.example/x.png#/api/v1/media/f_i6_gif"); got != "" {
		t.Fatalf("extractMediaFileIDFromURLAPI fragment smuggle returned %q, want empty", got)
	}
	if got := extractMediaFileIDFromURLAPI("/api/v1/media/f_i6_gif?exp=999999&sig=abc"); got != "f_i6_gif" {
		t.Fatalf("extractMediaFileIDFromURLAPI signed URL returned %q, want f_i6_gif", got)
	}
	if got := extractMediaFileIDFromURLAPI("/api/v1/media/f_i6_gif/poster?exp=999999&sig=abc"); got != "f_i6_gif" {
		t.Fatalf("extractMediaFileIDFromURLAPI signed poster URL returned %q, want f_i6_gif", got)
	}

	// --- Root Fix 1A: Secondary media smuggling under allow_send_file=true & allow_send_image=false & allow_send_video=false ---
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowDiceGames = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	_ = st.UpdateSettings(ctx, sys)

	smugglePayloads := []struct {
		name    string
		payload map[string]any
		fwdMsg  map[string]any
	}{
		{
			name:    "file_gif_plus_media_file_id_png",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "media_file_id": "f_i6_png", "media_url": "/api/v1/media/f_i6_png"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "media_url": "/api/v1/media/f_i6_png"},
		},
		{
			name:    "file_gif_plus_thumb_url_png",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_png"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_png"},
		},
		{
			name:    "file_gif_plus_poster_url_png",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "poster_url": "/api/v1/media/f_i6_png"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_png"},
		},
		{
			name:    "file_gif_plus_video_file_id_mp4",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "video_file_id": "f_i6_mp4"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_mp4"},
		},
		{
			name:    "file_gif_plus_items_png",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "items": []any{map[string]any{"file_id": "f_i6_png"}}},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_png"},
		},
		{
			name:    "file_gif_plus_items_mp4",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "items": []any{map[string]any{"url": "/api/v1/media/f_i6_mp4"}}},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "thumb_url": "/api/v1/media/f_i6_mp4"},
		},
		{
			name:    "file_pdf_plus_video_note",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_pdf", "media_file_id": "f_i6_vn"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_pdf", "thumb_url": "/api/v1/media/f_i6_vn"},
		},
		{
			name:    "dice_plus_png",
			payload: map[string]any{"type": models.MsgTypeDice, "emoji": "🎲", "file_id": "f_i6_png"},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeDice, "file_id": "f_i6_png"},
		},
	}

	for _, tc := range smugglePayloads {
		// 1. send
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 send [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		// 2. schedule
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 schedule [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		// 3. DispatchDueScheduled
		pRaw, _ := json.Marshal(tc.payload)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: "sched_i6_" + tc.name, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Iter6 DispatchDueScheduled [%s] expected 0, got %d", tc.name, n)
		}
		// 4. forward-raw
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.fwdMsg},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 forward-raw [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 5. edit-sent & edit-sched & PATCH /scheduled/{id} with file_id=gif + thumb_url=png/poster_url=mp4 -> MUST return 403!
	for _, tc := range []struct {
		name string
		key  string
		val  string
	}{
		{"thumb_url_png", "thumb_url", "/api/v1/media/f_i6_png"},
		{"poster_url_mp4", "poster_url", "/api/v1/media/f_i6_mp4"},
		{"preview_url_png", "preview_url", "/api/v1/media/f_i6_png"},
	} {
		editBody := map[string]any{
			"message_id": sentResp.Message.MessageID, "new_text": "",
			"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", tc.key: tc.val,
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, editBody); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 edit-sent [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		patchBody := map[string]any{
			"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", tc.key: tc.val},
		}
		if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+schedBaseResp.Scheduled.ID, aliceTok, patchBody); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 PATCH /scheduled [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Dice + PDF when allow_send_file=false MUST also be blocked 403!
	sys.Features.AllowSendFile = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeDice, "emoji": "🎲", "media_file_id": "f_i6_pdf"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter6 dice+pdf when allow_send_file=false expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob MUST still get 403 downloading all of Alice's unshared PNG/MP4/PDF/VN files!
	for _, fid := range []string{"f_i6_png", "f_i6_mp4", "f_i6_pdf", "f_i6_vn"} {
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, bobTok, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 Bob must get 403 on unshared %s, got %d", fid, rec.Code)
		}
	}

	// --- Root Fix 1B + 2: External URL paired with uploaded GIF file_id & query-smuggled URL MUST return 403 ---
	extGIFPayloads := []struct {
		name    string
		payload map[string]any
		fwdMsg  map[string]any
	}{
		{
			name:    "gif_fid_plus_ext_url_image",
			payload: map[string]any{"type": models.MsgTypeImage, "file_id": "f_i6_gif", "url": "https://evil.example/secret.png", "is_animated": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeImage, "file_id": "f_i6_gif", "url": "https://evil.example/secret.png", "is_animated": true},
		},
		{
			name:    "gif_fid_plus_ext_url_file",
			payload: map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "url": "https://evil.example/secret.pdf", "is_animated": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "file_id": "f_i6_gif", "url": "https://evil.example/secret.pdf", "is_animated": true},
		},
		{
			name:    "query_smuggled_gif_url",
			payload: map[string]any{"type": models.MsgTypeImage, "url": "https://evil.example/x.png?/api/v1/media/f_i6_gif", "is_animated": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeImage, "url": "https://evil.example/x.png?/api/v1/media/f_i6_gif", "is_animated": true},
		},
		{
			name:    "fragment_smuggled_gif_url",
			payload: map[string]any{"type": models.MsgTypeFile, "url": "https://evil.example/x.pdf#/api/v1/media/f_i6_gif", "is_animated": true},
			fwdMsg:  map[string]any{"msg_type": models.MsgTypeFile, "url": "https://evil.example/x.pdf#/api/v1/media/f_i6_gif", "is_animated": true},
		},
	}
	for _, tc := range extGIFPayloads {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 extGIF send [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 extGIF schedule [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		pRaw, _ := json.Marshal(tc.payload)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: "sched_i6_ext_" + tc.name, OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
			PayloadJSON: string(pRaw), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Iter6 extGIF DispatchDueScheduled [%s] expected 0, got %d", tc.name, n)
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
			"messages": []map[string]any{tc.fwdMsg},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 extGIF forward [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Positive control: genuine uploaded GIF with its own signed URL STILL succeeds 200 when allow_send_file=false & allow_send_image=false!
	signedGIFURL := srv.signMediaURL("f_i6_gif", "")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i6_gif", "url": signedGIFURL, "is_animated": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter6 positive control uploaded GIF with own signed URL expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Positive control: compressed MsgTypeAlbum photos STILL succeed 200 when allow_send_image=true && allow_send_original_image=false!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{
			"type": models.MsgTypeAlbum,
			"items": []any{
				map[string]any{"type": models.MsgTypeImage, "file_id": "f_i6_jpg", "url": "/api/v1/media/f_i6_jpg"},
			},
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter6 positive control compressed album expected 200 when allow_send_image=true & allow_send_original_image=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// --- Root Fix 5: PATCH /api/v1/scheduled/{id} group send_gifs=true & embed_links=true parity ---
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	_ = st.UpdateSettings(ctx, sys)

	const grpNoGifs = "g_i6_patch_nogifs"
	const grpNoLinks = "g_i6_patch_nolinks"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoGifs, Name: "NoGIFsPatch", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_gifs":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoGifs, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoLinks, Name: "NoLinksPatch", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoLinks, []string{"u_r6_alice", "u_r6_bob"})

	createGroupSched := func(tok, gid string) string {
		t.Helper()
		rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", tok, map[string]any{
			"channel_id": gid, "channel_type": 2, "send_at": sendAt,
			"payload": map[string]any{"type": models.MsgTypeText, "text": "clean sched"},
		})
		if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
			t.Fatalf("createGroupSched(%s) failed: %d %s", gid, rec.Code, rec.Body.String())
		}
		var out struct {
			Scheduled struct {
				ID string `json:"id"`
			} `json:"scheduled"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Scheduled.ID
	}

	bobNoGifSchedID := createGroupSched(bobTok, grpNoGifs)
	aliceNoGifSchedID := createGroupSched(aliceTok, grpNoGifs)
	bobNoLinkSchedID := createGroupSched(bobTok, grpNoLinks)

	for _, tc := range []struct {
		name string
		url  string
		th   string
	}{
		{"relative_builtin_dummy_thumb", "/api/v1/gifs/builtin/ok_pulse.gif", "https://example.com/dummy"},
		{"absolute_builtin_url", "https://im.example.com/api/v1/gifs/builtin/ok_pulse.gif", ""},
		{"encoded_builtin_dummy_thumb", "/api/v1/gifs/%62uiltin/ok_pulse.gif", "https://example.com/dummy"},
		{"dotseg_builtin_url", "/api/v1/gifs/./builtin/ok_pulse.gif", ""},
	} {
		rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+bobNoGifSchedID, bobTok, map[string]any{
			"payload": map[string]any{
				"type":      models.MsgTypeImage,
				"url":       tc.url,
				"thumb_url": tc.th,
				"text":      "try gif",
			},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 PATCH /scheduled send_gifs=true [%s] expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Group owner Alice positive control on PATCH /api/v1/scheduled/{id}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+aliceNoGifSchedID, aliceTok, map[string]any{
		"payload": map[string]any{
			"type": models.MsgTypeImage,
			"url":  "/api/v1/gifs/builtin/ok_pulse.gif",
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter6 PATCH /scheduled owner positive control expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Non-admin Bob in embed_links=true group MUST get 403 when PATCHing text to a link!
	for _, badText := range []string{"visit https://evil.com/phish", "找@bob看evil.com/path"} {
		if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+bobNoLinkSchedID, bobTok, map[string]any{
			"payload": map[string]any{"type": models.MsgTypeText, "text": badText},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter6 PATCH /scheduled embed_links=true (%q) expected 403, got %d: %s", badText, rec.Code, rec.Body.String())
		}
	}
	// Clean text PATCH in embed_links=true group STILL succeeds 200!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+bobNoLinkSchedID, bobTok, map[string]any{
		"payload": map[string]any{"type": models.MsgTypeText, "text": "clean updated message"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter6 PATCH /scheduled clean text expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_Iter7_UniversalInvariants_REST(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed Alice & Bob media files with real container headers on disk.
	seedBytes := func(fid, uid, kind, mimeStr, fname string, raw []byte) {
		t.Helper()
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      fid,
			UploaderUID: uid,
			Kind:        kind,
			FileName:    fname,
			MimeType:    mimeStr,
			SizeBytes:   int64(len(raw)),
			StorageKey:  fid + filepath.Ext(fname),
			CreatedAt:   time.Now(),
		})
		_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, fid+filepath.Ext(fname)), raw, 0o644)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\nITER7-SECRET-PNG")
	jpgBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-ITER7")
	pdfBytes := []byte("%PDF-1.4\nITER7-SECRET-PDF")
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")

	seedBytes("f_i7_png", "u_r6_alice", "image", "image/png", "secret.png", pngBytes)
	seedBytes("f_i7_origpng", "u_r6_alice", "file", "image/png", "orig.png", pngBytes)
	seedBytes("f_i7_mp4", "u_r6_alice", "video", "video/mp4", "clip.mp4", mp4Bytes)
	seedBytes("f_i7_pdf", "u_r6_alice", "file", "application/pdf", "doc.pdf", pdfBytes)
	seedBytes("f_i7_vn", "u_r6_alice", "video_note", "video/mp4", "round.mp4", mp4Bytes)
	seedBytes("f_i7_gif", "u_r6_alice", "gif", "image/gif", "anim.gif", gifBytes)
	seedBytes("f_i7_txt", "u_r6_alice", "file", "text/plain", "note.txt", []byte("hello"))
	seedBytes("f_i7_bob_gif", "u_r6_bob", "gif", "image/gif", "bob_anim.gif", gifBytes)
	seedBytes("f_i7_bob_mp4gif", "u_r6_bob", "gif", "video/mp4", "bob_anim.mp4", mp4Bytes)
	seedBytes("f_i7_bob_jpg", "u_r6_bob", "image", "image/jpeg", "bob_pic.jpg", jpgBytes)
	seedBytes("f_i7_bob_txt", "u_r6_bob", "file", "text/plain", "bob_note.txt", []byte("bob"))

	sendAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	// ==================== Invariant 1A: No MsgTypeText exemption & complete staleKey scrub ====================
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowVideoNotes = false
	_ = st.UpdateSettings(ctx, sys)

	textSmugglePayload := map[string]any{
		"type":             models.MsgTypeText,
		"text":             "smuggle",
		"attachments":      []any{map[string]any{"file_id": "f_i7_png"}},
		"media":            []any{map[string]any{"file_id": "f_i7_mp4"}},
		"avatar_url":       "/api/v1/media/f_i7_pdf",
		"avatar_video_url": "/api/v1/media/f_i7_vn",
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "payload": textSmugglePayload,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1A MsgTypeText smuggle send expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "send_at": sendAt, "payload": textSmugglePayload,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1A MsgTypeText smuggle schedule expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	rawSmuggle, _ := json.Marshal(textSmugglePayload)
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_i7_text_smuggle", OwnerUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(rawSmuggle), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("Iter7 Inv1A MsgTypeText smuggle DispatchDueScheduled expected 0, got %d", n)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeText, "text": "smuggle", "thumb_url": "/api/v1/media/f_i7_png"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1A MsgTypeText smuggle forward-raw expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_i7_saved_text_smuggle",
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_alice", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(rawSmuggle),
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"message_ids":         []string{"m_i7_saved_text_smuggle"},
		"target_channel_id":   "u_r6_bob",
		"target_channel_type": 1,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1A MsgTypeText smuggle forward message_ids expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Defense-in-depth Step 2: even if a legacy MsgTypeText audit row has stale attachments/media/avatar_url/avatar_video_url,
	// editing its media to a built-in GIF MUST wipe all 4 keys so Bob STILL gets 403 downloading them!
	legacyTextID := "m_i7_legacy_text_stale"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   legacyTextID,
		ChannelID:   auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(rawSmuggle),
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": legacyTextID,
		"new_text":   "gif edit",
		"msg_type":   models.MsgTypeFile,
		"url":        "/api/v1/gifs/builtin/ok_pulse.gif",
		"is_gif":     true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter7 Inv1A built-in GIF replacement edit expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	editedAudit, _ := st.GetAuditMessage(ctx, legacyTextID)
	var editedPM map[string]any
	_ = json.Unmarshal([]byte(editedAudit.PayloadJSON), &editedPM)
	for _, k := range []string{"attachments", "media", "avatar_url", "avatar_video_url"} {
		if _, exists := editedPM[k]; exists {
			t.Fatalf("Iter7 Inv1A staleKey scrub failed: key %q survived edit in %s", k, editedAudit.PayloadJSON)
		}
	}
	for _, fid := range []string{"f_i7_png", "f_i7_mp4", "f_i7_pdf", "f_i7_vn"} {
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, bobTok, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1A Bob download %s after staleKey scrub expected 403, got %d", fid, rec.Code)
		}
	}
	// Positive control: clean text send still returns 200!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "clean text"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter7 positive control clean MsgTypeText expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// ==================== Invariant 1B: Tight skipPrimaryID + Store-parity URL scan ====================
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = false
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	_ = st.UpdateSettings(ctx, sys)

	// Contract W1-4: MsgTypeVideoNote + round_message:true with regular Kind:"video" MP4 MUST be blocked 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeVideoNote, "file_id": "f_i7_mp4", "round_message": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1B W1-4 round_message+regvid expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// Store-parity secondary URL scan: path-prefixed & trailing-segment PNG inside MsgTypeFile MUST be blocked 403!
	for _, badThumb := range []string{"/foo/api/v1/media/f_i7_png", "/api/v1/media/f_i7_png/secret.png"} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i7_txt", "thumb_url": badThumb},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1B store-parity secondary URL (%q) expected 403, got %d: %s", badThumb, rec.Code, rec.Body.String())
		}
	}

	// ==================== Invariant 1C: Uploaded GIF + dummy thumb & secondary GIF in send_gifs=true group (ALL 7 REST paths) ====================
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	_ = st.UpdateSettings(ctx, sys)

	const grpNoGifs = "g_i7_nogifs"
	const grpNoPhotos = "g_i7_nophotos"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoGifs, Name: "Iter7 NoGIFs", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_gifs":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoGifs, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoPhotos, Name: "Iter7 NoPhotos", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_photos":true,"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoPhotos, []string{"u_r6_alice", "u_r6_bob"})

	// Seed Bob's clean sent & scheduled messages in g_i7_nogifs for edit/PATCH checks.
	bobSentRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "clean sent"},
	})
	if bobSentRec.Code != http.StatusOK {
		t.Fatalf("seed Bob clean sent message: %d %s", bobSentRec.Code, bobSentRec.Body.String())
	}
	var bobSentOut struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(bobSentRec.Body.Bytes(), &bobSentOut)

	bobSchedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "clean sched"},
	})
	if bobSchedRec.Code != http.StatusCreated && bobSchedRec.Code != http.StatusOK {
		t.Fatalf("seed Bob clean sched message: %d %s", bobSchedRec.Code, bobSchedRec.Body.String())
	}
	var bobSchedOut struct {
		Scheduled struct {
			ID string `json:"id"`
		} `json:"scheduled"`
	}
	_ = json.Unmarshal(bobSchedRec.Body.Bytes(), &bobSchedOut)

	groupGIFVectors := []struct {
		name    string
		msgType int
		fileID  string
		thumb   string
	}{
		{"uploaded_gif_image_dummy_thumb", models.MsgTypeImage, "f_i7_bob_gif", "https://example.com/dummy"},
		{"uploaded_gif_file_dummy_thumb", models.MsgTypeFile, "f_i7_bob_gif", "https://example.com/dummy"},
		{"uploaded_mp4gif_file_dummy_thumb", models.MsgTypeFile, "f_i7_bob_mp4gif", "https://example.com/dummy"},
		{"jpg_plus_secondary_gif_thumb", models.MsgTypeImage, "f_i7_bob_jpg", "/api/v1/media/f_i7_bob_gif"},
	}
	for _, vec := range groupGIFVectors {
		p := map[string]any{
			"type":      vec.msgType,
			"file_id":   vec.fileID,
			"thumb_url": vec.thumb,
		}
		// 1. send
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": grpNoGifs, "channel_type": 2, "payload": p,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C send [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
		// 2. schedule
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
			"channel_id": grpNoGifs, "channel_type": 2, "send_at": sendAt, "payload": p,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C schedule [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
		// 3. DispatchDueScheduled
		pBytes, _ := json.Marshal(p)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: "sch_i7_grp_" + vec.name, OwnerUID: "u_r6_bob", ChannelID: grpNoGifs, ChannelType: models.ChannelTypeGroup,
			PayloadJSON: string(pBytes), SendAt: time.Now().Add(-1 * time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("Iter7 Inv1C DispatchDueScheduled [%s] expected 0, got %d", vec.name, n)
		}
		// 4. forward-raw
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
			"targets": []map[string]any{{"channel_id": grpNoGifs, "channel_type": 2}},
			"messages": []map[string]any{{
				"msg_type": vec.msgType, "file_id": vec.fileID, "thumb_url": vec.thumb,
			}},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C forward-raw [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
		// 5. edit-sent
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"message_id": bobSentOut.Message.MessageID,
			"new_text":   "edit gif",
			"msg_type":   vec.msgType,
			"file_id":    vec.fileID,
			"thumb_url":  vec.thumb,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C edit-sent [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
		// 6. edit-sched
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
			"scheduled_id": bobSchedOut.Scheduled.ID,
			"new_text":     "edit sched gif",
			"msg_type":     vec.msgType,
			"file_id":      vec.fileID,
			"thumb_url":    vec.thumb,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C edit-sched [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
		// 7. PATCH /api/v1/scheduled/{id}
		if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+bobSchedOut.Scheduled.ID, bobTok, map[string]any{
			"payload": p,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv1C PATCH /scheduled [%s] expected 403, got %d: %s", vec.name, rec.Code, rec.Body.String())
		}
	}
	// Secondary photo in thumb_url of MsgTypeFile MUST be blocked in send_photos=true group!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoPhotos, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i7_bob_txt", "thumb_url": "/api/v1/media/f_i7_bob_jpg"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv1C secondary JPG in send_photos=true group expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// Owner positive control in send_gifs=true group!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i7_gif", "is_animated": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Iter7 Inv1C owner positive control expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// ==================== Invariant 2: POST /api/v1/broadcast/tasks & /retry parity ====================
	sys.BroadcastPolicy = models.PolicyAllUsers
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowSendVoice = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowStickersAndGIF = false
	sys.Features.AllowDiceGames = true
	_ = st.UpdateSettings(ctx, sys)

	// Non-media types carrying media_file_id -> 400 Bad Request!
	for _, mt := range []int{models.MsgTypeText, models.MsgTypeDice, models.MsgTypeMergedForward, models.MsgTypePoll, models.MsgTypeTodoList, models.MsgTypeAlbum} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
			"template_text": "hi",
			"media_file_id": "f_i7_png",
			"media_type":    mt,
			"throttle_ms":   0,
			"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Iter7 Inv2 broadcast non-media type=%d + media_file_id expected 400, got %d: %s", mt, rec.Code, rec.Body.String())
		}
	}

	// Mismatched media types: MsgTypeImage + PDF / MP4 / Kind:"file" PNG -> 400; MsgTypeFile + video_note -> 403!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	_ = st.UpdateSettings(ctx, sys)

	for _, badFID := range []string{"f_i7_pdf", "f_i7_mp4", "f_i7_origpng"} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
			"template_text": "mismatch",
			"media_file_id": badFID,
			"media_type":    models.MsgTypeImage,
			"throttle_ms":   0,
			"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		})
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv2 broadcast MsgTypeImage + %s expected 400/403, got %d: %s", badFID, rec.Code, rec.Body.String())
		}
	}

	sys.Features.AllowSendFile = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "vn via file",
		"media_file_id": "f_i7_vn",
		"media_type":    models.MsgTypeFile,
		"throttle_ms":   0,
		"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv2 broadcast MsgTypeFile + video_note expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Group embed_links=true & send_photos=true bans in broadcast!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", bobTok, map[string]any{
		"template_text": "visit https://evil.com/phish",
		"media_type":    models.MsgTypeText,
		"throttle_ms":   0,
		"targets":       []map[string]any{{"channel_id": grpNoPhotos, "channel_type": 2}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv2 broadcast group embed_links=true expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", bobTok, map[string]any{
		"template_text": "photo",
		"media_file_id": "f_i7_bob_jpg",
		"media_type":    models.MsgTypeImage,
		"throttle_ms":   0,
		"targets":       []map[string]any{{"channel_id": grpNoPhotos, "channel_type": 2}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv2 broadcast group send_photos=true expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob STILL denied 403 on all unshared Alice files!
	for _, fid := range []string{"f_i7_png", "f_i7_mp4", "f_i7_pdf", "f_i7_vn", "f_i7_origpng"} {
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, bobTok, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv2 Bob download %s expected 403, got %d", fid, rec.Code)
		}
	}

	// Positive controls: text-only broadcast & allowed image broadcast return 201!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "hello {nickname}",
		"media_type":    models.MsgTypeText,
		"throttle_ms":   0,
		"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1, "target_name": "Bob"}},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("Iter7 Inv2 text-only broadcast positive control expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	bcOKRec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "allowed photo",
		"media_file_id": "f_i7_png",
		"media_type":    models.MsgTypeImage,
		"throttle_ms":   0,
		"targets":       []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	})
	if bcOKRec.Code != http.StatusCreated {
		t.Fatalf("Iter7 Inv2 allowed image broadcast positive control expected 201, got %d: %s", bcOKRec.Code, bcOKRec.Body.String())
	}
	var bcOut struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bcOKRec.Body.Bytes(), &bcOut)

	// /retry MUST enforce revoked flags via validateBroadcastTaskMedia -> 403!
	sys.Features.AllowSendImage = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks/"+bcOut.Task.ID+"/retry", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter7 Inv2 /retry after allow_send_image=false expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// ==================== Invariant 5: Strict url.Parse path-anchored & external-host rejection ====================
	for _, bad := range []string{
		"https://evil.example/secret.png/api/v1/media/f_i7_gif",
		"/secret.png/api/v1/media/f_i7_gif",
		"/api/v1/media/f_i7_gif/secret.png",
		"/api/v1/media/f_i7_gif/orig/extra",
		"/api/v1/media/../f_i7_gif",
		"//evil.example/api/v1/media/f_i7_gif",
	} {
		if got := extractMediaFileIDFromURLAPI(bad); got != "" {
			t.Fatalf("Iter7 Inv5 extractMediaFileIDFromURLAPI(%q) = %q, want empty", bad, got)
		}
	}
	for _, badOSS := range []string{
		"https://evil.example/secret.png/oss-media/f_i7_gif.gif",
		"/secret.png/oss-media/f_i7_gif.gif",
		"/oss-media/../f_i7_gif.gif",
		"//evil.example/oss-media/f_i7_gif.gif",
	} {
		if got := extractOSSStorageKeyFromCleanURLAPI(badOSS); got != "" {
			t.Fatalf("Iter7 Inv5 extractOSSStorageKeyFromCleanURLAPI(%q) = %q, want empty", badOSS, got)
		}
	}
	if got := extractOSSStorageKeyFromCleanURLAPI("/oss-media/f_i7_gif.gif?auth_key=abc"); got != "f_i7_gif.gif" {
		t.Fatalf("Iter7 Inv5 valid /oss-media/ extraction got %q, want f_i7_gif.gif", got)
	}

	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendImage = false
	_ = st.UpdateSettings(ctx, sys)
	for _, extHostURL := range []string{
		"https://evil.example/api/v1/media/f_i7_gif",
		"https://evil.example/secret.png/api/v1/media/f_i7_gif",
		"/api/v1/media/f_i7_gif/secret.png",
		"https://evil.example/oss-media/f_i7_gif.gif",
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i7_gif", "thumb_url": extHostURL, "is_animated": true},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter7 Inv5 external-host/path GIF send (%q) expected 403, got %d: %s", extHostURL, rec.Code, rec.Body.String())
		}
	}
}

func TestRound28_Iter8_P0SigningOracleForwardW14MergeCardAndThumbMPEG(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	// Seed Eve (third user with unshared private media file).
	_ = st.CreateUser(ctx, &models.User{
		UID: "u_i8_eve", Username: "eve_i8", Nickname: "EveI8", Role: models.RoleMember,
	})

	seedDiskFile := func(fid, owner, kind, name, mimeStr, thumbKey string, body []byte) {
		t.Helper()
		p := filepath.Join(srv.cfg.MediaDir, fid+"_"+name)
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		if thumbKey != "" {
			if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, thumbKey), []byte("\x89PNG\r\n\x1a\nTHUMB-SECRET"), 0o600); err != nil {
				t.Fatalf("write thumb %s: %v", thumbKey, err)
			}
		}
		if err := st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: owner, Kind: kind, FileName: name,
			MimeType: mimeStr, SizeBytes: int64(len(body)), StorageKey: filepath.Base(p),
			ThumbKey: thumbKey, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("SaveMediaFile(%s): %v", fid, err)
		}
	}

	mp4Hdr := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom-I8-MP4")
	seedDiskFile("f_i8_eve_secret", "u_i8_eve", "file", "eve.pdf", "application/pdf", "", []byte("%PDF-1.4\nEVE-PRIVATE-SECRET"))
	seedDiskFile("f_i8_alice_gif", "u_r6_alice", "gif", "a.gif", "image/gif", "", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	seedDiskFile("f_i8_alice_png", "u_r6_alice", "image", "secret.png", "image/png", "", []byte("\x89PNG\r\n\x1a\nALICE-PNG"))
	seedDiskFile("f_i8_reg_mp4", "u_r6_alice", "video", "reg.mp4", "video/mp4", "", mp4Hdr)
	seedDiskFile("f_i8_real_vn", "u_r6_alice", "video_note", "vn.mp4", "video/mp4", "", mp4Hdr)
	seedDiskFile("f_i8_file_thumb", "u_r6_alice", "file", "note.txt", "text/plain", "f_i8_file_thumb.thumb.jpg", []byte("plain note"))
	seedDiskFile("f_i8_vid_xbinary", "u_r6_alice", "video", "clip.dat", "application/x-binary", "", []byte("\x00\x00\x01\xba\x44\x00\x04\x00\x04\x01"))
	seedDiskFile("f_i8_bob_txt", "u_r6_bob", "file", "bob.txt", "text/plain", "", []byte("bob note"))
	seedDiskFile("f_i8_bob_gif", "u_r6_bob", "gif", "bob.gif", "image/gif", "", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	seedDiskFile("f_i8_bob_file_thumb", "u_r6_bob", "file", "bobth.txt", "text/plain", "f_i8_bob_file_thumb.thumb.jpg", []byte("bob th"))

	// ==================== Fix 1 [P0-CRITICAL]: Eliminate URL Parser-Differential IDOR & Signing Oracle ====================
	dualQuery := "/oss-media/f_i8_alice_gif_a.gif?/api/v1/media/f_i8_eve_secret"
	dualFrag := "/oss-media/f_i8_alice_gif_a.gif#/api/v1/media/f_i8_eve_secret"
	for _, bad := range []string{
		dualQuery,
		dualFrag,
		"https://evil.example/prefix/api/v1/media/f_i8_eve_secret",
		"/prefix/api/v1/media/f_i8_eve_secret",
		"/api/v1/media/f_i8_eve_secret/secret.png",
		"//evil.example/api/v1/media/f_i8_eve_secret",
		"/api/v1/media/../f_i8_eve_secret",
	} {
		if fid, _ := extractSignedPathMediaFileID(bad); fid != "" {
			t.Fatalf("Fix1 extractSignedPathMediaFileID(%q) = %q, want empty", bad, fid)
		}
		if signed := srv.SignMediaURLIfLocal(bad); signed != bad || strings.Contains(signed, "sig=") {
			t.Fatalf("Fix1 SignMediaURLIfLocal(%q) mutated/signed to %q", bad, signed)
		}
	}
	// Positive control for valid path-anchored URL + variant.
	if fid, variant := extractSignedPathMediaFileID("/api/v1/media/f_i8_alice_gif/poster?exp=123&sig=abc"); fid != "f_i8_alice_gif" || variant != "poster" {
		t.Fatalf("Fix1 valid extractSignedPathMediaFileID got (%q,%q), want (f_i8_alice_gif,poster)", fid, variant)
	}
	if signed := srv.SignMediaURLIfLocal("/api/v1/media/f_i8_alice_gif/poster"); !strings.Contains(signed, "/api/v1/media/f_i8_alice_gif/poster?exp=") || !strings.Contains(signed, "&sig=") {
		t.Fatalf("Fix1 valid SignMediaURLIfLocal got %q", signed)
	}

	// hydrateAuditMessageMediaOnly unit check: neither MsgTypeText nor MsgTypeImage may hydrate dual-marker URL!
	for _, mt := range []int{models.MsgTypeText, models.MsgTypeImage} {
		msg := &models.AuditMessage{
			MessageID: "m_i8_hyd_" + fmt.Sprint(mt), MsgType: mt,
			PayloadJSON: `{"type":` + fmt.Sprint(mt) + `,"url":"` + dualQuery + `"}`,
		}
		srv.hydrateAuditMessageMediaOnly(ctx, msg)
		if strings.Contains(msg.PayloadJSON, "sig=") || strings.Contains(msg.PayloadJSON, `"file_id":"f_i8_eve_secret"`) {
			t.Fatalf("Fix1 hydrateAuditMessageMediaOnly(mt=%d) leaked signed URL/file_id: %s", mt, msg.PayloadJSON)
		}
	}

	// HTTP admission tests under policy restrictions & cross-user IDOR!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowChatThemes = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowSendVoice = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowForwardMessages = true
	_ = st.UpdateSettings(ctx, sys)

	// 1a. Cross-user IDOR on send, contact photo, and wallpaper MUST return 403!
	for _, badURL := range []string{
		dualQuery,
		dualFrag,
		"/oss-media/f_i8_alice_gif_a.gif?/api/v1/media/f_i8_alice_png",
		"/oss-media/../f_i8_eve_secret_eve.pdf",
		"/prefix/api/v1/media/f_i8_eve_secret",
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeText, "text": "hi", "url": badURL},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix1 send (%q) expected 403, got %d: %s", badURL, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/contacts/u_r6_bob/photo", aliceTok, map[string]any{
			"photo_url": badURL,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix1 contact photo (%q) expected 403, got %d: %s", badURL, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/account/wallpapers", aliceTok, map[string]any{
			"slug": "wp_i8_bad", "url": badURL,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix1 wallpaper (%q) expected 403, got %d: %s", badURL, rec.Code, rec.Body.String())
		}
	}
	// History MUST contain 0 signed URLs for Eve's private file, and Alice direct GET MUST return 403!
	histRec := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_bob&channel_type=1", aliceTok, nil)
	if strings.Contains(histRec.Body.String(), "f_i8_eve_secret") {
		t.Fatalf("Fix1 history leaked f_i8_eve_secret: %s", histRec.Body.String())
	}
	if dlEve := doReq(t, h, http.MethodGet, "/api/v1/media/f_i8_eve_secret", aliceTok, nil); dlEve.Code != http.StatusForbidden {
		t.Fatalf("Fix1 Alice GET Eve file expected 403, got %d", dlEve.Code)
	}

	// 1b. Group send_gifs=true bypass via dual-marker URL MUST return 403!
	const grpNoGifs = "g_i8_nogifs"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoGifs, Name: "I8NoGifs", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_gifs":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoGifs, []string{"u_r6_alice", "u_r6_bob"})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoGifs, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "x", "url": "/oss-media/f_i8_bob_txt_bob.txt?/api/v1/media/f_i8_bob_gif"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix1 group dual-marker GIF expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// ==================== Fix 2 [P1]: Raw Forward Contract W1-4 & merge_card source_title/from_name ====================
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = false
	sys.Features.AllowForwardMessages = true
	_ = st.UpdateSettings(ctx, sys)

	// Raw forward regular MP4 masquerading via kind="video_note" (both file_id and url) MUST return 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeVideoNote, "file_id": "f_i8_reg_mp4", "kind": "video_note"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix2 raw forward file_id+kind=video_note regular MP4 expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeVideoNote, "url": "/api/v1/media/f_i8_reg_mp4", "kind": "video_note"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix2 raw forward url+kind=video_note regular MP4 expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if dlMP4 := doReq(t, h, http.MethodGet, "/api/v1/media/f_i8_reg_mp4", bobTok, nil); dlMP4.Code != http.StatusForbidden {
		t.Fatalf("Fix2 Bob GET regular MP4 expected 403, got %d", dlMP4.Code)
	}
	// Positive control: genuine video_note succeeds under allow_video_notes=true && allow_send_video=false!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": models.MsgTypeVideoNote, "file_id": "f_i8_real_vn", "kind": "video_note"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix2 genuine video_note raw forward expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// merge_card embed_links=true group check on source_title and from_name!
	const grpNoLinks = "g_i8_nolinks"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoLinks, Name: "I8NoLinks", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoLinks, []string{"u_r6_alice", "u_r6_bob"})

	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
		"targets":      []map[string]any{{"channel_id": grpNoLinks, "channel_type": 2}},
		"merge_card":   true,
		"source_title": "点击访问 https://evil.example/phish",
		"messages":     []map[string]any{{"msg_type": models.MsgTypeText, "text": "clean text", "from_name": "Alice"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix2 merge_card source_title URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
		"targets":      []map[string]any{{"channel_id": grpNoLinks, "channel_type": 2}},
		"merge_card":   true,
		"source_title": "正常群聊",
		"messages":     []map[string]any{{"msg_type": models.MsgTypeText, "text": "clean text", "from_name": "https://evil.example/from"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix2 merge_card from_name URL expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
		"targets":      []map[string]any{{"channel_id": grpNoLinks, "channel_type": 2}},
		"merge_card":   true,
		"source_title": "正常工作群",
		"messages":     []map[string]any{{"msg_type": models.MsgTypeText, "text": "clean text", "from_name": "Alice"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix2 clean merge_card positive control expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// ==================== Fix 3 & Fix 5 [P1]: REST ThumbKey, MPEG-PS/MPEG-TS Canonicalization & Kind=video ====================
	sys.BroadcastPolicy = models.PolicyAllUsers
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	_ = st.UpdateSettings(ctx, sys)

	// Kind="file" + ThumbKey != "" rejected 403 on send & broadcast!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i8_file_thumb"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix3 REST send Kind=file+ThumbKey expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "th", "media_file_id": "f_i8_file_thumb", "media_type": models.MsgTypeFile,
		"throttle_ms": 0, "targets": []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix3 REST broadcast Kind=file+ThumbKey expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Kind="video" + application/x-binary via MsgTypeFile rejected 403 on send & broadcast!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i8_vid_xbinary"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix5 REST send Kind=video(x-binary) via MsgTypeFile expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "vid", "media_file_id": "f_i8_vid_xbinary", "media_type": models.MsgTypeFile,
		"throttle_ms": 0, "targets": []map[string]any{{"channel_id": "u_r6_bob", "channel_type": 1}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix5 REST broadcast Kind=video(x-binary) via MsgTypeFile expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// REST group send_photos=true blocks Kind="file"+ThumbKey while allowing plain file without thumb!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	_ = st.UpdateSettings(ctx, sys)
	const grpNoPhotos = "g_i8_nophotos"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpNoPhotos, Name: "I8NoPhotos", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_photos":true}`,
	})
	_ = st.AddGroupMembers(ctx, grpNoPhotos, []string{"u_r6_alice", "u_r6_bob"})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoPhotos, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i8_bob_file_thumb"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Fix3 REST group send_photos=true Kind=file+ThumbKey expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": grpNoPhotos, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeFile, "file_id": "f_i8_bob_txt"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Fix3 REST group plain txt positive control expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// REST upload MPEG-PS & 3-packet binary MPEG-TS -> canonicalized to video/mpeg & video/mp2t and blocked 403 under allow_send_video=false!
	mpegPS := []byte{0x00, 0x00, 0x01, 0xba, 0x44, 0x00, 0x04, 0x00, 0x04, 0x01, 0x01, 0x89, 0xc3, 0xf8, 0x00, 0x00}
	mpegTS := make([]byte, 564)
	for i := 0; i < 3; i++ {
		mpegTS[i*188] = 0x47
		mpegTS[i*188+1] = 0x40
		mpegTS[i*188+2] = 0x00
		mpegTS[i*188+3] = byte(0x10 + i)
	}
	// Plain ASCII text with 'G' at 0, 188, 376 MUST NOT match MPEG-TS!
	asciiG := bytes.Repeat([]byte("A"), 400)
	asciiG[0] = 'G'
	asciiG[188] = 'G'
	asciiG[376] = 'G'
	if got := canonicalMagicMIMEAPI(asciiG); got != "" {
		t.Fatalf("Fix5 canonicalMagicMIMEAPI(asciiG) = %q, want empty", got)
	}

	for _, tc := range []struct {
		name     string
		raw      []byte
		wantMIME string
	}{
		{"mpeg_ps", mpegPS, "video/mpeg"},
		{"mpeg_ts", mpegTS, "video/mp2t"},
	} {
		upRec := doRound27MediaUpload(t, h, aliceTok, "file", "clip.dat", "application/x-binary", tc.raw)
		if upRec.Code != http.StatusOK && upRec.Code != http.StatusCreated {
			t.Fatalf("Fix5 REST upload %s failed: %d %s", tc.name, upRec.Code, upRec.Body.String())
		}
		var upOut struct {
			File struct {
				FileID   string `json:"file_id"`
				MimeType string `json:"mime_type"`
			} `json:"file"`
		}
		_ = json.Unmarshal(upRec.Body.Bytes(), &upOut)
		if upOut.File.FileID == "" || upOut.File.MimeType != tc.wantMIME {
			t.Fatalf("Fix5 REST upload %s got file=%+v, want mime=%q", tc.name, upOut.File, tc.wantMIME)
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_bob", "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeFile, "file_id": upOut.File.FileID},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Fix5 REST send %s under allow_send_video=false expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestRound28_Iter9_SRV_P0_03_CrossUserBurnIDORAndPublicTTLGuard(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	// Seed Eve (third user with unshared private files + public pinned story).
	eve := &models.User{
		UID: "u_i9_eve", Username: "eve_i9", Nickname: "EveI9", Role: models.RoleMember, Status: "active",
	}
	_ = st.CreateUser(ctx, eve)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_i9_eve", UID: eve.UID, Platform: "web", LastActiveAt: time.Now()})
	eveTok, err := srv.signJWTWithSession(eve, "sess_i9_eve")
	if err != nil {
		t.Fatalf("signJWTWithSession(eve): %v", err)
	}

	// Ensure default production view-once + saved messages flags are enabled.
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowAutoDelete = true
	sys.Features.AllowSavedMessages = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowStories = true
	_ = st.UpdateSettings(ctx, sys)

	seedFile := func(fid, owner, kind, name, mimeStr, thumbKey string, body []byte) string {
		t.Helper()
		storageKey := fid + "_" + name
		if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, storageKey), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", storageKey, err)
		}
		if thumbKey != "" {
			if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, thumbKey), []byte("\x89PNG\r\n\x1a\nI9-THUMB"), 0o600); err != nil {
				t.Fatalf("write thumb %s: %v", thumbKey, err)
			}
		}
		sum := sha256.Sum256(body)
		if err := st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: owner, Kind: kind, FileName: name,
			MimeType: mimeStr, SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
			StorageKey: storageKey, ThumbKey: thumbKey, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("SaveMediaFile(%s): %v", fid, err)
		}
		return storageKey
	}

	jpgBody := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}
	pngBody := []byte("\x89PNG\r\n\x1a\nITER9-SECRET-PNG")

	// ==================== Vector 5A: Zero-Access Cross-User Burn IDOR via display_url ====================
	eveKey1 := seedFile("f_i9_eve_burn1", eve.UID, "image", "eve1.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), '1'))
	eveKey2 := seedFile("f_i9_eve_burn2", eve.UID, "image", "eve2.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), '2'))
	_ = eveKey1
	seedFile("f_i9_eve_burn3", eve.UID, "image", "eve3.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), '3'))
	seedFile("f_i9_eve_burn4", eve.UID, "image", "eve4.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), '4'))
	seedFile("f_i9_eve_burn5", eve.UID, "image", "eve5.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), '5'))

	// Precondition: Alice has ZERO access (403); Eve + Signed CDN + Admin all 200.
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i9_eve_burn1", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("precondition Alice GET Eve private file expected 403, got %d", rec.Code)
	}
	eveSigned1 := srv.SignMediaURL("f_i9_eve_burn1", "")
	if rec := doReq(t, h, http.MethodGet, eveSigned1, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("precondition SignedCDN GET f_i9_eve_burn1 expected 200, got %d", rec.Code)
	}

	vec5ASend := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "display_url_api_path",
			payload: map[string]any{"type": models.MsgTypeText, "text": "x", "ttl_seconds": 10, "display_url": "/api/v1/media/f_i9_eve_burn1"},
		},
		{
			name:    "display_url_oss_path",
			payload: map[string]any{"type": models.MsgTypeText, "text": "x", "ttl_seconds": 10, "display_url": "/oss-media/" + eveKey2},
		},
		{
			name:    "display_url_bare_fid",
			payload: map[string]any{"type": models.MsgTypeText, "text": "x", "ttl_seconds": 10, "display_url": "f_i9_eve_burn3"},
		},
		{
			name: "display_url_nested_items",
			payload: map[string]any{
				"type": models.MsgTypeText, "text": "x", "ttl_seconds": 10,
				"items": []any{map[string]any{"display_url": "/api/v1/media/f_i9_eve_burn4"}},
			},
		},
	}
	for _, tc := range vec5ASend {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": "u_r6_alice", "channel_type": 1, "payload": tc.payload,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter9 Vector 5A [%s] send expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	sendAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": "u_r6_alice", "channel_type": 1, "send_at": sendAt,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "x", "ttl_seconds": 10, "display_url": "/api/v1/media/f_i9_eve_burn5"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("Iter9 Vector 5A scheduled display_url lock expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify ALL 5 Eve files stay 200 OK for Eve JWT, Admin JWT, Signed CDN, and ?download=1!
	for _, fid := range []string{"f_i9_eve_burn1", "f_i9_eve_burn2", "f_i9_eve_burn3", "f_i9_eve_burn4", "f_i9_eve_burn5"} {
		if burned, bErr := st.IsTTLMediaBurned(ctx, fid); bErr != nil || burned {
			t.Fatalf("Iter9 Vector 5A %s must not be burned: burned=%v err=%v", fid, burned, bErr)
		}
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, eveTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 Vector 5A Eve GET %s expected 200, got %d", fid, rec.Code)
		}
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid+"?download=1", eveTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 Vector 5A Eve ?download=1 %s expected 200, got %d: %s", fid, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+fid, adminTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 Vector 5A Admin GET %s expected 200, got %d", fid, rec.Code)
		}
		if rec := doReq(t, h, http.MethodGet, srv.SignMediaURL(fid, ""), "", nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 Vector 5A SignedCDN GET %s expected 200, got %d", fid, rec.Code)
		}
	}

	// ==================== Vector 5B: Non-Owner / Public Media Binding via payloadHasTTL ====================
	const grpShared = "g_i9_shared_ttl"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: grpShared, Name: "I9Shared", OwnerUID: "u_r6_admin", Kind: models.GroupKindGroup,
	})
	_ = st.AddGroupMembers(ctx, grpShared, []string{"u_r6_admin", "u_r6_alice"})

	seedFile("f_i9_admin_grp_photo", "u_r6_admin", "image", "grp.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'A'))
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i9_admin_grp_seed", ChannelID: grpShared, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_admin", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i9_admin_grp_photo","url":"/api/v1/media/f_i9_admin_grp_photo"}`,
		CreatedAt:   time.Now(),
	})
	seedFile("f_i9_pub_sticker", "u_r6_admin", "sticker", "stk.png", "image/png", "", append(append([]byte(nil), pngBody...), 'S'))
	seedFile("f_i9_eve_pinned_story", eve.UID, "story", "story.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'P'))
	seedFile("f_i9_admin_avatar", "u_r6_admin", "avatar", "av.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'V'))
	seedFile("f_i9_alice_own_avatar", "u_r6_alice", "avatar", "a_av.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'X'))
	seedFile("f_i9_alice_own_sticker", "u_r6_alice", "sticker", "a_stk.png", "image/png", "", append(append([]byte(nil), pngBody...), 'Y'))
	seedFile("f_i9_alice_own_story", "u_r6_alice", "story", "a_st.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'Z'))

	vec5BFIDs := []struct {
		name     string
		fid      string
		ownerTok string
	}{
		{"admin_group_shared_photo", "f_i9_admin_grp_photo", adminTok},
		{"public_sticker_asset", "f_i9_pub_sticker", adminTok},
		{"eve_public_pinned_story", "f_i9_eve_pinned_story", eveTok},
		{"admin_profile_avatar", "f_i9_admin_avatar", adminTok},
		{"alice_own_avatar", "f_i9_alice_own_avatar", aliceTok},
		{"alice_own_sticker", "f_i9_alice_own_sticker", aliceTok},
		{"alice_own_story", "f_i9_alice_own_story", aliceTok},
	}
	for _, tc := range vec5BFIDs {
		for _, ttlKey := range []string{"ttl_seconds", "media_ttl"} {
			if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
				"channel_id": "u_r6_alice", "channel_type": 1,
				"payload": map[string]any{
					"type":    models.MsgTypeImage,
					ttlKey:    10,
					"file_id": tc.fid,
					"url":     "/api/v1/media/" + tc.fid,
				},
			}); rec.Code != http.StatusForbidden {
				t.Fatalf("Iter9 Vector 5B [%s/%s] send expected 403, got %d: %s", tc.name, ttlKey, rec.Code, rec.Body.String())
			}
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": "u_r6_alice", "channel_type": 1, "send_at": sendAt,
			"payload": map[string]any{
				"type":        models.MsgTypeImage,
				"ttl_seconds": 10,
				"file_id":     tc.fid,
			},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("Iter9 Vector 5B [%s] schedule expected 403, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+tc.fid, tc.ownerTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 Vector 5B [%s] owner GET expected 200, got %d", tc.name, rec.Code)
		}
	}

	// ==================== Defense-in-Depth: Seeded DB TTL Message MUST NOT Lock or Burn Non-Owner/Public Media ====================
	seededPayload := map[string]any{
		"type":        models.MsgTypeText,
		"text":        "seeded malicious ttl",
		"ttl_seconds": 10,
		"file_id":     "f_i9_eve_burn1",
		"display_url": "/api/v1/media/f_i9_admin_grp_photo",
		"thumb_url":   "/api/v1/media/f_i9_pub_sticker",
		"poster_url":  "/api/v1/media/f_i9_eve_pinned_story",
		"preview_url": "/api/v1/media/f_i9_admin_avatar",
	}
	srv.markTTLMediaPayloadFiles(ctx, "u_r6_alice", seededPayload)
	for _, fid := range []string{"f_i9_eve_burn1", "f_i9_admin_grp_photo", "f_i9_pub_sticker", "f_i9_eve_pinned_story", "f_i9_admin_avatar"} {
		if kv, _ := st.GetSystemKV(ctx, "ttl_media_file:"+fid); strings.TrimSpace(kv) != "" {
			t.Fatalf("Iter9 defense-in-depth markTTLMediaPayloadFiles wrote lock %q for disallowed file %s", kv, fid)
		}
	}
	seededBytes, _ := json.Marshal(seededPayload)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i9_seeded_bad_ttl", ChannelID: "u_r6_alice", ChannelType: models.ChannelTypePerson,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: string(seededBytes), CreatedAt: time.Now(),
	})
	rcSeeded := doReq(t, h, http.MethodPost, "/api/v1/messages/m_i9_seeded_bad_ttl/read-contents", aliceTok, nil)
	if rcSeeded.Code != http.StatusOK {
		t.Fatalf("Iter9 defense-in-depth seeded read-contents expected 200, got %d: %s", rcSeeded.Code, rcSeeded.Body.String())
	}
	var rcSeededOut struct {
		BurnedFileIDs []string `json:"burned_file_ids"`
	}
	_ = json.Unmarshal(rcSeeded.Body.Bytes(), &rcSeededOut)
	if len(rcSeededOut.BurnedFileIDs) != 0 {
		t.Fatalf("Iter9 defense-in-depth MUST burn 0 victim/public files, got %v", rcSeededOut.BurnedFileIDs)
	}
	for _, tc := range []struct {
		fid string
		tok string
	}{
		{"f_i9_eve_burn1", eveTok},
		{"f_i9_admin_grp_photo", adminTok},
		{"f_i9_pub_sticker", adminTok},
		{"f_i9_eve_pinned_story", eveTok},
		{"f_i9_admin_avatar", adminTok},
	} {
		if burned, _ := st.IsTTLMediaBurned(ctx, tc.fid); burned {
			t.Fatalf("Iter9 defense-in-depth burned disallowed file %s!", tc.fid)
		}
		if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+tc.fid, tc.tok, nil); rec.Code != http.StatusOK {
			t.Fatalf("Iter9 defense-in-depth owner GET %s expected 200, got %d", tc.fid, rec.Code)
		}
	}

	// ==================== Positive Control: Legitimate Alice Own-File View-Once Burn (410 Gone) ====================
	seedFile("f_i9_alice_own_vo", "u_r6_alice", "image", "own_vo.jpg", "image/jpeg", "", append(append([]byte(nil), jpgBody...), 'O'))
	sendVO := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1,
		"payload": map[string]any{
			"type": models.MsgTypeImage, "ttl_seconds": 10,
			"file_id": "f_i9_alice_own_vo", "url": "/api/v1/media/f_i9_alice_own_vo",
		},
	})
	if sendVO.Code != http.StatusOK {
		t.Fatalf("Iter9 positive control Alice own view-once send expected 200, got %d: %s", sendVO.Code, sendVO.Body.String())
	}
	var voOut struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(sendVO.Body.Bytes(), &voOut)
	rcOwn := doReq(t, h, http.MethodPost, "/api/v1/messages/"+voOut.Message.MessageID+"/read-contents", bobTok, nil)
	if rcOwn.Code != http.StatusOK {
		t.Fatalf("Iter9 positive control Bob read-contents expected 200, got %d: %s", rcOwn.Code, rcOwn.Body.String())
	}
	var rcOwnOut struct {
		OK            bool     `json:"ok"`
		Burned        bool     `json:"burned"`
		BurnedFileIDs []string `json:"burned_file_ids"`
	}
	_ = json.Unmarshal(rcOwn.Body.Bytes(), &rcOwnOut)
	if !rcOwnOut.OK || !rcOwnOut.Burned || len(rcOwnOut.BurnedFileIDs) != 1 || rcOwnOut.BurnedFileIDs[0] != "f_i9_alice_own_vo" {
		t.Fatalf("Iter9 positive control unexpected read-contents out: %+v", rcOwnOut)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/f_i9_alice_own_vo", bobTok, nil); rec.Code != http.StatusGone {
		t.Fatalf("Iter9 positive control burned own view-once GET expected 410 Gone, got %d", rec.Code)
	}
	if afterOwn, _ := st.GetAuditMessage(ctx, voOut.Message.MessageID); afterOwn == nil || afterOwn.IsEdited {
		t.Fatalf("Iter9 positive control SRV-21 regression: is_edited flipped on %+v", afterOwn)
	}

	// ==================== Fix 2 REST Dedup Parity: Clean File Upload MUST NOT Reuse Thumbed File Row ====================
	cleanTxtBody := []byte("Iter9-REST-dedup-clean-vs-thumb-isolation")
	seedFile("f_i9_rest_thumbed", "u_r6_alice", "file", "note.txt", "text/plain", "f_i9_rest_thumbed.thumb.jpg", cleanTxtBody)
	upClean := doRound27MediaUpload(t, h, aliceTok, "file", "note.txt", "text/plain", cleanTxtBody)
	if upClean.Code != http.StatusCreated && upClean.Code != http.StatusOK {
		t.Fatalf("Iter9 REST clean file upload failed: %d %s", upClean.Code, upClean.Body.String())
	}
	var upCleanOut struct {
		File         models.MediaFile `json:"file"`
		Deduplicated bool             `json:"deduplicated"`
	}
	_ = json.Unmarshal(upClean.Body.Bytes(), &upCleanOut)
	if upCleanOut.Deduplicated || upCleanOut.File.FileID == "f_i9_rest_thumbed" || upCleanOut.File.ThumbKey != "" {
		t.Fatalf("Iter9 REST dedup MUST NOT reuse thumbed file row, got %+v", upCleanOut)
	}
}

func TestRound28_SRV16_ChannelCommentLinkedDiscussionGroupEnforcement(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Seed additional users:
	// - charlie: broadcast channel subscriber ONLY (NOT a member of discussion group)
	// - dave: discussion group promoted admin (member of both channel and discussion group)
	// - eve: member of both, tested for ban/mute/per-member banned_rights in discussion group
	seedMember := func(uid, username string) string {
		t.Helper()
		u := &models.User{UID: uid, Username: username, Nickname: username, Role: models.RoleMember, Status: "active"}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", uid, err)
		}
		sessID := "sess_" + uid
		if err := st.CreateSession(ctx, &models.UserSession{SessionID: sessID, UID: uid, Platform: "web", LastActiveAt: time.Now()}); err != nil {
			t.Fatalf("CreateSession(%s): %v", uid, err)
		}
		tok, err := srv.signJWTWithSession(u, sessID)
		if err != nil {
			t.Fatalf("signJWTWithSession(%s): %v", uid, err)
		}
		return tok
	}
	charlieTok := seedMember("u_r28_w3_charlie", "charlie_w3")
	daveTok := seedMember("u_r28_w3_dave", "dave_w3")
	eveTok := seedMember("u_r28_w3_eve", "eve_w3")

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowChannelComments = true
	_ = st.UpdateSettings(ctx, sys)

	const (
		bcID   = "ch_r28_w3_bc"
		discID = "g_r28_w3_disc"
		postID = "m_r28_w3_bc_post"
	)
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:  bcID,
		Name:     "Broadcast Channel",
		OwnerUID: "u_r6_alice",
		Kind:     models.GroupKindChannel,
	})
	_ = st.AddGroupMembers(ctx, bcID, []string{"u_r6_alice", "u_r6_bob", "u_r28_w3_charlie", "u_r28_w3_dave", "u_r28_w3_eve"})

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 discID,
		Name:                    "Linked Discussion Group",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	})
	// Note: charlie is intentionally NOT a member of discID.
	_ = st.AddGroupMembers(ctx, discID, []string{"u_r6_alice", "u_r6_bob", "u_r28_w3_dave", "u_r28_w3_eve"})
	if err := st.SetGroupAdmin(ctx, discID, "u_r28_w3_dave", "u_r6_alice", "admin", map[string]bool{"post_messages": true}, "Mod"); err != nil {
		t.Fatalf("SetGroupAdmin(dave): %v", err)
	}

	// Bidirectionally link bcID <-> discID via REST v34-settings.
	linkRec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+bcID+"/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": discID,
	})
	if linkRec.Code != http.StatusOK {
		t.Fatalf("link broadcast channel to discussion group expected 200, got %d: %s", linkRec.Code, linkRec.Body.String())
	}

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   postID,
		ChannelID:   bcID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"official broadcast announcement"}`,
	})
	cmtURL := "/api/v1/channels/" + bcID + "/posts/" + postID + "/comments"

	// 1. Linked discussion group default_banned_rights.embed_links=true:
	//    - non-admin member (bob) URL comment -> 403
	//    - non-admin member (bob) plain-text comment -> 201
	//    - discussion-group owner (alice), promoted admin (dave), and system admin -> 201 on URL comment
	if rec := doReq(t, h, http.MethodPost, cmtURL, bobTok, map[string]any{
		"text": "comment https://example.org/c",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-16 linked discussion group non-admin URL comment expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, bobTok, map[string]any{
		"text": "plain text comment from bob",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("SRV-16 linked discussion group non-admin plain comment expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"disc_owner_alice", aliceTok},
		{"disc_admin_dave", daveTok},
		{"sys_admin", adminTok},
	} {
		if rec := doReq(t, h, http.MethodPost, cmtURL, tc.tok, map[string]any{
			"text": "allowed link https://example.org/" + tc.name,
		}); rec.Code != http.StatusCreated {
			t.Fatalf("SRV-16 linked discussion group %s URL comment expected 201, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Non-member broadcast channel subscriber (charlie):
	//    - JoinToSend=false: plain text -> 201 (no regression!), URL -> 403 (default_banned_rights.embed_links enforced!)
	//    - JoinToSend=true: plain text -> 403, while disc member bob -> 201!
	if rec := doReq(t, h, http.MethodPost, cmtURL, charlieTok, map[string]any{
		"text": "non-member subscriber clean comment when JoinToSend=false",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("non-member subscriber plain comment (JoinToSend=false) expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, charlieTok, map[string]any{
		"text": "non-member subscriber url https://example.org/sub",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member subscriber URL comment (embed_links=true) expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	joinTrue := true
	if _, err := st.UpdateGroupV34Settings(ctx, discID, nil, nil, nil, &joinTrue, nil); err != nil {
		t.Fatalf("UpdateGroupV34Settings(JoinToSend=true): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, charlieTok, map[string]any{
		"text": "non-member blocked when JoinToSend=true",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member subscriber comment (JoinToSend=true) expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, bobTok, map[string]any{
		"text": "discussion member still allowed when JoinToSend=true",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("discussion member comment (JoinToSend=true) expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	joinFalse := false
	_, _ = st.UpdateGroupV34Settings(ctx, discID, nil, nil, nil, &joinFalse, nil)

	// 3. Banned user in linked discussion group -> 403 even when still subscribed to broadcast channel & JoinToSend=false.
	if err := st.AddGroupBan(ctx, discID, "u_r28_w3_eve"); err != nil {
		t.Fatalf("AddGroupBan(eve): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, eveTok, map[string]any{
		"text": "banned user trying to comment",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("banned discussion user comment expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.RemoveGroupBan(ctx, discID, "u_r28_w3_eve")

	// 4. Muted user in linked discussion group -> 403; per-member embed_links & send_plain -> 403; IsMutedAll -> 403.
	if err := st.UpdateGroupMemberBannedRights(ctx, discID, "u_r28_w3_eve", true, "{}", nil); err != nil {
		t.Fatalf("UpdateGroupMemberBannedRights(eve muted): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, eveTok, map[string]any{
		"text": "muted user trying to comment",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("muted discussion user comment expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.UpdateGroupMemberBannedRights(ctx, discID, "u_r28_w3_eve", false, "{}", nil)

	// Per-member embed_links restriction when default_banned_rights is cleared.
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, discID, false, "{}"); err != nil {
		t.Fatalf("UpdateGroupDefaultBannedRights(clear): %v", err)
	}
	if err := st.UpdateGroupMemberBannedRights(ctx, discID, "u_r28_w3_eve", false, `{"embed_links":true}`, nil); err != nil {
		t.Fatalf("UpdateGroupMemberBannedRights(eve embed_links): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, eveTok, map[string]any{
		"text": "per-member link https://example.org/eve",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("per-member embed_links URL comment expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, eveTok, map[string]any{
		"text": "per-member clean text still allowed",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("per-member embed_links plain comment expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := st.UpdateGroupMemberBannedRights(ctx, discID, "u_r28_w3_eve", false, `{"send_plain":true}`, nil); err != nil {
		t.Fatalf("UpdateGroupMemberBannedRights(eve send_plain): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, eveTok, map[string]any{
		"text": "per-member send_plain blocked",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("per-member send_plain comment expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.UpdateGroupMemberBannedRights(ctx, discID, "u_r28_w3_eve", false, "{}", nil)

	// IsMutedAll on linked discussion group blocks non-admin bob -> 403, allows disc admin dave -> 201.
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, discID, true, "{}"); err != nil {
		t.Fatalf("UpdateGroupDefaultBannedRights(isMutedAll=true): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, bobTok, map[string]any{
		"text": "muted-all discussion group comment",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("IsMutedAll linked discussion group non-admin expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, cmtURL, daveTok, map[string]any{
		"text": "muted-all discussion group admin comment",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("IsMutedAll linked discussion group admin expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, discID, false, "{}")

	// 5. Unidirectional / stale link (channel points to group, group does NOT point back) is ignored.
	const (
		uniBC   = "ch_r28_w3_unibc"
		uniDisc = "g_r28_w3_unidisc"
		uniPost = "m_r28_w3_unipost"
	)
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 uniBC,
		Name:                    "Unidirectional Channel",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindChannel,
		LinkedDiscussionGroupID: uniDisc,
	})
	_ = st.AddGroupMembers(ctx, uniBC, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 uniDisc,
		Name:                    "Unlinked Group With Restrictions",
		OwnerUID:                "u_r6_alice",
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
		IsMutedAll:              true,
	})
	_ = st.AddGroupMembers(ctx, uniDisc, []string{"u_r6_alice", "u_r6_bob"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   uniPost,
		ChannelID:   uniBC,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"uni post"}`,
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/"+uniBC+"/posts/"+uniPost+"/comments", bobTok, map[string]any{
		"text": "unidirectional link ignored https://example.org/uni",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("unidirectional stale linked_discussion_group_id should be ignored (201), got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_T5_P101_ViewOnceAndExplicitDownloadCacheControlNoStore(t *testing.T) {
	srv, baseSt, _, aliceTok, bobTok := newRound6APITestServer(t)
	failSt := &r28FailInjectStore{Store: baseSt}
	srv.store = failSt
	h := srv.Handler()

	uploadPNG := func(w, hh int, fname string) models.MediaFile {
		t.Helper()
		pngBytes := makeSyntheticPNG(t, w, hh)
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		part, err := mw.CreateFormFile("file", fname)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := part.Write(pngBytes); err != nil {
			t.Fatalf("write png: %v", err)
		}
		_ = mw.WriteField("kind", "image")
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s expected 201, got %d: %s", fname, rec.Code, rec.Body.String())
		}
		var out struct {
			File models.MediaFile `json:"file"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.File.FileID == "" || out.File.URL == "" {
			t.Fatalf("decode upload %s failed: err=%v body=%s", fname, err, rec.Body.String())
		}
		return out.File
	}

	assertNoStoreHeaders := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		cc := strings.ToLower(rec.Header().Get("Cache-Control"))
		if !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
			t.Fatalf("%s expected Cache-Control containing private & no-store, got %q", label, rec.Header().Get("Cache-Control"))
		}
		if strings.Contains(cc, "public") || strings.Contains(cc, "immutable") {
			t.Fatalf("%s MUST NOT contain public or immutable in Cache-Control, got %q", label, rec.Header().Get("Cache-Control"))
		}
		if pragma := strings.ToLower(rec.Header().Get("Pragma")); pragma != "no-cache" {
			t.Fatalf("%s expected Pragma: no-cache, got %q", label, rec.Header().Get("Pragma"))
		}
	}

	voPrimary := uploadPNG(64, 64, "vo_primary.png")
	voThumb := uploadPNG(48, 48, "vo_thumb.png")
	normalImg := uploadPNG(80, 80, "normal.png")

	// Send view-once DM containing primary + derivative thumb file IDs.
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"ttl_seconds":  15,
		"payload": map[string]any{
			"type":          models.MsgTypeImage,
			"file_id":       voPrimary.FileID,
			"thumb_file_id": voThumb.FileID,
			"url":           voPrimary.URL,
			"thumb_url":     voThumb.URL,
			"ttl_seconds":   15,
		},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send view-once expected 200, got %d: %s", sendRec.Code, sendRec.Body.String())
	}
	var sendOut struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	if err := json.Unmarshal(sendRec.Body.Bytes(), &sendOut); err != nil || sendOut.Message.MessageID == "" {
		t.Fatalf("decode send view-once: err=%v body=%s", err, sendRec.Body.String())
	}

	// 1. Pre-burn signed view-once GET (primary + derivative thumb, no Bearer): 200 with private, no-store (never public/immutable).
	for label, signedURL := range map[string]string{
		"pre-burn view-once primary":    voPrimary.URL,
		"pre-burn view-once derivative": voThumb.URL,
	} {
		rec := doReq(t, h, http.MethodGet, signedURL, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s expected 200, got %d: %s", label, rec.Code, rec.Body.String())
		}
		assertNoStoreHeaders(label, rec)
		if etag := rec.Header().Get("ETag"); etag != "" {
			t.Fatalf("%s expected empty ETag on no-store view-once media, got %q", label, etag)
		}

		// Conditional request must not return 304 Not Modified on active view-once media.
		reqCond := httptest.NewRequest(http.MethodGet, signedURL, nil)
		reqCond.Header.Set("If-None-Match", `"fake-etag-orig"`)
		recCond := httptest.NewRecorder()
		h.ServeHTTP(recCond, reqCond)
		if recCond.Code != http.StatusOK {
			t.Fatalf("%s with If-None-Match expected 200 (not 304), got %d", label, recCond.Code)
		}
		assertNoStoreHeaders(label+" (INM)", recCond)
	}

	// 2. Post-burn signed view-once GET: 410 Gone with Cache-Control: no-store.
	burnRec := doReq(t, h, http.MethodPost, "/api/v1/messages/"+sendOut.Message.MessageID+"/read-contents", bobTok, map[string]any{})
	if burnRec.Code != http.StatusOK {
		t.Fatalf("read-contents expected 200, got %d: %s", burnRec.Code, burnRec.Body.String())
	}
	for label, signedURL := range map[string]string{
		"post-burn view-once primary":    voPrimary.URL,
		"post-burn view-once derivative": voThumb.URL,
	} {
		rec := doReq(t, h, http.MethodGet, signedURL, "", nil)
		if rec.Code != http.StatusGone {
			t.Fatalf("%s expected 410 Gone, got %d: %s", label, rec.Code, rec.Body.String())
		}
		if cc := strings.ToLower(rec.Header().Get("Cache-Control")); !strings.Contains(cc, "no-store") {
			t.Fatalf("%s expected Cache-Control containing no-store, got %q", label, rec.Header().Get("Cache-Control"))
		}
	}

	// 3. Normal signed ?download=1 and ?dl=1 GET: 200 + attachment + private, no-store (never public/immutable).
	sep := "&"
	if !strings.Contains(normalImg.URL, "?") {
		sep = "?"
	}
	for _, q := range []string{"download=1", "dl=1"} {
		rec := doReq(t, h, http.MethodGet, normalImg.URL+sep+q, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("normal signed ?%s expected 200, got %d: %s", q, rec.Code, rec.Body.String())
		}
		if cd := strings.ToLower(rec.Header().Get("Content-Disposition")); !strings.Contains(cd, "attachment") {
			t.Fatalf("normal signed ?%s expected attachment Content-Disposition, got %q", q, rec.Header().Get("Content-Disposition"))
		}
		assertNoStoreHeaders("normal signed ?"+q, rec)
	}

	// 4. Normal signed inline GET retains public, max-age=604800, immutable.
	inlineRec := doReq(t, h, http.MethodGet, normalImg.URL, "", nil)
	if inlineRec.Code != http.StatusOK {
		t.Fatalf("normal signed inline expected 200, got %d: %s", inlineRec.Code, inlineRec.Body.String())
	}
	if cc := inlineRec.Header().Get("Cache-Control"); cc != "public, max-age=604800, immutable" {
		t.Fatalf("normal signed inline expected 'public, max-age=604800, immutable', got %q", cc)
	}
	if pragma := inlineRec.Header().Get("Pragma"); pragma != "" {
		t.Fatalf("normal signed inline expected empty Pragma, got %q", pragma)
	}

	// 5. Inline signed GET under KV outage (ttlErr != nil) fails closed against caching (private, no-store).
	failSt.failGetSystemKV.Store(true)
	kvErrRec := doReq(t, h, http.MethodGet, normalImg.URL, "", nil)
	failSt.failGetSystemKV.Store(false)
	if kvErrRec.Code != http.StatusOK {
		t.Fatalf("inline signed GET under KV outage expected 200, got %d: %s", kvErrRec.Code, kvErrRec.Body.String())
	}
	assertNoStoreHeaders("inline signed GET under KV outage", kvErrRec)
}

func TestRound28_T5_P102_RoundVideoUploadDecoupledFromSendVideo(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\x00\x00\x08free")

	uploadKind := func(tok, kind, fname string) *httptest.ResponseRecorder {
		t.Helper()
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		part, err := mw.CreateFormFile("file", fname)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := part.Write(mp4Bytes); err != nil {
			t.Fatalf("write mp4: %v", err)
		}
		_ = mw.WriteField("kind", kind)
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	initKind := func(tok, kind, fname string) *httptest.ResponseRecorder {
		t.Helper()
		return doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", tok, map[string]any{
			"kind":       kind,
			"file_name":  fname,
			"mime_type":  "video/mp4",
			"size_bytes": 1024,
		})
	}

	// 1. allow_send_video=false, allow_video_notes=true, admin_bypass_flags=false:
	//    BOTH /media/upload (kind=video_note) AND /media/upload/init (kind=video_note) SUCCEED,
	//    while kind=video returns 403 on BOTH endpoints!
	sys, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	sys.AdminBypassFlags = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = true
	if err := st.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings(1): %v", err)
	}

	for _, actor := range []struct {
		name string
		tok  string
	}{
		{"member_alice", aliceTok},
		{"admin_no_bypass", adminTok},
	} {
		upVN := uploadKind(actor.tok, "video_note", "round_"+actor.name+".mp4")
		if upVN.Code != http.StatusCreated {
			t.Fatalf("P1-02 [%s] POST /media/upload kind=video_note expected 201 under allow_send_video=false && allow_video_notes=true, got %d: %s", actor.name, upVN.Code, upVN.Body.String())
		}
		initVN := initKind(actor.tok, "video_note", "round_init_"+actor.name+".mp4")
		if initVN.Code != http.StatusOK {
			t.Fatalf("P1-02 [%s] POST /media/upload/init kind=video_note expected 200 under allow_send_video=false && allow_video_notes=true, got %d: %s", actor.name, initVN.Code, initVN.Body.String())
		}
		var initOut struct {
			UploadID string `json:"upload_id"`
		}
		_ = json.Unmarshal(initVN.Body.Bytes(), &initOut)
		if initOut.UploadID != "" {
			_ = doReq(t, h, http.MethodPost, "/api/v1/media/upload/abort", actor.tok, map[string]any{"upload_id": initOut.UploadID})
		}

		upVid := uploadKind(actor.tok, "video", "regular_"+actor.name+".mp4")
		if upVid.Code != http.StatusForbidden {
			t.Fatalf("P1-02 [%s] POST /media/upload kind=video expected 403 under allow_send_video=false, got %d: %s", actor.name, upVid.Code, upVid.Body.String())
		}
		initVid := initKind(actor.tok, "video", "regular_init_"+actor.name+".mp4")
		if initVid.Code != http.StatusForbidden {
			t.Fatalf("P1-02 [%s] POST /media/upload/init kind=video expected 403 under allow_send_video=false, got %d: %s", actor.name, initVid.Code, initVid.Body.String())
		}
	}

	// 2. allow_send_video=true, allow_video_notes=false, admin_bypass_flags=false:
	//    BOTH kind=video_note endpoints return 403, while kind=video succeeds!
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = false
	if err := st.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings(2): %v", err)
	}

	if rec := uploadKind(aliceTok, "video_note", "blocked_round.mp4"); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-02 POST /media/upload kind=video_note expected 403 under allow_video_notes=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := initKind(aliceTok, "video_note", "blocked_round_init.mp4"); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-02 POST /media/upload/init kind=video_note expected 403 under allow_video_notes=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := uploadKind(aliceTok, "video", "allowed_regular.mp4"); rec.Code != http.StatusCreated {
		t.Fatalf("P1-02 POST /media/upload kind=video expected 201 under allow_send_video=true, got %d: %s", rec.Code, rec.Body.String())
	}
	initAllowedVid := initKind(aliceTok, "video", "allowed_regular_init.mp4")
	if initAllowedVid.Code != http.StatusOK {
		t.Fatalf("P1-02 POST /media/upload/init kind=video expected 200 under allow_send_video=true, got %d: %s", initAllowedVid.Code, initAllowedVid.Body.String())
	}
	var allowedOut struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(initAllowedVid.Body.Bytes(), &allowedOut)
	if allowedOut.UploadID != "" {
		_ = doReq(t, h, http.MethodPost, "/api/v1/media/upload/abort", aliceTok, map[string]any{"upload_id": allowedOut.UploadID})
	}
}

func TestRound28_T5_P103_VideoNoteCanonicalCoercionAndAliasParity(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Configure allow_send_video=false, allow_video_notes=true, admin_bypass_flags=false.
	sys, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	sys.AdminBypassFlags = false
	sys.BroadcastPolicy = models.PolicyAllUsers
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowScheduledMessages = true
	if err := st.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// newRound6APITestServer already wires u_r6_alice <-> u_r6_bob for DM send/schedule/broadcast.

	makeMP4 := func(tag byte) []byte {
		return []byte{'\x00', '\x00', '\x00', '\x18', 'f', 't', 'y', 'p', 'm', 'p', '4', '2', '\x00', '\x00', '\x00', '\x00', 'm', 'p', '4', '2', 'i', 's', 'o', 'm', '\x00', '\x00', '\x00', '\x08', 'f', 'r', 'e', 'e', tag}
	}

	uploadMP4 := func(kind, fname string, tag byte) models.MediaFile {
		t.Helper()
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		part, err := mw.CreateFormFile("file", fname)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := part.Write(makeMP4(tag)); err != nil {
			t.Fatalf("write mp4: %v", err)
		}
		_ = mw.WriteField("kind", kind)
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload kind=%s (%s) expected 201, got %d: %s", kind, fname, rec.Code, rec.Body.String())
		}
		var out struct {
			File models.MediaFile `json:"file"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.File.FileID == "" {
			t.Fatalf("decode upload kind=%s: err=%v body=%s", kind, err, rec.Body.String())
		}
		return out.File
	}

	assertCanonicalRoundPayload := func(label string, payloadJSON string) {
		t.Helper()
		var p map[string]any
		if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
			t.Fatalf("%s invalid payload_json %q: %v", label, payloadJSON, err)
		}
		if b, _ := p["is_round"].(bool); !b {
			t.Fatalf("%s expected payload.is_round == true, got %#v (payload=%s)", label, p["is_round"], payloadJSON)
		}
		if b, _ := p["round_message"].(bool); !b {
			t.Fatalf("%s expected payload.round_message == true, got %#v (payload=%s)", label, p["round_message"], payloadJSON)
		}
		if k, _ := p["kind"].(string); k != "video_note" {
			t.Fatalf("%s expected payload.kind == 'video_note', got %#v (payload=%s)", label, p["kind"], payloadJSON)
		}
	}

	// 1. Upload kind=video_note (201) and send via POST /api/v1/messages/send WITHOUT is_round/round_message/kind.
	vn := uploadMP4("video_note", "movie_1080p.mp4", 'A')
	if vn.Kind != "video_note" {
		t.Fatalf("expected kind=video_note, got %q", vn.Kind)
	}
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload": map[string]any{
			"type":      models.MsgTypeVideoNote,
			"file_id":   vn.FileID,
			"url":       vn.URL,
			"width":     1920,
			"height":    1080,
			"file_name": "movie_1080p.mp4",
		},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("P1-03 send bare video_note expected 200, got %d: %s", sendRec.Code, sendRec.Body.String())
	}
	var sendOut struct {
		Message models.AuditMessage `json:"message"`
	}
	if err := json.Unmarshal(sendRec.Body.Bytes(), &sendOut); err != nil || sendOut.Message.MessageID == "" {
		t.Fatalf("decode send bare video_note: err=%v body=%s", err, sendRec.Body.String())
	}
	assertCanonicalRoundPayload("messages/send response", sendOut.Message.PayloadJSON)
	storedSend, err := st.GetAuditMessage(ctx, sendOut.Message.MessageID)
	if err != nil || storedSend == nil {
		t.Fatalf("GetAuditMessage(send): err=%v", err)
	}
	assertCanonicalRoundPayload("messages/send stored", storedSend.PayloadJSON)

	// 1b. Explicit spoofed is_round=false, round_message=false, kind="video" on video_note file MUST STILL coerce!
	spoofSendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"payload": map[string]any{
			"type":          models.MsgTypeVideoNote,
			"file_id":       vn.FileID,
			"url":           vn.URL,
			"is_round":      false,
			"round_message": false,
			"kind":          "video",
		},
	})
	if spoofSendRec.Code != http.StatusOK {
		t.Fatalf("P1-03 send spoofed video_note expected 200, got %d: %s", spoofSendRec.Code, spoofSendRec.Body.String())
	}
	var spoofOut struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(spoofSendRec.Body.Bytes(), &spoofOut)
	assertCanonicalRoundPayload("messages/send spoofed false flags", spoofOut.Message.PayloadJSON)

	// 2. Schedule via POST /api/v1/scheduled WITHOUT round flags -> stored scheduled payload AND due-delivered payload MUST be canonical.
	futureSendAt := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	schedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"send_at":      futureSendAt,
		"payload": map[string]any{
			"type":    models.MsgTypeVideoNote,
			"file_id": vn.FileID,
			"url":     vn.URL,
			"width":   1920,
			"height":  1080,
		},
	})
	if schedRec.Code != http.StatusCreated {
		t.Fatalf("P1-03 POST /scheduled bare video_note expected 201, got %d: %s", schedRec.Code, schedRec.Body.String())
	}
	var schedOut struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	if err := json.Unmarshal(schedRec.Body.Bytes(), &schedOut); err != nil || schedOut.Scheduled.ID == "" {
		t.Fatalf("decode scheduled: err=%v body=%s", err, schedRec.Body.String())
	}
	assertCanonicalRoundPayload("POST /scheduled stored", schedOut.Scheduled.PayloadJSON)

	// 2b. Seed a legacy pending scheduled message WITHOUT round flags in payload and deliver via processDueScheduledMessages.
	legacySchedID := "sch_p103_legacy_vn"
	legacyRaw, _ := json.Marshal(map[string]any{
		"type":    models.MsgTypeVideoNote,
		"file_id": vn.FileID,
		"url":     vn.URL,
		"text":    "legacy_due_vn_marker",
	})
	if err := st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          legacySchedID,
		OwnerUID:    "u_r6_alice",
		ChannelID:   "u_r6_bob",
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(legacyRaw),
		SendAt:      time.Now().UTC().Add(-1 * time.Minute),
		Status:      "pending",
	}); err != nil {
		t.Fatalf("CreateScheduledMessage(legacy): %v", err)
	}
	if delivered := srv.DispatchDueScheduled(ctx); delivered < 1 {
		t.Fatalf("P1-03 DispatchDueScheduled expected >=1 delivered, got %d", delivered)
	}
	histRec := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_alice&channel_type=1&limit=30", bobTok, nil)
	if histRec.Code != http.StatusOK {
		t.Fatalf("history after due scheduled expected 200, got %d: %s", histRec.Code, histRec.Body.String())
	}
	var histOut struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(histRec.Body.Bytes(), &histOut)
	var dueMsg *models.AuditMessage
	for i := range histOut.Messages {
		if strings.Contains(histOut.Messages[i].PayloadJSON, legacySchedID) {
			dueMsg = &histOut.Messages[i]
			break
		}
	}
	if dueMsg == nil {
		t.Fatalf("P1-03 due scheduled message %s not delivered in bob history", legacySchedID)
	}
	assertCanonicalRoundPayload("processDueScheduledMessages delivered", dueMsg.PayloadJSON)

	// 3. Broadcast via POST /api/v1/broadcast/tasks (media_type=9, media_file_id=vn.FileID) -> recipient history payload MUST be canonical!
	bcRec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"title":         "P1-03 round video broadcast",
		"template_text": "hello {nickname}",
		"media_type":    models.MsgTypeVideoNote,
		"media_file_id": vn.FileID,
		"throttle_ms":   0,
		"targets": []map[string]any{
			{"channel_id": "u_r6_bob", "channel_type": 1, "target_name": "Bob"},
		},
	})
	if bcRec.Code != http.StatusCreated {
		t.Fatalf("P1-03 POST /broadcast/tasks video_note expected 201, got %d: %s", bcRec.Code, bcRec.Body.String())
	}
	var bcOut struct {
		Task models.BroadcastTask `json:"task"`
	}
	if err := json.Unmarshal(bcRec.Body.Bytes(), &bcOut); err != nil || bcOut.Task.ID == "" || bcOut.Task.SentCount != 1 {
		t.Fatalf("P1-03 broadcast expected sent_count=1, got %+v body=%s", bcOut.Task, bcRec.Body.String())
	}
	histBC := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_alice&channel_type=1&limit=30", bobTok, nil)
	var histBCOut struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(histBC.Body.Bytes(), &histBCOut)
	var bcMsg *models.AuditMessage
	for i := range histBCOut.Messages {
		if strings.Contains(histBCOut.Messages[i].PayloadJSON, bcOut.Task.ID) {
			bcMsg = &histBCOut.Messages[i]
			break
		}
	}
	if bcMsg == nil {
		t.Fatalf("P1-03 broadcast message %s not found in bob history", bcOut.Task.ID)
	}
	assertCanonicalRoundPayload("executeBroadcast delivered", bcMsg.PayloadJSON)

	// 4. Alias normalization (round_video & roundvideo) on BOTH /media/upload & /media/upload/init + send parity!
	for idx, alias := range []string{"round_video", "roundvideo"} {
		mfAlias := uploadMP4(alias, "alias_"+alias+".mp4", byte('B'+idx))
		if mfAlias.Kind != "video_note" {
			t.Fatalf("P1-03 /media/upload kind=%s expected normalized Kind=='video_note', got %q", alias, mfAlias.Kind)
		}
		if dbMF, dbErr := st.GetMediaFile(ctx, mfAlias.FileID); dbErr != nil || dbMF == nil || dbMF.Kind != "video_note" {
			t.Fatalf("P1-03 stored MediaFile kind=%s expected 'video_note', got %+v err=%v", alias, dbMF, dbErr)
		}
		sendAlias := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id":   "u_r6_bob",
			"channel_type": 1,
			"payload": map[string]any{
				"type":    models.MsgTypeVideoNote,
				"file_id": mfAlias.FileID,
				"url":     mfAlias.URL,
				"kind":    alias,
			},
		})
		if sendAlias.Code != http.StatusOK {
			t.Fatalf("P1-03 send alias=%s expected 200, got %d: %s", alias, sendAlias.Code, sendAlias.Body.String())
		}
		var aliasOut struct {
			Message models.AuditMessage `json:"message"`
		}
		_ = json.Unmarshal(sendAlias.Body.Bytes(), &aliasOut)
		assertCanonicalRoundPayload("send alias="+alias, aliasOut.Message.PayloadJSON)

		initAlias := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
			"kind":       alias,
			"file_name":  "init_" + alias + ".mp4",
			"mime_type":  "video/mp4",
			"size_bytes": 1024,
		})
		if initAlias.Code != http.StatusOK {
			t.Fatalf("P1-03 /media/upload/init kind=%s expected 200, got %d: %s", alias, initAlias.Code, initAlias.Body.String())
		}
		var initOut struct {
			UploadID string `json:"upload_id"`
		}
		_ = json.Unmarshal(initAlias.Body.Bytes(), &initOut)
		if initOut.UploadID == "" {
			t.Fatalf("P1-03 /media/upload/init kind=%s missing upload_id", alias)
		}
		srv.directUploadMu.Lock()
		sess := srv.directUploads[initOut.UploadID]
		sessKind := ""
		if sess != nil {
			sessKind = sess.Kind
		}
		srv.directUploadMu.Unlock()
		if sessKind != "video_note" {
			t.Fatalf("P1-03 directUploadSession kind=%s expected normalized 'video_note', got %q", alias, sessKind)
		}
		_ = doReq(t, h, http.MethodPost, "/api/v1/media/upload/abort", aliceTok, map[string]any{"upload_id": initOut.UploadID})
	}

	// 5. Security guard: pre-existing regular kind="video" file CANNOT bypass allow_send_video=false via is_round=true,
	//    AND when allow_send_video=true, sending kind="video" with is_round=true still stamps canonical round metadata!
	regMF := &models.MediaFile{
		FileID:      "f_p103_regular_vid",
		UploaderUID: "u_r6_alice",
		Kind:        "video",
		FileName:    "regular.mp4",
		MimeType:    "video/mp4",
		SizeBytes:   1024,
		StorageKey:  "blobs/p103_regular.mp4",
		CreatedAt:   time.Now(),
	}
	if err := st.SaveMediaFile(ctx, regMF); err != nil {
		t.Fatalf("SaveMediaFile(regular): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"is_round":     true,
		"payload": map[string]any{
			"type":     models.MsgTypeVideoNote,
			"file_id":  regMF.FileID,
			"is_round": true,
		},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-03 regular kind=video with is_round=true under allow_send_video=false expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	sys.Features.AllowSendVideo = true
	_ = st.UpdateSettings(ctx, sys)
	regRoundRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"is_round":     true,
		"payload": map[string]any{
			"type":     models.MsgTypeVideoNote,
			"file_id":  regMF.FileID,
			"is_round": true,
		},
	})
	if regRoundRec.Code != http.StatusOK {
		t.Fatalf("P1-03 regular kind=video with is_round=true under allow_send_video=true expected 200, got %d: %s", regRoundRec.Code, regRoundRec.Body.String())
	}
	var regRoundOut struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(regRoundRec.Body.Bytes(), &regRoundOut)
	assertCanonicalRoundPayload("regular video sent as round", regRoundOut.Message.PayloadJSON)
}

