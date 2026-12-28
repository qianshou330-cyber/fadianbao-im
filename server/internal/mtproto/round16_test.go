package mtproto

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func generateRound16ECDSAPEM(t *testing.T) []byte {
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

func readPushedUpdatesOpt(gw *Gateway, ak crypto.AuthKey, clientMC *mtConn, timeout time.Duration) (tg.UpdatesClass, bool) {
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
	plain, err := crypto.NewClientCipher(rand.Reader).Decrypt(ak, enc)
	if err != nil {
		return nil, false
	}
	inner := &bin.Buffer{Buf: plain.Data()}
	u, err := tg.DecodeUpdates(inner)
	if err != nil {
		return nil, false
	}
	return u, true
}

// SRV-1: 35 consecutive uploads with thumbnails MUST NOT leak upload slots or hit FLOOD_WAIT_5!
func TestRound16ThumbnailUploadSlotNoLeak35Times(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 96101, "test01", "Test123456!")
	dummyVideo := append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), bytes.Repeat([]byte("V"), 1024-24)...)
	dummyThumb := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}

	for i := 0; i < 35; i++ {
		vidFileID := int64(700000 + i*2)
		thumbFileID := int64(700001 + i*2)

		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID:   vidFileID,
			FilePart: 0,
			Bytes:    dummyVideo,
		}); err != nil {
			t.Fatalf("upload video #%d failed (SRV-1 leak?): %v", i+1, err)
		}
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID:   thumbFileID,
			FilePart: 0,
			Bytes:    dummyThumb,
		}); err != nil {
			t.Fatalf("upload thumb #%d failed (SRV-1 leak?): %v", i+1, err)
		}

		mf, _, _, err := gw.commitInputFileWithThumb(
			ctx,
			u1.UID,
			&tg.InputFile{ID: vidFileID, Parts: 1, Name: fmt.Sprintf("clip_%d.mp4", i)},
			&tg.InputFile{ID: thumbFileID, Parts: 1, Name: fmt.Sprintf("thumb_%d.jpg", i)},
			"video",
			"video/mp4",
		)
		if err != nil || mf == nil {
			t.Fatalf("commitInputFileWithThumb #%d failed: %v", i+1, err)
		}
	}

	gw.uploadsMu.Lock()
	remainingSlots := gw.userUploadCount[u1.UID]
	remainingBufs := len(gw.uploads)
	gw.uploadsMu.Unlock()
	if remainingSlots != 0 || remainingBufs != 0 {
		t.Fatalf("SRV-1 REGRESSION: expected 0 leaked upload slots and buffers, got slots=%d bufs=%d", remainingSlots, remainingBufs)
	}

	// Also verify SweepStaleUploadsNow decrements userUploadCount!
	staleFID := int64(799999)
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   staleFID,
		FilePart: 0,
		Bytes:    dummyThumb,
	}); err != nil {
		t.Fatalf("upload stale part: %v", err)
	}
	gw.uploadsMu.Lock()
	if buf := gw.uploads[uploadKey{UploaderUID: u1.UID, FileID: staleFID}]; buf != nil {
		buf.mu.Lock()
		buf.lastActiveAt = time.Now().Add(-2 * time.Hour)
		buf.mu.Unlock()
	}
	gw.uploadsMu.Unlock()
	if removed := gw.SweepStaleUploadsNow(); removed != 1 {
		t.Fatalf("expected 1 stale upload removed, got %d", removed)
	}
	gw.uploadsMu.Lock()
	afterSweepSlots := gw.userUploadCount[u1.UID]
	gw.uploadsMu.Unlock()
	if afterSweepSlots != 0 {
		t.Fatalf("SRV-1 REGRESSION: SweepStaleUploadsNow leaked upload slot count=%d", afterSweepSlots)
	}
}

