package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound28_MarkMessageEditedLinkPreviewSyncAndUpdateAuditPayload(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	origLP := `{"url":"https://example.com/a","title":"A"}`
	origPayload := `{"type":1,"text":"see https://example.com/a","link_preview":{"url":"https://example.com/a","title":"A"}}`
	if err := st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:       "m_r28_lp_1",
		ChannelID:       "p:u1:u2",
		ChannelType:     models.ChannelTypePerson,
		FromUID:         "u1",
		MsgType:         models.MsgTypeText,
		PayloadJSON:     origPayload,
		LinkPreviewJSON: origLP,
	}); err != nil {
		t.Fatalf("SaveAuditMessage: %v", err)
	}

	// 1. UpdateAuditMessagePayload must update payload_json WITHOUT flipping is_edited (SRV-21).
	if err := st.UpdateAuditMessagePayload(ctx, "m_r28_lp_1", `{"type":1,"text":"burned","ttl_read":true}`); err != nil {
		t.Fatalf("UpdateAuditMessagePayload: %v", err)
	}
	afterSilent, err := st.GetAuditMessage(ctx, "m_r28_lp_1")
	if err != nil {
		t.Fatalf("GetAuditMessage after silent update: %v", err)
	}
	if afterSilent.IsEdited {
		t.Fatalf("SRV-21 regression: UpdateAuditMessagePayload flipped is_edited=true")
	}

	// 2. MarkMessageEdited with new link_preview updates LinkPreviewJSON (SRV-09).
	newPayload := `{"type":1,"text":"see https://example.com/b","link_preview":{"url":"https://example.com/b","title":"B"}}`
	if err := st.MarkMessageEdited(ctx, "m_r28_lp_1", newPayload, `[{"old_text":"a"}]`); err != nil {
		t.Fatalf("MarkMessageEdited(update lp): %v", err)
	}
	got, _ := st.GetAuditMessage(ctx, "m_r28_lp_1")
	if !got.IsEdited {
		t.Fatalf("expected IsEdited=true after MarkMessageEdited")
	}
	if got.LinkPreviewJSON == "" || got.LinkPreviewJSON == origLP {
		t.Fatalf("expected LinkPreviewJSON updated to new preview, got %q", got.LinkPreviewJSON)
	}

	// 3. MarkMessageEdited with link_preview removed clears LinkPreviewJSON.
	if err := st.MarkMessageEdited(ctx, "m_r28_lp_1", `{"type":1,"text":"plain text"}`, `[]`); err != nil {
		t.Fatalf("MarkMessageEdited(clear lp): %v", err)
	}
	got, _ = st.GetAuditMessage(ctx, "m_r28_lp_1")
	if got.LinkPreviewJSON != "" {
		t.Fatalf("expected LinkPreviewJSON cleared when link_preview absent, got %q", got.LinkPreviewJSON)
	}

	// 4. MarkMessageEdited with no_webpage=true clears LinkPreviewJSON even if stale link_preview key exists.
	if err := st.MarkMessageEdited(ctx, "m_r28_lp_1", `{"type":1,"text":"https://example.com/c","no_webpage":true,"link_preview":{"url":"https://example.com/c"}}`, `[]`); err != nil {
		t.Fatalf("MarkMessageEdited(no_webpage): %v", err)
	}
	got, _ = st.GetAuditMessage(ctx, "m_r28_lp_1")
	if got.LinkPreviewJSON != "" {
		t.Fatalf("expected LinkPreviewJSON cleared when no_webpage=true, got %q", got.LinkPreviewJSON)
	}
}

