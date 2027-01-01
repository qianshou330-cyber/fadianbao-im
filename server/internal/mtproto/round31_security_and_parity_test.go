package mtproto

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type r31Failing2FAStoreMT struct {
	store.Store
	fail2FA atomic.Bool
}

func (f *r31Failing2FAStoreMT) GetUser2FAPassword(ctx context.Context, userUID string) (*models.User2FAPassword, error) {
	if f.fail2FA.Load() {
		return nil, errors.New("simulated mtproto 2fa db error")
	}
	return f.Store.GetUser2FAPassword(ctx, userUID)
}

func TestRound31_MTProto_SRV01_FailClosed2FAOnDBError(t *testing.T) {
	gw, baseSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	wrapSt := &r31Failing2FAStoreMT{Store: baseSt}
	gw.store = wrapSt

	// Sign in once cleanly with ErrNotFound so u1 exists & has confirmed session.
	sConf, u1 := signInTestSession(t, gw, 93101, "test01", "Test123456!")
	wrapSt.fail2FA.Store(true)

	// 1. Password auth.signIn MUST fail closed (500 INTERNAL) and NEVER bind session!
	sPass := newRawTestSession(gw, 93102)
	scRes, err := callRPC(t, gw, sPass, &tg.AuthSendCodeRequest{PhoneNumber: u1.Username})
	if err != nil {
		t.Fatalf("AuthSendCode: %v", err)
	}
	signInReq := &tg.AuthSignInRequest{
		PhoneNumber:   u1.Username,
		PhoneCodeHash: scRes.(*tg.AuthSentCode).PhoneCodeHash,
	}
	signInReq.SetPhoneCode("Test123456!")
	if _, err := callRPC(t, gw, sPass, signInReq); !tgerr.Is(err, "INTERNAL") {
		t.Fatalf("SRV-R31-01 REGRESSION: password auth.signIn MUST fail closed (500 INTERNAL) on 2FA DB error, got %v", err)
	}
	if sPass.getUserUID() != "" {
		t.Fatalf("SRV-R31-01 REGRESSION: session was bound despite 2FA DB error: uid=%q", sPass.getUserUID())
	}

	// 2. auth.exportLoginToken (accepted QR) MUST fail closed (500 INTERNAL) on 2FA DB error!
	sQR1 := newRawTestSession(gw, 93103)
	exp1, err := callRPC(t, gw, sQR1, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	if err != nil {
		t.Fatalf("exportLoginToken 1: %v", err)
	}
	tok1 := exp1.(*tg.AuthLoginToken).Token
	if _, err := callRPC(t, gw, sConf, &tg.AuthAcceptLoginTokenRequest{Token: tok1}); err != nil {
		t.Fatalf("acceptLoginToken 1: %v", err)
	}
	if _, err := callRPC(t, gw, sQR1, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"}); !tgerr.Is(err, "INTERNAL") {
		t.Fatalf("SRV-R31-01 REGRESSION: exportLoginToken MUST fail closed (500 INTERNAL) on 2FA DB error, got %v", err)
	}
	if sQR1.getUserUID() != "" {
		t.Fatalf("SRV-R31-01 REGRESSION: QR session was bound despite 2FA DB error")
	}

	// 3. auth.importLoginToken (accepted QR) MUST fail closed (500 INTERNAL) on 2FA DB error!
	sQR2 := newRawTestSession(gw, 93104)
	exp2, err := callRPC(t, gw, sQR2, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	if err != nil {
		t.Fatalf("exportLoginToken 2: %v", err)
	}
	tok2 := exp2.(*tg.AuthLoginToken).Token
	if _, err := callRPC(t, gw, sConf, &tg.AuthAcceptLoginTokenRequest{Token: tok2}); err != nil {
		t.Fatalf("acceptLoginToken 2: %v", err)
	}
	if _, err := callRPC(t, gw, sQR2, &tg.AuthImportLoginTokenRequest{Token: tok2}); !tgerr.Is(err, "INTERNAL") {
		t.Fatalf("SRV-R31-01 REGRESSION: importLoginToken MUST fail closed (500 INTERNAL) on 2FA DB error, got %v", err)
	}
	if sQR2.getUserUID() != "" {
		t.Fatalf("SRV-R31-01 REGRESSION: importLoginToken bound session despite 2FA DB error")
	}
}

func TestRound31_MTProto_SRV02_SRV08_WelcomeMediaACLAndUploadGetFile(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93111, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93112, "test02", "Test123456!")
	u3 := &models.User{UID: "u_r31_outsider", Username: "r31_outsider", Nickname: "Outsider", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, u3)
	s3 := newRawTestSession(gw, 93113)
	s3.setUserUID(u3.UID)

	grp := &models.Group{
		GroupID:    "g_r31_mt_welcome",
		Name:       "MT Welcome ACL",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	inCh := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	// Create real backing files on disk in gw.cfg.MediaDir for upload.getFile verification.
	writeMedia := func(fid, uploader, kind string) int64 {
		storageKey := filepath.Join(gw.cfg.MediaDir, fid+".jpg")
		if err := os.WriteFile(storageKey, []byte("FAKE_JPEG_PAYLOAD_"+fid), 0o600); err != nil {
			t.Fatalf("write media %s: %v", fid, err)
		}
		mf := &models.MediaFile{
			FileID:      fid,
			UploaderUID: uploader,
			Kind:        kind,
			FileName:    fid + ".jpg",
			MimeType:    "image/jpeg",
			SizeBytes:   int64(len("FAKE_JPEG_PAYLOAD_" + fid)),
			StorageKey:  fid + ".jpg",
		}
		if err := st.SaveMediaFile(ctx, mf); err != nil {
			t.Fatalf("SaveMediaFile %s: %v", fid, err)
		}
		return gw.idMap.FileID(fid)
	}

	u2PrivTG := writeMedia("mf_r31_mt_u2_priv", u2.UID, "image")
	u1OwnTG := writeMedia("mf_r31_mt_u1_own", u1.UID, "image")

	// 1. Forged AccessHash -> 400 PHOTO_INVALID!
	badHashReq := &tg.EphemeralSendMessageRequest{
		Peer:       inCh,
		ReceiverID: &tg.InputUserEmpty{},
		Welcome:    true,
		Message:    "Bad Hash",
		Media: &tg.InputMediaPhoto{
			ID: &tg.InputPhoto{ID: u1OwnTG, AccessHash: 99999999},
		},
	}
	if _, err := callRPC(t, gw, s1, badHashReq); !tgerr.Is(err, "PHOTO_INVALID") {
		t.Fatalf("SRV-R31-02 REGRESSION: wrong AccessHash MUST return PHOTO_INVALID, got %v", err)
	}

	// 2. Valid AccessHash of Bob's private unshared photo -> 403 CHAT_FORBIDDEN!
	stealReq := &tg.EphemeralSendMessageRequest{
		Peer:       inCh,
		ReceiverID: &tg.InputUserEmpty{},
		Welcome:    true,
		Message:    "Steal Priv",
		Media: &tg.InputMediaPhoto{
			ID: &tg.InputPhoto{ID: u2PrivTG, AccessHash: gw.idMap.AccessHash("photo", u2PrivTG)},
		},
	}
	if _, err := callRPC(t, gw, s1, stealReq); !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("SRV-R31-02 REGRESSION: unauthorized private photo MUST return CHAT_FORBIDDEN, got %v", err)
	}

	// 3. Disabled allow_send_image flag rejects welcome photo!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowSendImage = false
	_ = st.UpdateSettings(ctx, sys)
	okPhotoReq := &tg.EphemeralSendMessageRequest{
		Peer:       inCh,
		ReceiverID: &tg.InputUserEmpty{},
		Welcome:    true,
		Message:    "Welcome With Photo",
		Media: &tg.InputMediaPhoto{
			ID: &tg.InputPhoto{ID: u1OwnTG, AccessHash: gw.idMap.AccessHash("photo", u1OwnTG)},
		},
	}
	if _, err := callRPC(t, gw, s1, okPhotoReq); !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
		t.Fatalf("SRV-R31-02 REGRESSION: disabled allow_send_image MUST block welcome photo, got %v", err)
	}
	sys.Features.AllowSendImage = true
	_ = st.UpdateSettings(ctx, sys)

	// 4. Legitimate owner photo succeeds!
	if _, err := callRPC(t, gw, s1, okPhotoReq); err != nil {
		t.Fatalf("expected legitimate welcome photo save to succeed, got %v", err)
	}

	// 5. SRV-R31-08: Group member u2 CAN download welcome photo via upload.getFile; outsider u3 gets 403 CHAT_FORBIDDEN!
	loc := &tg.InputPhotoFileLocation{
		ID:         u1OwnTG,
		AccessHash: gw.idMap.AccessHash("photo", u1OwnTG),
		ThumbSize:  "x",
	}
	if res, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{Location: loc, Offset: 0, Limit: 65536}); err != nil {
		t.Fatalf("SRV-R31-08 REGRESSION: group member u2 failed upload.getFile on welcome photo: %v", err)
	} else if f, ok := res.(*tg.UploadFile); !ok || len(f.Bytes) == 0 {
		t.Fatalf("expected non-empty UploadFile for group member, got %#v", res)
	}
	if _, err := callRPC(t, gw, s3, &tg.UploadGetFileRequest{Location: loc, Offset: 0, Limit: 65536}); !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("SRV-R31-08 REGRESSION: non-member u3 MUST get CHAT_FORBIDDEN on welcome photo, got %v", err)
	}
}

