package mtproto

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestRound15AutoupdatePrefixAndIDMapperDirectLookup(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, _ := signInTestSession(t, gw, 95101, "test01", "Test123456!")

	// 1. help.getConfig: default / http:// DownloadsCDNBaseURL / http:// PublicAPIURL MUST fall back to https://cdn.aiwl2027.com/downloads/tdesktop
	gw.cfg.DownloadsCDNBaseURL = ""
	gw.cfg.PublicAPIURL = "http://127.0.0.1:8080"
	cfgObj, err := callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("help.getConfig default: %v", err)
	}
	if got := cfgObj.(*tg.Config).AutoupdateURLPrefix; got != "https://cdn.aiwl2027.com/downloads/tdesktop" {
		t.Fatalf("expected default AutoupdateURLPrefix https://cdn.aiwl2027.com/downloads/tdesktop, got %q", got)
	}

	// Non-HTTPS DownloadsCDNBaseURL MUST be rejected and fall back to https://cdn.aiwl2027.com/downloads/tdesktop
	gw.cfg.DownloadsCDNBaseURL = "http://insecure.example.com/downloads/tdesktop"
	cfgObj, _ = callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if got := cfgObj.(*tg.Config).AutoupdateURLPrefix; got != "https://cdn.aiwl2027.com/downloads/tdesktop" {
		t.Fatalf("http:// DownloadsCDNBaseURL must fall back to https://cdn.aiwl2027.com/downloads/tdesktop, got %q", got)
	}

	// Valid HTTPS DownloadsCDNBaseURL is respected
	gw.cfg.DownloadsCDNBaseURL = "https://cdn.aiwl2027.com"
	cfgObj, _ = callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if got := cfgObj.(*tg.Config).AutoupdateURLPrefix; got != "https://cdn.aiwl2027.com/downloads/tdesktop" {
		t.Fatalf("expected https DownloadsCDNBaseURL + /downloads/tdesktop, got %q", got)
	}

	// 2. IDMapper P1-6: direct GetUserByID(tgID-100000) lookup on cold cache + negative cache
	freshUser := &models.User{UID: "u_r15_idmap_direct", Username: "r15_idmap_u1", Nickname: "ColdUser", Role: models.RoleMember, Status: "active"}
	if err := st.CreateUser(ctx, freshUser); err != nil {
		t.Fatalf("create user: %v", err)
	}
	coldMap := NewIDMapper("r15-secret")
	wantTGID := 100000 + freshUser.ID
	if gotUID := coldMap.ResolveUserUID(ctx, st, wantTGID); gotUID != freshUser.UID {
		t.Fatalf("P1-6 REGRESSION: cold IDMapper failed direct GetUserByID(%d), got %q want %q", freshUser.ID, gotUID, freshUser.UID)
	}
	// Missing user ID hits negative cache and returns ""
	if gotUID := coldMap.ResolveUserUID(ctx, st, 199999); gotUID != "" {
		t.Fatalf("expected empty UID for missing user 199999, got %q", gotUID)
	}
	if _, negHit := coldMap.userMissCache[199999]; !negHit {
		t.Fatal("expected missing user TGID 199999 to be recorded in negative cache")
	}
}

func newSignedInSessionForUID(t *testing.T, gw *Gateway, sessionID int64, uid string) *liveSession {
	t.Helper()
	sess := &liveSession{
		AuthKeyID64: sessionID,
		SessionID:   sessionID,
		UserUID:     uid,
	}
	gw.bindSessionUser(context.Background(), sess, uid)
	return sess
}

