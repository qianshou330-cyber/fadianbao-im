package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
)

func TestRound4VoiceStreamingUploadFixAndTranscribeAudio(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound3TestGateway(t)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")

	sess1 := newTestLiveSession(u1.UID, 41001, 41001)
	sess2 := newTestLiveSession(u2.UID, 41002, 41002)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	u1TGID := gw.idMap.RegisterUser(u1)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}

	// 1. Reject invalid part/totalParts (< -1 or part >= totalParts when totalParts > 0)
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveBigFilePartRequest{
		FileID: 7701, FilePart: 0, FileTotalParts: -2, Bytes: []byte("abc"),
	}); err == nil {
		t.Fatalf("expected totalParts=-2 to be rejected")
	}
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveBigFilePartRequest{
		FileID: 7702, FilePart: 2, FileTotalParts: 2, Bytes: []byte("abc"),
	}); err == nil {
		t.Fatalf("expected partIdx >= totalParts to be rejected")
	}

	// 2. Seed a legacy poisoned SHA-256 row (iOS file.jpg saved as image/jpeg) for the exact same OGG bytes!
	part0 := []byte("OggS\x00\x02streaming-voice-chunk-0-")
	part1 := []byte("streaming-voice-chunk-1-opus-end")
	fullVoice := append(append([]byte(nil), part0...), part1...)
	sum := sha256.Sum256(fullVoice)
	shaHex := hex.EncodeToString(sum[:])
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "m_legacy_poisoned_jpg",
		UploaderUID: u1.UID,
		Kind:        "file",
		FileName:    "file.jpg",
		MimeType:    "image/jpeg",
		SizeBytes:   int64(len(fullVoice)),
		SHA256:      shaHex,
		StorageKey:  "m_legacy_poisoned_jpg.jpg",
	})

	// 3. Streaming voice upload with FileTotalParts = -1 (Android FileUploadOperation / iOS Download.swift)
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveBigFilePartRequest{
		FileID: 7777, FilePart: 0, FileTotalParts: -1, Bytes: part0,
	}); err != nil {
		t.Fatalf("streaming voice part 0 (totalParts=-1) MUST succeed, got: %v", err)
	}

	waveform := []byte{0x12, 0x34, 0x56, 0x78, 0x9a}
	audioAttr := &tg.DocumentAttributeAudio{Voice: true, Duration: 7}
	audioAttr.SetWaveform(waveform)
	voiceMedia := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFileBig{ID: 7777, Parts: 2, Name: "file.jpg"}, // iOS hardcoded file.jpg!
		MimeType: "audio/ogg",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: "file.jpg"},
			audioAttr,
		},
	}

	// 4. Premature send before part 1 arrives MUST fail WITHOUT deleting part 0 from g.uploads!
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: voiceMedia, RandomID: 90001,
	}); err == nil {
		t.Fatalf("expected missing part 1 to fail commit")
	}

	// Now upload part 1 with FileTotalParts = -1 and retry send — MUST succeed!
	if _, err := callRPC(t, gw, sess1, &tg.UploadSaveBigFilePartRequest{
		FileID: 7777, FilePart: 1, FileTotalParts: -1, Bytes: part1,
	}); err != nil {
		t.Fatalf("streaming voice part 1 failed: %v", err)
	}
	sendRes, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: voiceMedia, RandomID: 90002,
	})
	if err != nil {
		t.Fatalf("retry MessagesSendMedia after part 1 failed (buffer was prematurely deleted!): %v", err)
	}
	if sendRes == nil {
		t.Fatalf("nil Updates from voice send")
	}

	// 5. Verify history as recipient (u2): mDoc.Voice==true, audio/ogg, voice.ogg (NOT file.jpg), Waveform preserved, NOT poisoned ID!
	histRes, err := callRPC(t, gw, sess2, &tg.MessagesGetHistoryRequest{Peer: peerU1, Limit: 10})
	if err != nil {
		t.Fatalf("MessagesGetHistory: %v", err)
	}
	hist := histRes.(*tg.MessagesMessages)
	if len(hist.Messages) == 0 {
		t.Fatalf("expected voice message in history")
	}
	tgMsg := hist.Messages[0].(*tg.Message)
	mDoc, ok := tgMsg.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("expected MessageMediaDocument, got %T", tgMsg.Media)
	}
	if !mDoc.GetVoice() {
		t.Fatalf("expected mDoc.GetVoice() == true")
	}
	doc := mDoc.Document.(*tg.Document)
	if doc.MimeType != "audio/ogg" {
		t.Fatalf("expected audio/ogg (NOT poisoned image/jpeg), got %q", doc.MimeType)
	}
	goFileID := gw.idMap.ResolveGoFileID(doc.ID)
	if goFileID == "m_legacy_poisoned_jpg" {
		t.Fatalf("dedup returned legacy poisoned image/jpeg row instead of clean .ogg!")
	}
	mf, err := st.GetMediaFile(ctx, goFileID)
	if err != nil || !strings.HasSuffix(mf.StorageKey, ".ogg") {
		t.Fatalf("expected clean .ogg storage key, got %+v err=%v", mf, err)
	}
	var gotAudio *tg.DocumentAttributeAudio
	var gotFilename string
	for _, a := range doc.Attributes {
		switch v := a.(type) {
		case *tg.DocumentAttributeAudio:
			gotAudio = v
		case *tg.DocumentAttributeFilename:
			gotFilename = v.FileName
		}
	}
	if gotFilename != "voice.ogg" {
		t.Fatalf("expected normalized filename voice.ogg (never iOS file.jpg), got %q", gotFilename)
	}
	if gotAudio == nil || !gotAudio.Voice || gotAudio.Duration != 7 {
		t.Fatalf("unexpected audio attr: %+v", gotAudio)
	}
	gotWF, hasWF := gotAudio.GetWaveform()
	if !hasWF || !bytes.Equal(gotWF, waveform) {
		t.Fatalf("expected waveform %x preserved, got %x (has=%v)", waveform, gotWF, hasWF)
	}

	// 6. Test messages.transcribeAudio via mock Gemini
	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"测试语音转文字成功"}]}}]}`))
	}))
	defer mockGemini.Close()
	gw.apiSrv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = mockGemini.URL
	sys.TranslateAPIKey = "AQ.dummy-mtproto-test-key"
	sys.Features.AllowVoiceTranscription = true
	_ = st.UpdateSettings(ctx, sys)

	trRes, err := callRPC(t, gw, sess2, &tg.MessagesTranscribeAudioRequest{
		Peer:  peerU1,
		MsgID: tgMsg.ID,
	})
	if err != nil {
		t.Fatalf("MessagesTranscribeAudio failed: %v", err)
	}
	trAudio := trRes.(*tg.MessagesTranscribedAudio)
	if trAudio.TranscriptionID != int64(tgMsg.ID) || trAudio.Text != "测试语音转文字成功" {
		t.Fatalf("unexpected TranscribedAudio: %+v", trAudio)
	}
}

func TestRound4LargeFileDiskSpillUpload(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound3TestGateway(t)
	gw.cfg.MaxUploadMB = 500

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	sess1 := newTestLiveSession(u1.UID, 42001, 42001)

	// Upload 5 MB (10 parts x 512 KB) to trigger disk spilling (> 4 MB threshold)
	const parts = 10
	const partSize = 512 * 1024
	const fileID = int64(88881)
	expectedHasher := sha256.New()
	for i := 0; i < parts; i++ {
		chunk := bytes.Repeat([]byte{byte('A' + i)}, partSize)
		expectedHasher.Write(chunk)
		if _, err := callRPC(t, gw, sess1, &tg.UploadSaveBigFilePartRequest{
			FileID:         fileID,
			FilePart:       i,
			FileTotalParts: -1,
			Bytes:          chunk,
		}); err != nil {
			t.Fatalf("upload part %d: %v", i, err)
		}
	}

	// Verify uploadBuffer spilled to disk & cleared RAM map
	gw.uploadsMu.Lock()
	buf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: fileID}]
	if buf == nil || buf.spillFile == nil || buf.spillPath == "" || buf.parts != nil {
		gw.uploadsMu.Unlock()
		t.Fatalf("expected >4MB upload to spill to disk and clear RAM parts map, got %+v", buf)
	}
	spillPath := buf.spillPath
	gw.uploadsMu.Unlock()

	// Commit file via Saved Messages sendMedia
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedDocument{
			File:       &tg.InputFileBig{ID: fileID, Parts: parts, Name: "large_video.mp4"},
			MimeType:   "video/mp4",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "large_video.mp4"}},
		},
		RandomID: 88882,
	}); err != nil {
		t.Fatalf("commit large spilled upload failed: %v", err)
	}

	// Verify temp spill file was cleaned up after commit!
	if _, err := os.Stat(spillPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp spill file %s to be deleted after commit, stat err=%v", spillPath, err)
	}
	// Verify saved MediaFile has exact 5 MB size and SHA-256!
	expectedSHA := hex.EncodeToString(expectedHasher.Sum(nil))
	mf, err := st.GetMediaFileBySHA256(ctx, expectedSHA)
	if err != nil || mf == nil || mf.SizeBytes != parts*partSize || mf.MimeType != "video/mp4" {
		t.Fatalf("unexpected committed large media file: %+v err=%v", mf, err)
	}
}

func TestRound4MTProtoUnifiedSMSAuthAndPasswordCompat(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound3TestGateway(t)

	var mu sync.Mutex
	lastCode := ""
	codeRe := regexp.MustCompile(`\d{6}`)
	mockSMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		lastCode = codeRe.FindString(r.FormValue("content"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","Message":"ok","RemainPoint":500,"TaskID":"t_mt","SuccessCounts":1}`))
	}))
	defer mockSMS.Close()

	gw.apiSrv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeSMSAndInvite
	sys.SMSEnabled = true
	sys.SMSGatewayURL = mockSMS.URL + "/v2sms.aspx"
	sys.SMSUserID = "101"
	sys.SMSAccount = "demoacct"
	sys.SMSPassword = "demopass"
	_ = st.UpdateSettings(ctx, sys)

	adminUser, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	adminInv, _ := st.EnsureAdminInviteCode(ctx, adminUser.UID)

	// 1. MTProto auth.sendCode with "sms-auth:+8613900001234|<invite>" -> SMS OTP
	unauthSess := newTestLiveSession("", 43001, 43001)
	sentRes, err := callRPC(t, gw, unauthSess, &tg.AuthSendCodeRequest{
		PhoneNumber: "sms-auth:+8613900001234|" + adminInv.Code,
	})
	if err != nil {
		t.Fatalf("AuthSendCode(sms-auth): %v", err)
	}
	sent := sentRes.(*tg.AuthSentCode)
	if _, ok := sent.Type.(*tg.AuthSentCodeTypeSMS); !ok {
		t.Fatalf("expected AuthSentCodeTypeSMS, got %T", sent.Type)
	}
	if !strings.HasPrefix(sent.PhoneCodeHash, "fdb-sms-auth:13900001234|"+adminInv.Code+"|") {
		t.Fatalf("unexpected PhoneCodeHash: %q", sent.PhoneCodeHash)
	}
	mu.Lock()
	code := lastCode
	mu.Unlock()

	// 2. MTProto auth.signIn with PhoneCodeHash="fdb-sms-auth:..." -> auto-registers & returns AuthAuthorization!
	authRes, err := callRPC(t, gw, unauthSess, &tg.AuthSignInRequest{
		PhoneNumber:   "+8613900001234",
		PhoneCodeHash: sent.PhoneCodeHash,
		PhoneCode:     code,
	})
	if err != nil {
		t.Fatalf("AuthSignIn(sms-auth): %v", err)
	}
	authObj := authRes.(*tg.AuthAuthorization)
	newTGUser := authObj.User.(*tg.User)
	if newTGUser.FirstName != "用户1234" || unauthSess.getUserUID() == "" {
		t.Fatalf("unexpected auto-registered MTProto user: %+v uid=%q", newTGUser, unauthSess.getUserUID())
	}
	if !st.IsFriend(ctx, unauthSess.getUserUID(), adminUser.UID) {
		t.Fatalf("expected MTProto auto-registered user to auto-friend inviting admin")
	}

	// 3. Password login ("fdb-login") for admin stays 100% intact!
	adminSess := newTestLiveSession("", 43002, 43002)
	if _, err := callRPC(t, gw, adminSess, &tg.AuthSignInRequest{
		PhoneNumber:   "admin",
		PhoneCodeHash: "fdb-login",
		PhoneCode:     "Admin123456!",
	}); err != nil {
		t.Fatalf("admin password AuthSignIn regression: %v", err)
	}
}