// SRV-2: Settings update invalidation reflected immediately in help.getAppConfig + concurrent -race reads.
func TestRound16SettingsCacheInvalidation(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, _ := signInTestSession(t, gw, 96201, "test01", "Test123456!")
	getAppKV := func() map[string]tg.JSONValueClass {
		obj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
		if err != nil {
			t.Fatalf("help.getAppConfig: %v", err)
		}
		kv := map[string]tg.JSONValueClass{}
		for _, e := range obj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
			kv[e.Key] = e.Value
		}
		return kv
	}

	kv1 := getAppKV()
	if v, ok := kv1["fdb_story_daily_limit"].(*tg.JSONNumber); !ok || v.Value != 5 {
		t.Fatalf("expected initial fdb_story_daily_limit=5, got %+v", kv1["fdb_story_daily_limit"])
	}

	settings, _ := st.GetSettings(ctx)
	settings.StoryDailyLimit = 11
	settings.StoryMaxVideoSec = 45
	if err := st.UpdateSettings(ctx, settings); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	kv2 := getAppKV()
	if v, ok := kv2["fdb_story_daily_limit"].(*tg.JSONNumber); !ok || v.Value != 11 {
		t.Fatalf("expected updated fdb_story_daily_limit=11 immediately, got %+v", kv2["fdb_story_daily_limit"])
	}
	if v, ok := kv2["fdb_story_max_video_sec"].(*tg.JSONNumber); !ok || v.Value != 45 {
		t.Fatalf("expected updated fdb_story_max_video_sec=45 immediately, got %+v", kv2["fdb_story_max_video_sec"])
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if id == 0 && j%4 == 0 {
					cur, _ := st.GetSettings(ctx)
					cur.StoryDailyLimit = 5 + (j % 10)
					_ = st.UpdateSettings(ctx, cur)
				}
				if _, err := st.GetSettings(ctx); err != nil {
					t.Errorf("GetSettings race err: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
}

// SRV-3 + SRV-4: Batch ID caps (<=200 with dedup) AND upload.getFile authorization check.
func TestRound16BatchCapsAndUploadGetFileAuth(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 96301, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 96302, "test02", "Test123456!")
	u3 := &models.User{
		UID:      "u_r16_intruder",
		Username: "r16_intruder",
		Nickname: "Intruder",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, u3)
	s3 := newTestLiveSession(u3.UID, 96303, 96303)
	adminUser, _ := st.GetUserByUsername(ctx, "admin")
	sAdmin := newTestLiveSession(adminUser.UID, 96304, 96304)

	// 1. SRV-3: Batch caps <= 200 on GetMessagesViews, TranslateText, SearchCounters, ForwardMessages, DeleteMessages.
	manyIDs := make([]int, 260)
	manyRandIDs := make([]int64, 260)
	manyTexts := make([]tg.TextWithEntities, 260)
	manyFilters := make([]tg.MessagesFilterClass, 260)
	for i := 0; i < 260; i++ {
		manyIDs[i] = 900000 + i
		manyRandIDs[i] = int64(800000 + i)
		manyTexts[i] = tg.TextWithEntities{Text: "hello"}
		manyFilters[i] = &tg.InputMessagesFilterPhotos{}
	}
	viewsObj, err := callRPC(t, gw, s1, &tg.MessagesGetMessagesViewsRequest{
		Peer: &tg.InputPeerSelf{},
		ID:   manyIDs,
	})
	if err != nil {
		t.Fatalf("MessagesGetMessagesViews: %v", err)
	}
	if got := len(viewsObj.(*tg.MessagesMessageViews).Views); got != maxMTProtoBatchIDs {
		t.Fatalf("SRV-3 REGRESSION: expected GetMessagesViews capped at %d, got %d", maxMTProtoBatchIDs, got)
	}
	transReq := &tg.MessagesTranslateTextRequest{ToLang: "zh"}
	transReq.SetText(manyTexts)
	transObj, err := callRPC(t, gw, s1, transReq)
	if err != nil {
		t.Fatalf("MessagesTranslateText: %v", err)
	}
	if got := len(transObj.(*tg.MessagesTranslateResult).Result); got != maxMTProtoBatchIDs {
		t.Fatalf("SRV-3 REGRESSION: expected TranslateText capped at %d, got %d", maxMTProtoBatchIDs, got)
	}
	cntObj, err := callRPC(t, gw, s1, &tg.MessagesGetSearchCountersRequest{
		Peer:    &tg.InputPeerSelf{},
		Filters: manyFilters,
	})
	if err != nil {
		t.Fatalf("MessagesGetSearchCounters: %v", err)
	}
	if got := len(cntObj.(*tg.MessagesSearchCounterVector).Elems); got != maxMTProtoBatchIDs {
		t.Fatalf("SRV-3 REGRESSION: expected GetSearchCounters capped at %d, got %d", maxMTProtoBatchIDs, got)
	}
	// Verify capDedupIntIDs deduplicates and caps to 200
	dupIDs := append([]int{1, 1, 2, 2}, manyIDs...)
	capped := capDedupIntIDs(dupIDs, maxMTProtoBatchIDs)
	if len(capped) != maxMTProtoBatchIDs {
		t.Fatalf("expected capDedupIntIDs len=%d, got %d", maxMTProtoBatchIDs, len(capped))
	}

	// 2. SRV-4: upload.getFile authorization check for private document/photo!
	secretKey := "2026/12/r16_private_doc.bin"
	_ = os.MkdirAll(filepath.Join(gw.cfg.MediaDir, "2026/12"), 0o755)
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, secretKey), []byte("TOP-SECRET-DM-PAYLOAD"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fid_r16_priv_doc",
		UploaderUID: u1.UID,
		Kind:        "file",
		FileName:    "secret.bin",
		MimeType:    "application/octet-stream",
		StorageKey:  secretKey,
		SizeBytes:   21,
		CreatedAt:   time.Now(),
	})
	// Attach to DM between u1 and u2 ONLY (u3 is NOT a participant!).
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r16_priv_doc",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeFile,
		PayloadJSON: `{"type":5,"file_id":"fid_r16_priv_doc","url":"/api/v1/media/fid_r16_priv_doc"}`,
		CreatedAt:   time.Now(),
	})
	docTGID := gw.idMap.FileID("fid_r16_priv_doc")
	getReq := &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{
			ID:         docTGID,
			AccessHash: gw.idMap.AccessHash("doc", docTGID),
		},
		Limit: 65536,
	}
	// Intruder u3 MUST be denied with 403 CHAT_FORBIDDEN even with valid AccessHash!
	if _, err := callRPC(t, gw, s3, getReq); err == nil {
		t.Fatalf("SRV-4 REGRESSION: unauthorized user downloaded private DM media via upload.getFile!")
	} else if !tgerr.Is(err, "CHAT_FORBIDDEN") {
		t.Fatalf("expected CHAT_FORBIDDEN for unauthorized upload.getFile, got %v", err)
	}
	// Uploader u1, DM peer u2, and admin MUST all succeed!
	for label, sess := range map[string]*liveSession{"uploader": s1, "dm_peer": s2, "admin": sAdmin} {
		res, err := callRPC(t, gw, sess, getReq)
		if err != nil {
			t.Fatalf("expected %s to download private media, got err=%v", label, err)
		}
		if string(res.(*tg.UploadFile).Bytes) != "TOP-SECRET-DM-PAYLOAD" {
			t.Fatalf("unexpected bytes for %s", label)
		}
	}
}

