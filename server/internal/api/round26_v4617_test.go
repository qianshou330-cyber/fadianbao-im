package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func TestRound26_VersionAnd59FeatureFlagsDefaultsAndLegacyMerge(t *testing.T) {
	if models.ServerVersion != "4.6.18" {
		t.Fatalf("expected ServerVersion=4.6.18, got %q", models.ServerVersion)
	}
	if models.ServerVersionCode != 478 {
		t.Fatalf("expected ServerVersionCode=478, got %d", models.ServerVersionCode)
	}

	def := models.DefaultFeatureFlags()
	if def.AllowVoiceTranscription {
		t.Fatalf("expected default allow_voice_transcription=false")
	}
	if !models.IsGlobalNonBypassFlag("allow_voice_transcription") {
		t.Fatalf("expected allow_voice_transcription to be a global non-bypass flag")
	}
	defaultTrueNew := []string{
		"allow_mini_apps",
		"allow_message_effects",
		"allow_scheduled_messages",
		"allow_video_avatar",
		"allow_video_notes",
		"allow_dice_games",
		"allow_chat_folders",
		"allow_chat_themes",
		"allow_qr_login",
	}
	for _, k := range defaultTrueNew {
		if !def.IsEnabled(k) {
			t.Fatalf("expected default %s=true", k)
		}
	}
	if def.IsEnabled("allow_voice_transcription") {
		t.Fatalf("expected IsEnabled(allow_voice_transcription)=false by default")
	}

	// Zero-production-override backward-compat merge:
	// Simulate an existing v4.6.16 production features_json row containing customized legacy keys
	// and NONE of the 10 Round 26 keys.
	legacyJSON := `{
		"allow_send_image": false,
		"allow_send_original_image": false,
		"allow_send_video": false,
		"allow_stories": false,
		"allow_create_group": false,
		"allow_media_download": false,
		"allow_message_recall": false,
		"global_protect_content": true,
		"allow_user_register": false
	}`
	merged, err := models.UnmarshalFeatureFlagsWithDefaults([]byte(legacyJSON))
	if err != nil {
		t.Fatalf("UnmarshalFeatureFlagsWithDefaults failed: %v", err)
	}
	// All legacy customized production flags must stay 100% untouched.
	if merged.AllowSendImage || merged.AllowSendOriginalImage || merged.AllowSendVideo ||
		merged.AllowStories || merged.AllowCreateGroup || merged.AllowMediaDownload ||
		merged.AllowMessageRecall || !merged.GlobalProtectContent || merged.AllowUserRegister {
		t.Fatalf("legacy production flags were overridden: %+v", merged)
	}
	// All 10 missing new keys must receive their Round 26 defaults.
	if merged.AllowVoiceTranscription {
		t.Fatalf("expected missing allow_voice_transcription to default false")
	}
	for _, k := range defaultTrueNew {
		if !merged.IsEnabled(k) {
			t.Fatalf("expected missing new key %s to default true after merge", k)
		}
	}

	// Also verify store.ApplySettingsKVMap (used by Postgres loadSettingsFromDB) preserves legacy values.
	loaded := store.ApplySettingsKVMap(map[string]string{
		"features_json": legacyJSON,
	})
	if loaded.Features.AllowSendImage || loaded.Features.AllowStories || !loaded.Features.GlobalProtectContent {
		t.Fatalf("ApplySettingsKVMap overrode persisted legacy flags: %+v", loaded.Features)
	}
	if loaded.Features.AllowVoiceTranscription || !loaded.Features.AllowMiniApps || !loaded.Features.AllowQRLogin {
		t.Fatalf("ApplySettingsKVMap did not populate Round 26 defaults: %+v", loaded.Features)
	}
}

