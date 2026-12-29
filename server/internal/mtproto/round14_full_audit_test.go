package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// attachLivePushPipe binds a real encrypted in-memory pipe to a signed-in user session
// so tests can receive and decrypt real MTProto push updates from the gateway.
func attachLivePushPipe(t *testing.T, gw *Gateway, uid string, sessID int64) (*liveSession, crypto.AuthKey, *mtConn, func()) {
	t.Helper()
	var keyBytes crypto.Key
	if _, err := rand.Read(keyBytes[:]); err != nil {
		t.Fatalf("rand auth key: %v", err)
	}
	ak := keyBytes.WithID()
	entry := gw.saveAuthKeyWithMeta(context.Background(), ak, 123456789, false, 0)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen push pipe: %v", err)
	}
	srvCh := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		srvCh <- c
	}()
	clientRaw, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("dial push pipe: %v", err)
	}
	serverRaw := <-srvCh
	_ = ln.Close()
	if serverRaw == nil {
		_ = clientRaw.Close()
		t.Fatalf("accept push pipe failed")
	}

	serverMC := newMTConn(serverRaw, serverRaw, serverRaw, serverIntermediateCodec{})
	clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})

	sk := sessionKey{authKeyID: uint64(entry.KeyID64), sessionID: sessID}
	ls, _ := gw.ensureLiveSession(sessID, entry, serverMC)
	ls.setClientMeta(2040, "Pixel 9", "Android 15", "4.6.5", "android")
	gw.bindSessionUser(context.Background(), ls, uid)
	// Mark updates RPC seen so auxiliary-session filter does not skip this session.
	ls.seenUpdatesRPC.Store(true)

	cleanup := func() {
		gw.unregisterLiveSession(sk, serverMC)
		_ = serverRaw.Close()
		_ = clientRaw.Close()
	}
	return ls, ak, clientMC, cleanup
}

// readPushedTL decodes the next encrypted MTProto server push frame from clientMC.
func readPushedTL(t *testing.T, gw *Gateway, ak crypto.AuthKey, clientMC *mtConn, timeout time.Duration) *bin.Buffer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw := &bin.Buffer{}
	if err := clientMC.Recv(ctx, raw); err != nil {
		t.Fatalf("recv pushed frame: %v", err)
	}
	enc := &crypto.EncryptedMessage{}
	if err := enc.DecodeWithoutCopy(raw); err != nil {
		t.Fatalf("decode encrypted push: %v", err)
	}
	plain, err := crypto.NewClientCipher(rand.Reader).Decrypt(ak, enc)
	if err != nil {
		t.Fatalf("decrypt pushed frame: %v", err)
	}
	return &bin.Buffer{Buf: plain.Data()}
}

func callRawRPC(t *testing.T, gw *Gateway, sess *liveSession, rawBuf *bin.Buffer) (bin.Encoder, error) {
	t.Helper()
	id, err := rawBuf.PeekID()
	if err != nil {
		t.Fatalf("peek raw RPC id: %v", err)
	}
	res, err := gw.dispatchRPC(&reqCtx{
		ctx:     context.Background(),
		session: sess,
		msgID:   time.Now().UnixNano(),
		buf:     rawBuf,
	}, id)
	if err == nil && res != nil {
		out := &bin.Buffer{}
		if encErr := res.Encode(out); encErr != nil {
			t.Fatalf("response %T failed TL encode: %v", res, encErr)
		}
	}
	return res, err
}

