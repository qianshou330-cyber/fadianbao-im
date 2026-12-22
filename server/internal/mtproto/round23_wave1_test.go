package mtproto

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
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
	// Demote u2 back to regular member before testing late-member pre_history_hidden enforcement
	// (Round 25 R25-SRV-06 exempts group admins from pre_history_hidden).
	_ = st.SetGroupAdmin(ctx, grp.GroupID, u2.UID, u1.UID, "member", nil, "")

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

func TestRound23MTProtoPipelined3WayDHExchange(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	// Use real local TCP loopback so 3 pipelined frames buffer cleanly just like Android tgnet beginHandshake(HandshakeTypeAll).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	srvCtx, srvCancel := context.WithCancel(context.Background())
	defer srvCancel()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		gw.HandleRawConn(srvCtx, conn)
	}()

	clientRaw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer clientRaw.Close()
	if _, err := clientRaw.Write(codec.IntermediateClientStart[:]); err != nil {
		t.Fatalf("write intermediate header: %v", err)
	}
	clientMC := newMTConn(clientRaw, clientRaw, clientRaw, serverIntermediateCodec{})

	readUnenc := func(out bin.Decoder) {
		t.Helper()
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		b := &bin.Buffer{}
		if err := clientMC.Recv(rctx, b); err != nil {
			t.Fatalf("client Recv failed: %v", err)
		}
		var umsg proto.UnencryptedMessage
		if err := umsg.Decode(b); err != nil {
			t.Fatalf("decode UnencryptedMessage: %v", err)
		}
		b.ResetTo(umsg.MessageData)
		if err := out.Decode(b); err != nil {
			t.Fatalf("decode payload %T: %v", out, err)
		}
	}

	type hs struct {
		name        string
		dc          int
		isTemp      bool
		expiresIn   int
		nonce       bin.Int128
		serverNonce bin.Int128
		newNonce    bin.Int256
		pqBytes     []byte
		aesKey      []byte
		aesIV       []byte
		authKey     crypto.AuthKey
	}
	handshakes := []*hs{
		{name: "Perm", dc: 1, isTemp: false},
		{name: "Temp", dc: 1, isTemp: true, expiresIn: 86400},
		{name: "MediaTemp", dc: -1, isTemp: true, expiresIn: 86400},
	}
	byNonce := make(map[bin.Int128]*hs, len(handshakes))
	for i, h := range handshakes {
		_, _ = rand.Read(h.nonce[:])
		h.nonce[0] = byte(0xA0 + i)
		_, _ = rand.Read(h.newNonce[:])
		byNonce[h.nonce] = h
	}

	// Step 1: Pipeline ALL 3 req_pq_multi back-to-back BEFORE reading any ResPQ!
	for _, h := range handshakes {
		if err := writeIntermediateUnencrypted(t, clientMC, &mt.ReqPqMultiRequest{Nonce: h.nonce}); err != nil {
			t.Fatalf("send req_pq_multi (%s): %v", h.name, err)
		}
	}
	for i := 0; i < len(handshakes); i++ {
		var res mt.ResPQ
		readUnenc(&res)
		h, ok := byNonce[res.Nonce]
		if !ok {
			t.Fatalf("unexpected ResPQ nonce %x", res.Nonce)
		}
		h.serverNonce = res.ServerNonce
		h.pqBytes = append([]byte(nil), res.Pq...)
	}

	// Factor fixed PQ = 0x17ED48941A08F981 = 0x494C553B * 0x53911073
	pVal := big.NewInt(0x494C553B)
	qVal := big.NewInt(0x53911073)
	if new(big.Int).Mul(pVal, qVal).Cmp(big.NewInt(0x17ED48941A08F981)) != 0 {
		t.Fatalf("invalid test pq factors")
	}

	// Step 2: Send all 3 req_DH_params in interleaved order (MediaTemp, Perm, Temp)
	reqDHOrder := []*hs{handshakes[2], handshakes[0], handshakes[1]}
	for _, h := range reqDHOrder {
		innerBuf := &bin.Buffer{}
		if h.isTemp {
			if err := (&mt.PQInnerDataTempDC{
				Pq:          h.pqBytes,
				P:           pVal.Bytes(),
				Q:           qVal.Bytes(),
				Nonce:       h.nonce,
				ServerNonce: h.serverNonce,
				NewNonce:    h.newNonce,
				DC:          h.dc,
				ExpiresIn:   h.expiresIn,
			}).Encode(innerBuf); err != nil {
				t.Fatalf("encode PQInnerDataTempDC (%s): %v", h.name, err)
			}
		} else {
			if err := (&mt.PQInnerDataDC{
				Pq:          h.pqBytes,
				P:           pVal.Bytes(),
				Q:           qVal.Bytes(),
				Nonce:       h.nonce,
				ServerNonce: h.serverNonce,
				NewNonce:    h.newNonce,
				DC:          h.dc,
			}).Encode(innerBuf); err != nil {
				t.Fatalf("encode PQInnerDataDC (%s): %v", h.name, err)
			}
		}
		encRSA, err := crypto.RSAPad(innerBuf.Raw(), &gw.rsaKey.PublicKey, rand.Reader)
		if err != nil {
			t.Fatalf("RSAPad (%s): %v", h.name, err)
		}
		if err := writeIntermediateUnencrypted(t, clientMC, &mt.ReqDHParamsRequest{
			Nonce:                h.nonce,
			ServerNonce:          h.serverNonce,
			P:                    pVal.Bytes(),
			Q:                    qVal.Bytes(),
			PublicKeyFingerprint: crypto.RSAFingerprint(&gw.rsaKey.PublicKey),
			EncryptedData:        encRSA,
		}); err != nil {
			t.Fatalf("send req_DH_params (%s): %v", h.name, err)
		}
	}

	// Read all 3 ServerDHParamsOk and prepare client DH replies
	clientReplies := make(map[*hs]*mt.SetClientDHParamsRequest, len(handshakes))
	for i := 0; i < len(handshakes); i++ {
		var okResp mt.ServerDHParamsOk
		readUnenc(&okResp)
		h, ok := byNonce[okResp.Nonce]
		if !ok || okResp.ServerNonce != h.serverNonce {
			t.Fatalf("unexpected ServerDHParamsOk nonce/server_nonce")
		}
		h.aesKey, h.aesIV = crypto.TempAESKeys(h.newNonce.BigInt(), h.serverNonce.BigInt())
		plain, err := crypto.DecryptExchangeAnswer(okResp.EncryptedAnswer, h.aesKey, h.aesIV)
		if err != nil {
			t.Fatalf("decrypt ServerDHParamsOk (%s): %v", h.name, err)
		}
		var inner mt.ServerDHInnerData
		if err := inner.Decode(&bin.Buffer{Buf: plain}); err != nil {
			t.Fatalf("decode ServerDHInnerData (%s): %v", h.name, err)
		}
		dhPrime := new(big.Int).SetBytes(inner.DhPrime)
		gA := new(big.Int).SetBytes(inner.GA)
		bPriv, gB, err := generateDHGA(inner.G, dhPrime)
		if err != nil {
			t.Fatalf("generateDHGA (%s): %v", h.name, err)
		}
		var rawAuth crypto.Key
		if !crypto.FillBytes(new(big.Int).Exp(gA, bPriv, dhPrime), rawAuth[:]) {
			t.Fatalf("FillBytes authKey (%s)", h.name)
		}
		h.authKey = rawAuth.WithID()

		cInner := &bin.Buffer{}
		if err := (&mt.ClientDHInnerData{
			Nonce:       h.nonce,
			ServerNonce: h.serverNonce,
			RetryID:     0,
			GB:          gB.Bytes(),
		}).Encode(cInner); err != nil {
			t.Fatalf("encode ClientDHInnerData (%s): %v", h.name, err)
		}
		encClient, err := crypto.EncryptExchangeAnswer(rand.Reader, cInner.Raw(), h.aesKey, h.aesIV)
		if err != nil {
			t.Fatalf("EncryptExchangeAnswer (%s): %v", h.name, err)
		}
		clientReplies[h] = &mt.SetClientDHParamsRequest{
			Nonce:         h.nonce,
			ServerNonce:   h.serverNonce,
			EncryptedData: encClient,
		}
	}

	// Step 3: Send all 3 set_client_DH_params in another interleaved order (Temp, MediaTemp, Perm)
	setOrder := []*hs{handshakes[1], handshakes[2], handshakes[0]}
	for _, h := range setOrder {
		if err := writeIntermediateUnencrypted(t, clientMC, clientReplies[h]); err != nil {
			t.Fatalf("send set_client_DH_params (%s): %v", h.name, err)
		}
	}
	for i := 0; i < len(handshakes); i++ {
		var genOK mt.DhGenOk
		readUnenc(&genOK)
		h, ok := byNonce[genOK.Nonce]
		if !ok || genOK.ServerNonce != h.serverNonce {
			t.Fatalf("unexpected DhGenOk nonce/server_nonce")
		}
		wantHash := crypto.NonceHash1(h.newNonce, h.authKey.Value)
		if genOK.NewNonceHash1 != wantHash {
			t.Fatalf("DhGenOk (%s) NewNonceHash1 mismatch", h.name)
		}
	}

	_ = clientRaw.Close()
	select {
	case <-srvDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("HandleRawConn did not exit cleanly after 3-way pipelined DH")
	}

	// Verify ALL 3 keys (Perm + Temp + MediaTemp) were persisted into Gateway with exact IsTemp flags!
	ctx := context.Background()
	for _, h := range handshakes {
		id64 := int64(binary.LittleEndian.Uint64(h.authKey.ID[:]))
		entry, ok, lerr := gw.lookupAuthKey(ctx, id64)
		if lerr != nil || !ok || entry == nil {
			t.Fatalf("pipelined DH key %s (id=%d) missing from gateway: ok=%v err=%v", h.name, id64, ok, lerr)
		}
		if entry.IsTemp != h.isTemp {
			t.Fatalf("pipelined DH key %s IsTemp=%v, want %v", h.name, entry.IsTemp, h.isTemp)
		}
	}
}

