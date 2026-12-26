package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/wshub"

	"github.com/pion/webrtc/v4"
)

func makeR28TestOfferSDP(t *testing.T, withVideo bool) string {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	audTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeOpus,
		ClockRate: 48000,
		Channels:  2,
	}, "r28-aud", "r28-stream")
	if err != nil {
		t.Fatalf("NewTrackLocalStaticRTP audio: %v", err)
	}
	if _, err := pc.AddTrack(audTr); err != nil {
		t.Fatalf("AddTrack audio: %v", err)
	}
	if withVideo {
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeVP8,
			ClockRate: 90000,
		}, "r28-vid", "r28-stream")
		if err != nil {
			t.Fatalf("NewTrackLocalStaticRTP video: %v", err)
		}
		if _, err := pc.AddTrack(vidTr); err != nil {
			t.Fatalf("AddTrack video: %v", err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}
	return offer.SDP
}

func enableR28GroupCallFlags(t *testing.T, srv *Server, adminTok string) {
	t.Helper()
	rec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_group_call":   true,
			"allow_video_call":   true,
			"allow_screen_share": true,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable group call flags expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func wireInProcessSFU(t *testing.T, srv *Server, secret string) *sfu.Engine {
	t.Helper()
	eng, err := sfu.NewEngine(sfu.EngineConfig{
		UseEphemeralPort: true,
		PublicIP:         "127.0.0.1",
		MaxVoicePerRoom:  30,
		MaxVideoPerRoom:  9,
	})
	if err != nil {
		t.Fatalf("sfu.NewEngine: %v", err)
	}
	sfuHTTP := sfu.NewHTTPServer(eng, sfu.HTTPServerConfig{SharedSecret: secret})
	sfuTS := httptest.NewServer(sfuHTTP.Handler())
	t.Cleanup(func() {
		sfuTS.Close()
		_ = eng.Close()
	})
	srv.SetSFUClient(sfu.NewClient(sfuTS.URL, secret))
	return eng
}

func TestRound28_SRV06_GroupCallJoinMutedAdminMuteAndSFUMediaSync(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	enableR28GroupCallFlags(t, srv, adminTok)
	eng := wireInProcessSFU(t, srv, "r28-api-sfu-secret")

	const gid = "g_r28_srv06"
	if err := st.CreateGroup(ctx, &models.Group{
		GroupID:  gid,
		Name:     "R28 SRV-06 群",
		OwnerUID: "u_r6_alice",
		Kind:     models.GroupKindGroup,
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})

	// Alice (owner) starts group call.
	startRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call", aliceTok, map[string]any{
		"title": "全员静音测试房",
	})
	if startRec.Code != http.StatusOK {
		t.Fatalf("start call expected 200, got %d: %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		Call models.GroupCall `json:"call"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startResp)
	callID := startResp.Call.CallID
	if callID == "" {
		t.Fatalf("empty call_id")
	}

	// Enable JoinMuted on the call.
	if err := st.UpdateGroupCallJoinMuted(ctx, callID, true); err != nil {
		t.Fatalf("UpdateGroupCallJoinMuted: %v", err)
	}

	// 1. Non-admin Bob calls REST /join with is_muted=false -> MUST be forced muted=true & can_self_unmute=false.
	joinRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", bobTok, map[string]any{
		"is_muted": false,
	})
	if joinRec.Code != http.StatusOK {
		t.Fatalf("bob join expected 200, got %d: %s", joinRec.Code, joinRec.Body.String())
	}
	gc, err := st.GetGroupCall(ctx, callID)
	if err != nil {
		t.Fatalf("GetGroupCall: %v", err)
	}
	bobP, ok := findGroupCallParticipant(gc, "u_r6_bob")
	if !ok || !bobP.IsMuted || bobP.CanSelfUnmute {
		t.Fatalf("expected bob forced muted & can_self_unmute=false under JoinMuted, got ok=%v muted=%v canSelfUnmute=%v", ok, bobP.IsMuted, bobP.CanSelfUnmute)
	}

	// 2. Non-admin Bob attempts self-unmute -> MUST fail with HTTP 403 CHAT_ADMIN_REQUIRED.
	unmuteRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{
		"is_muted": false,
	})
	if unmuteRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bob self-unmute, got %d: %s", unmuteRec.Code, unmuteRec.Body.String())
	}
	var errBody map[string]any
	_ = json.Unmarshal(unmuteRec.Body.Bytes(), &errBody)
	if errBody["code"] != "CHAT_ADMIN_REQUIRED" {
		t.Fatalf("expected code=CHAT_ADMIN_REQUIRED, got %v", errBody)
	}

	// 3. Non-admin Bob attempts SFU join with muted=false -> MUST stay muted=true & can_self_unmute=false in Store AND SFU!
	sfuJoinRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call/sfu-join", bobTok, map[string]any{
		"call_id":   callID,
		"sdp_offer": makeR28TestOfferSDP(t, true),
		"muted":     false,
		"has_video": false,
	})
	if sfuJoinRec.Code != http.StatusOK {
		t.Fatalf("bob sfu-join expected 200, got %d: %s", sfuJoinRec.Code, sfuJoinRec.Body.String())
	}
	gc, _ = st.GetGroupCall(ctx, callID)
	bobP, _ = findGroupCallParticipant(gc, "u_r6_bob")
	if !bobP.IsMuted || bobP.CanSelfUnmute {
		t.Fatalf("expected bob still muted & can_self_unmute=false after sfu-join, got muted=%v canSelfUnmute=%v", bobP.IsMuted, bobP.CanSelfUnmute)
	}
	rs, err := eng.GetRoom(callID)
	if err != nil {
		t.Fatalf("eng.GetRoom: %v", err)
	}
	findSFUPeer := func(room *sfu.RoomState, pid string) (sfu.ParticipantState, bool) {
		for _, p := range room.Participants {
			if p.PeerID == pid {
				return p, true
			}
		}
		return sfu.ParticipantState{}, false
	}
	bobSFU, foundSFU := findSFUPeer(rs, "u_r6_bob")
	if !foundSFU || !bobSFU.Muted {
		t.Fatalf("expected bob muted in real SFU room under JoinMuted, got found=%v muted=%v", foundSFU, bobSFU.Muted)
	}

	// 4. Owner Alice joins via SFU with muted=false -> admin bypasses JoinMuted cleanly.
	aliceSFURec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call/sfu-join", aliceTok, map[string]any{
		"call_id":   callID,
		"sdp_offer": makeR28TestOfferSDP(t, false),
		"muted":     false,
	})
	if aliceSFURec.Code != http.StatusOK {
		t.Fatalf("alice sfu-join expected 200, got %d: %s", aliceSFURec.Code, aliceSFURec.Body.String())
	}
	gc, _ = st.GetGroupCall(ctx, callID)
	aliceP, _ := findGroupCallParticipant(gc, "u_r6_alice")
	if aliceP.IsMuted || !aliceP.CanSelfUnmute {
		t.Fatalf("expected group owner alice unmuted with can_self_unmute=true, got muted=%v canSelfUnmute=%v", aliceP.IsMuted, aliceP.CanSelfUnmute)
	}

	// 5. Non-participant PATCH must return 404 before SFU/store mutation.
	nonPartRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_missing", aliceTok, map[string]any{
		"is_muted": true,
	})
	if nonPartRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-participant update, got %d: %s", nonPartRec.Code, nonPartRec.Body.String())
	}

	// 6. Owner Alice unmutes Bob -> restores can_self_unmute=true in store & unmutes in SFU.
	adminUnmuteRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", aliceTok, map[string]any{
		"is_muted": false,
	})
	if adminUnmuteRec.Code != http.StatusOK {
		t.Fatalf("alice unmute bob expected 200, got %d: %s", adminUnmuteRec.Code, adminUnmuteRec.Body.String())
	}
	gc, _ = st.GetGroupCall(ctx, callID)
	bobP, _ = findGroupCallParticipant(gc, "u_r6_bob")
	rs, _ = eng.GetRoom(callID)
	bobSFU, _ = findSFUPeer(rs, "u_r6_bob")
	if bobP.IsMuted || !bobP.CanSelfUnmute || bobSFU.Muted {
		t.Fatalf("expected bob unmuted & can_self_unmute=true in store+SFU, got storeMuted=%v canSelfUnmute=%v sfuMuted=%v",
			bobP.IsMuted, bobP.CanSelfUnmute, bobSFU.Muted)
	}

	// Now Bob can self-mute and self-unmute!
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_muted": true}); rec.Code != http.StatusOK {
		t.Fatalf("bob self-mute expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_muted": false}); rec.Code != http.StatusOK {
		t.Fatalf("bob self-unmute after admin restore expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Turn JoinMuted=false, then Alice admin-mutes Bob -> persists can_self_unmute=false & blocks re-join bypass!
	_ = st.UpdateGroupCallJoinMuted(ctx, callID, false)
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", aliceTok, map[string]any{"is_muted": true}); rec.Code != http.StatusOK {
		t.Fatalf("alice admin-mute bob expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	gc, _ = st.GetGroupCall(ctx, callID)
	bobP, _ = findGroupCallParticipant(gc, "u_r6_bob")
	if !bobP.IsMuted || bobP.CanSelfUnmute {
		t.Fatalf("expected admin mute to persist can_self_unmute=false, got muted=%v canSelfUnmute=%v", bobP.IsMuted, bobP.CanSelfUnmute)
	}
	// Bob re-joining via /join with is_muted=false cannot bypass admin mute.
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", bobTok, map[string]any{"is_muted": false}); rec.Code != http.StatusOK {
		t.Fatalf("bob re-join expected 200, got %d", rec.Code)
	}
	gc, _ = st.GetGroupCall(ctx, callID)
	bobP, _ = findGroupCallParticipant(gc, "u_r6_bob")
	if !bobP.IsMuted || bobP.CanSelfUnmute {
		t.Fatalf("bob re-join bypassed admin mute! muted=%v canSelfUnmute=%v", bobP.IsMuted, bobP.CanSelfUnmute)
	}

	// 8. REST PATCH is_video_on / is_presenting syncs live to real in-process SFU!
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_video_on": true}); rec.Code != http.StatusOK {
		t.Fatalf("bob video on expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rs, _ = eng.GetRoom(callID)
	bobSFU, _ = findSFUPeer(rs, "u_r6_bob")
	if !bobSFU.HasVideo {
		t.Fatalf("expected SFU HasVideo=true after REST PATCH is_video_on=true")
	}

	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_video_on": false}); rec.Code != http.StatusOK {
		t.Fatalf("bob video off expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rs, _ = eng.GetRoom(callID)
	bobSFU, _ = findSFUPeer(rs, "u_r6_bob")
	if bobSFU.HasVideo {
		t.Fatalf("expected SFU HasVideo=false after REST PATCH is_video_on=false")
	}

	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_presenting": true}); rec.Code != http.StatusOK {
		t.Fatalf("bob presenting on expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rs, _ = eng.GetRoom(callID)
	bobSFU, _ = findSFUPeer(rs, "u_r6_bob")
	if !bobSFU.HasPresentation {
		t.Fatalf("expected SFU HasPresentation=true after REST PATCH is_presenting=true")
	}

	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_presenting": false}); rec.Code != http.StatusOK {
		t.Fatalf("bob presenting off expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rs, _ = eng.GetRoom(callID)
	bobSFU, _ = findSFUPeer(rs, "u_r6_bob")
	if bobSFU.HasPresentation {
		t.Fatalf("expected SFU HasPresentation=false after REST PATCH is_presenting=false")
	}
}

func TestRound28_SRV08_InternalSFUWebhookEvents(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	enableR28GroupCallFlags(t, srv, adminTok)

	const gid = "g_r28_srv08_hook"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "Webhook Test Group", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})

	startRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call", aliceTok, map[string]any{"title": "Webhook Room"})
	if startRec.Code != http.StatusOK {
		t.Fatalf("start call: %d %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		Call models.GroupCall `json:"call"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startResp)
	callID := startResp.Call.CallID

	_ = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", bobTok, map[string]any{})

	callWebhook := func(secretHeader string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/sfu/events", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if secretHeader != "" {
			req.Header.Set(sfu.HeaderSFUSecret, secretHeader)
		}
		rec := httptest.NewRecorder()
		srv.handleInternalSFUEvents(rec, req)
		return rec
	}

	// 1. Empty configured secret MUST fail-closed with 401.
	srv.SetSFUClient(sfu.NewClient("http://127.0.0.1:18811", ""))
	if rec := callWebhook("", map[string]any{"event": "renegotiation_needed", "room_id": callID, "peer_id": "u_r6_bob"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed with empty secret, got %d", rec.Code)
	}
	if rec := callWebhook("anything", map[string]any{"event": "renegotiation_needed", "room_id": callID, "peer_id": "u_r6_bob"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed when configured secret empty, got %d", rec.Code)
	}

	// Capture hub events emitted by handleInternalSFUEvents.
	var evMu sync.Mutex
	var captured []struct {
		uids []string
		evt  wshub.Event
	}
	srv.hub.AddEventListener(func(uids []string, evt wshub.Event) {
		evMu.Lock()
		captured = append(captured, struct {
			uids []string
			evt  wshub.Event
		}{uids: append([]string(nil), uids...), evt: evt})
		evMu.Unlock()
	})

	// 2. Non-empty secret: wrong/missing and whitespace-padded headers MUST be rejected with 401 and 0 hub pushes.
	const secret = "r28-internal-webhook-secret"
	srv.SetSFUClient(sfu.NewClient("http://127.0.0.1:18811", secret))
	for _, bad := range []struct {
		name   string
		header string
	}{
		{"wrong_secret", "wrong-secret"},
		{"leading_spaces", "  " + secret},
		{"trailing_spaces", secret + "  "},
	} {
		evMu.Lock()
		captured = nil
		evMu.Unlock()
		rec := callWebhook(bad.header, map[string]any{
			"event":   "renegotiation_needed",
			"room_id": callID,
			"peer_id": "u_r6_bob",
			"reason":  "track_added",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: expected 401, got %d: %s", bad.name, rec.Code, rec.Body.String())
		}
		evMu.Lock()
		pushes := len(captured)
		evMu.Unlock()
		if pushes != 0 {
			t.Fatalf("%s: expected 0 hub pushes on rejected secret, got %d", bad.name, pushes)
		}
	}

	// 3. Valid secret + renegotiation_needed -> relays WS group_call.signal with signal_type=sfu_renegotiate.
	rec := callWebhook(secret, map[string]any{
		"event":   "renegotiation_needed",
		"room_id": callID,
		"peer_id": "u_r6_bob",
		"reason":  "track_added",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid webhook, got %d: %s", rec.Code, rec.Body.String())
	}
	evMu.Lock()
	var foundSignal bool
	for _, c := range captured {
		if c.evt.Type == "group_call.signal" && len(c.uids) == 1 && c.uids[0] == "u_r6_bob" {
			var p map[string]any
			_ = json.Unmarshal(c.evt.Payload, &p)
			if p["signal_type"] == "sfu_renegotiate" && p["call_id"] == callID && p["group_id"] == gid && p["peer_id"] == "u_r6_bob" && p["reason"] == "track_added" && p["from_uid"] == "sfu" {
				foundSignal = true
			}
		}
	}
	captured = nil
	evMu.Unlock()
	if !foundSignal {
		t.Fatalf("expected group_call.signal(sfu_renegotiate) delivered to u_r6_bob")
	}

	// 4. Valid secret + disconnected for bob -> removes bob from store and broadcasts group_call.updated (origin=rest).
	discRec := callWebhook(secret, map[string]any{
		"event":   "disconnected",
		"room_id": callID,
		"peer_id": "u_r6_bob",
		"reason":  "disconnect_timeout",
	})
	if discRec.Code != http.StatusOK {
		t.Fatalf("disconnected webhook expected 200, got %d: %s", discRec.Code, discRec.Body.String())
	}
	gcAfter, _ := st.GetGroupCall(ctx, callID)
	if _, stillIn := findGroupCallParticipant(gcAfter, "u_r6_bob"); stillIn {
		t.Fatalf("expected bob removed from group call after disconnected webhook")
	}
	evMu.Lock()
	foundUpdated := false
	for _, c := range captured {
		if c.evt.Type == "group_call.updated" {
			var p map[string]any
			_ = json.Unmarshal(c.evt.Payload, &p)
			if p["origin"] == "rest" {
				foundUpdated = true
			}
		}
	}
	captured = nil
	evMu.Unlock()
	if !foundUpdated {
		t.Fatalf("expected group_call.updated(origin=rest) broadcast after bob disconnect")
	}

	// 5. Last participant (alice) disconnected -> ends call & broadcasts group_call.ended.
	discAlice := callWebhook(secret, map[string]any{
		"event":   "peer_disconnected",
		"room_id": callID,
		"peer_id": "u_r6_alice",
	})
	if discAlice.Code != http.StatusOK {
		t.Fatalf("alice disconnect expected 200, got %d", discAlice.Code)
	}
	gcEnded, _ := st.GetGroupCall(ctx, callID)
	if gcEnded.IsActive {
		t.Fatalf("expected call ended after last participant disconnected")
	}
	evMu.Lock()
	foundEnded := false
	for _, c := range captured {
		if c.evt.Type == "group_call.ended" {
			foundEnded = true
		}
	}
	evMu.Unlock()
	if !foundEnded {
		t.Fatalf("expected group_call.ended broadcast after last participant disconnected")
	}
}

func TestRound28_SRV19_BannedMemberAndKickedCreatorEnforcement(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	enableR28GroupCallFlags(t, srv, adminTok)
	wireInProcessSFU(t, srv, "r28-srv19-secret")

	const gid = "g_r28_srv19"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "SRV-19 Ban Test", OwnerUID: "u_r6_alice", Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, gid, []string{"u_r6_alice", "u_r6_bob"})

	// Regular member Bob creates the call (CreatorUID == u_r6_bob).
	startRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call", bobTok, map[string]any{"title": "Bob Call"})
	if startRec.Code != http.StatusOK {
		t.Fatalf("bob start call expected 200, got %d: %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		Call models.GroupCall `json:"call"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startResp)
	callID := startResp.Call.CallID

	// Alice joins so both are participants.
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", aliceTok, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("alice join expected 200, got %d", rec.Code)
	}

	// Create an unrelated non-member outsider account for cross-group IDOR / leave verification.
	outsider := &models.User{
		UID:      "u_r28_outsider",
		Username: "r28_outsider",
		Nickname: "局外人",
		Phone:    "13800138099",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, outsider)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_r28_outsider", UID: outsider.UID, Platform: "web", DeviceName: "OutsiderTest", LastActiveAt: time.Now()})
	outsiderTok, err := srv.signJWTWithSession(outsider, "sess_r28_outsider")
	if err != nil {
		t.Fatalf("signJWTWithSession outsider: %v", err)
	}

	var hubMu sync.Mutex
	var hubBroadcasts []wshub.Event
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		hubMu.Lock()
		hubBroadcasts = append(hubBroadcasts, evt)
		hubMu.Unlock()
	})
	resetHub := func() {
		hubMu.Lock()
		hubBroadcasts = nil
		hubMu.Unlock()
	}
	hubCount := func() int {
		hubMu.Lock()
		defer hubMu.Unlock()
		return len(hubBroadcasts)
	}

	// 1. Ban Bob (while still listed as group member in memory store) -> GET active/by-id, join, sfu-join, update, signal, and discard ALL rejected with 403!
	if err := st.AddGroupBan(ctx, gid, "u_r6_bob"); err != nil {
		t.Fatalf("AddGroupBan: %v", err)
	}

	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/groups/"+gid+"/call", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob GET /groups/{gid}/call expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/calls/group/"+callID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob GET /calls/group/{callID} expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/join", bobTok, map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob /join expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+gid+"/call/sfu-join", bobTok, map[string]any{
		"call_id":   callID,
		"sdp_offer": makeR28TestOfferSDP(t, false),
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob /sfu-join expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/calls/group/"+callID+"/participants/u_r6_bob", bobTok, map[string]any{"is_muted": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob PATCH participant expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/signal", bobTok, map[string]any{
		"to_uid":      "u_r6_alice",
		"signal_type": "speaking",
		"payload":     map[string]any{"speaking": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("banned bob /signal expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/calls/group/"+callID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("banned creator bob DELETE call expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1b. Active in-call participant Bob banned mid-call CAN still cleanly POST /leave!
	resetHub()
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/leave", bobTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("mid-call banned participant bob POST /leave expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	gcAfterLeave, _ := st.GetGroupCall(ctx, callID)
	if _, stillIn := findGroupCallParticipant(gcAfterLeave, "u_r6_bob"); stillIn {
		t.Fatalf("expected banned mid-call bob removed after clean POST /leave")
	}
	if hubCount() == 0 {
		t.Fatalf("expected group_call.updated broadcast after active participant bob left")
	}

	// 1c. Now banned Bob is NOT in call -> POST /leave MUST return 403 with 0 hub broadcasts and zero call leak!
	resetHub()
	bannedLeaveRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/leave", bobTok, nil)
	if bannedLeaveRec.Code != http.StatusForbidden {
		t.Fatalf("banned bob (not in call) POST /leave expected 403, got %d: %s", bannedLeaveRec.Code, bannedLeaveRec.Body.String())
	}
	if strings.Contains(bannedLeaveRec.Body.String(), "participants") || hubCount() != 0 {
		t.Fatalf("banned bob POST /leave leaked data or broadcast: hubCount=%d body=%s", hubCount(), bannedLeaveRec.Body.String())
	}

	// 1d. Unrelated non-member outsider POST /leave MUST return 403 with 0 hub broadcasts and zero call leak!
	resetHub()
	outsiderLeaveRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/leave", outsiderTok, nil)
	if outsiderLeaveRec.Code != http.StatusForbidden {
		t.Fatalf("non-member outsider POST /leave expected 403, got %d: %s", outsiderLeaveRec.Code, outsiderLeaveRec.Body.String())
	}
	if strings.Contains(outsiderLeaveRec.Body.String(), "participants") || hubCount() != 0 {
		t.Fatalf("outsider POST /leave leaked data or broadcast: hubCount=%d body=%s", hubCount(), outsiderLeaveRec.Body.String())
	}

	// 2. Unban Bob (still member, NOT in call): idempotent POST /leave returns 200 {"left": true} with 0 leak and 0 broadcasts;
	//    then KICK Bob -> kicked creator Bob STILL rejected with 403 on DELETE!
	_ = st.RemoveGroupBan(ctx, gid, "u_r6_bob")
	resetHub()
	noopLeaveRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/calls/group/"+callID+"/leave", bobTok, nil)
	if noopLeaveRec.Code != http.StatusOK {
		t.Fatalf("unbanned member (not in call) POST /leave expected 200, got %d: %s", noopLeaveRec.Code, noopLeaveRec.Body.String())
	}
	if strings.Contains(noopLeaveRec.Body.String(), `"call"`) || hubCount() != 0 {
		t.Fatalf("unbanned non-participant POST /leave must not leak call or broadcast: hubCount=%d body=%s", hubCount(), noopLeaveRec.Body.String())
	}
	_ = st.RemoveGroupMember(ctx, gid, "u_r6_bob")
	if rec := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/calls/group/"+callID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("kicked creator bob DELETE call expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Active unbanned group owner Alice can still discard the call cleanly.
	if rec := doReq(t, srv.Handler(), http.MethodDelete, "/api/v1/calls/group/"+callID, aliceTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("owner alice DELETE call expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Broadcast channel defense-in-depth: non-admin subscriber CANNOT auto-create a call via /sfu-join when no active call exists!
	const chanID = "ch_r28_srv19_broadcast"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: chanID, Name: "R28 广播频道", OwnerUID: "u_r6_alice", Kind: models.GroupKindChannel})
	_ = st.AddGroupMembers(ctx, chanID, []string{"u_r6_alice", "u_r6_bob"})

	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+chanID+"/call/sfu-join", bobTok, map[string]any{
		"sdp_offer": makeR28TestOfferSDP(t, false),
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin channel subscriber /sfu-join auto-create expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if activeChCall, err := st.GetActiveGroupCallByGroup(ctx, chanID); err == nil && activeChCall != nil && activeChCall.IsActive {
		t.Fatalf("non-admin channel subscriber unexpectedly created active call %s", activeChCall.CallID)
	}
	// Channel owner Alice CAN start the broadcast call via /sfu-join, after which subscriber Bob can join it.
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+chanID+"/call/sfu-join", aliceTok, map[string]any{
		"sdp_offer": makeR28TestOfferSDP(t, false),
	}); rec.Code != http.StatusOK {
		t.Fatalf("channel owner alice /sfu-join expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/groups/"+chanID+"/call/sfu-join", bobTok, map[string]any{
		"sdp_offer": makeR28TestOfferSDP(t, false),
	}); rec.Code != http.StatusOK {
		t.Fatalf("channel subscriber bob joining active call via /sfu-join expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRound28_SRV20_StoryFeatureGates(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	if err := st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "r28_story_gate_img",
		UploaderUID: "u_r6_alice",
		Kind:        "image",
		FileName:    "gate.jpg",
		MimeType:    "image/jpeg",
		SizeBytes:   128,
	}); err != nil {
		t.Fatalf("SaveMediaFile: %v", err)
	}

	// Enable stories & reactions, create a story as Alice.
	if rec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_stories":   true,
			"allow_reactions": true,
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("enable stories expected 200, got %d", rec.Code)
	}
	createRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_type":    "image",
		"media_file_id": "r28_story_gate_img",
		"media_url":     "/api/v1/media/r28_story_gate_img",
		"caption":       "R28 Story Gate Test",
		"privacy":       "everyone",
	})
	if createRec.Code != http.StatusCreated && createRec.Code != http.StatusOK {
		t.Fatalf("create story expected 201/200, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createResp)
	storyID := createResp.Story.StoryID
	if storyID == "" {
		t.Fatalf("empty story_id")
	}

	// 1. Disable allow_stories (while allow_reactions=true) -> view, react, and list viewers MUST all return 403 for non-admins.
	if rec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_stories":   false,
			"allow_reactions": true,
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("disable stories expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories/"+storyID+"/view", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("handleViewStory expected 403 when allow_stories=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories/"+storyID+"/react", bobTok, map[string]any{"reaction": "🔥"}); rec.Code != http.StatusForbidden {
		t.Fatalf("handleReactStory expected 403 when allow_stories=false, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/stories/"+storyID+"/viewers", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("handleListStoryViewers expected 403 when allow_stories=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Re-enable allow_stories=true, disable allow_reactions=false -> view & viewers succeed (200), react still blocked (403).
	if rec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_stories":   true,
			"allow_reactions": false,
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("toggle reactions off expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories/"+storyID+"/view", bobTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("handleViewStory expected 200 when allow_stories=true, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/stories/"+storyID+"/viewers", aliceTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("handleListStoryViewers expected 200 when allow_stories=true, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories/"+storyID+"/react", bobTok, map[string]any{"reaction": "🔥"}); rec.Code != http.StatusForbidden {
		t.Fatalf("handleReactStory expected 403 when allow_reactions=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Re-enable allow_reactions=true -> react succeeds (200).
	if rec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_stories":   true,
			"allow_reactions": true,
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("re-enable reactions expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories/"+storyID+"/react", bobTok, map[string]any{"reaction": "🔥"}); rec.Code != http.StatusOK {
		t.Fatalf("handleReactStory expected 200 when both flags enabled, got %d: %s", rec.Code, rec.Body.String())
	}
}
