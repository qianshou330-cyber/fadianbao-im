package store

import (
	"context"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound4StoreParityAndDedupHealing(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	// 1. Folder FilterJSON persistence
	f := &models.Folder{
		ID:         "tgf_2",
		OwnerUID:   "u_alice",
		Name:       "工作群",
		FilterJSON: `{"groups":true,"exclude_muted":true,"color":3}`,
	}
	if err := st.CreateFolder(ctx, f); err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	folders, err := st.ListFolders(ctx, "u_alice")
	if err != nil || len(folders) != 1 || folders[0].FilterJSON != f.FilterJSON {
		t.Fatalf("expected FilterJSON preserved, got %+v err=%v", folders, err)
	}
	if err := st.UpdateFolderFilterJSON(ctx, "u_alice", "tgf_2", `{"contacts":true}`); err != nil {
		t.Fatalf("UpdateFolderFilterJSON: %v", err)
	}
	folders, _ = st.ListFolders(ctx, "u_alice")
	if folders[0].FilterJSON != `{"contacts":true}` {
		t.Fatalf("expected updated FilterJSON, got %q", folders[0].FilterJSON)
	}

	// 2. UpdateAuditMessagePayload updates payload WITHOUT marking message edited
	msg := &models.AuditMessage{
		MessageID:   "msg_voice_1",
		ChannelID:   "p:u_alice:u_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_alice",
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"m_v1"}`,
		CreatedAt:   time.Now(),
	}
	if err := st.SaveAuditMessage(ctx, msg); err != nil {
		t.Fatalf("SaveAuditMessage: %v", err)
	}
	if err := st.UpdateAuditMessagePayload(ctx, "msg_voice_1", `{"type":4,"file_id":"m_v1","transcription":"你好"}`); err != nil {
		t.Fatalf("UpdateAuditMessagePayload: %v", err)
	}
	gotMsg, err := st.GetAuditMessage(ctx, "msg_voice_1")
	if err != nil || gotMsg.IsEdited || gotMsg.PayloadJSON != `{"type":4,"file_id":"m_v1","transcription":"你好"}` {
		t.Fatalf("unexpected updated voice audit message: %+v err=%v", gotMsg, err)
	}

	// 3. SetStoryPinned toggles pinned flag cleanly
	story := &models.UserStory{
		StoryID:   "st_r4_1",
		UserUID:   "u_alice",
		MediaURL:  "/api/v1/media/m_1",
		MediaType: "photo",
		Caption:   "hello story",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	if err := st.CreateStory(ctx, story); err != nil {
		t.Fatalf("CreateStory: %v", err)
	}
	if err := st.SetStoryPinned(ctx, "u_alice", "st_r4_1", true); err != nil {
		t.Fatalf("SetStoryPinned: %v", err)
	}
	gotStory, _ := st.GetStory(ctx, "st_r4_1")
	if !gotStory.IsPinned {
		t.Fatalf("expected story IsPinned=true")
	}

	// 4. ChannelAdminLog append + newest-first pagination + query filter
	for _, ev := range []models.ChannelAdminLog{
		{GroupID: "g_1", ActorUID: "u_admin", Action: "change_title", PrevValue: "Old", NewValue: "NewGroup"},
		{GroupID: "g_1", ActorUID: "u_admin", Action: "delete_message", MessageID: "m_1", PrevValue: "spam text"},
		{GroupID: "g_1", ActorUID: "u_admin", Action: "kick", TargetUID: "u_bad"},
	} {
		e := ev
		if err := st.AppendChannelAdminLog(ctx, &e); err != nil {
			t.Fatalf("AppendChannelAdminLog: %v", err)
		}
		if e.ID <= 0 {
			t.Fatalf("expected positive admin log ID")
		}
	}
	allLogs, err := st.ListChannelAdminLogs(ctx, "g_1", "", 0, 0, 10)
	if err != nil || len(allLogs) != 3 {
		t.Fatalf("expected 3 admin logs, got %d err=%v", len(allLogs), err)
	}
	if allLogs[0].Action != "kick" || allLogs[2].Action != "change_title" {
		t.Fatalf("expected newest-first order, got %+v", allLogs)
	}
	filtered, _ := st.ListChannelAdminLogs(ctx, "g_1", "spam", 0, 0, 10)
	if len(filtered) != 1 || filtered[0].Action != "delete_message" {
		t.Fatalf("expected query filter match delete_message, got %+v", filtered)
	}
	paged, _ := st.ListChannelAdminLogs(ctx, "g_1", "", allLogs[0].ID, 0, 10)
	if len(paged) != 2 {
		t.Fatalf("expected maxID pagination to return 2 older items, got %d", len(paged))
	}

	// 5. Voice SHA-256 dedup healing replaces legacy poisoned image/jpeg index
	if err := st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:     "m_poison",
		Kind:       "file",
		FileName:   "file.jpg",
		MimeType:   "image/jpeg",
		SHA256:     "deadbeef01",
		StorageKey: "m_poison.jpg",
	}); err != nil {
		t.Fatalf("SaveMediaFile poisoned: %v", err)
	}
	if err := st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:     "m_clean_voice",
		Kind:       "voice",
		FileName:   "voice.ogg",
		MimeType:   "audio/ogg",
		SHA256:     "deadbeef01",
		StorageKey: "m_clean_voice.ogg",
	}); err != nil {
		t.Fatalf("SaveMediaFile clean voice: %v", err)
	}
	dedup, err := st.GetMediaFileBySHA256(ctx, "deadbeef01")
	if err != nil || dedup.FileID != "m_clean_voice" || dedup.MimeType != "audio/ogg" {
		t.Fatalf("expected healed audio/ogg dedup entry, got %+v err=%v", dedup, err)
	}
}
