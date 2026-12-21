package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func newTestRound2Server(t *testing.T) (*Server, *store.MemoryStore, http.Handler, string, models.User) {
	t.Helper()
	cfg := config.Config{
		Port:          "8080",
		PublicWSURL:   "ws://127.0.0.1:5200",
		PublicAPIURL:  "http://127.0.0.1:8080",
		JWTSecret:     "round2-test-secret",
		AdminUsername: "superadmin",
		AdminPassword: "SuperPassword123",
		MediaDir:      t.TempDir(),
		MaxUploadMB:   10,
	}
	st := store.NewMemoryStore()
	wk := newFakeMessenger()
	srv := NewServer(cfg, st, wk)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	rec := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    "superadmin",
		"password": "SuperPassword123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("superadmin login failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return srv, st, h, resp.Token, resp.User
}

func createAndLoginRound2User(t *testing.T, h http.Handler, adminToken, username, password, role string) (string, models.User) {
	t.Helper()
	rec := doReq(t, h, http.MethodPost, "/api/v1/admin/users", adminToken, map[string]any{
		"username": username,
		"password": password,
		"nickname": username,
		"role":     role,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user %s failed: %d %s", username, rec.Code, rec.Body.String())
	}
	loginRec := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"login":    username,
		"password": password,
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login user %s failed: %d %s", username, loginRec.Code, loginRec.Body.String())
	}
	var resp struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &resp)
	return resp.Token, resp.User
}

func uploadTestMedia(t *testing.T, h http.Handler, token, filename, kind string, content []byte) models.MediaFile {
	t.Helper()
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(content)
	_ = mw.WriteField("kind", kind)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload %s failed: %d %s", filename, rec.Code, rec.Body.String())
	}
	var resp struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return resp.File
}

