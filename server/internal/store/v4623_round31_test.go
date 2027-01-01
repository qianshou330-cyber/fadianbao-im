package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode"

	"fadianbao/server/internal/models"
)

func buildNestedMediaJSONStringForStoreTest(layers int, inner map[string]any) string {
	b, _ := json.Marshal(inner)
	cur := string(b)
	for i := 0; i < layers; i++ {
		wrap, _ := json.Marshal(map[string]any{"media_json": cur})
		cur = string(wrap)
	}
	return cur
}

func TestRound31_SQLPreHistoryVisibleCondExcludesDepartedOwner(t *testing.T) {
	cond := sqlPreHistoryVisibleCond("$1")
	want := "OR (g.owner_uid = $1 AND COALESCE(g.pending_creator_uid, '') = '')"
	if !strings.Contains(cond, want) {
		t.Fatalf("SRV-R31-06 P1-2 REGRESSION: sqlPreHistoryVisibleCond missing pending_creator_uid guard:\n%s", cond)
	}
	if strings.Contains(cond, "OR g.owner_uid = $1\n") || strings.Contains(cond, "OR g.owner_uid = $1 ") {
		t.Fatalf("SRV-R31-06 P1-2 REGRESSION: sqlPreHistoryVisibleCond still contains bare OR g.owner_uid = $1:\n%s", cond)
	}
}

func TestRound31_MemoryStore_IsGroupMemberFallbackDepartedOwner(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_owner", Username: "owner_r31", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_bob", Username: "bob_r31", Status: "active"})
	grp := &models.Group{
		GroupID:    "g_r31_fallback",
		Name:       "Fallback Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_owner",
		MemberUIDs: []string{"u_owner", "u_bob"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, _, err := st.LeaveGroupWithSuccession(ctx, grp.GroupID, "u_owner"); err != nil {
		t.Fatalf("LeaveGroupWithSuccession: %v", err)
	}
	// Force nil groupMemberSet entry to exercise the fallback branch in MemoryStore.IsGroupMember.
	st.mu.Lock()
	delete(st.groupMemberSet, grp.GroupID)
	st.mu.Unlock()

	if st.IsGroupMember(ctx, grp.GroupID, "u_owner") {
		t.Fatalf("SRV-R31-06 P2-3 REGRESSION: departed owner must NOT satisfy IsGroupMember fallback during 7-day grace period")
	}
	if !st.IsGroupMember(ctx, grp.GroupID, "u_bob") {
		t.Fatalf("expected active member u_bob to satisfy IsGroupMember fallback")
	}
}

func TestRound31_CanUserAccessMediaFile_NoDepthResetOnNestedMediaJSON(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_alice", Username: "alice_nest", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_victim", Username: "victim_nest", Status: "active"})
	grp := &models.Group{
		GroupID:    "g_r31_nest",
		Name:       "Nest Test Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_alice",
		MemberUIDs: []string{"u_alice"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	for _, fid := range []string{"mf_nest_deep_welcome", "mf_nest_deep_poll_meta", "mf_nest_deep_poll_opt", "mf_nest_shallow_ok"} {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      fid,
			UploaderUID: "u_victim",
			Kind:        "image",
			FileName:    fid + ".jpg",
			MimeType:    "image/jpeg",
			SizeBytes:   32,
			StorageKey:  fid + ".jpg",
		})
	}

	// 1. Deeply nested (7 layers) media_json in group_welcome_messages MUST NOT reset depth and MUST NOT grant access.
	deepWelcome := buildNestedMediaJSONStringForStoreTest(7, map[string]any{"file_id": "mf_nest_deep_welcome"})
	shallowWelcome := `{"text":"hi","media":{"file_id":"mf_nest_shallow_ok"}}`
	if err := st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: grp.GroupID, MsgSeq: 1, PayloadJSON: deepWelcome, CreatedBy: "u_alice",
	}); err != nil {
		t.Fatalf("UpsertGroupWelcomeMessage(deep): %v", err)
	}
	if err := st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: grp.GroupID, MsgSeq: 2, PayloadJSON: shallowWelcome, CreatedBy: "u_alice",
	}); err != nil {
		t.Fatalf("UpsertGroupWelcomeMessage(shallow): %v", err)
	}

	// 2. Deeply nested (8 layers) media_json in polls.option_meta_json AND Poll.Options[0].MediaJSON MUST NOT grant access.
	deepPollMetaInner := buildNestedMediaJSONStringForStoreTest(8, map[string]any{"file_id": "mf_nest_deep_poll_meta"})
	deepPollMetaJSON, _ := json.Marshal(map[string]any{"0": map[string]any{"media_json": deepPollMetaInner}})
	deepPollOptJSON := buildNestedMediaJSONStringForStoreTest(8, map[string]any{"file_id": "mf_nest_deep_poll_opt"})
	if err := st.CreatePoll(ctx, &models.Poll{
		PollID:         "poll_r31_nest",
		MessageID:      "msg_poll_r31_nest",
		ChannelID:      grp.GroupID,
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     "u_alice",
		Question:       "Depth Test",
		OptionMetaJSON: string(deepPollMetaJSON),
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 1, Text: "B", MediaJSON: deepPollOptJSON},
		},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}

	for _, fid := range []string{"mf_nest_deep_welcome", "mf_nest_deep_poll_meta", "mf_nest_deep_poll_opt"} {
		ok, err := st.CanUserAccessMediaFile(ctx, "u_alice", fid)
		if err != nil {
			t.Fatalf("CanUserAccessMediaFile(%s): %v", fid, err)
		}
		if ok {
			t.Fatalf("SRV-R31-08 P0-1 REGRESSION: deeply nested media_json granted CanUserAccessMediaFile for %s (depth reset!)", fid)
		}
	}
	if ok, err := st.CanUserAccessMediaFile(ctx, "u_alice", "mf_nest_shallow_ok"); err != nil || !ok {
		t.Fatalf("expected shallow welcome media to remain accessible, got ok=%v err=%v", ok, err)
	}
}

