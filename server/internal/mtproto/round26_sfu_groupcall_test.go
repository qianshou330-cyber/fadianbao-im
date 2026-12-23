package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/pion/webrtc/v4"
)

func TestRound26SFUUnifiedMTProtoAndWebGroupCallE2E(t *testing.T) {
	// 1. Boot a real in-process Go Pion SFU engine + loopback HTTP control server
	eng, err := sfu.NewEngine(sfu.EngineConfig{
		UseEphemeralPort: true,
		PublicIP:         "127.0.0.1",
		MaxVoicePerRoom:  30,
		MaxVideoPerRoom:  9,
	})
	if err != nil {
		t.Fatalf("sfu.NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	const sfuSecret = "r26-test-sfu-secret-only"
	sfuTS := httptest.NewServer(sfu.NewHTTPServer(eng, sfu.HTTPServerConfig{SharedSecret: sfuSecret}).Handler())
	defer sfuTS.Close()

	sfuClient := sfu.NewClient(sfuTS.URL, sfuSecret)

	gw, st, srv := newRound3TestGateway(t)
	srv.SetSFUClient(sfuClient)
	ctx := context.Background()

	// Verify Inspector Probe #15 (sfu_health) passes against live SFU sidecar
	probeRes := srv.RunInspectorProbe(ctx, "sfu_health")
	if !probeRes.Passed || !strings.Contains(probeRes.Detail, "sfu healthy") {
		t.Fatalf("expected sfu_health probe PASS, got passed=%v detail=%q", probeRes.Passed, probeRes.Detail)
	}

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	grp := &models.Group{
		GroupID:  "g_r26_sfu_e2e",
		Name:     "Round26 SFU 语音房",
		OwnerUID: u1.UID,
		Kind:     models.GroupKindGroup,
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID}); err != nil {
		t.Fatalf("AddGroupMembers: %v", err)
	}
	gw.idMap.SeedFromStore(ctx, st)

	sess1 := newTestLiveSession(u1.UID, 26001, 26101)
	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)
	inPeer := &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH}

	// 2. Default allow_group_call=false -> strictly GROUPCALL_FORBIDDEN
	if _, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:  inPeer,
		Title: "Blocked Call",
	}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
		t.Fatalf("expected GROUPCALL_FORBIDDEN when allow_group_call=false, got %v", err)
	}

	// 3. Enable allow_group_call + allow_video_call + allow_screen_share
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowScreenShare = true
	if err := st.UpdateSettings(ctx, curSet); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// 4. Native client A creates group call via MTProto PhoneCreateGroupCall
	createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:     inPeer,
		RandomID: 12345,
		Title:    "四端同房群通话",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	createUpd, ok := createObj.(*tg.Updates)
	if !ok || len(createUpd.Updates) == 0 {
		t.Fatalf("expected tg.Updates with UpdateGroupCall, got %T", createObj)
	}
	ug, ok := createUpd.Updates[0].(*tg.UpdateGroupCall)
	if !ok {
		t.Fatalf("expected UpdateGroupCall, got %T", createUpd.Updates[0])
	}
	gcObj, ok := ug.Call.(*tg.GroupCall)
	if !ok || gcObj.ID == 0 || gcObj.Title != "四端同房群通话" {
		t.Fatalf("unexpected GroupCall: %#v", ug.Call)
	}
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	// 5. Verify ChannelFull.Call exposes active InputGroupCall to native clients
	fullObj, err := callRPC(t, gw, sess1, &tg.ChannelsGetFullChannelRequest{
		Channel: &tg.InputChannel{ChannelID: chanID, AccessHash: chanAH},
	})
	if err != nil {
		t.Fatalf("ChannelsGetFullChannel: %v", err)
	}
	cf := fullObj.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull)
	if cf.Call == nil || cf.Call.(*tg.InputGroupCall).ID != gcObj.ID {
		t.Fatalf("expected ChannelFull.Call ID=%d, got %#v", gcObj.ID, cf.Call)
	}

	// 6. Native client A joins via MTProto PhoneJoinGroupCall with official tgcalls DataJSON
	tgJoinPayload := `{"ufrag":"tgA12345","pwd":"tgA123456789012345678901234","fingerprints":[{"hash":"sha-256","setup":"active","fingerprint":"AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99"}],"ssrc":100200300}`
	joinObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: true,
		Params:       tg.DataJSON{Data: tgJoinPayload},
	})
	if err != nil {
		t.Fatalf("PhoneJoinGroupCall: %v", err)
	}
	joinUpd := joinObj.(*tg.Updates)
	var connUpd *tg.UpdateGroupCallConnection
	for _, u := range joinUpd.Updates {
		if cu, ok := u.(*tg.UpdateGroupCallConnection); ok && !cu.Presentation {
			connUpd = cu
		}
	}
	if connUpd == nil || !strings.Contains(connUpd.Params.Data, `"transport"`) || !strings.Contains(connUpd.Params.Data, `"candidates"`) {
		t.Fatalf("expected valid tgcalls UpdateGroupCallConnection JSON, got %#v", connUpd)
	}
	if !strings.Contains(connUpd.Params.Data, `"endpoint":"v_`+u1.UID+`"`) {
		t.Fatalf("expected video.endpoint=v_%s in join connection JSON, got %s", u1.UID, connUpd.Params.Data)
	}

	// 7. Web A client B joins the EXACT SAME SFU room via REST POST /api/v1/groups/{id}/call/sfu-join
	pcB, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	defer func() { _ = pcB.Close() }()
	if _, err := pcB.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv}); err != nil {
		t.Fatalf("AddTransceiver: %v", err)
	}
	offerB, err := pcB.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := pcB.SetLocalDescription(offerB); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"test02","password":"Test123456!"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login test02 expected 200, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp map[string]any
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	tokB, _ := loginResp["token"].(string)
	if tokB == "" {
		t.Fatalf("empty token for test02: %s", loginRec.Body.String())
	}
	bodyB, _ := json.Marshal(map[string]any{"sdp_offer": offerB.SDP, "is_muted": false})
	reqB := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(bodyB))
	reqB.Header.Set("Content-Type", "application/json")
	reqB.Header.Set("Authorization", "Bearer "+tokB)
	recB := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("Web A sfu-join expected 200, got %d: %s", recB.Code, recB.Body.String())
	}
	var sfuJoinResp map[string]any
	_ = json.Unmarshal(recB.Body.Bytes(), &sfuJoinResp)
	if sfuJoinResp["sfu_enabled"] != true || !strings.Contains(sfuJoinResp["sdp_answer"].(string), "v=0") {
		t.Fatalf("unexpected Web A sfu-join response: %#v", sfuJoinResp)
	}
	streamIDs, _ := sfuJoinResp["stream_ids"].(map[string]any)
	if streamIDs["audio"] != "fdb-u-"+u2.UID+"-aud" || streamIDs["video"] != "fdb-u-"+u2.UID+"-cam" || streamIDs["presentation"] != "fdb-u-"+u2.UID+"-scr" {
		t.Fatalf("expected deterministic Web A stream_ids for %s, got %#v", u2.UID, streamIDs)
	}

	// 8. Native MTProto PhoneGetGroupParticipants sees BOTH native Peer A and Web A Peer B!
	partsObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{
		Call:  inCall,
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("PhoneGetGroupParticipants: %v", err)
	}
	gp := partsObj.(*tg.PhoneGroupParticipants)
	if gp.Count != 2 || len(gp.Participants) != 2 {
		t.Fatalf("expected 2 unified cross-platform participants in same SFU room, got count=%d len=%d", gp.Count, len(gp.Participants))
	}

	// 9. Mute, CheckGroupCall, Presentation Join & Leave, LeaveGroupCall, DiscardGroupCall
	editReq := &tg.PhoneEditGroupCallParticipantRequest{
		Call:        inCall,
		Participant: &tg.InputPeerSelf{},
		Muted:       true,
	}
	editReq.Flags.Set(0)
	if _, err := callRPC(t, gw, sess1, editReq); err != nil {
		t.Fatalf("PhoneEditGroupCallParticipant(mute): %v", err)
	}
	chkObj, err := callRPC(t, gw, sess1, &tg.PhoneCheckGroupCallRequest{
		Call:    inCall,
		Sources: []int{100200300, 999999},
	})
	if err != nil {
		t.Fatalf("PhoneCheckGroupCall: %v", err)
	}
	if elems := chkObj.(*tg.IntVector).Elems; len(elems) != 1 || elems[0] != 100200300 {
		t.Fatalf("expected active source [100200300], got %v", elems)
	}

	presPayload := `{"ufrag":"tgP12345","pwd":"tgP123456789012345678901234","fingerprints":[{"hash":"sha-256","setup":"active","fingerprint":"11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00"}],"ssrc":200300400,"ssrc-groups":[{"semantics":"FID","sources":[200300400,200300401]}]}`
	presObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
		Call:   inCall,
		Params: tg.DataJSON{Data: presPayload},
	})
	if err != nil {
		t.Fatalf("PhoneJoinGroupCallPresentation: %v", err)
	}
	presData := presObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCallConnection).Params.Data
	if !strings.Contains(presData, `"transport"`) || !strings.Contains(presData, `"endpoint":"p_`+u1.UID+`"`) {
		t.Fatalf("expected presentation transport JSON with endpoint p_%s, got %s", u1.UID, presData)
	}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneLeaveGroupCallPresentationRequest{Call: inCall}); err != nil {
		t.Fatalf("PhoneLeaveGroupCallPresentation: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneLeaveGroupCallRequest{Call: inCall, Source: 100200300}); err != nil {
		t.Fatalf("PhoneLeaveGroupCall: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneDiscardGroupCallRequest{Call: inCall}); err != nil {
		t.Fatalf("PhoneDiscardGroupCall: %v", err)
	}
}