func TestRound31_MTProto_SRV03_SRV09_QRIsolationAndDeterministicSelection(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	sConf, u1 := signInTestSession(t, gw, 93121, "test01", "Test123456!")

	// 1. Register Web QR token -> MTProto auth.importLoginToken MUST reject with AUTH_TOKEN_INVALID WITHOUT deleting it!
	webTok := make([]byte, 32)
	_, _ = rand.Read(webTok)
	if err := gw.RegisterWebQRLoginToken(webTok, time.Minute); err != nil {
		t.Fatalf("RegisterWebQRLoginToken: %v", err)
	}
	if _, err := callRPC(t, gw, sConf, &tg.AuthAcceptLoginTokenRequest{Token: webTok}); err != nil {
		t.Fatalf("AcceptLoginToken on webTok: %v", err)
	}
	sAttacker := newRawTestSession(gw, 93122)
	if _, err := callRPC(t, gw, sAttacker, &tg.AuthImportLoginTokenRequest{Token: webTok}); !tgerr.Is(err, "AUTH_TOKEN_INVALID") {
		t.Fatalf("SRV-R31-03 REGRESSION: MTProto importLoginToken MUST reject Web QR token with AUTH_TOKEN_INVALID, got %v", err)
	}
	// Web QR token MUST still be intact & consumable by REST!
	uid, status := gw.ConsumeWebQRLoginToken(webTok)
	if status != "authorized" || uid != u1.UID {
		t.Fatalf("SRV-R31-03 REGRESSION: Web QR token was corrupted/deleted by MTProto import attempt: status=%q uid=%q", status, uid)
	}

	// 2. MTProto QR token queried via ConsumeWebQRLoginToken MUST return "expired" WITHOUT deleting it!
	sDesktop := newRawTestSession(gw, 93123)
	expRes, err := callRPC(t, gw, sDesktop, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	if err != nil {
		t.Fatalf("exportLoginToken: %v", err)
	}
	mtTok := expRes.(*tg.AuthLoginToken).Token
	if _, err := callRPC(t, gw, sConf, &tg.AuthAcceptLoginTokenRequest{Token: mtTok}); err != nil {
		t.Fatalf("acceptLoginToken on mtTok: %v", err)
	}
	if wUID, wStatus := gw.ConsumeWebQRLoginToken(mtTok); wStatus != "expired" || wUID != "" {
		t.Fatalf("SRV-R31-03 REGRESSION: ConsumeWebQRLoginToken MUST reject MTProto token, got status=%q uid=%q", wStatus, wUID)
	}
	// Desktop MUST still succeed with its untouched MTProto token!
	finRes, err := callRPC(t, gw, sDesktop, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	if err != nil {
		t.Fatalf("SRV-R31-03 REGRESSION: MTProto QR token was deleted by REST ConsumeWebQRLoginToken: %v", err)
	}
	if _, ok := finRes.(*tg.AuthLoginTokenSuccess); !ok {
		t.Fatalf("expected AuthLoginTokenSuccess, got %T", finRes)
	}

	// 3. SRV-R31-09: Multi-refresh determinism (20/20 iterations MUST resolve acceptedEntry AND clean sibling tokens!).
	gw.qrLimiter = nil
	for iter := 0; iter < 20; iter++ {
		sWait := newRawTestSession(gw, int64(93200+iter))
		r1, err := callRPC(t, gw, sWait, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
		if err != nil {
			t.Fatalf("iter %d export 1: %v", iter, err)
		}
		tokA := r1.(*tg.AuthLoginToken).Token
		r2, err := callRPC(t, gw, sWait, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
		if err != nil {
			t.Fatalf("iter %d export 2: %v", iter, err)
		}
		tokB := r2.(*tg.AuthLoginToken).Token
		r3, err := callRPC(t, gw, sWait, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
		if err != nil {
			t.Fatalf("iter %d export 3: %v", iter, err)
		}
		tokC := r3.(*tg.AuthLoginToken).Token

		// Accept the 1st token (tokA) while unaccepted tokB and tokC coexist!
		if _, err := callRPC(t, gw, sConf, &tg.AuthAcceptLoginTokenRequest{Token: tokA}); err != nil {
			t.Fatalf("iter %d accept tokA: %v", iter, err)
		}
		fin, err := callRPC(t, gw, sWait, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
		if err != nil {
			t.Fatalf("iter %d final exportLoginToken: %v", iter, err)
		}
		if _, ok := fin.(*tg.AuthLoginTokenSuccess); !ok {
			t.Fatalf("SRV-R31-09 REGRESSION: iter %d expected deterministic AuthLoginTokenSuccess, got %T", iter, fin)
		}
		// Verify ALL 3 sibling tokens were deleted!
		gw.qrLoginMu.Lock()
		for _, tk := range [][]byte{tokA, tokB, tokC} {
			if _, stillThere := gw.qrLoginTokens[hex.EncodeToString(tk)]; stillThere {
				gw.qrLoginMu.Unlock()
				t.Fatalf("SRV-R31-09 REGRESSION: sibling QR token was not cleaned after login")
			}
		}
		gw.qrLoginMu.Unlock()
	}
}

func TestRound31_MTProto_SRV06_DepartedOwner7DayGracePeriod(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93131, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 93132, "test02", "Test123456!")

	grp := &models.Group{
		GroupID:    "g_r31_mt_grace",
		Name:       "MT Grace Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: chHash}
	u2TG := gw.idMap.UserID(ctx, st, u2.UID)
	inU2 := &tg.InputUser{UserID: u2TG, AccessHash: gw.idMap.AccessHash("user", u2TG)}

	// Owner u1 leaves -> 7-day grace period!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsLeaveChannelRequest{Channel: inCh}); err != nil {
		t.Fatalf("ChannelsLeaveChannel: %v", err)
	}
	gLeft, _ := st.GetGroup(ctx, grp.GroupID)
	if gLeft == nil || gLeft.OwnerUID != u1.UID || gLeft.PendingCreatorUID != u2.UID || gLeft.IsActiveOwner(u1.UID) {
		t.Fatalf("expected 7-day pending state, got %+v", gLeft)
	}

	// Departed owner MUST be rejected on EditAdmin, EditCreator, DeleteChannel, EditBanned, and SaveWelcomeMessage!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel:     inCh,
		UserID:      inU2,
		AdminRights: tg.ChatAdminRights{ChangeInfo: true},
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SRV-R31-06 REGRESSION: departed owner EditAdmin MUST return CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		UserID:   inU2,
		Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SRV-R31-06 REGRESSION: departed owner EditCreator MUST return CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsDeleteChannelRequest{Channel: inCh}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SRV-R31-06 REGRESSION: departed owner DeleteChannel MUST return CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  &tg.InputPeerUser{UserID: u2TG, AccessHash: gw.idMap.AccessHash("user", u2TG)},
		BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SRV-R31-06 REGRESSION: departed owner EditBanned MUST return CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
		Peer:       &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		ReceiverID: &tg.InputUserEmpty{},
		Welcome:    true,
		Message:    "Departed Welcome",
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") && !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SRV-R31-06 REGRESSION: departed owner SaveWelcomeMessage MUST return 403 CHAT_ADMIN_REQUIRED/CHANNEL_PRIVATE, got %v", err)
	}
	if gw.canManageWelcomeMT(ctx, gLeft, u1) {
		t.Fatalf("SRV-R31-06 REGRESSION: canManageWelcomeMT MUST return false for departed owner")
	}

	// Rejoin restores active owner privileges!
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u1.UID})
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel:     inCh,
		UserID:      inU2,
		AdminRights: tg.ChatAdminRights{ChangeInfo: true},
	}); err != nil {
		t.Fatalf("expected rejoined owner EditAdmin to succeed, got %v", err)
	}
}

