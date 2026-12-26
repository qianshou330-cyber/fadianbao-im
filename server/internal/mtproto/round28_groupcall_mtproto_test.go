package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func enableR28MTProtoCallFlags(t *testing.T, st interface {
	GetSettings(context.Context) (models.SystemSettings, error)
	UpdateSettings(context.Context, models.SystemSettings) error
}) {
	t.Helper()
	ctx := context.Background()
	set, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	set.Features.AllowGroupCall = true
	set.Features.AllowVideoCall = true
	set.Features.AllowScreenShare = true
	if err := st.UpdateSettings(ctx, set); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
}

func decodePushedUpdates(t *testing.T, buf *bin.Buffer) []tg.UpdateClass {
	t.Helper()
	id, err := buf.PeekID()
	if err != nil {
		t.Fatalf("PeekID: %v", err)
	}
	switch id {
	case tg.UpdatesTypeID:
		var u tg.Updates
		if err := u.Decode(buf); err != nil {
			t.Fatalf("decode tg.Updates: %v", err)
		}
		return u.Updates
	case tg.UpdateShortTypeID:
		var u tg.UpdateShort
		if err := u.Decode(buf); err != nil {
			t.Fatalf("decode tg.UpdateShort: %v", err)
		}
		return []tg.UpdateClass{u.Update}
	default:
		t.Fatalf("unexpected pushed TL type ID 0x%x", id)
		return nil
	}
}

func tryReadPushedTL(gw *Gateway, ak crypto.AuthKey, clientMC *mtConn, timeout time.Duration) (*bin.Buffer, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw := &bin.Buffer{}
	if err := clientMC.Recv(ctx, raw); err != nil {
		return nil, false
	}
	enc := &crypto.EncryptedMessage{}
	if err := enc.DecodeWithoutCopy(raw); err != nil {
		return nil, false
	}
	plain, err := crypto.NewClientCipher(nil).Decrypt(ak, enc)
	if err != nil {
		return nil, false
	}
	return &bin.Buffer{Buf: plain.Data()}, true
}

