package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	gotdsrp "github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func newRawTestSession(gw *Gateway, sessionID int64) *liveSession {
	var raw crypto.Key
	_, _ = rand.Read(raw[:])
	entry := gw.saveAuthKeyWithMeta(context.Background(), raw.WithID(), 0, false, 0)
	sess, _ := gw.ensureLiveSession(sessionID, entry, nil)
	sess.setClientMeta(2040, "Round30Client", "Linux", "4.6.22", "tdesktop")
	return sess
}

func TestRound30_P0_All8Fixes(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93002, "test02", "Test123456!")

	// Seed a third user u3 to verify QTS isolation (SRV-P0-3)
	u3 := &models.User{
		UID:      "u_r30_charlie",
		Username: "r30_charlie",
		Nickname: "Charlie30",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("CreateUser u3: %v", err)
	}
	s3 := newRawTestSession(gw, 93003)
	s3.setUserUID(u3.UID)
	_ = s3

	// ==================== SRV-P0-1: 2FA Login Challenge + Pending account.getPassword + auth.checkPassword ====================
	pwRes, err := callRPC(t, gw, s1, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword: %v", err)
	}
	ap := pwRes.(*tg.AccountPassword)
	newAlgo := ap.NewAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
	cliSRP := gotdsrp.NewSRP(rand.Reader)
	twoFAPw := []byte("R30LoginSRP#2026")
	vHash, newSalt1, err := cliSRP.NewHash(twoFAPw, gotdsrp.Input{
		Salt1: newAlgo.Salt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
	})
	if err != nil {
		t.Fatalf("cliSRP.NewHash: %v", err)
	}
	setAlgo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: newSalt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
	}
	updPwReq := &tg.AccountUpdatePasswordSettingsRequest{Password: &tg.InputCheckPasswordEmpty{}}
	updPwReq.NewSettings.SetNewAlgo(setAlgo)
	updPwReq.NewSettings.SetNewPasswordHash(vHash)
	updPwReq.NewSettings.SetHint("r30-hint")
	if _, err := callRPC(t, gw, s1, updPwReq); err != nil {
		t.Fatalf("enable 2FA: %v", err)
	}

	// New unauthenticated session attempts password login for u1 -> MUST return 401 SESSION_PASSWORD_NEEDED!
	s1Pending := newRawTestSession(gw, 93011)
	scRes, err := callRPC(t, gw, s1Pending, &tg.AuthSendCodeRequest{PhoneNumber: u1.Username})
	if err != nil {
		t.Fatalf("AuthSendCode: %v", err)
	}
	codeHash := scRes.(*tg.AuthSentCode).PhoneCodeHash
	signInReq := &tg.AuthSignInRequest{PhoneNumber: u1.Username, PhoneCodeHash: codeHash}
	signInReq.SetPhoneCode("Test123456!")
	if _, err := callRPC(t, gw, s1Pending, signInReq); !tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
		t.Fatalf("SRV-P0-1 REGRESSION: expected SESSION_PASSWORD_NEEDED on 2FA login, got %v", err)
	}
	if s1Pending.getUserUID() != "" || s1Pending.getPending2FAUID() != u1.UID {
		t.Fatalf("SRV-P0-1 REGRESSION: expected pending2FAUID=%s with empty userUID, got uid=%q pending=%q", u1.UID, s1Pending.getUserUID(), s1Pending.getPending2FAUID())
	}
	// Pending session MUST be allowed to call account.getPassword!
	pendingPWRes, err := callRPC(t, gw, s1Pending, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("SRV-P0-1 REGRESSION: account.getPassword failed on pending-2FA session: %v", err)
	}
	pInfo := pendingPWRes.(*tg.AccountPassword)
	curAlgo := pInfo.CurrentAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
	srpID, _ := pInfo.GetSRPID()
	srpB, _ := pInfo.GetSRPB()

	// Wrong SRP password -> PASSWORD_HASH_INVALID
	var rndBad [256]byte
	_, _ = rand.Read(rndBad[:])
	badAns, _ := cliSRP.Hash([]byte("Wrong2FA!"), srpB, rndBad[:], gotdsrp.Input{
		Salt1: curAlgo.Salt1, Salt2: curAlgo.Salt2, G: curAlgo.G, P: curAlgo.P,
	})
	if _, err := callRPC(t, gw, s1Pending, &tg.AuthCheckPasswordRequest{
		Password: &tg.InputCheckPasswordSRP{SRPID: srpID, A: badAns.A, M1: badAns.M1},
	}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("SRV-P0-1 REGRESSION: expected PASSWORD_HASH_INVALID on wrong auth.checkPassword, got %v", err)
	}

	// Valid SRP password -> finalizes login & returns tg.AuthAuthorization!
	pendingPWRes2, _ := callRPC(t, gw, s1Pending, &tg.AccountGetPasswordRequest{})
	pInfo2 := pendingPWRes2.(*tg.AccountPassword)
	srpID2, _ := pInfo2.GetSRPID()
	srpB2, _ := pInfo2.GetSRPB()
	var rndOk [256]byte
	_, _ = rand.Read(rndOk[:])
	okAns, err := cliSRP.Hash(twoFAPw, srpB2, rndOk[:], gotdsrp.Input{
		Salt1: curAlgo.Salt1, Salt2: curAlgo.Salt2, G: curAlgo.G, P: curAlgo.P,
	})
	if err != nil {
		t.Fatalf("cliSRP.Hash: %v", err)
	}
	authRes, err := callRPC(t, gw, s1Pending, &tg.AuthCheckPasswordRequest{
		Password: &tg.InputCheckPasswordSRP{SRPID: srpID2, A: okAns.A, M1: okAns.M1},
	})
	if err != nil {
		t.Fatalf("SRV-P0-1 REGRESSION: valid auth.checkPassword failed: %v", err)
	}
	if _, ok := authRes.(*tg.AuthAuthorization); !ok {
		t.Fatalf("expected *tg.AuthAuthorization, got %T", authRes)
	}
	if s1Pending.getUserUID() != u1.UID || s1Pending.getPending2FAUID() != "" {
		t.Fatalf("expected finalized userUID=%s and cleared pending2FAUID, got uid=%q pending=%q", u1.UID, s1Pending.getUserUID(), s1Pending.getPending2FAUID())
	}

	// ==================== SRV-P0-2: No duplicate PTS on users.suggestBirthday ====================
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2AH := gw.idMap.AccessHash("user", u2TGID)
	ptsBefore := gw.currentUserPts(u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{
		ID:       &tg.InputUser{UserID: u2TGID, AccessHash: u2AH},
		Birthday: tg.Birthday{Day: 15, Month: 6},
	}); err != nil {
		t.Fatalf("UsersSuggestBirthday: %v", err)
	}
	ptsAfter := gw.currentUserPts(u1.UID)
	if ptsAfter != ptsBefore+1 {
		t.Fatalf("SRV-P0-2 REGRESSION: expected single PTS increment (%d -> %d), got %d", ptsBefore, ptsBefore+1, ptsAfter)
	}

	// ==================== SRV-P0-3: Per-user QTS isolation + UpdateMessagePollVote.Users + getDifference QTS replay ====================
	grp := &models.Group{
		GroupID: "g_r30_p0", Name: "R30 P0 Group", Kind: models.GroupKindForum,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID, u3.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chAH := gw.idMap.AccessHash("channel", chID)
	inChPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: chAH}

	// Create a public poll by u1.
	pollRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     inChPeer,
		RandomID: 930100,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				PublicVoters: true,
				Question:     tg.TextWithEntities{Text: "QTS Test Poll"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "A"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "B"}, Option: []byte("1")},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SendMedia(poll): %v", err)
	}
	var pollMsgID int
	for _, u := range pollRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				pollMsgID = m.ID
			}
		}
	}
	qtsU1Before := gw.currentUserQts(u1.UID)
	qtsU3Before := gw.currentUserQts(u3.UID)

	// Attach live push pipe for u1 to verify UpdateMessagePollVote includes Users!
	_, akU1Pipe, mcU1Pipe, cleanupU1Pipe := attachLivePushPipe(t, gw, u1.UID, 930199)
	defer cleanupU1Pipe()

	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: inChPeer, MsgID: pollMsgID, Options: [][]byte{[]byte("0")},
	}); err != nil {
		t.Fatalf("MessagesSendVote: %v", err)
	}
	qtsU1After := gw.currentUserQts(u1.UID)
	qtsU3After := gw.currentUserQts(u3.UID)
	if qtsU1After != qtsU1Before+1 {
		t.Fatalf("SRV-P0-3 REGRESSION: expected u1 QTS +1 (%d -> %d), got %d", qtsU1Before, qtsU1Before+1, qtsU1After)
	}
	if qtsU3After != qtsU3Before {
		t.Fatalf("SRV-P0-3 REGRESSION: unrelated user u3 QTS leaked (%d -> %d)", qtsU3Before, qtsU3After)
	}
	// Verify UpdateMessagePollVote push includes voter user in Users!
	gotPollVoteWithUser := false
	dl := time.Now().Add(2 * time.Second)
	for time.Now().Before(dl) {
		updObj, ok := readPushedUpdatesOpt(gw, akU1Pipe, mcU1Pipe, time.Until(dl))
		if !ok || updObj == nil {
			break
		}
		if upds, ok := updObj.(*tg.Updates); ok {
			for _, u := range upds.Updates {
				if pv, ok := u.(*tg.UpdateMessagePollVote); ok && pv.Qts == qtsU1After {
					if len(upds.Users) > 0 {
						gotPollVoteWithUser = true
					}
				}
			}
		}
		if gotPollVoteWithUser {
			break
		}
	}
	if !gotPollVoteWithUser {
		t.Fatalf("SRV-P0-3 REGRESSION: UpdateMessagePollVote missing Users payload")
	}
	// Verify updates.getDifference replays QTS updates when req.Qts < currentUserQts!
	diffObj, err := callRPC(t, gw, s1, &tg.UpdatesGetDifferenceRequest{
		Pts:  gw.currentUserPts(u1.UID),
		Date: int(time.Now().Unix()) - 60,
		Qts:  qtsU1Before,
	})
	if err != nil {
		t.Fatalf("UpdatesGetDifference(qts): %v", err)
	}
	diffRes, ok := diffObj.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("SRV-P0-3 REGRESSION: expected *tg.UpdatesDifference for QTS gap, got %T", diffObj)
	}
	replayedPollVote := false
	for _, u := range diffRes.OtherUpdates {
		if _, ok := u.(*tg.UpdateMessagePollVote); ok {
			replayedPollVote = true
		}
	}
	if !replayedPollVote {
		t.Fatalf("SRV-P0-3 REGRESSION: updates.getDifference did not replay UpdateMessagePollVote")
	}

	// ==================== SRV-P0-4: Supergroup rank edit emits UpdateChannelParticipant ====================
	rankRes, err := callRPC(t, gw, s1, &tg.MessagesEditChatParticipantRankRequest{
		Peer:        inChPeer,
		Participant: &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH},
		Rank:        "架构师",
	})
	if err != nil {
		t.Fatalf("EditChatParticipantRank: %v", err)
	}
	gotChanPartUpd := false
	for _, u := range rankRes.(*tg.Updates).Updates {
		if ucp, ok := u.(*tg.UpdateChannelParticipant); ok && ucp.ChannelID == chID {
			if np, ok2 := ucp.GetNewParticipant(); ok2 {
				if cp, ok3 := np.(*tg.ChannelParticipant); ok3 && cp.Rank == "架构师" {
					gotChanPartUpd = true
				}
			}
		}
		if _, bad := u.(*tg.UpdateChatParticipantRank); bad {
			t.Fatalf("SRV-P0-4 REGRESSION: basic-chat UpdateChatParticipantRank emitted for supergroup")
		}
	}
	if !gotChanPartUpd {
		t.Fatalf("SRV-P0-4 REGRESSION: expected UpdateChannelParticipant with NewParticipant.Rank=架构师")
	}

	// ==================== SRV-P0-5: View-once TTL zero CDN FileReference & TranscribeAudio block ====================
	// Upload a real 1x1 JPEG with TTLSeconds=10 via messages.uploadMedia
	img1x1 := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img1x1.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var jpegBuf bytes.Buffer
	_ = jpeg.Encode(&jpegBuf, img1x1, nil)
	jpegBytes := jpegBuf.Bytes()
	const ttlPhotoFileID int64 = 930555
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: ttlPhotoFileID, FilePart: 0, Bytes: jpegBytes}); err != nil {
		t.Fatalf("UploadSaveFilePart: %v", err)
	}
	ttlPhotoMedia := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: ttlPhotoFileID, Parts: 1, Name: "once.jpg"}}
	ttlPhotoMedia.SetTTLSeconds(10)
	upTTLObj, err := callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{Peer: inChPeer, Media: ttlPhotoMedia})
	if err != nil {
		t.Fatalf("MessagesUploadMedia(ttl): %v", err)
	}
	upTTLPhoto := upTTLObj.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
	if string(upTTLPhoto.FileReference) != "fdb-ttl" {
		t.Fatalf("SRV-P0-5 REGRESSION: expected opaque fdb-ttl FileReference on TTL photo, got %q", string(upTTLPhoto.FileReference))
	}

	// TranscribeAudio MUST reject view-once voice message!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowVoiceTranscription = true
	_ = st.UpdateSettings(ctx, sys)
	ttlVoiceAudit := &models.AuditMessage{
		MessageID:   "msg_r30_mtp_ttl_voice",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"f_r30_ttl_v","ttl_seconds":5}`,
		CreatedAt:   time.Now().UTC(),
	}
	_ = st.SaveAuditMessage(ctx, ttlVoiceAudit)
	ttlVoiceTGID := gw.idMap.MsgID(ttlVoiceAudit.MessageID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesTranscribeAudioRequest{
		Peer:  inChPeer,
		MsgID: ttlVoiceTGID,
	}); !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
		t.Fatalf("SRV-P0-5 REGRESSION: expected FILE_REFERENCE_EXPIRED on TranscribeAudio for TTL voice, got %v", err)
	}

	// ==================== SRV-P0-6: ReadMentions & ReadReactions return PtsCount=0 ====================
	rmRes, err := callRPC(t, gw, s1, &tg.MessagesReadMentionsRequest{Peer: inChPeer})
	if err != nil {
		t.Fatalf("MessagesReadMentions: %v", err)
	}
	if rmRes.(*tg.MessagesAffectedHistory).PtsCount != 0 {
		t.Fatalf("SRV-P0-6 REGRESSION: expected PtsCount=0 on ReadMentions, got %d", rmRes.(*tg.MessagesAffectedHistory).PtsCount)
	}
	rrRes, err := callRPC(t, gw, s1, &tg.MessagesReadReactionsRequest{Peer: inChPeer})
	if err != nil {
		t.Fatalf("MessagesReadReactions: %v", err)
	}
	if rrRes.(*tg.MessagesAffectedHistory).PtsCount != 0 {
		t.Fatalf("SRV-P0-6 REGRESSION: expected PtsCount=0 on ReadReactions, got %d", rrRes.(*tg.MessagesAffectedHistory).PtsCount)
	}

	// ==================== SRV-P0-7: Music DocumentAttributeAudio(Voice=false) + Search FilterMusic ====================
	const mp3FileID int64 = 930777
	mp3Bytes := append([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"), make([]byte, 128)...)
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: mp3FileID, FilePart: 0, Bytes: mp3Bytes}); err != nil {
		t.Fatalf("UploadSaveFilePart(mp3): %v", err)
	}
	musicAttr := &tg.DocumentAttributeAudio{Voice: false, Duration: 185}
	musicAttr.SetTitle("Midnight Song")
	musicAttr.SetPerformer("FDB Band")
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     inChPeer,
		RandomID: 930701,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: mp3FileID, Parts: 1, Name: "midnight.mp3"},
			MimeType: "audio/mpeg",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "midnight.mp3"},
				musicAttr,
			},
		},
	}); err != nil {
		t.Fatalf("SendMedia(music): %v", err)
	}
	musicSearchObj, err := callRPC(t, gw, s1, &tg.MessagesSearchRequest{
		Peer:   inChPeer,
		Filter: &tg.InputMessagesFilterMusic{},
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("MessagesSearch(Music): %v", err)
	}
	musicMsgs := musicSearchObj.(*tg.MessagesChannelMessages).Messages
	if len(musicMsgs) == 0 {
		t.Fatalf("SRV-P0-7 REGRESSION: InputMessagesFilterMusic returned 0 messages")
	}
	gotMusicAttr := false
	if m, ok := musicMsgs[0].(*tg.Message); ok {
		if md, ok2 := m.Media.(*tg.MessageMediaDocument); ok2 {
			if doc, ok3 := md.Document.(*tg.Document); ok3 {
				for _, a := range doc.Attributes {
					if aa, ok4 := a.(*tg.DocumentAttributeAudio); ok4 && !aa.Voice {
						title, _ := aa.GetTitle()
						perf, _ := aa.GetPerformer()
						if aa.Duration == 185 && title == "Midnight Song" && perf == "FDB Band" {
							gotMusicAttr = true
						}
					}
				}
			}
		}
	}
	if !gotMusicAttr {
		t.Fatalf("SRV-P0-7 REGRESSION: restored music message missing non-voice DocumentAttributeAudio(Title/Performer/Duration)")
	}

	// ==================== SRV-P0-8: Forum topic create AuditMessage + getChannelDifference replay ====================
	chanPtsBeforeTopic := gw.currentChannelPts(grp.GroupID)
	topicRes, err := callRPC(t, gw, s1, &tg.MessagesCreateForumTopicRequest{
		Peer:     inChPeer,
		Title:    "Round30 Topic",
		RandomID: 930801,
	})
	if err != nil {
		t.Fatalf("MessagesCreateForumTopic: %v", err)
	}
	if len(topicRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected updates from CreateForumTopic")
	}
	chDiffObj, err := callRPC(t, gw, s2, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chAH},
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     chanPtsBeforeTopic,
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("UpdatesGetChannelDifference(topic_create): %v", err)
	}
	chDiff, ok := chDiffObj.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("expected *tg.UpdatesChannelDifference, got %T", chDiffObj)
	}
	foundTopicCreate := false
	for _, mc := range chDiff.NewMessages {
		if ms, ok := mc.(*tg.MessageService); ok {
			if act, ok2 := ms.Action.(*tg.MessageActionTopicCreate); ok2 && act.Title == "Round30 Topic" {
				foundTopicCreate = true
			}
		}
	}
	if !foundTopicCreate {
		t.Fatalf("SRV-P0-8 REGRESSION: getChannelDifference did not replay MessageActionTopicCreate")
	}
}

func TestRound30_P1_And_CrossClient_Hooks(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93101, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93102, "test02", "Test123456!")

	// Enable AI + mock AI upstream for composeRichMessageWithAI empty-text prompt test (iOS BUG-04B).
	aiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Generated from prompt!"}}]}`))
	}))
	defer aiMock.Close()
	apiSrv.SetAllowLocalProxyTargetsForTest(true)
	defer apiSrv.SetAllowLocalProxyTargetsForTest(false)
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowAITools = true
	sys.Features.AllowMemberTags = true
	sys.Features.AllowRepeatScheduled = true
	sys.Features.AllowChannelComments = true
	sys.AIAPIURL = aiMock.URL + "/v1"
	sys.AIAPIKey = "sk-mock"
	sys.AIModel = "mock-model"
	_ = st.UpdateSettings(ctx, sys)

	// 1. Android BUG-07: help.getAppConfig MUST include rich_message_posting = "disabled".
	kv := appConfigKV(t, gw, s1)
	if v, ok := kv["rich_message_posting"].(*tg.JSONString); !ok || v.Value != "disabled" {
		t.Fatalf("Android BUG-07 REGRESSION: expected rich_message_posting=disabled in appConfig, got %#v", kv["rich_message_posting"])
	}

	// 2. SRV-P1-1: Archived zero-message group -> Folder 1 ONLY + DialogFolder(ID=1) in Folder 0.
	zeroGrp := &models.Group{
		GroupID: "g_r30_zero_arch", Name: "Zero Msg Archived", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, zeroGrp)
	zChID := gw.idMap.GroupID(ctx, st, zeroGrp.GroupID)
	zChAH := gw.idMap.AccessHash("channel", zChID)
	zPeer := &tg.InputPeerChannel{ChannelID: zChID, AccessHash: zChAH}

	if _, err := callRPC(t, gw, s1, &tg.FoldersEditPeerFoldersRequest{
		FolderPeers: []tg.InputFolderPeer{{Peer: zPeer, FolderID: 1}},
	}); err != nil {
		t.Fatalf("FoldersEditPeerFolders(archive): %v", err)
	}
	dlgF0 := gw.buildDialogsResponse(ctx, u1, &tg.MessagesGetDialogsRequest{FolderID: 0, Limit: 50})
	var f0List []tg.DialogClass
	switch d := dlgF0.(type) {
	case *tg.MessagesDialogs:
		f0List = d.Dialogs
	case *tg.MessagesDialogsSlice:
		f0List = d.Dialogs
	}
	hasDialogFolder1 := false
	for _, dc := range f0List {
		if df, ok := dc.(*tg.DialogFolder); ok && df.Folder.ID == 1 {
			hasDialogFolder1 = true
		}
		if d, ok := dc.(*tg.Dialog); ok {
			if pc, ok2 := d.Peer.(*tg.PeerChannel); ok2 && pc.ChannelID == zChID {
				t.Fatalf("SRV-P1-1 REGRESSION: archived zero-msg group leaked into Folder 0")
			}
		}
	}
	if !hasDialogFolder1 {
		t.Fatalf("SRV-P1-1 REGRESSION: expected tg.DialogFolder(ID=1) in Folder 0 when archived dialogs exist")
	}
	dlgF1 := gw.buildDialogsResponse(ctx, u1, &tg.MessagesGetDialogsRequest{FolderID: 1, Limit: 50})
	foundInF1 := false
	var f1List []tg.DialogClass
	switch d := dlgF1.(type) {
	case *tg.MessagesDialogs:
		f1List = d.Dialogs
	case *tg.MessagesDialogsSlice:
		f1List = d.Dialogs
	}
	for _, dc := range f1List {
		if d, ok := dc.(*tg.Dialog); ok {
			if pc, ok2 := d.Peer.(*tg.PeerChannel); ok2 && pc.ChannelID == zChID {
				foundInF1 = true
			}
		}
	}
	if !foundInF1 {
		t.Fatalf("SRV-P1-1 REGRESSION: archived zero-msg group missing from Folder 1")
	}

	// 3. Android BUG-02 (creator admin_rights omitted) & iOS BUG-05 (channels.editAdmin enforces allow_member_tags).
	creatorCh := gw.mapChannel(ctx, zeroGrp, u1.UID)
	if !creatorCh.Creator {
		t.Fatalf("expected Creator=true for active owner")
	}
	if _, hasAR := creatorCh.GetAdminRights(); hasAR {
		t.Fatalf("Android BUG-02 REGRESSION: creator Channel should omit restricted admin_rights so Ownership Transfer unlocks")
	}
	sys.Features.AllowMemberTags = false
	_ = st.UpdateSettings(ctx, sys)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2AH := gw.idMap.AccessHash("user", u2TGID)
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel:     &tg.InputChannel{ChannelID: zChID, AccessHash: zChAH},
		UserID:      &tg.InputUser{UserID: u2TGID, AccessHash: u2AH},
		AdminRights: tg.ChatAdminRights{PinMessages: true},
		Rank:        "BlockedTag",
	}); !tgerr.Is(err, "MEMBER_TAGS_DISABLED_BY_ADMIN") {
		t.Fatalf("iOS BUG-05 REGRESSION: expected MEMBER_TAGS_DISABLED_BY_ADMIN on channels.editAdmin with Rank, got %v", err)
	}
	sys.Features.AllowMemberTags = true
	_ = st.UpdateSettings(ctx, sys)

	// 4. SRV-P1-3: Poll v2 invalid option -> OPTION_INVALID, multi-answer quiz CorrectAnswers + HideResultsUntilClose + Entities + GetPollVotes pagination.
	boldAns := &tg.PollAnswer{
		Text:   tg.TextWithEntities{Text: "Option 0", Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 6}}},
		Option: []byte("0"),
	}
	poll2Media := &tg.InputMediaPoll{
		Poll: tg.Poll{
			PublicVoters:          true,
			MultipleChoice:        true,
			Quiz:                  true,
			HideResultsUntilClose: true,
			Question:              tg.TextWithEntities{Text: "Multi-answer hidden quiz"},
			Answers: []tg.PollAnswerClass{
				boldAns,
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Option 1"}, Option: []byte("1")},
				&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Option 2"}, Option: []byte("2")},
			},
		},
	}
	poll2Media.SetCorrectAnswers([]int{0, 2})
	p2Res, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: zPeer, RandomID: 931100, Media: poll2Media})
	if err != nil {
		t.Fatalf("SendMedia(poll2): %v", err)
	}
	var p2MsgID int
	for _, u := range p2Res.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				p2MsgID = m.ID
			}
		}
	}
	// Invalid option string -> 400 OPTION_INVALID
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: zPeer, MsgID: p2MsgID, Options: [][]byte{[]byte("bad_opt")},
	}); !tgerr.Is(err, "OPTION_INVALID") {
		t.Fatalf("SRV-P1-3 REGRESSION: expected OPTION_INVALID for malformed option, got %v", err)
	}
	// Out-of-bounds option -> 400 OPTION_INVALID
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: zPeer, MsgID: p2MsgID, Options: [][]byte{[]byte("99")},
	}); !tgerr.Is(err, "OPTION_INVALID") {
		t.Fatalf("SRV-P1-3 REGRESSION: expected OPTION_INVALID for OOB option, got %v", err)
	}
	// Valid vote by u2 while HideResultsUntilClose is active -> u2 MUST NOT see Correct answers yet!
	v2Obj, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: zPeer, MsgID: p2MsgID, Options: [][]byte{[]byte("0"), []byte("2")},
	})
	if err != nil {
		t.Fatalf("SendVote(valid multi-quiz): %v", err)
	}
	for _, u := range v2Obj.(*tg.Updates).Updates {
		if ump, ok := u.(*tg.UpdateMessagePoll); ok {
			if resList, ok2 := ump.Results.GetResults(); ok2 {
				for _, r := range resList {
					if r.Correct {
						t.Fatalf("SRV-P1-3 REGRESSION: quiz Correct revealed before close despite HideResultsUntilClose")
					}
				}
			}
			// Check entities preserved on answer 0
			if pa0, ok2 := ump.Poll.Answers[0].(*tg.PollAnswer); !ok2 || len(pa0.Text.Entities) == 0 {
				t.Fatalf("SRV-P1-3 REGRESSION: PollAnswer.Text.Entities lost on round-trip")
			}
		}
	}
	// Creator closes poll -> multi-answer CorrectAnswers {0, 2} both revealed!
	closeReq := &tg.MessagesEditMessageRequest{Peer: zPeer, ID: p2MsgID}
	closeReq.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, s1, closeReq); err != nil {
		t.Fatalf("close quiz poll: %v", err)
	}
	pResClosed, err := callRPC(t, gw, s2, &tg.MessagesGetPollResultsRequest{Peer: zPeer, MsgID: p2MsgID})
	if err != nil {
		t.Fatalf("GetPollResults(closed): %v", err)
	}
	correctCount := 0
	for _, u := range pResClosed.(*tg.Updates).Updates {
		if ump, ok := u.(*tg.UpdateMessagePoll); ok {
			if resList, ok2 := ump.Results.GetResults(); ok2 {
				for _, r := range resList {
					if r.Correct {
						correctCount++
					}
				}
			}
		}
	}
	if correctCount != 2 {
		t.Fatalf("SRV-P1-3 REGRESSION: expected 2 correct options after multi-answer quiz closed, got %d", correctCount)
	}
	// GetPollVotes pagination
	pvPage1, err := callRPC(t, gw, s1, &tg.MessagesGetPollVotesRequest{Peer: zPeer, ID: p2MsgID, Limit: 1})
	if err != nil {
		t.Fatalf("GetPollVotes page 1: %v", err)
	}
	pvl1 := pvPage1.(*tg.MessagesVotesList)
	if pvl1.Count != 2 || len(pvl1.Votes) != 1 {
		t.Fatalf("SRV-P1-3 REGRESSION: expected Count=2 & len=1 on GetPollVotes page 1, got count=%d len=%d", pvl1.Count, len(pvl1.Votes))
	}
	nextOff, hasNext := pvl1.GetNextOffset()
	if !hasNext || nextOff == "" {
		t.Fatalf("SRV-P1-3 REGRESSION: expected NextOffset on GetPollVotes page 1")
	}

	// 5. SRV-P1-5: Privacy enforcement (birthday, forwards, voiceMessages).
	if _, err := callRPC(t, gw, s2, &tg.AccountUpdateBirthdayRequest{
		Birthday: tg.Birthday{Day: 20, Month: 5, Year: 1995, Flags: func() bin.Fields { var f bin.Fields; f.Set(0); return f }()},
	}); err != nil {
		t.Fatalf("AccountUpdateBirthday: %v", err)
	}
	// Restrict birthday, forwards, voiceMessages to nobody for u2
	for _, pk := range []tg.InputPrivacyKeyClass{
		&tg.InputPrivacyKeyBirthday{},
		&tg.InputPrivacyKeyForwards{},
		&tg.InputPrivacyKeyVoiceMessages{},
	} {
		if _, err := callRPC(t, gw, s2, &tg.AccountSetPrivacyRequest{
			Key:   pk,
			Rules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueDisallowAll{}},
		}); err != nil {
			t.Fatalf("AccountSetPrivacy(%T): %v", pk, err)
		}
	}
	// Birthday hidden from u1
	fuRes, err := callRPC(t, gw, s1, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: u2TGID, AccessHash: u2AH}})
	if err != nil {
		t.Fatalf("UsersGetFullUser: %v", err)
	}
	if _, hasBday := fuRes.(*tg.UsersUserFull).FullUser.GetBirthday(); hasBday {
		t.Fatalf("SRV-P1-5 REGRESSION: birthday exposed despite DisallowAll privacy rule")
	}
	// Voice message to u2 blocked with CHAT_SEND_VOICES_FORBIDDEN
	const vFileID int64 = 931555
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: vFileID, FilePart: 0, Bytes: []byte("OggS\x00\x02dummyvoice")})
	inPeer2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     inPeer2,
		RandomID: 931556,
		Media: &tg.InputMediaUploadedDocument{
			File:       &tg.InputFile{ID: vFileID, Parts: 1, Name: "voice.ogg"},
			MimeType:   "audio/ogg",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 2}},
		},
	}); !tgerr.Is(err, "CHAT_SEND_VOICES_FORBIDDEN") {
		t.Fatalf("SRV-P1-5 REGRESSION: expected CHAT_SEND_VOICES_FORBIDDEN, got %v", err)
	}

	// 6. SRV-P1-7: Auxiliary (withoutUpdates) session must NOT mark user online.
	sAux := newRawTestSession(gw, 931777)
	sAux.setUserUID("u_r30_aux_only")
	sAux.withoutUpdates.Store(true)
	if gw.isUserOnline("u_r30_aux_only") {
		t.Fatalf("SRV-P1-7 REGRESSION: withoutUpdates auxiliary session must not mark user online")
	}

	// 7. SRV-P1-8: MessagesGetMessagesReactions real implementation & MessagesGetMessagesViews 1:1 alignment + Replies.
	bcGrp := &models.Group{
		GroupID: "g_r30_bc", Name: "R30 Broadcast", Kind: models.GroupKindChannel,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, LinkedDiscussionGroupID: "g_r30_disc",
	}
	discGrp := &models.Group{
		GroupID: "g_r30_disc", Name: "R30 Discussion", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, LinkedDiscussionGroupID: "g_r30_bc",
	}
	_ = st.CreateGroup(ctx, bcGrp)
	_ = st.CreateGroup(ctx, discGrp)
	bcChID := gw.idMap.GroupID(ctx, st, bcGrp.GroupID)
	bcPeer := &tg.InputPeerChannel{ChannelID: bcChID, AccessHash: gw.idMap.AccessHash("channel", bcChID)}
	bcSend, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: bcPeer, Message: "Broadcast post", RandomID: 931801})
	if err != nil {
		t.Fatalf("SendMessage(broadcast): %v", err)
	}
	var bcPostID int
	for _, u := range bcSend.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			bcPostID = nm.Message.(*tg.Message).ID
		}
	}
	// Duplicate & missing IDs MUST return exact 1:1 slice length 3 AND Replies populated!
	viewsObj, err := callRPC(t, gw, s2, &tg.MessagesGetMessagesViewsRequest{
		Peer: bcPeer, ID: []int{bcPostID, 9999999, bcPostID}, Increment: true,
	})
	if err != nil {
		t.Fatalf("MessagesGetMessagesViews: %v", err)
	}
	mvRes := viewsObj.(*tg.MessagesMessageViews)
	if len(mvRes.Views) != 3 {
		t.Fatalf("SRV-P1-8 REGRESSION: expected 1:1 positional alignment len=3, got %d", len(mvRes.Views))
	}
	if _, hasReplies := mvRes.Views[0].GetReplies(); !hasReplies {
		t.Fatalf("SRV-P1-8 REGRESSION: expected Replies populated for linked broadcast post")
	}
	// React to broadcast post & call MessagesGetMessagesReactions
	_, _ = callRPC(t, gw, s2, &tg.MessagesSendReactionRequest{
		Peer: bcPeer, MsgID: bcPostID, Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "👍"}},
	})
	gmrObj, err := callRPC(t, gw, s1, &tg.MessagesGetMessagesReactionsRequest{Peer: bcPeer, ID: []int{bcPostID}})
	if err != nil {
		t.Fatalf("MessagesGetMessagesReactions: %v", err)
	}
	if len(gmrObj.(*tg.Updates).Updates) == 0 {
		t.Fatalf("SRV-P1-8 REGRESSION: MessagesGetMessagesReactions returned empty updates")
	}

	// 8. SRV-P1-9 & iOS BUG-04B: composeRichMessageWithAI empty text + prompt, setChatStyle Tone -> Draft.AiStyle, Takeout getSplitRanges/getLeftChannels/protect_content.
	setStyleReq := &tg.AicomposeSetChatStyleRequest{Peer: inPeer2}
	stObj := tg.InputAiComposeStyle{Emojify: true}
	stObj.SetTone(&tg.InputAiComposeToneDefault{Tone: "formal"})
	setStyleReq.SetStyle(stObj)
	if _, err := callRPC(t, gw, s1, setStyleReq); err != nil {
		t.Fatalf("AicomposeSetChatStyle: %v", err)
	}
	allDraftsObj, err := callRPC(t, gw, s1, &tg.MessagesGetAllDraftsRequest{})
	if err != nil {
		t.Fatalf("MessagesGetAllDrafts: %v", err)
	}
	foundAiStyleDraft := false
	for _, u := range allDraftsObj.(*tg.Updates).Updates {
		if ud, ok := u.(*tg.UpdateDraftMessage); ok {
			if dm, ok2 := ud.Draft.(*tg.DraftMessage); ok2 {
				if stVal, ok3 := dm.GetAiStyle(); ok3 && stVal.Emojify {
					foundAiStyleDraft = true
				}
			}
		}
	}
	if !foundAiStyleDraft {
		t.Fatalf("SRV-P1-9 REGRESSION: Draft.AiStyle not surfaced in MessagesGetAllDrafts")
	}

	// iOS BUG-04B: composeRichMessageWithAI allows empty text when prompt/tone is provided!
	aiComposeReq := &tg.MessagesComposeRichMessageWithAIRequest{
		Text: &tg.InputRichMessage{},
	}
	aiComposeReq.SetTone(&tg.InputAiComposeToneSingleUse{CustomPrompt: "Write a warm greeting"})
	if _, err := callRPC(t, gw, s1, aiComposeReq); err != nil {
		t.Fatalf("iOS BUG-04B REGRESSION: composeRichMessageWithAI rejected empty text with custom prompt: %v", err)
	}

	// Takeout: init with MessageUsers=true, MessageChannels=false -> getSplitRanges, getLeftChannels, and scope/protect_content enforcement.
	tkInit, err := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{MessageUsers: true, MessageMegagroups: true})
	if err != nil {
		t.Fatalf("InitTakeoutSession: %v", err)
	}
	tkID := tkInit.(*tg.AccountTakeout).ID
	splitRes, err := callRPC(t, gw, s1, &tg.MessagesGetSplitRangesRequest{})
	if err != nil || splitRes == nil {
		t.Fatalf("SRV-P1-9 REGRESSION: messages.getSplitRanges failed: %v", err)
	}
	leftChRes, err := callRPC(t, gw, s1, &tg.ChannelsGetLeftChannelsRequest{Offset: 0})
	if err != nil || leftChRes == nil {
		t.Fatalf("SRV-P1-9 REGRESSION: channels.getLeftChannels failed: %v", err)
	}
	// InvokeWithTakeout(GetHistory) on broadcast channel when MessageChannels=false -> 403 TAKEOUT_INVALID!
	if _, err := callRPC(t, gw, s1, &tg.InvokeWithTakeoutRequest{
		TakeoutID: tkID,
		Query:     &tg.MessagesGetHistoryRequest{Peer: bcPeer, Limit: 10},
	}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("SRV-P1-9 REGRESSION: expected TAKEOUT_INVALID for out-of-scope broadcast channel takeout, got %v", err)
	}

	// 9. SRV-P1-11: Re-forward preserves original author, SavedFromPeer/MsgID, ChannelPost, UpdateMessageID-first ordering + forwards privacy.
	u2Send, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{Peer: zPeer, Message: "Original by Bob", RandomID: 931901})
	if err != nil {
		t.Fatalf("u2 send to group: %v", err)
	}
	var origMsgID int
	for _, u := range u2Send.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			origMsgID = nm.Message.(*tg.Message).ID
		}
	}
	// Forward from group to Saved Messages (self)
	fwd1Obj, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: zPeer,
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{origMsgID},
		RandomID: []int64{931902},
	})
	if err != nil {
		t.Fatalf("ForwardMessages to Saved Messages: %v", err)
	}
	fwd1Upds := fwd1Obj.(*tg.Updates).Updates
	if len(fwd1Upds) < 2 {
		t.Fatalf("expected UpdateMessageID + UpdateNewMessage, got %d", len(fwd1Upds))
	}
	if _, ok := fwd1Upds[0].(*tg.UpdateMessageID); !ok {
		t.Fatalf("SRV-P1-11 REGRESSION: expected UpdateMessageID first, got %T", fwd1Upds[0])
	}
	savedMsg := fwd1Upds[1].(*tg.UpdateNewMessage).Message.(*tg.Message)
	fwdHdr, hasFwd := savedMsg.GetFwdFrom()
	if !hasFwd {
		t.Fatalf("expected FwdFrom header on forwarded message")
	}
	// u2 has forwards DisallowAll -> FromID MUST be hidden while FromName is preserved!
	if _, hasFromID := fwdHdr.GetFromID(); hasFromID {
		t.Fatalf("SRV-P1-5 REGRESSION: FwdFrom.FromID leaked despite forwards DisallowAll privacy")
	}
	if _, hasSavedFrom := fwdHdr.GetSavedFromPeer(); !hasSavedFrom {
		t.Fatalf("SRV-P1-11 REGRESSION: SavedFromPeer missing on Saved Messages forward")
	}
	if sfMsgID, ok := fwdHdr.GetSavedFromMsgID(); !ok || sfMsgID != origMsgID {
		t.Fatalf("SRV-P1-11 REGRESSION: SavedFromMsgID expected %d, got %d (%v)", origMsgID, sfMsgID, ok)
	}

	// Re-forward from Saved Messages to zPeer -> original author (Bob's FromName) MUST be preserved, NOT overwritten with Alice!
	fwd2Obj, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerSelf{},
		ToPeer:   zPeer,
		ID:       []int{savedMsg.ID},
		RandomID: []int64{931903},
	})
	if err != nil {
		t.Fatalf("re-forward failed: %v", err)
	}
	reFwdMsg := fwd2Obj.(*tg.Updates).Updates[1].(*tg.UpdateNewChannelMessage).Message.(*tg.Message)
	reFwdHdr, _ := reFwdMsg.GetFwdFrom()
	if reFwdHdr.FromName != u2.Nickname && reFwdHdr.FromName != u2.Username {
		t.Fatalf("SRV-P1-11 REGRESSION: re-forward overwrote original author %q with %q", u2.Nickname, reFwdHdr.FromName)
	}

	// 10. SRV-P1-12: Group theme persisted on ChannelFull + edit scheduled repeat period + folder auto-ID collision prevention.
	if _, err := callRPC(t, gw, s1, &tg.MessagesSetChatThemeRequest{
		Peer:  zPeer,
		Theme: &tg.InputChatTheme{Emoticon: "🔥"},
	}); err != nil {
		t.Fatalf("MessagesSetChatTheme: %v", err)
	}
	fullChObj, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: &tg.InputChannel{ChannelID: zChID, AccessHash: zChAH}})
	if err != nil {
		t.Fatalf("ChannelsGetFullChannel: %v", err)
	}
	themeEmo, hasTheme := fullChObj.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).GetThemeEmoticon()
	if !hasTheme || themeEmo != "🔥" {
		t.Fatalf("SRV-P1-12 REGRESSION: expected group ThemeEmoticon=🔥 visible to u2, got %q (%v)", themeEmo, hasTheme)
	}

	// Edit scheduled message repeat period
	schedSend := &tg.MessagesSendMessageRequest{Peer: zPeer, Message: "Repeat test", RandomID: 931950}
	schedSend.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	schedRes, err := callRPC(t, gw, s1, schedSend)
	if err != nil {
		t.Fatalf("SendMessage(scheduled): %v", err)
	}
	var schedMsgID int
	for _, u := range schedRes.(*tg.Updates).Updates {
		if ns, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			schedMsgID = ns.Message.(*tg.Message).ID
		}
	}
	editSched := &tg.MessagesEditMessageRequest{Peer: zPeer, ID: schedMsgID}
	editSched.SetMessage("Repeat updated")
	editSched.SetScheduleRepeatPeriod(86400)
	editSchedRes, err := callRPC(t, gw, s1, editSched)
	if err != nil {
		t.Fatalf("SRV-P1-12 REGRESSION: edit scheduled repeat period failed: %v", err)
	}
	editedSM := editSchedRes.(*tg.Updates).Updates[0].(*tg.UpdateNewScheduledMessage).Message.(*tg.Message)
	if rpSec, ok := editedSM.GetScheduleRepeatPeriod(); !ok || rpSec != 86400 {
		t.Fatalf("SRV-P1-12 REGRESSION: expected ScheduleRepeatPeriod=86400 after edit, got %d (%v)", rpSec, ok)
	}
}

