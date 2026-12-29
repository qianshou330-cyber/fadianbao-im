package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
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
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestRound13CDNFileRefEvictionAndStickersResilience(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	gw.cfg.JWTSecret = "r13-mtproto-cdn-secret"
	s1, u1 := signInTestSession(t, gw, 94101, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 94102, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. tg.Document (video) MUST emit variant="raw" in FileReference; tg.Photo MUST emit variant="orig"!
	vidMF := &models.MediaFile{
		FileID:          "fid_r13_mt_vid",
		UploaderUID:     u1.UID,
		Kind:            "video",
		FileName:        "movie.mp4",
		MimeType:        "video/mp4",
		StorageKey:      "missing_local_vid.mp4", // evicted from local SSD!
		PosterKey:       "missing_local_poster.jpg",
		SizeBytes:       12345678,
		PosterSizeBytes: 8421,
		Width:           1280,
		Height:          720,
		OSSSynced:       true,
		CreatedAt:       time.Now(),
	}
	_ = st.SaveMediaFile(ctx, vidMF)

	rawPayload, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeFile,
		"file_id":    vidMF.FileID,
		"mime_type":  "video/mp4",
		"file_name":  "movie.mp4",
		"size_bytes": vidMF.SizeBytes,
		"width":      1280,
		"height":     720,
	})
	auditVid := &models.AuditMessage{
		MessageID:   "msg_r13_vid",
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeFile,
		PayloadJSON: string(rawPayload),
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, auditVid)
	tgMsg, _, _ := gw.mapAuditMessage(ctx, auditVid, u1.UID)
	mDoc, ok := tgMsg.Media.(*tg.MessageMediaDocument)
	if !ok {
		t.Fatalf("expected MessageMediaDocument, got %T", tgMsg.Media)
	}
	doc, ok := mDoc.Document.(*tg.Document)
	if !ok {
		t.Fatalf("expected *tg.Document, got %T", mDoc.Document)
	}
	refParts := strings.Split(string(doc.FileReference), "|")
	if len(refParts) != 5 || refParts[0] != "fdb1" || refParts[1] != vidMF.FileID || refParts[2] != "raw" {
		t.Fatalf("P0 REGRESSION: tg.Document FileReference must use variant=raw, got %q", string(doc.FileReference))
	}
	// 7-day SSD eviction resilience: video thumb MUST NOT be dropped when local poster is evicted & OSSSynced=true!
	thumbs, hasThumbs := doc.GetThumbs()
	if !hasThumbs || len(thumbs) == 0 {
		t.Fatalf("P0 REGRESSION: video thumbs dropped after local SSD eviction with OSSSynced=true!")
	}
	foundThumbSize := false
	for _, th := range thumbs {
		if ps, ok := th.(*tg.PhotoSize); ok && ps.Type == "m" && ps.Size == 8421 {
			foundThumbSize = true
		}
	}
	if !foundThumbSize {
		t.Fatalf("expected persisted PosterSizeBytes (8421) on evicted video thumb, got %+v", thumbs)
	}

	// 2. Evicted photo: buildPhotoForDC MUST emit variant="orig" and preserve ThumbSizeBytes on "m" instead of origSize!
	imgMF := &models.MediaFile{
		FileID:           "fid_r13_mt_img",
		UploaderUID:      u1.UID,
		Kind:             "image",
		FileName:         "pic.jpg",
		MimeType:         "image/jpeg",
		StorageKey:       "evicted_pic.jpg",
		ThumbKey:         "evicted_pic_m.jpg",
		PreviewKey:       "evicted_pic_x.jpg",
		SizeBytes:        500000,
		ThumbSizeBytes:   12345,
		PreviewSizeBytes: 67890,
		Width:            1600,
		Height:           1200,
		OSSSynced:        true,
		CreatedAt:        time.Now(),
	}
	_ = st.SaveMediaFile(ctx, imgMF)
	pid := gw.idMap.FileID(imgMF.FileID)
	photo := gw.buildPhotoForDC(pid, imgMF.CreatedAt, 1600, 1200, 500000, gw.sessionDC(&reqCtx{session: s1}))
	pRefParts := strings.Split(string(photo.FileReference), "|")
	if len(pRefParts) != 5 || pRefParts[2] != "orig" {
		t.Fatalf("expected tg.Photo FileReference variant=orig, got %q", string(photo.FileReference))
	}
	var gotMSize, gotXSize int
	for _, sz := range photo.Sizes {
		if ps, ok := sz.(*tg.PhotoSize); ok {
			if ps.Type == "m" {
				gotMSize = ps.Size
			}
			if ps.Type == "x" {
				gotXSize = ps.Size
			}
		}
	}
	if gotMSize != 12345 || gotXSize != 67890 {
		t.Fatalf("P0 REGRESSION: evicted photo sizes misreported: m=%d (want 12345) x=%d (want 67890)", gotMSize, gotXSize)
	}
}

