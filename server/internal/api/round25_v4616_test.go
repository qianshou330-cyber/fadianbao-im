package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"
)

func r25MakeJPEGBytes(t *testing.T, w, h int, col color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, col)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// TestRound25_SRV02_GroupClearHistoryAntiRecallAndSoftRecall verifies Decision 3A for REST POST /api/v1/history/clear
// plus R25-SRV-14 message_ids population on WS history.cleared.
func TestRound25_SRV02_GroupClearHistoryAntiRecallAndSoftRecall(t *testing.T) {
	ctx := context.Background()
	srv, st, hub, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_gowner", "r25gowner", models.RoleMember)
	memTok := seedRound24UserAndToken(t, srv, st, "u_r25_gmem", "r25gmem", models.RoleMember)
	adminTok := seedRound24UserAndToken(t, srv, st, "u_r25_gadm", "r25gadm", models.RoleSuperAdmin)
	_ = memTok

	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	sys.AntiRecallPolicy = models.PolicyAllUsers
	sys.AdminBypassFlags = true
	sys.Features.AllowClearHistory = true
	_ = st.UpdateSettings(ctx, sys)

	grp := &models.Group{
		GroupID:    "g_r25_clear",
		Name:       "R25 Clear Group",
		OwnerUID:   "u_r25_gowner",
		MemberUIDs: []string{"u_r25_gowner", "u_r25_gmem", "u_r25_gadm"},
		CreatedAt:  time.Now().UTC().Add(-time.Hour),
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_clr_1",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r25_gmem",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"evidence message"}`,
		CreatedAt:   time.Now().UTC().Add(-10 * time.Minute),
	})

	var mu sync.Mutex
	var gotClearEvts []wshub.Event
	hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "history.cleared" {
			mu.Lock()
			gotClearEvts = append(gotClearEvts, evt)
			mu.Unlock()
		}
	})

	// Group owner (non-sysadmin) clears group history under active anti-recall -> MUST NOT physically delete!
	rec := doReq(t, h, http.MethodPost, "/api/v1/messages/clear-history", ownerTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner clear expected 200, got %d %s", rec.Code, rec.Body.String())
	}

	// Audit record MUST remain intact in store and be marked is_recalled=true
	am, err := st.GetAuditMessage(ctx, "msg_r25_clr_1")
	if err != nil || am == nil || !am.IsRecalled {
		t.Fatalf("R25-SRV-02 regression: audit message physically deleted or not soft-recalled: am=%+v err=%v", am, err)
	}
	// Ordinary member sees cleared history via watermark
	memMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, "u_r25_gmem", grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(memMsgs) != 0 {
		t.Fatalf("expected ordinary member to see 0 messages after soft clear, got %d", len(memMsgs))
	}
	// System admin still sees the full audit message!
	admMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, "u_r25_gadm", grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(admMsgs) != 1 || admMsgs[0].MessageID != "msg_r25_clr_1" {
		t.Fatalf("R25-SRV-02 regression: sysadmin lost anti-recall audit history: %+v", admMsgs)
	}
	// WS event must contain message_ids (R25-SRV-14)
	mu.Lock()
	evCount := len(gotClearEvts)
	var firstPayload map[string]any
	if evCount > 0 {
		_ = json.Unmarshal(gotClearEvts[0].Payload, &firstPayload)
	}
	mu.Unlock()
	if evCount == 0 {
		t.Fatalf("expected history.cleared WS event")
	}
	if mids, _ := firstPayload["message_ids"].([]any); len(mids) != 1 || mids[0] != "msg_r25_clr_1" {
		t.Fatalf("R25-SRV-14: expected message_ids=[msg_r25_clr_1] in history.cleared payload, got %+v", firstPayload)
	}

	// System admin with AdminBypassFlags CAN physically delete when clearing
	recAdm := doReq(t, h, http.MethodPost, "/api/v1/messages/clear-history", adminTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
	})
	if recAdm.Code != http.StatusOK {
		t.Fatalf("sysadmin clear expected 200, got %d %s", recAdm.Code, recAdm.Body.String())
	}
	if amAfter, err := st.GetAuditMessage(ctx, "msg_r25_clr_1"); err == nil && amAfter != nil {
		t.Fatalf("expected sysadmin physical clear to remove audit row, still got %+v", amAfter)
	}
}

// TestRound25_SRV03_SettingsAndRuntimeSSRFProtection verifies SSRF blocking on both settings save and runtime calls.
func TestRound25_SRV03_SettingsAndRuntimeSSRFProtection(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	adminTok := seedRound24UserAndToken(t, srv, st, "u_r25_ssrf_adm", "r25ssrfadm", models.RoleSuperAdmin)

	badURLs := []string{
		"http://127.0.0.1:8080/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:9000/secret",
		"http://10.0.0.1/admin",
		"file:///etc/passwd",
		"ftp://example.com/sms",
	}
	fields := []string{"translate_api_url", "sms_gateway_url", "sms_status_url", "sms_call_url"}
	for _, field := range fields {
		for _, bad := range badURLs {
			rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
				field: bad,
			})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("R25-SRV-03: expected 400 rejecting %s=%q, got %d %s", field, bad, rec.Code, rec.Body.String())
			}
		}
	}

	// Runtime SSRF enforcement even if loopback URL was persisted directly in DB
	var hitCount int
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","choices":[{"message":{"content":"PWNED"}}]}`))
	}))
	defer evilSrv.Close()

	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = evilSrv.URL + "/v1/chat/completions"
	sys.TranslateAPIKey = "sk-test"
	sys.SMSEnabled = true
	sys.SMSGatewayURL = evilSrv.URL + "/v2sms.aspx"
	sys.SMSUserID = "1"
	sys.SMSAccount = "a"
	sys.SMSPassword = "p"
	_ = st.UpdateSettings(ctx, sys)

	_, engine := srv.TranslateText(ctx, "hello world", "zh-CN")
	if engine == "openai" || hitCount > 0 {
		t.Fatalf("R25-SRV-03: TranslateText reached loopback SSRF target! engine=%s hits=%d", engine, hitCount)
	}
	if _, err := srv.TranscribeAudio(ctx, []byte("OggSdummy"), "audio/ogg"); err == nil || hitCount > 0 {
		t.Fatalf("R25-SRV-03: TranscribeAudio reached loopback SSRF target! err=%v hits=%d", err, hitCount)
	}
	if _, smsErr := srv.SendAuthCode(ctx, "203.0.113.10", "13900009999", true); smsErr == nil || hitCount > 0 {
		t.Fatalf("R25-SRV-03: SMSManager reached loopback SSRF target! smsErr=%v hits=%d", smsErr, hitCount)
	}
}

