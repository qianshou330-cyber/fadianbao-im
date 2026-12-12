package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound3StorePhoneUniqueAndLookupReadOnly(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	u1 := &models.User{UID: "u_p1", Username: "alice", Phone: "+8613800138000", Role: "user"}
	if err := st.CreateUser(ctx, u1); err != nil {
		t.Fatalf("CreateUser u1 failed: %v", err)
	}
	u2 := &models.User{UID: "u_p2", Username: "bob", Phone: "+8613800138000", Role: "user"}
	if err := st.CreateUser(ctx, u2); err == nil {
		t.Fatalf("expected duplicate phone error on CreateUser, got nil")
	}

	// LookupMTProtoMsgID must be strictly read-only (returns 0, ErrNotFound for missing without allocating)
	if id, err := st.LookupMTProtoMsgID(ctx, "never_seen_msg"); !errors.Is(err, ErrNotFound) || id != 0 {
		t.Fatalf("expected (0, ErrNotFound) from LookupMTProtoMsgID, got (%d, %v)", id, err)
	}
	assigned, err := st.GetOrCreateMTProtoMsgID(ctx, "real_msg_1")
	if err != nil || assigned <= 0 {
		t.Fatalf("GetOrCreateMTProtoMsgID failed: id=%d err=%v", assigned, err)
	}
	if id, err := st.LookupMTProtoMsgID(ctx, "real_msg_1"); err != nil || id != assigned {
		t.Fatalf("LookupMTProtoMsgID after assign: got (%d, %v), want (%d, nil)", id, err, assigned)
	}
}

func TestRound3StoreSessionGovernanceAnd14DayTTL(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	// Round 9: 5 sessions with identical (uid, platform, device_name) must ALL stay active (no silent 3-device eviction!)
	for i := 1; i <= 5; i++ {
		err := st.CreateSession(ctx, &models.UserSession{
			SessionID:     fmt.Sprintf("sess_same_%d", i),
			UID:           "u_sess",
			Platform:      "iOS",
			DeviceName:    "iPhone 16 Pro",
			SystemVersion: "iOS 18.2",
			AppVersion:    "4.5.0",
			IPAddr:        "198.51.100.1",
			LastActiveAt:  time.Now(),
		})
		if err != nil {
			t.Fatalf("CreateSession %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
	}
	active, err := st.ListSessions(ctx, "u_sess")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(active) != 5 {
		t.Fatalf("expected all 5 same-device sessions to remain active in v4.5, got %d", len(active))
	}
	if active[0].SystemVersion != "iOS 18.2" || active[0].AppVersion != "4.5.0" {
		t.Fatalf("expected persisted SystemVersion/AppVersion, got %+v", active[0])
	}

	// Create a primary confirmed device + 55 unconfirmed devices:
	// primary confirmed device MUST never be evicted, while unconfirmed sessions cap at 50!
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_cap_primary",
		UID:          "u_cap",
		Platform:     "Desktop",
		DeviceName:   "Primary-Device",
		Unconfirmed:  false,
		LastActiveAt: time.Now(),
	})
	for i := 1; i <= 55; i++ {
		_ = st.CreateSession(ctx, &models.UserSession{
			SessionID:    fmt.Sprintf("sess_cap_%d", i),
			UID:          "u_cap",
			Platform:     "Desktop",
			DeviceName:   fmt.Sprintf("Device-%02d", i),
			Unconfirmed:  true,
			LastActiveAt: time.Now(),
		})
		time.Sleep(time.Millisecond)
	}
	capActive, _ := st.ListSessions(ctx, "u_cap")
	unconfirmedCount := 0
	primaryAlive := false
	for _, s := range capActive {
		if s.SessionID == "sess_cap_primary" {
			primaryAlive = true
		}
		if s.Unconfirmed {
			unconfirmedCount++
		}
	}
	if !primaryAlive {
		t.Fatalf("expected primary confirmed session to survive unconfirmed session cap eviction")
	}
	if unconfirmedCount > 50 {
		t.Fatalf("expected <=50 active unconfirmed sessions per user, got %d", unconfirmedCount)
	}

	// Inject a stale 366-day-old session: filtered by ListSessions and revoked by RevokeStaleSessions (365-day TTL)
	staleTS := time.Now().Add(-366 * 24 * time.Hour)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_stale",
		UID:          "u_stale",
		Platform:     "Android",
		DeviceName:   "Pixel 9",
		LastActiveAt: staleTS,
	})
	st.mu.Lock()
	st.sessions["sess_stale"].LastActiveAt = staleTS
	st.sessions["sess_stale"].CreatedAt = staleTS
	st.mu.Unlock()

	listed, _ := st.ListSessions(ctx, "u_stale")
	if len(listed) != 0 {
		t.Fatalf("expected 366-day stale session to be filtered out by ListSessions, got %d", len(listed))
	}
	revokedCount, err := st.RevokeStaleSessions(ctx, time.Now().Add(-365*24*time.Hour))
	if err != nil || revokedCount < 1 {
		t.Fatalf("expected RevokeStaleSessions >= 1, got count=%d err=%v", revokedCount, err)
	}
	revoked, _ := st.IsSessionRevoked(ctx, "sess_stale")
	if !revoked {
		t.Fatalf("expected sess_stale to be marked revoked")
	}
}