func TestRound31_MTProto_SRV10_SRV13_SRV15_SRV16_And_SavedDialogPin(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93141, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93142, "test02", "Test123456!")

	// ---- SRV-R31-16: bots.getPreviewMedias#a2a5594d ----
	pmRes, err := callRPC(t, gw, s1, &tg.BotsGetPreviewMediasRequest{Bot: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("SRV-R31-16 REGRESSION: bots.getPreviewMedias failed: %v", err)
	}
	if vec, ok := pmRes.(*tg.BotPreviewMediaVector); !ok || len(vec.Elems) != 0 {
		t.Fatalf("SRV-R31-16 REGRESSION: expected empty BotPreviewMediaVector, got %#v", pmRes)
	}

	// ---- SRV-R31-13: buildMTProtoReactionUpdate decodes custom emoji "ce:<docID>" ----
	rp := &resolvedPeer{ChannelType: models.ChannelTypePerson, TargetID: u2.UID}
	upd := gw.buildMTProtoReactionUpdate(ctx, rp, u1.UID, 42, map[string][]string{
		"ce:5432109876": {u1.UID},
		"🔥":             {u2.UID},
	}, u1.UID)
	foundCE, foundStd := false, false
	for _, rc := range upd.Reactions.Results {
		switch rx := rc.Reaction.(type) {
		case *tg.ReactionCustomEmoji:
			if rx.DocumentID == 5432109876 {
				foundCE = true
			}
		case *tg.ReactionEmoji:
			if rx.Emoticon == "🔥" {
				foundStd = true
			}
		}
	}
	if !foundCE || !foundStd {
		t.Fatalf("SRV-R31-13 REGRESSION: expected both ReactionCustomEmoji(5432109876) and ReactionEmoji(🔥), got %#v", upd.Reactions.Results)
	}

	// ---- SRV-R31-10 & SRV-R31-15: Takeout DLP (ProtectContent & active TTL) + Finish ownership ----
	protGrp := &models.Group{
		GroupID:        "g_r31_takeout_prot",
		Name:           "Protected Takeout Group",
		Kind:           models.GroupKindGroup,
		OwnerUID:       u2.UID,
		MemberUIDs:     []string{u2.UID, u1.UID},
		ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, protGrp)
	seedFile := func(fid, uploader string) int64 {
		if err := os.WriteFile(filepath.Join(gw.cfg.MediaDir, fid+".jpg"), []byte("TAKEOUT_DATA_"+fid), 0o600); err != nil {
			t.Fatalf("write %s: %v", fid, err)
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: int64(len("TAKEOUT_DATA_" + fid)), StorageKey: fid + ".jpg",
		})
		return gw.idMap.FileID(fid)
	}
	protTG := seedFile("mf_r31_to_prot", u2.UID)
	ttlTG := seedFile("mf_r31_to_ttl", u1.UID)
	normTG := seedFile("mf_r31_to_norm", u1.UID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r31_to_prot", ChannelID: protGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u2.UID, MsgType: models.MsgTypeImage, PayloadJSON: `{"type":2,"file_id":"mf_r31_to_prot"}`, CreatedAt: time.Now().UTC(),
	})
	_ = st.SetSystemKV(ctx, "ttl_media_file:mf_r31_to_ttl", u1.UID)

	toInit, err := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{Files: true})
	if err != nil {
		t.Fatalf("InitTakeoutSession: %v", err)
	}
	toID := toInit.(*tg.AccountTakeout).ID

	// (a) Protected chat media via InvokeWithTakeout(upload.getFile) -> 403 CHAT_FORWARDS_RESTRICTED!
	if _, err := callRPC(t, gw, s1, &tg.InvokeWithTakeoutRequest{
		TakeoutID: toID,
		Query: &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: protTG, AccessHash: gw.idMap.AccessHash("photo", protTG), ThumbSize: "x"},
			Offset:   0, Limit: 65536,
		},
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("SRV-R31-10 REGRESSION: Takeout upload.getFile on protected media MUST return CHAT_FORWARDS_RESTRICTED, got %v", err)
	}
	// (b) Active TTL view-once media via InvokeWithTakeout(upload.getFile) -> 403 CHAT_FORWARDS_RESTRICTED!
	if _, err := callRPC(t, gw, s1, &tg.InvokeWithTakeoutRequest{
		TakeoutID: toID,
		Query: &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: ttlTG, AccessHash: gw.idMap.AccessHash("photo", ttlTG), ThumbSize: "x"},
			Offset:   0, Limit: 65536,
		},
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("SRV-R31-10 REGRESSION: Takeout upload.getFile on active TTL media MUST return CHAT_FORWARDS_RESTRICTED, got %v", err)
	}
	// (c) Normal unprotected media via InvokeWithTakeout(upload.getFile) succeeds!
	if res, err := callRPC(t, gw, s1, &tg.InvokeWithTakeoutRequest{
		TakeoutID: toID,
		Query: &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: normTG, AccessHash: gw.idMap.AccessHash("photo", normTG), ThumbSize: "x"},
			Offset:   0, Limit: 65536,
		},
	}); err != nil {
		t.Fatalf("expected Takeout upload.getFile on normal media to succeed, got %v", err)
	} else if f, ok := res.(*tg.UploadFile); !ok || len(f.Bytes) == 0 {
		t.Fatalf("expected non-empty UploadFile, got %#v", res)
	}

	// (d) SRV-R31-15: User 2 calling InvokeWithTakeout(toID, finishTakeoutSession) MUST NOT clear User 1's takeout KV!
	_, _ = callRPC(t, gw, s2, &tg.InvokeWithTakeoutRequest{
		TakeoutID: toID,
		Query:     &tg.AccountFinishTakeoutSessionRequest{Success: true},
	})
	if rawKV, _ := st.GetSystemKV(ctx, takeoutKVKey(toID)); rawKV == "" {
		t.Fatalf("SRV-R31-15 REGRESSION: user 2 wiped user 1's takeout session KV!")
	}
	// User 1 finishing their own takeout session cleans KV cleanly.
	if _, err := callRPC(t, gw, s1, &tg.InvokeWithTakeoutRequest{
		TakeoutID: toID,
		Query:     &tg.AccountFinishTakeoutSessionRequest{Success: true},
	}); err != nil {
		t.Fatalf("u1 finishTakeoutSession: %v", err)
	}
	if rawKV, _ := st.GetSystemKV(ctx, takeoutKVKey(toID)); rawKV != "" {
		t.Fatalf("expected u1 finishTakeoutSession to clear KV, got %q", rawKV)
	}

	// ---- WEB-R31-09: MTProto Saved Dialog cross-protocol pin/unpin ("g:<gid>" <-> "c:<gid>") ----
	selfKey := auditChannelKey(u1.UID, u1.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r31_mt_saved", ChannelID: selfKey, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"saved grp","fwd_from_channel_id":"g_r31_takeout_prot"}`,
		CreatedAt:   time.Now().UTC(),
	})
	// Simulate REST pin using "g:<gid>"
	_ = st.SetSavedDialogPinned(ctx, u1.UID, "g:"+protGrp.GroupID, true)
	pinnedResp, err := callRPC(t, gw, s1, &tg.MessagesGetPinnedSavedDialogsRequest{})
	if err != nil {
		t.Fatalf("MessagesGetPinnedSavedDialogs: %v", err)
	}
	if sd, ok := pinnedResp.(*tg.MessagesSavedDialogs); !ok || len(sd.Dialogs) != 1 {
		t.Fatalf("WEB-R31-09 REGRESSION: MTProto GetPinnedSavedDialogs must recognize REST g:<gid> pin, got %#v", pinnedResp)
	}
	// MTProto unpin MUST delete BOTH "c:<gid>" and "g:<gid>"!
	chTG := gw.idMap.GroupID(ctx, st, protGrp.GroupID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleSavedDialogPinRequest{
		Pinned: false,
		Peer:   &tg.InputDialogPeer{Peer: &tg.InputPeerChannel{ChannelID: chTG, AccessHash: gw.idMap.AccessHash("channel", chTG)}},
	}); err != nil {
		t.Fatalf("ToggleSavedDialogPin unpin: %v", err)
	}
	if pinsAfter, _ := st.ListPinnedSavedDialogs(ctx, u1.UID); len(pinsAfter) != 0 {
		t.Fatalf("WEB-R31-09 REGRESSION: MTProto unpin left stale REST g:<gid> pin: %+v", pinsAfter)
	}
}

