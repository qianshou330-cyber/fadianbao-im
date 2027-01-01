package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound30_REST_2FA_Challenge_Verify_And_Account2FA(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. Initially 2FA is disabled.
	get0 := doReq(t, h, http.MethodGet, "/api/v1/account/2fa", aliceTok, nil)
	if get0.Code != http.StatusOK {
		t.Fatalf("GET /account/2fa failed: %d %s", get0.Code, get0.Body.String())
	}
	var st0 map[string]any
	_ = json.Unmarshal(get0.Body.Bytes(), &st0)
	if st0["enabled"] != false || st0["has_password"] != false {
		t.Fatalf("expected initial 2FA disabled, got %+v", st0)
	}

	// 2. Enable 2FA password with hint.
	setRec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"new_password": "MySecret2FA!2026",
		"hint":         "initial-hint",
	})
	if setRec.Code != http.StatusOK {
		t.Fatalf("POST /account/2fa enable failed: %d %s", setRec.Code, setRec.Body.String())
	}
	get1 := doReq(t, h, http.MethodGet, "/api/v1/account/2fa", aliceTok, nil)
	var st1 map[string]any
	_ = json.Unmarshal(get1.Body.Bytes(), &st1)
	if st1["enabled"] != true || st1["has_password"] != true || st1["hint"] != "initial-hint" {
		t.Fatalf("expected 2FA enabled with initial-hint, got %+v", st1)
	}

	// 3. check_only=true verifies password without deleting 2FA.
	chkBad := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "wrong-password",
		"check_only":       true,
	})
	if chkBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 PASSWORD_HASH_INVALID on check_only bad password, got %d %s", chkBad.Code, chkBad.Body.String())
	}
	chkOk := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "MySecret2FA!2026",
		"check_only":       true,
	})
	if chkOk.Code != http.StatusOK {
		t.Fatalf("expected 200 on check_only valid password, got %d %s", chkOk.Code, chkOk.Body.String())
	}

	// 4. SRV-P1-9: Empty new_password with disable=false MUST update hint ONLY and NEVER disable 2FA!
	hintRec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "MySecret2FA!2026",
		"new_password":     "",
		"hint":             "updated-hint-only",
		"disable":          false,
	})
	if hintRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on hint-only update, got %d %s", hintRec.Code, hintRec.Body.String())
	}
	get2 := doReq(t, h, http.MethodGet, "/api/v1/account/2fa", aliceTok, nil)
	var st2 map[string]any
	_ = json.Unmarshal(get2.Body.Bytes(), &st2)
	if st2["enabled"] != true || st2["hint"] != "updated-hint-only" {
		t.Fatalf("SRV-P1-9 REGRESSION: hint-only update corrupted or disabled 2FA: %+v", st2)
	}

	// 5. SRV-P0-1: REST login for 2FA-enabled user MUST return 401 SESSION_PASSWORD_NEEDED + pending_token + hint.
	aliceUser, _ := st.GetUserByUID(ctx, "u_r6_alice")
	if aliceUser == nil {
		t.Fatalf("missing u_r6_alice")
	}
	loginChallenge := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": aliceUser.Username,
		"password": "MemberPass123!",
	})
	if loginChallenge.Code != http.StatusUnauthorized {
		t.Fatalf("SRV-P0-1 REGRESSION: expected 401 SESSION_PASSWORD_NEEDED for 2FA user, got %d %s", loginChallenge.Code, loginChallenge.Body.String())
	}
	var chBody map[string]any
	_ = json.Unmarshal(loginChallenge.Body.Bytes(), &chBody)
	pendingTok, _ := chBody["pending_token"].(string)
	if chBody["code"] != "SESSION_PASSWORD_NEEDED" || chBody["two_fa_required"] != true || pendingTok == "" || chBody["hint"] != "updated-hint-only" {
		t.Fatalf("unexpected 2FA login challenge payload: %+v", chBody)
	}

	// 6. POST /api/v1/auth/2fa/verify: wrong password -> 400 PASSWORD_HASH_INVALID; right password -> 200 token + user.
	verifyBad := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pendingTok,
		"password":      "Wrong2FA!",
	})
	if verifyBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 PASSWORD_HASH_INVALID on bad 2FA verify, got %d %s", verifyBad.Code, verifyBad.Body.String())
	}
	verifyOk := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pendingTok,
		"password":      "MySecret2FA!2026",
	})
	if verifyOk.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid 2FA verify, got %d %s", verifyOk.Code, verifyOk.Body.String())
	}
	var verBody map[string]any
	_ = json.Unmarshal(verifyOk.Body.Bytes(), &verBody)
	if tok, _ := verBody["token"].(string); tok == "" {
		t.Fatalf("expected issued JWT token after 2FA verify, got %+v", verBody)
	}

	// 7. Non-2FA user (Bob) still logs in normally with HTTP 200.
	bobUser, _ := st.GetUserByUID(ctx, "u_r6_bob")
	bobLogin := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": bobUser.Username,
		"password": "MemberPass123!",
	})
	if bobLogin.Code != http.StatusOK {
		t.Fatalf("expected 200 normal login for non-2FA user, got %d %s", bobLogin.Code, bobLogin.Body.String())
	}
	_ = bobTok

	// 8. Explicit disable=true turns off 2FA and allows direct 200 login again.
	disRec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "MySecret2FA!2026",
		"disable":          true,
	})
	if disRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on explicit 2FA disable, got %d %s", disRec.Code, disRec.Body.String())
	}
	loginDirect := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": aliceUser.Username,
		"password": "MemberPass123!",
	})
	if loginDirect.Code != http.StatusOK {
		t.Fatalf("expected 200 direct login after 2FA disabled, got %d %s", loginDirect.Code, loginDirect.Body.String())
	}
}