func TestRound15SearchSecurityAccessHashAndPrivacy(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	alice := &models.User{UID: "u_r15_mt_alice", Username: "mt_alice_15", Nickname: "AliceMT", Phone: "+8613800151001", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_r15_mt_bob", Username: "mt_bob_15", Nickname: "BobMT", Phone: "+8613800151002", Role: models.RoleMember, Status: "active"}
	frozen := &models.User{UID: "u_r15_mt_frz", Username: "mt_frz_15", Nickname: "FrozenMT", Phone: "+8613800151003", Role: models.RoleMember, Status: "frozen"}
	for _, u := range []*models.User{alice, bob, frozen} {
		_ = st.CreateUser(ctx, u)
	}
	sAlice := newSignedInSessionForUID(t, gw, 95201, alice.UID)
	sBob := newSignedInSessionForUID(t, gw, 95202, bob.UID)

	bobTGID := gw.idMap.UserID(ctx, st, bob.UID)
	bobHash := gw.idMap.AccessHash("user", bobTGID)

	// P0-1: ContactsResolveUsername NEVER matches phone, rejects invalid format, blocks frozen & blocked, preserves @gif
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "+8613800151002"}); !tgerr.Is(err, "USERNAME_INVALID") {
		t.Fatalf("P0-1 REGRESSION: phone in ResolveUsername expected USERNAME_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "13800151002"}); !tgerr.Is(err, "USERNAME_INVALID") {
		t.Fatalf("P0-1 REGRESSION: digits in ResolveUsername expected USERNAME_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "mt_frz_15"}); !tgerr.Is(err, "USERNAME_NOT_OCCUPIED") {
		t.Fatalf("frozen user in ResolveUsername expected USERNAME_NOT_OCCUPIED, got %v", err)
	}
	if res, err := callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "＠ｍｔ＿ｂｏｂ＿１５"}); err != nil || len(res.(*tg.ContactsResolvedPeer).Users) != 1 {
		t.Fatalf("fullwidth normalized ResolveUsername failed: res=%+v err=%v", res, err)
	}
	if res, err := callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "gif"}); err != nil || len(res.(*tg.ContactsResolvedPeer).Users) != 1 {
		t.Fatalf("@gif bot must remain resolvable: res=%+v err=%v", res, err)
	}

	// P0-4: AccessHash enforced on UsersGetUsers, UsersGetFullUser, PhotosGetUserPhotos, ContactsAddContact, ContactsBlock
	getUsersRes, err := callRPC(t, gw, sAlice, &tg.UsersGetUsersRequest{
		ID: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: 0}},
	})
	if err != nil {
		t.Fatalf("UsersGetUsers(hash=0): %v", err)
	}
	if _, isEmpty := getUsersRes.(*tg.UserClassVector).Elems[0].(*tg.UserEmpty); !isEmpty {
		t.Fatalf("P0-4 REGRESSION: stranger UsersGetUsers with hash=0 must return UserEmpty, got %T", getUsersRes.(*tg.UserClassVector).Elems[0])
	}
	if _, err := callRPC(t, gw, sAlice, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: bobTGID, AccessHash: 0}}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0-4 REGRESSION: UsersGetFullUser with hash=0 must return USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.PhotosGetUserPhotosRequest{UserID: &tg.InputUser{UserID: bobTGID, AccessHash: 12345}}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0-4 REGRESSION: PhotosGetUserPhotos with wrong hash must return USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsAddContactRequest{ID: &tg.InputUser{UserID: bobTGID, AccessHash: 0}, FirstName: "Bob"}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0-4 REGRESSION: ContactsAddContact with hash=0 for stranger must return USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsBlockRequest{ID: &tg.InputPeerUser{UserID: bobTGID, AccessHash: 0}}); !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Fatalf("P0-4 REGRESSION: ContactsBlock with hash=0 for stranger must return PEER_ID_INVALID, got %v", err)
	}
	// Fake InputUserFromMessage (non-existent MsgID) must be rejected
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsAddContactRequest{
		ID:        &tg.InputUserFromMessage{Peer: &tg.InputPeerUser{UserID: bobTGID, AccessHash: bobHash}, MsgID: 999999, UserID: bobTGID},
		FirstName: "Bob",
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0-4 REGRESSION: fake InputUserFromMessage expected USER_ID_INVALID, got %v", err)
	}

	// P0-5: Bob sets phoneNumber=contacts & addedByPhone=contacts -> Alice adding Bob one-way MUST NOT reveal Bob's phone!
	_ = st.SetUserPrivacyRule(ctx, bob.UID, models.PrivacyKeyPhoneNumber, models.PrivacyRule{Visibility: "contacts"})
	_ = st.SetUserPrivacyRule(ctx, bob.UID, "addedByPhone", models.PrivacyRule{Visibility: "contacts"})
	gw.invalidateUserPrivacyCache(bob.UID)

	if _, err := callRPC(t, gw, sAlice, &tg.ContactsAddContactRequest{
		ID:        &tg.InputUser{UserID: bobTGID, AccessHash: bobHash},
		FirstName: "BobOneWay",
	}); err != nil {
		t.Fatalf("Alice one-way AddContact(Bob) failed: %v", err)
	}
	// Alice has Bob, Bob does NOT have Alice
	if !st.HasContact(ctx, alice.UID, bob.UID) || st.HasContact(ctx, bob.UID, alice.UID) {
		t.Fatal("expected strict one-way contact alice->bob")
	}
	fullBobRes, err := callRPC(t, gw, sAlice, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: bobTGID, AccessHash: bobHash}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(bob): %v", err)
	}
	bobUserObj := fullBobRes.(*tg.UsersUserFull).Users[0].(*tg.User)
	if bobUserObj.Phone != "" {
		t.Fatalf("P0-5 REGRESSION: one-way contact Alice saw Bob's contacts-only phone %q!", bobUserObj.Phone)
	}
	if !bobUserObj.Contact || bobUserObj.MutualContact {
		t.Fatalf("expected Contact=true MutualContact=false, got Contact=%v MutualContact=%v", bobUserObj.Contact, bobUserObj.MutualContact)
	}
	// ContactsResolvePhone still blocked for Alice because Bob hasn't added Alice
	if _, err := callRPC(t, gw, sAlice, &tg.ContactsResolvePhoneRequest{Phone: "13800151002"}); !tgerr.Is(err, "PHONE_NOT_OCCUPIED") {
		t.Fatalf("P0-5 REGRESSION: ResolvePhone must reject one-way non-mutual viewer, got %v", err)
	}
	// ContactsSearch with exact FdbID STILL finds Bob even though phone discovery is contacts-only!
	if err := st.DeleteContact(ctx, alice.UID, bob.UID); err != nil {
		t.Fatalf("delete alice->bob: %v", err)
	}
	searchRes, err := callRPC(t, gw, sAlice, &tg.ContactsSearchRequest{Q: strconv.FormatInt(100000+bob.ID, 10), Limit: 10})
	if err != nil {
		t.Fatalf("ContactsSearch(FdbID): %v", err)
	}
	if len(searchRes.(*tg.ContactsFound).Results) != 1 {
		t.Fatalf("expected FdbID search to find Bob even with hidden phone, got %+v", searchRes.(*tg.ContactsFound).Results)
	}
	// Single-char fuzzy search for non-admin returns empty global results
	singleRes, _ := callRPC(t, gw, sAlice, &tg.ContactsSearchRequest{Q: "b", Limit: 10})
	if len(singleRes.(*tg.ContactsFound).Results) != 0 {
		t.Fatalf("P1-1 REGRESSION: single-char global search returned %d results", len(singleRes.(*tg.ContactsFound).Results))
	}

	// P1-4 + P1-5: ContactsImportContacts ignores FirstName username & returns >500 overflow in RetryContacts
	_ = st.SetUserPrivacyRule(ctx, bob.UID, "addedByPhone", models.PrivacyRule{Visibility: "everybody"})
	gw.invalidateUserPrivacyCache(bob.UID)
	impFnRes, err := callRPC(t, gw, sAlice, &tg.ContactsImportContactsRequest{
		Contacts: []tg.InputPhoneContact{{ClientID: 1, Phone: "", FirstName: "mt_bob_15"}},
	})
	if err != nil {
		t.Fatalf("ContactsImportContacts(FirstName): %v", err)
	}
	if len(impFnRes.(*tg.ContactsImportedContacts).Imported) != 0 {
		t.Fatalf("P1-4 REGRESSION: ContactsImportContacts matched FirstName as username!")
	}
	bulk := make([]tg.InputPhoneContact, 505)
	for i := range bulk {
		bulk[i] = tg.InputPhoneContact{ClientID: int64(i + 1), Phone: ""}
	}
	bulkRes, err := callRPC(t, gw, sAlice, &tg.ContactsImportContactsRequest{Contacts: bulk})
	if err != nil {
		t.Fatalf("ContactsImportContacts(505): %v", err)
	}
	if len(bulkRes.(*tg.ContactsImportedContacts).RetryContacts) != 5 {
		t.Fatalf("P1-5 REGRESSION: expected 5 RetryContacts for 505 inputs, got %d", len(bulkRes.(*tg.ContactsImportedContacts).RetryContacts))
	}

	// P2-2: Blocked user hides Photo & Status
	_ = st.BlockUser(ctx, bob.UID, alice.UID)
	_, err = callRPC(t, gw, sAlice, &tg.ContactsResolveUsernameRequest{Username: "mt_bob_15"})
	if !tgerr.Is(err, "USER_IS_BLOCKED") {
		t.Fatalf("blocked ResolveUsername expected USER_IS_BLOCKED, got %v", err)
	}
	mappedBlocked := gw.mapUser(ctx, bob, alice.UID, false)
	if _, isEmpty := mappedBlocked.Status.(*tg.UserStatusEmpty); !isEmpty || mappedBlocked.Photo != nil {
		t.Fatalf("P2-2 REGRESSION: blocked user leaked status=%T photo=%T", mappedBlocked.Status, mappedBlocked.Photo)
	}
	_ = st.UnblockUser(ctx, bob.UID, alice.UID)
	_ = sBob
}

