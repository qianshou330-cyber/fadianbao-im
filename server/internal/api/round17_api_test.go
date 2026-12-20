package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func TestRound17SecurityP0IDORClosure(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	stranger := &models.User{
		UID:      "u_r17_stranger",
		Username: "r17_stranger",
		Nickname: "Stranger",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, stranger)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_r17_stranger", UID: stranger.UID, Platform: "web", DeviceName: "Test", LastActiveAt: time.Now()})
	strangerTok, _ := srv.signJWTWithSession(stranger, "sess_r17_stranger")

	// ==================== P0-SRV-2: Cross-Channel Pin IDOR ====================
	secretDMKey := auditChannelKey(alice.UID, bob.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r17_secret_dm",
		ChannelID:   secretDMKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"top secret salary"}`,
		CreatedAt:   time.Now(),
	})

	// Stranger tries to pin Alice-Bob's DM message into Stranger's own Saved Messages via both Pin endpoints!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/channels/pins", strangerTok, map[string]any{
		"channel_id":   stranger.UID,
		"channel_type": 1,
		"message_id":   "msg_r17_secret_dm",
		"preview_text": "steal",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-2: expected 403 on cross-channel /api/v1/channels/pins, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/pin", strangerTok, map[string]any{
		"channel_id":   stranger.UID,
		"channel_type": 1,
		"message_id":   "msg_r17_secret_dm",
		"preview_text": "steal",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-2: expected 403 on cross-channel /api/v1/messages/pin, got %d %s", rec.Code, rec.Body.String())
	}
	// Poisoned pin already in DB MUST be filtered out by GET /api/v1/channels/pins!
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{
		ChannelID:   auditChannelKey(stranger.UID, stranger.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		MessageID:   "msg_r17_secret_dm",
		PinnedBy:    stranger.UID,
		PinnedAt:    time.Now(),
	})
	listPinRec := doReq(t, h, http.MethodGet, "/api/v1/channels/pins?channel_id="+stranger.UID+"&channel_type=1", strangerTok, nil)
	if listPinRec.Code != http.StatusOK || strings.Contains(listPinRec.Body.String(), "top secret salary") {
		t.Fatalf("P0-SRV-2: expected poisoned pin filtered out, got %d %s", listPinRec.Code, listPinRec.Body.String())
	}

	// ==================== P0-SRV-3: TodoList Cross-Channel IDOR & Non-Creator Overwrite ====================
	todoGrp := &models.Group{GroupID: "g_r17_todo", Name: "TodoGroup", OwnerUID: alice.UID, MemberUIDs: []string{alice.UID, bob.UID}}
	_ = st.CreateGroup(ctx, todoGrp)
	createTodoRec := doReq(t, h, http.MethodPost, "/api/v1/todos", aliceTok, map[string]any{
		"channel_id":          todoGrp.GroupID,
		"channel_type":        2,
		"title":               "Sprint Tasks",
		"items":               []string{"Task A", "Task B"},
		"others_can_append":   true,
		"others_can_complete": true,
	})
	if createTodoRec.Code != http.StatusCreated {
		t.Fatalf("create todo failed: %d %s", createTodoRec.Code, createTodoRec.Body.String())
	}
	var todoResp struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(createTodoRec.Body.Bytes(), &todoResp)

	// Stranger (not in group) MUST get 403 on GET, PATCH, and toggle!
	if rec := doReq(t, h, http.MethodGet, "/api/v1/todos/"+todoResp.MessageID, strangerTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-3: expected 403 on stranger GET todo, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/todos/"+todoResp.MessageID, strangerTok, map[string]any{"append_items": []string{"Hacked"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-3: expected 403 on stranger PATCH todo, got %d", rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/todos/"+todoResp.MessageID+"/toggle", strangerTok, map[string]any{"item_id": 1, "completed": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-3: expected 403 on stranger toggle todo, got %d", rec.Code)
	}
	// Non-creator member Bob CANNOT change title or overwrite/delete existing items!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/todos/"+todoResp.MessageID, bobTok, map[string]any{
		"title":        "Hijacked Title",
		"append_items": []string{"Task C"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-3: expected 403 when non-creator modifies title, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/todos/"+todoResp.MessageID, bobTok, map[string]any{
		"items": []map[string]any{{"item_id": 1, "title": "Deleted everything"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-3: expected 403 when non-creator overwrites items, got %d %s", rec.Code, rec.Body.String())
	}
	// Valid append by Bob succeeds and keeps original title & items intact!
	appendRec := doReq(t, h, http.MethodPatch, "/api/v1/todos/"+todoResp.MessageID, bobTok, map[string]any{
		"append_items": []string{"Task C"},
	})
	if appendRec.Code != http.StatusOK {
		t.Fatalf("expected valid append by Bob to succeed, got %d %s", appendRec.Code, appendRec.Body.String())
	}
	var updatedTodo struct {
		Todo models.TodoList `json:"todo"`
	}
	_ = json.Unmarshal(appendRec.Body.Bytes(), &updatedTodo)
	if updatedTodo.Todo.Title != "Sprint Tasks" || len(updatedTodo.Todo.Items) != 3 {
		t.Fatalf("expected preserved title & 3 items after append, got %+v", updatedTodo.Todo)
	}

	// ==================== P0-SRV-4: Sticker Pack Hijacking ====================
	createPackRec := doReq(t, h, http.MethodPost, "/api/v1/stickers/packs", adminTok, map[string]any{
		"pack_id":   "sp_official_r17",
		"title":     "Official Pack",
		"is_public": true,
		"items":     []map[string]any{{"id": "stk1", "emoji": "😀", "format": "png", "media_url": "/api/v1/media/s1"}},
	})
	if createPackRec.Code != http.StatusCreated {
		t.Fatalf("admin create official sticker pack failed: %d %s", createPackRec.Code, createPackRec.Body.String())
	}
	// Member Bob attempting to hijack sp_official_r17 MUST get 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/stickers/packs", bobTok, map[string]any{
		"pack_id": "sp_official_r17",
		"title":   "Hacked Pack",
		"items":   []map[string]any{},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-4: expected 403 when member tries to overwrite official sticker pack, got %d %s", rec.Code, rec.Body.String())
	}
	// Store-level safeguard also rejects foreign owner overwrite!
	if err := st.UpsertStickerPack(ctx, &models.StickerPack{PackID: "sp_official_r17", OwnerUID: bob.UID, Title: "Bypass"}); err != store.ErrForbidden {
		t.Fatalf("P0-SRV-4: expected store.ErrForbidden on foreign sticker pack upsert, got %v", err)
	}

	// ==================== P0-SRV-5: Chatlist Invite Private Group Leak & Ban Bypass ====================
	privGrp := &models.Group{
		GroupID:    "g_r17_priv_cl",
		Name:       "PrivateVIP",
		OwnerUID:   alice.UID,
		MemberUIDs: []string{alice.UID, bob.UID},
	}
	_ = st.CreateGroup(ctx, privGrp)

	// Regular member Bob CANNOT create chatlist invite for a private group!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites", bobTok, map[string]any{
		"title":     "Leaked Private",
		"group_ids": []string{privGrp.GroupID},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-5: expected 403 when regular member creates chatlist invite for private group, got %d %s", rec.Code, rec.Body.String())
	}
	// Group admin WITHOUT invite_users right also gets 403!
	_ = st.SetGroupAdmin(ctx, privGrp.GroupID, bob.UID, alice.UID, "admin", map[string]bool{"pin_messages": true, "invite_users": false}, "")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites", bobTok, map[string]any{
		"title":     "No Invite Right",
		"group_ids": []string{privGrp.GroupID},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-5: expected 403 when admin lacks invite_users right, got %d %s", rec.Code, rec.Body.String())
	}
	// Owner Alice CAN create chatlist invite!
	aliceCLRec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites", aliceTok, map[string]any{
		"title":     "Owner VIP Folder",
		"group_ids": []string{privGrp.GroupID},
	})
	if aliceCLRec.Code != http.StatusCreated {
		t.Fatalf("expected owner to create chatlist invite, got %d %s", aliceCLRec.Code, aliceCLRec.Body.String())
	}
	var clResp struct {
		Invite models.ChatlistInvite `json:"invite"`
	}
	_ = json.Unmarshal(aliceCLRec.Body.Bytes(), &clResp)

	// Banned stranger CANNOT rejoin via chatlist invite!
	_ = st.AddGroupBan(ctx, privGrp.GroupID, stranger.UID)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites/"+clResp.Invite.Slug+"/join", strangerTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-5: expected 403 when banned user joins via chatlist invite, got %d %s", rec.Code, rec.Body.String())
	}
	if st.IsGroupMember(ctx, privGrp.GroupID, stranger.UID) {
		t.Fatalf("P0-SRV-5: banned user must NOT be added to group")
	}

	// When allow_group_invite_link=false, non-admin owner cannot create chatlist invite!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowGroupInviteLink = false
	_ = st.UpdateSettings(ctx, sys)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites", aliceTok, map[string]any{
		"title":     "Blocked By Flag",
		"group_ids": []string{privGrp.GroupID},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-5: expected 403 when allow_group_invite_link=false, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound17ScreenshotConfigAndAntiDeleteREST(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")

	// 1. /api/v1/config/public exposes enable_screenshot_notify=true, version=4.6.8, and is_admin per caller!
	memCfgRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	var memCfg map[string]any
	_ = json.Unmarshal(memCfgRec.Body.Bytes(), &memCfg)
	if memCfg["version"] != "4.6.11" || memCfg["enable_screenshot_notify"] != true || memCfg["is_admin"] != false {
		t.Fatalf("unexpected member public config: %+v", memCfg)
	}
	feats, _ := memCfg["features"].(map[string]any)
	if feats["enable_screenshot_notify"] != true {
		t.Fatalf("expected features.enable_screenshot_notify=true, got %+v", feats)
	}

	admCfgRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", adminTok, nil)
	var admCfg map[string]any
	_ = json.Unmarshal(admCfgRec.Body.Bytes(), &admCfg)
	if admCfg["is_admin"] != true {
		t.Fatalf("expected is_admin=true for admin token, got %+v", admCfg)
	}

	// 2. PATCH /api/v1/admin/settings toggles enable_screenshot_notify=false and broadcasts config.updated!
	wsCh := make(chan wshub.Event, 16)
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		select {
		case wsCh <- evt:
		default:
		}
	})

	patchRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"enable_screenshot_notify": false,
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch enable_screenshot_notify failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	deadlineCfg := time.After(time.Second)
	gotCfgEvt := false
	for !gotCfgEvt {
		select {
		case evt := <-wsCh:
			if evt.Type == "config.updated" {
				if !strings.Contains(string(evt.Payload), `"enable_screenshot_notify":false`) {
					t.Fatalf("expected config.updated broadcast with enable_screenshot_notify=false, got %s", string(evt.Payload))
				}
				gotCfgEvt = true
			}
		case <-deadlineCfg:
			t.Fatalf("timed out waiting for config.updated broadcast")
		}
	}

	// 3. R17-D3: Non-admin REST recall/delete of screenshot_taken service message is strictly rejected!
	dmKey := auditChannelKey(alice.UID, bob.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r17_sn_rest",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: `{"type":13,"service_action":"screenshot_taken","actor_uid":"` + alice.UID + `"}`,
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", aliceTok, map[string]any{
		"message_id": "msg_r17_sn_rest", "channel_id": bob.UID, "channel_type": 1, "revoke": false,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("R17-D3: expected 403 on member local delete of screenshot_taken, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", aliceTok, map[string]any{
		"message_id": "msg_r17_sn_rest", "channel_id": bob.UID, "channel_type": 1, "revoke": true,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("R17-D3: expected 403 on member global recall of screenshot_taken, got %d %s", rec.Code, rec.Body.String())
	}
	// Admin CAN recall it!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", adminTok, map[string]any{
		"message_id": "msg_r17_sn_rest", "revoke": true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected admin recall of screenshot_taken to succeed, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound17UpdaterHTTPSPrefsMergeP1AndStoriesREST(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	stranger := &models.User{
		UID:      "u_r17_p1_stranger",
		Username: "r17_p1_stranger",
		Nickname: "P1Stranger",
		Phone:    "13900001111",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, stranger)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_r17_p1_str", UID: stranger.UID, Platform: "web", DeviceName: "Test", LastActiveAt: time.Now()})
	strangerTok, _ := srv.signJWTWithSession(stranger, "sess_r17_p1_str")

	// ==================== P1-SRV-1: Message Search Sanitizes Sender Phone ====================
	phoneOwner := &models.User{
		UID:      "u_r17_phone_owner",
		Username: "r17_phone_owner",
		Nickname: "PhoneOwner",
		Phone:    "13812345678",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, phoneOwner)
	_ = st.SetUserPrivacyRule(ctx, phoneOwner.UID, models.PrivacyKeyPhoneNumber, models.PrivacyRule{Visibility: "nobody"})
	searchGrp := &models.Group{GroupID: "g_r17_search", Name: "SearchGrp", OwnerUID: phoneOwner.UID, MemberUIDs: []string{phoneOwner.UID, bob.UID}}
	_ = st.CreateGroup(ctx, searchGrp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r17_search_1",
		ChannelID:   searchGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     phoneOwner.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"unique_r17_search_token"}`,
		CreatedAt:   time.Now(),
	})
	searchRec := doReq(t, h, http.MethodGet, "/api/v1/messages/search?q=unique_r17_search_token&channel_id="+searchGrp.GroupID+"&channel_type=2", bobTok, nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search failed: %d %s", searchRec.Code, searchRec.Body.String())
	}
	if strings.Contains(searchRec.Body.String(), "13812345678") {
		t.Fatalf("P1-SRV-1 REGRESSION: plaintext phone leaked in /api/v1/messages/search: %s", searchRec.Body.String())
	}

	// ==================== P1-SRV-3: ChannelPref Partial Merge ====================
	muteTS := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:          alice.UID,
		ChannelID:        bob.UID,
		ChannelType:      models.ChannelTypePerson,
		IsMuted:          true,
		MuteUntil:        &muteTS,
		AutoDeleteTTLSec: 3600,
		ProtectContent:   true,
		ThemeEmoticon:    "🌙",
	})
	prefRec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"is_pinned":    true,
	})
	if prefRec.Code != http.StatusOK {
		t.Fatalf("upsert channel pref failed: %d %s", prefRec.Code, prefRec.Body.String())
	}
	gotPref, found, _ := st.GetChannelPref(ctx, alice.UID, bob.UID, models.ChannelTypePerson)
	if !found || !gotPref.IsPinned || !gotPref.ProtectContent || gotPref.AutoDeleteTTLSec != 3600 || !gotPref.IsMuted || gotPref.MuteUntil == nil || gotPref.ThemeEmoticon != "🌙" {
		t.Fatalf("P1-SRV-3 REGRESSION: partial channel-pref update wiped existing fields: %+v", gotPref)
	}

	// ==================== P1-SRV-4: Updater HTTPS Normalization ====================
	srv.cfg.DownloadsCDNBaseURL = "https://cdn.aiwl2027.com/downloads/tdesktop"
	srv.cfg.PublicAPIURL = "http://127.0.0.1:18800"
	wsCh := make(chan wshub.Event, 32)
	bobWSCh := make(chan wshub.Event, 32)
	srv.hub.AddEventListener(func(uids []string, evt wshub.Event) {
		if len(uids) == 0 {
			select {
			case wsCh <- evt:
			default:
			}
			return
		}
		for _, uid := range uids {
			if uid == alice.UID {
				select {
				case wsCh <- evt:
				default:
				}
			}
			if uid == bob.UID {
				select {
				case bobWSCh <- evt:
				default:
				}
			}
		}
	})

	relRec := doReq(t, h, http.MethodPost, "/api/v1/admin/releases", adminTok, map[string]any{
		"platform":     "ios",
		"version_name": "4.0.16",
		"version_code": 4000016,
		"download_url": "/downloads/ios/FaDianBao-4.0.16.ipa",
		"fallback_url": "http://10.0.0.1:18800/downloads/ios/fallback.ipa",
	})
	if relRec.Code != http.StatusCreated {
		t.Fatalf("create release failed: %d %s", relRec.Code, relRec.Body.String())
	}
	updDeadline := time.After(time.Second)
	gotUpdEvt := false
	for !gotUpdEvt {
		select {
		case evt := <-wsCh:
			if evt.Type == "app.update_available" {
				if !strings.Contains(string(evt.Payload), "https://cdn.aiwl2027.com/downloads/ios/FaDianBao-4.0.16.ipa") ||
					!strings.Contains(string(evt.Payload), "https://cdn.aiwl2027.com/downloads/ios/fallback.ipa") {
					t.Fatalf("P1-SRV-4: expected HTTPS URLs in app.update_available WS broadcast, got %s", string(evt.Payload))
				}
				gotUpdEvt = true
			}
		case <-updDeadline:
			t.Fatalf("timed out waiting for app.update_available")
		}
	}
	chkRec := doReq(t, h, http.MethodGet, "/api/v1/updater/check?platform=ios&version=4.0.15", "", nil)
	var chk map[string]any
	_ = json.Unmarshal(chkRec.Body.Bytes(), &chk)
	if chk["download_url"] != "https://cdn.aiwl2027.com/downloads/ios/FaDianBao-4.0.16.ipa" {
		t.Fatalf("P1-SRV-4: unexpected download_url: %v", chk["download_url"])
	}
	latestMap, _ := chk["latest"].(map[string]any)
	if latestMap["download_url"] != "https://cdn.aiwl2027.com/downloads/ios/FaDianBao-4.0.16.ipa" ||
		latestMap["fallback_url"] != "https://cdn.aiwl2027.com/downloads/ios/fallback.ipa" {
		t.Fatalf("P1-SRV-4: unexpected latest URLs: %+v", latestMap)
	}

	// ==================== P1-SRV-5: Cross-Channel Comments IDOR & Profile Photos Privacy ====================
	chA := &models.Group{GroupID: "g_r17_chA", Name: "ChA", Kind: models.GroupKindChannel, OwnerUID: alice.UID, MemberUIDs: []string{alice.UID, bob.UID}}
	chB := &models.Group{GroupID: "g_r17_chB", Name: "ChB", Kind: models.GroupKindChannel, OwnerUID: alice.UID, MemberUIDs: []string{alice.UID}}
	_ = st.CreateGroup(ctx, chA)
	_ = st.CreateGroup(ctx, chB)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "post_chB_1",
		ChannelID:   chB.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"private chB post"}`,
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodGet, "/api/v1/channels/"+chA.GroupID+"/posts/post_chB_1/comments", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SRV-5: expected 403 on cross-channel comments read, got %d %s", rec.Code, rec.Body.String())
	}

	_ = st.AddUserProfilePhoto(ctx, &models.UserProfilePhoto{UserUID: alice.UID, URL: "/api/v1/media/ph_hist_1", IsPrimary: true})
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "contacts"})
	phRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID+"/photos", strangerTok, nil)
	if phRec.Code != http.StatusOK {
		t.Fatalf("P1-SRV-5: expected 200 on /photos, got %d %s", phRec.Code, phRec.Body.String())
	}
	var phResp struct {
		Photos []models.UserProfilePhoto `json:"photos"`
	}
	_ = json.Unmarshal(phRec.Body.Bytes(), &phResp)
	if len(phResp.Photos) != 0 {
		t.Fatalf("P1-SRV-5: expected empty profile photos for non-contact under contacts privacy, got %+v", phResp.Photos)
	}
	// Reset privacy to everybody, verify stranger sees photo; then block stranger -> empty!
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "everybody"})
	phAllowRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID+"/photos", strangerTok, nil)
	phResp.Photos = nil
	_ = json.Unmarshal(phAllowRec.Body.Bytes(), &phResp)
	if len(phResp.Photos) != 1 {
		t.Fatalf("P1-SRV-5: expected 1 profile photo under everybody privacy, got %+v body=%s", phResp.Photos, phAllowRec.Body.String())
	}
	_ = st.BlockUser(ctx, alice.UID, stranger.UID)
	phBlockedRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID+"/photos", strangerTok, nil)
	phResp.Photos = nil
	_ = json.Unmarshal(phBlockedRec.Body.Bytes(), &phResp)
	if len(phResp.Photos) != 0 {
		t.Fatalf("P1-SRV-5: expected empty profile photos for blocked viewer, got %+v", phResp.Photos)
	}
	_ = st.UnblockUser(ctx, alice.UID, stranger.UID)

	// ==================== P1-SRV-6: REST 1v1 Protect Content peerPayload ====================
	for len(bobWSCh) > 0 {
		<-bobWSCh
	}
	pcRec := doReq(t, h, http.MethodPost, "/api/v1/messages/toggle-noforwards", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"enabled":      true,
	})
	if pcRec.Code != http.StatusOK {
		t.Fatalf("protect-content failed: %d %s", pcRec.Code, pcRec.Body.String())
	}
	pcDeadline := time.After(time.Second)
	gotPeerNF := false
	for !gotPeerNF {
		select {
		case evt := <-bobWSCh:
			if evt.Type == "noforwards.updated" {
				var p map[string]any
				_ = json.Unmarshal(evt.Payload, &p)
				if p["peer_uid"] != bob.UID || p["skip_mtproto_bridge"] != true {
					t.Fatalf("P1-SRV-6 REGRESSION: bad peerPayload=%+v", p)
				}
				gotPeerNF = true
			}
		case <-pcDeadline:
			t.Fatalf("timed out waiting for peerPayload on bobWSCh")
		}
	}

	// ==================== P1-SRV-2 & New Stories REST Endpoints ====================
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "fid_r17_st1", UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg", SizeBytes: 100, Width: 720, Height: 1280, CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "fid_r17_st2_vid", UploaderUID: alice.UID, Kind: "video", MimeType: "video/mp4", SizeBytes: 200, Width: 720, Height: 1280, DurationMS: 12000, CreatedAt: time.Now(),
	})

	// 1. Create story with allow/block lists & noforwards=true -> Bob's feed strips allow/block lists!
	st1Rec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_file_id":  "fid_r17_st1",
		"media_type":     "photo",
		"caption":        "private allowlist story",
		"privacy":        "selected",
		"allow_user_ids": []string{bob.UID},
		"block_user_ids": []string{stranger.UID},
		"noforwards":     true,
	})
	if st1Rec.Code != http.StatusCreated {
		t.Fatalf("create story 1 failed: %d %s", st1Rec.Code, st1Rec.Body.String())
	}
	var st1Resp struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(st1Rec.Body.Bytes(), &st1Resp)

	bobFeedRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed", bobTok, nil)
	var bobFeed struct {
		Stories         []models.UserStory `json:"stories"`
		HiddenOwnerUIDs []string           `json:"hidden_owner_uids"`
	}
	_ = json.Unmarshal(bobFeedRec.Body.Bytes(), &bobFeed)
	if len(bobFeed.Stories) != 1 {
		t.Fatalf("expected 1 story in Bob's feed, got %d", len(bobFeed.Stories))
	}
	if len(bobFeed.Stories[0].AllowUserIDs) != 0 || len(bobFeed.Stories[0].BlockUserIDs) != 0 {
		t.Fatalf("P1-SRV-2 REGRESSION: AllowUserIDs/BlockUserIDs leaked to non-owner: %+v", bobFeed.Stories[0])
	}

	// 2. Repost restricted story -> 403 STORY_FORWARDS_RESTRICTED; repost allowed story -> 201!
	repostBlockedRec := doReq(t, h, http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"repost_story_id": st1Resp.Story.StoryID,
		"caption":         "repost attempt",
	})
	if repostBlockedRec.Code != http.StatusForbidden || !strings.Contains(repostBlockedRec.Body.String(), "STORY_FORWARDS_RESTRICTED") {
		t.Fatalf("expected 403 STORY_FORWARDS_RESTRICTED on protected repost, got %d %s", repostBlockedRec.Code, repostBlockedRec.Body.String())
	}
	// Update story media via PATCH (reject >30s duration, succeed on 12s video) and allow forwards!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/stories/"+st1Resp.Story.StoryID, aliceTok, map[string]any{
		"media_file_id": "fid_r17_st2_vid",
		"media_type":    "video",
		"duration":      45.0,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when PATCH story video duration exceeds story_max_video_sec, got %d %s", rec.Code, rec.Body.String())
	}
	patchMediaRec := doReq(t, h, http.MethodPatch, "/api/v1/stories/"+st1Resp.Story.StoryID, aliceTok, map[string]any{
		"media_file_id": "fid_r17_st2_vid",
		"media_type":    "video",
		"duration":      12.0,
		"noforwards":    false,
	})
	if patchMediaRec.Code != http.StatusOK {
		t.Fatalf("PATCH story media failed: %d %s", patchMediaRec.Code, patchMediaRec.Body.String())
	}
	var patchedStory struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(patchMediaRec.Body.Bytes(), &patchedStory)
	if patchedStory.Story.MediaFileID != "fid_r17_st2_vid" || patchedStory.Story.MediaType != "video" || patchedStory.Story.DurationMS != 12000 {
		t.Fatalf("expected updated media fields on PATCH story, got %+v", patchedStory.Story)
	}
	repostOKRec := doReq(t, h, http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"repost_story_id": st1Resp.Story.StoryID,
		"caption":         "reposted!",
	})
	if repostOKRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on allowed repost, got %d %s", repostOKRec.Code, repostOKRec.Body.String())
	}

	// 3. Close-Friends, Blocklist, and Hidden-Peer REST endpoints!
	if rec := doReq(t, h, http.MethodPut, "/api/v1/stories/close-friends", aliceTok, map[string]any{
		"user_ids": []string{bob.UID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT close-friends failed: %d %s", rec.Code, rec.Body.String())
	}
	cfGetRec := doReq(t, h, http.MethodGet, "/api/v1/stories/close-friends", aliceTok, nil)
	if !strings.Contains(cfGetRec.Body.String(), bob.UID) {
		t.Fatalf("expected bob in close-friends, got %s", cfGetRec.Body.String())
	}
	// Close-friends story with empty allow_user_ids is visible to Bob via user_story_preferences!
	cfStoryRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_file_id": "fid_r17_st1",
		"media_type":    "photo",
		"privacy":       "close_friends",
	})
	if cfStoryRec.Code != http.StatusCreated {
		t.Fatalf("create close_friends story failed: %d %s", cfStoryRec.Code, cfStoryRec.Body.String())
	}
	var cfStory struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(cfStoryRec.Body.Bytes(), &cfStory)
	if rec := doReq(t, h, http.MethodGet, "/api/v1/stories/peer/"+alice.UID, bobTok, nil); !strings.Contains(rec.Body.String(), cfStory.Story.StoryID) {
		t.Fatalf("expected Bob to see close_friends story via user_story_preferences")
	}

	// Put Bob in Alice's story blocklist -> Bob can no longer see Alice's stories!
	if rec := doReq(t, h, http.MethodPut, "/api/v1/stories/blocklist", aliceTok, map[string]any{
		"user_ids": []string{bob.UID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT blocklist failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/stories/blocklist", aliceTok, nil); !strings.Contains(rec.Body.String(), bob.UID) {
		t.Fatalf("expected bob in GET blocklist, got %s", rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/stories/peer/"+alice.UID, bobTok, nil); strings.Contains(rec.Body.String(), cfStory.Story.StoryID) {
		t.Fatalf("expected story blocklist to hide Alice's stories from Bob")
	}
	// Clear blocklist, then Bob hides Alice via POST /api/v1/stories/peers/{uid}/hidden!
	_ = doReq(t, h, http.MethodPut, "/api/v1/stories/blocklist", aliceTok, map[string]any{"user_ids": []string{}})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/stories/peers/"+alice.UID+"/hidden", bobTok, map[string]any{"hidden": true}); rec.Code != http.StatusOK {
		t.Fatalf("POST hidden peer failed: %d %s", rec.Code, rec.Body.String())
	}
	feedAfterHide := doReq(t, h, http.MethodGet, "/api/v1/stories/feed", bobTok, nil)
	_ = json.Unmarshal(feedAfterHide.Body.Bytes(), &bobFeed)
	for _, sItem := range bobFeed.Stories {
		if sItem.UserUID == alice.UID {
			t.Fatalf("expected Alice's stories excluded from default feed when hidden")
		}
	}
	if len(bobFeed.HiddenOwnerUIDs) != 1 || bobFeed.HiddenOwnerUIDs[0] != alice.UID {
		t.Fatalf("expected hidden_owner_uids=[%s], got %+v", alice.UID, bobFeed.HiddenOwnerUIDs)
	}
	hiddenOnlyRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed?hidden=true", bobTok, nil)
	var hiddenFeed struct {
		Stories []models.UserStory `json:"stories"`
	}
	_ = json.Unmarshal(hiddenOnlyRec.Body.Bytes(), &hiddenFeed)
	if len(hiddenFeed.Stories) == 0 || hiddenFeed.Stories[0].UserUID != alice.UID {
		t.Fatalf("expected Alice's stories in ?hidden=true feed, got %+v", hiddenFeed.Stories)
	}

	// 4. P1-SRV-2: Admin delete story global WS broadcast strips full `story` object and carries `reason: "admin_deleted"`!
	// Drain any prior events on wsCh
	for len(wsCh) > 0 {
		<-wsCh
	}
	delRec := doReq(t, h, http.MethodDelete, "/api/v1/admin/stories/"+st1Resp.Story.StoryID, adminTok, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("admin delete story failed: %d %s", delRec.Code, delRec.Body.String())
	}
	deadline := time.After(time.Second)
	foundAdminDel := false
	for !foundAdminDel {
		select {
		case evt := <-wsCh:
			if evt.Type == "story.updated" {
				var p map[string]any
				if json.Unmarshal(evt.Payload, &p) == nil && p["reason"] == "admin_deleted" {
					if _, leakedStory := p["story"]; leakedStory {
						t.Fatalf("P1-SRV-2 REGRESSION: admin delete broadcast leaked full story object: %s", string(evt.Payload))
					}
					if p["story_id"] != st1Resp.Story.StoryID || p["owner_uid"] != alice.UID {
						t.Fatalf("unexpected admin delete payload: %+v", p)
					}
					foundAdminDel = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for admin delete story.updated broadcast")
		}
	}
}

func TestRound17GatekeeperRemediation(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	stranger := &models.User{UID: "u_r17_gk_str", Username: "r17_gk_str", Nickname: "GKStranger", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, stranger)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_r17_gk_str", UID: stranger.UID, Platform: "web", DeviceName: "Test", LastActiveAt: time.Now()})
	strangerTok, _ := srv.signJWTWithSession(stranger, "sess_r17_gk_str")

	// ==================== P0-GATE-1: Story REST Media Signing Oracle & Protect Content ====================
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "fid_gk_alice_secret", UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg", SizeBytes: 123, CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "fid_gk_stranger_own", UploaderUID: stranger.UID, Kind: "image", MimeType: "image/jpeg", SizeBytes: 123, CreatedAt: time.Now(),
	})
	// 1. Stranger tries POST /api/v1/stories using Alice's private media via media_url, media_file_id, thumb_url, or mismatched pair -> ALL 403!
	for name, payload := range map[string]map[string]any{
		"media_url_oracle":   {"media_url": "/api/v1/media/fid_gk_alice_secret", "media_type": "photo"},
		"media_fid_oracle":   {"media_file_id": "fid_gk_alice_secret", "media_type": "photo"},
		"thumb_url_oracle":   {"media_file_id": "fid_gk_stranger_own", "thumb_url": "/api/v1/media/fid_gk_alice_secret/m", "media_type": "photo"},
		"mismatch_fid_url":   {"media_file_id": "fid_gk_stranger_own", "media_url": "/api/v1/media/fid_gk_alice_secret", "media_type": "photo"},
		"unknown_local_fid":  {"media_url": "/api/v1/media/fid_nonexistent_probe", "media_type": "photo"},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/stories", strangerTok, payload)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("P0-GATE-1 POST (%s): expected 403, got %d %s", name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "sig=") {
			t.Fatalf("P0-GATE-1 POST (%s): leaked signed URL in response: %s", name, rec.Body.String())
		}
	}

	// 2. Stranger creates own valid story, then attempts PATCH with Alice's media_url or thumb_url -> 403!
	ownRec := doReq(t, h, http.MethodPost, "/api/v1/stories", strangerTok, map[string]any{
		"media_file_id": "fid_gk_stranger_own", "media_type": "photo", "caption": "own",
	})
	if ownRec.Code != http.StatusCreated {
		t.Fatalf("stranger own story create failed: %d %s", ownRec.Code, ownRec.Body.String())
	}
	var ownSt struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(ownRec.Body.Bytes(), &ownSt)
	for name, payload := range map[string]map[string]any{
		"patch_media_url": {"media_url": "/api/v1/media/fid_gk_alice_secret"},
		"patch_thumb_url": {"thumb_url": "/api/v1/media/fid_gk_alice_secret/poster"},
		"patch_mismatch":  {"media_file_id": "fid_gk_stranger_own", "media_url": "/api/v1/media/fid_gk_alice_secret"},
	} {
		rec := doReq(t, h, http.MethodPatch, "/api/v1/stories/"+ownSt.Story.StoryID, strangerTok, payload)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("P0-GATE-1 PATCH (%s): expected 403, got %d %s", name, rec.Code, rec.Body.String())
		}
	}

	// 3. Alice posts noforwards=true story visible to Bob -> Bob CANNOT reuse its media_file_id to mint an unprotected story!
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")
	protStoryRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_file_id": "fid_gk_alice_secret", "media_type": "photo", "caption": "protected", "noforwards": true,
	})
	if protStoryRec.Code != http.StatusCreated {
		t.Fatalf("alice protected story create failed: %d %s", protStoryRec.Code, protStoryRec.Body.String())
	}
	var protSt struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(protStoryRec.Body.Bytes(), &protSt)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"media_file_id": "fid_gk_alice_secret", "media_type": "photo", "noforwards": false,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-GATE-1 protected story media reuse: expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P1-GATE-1: REST POST /api/v1/messages/edit Blocks screenshot_taken ====================
	dmKey := auditChannelKey(alice.UID, bob.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r17_gk_sn_edit",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: `{"type":13,"service_action":"screenshot_taken","actor_uid":"` + alice.UID + `"}`,
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": "msg_r17_gk_sn_edit", "channel_id": bob.UID, "channel_type": 1, "new_text": "tampered",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-GATE-1: expected 403 editing screenshot_taken via REST, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P1-GATE-3: Stories Feed Returns Both hidden_owner_uids & hidden_peer_uids ====================
	_ = doReq(t, h, http.MethodPost, "/api/v1/stories/peers/"+alice.UID+"/hidden", bobTok, map[string]any{"hidden": true})
	feedRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed?hidden=true", bobTok, nil)
	var feedJSON map[string]any
	_ = json.Unmarshal(feedRec.Body.Bytes(), &feedJSON)
	if !strings.Contains(feedRec.Body.String(), `"hidden_owner_uids"`) || !strings.Contains(feedRec.Body.String(), `"hidden_peer_uids"`) {
		t.Fatalf("P1-GATE-3: expected both hidden_owner_uids and hidden_peer_uids, got %s", feedRec.Body.String())
	}

	// ==================== P2-GATE-1: reportStory Preserves target_id & snippet ====================
	repRec := doReq(t, h, http.MethodPost, "/api/v1/reports", bobTok, map[string]any{
		"target_type": "story",
		"target_id":   protSt.Story.StoryID,
		"reason":      "spam",
		"comment":     "story report test",
	})
	if repRec.Code != http.StatusCreated && repRec.Code != http.StatusOK {
		t.Fatalf("P2-GATE-1 story report failed: %d %s", repRec.Code, repRec.Body.String())
	}
	if !strings.Contains(repRec.Body.String(), "story:"+protSt.Story.StoryID) || !strings.Contains(repRec.Body.String(), "[动态]") {
		t.Fatalf("P2-GATE-1: expected story:<id> and snippet in report, got %s", repRec.Body.String())
	}
}

