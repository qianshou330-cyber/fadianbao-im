package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"image"
	"image/color"
	"image/gif"
	"strings"
	"testing"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func makeMTProtoTestGIFBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.RGBA{R: 15, G: 185, B: 177, A: 255}, color.RGBA{R: 250, G: 130, B: 49, A: 255}}
	f1 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	f2 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			f1.SetColorIndex(x, y, 0)
			f2.SetColorIndex(x, y, 1)
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{f1, f2},
		Delay: []int{12, 12},
	}); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func appConfigLookupBool(cfg *tg.HelpAppConfig, key string) (bool, bool) {
	obj, ok := cfg.Config.(*tg.JSONObject)
	if !ok {
		return false, false
	}
	for _, kv := range obj.Value {
		if kv.Key == key {
			if b, ok := kv.Value.(*tg.JSONBool); ok {
				return b.Value, true
			}
		}
	}
	return false, false
}

func appConfigLookupString(cfg *tg.HelpAppConfig, key string) (string, bool) {
	obj, ok := cfg.Config.(*tg.JSONObject)
	if !ok {
		return "", false
	}
	for _, kv := range obj.Value {
		if kv.Key == key {
			if s, ok := kv.Value.(*tg.JSONString); ok {
				return s.Value, true
			}
		}
	}
	return "", false
}

