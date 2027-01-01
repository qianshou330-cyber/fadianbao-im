package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/migrations"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestRound27_Migration027VersionAndConfigLinkDomain(t *testing.T) {
	if models.ServerVersion != "4.6.23" {
		t.Fatalf("expected ServerVersion=4.6.23, got %q", models.ServerVersion)
	}
	if models.ServerVersionCode != 483 {
		t.Fatalf("expected ServerVersionCode=483, got %d", models.ServerVersionCode)
	}
	if sfu.Version != "4.6.23" {
		t.Fatalf("expected sfu.Version=4.6.23, got %q", sfu.Version)
	}

	sql := migrations.V4618Round27ParitySQL
	for _, want := range []string{
		"ALTER TABLE group_calls",
		"int_id BIGINT NOT NULL DEFAULT 0",
		"join_muted BOOLEAN NOT NULL DEFAULT FALSE",
		"version INT NOT NULL DEFAULT 1",
		"idx_group_calls_int_id",
		"ALTER TABLE group_call_participants",
		"source INT NOT NULL DEFAULT 0",
		"video_ssrcs_json TEXT NOT NULL DEFAULT ''",
		"presentation_source INT NOT NULL DEFAULT 0",
		"video_paused BOOLEAN NOT NULL DEFAULT FALSE",
		"presentation_paused BOOLEAN NOT NULL DEFAULT FALSE",
		"can_self_unmute BOOLEAN NOT NULL DEFAULT TRUE",
		"raise_hand_rating BIGINT NOT NULL DEFAULT 0",
		"volume INT NOT NULL DEFAULT 10000",
		"ALTER TABLE users",
		"session_ttl_days INT NOT NULL DEFAULT 365",
		"ALTER TABLE user_stories",
		"is_pinned_to_top BOOLEAN NOT NULL DEFAULT FALSE",
		"CREATE TABLE IF NOT EXISTS mini_app_cloud_storage",
		"idx_mini_app_cloud_storage_user_app",
		"CREATE TABLE IF NOT EXISTS saved_dialog_pins",
		"CREATE TABLE IF NOT EXISTS burned_ttl_media",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("migration 027 missing expected clause %q", want)
		}
	}

	// Config PublicLinkDomain & LinkDomain()
	t.Setenv("PUBLIC_LINK_DOMAIN", "")
	t.Setenv("PUBLIC_API_URL", "")
	t.Setenv("PUBLIC_BASE_URL", "")
	cfgDefault := config.Load()
	if cfgDefault.PublicLinkDomain != "aiwl2027.com" || cfgDefault.LinkDomain() != "aiwl2027.com" {
		t.Fatalf("expected default link domain aiwl2027.com, got field=%q helper=%q", cfgDefault.PublicLinkDomain, cfgDefault.LinkDomain())
	}

	t.Setenv("PUBLIC_LINK_DOMAIN", "https://Links.Example.CN/path/")
	cfgExplicit := config.Load()
	if cfgExplicit.PublicLinkDomain != "links.example.cn" || cfgExplicit.LinkDomain() != "links.example.cn" {
		t.Fatalf("expected explicit link domain links.example.cn, got field=%q helper=%q", cfgExplicit.PublicLinkDomain, cfgExplicit.LinkDomain())
	}

	t.Setenv("PUBLIC_LINK_DOMAIN", "")
	t.Setenv("PUBLIC_API_URL", "https://chat.partner.org:8443/api/v1")
	cfgFromAPI := config.Load()
	if cfgFromAPI.PublicLinkDomain != "chat.partner.org" || cfgFromAPI.LinkDomain() != "chat.partner.org" {
		t.Fatalf("expected API-derived domain chat.partner.org, got field=%q helper=%q", cfgFromAPI.PublicLinkDomain, cfgFromAPI.LinkDomain())
	}

	for _, badAPI := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "https://10.0.0.1:8443", "https://[::1]:8080", "http://fadianbao-server:8080"} {
		t.Setenv("PUBLIC_API_URL", badAPI)
		cfgFallback := config.Load()
		if cfgFallback.LinkDomain() != "aiwl2027.com" {
			t.Fatalf("expected localhost/IP/single-label host %q to fall back to aiwl2027.com, got %q", badAPI, cfgFallback.LinkDomain())
		}
	}

	// Direct struct literal normalization without Load()
	directCfg := config.Config{PublicLinkDomain: "  https://Share.MyCorp.IO/  "}
	if got := directCfg.LinkDomain(); got != "share.mycorp.io" {
		t.Fatalf("expected LinkDomain()=share.mycorp.io, got %q", got)
	}
}

