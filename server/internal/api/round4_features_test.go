package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound4UnifiedOneStepSMSLoginOrAutoRegister(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)

	var mu sync.Mutex
	lastCode := ""
	codeRe := regexp.MustCompile(`\d{6}`)
	mockSMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		content := r.FormValue("content")
		mu.Lock()
		lastCode = codeRe.FindString(content)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","Message":"ok","RemainPoint":999,"TaskID":"t_r4","SuccessCounts":1}`))
	}))
	defer mockSMS.Close()

	// Configure SMS gateway under RegModeSMSAndInvite first (allow loopback mock in test)
	srv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeSMSAndInvite
	sys.SMSEnabled = true
	sys.SMSGatewayURL = mockSMS.URL + "/v2sms.aspx"
	sys.SMSUserID = "100"
	sys.SMSAccount = "demoacct"
	sys.SMSPassword = "demopass"
	sys.SMSTemplate = "【发电报】验证码：{code}"
	_ = st.UpdateSettings(ctx, sys)

	adminUser, err := st.GetUserByUsernameOrPhone(ctx, "admin")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	adminInv, err := st.EnsureAdminInviteCode(ctx, adminUser.UID)
	if err != nil {
		t.Fatalf("EnsureAdminInviteCode: %v", err)
	}

	// 1. Default scene (empty -> "auth") sends OTP for unregistered mobile
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/send", bytes.NewBufferString(`{"phone":"+86 138 1111 2222"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for unified auth SMS send, got %d %s", rr.Code, rr.Body.String())
	}
	mu.Lock()
	otp1 := lastCode
	mu.Unlock()
	if len(otp1) != 6 {
		t.Fatalf("expected 6-digit OTP, got %q", otp1)
	}

	// 2. Under RegModeSMSAndInvite, missing invite_code must reject 403 INVITE_REQUIRED WITHOUT burning OTP!
	rrNoInv := httptest.NewRecorder()
	reqNoInv := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/login-or-register",
		bytes.NewBufferString(`{"phone":"13811112222","sms_code":"`+otp1+`"}`))
	reqNoInv.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrNoInv, reqNoInv)
	if rrNoInv.Code != http.StatusForbidden || !strings.Contains(rrNoInv.Body.String(), "INVITE_REQUIRED") {
		t.Fatalf("expected 403 INVITE_REQUIRED, got %d %s", rrNoInv.Code, rrNoInv.Body.String())
	}

	// 3. Retry with admin invite code -> auto-registers cleanly, auto-friends admin, sends welcome greeting, consumes OTP!
	rrReg := httptest.NewRecorder()
	reqReg := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/login-or-register",
		bytes.NewBufferString(`{"phone":"+8613811112222","sms_code":"`+otp1+`","invite_code":"`+adminInv.Code+`","platform":"ios","device_name":"iPhone 16"}`))
	reqReg.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrReg, reqReg)
	if rrReg.Code != http.StatusOK {
		t.Fatalf("expected 200 auto-register, got %d %s", rrReg.Code, rrReg.Body.String())
	}
	var regResp struct {
		Token     string      `json:"token"`
		IsNewUser bool        `json:"is_new_user"`
		User      models.User `json:"user"`
	}
	if err := json.Unmarshal(rrReg.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode regResp: %v", err)
	}
	if regResp.Token == "" || !regResp.IsNewUser {
		t.Fatalf("expected JWT token + is_new_user=true, got %+v", regResp)
	}
	if regResp.User.Username != "u13811112222" || regResp.User.Nickname != "用户2222" || regResp.User.Phone != "13811112222" {
		t.Fatalf("unexpected auto-registered user defaults: %+v", regResp.User)
	}
	if !st.IsFriend(ctx, regResp.User.UID, adminUser.UID) {
		t.Fatalf("expected auto-friendship with inviting admin")
	}
	dmKey := auditChannelKey(regResp.User.UID, adminUser.UID, models.ChannelTypePerson)
	dmMsgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 10)
	if len(dmMsgs) == 0 || !strings.Contains(dmMsgs[0].PayloadJSON, adminInv.Code) {
		t.Fatalf("expected welcome greeting message with invite code, got %+v", dmMsgs)
	}

	// 4. Replaying the same OTP MUST fail (already consumed)
	rrReplay := httptest.NewRecorder()
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/login-or-register",
		bytes.NewBufferString(`{"phone":"13811112222","sms_code":"`+otp1+`"}`))
	reqReplay.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrReplay, reqReplay)
	if rrReplay.Code == http.StatusOK {
		t.Fatalf("expected consumed OTP replay to fail, got 200")
	}

	// 5. Even if admin disables new user registration, EXISTING active phone user can still request OTP & log in!
	sys, _ = st.GetSettings(ctx)
	sys.Features.AllowUserRegister = false
	sys.RegistrationMode = models.RegModeAdminOnly
	_ = st.UpdateSettings(ctx, sys)

	// Advance clock past 60s cooldown
	srv.sms.nowFn = func() time.Time { return time.Now().Add(2 * time.Minute) }

	rrLoginSend := httptest.NewRecorder()
	reqLoginSend := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/send", bytes.NewBufferString(`{"phone":"13811112222","scene":"auth","force_sms":true}`))
	reqLoginSend.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrLoginSend, reqLoginSend)
	if rrLoginSend.Code != http.StatusOK {
		t.Fatalf("expected existing user SMS login OTP to succeed even when registration disabled, got %d %s", rrLoginSend.Code, rrLoginSend.Body.String())
	}
	mu.Lock()
	otp2 := lastCode
	mu.Unlock()

	rrLogin := httptest.NewRecorder()
	reqLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/login-or-register",
		bytes.NewBufferString(`{"phone":"13811112222","sms_code":"`+otp2+`"}`))
	reqLogin.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrLogin, reqLogin)
	if rrLogin.Code != http.StatusOK {
		t.Fatalf("expected existing user 1-step SMS login 200, got %d %s", rrLogin.Code, rrLogin.Body.String())
	}
	var loginResp struct {
		Token     string      `json:"token"`
		IsNewUser bool        `json:"is_new_user"`
		User      models.User `json:"user"`
	}
	_ = json.Unmarshal(rrLogin.Body.Bytes(), &loginResp)
	if loginResp.Token == "" || loginResp.IsNewUser || loginResp.User.UID != regResp.User.UID {
		t.Fatalf("expected existing user login with is_new_user=false, got %+v", loginResp)
	}

	// 6. Unregistered mobile under AllowUserRegister=false MUST be rejected with 403 SIGNUP_DISABLED
	rrBlocked := httptest.NewRecorder()
	reqBlocked := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/send", bytes.NewBufferString(`{"phone":"13999998888","scene":"auth"}`))
	reqBlocked.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rrBlocked, reqBlocked)
	if rrBlocked.Code != http.StatusForbidden {
		t.Fatalf("expected unregistered mobile rejected 403 when signup disabled, got %d %s", rrBlocked.Code, rrBlocked.Body.String())
	}
}