func TestRound26_AntiRecallModeAutoSyncAndAdminSettings(t *testing.T) {
	srv, st, adminTok, _, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Simulate batch-disable preset: recall disabled + keep_with_notice.
	cur, _ := st.GetSettings(ctx)
	cur.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	cur.Features.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	cur.Features.AllowMessageRecall = false
	_ = st.UpdateSettings(ctx, cur)

	// 1. Admin switches top-level anti_recall_mode to allow_normal without specifying allow_message_recall -> auto-restores true!
	rec := doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"anti_recall_mode": "allow_normal",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings status=%d %s", rec.Code, rec.Body.String())
	}
	after1, _ := st.GetSettings(ctx)
	if !after1.Features.AllowMessageRecall || after1.AntiRecallMode != models.AntiRecallModeAllowNormal {
		t.Fatalf("expected allow_message_recall auto-synced to true, got recall=%v mode=%s",
			after1.Features.AllowMessageRecall, after1.AntiRecallMode)
	}

	// 2. Explicit allow_message_recall=false in the same request must be respected.
	after1.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	after1.Features.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	_ = st.UpdateSettings(ctx, after1)
	rec2 := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"anti_recall_mode": "allow_normal",
		"features": map[string]any{
			"allow_message_recall": false,
		},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("PATCH settings status=%d %s", rec2.Code, rec2.Body.String())
	}
	after2, _ := st.GetSettings(ctx)
	if after2.Features.AllowMessageRecall {
		t.Fatalf("expected explicit allow_message_recall=false in same request to stay false")
	}

	// 3. Nested features.anti_recall_mode=allow_normal without allow_message_recall also auto-restores true.
	after2.AntiRecallMode = models.AntiRecallModeHideMemberRevoke
	after2.Features.AntiRecallMode = models.AntiRecallModeHideMemberRevoke
	_ = st.UpdateSettings(ctx, after2)
	rec3 := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"anti_recall_mode": "allow_normal",
		},
	})
	if rec3.Code != http.StatusOK {
		t.Fatalf("PATCH nested anti_recall_mode status=%d %s", rec3.Code, rec3.Body.String())
	}
	after3, _ := st.GetSettings(ctx)
	if !after3.Features.AllowMessageRecall {
		t.Fatalf("expected nested features.anti_recall_mode=allow_normal to auto-restore allow_message_recall=true")
	}
}

