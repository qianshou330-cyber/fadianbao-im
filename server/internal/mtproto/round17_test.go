package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestRound17ScreenshotNotificationAdminBypassAndMemberNotify(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 97101, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 97102, "test02", "Test123456!")
	sAdmin, adminU := signInTestSession(t, gw, 97103, "admin", "Admin123456!")

	// Wire a live MTProto pipe for u2 so we can verify real-time pushed UpdateNewMessage(MessageService)!
	_, s2Key, s2ClientConn, s2Close := attachLivePushPipe(t, gw, u2.UID, 97112)
	defer s2Close()

	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	adminTGID := gw.idMap.UserID(ctx, st, adminU.UID)
	adminPeer := &tg.InputPeerUser{UserID: adminTGID, AccessHash: gw.idMap.AccessHash("user", adminTGID)}

	// 1. Verify AppConfig exposes fdb_enable_screenshot_notify=true & fdb_version=4.6.8, and langpack wording is updated.
	appCfgRes, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig failed: %v", err)
	}
	kv := map[string]tg.JSONValueClass{}
	for _, entry := range appCfgRes.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kv[entry.Key] = entry.Value
	}
	if v, ok := kv["fdb_enable_screenshot_notify"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected fdb_enable_screenshot_notify=true, got %#v", kv["fdb_enable_screenshot_notify"])
	}
	if v, ok := kv["fdb_version"].(*tg.JSONString); !ok || v.Value != "4.6.16" {
		t.Fatalf("expected fdb_version=4.6.15, got %#v", kv["fdb_version"])
	}
	lpRes, err := callRPC(t, gw, s1, &tg.LangpackGetStringsRequest{
		LangPack: "tdesktop",
		LangCode: "zh-hans",
		Keys:     []string{"lng_action_took_screenshot", "lng_action_you_took_screenshot"},
	})
	if err != nil {
		t.Fatalf("langpack.getStrings failed: %v", err)
	}
	lpMap := map[string]string{}
	for _, item := range lpRes.(*tg.LangPackStringClassVector).Elems {
		if sv, ok := item.(*tg.LangPackString); ok {
			lpMap[sv.Key] = sv.Value
		}
	}
	if lpMap["lng_action_took_screenshot"] != "{from} 截取了屏幕截图" || lpMap["lng_action_you_took_screenshot"] != "您截取了屏幕截图" {
		t.Fatalf("unexpected screenshot langpack strings: %#v", lpMap)
	}

	// 2. Seed an existing chat message & a draft for u1 -> u2 (screenshot notification MUST NOT clear draft!).
	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     u2Peer,
		Message:  "secret plan",
		RandomID: 970001,
	})
	if err != nil {
		t.Fatalf("seed message failed: %v", err)
	}
	var seedTGMsgID int
	for _, u := range sendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			seedTGMsgID = nm.Message.GetID()
		}
	}
	// Drain seed message push from s2ClientConn
	_, _ = readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 300*time.Millisecond)

	if _, err := callRPC(t, gw, s1, &tg.MessagesSaveDraftRequest{
		Peer:    u2Peer,
		Message: "still typing draft",
	}); err != nil {
		t.Fatalf("save draft failed: %v", err)
	}

	// 3. Normal member u1 sends Layer 236 messages.sendScreenshotNotification#a1405817 to u2!
	snRes, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer:     u2Peer,
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: seedTGMsgID},
		RandomID: 970010,
	})
	if err != nil {
		t.Fatalf("sendScreenshotNotification failed: %v", err)
	}
	snUpd, ok := snRes.(*tg.Updates)
	if !ok {
		t.Fatalf("expected *tg.Updates, got %T", snRes)
	}
	var svcMsg *tg.MessageService
	for _, u := range snUpd.Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			svcMsg, _ = nm.Message.(*tg.MessageService)
		}
	}
	if svcMsg == nil {
		t.Fatalf("expected *tg.MessageService in sender Updates, got %#v", snUpd.Updates)
	}
	if _, ok := svcMsg.Action.(*tg.MessageActionScreenshotTaken); !ok {
		t.Fatalf("expected MessageActionScreenshotTaken, got %T", svcMsg.Action)
	}
	if rh, ok := svcMsg.ReplyTo.(*tg.MessageReplyHeader); !ok || rh.ReplyToMsgID != seedTGMsgID {
		t.Fatalf("expected ReplyToMsgID=%d on screenshot service message, got %#v", seedTGMsgID, svcMsg.ReplyTo)
	}
	// Verify both u1 and u2 are populated in Users
	userIDsInResp := map[int64]bool{}
	for _, uc := range snUpd.Users {
		if tu, ok := uc.(*tg.User); ok {
			userIDsInResp[tu.ID] = true
		}
	}
	if !userIDsInResp[u1TGID] || !userIDsInResp[u2TGID] {
		t.Fatalf("expected both sender %d and peer %d in Users, got %#v", u1TGID, u2TGID, userIDsInResp)
	}

	// Verify peer u2 received live pushed UpdateNewMessage(MessageService{MessageActionScreenshotTaken})!
	peerPush, gotPush := readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 1500*time.Millisecond)
	if !gotPush {
		t.Fatalf("expected peer u2 to receive real-time screenshot push")
	}
	var peerSvc *tg.MessageService
	if pu, ok := peerPush.(*tg.Updates); ok {
		for _, u := range pu.Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				peerSvc, _ = nm.Message.(*tg.MessageService)
			}
		}
	}
	if peerSvc == nil {
		t.Fatalf("expected *tg.MessageService pushed to peer u2, got %#v", peerPush)
	}
	if _, ok := peerSvc.Action.(*tg.MessageActionScreenshotTaken); !ok {
		t.Fatalf("expected peer push action MessageActionScreenshotTaken, got %T", peerSvc.Action)
	}

	// Verify u1's cloud draft was NOT cleared!
	drafts, _ := st.ListDrafts(ctx, u1.UID)
	foundDraft := false
	for _, d := range drafts {
		if d.ChannelID == u2.UID && d.Text == "still typing draft" {
			foundDraft = true
		}
	}
	if !foundDraft {
		t.Fatalf("R17-D2 regression: sendScreenshotNotification cleared sender draft! drafts=%+v", drafts)
	}

	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	countScreenshotMsgs := func(chKey string) int {
		msgs, _ := st.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 100)
		c := 0
		for i := range msgs {
			if models.IsScreenshotTakenServiceMessage(&msgs[i]) {
				c++
			}
		}
		return c
	}
	if cnt := countScreenshotMsgs(dmKey); cnt != 1 {
		t.Fatalf("expected 1 persisted screenshot_taken message, got %d", cnt)
	}

	// 4. Idempotency (same random_id) & 3-second debounce (different random_id within 3s)!
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: seedTGMsgID}, RandomID: 970010,
	}); err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	debRes, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: seedTGMsgID}, RandomID: 970011,
	})
	if err != nil {
		t.Fatalf("debounced call should silently succeed, got %v", err)
	}
	if len(debRes.(*tg.Updates).Updates) != 0 {
		t.Fatalf("expected empty Updates during 3s debounce window, got %#v", debRes)
	}
	if cnt := countScreenshotMsgs(dmKey); cnt != 1 {
		t.Fatalf("expected still 1 screenshot_taken after idempotent+debounced calls, got %d", cnt)
	}

	// 5. Legacy Android constructor 0xc97df020 works identically after debounce expires!
	gw.screenshotDebounceMu.Lock()
	delete(gw.screenshotDebounce, u1.UID+"|"+dmKey)
	gw.screenshotDebounceMu.Unlock()

	var legacyBuf bin.Buffer
	legacyBuf.PutID(0xc97df020)
	_ = u2Peer.Encode(&legacyBuf)
	legacyBuf.PutInt(seedTGMsgID)
	legacyBuf.PutLong(970012)
	legacyRes, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: s1, buf: &legacyBuf}, 0xc97df020)
	if err != nil {
		t.Fatalf("legacy 0xc97df020 failed: %v", err)
	}
	if len(legacyRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected non-empty Updates from legacy 0xc97df020")
	}
	_, _ = readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 500*time.Millisecond)
	if cnt := countScreenshotMsgs(dmKey); cnt != 2 {
		t.Fatalf("expected 2 screenshot_taken messages after legacy call, got %d", cnt)
	}

	// 6. Muted member STILL triggers screenshot notification (must NOT call checkCanSend)!
	muteUntil := time.Now().Add(time.Hour)
	_, _ = st.BatchSetUserMute(ctx, []string{u1.UID}, &muteUntil, "test mute")
	gw.screenshotDebounceMu.Lock()
	delete(gw.screenshotDebounce, u1.UID+"|"+dmKey)
	gw.screenshotDebounceMu.Unlock()
	mutedRes, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970013,
	})
	if err != nil || len(mutedRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected muted user screenshot notification to still fire, got res=%#v err=%v", mutedRes, err)
	}
	_, _ = readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 500*time.Millisecond)
	_, _ = st.BatchSetUserMute(ctx, []string{u1.UID}, nil, "")

	// 7. Reject Group, Saved Messages, System User (777000), and Blocked peer!
	grp := &models.Group{GroupID: "g_r17_sn", Name: "SNGroup", OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)},
		ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970014,
	}); err == nil {
		t.Fatalf("expected group peer screenshot notification to be rejected")
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: &tg.InputPeerSelf{}, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970015,
	}); err == nil {
		t.Fatalf("expected Saved Messages screenshot notification to be rejected")
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: &tg.InputPeerUser{UserID: models.SystemServiceTGID, AccessHash: gw.idMap.AccessHash("user", models.SystemServiceTGID)},
		ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970016,
	}); err == nil {
		t.Fatalf("expected system user 777000 screenshot notification to be rejected")
	}
	_ = st.BlockUser(ctx, u2.UID, u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970017,
	}); err == nil {
		t.Fatalf("expected blocked peer screenshot notification to be rejected")
	}
	_ = st.UnblockUser(ctx, u2.UID, u1.UID)

	// 8. Admin double-insurance silent exemption: admin -> u2 MUST produce 0 DB writes, 0 PTS increase, 0 peer push!
	adminDMKey := auditChannelKey(adminU.UID, u2.UID, models.ChannelTypePerson)
	adminPtsBefore, _ := st.GetMTProtoPtsState(ctx, "u:"+adminU.UID)
	u2PtsBefore, _ := st.GetMTProtoPtsState(ctx, "u:"+u2.UID)
	adminSNRes, err := callRPC(t, gw, sAdmin, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970020,
	})
	if err != nil {
		t.Fatalf("admin screenshot call should silently return empty Updates, got err=%v", err)
	}
	if len(adminSNRes.(*tg.Updates).Updates) != 0 {
		t.Fatalf("expected empty Updates for admin screenshot exemption, got %#v", adminSNRes)
	}
	if cnt := countScreenshotMsgs(adminDMKey); cnt != 0 {
		t.Fatalf("expected 0 DB screenshot messages for admin, got %d", cnt)
	}
	adminPtsAfter, _ := st.GetMTProtoPtsState(ctx, "u:"+adminU.UID)
	u2PtsAfter, _ := st.GetMTProtoPtsState(ctx, "u:"+u2.UID)
	if adminPtsAfter != adminPtsBefore || u2PtsAfter != u2PtsBefore {
		t.Fatalf("expected 0 PTS delta on admin silent bypass, admin %d->%d u2 %d->%d", adminPtsBefore, adminPtsAfter, u2PtsBefore, u2PtsAfter)
	}
	if push, got := readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 200*time.Millisecond); got {
		t.Fatalf("expected NO peer push when admin screenshots, got %#v", push)
	}

	// Normal member u2 -> admin MUST notify admin!
	memToAdminRes, err := callRPC(t, gw, s2, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: adminPeer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970021,
	})
	if err != nil || len(memToAdminRes.(*tg.Updates).Updates) == 0 {
		t.Fatalf("expected member->admin screenshot notification to succeed, got %#v err=%v", memToAdminRes, err)
	}
	if cnt := countScreenshotMsgs(adminDMKey); cnt != 1 {
		t.Fatalf("expected 1 screenshot_taken msg in adminDM when member screenshots admin, got %d", cnt)
	}

	// 9. R17-D3 Anti-Delete: non-admin CANNOT delete (revoke=false OR revoke=true) or edit screenshot_taken!
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{ID: []int{svcMsg.ID}, Revoke: false}); err == nil {
		t.Fatalf("R17-D3: expected non-admin local delete of screenshot_taken to fail")
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{ID: []int{svcMsg.ID}, Revoke: true}); err == nil {
		t.Fatalf("R17-D3: expected non-admin global delete of screenshot_taken to fail")
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditMessageRequest{
		Peer: u2Peer, ID: svcMsg.ID, Message: "tampered",
	}); err == nil {
		t.Fatalf("R17-D3: expected edit of screenshot_taken to fail")
	}
	// Admin CAN delete it!
	var memToAdminSvcID int
	for _, u := range memToAdminRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			memToAdminSvcID = nm.Message.GetID()
		}
	}
	if _, err := callRPC(t, gw, sAdmin, &tg.MessagesDeleteMessagesRequest{ID: []int{memToAdminSvcID}, Revoke: true}); err != nil {
		t.Fatalf("expected admin to be able to delete screenshot_taken, got %v", err)
	}

	// 10. Hot-switch enable_screenshot_notify=false -> silent empty Updates & fdb_enable_screenshot_notify=false!
	sys, _ := st.GetSettings(ctx)
	off := false
	sys.EnableScreenshotNotify = &off
	_ = st.UpdateSettings(ctx, sys)

	appCfgOff, _ := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	kvOff := map[string]tg.JSONValueClass{}
	for _, entry := range appCfgOff.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kvOff[entry.Key] = entry.Value
	}
	if v, ok := kvOff["fdb_enable_screenshot_notify"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected fdb_enable_screenshot_notify=false after toggle, got %#v", kvOff["fdb_enable_screenshot_notify"])
	}
	gw.screenshotDebounceMu.Lock()
	delete(gw.screenshotDebounce, u1.UID+"|"+dmKey)
	gw.screenshotDebounceMu.Unlock()
	beforeOffCnt := countScreenshotMsgs(dmKey)
	offRes, err := callRPC(t, gw, s1, &tg.MessagesSendScreenshotNotificationRequest{
		Peer: u2Peer, ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 0}, RandomID: 970030,
	})
	if err != nil || len(offRes.(*tg.Updates).Updates) != 0 {
		t.Fatalf("expected silent empty Updates when enable_screenshot_notify=false, got %#v err=%v", offRes, err)
	}
	if countScreenshotMsgs(dmKey) != beforeOffCnt {
		t.Fatalf("expected 0 new screenshot msgs when disabled")
	}
	_ = u1Peer
}