func TestRound31_IsMediaFileProtectedAny_WelcomeAndPollMedia(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_p1", Username: "p1", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_p2", Username: "p2", Status: "active"})

	protGrp := &models.Group{
		GroupID:        "g_r31_prot_any",
		Name:           "Protected Group",
		Kind:           models.GroupKindGroup,
		OwnerUID:       "u_p1",
		MemberUIDs:     []string{"u_p1", "u_p2"},
		ProtectContent: true,
	}
	openGrp := &models.Group{
		GroupID:        "g_r31_open_any",
		Name:           "Open Group",
		Kind:           models.GroupKindGroup,
		OwnerUID:       "u_p1",
		MemberUIDs:     []string{"u_p1", "u_p2"},
		ProtectContent: false,
	}
	_ = st.CreateGroup(ctx, protGrp)
	_ = st.CreateGroup(ctx, openGrp)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:        "u_p1",
		ChannelID:      "u_p2",
		ChannelType:    models.ChannelTypePerson,
		ProtectContent: true,
	})

	_ = st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: protGrp.GroupID, MsgSeq: 1, PayloadJSON: `{"text":"secret welcome","media":{"file_id":"mf_prot_welcome"}}`, CreatedBy: "u_p1",
	})
	_ = st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: openGrp.GroupID, MsgSeq: 1, PayloadJSON: `{"text":"open welcome","media":{"file_id":"mf_open_welcome"}}`, CreatedBy: "u_p1",
	})
	_ = st.CreatePoll(ctx, &models.Poll{
		PollID:         "poll_prot_grp",
		MessageID:      "msg_poll_prot_grp",
		ChannelID:      protGrp.GroupID,
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     "u_p1",
		Question:       "Protected Group Poll",
		OptionMetaJSON: `{"0":{"media_json":"{\"file_id\":\"mf_prot_poll_meta\"}"}}`,
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 1, Text: "B", MediaJSON: `{"file_id":"mf_prot_poll_opt"}`},
		},
		CreatedAt: time.Now().UTC(),
	})
	_ = st.CreatePoll(ctx, &models.Poll{
		PollID:         "poll_prot_dm",
		MessageID:      "msg_poll_prot_dm",
		ChannelID:      "p:u_p1:u_p2",
		ChannelType:    models.ChannelTypePerson,
		CreatorUID:     "u_p1",
		Question:       "Protected DM Poll",
		OptionMetaJSON: `{"0":{"media_json":"{\"file_id\":\"mf_prot_dm_poll\"}"}}`,
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 1, Text: "B"},
		},
		CreatedAt: time.Now().UTC(),
	})
	_ = st.CreatePoll(ctx, &models.Poll{
		PollID:         "poll_open_grp",
		MessageID:      "msg_poll_open_grp",
		ChannelID:      openGrp.GroupID,
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     "u_p1",
		Question:       "Open Group Poll",
		OptionMetaJSON: `{"0":{"media_json":"{\"file_id\":\"mf_open_poll\"}"}}`,
		Options: []models.PollOption{
			{Index: 0, Text: "A"},
			{Index: 1, Text: "B"},
		},
		CreatedAt: time.Now().UTC(),
	})

	for _, fid := range []string{"mf_prot_welcome", "mf_prot_poll_meta", "mf_prot_poll_opt", "mf_prot_dm_poll"} {
		prot, err := st.IsMediaFileProtectedAny(ctx, fid)
		if err != nil || !prot {
			t.Fatalf("SRV-R31-08 P2-1 REGRESSION: expected IsMediaFileProtectedAny(%s)=true, got prot=%v err=%v", fid, prot, err)
		}
	}
	for _, fid := range []string{"mf_open_welcome", "mf_open_poll"} {
		prot, err := st.IsMediaFileProtectedAny(ctx, fid)
		if err != nil || prot {
			t.Fatalf("expected IsMediaFileProtectedAny(%s)=false for unprotected group, got prot=%v err=%v", fid, prot, err)
		}
	}
}