func TestRound28_ClaimScheduledMessageByIDConcurrentRace(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	sm := &models.ScheduledMessage{
		ID:          "sched_r28_race_1",
		OwnerUID:    "u_owner",
		ChannelID:   "u_peer",
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"hello scheduled"}`,
		SendAt:      time.Now().Add(-1 * time.Minute),
		Status:      "pending",
		CreatedAt:   time.Now(),
	}
	if err := st.CreateScheduledMessage(ctx, sm); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}

	// Wrong owner must not claim and must leave status pending.
	if claimed, err := st.ClaimScheduledMessageByID(ctx, "u_other", sm.ID); !errors.Is(err, ErrNotFound) || claimed != nil {
		t.Fatalf("expected ErrNotFound for wrong owner, got claimed=%+v err=%v", claimed, err)
	}

	// 16 concurrent goroutines racing to claim the same scheduled message: exactly 1 must win!
	const workers = 16
	var winners atomic.Int32
	var notFounds atomic.Int32
	var otherErrs atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			got, err := st.ClaimScheduledMessageByID(ctx, "u_owner", sm.ID)
			if err == nil && got != nil && got.Status == "sending" {
				winners.Add(1)
			} else if errors.Is(err, ErrNotFound) {
				notFounds.Add(1)
			} else {
				otherErrs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || notFounds.Load() != workers-1 || otherErrs.Load() != 0 {
		t.Fatalf("SRV-12 race violation: winners=%d notFounds=%d otherErrs=%d", winners.Load(), notFounds.Load(), otherErrs.Load())
	}

	// Background ClaimDueScheduledMessages must NOT re-claim a message already in "sending" status.
	due, err := st.ClaimDueScheduledMessages(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDueScheduledMessages: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("expected 0 due messages after atomic claim, got %d", len(due))
	}
}

func TestRound28_SetStoryPinnedClearsPinnedToTop(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	story := &models.UserStory{
		StoryID:   "st_r28_pin_1",
		UserUID:   "u_story_owner",
		MediaType: "image",
		MediaURL:  "/api/v1/media/f_story_1",
		IsPinned:  false,
		ExpiresAt: time.Now().Add(24 * time.Hour),
		CreatedAt: time.Now(),
	}
	if err := st.CreateStory(ctx, story); err != nil {
		t.Fatalf("CreateStory: %v", err)
	}
	if err := st.SetStoryPinned(ctx, story.UserUID, story.StoryID, true); err != nil {
		t.Fatalf("SetStoryPinned(true): %v", err)
	}
	if err := st.SetStoryPinnedToTop(ctx, story.UserUID, story.StoryID, true); err != nil {
		t.Fatalf("SetStoryPinnedToTop(true): %v", err)
	}
	got, err := st.GetStory(ctx, story.StoryID)
	if err != nil || !got.IsPinned || !got.IsPinnedToTop {
		t.Fatalf("expected pinned && pinned_to_top, got %+v err=%v", got, err)
	}
	topIDs, err := st.ListPinnedToTopStoryIDs(ctx, story.UserUID)
	if err != nil || len(topIDs) != 1 || topIDs[0] != story.StoryID {
		t.Fatalf("expected pinned_to_top=[%s], got %v err=%v", story.StoryID, topIDs, err)
	}

	// Unpinning must ALSO clear is_pinned_to_top (SRV-18).
	if err := st.SetStoryPinned(ctx, story.UserUID, story.StoryID, false); err != nil {
		t.Fatalf("SetStoryPinned(false): %v", err)
	}
	got, err = st.GetStory(ctx, story.StoryID)
	if err != nil || got.IsPinned || got.IsPinnedToTop {
		t.Fatalf("SRV-18 regression: expected IsPinned=false && IsPinnedToTop=false after unpin, got %+v err=%v", got, err)
	}
	topIDs, err = st.ListPinnedToTopStoryIDs(ctx, story.UserUID)
	if err != nil || len(topIDs) != 0 {
		t.Fatalf("expected empty pinned_to_top after unpin, got %v err=%v", topIDs, err)
	}
}

func TestRound28_IsMediaFileProtectedAny(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	// Seed protected & unprotected groups.
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_prot", Name: "Prot", OwnerUID: "u1", ProtectContent: true})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_open", Name: "Open", OwnerUID: "u1", ProtectContent: false})

	// 1. Unprotected group media -> false
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_open_grp",
		ChannelID:   "g_open",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_open_grp","url":"/api/v1/media/f_open_grp"}`,
	})
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_open_grp"); err != nil || prot {
		t.Fatalf("expected unprotected group file false, got prot=%v err=%v", prot, err)
	}

	// 2. Protected group media -> true
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_prot_grp",
		ChannelID:   "g_prot",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_prot_grp","url":"/api/v1/media/f_prot_grp"}`,
	})
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_prot_grp"); err != nil || !prot {
		t.Fatalf("expected protected group file true, got prot=%v err=%v", prot, err)
	}

	// 3. Protected 1v1 DM media -> true (even when only one side set protect_content)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_prot_dm",
		ChannelID:   "p:u1:u2",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_prot_dm","url":"/api/v1/media/f_prot_dm"}`,
	})
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_prot_dm"); err != nil || prot {
		t.Fatalf("expected unprotected DM file false before setting pref, got prot=%v err=%v", prot, err)
	}
	if err := st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:        "u2",
		ChannelID:      "u1",
		ChannelType:    models.ChannelTypePerson,
		ProtectContent: true,
	}); err != nil {
		t.Fatalf("UpsertChannelPref: %v", err)
	}
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_prot_dm"); err != nil || !prot {
		t.Fatalf("expected protected DM file true, got prot=%v err=%v", prot, err)
	}

	// 4. Story with NoForwards=true -> true; Story with NoForwards=false -> false
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:     "st_prot",
		UserUID:     "u1",
		MediaType:   "image",
		MediaFileID: "f_story_prot",
		ThumbFileID: "f_story_prot_thumb",
		MediaURL:    "/api/v1/media/f_story_prot",
		NoForwards:  true,
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:     "st_open",
		UserUID:     "u1",
		MediaType:   "image",
		MediaFileID: "f_story_open",
		MediaURL:    "/api/v1/media/f_story_open",
		NoForwards:  false,
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	})
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_story_prot"); err != nil || !prot {
		t.Fatalf("expected noforwards story media true, got prot=%v err=%v", prot, err)
	}
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_story_prot_thumb"); err != nil || !prot {
		t.Fatalf("expected noforwards story thumb true, got prot=%v err=%v", prot, err)
	}
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_story_open"); err != nil || prot {
		t.Fatalf("expected open story media false, got prot=%v err=%v", prot, err)
	}

	// 5. Public sticker pack item -> false
	_ = st.UpsertStickerPack(ctx, &models.StickerPack{
		PackID:   "sp_pub",
		OwnerUID: "u1",
		Title:    "Public Stickers",
		IsPublic: true,
		Items: []models.StickerItem{
			{ID: "f_pub_sticker", MediaURL: "/api/v1/media/f_pub_sticker"},
		},
	})
	if prot, err := st.IsMediaFileProtectedAny(ctx, "f_pub_sticker"); err != nil || prot {
		t.Fatalf("expected public sticker file false, got prot=%v err=%v", prot, err)
	}
}