func TestRound15OneWayContactSyncAcceptHideBarAndBlockPush(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	alice := &models.User{UID: "u_r15_sync_a", Username: "sync_alice_15", Nickname: "SyncAlice", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_r15_sync_b", Username: "sync_bob_15", Nickname: "SyncBob", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, alice)
	_ = st.CreateUser(ctx, bob)

	sAlice1 := newSignedInSessionForUID(t, gw, 95301, alice.UID)
	_, akAlice2, mcAlice2, closeA2 := attachLivePushPipe(t, gw, alice.UID, 95302)
	defer closeA2()
	_, akBob, mcBob, closeBob := attachLivePushPipe(t, gw, bob.UID, 95303)
	defer closeBob()

	bobTGID := gw.idMap.UserID(ctx, st, bob.UID)
	bobHash := gw.idMap.AccessHash("user", bobTGID)
	aliceTGID := gw.idMap.UserID(ctx, st, alice.UID)
	aliceHash := gw.idMap.AccessHash("user", aliceTGID)

	// UsersGetFullUser before adding Bob -> PeerSettings.AddContact == true
	fullBefore, err := callRPC(t, gw, sAlice1, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: bobTGID, AccessHash: bobHash}})
	if err != nil {
		t.Fatalf("UsersGetFullUser before add: %v", err)
	}
	if !fullBefore.(*tg.UsersUserFull).FullUser.Settings.AddContact {
		t.Fatal("expected UsersGetFullUser.Settings.AddContact=true for non-contact")
	}

	// HidePeerSettingsBar returns BoolTrue
	if hideRes, err := callRPC(t, gw, sAlice1, &tg.MessagesHidePeerSettingsBarRequest{
		Peer: &tg.InputPeerUser{UserID: bobTGID, AccessHash: bobHash},
	}); err != nil {
		t.Fatalf("HidePeerSettingsBar: %v", err)
	} else if _, ok := hideRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from HidePeerSettingsBar, got %T", hideRes)
	}

	// Alice1 calls ContactsAddContact(Bob) -> returns UpdatePeerSettings(AddContact=false),
	// pushes UpdateUser + UpdatePeerSettings + UpdateContactsReset to Alice2,
	// pushes UpdateUser(Alice with Contact=false, MutualContact=false) to Bob!
	addRes, err := callRPC(t, gw, sAlice1, &tg.ContactsAddContactRequest{
		ID:        &tg.InputUser{UserID: bobTGID, AccessHash: bobHash},
		FirstName: "BobRemark",
	})
	if err != nil {
		t.Fatalf("ContactsAddContact: %v", err)
	}
	hasPSClear := false
	for _, u := range addRes.(*tg.Updates).Updates {
		if ups, ok := u.(*tg.UpdatePeerSettings); ok && !ups.Settings.AddContact {
			hasPSClear = true
		}
	}
	if !hasPSClear {
		t.Fatal("ContactsAddContact response missing UpdatePeerSettings with AddContact=false")
	}

	// Read pushed frame on Alice's second device
	bufA2 := readPushedTL(t, gw, akAlice2, mcAlice2, 2*time.Second)
	var upA2 tg.Updates
	if err := upA2.Decode(bufA2); err != nil {
		t.Fatalf("decode Alice2 push: %v", err)
	}
	var gotUserUpd, gotPSUpd, gotReset bool
	for _, u := range upA2.Updates {
		switch v := u.(type) {
		case *tg.UpdateUser:
			if v.UserID == bobTGID {
				gotUserUpd = true
			}
		case *tg.UpdatePeerSettings:
			if !v.Settings.AddContact {
				gotPSUpd = true
			}
		case *tg.UpdateContactsReset:
			gotReset = true
		}
	}
	if !gotUserUpd || !gotPSUpd || !gotReset {
		t.Fatalf("Alice2 contact sync incomplete: user=%v peerSettings=%v reset=%v", gotUserUpd, gotPSUpd, gotReset)
	}

	// Read pushed frame on Bob -> Alice MUST have Contact=false, MutualContact=false (NOT forced true!)
	bufBob := readPushedTL(t, gw, akBob, mcBob, 2*time.Second)
	var upBob tg.Updates
	if err := upBob.Decode(bufBob); err != nil {
		t.Fatalf("decode Bob push: %v", err)
	}
	if len(upBob.Users) != 1 {
		t.Fatalf("expected 1 user in Bob push, got %d", len(upBob.Users))
	}
	aliceForBob := upBob.Users[0].(*tg.User)
	if aliceForBob.Contact || aliceForBob.MutualContact {
		t.Fatalf("ONE-WAY PUSH REGRESSION: Bob got Alice with Contact=%v MutualContact=%v (want both false)", aliceForBob.Contact, aliceForBob.MutualContact)
	}

	// Bob accepts contact via ContactsAcceptContact -> now mutual!
	sBob := newSignedInSessionForUID(t, gw, 95304, bob.UID)
	accRes, err := callRPC(t, gw, sBob, &tg.ContactsAcceptContactRequest{
		ID: &tg.InputUser{UserID: aliceTGID, AccessHash: aliceHash},
	})
	if err != nil {
		t.Fatalf("ContactsAcceptContact: %v", err)
	}
	if !accRes.(*tg.Updates).Users[0].(*tg.User).MutualContact {
		t.Fatal("expected MutualContact=true after ContactsAcceptContact")
	}
	// Drain Alice2 & Bob2 pushes from AcceptContact
	_ = readPushedTL(t, gw, akAlice2, mcAlice2, 2*time.Second)
	_ = readPushedTL(t, gw, akBob, mcBob, 2*time.Second)

	// Alice1 calls ContactsDeleteContacts(Bob) -> returns non-empty Updates with AddContact=true & keeps Bob's contact to Alice
	delRes, err := callRPC(t, gw, sAlice1, &tg.ContactsDeleteContactsRequest{
		ID: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: bobHash}},
	})
	if err != nil {
		t.Fatalf("ContactsDeleteContacts: %v", err)
	}
	delUpd := delRes.(*tg.Updates)
	if len(delUpd.Users) != 1 || len(delUpd.Updates) < 2 {
		t.Fatalf("ContactsDeleteContacts must return non-empty Updates & Users, got users=%d updates=%d", len(delUpd.Users), len(delUpd.Updates))
	}
	if !st.HasContact(ctx, bob.UID, alice.UID) {
		t.Fatal("ContactsDeleteContacts must preserve peer's reverse contact")
	}
	_ = readPushedTL(t, gw, akAlice2, mcAlice2, 2*time.Second)
	_ = readPushedTL(t, gw, akBob, mcBob, 2*time.Second)

	// Alice1 calls ContactsBlock(Bob) -> Alice2 receives UpdatePeerBlocked{Blocked:true}
	if _, err := callRPC(t, gw, sAlice1, &tg.ContactsBlockRequest{
		ID: &tg.InputPeerUser{UserID: bobTGID, AccessHash: bobHash},
	}); err != nil {
		t.Fatalf("ContactsBlock: %v", err)
	}
	blkBuf := readPushedTL(t, gw, akAlice2, mcAlice2, 2*time.Second)
	var blkShort tg.UpdateShort
	if err := blkShort.Decode(blkBuf); err != nil {
		t.Fatalf("decode UpdatePeerBlocked: %v", err)
	}
	if pb, ok := blkShort.Update.(*tg.UpdatePeerBlocked); !ok || !pb.Blocked {
		t.Fatalf("expected UpdatePeerBlocked(Blocked=true), got %#v", blkShort.Update)
	}
}

