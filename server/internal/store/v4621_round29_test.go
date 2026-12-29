package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/migrations"

	gotdsrp "github.com/gotd/td/crypto/srp"
)

func TestRound29_Migration028And70FeatureFlagsAndLegacyMerge(t *testing.T) {
	if models.ServerVersion != "4.6.22" || models.ServerVersionCode != 482 {
		t.Fatalf("expected 4.6.22 / 482, got %s / %d", models.ServerVersion, models.ServerVersionCode)
	}

	sql := migrations.V4621Round29BlogParityAndAISQL
	for _, clause := range []string{
		"CREATE TABLE IF NOT EXISTS group_welcome_messages",
		"ADD COLUMN IF NOT EXISTS custom_rank TEXT NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS allow_member_edit_rank BOOLEAN NOT NULL DEFAULT TRUE",
		"ADD COLUMN IF NOT EXISTS pending_creator_uid TEXT NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS pending_creator_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS voted_at TIMESTAMPTZ NOT NULL DEFAULT NOW()",
		"ADD COLUMN IF NOT EXISTS open_answers BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS shuffle_answers BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS revoting_disabled BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS hide_results_until_close BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS repeat_period_sec INT NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS silent BOOLEAN NOT NULL DEFAULT FALSE",
		"CREATE TABLE IF NOT EXISTS user_2fa_passwords",
		"CREATE TABLE IF NOT EXISTS ai_compose_tones",
		"CREATE TABLE IF NOT EXISTS ai_usage_daily",
		"CREATE TABLE IF NOT EXISTS group_call_messages",
		"CREATE TABLE IF NOT EXISTS ai_chat_styles",
	} {
		if !strings.Contains(sql, clause) {
			t.Fatalf("migration 028 missing clause: %q", clause)
		}
	}

	// Legacy 64-flag production JSON merged onto 70-flag defaults without clobbering existing keys.
	legacyJSON := `{"allow_send_image":false,"allow_cloud_drafts":false,"allow_custom_proxy":false}`
	merged := ApplySettingsKVMap(map[string]string{
		"features_json":      legacyJSON,
		"admin_bypass_flags": "true",
		"ai_api_url":         "https://llm.example.com/v1",
		"ai_api_key":         "sk-secret-key-1234",
		"ai_daily_limit":     "45",
		"ai_rpm_limit":       "8",
	})
	if merged.Features.AllowSendImage || merged.Features.AllowCloudDrafts {
		t.Fatalf("legacy false flags should be preserved, got img=%v drafts=%v", merged.Features.AllowSendImage, merged.Features.AllowCloudDrafts)
	}
	if !merged.Features.AllowWelcomeMessages || !merged.Features.AllowMemberTags || !merged.Features.AllowPollExtensions || !merged.Features.AllowRepeatScheduled || !merged.Features.AllowGroupCallComments {
		t.Fatalf("expected 5 new experience Round 29 flags to default true")
	}
	if merged.Features.AllowAITools {
		t.Fatalf("expected AllowAITools default false")
	}
	if merged.AIDailyLimit != 45 || merged.AIRPMLimit != 8 || !merged.AIAPIKeyConfigured {
		t.Fatalf("unexpected AI settings merge: daily=%d rpm=%d cfg=%v", merged.AIDailyLimit, merged.AIRPMLimit, merged.AIAPIKeyConfigured)
	}

	// Global non-bypass: superadmin MUST NOT bypass allow_ai_tools=false even when AdminBypassFlags=true!
	effAdmin := models.EffectiveFeatureFlagsForRole(merged, models.RoleSuperAdmin)
	if effAdmin.AllowAITools {
		t.Fatalf("SECURITY REGRESSION: superadmin bypassed global non-bypass allow_ai_tools=false!")
	}
	if !effAdmin.AllowSendImage {
		t.Fatalf("expected normal flag allow_send_image to respect AdminBypassFlags=true for superadmin")
	}
}

