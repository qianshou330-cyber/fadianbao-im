package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
)

func TestRound24_SRV01_ExpiredDeleteDeliversMTProtoUpdateDeleteAndPtsLog(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98101, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 98102, "test02", "Test123456!")
	_, s2Key, s2ClientConn, s2Close := attachLivePushPipe(t, gw, u2.UID, 98112)
	defer s2Close()
	_ = s1

	// Seed an already-expired DM message with a real MTProto TGMsgID
	past := time.Now().UTC().Add(-1 * time.Minute)
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	goMsgID := "msg_r24_exp_dm_1"
	tgMsgID := gw.idMap.MsgID(goMsgID)
	if err := st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   goMsgID,
		ChannelID:   chKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"expiring secret"}`,
		TGMsgID:     tgMsgID,
		ExpiresAt:   &past,
		CreatedAt:   time.Now().UTC().Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("SaveAuditMessage: %v", err)
	}

	deleted, err := st.DeleteExpiredMessages(ctx, time.Now().UTC())
	if err != nil || len(deleted) != 1 {
		t.Fatalf("DeleteExpiredMessages: len=%d err=%v", len(deleted), err)
	}
	if deleted[0].TGMsgID != tgMsgID {
		t.Fatalf("SRV-01 regression: deleted[0].TGMsgID=%d want %d", deleted[0].TGMsgID, tgMsgID)
	}

	// Emit message.deleted hub event carrying the pre-populated tg_msg_ids (mirroring broadcastDeletedMessages)
	payload, _ := json.Marshal(map[string]any{
		"message_ids": []string{deleted[0].MessageID},
		"tg_msg_ids":  []int{deleted[0].TGMsgID},
		"tg_msg_id":   deleted[0].TGMsgID,
		"reason":      "expired",
	})
	gw.hub.PushToUIDs([]string{u1.UID, u2.UID}, wshub.Event{
		Type:        "message.deleted",
		ChannelID:   deleted[0].ChannelID,
		ChannelType: deleted[0].ChannelType,
		FromUID:     deleted[0].FromUID,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})

	// Live MTProto client u2 MUST receive UpdateDeleteMessages with tgMsgID!
	deadline := time.Now().Add(2 * time.Second)
	gotDelete := false
	for time.Now().Before(deadline) && !gotDelete {
		raw, ok := readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 250*time.Millisecond)
		if !ok {
			continue
		}
		upds, ok := raw.(*tg.Updates)
		if !ok {
			continue
		}
		for _, u := range upds.Updates {
			if del, ok := u.(*tg.UpdateDeleteMessages); ok {
				for _, id := range del.Messages {
					if id == tgMsgID {
						gotDelete = true
					}
				}
			}
		}
	}
	if !gotDelete {
		t.Fatalf("SRV-01 regression: u2 never received UpdateDeleteMessages for expired tgMsgID=%d", tgMsgID)
	}
	// Verify mtproto_pts_log recorded delete_messages for u2
	ptsEntries, _ := st.ListMTProtoPtsLog(ctx, userPtsScope(u2.UID), 0, 100)
	foundPts := false
	for _, e := range ptsEntries {
		if e.Kind == "delete_messages" {
			foundPts = true
		}
	}
	if !foundPts {
		t.Fatalf("SRV-01 regression: missing delete_messages PTS log entry for u2")
	}
}

func TestRound24_SRV05_StoriesActiveVsPinnedPaginationResolveUAndReplyToStory(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98202, "test02", "Test123456!")

	now := time.Now().UTC()
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// Seed expired pinned story st_018a2761e303, a second pinned story, and an active story
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID: "st_018a2761e303", UserUID: u1.UID, MediaType: "photo", Caption: "old pinned",
		Privacy: "everyone", IsPinned: true, CreatedAt: now.Add(-72 * time.Hour), ExpiresAt: now.Add(-48 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID: "st_pin_newer", UserUID: u1.UID, MediaType: "photo", Caption: "newer pinned",
		Privacy: "everyone", IsPinned: true, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(22 * time.Hour),
	})

	// 1. Active feed (StoriesGetPeerStories) MUST return ONLY active story (NOT expired st_018a2761e303)
	peerRes, err := callRPC(t, gw, s2, &tg.StoriesGetPeerStoriesRequest{Peer: u1Peer})
	if err != nil {
		t.Fatalf("StoriesGetPeerStories: %v", err)
	}
	ps := peerRes.(*tg.StoriesPeerStories)
	if len(ps.Stories.Stories) != 1 {
		t.Fatalf("SRV-05 regression: expected 1 active story in peer feed, got %d", len(ps.Stories.Stories))
	}

	// 2. StoriesGetPinnedStories MUST return BOTH pinned stories with proper OffsetID/Limit pagination!
	pinPage1Res, err := callRPC(t, gw, s2, &tg.StoriesGetPinnedStoriesRequest{Peer: u1Peer, OffsetID: 0, Limit: 1})
	if err != nil {
		t.Fatalf("StoriesGetPinnedStories page1: %v", err)
	}
	pinPage1 := pinPage1Res.(*tg.StoriesStories)
	if pinPage1.Count != 2 || len(pinPage1.Stories) != 1 {
		t.Fatalf("SRV-05 regression: pinned page1 count=%d len=%d want 2/1", pinPage1.Count, len(pinPage1.Stories))
	}
	firstID := pinPage1.Stories[0].GetID()
	pinPage2Res, err := callRPC(t, gw, s2, &tg.StoriesGetPinnedStoriesRequest{Peer: u1Peer, OffsetID: firstID, Limit: 1})
	if err != nil {
		t.Fatalf("StoriesGetPinnedStories page2: %v", err)
	}
	pinPage2 := pinPage2Res.(*tg.StoriesStories)
	if pinPage2.Count != 2 || len(pinPage2.Stories) != 1 || pinPage2.Stories[0].GetID() == firstID {
		t.Fatalf("SRV-05 regression: pinned page2 pagination broken: count=%d len=%d id=%d", pinPage2.Count, len(pinPage2.Stories), pinPage2.Stories[0].GetID())
	}

	// 3. contacts.resolveUsername supports u_<uid> story owner links
	resU, err := callRPC(t, gw, s2, &tg.ContactsResolveUsernameRequest{Username: "u_" + u1.UID})
	if err != nil {
		t.Fatalf("SRV-05 ContactsResolveUsername(u_<uid>) failed: %v", err)
	}
	rpU := resU.(*tg.ContactsResolvedPeer)
	if pu, ok := rpU.Peer.(*tg.PeerUser); !ok || pu.UserID != u1TGID {
		t.Fatalf("SRV-05 unexpected resolved peer: %#v want UserID=%d", rpU.Peer, u1TGID)
	}

	// 4. Negative idMap miss cache is evicted cleanly
	_ = gw.idMap.ResolveGoMsgID(999888)
	gw.idMap.ClearMsgMissCache()

	// 5. InputReplyToStory persists and maps back to MessageReplyStoryHeader
	storyIntID := gw.idMap.MsgID("st_pin_newer")
	replyRes, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer:     u1Peer,
		Message:  "love this story!",
		RandomID: 982005,
		ReplyTo: &tg.InputReplyToStory{
			Peer:    u1Peer,
			StoryID: storyIntID,
		},
	})
	if err != nil {
		t.Fatalf("SRV-05 MessagesSendMessage with InputReplyToStory failed: %v", err)
	}
	foundStoryHeader := false
	for _, u := range replyRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				if sh, ok := m.ReplyTo.(*tg.MessageReplyStoryHeader); ok && sh.StoryID == storyIntID {
					foundStoryHeader = true
				}
			}
		}
	}
	if !foundStoryHeader {
		t.Fatalf("SRV-05 regression: MessageReplyStoryHeader missing from send response")
	}
	_, _ = s1, u2Peer
}

func TestRound24_SRV06_SevenLayer236RPCsReturnSpecCompliantTypes(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	s1, _ := signInTestSession(t, gw, 98301, "test01", "Test123456!")

	r1, err := callRPC(t, gw, s1, &tg.ContactsGetSponsoredPeersRequest{Q: "hello"})
	if err != nil {
		t.Fatalf("contacts.getSponsoredPeers: %v", err)
	}
	if _, ok := r1.(*tg.ContactsSponsoredPeersEmpty); !ok {
		t.Fatalf("expected ContactsSponsoredPeersEmpty, got %T", r1)
	}

	r2, err := callRPC(t, gw, s1, &tg.AccountSaveRingtoneRequest{ID: &tg.InputDocumentEmpty{}, Unsave: false})
	if err != nil {
		t.Fatalf("account.saveRingtone: %v", err)
	}
	if _, ok := r2.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue, got %T", r2)
	}

	r3, err := callRPC(t, gw, s1, &tg.BotsGetBotRecommendationsRequest{Bot: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("bots.getBotRecommendations: %v", err)
	}
	if _, ok := r3.(*tg.UsersUsers); !ok {
		t.Fatalf("expected UsersUsers, got %T", r3)
	}

	r4, err := callRPC(t, gw, s1, &tg.AccountGetPasskeysRequest{})
	if err != nil {
		t.Fatalf("account.getPasskeys: %v", err)
	}
	if _, ok := r4.(*tg.AccountPasskeys); !ok {
		t.Fatalf("expected AccountPasskeys, got %T", r4)
	}

	r5, err := callRPC(t, gw, s1, &tg.StoriesGetAlbumStoriesRequest{Peer: &tg.InputPeerSelf{}, AlbumID: 1})
	if err != nil {
		t.Fatalf("stories.getAlbumStories: %v", err)
	}
	if _, ok := r5.(*tg.StoriesStories); !ok {
		t.Fatalf("expected StoriesStories, got %T", r5)
	}

	r6, err := callRPC(t, gw, s1, &tg.StoriesActivateStealthModeRequest{Past: true, Future: true})
	if err != nil {
		t.Fatalf("stories.activateStealthMode: %v", err)
	}
	if upds, ok := r6.(*tg.Updates); !ok || len(upds.Updates) == 0 {
		t.Fatalf("expected Updates with UpdateStoriesStealthMode, got %#v", r6)
	}

	r7, err := callRPC(t, gw, s1, &tg.StoriesToggleAllStoriesHiddenRequest{Hidden: true})
	if err != nil {
		t.Fatalf("stories.toggleAllStoriesHidden: %v", err)
	}
	if _, ok := r7.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue, got %T", r7)
	}
}

func TestRound24_SRV07_GroupHistoryTTLAndBidirectionalDMSetHistoryTTL(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98401, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98402, "test02", "Test123456!")

	// Group TTL via MessagesSetHistoryTTL
	grp := &models.Group{
		GroupID:    "g_r24_ttl",
		Name:       "R24 TTL Group",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: inCh.AccessHash}

	ttlRes, err := callRPC(t, gw, s1, &tg.MessagesSetHistoryTTLRequest{Peer: chPeer, Period: 86400})
	if err != nil {
		t.Fatalf("group MessagesSetHistoryTTL: %v", err)
	}
	foundGroupTTLAction := false
	for _, u := range ttlRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if ms, ok := nm.Message.(*tg.MessageService); ok {
				if act, ok := ms.Action.(*tg.MessageActionSetMessagesTTL); ok && act.Period == 86400 {
					foundGroupTTLAction = true
				}
			}
		}
	}
	if !foundGroupTTLAction {
		t.Fatalf("SRV-07 regression: group MessagesSetHistoryTTL did not emit MessageActionSetMessagesTTL(86400)")
	}
	fullRes, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("ChannelsGetFullChannel: %v", err)
	}
	cf := fullRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull)
	if cf.TTLPeriod != 86400 {
		t.Fatalf("SRV-07 regression: ChannelsGetFullChannel TTLPeriod=%d want 86400", cf.TTLPeriod)
	}

	// 1v1 DM TTL updates BOTH rows and emits MessageActionSetMessagesTTL
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	dmTTLRes, err := callRPC(t, gw, s1, &tg.MessagesSetHistoryTTLRequest{Peer: u2Peer, Period: 3600})
	if err != nil {
		t.Fatalf("DM MessagesSetHistoryTTL: %v", err)
	}
	foundDMTTLAction := false
	for _, u := range dmTTLRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if ms, ok := nm.Message.(*tg.MessageService); ok {
				if act, ok := ms.Action.(*tg.MessageActionSetMessagesTTL); ok && act.Period == 3600 {
					foundDMTTLAction = true
				}
			}
		}
	}
	if !foundDMTTLAction {
		t.Fatalf("SRV-07 regression: DM MessagesSetHistoryTTL did not emit MessageActionSetMessagesTTL(3600)")
	}
	p1, _, _ := st.GetChannelPref(ctx, u1.UID, u2.UID, models.ChannelTypePerson)
	p2, _, _ := st.GetChannelPref(ctx, u2.UID, u1.UID, models.ChannelTypePerson)
	if p1.HistoryTTLSec != 3600 || p1.AutoDeleteTTLSec != 3600 || p2.HistoryTTLSec != 3600 || p2.AutoDeleteTTLSec != 3600 {
		t.Fatalf("SRV-07 regression: bidirectional DM TTL prefs mismatch p1=%+v p2=%+v", p1, p2)
	}
}

func TestRound24_SRV08_SRV09_MediaACLCacheInvalidationAndVideoAvatarNegCache(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98501, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 98502, "test02", "Test123456!")
	sysCfg, _ := st.GetSettings(ctx)
	sysCfg.AntiRecallMode = models.AntiRecallModeAllowNormal
	sysCfg.Features.AllowMessageRecall = true
	_ = st.UpdateSettings(ctx, sysCfg)

	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_r24_acl", UploaderUID: u1.UID, MimeType: "image/jpeg"})
	msgID := "m_r24_acl_1"
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: msgID, ChannelID: chKey, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeImage, PayloadJSON: `{"file_id":"mf_r24_acl"}`, CreatedAt: time.Now().UTC(),
	})
	tgID := gw.idMap.MsgID(msgID)

	// Populate 30s ACL cache for u2 -> allowed
	if !gw.canUserAccessMediaCached(ctx, u2.UID, "mf_r24_acl") {
		t.Fatalf("expected u2 allowed before recall")
	}
	// Recall message via MTProto MessagesDeleteMessages(Revoke=true) -> MUST invalidate ACL cache immediately!
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{ID: []int{tgID}, Revoke: true}); err != nil {
		t.Fatalf("MessagesDeleteMessages: %v", err)
	}
	if gw.canUserAccessMediaCached(ctx, u2.UID, "mf_r24_acl") {
		t.Fatalf("SRV-08 regression: media ACL cache was NOT invalidated after recall")
	}

	// SRV-09: negative video avatar cache
	if gw.isVideoAvatarMissCached("mf_no_video_123") {
		t.Fatalf("unexpected initial cache hit")
	}
	gw.markVideoAvatarMiss("mf_no_video_123")
	if !gw.isVideoAvatarMissCached("mf_no_video_123") {
		t.Fatalf("SRV-09 regression: expected negative video avatar cache hit")
	}
}

func TestRound24_SRV10_SRV11_GranularAdminRightsAndInviteACL(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98601, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98602, "test02", "Test123456!")

	_ = st.CreateUser(ctx, &models.User{UID: "u_r24_banned", Username: "r24banned", Nickname: "Banned", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_r24_priv", Username: "r24priv", Nickname: "Private", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_r24_blk", Username: "r24blk", Nickname: "Blocker", Role: "user", Status: "active"})
	_ = st.SetUserPrivacyRule(ctx, "u_r24_priv", models.PrivacyKeyChatInvite, models.PrivacyRule{Visibility: "nobody"})
	_ = st.BlockUser(ctx, "u_r24_blk", u2.UID)

	grp := &models.Group{
		GroupID: "g_r24_rights", Name: "Rights Group", OwnerUID: u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupBan(ctx, grp.GroupID, "u_r24_banned")
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: inCh.AccessHash}

	// Owner sends a message and pins it
	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "owner msg", RandomID: 986001})
	if err != nil {
		t.Fatalf("send group msg: %v", err)
	}
	var ownerTGID int
	for _, u := range sendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			ownerTGID = nm.Message.GetID()
		}
	}
	_, _ = callRPC(t, gw, s1, &tg.MessagesUpdatePinnedMessageRequest{Peer: chPeer, ID: ownerTGID})

	// Promote u2 to admin with ONLY change_info=true (NO delete_messages, NO pin_messages, NO invite_users, NO ban_users)
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{"change_info": true}, "")

	// 1. u2 cannot delete u1's message
	if _, err := callRPC(t, gw, s2, &tg.ChannelsDeleteMessagesRequest{Channel: inCh, ID: []int{ownerTGID}}); err == nil {
		t.Fatalf("SRV-10 regression: admin without delete_messages was allowed to delete owner message")
	}
	// 2. u2 cannot unpin all messages
	if _, err := callRPC(t, gw, s2, &tg.MessagesUnpinAllMessagesRequest{Peer: chPeer}); err == nil {
		t.Fatalf("SRV-10 regression: admin without pin_messages was allowed to UnpinAllMessages")
	}
	// 3. u2 cannot invite users
	bannedTGID := gw.idMap.UserID(ctx, st, "u_r24_banned")
	bannedIn := &tg.InputUser{UserID: bannedTGID, AccessHash: gw.idMap.AccessHash("user", bannedTGID)}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsInviteToChannelRequest{Channel: inCh, Users: []tg.InputUserClass{bannedIn}}); err == nil {
		t.Fatalf("SRV-10 regression: admin without invite_users was allowed to invite")
	}

	// Grant invite_users ONLY (still NO ban_users): u2 still MUST NOT unban+invite u_r24_banned, nor invite blocked/privacy users!
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{"invite_users": true, "pin_messages": true}, "")
	if _, err := callRPC(t, gw, s2, &tg.ChannelsInviteToChannelRequest{Channel: inCh, Users: []tg.InputUserClass{bannedIn}}); err == nil {
		t.Fatalf("SRV-10 regression: admin without ban_users unbanned+invited banned user!")
	}
	if !st.IsGroupBanned(ctx, grp.GroupID, "u_r24_banned") {
		t.Fatalf("SRV-10 regression: ban was removed by admin without ban_users!")
	}

	privTGID := gw.idMap.UserID(ctx, st, "u_r24_priv")
	privIn := &tg.InputUser{UserID: privTGID, AccessHash: gw.idMap.AccessHash("user", privTGID)}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsInviteToChannelRequest{Channel: inCh, Users: []tg.InputUserClass{privIn}}); err == nil {
		t.Fatalf("SRV-11 regression: invited user with chatInvite=nobody!")
	}

	blkTGID := gw.idMap.UserID(ctx, st, "u_r24_blk")
	blkIn := &tg.InputUser{UserID: blkTGID, AccessHash: gw.idMap.AccessHash("user", blkTGID)}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsInviteToChannelRequest{Channel: inCh, Users: []tg.InputUserClass{blkIn}}); err == nil {
		t.Fatalf("SRV-11 regression: invited user who blocked inviter!")
	}

	// With pin_messages=true, UnpinAllMessages succeeds AND emits WS pin.updated!
	var gotPinWS bool
	var mu sync.Mutex
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "pin.updated" {
			mu.Lock()
			gotPinWS = true
			mu.Unlock()
		}
	})
	if _, err := callRPC(t, gw, s2, &tg.MessagesUnpinAllMessagesRequest{Peer: chPeer}); err != nil {
		t.Fatalf("UnpinAllMessages with pin_messages right failed: %v", err)
	}
	mu.Lock()
	okWS := gotPinWS
	mu.Unlock()
	if !okWS {
		t.Fatalf("SRV-10 regression: MessagesUnpinAllMessages did not emit WS pin.updated")
	}
}

func TestRound24_SRV12_PublicChannelReadOnlyPreviewVsWriteGuard(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98701, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98702, "test02", "Test123456!")

	grp := &models.Group{
		GroupID:        "g_r24_pub",
		Name:           "Public Preview Channel",
		Kind:           models.GroupKindChannel,
		PublicUsername: "r24_pub_preview",
		OwnerUID:       u1.UID,
		MemberUIDs:     []string{u1.UID}, // u2 is NOT a member!
		CreatedAt:      time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: inCh.AccessHash}

	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "public post", RandomID: 987001})
	if err != nil {
		t.Fatalf("owner send channel post: %v", err)
	}
	var postTGID int
	for _, u := range sendRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			postTGID = nm.Message.GetID()
		}
	}

	// Non-member u2 CAN read getHistory, getFullChannel, and getMessages
	histRes, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: chPeer, Limit: 20})
	if err != nil {
		t.Fatalf("SRV-12 regression: non-member getHistory on public channel failed: %v", err)
	}
	if cm, ok := histRes.(*tg.MessagesChannelMessages); !ok || len(cm.Messages) == 0 {
		t.Fatalf("SRV-12 expected >=1 public message, got %#v", histRes)
	}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh}); err != nil {
		t.Fatalf("SRV-12 regression: non-member getFullChannel on public channel failed: %v", err)
	}
	gmRes, err := callRPC(t, gw, s2, &tg.ChannelsGetMessagesRequest{Channel: inCh, ID: []tg.InputMessageClass{&tg.InputMessageID{ID: postTGID}}})
	if err != nil || len(gmRes.(*tg.MessagesChannelMessages).Messages) != 1 {
		t.Fatalf("SRV-12 regression: non-member channels.getMessages failed: err=%v res=%#v", err, gmRes)
	}

	// Non-member u2 MUST STILL BE DENIED writes!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "spam", RandomID: 987002}); err == nil {
		t.Fatalf("SRV-12 security regression: non-member was allowed to send to public channel!")
	}

	// Once banned, u2 MUST BE DENIED even read-only RPCs!
	_ = st.AddGroupBan(ctx, grp.GroupID, u2.UID)
	if _, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: chPeer, Limit: 20}); err == nil {
		t.Fatalf("SRV-12 security regression: banned user allowed getHistory on public channel!")
	}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh}); err == nil {
		t.Fatalf("SRV-12 security regression: banned user allowed getFullChannel on public channel!")
	}
}

func TestRound24_SRV13_SRV14_ConcurrentDMPtsSerializationTodoPtsLogAndBatchedHistory(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98801, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 98802, "test02", "Test123456!")
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// 1. Concurrent DM sends under -race MUST produce strictly unique PTS values with zero races
	const workers = 10
	var wg sync.WaitGroup
	var ptsMu sync.Mutex
	seenPts := map[int]bool{}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
				Peer:     u2Peer,
				Message:  fmt.Sprintf("concurrent-%d", idx),
				RandomID: int64(988100 + idx),
			})
			if err != nil {
				t.Errorf("concurrent send %d failed: %v", idx, err)
				return
			}
			for _, u := range res.(*tg.Updates).Updates {
				if nm, ok := u.(*tg.UpdateNewMessage); ok {
					ptsMu.Lock()
					if seenPts[nm.Pts] {
						t.Errorf("SRV-13 duplicate PTS %d allocated under concurrency!", nm.Pts)
					}
					seenPts[nm.Pts] = true
					ptsMu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	if len(seenPts) != workers {
		t.Fatalf("SRV-13 expected %d unique PTS values, got %d", workers, len(seenPts))
	}

	// 2. finalizeTodoUpdate persists edit_message PTS log entry for DM
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	todoAudit := &models.AuditMessage{
		MessageID: "m_todo_r24", ChannelID: chKey, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeTodoList, PayloadJSON: `{"text":"Checklist"}`, CreatedAt: time.Now().UTC(),
	}
	_ = st.SaveAuditMessage(ctx, todoAudit)
	updatedTodo := &models.TodoList{MessageID: "m_todo_r24", Title: "Updated Checklist"}
	_ = gw.finalizeTodoUpdate(ctx, s1.key(), u1, todoAudit, updatedTodo)
	entries, _ := st.ListMTProtoPtsLog(ctx, userPtsScope(u1.UID), 0, 200)
	foundTodoEdit := false
	for _, e := range entries {
		if e.Kind == "edit_message" && e.MessageID == "m_todo_r24" {
			foundTodoEdit = true
		}
	}
	if !foundTodoEdit {
		t.Fatalf("SRV-13 regression: finalizeTodoUpdate did not persist edit_message PTS log entry")
	}

	// 3. SRV-14 batched getHistory returns all messages cleanly
	histRes, err := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{Peer: u2Peer, Limit: 50})
	if err != nil {
		t.Fatalf("SRV-14 getHistory failed: %v", err)
	}
	var msgCount int
	switch v := histRes.(type) {
	case *tg.MessagesMessages:
		msgCount = len(v.Messages)
	case *tg.MessagesMessagesSlice:
		msgCount = len(v.Messages)
	}
	if msgCount < workers {
		t.Fatalf("SRV-14 expected >=%d messages from batched getHistory, got %d", workers, msgCount)
	}
}

func TestRound24_SRV17_SRV18_SRV19_SRV22_MuteUntilPeerSettingsTTLReadAndBranding(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98901, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98902, "test02", "Test123456!")

	// [SRV-17] buildTGDialog renders real future MuteUntil and clears expired mutes
	future := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Second)
	dlgFuture := gw.buildTGDialog(&tg.PeerUser{UserID: 123}, 1, models.DialogSummary{IsMuted: true, MuteUntil: &future}, false, "", false)
	if !dlgFuture.NotifySettings.Silent || dlgFuture.NotifySettings.MuteUntil != int(future.Unix()) {
		t.Fatalf("SRV-17 regression: future muteUntil mismatch: %+v want %d", dlgFuture.NotifySettings, future.Unix())
	}
	expired := time.Now().UTC().Add(-10 * time.Minute)
	dlgExpired := gw.buildTGDialog(&tg.PeerUser{UserID: 123}, 1, models.DialogSummary{IsMuted: true, MuteUntil: &expired}, false, "", false)
	if dlgExpired.NotifySettings.Silent || dlgExpired.NotifySettings.MuteUntil != 0 {
		t.Fatalf("SRV-17 regression: expired mute was NOT cleared: %+v", dlgExpired.NotifySettings)
	}

	// [SRV-18] build1v1NoForwardsUpdates uses real buildPeerSettings (non-contact stranger gets AddContact/BlockContact)
	_ = st.DeleteContact(ctx, u1.UID, u2.UID)
	updsNF := gw.build1v1NoForwardsUpdates(ctx, u1.UID, u1.UID, u2.UID, 501, 10, false, true)
	foundPeerSettings := false
	for _, u := range updsNF.Updates {
		if ps, ok := u.(*tg.UpdatePeerSettings); ok {
			if ps.Settings.BlockContact || ps.Settings.AddContact {
				foundPeerSettings = true
			}
		}
	}
	if !foundPeerSettings {
		t.Fatalf("SRV-18 regression: build1v1NoForwardsUpdates emitted blank PeerSettings")
	}

	// [SRV-19] Sender calling MessagesReadMessageContents MUST NOT self-burn ttl_read; recipient MUST set ttl_read=true
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	ttlMsgID := "m_r24_ttl_burn"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: ttlMsgID, ChannelID: chKey, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeImage, PayloadJSON: `{"ttl_seconds":10,"text":"secret photo"}`, CreatedAt: time.Now().UTC(),
	})
	ttlTGID := gw.idMap.MsgID(ttlMsgID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesReadMessageContentsRequest{ID: []int{ttlTGID}}); err != nil {
		t.Fatalf("sender ReadMessageContents: %v", err)
	}
	afterSender, _ := st.GetAuditMessage(ctx, ttlMsgID)
	var pmSender map[string]any
	_ = json.Unmarshal([]byte(afterSender.PayloadJSON), &pmSender)
	if burned, _ := pmSender["ttl_read"].(bool); burned {
		t.Fatalf("SRV-19 regression: sender self-burned ttl_read on own message!")
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{ttlTGID}}); err != nil {
		t.Fatalf("recipient ReadMessageContents: %v", err)
	}
	afterRecipient, _ := st.GetAuditMessage(ctx, ttlMsgID)
	var pmRecip map[string]any
	_ = json.Unmarshal([]byte(afterRecipient.PayloadJSON), &pmRecip)
	if burned, _ := pmRecip["ttl_read"].(bool); !burned {
		t.Fatalf("SRV-19 regression: recipient ReadMessageContents did not set ttl_read=true")
	}

	// [SRV-22] resolveAuthorizationBranding uses central 4.6.15 fallback and never mislabels web as desktop
	_, webApp, webVer, _ := resolveAuthorizationBranding(2496, "web", "Chrome macOS", "")
	if webApp != "发电报网页端" || webVer != models.ServerVersion {
		t.Fatalf("SRV-22 regression: web branding app=%q ver=%q want 发电报网页端/%s", webApp, webVer, models.ServerVersion)
	}
	_, webApp2, webVer2, _ := resolveAuthorizationBranding(2040, "macOS", "发电报网页端 (Safari)", "4.6.3")
	if webApp2 != "发电报网页端" || webVer2 != models.ServerVersion {
		t.Fatalf("SRV-22 regression: web device string mislabeled as %q ver=%q", webApp2, webVer2)
	}
}
