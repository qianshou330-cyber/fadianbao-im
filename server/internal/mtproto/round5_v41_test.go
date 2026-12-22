package mtproto

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func r5HTTPJSON(t *testing.T, srv *api.Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

func r5LoginToken(t *testing.T, srv *api.Server, username, password string) string {
	t.Helper()
	rr := r5HTTPJSON(t, srv, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": username,
		"password": password,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("login %s failed: %d %s", username, rr.Code, rr.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		t.Fatalf("login %s invalid resp: %s", username, rr.Body.String())
	}
	return resp.Token
}

func r5GetAppConfigMap(t *testing.T, gw *Gateway, sess *liveSession) map[string]tg.JSONValueClass {
	t.Helper()
	res, err := callRPC(t, gw, sess, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig: %v", err)
	}
	cfg, ok := res.(*tg.HelpAppConfig)
	if !ok {
		t.Fatalf("expected *tg.HelpAppConfig, got %T", res)
	}
	obj, ok := cfg.Config.(*tg.JSONObject)
	if !ok {
		t.Fatalf("expected *tg.JSONObject, got %T", cfg.Config)
	}
	out := make(map[string]tg.JSONValueClass, len(obj.Value))
	for _, kv := range obj.Value {
		out[kv.Key] = kv.Value
	}
	return out
}

func r5UTF16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func r5UTF16Slice(s string, offset, length int) string {
	u := utf16.Encode([]rune(s))
	if offset < 0 || length <= 0 || offset+length > len(u) {
		return ""
	}
	return string(utf16.Decode(u[offset : offset+length]))
}

// 1. TestAdminPhoneUsernameBypassPrivacy verifies phone/lastSeen privacy rules across BOTH
// MTProto mapUser and EVERY HTTP endpoint, proving admins ALWAYS see phone + username even
// when phoneNumber=nobody AND admin_bypass_flags=false, while members never receive hidden phones.
func TestAdminPhoneUsernameBypassPrivacy(t *testing.T) {
	ctx := context.Background()
	gw, st, apiSrv := newRound3TestGateway(t)

	adminU, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")

	// Assign distinct phones to test01 & test02.
	p1 := "13800000001"
	p2 := "13800000002"
	if _, err := st.AdminUpdateUserExtra(ctx, u1.UID, models.AdminUserExtraPatch{Phone: &p1}); err != nil {
		t.Fatalf("set u1 phone: %v", err)
	}
	if _, err := st.AdminUpdateUserExtra(ctx, u2.UID, models.AdminUserExtraPatch{Phone: &p2}); err != nil {
		t.Fatalf("set u2 phone: %v", err)
	}
	now := time.Now().UTC()
	_ = st.UpdateUserLastSeen(ctx, u1.UID, now)

	// Set test01 privacy: phoneNumber=nobody, lastSeen=nobody.
	_ = st.SetUserPrivacyRule(ctx, u1.UID, models.PrivacyKeyPhoneNumber, models.PrivacyRule{
		Visibility: "nobody",
	})
	_ = st.SetUserPrivacyRule(ctx, u1.UID, models.PrivacyKeyLastSeen, models.PrivacyRule{
		Visibility: "nobody",
	})

	// Disable admin_bypass_flags + allow_add_contact + allow_online_presence to verify
	// admin phone/username visibility STILL bypasses everything unconditionally!
	sys, _ := st.GetSettings(ctx)
	sys.AdminBypassFlags = false
	sys.Features.AllowAddContact = false
	sys.Features.AllowOnlinePresence = false
	_ = st.UpdateSettings(ctx, sys)

	u1Fresh, _ := st.GetUserByUID(ctx, u1.UID)

	// A. MTProto mapUser checks
	tgForMember := gw.mapUser(ctx, u1Fresh, u2.UID, false)
	if phone, hasPhone := tgForMember.GetPhone(); hasPhone || phone != "" {
		t.Fatalf("MTProto privacy leak: member saw phone=(%q, has=%v) when phoneNumber=nobody", phone, hasPhone)
	}
	if _, isExact := tgForMember.Status.(*tg.UserStatusOffline); isExact {
		t.Fatalf("MTProto lastSeen leak: member saw exact UserStatusOffline when lastSeen=nobody")
	}

	tgForAdmin := gw.mapUser(ctx, u1Fresh, adminU.UID, false)
	if phone, hasPhone := tgForAdmin.GetPhone(); !hasPhone || phone != "8613800000001" {
		t.Fatalf("MTProto admin bypass failed: got phone=(%q, has=%v), want (8613800000001, true)", phone, hasPhone)
	}
	if uname, hasUname := tgForAdmin.GetUsername(); !hasUname || uname != "test01" {
		t.Fatalf("MTProto admin username bypass failed: got (%q, %v)", uname, hasUname)
	}

	tgForSelf := gw.mapUser(ctx, u1Fresh, u1.UID, true)
	if phone, hasPhone := tgForSelf.GetPhone(); !hasPhone || phone != "8613800000001" {
		t.Fatalf("MTProto self phone missing: got (%q, %v)", phone, hasPhone)
	}

	// B. HTTP endpoints check: /users/{uid}, /contacts, /dialogs, /groups/{gid}/members, /users/search
	adminTok := r5LoginToken(t, apiSrv, "admin", "Admin123456!")
	u2Tok := r5LoginToken(t, apiSrv, "test02", "Test123456!")
	_ = st.AddFriend(ctx, adminU.UID, u1.UID, "")
	_ = st.AddGroupMembers(ctx, "g_fdb_test_room", []string{adminU.UID})

	// B1. GET /api/v1/users/{uid}
	rrMemberProf := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/users/"+u1.UID, u2Tok, nil)
	if rrMemberProf.Code != http.StatusOK {
		t.Fatalf("member GET /users/{uid}: %d %s", rrMemberProf.Code, rrMemberProf.Body.String())
	}
	var memberProf map[string]any
	_ = json.Unmarshal(rrMemberProf.Body.Bytes(), &memberProf)
	if vis, _ := memberProf["phone_visible"].(bool); vis {
		t.Fatalf("member phone_visible must be false, got %v", memberProf)
	}
	if ph, _ := memberProf["phone"].(string); ph != "" {
		t.Fatalf("member leaked phone=%q in GET /users/{uid}", ph)
	}
	if _, hasLock := memberProf["username_locked"]; hasLock {
		t.Fatalf("member should not see other user's username_locked field")
	}

	rrAdminProf := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/users/"+u1.UID, adminTok, nil)
	if rrAdminProf.Code != http.StatusOK {
		t.Fatalf("admin GET /users/{uid}: %d %s", rrAdminProf.Code, rrAdminProf.Body.String())
	}
	var adminProf map[string]any
	_ = json.Unmarshal(rrAdminProf.Body.Bytes(), &adminProf)
	if vis, _ := adminProf["phone_visible"].(bool); !vis || adminProf["phone"] != "13800000001" || adminProf["username"] != "test01" {
		t.Fatalf("admin GET /users/{uid} failed bypass: %+v", adminProf)
	}
	if _, hasLock := adminProf["username_locked"]; !hasLock {
		t.Fatalf("admin GET /users/{uid} should include username_locked")
	}

	// B2. GET /api/v1/contacts
	rrU2Contacts := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/contacts", u2Tok, nil)
	if strings.Contains(rrU2Contacts.Body.String(), "13800000001") {
		t.Fatalf("member /api/v1/contacts leaked hidden phone: %s", rrU2Contacts.Body.String())
	}
	rrAdminContacts := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/contacts", adminTok, nil)
	if !strings.Contains(rrAdminContacts.Body.String(), "13800000001") {
		t.Fatalf("admin /api/v1/contacts missing phone bypass: %s", rrAdminContacts.Body.String())
	}

	// B3. GET /api/v1/groups/{gid}/members
	rrU2Members := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/groups/g_fdb_test_room/members", u2Tok, nil)
	if strings.Contains(rrU2Members.Body.String(), "13800000001") {
		t.Fatalf("member /groups/members leaked hidden phone: %s", rrU2Members.Body.String())
	}
	rrAdminMembers := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/groups/g_fdb_test_room/members", adminTok, nil)
	if !strings.Contains(rrAdminMembers.Body.String(), "13800000001") {
		t.Fatalf("admin /groups/members missing phone bypass: %s", rrAdminMembers.Body.String())
	}

	// B4. GET /api/v1/dialogs
	rrU2Dialogs := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/dialogs", u2Tok, nil)
	if strings.Contains(rrU2Dialogs.Body.String(), "13800000001") {
		t.Fatalf("member /dialogs leaked hidden phone: %s", rrU2Dialogs.Body.String())
	}

	// B5. GET /api/v1/users/search (re-enable allow_add_contact so member can search)
	sys.Features.AllowAddContact = true
	_ = st.UpdateSettings(ctx, sys)
	rrU2Search := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/users/search?q=test01", u2Tok, nil)
	if strings.Contains(rrU2Search.Body.String(), "13800000001") {
		t.Fatalf("member /users/search leaked hidden phone: %s", rrU2Search.Body.String())
	}
	rrAdminSearch := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/users/search?q=test01", adminTok, nil)
	if !strings.Contains(rrAdminSearch.Body.String(), "13800000001") {
		t.Fatalf("admin /users/search missing phone bypass: %s", rrAdminSearch.Body.String())
	}

	// C. Privacy rule contacts + block_user_ids
	_ = st.SetUserPrivacyRule(ctx, u1.UID, models.PrivacyKeyPhoneNumber, models.PrivacyRule{
		Visibility: "contacts",
	})
	gw.invalidateUserPrivacyCache(u1.UID)
	tgContactOK := gw.mapUser(ctx, u1Fresh, u2.UID, false)
	if phone, hasPhone := tgContactOK.GetPhone(); !hasPhone || phone != "8613800000001" {
		t.Fatalf("contacts rule should allow contact u2 to see phone, got (%q, %v)", phone, hasPhone)
	}
	_ = st.SetUserPrivacyRule(ctx, u1.UID, models.PrivacyKeyPhoneNumber, models.PrivacyRule{
		Visibility:   "contacts",
		BlockUserIDs: []string{u2.UID},
	})
	gw.invalidateUserPrivacyCache(u1.UID)
	tgContactBlocked := gw.mapUser(ctx, u1Fresh, u2.UID, false)
	if phone, hasPhone := tgContactBlocked.GetPhone(); hasPhone || phone != "" {
		t.Fatalf("block_user_ids should hide phone even from contact, got (%q, %v)", phone, hasPhone)
	}
}

// 2. TestUsernameOneTimeLockAndAdminUnlock verifies one-time username change lock across
// HTTP REST, MTProto RPCs, help.getAppConfig, and admin single/batch unlock.
func TestUsernameOneTimeLockAndAdminUnlock(t *testing.T) {
	ctx := context.Background()
	gw, st, apiSrv := newRound3TestGateway(t)

	adminU, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	adminTok := r5LoginToken(t, apiSrv, "admin", "Admin123456!")

	// Seed an SMS auto-registered user (u13811112222) with username_locked=false
	hash, _ := bcrypt.GenerateFromPassword([]byte("Pass123456!"), bcrypt.MinCost)
	smsUser := &models.User{
		UID:            "u_r5_sms_01",
		Username:       "u13811112222",
		Phone:          "13811112222",
		Nickname:       "新用户",
		Role:           models.RoleMember,
		PasswordHash:   string(hash),
		Status:         "active",
		UsernameLocked: false,
	}
	if err := st.CreateUser(ctx, smsUser); err != nil {
		t.Fatalf("CreateUser smsUser: %v", err)
	}
	userTok := r5LoginToken(t, apiSrv, "u13811112222", "Pass123456!")
	userSess := newTestLiveSession(smsUser.UID, 51001, 51001)
	adminSess := newTestLiveSession(adminU.UID, 51002, 51002)

	// 1. Before first change: help.getAppConfig & check endpoint both show unlocked + new keys
	appCfg := r5GetAppConfigMap(t, gw, userSess)
	if b, ok := appCfg["fdb_username_locked"].(*tg.JSONBool); !ok || b.Value {
		t.Fatalf("expected fdb_username_locked=false before first change, got %#v", appCfg["fdb_username_locked"])
	}
	if b, ok := appCfg["fdb_username_one_time_only"].(*tg.JSONBool); !ok || !b.Value {
		t.Fatalf("expected fdb_username_one_time_only=true, got %#v", appCfg["fdb_username_one_time_only"])
	}
	if n, ok := appCfg["contact_note_length_limit"].(*tg.JSONNumber); !ok || n.Value != 256 {
		t.Fatalf("expected contact_note_length_limit=256, got %#v", appCfg["contact_note_length_limit"])
	}
	if b, ok := appCfg["getfile_experimental_params"].(*tg.JSONBool); !ok || !b.Value {
		t.Fatalf("expected getfile_experimental_params=true, got %#v", appCfg["getfile_experimental_params"])
	}

	rrCheck1 := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/account/username/check?username=first_custom_01", userTok, nil)
	if rrCheck1.Code != http.StatusOK {
		t.Fatalf("check username 1: %d %s", rrCheck1.Code, rrCheck1.Body.String())
	}
	var chk1 map[string]any
	_ = json.Unmarshal(rrCheck1.Body.Bytes(), &chk1)
	if avail, _ := chk1["available"].(bool); !avail {
		t.Fatalf("expected available=true, got %+v", chk1)
	}
	if locked, _ := chk1["locked"].(bool); locked {
		t.Fatalf("expected locked=false, got %+v", chk1)
	}

	// 2. Invalid regex rejected on HTTP and MTProto
	rrBad := r5HTTPJSON(t, apiSrv, http.MethodPatch, "/api/v1/account/username", userTok, map[string]string{"username": "ab"})
	if rrBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short username, got %d %s", rrBad.Code, rrBad.Body.String())
	}
	if _, err := callRPC(t, gw, userSess, &tg.AccountUpdateUsernameRequest{Username: "bad-name!"}); err == nil {
		t.Fatalf("expected MTProto USERNAME_INVALID for bad regex")
	}

	// 3. First valid HTTP username change succeeds and locks atomically
	rrSet1 := r5HTTPJSON(t, apiSrv, http.MethodPatch, "/api/v1/account/username", userTok, map[string]string{"username": "first_custom_01"})
	if rrSet1.Code != http.StatusOK {
		t.Fatalf("first username change failed: %d %s", rrSet1.Code, rrSet1.Body.String())
	}
	uAfter, _ := st.GetUserByUID(ctx, smsUser.UID)
	if !uAfter.UsernameLocked || uAfter.UsernameChangedAt == nil || uAfter.Username != "first_custom_01" {
		t.Fatalf("expected atomically locked user, got %+v", uAfter)
	}

	// 4. GET /api/v1/auth/me & check & help.getAppConfig reflect locked=true
	rrMe := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/auth/me", userTok, nil)
	var meResp struct {
		User map[string]any `json:"user"`
	}
	_ = json.Unmarshal(rrMe.Body.Bytes(), &meResp)
	if locked, _ := meResp.User["username_locked"].(bool); !locked {
		t.Fatalf("GET /auth/me missing user.username_locked=true: %+v", meResp)
	}
	if _, hasMuted := meResp.User["muted_until"]; !hasMuted {
		t.Fatalf("GET /auth/me missing user.muted_until key: %+v", meResp)
	}
	rrCheck2 := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/account/username/check?username=second_custom_02", userTok, nil)
	var chk2 map[string]any
	_ = json.Unmarshal(rrCheck2.Body.Bytes(), &chk2)
	if locked, _ := chk2["locked"].(bool); !locked {
		t.Fatalf("check username after lock must include locked=true: %+v", chk2)
	}
	appCfgLocked := r5GetAppConfigMap(t, gw, userSess)
	if b, ok := appCfgLocked["fdb_username_locked"].(*tg.JSONBool); !ok || !b.Value {
		t.Fatalf("expected fdb_username_locked=true after first change, got %#v", appCfgLocked["fdb_username_locked"])
	}
	adminAppCfg := r5GetAppConfigMap(t, gw, adminSess)
	if b, ok := adminAppCfg["fdb_username_locked"].(*tg.JSONBool); !ok || b.Value {
		t.Fatalf("admin must never have fdb_username_locked=true, got %#v", adminAppCfg["fdb_username_locked"])
	}

	// 5. Second change blocked on BOTH HTTP (403 USERNAME_CHANGE_LOCKED) and MTProto (400 USERNAME_CHANGE_LOCKED)
	rrSet2 := r5HTTPJSON(t, apiSrv, http.MethodPatch, "/api/v1/account/username", userTok, map[string]string{"username": "second_custom_02"})
	if rrSet2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on locked HTTP username change, got %d %s", rrSet2.Code, rrSet2.Body.String())
	}
	var errBody map[string]any
	_ = json.Unmarshal(rrSet2.Body.Bytes(), &errBody)
	if errBody["code"] != "USERNAME_CHANGE_LOCKED" || errBody["error"] != "用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员" {
		t.Fatalf("unexpected locked error payload: %+v", errBody)
	}
	if _, err := callRPC(t, gw, userSess, &tg.AccountUpdateUsernameRequest{Username: "second_custom_02"}); !tgerr.Is(err, "USERNAME_CHANGE_LOCKED") {
		t.Fatalf("expected MTProto USERNAME_CHANGE_LOCKED on updateUsername, got %v", err)
	}
	if _, err := callRPC(t, gw, userSess, &tg.AccountCheckUsernameRequest{Username: "second_custom_02"}); !tgerr.Is(err, "USERNAME_CHANGE_LOCKED") {
		t.Fatalf("expected MTProto USERNAME_CHANGE_LOCKED on checkUsername, got %v", err)
	}

	// 6. Admin unlocks via PATCH /api/v1/admin/users/{uid} -> user can change via MTProto and re-locks!
	rrUnlock := r5HTTPJSON(t, apiSrv, http.MethodPatch, "/api/v1/admin/users/"+smsUser.UID, adminTok, map[string]any{
		"username_locked": false,
	})
	if rrUnlock.Code != http.StatusOK {
		t.Fatalf("admin unlock failed: %d %s", rrUnlock.Code, rrUnlock.Body.String())
	}
	if _, err := callRPC(t, gw, userSess, &tg.AccountUpdateUsernameRequest{Username: "second_custom_02"}); err != nil {
		t.Fatalf("MTProto updateUsername after admin unlock failed: %v", err)
	}
	uReLocked, _ := st.GetUserByUID(ctx, smsUser.UID)
	if !uReLocked.UsernameLocked || uReLocked.Username != "second_custom_02" {
		t.Fatalf("expected MTProto update to re-lock username, got %+v", uReLocked)
	}

	// 7. POST /api/v1/admin/users accepts optional username_locked=true
	rrCreate := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users", adminTok, map[string]any{
		"username":        "prelocked_user",
		"password":        "Pass123456!",
		"nickname":        "预锁定用户",
		"role":            "member",
		"username_locked": true,
	})
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("admin create user with username_locked failed: %d %s", rrCreate.Code, rrCreate.Body.String())
	}
	createdU, _ := st.GetUserByUsernameOrPhone(ctx, "prelocked_user")
	if createdU == nil || !createdU.UsernameLocked {
		t.Fatalf("expected created user to have username_locked=true, got %+v", createdU)
	}
}

