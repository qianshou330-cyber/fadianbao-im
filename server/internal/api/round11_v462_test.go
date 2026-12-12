package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound11V462DMLocalDeletesClearWatermarkAndPinsHydration(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Make alice and bob friends and send 2 DM messages
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	dmKey := canonicalPersonChannel("u_r6_alice", "u_r6_bob")
	t1 := time.Now().Add(-2 * time.Minute)
	t2 := time.Now().Add(-1 * time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r11_dm_1",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hello-1"}`,
		CreatedAt:   t1,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r11_dm_2",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_bob",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hello-2"}`,
		CreatedAt:   t2,
	})

	// 1. P1-5: Alice deletes r11_dm_1 locally (revoke=false) -> hidden for Alice, still visible for Bob!
	delRec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", aliceTok, map[string]any{
		"message_id":   "r11_dm_1",
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"revoke":       false,
	})
	if delRec.Code != http.StatusOK {
		t.Fatalf("local delete failed: %d %s", delRec.Code, delRec.Body.String())
	}
	aliceHist := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_bob&channel_type=1", aliceTok, nil)
	if aliceHist.Code != http.StatusOK || strings.Contains(aliceHist.Body.String(), "r11_dm_1") || !strings.Contains(aliceHist.Body.String(), "r11_dm_2") {
		t.Fatalf("expected r11_dm_1 hidden and r11_dm_2 visible for Alice, got %d %s", aliceHist.Code, aliceHist.Body.String())
	}
	bobHist := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_alice&channel_type=1", bobTok, nil)
	if bobHist.Code != http.StatusOK || !strings.Contains(bobHist.Body.String(), "r11_dm_1") || !strings.Contains(bobHist.Body.String(), "r11_dm_2") {
		t.Fatalf("expected both messages still visible for Bob after Alice's local delete, got %d %s", bobHist.Code, bobHist.Body.String())
	}

	// 2. P1-5: Alice clears DM history -> sets per-user watermark; Bob's DM history MUST remain intact!
	clearRec := doReq(t, h, http.MethodPost, "/api/v1/messages/clear-history", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
	})
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear DM history failed: %d %s", clearRec.Code, clearRec.Body.String())
	}
	aliceHistAfter := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_bob&channel_type=1", aliceTok, nil)
	if strings.Contains(aliceHistAfter.Body.String(), "r11_dm_2") {
		t.Fatalf("expected Alice DM history cleared after watermark, got %s", aliceHistAfter.Body.String())
	}
	bobHistAfter := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id=u_r6_alice&channel_type=1", bobTok, nil)
	if !strings.Contains(bobHistAfter.Body.String(), "r11_dm_1") || !strings.Contains(bobHistAfter.Body.String(), "r11_dm_2") {
		t.Fatalf("expected Bob DM history completely untouched after Alice's clear, got %s", bobHistAfter.Body.String())
	}

	// 3. Hydrate full message & TGMsgID in GET /api/v1/pins
	tgID, _ := st.GetOrCreateMTProtoMsgID(ctx, "r11_dm_2")
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MessageID:   "r11_dm_2",
		PinnedBy:    "u_r6_bob",
		PreviewText: "hello-2",
		PinnedAt:    time.Now(),
	})
	pinsRec := doReq(t, h, http.MethodGet, "/api/v1/channels/pins?channel_id=u_r6_alice&channel_type=1", bobTok, nil)
	if pinsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/channels/pins failed: %d %s", pinsRec.Code, pinsRec.Body.String())
	}
	var pinsResp struct {
		Pins []models.PinnedMessage `json:"pins"`
	}
	if err := json.Unmarshal(pinsRec.Body.Bytes(), &pinsResp); err != nil || len(pinsResp.Pins) == 0 {
		t.Fatalf("expected hydrated pins, err=%v body=%s", err, pinsRec.Body.String())
	}
	if pinsResp.Pins[0].TGMsgID != tgID || pinsResp.Pins[0].Message == nil || pinsResp.Pins[0].Message.MessageID != "r11_dm_2" {
		t.Fatalf("expected pin hydrated with TGMsgID=%d and Message, got %+v", tgID, pinsResp.Pins[0])
	}
	_ = adminTok
}