func TestRound26_FeaturesConfigPublicAndWSBroadcast(t *testing.T) {
	srv, _, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()

	wsCh := make(chan wshub.Event, 16)
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "config.updated" {
			select {
			case wsCh <- evt:
			default:
			}
		}
	})

	// Update settings: disable several member flags, set voice_call_policy=admin_to_member,
	// anti_recall_mode=keep_with_notice, oss_upload_endpoint=accelerate, admin_bypass_flags=true.
	patchRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"admin_bypass_flags":  true,
		"voice_call_policy":   "admin_to_member",
		"anti_recall_mode":    "keep_with_notice",
		"oss_upload_endpoint": "https://oss-accelerate.aliyuncs.com",
		"features": map[string]any{
			"allow_mini_apps":           false,
			"allow_message_effects":     false,
			"allow_dice_games":          false,
			"allow_voice_transcription": false,
		},
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("admin patch failed: %d %s", patchRec.Code, patchRec.Body.String())
	}

	// Verify WS config.updated payload includes all Round 26 top-level policy & role-aware fields.
	select {
	case evt := <-wsCh:
		var p map[string]any
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			t.Fatalf("unmarshal config.updated: %v", err)
		}
		if p["voice_call_policy"] != "admin_to_member" {
			t.Fatalf("expected voice_call_policy=admin_to_member, got %v", p["voice_call_policy"])
		}
		if p["anti_recall_mode"] != "keep_with_notice" {
			t.Fatalf("expected anti_recall_mode=keep_with_notice, got %v", p["anti_recall_mode"])
		}
		if _, ok := p["anti_recall_policy"]; !ok {
			t.Fatalf("missing anti_recall_policy in config.updated")
		}
		if _, ok := p["direct_oss_upload_enabled"]; !ok {
			t.Fatalf("missing direct_oss_upload_enabled in config.updated")
		}
		if p["oss_upload_accelerated"] != true {
			t.Fatalf("expected oss_upload_accelerated=true, got %v", p["oss_upload_accelerated"])
		}
		if p["allow_voice_call"] != false || p["admin_allow_voice_call"] != true || p["allow_incoming_admin_call"] != true {
			t.Fatalf("unexpected voice call flags in config.updated: allow=%v admin=%v incoming=%v",
				p["allow_voice_call"], p["admin_allow_voice_call"], p["allow_incoming_admin_call"])
		}
		memF, _ := p["effective_member_features"].(map[string]any)
		admF, _ := p["effective_admin_features"].(map[string]any)
		if memF["allow_mini_apps"] != false || admF["allow_mini_apps"] != true {
			t.Fatalf("expected role-aware effective features in config.updated: mem=%v adm=%v", memF["allow_mini_apps"], admF["allow_mini_apps"])
		}
		if admF["allow_voice_transcription"] != false {
			t.Fatalf("expected allow_voice_transcription=false even for admin (global non-bypass)")
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for WS config.updated")
	}

	// Verify GET /api/v1/features respects admin_bypass_flags while obeying IsGlobalNonBypassFlag.
	memFeatRec := doReq(t, h, http.MethodGet, "/api/v1/features", aliceTok, nil)
	if memFeatRec.Code != http.StatusOK {
		t.Fatalf("member /features status=%d", memFeatRec.Code)
	}
	var memFeatResp map[string]any
	_ = json.Unmarshal(memFeatRec.Body.Bytes(), &memFeatResp)
	mf := memFeatResp["features"].(map[string]any)
	if mf["allow_mini_apps"] != false || mf["allow_voice_call"] != false || mf["allow_voice_transcription"] != false {
		t.Fatalf("unexpected member /features: %+v", mf)
	}

	admFeatRec := doReq(t, h, http.MethodGet, "/api/v1/features", adminTok, nil)
	if admFeatRec.Code != http.StatusOK {
		t.Fatalf("admin /features status=%d", admFeatRec.Code)
	}
	var admFeatResp map[string]any
	_ = json.Unmarshal(admFeatRec.Body.Bytes(), &admFeatResp)
	af := admFeatResp["features"].(map[string]any)
	if af["allow_mini_apps"] != true || af["allow_dice_games"] != true || af["allow_voice_call"] != true {
		t.Fatalf("expected admin bypass on /features, got %+v", af)
	}
	if af["allow_voice_transcription"] != false {
		t.Fatalf("expected allow_voice_transcription=false for admin on /features (global non-bypass)")
	}

	// Verify GET /api/v1/config/public returns empty available_effects when disabled for member,
	// and all 6 builtin effects when enabled (or for admin bypass).
	pubMemDisabled := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	var pmDisabled map[string]any
	_ = json.Unmarshal(pubMemDisabled.Body.Bytes(), &pmDisabled)
	if effs, _ := pmDisabled["available_effects"].([]any); len(effs) != 0 {
		t.Fatalf("expected 0 available_effects when disabled for member, got %d", len(effs))
	}

	pubAdm := doReq(t, h, http.MethodGet, "/api/v1/config/public", adminTok, nil)
	var pmAdm map[string]any
	_ = json.Unmarshal(pubAdm.Body.Bytes(), &pmAdm)
	if effs, _ := pmAdm["available_effects"].([]any); len(effs) != 6 {
		t.Fatalf("expected 6 builtin available_effects for admin bypass, got %d", len(effs))
	}
}