func TestRound28_SRV06_MTProtoJoinMutedAndSelfUnmuteEnforcement(t *testing.T) {
	gw, st, _, eng := bootRound27SFUHarness(t)
	ctx := context.Background()
	enableR28MTProtoCallFlags(t, st)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	const gid = "g_r28_mt_srv06"
	if err := st.CreateGroup(ctx, &models.Group{
		GroupID:  gid,
		Name:     "MTProto SRV-06 Group",
		OwnerUID: u1.UID,
		Kind:     models.GroupKindGroup,
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	_ = st.AddGroupMembers(ctx, gid, []string{u1.UID, u2.UID})

	sess1 := newTestLiveSession(u1.UID, 280601, 280611)
	sess2 := newTestLiveSession(u2.UID, 280602, 280612)
	chID := gw.idMap.GroupID(ctx, st, gid)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	// 1. Owner u1 creates call and enables JoinMuted=true.
	crEnc, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{Peer: chPeer, RandomID: 2806001, Title: "SRV06 Room"})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	var inCall *tg.InputGroupCall
	for _, upd := range crEnc.(*tg.Updates).Updates {
		if ugc, ok := upd.(*tg.UpdateGroupCall); ok {
			if c, ok := ugc.Call.(*tg.GroupCall); ok {
				inCall = &tg.InputGroupCall{ID: c.ID, AccessHash: c.AccessHash}
			}
		}
	}
	if inCall == nil {
		t.Fatalf("missing created InputGroupCall")
	}
	toggleReq := &tg.PhoneToggleGroupCallSettingsRequest{Call: inCall}
	toggleReq.SetJoinMuted(true)
	if _, err := callRPC(t, gw, sess1, toggleReq); err != nil {
		t.Fatalf("PhoneToggleGroupCallSettings(JoinMuted=true): %v", err)
	}

	// 2. Non-admin u2 joins with Muted=false -> MUST be forced Muted=true & CanSelfUnmute=false in response, Store, and SFU!
	joinU2Enc, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		Muted:        false,
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r28u2a", "round28_u2_join_pwd_24ch!", 620001, nil)},
	})
	if err != nil {
		t.Fatalf("u2 PhoneJoinGroupCall: %v", err)
	}
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	checkedU2 := false
	for _, upd := range joinU2Enc.(*tg.Updates).Updates {
		if pUpd, ok := upd.(*tg.UpdateGroupCallParticipants); ok {
			for _, gp := range pUpd.Participants {
				if pu, ok := gp.Peer.(*tg.PeerUser); ok && pu.UserID == u2TGID {
					checkedU2 = true
					if !gp.Muted || gp.CanSelfUnmute {
						t.Fatalf("expected u2 Muted=true CanSelfUnmute=false under JoinMuted, got Muted=%v CanSelfUnmute=%v", gp.Muted, gp.CanSelfUnmute)
					}
				}
			}
		}
	}
	if !checkedU2 {
		t.Fatalf("u2 missing from join response participants")
	}

	gc, _ := st.GetActiveGroupCallByGroup(ctx, gid)
	rs, err := eng.GetRoom(gc.CallID)
	if err != nil {
		t.Fatalf("eng.GetRoom: %v", err)
	}
	for _, sp := range rs.Participants {
		if sp.PeerID == u2.UID && !sp.Muted {
			t.Fatalf("expected u2 muted in real SFU room under JoinMuted")
		}
	}

	// 3. Owner u1 joins with Muted=false -> admin bypasses JoinMuted cleanly.
	if _, err := callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		Muted:        false,
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r28u1a", "round28_u1_join_pwd_24ch!", 610001, nil)},
	}); err != nil {
		t.Fatalf("u1 PhoneJoinGroupCall: %v", err)
	}

	// 4. Non-admin u2 tries to self-unmute -> MUST return 403 CHAT_ADMIN_REQUIRED.
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	selfUnmute := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u2Peer}
	selfUnmute.SetMuted(false)
	if _, err := callRPC(t, gw, sess2, selfUnmute); !tgerr.IsCode(err, 403) || !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED on u2 self-unmute, got %v", err)
	}

	// 5. Non-admin u2 tries re-joining with Muted=false -> STILL forced Muted=true & CanSelfUnmute=false.
	if _, err := callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call:         inCall,
		JoinAs:       &tg.InputPeerSelf{},
		Muted:        false,
		VideoStopped: true,
		Params:       tg.DataJSON{Data: makeTGJoinParamsJSON("r28u2b", "round28_u2_rejn_pwd_24ch!", 620002, nil)},
	}); err != nil {
		t.Fatalf("u2 re-join: %v", err)
	}
	gc, _ = st.GetGroupCall(ctx, gc.CallID)
	for _, p := range gc.Participants {
		if p.UID == u2.UID && (!p.IsMuted || p.CanSelfUnmute) {
			t.Fatalf("u2 re-join bypassed JoinMuted: muted=%v canSelfUnmute=%v", p.IsMuted, p.CanSelfUnmute)
		}
	}

	// 6. Owner u1 unmutes u2 -> restores CanSelfUnmute=true, then u2 can self-mute & self-unmute.
	adminUnmute := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u2Peer}
	adminUnmute.SetMuted(false)
	if _, err := callRPC(t, gw, sess1, adminUnmute); err != nil {
		t.Fatalf("owner u1 unmute u2: %v", err)
	}
	selfMute := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u2Peer}
	selfMute.SetMuted(true)
	if _, err := callRPC(t, gw, sess2, selfMute); err != nil {
		t.Fatalf("u2 self-mute after restore: %v", err)
	}
	if _, err := callRPC(t, gw, sess2, selfUnmute); err != nil {
		t.Fatalf("u2 self-unmute after restore: %v", err)
	}

	// 7. Non-admin creator muted by group admin cannot self-unmute either!
	const gid2 = "g_r28_mt_srv06_creator"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: gid2, Name: "Creator Mute Test", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, gid2, []string{u1.UID, u2.UID})
	chID2 := gw.idMap.GroupID(ctx, st, gid2)
	chPeer2 := &tg.InputPeerChannel{ChannelID: chID2, AccessHash: gw.idMap.AccessHash("channel", chID2)}
	cr2, err := callRPC(t, gw, sess2, &tg.PhoneCreateGroupCallRequest{Peer: chPeer2, RandomID: 2806002, Title: "U2 Created"})
	if err != nil {
		t.Fatalf("u2 create call: %v", err)
	}
	var inCall2 *tg.InputGroupCall
	for _, upd := range cr2.(*tg.Updates).Updates {
		if ugc, ok := upd.(*tg.UpdateGroupCall); ok {
			if c, ok := ugc.Call.(*tg.GroupCall); ok {
				inCall2 = &tg.InputGroupCall{ID: c.ID, AccessHash: c.AccessHash}
			}
		}
	}
	_, _ = callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call: inCall2, JoinAs: &tg.InputPeerSelf{}, Muted: false, VideoStopped: true,
		Params: tg.DataJSON{Data: makeTGJoinParamsJSON("r28c2", "round28_c2_join_pwd_24ch!", 620010, nil)},
	})
	adminMuteCreator := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall2, Participant: u2Peer}
	adminMuteCreator.SetMuted(true)
	if _, err := callRPC(t, gw, sess1, adminMuteCreator); err != nil {
		t.Fatalf("owner u1 mute creator u2: %v", err)
	}
	creatorSelfUnmute := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall2, Participant: u2Peer}
	creatorSelfUnmute.SetMuted(false)
	if _, err := callRPC(t, gw, sess2, creatorSelfUnmute); !tgerr.IsCode(err, 403) || !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("non-admin creator bypassed admin mute! got err=%v", err)
	}
}

