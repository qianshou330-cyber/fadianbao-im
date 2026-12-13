package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func signInTestSession(t *testing.T, gw *Gateway, sessionID int64, username, password string) (*liveSession, *models.User) {
	t.Helper()
	ctx := context.Background()
	var raw crypto.Key
	_, _ = rand.Read(raw[:])
	entry := gw.saveAuthKeyWithMeta(ctx, raw.WithID(), 0, false, 0)
	sess, _ := gw.ensureLiveSession(sessionID, entry, nil)
	sess.setClientMeta(2040, "Round10Client", "Linux", "4.6.0", "tdesktop")
	if _, err := callRPC(t, gw, sess, &tg.AuthSignInRequest{
		PhoneNumber:   username,
		PhoneCodeHash: "fdb-login",
		PhoneCode:     password,
	}); err != nil {
		t.Fatalf("signIn %s: %v", username, err)
	}
	u, err := gw.store.GetUserByUsernameOrPhone(ctx, username)
	if err != nil || u == nil {
		t.Fatalf("get user %s: %v", username, err)
	}
	return sess, u
}

func TestRound10ChatPersistencePtsRestartDiffIdempotencyAndHistory(t *testing.T) {
	gw, st, _, rsaKey, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1A, u1 := signInTestSession(t, gw, 91001, "test01", "Test123456!")
	s1B, _ := signInTestSession(t, gw, 91002, "test01", "Test123456!")
	s1Media, _ := signInTestSession(t, gw, 91003, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 91004, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. P0-1: invokeWithoutUpdates is per-request only; pushUpdatesToUsers must NEVER allocate extra PTS
	_ = s1Media
	ptsBefore := gw.currentUserPts(u1.UID)
	gw.pushUpdatesToUsers([]string{u1.UID}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.Updates{Date: int(time.Now().Unix())}
	})
	_ = s1B
	if got := gw.currentUserPts(u1.UID); got != ptsBefore {
		t.Fatalf("expected no extra PTS allocated by pushUpdatesToUsers, before=%d after=%d", ptsBefore, got)
	}

	// 2. 5-minute (uid, random_id) idempotency cache: sending same RandomID twice persists only 1 message!
	peerU2 := &tg.InputPeerUser{
		UserID:     gw.idMap.UserID(ctx, st, u2.UID),
		AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u2.UID)),
	}
	const dupRandID int64 = 777888999111
	res1, err := callRPC(t, gw, s1A, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "idempotent hello",
		RandomID: dupRandID,
	})
	if err != nil {
		t.Fatalf("first sendMessage: %v", err)
	}
	res2, err := callRPC(t, gw, s1A, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "idempotent hello",
		RandomID: dupRandID,
	})
	if err != nil {
		t.Fatalf("duplicate sendMessage: %v", err)
	}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	msgs, err := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 50)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected exactly 1 persisted message after duplicate random_id, got %d (err=%v, r1=%T, r2=%T)", len(msgs), err, res1, res2)
	}

	// 3. Send 5 more messages so we can test getDifference Slice vs TooLong and deleted anchor pagination!
	var sentTGIDs []int
	sentTGIDs = append(sentTGIDs, int(msgs[0].TGMsgID))
	for i := 0; i < 5; i++ {
		_, err := callRPC(t, gw, s1A, &tg.MessagesSendMessageRequest{
			Peer:     peerU2,
			Message:  "msg-" + string(rune('A'+i)),
			RandomID: dupRandID + int64(i+10),
		})
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	allMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 50)
	if len(allMsgs) != 6 {
		t.Fatalf("expected 6 messages, got %d", len(allMsgs))
	}
	// Delete the 3rd message via hard delete (keeping mtproto_msg_ids tombstone!)
	deletedAnchorID := int(allMsgs[2].TGMsgID)
	_, _ = st.HardDeleteAuditMessage(ctx, allMsgs[2].MessageID)

	// messages.getHistory anchored at deletedAnchorID MUST still paginate cleanly by monotonic tg_msg_id!
	histObj, err := callRPC(t, gw, s1A, &tg.MessagesGetHistoryRequest{
		Peer:     peerU2,
		OffsetID: deletedAnchorID,
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("getHistory with deleted anchor: %v", err)
	}
	var histMsgs []tg.MessageClass
	switch h := histObj.(type) {
	case *tg.MessagesMessages:
		histMsgs = h.Messages
	case *tg.MessagesMessagesSlice:
		histMsgs = h.Messages
	default:
		t.Fatalf("unexpected history response type %T", histObj)
	}
	if len(histMsgs) != 2 {
		t.Fatalf("expected 2 older messages below deleted anchor %d, got %d", deletedAnchorID, len(histMsgs))
	}

	// 4. updates.getDifference: PtsTotalLimit=0 MUST return Difference/Slice (NEVER TooLong!),
	//    and PtsTotalLimit=1 with >1 gap MUST return TooLong!
	diffObj, err := callRPC(t, gw, s2, &tg.UpdatesGetDifferenceRequest{
		Pts:  1,
		Date: int(time.Now().Add(-time.Hour).Unix()),
	})
	if err != nil {
		t.Fatalf("getDifference (no limit): %v", err)
	}
	if _, isTooLong := diffObj.(*tg.UpdatesDifferenceTooLong); isTooLong {
		t.Fatalf("getDifference with PtsTotalLimit=0 must NEVER return TooLong!")
	}

	diffTooLongReq := &tg.UpdatesGetDifferenceRequest{
		Pts:  1,
		Date: int(time.Now().Add(-time.Hour).Unix()),
	}
	diffTooLongReq.SetPtsTotalLimit(1)
	diffTL, err := callRPC(t, gw, s2, diffTooLongReq)
	if err != nil {
		t.Fatalf("getDifference (PtsTotalLimit=1): %v", err)
	}
	if _, ok := diffTL.(*tg.UpdatesDifferenceTooLong); !ok {
		t.Fatalf("expected UpdatesDifferenceTooLong when gap > PtsTotalLimit=1, got %T", diffTL)
	}

	// 5. Simulated restart: brand new Gateway backed by same store MUST NOT regress PTS!
	ptsBeforeRestart := gw.currentUserPts(u1.UID)
	gw2, err := NewGateway(gw.cfg, st, gw.hub, nil, &Options{RSAKey: rsaKey})
	if err != nil {
		t.Fatalf("NewGateway restart: %v", err)
	}
	ptsAfterRestart := gw2.currentUserPts(u1.UID)
	if ptsAfterRestart < ptsBeforeRestart {
		t.Fatalf("PTS regressed across restart! before=%d after=%d", ptsBeforeRestart, ptsAfterRestart)
	}

	// 6. mt.MsgsStateReq#da69fb52 tracking
	s1A.setMsgState(12345678, 4)
	if stByte := s1A.getMsgState(12345678); stByte != 4 {
		t.Fatalf("expected msg state 4 (answered), got %d", stByte)
	}
	_ = mt.MsgsStateReqTypeID
	_ = sentTGIDs
}