// TestRound25_SRV04_AutoDeleteSingleSourceAndDisableWhenPolicyOff verifies PUT /channels/prefs TTL sync
// and allowing ttl=0 disable when allow_auto_delete=false.
func TestRound25_SRV04_AutoDeleteSingleSourceAndDisableWhenPolicyOff(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_ttl_o", "r25ttlo", models.RoleMember)
	grp := &models.Group{
		GroupID:    "g_r25_ttl",
		Name:       "TTL Group",
		OwnerUID:   "u_r25_ttl_o",
		MemberUIDs: []string{"u_r25_ttl_o"},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)

	// 1. PUT /api/v1/channels/prefs updates grp.HistoryTTLSec via SetChannelThemeAndTTL
	rec := doReq(t, h, http.MethodPut, "/api/v1/channels/prefs", ownerTok, map[string]any{
		"channel_id":          grp.GroupID,
		"channel_type":        models.ChannelTypeGroup,
		"auto_delete_ttl_sec": 3600,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("UpsertChannelPref expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	gAfter, _ := st.GetGroup(ctx, grp.GroupID)
	if gAfter.HistoryTTLSec != 3600 {
		t.Fatalf("R25-SRV-04: expected grp.HistoryTTLSec=3600 after UpsertChannelPref, got %d", gAfter.HistoryTTLSec)
	}

	// 2. Disable allow_auto_delete globally -> enabling (>0) MUST fail 403, disabling (0) MUST succeed 200!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowAutoDelete = false
	_ = st.UpdateSettings(ctx, sys)

	recEnable := doReq(t, h, http.MethodPost, "/api/v1/channels/auto-delete", ownerTok, map[string]any{
		"channel_id":          grp.GroupID,
		"channel_type":        models.ChannelTypeGroup,
		"auto_delete_ttl_sec": 86400,
	})
	if recEnable.Code != http.StatusForbidden {
		t.Fatalf("expected 403 enabling auto-delete when policy off, got %d", recEnable.Code)
	}
	recDisable := doReq(t, h, http.MethodPost, "/api/v1/channels/auto-delete", ownerTok, map[string]any{
		"channel_id":          grp.GroupID,
		"channel_type":        models.ChannelTypeGroup,
		"auto_delete_ttl_sec": 0,
	})
	if recDisable.Code != http.StatusOK {
		t.Fatalf("R25-SRV-04: expected 200 disabling auto-delete (ttl=0) when policy off, got %d %s", recDisable.Code, recDisable.Body.String())
	}
	gOff, _ := st.GetGroup(ctx, grp.GroupID)
	if gOff.HistoryTTLSec != 0 {
		t.Fatalf("expected grp.HistoryTTLSec=0 after disable, got %d", gOff.HistoryTTLSec)
	}
}

// TestRound25_SRV05_CanUserAccessMediaFileFixes verifies anti-recall media download, public pre_history_hidden,
// exact banned UID check, and exact file ID boundary (no prefix collision).
func TestRound25_SRV05_CanUserAccessMediaFileFixes(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newRound24APITestEnv(t)
	defer srv.Shutdown()

	for _, uid := range []string{"u_r25_m1", "u_r25_m2", "u_r25_stranger", "u_r25_late", "u_r25_admin", "u_1", "uX1"} {
		_ = st.CreateUser(ctx, &models.User{UID: uid, Username: uid, Nickname: uid, Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC()})
	}

	// 1. Recalled media download under keep_with_notice + all_users vs hide_member_revoke
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_r25_rec", UploaderUID: "u_r25_m1", Kind: "image", StorageKey: "rec.jpg",
	})
	dmCh := auditChannelKey("u_r25_m1", "u_r25_m2", models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_rec",
		ChannelID:   dmCh,
		ChannelType: models.ChannelTypePerson,
		FromUID:     "u_r25_m1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"f_r25_rec","url":"/api/v1/media/f_r25_rec"}`,
		IsRecalled:  true,
		CreatedAt:   time.Now().UTC().Add(-5 * time.Minute),
	})

	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	sys.AntiRecallPolicy = models.PolicyAllUsers
	_ = st.UpdateSettings(ctx, sys)
	if ok, err := st.CanUserAccessMediaFile(ctx, "u_r25_m2", "f_r25_rec"); err != nil || !ok {
		t.Fatalf("R25-SRV-05: expected keep_with_notice+all_users to allow recalled media download, ok=%v err=%v", ok, err)
	}

	sys.AntiRecallMode = models.AntiRecallModeHideMemberRevoke
	_ = st.UpdateSettings(ctx, sys)
	if ok, err := st.CanUserAccessMediaFile(ctx, "u_r25_m2", "f_r25_rec"); err != nil || ok {
		t.Fatalf("expected hide_member_revoke to deny recalled media download, ok=%v err=%v", ok, err)
	}

	// 2. Public group with pre_history_hidden=true denies non-members & late joiners, allows group admin
	pubGrp := &models.Group{
		GroupID:          "g_r25_pub_hid",
		Name:             "Public Hidden PreHistory",
		PublicUsername:   "pub_hid_r25",
		OwnerUID:         "u_r25_m1",
		MemberUIDs:       []string{"u_r25_m1"},
		PreHistoryHidden: true,
		CreatedAt:        time.Now().UTC().Add(-2 * time.Hour),
	}
	_ = st.CreateGroup(ctx, pubGrp)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_r25_hid", UploaderUID: "u_r25_m1", Kind: "image", StorageKey: "hid.jpg",
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_hid",
		ChannelID:   pubGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r25_m1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"f_r25_hid"}`,
		CreatedAt:   time.Now().UTC().Add(-1 * time.Hour),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r25_stranger", "f_r25_hid"); ok {
		t.Fatalf("R25-SRV-05: non-member MUST NOT access media in public pre_history_hidden group")
	}
	_ = st.AddGroupMembers(ctx, pubGrp.GroupID, []string{"u_r25_late", "u_r25_admin"})
	_ = st.SetGroupAdmin(ctx, pubGrp.GroupID, "u_r25_admin", "u_r25_m1", "admin", nil, "")
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r25_late", "f_r25_hid"); ok {
		t.Fatalf("R25-SRV-05: late regular member MUST NOT access pre-join media")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r25_admin", "f_r25_hid"); !ok {
		t.Fatalf("R25-SRV-05: group admin MUST be exempt from pre_history_hidden media block")
	}

	// 3. Exact file ID boundary (no prefix collision: f_1 vs f_10) & exact banned UID (u_1 vs uX1)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_1", UploaderUID: "u_r25_m1", Kind: "image", StorageKey: "f1.jpg"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_10", UploaderUID: "u_r25_m1", Kind: "image", StorageKey: "f10.jpg"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_msg_10", UploaderUID: "u_r25_m1", Kind: "image", StorageKey: "fmsg10.jpg"})
	pubOpen := &models.Group{
		GroupID:        "g_r25_pub_open",
		Name:           "Public Open",
		PublicUsername: "pub_open_r25",
		OwnerUID:       "u_r25_m1",
		MemberUIDs:     []string{"u_r25_m1"},
		AvatarURL:      "/api/v1/media/f_10",
		CreatedAt:      time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, pubOpen)
	_ = st.AddGroupBan(ctx, pubOpen.GroupID, "u_1")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_open_10",
		ChannelID:   pubOpen.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r25_m1",
		MsgType:     models.MsgTypeImage,
		PayloadJSON: `{"file_id":"f_msg_10"}`,
		CreatedAt:   time.Now().UTC(),
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_r25_stranger", "f_1"); ok {
		t.Fatalf("R25-SRV-05: prefix collision! /api/v1/media/f_10 granted access to private f_1")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, "u_1", "f_msg_10"); ok {
		t.Fatalf("expected banned user u_1 denied f_msg_10")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, "uX1", "f_msg_10"); !ok {
		t.Fatalf("R25-SRV-05: non-banned user uX1 was falsely matched against banned u_1")
	}
}

// TestRound25_SRV06_RESTPreHistoryHiddenAndForwardGuard verifies non-member denial, admin exemption,
// and REST forward / requireMessageAccess blocking of hidden pre-history.
func TestRound25_SRV06_RESTPreHistoryHiddenAndForwardGuard(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_p6_o", "r25p6o", models.RoleMember)
	lateTok := seedRound24UserAndToken(t, srv, st, "u_r25_p6_late", "r25p6late", models.RoleMember)
	gAdmTok := seedRound24UserAndToken(t, srv, st, "u_r25_p6_gadm", "r25p6gadm", models.RoleMember)
	strangerTok := seedRound24UserAndToken(t, srv, st, "u_r25_p6_str", "r25p6str", models.RoleMember)
	_ = ownerTok

	grp := &models.Group{
		GroupID:          "g_r25_p6",
		Name:             "P6 Hidden Group",
		PublicUsername:   "p6_hidden_grp",
		OwnerUID:         "u_r25_p6_o",
		MemberUIDs:       []string{"u_r25_p6_o"},
		PreHistoryHidden: true,
		CreatedAt:        time.Now().UTC().Add(-2 * time.Hour),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_p6_old",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r25_p6_o",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"secret before join"}`,
		CreatedAt:   time.Now().UTC().Add(-1 * time.Hour),
	})

	// Non-member sees 0 messages in ListChannelMessagesKeysetForViewer
	strMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, "u_r25_p6_str", grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(strMsgs) != 0 {
		t.Fatalf("R25-SRV-06: non-member saw %d hidden pre-history messages in public group!", len(strMsgs))
	}

	// Late regular member & late group admin join now
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{"u_r25_p6_late", "u_r25_p6_gadm"})
	_ = st.SetGroupAdmin(ctx, grp.GroupID, "u_r25_p6_gadm", "u_r25_p6_o", "admin", nil, "")

	// Late regular member CANNOT see or forward pre-join message
	lateMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, "u_r25_p6_late", grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(lateMsgs) != 0 {
		t.Fatalf("expected late member to see 0 pre-join messages, got %d", len(lateMsgs))
	}
	fwdLate := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", lateTok, map[string]any{
		"message_ids":         []string{"msg_r25_p6_old"},
		"target_channel_id":   "u_r25_p6_late",
		"target_channel_type": models.ChannelTypePerson,
	})
	if fwdLate.Code == http.StatusOK {
		t.Fatalf("R25-SRV-06: late member bypassed pre_history_hidden via REST forward! body=%s", fwdLate.Body.String())
	}

	// Group admin IS exempt from pre_history_hidden and CAN see & forward!
	admMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, "u_r25_p6_gadm", grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(admMsgs) != 1 {
		t.Fatalf("R25-SRV-06: group admin should see pre-join messages, got %d", len(admMsgs))
	}
	fwdAdm := doReq(t, h, http.MethodPost, "/api/v1/messages/forward", gAdmTok, map[string]any{
		"message_ids":         []string{"msg_r25_p6_old"},
		"target_channel_id":   "u_r25_p6_gadm",
		"target_channel_type": models.ChannelTypePerson,
	})
	if fwdAdm.Code != http.StatusOK {
		t.Fatalf("R25-SRV-06: group admin forward failed: %d %s", fwdAdm.Code, fwdAdm.Body.String())
	}
	_ = strangerTok
}