func TestRound27_FeatureFlags64BooleanKeysDefaultsNonBypassAndLegacyMerge(t *testing.T) {
	rt := reflect.TypeOf(models.FeatureFlags{})
	boolCount := 0
	stringCount := 0
	for i := 0; i < rt.NumField(); i++ {
		switch rt.Field(i).Type.Kind() {
		case reflect.Bool:
			boolCount++
		case reflect.String:
			stringCount++
		}
	}
	if boolCount != 70 || stringCount != 2 || rt.NumField() != 72 {
		t.Fatalf("expected 70 bool + 2 policy = 72 FeatureFlags fields, got %d bool + %d string = %d", boolCount, stringCount, rt.NumField())
	}

	def := models.DefaultFeatureFlags()
	if def.AllowLocationShare || def.AllowContactShare || def.AllowCustomProxy || def.AllowAITools {
		t.Fatalf("expected sensitive Round 27/29 flags to default false, got loc=%v contact=%v proxy=%v ai=%v",
			def.AllowLocationShare, def.AllowContactShare, def.AllowCustomProxy, def.AllowAITools)
	}
	if !def.AllowCloudDrafts || !def.AllowChannelComments || !def.AllowWelcomeMessages || !def.AllowMemberTags || !def.AllowPollExtensions || !def.AllowRepeatScheduled || !def.AllowGroupCallComments {
		t.Fatalf("expected experience Round 27/29 flags to default true")
	}
	if def.IsEnabled("allow_location_share") || def.IsEnabled("allow_contact_share") || def.IsEnabled("allow_custom_proxy") || def.IsEnabled("allow_ai_tools") {
		t.Fatalf("IsEnabled mismatch for default-false Round 27/29 flags")
	}
	if !def.IsEnabled("allow_cloud_drafts") || !def.IsEnabled("allow_channel_comments") || !def.IsEnabled("allow_welcome_messages") || !def.IsEnabled("allow_member_tags") || !def.IsEnabled("allow_poll_extensions") || !def.IsEnabled("allow_repeat_scheduled") || !def.IsEnabled("allow_group_call_comments") {
		t.Fatalf("IsEnabled mismatch for default-true Round 27/29 flags")
	}
	if !models.IsGlobalNonBypassFlag("allow_ai_tools") {
		t.Fatalf("expected allow_ai_tools to be registered as global non-bypass flag")
	}

	if !models.IsGlobalNonBypassFlag("allow_custom_proxy") {
		t.Fatalf("expected allow_custom_proxy to be a global non-bypass flag")
	}

	// EffectiveFeatureFlagsForRole: admin bypass applies to standard flags, NEVER to allow_custom_proxy.
	sys := DefaultSettings()
	sys.AdminBypassFlags = true
	sys.Features.AllowLocationShare = false
	sys.Features.AllowContactShare = false
	sys.Features.AllowCustomProxy = false
	sys.Features.AllowCloudDrafts = false
	sys.Features.AllowChannelComments = false

	admEff := models.EffectiveFeatureFlagsForRole(sys, models.RoleAdmin)
	if !admEff.AllowLocationShare || !admEff.AllowContactShare || !admEff.AllowCloudDrafts || !admEff.AllowChannelComments {
		t.Fatalf("expected admin bypass for standard Round 27 flags, got %+v", admEff)
	}
	if admEff.AllowCustomProxy {
		t.Fatalf("allow_custom_proxy MUST NOT be bypassed for admin when disabled")
	}
	superEff := models.EffectiveFeatureFlagsForRole(sys, models.RoleSuperAdmin)
	if superEff.AllowCustomProxy {
		t.Fatalf("allow_custom_proxy MUST NOT be bypassed for super_admin when disabled")
	}

	memEff := models.EffectiveFeatureFlagsForRole(sys, models.RoleMember)
	if memEff.AllowLocationShare || memEff.AllowContactShare || memEff.AllowCustomProxy || memEff.AllowCloudDrafts || memEff.AllowChannelComments {
		t.Fatalf("expected all 5 disabled flags to stay false for member, got %+v", memEff)
	}

	sys.Features.AllowCustomProxy = true
	if !models.EffectiveFeatureFlagsForRole(sys, models.RoleMember).AllowCustomProxy {
		t.Fatalf("expected allow_custom_proxy=true to propagate when enabled")
	}

	// Simulate existing live HK 59-flag JSON (absent the 5 new keys) and verify 100% preservation.
	live59 := map[string]any{
		"allow_send_image":          true,
		"allow_group_call":          false,
		"allow_voice_transcription": false,
		"allow_stories":             true,
		"allow_media_download":      false,
		"allow_qr_login":            false,
		"global_protect_content":    true,
	}
	raw, _ := json.Marshal(live59)
	merged, err := models.UnmarshalFeatureFlagsWithDefaults(raw)
	if err != nil {
		t.Fatalf("UnmarshalFeatureFlagsWithDefaults: %v", err)
	}
	if merged.AllowGroupCall || merged.AllowVoiceTranscription || merged.AllowMediaDownload || merged.AllowQRLogin || !merged.GlobalProtectContent {
		t.Fatalf("persisted live HK flags were altered: %+v", merged)
	}
	if merged.AllowLocationShare || merged.AllowContactShare || merged.AllowCustomProxy {
		t.Fatalf("new sensitive flags must default false on legacy JSON merge: %+v", merged)
	}
	if !merged.AllowCloudDrafts || !merged.AllowChannelComments {
		t.Fatalf("new experience flags must default true on legacy JSON merge: %+v", merged)
	}

	loaded := ApplySettingsKVMap(map[string]string{"features_json": string(raw)})
	if loaded.Features.AllowGroupCall || loaded.Features.AllowVoiceTranscription || loaded.Features.AllowCustomProxy ||
		loaded.Features.AllowLocationShare || loaded.Features.AllowContactShare ||
		!loaded.Features.AllowCloudDrafts || !loaded.Features.AllowChannelComments {
		t.Fatalf("ApplySettingsKVMap failed Round 27 merge: %+v", loaded.Features)
	}
}

func TestRound27_SearchMessagesV34Accuracy(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	ch := "g_search_r27"
	base := time.Now().UTC().Add(-10 * time.Minute)

	seed := []*models.AuditMessage{
		{
			MessageID:   "m_photo_cdn",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeImage,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/photo1.jpg","thumb_url":"https://cdn.aiwl2027.com/media/photo1_t.jpg","mime_type":"image/jpeg"}`,
			CreatedAt:   base.Add(1 * time.Second),
		},
		{
			MessageID:   "m_video_cdn",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeFile,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/clip.mp4","mime_type":"video/mp4","caption":"quarterly meeting recording"}`,
			CreatedAt:   base.Add(2 * time.Second),
		},
		{
			MessageID:   "m_doc_cdn",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeFile,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/doc.pdf","mime_type":"application/pdf","file_name":"budget_2027.pdf"}`,
			CreatedAt:   base.Add(3 * time.Second),
		},
		{
			MessageID:   "m_voice_cdn",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeVoice,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/v.ogg","mime_type":"audio/ogg"}`,
			CreatedAt:   base.Add(4 * time.Second),
		},
		{
			MessageID:   "m_text_link",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_b",
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"text":"Read the docs at https://example.org/manual please"}`,
			CreatedAt:   base.Add(5 * time.Second),
		},
		{
			MessageID:   "m_caption_link",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_b",
			MsgType:     models.MsgTypeImage,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/p2.jpg","mime_type":"image/jpeg","caption":"Source: http://news.example.net/story"}`,
			CreatedAt:   base.Add(6 * time.Second),
		},
		{
			MessageID:       "m_preview_link",
			ChannelID:       ch,
			ChannelType:     models.ChannelTypeGroup,
			FromUID:         "u_b",
			MsgType:         models.MsgTypeText,
			PayloadJSON:     `{"text":"check attached preview"}`,
			LinkPreviewJSON: `{"url":"https://preview.example.com","title":"Preview"}`,
			CreatedAt:       base.Add(7 * time.Second),
		},
		{
			MessageID:   "m_gif_mime",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeFile,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/party.gif","mime_type":"image/gif"}`,
			CreatedAt:   base.Add(8 * time.Second),
		},
		{
			MessageID:   "m_gif_flag",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeFile,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/loop.mp4","mime_type":"video/mp4","is_gif":true}`,
			CreatedAt:   base.Add(9 * time.Second),
		},
		{
			MessageID:   "m_round_vid",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_a",
			MsgType:     models.MsgTypeVideoNote,
			PayloadJSON: `{"url":"https://cdn.aiwl2027.com/media/round.mp4","mime_type":"video/mp4","round_message":true}`,
			CreatedAt:   base.Add(10 * time.Second),
		},
		{
			MessageID:   "m_poll",
			ChannelID:   ch,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     "u_b",
			MsgType:     models.MsgTypePoll,
			PayloadJSON: `{"question":"Lunch venue today?"}`,
			CreatedAt:   base.Add(11 * time.Second),
		},
	}
	for _, msg := range seed {
		if err := st.SaveAuditMessage(ctx, msg); err != nil {
			t.Fatalf("SaveAuditMessage %s: %v", msg.MessageID, err)
		}
	}

	// 1. "link" MUST NOT match photo/video/doc/voice/gif/round CDN URLs.
	linkMsgs, linkTotal, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
		ChannelKey:  ch,
		ChannelType: models.ChannelTypeGroup,
		MediaFilter: "link",
		Limit:       50,
	})
	if err != nil {
		t.Fatalf("SearchMessagesV34 link: %v", err)
	}
	if linkTotal != 3 || len(linkMsgs) != 3 {
		t.Fatalf("expected exactly 3 link messages, got total=%d len=%d (%+v)", linkTotal, len(linkMsgs), linkMsgs)
	}
	linkIDs := map[string]bool{}
	for _, m := range linkMsgs {
		linkIDs[m.MessageID] = true
	}
	for _, want := range []string{"m_text_link", "m_caption_link", "m_preview_link"} {
		if !linkIDs[want] {
			t.Fatalf("expected %s in link search results, got %+v", want, linkIDs)
		}
	}

	// 2. Text query MUST NOT match JSON keys ("url", "mime_type") or CDN URLs!
	for _, badQ := range []string{"url", "mime_type", "image/jpeg", "cdn.aiwl2027.com", "application/pdf"} {
		res, tot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			Query:       badQ,
			Limit:       50,
		})
		if err != nil {
			t.Fatalf("SearchMessagesV34 %q: %v", badQ, err)
		}
		if tot != 0 || len(res) != 0 {
			t.Fatalf("query %q should NOT match JSON metadata/CDN URLs, got %d matches: %+v", badQ, tot, res)
		}
	}

	// 3. Legitimate text/caption/file_name/question queries MUST match!
	checks := map[string]string{
		"budget_2027":       "m_doc_cdn",
		"meeting recording": "m_video_cdn",
		"example.org":       "m_text_link",
		"Lunch venue":       "m_poll",
	}
	for q, wantID := range checks {
		res, tot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			Query:       q,
			Limit:       20,
		})
		if err != nil || tot != 1 || len(res) != 1 || res[0].MessageID != wantID {
			t.Fatalf("query %q expected [%s], got total=%d res=%+v err=%v", q, wantID, tot, res, err)
		}
	}

	// 4. "gif" filter matches image/gif and is_gif=true only.
	gifMsgs, gifTotal, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
		ChannelKey:  ch,
		ChannelType: models.ChannelTypeGroup,
		MediaFilter: "gif",
		Limit:       20,
	})
	if err != nil || gifTotal != 2 || len(gifMsgs) != 2 {
		t.Fatalf("expected 2 gif messages, got total=%d len=%d err=%v", gifTotal, len(gifMsgs), err)
	}

	// 5. "round_video" and "polls" filters.
	rvMsgs, rvTotal, _ := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
		ChannelKey:  ch,
		ChannelType: models.ChannelTypeGroup,
		MediaFilter: "round_video",
		Limit:       20,
	})
	if rvTotal != 1 || rvMsgs[0].MessageID != "m_round_vid" {
		t.Fatalf("expected m_round_vid for round_video filter, got %+v", rvMsgs)
	}

	pollMsgs, pollTotal, _ := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
		ChannelKey:  ch,
		ChannelType: models.ChannelTypeGroup,
		MediaFilter: "polls",
		Limit:       20,
	})
	if pollTotal != 1 || pollMsgs[0].MessageID != "m_poll" {
		t.Fatalf("expected m_poll for polls filter, got %+v", pollMsgs)
	}
}

