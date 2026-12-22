package store

import (
	"context"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

// TestRound25_StoreStoryReindexAndHelpers verifies R25-SRV-23 story MTProto ID backfill,
// O(1) GetStoryViewer, and PredictGroupSuccessor.
func TestRound25_StoreStoryReindexAndHelpers(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Now().UTC()

	// Seed two stories and simulate legacy rows missing from mtproto_msg_ids
	for _, id := range []string{"st_legacy_1", "st_legacy_2"} {
		if err := st.CreateStory(ctx, &models.UserStory{
			StoryID:   id,
			UserUID:   "u_story_owner",
			MediaType: "photo",
			MediaURL:  "/api/v1/media/f_" + id,
			Privacy:   "everyone",
			CreatedAt: now,
			ExpiresAt: now.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("CreateStory %s: %v", id, err)
		}
	}
	st.mu.Lock()
	for _, id := range []string{"st_legacy_1", "st_legacy_2"} {
		if old := st.mtprotoMsgGoToTG[id]; old > 0 {
			delete(st.mtprotoMsgTGToGo, old)
		}
		delete(st.mtprotoMsgGoToTG, id)
	}
	st.mu.Unlock()

	missing, err := st.CountMissingMTProtoMsgIDs(ctx)
	if err != nil || missing != 2 {
		t.Fatalf("R25-SRV-23: expected 2 missing story MTProto IDs, got %d err=%v", missing, err)
	}
	reindexed, err := st.ReindexMissingMTProtoMsgIDs(ctx)
	if err != nil || reindexed != 2 {
		t.Fatalf("R25-SRV-23: expected 2 reindexed story MTProto IDs, got %d err=%v", reindexed, err)
	}
	if afterMissing, _ := st.CountMissingMTProtoMsgIDs(ctx); afterMissing != 0 {
		t.Fatalf("expected 0 missing after reindex, got %d", afterMissing)
	}
	for _, id := range []string{"st_legacy_1", "st_legacy_2"} {
		if tgID, err := st.LookupMTProtoMsgID(ctx, id); err != nil || tgID <= 0 {
			t.Fatalf("expected reindexed story %s to have valid TGMsgID, got %d err=%v", id, tgID, err)
		}
	}

	// Verify O(1) GetStoryViewer
	_ = st.MarkStoryViewed(ctx, "st_legacy_1", "u_viewer_1")
	_ = st.ReactStory(ctx, "st_legacy_1", "u_viewer_1", "🔥")
	v, ok, err := st.GetStoryViewer(ctx, "st_legacy_1", "u_viewer_1")
	if err != nil || !ok || v == nil || v.Reaction != "🔥" {
		t.Fatalf("R25-SRV-23: GetStoryViewer failed: v=%+v ok=%v err=%v", v, ok, err)
	}
	if _, okNone, _ := st.GetStoryViewer(ctx, "st_legacy_1", "u_viewer_absent"); okNone {
		t.Fatalf("expected GetStoryViewer=false for non-viewer")
	}

	// Verify PredictGroupSuccessor prefers earliest admin, then earliest member
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:    "g_succ_r25",
		Name:       "Successor Group",
		OwnerUID:   "u_own",
		MemberUIDs: []string{"u_own", "u_mem_early", "u_adm_late"},
		CreatedAt:  now,
	})
	_ = st.SetGroupAdmin(ctx, "g_succ_r25", "u_adm_late", "u_own", "admin", nil, "")
	succ, err := st.PredictGroupSuccessor(ctx, "g_succ_r25", "u_own")
	if err != nil || succ != "u_adm_late" {
		t.Fatalf("R25-SRV-24: expected admin successor u_adm_late, got %q err=%v", succ, err)
	}
}