func TestRound6GIFIndependentDocIDThumbSavedHistoryAndStickerRecent(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	sess1 := newTestLiveSession(u1.UID, 6101, 6201)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)

	// Disable allow_send_file and allow_send_original_image: GIF must STILL be permitted via allow_stickers_and_gif!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowSendFile = false
	curSet.Features.AllowSendOriginalImage = false
	curSet.Features.AllowStickersAndGIF = true
	_ = st.UpdateSettings(ctx, curSet)

	// 1. Test FileIDNotEqual explicitly prevents docID == inputFileID collision
	forcedID := gw.idMap.FileID("m_forced_collision_test")
	safeID := gw.idMap.FileIDNotEqual("m_forced_collision_test", forcedID)
	if safeID == forcedID || safeID <= 0 {
		t.Fatalf("FileIDNotEqual failed to break collision: forced=%d safe=%d", forcedID, safeID)
	}
	if resolved := gw.idMap.ResolveGoFileID(safeID); resolved != "m_forced_collision_test" {
		t.Fatalf("ResolveGoFileID(%d) = %q, want m_forced_collision_test", safeID, resolved)
	}

	// 2. Upload animated GIF via UploadSaveFilePart & send with NosoundVideo + image/gif + Animated attribute
	gifBytes := makeMTProtoTestGIFBytes(t, 200, 150)
	const clientUploadFileID int64 = 98765432101
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{
		FileID:   clientUploadFileID,
		FilePart: 0,
		Bytes:    gifBytes,
	}); err != nil {
		t.Fatalf("UploadSaveFilePart: %v", err)
	}

	sendRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		RandomID: 600001,
		Media: &tg.InputMediaUploadedDocument{
			NosoundVideo: true,
			File:         &tg.InputFile{ID: clientUploadFileID, Parts: 1, Name: "dance.gif"},
			MimeType:     "image/gif",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeFilename{FileName: "dance.gif"},
			},
		},
	})
	if err != nil {
		t.Fatalf("MessagesSendMedia(GIF) failed: %v", err)
	}
	upds := sendRes.(*tg.Updates)
	var sentDoc *tg.Document
	for _, u := range upds.Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
					sentDoc, _ = md.Document.(*tg.Document)
				}
			}
		}
	}
	if sentDoc == nil {
		t.Fatalf("expected Document media in sent GIF update, got %#v", upds)
	}
	if sentDoc.ID == clientUploadFileID {
		t.Fatalf("BUG REGRESSION: returned docID %d equals client upload inputFile.id %d!", sentDoc.ID, clientUploadFileID)
	}
	hasAnimAttr := false
	for _, a := range sentDoc.Attributes {
		if _, ok := a.(*tg.DocumentAttributeAnimated); ok {
			hasAnimAttr = true
		}
	}
	if !hasAnimAttr {
		t.Fatalf("expected DocumentAttributeAnimated on sent GIF doc, attrs=%#v", sentDoc.Attributes)
	}
	thumbs, hasThumbs := sentDoc.GetThumbs()
	if !hasThumbs || len(thumbs) == 0 {
		t.Fatalf("expected JPEG thumbnail in sent GIF doc.Thumbs")
	}

	// 3. Download thumbnail via upload.getFile(ThumbSize="m") -> must return JPEG (NOT full GIF/MP4 bytes!)
	thumbFileRes, err := callRPC(t, gw, sess1, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{
			ID:            sentDoc.ID,
			AccessHash:    sentDoc.AccessHash,
			FileReference: sentDoc.FileReference,
			ThumbSize:     "m",
		},
		Offset: 0,
		Limit:  65536,
	})
	if err != nil {
		t.Fatalf("UploadGetFile(ThumbSize=m): %v", err)
	}
	thumbUF := thumbFileRes.(*tg.UploadFile)
	if _, isJPEG := thumbUF.Type.(*tg.StorageFileJpeg); !isJPEG {
		t.Fatalf("expected StorageFileJpeg for ThumbSize=m, got %T", thumbUF.Type)
	}
	if len(thumbUF.Bytes) < 4 || thumbUF.Bytes[0] != 0xFF || thumbUF.Bytes[1] != 0xD8 {
		t.Fatalf("expected valid JPEG magic bytes 0xFFD8, got %x", thumbUF.Bytes[:minInt(4, len(thumbUF.Bytes))])
	}

	// 4. Sent GIF must automatically appear in MessagesGetSavedGifs!
	savedRes, err := callRPC(t, gw, sess1, &tg.MessagesGetSavedGifsRequest{Hash: 0})
	if err != nil {
		t.Fatalf("MessagesGetSavedGifs: %v", err)
	}
	savedGifs := savedRes.(*tg.MessagesSavedGifs)
	foundSaved := false
	for _, d := range savedGifs.Gifs {
		if doc, ok := d.(*tg.Document); ok && doc.ID == sentDoc.ID {
			foundSaved = true
			break
		}
	}
	if !foundSaved {
		t.Fatalf("expected newly sent GIF doc %d auto-saved into MessagesGetSavedGifs, got %d gifs", sentDoc.ID, len(savedGifs.Gifs))
	}

	// 5. Re-send that saved GIF via InputMediaDocument (Step 4) -> must preserve Animated + Thumbs!
	resendRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		RandomID: 600002,
		Media: &tg.InputMediaDocument{
			ID: &tg.InputDocument{
				ID:            sentDoc.ID,
				AccessHash:    sentDoc.AccessHash,
				FileReference: sentDoc.FileReference,
			},
		},
	})
	if err != nil {
		t.Fatalf("re-send saved GIF failed: %v", err)
	}
	var resentDoc *tg.Document
	for _, u := range resendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
					resentDoc, _ = md.Document.(*tg.Document)
				}
			}
		}
	}
	if resentDoc == nil {
		t.Fatalf("expected Document on re-sent saved GIF")
	}
	resentAnim := false
	for _, a := range resentDoc.Attributes {
		if _, ok := a.(*tg.DocumentAttributeAnimated); ok {
			resentAnim = true
		}
	}
	if !resentAnim {
		t.Fatalf("Step 4 regression: re-sent saved GIF lost DocumentAttributeAnimated! attrs=%#v", resentDoc.Attributes)
	}

	// 6. Sending a built-in sticker automatically records it into recent stickers!
	const sampleStickerDocID int64 = 900104
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		RandomID: 600003,
		Media: &tg.InputMediaDocument{
			ID: &tg.InputDocument{
				ID:            sampleStickerDocID,
				AccessHash:    gw.idMap.AccessHash("doc", sampleStickerDocID),
				FileReference: []byte("fdb-stk"),
			},
		},
	}); err != nil {
		t.Fatalf("send builtin sticker failed: %v", err)
	}
	recents, err := st.ListUserStickers(ctx, u1.UID, "recent", 20)
	if err != nil || len(recents) == 0 || recents[0].StickerID != "900104" {
		t.Fatalf("expected sent sticker 900104 auto-recorded into recent stickers, got %+v err=%v", recents, err)
	}
}