func TestRound28_SRV07_NonAdminVolumeEditLocalOnlyIsolation(t *testing.T) {
	gw, st, _, _ := bootRound27SFUHarness(t)
	ctx := context.Background()
	enableR28MTProtoCallFlags(t, st)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	const gid = "g_r28_mt_srv07"
	_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "SRV-07 Volume Group", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, gid, []string{u1.UID, u2.UID})

	sess1, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 280701)
	defer clean1()
	sess2 := newTestLiveSession(u2.UID, 280702, 280712)

	chID := gw.idMap.GroupID(ctx, st, gid)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	crEnc, err := callRPC(t, gw, sess1, &tg.PhoneCreateGroupCallRequest{Peer: chPeer, RandomID: 2807001, Title: "Vol Room"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var inCall *tg.InputGroupCall
	for _, upd := range crEnc.(*tg.Updates).Updates {
		if ugc, ok := upd.(*tg.UpdateGroupCall); ok {
			if c, ok := ugc.Call.(*tg.GroupCall); ok {
				inCall = &tg.InputGroupCall{ID: c.ID, AccessHash: c.AccessHash}
			}
		}
	}
	_, err = callRPC(t, gw, sess1, &tg.PhoneJoinGroupCallRequest{
		Call: inCall, JoinAs: &tg.InputPeerSelf{}, Muted: false, VideoStopped: true,
		Params: tg.DataJSON{Data: makeTGJoinParamsJSON("v7u1", "round28_v7_u1_pwd_24char!", 670001, nil)},
	})
	if err != nil {
		t.Fatalf("u1 join: %v", err)
	}
	_, err = callRPC(t, gw, sess2, &tg.PhoneJoinGroupCallRequest{
		Call: inCall, JoinAs: &tg.InputPeerSelf{}, Muted: false, VideoStopped: true,
		Params: tg.DataJSON{Data: makeTGJoinParamsJSON("v7u2", "round28_v7_u2_pwd_24char!", 670002, nil)},
	})
	if err != nil {
		t.Fatalf("u2 join: %v", err)
	}
	// Drain initial join push delivered to u1's pipe.
	_, _ = tryReadPushedTL(gw, ak1, mc1, 200*time.Millisecond)

	gw.groupCallsMu.RLock()
	verBefore := gw.groupCallByID[inCall.ID].Version
	gw.groupCallsMu.RUnlock()

	var hubMu sync.Mutex
	var hubEvents []wshub.Event
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		hubMu.Lock()
		hubEvents = append(hubEvents, evt)
		hubMu.Unlock()
	})

	// 1. Non-admin u2 sets Volume=1 on owner u1 -> local-only ack; ZERO mutation, ZERO version bump, ZERO broadcast!
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	volReq := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u1Peer}
	volReq.SetVolume(1)
	ackEnc, err := callRPC(t, gw, sess2, volReq)
	if err != nil {
		t.Fatalf("non-admin volume edit expected local ack, got err=%v", err)
	}
	if upds, ok := ackEnc.(*tg.Updates); !ok || len(upds.Updates) != 0 {
		t.Fatalf("expected empty local ack &tg.Updates{}, got %#v", ackEnc)
	}

	gw.groupCallsMu.RLock()
	verAfter := gw.groupCallByID[inCall.ID].Version
	u1VolInMeta := gw.groupCallByID[inCall.ID].Peers[u1.UID].Volume
	gw.groupCallsMu.RUnlock()
	if verAfter != verBefore {
		t.Fatalf("non-admin volume edit bumped meta.Version: before=%d after=%d", verBefore, verAfter)
	}
	if u1VolInMeta != 10000 {
		t.Fatalf("non-admin volume edit mutated u1 shared meta volume to %d", u1VolInMeta)
	}

	gc, _ := st.GetActiveGroupCallByGroup(ctx, gid)
	for _, p := range gc.Participants {
		if p.UID == u1.UID && p.Volume != 10000 {
			t.Fatalf("non-admin volume edit mutated u1 store volume to %d", p.Volume)
		}
	}
	if _, gotPush := tryReadPushedTL(gw, ak1, mc1, 150*time.Millisecond); gotPush {
		t.Fatalf("non-admin volume edit leaked MTProto push to u1")
	}
	hubMu.Lock()
	nonAdminHubCount := len(hubEvents)
	hubMu.Unlock()
	if nonAdminHubCount != 0 {
		t.Fatalf("non-admin volume edit leaked %d hub events", nonAdminHubCount)
	}

	// 1b. Non-admin sending compound Volume + Muted MUST return 403 CHAT_ADMIN_REQUIRED (never local-only ack)!
	for _, wantMuted := range []bool{true, false} {
		compoundReq := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u1Peer}
		compoundReq.SetVolume(5000)
		compoundReq.SetMuted(wantMuted)
		if _, err := callRPC(t, gw, sess2, compoundReq); !tgerr.IsCode(err, 403) || !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("non-admin compound Volume+Muted(%v) expected 403 CHAT_ADMIN_REQUIRED, got %v", wantMuted, err)
		}
	}
	gw.groupCallsMu.RLock()
	verAfterCompound := gw.groupCallByID[inCall.ID].Version
	u1AfterCompound := gw.groupCallByID[inCall.ID].Peers[u1.UID]
	gw.groupCallsMu.RUnlock()
	if verAfterCompound != verBefore || u1AfterCompound.Volume != 10000 || u1AfterCompound.Muted {
		t.Fatalf("compound Volume+Muted mutated state: ver=%d/%d vol=%d muted=%v",
			verAfterCompound, verBefore, u1AfterCompound.Volume, u1AfterCompound.Muted)
	}
	hubMu.Lock()
	compoundHubCount := len(hubEvents)
	hubMu.Unlock()
	if compoundHubCount != 0 {
		t.Fatalf("compound Volume+Muted leaked %d hub events", compoundHubCount)
	}

	// 2. Admin u1 editing u2's volume STILL persists, broadcasts with VolumeByAdmin=true, and notifies hub!
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	adminVolReq := &tg.PhoneEditGroupCallParticipantRequest{Call: inCall, Participant: u2Peer}
	adminVolReq.SetVolume(4200)
	adminVolEnc, err := callRPC(t, gw, sess1, adminVolReq)
	if err != nil {
		t.Fatalf("admin volume edit failed: %v", err)
	}
	foundAdminVol := false
	for _, upd := range adminVolEnc.(*tg.Updates).Updates {
		if pUpd, ok := upd.(*tg.UpdateGroupCallParticipants); ok {
			for _, gp := range pUpd.Participants {
				if pu, ok := gp.Peer.(*tg.PeerUser); ok && pu.UserID == u2TGID {
					vol, hasVol := gp.GetVolume()
					if hasVol && vol == 4200 && gp.VolumeByAdmin {
						foundAdminVol = true
					}
				}
			}
		}
	}
	if !foundAdminVol {
		t.Fatalf("expected admin volume edit to set volume=4200 & VolumeByAdmin=true")
	}
	hubMu.Lock()
	adminHubCount := len(hubEvents)
	hubMu.Unlock()
	if adminHubCount == 0 {
		t.Fatalf("expected admin volume edit to push group_call.updated to hub")
	}
}

