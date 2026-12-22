package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound23ServerP0SecurityAndDeepWaterFixes(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")

	charlie := &models.User{
		UID:      "u_r23_charlie",
		Username: "r23_charlie",
		Nickname: "Charlie",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, charlie)
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_r23_charlie", UID: charlie.UID, Platform: "web", DeviceName: "Test", LastActiveAt: time.Now()})
	charlieTok, _ := srv.signJWTWithSession(charlie, "sess_r23_charlie")

	// ==================== P0-R23-SRV-1: Cross-Session message_id Collision ====================
	send1 := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"message_id":   "msg_r23_collision_1",
		"channel_id":   bob.UID,
		"channel_type": 1,
		"msg_type":     1,
		"payload":      map[string]any{"type": 1, "text": "alice to bob secret"},
	})
	if send1.Code != http.StatusOK {
		t.Fatalf("P0-R23-SRV-1: initial send failed: %d %s", send1.Code, send1.Body.String())
	}
	// Same sender & same channel retry => idempotent 200 OK
	sendRetry := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"message_id":   "msg_r23_collision_1",
		"channel_id":   bob.UID,
		"channel_type": 1,
		"msg_type":     1,
		"payload":      map[string]any{"type": 1, "text": "alice to bob secret"},
	})
	if sendRetry.Code != http.StatusOK {
		t.Fatalf("P0-R23-SRV-1: idempotent retry should return 200, got %d %s", sendRetry.Code, sendRetry.Body.String())
	}
	// Different sender reusing the exact same message_id => MUST return 409 Conflict!
	sendAttack := doReq(t, h, http.MethodPost, "/api/v1/messages/send", charlieTok, map[string]any{
		"message_id":   "msg_r23_collision_1",
		"channel_id":   charlie.UID,
		"channel_type": 1,
		"msg_type":     1,
		"payload":      map[string]any{"type": 1, "text": "hijack attempt"},
	})
	if sendAttack.Code != http.StatusConflict {
		t.Fatalf("P0-R23-SRV-1: cross-sender message_id collision expected 409, got %d %s", sendAttack.Code, sendAttack.Body.String())
	}
	// Same sender but DIFFERENT target channel reusing message_id => MUST also return 409 Conflict!
	sendCrossChan := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"message_id":   "msg_r23_collision_1",
		"channel_id":   alice.UID,
		"channel_type": 1,
		"msg_type":     1,
		"payload":      map[string]any{"type": 1, "text": "cross channel reuse"},
	})
	if sendCrossChan.Code != http.StatusConflict {
		t.Fatalf("P0-R23-SRV-1: cross-channel message_id collision expected 409, got %d %s", sendCrossChan.Code, sendCrossChan.Body.String())
	}

	// ==================== P0-R23-SRV-2: 1v1 Poll Canonicalization, ACL, Validation & canAccessChannel ====================
	// canAccessChannel MUST reject bare DM peer UIDs without "p:" prefix for ordinary users
	aliceBobKey := auditChannelKey(alice.UID, bob.UID, models.ChannelTypePerson)
	aliceClaims := &Claims{UID: alice.UID, Role: models.RoleMember}
	if srv.canAccessChannel(ctx, aliceClaims, bob.UID, models.ChannelTypePerson) {
		t.Fatalf("P0-R23-SRV-2: canAccessChannel must reject bare DM peer UID without p: prefix")
	}
	if !srv.canAccessChannel(ctx, aliceClaims, aliceBobKey, models.ChannelTypePerson) {
		t.Fatalf("P0-R23-SRV-2: canAccessChannel must allow canonical p:u1:u2 for participant")
	}
	if srv.canAccessChannel(ctx, &Claims{UID: charlie.UID, Role: models.RoleMember}, aliceBobKey, models.ChannelTypePerson) {
		t.Fatalf("P0-R23-SRV-2: canAccessChannel must reject non-participant for canonical p:u1:u2")
	}

	// Poll with <2 options rejected with 400
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"question":     "Invalid poll",
		"options":      []string{"OnlyOne"},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P0-R23-SRV-2: expected 400 for <2 options, got %d %s", rec.Code, rec.Body.String())
	}
	// Poll to 777000 rejected with 403
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   models.SystemServiceUID,
		"channel_type": 1,
		"question":     "System poll",
		"options":      []string{"A", "B"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-2: expected 403 for poll to 777000, got %d %s", rec.Code, rec.Body.String())
	}

	// Valid 1v1 poll Alice -> Bob
	aliceCh := srv.hub.RegisterMockOnlineForTest(alice.UID, "sess_r6_alice", nil)
	bobCh := srv.hub.RegisterMockOnlineForTest(bob.UID, "sess_r6_bob", nil)

	pollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"question":     "Lunch?",
		"options":      []string{"Ramen", "Sushi"},
	})
	if pollRec.Code != http.StatusCreated {
		t.Fatalf("P0-R23-SRV-2: create 1v1 poll failed: %d %s", pollRec.Code, pollRec.Body.String())
	}
	var createdPollResp struct {
		Poll struct {
			PollID    string `json:"poll_id"`
			ChannelID string `json:"channel_id"`
		} `json:"poll"`
	}
	_ = json.Unmarshal(pollRec.Body.Bytes(), &createdPollResp)
	createdPoll := createdPollResp.Poll
	if createdPoll.ChannelID != aliceBobKey {
		t.Fatalf("P0-R23-SRV-2: expected canonical channel_id %q, got %q", aliceBobKey, createdPoll.ChannelID)
	}
	// Bob must receive poll creation push
	select {
	case <-bobCh:
	case <-time.After(time.Second):
		t.Fatalf("P0-R23-SRV-2: expected bob to receive 1v1 poll push")
	}
	// Drain Alice's create + draft.updated pushes
	for draining := true; draining; {
		select {
		case <-aliceCh:
		case <-time.After(80 * time.Millisecond):
			draining = false
		}
	}
	// Charlie (3rd party) MUST get 403 on GET and vote!
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+createdPoll.PollID, charlieTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-2: stranger GET 1v1 poll expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+createdPoll.PollID+"/vote", charlieTok, map[string]any{"option_indices": []int{0}}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-2: stranger vote 1v1 poll expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// Bob votes => succeeds AND Alice receives real-time MsgTypePollVote push!
	voteRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+createdPoll.PollID+"/vote", bobTok, map[string]any{"option_indices": []int{1}})
	if voteRec.Code != http.StatusOK {
		t.Fatalf("P0-R23-SRV-2: bob vote failed: %d %s", voteRec.Code, voteRec.Body.String())
	}
	gotPollUpd := false
	deadline := time.After(time.Second)
	for !gotPollUpd {
		select {
		case raw := <-aliceCh:
			if strings.Contains(string(raw), createdPoll.PollID) {
				gotPollUpd = true
			}
		case <-deadline:
			t.Fatalf("P0-R23-SRV-2: alice did not receive poll vote push after bob voted")
		}
	}

	// ==================== P0-R23-SRV-3: Forward MsgType Whitelist, Limits, ExpiresAt & tg_msg_id ====================
	// Disallowed client MsgType=13 (system) or 101 (reaction) MUST return 400
	for _, badType := range []uint8{13, 101} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
			"targets": []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
			"messages": []map[string]any{{
				"msg_type": badType,
				"payload":  map[string]any{"type": badType, "text": "spoof"},
			}},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-R23-SRV-3: forward bad msg_type=%d expected 400, got %d %s", badType, rec.Code, rec.Body.String())
		}
	}
	// Empty target channel_id MUST return 400
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "", "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": 1, "payload": map[string]any{"type": 1, "text": "hi"}}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P0-R23-SRV-3: empty target channel_id expected 400, got %d", rec.Code)
	}
	// >50 targets MUST return 400
	tooManyTargets := make([]map[string]any, 51)
	for i := range tooManyTargets {
		tooManyTargets[i] = map[string]any{"channel_id": bob.UID, "channel_type": 1}
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  tooManyTargets,
		"messages": []map[string]any{{"msg_type": 1, "payload": map[string]any{"type": 1, "text": "hi"}}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P0-R23-SRV-3: >50 targets expected 400, got %d", rec.Code)
	}
	// Valid forward to channel with auto-delete TTL sets ExpiresAt AND tg_msg_id
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:          alice.UID,
		ChannelID:        bob.UID,
		ChannelType:      models.ChannelTypePerson,
		AutoDeleteTTLSec: 3600,
	})
	// Drain bobCh before forwarding
	for draining := true; draining; {
		select {
		case <-bobCh:
		case <-time.After(50 * time.Millisecond):
			draining = false
		}
	}
	fwdRec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", aliceTok, map[string]any{
		"targets":  []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
		"messages": []map[string]any{{"msg_type": 1, "text": "legit forward"}},
	})
	if fwdRec.Code != http.StatusOK {
		t.Fatalf("P0-R23-SRV-3: valid forward failed: %d %s", fwdRec.Code, fwdRec.Body.String())
	}
	var fwdResp struct {
		ForwardedIDs []string `json:"forwarded_ids"`
	}
	_ = json.Unmarshal(fwdRec.Body.Bytes(), &fwdResp)
	if len(fwdResp.ForwardedIDs) != 1 {
		t.Fatalf("P0-R23-SRV-3: expected 1 forwarded_id, got %v", fwdResp.ForwardedIDs)
	}
	fwdAudit, err := st.GetMessageByID(ctx, fwdResp.ForwardedIDs[0])
	if err != nil || fwdAudit == nil {
		t.Fatalf("P0-R23-SRV-3: forwarded audit missing: %v", err)
	}
	if fwdAudit.ExpiresAt == nil {
		t.Fatalf("P0-R23-SRV-3: forwarded message missing ExpiresAt despite active TTL")
	}
	if fwdAudit.TGMsgID <= 0 {
		t.Fatalf("P0-R23-SRV-3: forwarded message missing TGMsgID: %+v", fwdAudit)
	}
	gotFwdTGID := false
	fwdDeadline := time.After(time.Second)
	for !gotFwdTGID {
		select {
		case raw := <-bobCh:
			if strings.Contains(string(raw), fwdResp.ForwardedIDs[0]) && strings.Contains(string(raw), `"tg_msg_id"`) {
				gotFwdTGID = true
			}
		case <-fwdDeadline:
			t.Fatalf("P0-R23-SRV-3: bob WS push missing tg_msg_id for forwarded msg")
		}
	}
	// Reset Alice-Bob TTL back to 0 for subsequent tests
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:          alice.UID,
		ChannelID:        bob.UID,
		ChannelType:      models.ChannelTypePerson,
		AutoDeleteTTLSec: 0,
	})

	// ==================== P0-R23-SRV-4: Broadcast Feature Flag Keys & MediaType Whitelist ====================
	if got := srv.broadcastMediaFeatureFlag(int(models.MsgTypeSticker)); got != "allow_stickers_and_gif" {
		t.Fatalf("P0-R23-SRV-4: expected allow_stickers_and_gif, got %q", got)
	}
	if got := srv.broadcastMediaFeatureFlag(int(models.MsgTypePoll)); got != "allow_create_poll" {
		t.Fatalf("P0-R23-SRV-4: expected allow_create_poll, got %q", got)
	}
	// Broadcast with disallowed media_type=13 or 101 MUST return 400
	for _, badMT := range []uint8{13, 101} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
			"template_text": "hello",
			"media_type":    badMT,
			"targets":       []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-R23-SRV-4: broadcast bad media_type=%d expected 400, got %d %s", badMT, rec.Code, rec.Body.String())
		}
	}
	// Disable allow_stickers_and_gif and verify sticker broadcast is blocked with 403
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowStickersAndGIF = false
	_ = st.UpdateSettings(ctx, settings)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", aliceTok, map[string]any{
		"template_text": "sticker promo",
		"media_type":    models.MsgTypeSticker,
		"media_file_id": "f_r23_sticker",
		"targets":       []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-4: expected 403 when allow_stickers_and_gif=false, got %d %s", rec.Code, rec.Body.String())
	}
	settings.Features.AllowStickersAndGIF = true
	_ = st.UpdateSettings(ctx, settings)

	// ==================== P0-R23-SRV-5: Read Receipt ACL & Channel Ownership ====================
	privGrp := &models.Group{
		GroupID:          "g_r23_priv",
		Name:             "Private R23",
		OwnerUID:         alice.UID,
		MemberUIDs:       []string{alice.UID, bob.UID},
		InviteSlug:       "secret_slug_r23",
		BannedUIDs:       []string{"u_banned_demo"},
		PreHistoryHidden: true,
	}
	_ = st.CreateGroup(ctx, privGrp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r23_grp_old",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"pre-history secret keyword_alpha"}`,
		CreatedAt:   time.Now().Add(-2 * time.Hour),
	})
	// Non-member Charlie sending read receipt for private group MUST get 403
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/read", charlieTok, map[string]any{
		"channel_id":   privGrp.GroupID,
		"channel_type": 2,
		"message_id":   "msg_r23_grp_old",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-5: non-member read receipt expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// Cross-channel message_id in read receipt (Alice claims msg_r23_grp_old belongs to Alice-Bob DM) MUST get 403
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/read", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"message_id":   "msg_r23_grp_old",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-R23-SRV-5: cross-channel message_id read receipt expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P0-R23-SRV-6: Search Filters hidden_messages / cleared_before / expires_at / PreHistoryHidden / anchorID ====================
	// Add Charlie to PreHistoryHidden group NOW (after msg_r23_grp_old was sent 2h ago)
	_ = st.AddGroupMembers(ctx, privGrp.GroupID, []string{charlie.UID})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r23_grp_new",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"post-join visible keyword_alpha"}`,
		CreatedAt:   time.Now().Add(2 * time.Second),
	})
	pastExp := time.Now().Add(-time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r23_grp_expired",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"expired secret keyword_alpha"}`,
		ExpiresAt:   &pastExp,
		CreatedAt:   time.Now().Add(3 * time.Second),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r23_grp_hidden",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hidden-for-charlie keyword_alpha"}`,
		CreatedAt:   time.Now().Add(4 * time.Second),
	})
	_ = st.HideMessageForUser(ctx, charlie.UID, privGrp.GroupID, "msg_r23_grp_hidden")

	searchRec := doReq(t, h, http.MethodGet, "/api/v1/messages/search?channel_id="+privGrp.GroupID+"&channel_type=2&q=keyword_alpha", charlieTok, nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("P0-R23-SRV-6: search failed: %d %s", searchRec.Code, searchRec.Body.String())
	}
	body := searchRec.Body.String()
	if strings.Contains(body, "msg_r23_grp_old") {
		t.Fatalf("P0-R23-SRV-6: PreHistoryHidden leaked pre-join msg to Charlie: %s", body)
	}
	if strings.Contains(body, "msg_r23_grp_expired") {
		t.Fatalf("P0-R23-SRV-6: expired message leaked in search: %s", body)
	}
	if strings.Contains(body, "msg_r23_grp_hidden") {
		t.Fatalf("P0-R23-SRV-6: hidden_for_me message leaked in search: %s", body)
	}
	if !strings.Contains(body, "msg_r23_grp_new") {
		t.Fatalf("P0-R23-SRV-6: valid post-join message missing from search: %s", body)
	}
	// Foreign anchor_id belonging to Alice-Bob DM must NOT anchor Charlie's group search
	anchorRec := doReq(t, h, http.MethodGet, "/api/v1/messages/search?channel_id="+privGrp.GroupID+"&channel_type=2&anchor_id=msg_r23_collision_1&direction=around", charlieTok, nil)
	if anchorRec.Code != http.StatusOK || strings.Contains(anchorRec.Body.String(), "msg_r23_collision_1") {
		t.Fatalf("P0-R23-SRV-6: foreign anchor leaked: %d %s", anchorRec.Code, anchorRec.Body.String())
	}

	// ==================== Core P1 & P2 Verifications ====================
	// P1 #2: 777000 auto-delete TTL via /api/v1/channels/prefs MUST be rejected with 403
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id":          models.SystemServiceUID,
		"channel_type":        1,
		"auto_delete_ttl_sec": 3600,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1 #2: expected 403 when setting auto_delete_ttl_sec on 777000, got %d %s", rec.Code, rec.Body.String())
	}
	// Verify resolveEffectiveAutoDeleteTTL always returns 0 for 777000 even if global default TTL is configured
	_ = st.SetUserDefaultHistoryTTL(ctx, alice.UID, 86400)
	if ttl := srv.resolveEffectiveAutoDeleteTTL(ctx, alice.UID, models.SystemServiceUID, models.ChannelTypePerson, 60); ttl != 0 {
		t.Fatalf("P1 #2: resolveEffectiveAutoDeleteTTL for 777000 expected 0, got %d", ttl)
	}

	// P1 #6: Spoiler & protect_content lockscreen redaction
	if !PayloadHasSpoiler(map[string]any{"spoiler": true}) {
		t.Fatalf("P1 #6: PayloadHasSpoiler missed spoiler=true")
	}
	if !PayloadHasSpoiler(map[string]any{"entities": []any{map[string]any{"t": "spoiler", "o": 0, "l": 5}}}) {
		t.Fatalf("P1 #6: PayloadHasSpoiler missed spoiler entity")
	}
	if !srv.ShouldRedactPushPreview(ctx, alice.UID, bob.UID, models.ChannelTypePerson, map[string]any{"has_spoiler": true}) {
		t.Fatalf("P1 #6: ShouldRedactPushPreview should be true for spoiler")
	}

	// P1 #7: Mini App TLS SHA-256 pinning & public DTO redaction
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pinned-ok"))
	}))
	defer tlsSrv.Close()
	leafCert := tlsSrv.Certificate()
	sum := sha256.Sum256(leafCert.Raw)
	goodPin := hex.EncodeToString(sum[:])
	badPin := strings.Repeat("0", 64)

	srv.allowLocalProxyTargetsForTest.Store(true)
	goodClient := srv.makeMiniAppProxyClient(true, goodPin)
	if resp, err := goodClient.Get(tlsSrv.URL); err != nil {
		t.Fatalf("P1 #7: expected matching SHA-256 pin to succeed, got %v", err)
	} else {
		_ = resp.Body.Close()
	}
	badClient := srv.makeMiniAppProxyClient(true, badPin)
	if resp, err := badClient.Get(tlsSrv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("P1 #7: expected mismatched SHA-256 pin to fail TLS handshake")
	}

	// GET /api/v1/mini-apps must redact internal ws_upstream_url / used_bytes_month / monthly_quota_bytes / pkg_history
	ma := &models.MiniApp{
		Slug:            "r23_secret_app",
		Title:           "R23 App",
		URL:             "https://example.com/app",
		Enabled:         true,
		ShowInSideMenu:  true,
		OpenMode:        "inline_webview",
		Visibility:      "all",
		PinnedSSLSHA256: goodPin,
		WSUpstreamURL:   "wss://internal.secret.local/ws",
		UsedBytesMonth:  999999,
	}
	_ = st.CreateMiniApp(ctx, ma)
	maListRec := doReq(t, h, http.MethodGet, "/api/v1/mini-apps", aliceTok, nil)
	if maListRec.Code != http.StatusOK {
		t.Fatalf("P1 #7: GET /api/v1/mini-apps failed: %d", maListRec.Code)
	}
	maBody := maListRec.Body.String()
	if strings.Contains(maBody, "internal.secret.local") || strings.Contains(maBody, "ws_upstream_url") || strings.Contains(maBody, "used_bytes_month") || strings.Contains(maBody, "monthly_quota_bytes") || strings.Contains(maBody, "pkg_history") {
		t.Fatalf("P1 #7: GET /api/v1/mini-apps leaked sensitive internal fields: %s", maBody)
	}

	// P1 #9: Multipart image upload magic sniff rejects spoofed/corrupt PNG header (not silently stored as broken image)
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("file", "spoof.png")
	_, _ = fw.Write([]byte("\x89PNG\r\n\x1a\nCORRUPT_NOT_REAL_IMAGE_BYTES"))
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mpBuf)
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusBadRequest {
		t.Fatalf("P1 #9: spoofed/corrupt PNG upload expected 400, got %d %s", upRec.Code, upRec.Body.String())
	}

	// P1 #10a: Group detail hides InviteSlug & BannedUIDs for ordinary member Charlie
	grpListRec := doReq(t, h, http.MethodGet, "/api/v1/groups", charlieTok, nil)
	if grpListRec.Code != http.StatusOK {
		t.Fatalf("P1 #10: list groups failed: %d", grpListRec.Code)
	}
	if strings.Contains(grpListRec.Body.String(), "secret_slug_r23") || strings.Contains(grpListRec.Body.String(), "u_banned_demo") {
		t.Fatalf("P1 #10: ordinary member group list leaked InviteSlug or BannedUIDs: %s", grpListRec.Body.String())
	}

	// P1 #10b: Admin create user enforces models.IsValidUsername (letter-start 5-32 chars)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users", adminTok, map[string]any{
		"username": "123bad",
		"password": "Password123!",
		"nickname": "BadUser",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P1 #10: admin create user with digit-start username expected 400, got %d %s", rec.Code, rec.Body.String())
	}

	// P1 #10c: Story media URL rejects javascript: protocol
	if rec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_type": "photo",
		"media_url":  "javascript:alert(1)",
		"caption":    "xss",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P1 #10: story with javascript: URL expected 400, got %d %s", rec.Code, rec.Body.String())
	}

	// P1 #3: Message views ACL (non-member gets 0/omitted) + per-user dedup
	vRec1 := doReq(t, h, http.MethodPost, "/api/v1/messages/views", charlieTok, map[string]any{
		"message_ids": []string{"msg_r23_collision_1", "msg_r23_grp_new"},
		"increment":   true,
	})
	if vRec1.Code != http.StatusOK {
		t.Fatalf("P1 #3: views request failed: %d %s", vRec1.Code, vRec1.Body.String())
	}
	var vResp1 struct {
		Views map[string]int `json:"views"`
	}
	_ = json.Unmarshal(vRec1.Body.Bytes(), &vResp1)
	if _, leaked := vResp1.Views["msg_r23_collision_1"]; leaked {
		t.Fatalf("P1 #3: views endpoint leaked foreign DM message view count to Charlie: %v", vResp1.Views)
	}
	cnt1 := vResp1.Views["msg_r23_grp_new"]
	// Calling increment again from the same user within dedup window must NOT double-increment
	vRec2 := doReq(t, h, http.MethodPost, "/api/v1/messages/views", charlieTok, map[string]any{
		"message_ids": []string{"msg_r23_grp_new"},
		"increment":   true,
	})
	var vResp2 struct {
		Views map[string]int `json:"views"`
	}
	_ = json.Unmarshal(vRec2.Body.Bytes(), &vResp2)
	if vResp2.Views["msg_r23_grp_new"] != cnt1 {
		t.Fatalf("P1 #3: duplicate view increment by same user was not deduplicated: %d -> %d", cnt1, vResp2.Views["msg_r23_grp_new"])
	}

	// P1 #4: Transcribe rejects PreHistoryHidden / expired messages
	settings.Features.AllowVoiceTranscription = true
	_ = st.UpdateSettings(ctx, settings)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/msg_r23_grp_old/transcribe", charlieTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P1 #4: transcribe pre-history msg expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/msg_r23_grp_expired/transcribe", aliceTok, nil); rec.Code != http.StatusGone && rec.Code != http.StatusNotFound {
		t.Fatalf("P1 #4: transcribe expired msg expected 410/404, got %d %s", rec.Code, rec.Body.String())
	}

	// P1 #5: Group call respects allow_video_call, and signal rejects non-participant and >64KB payload
	settings.Features.AllowGroupCall = true
	settings.Features.AllowVideoCall = false
	_ = st.UpdateSettings(ctx, settings)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privGrp.GroupID+"/call", aliceTok, map[string]any{"title": "Standup", "is_video": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1 #5: start video group call with allow_video_call=false expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	settings.Features.AllowVideoCall = true
	settings.Features.AllowVoiceCall = true
	_ = st.UpdateSettings(ctx, settings)
	callStart := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privGrp.GroupID+"/call", aliceTok, map[string]any{"title": "Standup", "is_video": true})
	if callStart.Code != http.StatusOK && callStart.Code != http.StatusCreated {
		t.Fatalf("P1 #5: start group call failed: %d %s", callStart.Code, callStart.Body.String())
	}
	var callResp struct {
		Call struct {
			CallID string `json:"call_id"`
		} `json:"call"`
	}
	_ = json.Unmarshal(callStart.Body.Bytes(), &callResp)
	// Bob is group member but NOT joined to the call yet -> signaling MUST be rejected (403)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/calls/group/"+callResp.Call.CallID+"/signal", bobTok, map[string]any{
		"to_uid":      alice.UID,
		"signal_type": "offer",
		"sdp":         "v=0",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1 #5: non-participant group call signal expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// Oversized (>64KB) signal payload from Alice MUST be rejected (400/413)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/calls/group/"+callResp.Call.CallID+"/signal", aliceTok, map[string]any{
		"to_uid":      alice.UID,
		"signal_type": "offer",
		"sdp":         strings.Repeat("A", 70*1024),
	}); rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest {
		t.Fatalf("P1 #5: oversized >64KB group call signal expected 413/400, got %d %s", rec.Code, rec.Body.String())
	}

	// P2 #2: Duplicate multi-invite join by existing member must NOT consume UsageCount
	inv := &models.GroupInvite{
		Slug:       "inv_r23_once",
		GroupID:    privGrp.GroupID,
		CreatorUID: alice.UID,
		UsageLimit: 1,
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroupInvite(ctx, inv)
	dupJoin := doReq(t, h, http.MethodPost, "/api/v1/groups/join/"+inv.Slug, bobTok, nil)
	if dupJoin.Code != http.StatusOK {
		t.Fatalf("P2 #2: existing member join via invite failed: %d %s", dupJoin.Code, dupJoin.Body.String())
	}
	gotInv, _ := st.GetGroupInviteBySlug(ctx, inv.Slug)
	if gotInv == nil || gotInv.UsageCount != 0 {
		t.Fatalf("P2 #2: existing member re-joining invite should keep UsageCount=0, got %+v", gotInv)
	}

	// P2 #4: Admin push status returns real webpush_devices subscription count
	_ = st.UpsertWebPushSubscription(ctx, &models.WebPushSubscription{
		Endpoint:   "https://push.example.com/sub/r23_1",
		UserUID:    alice.UID,
		P256DH:     "key1",
		AuthSecret: "sec1",
		CreatedAt:  time.Now(),
	})
	pushStRec := doReq(t, h, http.MethodGet, "/api/v1/admin/push/status", adminTok, nil)
	if pushStRec.Code != http.StatusOK {
		t.Fatalf("P2 #4: push status failed: %d %s", pushStRec.Code, pushStRec.Body.String())
	}
	var pushSt struct {
		WebPushDevices int `json:"webpush_devices"`
	}
	_ = json.Unmarshal(pushStRec.Body.Bytes(), &pushSt)
	if pushSt.WebPushDevices < 1 {
		t.Fatalf("P2 #4: expected webpush_devices >= 1, got %d (%s)", pushSt.WebPushDevices, pushStRec.Body.String())
	}
}
