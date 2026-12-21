package mtproto

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

func TestRound23MTProtoP0SearchChannelDiffTTLStickersAndLangpack(t *testing.T) {
	gw, st, srv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 99231, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 99232, "test02", "Test123456!")

	// ==================== 1. Branding Stickers & Langpack v9 ====================
	for _, pack := range builtinStickerPacks {
		if pack.ShortName == "fadianbao_utya_duck" && pack.Title != "官方萌鸭动图" {
			t.Fatalf("R23 branding: expected fadianbao_utya_duck title '官方萌鸭动图', got %q", pack.Title)
		}
		for _, item := range pack.Items {
			if item.DocID == 900111 || strings.Contains(strings.ToLower(item.FileName), "paper_plane") {
				t.Fatalf("R23 branding: paper_plane sticker must be removed, found %+v", item)
			}
		}
	}
	if checked, missing := gw.CheckBuiltinStickersIntegrity(); checked == 0 || len(missing) > 0 {
		t.Fatalf("R23 branding: CheckBuiltinStickersIntegrity expected 0 missing, got checked=%d missing=%v", checked, missing)
	}
	// Verify paper_plane.tgs is physically removed from embedded FS and returns HTTP 404 on /api/v1/stickers/builtin/paper_plane.tgs
	srv.SetBuiltinStickers(BuiltinStickersFS(), BuiltinStickerPacksForAPI)
	ppRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ppRec, httptest.NewRequest(http.MethodGet, "/api/v1/stickers/builtin/paper_plane.tgs", nil))
	if ppRec.Code != http.StatusNotFound {
		t.Fatalf("R23 P1 branding: GET /api/v1/stickers/builtin/paper_plane.tgs expected 404, got %d", ppRec.Code)
	}
	okRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, "/api/v1/stickers/builtin/noto_rocket.tgs", nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("R23 P1 branding: GET /api/v1/stickers/builtin/noto_rocket.tgs expected 200, got %d", okRec.Code)
	}

	if fdbLangPackVersion < 9 {
		t.Fatalf("R23 langpack: expected version >= 9, got %d", fdbLangPackVersion)
	}
	lpRes, err := callRPC(t, gw, s1, &tg.LangpackGetStringsRequest{
		LangPack: "tdesktop",
		LangCode: "zh-hans",
		Keys: []string{
			"lng_ttl_about_tooltip",
			"lng_ttl_about_tooltip_channel",
			"lng_profile_action_short_message",
			"lng_notification_groups",
			"lng_settings_theme_day",
			"lng_notification_preview_title",
			"lng_notification_preview_text",
		},
	})
	if err != nil {
		t.Fatalf("langpack.getStrings failed: %v", err)
	}
	lp := map[string]string{}
	for _, it := range lpRes.(*tg.LangPackStringClassVector).Elems {
		if s, ok := it.(*tg.LangPackString); ok {
			lp[s.Key] = s.Value
		}
	}
	if !strings.Contains(lp["lng_ttl_about_tooltip"], "{duration}") {
		t.Fatalf("missing/invalid lng_ttl_about_tooltip: %q", lp["lng_ttl_about_tooltip"])
	}
	if !strings.Contains(lp["lng_ttl_about_tooltip_channel"], "{duration}") {
		t.Fatalf("missing/invalid lng_ttl_about_tooltip_channel: %q", lp["lng_ttl_about_tooltip_channel"])
	}
	if lp["lng_profile_action_short_message"] != "发消息" {
		t.Fatalf("expected lng_profile_action_short_message='发消息', got %q", lp["lng_profile_action_short_message"])
	}
	if lp["lng_notification_groups"] != "群组" {
		t.Fatalf("expected lng_notification_groups='群组', got %q", lp["lng_notification_groups"])
	}
	if lp["lng_settings_theme_day"] != "日间" {
		t.Fatalf("expected lng_settings_theme_day='日间', got %q", lp["lng_settings_theme_day"])
	}
	if lp["lng_notification_preview_title"] != "林小雨" {
		t.Fatalf("expected localized preview title '林小雨', got %q", lp["lng_notification_preview_title"])
	}

	// ==================== 2. System 777000 Auto-Delete TTL Protection ====================
	_ = st.SetUserDefaultHistoryTTL(ctx, u1.UID, 86400)
	sysTGID := gw.idMap.UserID(ctx, st, models.SystemServiceUID)
	sysInputUser := &tg.InputUser{UserID: sysTGID, AccessHash: gw.idMap.AccessHash("user", sysTGID)}
	sysPeer := &tg.InputPeerUser{UserID: sysTGID, AccessHash: gw.idMap.AccessHash("user", sysTGID)}

	fullSysRes, err := callRPC(t, gw, s1, &tg.UsersGetFullUserRequest{ID: sysInputUser})
	if err != nil {
		t.Fatalf("users.getFullUser(777000) failed: %v", err)
	}
	if fullSys := fullSysRes.(*tg.UsersUserFull).FullUser; fullSys.TTLPeriod != 0 {
		t.Fatalf("R23 P1 #2: 777000 FullUser must have TTLPeriod=0 even when global default TTL is set, got %d", fullSys.TTLPeriod)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSetHistoryTTLRequest{Peer: sysPeer, Period: 3600}); err == nil {
		t.Fatalf("R23 P1 #2: messages.setHistoryTTL on 777000 must fail")
	}
	if exp := gw.resolveAutoDeleteExpiresAt(ctx, u1.UID, &resolvedPeer{
		ChannelType: models.ChannelTypePerson,
		TargetID:    models.SystemServiceUID,
		ChannelKey:  auditChannelKey(u1.UID, models.SystemServiceUID, models.ChannelTypePerson),
	}); exp != nil {
		t.Fatalf("R23 P1 #2: resolveAutoDeleteExpiresAt for 777000 must be nil, got %v", exp)
	}

	// ==================== 3. P0-R23-SRV-6: PreHistoryHidden / Expired / Hidden in Search & getChannelDifference ====================
	grp := &models.Group{
		GroupID:          "g_r23_mt_prehist",
		Name:             "MT PreHist",
		OwnerUID:         u1.UID,
		MemberUIDs:       []string{u1.UID},
		PreHistoryHidden: true,
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	inputCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	oldMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_old",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"secret_prejoin_token"}`,
		CreatedAt:   time.Now().Add(-2 * time.Hour),
	}
	_ = st.SaveAuditMessage(ctx, oldMsg)
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		MessageID:   oldMsg.MessageID,
		PinnedBy:    u1.UID,
		PinnedAt:    time.Now().Add(-2 * time.Hour),
	})

	// Now u2 joins AFTER oldMsg was sent
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u2.UID})
	pastExp := time.Now().Add(-time.Minute)
	expMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_exp",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"expired_token_mt"}`,
		ExpiresAt:   &pastExp,
		CreatedAt:   time.Now().Add(2 * time.Second),
	}
	_ = st.SaveAuditMessage(ctx, expMsg)
	visMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_vis",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"visible_token_mt"}`,
		CreatedAt:   time.Now().Add(3 * time.Second),
	}
	_ = st.SaveAuditMessage(ctx, visMsg)

	// Record channel pts updates for all 3 messages
	gw.logChannelPtsMessage(ctx, grp.GroupID, "new_channel_message", oldMsg)
	gw.logChannelPtsMessage(ctx, grp.GroupID, "new_channel_message", expMsg)
	gw.logChannelPtsMessage(ctx, grp.GroupID, "new_channel_message", visMsg)

	// u2 pinned search must NOT see pre-join oldMsg
	pinSearchRes, err := callRPC(t, gw, s2, &tg.MessagesSearchRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterPinned{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("messages.search(pinned) failed: %v", err)
	}
	if chMsgs, ok := pinSearchRes.(*tg.MessagesChannelMessages); ok && len(chMsgs.Messages) > 0 {
		t.Fatalf("P0-R23-SRV-6: pinned search leaked pre-join message to u2: %+v", chMsgs.Messages)
	}

	// u2 updates.getChannelDifference from pts=0 must only return visMsg (NOT oldMsg, NOT expMsg)
	diffRes, err := callRPC(t, gw, s2, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: inputCh,
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     0,
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("updates.getChannelDifference failed: %v", err)
	}
	var gotTexts []string
	switch d := diffRes.(type) {
	case *tg.UpdatesChannelDifference:
		for _, m := range d.NewMessages {
			if msg, ok := m.(*tg.Message); ok {
				gotTexts = append(gotTexts, msg.Message)
			}
		}
	case *tg.UpdatesChannelDifferenceTooLong:
		for _, m := range d.Messages {
			if msg, ok := m.(*tg.Message); ok {
				gotTexts = append(gotTexts, msg.Message)
			}
		}
	}
	joined := strings.Join(gotTexts, "|")
	if strings.Contains(joined, "secret_prejoin_token") || strings.Contains(joined, "expired_token_mt") {
		t.Fatalf("P0-R23-SRV-6: getChannelDifference leaked pre-join or expired msg: %v", gotTexts)
	}
	if !strings.Contains(joined, "visible_token_mt") {
		t.Fatalf("P0-R23-SRV-6: getChannelDifference missing valid visible_token_mt: %v", gotTexts)
	}

	// ==================== 4. P0-R23-SRV-1: updates_bridge Cross-Channel Audit Verification ====================
	// If a colliding message.new event references a foreign audit message (different channel/sender),
	// updates_bridge MUST NOT leak the foreign audit's content!
	secretAudit := &models.AuditMessage{
		MessageID:   "msg_r23_bridge_secret",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"TOP_SECRET_BRIDGE_AUDIT"}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, secretAudit)
	_, s2Key, s2ClientConn, s2Close := attachLivePushPipe(t, gw, u2.UID, 99242)
	defer s2Close()

	spoofPayload, _ := json.Marshal(map[string]any{
		"message_id": "msg_r23_bridge_secret",
		"type":       1,
		"text":       "harmless_text",
	})
	gw.onHubEvent([]string{u2.UID}, wshub.Event{
		Type:        "message.new",
		ChannelID:   u2.UID, // mismatched channel (DM vs stored Group!)
		ChannelType: models.ChannelTypePerson,
		FromUID:     u2.UID, // mismatched sender!
		Payload:     spoofPayload,
		Timestamp:   time.Now().UnixMilli(),
	})
	if pushed, _ := readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 350*time.Millisecond); pushed != nil {
		raw, _ := json.Marshal(pushed)
		if strings.Contains(string(raw), "TOP_SECRET_BRIDGE_AUDIT") {
			t.Fatalf("P0-R23-SRV-1: updates_bridge leaked foreign audit payload on mismatched channel/sender: %s", string(raw))
		}
	}

	// ==================== 5. P1 #8: Granular Group Admin Rights (invite_users / change_info) ====================
	// Promote u2 as admin WITHOUT invite_users and WITHOUT change_info
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{
		"pin_messages": true,
		"invite_users": false,
		"change_info":  false,
		"ban_users":    false,
	}, "LimitedMod")
	if _, err := callRPC(t, gw, s2, &tg.MessagesExportChatInviteRequest{Peer: chPeer}); err == nil {
		t.Fatalf("P1 #8: admin without invite_users must NOT export chat invite")
	}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsEditTitleRequest{Channel: inputCh, Title: "Hijacked"}); err == nil {
		t.Fatalf("P1 #8: admin without change_info must NOT edit channel title")
	}

	// ==================== 6. P0 fetchMessagesByInputIDs (channels.getMessages & messages.getMessages) ====================
	// Seed locally-hidden, recalled, and reply-to-prehistory messages in PreHistoryHidden group, plus cleared DM message.
	hidMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_hid",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"locally_hidden_secret"}`,
		CreatedAt:   time.Now().Add(4 * time.Second),
	}
	_ = st.SaveAuditMessage(ctx, hidMsg)
	_ = st.HideMessageForUser(ctx, u2.UID, grp.GroupID, hidMsg.MessageID)

	recMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_recalled",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"recalled_secret_msg"}`,
		IsRecalled:  true,
		CreatedAt:   time.Now().Add(5 * time.Second),
	}
	_ = st.SaveAuditMessage(ctx, recMsg)

	// Visible child message replying to pre-join oldMsg -> InputMessageReplyTo MUST NOT leak oldMsg!
	replyToPreMsg := &models.AuditMessage{
		MessageID:   "msg_r23_mt_reply_pre",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"visible_reply_child","reply_to_msg_id":"msg_r23_mt_old"}`,
		CreatedAt:   time.Now().Add(6 * time.Second),
	}
	_ = st.SaveAuditMessage(ctx, replyToPreMsg)

	// Cleared-before DM message fetched via messages.getMessages MUST NOT leak to u2!
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	clearedDM := &models.AuditMessage{
		MessageID:   "msg_r23_mt_dm_cleared",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"cleared_dm_secret"}`,
		CreatedAt:   time.Now().Add(-30 * time.Minute),
	}
	_ = st.SaveAuditMessage(ctx, clearedDM)
	_ = st.SetUserChannelClearWatermark(ctx, u2.UID, dmKey, time.Now().Add(-5*time.Minute))

	oldTGID := gw.idMap.MsgID(oldMsg.MessageID)
	expTGID := gw.idMap.MsgID(expMsg.MessageID)
	hidTGID := gw.idMap.MsgID(hidMsg.MessageID)
	recTGID := gw.idMap.MsgID(recMsg.MessageID)
	replyChildTGID := gw.idMap.MsgID(replyToPreMsg.MessageID)
	visTGID := gw.idMap.MsgID(visMsg.MessageID)
	clearedDMTGID := gw.idMap.MsgID(clearedDM.MessageID)

	// channels.getMessages: u2 requests pre-join, expired, hidden, recalled, reply-to-prejoin parent, and visible msg.
	chGetRes, err := callRPC(t, gw, s2, &tg.ChannelsGetMessagesRequest{
		Channel: inputCh,
		ID: []tg.InputMessageClass{
			&tg.InputMessageID{ID: oldTGID},
			&tg.InputMessageID{ID: expTGID},
			&tg.InputMessageID{ID: hidTGID},
			&tg.InputMessageID{ID: recTGID},
			&tg.InputMessageReplyTo{ID: replyChildTGID},
			&tg.InputMessageID{ID: visTGID},
		},
	})
	if err != nil {
		t.Fatalf("channels.getMessages failed: %v", err)
	}
	var chGot []string
	switch cr := chGetRes.(type) {
	case *tg.MessagesMessages:
		for _, m := range cr.Messages {
			if msg, ok := m.(*tg.Message); ok {
				chGot = append(chGot, msg.Message)
			}
		}
	case *tg.MessagesChannelMessages:
		for _, m := range cr.Messages {
			if msg, ok := m.(*tg.Message); ok {
				chGot = append(chGot, msg.Message)
			}
		}
	}
	chJoined := strings.Join(chGot, "|")
	for _, forbidden := range []string{"secret_prejoin_token", "expired_token_mt", "locally_hidden_secret", "recalled_secret_msg"} {
		if strings.Contains(chJoined, forbidden) {
			t.Fatalf("P0 fetchMessagesByInputIDs (channels.getMessages) leaked %q to u2: %v", forbidden, chGot)
		}
	}
	if !strings.Contains(chJoined, "visible_token_mt") {
		t.Fatalf("P0 fetchMessagesByInputIDs (channels.getMessages) missing valid visible_token_mt: %v", chGot)
	}

	// messages.getMessages: u2 requests cleared DM, pre-join, expired, hidden, recalled, reply-to-prejoin parent, and visible msg.
	msgGetRes, err := callRPC(t, gw, s2, &tg.MessagesGetMessagesRequest{
		ID: []tg.InputMessageClass{
			&tg.InputMessageID{ID: clearedDMTGID},
			&tg.InputMessageID{ID: oldTGID},
			&tg.InputMessageID{ID: expTGID},
			&tg.InputMessageID{ID: hidTGID},
			&tg.InputMessageID{ID: recTGID},
			&tg.InputMessageReplyTo{ID: replyChildTGID},
			&tg.InputMessageID{ID: visTGID},
		},
	})
	if err != nil {
		t.Fatalf("messages.getMessages failed: %v", err)
	}
	var mGot []string
	if mm, ok := msgGetRes.(*tg.MessagesMessages); ok {
		for _, m := range mm.Messages {
			if msg, ok := m.(*tg.Message); ok {
				mGot = append(mGot, msg.Message)
			}
		}
	}
	mJoined := strings.Join(mGot, "|")
	for _, forbidden := range []string{"cleared_dm_secret", "secret_prejoin_token", "expired_token_mt", "locally_hidden_secret", "recalled_secret_msg"} {
		if strings.Contains(mJoined, forbidden) {
			t.Fatalf("P0 fetchMessagesByInputIDs (messages.getMessages) leaked %q to u2: %v", forbidden, mGot)
		}
	}
	if !strings.Contains(mJoined, "visible_token_mt") {
		t.Fatalf("P0 fetchMessagesByInputIDs (messages.getMessages) missing valid visible_token_mt: %v", mGot)
	}
}