func TestRound11V462AuthorizationAutoDeletePreservationAndPolicyGuards(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	ctx := context.Background()
	h := srv.Handler()

	// Create group with admin (owner) and alice (regular member); bob is NOT a member
	grpRec := doReq(t, h, http.MethodPost, "/api/v1/groups", adminTok, map[string]any{
		"name":        "R11 Auth Group",
		"member_uids": []string{"u_r6_alice"},
	})
	if grpRec.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", grpRec.Code, grpRec.Body.String())
	}
	var grpWrap struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(grpRec.Body.Bytes(), &grpWrap)
	gid := grpWrap.Group.GroupID

	// Promote group to forum via admin API (P1-14: kind update)
	updGrp := doReq(t, h, http.MethodPatch, "/api/v1/admin/groups/"+gid, adminTok, map[string]any{
		"kind": "forum",
	})
	if updGrp.Code != http.StatusOK {
		t.Fatalf("admin update group kind=forum failed: %d %s", updGrp.Code, updGrp.Body.String())
	}
	grpDB, _ := st.GetGroup(ctx, gid)
	if grpDB == nil || grpDB.Kind != models.GroupKindForum {
		t.Fatalf("expected group kind=forum, got %+v", grpDB)
	}

	// P0-5: Non-member bob CANNOT list or create forum topics or read/add comments
	if rec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+gid+"/topics", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-member list topics, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+gid+"/topics", bobTok, map[string]any{"title": "intrude"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-member create topic, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/channels/"+gid+"/posts/m1/comments", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-member list comments, got %d %s", rec.Code, rec.Body.String())
	}

	// P0-5: Regular member alice CANNOT pin messages in group (requires admin/owner or explicit pin right)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r11_grp_msg_1",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"group hello"}`,
		CreatedAt:   time.Now(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/pin", aliceTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "message_id": "r11_grp_msg_1",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin pin, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/channels/pins?channel_id="+gid+"&channel_type=2", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin clear all pins, got %d %s", rec.Code, rec.Body.String())
	}

	// P0-5: Non-member bob CANNOT react to a message in private group
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/react", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "message_id": "r11_grp_msg_1", "emoji": "👍",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-member react, got %d %s", rec.Code, rec.Body.String())
	}

	// P0-5: handleSetAutoDelete MUST preserve existing ChannelPref fields (IsPinned, IsArchived, IsMuted, ProtectContent)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:        "u_r6_alice",
		ChannelID:      "u_r6_bob",
		ChannelType:    models.ChannelTypePerson,
		IsPinned:       true,
		IsArchived:     true,
		IsMuted:        true,
		ProtectContent: true,
	})
	adRec := doReq(t, h, http.MethodPost, "/api/v1/channels/auto-delete", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "auto_delete_ttl_sec": 3600,
	})
	if adRec.Code != http.StatusOK {
		t.Fatalf("set auto-delete failed: %d %s", adRec.Code, adRec.Body.String())
	}
	prefsAfter, _ := st.ListChannelPrefs(ctx, "u_r6_alice")
	var prefAfter *models.ChannelPref
	for i := range prefsAfter {
		if prefsAfter[i].ChannelID == "u_r6_bob" && prefsAfter[i].ChannelType == models.ChannelTypePerson {
			prefAfter = &prefsAfter[i]
			break
		}
	}
	if prefAfter == nil || prefAfter.AutoDeleteTTLSec != 3600 || !prefAfter.IsPinned || !prefAfter.IsArchived || !prefAfter.IsMuted || !prefAfter.ProtectContent {
		t.Fatalf("handleSetAutoDelete zeroed existing ChannelPref fields: %+v", prefAfter)
	}

	// P0-5: handleConfirmSession supports calls_enabled / secret_chats_enabled without 400
	claimsA, _ := srv.parseHS256Claims(aliceTok)
	togRec := doReq(t, h, http.MethodPatch, "/api/v1/account/sessions/"+claimsA.SessionID, aliceTok, map[string]any{
		"calls_enabled": false, "secret_chats_enabled": true,
	})
	if togRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for calls_enabled/secret_chats_enabled toggle, got %d %s", togRec.Code, togRec.Body.String())
	}

	// P1-15: Admin kick MUST block super_admin and sys_777000
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users/u_admin/kick", adminTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 kicking super_admin, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users/"+models.SystemServiceUID+"/kick", adminTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 kicking sys_777000, got %d %s", rec.Code, rec.Body.String())
	}

	// P1-15: Saving unrelated feature flag with omitted voice_call_policy MUST preserve admin_to_member;
	// setting anti_recall_mode=keep_with_notice MUST normalize anti_recall_policy away from disabled!
	curSettings, _ := st.GetSettings(ctx)
	curSettings.VoiceCallPolicy = models.VoiceCallPolicyAdminToMember
	curSettings.AntiRecallPolicy = models.PolicyDisabled
	_ = st.UpdateSettings(ctx, curSettings)

	updSet := doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"anti_recall_mode": models.AntiRecallModeKeepWithNotice,
		"features":         map[string]any{"allow_reactions": true},
	})
	if updSet.Code != http.StatusOK {
		t.Fatalf("admin update settings failed: %d %s", updSet.Code, updSet.Body.String())
	}
	afterSet, _ := st.GetSettings(ctx)
	if afterSet.VoiceCallPolicy != models.VoiceCallPolicyAdminToMember {
		t.Fatalf("expected voice_call_policy preserved as admin_to_member, got %q", afterSet.VoiceCallPolicy)
	}
	if afterSet.AntiRecallPolicy == models.PolicyDisabled {
		t.Fatalf("expected anti_recall_policy normalized away from disabled when mode=keep_with_notice, got %q", afterSet.AntiRecallPolicy)
	}
}

