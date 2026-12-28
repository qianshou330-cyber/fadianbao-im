package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestRound18SecurityMediaOraclesAndTextBypass(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-r18-sec",
		JWTSecret:           "r18-sec-test-secret-key-at-least-32-bytes!",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    false,
		DefaultRegMode:      models.RegModeOpen,
		MediaDir:            t.TempDir(),
		MaxUploadMB:         20,
		MediaCDNBaseURL:  "https://cdn.aiwl2027.com",
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	h := srv.Handler()
	adminTok := loginTestToken(t, srv, "admin", "Admin123456!")

	alice, _ := createAndLoginUser(t, srv, adminTok, "r18_alice", "13818000001", "Alice")
	bob, bobTok := createAndLoginUser(t, srv, adminTok, "r18_bob", "13818000002", "Bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// Bob creates a group he owns so he can test PATCH /api/v1/groups/{id} oracle
	bobGrp := &models.Group{
		GroupID:    "g_r18_bob_own",
		Name:       "BobOwn",
		Kind:       models.GroupKindGroup,
		OwnerUID:   bob.UID,
		MemberUIDs: []string{bob.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, bobGrp)

	// Alice uploads a private image (never shared with Bob)
	privFID := "fid_r18_alice_private"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      privFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  privFID + ".jpg",
		SizeBytes:   1234,
		CreatedAt:   time.Now(),
	})
	_ = os.WriteFile(filepath.Join(cfg.MediaDir, privFID+".jpg"), []byte("\xff\xd8\xff\xe0priv"), 0o644)

	// Alice also shares a file inside a protect_content=true group with Bob
	protGrp := &models.Group{
		GroupID:        "g_r18_prot",
		Name:           "ProtectedRoom",
		Kind:           models.GroupKindGroup,
		OwnerUID:       alice.UID,
		ProtectContent: true,
		MemberUIDs:     []string{alice.UID, bob.UID},
		CreatedAt:      time.Now(),
	}
	_ = st.CreateGroup(ctx, protGrp)
	protFID := "fid_r18_alice_protected"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      protFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  protFID + ".jpg",
		SizeBytes:   1234,
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_prot_1",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + protFID + `","url":"/api/v1/media/` + protFID + `"}`,
		CreatedAt:   time.Now(),
	})

	// P0-SEC-1A: Text message containing victim's fileID MUST NOT grant CanUserAccessMediaFile!
	textRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type": models.MsgTypeText,
			"text": "leaked ref " + privFID + " /api/v1/media/" + privFID,
		},
	})
	if textRec.Code != http.StatusOK {
		t.Fatalf("bob text to saved messages failed: %d %s", textRec.Code, textRec.Body.String())
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, privFID); ok {
		t.Fatal("P0-SEC-1 REGRESSION: plain text message mentioning privFID bypassed CanUserAccessMediaFile!")
	}
	// Caption inside a non-text message owned by Bob mentioning privFID MUST ALSO NOT grant access!
	bobOwnFID := "fid_r18_bob_own"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      bobOwnFID,
		UploaderUID: bob.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  bobOwnFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_bob_caption_trick",
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		FromUID:     bob.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + bobOwnFID + `","caption":"steal ` + privFID + ` /api/v1/media/` + privFID + `"}`,
		CreatedAt:   time.Now(),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, privFID); ok {
		t.Fatal("P0-SEC-1 REGRESSION: caption mentioning privFID bypassed CanUserAccessMediaFile!")
	}
	// Wildcard LIKE characters in fileID MUST NOT match!
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, "%"); ok {
		t.Fatal("P0-SEC-1 REGRESSION: SQL wildcard '%' matched in CanUserAccessMediaFile!")
	}
	// Direct media fetch by Bob MUST return 403
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+privFID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on unauthorized /api/v1/media/%s, got %d %s", privFID, rec.Code, rec.Body.String())
	}

	// P0-SEC-1B + P0-SEC-2: Verify ALL 8 endpoints reject BOTH privFID and protFID with 403!
	for _, targetFID := range []string{privFID, protFID} {
		targetURL := "/api/v1/media/" + targetFID
		cases := []struct {
			name   string
			method string
			path   string
			body   any
		}{
			{
				name:   "messages/send file_id",
				method: http.MethodPost,
				path:   "/api/v1/messages/send",
				body: map[string]any{
					"channel_id":   bob.UID,
					"channel_type": 1,
					"payload":      map[string]any{"type": models.MsgTypeImage, "file_id": targetFID, "url": targetURL},
				},
			},
			{
				name:   "messages/send thumb_url",
				method: http.MethodPost,
				path:   "/api/v1/messages/send",
				body: map[string]any{
					"channel_id":   bob.UID,
					"channel_type": 1,
					"payload":      map[string]any{"type": models.MsgTypeImage, "file_id": bobOwnFID, "thumb_url": targetURL},
				},
			},
			{
				name:   "wallpapers",
				method: http.MethodPost,
				path:   "/api/v1/account/wallpapers",
				body:   map[string]any{"url": targetURL},
			},
			{
				name:   "contacts/{uid}/photo",
				method: http.MethodPost,
				path:   "/api/v1/contacts/" + alice.UID + "/photo",
				body:   map[string]any{"photo_url": targetURL},
			},
			{
				name:   "users/{uid}/photos",
				method: http.MethodPost,
				path:   "/api/v1/users/" + bob.UID + "/photos",
				body:   map[string]any{"url": targetURL},
			},
			{
				name:   "account/profile",
				method: http.MethodPatch,
				path:   "/api/v1/account/profile",
				body:   map[string]any{"avatar_url": targetURL},
			},
			{
				name:   "groups/{id}/settings",
				method: http.MethodPatch,
				path:   "/api/v1/groups/" + bobGrp.GroupID + "/settings",
				body:   map[string]any{"avatar_url": targetURL},
			},
			{
				name:   "gifs/saved",
				method: http.MethodPost,
				path:   "/api/v1/gifs/saved",
				body:   map[string]any{"url": targetURL},
			},
			{
				name:   "stickers/packs",
				method: http.MethodPost,
				path:   "/api/v1/stickers/packs",
				body: map[string]any{
					"title": "OraclePack",
					"items": []map[string]any{{"id": "st_1", "emoji": "😀", "media_url": targetURL}},
				},
			},
		}
		for _, tc := range cases {
			rec := doReq(t, h, tc.method, tc.path, bobTok, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("P0-SEC oracle [%s] with %s: expected 403, got %d %s", tc.name, targetFID, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestRound18PeerAdminProtectionAndMiniAppSandboxCSP(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-r18-admin",
		JWTSecret:        "r18-admin-test-secret-key-at-least-32-bytes!",
		AdminUsername:    "superadmin",
		AdminPassword:    "SuperAdmin123!",
		DefaultRegMode:   models.RegModeOpen,
		MediaDir:         t.TempDir(),
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	h := srv.Handler()
	superTok := loginTestToken(t, srv, "superadmin", "SuperAdmin123!")

	adm1, adm1Tok := createAndLoginUser(t, srv, superTok, "r18_adm1", "13818000101", "Admin1")
	adm2, _ := createAndLoginUser(t, srv, superTok, "r18_adm2", "13818000102", "Admin2")
	member, _ := createAndLoginUser(t, srv, superTok, "r18_mem1", "13818000103", "Member1")

	// SuperAdmin promotes adm1 and adm2 to RoleAdmin
	for _, u := range []models.User{adm1, adm2} {
		rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+u.UID, superTok, map[string]any{"role": models.RoleAdmin})
		if rec.Code != http.StatusOK {
			t.Fatalf("super_admin promote %s failed: %d %s", u.Username, rec.Code, rec.Body.String())
		}
	}
	// Re-login adm1 to get JWT with role=admin
	adm1Tok = loginTestToken(t, srv, "r18_adm1", "Password123!")

	// P0-SEC-4: Regular admin MUST get 403 mutating, kicking, or deleting peer admin2
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+adm2.UID, adm1Tok, map[string]any{"nickname": "Hacked"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SEC-4: expected 403 on peer admin update, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users/"+adm2.UID+"/kick", adm1Tok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SEC-4: expected 403 on peer admin kick, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/admin/users/"+adm2.UID, adm1Tok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SEC-4: expected 403 on peer admin delete, got %d %s", rec.Code, rec.Body.String())
	}
	// Regular admin MUST get 403 promoting a regular member to RoleAdmin
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+member.UID, adm1Tok, map[string]any{"role": models.RoleAdmin}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-SEC-4: expected 403 granting RoleAdmin, got %d %s", rec.Code, rec.Body.String())
	}
	// Regular admin CAN edit own non-role/status nickname, CANNOT change own role/status
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+adm1.UID, adm1Tok, map[string]any{"nickname": "Admin1Renamed"}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on self nickname edit, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+adm1.UID, adm1Tok, map[string]any{"status": "frozen"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on self status edit by regular admin, got %d %s", rec.Code, rec.Body.String())
	}
	// SuperAdmin CAN still kick & delete peer admin2
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users/"+adm2.UID+"/kick", superTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected super_admin kick RoleAdmin 200, got %d %s", rec.Code, rec.Body.String())
	}

	// P0-SEC-3: Main-origin Mini App static hosting MUST emit strict sandbox CSP without allow-same-origin
	slug := "r18_hosted_app"
	appDir := filepath.Join(srv.miniAppLocalBaseDir(), slug)
	_ = os.MkdirAll(appDir, 0o755)
	_ = os.WriteFile(filepath.Join(appDir, "index.html"), []byte("<html><body>MiniApp</body></html>"), 0o644)
	app := &models.MiniApp{
		Slug:        slug,
		Title:       "HostedTest",
		URL:         "https://example.com",
		HostingMode: "oss_static",
		Visibility:  "all",
		Enabled:     true,
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}
	hostReq := httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/"+strconvI64(app.ID)+"/hosted/index.html", nil)
	hostRec := httptest.NewRecorder()
	h.ServeHTTP(hostRec, hostReq)
	if hostRec.Code != http.StatusOK {
		t.Fatalf("hosted mini-app fetch failed: %d %s", hostRec.Code, hostRec.Body.String())
	}
	csp := hostRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox allow-scripts") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("P0-SEC-3: expected opaque-origin CSP sandbox without allow-same-origin, got %q", csp)
	}

	// P2: Admin group announcement MUST backfill tg_msg_id in WS payload
	grp := &models.Group{GroupID: "g_r18_ann", Name: "AnnGroup", OwnerUID: adm1.UID, MemberUIDs: []string{adm1.UID, member.UID}}
	_ = st.CreateGroup(ctx, grp)
	memCh := hub.RegisterMockOnlineForTest(member.UID, "mem_ws_r18", []string{grp.GroupID})
	annRec := doReq(t, h, http.MethodPost, "/api/v1/admin/announcements", superTok, map[string]any{
		"text":          "Round18 Live Notice",
		"group_id":      grp.GroupID,
		"delivery_mode": "groups",
	})
	if annRec.Code != http.StatusOK {
		t.Fatalf("announcement failed: %d %s", annRec.Code, annRec.Body.String())
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case raw := <-memCh:
			var env struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			_ = json.Unmarshal(raw, &env)
			if env.Type == "user.updated" {
				continue
			}
			if tid, ok := env.Payload["tg_msg_id"].(float64); !ok || tid <= 0 {
				t.Fatalf("P2 REGRESSION: expected tg_msg_id > 0 in announcement WS payload, got %+v", env.Payload)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for announcement WS event")
		}
	}
}