func TestRound31_R2_MTProto_NestedPollDepthFailClosedAndAIStyleTranslateToLang(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 93171, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 93172, "test02", "Test123456!")

	protGrp := &models.Group{
		GroupID: "g_r31_mt_nest_prot", Name: "MT Prot", Kind: models.GroupKindGroup,
		OwnerUID: u2.UID, MemberUIDs: []string{u2.UID, u1.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, protGrp)
	for _, fid := range []string{"mf_r31_mt_priv", "mf_r31_mt_prot", "mf_r31_mt_own"} {
		uploader := u2.UID
		if fid == "mf_r31_mt_own" {
			uploader = u1.UID
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 16, StorageKey: fid + ".jpg",
		})
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_mt_nest_prot", ChannelID: protGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u2.UID, MsgType: models.MsgTypeImage, PayloadJSON: `{"type":2,"file_id":"mf_r31_mt_prot"}`, CreatedAt: time.Now().UTC(),
	})

	wrapNested := func(layers int, fid string) string {
		b, _ := json.Marshal(map[string]any{"file_id": fid})
		cur := string(b)
		for i := 0; i < layers; i++ {
			w, _ := json.Marshal(map[string]any{"media_json": cur})
			cur = string(w)
		}
		return cur
	}

	// 1. 5-layer nested media_json wrapping victim private file -> 403 CHAT_FORBIDDEN
	p5Priv := &models.Poll{
		Options: []models.PollOption{
			{Index: 0, Text: "A", MediaJSON: wrapNested(5, "mf_r31_mt_priv")},
			{Index: 1, Text: "B"},
		},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p5Priv); !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("P0-1 REGRESSION: 5-layer private file in authorizeScheduledInlinePollMedia must fail CHAT_FORBIDDEN, got %v", err)
	}

	// 2. 5-layer nested media_json wrapping ProtectContent=true file -> 403 CHAT_FORWARDS_RESTRICTED
	p5Prot := &models.Poll{
		Options: []models.PollOption{
			{Index: 0, Text: "A", MediaJSON: wrapNested(5, "mf_r31_mt_prot")},
			{Index: 1, Text: "B"},
		},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p5Prot); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("P0-1 REGRESSION: 5-layer protected file in authorizeScheduledInlinePollMedia must fail CHAT_FORWARDS_RESTRICTED, got %v", err)
	}

	// 3. 10-layer nested media_json in BOTH Options[0].MediaJSON and OptionMetaJSON MUST fail closed with MEDIA_INVALID!
	p10Opt := &models.Poll{
		Options: []models.PollOption{
			{Index: 0, Text: "A", MediaJSON: wrapNested(10, "mf_r31_mt_priv")},
			{Index: 1, Text: "B"},
		},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p10Opt); !tgerr.Is(err, "MEDIA_INVALID") {
		t.Fatalf("P0-1 REGRESSION: 10-layer Options.MediaJSON must fail closed with MEDIA_INVALID, got %v", err)
	}
	meta10Bytes, _ := json.Marshal(map[string]any{"0": map[string]any{"media_json": wrapNested(10, "mf_r31_mt_own")}})
	p10Meta := &models.Poll{
		OptionMetaJSON: string(meta10Bytes),
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p10Meta); !tgerr.Is(err, "MEDIA_INVALID") {
		t.Fatalf("P0-1 REGRESSION: 10-layer OptionMetaJSON must fail closed with MEDIA_INVALID, got %v", err)
	}

	// 4. P2-CHAL-04: decodeStoredAIChatStyle reads translate_to_lang fallback and prefers to_lang.
	stRest, ok := gw.decodeStoredAIChatStyle(`{"translate_to_lang":"ja","proofread":true}`)
	if !ok || stRest == nil || stRest.ToLang != "ja" || !stRest.Proofread {
		t.Fatalf("P2-CHAL-04 REGRESSION: decodeStoredAIChatStyle missed translate_to_lang fallback: ok=%v st=%+v", ok, stRest)
	}
	stBoth, ok := gw.decodeStoredAIChatStyle(`{"to_lang":"en","translate_to_lang":"ja"}`)
	if !ok || stBoth == nil || stBoth.ToLang != "en" {
		t.Fatalf("P2-CHAL-04 REGRESSION: decodeStoredAIChatStyle must prefer to_lang when present: ok=%v st=%+v", ok, stBoth)
	}
}