func TestRound23AndroidColdBootDHLimitLegacyRegisterDeviceAndContainer(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 99288, "test01", "Test123456!")

	// 1. Legacy Android tgnet ConnectionTypePush account.registerDevice#637ea878 (token_type=7 internal push socket) -> BoolTrue, no DB bloat
	{
		b := &bin.Buffer{}
		b.PutID(0x637ea878)
		b.PutInt(7)
		b.PutString("ephemeral_push_session_7")
		res, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: s1, msgID: 1, buf: b}, 0x637ea878)
		if err != nil {
			t.Fatalf("legacy account.registerDevice#637ea878 (type=7) failed: %v", err)
		}
		if _, ok := res.(*tg.BoolTrue); !ok {
			t.Fatalf("expected *tg.BoolTrue, got %T", res)
		}
		toks, _ := st.ListPushDeviceTokens(ctx, u1.UID)
		for _, tk := range toks {
			if tk.TokenType == 7 {
				t.Fatalf("ephemeral internal push token_type=7 should not be persisted: %+v", tk)
			}
		}
	}

	// 2. Legacy account.registerDevice#637ea878 with real FCM token_type=2 -> BoolTrue and persisted
	{
		b := &bin.Buffer{}
		b.PutID(0x637ea878)
		b.PutInt(2)
		b.PutString("fcm_legacy_android_tok_r23")
		res, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: s1, msgID: 2, buf: b}, 0x637ea878)
		if err != nil {
			t.Fatalf("legacy account.registerDevice#637ea878 (type=2) failed: %v", err)
		}
		if _, ok := res.(*tg.BoolTrue); !ok {
			t.Fatalf("expected *tg.BoolTrue, got %T", res)
		}
		toks, _ := st.ListPushDeviceTokens(ctx, u1.UID)
		found := false
		for _, tk := range toks {
			if tk.TokenType == 2 && tk.Token == "fcm_legacy_android_tok_r23" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected legacy type=2 push token to be persisted, got %+v", toks)
		}
	}

	// 3. Single IP 60 consecutive DH handshakes (Android cold-boot + NAT) MUST NOT be blocked, while #241 MUST be rate-limited!
	testIP := "198.51.100.42"
	for i := 1; i <= 60; i++ {
		if !gw.allowDHExchange(testIP) {
			t.Fatalf("DH rate limit falsely rejected legitimate handshake #%d/60 on single IP", i)
		}
	}
	for i := 61; i <= maxDHExchangesPerIPMin; i++ {
		if !gw.allowDHExchange(testIP) {
			t.Fatalf("DH rate limit rejected handshake #%d <= maxDHExchangesPerIPMin (%d)", i, maxDHExchangesPerIPMin)
		}
	}
	if gw.allowDHExchange(testIP) {
		t.Fatalf("DH rate limit failed to reject handshake #%d (> maxDHExchangesPerIPMin=%d)", maxDHExchangesPerIPMin+1, maxDHExchangesPerIPMin)
	}

	// 4. Container limit: 100 small RPCs allowed (legacy Android cold login), 200 still rejected with errEnvelopeLimitExceeded
	{
		b := &bin.Buffer{}
		b.PutID(proto.MessageContainerTypeID)
		b.PutInt(100)
		for i := 0; i < 100; i++ {
			inner := &bin.Buffer{}
			_ = (&mt.PingRequest{PingID: int64(i + 1)}).Encode(inner)
			b.PutLong(time.Now().UnixNano() + int64(i*4))
			b.PutInt(i*2 + 1)
			b.PutInt(len(inner.Buf))
			b.Put(inner.Buf)
		}
		if err := gw.dispatchEnvelope(&reqCtx{ctx: ctx, session: s1, msgID: time.Now().UnixNano(), buf: b}); err != nil {
			t.Fatalf("100-item MessageContainer should be allowed (<= maxContainerMessages=160), got %v", err)
		}
	}
	{
		b := &bin.Buffer{}
		b.PutID(proto.MessageContainerTypeID)
		b.PutInt(200)
		if err := gw.dispatchEnvelope(&reqCtx{ctx: ctx, session: s1, msgID: time.Now().UnixNano(), buf: b}); !errors.Is(err, errEnvelopeLimitExceeded) {
			t.Fatalf("200-item MessageContainer must still return errEnvelopeLimitExceeded, got %v", err)
		}
	}
}