func TestRound11V462SMSSceneIsolationTrustedProxyAndCSVSanitize(t *testing.T) {
	srv, _, _, _, _ := newRound6APITestServer(t)

	// P0-6: Cross-scene SMS code isolation (auth code must not verify under register scene and vice versa)
	srv.sms.mu.Lock()
	srv.sms.codes["13800138099"] = &smsCodeEntry{
		Code:      "123456",
		Scene:     "auth",
		ExpiresAt: time.Now().Add(5 * time.Minute),
	}
	srv.sms.mu.Unlock()
	if err := srv.VerifyRegisterSMSCode("13800138099", "123456"); err == nil {
		t.Fatalf("expected VerifyRegisterSMSCode to reject an 'auth' scene code")
	}
	if err := srv.VerifySMSCodeForScene("13800138099", "123456", "auth"); err != nil {
		t.Fatalf("expected VerifySMSCodeForScene('auth') to accept valid auth code, got %v", err)
	}

	// P0-6: Trusted proxy gating for X-Forwarded-For
	rPublic := httptest.NewRequest(http.MethodGet, "/", nil)
	rPublic.RemoteAddr = "203.0.113.55:4444"
	rPublic.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := extractClientIP(rPublic, nil, false); got != "203.0.113.55" {
		t.Fatalf("expected untrusted public RemoteAddr to ignore spoofed XFF, got %q", got)
	}
	rLoopback := httptest.NewRequest(http.MethodGet, "/", nil)
	rLoopback.RemoteAddr = "127.0.0.1:4444"
	rLoopback.Header.Set("X-Forwarded-For", "198.51.100.9, 127.0.0.1")
	if got := extractClientIP(rLoopback, nil, false); got != "198.51.100.9" {
		t.Fatalf("expected local Nginx proxy RemoteAddr to honor XFF, got %q", got)
	}

	// CSV formula injection neutralization
	for _, dangerous := range []string{"=CMD|'/C calc'!A0", "+SUM(A1:A2)", "-1+1", "@SUM(1,2)", "\t=1", "\r+2"} {
		clean := sanitizeCSVCell(dangerous)
		if !strings.HasPrefix(clean, "'") {
			t.Fatalf("expected sanitizeCSVCell(%q) to prefix single quote, got %q", dangerous, clean)
		}
	}
	if safe := sanitizeCSVCell("normal_user_01"); safe != "normal_user_01" {
		t.Fatalf("expected safe cell unchanged, got %q", safe)
	}
}

