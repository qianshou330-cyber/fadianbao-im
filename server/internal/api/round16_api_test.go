package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"
)

func TestRound16RESTStoriesAndAdminModeration(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	stranger := &models.User{
		UID:      "u_r16_stranger",
		Username: "r16_stranger",
		Nickname: "Stranger",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, stranger)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_stranger", UID: stranger.UID, Platform: "web", DeviceName: "StrangerTest", LastActiveAt: time.Now()})
	strangerTok, _ := srv.signJWTWithSession(stranger, "sess_stranger")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. Public config exposes story policy fields + allow_stranger_dm=true by default.
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public config status=%d", pubRec.Code)
	}
	var pub map[string]any
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pub)
	if pub["version"] != "4.6.13" {
		t.Fatalf("expected version 4.6.13, got %v", pub["version"])
	}
	if pub["story_daily_limit"] != float64(5) || pub["story_max_video_sec"] != float64(30) ||
		pub["story_archive_retention_days"] != float64(30) || pub["story_default_noforwards"] != true {
		t.Fatalf("unexpected top-level story config: %+v", pub)
	}
	settingsMap, _ := pub["settings"].(map[string]any)
	featuresMap, _ := settingsMap["features"].(map[string]any)
	if featuresMap["allow_stranger_dm"] != true {
		t.Fatalf("expected allow_stranger_dm=true by default, got %v", featuresMap["allow_stranger_dm"])
	}

	// 2. Admin PATCH /api/v1/admin/settings hot-updates story limits with clamping.
	patchRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"story_daily_limit":            5,
		"story_max_video_sec":          30,
		"story_archive_retention_days": 30,
		"story_default_noforwards":     true,
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("admin patch settings status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	// 3. Direct-OSS media file + video duration > 30s rejected (HTTP 400).
	mediaFile := &models.MediaFile{
		FileID:      "fid_r16_rest_pic",
		UploaderUID: alice.UID,
		Kind:        "image",
		FileName:    "story.jpg",
		MimeType:    "image/jpeg",
		StorageKey:  "2026/12/fid_r16_rest_pic.jpg",
		SizeBytes:   1234,
		Width:       1080,
		Height:      1920,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveMediaFile(ctx, mediaFile)
	_ = os.MkdirAll(filepath.Join(srv.cfg.MediaDir, "2026/12"), 0o755)
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, mediaFile.StorageKey), []byte("fake-jpeg-bytes"), 0o644)

	tooLongRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_url":     "/oss-media/2026/12/fid_r16_rest_pic.jpg",
		"media_file_id": mediaFile.FileID,
		"media_type":    "video",
		"duration_ms":   35000,
		"caption":       "too long video",
	})
	if tooLongRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >30s video story, got %d body=%s", tooLongRec.Code, tooLongRec.Body.String())
	}

	// 4. Create story omitting noforwards -> defaults to true; direct-OSS URL resolves media_file_id!
	var createdStoryID string
	for i := 0; i < 5; i++ {
		rec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
			"media_url":  "https://cdn.aiwl2027.com/oss-media/2026/12/fid_r16_rest_pic.jpg",
			"media_type": "photo",
			"caption":    "story caption",
			"privacy":    "everybody",
			"is_pinned":  i == 0,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create story #%d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
		var resp struct {
			Story models.UserStory `json:"story"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if !resp.Story.NoForwards {
			t.Fatalf("expected default noforwards=true on REST create")
		}
		if resp.Story.MediaFileID != mediaFile.FileID {
			t.Fatalf("expected resolved media_file_id=%s from /oss-media/ URL, got %q", mediaFile.FileID, resp.Story.MediaFileID)
		}
		if i == 0 {
			createdStoryID = resp.Story.StoryID
		}
	}
	// 6th story in 24h MUST be rejected with HTTP 429!
	quotaRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_file_id": mediaFile.FileID,
		"media_type":    "photo",
		"caption":       "over limit",
	})
	if quotaRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th daily story, got %d body=%s", quotaRec.Code, quotaRec.Body.String())
	}

	// 5. D4 Home top ribbon: Bob (friend) sees Alice's stories; Stranger does NOT!
	bobFeedRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed", bobTok, nil)
	if bobFeedRec.Code != http.StatusOK || !strings.Contains(bobFeedRec.Body.String(), createdStoryID) {
		t.Fatalf("expected friend Bob to see Alice story in feed, got code=%d body=%s", bobFeedRec.Code, bobFeedRec.Body.String())
	}
	strangerFeedRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed", strangerTok, nil)
	if strangerFeedRec.Code != http.StatusOK || strings.Contains(strangerFeedRec.Body.String(), createdStoryID) {
		t.Fatalf("D4 REGRESSION: stranger MUST NOT see Alice in home top ribbon feed! body=%s", strangerFeedRec.Body.String())
	}

	// 6. PATCH /api/v1/stories/{id} edits caption & privacy; Bob views + reacts; GET /stories/views & /stories/max-ids & /users/{uid}.
	editRec := doReq(t, h, http.MethodPatch, "/api/v1/stories/"+createdStoryID, aliceTok, map[string]any{
		"caption":   "edited caption",
		"is_pinned": true,
	})
	if editRec.Code != http.StatusOK || !strings.Contains(editRec.Body.String(), "edited caption") {
		t.Fatalf("edit story failed: code=%d body=%s", editRec.Code, editRec.Body.String())
	}
	_ = doReq(t, h, http.MethodPost, "/api/v1/stories/"+createdStoryID+"/view", bobTok, nil)
	_ = doReq(t, h, http.MethodPost, "/api/v1/stories/"+createdStoryID+"/react", bobTok, map[string]any{"emoji": "🔥"})

	viewsRec := doReq(t, h, http.MethodGet, "/api/v1/stories/views?ids="+createdStoryID, aliceTok, nil)
	if viewsRec.Code != http.StatusOK || !strings.Contains(viewsRec.Body.String(), `"views_count":1`) || !strings.Contains(viewsRec.Body.String(), `"reactions_count":1`) {
		t.Fatalf("unexpected /stories/views: code=%d body=%s", viewsRec.Code, viewsRec.Body.String())
	}
	maxRec := doReq(t, h, http.MethodGet, "/api/v1/stories/max-ids?peer_ids="+alice.UID, bobTok, nil)
	if maxRec.Code != http.StatusOK || !strings.Contains(maxRec.Body.String(), alice.UID) {
		t.Fatalf("unexpected /stories/max-ids: code=%d body=%s", maxRec.Code, maxRec.Body.String())
	}
	profRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID, bobTok, nil)
	if profRec.Code != http.StatusOK || !strings.Contains(profRec.Body.String(), `"has_pinned_stories":true`) {
		t.Fatalf("expected has_pinned_stories=true on profile, got code=%d body=%s", profRec.Code, profRec.Body.String())
	}

	// 7. Admin moderation list + force takedown.
	adminListRec := doReq(t, h, http.MethodGet, "/api/v1/admin/stories?status=all&q=edited", adminTok, nil)
	if adminListRec.Code != http.StatusOK || !strings.Contains(adminListRec.Body.String(), createdStoryID) {
		t.Fatalf("admin stories list failed: code=%d body=%s", adminListRec.Code, adminListRec.Body.String())
	}
	adminDelRec := doReq(t, h, http.MethodDelete, "/api/v1/admin/stories/"+createdStoryID, adminTok, nil)
	if adminDelRec.Code != http.StatusOK {
		t.Fatalf("admin delete story failed: code=%d body=%s", adminDelRec.Code, adminDelRec.Body.String())
	}
	if _, err := st.GetStory(ctx, createdStoryID); err == nil {
		t.Fatalf("expected admin-deleted story to be removed from store")
	}

	// 8. 30-day expired non-pinned archive cleanup deletes old non-pinned & its local media, while PRESERVING pinned expired story!
	expUnpinnedMF := &models.MediaFile{
		FileID:      "fid_r16_exp_unpinned",
		UploaderUID: alice.UID,
		Kind:        "image",
		FileName:    "old.jpg",
		MimeType:    "image/jpeg",
		StorageKey:  "2026/10/old.jpg",
		SizeBytes:   12,
		CreatedAt:   time.Now().Add(-40 * 24 * time.Hour),
	}
	_ = st.SaveMediaFile(ctx, expUnpinnedMF)
	_ = os.MkdirAll(filepath.Join(srv.cfg.MediaDir, "2026/10"), 0o755)
	oldFileAbs := filepath.Join(srv.cfg.MediaDir, expUnpinnedMF.StorageKey)
	_ = os.WriteFile(oldFileAbs, []byte("old-story-bytes"), 0o644)

	expPinnedMF := &models.MediaFile{
		FileID:      "fid_r16_exp_pinned",
		UploaderUID: alice.UID,
		Kind:        "image",
		FileName:    "pinned.jpg",
		MimeType:    "image/jpeg",
		StorageKey:  "2026/10/pinned.jpg",
		SizeBytes:   12,
		CreatedAt:   time.Now().Add(-40 * 24 * time.Hour),
	}
	_ = st.SaveMediaFile(ctx, expPinnedMF)
	pinnedFileAbs := filepath.Join(srv.cfg.MediaDir, expPinnedMF.StorageKey)
	_ = os.WriteFile(pinnedFileAbs, []byte("pinned-story-bytes"), 0o644)

	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:     "st_r16_old_unpinned",
		UserUID:     alice.UID,
		MediaURL:    "/api/v1/media/" + expUnpinnedMF.FileID,
		MediaFileID: expUnpinnedMF.FileID,
		MediaType:   "photo",
		Privacy:     "everybody",
		IsPinned:    false,
		CreatedAt:   time.Now().Add(-40 * 24 * time.Hour),
		ExpiresAt:   time.Now().Add(-35 * 24 * time.Hour),
	})
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:     "st_r16_old_pinned",
		UserUID:     alice.UID,
		MediaURL:    "/api/v1/media/" + expPinnedMF.FileID,
		MediaFileID: expPinnedMF.FileID,
		MediaType:   "photo",
		Privacy:     "everybody",
		IsPinned:    true,
		CreatedAt:   time.Now().Add(-40 * 24 * time.Hour),
		ExpiresAt:   time.Now().Add(-35 * 24 * time.Hour),
	})

	deletedStories := srv.CleanupExpiredArchiveStories(ctx)
	if deletedStories != 1 {
		t.Fatalf("expected 1 deleted expired non-pinned story, got %d", deletedStories)
	}
	if _, err := st.GetStory(ctx, "st_r16_old_unpinned"); err == nil {
		t.Fatalf("expected expired non-pinned story to be cleaned up")
	}
	if _, err := st.GetStory(ctx, "st_r16_old_pinned"); err != nil {
		t.Fatalf("expected expired PINNED story to be preserved, got err=%v", err)
	}
	if _, err := os.Stat(oldFileAbs); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced expired story local file to be deleted")
	}
	if _, err := os.Stat(pinnedFileAbs); err != nil {
		t.Fatalf("expected pinned story local file to remain intact: %v", err)
	}

	// 9. Scheduled message dispatch invokes APNs push!
	var apnsMu sync.Mutex
	apnsHits := 0
	apnsTS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apnsMu.Lock()
		apnsHits++
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	apnsTS.EnableHTTP2 = true
	apnsTS.StartTLS()
	defer apnsTS.Close()
	sender, err := NewAPNSSenderFromPEM(generateTestECDSAPEM(t), "KEY1234567", "TEAM123456", "com.fadianbao.im", false, apnsTS.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	sender.SetEndpointBase(apnsTS.URL)
	srv.SetAPNSSender(sender)
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{
		UID:       bob.UID,
		TokenType: 1,
		Token:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          "sched_r16_apns",
		OwnerUID:    alice.UID,
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"scheduled hello"}`,
		SendAt:      time.Now().Add(-time.Second),
		Status:      "pending",
	})
	srv.DispatchDueScheduled(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apnsMu.Lock()
		hits := apnsHits
		apnsMu.Unlock()
		if hits > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	apnsMu.Lock()
	finalHits := apnsHits
	apnsMu.Unlock()
	if finalHits == 0 {
		t.Fatalf("expected DispatchDueScheduled to trigger NotifyMessageAPNs")
	}
}

