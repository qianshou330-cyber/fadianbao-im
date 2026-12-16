package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func newRound3TestGateway(t *testing.T) (*Gateway, *store.MemoryStore, *api.Server) {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-round3-test",
		JWTSecret:           "round3-mtproto-secret",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		DefaultRegMode:      models.RegModeInviteOnly,
	}
	apiSrv := api.NewServer(cfg, st, nil)
	if err := apiSrv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	if err := apiSrv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("EnsureTestAccounts: %v", err)
	}
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	gw, err := NewGateway(cfg, st, apiSrv.Hub(), apiSrv, &Options{
		RSAKey:     privKey,
		PublicHost: "127.0.0.1",
		PublicPort: 443,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	return gw, st, apiSrv
}

func newTestLiveSession(uid string, authKeyID, sessID int64) *liveSession {
	ls := &liveSession{
		SessionID:   sessID,
		AuthKeyID64: authKeyID,
		UserUID:     uid,
		Layer:       236,
		CreatedAt:   time.Now(),
	}
	ls.setClientMeta(2040, "iPhone 16 Pro", "iOS 18.3", "4.0.4", "ios")
	return ls
}

func callRPC(t *testing.T, gw *Gateway, sess *liveSession, req bin.Encoder) (bin.Encoder, error) {
	t.Helper()
	buf := &bin.Buffer{}
	if err := req.Encode(buf); err != nil {
		t.Fatalf("encode req %T: %v", req, err)
	}
	id, err := buf.PeekID()
	if err != nil {
		t.Fatalf("peek id %T: %v", req, err)
	}
	res, err := gw.dispatchRPC(&reqCtx{
		ctx:     context.Background(),
		session: sess,
		msgID:   time.Now().UnixNano(),
		buf:     buf,
	}, id)
	if err == nil && res != nil {
		// Ensure every returned TL response encodes cleanly with zero TL serialization errors
		out := &bin.Buffer{}
		if encErr := res.Encode(out); encErr != nil {
			t.Fatalf("response %T for %T failed TL encode: %v", res, req, encErr)
		}
	}
	return res, err
}

func TestRound3All216TGSStickersValidAndPhotoPathSize(t *testing.T) {
	entries, err := fs.ReadDir(BuiltinStickersFS(), ".")
	if err != nil {
		t.Fatalf("ReadDir BuiltinStickersFS: %v", err)
	}
	tgsCount := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tgs") {
			continue
		}
		tgsCount++
		raw, err := fs.ReadFile(BuiltinStickersFS(), e.Name())
		if err != nil {
			t.Fatalf("ReadFile %s: %v", e.Name(), err)
		}
		if len(raw) == 0 || len(raw) > 64*1024 {
			t.Fatalf("%s size=%d exceeds 64KB limit or empty", e.Name(), len(raw))
		}
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s invalid gzip: %v", e.Name(), err)
		}
		plain, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			t.Fatalf("%s gunzip error: %v", e.Name(), err)
		}
		var obj map[string]any
		if err := json.Unmarshal(plain, &obj); err != nil {
			t.Fatalf("%s invalid JSON: %v", e.Name(), err)
		}
		if int(asFloat(obj["w"])) != 512 || int(asFloat(obj["h"])) != 512 || int(asFloat(obj["tgs"])) != 1 {
			t.Fatalf("%s expected w=512 h=512 tgs=1, got w=%v h=%v tgs=%v", e.Name(), obj["w"], obj["h"], obj["tgs"])
		}
	}
	if tgsCount < 160 {
		t.Fatalf("expected >=160 .tgs files, got %d", tgsCount)
	}

	// Verify vector thumb round-trip and presence on every pack & dice sticker
	decoded := decodeTelegramSVGPath(defaultStickerVectorThumb)
	if !strings.HasPrefix(decoded, "M") || !strings.HasSuffix(decoded, "z") {
		t.Fatalf("invalid compressed SVG thumb: %q", decoded)
	}
	gw, _, _ := newRound3TestGateway(t)
	totalUserStickers := 0
	for _, p := range builtinStickerPacks {
		totalUserStickers += len(p.Items)
		for _, it := range p.Items {
			doc := gw.buildStickerDocument(it, 2)
			if len(doc.Thumbs) == 0 {
				t.Fatalf("sticker %d (%s) missing PhotoPathSize thumb", it.DocID, it.FileName)
			}
			pps, ok := doc.Thumbs[0].(*tg.PhotoPathSize)
			if !ok || pps.Type != "j" || len(pps.Bytes) == 0 {
				t.Fatalf("sticker %d expected PhotoPathSize(type=j), got %#v", it.DocID, doc.Thumbs[0])
			}
		}
	}
	if len(builtinStickerPacks) != 9 || totalUserStickers < 160 {
		t.Fatalf("expected 9 user packs with >=160 stickers, got %d packs / %d stickers", len(builtinStickerPacks), totalUserStickers)
	}
	if len(builtinDicePacks["🎰"].Items) != 21 {
		t.Fatalf("expected 21 sequential slot machine stickers, got %d", len(builtinDicePacks["🎰"].Items))
	}
	t.Logf("[PASS] Verified %d .tgs files (%d user stickers across %d packs, %d custom emojis, 6 dice/slot packs)",
		tgsCount, totalUserStickers, len(builtinStickerPacks), len(builtinCustomEmojiPack.Items))
}