func TestRound15WaveformReplyMediaThumbTypingAndEdit(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	gw.cfg.JWTSecret = "r15-media-secret"

	s1, u1 := signInTestSession(t, gw, 95401, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 95402, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// 1. Voice waveform 5-bit packing from Web []any numeric array
	wf := packWaveform5BitFromAny([]any{float64(0), float64(15), float64(31), float64(16), float64(8), float64(4), float64(2), float64(1)})
	if len(wf) != 5 { // 8 * 5 bits = 40 bits = 5 bytes
		t.Fatalf("expected 5 packed waveform bytes for 8 samples, got %d", len(wf))
	}
	voicePayload, _ := json.Marshal(map[string]any{
		"type":        models.MsgTypeVoice,
		"file_id":     "fid_r15_voice",
		"duration_ms": 3000,
		"waveform":    []any{float64(5), float64(20), float64(31), float64(10)},
	})
	voiceAudit := &models.AuditMessage{
		MessageID:   "m_r15_voice_1",
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: string(voicePayload),
		CreatedAt:   time.Now(),
	}
	tgVoiceMsg, _, _ := gw.mapAuditMessage(ctx, voiceAudit, u2.UID)
	docMedia := tgVoiceMsg.Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
	foundWave := false
	for _, attr := range docMedia.Attributes {
		if aa, ok := attr.(*tg.DocumentAttributeAudio); ok && aa.Voice && len(aa.Waveform) > 0 {
			foundWave = true
		}
	}
	if !foundWave {
		t.Fatal("expected Web []any voice waveform packed into DocumentAttributeAudio.Waveform")
	}

	// 2. buildPhotoForDC MUST NOT fabricate 24576/131072 or emit CDN file_reference when real derivative sizes are 0
	evictedNoSizes := &models.MediaFile{
		FileID:           "fid_r15_no_sizes",
		UploaderUID:      u1.UID,
		Kind:             "image",
		MimeType:         "image/jpeg",
		StorageKey:       "missing_r15_orig.jpg",
		ThumbKey:         "missing_r15_m.jpg",
		PreviewKey:       "missing_r15_x.jpg",
		SizeBytes:        500000,
		ThumbSizeBytes:   0,
		PreviewSizeBytes: 0,
		Width:            2000,
		Height:           1500,
		OSSSynced:        true,
	}
	_ = st.SaveMediaFile(ctx, evictedNoSizes)
	phID := gw.idMap.FileID(evictedNoSizes.FileID)
	ph := gw.buildPhotoForDC(phID, time.Now(), 2000, 1500, 500000, 2)
	if strings.HasPrefix(string(ph.FileReference), "fdb1|") {
		t.Fatalf("expected non-CDN fallback FileReference when ThumbSizeBytes/PreviewSizeBytes==0, got %q", string(ph.FileReference))
	}
	for _, szc := range ph.Sizes {
		if ps, ok := szc.(*tg.PhotoSize); ok {
			if ps.Size == 24576 || ps.Size == 131072 {
				t.Fatalf("REGRESSION: buildPhotoForDC fabricated fake CDN size %d on PhotoSize %q", ps.Size, ps.Type)
			}
		}
	}

	// 3. Cross-channel reply blocked (P2-9) + same-channel reply persists reply_to_tg_msg_id (P1)
	sentRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: "msg in dm", RandomID: 954101,
	})
	if err != nil {
		t.Fatalf("send DM: %v", err)
	}
	var dmTGID int
	for _, u := range sentRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			dmTGID = nm.Message.(*tg.Message).ID
		}
	}
	// Same-channel reply
	repRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "same channel reply",
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: dmTGID},
		RandomID: 954102,
	})
	if err != nil {
		t.Fatalf("same-channel reply: %v", err)
	}
	var repTGID int
	for _, u := range repRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			repTGID = nm.Message.(*tg.Message).ID
		}
	}
	repAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(repTGID))
	var repP map[string]any
	_ = json.Unmarshal([]byte(repAudit.PayloadJSON), &repP)
	if int(asFloat(repP["reply_to_tg_msg_id"])) != dmTGID {
		t.Fatalf("expected reply_to_tg_msg_id=%d persisted, got %+v", dmTGID, repP)
	}
	// Cross-channel reply (referencing u1<->u2 DM inside u1 Saved Messages) must strip reply_to_msg_id
	crossRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerSelf{},
		Message:  "cross channel reply",
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: dmTGID},
		RandomID: 954103,
	})
	if err != nil {
		t.Fatalf("cross-channel send: %v", err)
	}
	var crossTGID int
	for _, u := range crossRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			crossTGID = nm.Message.(*tg.Message).ID
		}
	}
	crossAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(crossTGID))
	var crossP map[string]any
	_ = json.Unmarshal([]byte(crossAudit.PayloadJSON), &crossP)
	if _, leaked := crossP["reply_to_msg_id"]; leaked {
		t.Fatalf("P2-9 REGRESSION: cross-channel reply_to_msg_id leaked into Saved Messages: %+v", crossP)
	}

	// 4. MessagesEditMessage rejects non-poll media with MEDIA_EDIT_INVALID & handles back-to-back text edits cleanly
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditMessageRequest{
		Peer:  peerU2,
		ID:    dmTGID,
		Media: &tg.InputMediaEmpty{},
		Flags: 1 << 14,
	}); !tgerr.Is(err, "MEDIA_EDIT_INVALID") {
		t.Fatalf("expected MEDIA_EDIT_INVALID on non-poll media edit, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditMessageRequest{
		Peer: peerU2, ID: dmTGID, Message: "edit v1", Flags: 1 << 11,
	}); err != nil {
		t.Fatalf("edit v1: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditMessageRequest{
		Peer: peerU2, ID: dmTGID, Message: "edit v2", Flags: 1 << 11,
	}); err != nil {
		t.Fatalf("edit v2: %v", err)
	}

	// 5. MessagesSetTyping preserves rich action types (recordAudio, uploadPhoto, etc.) across bridge
	var gotTypingAction string
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "typing.update" {
			var tp struct {
				Action string `json:"action"`
			}
			_ = json.Unmarshal(evt.Payload, &tp)
			gotTypingAction = tp.Action
		}
	})
	if _, err := callRPC(t, gw, s1, &tg.MessagesSetTypingRequest{
		Peer:   peerU2,
		Action: &tg.SendMessageRecordAudioAction{},
	}); err != nil {
		t.Fatalf("MessagesSetTyping(recordAudio): %v", err)
	}
	if gotTypingAction != "recordAudio" {
		t.Fatalf("expected typing action 'recordAudio', got %q", gotTypingAction)
	}
	if _, ok := decodeTypingActionClass("uploadPhoto").(*tg.SendMessageUploadPhotoAction); !ok {
		t.Fatal("decodeTypingActionClass(uploadPhoto) did not return SendMessageUploadPhotoAction")
	}
	_ = s2
}

