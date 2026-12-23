package mtproto

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func assertTGError(t *testing.T, label string, err error, wantCode int, wantType string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %d %s, got nil", label, wantCode, wantType)
	}
	rpcErr, ok := tgerr.As(err)
	if !ok {
		t.Fatalf("%s: expected tgerr %d %s, got %v", label, wantCode, wantType, err)
	}
	if rpcErr.Code != wantCode || rpcErr.Type != wantType {
		t.Fatalf("%s: expected %d %s, got %d %s", label, wantCode, wantType, rpcErr.Code, rpcErr.Type)
	}
}

func appConfigKV(t *testing.T, gw *Gateway, sess *liveSession) map[string]tg.JSONValueClass {
	t.Helper()
	res, err := callRPC(t, gw, sess, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig failed: %v", err)
	}
	kv := make(map[string]tg.JSONValueClass)
	for _, entry := range res.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kv[entry.Key] = entry.Value
	}
	return kv
}

func TestRound26_AppConfig59FlagsAndDirectUploadAndDefaults(t *testing.T) {
	// 1. storeDefaultSettings() must match store.DefaultSettings() (no drift on StoryDefaultNoForwards etc.)
	d1 := storeDefaultSettings()
	d2 := store.DefaultSettings()
	if d1.StoryDefaultNoForwards != d2.StoryDefaultNoForwards || !d1.StoryDefaultNoForwards {
		t.Fatalf("storeDefaultSettings drifted from store.DefaultSettings: %v vs %v", d1.StoryDefaultNoForwards, d2.StoryDefaultNoForwards)
	}
	if d1.Features.AllowVoiceTranscription != false || !d1.Features.AllowMiniApps || !d1.Features.AllowQRLogin {
		t.Fatalf("unexpected default Round 26 feature flags: %+v", d1.Features)
	}

	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sMem, _ := signInTestSession(t, gw, 960101, "test01", "Test123456!")
	sAdm, _ := signInTestSession(t, gw, 960102, "admin", "Admin123456!")

	// Seed an enabled Mini App so fdb_miniapp_routes is non-empty when allow_mini_apps=true.
	_ = st.CreateMiniApp(ctx, &models.MiniApp{
		Slug:       "r26mt",
		Title:      "R26 MT",
		URL:        "https://example.com/r26mt",
		Enabled:    true,
		Visibility: "all",
	})

	kv := appConfigKV(t, gw, sMem)
	if v, ok := kv["fdb_version"].(*tg.JSONString); !ok || v.Value != "4.6.18" {
		t.Fatalf("expected fdb_version=4.6.18, got %#v", kv["fdb_version"])
	}
	if v, ok := kv["fdb_allow_voice_transcription"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected default fdb_allow_voice_transcription=false, got %#v", kv["fdb_allow_voice_transcription"])
	}
	for _, key := range []string{
		"fdb_allow_mini_apps",
		"fdb_allow_message_effects",
		"fdb_allow_scheduled_messages",
		"fdb_allow_video_avatar",
		"fdb_allow_video_notes",
		"fdb_allow_dice_games",
		"fdb_allow_chat_folders",
		"fdb_allow_chat_themes",
		"fdb_allow_qr_login",
	} {
		if v, ok := kv[key].(*tg.JSONBool); !ok || !v.Value {
			t.Fatalf("expected default %s=true, got %#v", key, kv[key])
		}
	}

	// Turn off DirectOSSUploadEnabled, AllowDiceGames, AllowChatFolders, AllowMiniApps.
	falseVal := false
	sys, _ := st.GetSettings(ctx)
	sys.AdminBypassFlags = true
	sys.DirectOSSUploadEnabled = &falseVal
	sys.Features.AllowDiceGames = false
	sys.Features.AllowChatFolders = false
	sys.Features.AllowMiniApps = false
	sys.Features.AllowVoiceTranscription = false
	_ = st.UpdateSettings(ctx, sys)

	kvMem := appConfigKV(t, gw, sMem)
	if v, ok := kvMem["fdb_direct_upload_enabled"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected fdb_direct_upload_enabled=false when DirectOSSUploadEnabled=false, got %#v", kvMem["fdb_direct_upload_enabled"])
	}
	if arr, ok := kvMem["emojies_send_dice"].(*tg.JSONArray); !ok || len(arr.Value) != 0 {
		t.Fatalf("expected empty emojies_send_dice when allow_dice_games=false, got %#v", kvMem["emojies_send_dice"])
	}
	if v, ok := kvMem["dialog_filters_enabled"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected dialog_filters_enabled=false when allow_chat_folders=false, got %#v", kvMem["dialog_filters_enabled"])
	}
	if obj, ok := kvMem["fdb_miniapp_routes"].(*tg.JSONObject); !ok || len(obj.Value) != 0 {
		t.Fatalf("expected empty fdb_miniapp_routes when allow_mini_apps=false, got %#v", kvMem["fdb_miniapp_routes"])
	}

	// Admin gets bypass on normal flags, but NOT on allow_voice_transcription (global non-bypass).
	kvAdm := appConfigKV(t, gw, sAdm)
	if v, ok := kvAdm["fdb_allow_mini_apps"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected admin bypass fdb_allow_mini_apps=true, got %#v", kvAdm["fdb_allow_mini_apps"])
	}
	if v, ok := kvAdm["fdb_allow_voice_transcription"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected admin fdb_allow_voice_transcription=false (global non-bypass), got %#v", kvAdm["fdb_allow_voice_transcription"])
	}
}