func TestRound17P0SRV1MediaReuseIDORAndProtectContent(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAlice, alice := signInTestSession(t, gw, 97201, "test01", "Test123456!")
	sBob, bob := signInTestSession(t, gw, 97202, "test02", "Test123456!")
	eve := &models.User{
		UID:          "u_r17_eve",
		Username:     "r17_eve",
		Nickname:     "Eve",
		PasswordHash: "x",
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	_ = st.CreateUser(ctx, eve)
	sEve := newSignedInSessionForUID(t, gw, 97203, eve.UID)

	bobTGID := gw.idMap.UserID(ctx, st, bob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	eveTGID := gw.idMap.UserID(ctx, st, eve.UID)
	evePeer := &tg.InputPeerUser{UserID: eveTGID, AccessHash: gw.idMap.AccessHash("user", eveTGID)}

	// Helper to seed a real MediaFile owned by uploader
	seedFile := func(fid, uploaderUID, kind, mime string) int64 {
		rel := fid + ".jpg"
		if kind == "file" || kind == "gif" {
			rel = fid + ".mp4"
		}
		_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, rel), []byte{0xff, 0xd8, 0xff, 0xd9}, 0o600)
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      fid,
			UploaderUID: uploaderUID,
			Kind:        kind,
			FileName:    rel,
			MimeType:    mime,
			StorageKey:  rel,
			SizeBytes:   4,
			Width:       320,
			Height:      240,
			CreatedAt:   time.Now(),
		})
		return gw.idMap.FileID(fid)
	}

	// 1. Private DM photo between Alice and Bob: Stranger Eve MUST be blocked from uploadMedia / sendMedia / sendMultiMedia / saveGif!
	privPhotoFID := "fid_r17_priv_photo"
	privPhotoTGID := seedFile(privPhotoFID, alice.UID, "image", "image/jpeg")
	privPhotoHash := gw.idMap.AccessHash("photo", privPhotoTGID)
	privDocFID := "fid_r17_priv_gif"
	privDocTGID := seedFile(privDocFID, alice.UID, "file", "video/mp4")
	privDocHash := gw.idMap.AccessHash("doc", privDocTGID)

	// Wrong AccessHash -> 400
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer:  bobPeer,
		Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: privPhotoTGID, AccessHash: 999999}},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected wrong AccessHash to be rejected on uploadMedia")
	}

	// Eve with VALID AccessHash -> 403 CHAT_FORBIDDEN on all 4 paths!
	if _, err := callRPC(t, gw, sEve, &tg.MessagesUploadMediaRequest{
		Peer:  evePeer,
		Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: privPhotoTGID, AccessHash: privPhotoHash}},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Eve uploadMedia(InputMediaPhoto) on Alice's file to be rejected")
	}
	if _, err := callRPC(t, gw, sEve, &tg.MessagesSendMediaRequest{
		Peer:     evePeer,
		RandomID: 972001,
		Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: privPhotoTGID, AccessHash: privPhotoHash}},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Eve sendMedia(InputMediaPhoto) on Alice's file to be rejected")
	}
	if _, err := callRPC(t, gw, sEve, &tg.MessagesSendMultiMediaRequest{
		Peer: evePeer,
		MultiMedia: []tg.InputSingleMedia{
			{RandomID: 972002, Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: privPhotoTGID, AccessHash: privPhotoHash}}},
		},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Eve sendMultiMedia on Alice's file to be rejected")
	}
	if _, err := callRPC(t, gw, sEve, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: privDocTGID, AccessHash: privDocHash},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Eve saveGif on Alice's private doc to be rejected")
	}

	// 2. Protected group content: Alice sends photo/doc into a ProtectContent=true group; member Bob CANNOT exfiltrate via media reuse!
	protGrp := &models.Group{
		GroupID:        "g_r17_prot",
		Name:           "ProtectedGroup",
		OwnerUID:       alice.UID,
		ProtectContent: true,
		MemberUIDs:     []string{alice.UID, bob.UID},
	}
	_ = st.CreateGroup(ctx, protGrp)
	protPhotoFID := "fid_r17_prot_photo"
	protPhotoTGID := seedFile(protPhotoFID, alice.UID, "image", "image/jpeg")
	protPhotoHash := gw.idMap.AccessHash("photo", protPhotoTGID)
	protDocFID := "fid_r17_prot_doc"
	protDocTGID := seedFile(protDocFID, alice.UID, "file", "video/mp4")
	protDocHash := gw.idMap.AccessHash("doc", protDocTGID)

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r17_prot_1",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + protPhotoFID + `"}`,
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r17_prot_2",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeFile,
		PayloadJSON: `{"type":3,"file_id":"` + protDocFID + `"}`,
		CreatedAt:   time.Now(),
	})

	if _, err := callRPC(t, gw, sBob, &tg.MessagesUploadMediaRequest{
		Peer:  evePeer,
		Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: protPhotoTGID, AccessHash: protPhotoHash}},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Bob uploadMedia from protect_content group to be rejected")
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer:     evePeer,
		RandomID: 972010,
		Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: protPhotoTGID, AccessHash: protPhotoHash}},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Bob sendMedia from protect_content group to be rejected")
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: protDocTGID, AccessHash: protDocHash},
	}); err == nil {
		t.Fatalf("P0-SRV-1: expected Bob saveGif from protect_content group to be rejected")
	}

	// 3. Legitimate flow: Alice reuses her OWN freshly uploaded photo in sendMultiMedia (even with GlobalProtectContent=true)!
	sys, _ := st.GetSettings(ctx)
	sys.Features.GlobalProtectContent = true
	_ = st.UpdateSettings(ctx, sys)

	ownFreshFID := "fid_r17_alice_own_album"
	ownFreshTGID := seedFile(ownFreshFID, alice.UID, "image", "image/jpeg")
	ownFreshHash := gw.idMap.AccessHash("photo", ownFreshTGID)
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendMultiMediaRequest{
		Peer: bobPeer,
		MultiMedia: []tg.InputSingleMedia{
			{RandomID: 972020, Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: ownFreshTGID, AccessHash: ownFreshHash}}},
		},
	}); err != nil {
		t.Fatalf("expected Alice sending her own newly uploaded album photo to succeed, got %v", err)
	}
}

func TestRound17P1MTProtoStoriesHiddenPrivacyAnd1v1NoForwards(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAlice, alice := signInTestSession(t, gw, 97301, "test01", "Test123456!")
	sBob, bob := signInTestSession(t, gw, 97302, "test02", "Test123456!")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	aliceTGID := gw.idMap.UserID(ctx, st, alice.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}
	bobTGID := gw.idMap.UserID(ctx, st, bob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}

	// 1. P1-SRV-2 (MTProto): Non-owner viewer MUST NOT receive AllowUserIDs / BlockUserIDs in StoryItem.Privacy!
	story := &models.UserStory{
		StoryID:      "st_r17_priv",
		UserUID:      alice.UID,
		MediaURL:     "/api/v1/media/dummy_r17",
		MediaType:    "photo",
		Privacy:      "selected",
		AllowUserIDs: []string{bob.UID},
		BlockUserIDs: []string{"u_someone_secret"},
		ExpiresAt:    time.Now().UTC().Add(12 * time.Hour),
	}
	_ = st.CreateStory(ctx, story)

	bobAllRes, err := callRPC(t, gw, sBob, &tg.StoriesGetAllStoriesRequest{})
	if err != nil {
		t.Fatalf("stories.getAllStories failed: %v", err)
	}
	bobAll := bobAllRes.(*tg.StoriesAllStories)
	if len(bobAll.PeerStories) != 1 || len(bobAll.PeerStories[0].Stories) != 1 {
		t.Fatalf("expected Bob to see 1 story from Alice, got %+v", bobAll.PeerStories)
	}
	bobItem := bobAll.PeerStories[0].Stories[0].(*tg.StoryItem)
	if priv, hasPriv := bobItem.GetPrivacy(); hasPriv && len(priv) > 0 {
		t.Fatalf("P1-SRV-2 REGRESSION: non-owner received StoryItem.Privacy rules: %#v", priv)
	}

	// Owner Alice STILL receives full Privacy rules!
	aliceOwnItem := gw.mapStoryItem(ctx, *story, alice.UID)
	if priv, hasPriv := aliceOwnItem.GetPrivacy(); !hasPriv || len(priv) == 0 {
		t.Fatalf("expected story owner to receive StoryItem.Privacy rules")
	}

	// 2. MTProto stories.togglePeerStoriesHidden persists in user_story_preferences & updates stories.getAllStories!
	if _, err := callRPC(t, gw, sBob, &tg.StoriesTogglePeerStoriesHiddenRequest{
		Peer:   alicePeer,
		Hidden: true,
	}); err != nil {
		t.Fatalf("stories.togglePeerStoriesHidden failed: %v", err)
	}
	prefs, _ := st.GetUserStoryPreferences(ctx, bob.UID)
	if len(prefs.HiddenOwnerUIDs) != 1 || prefs.HiddenOwnerUIDs[0] != alice.UID {
		t.Fatalf("expected Alice in Bob's persisted HiddenOwnerUIDs, got %+v", prefs.HiddenOwnerUIDs)
	}
	bobVisibleRes, _ := callRPC(t, gw, sBob, &tg.StoriesGetAllStoriesRequest{Hidden: false})
	if len(bobVisibleRes.(*tg.StoriesAllStories).PeerStories) != 0 {
		t.Fatalf("expected 0 non-hidden stories after hiding Alice")
	}
	bobHiddenRes, _ := callRPC(t, gw, sBob, &tg.StoriesGetAllStoriesRequest{Hidden: true})
	bobHidden := bobHiddenRes.(*tg.StoriesAllStories)
	if len(bobHidden.PeerStories) != 1 {
		t.Fatalf("expected 1 hidden peer story for Alice, got %d", len(bobHidden.PeerStories))
	}
	if len(bobHidden.Users) == 0 || !bobHidden.Users[0].(*tg.User).StoriesHidden {
		t.Fatalf("expected Alice's User.StoriesHidden=true in hidden stories list")
	}

	// 3. P1-WEB-1 & P1-SRV-6: MTProto ToggleNoForwards sends separate actorPayload & swapped peerPayload,
	// and bridge ignores skip_mtproto_bridge / actorUID == peerUID without polluting Saved Messages PTS!
	aliceWSCh := make(chan wshub.Event, 16)
	bobWSCh := make(chan wshub.Event, 16)
	gw.hub.AddEventListener(func(uids []string, evt wshub.Event) {
		for _, uid := range uids {
			if uid == alice.UID {
				select {
				case aliceWSCh <- evt:
				default:
				}
			}
			if uid == bob.UID {
				select {
				case bobWSCh <- evt:
				default:
				}
			}
		}
	})

	if _, err := callRPC(t, gw, sAlice, &tg.MessagesToggleNoForwardsRequest{
		Peer:    bobPeer,
		Enabled: true,
	}); err != nil {
		t.Fatalf("messages.toggleNoForwards failed: %v", err)
	}
	readNF := func(ch chan wshub.Event, label string) map[string]any {
		deadline := time.After(2 * time.Second)
		for {
			select {
			case evt := <-ch:
				if evt.Type == "noforwards.updated" {
					var p map[string]any
					if json.Unmarshal(evt.Payload, &p) == nil {
						return p
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for noforwards.updated on %s", label)
			}
		}
	}
	aPay := readNF(aliceWSCh, "alice")
	bPay := readNF(bobWSCh, "bob")
	if aPay["no_forwards_my_enabled"] != true || aPay["no_forwards_peer_enabled"] != false || aPay["channel_id"] != bob.UID || aPay["perspective"] != "actor" {
		t.Fatalf("unexpected actorPayload for Alice: %#v", aPay)
	}
	if bPay["no_forwards_my_enabled"] != false || bPay["no_forwards_peer_enabled"] != true || bPay["channel_id"] != alice.UID || bPay["perspective"] != "peer" {
		t.Fatalf("P1-WEB-1/P1-GATE-2 REGRESSION: unexpected swapped peerPayload for Bob: %#v", bPay)
	}

	// Verify P1-SRV-6: self-peer / skip_mtproto_bridge event does NOT advance PTS!
	alicePtsBefore, _ := st.GetMTProtoPtsState(ctx, "u:"+alice.UID)
	badPayload, _ := json.Marshal(map[string]any{
		"channel_type":        models.ChannelTypePerson,
		"actor_uid":           alice.UID,
		"peer_uid":            alice.UID,
		"enabled":             true,
		"skip_mtproto_bridge": false,
	})
	gw.onHubEvent([]string{alice.UID}, wshub.Event{Type: "noforwards.updated", Payload: badPayload})
	skipPayload, _ := json.Marshal(map[string]any{
		"channel_type":        models.ChannelTypePerson,
		"actor_uid":           alice.UID,
		"peer_uid":            bob.UID,
		"enabled":             true,
		"skip_mtproto_bridge": true,
	})
	gw.onHubEvent([]string{bob.UID}, wshub.Event{Type: "noforwards.updated", Payload: skipPayload})
	time.Sleep(100 * time.Millisecond)
	alicePtsAfter, _ := st.GetMTProtoPtsState(ctx, "u:"+alice.UID)
	if alicePtsAfter != alicePtsBefore {
		t.Fatalf("P1-SRV-6 REGRESSION: bad/skipped noforwards event polluted Alice PTS %d -> %d", alicePtsBefore, alicePtsAfter)
	}
	_ = bytes.NewReader(nil)
}