func TestRound29_TelegramSRP2FACryptographicParity(t *testing.T) {
	password := []byte("Fdb2FA#SuperSecret99!")
	clientSRP := gotdsrp.NewSRP(rand.Reader)

	salt1Server := []byte("01234567")
	salt2Server := []byte("0123456789abcdef")
	pBytes := models.TelegramSRPPrime()

	// 1. Client computes verifier v using official gotd/td/crypto/srp.NewHash (exact Telegram client algorithm)
	vHash, newSalt1, err := clientSRP.NewHash(password, gotdsrp.Input{
		Salt1: salt1Server,
		Salt2: salt2Server,
		G:     models.TelegramSRPG,
		P:     pBytes,
	})
	if err != nil {
		t.Fatalf("client SRP NewHash failed: %v", err)
	}
	validV, err := models.ValidateTelegramSRPVerifier(vHash)
	if err != nil {
		t.Fatalf("server ValidateTelegramSRPVerifier failed: %v", err)
	}
	pwRec := &models.User2FAPassword{
		UserUID:  "u_srp_owner",
		Salt1:    newSalt1,
		Salt2:    salt2Server,
		Verifier: validV,
		Hint:     "work",
		Enabled:  true,
	}

	// 2. REST plaintext verifier MUST match the verifier produced by MTProto client SRP NewHash!
	if !models.VerifyTelegramSRPPlaintextPassword(pwRec, string(password)) {
		t.Fatalf("REST plaintext verification failed against MTProto SRP NewHash verifier")
	}
	if models.VerifyTelegramSRPPlaintextPassword(pwRec, "") {
		t.Fatalf("REST plaintext verification accepted empty password!")
	}

	// 3. Server issues SRP challenge; client solves with gotd/td/crypto/srp.Hash; cross-user attempt MUST NOT consume victim's challenge!
	cache := models.NewSRPChallengeCache()
	srpID, srpB, err := cache.Issue(pwRec, 5*time.Minute)
	if err != nil {
		t.Fatalf("SRP Issue failed: %v", err)
	}
	var rndA [256]byte
	_, _ = rand.Read(rndA[:])
	ans, err := clientSRP.Hash(password, srpB, rndA[:], gotdsrp.Input{
		Salt1: pwRec.Salt1,
		Salt2: pwRec.Salt2,
		G:     models.TelegramSRPG,
		P:     pBytes,
	})
	if err != nil {
		t.Fatalf("client SRP Hash failed: %v", err)
	}
	// Cross-user DoS guard: wrong userUID MUST return false AND leave victim's challenge intact!
	if cache.VerifyAndConsume("u_attacker_other", srpID, pwRec, ans.A, ans.M1) {
		t.Fatalf("SECURITY REGRESSION: cross-user SRP proof accepted!")
	}
	if !cache.VerifyAndConsume(pwRec.UserUID, srpID, pwRec, ans.A, ans.M1) {
		t.Fatalf("SECURITY REGRESSION: attacker attempt consumed victim's active SRP challenge or valid proof rejected!")
	}
	// 4. Single-use consumption: replay of same srpID MUST fail!
	if cache.VerifyAndConsume(pwRec.UserUID, srpID, pwRec, ans.A, ans.M1) {
		t.Fatalf("SECURITY REGRESSION: SRP challenge replay succeeded!")
	}
	// 5. Tampered M1 proof MUST fail!
	srpID2, _, err := cache.Issue(pwRec, 5*time.Minute)
	if err != nil {
		t.Fatalf("SRP Issue 2 failed: %v", err)
	}
	badM1 := append([]byte(nil), ans.M1...)
	badM1[0] ^= 0xff
	if cache.VerifyAndConsume(pwRec.UserUID, srpID2, pwRec, ans.A, badM1) {
		t.Fatalf("SECURITY REGRESSION: tampered SRP M1 accepted!")
	}
	// 6. Per-user cap (4): issuing 5 active challenges evicts oldest while keeping latest 4.
	var issuedIDs []int64
	for i := 0; i < 5; i++ {
		id, _, iErr := cache.Issue(pwRec, 5*time.Minute)
		if iErr != nil {
			t.Fatalf("SRP Issue cap #%d failed: %v", i, iErr)
		}
		issuedIDs = append(issuedIDs, id)
	}
	if cache.VerifyAndConsume(pwRec.UserUID, issuedIDs[0], pwRec, ans.A, badM1) {
		t.Fatalf("expected oldest challenge beyond per-user cap 4 to be evicted")
	}
}