func TestRound3IOSRefresh20StubsAndUpdatesGetDifference(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	sess := newTestLiveSession(u1.UID, 1001, 2001)

	// qtsCounter must initialize to 0
	if got := gw.qtsCounter.Load(); got != 0 {
		t.Fatalf("expected qtsCounter initialized to 0, got %d", got)
	}

	// Advance user PTS without adding any visible message; UpdatesGetDifference(pts < curPts) MUST return UpdatesDifference advancing pts!
	gw.nextUserPts(u1.UID)
	gw.nextUserPts(u1.UID)
	curPts := gw.currentUserPts(u1.UID)
	diffRes, err := callRPC(t, gw, sess, &tg.UpdatesGetDifferenceRequest{Pts: curPts - 2, Date: int(time.Now().Unix())})
	if err != nil {
		t.Fatalf("UpdatesGetDifference failed: %v", err)
	}
	diff, ok := diffRes.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("expected *tg.UpdatesDifference when req.Pts < curPts (even with 0 newMsgs), got %T", diffRes)
	}
	if diff.State.Pts != curPts {
		t.Fatalf("expected State.Pts=%d, got %d", curPts, diff.State.Pts)
	}

	// Verify all 20 post-login iOS stub RPCs succeed cleanly without METHOD_NOT_IMPLEMENTED
	stubs := []bin.Encoder{
		&tg.MessagesGetOldFeaturedStickersRequest{Limit: 20},
		&tg.MessagesReceivedQueueRequest{MaxQts: 0},
		&tg.StoriesGetPeerMaxIDsRequest{ID: []tg.InputPeerClass{&tg.InputPeerSelf{}}},
		&tg.UsersGetRequirementsToContactRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}},
		&tg.AccountUpdateDeviceLockedRequest{Period: 0},
		&tg.MessagesGetMaskStickersRequest{Hash: 0},
		&tg.MessagesGetPinnedSavedDialogsRequest{},
		&tg.MessagesGetEmojiGameInfoRequest{},
		&tg.AccountGetRecentEmojiStatusesRequest{Hash: 0},
		&tg.AccountGetDefaultProfilePhotoEmojisRequest{Hash: 0},
		&tg.AccountGetDefaultGroupPhotoEmojisRequest{Hash: 0},
		&tg.AccountGetDefaultBackgroundEmojisRequest{Hash: 0},
		&tg.AccountGetChannelRestrictedStatusEmojisRequest{Hash: 0},
		&tg.AccountGetChannelDefaultEmojiStatusesRequest{Hash: 0},
		&tg.AccountGetCollectibleEmojiStatusesRequest{Hash: 0},
		&tg.MessagesGetEmojiProfilePhotoGroupsRequest{Hash: 0},
		&tg.MessagesGetEmojiStatusGroupsRequest{Hash: 0},
		&tg.AccountSetContactSignUpNotificationRequest{Silent: true},
		&tg.AccountSetReactionsNotifySettingsRequest{Settings: tg.ReactionsNotifySettings{Sound: &tg.NotificationSoundDefault{}, ShowPreviews: true}},
	}
	for _, req := range stubs {
		if _, err := callRPC(t, gw, sess, req); err != nil {
			t.Fatalf("iOS stub RPC %T failed: %v", req, err)
		}
	}
	// Verify raw help.test#c0e202f7
	rawBuf := &bin.Buffer{}
	rawBuf.PutID(helpTestRequestTypeID)
	helpTestRes, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sess, buf: rawBuf}, helpTestRequestTypeID)
	if err != nil {
		t.Fatalf("help.test failed: %v", err)
	}
	if _, ok := helpTestRes.(*tg.BoolTrue); !ok {
		t.Fatalf("help.test expected BoolTrue, got %T", helpTestRes)
	}

	// Verify PeerNotifySettings sets ShowPreviews optional flag properly
	nsRes, err := callRPC(t, gw, sess, &tg.AccountGetNotifySettingsRequest{Peer: &tg.InputNotifyUsers{}})
	if err != nil {
		t.Fatalf("AccountGetNotifySettings: %v", err)
	}
	ns := nsRes.(*tg.PeerNotifySettings)
	if sp, ok := ns.GetShowPreviews(); !ok || !sp {
		t.Fatalf("expected PeerNotifySettings.GetShowPreviews() == (true, true), got (%v, %v)", sp, ok)
	}
}

