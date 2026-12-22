package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func newRound24APITestEnv(t *testing.T) (*Server, *store.MemoryStore, *wshub.Hub, http.Handler) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.Config{
		Port:          "8080",
		PublicWSURL:   "ws://127.0.0.1:5200",
		PublicAPIURL:  "http://127.0.0.1:8080",
		JWTSecret:     "round24-test-secret",
		AdminUsername: "admin",
		AdminPassword: "AdminPassword123",
		MediaDir:      tmpDir,
		MaxUploadMB:   10,
	}
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	srv := NewServer(cfg, st, hub)
	return srv, st, hub, srv.Handler()
}

func seedRound24UserAndToken(t *testing.T, srv *Server, st *store.MemoryStore, uid, username, role string) string {
	t.Helper()
	ctx := context.Background()
	u := &models.User{
		UID:       uid,
		Username:  username,
		Nickname:  username,
		Role:      role,
		Status:    "active",
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser %s: %v", uid, err)
	}
	sid := "sess_" + uid
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    sid,
		UID:          uid,
		DeviceName:   "TestDevice",
		Platform:     "web",
		CreatedAt:    time.Now().UTC(),
		LastActiveAt: time.Now().UTC(),
	})
	tok, err := srv.signJWTWithSession(u, sid)
	if err != nil {
		t.Fatalf("signJWTWithSession %s: %v", uid, err)
	}
	return tok
}

