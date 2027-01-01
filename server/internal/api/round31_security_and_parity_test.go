package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"golang.org/x/crypto/bcrypt"
)

type r31Failing2FAStore struct {
	store.Store
	fail2FA atomic.Bool
}

func (f *r31Failing2FAStore) GetUser2FAPassword(ctx context.Context, userUID string) (*models.User2FAPassword, error) {
	if f.fail2FA.Load() {
		return nil, errors.New("simulated postgres 2fa timeout")
	}
	return f.Store.GetUser2FAPassword(ctx, userUID)
}

type r31MockQRBridge struct {
	consumeCalls atomic.Int32
}

func (b *r31MockQRBridge) RegisterWebQRLoginToken(_ []byte, _ time.Duration) error { return nil }
func (b *r31MockQRBridge) ConsumeWebQRLoginToken(_ []byte) (string, string) {
	b.consumeCalls.Add(1)
	return "", "expired"
}
func (b *r31MockQRBridge) AcceptWebQRLoginToken(_ []byte, _ string) error { return nil }

func TestRound31_SRV01_FailClosed2FAOnDBError(t *testing.T) {
	baseSt := store.NewMemoryStore()
	wrapSt := &r31Failing2FAStore{Store: baseSt}
	cfg := config.Config{
		Port:             "0",
		JWTSecret:        "r31-test-jwt-secret",
		MediaDir:         t.TempDir(),
		RateLimitEnabled: false,
	}
	hub := wshub.NewHub(nil)
	srv := NewServer(cfg, wrapSt, hub)
	h := srv.Handler()
	ctx := context.Background()

	// Seed Alice directly with bcrypt password hash.
	hash, err := bcrypt.GenerateFromPassword([]byte("StrongPass123!"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	aliceUser := &models.User{
		UID:          "u_r31_srv01_alice",
		Username:     "r31_srv01_alice",
		Nickname:     "AliceR31",
		Role:         models.RoleMember,
		Status:       "active",
		PasswordHash: string(hash),
	}
	if err := baseSt.CreateUser(ctx, aliceUser); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}

	// Normal login succeeds when GetUser2FAPassword returns ErrNotFound.
	okLogin := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "r31_srv01_alice",
		"password": "StrongPass123!",
	})
	if okLogin.Code != http.StatusOK {
		t.Fatalf("expected 200 login without 2FA, got %d %s", okLogin.Code, okLogin.Body.String())
	}

	// Simulate transient DB error on GetUser2FAPassword -> MUST fail closed (HTTP 500, NEVER issue JWT!).
	wrapSt.fail2FA.Store(true)
	failLogin := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "r31_srv01_alice",
		"password": "StrongPass123!",
	})
	if failLogin.Code != http.StatusInternalServerError {
		t.Fatalf("SRV-R31-01 REGRESSION: expected 500 on 2FA DB error during password login, got %d %s", failLogin.Code, failLogin.Body.String())
	}
	if strings.Contains(failLogin.Body.String(), `"token"`) {
		t.Fatalf("SRV-R31-01 REGRESSION: leaked JWT on 2FA DB error: %s", failLogin.Body.String())
	}

	// QR login status path MUST also fail closed with 500 on DB error.
	qrTokRaw := make([]byte, 32)
	for i := range qrTokRaw {
		qrTokRaw[i] = byte(0x41 + i)
	}
	qrTokB64 := base64.RawURLEncoding.EncodeToString(qrTokRaw)
	srv.qrLocalMu.Lock()
	if srv.qrLocalTokens == nil {
		srv.qrLocalTokens = make(map[string]*localQRTokenEntry)
	}
	srv.qrLocalTokens[qrTokB64] = &localQRTokenEntry{
		AcceptedUID: aliceUser.UID,
		DeviceName:  "WebR31",
		Platform:    "web",
		ExpiresAt:   time.Now().Add(time.Minute),
	}
	srv.qrLocalMu.Unlock()
	qrStatus := doReq(t, h, http.MethodGet, "/api/v1/auth/qr/status?token="+qrTokB64, "", nil)
	if qrStatus.Code != http.StatusInternalServerError {
		t.Fatalf("SRV-R31-01 REGRESSION: expected 500 on 2FA DB error during QR login, got %d %s", qrStatus.Code, qrStatus.Body.String())
	}
	if strings.Contains(qrStatus.Body.String(), `"token"`) {
		t.Fatalf("SRV-R31-01 REGRESSION: leaked JWT during QR login on 2FA DB error: %s", qrStatus.Body.String())
	}
}

func TestRound31_SRV02_SRV08_SRV11_SRV12_WelcomeAndPollMediaACLAndGC(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Seed a private group (Alice owner + Bob member) and an outsider Carol.
	carol := &models.User{
		UID:      "u_r31_carol",
		Username: "r31_carol",
		Nickname: "CarolR31",
		Role:     models.RoleMember,
		Status:   "active",
	}
	_ = st.CreateUser(ctx, carol)

	grp := &models.Group{
		GroupID:    "g_r31_media",
		Name:       "R31 Media ACL Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	protGrp := &models.Group{
		GroupID:        "g_r31_prot",
		Name:           "R31 Protected Group",
		Kind:           models.GroupKindGroup,
		OwnerUID:       "u_r6_bob",
		MemberUIDs:     []string{"u_r6_bob", "u_r6_alice"},
		ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, protGrp)

	// Media files:
	// 1. Bob's unshared private photo (Alice has NO access)
	bobPriv := &models.MediaFile{FileID: "mf_r31_bob_priv", UploaderUID: "u_r6_bob", Kind: "image", FileName: "priv.jpg", MimeType: "image/jpeg", SizeBytes: 128}
	// 2. Protected group photo uploaded by Bob (Alice can view in protGrp, but CANNOT forward/reuse)
	protPhoto := &models.MediaFile{FileID: "mf_r31_prot", UploaderUID: "u_r6_bob", Kind: "image", FileName: "prot.jpg", MimeType: "image/jpeg", SizeBytes: 128}
	// 3. Active view-once TTL photo uploaded by Alice
	ttlPhoto := &models.MediaFile{FileID: "mf_r31_ttl", UploaderUID: "u_r6_alice", Kind: "image", FileName: "ttl.jpg", MimeType: "image/jpeg", SizeBytes: 128}
	// 4. Alice's legitimate welcome photo
	aliceWelcome := &models.MediaFile{FileID: "mf_r31_welcome", UploaderUID: "u_r6_alice", Kind: "image", FileName: "welcome.jpg", MimeType: "image/jpeg", SizeBytes: 256}
	// 5. Alice's legitimate poll option photo
	alicePollOpt := &models.MediaFile{FileID: "mf_r31_pollopt", UploaderUID: "u_r6_alice", Kind: "image", FileName: "pollopt.jpg", MimeType: "image/jpeg", SizeBytes: 256}
	// 6. Unreferenced orphan photo
	orphanPhoto := &models.MediaFile{FileID: "mf_r31_orphan", UploaderUID: "u_r6_alice", Kind: "image", FileName: "orphan.jpg", MimeType: "image/jpeg", SizeBytes: 64}
	for _, mf := range []*models.MediaFile{bobPriv, protPhoto, ttlPhoto, aliceWelcome, alicePollOpt, orphanPhoto} {
		if err := st.SaveMediaFile(ctx, mf); err != nil {
			t.Fatalf("SaveMediaFile %s: %v", mf.FileID, err)
		}
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r31_prot_1",
		ChannelID:   protGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r6_bob",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r31_prot"}`,
		CreatedAt:   time.Now().UTC(),
	})
	_ = st.SetSystemKV(ctx, "ttl_media_file:mf_r31_ttl", "u_r6_alice")

	// ---- SRV-R31-02 Write Guards ----
	// (a) REST welcome PUT rejects Bob's private media (both top-level file_id & nested media map), protected media, and TTL media.
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"welcome_top_file_id_priv", map[string]any{"text": "hi", "payload": map[string]any{"file_id": bobPriv.FileID}}},
		{"welcome_nested_media_priv", map[string]any{"text": "hi", "payload": map[string]any{"media": map[string]any{"file_id": bobPriv.FileID}}}},
		{"welcome_protected", map[string]any{"text": "hi", "payload": map[string]any{"file_id": protPhoto.FileID}}},
		{"welcome_active_ttl", map[string]any{"text": "hi", "payload": map[string]any{"file_id": ttlPhoto.FileID}}},
	} {
		rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-R31-02 [%s]: expected 403, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// (b) REST handleCreatePoll rejects unauthorized/protected option_meta_json media.
	badPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       grp.GroupID,
		"channel_type":     models.ChannelTypeGroup,
		"question":         "Pick one",
		"options":          []string{"A", "B"},
		"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r31_bob_priv\"}"}}`,
	})
	if badPollRec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-02 createPoll priv media: expected 403, got %d %s", badPollRec.Code, badPollRec.Body.String())
	}
	badPollProtRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       grp.GroupID,
		"channel_type":     models.ChannelTypeGroup,
		"question":         "Pick prot",
		"options":          []string{"A", "B"},
		"option_meta_json": `{"0":{"media":{"file_id":"mf_r31_prot"}}}`,
	})
	if badPollProtRec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-02 createPoll prot media: expected 403, got %d %s", badPollProtRec.Code, badPollProtRec.Body.String())
	}

	// (c) REST scheduled inline poll rejects unauthorized media at creation time!
	badSchedRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"send_at":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		"payload": map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question": "Scheduled Poll",
				"options": []map[string]any{
					{"index": 0, "text": "Opt1", "media_json": `{"file_id":"mf_r31_bob_priv"}`},
					{"index": 1, "text": "Opt2"},
				},
			},
		},
	})
	if badSchedRec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-02 scheduled inline poll priv media: expected 403, got %d %s", badSchedRec.Code, badSchedRec.Body.String())
	}

	// Legitimate welcome message with Alice's photo succeeds!
	okWelcome := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"text":    "Welcome to R31!",
		"payload": map[string]any{"media": map[string]any{"file_id": aliceWelcome.FileID}},
	})
	if okWelcome.Code != http.StatusOK {
		t.Fatalf("expected 200 on legitimate welcome message, got %d %s", okWelcome.Code, okWelcome.Body.String())
	}

	// Legitimate open poll created by Alice.
	okPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"question":     "Open R31 Poll",
		"options":      []string{"Option A", "Option B"},
		"open_answers": true,
	})
	if okPollRec.Code != http.StatusCreated && okPollRec.Code != http.StatusOK {
		t.Fatalf("create open poll failed: %d %s", okPollRec.Code, okPollRec.Body.String())
	}
	var pollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(okPollRec.Body.Bytes(), &pollResp)
	pollID := pollResp.Poll.PollID

	// (d) handleAddPollAnswer rejects unauthorized media_json!
	badAddAns := doReq(t, h, http.MethodPost, "/api/v1/polls/"+pollID+"/answers", aliceTok, map[string]any{
		"text":       "Steal Bob Media",
		"media_json": `{"file_id":"mf_r31_bob_priv"}`,
	})
	if badAddAns.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-02 addPollAnswer priv media: expected 403, got %d %s", badAddAns.Code, badAddAns.Body.String())
	}

	// (e) Legitimate handleAddPollAnswer with Alice's photo + entities persists BOTH media AND EntitiesJSON (SRV-R31-12)!
	okAddAns := doReq(t, h, http.MethodPost, "/api/v1/polls/"+pollID+"/answers", aliceTok, map[string]any{
		"text":       "Option C Bold",
		"media_json": `{"file_id":"mf_r31_pollopt"}`,
		"entities":   []map[string]any{{"type": "bold", "offset": 0, "length": 6}},
	})
	if okAddAns.Code != http.StatusOK {
		t.Fatalf("expected 200 on legitimate addPollAnswer, got %d %s", okAddAns.Code, okAddAns.Body.String())
	}
	updatedPoll, _ := st.GetPoll(ctx, pollID)
	if updatedPoll == nil || len(updatedPoll.Options) != 3 {
		t.Fatalf("expected 3 poll options, got %+v", updatedPoll)
	}
	if !strings.Contains(updatedPoll.Options[2].EntitiesJSON, `"bold"`) {
		t.Fatalf("SRV-R31-12 REGRESSION: expected EntitiesJSON persisted on added poll option, got %q", updatedPoll.Options[2].EntitiesJSON)
	}

	// ---- SRV-R31-08 Read ACL & Orphan GC ----
	// Group member Bob CAN access both welcome photo & poll option photo.
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_bob", aliceWelcome.FileID); !ok {
		t.Fatalf("SRV-R31-08 REGRESSION: group member Bob must access welcome media")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_bob", alicePollOpt.FileID); !ok {
		t.Fatalf("SRV-R31-08 REGRESSION: group member Bob must access poll option media")
	}
	// Non-member Carol CANNOT access either file.
	if ok, _ := st.CanUserAccessMediaFile(ctx, carol.UID, aliceWelcome.FileID); ok {
		t.Fatalf("SRV-R31-08 REGRESSION: non-member Carol must NOT access welcome media")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, carol.UID, alicePollOpt.FileID); ok {
		t.Fatalf("SRV-R31-08 REGRESSION: non-member Carol must NOT access poll option media")
	}
	// Plain text substring mention of Bob's private file_id in a welcome message MUST NOT grant access!
	_ = st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID:     grp.GroupID,
		MsgSeq:      2,
		PayloadJSON: `{"text":"mention only mf_r31_bob_priv"}`,
		CreatedBy:   "u_r6_alice",
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", bobPriv.FileID); ok {
		t.Fatalf("SRV-R31-08 REGRESSION: plain-text file_id mention in welcome text must NOT grant media ACL")
	}
	// Banned member loses access immediately.
	_ = st.AddGroupBan(ctx, grp.GroupID, "u_r6_bob")
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_bob", aliceWelcome.FileID); ok {
		t.Fatalf("SRV-R31-08 REGRESSION: banned member must NOT access welcome media")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_bob", alicePollOpt.FileID); ok {
		t.Fatalf("SRV-R31-08 REGRESSION: banned member must NOT access poll option media")
	}
	_ = st.RemoveGroupBan(ctx, grp.GroupID, "u_r6_bob")

	// Orphan GC MUST preserve welcome & poll media while deleting unreferenced orphan!
	deleted, err := st.DeleteUnreferencedMediaFiles(ctx, []string{aliceWelcome.FileID, alicePollOpt.FileID, orphanPhoto.FileID})
	if err != nil {
		t.Fatalf("DeleteUnreferencedMediaFiles: %v", err)
	}
	if len(deleted) != 1 || deleted[0].FileID != orphanPhoto.FileID {
		t.Fatalf("SRV-R31-08 REGRESSION: expected ONLY orphanPhoto deleted, got %+v", deleted)
	}
	if mf, _ := st.GetMediaFile(ctx, aliceWelcome.FileID); mf == nil {
		t.Fatalf("SRV-R31-08 REGRESSION: welcome media was erroneously GC'd")
	}
	if mf, _ := st.GetMediaFile(ctx, alicePollOpt.FileID); mf == nil {
		t.Fatalf("SRV-R31-08 REGRESSION: poll option media was erroneously GC'd")
	}
	_ = bobTok
}