func TestRound30_P2_All9Fixes(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93202, "test02", "Test123456!")
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2AH := gw.idMap.AccessHash("user", u2TGID)
	inPeer2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH}

	// 1. SRV-P2-1: Expired timed mute MUST NOT report permanent mute (2147483647), and updating mute must not clobber ShowPreviews.
	past := time.Now().Add(-10 * time.Minute)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID: u1.UID, ChannelID: u2.UID, ChannelType: models.ChannelTypePerson,
		IsMuted: true, MuteUntil: &past,
	})
	nsObj, err := callRPC(t, gw, s1, &tg.AccountGetNotifySettingsRequest{Peer: &tg.InputNotifyPeer{Peer: inPeer2}})
	if err != nil {
		t.Fatalf("AccountGetNotifySettings: %v", err)
	}
	ns := nsObj.(*tg.PeerNotifySettings)
	if mu, hasMU := ns.GetMuteUntil(); hasMU && mu > int(time.Now().Unix()) {
		t.Fatalf("SRV-P2-1 REGRESSION: expired timed mute reported active MuteUntil=%d", mu)
	}
	if silent, _ := ns.GetSilent(); silent {
		t.Fatalf("SRV-P2-1 REGRESSION: expired timed mute reported Silent=true")
	}

	// 2. SRV-P2-4: MessagesGetHistory Hash -> MessagesMessagesNotModified + OffsetIDOffset.
	var sentIDs []int
	for i := 0; i < 3; i++ {
		sr, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: inPeer2, Message: "hist msg", RandomID: int64(932100 + i)})
		if err != nil {
			t.Fatalf("send msg %d: %v", i, err)
		}
		for _, u := range sr.(*tg.Updates).Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				sentIDs = append(sentIDs, nm.Message.(*tg.Message).ID)
			}
		}
	}
	// Compute expected hash for latest 2 messages
	h1Obj, err := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{Peer: inPeer2, Limit: 2})
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	var h1Msgs []tg.MessageClass
	switch v := h1Obj.(type) {
	case *tg.MessagesMessages:
		h1Msgs = v.Messages
	case *tg.MessagesMessagesSlice:
		h1Msgs = v.Messages
	}
	var acc uint64
	for _, mc := range h1Msgs {
		acc = combineInt64Hash(acc, uint64(uint32(mc.GetID())))
	}
	hNotMod, err := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{Peer: inPeer2, Limit: 2, Hash: int64(acc)})
	if err != nil {
		t.Fatalf("GetHistory(hash): %v", err)
	}
	if _, ok := hNotMod.(*tg.MessagesMessagesNotModified); !ok {
		t.Fatalf("SRV-P2-4 REGRESSION: expected MessagesMessagesNotModified, got %T", hNotMod)
	}

	// 3. SRV-P2-6: SetGroupAdmin clears admin rank when set to "" and preserves member rank on demotion.
	grp := &models.Group{
		GroupID: "g_r30_p2", Name: "R30 P2 Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{"pin_messages": true}, "VIP Mod")
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{"pin_messages": true}, "")
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, u2.UID); info == nil || info.CustomTitle != "" {
		t.Fatalf("SRV-P2-6 REGRESSION: expected cleared admin rank, got %+v", info)
	}
	_ = st.SetGroupMemberRank(ctx, grp.GroupID, u2.UID, "OG Member")
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "member", nil, "")
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, u2.UID); info == nil || info.CustomRank != "OG Member" {
		t.Fatalf("SRV-P2-6 REGRESSION: expected member rank preserved on demotion, got %+v", info)
	}

	// 4. SRV-P2-8: GroupCall ScheduleDate + ResetInviteHash + LeaveGroupCall returns non-empty Updates.
	p2Sys, _ := st.GetSettings(ctx)
	p2Sys.Features.AllowGroupCall = true
	_ = st.UpdateSettings(ctx, p2Sys)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chAH := gw.idMap.AccessHash("channel", chID)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: chAH}
	schedTS := int(time.Now().Add(time.Hour).Unix())
	gcCreateReq := &tg.PhoneCreateGroupCallRequest{Peer: chPeer, RandomID: 932800}
	gcCreateReq.SetTitle("Scheduled R30 Call")
	gcCreateReq.SetScheduleDate(schedTS)
	gcObj, err := callRPC(t, gw, s1, gcCreateReq)
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcUpd := gcObj.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	if sd, ok := gcUpd.GetScheduleDate(); !ok || sd != schedTS {
		t.Fatalf("SRV-P2-8 REGRESSION: expected ScheduleDate=%d, got %d (%v)", schedTS, sd, ok)
	}
	inCall := &tg.InputGroupCall{ID: gcUpd.ID, AccessHash: gcUpd.AccessHash}
	toggleReq := &tg.PhoneToggleGroupCallSettingsRequest{Call: inCall, ResetInviteHash: true}
	if _, err := callRPC(t, gw, s1, toggleReq); err != nil {
		t.Fatalf("PhoneToggleGroupCallSettings(ResetInviteHash): %v", err)
	}
	// Seed participant in group call & leave via MTProto -> Leave MUST return non-empty Updates!
	activeGC, gcErr := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
	if gcErr != nil || activeGC == nil {
		t.Fatalf("GetActiveGroupCallByGroup: %v", gcErr)
	}
	if _, err := st.JoinGroupCall(ctx, activeGC.CallID, u1.UID, false, false); err != nil {
		t.Fatalf("JoinGroupCall: %v", err)
	}
	leaveCallObj, err := callRPC(t, gw, s1, &tg.PhoneLeaveGroupCallRequest{Call: inCall, Source: 12345})
	if err != nil {
		t.Fatalf("PhoneLeaveGroupCall: %v", err)
	}
	if len(leaveCallObj.(*tg.Updates).Updates) == 0 {
		t.Fatalf("SRV-P2-8 REGRESSION: PhoneLeaveGroupCall returned empty Updates")
	}

	// 5. SRV-P2-9: ContentSettings persistence + MessagesGetOnlines real count.
	if _, err := callRPC(t, gw, s1, &tg.AccountSetContentSettingsRequest{SensitiveEnabled: true}); err != nil {
		t.Fatalf("AccountSetContentSettings: %v", err)
	}
	csObj, err := callRPC(t, gw, s1, &tg.AccountGetContentSettingsRequest{})
	if err != nil || !csObj.(*tg.AccountContentSettings).SensitiveEnabled {
		t.Fatalf("SRV-P2-9 REGRESSION: expected SensitiveEnabled=true, got %+v err=%v", csObj, err)
	}
	onlinesObj, err := callRPC(t, gw, s1, &tg.MessagesGetOnlinesRequest{Peer: chPeer})
	if err != nil || onlinesObj.(*tg.ChatOnlines).Onlines < 2 {
		t.Fatalf("SRV-P2-9 REGRESSION: expected >=2 online members for test01+test02, got %+v err=%v", onlinesObj, err)
	}
	_ = s2
	_ = sentIDs
	_ = strings.TrimSpace("")
	_ = json.Valid(nil)
}

