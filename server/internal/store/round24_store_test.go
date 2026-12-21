package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/migrations"
)

func TestRound24_SRV01_ExpiredAndRetentionDeletePopulateTGMsgID(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	past := now.Add(-2 * time.Minute)
	msg1 := &models.AuditMessage{
		MessageID:   "msg_exp_1",
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u1",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"burn me"}`,
		ExpiresAt:   &past,
		CreatedAt:   now.Add(-5 * time.Minute),
	}
	if err := st.SaveAuditMessage(ctx, msg1); err != nil {
		t.Fatalf("SaveAuditMessage msg1: %v", err)
	}
	tgID1, err := st.GetOrCreateMTProtoMsgID(ctx, msg1.MessageID)
	if err != nil || tgID1 <= 0 {
		t.Fatalf("GetOrCreateMTProtoMsgID msg1: id=%d err=%v", tgID1, err)
	}

	deleted, err := st.DeleteExpiredMessages(ctx, now)
	if err != nil {
		t.Fatalf("DeleteExpiredMessages: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("expected 1 expired deleted msg, got %d", len(deleted))
	}
	if deleted[0].TGMsgID != tgID1 {
		t.Fatalf("SRV-01 regression: DeleteExpiredMessages returned TGMsgID=%d want %d", deleted[0].TGMsgID, tgID1)
	}

	// Retention delete for group messages must also pre-populate TGMsgID before cleanupDeletedMessages
	oldTime := now.Add(-10 * 24 * time.Hour)
	msg2 := &models.AuditMessage{
		MessageID:   "msg_ret_1",
		ChannelID:   "g_ret",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"old group msg"}`,
		CreatedAt:   oldTime,
	}
	if err := st.SaveAuditMessage(ctx, msg2); err != nil {
		t.Fatalf("SaveAuditMessage msg2: %v", err)
	}
	tgID2, err := st.GetOrCreateMTProtoMsgID(ctx, msg2.MessageID)
	if err != nil || tgID2 <= 0 {
		t.Fatalf("GetOrCreateMTProtoMsgID msg2: id=%d err=%v", tgID2, err)
	}
	retDeleted, err := st.DeleteMessagesByRetention(ctx, now, 3, 0)
	if err != nil {
		t.Fatalf("DeleteMessagesByRetention: %v", err)
	}
	if len(retDeleted) != 1 || retDeleted[0].TGMsgID != tgID2 {
		t.Fatalf("SRV-01 regression: DeleteMessagesByRetention returned %+v want TGMsgID=%d", retDeleted, tgID2)
	}
}

func TestRound24_SRV05_StoriesActiveVsPinnedAndMsgIDAlloc(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	_ = st.CreateUser(ctx, &models.User{UID: "u_owner", Username: "owner1", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_viewer", Username: "viewer1", Role: "user", Status: "active"})

	// Strategy 1A: preserve expired pinned story st_018a2761e303 in pinned/archive, NEVER leak into active feed!
	pinnedExpired := &models.UserStory{
		StoryID:   "st_018a2761e303",
		UserUID:   "u_owner",
		MediaType: "photo",
		Caption:   "historic pinned story",
		Privacy:   "everyone",
		IsPinned:  true,
		CreatedAt: now.Add(-48 * time.Hour),
		ExpiresAt: now.Add(-24 * time.Hour),
	}
	activeStory := &models.UserStory{
		StoryID:   "st_active_001",
		UserUID:   "u_owner",
		MediaType: "photo",
		Caption:   "fresh active story",
		Privacy:   "everyone",
		IsPinned:  false,
		CreatedAt: now.Add(-1 * time.Hour),
		ExpiresAt: now.Add(23 * time.Hour),
	}
	if err := st.CreateStory(ctx, pinnedExpired); err != nil {
		t.Fatalf("CreateStory pinnedExpired: %v", err)
	}
	if err := st.CreateStory(ctx, activeStory); err != nil {
		t.Fatalf("CreateStory activeStory: %v", err)
	}

	// Verify MTProto msg_id was allocated immediately on CreateStory
	tgID, err := st.LookupMTProtoMsgID(ctx, pinnedExpired.StoryID)
	if err != nil || tgID <= 0 {
		t.Fatalf("expected MTProto msg_id allocated on CreateStory, got id=%d err=%v", tgID, err)
	}

	// Active feed (includeExpired=false) MUST strictly exclude expired pinned story
	activeFeed, err := st.ListUserStories(ctx, "u_owner", "u_viewer", false)
	if err != nil {
		t.Fatalf("ListUserStories active: %v", err)
	}
	if len(activeFeed) != 1 || activeFeed[0].StoryID != "st_active_001" {
		t.Fatalf("SRV-05 regression: expired pinned story leaked into active feed: %+v", activeFeed)
	}

	// Dedicated pinned archive query MUST still return expired pinned story st_018a2761e303
	pinnedList, err := st.ListPinnedUserStories(ctx, "u_owner", "u_viewer")
	if err != nil {
		t.Fatalf("ListPinnedUserStories: %v", err)
	}
	if len(pinnedList) != 1 || pinnedList[0].StoryID != "st_018a2761e303" {
		t.Fatalf("SRV-05 regression: expected st_018a2761e303 in ListPinnedUserStories, got %+v", pinnedList)
	}

	// Full archive (includeExpired=true) returns both
	archiveList, err := st.ListUserStories(ctx, "u_owner", "u_owner", true)
	if err != nil || len(archiveList) != 2 {
		t.Fatalf("expected 2 stories in archive, got %d err=%v", len(archiveList), err)
	}
}

func TestRound24_SRV07_GroupAndBidirectionalDMHistoryTTL(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:    "g_ttl",
		Name:       "TTL Group",
		OwnerUID:   "u1",
		MemberUIDs: []string{"u1", "u2"},
	})

	ttlGroup := 86400
	if err := st.SetChannelThemeAndTTL(ctx, "u1", "g_ttl", models.ChannelTypeGroup, nil, &ttlGroup); err != nil {
		t.Fatalf("SetChannelThemeAndTTL group: %v", err)
	}
	grp, err := st.GetGroup(ctx, "g_ttl")
	if err != nil || grp == nil || grp.HistoryTTLSec != 86400 {
		t.Fatalf("SRV-07 regression: expected groups.HistoryTTLSec=86400, got %+v err=%v", grp, err)
	}

	// 1v1 DM must atomically update BOTH (u1, u2) and (u2, u1) setting BOTH HistoryTTLSec and AutoDeleteTTLSec
	ttlDM := 3600
	if err := st.SetChannelThemeAndTTL(ctx, "u1", "u2", models.ChannelTypePerson, nil, &ttlDM); err != nil {
		t.Fatalf("SetChannelThemeAndTTL DM: %v", err)
	}
	p1, _, _ := st.GetChannelPref(ctx, "u1", "u2", models.ChannelTypePerson)
	p2, _, _ := st.GetChannelPref(ctx, "u2", "u1", models.ChannelTypePerson)
	if p1.HistoryTTLSec != 3600 || p1.AutoDeleteTTLSec != 3600 || p2.HistoryTTLSec != 3600 || p2.AutoDeleteTTLSec != 3600 {
		t.Fatalf("SRV-07 regression: bidirectional DM TTL mismatch p1=%+v p2=%+v", p1, p2)
	}

	// Clearing TTL to 0 must clear BOTH rows & both columns
	zero := 0
	if err := st.SetChannelThemeAndTTL(ctx, "u2", "u1", models.ChannelTypePerson, nil, &zero); err != nil {
		t.Fatalf("SetChannelThemeAndTTL DM clear: %v", err)
	}
	p1, _, _ = st.GetChannelPref(ctx, "u1", "u2", models.ChannelTypePerson)
	p2, _, _ = st.GetChannelPref(ctx, "u2", "u1", models.ChannelTypePerson)
	if p1.HistoryTTLSec != 0 || p1.AutoDeleteTTLSec != 0 || p2.HistoryTTLSec != 0 || p2.AutoDeleteTTLSec != 0 {
		t.Fatalf("SRV-07 regression: bidirectional DM TTL clear mismatch p1=%+v p2=%+v", p1, p2)
	}
}

func TestRound24_SRV08_CanUserAccessMediaFileSecurityMatrix(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	_ = st.CreateUser(ctx, &models.User{UID: "u_alice", Username: "alice", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_bob", Username: "bob", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_late", Username: "latejoiner", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_outsider", Username: "outsider", Role: "user", Status: "active"})

	// 1. Recalled DM message media MUST be denied to non-uploader peer
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_recalled", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_recalled",
		ChannelID:   "p:u_alice:u_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_recalled"}`,
		CreatedAt:   now.Add(-10 * time.Minute),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_bob", "mf_recalled"); !ok {
		t.Fatalf("expected u_bob to access active DM media")
	}
	_ = st.MarkMessageRecalled(ctx, "m_recalled", "u_alice")
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_bob", "mf_recalled"); ok {
		t.Fatalf("SRV-08 regression: recalled message media still accessible to peer")
	}

	// 2. Expired message media MUST be denied
	expired := now.Add(-1 * time.Minute)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_expired", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_expired",
		ChannelID:   "p:u_alice:u_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_expired"}`,
		ExpiresAt:   &expired,
		CreatedAt:   now.Add(-5 * time.Minute),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_bob", "mf_expired"); ok {
		t.Fatalf("SRV-08 regression: expired message media still accessible")
	}

	// 3. Locally hidden message & cleared history watermark MUST deny media
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_hidden", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_hidden",
		ChannelID:   "p:u_alice:u_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_hidden"}`,
		CreatedAt:   now.Add(-4 * time.Minute),
	})
	_ = st.HideMessageForUser(ctx, "u_bob", "p:u_alice:u_bob", "m_hidden")
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_bob", "mf_hidden"); ok {
		t.Fatalf("SRV-08 regression: hidden message media still accessible")
	}

	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_cleared", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_cleared",
		ChannelID:   "p:u_alice:u_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_cleared"}`,
		CreatedAt:   now.Add(-3 * time.Minute),
	})
	_ = st.SetUserChannelClearWatermark(ctx, "u_bob", "p:u_alice:u_bob", now.Add(-1*time.Minute))
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_bob", "mf_cleared"); ok {
		t.Fatalf("SRV-08 regression: cleared-history message media still accessible")
	}

	// 4. Group pre_history_hidden blocks late joiner from pre-join media
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:          "g_prehist",
		Name:             "Private PreHist",
		OwnerUID:         "u_alice",
		MemberUIDs:       []string{"u_alice"},
		PreHistoryHidden: true,
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_prejoin", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_prejoin",
		ChannelID:   "g_prehist",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_prejoin"}`,
		CreatedAt:   now.Add(-20 * time.Minute),
	})
	_ = st.AddGroupMembers(ctx, "g_prehist", []string{"u_late"})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_late", "mf_prejoin"); ok {
		t.Fatalf("SRV-08 regression: pre_history_hidden late joiner accessed pre-join media")
	}

	// 5. Public channel media is accessible to non-banned non-member, denied if banned
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:        "g_pub",
		Name:           "Public News",
		Kind:           models.GroupKindChannel,
		PublicUsername: "public_news_ch",
		OwnerUID:       "u_alice",
		MemberUIDs:     []string{"u_alice"},
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "mf_pub", UploaderUID: "u_alice", MimeType: "image/jpeg"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_pub",
		ChannelID:   "g_pub",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"mf_pub"}`,
		CreatedAt:   now.Add(-2 * time.Minute),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_outsider", "mf_pub"); !ok {
		t.Fatalf("SRV-08 regression: non-banned user should preview public channel media")
	}
	_ = st.AddGroupBan(ctx, "g_pub", "u_outsider")
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_outsider", "mf_pub"); ok {
		t.Fatalf("SRV-08 regression: banned user must NOT access public channel media")
	}
}

func TestRound24_SRV09_SRV16_SRV17_SRV20_StoreHelpers(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	// SRV-09: FindGroupVideoAvatarByStaticFileID hits active group and historical service message
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:     "g_vid",
		Name:        "Video Avatar Group",
		OwnerUID:    "u1",
		MemberUIDs:  []string{"u1"},
		AvatarURL:   "/api/v1/media/mf_static_cur",
		VideoFileID: "mf_video_cur",
	})
	if got, err := st.FindGroupVideoAvatarByStaticFileID(ctx, "mf_static_cur"); err != nil || got != "mf_video_cur" {
		t.Fatalf("SRV-09 active group lookup: got=%q err=%v", got, err)
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_hist_vid",
		ChannelID:   "g_vid",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeService,
		PayloadJSON: `{"service_action":"chat_edit_photo","file_id":"mf_static_old","video_file_id":"mf_video_old"}`,
		CreatedAt:   now.Add(-1 * time.Hour),
	})
	if got, err := st.FindGroupVideoAvatarByStaticFileID(ctx, "mf_static_old"); err != nil || got != "mf_video_old" {
		t.Fatalf("SRV-09 historical service lookup: got=%q err=%v", got, err)
	}
	if got, err := st.FindGroupVideoAvatarByStaticFileID(ctx, "mf_nonexistent"); err != nil || got != "" {
		t.Fatalf("SRV-09 miss lookup: got=%q err=%v", got, err)
	}

	// SRV-16: CountUnsyncedMediaStorageKeyRefs only counts unsynced sibling rows
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f1", StorageKey: "shared.jpg", OSSSynced: true})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f2", StorageKey: "shared.jpg", OSSSynced: true})
	if cnt, err := st.CountUnsyncedMediaStorageKeyRefs(ctx, "shared.jpg", "f1"); err != nil || cnt != 0 {
		t.Fatalf("SRV-16 expected 0 unsynced refs when sibling is OSSSynced, got %d err=%v", cnt, err)
	}
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f3", StorageKey: "shared.jpg", OSSSynced: false})
	if cnt, err := st.CountUnsyncedMediaStorageKeyRefs(ctx, "shared.jpg", "f1"); err != nil || cnt != 1 {
		t.Fatalf("SRV-16 expected 1 unsynced ref, got %d err=%v", cnt, err)
	}

	// SRV-17: ListDialogs populates real DialogSummary.MuteUntil
	_ = st.CreateUser(ctx, &models.User{UID: "u1", Username: "user1", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u2", Username: "user2", Role: "user", Status: "active"})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_dlg",
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u2",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"hi"}`,
		CreatedAt:   now,
	})
	muteUntil := now.Add(2 * time.Hour).Truncate(time.Second)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:     "u1",
		ChannelID:   "u2",
		ChannelType: models.ChannelTypePerson,
		IsMuted:     true,
		MuteUntil:   &muteUntil,
	})
	dlgs, _, err := st.ListDialogs(ctx, "u1", false, "", 50)
	if err != nil {
		t.Fatalf("ListDialogs: %v", err)
	}
	foundMute := false
	for _, d := range dlgs {
		if d.ChannelID == "u2" && d.MuteUntil != nil && d.MuteUntil.Unix() == muteUntil.Unix() {
			foundMute = true
		}
	}
	if !foundMute {
		t.Fatalf("SRV-17 regression: DialogSummary.MuteUntil not populated in ListDialogs: %+v", dlgs)
	}

	// SRV-20: FindFirstMessageAfterDateForViewer skips recalled/expired/hidden/cleared messages
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_bydate_recalled",
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u2",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"recalled"}`,
		IsRecalled:  true,
		CreatedAt:   now.Add(1 * time.Minute),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_bydate_ok",
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u2",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"visible"}`,
		CreatedAt:   now.Add(2 * time.Minute),
	})
	gotMsg, err := st.FindFirstMessageAfterDateForViewer(ctx, "u1", "p:u1:u2", models.ChannelTypePerson, now.Add(30*time.Second))
	if err != nil || gotMsg == nil || gotMsg.MessageID != "m_bydate_ok" {
		t.Fatalf("SRV-20 regression: expected m_bydate_ok, got %+v err=%v", gotMsg, err)
	}
	// ClearChannelHistory cleans reactions/pins metadata
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		MessageID:   "m_bydate_ok",
		PinnedBy:    "u1",
		PinnedAt:    now,
	})
	if err := st.ClearChannelHistory(ctx, "p:u1:u2", models.ChannelTypePerson); err != nil {
		t.Fatalf("ClearChannelHistory: %v", err)
	}
	if pins, _ := st.ListChannelPins(ctx, "p:u1:u2", models.ChannelTypePerson); len(pins) != 0 {
		t.Fatalf("SRV-20 regression: pins survived ClearChannelHistory: %+v", pins)
	}
}