// TestRound25_SRV08_SessionAuxiliaryIsolationAndHousekeeping verifies Decision 2A across REST sessions & housekeeping.
func TestRound25_SRV08_SessionAuxiliaryIsolationAndHousekeeping(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	tok := seedRound24UserAndToken(t, srv, st, "u_r25_s8", "r25s8", models.RoleMember)
	now := time.Now().UTC()

	// Seed auxiliary cross-DC session, >24h unconfirmed session, and >1h idle historical auxiliary session
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "mt_aux_1",
		UID:          "u_r25_s8",
		DeviceName:   "FaDianBao Client",
		Platform:     "MTProto-Aux",
		IsAuxiliary:  true,
		CreatedAt:    now,
		LastActiveAt: now,
	})
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_unconf_old",
		UID:          "u_r25_s8",
		DeviceName:   "Old Phone",
		Platform:     "iOS",
		Unconfirmed:  true,
		CreatedAt:    now.Add(-30 * time.Hour),
		LastActiveAt: now.Add(-30 * time.Hour),
	})
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "mt_hist_aux_idle",
		UID:          "u_r25_s8",
		DeviceName:   "FaDianBao Client",
		Platform:     "MTProto",
		CreatedAt:    now.Add(-3 * time.Hour),
		LastActiveAt: now.Add(-2 * time.Hour),
	})

	// GET /api/v1/account/sessions MUST return ONLY the real active web session!
	rec := doReq(t, h, http.MethodGet, "/api/v1/account/sessions", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /account/sessions: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Sessions []models.UserSession `json:"sessions"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != "sess_u_r25_s8" {
		t.Fatalf("R25-SRV-08: expected only primary session, got %+v", resp.Sessions)
	}

	// CreateSession unconfirmed cap tightened to 10
	for i := 0; i < 15; i++ {
		_ = st.CreateSession(ctx, &models.UserSession{
			SessionID:    fmt.Sprintf("sess_u25_%02d", i),
			UID:          "u_r25_s8",
			DeviceName:   fmt.Sprintf("Dev %d", i),
			Platform:     "web",
			Unconfirmed:  true,
			CreatedAt:    now.Add(time.Duration(i) * time.Second),
			LastActiveAt: now.Add(time.Duration(i) * time.Second),
		})
	}
	allSess, _ := st.ListSessions(ctx, "u_r25_s8")
	unconfCount := 0
	for _, s := range allSess {
		if s.Unconfirmed && s.RevokedAt == nil {
			unconfCount++
		}
	}
	if unconfCount > 10 {
		t.Fatalf("R25-SRV-08: expected unconfirmed sessions capped <=10, got %d", unconfCount)
	}

	// RunSafeHousekeepingBatch prunes expired unconfirmed (>24h) and idle historical auxiliary (>1h)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_hk_unconf",
		UID:          "u_r25_s8",
		DeviceName:   "Stale Unconf",
		Platform:     "web",
		Unconfirmed:  true,
		CreatedAt:    now.Add(-48 * time.Hour),
		LastActiveAt: now.Add(-48 * time.Hour),
	})
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_hk_histaux",
		UID:          "u_r25_s8",
		DeviceName:   "FaDianBao Client",
		Platform:     "MTProto",
		CreatedAt:    now.Add(-3 * time.Hour),
		LastActiveAt: now.Add(-2 * time.Hour),
	})
	hkStats, err := st.RunSafeHousekeepingBatch(ctx, now, 100)
	if err != nil {
		t.Fatalf("RunSafeHousekeepingBatch: %v", err)
	}
	if hkStats.PrunedUserSessions < 2 {
		t.Fatalf("R25-SRV-08: expected housekeeping to prune >=2 stale unconfirmed/hist-aux sessions, got %+v", hkStats)
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_hk_unconf"); !rev {
		t.Fatalf("expected >24h unconfirmed session revoked by housekeeping")
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_hk_histaux"); !rev {
		t.Fatalf("expected >1h idle historical auxiliary session revoked by housekeeping")
	}
	if rev, _ := st.IsSessionRevoked(ctx, "sess_u_r25_s8"); rev {
		t.Fatalf("primary active session MUST NOT be revoked by housekeeping")
	}
}

// TestRound25_SRV09_FailClosedQRAndSessionlessJWT verifies fail-closed QR accept, sensitive endpoints,
// and stopping sliding refresh on empty-SessionID JWTs.
func TestRound25_SRV09_FailClosedQRAndSessionlessJWT(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	_ = seedRound24UserAndToken(t, srv, st, "u_r25_s9", "r25s9", models.RoleMember)
	u, _ := st.GetUserByUID(ctx, "u_r25_s9")
	sessionlessTok, _ := srv.signJWTWithSession(u, "")
	missingDBTok, _ := srv.signJWTWithSession(u, "sess_does_not_exist")

	// Sessionless JWT rejected on sensitive endpoints
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/auth/qr/accept", map[string]any{"token": "dGVzdA=="}},
		{http.MethodPost, "/api/v1/account/password", map[string]any{"current_password": "old", "new_password": "newpassword123"}},
		{http.MethodDelete, "/api/v1/account/sessions/sess_u_r25_s9", nil},
		{http.MethodPost, "/api/v1/account/sessions/revoke-others", nil},
		{http.MethodPatch, "/api/v1/account/sessions/sess_u_r25_s9", map[string]any{"action": "confirm"}},
		{http.MethodPost, "/api/v1/auth/refresh", nil},
	} {
		rec := doReq(t, h, tc.method, tc.path, sessionlessTok, tc.body)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Fatalf("R25-SRV-09: expected 401/403 for sessionless JWT on %s %s, got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Fail-closed QR accept when DB session row is missing (401/403) or unconfirmed (403)!
	qrRec := doReq(t, h, http.MethodPost, "/api/v1/auth/qr/accept", missingDBTok, map[string]any{"token": "dGVzdA=="})
	if qrRec.Code != http.StatusForbidden && qrRec.Code != http.StatusUnauthorized {
		t.Fatalf("R25-SRV-09: expected fail-closed 401/403 on QR accept with missing DB session, got %d %s", qrRec.Code, qrRec.Body.String())
	}
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:   "sess_unconf_qr",
		UID:         "u_r25_s9",
		Unconfirmed: true,
		CreatedAt:    time.Now().UTC(),
		LastActiveAt: time.Now().UTC(),
	})
	unconfTok, _ := srv.signJWTWithSession(u, "sess_unconf_qr")
	qrUnconfRec := doReq(t, h, http.MethodPost, "/api/v1/auth/qr/accept", unconfTok, map[string]any{"token": "dGVzdA=="})
	if qrUnconfRec.Code != http.StatusForbidden {
		t.Fatalf("R25-SRV-09: expected 403 on QR accept from unconfirmed session, got %d %s", qrUnconfRec.Code, qrUnconfRec.Body.String())
	}

	// Sliding refresh header MUST NOT be emitted for sessionless JWT even when near expiry!
	nearExpTok, _ := srv.signJWTWithSessionAndTTL(u, "", 10*24*time.Hour)
	meRec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", nearExpTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/me: %d", meRec.Code)
	}
	if meRec.Header().Get("X-Fdb-Refresh-Token") != "" {
		t.Fatalf("R25-SRV-09: sessionless JWT received sliding X-Fdb-Refresh-Token!")
	}
}

func (s *Server) signJWTWithSessionAndTTL(u *models.User, sessionID string, ttl time.Duration) (string, error) {
	claims := Claims{
		UID:       u.UID,
		Username:  u.Username,
		Role:      u.Role,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.cfg.JWTSecret))
}

// TestRound25_SRV11_MiniAppWSTicketLiveReverifyAndSanitized502 verifies live user/session/role re-verification
// on WS ticket upgrade and generic 502 on upstream dial error.
func TestRound25_SRV11_MiniAppWSTicketLiveReverifyAndSanitized502(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()
	srv.SetAllowLocalProxyTargetsForTest(true)

	admTok := seedRound24UserAndToken(t, srv, st, "u_r25_ma_adm", "r25maadm", models.RoleSuperAdmin)
	app := &models.MiniApp{
		Title:          "R25 Admin WS App",
		Slug:           "r25_admin_ws",
		URL:            "http://127.0.0.1:1/app",
		WSRelayEnabled: true,
		WSUpstreamURL:  "ws://127.0.0.1:1/secret-internal-ws-path",
		Visibility:     "admin_only",
		Enabled:        true,
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}

	ts := httptest.NewServer(h)
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	issueTicket := func() string {
		rec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/ws-ticket", app.ID), admTok, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("issue ws-ticket failed: %d %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Ticket string `json:"ticket"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp.Ticket
	}

	// 1. Dead upstream returns generic 502 without leaking WSUpstreamURL
	t1 := issueTicket()
	_, resp1, err1 := websocket.Dial(ctx, fmt.Sprintf("%s/api/v1/mini-apps/%d/ws?ticket=%s", wsBase, app.ID, t1), nil)
	if err1 == nil {
		t.Fatalf("expected dial error on dead upstream")
	}
	if resp1 == nil || resp1.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on dead upstream, got resp=%v err=%v", resp1, err1)
	}
	var body1 bytes.Buffer
	_, _ = body1.ReadFrom(resp1.Body)
	if strings.Contains(body1.String(), "secret-internal-ws-path") || strings.Contains(body1.String(), "127.0.0.1:1") {
		t.Fatalf("R25-SRV-11: upstream WS URL leaked in 502 response: %q", body1.String())
	}

	// 2. Demoting admin AFTER ticket issuance MUST reject WS upgrade with 403!
	t2 := issueTicket()
	memRole := models.RoleMember
	_, _ = st.AdminUpdateUser(ctx, "u_r25_ma_adm", nil, &memRole, nil, nil, nil)
	_, resp2, _ := websocket.Dial(ctx, fmt.Sprintf("%s/api/v1/mini-apps/%d/ws?ticket=%s", wsBase, app.ID, t2), nil)
	if resp2 == nil || resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("R25-SRV-11: demoted user MUST be rejected with 403, got %v", resp2)
	}

	// 3. Restoring admin and revoking session MUST reject WS upgrade with 401!
	admRole := models.RoleSuperAdmin
	_, _ = st.AdminUpdateUser(ctx, "u_r25_ma_adm", nil, &admRole, nil, nil, nil)
	t3 := issueTicket()
	_ = st.RevokeSession(ctx, "u_r25_ma_adm", "sess_u_r25_ma_adm")
	_, resp3, _ := websocket.Dial(ctx, fmt.Sprintf("%s/api/v1/mini-apps/%d/ws?ticket=%s", wsBase, app.ID, t3), nil)
	if resp3 == nil || resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("R25-SRV-11: revoked session MUST be rejected with 401, got %v", resp3)
	}
}