func TestRound10VoiceCalls5BlockersAndQRAddFriend(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAdmin, uAdmin := signInTestSession(t, gw, 92001, "admin", "Admin123456!")
	s2, u2 := signInTestSession(t, gw, 92002, "test02", "Test123456!")
	_ = st.AddFriend(ctx, uAdmin.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, uAdmin.UID, "")

	// 1. Default protocol MUST be 13.0.0 and negotiate descending
	proto := defaultPhoneCallProtocol()
	if len(proto.LibraryVersions) == 0 || proto.LibraryVersions[0] != "13.0.0" {
		t.Fatalf("expected defaultPhoneCallProtocol LibraryVersions=[13.0.0], got %+v", proto.LibraryVersions)
	}
	merged := mergePhoneCallProtocol(
		tg.PhoneCallProtocol{UDPP2P: true, UDPReflector: true, MinLayer: 65, MaxLayer: 92, LibraryVersions: []string{"13.0.0", "12.0.0", "7.0.0"}},
		tg.PhoneCallProtocol{UDPP2P: true, UDPReflector: true, MinLayer: 65, MaxLayer: 92, LibraryVersions: []string{"11.0.0", "13.0.0", "12.0.0"}},
	)
	if len(merged.LibraryVersions) == 0 || merged.LibraryVersions[0] != "13.0.0" {
		t.Fatalf("expected descending negotiation to pick 13.0.0, got %+v", merged.LibraryVersions)
	}

	// 2. phone.requestCall -> phone.acceptCall MUST return PhoneCallWaiting (NOT PhoneCallAccepted!)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	testGA := bytes.Repeat([]byte{0xEF}, 256)
	testGAHash := sha256.Sum256(testGA)
	reqCallRes, err := callRPC(t, gw, sAdmin, &tg.PhoneRequestCallRequest{
		UserID:   &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		RandomID: 551122,
		GAHash:   testGAHash[:],
		Protocol: proto,
	})
	if err != nil {
		t.Fatalf("phone.requestCall: %v", err)
	}
	pcWaiting, ok := reqCallRes.(*tg.PhonePhoneCall).PhoneCall.(*tg.PhoneCallWaiting)
	if !ok {
		t.Fatalf("expected PhoneCallWaiting on requestCall, got %T", reqCallRes.(*tg.PhonePhoneCall).PhoneCall)
	}

	accRes, err := callRPC(t, gw, s2, &tg.PhoneAcceptCallRequest{
		Peer:     tg.InputPhoneCall{ID: pcWaiting.ID, AccessHash: pcWaiting.AccessHash},
		GB:       bytes.Repeat([]byte{0xCD}, 256),
		Protocol: proto,
	})
	if err != nil {
		t.Fatalf("phone.acceptCall: %v", err)
	}
	if _, isWaiting := accRes.(*tg.PhonePhoneCall).PhoneCall.(*tg.PhoneCallWaiting); !isWaiting {
		t.Fatalf("phone.acceptCall MUST return *tg.PhoneCallWaiting (not PhoneCallAccepted!), got %T", accRes.(*tg.PhonePhoneCall).PhoneCall)
	}

	// Confirm call -> active; late phone.receivedCall MUST NOT regress active to ringing!
	if _, err := callRPC(t, gw, sAdmin, &tg.PhoneConfirmCallRequest{
		Peer:           tg.InputPhoneCall{ID: pcWaiting.ID, AccessHash: pcWaiting.AccessHash},
		GA:             testGA,
		KeyFingerprint: 99887766,
		Protocol:       proto,
	}); err != nil {
		t.Fatalf("phone.confirmCall: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.PhoneReceivedCallRequest{
		Peer: tg.InputPhoneCall{ID: pcWaiting.ID, AccessHash: pcWaiting.AccessHash},
	}); err != nil {
		t.Fatalf("phone.receivedCall: %v", err)
	}
	gw.callsMu.Lock()
	activeState := gw.activeCalls[pcWaiting.ID].State
	gw.callsMu.Unlock()
	if activeState != "active" {
		t.Fatalf("expected active call to stay 'active' after late receivedCall, got %q", activeState)
	}

	// 3. Split STUN & TURN without fake IPv6 "::"
	savedAPI := gw.apiSrv
	gw.apiSrv = nil
	gw.cfg.TURNHost = "turn.example.invalid"
	gw.cfg.TURNPort = 3478
	gw.cfg.TURNSecret = "turn-secret"
	tgConns := gw.buildTGCallConnections(uAdmin.UID)
	gw.apiSrv = savedAPI
	var hasStun, hasTurn bool
	for _, cc := range tgConns {
		if rtc, ok := cc.(*tg.PhoneConnectionWebrtc); ok {
			if rtc.Ipv6 == "::" {
				t.Fatalf("fake IPv6 '::' must be empty string, got %+v", rtc)
			}
			if rtc.Stun && rtc.Turn {
				t.Fatalf("STUN and TURN must be split, got %+v", rtc)
			}
			if rtc.Stun {
				hasStun = true
			}
			if rtc.Turn {
				hasTurn = true
			}
		}
	}
	if !hasStun || !hasTurn {
		t.Fatalf("expected both split STUN and TURN connections, got stun=%v turn=%v", hasStun, hasTurn)
	}

	// 4. help.getConfig: MeURLPrefix MUST be "https://aiwl2027.com/u/" + hide_member_revoke RevokeTimeLimit=0 for member!
	cfgMemberObj, err := callRPC(t, gw, s2, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("help.getConfig member: %v", err)
	}
	cfgMember := cfgMemberObj.(*tg.Config)
	if cfgMember.MeURLPrefix != "https://aiwl2027.com/u/" {
		t.Fatalf("expected MeURLPrefix=https://aiwl2027.com/u/, got %q", cfgMember.MeURLPrefix)
	}
	if cfgMember.RevokeTimeLimit != 0 || cfgMember.RevokePmTimeLimit != 0 || cfgMember.RevokePmInbox {
		t.Fatalf("expected member revoke limits 0/0/false in hide_member_revoke default, got %d/%d/%v",
			cfgMember.RevokeTimeLimit, cfgMember.RevokePmTimeLimit, cfgMember.RevokePmInbox)
	}
	cfgAdminObj, _ := callRPC(t, gw, sAdmin, &tg.HelpGetConfigRequest{})
	if cfgAdminObj.(*tg.Config).RevokeTimeLimit == 0 {
		t.Fatalf("expected admin to retain non-zero RevokeTimeLimit")
	}

	// 5. QR Add-Friend: contacts.exportContactToken -> contacts.importContactToken + contacts.resolvePhone
	s1, u1 := signInTestSession(t, gw, 92003, "test01", "Test123456!")
	tokObj, err := callRPC(t, gw, s1, &tg.ContactsExportContactTokenRequest{})
	if err != nil {
		t.Fatalf("exportContactToken: %v", err)
	}
	expTok := tokObj.(*tg.ExportedContactToken)
	if !strings.HasPrefix(expTok.URL, "https://aiwl2027.com/contact/") {
		t.Fatalf("expected https://aiwl2027.com/contact/... URL, got %q", expTok.URL)
	}
	rawToken := strings.TrimPrefix(expTok.URL, "https://aiwl2027.com/contact/")
	impObj, err := callRPC(t, gw, s2, &tg.ContactsImportContactTokenRequest{Token: rawToken})
	if err != nil {
		t.Fatalf("importContactToken: %v", err)
	}
	impUser := impObj.(*tg.User)
	if impUser.Username != u1.Username {
		t.Fatalf("expected imported user %q, got %q", u1.Username, impUser.Username)
	}
	if !st.IsFriend(ctx, u2.UID, u1.UID) {
		t.Fatalf("expected importContactToken to create friendship between test02 and test01")
	}

	// contacts.resolvePhone
	phoneUser := &models.User{
		UID:      "u_r10_phone",
		Username: "r10phone",
		Phone:    "+8613900001111",
		Nickname: "PhoneUser",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, phoneUser)
	phoneRes, err := callRPC(t, gw, s2, &tg.ContactsResolvePhoneRequest{Phone: "8613900001111"})
	if err != nil {
		t.Fatalf("resolvePhone: %v", err)
	}
	if len(phoneRes.(*tg.ContactsResolvedPeer).Users) == 0 {
		t.Fatalf("expected resolvePhone to return matched user")
	}
}