func TestRound31_R3_P0_MTProto_ScheduledPollParserDifferentialAndCaseBypass(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 93181, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 93182, "test02", "Test123456!")

	u1OpenGrp := &models.Group{
		GroupID: "g_r31_r3_mt_u1", Name: "U1 Open", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID},
	}
	u2ProtGrp := &models.Group{
		GroupID: "g_r31_r3_mt_u2_prot", Name: "U2 Prot", Kind: models.GroupKindGroup,
		OwnerUID: u2.UID, MemberUIDs: []string{u2.UID, u1.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, u1OpenGrp)
	_ = st.CreateGroup(ctx, u2ProtGrp)

	seedMTFile := func(fid, uploader, storageKey string) {
		if storageKey == "" {
			storageKey = fid + ".jpg"
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 32, StorageKey: storageKey,
		})
	}
	seedMTFile("mf_r3_mt_priv_m1", u2.UID, "")
	seedMTFile("mf_r3_mt_priv_m2", u2.UID, "")
	seedMTFile("mf_r3_mt_priv_oss", u2.UID, "media/2027/01/mf_r3_mt_priv_oss.jpg")
	seedMTFile("mf_r3_mt_priv_case", u2.UID, "")
	seedMTFile("mf_r3_mt_e2e_priv", u2.UID, "")
	seedMTFile("mf_r3_mt_prot_e2e", u2.UID, "")
	seedMTFile("mf_r3_mt_priv_pct", u2.UID, "")
	seedMTFile("mf_r3_mt_u1_ok", u1.UID, "")
	seedMTFile("mf_r3_mt_u1_oss", u1.UID, "media/2027/01/mf_r3_mt_u1_oss.jpg")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r3_mt_prot_e2e", ChannelID: u2ProtGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u2.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r3_mt_prot_e2e"}`, CreatedAt: time.Now().UTC(),
	})

	// Baseline: u1 cannot access u2 private file, and u2 protected file is protected=true.
	if ok, _ := st.CanUserAccessMediaFile(ctx, u1.UID, "mf_r3_mt_e2e_priv"); ok {
		t.Fatalf("baseline expected u1 CanUserAccessMediaFile(mf_r3_mt_e2e_priv)=false")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, u1.UID, "mf_r3_mt_prot_e2e"); !prot {
		t.Fatalf("baseline expected u1 IsMediaFileProtectedForUser(mf_r3_mt_prot_e2e)=true")
	}

	// ---- BYPASS-M1: /prefix/api/v1/media/<fid> -> 403 CHAT_FORBIDDEN ----
	pM1 := &models.Poll{
		OptionMetaJSON: `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/media/mf_r3_mt_priv_m1\"}"}}`,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pM1); !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("BYPASS-M1 REGRESSION: expected CHAT_FORBIDDEN for prefixed /api/v1/media/ URL, got %v", err)
	}

	// ---- BYPASS-M2: /api/v1/media/<fid>/bogus -> 403 CHAT_FORBIDDEN ----
	pM2 := &models.Poll{
		OptionMetaJSON: `{"0":{"media_json":"{\"url\":\"https://x.invalid/api/v1/media/mf_r3_mt_priv_m2/bogus\"}"}}`,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pM2); !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("BYPASS-M2 REGRESSION: expected CHAT_FORBIDDEN for bogus variant URL, got %v", err)
	}

	// ---- BYPASS-M3: /oss-media/<victim_storage_key> & unknown /oss-media/ -> 403 CHAT_FORBIDDEN ----
	for _, ossURL := range []string{
		"/oss-media/media/2027/01/mf_r3_mt_priv_oss.jpg",
		"https://cdn.example/oss-media/media/2027/01/mf_r3_mt_priv_oss.jpg",
		"/oss-media/media/2027/01/unknown_key.jpg",
		"/prefix/oss-media/media/2027/01/mf_r3_mt_u1_oss.jpg",
		"/oss-%6dedia/media/2027/01/mf_r3_mt_priv_oss.jpg",
	} {
		pOSS := &models.Poll{
			Options: []models.PollOption{
				{Index: 0, Text: "A", MediaJSON: `{"url":"` + ossURL + `"}`},
				{Index: 1, Text: "B"},
			},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pOSS); !tgerr.Is(err, "CHAT_FORBIDDEN") {
			t.Fatalf("BYPASS-M3 REGRESSION: expected CHAT_FORBIDDEN for %q, got %v", ossURL, err)
		}
	}

	// ---- Dual-marker & percent-encoded /api/v1/%6dedia/ -> 403 CHAT_FORBIDDEN ----
	for _, badURL := range []string{
		"https://x.invalid/api/v1/media/mf_r3_mt_u1_ok?next=/oss-media/media/2027/01/mf_r3_mt_priv_oss.jpg",
		"/api/v1/media/mf_r3_mt_u1_ok/oss-media/media/2027/01/mf_r3_mt_u1_oss.jpg",
		"/api/v1/%6dedia/mf_r3_mt_priv_pct",
		"https://x.invalid/prefix/api/v1/%6dedia/mf_r3_mt_priv_pct",
	} {
		pDual := &models.Poll{
			Options: []models.PollOption{
				{Index: 0, Text: "A", MediaJSON: `{"url":"` + badURL + `"}`},
				{Index: 1, Text: "B"},
			},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pDual); !tgerr.Is(err, "CHAT_FORBIDDEN") {
			t.Fatalf("Dual/Pct-marker REGRESSION: expected CHAT_FORBIDDEN for %q, got %v", badURL, err)
		}
	}

	// ---- BYPASS-M4: Case-variant "Media_Json" / "MEDIA_JSON" / "File_Id" / "URL" / duplicate colliding keys ----
	m4Cases := []struct {
		name     string
		optMeta  string
		wantCode string
	}{
		{"Media_Json", `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_mt_priv_case\"}"}}`, "CHAT_FORBIDDEN"},
		{"MEDIA_JSON", `{"0":{"MEDIA_JSON":"{\"file_id\":\"mf_r3_mt_priv_case\"}"}}`, "CHAT_FORBIDDEN"},
		{"File_Id", `{"0":{"media_json":"{\"File_Id\":\"mf_r3_mt_priv_case\"}"}}`, "CHAT_FORBIDDEN"},
		{"URL_upper", `{"0":{"media_json":"{\"URL\":\"/api/v1/media/mf_r3_mt_priv_case\"}"}}`, "CHAT_FORBIDDEN"},
		{"dup_colliding", `{"0":{"media_json":"{\"file_id\":\"mf_r3_mt_u1_ok\"}","Media_Json":"{\"file_id\":\"mf_r3_mt_priv_case\"}"}}`, "CHAT_FORBIDDEN"},
		{"non_string_Media_Json", `{"0":{"Media_Json":123}}`, "MEDIA_INVALID"},
	}
	for _, tc := range m4Cases {
		p := &models.Poll{
			OptionMetaJSON: tc.optMeta,
			Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p); !tgerr.Is(err, tc.wantCode) {
			t.Fatalf("BYPASS-M4 REGRESSION (%s): expected %s, got %v", tc.name, tc.wantCode, err)
		}
	}

	// ---- BYPASS-M5a: End-to-end clonePollForNewMessage private exfil blocked ----
	for _, key := range []string{"Option_Meta_Json", "option_meta_json"} {
		payload := map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question": "M5a Exfil",
				key:        `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/media/mf_r3_mt_e2e_priv\"}"}}`,
				"options":  []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
			},
		}
		if err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, "msg_m5a_"+key, payload, true, nil); err == nil {
			t.Fatalf("BYPASS-M5a REGRESSION (%s): clonePollForNewMessage unexpectedly succeeded!", key)
		}
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, u1.UID, "mf_r3_mt_e2e_priv"); ok {
		t.Fatalf("BYPASS-M5a REGRESSION: u1 gained CanUserAccessMediaFile for mf_r3_mt_e2e_priv")
	}

	// ---- BYPASS-M5b: End-to-end clonePollForNewMessage DLP laundering blocked ----
	for _, key := range []string{"Option_Meta_Json", "option_meta_json"} {
		payload := map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question": "M5b DLP",
				key:        `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/media/mf_r3_mt_prot_e2e\"}"}}`,
				"options":  []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
			},
		}
		if err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, "msg_m5b_"+key, payload, true, nil); err == nil {
			t.Fatalf("BYPASS-M5b REGRESSION (%s): clonePollForNewMessage unexpectedly succeeded!", key)
		}
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, u1.UID, "mf_r3_mt_prot_e2e"); !prot {
		t.Fatalf("BYPASS-M5b REGRESSION: IsMediaFileProtectedForUser flipped to false for mf_r3_mt_prot_e2e")
	}

	// ---- Positive Controls: Legitimate own /api/v1/media/ and /oss-media/ MUST succeed! ----
	pOK := &models.Poll{
		OptionMetaJSON: `{"0":{"media_json":"{\"file_id\":\"mf_r3_mt_u1_ok\",\"url\":\"/api/v1/media/mf_r3_mt_u1_ok/thumb\"}"},"1":{"media_json":"{\"url\":\"/oss-media/media/2027/01/mf_r3_mt_u1_oss.jpg\"}"}}`,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pOK); err != nil {
		t.Fatalf("positive control authorizeScheduledInlinePollMedia failed: %v", err)
	}
	okPayload := map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question":         "Legit Inline Poll",
			"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r3_mt_u1_ok\",\"url\":\"/oss-media/media/2027/01/mf_r3_mt_u1_oss.jpg\"}"}}`,
			"options":          []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
		},
	}
	if err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, "msg_r3_mt_ok", okPayload, true, nil); err != nil {
		t.Fatalf("positive control clonePollForNewMessage failed: %v", err)
	}
}