func TestRound24_SRV21_SafeHousekeepingStrategy2AAndMigration025(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	// Seed data that MUST be preserved (permanent auth key, fresh temp key, active session <30d, user, group, message, story)
	_ = st.CreateUser(ctx, &models.User{UID: "u_keep", Username: "keepme", Role: "user", Status: "active"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_keep", Name: "Keep", OwnerUID: "u_keep", MemberUIDs: []string{"u_keep"}})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_keep", ChannelID: "g_keep", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_keep", MsgType: models.MsgTypeText, PayloadJSON: `{"text":"keep forever"}`,
		CreatedAt: now.Add(-90 * 24 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID: "st_018a2761e303", UserUID: "u_keep", MediaType: "photo", IsPinned: true,
		CreatedAt: now.Add(-60 * 24 * time.Hour), ExpiresAt: now.Add(-59 * 24 * time.Hour),
	})

	expOld := now.Add(-48 * time.Hour)
	expFresh := now.Add(24 * time.Hour)
	_ = st.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{AuthKeyID: 1001, IsTemp: false, UserUID: "u_keep"})
	_ = st.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{AuthKeyID: 1002, IsTemp: true, UserUID: "u_keep", ExpiresAt: &expFresh})
	_ = st.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{AuthKeyID: 1003, IsTemp: true, UserUID: "u_keep", ExpiresAt: &expOld})

	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_active", UID: "u_keep", CreatedAt: now.Add(-10 * 24 * time.Hour), LastActiveAt: now.Add(-5 * 24 * time.Hour)})
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_revoked", UID: "u_keep", CreatedAt: now.Add(-2 * time.Hour), LastActiveAt: now.Add(-2 * time.Hour)})
	_ = st.RevokeSession(ctx, "u_keep", "sess_revoked")
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_stale", UID: "u_keep", CreatedAt: now.Add(-45 * 24 * time.Hour), LastActiveAt: now.Add(-35 * 24 * time.Hour)})

	st.mu.Lock()
	st.watchdogRuns = append(st.watchdogRuns,
		&models.WatchdogRun{ID: 1, Status: "ok", CreatedAt: now.Add(-20 * 24 * time.Hour)},
		&models.WatchdogRun{ID: 2, Status: "ok", CreatedAt: now.Add(-2 * 24 * time.Hour)},
	)
	st.mu.Unlock()

	res, err := st.RunSafeHousekeepingBatch(ctx, now, 100)
	if err != nil {
		t.Fatalf("RunSafeHousekeepingBatch: %v", err)
	}
	if res.PrunedTempAuthKeys != 1 || res.PrunedUserSessions != 2 || res.PrunedWatchdogRuns != 1 {
		t.Fatalf("SRV-21 unexpected housekeeping counts: %+v", res)
	}

	// Verify preserved records are completely untouched
	if k, err := st.GetMTProtoAuthKey(ctx, 1001); err != nil || k == nil {
		t.Fatalf("permanent auth key was erroneously pruned!")
	}
	if k, err := st.GetMTProtoAuthKey(ctx, 1002); err != nil || k == nil {
		t.Fatalf("fresh temp auth key was erroneously pruned!")
	}
	if k, _ := st.GetMTProtoAuthKey(ctx, 1003); k != nil {
		t.Fatalf("expired temp auth key was NOT pruned!")
	}
	sessions, _ := st.ListSessions(ctx, "u_keep")
	if len(sessions) != 1 || sessions[0].SessionID != "sess_active" {
		t.Fatalf("expected only sess_active preserved, got %+v", sessions)
	}
	if u, _ := st.GetUserByUID(ctx, "u_keep"); u == nil {
		t.Fatalf("user was touched by housekeeping!")
	}
	if g, _ := st.GetGroup(ctx, "g_keep"); g == nil {
		t.Fatalf("group was touched by housekeeping!")
	}
	if m, _ := st.GetAuditMessage(ctx, "m_keep"); m == nil {
		t.Fatalf("message was touched by housekeeping!")
	}
	if story, _ := st.GetStory(ctx, "st_018a2761e303"); story == nil {
		t.Fatalf("story st_018a2761e303 was touched by housekeeping!")
	}

	// Migration 025 SQL smoke checks (SRV-07, SRV-09, SRV-14, SRV-21)
	sql := migrations.V4615Round24TTLIndexesAndCleanupSQL
	for _, needle := range []string{
		"history_ttl_sec",
		"idx_groups_video_file_id",
		"idx_audit_dm_part2",
		"idx_audit_dm_part3",
		"split_part(channel_id, ':', 2)",
		"split_part(channel_id, ':', 3)",
		"mtproto_auth_keys",
		"expires_at",
	} {
		if !strings.Contains(sql, needle) {
			t.Fatalf("migration 025 missing expected clause %q", needle)
		}
	}
}