func TestRound26_EnforceAll10NewFlagsAnd3MissedFlagsMTProto(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 960201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 960202, "test02", "Test123456!")
	sAdm, _ := signInTestSession(t, gw, 960203, "admin", "Admin123456!")

	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2ID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: u2Hash}
	inUserU2 := &tg.InputUser{UserID: u2ID, AccessHash: u2Hash}

	// Create a group owned by u1 (regular member) so admin_bypass_flags doesn't interfere.
	grp := &models.Group{
		GroupID:    "g_r26_flags",
		Name:       "R26 Flags Group",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)
	peerGrp := &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash}
	inChGrp := &tg.InputChannel{ChannelID: chID, AccessHash: chHash}

	// Create an existing invite + mini app + voice message + scheduled message.
	inv := &models.GroupInvite{Slug: "inv_r26_edit", GroupID: grp.GroupID, CreatorUID: u1.UID, CreatedAt: time.Now()}
	_ = st.CreateGroupInvite(ctx, inv)
	app := &models.MiniApp{Slug: "r26m2", Title: "R26 M2", URL: "https://example.com/m2", BotUsername: "r26m2_bot", Enabled: true, Visibility: "all", ShowInSideMenu: true}
	_ = st.CreateMiniApp(ctx, app)
	botID := miniAppBotID(app.ID)
	inBotUser := &tg.InputUser{UserID: botID, AccessHash: gw.idMap.AccessHash("user", botID)}

	voiceAudit := &models.AuditMessage{
		MessageID:   "msg_r26_mt_voice",
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"f_mt_v1","text":""}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, voiceAudit)
	voiceTGID := gw.idMap.MsgID(voiceAudit.MessageID)

	// Upload a tiny MP4 dummy file into the upload buffer for video avatar & round video tests.
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom\x00\x00\x00\x08free")
	const uploadVidID int64 = 9602991
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: uploadVidID, FilePart: 0, Bytes: mp4Bytes}); err != nil {
		t.Fatalf("upload mp4 part: %v", err)
	}
	inVidFile := &tg.InputFile{ID: uploadVidID, Parts: 1, Name: "clip.mp4"}

	// Disable all 10 new flags + allow_group_join_requests + allow_change_profile.
	sys, _ := st.GetSettings(ctx)
	sys.AdminBypassFlags = true
	sys.StoryDefaultNoForwards = true
	sys.Features.AllowGroupJoinRequests = false
	sys.Features.AllowChangeProfile = false
	sys.Features.AllowVoiceTranscription = false
	sys.Features.AllowMiniApps = false
	sys.Features.AllowMessageEffects = false
	sys.Features.AllowScheduledMessages = false
	sys.Features.AllowVideoAvatar = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowDiceGames = false
	sys.Features.AllowChatFolders = false
	sys.Features.AllowChatThemes = false
	sys.Features.AllowQRLogin = false
	_ = st.UpdateSettings(ctx, sys)

	// Missed #1: allow_group_join_requests across all 5 MTProto join-request RPCs.
	_, err := callRPC(t, gw, s1, &tg.MessagesExportChatInviteRequest{Peer: peerGrp, RequestNeeded: true})
	assertTGError(t, "exportChatInvite(RequestNeeded)", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")

	editInvReq := &tg.MessagesEditExportedChatInviteRequest{Peer: peerGrp, Link: "https://t.me/+inv_r26_edit"}
	editInvReq.SetRequestNeeded(true)
	_, err = callRPC(t, gw, s1, editInvReq)
	assertTGError(t, "editExportedChatInvite(RequestNeeded)", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")

	_, err = callRPC(t, gw, s1, &tg.MessagesGetChatInviteImportersRequest{Peer: peerGrp, Requested: true, OffsetUser: &tg.InputUserEmpty{}})
	assertTGError(t, "getChatInviteImporters(Requested)", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")

	_, err = callRPC(t, gw, s1, &tg.MessagesHideChatJoinRequestRequest{Peer: peerGrp, UserID: inUserU2, Approved: true})
	assertTGError(t, "hideChatJoinRequest", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")

	_, err = callRPC(t, gw, s1, &tg.MessagesHideAllChatJoinRequestsRequest{Peer: peerGrp, Approved: true})
	assertTGError(t, "hideAllChatJoinRequests", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")

	// Missed #2: allow_change_profile on account.updateBirthday.
	bdayReq := &tg.AccountUpdateBirthdayRequest{}
	bdayReq.SetBirthday(tg.Birthday{Day: 15, Month: 6})
	_, err = callRPC(t, gw, s1, bdayReq)
	assertTGError(t, "account.updateBirthday", err, 403, "PROFILE_EDIT_DISABLED_BY_ADMIN")

	// Missed #3: story_default_noforwards fallback on stories.sendStory.
	const storyPhotoID int64 = 9602992
	var jpgBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: storyPhotoID, FilePart: 0, Bytes: jpgBuf.Bytes()})
	stRes, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
		Peer:         &tg.InputPeerSelf{},
		Media:        &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: storyPhotoID, Parts: 1, Name: "s.jpg"}},
		PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
		RandomID:     9602011,
		Noforwards:   false,
	})
	if err != nil {
		t.Fatalf("stories.sendStory failed: %v", err)
	}
	stItem := stRes.(*tg.Updates).Updates[0].(*tg.UpdateStory).Story.(*tg.StoryItem)
	if !stItem.Noforwards {
		t.Fatalf("expected story_default_noforwards=true fallback to force StoryItem.Noforwards=true")
	}

	// New Flag #1: allow_voice_transcription (global non-bypass: BOTH member and admin rejected!)
	_, err = callRPC(t, gw, s1, &tg.MessagesTranscribeAudioRequest{Peer: peerU2, MsgID: voiceTGID})
	assertTGError(t, "member transcribeAudio", err, 403, "TRANSCRIPTION_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, sAdm, &tg.MessagesTranscribeAudioRequest{Peer: peerU2, MsgID: voiceTGID})
	assertTGError(t, "admin transcribeAudio (global non-bypass)", err, 403, "TRANSCRIPTION_DISABLED_BY_ADMIN")

	// New Flag #2: allow_mini_apps
	ambRes, err := callRPC(t, gw, s1, &tg.MessagesGetAttachMenuBotsRequest{})
	if err != nil || len(ambRes.(*tg.AttachMenuBots).Bots) != 0 {
		t.Fatalf("expected empty attach menu bots when allow_mini_apps=false, got err=%v res=%#v", err, ambRes)
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesRequestSimpleWebViewRequest{Bot: inBotUser, Platform: "tdesktop"})
	assertTGError(t, "requestSimpleWebView", err, 403, "MINI_APPS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesRequestWebViewRequest{Peer: peerU2, Bot: inBotUser, Platform: "tdesktop"})
	assertTGError(t, "requestWebView", err, 403, "MINI_APPS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesRequestMainWebViewRequest{Peer: peerU2, Bot: inBotUser, Platform: "tdesktop"})
	assertTGError(t, "requestMainWebView", err, 403, "MINI_APPS_DISABLED_BY_ADMIN")

	// New Flag #3: allow_message_effects
	effRes, err := callRPC(t, gw, s1, &tg.MessagesGetAvailableEffectsRequest{})
	if err != nil || len(effRes.(*tg.MessagesAvailableEffects).Effects) != 0 {
		t.Fatalf("expected 0 available effects when disabled, got err=%v res=%#v", err, effRes)
	}
	sendEffReq := &tg.MessagesSendMessageRequest{Peer: peerU2, Message: "boom", RandomID: 9602012}
	sendEffReq.SetEffect(5104841245755180586)
	_, err = callRPC(t, gw, s1, sendEffReq)
	assertTGError(t, "sendMessage with effect", err, 403, "MESSAGE_EFFECTS_DISABLED_BY_ADMIN")

	// New Flag #4: allow_scheduled_messages
	schedMsgReq := &tg.MessagesSendMessageRequest{Peer: peerU2, Message: "later", RandomID: 9602013}
	schedMsgReq.SetScheduleDate(int(time.Now().Add(time.Hour).Unix()))
	_, err = callRPC(t, gw, s1, schedMsgReq)
	assertTGError(t, "sendMessage with schedule_date", err, 403, "SCHEDULE_DISABLED_BY_ADMIN")
	schedHistRes, err := callRPC(t, gw, s1, &tg.MessagesGetScheduledHistoryRequest{Peer: peerU2})
	if err != nil || len(schedHistRes.(*tg.MessagesMessages).Messages) != 0 {
		t.Fatalf("expected empty scheduled history when disabled, got err=%v res=%#v", err, schedHistRes)
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendScheduledMessagesRequest{Peer: peerU2, ID: []int{1}})
	assertTGError(t, "sendScheduledMessages", err, 403, "SCHEDULE_DISABLED_BY_ADMIN")

	// New Flag #5: allow_video_avatar (user & channel)
	upProfReq := &tg.PhotosUploadProfilePhotoRequest{}
	upProfReq.SetVideo(inVidFile)
	_, err = callRPC(t, gw, s1, upProfReq)
	assertTGError(t, "photos.uploadProfilePhoto(Video)", err, 403, "VIDEO_AVATAR_DISABLED_BY_ADMIN")

	chPhoto := &tg.InputChatUploadedPhoto{}
	chPhoto.SetVideo(inVidFile)
	_, err = callRPC(t, gw, s1, &tg.ChannelsEditPhotoRequest{Channel: inChGrp, Photo: chPhoto})
	assertTGError(t, "channels.editPhoto(Video)", err, 403, "VIDEO_AVATAR_DISABLED_BY_ADMIN")

	// New Flag #6: allow_video_notes (blocks round video, allows normal video!)
	roundDoc := &tg.InputMediaUploadedDocument{
		File:     inVidFile,
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{RoundMessage: true, Duration: 5, W: 384, H: 384},
		},
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: roundDoc, RandomID: 9602014})
	assertTGError(t, "sendMedia round video note", err, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
	_, err = callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{Peer: peerU2, Media: roundDoc})
	assertTGError(t, "uploadMedia round video note", err, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	// Normal video (RoundMessage: false) still succeeds!
	const uploadVidID2 int64 = 9602993
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: uploadVidID2, FilePart: 0, Bytes: mp4Bytes})
	normalDoc := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: uploadVidID2, Parts: 1, Name: "normal.mp4"},
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{RoundMessage: false, Duration: 5, W: 640, H: 360},
		},
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: normalDoc, RandomID: 9602015}); err != nil {
		t.Fatalf("normal video should succeed when allow_send_video=true & allow_video_notes=false: %v", err)
	}

	// New Flag #7: allow_dice_games
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: &tg.InputMediaDice{Emoticon: "🎲"}, RandomID: 9602016})
	assertTGError(t, "sendMedia InputMediaDice", err, 403, "CHAT_SEND_GAMES_FORBIDDEN")

	// New Flag #8: allow_chat_folders
	dfRes, err := callRPC(t, gw, s1, &tg.MessagesGetDialogFiltersRequest{})
	if err != nil {
		t.Fatalf("getDialogFilters failed: %v", err)
	}
	df := dfRes.(*tg.MessagesDialogFilters)
	if df.TagsEnabled || len(df.Filters) != 1 {
		t.Fatalf("expected only DialogFilterDefault & TagsEnabled=false when allow_chat_folders=false, got %+v", df)
	}
	updFlt := &tg.MessagesUpdateDialogFilterRequest{ID: 2}
	updFlt.SetFilter(&tg.DialogFilter{ID: 2, Title: tg.TextWithEntities{Text: "Work"}, Contacts: true})
	_, err = callRPC(t, gw, s1, updFlt)
	assertTGError(t, "updateDialogFilter", err, 403, "CHAT_FOLDERS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesUpdateDialogFiltersOrderRequest{Order: []int{2}})
	assertTGError(t, "updateDialogFiltersOrder", err, 403, "CHAT_FOLDERS_DISABLED_BY_ADMIN")

	// New Flag #9: allow_chat_themes
	wpRes, err := callRPC(t, gw, s1, &tg.AccountGetWallPapersRequest{})
	if err != nil || len(wpRes.(*tg.AccountWallPapers).Wallpapers) != 0 {
		t.Fatalf("expected empty wallpapers when allow_chat_themes=false, got err=%v res=%#v", err, wpRes)
	}
	thRes, err := callRPC(t, gw, s1, &tg.AccountGetChatThemesRequest{})
	if err != nil || len(thRes.(*tg.AccountThemes).Themes) != 0 {
		t.Fatalf("expected empty chat themes when allow_chat_themes=false, got err=%v res=%#v", err, thRes)
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSetChatWallPaperRequest{Peer: peerU2, Revert: true})
	assertTGError(t, "setChatWallPaper", err, 403, "CHAT_THEMES_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesSetChatThemeRequest{Peer: peerU2, Theme: &tg.InputChatTheme{Emoticon: "🌈"}})
	assertTGError(t, "setChatTheme", err, 403, "CHAT_THEMES_DISABLED_BY_ADMIN")

	// New Flag #10: allow_qr_login
	_, err = callRPC(t, gw, s2, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	assertTGError(t, "auth.exportLoginToken", err, 403, "QR_LOGIN_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.AuthAcceptLoginTokenRequest{Token: []byte("1234567890123456")})
	assertTGError(t, "auth.acceptLoginToken", err, 403, "QR_LOGIN_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s2, &tg.AuthImportLoginTokenRequest{Token: []byte("1234567890123456")})
	assertTGError(t, "auth.importLoginToken", err, 403, "QR_LOGIN_DISABLED_BY_ADMIN")
}

func TestRound26_SavedHistoryPinnedDialogsAndContactsBirthdays(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 960301, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 960302, "test02", "Test123456!")
	s3, u3 := signInTestSession(t, gw, 960303, "admin", "Admin123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u1.UID, u3.UID, "")

	// 1. Send 3 saved messages to InputPeerSelf & verify pagination via messages.getSavedHistory.
	for i := 1; i <= 3; i++ {
		if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerSelf{},
			Message:  "saved note " + string(rune('0'+i)),
			RandomID: int64(9603100 + i),
		}); err != nil {
			t.Fatalf("send saved msg %d: %v", i, err)
		}
	}

	page1Obj, err := callRPC(t, gw, s1, &tg.MessagesGetSavedHistoryRequest{
		Peer:  &tg.InputPeerSelf{},
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("messages.getSavedHistory page1 failed: %v", err)
	}
	slice1, ok := page1Obj.(*tg.MessagesMessagesSlice)
	if !ok || len(slice1.Messages) != 2 || slice1.Count < 3 {
		t.Fatalf("expected MessagesMessagesSlice with 2 msgs & count>=3, got %T len=%d", page1Obj, len(slice1.Messages))
	}
	oldestOnPage1 := slice1.Messages[1].(*tg.Message).ID

	page2Obj, err := callRPC(t, gw, s1, &tg.MessagesGetSavedHistoryRequest{
		Peer:     &tg.InputPeerSelf{},
		OffsetID: oldestOnPage1,
		Limit:    2,
	})
	if err != nil {
		t.Fatalf("messages.getSavedHistory page2 failed: %v", err)
	}
	var page2Count int
	switch v := page2Obj.(type) {
	case *tg.MessagesMessagesSlice:
		page2Count = len(v.Messages)
	case *tg.MessagesMessages:
		page2Count = len(v.Messages)
	}
	if page2Count < 1 {
		t.Fatalf("expected >=1 saved message on page 2, got %d", page2Count)
	}

	// 2. Pin saved dialog & verify messages.getPinnedSavedDialogs returns real SavedDialog.
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleSavedDialogPinRequest{
		Pinned: true,
		Peer:   &tg.InputDialogPeer{Peer: &tg.InputPeerSelf{}},
	}); err != nil {
		t.Fatalf("toggleSavedDialogPin failed: %v", err)
	}
	pinResObj, err := callRPC(t, gw, s1, &tg.MessagesGetPinnedSavedDialogsRequest{})
	if err != nil {
		t.Fatalf("getPinnedSavedDialogs failed: %v", err)
	}
	pinRes := pinResObj.(*tg.MessagesSavedDialogs)
	if len(pinRes.Dialogs) != 1 || len(pinRes.Messages) != 1 {
		t.Fatalf("expected 1 pinned saved dialog & 1 top message, got dialogs=%d msgs=%d", len(pinRes.Dialogs), len(pinRes.Messages))
	}
	sd := pinRes.Dialogs[0].(*tg.SavedDialog)
	if !sd.Pinned || sd.TopMessage <= 0 {
		t.Fatalf("expected Pinned=true & TopMessage>0, got %+v", sd)
	}

	// 3. contacts.getBirthdays returns real contacts' birthdays (with and without year).
	bdayU2 := &tg.AccountUpdateBirthdayRequest{}
	b2 := tg.Birthday{Day: 20, Month: 5}
	b2.SetYear(1995)
	bdayU2.SetBirthday(b2)
	if _, err := callRPC(t, gw, s2, bdayU2); err != nil {
		t.Fatalf("u2 updateBirthday failed: %v", err)
	}
	bdayU3 := &tg.AccountUpdateBirthdayRequest{}
	bdayU3.SetBirthday(tg.Birthday{Day: 8, Month: 11})
	if _, err := callRPC(t, gw, s3, bdayU3); err != nil {
		t.Fatalf("u3 updateBirthday failed: %v", err)
	}

	cbResObj, err := callRPC(t, gw, s1, &tg.ContactsGetBirthdaysRequest{})
	if err != nil {
		t.Fatalf("contacts.getBirthdays failed: %v", err)
	}
	cbRes := cbResObj.(*tg.ContactsContactBirthdays)
	if len(cbRes.Contacts) != 2 || len(cbRes.Users) != 2 {
		t.Fatalf("expected 2 contact birthdays & 2 users, got contacts=%d users=%d", len(cbRes.Contacts), len(cbRes.Users))
	}
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	foundU2, foundU3 := false, false
	for _, cb := range cbRes.Contacts {
		if cb.ContactID == u2ID {
			yr, hasY := cb.Birthday.GetYear()
			if cb.Birthday.Month != 5 || cb.Birthday.Day != 20 || !hasY || yr != 1995 {
				t.Fatalf("unexpected u2 birthday: %+v", cb.Birthday)
			}
			foundU2 = true
		}
		if cb.ContactID == u3ID {
			_, hasY := cb.Birthday.GetYear()
			if cb.Birthday.Month != 11 || cb.Birthday.Day != 8 || hasY {
				t.Fatalf("unexpected u3 birthday: %+v", cb.Birthday)
			}
			foundU3 = true
		}
	}
	if !foundU2 || !foundU3 {
		t.Fatalf("expected both u2 and u3 birthdays, got foundU2=%v foundU3=%v", foundU2, foundU3)
	}
}

func TestRound26_CustomEmojiReactionsRoundTrip(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 960401, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 960402, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "react with custom emoji",
		RandomID: 9604100,
	})
	if err != nil {
		t.Fatalf("sendMessage failed: %v", err)
	}
	var msgTGID int
	for _, u := range sendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			msgTGID = nm.Message.(*tg.Message).ID
		}
	}
	if msgTGID <= 0 {
		t.Fatalf("failed to get sent msgTGID")
	}

	const customDocID int64 = 5368324170671202286
	reactReq := &tg.MessagesSendReactionRequest{
		Peer:  peerU2,
		MsgID: msgTGID,
	}
	reactReq.SetReaction([]tg.ReactionClass{
		&tg.ReactionEmoji{Emoticon: "👍"},
		&tg.ReactionCustomEmoji{DocumentID: customDocID},
	})
	reactRes, err := callRPC(t, gw, s1, reactReq)
	if err != nil {
		t.Fatalf("messages.sendReaction custom emoji failed: %v", err)
	}
	updReacts := reactRes.(*tg.Updates).Updates[0].(*tg.UpdateMessageReactions).Reactions
	foundEmoji, foundCustom := false, false
	for _, rc := range updReacts.Results {
		switch v := rc.Reaction.(type) {
		case *tg.ReactionEmoji:
			if v.Emoticon == "👍" && rc.Count == 1 {
				foundEmoji = true
			}
		case *tg.ReactionCustomEmoji:
			if v.DocumentID == customDocID && rc.Count == 1 {
				foundCustom = true
			}
		}
	}
	if !foundEmoji || !foundCustom {
		t.Fatalf("expected both standard and custom emoji reactions in update, got %+v", updReacts.Results)
	}

	// Filter messages.getMessageReactionsList by custom emoji.
	listReq := &tg.MessagesGetMessageReactionsListRequest{
		Peer:  peerU2,
		ID:    msgTGID,
		Limit: 20,
	}
	listReq.SetReaction(&tg.ReactionCustomEmoji{DocumentID: customDocID})
	listResObj, err := callRPC(t, gw, s1, listReq)
	if err != nil {
		t.Fatalf("getMessageReactionsList failed: %v", err)
	}
	listRes := listResObj.(*tg.MessagesMessageReactionsList)
	if len(listRes.Reactions) != 1 {
		t.Fatalf("expected 1 filtered custom emoji reaction, got %d", len(listRes.Reactions))
	}
	ce, ok := listRes.Reactions[0].Reaction.(*tg.ReactionCustomEmoji)
	if !ok || ce.DocumentID != customDocID {
		t.Fatalf("expected ReactionCustomEmoji(%d), got %#v", customDocID, listRes.Reactions[0].Reaction)
	}
}