func TestRound6TTLZeroMonthFixAndCallsHiddenGloballyForAdmins(t *testing.T) {
	// 1. Unit test mtprotoTTLFromDays mapping
	cases := []struct {
		days int
		want int
	}{
		{0, 0},
		{3, 3 * 86400},
		{28, 31 * 86400},
		{30, 31 * 86400}, // 2678400 -> tdesktop displays "1月" instead of "0月"
		{31, 31 * 86400},
		{60, 2 * 31 * 86400},
		{365, 365 * 86400},
	}
	for _, tc := range cases {
		if got := mtprotoTTLFromDays(tc.days); got != tc.want {
			t.Fatalf("mtprotoTTLFromDays(%d) = %d, want %d", tc.days, got, tc.want)
		}
	}

	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	admin, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	sessAdmin := newTestLiveSession(admin.UID, 6111, 6211)
	sessMember := newTestLiveSession(u1.UID, 6112, 6212)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)

	// Set login_logo_tgs_url to verify buildAppConfig exposure too
	curSet, _ := st.GetSettings(ctx)
	curSet.LoginLogoTgsURL = "/uploads/branding/login_logo_demo.tgs"
	curSet.AdminBypassFlags = true
	_ = st.UpdateSettings(ctx, curSet)

	// 2a. Under default voice_call_policy=admin_to_member: member is blocked from voice calls, admin CAN call!
	admCfgRes, err := callRPC(t, gw, sessAdmin, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("admin HelpGetAppConfig: %v", err)
	}
	if v, ok := appConfigLookupBool(admCfgRes.(*tg.HelpAppConfig), "fdb_allow_voice_call"); !ok || !v {
		t.Fatalf("admin expected fdb_allow_voice_call=true under default admin_to_member, got (%v, %v)", v, ok)
	}
	memCfgRes, err := callRPC(t, gw, sessMember, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("member HelpGetAppConfig: %v", err)
	}
	if v, ok := appConfigLookupBool(memCfgRes.(*tg.HelpAppConfig), "fdb_allow_voice_call"); !ok || v {
		t.Fatalf("member expected fdb_allow_voice_call=false under default admin_to_member, got (%v, %v)", v, ok)
	}

	// 2b. Set voice_call_policy=disabled -> BOTH member AND admin see call flags FALSE in HelpGetAppConfig, UsersGetFullUser, PhoneRequestCall, PhoneCreateGroupCall, and ManageCall!
	curSet.VoiceCallPolicy = models.VoiceCallPolicyDisabled
	curSet.Features.VoiceCallPolicy = models.VoiceCallPolicyDisabled
	_ = st.UpdateSettings(ctx, curSet)

	for _, tc := range []struct {
		name string
		sess *liveSession
	}{{"member", sessMember}, {"admin", sessAdmin}} {
		cfgRes, err := callRPC(t, gw, tc.sess, &tg.HelpGetAppConfigRequest{})
		if err != nil {
			t.Fatalf("%s HelpGetAppConfig: %v", tc.name, err)
		}
		appCfg := cfgRes.(*tg.HelpAppConfig)
		for _, k := range []string{"fdb_allow_voice_call", "fdb_allow_video_call", "fdb_allow_group_call"} {
			v, ok := appConfigLookupBool(appCfg, k)
			if !ok || v {
				t.Fatalf("%s expected %s=false even with admin_bypass_flags=true, got (%v, %v)", tc.name, k, v, ok)
			}
		}
		if v, ok := appConfigLookupBool(appCfg, "keep_alive_service"); !ok || !v {
			t.Fatalf("%s expected keep_alive_service=true", tc.name)
		}
		if v, ok := appConfigLookupBool(appCfg, "background_connection"); !ok || !v {
			t.Fatalf("%s expected background_connection=true", tc.name)
		}
		if logo, ok := appConfigLookupString(appCfg, "fdb_login_logo_tgs_url"); !ok || logo != "/uploads/branding/login_logo_demo.tgs" {
			t.Fatalf("%s expected fdb_login_logo_tgs_url set, got %q (%v)", tc.name, logo, ok)
		}

		fullRes, err := callRPC(t, gw, tc.sess, &tg.UsersGetFullUserRequest{
			ID: &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		})
		if err != nil {
			t.Fatalf("%s UsersGetFullUser: %v", tc.name, err)
		}
		fu := fullRes.(*tg.UsersUserFull).FullUser
		if fu.PhoneCallsAvailable || fu.VideoCallsAvailable {
			t.Fatalf("%s expected PhoneCallsAvailable=false & VideoCallsAvailable=false, got %v/%v", tc.name, fu.PhoneCallsAvailable, fu.VideoCallsAvailable)
		}
		if ttl, ok := fu.GetTTLPeriod(); !ok || ttl != 31*86400 {
			t.Fatalf("%s expected FullUser TTLPeriod=2678400 (1月), got (%d, %v)", tc.name, ttl, ok)
		}

		if _, err := callRPC(t, gw, tc.sess, &tg.PhoneRequestCallRequest{
			UserID: &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		}); !tgerr.Is(err, "USER_PRIVACY_RESTRICTED") {
			t.Fatalf("%s expected USER_PRIVACY_RESTRICTED on voice call, got %v", tc.name, err)
		}
		if _, err := callRPC(t, gw, tc.sess, &tg.PhoneCreateGroupCallRequest{
			Peer: &tg.InputPeerSelf{},
		}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
			t.Fatalf("%s expected GROUPCALL_FORBIDDEN on group call, got %v", tc.name, err)
		}
	}

	if adminRightsFromMap(nil, true, false).ManageCall {
		t.Fatalf("expected ManageCall=false when allow_group_call=false")
	}

	// 3. Toggle calls ON (all_users) -> UsersGetFullUser flips to true & ManageCall flips to true!
	curSet.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	curSet.Features.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	curSet.Features.AllowVoiceCall = true
	curSet.Features.AllowVideoCall = true
	curSet.Features.AllowGroupCall = true
	_ = st.UpdateSettings(ctx, curSet)

	fullOn, err := callRPC(t, gw, sessMember, &tg.UsersGetFullUserRequest{
		ID: &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
	})
	if err != nil {
		t.Fatalf("UsersGetFullUser(ON): %v", err)
	}
	if !fullOn.(*tg.UsersUserFull).FullUser.PhoneCallsAvailable || !fullOn.(*tg.UsersUserFull).FullUser.VideoCallsAvailable {
		t.Fatalf("expected PhoneCallsAvailable & VideoCallsAvailable true once toggled ON")
	}
	if !adminRightsFromMap(nil, true, true).ManageCall {
		t.Fatalf("expected ManageCall=true when allow_group_call=true")
	}
}