func TestRound13AntiBombLimitsOnMTProto(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 94201, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 94202, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	assertMsgTooLong := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected MESSAGE_TOO_LONG error, got nil", label)
		}
		if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "MESSAGE_TOO_LONG" {
			t.Fatalf("%s: expected MESSAGE_TOO_LONG, got %v", label, err)
		}
	}

	// 1. Text > 4096 runes
	_, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: strings.Repeat("a", 4097), RandomID: 1001,
	})
	assertMsgTooLong("text>4096", err)

	// 2. Entities > 100
	ents101 := make([]tg.MessageEntityClass, 101)
	for i := range ents101 {
		ents101[i] = &tg.MessageEntityBold{Offset: 0, Length: 1}
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: "hello", Entities: ents101, RandomID: 1002,
	})
	assertMsgTooLong("entities>100", err)

	// 3. Entity out of UTF-16 bounds
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "hi",
		Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 99}},
		RandomID: 1003,
	})
	assertMsgTooLong("entity bounds", err)

	// 4. Disallowed text_url schemes (javascript:, data:, file:) vs allowed (https:, fdb:, mailto:)
	for idx, badURL := range []string{"javascript:alert(1)", "data:text/html,x", "file:///etc/hosts"} {
		_, err = callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer:     peerU2,
			Message:  "click",
			Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: badURL}},
			RandomID: int64(1010 + idx),
		})
		assertMsgTooLong("bad scheme "+badURL, err)
	}
	for idx, goodURL := range []string{"https://aiwl2027.com", "fdb://chat", "mailto:ops@aiwl2027.com"} {
		if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer:     peerU2,
			Message:  "click",
			Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: goodURL}},
			RandomID: int64(1020 + idx),
		}); err != nil {
			t.Fatalf("allowed scheme %s rejected: %v", goodURL, err)
		}
	}

	// 5. Media caption > 1024 runes
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    &tg.InputMediaDice{Emoticon: "🎲"},
		Message:  strings.Repeat("b", 1025),
		RandomID: 1030,
	})
	assertMsgTooLong("caption>1024", err)

	// 6. Poll > 12 options (Round 29 GAP-04 raised MaxPollOptions to 12)
	pollAns := make([]tg.PollAnswerClass, 13)
	for i := range pollAns {
		pollAns[i] = &tg.PollAnswer{Text: tg.TextWithEntities{Text: fmt.Sprintf("opt %d", i)}, Option: []byte(fmt.Sprintf("%d", i))}
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{Question: tg.TextWithEntities{Text: "pick"}, Answers: pollAns},
		},
		RandomID: 1031,
	})
	assertMsgTooLong("poll>12", err)

	// 7. Todo > 30 items
	todoItems := make([]tg.TodoItem, 31)
	for i := range todoItems {
		todoItems[i] = tg.TodoItem{ID: i + 1, Title: tg.TextWithEntities{Text: fmt.Sprintf("todo %d", i)}}
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaTodo{
			Todo: tg.TodoList{Title: tg.TextWithEntities{Text: "list"}, List: todoItems},
		},
		RandomID: 1032,
	})
	assertMsgTooLong("todo>30", err)

	// 8. Album > 10 items
	albumItems := make([]tg.InputSingleMedia, 11)
	for i := range albumItems {
		albumItems[i] = tg.InputSingleMedia{Media: &tg.InputMediaEmpty{}, RandomID: int64(1100 + i)}
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMultiMediaRequest{
		Peer:       peerU2,
		MultiMedia: albumItems,
	})
	assertMsgTooLong("album>10", err)

	// 9. Edit message validation & edit history retention cap (20 max)
	sentObj, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: "orig", RandomID: 1200,
	})
	if err != nil {
		t.Fatalf("send orig: %v", err)
	}
	var sentTGID int
	for _, u := range sentObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			sentTGID = nm.Message.(*tg.Message).ID
		}
	}
	badEdit := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: sentTGID}
	badEdit.SetMessage(strings.Repeat("z", 4097))
	_, err = callRPC(t, gw, s1, badEdit)
	assertMsgTooLong("edit>4096", err)

	for i := 1; i <= 23; i++ {
		ed := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: sentTGID}
		ed.SetMessage(fmt.Sprintf("edit-%d", i))
		if _, err := callRPC(t, gw, s1, ed); err != nil {
			t.Fatalf("edit %d failed: %v", i, err)
		}
	}
	goID := gw.idMap.ResolveGoMsgID(sentTGID)
	origAudit, _ := st.GetAuditMessage(ctx, goID)
	var hist []map[string]any
	_ = json.Unmarshal([]byte(origAudit.EditHistoryJSON), &hist)
	if len(hist) != api.MaxEditHistoryEntries {
		t.Fatalf("expected MTProto edit history capped at %d, got %d", api.MaxEditHistoryEntries, len(hist))
	}
}