func TestRound31_R3_ExtractMediaFileIDFromStoreURL_StrictAnchored(t *testing.T) {
	rejected := []string{
		"https://x.invalid/prefix/api/v1/media/mf_victim_1",
		"/prefix/api/v1/media/mf_victim_1",
		"https://x.invalid/api/v1/media/mf_victim_2/bogus",
		"/api/v1/media/mf_victim_2/bogus",
		"/api/v1/media/mf_victim_3/a/b",
		"/api/v1/media/../mf_victim_4",
		"/api/v1/media/mf_victim_4/..",
		"/api/v1/media/%2e%2e/mf_victim_4",
		"https://x.invalid/api/v1/media/mf_victim_5\\foo",
		"/API/V1/MEDIA/mf_victim_6",
		"//evil.example/api/v1/media/mf_victim_7",
		"javascript://x.invalid/api/v1/media/mf_victim_8",
		"/api/v1/media/mf_victim_9\x00",
		"/api/v1/media//mf_victim_10",
		"/api/v1/media/.",
		"/oss-media/media/2027/01/mf_victim_oss.jpg",
	}
	for _, raw := range rejected {
		if got := extractMediaFileIDFromStoreURL(raw); got != "" {
			t.Fatalf("P0-R2-2 REGRESSION: extractMediaFileIDFromStoreURL(%q) = %q, want empty", raw, got)
		}
	}

	valid := map[string]string{
		"/api/v1/media/mf_ok_1":                                 "mf_ok_1",
		"/api/v1/media/mf_ok_2/thumb":                           "mf_ok_2",
		"/api/v1/media/mf_ok_3/m?exp=1700000000&sig=abcdef0123": "mf_ok_3",
		"https://cdn.example/api/v1/media/mf_ok_4?exp=1&sig=x":  "mf_ok_4",
		"https://cdn.example/api/v1/media/mf_ok_5/poster":       "mf_ok_5",
		"HTTPS://cdn.example/api/v1/media/mf_ok_6/orig":         "mf_ok_6",
	}
	for raw, want := range valid {
		if got := extractMediaFileIDFromStoreURL(raw); got != want {
			t.Fatalf("extractMediaFileIDFromStoreURL(%q) = %q, want %q", raw, got, want)
		}
	}

	// Defense-in-depth: polluted prefixed/bogus-variant URLs stored in poll option_meta_json
	// MUST NOT grant CanUserAccessMediaFile.
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_r3_alice", Username: "r3_alice", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_r3_bob", Username: "r3_bob", Status: "active"})
	grp := &models.Group{
		GroupID: "g_r3_url_did", Name: "URL DID Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r3_alice", MemberUIDs: []string{"u_r3_alice"},
	}
	_ = st.CreateGroup(ctx, grp)
	for _, fid := range []string{"mf_r3_did_prefix", "mf_r3_did_bogus"} {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_r3_bob", Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 16, StorageKey: fid + ".jpg",
		})
	}
	_ = st.CreatePoll(ctx, &models.Poll{
		PollID: "poll_r3_did", MessageID: "msg_poll_r3_did", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: "u_r3_alice", Question: "DID",
		OptionMetaJSON: `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/media/mf_r3_did_prefix\"}"},"1":{"media_json":"{\"url\":\"https://x.invalid/api/v1/media/mf_r3_did_bogus/bogus\"}"}}`,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		CreatedAt:      time.Now().UTC(),
	})
	for _, fid := range []string{"mf_r3_did_prefix", "mf_r3_did_bogus"} {
		if ok, err := st.CanUserAccessMediaFile(ctx, "u_r3_alice", fid); err != nil || ok {
			t.Fatalf("P0-R2-2 REGRESSION: polluted URL in poll granted CanUserAccessMediaFile(%s): ok=%v err=%v", fid, ok, err)
		}
	}
}