func TestRound2SecurityAndHardening(t *testing.T) {
	_, st, h, superToken, superUser := newTestRound2Server(t)

	// Configure a TranslateAPIKey to verify it is NEVER leaked to non-admin login/me responses.
	settings, _ := st.GetSettings(context.Background())
	settings.TranslateAPIKey = "sk-top-secret-translate-key-999"
	settings.AdminBypassFlags = true
	if err := st.UpdateSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}

	adminToken, _ := createAndLoginRound2User(t, h, superToken, "opsadmin", "OpsPass123", models.RoleAdmin)
	aliceToken, alice := createAndLoginRound2User(t, h, superToken, "alice_r2", "AlicePass123", models.RoleMember)
	bobToken, bob := createAndLoginRound2User(t, h, superToken, "bob_r2", "BobPass123", models.RoleMember)

	// 1. TranslateAPIKey must be redacted from /auth/login and /me.
	meRec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", aliceToken, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("/me failed: %d %s", meRec.Code, meRec.Body.String())
	}
	if strings.Contains(meRec.Body.String(), "sk-top-secret-translate-key-999") {
		t.Fatalf("TranslateAPIKey leaked on /api/v1/auth/me!")
	}

	// 2. Regular admin must NOT modify/escalate/reset super_admin.
	escRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+superUser.UID, adminToken, map[string]any{
		"role":   models.RoleMember,
		"status": "banned",
	})
	if escRec.Code != http.StatusForbidden {
		t.Fatalf("expected regular admin modifying super_admin to fail 403, got %d %s", escRec.Code, escRec.Body.String())
	}
	selfEscRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/users/"+alice.UID, adminToken, map[string]any{
		"role": models.RoleSuperAdmin,
	})
	if selfEscRec.Code != http.StatusForbidden {
		t.Fatalf("expected regular admin promoting to super_admin to fail 403, got %d %s", selfEscRec.Code, selfEscRec.Body.String())
	}

	// 3. Media XSS mitigation (HTML/SVG => attachment + sandbox CSP), mandatory auth, and allow_media_download separation.
	htmlFile := uploadTestMedia(t, h, aliceToken, "evil.html", "file", []byte("<html><script>alert(1)</script></html>"))
	unauthHTML := doReq(t, h, http.MethodGet, "/api/v1/media/"+htmlFile.FileID, "", nil)
	if unauthHTML.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthenticated media GET 401, got %d", unauthHTML.Code)
	}
	signedHTML := doReq(t, h, http.MethodGet, htmlFile.URL, "", nil)
	if signedHTML.Code != http.StatusOK {
		t.Fatalf("expected signed HTML download 200, got %d %s", signedHTML.Code, signedHTML.Body.String())
	}
	if cd := signedHTML.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("expected HTML attachment Content-Disposition, got %q", cd)
	}
	if csp := signedHTML.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("expected sandbox CSP for HTML, got %q", csp)
	}
	if xcto := signedHTML.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff, got %q", xcto)
	}

	svgFile := uploadTestMedia(t, h, aliceToken, "logo.svg", "image", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`))
	signedSVG := doReq(t, h, http.MethodGet, svgFile.URL, "", nil)
	if signedSVG.Code != http.StatusOK {
		t.Fatalf("expected signed SVG download 200, got %d", signedSVG.Code)
	}
	if cd := signedSVG.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("expected SVG attachment Content-Disposition, got %q", cd)
	}
	if csp := signedSVG.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("expected sandbox CSP for SVG, got %q", csp)
	}

	// Orthogonal separation: allow_media_download=false still allows inline image viewing, blocks ?download=1!
	var validPNG bytes.Buffer
	_ = png.Encode(&validPNG, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	pngFile := uploadTestMedia(t, h, aliceToken, "photo.png", "image", validPNG.Bytes())
	settings, _ = st.GetSettings(context.Background())
	settings.Features.AllowMediaDownload = false
	_ = st.UpdateSettings(context.Background(), settings)

	inlineImg := doReq(t, h, http.MethodGet, pngFile.URL, "", nil)
	if inlineImg.Code != http.StatusOK {
		t.Fatalf("expected inline image preview 200 even with allow_media_download=false, got %d", inlineImg.Code)
	}
	if cd := inlineImg.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline;") {
		t.Fatalf("expected inline Content-Disposition for PNG, got %q", cd)
	}
	explicitDl := doReq(t, h, http.MethodGet, "/api/v1/media/"+pngFile.FileID+"?download=1", aliceToken, nil)
	if explicitDl.Code != http.StatusForbidden {
		t.Fatalf("expected explicit ?download=1 blocked 403 when allow_media_download=false, got %d", explicitDl.Code)
	}
	// Restore allow_media_download=true
	settings.Features.AllowMediaDownload = true
	_ = st.UpdateSettings(context.Background(), settings)

	// 4. Group ACLs: non-member Bob blocked from Alice's private group; can join public group via POST /groups/{id}/join.
	grpRec := doReq(t, h, http.MethodPost, "/api/v1/groups", aliceToken, map[string]any{
		"name":       "PrivateOps",
		"member_ids": []string{},
	})
	if grpRec.Code != http.StatusCreated {
		t.Fatalf("create group failed: %d %s", grpRec.Code, grpRec.Body.String())
	}
	var grpResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(grpRec.Body.Bytes(), &grpResp)
	gid := grpResp.Group.GroupID

	if r := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+gid+"&channel_type=2", bobToken, nil); r.Code != http.StatusForbidden {
		t.Fatalf("expected non-member history 403, got %d", r.Code)
	}
	if r := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobToken, map[string]any{
		"channel_id":   gid,
		"channel_type": 2,
		"payload":      map[string]any{"type": 1, "text": "intrude"},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("expected non-member send 403, got %d", r.Code)
	}
	if r := doReq(t, h, http.MethodPost, "/api/v1/groups/"+gid+"/join", bobToken, nil); r.Code != http.StatusForbidden {
		t.Fatalf("expected non-member join private group 403, got %d", r.Code)
	}
	// Make group public via username and verify POST /groups/{id}/join succeeds.
	if r := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+gid+"/username", aliceToken, map[string]any{
		"username": "publicops_r2",
	}); r.Code != http.StatusOK {
		t.Fatalf("set group username failed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, h, http.MethodPost, "/api/v1/groups/"+gid+"/join", bobToken, nil); r.Code != http.StatusOK {
		t.Fatalf("expected Bob to join public group 200, got %d %s", r.Code, r.Body.String())
	}

	// 5. allow_read_receipts=false still clears own unread watermark (200 OK).
	settings, _ = st.GetSettings(context.Background())
	settings.Features.AllowReadReceipts = false
	_ = st.UpdateSettings(context.Background(), settings)
	readRec := doReq(t, h, http.MethodPost, "/api/v1/messages/read", aliceToken, map[string]any{
		"channel_id":   gid,
		"channel_type": 2,
		"message_ids":  []string{"m1"},
	})
	if readRec.Code != http.StatusOK {
		t.Fatalf("expected own read watermark clear to succeed 200 even with allow_read_receipts=false, got %d %s", readRec.Code, readRec.Body.String())
	}
	settings.Features.AllowReadReceipts = true
	_ = st.UpdateSettings(context.Background(), settings)

	// 6. Chatlist invite join populates newly created folder items (verifies SetFolderItems arg order).
	invRec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites", aliceToken, map[string]any{
		"title":     "TeamFolder",
		"group_ids": []string{gid},
	})
	if invRec.Code != http.StatusCreated {
		t.Fatalf("create chatlist invite failed: %d %s", invRec.Code, invRec.Body.String())
	}
	var invResp struct {
		Invite models.ChatlistInvite `json:"invite"`
	}
	_ = json.Unmarshal(invRec.Body.Bytes(), &invResp)
	joinInvRec := doReq(t, h, http.MethodPost, "/api/v1/chatlists/invites/"+invResp.Invite.Slug+"/join", bobToken, nil)
	if joinInvRec.Code != http.StatusOK {
		t.Fatalf("join chatlist invite failed: %d %s", joinInvRec.Code, joinInvRec.Body.String())
	}
	folders, err := st.ListFolders(context.Background(), bob.UID)
	if err != nil || len(folders) == 0 {
		t.Fatalf("expected Bob to have created folder after chatlist join, err=%v len=%d", err, len(folders))
	}
	if len(folders[0].Items) != 1 || folders[0].Items[0].ChannelID != gid {
		t.Fatalf("expected joined folder to contain group %s, got %+v", gid, folders[0].Items)
	}

	// 7. v4.6.6: Official Telegram one-way DeleteContact removes only actor's side, preserving peer's contact record.
	_ = st.AddFriend(context.Background(), alice.UID, bob.UID, "AliceRemark")
	_ = st.AddFriend(context.Background(), bob.UID, alice.UID, "BobRemark")
	if !st.HasContact(context.Background(), alice.UID, bob.UID) || !st.HasContact(context.Background(), bob.UID, alice.UID) {
		t.Fatalf("expected mutual contacts before delete")
	}
	if err := st.DeleteContact(context.Background(), alice.UID, bob.UID); err != nil {
		t.Fatal(err)
	}
	if st.HasContact(context.Background(), alice.UID, bob.UID) {
		t.Fatalf("expected DeleteContact to remove alice->bob contact")
	}
	if !st.HasContact(context.Background(), bob.UID, alice.UID) {
		t.Fatalf("expected one-way DeleteContact to preserve bob->alice contact")
	}

	// 8. Deleted user's existing JWT is rejected immediately with 401.
	if err := st.DeleteUser(context.Background(), bob.UID); err != nil {
		t.Fatal(err)
	}
	deadRec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", bobToken, nil)
	if deadRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected deleted user JWT to fail 401, got %d %s", deadRec.Code, deadRec.Body.String())
	}
}