func TestRound31_R4_MTProto_UnicodeSimpleFoldAndQueryPoisonURLClosure(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 93191, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 93192, "test02", "Test123456!")

	u1OpenGrp := &models.Group{
		GroupID: "g_r31_r4_mt_u1", Name: "U1 R4 Open", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID},
	}
	u2ProtGrp := &models.Group{
		GroupID: "g_r31_r4_mt_u2_prot", Name: "U2 R4 Prot", Kind: models.GroupKindGroup,
		OwnerUID: u2.UID, MemberUIDs: []string{u2.UID, u1.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, u1OpenGrp)
	_ = st.CreateGroup(ctx, u2ProtGrp)

	seedMTFile := func(fid, uploader, storageKey string) {
		if storageKey == "" {
			storageKey = fid + ".jpg"
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 32, StorageKey: storageKey,
		})
	}
	seedMTFile("mf_r4_mt_priv", u2.UID, "")
	seedMTFile("mf_r4_mt_prot", u2.UID, "")
	seedMTFile("mf_r4_mt_oss", u2.UID, "media/2027/01/mf_r4_mt_oss.jpg")
	seedMTFile("mf_r4_mt_u1_ok", u1.UID, "")
	seedMTFile("mf_r4_mt_u1_oss", u1.UID, "media/2027/01/mf_r4_mt_u1_oss.jpg")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r4_mt_prot", ChannelID: u2ProtGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u2.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r4_mt_prot"}`, CreatedAt: time.Now().UTC(),
	})

	// Baseline checks
	if ok, _ := st.CanUserAccessMediaFile(ctx, u1.UID, "mf_r4_mt_priv"); ok {
		t.Fatalf("baseline expected CanUserAccessMediaFile(mf_r4_mt_priv)=false")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, u1.UID, "mf_r4_mt_prot"); !prot {
		t.Fatalf("baseline expected IsMediaFileProtectedForUser(mf_r4_mt_prot)=true")
	}

	// ---- [P0-R3-1] Unicode SimpleFold keys in authorizeScheduledInlinePollMedia & clonePollForNewMessage ----
	for _, tc := range []struct {
		name     string
		optMeta  string
		wantCode string
	}{
		{"long_s_media_json_victim", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_mt_priv\"}"}}`, "CHAT_FORBIDDEN"},
		{"long_s_media_json_protected", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_mt_prot\"}"}}`, "CHAT_FORWARDS_RESTRICTED"},
		{"long_s_media_json_own_rejected", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_mt_u1_ok\"}"}}`, "MEDIA_INVALID"},
		{"long_s_option_meta_json", `{"0":{"option_meta_j` + "\u017f" + `on":"{\"0\":{\"file_id\":\"mf_r4_mt_priv\"}}"}}`, "CHAT_FORBIDDEN"},
		{"kelvin_link_preview_victim", `{"0":{"lin` + "\u212a" + `_preview":{"image_url":"/api/v1/media/mf_r4_mt_priv"}}}`, "CHAT_FORBIDDEN"},
		{"kelvin_link_url_rejected", `{"0":{"lin` + "\u212a" + `_url":"https://example.com"}}`, "MEDIA_INVALID"},
		{"dup_collision_long_s", `{"0":{"media_json":"{\"file_id\":\"mf_r4_mt_u1_ok\"}","media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_mt_priv\"}"}}`, "CHAT_FORBIDDEN"},
	} {
		p := &models.Poll{
			OptionMetaJSON: tc.optMeta,
			Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, p); !tgerr.Is(err, tc.wantCode) {
			t.Fatalf("P0-R3-1 REGRESSION (%s): expected %s, got %v", tc.name, tc.wantCode, err)
		}
	}

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{"clone_option_meta_long_s", map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":              "R4 Clone LongS",
				"option_meta_j\u017fon": `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_mt_priv\"}"}}`,
				"options":               []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
			},
		}},
		{"clone_options_long_s", map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":     "R4 Clone Opts LongS",
				"option\u017f": []any{map[string]any{"index": 0, "text": "A", "media_j\u017fon": `{"file_id":"mf_r4_mt_priv"}`}, map[string]any{"index": 1, "text": "B"}},
			},
		}},
	} {
		if err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, "msg_r4_"+tc.name, tc.payload, true, nil); err == nil {
			t.Fatalf("P0-R3-1 REGRESSION (%s): clonePollForNewMessage unexpectedly succeeded!", tc.name)
		}
	}

	// ---- [P0-R3-2] Query-poisoned (?x=%ZZ / #%ZZ) URLs in authorizeScheduledInlinePollMedia & clonePollForNewMessage ----
	poisonURLs := []string{
		"/api/v1/%6dedia/mf_r4_mt_priv?x=%ZZ",
		"https://x.invalid/api/v1/%6dedia/mf_r4_mt_priv?x=%ZZ",
		"https://x.invalid/prefix/api/v1/%6dedia/mf_r4_mt_priv?x=%ZZ",
		"/api/v1/%256dedia/mf_r4_mt_priv?x=%ZZ",
		"/api/v1/%6dedia/mf_r4_mt_prot?x=%ZZ",
		"https://x.invalid/api/v1/%6dedia/mf_r4_mt_prot?x=%ZZ",
		"/oss-%6dedia/media/2027/01/mf_r4_mt_oss.jpg?x=%ZZ",
		"https://x.invalid/oss-%6dedia/media/2027/01/mf_r4_mt_oss.jpg?x=%ZZ",
		"https://x.invalid/oss-%6dedia/media/2027/01/mf_r4_mt_oss.jpg#%ZZ",
		"https://x.invalid/api/v1/media/mf_r4_mt_u1_ok?next=/oss-%6dedia/media/2027/01/mf_r4_mt_oss.jpg&x=%ZZ",
	}
	for i, badURL := range poisonURLs {
		mjURL, _ := json.Marshal(map[string]any{"url": badURL})
		pURL := &models.Poll{
			Options: []models.PollOption{
				{Index: 0, Text: "A", MediaJSON: string(mjURL)},
				{Index: 1, Text: "B"},
			},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pURL); !tgerr.Is(err, "CHAT_FORBIDDEN") {
			t.Fatalf("P0-R3-2 REGRESSION (url %q): expected CHAT_FORBIDDEN, got %v", badURL, err)
		}
		// Also test via file_id field!
		mjFID, _ := json.Marshal(map[string]any{"file_id": badURL})
		pFID := &models.Poll{
			Options: []models.PollOption{{Index: 0, Text: "A", MediaJSON: string(mjFID)}, {Index: 1, Text: "B"}},
		}
		if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pFID); !tgerr.Is(err, "CHAT_FORBIDDEN") {
			t.Fatalf("P0-R3-2 REGRESSION (file_id %q): expected CHAT_FORBIDDEN, got %v", badURL, err)
		}
		metaBytes, _ := json.Marshal(map[string]any{"0": map[string]any{"media_json": string(mjURL)}})
		clonePayload := map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "R4 Clone Poison URL",
				"option_meta_json": string(metaBytes),
				"options":          []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
			},
		}
		err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, fmt.Sprintf("msg_r4_zz_%d", i), clonePayload, true, nil)
		if strings.Contains(badURL, "#%ZZ") {
			// Go url.Parse rejects invalid fragment escapes directly inside ValidateTextURLScheme (400 MESSAGE_POLL_INVALID).
			if !tgerr.Is(err, "CHAT_FORBIDDEN") && !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
				t.Fatalf("P0-R3-2 REGRESSION (clone fragment %q): expected CHAT_FORBIDDEN or MESSAGE_POLL_INVALID, got %v", badURL, err)
			}
		} else if !tgerr.Is(err, "CHAT_FORBIDDEN") {
			t.Fatalf("P0-R3-2 REGRESSION (clone %q): expected CHAT_FORBIDDEN, got %v", badURL, err)
		}
	}

	// Verify victim files remain completely inaccessible and DLP protection remains intact!
	if ok, _ := st.CanUserAccessMediaFile(ctx, u1.UID, "mf_r4_mt_priv"); ok {
		t.Fatalf("P0-R3-2 REGRESSION: u1 gained CanUserAccessMediaFile(mf_r4_mt_priv)!")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, u1.UID, "mf_r4_mt_oss"); ok {
		t.Fatalf("P0-R3-2 REGRESSION: u1 gained CanUserAccessMediaFile(mf_r4_mt_oss)!")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, u1.UID, "mf_r4_mt_prot"); !prot {
		t.Fatalf("P0-R3-2 REGRESSION: IsMediaFileProtectedForUser flipped to false for mf_r4_mt_prot!")
	}

	// ---- Positive Controls: Legitimate /api/v1/media/<own>/thumb?exp=1&sig=ok & /oss-media/<own> ----
	pOK := &models.Poll{
		OptionMetaJSON: `{"0":{"media_json":"{\"file_id\":\"mf_r4_mt_u1_ok\",\"url\":\"/api/v1/media/mf_r4_mt_u1_ok/thumb?exp=1&sig=ok\"}"},"1":{"media_json":"{\"url\":\"/oss-media/media/2027/01/mf_r4_mt_u1_oss.jpg\"}"}}`,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := gw.authorizeScheduledInlinePollMedia(ctx, u1, pOK); err != nil {
		t.Fatalf("R4 positive control authorizeScheduledInlinePollMedia failed: %v", err)
	}
	okPayload := map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question":         "R4 Legit Inline Poll",
			"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r4_mt_u1_ok\",\"url\":\"/api/v1/media/mf_r4_mt_u1_ok/thumb?exp=1&sig=ok\"}"},"1":{"media_json":"{\"url\":\"/oss-media/media/2027/01/mf_r4_mt_u1_oss.jpg\"}"}}`,
			"options":          []any{map[string]any{"index": 0, "text": "A"}, map[string]any{"index": 1, "text": "B"}},
		},
	}
	if err := gw.clonePollForNewMessage(ctx, u1, u1OpenGrp.GroupID, models.ChannelTypeGroup, "msg_r4_mt_ok", okPayload, true, nil); err != nil {
		t.Fatalf("R4 positive control clonePollForNewMessage failed: %v", err)
	}
}

func TestRound31_MediaACLCacheNoNegativeCachePoisoning(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 998101, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 998102, "test02", "Test123456!")

	grp := &models.Group{
		GroupID:    "g_r31_acl_negcache",
		Name:       "R31 ACL NegCache Group",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID},
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	const fileID = "mf_r31_welcome_acl_negcache"
	if err := st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      fileID,
		UploaderUID: u1.UID,
		MimeType:    "image/jpeg",
		SizeBytes:   128,
	}); err != nil {
		t.Fatalf("SaveMediaFile: %v", err)
	}
	if err := st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID:     grp.GroupID,
		MsgSeq:      1,
		PayloadJSON: `{"type":2,"text":"Welcome photo","file_id":"` + fileID + `"}`,
		CreatedBy:   u1.UID,
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertGroupWelcomeMessage: %v", err)
	}

	// 1. Non-member u2 probe MUST return false AND MUST NOT poison mediaACLCache with a 30s negative entry.
	if gw.canUserAccessMediaCached(ctx, u2.UID, fileID) {
		t.Fatalf("non-member u2 unexpectedly allowed access to welcome media %s", fileID)
	}
	gw.mediaACLMu.RLock()
	_, negCached := gw.mediaACLCache[u2.UID+"|"+fileID]
	gw.mediaACLMu.RUnlock()
	if negCached {
		t.Fatalf("R31-T1-17 REGRESSION: negative ACL decision was cached in mediaACLCache")
	}

	// 2. Owner invites u2 into the group -> IMMEDIATE subsequent canUserAccessMediaCached MUST return true (0 stale 30s denial!).
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	u2ID := gw.idMap.RegisterUser(u2)
	inU2 := &tg.InputUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsInviteToChannelRequest{
		Channel: inCh,
		Users:   []tg.InputUserClass{inU2},
	}); err != nil {
		t.Fatalf("ChannelsInviteToChannel: %v", err)
	}
	if !gw.canUserAccessMediaCached(ctx, u2.UID, fileID) {
		t.Fatalf("R31-T1-17 REGRESSION: freshly-joined member u2 hit stale 403/false in canUserAccessMediaCached!")
	}
	gw.mediaACLMu.RLock()
	posEntry, posCached := gw.mediaACLCache[u2.UID+"|"+fileID]
	gw.mediaACLMu.RUnlock()
	if !posCached || !posEntry.allowed {
		t.Fatalf("expected positive ACL entry cached after member access, got cached=%v entry=%+v", posCached, posEntry)
	}

	// 3. Owner kicks u2 -> invalidateMediaACLCache evicts positive entry -> immediate denial returns false.
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  &tg.InputPeerUser{UserID: u2ID, AccessHash: inU2.AccessHash},
		BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned(kick): %v", err)
	}
	if gw.canUserAccessMediaCached(ctx, u2.UID, fileID) {
		t.Fatalf("R31-T1-17 REGRESSION: kicked member u2 still allowed via stale positive mediaACLCache!")
	}
}