// 3. TestContactRemarkAndNoteMTProtoAndCRMSearch verifies MTProto contacts.addContact,
// contacts.updateContactNote#139f63fb, users.getFullUser Note, mapUser FirstName remark,
// Admin CRM multi-keyword search (教主 / 小猪 / phone), and UTF-8 BOM CSV + valid XLSX export (no 200 cap).
func TestContactRemarkAndNoteMTProtoAndCRMSearch(t *testing.T) {
	ctx := context.Background()
	gw, st, apiSrv := newRound3TestGateway(t)

	adminU, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	adminTok := r5LoginToken(t, apiSrv, "admin", "Admin123456!")
	adminSess := newTestLiveSession(adminU.UID, 52001, 52001)

	// Disable allow_add_contact globally: admin MUST still be able to write remarks & notes!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowAddContact = false
	_ = st.UpdateSettings(ctx, sys)

	u1TGID := gw.idMap.RegisterUser(u1)
	inputU1 := &tg.InputUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}

	const (
		remarkText = "教主【小猪】"
		noteText   = "教主【小猪】南通08-29-亚美15162721664 上级 建钢18606126232"
	)

	// 1. MTProto contacts.addContact stores remark + initial note
	addReq := &tg.ContactsAddContactRequest{
		ID:        inputU1,
		FirstName: remarkText,
		LastName:  "",
		Phone:     "13800000001",
	}
	addReq.SetNote(tg.TextWithEntities{Text: "初始备注"})
	if _, err := callRPC(t, gw, adminSess, addReq); err != nil {
		t.Fatalf("contacts.addContact failed when allow_add_contact=false: %v", err)
	}

	// 2. MTProto contacts.updateContactNote#139f63fb updates friendships.note
	noteRes, err := callRPC(t, gw, adminSess, &tg.ContactsUpdateContactNoteRequest{
		ID:   inputU1,
		Note: tg.TextWithEntities{Text: noteText},
	})
	if err != nil {
		t.Fatalf("contacts.updateContactNote failed: %v", err)
	}
	if _, ok := noteRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from contacts.updateContactNote, got %T", noteRes)
	}

	// 3. Verify users.getFullUser exposes Note and mapUser uses remark as FirstName
	fullRes, err := callRPC(t, gw, adminSess, &tg.UsersGetFullUserRequest{ID: inputU1})
	if err != nil {
		t.Fatalf("users.getFullUser failed: %v", err)
	}
	full := fullRes.(*tg.UsersUserFull)
	gotNote, hasNote := full.FullUser.GetNote()
	if !hasNote || gotNote.Text != noteText {
		t.Fatalf("getFullUser Note mismatch: has=%v text=%q want=%q", hasNote, gotNote.Text, noteText)
	}
	mapped := gw.mapUser(ctx, u1, adminU.UID, false)
	if mapped.FirstName != remarkText || mapped.LastName != "" {
		t.Fatalf("mapUser remark override failed: first=%q last=%q want first=%q", mapped.FirstName, mapped.LastName, remarkText)
	}

	// 4. Admin CRM multi-keyword search: 教主, 小猪, 15162721664, and multi-keyword "教主 建钢"
	for _, query := range []string{"教主", "小猪", "15162721664", "教主 建钢"} {
		rr := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users?q="+strings.ReplaceAll(query, " ", "%20"), adminTok, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("CRM search %q failed: %d %s", query, rr.Code, rr.Body.String())
		}
		var resp struct {
			Users []models.AdminUserCRMRow `json:"users"`
			Total int                      `json:"total"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode CRM search %q: %v", query, err)
		}
		if resp.Total != 1 || len(resp.Users) != 1 || resp.Users[0].UID != u1.UID {
			t.Fatalf("CRM search %q expected test01 only, got total=%d users=%+v", query, resp.Total, resp.Users)
		}
		if len(resp.Users[0].StaffRemarks) != 1 || resp.Users[0].StaffRemarks[0].Remark != remarkText || resp.Users[0].StaffRemarks[0].Note != noteText {
			t.Fatalf("CRM search %q staff_remarks mismatch: %+v", query, resp.Users[0].StaffRemarks)
		}
	}

	// Non-matching AND keyword must return 0
	rrMiss := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users?q=%E6%95%99%E4%B8%BB%20%E4%B8%8D%E5%AD%98%E5%9C%A8", adminTok, nil)
	var missResp struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(rrMiss.Body.Bytes(), &missResp)
	if missResp.Total != 0 {
		t.Fatalf("multi-keyword AND mismatch expected 0, got %d", missResp.Total)
	}

	// 5. CSV export (UTF-8 BOM + exact 15 Chinese headers + note content)
	rrCSV := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users/export?format=csv&q=%E6%95%99%E4%B8%BB", adminTok, nil)
	if rrCSV.Code != http.StatusOK {
		t.Fatalf("CSV export failed: %d %s", rrCSV.Code, rrCSV.Body.String())
	}
	csvRaw := rrCSV.Body.Bytes()
	if len(csvRaw) < 3 || csvRaw[0] != 0xEF || csvRaw[1] != 0xBB || csvRaw[2] != 0xBF {
		t.Fatalf("CSV export missing UTF-8 BOM")
	}
	records, err := csv.NewReader(bytes.NewReader(csvRaw[3:])).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 1 header + 1 data row, got %d", len(records))
	}
	wantHeaders := []string{
		"UID", "用户名", "用户名已锁定", "手机号", "昵称", "角色", "账号状态",
		"禁言截止时间", "禁言原因", "后台备注", "客服/管理员备注汇总(备注人: 备注名 | 备注栏)",
		"邀请码", "邀请人UID", "注册时间", "最后上线",
	}
	if len(records[0]) != len(wantHeaders) {
		t.Fatalf("CSV header count=%d want=%d", len(records[0]), len(wantHeaders))
	}
	for i, h := range wantHeaders {
		if records[0][i] != h {
			t.Fatalf("CSV header[%d]=%q want=%q", i, records[0][i], h)
		}
	}
	if !strings.Contains(records[1][10], remarkText) || !strings.Contains(records[1][10], noteText) {
		t.Fatalf("CSV staff remarks cell missing expected text: %q", records[1][10])
	}

	// 6. XLSX export (valid OOXML zip with Chinese headers and CRM row)
	rrXLSX := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users/export?format=xlsx&q=%E5%B0%8F%E7%8C%AA", adminTok, nil)
	if rrXLSX.Code != http.StatusOK {
		t.Fatalf("XLSX export failed: %d", rrXLSX.Code)
	}
	xlsxBytes := rrXLSX.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(xlsxBytes), int64(len(xlsxBytes)))
	if err != nil {
		t.Fatalf("XLSX is not a valid zip archive: %v", err)
	}
	var sheetXML string
	for _, f := range zr.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("open sheet1.xml: %v", err)
			}
			raw, _ := io.ReadAll(rc)
			_ = rc.Close()
			sheetXML = string(raw)
		}
	}
	if !strings.Contains(sheetXML, "客服/管理员备注汇总(备注人: 备注名 | 备注栏)") || !strings.Contains(sheetXML, noteText) {
		t.Fatalf("XLSX sheet1.xml missing expected Chinese header or CRM note")
	}

	// 7. No 200 cap on export: seed 210 extra users and verify CSV export returns >= 213 rows!
	for i := 0; i < 210; i++ {
		_ = st.CreateUser(ctx, &models.User{
			UID:      fmt.Sprintf("u_bulk_%03d", i),
			Username: fmt.Sprintf("bulkuser_%03d", i),
			Nickname: fmt.Sprintf("批量用户%03d", i),
			Role:     models.RoleMember,
			Status:   "active",
		})
	}
	rrAllCSV := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users/export?format=csv", adminTok, nil)
	allRecs, err := csv.NewReader(bytes.NewReader(rrAllCSV.Body.Bytes()[3:])).ReadAll()
	if err != nil {
		t.Fatalf("parse full CSV: %v", err)
	}
	if len(allRecs) < 214 { // 1 header + >=213 users
		t.Fatalf("export appears capped at 200: got %d rows", len(allRecs))
	}
}

// 4. TestBatchMuteFreezeAndRealtimeClearHistory verifies batch skip safety (super_admin + self),
// audit log creation, mute enforcement across HTTP+MTProto, WS+MTProto real-time clear history
// with audit archiving, and freeze instant kick + login rejection + unfreeze restore.
func TestBatchMuteFreezeAndRealtimeClearHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	gw, st, apiSrv := newRound3TestGateway(t)
	adminU, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")

	// Create a secondary admin (role=admin) so we verify skipping BOTH super_admin AND acting admin!
	hash, _ := bcrypt.GenerateFromPassword([]byte("Admin2Pass!"), bcrypt.MinCost)
	admin2 := &models.User{
		UID:          "u_r5_admin2",
		Username:     "admin2",
		Nickname:     "客服二号",
		Role:         models.RoleAdmin,
		PasswordHash: string(hash),
		Status:       "active",
	}
	if err := st.CreateUser(ctx, admin2); err != nil {
		t.Fatalf("CreateUser admin2: %v", err)
	}
	admin2Tok := r5LoginToken(t, apiSrv, "admin2", "Admin2Pass!")
	u1Tok := r5LoginToken(t, apiSrv, "test01", "Test123456!")
	u1Sess := newTestLiveSession(u1.UID, 53001, 53001)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	// Capture Hub WS events to assert user.muted & history.cleared
	var (
		wsMu       sync.Mutex
		wsEvents   []wshub.Event
		mutedSeen  = make(chan struct{}, 4)
		clearCount atomic.Int32
	)
	apiSrv.Hub().AddEventListener(func(_ []string, ev wshub.Event) {
		wsMu.Lock()
		wsEvents = append(wsEvents, ev)
		wsMu.Unlock()
		if ev.Type == "user.muted" && ev.TargetUID == u1.UID {
			select {
			case mutedSeen <- struct{}{}:
			default:
			}
		}
		if ev.Type == "history.cleared" {
			clearCount.Add(1)
		}
	})

	// A. Batch MUTE with [super_admin, acting admin2, test01] -> MUST skip super_admin & self!
	rrMute := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users/batch", admin2Tok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{adminU.UID, admin2.UID, u1.UID},
		"action":      "mute",
		"params": map[string]any{
			"duration_minutes": 120,
			"reason":           "发送广告违规",
		},
	})
	if rrMute.Code != http.StatusOK {
		t.Fatalf("batch mute failed: %d %s", rrMute.Code, rrMute.Body.String())
	}
	var muteResp struct {
		OK       bool `json:"ok"`
		Matched  int  `json:"matched"`
		Affected int  `json:"affected"`
		Skipped  []struct {
			UID    string `json:"uid"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	_ = json.Unmarshal(rrMute.Body.Bytes(), &muteResp)
	if !muteResp.OK || muteResp.Matched != 3 || muteResp.Affected != 1 || len(muteResp.Skipped) != 2 {
		t.Fatalf("batch mute skip safety failed: %+v", muteResp)
	}

	// Verify WS user.muted event arrived and CRM status=muted filter finds test01
	select {
	case <-mutedSeen:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive WS user.muted event for test01")
	}
	rrMutedList := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/admin/users?status=muted", admin2Tok, nil)
	if !strings.Contains(rrMutedList.Body.String(), u1.UID) {
		t.Fatalf("CRM status=muted did not return muted user: %s", rrMutedList.Body.String())
	}

	// Verify HTTP send blocked with 403 USER_MUTED
	rrSendMuted := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   u2.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "hello while muted"},
	})
	if rrSendMuted.Code != http.StatusForbidden {
		t.Fatalf("expected 403 USER_MUTED on HTTP send, got %d %s", rrSendMuted.Code, rrSendMuted.Body.String())
	}
	var mutedErr map[string]any
	_ = json.Unmarshal(rrSendMuted.Body.Bytes(), &mutedErr)
	if mutedErr["code"] != "USER_MUTED" || !strings.Contains(fmt.Sprint(mutedErr["error"]), "您已被禁言") || mutedErr["muted_until"] == nil {
		t.Fatalf("unexpected USER_MUTED response: %+v", mutedErr)
	}

	// Verify MTProto send blocked with 403 CHAT_WRITE_FORBIDDEN
	if _, err := callRPC(t, gw, u1Sess, &tg.MessagesSendMessageRequest{
		Peer: peerU2, Message: "mtproto muted", RandomID: 530010,
	}); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("expected MTProto CHAT_WRITE_FORBIDDEN when muted, got %v", err)
	}

	// Unmute test01 so we can seed real DM + group messages for clear_history
	rrUnmute := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users/batch", admin2Tok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{u1.UID},
		"action":      "unmute",
	})
	if rrUnmute.Code != http.StatusOK {
		t.Fatalf("batch unmute failed: %d %s", rrUnmute.Code, rrUnmute.Body.String())
	}

	// Send 1v1 DM and 1 group message from test01
	rrDM := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   u2.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "dm to be cleared"},
	})
	if rrDM.Code != http.StatusOK {
		t.Fatalf("seed DM failed: %d %s", rrDM.Code, rrDM.Body.String())
	}
	rrGrp := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"payload":      map[string]any{"type": 1, "text": "group msg to be cleared"},
	})
	if rrGrp.Code != http.StatusOK {
		t.Fatalf("seed group msg failed: %d %s", rrGrp.Code, rrGrp.Body.String())
	}

	// B. Start real MTProto TCP server and connect test02 (for real-time UpdateDeleteMessages/ChannelMessages)
	// AND test01 (to verify instant live disconnect on freeze).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	go func() { _ = gw.Serve(srvCtx, ln) }()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	pubKeys := []telegram.PublicKey{{RSA: &gw.rsaKey.PublicKey}}
	dcList := dcs.List{Options: []tg.DCOption{{ID: 1, IPAddress: host, Port: port}}}

	dmDelCh := make(chan []int, 4)
	chDelCh := make(chan []int, 4)
	disp := tg.NewUpdateDispatcher()
	disp.OnDeleteMessages(func(_ context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		dmDelCh <- u.Messages
		return nil
	})
	disp.OnDeleteChannelMessages(func(_ context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		chDelCh <- u.Messages
		return nil
	})

	u2Ready := make(chan struct{})
	u2Done := make(chan struct{})
	u2Ctx, cancelU2 := context.WithCancel(ctx)
	defer cancelU2()
	go func() {
		defer close(u2Done)
		c := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
			DC:            1,
			DCList:        dcList,
			PublicKeys:    pubKeys,
			Resolver:      dcs.Plain(dcs.PlainOptions{}),
			UpdateHandler: disp,
		})
		_ = c.Run(u2Ctx, func(runCtx context.Context) error {
			if _, err := c.API().AuthSignIn(runCtx, &tg.AuthSignInRequest{
				PhoneNumber: "test02", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
			}); err != nil {
				return err
			}
			close(u2Ready)
			<-runCtx.Done()
			return nil
		})
	}()
	select {
	case <-u2Ready:
	case <-time.After(15 * time.Second):
		t.Fatalf("test02 live MTProto client failed to sign in")
	}

	// Execute batch clear_history (scope=all, keep_audit=true)
	rrClear := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users/batch", admin2Tok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{u1.UID},
		"action":      "clear_history",
		"params": map[string]any{
			"scope":      "all",
			"keep_audit": true,
			"reason":     "违规内容清理",
		},
	})
	if rrClear.Code != http.StatusOK {
		t.Fatalf("batch clear_history failed: %d %s", rrClear.Code, rrClear.Body.String())
	}

	// Verify DB messages deleted AND archived in auditArchive
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	dmMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20)
	if len(dmMsgs) != 0 {
		t.Fatalf("expected 0 remaining DM messages after clear_history, got %d", len(dmMsgs))
	}
	grpMsgs, _ := st.ListChannelMessages(ctx, "g_fdb_test_room", models.ChannelTypeGroup, 20)
	for _, gm := range grpMsgs {
		if gm.FromUID == u1.UID {
			t.Fatalf("expected u1 group messages cleared, still found %+v", gm)
		}
	}
	if archived := st.ArchivedAuditCount(); archived < 2 {
		t.Fatalf("expected >= 2 archived audit messages when keep_audit=true, got %d", archived)
	}
	clearDeadline := time.Now().Add(2 * time.Second)
	for clearCount.Load() < 2 && time.Now().Before(clearDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if clearCount.Load() < 2 {
		t.Fatalf("expected WS history.cleared events for DM & group, got %d", clearCount.Load())
	}

	// Verify test02 live MTProto client received BOTH UpdateDeleteMessages AND UpdateDeleteChannelMessages!
	select {
	case ids := <-dmDelCh:
		if len(ids) == 0 {
			t.Fatalf("empty UpdateDeleteMessages")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for real-time MTProto UpdateDeleteMessages on test02")
	}
	select {
	case ids := <-chDelCh:
		if len(ids) == 0 {
			t.Fatalf("empty UpdateDeleteChannelMessages")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for real-time MTProto UpdateDeleteChannelMessages on test02")
	}
	cancelU2()
	<-u2Done

	// C. Batch FREEZE: kicks live MTProto session, refuses HTTP token, HTTP login, and MTProto login!
	u1Ready := make(chan struct{})
	u1Ctx, cancelU1 := context.WithCancel(ctx)
	defer cancelU1()
	go func() {
		c := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
			DC:         1,
			DCList:     dcList,
			PublicKeys: pubKeys,
			Resolver:   dcs.Plain(dcs.PlainOptions{}),
			NoUpdates:  true,
		})
		_ = c.Run(u1Ctx, func(runCtx context.Context) error {
			if _, err := c.API().AuthSignIn(runCtx, &tg.AuthSignInRequest{
				PhoneNumber: "test01", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
			}); err != nil {
				return err
			}
			close(u1Ready)
			<-runCtx.Done()
			return nil
		})
	}()
	select {
	case <-u1Ready:
	case <-time.After(15 * time.Second):
		t.Fatalf("test01 live MTProto client failed to sign in")
	}

	rrFreeze := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users/batch", admin2Tok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{u1.UID},
		"action":      "freeze",
		"params":      map[string]any{"reason": "风控冻结"},
	})
	if rrFreeze.Code != http.StatusOK {
		t.Fatalf("batch freeze failed: %d %s", rrFreeze.Code, rrFreeze.Body.String())
	}
	// Live MTProto session MUST be evicted immediately
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gw.mu.RLock()
		cnt := len(gw.sessionsByUser[u1.UID])
		gw.mu.RUnlock()
		if cnt == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	gw.mu.RLock()
	leftover := len(gw.sessionsByUser[u1.UID])
	gw.mu.RUnlock()
	if leftover != 0 {
		t.Fatalf("expected 0 live MTProto sessions for frozen test01, got %d", leftover)
	}
	cancelU1()

	// Existing HTTP JWT token rejected with 403 ACCOUNT_FROZEN
	rrFrozenMe := r5HTTPJSON(t, apiSrv, http.MethodGet, "/api/v1/auth/me", u1Tok, nil)
	if rrFrozenMe.Code != http.StatusForbidden || !strings.Contains(rrFrozenMe.Body.String(), "ACCOUNT_FROZEN") {
		t.Fatalf("expected 403 ACCOUNT_FROZEN for existing token, got %d %s", rrFrozenMe.Code, rrFrozenMe.Body.String())
	}
	// HTTP password login rejected with 403 ACCOUNT_FROZEN + Chinese message
	rrFrozenLogin := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "test01", "password": "Test123456!",
	})
	if rrFrozenLogin.Code != http.StatusForbidden || !strings.Contains(rrFrozenLogin.Body.String(), "ACCOUNT_FROZEN") || !strings.Contains(rrFrozenLogin.Body.String(), "账号已冻结，请联系客服解冻") {
		t.Fatalf("expected 403 ACCOUNT_FROZEN on login, got %d %s", rrFrozenLogin.Code, rrFrozenLogin.Body.String())
	}
	// MTProto login rejected with USER_DEACTIVATED_BAN
	freshSess := newTestLiveSession("", 53099, 53099)
	if _, err := callRPC(t, gw, freshSess, &tg.AuthSignInRequest{
		PhoneNumber: "test01", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
	}); !tgerr.Is(err, "USER_DEACTIVATED_BAN") {
		t.Fatalf("expected MTProto USER_DEACTIVATED_BAN on frozen signIn, got %v", err)
	}

	// Verify admin_audit_logs recorded batch operations
	logs, err := st.ListAdminAuditLogs(ctx, 20)
	if err != nil {
		t.Fatalf("ListAdminAuditLogs: %v", err)
	}
	actionsSeen := map[string]bool{}
	for _, l := range logs {
		actionsSeen[l.Action] = true
	}
	for _, wantAct := range []string{"batch_mute", "batch_unmute", "batch_clear_history", "batch_freeze"} {
		if !actionsSeen[wantAct] {
			t.Fatalf("missing audit log entry for %q (got %+v)", wantAct, actionsSeen)
		}
	}

	// Unfreeze restores login
	rrUnfreeze := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/admin/users/batch", admin2Tok, map[string]any{
		"select_mode": "uids",
		"uids":        []string{u1.UID},
		"action":      "unfreeze",
	})
	if rrUnfreeze.Code != http.StatusOK {
		t.Fatalf("batch unfreeze failed: %d %s", rrUnfreeze.Code, rrUnfreeze.Body.String())
	}
	_ = r5LoginToken(t, apiSrv, "test01", "Test123456!")
}