func TestRound18SyncPrivacyGroupAuthAndAvatarsREST(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-r18-sync",
		JWTSecret:        "r18-sync-test-secret-key-at-least-32-bytes!",
		AdminUsername:    "admin",
		AdminPassword:    "Admin123456!",
		DefaultRegMode:   models.RegModeOpen,
		MediaDir:         t.TempDir(),
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	ctx := context.Background()
	_ = srv.EnsureDefaultAdmin(ctx)
	h := srv.Handler()
	adminTok := loginTestToken(t, srv, "admin", "Admin123456!")

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r18_s_alice", "13818000201", "Alice")
	bob, bobTok := createAndLoginUser(t, srv, adminTok, "r18_s_bob", "13818000202", "Bob")
	carol, carolTok := createAndLoginUser(t, srv, adminTok, "r18_s_carol", "13818000203", "Carol")
	stranger, strangerTok := createAndLoginUser(t, srv, adminTok, "r18_s_stranger", "13818000204", "Stranger")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. P1-AV-S5 & P0-AV-W3: avatar_photo_id, signed video_url, top-level fields on primary/delete, and clear primary on avatar_url=""
	vidFID := "fid_r18_av_vid"
	imgFID := "fid_r18_av_img"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      vidFID,
		UploaderUID: alice.UID,
		Kind:        "avatar",
		MimeType:    "video/mp4",
		StorageKey:  vidFID + ".mp4",
		PosterKey:   vidFID + "_poster.jpg",
		CreatedAt:   time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      imgFID,
		UploaderUID: alice.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  imgFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	addVidRec := doReq(t, h, http.MethodPost, "/api/v1/users/"+alice.UID+"/photos", aliceTok, map[string]any{
		"video_file_id":  vidFID,
		"video_start_ts": 1.5,
		"is_primary":     true,
	})
	if addVidRec.Code != http.StatusCreated {
		t.Fatalf("add video profile photo failed: %d %s", addVidRec.Code, addVidRec.Body.String())
	}
	var addVidResp struct {
		Photo models.UserProfilePhoto `json:"photo"`
	}
	_ = json.Unmarshal(addVidRec.Body.Bytes(), &addVidResp)
	if addVidResp.Photo.VideoURL == "" || !strings.Contains(addVidResp.Photo.VideoURL, vidFID) {
		t.Fatalf("expected signed video_url on created video photo, got %+v", addVidResp.Photo)
	}
	listRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID+"/photos", aliceTok, nil)
	var listResp struct {
		Photos []models.UserProfilePhoto `json:"photos"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Photos) != 1 || listResp.Photos[0].VideoURL == "" {
		t.Fatalf("expected signed video_url in list profile photos, got %+v", listResp.Photos)
	}
	meRec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", aliceTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/me failed: %d %s", meRec.Code, meRec.Body.String())
	}
	var meResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(meRec.Body.Bytes(), &meResp)
	if meResp.User.AvatarPhotoID != addVidResp.Photo.PhotoID {
		t.Fatalf("expected avatar_photo_id=%q on hydrated user, got %q", addVidResp.Photo.PhotoID, meResp.User.AvatarPhotoID)
	}

	// Add second static photo, set primary back to video photo, verify top-level video fields
	addImgRec := doReq(t, h, http.MethodPost, "/api/v1/users/"+alice.UID+"/photos", aliceTok, map[string]any{
		"url":        "/api/v1/media/" + imgFID,
		"is_primary": true,
	})
	if addImgRec.Code != http.StatusCreated {
		t.Fatalf("add static photo failed: %d %s", addImgRec.Code, addImgRec.Body.String())
	}
	setPrimRec := doReq(t, h, http.MethodPut, "/api/v1/users/"+alice.UID+"/photos/"+addVidResp.Photo.PhotoID+"/primary", aliceTok, nil)
	var primResp map[string]any
	_ = json.Unmarshal(setPrimRec.Body.Bytes(), &primResp)
	if primResp["video_file_id"] != vidFID || primResp["avatar_photo_id"] != addVidResp.Photo.PhotoID || primResp["video_start_ts"] != 1.5 {
		t.Fatalf("expected top-level video_file_id/avatar_photo_id/video_start_ts on set primary, got %+v", primResp)
	}

	// Clearing avatar_url="" MUST clear is_primary so old video avatar NEVER resurrects!
	clrRec := doReq(t, h, http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{"avatar_url": ""})
	if clrRec.Code != http.StatusOK {
		t.Fatalf("clear avatar_url failed: %d %s", clrRec.Code, clrRec.Body.String())
	}
	var clrResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(clrRec.Body.Bytes(), &clrResp)
	if clrResp.User.HasVideoAvatar || clrResp.User.VideoFileID != "" || clrResp.User.AvatarURL != "" {
		t.Fatalf("P1-AV-S5 REGRESSION: cleared avatar resurrected video avatar: %+v", clrResp.User)
	}
	// Re-set primary for privacy test below
	_ = doReq(t, h, http.MethodPut, "/api/v1/users/"+alice.UID+"/photos/"+addVidResp.Photo.PhotoID+"/primary", aliceTok, nil)

	// 2. P1-PRIV-1: PrivacyKeyProfilePhoto enforced on REST user / group member sanitizers
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "contacts"})
	// Stranger (non-contact) MUST NOT see Alice's static or video avatar
	strViewRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID, strangerTok, nil)
	if strViewRec.Code != http.StatusOK {
		t.Fatalf("stranger GET /api/v1/users/{uid} failed: %d %s", strViewRec.Code, strViewRec.Body.String())
	}
	var strViewUser models.User
	_ = json.Unmarshal(strViewRec.Body.Bytes(), &strViewUser)
	if strViewUser.AvatarURL != "" || strViewUser.AvatarVideoURL != "" || strViewUser.HasVideoAvatar || strViewUser.AvatarPhotoID != "" {
		t.Fatalf("P1-PRIV-1 REGRESSION: stranger saw Alice avatar under contacts privacy: %+v", strViewUser)
	}
	// Contact (Bob) and Admin MUST still see Alice's avatar
	bobViewRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID, bobTok, nil)
	if bobViewRec.Code != http.StatusOK {
		t.Fatalf("bob GET /api/v1/users/{uid} failed: %d %s", bobViewRec.Code, bobViewRec.Body.String())
	}
	var bobViewUser models.User
	_ = json.Unmarshal(bobViewRec.Body.Bytes(), &bobViewUser)
	if !bobViewUser.HasVideoAvatar || bobViewUser.AvatarVideoURL == "" || bobViewUser.AvatarPhotoID == "" {
		t.Fatalf("expected contact Bob to see Alice video avatar, got %+v", bobViewUser)
	}
	admViewRec := doReq(t, h, http.MethodGet, "/api/v1/users/"+alice.UID, adminTok, nil)
	if admViewRec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/v1/users/{uid} failed: %d %s", admViewRec.Code, admViewRec.Body.String())
	}
	var admViewUser models.User
	_ = json.Unmarshal(admViewRec.Body.Bytes(), &admViewUser)
	if !admViewUser.HasVideoAvatar {
		t.Fatalf("expected admin to bypass profilePhoto privacy, got %+v", admViewUser)
	}

	// 3. P1-SYNC-2: Bootstrap & Topic history honor per-user hidden messages & clear watermarks
	forumGrp := &models.Group{
		GroupID:    "g_r18_forum",
		Name:       "R18Forum",
		Kind:       models.GroupKindForum,
		OwnerUID:   alice.UID,
		MemberUIDs: []string{alice.UID, bob.UID, carol.UID, stranger.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, forumGrp)
	_ = st.AddGroupMembers(ctx, forumGrp.GroupID, []string{bob.UID, carol.UID, stranger.UID})
	// Check group member list sanitizer hides Alice's avatar from stranger!
	gmRec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+forumGrp.GroupID+"/members", strangerTok, nil)
	var gmResp struct {
		Members []models.GroupMemberInfo `json:"members"`
	}
	_ = json.Unmarshal(gmRec.Body.Bytes(), &gmResp)
	for _, m := range gmResp.Members {
		if m.UID == alice.UID && m.AvatarURL != "" {
			t.Fatalf("P1-PRIV-1 REGRESSION: group member list leaked Alice avatar to stranger: %+v", m)
		}
	}

	t0 := time.Now().Add(-5 * time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r18_old_cleared", ChannelID: forumGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		TopicID: "t_dev", FromUID: alice.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"cleared"}`, CreatedAt: t0,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r18_hidden_one", ChannelID: forumGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		TopicID: "t_dev", FromUID: alice.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"hidden"}`, CreatedAt: t0.Add(2 * time.Minute),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r18_visible", ChannelID: forumGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		TopicID: "t_dev", FromUID: alice.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"visible"}`, CreatedAt: t0.Add(4 * time.Minute),
	})
	_ = st.SetUserChannelClearWatermark(ctx, bob.UID, forumGrp.GroupID, t0.Add(time.Minute))
	_ = st.HideMessageForUser(ctx, bob.UID, forumGrp.GroupID, "m_r18_hidden_one")

	bootRec := doReq(t, h, http.MethodGet, "/api/v1/channels/bootstrap?channel_id="+forumGrp.GroupID+"&channel_type=2&limit=50", bobTok, nil)
	var bootResp struct {
		Messages       []models.AuditMessage `json:"messages"`
		AntiRecallMode string                `json:"anti_recall_mode"`
	}
	_ = json.Unmarshal(bootRec.Body.Bytes(), &bootResp)
	if len(bootResp.Messages) != 1 || bootResp.Messages[0].MessageID != "m_r18_visible" || bootResp.AntiRecallMode == "" {
		t.Fatalf("P1-SYNC-2 REGRESSION: bootstrap resurrected hidden/cleared msgs or missed anti_recall_mode: %+v", bootResp)
	}
	topicRec := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+forumGrp.GroupID+"&channel_type=2&topic_id=t_dev&limit=50", bobTok, nil)
	if topicRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/messages/history failed: %d %s", topicRec.Code, topicRec.Body.String())
	}
	var topicResp struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(topicRec.Body.Bytes(), &topicResp)
	if len(topicResp.Messages) != 1 || topicResp.Messages[0].MessageID != "m_r18_visible" {
		t.Fatalf("P1-SYNC-2 REGRESSION: topic load resurrected hidden/cleared msgs: %+v", topicResp.Messages)
	}

	// 4. P1-SEC-5: Kicked member edit/recall -> 403; admin without delete_messages recalling another user's msg -> 403
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r18_bob_msg", ChannelID: forumGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: bob.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"bob msg"}`, CreatedAt: time.Now(),
	})
	// Promote Carol as admin WITHOUT delete_messages right
	setAdmRec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+forumGrp.GroupID+"/admins/"+carol.UID, aliceTok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"change_info": true, "delete_messages": false},
	})
	if setAdmRec.Code != http.StatusOK {
		t.Fatalf("set carol admin failed: %d %s", setAdmRec.Code, setAdmRec.Body.String())
	}
	// Verify attachGroupViewerRights populates MyRole & MyAdminRights for Carol, and broadcastGroupUpdated does NOT leak caller's MyRole!
	bobWS := hub.RegisterMockOnlineForTest(bob.UID, "bob_ws_r18_grp", []string{forumGrp.GroupID})

	updRec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+forumGrp.GroupID+"/settings", aliceTok, map[string]any{"name": "R18ForumRenamed"})
	if updRec.Code != http.StatusOK {
		t.Fatalf("update group failed: %d %s", updRec.Code, updRec.Body.String())
	}
	var updResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(updRec.Body.Bytes(), &updResp)
	if updResp.Group.MyRole != "owner" || !updResp.Group.MyAdminRights["delete_messages"] {
		t.Fatalf("P1-SYNC-5: expected owner my_role/my_admin_rights in response, got %+v", updResp.Group)
	}
	select {
	case raw := <-bobWS:
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Group models.Group `json:"group"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(raw, &ev)
		if ev.Type != "group.updated" || ev.Payload.Group.MyRole != "" || len(ev.Payload.Group.MyAdminRights) != 0 {
			t.Fatalf("P1-SYNC-5 REGRESSION: group.updated broadcast leaked caller viewer rights: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected group.updated broadcast on handleUpdateGroup")
	}

	// Carol (delete_messages=false) trying to recall Bob's message -> 403!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", carolTok, map[string]any{"message_id": "m_r18_bob_msg"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SEC-5: expected 403 when admin with delete_messages=false recalls other's msg, got %d %s", rec.Code, rec.Body.String())
	}
	// Kick Bob from group; Bob trying to edit or recall his own historical group msg -> 403!
	_ = st.RemoveGroupMember(ctx, forumGrp.GroupID, bob.UID)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{"message_id": "m_r18_bob_msg", "new_text": "edited after kick"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SEC-5: expected 403 when kicked member edits group msg, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", bobTok, map[string]any{"message_id": "m_r18_bob_msg"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SEC-5: expected 403 when kicked member recalls group msg, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound18WebPushPrivacyAndAPNsOnlineMultiDevice(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-r18-push",
		JWTSecret:        "r18-push-test-secret-key-at-least-32-bytes!",
		AdminUsername:    "admin",
		AdminPassword:    "Admin123456!",
		DefaultRegMode:   models.RegModeOpen,
		MediaDir:         t.TempDir(),
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	ctx := context.Background()
	_ = srv.EnsureDefaultAdmin(ctx)
	adminTok := loginTestToken(t, srv, "admin", "Admin123456!")

	alice, _ := createAndLoginUser(t, srv, adminTok, "r18_p_alice", "13818000301", "Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r18_p_bob", "13818000302", "Bob")
	carol, _ := createAndLoginUser(t, srv, adminTok, "r18_p_carol", "13818000303", "Carol")
	dave, _ := createAndLoginUser(t, srv, adminTok, "r18_p_dave", "13818000304", "Dave")

	grp := &models.Group{
		GroupID:    "g_r18_push",
		Name:       "PushRoom",
		OwnerUID:   alice.UID,
		MemberUIDs: []string{alice.UID, bob.UID, carol.UID, dave.UID},
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{bob.UID, carol.UID, dave.UID})

	// 1. P1-PUSH-1 WebPush: blocked Carol gets 0 tasks; Bob (ShowPreviews=false) gets masked body; Dave (ShowPreviews=true) gets plaintext
	for _, u := range []models.User{bob, carol, dave} {
		_ = st.UpsertWebPushSubscription(ctx, &models.WebPushSubscription{
			UserUID:    u.UID,
			Endpoint:   "https://push.example.com/" + u.UID,
			P256DH:     "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
			AuthSecret: "tBHItJI5svbpez7KI4CCXg",
		})
	}
	_ = st.BlockUser(ctx, carol.UID, alice.UID)
	bobNS, _ := st.GetUserNotificationSettings(ctx, bob.UID)
	bobNS.Group.ShowPreviews = false
	_ = st.SetUserNotificationSettings(ctx, bob.UID, bobNS)

	tasks := srv.buildWebPushTasks(ctx, alice.UID, grp.GroupID, models.ChannelTypeGroup, "PushRoom", "Top Secret Plan")
	byUID := map[string]map[string]any{}
	for _, tk := range tasks {
		var p map[string]any
		_ = json.Unmarshal(tk.payloadJSON, &p)
		byUID[tk.uid] = p
	}
	if _, blockedGot := byUID[carol.UID]; blockedGot {
		t.Fatal("P1-PUSH-1 REGRESSION: blocked recipient Carol still got WebPush task!")
	}
	if got := byUID[bob.UID]["body"]; got != "您收到一条新消息" {
		t.Fatalf("P1-PUSH-1 REGRESSION: expected ShowPreviews=false masked body, got %q", got)
	}
	if got := byUID[dave.UID]["body"]; got != "Top Secret Plan" {
		t.Fatalf("expected ShowPreviews=true plaintext body for Dave, got %q", got)
	}

	// 2. P1-PUSH-1 APNs: Online on Web WS + Desktop MTProto MUST NOT suppress iOS APNs; active iOS foreground session MUST suppress!
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var mu sync.Mutex
	var apnsPaths []string
	mockAPNs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apnsPaths = append(apnsPaths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockAPNs.Close()
	sender := &APNSSender{
		keyID:        "R18KEY",
		teamID:       "R18TEAM",
		bundleID:     "com.fadianbao.im",
		privKey:      key,
		httpClient:   mockAPNs.Client(),
		endpointBase: mockAPNs.URL,
	}
	srv.SetAPNSSender(sender)
	bobTokHex := strings.Repeat("a", 64)
	daveTokHex := strings.Repeat("d", 64)
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: bob.UID, TokenType: apnsTokenTypeAlert, Token: bobTokHex})
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{UID: dave.UID, TokenType: apnsTokenTypeAlert, Token: daveTokHex})

	// Connect Bob on Web WS AND simulate Desktop MTProto active session (NOT iOS!)
	_ = hub.RegisterMockOnlineForTest(bob.UID, "bob_web_tab", nil)
	srv.SetMTProtoActiveSessionChecker(func(uid string) bool { return uid == bob.UID || uid == dave.UID })
	// Only Dave has an active foreground iOS session; Bob is only on Web + Desktop!
	srv.SetMTProtoActiveIOSChecker(func(uid string) bool { return uid == dave.UID })

	srv.notifyMessageAPNsSync(ctx, alice.UID, grp.GroupID, models.ChannelTypeGroup, 9911, "PushRoom", "Urgent")
	mu.Lock()
	paths := append([]string(nil), apnsPaths...)
	mu.Unlock()
	if len(paths) != 1 || !strings.HasSuffix(paths[0], "/"+bobTokHex) {
		t.Fatalf("P1-PUSH-1 REGRESSION: expected Bob (Web+Desktop online, no iOS foreground) to receive APNs and Dave (iOS foreground) to be suppressed; got %+v", paths)
	}
}

func strconvI64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestRound18GatekeeperFixesP0AndP1(t *testing.T) {
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-r18-gk",
		JWTSecret:        "r18-gk-test-secret-key-at-least-32-bytes!",
		AdminUsername:    "superadmin",
		AdminPassword:    "SuperAdmin123!",
		DefaultRegMode:   models.RegModeOpen,
		MediaDir:         t.TempDir(),
		MediaCDNBaseURL:  "https://cdn.aiwl2027.com",
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	ctx := context.Background()
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	h := srv.Handler()
	superTok := loginTestToken(t, srv, "superadmin", "SuperAdmin123!")

	alice, aliceTok := createAndLoginUser(t, srv, superTok, "r18_gk_alice", "13818000501", "AliceGK")
	bob, bobTok := createAndLoginUser(t, srv, superTok, "r18_gk_bob", "13818000502", "BobGK")
	carol, carolTok := createAndLoginUser(t, srv, superTok, "r18_gk_carol", "13818000503", "CarolGK")
	_, outsiderTok := createAndLoginUser(t, srv, superTok, "r18_gk_out", "13818000504", "OutsiderGK")
	regAdm, _ := createAndLoginUser(t, srv, superTok, "r18_gk_regadm", "13818000505", "RegAdmGK")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// Promote regAdm to regular RoleAdmin
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+regAdm.UID, superTok, map[string]any{"role": models.RoleAdmin}); rec.Code != http.StatusOK {
		t.Fatalf("promote regAdm failed: %d %s", rec.Code, rec.Body.String())
	}
	regAdmTok := loginTestToken(t, srv, "r18_gk_regadm", "Password123!")

	// Seed Alice private media & protected-group media
	privFID := "fid_gk_priv"
	protFID := "fid_gk_prot"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      privFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  privFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	protGrp := &models.Group{
		GroupID:        "g_gk_prot",
		Name:           "GKProtRoom",
		Kind:           models.GroupKindGroup,
		OwnerUID:       alice.UID,
		ProtectContent: true,
		MemberUIDs:     []string{alice.UID, bob.UID},
		CreatedAt:      time.Now(),
	}
	_ = st.CreateGroup(ctx, protGrp)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      protFID,
		UploaderUID: alice.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  protFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_gk_prot_seed",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + protFID + `","url":"/api/v1/media/` + protFID + `"}`,
		CreatedAt:   time.Now(),
	})

	// ==================== P0-1: authorizePayloadMediaRefs all 13 keys + nested maps ====================
	for _, targetFID := range []string{privFID, protFID} {
		targetURL := "/api/v1/media/" + targetFID
		payloadCases := []struct {
			name    string
			payload map[string]any
		}{
			{"top avatar_url", map[string]any{"type": models.MsgTypeImage, "avatar_url": targetURL}},
			{"top avatar_video_url", map[string]any{"type": models.MsgTypeFile, "avatar_video_url": targetURL}},
			{"top sticker_id raw fid", map[string]any{"type": models.MsgTypeSticker, "sticker_id": targetFID}},
			{"top sticker_id media path", map[string]any{"type": models.MsgTypeSticker, "sticker_id": targetURL}},
			{"top gif_id raw fid", map[string]any{"type": models.MsgTypeImage, "gif_id": targetFID}},
			{"top gif_id media path", map[string]any{"type": models.MsgTypeImage, "gif_id": targetURL}},
			{"top bare url fid", map[string]any{"type": models.MsgTypeImage, "url": targetFID}},
			{"nested items avatar_url", map[string]any{"type": models.MsgTypeImage, "items": []any{map[string]any{"avatar_url": targetURL}}}},
			{"nested media sticker_id", map[string]any{"type": models.MsgTypeSticker, "media": []any{map[string]any{"sticker_id": targetFID}}}},
			{"nested attachments gif_id", map[string]any{"type": models.MsgTypeImage, "attachments": []any{map[string]any{"gif_id": targetFID}}}},
			{"nested single media map", map[string]any{"type": models.MsgTypeImage, "media": map[string]any{"avatar_video_url": targetURL}}},
		}
		for _, pc := range payloadCases {
			rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
				"channel_id":   bob.UID,
				"channel_type": 1,
				"payload":      pc.payload,
			})
			if rec.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION [%s] with %s: expected 403, got %d %s", pc.name, targetFID, rec.Code, rec.Body.String())
			}
		}
	}
	// Legitimate built-in sticker_id & gif_id (not MediaFiles, not /api/v1/media/) MUST still succeed!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": models.MsgTypeSticker, "sticker_id": "builtin_wave_01", "gif_id": "builtin_cat_01"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected builtin sticker_id/gif_id to pass, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P0-2: handleForwardMessages forged caller-supplied req.Messages ====================
	for _, targetFID := range []string{privFID, protFID} {
		targetURL := "/api/v1/media/" + targetFID
		fwdCases := []struct {
			name string
			msg  map[string]any
		}{
			{"file_id", map[string]any{"msg_type": models.MsgTypeImage, "file_id": targetFID}},
			{"media_url", map[string]any{"msg_type": models.MsgTypeImage, "media_url": targetURL}},
			{"url", map[string]any{"msg_type": models.MsgTypeImage, "url": targetURL}},
			{"thumb_url", map[string]any{"msg_type": models.MsgTypeImage, "thumb_url": targetURL}},
			{"bare media_url", map[string]any{"msg_type": models.MsgTypeImage, "media_url": targetFID}},
		}
		for _, fc := range fwdCases {
			rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
				"targets":  []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
				"messages": []map[string]any{fc.msg},
			})
			if rec.Code != http.StatusForbidden {
				t.Fatalf("P0-2 REGRESSION [forward %s] with %s: expected 403, got %d %s", fc.name, targetFID, rec.Code, rec.Body.String())
			}
		}
	}

	// ==================== P0-3: handleCreateScheduledMessage & DispatchDueScheduled ====================
	futureTS := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	for _, targetFID := range []string{privFID, protFID} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
			"channel_id":   bob.UID,
			"channel_type": 1,
			"send_at":      futureTS,
			"payload": map[string]any{
				"type":    models.MsgTypeImage,
				"file_id": targetFID,
				"url":     "/api/v1/media/" + targetFID,
			},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("P0-3 REGRESSION [create scheduled] with %s: expected 403, got %d %s", targetFID, rec.Code, rec.Body.String())
		}
	}
	// Direct store due scheduled message referencing unauthorized privFID MUST fail inside DispatchDueScheduled!
	badSch := &models.ScheduledMessage{
		ID:          "sch_gk_unauth_1",
		OwnerUID:    bob.UID,
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":2,"file_id":"` + privFID + `","url":"/api/v1/media/` + privFID + `"}`,
		SendAt:      time.Now().Add(-2 * time.Second),
		Status:      "pending",
	}
	if err := st.CreateScheduledMessage(ctx, badSch); err != nil {
		t.Fatalf("CreateScheduledMessage seed: %v", err)
	}
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P0-3 REGRESSION: DispatchDueScheduled dispatched %d unauthorized scheduled messages", n)
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, privFID); ok {
		t.Fatal("P0-3 REGRESSION: unauthorized scheduled dispatch persisted message granting CanUserAccessMediaFile!")
	}
	// ListScheduledMessages only returns pending rows; badSch MUST be marked failed (not pending) and never saved as an audit message.
	if schList, _ := st.ListScheduledMessages(ctx, bob.UID); len(schList) != 0 {
		t.Fatalf("P0-3: expected unauthorized scheduled message to be marked failed (no longer pending), got %+v", schList)
	}
	if bobMsgs, _ := st.ListChannelMessages(ctx, auditChannelKey(bob.UID, bob.UID, models.ChannelTypePerson), models.ChannelTypePerson, 50); len(bobMsgs) > 0 {
		for _, m := range bobMsgs {
			if strings.Contains(m.PayloadJSON, privFID) {
				t.Fatalf("P0-3 REGRESSION: unauthorized scheduled message persisted audit row: %+v", m)
			}
		}
	}

	// ==================== P1-2: Regular RoleAdmin CANNOT create RoleAdmin via POST /api/v1/admin/users ====================
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users", regAdmTok, map[string]any{
		"username": "r18_gk_illegal_adm",
		"password": "Password123!",
		"role":     models.RoleAdmin,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION: regular admin created RoleAdmin account, expected 403 got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users", superTok, map[string]any{
		"username": "r18_gk_legal_adm",
		"password": "Password123!",
		"role":     models.RoleAdmin,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("P1-2: expected super_admin creating RoleAdmin 201, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P1-1: GET /api/v1/groups/{groupID} + target_uid in group.updated ====================
	avStaticFID := "fid_gk_grp_static"
	avVidFID := "fid_gk_grp_vid"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      avStaticFID,
		UploaderUID: alice.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  avStaticFID + ".jpg",
		CreatedAt:   time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      avVidFID,
		UploaderUID: alice.UID,
		Kind:        "avatar",
		MimeType:    "video/mp4",
		StorageKey:  avVidFID + ".mp4",
		PosterKey:   avVidFID + "_poster.jpg",
		CreatedAt:   time.Now(),
	})
	privGrp := &models.Group{
		GroupID:     "g_gk_priv",
		Name:        "GKPrivate",
		Kind:        models.GroupKindGroup,
		OwnerUID:    alice.UID,
		AvatarURL:   "/api/v1/media/" + avStaticFID,
		VideoFileID: avVidFID,
		MemberUIDs:  []string{alice.UID, bob.UID, carol.UID},
		CreatedAt:   time.Now(),
	}
	_ = st.CreateGroup(ctx, privGrp)
	_ = st.AddGroupMembers(ctx, privGrp.GroupID, []string{bob.UID, carol.UID})

	pubGrp := &models.Group{
		GroupID:        "g_gk_pub",
		Name:           "GKPublic",
		Kind:           models.GroupKindChannel,
		OwnerUID:       alice.UID,
		PublicUsername: "gk_public_chan",
		InviteSlug:     "secret_slug_hidden_for_non_member",
		MemberUIDs:     []string{alice.UID},
		CreatedAt:      time.Now(),
	}
	_ = st.CreateGroup(ctx, pubGrp)

	// Outsider on private group -> 403
	if rec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+privGrp.GroupID, outsiderTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-1: expected 403 for outsider on private group, got %d %s", rec.Code, rec.Body.String())
	}
	// Outsider on public group -> 200 with member roster & invite slug redacted
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+pubGrp.GroupID, outsiderTok, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("P1-1: expected 200 for outsider on public group, got %d %s", pubRec.Code, pubRec.Body.String())
	}
	var pubResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubResp)
	if len(pubResp.Group.MemberUIDs) != 0 || pubResp.Group.InviteSlug != "" {
		t.Fatalf("P1-1: public group non-member response leaked private fields: %+v", pubResp.Group)
	}
	// System admin on private group -> 200
	if rec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+privGrp.GroupID, superTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("P1-1: expected 200 for system admin on private group, got %d %s", rec.Code, rec.Body.String())
	}

	// Listen for group.updated WS events carrying target_uid
	bobWS := hub.RegisterMockOnlineForTest(bob.UID, "bob_ws_gk_grp", []string{privGrp.GroupID})
	readGroupUpdatedTarget := func(label string) string {
		t.Helper()
		select {
		case raw := <-bobWS:
			var ev struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			_ = json.Unmarshal(raw, &ev)
			if ev.Type != "group.updated" {
				t.Fatalf("P1-1 [%s]: expected group.updated, got %q", label, ev.Type)
			}
			tid, _ := ev.Payload["target_uid"].(string)
			return tid
		case <-time.After(time.Second):
			t.Fatalf("P1-1 [%s]: timed out waiting for group.updated WS event", label)
			return ""
		}
	}

	// 1) handleSetGroupAdmin -> target_uid == carol.UID
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+privGrp.GroupID+"/admins/"+carol.UID, aliceTok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"change_info": true, "delete_messages": false},
	}); rec.Code != http.StatusOK {
		t.Fatalf("handleSetGroupAdmin failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := readGroupUpdatedTarget("handleSetGroupAdmin"); got != carol.UID {
		t.Fatalf("P1-1 REGRESSION: handleSetGroupAdmin target_uid=%q want %q", got, carol.UID)
	}
	// Carol calls GET /api/v1/groups/{id} -> sees hydrated avatar_url + avatar_video_url + my_role="admin" + my_admin_rights
	carolGrpRec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+privGrp.GroupID, carolTok, nil)
	if carolGrpRec.Code != http.StatusOK {
		t.Fatalf("P1-1: GET /api/v1/groups/{id} for Carol failed: %d %s", carolGrpRec.Code, carolGrpRec.Body.String())
	}
	var carolGrpResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(carolGrpRec.Body.Bytes(), &carolGrpResp)
	if carolGrpResp.Group.MyRole != "admin" || !carolGrpResp.Group.MyAdminRights["change_info"] || carolGrpResp.Group.MyAdminRights["delete_messages"] {
		t.Fatalf("P1-1: unexpected Carol viewer rights from GET /api/v1/groups/{id}: %+v", carolGrpResp.Group)
	}
	if !strings.Contains(carolGrpResp.Group.AvatarURL, "sig=") || !strings.Contains(carolGrpResp.Group.AvatarVideoURL, "sig=") {
		t.Fatalf("P1-1: expected hydrated signed group avatar URLs, got avatar=%q video=%q", carolGrpResp.Group.AvatarURL, carolGrpResp.Group.AvatarVideoURL)
	}

	// 2) handleUpdateGroupMember -> target_uid == bob.UID
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+privGrp.GroupID+"/members/"+bob.UID, aliceTok, map[string]any{
		"is_muted": true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("handleUpdateGroupMember failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := readGroupUpdatedTarget("handleUpdateGroupMember"); got != bob.UID {
		t.Fatalf("P1-1 REGRESSION: handleUpdateGroupMember target_uid=%q want %q", got, bob.UID)
	}

	// 3) handleTransferGroupOwner -> strict 2FA required (PASSWORD_MISSING -> enable 2FA -> PASSWORD_HASH_INVALID -> valid 200 -> target_uid == carol.UID)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privGrp.GroupID+"/transfer-owner", aliceTok, map[string]any{
		"new_owner_uid": carol.UID,
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "PASSWORD_MISSING") {
		t.Fatalf("expected 400 PASSWORD_MISSING without 2FA, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"new_password": "Alice2FA#2026",
		"hint":         "r18",
	}); rec.Code != http.StatusOK {
		t.Fatalf("enable alice 2FA failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privGrp.GroupID+"/transfer-owner", aliceTok, map[string]any{
		"new_owner_uid": carol.UID,
		"password":      "WrongPass",
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "PASSWORD_HASH_INVALID") {
		t.Fatalf("expected 400 PASSWORD_HASH_INVALID for wrong 2FA password, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privGrp.GroupID+"/transfer-owner", aliceTok, map[string]any{
		"new_owner_uid": carol.UID,
		"password":      "Alice2FA#2026",
	}); rec.Code != http.StatusOK {
		t.Fatalf("handleTransferGroupOwner failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := readGroupUpdatedTarget("handleTransferGroupOwner"); got != carol.UID {
		t.Fatalf("P1-1 REGRESSION: handleTransferGroupOwner target_uid=%q want %q", got, carol.UID)
	}

	// ==================== P1-4: hydrateAuditMessageMedia signs chat_edit_photo avatar_url + avatar_video_url + is_video ====================
	svcPayload, _ := json.Marshal(map[string]any{
		"type":           models.MsgTypeService,
		"service_action": "chat_edit_photo",
		"avatar_url":     "/api/v1/media/" + avStaticFID,
		"video_file_id":  avVidFID,
		"text":           "更新了群头像",
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_gk_svc_chat_edit_photo",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(svcPayload),
		CreatedAt:   time.Now(),
	})
	histRec := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+privGrp.GroupID+"&channel_type=2&limit=20", carolTok, nil)
	if histRec.Code != http.StatusOK {
		t.Fatalf("P1-4 history fetch failed: %d %s", histRec.Code, histRec.Body.String())
	}
	var histResp struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(histRec.Body.Bytes(), &histResp)
	var hydratedSvc map[string]any
	for _, m := range histResp.Messages {
		if m.MessageID == "m_gk_svc_chat_edit_photo" {
			_ = json.Unmarshal([]byte(m.PayloadJSON), &hydratedSvc)
		}
	}
	if hydratedSvc == nil {
		t.Fatal("P1-4: chat_edit_photo service message missing from history")
	}
	avURLGot, _ := hydratedSvc["avatar_url"].(string)
	avVidURLGot, _ := hydratedSvc["avatar_video_url"].(string)
	isVidGot, _ := hydratedSvc["is_video"].(bool)
	if !strings.HasPrefix(avURLGot, "https://cdn.aiwl2027.com/api/v1/media/"+avStaticFID) || !strings.Contains(avURLGot, "sig=") {
		t.Fatalf("P1-4 REGRESSION: expected signed CDN avatar_url on chat_edit_photo, got %q", avURLGot)
	}
	if !strings.HasPrefix(avVidURLGot, "https://cdn.aiwl2027.com/api/v1/media/"+avVidFID) || !strings.Contains(avVidURLGot, "sig=") {
		t.Fatalf("P1-4 REGRESSION: expected signed CDN avatar_video_url on chat_edit_photo, got %q", avVidURLGot)
	}
	if !isVidGot {
		t.Fatalf("P1-4 REGRESSION: expected is_video=true on chat_edit_photo with video_file_id, got %+v", hydratedSvc)
	}
}