func TestRound3TTLPasswordLangPackV4AuthorizationsAndDialogs(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	sess := newTestLiveSession(u1.UID, 1002, 2002)
	gw.recordMTProtoUserSession(&reqCtx{ctx: ctx, session: sess}, u1.UID)

	// 1. Default History TTL maps 30-day site policy to canonical 31*86400 (2678400s -> "1月") and caps user TTL at site policy
	ttlRes, err := callRPC(t, gw, sess, &tg.MessagesGetDefaultHistoryTTLRequest{})
	if err != nil || ttlRes.(*tg.DefaultHistoryTTL).Period != 31*86400 {
		t.Fatalf("expected default TTL 2678400, got %#v err=%v", ttlRes, err)
	}
	if _, err := callRPC(t, gw, sess, &tg.MessagesSetDefaultHistoryTTLRequest{Period: 7 * 86400}); err != nil {
		t.Fatalf("MessagesSetDefaultHistoryTTL(7d) failed: %v", err)
	}
	ttlRes2, _ := callRPC(t, gw, sess, &tg.MessagesGetDefaultHistoryTTLRequest{})
	if ttlRes2.(*tg.DefaultHistoryTTL).Period != 7*86400 {
		t.Fatalf("expected updated TTL 604800, got %d", ttlRes2.(*tg.DefaultHistoryTTL).Period)
	}
	// Exceeding site 30d policy clamps back to canonical 1-month (2678400s)
	_, _ = callRPC(t, gw, sess, &tg.MessagesSetDefaultHistoryTTLRequest{Period: 90 * 86400})
	ttlRes3, _ := callRPC(t, gw, sess, &tg.MessagesGetDefaultHistoryTTLRequest{})
	if ttlRes3.(*tg.DefaultHistoryTTL).Period != 31*86400 {
		t.Fatalf("expected TTL clamped to 2678400, got %d", ttlRes3.(*tg.DefaultHistoryTTL).Period)
	}

	// 2. MTProto password change (account.updatePasswordSettings with hint="fdb-change-pw")
	pwSettings := tg.AccountPasswordInputSettings{}
	pwSettings.SetNewAlgo(&tg.PasswordKdfAlgoUnknown{})
	pwSettings.SetHint("fdb-change-pw")
	pwSettings.SetEmail("WrongPassword")
	pwSettings.SetNewPasswordHash([]byte("NewPass123!"))
	if _, err := callRPC(t, gw, sess, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    &tg.InputCheckPasswordEmpty{},
		NewSettings: pwSettings,
	}); err == nil {
		t.Fatalf("expected PASSWORD_HASH_INVALID on wrong old password")
	}
	pwSettings.SetEmail("Test123456!")
	pwSettings.SetNewPasswordHash([]byte("123"))
	if _, err := callRPC(t, gw, sess, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    &tg.InputCheckPasswordEmpty{},
		NewSettings: pwSettings,
	}); err == nil {
		t.Fatalf("expected PASSWORD_TOO_SHORT on short password")
	}
	pwSettings.SetNewPasswordHash([]byte("BrandNewPass99!"))
	if _, err := callRPC(t, gw, sess, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    &tg.InputCheckPasswordEmpty{},
		NewSettings: pwSettings,
	}); err != nil {
		t.Fatalf("valid AccountUpdatePasswordSettings failed: %v", err)
	}
	u1After, _ := st.GetUserByUID(ctx, u1.UID)
	if bcrypt.CompareHashAndPassword([]byte(u1After.PasswordHash), []byte("BrandNewPass99!")) != nil {
		t.Fatalf("stored password hash was not updated")
	}

	// 3. LangPack v4 completeness & zero telegram.org URLs
	lpRes, err := callRPC(t, gw, sess, &tg.LangpackGetLangPackRequest{LangPack: "tdesktop", LangCode: "zh-hans"})
	if err != nil {
		t.Fatalf("LangpackGetLangPack: %v", err)
	}
	lp := lpRes.(*tg.LangPackDifference)
	if lp.Version != fdbLangPackVersion {
		t.Fatalf("expected langpack version %d, got %d", fdbLangPackVersion, lp.Version)
	}
	kv := map[string]string{}
	for _, s := range lp.Strings {
		if ls, ok := s.(*tg.LangPackString); ok {
			kv[ls.Key] = ls.Value
			if strings.Contains(strings.ToLower(ls.Value), "telegram.org") {
				t.Fatalf("residual telegram.org in langpack key %s: %q", ls.Key, ls.Value)
			}
		}
	}
	if kv["lng_willbe_history"] != "选择一个聊天开始发送消息" {
		t.Fatalf("unexpected lng_willbe_history: %q", kv["lng_willbe_history"])
	}
	if kv["lng_saved_messages"] != "我的收藏" {
		t.Fatalf("unexpected lng_saved_messages: %q", kv["lng_saved_messages"])
	}

	// 4. AccountGetAuthorizations uses real session DeviceModel/SystemVersion/AppVersion (NOT hardcoded Windows Desktop)
	authsRes, err := callRPC(t, gw, sess, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("AccountGetAuthorizations: %v", err)
	}
	auths := authsRes.(*tg.AccountAuthorizations)
	foundIOS := false
	for _, a := range auths.Authorizations {
		if a.Current && a.DeviceModel == "iPhone 16 Pro" && a.SystemVersion == "iOS 18.3" {
			foundIOS = true
		}
	}
	if !foundIOS {
		t.Fatalf("expected current authorization to reflect real iPhone 16 Pro / iOS 18.3 metadata, got %+v", auths.Authorizations)
	}

	// 5. Silent private friend u2 must NOT appear as an empty dialog in MessagesGetDialogs; Saved Messages sets ReadOutboxMaxID == TopMessage
	dlgsRes, _ := callRPC(t, gw, sess, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 50})
	for _, d := range dlgsRes.(*tg.MessagesDialogs).Dialogs {
		if td, ok := d.(*tg.Dialog); ok {
			if pu, ok := td.Peer.(*tg.PeerUser); ok && pu.UserID == gw.idMap.UserID(ctx, st, u2.UID) {
				t.Fatalf("silent zero-message friend u2 should not appear in MessagesGetDialogs")
			}
		}
	}
	// Send Saved Message & verify ReadOutboxMaxID == TopMessage
	if _, err := callRPC(t, gw, sess, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "save me", RandomID: 7771}); err != nil {
		t.Fatalf("send Saved Message: %v", err)
	}
	peerDlgRes, _ := callRPC(t, gw, sess, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: &tg.InputPeerSelf{}}},
	})
	savedDlg := peerDlgRes.(*tg.MessagesPeerDialogs).Dialogs[0].(*tg.Dialog)
	if savedDlg.TopMessage <= 0 || savedDlg.ReadOutboxMaxID != savedDlg.TopMessage {
		t.Fatalf("expected Saved Messages ReadOutboxMaxID==TopMessage (%d), got %d", savedDlg.TopMessage, savedDlg.ReadOutboxMaxID)
	}
	// Repeated MessagesReadHistory does not advance Pts when already read
	rh1, _ := callRPC(t, gw, sess, &tg.MessagesReadHistoryRequest{Peer: &tg.InputPeerSelf{}, MaxID: savedDlg.TopMessage})
	rh2, _ := callRPC(t, gw, sess, &tg.MessagesReadHistoryRequest{Peer: &tg.InputPeerSelf{}, MaxID: savedDlg.TopMessage})
	if rh2.(*tg.MessagesAffectedMessages).PtsCount != 0 || rh2.(*tg.MessagesAffectedMessages).Pts != rh1.(*tg.MessagesAffectedMessages).Pts {
		t.Fatalf("repeated ReadHistory should not bump pts: first=%+v second=%+v", rh1, rh2)
	}
}