func TestRound14AndroidLegacyNineConstructors(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 95101, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 95102, "test02", "Test123456!")
	s1.setClientMeta(4, "Pixel 9", "Android 15", "4.6.5", "android")
	s2.setClientMeta(4, "Pixel 9", "Android 15", "4.6.5", "android")

	u3 := &models.User{
		UID:      "u_r14_charlie",
		Username: "r14_charlie",
		Phone:    "13914000003",
		Nickname: "CharlieR14",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("create u3: %v", err)
	}
	s3 := newTestLiveSession(u3.UID, 95103, 9510301)
	gw.bindSessionUser(ctx, s3, u3.UID)

	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")
	_ = st.AddFriend(ctx, u1.UID, u3.UID, "")
	_ = st.AddFriend(ctx, u3.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2ID)
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	u3Hash := gw.idMap.AccessHash("user", u3ID)

	// Send one DM so messages.getMessages#0x4222fa74 has a concrete message to return.
	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerUser{UserID: u2ID, AccessHash: u2Hash},
		Message:  "legacy-dm-check",
		RandomID: 140001,
	})
	if err != nil {
		t.Fatalf("send DM: %v", err)
	}
	var dmMsgID int
	switch v := sendRes.(type) {
	case *tg.UpdateShortSentMessage:
		dmMsgID = v.ID
	case *tg.Updates:
		for _, u := range v.Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					dmMsgID = m.ID
				}
			}
		}
	}
	if dmMsgID == 0 {
		t.Fatalf("expected non-zero DM msg ID, got %T", sendRes)
	}

	// 1. updates.getDifference#0x25939651 (both without and with flags&1 pts_total_limit)
	for _, withLimit := range []bool{false, true} {
		b := &bin.Buffer{}
		b.PutID(0x25939651)
		flags := 0
		if withLimit {
			flags = 1
		}
		b.PutInt(flags)
		b.PutInt(1000) // pts
		if withLimit {
			b.PutInt(50) // pts_total_limit
		}
		b.PutInt(int(time.Now().Unix()) - 60) // date
		b.PutInt(0)                           // qts
		res, err := callRawRPC(t, gw, s2, b)
		if err != nil {
			t.Fatalf("updates.getDifference#0x25939651 (withLimit=%v) failed: %v", withLimit, err)
		}
		if _, ok := res.(tg.UpdatesDifferenceClass); !ok {
			t.Fatalf("expected UpdatesDifferenceClass, got %T", res)
		}
	}

	// 2. messages.getMessages#0x4222fa74 (Vector<int>)
	{
		b := &bin.Buffer{}
		b.PutID(0x4222fa74)
		b.PutVectorHeader(1)
		b.PutInt(dmMsgID)
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("messages.getMessages#0x4222fa74 failed: %v", err)
		}
		mm, ok := res.(*tg.MessagesMessages)
		if !ok || len(mm.Messages) != 1 {
			t.Fatalf("expected 1 message from legacy messages.getMessages, got %T", res)
		}
	}

	// 3. messages.createChat#0x34a818 (flags, Vector<InputUser>, string title, optional ttl_period)
	var createdChanID int64
	var createdChanHash int64
	{
		b := &bin.Buffer{}
		b.PutID(0x0034a818)
		b.PutInt(1) // flags&1 -> ttl_period present
		b.PutVectorHeader(1)
		if err := (&tg.InputUser{UserID: u2ID, AccessHash: u2Hash}).Encode(b); err != nil {
			t.Fatalf("encode input user: %v", err)
		}
		b.PutString("LegacyAndroidGroup")
		b.PutInt(3600) // ttl_period
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("messages.createChat#0x34a818 failed: %v", err)
		}
		inv, ok := res.(*tg.MessagesInvitedUsers)
		if !ok {
			t.Fatalf("expected *tg.MessagesInvitedUsers from messages.createChat#0x34a818, got %T", res)
		}
		upds, ok := inv.Updates.(*tg.Updates)
		if !ok || len(upds.Chats) == 0 {
			t.Fatalf("expected *tg.Updates inside MessagesInvitedUsers with created channel, got %T", inv.Updates)
		}
		ch, ok := upds.Chats[0].(*tg.Channel)
		if !ok {
			t.Fatalf("expected *tg.Channel, got %T", upds.Chats[0])
		}
		createdChanID = ch.ID
		createdChanHash = ch.AccessHash
	}

	// Send a message into the new group so channels.getMessages#0x93d7b347 can fetch it.
	grpSendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: createdChanID, AccessHash: createdChanHash},
		Message:  "legacy-channel-msg",
		RandomID: 140002,
	})
	if err != nil {
		t.Fatalf("send channel msg: %v", err)
	}
	var grpMsgID int
	for _, u := range grpSendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				grpMsgID = m.ID
			}
		}
	}
	if grpMsgID == 0 {
		t.Fatalf("expected non-zero channel msg ID")
	}

	// 4. channels.getMessages#0x93d7b347 (InputChannel, Vector<int>)
	{
		b := &bin.Buffer{}
		b.PutID(0x93d7b347)
		if err := (&tg.InputChannel{ChannelID: createdChanID, AccessHash: createdChanHash}).Encode(b); err != nil {
			t.Fatalf("encode input channel: %v", err)
		}
		b.PutVectorHeader(1)
		b.PutInt(grpMsgID)
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("channels.getMessages#0x93d7b347 failed: %v", err)
		}
		cm, ok := res.(*tg.MessagesChannelMessages)
		if !ok || len(cm.Messages) != 1 {
			t.Fatalf("expected 1 message from legacy channels.getMessages, got %T", res)
		}
	}

	// 5. channels.inviteToChannel#0x199f3a6c (InputChannel, Vector<InputUser>)
	{
		b := &bin.Buffer{}
		b.PutID(0x199f3a6c)
		if err := (&tg.InputChannel{ChannelID: createdChanID, AccessHash: createdChanHash}).Encode(b); err != nil {
			t.Fatalf("encode input channel: %v", err)
		}
		b.PutVectorHeader(1)
		if err := (&tg.InputUser{UserID: u3ID, AccessHash: u3Hash}).Encode(b); err != nil {
			t.Fatalf("encode u3: %v", err)
		}
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("channels.inviteToChannel#0x199f3a6c failed: %v", err)
		}
		if _, ok := res.(*tg.MessagesInvitedUsers); !ok {
			t.Fatalf("expected *tg.MessagesInvitedUsers from legacy channels.inviteToChannel, got %T", res)
		}
		gid := gw.idMap.ResolveGroupID(ctx, st, createdChanID)
		if !st.IsGroupMember(ctx, gid, u3.UID) {
			t.Fatalf("expected u3 added to group %s via legacy inviteToChannel", gid)
		}
	}

	// 6. messages.importChatInvite#0x6c50051c (string hash)
	{
		u4 := &models.User{
			UID:      "u_r14_dave",
			Username: "r14_dave",
			Phone:    "13914000004",
			Nickname: "DaveR14",
			Role:     models.RoleMember,
			Status:   "active",
		}
		_ = st.CreateUser(ctx, u4)
		s4 := newTestLiveSession(u4.UID, 95104, 9510401)
		gw.bindSessionUser(ctx, s4, u4.UID)

		gid := gw.idMap.ResolveGroupID(ctx, st, createdChanID)
		invObj, err := callRPC(t, gw, s1, &tg.MessagesExportChatInviteRequest{
			Peer: &tg.InputPeerChannel{ChannelID: createdChanID, AccessHash: createdChanHash},
		})
		if err != nil {
			t.Fatalf("export invite: %v", err)
		}
		link := invObj.(*tg.ChatInviteExported).Link
		parts := strings.Split(strings.TrimRight(link, "/"), "/")
		invHash := strings.TrimPrefix(parts[len(parts)-1], "+")

		b := &bin.Buffer{}
		b.PutID(0x6c50051c)
		b.PutString(invHash)
		res, err := callRawRPC(t, gw, s4, b)
		if err != nil {
			t.Fatalf("messages.importChatInvite#0x6c50051c failed: %v", err)
		}
		if _, ok := res.(*tg.MessagesChatInviteJoinResultOk); !ok {
			t.Fatalf("expected *tg.MessagesChatInviteJoinResultOk from legacy importChatInvite, got %T", res)
		}
		if !st.IsGroupMember(ctx, gid, u4.UID) {
			t.Fatalf("expected u4 joined group via legacy importChatInvite")
		}
	}

	// 7. messages.uploadMedia#0x519bc2b1 (InputPeer, InputMedia)
	{
		uploadFileID := int64(9914001)
		pngBytes := []byte{
			0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
			0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
			0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
			0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
			0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
			0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
			0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
			0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
			0x42, 0x60, 0x82,
		}
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID:   uploadFileID,
			FilePart: 0,
			Bytes:    pngBytes,
		}); err != nil {
			t.Fatalf("upload part: %v", err)
		}
		b := &bin.Buffer{}
		b.PutID(0x519bc2b1)
		if err := (&tg.InputPeerUser{UserID: u2ID, AccessHash: u2Hash}).Encode(b); err != nil {
			t.Fatalf("encode peer: %v", err)
		}
		inMedia := &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: uploadFileID, Parts: 1, Name: "legacy.png"},
		}
		if err := inMedia.Encode(b); err != nil {
			t.Fatalf("encode media: %v", err)
		}
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("messages.uploadMedia#0x519bc2b1 failed: %v", err)
		}
		if _, ok := res.(tg.MessageMediaClass); !ok {
			t.Fatalf("expected MessageMediaClass from legacy uploadMedia, got %T", res)
		}
	}

	// 8. langpack.getLangPack#0x9ab5c58e (string lang_code)
	{
		b := &bin.Buffer{}
		b.PutID(0x9ab5c58e)
		b.PutString("zh-hans")
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("langpack.getLangPack#0x9ab5c58e failed: %v", err)
		}
		diff, ok := res.(*tg.LangPackDifference)
		if !ok {
			t.Fatalf("expected *tg.LangPackDifference, got %T", res)
		}
		if diff.LangCode != "zh-hans" {
			t.Fatalf("expected lang_code zh-hans, got %q", diff.LangCode)
		}
	}

	// 9. langpack.getStrings#0x2e1ee318 (string lang_code, Vector<string> keys)
	{
		b := &bin.Buffer{}
		b.PutID(0x2e1ee318)
		b.PutString("zh-hans")
		b.PutVectorHeader(2)
		b.PutString("AppName")
		b.PutString("Online")
		res, err := callRawRPC(t, gw, s1, b)
		if err != nil {
			t.Fatalf("langpack.getStrings#0x2e1ee318 failed: %v", err)
		}
		if _, ok := res.(*tg.LangPackStringClassVector); !ok {
			t.Fatalf("expected *tg.LangPackStringClassVector, got %T", res)
		}
	}
}