func TestRound6MiniAppsAttachMenuIconsWebViewAndResolveUsername(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	admin, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	sessAdmin := newTestLiveSession(admin.UID, 6121, 6221)
	sessMember := newTestLiveSession(u1.UID, 6122, 6222)

	// Add an admin_only mini app to verify visibility filtering
	_ = st.CreateMiniApp(ctx, &models.MiniApp{
		Slug:             "admin_ops",
		Title:            "运维后台",
		ShortName:        "运维",
		BotUsername:      "admin_ops_bot",
		URL:              "https://ops.xwl1287.com",
		Enabled:          true,
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		OpenMode:         "fullscreen_webview",
		Visibility:       "admin_only",
		SortOrder:        20,
	})

	// 1. Member gets only seeded xwl1287 with all 5 mandatory platform icons
	ambRes, err := callRPC(t, gw, sessMember, &tg.MessagesGetAttachMenuBotsRequest{Hash: 0})
	if err != nil {
		t.Fatalf("MessagesGetAttachMenuBots: %v", err)
	}
	amb := ambRes.(*tg.AttachMenuBots)
	if len(amb.Bots) != 1 || amb.Bots[0].ShortName != "应用中心" {
		t.Fatalf("expected 1 member attach menu bot (应用中心), got %+v", amb.Bots)
	}
	bot := amb.Bots[0]
	if !bot.ShowInSideMenu || !bot.ShowInAttachMenu {
		t.Fatalf("expected ShowInSideMenu & ShowInAttachMenu true")
	}
	iconSlots := map[string]*tg.Document{}
	for _, ic := range bot.Icons {
		if d, ok := ic.Icon.(*tg.Document); ok {
			iconSlots[ic.Name] = d
		}
	}
	for _, slot := range []string{"default_static", "android_side_menu", "ios_static", "macos_side_menu", "ios_animated"} {
		if iconSlots[slot] == nil {
			t.Fatalf("missing required AttachMenuBotIcon slot %q", slot)
		}
	}

	// Same hash returns AttachMenuBotsNotModified
	notMod, err := callRPC(t, gw, sessMember, &tg.MessagesGetAttachMenuBotsRequest{Hash: amb.Hash})
	if err != nil {
		t.Fatalf("MessagesGetAttachMenuBots(cached hash): %v", err)
	}
	if _, ok := notMod.(*tg.AttachMenuBotsNotModified); !ok {
		t.Fatalf("expected AttachMenuBotsNotModified, got %T", notMod)
	}

	// Admin sees BOTH xwl1287 and admin_ops
	ambAdminRes, err := callRPC(t, gw, sessAdmin, &tg.MessagesGetAttachMenuBotsRequest{Hash: 0})
	if err != nil || len(ambAdminRes.(*tg.AttachMenuBots).Bots) != 2 {
		t.Fatalf("expected admin to see 2 mini apps, got %#v err=%v", ambAdminRes, err)
	}

	// 2. Download both static SVG icon and animated TGS icon via upload.getFile
	svgDoc := iconSlots["default_static"]
	svgFile, err := callRPC(t, gw, sessMember, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: svgDoc.ID, AccessHash: svgDoc.AccessHash, FileReference: svgDoc.FileReference},
		Limit:    65536,
	})
	if err != nil || !strings.HasPrefix(string(svgFile.(*tg.UploadFile).Bytes), "<svg") {
		t.Fatalf("expected SVG bytes for default_static icon, err=%v", err)
	}
	tgsDoc := iconSlots["ios_animated"]
	tgsFile, err := callRPC(t, gw, sessMember, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: tgsDoc.ID, AccessHash: tgsDoc.AccessHash, FileReference: tgsDoc.FileReference},
		Limit:    65536,
	})
	if err != nil {
		t.Fatalf("download ios_animated TGS icon: %v", err)
	}
	if gz, gzErr := gzip.NewReader(bytes.NewReader(tgsFile.(*tg.UploadFile).Bytes)); gzErr != nil {
		t.Fatalf("ios_animated icon is not valid gzip TGS: %v", gzErr)
	} else {
		_ = gz.Close()
	}

	// 3. WebView & BotApp RPCs return https://dasfdjghgkghgd.com and honor open_mode (inline_webview -> non-fullscreen)
	botInUser := &tg.InputUser{UserID: bot.BotID, AccessHash: gw.idMap.AccessHash("user", bot.BotID)}
	simpleRes, err := callRPC(t, gw, sessMember, &tg.MessagesRequestSimpleWebViewRequest{Bot: botInUser, Platform: "tdesktop"})
	if err != nil {
		t.Fatalf("RequestSimpleWebView failed: %v", err)
	}
	simpleWV := simpleRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(simpleWV.URL, "https://dasfdjghgkghgd.com#tgWebAppData=") || simpleWV.Fullscreen || simpleWV.Fullsize {
		t.Fatalf("unexpected RequestSimpleWebView result (expected https://dasfdjghgkghgd.com#tgWebAppData=... & non-fullscreen): %+v", simpleWV)
	}
	wvRes, err := callRPC(t, gw, sessMember, &tg.MessagesRequestWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botInUser, Platform: "tdesktop"})
	if err != nil {
		t.Fatalf("RequestWebView: %v", err)
	}
	wv := wvRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(wv.URL, "https://dasfdjghgkghgd.com#tgWebAppData=") || wv.QueryID == 0 || wv.Fullscreen || wv.Fullsize {
		t.Fatalf("unexpected RequestWebView result: %+v", wv)
	}
	mainRes, err := callRPC(t, gw, sessMember, &tg.MessagesRequestMainWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botInUser, Platform: "tdesktop"})
	if err != nil {
		t.Fatalf("RequestMainWebView failed: %v", err)
	}
	mainWV := mainRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(mainWV.URL, "https://dasfdjghgkghgd.com#tgWebAppData=") || mainWV.Fullscreen || mainWV.Fullsize {
		t.Fatalf("unexpected RequestMainWebView result: %+v", mainWV)
	}
	botAppRes, err := callRPC(t, gw, sessMember, &tg.MessagesGetBotAppRequest{
		App: &tg.InputBotAppShortName{BotID: botInUser, ShortName: "xwl1287"},
	})
	if err != nil {
		t.Fatalf("MessagesGetBotApp: %v", err)
	}
	ba := botAppRes.(*tg.MessagesBotApp).App.(*tg.BotApp)
	appWVRes, err := callRPC(t, gw, sessMember, &tg.MessagesRequestAppWebViewRequest{
		Peer:     &tg.InputPeerSelf{},
		App:      &tg.InputBotAppID{ID: ba.ID, AccessHash: ba.AccessHash},
		Platform: "tdesktop",
	})
	if err != nil {
		t.Fatalf("RequestAppWebView failed: %v", err)
	}
	appWV := appWVRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(appWV.URL, "https://dasfdjghgkghgd.com#tgWebAppData=") || appWV.Fullscreen || appWV.Fullsize {
		t.Fatalf("unexpected RequestAppWebView result: %+v", appWV)
	}
	// Explicit fullscreen_webview app (admin_ops) still returns Fullscreen=true && Fullsize=true
	var adminOpsBotID int64
	for _, ab := range ambAdminRes.(*tg.AttachMenuBots).Bots {
		if ab.ShortName == "运维" {
			adminOpsBotID = ab.BotID
		}
	}
	if adminOpsBotID == 0 {
		t.Fatalf("expected admin_ops bot in admin attach menu")
	}
	adminOpsInUser := &tg.InputUser{UserID: adminOpsBotID, AccessHash: gw.idMap.AccessHash("user", adminOpsBotID)}
	fsRes, err := callRPC(t, gw, sessAdmin, &tg.MessagesRequestSimpleWebViewRequest{Bot: adminOpsInUser, Platform: "tdesktop"})
	if err != nil {
		t.Fatalf("RequestSimpleWebView(admin_ops): %v", err)
	}
	if fsWV := fsRes.(*tg.WebViewResultURL); !fsWV.Fullscreen || !fsWV.Fullsize {
		t.Fatalf("expected fullscreen_webview app to return Fullscreen=true && Fullsize=true, got %+v", fsWV)
	}

	if togRes, err := callRPC(t, gw, sessMember, &tg.MessagesToggleBotInAttachMenuRequest{Bot: botInUser, Enabled: true}); err != nil {
		t.Fatalf("ToggleBotInAttachMenu: %v", err)
	} else if _, ok := togRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from ToggleBotInAttachMenu")
	}
	popRes, err := callRPC(t, gw, sessMember, &tg.BotsGetPopularAppBotsRequest{Limit: 10})
	if err != nil || len(popRes.(*tg.BotsPopularAppBots).Users) != 1 {
		t.Fatalf("BotsGetPopularAppBots unexpected: %#v err=%v", popRes, err)
	}

	// 4. ContactsResolveUsername + UsersGetFullUser with BotInfo.MenuButton
	resolved, err := callRPC(t, gw, sessMember, &tg.ContactsResolveUsernameRequest{Username: "xwl1287_app_bot"})
	if err != nil {
		t.Fatalf("ContactsResolveUsername(xwl1287_app_bot): %v", err)
	}
	rp := resolved.(*tg.ContactsResolvedPeer)
	if pu, ok := rp.Peer.(*tg.PeerUser); !ok || pu.UserID != bot.BotID {
		t.Fatalf("expected resolved PeerUser %d, got %#v", bot.BotID, rp.Peer)
	}
	fullBotRes, err := callRPC(t, gw, sessMember, &tg.UsersGetFullUserRequest{ID: botInUser})
	if err != nil {
		t.Fatalf("UsersGetFullUser(mini app bot): %v", err)
	}
	bi, hasBI := fullBotRes.(*tg.UsersUserFull).FullUser.GetBotInfo()
	if !hasBI {
		t.Fatalf("expected BotInfo on Mini App bot FullUser")
	}
	mb, hasMB := bi.GetMenuButton()
	if !hasMB || mb.(*tg.BotMenuButton).URL != "https://dasfdjghgkghgd.com" {
		t.Fatalf("expected BotMenuButton with URL https://dasfdjghgkghgd.com, got %#v (%v)", mb, hasMB)
	}
}