func TestRound13DraftClearGroupLocalHideReadStateAndDiffSync(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 94301, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 94302, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// 1. Atomic cloud draft clear on MTProto send!
	if _, err := callRPC(t, gw, s1, &tg.MessagesSaveDraftRequest{
		Peer:    peerU2,
		Message: "ghost cloud draft",
	}); err != nil {
		t.Fatalf("SaveDraft failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: "real msg", RandomID: 2001,
	}); err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	drafts, _ := st.ListDrafts(ctx, u1.UID)
	for _, d := range drafts {
		if d.ChannelID == u2.UID && d.Text != "" {
			t.Fatalf("expected MTProto send to clear cloud draft, got %+v", d)
		}
	}

	// 2. Group chat: revoke=false locally hides for caller without recalling globally!
	grp := &models.Group{
		GroupID:    "g_r13_mtproto",
		Name:       "MTProto R13 Group",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, grp)
	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chTGID)
	peerGrp := &tg.InputPeerChannel{ChannelID: chTGID, AccessHash: chHash}
	inChan := &tg.InputChannel{ChannelID: chTGID, AccessHash: chHash}

	ptsBefore := gw.currentChannelPts(grp.GroupID)
	var msgIDs []int
	for i := 1; i <= 4; i++ {
		text := fmt.Sprintf("msg-%d", i)
		if i == 3 {
			text = fmt.Sprintf("hey @%s check this", u2.Username)
		}
		res, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer: peerGrp, Message: text, RandomID: int64(2100 + i),
		})
		if err != nil {
			t.Fatalf("group send %d: %v", i, err)
		}
		for _, u := range res.(*tg.Updates).Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				msgIDs = append(msgIDs, nm.Message.(*tg.Message).ID)
			}
		}
	}

	// u2 locally hides msg #2 via revoke=false!
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteMessagesRequest{
		Revoke: false,
		ID:     []int{msgIDs[1]},
	}); err != nil {
		t.Fatalf("group local hide failed: %v", err)
	}
	goMsg2 := gw.idMap.ResolveGoMsgID(msgIDs[1])
	a2, _ := st.GetAuditMessage(ctx, goMsg2)
	if a2 == nil || a2.IsRecalled {
		t.Fatalf("P0 REGRESSION: group revoke=false globally recalled message!")
	}

	// 3. getChannelDifference MUST filter u2's locally hidden message #2!
	diffObj, err := callRPC(t, gw, s2, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: inChan,
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     ptsBefore,
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("getChannelDifference: %v", err)
	}
	chDiff, ok := diffObj.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("expected UpdatesChannelDifference, got %T", diffObj)
	}
	for _, m := range chDiff.NewMessages {
		if tm, ok := m.(*tg.Message); ok && tm.ID == msgIDs[1] {
			t.Fatalf("P0 REGRESSION: locally hidden message %d leaked in getChannelDifference!", msgIDs[1])
		}
	}

	// 4. Mark group read up to msg #1: clears marked_unread, logs group read PTS, computes real StillUnreadCount == 2 (msgs #3 and #4, since #2 is hidden!),
	//    and ChannelDifferenceTooLong (req.Pts=0) MUST preserve real UnreadCount, UnreadMentionsCount, Pinned & IsMuted via buildTGDialog!
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:      u2.UID,
		ChannelID:    grp.GroupID,
		ChannelType:  models.ChannelTypeGroup,
		IsPinned:     true,
		IsMuted:      true,
		MarkedUnread: true,
	})
	ptsBeforeRead := gw.currentChannelPts(grp.GroupID)
	if _, err := callRPC(t, gw, s2, &tg.ChannelsReadHistoryRequest{
		Channel: inChan,
		MaxID:   msgIDs[0],
	}); err != nil {
		t.Fatalf("ChannelsReadHistory: %v", err)
	}
	if gw.currentChannelPts(grp.GroupID) != ptsBeforeRead {
		t.Fatalf("v4.6.5: group read must NOT advance shared channel PTS (before=%d after=%d)", ptsBeforeRead, gw.currentChannelPts(grp.GroupID))
	}
	prefs, _ := st.ListChannelPrefs(ctx, u2.UID)
	for _, p := range prefs {
		if p.ChannelID == grp.GroupID && p.MarkedUnread {
			t.Fatalf("expected marked_unread cleared after ChannelsReadHistory")
		}
	}
	if still := gw.computeStillUnreadCount(ctx, u2.UID, grp.GroupID, models.ChannelTypeGroup, msgIDs[0]); still != 2 {
		t.Fatalf("expected real StillUnreadCount=2 (msgs #3,#4; #2 hidden), got %d", still)
	}

	// ChannelDifferenceTooLong (req.Pts == 0) MUST preserve real dialog prefs & unread counts!
	tooLongObj, err := callRPC(t, gw, s2, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: inChan,
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     0,
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("getChannelDifference(pts=0): %v", err)
	}
	tl, ok := tooLongObj.(*tg.UpdatesChannelDifferenceTooLong)
	if !ok {
		t.Fatalf("expected UpdatesChannelDifferenceTooLong, got %T", tooLongObj)
	}
	dlg, ok := tl.Dialog.(*tg.Dialog)
	if !ok {
		t.Fatalf("expected *tg.Dialog, got %T", tl.Dialog)
	}
	if !dlg.Pinned || !dlg.NotifySettings.Silent || dlg.UnreadCount < 1 || dlg.UnreadMentionsCount < 1 {
		t.Fatalf("P0 REGRESSION: ChannelDifferenceTooLong wiped real dialog metadata! pinned=%v silent=%v unread=%d mentions=%d",
			dlg.Pinned, dlg.NotifySettings.Silent, dlg.UnreadCount, dlg.UnreadMentionsCount)
	}

	// 5. TGHistoryQuery.ExcludeRecalled: recall msg #4 in allow_normal mode -> hidden in GetHistory for u2!
	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeAllowNormal
	sys.AntiRecallPolicy = models.PolicyDisabled
	_ = st.UpdateSettings(ctx, sys)
	_ = st.MarkMessageRecalled(ctx, gw.idMap.ResolveGoMsgID(msgIDs[3]), u1.UID)
	histObj, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: peerGrp, Limit: 20})
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	for _, m := range histObj.(*tg.MessagesChannelMessages).Messages {
		if tm, ok := m.(*tg.Message); ok && tm.ID == msgIDs[3] {
			t.Fatalf("expected recalled msg #4 filtered out of TGHistoryQuery for normal user")
		}
	}
}