func TestRound4ParityChatlistsTopicsStoriesWallpapersBirthdayAdminLogAndLangpackV5(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound3TestGateway(t)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")

	sess1 := newTestLiveSession(u1.UID, 44001, 44001)
	sess2 := newTestLiveSession(u2.UID, 44002, 44002)
	u1TGID := gw.idMap.RegisterUser(u1)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// Create a group owned by u1 (u2 not yet a member, so chatlist join tests auto-join!)
	grp := &models.Group{
		GroupID:     "g_r4_parity",
		Name:        "Parity Group",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID},
		MemberCount: 1,
		CreatedAt:   time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	peerGrp := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	// ---- 1. Full DialogFilter flags + chatlists.* ----
	df := &tg.DialogFilter{
		Contacts:        true,
		NonContacts:     false,
		Groups:          true,
		Broadcasts:      true,
		Bots:            true,
		ExcludeMuted:    true,
		ExcludeRead:     true,
		ExcludeArchived: true,
		ID:              2,
		Title:           tg.TextWithEntities{Text: "核心分组"},
		PinnedPeers:     []tg.InputPeerClass{peerGrp},
		IncludePeers:    []tg.InputPeerClass{peerGrp},
		ExcludePeers:    []tg.InputPeerClass{peerU2},
	}
	df.SetEmoticon("🔥")
	df.SetColor(4)
	updFltReq := &tg.MessagesUpdateDialogFilterRequest{ID: 2}
	updFltReq.SetFilter(df)
	if _, err := callRPC(t, gw, sess1, updFltReq); err != nil {
		t.Fatalf("MessagesUpdateDialogFilter: %v", err)
	}
	gotFltsRes, err := callRPC(t, gw, sess1, &tg.MessagesGetDialogFiltersRequest{})
	if err != nil {
		t.Fatalf("MessagesGetDialogFilters: %v", err)
	}
	gotFlts := gotFltsRes.(*tg.MessagesDialogFilters)
	var foundDF *tg.DialogFilter
	for _, f := range gotFlts.Filters {
		if v, ok := f.(*tg.DialogFilter); ok && v.ID == 2 {
			foundDF = v
		}
	}
	if foundDF == nil || !foundDF.Contacts || !foundDF.Groups || !foundDF.Broadcasts || !foundDF.Bots ||
		!foundDF.ExcludeMuted || !foundDF.ExcludeRead || !foundDF.ExcludeArchived ||
		len(foundDF.PinnedPeers) != 1 || len(foundDF.ExcludePeers) != 1 {
		t.Fatalf("DialogFilter flags did not round-trip: %+v", foundDF)
	}
	if col, ok := foundDF.GetColor(); !ok || col != 4 {
		t.Fatalf("expected DialogFilter Color=4, got %d (ok=%v)", col, ok)
	}

	expRes, err := callRPC(t, gw, sess1, &tg.ChatlistsExportChatlistInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Title:    "核心团队群组",
		Peers:    []tg.InputPeerClass{peerGrp},
	})
	if err != nil {
		t.Fatalf("ChatlistsExportChatlistInvite: %v", err)
	}
	expInv := expRes.(*tg.ChatlistsExportedChatlistInvite)
	slug := extractChatlistSlug(expInv.Invite.URL)
	if slug == "" || len(expInv.Invite.Peers) != 1 {
		t.Fatalf("unexpected exported chatlist invite: %+v", expInv.Invite)
	}

	chkRes, err := callRPC(t, gw, sess2, &tg.ChatlistsCheckChatlistInviteRequest{Slug: slug})
	if err != nil {
		t.Fatalf("ChatlistsCheckChatlistInvite: %v", err)
	}
	if ci, ok := chkRes.(*tg.ChatlistsChatlistInvite); !ok || len(ci.Peers) != 1 {
		t.Fatalf("expected ChatlistsChatlistInvite with 1 peer, got %T %+v", chkRes, chkRes)
	}

	if _, err := callRPC(t, gw, sess2, &tg.ChatlistsJoinChatlistInviteRequest{
		Slug:  slug,
		Peers: []tg.InputPeerClass{peerGrp},
	}); err != nil {
		t.Fatalf("ChatlistsJoinChatlistInvite: %v", err)
	}
	if !st.IsGroupMember(ctx, grp.GroupID, u2.UID) {
		t.Fatalf("expected u2 to auto-join group via chatlist invite")
	}
	listInvRes, err := callRPC(t, gw, sess1, &tg.ChatlistsGetExportedInvitesRequest{Chatlist: tg.InputChatlistDialogFilter{FilterID: 2}})
	if err != nil || len(listInvRes.(*tg.ChatlistsExportedInvites).Invites) != 1 {
		t.Fatalf("expected 1 exported chatlist invite, got %+v err=%v", listInvRes, err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.ChatlistsDeleteExportedInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Slug:     slug,
	}); err != nil {
		t.Fatalf("ChatlistsDeleteExportedInvite: %v", err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.ChatlistsLeaveChatlistRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
	}); err != nil {
		t.Fatalf("ChatlistsLeaveChatlist: %v", err)
	}

	// ---- 2. Forum Topics ----
	toggleRes, err := callRPC(t, gw, sess1, &tg.ChannelsToggleForumRequest{Channel: inCh, Enabled: true})
	if err != nil {
		t.Fatalf("ChannelsToggleForum: %v", err)
	}
	toggleChats := toggleRes.(*tg.Updates).Chats
	if len(toggleChats) == 0 || !toggleChats[0].(*tg.Channel).Forum {
		t.Fatalf("expected Channel.Forum=true after toggleForum")
	}

	createTopicRes, err := callRPC(t, gw, sess1, &tg.MessagesCreateForumTopicRequest{
		Peer:      peerGrp,
		Title:     "版本发布讨论",
		IconColor: 0x6FB9F0,
		RandomID:  55001,
	})
	if err != nil {
		t.Fatalf("MessagesCreateForumTopic: %v", err)
	}
	var topicID int
	for _, u := range createTopicRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			topicID = nm.Message.GetID()
		}
	}
	if topicID <= 0 {
		t.Fatalf("expected positive topicID from createForumTopic")
	}
	// Send a message inside the topic and verify MessageReplyHeader.ForumTopic
	topicMsgReq := &tg.MessagesSendMessageRequest{Peer: peerGrp, Message: "话题内第一条消息", RandomID: 55002}
	inReply := &tg.InputReplyToMessage{ReplyToMsgID: topicID}
	inReply.SetTopMsgID(topicID)
	topicMsgReq.SetReplyTo(inReply)
	if _, err := callRPC(t, gw, sess1, topicMsgReq); err != nil {
		t.Fatalf("send message in forum topic: %v", err)
	}
	topicsRes, err := callRPC(t, gw, sess1, &tg.MessagesGetForumTopicsRequest{Peer: peerGrp, Limit: 20})
	if err != nil {
		t.Fatalf("MessagesGetForumTopics: %v", err)
	}
	if len(topicsRes.(*tg.MessagesForumTopics).Topics) != 1 {
		t.Fatalf("expected 1 forum topic, got %d", len(topicsRes.(*tg.MessagesForumTopics).Topics))
	}
	byIDRes, err := callRPC(t, gw, sess1, &tg.MessagesGetForumTopicsByIDRequest{Peer: peerGrp, Topics: []int{topicID}})
	if err != nil || len(byIDRes.(*tg.MessagesForumTopics).Topics) != 1 {
		t.Fatalf("MessagesGetForumTopicsByID failed: %v", err)
	}
	editReq := &tg.MessagesEditForumTopicRequest{Peer: peerGrp, TopicID: topicID}
	editReq.SetTitle("版本发布讨论·已更新")
	editReq.SetClosed(true)
	if _, err := callRPC(t, gw, sess1, editReq); err != nil {
		t.Fatalf("MessagesEditForumTopic: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesUpdatePinnedForumTopicRequest{Peer: peerGrp, TopicID: topicID, Pinned: true}); err != nil {
		t.Fatalf("MessagesUpdatePinnedForumTopic: %v", err)
	}
	afterTopic := byIDRes.(*tg.MessagesForumTopics)
	_ = afterTopic
	histGrpRes, _ := callRPC(t, gw, sess1, &tg.MessagesGetHistoryRequest{Peer: peerGrp, Limit: 10})
	histGrp := histGrpRes.(*tg.MessagesChannelMessages)
	if len(histGrp.Messages) == 0 {
		t.Fatalf("expected message in forum history")
	}
	rh, ok := histGrp.Messages[0].(*tg.Message).ReplyTo.(*tg.MessageReplyHeader)
	if !ok || !rh.ForumTopic || rh.ReplyToTopID != topicID {
		t.Fatalf("expected MessageReplyHeader{ForumTopic:true, ReplyToTopID:%d}, got %+v", topicID, histGrp.Messages[0].(*tg.Message).ReplyTo)
	}

	// ---- 3. 24h Stories / Moments (stories.*) ----
	canRes, err := callRPC(t, gw, sess1, &tg.StoriesCanSendStoryRequest{Peer: &tg.InputPeerSelf{}})
	if err != nil || canRes.(*tg.StoriesCanSendStoryCount).CountRemains <= 0 {
		t.Fatalf("StoriesCanSendStory failed: %+v err=%v", canRes, err)
	}
	// Upload a small photo for story
	_, _ = callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{FileID: 66001, FilePart: 0, Bytes: []byte("fake-jpeg-story-bytes")})
	sendStoryReq := &tg.StoriesSendStoryRequest{
		Peer:         &tg.InputPeerSelf{},
		Media:        &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 66001, Parts: 1, Name: "story.jpg"}},
		PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
		RandomID:     66002,
	}
	sendStoryReq.SetCaption("今日份好心情")
	stUpdRes, err := callRPC(t, gw, sess1, sendStoryReq)
	if err != nil {
		t.Fatalf("StoriesSendStory: %v", err)
	}
	storyItem := stUpdRes.(*tg.Updates).Updates[0].(*tg.UpdateStory).Story.(*tg.StoryItem)
	allStRes, err := callRPC(t, gw, sess2, &tg.StoriesGetAllStoriesRequest{})
	if err != nil || len(allStRes.(*tg.StoriesAllStories).PeerStories) == 0 {
		t.Fatalf("StoriesGetAllStories failed: %+v err=%v", allStRes, err)
	}
	peerStRes, err := callRPC(t, gw, sess2, &tg.StoriesGetPeerStoriesRequest{Peer: peerU1})
	if err != nil || len(peerStRes.(*tg.StoriesPeerStories).Stories.Stories) != 1 {
		t.Fatalf("StoriesGetPeerStories failed: %+v err=%v", peerStRes, err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.StoriesReadStoriesRequest{Peer: peerU1, MaxID: storyItem.ID}); err != nil {
		t.Fatalf("StoriesReadStories: %v", err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.StoriesIncrementStoryViewsRequest{Peer: peerU1, ID: []int{storyItem.ID}}); err != nil {
		t.Fatalf("StoriesIncrementStoryViews: %v", err)
	}
	viewsRes, err := callRPC(t, gw, sess1, &tg.StoriesGetStoryViewsListRequest{Peer: &tg.InputPeerSelf{}, ID: storyItem.ID, Limit: 20})
	if err != nil || viewsRes.(*tg.StoriesStoryViewsList).ViewsCount != 1 {
		t.Fatalf("expected 1 story viewer, got %+v err=%v", viewsRes, err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.StoriesTogglePinnedRequest{Peer: &tg.InputPeerSelf{}, ID: []int{storyItem.ID}, Pinned: true}); err != nil {
		t.Fatalf("StoriesTogglePinned: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.StoriesDeleteStoriesRequest{Peer: &tg.InputPeerSelf{}, ID: []int{storyItem.ID}}); err != nil {
		t.Fatalf("StoriesDeleteStories: %v", err)
	}

	// ---- 4. Wallpapers / Chat Themes, Birthday, Multi-Avatar Gallery ----
	wpsRes, err := callRPC(t, gw, sess1, &tg.AccountGetWallPapersRequest{})
	if err != nil || len(wpsRes.(*tg.AccountWallPapers).Wallpapers) == 0 {
		t.Fatalf("AccountGetWallPapers empty: %+v err=%v", wpsRes, err)
	}
	themesRes, err := callRPC(t, gw, sess1, &tg.AccountGetChatThemesRequest{})
	if err != nil || len(themesRes.(*tg.AccountThemes).Themes) == 0 {
		t.Fatalf("AccountGetChatThemes empty: %+v err=%v", themesRes, err)
	}
	setWPReq := &tg.MessagesSetChatWallPaperRequest{Peer: peerU2, ForBoth: true}
	setWPReq.SetWallpaper(&tg.InputWallPaperSlug{Slug: "fdb_ocean_blue"})
	if _, err := callRPC(t, gw, sess1, setWPReq); err != nil {
		t.Fatalf("MessagesSetChatWallPaper: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSetChatThemeRequest{Peer: peerU2, Theme: &tg.InputChatTheme{Emoticon: "🌊"}}); err != nil {
		t.Fatalf("MessagesSetChatTheme(DM): %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesSetChatThemeRequest{Peer: peerGrp, Theme: &tg.InputChatTheme{Emoticon: "🔥"}}); err != nil {
		t.Fatalf("MessagesSetChatTheme(Group): %v", err)
	}

	bday := tg.Birthday{Day: 18, Month: 8}
	bday.SetYear(1996)
	updBdayReq := &tg.AccountUpdateBirthdayRequest{}
	updBdayReq.SetBirthday(bday)
	if _, err := callRPC(t, gw, sess2, updBdayReq); err != nil {
		t.Fatalf("AccountUpdateBirthday: %v", err)
	}

	fullU2Res, err := callRPC(t, gw, sess1, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}})
	if err != nil {
		t.Fatalf("UsersGetFullUser: %v", err)
	}
	fullU2 := fullU2Res.(*tg.UsersUserFull).FullUser
	if gotB, ok := fullU2.GetBirthday(); !ok || gotB.Month != 8 || gotB.Day != 18 {
		t.Fatalf("expected UserFull.Birthday 8/18, got %+v ok=%v", gotB, ok)
	}
	if gotTh, ok := fullU2.GetTheme(); !ok || gotTh.(*tg.ChatTheme).Emoticon != "🌊" {
		t.Fatalf("expected UserFull.Theme=🌊, got %+v ok=%v", gotTh, ok)
	}
	if _, ok := fullU2.GetWallpaper(); !ok {
		t.Fatalf("expected UserFull.Wallpaper set")
	}

	fullChRes, err := callRPC(t, gw, sess1, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("ChannelsGetFullChannel: %v", err)
	}
	if fullCh := fullChRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull); fullCh.ThemeEmoticon != "🔥" {
		t.Fatalf("expected ChannelFull.ThemeEmoticon=🔥, got %q", fullCh.ThemeEmoticon)
	}

	// Upload 2 distinct avatars for u1 -> photos.getUserPhotos returns BOTH!
	for i, content := range []string{"avatar-bytes-v1", "avatar-bytes-v2"} {
		fid := int64(70001 + i)
		_, _ = callRPC(t, gw, sess1, &tg.UploadSaveFilePartRequest{FileID: fid, FilePart: 0, Bytes: []byte(content)})
		upReq := &tg.PhotosUploadProfilePhotoRequest{}
		upReq.SetFile(&tg.InputFile{ID: fid, Parts: 1, Name: "av.jpg"})
		if _, err := callRPC(t, gw, sess1, upReq); err != nil {
			t.Fatalf("PhotosUploadProfilePhoto %d: %v", i, err)
		}
	}
	uphotosRes, err := callRPC(t, gw, sess1, &tg.PhotosGetUserPhotosRequest{UserID: &tg.InputUserSelf{}, Limit: 10})
	if err != nil || len(uphotosRes.(*tg.PhotosPhotos).Photos) < 2 {
		t.Fatalf("expected multi-avatar gallery with >=2 photos, got %+v err=%v", uphotosRes, err)
	}

	// ---- 5. Group Admin Audit Log (channels.getAdminLog) ----
	if _, err := callRPC(t, gw, sess1, &tg.ChannelsEditTitleRequest{Channel: inCh, Title: "Parity Group Renamed"}); err != nil {
		t.Fatalf("ChannelsEditTitle: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.MessagesEditChatAboutRequest{Peer: peerGrp, About: "Updated About"}); err != nil {
		t.Fatalf("MessagesEditChatAbout: %v", err)
	}
	if _, err := callRPC(t, gw, sess1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  peerU2,
		BannedRights: tg.ChatBannedRights{ViewMessages: true, UntilDate: 2147483647},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned(kick): %v", err)
	}
	adminLogRes, err := callRPC(t, gw, sess1, &tg.ChannelsGetAdminLogRequest{Channel: inCh, Limit: 20})
	if err != nil {
		t.Fatalf("ChannelsGetAdminLog: %v", err)
	}
	adminLog := adminLogRes.(*tg.ChannelsAdminLogResults)
	if len(adminLog.Events) < 4 {
		raw, _ := json.Marshal(adminLog.Events)
		t.Fatalf("expected >=4 admin log events (toggleForum, editTitle, editAbout, kick), got %d: %s", len(adminLog.Events), string(raw))
	}

	// ---- 6. LangPack v5 Consumer Jargon Purge ----
	lpRes, err := callRPC(t, gw, sess1, &tg.LangpackGetLangPackRequest{LangPack: "tdesktop", LangCode: "zh-hans"})
	if err != nil {
		t.Fatalf("LangpackGetLangPack: %v", err)
	}
	lp := lpRes.(*tg.LangPackDifference)
	if lp.Version != fdbLangPackVersion {
		t.Fatalf("expected fdbLangPackVersion == %d, got %d", fdbLangPackVersion, lp.Version)
	}
	kv := map[string]string{}
	for _, s := range lp.Strings {
		if ls, ok := s.(*tg.LangPackString); ok {
			kv[ls.Key] = ls.Value
			for _, banned := range []string{"ANGLE", "Direct3D", "OpenGL", "MTProxy", "无效 JSON", "发电报 API"} {
				if strings.Contains(ls.Value, banned) {
					t.Fatalf("jargon %q leaked in langpack key %s: %q", banned, ls.Key, ls.Value)
				}
			}
		}
	}
	if kv["lng_local_storage_title"] != "本机缓存与存储" {
		t.Fatalf("expected lng_local_storage_title='本机缓存与存储', got %q", kv["lng_local_storage_title"])
	}
	if kv["lng_settings_angle_backend"] != "画面渲染模式" || kv["lng_settings_experimental"] != "实验室功能" {
		t.Fatalf("unexpected jargon replacement values: angle=%q exp=%q", kv["lng_settings_angle_backend"], kv["lng_settings_experimental"])
	}
}