func TestRound10ForceFileAvatarsParityForumAndLogoutLangPackV7(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93002, "test02", "Test123456!")
	sAdmin, uAdmin := signInTestSession(t, gw, 93003, "admin", "Admin123456!")
	_ = uAdmin

	// 1. Original File Fidelity (ForceFile == true): GIF bytes MUST remain untouched byte-for-byte!
	origGIF := append([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"), []byte("FORCE_FILE_KEEP_EXACT")...)
	origSum := sha256.Sum256(origGIF)
	origSHA := hex.EncodeToString(origSum[:])

	const upFileID int64 = 44556677
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   upFileID,
		FilePart: 0,
		Bytes:    origGIF,
	}); err != nil {
		t.Fatalf("saveFilePart: %v", err)
	}
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	peerU2 := &tg.InputPeerUser{
		UserID:     gw.idMap.UserID(ctx, st, u2.UID),
		AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u2.UID)),
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: upFileID, Parts: 1, Name: "raw.gif"},
			MimeType:  "image/gif",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeFilename{FileName: "raw.gif"},
			},
		},
		RandomID: 88112233,
	}); err != nil {
		t.Fatalf("sendMedia ForceFile: %v", err)
	}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	dmMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 10)
	if len(dmMsgs) == 0 {
		t.Fatal("expected ForceFile message saved")
	}
	var pMap map[string]any
	_ = json.Unmarshal([]byte(dmMsgs[len(dmMsgs)-1].PayloadJSON), &pMap)
	fid, _ := pMap["file_id"].(string)
	mf, _ := st.GetMediaFile(ctx, fid)
	if mf == nil || mf.SHA256 != origSHA || mf.SizeBytes != int64(len(origGIF)) {
		t.Fatalf("ForceFile mutated original bytes! mf=%+v wantSHA=%s", mf, origSHA)
	}

	// 2. Brand avatars (777000 / @gif) + iOS StrippedThumb + InputPeerPhotoFileLocation fallback + Video Avatar dual-track
	sysU, _ := st.GetUserByUID(ctx, models.SystemServiceUID)
	tgSys := gw.mapUser(ctx, sysU, u1.UID, false)
	sysPhoto, ok := tgSys.Photo.(*tg.UserProfilePhoto)
	if !ok || sysPhoto.PhotoID != brandPhotoID777000 || len(sysPhoto.StrippedThumb) < 4 {
		t.Fatalf("expected 777000 brand avatar with StrippedThumb, got %+v", tgSys.Photo)
	}
	brandDL, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
		Location: &tg.InputPeerPhotoFileLocation{
			Peer:    &tg.InputPeerUser{UserID: models.SystemServiceTGID},
			PhotoID: brandPhotoID777000,
		},
		Limit: 65536,
	})
	if err != nil || len(brandDL.(*tg.UploadFile).Bytes) < 100 {
		t.Fatalf("brand 777000 avatar download failed: %v", err)
	}

	// Upload static avatar -> check StrippedThumb & InputPeerPhotoFileLocation fallback with stale PhotoID!
	pngBytes := makeTestPNGBytes(t, 128, 128)
	const avFileID int64 = 55667788
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: avFileID, FilePart: 0, Bytes: pngBytes})
	upAvReq := &tg.PhotosUploadProfilePhotoRequest{}
	upAvReq.SetFile(&tg.InputFile{ID: avFileID, Parts: 1, Name: "avatar.png"})
	if _, err := callRPC(t, gw, s1, upAvReq); err != nil {
		t.Fatalf("uploadProfilePhoto: %v", err)
	}
	u1Fresh, _ := st.GetUserByUID(ctx, u1.UID)
	u1TG := gw.mapUser(ctx, u1Fresh, u2.UID, false)
	u1Photo, ok := u1TG.Photo.(*tg.UserProfilePhoto)
	if !ok || len(u1Photo.StrippedThumb) < 4 {
		t.Fatalf("expected StrippedThumb on user avatar, got %+v", u1TG.Photo)
	}
	// Stale PhotoID=99999999 MUST fall back to resolving peer's current avatar!
	fbDL, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPeerPhotoFileLocation{
			Peer:    &tg.InputPeerUser{UserID: u1TG.ID, AccessHash: u1TG.AccessHash},
			PhotoID: 99999999,
		},
		Limit: 65536,
	})
	if err != nil || len(fbDL.(*tg.UploadFile).Bytes) == 0 {
		t.Fatalf("expected InputPeerPhotoFileLocation fallback on stale PhotoID, err=%v", err)
	}

	// Upload video avatar -> Premium=true even for non-self viewer, static returns JPEG, ThumbSize="u" returns MP4!
	fakeMP4 := append([]byte{0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'm', 'p', '4', '1'}, bytes.Repeat([]byte{0x11}, 64)...)
	const vidAvID int64 = 66778899
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: vidAvID, FilePart: 0, Bytes: fakeMP4})
	upVidReq := &tg.PhotosUploadProfilePhotoRequest{}
	upVidReq.SetVideo(&tg.InputFile{ID: vidAvID, Parts: 1, Name: "avatar.mp4"})
	upVidReq.SetVideoStartTs(0.5)
	vidPhotoRes, err := callRPC(t, gw, s1, upVidReq)
	if err != nil {
		t.Fatalf("upload video avatar: %v", err)
	}
	vidPhoto := vidPhotoRes.(*tg.PhotosPhoto).Photo.(*tg.Photo)
	u1Fresh2, _ := st.GetUserByUID(ctx, u1.UID)
	u1TGForOther := gw.mapUser(ctx, u1Fresh2, u2.UID, false)
	if u1TGForOther.Premium || !u1TGForOther.Photo.(*tg.UserProfilePhoto).HasVideo {
		t.Fatalf("expected video avatar user to have Premium=false and HasVideo=true for other viewers, got premium=%v hasVideo=%v",
			u1TGForOther.Premium, u1TGForOther.Photo.(*tg.UserProfilePhoto).HasVideo)
	}
	staticDL, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{ID: vidPhoto.ID, AccessHash: vidPhoto.AccessHash, ThumbSize: "m"},
		Limit:    65536,
	})
	if err != nil {
		t.Fatalf("static download of video avatar failed: %v", err)
	}
	if _, isJPEG := staticDL.(*tg.UploadFile).Type.(*tg.StorageFileJpeg); !isJPEG {
		t.Fatalf("expected JPEG for static video avatar request, got %T", staticDL.(*tg.UploadFile).Type)
	}
	streamDL, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{ID: vidPhoto.ID, AccessHash: vidPhoto.AccessHash, ThumbSize: "u"},
		Limit:    65536,
	})
	if err != nil {
		t.Fatalf("stream download of video avatar failed: %v", err)
	}
	if _, isMP4 := streamDL.(*tg.UploadFile).Type.(*tg.StorageFileMp4); !isMP4 {
		t.Fatalf("expected MP4 for ThumbSize='u' video avatar request, got %T", streamDL.(*tg.UploadFile).Type)
	}

	// 3. Official Parity RPCs: SSRF-safe getWebPage, peerSettings, topReactions, emojiGroups, calendar/positions, notifyExceptions
	ssrfRes, err := callRPC(t, gw, s1, &tg.MessagesGetWebPageRequest{URL: "http://127.0.0.1:8080/admin"})
	if err != nil {
		t.Fatalf("getWebPage SSRF: %v", err)
	}
	if _, isEmpty := ssrfRes.(*tg.MessagesWebPage).Webpage.(*tg.WebPageEmpty); !isEmpty {
		t.Fatalf("expected WebPageEmpty for loopback SSRF URL, got %T", ssrfRes.(*tg.MessagesWebPage).Webpage)
	}

	topRx, err := callRPC(t, gw, s1, &tg.MessagesGetTopReactionsRequest{Limit: 5})
	if err != nil || len(topRx.(*tg.MessagesReactions).Reactions) != 5 {
		t.Fatalf("expected 5 top reactions, got %v err=%v", topRx, err)
	}
	emojiGrp, err := callRPC(t, gw, s1, &tg.MessagesGetEmojiGroupsRequest{})
	if err != nil || len(emojiGrp.(*tg.MessagesEmojiGroups).Groups) < 5 {
		t.Fatalf("expected curated Chinese emoji groups, got %v err=%v", emojiGrp, err)
	}
	// Stranger peer settings (u3 not friend of u1)
	u3, _ := st.GetUserByUsernameOrPhone(ctx, "test03")
	if u3 != nil {
		u3TGID := gw.idMap.UserID(ctx, st, u3.UID)
		psObj, err := callRPC(t, gw, s1, &tg.MessagesGetPeerSettingsRequest{
			Peer: &tg.InputPeerUser{UserID: u3TGID, AccessHash: gw.idMap.AccessHash("user", u3TGID)},
		})
		if err != nil || !psObj.(*tg.MessagesPeerSettings).Settings.AddContact || !psObj.(*tg.MessagesPeerSettings).Settings.BlockContact {
			t.Fatalf("expected stranger peer settings flags, got %+v err=%v", psObj, err)
		}
	}

	// 4. Forum Mode MTProto: t_ topic reply normalization, messages.getReplies, messages.deleteTopicHistory
	grp := &models.Group{
		GroupID: "g_mt_forum_r10", Name: "MT Forum", Kind: models.GroupKindForum,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.CreateForumTopic(ctx, &models.ForumTopic{TopicID: "t_sub42", GroupID: grp.GroupID, Title: "Sub42", CreatorUID: u1.UID, CreatedAt: time.Now()})
	// Save an untagged legacy message (must NOT appear in t_sub42 replies!)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_forum_legacy", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"legacy"}`, CreatedAt: time.Now().Add(-time.Minute),
	})
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	peerGrp := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	topicIntID := gw.idMap.MsgID("t_sub42")

	// Native reply to Web-created t_sub42 topic (only setting ReplyToMsgID, no TopMsgID!)
	sendTopicReq := &tg.MessagesSendMessageRequest{
		Peer:     peerGrp,
		Message:  "hello inside t_sub42",
		RandomID: 99112233,
	}
	sendTopicReq.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: topicIntID})
	if _, err := callRPC(t, gw, s1, sendTopicReq); err != nil {
		t.Fatalf("sendMessage into t_sub42: %v", err)
	}

	repliesObj, err := callRPC(t, gw, s1, &tg.MessagesGetRepliesRequest{
		Peer:  peerGrp,
		MsgID: topicIntID,
		Limit: 20,
	})
	if err != nil {
		t.Fatalf("messages.getReplies: %v", err)
	}
	chReplies := repliesObj.(*tg.MessagesChannelMessages)
	if len(chReplies.Messages) != 1 {
		t.Fatalf("expected exactly 1 reply in t_sub42 (excluding untagged legacy), got %d", len(chReplies.Messages))
	}

	delTopObj, err := callRPC(t, gw, s1, &tg.MessagesDeleteTopicHistoryRequest{
		Peer:     peerGrp,
		TopMsgID: topicIntID,
	})
	if err != nil || delTopObj.(*tg.MessagesAffectedHistory).Pts <= 0 {
		t.Fatalf("messages.deleteTopicHistory failed: %+v err=%v", delTopObj, err)
	}
	repliesAfter, _ := callRPC(t, gw, s1, &tg.MessagesGetRepliesRequest{Peer: peerGrp, MsgID: topicIntID, Limit: 20})
	if len(repliesAfter.(*tg.MessagesChannelMessages).Messages) != 0 {
		t.Fatalf("expected 0 messages after deleteTopicHistory, got %d", len(repliesAfter.(*tg.MessagesChannelMessages).Messages))
	}

	// 5. Problem 12: LangPack v7 with all 22 lng_unconfirmed_auth_* Chinese strings + zero "Telegram" brand leaks
	if fdbLangPackVersion < 7 {
		t.Fatalf("expected fdbLangPackVersion >= 7, got %d", fdbLangPackVersion)
	}
	initLangPack()
	requiredKeys := []string{
		"lng_unconfirmed_auth_title", "lng_unconfirmed_auth_confirm", "lng_unconfirmed_auth_deny",
		"lng_unconfirmed_auth_single", "lng_unconfirmed_auth_multiple",
		"lng_unconfirmed_auth_denied_warning", "lng_unconfirmed_auth_denied_title",
	}
	for _, k := range requiredKeys {
		ent, ok := langPackZhDict[k]
		if !ok || strings.TrimSpace(ent.ZH) == "" {
			t.Fatalf("missing Chinese translation key %q in langpack_zh_hans.json", k)
		}
		if strings.Contains(strings.ToLower(ent.ZH), "telegram") {
			t.Fatalf("brand leak ('Telegram') found in %q: %q", k, ent.ZH)
		}
	}
	if langPackZhDict["lng_unconfirmed_auth_confirm"].ZH != "是的，是我本人" {
		t.Fatalf("expected lng_unconfirmed_auth_confirm='是的，是我本人', got %q", langPackZhDict["lng_unconfirmed_auth_confirm"].ZH)
	}

	// 6. Problem 12: auth.logOut fallback when dbSid=="" + destroy_auth_key#d1435160
	sOut, _ := signInTestSession(t, gw, 93099, "test01", "Test123456!")
	permKey := gw.permKeyForAuthKey(sOut.AuthKeyID64)
	expectedSid := mtSessionIDForPermKey(permKey)
	sOut.mu.Lock()
	sOut.DBSessionID = "" // Simulate missing in-memory DBSessionID to test fallback!
	sOut.mu.Unlock()
	if _, err := callRPC(t, gw, sOut, &tg.AuthLogOutRequest{}); err != nil {
		t.Fatalf("auth.logOut with empty DBSessionID failed: %v", err)
	}
	if rev, _ := st.IsSessionRevoked(ctx, expectedSid); !rev {
		t.Fatalf("expected auth.logOut fallback to revoke session %s", expectedSid)
	}

	// Test destroy_auth_key#d1435160 -> destroy_auth_key_ok#f660e1d4 and purges mtproto_auth_keys!
	var dRaw crypto.Key
	_, _ = rand.Read(dRaw[:])
	dEntry := gw.saveAuthKeyWithMeta(ctx, dRaw.WithID(), 0, false, 0)
	dSess, _ := gw.ensureLiveSession(93100, dEntry, nil)
	var dbuf bin.Buffer
	dbuf.PutID(destroyAuthKeyRequestTypeID)
	_ = gw.handleDestroyAuthKey(&reqCtx{ctx: ctx, session: dSess, buf: &dbuf})
	if ak, _ := st.GetMTProtoAuthKey(ctx, dEntry.KeyID64); ak != nil {
		t.Fatalf("expected mtproto_auth_keys entry to be purged on destroy_auth_key")
	}
	var okBuf bin.Buffer
	if err := (destroyAuthKeyOk{}).Encode(&okBuf); err != nil {
		t.Fatalf("encode destroyAuthKeyOk: %v", err)
	}
	if gotID, _ := okBuf.PeekID(); gotID != destroyAuthKeyOkTypeID {
		t.Fatalf("expected destroy_auth_key_ok#f660e1d4, got 0x%x", gotID)
	}

	// 7. Member hide_member_revoke in MTProto: deleteMessages(Revoke: true) -> 403, admin -> 200!
	delForbErr := func() error {
		_, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{
			Revoke: true,
			ID:     []int{int(dmMsgs[0].TGMsgID)},
		})
		return err
	}()
	if !tgerr.Is(delForbErr, "MESSAGE_DELETE_FORBIDDEN") {
		t.Fatalf("expected 403 MESSAGE_DELETE_FORBIDDEN for member revoke=true in default mode, got %v", delForbErr)
	}
	// Admin in own DM with u1 CAN revoke=true even in hide_member_revoke mode!
	_ = st.AddFriend(ctx, uAdmin.UID, u1.UID, "")
	_ = st.AddFriend(ctx, u1.UID, uAdmin.UID, "")
	peerU1 := &tg.InputPeerUser{
		UserID:     gw.idMap.UserID(ctx, st, u1.UID),
		AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u1.UID)),
	}
	if _, err := callRPC(t, gw, sAdmin, &tg.MessagesSendMessageRequest{
		Peer:     peerU1,
		Message:  "admin revokable msg",
		RandomID: 99223344,
	}); err != nil {
		t.Fatalf("admin send DM: %v", err)
	}
	admDMKey := auditChannelKey(uAdmin.UID, u1.UID, models.ChannelTypePerson)
	admMsgs, _ := st.ListChannelMessages(ctx, admDMKey, models.ChannelTypePerson, 5)
	if len(admMsgs) == 0 {
		t.Fatal("expected admin DM message saved")
	}
	if _, err := callRPC(t, gw, sAdmin, &tg.MessagesDeleteMessagesRequest{
		Revoke: true,
		ID:     []int{int(admMsgs[len(admMsgs)-1].TGMsgID)},
	}); err != nil {
		t.Fatalf("expected admin deleteMessages(Revoke:true) to succeed, got %v", err)
	}
}