func TestRound4GeminiTranslateGeoFallbackAndTranscribe(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)

	// Log in as admin to obtain Bearer JWT
	loginRR := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"Admin123456!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(loginRR, loginReq)
	var loginRes struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginRes)
	adminTok := loginRes.Token
	if adminTok == "" {
		t.Fatalf("admin login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}

	var geoBlocked atomic.Bool
	var geminiCalls atomic.Int32
	var lastGeminiPath string
	var lastBodyMap map[string]any
	var gmMu sync.Mutex

	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		geminiCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		gmMu.Lock()
		lastGeminiPath = r.URL.Path
		lastBodyMap = parsed
		gmMu.Unlock()

		if geoBlocked.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"User location is not supported for the API use.","status":"FAILED_PRECONDITION"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Check if multimodal audio inline_data was sent
		if strings.Contains(string(raw), "inline_data") {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"你好，这是一条测试语音"}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"你好，欢迎使用发电报！"}]}}]}`))
	}))
	defer mockGemini.Close()

	mockMyMemory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"responseStatus":200,"responseData":{"translatedText":"公共回退译文：欢迎使用发电报"}}`))
	}))
	defer mockMyMemory.Close()

	origMM := myMemoryTranslateBaseURL
	myMemoryTranslateBaseURL = mockMyMemory.URL
	defer func() { myMemoryTranslateBaseURL = origMM }()

	// Configure Gemini via custom reverse-proxy URL (with trailing slash!) + dummy AQ.* key
	srv.allowLocalProxyTargetsForTest.Store(true)
	dummyKey := "AQ.dummy-unit-test-key-never-real"
	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = mockGemini.URL + "/"
	sys.TranslateAPIKey = dummyKey
	sys.TranslateModel = "" // should default to gemini-flash-lite-latest
	_ = st.UpdateSettings(ctx, sys)

	// 1. Native Gemini translation succeeds & hits /v1beta/models/gemini-flash-lite-latest:generateContent
	tr, engine := srv.TranslateText(ctx, "Hello, welcome to FaDianBao!", "zh-CN")
	if engine != "gemini" || tr != "你好，欢迎使用发电报！" {
		t.Fatalf("expected gemini translation, got engine=%q text=%q", engine, tr)
	}
	gmMu.Lock()
	gotPath := lastGeminiPath
	gmMu.Unlock()
	if gotPath != "/v1beta/models/gemini-flash-lite-latest:generateContent" {
		t.Fatalf("unexpected gemini endpoint path: %q", gotPath)
	}

	// 2. Admin /api/v1/admin/translate/test returns provider=gemini and NEVER leaks API key
	testRR := httptest.NewRecorder()
	testReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/translate/test", bytes.NewBufferString(`{"text":"Hello"}`))
	testReq.Header.Set("Authorization", "Bearer "+adminTok)
	testReq.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(testRR, testReq)
	if testRR.Code != http.StatusOK {
		t.Fatalf("admin translate test failed: %d %s", testRR.Code, testRR.Body.String())
	}
	if strings.Contains(testRR.Body.String(), dummyKey) {
		t.Fatalf("SECURITY VIOLATION: admin translate test leaked API key!")
	}
	var testRes struct {
		OK           bool   `json:"ok"`
		Provider     string `json:"provider"`
		Translated   string `json:"translated"`
		FallbackUsed bool   `json:"fallback_used"`
	}
	_ = json.Unmarshal(testRR.Body.Bytes(), &testRes)
	if !testRes.OK || testRes.Provider != "gemini" || testRes.FallbackUsed {
		t.Fatalf("unexpected admin test response: %+v", testRes)
	}

	// 3. When Gemini returns HTTP 400 FAILED_PRECONDITION (geo-blocked), automatically falls back to MyMemory!
	geoBlocked.Store(true)
	fbRR := httptest.NewRecorder()
	fbReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/translate/test", bytes.NewBufferString(`{"text":"Welcome to FaDianBao"}`))
	fbReq.Header.Set("Authorization", "Bearer "+adminTok)
	fbReq.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(fbRR, fbReq)
	if fbRR.Code != http.StatusOK {
		t.Fatalf("geo-fallback test failed: %d %s", fbRR.Code, fbRR.Body.String())
	}
	_ = json.Unmarshal(fbRR.Body.Bytes(), &testRes)
	if !testRes.OK || testRes.Provider != "mymemory" || !testRes.FallbackUsed || !strings.Contains(testRes.Translated, "公共回退译文") {
		t.Fatalf("expected mymemory fallback on 400 FAILED_PRECONDITION, got %+v", testRes)
	}

	// 4. Multimodal Voice-to-Text (POST /api/v1/messages/{id}/transcribe) + caching without setting IsEdited!
	geoBlocked.Store(false)
	curSys, _ := st.GetSettings(ctx)
	curSys.Features.AllowVoiceTranscription = true
	_ = st.UpdateSettings(ctx, curSys)
	oggBytes := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00dummy-opus-voice-data")
	relKey := "m_voice_test.ogg"
	if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, relKey), oggBytes, 0o644); err != nil {
		t.Fatalf("write ogg: %v", err)
	}
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "m_voice_test",
		UploaderUID: loginRes.User.UID,
		Kind:        "voice",
		FileName:    "voice.ogg",
		MimeType:    "audio/ogg",
		SizeBytes:   int64(len(oggBytes)),
		StorageKey:  relKey,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_audio_01",
		ChannelID:   auditChannelKey(loginRes.User.UID, loginRes.User.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     loginRes.User.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: `{"type":4,"file_id":"m_voice_test","mime_type":"audio/ogg","voice":true}`,
		CreatedAt:   time.Now(),
	})

	callsBefore := geminiCalls.Load()
	trRR1 := httptest.NewRecorder()
	trReq1 := httptest.NewRequest(http.MethodPost, "/api/v1/messages/msg_audio_01/transcribe", nil)
	trReq1.Header.Set("Authorization", "Bearer "+adminTok)
	srv.Handler().ServeHTTP(trRR1, trReq1)
	if trRR1.Code != http.StatusOK {
		t.Fatalf("transcribe 1 failed: %d %s", trRR1.Code, trRR1.Body.String())
	}
	var trRes1 struct {
		OK     bool   `json:"ok"`
		Text   string `json:"text"`
		Cached bool   `json:"cached"`
	}
	_ = json.Unmarshal(trRR1.Body.Bytes(), &trRes1)
	if !trRes1.OK || trRes1.Cached || trRes1.Text != "你好，这是一条测试语音" {
		t.Fatalf("unexpected transcribe 1 result: %+v", trRes1)
	}
	if geminiCalls.Load() != callsBefore+1 {
		t.Fatalf("expected 1 Gemini call for first transcription")
	}
	gmMu.Lock()
	bodyJSON, _ := json.Marshal(lastBodyMap)
	gmMu.Unlock()
	if !strings.Contains(string(bodyJSON), `"mime_type":"audio/ogg"`) {
		t.Fatalf("expected inline_data mime_type=audio/ogg in Gemini request, got %s", string(bodyJSON))
	}

	// Second call must hit cache (0 additional Gemini calls) and message IsEdited must stay false!
	trRR2 := httptest.NewRecorder()
	trReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/messages/msg_audio_01/transcribe", nil)
	trReq2.Header.Set("Authorization", "Bearer "+adminTok)
	srv.Handler().ServeHTTP(trRR2, trReq2)
	var trRes2 struct {
		OK     bool   `json:"ok"`
		Text   string `json:"text"`
		Cached bool   `json:"cached"`
	}
	_ = json.Unmarshal(trRR2.Body.Bytes(), &trRes2)
	if !trRes2.OK || !trRes2.Cached || trRes2.Text != "你好，这是一条测试语音" {
		t.Fatalf("expected cached transcription hit, got %+v", trRes2)
	}
	if geminiCalls.Load() != callsBefore+1 {
		t.Fatalf("expected zero extra Gemini calls on cached transcription")
	}
	am, _ := st.GetAuditMessage(ctx, "msg_audio_01")
	if am.IsEdited {
		t.Fatalf("caching transcription must NOT set IsEdited=true on voice message")
	}
}
