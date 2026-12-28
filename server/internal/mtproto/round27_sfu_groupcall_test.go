package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

func bootRound27SFUHarness(t *testing.T) (*Gateway, *store.MemoryStore, *api.Server, *sfu.Engine) {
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
	t.Cleanup(func() { _ = eng.Close() })

	const sfuSecret = "r27-test-sfu-secret-only"
	sfuTS := httptest.NewServer(sfu.NewHTTPServer(eng, sfu.HTTPServerConfig{SharedSecret: sfuSecret}).Handler())
	t.Cleanup(sfuTS.Close)

	gw, st, srv := newRound3TestGateway(t)
	srv.SetSFUClient(sfu.NewClient(sfuTS.URL, sfuSecret))
	return gw, st, srv, eng
}

func makeTGJoinParamsJSON(ufrag, pwd string, audioSSRC uint32, videoGroups []sfu.TGSSRCGroup) string {
	payload := sfu.GroupJoinPayload{
		Ufrag: ufrag,
		Pwd:   pwd,
		Fingerprints: []sfu.TGFingerprint{
			{
				Hash:        "sha-256",
				Setup:       "active",
				Fingerprint: "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99",
			},
		},
		SSRC: audioSSRC,
	}
	if len(videoGroups) > 0 {
		payload.Video = &sfu.TGJoinVideoSection{
			SSRCGroups: videoGroups,
		}
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func makeIOSSixSimulcastGroups(base uint32) []sfu.TGSSRCGroup {
	return []sfu.TGSSRCGroup{
		{Semantics: "SIM", Sources: []uint32{base + 10, base + 11, base + 12}},
		{Semantics: "FID", Sources: []uint32{base + 10, base + 20}},
		{Semantics: "FID", Sources: []uint32{base + 11, base + 21}},
		{Semantics: "FID", Sources: []uint32{base + 12, base + 22}},
		{Semantics: "FEC-FR", Sources: []uint32{base + 10, base + 30}},
		{Semantics: "FEC-FR", Sources: []uint32{base + 11, base + 31}},
	}
}

//  1. P0-SFU-1, P0-SFU-2 & P0-SFU-5(MessagesEnabled):
//     Pinned tgcalls PT table, video.endpoint="v_<uid>" on voice-only join,
//     VideoJoined=true decoupled from VideoStopped=true, and MessagesEnabled=false.
func TestRound27SFUGroupCallPinnedPTVideoEndpointAndDecoupledVideoJoined(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	grp := &models.Group{
		GroupID:  "g_r27_sfu_pt_ep",
		Name:     "Round27 PT & Endpoint Room",
		OwnerUID: u1.UID,
		Kind:     models.GroupKindGroup,
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID}); err != nil {
		t.Fatalf("AddGroupMembers: %v", err)
	}
	gw.idMap.SeedFromStore(ctx, st)

	// Enable group call + screen share ONLY (allow_video_call=false) to prove VideoJoined = allow_video_call || allow_screen_share!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = false
	curSet.Features.AllowScreenShare = true
	if err := st.UpdateSettings(ctx, curSet); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	sess1 := newTestLiveSession(u1.UID, 27001, 27101)
	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)
	inPeer := &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH}

	createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:     inPeer,
		RandomID: 27001,
		Title:    "PT & Endpoint Test",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	if !gcObj.MessagesEnabled || !gcObj.CanChangeMessagesEnabled {
		t.Fatalf("expected MessagesEnabled=true (default AllowGroupCallComments=true) and CanChangeMessagesEnabled=true for creator, got %v / %v",
			gcObj.MessagesEnabled, gcObj.CanChangeMessagesEnabled)
	}
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	// Join voice-only (VideoStopped=true, no ssrc-groups in params).
	joinObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r27v01", "r27_voice_only_password_24", 101001, nil)},
	})
	if err != nil {
		t.Fatalf("PhoneJoinGroupCall voice-only: %v", err)
	}
	var connResp sfu.GroupJoinResponsePayload
	var participants []tg.GroupCallParticipant
	for _, u := range joinObj.(*tg.Updates).Updates {
		switch x := u.(type) {
		case *tg.UpdateGroupCallConnection:
			if err := json.Unmarshal([]byte(x.Params.Data), &connResp); err != nil {
				t.Fatalf("unmarshal connection params: %v", err)
			}
		case *tg.UpdateGroupCallParticipants:
			participants = x.Participants
		}
	}

	// Assert video.endpoint="v_<uid>" and pinned tgcalls PT table even on voice-only join!
	if connResp.Video == nil {
		t.Fatalf("expected Response.Video negotiated on voice-only join when allow_screen_share=true")
	}
	if connResp.Video.Endpoint != "v_"+u1.UID {
		t.Fatalf("expected video.endpoint=%q, got %q", "v_"+u1.UID, connResp.Video.Endpoint)
	}
	ptMap := map[uint8]sfu.TGPayloadType{}
	for _, pt := range connResp.Video.PayloadTypes {
		ptMap[pt.ID] = pt
	}
	if _, bad96 := ptMap[96]; bad96 {
		t.Fatalf("stale PT 96 must NOT be present: %+v", connResp.Video.PayloadTypes)
	}
	if ptMap[100].Name != "VP8" || ptMap[101].Parameters["apt"] != "100" ||
		ptMap[102].Name != "VP9" || ptMap[103].Parameters["apt"] != "102" ||
		ptMap[104].Name != "H264" || ptMap[105].Parameters["apt"] != "104" {
		t.Fatalf("video PT table mismatch with tgcalls pinned PTs: %+v", connResp.Video.PayloadTypes)
	}

	// Assert VideoJoined=true (decoupled from VideoStopped=true) AND gp.Video is NOT populated!
	if len(participants) != 1 {
		t.Fatalf("expected 1 participant, got %d", len(participants))
	}
	if !participants[0].VideoJoined {
		t.Fatalf("expected VideoJoined=true on voice-only join when allow_screen_share=true")
	}
	if _, hasVideo := participants[0].GetVideo(); hasVideo {
		t.Fatalf("voice-only participant must NOT have gp.Video populated")
	}
}

// 2. P0-SFU-3: Real video/presentation SSRCs (NEVER audio SSRC) and deterministic PhoneGetGroupParticipants(sources:).
func TestRound27SFUGroupCallRealSSRCsAndDeterministicSourcesFilter(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	grp := &models.Group{
		GroupID:  "g_r27_sfu_ssrcs",
		Name:     "Round27 SSRC Room",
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

	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowScreenShare = true
	_ = st.UpdateSettings(ctx, curSet)

	sess1 := newTestLiveSession(u1.UID, 27011, 27111)
	sess2 := newTestLiveSession(u2.UID, 27012, 27112)
	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)
	inPeer := &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH}

	createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:     inPeer,
		RandomID: 27002,
		Title:    "SSRC Isolation Room",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	const (
		u1AudioSSRC   = 1110001
		u1VidPrimary  = 1110002
		u1VidSim      = 1110003
		u1VidRTX      = 1110004
		u2AudioSSRC   = 2220001
		u1PresAudio   = 1110099
		u1PresPrimary = 3330001
		u1PresSim     = 3330002
		u1PresRTX     = 3330003
	)

	// u1 joins with active camera video + real video SSRC groups.
	u1Groups := []sfu.TGSSRCGroup{
		{Semantics: "SIM", Sources: []uint32{u1VidPrimary, u1VidSim}},
		{Semantics: "FID", Sources: []uint32{u1VidPrimary, u1VidRTX}},
	}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: false,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r27s1", "r27_ssrc_peer1_password_24", u1AudioSSRC, u1Groups)},
	}); err != nil {
		t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
	}

	// u2 joins voice-only with pre-allocated video groups.
	u2Groups := []sfu.TGSSRCGroup{
		{Semantics: "SIM", Sources: []uint32{2220002, 2220003}},
	}
	if _, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r27s2", "r27_ssrc_peer2_password_24", u2AudioSSRC, u2Groups)},
	}); err != nil {
		t.Fatalf("u2 PhoneJoinGroupCall: %v", err)
	}

	// u1 starts screen-share presentation with distinct screen-audio SSRC and presentation video SSRC groups.
	presGroups := []sfu.TGSSRCGroup{
		{Semantics: "SIM", Sources: []uint32{u1PresPrimary, u1PresSim}},
		{Semantics: "FID", Sources: []uint32{u1PresPrimary, u1PresRTX}},
	}
	presObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
		Call:   inCall,
		Params: tg.DataJSON{Data: makeTGJoinParamsJSON("r27p1", "r27_ssrc_pres1_password_24", u1PresAudio, presGroups)},
	})
	if err != nil {
		t.Fatalf("u1 PhoneJoinGroupCallPresentation: %v", err)
	}
	var presConn sfu.GroupJoinResponsePayload
	for _, u := range presObj.(*tg.Updates).Updates {
		if cu, ok := u.(*tg.UpdateGroupCallConnection); ok && cu.Presentation {
			_ = json.Unmarshal([]byte(cu.Params.Data), &presConn)
		}
	}
	if presConn.Video == nil || presConn.Video.Endpoint != "p_"+u1.UID {
		t.Fatalf("expected presentation video.endpoint=%q, got %+v", "p_"+u1.UID, presConn.Video)
	}

	// Fetch all participants and verify Video & Presentation SSRCs NEVER equal Audio SSRC!
	allObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{
		Call:  inCall,
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("PhoneGetGroupParticipants(all): %v", err)
	}
	allParts := allObj.(*tg.PhoneGroupParticipants)
	if len(allParts.Participants) != 2 {
		t.Fatalf("expected 2 participants, got %d", len(allParts.Participants))
	}

	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)

	for _, p := range allParts.Participants {
		uid := p.Peer.(*tg.PeerUser).UserID
		if !p.VideoJoined {
			t.Fatalf("expected VideoJoined=true for peer %d", uid)
		}
		switch uid {
		case u1TGID:
			if p.Source != u1AudioSSRC {
				t.Fatalf("u1 audio Source mismatch: got %d want %d", p.Source, u1AudioSSRC)
			}
			vid, ok := p.GetVideo()
			if !ok || vid.Endpoint != "v_"+u1.UID || len(vid.SourceGroups) != 2 {
				t.Fatalf("u1 expected real video with 2 source groups, got ok=%v %+v", ok, vid)
			}
			for _, sg := range vid.SourceGroups {
				for _, s := range sg.Sources {
					if s == u1AudioSSRC {
						t.Fatalf("u1 Video.SourceGroups polluted with audio SSRC %d: %+v", u1AudioSSRC, vid.SourceGroups)
					}
				}
			}
			if vid.SourceGroups[0].Sources[0] != u1VidPrimary {
				t.Fatalf("expected u1 primary video SSRC %d, got %+v", u1VidPrimary, vid.SourceGroups)
			}
			pres, ok := p.GetPresentation()
			if !ok || pres.Endpoint != "p_"+u1.UID || len(pres.SourceGroups) != 2 {
				t.Fatalf("u1 expected real presentation with 2 source groups, got ok=%v %+v", ok, pres)
			}
			for _, sg := range pres.SourceGroups {
				for _, s := range sg.Sources {
					if s == u1AudioSSRC || s == u1PresAudio {
						t.Fatalf("u1 Presentation.SourceGroups polluted with audio SSRC %d: %+v", s, pres.SourceGroups)
					}
				}
			}
			if pres.SourceGroups[0].Sources[0] != u1PresPrimary {
				t.Fatalf("expected u1 primary presentation SSRC %d, got %+v", u1PresPrimary, pres.SourceGroups)
			}
		case u2TGID:
			if p.Source != u2AudioSSRC {
				t.Fatalf("u2 audio Source mismatch: got %d want %d", p.Source, u2AudioSSRC)
			}
			if _, ok := p.GetVideo(); ok {
				t.Fatalf("voice-only u2 must NOT have Video set")
			}
			if _, ok := p.GetPresentation(); ok {
				t.Fatalf("non-presenting u2 must NOT have Presentation set")
			}
		}
	}

	// Verify deterministic PhoneGetGroupParticipants(sources:) across audio, video, and presentation SSRCs!
	checkSources := func(label string, sources []int, wantUIDs ...int64) {
		t.Helper()
		resObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{
			Call:    inCall,
			Sources: sources,
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("PhoneGetGroupParticipants(%s): %v", label, err)
		}
		res := resObj.(*tg.PhoneGroupParticipants)
		if len(res.Participants) != len(wantUIDs) {
			t.Fatalf("%s: expected %d participants, got %d (%+v)", label, len(wantUIDs), len(res.Participants), res.Participants)
		}
		got := map[int64]bool{}
		for _, p := range res.Participants {
			got[p.Peer.(*tg.PeerUser).UserID] = true
		}
		for _, want := range wantUIDs {
			if !got[want] {
				t.Fatalf("%s: missing expected tgUID %d in %+v", label, want, got)
			}
		}
	}

	checkSources("u2_audio_ssrc", []int{u2AudioSSRC}, u2TGID)
	checkSources("u1_video_ssrc", []int{u1VidPrimary}, u1TGID)
	checkSources("u1_presentation_ssrc", []int{u1PresPrimary}, u1TGID)
	checkSources("both_audio_and_pres", []int{u2AudioSSRC, u1PresSim}, u1TGID, u2TGID)
	checkSources("unknown_ssrc", []int{999888777})
}

