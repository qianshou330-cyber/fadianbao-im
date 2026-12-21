package mtproto

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
)

func TestRound23MTProtoP0SearchChannelDiffTTLStickersAndLangpack(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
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
}