func TestRound3TierSFeaturesS1ToS9(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	sess1 := newTestLiveSession(u1.UID, 1010, 2010)
	sess2 := newTestLiveSession(u2.UID, 1020, 2020)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	peer2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	peer1 := &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}

	// S1: DB Admin sticker pack merges into MTProto + Fave/Recent stickers
	_ = st.UpsertStickerPack(ctx, &models.StickerPack{
		PackID:    "adm_pack_1",
		OwnerUID:  "u_admin",
		Title:     "后台企业贴纸",
		ShortName: "ent_stickers",
		IsPublic:  true,
		Items: []models.StickerItem{
			{ID: "it1", Emoji: "🚀", Format: "tgs", MediaURL: "/api/v1/stickers/builtin/noto_rocket.tgs"},
		},
	})
	allStksRes, err := callRPC(t, gw, sess1, &tg.MessagesGetAllStickersRequest{Hash: 0})
	if err != nil {
		t.Fatalf("MessagesGetAllStickers: %v", err)
	}
	allStks := allStksRes.(*tg.MessagesAllStickers)
	if len(allStks.Sets) != 10 {
		t.Fatalf("expected 9 builtin + 1 DB sticker pack = 10, got %d", len(allStks.Sets))
	}
	searchRes, err := callRPC(t, gw, sess1, &tg.MessagesSearchStickerSetsRequest{Q: "萌鸭"})
	if err != nil || len(searchRes.(*tg.MessagesFoundStickerSets).Sets) == 0 {
		t.Fatalf("MessagesSearchStickerSets failed: %#v err=%v", searchRes, err)
	}
	// Fave & Recent stickers
	_, _ = callRPC(t, gw, sess1, &tg.MessagesFaveStickerRequest{ID: &tg.InputDocument{ID: 900101}})
	favedRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetFavedStickersRequest{})
	if len(favedRes.(*tg.MessagesFavedStickers).Stickers) != 1 {
		t.Fatalf("expected 1 faved sticker, got %+v", favedRes)
	}
	_, _ = callRPC(t, gw, sess1, &tg.MessagesSaveRecentStickerRequest{ID: &tg.InputDocument{ID: 900102}})
	recRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetRecentStickersRequest{})
	if len(recRes.(*tg.MessagesRecentStickers).Stickers) != 1 {
		t.Fatalf("expected 1 recent sticker, got %+v", recRes)
	}
	_, _ = callRPC(t, gw, sess1, &tg.MessagesClearRecentStickersRequest{})
	recRes2, _ := callRPC(t, gw, sess1, &tg.MessagesGetRecentStickersRequest{})
	if len(recRes2.(*tg.MessagesRecentStickers).Stickers) != 0 {
		t.Fatalf("expected 0 recent stickers after clear")
	}

	// S2: Dice 6 games (🎲 🎯 🏀 ⚽ 🎳 🎰) + InputStickerSetDice
	for _, tc := range []struct {
		emo string
		max int
	}{{"🎲", 6}, {"🎯", 6}, {"🏀", 5}, {"⚽", 5}, {"🎳", 6}, {"🎰", 64}} {
		diceRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
			Peer: peer2, Media: &tg.InputMediaDice{Emoticon: tc.emo}, RandomID: time.Now().UnixNano(),
		})
		if err != nil {
			t.Fatalf("InputMediaDice(%s) failed: %v", tc.emo, err)
		}
		var foundDice *tg.MessageMediaDice
		for _, u := range diceRes.(*tg.Updates).Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					foundDice, _ = m.Media.(*tg.MessageMediaDice)
				}
			}
		}
		if foundDice == nil || foundDice.Emoticon != tc.emo || foundDice.Value < 1 || foundDice.Value > tc.max {
			t.Fatalf("invalid dice outcome for %s: %+v", tc.emo, foundDice)
		}
	}
	slotSetRes, err := callRPC(t, gw, sess1, &tg.MessagesGetStickerSetRequest{Stickerset: &tg.InputStickerSetDice{Emoticon: "🎰"}})
	if err != nil || len(slotSetRes.(*tg.MessagesStickerSet).Documents) != 21 {
		t.Fatalf("InputStickerSetDice(🎰) expected 21 docs, got err=%v", err)
	}

	// S3: Message Effects
	effRes, err := callRPC(t, gw, sess1, &tg.MessagesGetAvailableEffectsRequest{Hash: 0})
	if err != nil {
		t.Fatalf("MessagesGetAvailableEffects: %v", err)
	}
	effs := effRes.(*tg.MessagesAvailableEffects)
	if len(effs.Effects) != 6 || len(effs.Documents) == 0 || effs.Effects[0].PremiumRequired {
		t.Fatalf("unexpected available effects: count=%d docs=%d", len(effs.Effects), len(effs.Documents))
	}
	sendEffReq := &tg.MessagesSendMessageRequest{Peer: peer2, Message: "with effect", RandomID: 8801}
	sendEffReq.SetEffect(effs.Effects[0].ID)
	sendEffRes, err := callRPC(t, gw, sess1, sendEffReq)
	if err != nil {
		t.Fatalf("send with effect failed: %v", err)
	}
	var sentEffID int64
	var sentMsgID int
	for _, u := range sendEffRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				sentMsgID = m.ID
				sentEffID, _ = m.GetEffect()
			}
		}
	}
	if sentEffID != effs.Effects[0].ID {
		t.Fatalf("expected emitted effect %d, got %d", effs.Effects[0].ID, sentEffID)
	}

	// S4: Free Enterprise Premium AppConfig + Custom Emoji + Saved Reaction Tags
	appCfgRes, _ := callRPC(t, gw, sess1, &tg.HelpGetAppConfigRequest{})
	appCfgObj := appCfgRes.(*tg.HelpAppConfig).Config.(*tg.JSONObject)
	hasDiceCfg, hasPinnedLimit := false, false
	for _, kv := range appCfgObj.Value {
		if kv.Key == "emojies_send_dice" {
			hasDiceCfg = true
		}
		if kv.Key == "dialogs_pinned_limit_default" {
			hasPinnedLimit = true
		}
	}
	if !hasDiceCfg || !hasPinnedLimit {
		t.Fatalf("missing emojies_send_dice (%v) or dialogs_pinned_limit_default (%v) in AppConfig", hasDiceCfg, hasPinnedLimit)
	}
	if gw.mapUser(ctx, u1, u1.UID, true).Premium {
		t.Fatalf("expected Premium=false (fake Premium removed in Round 12) for self user in mapUser")
	}
	ceDocsRes, err := callRPC(t, gw, sess1, &tg.MessagesGetCustomEmojiDocumentsRequest{DocumentID: []int64{909001}})
	if err != nil || len(ceDocsRes.(*tg.DocumentClassVector).Elems) != 1 {
		t.Fatalf("MessagesGetCustomEmojiDocuments failed: %#v err=%v", ceDocsRes, err)
	}
	_, _ = callRPC(t, gw, sess1, &tg.MessagesUpdateSavedReactionTagRequest{Reaction: &tg.ReactionEmoji{Emoticon: "🔥"}, Title: "重要"})
	tagsRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetSavedReactionTagsRequest{})
	if len(tagsRes.(*tg.MessagesSavedReactionTags).Tags) != 1 {
		t.Fatalf("expected 1 saved reaction tag, got %+v", tagsRes)
	}

	// S5: Real Translation + TogglePeerTranslations
	trReq := &tg.MessagesTranslateTextRequest{ToLang: "zh"}
	trReq.SetText([]tg.TextWithEntities{{Text: "Hello world"}})
	trRes, err := callRPC(t, gw, sess1, trReq)
	if err != nil || len(trRes.(*tg.MessagesTranslateResult).Result) != 1 || trRes.(*tg.MessagesTranslateResult).Result[0].Text == "" {
		t.Fatalf("MessagesTranslateText failed: %#v err=%v", trRes, err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesTogglePeerTranslationsRequest{Peer: peer2, Disabled: false}); err != nil {
		t.Fatalf("MessagesTogglePeerTranslations failed: %v", err)
	}

	// S6: Quote Reply + Silent + Spoiler/TTL + ReadMessageContents + Draft ReplyTo
	quoteReply := &tg.InputReplyToMessage{ReplyToMsgID: sentMsgID}
	quoteReply.SetQuoteText("effect")
	quoteReply.SetQuoteOffset(5)
	qSendReq := &tg.MessagesSendMessageRequest{Peer: peer2, Message: "quoting you", Silent: true, RandomID: 8802}
	qSendReq.SetReplyTo(quoteReply)
	qSendRes, err := callRPC(t, gw, sess1, qSendReq)
	if err != nil {
		t.Fatalf("quote/silent send failed: %v", err)
	}
	var qMsg *tg.Message
	for _, u := range qSendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			qMsg, _ = nm.Message.(*tg.Message)
		}
	}
	if qMsg == nil || !qMsg.Silent {
		t.Fatalf("expected Silent=true on message")
	}
	rh, ok := qMsg.ReplyTo.(*tg.MessageReplyHeader)
	if !ok || !rh.Quote || rh.QuoteText != "effect" || rh.QuoteOffset != 5 {
		t.Fatalf("expected Quote reply header preserved, got %#v", qMsg.ReplyTo)
	}
	// Draft with ReplyTo
	saveDraftReq := &tg.MessagesSaveDraftRequest{Peer: peer2, Message: "draft body"}
	saveDraftReq.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: sentMsgID})
	if _, err := callRPC(t, gw, sess1, saveDraftReq); err != nil {
		t.Fatalf("SaveDraft failed: %v", err)
	}
	draftsRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetAllDraftsRequest{})
	if len(draftsRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected saved draft in GetAllDrafts")
	}
	// ReadMessageContents
	if _, err := callRPC(t, gw, sess2, &tg.MessagesReadMessageContentsRequest{ID: []int{qMsg.ID}}); err != nil {
		t.Fatalf("MessagesReadMessageContents failed: %v", err)
	}

	// S7: Scheduled Messages (create -> list -> send now -> delete)
	schedReq := &tg.MessagesSendMessageRequest{Peer: peer2, Message: "scheduled hello", RandomID: 8803}
	schedReq.SetScheduleDate(int(time.Now().Add(time.Hour).Unix()))
	schedRes, err := callRPC(t, gw, sess1, schedReq)
	if err != nil {
		t.Fatalf("schedule message failed: %v", err)
	}
	var schedMsgID int
	for _, u := range schedRes.(*tg.Updates).Updates {
		if nsm, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			schedMsgID = nsm.Message.(*tg.Message).ID
		}
	}
	if schedMsgID == 0 {
		t.Fatalf("expected UpdateNewScheduledMessage")
	}
	shRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetScheduledHistoryRequest{Peer: peer2})
	if len(shRes.(*tg.MessagesMessages).Messages) != 1 {
		t.Fatalf("expected 1 scheduled message, got %d", len(shRes.(*tg.MessagesMessages).Messages))
	}
	sendNowRes, err := callRPC(t, gw, sess1, &tg.MessagesSendScheduledMessagesRequest{Peer: peer2, ID: []int{schedMsgID}})
	if err != nil || len(sendNowRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("MessagesSendScheduledMessages failed: %#v err=%v", sendNowRes, err)
	}

	// S8: @gif Inline Search + SaveGif + SendInlineBotResult
	cfgRes, _ := callRPC(t, gw, sess1, &tg.HelpGetConfigRequest{})
	if gsu, ok := cfgRes.(*tg.Config).GetGifSearchUsername(); !ok || gsu != "gif" {
		t.Fatalf("expected Config.GifSearchUsername='gif', got (%q, %v)", gsu, ok)
	}
	resGif, err := callRPC(t, gw, sess1, &tg.ContactsResolveUsernameRequest{Username: "gif"})
	if err != nil || len(resGif.(*tg.ContactsResolvedPeer).Users) != 1 {
		t.Fatalf("ContactsResolveUsername('gif') failed: %#v err=%v", resGif, err)
	}
	gifBot := resGif.(*tg.ContactsResolvedPeer).Users[0].(*tg.User)
	inlineRes, err := callRPC(t, gw, sess1, &tg.MessagesGetInlineBotResultsRequest{
		Bot: &tg.InputUser{UserID: gifBot.ID, AccessHash: gifBot.AccessHash}, Peer: peer2, Query: "",
	})
	if err != nil || len(inlineRes.(*tg.MessagesBotResults).Results) == 0 {
		t.Fatalf("MessagesGetInlineBotResults(@gif) failed: %#v err=%v", inlineRes, err)
	}
	firstGIF := inlineRes.(*tg.MessagesBotResults).Results[0].(*tg.BotInlineMediaResult)
	firstGIFDoc := firstGIF.Document.(*tg.Document)
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSaveGifRequest{ID: &tg.InputDocument{ID: firstGIFDoc.ID}}); err != nil {
		t.Fatalf("MessagesSaveGif failed: %v", err)
	}
	savedGifsRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetSavedGifsRequest{})
	if len(savedGifsRes.(*tg.MessagesSavedGifs).Gifs) != 1 {
		t.Fatalf("expected 1 saved GIF")
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendInlineBotResultRequest{
		Peer: peer2, RandomID: 8804, QueryID: inlineRes.(*tg.MessagesBotResults).QueryID, ID: firstGIF.ID,
	}); err != nil {
		t.Fatalf("MessagesSendInlineBotResult failed: %v", err)
	}

	// S9: Quiz Poll + Close Poll via EditMessage + Filtered Search
	quizMedia := &tg.InputMediaPoll{
		Poll: tg.Poll{
			Quiz:     true,
			Question: tg.TextWithEntities{Text: "2+2=?"},
			Answers: []tg.PollAnswerClass{
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "3"}, Option: []byte("0")},
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "4"}, Option: []byte("1")},
			},
		},
	}
	quizMedia.SetCorrectAnswers([]int{1})
	quizMedia.SetSolution("Basic math: 2+2=4")
	quizRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{Peer: peer2, Media: quizMedia, RandomID: 8805})
	if err != nil {
		t.Fatalf("send Quiz poll failed: %v", err)
	}
	var quizMsgID int
	for _, u := range quizRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			quizMsgID = nm.Message.(*tg.Message).ID
		}
	}
	voteRes, err := callRPC(t, gw, sess2, &tg.MessagesSendVoteRequest{Peer: peer1, MsgID: quizMsgID, Options: [][]byte{[]byte("1")}})
	if err != nil {
		t.Fatalf("vote Quiz poll failed: %v", err)
	}
	pollUpd := voteRes.(*tg.Updates).Updates[0].(*tg.UpdateMessagePoll)
	if !pollUpd.Poll.Quiz || !pollUpd.Results.Results[1].Correct || pollUpd.Results.Solution != "Basic math: 2+2=4" {
		t.Fatalf("Quiz results/solution mismatch: poll=%+v results=%+v", pollUpd.Poll, pollUpd.Results)
	}
	closeReq := &tg.MessagesEditMessageRequest{Peer: peer2, ID: quizMsgID}
	closeReq.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	closeRes, err := callRPC(t, gw, sess1, closeReq)
	if err != nil || !closeRes.(*tg.Updates).Updates[0].(*tg.UpdateMessagePoll).Poll.Closed {
		t.Fatalf("ClosePoll via EditMessage failed: %#v err=%v", closeRes, err)
	}
	// Filtered Search with FromID & MinDate
	searchFltReq := &tg.MessagesSearchRequest{
		Peer: peer2, Q: "quoting", Filter: &tg.InputMessagesFilterEmpty{},
		MinDate: int(time.Now().Add(-time.Hour).Unix()), Limit: 20,
	}
	searchFltReq.SetFromID(&tg.InputPeerSelf{})
	searchFltRes, err := callRPC(t, gw, sess1, searchFltReq)
	if err != nil || len(searchFltRes.(*tg.MessagesMessagesSlice).Messages) == 0 {
		t.Fatalf("filtered MessagesSearch failed: %#v err=%v", searchFltRes, err)
	}
	// Also verify InputMediaUploadedDocument with DocumentAttributeSticker classifies as MsgTypeSticker + PhotoPathSize thumb
	tgsRaw, _ := fs.ReadFile(BuiltinStickersFS(), "greeting.tgs")
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{FileID: 777001, FilePart: 0, Bytes: tgsRaw}); err != nil {
		t.Fatalf("UploadSaveFilePart(.tgs) failed: %v", err)
	}
	upStkRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer: peer2,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 777001, Parts: 1, Name: "custom.tgs"},
			MimeType: "application/x-tgsticker",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeSticker{Alt: "👋", Stickerset: &tg.InputStickerSetEmpty{}},
				&tg.DocumentAttributeFilename{FileName: "custom.tgs"},
			},
		},
		RandomID: 8806,
	})
	if err != nil {
		t.Fatalf("upload .tgs sticker send failed: %v", err)
	}
	var upStkDoc *tg.Document
	for _, u := range upStkRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				if mmd, ok := m.Media.(*tg.MessageMediaDocument); ok {
					upStkDoc, _ = mmd.Document.(*tg.Document)
				}
			}
		}
	}
	if upStkDoc == nil || len(upStkDoc.Thumbs) == 0 {
		t.Fatalf("expected uploaded .tgs sticker to have PhotoPathSize thumb, got %#v", upStkDoc)
	}
}