func TestRound28_SRV08_BidirectionalGroupCallSyncAndLoopGuard(t *testing.T) {
	gw, st, srv, _ := bootRound27SFUHarness(t)
	ctx := context.Background()
	enableR28MTProtoCallFlags(t, st)

	t.Run("rest_to_mtproto_live_push_leave_and_discard_eviction", func(t *testing.T) {
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		const gid = "g_r28_srv08_r2m"
		_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "REST->MTProto Sync", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
		_ = st.AddGroupMembers(ctx, gid, []string{u1.UID, u2.UID})

		u1Sess, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 280801)
		defer clean1()

		u1Tok := loginTestUserJWT(t, srv, "test01", "Test123456!")
		u2Tok := loginTestUserJWT(t, srv, "test02", "Test123456!")

		postREST := func(method, path, tok string, body any) *httptest.ResponseRecorder {
			var rdr *bytes.Reader
			if body != nil {
				raw, _ := json.Marshal(body)
				rdr = bytes.NewReader(raw)
			} else {
				rdr = bytes.NewReader(nil)
			}
			req := httptest.NewRequest(method, path, rdr)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			return rec
		}

		// 1. Web A u2 starts call via REST -> u1 receives live UpdateGroupCall + UpdateGroupCallParticipants!
		startRec := postREST(http.MethodPost, "/api/v1/groups/"+gid+"/call", u2Tok, map[string]any{"title": "Web A Started"})
		if startRec.Code != http.StatusOK {
			t.Fatalf("REST start call: %d %s", startRec.Code, startRec.Body.String())
		}
		var startResp struct {
			Call models.GroupCall `json:"call"`
		}
		_ = json.Unmarshal(startRec.Body.Bytes(), &startResp)
		callID := startResp.Call.CallID

		waitForPush := func(desc string, match func([]tg.UpdateClass) bool) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				buf, ok := tryReadPushedTL(gw, ak1, mc1, 300*time.Millisecond)
				if !ok {
					continue
				}
				if match(decodePushedUpdates(t, buf)) {
					return
				}
			}
			t.Fatalf("timed out waiting for MTProto push: %s", desc)
		}

		var mtCallID, mtAccessHash int64
		waitForPush("UpdateGroupCall on REST start", func(upds []tg.UpdateClass) bool {
			for _, u := range upds {
				if ugc, ok := u.(*tg.UpdateGroupCall); ok {
					if c, ok := ugc.Call.(*tg.GroupCall); ok && c.ID != 0 {
						mtCallID = c.ID
						mtAccessHash = c.AccessHash
						return true
					}
				}
			}
			return false
		})
		// Drain companion participants push from start.
		_, _ = tryReadPushedTL(gw, ak1, mc1, 200*time.Millisecond)

		// 2. Web A u2 calls /sfu-join -> u1 receives UpdateGroupCallParticipants with u2, AND lookupGroupCallMeta merges u2!
		_, offerSDP := makeTestWebOfferSDP(t, false)
		sfuRec := postREST(http.MethodPost, "/api/v1/groups/"+gid+"/call/sfu-join", u2Tok, map[string]any{
			"call_id":   callID,
			"sdp_offer": offerSDP,
			"muted":     false,
		})
		if sfuRec.Code != http.StatusOK {
			t.Fatalf("REST sfu-join: %d %s", sfuRec.Code, sfuRec.Body.String())
		}
		u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
		waitForPush("UpdateGroupCallParticipants with u2 on REST sfu-join", func(upds []tg.UpdateClass) bool {
			for _, u := range upds {
				if pUpd, ok := u.(*tg.UpdateGroupCallParticipants); ok {
					for _, gp := range pUpd.Participants {
						if pu, ok := gp.Peer.(*tg.PeerUser); ok && pu.UserID == u2TGID && !gp.Left {
							return true
						}
					}
				}
			}
			return false
		})

		// Verify lookupGroupCallMeta / PhoneGetGroupCall sees u2 merged from store.
		inCall := &tg.InputGroupCall{ID: mtCallID, AccessHash: mtAccessHash}
		getEnc, err := callRPC(t, gw, u1Sess, &tg.PhoneGetGroupCallRequest{Call: inCall, Limit: 20})
		if err != nil {
			t.Fatalf("PhoneGetGroupCall: %v", err)
		}
		foundU2InGet := false
		for _, gp := range getEnc.(*tg.PhoneGroupCall).Participants {
			if pu, ok := gp.Peer.(*tg.PeerUser); ok && pu.UserID == u2TGID {
				foundU2InGet = true
			}
		}
		if !foundU2InGet {
			t.Fatalf("expected u2 visible in PhoneGetGroupCall after REST join")
		}

		// u1 joins via MTProto so call stays active when u2 leaves via REST.
		if _, err := callRPC(t, gw, u1Sess, &tg.PhoneJoinGroupCallRequest{
			Call: inCall, JoinAs: &tg.InputPeerSelf{}, Muted: false, VideoStopped: true,
			Params: tg.DataJSON{Data: makeTGJoinParamsJSON("r2mu1", "round28_r2m_u1_pwd_24ch!", 680001, nil)},
		}); err != nil {
			t.Fatalf("u1 MTProto join: %v", err)
		}

		// 3. Web A u2 leaves via REST -> u1 receives UpdateGroupCallParticipants with u2 Left=true!
		leaveRec := postREST(http.MethodPost, "/api/v1/calls/group/"+callID+"/leave", u2Tok, nil)
		if leaveRec.Code != http.StatusOK {
			t.Fatalf("REST leave: %d %s", leaveRec.Code, leaveRec.Body.String())
		}
		waitForPush("UpdateGroupCallParticipants with u2 Left=true on REST leave", func(upds []tg.UpdateClass) bool {
			for _, u := range upds {
				if pUpd, ok := u.(*tg.UpdateGroupCallParticipants); ok {
					for _, gp := range pUpd.Participants {
						if pu, ok := gp.Peer.(*tg.PeerUser); ok && pu.UserID == u2TGID && gp.Left {
							return true
						}
					}
				}
			}
			return false
		})

		// 4. Owner u1 discards call via REST -> u1 pipe receives GroupCallDiscarded AND cache evicted!
		discRec := postREST(http.MethodDelete, "/api/v1/calls/group/"+callID, u1Tok, nil)
		if discRec.Code != http.StatusOK {
			t.Fatalf("REST discard: %d %s", discRec.Code, discRec.Body.String())
		}
		waitForPush("UpdateGroupCall(GroupCallDiscarded) on REST discard", func(upds []tg.UpdateClass) bool {
			for _, u := range upds {
				if ugc, ok := u.(*tg.UpdateGroupCall); ok {
					if d, ok := ugc.Call.(*tg.GroupCallDiscarded); ok && d.ID == mtCallID {
						return true
					}
				}
			}
			return false
		})
		gw.groupCallsMu.RLock()
		_, stillByCallID := gw.groupCallByCallID[callID]
		_, stillByIntID := gw.groupCallByID[mtCallID]
		gw.groupCallsMu.RUnlock()
		if stillByCallID || stillByIntID {
			t.Fatalf("expected groupCall cache evicted after REST discard (byCallID=%v byIntID=%v)", stillByCallID, stillByIntID)
		}
	})

	t.Run("mtproto_to_webA_ws_with_origin_mtproto_and_zero_echo_loop", func(t *testing.T) {
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		const gid = "g_r28_srv08_m2r"
		_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "MTProto->Web A Sync", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
		_ = st.AddGroupMembers(ctx, gid, []string{u1.UID, u2.UID})

		u1Sess, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 280802)
		defer clean1()

		wsCh := gw.hub.RegisterMockOnlineForTest(u2.UID, "ws_u2_r28", []string{gid})

		chID := gw.idMap.GroupID(ctx, st, gid)
		chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

		crEnc, err := callRPC(t, gw, u1Sess, &tg.PhoneCreateGroupCallRequest{Peer: chPeer, RandomID: 2808002, Title: "MT Started"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		var inCall *tg.InputGroupCall
		for _, upd := range crEnc.(*tg.Updates).Updates {
			if ugc, ok := upd.(*tg.UpdateGroupCall); ok {
				if c, ok := ugc.Call.(*tg.GroupCall); ok {
					inCall = &tg.InputGroupCall{ID: c.ID, AccessHash: c.AccessHash}
				}
			}
		}
		if _, err := callRPC(t, gw, u1Sess, &tg.PhoneJoinGroupCallRequest{
			Call: inCall, JoinAs: &tg.InputPeerSelf{}, Muted: false, VideoStopped: true,
			Params: tg.DataJSON{Data: makeTGJoinParamsJSON("m2ru1", "round28_m2r_u1_pwd_24ch!", 680010, nil)},
		}); err != nil {
			t.Fatalf("join: %v", err)
		}
		if _, err := callRPC(t, gw, u1Sess, &tg.PhoneDiscardGroupCallRequest{Call: inCall}); err != nil {
			t.Fatalf("discard: %v", err)
		}

		// Collect WS frames delivered to Web A u2 -> expect group_call.updated & group_call.ended with origin="mtproto".
		gotUpdated := false
		gotEnded := false
		deadline := time.After(2 * time.Second)
		for !(gotUpdated && gotEnded) {
			select {
			case raw := <-wsCh:
				var evt struct {
					Type    string `json:"type"`
					Payload struct {
						Origin string            `json:"origin"`
						Call   *models.GroupCall `json:"call"`
					} `json:"payload"`
				}
				if err := json.Unmarshal(raw, &evt); err == nil {
					if evt.Type == "group_call.updated" && evt.Payload.Origin == "mtproto" && evt.Payload.Call != nil && evt.Payload.Call.CallID != "" {
						gotUpdated = true
					}
					if evt.Type == "group_call.ended" && evt.Payload.Origin == "mtproto" && evt.Payload.Call != nil && !evt.Payload.Call.IsActive {
						gotEnded = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for WS events (gotUpdated=%v gotEnded=%v)", gotUpdated, gotEnded)
			}
		}

		// Loop guard: u1 (the originating MTProto session) MUST NOT receive echoed MTProto pushes from the hub bridge!
		if _, echoed := tryReadPushedTL(gw, ak1, mc1, 200*time.Millisecond); echoed {
			t.Fatalf("loop guard violated: originating MTProto session received echoed group_call update from hub bridge")
		}
	})
}

func TestRound28_ContractW1_2_MessageContentsReadBridge(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()

	t.Run("dm_rest_origin_advances_pts_online_and_offline_and_pushes_update", func(t *testing.T) {
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")

		dmCh := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
		msgID := "msg_r28_ttl_dm_1"
		tgMsgID := gw.idMap.MsgID(msgID)
		if err := st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   msgID,
			TGMsgID:     tgMsgID,
			ChannelID:   dmCh,
			ChannelType: models.ChannelTypePerson,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeImage,
			PayloadJSON: `{"type":2,"ttl_seconds":5}`,
			CreatedAt:   time.Now().UTC(),
		}); err != nil {
			t.Fatalf("SaveAuditMessage: %v", err)
		}

		// Attach live pipe ONLY for sender u1; keep reader u2 offline to test getDifference PTS replay.
		_, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 281201)
		defer clean1()

		u1PtsBefore := gw.currentUserPts(u1.UID)
		u2PtsBefore := gw.currentUserPts(u2.UID)

		payload, _ := json.Marshal(map[string]any{
			"message_id":   msgID,
			"tg_msg_id":    tgMsgID,
			"channel_id":   dmCh,
			"channel_type": models.ChannelTypePerson,
			"reader_uid":   u2.UID,
			"burned":       true,
			"origin":       "rest",
		})
		gw.hub.PushToUIDs([]string{u1.UID, u2.UID}, wshub.Event{
			Type:        "message.contents_read",
			ChannelID:   dmCh,
			ChannelType: models.ChannelTypePerson,
			FromUID:     u2.UID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})

		// 1. Live sender u1 MUST receive UpdateReadMessagesContents with exact tgMsgID and Date > 0.
		buf := readPushedTL(t, gw, ak1, mc1, 2*time.Second)
		upds := decodePushedUpdates(t, buf)
		foundRC := false
		for _, u := range upds {
			if rc, ok := u.(*tg.UpdateReadMessagesContents); ok {
				dateVal, hasDate := rc.GetDate()
				if len(rc.Messages) == 1 && rc.Messages[0] == tgMsgID && rc.PtsCount == 1 && hasDate && dateVal > 0 {
					foundRC = true
				}
			}
		}
		if !foundRC {
			t.Fatalf("expected UpdateReadMessagesContents(msg=%d, date>0) on live sender pipe, got %#v", tgMsgID, upds)
		}

		// 2. BOTH online u1 AND offline u2 MUST advance PTS by 1.
		if got := gw.currentUserPts(u1.UID); got != u1PtsBefore+1 {
			t.Fatalf("expected u1 PTS=%d, got %d", u1PtsBefore+1, got)
		}
		if got := gw.currentUserPts(u2.UID); got != u2PtsBefore+1 {
			t.Fatalf("expected offline u2 PTS=%d, got %d", u2PtsBefore+1, got)
		}

		// 3. Offline u2 calling updates.getDifference from u2PtsBefore MUST replay UpdateReadMessagesContents!
		sess2 := newTestLiveSession(u2.UID, 281202, 281212)
		diffEnc, err := callRPC(t, gw, sess2, &tg.UpdatesGetDifferenceRequest{
			Pts:  u2PtsBefore,
			Date: int(time.Now().Unix()) - 60,
		})
		if err != nil {
			t.Fatalf("UpdatesGetDifference for u2: %v", err)
		}
		diff, ok := diffEnc.(*tg.UpdatesDifference)
		if !ok {
			t.Fatalf("expected *tg.UpdatesDifference, got %T", diffEnc)
		}
		replayed := false
		for _, u := range diff.OtherUpdates {
			if rc, ok := u.(*tg.UpdateReadMessagesContents); ok && len(rc.Messages) == 1 && rc.Messages[0] == tgMsgID {
				replayed = true
			}
		}
		if !replayed {
			t.Fatalf("expected updates.getDifference to replay UpdateReadMessagesContents for msg=%d, got %#v", tgMsgID, diff.OtherUpdates)
		}
	})

	t.Run("group_rest_origin_pushes_UpdateChannelReadMessagesContents", func(t *testing.T) {
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		const gid = "g_r28_rc_bridge"
		_ = st.CreateGroup(ctx, &models.Group{GroupID: gid, Name: "RC Group", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
		_ = st.AddGroupMembers(ctx, gid, []string{u1.UID, u2.UID})

		msgID := "msg_r28_ttl_grp_1"
		tgMsgID := gw.idMap.MsgID(msgID)
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   msgID,
			TGMsgID:     tgMsgID,
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeVoice,
			PayloadJSON: `{"type":4,"ttl_seconds":5}`,
			CreatedAt:   time.Now().UTC(),
		})

		_, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 281203)
		defer clean1()
		_, ak2, mc2, clean2 := attachLivePushPipe(t, gw, u2.UID, 281204)
		defer clean2()

		wantChID := gw.idMap.GroupID(ctx, st, gid)
		payload, _ := json.Marshal(map[string]any{
			"message_id":   msgID,
			"tg_msg_id":    tgMsgID,
			"channel_id":   gid,
			"channel_type": models.ChannelTypeGroup,
			"reader_uid":   u2.UID,
			"burned":       true,
			"origin":       "rest",
		})
		gw.hub.PushToUIDs([]string{u1.UID, u2.UID}, wshub.Event{
			Type:        "message.contents_read",
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     u2.UID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})

		checkChRC := func(label string, ak crypto.AuthKey, mc *mtConn) {
			t.Helper()
			buf := readPushedTL(t, gw, ak, mc, 2*time.Second)
			upds := decodePushedUpdates(t, buf)
			for _, u := range upds {
				if rc, ok := u.(*tg.UpdateChannelReadMessagesContents); ok && rc.ChannelID == wantChID && len(rc.Messages) == 1 && rc.Messages[0] == tgMsgID {
					return
				}
			}
			t.Fatalf("%s did not receive expected UpdateChannelReadMessagesContents(ch=%d msg=%d): %#v", label, wantChID, tgMsgID, upds)
		}
		checkChRC("sender u1", ak1, mc1)
		checkChRC("reader u2", ak2, mc2)
	})

	t.Run("mtproto_origin_strictly_ignored_zero_pts_and_zero_push", func(t *testing.T) {
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		dmCh := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
		msgID := "msg_r28_ttl_ignored"
		tgMsgID := gw.idMap.MsgID(msgID)

		_, ak1, mc1, clean1 := attachLivePushPipe(t, gw, u1.UID, 281205)
		defer clean1()

		u1PtsBefore := gw.currentUserPts(u1.UID)
		u2PtsBefore := gw.currentUserPts(u2.UID)

		payload, _ := json.Marshal(map[string]any{
			"message_id":   msgID,
			"tg_msg_id":    tgMsgID,
			"channel_id":   dmCh,
			"channel_type": models.ChannelTypePerson,
			"reader_uid":   u2.UID,
			"burned":       true,
			"origin":       "mtproto",
		})
		gw.processHubEventOrdered([]string{u1.UID, u2.UID}, wshub.Event{
			Type:        "message.contents_read",
			ChannelID:   dmCh,
			ChannelType: models.ChannelTypePerson,
			FromUID:     u2.UID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})

		if gw.currentUserPts(u1.UID) != u1PtsBefore || gw.currentUserPts(u2.UID) != u2PtsBefore {
			t.Fatalf("origin=mtproto must not increment PTS (u1=%d/%d u2=%d/%d)",
				u1PtsBefore, gw.currentUserPts(u1.UID), u2PtsBefore, gw.currentUserPts(u2.UID))
		}
		if _, got := tryReadPushedTL(gw, ak1, mc1, 150*time.Millisecond); got {
			t.Fatalf("origin=mtproto must not push duplicate MTProto update")
		}
	})
}