// 5. TestProtectContent1v1AndRestForward verifies 1v1 protect_content on MTProto & HTTP,
// getFullUser NoforwardsMyEnabled/NoforwardsPeerEnabled, mapAuditMessage Noforwards flag,
// MTProto & REST forward rejection (CHAT_FORWARDS_RESTRICTED), dual REST forward schemas,
// and MTProto messages.translateText entity preservation.
func TestProtectContent1v1AndRestForward(t *testing.T) {
	ctx := context.Background()
	gw, st, apiSrv := newRound3TestGateway(t)

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	u1Tok := r5LoginToken(t, apiSrv, "test01", "Test123456!")
	u2Tok := r5LoginToken(t, apiSrv, "test02", "Test123456!")

	sess1 := newTestLiveSession(u1.UID, 54001, 54001)
	sess2 := newTestLiveSession(u2.UID, 54002, 54002)
	u1TGID := gw.idMap.RegisterUser(u1)
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	inputU1 := &tg.InputUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	inputU2 := &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	grp, _ := st.GetGroup(ctx, "g_fdb_test_room")
	grpTGID := gw.idMap.RegisterGroup(grp)
	peerGrp := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}

	// 1. Seed a 1v1 message from u1 -> u2 via HTTP so we have both Go MessageID and TG MsgID
	rrSend := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   u2.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "机密私聊消息"},
	})
	if rrSend.Code != http.StatusOK {
		t.Fatalf("send 1v1 msg: %d %s", rrSend.Code, rrSend.Body.String())
	}
	var sendResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(rrSend.Body.Bytes(), &sendResp)
	goMsgID := sendResp.Message.MessageID
	if goMsgID == "" {
		t.Fatalf("empty message_id in send resp: %s", rrSend.Body.String())
	}
	tgMsgID := gw.idMap.MsgID(goMsgID)

	// 2. Enable 1v1 protect_content via MTProto messages.toggleNoForwards (from u1)
	if _, err := callRPC(t, gw, sess1, &tg.MessagesToggleNoForwardsRequest{
		Peer:    peerU2,
		Enabled: true,
	}); err != nil {
		t.Fatalf("MTProto messages.toggleNoForwards(true) failed: %v", err)
	}

	// Verify users.getFullUser flags on BOTH sides!
	f1Res, err := callRPC(t, gw, sess1, &tg.UsersGetFullUserRequest{ID: inputU2})
	if err != nil {
		t.Fatalf("u1 getFullUser(u2): %v", err)
	}
	f1 := f1Res.(*tg.UsersUserFull).FullUser
	if !f1.NoforwardsMyEnabled || f1.NoforwardsPeerEnabled {
		t.Fatalf("u1 getFullUser flags wrong: my=%v peer=%v", f1.NoforwardsMyEnabled, f1.NoforwardsPeerEnabled)
	}

	f2Res, err := callRPC(t, gw, sess2, &tg.UsersGetFullUserRequest{ID: inputU1})
	if err != nil {
		t.Fatalf("u2 getFullUser(u1): %v", err)
	}
	f2 := f2Res.(*tg.UsersUserFull).FullUser
	if f2.NoforwardsMyEnabled || !f2.NoforwardsPeerEnabled {
		t.Fatalf("u2 getFullUser flags wrong: my=%v peer=%v", f2.NoforwardsMyEnabled, f2.NoforwardsPeerEnabled)
	}

	// Verify mapped history messages have Noforwards=true for BOTH sides
	histRes, err := callRPC(t, gw, sess2, &tg.MessagesGetHistoryRequest{Peer: peerU1, Limit: 10})
	if err != nil {
		t.Fatalf("getHistory: %v", err)
	}
	hist := histRes.(*tg.MessagesMessages)
	if len(hist.Messages) == 0 {
		t.Fatalf("expected 1v1 message in history")
	}
	if !hist.Messages[0].(*tg.Message).Noforwards {
		t.Fatalf("expected mapped 1v1 message to have Noforwards=true")
	}

	// Verify MTProto forwardMessages rejected from BOTH sides with 400 CHAT_FORWARDS_RESTRICTED
	if _, err := callRPC(t, gw, sess1, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2, ToPeer: peerGrp, ID: []int{tgMsgID}, RandomID: []int64{540011},
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected u1 MTProto 1v1 forward rejected with CHAT_FORWARDS_RESTRICTED, got %v", err)
	}
	if _, err := callRPC(t, gw, sess2, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU1, ToPeer: peerGrp, ID: []int{tgMsgID}, RandomID: []int64{540012},
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected u2 MTProto 1v1 forward rejected with CHAT_FORWARDS_RESTRICTED, got %v", err)
	}

	// Verify REST POST /api/v1/messages/forward (web schema) rejected with 403 CHAT_FORWARDS_RESTRICTED
	rrFwdBlocked := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/forward", u2Tok, map[string]any{
		"message_ids":         []string{goMsgID},
		"from_channel_id":     u1.UID,
		"from_channel_type":   1,
		"target_channel_id":   "g_fdb_test_room",
		"target_channel_type": 2,
	})
	if rrFwdBlocked.Code != http.StatusForbidden || !strings.Contains(rrFwdBlocked.Body.String(), "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on REST 1v1 forward, got %d %s", rrFwdBlocked.Code, rrFwdBlocked.Body.String())
	}

	// 3. Disable 1v1 protect_content via HTTP POST /api/v1/messages/toggle-noforwards
	rrToggleOff := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/toggle-noforwards", u1Tok, map[string]any{
		"channel_id":   u2.UID,
		"channel_type": 1,
		"enabled":      false,
	})
	if rrToggleOff.Code != http.StatusOK {
		t.Fatalf("HTTP toggle-noforwards(false) failed: %d %s", rrToggleOff.Code, rrToggleOff.Body.String())
	}
	var togResp struct {
		OK                    bool `json:"ok"`
		NoForwardsMyEnabled   bool `json:"no_forwards_my_enabled"`
		NoForwardsPeerEnabled bool `json:"no_forwards_peer_enabled"`
	}
	_ = json.Unmarshal(rrToggleOff.Body.Bytes(), &togResp)
	if !togResp.OK || togResp.NoForwardsMyEnabled || togResp.NoForwardsPeerEnabled {
		t.Fatalf("unexpected toggle-noforwards(false) resp: %+v", togResp)
	}

	// 4. Now BOTH web schema AND legacy {targets, messages} REST forward succeed!
	rrFwdWeb := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/forward", u2Tok, map[string]any{
		"message_ids":         []string{goMsgID},
		"from_channel_id":     u1.UID,
		"from_channel_type":   1,
		"target_channel_id":   "g_fdb_test_room",
		"target_channel_type": 2,
	})
	if rrFwdWeb.Code != http.StatusOK {
		t.Fatalf("REST web forward after unlock failed: %d %s", rrFwdWeb.Code, rrFwdWeb.Body.String())
	}

	rrFwdLegacy := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/forward", u1Tok, map[string]any{
		"targets":  []map[string]any{{"channel_id": "g_fdb_test_room", "channel_type": 2}},
		"messages": []map[string]any{{"from_name": "test01", "text": "传统转发内容"}},
	})
	if rrFwdLegacy.Code != http.StatusOK {
		t.Fatalf("REST legacy forward failed: %d %s", rrFwdLegacy.Code, rrFwdLegacy.Body.String())
	}

	// 5. Group ProtectContent also rejects REST forward with 403 CHAT_FORWARDS_RESTRICTED
	rrGrpMsg := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/send", u1Tok, map[string]any{
		"channel_id":   "g_fdb_test_room",
		"channel_type": 2,
		"payload":      map[string]any{"type": 1, "text": "群内防转发消息"},
	})
	var grpMsgResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(rrGrpMsg.Body.Bytes(), &grpMsgResp)
	if grpMsgResp.Message.MessageID == "" {
		t.Fatalf("empty group message_id: %s", rrGrpMsg.Body.String())
	}
	protectOn := true
	_, _ = st.UpdateGroupExtra(ctx, "g_fdb_test_room", nil, nil, &protectOn)
	rrGrpFwdBlocked := r5HTTPJSON(t, apiSrv, http.MethodPost, "/api/v1/messages/forward", u2Tok, map[string]any{
		"message_ids":         []string{grpMsgResp.Message.MessageID},
		"from_channel_id":     "g_fdb_test_room",
		"from_channel_type":   2,
		"target_channel_id":   u1.UID,
		"target_channel_type": 1,
	})
	if rrGrpFwdBlocked.Code != http.StatusForbidden || !strings.Contains(rrGrpFwdBlocked.Body.String(), "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on protected group forward, got %d %s", rrGrpFwdBlocked.Code, rrGrpFwdBlocked.Body.String())
	}

	// 6. Companion MTProto messages.translateText UTF-16 entity preservation check
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		txt := ""
		for _, m := range p.Messages {
			if m.Role == "user" {
				txt = m.Content
			}
		}
		txt = strings.ReplaceAll(txt, "Hello", "你好世界")
		txt = strings.ReplaceAll(txt, "bold part", "加粗部分")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": txt}}},
		})
	}))
	defer mockLLM.Close()
	gw.apiSrv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = mockLLM.URL + "/v1/chat/completions"
	sys.TranslateAPIKey = "sk-mtproto-test"
	_ = st.UpdateSettings(ctx, sys)

	srcTxt := "🔥 Hello bold part"
	trRes, err := callRPC(t, gw, sess1, &tg.MessagesTranslateTextRequest{
		ToLang: "zh-CN",
		Text: []tg.TextWithEntities{
			{
				Text: srcTxt,
				Entities: []tg.MessageEntityClass{
					&tg.MessageEntityBold{Offset: r5UTF16Len("🔥 Hello "), Length: r5UTF16Len("bold part")},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("MTProto messages.translateText failed: %v", err)
	}
	trOut := trRes.(*tg.MessagesTranslateResult)
	if len(trOut.Result) != 1 || len(trOut.Result[0].Entities) != 1 {
		t.Fatalf("expected 1 translated result with 1 preserved bold entity, got %+v", trOut.Result)
	}
	boldEnt, ok := trOut.Result[0].Entities[0].(*tg.MessageEntityBold)
	if !ok {
		t.Fatalf("expected *tg.MessageEntityBold, got %T", trOut.Result[0].Entities[0])
	}
	if got := r5UTF16Slice(trOut.Result[0].Text, boldEnt.Offset, boldEnt.Length); got != "加粗部分" {
		t.Fatalf("MTProto translated bold UTF-16 slice=%q want=加粗部分 (full=%q)", got, trOut.Result[0].Text)
	}
}

// 6. TestConcurrentMediaUploadDownloadThroughput verifies per-file upload locking (including >4MB
// disk spill), per-connection bounded concurrent media worker pool + non-media ordering barrier
// over live TCP MTProto, and 50k LRU cache hits on multi-part upload.getFile downloads under -race.
func TestConcurrentMediaUploadDownloadThroughput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	gw, st, _ := newRound3TestGateway(t)
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	u2TGID := gw.idMap.RegisterUser(u2)
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	go func() { _ = gw.Serve(srvCtx, ln) }()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	pubKeys := []telegram.PublicKey{{RSA: &gw.rsaKey.PublicKey}}

	// Build a 4.5 MB file (9 parts x 512 KB) to trigger >4MB disk spill + multi-part download.
	const (
		partSize  = 512 * 1024
		bigParts  = 9
		bigSize   = partSize * bigParts
		smallSize = 64 * 1024
	)
	bigPayload := make([]byte, bigSize)
	for i := range bigPayload {
		bigPayload[i] = byte((i*31 + 17) & 0xFF)
	}
	wantBigSHA := sha256.Sum256(bigPayload)

	round2RunClient(t, ctx, host, port, pubKeys, "test01", "Test123456!", func(runCtx context.Context, client *tg.Client, _ *tg.User) error {
		// 1. Concurrently upload 1 big (4.5 MB, 9 parts -> disk spill) + 5 smaller multi-part files
		// simultaneously on the SAME MTProto TCP connection, exercising connMediaPool & per-file locks!
		const bigFileID int64 = 990001
		var upWG sync.WaitGroup
		var upErr atomic.Value

		// Upload 9 parts of big file concurrently
		for p := 0; p < bigParts; p++ {
			upWG.Add(1)
			go func(partIdx int) {
				defer upWG.Done()
				chunk := bigPayload[partIdx*partSize : (partIdx+1)*partSize]
				if _, err := client.UploadSaveBigFilePart(runCtx, &tg.UploadSaveBigFilePartRequest{
					FileID:         bigFileID,
					FilePart:       partIdx,
					FileTotalParts: bigParts,
					Bytes:          chunk,
				}); err != nil {
					upErr.Store(fmt.Errorf("big part %d: %w", partIdx, err))
				}
			}(p)
		}

		// Simultaneously upload 5 other 2-part files (proves zero global uploadsMu stall or races)
		for f := 0; f < 5; f++ {
			for p := 0; p < 2; p++ {
				upWG.Add(1)
				go func(fileIdx, partIdx int) {
					defer upWG.Done()
					buf := bytes.Repeat([]byte{byte('A' + fileIdx + partIdx)}, smallSize)
					if _, err := client.UploadSaveFilePart(runCtx, &tg.UploadSaveFilePartRequest{
						FileID:   int64(990100 + fileIdx),
						FilePart: partIdx,
						Bytes:    buf,
					}); err != nil {
						upErr.Store(fmt.Errorf("small file %d part %d: %w", fileIdx, partIdx, err))
					}
				}(f, p)
			}
		}
		upWG.Wait()
		if v := upErr.Load(); v != nil {
			return v.(error)
		}

		// 2. Commit the 4.5 MB big file via MessagesSendMedia (non-media RPC waits for barrier)
		sendRes, err := client.MessagesSendMedia(runCtx, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			RandomID: 990555,
			Media: &tg.InputMediaUploadedDocument{
				File: &tg.InputFileBig{
					ID:    bigFileID,
					Parts: bigParts,
					Name:  "nekogram_4_5mb_video.bin",
				},
				MimeType: "application/octet-stream",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: "nekogram_4_5mb_video.bin"},
				},
			},
		})
		if err != nil {
			return fmt.Errorf("MessagesSendMedia big file: %w", err)
		}

		// Extract uploaded tg.Document from Updates
		var doc *tg.Document
		if upds, ok := sendRes.(*tg.Updates); ok {
			for _, u := range upds.Updates {
				if nm, ok := u.(*tg.UpdateNewMessage); ok {
					if m, ok := nm.Message.(*tg.Message); ok {
						if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
							if d, ok := md.Document.(*tg.Document); ok {
								doc = d
							}
						}
					}
				}
			}
		}
		if doc == nil {
			return errors.New("could not extract uploaded Document from MessagesSendMedia response")
		}

		// 3. Concurrently download all 9 parts (512 KB each) via UploadGetFile and verify SHA-256 + LRU hits!
		hitsBefore, _ := gw.MediaCacheStats()
		dlParts := make([][]byte, bigParts)
		var dlWG sync.WaitGroup
		var dlErr atomic.Value
		for p := 0; p < bigParts; p++ {
			dlWG.Add(1)
			go func(partIdx int) {
				defer dlWG.Done()
				res, err := client.UploadGetFile(runCtx, &tg.UploadGetFileRequest{
					Location: &tg.InputDocumentFileLocation{
						ID:            doc.ID,
						AccessHash:    doc.AccessHash,
						FileReference: doc.FileReference,
					},
					Offset: int64(partIdx) * partSize,
					Limit:  partSize,
				})
				if err != nil {
					dlErr.Store(fmt.Errorf("download part %d: %w", partIdx, err))
					return
				}
				uf, ok := res.(*tg.UploadFile)
				if !ok {
					dlErr.Store(fmt.Errorf("part %d unexpected type %T", partIdx, res))
					return
				}
				dlParts[partIdx] = append([]byte(nil), uf.Bytes...)
			}(p)
		}
		dlWG.Wait()
		if v := dlErr.Load(); v != nil {
			return v.(error)
		}

		assembled := make([]byte, 0, bigSize)
		for _, chunk := range dlParts {
			assembled = append(assembled, chunk...)
		}
		gotSHA := sha256.Sum256(assembled)
		if gotSHA != wantBigSHA {
			return fmt.Errorf("downloaded 4.5MB file SHA-256 mismatch (got %d bytes)", len(assembled))
		}

		hitsAfter, _ := gw.MediaCacheStats()
		if hitsAfter-hitsBefore < bigParts {
			return fmt.Errorf("expected >= %d LRU cache hits during multi-part download, got %d", bigParts, hitsAfter-hitsBefore)
		}
		return nil
	})

	// Ensure per-user upload byte counter returned cleanly to 0 for committed file (small uncommitted cleaned on defer)
	gw.cleanupAllUploads()
	if cur := gw.globalUploadBytes.Load(); cur != 0 {
		t.Fatalf("expected globalUploadBytes=0 after cleanup, got %d", cur)
	}
	_ = u1
}
