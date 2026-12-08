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

func TestV402AdminUserManagementAnd48FeatureFlags(t *testing.T) {
	st := store.NewMemoryStore()
	cfg := config.Config{
		JWTSecret:        "test-secret-v402",
		AdminUsername:    "admin",
		AdminPassword:    "Admin123456!",
		DefaultRegMode:   models.RegModeOpen,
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

	// 1. Login as super_admin
	rAdmin := reqJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "admin", "password": "Admin123456!",
	})
	if rAdmin.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", rAdmin.Code, rAdmin.Body.String())
	}
	var adminAuth struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(rAdmin.Body.Bytes(), &adminAuth)

	// Create a group as admin so we can test auto-join on user creation
	rGrp := reqJSON(http.MethodPost, "/api/v1/groups", adminAuth.Token, map[string]any{
		"name": "运营联调群",
	})
	if rGrp.Code != http.StatusCreated && rGrp.Code != http.StatusOK {
		t.Fatalf("create group failed: %d %s", rGrp.Code, rGrp.Body.String())
	}
	var grpResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(rGrp.Body.Bytes(), &grpResp)
	groupID := grpResp.Group.GroupID

	// 2. Admin creates a new ADMIN account -> must auto-issue 6-digit personal_invite_code
	rNewAdm := reqJSON(http.MethodPost, "/api/v1/admin/users", adminAuth.Token, map[string]any{
		"username": "ops_admin_1",
		"nickname": "运营管理员一号",
		"password": "OpsPassword123!",
		"role":     "admin",
	})
	if rNewAdm.Code != http.StatusCreated {
		t.Fatalf("create admin user failed: %d %s", rNewAdm.Code, rNewAdm.Body.String())
	}
	var newAdmResp struct {
		User               models.User `json:"user"`
		InitialPassword    string      `json:"initial_password"`
		PersonalInviteCode string      `json:"personal_invite_code"`
	}
	_ = json.Unmarshal(rNewAdm.Body.Bytes(), &newAdmResp)
	if newAdmResp.User.Role != models.RoleAdmin || len(newAdmResp.PersonalInviteCode) != 6 || newAdmResp.InitialPassword != "OpsPassword123!" {
		t.Fatalf("unexpected create admin response: %+v", newAdmResp)
	}

	// 3. Admin creates a NORMAL member bound to ops_admin_1 & auto-joined to groupID
	rNewMem := reqJSON(http.MethodPost, "/api/v1/admin/users", adminAuth.Token, map[string]any{
		"username":       "member_a",
		"nickname":       "普通成员A",
		"password":       "MemPassword123!",
		"role":           "member",
		"bind_admin_uid": newAdmResp.User.UID,
		"join_group_id":  groupID,
	})
	if rNewMem.Code != http.StatusCreated {
		t.Fatalf("create member user failed: %d %s", rNewMem.Code, rNewMem.Body.String())
	}
	var newMemResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(rNewMem.Body.Bytes(), &newMemResp)

	// Create a second non-friend normal member B in same group
	rNewMemB := reqJSON(http.MethodPost, "/api/v1/admin/users", adminAuth.Token, map[string]any{
		"username":      "member_b",
		"nickname":      "普通成员B",
		"password":      "MemPassword123!",
		"role":          "member",
		"join_group_id": groupID,
	})
	if rNewMemB.Code != http.StatusCreated {
		t.Fatalf("create member_b failed: %d %s", rNewMemB.Code, rNewMemB.Body.String())
	}
	var newMemBResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(rNewMemB.Body.Bytes(), &newMemBResp)

	// Verify GET /api/v1/admin/users populates personal_invite_code for admin users
	rList := reqJSON(http.MethodGet, "/api/v1/admin/users", adminAuth.Token, nil)
	if rList.Code != http.StatusOK {
		t.Fatalf("list admin users failed: %d", rList.Code)
	}
	var listResp struct {
		Users []models.User `json:"users"`
	}
	_ = json.Unmarshal(rList.Body.Bytes(), &listResp)
	foundAdminCode := false
	for _, u := range listResp.Users {
		if u.UID == newAdmResp.User.UID && u.PersonalInviteCode == newAdmResp.PersonalInviteCode {
			foundAdminCode = true
		}
	}
	if !foundAdminCode {
		t.Fatalf("expected GET /api/v1/admin/users to populate personal_invite_code for ops_admin_1")
	}

	// Verify bind_admin_uid established bidirectional friendship & group membership
	okFriend1 := st.IsFriend(context.Background(), newMemResp.User.UID, newAdmResp.User.UID)
	okFriend2 := st.IsFriend(context.Background(), newAdmResp.User.UID, newMemResp.User.UID)
	grpCheck, _ := st.GetGroup(context.Background(), groupID)
	okMember := false
	if grpCheck != nil {
		for _, m := range grpCheck.MemberUIDs {
			if m == newMemResp.User.UID {
				okMember = true
			}
		}
	}
	if !okFriend1 || !okFriend2 || !okMember {
		t.Fatalf("expected bind_admin_uid bidirectional friendship & group join: f1=%v f2=%v grp=%v", okFriend1, okFriend2, okMember)
	}

	// Login as member_a
	rMemLogin := reqJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "member_a", "password": "MemPassword123!",
	})
	var memAuth struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rMemLogin.Body.Bytes(), &memAuth)

	// 4. Turn OFF all 11 new flags and verify REST API enforces every one on normal member!
	strictFlags := models.DefaultFeatureFlags()
	strictFlags.AllowStrangerDM = false
	strictFlags.AllowChangeProfile = false
	strictFlags.AllowChangeAvatar = false
	strictFlags.AllowChangeUsername = false
	strictFlags.AllowViewGroupMembers = false
	strictFlags.AllowGroupInviteLink = false
	strictFlags.AllowPinMessages = false
	strictFlags.AllowClearHistory = false
	strictFlags.AllowSavedMessages = false
	strictFlags.AllowGlobalSearch = false
	strictFlags.AllowMediaDownload = false

	rPatch := reqJSON(http.MethodPatch, "/api/v1/admin/settings", adminAuth.Token, map[string]any{
		"registration_mode":  models.RegModeOpen,
		"anti_recall_policy": models.PolicyAllUsers,
		"broadcast_policy":   models.PolicyAllUsers,
		"admin_bypass_flags": true,
		"features":           strictFlags,
	})
	if rPatch.Code != http.StatusOK {
		t.Fatalf("update settings failed: %d %s", rPatch.Code, rPatch.Body.String())
	}

	// allow_change_profile=false -> 403
	if rec := reqJSON(http.MethodPatch, "/api/v1/account/profile", memAuth.Token, map[string]any{"nickname": "冒充客服"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_change_profile=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_change_avatar=false -> 403
	if rec := reqJSON(http.MethodPatch, "/api/v1/account/profile", memAuth.Token, map[string]any{"avatar_url": "/media/fake.png"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_change_avatar=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_change_username=false -> 403
	if rec := reqJSON(http.MethodPatch, "/api/v1/account/username", memAuth.Token, map[string]any{"username": "new_name_99"}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_change_username=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_view_group_members=false -> hides other regular members (member_b) from member_a; admin still sees all 3
	if rec := reqJSON(http.MethodGet, "/api/v1/groups/"+groupID+"/members", memAuth.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 filtered list for allow_view_group_members=false on member, got %d %s", rec.Code, rec.Body.String())
	} else {
		var mResp struct {
			Members []models.GroupMemberInfo `json:"members"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &mResp)
		for _, m := range mResp.Members {
			if m.UID == newMemBResp.User.UID {
				t.Fatalf("allow_view_group_members=false leaked non-admin member_b to member_a!")
			}
		}
	}
	if rec := reqJSON(http.MethodGet, "/api/v1/groups/"+groupID+"/members", adminAuth.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin bypass on group members, got %d", rec.Code)
	} else {
		var mResp struct {
			Members []models.GroupMemberInfo `json:"members"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &mResp)
		if len(mResp.Members) != 3 {
			t.Fatalf("expected admin bypass to see all 3 members, got %d", len(mResp.Members))
		}
	}
	// allow_clear_history=false -> 403
	if rec := reqJSON(http.MethodPost, "/api/v1/messages/clear-history", memAuth.Token, map[string]any{
		"channel_id": groupID, "channel_type": 2,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_clear_history=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_pin_messages=false -> 403
	if rec := reqJSON(http.MethodPost, "/api/v1/channels/pins", memAuth.Token, map[string]any{
		"channel_id": groupID, "channel_type": 2, "message_id": "m1", "preview_text": "hi",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_pin_messages=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_global_search=false -> 403
	if rec := reqJSON(http.MethodGet, "/api/v1/messages/search?q=hello", memAuth.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_global_search=false, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_stranger_dm=false -> member_a cannot DM non-friend member_b, CAN DM admin
	if rec := reqJSON(http.MethodPost, "/api/v1/messages/send", memAuth.Token, map[string]any{
		"channel_id": newMemBResp.User.UID, "channel_type": 1, "payload": map[string]any{"type": 1, "content": "hi stranger"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_stranger_dm=false to non-friend, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := reqJSON(http.MethodPost, "/api/v1/messages/send", memAuth.Token, map[string]any{
		"channel_id": adminAuth.User.UID, "channel_type": 1, "payload": map[string]any{"type": 1, "content": "hi support"},
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("expected member_a to still DM system admin, got %d %s", rec.Code, rec.Body.String())
	}
	// allow_saved_messages=false -> member_a cannot self-chat
	if rec := reqJSON(http.MethodPost, "/api/v1/messages/send", memAuth.Token, map[string]any{
		"channel_id": newMemResp.User.UID, "channel_type": 1, "payload": map[string]any{"type": 1, "content": "note to self"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allow_saved_messages=false, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. Test DELETE /api/v1/admin/users/{uid}
	// Cannot delete self (super_admin)
	if rec := reqJSON(http.MethodDelete, "/api/v1/admin/users/"+adminAuth.User.UID, adminAuth.Token, nil); rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
		t.Fatalf("expected 400/403 when deleting self, got %d", rec.Code)
	}
	// Delete member_b succeeds
	if rec := reqJSON(http.MethodDelete, "/api/v1/admin/users/"+newMemBResp.User.UID, adminAuth.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete member_b failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetUserByUID(context.Background(), newMemBResp.User.UID); err == nil {
		t.Fatalf("expected member_b to be deleted from store")
	}
}