func TestRound31_SRV03_QRStatusIsolationAndRateLimit(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:             "0",
		JWTSecret:        "r31-qr-secret",
		MediaDir:         t.TempDir(),
		RateLimitEnabled: true,
	}
	hub := wshub.NewHub(nil)
	srv := NewServer(cfg, st, hub)
	bridge := &r31MockQRBridge{}
	srv.SetQRLoginBridge(bridge)
	h := srv.Handler()

	// 1. Unknown/MTProto token NOT present in qrLocalTokens returns "expired" WITHOUT touching bridge!
	fakeRaw := make([]byte, 32)
	for i := range fakeRaw {
		fakeRaw[i] = byte(i + 1)
	}
	fakeB64 := base64.RawURLEncoding.EncodeToString(fakeRaw)
	rec := doReq(t, h, http.MethodGet, "/api/v1/auth/qr/status?token="+fakeB64, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"expired"`) {
		t.Fatalf("expected 200 expired for unknown QR token, got %d %s", rec.Code, rec.Body.String())
	}
	if bridge.consumeCalls.Load() != 0 {
		t.Fatalf("SRV-R31-03 REGRESSION: handleQRLoginStatus called bridge.ConsumeWebQRLoginToken (%d times) for non-REST token!", bridge.consumeCalls.Load())
	}

	// 2. Burst polling on /api/v1/auth/qr/status triggers HTTP 429 rate limit!
	got429 := false
	for i := 0; i < 30; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/qr/status?token="+fakeB64, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatalf("SRV-R31-03 REGRESSION: expected 429 rate limit on /api/v1/auth/qr/status burst")
	}
}

func TestRound31_SRV04_Pending2FATokenAntiReplayDisabledInvalidationAndRateLimit(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Enable 2FA for Alice.
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"new_password": "R31Password!@#",
		"hint":         "r31-hint",
	}); rec.Code != http.StatusOK {
		t.Fatalf("enable 2FA failed: %d %s", rec.Code, rec.Body.String())
	}
	aliceUser, _ := st.GetUserByUID(ctx, "u_r6_alice")

	// Helper to get a fresh pending_token via password login.
	issuePending := func() string {
		rec := doReq(t, h, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
			"username": aliceUser.Username,
			"password": "MemberPass123!",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 SESSION_PASSWORD_NEEDED, got %d %s", rec.Code, rec.Body.String())
		}
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		tok, _ := m["pending_token"].(string)
		if tok == "" {
			t.Fatalf("missing pending_token: %+v", m)
		}
		return tok
	}

	// 1. One-time consume: valid pending_token works once, replay returns 401 AUTH_TOKEN_EXPIRED.
	pt1 := issuePending()
	v1 := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pt1,
		"password":      "R31Password!@#",
	})
	if v1.Code != http.StatusOK {
		t.Fatalf("expected 200 on first 2FA verify, got %d %s", v1.Code, v1.Body.String())
	}
	v1Replay := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pt1,
		"password":      "R31Password!@#",
	})
	if v1Replay.Code != http.StatusUnauthorized || !strings.Contains(v1Replay.Body.String(), "AUTH_TOKEN_EXPIRED") {
		t.Fatalf("SRV-R31-04 REGRESSION: replayed pending_token MUST return 401 AUTH_TOKEN_EXPIRED, got %d %s", v1Replay.Code, v1Replay.Body.String())
	}

	// 2. Unconfirmed session calling POST /api/v1/account/2fa {check_only: true} MUST return 403!
	var v1Body map[string]any
	_ = json.Unmarshal(v1.Body.Bytes(), &v1Body)
	newDevTok, _ := v1Body["token"].(string)
	if newDevTok == "" {
		t.Fatalf("expected token from new device login")
	}
	// Mark new session explicitly unconfirmed to test guard deterministically.
	testedUnconfirmed := false
	if sessions, err := st.ListSessions(ctx, aliceUser.UID); err == nil {
		for _, sItem := range sessions {
			if sItem.SessionID != "" && sItem.Unconfirmed {
				testedUnconfirmed = true
				chkUnconf := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", newDevTok, map[string]any{
					"current_password": "R31Password!@#",
					"check_only":       true,
				})
				if chkUnconf.Code != http.StatusForbidden {
					t.Fatalf("SRV-R31-04 REGRESSION: unconfirmed session check_only MUST return 403, got %d %s", chkUnconf.Code, chkUnconf.Body.String())
				}
				break
			}
		}
	}
	if !testedUnconfirmed {
		t.Fatalf("SRV-R31-04 TEST GUARD: expected at least one unconfirmed session for Alice so check_only 403 guard is verified non-vacuously")
	}

	// 3. Issue pending_token, then disable 2FA -> old pending_token MUST return 401 AUTH_TOKEN_EXPIRED (NEVER passwordless JWT!).
	pt2 := issuePending()
	if disRec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "R31Password!@#",
		"disable":          true,
	}); disRec.Code != http.StatusOK {
		t.Fatalf("disable 2FA failed: %d %s", disRec.Code, disRec.Body.String())
	}
	vDisabled := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pt2,
		"password":      "",
	})
	if vDisabled.Code != http.StatusUnauthorized || !strings.Contains(vDisabled.Body.String(), "AUTH_TOKEN_EXPIRED") {
		t.Fatalf("SRV-R31-04 REGRESSION: pending_token after 2FA disable MUST return 401 AUTH_TOKEN_EXPIRED, got %d %s", vDisabled.Code, vDisabled.Body.String())
	}

	// 4. Re-enable 2FA and verify 5 failures invalidate nonce AND trigger per-UID 429 FLOOD_WAIT_300!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"new_password": "R31Password2!@#",
		"hint":         "r31-hint-2",
	}); rec.Code != http.StatusOK {
		t.Fatalf("re-enable 2FA failed: %d %s", rec.Code, rec.Body.String())
	}
	pt3 := issuePending()
	for i := 0; i < 5; i++ {
		bad := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
			"pending_token": pt3,
			"password":      fmt.Sprintf("WrongPass_%d", i),
		})
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: expected 400 PASSWORD_HASH_INVALID, got %d %s", i+1, bad.Code, bad.Body.String())
		}
	}
	// Old nonce pt3 is now invalidated (401 AUTH_TOKEN_EXPIRED) even with right password!
	after5Old := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pt3,
		"password":      "R31Password2!@#",
	})
	if after5Old.Code != http.StatusUnauthorized || !strings.Contains(after5Old.Body.String(), "AUTH_TOKEN_EXPIRED") {
		t.Fatalf("SRV-R31-04 REGRESSION: nonce after 5 fails MUST return 401 AUTH_TOKEN_EXPIRED, got %d %s", after5Old.Code, after5Old.Body.String())
	}
	// Fresh nonce pt4 is blocked by per-UID 5-fail/5-min rate limit (429 FLOOD_WAIT_300)!
	pt4 := issuePending()
	after5Fresh := doReq(t, h, http.MethodPost, "/api/v1/auth/2fa/verify", "", map[string]any{
		"pending_token": pt4,
		"password":      "R31Password2!@#",
	})
	if after5Fresh.Code != http.StatusTooManyRequests || !strings.Contains(after5Fresh.Body.String(), "FLOOD_WAIT_300") {
		t.Fatalf("SRV-R31-04 REGRESSION: per-UID 2FA rate limit MUST return 429 FLOOD_WAIT_300, got %d %s", after5Fresh.Code, after5Fresh.Body.String())
	}
	// Shared rate limit also protects POST /api/v1/account/2fa check_only!
	chkFlood := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", aliceTok, map[string]any{
		"current_password": "R31Password2!@#",
		"check_only":       true,
	})
	if chkFlood.Code != http.StatusTooManyRequests {
		t.Fatalf("SRV-R31-04 REGRESSION: check_only MUST share per-UID 429 rate limit, got %d %s", chkFlood.Code, chkFlood.Body.String())
	}
}

func TestRound31_SRV05_ChannelPrefsThemeIDORAnd1v1BidirectionalSync(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Seed outsider Carol.
	carol := &models.User{UID: "u_r31_t_carol", Username: "r31_t_carol", Nickname: "CarolT", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, carol)
	carolTok := mustIssueConfirmedToken(t, srv, st, carol)

	grp := &models.Group{
		GroupID:    "g_r31_theme",
		Name:       "Theme Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	// 1. Non-member Carol -> 403.
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", carolTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": models.ChannelTypeGroup, "theme_emoticon": "🔥",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-05 REGRESSION: non-member group theme MUST return 403, got %d %s", rec.Code, rec.Body.String())
	}
	// 2. Ordinary group member Bob (no change_info right) -> 403.
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": models.ChannelTypeGroup, "theme_emoticon": "🔥",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-05 REGRESSION: non-admin member group theme MUST return 403, got %d %s", rec.Code, rec.Body.String())
	}
	// 3. System user sys_777000 AND raw 777000 -> 403 (even when allow_stranger_dm=true).
	sysCfg, _ := st.GetSettings(ctx)
	prevStrangerDM := sysCfg.Features.AllowStrangerDM
	sysCfg.Features.AllowStrangerDM = true
	_ = st.UpdateSettings(ctx, sysCfg)
	for _, sysTarget := range []string{models.SystemServiceUID, "777000"} {
		if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
			"channel_id": sysTarget, "channel_type": models.ChannelTypePerson, "theme_emoticon": "🔥",
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-R31-05 REGRESSION: system user %q theme MUST return 403, got %d %s", sysTarget, rec.Code, rec.Body.String())
		}
	}
	sysCfg.Features.AllowStrangerDM = prevStrangerDM
	_ = st.UpdateSettings(ctx, sysCfg)
	// 4. Owner Alice on group -> 200 and persists Group.ThemeEmoticon.
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": models.ChannelTypeGroup, "theme_emoticon": "🌟",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for owner group theme, got %d %s", rec.Code, rec.Body.String())
	}
	if gAfter, _ := st.GetGroup(ctx, grp.GroupID); gAfter == nil || gAfter.ThemeEmoticon != "🌟" {
		t.Fatalf("expected persisted Group.ThemeEmoticon=🌟, got %+v", gAfter)
	}
	// 5. Blocked 1v1 DM -> 403.
	_ = st.BlockUser(ctx, "u_r6_bob", "u_r6_alice")
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": models.ChannelTypePerson, "theme_emoticon": "❄️",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SRV-R31-05 REGRESSION: blocked 1v1 DM theme MUST return 403, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UnblockUser(ctx, "u_r6_bob", "u_r6_alice")
	// 6. Friends 1v1 DM -> 200 AND bidirectionally syncs peer Bob's ChannelPref.ThemeEmoticon!
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")
	if rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": models.ChannelTypePerson, "theme_emoticon": "🌊",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for 1v1 DM theme, got %d %s", rec.Code, rec.Body.String())
	}
	alicePref, okA, _ := st.GetChannelPref(ctx, "u_r6_alice", "u_r6_bob", models.ChannelTypePerson)
	bobPref, okB, _ := st.GetChannelPref(ctx, "u_r6_bob", "u_r6_alice", models.ChannelTypePerson)
	if !okA || alicePref.ThemeEmoticon != "🌊" || !okB || bobPref.ThemeEmoticon != "🌊" {
		t.Fatalf("SRV-R31-05 REGRESSION: expected bidirectional 1v1 theme sync=🌊, alice=%+v(%v) bob=%+v(%v)", alicePref, okA, bobPref, okB)
	}
}

func TestRound31_SRV06_DepartedOwner7DayGracePeriodREST(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	grp := &models.Group{
		GroupID:    "g_r31_grace",
		Name:       "Grace Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	// Alice leaves -> enters 7-day grace period (OwnerUID still u_r6_alice, PendingCreatorUID=u_r6_bob).
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_alice", aliceTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("owner leave failed: %d %s", rec.Code, rec.Body.String())
	}
	gLeft, _ := st.GetGroup(ctx, grp.GroupID)
	if gLeft == nil || gLeft.OwnerUID != "u_r6_alice" || gLeft.PendingCreatorUID != "u_r6_bob" || gLeft.IsActiveOwner("u_r6_alice") {
		t.Fatalf("expected 7-day pending state, got %+v", gLeft)
	}

	// Departed owner MUST get 403 on ALL privileged endpoints!
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   map[string]any
	}{
		{"set_admin", http.MethodPut, "/api/v1/groups/" + grp.GroupID + "/admins/u_r6_bob", map[string]any{"role": "admin"}},
		{"transfer_owner", http.MethodPost, "/api/v1/groups/" + grp.GroupID + "/transfer-owner", map[string]any{"new_owner_uid": "u_r6_bob"}},
		{"delete_group", http.MethodDelete, "/api/v1/groups/" + grp.GroupID, nil},
		{"reset_invite", http.MethodPost, "/api/v1/groups/" + grp.GroupID + "/invite/reset", nil},
		{"update_settings", http.MethodPatch, "/api/v1/groups/" + grp.GroupID + "/settings", map[string]any{"name": "Hijacked"}},
		{"put_welcome", http.MethodPut, "/api/v1/groups/" + grp.GroupID + "/welcome-messages", map[string]any{"text": "Hijacked"}},
	} {
		rec := doReq(t, h, tc.method, tc.path, aliceTok, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SRV-R31-06 [%s]: departed owner MUST get 403 during 7-day grace period, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// attachGroupViewerRights MUST NOT report MyRole="owner" for departed owner.
	cp := *gLeft
	srv.attachGroupViewerRights(ctx, &cp, "u_r6_alice")
	if cp.MyRole == "owner" || len(cp.MyAdminRights) > 0 {
		t.Fatalf("SRV-R31-06 REGRESSION: attachGroupViewerRights granted owner rights to departed owner: role=%q rights=%+v", cp.MyRole, cp.MyAdminRights)
	}

	// Rejoin cancels PendingCreatorUID and restores active owner authority!
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{"u_r6_alice"})
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"admin_rights": map[string]any{"changeInfo": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected rejoined owner to regain admin management, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound31_SRV07_PrivateAIToneSanitizationSlugAndSharedCompose(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Spin up local OpenAI-compatible mock server so handleAICompose executes end-to-end.
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "Rewritten cleanly without leaking prompt."}},
			},
		})
	}))
	defer mockAI.Close()
	srv.allowLocalProxyTargetsForTest.Store(true)
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowAITools = true
	settings.AIAPIURL = mockAI.URL + "/v1/chat/completions"
	settings.AIAPIKey = "sk-r31-test-key"
	settings.AIModel = "r31-test-model"
	settings.AIDailyLimit = 50
	_ = st.UpdateSettings(ctx, settings)

	// Alice creates a private tone with display_author=false and secret prompt.
	createRec := doReq(t, h, http.MethodPost, "/api/v1/ai/tones", aliceTok, map[string]any{
		"title":          "Hidden Author Tone",
		"prompt":         "TOP_SECRET_CUSTOM_PROMPT_XYZ",
		"display_author": false,
	})
	if createRec.Code != http.StatusCreated && createRec.Code != http.StatusOK {
		t.Fatalf("create tone failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	idStr := strconv.FormatInt(created.Tone.ID, 10)
	slug := created.Tone.Slug

	// 1. Numeric ID save/example/compose by non-owner Bob (unsaved) MUST return 404!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+idStr, bobTok, map[string]any{"save": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("SRV-R31-07: numeric ID save must return 404, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/ai/tones/"+idStr+"/example?num=0", bobTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("SRV-R31-07: unsaved numeric ID example must return 404, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", bobTok, map[string]any{
		"text": "Hello", "tone": map[string]any{"type": "custom", "id": created.Tone.ID},
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("SRV-R31-07: unsaved numeric ID compose must return 404, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. GET /api/v1/ai/tones?slug=<slug> by Bob returns sanitized tone (Prompt=="" AND OwnerUID=="" since !DisplayAuthor).
	slugLookup := doReq(t, h, http.MethodGet, "/api/v1/ai/tones?slug="+slug, bobTok, nil)
	if slugLookup.Code != http.StatusOK {
		t.Fatalf("slug lookup failed: %d %s", slugLookup.Code, slugLookup.Body.String())
	}
	if strings.Contains(slugLookup.Body.String(), "TOP_SECRET_CUSTOM_PROMPT_XYZ") || strings.Contains(slugLookup.Body.String(), "u_r6_alice") {
		t.Fatalf("SRV-R31-07 REGRESSION: slug lookup leaked Prompt or hidden OwnerUID: %s", slugLookup.Body.String())
	}

	// 3. Slug save succeeds with sanitized tone (Prompt=="" AND OwnerUID=="").
	slugSave := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+slug, bobTok, map[string]any{"save": true})
	if slugSave.Code != http.StatusOK {
		t.Fatalf("slug save failed: %d %s", slugSave.Code, slugSave.Body.String())
	}
	if strings.Contains(slugSave.Body.String(), "TOP_SECRET_CUSTOM_PROMPT_XYZ") || strings.Contains(slugSave.Body.String(), "u_r6_alice") {
		t.Fatalf("SRV-R31-07 REGRESSION: save response leaked Prompt or hidden OwnerUID: %s", slugSave.Body.String())
	}

	// 4. Shared compose (by slug & by saved ID) and example (by slug & by saved ID) succeed WITHOUT leaking Prompt!
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   map[string]any
	}{
		{"example_slug", http.MethodGet, "/api/v1/ai/tones/" + slug + "/example?num=0", nil},
		{"example_saved_id", http.MethodGet, "/api/v1/ai/tones/" + idStr + "/example?num=1", nil},
		{"compose_slug", http.MethodPost, "/api/v1/ai/compose", map[string]any{"text": "Hello team", "tone": map[string]any{"type": "slug", "slug": slug}}},
		{"compose_saved_id", http.MethodPost, "/api/v1/ai/compose", map[string]any{"text": "Hello team", "tone": map[string]any{"type": "custom", "id": created.Tone.ID}}},
	} {
		rec := doReq(t, h, tc.method, tc.path, bobTok, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("SRV-R31-07 [%s]: expected 200, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "TOP_SECRET_CUSTOM_PROMPT_XYZ") {
			t.Fatalf("SRV-R31-07 [%s]: leaked Prompt in response: %s", tc.name, rec.Body.String())
		}
	}

	// 5. Unsave by numeric ID works while saved, then returns 404 once unsaved.
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+idStr, bobTok, map[string]any{"unsave": true}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 unsaving already-saved tone by ID, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+idStr, bobTok, map[string]any{"unsave": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 unsaving non-saved tone by numeric ID, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound31_WebCompanions_AdminRights_AIStyle_Sessions_SavedDialogPin(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Enable AI tools for ai_style dialog hydration check.
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, settings)

	// ---- WEB-R31-02: handleSetGroupAdmin camelCase normalization + rank fallback + anyTrue role ----
	grp := &models.Group{
		GroupID:    "g_r31_admin",
		Name:       "Admin Rights Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	promoteRec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"admin_rights": map[string]bool{
			"changeInfo":            true,
			"deleteMessages":        true,
			"manageWelcomeMessages": true,
			"banUsers":              false,
		},
		"rank": "架构师",
	})
	if promoteRec.Code != http.StatusOK {
		t.Fatalf("WEB-R31-02 promote failed: %d %s", promoteRec.Code, promoteRec.Body.String())
	}
	bobInfo, err := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob")
	if err != nil || bobInfo == nil {
		t.Fatalf("GetGroupMemberInfo: %v", err)
	}
	if bobInfo.Role != "admin" || bobInfo.CustomTitle != "架构师" ||
		!bobInfo.AdminRights["change_info"] || !bobInfo.AdminRights["delete_messages"] || !bobInfo.AdminRights["manage_welcome_messages"] ||
		bobInfo.AdminRights["ban_users"] {
		t.Fatalf("WEB-R31-02 REGRESSION: unexpected normalized admin info: %+v", bobInfo)
	}
	// Promoted admin Bob now passes real server change_info check (no 403!).
	if themeRec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": models.ChannelTypeGroup, "theme_emoticon": "🎯",
	}); themeRec.Code != http.StatusOK {
		t.Fatalf("WEB-R31-02 REGRESSION: promoted admin with changeInfo->change_info failed change_info op: %d %s", themeRec.Code, themeRec.Body.String())
	}
	// All-false rights without explicit role demotes to "member".
	demoteRec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"admin_rights": map[string]bool{"changeInfo": false, "deleteMessages": false},
	})
	if demoteRec.Code != http.StatusOK {
		t.Fatalf("demote failed: %d %s", demoteRec.Code, demoteRec.Body.String())
	}
	if bobAfter, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); bobAfter == nil || bobAfter.Role != "member" {
		t.Fatalf("WEB-R31-02 REGRESSION: all-false rights must demote to member, got %+v", bobAfter)
	}

	// ---- WEB-R31-04: /api/v1/dialogs hydrates persisted ai_style ----
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/chat-style", aliceTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"style":        map[string]any{"proofread": true, "emojify": true, "translate_to_lang": "en"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("POST /ai/chat-style failed: %d %s", rec.Code, rec.Body.String())
	}
	dlgRec := doReq(t, h, http.MethodGet, "/api/v1/dialogs", aliceTok, nil)
	if dlgRec.Code != http.StatusOK {
		t.Fatalf("GET /dialogs failed: %d %s", dlgRec.Code, dlgRec.Body.String())
	}
	var dlgBody struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	_ = json.Unmarshal(dlgRec.Body.Bytes(), &dlgBody)
	foundAIStyle := false
	for _, d := range dlgBody.Dialogs {
		if d.ChannelID == grp.GroupID && d.AIStyle != nil && d.AIStyle["proofread"] == true && d.AIStyle["translate_to_lang"] == "en" {
			foundAIStyle = true
			break
		}
	}
	if !foundAIStyle {
		t.Fatalf("WEB-R31-04 REGRESSION: GET /api/v1/dialogs did not hydrate ai_style for %s: %s", grp.GroupID, dlgRec.Body.String())
	}

	// ---- WEB-R31-07 + SRV-R31-14: sessions ttl_days + persisted calls_enabled/secret_chats_enabled ----
	if rec := doReq(t, h, http.MethodPut, "/api/v1/account/sessions/ttl", aliceTok, map[string]any{"ttl_days": 90}); rec.Code != http.StatusOK {
		t.Fatalf("PUT /account/sessions/ttl failed: %d %s", rec.Code, rec.Body.String())
	}
	sessList0 := doReq(t, h, http.MethodGet, "/api/v1/account/sessions", aliceTok, nil)
	var sl0 struct {
		CurrentSessionID string `json:"current_session_id"`
		TTLDays          int    `json:"ttl_days"`
		Sessions         []struct {
			SessionID          string `json:"session_id"`
			CallsEnabled       bool   `json:"calls_enabled"`
			SecretChatsEnabled bool   `json:"secret_chats_enabled"`
		} `json:"sessions"`
	}
	_ = json.Unmarshal(sessList0.Body.Bytes(), &sl0)
	if sl0.TTLDays != 90 || sl0.CurrentSessionID == "" {
		t.Fatalf("WEB-R31-07 REGRESSION: expected ttl_days=90 and current_session_id, got %+v", sl0)
	}
	// Patch calls_enabled=false, then separately patch secret_chats_enabled=false (must preserve calls_enabled=false!).
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/account/sessions/"+sl0.CurrentSessionID, aliceTok, map[string]any{"calls_enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("PATCH session calls_enabled failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/account/sessions/"+sl0.CurrentSessionID, aliceTok, map[string]any{"secret_chats_enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("PATCH session secret_chats_enabled failed: %d %s", rec.Code, rec.Body.String())
	}
	sessList1 := doReq(t, h, http.MethodGet, "/api/v1/account/sessions", aliceTok, nil)
	var sl1 struct {
		TTLDays  int `json:"ttl_days"`
		Sessions []struct {
			SessionID          string `json:"session_id"`
			CallsEnabled       bool   `json:"calls_enabled"`
			SecretChatsEnabled bool   `json:"secret_chats_enabled"`
		} `json:"sessions"`
	}
	_ = json.Unmarshal(sessList1.Body.Bytes(), &sl1)
	matchedSess := false
	for _, sItem := range sl1.Sessions {
		if sItem.SessionID == sl0.CurrentSessionID {
			matchedSess = true
			if sItem.CallsEnabled || sItem.SecretChatsEnabled {
				t.Fatalf("SRV-R31-14 REGRESSION: expected persisted calls_enabled=false & secret_chats_enabled=false, got %+v", sItem)
			}
		}
	}
	if !matchedSess || sl1.TTLDays != 90 {
		t.Fatalf("SRV-R31-14/WEB-R31-07 REGRESSION: session not found or wrong ttl_days: %+v", sl1)
	}

	// ---- WEB-R31-09: Cross-protocol Saved Dialog pin/unpin (MTProto c:<gid> <-> REST g:<gid>) ----
	selfKey := auditChannelKey("u_r6_alice", "u_r6_alice", models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r31_saved_grp",
		ChannelID:   selfKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r6_alice",
		MsgType:     models.MsgTypeText,
		PayloadJSON: fmt.Sprintf(`{"type":1,"text":"saved from grp","fwd_from_channel_id":%q}`, grp.GroupID),
		CreatedAt:   time.Now().UTC(),
	})
	// Simulate MTProto pinning via "c:<gid>".
	_ = st.SetSavedDialogPinned(ctx, "u_r6_alice", "c:"+grp.GroupID, true)
	savedResp1 := doReq(t, h, http.MethodGet, "/api/v1/saved/dialogs", aliceTok, nil)
	if savedResp1.Code != http.StatusOK || !strings.Contains(savedResp1.Body.String(), `"is_pinned":true`) {
		t.Fatalf("WEB-R31-09 REGRESSION: REST GET /saved/dialogs must recognize MTProto c:<gid> pin: %d %s", savedResp1.Code, savedResp1.Body.String())
	}
	// REST unpin via "g:<gid>" MUST remove "c:<gid>" cleanly!
	unpinRec := doReq(t, h, http.MethodPost, "/api/v1/saved/dialogs/g:"+grp.GroupID+"/pin", aliceTok, map[string]any{"pinned": false})
	if unpinRec.Code != http.StatusOK {
		t.Fatalf("REST unpin saved dialog failed: %d %s", unpinRec.Code, unpinRec.Body.String())
	}
	pinsAfter, _ := st.ListPinnedSavedDialogs(ctx, "u_r6_alice")
	if len(pinsAfter) != 0 {
		t.Fatalf("WEB-R31-09 REGRESSION: REST unpin g:<gid> left stale MTProto pin keys: %+v", pinsAfter)
	}
}

func mustIssueConfirmedToken(t *testing.T, srv *Server, st store.Store, u *models.User) string {
	t.Helper()
	sid := "sess_r31_" + u.UID
	_ = st.CreateSession(context.Background(), &models.UserSession{
		SessionID:   sid,
		UID:         u.UID,
		DeviceName:  "TestDevice",
		Platform:    "web",
		Unconfirmed: false,
	})
	tok, err := srv.signJWTWithSession(u, sid)
	if err != nil {
		t.Fatalf("signJWTWithSession: %v", err)
	}
	return tok
}

func buildNestedMediaJSONStr(layers int, inner map[string]any) string {
	b, _ := json.Marshal(inner)
	cur := string(b)
	for i := 0; i < layers; i++ {
		wrap, _ := json.Marshal(map[string]any{"media_json": cur})
		cur = string(wrap)
	}
	return cur
}

func buildNestedMediaObj(layers int, inner map[string]any) map[string]any {
	cur := inner
	for i := 0; i < layers; i++ {
		cur = map[string]any{"media": cur}
	}
	return cur
}

func TestRound31_R2_P0_NestedMediaDepthCapProtectedDownloadAndToneOracle(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Alice owns an open group; Bob owns a ProtectContent=true group (with Alice as member).
	aliceGrp := &models.Group{
		GroupID: "g_r31_r2_alice", Name: "Alice Open", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
	}
	bobProtGrp := &models.Group{
		GroupID: "g_r31_r2_bob_prot", Name: "Bob Protected", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_bob", MemberUIDs: []string{"u_r6_bob", "u_r6_alice"},
		ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, aliceGrp)
	_ = st.CreateGroup(ctx, bobProtGrp)

	seedDiskFile := func(fid, uploader, content string) {
		if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, fid+".jpg"), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", fid, err)
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: int64(len(content)), StorageKey: fid + ".jpg",
		})
	}
	seedDiskFile("mf_r31_r2_bob_priv", "u_r6_bob", "BOB_PRIVATE_SECRET")
	seedDiskFile("mf_r31_r2_prot_msg", "u_r6_bob", "BOB_PROTECTED_MSG_SECRET")
	seedDiskFile("mf_r31_r2_prot_welcome", "u_r6_bob", "BOB_PROTECTED_WELCOME_SECRET")
	seedDiskFile("mf_r31_r2_prot_poll", "u_r6_bob", "BOB_PROTECTED_POLL_SECRET")
	seedDiskFile("mf_r31_r2_alice_own", "u_r6_alice", "ALICE_OWN_OK")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r31_r2_prot", ChannelID: bobProtGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r31_r2_prot_msg"}`, CreatedAt: time.Now().UTC(),
	})

	// Seed an open poll in Alice's group for testing POST /api/v1/polls/{id}/answers.
	openPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "R2 Nest Poll", "options": []string{"OptA", "OptB"}, "open_answers": true,
	})
	if openPollRec.Code != http.StatusCreated && openPollRec.Code != http.StatusOK {
		t.Fatalf("create open poll failed: %d %s", openPollRec.Code, openPollRec.Body.String())
	}
	var openPollResp struct {
		Poll struct {
			PollID string `json:"poll_id"`
		} `json:"poll"`
	}
	_ = json.Unmarshal(openPollRec.Body.Bytes(), &openPollResp)

	// Test BOTH 5-layer and 10-layer nested media_json AND media payloads wrapping victim private OR ProtectContent=true file.
	targets := []struct {
		name   string
		fileID string
	}{
		{"victim_private", "mf_r31_r2_bob_priv"},
		{"protected_group", "mf_r31_r2_prot_msg"},
	}
	for _, tgt := range targets {
		for _, layers := range []int{5, 10} {
			mj := buildNestedMediaJSONStr(layers, map[string]any{"file_id": tgt.fileID})
			mo := buildNestedMediaObj(layers, map[string]any{"file_id": tgt.fileID})

			// 1. PUT /api/v1/groups/{gid}/welcome-messages (nested media_json & nested media object)
			w1 := doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, map[string]any{
				"text": "welcome", "payload": map[string]any{"media_json": mj},
			})
			if w1.Code != http.StatusBadRequest && w1.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION welcome media_json (%s, %d layers) accepted: %d %s", tgt.name, layers, w1.Code, w1.Body.String())
			}
			if layers == 10 && w1.Code != http.StatusBadRequest {
				t.Fatalf("P0-1 REGRESSION welcome 10-layer media_json must fail closed with 400, got %d %s", w1.Code, w1.Body.String())
			}
			w2 := doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, map[string]any{
				"text": "welcome", "payload": mo,
			})
			if w2.Code != http.StatusBadRequest && w2.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION welcome media obj (%s, %d layers) accepted: %d %s", tgt.name, layers, w2.Code, w2.Body.String())
			}
			if layers == 10 && w2.Code != http.StatusBadRequest {
				t.Fatalf("P0-1 REGRESSION welcome 10-layer media obj must fail closed with 400, got %d %s", w2.Code, w2.Body.String())
			}

			// 2. POST /api/v1/polls (option_meta_json with nested media_json & nested media obj)
			metaMJ, _ := json.Marshal(map[string]any{"0": map[string]any{"media_json": mj}})
			p1 := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
				"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
				"question": "Q", "options": []string{"A", "B"}, "option_meta_json": string(metaMJ),
			})
			if p1.Code != http.StatusBadRequest && p1.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION POST /polls media_json (%s, %d layers) accepted: %d %s", tgt.name, layers, p1.Code, p1.Body.String())
			}
			if layers == 10 && p1.Code != http.StatusBadRequest {
				t.Fatalf("P0-1 REGRESSION POST /polls 10-layer must return 400, got %d %s", p1.Code, p1.Body.String())
			}
			metaMO, _ := json.Marshal(map[string]any{"0": mo})
			p2 := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
				"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
				"question": "Q2", "options": []string{"A", "B"}, "option_meta_json": string(metaMO),
			})
			if p2.Code != http.StatusBadRequest && p2.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION POST /polls media obj (%s, %d layers) accepted: %d %s", tgt.name, layers, p2.Code, p2.Body.String())
			}

			// 3. POST /api/v1/polls/{id}/answers (media_json)
			a1 := doReq(t, h, http.MethodPost, "/api/v1/polls/"+openPollResp.Poll.PollID+"/answers", aliceTok, map[string]any{
				"text": "Ans", "media_json": mj,
			})
			if a1.Code != http.StatusBadRequest && a1.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION POST /polls/{id}/answers (%s, %d layers) accepted: %d %s", tgt.name, layers, a1.Code, a1.Body.String())
			}
			if layers == 10 && a1.Code != http.StatusBadRequest {
				t.Fatalf("P0-1 REGRESSION POST /polls/{id}/answers 10-layer must return 400, got %d %s", a1.Code, a1.Body.String())
			}

			// 4. POST /api/v1/scheduled (payload.poll.options[0].media_json)
			s1 := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
				"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
				"send_at": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				"payload": map[string]any{
					"type": models.MsgTypePoll,
					"poll": map[string]any{
						"question": "Sched Poll",
						"options": []map[string]any{
							{"index": 0, "text": "Opt0", "media_json": mj},
							{"index": 1, "text": "Opt1"},
						},
					},
				},
			})
			if s1.Code != http.StatusBadRequest && s1.Code != http.StatusForbidden {
				t.Fatalf("P0-1 REGRESSION POST /scheduled inline poll (%s, %d layers) accepted: %d %s", tgt.name, layers, s1.Code, s1.Body.String())
			}
			if layers == 10 && s1.Code != http.StatusBadRequest {
				t.Fatalf("P0-1 REGRESSION POST /scheduled 10-layer must return 400, got %d %s", s1.Code, s1.Body.String())
			}
		}
	}

	// Even Alice's OWN file wrapped in 10 layers must fail closed with 400!
	own10 := buildNestedMediaJSONStr(10, map[string]any{"file_id": "mf_r31_r2_alice_own"})
	if wOwn := doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"text": "deep own", "payload": map[string]any{"media_json": own10},
	}); wOwn.Code != http.StatusBadRequest {
		t.Fatalf("P0-1 REGRESSION: 10-layer nested own file must still fail closed with 400, got %d %s", wOwn.Code, wOwn.Body.String())
	}
	// Verify Alice still cannot access Bob's private file or download protected file.
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", "mf_r31_r2_bob_priv"); ok {
		t.Fatalf("P0-1 REGRESSION: Alice gained CanUserAccessMediaFile for Bob's private file!")
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, "u_r6_alice", "mf_r31_r2_prot_msg"); !prot {
		t.Fatalf("P0-1 REGRESSION: ProtectContent was laundered to false for mf_r31_r2_prot_msg!")
	}

	// ---- P2-1: Anonymous signed ?download=1 on protected-group welcome & poll media MUST return 403! ----
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+bobProtGrp.GroupID+"/welcome-messages", bobTok, map[string]any{
		"text": "Protected welcome", "payload": map[string]any{"media": map[string]any{"file_id": "mf_r31_r2_prot_welcome"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("Bob set protected welcome failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": bobProtGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Protected Poll", "options": []string{"X", "Y"},
		"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r31_r2_prot_poll\"}"}}`,
	}); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("Bob create protected poll failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, fid := range []string{"mf_r31_r2_prot_welcome", "mf_r31_r2_prot_poll"} {
		signedURL := srv.SignMediaURL(fid, "")
		sep := "?"
		if strings.Contains(signedURL, "?") {
			sep = "&"
		}
		req := httptest.NewRequest(http.MethodGet, signedURL+sep+"download=1", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("SRV-R31-08 P2-1 REGRESSION: anonymous signed ?download=1 on protected %s must return 403, got %d %s", fid, rr.Code, rr.Body.String())
		}
	}

	// ---- P2-3: Malformed JSON to PATCH /api/v1/ai/tones/{id} returns 400 regardless of ID existence ----
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, settings)
	createTone := doReq(t, h, http.MethodPost, "/api/v1/ai/tones", bobTok, map[string]any{
		"title": "OracleCheck", "prompt": "Secret prompt", "display_author": false,
	})
	if createTone.Code != http.StatusCreated && createTone.Code != http.StatusOK {
		t.Fatalf("create tone failed: %d %s", createTone.Code, createTone.Body.String())
	}
	var ctResp struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(createTone.Body.Bytes(), &ctResp)
	for _, idStr := range []string{strconv.FormatInt(ctResp.Tone.ID, 10), "9999999"} {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/ai/tones/"+idStr, strings.NewReader("{bad-json"))
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("SRV-R31-07 P2-3 REGRESSION: malformed JSON on tone %s must return 400 (no 400-vs-404 oracle), got %d %s", idStr, rr.Code, rr.Body.String())
		}
	}
}

func TestRound31_R2_P1_Concurrent2FABruteForceTOCTOUClosed(t *testing.T) {
	srv, st, _, _, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	mk2FAUser := func(uid, username, loginPass, twoFAPass string) (string, func() string) {
		hash, _ := bcrypt.GenerateFromPassword([]byte(loginPass), bcrypt.MinCost)
		u := &models.User{
			UID: uid, Username: username, PasswordHash: string(hash),
			Nickname: username, Role: "member", Status: "active",
		}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", uid, err)
		}
		tok := mustIssueConfirmedToken(t, srv, st, u)
		if rec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", tok, map[string]any{
			"new_password": twoFAPass, "hint": "conc-hint",
		}); rec.Code != http.StatusOK {
			t.Fatalf("enable 2FA for %s failed: %d %s", uid, rec.Code, rec.Body.String())
		}
		issuePending := func() string {
			// Directly sign pending token to avoid authLimiter IP throttling across 12 fresh nonces.
			pt, err := srv.signPending2FAToken(pending2FAPayload{
				UID:        uid,
				DeviceFlag: 1,
				DeviceName: "ConcTest",
				Platform:   "web",
			})
			if err != nil {
				t.Fatalf("signPending2FAToken: %v", err)
			}
			return pt
		}
		return tok, issuePending
	}

	// 1. 12 concurrent wrong passwords against /api/v1/auth/2fa/verify (same nonce):
	// <= 5 execute PBKDF2 / return 400, remaining >= 7 immediately return 401/429.
	_, issue1 := mk2FAUser("u_r31_c1", "conc_u1", "Pass1234!", "TwoFA_C1_!@#")
	pt1 := issue1()
	{
		const N = 12
		start := make(chan struct{})
		var wg sync.WaitGroup
		var c400, c401, c429, cOther atomic.Int32
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				body, _ := json.Marshal(map[string]any{
					"pending_token": pt1,
					"password":      fmt.Sprintf("WrongPass_%d", idx),
				})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/2fa/verify", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = fmt.Sprintf("127.0.0.1:%d", 31000+idx)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				switch rr.Code {
				case http.StatusBadRequest:
					c400.Add(1)
				case http.StatusUnauthorized:
					c401.Add(1)
				case http.StatusTooManyRequests:
					c429.Add(1)
				default:
					cOther.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if cOther.Load() != 0 || c400.Load() > 5 || c401.Load()+c429.Load() < 7 {
			t.Fatalf("SRV-R31-04 P1-1 REGRESSION (verify same-nonce): got 400=%d 401=%d 429=%d other=%d (want 400<=5, 401+429>=7)",
				c400.Load(), c401.Load(), c429.Load(), cOther.Load())
		}
	}

	// 2. 12 concurrent wrong passwords against /api/v1/auth/2fa/verify (12 distinct fresh nonces, same UID):
	// <= 5 return 400, >= 7 return 429 FLOOD_WAIT_300!
	_, issue2 := mk2FAUser("u_r31_c2", "conc_u2", "Pass1234!", "TwoFA_C2_!@#")
	nonces2 := make([]string, 12)
	for i := range nonces2 {
		nonces2[i] = issue2()
	}
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		var c400, c429, cOther atomic.Int32
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				body, _ := json.Marshal(map[string]any{
					"pending_token": nonces2[idx],
					"password":      fmt.Sprintf("WrongDistinct_%d", idx),
				})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/2fa/verify", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = fmt.Sprintf("127.0.0.1:%d", 32000+idx)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				switch rr.Code {
				case http.StatusBadRequest:
					c400.Add(1)
				case http.StatusTooManyRequests:
					c429.Add(1)
				default:
					cOther.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if cOther.Load() != 0 || c400.Load() > 5 || c429.Load() < 7 {
			t.Fatalf("SRV-R31-04 P1-1 REGRESSION (verify multi-nonce UID rate): got 400=%d 429=%d other=%d (want 400<=5, 429>=7)",
				c400.Load(), c429.Load(), cOther.Load())
		}
	}

	// 3. 12 concurrent wrong passwords against /api/v1/account/2fa {check_only: true}:
	// <= 5 return 400, >= 7 immediately return 429 FLOOD_WAIT_300!
	tok3, _ := mk2FAUser("u_r31_c3", "conc_u3", "Pass1234!", "TwoFA_C3_!@#")
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		var c400, c429, cOther atomic.Int32
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				body, _ := json.Marshal(map[string]any{
					"current_password": fmt.Sprintf("WrongCheckOnly_%d", idx),
					"check_only":       true,
				})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/account/2fa", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+tok3)
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = fmt.Sprintf("127.0.0.1:%d", 33000+idx)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				switch rr.Code {
				case http.StatusBadRequest:
					c400.Add(1)
				case http.StatusTooManyRequests:
					c429.Add(1)
				default:
					cOther.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if cOther.Load() != 0 || c400.Load() > 5 || c429.Load() < 7 {
			t.Fatalf("SRV-R31-04 P1-1 REGRESSION (account/2fa check_only): got 400=%d 429=%d other=%d (want 400<=5, 429>=7)",
				c400.Load(), c429.Load(), cOther.Load())
		}
	}

	// 4. 16 concurrent VALID pending_token + valid password calls MUST still yield strictly 1x 200 + 15x 401!
	_, issue4 := mk2FAUser("u_r31_c4", "conc_u4", "Pass1234!", "TwoFA_C4_!@#")
	pt4 := issue4()
	{
		start := make(chan struct{})
		var wg sync.WaitGroup
		var c200, c401, cOther atomic.Int32
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				body, _ := json.Marshal(map[string]any{
					"pending_token": pt4,
					"password":      "TwoFA_C4_!@#",
				})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/2fa/verify", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = fmt.Sprintf("127.0.0.1:%d", 34000+idx)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				switch rr.Code {
				case http.StatusOK:
					c200.Add(1)
				case http.StatusUnauthorized:
					c401.Add(1)
				default:
					cOther.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if c200.Load() != 1 || c401.Load() != 15 || cOther.Load() != 0 {
			t.Fatalf("SRV-R31-04 P1-1 REGRESSION (16 concurrent valid verify): want 200=1 401=15 other=0, got 200=%d 401=%d other=%d",
				c200.Load(), c401.Load(), cOther.Load())
		}
	}
}

func TestRound31_R2_P1_EscapedPeerKeyFolderIDAdminTitlePreserveAndDefaultTTL(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Spin up real HTTP server so %3A-encoded request paths travel over real net/http + chi v5!
	ts := httptest.NewServer(h)
	defer ts.Close()
	rawHTTP := func(method, rawPath, token string, body any) (int, string) {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+rawPath, rdr)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", rawPath, err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("Do(%s): %v", rawPath, err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	grp := &models.Group{
		GroupID: "g_r31_esc_1", Name: "Esc Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)

	// ---- P1-CHAL-01: %3A-encoded saved dialog pin/unpin/delete ----
	selfKey := auditChannelKey("u_r6_alice", "u_r6_alice", models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r31_esc_grp", ChannelID: selfKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText,
		PayloadJSON: fmt.Sprintf(`{"type":1,"text":"from grp","fwd_from_channel_id":%q}`, grp.GroupID),
		CreatedAt:   time.Now().UTC(),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r31_esc_usr", ChannelID: selfKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"from bob","fwd_from_uid":"u_r6_bob"}`,
		CreatedAt:   time.Now().UTC(),
	})

	checkPinned := func(wantPeer string, wantPinned bool) {
		t.Helper()
		code, body := rawHTTP(http.MethodGet, "/api/v1/saved/dialogs", aliceTok, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /saved/dialogs failed: %d %s", code, body)
		}
		var resp struct {
			Dialogs []struct {
				PeerKey  string `json:"peer_key"`
				IsPinned bool   `json:"is_pinned"`
			} `json:"dialogs"`
		}
		_ = json.Unmarshal([]byte(body), &resp)
		for _, d := range resp.Dialogs {
			if d.PeerKey == wantPeer {
				if d.IsPinned != wantPinned {
					t.Fatalf("P1-CHAL-01 REGRESSION: peer %s is_pinned=%v, want %v (body=%s)", wantPeer, d.IsPinned, wantPinned, body)
				}
				return
			}
		}
		t.Fatalf("expected peer %s in GET /saved/dialogs, got %s", wantPeer, body)
	}

	// Pin & unpin g%3A<gid>
	if code, body := rawHTTP(http.MethodPost, "/api/v1/saved/dialogs/g%3A"+grp.GroupID+"/pin", aliceTok, map[string]any{"pinned": true}); code != http.StatusOK || !strings.Contains(body, `"g:`+grp.GroupID+`"`) {
		t.Fatalf("P1-CHAL-01 REGRESSION: pin g%%3A failed: %d %s", code, body)
	}
	checkPinned("g:"+grp.GroupID, true)
	if code, body := rawHTTP(http.MethodPost, "/api/v1/saved/dialogs/c%3A"+grp.GroupID+"/pin", aliceTok, map[string]any{"pinned": false}); code != http.StatusOK {
		t.Fatalf("P1-CHAL-01 REGRESSION: unpin c%%3A failed: %d %s", code, body)
	}
	checkPinned("g:"+grp.GroupID, false)

	// Pin & unpin u%3A<uid>
	if code, body := rawHTTP(http.MethodPost, "/api/v1/saved/dialogs/u%3Au_r6_bob/pin", aliceTok, map[string]any{"pinned": true}); code != http.StatusOK {
		t.Fatalf("P1-CHAL-01 REGRESSION: pin u%%3A failed: %d %s", code, body)
	}
	checkPinned("u:u_r6_bob", true)
	if code, body := rawHTTP(http.MethodPost, "/api/v1/saved/dialogs/u%3Au_r6_bob/pin", aliceTok, map[string]any{"pinned": false}); code != http.StatusOK {
		t.Fatalf("P1-CHAL-01 REGRESSION: unpin u%%3A failed: %d %s", code, body)
	}
	checkPinned("u:u_r6_bob", false)

	// Delete saved sub-dialog via DELETE /api/v1/saved/dialogs/g%3A<gid>
	if code, body := rawHTTP(http.MethodDelete, "/api/v1/saved/dialogs/g%3A"+grp.GroupID, aliceTok, nil); code != http.StatusOK || !strings.Contains(body, `"deleted_count":1`) {
		t.Fatalf("P1-CHAL-01 REGRESSION: DELETE g%%3A failed: %d %s", code, body)
	}

	// ---- P2-CHAL-02: %3A-encoded MTProto folderID (mtf%3Au_r6_alice%3A2) ----
	mtfID := "mtf:u_r6_alice:2"
	if err := st.CreateFolder(ctx, &models.Folder{
		ID: mtfID, OwnerUID: "u_r6_alice", Name: "MTProto Folder", ColorHex: "#3390ec", SortOrder: 1,
	}); err != nil {
		t.Fatalf("CreateFolder(mtf): %v", err)
	}
	if code, body := rawHTTP(http.MethodPatch, "/api/v1/folders/mtf%3Au_r6_alice%3A2", aliceTok, map[string]any{"name": "Renamed MTF"}); code != http.StatusOK || !strings.Contains(body, "Renamed MTF") {
		t.Fatalf("P2-CHAL-02 REGRESSION: PATCH /folders/mtf%%3A failed: %d %s", code, body)
	}
	if code, body := rawHTTP(http.MethodPut, "/api/v1/folders/mtf%3Au_r6_alice%3A2/items", aliceTok, map[string]any{
		"items": []map[string]any{{"channel_id": grp.GroupID, "channel_type": models.ChannelTypeGroup}},
	}); code != http.StatusOK {
		t.Fatalf("P2-CHAL-02 REGRESSION: PUT /folders/mtf%%3A/items failed: %d %s", code, body)
	}
	if code, body := rawHTTP(http.MethodDelete, "/api/v1/folders/mtf%3Au_r6_alice%3A2", aliceTok, nil); code != http.StatusOK {
		t.Fatalf("P2-CHAL-02 REGRESSION: DELETE /folders/mtf%%3A failed: %d %s", code, body)
	}

	// ---- P1-CHAL-02: handleSetGroupAdmin preserves CustomTitle when omitted, clears when explicit "" ----
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"change_info": true, "pin_messages": true},
		"custom_title": "技术总监",
	}); rec.Code != http.StatusOK {
		t.Fatalf("promote bob with custom_title failed: %d %s", rec.Code, rec.Body.String())
	}
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); info == nil || info.CustomTitle != "技术总监" {
		t.Fatalf("expected initial custom_title=技术总监, got %+v", info)
	}
	// Omit both custom_title and rank -> MUST preserve "技术总监"!
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"change_info": true, "delete_messages": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("edit bob rights omitting title failed: %d %s", rec.Code, rec.Body.String())
	}
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); info == nil || info.CustomTitle != "技术总监" {
		t.Fatalf("P1-CHAL-02 REGRESSION: omitting custom_title/rank wiped existing title! got %+v", info)
	}
	// Explicit "custom_title": "" -> MUST clear title!
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role":         "admin",
		"admin_rights": map[string]bool{"change_info": true},
		"custom_title": "",
	}); rec.Code != http.StatusOK {
		t.Fatalf("clear bob custom_title failed: %d %s", rec.Code, rec.Body.String())
	}
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); info == nil || info.CustomTitle != "" {
		t.Fatalf("P1-CHAL-02 REGRESSION: explicit custom_title=\"\" must clear title, got %+v", info)
	}
	// Set via rank, preserve on omit, clear via explicit rank="".
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role": "admin", "admin_rights": map[string]bool{"pin_messages": true}, "rank": "安全官",
	}); rec.Code != http.StatusOK {
		t.Fatalf("set rank failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role": "admin", "admin_rights": map[string]bool{"ban_users": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("omit after rank failed: %d %s", rec.Code, rec.Body.String())
	}
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); info == nil || info.CustomTitle != "安全官" {
		t.Fatalf("P1-CHAL-02 REGRESSION: expected preserved rank 安全官, got %+v", info)
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/admins/u_r6_bob", aliceTok, map[string]any{
		"role": "admin", "admin_rights": map[string]bool{"ban_users": true}, "rank": "",
	}); rec.Code != http.StatusOK {
		t.Fatalf("clear rank failed: %d %s", rec.Code, rec.Body.String())
	}
	if info, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob"); info == nil || info.CustomTitle != "" {
		t.Fatalf("P1-CHAL-02 REGRESSION: explicit rank=\"\" must clear title, got %+v", info)
	}

	// ---- P2-CHAL-03: GET /api/v1/account/sessions/ttl default matches handleListSessions (365) ----
	ttlRec := doReq(t, h, http.MethodGet, "/api/v1/account/sessions/ttl", aliceTok, nil)
	if ttlRec.Code != http.StatusOK {
		t.Fatalf("GET /account/sessions/ttl failed: %d %s", ttlRec.Code, ttlRec.Body.String())
	}
	var ttlResp map[string]any
	_ = json.Unmarshal(ttlRec.Body.Bytes(), &ttlResp)
	if ttlResp["ttl_days"] != float64(365) {
		t.Fatalf("P2-CHAL-03 REGRESSION: expected default GET /account/sessions/ttl ttl_days=365, got %+v", ttlResp)
	}
}