func TestRound16GroupPermissionsAdminLogAndAuditParity(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	carol := &models.User{
		UID:      "u_r16_carol",
		Username: "r16_carol",
		Nickname: "CarolMember",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, carol)

	grp := &models.Group{
		GroupID:    "g_r16_perm",
		Name:       "Round16 Test Group",
		OwnerUID:   alice.UID,
		Kind:       models.GroupKindGroup,
		MemberUIDs: []string{alice.UID, bob.UID, carol.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.SetGroupAdmin(ctx, grp.GroupID, bob.UID, alice.UID, "admin", map[string]bool{
		"ban_users":   true,
		"change_info": false,
	}, "Moderator")

	// 1. Bob (admin without change_info) CANNOT update group settings; Alice (owner) CAN set 13 granular rights + slow_mode_seconds.
	bobSetRec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", bobTok, map[string]any{
		"slow_mode_seconds": 30,
	})
	if bobSetRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for admin without change_info, got %d", bobSetRec.Code)
	}
	ownerSetRec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", aliceTok, map[string]any{
		"slow_mode_seconds": 60,
		"default_banned_rights": map[string]any{
			"send_media":    true,
			"send_stickers": true,
			"embed_links":   true,
			"send_polls":    true,
			"pin_messages":  true,
		},
	})
	if ownerSetRec.Code != http.StatusOK {
		t.Fatalf("owner settings patch failed: code=%d body=%s", ownerSetRec.Code, ownerSetRec.Body.String())
	}
	updatedGrp, _ := st.GetGroup(ctx, grp.GroupID)
	if updatedGrp.SlowModeSec != 60 || !strings.Contains(updatedGrp.DefaultBannedRightsJSON, `"send_stickers":true`) {
		t.Fatalf("expected slow_mode=60 and granular rights persisted, got sec=%d json=%s", updatedGrp.SlowModeSec, updatedGrp.DefaultBannedRightsJSON)
	}

	// 2. Bob (admin WITH ban_users) CAN restrict Carol with granular banned_rights + until_date.
	untilUnix := time.Now().Add(2 * time.Hour).Unix()
	banRec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/"+carol.UID, bobTok, map[string]any{
		"banned_rights": map[string]any{
			"send_messages": true,
			"send_media":    true,
		},
		"until_date": untilUnix,
	})
	if banRec.Code != http.StatusOK {
		t.Fatalf("admin ban member failed: code=%d body=%s", banRec.Code, banRec.Body.String())
	}
	carolInfo, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, carol.UID)
	if carolInfo == nil || !carolInfo.IsMuted || !strings.Contains(carolInfo.BannedRightsJSON, `"send_messages":true`) || carolInfo.BannedUntil == nil {
		t.Fatalf("expected carol granular restriction persisted, got %+v", carolInfo)
	}

	// 3. GET /api/v1/groups/{id}/admin-log returns enriched events with actor & target nicknames.
	adminLogRec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+grp.GroupID+"/admin-log?limit=20&offset=0", aliceTok, nil)
	if adminLogRec.Code != http.StatusOK || !strings.Contains(adminLogRec.Body.String(), `"CarolMember"`) {
		t.Fatalf("expected enriched group admin log, got code=%d body=%s", adminLogRec.Code, adminLogRec.Body.String())
	}

	// 4. Enriched paginated recalled messages & admin audit logs.
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r16_recalled_1",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"secret_recall_keyword"}`,
		IsRecalled:  true,
		RecalledBy:  bob.UID,
		CreatedAt:   time.Now(),
	})
	recAudit := doReq(t, h, http.MethodGet, "/api/v1/admin/audit/recalled?limit=10&offset=0&q=secret_recall_keyword", adminTok, nil)
	if recAudit.Code != http.StatusOK {
		t.Fatalf("recalled audit failed: code=%d body=%s", recAudit.Code, recAudit.Body.String())
	}
	bodyStr := recAudit.Body.String()
	if !strings.Contains(bodyStr, `"total":1`) || !strings.Contains(bodyStr, `"Round16 Test Group"`) || !strings.Contains(bodyStr, `"from_nickname"`) {
		t.Fatalf("expected total+channel_name+from_nickname in recalled audit: %s", bodyStr)
	}

	_ = st.AppendAdminAuditLog(ctx, &models.AdminAuditLog{
		AdminUID:      alice.UID,
		AdminUsername: alice.Username,
		Action:        "test_action_r16",
		TargetType:    "user",
		TargetID:      carol.UID,
		Detail:        "r16_unique_detail",
	})
	logAudit := doReq(t, h, http.MethodGet, "/api/v1/admin/audit/logs?limit=10&offset=0&q=r16_unique_detail", adminTok, nil)
	if logAudit.Code != http.StatusOK || !strings.Contains(logAudit.Body.String(), `"CarolMember"`) || !strings.Contains(logAudit.Body.String(), `"total":1`) {
		t.Fatalf("expected enriched paginated admin audit logs, got code=%d body=%s", logAudit.Code, logAudit.Body.String())
	}

	// 5. Confirm /api/v1/media/{fileID} accepts Authorization: Bearer <jwt> without ?token= query param!
	privMF := &models.MediaFile{
		FileID:      "fid_r16_bearer_media",
		UploaderUID: alice.UID,
		Kind:        "image",
		FileName:    "priv.jpg",
		MimeType:    "image/jpeg",
		StorageKey:  "2026/12/priv_bearer.jpg",
		SizeBytes:   15,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveMediaFile(ctx, privMF)
	_ = os.MkdirAll(filepath.Join(srv.cfg.MediaDir, "2026/12"), 0o755)
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, privMF.StorageKey), []byte("bearer-ok-bytes"), 0o644)

	mediaReq := httptest.NewRequest(http.MethodGet, "/api/v1/media/"+privMF.FileID, nil)
	mediaReq.Header.Set("Authorization", "Bearer "+adminTok)
	mediaRec := httptest.NewRecorder()
	h.ServeHTTP(mediaRec, mediaReq)
	if mediaRec.Code != http.StatusOK || mediaRec.Body.String() != "bearer-ok-bytes" {
		t.Fatalf("expected 200 with Authorization: Bearer header on /api/v1/media, got code=%d body=%q", mediaRec.Code, mediaRec.Body.String())
	}
}