func TestRound29_MemoryStoreCRUDParity(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	u1 := &models.User{UID: "u1", Username: "alice", Nickname: "Alice", Role: models.RoleMember, Status: "active"}
	u2 := &models.User{UID: "u2", Username: "bob", Nickname: "Bob", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, u1)
	_ = st.CreateUser(ctx, u2)

	grp := &models.Group{GroupID: "g1", Name: "G1", Kind: models.GroupKindGroup, OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	gotG, _ := st.GetGroup(ctx, "g1")
	if !gotG.AllowMemberEditRank {
		t.Fatalf("expected new group AllowMemberEditRank=true by default")
	}

	// Welcome messages CRUD
	for i := 1; i <= 3; i++ {
		if err := st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
			GroupID: "g1", MsgSeq: i, PayloadJSON: `{"text":"hi"}`, CreatedBy: u1.UID,
		}); err != nil {
			t.Fatalf("UpsertGroupWelcomeMessage %d: %v", i, err)
		}
	}
	wms, _ := st.ListGroupWelcomeMessages(ctx, "g1")
	if len(wms) != 3 {
		t.Fatalf("expected 3 welcome messages, got %d", len(wms))
	}
	if err := st.DeleteGroupWelcomeMessage(ctx, "g1", 2); err != nil {
		t.Fatalf("DeleteGroupWelcomeMessage: %v", err)
	}
	_ = st.DeleteAllGroupWelcomeMessages(ctx, "g1")
	if wmsAfter, _ := st.ListGroupWelcomeMessages(ctx, "g1"); len(wmsAfter) != 0 {
		t.Fatalf("expected 0 welcome messages after delete all, got %d", len(wmsAfter))
	}

	// Member rank sync
	if err := st.SetGroupMemberRank(ctx, "g1", u2.UID, "核心开发"); err != nil {
		t.Fatalf("SetGroupMemberRank: %v", err)
	}
	mi, _ := st.GetGroupMemberInfo(ctx, "g1", u2.UID)
	if mi.CustomRank != "核心开发" || mi.CustomTitle != "核心开发" {
		t.Fatalf("expected synced CustomRank/CustomTitle, got %+v", mi)
	}

	// Super poll: AddOption, VotePoll (real voted_at + revoting disabled), DeleteOption
	poll := &models.Poll{
		PollID: "p1", MessageID: "m1", ChannelID: "g1", ChannelType: models.ChannelTypeGroup,
		CreatorUID: u1.UID, Question: "Lunch?", OpenAnswers: true, RevotingDisabled: true,
		Options: []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	_ = st.CreatePoll(ctx, poll)
	p2, err := st.AddPollOption(ctx, "p1", models.PollOption{Text: "C", AddedBy: u2.UID}, 12)
	if err != nil || len(p2.Options) != 3 {
		t.Fatalf("AddPollOption failed: err=%v len=%d", err, len(p2.Options))
	}
	if _, err := st.VotePoll(ctx, "p1", u2.UID, []int{2}); err != nil {
		t.Fatalf("VotePoll failed: %v", err)
	}
	if _, err := st.VotePoll(ctx, "p1", u2.UID, []int{0}); err != ErrPollRevoteNotAllowed {
		t.Fatalf("expected ErrPollRevoteNotAllowed when RevotingDisabled=true, got %v", err)
	}
	recs, err := st.ListPollVotes(ctx, "p1", nil)
	if err != nil || len(recs) != 1 || recs[0].VotedAt.IsZero() {
		t.Fatalf("expected 1 vote record with real VotedAt, got err=%v recs=%+v", err, recs)
	}
	p3, err := st.DeletePollOption(ctx, "p1", 2)
	if err != nil || len(p3.Options) != 2 {
		t.Fatalf("DeletePollOption failed: err=%v", err)
	}

	// AI tones + daily quota atomic check
	tone := &models.AIComposeTone{OwnerUID: u1.UID, Slug: "s1", Title: "Exec", Prompt: "Short"}
	if err := st.CreateAIComposeTone(ctx, tone); err != nil || tone.ID <= 0 {
		t.Fatalf("CreateAIComposeTone: %v", err)
	}
	for i := 1; i <= 2; i++ {
		cnt, allowed, err := st.IncrementAIUsageDaily(ctx, u1.UID, "2026-12-27", 2)
		if err != nil || !allowed || cnt != i {
			t.Fatalf("expected allowed %d, got cnt=%d allowed=%v err=%v", i, cnt, allowed, err)
		}
	}
	if cnt, allowed, _ := st.IncrementAIUsageDaily(ctx, u1.UID, "2026-12-27", 2); allowed || cnt != 2 {
		t.Fatalf("expected 3rd increment blocked at limit=2, got cnt=%d allowed=%v", cnt, allowed)
	}

	// Closed poll MUST reject DeletePollOption with ErrPollClosed!
	_, _ = st.AddPollOption(ctx, "p1", models.PollOption{Text: "D", AddedBy: u2.UID}, 12)
	if _, err := st.ClosePoll(ctx, "p1", u1.UID); err != nil {
		t.Fatalf("ClosePoll failed: %v", err)
	}
	if _, err := st.DeletePollOption(ctx, "p1", 3); err != ErrPollClosed {
		t.Fatalf("expected ErrPollClosed deleting option on closed poll, got %v", err)
	}

	// UpdateScheduledMessageOptions parity (send_at + repeat_period_sec + silent)
	sm := &models.ScheduledMessage{
		ID: "sm_r29_1", OwnerUID: u1.UID, ChannelID: "g1", ChannelType: models.ChannelTypeGroup,
		PayloadJSON: `{"type":1,"text":"orig"}`, SendAt: time.Now().Add(time.Hour), Status: "pending",
	}
	if err := st.CreateScheduledMessage(ctx, sm); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}
	newSend := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	rep := 604800
	sil := true
	updSM, err := st.UpdateScheduledMessageOptions(ctx, sm.ID, u1.UID, `{"type":1,"text":"upd","silent":true}`, &newSend, &rep, &sil)
	if err != nil || updSM.RepeatPeriodSec != 604800 || !updSM.Silent || !updSM.SendAt.Equal(newSend) {
		t.Fatalf("UpdateScheduledMessageOptions mismatch: err=%v sm=%+v", err, updSM)
	}

	// AI Chat Style dedicated table/map parity (zero system_settings touch!)
	if err := st.SetAIChatStyle(ctx, u1.UID, "2:g1", `{"proofread":true}`); err != nil {
		t.Fatalf("SetAIChatStyle: %v", err)
	}
	if gotStyle, err := st.GetAIChatStyle(ctx, u1.UID, "2:g1"); err != nil || gotStyle != `{"proofread":true}` {
		t.Fatalf("GetAIChatStyle mismatch: err=%v val=%q", err, gotStyle)
	}
	if err := st.SetAIChatStyle(ctx, u1.UID, "2:g1", ""); err != nil {
		t.Fatalf("SetAIChatStyle clear: %v", err)
	}
	if _, err := st.GetAIChatStyle(ctx, u1.UID, "2:g1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after clearing ai_chat_style, got %v", err)
	}

	// deepCopySystemSettings MUST deep-copy *bool AIFallbackToTranslate!
	sCopy1, _ := st.GetSettings(ctx)
	if sCopy1.AIFallbackToTranslate == nil || !*sCopy1.AIFallbackToTranslate {
		t.Fatalf("expected default AIFallbackToTranslate=true")
	}
	*sCopy1.AIFallbackToTranslate = false
	sCopy2, _ := st.GetSettings(ctx)
	if sCopy2.AIFallbackToTranslate == nil || !*sCopy2.AIFallbackToTranslate {
		t.Fatalf("SECURITY REGRESSION: mutating returned SystemSettings.AIFallbackToTranslate pointer corrupted store!")
	}
}

