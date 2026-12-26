package mtproto

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func makeR19TestAPNSPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestRound19LockscreenPushAndConsolidatedMultiMedia(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 91901, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 91902, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// Wait briefly for async sign-in login alert goroutines to finish before attaching APNs mock
	time.Sleep(100 * time.Millisecond)

	// Set up mock APNs server capturing all payloads
	var apnsMu sync.Mutex
	var captured []map[string]any
	mockAPNS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		apnsMu.Lock()
		captured = append(captured, p)
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockAPNS.Close()

	apnsSender, err := api.NewAPNSSenderFromPEM(makeR19TestAPNSPEM(t), "R19KEY01", "R19TEAM1", "com.fadianbao.ios", true, mockAPNS.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	apnsSender.SetEndpointBase(mockAPNS.URL)
	apiSrv.SetAPNSSender(apnsSender)

	// Register Bob's iOS APNs alert token (64-char hex)
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{
		UID:        u2.UID,
		TokenType:  1,
		Token:      strings.Repeat("ab", 32),
		AppSandbox: true,
	})

	// 1. R19-M2: iOS clientOffline suppression fix (30-120s lockscreen blind window)
	s2.setClientMeta(8, "iPhone 16 Pro", "iOS 18.2", "11.5", "ios")
	if !gw.HasLiveIOSForegroundSession(u2.UID) {
		t.Fatalf("expected active iOS session to report HasLiveIOSForegroundSession=true")
	}
	// iOS enters background / screen locks -> sends account.updateStatus(offline=true)
	if _, err := callRPC(t, gw, s2, &tg.AccountUpdateStatusRequest{Offline: true}); err != nil {
		t.Fatalf("AccountUpdateStatus(offline=true): %v", err)
	}
	if gw.HasLiveIOSForegroundSession(u2.UID) {
		t.Fatalf("R19-M2 REGRESSION: locked/offline iOS session must NOT suppress APNs (HasLiveIOSForegroundSession must be false)")
	}
	// Active user RPC (e.g. reading/sending) resets clientOffline back to false!
	if _, err := callRPC(t, gw, s2, &tg.AccountUpdateStatusRequest{Offline: false}); err != nil {
		t.Fatalf("AccountUpdateStatus(offline=false): %v", err)
	}
	if !gw.HasLiveIOSForegroundSession(u2.UID) {
		t.Fatalf("expected HasLiveIOSForegroundSession=true after offline=false")
	}
	// Put Bob back offline so APNs deliveries execute for album tests below
	if _, err := callRPC(t, gw, s2, &tg.AccountUpdateStatusRequest{Offline: true}); err != nil {
		t.Fatalf("AccountUpdateStatus(offline=true #2): %v", err)
	}

	// 2. R19-M2: handleSendMultiMedia MUST deliver ONE consolidated APNs push for a 3-photo album (NOT 3 pushes!)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	jpgBytes := makeTestJPEGBytes(32, 32)
	uploadPhoto := func(fileID int64) tg.InputSingleMedia {
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID:   fileID,
			FilePart: 0,
			Bytes:    jpgBytes,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", fileID, err)
		}
		return tg.InputSingleMedia{
			Media: &tg.InputMediaUploadedPhoto{
				File: &tg.InputFile{ID: fileID, Parts: 1, Name: "album.jpg"},
			},
			Message:  "Vacation album",
			RandomID: fileID * 10,
		}
	}
	multi := []tg.InputSingleMedia{
		uploadPhoto(9190001),
		uploadPhoto(9190002),
		uploadPhoto(9190003),
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMultiMediaRequest{
		Peer:       peerU2,
		MultiMedia: multi,
	}); err != nil {
		t.Fatalf("MessagesSendMultiMediaRequest: %v", err)
	}

	// Wait up to 2s for async APNs push goroutine, then pause briefly to confirm no duplicate pushes arrive
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apnsMu.Lock()
		n := len(captured)
		apnsMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	apnsMu.Lock()
	if len(captured) != 1 {
		got := append([]map[string]any(nil), captured...)
		apnsMu.Unlock()
		t.Fatalf("R19-M2 REGRESSION: expected EXACTLY 1 consolidated APNs push for 3-photo album, got %d (%+v)", len(got), got)
	}
	pAlbum := captured[0]
	apnsMu.Unlock()

	apsAlbum, _ := pAlbum["aps"].(map[string]any)
	if _, hasMutable := apsAlbum["mutable-content"]; hasMutable {
		t.Fatalf("APNs IRON RULE 1 VIOLATION: mutable-content present in album push: %+v", pAlbum)
	}
	if _, ok := pAlbum["from_id"].(string); !ok {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: from_id must be string, got %T", pAlbum["from_id"])
	}
	if _, ok := pAlbum["msg_id"].(string); !ok {
		t.Fatalf("APNs IRON RULE 2 VIOLATION: msg_id must be string, got %T", pAlbum["msg_id"])
	}
	if _, ok := pAlbum["userId"].(float64); !ok {
		t.Fatalf("APNs IRON RULE 3 VIOLATION: userId must be integer, got %T", pAlbum["userId"])
	}
	if apsAlbum["sound"] != "default" {
		t.Fatalf("expected non-silent album push to include sound=default, got %+v", apsAlbum)
	}

	// 3. R19-M2: Silent album (Silent: true) MUST deliver ONE push WITHOUT aps.sound
	multiSilent := []tg.InputSingleMedia{
		uploadPhoto(9190004),
		uploadPhoto(9190005),
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMultiMediaRequest{
		Peer:       peerU2,
		Silent:     true,
		MultiMedia: multiSilent,
	}); err != nil {
		t.Fatalf("MessagesSendMultiMediaRequest(silent): %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apnsMu.Lock()
		n := len(captured)
		apnsMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	apnsMu.Lock()
	if len(captured) != 2 {
		apnsMu.Unlock()
		t.Fatalf("R19-M2 REGRESSION: expected total 2 APNs pushes (1 normal + 1 silent album), got %d", len(captured))
	}
	pSilent := captured[1]
	apnsMu.Unlock()
	apsSilent, _ := pSilent["aps"].(map[string]any)
	if _, hasSound := apsSilent["sound"]; hasSound {
		t.Fatalf("R19-M2 REGRESSION: silent album APNs push must omit aps.sound, got %+v", apsSilent)
	}

	// Also verify active user RPC (MessagesSendMessageRequest) resets Bob's clientOffline -> false!
	u1TGID := gw.idMap.RegisterUser(u1)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer:     peerU1,
		Message:  "I am awake!",
		RandomID: 9190099,
	}); err != nil {
		t.Fatalf("Bob MessagesSendMessageRequest: %v", err)
	}
	if !gw.HasLiveIOSForegroundSession(u2.UID) {
		t.Fatalf("R19-M2 REGRESSION: active send RPC must reset clientOffline so HasLiveIOSForegroundSession=true")
	}
}