func TestRound18GatekeeperReAuditP0AAndP0B(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	hub := wshub.NewHub(nil)
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-r18-p0ab",
		JWTSecret:        "r18-gk-reaudit-secret-key-at-least-32-bytes!",
		AdminUsername:    "superadmin",
		AdminPassword:    "SuperAdmin123!",
		DefaultRegMode:   models.RegModeOpen,
		MediaDir:         t.TempDir(),
		MediaCDNBaseURL:  "https://cdn.aiwl2027.com",
		RateLimitEnabled: false,
	}
	srv := NewServer(cfg, st, hub)
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	h := srv.Handler()
	superTok := loginTestToken(t, srv, "superadmin", "SuperAdmin123!")

	alice, _ := createAndLoginUser(t, srv, superTok, "r18_p0ab_alice", "13818000601", "AliceP0AB")
	bob, bobTok := createAndLoginUser(t, srv, superTok, "r18_p0ab_bob", "13818000602", "BobP0AB")

	// Upload Bob's own legit file, Alice's private file, and Alice's protect_content group file.
	bobOwnFID := "m_r18_bob_own_1"
	privFID := "m_r18_alice_priv_1"
	protFID := "m_r18_alice_prot_1"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: bobOwnFID, UploaderUID: bob.UID, Kind: "image", MimeType: "image/jpeg",
		StorageKey: "media/" + bobOwnFID + ".jpg", CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: privFID, UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg",
		StorageKey: "media/" + privFID + ".jpg", CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: protFID, UploaderUID: alice.UID, Kind: "image", MimeType: "image/jpeg",
		StorageKey: "media/" + protFID + ".jpg", CreatedAt: time.Now(),
	})
	protGrp := &models.Group{
		GroupID: "g_r18_p0ab_prot", Name: "ProtGrp", Kind: models.GroupKindGroup,
		OwnerUID: alice.UID, ProtectContent: true, MemberUIDs: []string{alice.UID, bob.UID}, CreatedAt: time.Now(),
	}
	_ = st.CreateGroup(ctx, protGrp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r18_p0ab_prot_seed", ChannelID: protGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: alice.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + protFID + `","url":"/api/v1/media/` + protFID + `"}`,
		CreatedAt:   time.Now(),
	})

	// ==================== P0-A: paired own file_id + bare victim url / mismatched ossKey ====================
	futureTS := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	for _, targetFID := range []string{privFID, protFID} {
		pairedPayloads := []struct {
			name    string
			payload map[string]any
		}{
			{"file_id+bare url", map[string]any{"type": models.MsgTypeImage, "file_id": bobOwnFID, "url": targetFID}},
			{"media_file_id+bare media_url", map[string]any{"type": models.MsgTypeImage, "media_file_id": bobOwnFID, "media_url": targetFID}},
			{"thumb_file_id+bare thumb_url", map[string]any{"type": models.MsgTypeImage, "thumb_file_id": bobOwnFID, "thumb_url": targetFID}},
			{"file_id+mismatched oss-media url", map[string]any{"type": models.MsgTypeImage, "file_id": bobOwnFID, "url": "/oss-media/media/" + targetFID + ".jpg"}},
		}
		for _, tc := range pairedPayloads {
			// 1) /api/v1/messages/send
			if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
				"channel_id": bob.UID, "channel_type": 1, "payload": tc.payload,
			}); rec.Code != http.StatusForbidden {
				t.Fatalf("P0-A REGRESSION [send %s] target=%s: expected 403, got %d %s", tc.name, targetFID, rec.Code, rec.Body.String())
			}
			// 2) /api/v1/scheduled
			if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
				"channel_id": bob.UID, "channel_type": 1, "send_at": futureTS, "payload": tc.payload,
			}); rec.Code != http.StatusForbidden {
				t.Fatalf("P0-A REGRESSION [scheduled %s] target=%s: expected 403, got %d %s", tc.name, targetFID, rec.Code, rec.Body.String())
			}
		}
		// 3) /api/v1/messages/forward with paired own file_id + bare victim url/media_url
		for _, field := range []string{"url", "media_url", "thumb_url"} {
			if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", bobTok, map[string]any{
				"targets":  []map[string]any{{"channel_id": bob.UID, "channel_type": 1}},
				"messages": []map[string]any{{"msg_type": models.MsgTypeImage, "file_id": bobOwnFID, field: targetFID}},
			}); rec.Code != http.StatusForbidden {
				t.Fatalf("P0-A REGRESSION [forward file_id+%s] target=%s: expected 403, got %d %s", field, targetFID, rec.Code, rec.Body.String())
			}
		}
	}
	// Verify privFID remains inaccessible and protFID remains protected for Bob.
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, privFID); ok {
		t.Fatal("P0-A REGRESSION: Bob gained CanUserAccessMediaFile on Alice private file")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, bob.UID, protFID); !prot {
		t.Fatal("P0-A REGRESSION: Bob cleared IsMediaFileProtectedForUser on Alice protected file")
	}

	// ==================== P0-B: sticker pack emoji / external URL substring spoof ====================
	for _, targetFID := range []string{privFID, protFID} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/stickers/packs", bobTok, map[string]any{
			"title": "SpoofPack_" + targetFID,
			"items": []map[string]any{
				{"id": "st_ok_1", "emoji": targetFID, "media_url": "https://example.com/" + targetFID + ".webp"},
			},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("unexpected sticker pack status: %d %s", rec.Code, rec.Body.String())
		}
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, bob.UID, privFID); ok {
		t.Fatal("P0-B REGRESSION: sticker pack emoji/external URL granted CanUserAccessMediaFile on private file")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, bob.UID, protFID); !prot {
		t.Fatal("P0-B REGRESSION: sticker pack emoji/external URL cleared IsMediaFileProtectedForUser on protected file")
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/"+privFID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-B REGRESSION: GET /api/v1/media/%s expected 403, got %d", privFID, rec.Code)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/wallpapers", bobTok, map[string]any{
		"name": "exfil", "url": "/api/v1/media/" + protFID,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P0-B REGRESSION: wallpaper re-sign on protected file expected 403, got %d %s", rec.Code, rec.Body.String())
	}
}