func TestRound30_REST_Succession_AutoDeleteAlias_AIToneCrossUserSave_And_TTLTranscribeBlock(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Enable AI tools & voice transcription & auto-delete for tests.
	_ = adminTok
	curSettings, _ := st.GetSettings(ctx)
	curSettings.AIAPIURL = "https://api.example-ai.com/v1"
	curSettings.AIAPIKey = "sk-r30-test-key"
	curSettings.AIModel = "deepseek-chat"
	curSettings.Features.AllowAITools = true
	curSettings.Features.AllowVoiceTranscription = true
	curSettings.Features.AllowAutoDelete = true
	_ = st.UpdateSettings(ctx, curSettings)

	// 1. Future creator endpoint + 7-day owner-leave succession + rejoin cancellation + day-7 settlement without self-transfer (SRV-P1-6).
	grp := &models.Group{
		GroupID:    "g_r30_succ",
		Name:       "Round30 Succession Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	_ = st.SetGroupAdmin(ctx, grp.GroupID, "u_r6_bob", "u_r6_alice", "admin", nil, "")

	fcRec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+grp.GroupID+"/future-creator", aliceTok, nil)
	if fcRec.Code != http.StatusOK {
		t.Fatalf("GET future-creator failed: %d %s", fcRec.Code, fcRec.Body.String())
	}
	var fcBody map[string]any
	_ = json.Unmarshal(fcRec.Body.Bytes(), &fcBody)
	if fcBody["user_uid"] != "u_r6_bob" {
		t.Fatalf("expected future creator u_r6_bob, got %+v", fcBody)
	}

	// Owner leaves via REST -> 7-day grace preserves OwnerUID while setting PendingCreatorUID=u_r6_bob.
	leaveRec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_alice", aliceTok, nil)
	if leaveRec.Code != http.StatusOK {
		t.Fatalf("owner leave failed: %d %s", leaveRec.Code, leaveRec.Body.String())
	}
	gAfterLeave, _ := st.GetGroup(ctx, grp.GroupID)
	if gAfterLeave.OwnerUID != "u_r6_alice" || gAfterLeave.PendingCreatorUID != "u_r6_bob" || gAfterLeave.PendingCreatorAt == nil {
		t.Fatalf("SRV-P1-6: expected OwnerUID=u_r6_alice & PendingCreatorUID=u_r6_bob during grace, got %+v", gAfterLeave)
	}
	if gAfterLeave.IsActiveOwner("u_r6_alice") {
		t.Fatalf("SRV-P1-6: departed owner must not be IsActiveOwner")
	}

	// Departing owner rejoins within 7 days -> PendingCreatorUID cleared!
	if err := st.AddGroupMembers(ctx, grp.GroupID, []string{"u_r6_alice"}); err != nil {
		t.Fatalf("owner rejoin failed: %v", err)
	}
	gAfterRejoin, _ := st.GetGroup(ctx, grp.GroupID)
	if gAfterRejoin.PendingCreatorUID != "" || gAfterRejoin.PendingCreatorAt != nil || !gAfterRejoin.IsActiveOwner("u_r6_alice") {
		t.Fatalf("SRV-P1-6: expected rejoin to cancel pending creator, got %+v", gAfterRejoin)
	}

	// Owner leaves again and 7 days elapse -> SettlePendingGroupCreators transfers cleanly (u_r6_alice -> u_r6_bob).
	leave2 := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_alice", aliceTok, nil)
	if leave2.Code != http.StatusOK {
		t.Fatalf("second owner leave failed: %d %s", leave2.Code, leave2.Body.String())
	}
	oldAt := time.Now().Add(-8 * 24 * time.Hour)
	_ = st.SetGroupPendingCreator(ctx, grp.GroupID, "u_r6_bob", &oldAt)
	if n := srv.SettlePendingGroupCreators(ctx, time.Now().UTC()); n != 1 {
		t.Fatalf("expected 1 settled pending creator, got %d", n)
	}
	gSettled, _ := st.GetGroup(ctx, grp.GroupID)
	if gSettled.OwnerUID != "u_r6_bob" || gSettled.PendingCreatorUID != "" {
		t.Fatalf("expected OwnerUID=u_r6_bob after day-7 settlement, got %+v", gSettled)
	}

	// 2. POST /api/v1/channels/auto-delete accepts fallback alias ttl_sec.
	adRec := doReq(t, h, http.MethodPost, "/api/v1/channels/auto-delete", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"ttl_sec":      86400,
	})
	if adRec.Code != http.StatusOK {
		t.Fatalf("auto-delete with ttl_sec alias failed: %d %s", adRec.Code, adRec.Body.String())
	}
	pref, okPref, _ := st.GetChannelPref(ctx, "u_r6_alice", "u_r6_bob", models.ChannelTypePerson)
	if !okPref || pref.AutoDeleteTTLSec != 86400 {
		t.Fatalf("expected AutoDeleteTTLSec=86400 via ttl_sec alias, got %+v (ok=%v)", pref, okPref)
	}

	// 3. PATCH /api/v1/ai/tones/{id} allows non-owner (Bob) to save/unsave while blocking field edits.
	createTone := doReq(t, h, http.MethodPost, "/api/v1/ai/tones", aliceTok, map[string]any{
		"title":  "R30 Executive",
		"prompt": "Write like a concise executive",
	})
	if createTone.Code != http.StatusOK && createTone.Code != http.StatusCreated {
		t.Fatalf("create AI tone failed: %d %s", createTone.Code, createTone.Body.String())
	}
	var ctBody struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(createTone.Body.Bytes(), &ctBody)
	toneID := ctBody.Tone.ID
	toneIDStr := strconv.FormatInt(toneID, 10)

	// SRV-R31-07: Numeric auto-increment ID save by non-owner MUST be blocked (404), while slug save succeeds without leaking Prompt.
	bobSaveNumeric := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+toneIDStr, bobTok, map[string]any{"save": true})
	if bobSaveNumeric.Code != http.StatusNotFound {
		t.Fatalf("SRV-R31-07: expected 404 when non-owner saves tone via numeric ID, got %d %s", bobSaveNumeric.Code, bobSaveNumeric.Body.String())
	}
	bobSave := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+ctBody.Tone.Slug, bobTok, map[string]any{"save": true})
	if bobSave.Code != http.StatusOK {
		t.Fatalf("non-owner save tone via slug failed: %d %s", bobSave.Code, bobSave.Body.String())
	}
	var saveResp struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(bobSave.Body.Bytes(), &saveResp)
	if saveResp.Tone.Prompt != "" {
		t.Fatalf("SRV-R31-07: expected non-owner save response to strip Prompt, got %q", saveResp.Tone.Prompt)
	}
	bobList := doReq(t, h, http.MethodGet, "/api/v1/ai/tones", bobTok, nil)
	var listBody struct {
		Tones []models.AIComposeTone `json:"tones"`
	}
	_ = json.Unmarshal(bobList.Body.Bytes(), &listBody)
	foundSaved := false
	for _, tn := range listBody.Tones {
		if tn.ID == toneID {
			foundSaved = true
			if tn.Prompt != "" {
				t.Fatalf("SRV-R31-07: expected non-owner list response to strip Prompt, got %q", tn.Prompt)
			}
		}
	}
	if !foundSaved {
		t.Fatalf("expected Bob GET /ai/tones to include saved tone %d, got %+v", toneID, listBody.Tones)
	}
	bobEdit := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+toneIDStr, bobTok, map[string]any{"title": "Hijacked"})
	if bobEdit.Code != http.StatusForbidden && bobEdit.Code != http.StatusNotFound {
		t.Fatalf("expected 403/404 when non-owner edits tone fields, got %d %s", bobEdit.Code, bobEdit.Body.String())
	}
	if origTone, err := st.GetAIComposeToneByID(ctx, toneID); err != nil || origTone == nil || origTone.Title != "R30 Executive" {
		t.Fatalf("expected non-owner edit to leave title intact, got %+v err=%v", origTone, err)
	}

	// 4. SRV-P0-5: View-once voice message (ttl_seconds > 0) MUST be blocked from TranscribeMessageByID!
	ttlAudit := &models.AuditMessage{
		MessageID:   "msg_r30_ttl_voice",
		ChannelID:   "p:u_r6_alice:u_r6_bob",
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"f_ttl_v","ttl_seconds":10}`,
		CreatedAt:   time.Now().UTC(),
	}
	_ = st.SaveAuditMessage(ctx, ttlAudit)
	if _, _, err := srv.TranscribeMessageByID(ctx, ttlAudit.MessageID); err != ErrTTLMediaBurned {
		t.Fatalf("SRV-P0-5 REGRESSION: expected ErrTTLMediaBurned for view-once voice transcribe, got %v", err)
	}
}

func TestRound30_REST_WebAP2_Helpers(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Seed folder + group + chatlist invite.
	grp := &models.Group{
		GroupID: "g_r30_cl", Name: "Chatlist Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.CreateFolder(ctx, &models.Folder{
		ID: "f_r30_1", OwnerUID: "u_r6_alice", Name: "Work", CreatedAt: time.Now(),
	})
	_ = st.CreateChatlistInvite(ctx, &models.ChatlistInvite{
		Slug: "r30slug1", OwnerUID: "u_r6_alice", FolderID: "f_r30_1", Title: "Old Title", GroupIDs: []string{grp.GroupID},
	})
	_ = st.CreateChatlistInvite(ctx, &models.ChatlistInvite{
		Slug: "r30slug2", OwnerUID: "u_r6_alice", FolderID: "f_other", Title: "Other Folder", GroupIDs: []string{grp.GroupID},
	})

	// 1. GET /api/v1/chatlists/invites?folder_id=f_r30_1 filters strictly.
	invList := doReq(t, h, http.MethodGet, "/api/v1/chatlists/invites?folder_id=f_r30_1", aliceTok, nil)
	if invList.Code != http.StatusOK {
		t.Fatalf("GET chatlists/invites failed: %d %s", invList.Code, invList.Body.String())
	}
	var invResp struct {
		Invites []models.ChatlistInvite `json:"invites"`
	}
	_ = json.Unmarshal(invList.Body.Bytes(), &invResp)
	if len(invResp.Invites) != 1 || invResp.Invites[0].Slug != "r30slug1" {
		t.Fatalf("expected 1 invite for f_r30_1, got %+v", invResp.Invites)
	}

	// 2. PATCH /api/v1/chatlists/invites/{slug} edits title.
	invEdit := doReq(t, h, http.MethodPatch, "/api/v1/chatlists/invites/r30slug1", aliceTok, map[string]any{
		"title":     "Renamed Invite",
		"group_ids": []string{grp.GroupID},
	})
	if invEdit.Code != http.StatusOK {
		t.Fatalf("PATCH chatlists/invites/{slug} failed: %d %s", invEdit.Code, invEdit.Body.String())
	}
	if updatedInv, err := st.GetChatlistInvite(ctx, "r30slug1"); err != nil || updatedInv.Title != "Renamed Invite" {
		t.Fatalf("expected updated title Renamed Invite, got %+v err=%v", updatedInv, err)
	}

	// 3. POST /api/v1/chatlists/leave removes folder.
	leaveCL := doReq(t, h, http.MethodPost, "/api/v1/chatlists/leave", aliceTok, map[string]any{
		"folder_id":   "f_r30_1",
		"leave_peers": false,
	})
	if leaveCL.Code != http.StatusOK {
		t.Fatalf("POST chatlists/leave failed: %d %s", leaveCL.Code, leaveCL.Body.String())
	}

	// 4. PUT /api/v1/account/sessions/ttl persists authorization_ttl_days (shared with MTProto GetSessionTTL/SetSessionTTL).
	ttlRec := doReq(t, h, http.MethodPut, "/api/v1/account/sessions/ttl", aliceTok, map[string]any{
		"ttl_days": 90,
	})
	if ttlRec.Code != http.StatusOK {
		t.Fatalf("PUT account/sessions/ttl failed: %d %s", ttlRec.Code, ttlRec.Body.String())
	}
	if days, err := st.GetSessionTTL(ctx, "u_r6_alice"); err != nil || days != 90 {
		t.Fatalf("expected persisted session TTL=90, got %d (err=%v)", days, err)
	}
	ttlGet := doReq(t, h, http.MethodGet, "/api/v1/account/sessions/ttl", aliceTok, nil)
	if ttlGet.Code != http.StatusOK {
		t.Fatalf("GET account/sessions/ttl failed: %d %s", ttlGet.Code, ttlGet.Body.String())
	}
	var ttlBody map[string]any
	_ = json.Unmarshal(ttlGet.Body.Bytes(), &ttlBody)
	if ttlBody["ttl_days"] != float64(90) {
		t.Fatalf("expected GET ttl_days=90, got %+v", ttlBody)
	}

	// 5. GET /api/v1/saved/dialogs + pin + delete.
	savedKey := "p:u_r6_alice:u_r6_alice"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r30_saved_1",
		ChannelID:   savedKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"saved from bob","saved_peer_id":"u:u_r6_bob","fwd_from_uid":"u_r6_bob"}`,
		CreatedAt:   time.Now().UTC(),
	})
	sdRec := doReq(t, h, http.MethodGet, "/api/v1/saved/dialogs", aliceTok, nil)
	if sdRec.Code != http.StatusOK {
		t.Fatalf("GET saved/dialogs failed: %d %s", sdRec.Code, sdRec.Body.String())
	}
	pinRec := doReq(t, h, http.MethodPost, "/api/v1/saved/dialogs/u:u_r6_bob/pin", aliceTok, map[string]any{"pinned": true})
	if pinRec.Code != http.StatusOK {
		t.Fatalf("POST saved/dialogs/{peerKey}/pin failed: %d %s", pinRec.Code, pinRec.Body.String())
	}
	delRec := doReq(t, h, http.MethodDelete, "/api/v1/saved/dialogs/u:u_r6_bob", aliceTok, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE saved/dialogs/{peerKey} failed: %d %s", delRec.Code, delRec.Body.String())
	}

	// 6. PUT /api/v1/channels/translations persists per-peer translation preference.
	trRec := doReq(t, h, http.MethodPut, "/api/v1/channels/translations", aliceTok, map[string]any{
		"channel_id":     "u_r6_bob",
		"channel_type":   1,
		"disabled":       true,
		"auto_translate": false,
	})
	if trRec.Code != http.StatusOK {
		t.Fatalf("PUT channels/translations failed: %d %s", trRec.Code, trRec.Body.String())
	}
	if raw, _ := st.GetSystemKV(ctx, PeerTranslationKVKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson)); raw == "" {
		t.Fatalf("expected persisted peer translation KV")
	}

	// 7. PUT /api/v1/account/content-settings persists sensitive_enabled.
	csRec := doReq(t, h, http.MethodPut, "/api/v1/account/content-settings", aliceTok, map[string]any{
		"sensitive_enabled": true,
	})
	if csRec.Code != http.StatusOK {
		t.Fatalf("PUT account/content-settings failed: %d %s", csRec.Code, csRec.Body.String())
	}
	csGet := doReq(t, h, http.MethodGet, "/api/v1/account/content-settings", aliceTok, nil)
	if csGet.Code != http.StatusOK {
		t.Fatalf("GET account/content-settings failed: %d %s", csGet.Code, csGet.Body.String())
	}
	var csBody map[string]any
	_ = json.Unmarshal(csGet.Body.Bytes(), &csBody)
	if csBody["sensitive_enabled"] != true {
		t.Fatalf("expected GET sensitive_enabled=true, got %+v", csBody)
	}
	if raw, _ := st.GetSystemKV(ctx, ContentSettingsKVKey("u_r6_alice")); raw != `{"sensitive_enabled":true}` {
		t.Fatalf("expected sensitive_enabled JSON in KV, got %q", raw)
	}
}