func TestRound31_R4_Store_LiteralEscapedPathAndStrictOptionMetaNoCanonicalize(t *testing.T) {
	// 1. Exhaustive mathematical proof across all 1,114,112 Unicode code points:
	// FoldJSONKeyASCII matches strings.EqualFold / encoding/json equalFoldRight 1:1 for every ASCII letter.
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		rs := string(r)
		got := models.FoldJSONKeyASCII(rs)
		for a := rune('a'); a <= 'z'; a++ {
			as := string(a)
			wantMatch := strings.EqualFold(rs, as)
			gotMatch := got == as
			if wantMatch != gotMatch {
				t.Fatalf("P0-R3-1 REGRESSION: FoldJSONKeyASCII(U+%04X)=%q match(%q)=%v, want %v", r, got, as, gotMatch, wantMatch)
			}
		}
	}
	if got := models.FoldJSONKeyASCII("media_j\u017fon"); got != "media_json" {
		t.Fatalf("FoldJSONKeyASCII(media_j\\u017fon) = %q, want media_json", got)
	}
	if got := models.FoldJSONKeyASCII("lin\u212a_preview"); got != "link_preview" {
		t.Fatalf("FoldJSONKeyASCII(lin\\u212a_preview) = %q, want link_preview", got)
	}

	// 2. DetectLocalMediaURLMarkers must NEVER be blinded by ?x=%ZZ / #%ZZ query/fragment poisoning.
	for _, tc := range []struct {
		raw       string
		wantMedia bool
		wantOSS   bool
	}{
		{"/api/v1/%6dedia/mf_1?x=%ZZ", true, false},
		{"https://x.invalid/api/v1/%6dedia/mf_1?x=%ZZ", true, false},
		{"https://x.invalid/prefix/api/v1/%6dedia/mf_1?x=%ZZ", true, false},
		{"/api/v1/%256dedia/mf_1#%ZZ", true, false},
		{"/oss-%6dedia/media/2027/01/secret.jpg?x=%ZZ", false, true},
		{"/oss-%256dedia/media/2027/01/secret.jpg#%ZZ", false, true},
		{"https://x.invalid/api/v1/media/mf_1?next=/oss-%6dedia/k.jpg&x=%ZZ", true, true},
		{"https://example.com/search?q=100%off&x=%ZZ", false, false},
		{"/api/v1/media/mf_1?exp=1&sig=ok", true, false},
		{"/oss-media/media/2027/01/100%25.jpg", false, true},
	} {
		gotM, gotO, _ := models.DetectLocalMediaURLMarkers(tc.raw)
		if gotM != tc.wantMedia || gotO != tc.wantOSS {
			t.Fatalf("P0-R3-2 REGRESSION: DetectLocalMediaURLMarkers(%q) = (media=%v, oss=%v), want (%v, %v)",
				tc.raw, gotM, gotO, tc.wantMedia, tc.wantOSS)
		}
	}

	// 3. Literal EscapedPath prefix anchor in extractMediaFileIDFromStoreURL.
	for _, bad := range []string{
		"/api/v1/%6dedia/mf_1?x=%ZZ",
		"https://x.invalid/api/v1/%6dedia/mf_1?x=%ZZ",
		"/api/v1/%6dedia/mf_1/thumb?%",
		"/%61pi/v1/media/mf_1?x=%ZZ",
		"/api/v1/%256dedia/mf_1?x=%ZZ",
		"/api/v1/%6DedIa/mf_1",
	} {
		if got := extractMediaFileIDFromStoreURL(bad); got != "" {
			t.Fatalf("P0-R3-2 REGRESSION: extractMediaFileIDFromStoreURL(%q) = %q, want empty", bad, got)
		}
	}
	if got := extractMediaFileIDFromStoreURL("/api/v1/media/mf_1?exp=1&sig=x"); got != "mf_1" {
		t.Fatalf("valid /api/v1/media/mf_1?exp=1&sig=x got %q, want mf_1", got)
	}
	if got := extractMediaFileIDFromStoreURL("https://cdn.example/api/v1/media/mf_1/thumb?exp=1&sig=x"); got != "mf_1" {
		t.Fatalf("valid https thumb URL got %q, want mf_1", got)
	}

	// 4. Store-layer defense-in-depth: applyPollOptionMeta / mergePollOptionMeta / deletePollOptionMeta
	// MUST ignore "media_j\u017fon" and "Media_Json" and NEVER canonicalize them to "media_json".
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_r4_alice", Username: "r4_alice", Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_r4_victim", Username: "r4_victim", Status: "active"})
	grp := &models.Group{
		GroupID: "g_r4_strict_meta", Name: "R4 Strict Meta", Kind: models.GroupKindGroup,
		OwnerUID: "u_r4_alice", MemberUIDs: []string{"u_r4_alice"},
	}
	_ = st.CreateGroup(ctx, grp)
	for _, fid := range []string{"mf_r4_longs", "mf_r4_mixed", "mf_r4_valid_lower"} {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: "u_r4_victim", Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: 16, StorageKey: fid + ".jpg",
		})
	}

	poisonedMeta := `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_longs\"}"},"1":{"Media_Json":"{\"file_id\":\"mf_r4_mixed\"}"}}`
	now := time.Now().UTC().Truncate(time.Second)

	pCheck := &models.Poll{
		OptionMetaJSON: poisonedMeta,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	applyPollOptionMeta(pCheck)
	if pCheck.Options[0].MediaJSON != "" || pCheck.Options[1].MediaJSON != "" {
		t.Fatalf("P0-R3-1 REGRESSION: applyPollOptionMeta decoded non-canonical key: %+v", pCheck.Options)
	}

	merged := mergePollOptionMeta(poisonedMeta, 2, models.PollOption{
		Text: "C", AddedBy: "u_r4_alice", AddedAt: &now, LinkURL: "https://example.com", EntitiesJSON: `[{"type":"bold"}]`,
	})
	if strings.Contains(merged, "mf_r4_longs") || strings.Contains(merged, "mf_r4_mixed") || strings.Contains(merged, `"media_json"`) {
		t.Fatalf("P0-R3-1 REGRESSION: mergePollOptionMeta canonicalized non-canonical media key: %s", merged)
	}
	deleted := deletePollOptionMeta(poisonedMeta, 1)
	if strings.Contains(deleted, "mf_r4_longs") || strings.Contains(deleted, `"media_json"`) {
		t.Fatalf("P0-R3-1 REGRESSION: deletePollOptionMeta canonicalized non-canonical media key: %s", deleted)
	}

	// End-to-end MemoryStore CreatePoll + AddPollOption + DeletePollOption must NOT unlock CanUserAccessMediaFile.
	if err := st.CreatePoll(ctx, &models.Poll{
		PollID: "poll_r4_strict", MessageID: "msg_poll_r4_strict", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: "u_r4_alice", Question: "Strict Store", OpenAnswers: true,
		OptionMetaJSON: poisonedMeta,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		CreatedAt:      now,
	}); err != nil {
		t.Fatalf("CreatePoll: %v", err)
	}
	if _, err := st.AddPollOption(ctx, "poll_r4_strict", models.PollOption{
		Text: "Trigger Merge", AddedBy: "u_r4_alice", AddedAt: &now,
	}, 12); err != nil {
		t.Fatalf("AddPollOption: %v", err)
	}
	if _, err := st.DeletePollOption(ctx, "poll_r4_strict", 2); err != nil {
		t.Fatalf("DeletePollOption: %v", err)
	}
	for _, fid := range []string{"mf_r4_longs", "mf_r4_mixed"} {
		if ok, err := st.CanUserAccessMediaFile(ctx, "u_r4_alice", fid); err != nil || ok {
			t.Fatalf("P0-R3-1 REGRESSION: CanUserAccessMediaFile(%s) became true after store merge/delete! ok=%v err=%v", fid, ok, err)
		}
	}

	// Positive control: valid lowercase option_meta_json entries round-trip identically.
	validMeta := mergePollOptionMeta(`{"0":{"media_json":"{\"file_id\":\"mf_r4_valid_lower\"}","link_url":"https://ok.example"}}`, 1, models.PollOption{
		Text: "Added", AddedBy: "u_r4_alice", AddedAt: &now, EntitiesJSON: `[{"type":"italic"}]`,
	})
	pValid := &models.Poll{
		OptionMetaJSON: validMeta,
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "Added"}},
	}
	applyPollOptionMeta(pValid)
	if pValid.Options[0].MediaJSON != `{"file_id":"mf_r4_valid_lower"}` || pValid.Options[0].LinkURL != "https://ok.example" {
		t.Fatalf("valid lowercase option 0 lost fields on round-trip: %+v", pValid.Options[0])
	}
	if pValid.Options[1].AddedBy != "u_r4_alice" || pValid.Options[1].AddedAt == nil || !pValid.Options[1].AddedAt.Equal(now) || pValid.Options[1].EntitiesJSON != `[{"type":"italic"}]` {
		t.Fatalf("valid lowercase option 1 lost fields on round-trip: %+v", pValid.Options[1])
	}
}