func TestRound26_FoldersWallpaperThemeBroadcastAndUnsupportedMedia(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 960501, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 960502, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// Wait briefly so sign-in async 777000 alerts finish before attaching live push pipes.
	time.Sleep(50 * time.Millisecond)

	// Attach a second device for u1 and a live device for u2 to capture real MTProto push broadcasts!
	_, ak1Dev2, cli1Dev2, cleanDev2 := attachLivePushPipe(t, gw, u1.UID, 9605012)
	defer cleanDev2()
	_, ak2Dev1, cli2Dev1, cleanU2 := attachLivePushPipe(t, gw, u2.UID, 9605021)
	defer cleanU2()

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// 1. folders.editPeerFolders returns UpdateFolderPeers AND pushes to u1's second device.
	fpResObj, err := callRPC(t, gw, s1, &tg.FoldersEditPeerFoldersRequest{
		FolderPeers: []tg.InputFolderPeer{{Peer: peerU2, FolderID: 1}},
	})
	if err != nil {
		t.Fatalf("folders.editPeerFolders failed: %v", err)
	}
	fpRes := fpResObj.(*tg.Updates)
	if len(fpRes.Updates) == 0 {
		t.Fatalf("expected non-empty Updates from folders.editPeerFolders")
	}
	if ufp, ok := fpRes.Updates[0].(*tg.UpdateFolderPeers); !ok || len(ufp.FolderPeers) != 1 || ufp.FolderPeers[0].FolderID != 1 {
		t.Fatalf("expected UpdateFolderPeers(folderID=1), got %#v", fpRes.Updates[0])
	}
	// Verify u1's second device received the pushed UpdateFolderPeers frame.
	pushedFolderBuf := readPushedTL(t, gw, ak1Dev2, cli1Dev2, 2*time.Second)
	var pushedFolderUpds tg.Updates
	if err := pushedFolderUpds.Decode(pushedFolderBuf); err != nil {
		t.Fatalf("decode pushed UpdateFolderPeers: %v", err)
	}
	if len(pushedFolderUpds.Updates) == 0 {
		t.Fatalf("expected UpdateFolderPeers in second-device push")
	}
	if _, ok := pushedFolderUpds.Updates[0].(*tg.UpdateFolderPeers); !ok {
		t.Fatalf("expected *tg.UpdateFolderPeers on dev2, got %T", pushedFolderUpds.Updates[0])
	}

	// 2. messages.setChatWallPaper(ForBoth: true) returns UpdatePeerWallpaper AND pushes to dev2 & peer u2.
	wpReq := &tg.MessagesSetChatWallPaperRequest{
		Peer:    peerU2,
		ForBoth: true,
	}
	wpReq.SetWallpaper(&tg.InputWallPaperSlug{Slug: builtinWallpapers[0].Slug})
	wpResObj, err := callRPC(t, gw, s1, wpReq)
	if err != nil {
		t.Fatalf("messages.setChatWallPaper failed: %v", err)
	}
	wpRes := wpResObj.(*tg.Updates)
	if len(wpRes.Updates) == 0 {
		t.Fatalf("expected UpdatePeerWallpaper from setChatWallPaper")
	}
	if upw, ok := wpRes.Updates[0].(*tg.UpdatePeerWallpaper); !ok || upw.Wallpaper == nil {
		t.Fatalf("expected UpdatePeerWallpaper with Wallpaper, got %#v", wpRes.Updates[0])
	}
	pushedWPDev2Buf := readPushedTL(t, gw, ak1Dev2, cli1Dev2, 2*time.Second)
	var pushedWPDev2 tg.Updates
	if err := pushedWPDev2.Decode(pushedWPDev2Buf); err != nil {
		t.Fatalf("decode dev2 wallpaper push: %v", err)
	}
	if _, ok := pushedWPDev2.Updates[0].(*tg.UpdatePeerWallpaper); !ok {
		t.Fatalf("expected UpdatePeerWallpaper on dev2, got %T", pushedWPDev2.Updates[0])
	}
	pushedWPU2Buf := readPushedTL(t, gw, ak2Dev1, cli2Dev1, 2*time.Second)
	var pushedWPU2 tg.Updates
	if err := pushedWPU2.Decode(pushedWPU2Buf); err != nil {
		t.Fatalf("decode u2 wallpaper push: %v", err)
	}
	if upwPeer, ok := pushedWPU2.Updates[0].(*tg.UpdatePeerWallpaper); !ok || !upwPeer.WallpaperOverridden {
		t.Fatalf("expected UpdatePeerWallpaper{WallpaperOverridden:true} on peer u2, got %#v", pushedWPU2.Updates[0])
	}

	// 3. messages.setChatTheme returns UpdateNewMessage with MessageActionSetChatTheme AND pushes to peer u2.
	thResObj, err := callRPC(t, gw, s1, &tg.MessagesSetChatThemeRequest{
		Peer:  peerU2,
		Theme: &tg.InputChatTheme{Emoticon: "🌈"},
	})
	if err != nil {
		t.Fatalf("messages.setChatTheme failed: %v", err)
	}
	thRes := thResObj.(*tg.Updates)
	if len(thRes.Updates) == 0 {
		t.Fatalf("expected non-empty Updates from setChatTheme")
	}
	nmTheme, ok := thRes.Updates[0].(*tg.UpdateNewMessage)
	if !ok {
		t.Fatalf("expected UpdateNewMessage from setChatTheme, got %T", thRes.Updates[0])
	}
	svcTheme, ok := nmTheme.Message.(*tg.MessageService)
	if !ok {
		t.Fatalf("expected MessageService from setChatTheme, got %T", nmTheme.Message)
	}
	actTheme, ok := svcTheme.Action.(*tg.MessageActionSetChatTheme)
	if !ok {
		t.Fatalf("expected MessageActionSetChatTheme, got %T", svcTheme.Action)
	}
	if ct, ok := actTheme.Theme.(*tg.ChatTheme); !ok || ct.Emoticon != "🌈" {
		t.Fatalf("expected ChatTheme{Emoticon:🌈}, got %#v", actTheme.Theme)
	}
	// Verify peer u2 received the chat theme service update push!
	pushedThemeU2Buf := readPushedTL(t, gw, ak2Dev1, cli2Dev1, 2*time.Second)
	var pushedThemeU2 tg.Updates
	if err := pushedThemeU2.Decode(pushedThemeU2Buf); err != nil {
		t.Fatalf("decode u2 theme push: %v", err)
	}
	if len(pushedThemeU2.Updates) == 0 {
		t.Fatalf("expected non-empty theme push to peer u2")
	}

	// 4. Default-off location/contact media MUST return exact 403 flags and unsupported media MUST return 400 MEDIA_INVALID (never plain text!).
	unsupportedCases := []struct {
		name     string
		media    tg.InputMediaClass
		wantCode int
		wantType string
	}{
		{"GeoPoint", &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 31.23, Long: 121.47}}, 403, "LOCATION_SHARE_FORBIDDEN"},
		{"GeoLive", &tg.InputMediaGeoLive{GeoPoint: &tg.InputGeoPoint{Lat: 31.23, Long: 121.47}}, 403, "LOCATION_SHARE_FORBIDDEN"},
		{"Venue", &tg.InputMediaVenue{GeoPoint: &tg.InputGeoPoint{Lat: 31.23, Long: 121.47}, Title: "HQ", Address: "Main St"}, 403, "LOCATION_SHARE_FORBIDDEN"},
		{"Contact", &tg.InputMediaContact{PhoneNumber: "+8613800000000", FirstName: "Test"}, 403, "CONTACT_SHARE_FORBIDDEN"},
		{"Game", &tg.InputMediaGame{ID: &tg.InputGameShortName{BotID: &tg.InputUserEmpty{}, ShortName: "chess"}}, 400, "MEDIA_INVALID"},
		{"Story", &tg.InputMediaStory{Peer: peerU2, ID: 1}, 400, "MEDIA_INVALID"},
		{"PaidMedia", &tg.InputMediaPaidMedia{StarsAmount: 10, ExtendedMedia: []tg.InputMediaClass{}}, 400, "MEDIA_INVALID"},
	}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	beforeMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 50)
	for idx, tc := range unsupportedCases {
		_, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    tc.media,
			Message:  "should not persist " + tc.name,
			RandomID: int64(9605900 + idx),
		})
		assertTGError(t, "unsupported InputMedia"+tc.name, err, tc.wantCode, tc.wantType)
	}
	afterMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 50)
	if len(afterMsgs) != len(beforeMsgs) {
		t.Fatalf("unsupported media leaked %d plain-text messages into DM history", len(afterMsgs)-len(beforeMsgs))
	}
}