func TestRound29_R7_ClonePollParityAndNilMapHardening(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	// 1. Nil-map hardening: mergePollOptionMeta("null") & deletePollOptionMeta("null") MUST NOT panic or output "null".
	now := time.Now().UTC().Truncate(time.Second)
	merged := mergePollOptionMeta("null", 0, models.PollOption{
		AddedBy: "u_add", AddedAt: &now, LinkURL: "https://example.com/ok",
	})
	if merged == "null" || !strings.Contains(merged, `"0"`) || !strings.Contains(merged, `"https://example.com/ok"`) {
		t.Fatalf("mergePollOptionMeta(\"null\") produced unexpected JSON: %s", merged)
	}
	if deleted := deletePollOptionMeta("null", 0); deleted != "{}" {
		t.Fatalf("deletePollOptionMeta(\"null\") expected \"{}\", got %q", deleted)
	}

	// 2. CreatePoll with OptionMetaJSON="null" normalizes to "{}" so AddPollOption never panics;
	//    also verify MemoryStore deep-copies CloseDate & AddedAt pointers against caller mutation.
	origClose := now.Add(30 * time.Minute)
	origAdded := now.Add(-5 * time.Minute)
	nullMetaPoll := &models.Poll{
		PollID:         "poll_r7_nullmeta",
		MessageID:      "m_r7_nullmeta",
		ChannelID:      "g_r7_store",
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     "u_r7_1",
		Question:       "Null meta check?",
		OpenAnswers:    true,
		OptionMetaJSON: "null",
		CloseDate:      &origClose,
		Options: []models.PollOption{
			{Index: 0, Text: "Opt A", AddedBy: "u_r7_1", AddedAt: &origAdded},
			{Index: 1, Text: "Opt B"},
		},
	}
	if err := st.CreatePoll(ctx, nullMetaPoll); err != nil {
		t.Fatalf("CreatePoll(null meta): %v", err)
	}
	if nullMetaPoll.OptionMetaJSON != "{}" {
		t.Fatalf("expected CreatePoll to normalize \"null\" -> \"{}\", got %q", nullMetaPoll.OptionMetaJSON)
	}
	// Mutate caller pointers and verify MemoryStore stored copies are untouched.
	wantClose := origClose
	wantAdded := origAdded
	*nullMetaPoll.CloseDate = now.Add(-24 * time.Hour)
	*nullMetaPoll.Options[0].AddedAt = now.Add(-48 * time.Hour)
	loaded1, err := st.GetPoll(ctx, nullMetaPoll.PollID)
	if err != nil {
		t.Fatalf("GetPoll: %v", err)
	}
	if loaded1.CloseDate == nil || !loaded1.CloseDate.Equal(wantClose) {
		t.Fatalf("MemoryStore CloseDate pointer leaked on CreatePoll: got %v want %v", loaded1.CloseDate, wantClose)
	}
	if loaded1.Options[0].AddedAt == nil || !loaded1.Options[0].AddedAt.Equal(wantAdded) {
		t.Fatalf("MemoryStore AddedAt pointer leaked on CreatePoll: got %v want %v", loaded1.Options[0].AddedAt, wantAdded)
	}
	// Mutate GetPoll returned pointers and verify store still untouched.
	*loaded1.CloseDate = now.Add(-10 * time.Hour)
	*loaded1.Options[0].AddedAt = now.Add(-10 * time.Hour)
	loaded2, _ := st.GetPoll(ctx, nullMetaPoll.PollID)
	if !loaded2.CloseDate.Equal(wantClose) || !loaded2.Options[0].AddedAt.Equal(wantAdded) {
		t.Fatalf("MemoryStore pointer leaked on GetPoll: close=%v added=%v", loaded2.CloseDate, loaded2.Options[0].AddedAt)
	}
	// Force raw dirty "null" directly in MemoryStore map to simulate legacy DB row, then call AddPollOption -> ZERO panic!
	st.mu.Lock()
	st.polls[nullMetaPoll.PollID].OptionMetaJSON = "null"
	st.mu.Unlock()
	afterAdd, err := st.AddPollOption(ctx, nullMetaPoll.PollID, models.PollOption{
		Text: "Opt C", AddedBy: "u_r7_2", LinkURL: "https://example.com/c",
	}, 12)
	if err != nil {
		t.Fatalf("AddPollOption on dirty \"null\" OptionMetaJSON failed: %v", err)
	}
	if afterAdd.OptionMetaJSON == "null" || !strings.Contains(afterAdd.OptionMetaJSON, "https://example.com/c") {
		t.Fatalf("expected normalized OptionMetaJSON after AddPollOption, got %s", afterAdd.OptionMetaJSON)
	}

	// 3. SetGroupAllowMemberEditRank on DefaultBannedRightsJSON=="null" MUST NOT panic!
	grp := &models.Group{
		GroupID:                 "g_r7_nullbr",
		Name:                    "NullBR",
		OwnerUID:                "u_r7_1",
		MemberUIDs:              []string{"u_r7_1"},
		DefaultBannedRightsJSON: "null",
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	st.mu.Lock()
	st.groups[grp.GroupID].DefaultBannedRightsJSON = "null"
	st.mu.Unlock()
	if gOff, err := st.SetGroupAllowMemberEditRank(ctx, grp.GroupID, false); err != nil || gOff.AllowMemberEditRank || !strings.Contains(gOff.DefaultBannedRightsJSON, `"edit_rank":true`) {
		t.Fatalf("SetGroupAllowMemberEditRank(false) on null DefaultBannedRightsJSON failed: err=%v g=%+v", err, gOff)
	}
	st.mu.Lock()
	st.groups[grp.GroupID].DefaultBannedRightsJSON = "null"
	st.mu.Unlock()
	if gOn, err := st.SetGroupAllowMemberEditRank(ctx, grp.GroupID, true); err != nil || !gOn.AllowMemberEditRank || gOn.DefaultBannedRightsJSON != "" {
		t.Fatalf("SetGroupAllowMemberEditRank(true) on null DefaultBannedRightsJSON failed: err=%v g=%+v", err, gOn)
	}

	// 4. P1-3: ClonePollForDelivery after DeletePollOption(1) -> [0:"A", 2:"C-Correct", 3:"D-Other"]
	//    Verify OptionMetaJSON remapped cleanly to "1"/"2" (0 swap, 0 orphan "3"), applyPollOptionMeta
	//    PostgresStore reload matches MemoryStore 1:1, Quiz CorrectOption remapped 2 -> 1, AllowMultiple=false,
	//    and negative ClosePeriod clamped to 0.
	tC := now.Add(-2 * time.Minute)
	tD := now.Add(-1 * time.Minute)
	srcPoll := &models.Poll{
		PollID:         "poll_r7_shift_src",
		MessageID:      "m_r7_shift_src",
		ChannelID:      "g_r7_nullbr",
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     "u_r7_1",
		Question:       "Shift Quiz?",
		IsQuiz:         true,
		AllowMultiple:  true, // MUST be cleared to false for quiz!
		OpenAnswers:    true,
		CorrectOption:  2,
		CorrectAnswers: []int{2},
		ClosePeriod:    -60, // MUST be clamped to 0!
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 1, Text: "B-ToDelete"},
		},
	}
	if err := st.CreatePoll(ctx, srcPoll); err != nil {
		t.Fatalf("CreatePoll(shift_src): %v", err)
	}
	if _, err := st.AddPollOption(ctx, srcPoll.PollID, models.PollOption{
		Text: "C-Correct", AddedBy: "u_c", AddedAt: &tC, LinkURL: "https://c.example", MediaJSON: `{"kind":"photo"}`,
	}, 12); err != nil {
		t.Fatalf("AddPollOption(C): %v", err)
	}
	if _, err := st.AddPollOption(ctx, srcPoll.PollID, models.PollOption{
		Text: "D-Other", AddedBy: "u_d", AddedAt: &tD, LinkURL: "https://d.example",
	}, 12); err != nil {
		t.Fatalf("AddPollOption(D): %v", err)
	}
	afterDel, err := st.DeletePollOption(ctx, srcPoll.PollID, 1)
	if err != nil {
		t.Fatalf("DeletePollOption(1): %v", err)
	}
	// Inject extra custom key (entities) on index "2" to confirm extra keys are preserved across remap.
	var rawMeta map[string]map[string]any
	if err := json.Unmarshal([]byte(afterDel.OptionMetaJSON), &rawMeta); err != nil {
		t.Fatalf("unmarshal afterDel.OptionMetaJSON: %v", err)
	}
	rawMeta["2"]["entities"] = []map[string]any{{"type": "text_url", "url": "https://c.example/ent"}}
	bMeta, _ := json.Marshal(rawMeta)
	afterDel.OptionMetaJSON = string(bMeta)

	cloned := models.ClonePollForDelivery(afterDel, "poll_r7_shift_cloned", "m_r7_shift_cloned", "g_r7_nullbr", models.ChannelTypeGroup, "u_r7_1", now)
	if cloned.ClosePeriod != 0 {
		t.Fatalf("expected negative ClosePeriod clamped to 0, got %d", cloned.ClosePeriod)
	}
	if cloned.AllowMultiple {
		t.Fatalf("expected AllowMultiple=false on cloned quiz poll")
	}
	if cloned.CorrectOption != 1 || len(cloned.CorrectAnswers) != 1 || cloned.CorrectAnswers[0] != 1 {
		t.Fatalf("P1-3 REGRESSION: expected Quiz CorrectOption remapped 2->1, got CorrectOption=%d CorrectAnswers=%v", cloned.CorrectOption, cloned.CorrectAnswers)
	}
	var clonedMeta map[string]map[string]any
	if err := json.Unmarshal([]byte(cloned.OptionMetaJSON), &clonedMeta); err != nil {
		t.Fatalf("unmarshal cloned.OptionMetaJSON: %v", err)
	}
	if _, hasOrphan3 := clonedMeta["3"]; hasOrphan3 {
		t.Fatalf("P1-3 REGRESSION: orphan key \"3\" leaked in cloned OptionMetaJSON: %s", cloned.OptionMetaJSON)
	}
	if clonedMeta["1"]["link_url"] != "https://c.example" || clonedMeta["1"]["added_by"] != "u_c" || clonedMeta["1"]["entities"] == nil {
		t.Fatalf("P1-3 REGRESSION: option 1 metadata mismatch: %+v", clonedMeta["1"])
	}
	if clonedMeta["2"]["link_url"] != "https://d.example" || clonedMeta["2"]["added_by"] != "u_d" {
		t.Fatalf("P1-3 REGRESSION: option 2 metadata mismatch: %+v", clonedMeta["2"])
	}
	// Simulate PostgresStore.GetPoll reload (which populates only Index/Text from poll_options + applyPollOptionMeta).
	pgReload := &models.Poll{
		OptionMetaJSON: cloned.OptionMetaJSON,
		Options: []models.PollOption{
			{Index: 0, Text: cloned.Options[0].Text},
			{Index: 1, Text: cloned.Options[1].Text},
			{Index: 2, Text: cloned.Options[2].Text},
		},
	}
	applyPollOptionMeta(pgReload)
	if err := st.CreatePoll(ctx, cloned); err != nil {
		t.Fatalf("CreatePoll(cloned): %v", err)
	}
	memReload, err := st.GetPoll(ctx, cloned.PollID)
	if err != nil {
		t.Fatalf("GetPoll(cloned): %v", err)
	}
	for i := range pgReload.Options {
		if pgReload.Options[i].AddedBy != memReload.Options[i].AddedBy ||
			pgReload.Options[i].LinkURL != memReload.Options[i].LinkURL ||
			pgReload.Options[i].MediaJSON != memReload.Options[i].MediaJSON {
			t.Fatalf("P1-3 PostgresStore <-> MemoryStore parity mismatch at idx=%d: pg=%+v mem=%+v", i, pgReload.Options[i], memReload.Options[i])
		}
	}

	// 5. Deleted quiz CorrectOption remaps cleanly to -1 / nil; inline Option LinkURL/MediaJSON serialized into OptionMetaJSON.
	inlineSrc := &models.Poll{
		Question:       "Inline PG Parity?",
		IsQuiz:         true,
		CorrectOption:  1, // deleted option index not present in [0, 2]
		CorrectAnswers: []int{1},
		OptionMetaJSON: "",
		Options: []models.PollOption{
			{Index: 0, Text: "Alpha", LinkURL: "https://alpha.example", MediaJSON: `{"kind":"photo"}`},
			{Index: 2, Text: "Gamma"},
		},
	}
	inlineCloned := models.ClonePollForDelivery(inlineSrc, "poll_r7_inline", "m_r7_inline", "g_r7_nullbr", models.ChannelTypeGroup, "u_r7_1", now)
	if inlineCloned.CorrectOption != -1 || len(inlineCloned.CorrectAnswers) != 0 {
		t.Fatalf("expected deleted quiz answer to remap to -1/nil, got %d / %v", inlineCloned.CorrectOption, inlineCloned.CorrectAnswers)
	}
	pgInline := &models.Poll{
		OptionMetaJSON: inlineCloned.OptionMetaJSON,
		Options:        []models.PollOption{{Index: 0, Text: "Alpha"}, {Index: 1, Text: "Gamma"}},
	}
	applyPollOptionMeta(pgInline)
	if pgInline.Options[0].LinkURL != "https://alpha.example" || pgInline.Options[0].MediaJSON != `{"kind":"photo"}` {
		t.Fatalf("P1-3 inline option metadata dropped on Postgres reload: %+v", pgInline.Options[0])
	}
}