func TestRound13SingleflightPingDelayMigrationPresenceAndKillSwitches(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	gw.cfg.DownloadsCDNBaseURL = "https://dl.aiwl2027.com"
	sys, _ := st.GetSettings(ctx)
	sys.MediaCDNURLs = []string{"https://cdn1.aiwl2027.com", "https://cdn2.aiwl2027.com"}
	sys.MediaCDNDirectOSSEnabled = true
	_ = st.UpdateSettings(ctx, sys)

	s1, u1 := signInTestSession(t, gw, 94401, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 94402, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// 1. Singleflight random_id deduplication under concurrency: 8 concurrent SendMessage RPCs with same RandomID create ONLY 1 DB row!
	var wg sync.WaitGroup
	var resMu sync.Mutex
	var results []tg.UpdatesClass
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			obj, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
				Peer: peerU2, Message: "singleflight-dedup", RandomID: 777888999,
			})
			if err != nil {
				t.Errorf("concurrent SendMessage err: %v", err)
				return
			}
			resMu.Lock()
			results = append(results, obj.(tg.UpdatesClass))
			resMu.Unlock()
		}()
	}
	wg.Wait()
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	dmMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20)
	if len(dmMsgs) != 1 {
		t.Fatalf("P0 REGRESSION: concurrent duplicate RandomID created %d DB rows (want 1)", len(dmMsgs))
	}

	// 2. PingDelayDisconnectRequest dynamic timeout (clamped 30s-480s)!
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	mc := newMTConn(c1, c1, c1, serverAbridgedCodec{})
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := c2.Read(buf); err != nil {
				return
			}
		}
	}()
	s1.setConn(mc)
	for _, tc := range []struct {
		delay int
		want  time.Duration
	}{
		{10, 30 * time.Second},
		{180, 180 * time.Second},
		{999, 480 * time.Second},
	} {
		var pb bin.Buffer
		_ = (&mt.PingDelayDisconnectRequest{PingID: int64(tc.delay), DisconnectDelay: tc.delay}).Encode(&pb)
		_ = gw.dispatchEnvelope(&reqCtx{ctx: ctx, session: s1, reqConn: mc, msgID: 1, buf: &pb})
		if got := mc.getIdleTimeout(); got != tc.want {
			t.Fatalf("PingDelayDisconnect(%d): got idleTimeout=%v want %v", tc.delay, got, tc.want)
		}
	}

	// 3. Same-session TCP migration detection via ensureLiveSessionWithMigration!
	c3, c4 := net.Pipe()
	defer c3.Close()
	defer c4.Close()
	mc2 := newMTConn(c3, c3, c3, serverAbridgedCodec{})
	entry := &authKeyEntry{KeyID64: s1.AuthKeyID64, Key: crypto.AuthKey{}, UserUID: u1.UID}
	_, _, migSame := gw.ensureLiveSessionWithMigration(s1.SessionID, entry, mc)
	if migSame {
		t.Fatalf("expected migrated=false on identical conn")
	}
	_, _, migSwap := gw.ensureLiveSessionWithMigration(s1.SessionID, entry, mc2)
	if !migSwap {
		t.Fatalf("expected migrated=true when TCP conn swaps for existing session")
	}

	// 4. AccountUpdateStatus broadcasts presence.update via hub to viewport subscribers!
	gw.hub.SubscribePresence(u2.UID, []string{u1.UID})
	var presMu sync.Mutex
	var gotPresence bool
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "presence.update" && evt.FromUID == u1.UID {
			presMu.Lock()
			gotPresence = true
			presMu.Unlock()
		}
	})
	if _, err := callRPC(t, gw, s1, &tg.AccountUpdateStatusRequest{Offline: false}); err != nil {
		t.Fatalf("AccountUpdateStatus failed: %v", err)
	}
	presMu.Lock()
	presOK := gotPresence
	presMu.Unlock()
	if !presOK {
		t.Fatalf("expected AccountUpdateStatus to broadcast presence.update via hub")
	}

	// 5. Official kill-switches, fdb_version=4.6.4, fdb_media_cdn_urls, DC Static:true, AutoupdateURLPrefix, help.getSupport!
	cfgObj, err := callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("help.getConfig: %v", err)
	}
	tgCfg := cfgObj.(*tg.Config)
	if tgCfg.AutoupdateURLPrefix != "https://dl.aiwl2027.com/downloads/tdesktop" {
		t.Fatalf("unexpected AutoupdateURLPrefix: %q", tgCfg.AutoupdateURLPrefix)
	}
	staticCount := 0
	for _, dc := range tgCfg.DCOptions {
		if dc.ID >= 1 && dc.ID <= 5 && dc.Static {
			staticCount++
		}
	}
	if staticCount != 5 {
		t.Fatalf("expected DC 1..5 all Static=true, got %d", staticCount)
	}

	appCfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig: %v", err)
	}
	kv := map[string]tg.JSONValueClass{}
	for _, entry := range appCfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kv[entry.Key] = entry.Value
	}
	if v, ok := kv["fdb_version"].(*tg.JSONString); !ok || v.Value != "4.6.22" {
		t.Fatalf("expected fdb_version=4.6.22, got %+v", kv["fdb_version"])
	}
	if v, ok := kv["stargifts_blocked"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected stargifts_blocked=true")
	}
	if v, ok := kv["stars_purchase_blocked"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected stars_purchase_blocked=true")
	}
	if v, ok := kv["giveaway_gifts_purchase_available"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected giveaway_gifts_purchase_available=false")
	}
	if v, ok := kv["ai_compose_enabled"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected ai_compose_enabled=false")
	}
	if v, ok := kv["passkeys_account_passkeys_max"].(*tg.JSONNumber); !ok || v.Value != 0 {
		t.Fatalf("expected passkeys_account_passkeys_max=0")
	}
	if v, ok := kv["settings_display_passkeys"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected settings_display_passkeys=false")
	}
	if arr, ok := kv["fdb_media_cdn_urls"].(*tg.JSONArray); !ok || len(arr.Value) != 2 {
		t.Fatalf("expected fdb_media_cdn_urls JSONArray len=2, got %+v", kv["fdb_media_cdn_urls"])
	}

	// help.getSupport -> SUPPORT_UNAVAILABLE!
	if _, err := callRPC(t, gw, s1, &tg.HelpGetSupportRequest{}); err == nil {
		t.Fatalf("expected help.getSupport to return SUPPORT_UNAVAILABLE error")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "SUPPORT_UNAVAILABLE" {
		t.Fatalf("expected SUPPORT_UNAVAILABLE, got %v", err)
	}

	// Verify readDBStickerBytes does not panic on missing local file and returns nil bytes cleanly when OSS not configured
	missingFile := filepath.Join(gw.cfg.MediaDir, "does_not_exist.webp")
	_ = os.Remove(missingFile)
	if data, _ := gw.readDBStickerBytes(ctx, models.StickerItem{MediaURL: "/api/v1/media/nonexistent_fid"}); len(data) != 0 {
		t.Fatalf("expected empty bytes for missing sticker when OSS not configured, got %d", len(data))
	}

	// Verify broadcastProfileUpdate tags origin=mtproto (dedup) and hydrates avatar URL
	var sawMTProtoOrigin bool
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "user.updated" && bytes.Contains(evt.Payload, []byte(`"origin":"mtproto"`)) {
			presMu.Lock()
			sawMTProtoOrigin = true
			presMu.Unlock()
		}
	})
	gw.broadcastProfileUpdate(ctx, u1)
	presMu.Lock()
	origOK := sawMTProtoOrigin
	presMu.Unlock()
	if !origOK {
		t.Fatalf("expected broadcastProfileUpdate to tag origin=mtproto for dedup")
	}
}