func writeTestJPEG(t *testing.T, path string, w, h int, col color.RGBA) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestRound24_SRV02_SanitizeGroupForViewerAcrossAllEndpoints(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)

	tokOwner := seedRound24UserAndToken(t, srv, st, "u_owner", "r24owner", "user")
	tokMember := seedRound24UserAndToken(t, srv, st, "u_member", "r24member", "user")
	tokOutsider := seedRound24UserAndToken(t, srv, st, "u_out", "r24outsider", "user")

	grp := &models.Group{
		GroupID:            "g_san",
		Name:               "Hidden Members Group",
		PublicUsername:     "hidden_san_group",
		InviteSlug:         "secret_inv_slug",
		OwnerUID:           "u_owner",
		MemberUIDs:         []string{"u_owner", "u_member"},
		BannedUIDs:         []string{"u_banned_secret"},
		MemberCount:        2,
		ParticipantsHidden: true,
		CreatedAt:          time.Now().UTC(),
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_san_1",
		ChannelID:   "g_san",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_owner",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"hello"}`,
		CreatedAt:   time.Now().UTC(),
	})

	// 1. handleResolveGroupUsername must sanitize member_uids/invite_slug/banned_uids for outsider
	rec := doReq(t, h, http.MethodGet, "/api/v1/groups/resolve/hidden_san_group", tokOutsider, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resResolve struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resResolve)
	if len(resResolve.Group.MemberUIDs) != 0 || resResolve.Group.InviteSlug != "" || len(resResolve.Group.BannedUIDs) != 0 {
		t.Fatalf("SRV-02 regression: resolve leaked sensitive group fields: %+v", resResolve.Group)
	}

	// 2. handleListDialogs must sanitize nested Group for non-manager member
	rec = doReq(t, h, http.MethodGet, "/api/v1/dialogs", tokMember, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("dialogs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resDialogs struct {
		Dialogs []struct {
			ChannelID string        `json:"channel_id"`
			Group     *models.Group `json:"group"`
		} `json:"dialogs"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resDialogs)
	foundDlg := false
	for _, d := range resDialogs.Dialogs {
		if d.ChannelID == "g_san" && d.Group != nil {
			foundDlg = true
			if len(d.Group.MemberUIDs) != 0 || d.Group.InviteSlug != "" || len(d.Group.BannedUIDs) != 0 {
				t.Fatalf("SRV-02 regression: /dialogs leaked sensitive group fields: %+v", d.Group)
			}
		}
	}
	if !foundDlg {
		t.Fatalf("expected g_san in dialogs response: %s", rec.Body.String())
	}

	// 3. handleListCommonChats must sanitize sensitive fields
	rec = doReq(t, h, http.MethodGet, "/api/v1/users/u_owner/common-chats", tokMember, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("common-chats status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resCommon struct {
		Groups []models.Group `json:"groups"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resCommon)
	if len(resCommon.Groups) != 1 || len(resCommon.Groups[0].MemberUIDs) != 0 || resCommon.Groups[0].InviteSlug != "" || len(resCommon.Groups[0].BannedUIDs) != 0 {
		t.Fatalf("SRV-02 regression: common-chats leaked sensitive fields: %+v", resCommon.Groups)
	}

	// 4. handleUpdateGroupSettings returns sanitized group (admin with change_info but without invite_users/ban_users must not see InviteSlug/BannedUIDs)
	_ = st.SetGroupAdmin(ctx, "g_san", "u_member", "u_owner", "admin", map[string]bool{"change_info": true}, "")
	rec = doReq(t, h, http.MethodPatch, "/api/v1/groups/g_san/settings", tokMember, map[string]any{"description": "updated description"})
	if rec.Code != http.StatusOK {
		t.Fatalf("update group settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resPatch struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resPatch)
	if resPatch.Group.InviteSlug != "" || len(resPatch.Group.BannedUIDs) != 0 {
		t.Fatalf("SRV-02 regression: PATCH settings leaked invite_slug/banned_uids to limited admin: %+v", resPatch.Group)
	}
	_ = tokOwner
}

func TestRound24_SRV03_StrippedThumbQuality20AndCleanMarkerWalker(t *testing.T) {
	// 1. Solid warm orange image (R=235, G=110, B=30) must reconstruct cleanly using a Quality=20 header!
	src := image.NewRGBA(image.Rect(0, 0, 120, 90))
	for y := 0; y < 90; y++ {
		for x := 0; x < 120; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 235, G: 110, B: 30, A: 255})
		}
	}
	stripped := BuildTelegramStrippedThumb(src)
	if len(stripped) < 10 || stripped[0] != 0x01 {
		t.Fatalf("SRV-03 invalid stripped thumb: len=%d", len(stripped))
	}
	h, w := int(stripped[1]), int(stripped[2])
	if w != 40 || h != 30 {
		t.Fatalf("unexpected stripped dims: %dx%d want 40x30", w, h)
	}

	// Build a standalone Telegram Quality=20 JPEG header of matching dims (40x30) and verify its DQT matches Telegram's 0x28, 0x1C, 0x1E, 0x23
	refImg := image.NewRGBA(image.Rect(0, 0, w, h))
	var refBuf bytes.Buffer
	if err := jpeg.Encode(&refBuf, refImg, &jpeg.Options{Quality: 20}); err != nil {
		t.Fatalf("encode ref q20: %v", err)
	}
	refBytes := refBuf.Bytes()
	if !bytes.Contains(refBytes, []byte{0x28, 0x1C, 0x1E, 0x23}) {
		t.Fatalf("expected Quality=20 Annex-K DQT table signature {0x28,0x1C,0x1E,0x23}")
	}
	sosIdx := bytes.Index(refBytes, []byte{0xFF, 0xDA})
	if sosIdx < 0 {
		t.Fatalf("SOS marker not found in ref JPEG")
	}
	sosLen := int(refBytes[sosIdx+2])<<8 | int(refBytes[sosIdx+3])
	headerPrefix := refBytes[:sosIdx+2+sosLen]

	// Reconstruct full JPEG exactly like Telegram Android/iOS/Desktop clients do
	var reconstructed bytes.Buffer
	reconstructed.Write(headerPrefix)
	reconstructed.Write(stripped[3:])
	reconstructed.Write([]byte{0xFF, 0xD9})

	decoded, err := jpeg.Decode(bytes.NewReader(reconstructed.Bytes()))
	if err != nil {
		t.Fatalf("SRV-03 regression: stripped thumb failed decode with Quality=20 header: %v", err)
	}
	r16, g16, b16, _ := decoded.At(w/2, h/2).RGBA()
	r8, g8, b8 := int(r16>>8), int(g16>>8), int(b16>>8)
	if r8 < 180 || g8 < 60 || g8 > 160 || b8 > 90 {
		t.Fatalf("SRV-03 regression: decoded stripped color corrupted (got RGB=%d,%d,%d want warm orange ~235,110,30)", r8, g8, b8)
	}

	// 2. Verify stripJPEGToTelegramBytes walks JPEG 2-byte lengths cleanly and ignores fake 0xFF 0xDA inside COM segment!
	var fakeWithCOM bytes.Buffer
	fakeWithCOM.Write([]byte{0xFF, 0xD8})                                     // SOI
	fakeWithCOM.Write([]byte{0xFF, 0xFE, 0x00, 0x06, 0xFF, 0xDA, 0x00, 0x01}) // COM segment (len=6) containing fake 0xFF 0xDA!
	fakeWithCOM.Write([]byte{0xFF, 0xDA, 0x00, 0x04, 0x11, 0x22})             // real SOS (len=4)
	fakeWithCOM.Write([]byte{0xAA, 0xBB, 0xCC, 0xDD})                         // real scan payload
	fakeWithCOM.Write([]byte{0xFF, 0xD9})                                     // EOI
	gotStripped := stripJPEGToTelegramBytes(fakeWithCOM.Bytes(), 16, 12)
	wantScan := []byte{0x01, 12, 16, 0xAA, 0xBB, 0xCC, 0xDD}
	if !bytes.Equal(gotStripped, wantScan) {
		t.Fatalf("SRV-03 marker walker failed on embedded 0xFF 0xDA in COM: got=%x want=%x", gotStripped, wantScan)
	}
}