func TestRound23MTProtoSameTempKeyDualSessionBindRace(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// 1. Authenticated permanent key (with recorded DB session)
	sPerm, u1 := signInTestSession(t, gw, 99291, "test01", "Test123456!")
	permEntry, ok, err := gw.lookupAuthKey(ctx, sPerm.AuthKeyID64)
	if err != nil || !ok || permEntry == nil {
		t.Fatalf("lookup perm key failed: ok=%v err=%v", ok, err)
	}
	_, _, _, _, _, _, wantDBSid := sPerm.getClientMeta()
	if wantDBSid == "" {
		t.Fatalf("expected non-empty dbSid on signed-in perm session")
	}

	// 2. Fresh PFS temp key shared by TWO distinct liveSessions: S1 (Generic) and S2 (Push/Download)
	var rawTemp crypto.Key
	_, _ = rand.Read(rawTemp[:])
	entryTemp := gw.saveAuthKeyWithMeta(ctx, rawTemp.WithID(), 0, true, int(time.Now().Add(time.Hour).Unix()))
	sGeneric, _ := gw.ensureLiveSession(77001, entryTemp, nil)
	sPush, _ := gw.ensureLiveSession(77002, entryTemp, nil)

	// 3. S2 races ~40ms AHEAD of S1's auth.bindTempAuthKey and calls an authenticated RPC
	type raceResult struct {
		res bin.Encoder
		err error
	}
	raceCh := make(chan raceResult, 1)
	go func() {
		res, rpcErr := callRPC(t, gw, sPush, &tg.UsersGetUsersRequest{
			ID: []tg.InputUserClass{&tg.InputUserSelf{}},
		})
		raceCh <- raceResult{res: res, err: rpcErr}
	}()

	time.Sleep(40 * time.Millisecond)

	// 4. S1 calls auth.bindTempAuthKey linking entryTemp -> permEntry
	expiresAt := int(time.Now().Add(time.Hour).Unix())
	encBind, err := crypto.EncryptBindMessage(rand.Reader, permEntry.Key, time.Now().Unix()<<32, &crypto.BindAuthKeyInner{
		Nonce:         556677,
		TempAuthKeyID: entryTemp.KeyID64,
		PermAuthKeyID: permEntry.KeyID64,
		TempSessionID: sGeneric.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage: %v", err)
	}
	bindRes, err := callRPC(t, gw, sGeneric, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permEntry.KeyID64,
		Nonce:            556677,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encBind,
	})
	if err != nil {
		t.Fatalf("S1 auth.bindTempAuthKey failed: %v", err)
	}
	if _, ok := bindRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from auth.bindTempAuthKey, got %T", bindRes)
	}

	// 5. S2 MUST wake seamlessly, inherit UserUID + DBSessionID, and succeed WITHOUT 401 AUTH_KEY_PERM_EMPTY!
	select {
	case rr := <-raceCh:
		if rr.err != nil {
			t.Fatalf("REGRESSION: S2 racing ahead of S1 bindTempAuthKey failed (must NOT return 401 AUTH_KEY_PERM_EMPTY): %v", rr.err)
		}
		uv, ok := rr.res.(*tg.UserClassVector)
		if !ok || len(uv.Elems) != 1 {
			t.Fatalf("expected 1 self user from S2 UsersGetUsersRequest, got %T", rr.res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("S2 requireAuth timed out waiting for S1 bindTempAuthKey")
	}

	if gotUID := sPush.getUserUID(); gotUID != u1.UID {
		t.Fatalf("expected S2 to inherit UserUID=%q, got %q", u1.UID, gotUID)
	}
	_, _, _, _, _, _, gotSid := sPush.getClientMeta()
	if gotSid != wantDBSid {
		t.Fatalf("expected S2 to inherit DBSessionID=%q, got %q", wantDBSid, gotSid)
	}
	gw.mu.RLock()
	_, indexed := gw.sessionsByUser[u1.UID][sPush.key()]
	gw.mu.RUnlock()
	if !indexed {
		t.Fatalf("expected S2 to be indexed in gw.sessionsByUser[%q]", u1.UID)
	}

	// 6. Negative control: an unbound temp key that NEVER calls bindTempAuthKey MUST still return 401 AUTH_KEY_PERM_EMPTY!
	var rawUnbound crypto.Key
	_, _ = rand.Read(rawUnbound[:])
	entryUnbound := gw.saveAuthKeyWithMeta(ctx, rawUnbound.WithID(), 0, true, int(time.Now().Add(time.Hour).Unix()))
	sUnbound, _ := gw.ensureLiveSession(77003, entryUnbound, nil)
	_, unboundErr := callRPC(t, gw, sUnbound, &tg.UsersGetUsersRequest{
		ID: []tg.InputUserClass{&tg.InputUserSelf{}},
	})
	if rpcErr, ok := tgerr.As(unboundErr); !ok || rpcErr.Code != 401 || rpcErr.Message != "AUTH_KEY_PERM_EMPTY" {
		t.Fatalf("negative control: truly unbound temp key must still return 401 AUTH_KEY_PERM_EMPTY, got %v", unboundErr)
	}
}

func TestRound23MTProtoLegacyPushRegisterDeviceType7OnUnboundTempKey(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	var rawTemp crypto.Key
	_, _ = rand.Read(rawTemp[:])
	entryTemp := gw.saveAuthKeyWithMeta(ctx, rawTemp.WithID(), 0, true, int(time.Now().Add(time.Hour).Unix()))
	sPush, _ := gw.ensureLiveSession(77009, entryTemp, nil)

	// 1. Legacy 0x637ea878 token_type=7 on unbound temp key MUST return BoolTrue immediately (never 401 AUTH_KEY_PERM_EMPTY)
	start := time.Now()
	b := &bin.Buffer{}
	b.PutID(0x637ea878)
	b.PutInt(7)
	b.PutString("tgnet_push_socket_heartbeat")
	res, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sPush, msgID: 1, buf: b}, 0x637ea878)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("0x637ea878 token_type=7 on unbound temp key must NOT fail, got %v", err)
	}
	if _, ok := res.(*tg.BoolTrue); !ok {
		t.Fatalf("expected *tg.BoolTrue, got %T", res)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("0x637ea878 token_type=7 should return immediately without waiting on requireAuth, took %v", elapsed)
	}

	// 2. Real external token_type=2 on unbound temp key MUST still enforce requireAuth -> 401 AUTH_KEY_PERM_EMPTY
	b2 := &bin.Buffer{}
	b2.PutID(0x637ea878)
	b2.PutInt(2)
	b2.PutString("real_fcm_token_must_auth")
	_, err2 := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sPush, msgID: 2, buf: b2}, 0x637ea878)
	if rpcErr, ok := tgerr.As(err2); !ok || rpcErr.Code != 401 || rpcErr.Message != "AUTH_KEY_PERM_EMPTY" {
		t.Fatalf("0x637ea878 token_type=2 on unbound temp key must return 401 AUTH_KEY_PERM_EMPTY, got %v", err2)
	}
}