func TestRound26_EnforceAll10NewFlagsREST(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// Seed a voice message, mini app, and scheduled message for testing.
	dmKey := auditChannelKey(alice.UID, bob.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r26_voice",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"f_r26_v","text":""}`,
		CreatedAt:   time.Now(),
	})
	app := &models.MiniApp{
		Slug:       "r26app",
		Title:      "R26 App",
		URL:        "https://example.com/r26",
		Enabled:    true,
		Visibility: "all",
	}
	_ = st.CreateMiniApp(ctx, app)
	sm := &models.ScheduledMessage{
		ID:          "sched_r26_1",
		OwnerUID:    alice.UID,
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"later"}`,
		SendAt:      time.Now().Add(time.Hour),
		Status:      "pending",
		CreatedAt:   time.Now(),
	}
	_ = st.CreateScheduledMessage(ctx, sm)

	// Disable all 10 new flags.
	cur, _ := st.GetSettings(ctx)
	cur.Features.AllowVoiceTranscription = false
	cur.Features.AllowMiniApps = false
	cur.Features.AllowMessageEffects = false
	cur.Features.AllowScheduledMessages = false
	cur.Features.AllowVideoAvatar = false
	cur.Features.AllowVideoNotes = false
	cur.Features.AllowDiceGames = false
	cur.Features.AllowChatFolders = false
	cur.Features.AllowChatThemes = false
	cur.Features.AllowQRLogin = false
	_ = st.UpdateSettings(ctx, cur)

	// 1. allow_voice_transcription (global non-bypass: BOTH member and admin get 403!)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/msg_r26_voice/transcribe", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("1a: member transcribe expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/msg_r26_voice/transcribe", adminTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("1b: admin transcribe expected 403 (global non-bypass), got %d %s", rec.Code, rec.Body.String())
	}

	// 2. allow_mini_apps
	listAppsRec := doReq(t, h, http.MethodGet, "/api/v1/mini-apps", aliceTok, nil)
	if listAppsRec.Code != http.StatusOK || !strings.Contains(listAppsRec.Body.String(), `"mini_apps":[]`) {
		t.Fatalf("2a: expected empty mini-apps list when disabled, got %d %s", listAppsRec.Code, listAppsRec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/launch", app.ID), aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("2b: mini-app launch expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/ws-ticket", app.ID), aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("2c: mini-app ws-ticket expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/proxy-session", app.ID), aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("2d: mini-app proxy-session expected 403, got %d", rec.Code)
	}

	// 3. allow_message_effects
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"effect_id":    "5104841245755180586",
		"payload":      map[string]any{"type": 1, "text": "party"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("3: sendMessage with effect_id expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. allow_scheduled_messages
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"send_at":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"payload":      map[string]any{"type": 1, "text": "future"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("4a: POST /scheduled expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+sm.ID, aliceTok, map[string]any{
		"send_at": time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("4b: PATCH /scheduled/{id} expected 403, got %d", rec.Code)
	}
	listSchedRec := doReq(t, h, http.MethodGet, "/api/v1/scheduled", aliceTok, nil)
	if listSchedRec.Code != http.StatusOK || !strings.Contains(listSchedRec.Body.String(), `"scheduled_messages":[]`) {
		t.Fatalf("4c: GET /scheduled expected empty list, got %d %s", listSchedRec.Code, listSchedRec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":           bob.UID,
		"channel_type":         1,
		"schedule_when_online": true,
		"payload":              map[string]any{"type": 1, "text": "when online"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("4d: sendMessage schedule_when_online expected 403, got %d", rec.Code)
	}

	// 5. allow_video_avatar (multipart upload, profile photo, update profile)
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("kind", "avatar")
	partHdr := make(textproto.MIMEHeader)
	partHdr.Set("Content-Disposition", `form-data; name="file"; filename="avatar.mp4"`)
	partHdr.Set("Content-Type", "video/mp4")
	pw, _ := mw.CreatePart(partHdr)
	_, _ = pw.Write([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mpBuf)
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusForbidden {
		t.Fatalf("5a: multipart video avatar upload expected 403, got %d %s", upRec.Code, upRec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/users/me/photos", aliceTok, map[string]any{
		"url":           "/api/v1/media/f_poster",
		"video_file_id": "f_vid_1",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("5b: add profile video photo expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"video_file_id": "f_vid_1",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("5c: update profile video_file_id expected 403, got %d", rec.Code)
	}

	// 6. allow_video_notes (blocks round video notes, still allows regular non-round videos!)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_v1", UploaderUID: alice.UID, Kind: "video", FileName: "v1.mp4", MimeType: "video/mp4", StorageKey: "blobs/v1.mp4"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_v2", UploaderUID: alice.UID, Kind: "video", FileName: "v2.mp4", MimeType: "video/mp4", StorageKey: "blobs/v2.mp4"})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"is_round":     true,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "file_id": "f_v1", "url": "/api/v1/media/f_v1", "is_round": true},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("6a: sendMessage round video note expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeVideoNote, "file_id": "f_v2", "url": "/api/v1/media/f_v2", "is_round": false},
	}); rec.Code != http.StatusOK {
		t.Fatalf("6b: normal non-round video should still succeed when allow_send_video=true, got %d %s", rec.Code, rec.Body.String())
	}

	// 7. allow_dice_games
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeDice, "dice_emoticon": "🎲"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("7: sendMessage dice expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// 8. allow_chat_folders
	if rec := doReq(t, h, http.MethodPost, "/api/v1/folders", aliceTok, map[string]any{
		"name": "Work",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("8a: POST /folders expected 403, got %d", rec.Code)
	}
	listFRec := doReq(t, h, http.MethodGet, "/api/v1/folders", aliceTok, nil)
	if listFRec.Code != http.StatusOK || !strings.Contains(listFRec.Body.String(), `"folders":[]`) {
		t.Fatalf("8b: GET /folders expected empty list when disabled, got %d %s", listFRec.Code, listFRec.Body.String())
	}

	// 9. allow_chat_themes
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/theme", aliceTok, map[string]any{
		"channel_id":     bob.UID,
		"channel_type":   1,
		"theme_emoticon": "🌈",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("9a: PUT /channels/theme expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id":     bob.UID,
		"channel_type":   1,
		"theme_emoticon": "🌈",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("9b: PUT /channels/prefs theme expected 403, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/wallpapers", aliceTok, map[string]any{
		"slug": "wp_test",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("9c: POST /account/wallpapers expected 403, got %d", rec.Code)
	}
	wpListRec := doReq(t, h, http.MethodGet, "/api/v1/account/wallpapers", aliceTok, nil)
	if wpListRec.Code != http.StatusOK || !strings.Contains(wpListRec.Body.String(), `"wallpapers":[]`) {
		t.Fatalf("9d: GET /account/wallpapers expected empty list, got %d %s", wpListRec.Code, wpListRec.Body.String())
	}

	// 10. allow_qr_login
	if rec := doReq(t, h, http.MethodPost, "/api/v1/auth/qr/create", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("10a: POST /auth/qr/create expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/auth/qr/status?token=dGVzdA", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("10b: GET /auth/qr/status expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/auth/qr/accept", aliceTok, map[string]any{
		"token": "dGVzdA",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("10c: POST /auth/qr/accept expected 403, got %d", rec.Code)
	}
}

func TestRound26_RESTParityFieldsPollFolderScheduleWhenOnline(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "f_round_1",
		UploaderUID: alice.UID,
		Kind:        "video",
		FileName:    "round.mp4",
		MimeType:    "video/mp4",
		StorageKey:  "blobs/round1.mp4",
	})

	// 1. Send message with all Round 26 parity fields: is_round, has_spoiler, ttl_seconds, effect_id, is_silent.
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"is_round":     true,
		"has_spoiler":  true,
		"ttl_seconds":  15,
		"effect_id":    "5104841245755180586",
		"is_silent":    true,
		"payload": map[string]any{
			"type":    models.MsgTypeVideoNote,
			"file_id": "f_round_1",
			"url":     "/api/v1/media/f_round_1",
			"text":    "secret note",
		},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send parity message failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	var sendResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(sendRec.Body.Bytes(), &sendResp)
	audit, err := st.GetAuditMessage(ctx, sendResp.Message.MessageID)
	if err != nil || audit == nil {
		t.Fatalf("saved audit message missing: %v", err)
	}
	var savedPayload map[string]any
	_ = json.Unmarshal([]byte(audit.PayloadJSON), &savedPayload)
	if savedPayload["is_round"] != true || savedPayload["round_message"] != true {
		t.Fatalf("expected is_round & round_message persisted, got %+v", savedPayload)
	}
	if savedPayload["has_spoiler"] != true || savedPayload["spoiler"] != true {
		t.Fatalf("expected has_spoiler & spoiler persisted, got %+v", savedPayload)
	}
	if savedPayload["ttl_seconds"] != float64(15) {
		t.Fatalf("expected ttl_seconds=15, got %v", savedPayload["ttl_seconds"])
	}
	if savedPayload["effect_id"] != "5104841245755180586" {
		t.Fatalf("expected effect_id persisted, got %v", savedPayload["effect_id"])
	}
	if savedPayload["is_silent"] != true || savedPayload["silent"] != true {
		t.Fatalf("expected is_silent & silent persisted, got %+v", savedPayload)
	}

	// 2. schedule_when_online defers into scheduled messages when recipient is offline.
	swoRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":           bob.UID,
		"channel_type":         1,
		"schedule_when_online": true,
		"payload":              map[string]any{"type": 1, "text": "ping when online"},
	})
	if swoRec.Code != http.StatusOK && swoRec.Code != http.StatusCreated {
		t.Fatalf("schedule_when_online offline expected 200/201 deferred, got %d %s", swoRec.Code, swoRec.Body.String())
	}
	if !strings.Contains(swoRec.Body.String(), `"schedule_when_online":true`) {
		t.Fatalf("expected schedule_when_online=true in response, got %s", swoRec.Body.String())
	}
	schedListRec := doReq(t, h, http.MethodGet, "/api/v1/scheduled?channel_id="+bob.UID+"&channel_type=1", aliceTok, nil)
	if schedListRec.Code != http.StatusOK || !strings.Contains(schedListRec.Body.String(), "ping when online") {
		t.Fatalf("expected deferred message in GET /scheduled, got %d %s", schedListRec.Code, schedListRec.Body.String())
	}

	// 3. Quiz Poll parity fields (is_quiz, correct_answers, solution, close_period).
	pollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":      bob.UID,
		"channel_type":    1,
		"question":        "2 + 2 = ?",
		"options":         []string{"3", "4", "5"},
		"is_quiz":         true,
		"correct_answers": []int{1},
		"solution":        "Basic arithmetic",
		"close_period":    120,
	})
	if pollRec.Code != http.StatusCreated {
		t.Fatalf("create quiz poll failed: %d %s", pollRec.Code, pollRec.Body.String())
	}
	var pollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(pollRec.Body.Bytes(), &pollResp)
	if !pollResp.Poll.IsQuiz || pollResp.Poll.CorrectOption != 1 ||
		len(pollResp.Poll.CorrectAnswers) != 1 || pollResp.Poll.CorrectAnswers[0] != 1 ||
		pollResp.Poll.Solution != "Basic arithmetic" || pollResp.Poll.ClosePeriod != 120 {
		t.Fatalf("unexpected quiz poll parity response: %+v", pollResp.Poll)
	}

	// 4. Full ChatFolder filters_json create, list, and partial PATCH preservation.
	folderRec := doReq(t, h, http.MethodPost, "/api/v1/folders", aliceTok, map[string]any{
		"name":             "VIP Work",
		"emoticon":         "💼",
		"color":            3,
		"contacts":         true,
		"groups":           true,
		"exclude_muted":    true,
		"exclude_archived": true,
		"excluded_chat_ids": []string{"g_noise"},
		"pinned_chat_ids":   []string{bob.UID},
	})
	if folderRec.Code != http.StatusCreated {
		t.Fatalf("create folder failed: %d %s", folderRec.Code, folderRec.Body.String())
	}
	var fCreateResp struct {
		Folder models.Folder `json:"folder"`
	}
	_ = json.Unmarshal(folderRec.Body.Bytes(), &fCreateResp)
	if fCreateResp.Folder.FiltersJSON == "" || !strings.Contains(fCreateResp.Folder.FiltersJSON, `"exclude_muted":true`) ||
		!strings.Contains(fCreateResp.Folder.FiltersJSON, `"g_noise"`) || !strings.Contains(fCreateResp.Folder.FiltersJSON, `"💼"`) {
		t.Fatalf("expected full filters_json persisted, got %q", fCreateResp.Folder.FiltersJSON)
	}

	// Partial update of folder name must preserve existing filters_json.
	patchFRec := doReq(t, h, http.MethodPatch, "/api/v1/folders/"+fCreateResp.Folder.ID, aliceTok, map[string]any{
		"name": "VIP Work Renamed",
	})
	if patchFRec.Code != http.StatusOK {
		t.Fatalf("patch folder failed: %d %s", patchFRec.Code, patchFRec.Body.String())
	}
	listFRec := doReq(t, h, http.MethodGet, "/api/v1/folders", aliceTok, nil)
	var fListResp struct {
		Folders []models.Folder `json:"folders"`
	}
	_ = json.Unmarshal(listFRec.Body.Bytes(), &fListResp)
	if len(fListResp.Folders) != 1 || fListResp.Folders[0].Name != "VIP Work Renamed" ||
		!strings.Contains(fListResp.Folders[0].FiltersJSON, `"exclude_muted":true`) {
		t.Fatalf("expected renamed folder with preserved filters_json, got %+v", fListResp.Folders)
	}
}