func TestRound27_SavedReactionTagsRealCountsAndNormalization(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	uid := "u_alice"
	savedChan := canonicalPersonAuditKey(uid, uid)
	dmChan := canonicalPersonAuditKey(uid, "u_bob")

	for _, msg := range []*models.AuditMessage{
		{MessageID: "sv_1", ChannelID: savedChan, ChannelType: models.ChannelTypePerson, FromUID: uid, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"one"}`},
		{MessageID: "sv_2", ChannelID: savedChan, ChannelType: models.ChannelTypePerson, FromUID: uid, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"two"}`},
		{MessageID: "sv_3_recalled", ChannelID: savedChan, ChannelType: models.ChannelTypePerson, FromUID: uid, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"gone"}`, IsRecalled: true},
		{MessageID: "dm_1", ChannelID: dmChan, ChannelType: models.ChannelTypePerson, FromUID: uid, MsgType: models.MsgTypeText, PayloadJSON: `{"text":"dm"}`},
	} {
		_ = st.SaveAuditMessage(ctx, msg)
	}

	// React on saved messages, recalled saved message, and DM message.
	_, _ = st.ToggleReaction(ctx, "sv_1", uid, "🔥")
	_, _ = st.ToggleReaction(ctx, "sv_2", uid, "🔥")
	_, _ = st.ToggleReaction(ctx, "sv_3_recalled", uid, "🔥")
	_, _ = st.ToggleReaction(ctx, "dm_1", uid, "🔥")

	// Mix legacy "custom:<id>" and canonical "ce:<id>" including duplicate on sv_1.
	_, _ = st.ToggleReaction(ctx, "sv_1", uid, "ce:909001")
	_, _ = st.ToggleReaction(ctx, "sv_1", uid, "custom:909001")
	_, _ = st.ToggleReaction(ctx, "sv_2", uid, "custom:909001")

	// Title via legacy prefix -> must normalize to "ce:909001".
	if err := st.UpsertSavedReactionTag(ctx, uid, "custom:909001", "Starred"); err != nil {
		t.Fatalf("UpsertSavedReactionTag: %v", err)
	}
	// Tag with 0 reacted messages still appears with Count=0.
	if err := st.UpsertSavedReactionTag(ctx, uid, "❤️", "Empty"); err != nil {
		t.Fatalf("UpsertSavedReactionTag: %v", err)
	}

	tags, err := st.ListSavedReactionTags(ctx, uid)
	if err != nil {
		t.Fatalf("ListSavedReactionTags: %v", err)
	}
	byKey := make(map[string]models.SavedReactionTag, len(tags))
	for _, tg := range tags {
		byKey[tg.Emoji] = tg
	}
	if len(byKey) != 3 {
		t.Fatalf("expected 3 normalized tags, got %+v", tags)
	}
	if byKey["🔥"].Count != 2 {
		t.Fatalf("expected 🔥 real count=2, got %+v", byKey["🔥"])
	}
	if byKey["ce:909001"].Count != 2 || byKey["ce:909001"].Title != "Starred" {
		t.Fatalf("expected ce:909001 count=2 title=Starred, got %+v", byKey["ce:909001"])
	}
	if _, hasLegacy := byKey["custom:909001"]; hasLegacy {
		t.Fatalf("legacy custom:909001 should have been normalized to ce:909001")
	}
	if byKey["❤️"].Count != 0 || byKey["❤️"].Title != "Empty" {
		t.Fatalf("expected ❤️ count=0 title=Empty, got %+v", byKey["❤️"])
	}
}

func TestRound27_GroupCallPersistenceAndParticipants(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_host", Username: "host", Nickname: "Host", Role: models.RoleAdmin, Status: "active"})
	_ = st.CreateUser(ctx, &models.User{UID: "u_guest", Username: "guest", Nickname: "Guest", Role: models.RoleMember, Status: "active"})

	gc, err := st.CreateOrGetGroupCall(ctx, "g_call_1", "u_host", "Initial", false)
	if err != nil {
		t.Fatalf("CreateOrGetGroupCall: %v", err)
	}
	if gc.Version != 1 || len(gc.Participants) != 1 || !gc.Participants[0].CanSelfUnmute || gc.Participants[0].Volume != 10000 {
		t.Fatalf("unexpected default group call state: %+v", gc)
	}

	gc.IntID = 9876543210
	gc.Title = "Daily Sync"
	gc.JoinMuted = true
	gc.Version = 4
	gc.IsVideo = true
	if err := st.SaveGroupCallMeta(ctx, gc); err != nil {
		t.Fatalf("SaveGroupCallMeta: %v", err)
	}

	byInt, err := st.GetGroupCallByIntID(ctx, 9876543210)
	if err != nil || byInt.CallID != gc.CallID || byInt.Title != "Daily Sync" || !byInt.JoinMuted || byInt.Version != 4 || !byInt.IsVideo {
		t.Fatalf("GetGroupCallByIntID mismatch: %+v err=%v", byInt, err)
	}

	if err := st.UpdateGroupCallTitle(ctx, gc.CallID, "Renamed Sync"); err != nil {
		t.Fatalf("UpdateGroupCallTitle: %v", err)
	}
	if err := st.UpdateGroupCallJoinMuted(ctx, gc.CallID, false); err != nil {
		t.Fatalf("UpdateGroupCallJoinMuted: %v", err)
	}

	if err := st.UpsertGroupCallParticipantMeta(ctx, &models.GroupCallParticipant{
		CallID:             gc.CallID,
		UID:                "u_guest",
		IsMuted:            true,
		IsHandRaised:       true,
		IsPresenting:       true,
		IsVideoOn:          true,
		Source:             112233,
		VideoSSRCsJSON:     `[223344,223345]`,
		PresentationSource: 334455,
		VideoPaused:        true,
		PresentationPaused: true,
		CanSelfUnmute:      false,
		RaiseHandRating:    99,
		Volume:             15000,
	}); err != nil {
		t.Fatalf("UpsertGroupCallParticipantMeta: %v", err)
	}

	// Re-joining must preserve participant metadata while updating is_muted / is_video_on.
	afterJoin, err := st.JoinGroupCall(ctx, gc.CallID, "u_guest", false, true)
	if err != nil {
		t.Fatalf("JoinGroupCall: %v", err)
	}
	if afterJoin.Title != "Renamed Sync" || afterJoin.JoinMuted || afterJoin.Version != 6 {
		t.Fatalf("expected title/joinMuted/version updated, got %+v", afterJoin)
	}
	var guestP *models.GroupCallParticipant
	for i := range afterJoin.Participants {
		if afterJoin.Participants[i].UID == "u_guest" {
			guestP = &afterJoin.Participants[i]
		}
	}
	if guestP == nil || guestP.Source != 112233 || guestP.VideoSSRCsJSON != `[223344,223345]` ||
		guestP.PresentationSource != 334455 || !guestP.VideoPaused || !guestP.PresentationPaused ||
		guestP.CanSelfUnmute || guestP.RaiseHandRating != 99 || guestP.Volume != 15000 || guestP.IsMuted {
		t.Fatalf("participant metadata mismatch after JoinGroupCall: %+v", guestP)
	}

	// Second active call + end first -> ListActiveGroupCalls only returns active ones.
	gc2, _ := st.CreateOrGetGroupCall(ctx, "g_call_2", "u_host", "Call 2", false)
	active, err := st.ListActiveGroupCalls(ctx)
	if err != nil || len(active) != 2 {
		t.Fatalf("expected 2 active group calls, got %d err=%v", len(active), err)
	}
	_ = st.EndGroupCall(ctx, gc.CallID)
	active, err = st.ListActiveGroupCalls(ctx)
	if err != nil || len(active) != 1 || active[0].CallID != gc2.CallID {
		t.Fatalf("expected 1 active group call (%s), got %+v err=%v", gc2.CallID, active, err)
	}
}

func TestRound27_SessionTTLIndependentFromAccountTTL(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_ttl", Username: "ttluser", Role: models.RoleMember, Status: "active"})

	if got, err := st.GetSessionTTL(ctx, "u_ttl"); err != nil || got != 365 {
		t.Fatalf("expected default SessionTTL=365, got %d err=%v", got, err)
	}
	if err := st.SetAccountTTL(ctx, "u_ttl", 180); err != nil {
		t.Fatalf("SetAccountTTL: %v", err)
	}
	if err := st.SetSessionTTL(ctx, "u_ttl", 30); err != nil {
		t.Fatalf("SetSessionTTL: %v", err)
	}
	if accTTL, _ := st.GetAccountTTL(ctx, "u_ttl"); accTTL != 180 {
		t.Fatalf("SetSessionTTL overwrote AccountTTL: got %d, want 180", accTTL)
	}
	if sessTTL, _ := st.GetSessionTTL(ctx, "u_ttl"); sessTTL != 30 {
		t.Fatalf("expected SessionTTL=30, got %d", sessTTL)
	}
	// Clamping checks
	_ = st.SetSessionTTL(ctx, "u_ttl", 1)
	if sessTTL, _ := st.GetSessionTTL(ctx, "u_ttl"); sessTTL != 7 {
		t.Fatalf("expected min clamp 7, got %d", sessTTL)
	}
	_ = st.SetSessionTTL(ctx, "u_ttl", 9999)
	if sessTTL, _ := st.GetSessionTTL(ctx, "u_ttl"); sessTTL != 730 {
		t.Fatalf("expected max clamp 730, got %d", sessTTL)
	}
	if _, err := st.GetSessionTTL(ctx, "u_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing user, got %v", err)
	}
}

func TestRound27_MiniAppCloudStorageAndLimits(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	// Invalid key checks
	for _, badKey := range []string{"", "has space", "dot.key", "slash/key", strings.Repeat("a", 129)} {
		if err := st.MiniAppCloudStorageSet(ctx, "u_1", 10, badKey, "v"); !errors.Is(err, ErrInvalidCloudStorageKey) {
			t.Fatalf("expected ErrInvalidCloudStorageKey for %q, got %v", badKey, err)
		}
	}

	// Value size limit (4096B allowed, 4097B rejected)
	maxKey := strings.Repeat("A", 128)
	if err := st.MiniAppCloudStorageSet(ctx, "u_1", 10, maxKey, strings.Repeat("x", 4096)); err != nil {
		t.Fatalf("4096B value with 128-char key should succeed: %v", err)
	}
	if err := st.MiniAppCloudStorageSet(ctx, "u_1", 10, "too_big", strings.Repeat("x", 4097)); !errors.Is(err, ErrCloudStorageValueTooLarge) {
		t.Fatalf("expected ErrCloudStorageValueTooLarge for 4097B, got %v", err)
	}

	// Isolation across users and apps
	_ = st.MiniAppCloudStorageSet(ctx, "u_1", 10, "theme", "dark")
	_ = st.MiniAppCloudStorageSet(ctx, "u_1", 20, "theme", "light")
	_ = st.MiniAppCloudStorageSet(ctx, "u_2", 10, "theme", "blue")

	got, err := st.MiniAppCloudStorageGet(ctx, "u_1", 10, []string{"theme", "missing_key"})
	if err != nil || len(got) != 1 || got["theme"] != "dark" {
		t.Fatalf("unexpected Get result: %+v err=%v", got, err)
	}
	gotOtherApp, _ := st.MiniAppCloudStorageGet(ctx, "u_1", 20, []string{"theme"})
	if gotOtherApp["theme"] != "light" {
		t.Fatalf("app isolation failed: %+v", gotOtherApp)
	}
	gotOtherUser, _ := st.MiniAppCloudStorageGet(ctx, "u_2", 10, []string{"theme"})
	if gotOtherUser["theme"] != "blue" {
		t.Fatalf("user isolation failed: %+v", gotOtherUser)
	}

	if err := st.MiniAppCloudStorageDelete(ctx, "u_1", 10, []string{"theme", maxKey}); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	keys, err := st.MiniAppCloudStorageKeys(ctx, "u_1", 10)
	if err != nil || len(keys) != 0 {
		t.Fatalf("expected 0 keys after delete, got %+v err=%v", keys, err)
	}

	// 1024-key quota enforcement
	for i := 0; i < 1024; i++ {
		if err := st.MiniAppCloudStorageSet(ctx, "u_quota", 99, fmt.Sprintf("k_%04d", i), "val"); err != nil {
			t.Fatalf("key %d failed unexpectedly: %v", i, err)
		}
	}
	if err := st.MiniAppCloudStorageSet(ctx, "u_quota", 99, "k_overflow", "val"); !errors.Is(err, ErrCloudStorageQuotaExceeded) {
		t.Fatalf("expected ErrCloudStorageQuotaExceeded on 1025th key, got %v", err)
	}
	// Updating an existing key at 1024 MUST succeed.
	if err := st.MiniAppCloudStorageSet(ctx, "u_quota", 99, "k_0000", "updated"); err != nil {
		t.Fatalf("updating existing key at quota limit must succeed: %v", err)
	}
	// Deleting 1 key frees a slot.
	_ = st.MiniAppCloudStorageDelete(ctx, "u_quota", 99, []string{"k_0001"})
	if err := st.MiniAppCloudStorageSet(ctx, "u_quota", 99, "k_new", "ok"); err != nil {
		t.Fatalf("insert after freeing slot must succeed: %v", err)
	}
	allKeys, _ := st.MiniAppCloudStorageKeys(ctx, "u_quota", 99)
	if len(allKeys) != 1024 || allKeys[0] != "k_0000" {
		t.Fatalf("expected 1024 sorted keys starting with k_0000, got len=%d", len(allKeys))
	}
}

func TestRound27_BurnedTTLMediaSavedPinsStoriesScheduledAndBatchReactions(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	_ = st.CreateUser(ctx, &models.User{UID: "u_owner", Username: "owner", Role: models.RoleMember, Status: "active"})

	// 1. Burned view-once ttl_read media
	if burned, err := st.IsTTLMediaBurned(ctx, "f_once_1"); err != nil || burned {
		t.Fatalf("expected unburned initially, got %v err=%v", burned, err)
	}
	if err := st.MarkTTLMediaBurned(ctx, "f_once_1", "m_once_1"); err != nil {
		t.Fatalf("MarkTTLMediaBurned: %v", err)
	}
	if burned, err := st.IsTTLMediaBurned(ctx, "f_once_1"); err != nil || !burned {
		t.Fatalf("expected burned=true, got %v err=%v", burned, err)
	}
	if burned, _ := st.IsTTLMediaBurned(ctx, "f_other"); burned {
		t.Fatalf("unrelated file should not be burned")
	}

	// 2. Saved dialog pins
	_ = st.SetSavedDialogPinned(ctx, "u_owner", "u_peer_1", true)
	time.Sleep(2 * time.Millisecond)
	_ = st.SetSavedDialogPinned(ctx, "u_owner", "g_chan_2", true)
	pins, err := st.ListPinnedSavedDialogs(ctx, "u_owner")
	if err != nil || len(pins) != 2 || pins[0] != "g_chan_2" || pins[1] != "u_peer_1" {
		t.Fatalf("unexpected saved dialog pins: %+v err=%v", pins, err)
	}
	_ = st.SetSavedDialogPinned(ctx, "u_owner", "g_chan_2", false)
	pins, _ = st.ListPinnedSavedDialogs(ctx, "u_owner")
	if len(pins) != 1 || pins[0] != "u_peer_1" {
		t.Fatalf("expected [u_peer_1] after unpin, got %+v", pins)
	}

	// 3. Story Pin-to-Top
	story := &models.UserStory{
		StoryID:   "st_r27_top",
		UserUID:   "u_owner",
		MediaURL:  "https://cdn.aiwl2027.com/st.jpg",
		MediaType: "photo",
		Privacy:   "everybody",
		IsPinned:  true,
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	if err := st.CreateStory(ctx, story); err != nil {
		t.Fatalf("CreateStory: %v", err)
	}
	if err := st.SetStoryPinnedToTop(ctx, "u_wrong", story.StoryID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner, got %v", err)
	}
	if err := st.SetStoryPinnedToTop(ctx, "u_owner", story.StoryID, true); err != nil {
		t.Fatalf("SetStoryPinnedToTop: %v", err)
	}
	gotStory, err := st.GetStory(ctx, story.StoryID)
	if err != nil || !gotStory.IsPinnedToTop {
		t.Fatalf("expected IsPinnedToTop=true on GetStory, got %+v err=%v", gotStory, err)
	}
	userStories, _ := st.ListUserStories(ctx, "u_owner", "u_owner", false)
	if len(userStories) != 1 || !userStories[0].IsPinnedToTop {
		t.Fatalf("expected IsPinnedToTop=true on ListUserStories, got %+v", userStories)
	}
	activeStories, _ := st.ListActiveStories(ctx, "u_owner")
	if len(activeStories) != 1 || !activeStories[0].IsPinnedToTop {
		t.Fatalf("expected IsPinnedToTop=true on ListActiveStories, got %+v", activeStories)
	}
	pinnedStories, _ := st.ListPinnedUserStories(ctx, "u_owner", "u_owner")
	if len(pinnedStories) != 1 || !pinnedStories[0].IsPinnedToTop {
		t.Fatalf("expected IsPinnedToTop=true on ListPinnedUserStories, got %+v", pinnedStories)
	}
	topIDs, err := st.ListPinnedToTopStoryIDs(ctx, "u_owner")
	if err != nil || len(topIDs) != 1 || topIDs[0] != story.StoryID {
		t.Fatalf("expected ListPinnedToTopStoryIDs=[%s], got %+v err=%v", story.StoryID, topIDs, err)
	}
	_ = st.SetStoryPinnedToTop(ctx, "u_owner", story.StoryID, false)
	if s2, _ := st.GetStory(ctx, story.StoryID); s2.IsPinnedToTop {
		t.Fatalf("expected IsPinnedToTop=false after unset")
	}

	// 4. Scheduled Message Edit
	origSendAt := time.Now().UTC().Add(1 * time.Hour).Truncate(time.Second)
	sm := &models.ScheduledMessage{
		ID:          "sched_r27_1",
		OwnerUID:    "u_owner",
		ChannelID:   "g_1",
		ChannelType: models.ChannelTypeGroup,
		PayloadJSON: `{"text":"original"}`,
		SendAt:      origSendAt,
	}
	if err := st.CreateScheduledMessage(ctx, sm); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}
	if _, err := st.UpdateScheduledMessage(ctx, sm.ID, "u_other", `{"text":"hack"}`, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong senderUID, got %v", err)
	}
	updated1, err := st.UpdateScheduledMessage(ctx, sm.ID, "u_owner", `{"text":"edited"}`, nil)
	if err != nil || updated1.PayloadJSON != `{"text":"edited"}` || !updated1.SendAt.Equal(origSendAt) {
		t.Fatalf("payload-only edit mismatch: %+v err=%v", updated1, err)
	}
	newSendAt := origSendAt.Add(2 * time.Hour)
	updated2, err := st.UpdateScheduledMessage(ctx, sm.ID, "u_owner", "", &newSendAt)
	if err != nil || updated2.PayloadJSON != `{"text":"edited"}` || !updated2.SendAt.Equal(newSendAt) {
		t.Fatalf("time-only edit mismatch: %+v err=%v", updated2, err)
	}
	fetchedSM, err := st.GetScheduledMessage(ctx, sm.ID)
	if err != nil || fetchedSM.PayloadJSON != `{"text":"edited"}` || !fetchedSM.SendAt.Equal(newSendAt) {
		t.Fatalf("GetScheduledMessage mismatch: %+v err=%v", fetchedSM, err)
	}
	_ = st.CancelScheduledMessage(ctx, "u_owner", sm.ID)
	if _, err := st.UpdateScheduledMessage(ctx, sm.ID, "u_owner", `{"text":"after cancel"}`, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("editing cancelled scheduled message must return ErrNotFound, got %v", err)
	}

	// 5. Batched Reactions Lookup
	_, _ = st.ToggleReaction(ctx, "m_rx_1", "u_z", "👍")
	_, _ = st.ToggleReaction(ctx, "m_rx_1", "u_a", "👍")
	_, _ = st.ToggleReaction(ctx, "m_rx_1", "u_m", "ce:909001")
	_, _ = st.ToggleReaction(ctx, "m_rx_2", "u_b", "❤️")

	batch, err := st.GetReactionsForMessages(ctx, []string{"m_rx_1", "m_rx_1", "m_rx_2", "m_rx_none", ""})
	if err != nil {
		t.Fatalf("GetReactionsForMessages: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("expected 2 messages in reaction batch, got %+v", batch)
	}
	thumbs := batch["m_rx_1"]["👍"]
	if len(thumbs) != 2 || thumbs[0] != "u_a" || thumbs[1] != "u_z" {
		t.Fatalf("expected deterministic sorted [u_a u_z], got %+v", thumbs)
	}
	if ce := batch["m_rx_1"]["ce:909001"]; len(ce) != 1 || ce[0] != "u_m" {
		t.Fatalf("expected ce:909001=[u_m], got %+v", ce)
	}
	if hearts := batch["m_rx_2"]["❤️"]; len(hearts) != 1 || hearts[0] != "u_b" {
		t.Fatalf("expected m_rx_2 ❤️=[u_b], got %+v", hearts)
	}
	if _, exists := batch["m_rx_none"]; exists {
		t.Fatalf("m_rx_none should not appear in batch result")
	}
}

func TestRound27_Iter2Regressions(t *testing.T) {
	t.Run("ConfigRejectsSingleLabelDockerHost", func(t *testing.T) {
		t.Setenv("PUBLIC_LINK_DOMAIN", "")
		t.Setenv("PUBLIC_BASE_URL", "")
		t.Setenv("PUBLIC_API_URL", "http://fadianbao-server:8080")
		cfg := config.Load()
		if cfg.PublicLinkDomain != "aiwl2027.com" || cfg.LinkDomain() != "aiwl2027.com" {
			t.Fatalf("expected single-label Docker host to fall back to aiwl2027.com, got field=%q helper=%q", cfg.PublicLinkDomain, cfg.LinkDomain())
		}
	})

	t.Run("SearchRoundVideoAndRoundVoiceExcludeRegularVideos", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()
		ch := "g_round_r27"
		base := time.Now().UTC().Add(-5 * time.Minute)
		msgs := []*models.AuditMessage{
			{
				MessageID:   "m_regular_vid_no_flag",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeVideoNote,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/v1.mp4","mime_type":"video/mp4"}`,
				CreatedAt:   base.Add(1 * time.Second),
			},
			{
				MessageID:   "m_regular_vid_false",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeVideoNote,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/v2.mp4","mime_type":"video/mp4","is_round":false,"round_message":false}`,
				CreatedAt:   base.Add(2 * time.Second),
			},
			{
				MessageID:   "m_round_msg_true",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeVideoNote,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/r1.mp4","mime_type":"video/mp4","round_message":true}`,
				CreatedAt:   base.Add(3 * time.Second),
			},
			{
				MessageID:   "m_is_round_true",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeVideoNote,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/r2.mp4","mime_type":"video/mp4","is_round":true}`,
				CreatedAt:   base.Add(4 * time.Second),
			},
			{
				MessageID:   "m_voice_only",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeVoice,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/v.ogg","mime_type":"audio/ogg"}`,
				CreatedAt:   base.Add(5 * time.Second),
			},
		}
		for _, m := range msgs {
			if err := st.SaveAuditMessage(ctx, m); err != nil {
				t.Fatalf("SaveAuditMessage %s: %v", m.MessageID, err)
			}
		}

		rv, rvTot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			MediaFilter: "round_video",
			Limit:       20,
		})
		if err != nil {
			t.Fatalf("SearchMessagesV34 round_video: %v", err)
		}
		rvIDs := map[string]bool{}
		for _, m := range rv {
			rvIDs[m.MessageID] = true
		}
		if rvTot != 2 || !rvIDs["m_round_msg_true"] || !rvIDs["m_is_round_true"] {
			t.Fatalf("round_video must match ONLY round_message:true & is_round:true, got total=%d ids=%v", rvTot, rvIDs)
		}

		rvo, rvoTot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			MediaFilter: "round_voice",
			Limit:       20,
		})
		if err != nil {
			t.Fatalf("SearchMessagesV34 round_voice: %v", err)
		}
		rvoIDs := map[string]bool{}
		for _, m := range rvo {
			rvoIDs[m.MessageID] = true
		}
		if rvoTot != 3 || !rvoIDs["m_round_msg_true"] || !rvoIDs["m_is_round_true"] || !rvoIDs["m_voice_only"] {
			t.Fatalf("round_voice must match voice + true round videos only, got total=%d ids=%v", rvoTot, rvoIDs)
		}
	})

	t.Run("SearchGifExcludesAnimatedSticker", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()
		ch := "g_gif_r27"
		base := time.Now().UTC().Add(-5 * time.Minute)
		msgs := []*models.AuditMessage{
			{
				MessageID:   "m_anim_sticker",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeSticker,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/s.tgs","mime_type":"application/x-tgsticker","is_animated":true}`,
				CreatedAt:   base.Add(1 * time.Second),
			},
			{
				MessageID:   "m_real_gif",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeFile,
				PayloadJSON: `{"url":"https://cdn.aiwl2027.com/a.mp4","mime_type":"video/mp4","is_animated":true}`,
				CreatedAt:   base.Add(2 * time.Second),
			},
		}
		for _, m := range msgs {
			_ = st.SaveAuditMessage(ctx, m)
		}
		res, tot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			MediaFilter: "gif",
			Limit:       20,
		})
		if err != nil {
			t.Fatalf("SearchMessagesV34 gif: %v", err)
		}
		if tot != 1 || len(res) != 1 || res[0].MessageID != "m_real_gif" {
			t.Fatalf("gif filter must exclude animated MsgTypeSticker, got total=%d res=%+v", tot, res)
		}
	})

	t.Run("SearchMalformedPayloadsAndLinkPreviewNullEmpty", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()
		ch := "g_malformed_r27"
		base := time.Now().UTC().Add(-5 * time.Minute)
		msgs := []*models.AuditMessage{
			{
				MessageID:   "m_bad_brace_closed",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeText,
				PayloadJSON: `{bad}`,
				CreatedAt:   base.Add(1 * time.Second),
			},
			{
				MessageID:   "m_bad_brace_open",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeText,
				PayloadJSON: `{unterminated_token`,
				CreatedAt:   base.Add(2 * time.Second),
			},
			{
				MessageID:   "m_nul_escape",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeText,
				PayloadJSON: `{"text":"hello\u0000world"}`,
				CreatedAt:   base.Add(3 * time.Second),
			},
			{
				MessageID:       "m_lp_empty_obj_str",
				ChannelID:       ch,
				ChannelType:     models.ChannelTypeGroup,
				FromUID:         "u_a",
				MsgType:         models.MsgTypeText,
				PayloadJSON:     `{"text":"no link here","link_preview":"{}"}`,
				LinkPreviewJSON: `{}`,
				CreatedAt:       base.Add(4 * time.Second),
			},
			{
				MessageID:       "m_lp_null_upper",
				ChannelID:       ch,
				ChannelType:     models.ChannelTypeGroup,
				FromUID:         "u_a",
				MsgType:         models.MsgTypeText,
				PayloadJSON:     `{"text":"also no link","link_preview":"NULL"}`,
				LinkPreviewJSON: `NULL`,
				CreatedAt:       base.Add(5 * time.Second),
			},
			{
				MessageID:   "m_plain_text",
				ChannelID:   ch,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "u_a",
				MsgType:     models.MsgTypeText,
				PayloadJSON: `plain legacy message body`,
				CreatedAt:   base.Add(6 * time.Second),
			},
		}
		for _, m := range msgs {
			_ = st.SaveAuditMessage(ctx, m)
		}

		// Malformed {bad} / {unterminated_token must not panic or match text query.
		for _, q := range []string{"bad", "unterminated_token"} {
			res, tot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
				ChannelKey:  ch,
				ChannelType: models.ChannelTypeGroup,
				Query:       q,
				Limit:       20,
			})
			if err != nil || tot != 0 || len(res) != 0 {
				t.Fatalf("invalid brace payload must not match query %q, got total=%d res=%+v err=%v", q, tot, res, err)
			}
		}

		// Non-brace plain text still matches cleanly.
		plainRes, plainTot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			Query:       "legacy message",
			Limit:       20,
		})
		if err != nil || plainTot != 1 || plainRes[0].MessageID != "m_plain_text" {
			t.Fatalf("expected plain text message to match, got total=%d res=%+v err=%v", plainTot, plainRes, err)
		}

		// link_preview:"{}" and link_preview:"NULL" (and LinkPreviewJSON:"NULL") must NOT match "link".
		links, linkTot, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
			ChannelKey:  ch,
			ChannelType: models.ChannelTypeGroup,
			MediaFilter: "link",
			Limit:       20,
		})
		if err != nil || linkTot != 0 || len(links) != 0 {
			t.Fatalf("expected 0 link false positives for {}/NULL/malformed payloads, got total=%d res=%+v err=%v", linkTot, links, err)
		}

		// Other media filters must also not panic on malformed/NUL payloads.
		for _, mf := range []string{"gif", "round_video", "round_voice"} {
			if _, _, err := st.SearchMessagesV34(ctx, models.MessageSearchFilter{
				ChannelKey:  ch,
				ChannelType: models.ChannelTypeGroup,
				MediaFilter: mf,
				Limit:       20,
			}); err != nil {
				t.Fatalf("SearchMessagesV34 %s failed on malformed payloads: %v", mf, err)
			}
		}
	})

	t.Run("ListSavedReactionTagsRespectsClearWatermark", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()
		uid := "u_clear_wm"
		savedChan := canonicalPersonAuditKey(uid, uid)
		t0 := time.Now().UTC().Add(-10 * time.Minute)
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   "sv_old",
			ChannelID:   savedChan,
			ChannelType: models.ChannelTypePerson,
			FromUID:     uid,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"text":"old"}`,
			CreatedAt:   t0,
		})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   "sv_new",
			ChannelID:   savedChan,
			ChannelType: models.ChannelTypePerson,
			FromUID:     uid,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"text":"new"}`,
			CreatedAt:   t0.Add(5 * time.Minute),
		})
		_, _ = st.ToggleReaction(ctx, "sv_old", uid, "🔥")
		_, _ = st.ToggleReaction(ctx, "sv_new", uid, "🔥")

		if err := st.SetUserChannelClearWatermark(ctx, uid, savedChan, t0.Add(1*time.Minute)); err != nil {
			t.Fatalf("SetUserChannelClearWatermark: %v", err)
		}

		tags, err := st.ListSavedReactionTags(ctx, uid)
		if err != nil {
			t.Fatalf("ListSavedReactionTags: %v", err)
		}
		if len(tags) != 1 || tags[0].Emoji != "🔥" || tags[0].Count != 1 {
			t.Fatalf("expected clear watermark to exclude sv_old and yield 🔥 count=1, got %+v", tags)
		}
	})

	t.Run("SaveGroupCallMetaParityAndUpsertParticipantErrNotFound", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()

		// 1. Insert with empty GroupID must return ErrNotFound.
		err := st.SaveGroupCallMeta(ctx, &models.GroupCall{
			CallID:   "gc_missing_group",
			GroupID:  "   ",
			IsActive: true,
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for empty GroupID insert, got %v", err)
		}

		// 2. UpsertGroupCallParticipantMeta for nonexistent call must return ErrNotFound.
		err = st.UpsertGroupCallParticipantMeta(ctx, &models.GroupCallParticipant{
			CallID: "gc_does_not_exist",
			UID:    "u_1",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for missing call in UpsertGroupCallParticipantMeta, got %v", err)
		}

		// 3. Active insert must populate caller's CreatedAt and clear stale EndedAt.
		staleEnd := time.Now().UTC().Add(-1 * time.Hour)
		call := &models.GroupCall{
			CallID:     "gc_active_fresh",
			GroupID:    "g_fresh",
			CreatorUID: "u_host",
			Title:      "Fresh",
			IsActive:   true,
			EndedAt:    &staleEnd,
		}
		if err := st.SaveGroupCallMeta(ctx, call); err != nil {
			t.Fatalf("SaveGroupCallMeta active insert: %v", err)
		}
		if call.CreatedAt.IsZero() {
			t.Fatalf("expected SaveGroupCallMeta insert to write back call.CreatedAt")
		}
		loaded, err := st.GetGroupCall(ctx, call.CallID)
		if err != nil {
			t.Fatalf("GetGroupCall: %v", err)
		}
		if loaded.EndedAt != nil {
			t.Fatalf("expected active insert to clear stale EndedAt, got %v", loaded.EndedAt)
		}
	})

	t.Run("GroupCallEndedAtAndScheduledSentAtNoPointerAliasingRace", func(t *testing.T) {
		ctx := context.Background()
		st := NewMemoryStore()

		endedAt := time.Now().UTC().Add(-2 * time.Minute)
		orig := &models.GroupCall{
			CallID:     "gc_ended_race",
			IntID:      445566,
			GroupID:    "g_race",
			CreatorUID: "u_host",
			Title:      "Ended",
			IsActive:   false,
			EndedAt:    &endedAt,
		}
		if err := st.SaveGroupCallMeta(ctx, orig); err != nil {
			t.Fatalf("SaveGroupCallMeta ended insert: %v", err)
		}

		// Concurrently mutate caller's EndedAt pointer AND returned hydrated EndedAt pointers while reading.
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				*orig.EndedAt = time.Now().UTC().Add(time.Duration(i) * time.Second)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				got, err := st.GetGroupCall(ctx, orig.CallID)
				if err == nil && got.EndedAt != nil {
					*got.EndedAt = time.Now().UTC().Add(time.Duration(i) * time.Minute)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				got, err := st.GetGroupCallByIntID(ctx, orig.IntID)
				if err == nil && got.EndedAt != nil {
					_ = got.EndedAt.UnixNano()
				}
			}
		}()
		wg.Wait()

		// Also verify ScheduledMessage.SentAt pointer isolation.
		sm := &models.ScheduledMessage{
			ID:          "sched_race_1",
			OwnerUID:    "u_owner",
			ChannelID:   "g_race",
			ChannelType: models.ChannelTypeGroup,
			PayloadJSON: `{"text":"hi"}`,
			SendAt:      time.Now().UTC().Add(1 * time.Hour),
		}
		if err := st.CreateScheduledMessage(ctx, sm); err != nil {
			t.Fatalf("CreateScheduledMessage: %v", err)
		}
		sentTS := time.Now().UTC()
		st.mu.Lock()
		st.scheduled[sm.ID].SentAt = &sentTS
		st.mu.Unlock()

		var wg2 sync.WaitGroup
		wg2.Add(2)
		go func() {
			defer wg2.Done()
			for i := 0; i < 200; i++ {
				got, err := st.GetScheduledMessage(ctx, sm.ID)
				if err == nil && got.SentAt != nil {
					*got.SentAt = time.Now().UTC().Add(time.Duration(i) * time.Second)
				}
			}
		}()
		go func() {
			defer wg2.Done()
			for i := 0; i < 200; i++ {
				got, err := st.UpdateScheduledMessage(ctx, sm.ID, "u_owner", `{"text":"hi2"}`, nil)
				if err == nil && got.SentAt != nil {
					*got.SentAt = time.Now().UTC().Add(time.Duration(i) * time.Minute)
				}
			}
		}()
		wg2.Wait()
	})
}