// TestRound25_SRV12_GroupSendRestrictionsOnTodoTopicsComments verifies broadcast/mute enforcement on todos, topics, and comments.
func TestRound25_SRV12_GroupSendRestrictionsOnTodoTopicsComments(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_s12_o", "r25s12o", models.RoleMember)
	memTok := seedRound24UserAndToken(t, srv, st, "u_r25_s12_m", "r25s12m", models.RoleMember)

	bcastCh := &models.Group{
		GroupID:    "g_r25_bcast",
		Name:       "Broadcast Channel",
		Kind:       "channel",
		OwnerUID:   "u_r25_s12_o",
		MemberUIDs: []string{"u_r25_s12_o", "u_r25_s12_m"},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, bcastCh)

	// Non-admin member cannot create todo or forum topic in broadcast channel
	rTodo := doReq(t, h, http.MethodPost, "/api/v1/todos", memTok, map[string]any{
		"channel_id":   bcastCh.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"title":        "Hack Todo",
		"items":        []string{"Item 1"},
	})
	if rTodo.Code != http.StatusForbidden {
		t.Fatalf("R25-SRV-12: expected 403 for todo in broadcast channel, got %d %s", rTodo.Code, rTodo.Body.String())
	}

	rTopic := doReq(t, h, http.MethodPost, "/api/v1/groups/"+bcastCh.GroupID+"/topics", memTok, map[string]any{
		"title": "Hack Topic",
	})
	if rTopic.Code != http.StatusForbidden {
		t.Fatalf("R25-SRV-12: expected 403 for topic in broadcast channel, got %d %s", rTopic.Code, rTopic.Body.String())
	}

	// Commenting on non-existent post returns 404; muted member commenting on real post returns 403; oversized returns 400
	discGrp := &models.Group{
		GroupID:    "g_r25_disc",
		Name:       "Discussion Group",
		OwnerUID:   "u_r25_s12_o",
		MemberUIDs: []string{"u_r25_s12_o", "u_r25_s12_m"},
		IsMutedAll: true,
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, discGrp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_r25_post",
		ChannelID:   discGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     "u_r25_s12_o",
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"Channel post"}`,
		CreatedAt:   time.Now().UTC(),
	})

	rBadPost := doReq(t, h, http.MethodPost, "/api/v1/channels/"+discGrp.GroupID+"/posts/nonexistent_post/comments", ownerTok, map[string]any{
		"text": "hello",
	})
	if rBadPost.Code != http.StatusNotFound {
		t.Fatalf("R25-SRV-12: expected 404 commenting on nonexistent post, got %d %s", rBadPost.Code, rBadPost.Body.String())
	}
	rMutedCmt := doReq(t, h, http.MethodPost, "/api/v1/channels/"+discGrp.GroupID+"/posts/msg_r25_post/comments", memTok, map[string]any{
		"text": "muted comment",
	})
	if rMutedCmt.Code != http.StatusForbidden {
		t.Fatalf("R25-SRV-12: expected 403 for muted member commenting, got %d %s", rMutedCmt.Code, rMutedCmt.Body.String())
	}
	rHugeCmt := doReq(t, h, http.MethodPost, "/api/v1/channels/"+discGrp.GroupID+"/posts/msg_r25_post/comments", ownerTok, map[string]any{
		"text": strings.Repeat("A", MaxMessageTextRunes+50),
	})
	if rHugeCmt.Code != http.StatusBadRequest {
		t.Fatalf("R25-SRV-12: expected 400 for oversized comment, got %d %s", rHugeCmt.Code, rHugeCmt.Body.String())
	}
}

// TestRound25_SRV14_AdminDeleteGroupWSEvent verifies admin group deletion emits group.deleted WS event.
func TestRound25_SRV14_AdminDeleteGroupWSEvent(t *testing.T) {
	ctx := context.Background()
	srv, st, hub, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	admTok := seedRound24UserAndToken(t, srv, st, "u_r25_dadm", "r25dadm", models.RoleSuperAdmin)
	_ = seedRound24UserAndToken(t, srv, st, "u_r25_dmem", "r25dmem", models.RoleMember)
	grp := &models.Group{
		GroupID:    "g_r25_admdel",
		Name:       "To Be Deleted",
		OwnerUID:   "u_r25_dmem",
		MemberUIDs: []string{"u_r25_dmem"},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)

	var mu sync.Mutex
	var gotDeleted bool
	hub.AddEventListener(func(uids []string, evt wshub.Event) {
		if evt.Type == "group.deleted" && evt.ChannelID == grp.GroupID {
			mu.Lock()
			gotDeleted = true
			mu.Unlock()
		}
	})

	rec := doReq(t, h, http.MethodDelete, "/api/v1/admin/groups/"+grp.GroupID, admTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin delete group: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	ok := gotDeleted
	mu.Unlock()
	if !ok {
		t.Fatalf("R25-SRV-14: expected group.deleted WS event on admin group deletion")
	}
}

// TestRound25_SRV15_OSSSyncedResetHeadObjectAndRetryCursor verifies derivative OSS reset, HeadObject eviction guard,
// and dead-row quarantine + cursor pagination preventing RunOSSRetryBatch starvation.
func TestRound25_SRV15_OSSSyncedResetHeadObjectAndRetryCursor(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newRound24APITestEnv(t)
	defer srv.Shutdown()

	mockOSS := newMockOSSV4Server(t, "r25-bucket", "cn-hongkong", "ak", "sk")
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour)

	// 1. UpdateMediaFileMetadata adding ThumbKey MUST reset OSSSynced=false!
	mf1 := &models.MediaFile{
		FileID: "mf_r25_deriv", UploaderUID: "u1", StorageKey: "deriv.jpg", OSSSynced: true, CreatedAt: oldTime,
	}
	_ = st.SaveMediaFile(ctx, mf1)
	mf1.ThumbKey = "deriv_m.jpg"
	_ = st.UpdateMediaFileMetadata(ctx, mf1)
	got1, _ := st.GetMediaFile(ctx, "mf_r25_deriv")
	if got1.OSSSynced {
		t.Fatalf("R25-SRV-15: UpdateMediaFileMetadata with new ThumbKey MUST reset OSSSynced=false")
	}

	// 2. EvictOldLocalMediaCache refuses to delete local file when HeadObject returns 404 and flips OSSSynced=false!
	pMissingOSS := filepath.Join(srv.cfg.MediaDir, "missing_in_oss.bin")
	_ = os.WriteFile(pMissingOSS, []byte("precious-local-data"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "mf_r25_no_oss", UploaderUID: "u1", StorageKey: "missing_in_oss.bin", OSSSynced: true, CreatedAt: oldTime,
	})
	evicted, _ := srv.EvictOldLocalMediaCache(ctx, time.Hour, 0)
	if evicted != 0 {
		t.Fatalf("R25-SRV-15: expected 0 evicted when OSS HeadObject returns 404, got %d", evicted)
	}
	if _, err := os.Stat(pMissingOSS); err != nil {
		t.Fatalf("R25-SRV-15: local file deleted even though OSS HeadObject was 404!")
	}
	gotMissing, _ := st.GetMediaFile(ctx, "mf_r25_no_oss")
	if gotMissing.OSSSynced {
		t.Fatalf("R25-SRV-15: expected OSSSynced flipped back to false when OSS object missing")
	}

	// 3. RunOSSRetryBatch quarantines dead rows (missing local + OSS 404) and still syncs later healthy unsynced rows!
	for i := 0; i < 60; i++ {
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      fmt.Sprintf("mf_dead_%03d", i),
			UploaderUID: "u1",
			StorageKey:  fmt.Sprintf("gone_%03d.bin", i),
			OSSSynced:   false,
			CreatedAt:   oldTime.Add(time.Duration(i) * time.Second),
		})
	}
	healthyPath := filepath.Join(srv.cfg.MediaDir, "healthy_tail.bin")
	_ = os.WriteFile(healthyPath, []byte("healthy-bytes"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "mf_healthy_tail",
		UploaderUID: "u1",
		StorageKey:  "healthy_tail.bin",
		OSSSynced:   false,
		CreatedAt:   time.Now().UTC(),
	})

	_, synced, _, retryErr := srv.RunOSSRetryBatch(ctx, 20)
	if retryErr != nil || synced < 1 {
		t.Fatalf("R25-SRV-15: RunOSSRetryBatch starved behind dead rows! synced=%d err=%v", synced, retryErr)
	}
	gotHealthy, _ := st.GetMediaFile(ctx, "mf_healthy_tail")
	if !gotHealthy.OSSSynced {
		t.Fatalf("R25-SRV-15: healthy tail row was not synced past 60 dead rows!")
	}
}

// TestRound25_SRV16_RESTUploadSameUserDedupAndBlobIsolation verifies same-user dedup, cross-user isolation,
// custom poster bypass, and cross-kind non-overwrite.
func TestRound25_SRV16_RESTUploadSameUserDedupAndBlobIsolation(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	aliceTok := seedRound24UserAndToken(t, srv, st, "u_r25_up_a", "r25upa", models.RoleMember)
	bobTok := seedRound24UserAndToken(t, srv, st, "u_r25_up_b", "r25upb", models.RoleMember)

	upload := func(tok, kind, name string, payload, poster []byte) (models.MediaFile, bool) {
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		_ = mw.WriteField("kind", kind)
		p, _ := mw.CreateFormFile("file", name)
		_, _ = p.Write(payload)
		if len(poster) > 0 {
			pp, _ := mw.CreateFormFile("poster", "poster.jpg")
			_, _ = pp.Write(poster)
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s failed: %d %s", kind, rec.Code, rec.Body.String())
		}
		var out struct {
			File         models.MediaFile `json:"file"`
			Deduplicated bool             `json:"deduplicated"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.File, out.Deduplicated
	}

	jpgBytes := r25MakeJPEGBytes(t, 64, 64, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	f1, d1 := upload(aliceTok, "image", "a.jpg", jpgBytes, nil)
	f2, d2 := upload(aliceTok, "image", "a_dup.jpg", jpgBytes, nil)
	if d1 || !d2 || f1.FileID != f2.FileID {
		t.Fatalf("expected same-user identical image to dedup: f1=%s(%v) f2=%s(%v)", f1.FileID, d1, f2.FileID, d2)
	}

	// Cross-user identical bytes MUST NOT deduplicate and MUST get isolated StorageKey containing FileID!
	fBob, dBob := upload(bobTok, "image", "bob.jpg", jpgBytes, nil)
	if dBob || fBob.FileID == f1.FileID {
		t.Fatalf("R25-SRV-16: cross-user upload erroneously deduplicated: bob=%s(%v)", fBob.FileID, dBob)
	}
	mfA, _ := st.GetMediaFile(ctx, f1.FileID)
	mfB, _ := st.GetMediaFile(ctx, fBob.FileID)
	if mfA.StorageKey == mfB.StorageKey || !strings.Contains(mfB.StorageKey, mfB.FileID) {
		t.Fatalf("R25-SRV-16: expected isolated fileID-scoped StorageKey, alice=%q bob=%q", mfA.StorageKey, mfB.StorageKey)
	}

	// Cross-kind identical bytes by same user MUST get distinct isolated StorageKeys (no overwrite!)
	fDoc, dDoc := upload(aliceTok, "file", "raw.jpg", jpgBytes, nil)
	if dDoc || fDoc.FileID == f1.FileID {
		t.Fatalf("expected cross-kind upload not to dedup")
	}
	mfDoc, _ := st.GetMediaFile(ctx, fDoc.FileID)
	if mfDoc.StorageKey == mfA.StorageKey {
		t.Fatalf("R25-SRV-16: cross-kind upload collided on StorageKey %q", mfDoc.StorageKey)
	}

	// Custom poster upload skips dedup!
	posterJPG := r25MakeJPEGBytes(t, 32, 32, color.RGBA{R: 10, G: 200, B: 10, A: 255})
	vidPayload := []byte("00000020ftypisom00000200isomiso2mp41fakevideo")
	v1, _ := upload(aliceTok, "video", "v1.mp4", vidPayload, nil)
	v2, dV2 := upload(aliceTok, "video", "v2.mp4", vidPayload, posterJPG)
	if dV2 || v2.FileID == v1.FileID {
		t.Fatalf("R25-SRV-16: video upload with custom poster erroneously deduplicated")
	}
}

