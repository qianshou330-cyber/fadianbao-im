package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
)

func TestV342AdminOnlyInviteAutoFriendAndGreeting(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		JWTSecret:        "test-secret-v342",
		AdminUsername:    "admin",
		AdminPassword:    "Admin123456!",
		DefaultRegMode:   models.RegModeInviteOnly,
		MediaDir:         t.TempDir(),
		MaxUploadMB:      20,
		RateLimitEnabled: false,
	}
	hub := wshub.NewHub(nil)
	srv := NewServer(cfg, st, hub)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatalf("ensure default admin: %v", err)
	}
	h := srv.Handler()

	reqJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Admin logs in and obtains personal 6-digit invite code
	rLogin := reqJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "admin", "password": "Admin123456!",
	})
	if rLogin.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", rLogin.Code, rLogin.Body.String())
	}
	var adminAuth struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rLogin.Body.Bytes(), &adminAuth)

	rMyInv := reqJSON(http.MethodGet, "/api/v1/auth/my-invite-code", adminAuth.Token, nil)
	if rMyInv.Code != http.StatusOK {
		t.Fatalf("admin my-invite-code failed: %d %s", rMyInv.Code, rMyInv.Body.String())
	}
	var myInvResp struct {
		Invite models.InviteCode `json:"invite"`
	}
	_ = json.Unmarshal(rMyInv.Body.Bytes(), &myInvResp)
	if len(myInvResp.Invite.Code) != 6 {
		t.Fatalf("expected 6-digit personal admin invite code, got %q", myInvResp.Invite.Code)
	}

	// Create a specific 6-digit invite code "457219" owned by admin to mirror screenshot test
	rCreate457 := reqJSON(http.MethodPost, "/api/v1/admin/invites", adminAuth.Token, map[string]any{
		"code":     "457219",
		"max_uses": 50,
	})
	if rCreate457.Code != http.StatusCreated {
		t.Fatalf("create invite 457219 failed: %d %s", rCreate457.Code, rCreate457.Body.String())
	}

	// 2. Registering WITHOUT invite code must be rejected in invite_only mode
	rNoInv := reqJSON(http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username": "noinvite01", "nickname": "无码用户", "password": "Password123!",
	})
	if rNoInv.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when registering without invite code, got %d %s", rNoInv.Code, rNoInv.Body.String())
	}

	// Subscribe mock online admin WS sink to verify real-time greeting push!
	adminPushCh := srv.Hub().RegisterMockOnlineForTest(adminAuth.User.UID, "sess_admin_online", nil)

	// 3. Regular user "华姐" registers using admin's invite code 457219 (with allow_add_contact=false!)
	rReg := reqJSON(http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username":    "huajie",
		"nickname":    "华姐",
		"password":    "Password123!",
		"invite_code": "457219",
	})
	if rReg.Code != http.StatusOK {
		t.Fatalf("register with admin invite code failed: %d %s", rReg.Code, rReg.Body.String())
	}
	var huajieAuth struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &huajieAuth)
	if huajieAuth.User.InvitedByUID != adminAuth.User.UID || huajieAuth.User.InvitedByCode != "457219" {
		t.Fatalf("expected invited_by_uid=%s code=457219, got %+v", adminAuth.User.UID, huajieAuth.User)
	}

	// 4. Regular user has NO invite code -> GET /api/v1/auth/my-invite-code MUST return 403
	rMemberInv := reqJSON(http.MethodGet, "/api/v1/auth/my-invite-code", huajieAuth.Token, nil)
	if rMemberInv.Code != http.StatusForbidden {
		t.Fatalf("regular user MUST NOT have invite code, expected 403 got %d %s", rMemberInv.Code, rMemberInv.Body.String())
	}

	// Also admin cannot create invite code owned by a regular member
	rBadOwner := reqJSON(http.MethodPost, "/api/v1/admin/invites", adminAuth.Token, map[string]any{
		"owner_uid": huajieAuth.User.UID,
		"code":      "999888",
	})
	if rBadOwner.Code != http.StatusForbidden {
		t.Fatalf("expected 403 creating invite code for non-admin member, got %d", rBadOwner.Code)
	}

	// 5. Mutual friendship MUST be established automatically despite allow_add_contact=false
	if !st.IsFriend(context.Background(), huajieAuth.User.UID, adminAuth.User.UID) {
		t.Fatalf("expected new user to automatically have admin as friend")
	}
	if !st.IsFriend(context.Background(), adminAuth.User.UID, huajieAuth.User.UID) {
		t.Fatalf("expected admin to automatically have new user as friend")
	}

	// 6. Auto-greeting DM MUST exist with exact screenshot text!
	expectedGreeting := "用户华姐通过你的邀请码457219成功注册，现在可以开始聊天了"
	hist, err := st.ListChannelMessages(context.Background(), auditChannelKey(huajieAuth.User.UID, adminAuth.User.UID, models.ChannelTypePerson), models.ChannelTypePerson, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("expected 1 auto-greeting message, err=%v len=%d", err, len(hist))
	}
	if hist[0].FromUID != huajieAuth.User.UID {
		t.Fatalf("expected greeting sender=%s, got %s", huajieAuth.User.UID, hist[0].FromUID)
	}
	var msgPayload map[string]any
	_ = json.Unmarshal([]byte(hist[0].PayloadJSON), &msgPayload)
	if msgPayload["text"] != expectedGreeting {
		t.Fatalf("greeting mismatch:\ngot:  %q\nwant: %q", msgPayload["text"], expectedGreeting)
	}

	// 7. Online admin MUST have received real-time WS push for the greeting!
	gotGreetingPush := false
	for i := 0; i < 4; i++ {
		select {
		case raw := <-adminPushCh:
			if bytes.Contains(raw, []byte(expectedGreeting)) {
				gotGreetingPush = true
			}
		default:
		}
	}
	if !gotGreetingPush {
		t.Fatalf("expected online admin to receive real-time WS greeting push")
	}

	// 8. Duplicate username conflict MUST NOT consume invite code uses
	invBefore, _ := st.GetInviteCode(context.Background(), "457219")
	rDup := reqJSON(http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"username":    "huajie",
		"nickname":    "重复名",
		"password":    "Password123!",
		"invite_code": "457219",
	})
	if rDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate username, got %d", rDup.Code)
	}
	invAfter, _ := st.GetInviteCode(context.Background(), "457219")
	if invAfter.UsedCount != invBefore.UsedCount {
		t.Fatalf("duplicate registration must not burn invite uses: before=%d after=%d", invBefore.UsedCount, invAfter.UsedCount)
	}
}