func TestRound14PTSZeroHoleAndRestartStability(t *testing.T) {
	gw, st, apiSrv, rsaKey, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 95201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 95202, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Hash := gw.idMap.AccessHash("user", u1ID)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2ID)

	// Send 3 DM messages u1 -> u2
	var dmIDs []int
	for i := 1; i <= 3; i++ {
		res, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerUser{UserID: u2ID, AccessHash: u2Hash},
			Message:  fmt.Sprintf("pts-dm-%d", i),
			RandomID: int64(142000 + i),
		})
		if err != nil {
			t.Fatalf("send DM %d: %v", i, err)
		}
		if sent, ok := res.(*tg.UpdateShortSentMessage); ok {
			dmIDs = append(dmIDs, sent.ID)
		} else if upds, ok := res.(*tg.Updates); ok {
			for _, u := range upds.Updates {
				if nm, ok := u.(*tg.UpdateNewMessage); ok {
					dmIDs = append(dmIDs, nm.Message.(*tg.Message).ID)
				}
			}
		}
	}

	// Wait for the 3 async DM onHubEvent deliveries to u2 to finish settling under -race.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gw.currentUserPts(u2.UID) >= int(defaultInitialPts)+len(dmIDs) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Duplicate MessagesReadHistory (!advanced) MUST NOT advance u2's userPts!
	if _, err := callRPC(t, gw, s2, &tg.MessagesReadHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: u1ID, AccessHash: u1Hash},
		MaxID: dmIDs[2],
	}); err != nil {
		t.Fatalf("first read history: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	ptsAfterFirstRead := gw.currentUserPts(u2.UID)
	resDup, err := callRPC(t, gw, s2, &tg.MessagesReadHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: u1ID, AccessHash: u1Hash},
		MaxID: dmIDs[2],
	})
	if err != nil {
		t.Fatalf("duplicate read history: %v", err)
	}
	if aff, ok := resDup.(*tg.MessagesAffectedMessages); ok && aff.PtsCount != 0 {
		t.Fatalf("expected PtsCount=0 on duplicate read, got %d", aff.PtsCount)
	}
	time.Sleep(50 * time.Millisecond)
	if got := gw.currentUserPts(u2.UID); got != ptsAfterFirstRead {
		t.Fatalf("P0 PTS POISON: duplicate MessagesReadHistory incremented userPts from %d to %d", ptsAfterFirstRead, got)
	}

	// 2. Cold restart PTS stability: advance global MaxMTProtoMsgID far ahead of persistedU2Pts,
	//    create a fresh Gateway over the exact same store -> seedScopePts MUST return persisted PTS, NOT MaxMTProtoMsgID!
	persistedU2Pts := gw.currentUserPts(u2.UID)
	if persistedU2Pts <= 1000 {
		t.Fatalf("expected persisted u2 pts > 1000, got %d", persistedU2Pts)
	}
	for i := 0; i < 1500; i++ {
		_, _ = st.GetOrCreateMTProtoMsgID(ctx, fmt.Sprintf("msg_huge_id_jump_%d", i))
	}
	maxID, _ := st.MaxMTProtoMsgID(ctx)
	if maxID <= persistedU2Pts+100 {
		t.Fatalf("expected MaxMTProtoMsgID (%d) far above persistedU2Pts (%d)", maxID, persistedU2Pts)
	}

	gw2, err := NewGateway(gw.cfg, st, wshub.NewHub(nil), apiSrv, &Options{
		RSAKey:     rsaKey,
		DCID:       2,
		PublicHost: "127.0.0.1",
		PublicPort: 443,
	})
	if err != nil {
		t.Fatalf("restarted NewGateway: %v", err)
	}
	if got := gw2.currentUserPts(u2.UID); got != persistedU2Pts {
		t.Fatalf("P0 COLD RESTART PTS JUMP: expected persisted %d, got %d (MaxMTProtoMsgID=%d)", persistedU2Pts, got, maxID)
	}
	if fresh := gw2.currentUserPts("u_brand_new_scope_r14"); int64(fresh) != defaultInitialPts {
		t.Fatalf("expected brand-new scope pts=%d, got %d", defaultInitialPts, fresh)
	}

	// 3. Batch anti-recall with KeepWithNotice assigns sequential pts_i (PtsCount=1 per msg) with ZERO PTS holes!
	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	_ = st.UpdateSettings(ctx, sys)

	ptsBeforeBatch := gw.currentUserPts(u1.UID)
	delRes, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{
		Revoke: true,
		ID:     dmIDs, // 3 messages at once
	})
	if err != nil {
		t.Fatalf("batch anti-recall delete: %v", err)
	}
	aff := delRes.(*tg.MessagesAffectedMessages)
	if aff.PtsCount != len(dmIDs) {
		t.Fatalf("expected batch anti-recall PtsCount=%d, got %d", len(dmIDs), aff.PtsCount)
	}
	logs, err := st.ListMTProtoPtsLog(ctx, userPtsScope(u1.UID), int64(ptsBeforeBatch), 20)
	if err != nil {
		t.Fatalf("ListMTProtoPtsLog: %v", err)
	}
	if len(logs) != len(dmIDs) {
		t.Fatalf("expected %d sequential edit_message PTS log rows, got %d (%+v)", len(dmIDs), len(logs), logs)
	}
	for i, row := range logs {
		wantPts := int64(ptsBeforeBatch + i + 1)
		if row.Pts != wantPts || row.PtsCount != 1 || row.Kind != "edit_message" {
			t.Fatalf("PTS hole or wrong row at index %d: got pts=%d count=%d kind=%s want pts=%d count=1 kind=edit_message",
				i, row.Pts, row.PtsCount, row.Kind, wantPts)
		}
	}

	// 4. MessagesUnpinAllMessages with 0 pinned messages MUST return PtsCount=0 and NOT advance PTS!
	ptsBeforeUnpin := gw.currentUserPts(u1.UID)
	unpinRes, err := callRPC(t, gw, s1, &tg.MessagesUnpinAllMessagesRequest{
		Peer: &tg.InputPeerUser{UserID: u2ID, AccessHash: u2Hash},
	})
	if err != nil {
		t.Fatalf("MessagesUnpinAllMessages (0 pinned): %v", err)
	}
	unpinAff := unpinRes.(*tg.MessagesAffectedHistory)
	if unpinAff.PtsCount != 0 || gw.currentUserPts(u1.UID) != ptsBeforeUnpin {
		t.Fatalf("expected 0-pin UnpinAllMessages PtsCount=0 and unchanged pts=%d, got count=%d pts=%d",
			ptsBeforeUnpin, unpinAff.PtsCount, gw.currentUserPts(u1.UID))
	}

	// 5. AccountUpdateStatus pushes UpdateShort{Update: *tg.UpdateUserStatus} directly to online friend!
	_, friendAK, friendPipe, friendCleanup := attachLivePushPipe(t, gw, u2.UID, 95299)
	defer friendCleanup()

	if _, err := callRPC(t, gw, s1, &tg.AccountUpdateStatusRequest{Offline: false}); err != nil {
		t.Fatalf("AccountUpdateStatus online: %v", err)
	}
	var gotStatus *tg.UpdateUserStatus
	for i := 0; i < 6; i++ {
		pushBuf := readPushedTL(t, gw, friendAK, friendPipe, 2*time.Second)
		id, _ := pushBuf.PeekID()
		if id == tg.UpdateShortTypeID {
			var shortUpd tg.UpdateShort
			if err := shortUpd.Decode(pushBuf); err == nil {
				if us, ok := shortUpd.Update.(*tg.UpdateUserStatus); ok && us.UserID == u1ID {
					gotStatus = us
					break
				}
			}
		}
	}
	if gotStatus == nil {
		t.Fatalf("expected UpdateShort{UpdateUserStatus} for u1 (%d)", u1ID)
	}
	if _, ok := gotStatus.Status.(*tg.UserStatusOnline); !ok {
		t.Fatalf("expected UserStatusOnline, got %T", gotStatus.Status)
	}
}