//  3. P0-SFU-4: 11 voice-only iOS peers with 6 simulcast ssrc-groups ALL join cleanly via MTProto,
//     while 10th active video publisher receives GROUPCALL_VIDEO_TOO_MUCH.
func TestRound27SFUGroupCall10PlusVoiceOnlyiOSAnd10thVideoRejected(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()

	owner, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	grp := &models.Group{
		GroupID:  "g_r27_sfu_ios_quota",
		Name:     "Round27 iOS Simulcast Quota Room",
		OwnerUID: owner.UID,
		Kind:     models.GroupKindGroup,
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}

	memberUIDs := []string{owner.UID}
	sessions := []*liveSession{newTestLiveSession(owner.UID, 27200, 27300)}
	for i := 1; i <= 11; i++ {
		uid := fmt.Sprintf("u_r27_ios_%02d", i)
		if err := st.CreateUser(ctx, &models.User{
			UID:      uid,
			Username: fmt.Sprintf("r27ios%02d", i),
			Nickname: fmt.Sprintf("iOS User %02d", i),
			Role:     models.RoleMember,
			Status:   "active",
		}); err != nil {
			t.Fatalf("CreateUser %s: %v", uid, err)
		}
		memberUIDs = append(memberUIDs, uid)
		sessions = append(sessions, newTestLiveSession(uid, int64(27200+i), int64(27300+i)))
	}
	if err := st.AddGroupMembers(ctx, grp.GroupID, memberUIDs); err != nil {
		t.Fatalf("AddGroupMembers: %v", err)
	}
	gw.idMap.SeedFromStore(ctx, st)

	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowScreenShare = true
	_ = st.UpdateSettings(ctx, curSet)

	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)
	inPeer := &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH}

	createObj, err := callRPC(t, gw, sessions[0], &tg.PhoneCreateGroupCallRequest{
		Peer:     inPeer,
		RandomID: 27003,
		Title:    "iOS 11 Voice Room",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	// Join 11 voice-only iOS peers with 6 simulcast ssrc-groups each and VideoStopped=true -> ALL 11 MUST SUCCEED!
	for i := 0; i < 11; i++ {
		base := uint32(600000 + i*1000)
		params := makeTGJoinParamsJSON(fmt.Sprintf("ios%02d", i), "r27_ios_voice_password_24", base, makeIOSSixSimulcastGroups(base))
		if _, err := callRPC(t, gw, sessions[i], &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: params},
		}); err != nil {
			t.Fatalf("voice-only iOS peer %d/11 failed unexpectedly: %v", i+1, err)
		}
	}

	// Turn on active camera on 9 peers via PhoneEditGroupCallParticipant(VideoStopped: false) -> ALL 9 succeed!
	for i := 0; i < 9; i++ {
		editReq := &tg.PhoneEditGroupCallParticipantRequest{
			Call:         inCall,
			Participant:  &tg.InputPeerSelf{},
			VideoStopped: false,
		}
		editReq.Flags.Set(3)
		if _, err := callRPC(t, gw, sessions[i], editReq); err != nil {
			t.Fatalf("enable camera %d/9 failed: %v", i+1, err)
		}
	}

	// 10th active video publisher via PhoneEditGroupCallParticipant MUST fail with GROUPCALL_VIDEO_TOO_MUCH!
	overEdit := &tg.PhoneEditGroupCallParticipantRequest{
		Call:         inCall,
		Participant:  &tg.InputPeerSelf{},
		VideoStopped: false,
	}
	overEdit.Flags.Set(3)
	if _, err := callRPC(t, gw, sessions[9], overEdit); !tgerr.Is(err, "GROUPCALL_VIDEO_TOO_MUCH") {
		t.Fatalf("expected GROUPCALL_VIDEO_TOO_MUCH for 10th active camera edit, got %v", err)
	}

	// 12th user joining directly with VideoStopped=false MUST also fail with GROUPCALL_VIDEO_TOO_MUCH!
	overJoinParams := makeTGJoinParamsJSON("ios12", "r27_ios_voice_password_24", 699000, makeIOSSixSimulcastGroups(699000))
	if _, err := callRPC(t, gw, sessions[11], &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: false,
		Params:       tg.DataJSON{Data: overJoinParams},
	}); !tgerr.Is(err, "GROUPCALL_VIDEO_TOO_MUCH") {
		t.Fatalf("expected GROUPCALL_VIDEO_TOO_MUCH for 10th active camera join, got %v", err)
	}
}

//  4. P0-SFU-5: Restart persistence (hydrating cleared in-memory cache from store),
//     MessagesEnabled=false, Volume (flag 1, clamped 1..20000), and PresentationPaused (flag 5).
func TestRound27SFUGroupCallRestartPersistenceVolumeAndPresentationPaused(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	grp := &models.Group{
		GroupID:  "g_r27_sfu_persist",
		Name:     "Round27 Persistence Room",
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

	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowScreenShare = true
	_ = st.UpdateSettings(ctx, curSet)

	sess1 := newTestLiveSession(u1.UID, 27401, 27501)
	sess2 := newTestLiveSession(u2.UID, 27402, 27502)
	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)
	inPeer := &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH}

	// 1. Create call, join u1 (video) & u2 (voice), start presentation on u1.
	createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:     inPeer,
		RandomID: 27004,
		Title:    "Initial Title",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	u1VidGroups := []sfu.TGSSRCGroup{{Semantics: "SIM", Sources: []uint32{810002, 810003}}}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: false,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r27r1", "r27_persist_p1_password_24", 810001, u1VidGroups)},
	}); err != nil {
		t.Fatalf("u1 JoinGroupCall: %v", err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r27r2", "r27_persist_p2_password_24", 820001, nil)},
	}); err != nil {
		t.Fatalf("u2 JoinGroupCall: %v", err)
	}
	u1PresGroups := []sfu.TGSSRCGroup{{Semantics: "FID", Sources: []uint32{830001, 830002}}}
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
		Call:   inCall,
		Params: tg.DataJSON{Data: makeTGJoinParamsJSON("r27rp", "r27_persist_pr_password_24", 830099, u1PresGroups)},
	}); err != nil {
		t.Fatalf("u1 JoinGroupCallPresentation: %v", err)
	}

	// 2. Edit title, toggle join_muted=true (and attempt messages_enabled=true -> must stay false!).
	if _, err := callRPC(t, gw, sess1, &tg.PhoneEditGroupCallTitleRequest{
		Call:  inCall,
		Title: "Persisted Across Restart",
	}); err != nil {
		t.Fatalf("PhoneEditGroupCallTitle: %v", err)
	}
	toggleReq := &tg.PhoneToggleGroupCallSettingsRequest{
		Call:            inCall,
		JoinMuted:       true,
		MessagesEnabled: true,
	}
	toggleReq.Flags.Set(0)
	toggleReq.Flags.Set(2)
	toggleObj, err := callRPC(t, gw, sess1, toggleReq)
	if err != nil {
		t.Fatalf("PhoneToggleGroupCallSettings: %v", err)
	}
	toggledCall := toggleObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	if !toggledCall.JoinMuted || !toggledCall.MessagesEnabled || !toggledCall.CanChangeMessagesEnabled {
		t.Fatalf("unexpected toggled call (allow_group_call_comments=true): joinMuted=%v msgsEnabled=%v canChange=%v",
			toggledCall.JoinMuted, toggledCall.MessagesEnabled, toggledCall.CanChangeMessagesEnabled)
	}

	// 3. Edit Volume (flag 1, test clamping + custom value) and PresentationPaused (flag 5) + VideoPaused (flag 4).
	clampReq := &tg.PhoneEditGroupCallParticipantRequest{
		Call:        inCall,
		Participant: &tg.InputPeerSelf{},
		Volume:      99999, // must clamp to 20000
	}
	clampReq.Flags.Set(1)
	clampObj, err := callRPC(t, gw, sess1, clampReq)
	if err != nil {
		t.Fatalf("PhoneEditGroupCallParticipant(clamp volume): %v", err)
	}
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	var sawClamped bool
	for _, p := range clampObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCallParticipants).Participants {
		if p.Peer.(*tg.PeerUser).UserID == u1TGID {
			if vol, ok := p.GetVolume(); !ok || vol != 20000 {
				t.Fatalf("expected clamped Volume=20000, got ok=%v vol=%d", ok, vol)
			}
			sawClamped = true
		}
	}
	if !sawClamped {
		t.Fatalf("did not find u1 in clamped volume update")
	}

	editReq := &tg.PhoneEditGroupCallParticipantRequest{
		Call:               inCall,
		Participant:        &tg.InputPeerSelf{},
		Volume:             15500,
		VideoPaused:        true,
		PresentationPaused: true,
	}
	editReq.Flags.Set(1)
	editReq.Flags.Set(4)
	editReq.Flags.Set(5)
	if _, err := callRPC(t, gw, sess1, editReq); err != nil {
		t.Fatalf("PhoneEditGroupCallParticipant(volume+paused): %v", err)
	}

	// 4. SIMULATE SERVER RESTART: wipe all in-memory group call caches on Gateway!
	gw.groupCallsMu.Lock()
	gw.groupCallByID = nil
	gw.groupCallByCallID = nil
	gw.groupCallsMu.Unlock()

	// 5. Verify PhoneGetGroupCall seamlessly hydrates from store!
	getCallObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupCallRequest{
		Call:  inCall,
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("PhoneGetGroupCall after restart failed: %v", err)
	}
	gotCall := getCallObj.(*tg.PhoneGroupCall)
	hydratedCall := gotCall.Call.(*tg.GroupCall)
	if hydratedCall.Title != "Persisted Across Restart" {
		t.Fatalf("expected persisted title %q after restart, got %q", "Persisted Across Restart", hydratedCall.Title)
	}
	if !hydratedCall.JoinMuted {
		t.Fatalf("expected JoinMuted=true to survive restart")
	}
	if !hydratedCall.MessagesEnabled || !hydratedCall.CanChangeMessagesEnabled {
		t.Fatalf("expected MessagesEnabled=true and CanChangeMessagesEnabled=true to survive restart when allow_group_call_comments=true, got %v / %v",
			hydratedCall.MessagesEnabled, hydratedCall.CanChangeMessagesEnabled)
	}
	if len(gotCall.Participants) != 2 {
		t.Fatalf("expected 2 hydrated participants after restart, got %d", len(gotCall.Participants))
	}

	// 6. Verify PhoneGetGroupParticipants + Volume + VideoPaused + PresentationPaused + Sources filter survive restart!
	partsObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{
		Call:    inCall,
		Sources: []int{830001}, // u1 presentation SSRC
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("PhoneGetGroupParticipants(sources) after restart failed: %v", err)
	}
	partsResp := partsObj.(*tg.PhoneGroupParticipants)
	if len(partsResp.Participants) != 1 {
		t.Fatalf("expected 1 participant matched by presentation SSRC after restart, got %d", len(partsResp.Participants))
	}
	p1 := partsResp.Participants[0]
	if p1.Peer.(*tg.PeerUser).UserID != u1TGID {
		t.Fatalf("expected u1 matched after restart, got %+v", p1.Peer)
	}
	if vol, ok := p1.GetVolume(); !ok || vol != 15500 {
		t.Fatalf("expected persisted Volume=15500 after restart, got ok=%v vol=%d", ok, vol)
	}
	vid, hasVid := p1.GetVideo()
	if !hasVid || !vid.Paused || vid.Endpoint != "v_"+u1.UID {
		t.Fatalf("expected persisted Video(Paused=true) after restart, got ok=%v %+v", hasVid, vid)
	}
	pres, hasPres := p1.GetPresentation()
	if !hasPres || !pres.Paused || pres.Endpoint != "p_"+u1.UID {
		t.Fatalf("expected persisted Presentation(Paused=true) after restart, got ok=%v %+v", hasPres, pres)
	}
	if !strings.HasPrefix(pres.Endpoint, "p_") {
		t.Fatalf("unexpected presentation endpoint: %q", pres.Endpoint)
	}
}