func TestRound13BindTempAuthKeyMismatchNonFatal(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	var permRaw, tempRaw crypto.Key
	_, _ = rand.Read(permRaw[:])
	_, _ = rand.Read(tempRaw[:])
	permKey := permRaw.WithID()
	tempKey := tempRaw.WithID()
	permID := int64(binary.LittleEndian.Uint64(permKey.ID[:]))
	tempID := int64(binary.LittleEndian.Uint64(tempKey.ID[:]))

	gw.saveAuthKeyWithMeta(ctx, permKey, 0, false, 0)
	tempEntry := gw.saveAuthKeyWithMeta(ctx, tempKey, 0, true, int(time.Now().Unix())+86400)
	sess, _ := gw.ensureLiveSession(0x1122334455667788, tempEntry, nil)

	nonce := int64(0x7766554433221100)
	expiresAt := int(time.Now().Unix()) + 86400

	// 1. Valid perm MAC + nonce + permID, but inner TempAuthKeyID != outer session AuthKeyID64 (media-temp race)
	encMismatchTemp, err := crypto.EncryptBindMessage(rand.Reader, permKey, time.Now().Unix()<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID ^ 0x1234, // mismatched temp key
		PermAuthKeyID: permID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage: %v", err)
	}
	_, err = callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encMismatchTemp,
	})
	if err == nil {
		t.Fatalf("expected error on mismatched temp_auth_key_id")
	}
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 400 || rpcErr.Message != "TEMP_AUTH_KEY_EMPTY" {
		t.Fatalf("expected non-fatal 400 TEMP_AUTH_KEY_EMPTY on temp_auth_key_id race, got %v", err)
	}
	// Ensure temp key was NOT bound!
	if cur, ok, _ := gw.lookupAuthKey(ctx, tempID); !ok || cur.PermAuthKeyID != 0 {
		t.Fatalf("expected temp key to remain unbound after mismatch, got perm=%d", cur.PermAuthKeyID)
	}

	// 2. Bad nonce inside inner must still return 400 ENCRYPTED_MESSAGE_INVALID!
	encBadNonce, err := crypto.EncryptBindMessage(rand.Reader, permKey, (time.Now().Unix()+1)<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce ^ 1,
		TempAuthKeyID: tempID,
		PermAuthKeyID: permID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage bad nonce: %v", err)
	}
	_, err = callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encBadNonce,
	})
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 400 || rpcErr.Message != "ENCRYPTED_MESSAGE_INVALID" {
		t.Fatalf("expected 400 ENCRYPTED_MESSAGE_INVALID on nonce mismatch, got %v", err)
	}

	// 3. Exact match succeeds and links temp -> perm!
	encOK, err := crypto.EncryptBindMessage(rand.Reader, permKey, (time.Now().Unix()+2)<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID,
		PermAuthKeyID: permID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage ok: %v", err)
	}
	if _, err := callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encOK,
	}); err != nil {
		t.Fatalf("expected exact bindTempAuthKey to succeed, got %v", err)
	}
	if cur, ok, _ := gw.lookupAuthKey(ctx, tempID); !ok || cur.PermAuthKeyID != permID {
		t.Fatalf("expected temp key bound to perm=%d, got %d", permID, cur.PermAuthKeyID)
	}
}

