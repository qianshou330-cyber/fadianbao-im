package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound18ExtractMediaFileIDAndStickerPackStrictMatching(t *testing.T) {
	// P0-A: URL extractor MUST require /api/v1/media/<id> and MUST NOT accept bare tokens or external URLs.
	if got := extractMediaFileIDFromStoreURL("m_victim_123"); got != "" {
		t.Fatalf("P0-A REGRESSION: bare token must not match as media URL, got %q", got)
	}
	if got := extractMediaFileIDFromStoreURL("https://example.com/m_victim_123.webp"); got != "" {
		t.Fatalf("P0-B REGRESSION: external URL must not match as local media URL, got %q", got)
	}
	if got := extractMediaFileIDFromStoreURL("/api/v1/media/m_victim_123/m?sig=abc&exp=999"); got != "m_victim_123" {
		t.Fatalf("expected m_victim_123 from signed path, got %q", got)
	}
	if got := extractMediaFileIDFromStoreURL("https://cdn.aiwl2027.com/api/v1/media/m_victim_123/poster"); got != "m_victim_123" {
		t.Fatalf("expected m_victim_123 from CDN media URL, got %q", got)
	}

	// P0-B: stickerPackItemsReferenceFileID MUST reject emoji or external URL substring spoofing.
	victimFID := "m_victim_secret_99"
	spoofEmojiJSON, _ := json.Marshal([]models.StickerItem{
		{ID: "st_1", Emoji: victimFID, MediaURL: "https://example.com/a.webp"},
	})
	if stickerPackItemsReferenceFileID(string(spoofEmojiJSON), victimFID) {
		t.Fatal("P0-B REGRESSION: sticker emoji containing victim file_id matched as media reference")
	}
	spoofExtURLJSON, _ := json.Marshal([]models.StickerItem{
		{ID: "st_2", Emoji: "😀", MediaURL: "https://example.com/" + victimFID + ".webp"},
	})
	if stickerPackItemsReferenceFileID(string(spoofExtURLJSON), victimFID) {
		t.Fatal("P0-B REGRESSION: external sticker media_url containing victim file_id matched as media reference")
	}
	legitIDJSON, _ := json.Marshal([]models.StickerItem{
		{ID: victimFID, Emoji: "😀", MediaURL: "https://example.com/a.webp"},
	})
	if !stickerPackItemsReferenceFileID(string(legitIDJSON), victimFID) {
		t.Fatal("expected exact item.id match to return true")
	}
	legitURLJSON, _ := json.Marshal([]models.StickerItem{
		{ID: "st_3", Emoji: "😀", MediaURL: "/api/v1/media/" + victimFID + "/m?sig=abc"},
	})
	if !stickerPackItemsReferenceFileID(string(legitURLJSON), victimFID) {
		t.Fatal("expected genuine /api/v1/media/<id> item.media_url to return true")
	}

	// P0-B: MemoryStore.IsMediaFileProtectedForUser MUST NOT treat spoofed sticker/story external URLs as unprotected.
	ctx := context.Background()
	ms := NewMemoryStore()
	alice := &models.User{UID: "u_r18_alice", Username: "r18alice", Role: models.RoleMember, CreatedAt: time.Now()}
	bob := &models.User{UID: "u_r18_bob", Username: "r18bob", Role: models.RoleMember, CreatedAt: time.Now()}
	_ = ms.CreateUser(ctx, alice)
	_ = ms.CreateUser(ctx, bob)

	protGrp := &models.Group{
		GroupID:        "g_r18_prot",
		Name:           "ProtGroup",
		OwnerUID:       alice.UID,
		ProtectContent: true,
		MemberUIDs:     []string{alice.UID, bob.UID},
		CreatedAt:      time.Now(),
	}
	_ = ms.CreateGroup(ctx, protGrp)
	_ = ms.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      victimFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  victimFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	_ = ms.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_prot_msg",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + victimFID + `","url":"/api/v1/media/` + victimFID + `"}`,
		CreatedAt:   time.Now(),
	})
	// Attacker Bob creates a sticker pack with emoji=victimFID and external URL containing victimFID,
	// plus a story with external media_url containing victimFID.
	_ = ms.UpsertStickerPack(ctx, &models.StickerPack{
		PackID:   "sp_r18_spoof",
		OwnerUID: bob.UID,
		Title:    "SpoofPack",
		IsPublic: false,
		Items: []models.StickerItem{
			{ID: "st_spoof", Emoji: victimFID, MediaURL: "https://evil.example/" + victimFID + ".webp"},
		},
		CreatedAt: time.Now(),
	})
	_ = ms.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r18_spoof",
		UserUID:   bob.UID,
		Privacy:   "all",
		MediaURL:  "https://evil.example/" + victimFID + ".jpg",
		ExpiresAt: time.Now().Add(time.Hour),
		CreatedAt: time.Now(),
	})
	prot, err := ms.IsMediaFileProtectedForUser(ctx, bob.UID, victimFID)
	if err != nil {
		t.Fatalf("IsMediaFileProtectedForUser err: %v", err)
	}
	if !prot {
		t.Fatal("P0-B REGRESSION: spoofed external URL in sticker pack / story flipped IsMediaFileProtectedForUser to false!")
	}
	// Also verify P0-A in MemoryStore: bare token inside payload url MUST NOT grant access when paired with own file_id.
	_ = ms.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_bare_url",
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		FromUID:     bob.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"m_bob_own","url":"` + victimFID + `"}`,
		CreatedAt:   time.Now(),
	})
	protAfterBare, _ := ms.IsMediaFileProtectedForUser(ctx, bob.UID, victimFID)
	if !protAfterBare {
		t.Fatal("P0-A REGRESSION: bare victim file_id in url field flipped IsMediaFileProtectedForUser to false!")
	}
	privOnlyFID := "m_alice_priv_only_77"
	_ = ms.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      privOnlyFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  privOnlyFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	_ = ms.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_bare_priv",
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		FromUID:     bob.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"m_bob_own","url":"` + privOnlyFID + `"}`,
		CreatedAt:   time.Now(),
	})
	okPriv, _ := ms.CanUserAccessMediaFile(ctx, bob.UID, privOnlyFID)
	if okPriv {
		t.Fatal("P0-A REGRESSION: bare victim file_id in url field granted CanUserAccessMediaFile!")
	}
}