func TestRound11V462MediaCacheFallbackAndCallGuards(t *testing.T) {
	srv, st, _, _, _ := newRound6APITestServer(t)
	ctx := context.Background()

	// P0-3: MediaUpdatedHook fires & handleMediaDownload re-fetches DB when cached StorageKey hits os.ErrNotExist
	var hookCalls atomic.Int32
	RegisterMediaUpdatedHook(func(mf *models.MediaFile) {
		if mf != nil && mf.FileID == "r11_mf_1" {
			hookCalls.Add(1)
		}
	})

	mediaDir := srv.cfg.MediaDir
	newRel := "2026/12/r11_mf_1_fs.mp4"
	newAbs := filepath.Join(mediaDir, filepath.FromSlash(newRel))
	if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newAbs, []byte("faststart-mp4-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleMF := &models.MediaFile{
		FileID:      "r11_mf_1",
		UploaderUID: "u_r6_alice",
		Kind:        "video",
		FileName:    "clip.mp4",
		MimeType:    "video/mp4",
		SizeBytes:   19,
		StorageKey:  "2026/12/r11_mf_1_old_missing.mp4",
		CreatedAt:   time.Now(),
	}
	_ = st.SaveMediaFile(ctx, staleMF)
	// Prime mediaCache with stale StorageKey, then update DB to new content-addressed StorageKey
	srv.mediaCache.Put(staleMF)
	freshMF := *staleMF
	freshMF.StorageKey = newRel
	_ = st.UpdateMediaFileMetadata(ctx, &freshMF)
	BroadcastMediaUpdated(&freshMF)
	if hookCalls.Load() == 0 {
		t.Fatalf("expected RegisterMediaUpdatedHook callback to be invoked")
	}

	// Re-prime stale cache entry to explicitly test handleMediaDownload os.ErrNotExist single DB re-fetch!
	srv.mediaCache.Put(staleMF)
	signedURL := srv.signMediaURL("r11_mf_1", "")
	dlRec := doReq(t, srv.Handler(), http.MethodGet, signedURL, "", nil)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "faststart-mp4-bytes" {
		t.Fatalf("expected handleMediaDownload to refresh stale cache from DB and serve new file, got %d %q", dlRec.Code, dlRec.Body.String())
	}

	// P1-11 & P1-12: Fallback CallBridge busy check, state check, and SHA256(gA)==GAHash validation
	fb := srv.activeCallBridge()
	gA := []byte("my-256-byte-ephemeral-dh-public-value")
	gAHash := sha256.Sum256(gA)
	c1, err := fb.RequestCall(ctx, "u_admin", models.RoleSuperAdmin, "u_r6_bob", gAHash[:], false)
	if err != nil {
		t.Fatalf("first RequestCall failed: %v", err)
	}
	// Concurrent second call to busy callee MUST fail with ErrCallBusy!
	if _, err := fb.RequestCall(ctx, "u_admin", models.RoleSuperAdmin, "u_r6_bob", gAHash[:], false); err != ErrCallBusy {
		t.Fatalf("expected ErrCallBusy for concurrent call, got %v", err)
	}
	// Confirming BEFORE accept MUST fail with ErrCallInvalidState!
	if _, err := fb.ConfirmCall(ctx, "u_admin", c1.CallID, gA, 42); err != ErrCallInvalidState {
		t.Fatalf("expected ErrCallInvalidState confirming before accept, got %v", err)
	}
	if _, err := fb.AcceptCall(ctx, "u_r6_bob", c1.CallID, []byte("gB")); err != nil {
		t.Fatalf("AcceptCall failed: %v", err)
	}
	// Confirming with wrong gA (hash mismatch) MUST fail!
	if _, err := fb.ConfirmCall(ctx, "u_admin", c1.CallID, []byte("wrong-gA"), 42); err != ErrCallInvalidState {
		t.Fatalf("expected ErrCallInvalidState for SHA256(gA) mismatch, got %v", err)
	}
	// Confirming with matching gA succeeds!
	if conf, err := fb.ConfirmCall(ctx, "u_admin", c1.CallID, gA, 42); err != nil || conf.State != "active" {
		t.Fatalf("expected valid ConfirmCall to succeed, got err=%v conf=%+v", err, conf)
	}
}