func TestRound28_Iter3_IsMediaFileProtectedForUserPublicChannels(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_pub_prot",
		Name:             "VIP Public Channel",
		OwnerUID:         "u_owner",
		Kind:             models.GroupKindChannel,
		PublicUsername:   "vip_public_chan",
		PreHistoryHidden: false,
		ProtectContent:   true,
	})
	_ = st.AddGroupMembers(ctx, "ch_i3_pub_prot", []string{"u_owner", "u_bob"})
	_ = st.AddGroupBan(ctx, "ch_i3_pub_prot", "u_banned")

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_pub_open",
		Name:             "Open Public Channel",
		OwnerUID:         "u_owner",
		Kind:             models.GroupKindChannel,
		PublicUsername:   "open_public_chan",
		PreHistoryHidden: false,
		ProtectContent:   false,
	})
	_ = st.AddGroupMembers(ctx, "ch_i3_pub_open", []string{"u_owner"})

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:        "g_i3_priv_prot",
		Name:           "Private Protected",
		OwnerUID:       "u_owner",
		Kind:           models.GroupKindGroup,
		ProtectContent: true,
	})
	_ = st.AddGroupMembers(ctx, "g_i3_priv_prot", []string{"u_owner", "u_bob"})

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_pub_prot", ChannelID: "ch_i3_pub_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_owner", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_pub_prot","url":"/api/v1/media/f_i3_pub_prot"}`,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_pub_open", ChannelID: "ch_i3_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_owner", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_pub_open","url":"/api/v1/media/f_i3_pub_open"}`,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_priv_prot", ChannelID: "g_i3_priv_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_owner", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_priv_prot","url":"/api/v1/media/f_i3_priv_prot"}`,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_dual_p", ChannelID: "ch_i3_pub_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_owner", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_dual_pub"}`,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_dual_o", ChannelID: "ch_i3_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_owner", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_dual_pub"}`,
	})

	// 1. Non-member Carol on public ProtectContent=true channel -> CanAccess=true AND ProtectedForUser=true!
	if can, err := st.CanUserAccessMediaFile(ctx, "u_carol", "f_i3_pub_prot"); err != nil || !can {
		t.Fatalf("expected non-member Carol to access public channel media, got can=%v err=%v", can, err)
	}
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i3_pub_prot"); err != nil || !prot {
		t.Fatalf("Fix1: non-member Carol on public ProtectContent=true channel expected prot=true, got prot=%v err=%v", prot, err)
	}

	// 2. Left member Bob on public ProtectContent=true channel -> ProtectedForUser=true!
	_ = st.RemoveGroupMember(ctx, "ch_i3_pub_prot", "u_bob")
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i3_pub_prot"); err != nil || !prot {
		t.Fatalf("Fix1: left-member Bob on public ProtectContent=true channel expected prot=true, got prot=%v err=%v", prot, err)
	}

	// 3. Banned user on public ProtectContent=true channel -> CanAccess=false, ProtectedForUser=false
	if can, err := st.CanUserAccessMediaFile(ctx, "u_banned", "f_i3_pub_prot"); err != nil || can {
		t.Fatalf("expected banned user CanUserAccessMediaFile=false, got can=%v err=%v", can, err)
	}
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_banned", "f_i3_pub_prot"); err != nil || prot {
		t.Fatalf("expected banned user IsMediaFileProtectedForUser=false, got prot=%v err=%v", prot, err)
	}

	// 4. Non-member Carol on public unprotected channel -> ProtectedForUser=false
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i3_pub_open"); err != nil || prot {
		t.Fatalf("expected non-member Carol on public unprotected channel prot=false, got prot=%v err=%v", prot, err)
	}

	// 5. Dual-shared in both protected & unprotected public channels -> ProtectedForUser=false
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i3_dual_pub"); err != nil || prot {
		t.Fatalf("expected dual-shared public file prot=false, got prot=%v err=%v", prot, err)
	}

	// 6. Private protected group: non-member Carol -> false; member Bob -> true
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i3_priv_prot"); err != nil || prot {
		t.Fatalf("expected private non-member Carol prot=false, got prot=%v err=%v", prot, err)
	}
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i3_priv_prot"); err != nil || !prot {
		t.Fatalf("expected private member Bob prot=true, got prot=%v err=%v", prot, err)
	}
}

func TestRound28_Iter4_IsMediaFileProtectedForUser_VisibilityParity(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	for _, u := range []string{"u_alice", "u_bob", "u_carol"} {
		_ = st.CreateUser(ctx, &models.User{UID: u, Username: u, Nickname: u, Role: "user", Status: "active"})
	}
	// Live protected public channel (Carol is non-member) & live protected private group (Bob is member)
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "ch_i4_pub_prot", Name: "PubProt", OwnerUID: "u_alice",
		Kind: models.GroupKindChannel, PublicUsername: "i4_pub_prot",
		PreHistoryHidden: false, ProtectContent: true,
	})
	_ = st.AddGroupMembers(ctx, "ch_i4_pub_prot", []string{"u_alice"})

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "g_i4_priv_prot", Name: "PrivProt", OwnerUID: "u_alice",
		Kind: models.GroupKindGroup, ProtectContent: true,
	})
	_ = st.AddGroupMembers(ctx, "g_i4_priv_prot", []string{"u_alice", "u_bob"})

	// Unprotected public channel & unprotected pre_history_hidden group
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "ch_i4_pub_open", Name: "PubOpen", OwnerUID: "u_alice",
		Kind: models.GroupKindChannel, PublicUsername: "i4_pub_open",
		PreHistoryHidden: false, ProtectContent: false,
	})
	_ = st.AddGroupMembers(ctx, "ch_i4_pub_open", []string{"u_alice"})

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "g_i4_open_hidden_hist", Name: "OpenHiddenHist", OwnerUID: "u_alice",
		Kind: models.GroupKindGroup, PreHistoryHidden: true, ProtectContent: false,
	})
	_ = st.AddGroupMembers(ctx, "g_i4_open_hidden_hist", []string{"u_alice"})

	seedProtected := func(fid string) {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_alice", Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 64, StorageKey: fid + ".jpg", CreatedAt: time.Now(),
		})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: "m_prot_pub_" + fid, ChannelID: "ch_i4_pub_prot", ChannelType: models.ChannelTypeGroup,
			FromUID: "u_alice", MsgType: models.MsgTypeImage,
			PayloadJSON: `{"type":2,"file_id":"` + fid + `","url":"/api/v1/media/` + fid + `"}`,
			CreatedAt:   time.Now().Add(-5 * time.Minute),
		})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: "m_prot_priv_" + fid, ChannelID: "g_i4_priv_prot", ChannelType: models.ChannelTypeGroup,
			FromUID: "u_alice", MsgType: models.MsgTypeImage,
			PayloadJSON: `{"type":2,"file_id":"` + fid + `","url":"/api/v1/media/` + fid + `"}`,
			CreatedAt:   time.Now().Add(-5 * time.Minute),
		})
	}

	// 1. Recalled copy in unprotected public channel MUST NOT strip protect_content=true for Carol or Bob!
	seedProtected("f_i4_recalled")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_open_recalled", ChannelID: "ch_i4_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_alice", MsgType: models.MsgTypeImage, IsRecalled: true,
		PayloadJSON: `{"type":2,"file_id":"f_i4_recalled","url":"/api/v1/media/f_i4_recalled"}`,
		CreatedAt:   time.Now().Add(-4 * time.Minute),
	})
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i4_recalled"); err != nil || !prot {
		t.Fatalf("FixD recalled unprotected copy stripped protection for Carol: prot=%v err=%v", prot, err)
	}
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i4_recalled"); err != nil || !prot {
		t.Fatalf("FixD recalled unprotected copy stripped protection for Bob: prot=%v err=%v", prot, err)
	}

	// 2. Expired copy in unprotected public channel MUST NOT strip protect_content=true!
	seedProtected("f_i4_expired")
	past := time.Now().UTC().Add(-1 * time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_open_expired", ChannelID: "ch_i4_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_alice", MsgType: models.MsgTypeImage, ExpiresAt: &past,
		PayloadJSON: `{"type":2,"file_id":"f_i4_expired","url":"/api/v1/media/f_i4_expired"}`,
		CreatedAt:   time.Now().Add(-4 * time.Minute),
	})
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i4_expired"); err != nil || !prot {
		t.Fatalf("FixD expired unprotected copy stripped protection for Carol: prot=%v err=%v", prot, err)
	}

	// 3. User-hidden copy in unprotected DM MUST NOT strip protect_content=true for Bob!
	seedProtected("f_i4_hidden")
	dmKey := "p:u_alice:u_bob"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_dm_hidden", ChannelID: dmKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_alice", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i4_hidden","url":"/api/v1/media/f_i4_hidden"}`,
		CreatedAt:   time.Now().Add(-4 * time.Minute),
	})
	_ = st.HideMessageForUser(ctx, "u_bob", dmKey, "m_dm_hidden")
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i4_hidden"); err != nil || !prot {
		t.Fatalf("FixD user-hidden unprotected copy stripped protection for Bob: prot=%v err=%v", prot, err)
	}

	// 4. Cleared-watermark copy in unprotected DM MUST NOT strip protect_content=true for Bob!
	seedProtected("f_i4_cleared")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_dm_cleared", ChannelID: dmKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_alice", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i4_cleared","url":"/api/v1/media/f_i4_cleared"}`,
		CreatedAt:   time.Now().UTC().Add(-10 * time.Minute),
	})
	_ = st.SetUserChannelClearWatermark(ctx, "u_bob", dmKey, time.Now().UTC().Add(-5*time.Minute))
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i4_cleared"); err != nil || !prot {
		t.Fatalf("FixD cleared unprotected copy stripped protection for Bob: prot=%v err=%v", prot, err)
	}

	// 5. Pre-join copy in unprotected pre_history_hidden group MUST NOT strip protect_content=true for newly joined Bob!
	seedProtected("f_i4_prejoin")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_open_prejoin", ChannelID: "g_i4_open_hidden_hist", ChannelType: models.ChannelTypeGroup,
		FromUID: "u_alice", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i4_prejoin","url":"/api/v1/media/f_i4_prejoin"}`,
		CreatedAt:   time.Now().UTC().Add(-10 * time.Minute),
	})
	_ = st.AddGroupMembers(ctx, "g_i4_open_hidden_hist", []string{"u_bob"})
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i4_prejoin"); err != nil || !prot {
		t.Fatalf("FixD pre-join unprotected copy stripped protection for Bob: prot=%v err=%v", prot, err)
	}

	// 6. Positive control: anti-recall keep_with_notice + all_users makes recalled unprotected copy visible again!
	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	sys.AntiRecallPolicy = models.PolicyAllUsers
	_ = st.UpdateSettings(ctx, sys)
	if prot, err := st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i4_recalled"); err != nil || prot {
		t.Fatalf("FixD positive control anti-recall keep_with_notice+all_users expected prot=false, got prot=%v err=%v", prot, err)
	}

	// 7. Concurrent -race stress test on visibility mutation + IsMediaFileProtectedForUser.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = st.IsMediaFileProtectedForUser(ctx, "u_bob", "f_i4_hidden")
				_, _ = st.IsMediaFileProtectedForUser(ctx, "u_carol", "f_i4_expired")
				if idx%2 == 0 {
					_ = st.HideMessageForUser(ctx, "u_bob", dmKey, "m_dm_hidden")
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestRound28_Iter5_ExtractMediaFileIDFromStoreURL_QueryFragmentSmuggling(t *testing.T) {
	// 1. Unit cases: /api/v1/media/<fid> embedded in ?query or #fragment MUST return "".
	smuggled := []string{
		"/api/v1/gifs/builtin/laugh_wave.gif?/api/v1/media/f_secret_png",
		"/api/v1/gifs/builtin/laugh_wave.gif#/api/v1/media/f_secret_pdf",
		"https://evil.example/page?next=/api/v1/media/f_secret_png",
		"https://evil.example/page#/api/v1/media/f_secret_pdf",
		"?/api/v1/media/f_secret_png",
		"#/api/v1/media/f_secret_pdf",
	}
	for _, raw := range smuggled {
		if got := extractMediaFileIDFromStoreURL(raw); got != "" {
			t.Fatalf("Fix1: extractMediaFileIDFromStoreURL(%q) = %q, want empty", raw, got)
		}
	}

	// 2. Legitimate local & signed URLs MUST still extract exact <fid>.
	legit := map[string]string{
		"/api/v1/media/f_legit_1":                                      "f_legit_1",
		"/api/v1/media/f_legit_2?exp=1890000000&sig=abcdef":            "f_legit_2",
		"/api/v1/media/f_legit_3/m?exp=1890000000&sig=abcdef":          "f_legit_3",
		"https://im.example.com/api/v1/media/f_legit_4/poster#section": "f_legit_4",
	}
	for raw, want := range legit {
		if got := extractMediaFileIDFromStoreURL(raw); got != want {
			t.Fatalf("Fix1: extractMediaFileIDFromStoreURL(%q) = %q, want %q", raw, got, want)
		}
	}

	// 3. E2E MemoryStore CanUserAccessMediaFile: query/fragment smuggling MUST NOT grant access,
	// while signed /api/v1/media/<fid>?exp=...&sig=... MUST continue granting access.
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_i5_alice", Username: "i5_alice", Nickname: "Alice", Role: "user", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_i5_bob", Username: "i5_bob", Nickname: "Bob", Role: "user", Status: "active"})

	for _, fid := range []string{"f_i5_smug_q", "f_i5_smug_h", "f_i5_legit"} {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_i5_alice", Kind: "file", FileName: fid + ".bin",
			MimeType: "application/pdf", SizeBytes: 32, StorageKey: fid + ".bin", CreatedAt: time.Now(),
		})
	}
	dmKey := "p:u_i5_alice:u_i5_bob"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i5_smug_q", ChannelID: dmKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_i5_alice", MsgType: models.MsgTypeFile,
		PayloadJSON: `{"type":3,"thumb_url":"/api/v1/gifs/builtin/laugh_wave.gif?/api/v1/media/f_i5_smug_q"}`,
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i5_smug_h", ChannelID: dmKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_i5_alice", MsgType: models.MsgTypeFile,
		PayloadJSON: `{"type":3,"poster_url":"/api/v1/gifs/builtin/laugh_wave.gif#/api/v1/media/f_i5_smug_h"}`,
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i5_legit", ChannelID: dmKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_i5_alice", MsgType: models.MsgTypeFile,
		PayloadJSON: `{"type":3,"url":"/api/v1/media/f_i5_legit?exp=1890000000&sig=deadbeef"}`,
		CreatedAt:   time.Now(),
	})

	if can, err := st.CanUserAccessMediaFile(ctx, "u_i5_bob", "f_i5_smug_q"); err != nil || can {
		t.Fatalf("Fix1: query-smuggled /api/v1/media/ granted access! can=%v err=%v", can, err)
	}
	if can, err := st.CanUserAccessMediaFile(ctx, "u_i5_bob", "f_i5_smug_h"); err != nil || can {
		t.Fatalf("Fix1: fragment-smuggled /api/v1/media/ granted access! can=%v err=%v", can, err)
	}
	if can, err := st.CanUserAccessMediaFile(ctx, "u_i5_bob", "f_i5_legit"); err != nil || !can {
		t.Fatalf("Fix1: legitimate signed /api/v1/media/<fid>?exp=...&sig=... denied! can=%v err=%v", can, err)
	}
}