func TestRound27_Iter3PgxParamOIDEncoding(t *testing.T) {
	tm := pgtype.NewMap()

	// 1. MiniAppCloudStorageSet advisory lock passes miniAppCloudStorageBucketKey(uid, appID) as $1 (OID 25 text).
	bucketKey := miniAppCloudStorageBucketKey("u_1", 9876543210)
	if bucketKey != "u_1:9876543210" {
		t.Fatalf("unexpected bucket key %q", bucketKey)
	}
	for _, formatCode := range []int16{pgtype.TextFormatCode, pgtype.BinaryFormatCode} {
		encoded, err := tm.Encode(pgtype.TextOID, formatCode, bucketKey, nil)
		if err != nil {
			t.Fatalf("pgtype.Encode(TextOID=25, fmt=%d, %q) failed: %v", formatCode, bucketKey, err)
		}
		if string(encoded) != bucketKey {
			t.Fatalf("pgtype.Encode(TextOID=25, fmt=%d) = %q, want %q", formatCode, string(encoded), bucketKey)
		}
	}
	// Regression proof: raw int64 fails TextOID (25) encoding in pgx/v5 (the old $2::text bug).
	if _, err := tm.Encode(pgtype.TextOID, pgtype.TextFormatCode, int64(9876543210), nil); err == nil {
		t.Fatalf("expected raw int64 encoding for TextOID (25) to fail in pgx/v5")
	}

	// 2. SaveGroupCallMeta casts $2::bigint so PG 16 infers Int8OID (20) instead of Int4OID (23) for 64-bit IntID.
	for _, id := range []int64{9876543210, -9876543210} {
		for _, formatCode := range []int16{pgtype.BinaryFormatCode, pgtype.TextFormatCode} {
			if _, err := tm.Encode(pgtype.Int8OID, formatCode, id, nil); err != nil {
				t.Fatalf("pgtype.Encode(Int8OID=20, fmt=%d, %d) failed: %v", formatCode, id, err)
			}
		}
		// Regression proof: 64-bit int64 overflows Int4OID (23) in pgx/v5 (the old untyped $2 <> 0 bug).
		if _, err := tm.Encode(pgtype.Int4OID, pgtype.BinaryFormatCode, id, nil); err == nil {
			t.Fatalf("expected 64-bit int64(%d) encoding for Int4OID (23) to fail in pgx/v5", id)
		}
	}
}