func TestRound16GatekeeperFixesStoryWSPrivacyAndExpiry(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	carol := &models.User{
		UID:      "u_gk_carol",
		Username: "gk_carol",
		Nickname: "GKCarol",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, carol)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_gk_carol", UID: carol.UID, Platform: "web", DeviceName: "CarolTest", LastActiveAt: time.Now()})
	carolTok, _ := srv.signJWTWithSession(carol, "sess_gk_carol")

	// Alice is friends with BOTH Bob and Carol.
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "Bob")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "Alice")
	_ = st.AddFriend(ctx, alice.UID, carol.UID, "Carol")
	_ = st.AddFriend(ctx, carol.UID, alice.UID, "Alice")

	type capturedEvt struct {
		uids    []string
		payload string
	}
	var eventsMu sync.Mutex
	var events []capturedEvt
	srv.hub.AddEventListener(func(uids []string, evt wshub.Event) {
		if evt.Type == "story.updated" {
			eventsMu.Lock()
			events = append(events, capturedEvt{
				uids:    append([]string(nil), uids...),
				payload: string(evt.Payload),
			})
			eventsMu.Unlock()
		}
	})

	// 1. P1-1: Alice posts a restricted "close_friends" story allowing ONLY Bob (excluding friend Carol).
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "fid_gk_priv", UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg", SizeBytes: 100, CreatedAt: time.Now(),
	})
	createRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_url":      "/api/v1/media/fid_gk_priv",
		"media_type":     "photo",
		"caption":        "top-secret-close-friends",
		"privacy":        "close_friends",
		"allow_user_ids": []string{bob.UID},
		"ttl_hours":      24,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create restricted story failed: code=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if len(events) == 0 {
		t.Fatalf("expected story.updated WS event")
	}
	lastEvt := events[len(events)-1]
	// Excluded friend Carol MUST NOT receive the WS event, and payload MUST NOT leak raw story/signed URLs/allowlist!
	for _, uid := range lastEvt.uids {
		if uid == carol.UID {
			t.Fatalf("P1-1 PRIVACY LEAK: excluded friend Carol received restricted story.updated WS event: %+v", lastEvt)
		}
	}
	if strings.Contains(lastEvt.payload, `"story":`) || strings.Contains(lastEvt.payload, "top-secret-close-friends") {
		t.Fatalf("P1-1 PAYLOAD LEAK: WS story.updated must be lightweight without raw story object: %s", lastEvt.payload)
	}

	// 2. P1-1: Bob reacts -> ONLY Alice (owner) + Bob (actor) receive "reacted" WS event (NEVER Carol!).
	events = nil
	reactRec := doReq(t, h, http.MethodPost, "/api/v1/stories/"+created.Story.StoryID+"/react", bobTok, map[string]any{"reaction": "🔥"})
	if reactRec.Code != http.StatusOK {
		t.Fatalf("bob react failed: code=%d body=%s", reactRec.Code, reactRec.Body.String())
	}
	if len(events) == 0 {
		t.Fatalf("expected reacted story.updated WS event")
	}
	reactEvt := events[len(events)-1]
	for _, uid := range reactEvt.uids {
		if uid != alice.UID && uid != bob.UID {
			t.Fatalf("P1-1 REACT LEAK: unexpected recipient %s in reacted WS fanout: %+v", uid, reactEvt.uids)
		}
	}

	// 3. P2-1: Expired non-pinned story MUST reject non-owner /view and /react with 403!
	expiredSt := &models.UserStory{
		StoryID:   "st_gk_expired_1",
		UserUID:   alice.UID,
		MediaURL:  "/api/v1/media/fid_gk_exp",
		MediaType: "photo",
		Privacy:   "everybody",
		IsPinned:  false,
		CreatedAt: time.Now().UTC().Add(-48 * time.Hour),
		ExpiresAt: time.Now().UTC().Add(-2 * time.Hour),
	}
	_ = st.CreateStory(ctx, expiredSt)
	expView := doReq(t, h, http.MethodPost, "/api/v1/stories/"+expiredSt.StoryID+"/view", carolTok, nil)
	expReact := doReq(t, h, http.MethodPost, "/api/v1/stories/"+expiredSt.StoryID+"/react", carolTok, map[string]any{"reaction": "👍"})
	if expView.Code != http.StatusForbidden || expReact.Code != http.StatusForbidden {
		t.Fatalf("P2-1: expected 403 on expired non-pinned story view/react, got view=%d react=%d", expView.Code, expReact.Code)
	}

	// 4. P3-1: Admin respects AdminBypassFlags on REST daily quota (can post >5 when bypass=true).
	for i := 0; i < 6; i++ {
		rec := doReq(t, h, http.MethodPost, "/api/v1/stories", adminTok, map[string]any{
			"media_url":  "/api/v1/media/fid_adm_" + string(rune('a'+i)),
			"media_type": "photo",
			"caption":    "admin bypass quota",
			"privacy":    "everybody",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("P3-1: admin with AdminBypassFlags blocked on story #%d: code=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
}