func TestRound31_R3_P0_CaseInsensitiveJSONKeysAndURLParserDifferential(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	aliceGrp := &models.Group{
		GroupID: "g_r31_r3_alice", Name: "Alice R3 Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
	}
	bobProtGrp := &models.Group{
		GroupID: "g_r31_r3_bob_prot", Name: "Bob R3 Protected", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_bob", MemberUIDs: []string{"u_r6_bob", "u_r6_alice"},
		ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, aliceGrp)
	_ = st.CreateGroup(ctx, bobProtGrp)

	seedFile := func(fid, uploader, storageKey, content string) {
		if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, fid+".jpg"), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", fid, err)
		}
		if storageKey == "" {
			storageKey = fid + ".jpg"
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: "image", FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: int64(len(content)), StorageKey: storageKey,
		})
	}
	seedFile("mf_r3_priv_1a", "u_r6_bob", "", "SECRET_BOB_CASE_1A")
	seedFile("mf_r3_prot_1b", "u_r6_bob", "", "SECRET_BOB_PROT_1B")
	seedFile("mf_r3_priv_1c", "u_r6_bob", "", "SECRET_BOB_CASE_1C")
	seedFile("mf_r3_ttl_1d", "u_r6_bob", "", "SECRET_BOB_TTL_1D")
	seedFile("mf_r3_priv_2a", "u_r6_bob", "", "SECRET_BOB_SCHED_2A")
	seedFile("mf_r3_priv_2b", "u_r6_bob", "", "SECRET_BOB_SCHED_2B")
	seedFile("mf_r3_priv_var", "u_r6_bob", "", "SECRET_BOB_VARIANT")
	seedFile("mf_r3_bob_oss", "u_r6_bob", "media/2027/01/mf_r3_bob_oss.jpg", "SECRET_BOB_OSS")
	seedFile("mf_r3_alice_ok", "u_r6_alice", "media/2027/01/mf_r3_alice_ok.jpg", "ALICE_OWN_OK")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r3_prot_1b", ChannelID: bobProtGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r3_prot_1b"}`, CreatedAt: time.Now().UTC(),
	})
	_ = st.SetSystemKV(ctx, "ttl_media_file:mf_r3_ttl_1d", "u_r6_bob")

	// Baseline checks
	if rec := doReq(t, h, http.MethodGet, "/api/v1/media/mf_r3_priv_1a", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("baseline GET private file expected 403, got %d", rec.Code)
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, "u_r6_alice", "mf_r3_prot_1b"); !prot {
		t.Fatalf("baseline expected mf_r3_prot_1b protected=true for Alice")
	}

	assertRejected := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Fatalf("%s REGRESSION: expected 400/403, got %d %s", label, rec.Code, rec.Body.String())
		}
	}

	// ---- BYPASS-1A: REST POST /api/v1/polls "Media_Json" private file exfil ----
	assertRejected("BYPASS-1A", doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Bypass 1A", "options": []string{"A", "B"}, "open_answers": true,
		"option_meta_json": `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_priv_1a\"}"}}`,
	}))
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", "mf_r3_priv_1a"); ok {
		t.Fatalf("BYPASS-1A REGRESSION: Alice gained CanUserAccessMediaFile for mf_r3_priv_1a")
	}

	// ---- BYPASS-1B: REST POST /api/v1/polls "Media_Json" DLP ProtectContent laundering ----
	assertRejected("BYPASS-1B", doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Bypass 1B", "options": []string{"A", "B"}, "open_answers": true,
		"option_meta_json": `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_prot_1b\"}"}}`,
	}))
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, "u_r6_alice", "mf_r3_prot_1b"); !prot {
		t.Fatalf("BYPASS-1B REGRESSION: ProtectContent was laundered to false for mf_r3_prot_1b")
	}

	// ---- BYPASS-1C: Non-open-answers poll "MEDIA_JSON" ----
	assertRejected("BYPASS-1C", doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Bypass 1C", "options": []string{"A", "B", "C"}, "open_answers": false,
		"option_meta_json": `{"0":{"MEDIA_JSON":"{\"file_id\":\"mf_r3_priv_1c\"}"}}`,
	}))
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", "mf_r3_priv_1c"); ok {
		t.Fatalf("BYPASS-1C REGRESSION: Alice gained CanUserAccessMediaFile for mf_r3_priv_1c")
	}

	// ---- BYPASS-1D: Active view-once TTL "Media_Json" smuggling ----
	assertRejected("BYPASS-1D", doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Bypass 1D", "options": []string{"A", "B"}, "open_answers": true,
		"option_meta_json": `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_ttl_1d\"}"}}`,
	}))
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", "mf_r3_ttl_1d"); ok {
		t.Fatalf("BYPASS-1D REGRESSION: Alice gained CanUserAccessMediaFile for active TTL file mf_r3_ttl_1d")
	}

	// ---- BYPASS-2A: REST POST /api/v1/scheduled "Option_Meta_Json" + "Media_Json" ----
	futSendAt := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	assertRejected("BYPASS-2A", doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"send_at": futSendAt,
		"payload": map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "Bypass 2A",
				"open_answers":     true,
				"Option_Meta_Json": `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_priv_2a\"}"}}`,
				"options":          []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
			},
		},
	}))
	// Also test deferred POST /api/v1/messages/send with schedule_date > now
	assertRejected("BYPASS-2A-send-deferred", doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type":          models.MsgTypePoll,
			"schedule_date": time.Now().UTC().Add(10 * time.Minute).Unix(),
			"poll": map[string]any{
				"question":         "Bypass 2A Deferred",
				"Option_Meta_Json": `{"0":{"Media_Json":"{\"file_id\":\"mf_r3_priv_2a\"}"}}`,
				"options":          []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
			},
		},
	}))

	// ---- BYPASS-2B: REST POST /api/v1/scheduled "Option_Meta_Json" + prefixed URL ----
	assertRejected("BYPASS-2B", doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"send_at": futSendAt,
		"payload": map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "Bypass 2B",
				"Option_Meta_Json": `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/media/mf_r3_priv_2b\"}"}}`,
				"options":          []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
			},
		},
	}))

	// ---- Comprehensive Case-Variant, Duplicate Colliding Keys, Bad Types & Percent-Encoded Markers ----
	badPollMetas := []struct {
		name string
		meta string
	}{
		{"File_Id_case", `{"0":{"media_json":"{\"File_Id\":\"mf_r3_priv_var\"}"}}`},
		{"URL_case", `{"0":{"media_json":"{\"URL\":\"/api/v1/media/mf_r3_priv_var\"}"}}`},
		{"Media_Url_case", `{"0":{"Media_Url":"/api/v1/media/mf_r3_priv_var"}}`},
		{"dup_colliding_media_json", `{"0":{"media_json":"{\"file_id\":\"mf_r3_alice_ok\"}","Media_Json":"{\"file_id\":\"mf_r3_priv_var\"}"}}`},
		{"non_string_media_json", `{"0":{"media_json":123}}`},
		{"pct_encoded_media_marker", `{"0":{"media_json":"{\"url\":\"/api/v1/%6dedia/mf_r3_priv_var\"}"}}`},
		{"pct_encoded_prefix_marker", `{"0":{"media_json":"{\"url\":\"https://x.invalid/prefix/api/v1/%6dedia/mf_r3_priv_var\"}"}}`},
		{"pct_encoded_oss_marker", `{"0":{"media_json":"{\"url\":\"/oss-%6dedia/media/2027/01/mf_r3_bob_oss.jpg\"}"}}`},
	}
	for _, tc := range badPollMetas {
		assertRejected("POST /polls "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "Variant " + tc.name, "options": []string{"A", "B"},
			"option_meta_json": tc.meta,
		}))
	}

	// Scheduled poll case-variants: "Poll", "Options", non-string "option_meta_json", non-array "options", non-object "poll"
	badSchedPayloads := []struct {
		name    string
		payload map[string]any
	}{
		{"uppercase_Poll", map[string]any{
			"type": models.MsgTypePoll,
			"Poll": map[string]any{
				"question": "Q",
				"options":  []map[string]any{{"index": 0, "text": "A", "media_json": `{"file_id":"mf_r3_priv_var"}`}, {"index": 1, "text": "B"}},
			},
		}},
		{"uppercase_Options", map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question": "Q",
				"Options":  []map[string]any{{"index": 0, "text": "A", "Media_Json": `{"file_id":"mf_r3_priv_var"}`}, {"index": 1, "text": "B"}},
			},
		}},
		{"non_string_option_meta_json", map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "Q",
				"option_meta_json": map[string]any{"0": map[string]any{"file_id": "mf_r3_priv_var"}},
				"options":          []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
			},
		}},
		{"non_array_options", map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{"question": "Q", "options": "not-an-array"},
		}},
		{"non_object_poll", map[string]any{
			"type": models.MsgTypePoll,
			"poll": 12345,
		}},
	}
	for _, tc := range badSchedPayloads {
		assertRejected("POST /scheduled "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"send_at": futSendAt, "payload": tc.payload,
		}))
	}

	// Welcome messages PUT with case-variant keys MUST be rejected fail-closed!
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"welcome_Media_Json", map[string]any{"text": "hi", "payload": map[string]any{"Media_Json": `{"file_id":"mf_r3_priv_var"}`}}},
		{"welcome_File_Id", map[string]any{"text": "hi", "payload": map[string]any{"File_Id": "mf_r3_priv_var"}}},
		{"welcome_Media_URL", map[string]any{"text": "hi", "payload": map[string]any{"Media": map[string]any{"URL": "/api/v1/media/mf_r3_priv_var"}}}},
		{"welcome_dup_media_json", map[string]any{"text": "hi", "payload": map[string]any{"media_json": `{"file_id":"mf_r3_alice_ok"}`, "Media_Json": `{"file_id":"mf_r3_priv_var"}`}}},
	} {
		assertRejected(tc.name, doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, tc.body))
	}

	// ---- Positive Controls: Legitimate lowercase authorized media MUST still succeed! ----
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Legit Poll", "options": []string{"Yes", "No"},
		"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r3_alice_ok\",\"url\":\"/api/v1/media/mf_r3_alice_ok\"}"}}`,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("positive control POST /polls expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"send_at": time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339),
		"payload": map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "Legit Sched Poll",
				"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r3_alice_ok\"}"}}`,
				"options": []map[string]any{
					{"index": 0, "text": "Opt0", "media_json": `{"file_id":"mf_r3_alice_ok"}`},
					{"index": 1, "text": "Opt1"},
				},
			},
		},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("positive control POST /scheduled expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	if dispatched := srv.DispatchDueScheduled(ctx); dispatched != 1 {
		t.Fatalf("positive control DispatchDueScheduled expected 1, got %d", dispatched)
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"text": "Legit Welcome", "payload": map[string]any{"media": map[string]any{"file_id": "mf_r3_alice_ok"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("positive control PUT /welcome-messages expected 200, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound31_R4_UnicodeSimpleFoldAndQueryPoisonURLClosure(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	aliceGrp := &models.Group{
		GroupID: "g_r31_r4_alice", Name: "Alice R4 Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
	}
	bobProtGrp := &models.Group{
		GroupID: "g_r31_r4_bob_prot", Name: "Bob R4 Protected", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_bob", MemberUIDs: []string{"u_r6_bob", "u_r6_alice"},
		ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, aliceGrp)
	_ = st.CreateGroup(ctx, bobProtGrp)

	seedFile := func(fid, uploader, kind, storageKey, content string) {
		if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, fid+".jpg"), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", fid, err)
		}
		if storageKey == "" {
			storageKey = fid + ".jpg"
		}
		if kind == "" {
			kind = "image"
		}
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: uploader, Kind: kind, FileName: fid + ".jpg",
			MimeType: "image/jpeg", SizeBytes: int64(len(content)), StorageKey: storageKey,
		})
	}
	seedFile("mf_r4_priv", "u_r6_bob", "image", "", "SECRET_BOB_R4_PRIV")
	seedFile("mf_r4_prot", "u_r6_bob", "image", "", "SECRET_BOB_R4_PROT")
	seedFile("mf_r4_ttl", "u_r6_bob", "image", "", "SECRET_BOB_R4_TTL")
	seedFile("mf_r4_bob_oss", "u_r6_bob", "image", "media/2027/01/mf_r4_bob_oss.jpg", "SECRET_BOB_R4_OSS")
	seedFile("mf_r4_alice_ok", "u_r6_alice", "image", "media/2027/01/mf_r4_alice_ok.jpg", "ALICE_R4_OK")
	seedFile("wpt_r4_valid_thumb", "u_r6_alice", "webpage_thumb", "wpt_r4_valid_thumb.jpg", "VALID_WPT_THUMB")

	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r4_prot", ChannelID: bobProtGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"mf_r4_prot"}`, CreatedAt: time.Now().UTC(),
	})
	_ = st.SetSystemKV(ctx, "ttl_media_file:mf_r4_ttl", "u_r6_bob")

	assertStatus := func(label string, rec *httptest.ResponseRecorder, allowed ...int) {
		t.Helper()
		for _, code := range allowed {
			if rec.Code == code {
				return
			}
		}
		t.Fatalf("P0-R3 REGRESSION (%s): expected %v, got %d %s", label, allowed, rec.Code, rec.Body.String())
	}

	// ---- [P0-R3-1] Unicode SimpleFold U+017F ('ſ') & U+212A ('K') on POST /api/v1/polls ----
	for _, tc := range []struct {
		name string
		meta string
	}{
		{"long_s_private", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_priv\"}"}}`},
		{"long_s_protected", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_prot\"}"}}`},
		{"long_s_active_ttl", `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_ttl\"}"}}`},
		{"dup_collision_media_json_long_s", `{"0":{"media_json":"{\"file_id\":\"mf_r4_alice_ok\"}","media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_priv\"}"}}`},
		{"kelvin_link_url", `{"0":{"lin` + "\u212a" + `_url":"https://example.com"}}`},
		{"dup_collision_link_url_kelvin", `{"0":{"link_url":"https://ok.example","lin` + "\u212a" + `_url":"https://evil.example"}}`},
		{"kelvin_link_preview", `{"0":{"lin` + "\u212a" + `_preview":{"image_url":"/api/v1/media/mf_r4_priv"}}}`},
		{"long_s_entities_json", `{"0":{"entitie` + "\u017f" + `_j` + "\u017f" + `on":"[]"}}`},
		{"long_s_poster_url", `{"0":{"media_json":"{\"po` + "\u017f" + `ter_url\":\"/api/v1/media/mf_r4_priv\"}"}}`},
		{"long_s_display_url", `{"0":{"media_json":"{\"di` + "\u017f" + `play_url\":\"/api/v1/media/mf_r4_priv\"}"}}`},
		{"long_s_sticker_id", `{"0":{"media_json":"{\"` + "\u017f" + `ticker_id\":\"mf_r4_priv\"}"}}`},
	} {
		assertStatus("POST /polls "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "R4 " + tc.name, "options": []string{"A", "B"}, "open_answers": true,
			"option_meta_json": tc.meta,
		}), http.StatusBadRequest)
	}

	// ---- [P0-R3-1] Unicode SimpleFold on POST /api/v1/scheduled & deferred POST /api/v1/messages/send ----
	futSendAt := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	futUnix := time.Now().UTC().Add(10 * time.Minute).Unix()
	schedUnicodePayloads := []struct {
		name string
		poll map[string]any
	}{
		{"option_meta_long_s", map[string]any{
			"question":                  "Sched LongS Meta",
			"option_meta_j\u017fon":     `{"0":{"media_j` + "\u017f" + `on":"{\"file_id\":\"mf_r4_priv\"}"}}`,
			"options":                   []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
		}},
		{"options_long_s", map[string]any{
			"question":      "Sched LongS Opts",
			"option\u017f":  []map[string]any{{"index": 0, "text": "A", "media_j\u017fon": `{"file_id":"mf_r4_priv"}`}, {"index": 1, "text": "B"}},
		}},
	}
	for _, tc := range schedUnicodePayloads {
		assertStatus("POST /scheduled "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"send_at": futSendAt, "payload": map[string]any{"type": models.MsgTypePoll, "poll": tc.poll},
		}), http.StatusBadRequest, http.StatusForbidden)
		assertStatus("POST /messages/send deferred "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"payload": map[string]any{"type": models.MsgTypePoll, "schedule_date": futUnix, "poll": tc.poll},
		}), http.StatusBadRequest, http.StatusForbidden)
	}

	// ---- [P0-R3-1] Unicode SimpleFold on PUT /api/v1/groups/{id}/welcome-messages ----
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"welcome_media_long_s", map[string]any{"text": "hi", "payload": map[string]any{"media_j\u017fon": `{"file_id":"mf_r4_priv"}`}}},
		{"welcome_kelvin_link_preview", map[string]any{"text": "hi", "payload": map[string]any{"lin\u212a_preview": map[string]any{"image_url": "/api/v1/media/mf_r4_priv"}}}},
		{"welcome_kelvin_link_url", map[string]any{"text": "hi", "payload": map[string]any{"lin\u212a_url": "https://example.com"}}},
	} {
		assertStatus("PUT /welcome "+tc.name, doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, tc.body), http.StatusBadRequest)
	}

	// ---- [P0-R3-2] Query-poisoned (?x=%ZZ / #%ZZ) percent-encoded local media & OSS URLs ----
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"pct_media_zz", "/api/v1/%6dedia/mf_r4_priv?x=%ZZ"},
		{"abs_prefix_pct_media_zz", "https://x.invalid/prefix/api/v1/%6dedia/mf_r4_priv?x=%ZZ"},
		{"pct_media_bogus_variant_zz", "/api/v1/%6dedia/mf_r4_priv/bogus?a=%ZZ"},
		{"double_pct_media_zz", "/api/v1/%256dedia/mf_r4_priv?x=%ZZ"},
		{"pct_oss_zz", "/oss-%6dedia/media/2027/01/mf_r4_bob_oss.jpg?x=%ZZ"},
		{"prefix_pct_oss_zz", "/prefix/oss-%6dedia/media/2027/01/mf_r4_bob_oss.jpg#%ZZ"},
		{"dual_marker_pct_oss_in_zz_query", "https://x.invalid/api/v1/media/mf_r4_alice_ok?next=/oss-%6dedia/media/2027/01/mf_r4_bob_oss.jpg&x=%ZZ"},
	} {
		mjBytes, _ := json.Marshal(map[string]any{"url": tc.raw})
		metaBytes, _ := json.Marshal(map[string]any{"0": map[string]any{"media_json": string(mjBytes)}})
		assertStatus("POST /polls "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "R4 URL " + tc.name, "options": []string{"A", "B"},
			"option_meta_json": string(metaBytes),
		}), http.StatusBadRequest, http.StatusForbidden)
	}

	// link_preview.image_url with query-poisoned /api/v1/%6dedia/ and /oss-%6dedia/ MUST return 403!
	for _, tc := range []struct {
		name string
		img  string
	}{
		{"lp_pct_media_zz", "/api/v1/%6dedia/mf_r4_priv?x=%ZZ"},
		{"lp_abs_pct_media_zz", "https://x.invalid/api/v1/%6dedia/mf_r4_priv?x=%ZZ"},
		{"lp_pct_oss_zz", "/oss-%6dedia/media/2027/01/mf_r4_bob_oss.jpg?x=%ZZ"},
		{"lp_pct_wpt_zz", "/api/v1/%6dedia/wpt_r4_valid_thumb?x=%ZZ"},
	} {
		assertStatus("POST /messages/send "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"payload": map[string]any{
				"type": models.MsgTypeText, "text": "check preview",
				"link_preview": map[string]any{"url": "https://example.com", "image_url": tc.img},
			},
		}), http.StatusForbidden)
		metaLP, _ := json.Marshal(map[string]any{"0": map[string]any{
			"link_preview": map[string]any{"url": "https://example.com", "image_url": tc.img},
		}})
		assertStatus("POST /polls "+tc.name, doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "R4 LP " + tc.name, "options": []string{"A", "B"},
			"option_meta_json": string(metaLP),
		}), http.StatusForbidden)
	}

	// Verify victim private/TTL files remain inaccessible and protected file remains protected=true!
	for _, fid := range []string{"mf_r4_priv", "mf_r4_ttl", "mf_r4_bob_oss"} {
		if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r6_alice", fid); ok {
			t.Fatalf("P0-R3 REGRESSION: Alice gained CanUserAccessMediaFile(%s)", fid)
		}
	}
	if prot, _ := st.IsMediaFileProtectedForUser(ctx, "u_r6_alice", "mf_r4_prot"); !prot {
		t.Fatalf("P0-R3 REGRESSION: ProtectContent was laundered to false for mf_r4_prot")
	}

	// ---- Positive Controls: Legitimate lowercase poll, ASCII LINK_URL, welcome, scheduled, link_preview ----
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "R4 Legit Poll", "options": []string{"Yes", "No"},
		"option_meta_json": `{"0":{"LINK_URL":"https://example.com","media_json":"{\"file_id\":\"mf_r4_alice_ok\",\"url\":\"/api/v1/media/mf_r4_alice_ok/thumb?exp=1&sig=ok\"}"}}`,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("R4 positive control POST /polls expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+aliceGrp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"text": "R4 Legit Welcome", "payload": map[string]any{"media": map[string]any{"file_id": "mf_r4_alice_ok"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("R4 positive control PUT /welcome-messages expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"send_at": futSendAt,
		"payload": map[string]any{
			"type": models.MsgTypePoll,
			"poll": map[string]any{
				"question":         "R4 Legit Scheduled",
				"option_meta_json": `{"0":{"media_json":"{\"file_id\":\"mf_r4_alice_ok\"}"}}`,
				"options":          []map[string]any{{"index": 0, "text": "A"}, {"index": 1, "text": "B"}},
			},
		},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("R4 positive control POST /scheduled expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": aliceGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type": models.MsgTypeText, "text": "R4 valid link preview",
			"link_preview": map[string]any{"url": "https://example.com", "image_url": "/api/v1/media/wpt_r4_valid_thumb"},
		},
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("R4 positive control link_preview wpt_ expected 200/201, got %d %s", rec.Code, rec.Body.String())
	}
}



