package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound19StoreHardeningAndNewHelpers(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()

	alice := &models.User{UID: "u_r19_alice", Username: "R19Alice", Phone: "+8613800138019", Role: models.RoleMember, Status: "active", CreatedAt: time.Now()}
	bob := &models.User{UID: "u_r19_bob", Username: "R19Bob", Phone: "+8613800138020", Role: models.RoleMember, Status: "active", CreatedAt: time.Now()}
	if err := ms.CreateUser(ctx, alice); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if err := ms.CreateUser(ctx, bob); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	// 1. P0-SRV-4: Duplicate case-insensitive username returns ErrConflict
	dupUser := &models.User{UID: "u_r19_dup", Username: "r19alice", Role: models.RoleMember, Status: "active"}
	if err := ms.CreateUser(ctx, dupUser); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate case-insensitive username, got %v", err)
	}

	// 2. P0-SRV-3: RevokeSession returns ErrNotFound for nonexistent / wrong owner; DeleteMTProtoKeysByPermID enforces owner isolation
	_ = ms.CreateSession(ctx, &models.UserSession{
		SessionID:     "sess_alice_1",
		UID:           alice.UID,
		PermAuthKeyID: 990011,
		CreatedAt:     time.Now(),
	})
	if err := ms.RevokeSession(ctx, bob.UID, "sess_alice_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound revoking another user's session, got %v", err)
	}
	if err := ms.RevokeSession(ctx, alice.UID, "sess_does_not_exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound revoking missing session, got %v", err)
	}
	if err := ms.RevokeSession(ctx, alice.UID, "sess_alice_1"); err != nil {
		t.Fatalf("expected owner RevokeSession to succeed, got %v", err)
	}

	_ = ms.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{AuthKeyID: 551100, PermAuthKeyID: 0, UserUID: alice.UID, AuthKey: []byte("k1")})
	_ = ms.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{AuthKeyID: 551101, PermAuthKeyID: 551100, UserUID: alice.UID, IsTemp: true, AuthKey: []byte("k2")})
	// Attacker bob or empty ownerUID MUST NOT delete alice's keys!
	_ = ms.DeleteMTProtoKeysByPermID(ctx, 551100, bob.UID)
	_ = ms.DeleteMTProtoKeysByPermID(ctx, 551100, "")
	if k, err := ms.GetMTProtoAuthKey(ctx, 551100); err != nil || k == nil {
		t.Fatalf("P0-SRV-3 REGRESSION: cross-user or empty ownerUID deleted alice perm key! err=%v", err)
	}
	if k, err := ms.GetMTProtoAuthKey(ctx, 551101); err != nil || k == nil {
		t.Fatalf("P0-SRV-3 REGRESSION: cross-user or empty ownerUID deleted alice temp key! err=%v", err)
	}
	// Owner alice CAN delete her own perm + temp keys
	if err := ms.DeleteMTProtoKeysByPermID(ctx, 551100, alice.UID); err != nil {
		t.Fatalf("owner DeleteMTProtoKeysByPermID: %v", err)
	}
	if k, _ := ms.GetMTProtoAuthKey(ctx, 551100); k != nil {
		t.Fatalf("expected alice perm key deleted")
	}
	if k, _ := ms.GetMTProtoAuthKey(ctx, 551101); k != nil {
		t.Fatalf("expected alice temp key deleted")
	}

	// 3. P1-SRV-3: Screenshot evidence is NEVER hidden by user_channel_clear_watermarks for non-admins!
	dmChan := canonicalPersonAuditKey(alice.UID, bob.UID)
	t0 := time.Now().Add(-5 * time.Minute)
	normalMsg := &models.AuditMessage{
		MessageID:   "m_r19_norm",
		ChannelID:   dmChan,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hello normal"}`,
		CreatedAt:   t0,
	}
	shotMsg := &models.AuditMessage{
		MessageID:   "m_r19_shot",
		ChannelID:   dmChan,
		ChannelType: models.ChannelTypePerson,
		FromUID:     bob.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: `{"type":13,"service_action":"screenshot_taken","text":"Bob 截取了屏幕截图"}`,
		CreatedAt:   t0.Add(time.Second),
	}
	_ = ms.SaveAuditMessage(ctx, normalMsg)
	_ = ms.SaveAuditMessage(ctx, shotMsg)
	_ = ms.SetUserChannelClearWatermark(ctx, alice.UID, dmChan, t0.Add(time.Minute))

	forViewer, err := ms.ListChannelMessagesForViewer(ctx, alice.UID, dmChan, models.ChannelTypePerson, 50)
	if err != nil {
		t.Fatalf("ListChannelMessagesForViewer: %v", err)
	}
	if len(forViewer) != 1 || forViewer[0].MessageID != shotMsg.MessageID {
		t.Fatalf("P1-SRV-3 REGRESSION: expected only screenshot evidence after watermark, got %+v", forViewer)
	}
	keysetMsgs, err := ms.ListChannelMessagesKeysetForViewer(ctx, alice.UID, dmChan, models.ChannelTypePerson, nil, nil, 50)
	if err != nil {
		t.Fatalf("ListChannelMessagesKeysetForViewer: %v", err)
	}
	if len(keysetMsgs) != 1 || keysetMsgs[0].MessageID != shotMsg.MessageID {
		t.Fatalf("P1-SRV-3 REGRESSION: keyset hid screenshot evidence, got %+v", keysetMsgs)
	}
	byTGID, _, err := ms.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
		ChannelID:   dmChan,
		ChannelType: models.ChannelTypePerson,
		ViewerUID:   alice.UID,
		Limit:       50,
	})
	if err != nil {
		t.Fatalf("ListChannelMessagesByTGID: %v", err)
	}
	if len(byTGID) != 1 || byTGID[0].MessageID != shotMsg.MessageID {
		t.Fatalf("P1-SRV-3 REGRESSION: ListChannelMessagesByTGID hid screenshot evidence, got %+v", byTGID)
	}

	// 4. P0-MTP-7 (store): ListGroupInviteUses enforces groupID ownership
	_ = ms.CreateGroup(ctx, &models.Group{GroupID: "g_r19_1", Name: "G1", OwnerUID: alice.UID, MemberUIDs: []string{alice.UID}})
	_ = ms.CreateGroupInvite(ctx, &models.GroupInvite{Slug: "slug_g1", GroupID: "g_r19_1", CreatorUID: alice.UID, CreatedAt: time.Now()})
	_ = ms.RecordGroupInviteUse(ctx, "slug_g1", "g_r19_1", bob.UID)
	usesRight, _ := ms.ListGroupInviteUses(ctx, "g_r19_1", "slug_g1", 10)
	usesWrong, _ := ms.ListGroupInviteUses(ctx, "g_r19_2", "slug_g1", 10)
	if len(usesRight) != 1 || len(usesWrong) != 0 {
		t.Fatalf("P0-MTP-7 REGRESSION: expected 1 use for g1 and 0 for g2, got right=%d wrong=%d", len(usesRight), len(usesWrong))
	}

	// 5. R19-M5: MiniApp PinnedSSLSHA256 & BotID persistence round-trip
	fp := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	app := &models.MiniApp{
		Slug:             "r19_pin_app",
		Title:            "Pinned App",
		BotUsername:      "r19_pin_bot",
		BotID:            880000123,
		URL:              "https://selfsigned.example.com",
		AllowInsecureSSL: true,
		PinnedSSLSHA256:  "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
		Enabled:          true,
	}
	if err := ms.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}
	gotApp, err := ms.GetMiniAppByID(ctx, app.ID)
	if err != nil || gotApp.PinnedSSLSHA256 != fp || gotApp.BotID != 880000123 {
		t.Fatalf("expected normalized PinnedSSLSHA256=%s BotID=880000123, got %+v err=%v", fp, gotApp, err)
	}

	// 6. P1-API-4 / R19-M2: SearchAllMessagesPaginated, CountPushDeviceTokensByType, CountUserTotalUnread
	page1, total, err := ms.SearchAllMessagesPaginated(ctx, "", "", dmChan, 1, 0)
	if err != nil || total != 2 || len(page1) != 1 {
		t.Fatalf("SearchAllMessagesPaginated page1: total=%d len=%d err=%v", total, len(page1), err)
	}
	page2, total2, err := ms.SearchAllMessagesPaginated(ctx, "", "", dmChan, 1, 1)
	if err != nil || total2 != 2 || len(page2) != 1 || page2[0].MessageID == page1[0].MessageID {
		t.Fatalf("SearchAllMessagesPaginated page2: total=%d len=%d err=%v", total2, len(page2), err)
	}

	_ = ms.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: alice.UID, TokenType: 1, Token: "tok_apns_1"})
	_ = ms.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 1, Token: "tok_apns_2"})
	_ = ms.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 9, Token: "tok_voip_1"})
	counts, err := ms.CountPushDeviceTokensByType(ctx)
	if err != nil || counts[1] != 2 || counts[9] != 1 {
		t.Fatalf("CountPushDeviceTokensByType: got %+v err=%v", counts, err)
	}

	unread, err := ms.CountUserTotalUnread(ctx, bob.UID)
	if err != nil || unread < 1 {
		t.Fatalf("CountUserTotalUnread for bob: got %d err=%v", unread, err)
	}
}