// SRV-6: Multi-pin unpin fallback + PmOneside + Forward APNs + Poll CloseDate/Quiz lock + VideoCall admin bypass + CheckUsername lock + HideReadMarks + Group edit/delete broadcasts + DeleteHistory >200.
func TestRound16PinOnesideForwardAPNsAndQuizLock(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 96401, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 96402, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	s1, _, _, c1 := attachLivePushPipe(t, gw, u1.UID, 96411)
	defer c1()
	s2, ak2, mc2, c2 := attachLivePushPipe(t, gw, u2.UID, 96412)
	defer c2()

	u2Peer := &tg.InputPeerUser{
		UserID:     gw.idMap.UserID(ctx, st, u2.UID),
		AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u2.UID)),
	}

	// 1. Multi-pin unpin fallback + 1v1 PmOneside
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	m1 := &models.AuditMessage{MessageID: "m_r16_pin1", ChannelID: dmKey, ChannelType: models.ChannelTypePerson, FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"pin one"}`, CreatedAt: time.Now().Add(-2 * time.Minute)}
	m2 := &models.AuditMessage{MessageID: "m_r16_pin2", ChannelID: dmKey, ChannelType: models.ChannelTypePerson, FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"pin two"}`, CreatedAt: time.Now().Add(-time.Minute)}
	_ = st.SaveAuditMessage(ctx, m1)
	_ = st.SaveAuditMessage(ctx, m2)
	tgM1 := gw.idMap.MsgID(m1.MessageID)
	tgM2 := gw.idMap.MsgID(m2.MessageID)

	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdatePinnedMessageRequest{Peer: u2Peer, ID: tgM1}); err != nil {
		t.Fatalf("pin m1: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdatePinnedMessageRequest{Peer: u2Peer, ID: tgM2}); err != nil {
		t.Fatalf("pin m2: %v", err)
	}
	// Drain peer push updates from the 2 shared pins
	for {
		if _, ok := readPushedUpdatesOpt(gw, ak2, mc2, 80*time.Millisecond); !ok {
			break
		}
	}
	// Unpin m2 -> main pinned slot MUST fall back to m1 (NOT clear to nil)!
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdatePinnedMessageRequest{Peer: u2Peer, ID: tgM2, Unpin: true}); err != nil {
		t.Fatalf("unpin m2: %v", err)
	}
	mainPin, err := st.GetPinnedMessage(ctx, dmKey, models.ChannelTypePerson)
	if err != nil || mainPin == nil || mainPin.MessageID != m1.MessageID {
		t.Fatalf("SRV-6 REGRESSION: unpinning m2 should fall back main pin to m1, got %+v err=%v", mainPin, err)
	}
	for {
		if _, ok := readPushedUpdatesOpt(gw, ak2, mc2, 80*time.Millisecond); !ok {
			break
		}
	}
	// 1v1 PmOneside=true MUST NOT push pin update to peer u2!
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdatePinnedMessageRequest{Peer: u2Peer, ID: tgM2, PmOneside: true}); err != nil {
		t.Fatalf("pm_oneside pin: %v", err)
	}
	if upd, ok := readPushedUpdatesOpt(gw, ak2, mc2, 120*time.Millisecond); ok {
		t.Fatalf("SRV-6 REGRESSION: PmOneside=true pushed update to peer: %T", upd)
	}

	// 2. ForwardMessages triggers APNs push!
	var apnsMu sync.Mutex
	apnsHits := 0
	apnsTS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apnsMu.Lock()
		apnsHits++
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	apnsTS.EnableHTTP2 = true
	apnsTS.StartTLS()
	defer apnsTS.Close()
	sender, err := api.NewAPNSSenderFromPEM(generateRound16ECDSAPEM(t), "KEY1234567", "TEAM123456", "com.fadianbao.im", false, apnsTS.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	sender.SetEndpointBase(apnsTS.URL)
	apiSrv.SetAPNSSender(sender)
	uOff := &models.User{
		UID:      "u_r16_apns_off",
		Username: "r16_apns_off",
		Nickname: "OfflineAPNs",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, uOff)
	_ = st.AddFriend(ctx, u1.UID, uOff.UID, "")
	_ = st.AddFriend(ctx, uOff.UID, u1.UID, "")
	uOffTGID := gw.idMap.UserID(ctx, st, uOff.UID)
	uOffPeer := &tg.InputPeerUser{UserID: uOffTGID, AccessHash: gw.idMap.AccessHash("user", uOffTGID)}
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{
		UID:       uOff.UID,
		TokenType: 1,
		Token:     "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
	})
	if _, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: u2Peer,
		ToPeer:   uOffPeer,
		ID:       []int{tgM1},
		RandomID: []int64{99887766},
	}); err != nil {
		t.Fatalf("MessagesForwardMessages: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apnsMu.Lock()
		hits := apnsHits
		apnsMu.Unlock()
		if hits > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	apnsMu.Lock()
	gotAPNs := apnsHits
	apnsMu.Unlock()
	if gotAPNs == 0 {
		t.Fatalf("SRV-6 REGRESSION: handleForwardMessages did not trigger NotifyMessageAPNs")
	}

	// 3. Quiz revote lock (REVOTE_NOT_ALLOWED) & expired CloseDate lock (MESSAGE_POLL_CLOSED).
	quizPoll := &models.Poll{
		PollID:        "poll_r16_quiz",
		MessageID:     "msg_r16_quiz",
		ChannelID:     dmKey,
		ChannelType:   models.ChannelTypePerson,
		CreatorUID:    u1.UID,
		Question:      "2+2=?",
		IsQuiz:        true,
		CorrectOption: 1,
		Options: []models.PollOption{
			{Index: 0, Text: "3"},
			{Index: 1, Text: "4"},
		},
		CreatedAt: time.Now(),
	}
	_ = st.CreatePoll(ctx, quizPoll)
	quizMsg := &models.AuditMessage{
		MessageID:   "msg_r16_quiz",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypePoll,
		PayloadJSON: `{"type":12,"poll":{"poll_id":"poll_r16_quiz"}}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, quizMsg)
	tgQuizMsgID := gw.idMap.MsgID(quizMsg.MessageID)
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer:    &tg.InputPeerUser{UserID: gw.idMap.UserID(ctx, st, u1.UID), AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u1.UID))},
		MsgID:   tgQuizMsgID,
		Options: [][]byte{[]byte("0")},
	}); err != nil {
		t.Fatalf("first quiz vote failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer:    &tg.InputPeerUser{UserID: gw.idMap.UserID(ctx, st, u1.UID), AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u1.UID))},
		MsgID:   tgQuizMsgID,
		Options: [][]byte{[]byte("1")},
	}); !tgerr.Is(err, "REVOTE_NOT_ALLOWED") {
		t.Fatalf("SRV-6 REGRESSION: expected REVOTE_NOT_ALLOWED on quiz revote, got %v", err)
	}

	past := time.Now().Add(-time.Minute)
	closedPoll := &models.Poll{
		PollID:      "poll_r16_expired",
		MessageID:   "msg_r16_closed_poll",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		CreatorUID:  u1.UID,
		Question:    "Expired?",
		CloseDate:   &past,
		Options:     []models.PollOption{{Index: 0, Text: "Yes"}},
		CreatedAt:   time.Now().Add(-time.Hour),
	}
	_ = st.CreatePoll(ctx, closedPoll)
	closedMsg := &models.AuditMessage{
		MessageID:   "msg_r16_closed_poll",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypePoll,
		PayloadJSON: `{"type":12,"poll":{"poll_id":"poll_r16_expired"}}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, closedMsg)
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer:    &tg.InputPeerUser{UserID: gw.idMap.UserID(ctx, st, u1.UID), AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, u1.UID))},
		MsgID:   gw.idMap.MsgID(closedMsg.MessageID),
		Options: [][]byte{[]byte("0")},
	}); !tgerr.Is(err, "MESSAGE_POLL_CLOSED") {
		t.Fatalf("SRV-6 REGRESSION: expected MESSAGE_POLL_CLOSED on expired CloseDate, got %v", err)
	}

	// 4. requestCallCore uses isFeatureAllowed for video calls consistent with PhoneRequestCall (:472) & IsGlobalNonBypassFlag.
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowVideoCall = false
	curSet.AdminBypassFlags = true
	_ = st.UpdateSettings(ctx, curSet)
	adminUser, _ := st.GetUserByUsername(ctx, "admin")
	wantAllowedOff := gw.isFeatureAllowed(ctx, adminUser, "allow_video_call")
	_, callErrOff := gw.requestCallCore(ctx, adminUser.UID, adminUser.Role, u2.UID, bytes.Repeat([]byte{1}, 32), true, defaultPhoneCallProtocol())
	if (callErrOff == nil) != wantAllowedOff {
		t.Fatalf("SRV-6 REGRESSION: requestCallCore (err=%v) diverged from isFeatureAllowed=%v when AllowVideoCall=false", callErrOff, wantAllowedOff)
	}
	curSet.Features.AllowVideoCall = true
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := gw.requestCallCore(ctx, adminUser.UID, adminUser.Role, u2.UID, bytes.Repeat([]byte{2}, 32), true, defaultPhoneCallProtocol()); err != nil {
		t.Fatalf("expected admin video call to succeed when AllowVideoCall=true, got %v", err)
	}

	// 5. AccountCheckUsername uses isEffectiveUsernameLocked (locked non-auto user test01 -> USERNAME_CHANGE_LOCKED).
	if _, err := callRPC(t, gw, s1, &tg.AccountCheckUsernameRequest{Username: "brandnew_r16_name"}); !tgerr.Is(err, "USERNAME_CHANGE_LOCKED") {
		t.Fatalf("SRV-6 REGRESSION: AccountCheckUsername should enforce isEffectiveUsernameLocked, got %v", err)
	}

	// 6. MessagesGetMessageReadParticipants filters out readers with HideReadMarks=true!
	_ = st.RecordMessageRead(ctx, m1.MessageID, dmKey, models.ChannelTypePerson, u2.UID)
	_ = st.SetUserGlobalPrivacy(ctx, u2.UID, models.GlobalPrivacySettings{ShouldHideReadMarks: true})
	rpObj, err := callRPC(t, gw, s1, &tg.MessagesGetMessageReadParticipantsRequest{Peer: u2Peer, MsgID: tgM1})
	if err != nil {
		t.Fatalf("MessagesGetMessageReadParticipants: %v", err)
	}
	if len(rpObj.(*tg.ReadParticipantDateVector).Elems) != 0 {
		t.Fatalf("SRV-6 REGRESSION: HideReadMarks reader leaked in MessagesGetMessageReadParticipants!")
	}
	_ = st.SetUserGlobalPrivacy(ctx, u2.UID, models.GlobalPrivacySettings{ShouldHideReadMarks: false})

	// 7. MessagesDeleteHistory > 200 messages collects all TG IDs without leaving ghost messages.
	bulkGroup := &models.Group{GroupID: "g_r16_bulkdel", Name: "BulkDel", OwnerUID: u1.UID, Kind: models.GroupKindGroup, MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now()}
	_ = st.CreateGroup(ctx, bulkGroup)
	baseT := time.Now().Add(-10 * time.Minute)
	for i := 0; i < 230; i++ {
		mid := fmt.Sprintf("m_r16_bulk_%03d", i)
		tid := gw.idMap.MsgID(mid)
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   mid,
			TGMsgID:     tid,
			ChannelID:   bulkGroup.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"type":1,"text":"bulk"}`,
			CreatedAt:   baseT.Add(time.Duration(i) * time.Second),
		})
	}
	collected := gw.collectChannelTGMsgIDsForDelete(ctx, u1.UID, bulkGroup.GroupID, models.ChannelTypeGroup, 5000)
	if len(collected) != 230 {
		t.Fatalf("SRV-6 REGRESSION: expected 230 messages collected beyond 200 boundary, got %d", len(collected))
	}
}

// SRV-5: Supergroup read receipts MUST NOT fan out UpdateReadChannelOutbox to all members; IDMapper has NO 5,000 cap.
func TestRound16SupergroupReadNoStormAndIDMapperUnbounded(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 96501, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 96502, "test02", "Test123456!")

	// Two sessions for reader u1 (s1a reads, s1b should get UpdateReadChannelInbox) + session for other member u2 (MUST NOT get UpdateReadChannelOutbox!).
	s1a, _, _, c1a := attachLivePushPipe(t, gw, u1.UID, 96511)
	defer c1a()
	_, ak1b, mc1b, c1b := attachLivePushPipe(t, gw, u1.UID, 96512)
	defer c1b()
	_, ak2, mc2, c2 := attachLivePushPipe(t, gw, u2.UID, 96513)
	defer c2()

	grp := &models.Group{
		GroupID:    "g_r16_supergroup",
		Name:       "Supergroup NoStorm",
		OwnerUID:   u1.UID,
		Kind:       models.GroupKindGroup,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	msg := &models.AuditMessage{
		MessageID:   "msg_r16_sg_1",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u2.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hello supergroup"}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, msg)
	tgMsgID := gw.idMap.MsgID(msg.MessageID)

	// Simulate group read event through the hub bridge as emitted by ChannelsReadHistory / REST markRead!
	readPayload, _ := json.Marshal(map[string]any{
		"type":        models.MsgTypeRead,
		"last_msg_id": msg.MessageID,
		"reader_uid":  u1.UID,
	})
	gw.markOriginSession("read:"+u1.UID+":"+msg.MessageID, s1a.key(), 0)
	gw.onHubEvent([]string{u1.UID, u2.UID}, wshub.Event{
		Type:        "message.event",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		Payload:     readPayload,
		Timestamp:   time.Now().UnixMilli(),
	})

	// Reader's other device s1b MUST receive UpdateReadChannelInbox!
	upd1b, ok := readPushedUpdatesOpt(gw, ak1b, mc1b, 600*time.Millisecond)
	if !ok {
		t.Fatalf("expected reader's other device s1b to receive UpdateReadChannelInbox")
	}
	foundInbox := false
	if u, ok := upd1b.(*tg.Updates); ok {
		for _, item := range u.Updates {
			if ri, ok := item.(*tg.UpdateReadChannelInbox); ok && ri.MaxID == tgMsgID {
				foundInbox = true
			}
		}
	}
	if !foundInbox {
		t.Fatalf("expected UpdateReadChannelInbox(MaxID=%d) on s1b, got %+v", tgMsgID, upd1b)
	}
	// Other group member u2 MUST receive ZERO read-receipt storm updates!
	if upd2, ok := readPushedUpdatesOpt(gw, ak2, mc2, 150*time.Millisecond); ok {
		t.Fatalf("SRV-5 REGRESSION: supergroup read broadcast UpdateReadChannelOutbox to non-reader member u2: %+v", upd2)
	}

	// IDMapper unbounded pagination (>5,000 groups)!
	const totalGroups = 5050
	for i := 0; i < totalGroups; i++ {
		_ = st.CreateGroup(ctx, &models.Group{
			GroupID:   fmt.Sprintf("g_scale_%05d", i),
			Name:      fmt.Sprintf("Scale %d", i),
			OwnerUID:  u1.UID,
			Kind:      models.GroupKindGroup,
			CreatedAt: time.Now(),
		})
	}
	freshMap := NewIDMapper("scale-secret")
	freshMap.SeedFromStore(ctx, st)
	targetGID := fmt.Sprintf("g_scale_%05d", totalGroups-1)
	tgChID := freshMap.GroupID(ctx, st, targetGID)
	if resolved := freshMap.ResolveGroupID(ctx, st, tgChID); resolved != targetGID {
		t.Fatalf("SRV-5 REGRESSION: IDMapper failed to resolve group #%d beyond 5,000 cap (got %q)", totalGroups-1, resolved)
	}
	// Also verify ResolveGroupID on-demand paginated lookup when not seeded!
	coldMap := NewIDMapper("scale-secret")
	coldMap.st = st
	if resolved := coldMap.ResolveGroupID(ctx, st, tgChID); resolved != targetGID {
		t.Fatalf("SRV-5 REGRESSION: cold IDMapper.ResolveGroupID failed beyond 5,000 cap (got %q)", resolved)
	}
}

// Part B: Full MTProto Stories Parity, Commercial Controls, D4 Privacy, Direct-OSS Interop, 5 New RPCs & Real-Time Fanout!
func TestRound16StoriesFullParity(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	gw.cfg.JWTSecret = "r16-stories-cdn-secret"

	_, u1 := signInTestSession(t, gw, 96601, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 96602, "test02", "Test123456!")
	u3 := &models.User{
		UID:      "u_r16_stranger_mt",
		Username: "r16_stranger_mt",
		Nickname: "StrangerMT",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, u3)
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	s1, _, _, c1 := attachLivePushPipe(t, gw, u1.UID, 96611)
	defer c1()
	s2, ak2, mc2, c2 := attachLivePushPipe(t, gw, u2.UID, 96612)
	defer c2()
	s3 := newTestLiveSession(u3.UID, 96613, 96613)

	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}

	// 1. help.getAppConfig emits stories_posting="enabled" + commercial quota defaults!
	appCfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig: %v", err)
	}
	kv := map[string]tg.JSONValueClass{}
	for _, e := range appCfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kv[e.Key] = e.Value
	}
	if v, ok := kv["stories_posting"].(*tg.JSONString); !ok || v.Value != "enabled" {
		t.Fatalf("expected stories_posting=enabled, got %+v", kv["stories_posting"])
	}
	if v, ok := kv["stories_entities"].(*tg.JSONString); !ok || v.Value != "enabled" {
		t.Fatalf("expected stories_entities=enabled, got %+v", kv["stories_entities"])
	}
	if v, ok := kv["fdb_story_daily_limit"].(*tg.JSONNumber); !ok || v.Value != 5 {
		t.Fatalf("expected fdb_story_daily_limit=5, got %+v", kv["fdb_story_daily_limit"])
	}
	if v, ok := kv["fdb_story_max_video_sec"].(*tg.JSONNumber); !ok || v.Value != 30 {
		t.Fatalf("expected fdb_story_max_video_sec=30, got %+v", kv["fdb_story_max_video_sec"])
	}
	if v, ok := kv["fdb_story_default_noforwards"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected fdb_story_default_noforwards=true, got %+v", kv["fdb_story_default_noforwards"])
	}

	// 2. 30s video duration enforcement rejects 35s video with 400 VIDEO_TOO_LONG!
	vidTooLongFID := int64(880001)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: vidTooLongFID, FilePart: 0, Bytes: bytes.Repeat([]byte("M"), 256)})
	if _, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: vidTooLongFID, Parts: 1, Name: "long.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 35, W: 720, H: 1280},
			},
		},
		PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
		RandomID:     111001,
	}); !tgerr.Is(err, "VIDEO_TOO_LONG") {
		t.Fatalf("expected VIDEO_TOO_LONG for 35s story, got %v", err)
	}

	// 3. Send valid video story with thumbnail + noforwards=true + contacts privacy -> pushes UpdateStory to friend s2!
	vidFID := int64(880002)
	thumbFID := int64(880003)
	var thumbBuf bytes.Buffer
	thumbImg := image.NewRGBA(image.Rect(0, 0, 4, 4))
	thumbImg.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	_ = jpeg.Encode(&thumbBuf, thumbImg, nil)
	dummyJPG := thumbBuf.Bytes()
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: vidFID, FilePart: 0, Bytes: append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), bytes.Repeat([]byte("V"), 512-24)...)})
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: thumbFID, FilePart: 0, Bytes: dummyJPG})
	sendReq := &tg.StoriesSendStoryRequest{
		Peer:       &tg.InputPeerSelf{},
		Noforwards: true,
		Pinned:     true,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: vidFID, Parts: 1, Name: "story_ok.mp4"},
			Thumb:    &tg.InputFile{ID: thumbFID, Parts: 1, Name: "poster.jpg"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 22, W: 720, H: 1280},
			},
		},
		Caption:      "Hello Round 16 Story",
		Entities:     []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 5}},
		PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowContacts{}},
		RandomID:     111002,
	}
	sendReq.SetCaption("Hello Round 16 Story")
	sendReq.SetEntities([]tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 5}})
	sendRes, err := callRPC(t, gw, s1, sendReq)
	if err != nil {
		t.Fatalf("StoriesSendStory failed: %v", err)
	}
	sentItem := sendRes.(*tg.Updates).Updates[0].(*tg.UpdateStory).Story.(*tg.StoryItem)
	story1ID := sentItem.ID
	if !sentItem.Noforwards || !sentItem.Pinned || !sentItem.Contacts {
		t.Fatalf("expected Noforwards=true, Pinned=true, Contacts=true on sent story, got %+v", sentItem)
	}
	mDoc, ok := sentItem.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("expected MessageMediaDocument for video story, got %T", sentItem.Media)
	}
	doc := mDoc.Document.(*tg.Document)
	if !strings.HasPrefix(string(doc.FileReference), "fdb1|") {
		t.Fatalf("expected signed ESA CDN FileReference fdb1|..., got %q", string(doc.FileReference))
	}
	if thumbs, ok := doc.GetThumbs(); !ok || len(thumbs) == 0 {
		t.Fatalf("expected video story Document.Thumbs populated from uploaded thumbnail")
	}

	// Verify real-time UpdateStory fanout arrived on friend s2 (skip any unrelated login-alert UpdateNewMessage)!
	gotStoryPush := false
	storyDeadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(storyDeadline) && !gotStoryPush {
		rem := time.Until(storyDeadline)
		pushedToS2, ok := readPushedUpdatesOpt(gw, ak2, mc2, rem)
		if !ok {
			break
		}
		if us, ok := pushedToS2.(*tg.Updates); ok {
			for _, u := range us.Updates {
				if ust, ok := u.(*tg.UpdateStory); ok {
					if si, ok := ust.Story.(*tg.StoryItem); ok && si.ID == story1ID {
						gotStoryPush = true
						break
					}
				}
			}
		}
	}
	if !gotStoryPush {
		t.Fatalf("expected friend s2 to receive real-time UpdateStory(ID=%d)", story1ID)
	}

	// 4. Direct-OSS media_file_id interop (REST/Web created with /oss-media/<key> + FastStartReady=true -> non-empty Document + faststart FileReference)!
	ossVidMF := &models.MediaFile{
		FileID:          "fid_r16_direct_oss_vid",
		UploaderUID:     u1.UID,
		Kind:            "video",
		FileName:        "oss_story.mp4",
		MimeType:        "video/mp4",
		StorageKey:      "2026/12/oss_story.mp4",
		PosterKey:       "2026/12/oss_story_poster.jpg",
		PosterSizeBytes: 4096,
		SizeBytes:       654321,
		Width:           1080,
		Height:          1920,
		DurationMS:      18500,
		FastStartReady:  true,
		OSSSynced:       true,
		CreatedAt:       time.Now(),
	}
	_ = st.SaveMediaFile(ctx, ossVidMF)
	ossStory := &models.UserStory{
		StoryID:     "st_r16_direct_oss",
		UserUID:     u1.UID,
		MediaURL:    "https://cdn.aiwl2027.com/oss-media/2026/12/oss_story.mp4?sig=abc",
		MediaFileID: ossVidMF.FileID,
		MediaType:   "video",
		DurationMS:  18500,
		Width:       1080,
		Height:      1920,
		NoForwards:  true,
		Privacy:     "everybody",
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	}
	_ = st.CreateStory(ctx, ossStory)
	ossStoryIntID := gw.idMap.MsgID(ossStory.StoryID)
	mappedOSS := gw.mapStoryItem(ctx, *ossStory, u2.UID)
	ossDocMedia, ok := mappedOSS.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("P0 REGRESSION: Direct-OSS story mapped to %T instead of MessageMediaDocument!", mappedOSS.Media)
	}
	ossDoc := ossDocMedia.Document.(*tg.Document)
	if !strings.Contains(string(ossDoc.FileReference), "|faststart|") {
		t.Fatalf("expected faststart ESA CDN FileReference for FastStartReady story, got %q", string(ossDoc.FileReference))
	}

	// 5. D4 privacy enforcement:
	// - Stranger s3 MUST NOT see u1 in home ribbon stories.getAllStories!
	// - Stranger s3 MUST NOT see u1's contacts-only story1ID via stories.getPeerStories or stories.getStoriesByID!
	// - Friend s2 CAN see both stories in stories.getAllStories and stories.getStoriesByID!
	allS3Obj, _ := callRPC(t, gw, s3, &tg.StoriesGetAllStoriesRequest{})
	if len(allS3Obj.(*tg.StoriesAllStories).PeerStories) != 0 {
		t.Fatalf("D4 REGRESSION: stranger s3 saw non-friend stories in home ribbon getAllStories!")
	}
	byIDS3Obj, _ := callRPC(t, gw, s3, &tg.StoriesGetStoriesByIDRequest{Peer: u1Peer, ID: []int{story1ID, ossStoryIntID}})
	if got := len(byIDS3Obj.(*tg.StoriesStories).Stories); got != 1 {
		t.Fatalf("D4 REGRESSION: stranger should see only the everybody story (1), not contacts-only story; got %d", got)
	}
	byIDS2Obj, _ := callRPC(t, gw, s2, &tg.StoriesGetStoriesByIDRequest{Peer: u1Peer, ID: []int{story1ID, ossStoryIntID}})
	if got := len(byIDS2Obj.(*tg.StoriesStories).Stories); got != 2 {
		t.Fatalf("expected friend s2 to see both stories via getStoriesByID, got %d", got)
	}

	// 6. stories.readStories + stories.sendReaction + stories.getStoriesViews + stories.getAllReadPeerStories + stories.exportStoryLink + stories.editStory!
	if _, err := callRPC(t, gw, s2, &tg.StoriesReadStoriesRequest{Peer: u1Peer, MaxID: story1ID}); err != nil {
		t.Fatalf("StoriesReadStories: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.StoriesSendReactionRequest{
		Peer:     u1Peer,
		StoryID:  story1ID,
		Reaction: &tg.ReactionEmoji{Emoticon: "❤️"},
	}); err != nil {
		t.Fatalf("StoriesSendReaction: %v", err)
	}
	// Stranger cannot react to contacts-only story!
	if _, err := callRPC(t, gw, s3, &tg.StoriesSendReactionRequest{
		Peer:     u1Peer,
		StoryID:  story1ID,
		Reaction: &tg.ReactionEmoji{Emoticon: "❤️"},
	}); err == nil {
		t.Fatalf("expected stranger reaction on contacts-only story to be rejected")
	}

	viewsObj, err := callRPC(t, gw, s1, &tg.StoriesGetStoriesViewsRequest{Peer: &tg.InputPeerSelf{}, ID: []int{story1ID}})
	if err != nil {
		t.Fatalf("StoriesGetStoriesViews: %v", err)
	}
	svs := viewsObj.(*tg.StoriesStoryViews)
	if len(svs.Views) != 1 || svs.Views[0].ViewsCount < 1 || svs.Views[0].ReactionsCount != 1 || len(svs.Views[0].RecentViewers) != 1 {
		t.Fatalf("unexpected StoriesGetStoriesViews result: %+v", svs.Views)
	}

	readAllObj, err := callRPC(t, gw, s2, &tg.StoriesGetAllReadPeerStoriesRequest{})
	if err != nil {
		t.Fatalf("StoriesGetAllReadPeerStories: %v", err)
	}
	if len(readAllObj.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected real UpdateReadStories from StoriesGetAllReadPeerStories")
	}

	linkObj, err := callRPC(t, gw, s2, &tg.StoriesExportStoryLinkRequest{Peer: u1Peer, ID: story1ID})
	if err != nil {
		t.Fatalf("StoriesExportStoryLink: %v", err)
	}
	expLink := linkObj.(*tg.ExportedStoryLink).Link
	if !strings.HasPrefix(expLink, "https://aiwl2027.com/u/") || strings.Contains(expLink, "t.me") || !strings.HasSuffix(expLink, fmt.Sprintf("/s/%d", story1ID)) {
		t.Fatalf("unexpected exported story link: %q", expLink)
	}

	editReq := &tg.StoriesEditStoryRequest{Peer: &tg.InputPeerSelf{}, ID: story1ID}
	editReq.SetCaption("Edited via MTProto")
	editObj, err := callRPC(t, gw, s1, editReq)
	if err != nil {
		t.Fatalf("StoriesEditStory: %v", err)
	}
	editedItem := editObj.(*tg.Updates).Updates[0].(*tg.UpdateStory).Story.(*tg.StoryItem)
	if !editedItem.Edited || editedItem.Caption != "Edited via MTProto" {
		t.Fatalf("expected Edited=true and updated caption, got %+v", editedItem)
	}

	// 7. stories.getPeerMaxIDs, mapUser.StoriesMaxID, users.getFullUser.Stories!
	maxIDsObj, err := callRPC(t, gw, s2, &tg.StoriesGetPeerMaxIDsRequest{ID: []tg.InputPeerClass{u1Peer}})
	if err != nil {
		t.Fatalf("StoriesGetPeerMaxIDs: %v", err)
	}
	if elems := maxIDsObj.(*tg.RecentStoryVector).Elems; len(elems) != 1 || elems[0].MaxID == 0 {
		t.Fatalf("expected real non-zero MaxID from StoriesGetPeerMaxIDs, got %+v", elems)
	}
	mappedU1 := gw.mapUser(ctx, u1, u2.UID, false)
	if sm, ok := mappedU1.GetStoriesMaxID(); !ok || sm.MaxID == 0 {
		t.Fatalf("expected mapUser.StoriesMaxID populated for avatar ring, got ok=%v sm=%+v", ok, sm)
	}
	fullU1Obj, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}})
	if err != nil {
		t.Fatalf("UsersGetFullUser: %v", err)
	}
	if ps, ok := fullU1Obj.(*tg.UsersUserFull).FullUser.GetStories(); !ok || len(ps.Stories) < 2 {
		t.Fatalf("expected UserFull.Stories populated with active stories, got ok=%v count=%d", ok, len(ps.Stories))
	}

	// 8. Daily quota enforcement (already have 2 active stories created in last 24h -> 3 more succeed, 6th returns 420 STORIES_TOO_MUCH)!
	for i := 0; i < 3; i++ {
		pfid := int64(880100 + i)
		_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: pfid, FilePart: 0, Bytes: dummyJPG})
		if _, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
			Peer:         &tg.InputPeerSelf{},
			Media:        &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: pfid, Parts: 1, Name: "p.jpg"}},
			PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			RandomID:     int64(222000 + i),
		}); err != nil {
			t.Fatalf("story #%d within daily quota failed: %v", i+3, err)
		}
	}
	if _, err := callRPC(t, gw, s1, &tg.StoriesCanSendStoryRequest{Peer: &tg.InputPeerSelf{}}); !tgerr.Is(err, "STORIES_TOO_MUCH") {
		t.Fatalf("expected STORIES_TOO_MUCH from canSendStory at daily limit 5, got %v", err)
	}
	overFID := int64(880199)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: overFID, FilePart: 0, Bytes: dummyJPG})
	if _, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
		Peer:         &tg.InputPeerSelf{},
		Media:        &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: overFID, Parts: 1, Name: "over.jpg"}},
		PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
		RandomID:     222999,
	}); !tgerr.Is(err, "STORIES_TOO_MUCH") {
		t.Fatalf("expected STORIES_TOO_MUCH on 6th daily story, got %v", err)
	}

	// 9. Bidirectional Admin Delete -> MTProto StoryItemDeleted real-time fanout via updates_bridge!
	for {
		if _, ok := readPushedUpdatesOpt(gw, ak2, mc2, 60*time.Millisecond); !ok {
			break
		}
	}
	adminDelPayload, _ := json.Marshal(map[string]any{
		"action":         "deleted",
		"owner_uid":      u1.UID,
		"story_id":       ossStory.StoryID,
		"story_int_id":   ossStoryIntID,
		"origin":         "admin",
		"admin_takedown": true,
	})
	gw.onHubEvent(nil, wshub.Event{
		Type:      "story.updated",
		FromUID:   "u_admin",
		Payload:   adminDelPayload,
		Timestamp: time.Now().UnixMilli(),
	})
	foundDeleted := false
	delDeadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(delDeadline) && !foundDeleted {
		delUpd, ok := readPushedUpdatesOpt(gw, ak2, mc2, time.Until(delDeadline))
		if !ok {
			break
		}
		if us, ok := delUpd.(*tg.Updates); ok {
			for _, u := range us.Updates {
				if ust, ok := u.(*tg.UpdateStory); ok {
					if del, ok := ust.Story.(*tg.StoryItemDeleted); ok && del.ID == ossStoryIntID {
						foundDeleted = true
						break
					}
				}
			}
		}
	}
	if !foundDeleted {
		t.Fatalf("expected StoryItemDeleted(ID=%d) on s2 after admin takedown", ossStoryIntID)
	}

	// 10. 30-day archive cleanup deletes expired non-pinned & preserves pinned!
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_mt_old_unpinned",
		UserUID:   u1.UID,
		MediaType: "photo",
		Privacy:   "everybody",
		IsPinned:  false,
		CreatedAt: time.Now().Add(-40 * 24 * time.Hour),
		ExpiresAt: time.Now().Add(-35 * 24 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_mt_old_pinned",
		UserUID:   u1.UID,
		MediaType: "photo",
		Privacy:   "everybody",
		IsPinned:  true,
		CreatedAt: time.Now().Add(-40 * 24 * time.Hour),
		ExpiresAt: time.Now().Add(-35 * 24 * time.Hour),
	})
	delSt := apiSrv.CleanupExpiredArchiveStories(ctx)
	if delSt != 1 {
		t.Fatalf("expected 1 expired non-pinned story deleted, got %d", delSt)
	}
	if _, err := st.GetStory(ctx, "st_mt_old_unpinned"); err == nil {
		t.Fatalf("expired non-pinned story should be deleted")
	}
	if _, err := st.GetStory(ctx, "st_mt_old_pinned"); err != nil {
		t.Fatalf("expired pinned story must be preserved: %v", err)
	}
}