// TestRound25_SRV20_BroadcastLiveRecheckConcurrencyAndShutdown verifies mid-flight ban re-check,
// concurrent retry 409, per-user cap 429, and Shutdown() cancellation.
func TestRound25_SRV20_BroadcastLiveRecheckConcurrencyAndShutdown(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_bc_o", "r25bco", models.RoleMember)
	for i := 1; i <= 3; i++ {
		uid := fmt.Sprintf("u_r25_bc_t%d", i)
		_ = seedRound24UserAndToken(t, srv, st, uid, fmt.Sprintf("r25bct%d", i), models.RoleMember)
		_ = st.AddFriend(ctx, "u_r25_bc_o", uid, "")
		_ = st.AddFriend(ctx, uid, "u_r25_bc_o", "")
	}

	// 1. Start a throttled broadcast and immediately try concurrent /retry -> MUST return 409 Conflict!
	rec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", ownerTok, map[string]any{
		"title":         "Throttled Test",
		"template_text": "Hi {nickname}",
		"media_type":    models.MsgTypeText,
		"throttle_ms":   200,
		"targets": []map[string]any{
			{"channel_id": "u_r25_bc_t1", "channel_type": models.ChannelTypePerson, "target_name": "T1"},
			{"channel_id": "u_r25_bc_t2", "channel_type": models.ChannelTypePerson, "target_name": "T2"},
			{"channel_id": "u_r25_bc_t3", "channel_type": models.ChannelTypePerson, "target_name": "T3"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create broadcast: %d %s", rec.Code, rec.Body.String())
	}
	var bcResp struct {
		Task models.BroadcastTask `json:"task"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bcResp)
	taskID := bcResp.Task.ID

	retryRec := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks/"+taskID+"/retry", ownerTok, nil)
	if retryRec.Code != http.StatusConflict {
		t.Fatalf("R25-SRV-20: expected 409 Conflict on concurrent broadcast retry, got %d %s", retryRec.Code, retryRec.Body.String())
	}

	// Ban owner mid-flight -> remaining targets MUST fail instead of sending!
	bannedSt := "banned"
	_, _ = st.AdminUpdateUser(ctx, "u_r25_bc_o", nil, nil, &bannedSt, nil, nil)

	// Wait briefly for throttled task to complete
	deadline := time.Now().Add(3 * time.Second)
	var finalTask *models.BroadcastTask
	for time.Now().Before(deadline) {
		tCur, _ := st.GetBroadcastTask(ctx, "u_r25_bc_o", taskID)
		if tCur != nil && tCur.Status != "running" {
			finalTask = tCur
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if finalTask == nil || finalTask.FailedCount == 0 {
		t.Fatalf("R25-SRV-20: expected mid-flight banned owner to fail remaining targets, got %+v", finalTask)
	}

	// 2. Active broadcast cap per user -> 429 Too Many Requests
	activeSt := "active"
	_, _ = st.AdminUpdateUser(ctx, "u_r25_bc_o", nil, nil, &activeSt, nil, nil)
	for i := 0; i < maxActiveBroadcastsPerUser; i++ {
		if code, msg := srv.tryAcquireBroadcastRun("u_r25_bc_o", fmt.Sprintf("fake_task_%d", i)); code != 0 {
			t.Fatalf("acquire %d failed: %d %s", i, code, msg)
		}
	}
	if code, _ := srv.tryAcquireBroadcastRun("u_r25_bc_o", "fake_task_overflow"); code != http.StatusTooManyRequests {
		t.Fatalf("R25-SRV-20: expected 429 when exceeding maxActiveBroadcastsPerUser, got %d", code)
	}
	for i := 0; i < maxActiveBroadcastsPerUser; i++ {
		srv.releaseBroadcastRun("u_r25_bc_o", fmt.Sprintf("fake_task_%d", i))
	}

	// 3. Shutdown cancels lifecycleContext and interrupts running broadcast cleanly
	rec2 := doReq(t, h, http.MethodPost, "/api/v1/broadcast/tasks", ownerTok, map[string]any{
		"title":         "Shutdown Interrupt",
		"template_text": "Ping",
		"media_type":    models.MsgTypeText,
		"throttle_ms":   500,
		"targets": []map[string]any{
			{"channel_id": "u_r25_bc_t1", "channel_type": models.ChannelTypePerson, "target_name": "T1"},
			{"channel_id": "u_r25_bc_t2", "channel_type": models.ChannelTypePerson, "target_name": "T2"},
		},
	})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("create broadcast 2: %d", rec2.Code)
	}
	var bcResp2 struct {
		Task models.BroadcastTask `json:"task"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &bcResp2)
	srv.Shutdown()
	deadline2 := time.Now().Add(2 * time.Second)
	var interruptedTask *models.BroadcastTask
	for time.Now().Before(deadline2) {
		tCur, _ := st.GetBroadcastTask(ctx, "u_r25_bc_o", bcResp2.Task.ID)
		if tCur != nil && tCur.Status != "running" {
			interruptedTask = tCur
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if interruptedTask == nil || interruptedTask.Status != "interrupted" {
		t.Fatalf("R25-SRV-20: expected Shutdown() to mark throttled broadcast interrupted, got %+v", interruptedTask)
	}
}

// TestRound25_SRV21_CallPrivacyPhoneCallEnforced verifies PrivacyKeyPhoneCall enforcement in REST/WebRTC call validation.
func TestRound25_SRV21_CallPrivacyPhoneCallEnforced(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowVoiceCall = true
	sys.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	_ = st.UpdateSettings(ctx, sys)

	callerTok := seedRound24UserAndToken(t, srv, st, "u_r25_c1", "r25c1", models.RoleMember)
	_ = seedRound24UserAndToken(t, srv, st, "u_r25_c2", "r25c2", models.RoleMember)
	_ = st.AddFriend(ctx, "u_r25_c1", "u_r25_c2", "")
	_ = st.AddFriend(ctx, "u_r25_c2", "u_r25_c1", "")

	// Callee sets phoneCall=nobody
	_ = st.SetUserPrivacyRule(ctx, "u_r25_c2", models.PrivacyKeyPhoneCall, models.PrivacyRule{Visibility: "nobody"})

	rec := doReq(t, h, http.MethodPost, "/api/v1/calls/mtproto/request", callerTok, map[string]any{
		"callee_uid": "u_r25_c2",
		"g_a_hash":   strings.Repeat("ab", 32),
		"is_video":   false,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("R25-SRV-21: expected 403 when callee phoneCall=nobody, got %d %s", rec.Code, rec.Body.String())
	}

	// Switch to everybody -> allowed!
	_ = st.SetUserPrivacyRule(ctx, "u_r25_c2", models.PrivacyKeyPhoneCall, models.PrivacyRule{Visibility: "everybody"})
	recOK := doReq(t, h, http.MethodPost, "/api/v1/calls/mtproto/request", callerTok, map[string]any{
		"callee_uid": "u_r25_c2",
		"g_a_hash":   strings.Repeat("ab", 32),
		"is_video":   false,
	})
	if recOK.Code != http.StatusOK && recOK.Code != http.StatusCreated {
		t.Fatalf("expected call allowed once phoneCall=everybody, got %d %s", recOK.Code, recOK.Body.String())
	}
}

// TestRound25_SRV23_StoryEveryoneVisibilityOwnerExpiredGateAndReindex verifies story "everyone" visibility,
// owner include_expired gating, and ReindexMissingMTProtoMsgIDs covering user_stories.
func TestRound25_SRV23_StoryEveryoneVisibilityOwnerExpiredGateAndReindex(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()

	ownerTok := seedRound24UserAndToken(t, srv, st, "u_r25_st_o", "r25sto", models.RoleMember)
	viewerTok := seedRound24UserAndToken(t, srv, st, "u_r25_st_v", "r25stv", models.RoleMember)
	now := time.Now().UTC()

	// Active story with privacy="everyone"
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r25_active",
		UserUID:   "u_r25_st_o",
		MediaType: "photo",
		MediaURL:  "/api/v1/media/f_st_1",
		Caption:   "public everyone story",
		Privacy:   "everyone",
		CreatedAt: now.Add(-time.Hour),
		ExpiresAt: now.Add(23 * time.Hour),
	})
	// Expired story
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r25_expired",
		UserUID:   "u_r25_st_o",
		MediaType: "photo",
		MediaURL:  "/api/v1/media/f_st_2",
		Caption:   "expired story",
		Privacy:   "everyone",
		CreatedAt: now.Add(-48 * time.Hour),
		ExpiresAt: now.Add(-24 * time.Hour),
	})

	// 1. Non-contact viewer sees privacy="everyone" story via REST
	vRec := doReq(t, h, http.MethodGet, "/api/v1/stories/peer/u_r25_st_o", viewerTok, nil)
	if vRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /stories/peer: %d %s", vRec.Code, vRec.Body.String())
	}
	if !strings.Contains(vRec.Body.String(), "st_r25_active") {
		t.Fatalf("R25-SRV-23: non-contact viewer could not see privacy=everyone story: %s", vRec.Body.String())
	}

	// 2. Owner GET /stories/peer excludes expired by default, includes ONLY when include_expired=1
	oDef := doReq(t, h, http.MethodGet, "/api/v1/stories/peer/u_r25_st_o", ownerTok, nil)
	if strings.Contains(oDef.Body.String(), "st_r25_expired") {
		t.Fatalf("R25-SRV-23: owner default /stories/peer leaked expired story: %s", oDef.Body.String())
	}
	oAll := doReq(t, h, http.MethodGet, "/api/v1/stories/peer/u_r25_st_o?include_expired=1", ownerTok, nil)
	if !strings.Contains(oAll.Body.String(), "st_r25_expired") {
		t.Fatalf("R25-SRV-23: owner /stories/peer?include_expired=1 should include expired story: %s", oAll.Body.String())
	}

	// 3. Stories have valid MTProto msg IDs and ReindexMissingMTProtoMsgIDs runs cleanly
	if _, err := st.ReindexMissingMTProtoMsgIDs(ctx); err != nil {
		t.Fatalf("R25-SRV-23: ReindexMissingMTProtoMsgIDs error: %v", err)
	}
	if tgID, err := st.LookupMTProtoMsgID(ctx, "st_r25_active"); err != nil || tgID <= 0 {
		t.Fatalf("R25-SRV-23: expected st_r25_active assigned valid MTProto msg ID, got %d (err=%v)", tgID, err)
	}
	if tgID2, err := st.LookupMTProtoMsgID(ctx, "st_r25_expired"); err != nil || tgID2 <= 0 {
		t.Fatalf("R25-SRV-23: expected st_r25_expired assigned valid MTProto msg ID, got %d (err=%v)", tgID2, err)
	}
}