func TestRound14GroupCreateDedupLayer236AndLeaveSuccession(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, owner := signInTestSession(t, gw, 95301, "test01", "Test123456!")
	sAdmin, adminMember := signInTestSession(t, gw, 95302, "test02", "Test123456!")

	regMember := &models.User{
		UID:      "u_r14_reg_member",
		Username: "r14_member",
		Phone:    "13914003003",
		Nickname: "RegularMember",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, regMember); err != nil {
		t.Fatalf("create regMember: %v", err)
	}
	sMember := newTestLiveSession(regMember.UID, 95303, 9530301)
	gw.bindSessionUser(ctx, sMember, regMember.UID)

	_ = st.AddFriend(ctx, owner.UID, adminMember.UID, "")
	_ = st.AddFriend(ctx, adminMember.UID, owner.UID, "")
	_ = st.AddFriend(ctx, owner.UID, regMember.UID, "")
	_ = st.AddFriend(ctx, regMember.UID, owner.UID, "")

	// Attach live push pipe for regMember so we verify real-time push on group creation!
	_, memberAK, memberPipe, memberPipeCleanup := attachLivePushPipe(t, gw, regMember.UID, 95388)
	defer memberPipeCleanup()

	adminID := gw.idMap.UserID(ctx, st, adminMember.UID)
	regID := gw.idMap.UserID(ctx, st, regMember.UID)

	// 1. Rapid 3x identical MessagesCreateChat within 10s -> MUST dedup to 1 single group!
	createReq := &tg.MessagesCreateChatRequest{
		Title: "Round14 Dedup Family",
		Users: []tg.InputUserClass{
			&tg.InputUser{UserID: adminID, AccessHash: gw.idMap.AccessHash("user", adminID)},
			&tg.InputUser{UserID: regID, AccessHash: gw.idMap.AccessHash("user", regID)},
		},
	}
	var firstChan *tg.Channel
	var firstSvcMsgID int
	for attempt := 0; attempt < 3; attempt++ {
		res, err := callRPC(t, gw, sOwner, createReq)
		if err != nil {
			t.Fatalf("MessagesCreateChat attempt %d failed: %v", attempt, err)
		}
		inv, ok := res.(*tg.MessagesInvitedUsers)
		if !ok {
			t.Fatalf("attempt %d: expected *tg.MessagesInvitedUsers, got %T", attempt, res)
		}
		upds := inv.Updates.(*tg.Updates)
		ch := upds.Chats[0].(*tg.Channel)
		var svcMsg *tg.MessageService
		for _, u := range upds.Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if ms, ok := nm.Message.(*tg.MessageService); ok {
					svcMsg = ms
				}
			}
		}
		if svcMsg == nil {
			t.Fatalf("attempt %d: expected UpdateNewChannelMessage(MessageService) in create response", attempt)
		}
		if act, ok := svcMsg.Action.(*tg.MessageActionChannelCreate); !ok || act.Title != "Round14 Dedup Family" {
			t.Fatalf("attempt %d: expected MessageActionChannelCreate, got %T", attempt, svcMsg.Action)
		}
		if attempt == 0 {
			firstChan = ch
			firstSvcMsgID = svcMsg.ID
		} else {
			if ch.ID != firstChan.ID || svcMsg.ID != firstSvcMsgID {
				t.Fatalf("P0 DEDUP FAILED on attempt %d: got chan=%d msg=%d want chan=%d msg=%d",
					attempt, ch.ID, svcMsg.ID, firstChan.ID, firstSvcMsgID)
			}
		}
	}

	// Verify real-time push arrived at regMember's live MTProto session with open DefaultBannedRights!
	pushedBuf := readPushedTL(t, gw, memberAK, memberPipe, 2*time.Second)
	var pushedUpds tg.Updates
	if err := pushedUpds.Decode(pushedBuf); err != nil {
		t.Fatalf("decode member create push: %v", err)
	}
	if len(pushedUpds.Chats) == 0 {
		t.Fatalf("expected created channel in member push updates")
	}
	pushedCh := pushedUpds.Chats[0].(*tg.Channel)
	defBR, hasDefBR := pushedCh.GetDefaultBannedRights()
	if !hasDefBR {
		t.Fatalf("P0 LAYER236: invited member MUST receive non-nil DefaultBannedRights on non-broadcast group!")
	}
	if defBR.SendMessages || defBR.SendPlain {
		t.Fatalf("expected open group DefaultBannedRights (SendMessages=false, SendPlain=false), got %+v", defBR)
	}

	// 2. Invited ordinary member can immediately send messages to the group!
	inPeerGrp := &tg.InputPeerChannel{ChannelID: firstChan.ID, AccessHash: firstChan.AccessHash}
	if _, err := callRPC(t, gw, sMember, &tg.MessagesSendMessageRequest{
		Peer:     inPeerGrp,
		Message:  "hello everyone from member!",
		RandomID: 143001,
	}); err != nil {
		t.Fatalf("expected invited ordinary member to send message immediately, got: %v", err)
	}

	// 3. MessagesEditChatDefaultBannedRights with Layer 236 SendPlain=true expands ALL granular send bits & broadcasts!
	if _, err := callRPC(t, gw, sOwner, &tg.MessagesEditChatDefaultBannedRightsRequest{
		Peer:         inPeerGrp,
		BannedRights: tg.ChatBannedRights{SendPlain: true},
	}); err != nil {
		t.Fatalf("MessagesEditChatDefaultBannedRights mute: %v", err)
	}
	gid := gw.idMap.ResolveGroupID(ctx, st, firstChan.ID)
	grpReload, _ := st.GetGroup(ctx, gid)
	if !grpReload.IsMutedAll {
		t.Fatalf("expected group IsMutedAll=true when SendPlain=true sent")
	}
	mappedMuted := gw.mapChannel(ctx, grpReload, regMember.UID)
	mutedBR, ok := mappedMuted.GetDefaultBannedRights()
	if !ok {
		t.Fatalf("expected non-nil DefaultBannedRights on muted group")
	}
	if !mutedBR.SendMessages || !mutedBR.SendPlain || !mutedBR.SendMedia || !mutedBR.SendPhotos ||
		!mutedBR.SendVideos || !mutedBR.SendRoundvideos || !mutedBR.SendAudios || !mutedBR.SendVoices ||
		!mutedBR.SendDocs || !mutedBR.SendStickers || !mutedBR.SendGifs || !mutedBR.SendPolls {
		t.Fatalf("P0 LAYER236: muted group missing granular send ban bits: %+v", mutedBR)
	}
	// Verify member received broadcast UpdateChatDefaultBannedRights!
	foundMuteBroadcast := false
	for i := 0; i < 6 && !foundMuteBroadcast; i++ {
		mutePushBuf := readPushedTL(t, gw, memberAK, memberPipe, 2*time.Second)
		var mutePush tg.Updates
		if err := mutePush.Decode(mutePushBuf); err == nil {
			for _, u := range mutePush.Updates {
				if _, ok := u.(*tg.UpdateChatDefaultBannedRights); ok {
					foundMuteBroadcast = true
					break
				}
			}
		}
	}
	if !foundMuteBroadcast {
		t.Fatalf("expected UpdateChatDefaultBannedRights broadcast to online member")
	}

	// 4. Empty group CreatedAt fallback in buildDialogsResponse (no messages -> non-zero date, no pagination loop)
	emptyGrp := &models.Group{
		GroupID:   "g_r14_empty_date_check",
		Name:      "Empty Date Fallback Group",
		OwnerUID:  owner.UID,
		CreatedAt: time.Now().Add(-5 * time.Minute),
	}
	_ = st.CreateGroup(ctx, emptyGrp)
	_ = st.AddGroupMembers(ctx, emptyGrp.GroupID, []string{owner.UID})
	dlgsRes, err := callRPC(t, gw, sOwner, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      50,
	})
	if err != nil {
		t.Fatalf("MessagesGetDialogs: %v", err)
	}
	emptyChanID := gw.idMap.GroupID(ctx, st, emptyGrp.GroupID)
	foundEmptyDlg := false
	for _, d := range dlgsRes.(*tg.MessagesDialogs).Dialogs {
		if dg, ok := d.(*tg.Dialog); ok {
			if pc, ok := dg.Peer.(*tg.PeerChannel); ok && pc.ChannelID == emptyChanID {
				foundEmptyDlg = true
			}
		}
	}
	if !foundEmptyDlg {
		t.Fatalf("expected empty group present in dialogs list")
	}

	// 5. Promote adminMember to admin -> Owner calls ChannelsLeaveChannel -> ownership transfers to adminMember & response has Left=true!
	_ = st.SetGroupAdmin(ctx, gid, adminMember.UID, owner.UID, "admin", nil, "")
	leaveRes, err := callRPC(t, gw, sOwner, &tg.ChannelsLeaveChannelRequest{
		Channel: &tg.InputChannel{ChannelID: firstChan.ID, AccessHash: firstChan.AccessHash},
	})
	if err != nil {
		t.Fatalf("owner ChannelsLeaveChannel: %v", err)
	}
	leaveUpds := leaveRes.(*tg.Updates)
	if len(leaveUpds.Chats) == 0 || !leaveUpds.Chats[0].(*tg.Channel).Left {
		t.Fatalf("expected Left=true channel in ChannelsLeaveChannel response Chats")
	}
	grpAfterLeave, err := st.GetGroup(ctx, gid)
	if err != nil || grpAfterLeave == nil {
		t.Fatalf("expected group to survive with successor owner, err=%v", err)
	}
	// Round 30 (SRV-P1-6): Official 7-day grace period preserves OwnerUID reference while setting PendingCreatorUID.
	if grpAfterLeave.PendingCreatorUID != adminMember.UID || grpAfterLeave.PendingCreatorAt == nil {
		t.Fatalf("SRV-P1-6: expected PendingCreatorUID=%s with PendingCreatorAt set, got pending=%q at=%v", adminMember.UID, grpAfterLeave.PendingCreatorUID, grpAfterLeave.PendingCreatorAt)
	}
	if grpAfterLeave.IsActiveOwner(owner.UID) {
		t.Fatalf("SRV-P1-6: expected departed owner IsActiveOwner=false during 7-day grace period")
	}
	ownerCh := gw.mapChannel(ctx, grpAfterLeave, owner.UID)
	if !ownerCh.Left || ownerCh.Creator {
		t.Fatalf("expected former owner mapChannel to report Left=true, Creator=false, got left=%v creator=%v", ownerCh.Left, ownerCh.Creator)
	}
	// Verify day-7 settlement transfers ownership cleanly from departing owner to pending admin (no self-transfer).
	oldPending := time.Now().Add(-8 * 24 * time.Hour)
	if err := st.SetGroupPendingCreator(ctx, gid, adminMember.UID, &oldPending); err != nil {
		t.Fatalf("SetGroupPendingCreator backdate: %v", err)
	}
	if n := gw.apiSrv.SettlePendingGroupCreators(ctx, time.Now().UTC()); n != 1 {
		t.Fatalf("expected 1 settled group after 7-day grace, got %d", n)
	}
	grpSettled, _ := st.GetGroup(ctx, gid)
	if grpSettled == nil || grpSettled.OwnerUID != adminMember.UID || grpSettled.PendingCreatorUID != "" {
		t.Fatalf("expected settled group OwnerUID=%s and cleared PendingCreatorUID, got %+v", adminMember.UID, grpSettled)
	}
	if logs, lErr := st.ListChannelAdminLogs(ctx, gid, "", 0, 0, 10); lErr == nil {
		foundTransfer := false
		for _, lg := range logs {
			if lg.Action == "change_creator" && lg.PrevValue == owner.UID && lg.NewValue == adminMember.UID {
				foundTransfer = true
				break
			}
		}
		if !foundTransfer {
			t.Fatalf("expected change_creator admin log %s -> %s (no self-transfer), got %+v", owner.UID, adminMember.UID, logs)
		}
	}

	// 6. Sole-member owner leaves emptyGrp -> group MUST be auto-dissolved (zero orphan groups)!
	emptyInChan := &tg.InputChannel{ChannelID: emptyChanID, AccessHash: gw.idMap.AccessHash("channel", emptyChanID)}
	if _, err := callRPC(t, gw, sOwner, &tg.ChannelsLeaveChannelRequest{Channel: emptyInChan}); err != nil {
		t.Fatalf("sole-member owner ChannelsLeaveChannel: %v", err)
	}
	if _, err := st.GetGroup(ctx, emptyGrp.GroupID); err == nil {
		t.Fatalf("P0 ORPHAN GUARD: expected sole-member group %s dissolved/deleted upon owner leave", emptyGrp.GroupID)
	}
	_ = sAdmin
}

