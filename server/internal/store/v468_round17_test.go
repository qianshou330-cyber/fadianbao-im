package store

import (
	"context"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound17StoreStoryPrefsStickerOwnershipAndProtectedMedia(t *testing.T) {
	st := NewMemoryStore()
	ctx := context.Background()

	alice := &models.User{UID: "u_r17s_alice", Username: "r17s_alice", Nickname: "Alice", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_r17s_bob", Username: "r17s_bob", Nickname: "Bob", Role: models.RoleMember, Status: "active"}
	carol := &models.User{UID: "u_r17s_carol", Username: "r17s_carol", Nickname: "Carol", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, alice)
	_ = st.CreateUser(ctx, bob)
	_ = st.CreateUser(ctx, carol)
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")
	_ = st.AddFriend(ctx, alice.UID, carol.UID, "")
	_ = st.AddFriend(ctx, carol.UID, alice.UID, "")

	// 1. Default EnableScreenshotNotify=true and hot-toggle to false
	cfg, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if !models.EffectiveEnableScreenshotNotify(cfg) {
		t.Fatalf("expected EnableScreenshotNotify default true")
	}
	off := false
	cfg.EnableScreenshotNotify = &off
	if err := st.UpdateSettings(ctx, cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	cfg2, _ := st.GetSettings(ctx)
	if models.EffectiveEnableScreenshotNotify(cfg2) {
		t.Fatalf("expected EnableScreenshotNotify=false after update")
	}

	// 2. P0-SRV-4: StickerPack ownership enforcement & GetStickerPackByID
	if err := st.UpsertStickerPack(ctx, &models.StickerPack{PackID: "sp_r17_store", OwnerUID: alice.UID, Title: "Alice Pack"}); err != nil {
		t.Fatalf("UpsertStickerPack owner: %v", err)
	}
	if err := st.UpsertStickerPack(ctx, &models.StickerPack{PackID: "sp_r17_store", OwnerUID: bob.UID, Title: "Hijacked"}); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden on non-owner overwrite, got %v", err)
	}
	gotPack, err := st.GetStickerPackByID(ctx, "sp_r17_store")
	if err != nil || gotPack == nil || gotPack.OwnerUID != alice.UID || gotPack.Title != "Alice Pack" {
		t.Fatalf("unexpected GetStickerPackByID result: %+v err=%v", gotPack, err)
	}

	// 3. P1-SRV-3: GetChannelPref
	if err := st.UpsertChannelPref(ctx, models.ChannelPref{UserUID: alice.UID, ChannelID: bob.UID, ChannelType: models.ChannelTypePerson, ProtectContent: true, AutoDeleteTTLSec: 600}); err != nil {
		t.Fatalf("UpsertChannelPref: %v", err)
	}
	pref, ok, err := st.GetChannelPref(ctx, alice.UID, bob.UID, models.ChannelTypePerson)
	if err != nil || !ok || !pref.ProtectContent || pref.AutoDeleteTTLSec != 600 {
		t.Fatalf("unexpected GetChannelPref: ok=%v pref=%+v err=%v", ok, pref, err)
	}

	// 4. P0-SRV-1: IsMediaFileProtectedForUser
	grp := &models.Group{GroupID: "g_r17s_prot", Name: "Prot", OwnerUID: alice.UID, ProtectContent: true, MemberUIDs: []string{alice.UID, bob.UID}}
	_ = st.CreateGroup(ctx, grp)
	openGrp := &models.Group{GroupID: "g_r17s_open", Name: "Open", OwnerUID: alice.UID, ProtectContent: false, MemberUIDs: []string{alice.UID, bob.UID}}
	_ = st.CreateGroup(ctx, openGrp)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "fid_r17s_prot", UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg"})
	// Freshly uploaded (not yet referenced in any protected chat) -> NOT protected!
	if prot, err := st.IsMediaFileProtectedForUser(ctx, alice.UID, "fid_r17s_prot"); err != nil || prot {
		t.Fatalf("expected freshly uploaded media not protected, got prot=%v err=%v", prot, err)
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r17s_prot",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"fid_r17s_prot"}`,
		CreatedAt:   time.Now(),
	})
	if prot, err := st.IsMediaFileProtectedForUser(ctx, bob.UID, "fid_r17s_prot"); err != nil || !prot {
		t.Fatalf("expected protected=true for group member Bob, got prot=%v err=%v", prot, err)
	}
	// Once also sent in an unprotected group accessible to Bob, it has an unprotected ref -> protected=false!
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r17s_open",
		ChannelID:   openGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"fid_r17s_prot"}`,
		CreatedAt:   time.Now(),
	})
	if prot, err := st.IsMediaFileProtectedForUser(ctx, bob.UID, "fid_r17s_prot"); err != nil || prot {
		t.Fatalf("expected protected=false when file also exists in unprotected group, got prot=%v err=%v", prot, err)
	}

	// 5. UserStoryPreferences: close_friends, blocklist, hidden_owner_uids
	if _, err := st.SetUserStoryCloseFriends(ctx, alice.UID, []string{bob.UID}); err != nil {
		t.Fatalf("SetUserStoryCloseFriends: %v", err)
	}
	if _, err := st.SetUserStoryBlocklist(ctx, alice.UID, []string{carol.UID}); err != nil {
		t.Fatalf("SetUserStoryBlocklist: %v", err)
	}
	if _, err := st.SetUserStoryPeerHidden(ctx, bob.UID, alice.UID, true); err != nil {
		t.Fatalf("SetUserStoryPeerHidden(true): %v", err)
	}
	alicePrefs, err := st.GetUserStoryPreferences(ctx, alice.UID)
	if err != nil || len(alicePrefs.CloseFriendUIDs) != 1 || alicePrefs.CloseFriendUIDs[0] != bob.UID ||
		len(alicePrefs.BlocklistUIDs) != 1 || alicePrefs.BlocklistUIDs[0] != carol.UID {
		t.Fatalf("unexpected alice story prefs: %+v err=%v", alicePrefs, err)
	}
	bobPrefs, _ := st.GetUserStoryPreferences(ctx, bob.UID)
	if len(bobPrefs.HiddenOwnerUIDs) != 1 || bobPrefs.HiddenOwnerUIDs[0] != alice.UID {
		t.Fatalf("unexpected bob hidden prefs: %+v", bobPrefs)
	}

	// Story visibility with prefs: close_friends visible to Bob, blocked for Carol!
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r17s_cf",
		UserUID:   alice.UID,
		MediaURL:  "/api/v1/media/f1",
		MediaType: "photo",
		Privacy:   "close_friends",
		ExpiresAt: time.Now().UTC().Add(12 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r17s_pub",
		UserUID:   alice.UID,
		MediaURL:  "/api/v1/media/f2",
		MediaType: "photo",
		Privacy:   "everybody",
		ExpiresAt: time.Now().UTC().Add(12 * time.Hour),
	})
	bobStories, _ := st.ListUserStories(ctx, alice.UID, bob.UID, false)
	if len(bobStories) != 2 {
		t.Fatalf("expected Bob (close friend) to see 2 stories, got %d", len(bobStories))
	}
	carolStories, _ := st.ListUserStories(ctx, alice.UID, carol.UID, false)
	if len(carolStories) != 0 {
		t.Fatalf("expected Carol (in story blocklist) to see 0 stories, got %d", len(carolStories))
	}
	// Un-hide Alice for Bob
	if _, err := st.SetUserStoryPeerHidden(ctx, bob.UID, alice.UID, false); err != nil {
		t.Fatalf("SetUserStoryPeerHidden(false): %v", err)
	}
	bobPrefs2, _ := st.GetUserStoryPreferences(ctx, bob.UID)
	if len(bobPrefs2.HiddenOwnerUIDs) != 0 {
		t.Fatalf("expected empty hidden_owner_uids after un-hide, got %+v", bobPrefs2.HiddenOwnerUIDs)
	}
}