func TestRound3StoreRetentionCascadeChannelExclusionAndUnreferencedMedia(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_normal", Name: "Normal Group", Kind: models.GroupKindGroup, OwnerUID: "u1", MemberUIDs: []string{"u1"}})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_broadcast", Name: "Broadcast Channel", Kind: models.GroupKindChannel, OwnerUID: "u1", MemberUIDs: []string{"u1"}})

	oldTime := time.Now().Add(-5 * 24 * time.Hour)
	grpMsg := &models.AuditMessage{
		MessageID:   "m_grp_old",
		ChannelID:   "g_normal",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"f_old_orphan","text":"old group msg"}`,
		CreatedAt:   oldTime,
	}
	_ = st.SaveAuditMessage(ctx, grpMsg)
	tgIDGrp, _ := st.GetOrCreateMTProtoMsgID(ctx, "m_grp_old")
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{ChannelID: "g_normal", ChannelType: models.ChannelTypeGroup, MessageID: "m_grp_old", PinnedBy: "u1"})
	_, _ = st.ToggleReaction(ctx, "m_grp_old", "u1", "👍")
	_ = st.RecordMessageRead(ctx, "m_grp_old", "g_normal", models.ChannelTypeGroup, "u2")
	_ = st.CreatePoll(ctx, &models.Poll{PollID: "poll_old", MessageID: "m_grp_old", ChannelID: "g_normal", ChannelType: models.ChannelTypeGroup, Question: "Q"})

	chMsg := &models.AuditMessage{
		MessageID:   "m_chan_old",
		ChannelID:   "g_broadcast",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"f_kept_ref","text":"old broadcast post"}`,
		CreatedAt:   oldTime,
	}
	_ = st.SaveAuditMessage(ctx, chMsg)

	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_old_orphan", StorageKey: "orphan.jpg", CreatedAt: oldTime})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_kept_ref", StorageKey: "kept.jpg", CreatedAt: oldTime})
	st.mu.Lock()
	st.mediaFiles["f_old_orphan"].CreatedAt = oldTime
	st.mediaFiles["f_kept_ref"].CreatedAt = oldTime
	st.mu.Unlock()

	deleted, err := st.DeleteMessagesByRetention(ctx, time.Now(), 3, 30)
	if err != nil {
		t.Fatalf("DeleteMessagesByRetention failed: %v", err)
	}
	if len(deleted) != 1 || deleted[0].MessageID != "m_grp_old" {
		t.Fatalf("expected only m_grp_old deleted (broadcast channel excluded), got %+v", deleted)
	}
	if deleted[0].TGMsgID != tgIDGrp {
		t.Fatalf("expected pre-captured TGMsgID=%d on deleted AuditMessage, got %d", tgIDGrp, deleted[0].TGMsgID)
	}
	if remaining, _ := st.ListChannelMessagesKeyset(ctx, "g_normal", models.ChannelTypeGroup, nil, nil, 20); len(remaining) != 0 {
		t.Fatalf("expected msgsByChannel pruned for g_normal, still has %d", len(remaining))
	}
	if pins, _ := st.ListChannelPins(ctx, "g_normal", models.ChannelTypeGroup); len(pins) != 0 {
		t.Fatalf("expected pins cascade-deleted, got %d", len(pins))
	}
	if reacts, _ := st.GetReactions(ctx, "m_grp_old"); len(reacts) != 0 {
		t.Fatalf("expected reactions cascade-deleted, got %+v", reacts)
	}
	if _, err := st.GetPoll(ctx, "poll_old"); err == nil {
		t.Fatalf("expected poll_old cascade-deleted")
	}
	if survived, err := st.GetAuditMessage(ctx, "m_chan_old"); err != nil || survived == nil {
		t.Fatalf("broadcast channel post m_chan_old was wrongly deleted by group retention!")
	}

	removedMedia, err := st.DeleteUnreferencedMediaFiles(ctx, []string{"f_old_orphan", "f_kept_ref"})
	if err != nil {
		t.Fatalf("DeleteUnreferencedMediaFiles failed: %v", err)
	}
	if len(removedMedia) != 1 || removedMedia[0].FileID != "f_old_orphan" {
		t.Fatalf("expected only f_old_orphan removed, got %+v", removedMedia)
	}
	if kept, err := st.GetMediaFile(ctx, "f_kept_ref"); err != nil || kept == nil {
		t.Fatalf("referenced media f_kept_ref was wrongly deleted")
	}
}