func loginTestUserJWT(t *testing.T, srv *api.Server, username, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s expected 200, got %d: %s", username, rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	tok, _ := resp["token"].(string)
	if tok == "" {
		t.Fatalf("empty JWT token for %s", username)
	}
	return tok
}

func makeTestWebOfferSDP(t *testing.T, withSendVideo bool) (*webrtc.PeerConnection, string) {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	audTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "web-aud", "web-stream")
	if err != nil {
		t.Fatalf("NewTrackLocalStaticRTP audio: %v", err)
	}
	if _, err := pc.AddTrack(audTr); err != nil {
		t.Fatalf("AddTrack audio: %v", err)
	}
	if withSendVideo {
		vidTr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "web-vid", "web-stream")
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
	return pc, offer.SDP
}

//  5. D1, D7 & D8: Flag-bypass prevention, cross-group/banned/outsider security boundaries,
//     phantom non-participant upsert block, colliding inbound audio SSRC deterministic 1:1 sources:,
//     Web A renegotiate/presentation SSRC propagation, and stopping Web A camera/screen clearing MTProto after hydration.
func TestRound27SFUGroupCallSecurityFlagsAndWebASourceConsistency(t *testing.T) {
	t.Run("webA_allow_video_call_false_no_bypass", func(t *testing.T) {
		gw, st, srv, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_flag_nobypass", Name: "Flag Gate Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		if err := st.CreateGroup(ctx, grp); err != nil {
			t.Fatalf("CreateGroup: %v", err)
		}
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = false
		curSet.Features.AllowScreenShare = false
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27601, 27701)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27601,
			Title:    "Voice Only Gated",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// Web A user u2 sends sfu-join with has_video=false BUT an SDP containing a sendrecv m=video track!
		_, offerWithVideo := makeTestWebOfferSDP(t, true)
		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		body, _ := json.Marshal(map[string]any{
			"sdp_offer": offerWithVideo,
			"has_video": false,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok2)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on voice-only Web A sfu-join, got %d: %s", rec.Code, rec.Body.String())
		}
		var joinResp struct {
			Participant sfu.ParticipantState `json:"participant"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &joinResp)
		if joinResp.Participant.HasVideo {
			t.Fatalf("FLAG BYPASS: Web A sfu-join with allow_video_call=false promoted participant.has_video=true!")
		}

		// Verify MTProto sees VideoJoined=false, gp.Video UNSET, and UnmutedVideoCount=0!
		getCallObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 50})
		if err != nil {
			t.Fatalf("PhoneGetGroupCall: %v", err)
		}
		pgc := getCallObj.(*tg.PhoneGroupCall)
		if uv, _ := pgc.Call.(*tg.GroupCall).GetUnmutedVideoCount(); uv != 0 {
			t.Fatalf("expected UnmutedVideoCount=0 when allow_video_call=false, got %d", uv)
		}
		for _, p := range pgc.Participants {
			if p.VideoJoined {
				t.Fatalf("expected VideoJoined=false when allow_video_call=false && allow_screen_share=false")
			}
			if _, ok := p.GetVideo(); ok {
				t.Fatalf("FLAG BYPASS: MTProto gp.Video populated while allow_video_call=false!")
			}
		}
	})

	t.Run("cross_group_sfu_renegotiate_403_and_banned_403", func(t *testing.T) {
		gw, st, srv, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grpA := &models.Group{GroupID: "g_r27_sec_a", Name: "Group A", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		grpB := &models.Group{GroupID: "g_r27_sec_b", Name: "Group B", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grpA)
		_ = st.CreateGroup(ctx, grpB)
		_ = st.AddGroupMembers(ctx, grpA.GroupID, []string{u1.UID, u2.UID})
		_ = st.AddGroupMembers(ctx, grpB.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")

		// Start call in grpB and join u2 via Web A.
		_, offerB := makeTestWebOfferSDP(t, false)
		joinBodyB, _ := json.Marshal(map[string]any{"sdp_offer": offerB})
		reqJB := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grpB.GroupID+"/call/sfu-join", bytes.NewReader(joinBodyB))
		reqJB.Header.Set("Content-Type", "application/json")
		reqJB.Header.Set("Authorization", "Bearer "+tok2)
		recJB := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recJB, reqJB)
		if recJB.Code != http.StatusOK {
			t.Fatalf("join grpB call failed: %d %s", recJB.Code, recJB.Body.String())
		}
		var jbResp map[string]any
		_ = json.Unmarshal(recJB.Body.Bytes(), &jbResp)
		grpBCallID, _ := jbResp["call_id"].(string)

		// Remove u2 from grpB (still a member of grpA) -> cross-group sfu-renegotiate via grpA URL MUST return 403!
		_ = st.RemoveGroupMember(ctx, grpB.GroupID, u2.UID)
		renegCross, _ := json.Marshal(map[string]any{
			"call_id":   grpBCallID,
			"type":      "request_offer",
			"has_video": true,
		})
		reqCross := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grpA.GroupID+"/call/sfu-renegotiate", bytes.NewReader(renegCross))
		reqCross.Header.Set("Content-Type", "application/json")
		reqCross.Header.Set("Authorization", "Bearer "+tok2)
		recCross := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recCross, reqCross)
		if recCross.Code != http.StatusForbidden {
			t.Fatalf("CROSS-GROUP BYPASS: expected 403 on cross-group sfu-renegotiate, got %d: %s", recCross.Code, recCross.Body.String())
		}

		// Start call in grpA, ban u2 in grpA -> sfu-renegotiate MUST return 403!
		_, offerA := makeTestWebOfferSDP(t, false)
		joinBodyA, _ := json.Marshal(map[string]any{"sdp_offer": offerA})
		reqJA := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grpA.GroupID+"/call/sfu-join", bytes.NewReader(joinBodyA))
		reqJA.Header.Set("Content-Type", "application/json")
		reqJA.Header.Set("Authorization", "Bearer "+tok2)
		recJA := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recJA, reqJA)
		if recJA.Code != http.StatusOK {
			t.Fatalf("join grpA call failed: %d", recJA.Code)
		}
		_ = st.AddGroupBan(ctx, grpA.GroupID, u2.UID)
		renegBan, _ := json.Marshal(map[string]any{"type": "request_offer"})
		reqBan := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grpA.GroupID+"/call/sfu-renegotiate", bytes.NewReader(renegBan))
		reqBan.Header.Set("Content-Type", "application/json")
		reqBan.Header.Set("Authorization", "Bearer "+tok2)
		recBan := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recBan, reqBan)
		if recBan.Code != http.StatusForbidden {
			t.Fatalf("BAN BYPASS: expected 403 for banned member on sfu-renegotiate, got %d: %s", recBan.Code, recBan.Body.String())
		}
	})

	t.Run("outsider_and_non_participant_mtproto_edit_rejected", func(t *testing.T) {
		gw, st, _, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		outsider := &models.User{UID: "u_r27_outsider", Username: "r27outsider", Nickname: "Outsider", Role: models.RoleMember, Status: "active"}
		_ = st.CreateUser(ctx, outsider)

		grp := &models.Group{GroupID: "g_r27_private_call", Name: "Private Call", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID}) // outsider NOT in group!
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27611, 27711)
		sess2 := newTestLiveSession(u2.UID, 27612, 27712)
		sessOut := newTestLiveSession(outsider.UID, 27613, 27713)

		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27611,
			Title:    "Private Room",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// Only u1 joins the call (u2 is a group member but NOT a call participant!).
		if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("sec1", "r27_sec_priv_password_24!", 444001, nil)},
		}); err != nil {
			t.Fatalf("u1 join: %v", err)
		}

		// 1) Outsider tries PhoneEditGroupCallParticipant(Volume: 1) on u1 -> MUST fail 403 GROUPCALL_FORBIDDEN!
		u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
		u1AH := gw.idMap.AccessHash("user", u1TGID)
		outEdit := &tg.PhoneEditGroupCallParticipantRequest{
			Call:        inCall,
			Participant: &tg.InputPeerUser{UserID: u1TGID, AccessHash: u1AH},
			Volume:      1,
		}
		outEdit.Flags.Set(1)
		if _, err := callRPC(t, gw, sessOut, outEdit); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("expected 403 GROUPCALL_FORBIDDEN for outsider PhoneEditGroupCallParticipant, got %v", err)
		}

		// 2) Outsider tries PhoneJoinGroupCallPresentation -> MUST fail 403 GROUPCALL_FORBIDDEN!
		if _, err := callRPC(t, gw, sessOut, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: makeTGJoinParamsJSON("outp", "r27_sec_priv_password_24!", 444999, nil)},
		}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("expected 403 GROUPCALL_FORBIDDEN for outsider PhoneJoinGroupCallPresentation, got %v", err)
		}

		// 3) Member u2 (NOT a call participant!) tries volume-only edit on self -> MUST fail 400 USER_NOT_PARTICIPANT (no phantom upsert)!
		nonPartEdit := &tg.PhoneEditGroupCallParticipantRequest{
			Call:        inCall,
			Participant: &tg.InputPeerSelf{},
			Volume:      5000,
		}
		nonPartEdit.Flags.Set(1)
		if _, err := callRPC(t, gw, sess2, nonPartEdit); !tgerr.Is(err, "USER_NOT_PARTICIPANT") {
			t.Fatalf("expected 400 USER_NOT_PARTICIPANT for non-participant volume edit, got %v", err)
		}
		partsObj, _ := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{Call: inCall, Limit: 50})
		if len(partsObj.(*tg.PhoneGroupParticipants).Participants) != 1 {
			t.Fatalf("phantom non-participant was inserted into group call participants!")
		}

		// 4) Unresolved explicit Participant MUST fail 400 USER_ID_INVALID (NOT silently fall back to me.UID)!
		badPeerEdit := &tg.PhoneEditGroupCallParticipantRequest{
			Call:        inCall,
			Participant: &tg.InputPeerUser{UserID: 999888777, AccessHash: 12345},
			Volume:      2000,
		}
		badPeerEdit.Flags.Set(1)
		if _, err := callRPC(t, gw, sess1, badPeerEdit); !tgerr.Is(err, "USER_ID_INVALID") {
			t.Fatalf("expected 400 USER_ID_INVALID for unresolved explicit req.Participant, got %v", err)
		}
	})

	t.Run("colliding_inbound_audio_ssrc_deterministic_1to1_sources", func(t *testing.T) {
		gw, st, _, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_ssrc_collide", Name: "Collision Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27621, 27721)
		sess2 := newTestLiveSession(u2.UID, 27622, 27722)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, _ := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27621,
			Title:    "SSRC Collision Room",
		})
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// Both u1 and u2 send the EXACT SAME inbound audio SSRC 5550001!
		const collidingSSRC = 5550001
		if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("col1", "r27_collide_password_24ch", collidingSSRC, nil)},
		}); err != nil {
			t.Fatalf("u1 join: %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("col2", "r27_collide_password_24ch", collidingSSRC, nil)},
		}); err != nil {
			t.Fatalf("u2 join: %v", err)
		}

		allObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{Call: inCall, Limit: 50})
		if err != nil {
			t.Fatalf("PhoneGetGroupParticipants(all): %v", err)
		}
		u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
		u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
		var u1Src, u2Src int
		for _, p := range allObj.(*tg.PhoneGroupParticipants).Participants {
			switch p.Peer.(*tg.PeerUser).UserID {
			case u1TGID:
				u1Src = p.Source
			case u2TGID:
				u2Src = p.Source
			}
		}
		if u1Src != collidingSSRC || u2Src == 0 || u2Src == collidingSSRC {
			t.Fatalf("expected u1.Source=%d and u2 remapped unique != %d, got u1=%d u2=%d", collidingSSRC, collidingSSRC, u1Src, u2Src)
		}

		// Querying collidingSSRC while SFU is LIVE MUST return STRICTLY 1 participant (u1 ONLY)!
		checkOne := func(phase string, src int, wantTGID int64) {
			t.Helper()
			resObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupParticipantsRequest{
				Call:    inCall,
				Sources: []int{src},
				Limit:   50,
			})
			if err != nil {
				t.Fatalf("%s sources:[%d] failed: %v", phase, src, err)
			}
			res := resObj.(*tg.PhoneGroupParticipants)
			if len(res.Participants) != 1 || res.Participants[0].Peer.(*tg.PeerUser).UserID != wantTGID {
				t.Fatalf("%s sources:[%d] expected strictly 1 participant (%d), got %d: %+v",
					phase, src, wantTGID, len(res.Participants), res.Participants)
			}
		}

		checkOne("live_sfu", u1Src, u1TGID)
		checkOne("live_sfu", u2Src, u2TGID)

		// Wipe gateway cache (simulate restart) -> MUST still return identical 1:1 mapping!
		gw.groupCallsMu.Lock()
		gw.groupCallByID = nil
		gw.groupCallByCallID = nil
		gw.groupCallsMu.Unlock()

		checkOne("post_restart", u1Src, u1TGID)
		checkOne("post_restart", u2Src, u2TGID)
	})

	t.Run("webA_stop_cam_and_screen_clears_mtproto_after_meta_peers_hydration", func(t *testing.T) {
		gw, st, srv, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_weba_clear", Name: "WebA Clear Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27631, 27731)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, _ := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27631,
			Title:    "WebA State Sync Room",
		})
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// Native u1 joins voice-only.
		if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("wc1", "r27_weba_clear_pwd_24ch!", 777001, nil)},
		}); err != nil {
			t.Fatalf("u1 join: %v", err)
		}

		// Web A u2 joins with presentation=true (has_video=false), then renegotiates has_video=true!
		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		pc2, offer2 := makeTestWebOfferSDP(t, true)
		joinBody, _ := json.Marshal(map[string]any{
			"sdp_offer":        offer2,
			"has_video":        false,
			"has_presentation": true,
		})
		reqJ := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(joinBody))
		reqJ.Header.Set("Content-Type", "application/json")
		reqJ.Header.Set("Authorization", "Bearer "+tok2)
		recJ := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recJ, reqJ)
		if recJ.Code != http.StatusOK {
			t.Fatalf("Web A pres-only join failed: %d %s", recJ.Code, recJ.Body.String())
		}
		var jResp struct {
			SDPAnswer   string               `json:"sdp_answer"`
			Participant sfu.ParticipantState `json:"participant"`
		}
		_ = json.Unmarshal(recJ.Body.Bytes(), &jResp)
		if jResp.Participant.HasVideo || len(jResp.Participant.VideoSSRCs) != 0 || !jResp.Participant.HasPresentation || len(jResp.Participant.PresentationSSRCs) == 0 {
			t.Fatalf("pres-only Web A join misfiled SSRCs: %+v", jResp.Participant)
		}
		_ = pc2.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: jResp.SDPAnswer})

		// Renegotiate to also enable camera video (has_video=true) -> VideoSSRCs MUST be populated!
		reOffer, _ := pc2.CreateOffer(nil)
		_ = pc2.SetLocalDescription(reOffer)
		reBody, _ := json.Marshal(map[string]any{
			"type":      "offer",
			"sdp":       reOffer.SDP,
			"has_video": true,
		})
		reqR := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-renegotiate", bytes.NewReader(reBody))
		reqR.Header.Set("Content-Type", "application/json")
		reqR.Header.Set("Authorization", "Bearer "+tok2)
		recR := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recR, reqR)
		if recR.Code != http.StatusOK {
			t.Fatalf("Web A renegotiate(has_video=true) failed: %d %s", recR.Code, recR.Body.String())
		}
		var rResp struct {
			SDP         string               `json:"sdp"`
			Participant sfu.ParticipantState `json:"participant"`
		}
		_ = json.Unmarshal(recR.Body.Bytes(), &rResp)
		if !rResp.Participant.HasVideo || len(rResp.Participant.VideoSSRCs) == 0 {
			t.Fatalf("expected non-empty VideoSSRCs on Web A renegotiate(has_video=true), got %+v", rResp.Participant)
		}
		_ = pc2.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: rResp.SDP})

		// Force meta.Peers[u2.UID] hydration (both via cache wipe + PhoneGetGroupCall AND via volume edit)!
		gw.groupCallsMu.Lock()
		gw.groupCallByID = nil
		gw.groupCallByCallID = nil
		gw.groupCallsMu.Unlock()

		getBeforeObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 50})
		if err != nil {
			t.Fatalf("PhoneGetGroupCall before stop: %v", err)
		}
		if uv, _ := getBeforeObj.(*tg.PhoneGroupCall).Call.(*tg.GroupCall).GetUnmutedVideoCount(); uv != 2 {
			t.Fatalf("expected UnmutedVideoCount=2 (cam + presentation) before stop, got %d", uv)
		}

		// Also edit u2's volume so meta.Peers[u2.UID] is guaranteed populated with VideoOn=true, Presenting=true.
		u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
		u2AH := gw.idMap.AccessHash("user", u2TGID)
		volEdit := &tg.PhoneEditGroupCallParticipantRequest{
			Call:        inCall,
			Participant: &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH},
			Volume:      12000,
		}
		volEdit.Flags.Set(1)
		if _, err := callRPC(t, gw, sess1, volEdit); err != nil {
			t.Fatalf("volume edit on u2: %v", err)
		}

		// NOW Web A u2 stops BOTH camera AND screen-share via REST sfu-renegotiate!
		reOfferStop, _ := pc2.CreateOffer(nil)
		_ = pc2.SetLocalDescription(reOfferStop)
		stopBody, _ := json.Marshal(map[string]any{
			"type":             "offer",
			"sdp":              reOfferStop.SDP,
			"has_video":        false,
			"has_presentation": false,
		})
		reqStop := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-renegotiate", bytes.NewReader(stopBody))
		reqStop.Header.Set("Content-Type", "application/json")
		reqStop.Header.Set("Authorization", "Bearer "+tok2)
		recStop := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recStop, reqStop)
		if recStop.Code != http.StatusOK {
			t.Fatalf("Web A stop cam+screen failed: %d %s", recStop.Code, recStop.Body.String())
		}

		// Assert MTProto PhoneGetGroupCall and PhoneGetGroupParticipants IMMEDIATELY clear Video, Presentation & UnmutedVideoCount!
		verifyCleared := func(phase string) {
			t.Helper()
			getAfterObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 50})
			if err != nil {
				t.Fatalf("%s PhoneGetGroupCall: %v", phase, err)
			}
			pgc := getAfterObj.(*tg.PhoneGroupCall)
			if uv, _ := pgc.Call.(*tg.GroupCall).GetUnmutedVideoCount(); uv != 0 {
				t.Fatalf("%s STALE CACHE BUG: expected UnmutedVideoCount=0 after Web A stopped cam+screen, got %d", phase, uv)
			}
			for _, p := range pgc.Participants {
				if p.Peer.(*tg.PeerUser).UserID == u2TGID {
					if _, hasVid := p.GetVideo(); hasVid {
						t.Fatalf("%s STALE CACHE BUG: u2 gp.Video still populated after Web A stopped camera!", phase)
					}
					if _, hasPres := p.GetPresentation(); hasPres {
						t.Fatalf("%s STALE CACHE BUG: u2 gp.Presentation still populated after Web A stopped screen-share!", phase)
					}
				}
			}
		}

		verifyCleared("after_webA_stop")

		// Subsequent volume edit on u2 must NOT resurrect stale meta.Peers VideoOn/Presenting into Store!
		volEdit2 := &tg.PhoneEditGroupCallParticipantRequest{
			Call:        inCall,
			Participant: &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH},
			Volume:      14000,
		}
		volEdit2.Flags.Set(1)
		if _, err := callRPC(t, gw, sess1, volEdit2); err != nil {
			t.Fatalf("second volume edit on u2: %v", err)
		}
		verifyCleared("after_subsequent_volume_edit")
	})
}

//  7. Iter 3 Surgical Regressions: NEW-F1 (Web A live VP8 RTP blocked when allow_video_call=false),
//     NEW-F2 (outsider PhoneLeaveGroupCallPresentation & banned PhoneGetGroupCall/PhoneGetGroupParticipants -> 403),
//     NEW-F3 (Web A participant calling PhoneJoinGroupCallPresentation & PhoneLeaveGroupCallPresentation preserves Source/IsVideoOn/VideoSSRCs).
func TestRound27Iter3Regression_MTProtoAndAPIFixes(t *testing.T) {
	newLoopbackPC := func(t *testing.T) *webrtc.PeerConnection {
		t.Helper()
		me := &webrtc.MediaEngine{}
		if err := me.RegisterDefaultCodecs(); err != nil {
			t.Fatalf("RegisterDefaultCodecs: %v", err)
		}
		se := webrtc.SettingEngine{}
		se.SetIncludeLoopbackCandidate(true)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
		pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		return pc
	}

	makeOffer := func(t *testing.T, pc *webrtc.PeerConnection) string {
		t.Helper()
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		done := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		return pc.LocalDescription().SDP
	}

	waitConnected := func(t *testing.T, pc *webrtc.PeerConnection) {
		t.Helper()
		if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
			return
		}
		ch := make(chan struct{}, 1)
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			if st == webrtc.PeerConnectionStateConnected {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		})
		if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
			return
		}
		select {
		case <-ch:
		case <-time.After(8 * time.Second):
			t.Fatalf("timed out waiting for PC connected, state=%s", pc.ConnectionState())
		}
	}

	t.Run("NEW_F1_WebA_live_VP8_RTP_blocked_when_allow_video_call_false", func(t *testing.T) {
		gw, st, srv, eng := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_i3_f1_rtp", Name: "Iter3 F1 Live RTP", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = false
		curSet.Features.AllowScreenShare = false
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27801, 27901)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27801,
			Title:    "No Video Live RTP Room",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		tok1 := loginTestUserJWT(t, srv, "test01", "Test123456!")
		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")

		// Receiver u1 joins via Web A HTTP sfu-join with audio+video recv slots.
		pc1 := newLoopbackPC(t)
		_, _ = pc1.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pc1.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var u1RecvAudio, u1RecvVideo atomic.Int64
		pc1.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				if _, _, err := remote.ReadRTP(); err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeAudio {
					u1RecvAudio.Add(1)
				} else {
					u1RecvVideo.Add(1)
				}
			}
		})
		body1, _ := json.Marshal(map[string]any{"sdp_offer": makeOffer(t, pc1), "has_video": false})
		req1 := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(body1))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("Authorization", "Bearer "+tok1)
		rec1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("u1 sfu-join failed: %d %s", rec1.Code, rec1.Body.String())
		}
		var r1 struct {
			CallID    string `json:"call_id"`
			SDPAnswer string `json:"sdp_answer"`
		}
		_ = json.Unmarshal(rec1.Body.Bytes(), &r1)
		if err := pc1.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: r1.SDPAnswer}); err != nil {
			t.Fatalf("pc1 SetRemoteDescription: %v", err)
		}

		// Adversarial Web A u2 joins with has_video=false BUT includes a sendable VP8 video track!
		pc2 := newLoopbackPC(t)
		aud2, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "aud-u2", "aud-u2")
		vid2, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam-u2", "cam-u2")
		_, _ = pc2.AddTrack(aud2)
		_, _ = pc2.AddTrack(vid2)

		body2, _ := json.Marshal(map[string]any{"sdp_offer": makeOffer(t, pc2), "has_video": false})
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(body2))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Authorization", "Bearer "+tok2)
		rec2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("u2 sfu-join failed: %d %s", rec2.Code, rec2.Body.String())
		}
		var r2 struct {
			SDPAnswer string `json:"sdp_answer"`
		}
		_ = json.Unmarshal(rec2.Body.Bytes(), &r2)
		if err := pc2.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: r2.SDPAnswer}); err != nil {
			t.Fatalf("pc2 SetRemoteDescription: %v", err)
		}

		waitConnected(t, pc1)
		waitConnected(t, pc2)

		// Pump live Opus audio AND live VP8 video RTP from u2 while allow_video_call=false!
		for i := uint16(1); i <= 25; i++ {
			_ = aud2.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: i, Timestamp: uint32(i) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x44, 0x55},
			})
			_ = vid2.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: i, Timestamp: uint32(i) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xDE, 0xAD},
			})
			time.Sleep(15 * time.Millisecond)
		}

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && u1RecvAudio.Load() < 5 {
			time.Sleep(20 * time.Millisecond)
		}
		if u1RecvAudio.Load() < 5 {
			t.Fatalf("expected live Opus audio to reach u1, got %d", u1RecvAudio.Load())
		}

		rm, err := eng.GetRoom(r1.CallID)
		if err != nil {
			t.Fatalf("SFU GetRoom: %v", err)
		}
		for _, ps := range rm.Participants {
			if ps.PeerID == u2.UID {
				if ps.HasVideo || len(ps.VideoSSRCs) != 0 || ps.VideoPackets != 0 {
					t.Fatalf("NEW-F1 BYPASS: SFU promoted u2 video state while allow_video_call=false: %+v", ps)
				}
			}
		}
		if got := u1RecvVideo.Load(); got != 0 {
			t.Fatalf("NEW-F1 BYPASS: u1 received %d live VP8 RTP packets while allow_video_call=false!", got)
		}

		// MTProto must also see UnmutedVideoCount=0 and gp.Video unset.
		pgcObj, err := callRPC(t, gw, sess1, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 50})
		if err != nil {
			t.Fatalf("PhoneGetGroupCall: %v", err)
		}
		pgc := pgcObj.(*tg.PhoneGroupCall)
		if uv, _ := pgc.Call.(*tg.GroupCall).GetUnmutedVideoCount(); uv != 0 {
			t.Fatalf("expected UnmutedVideoCount=0, got %d", uv)
		}
		for _, p := range pgc.Participants {
			if _, ok := p.GetVideo(); ok {
				t.Fatalf("expected gp.Video unset while allow_video_call=false")
			}
		}
	})

	t.Run("NEW_F2_outsider_LeavePresentation_and_banned_GroupCall_RPCs_403", func(t *testing.T) {
		gw, st, _, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		outsider := &models.User{UID: "u_r27_i3_outsider", Username: "r27i3out", Nickname: "Outsider", Role: models.RoleMember, Status: "active"}
		_ = st.CreateUser(ctx, outsider)

		grp := &models.Group{GroupID: "g_r27_i3_f2_priv", Name: "Iter3 Private Group", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27811, 27911)
		sess2 := newTestLiveSession(u2.UID, 27812, 27912)
		sessOut := newTestLiveSession(outsider.UID, 27813, 27913)

		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27811,
			Title:    "Private Iter3 Room",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}
		inCallZeroAH := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: 0}

		if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("f2u1", "r27_i3_f2_password_24ch!", 661001, nil)},
		}); err != nil {
			t.Fatalf("u1 join: %v", err)
		}

		// Record meta.Version before outsider attacks.
		gw.groupCallsMu.RLock()
		verBefore := gw.groupCallByID[gcObj.ID].Version
		gw.groupCallsMu.RUnlock()

		// 1) Outsider with AccessHash:0 calling PhoneLeaveGroupCallPresentation MUST return 403 (0 leak, 0 version mutation)!
		if _, err := callRPC(t, gw, sessOut, &tg.PhoneLeaveGroupCallPresentationRequest{Call: inCallZeroAH}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("NEW-F2 BYPASS: expected 403 GROUPCALL_FORBIDDEN for outsider PhoneLeaveGroupCallPresentation, got %v", err)
		}
		if _, err := callRPC(t, gw, sessOut, &tg.PhoneLeaveGroupCallRequest{Call: inCallZeroAH}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("expected 403 GROUPCALL_FORBIDDEN for outsider PhoneLeaveGroupCall, got %v", err)
		}
		if _, err := callRPC(t, gw, sessOut, &tg.PhoneCheckGroupCallRequest{Call: inCallZeroAH, Sources: []int{661001}}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("expected 403 GROUPCALL_FORBIDDEN for outsider PhoneCheckGroupCall, got %v", err)
		}
		gw.groupCallsMu.RLock()
		verAfter := gw.groupCallByID[gcObj.ID].Version
		gw.groupCallsMu.RUnlock()
		if verAfter != verBefore {
			t.Fatalf("outsider calls mutated meta.Version: before=%d after=%d", verBefore, verAfter)
		}

		// 2) Member u2 (not a participant) calling PhoneLeaveGroupCallPresentation -> 400 USER_NOT_PARTICIPANT!
		if _, err := callRPC(t, gw, sess2, &tg.PhoneLeaveGroupCallPresentationRequest{Call: inCall}); !tgerr.Is(err, "USER_NOT_PARTICIPANT") {
			t.Fatalf("expected 400 USER_NOT_PARTICIPANT for non-participant member PhoneLeaveGroupCallPresentation, got %v", err)
		}

		// 3) Ban u2 (still in group_members) -> PhoneGetGroupCall, PhoneGetGroupParticipants, PhoneLeaveGroupCallPresentation,
		//    PhoneCheckGroupCall, PhoneDiscardGroupCall, PhoneEditGroupCallTitle, PhoneToggleGroupCallSettings ALL return 403!
		_ = st.AddGroupBan(ctx, grp.GroupID, u2.UID)

		if _, err := callRPC(t, gw, sess2, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 50}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("NEW-F2 BAN BYPASS: expected 403 CHANNEL_PRIVATE for banned PhoneGetGroupCall, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneGetGroupParticipantsRequest{Call: inCall, Limit: 50}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("NEW-F2 BAN BYPASS: expected 403 CHANNEL_PRIVATE for banned PhoneGetGroupParticipants, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneLeaveGroupCallPresentationRequest{Call: inCall}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("NEW-F2 BAN BYPASS: expected 403 GROUPCALL_FORBIDDEN for banned PhoneLeaveGroupCallPresentation, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneCheckGroupCallRequest{Call: inCall, Sources: []int{661001}}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("expected 403 GROUPCALL_FORBIDDEN for banned PhoneCheckGroupCall, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneDiscardGroupCallRequest{Call: inCall}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED for banned PhoneDiscardGroupCall, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneEditGroupCallTitleRequest{Call: inCall, Title: "Hacked"}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED for banned PhoneEditGroupCallTitle, got %v", err)
		}
		if _, err := callRPC(t, gw, sess2, &tg.PhoneToggleGroupCallSettingsRequest{Call: inCall}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED for banned PhoneToggleGroupCallSettings, got %v", err)
		}
	})

	t.Run("NEW_F3_WebA_participant_MTProto_JoinAndLeavePresentation_preserves_Store_state", func(t *testing.T) {
		gw, st, srv, _ := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_i3_f3_clobber", Name: "Iter3 CrossMode", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27821, 27921)
		sess2 := newTestLiveSession(u2.UID, 27822, 27922)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27821,
			Title:    "CrossMode Preservation Room",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// u2 joins via Web A HTTP sfu-join with has_video=true (meta.Peers[u2.UID] stays nil!).
		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		_, offer2 := makeTestWebOfferSDP(t, true)
		joinBody, _ := json.Marshal(map[string]any{
			"sdp_offer": offer2,
			"has_video": true,
		})
		reqJ := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/call/sfu-join", bytes.NewReader(joinBody))
		reqJ.Header.Set("Content-Type", "application/json")
		reqJ.Header.Set("Authorization", "Bearer "+tok2)
		recJ := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recJ, reqJ)
		if recJ.Code != http.StatusOK {
			t.Fatalf("Web A u2 sfu-join failed: %d %s", recJ.Code, recJ.Body.String())
		}
		var jResp struct {
			CallID string `json:"call_id"`
		}
		_ = json.Unmarshal(recJ.Body.Bytes(), &jResp)

		findStoreU2 := func() models.GroupCallParticipant {
			t.Helper()
			gc, err := st.GetGroupCall(ctx, jResp.CallID)
			if err != nil || gc == nil {
				t.Fatalf("GetGroupCall: %v", err)
			}
			for _, p := range gc.Participants {
				if p.UID == u2.UID {
					return p
				}
			}
			t.Fatalf("u2 not found in Store participants")
			return models.GroupCallParticipant{}
		}

		before := findStoreU2()
		beforeBlob := decodePersistedPeerSSRCs(before.VideoSSRCsJSON)
		if before.Source == 0 || !before.IsVideoOn || len(beforeBlob.VideoSSRCs) == 0 {
			t.Fatalf("unexpected pre-presentation Store state: source=%d isVideoOn=%v blob=%+v", before.Source, before.IsVideoOn, beforeBlob)
		}

		// Confirm meta.Peers[u2.UID] == nil before PhoneJoinGroupCallPresentation.
		gw.groupCallsMu.Lock()
		delete(gw.groupCallByID[gcObj.ID].Peers, u2.UID)
		gw.groupCallsMu.Unlock()

		// u2 calls MTProto PhoneJoinGroupCallPresentation!
		presParams := makeTGJoinParamsJSON("f3pr", "r27_i3_f3_pres_pwd_24ch!", 771001, []sfu.TGSSRCGroup{
			{Semantics: "SIM", Sources: []uint32{772001}},
		})
		if _, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: presParams},
		}); err != nil {
			t.Fatalf("u2 PhoneJoinGroupCallPresentation: %v", err)
		}

		afterJoin := findStoreU2()
		afterJoinBlob := decodePersistedPeerSSRCs(afterJoin.VideoSSRCsJSON)
		if afterJoin.Source != before.Source {
			t.Fatalf("NEW-F3 CLOBBER (JoinPresentation): Source changed %d -> %d!", before.Source, afterJoin.Source)
		}
		if !afterJoin.IsVideoOn {
			t.Fatalf("NEW-F3 CLOBBER (JoinPresentation): IsVideoOn reset from true to false!")
		}
		if len(afterJoinBlob.VideoSSRCs) != len(beforeBlob.VideoSSRCs) || afterJoinBlob.VideoSSRCs[0] != beforeBlob.VideoSSRCs[0] {
			t.Fatalf("NEW-F3 CLOBBER (JoinPresentation): VideoSSRCs changed %v -> %v!", beforeBlob.VideoSSRCs, afterJoinBlob.VideoSSRCs)
		}
		if !afterJoin.IsPresenting || afterJoin.PresentationSource == 0 {
			t.Fatalf("expected IsPresenting=true and PresentationSource!=0, got %+v", afterJoin)
		}

		// Delete meta.Peers[u2.UID] again to also test cold Store hydration on PhoneLeaveGroupCallPresentation!
		gw.groupCallsMu.Lock()
		delete(gw.groupCallByID[gcObj.ID].Peers, u2.UID)
		gw.groupCallsMu.Unlock()

		if _, err := callRPC(t, gw, sess2, &tg.PhoneLeaveGroupCallPresentationRequest{Call: inCall}); err != nil {
			t.Fatalf("u2 PhoneLeaveGroupCallPresentation: %v", err)
		}

		afterLeave := findStoreU2()
		afterLeaveBlob := decodePersistedPeerSSRCs(afterLeave.VideoSSRCsJSON)
		if afterLeave.Source != before.Source {
			t.Fatalf("NEW-F3 CLOBBER (LeavePresentation): Source changed %d -> %d!", before.Source, afterLeave.Source)
		}
		if !afterLeave.IsVideoOn {
			t.Fatalf("NEW-F3 CLOBBER (LeavePresentation): IsVideoOn reset from true to false!")
		}
		if len(afterLeaveBlob.VideoSSRCs) != len(beforeBlob.VideoSSRCs) || afterLeaveBlob.VideoSSRCs[0] != beforeBlob.VideoSSRCs[0] {
			t.Fatalf("NEW-F3 CLOBBER (LeavePresentation): VideoSSRCs changed %v -> %v!", beforeBlob.VideoSSRCs, afterLeaveBlob.VideoSSRCs)
		}
		if afterLeave.IsPresenting || afterLeave.PresentationSource != 0 {
			t.Fatalf("expected IsPresenting=false & PresentationSource=0 after leave, got %+v", afterLeave)
		}
	})
}

// TestRound27Iter4Regression_MTProtoMidCallFlagRefresh verifies R2-I3-2 / BUG-I3-3 end-to-end:
// when a native user joins while allow_video_call=false && allow_screen_share=false (SFU latches
// disallowVideo=true && disallowPresentation=true) and Admin enables both flags mid-call,
// PhoneEditGroupCallParticipant(VideoStopped=false) and PhoneJoinGroupCallPresentation refresh
// SFU live and succeed without requiring leave+rejoin.
func TestRound27Iter4Regression_MTProtoMidCallFlagRefresh(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	grp := &models.Group{GroupID: "g_r27_i4_flag_refresh", Name: "MidCall Flag Refresh", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID})
	gw.idMap.SeedFromStore(ctx, st)

	// Start with group call enabled, but video + screen share DISABLED!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowVideoCall = false
	curSet.Features.AllowScreenShare = false
	_ = st.UpdateSettings(ctx, curSet)

	sess1 := newTestLiveSession(u1.UID, 27901, 27951)
	chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chanAH := gw.idMap.AccessHash("channel", chanID)

	createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
		RandomID: 27901,
		Title:    "MidCall Refresh Room",
	})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

	// u1 joins while allow_video_call=false && allow_screen_share=false -> SFU latches disallowVideo=true, disallowPresentation=true.
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("i4mt", "r27_i4_mt_refresh_pwd_24!", 781001, nil)},
	}); err != nil {
		t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
	}

	// Locate active call ID for direct SFU state verification.
	activeGC, err := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
	if err != nil || activeGC == nil {
		t.Fatalf("GetActiveGroupCallByGroup: %v", err)
	}
	sc := gw.groupCallSFUClient()
	if sc == nil {
		t.Fatalf("expected non-nil SFU client")
	}

	// Before admin enables flags: both video edit and presentation join MUST be rejected by MTProto AND SFU has VideoCount==0!
	editEnable := &tg.PhoneEditGroupCallParticipantRequest{
		Call:         inCall,
		Participant:  &tg.InputPeerSelf{},
		VideoStopped: false,
	}
	editEnable.Flags.Set(3)
	if _, err := callRPC(t, gw, sess1, editEnable); !tgerr.Is(err, "VIDEO_CALL_FORBIDDEN") {
		t.Fatalf("expected 403 VIDEO_CALL_FORBIDDEN while allow_video_call=false, got %v", err)
	}
	presParams := makeTGJoinParamsJSON("i4pr", "r27_i4_mt_refresh_pwd_24!", 782001, []sfu.TGSSRCGroup{
		{Semantics: "SIM", Sources: []uint32{783001}},
	})
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
		Call:   inCall,
		Params: tg.DataJSON{Data: presParams},
	}); !tgerr.Is(err, "SCREEN_SHARE_FORBIDDEN") {
		t.Fatalf("expected 403 SCREEN_SHARE_FORBIDDEN while allow_screen_share=false, got %v", err)
	}
	// Also verify direct SFU UpdatePeerMedia/JoinPresentation reject while disallowed!
	tTrue := true
	if _, err := sc.UpdatePeerMedia(ctx, activeGC.CallID, sfu.UpdatePeerMediaRequest{
		PeerID:   u1.UID,
		HasVideo: &tTrue,
	}); err == nil {
		t.Fatalf("BUG-I3-3: direct SFU UpdatePeerMedia(HasVideo=true) succeeded while disallowVideo=true!")
	}
	if _, err := sc.JoinPresentation(ctx, activeGC.CallID, sfu.JoinPresentationRequest{
		PeerID:     u1.UID,
		Action:     "join",
		Mode:       sfu.PeerModeTelegram,
		ParamsJSON: presParams,
	}); err == nil {
		t.Fatalf("BUG-I3-3: direct SFU JoinPresentation succeeded while disallowPresentation=true!")
	}

	// Admin enables allow_video_call=true and allow_screen_share=true MID-CALL (no rejoin!).
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowScreenShare = true
	_ = st.UpdateSettings(ctx, curSet)

	// 1) Enabling video via PhoneEditGroupCallParticipant MUST refresh SFU DisallowVideo=false & activate camera!
	if _, err := callRPC(t, gw, sess1, editEnable); err != nil {
		t.Fatalf("mid-call PhoneEditGroupCallParticipant(VideoStopped=false) failed after admin enable: %v", err)
	}
	rs1, err := sc.GetRoom(ctx, activeGC.CallID)
	if err != nil {
		t.Fatalf("SFU GetRoom after video enable: %v", err)
	}
	if rs1.VideoCount != 1 || len(rs1.Participants) != 1 || !rs1.Participants[0].HasVideo {
		t.Fatalf("R2-I3-2: expected SFU VideoCount=1 & HasVideo=true after mid-call enable, got %+v", rs1)
	}

	// 2) Starting presentation via PhoneJoinGroupCallPresentation MUST refresh SFU DisallowPresentation=false & activate presentation!
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
		Call:   inCall,
		Params: tg.DataJSON{Data: presParams},
	}); err != nil {
		t.Fatalf("mid-call PhoneJoinGroupCallPresentation failed after admin enable: %v", err)
	}
	rs2, err := sc.GetRoom(ctx, activeGC.CallID)
	if err != nil {
		t.Fatalf("SFU GetRoom after presentation join: %v", err)
	}
	if rs2.VideoCount != 2 || len(rs2.Participants) != 1 || !rs2.Participants[0].HasVideo || !rs2.Participants[0].HasPresentation {
		t.Fatalf("R2-I3-2: expected SFU VideoCount=2 & HasVideo=true & HasPresentation=true after mid-call enable, got %+v", rs2)
	}
}

// TestRound27Iter5Regression_MTProtoLiveMediaFixes verifies BUG-I4-1, BUG-I4-2, BUG-I4-3, and BUG-I4-4
// end-to-end across MTProto Gateway + loopback SFU HTTP control plane + live DTLS-SRTP/ICE RTP!
func TestRound27Iter5Regression_MTProtoLiveMediaFixes(t *testing.T) {
	newTGClientPC := func(t *testing.T) *webrtc.PeerConnection {
		t.Helper()
		me := &webrtc.MediaEngine{}
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"},
			PayloadType:        111,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatalf("register opus: %v", err)
		}
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
			PayloadType:        100,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatalf("register vp8: %v", err)
		}
		se := webrtc.SettingEngine{}
		se.SetIncludeLoopbackCandidate(true)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
		pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		return pc
	}

	makeOfferSDP := func(t *testing.T, pc *webrtc.PeerConnection) string {
		t.Helper()
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		done := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		return pc.LocalDescription().SDP
	}

	extractTGPayloadFromOffer := func(t *testing.T, offerSDP string, includeVideoGroups bool) (sfu.GroupJoinPayload, uint32, uint32) {
		t.Helper()
		var parsed sdp.SessionDescription
		if err := parsed.UnmarshalString(offerSDP); err != nil {
			t.Fatalf("parse offer SDP: %v", err)
		}
		var ufrag, pwd, fpHash, fpVal string
		var audioSSRC, videoSSRC uint32
		scan := func(attrs []sdp.Attribute) {
			for _, a := range attrs {
				switch a.Key {
				case "ice-ufrag":
					if ufrag == "" {
						ufrag = a.Value
					}
				case "ice-pwd":
					if pwd == "" {
						pwd = a.Value
					}
				case "fingerprint":
					parts := strings.Fields(a.Value)
					if len(parts) >= 2 && fpHash == "" {
						fpHash = strings.ToLower(parts[0])
						fpVal = parts[1]
					}
				}
			}
		}
		scan(parsed.Attributes)
		for _, md := range parsed.MediaDescriptions {
			scan(md.Attributes)
			for _, a := range md.Attributes {
				if a.Key == "ssrc" {
					fields := strings.Fields(a.Value)
					if len(fields) > 0 {
						if v, err := strconv.ParseUint(fields[0], 10, 32); err == nil && v > 0 {
							if md.MediaName.Media == "audio" && audioSSRC == 0 {
								audioSSRC = uint32(v)
							} else if md.MediaName.Media == "video" && videoSSRC == 0 {
								videoSSRC = uint32(v)
							}
						}
					}
				}
			}
		}
		payload := sfu.GroupJoinPayload{
			Ufrag: ufrag,
			Pwd:   pwd,
			Fingerprints: []sfu.TGFingerprint{
				{Hash: fpHash, Setup: "active", Fingerprint: fpVal},
			},
			SSRC: audioSSRC,
		}
		if includeVideoGroups && videoSSRC != 0 {
			payload.Video = &sfu.TGJoinVideoSection{
				SSRCGroups: []sfu.TGSSRCGroup{
					{Semantics: "SIM", Sources: []uint32{videoSSRC}},
				},
			}
		}
		return payload, audioSSRC, videoSSRC
	}

	buildTGRemoteAnswer := func(t *testing.T, resp sfu.GroupJoinResponsePayload, clientOfferSDP string) string {
		t.Helper()
		var parsed sdp.SessionDescription
		if err := parsed.UnmarshalString(clientOfferSDP); err != nil {
			t.Fatalf("parse client offer: %v", err)
		}
		if len(resp.Transport.Fingerprints) == 0 || len(resp.Transport.Candidates) == 0 {
			t.Fatalf("missing transport fingerprints/candidates: %+v", resp.Transport)
		}
		fp := resp.Transport.Fingerprints[0]
		var udpCand sfu.TGICECandidate
		for _, c := range resp.Transport.Candidates {
			if c.Protocol == "udp" {
				udpCand = c
				break
			}
		}
		if udpCand.IP == "" {
			t.Fatalf("no UDP candidate in response: %+v", resp.Transport.Candidates)
		}
		var mids []string
		for i, md := range parsed.MediaDescriptions {
			mid := strconv.Itoa(i)
			if v, ok := md.Attribute("mid"); ok {
				mid = v
			}
			mids = append(mids, mid)
		}
		var b strings.Builder
		wl := func(line string) { b.WriteString(line); b.WriteString("\r\n") }
		wl("v=0")
		wl("o=- 8888888 2 IN IP4 127.0.0.1")
		wl("s=-")
		wl("t=0 0")
		wl("a=ice-lite")
		wl("a=group:BUNDLE " + strings.Join(mids, " "))
		wl("a=msid-semantic: WMS *")
		for i, md := range parsed.MediaDescriptions {
			mid := mids[i]
			if md.MediaName.Media == "audio" {
				wl("m=audio 9 UDP/TLS/RTP/SAVPF 111")
			} else {
				wl("m=video 9 UDP/TLS/RTP/SAVPF 100")
			}
			wl("c=IN IP4 " + udpCand.IP)
			wl("a=rtcp:9 IN IP4 0.0.0.0")
			wl("a=ice-ufrag:" + resp.Transport.Ufrag)
			wl("a=ice-pwd:" + resp.Transport.Pwd)
			wl(fmt.Sprintf("a=fingerprint:%s %s", fp.Hash, fp.Fingerprint))
			wl("a=setup:" + fp.Setup)
			wl("a=mid:" + mid)
			wl("a=sendrecv")
			wl("a=rtcp-mux")
			if md.MediaName.Media == "audio" {
				wl("a=rtpmap:111 opus/48000/2")
				wl("a=fmtp:111 minptime=10;useinbandfec=1")
			} else {
				wl("a=rtpmap:100 VP8/90000")
			}
			if i == 0 {
				wl(fmt.Sprintf("a=candidate:%s 1 udp %s %s %s typ host", udpCand.Foundation, udpCand.Priority, udpCand.IP, udpCand.Port))
			}
		}
		return b.String()
	}

	waitPCConnected := func(t *testing.T, pc *webrtc.PeerConnection) {
		t.Helper()
		if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
			return
		}
		ch := make(chan struct{}, 1)
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			if st == webrtc.PeerConnectionStateConnected {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		})
		if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
			return
		}
		select {
		case <-ch:
		case <-time.After(8 * time.Second):
			t.Fatalf("timed out waiting for PC connected, state=%s", pc.ConnectionState())
		}
	}

	joinWebReceiver := func(t *testing.T, srv *api.Server, groupID, tok string) (*webrtc.PeerConnection, *atomic.Int64, *atomic.Int64, *atomic.Int64) {
		t.Helper()
		pc := newTGClientPC(t)
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		var audCnt, camCnt, scrCnt atomic.Int64
		pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				pkt, _, err := remote.ReadRTP()
				if err != nil {
					return
				}
				if remote.Kind() == webrtc.RTPCodecTypeAudio {
					audCnt.Add(1)
				} else if len(pkt.Payload) >= 6 {
					switch pkt.Payload[5] {
					case 0xCA:
						camCnt.Add(1)
					case 0x5C:
						scrCnt.Add(1)
					}
				}
			}
		})
		body, _ := json.Marshal(map[string]any{"sdp_offer": makeOfferSDP(t, pc), "has_video": false})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/groups/"+groupID+"/call/sfu-join", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web A receiver sfu-join failed: %d %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			SDPAnswer string `json:"sdp_answer"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: resp.SDPAnswer}); err != nil {
			t.Fatalf("receiver SetRemoteDescription: %v", err)
		}
		return pc, &audCnt, &camCnt, &scrCnt
	}

	extractConnResp := func(t *testing.T, obj any, wantPresentation bool) sfu.GroupJoinResponsePayload {
		t.Helper()
		var out sfu.GroupJoinResponsePayload
		found := false
		for _, u := range obj.(*tg.Updates).Updates {
			if cu, ok := u.(*tg.UpdateGroupCallConnection); ok && cu.Presentation == wantPresentation {
				if err := json.Unmarshal([]byte(cu.Params.Data), &out); err != nil {
					t.Fatalf("unmarshal connection params: %v", err)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("missing UpdateGroupCallConnection (presentation=%v)", wantPresentation)
		}
		return out
	}

	t.Run("BUG_I4_1_VoiceOnlyNoSSRCGroups_BothFlagsFalse_MidCallEnable_LiveCamVP8FlowsWithoutRejoin", func(t *testing.T) {
		gw, st, srv, eng := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_i5_bug1", Name: "Iter5 Bug1 Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = false
		curSet.Features.AllowScreenShare = false
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27911, 27961)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27911,
			Title:    "Iter5 Bug1",
		})
		if err != nil {
			t.Fatalf("PhoneCreateGroupCall: %v", err)
		}
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}
		if gcObj.CanStartVideo {
			t.Fatalf("expected CanStartVideo=false while both flags are false")
		}

		// u1 joins with voice-only params (NO ssrc-groups!) while both allow_video_call=false && allow_screen_share=false.
		pc1 := newTGClientPC(t)
		aud1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "i5-1a", "i5-1a")
		cam1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "i5-1v", "i5-1v")
		_, _ = pc1.AddTrack(aud1)
		_, _ = pc1.AddTrack(cam1)
		offer1 := makeOfferSDP(t, pc1)
		payload1, _, _ := extractTGPayloadFromOffer(t, offer1, false) // NO ssrc-groups!
		raw1, _ := json.Marshal(payload1)

		joinObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: string(raw1)},
		})
		if err != nil {
			t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
		}
		connResp := extractConnResp(t, joinObj, false)
		if connResp.Video == nil {
			t.Fatalf("BUG-I4-1 DEFECT: expected Response.Video != nil (OfferIncludeVideo=true) even when both flags=false and no ssrc-groups!")
		}
		// Keep VideoJoined=false while both flags are false!
		for _, u := range joinObj.(*tg.Updates).Updates {
			if up, ok := u.(*tg.UpdateGroupCallParticipants); ok {
				for _, p := range up.Participants {
					if p.VideoJoined {
						t.Fatalf("expected VideoJoined=false while allow_video_call=false && allow_screen_share=false")
					}
				}
			}
		}
		if err := pc1.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: buildTGRemoteAnswer(t, connResp, offer1)}); err != nil {
			t.Fatalf("pc1 SetRemoteDescription: %v", err)
		}

		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		pc2, u2Aud, u2Cam, _ := joinWebReceiver(t, srv, grp.GroupID, tok2)
		waitPCConnected(t, pc1)
		waitPCConnected(t, pc2)

		// Mid-call Admin enables both flags -> u1 enables camera without rejoin -> live VP8 MUST flow!
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		editEnable := &tg.PhoneEditGroupCallParticipantRequest{
			Call:         inCall,
			Participant:  &tg.InputPeerSelf{},
			VideoStopped: false,
		}
		editEnable.Flags.Set(3)
		if _, err := callRPC(t, gw, sess1, editEnable); err != nil {
			t.Fatalf("mid-call PhoneEditGroupCallParticipant(VideoStopped=false): %v", err)
		}

		var seq uint16 = 1
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && (u2Aud.Load() < 5 || u2Cam.Load() < 5) {
			_ = aud1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x11},
			})
			_ = cam1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, byte(seq)},
			})
			seq++
			time.Sleep(20 * time.Millisecond)
		}
		activeGC, _ := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
		rm, _ := eng.GetRoom(activeGC.CallID)
		var u1VidPkts uint64
		for _, ps := range rm.Participants {
			if ps.PeerID == u1.UID {
				u1VidPkts = ps.VideoPackets
			}
		}
		if u2Aud.Load() < 5 || u2Cam.Load() < 5 || u1VidPkts < 5 {
			t.Fatalf("BUG-I4-1 DEFECT: live camera VP8 did not flow after mid-call enable (no ssrc-groups at join): u2Aud=%d u2Cam=%d u1VidPkts=%d",
				u2Aud.Load(), u2Cam.Load(), u1VidPkts)
		}
	})

	t.Run("BUG_I4_2_BlockedCamVP8BeforeEnable_MidCallEnable_SameSSRCResumesLiveVP8WithoutRejoin", func(t *testing.T) {
		gw, st, srv, eng := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		grp := &models.Group{GroupID: "g_r27_i5_bug2", Name: "Iter5 Bug2 Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID})
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = false
		curSet.Features.AllowScreenShare = false
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27921, 27971)
		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, _ := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27921,
			Title:    "Iter5 Bug2",
		})
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// u1 joins with pre-allocated ssrc-groups while allow_video_call=false.
		pc1 := newTGClientPC(t)
		aud1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "i5-2a", "i5-2a")
		cam1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "i5-2v", "i5-2v")
		_, _ = pc1.AddTrack(aud1)
		_, _ = pc1.AddTrack(cam1)
		offer1 := makeOfferSDP(t, pc1)
		payload1, _, _ := extractTGPayloadFromOffer(t, offer1, true)
		raw1, _ := json.Marshal(payload1)

		joinObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: string(raw1)},
		})
		if err != nil {
			t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
		}
		connResp := extractConnResp(t, joinObj, false)
		if err := pc1.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: buildTGRemoteAnswer(t, connResp, offer1)}); err != nil {
			t.Fatalf("pc1 SetRemoteDescription: %v", err)
		}

		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		pc2, u2Aud, u2Cam, _ := joinWebReceiver(t, srv, grp.GroupID, tok2)
		waitPCConnected(t, pc1)
		waitPCConnected(t, pc2)

		// Phase 1: Pump Opus + camera VP8 while allow_video_call=false -> Opus flows, VP8 100% drained/blocked!
		var seq uint16 = 1
		for i := 0; i < 30; i++ {
			_ = aud1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x22},
			})
			_ = cam1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, byte(seq)},
			})
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		deadlineAud := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadlineAud) && u2Aud.Load() < 5 {
			_ = aud1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x22},
			})
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		activeGC, _ := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
		rm1, _ := eng.GetRoom(activeGC.CallID)
		var u1State1 sfu.ParticipantState
		for _, ps := range rm1.Participants {
			if ps.PeerID == u1.UID {
				u1State1 = ps
			}
		}
		if u2Aud.Load() < 5 || u2Cam.Load() != 0 || u1State1.VideoPackets != 0 || u1State1.HasVideo || rm1.VideoCount != 0 {
			t.Fatalf("Phase 1 failed: u2Aud=%d u2Cam=%d u1VidPkts=%d HasVideo=%v VideoCount=%d",
				u2Aud.Load(), u2Cam.Load(), u1State1.VideoPackets, u1State1.HasVideo, rm1.VideoCount)
		}

		// Phase 2: Mid-call enable allow_video_call=true + PhoneEditGroupCallParticipant(VideoStopped=false)!
		curSet.Features.AllowVideoCall = true
		_ = st.UpdateSettings(ctx, curSet)
		editEnable := &tg.PhoneEditGroupCallParticipantRequest{
			Call:         inCall,
			Participant:  &tg.InputPeerSelf{},
			VideoStopped: false,
		}
		editEnable.Flags.Set(3)
		if _, err := callRPC(t, gw, sess1, editEnable); err != nil {
			t.Fatalf("mid-call PhoneEditGroupCallParticipant: %v", err)
		}

		// Phase 3: Pump camera VP8 on the EXACT SAME PC/SSRC without rejoin -> MUST resume live VP8!
		deadlineVid := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadlineVid) && u2Cam.Load() < 5 {
			_ = cam1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0xCA, byte(seq)},
			})
			seq++
			time.Sleep(20 * time.Millisecond)
		}
		rm2, _ := eng.GetRoom(activeGC.CallID)
		var u1VidPkts2 uint64
		for _, ps := range rm2.Participants {
			if ps.PeerID == u1.UID {
				u1VidPkts2 = ps.VideoPackets
			}
		}
		if u2Cam.Load() < 5 || u1VidPkts2 < 5 {
			t.Fatalf("BUG-I4-2 DEFECT: blocked SSRC stayed permanently dead after mid-call enable: u2Cam=%d u1VidPkts=%d",
				u2Cam.Load(), u1VidPkts2)
		}
	})

	t.Run("BUG_I4_3_NineDisallowedCameraPeersReleaseQuota_AllowedScreenShareSucceeds", func(t *testing.T) {
		gw, st, _, eng := bootRound27SFUHarness(t)
		ctx := context.Background()

		owner, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		grp := &models.Group{GroupID: "g_r27_i5_bug3", Name: "Iter5 Bug3 Room", OwnerUID: owner.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)

		memberUIDs := []string{owner.UID}
		sessions := []*liveSession{newTestLiveSession(owner.UID, 27930, 27980)}
		for i := 1; i <= 9; i++ {
			uid := fmt.Sprintf("u_r27_i5_q%02d", i)
			_ = st.CreateUser(ctx, &models.User{
				UID:      uid,
				Username: fmt.Sprintf("r27i5q%02d", i),
				Nickname: fmt.Sprintf("QUser %02d", i),
				Role:     models.RoleMember,
				Status:   "active",
			})
			memberUIDs = append(memberUIDs, uid)
			sessions = append(sessions, newTestLiveSession(uid, int64(27930+i), int64(27980+i)))
		}
		_ = st.AddGroupMembers(ctx, grp.GroupID, memberUIDs)
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, _ := callRPC(t, gw, sessions[0], &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27930,
			Title:    "Iter5 Bug3 Quota",
		})
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// 9 peers join with active camera video (9/9 quota) + 10th peer joins voice-only.
		for i := 0; i < 9; i++ {
			base := uint32(710000 + i*100)
			params := makeTGJoinParamsJSON(fmt.Sprintf("q5%02d", i), "r27_i5_quota_password_24!", base, []sfu.TGSSRCGroup{
				{Semantics: "SIM", Sources: []uint32{base + 1}},
			})
			if _, err := callRPC(t, gw, sessions[i], &tg.PhoneJoinGroupCallRequest{
				Call:         inCall,
				JoinAs:       &tg.InputPeerSelf{},
				VideoStopped: false,
				Params:       tg.DataJSON{Data: params},
			}); err != nil {
				t.Fatalf("peer %d join with camera: %v", i+1, err)
			}
		}
		if _, err := callRPC(t, gw, sessions[9], &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("q510", "r27_i5_quota_password_24!", 720000, nil)},
		}); err != nil {
			t.Fatalf("peer 10 voice join: %v", err)
		}

		activeGC, _ := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
		rmFull, _ := eng.GetRoom(activeGC.CallID)
		if rmFull.VideoCount != 9 {
			t.Fatalf("expected VideoCount=9, got %d", rmFull.VideoCount)
		}

		// Admin flips allow_video_call=false while keeping allow_screen_share=true!
		curSet.Features.AllowVideoCall = false
		_ = st.UpdateSettings(ctx, curSet)

		// All 9 camera peers hit PhoneEditGroupCallParticipant(VideoStopped=false) -> 403 + DisallowVideo=true releases all 9 slots!
		for i := 0; i < 9; i++ {
			editReq := &tg.PhoneEditGroupCallParticipantRequest{
				Call:         inCall,
				Participant:  &tg.InputPeerSelf{},
				VideoStopped: false,
			}
			editReq.Flags.Set(3)
			if _, err := callRPC(t, gw, sessions[i], editReq); !tgerr.Is(err, "VIDEO_CALL_FORBIDDEN") {
				t.Fatalf("peer %d expected 403 VIDEO_CALL_FORBIDDEN, got %v", i+1, err)
			}
		}
		rmCleared, _ := eng.GetRoom(activeGC.CallID)
		if rmCleared.VideoCount != 0 {
			t.Fatalf("BUG-I4-3 QUOTA STARVATION: expected VideoCount=0 after 9 peers latched DisallowVideo=true, got %d", rmCleared.VideoCount)
		}

		// Peer 10 calls ALLOWED PhoneJoinGroupCallPresentation -> MUST succeed (NOT GROUPCALL_VIDEO_TOO_MUCH)!
		presParams := makeTGJoinParamsJSON("q5pr", "r27_i5_quota_password_24!", 720500, []sfu.TGSSRCGroup{
			{Semantics: "SIM", Sources: []uint32{720501}},
		})
		if _, err := callRPC(t, gw, sessions[9], &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: presParams},
		}); err != nil {
			t.Fatalf("BUG-I4-3: allowed PhoneJoinGroupCallPresentation failed after 9 camera peers disallowed: %v", err)
		}
		rmAfter, _ := eng.GetRoom(activeGC.CallID)
		if rmAfter.VideoCount != 1 {
			t.Fatalf("expected VideoCount=1 after peer 10 started allowed screen-share, got %d", rmAfter.VideoCount)
		}
	})

	t.Run("BUG_I4_4_MidCallAllowScreenShareFalse_Outsider403NoSFUTouch_AndLivePresHalts", func(t *testing.T) {
		gw, st, srv, eng := bootRound27SFUHarness(t)
		ctx := context.Background()

		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		outsider := &models.User{UID: "u_r27_i5_out", Username: "r27i5out", Nickname: "Outsider", Role: models.RoleMember, Status: "active"}
		banned := &models.User{UID: "u_r27_i5_ban", Username: "r27i5ban", Nickname: "Banned", Role: models.RoleMember, Status: "active"}
		_ = st.CreateUser(ctx, outsider)
		_ = st.CreateUser(ctx, banned)

		grp := &models.Group{GroupID: "g_r27_i5_bug4", Name: "Iter5 Bug4 Room", OwnerUID: u1.UID, Kind: models.GroupKindGroup}
		_ = st.CreateGroup(ctx, grp)
		_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID, u2.UID, banned.UID})
		_ = st.AddGroupBan(ctx, grp.GroupID, banned.UID)
		gw.idMap.SeedFromStore(ctx, st)

		curSet, _ := st.GetSettings(ctx)
		curSet.Features.AllowGroupCall = true
		curSet.Features.AllowVideoCall = true
		curSet.Features.AllowScreenShare = true
		_ = st.UpdateSettings(ctx, curSet)

		sess1 := newTestLiveSession(u1.UID, 27941, 27991)
		sessOut := newTestLiveSession(outsider.UID, 27942, 27992)
		sessBan := newTestLiveSession(banned.UID, 27943, 27993)

		chanID := gw.idMap.GroupID(ctx, st, grp.GroupID)
		chanAH := gw.idMap.AccessHash("channel", chanID)
		createObj, _ := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: chanID, AccessHash: chanAH},
			RandomID: 27941,
			Title:    "Iter5 Bug4 ScreenShare",
		})
		gcObj := createObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
		inCall := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}

		// u1 joins main call (with Opus audio) and starts live presentation (with VP8 screen video).
		pc1 := newTGClientPC(t)
		aud1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "i5-4a", "i5-4a")
		_, _ = pc1.AddTrack(aud1)
		offer1 := makeOfferSDP(t, pc1)
		payload1, _, _ := extractTGPayloadFromOffer(t, offer1, false)
		raw1, _ := json.Marshal(payload1)
		joinObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
			Call:         inCall,
			JoinAs:       &tg.InputPeerSelf{},
			VideoStopped: true,
			Params:       tg.DataJSON{Data: string(raw1)},
		})
		if err != nil {
			t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
		}
		if err := pc1.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: buildTGRemoteAnswer(t, extractConnResp(t, joinObj, false), offer1)}); err != nil {
			t.Fatalf("pc1 SetRemoteDescription: %v", err)
		}

		// Web A u2 joins as receiver.
		tok2 := loginTestUserJWT(t, srv, "test02", "Test123456!")
		pc2, u2Aud, _, u2Scr := joinWebReceiver(t, srv, grp.GroupID, tok2)

		// u1 joins live presentation on presPC.
		pcPres := newTGClientPC(t)
		scr1, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "i5-4scr", "i5-4scr")
		_, _ = pcPres.AddTrack(scr1)
		offerPres := makeOfferSDP(t, pcPres)
		presPayload, _, _ := extractTGPayloadFromOffer(t, offerPres, true)
		rawPres, _ := json.Marshal(presPayload)
		presObj, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: string(rawPres)},
		})
		if err != nil {
			t.Fatalf("u1 PhoneJoinGroupCallPresentation: %v", err)
		}
		if err := pcPres.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: buildTGRemoteAnswer(t, extractConnResp(t, presObj, true), offerPres)}); err != nil {
			t.Fatalf("pcPres SetRemoteDescription: %v", err)
		}

		waitPCConnected(t, pc1)
		waitPCConnected(t, pc2)
		waitPCConnected(t, pcPres)

		// Stream live Opus + live presentation VP8 until u2 receives both.
		var seq uint16 = 1
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && (u2Aud.Load() < 5 || u2Scr.Load() < 5) {
			_ = aud1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x44},
			})
			_ = scr1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C, byte(seq)},
			})
			seq++
			time.Sleep(20 * time.Millisecond)
		}
		if u2Aud.Load() < 5 || u2Scr.Load() < 5 {
			t.Fatalf("expected live Opus + presentation VP8 before disable: u2Aud=%d u2Scr=%d", u2Aud.Load(), u2Scr.Load())
		}

		// Admin flips allow_screen_share=false mid-call!
		curSet.Features.AllowScreenShare = false
		_ = st.UpdateSettings(ctx, curSet)

		// 1) Outsider & banned member MUST STILL get 403 GROUPCALL_FORBIDDEN (membership/ban check FIRST!) without touching SFU!
		if _, err := callRPC(t, gw, sessOut, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: string(rawPres)},
		}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("BUG-I4-4: outsider expected 403 GROUPCALL_FORBIDDEN even when allow_screen_share=false, got %v", err)
		}
		if _, err := callRPC(t, gw, sessBan, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: string(rawPres)},
		}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("BUG-I4-4: banned member expected 403 GROUPCALL_FORBIDDEN even when allow_screen_share=false, got %v", err)
		}

		// 2) Active participant u1 hits PhoneJoinGroupCallPresentation -> 403 SCREEN_SHARE_FORBIDDEN + latches DisallowPresentation=true into SFU!
		if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallPresentationRequest{
			Call:   inCall,
			Params: tg.DataJSON{Data: string(rawPres)},
		}); !tgerr.Is(err, "SCREEN_SHARE_FORBIDDEN") {
			t.Fatalf("expected 403 SCREEN_SHARE_FORBIDDEN for active participant u1, got %v", err)
		}
		time.Sleep(80 * time.Millisecond)

		activeGC, _ := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
		rmStopped, _ := eng.GetRoom(activeGC.CallID)
		if rmStopped.VideoCount != 0 {
			t.Fatalf("BUG-I4-4: expected VideoCount=0 after DisallowPresentation=true latch, got %d", rmStopped.VideoCount)
		}
		for _, ps := range rmStopped.Participants {
			if ps.PeerID == u1.UID && ps.HasPresentation {
				t.Fatalf("BUG-I4-4: expected u1.HasPresentation=false after DisallowPresentation=true latch")
			}
		}

		// Pump more Opus + presentation VP8 -> presentation VP8 MUST remain frozen while Opus keeps flowing!
		audBefore := u2Aud.Load()
		scrBefore := u2Scr.Load()
		for i := 0; i < 25; i++ {
			_ = aud1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960},
				Payload: []byte{0xF8, 0xFF, 0xFE, 0x44},
			})
			_ = scr1.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 100, SequenceNumber: seq, Timestamp: uint32(seq) * 3000},
				Payload: []byte{0x10, 0x00, 0x9D, 0x01, 0x2A, 0x5C, byte(seq)},
			})
			seq++
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)
		if u2Aud.Load() <= audBefore {
			t.Fatalf("expected Opus audio to keep flowing after presentation stopped: before=%d after=%d", audBefore, u2Aud.Load())
		}
		if u2Scr.Load() != scrBefore {
			t.Fatalf("BUG-I4-4 DEFECT: live presentation VP8 kept flowing after allow_screen_share=false! scr %d -> %d", scrBefore, u2Scr.Load())
		}

		// Direct SFU JoinPresentation MUST now be rejected because DisallowPresentation=true is latched!
		sc := gw.groupCallSFUClient()
		if _, err := sc.JoinPresentation(ctx, activeGC.CallID, sfu.JoinPresentationRequest{
			PeerID:     u1.UID,
			Action:     "join",
			Mode:       sfu.PeerModeTelegram,
			ParamsJSON: string(rawPres),
		}); err == nil {
			t.Fatalf("BUG-I4-4 DEFECT: direct SFU JoinPresentation succeeded after DisallowPresentation=true latch!")
		}
	})
}
