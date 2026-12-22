package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRetentionFriendsDefaultAndSMSRegistration(t *testing.T) {
	srv, st, h, superToken, superUser := newTestRound2Server(t)

	// 1. Verify defaults: group=3d, private=30d, allow_add_contact=true!
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", "", nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public config failed: %d %s", pubRec.Code, pubRec.Body.String())
	}
	var pubResp struct {
		GroupDays   int                 `json:"group_message_retention_days"`
		PrivateDays int                 `json:"private_message_retention_days"`
		Features    models.FeatureFlags `json:"features"`
	}
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubResp)
	if pubResp.GroupDays != 3 || pubResp.PrivateDays != 30 {
		t.Fatalf("expected default retention group=3 private=30, got group=%d private=%d", pubResp.GroupDays, pubResp.PrivateDays)
	}
	if !pubResp.Features.AllowAddContact {
		t.Fatalf("expected default allow_add_contact=true for ordinary members")
	}

	// 2. Ordinary members can add each other by default, and Admin can toggle it OFF immediately.
	aliceToken, alice := createAndLoginRound2User(t, h, superToken, "alice_ret", "AlicePass123", models.RoleMember)
	_, bob := createAndLoginRound2User(t, h, superToken, "bob_ret", "BobPass123", models.RoleMember)

	addRec := doReq(t, h, http.MethodPost, "/api/v1/contacts/add", aliceToken, map[string]any{
		"peer_uid": bob.UID,
	})
	if addRec.Code != http.StatusOK {
		t.Fatalf("expected ordinary member add contact 200 by default, got %d %s", addRec.Code, addRec.Body.String())
	}
	// Admin disables allow_add_contact -> ordinary member immediately blocked with 403!
	_, carol := createAndLoginRound2User(t, h, superToken, "carol_ret", "CarolPass123", models.RoleMember)
	toggleRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", superToken, map[string]any{
		"features": map[string]any{"allow_add_contact": false},
	})
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("admin disable allow_add_contact failed: %d %s", toggleRec.Code, toggleRec.Body.String())
	}
	blockedAdd := doReq(t, h, http.MethodPost, "/api/v1/contacts/add", aliceToken, map[string]any{
		"peer_uid": carol.UID,
	})
	if blockedAdd.Code != http.StatusForbidden {
		t.Fatalf("expected add contact 403 when admin turned OFF allow_add_contact, got %d %s", blockedAdd.Code, blockedAdd.Body.String())
	}

	// 3. Message auto-retention sweep: group > 3 days & private > 30 days deleted; fresh & Saved Messages preserved!
	now := time.Now()
	oldGroup := &models.AuditMessage{
		MessageID:   "m_grp_old",
		ChannelID:   "g_ret_1",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"4 days old group msg"}`,
		CreatedAt:   now.Add(-4 * 24 * time.Hour),
	}
	freshGroup := &models.AuditMessage{
		MessageID:   "m_grp_fresh",
		ChannelID:   "g_ret_1",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"2 days old group msg"}`,
		CreatedAt:   now.Add(-2 * 24 * time.Hour),
	}
	oldDM := &models.AuditMessage{
		MessageID:   "m_dm_old",
		ChannelID:   canonicalPersonChannel(alice.UID, bob.UID),
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"31 days old DM"}`,
		CreatedAt:   now.Add(-31 * 24 * time.Hour),
	}
	freshDM := &models.AuditMessage{
		MessageID:   "m_dm_fresh",
		ChannelID:   canonicalPersonChannel(alice.UID, bob.UID),
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"10 days old DM"}`,
		CreatedAt:   now.Add(-10 * 24 * time.Hour),
	}
	oldSaved := &models.AuditMessage{
		MessageID:   "m_saved_old",
		ChannelID:   canonicalPersonChannel(alice.UID, alice.UID),
		ChannelType: models.ChannelTypePerson,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"90 days old Saved Messages note"}`,
		CreatedAt:   now.Add(-90 * 24 * time.Hour),
	}
	for _, m := range []*models.AuditMessage{oldGroup, freshGroup, oldDM, freshDM, oldSaved} {
		if err := st.SaveAuditMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	srv.runRetentionSweep(context.Background(), now)

	if _, err := st.GetMessageByID(context.Background(), "m_grp_old"); err == nil {
		t.Fatalf("expected 4-day-old group message to be auto-deleted")
	}
	if _, err := st.GetMessageByID(context.Background(), "m_grp_fresh"); err != nil {
		t.Fatalf("expected 2-day-old group message to be retained")
	}
	if _, err := st.GetMessageByID(context.Background(), "m_dm_old"); err == nil {
		t.Fatalf("expected 31-day-old DM message to be auto-deleted")
	}
	if _, err := st.GetMessageByID(context.Background(), "m_dm_fresh"); err != nil {
		t.Fatalf("expected 10-day-old DM message to be retained")
	}
	if _, err := st.GetMessageByID(context.Background(), "m_saved_old"); err != nil {
		t.Fatalf("expected Saved Messages to be exempt from 30-day auto-deletion")
	}

	// Admin lowers group retention to 1 day and private retention to 7 days -> freshGroup (2d) & freshDM (10d) now deleted!
	retUpdate := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", superToken, map[string]any{
		"group_message_retention_days":   1,
		"private_message_retention_days": 7,
	})
	if retUpdate.Code != http.StatusOK {
		t.Fatalf("update retention days failed: %d %s", retUpdate.Code, retUpdate.Body.String())
	}
	srv.runRetentionSweep(context.Background(), now)
	if _, err := st.GetMessageByID(context.Background(), "m_grp_fresh"); err == nil {
		t.Fatalf("expected 2-day-old group message deleted after lowering retention to 1 day")
	}
	if _, err := st.GetMessageByID(context.Background(), "m_dm_fresh"); err == nil {
		t.Fatalf("expected 10-day-old DM deleted after lowering retention to 7 days")
	}

	// 4. Mock v2sms.aspx gateway: verify Asia/Shanghai timestamp, lowercase MD5 sign, template % replacement, overage, webhook & SMS registration!
	var (
		smsMu       sync.Mutex
		lastCode    string
		lastContent string
		sendCount   int
	)
	reSixDigits := regexp.MustCompile(`\d{6}`)
	mockSMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		action := r.FormValue("action")
		userid := r.FormValue("userid")
		ts := r.FormValue("timestamp")
		sign := r.FormValue("sign")
		expectedSign := smsGatewaySign("demoacct", "demopass999", ts)
		if userid != "617" || sign != expectedSign || len(ts) != 14 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ReturnStatus": "Faild",
				"Message":      "用户名或密码错误",
			})
			return
		}
		switch action {
		case "send":
			content := r.FormValue("content")
			smsMu.Lock()
			sendCount++
			lastContent = content
			lastCode = reSixDigits.FindString(content)
			smsMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ReturnStatus":  "Success",
				"Message":       "ok",
				"RemainPoint":   8888,
				"TaskID":        1001,
				"SuccessCounts": 1,
			})
		case "overage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ReturnStatus": "Success",
				"Message":      "",
				"Payinfo":      "预付费",
				"Overage":      8888,
				"SendTotal":    120,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer mockSMS.Close()

	// Admin configures SMS gateway & switches registration_mode to sms_open (allow loopback mock in test)
	srv.SetAllowLocalProxyTargetsForTest(true)
	cfgSMS := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", superToken, map[string]any{
		"registration_mode": models.RegModeSMSOpen,
		"sms_enabled":       true,
		"sms_gateway_url":   mockSMS.URL + "/v2sms.aspx?action=send",
		"sms_userid":        "617",
		"sms_account":       "demoacct",
		"sms_password":      "demopass999",
		"sms_template":      "【测试签名】您的验证码是%，5分钟内有效。请勿泄露给他人。",
	})
	if cfgSMS.Code != http.StatusOK {
		t.Fatalf("configure SMS settings failed: %d %s", cfgSMS.Code, cfgSMS.Body.String())
	}
	if strings.Contains(cfgSMS.Body.String(), "demopass999") {
		t.Fatalf("SMS password must NEVER be echoed back in admin settings response!")
	}
	if !strings.Contains(cfgSMS.Body.String(), `"sms_password_configured":true`) {
		t.Fatalf("expected sms_password_configured:true in admin response: %s", cfgSMS.Body.String())
	}

	// Verify /api/v1/config/public exposes sms_register_required=true and NEVER leaks credentials!
	pubAfter := doReq(t, h, http.MethodGet, "/api/v1/config/public", "", nil)
	if strings.Contains(pubAfter.Body.String(), "demopass999") || strings.Contains(pubAfter.Body.String(), "demoacct") {
		t.Fatalf("SMS credentials leaked on /api/v1/config/public!")
	}
	if !strings.Contains(pubAfter.Body.String(), `"sms_register_required":true`) {
		t.Fatalf("expected sms_register_required:true on /api/v1/config/public, got %s", pubAfter.Body.String())
	}

	// Verify Admin SMS overage query works via normalized base URL even though ?action=send was saved!
	ovRec := doReq(t, h, http.MethodGet, "/api/v1/admin/sms/overage", superToken, nil)
	if ovRec.Code != http.StatusOK || !strings.Contains(ovRec.Body.String(), `"overage":8888`) {
		t.Fatalf("expected overage 8888, got %d %s", ovRec.Code, ovRec.Body.String())
	}

	// Register without SMS code MUST fail
	noSmsReg := doReq(t, h, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"phone":    "13800138001",
		"password": "UserPass123",
	})
	if noSmsReg.Code != http.StatusBadRequest {
		t.Fatalf("expected register without SMS code to fail 400, got %d %s", noSmsReg.Code, noSmsReg.Body.String())
	}

	// Send SMS code
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/auth/sms/send", "", map[string]any{
		"phone": "13800138001",
		"scene": "register",
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send SMS failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	smsMu.Lock()
	codeSent := lastCode
	contentSent := lastContent
	smsMu.Unlock()
	if len(codeSent) != 6 || !strings.Contains(contentSent, "【测试签名】您的验证码是"+codeSent+"，5分钟内有效。") {
		t.Fatalf("unexpected rendered SMS content: %q (code=%q)", contentSent, codeSent)
	}

	// Immediate second send MUST be rejected by 60s cooldown (429)
	spamRec := doReq(t, h, http.MethodPost, "/api/v1/auth/sms/send", "", map[string]any{
		"phone": "13800138001",
		"scene": "register",
	})
	if spamRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 60s cooldown 429, got %d %s", spamRec.Code, spamRec.Body.String())
	}

	// Wrong SMS code MUST fail
	badCodeReg := doReq(t, h, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"phone":    "13800138001",
		"sms_code": "000000",
		"password": "UserPass123",
	})
	if badCodeReg.Code == http.StatusOK || badCodeReg.Code == http.StatusCreated {
		t.Fatalf("expected wrong SMS code to fail, got %d", badCodeReg.Code)
	}

	// Valid SMS code + optional admin invite code succeeds & auto-adds superadmin friend!
	adminInv, _ := st.EnsureAdminInviteCode(context.Background(), superUser.UID)
	okReg := doReq(t, h, http.MethodPost, "/api/v1/auth/register", "", map[string]any{
		"phone":       "13800138001",
		"sms_code":    codeSent,
		"nickname":    "短信新用户",
		"password":    "UserPass123",
		"invite_code": adminInv.Code,
	})
	if okReg.Code != http.StatusOK && okReg.Code != http.StatusCreated {
		t.Fatalf("SMS register failed: %d %s", okReg.Code, okReg.Body.String())
	}
	var regResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(okReg.Body.Bytes(), &regResp)
	if regResp.User.Phone != "13800138001" || regResp.User.Username != "13800138001" {
		t.Fatalf("expected registered user phone/username=13800138001, got %+v", regResp.User)
	}
	if !st.IsFriend(context.Background(), regResp.User.UID, superUser.UID) {
		t.Fatalf("expected optional admin invite code to auto-add admin as mutual friend")
	}

	// Verify SMS webhook status report signature & "OK" reply
	tsStr := fmt.Sprintf("%d", time.Now().Unix())
	whRec := doReq(t, h, http.MethodPost, "/api/v1/webhooks/sms/report", "", map[string]any{
		"Account": "demoacct",
		"Time":    tsStr,
		"Sign":    smsWebhookSign("demoacct", tsStr),
		"Datas": []map[string]any{
			{"Mobile": "13800138001", "Status": "10", "MsgId": "1001", "Desc": "成功"},
		},
	})
	if whRec.Code != http.StatusOK || whRec.Body.String() != "OK" {
		t.Fatalf("expected webhook 200 OK, got %d %q", whRec.Code, whRec.Body.String())
	}

	// Verify admin SMS logs captured send + status report with masked phone
	logsRec := doReq(t, h, http.MethodGet, "/api/v1/admin/sms/logs", superToken, nil)
	if logsRec.Code != http.StatusOK || !strings.Contains(logsRec.Body.String(), "138****8001") {
		t.Fatalf("expected masked phone in SMS logs, got %d %s", logsRec.Code, logsRec.Body.String())
	}
	_ = sendCount
}