func TestRound23MTProtoZeroSaltMediaDownloadNoBadServerSalt(t *testing.T) {
	// 1. Pure classifier unit checks (iOS/Windows ping probes vs Android ConnectionTypeDownload RPCs).
	encodeObj := func(enc bin.Encoder) []byte {
		var b bin.Buffer
		if err := enc.Encode(&b); err != nil {
			t.Fatalf("encode %T: %v", enc, err)
		}
		return b.Copy()
	}
	if !shouldRejectZeroSaltWithBadServerSalt(encodeObj(&mt.PingRequest{PingID: 1})) {
		t.Fatalf("bare mt.PingRequest with Salt=0 must trigger BadServerSalt for iOS/Windows time-fix")
	}
	if !shouldRejectZeroSaltWithBadServerSalt(encodeObj(&mt.PingDelayDisconnectRequest{PingID: 2, DisconnectDelay: 75})) {
		t.Fatalf("bare mt.PingDelayDisconnectRequest with Salt=0 must trigger BadServerSalt")
	}
	pingBody := encodeObj(&mt.PingRequest{PingID: 3})
	ackBody := encodeObj(&mt.MsgsAck{MsgIDs: []int64{1}})
	pingAckContainer := encodeObj(&proto.MessageContainer{
		Messages: []proto.Message{
			{ID: 4, SeqNo: 0, Bytes: len(pingBody), Body: pingBody},
			{ID: 8, SeqNo: 0, Bytes: len(ackBody), Body: ackBody},
		},
	})
	if !shouldRejectZeroSaltWithBadServerSalt(pingAckContainer) {
		t.Fatalf("msg_container([ping, msgs_ack]) with Salt=0 must trigger BadServerSalt")
	}
	mediaReq := encodeObj(&tg.InvokeWithoutUpdatesRequest{
		Query: &tg.HelpGetConfigRequest{},
	})
	if shouldRejectZeroSaltWithBadServerSalt(mediaReq) {
		t.Fatalf("invokeWithoutUpdates RPC with Salt=0 must NOT trigger BadServerSalt")
	}
	mixedContainer := encodeObj(&proto.MessageContainer{
		Messages: []proto.Message{
			{ID: 4, SeqNo: 1, Bytes: len(mediaReq), Body: mediaReq},
			{ID: 8, SeqNo: 0, Bytes: len(ackBody), Body: ackBody},
		},
	})
	if shouldRejectZeroSaltWithBadServerSalt(mixedContainer) {
		t.Fatalf("msg_container containing RPC with Salt=0 must NOT trigger BadServerSalt")
	}

	// 2. Full wire-level TCP test: after DH, sending Salt=0 invokeWithoutUpdates(help.getConfig)
	// (modeling Android ConnectionTypeDownload with empty mediaServerSalts) MUST receive
	// NewSessionCreated(ServerSalt!=0) + RPC result, NEVER mt.BadServerSalt!
	_, _, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pubKeys := []exchange.PublicKey{{RSA: &privKey.PublicKey}}
	cip := crypto.NewClientCipher(rand.Reader)
	msgIDGen := proto.NewMessageIDGen(clock.System.Now)

	conn := dialObfs2Abridged(t, addr, 2)
	defer conn.Close()
	dhRes, err := exchange.NewExchanger(conn, 2).
		WithClock(clock.System).
		WithRand(rand.Reader).
		WithTempMode(86400).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("temp DH failed: %v", err)
	}

	// Send invokeWithoutUpdates(help.getConfig) with Salt=0 on a fresh download-like session.
	sessID := int64(0x5152535455565758)
	reqMsgID := msgIDGen.New(proto.MessageFromClient)
	var out bin.Buffer
	if err := cip.Encrypt(dhRes.AuthKey, crypto.EncryptedMessageData{
		SessionID:              sessID,
		Salt:                   0, // Android ConnectionTypeDownload empty mediaServerSalts
		MessageID:              reqMsgID,
		SeqNo:                  1,
		MessageDataLen:         int32(len(mediaReq)),
		MessageDataWithPadding: mediaReq,
	}, &out); err != nil {
		t.Fatalf("encrypt salt=0 rpc: %v", err)
	}
	if err := conn.Send(ctx, &out); err != nil {
		t.Fatalf("send salt=0 rpc: %v", err)
	}

	var gotNewSessionSalt int64
	var gotConfig bool
	for i := 0; i < 6 && (!gotConfig || gotNewSessionSalt == 0); i++ {
		var respBuf bin.Buffer
		if err := conn.Recv(ctx, &respBuf); err != nil {
			t.Fatalf("recv frame %d: %v", i, err)
		}
		enc := &crypto.EncryptedMessage{}
		if err := enc.DecodeWithoutCopy(&respBuf); err != nil {
			t.Fatalf("decode enc frame %d: %v", i, err)
		}
		plain, err := cip.Decrypt(dhRes.AuthKey, enc)
		if err != nil {
			t.Fatalf("decrypt frame %d: %v", i, err)
		}
		pb := &bin.Buffer{Buf: plain.Data()}
		id, err := pb.PeekID()
		if err != nil {
			t.Fatalf("peek frame %d: %v", i, err)
		}
		switch id {
		case mt.BadServerSaltTypeID:
			t.Fatalf("server MUST NOT return mt.BadServerSalt for Android ConnectionTypeDownload Salt=0 RPC!")
		case mt.NewSessionCreatedTypeID:
			var nsc mt.NewSessionCreated
			if err := nsc.Decode(pb); err != nil {
				t.Fatalf("decode NewSessionCreated: %v", err)
			}
			gotNewSessionSalt = nsc.ServerSalt
		case proto.ResultTypeID:
			var res proto.Result
			if err := res.Decode(pb); err != nil {
				t.Fatalf("decode rpc_result: %v", err)
			}
			if res.RequestMessageID != reqMsgID {
				t.Fatalf("rpc_result req_msg_id mismatch: got %d want %d", res.RequestMessageID, reqMsgID)
			}
			var cfg tg.Config
			if err := cfg.Decode(&bin.Buffer{Buf: res.Result}); err != nil {
				t.Fatalf("decode help.Config from Salt=0 RPC: %v", err)
			}
			gotConfig = true
		}
	}
	if gotNewSessionSalt == 0 {
		t.Fatalf("expected mt.NewSessionCreated with non-zero ServerSalt to populate mediaServerSalts")
	}
	if !gotConfig {
		t.Fatalf("expected help.getConfig RPC result on Salt=0 ConnectionTypeDownload frame")
	}
}