func TestRound3StoreGranularBannedRightsAndReadStates(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	_ = st.CreateUser(ctx, &models.User{UID: "u_owner", Username: "owner"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_mem", Username: "member"})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g1", Name: "G1", OwnerUID: "u_owner", MemberUIDs: []string{"u_owner", "u_mem"}})

	future := time.Now().Add(time.Hour)
	if err := st.UpdateGroupMemberBannedRights(ctx, "g1", "u_mem", true, `{"send_messages":true,"send_stickers":true}`, &future); err != nil {
		t.Fatalf("UpdateGroupMemberBannedRights: %v", err)
	}
	if !st.IsGroupMemberMuted(ctx, "g1", "u_mem") {
		t.Fatalf("expected u_mem muted while banned_until in future")
	}
	info, err := st.GetGroupMemberInfo(ctx, "g1", "u_mem")
	if err != nil || info == nil || info.BannedRightsJSON == "" {
		t.Fatalf("GetGroupMemberInfo missing banned rights: %+v err=%v", info, err)
	}
	past := time.Now().Add(-time.Minute)
	_ = st.UpdateGroupMemberBannedRights(ctx, "g1", "u_mem", true, `{"send_messages":true}`, &past)
	if st.IsGroupMemberMuted(ctx, "g1", "u_mem") {
		t.Fatalf("expected expired banned_until to report unmuted")
	}

	updatedGrp, err := st.UpdateGroupDefaultBannedRights(ctx, "g1", false, `{"send_stickers":true}`)
	if err != nil || updatedGrp == nil || updatedGrp.DefaultBannedRightsJSON != `{"send_stickers":true}` {
		t.Fatalf("UpdateGroupDefaultBannedRights failed: %+v err=%v", updatedGrp, err)
	}

	_, _ = st.UpsertChannelReadState(ctx, "p:u_mem:u_owner", models.ChannelTypePerson, "u_owner", "m1", time.Now(), "u_mem")
	states, err := st.GetChannelReadStates(ctx, "p:u_mem:u_owner", models.ChannelTypePerson)
	if err != nil || len(states) != 1 || states["u_owner"].LastReadMsgID != "m1" {
		t.Fatalf("GetChannelReadStates failed: %+v err=%v", states, err)
	}
}