func TestRound14PrivacyPhoneLookupQRAndMediaErrors(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// 1. Default AllowStrangerDM MUST be true -> non-friends can DM out-of-the-box!
	sys, _ := st.GetSettings(ctx)
	if !sys.Features.AllowStrangerDM {
		t.Fatalf("expected default AllowStrangerDM=true")
	}
	sAdmin, _ := signInTestSession(t, gw, 95400, "admin", "Admin123456!")
	s1, u1 := signInTestSession(t, gw, 95401, "test01", "Test123456!")

	stranger := &models.User{
		UID:      "u_r14_stranger",
		Username: "r14_stranger_hidden",
		Phone:    "13814998877",
		Nickname: "HiddenPhoneUser",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, stranger); err != nil {
		t.Fatalf("create stranger: %v", err)
	}
	strangerID := gw.idMap.UserID(ctx, st, stranger.UID)
	strangerHash := gw.idMap.AccessHash("user", strangerID)

	// Verify stranger DM succeeds by default
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerUser{UserID: strangerID, AccessHash: strangerHash},
		Message:  "hello stranger default allowed",
		RandomID: 144001,
	}); err != nil {
		t.Fatalf("expected default AllowStrangerDM=true to permit DM, got: %v", err)
	}

	// 2. Hidden phone privacy blocks non-admin ContactsSearch phone reverse lookup, while admin still sees user!
	_ = st.SetUserPrivacyRule(ctx, stranger.UID, "phoneNumber", models.PrivacyRule{Visibility: "nobody"})
	_ = st.SetUserPrivacyRule(ctx, stranger.UID, "addedByPhone", models.PrivacyRule{Visibility: "nobody"})
	gw.InvalidatePrivacyCache(stranger.UID)

	searchMemberRes, err := callRPC(t, gw, s1, &tg.ContactsSearchRequest{Q: "13814998877", Limit: 20})
	if err != nil {
		t.Fatalf("member ContactsSearch: %v", err)
	}
	for _, u := range searchMemberRes.(*tg.ContactsFound).Users {
		if tu, ok := u.(*tg.User); ok && tu.ID == strangerID {
			t.Fatalf("P1 PRIVACY LEAK: non-admin reverse-discovered hidden phone user via ContactsSearch!")
		}
	}

	searchAdminRes, err := callRPC(t, gw, sAdmin, &tg.ContactsSearchRequest{Q: "13814998877", Limit: 20})
	if err != nil {
		t.Fatalf("admin ContactsSearch: %v", err)
	}
	adminFound := false
	for _, u := range searchAdminRes.(*tg.ContactsFound).Users {
		if tu, ok := u.(*tg.User); ok && tu.ID == strangerID && strings.HasSuffix(tu.Phone, "13814998877") {
			adminFound = true
		}
	}
	if !adminFound {
		t.Fatalf("expected admin to still discover hidden-phone user and view phone")
	}

	// 3. verifyContactToken strips https://aiwl2027.com/contact/ and http://aiwl2027.com/contact/
	tok := gw.signContactToken(u1.UID, time.Now().Add(time.Hour).Unix())
	for _, prefix := range []string{"https://aiwl2027.com/contact/", "http://aiwl2027.com/contact/"} {
		if gotUID, ok := gw.verifyContactToken(prefix + tok); !ok || gotUID != u1.UID {
			t.Fatalf("expected verifyContactToken to strip %q and return %s, got ok=%v uid=%q", prefix, u1.UID, ok, gotUID)
		}
	}

	// 4. Structured FILE_PART_1_MISSING error propagated through MessagesSendMedia!
	missingPartFileID := int64(9914401)
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   missingPartFileID,
		FilePart: 0,
		Bytes:    bytes.Repeat([]byte("A"), 512),
	}); err != nil {
		t.Fatalf("save part 0: %v", err)
	}
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerUser{UserID: strangerID, AccessHash: strangerHash},
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: missingPartFileID, Parts: 2, Name: "broken.bin"},
			MimeType: "application/octet-stream",
		},
		RandomID: 144002,
	})
	var tgErr *tgerr.Error
	if !errors.As(err, &tgErr) || tgErr.Code != 400 || tgErr.Message != "FILE_PART_1_MISSING" || tgErr.Type != "FILE_PART_MISSING" || tgErr.Argument != 1 {
		t.Fatalf("expected structured tgerr FILE_PART_1_MISSING (code=400, arg=1), got %v", err)
	}

	// 5. P2-1 Per-user concurrent upload file cap (<= 32 files; 33rd returns FLOOD_WAIT_5)
	sUpload, _ := signInTestSession(t, gw, 95405, "test02", "Test123456!")
	for i := 0; i < maxConcurrentUploadsPerUser; i++ {
		if _, err := callRPC(t, gw, sUpload, &tg.UploadSaveFilePartRequest{
			FileID:   int64(9915000 + i),
			FilePart: 0,
			Bytes:    []byte("part0"),
		}); err != nil {
			t.Fatalf("expected upload slot %d allowed, got %v", i, err)
		}
	}
	_, capErr := callRPC(t, gw, sUpload, &tg.UploadSaveFilePartRequest{
		FileID:   9915999,
		FilePart: 0,
		Bytes:    []byte("overflow"),
	})
	var capTGErr *tgerr.Error
	if !errors.As(capErr, &capTGErr) || capTGErr.Code != 420 {
		t.Fatalf("expected 420 FLOOD_WAIT on 33rd concurrent upload file, got %v", capErr)
	}

	_ = binary.LittleEndian
	_ = json.Marshal
	_ = store.NewMemoryStore
}