func TestRound15Wave1ASecuritySideDoorsAndGroupCallHash(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowCreateGroup = true
	settings.Features.AllowVoiceCall = true
	settings.Features.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	settings.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	settings.Features.AllowStrangerDM = true
	_ = st.UpdateSettings(ctx, settings)

	alice := &models.User{UID: "u_r15w1a_alice", Username: "r15w1a_alice", Nickname: "AliceW1A", Phone: "+8613800152001", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_r15w1a_bob", Username: "r15w1a_bob", Nickname: "BobW1A", Phone: "+8613800152002", Role: models.RoleMember, Status: "active"}
	carol := &models.User{UID: "u_r15w1a_carol", Username: "r15w1a_carol", Nickname: "CarolW1A", Phone: "+8613800152003", Role: models.RoleMember, Status: "active"}
	for _, u := range []*models.User{alice, bob, carol} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("create user %s: %v", u.UID, err)
		}
	}
	sAlice := newSignedInSessionForUID(t, gw, 95501, alice.UID)

	bobTGID := gw.idMap.UserID(ctx, st, bob.UID)
	bobHash := gw.idMap.AccessHash("user", bobTGID)
	carolTGID := gw.idMap.UserID(ctx, st, carol.UID)
	carolHash := gw.idMap.AccessHash("user", carolTGID)

	// 1. P0: messages.getPeerDialogs rejects/skips stranger AccessHash=0, wrong hash, fake/nested InputPeerUserFromMessage, and >100 peers.
	pdZeroRes, err := callRPC(t, gw, sAlice, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: &tg.InputPeerUser{UserID: bobTGID, AccessHash: 0}},
			&tg.InputDialogPeer{Peer: &tg.InputPeerUser{UserID: bobTGID, AccessHash: 12345}},
			&tg.InputDialogPeer{Peer: &tg.InputPeerUserFromMessage{Peer: &tg.InputPeerSelf{}, MsgID: 999999, UserID: bobTGID}},
			&tg.InputDialogPeer{Peer: &tg.InputPeerUserFromMessage{Peer: &tg.InputPeerUserFromMessage{Peer: &tg.InputPeerSelf{}, MsgID: 1, UserID: bobTGID}, MsgID: 1, UserID: bobTGID}},
		},
	})
	if err != nil {
		t.Fatalf("getPeerDialogs(stranger hash=0) unexpected error: %v", err)
	}
	pdZero := pdZeroRes.(*tg.MessagesPeerDialogs)
	if len(pdZero.Dialogs) != 0 {
		t.Fatalf("P0 REGRESSION: getPeerDialogs returned %d dialogs for stranger with hash=0/invalid", len(pdZero.Dialogs))
	}
	for _, uc := range pdZero.Users {
		if u, ok := uc.(*tg.User); ok && u.ID == bobTGID {
			t.Fatalf("P0 REGRESSION: getPeerDialogs leaked stranger tg.User (id=%d, access_hash=%d)!", u.ID, u.AccessHash)
		}
	}

	// Over 100 peers in messages.getPeerDialogs -> 400 PEERS_TOO_MANY
	tooMany := make([]tg.InputDialogPeerClass, 101)
	for i := range tooMany {
		tooMany[i] = &tg.InputDialogPeer{Peer: &tg.InputPeerSelf{}}
	}
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesGetPeerDialogsRequest{Peers: tooMany}); !tgerr.Is(err, "PEERS_TOO_MANY") {
		t.Fatalf("P0 REGRESSION: getPeerDialogs(101 peers) expected PEERS_TOO_MANY, got %v", err)
	}

	// resolveInputPeer rejects stranger hash=0 via messages.getHistory as well
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: bobTGID, AccessHash: 0},
		Limit: 10,
	}); !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Fatalf("P0 REGRESSION: messages.getHistory(stranger hash=0) expected PEER_ID_INVALID, got %v", err)
	}

	// Legacy conversation history exemption: once Alice and Carol have DM history (even without contact),
	// getPeerDialogs(AccessHash=0) succeeds while wrong non-zero hash is still rejected.
	if err := st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r15w1a_legacy_dm",
		ChannelID:   auditChannelKey(alice.UID, carol.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     carol.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"legacy hello"}`,
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("save legacy DM: %v", err)
	}
	pdHistRes, err := callRPC(t, gw, sAlice, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: &tg.InputPeerUser{UserID: carolTGID, AccessHash: 0}},
		},
	})
	if err != nil {
		t.Fatalf("getPeerDialogs(legacy history hash=0): %v", err)
	}
	if len(pdHistRes.(*tg.MessagesPeerDialogs).Dialogs) != 1 {
		t.Fatalf("expected 1 dialog for legacy DM with HasConversationHistory, got %d", len(pdHistRes.(*tg.MessagesPeerDialogs).Dialogs))
	}
	pdWrongHashRes, err := callRPC(t, gw, sAlice, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: &tg.InputPeerUser{UserID: carolTGID, AccessHash: 54321}},
		},
	})
	if err != nil {
		t.Fatalf("getPeerDialogs(wrong non-zero hash): %v", err)
	}
	if len(pdWrongHashRes.(*tg.MessagesPeerDialogs).Dialogs) != 0 {
		t.Fatalf("wrong non-zero hash must still be rejected even with conversation history")
	}

	// 2. P0: photos.uploadContactProfilePhoto rejects stranger AccessHash=0 and wrong hash with USER_ID_INVALID
	if _, err := callRPC(t, gw, sAlice, &tg.PhotosUploadContactProfilePhotoRequest{
		UserID: &tg.InputUser{UserID: bobTGID, AccessHash: 0},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0 REGRESSION: uploadContactProfilePhoto(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.PhotosUploadContactProfilePhotoRequest{
		UserID: &tg.InputUser{UserID: bobTGID, AccessHash: 12345},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P0 REGRESSION: uploadContactProfilePhoto(wrong hash) expected USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.PhotosUploadContactProfilePhotoRequest{
		UserID: &tg.InputUser{UserID: bobTGID, AccessHash: bobHash},
	}); err != nil {
		t.Fatalf("uploadContactProfilePhoto(valid hash) failed: %v", err)
	}

	// 3. P1: messages.createChat enforces checkUserAccessHash and IsBlocked
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesCreateChatRequest{
		Title: "StrangerHashZeroGrp",
		Users: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: 0}},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P1 REGRESSION: messages.createChat(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}
	_ = st.BlockUser(ctx, bob.UID, alice.UID)
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesCreateChatRequest{
		Title: "BlockedOnlyGrp",
		Users: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: bobHash}},
	}); !tgerr.Is(err, "USER_IS_BLOCKED") {
		t.Fatalf("P1 REGRESSION: messages.createChat(blocked target) expected USER_IS_BLOCKED, got %v", err)
	}
	// Mixed [blocked bob, non-blocked carol]: creates group with carol, skips blocked bob
	createMixedRes, err := callRPC(t, gw, sAlice, &tg.MessagesCreateChatRequest{
		Title: "MixedInviteGrp",
		Users: []tg.InputUserClass{
			&tg.InputUser{UserID: bobTGID, AccessHash: bobHash},
			&tg.InputUser{UserID: carolTGID, AccessHash: carolHash},
		},
	})
	if err != nil {
		t.Fatalf("messages.createChat(mixed blocked+valid): %v", err)
	}
	createdCh := createMixedRes.(*tg.MessagesInvitedUsers).Updates.(*tg.Updates).Chats[0].(*tg.Channel)
	createdGID := gw.idMap.ResolveGroupID(ctx, st, createdCh.ID)
	if st.IsGroupMember(ctx, createdGID, bob.UID) {
		t.Fatal("P1 REGRESSION: blocked user bob was added to created group!")
	}
	if !st.IsGroupMember(ctx, createdGID, carol.UID) {
		t.Fatal("expected non-blocked carol to be added to created group")
	}

	// 4. P1: channels.inviteToChannel enforces checkUserAccessHash and IsBlocked
	inCh := &tg.InputChannel{ChannelID: createdCh.ID, AccessHash: createdCh.AccessHash}
	if _, err := callRPC(t, gw, sAlice, &tg.ChannelsInviteToChannelRequest{
		Channel: inCh,
		Users:   []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: 0}},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P1 REGRESSION: inviteToChannel(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.ChannelsInviteToChannelRequest{
		Channel: inCh,
		Users:   []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: bobHash}},
	}); !tgerr.Is(err, "USER_IS_BLOCKED") {
		t.Fatalf("P1 REGRESSION: inviteToChannel(blocked target) expected USER_IS_BLOCKED, got %v", err)
	}
	if st.IsGroupMember(ctx, createdGID, bob.UID) {
		t.Fatal("P1 REGRESSION: blocked bob became group member via inviteToChannel!")
	}
	_ = st.UnblockUser(ctx, bob.UID, alice.UID)
	if _, err := callRPC(t, gw, sAlice, &tg.ChannelsInviteToChannelRequest{
		Channel: inCh,
		Users:   []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: bobHash}},
	}); err != nil {
		t.Fatalf("inviteToChannel(unblocked valid hash): %v", err)
	}
	if !st.IsGroupMember(ctx, createdGID, bob.UID) {
		t.Fatal("expected unblocked bob with valid hash to join group")
	}

	// 5. P1: resolveCallTargetUID & phone.requestCall enforce checkUserAccessHash
	if got := gw.resolveCallTargetUID(ctx, alice, &tg.InputUser{UserID: bobTGID, AccessHash: 0}); got != "" {
		t.Fatalf("P1 REGRESSION: resolveCallTargetUID(stranger hash=0) returned %q, want empty", got)
	}
	if got := gw.resolveCallTargetUID(ctx, alice, &tg.InputUser{UserID: bobTGID, AccessHash: bobHash}); got != bob.UID {
		t.Fatalf("resolveCallTargetUID(valid hash) returned %q, want %q", got, bob.UID)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.PhoneRequestCallRequest{
		UserID:   &tg.InputUser{UserID: bobTGID, AccessHash: 0},
		RandomID: 955901,
		GAHash:   make([]byte, 32),
		Protocol: tg.PhoneCallProtocol{MinLayer: 65, MaxLayer: 92},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P1 REGRESSION: phone.requestCall(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}

	// 6. P0: account.setPrivacy must NOT accept/echo stranger AccessHash=0 in AllowUsers/DisallowUsers
	privZeroRes, err := callRPC(t, gw, sAlice, &tg.AccountSetPrivacyRequest{
		Key: &tg.InputPrivacyKeyPhoneNumber{},
		Rules: []tg.InputPrivacyRuleClass{
			&tg.InputPrivacyValueAllowUsers{Users: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: 0}}},
			&tg.InputPrivacyValueDisallowUsers{Users: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: 0}}},
		},
	})
	if err != nil {
		t.Fatalf("account.setPrivacy(hash=0): %v", err)
	}
	if pr, ok := privZeroRes.(*tg.AccountPrivacyRules); !ok || len(pr.Users) != 0 {
		t.Fatalf("P0 REGRESSION: account.setPrivacy(stranger hash=0) leaked users: %+v", privZeroRes)
	}
	// Valid hash succeeds and echoes bob
	privValidRes, err := callRPC(t, gw, sAlice, &tg.AccountSetPrivacyRequest{
		Key: &tg.InputPrivacyKeyPhoneNumber{},
		Rules: []tg.InputPrivacyRuleClass{
			&tg.InputPrivacyValueAllowUsers{Users: []tg.InputUserClass{&tg.InputUser{UserID: bobTGID, AccessHash: bobHash}}},
		},
	})
	if err != nil {
		t.Fatalf("account.setPrivacy(valid hash): %v", err)
	}
	if pr, ok := privValidRes.(*tg.AccountPrivacyRules); !ok || len(pr.Users) != 1 {
		t.Fatalf("account.setPrivacy(valid hash) expected 1 user, got %+v", privValidRes)
	}

	// 7. P2: authorizePeerPhotoLocation rejects stranger AccessHash=0 and blocked caller
	bobAvatar := "/api/v1/media/avatar_bob_r15"
	_, _ = st.UpdateUserProfile(ctx, bob.UID, nil, nil, &bobAvatar, nil)
	if _, err := gw.authorizePeerPhotoLocation(ctx, alice.UID, &tg.InputPeerUser{UserID: bobTGID, AccessHash: 0}, 0); err == nil {
		t.Fatal("P2 REGRESSION: authorizePeerPhotoLocation allowed stranger AccessHash=0")
	}
	_ = st.BlockUser(ctx, bob.UID, alice.UID)
	if _, err := gw.authorizePeerPhotoLocation(ctx, alice.UID, &tg.InputPeerUser{UserID: bobTGID, AccessHash: bobHash}, 0); err == nil {
		t.Fatal("P2 REGRESSION: authorizePeerPhotoLocation allowed blocked viewer")
	}
	_ = st.UnblockUser(ctx, bob.UID, alice.UID)
	if fid, err := gw.authorizePeerPhotoLocation(ctx, alice.UID, &tg.InputPeerUser{UserID: bobTGID, AccessHash: bobHash}, 0); err != nil || fid != "avatar_bob_r15" {
		t.Fatalf("authorizePeerPhotoLocation(valid unblocked) got fid=%q err=%v", fid, err)
	}

	// 8. P2: channels.editAdmin & messages.hideChatJoinRequest enforce checkUserAccessHash
	if _, err := callRPC(t, gw, sAlice, &tg.ChannelsEditAdminRequest{
		Channel: inCh, UserID: &tg.InputUser{UserID: bobTGID, AccessHash: 0}, AdminRights: tg.ChatAdminRights{PinMessages: true},
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P2 REGRESSION: editAdmin(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesHideChatJoinRequestRequest{
		Peer: &tg.InputPeerChannel{ChannelID: createdCh.ID, AccessHash: createdCh.AccessHash},
		UserID: &tg.InputUser{UserID: bobTGID, AccessHash: 0}, Approved: true,
	}); !tgerr.Is(err, "USER_ID_INVALID") {
		t.Fatalf("P2 REGRESSION: hideChatJoinRequest(stranger hash=0) expected USER_ID_INVALID, got %v", err)
	}
}