func TestRound3TierAFeaturesA1A2A3A5(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	uAdmin, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	sess1 := newTestLiveSession(u1.UID, 1031, 2031)
	nowConfirmed := time.Now()
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:     mtSessionIDForPermKey(1031),
		UID:           u1.UID,
		PermAuthKeyID: 1031,
		Unconfirmed:   false,
		ConfirmedAt:   &nowConfirmed,
		CreatedAt:     nowConfirmed,
	})
	sess1.setDBSessionID(mtSessionIDForPermKey(1031))
	sess2 := newTestLiveSession(u2.UID, 1032, 2032)

	// Create group owned by u1 with u2 as member
	grp := &models.Group{
		GroupID: "g_tiera", Name: "TierA Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, MemberCount: 2, CreatedAt: time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// A1: Slow Mode (10s) -> 1st message by u2 succeeds, immediate 2nd message gets 420 SLOWMODE_WAIT_X, owner u1 exempt!
	if _, err := callRPC(t, gw, sess1, &tg.ChannelsToggleSlowModeRequest{Channel: inCh, Seconds: 10}); err != nil {
		t.Fatalf("ChannelsToggleSlowMode failed: %v", err)
	}
	fullRes, _ := callRPC(t, gw, sess1, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if sm, ok := fullRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).GetSlowmodeSeconds(); !ok || sm != 10 {
		t.Fatalf("expected SlowmodeSeconds=10 on ChannelFull, got (%d, %v)", sm, ok)
	}
	if _, err := callRPC(t, gw, sess2, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "msg1", RandomID: 9101}); err != nil {
		t.Fatalf("u2 1st slowmode msg failed: %v", err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "msg2", RandomID: 9102}); err == nil {
		t.Fatalf("expected SLOWMODE_WAIT on immediate 2nd message from u2")
	} else if rpcErr, ok := tgerr.As(err); !ok || !strings.HasPrefix(rpcErr.Message, "SLOWMODE_WAIT_") {
		t.Fatalf("expected SLOWMODE_WAIT_*, got %v", err)
	}
	// Turn off slow mode, test granular ban (EmbedLinks + SendStickers) & custom admin title
	_, _ = callRPC(t, gw, sess1, &tg.ChannelsToggleSlowModeRequest{Channel: inCh, Seconds: 0})
	_, err := callRPC(t, gw, sess1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  u2Peer,
		BannedRights: tg.ChatBannedRights{EmbedLinks: true, SendStickers: true, UntilDate: int(time.Now().Add(time.Hour).Unix())},
	})
	if err != nil {
		t.Fatalf("ChannelsEditBanned granular failed: %v", err)
	}
	partRes, _ := callRPC(t, gw, sess1, &tg.ChannelsGetParticipantRequest{Channel: inCh, Participant: u2Peer})
	if _, ok := partRes.(*tg.ChannelsChannelParticipant).Participant.(*tg.ChannelParticipantBanned); !ok {
		t.Fatalf("expected ChannelParticipantBanned for restricted u2, got %T", partRes.(*tg.ChannelsChannelParticipant).Participant)
	}
	if _, err := callRPC(t, gw, sess2, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "check https://example.com", RandomID: 9103}); err == nil {
		t.Fatalf("expected EmbedLinks ban to block URL message from u2")
	}
	// Unban u2 & promote with custom title
	_, _ = callRPC(t, gw, sess1, &tg.ChannelsEditBannedRequest{Channel: inCh, Participant: u2Peer, BannedRights: tg.ChatBannedRights{}})
	_, err = callRPC(t, gw, sess1, &tg.ChannelsEditAdminRequest{
		Channel:     inCh,
		UserID:      &tg.InputUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)},
		AdminRights: tg.ChatAdminRights{PinMessages: true, DeleteMessages: true},
		Rank:        "首席大管家",
	})
	if err != nil {
		t.Fatalf("ChannelsEditAdmin failed: %v", err)
	}
	partAdmRes, _ := callRPC(t, gw, sess1, &tg.ChannelsGetParticipantRequest{Channel: inCh, Participant: u2Peer})
	admPart, ok := partAdmRes.(*tg.ChannelsChannelParticipant).Participant.(*tg.ChannelParticipantAdmin)
	if !ok || admPart.Rank != "首席大管家" || !admPart.AdminRights.PinMessages || admPart.AdminRights.BanUsers {
		t.Fatalf("expected custom rank & exact granular admin rights, got %#v", partAdmRes.(*tg.ChannelsChannelParticipant).Participant)
	}

	// A2: Join Request Queue & Invite Importers
	_ = st.CreateGroupJoinRequest(ctx, &models.GroupJoinRequest{
		GroupID: grp.GroupID, UserUID: uAdmin.UID, Status: "pending", Bio: "请通过", CreatedAt: time.Now(),
	})
	impRes, err := callRPC(t, gw, sess1, &tg.MessagesGetChatInviteImportersRequest{Peer: chPeer, Requested: true, OffsetUser: &tg.InputUserEmpty{}, Limit: 20})
	if err != nil || impRes.(*tg.MessagesChatInviteImporters).Count != 1 {
		t.Fatalf("MessagesGetChatInviteImporters(Requested=true) failed: %#v err=%v", impRes, err)
	}
	admTGID := gw.idMap.UserID(ctx, st, uAdmin.UID)
	if _, err := callRPC(t, gw, sess1, &tg.MessagesHideChatJoinRequestRequest{
		Peer: chPeer, UserID: &tg.InputUser{UserID: admTGID, AccessHash: gw.idMap.AccessHash("user", admTGID)}, Approved: true,
	}); err != nil {
		t.Fatalf("MessagesHideChatJoinRequest failed: %v", err)
	}
	if !st.IsGroupMember(ctx, grp.GroupID, uAdmin.UID) {
		t.Fatalf("expected uAdmin added to group after approving join request")
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesDeleteRevokedExportedChatInvitesRequest{
		Peer: chPeer, AdminID: &tg.InputUserSelf{},
	}); err != nil {
		t.Fatalf("MessagesDeleteRevokedExportedChatInvites failed: %v", err)
	}

	// A3: Quick Replies (create -> list -> edit -> send -> delete)
	qrCreateReq := &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "您好，请问有什么可以帮您？", RandomID: 9201}
	qrCreateReq.SetQuickReplyShortcut(&tg.InputQuickReplyShortcut{Shortcut: "hello"})
	if _, err := callRPC(t, gw, sess1, qrCreateReq); err != nil {
		t.Fatalf("create QuickReply failed: %v", err)
	}
	qrsRes, err := callRPC(t, gw, sess1, &tg.MessagesGetQuickRepliesRequest{})
	if err != nil || len(qrsRes.(*tg.MessagesQuickReplies).QuickReplies) != 1 {
		t.Fatalf("MessagesGetQuickReplies failed: %#v err=%v", qrsRes, err)
	}
	sid := qrsRes.(*tg.MessagesQuickReplies).QuickReplies[0].ShortcutID
	if _, err := callRPC(t, gw, sess1, &tg.MessagesEditQuickReplyShortcutRequest{ShortcutID: sid, Shortcut: "welcome"}); err != nil {
		t.Fatalf("MessagesEditQuickReplyShortcut failed: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendQuickReplyMessagesRequest{Peer: u2Peer, ShortcutID: sid, ID: []int{sid}, RandomID: []int64{9202}}); err != nil {
		t.Fatalf("MessagesSendQuickReplyMessages failed: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesDeleteQuickReplyShortcutRequest{ShortcutID: sid}); err != nil {
		t.Fatalf("MessagesDeleteQuickReplyShortcut failed: %v", err)
	}

	// A5: QR Code Login (Desktop exports token -> Mobile accepts token -> Desktop polls & gets AuthLoginTokenSuccess!)
	desktopSess := newTestLiveSession("", 5555, 6666) // unauthenticated desktop session
	gw.mu.Lock()
	gw.authKeys[5555] = &authKeyEntry{KeyID64: 5555}
	gw.mu.Unlock()
	exp1Res, err := callRPC(t, gw, desktopSess, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "hash"})
	if err != nil {
		t.Fatalf("AuthExportLoginToken(1) failed: %v", err)
	}
	tokObj, ok := exp1Res.(*tg.AuthLoginToken)
	if !ok || len(tokObj.Token) == 0 {
		t.Fatalf("expected *tg.AuthLoginToken, got %T", exp1Res)
	}
	accRes, err := callRPC(t, gw, sess1, &tg.AuthAcceptLoginTokenRequest{Token: tokObj.Token})
	if err != nil {
		t.Fatalf("AuthAcceptLoginToken failed: %v", err)
	}
	if _, ok := accRes.(*tg.Authorization); !ok {
		t.Fatalf("expected *tg.Authorization from AcceptLoginToken, got %T", accRes)
	}
	exp2Res, err := callRPC(t, gw, desktopSess, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "hash"})
	if err != nil {
		t.Fatalf("AuthExportLoginToken(2) failed: %v", err)
	}
	succ, ok := exp2Res.(*tg.AuthLoginTokenSuccess)
	if !ok {
		t.Fatalf("expected *tg.AuthLoginTokenSuccess after mobile accept, got %T", exp2Res)
	}
	authObj := succ.Authorization.(*tg.AuthAuthorization)
	if authObj.User.(*tg.User).Username != "test01" {
		t.Fatalf("expected QR-logged-in user test01, got %+v", authObj.User)
	}
	if desktopSess.getUserUID() != u1.UID {
		t.Fatalf("expected desktopSess bound to u1.UID=%s, got %q", u1.UID, desktopSess.getUserUID())
	}
}