func TestRound29_R8_ClonePollExplicitIndexFallback(t *testing.T) {
	now := time.Now().UTC()

	// 1. Duplicate mixed indices ([0, 2, 2]) MUST fall back cleanly to sequential 0..n-1 without clobbering metadata or quiz mapping.
	dupSrc := &models.Poll{
		Question:       "Dup Indices?",
		IsQuiz:         true,
		CorrectOption:  1,
		CorrectAnswers: []int{1},
		OptionMetaJSON: `{"0":{"link_url":"https://a.example"},"1":{"link_url":"https://b.example"},"2":{"link_url":"https://c.example"}}`,
		Options: []models.PollOption{
			{Index: 0, Text: "Zero"},
			{Index: 2, Text: "DupOne"},
			{Index: 2, Text: "DupTwo"},
		},
	}
	dupCloned := models.ClonePollForDelivery(dupSrc, "poll_r8_dup", "m_r8_dup", "g_r8", models.ChannelTypeGroup, "u_r8", now)
	if len(dupCloned.Options) != 3 {
		t.Fatalf("expected 3 options, got %d", len(dupCloned.Options))
	}
	for i, want := range []string{"https://a.example", "https://b.example", "https://c.example"} {
		if dupCloned.Options[i].Index != i || dupCloned.Options[i].LinkURL != want {
			t.Fatalf("R8 P2-2 duplicate index fallback failed at idx=%d: got %+v want link=%s", i, dupCloned.Options[i], want)
		}
	}
	if dupCloned.CorrectOption != 1 || len(dupCloned.CorrectAnswers) != 1 || dupCloned.CorrectAnswers[0] != 1 {
		t.Fatalf("R8 P2-2 quiz mapping failed under duplicate index fallback: opt=%d ans=%v", dupCloned.CorrectOption, dupCloned.CorrectAnswers)
	}

	// 2. Negative index ([-1, 1]) MUST fall back cleanly to sequential 0..n-1.
	negSrc := &models.Poll{
		Question:       "Neg Indices?",
		OptionMetaJSON: `{"0":{"link_url":"https://first.example"},"1":{"link_url":"https://second.example"}}`,
		Options: []models.PollOption{
			{Index: -1, Text: "Neg"},
			{Index: 1, Text: "Pos"},
		},
	}
	negCloned := models.ClonePollForDelivery(negSrc, "poll_r8_neg", "m_r8_neg", "g_r8", models.ChannelTypeGroup, "u_r8", now)
	if len(negCloned.Options) != 2 || negCloned.Options[0].Index != 0 || negCloned.Options[0].LinkURL != "https://first.example" ||
		negCloned.Options[1].Index != 1 || negCloned.Options[1].LinkURL != "https://second.example" {
		t.Fatalf("R8 P2-2 negative index fallback failed: %+v", negCloned.Options)
	}

	// 3. Strictly distinct non-negative sparse indices ([0, 2, 3]) MUST still preserve explicit index remapping (0->0, 2->1, 3->2).
	sparseSrc := &models.Poll{
		Question:       "Sparse Distinct?",
		IsQuiz:         true,
		CorrectOption:  3,
		CorrectAnswers: []int{3},
		OptionMetaJSON: `{"0":{"link_url":"https://s0.example"},"2":{"link_url":"https://s2.example"},"3":{"link_url":"https://s3.example"}}`,
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 2, Text: "C"},
			{Index: 3, Text: "D"},
		},
	}
	sparseCloned := models.ClonePollForDelivery(sparseSrc, "poll_r8_sparse", "m_r8_sparse", "g_r8", models.ChannelTypeGroup, "u_r8", now)
	if sparseCloned.Options[1].LinkURL != "https://s2.example" || sparseCloned.Options[2].LinkURL != "https://s3.example" || sparseCloned.CorrectOption != 2 {
		t.Fatalf("R8 P2-2 distinct sparse remapping regressed: opts=%+v correct=%d", sparseCloned.Options, sparseCloned.CorrectOption)
	}
}