func TestRound24_SRV04_HTTPVariantXParityAndPyramidSkip(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	tok := seedRound24UserAndToken(t, srv, st, "u_img", "r24img", "user")

	// 1. Small image (800x600 <= 1280): generateImagePyramid MUST skip writing _x.jpg
	smallPath := filepath.Join(srv.cfg.MediaDir, "blobs", "small_src.jpg")
	writeTestJPEG(t, smallPath, 800, 600, color.RGBA{R: 50, G: 180, B: 90, A: 255})
	tk, pk, uri, w, hh, ok := generateImagePyramid(smallPath, srv.cfg.MediaDir, "blobs/small_src")
	if !ok || w != 800 || hh != 600 || tk == "" || uri == "" {
		t.Fatalf("generateImagePyramid small failed: ok=%v %dx%d tk=%q", ok, w, hh, tk)
	}
	if pk != "" {
		t.Fatalf("SRV-04 regression: expected empty previewKey for <=1280px image, got %q", pk)
	}

	// 2. Large image (1600x1200 > 1280): generateImagePyramid MUST generate _x.jpg
	largePath := filepath.Join(srv.cfg.MediaDir, "blobs", "large_src.jpg")
	writeTestJPEG(t, largePath, 1600, 1200, color.RGBA{R: 40, G: 100, B: 220, A: 255})
	_, pkLarge, _, wl, hl, okL := generateImagePyramid(largePath, srv.cfg.MediaDir, "blobs/large_src")
	if !okL || wl != 1600 || hl != 1200 || pkLarge == "" {
		t.Fatalf("SRV-04 regression: expected previewKey for >1280px image, got ok=%v %dx%d pk=%q", okL, wl, hl, pkLarge)
	}

	// 3. HTTP /x endpoint MUST serve original bytes for <=1280px even if legacy PreviewKey is populated,
	// and MUST serve PreviewKey for >1280px!
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "orig_small.jpg"), []byte("SMALL-ORIG-BYTES"), 0o644)
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "legacy_x_small.jpg"), []byte("LEGACY-X-SHOULD-NOT-SERVE"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_small_x", UploaderUID: "u_img", MimeType: "image/jpeg",
		StorageKey: "orig_small.jpg", PreviewKey: "legacy_x_small.jpg",
		Width: 800, Height: 600, SizeBytes: 16,
	})
	rec := doReq(t, h, http.MethodGet, "/api/v1/media/mf_small_x/x", tok, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "SMALL-ORIG-BYTES" {
		t.Fatalf("SRV-04 regression: /x for 800x600 returned status=%d body=%q", rec.Code, rec.Body.String())
	}

	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "orig_large.jpg"), []byte("LARGE-ORIG"), 0o644)
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "prev_large_x.jpg"), []byte("LARGE-PREVIEW-X"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_large_x", UploaderUID: "u_img", MimeType: "image/jpeg",
		StorageKey: "orig_large.jpg", PreviewKey: "prev_large_x.jpg",
		Width: 1600, Height: 1200, SizeBytes: 10,
	})
	rec = doReq(t, h, http.MethodGet, "/api/v1/media/mf_large_x/x", tok, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "LARGE-PREVIEW-X" {
		t.Fatalf("SRV-04 regression: /x for 1600x1200 returned status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestRound24_SRV05_StoryDeepLinkRedirect(t *testing.T) {
	srv, st, _, h := newRound24APITestEnv(t)
	_ = seedRound24UserAndToken(t, srv, st, "u_storylink", "storyhero", "user")

	rec := doReq(t, h, http.MethodGet, "/u/storyhero/s/42", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("SRV-05 story deep-link status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "storyhero") {
		t.Fatalf("SRV-05 story deep-link page missing username: %s", rec.Body.String())
	}
}

func TestRound24_SRV07_AutoDeleteGroupTTLProtectContentAndThemeACL(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	tokOwner := seedRound24UserAndToken(t, srv, st, "u_t_owner", "ttlowner", "user")
	tokMember := seedRound24UserAndToken(t, srv, st, "u_t_mem", "ttlmem", "user")
	tokOutsider := seedRound24UserAndToken(t, srv, st, "u_t_out", "ttlout", "user")

	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:    "g_ttl_api",
		Name:       "TTL API Group",
		OwnerUID:   "u_t_owner",
		MemberUIDs: []string{"u_t_owner", "u_t_mem"},
	})

	// Non-admin member cannot change group TTL or theme
	rec := doReq(t, h, http.MethodPut, "/api/v1/channels/theme", tokMember, map[string]any{
		"channel_id":      "g_ttl_api",
		"channel_type":    models.ChannelTypeGroup,
		"history_ttl_sec": 86400,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-07 expected 403 for non-admin group theme/TTL, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Owner can set group TTL AND protect_content via /api/v1/channels/auto-delete -> updates groups.history_ttl_sec & groups.protect_content & emits service msg
	prot := true
	rec = doReq(t, h, http.MethodPost, "/api/v1/channels/auto-delete", tokOwner, map[string]any{
		"channel_id":          "g_ttl_api",
		"channel_type":        models.ChannelTypeGroup,
		"auto_delete_ttl_sec": 86400,
		"protect_content":     prot,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("SRV-07 auto-delete group failed: %d %s", rec.Code, rec.Body.String())
	}
	grp, _ := st.GetGroup(ctx, "g_ttl_api")
	if grp.HistoryTTLSec != 86400 || !grp.ProtectContent {
		t.Fatalf("SRV-07 regression: group HistoryTTLSec=%d ProtectContent=%v want 86400/true", grp.HistoryTTLSec, grp.ProtectContent)
	}
	// Resolve effective auto-delete TTL for a non-owner member MUST pick up grp.HistoryTTLSec
	if eff := srv.resolveEffectiveAutoDeleteTTL(ctx, "u_t_mem", "g_ttl_api", models.ChannelTypeGroup, 0); eff != 86400 {
		t.Fatalf("SRV-07 regression: resolveEffectiveAutoDeleteTTL=%d want 86400", eff)
	}
	// Verify set_chat_ttl service message was emitted
	msgs, _ := st.ListChannelMessages(ctx, "g_ttl_api", models.ChannelTypeGroup, 10)
	foundSvc := false
	for _, m := range msgs {
		if m.MsgType == models.MsgTypeService && strings.Contains(m.PayloadJSON, `"service_action":"set_chat_ttl"`) {
			foundSvc = true
		}
	}
	if !foundSvc {
		t.Fatalf("SRV-07 regression: expected set_chat_ttl service message in group history")
	}

	// Blocked DM peer cannot change DM theme/TTL
	_ = st.BlockUser(ctx, "u_t_owner", "u_t_out")
	rec = doReq(t, h, http.MethodPut, "/api/v1/channels/theme", tokOutsider, map[string]any{
		"channel_id":      "u_t_owner",
		"channel_type":    models.ChannelTypePerson,
		"history_ttl_sec": 3600,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-07 expected 403 for blocked DM peer setting theme/TTL, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRound24_SRV11_RESTGroupCreateAndInviteACL(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	tokActor := seedRound24UserAndToken(t, srv, st, "u_inv_actor", "invactor", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_inv_blocked", "invblocked", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_inv_nobody", "invnobody", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_inv_contacts", "invcontacts", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_inv_ok", "invok", "user")
	_ = st.CreateUser(ctx, &models.User{UID: "u_inv_disabled", Username: "invdisabled", Role: "user", Status: "disabled"})

	_ = st.BlockUser(ctx, "u_inv_blocked", "u_inv_actor")
	_ = st.SetUserPrivacyRule(ctx, "u_inv_nobody", models.PrivacyKeyChatInvite, models.PrivacyRule{Visibility: "nobody"})
	_ = st.SetUserPrivacyRule(ctx, "u_inv_contacts", models.PrivacyKeyChatInvite, models.PrivacyRule{Visibility: "contacts"})

	// Create group trying to smuggle sys_777000, disabled, blocked, nobody, contacts (non-contact), plus valid u_inv_ok
	rec := doReq(t, h, http.MethodPost, "/api/v1/groups", tokActor, map[string]any{
		"name":        "ACL Test Group",
		"member_uids": []string{models.SystemServiceUID, "u_inv_disabled", "u_inv_blocked", "u_inv_nobody", "u_inv_contacts", "u_inv_ok"},
	})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create group status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	gid := created.Group.GroupID
	if gid == "" {
		var flat models.Group
		_ = json.Unmarshal(rec.Body.Bytes(), &flat)
		gid = flat.GroupID
	}
	grp, _ := st.GetGroup(ctx, gid)
	if len(grp.MemberUIDs) != 2 {
		t.Fatalf("SRV-11 regression: expected only creator + u_inv_ok, got members=%v", grp.MemberUIDs)
	}

	// Adding u_inv_contacts after u_inv_contacts adds actor as contact MUST succeed
	_ = st.AddFriend(ctx, "u_inv_contacts", "u_inv_actor", "")
	rec = doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/members", gid), tokActor, map[string]any{
		"member_uids": []string{"u_inv_contacts", "u_inv_nobody"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("add members status=%d body=%s", rec.Code, rec.Body.String())
	}
	grp, _ = st.GetGroup(ctx, gid)
	hasContacts, hasNobody := false, false
	for _, m := range grp.MemberUIDs {
		if m == "u_inv_contacts" {
			hasContacts = true
		}
		if m == "u_inv_nobody" {
			hasNobody = true
		}
	}
	if !hasContacts || hasNobody {
		t.Fatalf("SRV-11 regression: members=%v want u_inv_contacts=true u_inv_nobody=false", grp.MemberUIDs)
	}
}

func TestRound24_SRV14_AsyncBroadcastUserUpdatedRespectsBlocks(t *testing.T) {
	ctx := context.Background()
	srv, st, hub, _ := newRound24APITestEnv(t)
	_ = seedRound24UserAndToken(t, srv, st, "u_upd", "upduser", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_peer_ok", "peerok", "user")
	_ = seedRound24UserAndToken(t, srv, st, "u_peer_blk", "peerblk", "user")
	_ = st.AddFriend(ctx, "u_upd", "u_peer_ok", "")
	_ = st.AddFriend(ctx, "u_upd", "u_peer_blk", "")
	_ = st.BlockUser(ctx, "u_upd", "u_peer_blk")

	hub.RegisterMockOnlineForTest("u_upd", "s_upd", nil)
	hub.RegisterMockOnlineForTest("u_peer_ok", "s_ok", nil)
	hub.RegisterMockOnlineForTest("u_peer_blk", "s_blk", nil)

	var mu sync.Mutex
	received := map[string]int{}
	done := make(chan struct{}, 4)
	hub.AddEventListener(func(uids []string, evt wshub.Event) {
		if evt.Type != "user.updated" {
			return
		}
		mu.Lock()
		for _, u := range uids {
			received[u]++
		}
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
	})

	u, _ := st.GetUserByUID(ctx, "u_upd")
	srv.broadcastUserUpdated(ctx, u)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("SRV-14 timed out waiting for async broadcastUserUpdated")
	}
	mu.Lock()
	defer mu.Unlock()
	if received["u_upd"] == 0 || received["u_peer_ok"] == 0 {
		t.Fatalf("expected actor u_upd and online friend u_peer_ok to receive user.updated, got %+v", received)
	}
	if received["u_peer_blk"] != 0 {
		t.Fatalf("SRV-14 regression: blocked peer received user.updated")
	}
}

func TestRound24_SRV16_DedupOSSSafeEviction(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newRound24APITestEnv(t)
	mockOSS := newMockOSSV4Server(t, "test-bucket", "cn-hongkong", "ak-test", "sk-test")
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	oldTime := time.Now().UTC().Add(-48 * time.Hour)

	// Two deduped rows pointing to same StorageKey, BOTH OSSSynced -> local file MUST be evicted!
	p1 := filepath.Join(srv.cfg.MediaDir, "dedup_all_synced.bin")
	_ = os.WriteFile(p1, []byte("DEDUP-SYNCED"), 0o644)
	mockOSS.objects["media/dedup_all_synced.bin"] = []byte("DEDUP-SYNCED")
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_dedup_1", UploaderUID: "u1", StorageKey: "dedup_all_synced.bin",
		OSSSynced: true, CreatedAt: oldTime,
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_dedup_2", UploaderUID: "u2", StorageKey: "dedup_all_synced.bin",
		OSSSynced: true, CreatedAt: oldTime,
	})

	// Two deduped rows where ONE is still unsynced -> local file MUST NOT be removed!
	p2 := filepath.Join(srv.cfg.MediaDir, "dedup_one_unsynced.bin")
	_ = os.WriteFile(p2, []byte("DEDUP-UNSYNCED"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_dedup_3", UploaderUID: "u1", StorageKey: "dedup_one_unsynced.bin",
		OSSSynced: true, CreatedAt: oldTime,
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_dedup_4", UploaderUID: "u2", StorageKey: "dedup_one_unsynced.bin",
		OSSSynced: false, CreatedAt: oldTime,
	})

	evicted, _ := srv.EvictOldLocalMediaCache(ctx, time.Hour, 0)
	if evicted < 1 {
		t.Fatalf("SRV-16 expected >=1 evicted file, got %d", evicted)
	}
	if _, err := os.Stat(p1); !os.IsNotExist(err) {
		t.Fatalf("SRV-16 regression: fully OSS-synced deduped file was NOT evicted from SSD")
	}
	if _, err := os.Stat(p2); err != nil {
		t.Fatalf("SRV-16 regression: deduped file with unsynced sibling was erroneously deleted: %v", err)
	}
}

func TestRound24_SRV20_PinsClearDMACLAndMessagesByDateVisibility(t *testing.T) {
	ctx := context.Background()
	srv, st, hub, h := newRound24APITestEnv(t)
	tokA := seedRound24UserAndToken(t, srv, st, "u_p20_a", "p20a", "user")
	tokB := seedRound24UserAndToken(t, srv, st, "u_p20_b", "p20b", "user")

	chKey := canonicalPersonChannel("u_p20_a", "u_p20_b")
	now := time.Now().UTC()
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_p20_1", ChannelID: chKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_p20_a", MsgType: models.MsgTypeText, PayloadJSON: `{"text":"pinned"}`, CreatedAt: now,
	})
	_ = st.AddChannelPin(ctx, &models.PinnedMessage{
		ChannelID: chKey, ChannelType: models.ChannelTypePerson, MessageID: "m_p20_1", PinnedBy: "u_p20_a", PinnedAt: now,
	})

	// Blocked peer MUST be denied DELETE /api/v1/channels/pins
	_ = st.BlockUser(ctx, "u_p20_a", "u_p20_b")
	rec := doReq(t, h, http.MethodDelete, "/api/v1/channels/pins?channel_id=u_p20_a&channel_type=1", tokB, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-20 expected 403 for blocked DM peer clearing pins, got %d body=%s", rec.Code, rec.Body.String())
	}
	_ = st.UnblockUser(ctx, "u_p20_a", "u_p20_b")

	// Unblocked peer clears pins and hub receives pin.updated event
	var gotPinEvt bool
	var mu sync.Mutex
	hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "pin.updated" {
			mu.Lock()
			gotPinEvt = true
			mu.Unlock()
		}
	})
	rec = doReq(t, h, http.MethodDelete, "/api/v1/channels/pins?channel_id=u_p20_b&channel_type=1", tokA, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear pins failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	okPin := gotPinEvt
	mu.Unlock()
	if !okPin {
		t.Fatalf("SRV-20 regression: expected pin.updated WS event on DELETE /api/v1/channels/pins")
	}

	// GET /api/v1/messages/by-date skips hidden/recalled messages
	_ = st.HideMessageForUser(ctx, "u_p20_a", chKey, "m_p20_1")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_p20_2", ChannelID: chKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_p20_b", MsgType: models.MsgTypeText, PayloadJSON: `{"text":"visible2"}`, CreatedAt: now.Add(2 * time.Second),
	})
	rec = doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/messages/by-date?channel_id=u_p20_b&channel_type=1&after_ts=%d", now.Add(-1*time.Second).Unix()), tokA, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "m_p20_2") {
		t.Fatalf("SRV-20 by-date expected m_p20_2, got status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRound24_W2403_W2404_W2405_W2406_W2417_AdminAndParityServerHalves(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	tokAdmin := seedRound24UserAndToken(t, srv, st, "u_r24_admin", "r24admin", "super_admin")
	tokUser := seedRound24UserAndToken(t, srv, st, "u_r24_user", "r24user", "user")

	// [W24-03] Telemetry issue <-> Inspector finding bidirectional status sync + client_telemetry probe
	hasTelemetryProbe := false
	for _, k := range inspectorAllProbeKeys {
		if k == "client_telemetry" {
			hasTelemetryProbe = true
		}
	}
	if !hasTelemetryProbe {
		t.Fatalf("W24-03 regression: client_telemetry missing from inspectorAllProbeKeys")
	}
	fp := "fp_r24_crash_001"
	issue, _, err := st.UpsertTelemetryIssue(ctx, &models.TelemetryIssue{
		Fingerprint: fp, Platform: "web", Category: "js_error", Message: "Test crash", Severity: "P1", Status: "open",
	})
	if err != nil {
		t.Fatalf("UpsertTelemetryIssue: %v", err)
	}
	finding, _, err := st.UpsertInspectorFinding(ctx, &models.InspectorFinding{
		Fingerprint: "telemetry:" + fp, ProbeKey: "client_telemetry", Severity: "P1", Title: "Test crash", Status: "open",
	})
	if err != nil {
		t.Fatalf("UpsertInspectorFinding: %v", err)
	}
	// Resolving telemetry issue MUST cascade to inspector_findings
	rec := doReq(t, h, http.MethodPatch, fmt.Sprintf("/api/v1/admin/health/issues/%d", issue.ID), tokAdmin, map[string]any{"status": "resolved"})
	if rec.Code != http.StatusOK {
		t.Fatalf("W24-03 patch telemetry issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	if fAfter, _ := st.GetInspectorFinding(ctx, finding.ID); fAfter == nil || fAfter.Status != "resolved" {
		t.Fatalf("W24-03 regression: inspector finding did not cascade to resolved: %+v", fAfter)
	}
	// Updating finding via POST /api/v1/admin/inspector/findings/{id}/status MUST cascade back to telemetry_issues
	rec = doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/admin/inspector/findings/%d/status", finding.ID), tokAdmin, map[string]any{"status": "ignored"})
	if rec.Code != http.StatusOK {
		t.Fatalf("W24-03 post finding status=%d body=%s", rec.Code, rec.Body.String())
	}
	issues, _ := st.ListTelemetryIssues(ctx, "ignored", "", "", 20)
	foundIgnored := false
	for _, it := range issues {
		if it.Fingerprint == fp && it.Status == "ignored" {
			foundIgnored = true
		}
	}
	if !foundIgnored {
		t.Fatalf("W24-03 regression: telemetry issue did not cascade to ignored")
	}

	// [W24-04] OSS-synced sticker with evicted local file MUST NOT be flagged missing by inspector
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_stk_oss", UploaderUID: "u_r24_admin", MimeType: "image/webp",
		StorageKey: "evicted_sticker.webp", OSSSynced: true, LocalEvicted: true,
	})
	_ = st.UpsertStickerPack(ctx, &models.StickerPack{
		PackID: "pk_oss", ShortName: "pk_oss", Title: "OSS Pack", OwnerUID: "u_r24_admin", IsPublic: true,
		Items: []models.StickerItem{{ID: "stk_oss_1", Emoji: "😀", Format: "webp", MediaURL: "/api/v1/media/mf_stk_oss"}},
	})
	stkFindings, _ := srv.probeStickersIntegrity(ctx)
	if len(stkFindings) != 0 {
		t.Fatalf("W24-04 regression: OSS-synced sticker falsely flagged missing: %+v", stkFindings)
	}

	// [W24-04] repair_media_derivatives downloads OSS-evicted source to temp, generates derivatives, uploads to OSS, cleans temp
	var imgBuf bytes.Buffer
	tmpImg := image.NewRGBA(image.Rect(0, 0, 1400, 900))
	_ = jpeg.Encode(&imgBuf, tmpImg, &jpeg.Options{Quality: 85})
	origJPEGBytes := imgBuf.Bytes()
	mockOSS := newMockOSSV4Server(t, "test-bucket", "cn-hongkong", "ak-test", "sk-test")
	mockOSS.mu.Lock()
	mockOSS.objects["media/blobs/oss_repair_src.jpg"] = origJPEGBytes
	mockOSS.objectCT["media/blobs/oss_repair_src.jpg"] = "image/jpeg"
	mockOSS.mu.Unlock()
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_oss_repair", UploaderUID: "u_r24_user", MimeType: "image/jpeg",
		StorageKey: "blobs/oss_repair_src.jpg", OSSSynced: true, LocalEvicted: true,
		Width: 1400, Height: 900, SizeBytes: int64(len(origJPEGBytes)),
	})
	_, repRes, err := srv.executeRepairAction(ctx, "repair_media_derivatives", false)
	if err != nil {
		t.Fatalf("W24-04 regression: executeRepairAction failed: %v", err)
	}
	if upd, _ := repRes["updated"].(int); upd < 1 {
		t.Fatalf("W24-04 regression: expected >=1 updated media via OSS temp download, got %+v", repRes)
	}
	mfAfter, _ := st.GetMediaFile(ctx, "mf_oss_repair")
	if mfAfter == nil || mfAfter.ThumbKey == "" || mfAfter.PreviewKey == "" || mfAfter.ThumbDataURI == "" {
		t.Fatalf("W24-04 regression: derivatives not persisted after OSS repair: %+v", mfAfter)
	}
	mockOSS.mu.Lock()
	_, hasThumbOnOSS := mockOSS.objects["media/"+mfAfter.ThumbKey]
	_, hasPreviewOnOSS := mockOSS.objects["media/"+mfAfter.PreviewKey]
	mockOSS.mu.Unlock()
	if !hasThumbOnOSS || !hasPreviewOnOSS {
		t.Fatalf("W24-04 regression: derivatives not uploaded to OSS (thumb=%v preview=%v)", hasThumbOnOSS, hasPreviewOnOSS)
	}

	// [W24-05] Username check returns explicit USERNAME_INVALID vs USERNAME_OCCUPIED
	rec = doReq(t, h, http.MethodGet, "/api/v1/account/username/check?username=ab", tokUser, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "USERNAME_INVALID") {
		t.Fatalf("W24-05 expected USERNAME_INVALID for short username, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/account/username/check?username=r24admin", tokUser, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "USERNAME_OCCUPIED") {
		t.Fatalf("W24-05 expected USERNAME_OCCUPIED for taken username, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/groups/check-username?username=123bad", tokUser, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "USERNAME_INVALID") {
		t.Fatalf("W24-05 expected USERNAME_INVALID for group username, got %d %s", rec.Code, rec.Body.String())
	}

	// [W24-06] Story entities_json validates URL schemes
	rec = doReq(t, h, http.MethodPost, "/api/v1/stories", tokUser, map[string]any{
		"media_type":    "photo",
		"media_url":     "/api/v1/media/mf_oss_repair",
		"caption":       "xss test",
		"entities_json": `[{"type":"text_url","offset":0,"length":3,"url":"javascript:alert(1)"}]`,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("W24-06 regression: javascript: story entity was NOT rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodPost, "/api/v1/stories", tokUser, map[string]any{
		"media_type":    "photo",
		"media_url":     "/api/v1/media/mf_oss_repair",
		"caption":       "safe link",
		"entities_json": `[{"type":"text_url","offset":0,"length":4,"url":"https://example.com/ok"}]`,
	})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("W24-06 regression: valid https:// story entity rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// [W24-17] Watchdog recent_alerts persists read: bool across mark-read + refresh
	_, _ = st.CreateWatchdogRun(ctx, &models.WatchdogRun{
		ProbeType: "protocol_5m", Status: "fail", Summary: "Alert R24", CreatedAt: time.Now().UTC().Add(-2 * time.Second),
	})
	rec = doReq(t, h, http.MethodGet, "/api/v1/admin/health/overview", tokAdmin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ovBefore struct {
		RecentAlerts []struct {
			ID   int64 `json:"id"`
			Read bool  `json:"read"`
		} `json:"recent_alerts"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ovBefore)
	if len(ovBefore.RecentAlerts) == 0 || ovBefore.RecentAlerts[0].Read {
		t.Fatalf("W24-17 expected unread alert before mark-read: %+v", ovBefore.RecentAlerts)
	}
	rec = doReq(t, h, http.MethodPost, "/api/v1/admin/health/mark-read", tokAdmin, map[string]any{"all": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-read status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/admin/health/overview", tokAdmin, nil)
	var ovAfter struct {
		RecentAlerts []struct {
			ID   int64 `json:"id"`
			Read bool  `json:"read"`
		} `json:"recent_alerts"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ovAfter)
	if len(ovAfter.RecentAlerts) == 0 || !ovAfter.RecentAlerts[0].Read {
		t.Fatalf("W24-17 regression: alert read state did not persist after mark-read: %+v", ovAfter.RecentAlerts)
	}
}