// TestRound25_WEB05_MiniAppProxySessionCookieAndSingleUseTicket verifies POST /api/v1/mini-apps/{id}/proxy-session,
// app-scoped _fdb_ma_auth cookie (NOT raw Bearer JWT), single-use 30s ticket redemption, cross-app isolation, and live revocation.
func TestRound25_WEB05_MiniAppProxySessionCookieAndSingleUseTicket(t *testing.T) {
	ctx := context.Background()
	srv, st, _, h := newRound24APITestEnv(t)
	defer srv.Shutdown()
	srv.SetAllowLocalProxyTargetsForTest(true)

	admTok := seedRound24UserAndToken(t, srv, st, "u_r25_w5_adm", "r25w5adm", models.RoleSuperAdmin)
	memTok := seedRound24UserAndToken(t, srv, st, "u_r25_w5_mem", "r25w5mem", models.RoleMember)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<h1>Secret Admin App</h1>"))
	}))
	defer upstream.Close()

	appA := &models.MiniApp{
		Title: "Admin App A", Slug: "r25_admin_a", BotUsername: "r25_admin_a_bot", URL: upstream.URL + "/", Visibility: "admin_only", Enabled: true, UseCompatProxy: true,
	}
	appB := &models.MiniApp{
		Title: "Admin App B", Slug: "r25_admin_b", BotUsername: "r25_admin_b_bot", URL: upstream.URL + "/", Visibility: "admin_only", Enabled: true, UseCompatProxy: true,
	}
	if err := st.CreateMiniApp(ctx, appA); err != nil {
		t.Fatalf("CreateMiniApp A: %v", err)
	}
	if err := st.CreateMiniApp(ctx, appB); err != nil {
		t.Fatalf("CreateMiniApp B: %v", err)
	}

	// 1. Non-admin MUST receive 403 on admin_only /proxy-session
	memRec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/proxy-session", appA.ID), memTok, nil)
	if memRec.Code != http.StatusForbidden {
		t.Fatalf("R25-WEB-05: non-admin expected 403 on admin_only proxy-session, got %d %s", memRec.Code, memRec.Body.String())
	}

	// 2. Admin receives 200 + app-scoped HttpOnly cookie (NOT raw Bearer JWT!) + 30s single-use ticket
	admRec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/proxy-session", appA.ID), admTok, nil)
	if admRec.Code != http.StatusOK {
		t.Fatalf("R25-WEB-05: admin proxy-session failed: %d %s", admRec.Code, admRec.Body.String())
	}
	var psResp struct {
		OK        bool   `json:"ok"`
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expires_in"`
	}
	_ = json.Unmarshal(admRec.Body.Bytes(), &psResp)
	if !psResp.OK || psResp.Ticket == "" || psResp.ExpiresIn != 30 {
		t.Fatalf("R25-WEB-05: unexpected proxy-session response: %+v", psResp)
	}
	var appACookie *http.Cookie
	for _, c := range admRec.Result().Cookies() {
		if c.Name == miniAppAuthCookieName {
			appACookie = c
		}
	}
	if appACookie == nil || !appACookie.HttpOnly || appACookie.Path != fmt.Sprintf("/api/v1/mini-apps/%d/", appA.ID) {
		t.Fatalf("R25-WEB-05: expected HttpOnly app-scoped cookie, got %+v", appACookie)
	}
	if appACookie.Value == admTok {
		t.Fatalf("R25-WEB-05: _fdb_ma_auth cookie MUST NOT contain raw main Bearer JWT!")
	}

	// 3. Redeeming ?fdb_proxy_ticket= on app A redirects 302 stripping query param & setting app-scoped cookie
	redeemReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/proxy/?fdb_proxy_ticket=%s", appA.ID, psResp.Ticket), nil)
	redeemRec := httptest.NewRecorder()
	h.ServeHTTP(redeemRec, redeemReq)
	if redeemRec.Code != http.StatusFound {
		t.Fatalf("R25-WEB-05: ticket redeem expected 302, got %d %s", redeemRec.Code, redeemRec.Body.String())
	}
	if strings.Contains(redeemRec.Header().Get("Location"), "fdb_proxy_ticket") {
		t.Fatalf("R25-WEB-05: redirect Location leaked fdb_proxy_ticket: %q", redeemRec.Header().Get("Location"))
	}

	// 4. Replaying the SAME single-use ticket MUST fail!
	replayReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/proxy/?fdb_proxy_ticket=%s", appA.ID, psResp.Ticket), nil)
	replayRec := httptest.NewRecorder()
	h.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized && replayRec.Code != http.StatusForbidden {
		t.Fatalf("R25-WEB-05: single-use ticket replay MUST fail, got %d", replayRec.Code)
	}

	// 5. Using App A's _fdb_ma_auth cookie against App A succeeds (200), against App B MUST FAIL (401/403)!
	okReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/proxy/", appA.ID), nil)
	okReq.AddCookie(appACookie)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "Secret Admin App") {
		t.Fatalf("R25-WEB-05: app-scoped cookie failed on matching app A: %d %s", okRec.Code, okRec.Body.String())
	}

	crossReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/proxy/", appB.ID), nil)
	crossReq.AddCookie(appACookie)
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusUnauthorized && crossRec.Code != http.StatusForbidden {
		t.Fatalf("R25-WEB-05: App A cookie MUST NOT authorize App B, got %d", crossRec.Code)
	}

	// 6. Revoking admin session immediately invalidates App A's _fdb_ma_auth cookie!
	_ = st.RevokeSession(ctx, "u_r25_w5_adm", "sess_u_r25_w5_adm")
	revReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/proxy/", appA.ID), nil)
	revReq.AddCookie(appACookie)
	revRec := httptest.NewRecorder()
	h.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusUnauthorized && revRec.Code != http.StatusForbidden {
		t.Fatalf("R25-WEB-05: revoked session MUST invalidate _fdb_ma_auth cookie, got %d", revRec.Code)
	}
}
