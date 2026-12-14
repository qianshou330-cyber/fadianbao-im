package store

import (
	"context"
	"testing"

	"fadianbao/server/internal/models"
)

func TestRound15StoreSearchSecurityOneWayContactsAndPushTokens(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	alice := &models.User{UID: "u_r15_alice", Username: "alice_r15", Nickname: "Alice One", Phone: "+8613800138001", Role: models.RoleMember, Status: "active"}
	bob := &models.User{UID: "u_r15_bob", Username: "bob_r15", Nickname: "Bob_Percent%User", Phone: "13900139002", Role: models.RoleMember, Status: "active"}
	carol := &models.User{UID: "u_r15_carol", Username: "carol_r15", Nickname: "Carol Frozen", Phone: "+8613700137003", Role: models.RoleMember, Status: "frozen"}
	if err := st.CreateUser(ctx, alice); err != nil {
		t.Fatalf("create alice: %v", err)
	}
	if err := st.CreateUser(ctx, bob); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if err := st.CreateUser(ctx, carol); err != nil {
		t.Fatalf("create carol: %v", err)
	}

	// FdbID populated & GetUserByID works
	gotAlice, err := st.GetUserByID(ctx, alice.ID)
	if err != nil || gotAlice.UID != alice.UID || gotAlice.FdbID != 100000+alice.ID {
		t.Fatalf("GetUserByID mismatch: %+v err=%v", gotAlice, err)
	}

	// P0-1: GetUserByUsername strictly matches username, NEVER phone
	if u, err := st.GetUserByUsername(ctx, "ALICE_R15"); err != nil || u.UID != alice.UID {
		t.Fatalf("GetUserByUsername case-insensitive failed: u=%+v err=%v", u, err)
	}
	if u, err := st.GetUserByUsername(ctx, "+8613800138001"); err == nil || u != nil {
		t.Fatalf("P0-1 REGRESSION: GetUserByUsername matched phone: %+v", u)
	}

	// P0-2: GetUserByPhone rejects <7 digits and arbitrary suffix; allows exact & CN 11 <-> 86+11
	if _, err := st.GetUserByPhone(ctx, "8001"); err == nil {
		t.Fatal("P0-2 REGRESSION: 4-digit suffix matched GetUserByPhone")
	}
	if _, err := st.GetUserByPhone(ctx, "0138001"); err == nil {
		t.Fatal("P0-2 REGRESSION: 7-digit suffix matched 11-digit phone")
	}
	if u, err := st.GetUserByPhone(ctx, "13800138001"); err != nil || u.UID != alice.UID {
		t.Fatalf("11-digit CN lookup for +86 stored phone failed: u=%+v err=%v", u, err)
	}
	if u, err := st.GetUserByPhone(ctx, "+86 139-0013-9002"); err != nil || u.UID != bob.UID {
		t.Fatalf("+86 formatted lookup for 11-digit stored phone failed: u=%+v err=%v", u, err)
	}

	// P0-3: ListUsers never matches phone substrings, filters frozen users, ranks exact FdbID/username first
	if res, _ := st.ListUsers(ctx, "138001", 20); len(res) != 0 {
		t.Fatalf("P0-3 REGRESSION: phone substring matched users: %+v", res)
	}
	if res, _ := st.ListUsers(ctx, "carol_r15", 20); len(res) != 0 {
		t.Fatalf("P2-2 REGRESSION: frozen user returned by ListUsers: %+v", res)
	}
	// Wildcard '%' must be treated literally (only Bob has literal '%' in nickname)
	pctRes, _ := st.ListUsers(ctx, "%", 20)
	if len(pctRes) != 1 || pctRes[0].UID != bob.UID {
		t.Fatalf("P0-3 REGRESSION: wildcard %% matched unexpected users: %+v", pctRes)
	}
	// Exact FdbID search hits Alice
	fdbRes, _ := st.ListUsers(ctx, models.NormalizeSearchQuery("１００００"+string(rune('0'+alice.ID))), 20)
	if alice.ID < 10 && (len(fdbRes) != 1 || fdbRes[0].UID != alice.UID) {
		t.Fatalf("FdbID search failed: %+v", fdbRes)
	}

	// Official one-way contacts: AddFriend, preserve remark on empty re-add, DeleteContact one-way
	if err := st.AddFriend(ctx, alice.UID, bob.UID, "Bobby"); err != nil {
		t.Fatalf("AddFriend(alice->bob): %v", err)
	}
	if !st.HasContact(ctx, alice.UID, bob.UID) {
		t.Fatal("expected HasContact(alice, bob)=true")
	}
	if st.HasContact(ctx, bob.UID, alice.UID) {
		t.Fatal("ONE-WAY REGRESSION: AddFriend(alice->bob) must NOT write bob->alice")
	}
	if st.IsMutualContact(ctx, alice.UID, bob.UID) {
		t.Fatal("expected IsMutualContact=false before bob adds alice")
	}
	// Re-add with empty remark preserves "Bobby" (P2-6)
	if err := st.AddFriend(ctx, alice.UID, bob.UID, ""); err != nil {
		t.Fatalf("re-add empty remark: %v", err)
	}
	if rem, _, ok, _ := st.GetFriendship(ctx, alice.UID, bob.UID); !ok || rem != "Bobby" {
		t.Fatalf("P2-6 REGRESSION: empty remark wiped existing remark, got %q ok=%v", rem, ok)
	}
	// Mutual once bob adds alice
	if err := st.AddFriend(ctx, bob.UID, alice.UID, "Ali"); err != nil {
		t.Fatalf("AddFriend(bob->alice): %v", err)
	}
	if !st.IsMutualContact(ctx, alice.UID, bob.UID) {
		t.Fatal("expected IsMutualContact=true after both add each other")
	}
	// One-way delete removes alice->bob while preserving bob->alice and Bob's remark "Ali"
	if err := st.DeleteContact(ctx, alice.UID, bob.UID); err != nil {
		t.Fatalf("DeleteContact: %v", err)
	}
	if st.HasContact(ctx, alice.UID, bob.UID) {
		t.Fatal("expected HasContact(alice, bob)=false after delete")
	}
	if rem, _, ok, _ := st.GetFriendship(ctx, bob.UID, alice.UID); !ok || rem != "Ali" {
		t.Fatalf("ONE-WAY DELETE REGRESSION: peer contact/remark lost, ok=%v rem=%q", ok, rem)
	}

	// HasConversationHistory
	if st.HasConversationHistory(ctx, alice.UID, bob.UID) {
		t.Fatal("expected HasConversationHistory=false before any DM")
	}
	dmKey := "p:" + alice.UID + ":" + bob.UID
	if alice.UID > bob.UID {
		dmKey = "p:" + bob.UID + ":" + alice.UID
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r15_hist_1",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hi"}`,
	})
	if !st.HasConversationHistory(ctx, alice.UID, bob.UID) || !st.HasConversationHistory(ctx, bob.UID, alice.UID) {
		t.Fatal("expected HasConversationHistory=true in both directions after message saved")
	}

	// ListPushDeviceTokensByUsers returns ONLY token_type = 1 (Alert), excluding token_type = 9 (VoIP)
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: alice.UID, TokenType: 1, Token: "aa11bb22cc33dd44ee55ff6677889900"})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: alice.UID, TokenType: 9, Token: "ff99ee88dd77cc66bb55aa4433221100"})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: 9, Token: "11223344556677889900aabbccddeeff"})
	tokMap, err := st.ListPushDeviceTokensByUsers(ctx, []string{alice.UID, bob.UID})
	if err != nil {
		t.Fatalf("ListPushDeviceTokensByUsers: %v", err)
	}
	if len(tokMap[alice.UID]) != 1 || tokMap[alice.UID][0].TokenType != 1 {
		t.Fatalf("expected only alert token (type=1) for alice, got %+v", tokMap[alice.UID])
	}
	if len(tokMap[bob.UID]) != 0 {
		t.Fatalf("expected VoIP-only bob excluded, got %+v", tokMap[bob.UID])
	}
}