func TestRound6Service777000ReadOnlyLoginAlertAndDeviceTokens(t *testing.T) {
	gw, st, _ := newRound3TestGateway(t)
	ctx := context.Background()
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	sess1 := newTestLiveSession(u1.UID, 6131, 6231)
	sess1.setClientMeta(2040, "FaDianBao Windows", "Windows 11", "4.2.0", "tdesktop")

	// 1. Canonical ID mapping sys_777000 <-> 777000 + mapUser Verified & Support
	if got := gw.idMap.UserID(ctx, st, models.SystemServiceUID); got != 777000 {
		t.Fatalf("expected sys_777000 -> 777000, got %d", got)
	}
	if uid := gw.idMap.ResolveUserUID(ctx, st, 777000); uid != models.SystemServiceUID {
		t.Fatalf("expected 777000 -> sys_777000, got %q", uid)
	}
	sysU, err := st.GetUserByUID(ctx, models.SystemServiceUID)
	if err != nil || sysU == nil {
		t.Fatalf("expected sys_777000 seeded in store, err=%v", err)
	}
	tgSys := gw.mapUser(ctx, sysU, u1.UID, false)
	if tgSys.ID != 777000 || !tgSys.Verified || !tgSys.Support || tgSys.FirstName != "发电报" || tgSys.Phone != "" {
		t.Fatalf("unexpected 777000 tg.User: %+v", tgSys)
	}

	// 2. Read-only guard: sending message to 777000 fails with PEER_ID_INVALID
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerUser{UserID: 777000, AccessHash: gw.idMap.AccessHash("user", 777000)},
		Message:  "hello 777000",
		RandomID: 777001,
	}); !tgerr.Is(err, "PEER_ID_INVALID") {
		t.Fatalf("expected PEER_ID_INVALID when sending to 777000, got %v", err)
	}

	// 3. MTProto AuthSignIn triggers 777000 login alert with 安全加密连接 and NO IP
	signInSess := newTestLiveSession("", 6132, 6232)
	signInSess.setClientMeta(2040, "iPhone 16 Pro", "iOS 18.2", "4.2.0", "ios")
	if _, err := callRPC(t, gw, signInSess, &tg.AuthSignInRequest{
		PhoneNumber:   "test01",
		PhoneCodeHash: "pw",
		PhoneCode:     "Test123456!",
	}); err != nil {
		t.Fatalf("AuthSignIn failed: %v", err)
	}
	chKey := auditChannelKey(models.SystemServiceUID, u1.UID, models.ChannelTypePerson)
	msgs, err := st.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 20)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("expected 777000 login alert message after MTProto AuthSignIn, got %d err=%v", len(msgs), err)
	}
	if !strings.Contains(msgs[len(msgs)-1].PayloadJSON, "新设备登录提醒") || !strings.Contains(msgs[len(msgs)-1].PayloadJSON, "安全加密连接") {
		t.Fatalf("unexpected login alert content: %s", msgs[len(msgs)-1].PayloadJSON)
	}
	if strings.Contains(msgs[len(msgs)-1].PayloadJSON, "127.0.0.1") {
		t.Fatalf("login alert must never expose client IP address: %s", msgs[len(msgs)-1].PayloadJSON)
	}

	// 4. account.registerDevice & account.unregisterDevice persist into push_device_tokens
	if _, err := callRPC(t, gw, sess1, &tg.AccountRegisterDeviceRequest{
		TokenType:  2,
		Token:      "fcm_token_round6_abc",
		AppSandbox: true,
		Secret:     []byte{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("AccountRegisterDevice: %v", err)
	}
	toks, err := st.ListPushDeviceTokens(ctx, u1.UID)
	if err != nil || len(toks) != 1 || toks[0].Token != "fcm_token_round6_abc" || toks[0].TokenType != 2 || !toks[0].AppSandbox || toks[0].DeviceModel != "FaDianBao Windows" {
		t.Fatalf("expected persisted push device token, got %+v err=%v", toks, err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.AccountUnregisterDeviceRequest{
		TokenType: 2,
		Token:     "fcm_token_round6_abc",
	}); err != nil {
		t.Fatalf("AccountUnregisterDevice: %v", err)
	}
	if toksAfter, _ := st.ListPushDeviceTokens(ctx, u1.UID); len(toksAfter) != 0 {
		t.Fatalf("expected push device token deleted after unregister, got %+v", toksAfter)
	}
}