func TestRound19MTProtoSecurityAndParityHardening(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 91911, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 91912, "test02", "Test123456!")
	// Create a 3rd regular member u3 (Carol) for isolation/non-member tests
	u3 := &models.User{
		UID:       "u_r19_carol",
		Username:  "r19carol",
		Phone:     "+8613919990003",
		Nickname:  "Carol19",
		Role:      models.RoleMember,
		Status:    "active",
		CreatedAt: time.Now(),
	}
	_ = st.CreateUser(ctx, u3)
	var rawC crypto.Key
	_, _ = rand.Read(rawC[:])
	entryC := gw.saveAuthKeyWithMeta(ctx, rawC.WithID(), 0, false, 0)
	s3, _ := gw.ensureLiveSession(91913, entryC, nil)
	gw.bindSessionUser(ctx, s3, u3.UID)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:     "sess_r19_carol",
		UID:           u3.UID,
		PermAuthKeyID: entryC.KeyID64,
		CreatedAt:     time.Now(),
	})

	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	u1TGID := gw.idMap.RegisterUser(u1)
	u2TGID := gw.idMap.RegisterUser(u2)
	u3TGID := gw.idMap.RegisterUser(u3)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	_ = peerU1

	// ---- 1. P0-MTP-1: saved: GIF oracle rejected with 403 MEDIA_INVALID ----
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "f_bob_priv_gif_r19",
		UploaderUID: u2.UID,
		Kind:        "gif",
		MimeType:    "image/gif",
		StorageKey:  "f_bob_priv_gif_r19.gif",
	})
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendInlineBotResultRequest{
		Peer:     peerU2,
		QueryID:  1,
		ID:       "saved:f_bob_priv_gif_r19",
		RandomID: 9192001,
	}); err == nil {
		t.Fatalf("P0-MTP-1 REGRESSION: attacker s1 should not be able to send bob's private media via saved: branch")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 {
		t.Fatalf("P0-MTP-1 REGRESSION: expected 403 MEDIA_INVALID, got %v", err)
	}

	// ---- 2. P0-MTP-2: InputFile.Parts OOM guard rejects huge Parts without allocating ----
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   9193001,
		FilePart: 0,
		Bytes:    makeTestJPEGBytes(16, 16),
	}); err != nil {
		t.Fatalf("UploadSaveFilePart: %v", err)
	}
	_, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: 9193001, Parts: 2000000000, Name: "oom.jpg"},
		},
		RandomID: 9193002,
	})
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 400 || rpcErr.Message != "FILE_PARTS_INVALID" {
		t.Fatalf("P0-MTP-2 REGRESSION: expected 400 FILE_PARTS_INVALID on huge Parts, got %v", err)
	}

	// ---- 3. P0-MTP-3: Unconfirmed session blocked on exportAuthorization & updatePasswordSettings; importAuthorization persists DB session ----
	var rawUnconf crypto.Key
	_, _ = rand.Read(rawUnconf[:])
	entryUnconf := gw.saveAuthKeyWithMeta(ctx, rawUnconf.WithID(), 0, false, 0)
	sUnconf, _ := gw.ensureLiveSession(91914, entryUnconf, nil)
	gw.bindSessionUser(ctx, sUnconf, u1.UID)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:     "sess_r19_unconf",
		UID:           u1.UID,
		PermAuthKeyID: entryUnconf.KeyID64,
		Unconfirmed:   true,
		CreatedAt:     time.Now(),
	})

	if _, err := callRPC(t, gw, sUnconf, &tg.AuthExportAuthorizationRequest{DCID: 2}); err == nil {
		t.Fatalf("P0-MTP-3 REGRESSION: unconfirmed session allowed to call auth.exportAuthorization")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 406 {
		t.Fatalf("expected 406 FRESH_CHANGE_AUTHORISATION_FORBIDDEN for exportAuthorization, got %v", err)
	}
	if _, err := callRPC(t, gw, sUnconf, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    &tg.InputCheckPasswordEmpty{},
		NewSettings: tg.AccountPasswordInputSettings{},
	}); err == nil {
		t.Fatalf("P0-MTP-3 REGRESSION: unconfirmed session allowed to call account.updatePasswordSettings")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 406 {
		t.Fatalf("expected 406 FRESH_CHANGE_AUTHORISATION_FORBIDDEN for updatePasswordSettings, got %v", err)
	}

	// Confirmed session s1 CAN export authorization; fresh session imports it and gets a persisted user_sessions record
	expObj, err := callRPC(t, gw, s1, &tg.AuthExportAuthorizationRequest{DCID: 2})
	if err != nil {
		t.Fatalf("confirmed AuthExportAuthorization failed: %v", err)
	}
	exp := expObj.(*tg.AuthExportedAuthorization)
	var rawImp crypto.Key
	_, _ = rand.Read(rawImp[:])
	entryImp := gw.saveAuthKeyWithMeta(ctx, rawImp.WithID(), 0, false, 0)
	sImp, _ := gw.ensureLiveSession(91915, entryImp, nil)
	if _, err := callRPC(t, gw, sImp, &tg.AuthImportAuthorizationRequest{ID: exp.ID, Bytes: exp.Bytes}); err != nil {
		t.Fatalf("AuthImportAuthorization failed: %v", err)
	}
	impSessions, _ := st.ListSessions(ctx, u1.UID)
	foundImpSess := false
	for _, sessRec := range impSessions {
		if sessRec.PermAuthKeyID == entryImp.KeyID64 {
			foundImpSess = true
			break
		}
	}
	if !foundImpSess {
		t.Fatalf("P0-MTP-3 REGRESSION: auth.importAuthorization did not persist user_sessions record for key %d", entryImp.KeyID64)
	}

	// ---- 4. P0-MTP-4: kickMTProtoSession enforces ownerUID isolation ----
	bobPermKey := s2.AuthKeyID64
	if kicked := gw.kickMTProtoSession(ctx, u1.UID, "", bobPermKey); kicked != 0 {
		t.Fatalf("P0-MTP-4 REGRESSION: alice kicked %d of bob's sessions!", kicked)
	}
	if gotK, ok, _ := gw.lookupAuthKey(ctx, bobPermKey); !ok || gotK == nil || gotK.UserUID != u2.UID {
		t.Fatalf("P0-MTP-4 REGRESSION: bob's auth key was deleted or unbound by cross-user kick!")
	}

	// ---- 5. P0-MTP-6: Group self-delete does NOT advance shared channel PTS ----
	grpSelf := &models.Group{
		GroupID:    "g_r19_selfdel",
		Name:       "SelfDelGrp",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grpSelf)
	gSelfTGID := gw.idMap.RegisterGroup(grpSelf)
	peerGSelf := &tg.InputPeerChannel{ChannelID: gSelfTGID, AccessHash: gw.idMap.AccessHash("channel", gSelfTGID)}
	sentGrpObj, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerGSelf,
		Message:  "group msg for self hide",
		RandomID: 9194001,
	})
	if err != nil {
		t.Fatalf("send group msg: %v", err)
	}
	var grpMsgTGID int
	for _, u := range sentGrpObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			grpMsgTGID = nm.Message.(*tg.Message).ID
		}
	}
	chPtsBefore := gw.currentChannelPts(grpSelf.GroupID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{
		ID:     []int{grpMsgTGID},
		Revoke: false,
	}); err != nil {
		t.Fatalf("group self-delete failed: %v", err)
	}
	if chPtsAfter := gw.currentChannelPts(grpSelf.GroupID); chPtsAfter != chPtsBefore {
		t.Fatalf("P0-MTP-6 REGRESSION: group self-delete polluted shared channel PTS: before=%d after=%d", chPtsBefore, chPtsAfter)
	}
	// Verify Bob STILL sees the message while Alice has it hidden!
	bobMsgs, _ := st.ListChannelMessagesForViewer(ctx, u2.UID, grpSelf.GroupID, models.ChannelTypeGroup, 20)
	if len(bobMsgs) != 1 {
		t.Fatalf("P0-MTP-6 REGRESSION: group self-delete hid message from bob, len=%d", len(bobMsgs))
	}

	// ---- 6. P0-MTP-7: MessagesGetChatInviteImporters cross-group isolation ----
	grpA := &models.Group{GroupID: "g_r19_inv_a", Name: "InvA", OwnerUID: u1.UID, MemberUIDs: []string{u1.UID}, CreatedAt: time.Now()}
	grpB := &models.Group{GroupID: "g_r19_inv_b", Name: "InvB", OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now()}
	_ = st.CreateGroup(ctx, grpA)
	_ = st.CreateGroup(ctx, grpB)
	_ = st.CreateGroupInvite(ctx, &models.GroupInvite{Slug: "r19_slug_b", GroupID: grpB.GroupID, CreatorUID: u1.UID, CreatedAt: time.Now()})
	_ = st.RecordGroupInviteUse(ctx, "r19_slug_b", grpB.GroupID, u2.UID)

	gATGID := gw.idMap.RegisterGroup(grpA)
	gBTGID := gw.idMap.RegisterGroup(grpB)
	impWrongObj, err := callRPC(t, gw, s1, &tg.MessagesGetChatInviteImportersRequest{
		Peer:       &tg.InputPeerChannel{ChannelID: gATGID, AccessHash: gw.idMap.AccessHash("channel", gATGID)},
		Link:       "https://t.me/+r19_slug_b",
		OffsetUser: &tg.InputUserEmpty{},
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("GetChatInviteImporters wrong group: %v", err)
	}
	if len(impWrongObj.(*tg.MessagesChatInviteImporters).Importers) != 0 {
		t.Fatalf("P0-MTP-7 REGRESSION: cross-group invite slug leaked importers from group B into group A!")
	}
	impRightObj, err := callRPC(t, gw, s1, &tg.MessagesGetChatInviteImportersRequest{
		Peer:       &tg.InputPeerChannel{ChannelID: gBTGID, AccessHash: gw.idMap.AccessHash("channel", gBTGID)},
		Link:       "https://t.me/+r19_slug_b",
		OffsetUser: &tg.InputUserEmpty{},
		Limit:      20,
	})
	if err != nil || len(impRightObj.(*tg.MessagesChatInviteImporters).Importers) != 1 {
		t.Fatalf("expected 1 importer on owning group B, got %+v err=%v", impRightObj, err)
	}

	// ---- 7. P0-MTP-8: DeleteTopicHistory & EditForumTopic enforce channel membership + delete_messages right ----
	grpForum := &models.Group{
		GroupID:    "g_r19_forum",
		Name:       "ForumGrp",
		Kind:       models.GroupKindForum,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grpForum)
	gForumTGID := gw.idMap.RegisterGroup(grpForum)
	peerForum := &tg.InputPeerChannel{ChannelID: gForumTGID, AccessHash: gw.idMap.AccessHash("channel", gForumTGID)}
	topicRec := &models.ForumTopic{
		GroupID:    grpForum.GroupID,
		TopicID:    "t_10",
		Title:      "General",
		CreatorUID: u2.UID,
		CreatedAt:  time.Now(),
	}
	_ = st.CreateForumTopic(ctx, topicRec)

	// Non-member Carol (s3) -> 403 CHANNEL_PRIVATE on EditForumTopic & DeleteTopicHistory
	editReq := &tg.MessagesEditForumTopicRequest{Peer: peerForum, TopicID: 10}
	editReq.SetTitle("Hacked")
	if _, err := callRPC(t, gw, s3, editReq); err == nil {
		t.Fatalf("P0-MTP-8 REGRESSION: non-member edited forum topic")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 {
		t.Fatalf("expected 403 on non-member EditForumTopic, got %v", err)
	}
	if _, err := callRPC(t, gw, s3, &tg.MessagesDeleteTopicHistoryRequest{Peer: peerForum, TopMsgID: 10}); err == nil {
		t.Fatalf("P0-MTP-8 REGRESSION: non-member deleted forum topic history")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 {
		t.Fatalf("expected 403 on non-member DeleteTopicHistory, got %v", err)
	}
	// Regular member Bob (s2), even as topic creator, lacks delete_messages admin right -> 403 CHAT_ADMIN_REQUIRED
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteTopicHistoryRequest{Peer: peerForum, TopMsgID: 10}); err == nil {
		t.Fatalf("P0-MTP-8 REGRESSION: non-admin regular member deleted topic history")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 {
		t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED for non-admin DeleteTopicHistory, got %v", err)
	}

	// ---- 8. P0-MTP-9: Per-user MTProto dialog filter IDs do not collide across users ----
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdateDialogFilterRequest{
		ID: 2,
		Filter: &tg.DialogFilter{
			ID:    2,
			Title: tg.TextWithEntities{Text: "AliceWork"},
		},
	}); err != nil {
		t.Fatalf("Alice create filter 2: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesUpdateDialogFilterRequest{
		ID: 2,
		Filter: &tg.DialogFilter{
			ID:    2,
			Title: tg.TextWithEntities{Text: "BobWork"},
		},
	}); err != nil {
		t.Fatalf("P0-MTP-9 REGRESSION: Bob create filter 2 collided with Alice: %v", err)
	}
	f1Obj, err := callRPC(t, gw, s1, &tg.MessagesGetDialogFiltersRequest{})
	if err != nil {
		t.Fatalf("Alice GetDialogFilters: %v", err)
	}
	f2Obj, err := callRPC(t, gw, s2, &tg.MessagesGetDialogFiltersRequest{})
	if err != nil {
		t.Fatalf("Bob GetDialogFilters: %v", err)
	}
	extractFilterTitle := func(obj interface{}) string {
		df := obj.(*tg.MessagesDialogFilters)
		for _, fc := range df.Filters {
			if f, ok := fc.(*tg.DialogFilter); ok && f.ID == 2 {
				return f.Title.Text
			}
		}
		return ""
	}
	if t1, t2 := extractFilterTitle(f1Obj), extractFilterTitle(f2Obj); t1 != "AliceWork" || t2 != "BobWork" {
		t.Fatalf("P0-MTP-9 REGRESSION: expected AliceWork & BobWork, got %q & %q", t1, t2)
	}

	// ---- 9. P1-MTP-1: unboundAuthKeyCacheTTL == 60m, TouchLocked refreshes, unknown perm key returns 400 (not 401) ----
	if unboundAuthKeyCacheTTL != 60*time.Minute {
		t.Fatalf("P1-MTP-1 REGRESSION: expected unboundAuthKeyCacheTTL=60m, got %v", unboundAuthKeyCacheTTL)
	}
	uc := newUnboundAuthKeyCache(10, time.Minute)
	dummyEntry := &authKeyEntry{KeyID64: 999888777}
	uc.PutLocked(dummyEntry)
	if !uc.TouchLocked(999888777) {
		t.Fatalf("expected TouchLocked to return true for present key")
	}
	if uc.TouchLocked(111222333) {
		t.Fatalf("expected TouchLocked to return false for absent key")
	}
	var rawTemp crypto.Key
	_, _ = rand.Read(rawTemp[:])
	entryTemp := gw.saveAuthKeyWithMeta(ctx, rawTemp.WithID(), 0, true, int(time.Now().Add(time.Hour).Unix()))
	sTemp, _ := gw.ensureLiveSession(91916, entryTemp, nil)
	var unknownPermRaw crypto.Key
	_, _ = rand.Read(unknownPermRaw[:])
	unknownPermKey := unknownPermRaw.WithID()
	unknownPermID := int64(binary.LittleEndian.Uint64(unknownPermKey.ID[:]))
	encUnknown, err := crypto.EncryptBindMessage(rand.Reader, unknownPermKey, time.Now().Unix()<<32, &crypto.BindAuthKeyInner{
		Nonce:         12345,
		TempAuthKeyID: entryTemp.KeyID64,
		PermAuthKeyID: unknownPermID,
		TempSessionID: sTemp.SessionID,
		ExpiresAt:     int(time.Now().Add(time.Hour).Unix()),
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage(unknown): %v", err)
	}
	_, err = callRPC(t, gw, sTemp, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    unknownPermID, // unknown/evicted perm key
		Nonce:            12345,
		ExpiresAt:        int(time.Now().Add(time.Hour).Unix()),
		EncryptedMessage: encUnknown,
	})
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 400 || rpcErr.Message != "ENCRYPTED_MESSAGE_INVALID" {
		t.Fatalf("SRV-P0-01 REGRESSION: expected 400 ENCRYPTED_MESSAGE_INVALID on unknown perm key (breaks PFS loop), got %v", err)
	}

	// ---- 10. P1-MTP-2: Unauthenticated read-only RPCs return 401 AUTH_KEY_UNREGISTERED ----
	var rawAnon crypto.Key
	_, _ = rand.Read(rawAnon[:])
	entryAnon := gw.saveAuthKeyWithMeta(ctx, rawAnon.WithID(), 0, false, 0)
	sAnon, _ := gw.ensureLiveSession(91917, entryAnon, nil)
	for _, tc := range []struct {
		name string
		req  bin.Encoder
	}{
		{"StoriesGetAllStories", &tg.StoriesGetAllStoriesRequest{}},
		{"AccountGetWallPapers", &tg.AccountGetWallPapersRequest{}},
		{"MessagesGetDialogFilters", &tg.MessagesGetDialogFiltersRequest{}},
		{"MessagesGetQuickReplies", &tg.MessagesGetQuickRepliesRequest{}},
	} {
		_, err := callRPC(t, gw, sAnon, tc.req)
		if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 401 {
			t.Fatalf("P1-MTP-2 REGRESSION: %s did not reject unauthenticated caller with 401, got %v", tc.name, err)
		}
	}

	// ---- 11. P1-MTP-3: ParticipantsHidden & limit clamp (<= 200) ----
	grpHidden := &models.Group{
		GroupID:            "g_r19_hidden",
		Name:               "HiddenGrp",
		OwnerUID:           u1.UID,
		MemberUIDs:         []string{u1.UID, u2.UID, u3.UID},
		ParticipantsHidden: true,
		CreatedAt:          time.Now(),
	}
	_ = st.CreateGroup(ctx, grpHidden)
	gHidTGID := gw.idMap.RegisterGroup(grpHidden)
	inChanHid := &tg.InputChannel{ChannelID: gHidTGID, AccessHash: gw.idMap.AccessHash("channel", gHidTGID)}
	partListObj, err := callRPC(t, gw, s2, &tg.ChannelsGetParticipantsRequest{
		Channel: inChanHid,
		Filter:  &tg.ChannelParticipantsRecent{},
		Limit:   500,
	})
	if err != nil {
		t.Fatalf("ChannelsGetParticipants(hidden): %v", err)
	}
	partList := partListObj.(*tg.ChannelsChannelParticipants)
	for _, u := range partList.Users {
		if tu, ok := u.(*tg.User); ok && tu.ID == u3TGID {
			t.Fatalf("P1-MTP-3 REGRESSION: ParticipantsHidden group leaked regular member Carol to Bob!")
		}
	}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsGetParticipantRequest{
		Channel:     inChanHid,
		Participant: &tg.InputPeerUser{UserID: u3TGID, AccessHash: gw.idMap.AccessHash("user", u3TGID)},
	}); err == nil {
		t.Fatalf("P1-MTP-3 REGRESSION: ChannelsGetParticipant leaked hidden member Carol to Bob")
	}

	// ---- 12. P1-MTP-4: Poll forward clones independent poll_id, blocked 1v1 UnpinAllMessages rejected, clear history preserves screenshot ----
	pollSentObj, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				ID:       123456,
				Question: tg.TextWithEntities{Text: "Favorite color?"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Red"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Blue"}, Option: []byte("1")},
				},
			},
		},
		RandomID: 9195001,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	var origPollTGID int
	for _, u := range pollSentObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			origPollTGID = nm.Message.(*tg.Message).ID
		}
	}
	fwdObj, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2,
		ID:       []int{origPollTGID},
		RandomID: []int64{9195002},
		ToPeer:   peerGSelf,
	})
	if err != nil {
		t.Fatalf("forward poll: %v", err)
	}
	var fwdPollTGID int
	for _, u := range fwdObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			fwdPollTGID = nm.Message.(*tg.Message).ID
		}
	}
	origAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(origPollTGID))
	fwdAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(fwdPollTGID))
	var origP, fwdP map[string]any
	_ = json.Unmarshal([]byte(origAudit.PayloadJSON), &origP)
	_ = json.Unmarshal([]byte(fwdAudit.PayloadJSON), &fwdP)
	if origP["poll_id"] == "" || fwdP["poll_id"] == "" || origP["poll_id"] == fwdP["poll_id"] {
		t.Fatalf("P1-MTP-4 REGRESSION: forwarded poll reused original poll_id! orig=%v fwd=%v", origP["poll_id"], fwdP["poll_id"])
	}

	// Blocked 1v1 MessagesUnpinAllMessages -> 403 USER_IS_BLOCKED
	_ = st.BlockUser(ctx, u2.UID, u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesUnpinAllMessagesRequest{Peer: peerU2}); err == nil {
		t.Fatalf("P1-MTP-4 REGRESSION: blocked user allowed to unpin all in 1v1 chat")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 {
		t.Fatalf("expected 403 USER_IS_BLOCKED on UnpinAllMessages, got %v", err)
	}
	_ = st.UnblockUser(ctx, u2.UID, u1.UID)

	// Non-admin clear history preserves screenshot_taken service alert!
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	shotAudit := &models.AuditMessage{
		MessageID:   "m_r19_mtp_shot",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u2.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: `{"type":13,"service_action":"screenshot_taken","text":"test02 截取了屏幕截图"}`,
		CreatedAt:   time.Now().Add(-time.Second),
	}
	_ = st.SaveAuditMessage(ctx, shotAudit)
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteHistoryRequest{
		Peer:   peerU2,
		MaxID:  0,
		Revoke: false,
	}); err != nil {
		t.Fatalf("MessagesDeleteHistory: %v", err)
	}
	remMsgs, _ := st.ListChannelMessagesForViewer(ctx, u1.UID, dmKey, models.ChannelTypePerson, 50)
	foundShot := false
	for _, m := range remMsgs {
		if m.MessageID == shotAudit.MessageID {
			foundShot = true
			break
		}
	}
	if !foundShot {
		t.Fatalf("P1-MTP-4 REGRESSION: non-admin MessagesDeleteHistory hid screenshot_taken evidence!")
	}

	// ---- 13. P1-MTP-5 & R19-M5: help.getAppConfig fdb_miniapp_routes includes pinned_ssl_sha256 & bot_id ----
	fp := strings.Repeat("c", 64)
	pinApp := &models.MiniApp{
		Slug:             "r19_mtp_pin",
		Title:            "R19 Pin MiniApp",
		BotUsername:      "r19_pin_bot",
		BotID:            880000999,
		URL:              "https://pinned.example.com",
		AllowInsecureSSL: true,
		PinnedSSLSHA256:  fp,
		Enabled:          true,
	}
	_ = st.CreateMiniApp(ctx, pinApp)
	appCfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig: %v", err)
	}
	appCfg := appCfgObj.(*tg.HelpAppConfig)
	jObj := appCfg.Config.(*tg.JSONObject)
	var routesObj *tg.JSONObject
	for _, kv := range jObj.Value {
		if kv.Key == "fdb_miniapp_routes" {
			routesObj, _ = kv.Value.(*tg.JSONObject)
		}
	}
	if routesObj == nil {
		t.Fatalf("P1-MTP-5/R19-M5 REGRESSION: fdb_miniapp_routes missing from help.getAppConfig")
	}
	var gotPin, gotBotUser string
	var gotBotID float64
	var gotAllowInsecure bool
	for _, entry := range routesObj.Value {
		sub, ok := entry.Value.(*tg.JSONObject)
		if !ok {
			continue
		}
		var subPin, subBotUser string
		var subBotID float64
		var subInsecure bool
		for _, f := range sub.Value {
			switch f.Key {
			case "pinned_ssl_sha256":
				if s, ok := f.Value.(*tg.JSONString); ok {
					subPin = s.Value
				}
			case "bot_username":
				if s, ok := f.Value.(*tg.JSONString); ok {
					subBotUser = s.Value
				}
			case "bot_id":
				if n, ok := f.Value.(*tg.JSONNumber); ok {
					subBotID = n.Value
				}
			case "allow_insecure_ssl":
				if b, ok := f.Value.(*tg.JSONBool); ok {
					subInsecure = b.Value
				}
			}
		}
		if subBotUser == "r19_pin_bot" {
			gotPin = subPin
			gotBotUser = subBotUser
			gotBotID = subBotID
			gotAllowInsecure = subInsecure
			break
		}
	}
	if gotPin != fp || gotBotUser != "r19_pin_bot" || gotBotID != 880000999 || !gotAllowInsecure {
		t.Fatalf("P1-MTP-5/R19-M5 REGRESSION: unexpected route entry pin=%q botUser=%q botID=%v insecure=%v", gotPin, gotBotUser, gotBotID, gotAllowInsecure)
	}
}
