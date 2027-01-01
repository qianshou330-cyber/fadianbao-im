package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func TestRound29_PrivateAI_Masking_SSRF_Quota_Fallback_And_Tones(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. Default config/public: allow_ai_tools=false, ai_compose_enabled=false, ZERO ai_api_key leaked.
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("config/public failed: %d", pubRec.Code)
	}
	var pub map[string]any
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pub)
	if pub["version"] != "4.6.23" {
		t.Fatalf("expected version 4.6.23, got %v", pub["version"])
	}
	if pub["ai_compose_enabled"] != false {
		t.Fatalf("expected default ai_compose_enabled=false, got %v", pub["ai_compose_enabled"])
	}
	if pub["poll_answers_max"] != float64(12) || pub["chat_participant_rank_length_max"] != float64(16) || pub["welcome_messages_max"] != float64(5) {
		t.Fatalf("unexpected Round 29 limits in config/public: %+v", pub)
	}

	// 2. SSRF block when saving private/internal ai_api_url in admin settings (including trailing dots, zones, NAT64/SIIT/6to4/benchmark/reserved)!
	for _, badURL := range []string{
		"http://127.0.0.1:8080/v1",
		"http://127.0.0.1.:8080/v1",
		"http://localhost.:11434/v1",
		"http://app.local:8000/v1",
		"http://svc.lan:8000/v1",
		"http://svc.home.arpa:8000/v1",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.5:8000/v1",
		"http://198.18.0.1:8000/v1",
		"http://192.0.0.1:8000/v1",
		"http://240.0.0.1:8000/v1",
		"http://localhost:11434/v1",
		"http://[::1]:8000/v1",
		"http://[64:ff9b::127.0.0.1]:8000/v1",
		"http://[2002:7f00:0001::1]:8000/v1",
		"http://[::ffff:0:127.0.0.1]:8000/v1",
		"http://[fec0::1]:8000/v1",
		"file:///etc/passwd",
	} {
		rec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
			"ai_api_url": badURL,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("SECURITY REGRESSION: expected 400 SSRF block for ai_api_url=%q, got %d %s", badURL, rec.Code, rec.Body.String())
		}
		testRec := doReq(t, h, http.MethodPost, "/api/v1/admin/ai/test", adminTok, map[string]any{
			"ai_api_url": badURL,
		})
		if testRec.Code != http.StatusBadRequest {
			t.Fatalf("SECURITY REGRESSION: expected 400 SSRF block on /admin/ai/test for %q, got %d", badURL, testRec.Code)
		}
	}
	if !isSSRFBlockedHostname("fe80::1%eth0") || !isSSRFBlockedHostname("localhost.") || !isSSRFBlockedHostname("[::1%eth0]") {
		t.Fatalf("SECURITY REGRESSION: isSSRFBlockedHostname failed on zone/trailing-dot inputs")
	}

	// 3. Key masking + clear flag + ZERO leak of ai_api_key/ai_api_url/ai_model in config/public + P1-API-3 same-origin guard!
	const rawSecret = "sk-r29-super-secret-live-key-9876"
	saveRec := doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"ai_api_url": "https://api.example-ai.com/v1",
		"ai_api_key": rawSecret,
		"ai_model":   "deepseek-chat",
	})
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save AI settings failed: %d %s", saveRec.Code, saveRec.Body.String())
	}
	if strings.Contains(saveRec.Body.String(), rawSecret) {
		t.Fatalf("SECURITY REGRESSION: raw ai_api_key leaked in admin PATCH response!")
	}
	adminGet := doReq(t, h, http.MethodGet, "/api/v1/admin/settings", adminTok, nil)
	if strings.Contains(adminGet.Body.String(), rawSecret) {
		t.Fatalf("SECURITY REGRESSION: raw ai_api_key leaked in admin GET response!")
	}
	var adminCfg struct {
		Settings models.SystemSettings `json:"settings"`
	}
	_ = json.Unmarshal(adminGet.Body.Bytes(), &adminCfg)
	if !adminCfg.Settings.AIAPIKeyConfigured || !strings.Contains(adminCfg.Settings.AIAPIKey, "***") {
		t.Fatalf("expected masked ai_api_key and ai_api_key_configured=true, got %+v", adminCfg.Settings)
	}
	pubCheck := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	pubBody := pubCheck.Body.String()
	if strings.Contains(pubBody, rawSecret) || strings.Contains(pubBody, "ai_api_key") ||
		strings.Contains(pubBody, "api.example-ai.com") || strings.Contains(pubBody, "deepseek-chat") {
		t.Fatalf("SECURITY REGRESSION: internal AI secret/url/model leaked in /api/v1/config/public: %s", pubBody)
	}

	// Re-submitting masked value must preserve stored key; ai_api_key_clear=true clears it!
	_ = doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"ai_api_key": adminCfg.Settings.AIAPIKey,
	})
	if cur, _ := st.GetSettings(ctx); cur.AIAPIKey != rawSecret {
		t.Fatalf("masked resubmit corrupted stored AIAPIKey: got %q", cur.AIAPIKey)
	}
	_ = doReq(t, h, http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"ai_api_key_clear": true,
	})
	if cur, _ := st.GetSettings(ctx); cur.AIAPIKey != "" {
		t.Fatalf("expected ai_api_key_clear=true to wipe stored AIAPIKey, got %q", cur.AIAPIKey)
	}

	// 4. Mock OpenAI-compatible server + strict single-text-only payload + global non-bypass + RPM/Daily limits!
	var reqMu sync.Mutex
	var lastAuthHeader string
	var lastMessages []map[string]string
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqMu.Lock()
		lastAuthHeader = r.Header.Get("Authorization")
		var body struct {
			Messages []map[string]string `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastMessages = body.Messages
		reqMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"[AI-OK] Concise result"}}]}`))
	}))
	defer mockOpenAI.Close()

	// Enable local test targets ONLY for mock httptest server
	srv.allowLocalProxyTargetsForTest.Store(true)
	defer srv.allowLocalProxyTargetsForTest.Store(false)

	// Verify HTTP 307 redirect is NEVER followed (Bearer token & user text never leak to redirect targets!)
	redirectTargetHit := 0
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"leaked"}}]}`))
	}))
	defer redirectTarget.Close()
	redirectOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer redirectOrigin.Close()
	if _, rErr := srv.CallOpenAICompatible(ctx, redirectOrigin.URL+"/v1", "sk-no-redirect-leak", "m", "sys", "secret"); rErr == nil || redirectTargetHit != 0 {
		t.Fatalf("SECURITY REGRESSION: CallOpenAICompatible followed HTTP 307 redirect! err=%v targetHits=%d", rErr, redirectTargetHit)
	}

	// Configure AI endpoint + key, while allow_ai_tools is STILL FALSE!
	cur, _ := st.GetSettings(ctx)
	cur.AIAPIURL = mockOpenAI.URL + "/v1"
	cur.AIAPIKey = "sk-mock-primary-key"
	cur.AIModel = "mock-model"
	cur.Features.AllowAITools = false
	cur.AdminBypassFlags = true
	cur.AIRPMLimit = 5
	cur.AIDailyLimit = 6
	_ = st.UpdateSettings(ctx, cur)

	// Global non-bypass: EVEN superadmin gets 403 when allow_ai_tools=false!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", adminTok, map[string]any{"text": "Hello world"}); rec.Code != http.StatusForbidden {
		t.Fatalf("SECURITY REGRESSION: admin bypassed allow_ai_tools=false, got %d %s", rec.Code, rec.Body.String())
	}

	// P1-API-3 same-origin stored-key rule on /admin/ai/test: testing another origin MUST NOT send stored key!
	var evilAuth string
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer evilSrv.Close()
	evilTestRec := doReq(t, h, http.MethodPost, "/api/v1/admin/ai/test", adminTok, map[string]any{
		"ai_api_url": evilSrv.URL + "/v1",
	})
	if evilTestRec.Code != http.StatusOK || !strings.Contains(evilTestRec.Body.String(), `"fallback_used":false`) {
		t.Fatalf("admin/ai/test evil origin failed: %d %s", evilTestRec.Code, evilTestRec.Body.String())
	}
	if strings.Contains(evilAuth, "sk-mock-primary-key") {
		t.Fatalf("SECURITY REGRESSION (P1-API-3): stored AIAPIKey leaked to different origin: %q", evilAuth)
	}

	// Enable allow_ai_tools=true -> summarize & compose work and send STRICTLY 2 messages (system + single target text)!
	cur.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, cur)

	sumRec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{
		"text":    "Only this single message text should reach the LLM.",
		"to_lang": "zh-CN",
	})
	if sumRec.Code != http.StatusOK || !strings.Contains(sumRec.Body.String(), "[AI-OK]") {
		t.Fatalf("AI summarize failed: %d %s", sumRec.Code, sumRec.Body.String())
	}
	reqMu.Lock()
	if lastAuthHeader != "Bearer sk-mock-primary-key" || len(lastMessages) != 2 || lastMessages[1]["content"] != "Only this single message text should reach the LLM." {
		t.Fatalf("unexpected upstream payload: auth=%q msgs=%+v", lastAuthHeader, lastMessages)
	}
	reqMu.Unlock()

	// Fallback to translate_api_* when ai_api_url is empty and ai_fallback_to_translate=true!
	fallbackOn := true
	cur.AIAPIURL = ""
	cur.AIAPIKey = ""
	cur.AIFallbackToTranslate = &fallbackOn
	cur.TranslateAPIURL = mockOpenAI.URL + "/v1/chat/completions"
	cur.TranslateAPIKey = "sk-translate-fallback-key"
	_ = st.UpdateSettings(ctx, cur)

	// Admin test with fallback MUST return fallback_used=true!
	fbTestRec := doReq(t, h, http.MethodPost, "/api/v1/admin/ai/test", adminTok, map[string]any{})
	if fbTestRec.Code != http.StatusOK || !strings.Contains(fbTestRec.Body.String(), `"fallback_used":true`) {
		t.Fatalf("expected /admin/ai/test fallback_used=true, got %d %s", fbTestRec.Code, fbTestRec.Body.String())
	}

	compRec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", aliceTok, map[string]any{
		"text":      "fix my grammar pls",
		"proofread": true,
	})
	if compRec.Code != http.StatusOK || !strings.Contains(compRec.Body.String(), `"used_fallback":true`) || !strings.Contains(compRec.Body.String(), `"diff_text"`) {
		t.Fatalf("expected fallback compose 200 with diff_text, got %d %s", compRec.Code, compRec.Body.String())
	}
	reqMu.Lock()
	if lastAuthHeader != "Bearer sk-translate-fallback-key" {
		t.Fatalf("expected translate fallback key, got %q", lastAuthHeader)
	}
	reqMu.Unlock()

	// Fallback OFF + empty ai_api_url -> 503 AI_NOT_CONFIGURED!
	fallbackOff := false
	cur.AIFallbackToTranslate = &fallbackOff
	_ = st.UpdateSettings(ctx, cur)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"text": "hi"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 AI_NOT_CONFIGURED, got %d %s", rec.Code, rec.Body.String())
	}

	// Restore fallbackOn and test per-user RPM limit (5/min -> 6th returns 429)!
	// Alice already made 2 successful calls above; 3 more succeed (total 5), 6th MUST be 429!
	cur.AIFallbackToTranslate = &fallbackOn
	_ = st.UpdateSettings(ctx, cur)
	for i := 3; i <= 5; i++ {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"text": fmt.Sprintf("msg %d", i)}); rec.Code != http.StatusOK {
			t.Fatalf("call %d expected 200, got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"text": "6th burst"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 AI_RATE_LIMITED on 6th call in 1 minute, got %d %s", rec.Code, rec.Body.String())
	}

	// Test daily quota limit with fresh admin user (daily limit=2 -> 3rd returns 429 AI_DAILY_LIMIT_EXCEEDED)!
	cur.AIDailyLimit = 2
	cur.AIRPMLimit = 20
	_ = st.UpdateSettings(ctx, cur)
	for i := 1; i <= 2; i++ {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", adminTok, map[string]any{"text": "admin daily"}); rec.Code != http.StatusOK {
			t.Fatalf("admin call %d expected 200, got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", adminTok, map[string]any{"text": "admin daily 3rd"}); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "AI_DAILY_LIMIT_EXCEEDED") {
		t.Fatalf("expected 429 AI_DAILY_LIMIT_EXCEEDED, got %d %s", rec.Code, rec.Body.String())
	}

	// Custom tones CRUD + V-04 compose string & object variants + IDOR + partial PATCH + example + chat-style + summarize visibility!
	bobUser, _ := st.GetUserByUID(ctx, "u_r6_bob")
	bobTok, _ := srv.signJWTWithSession(bobUser, "sess_bob")

	createTone := doReq(t, h, http.MethodPost, "/api/v1/ai/tones", aliceTok, map[string]any{
		"title": "商务汇报", "prompt": "用简洁的要点输出汇报内容", "emoji_id": 5123456, "display_author": true,
	})
	if createTone.Code != http.StatusCreated {
		t.Fatalf("create tone failed: %d %s", createTone.Code, createTone.Body.String())
	}
	var ctResp struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(createTone.Body.Bytes(), &ctResp)

	// GET /api/v1/ai/tones returns BOTH built-in defaults AND custom tones
	listTones := doReq(t, h, http.MethodGet, "/api/v1/ai/tones", aliceTok, nil)
	if listTones.Code != http.StatusOK || !strings.Contains(listTones.Body.String(), "商务汇报") || !strings.Contains(listTones.Body.String(), `"formal"`) {
		t.Fatalf("list tones expected defaults+customs, got %d %s", listTones.Code, listTones.Body.String())
	}

	// Partial PATCH (title-only) and PATCH {"save":true} MUST preserve emoji_id and display_author!
	patchTitle := doReq(t, h, http.MethodPatch, "/api/v1/ai/tones/"+ctResp.Tone.Slug, aliceTok, map[string]any{
		"title": "高管周报",
	})
	if patchTitle.Code != http.StatusOK {
		t.Fatalf("partial patch tone by slug failed: %d %s", patchTitle.Code, patchTitle.Body.String())
	}
	var ptResp struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(patchTitle.Body.Bytes(), &ptResp)
	if ptResp.Tone.Title != "高管周报" || ptResp.Tone.EmojiID != 5123456 || !ptResp.Tone.DisplayAuthor {
		t.Fatalf("partial PATCH wiped tone fields: %+v", ptResp.Tone)
	}
	patchSave := doReq(t, h, http.MethodPatch, fmt.Sprintf("/api/v1/ai/tones/%d", ctResp.Tone.ID), aliceTok, map[string]any{
		"save": true,
	})
	if patchSave.Code != http.StatusOK {
		t.Fatalf("save tone failed: %d %s", patchSave.Code, patchSave.Body.String())
	}
	var psResp struct {
		Tone models.AIComposeTone `json:"tone"`
	}
	_ = json.Unmarshal(patchSave.Body.Bytes(), &psResp)
	if psResp.Tone.EmojiID != 5123456 || !psResp.Tone.DisplayAuthor || psResp.Tone.InstallsCount < 2 {
		t.Fatalf("save PATCH wiped fields or missed install increment: %+v", psResp.Tone)
	}

	// Bump RPM/Daily limits so Bob & Alice can test compose variants + tone examples cleanly
	cur.AIRPMLimit = 50
	cur.AIDailyLimit = 50
	_ = st.UpdateSettings(ctx, cur)

	// V-04: POST /api/v1/ai/compose accepts string AND all 4 structured Web A object variants
	for idx, body := range []map[string]any{
		{"text": "hello", "tone": "formal"},
		{"text": "hello", "tone": map[string]any{"type": "default", "tone": "casual"}},
		{"text": "hello", "tone": map[string]any{"type": "id", "id": ctResp.Tone.ID}},
		{"text": "hello", "tone": map[string]any{"type": "slug", "slug": ctResp.Tone.Slug}},
		{"text": "hello", "tone": map[string]any{"type": "single_use", "prompt": "用一句话总结"}},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", aliceTok, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("compose variant #%d failed: %d %s", idx, rec.Code, rec.Body.String())
		}
	}
	// Cross-user IDOR on tone_id & tone_slug MUST return 404!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", bobTok, map[string]any{
		"text": "steal prompt", "tone_id": ctResp.Tone.ID,
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("SECURITY REGRESSION: cross-user tone_id compose returned %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/ai/tones/%d/example", ctResp.Tone.ID), bobTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("SECURITY REGRESSION: cross-user tone example returned %d %s", rec.Code, rec.Body.String())
	}
	// Built-in default slug, numeric ID, and owner custom slug all succeed on /example!
	for _, idOrSlug := range []string{"formal", fmt.Sprintf("%d", ctResp.Tone.ID), ctResp.Tone.Slug} {
		rec := doReq(t, h, http.MethodGet, "/api/v1/ai/tones/"+idOrSlug+"/example?num=1", aliceTok, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"to"`) {
			t.Fatalf("tone example for %q failed: %d %s", idOrSlug, rec.Code, rec.Body.String())
		}
	}

	// POST /api/v1/ai/chat-style persists to dedicated ai_chat_styles (ZERO system_settings touch!)
	csRec := doReq(t, h, http.MethodPost, "/api/v1/ai/chat-style", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "style": map[string]any{"proofread": true},
	})
	if csRec.Code != http.StatusOK {
		t.Fatalf("set ai chat-style failed: %d %s", csRec.Code, csRec.Body.String())
	}
	if styleVal, sErr := st.GetAIChatStyle(ctx, "u_r6_alice", "1:u_r6_bob"); sErr != nil || !strings.Contains(styleVal, "proofread") {
		t.Fatalf("expected style in ai_chat_styles, got err=%v val=%q", sErr, styleVal)
	}
	if kvVal, _ := st.GetSystemKV(ctx, "ai_chat_style:u_r6_alice:1:u_r6_bob"); kvVal != "" {
		t.Fatalf("SECURITY REGRESSION: chat-style still writing to system_settings KV: %q", kvVal)
	}

	// POST /api/v1/ai/summarize MUST reject recalled, expired, and PreHistoryHidden messages!
	dmChKey := auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r29_recalled_sum", ChannelID: dmChKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"secret recalled"}`,
		IsRecalled: true, CreatedAt: time.Now().UTC(),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"message_id": "m_r29_recalled_sum"}); rec.Code != http.StatusForbidden {
		t.Fatalf("SECURITY REGRESSION: summarize accepted recalled message, got %d %s", rec.Code, rec.Body.String())
	}
	pastExp := time.Now().UTC().Add(-time.Minute)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r29_expired_sum", ChannelID: dmChKey, ChannelType: models.ChannelTypePerson,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"secret expired"}`,
		ExpiresAt: &pastExp, CreatedAt: time.Now().UTC().Add(-time.Hour),
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"message_id": "m_r29_expired_sum"}); rec.Code == http.StatusOK {
		t.Fatalf("SECURITY REGRESSION: summarize accepted expired message, got %d %s", rec.Code, rec.Body.String())
	}
	phGrp := &models.Group{
		GroupID: "g_r29_rest_prehist", Name: "REST PreHist", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_bob", PreHistoryHidden: true, MemberUIDs: []string{"u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, phGrp)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_r29_prehist_sum", ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"prehistory secret"}`,
		CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
	})
	_ = st.AddGroupMembers(ctx, phGrp.GroupID, []string{"u_r6_alice"})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", aliceTok, map[string]any{"message_id": "m_r29_prehist_sum"}); rec.Code == http.StatusOK {
		t.Fatalf("SECURITY REGRESSION: summarize accepted PreHistoryHidden message, got %d %s", rec.Code, rec.Body.String())
	}
	// GET /api/v1/ai/tones?slug=... returns requested tone cleanly
	if slugRec := doReq(t, h, http.MethodGet, "/api/v1/ai/tones?slug="+ctResp.Tone.Slug, aliceTok, nil); slugRec.Code != http.StatusOK || !strings.Contains(slugRec.Body.String(), ctResp.Tone.Slug) {
		t.Fatalf("GET /api/v1/ai/tones?slug= failed: %d %s", slugRec.Code, slugRec.Body.String())
	}

	delTone := doReq(t, h, http.MethodDelete, fmt.Sprintf("/api/v1/ai/tones/%d", ctResp.Tone.ID), aliceTok, nil)
	if delTone.Code != http.StatusOK {
		t.Fatalf("delete tone failed: %d %s", delTone.Code, delTone.Body.String())
	}
}

func TestRound29_REST_Welcome_MemberTags_Polls_RepeatScheduled_Reactions_GroupCallComments_Birthday(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Create group owned by Alice with Bob as member
	grp := &models.Group{
		GroupID: "g_r29_rest", Name: "R29 REST Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", PublicUsername: "r29_rest_pub", MemberUIDs: []string{"u_r6_alice"},
	}
	_ = st.CreateGroup(ctx, grp)

	// GAP-01: Welcome messages (5 max, 6th rejected, join triggers WS ephemeral.message)
	for i := 1; i <= 5; i++ {
		rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
			"msg_seq": i, "text": fmt.Sprintf("欢迎第%d条", i),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("put welcome %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec6 := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"text": "第6条应被拒绝",
	}); rec6.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on 6th welcome message, got %d %s", rec6.Code, rec6.Body.String())
	}
	// Welcome PUT validate-before-delete: invalid batch (empty text or duplicate seq) MUST return 400 and preserve existing 5 items!
	if badBatch := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"replace_all": true,
		"messages": []map[string]any{
			{"msg_seq": 1, "text": "valid"},
			{"msg_seq": 2, "text": "   "},
		},
	}); badBatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid welcome batch, got %d", badBatch.Code)
	}
	if wmsAfterBad, _ := st.ListGroupWelcomeMessages(ctx, grp.GroupID); len(wmsAfterBad) != 5 {
		t.Fatalf("validate-before-delete violated: existing 5 welcome messages were wiped (got %d)", len(wmsAfterBad))
	}
	if dupBatch := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"replace_all": true,
		"messages": []map[string]any{
			{"msg_seq": 1, "text": "a"},
			{"msg_seq": 1, "text": "b"},
		},
	}); dupBatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate welcome msg_seq, got %d", dupBatch.Code)
	}

	bobCh := srv.Hub().RegisterMockOnlineForTest("u_r6_bob", "sess_bob_r29", nil)
	if joinRec := doReq(t, h, http.MethodPost, "/api/v1/groups/"+grp.GroupID+"/join", bobTok, nil); joinRec.Code != http.StatusOK {
		t.Fatalf("bob join group failed: %d %s", joinRec.Code, joinRec.Body.String())
	}
	sawWelcome := false
	deadline := time.After(500 * time.Millisecond)
	for !sawWelcome {
		select {
		case raw := <-bobCh:
			if strings.Contains(string(raw), `"ephemeral.message"`) && strings.Contains(string(raw), "欢迎第1条") {
				sawWelcome = true
			}
		case <-deadline:
			t.Fatalf("expected Bob to receive WS ephemeral.message welcome pack upon joining")
		}
	}

	// GAP-02: Member self-rank edit, 17-char, control-char & Unicode Cf zero-width spoofing rejected; partial default_banned_rights preserves allow_member_edit_rank!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_bob", bobTok, map[string]any{
		"custom_rank": "核心开发",
	}); rec.Code != http.StatusOK {
		t.Fatalf("bob self rank edit failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, badRank := range []string{
		strings.Repeat("字", 17),
		"bad\x00rank",
		"官\u200b方\u200b客\u200b服",
		"tele\u200bgram",
		"\u200b",
		"\ufeffVIP",
	} {
		if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_bob", bobTok, map[string]any{
			"custom_rank": badRank,
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid/Cf rank %q, got %d %s", badRank, rec.Code, rec.Body.String())
		}
	}
	// Owner disables allow_member_edit_rank -> patching unrelated default_banned_rights MUST preserve allow_member_edit_rank=false!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", aliceTok, map[string]any{
		"allow_member_edit_rank": false,
	}); rec.Code != http.StatusOK {
		t.Fatalf("disable allow_member_edit_rank failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/settings", aliceTok, map[string]any{
		"default_banned_rights": map[string]any{"send_stickers": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("patch unrelated default_banned_rights failed: %d %s", rec.Code, rec.Body.String())
	}
	if gAfterPatch, _ := st.GetGroup(ctx, grp.GroupID); gAfterPatch.AllowMemberEditRank {
		t.Fatalf("SECURITY REGRESSION: partial default_banned_rights patch clobbered allow_member_edit_rank back to true!")
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_bob", bobTok, map[string]any{
		"custom_rank": "BlockedTag",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_member_edit_rank=false, got %d %s", rec.Code, rec.Body.String())
	}

	// GAP-03: REST 2FA confirmed-session guard + 7-day pending creator scheduler settlement (explicit + provisional owner-leave)
	aliceUser, _ := st.GetUserByUID(ctx, "u_r6_alice")
	sessionlessTok, _ := srv.signJWTWithSession(aliceUser, "")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/account/2fa", sessionlessTok, map[string]any{
		"new_password": "ShouldBeBlocked123!",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SECURITY REGRESSION: sessionless JWT allowed to mutate 2FA, got %d %s", rec.Code, rec.Body.String())
	}
	oldAt := time.Now().UTC().Add(-8 * 24 * time.Hour)
	_ = st.SetGroupPendingCreator(ctx, grp.GroupID, "u_r6_bob", &oldAt)
	if n := srv.SettlePendingGroupCreators(ctx, time.Now().UTC()); n != 1 {
		t.Fatalf("expected 1 settled pending creator group, got %d", n)
	}
	if afterG, _ := st.GetGroup(ctx, grp.GroupID); afterG.OwnerUID != "u_r6_bob" || afterG.PendingCreatorUID != "" {
		t.Fatalf("expected Bob to become owner and pending cleared, got owner=%q pending=%q", afterG.OwnerUID, afterG.PendingCreatorUID)
	}
	// Provisional owner-leave 7-day confirmation: owner leaves -> pending set -> backdate 8d -> SettlePendingGroupCreators logs change_creator!
	leaveGrp := &models.Group{
		GroupID: "g_r29_leave_7d", Name: "Leave 7d Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, leaveGrp)
	if lRec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+leaveGrp.GroupID+"/members/u_r6_alice", aliceTok, nil); lRec.Code != http.StatusOK {
		t.Fatalf("REST owner leave failed: %d %s", lRec.Code, lRec.Body.String())
	}
	lgAfterLeave, _ := st.GetGroup(ctx, leaveGrp.GroupID)
	if lgAfterLeave.OwnerUID != "u_r6_alice" || lgAfterLeave.PendingCreatorUID != "u_r6_bob" || lgAfterLeave.PendingCreatorAt == nil {
		t.Fatalf("expected REST owner leave to keep departing owner_uid and set 7-day pending creator, got %+v", lgAfterLeave)
	}
	if st.IsGroupMember(ctx, leaveGrp.GroupID, "u_r6_alice") {
		t.Fatalf("expected departing owner to be removed from active members")
	}
	_ = st.SetGroupPendingCreator(ctx, leaveGrp.GroupID, "u_r6_bob", &oldAt)
	if n := srv.SettlePendingGroupCreators(ctx, time.Now().UTC()); n != 1 {
		t.Fatalf("expected provisional owner-leave pending creator to settle, got %d", n)
	}
	if lgSettled, _ := st.GetGroup(ctx, leaveGrp.GroupID); lgSettled.OwnerUID != "u_r6_bob" || lgSettled.PendingCreatorUID != "" || lgSettled.PendingCreatorAt != nil {
		t.Fatalf("expected owner transferred to Bob and pending creator cleared after settlement, got %+v", lgSettled)
	}
	if logs, _ := st.ListChannelAdminLogs(ctx, leaveGrp.GroupID, "", 0, 0, 20); len(logs) == 0 || logs[0].Action != "change_creator" || logs[0].PrevValue != "u_r6_alice" || logs[0].NewValue != "u_r6_bob" {
		t.Fatalf("expected change_creator admin log (u_r6_alice -> u_r6_bob) on 7d settlement, got %+v", logs)
	}

	// GAP-04: Super poll add/delete option + real voted_at > CreatedAt + anonymous & HideResultsUntilClose redaction + closed delete 400
	pollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": 2, "question": "Super Poll",
		"options": []string{"A", "B"}, "open_answers": true, "revoting_disabled": true, "is_anonymous": false,
	})
	if pollRec.Code != http.StatusCreated {
		t.Fatalf("create super poll failed: %d %s", pollRec.Code, pollRec.Body.String())
	}
	var pResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(pollRec.Body.Bytes(), &pResp)
	addRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+pResp.Poll.PollID+"/answers", aliceTok, map[string]any{"text": "C"})
	if addRec.Code != http.StatusOK {
		t.Fatalf("add poll answer failed: %d %s", addRec.Code, addRec.Body.String())
	}
	// Wait >1s so real voted_at strictly exceeds poll.CreatedAt (V-06)
	time.Sleep(1100 * time.Millisecond)
	if vRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+pResp.Poll.PollID+"/vote", aliceTok, map[string]any{"option_indices": []int{2}}); vRec.Code != http.StatusOK {
		t.Fatalf("vote poll failed: %d %s", vRec.Code, vRec.Body.String())
	}
	if rvRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+pResp.Poll.PollID+"/vote", aliceTok, map[string]any{"option_indices": []int{0}}); rvRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 revote blocked, got %d", rvRec.Code)
	}
	votesRec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+pResp.Poll.PollID+"/votes", bobTok, nil)
	if votesRec.Code != http.StatusOK {
		t.Fatalf("get poll votes failed: %d %s", votesRec.Code, votesRec.Body.String())
	}
	var votesResp struct {
		Votes []struct {
			UserUID     string `json:"user_uid"`
			VotedAtUnix int64  `json:"voted_at_unix"`
		} `json:"votes"`
	}
	_ = json.Unmarshal(votesRec.Body.Bytes(), &votesResp)
	if len(votesResp.Votes) != 1 || votesResp.Votes[0].VotedAtUnix <= pResp.Poll.CreatedAt.Unix() {
		t.Fatalf("V-06 REGRESSION: expected real voted_at_unix > poll.CreatedAt (%d), got %+v", pResp.Poll.CreatedAt.Unix(), votesResp.Votes)
	}
	if badOptVotes := doReq(t, h, http.MethodGet, "/api/v1/polls/"+pResp.Poll.PollID+"/votes?option_index=notanint", bobTok, nil); badOptVotes.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid option_index query param, got %d", badOptVotes.Code)
	}
	// Close poll -> deleting an option MUST return 400!
	_ = doReq(t, h, http.MethodPost, "/api/v1/polls/"+pResp.Poll.PollID+"/close", bobTok, nil)
	if delClosed := doReq(t, h, http.MethodDelete, "/api/v1/polls/"+pResp.Poll.PollID+"/answers/2", bobTok, nil); delClosed.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting option on closed poll, got %d %s", delClosed.Code, delClosed.Body.String())
	}

	// Anonymous + HideResultsUntilClose privacy redaction test
	privPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": 2, "question": "Secret Poll",
		"options": []string{"Yes", "No"}, "is_anonymous": true, "hide_results_until_close": true,
	})
	var privResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(privPollRec.Body.Bytes(), &privResp)
	aliceVotePriv := doReq(t, h, http.MethodPost, "/api/v1/polls/"+privResp.Poll.PollID+"/vote", aliceTok, map[string]any{"option_indices": []int{0}})
	if aliceVotePriv.Code != http.StatusOK {
		t.Fatalf("vote secret poll failed: %d %s", aliceVotePriv.Code, aliceVotePriv.Body.String())
	}
	if strings.Contains(aliceVotePriv.Body.String(), "vote_records") || strings.Contains(aliceVotePriv.Body.String(), `"u_r6_alice"`) {
		t.Fatalf("SECURITY REGRESSION: anonymous/hidden poll leaked voter UID or vote_records: %s", aliceVotePriv.Body.String())
	}
	var aliceView struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(aliceVotePriv.Body.Bytes(), &aliceView)
	if aliceView.Poll.TotalVoters != 0 || aliceView.Poll.Options[0].VoteCount != 0 || len(aliceView.Poll.MyVotes) != 1 || aliceView.Poll.MyVotes[0] != 0 || !aliceView.Poll.Options[0].IsChosen {
		t.Fatalf("expected hidden counts=0 + my_votes=[0] + is_chosen=true for non-creator voter, got %+v", aliceView.Poll)
	}
	creatorGetPriv := doReq(t, h, http.MethodGet, "/api/v1/polls/"+privResp.Poll.PollID, bobTok, nil)
	var creatorView struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(creatorGetPriv.Body.Bytes(), &creatorView)
	if creatorView.Poll.TotalVoters != 1 || creatorView.Poll.Options[0].VoteCount != 1 || len(creatorView.Poll.Options[0].VoterUIDs) != 0 {
		t.Fatalf("expected creator to see total_voters=1, vote_count=1 with anonymous voter_uids=[], got %+v", creatorView.Poll)
	}

	// GAP-05: Repeat & silent scheduled message + PATCH reschedule repeat_period_sec/silent (V-08) + renewal + <86400s rejected
	if badRep := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": 2, "send_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"repeat_period_sec": 3600, "payload": map[string]any{"type": 1, "text": "too fast"},
	}); badRep.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for repeat_period_sec < 86400, got %d", badRep.Code)
	}
	futureTime := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	reschedCreate := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": 2, "send_at": futureTime,
		"payload": map[string]any{"type": 1, "text": "可改周期定时"},
	})
	var rcResp struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(reschedCreate.Body.Bytes(), &rcResp)
	// Invalid repeat_period_sec on PATCH -> 400
	if badPatch := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+rcResp.Scheduled.ID, bobTok, map[string]any{
		"repeat_period_sec": 3600,
	}); badPatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid repeat_period_sec on PATCH, got %d", badPatch.Code)
	}
	// Valid PATCH updating repeat_period_sec=604800 and silent=true (without payload!)
	okPatch := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+rcResp.Scheduled.ID, bobTok, map[string]any{
		"repeat_period_sec": 604800,
		"silent":            true,
	})
	if okPatch.Code != http.StatusOK {
		t.Fatalf("PATCH scheduled repeat/silent failed: %d %s", okPatch.Code, okPatch.Body.String())
	}
	var upResp struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(okPatch.Body.Bytes(), &upResp)
	if upResp.Scheduled.RepeatPeriodSec != 604800 || !upResp.Scheduled.Silent {
		t.Fatalf("V-08 REGRESSION: expected repeat=604800 silent=true after PATCH, got %+v", upResp.Scheduled)
	}
	// Disabled allow_repeat_scheduled -> PATCH with non-zero repeat returns 403!
	curSetRep, _ := st.GetSettings(ctx)
	curSetRep.Features.AllowRepeatScheduled = false
	_ = st.UpdateSettings(ctx, curSetRep)
	if forbidPatch := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/"+rcResp.Scheduled.ID, bobTok, map[string]any{
		"repeat_period_sec": 86400,
	}); forbidPatch.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on PATCH repeat when allow_repeat_scheduled=false, got %d", forbidPatch.Code)
	}
	curSetRep.Features.AllowRepeatScheduled = true
	_ = st.UpdateSettings(ctx, curSetRep)
	// Clean up test scheduled msg, then verify 20-active-repeat cap on PATCH (non-repeating -> repeating returns 400)!
	_ = st.CancelScheduledMessage(ctx, "u_r6_bob", rcResp.Scheduled.ID)
	capIDs := make([]string, 0, models.MaxActiveRepeatSchedulesPerUser)
	for i := 0; i < models.MaxActiveRepeatSchedulesPerUser; i++ {
		id := fmt.Sprintf("sch_r29_cap_%d", i)
		capIDs = append(capIDs, id)
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: id, OwnerUID: "u_r6_bob", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
			PayloadJSON: `{"type":1,"text":"cap"}`, SendAt: time.Now().UTC().Add(48 * time.Hour),
			RepeatPeriodSec: 86400, Status: "pending",
		})
	}
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r29_cap_target", OwnerUID: "u_r6_bob", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: `{"type":1,"text":"cap target"}`, SendAt: time.Now().UTC().Add(48 * time.Hour),
		RepeatPeriodSec: 0, Status: "pending",
	})
	if capPatch := doReq(t, h, http.MethodPatch, "/api/v1/scheduled/sch_r29_cap_target", bobTok, map[string]any{
		"repeat_period_sec": 86400,
	}); capPatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when exceeding 20-active-repeat cap on PATCH, got %d %s", capPatch.Code, capPatch.Body.String())
	}
	for _, id := range capIDs {
		_ = st.CancelScheduledMessage(ctx, "u_r6_bob", id)
	}
	_ = st.CancelScheduledMessage(ctx, "u_r6_bob", "sch_r29_cap_target")

	pastDue := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339)
	okRep := doReq(t, h, http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": grp.GroupID, "channel_type": 2, "send_at": pastDue,
		"repeat_period_sec": 86400, "silent": true,
		"payload": map[string]any{"type": 1, "text": "每日提醒"},
	})
	if okRep.Code != http.StatusCreated {
		t.Fatalf("create repeat scheduled failed: %d %s", okRep.Code, okRep.Body.String())
	}
	if dispatched := srv.DispatchDueScheduled(ctx); dispatched < 1 {
		t.Fatalf("expected scheduled message dispatched, got %d", dispatched)
	}
	pendingList, _ := st.ListScheduledMessages(ctx, "u_r6_bob")
	if len(pendingList) != 1 || pendingList[0].RepeatPeriodSec != 86400 || !pendingList[0].Silent || !pendingList[0].SendAt.After(time.Now()) {
		t.Fatalf("expected auto-renewed next occurrence (+86400s, silent=true), got %+v", pendingList)
	}

	// GAP-06: Admin bulk delete member reactions
	msgID := "m_r29_react_target"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: msgID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_bob", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"hi"}`,
	})
	_, _ = st.ToggleReaction(ctx, msgID, "u_r6_alice", "👍")
	bulkRec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_alice/reactions", bobTok, nil)
	if bulkRec.Code != http.StatusOK || !strings.Contains(bulkRec.Body.String(), `"affected_count":1`) {
		t.Fatalf("bulk delete member reactions failed: %d %s", bulkRec.Code, bulkRec.Body.String())
	}

	// GAP-08: Group call comments — active participant guard + per-call MessagesEnabled + global flags!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	_ = st.UpdateSettings(ctx, curSet)
	gc, _ := st.CreateOrGetGroupCall(ctx, grp.GroupID, "u_r6_bob", "Standup", false)
	// Non-joined member MUST be rejected 403!
	if nonJoin := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "未入房弹幕"}); nonJoin.Code != http.StatusForbidden {
		t.Fatalf("SECURITY REGRESSION: non-joined member sent group call comment, got %d %s", nonJoin.Code, nonJoin.Body.String())
	}
	// Join call -> comment succeeds
	if _, jErr := st.JoinGroupCall(ctx, gc.CallID, "u_r6_alice", false, false); jErr != nil {
		t.Fatalf("JoinGroupCall failed: %v", jErr)
	}
	cRec := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "收到！"})
	if cRec.Code != http.StatusCreated {
		t.Fatalf("send group call comment failed: %d %s", cRec.Code, cRec.Body.String())
	}
	lRec := doReq(t, h, http.MethodGet, "/api/v1/group-calls/"+gc.CallID+"/comments", bobTok, nil)
	if lRec.Code != http.StatusOK || !strings.Contains(lRec.Body.String(), "收到！") {
		t.Fatalf("list group call comments failed: %d %s", lRec.Code, lRec.Body.String())
	}
	// Per-call MessagesEnabled=false -> blocked 403!
	_ = st.SetSystemKV(ctx, "group_call_msgs_enabled:"+gc.CallID, "false")
	if disPerCall := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "per call off"}); disPerCall.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when per-call MessagesEnabled=false, got %d", disPerCall.Code)
	}
	_ = st.SetSystemKV(ctx, "group_call_msgs_enabled:"+gc.CallID, "true")
	// Global allow_group_call_comments=false -> blocked 403!
	curSet.Features.AllowGroupCallComments = false
	_ = st.UpdateSettings(ctx, curSet)
	if disGlobal := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "global off"}); disGlobal.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_group_call_comments=false, got %d", disGlobal.Code)
	}
	// Global allow_group_call=false -> blocked 403 even when allow_group_call_comments=true!
	curSet.Features.AllowGroupCallComments = true
	curSet.Features.AllowGroupCall = false
	_ = st.UpdateSettings(ctx, curSet)
	if disCall := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "call off"}); disCall.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_group_call=false, got %d", disCall.Code)
	}

	// GAP-09: Suggest friend birthday (valid + invalid Feb 30)
	if bBad := doReq(t, h, http.MethodPost, "/api/v1/users/u_r6_bob/suggest-birthday", aliceTok, map[string]any{
		"day": 30, "month": 2, "year": 2000,
	}); bBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid Feb 30 birthday, got %d", bBad.Code)
	}
	if bOk := doReq(t, h, http.MethodPost, "/api/v1/users/u_r6_bob/suggest-birthday", aliceTok, map[string]any{
		"day": 15, "month": 8, "year": 1995,
	}); bOk.Code != http.StatusOK {
		t.Fatalf("suggest birthday failed: %d %s", bOk.Code, bOk.Body.String())
	}
	_ = adminTok
}

func TestRound29_R3_REST_SecurityRemediations(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Create unrelated non-member user Charlie.
	charlie := &models.User{
		UID: "u_r29_r3_charlie", Username: "r29r3charlie", Nickname: "Charlie", Role: "user", Status: "active",
	}
	if err := st.CreateUser(ctx, charlie); err != nil {
		t.Fatalf("CreateUser charlie: %v", err)
	}
	if err := st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_r29_r3_charlie",
		UID:          charlie.UID,
		Platform:     "web",
		DeviceName:   "CharlieTest",
		LastActiveAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession charlie: %v", err)
	}
	charlieTok, err := srv.signJWTWithSession(charlie, "sess_r29_r3_charlie")
	if err != nil {
		t.Fatalf("signJWT charlie: %v", err)
	}

	privGrp := &models.Group{
		GroupID: "g_r29_r3_rest_priv", Name: "REST Private Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, privGrp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	msgID := "m_r29_r3_rest_react"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: msgID, ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"private"}`,
	})
	_, _ = st.ToggleReaction(ctx, msgID, "u_r6_bob", "🔥")

	aliceWSCh := srv.Hub().RegisterMockOnlineForTest("u_r6_alice", "r29_r3_rest_ws", []string{privGrp.GroupID})

	// 1. R2 P1-1: Non-member calling bulk delete member reactions with targetUID == callerUID MUST return 403 and emit 0 WS events!
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+privGrp.GroupID+"/members/u_r29_r3_charlie/reactions", charlieTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("R2 P1-1 REGRESSION: non-member self bulk reaction delete expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	select {
	case leaked := <-aliceWSCh:
		t.Fatalf("R2 P1-1 REGRESSION: rejected non-member REST bulk reaction delete emitted WS event: %s", string(leaked))
	case <-time.After(60 * time.Millisecond):
	}
	if reacts, _ := st.GetReactions(ctx, msgID); len(reacts["🔥"]) != 1 {
		t.Fatalf("R2 P1-1 REGRESSION: bob reaction modified by rejected non-member: %+v", reacts)
	}

	// 2. R2 P1-1: Banned member calling bulk delete member reactions with targetUID == callerUID MUST return 403!
	_ = st.AddGroupBan(ctx, privGrp.GroupID, "u_r6_bob")
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+privGrp.GroupID+"/members/u_r6_bob/reactions", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("R2 P1-1 REGRESSION: banned member self bulk reaction delete expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.RemoveGroupBan(ctx, privGrp.GroupID, "u_r6_bob")

	// 3. Sec P2-4a: Kicked/banned group call creator MUST lose moderation privilege on DELETE /api/v1/group-calls/{callID}/comments/{commentID}!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	_ = st.UpdateSettings(ctx, curSet)
	gc, err := st.CreateOrGetGroupCall(ctx, privGrp.GroupID, "u_r6_bob", "REST Kick Call", false)
	if err != nil {
		t.Fatalf("CreateOrGetGroupCall: %v", err)
	}
	_, _ = st.JoinGroupCall(ctx, gc.CallID, "u_r6_alice", false, false)
	cRec := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{"text": "alice comment"})
	if cRec.Code != http.StatusCreated {
		t.Fatalf("alice send comment failed: %d %s", cRec.Code, cRec.Body.String())
	}
	var cResp struct {
		Comment struct {
			ID int `json:"id"`
		} `json:"comment"`
	}
	_ = json.Unmarshal(cRec.Body.Bytes(), &cResp)
	_ = st.RemoveGroupMember(ctx, privGrp.GroupID, "u_r6_bob")
	_ = st.AddGroupBan(ctx, privGrp.GroupID, "u_r6_bob")
	if delRec := doReq(t, h, http.MethodDelete, fmt.Sprintf("/api/v1/group-calls/%s/comments/%d", gc.CallID, cResp.Comment.ID), bobTok, nil); delRec.Code != http.StatusForbidden {
		t.Fatalf("Sec P2-4a REGRESSION: kicked/banned call creator expected 403 deleting comment, got %d %s", delRec.Code, delRec.Body.String())
	}

	// 4. Logic P2-4a: handleCreatePoll MUST validate embedded link_url in option_meta_json via ValidateTextURLScheme!
	for _, badMeta := range []string{
		`{"0":{"link_url":"javascript:alert(1)"}}`,
		`{"0":{"linkUrl":"data:text/html,<script>alert(1)</script>"}}`,
		`{"0":{"link_url":"file:///etc/passwd"}}`,
		`{not-valid-json`,
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id":       privGrp.GroupID,
			"channel_type":     2,
			"question":         "XSS Poll Test",
			"options":          []string{"A", "B"},
			"option_meta_json": badMeta,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Logic P2-4a REGRESSION: expected 400 for bad option_meta_json=%s, got %d %s", badMeta, rec.Code, rec.Body.String())
		}
	}
	if okRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       privGrp.GroupID,
		"channel_type":     2,
		"question":         "Valid Meta Poll",
		"options":          []string{"A", "B"},
		"option_meta_json": `{"0":{"link_url":"https://example.com/poll"}}`,
	}); okRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid https option_meta_json, got %d %s", okRec.Code, okRec.Body.String())
	}
}

func TestRound29_R4_REST_SecurityRemediations(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Create Charlie (unrelated/blocked user) & Dave (banned group admin).
	mkRESTUser := func(uid, username, nick string) (*models.User, string) {
		u := &models.User{UID: uid, Username: username, Nickname: nick, Role: "user", Status: "active"}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", uid, err)
		}
		sid := "sess_" + uid
		if err := st.CreateSession(ctx, &models.UserSession{
			SessionID: sid, UID: uid, Platform: "web", DeviceName: nick, LastActiveAt: time.Now(),
		}); err != nil {
			t.Fatalf("CreateSession %s: %v", uid, err)
		}
		tok, err := srv.signJWTWithSession(u, sid)
		if err != nil {
			t.Fatalf("signJWT %s: %v", uid, err)
		}
		return u, tok
	}
	charlie, charlieTok := mkRESTUser("u_r29_r4_charlie", "r29r4charlie", "Charlie")
	dave, daveTok := mkRESTUser("u_r29_r4_dave", "r29r4dave", "Dave")

	privGrp := &models.Group{
		GroupID: "g_r29_r4_rest_priv", Name: "R4 REST Private", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob", dave.UID},
	}
	if err := st.CreateGroup(ctx, privGrp); err != nil {
		t.Fatalf("CreateGroup privGrp: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, privGrp.GroupID, dave.UID, "u_r6_alice", "admin", map[string]bool{
		"manage_ranks":            true,
		"manage_welcome_messages": true,
		"ban_users":               true,
		"change_info":             true,
		"delete_messages":         true,
	}, "DaveAdmin"); err != nil {
		t.Fatalf("SetGroupAdmin dave: %v", err)
	}
	if err := st.AddGroupBan(ctx, privGrp.GroupID, dave.UID); err != nil {
		t.Fatalf("AddGroupBan dave: %v", err)
	}

	// ==================== R3 P2-1: Case-Insensitive OptionMetaJSON & Entities URL Validation ====================
	for _, badMeta := range []string{
		`{"0":{"LINK_URL":"javascript:alert(1)"}}`,
		`{"0":{"LinkUrl":"data:text/html,1"}}`,
		`{"0":{"URL":"vbscript:msgbox(1)"}}`,
		`{"0":{"link_url":12345}}`,
		`{"0":{"entities":[{"type":"text_url","url":"javascript:alert(1)"}]}}`,
		`{"0":{"ENTITIES":[{"type":"text_url","URL":"data:text/html,1"}]}}`,
		`{"0":{"entities":[{"type":"text_url","url":999}]}}`,
		`{"0":{"entities":"not-an-array"}}`,
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id":       privGrp.GroupID,
			"channel_type":     2,
			"question":         "R4 P2-1 XSS Poll",
			"options":          []string{"A", "B"},
			"option_meta_json": badMeta,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("R3 P2-1 REGRESSION: expected 400 for option_meta_json=%s, got %d %s", badMeta, rec.Code, rec.Body.String())
		}
	}
	validPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       privGrp.GroupID,
		"channel_type":     2,
		"question":         "R4 Valid Meta Poll",
		"options":          []string{"A", "B"},
		"open_answers":     true,
		"option_meta_json": `{"0":{"LINK_URL":"https://example.com","entities":[{"type":"text_url","url":"https://example.org"}]}}`,
	})
	if validPollRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid case-insensitive https option_meta_json, got %d %s", validPollRec.Code, validPollRec.Body.String())
	}
	var validPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(validPollRec.Body.Bytes(), &validPollResp)
	// Also verify handleAddPollAnswer rejects unsafe entity URL even when link_url is safe.
	if badEntAns := doReq(t, h, http.MethodPost, "/api/v1/polls/"+validPollResp.Poll.PollID+"/answers", bobTok, map[string]any{
		"text":     "Bad Entity Option",
		"link_url": "https://example.com",
		"entities": []map[string]any{{"type": "text_url", "URL": "javascript:alert(1)"}},
	}); badEntAns.Code != http.StatusBadRequest {
		t.Fatalf("R3 P2-1 REGRESSION: handleAddPollAnswer with unsafe entity URL expected 400, got %d %s", badEntAns.Code, badEntAns.Body.String())
	}

	// ==================== R3 P2-4: handleSetAIChatStyle Canonical p: Pair + IsBlocked + IsGroupBanned ====================
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, curSet)
	_ = st.BlockUser(ctx, "u_r6_alice", charlie.UID)

	for _, tc := range []struct {
		name      string
		tok       string
		callerUID string
		chID      string
		chType    uint8
		peerKey   string
	}{
		{"canonical_blocked_pair", aliceTok, "u_r6_alice", "p:u_r6_alice:" + charlie.UID, 1, "1:" + charlie.UID},
		{"canonical_blocked_pair_reverse", charlieTok, charlie.UID, "p:u_r6_alice:" + charlie.UID, 1, "1:u_r6_alice"},
		{"canonical_nonexistent_pair", aliceTok, "u_r6_alice", "p:u_r6_alice:u_does_not_exist_r4", 1, "1:u_does_not_exist_r4"},
		{"bare_blocked_uid", aliceTok, "u_r6_alice", charlie.UID, 1, "1:" + charlie.UID},
		{"canonical_other_users_pair", bobTok, "u_r6_bob", "p:u_r6_alice:" + charlie.UID, 1, "1:p:u_r6_alice:" + charlie.UID},
		{"banned_group_member", daveTok, dave.UID, privGrp.GroupID, 2, "2:" + privGrp.GroupID},
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/ai/chat-style", tc.tok, map[string]any{
			"channel_id":   tc.chID,
			"channel_type": tc.chType,
			"style":        map[string]any{"proofread": true},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("R3 P2-4 REGRESSION (%s): expected 403, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if stored, _ := st.GetAIChatStyle(ctx, tc.callerUID, tc.peerKey); stored != "" {
			t.Fatalf("R3 P2-4 REGRESSION (%s): ai_chat_styles written despite 403: %q", tc.name, stored)
		}
	}
	// Self-chat canonical "p:<caller>:<caller>" remains allowed.
	if okSelf := doReq(t, h, http.MethodPost, "/api/v1/ai/chat-style", aliceTok, map[string]any{
		"channel_id":   "p:u_r6_alice:u_r6_alice",
		"channel_type": 1,
		"style":        map[string]any{"emojify": true},
	}); okSelf.Code != http.StatusOK {
		t.Fatalf("expected 200 for self-chat canonical p: style, got %d %s", okSelf.Code, okSelf.Body.String())
	}

	// ==================== Exhaustive-Sweep REST Sibling Guards ====================
	// 1. Banned group admin MUST NOT mutate members (rank/ban), group settings, or welcome messages!
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+privGrp.GroupID+"/members/u_r6_bob", daveTok, map[string]any{
		"custom_rank": "HijackedRank",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned admin PATCH member rank expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+privGrp.GroupID+"/settings", daveTok, map[string]any{
		"allow_member_edit_rank": false,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned admin PATCH group settings expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: privGrp.GroupID, MsgSeq: 1, PayloadJSON: `{"text":"Safe welcome"}`, CreatedBy: "u_r6_alice",
	})
	if rec := doReq(t, h, http.MethodGet, "/api/v1/groups/"+privGrp.GroupID+"/welcome-messages", daveTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned admin GET welcome expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+privGrp.GroupID+"/welcome-messages", daveTok, map[string]any{
		"msg_seq": 2, "text": "hijack",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned admin PUT welcome expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+privGrp.GroupID+"/welcome-messages/1", daveTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned admin DELETE welcome expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. All 6 REST poll endpoints MUST block PreHistoryHidden, recalled, expired, and banned callers!
	assertAllSixRESTPollEndpoints403 := func(label, tok, pollID string) {
		t.Helper()
		beforePoll, _ := st.GetPoll(ctx, pollID)
		beforeOpts := len(beforePoll.Options)
		beforeVotes := beforePoll.TotalVoters
		for _, call := range []struct {
			name, method, path string
			body               any
		}{
			{"get", http.MethodGet, "/api/v1/polls/" + pollID, nil},
			{"vote", http.MethodPost, "/api/v1/polls/" + pollID + "/vote", map[string]any{"option_indices": []int{0}}},
			{"add_answer", http.MethodPost, "/api/v1/polls/" + pollID + "/answers", map[string]any{"text": "Injected"}},
			{"del_answer", http.MethodDelete, "/api/v1/polls/" + pollID + "/answers/0", nil},
			{"votes", http.MethodGet, "/api/v1/polls/" + pollID + "/votes", nil},
			{"close", http.MethodPost, "/api/v1/polls/" + pollID + "/close", nil},
		} {
			rec := doReq(t, h, call.method, call.path, tok, call.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("SIBLING REGRESSION (%s / %s): expected 403, got %d %s", label, call.name, rec.Code, rec.Body.String())
			}
		}
		afterPoll, _ := st.GetPoll(ctx, pollID)
		if len(afterPoll.Options) != beforeOpts || afterPoll.TotalVoters != beforeVotes || afterPoll.IsClosed != beforePoll.IsClosed {
			t.Fatalf("SIBLING REGRESSION (%s): poll mutated!", label)
		}
	}

	seedRESTPoll := func(groupID, pollID, msgID string, createdAt time.Time, recalled bool, expiresAt *time.Time) {
		_ = st.CreatePoll(ctx, &models.Poll{
			PollID: pollID, MessageID: msgID, ChannelID: groupID, ChannelType: models.ChannelTypeGroup,
			CreatorUID: "u_r6_alice", Question: "REST Secret " + pollID, OpenAnswers: true, IsAnonymous: false,
			Options: []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}}, CreatedAt: createdAt,
		})
		_, _ = st.VotePoll(ctx, pollID, "u_r6_alice", []int{0})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: msgID, ChannelID: groupID, ChannelType: models.ChannelTypeGroup,
			FromUID: "u_r6_alice", MsgType: models.MsgTypePoll,
			PayloadJSON: fmt.Sprintf(`{"type":12,"poll":{"poll_id":%q}}`, pollID),
			IsRecalled:  recalled, ExpiresAt: expiresAt, CreatedAt: createdAt,
		})
	}

	// PreHistoryHidden
	phGrp := &models.Group{
		GroupID: "g_r29_r4_rest_ph", Name: "R4 REST PH", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", PreHistoryHidden: true, MemberUIDs: []string{"u_r6_alice"},
	}
	_ = st.CreateGroup(ctx, phGrp)
	seedRESTPoll(phGrp.GroupID, "poll_r29_r4_rest_ph", "m_r29_r4_rest_ph", time.Now().UTC().Add(-20*time.Minute), false, nil)
	_ = st.AddGroupMembers(ctx, phGrp.GroupID, []string{"u_r6_bob"})
	assertAllSixRESTPollEndpoints403("REST_PreHistoryHidden", bobTok, "poll_r29_r4_rest_ph")

	// Recalled
	seedRESTPoll(privGrp.GroupID, "poll_r29_r4_rest_rec", "m_r29_r4_rest_rec", time.Now().UTC().Add(-5*time.Minute), true, nil)
	assertAllSixRESTPollEndpoints403("REST_Recalled", bobTok, "poll_r29_r4_rest_rec")

	// Expired
	expAt := time.Now().UTC().Add(-time.Minute)
	seedRESTPoll(privGrp.GroupID, "poll_r29_r4_rest_exp", "m_r29_r4_rest_exp", time.Now().UTC().Add(-10*time.Minute), false, &expAt)
	assertAllSixRESTPollEndpoints403("REST_Expired", bobTok, "poll_r29_r4_rest_exp")

	// Banned admin on active visible poll
	assertAllSixRESTPollEndpoints403("REST_BannedAdmin", daveTok, validPollResp.Poll.PollID)

	// 3. Banned member/admin MUST be blocked on POST /polls, POST /scheduled, POST /ai/summarize (message_id), and DELETE /messages/{id}/reactions/{uid} (also recalled)!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", daveTok, map[string]any{
		"channel_id": privGrp.GroupID, "channel_type": 2, "question": "Banned?", "options": []string{"Y", "N"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned member POST /polls expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", daveTok, map[string]any{
		"channel_id": privGrp.GroupID, "channel_type": 2,
		"payload": map[string]any{"type": 1, "text": "banned sched"},
		"send_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned member POST /scheduled expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	visMsgID := "m_r29_r4_rest_vis"
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: visMsgID, ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"Private secret text to summarize"}`,
	})
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/summarize", daveTok, map[string]any{
		"message_id": visMsgID,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned member POST /ai/summarize expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/messages/"+visMsgID+"/reactions/"+dave.UID, daveTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: banned member DELETE message reaction expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/v1/messages/m_r29_r4_rest_rec/reactions/u_r6_bob", bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("SIBLING REGRESSION: recalled msg DELETE reaction expected 403, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound29_R5_RESTPolish(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	mkUser := func(uid, username, nick string) (*models.User, string) {
		u := &models.User{UID: uid, Username: username, Nickname: nick, Role: "user", Status: "active"}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", uid, err)
		}
		sid := "sess_" + uid
		if err := st.CreateSession(ctx, &models.UserSession{
			SessionID: sid, UID: uid, Platform: "web", DeviceName: nick, LastActiveAt: time.Now(),
		}); err != nil {
			t.Fatalf("CreateSession %s: %v", uid, err)
		}
		tok, err := srv.signJWTWithSession(u, sid)
		if err != nil {
			t.Fatalf("signJWT %s: %v", uid, err)
		}
		return u, tok
	}
	banOnlyAdm, banOnlyTok := mkUser("u_r29_r5_banadm", "r29r5banadm", "BanOnlyAdmin")
	fullAdm, fullAdmTok := mkUser("u_r29_r5_fulladm", "r29r5fulladm", "FullAdmin")

	grp := &models.Group{
		GroupID: "g_r29_r5_rest", Name: "R5 REST Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob", banOnlyAdm.UID, fullAdm.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, grp.GroupID, banOnlyAdm.UID, "u_r6_alice", "admin", map[string]bool{
		"ban_users": true,
	}, "BanAdm"); err != nil {
		t.Fatalf("SetGroupAdmin banOnlyAdm: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, grp.GroupID, fullAdm.UID, "u_r6_alice", "admin", map[string]bool{
		"ban_users":    true,
		"manage_ranks": true,
	}, "FullAdm"); err != nil {
		t.Fatalf("SetGroupAdmin fullAdm: %v", err)
	}

	// 1. buildWelcomePayloadJSON & handleSendGroupCallComment MUST reject javascript:/data: entity URLs (400) while allowing https://!
	for _, badURL := range []string{"javascript:alert(1)", "data:text/html,<script>alert(1)</script>"} {
		if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
			"msg_seq": 1,
			"text":    "Click here",
			"entities": []map[string]any{
				{"type": "text_url", "offset": 0, "length": 5, "url": badURL},
			},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("R5 P2 REGRESSION: welcome message accepted unsafe entity URL %q: %d %s", badURL, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
			"msg_seq": 1,
			"text":    "Click here",
			"entities": []map[string]any{
				{"type": "bold", "offset": 0, "length": 5, "URL": badURL},
			},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("R5 P2 REGRESSION: welcome message accepted uppercase URL %q on non-link entity: %d %s", badURL, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"msg_seq": 1,
		"text":    "Click here",
		"entities": []map[string]any{
			{"type": "text_url", "offset": 0, "length": 5, "url": "https://example.com/welcome"},
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected valid https entity in welcome message to succeed, got %d %s", rec.Code, rec.Body.String())
	}

	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	_ = st.UpdateSettings(ctx, curSet)
	gc, err := st.CreateOrGetGroupCall(ctx, grp.GroupID, "u_r6_alice", "R5 Call", false)
	if err != nil {
		t.Fatalf("CreateOrGetGroupCall: %v", err)
	}
	for _, badURL := range []string{"javascript:alert(1)", "data:text/html,xss"} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{
			"text": "Hello link",
			"entities": []map[string]any{
				{"type": "text_url", "offset": 0, "length": 5, "url": badURL},
			},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("R5 P2 REGRESSION: group call comment accepted unsafe entity URL %q: %d %s", badURL, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/group-calls/"+gc.CallID+"/comments", aliceTok, map[string]any{
		"text": "Hello link",
		"entities": []map[string]any{
			{"type": "text_url", "offset": 0, "length": 5, "url": "https://example.com/call"},
		},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("expected valid https entity in group call comment to succeed, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. handleAICompose MUST return 403 upfront when allow_ai_tools=false (even for nonexistent tone_id/slug)
	// and 400 (NOT 502) on empty text when enabled!
	curSet.Features.AllowAITools = false
	_ = st.UpdateSettings(ctx, curSet)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", aliceTok, map[string]any{
		"text":    "hello",
		"tone_id": 999999,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("R5 P2 REGRESSION: handleAICompose with allow_ai_tools=false & nonexistent tone_id expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", aliceTok, map[string]any{
		"text":      "hello",
		"tone_slug": "nonexistent_slug_r5",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("R5 P2 REGRESSION: handleAICompose with allow_ai_tools=false & nonexistent tone_slug expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	curSet.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, curSet)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/ai/compose", aliceTok, map[string]any{
		"text": "   ",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("R5 P2 REGRESSION: handleAICompose empty text expected 400, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. handleUpdateGroupMember: ban_users-only sub-admin MUST NOT piggyback custom_rank OR custom_title alongside is_muted (403, 0 DB mutation),
	// while fullAdm (ban_users + manage_ranks) succeeds AND emits BOTH group.member_updated AND group.updated!
	for _, field := range []string{"custom_rank", "custom_title"} {
		if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_bob", banOnlyTok, map[string]any{
			field:      "Piggybacked",
			"is_muted": true,
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("R5 P2 REGRESSION: ban_users-only sub-admin piggybacked %s+is_muted, expected 403 got %d %s", field, rec.Code, rec.Body.String())
		}
	}
	bobInfoBefore, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob")
	if bobInfoBefore.CustomTitle != "" || bobInfoBefore.IsMuted {
		t.Fatalf("R5 P2 REGRESSION: rejected combined PATCH mutated bob state: %+v", bobInfoBefore)
	}
	bobWS := srv.Hub().RegisterMockOnlineForTest("u_r6_bob", "sess_r5_bob_ws", []string{grp.GroupID})
	if rec := doReq(t, h, http.MethodPatch, "/api/v1/groups/"+grp.GroupID+"/members/u_r6_bob", fullAdmTok, map[string]any{
		"custom_rank": "LegitRank",
		"is_muted":    true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected fullAdm combined rank+mute PATCH to succeed, got %d %s", rec.Code, rec.Body.String())
	}
	bobInfoAfter, _ := st.GetGroupMemberInfo(ctx, grp.GroupID, "u_r6_bob")
	if bobInfoAfter.CustomTitle != "LegitRank" || !bobInfoAfter.IsMuted {
		t.Fatalf("expected bob rank=LegitRank & is_muted=true, got %+v", bobInfoAfter)
	}
	var sawRankEvt, sawGroupUpdEvt bool
	deadline := time.After(time.Second)
	for !sawRankEvt || !sawGroupUpdEvt {
		select {
		case raw := <-bobWS:
			s := string(raw)
			if strings.Contains(s, `"group.member_updated"`) {
				sawRankEvt = true
			}
			if strings.Contains(s, `"group.updated"`) {
				sawGroupUpdEvt = true
			}
		case <-deadline:
			t.Fatalf("R5 P2 REGRESSION: combined rank+mute PATCH missing WS broadcast(s): sawRankEvt=%v sawGroupUpdEvt=%v", sawRankEvt, sawGroupUpdEvt)
		}
	}

	// 4. checkPollAccess MUST fail closed (403) when p.MessageID points to a deleted/missing audit row,
	// AND enforce PreHistoryHidden / ClearWatermark fallback when p.MessageID == ""!
	orphanPoll := &models.Poll{
		PollID:      "poll_r29_r5_orphan",
		MessageID:   "m_r29_r5_deleted_topic_msg",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		CreatorUID:  "u_r6_alice",
		Question:    "Deleted topic poll?",
		OpenAnswers: true,
		Options:     []models.PollOption{{Index: 0, Text: "Yes"}, {Index: 1, Text: "No"}},
		CreatedAt:   time.Now().UTC(),
	}
	if err := st.CreatePoll(ctx, orphanPoll); err != nil {
		t.Fatalf("CreatePoll(orphan): %v", err)
	}
	for _, call := range []struct {
		name, method, path string
		body               any
	}{
		{"get", http.MethodGet, "/api/v1/polls/" + orphanPoll.PollID, nil},
		{"vote", http.MethodPost, "/api/v1/polls/" + orphanPoll.PollID + "/vote", map[string]any{"option_indices": []int{0}}},
		{"add_answer", http.MethodPost, "/api/v1/polls/" + orphanPoll.PollID + "/answers", map[string]any{"text": "Extra"}},
		{"del_answer", http.MethodDelete, "/api/v1/polls/" + orphanPoll.PollID + "/answers/0", nil},
		{"votes", http.MethodGet, "/api/v1/polls/" + orphanPoll.PollID + "/votes", nil},
		{"close", http.MethodPost, "/api/v1/polls/" + orphanPoll.PollID + "/close", nil},
	} {
		if rec := doReq(t, h, call.method, call.path, bobTok, call.body); rec.Code != http.StatusForbidden {
			t.Fatalf("R5 P2 REGRESSION (orphan poll %s): expected 403 fail-closed, got %d %s", call.name, rec.Code, rec.Body.String())
		}
	}

	// Empty MessageID group poll under PreHistoryHidden=true MUST reject later-joining Bob (403) while allowing creator Alice (200)!
	phGrp := &models.Group{
		GroupID: "g_r29_r5_ph_poll", Name: "R5 PH EmptyMsgID Poll", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", PreHistoryHidden: true, MemberUIDs: []string{"u_r6_alice"},
	}
	if err := st.CreateGroup(ctx, phGrp); err != nil {
		t.Fatalf("CreateGroup(phGrp): %v", err)
	}
	noMsgPoll := &models.Poll{
		PollID:      "poll_r29_r5_empty_msgid",
		MessageID:   "",
		ChannelID:   phGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		CreatorUID:  "u_r6_alice",
		Question:    "Pre-history empty msgid poll?",
		Options:     []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		CreatedAt:   time.Now().UTC().Add(-20 * time.Minute),
	}
	if err := st.CreatePoll(ctx, noMsgPoll); err != nil {
		t.Fatalf("CreatePoll(noMsgPoll): %v", err)
	}
	if err := st.AddGroupMembers(ctx, phGrp.GroupID, []string{"u_r6_bob"}); err != nil {
		t.Fatalf("AddGroupMembers: %v", err)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+noMsgPoll.PollID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("R5 P2 REGRESSION (empty MessageID PreHistoryHidden poll): expected 403 for Bob, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+noMsgPoll.PollID, aliceTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for creator Alice on empty MessageID poll, got %d %s", rec.Code, rec.Body.String())
	}

	// Empty MessageID group poll created BEFORE user's ClearWatermark MUST reject Bob (403)!
	clearedNoMsgPoll := &models.Poll{
		PollID:      "poll_r29_r5_empty_msgid_cleared",
		MessageID:   "",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		CreatorUID:  "u_r6_alice",
		Question:    "Cleared empty msgid poll?",
		Options:     []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		CreatedAt:   time.Now().UTC().Add(-10 * time.Minute),
	}
	if err := st.CreatePoll(ctx, clearedNoMsgPoll); err != nil {
		t.Fatalf("CreatePoll(clearedNoMsgPoll): %v", err)
	}
	if err := st.SetUserChannelClearWatermark(ctx, "u_r6_bob", grp.GroupID, time.Now().UTC()); err != nil {
		t.Fatalf("SetUserChannelClearWatermark: %v", err)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+clearedNoMsgPoll.PollID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("R5 P2 REGRESSION (empty MessageID ClearWatermark poll): expected 403 for Bob, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRound29_R6_WelcomeNilMapAndScheduledPollDelivery(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	grp := &models.Group{
		GroupID: "g_r29_r6_api", Name: "R6 API Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}

	// ==================== 1. Logic P1-2: buildWelcomePayloadJSON payload_json="null" MUST NOT panic ====================
	recOK := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"msg_seq":      1,
		"payload_json": "null",
		"text":         "Hello",
	})
	if recOK.Code != http.StatusOK {
		t.Fatalf("R5 Logic P1-2 REGRESSION (payload_json=\"null\" + text): expected 200, got %d %s", recOK.Code, recOK.Body.String())
	}
	recEmpty := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"msg_seq":      1,
		"payload_json": "null",
	})
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("R5 Logic P1-2 REGRESSION (payload_json=\"null\" alone): expected 400, got %d %s", recEmpty.Code, recEmpty.Body.String())
	}
	recBatch := doReq(t, h, http.MethodPut, "/api/v1/groups/"+grp.GroupID+"/welcome-messages", aliceTok, map[string]any{
		"messages": []map[string]any{
			{"msg_seq": 1, "payload_json": "null", "text": "Batch Hello"},
		},
	})
	if recBatch.Code != http.StatusOK {
		t.Fatalf("R5 Logic P1-2 REGRESSION (batch payload_json=\"null\" + text): expected 200, got %d %s", recBatch.Code, recBatch.Body.String())
	}

	// ==================== 2. Logic P1-1: Repeating Scheduled Poll Clone/Rebind on DispatchDueScheduled ====================
	// Seed template poll (unsent MessageID not in audit_messages, mirroring MTProto MessagesSendMedia(ScheduleDate>0)).
	oldClose := time.Now().UTC().Add(-10 * time.Minute)
	tplPoll := &models.Poll{
		PollID:                "poll_r29_r6_tpl",
		MessageID:             "m_r29_r6_unsent_tpl",
		ChannelID:             grp.GroupID,
		ChannelType:           models.ChannelTypeGroup,
		CreatorUID:            "u_r6_alice",
		Question:              "Daily Standup Check-in?",
		Description:           "Pick your status",
		AllowMultiple:         false,
		IsAnonymous:           false,
		OpenAnswers:           true,
		ShuffleAnswers:        true,
		RevotingDisabled:      false,
		HideResultsUntilClose: false,
		OptionMetaJSON:        `{"0":{"link_url":"https://example.com/status"}}`,
		ClosePeriod:           3600,
		CloseDate:             &oldClose,
		Options: []models.PollOption{
			{Index: 0, Text: "On Track"},
			{Index: 1, Text: "Blocked"},
		},
		CreatedAt: time.Now().UTC().Add(-20 * time.Minute),
	}
	if err := st.CreatePoll(ctx, tplPoll); err != nil {
		t.Fatalf("CreatePoll(tpl): %v", err)
	}
	schedPayloadRaw, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypePoll,
		"message_id": tplPoll.MessageID,
		"from_uid":   "u_r6_alice",
		"text":       "[投票] " + tplPoll.Question,
		"poll_id":    tplPoll.PollID,
		"poll":       tplPoll,
	})
	dueSM := &models.ScheduledMessage{
		ID:              "sch_r29_r6_poll_1",
		OwnerUID:        "u_r6_alice",
		ChannelID:       grp.GroupID,
		ChannelType:     models.ChannelTypeGroup,
		PayloadJSON:     string(schedPayloadRaw),
		SendAt:          time.Now().UTC().Add(-1 * time.Minute),
		RepeatPeriodSec: 86400,
		Status:          "pending",
	}
	if err := st.CreateScheduledMessage(ctx, dueSM); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}

	// Before delivery: template/unsent poll MUST remain 403 fail-closed on REST GET & vote (for both Alice and Bob)!
	for _, tok := range []string{aliceTok, bobTok} {
		if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+tplPoll.PollID, tok, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 fail-closed on unsent scheduled template poll GET, got %d %s", rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+tplPoll.PollID+"/vote", tok, map[string]any{"option_indices": []int{0}}); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 fail-closed on unsent scheduled template poll vote, got %d %s", rec.Code, rec.Body.String())
		}
	}

	// Occurrence #1 delivery via DispatchDueScheduled!
	beforeOcc1 := time.Now().UTC()
	if n := srv.DispatchDueScheduled(ctx); n != 1 {
		t.Fatalf("expected DispatchDueScheduled occurrence #1 to dispatch 1 message, got %d", n)
	}
	msgs1, err := st.ListChannelMessages(ctx, grp.GroupID, models.ChannelTypeGroup, 20)
	if err != nil || len(msgs1) != 1 {
		t.Fatalf("expected 1 delivered audit message after occurrence #1, got len=%d err=%v", len(msgs1), err)
	}
	var occ1Payload map[string]any
	_ = json.Unmarshal([]byte(msgs1[0].PayloadJSON), &occ1Payload)
	occ1PollID, _ := occ1Payload["poll_id"].(string)
	if occ1PollID == "" || occ1PollID == tplPoll.PollID {
		t.Fatalf("R5 Logic P1-1 REGRESSION: expected fresh occ1 poll_id != %q, got %q", tplPoll.PollID, occ1PollID)
	}
	occ1Poll, err := st.GetPoll(ctx, occ1PollID)
	if err != nil || occ1Poll == nil {
		t.Fatalf("GetPoll(occ1): %v", err)
	}
	if occ1Poll.MessageID != msgs1[0].MessageID {
		t.Fatalf("occ1 poll MessageID=%q != audit MessageID=%q", occ1Poll.MessageID, msgs1[0].MessageID)
	}
	if occ1Poll.CloseDate == nil || occ1Poll.CloseDate.Before(beforeOcc1.Add(3590*time.Second)) {
		t.Fatalf("expected occ1 CloseDate recomputed (+3600s) from delivery time, got %v", occ1Poll.CloseDate)
	}
	if occ1Poll.Description != tplPoll.Description || !occ1Poll.OpenAnswers || !occ1Poll.ShuffleAnswers || occ1Poll.OptionMetaJSON != tplPoll.OptionMetaJSON {
		t.Fatalf("occ1 poll missing Round 29 fields: %+v", occ1Poll)
	}

	// REST GET, vote (Bob), and close (Alice) on occurrence #1 MUST all return 200!
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+occ1PollID, bobTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("R5 Logic P1-1 REGRESSION: occ1 GET expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+occ1PollID+"/vote", bobTok, map[string]any{"option_indices": []int{0}}); rec.Code != http.StatusOK {
		t.Fatalf("R5 Logic P1-1 REGRESSION: occ1 vote expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+occ1PollID+"/close", aliceTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("R5 Logic P1-1 REGRESSION: occ1 close expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	// Template poll MUST STILL return 403 fail-closed!
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+tplPoll.PollID, bobTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected template poll to remain 403 fail-closed after delivery, got %d", rec.Code)
	}

	// Occurrence #2 (GAP-05 repeating schedule renewal): make the renewed pending entry due and dispatch again!
	allSched, err := st.ListScheduledMessages(ctx, "u_r6_alice")
	if err != nil {
		t.Fatalf("ListScheduledMessages: %v", err)
	}
	var renewedID string
	for _, sm := range allSched {
		if sm.Status == "pending" && sm.ID != dueSM.ID {
			renewedID = sm.ID
			break
		}
	}
	if renewedID == "" {
		t.Fatalf("expected renewed pending scheduled message after repeating poll occurrence #1, got %+v", allSched)
	}
	if _, err := st.UpdateScheduledMessageTime(ctx, "u_r6_alice", renewedID, time.Now().UTC().Add(-1*time.Minute)); err != nil {
		t.Fatalf("UpdateScheduledMessageTime(renewed): %v", err)
	}
	if n := srv.DispatchDueScheduled(ctx); n != 1 {
		t.Fatalf("expected DispatchDueScheduled occurrence #2 to dispatch 1 message, got %d", n)
	}
	msgs2, err := st.ListChannelMessages(ctx, grp.GroupID, models.ChannelTypeGroup, 20)
	if err != nil || len(msgs2) != 2 {
		t.Fatalf("expected 2 delivered audit messages after occurrence #2, got len=%d err=%v", len(msgs2), err)
	}
	var occ2Audit *models.AuditMessage
	for i := range msgs2 {
		if msgs2[i].MessageID != msgs1[0].MessageID {
			occ2Audit = &msgs2[i]
			break
		}
	}
	if occ2Audit == nil {
		t.Fatalf("could not locate occurrence #2 audit message")
	}
	var occ2Payload map[string]any
	_ = json.Unmarshal([]byte(occ2Audit.PayloadJSON), &occ2Payload)
	occ2PollID, _ := occ2Payload["poll_id"].(string)
	if occ2PollID == "" || occ2PollID == occ1PollID || occ2PollID == tplPoll.PollID {
		t.Fatalf("expected distinct occ2 poll_id (got %q, occ1=%q, tpl=%q)", occ2PollID, occ1PollID, tplPoll.PollID)
	}
	occ2Poll, err := st.GetPoll(ctx, occ2PollID)
	if err != nil || occ2Poll == nil {
		t.Fatalf("GetPoll(occ2): %v", err)
	}
	if occ2Poll.MessageID != occ2Audit.MessageID || occ2Poll.IsClosed || occ2Poll.TotalVoters != 0 {
		t.Fatalf("expected fresh open occ2 poll with 0 votes bound to occ2 MessageID, got %+v", occ2Poll)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/polls/"+occ2PollID, bobTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("occ2 GET expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+occ2PollID+"/vote", bobTok, map[string]any{"option_indices": []int{1}}); rec.Code != http.StatusOK {
		t.Fatalf("occ2 vote expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	// Verify occurrence #1's closed state & Bob's vote on option 0 remain completely intact!
	occ1After, _ := st.GetPoll(ctx, occ1PollID)
	if !occ1After.IsClosed || occ1After.TotalVoters != 1 || occ1After.Options[0].VoteCount != 1 {
		t.Fatalf("occurrence #1 state mutated by occurrence #2: %+v", occ1After)
	}

	// Security negative check: unauthorized user scheduling another user's private group poll_id MUST fail closed!
	privGrp := &models.Group{
		GroupID: "g_r29_r6_priv_only", Name: "Alice Private Only", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
	}
	if err := st.CreateGroup(ctx, privGrp); err != nil {
		t.Fatalf("CreateGroup(priv): %v", err)
	}
	privPoll := &models.Poll{
		PollID:      "poll_r29_r6_priv_secret",
		MessageID:   "m_r29_r6_priv_msg",
		ChannelID:   privGrp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		CreatorUID:  "u_r6_alice",
		Question:    "Secret private poll?",
		Options:     []models.PollOption{{Index: 0, Text: "Secret A"}, {Index: 1, Text: "Secret B"}},
	}
	_ = st.CreatePoll(ctx, privPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: privPoll.MessageID, ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: "u_r6_alice", MsgType: models.MsgTypePoll, PayloadJSON: `{"type":11}`,
	})
	bobSpoofRaw, _ := json.Marshal(map[string]any{
		"type":    models.MsgTypePoll,
		"poll_id": privPoll.PollID,
	})
	bobSpoofSM := &models.ScheduledMessage{
		ID:          "sch_r29_r6_spoof",
		OwnerUID:    "u_r6_bob",
		ChannelID:   "u_r6_bob",
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(bobSpoofRaw),
		SendAt:      time.Now().UTC().Add(-1 * time.Minute),
		Status:      "pending",
	}
	_ = st.CreateScheduledMessage(ctx, bobSpoofSM)
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("SECURITY REGRESSION: Bob cloned unauthorized private poll via scheduled delivery (dispatched=%d)", n)
	}
}

func TestRound29_R7_PollNilMapAuthZProtectContentInlineAndEmbedLinks(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	grp := &models.Group{
		GroupID: "g_r29_r7_open", Name: "R7 Open Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup(open): %v", err)
	}

	// ==================== 1. P0-1: POST /api/v1/polls with option_meta_json:"null" / null entry / bad media_json -> 400 ====================
	for _, badMeta := range []string{
		`null`,
		`{"0":null}`,
		`{"0":{"media_json":"{\"url\":\"javascript:alert(1)\"}"}}`,
		`{"0":{"media_json":"null"}}`,
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
			"channel_id":       grp.GroupID,
			"channel_type":     models.ChannelTypeGroup,
			"question":         "Null meta attack?",
			"options":          []string{"Yes", "No"},
			"open_answers":     true,
			"option_meta_json": badMeta,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-1 REGRESSION: expected 400 for option_meta_json=%s, got %d %s", badMeta, rec.Code, rec.Body.String())
		}
	}

	// ==================== 2. P1-1: Banned/Removed Creator Bob MUST NOT clone own poll into Saved Messages ====================
	banGrp := &models.Group{
		GroupID: "g_r29_r7_ban", Name: "R7 Ban Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, banGrp); err != nil {
		t.Fatalf("CreateGroup(ban): %v", err)
	}
	bobPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id":   banGrp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"question":     "Bob Open Poll",
		"options":      []string{"Init A", "Init B"},
		"open_answers": true,
	})
	if bobPollRec.Code != http.StatusCreated {
		t.Fatalf("Bob create poll: %d %s", bobPollRec.Code, bobPollRec.Body.String())
	}
	var bobPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(bobPollRec.Body.Bytes(), &bobPollResp)
	if bobPollResp.Poll.PollID == "" {
		t.Fatalf("missing Bob poll_id: %s", bobPollRec.Body.String())
	}
	// Ban and remove Bob from banGrp, then Alice adds a confidential option.
	if err := st.AddGroupBan(ctx, banGrp.GroupID, "u_r6_bob"); err != nil {
		t.Fatalf("AddGroupBan: %v", err)
	}
	_ = st.RemoveGroupMember(ctx, banGrp.GroupID, "u_r6_bob")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+bobPollResp.Poll.PollID+"/answers", aliceTok, map[string]any{
		"text": "Confidential Post-Ban Option",
	}); rec.Code != http.StatusOK {
		t.Fatalf("Alice add post-ban option: %d %s", rec.Code, rec.Body.String())
	}
	schedBobBanRaw, _ := json.Marshal(map[string]any{
		"type":    models.MsgTypePoll,
		"poll_id": bobPollResp.Poll.PollID,
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_postban", OwnerUID: "u_r6_bob", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(schedBobBanRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P1-1 REGRESSION: banned creator Bob cloned poll into Saved Messages (dispatched=%d)", n)
	}

	// ==================== 3. P1-1: Cross-channel ProtectContent / GlobalProtectContent / DM NoForwards MUST block ====================
	protGrp := &models.Group{
		GroupID: "g_r29_r7_prot", Name: "R7 Protected Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"}, ProtectContent: true,
	}
	if err := st.CreateGroup(ctx, protGrp); err != nil {
		t.Fatalf("CreateGroup(prot): %v", err)
	}
	protPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   protGrp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"question":     "Protected Group Poll",
		"options":      []string{"Yes", "No"},
	})
	if protPollRec.Code != http.StatusCreated {
		t.Fatalf("Alice create prot poll: %d %s", protPollRec.Code, protPollRec.Body.String())
	}
	var protPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(protPollRec.Body.Bytes(), &protPollResp)
	protCloneRaw, _ := json.Marshal(map[string]any{"type": models.MsgTypePoll, "poll_id": protPollResp.Poll.PollID})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_prot_grp", OwnerUID: "u_r6_bob", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(protCloneRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P1-1 REGRESSION: Bob cross-channel cloned ProtectContent=true group poll (dispatched=%d)", n)
	}

	// GlobalProtectContent=true MUST block cross-channel clone even from an open group!
	openPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"question":     "Open Group Poll",
		"options":      []string{"Yes", "No"},
	})
	if openPollRec.Code != http.StatusCreated {
		t.Fatalf("Alice create open poll: %d %s", openPollRec.Code, openPollRec.Body.String())
	}
	var openPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(openPollRec.Body.Bytes(), &openPollResp)
	origSettings, _ := st.GetSettings(ctx)
	gpcSettings := origSettings
	gpcSettings.Features.GlobalProtectContent = true
	_ = st.UpdateSettings(ctx, gpcSettings)
	openCloneRaw, _ := json.Marshal(map[string]any{"type": models.MsgTypePoll, "poll_id": openPollResp.Poll.PollID})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_gpc", OwnerUID: "u_r6_bob", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(openCloneRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P1-1 REGRESSION: GlobalProtectContent=true failed to block cross-channel poll clone (dispatched=%d)", n)
	}
	_ = st.UpdateSettings(ctx, origSettings)

	// 1v1 DM NoForwards MUST block cross-channel clone into Saved Messages!
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "Bob")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "Alice")
	dmPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": models.ChannelTypePerson,
		"question":     "DM Protected Poll",
		"options":      []string{"Yes", "No"},
	})
	if dmPollRec.Code != http.StatusCreated {
		t.Fatalf("Alice create DM poll: %d %s", dmPollRec.Code, dmPollRec.Body.String())
	}
	var dmPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(dmPollRec.Body.Bytes(), &dmPollResp)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID: "u_r6_alice", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson, ProtectContent: true,
	})
	dmCloneRaw, _ := json.Marshal(map[string]any{"type": models.MsgTypePoll, "poll_id": dmPollResp.Poll.PollID})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_dm_nf", OwnerUID: "u_r6_bob", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(dmCloneRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P1-1 REGRESSION: 1v1 DM NoForwards failed to block cross-channel poll clone (dispatched=%d)", n)
	}

	// ==================== 4. P1-2: Inline Scheduled Poll Validation, XSS, MediaJSON, AddedBy Strip & allow_poll_extensions ====================
	badInlineCases := []struct {
		name string
		poll map[string]any
	}{
		{"javascript_link_url", map[string]any{
			"question": "XSS?",
			"options":  []map[string]any{{"text": "A", "link_url": "javascript:alert(1)"}, {"text": "B"}},
		}},
		{"data_link_url", map[string]any{
			"question": "DataXSS?",
			"options":  []map[string]any{{"text": "A", "link_url": "data:text/html,<script>alert(1)</script>"}, {"text": "B"}},
		}},
		{"invalid_media_json", map[string]any{
			"question": "BadMedia?",
			"options":  []map[string]any{{"text": "A", "media_json": "null"}, {"text": "B"}},
		}},
		{"unsafe_nested_media_json", map[string]any{
			"question": "UnsafeNestedMedia?",
			"options":  []map[string]any{{"text": "A", "media_json": `{"nested":{"url":"vbscript:msgbox(1)"}}`}, {"text": "B"}},
		}},
		{"null_option_meta_json", map[string]any{
			"question":         "NullMeta?",
			"option_meta_json": "null",
			"options":          []map[string]any{{"text": "A"}, {"text": "B"}},
		}},
		{"quiz_out_of_bounds_correct_option", map[string]any{
			"question":       "BadQuiz?",
			"is_quiz":        true,
			"correct_option": 5,
			"options":        []map[string]any{{"text": "A"}, {"text": "B"}},
		}},
	}
	for i, tc := range badInlineCases {
		raw, _ := json.Marshal(map[string]any{"type": models.MsgTypePoll, "poll": tc.poll})
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: fmt.Sprintf("sch_r7_bad_inline_%d", i), OwnerUID: "u_r6_bob", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
			PayloadJSON: string(raw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("P1-2 REGRESSION (%s): invalid inline scheduled poll dispatched (n=%d)", tc.name, n)
		}
	}

	// allow_poll_extensions=false MUST block inline option link_url, media_json, AND >10 options!
	noExtSettings := origSettings
	noExtSettings.Features.AllowPollExtensions = false
	_ = st.UpdateSettings(ctx, noExtSettings)
	elevenOpts := make([]map[string]any, 11)
	for i := range elevenOpts {
		elevenOpts[i] = map[string]any{"text": fmt.Sprintf("Opt %d", i+1)}
	}
	for i, pollObj := range []map[string]any{
		{"question": "ExtLink?", "options": []map[string]any{{"text": "A", "link_url": "https://example.com"}, {"text": "B"}}},
		{"question": "ExtMedia?", "options": []map[string]any{{"text": "A", "media_json": `{"kind":"photo"}`}, {"text": "B"}}},
		{"question": "Ext11Opts?", "options": elevenOpts},
	} {
		raw, _ := json.Marshal(map[string]any{"type": models.MsgTypePoll, "poll": pollObj})
		_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: fmt.Sprintf("sch_r7_noext_%d", i), OwnerUID: "u_r6_bob", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
			PayloadJSON: string(raw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
		})
		if n := srv.DispatchDueScheduled(ctx); n != 0 {
			t.Fatalf("P1-2 REGRESSION: allow_poll_extensions=false bypassed on case #%d (n=%d)", i, n)
		}
	}
	_ = st.UpdateSettings(ctx, origSettings)

	// Valid inline poll with spoofed added_by MUST strip added_by/added_at while keeping valid https link_url!
	spoofAddedAt := time.Now().UTC().Add(-2 * time.Hour)
	validInlineRaw, _ := json.Marshal(map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question":         "Strip AddedBy Check",
			"option_meta_json": `{"0":{"added_by":"u_admin","link_url":"https://example.com/valid"}}`,
			"options": []map[string]any{
				{"text": "Option 1", "added_by": "u_admin", "added_at": spoofAddedAt, "link_url": "https://example.com/valid"},
				{"text": "Option 2"},
			},
		},
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_strip_addedby", OwnerUID: "u_r6_bob", ChannelID: "u_r6_bob", ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(validInlineRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 1 {
		t.Fatalf("expected valid inline scheduled poll to dispatch 1, got %d", n)
	}
	savedMsgs, _ := st.ListChannelMessages(ctx, canonicalPersonChannel("u_r6_bob", "u_r6_bob"), models.ChannelTypePerson, 10)
	if len(savedMsgs) != 1 {
		t.Fatalf("expected 1 delivered Saved Messages poll, got %d", len(savedMsgs))
	}
	var savedPayload map[string]any
	_ = json.Unmarshal([]byte(savedMsgs[0].PayloadJSON), &savedPayload)
	deliveredInlinePoll, err := st.GetPoll(ctx, firstStringField(savedPayload, "poll_id"))
	if err != nil || deliveredInlinePoll == nil {
		t.Fatalf("GetPoll(delivered inline): %v", err)
	}
	if deliveredInlinePoll.Options[0].AddedBy != "" || deliveredInlinePoll.Options[0].AddedAt != nil {
		t.Fatalf("P1-2 REGRESSION: spoofed added_by/added_at NOT stripped: %+v", deliveredInlinePoll.Options[0])
	}
	if deliveredInlinePoll.Options[0].LinkURL != "https://example.com/valid" || !strings.Contains(deliveredInlinePoll.OptionMetaJSON, "https://example.com/valid") {
		t.Fatalf("expected valid https link_url preserved in option & OptionMetaJSON: %+v", deliveredInlinePoll)
	}

	// ==================== 5. P1-2: Group embed_links (NoLinks) MUST block BOTH inline & DB poll_id links BEFORE CreatePoll ====================
	noLinksGrp := &models.Group{
		GroupID: "g_r29_r7_nolinks", Name: "R7 NoLinks Group", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	if err := st.CreateGroup(ctx, noLinksGrp); err != nil {
		t.Fatalf("CreateGroup(nolinks): %v", err)
	}
	// Create a DB poll with a link in option_meta_json in open group, then schedule into noLinksGrp.
	linkDBPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       grp.GroupID,
		"channel_type":     models.ChannelTypeGroup,
		"question":         "Plain title",
		"description":      "No link here",
		"option_meta_json": `{"0":{"link_url":"https://blocked.example/db"}}`,
		"options":          []string{"One", "Two"},
	})
	if linkDBPollRec.Code != http.StatusCreated {
		t.Fatalf("create linkDBPoll: %d %s", linkDBPollRec.Code, linkDBPollRec.Body.String())
	}
	var linkDBPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(linkDBPollRec.Body.Bytes(), &linkDBPollResp)

	// (a) Inline poll with link_url -> blocked!
	nlInlineRaw, _ := json.Marshal(map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "NoLinks Inline",
			"options":  []map[string]any{{"text": "Click", "link_url": "https://blocked.example/inline"}, {"text": "Plain"}},
		},
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_nl_inline", OwnerUID: "u_r6_bob", ChannelID: noLinksGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: string(nlInlineRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	// (b) DB poll_id with OptionMetaJSON link -> blocked!
	nlDBRaw, _ := json.Marshal(map[string]any{
		"type":    models.MsgTypePoll,
		"poll_id": linkDBPollResp.Poll.PollID,
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r7_nl_db", OwnerUID: "u_r6_bob", ChannelID: noLinksGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: string(nlDBRaw), SendAt: time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P1-2 REGRESSION: group embed_links restriction bypassed by scheduled poll (dispatched=%d)", n)
	}
	if nlMsgs, _ := st.ListChannelMessages(ctx, noLinksGrp.GroupID, models.ChannelTypeGroup, 10); len(nlMsgs) != 0 {
		t.Fatalf("expected 0 messages in NoLinks group, got %d", len(nlMsgs))
	}
}

type failInjectStoreR8 struct {
	*store.MemoryStore
	failSettings bool
	failGroup    bool
}

func (f *failInjectStoreR8) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	if f.failSettings {
		return models.SystemSettings{}, errors.New("injected db error: settings")
	}
	return f.MemoryStore.GetSettings(ctx)
}

func (f *failInjectStoreR8) GetGroup(ctx context.Context, groupID string) (*models.Group, error) {
	if f.failGroup {
		return nil, errors.New("injected db error: group")
	}
	return f.MemoryStore.GetGroup(ctx, groupID)
}

func TestRound29_R8_RESTPollHijackValidationParityAndFailClosed(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Seed secret Alice group and attacker Bob group.
	secretGrp := &models.Group{
		GroupID: "g_r29_r8_secret", Name: "R8 Secret", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice"},
		ProtectContent: true,
	}
	if err := st.CreateGroup(ctx, secretGrp); err != nil {
		t.Fatalf("CreateGroup(secret): %v", err)
	}
	bobGrp := &models.Group{
		GroupID: "g_r29_r8_bob_own", Name: "R8 Bob Own", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_bob", MemberUIDs: []string{"u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, bobGrp); err != nil {
		t.Fatalf("CreateGroup(bob): %v", err)
	}
	sharedGrp := &models.Group{
		GroupID: "g_r29_r8_shared", Name: "R8 Shared", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, sharedGrp); err != nil {
		t.Fatalf("CreateGroup(shared): %v", err)
	}

	// Victim Alice creates a real poll inside secretGrp.
	victimRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":   secretGrp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"question":     "Secret Board Vote",
		"options":      []string{"Approve", "Reject"},
	})
	if victimRec.Code != http.StatusCreated {
		t.Fatalf("create victim poll: %d %s", victimRec.Code, victimRec.Body.String())
	}
	var victimResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(victimRec.Body.Bytes(), &victimResp)

	// ==================== 1. P0-1: REST handleSendMessage immediate MsgTypePoll hijack blocked ====================
	// (a) Immediate MsgTypePoll targeting Bob's own group with foreign poll_id -> 400!
	for _, target := range []struct {
		name   string
		chID   string
		chType uint8
		extra  map[string]any
	}{
		{"bob_group_immediate", bobGrp.GroupID, models.ChannelTypeGroup, nil},
		{"bob_saved_immediate", "u_r6_bob", models.ChannelTypePerson, nil},
		{"bob_group_sched_when_online", bobGrp.GroupID, models.ChannelTypeGroup, map[string]any{"schedule_when_online": true}},
	} {
		payload := map[string]any{
			"type":    models.MsgTypePoll,
			"text":    "hijack",
			"poll_id": victimResp.Poll.PollID,
			"poll":    map[string]any{"poll_id": victimResp.Poll.PollID},
		}
		for k, v := range target.extra {
			payload[k] = v
		}
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id": target.chID, "channel_type": target.chType, "payload": payload,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-1 REGRESSION (%s): expected 400 rejecting raw MsgTypePoll on /messages/send, got %d %s", target.name, rec.Code, rec.Body.String())
		}
	}
	if bobMsgs, _ := st.ListChannelMessages(ctx, bobGrp.GroupID, models.ChannelTypeGroup, 10); len(bobMsgs) != 0 {
		t.Fatalf("P0-1 REGRESSION: forged MsgTypePoll persisted %d audit messages in bobGrp", len(bobMsgs))
	}

	// (b) Non-poll immediate MsgTypeText carrying spoofed poll/poll_id -> strips poll & poll_id cleanly!
	txtRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": bobGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type":    models.MsgTypeText,
			"text":    "hello",
			"poll_id": victimResp.Poll.PollID,
			"poll":    map[string]any{"poll_id": victimResp.Poll.PollID},
		},
	})
	if txtRec.Code != http.StatusOK {
		t.Fatalf("expected text message send 200, got %d %s", txtRec.Code, txtRec.Body.String())
	}
	if bobMsgs, _ := st.ListChannelMessages(ctx, bobGrp.GroupID, models.ChannelTypeGroup, 10); len(bobMsgs) != 1 ||
		strings.Contains(bobMsgs[0].PayloadJSON, victimResp.Poll.PollID) {
		t.Fatalf("P0-1 REGRESSION: spoofed poll_id survived on non-poll MsgTypeText: %+v", bobMsgs)
	}

	// (c) allow_create_poll=false MUST still return 403 (preserving round28_server_test.go:1812)!
	origSet, _ := st.GetSettings(ctx)
	noPollSet := origSet
	noPollSet.Features.AllowCreatePoll = false
	_ = st.UpdateSettings(ctx, noPollSet)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": bobGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{"type": models.MsgTypePoll, "text": "Vote?"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_create_poll=false, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UpdateSettings(ctx, origSet)

	// (d) Scheduled MsgTypePoll (schedule_date > now) via /messages/send persists ONLY to scheduled_messages (0 audit rows)
	// and DispatchDueScheduled blocks foreign poll_id while delivering a valid inline poll.
	futUnix := time.Now().Add(2 * time.Minute).Unix()
	schedRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": bobGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"payload": map[string]any{
			"type":          models.MsgTypePoll,
			"schedule_date": futUnix,
			"poll_id":       victimResp.Poll.PollID,
			"poll":          map[string]any{"poll_id": victimResp.Poll.PollID},
		},
	})
	if schedRec.Code != http.StatusOK {
		t.Fatalf("expected deferred scheduled send 200, got %d %s", schedRec.Code, schedRec.Body.String())
	}
	var schedResp struct {
		Deferred  bool                    `json:"deferred"`
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(schedRec.Body.Bytes(), &schedResp)
	if !schedResp.Deferred || schedResp.Scheduled.ID == "" {
		t.Fatalf("expected deferred=true with scheduled ID, got %s", schedRec.Body.String())
	}
	if bobMsgs, _ := st.ListChannelMessages(ctx, bobGrp.GroupID, models.ChannelTypeGroup, 10); len(bobMsgs) != 1 {
		t.Fatalf("deferred scheduled poll must NOT persist to audit_messages before dispatch, got %d", len(bobMsgs))
	}
	// Advance send_at to past and verify DispatchDueScheduled blocks the foreign poll_id!
	_, _ = st.UpdateScheduledMessageTime(ctx, "u_r6_bob", schedResp.Scheduled.ID, time.Now().UTC().Add(-time.Minute))
	if n := srv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("expected foreign scheduled poll_id to dispatch 0, got %d", n)
	}

	// ==================== 2. P1-1: validatePollOptionMetaJSON, PollContainsLink & TextOrEntitiesContainURL ====================
	deepObj := map[string]any{"x": "ok"}
	for i := 0; i < 10; i++ {
		deepObj = map[string]any{"n": deepObj}
	}
	deepMetaRaw, _ := json.Marshal(map[string]any{"0": deepObj})
	badOptionMetas := []struct {
		name string
		raw  string
	}{
		{"media_url_javascript", `{"0":{"media_url":"javascript:alert(1)"}}`},
		{"thumb_url_data", `{"0":{"thumb_url":"data:text/html,<script>alert(1)</script>"}}`},
		{"nested_media_href_data", `{"0":{"media":{"href":"data:text/html,evil"}}}`},
		{"nested_array_url_vbscript", `{"0":{"items":[{"url":"vbscript:msgbox(1)"}]}}`},
		{"depth_gt_8", string(deepMetaRaw)},
		{"non_string_media_json", `{"0":{"media_json":123}}`},
		{"nested_media_json_unsafe", `{"0":{"media_json":"{\"media_url\":\"javascript:alert(1)\"}"}}`},
	}
	for _, tc := range badOptionMetas {
		if err := ValidatePollOptionMetaJSON(tc.raw); err == nil {
			t.Fatalf("P1-1 REGRESSION: ValidatePollOptionMetaJSON(%s) unexpectedly succeeded", tc.name)
		}
	}
	// Legitimate relative media URLs MUST pass validation AND NOT trigger PollContainsLink false positives!
	legitMeta := `{"0":{"media_url":"/api/v1/media/file_1","thumb_url":"/oss-media/thumb_1.jpg","media_json":"{\"file_id\":\"file_1\",\"url\":\"/api/v1/media/file_1\",\"caption\":\"Clean label\"}"}}`
	if err := ValidatePollOptionMetaJSON(legitMeta); err != nil {
		t.Fatalf("legitimate relative media option_meta_json rejected: %v", err)
	}
	legitPoll := &models.Poll{
		Question: "Pick a photo", Description: "Clean description",
		OptionMetaJSON: legitMeta,
		Options: []models.PollOption{
			{Index: 0, Text: "Photo A", MediaJSON: `{"file_id":"file_1","media_url":"/api/v1/media/file_1","thumb_url":"/oss-media/t1.jpg","caption":"Nice shot"}`},
			{Index: 1, Text: "Photo B"},
		},
	}
	if PollContainsLink(legitPoll) {
		t.Fatalf("P1-1 FALSE POSITIVE: PollContainsLink flagged legitimate relative /api/v1/media/ & /oss-media/ paths")
	}

	// PollContainsLink positive detections (must return true on every smuggling vector):
	linkPolls := []struct {
		name string
		poll *models.Poll
	}{
		{"opt_media_url_https", &models.Poll{Question: "Q", Options: []models.PollOption{{Text: "A", MediaJSON: `{"media_url":"https://evil.com/a.png"}`}, {Text: "B"}}}},
		{"opt_thumb_url_proto_rel", &models.Poll{Question: "Q", Options: []models.PollOption{{Text: "A", MediaJSON: `{"thumb_url":"//evil.com/t.png"}`}, {Text: "B"}}}},
		{"opt_caption_string_url", &models.Poll{Question: "Q", Options: []models.PollOption{{Text: "A", MediaJSON: `{"caption":"Visit https://evil.com"}`}, {Text: "B"}}}},
		{"opt_media_json_malformed", &models.Poll{Question: "Q", Options: []models.PollOption{{Text: "A", MediaJSON: `{invalid-json`}, {Text: "B"}}}},
		{"meta_media_url", &models.Poll{Question: "Q", OptionMetaJSON: `{"0":{"media_url":"https://evil.com/m.png"}}`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_thumb_url", &models.Poll{Question: "Q", OptionMetaJSON: `{"0":{"thumb_url":"evil.com/t.png"}}`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_caption_string_url", &models.Poll{Question: "Q", OptionMetaJSON: `{"0":{"caption":"https://evil.com"}}`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_nested_obj_url", &models.Poll{Question: "Q", OptionMetaJSON: `{"0":{"nested":{"items":[{"note":"check evil.com"}]}}}`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_depth_gt_8", &models.Poll{Question: "Q", OptionMetaJSON: string(deepMetaRaw), Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_mixed_case_entity", &models.Poll{Question: "Q", OptionMetaJSON: `{"0":{"entities":[{"URL":"https://evil.com","Type":"text_url"}]}}`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
		{"meta_non_object_json", &models.Poll{Question: "Q", OptionMetaJSON: `["safe"]`, Options: []models.PollOption{{Text: "A"}, {Text: "B"}}}},
	}
	for _, tc := range linkPolls {
		if !PollContainsLink(tc.poll) {
			t.Fatalf("P1-1 REGRESSION: PollContainsLink returned false for %s", tc.name)
		}
	}
	if !TextOrEntitiesContainURL("click", []any{map[string]any{"URL": "https://evil.com", "Type": "text_url"}}) {
		t.Fatalf("P1-1 REGRESSION: TextOrEntitiesContainURL missed mixed-case URL/Type entity")
	}
	if !TextOrEntitiesContainURL("click", []any{map[string]any{"HREF": "https://evil.com"}}) {
		t.Fatalf("P1-1 REGRESSION: TextOrEntitiesContainURL missed mixed-case HREF entity")
	}
	if !TextOrEntitiesContainURL("click", []any{map[string]any{"T": "url"}}) {
		t.Fatalf("P1-1 REGRESSION: TextOrEntitiesContainURL missed compact T=url entity")
	}

	// ==================== 3. P1-2: Direct handleCreatePoll parity ====================
	// (a) Strips added_by / added_at / date (case-insensitive) while preserving valid link_url.
	stripRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id":       sharedGrp.GroupID,
		"channel_type":     models.ChannelTypeGroup,
		"question":         "Direct Strip Attribution",
		"option_meta_json": `{"0":{"Added_By":"u_admin","ADDED_AT":"2026-01-01T00:00:00Z","DATE":1700000000,"link_url":"https://ok.example/1"},"1":{"added_by":"u_admin","date":1700000000}}`,
		"options":          []string{"One", "Two"},
	})
	if stripRec.Code != http.StatusCreated {
		t.Fatalf("handleCreatePoll strip attribution: %d %s", stripRec.Code, stripRec.Body.String())
	}
	var stripResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(stripRec.Body.Bytes(), &stripResp)
	storedStrip, _ := st.GetPoll(ctx, stripResp.Poll.PollID)
	if storedStrip == nil || storedStrip.Options[0].AddedBy != "" || storedStrip.Options[0].AddedAt != nil ||
		strings.Contains(strings.ToLower(storedStrip.OptionMetaJSON), "added_by") ||
		strings.Contains(strings.ToLower(storedStrip.OptionMetaJSON), "added_at") ||
		strings.Contains(strings.ToLower(storedStrip.OptionMetaJSON), `"date"`) {
		t.Fatalf("P1-2 REGRESSION: handleCreatePoll leaked spoofed attribution in OptionMetaJSON=%s opts=%+v", storedStrip.OptionMetaJSON, storedStrip.Options)
	}
	if !strings.Contains(storedStrip.OptionMetaJSON, "https://ok.example/1") {
		t.Fatalf("expected valid link_url preserved after stripping attribution, got %s", storedStrip.OptionMetaJSON)
	}

	// (b) Description > 4096 runes rejected 400; huge ClosePeriod capped <= 31536000!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Desc Limit", "description": strings.Repeat("a", MaxMessageTextRunes+1),
		"options": []string{"A", "B"},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("P1-2 REGRESSION: oversized Description expected 400, got %d %s", rec.Code, rec.Body.String())
	}
	hugeRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Huge ClosePeriod", "close_period": 999999999,
		"options": []string{"A", "B"},
	})
	if hugeRec.Code != http.StatusCreated {
		t.Fatalf("huge ClosePeriod create failed: %d %s", hugeRec.Code, hugeRec.Body.String())
	}
	var hugeResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(hugeRec.Body.Bytes(), &hugeResp)
	if hugeResp.Poll.ClosePeriod != maxPollClosePeriodSec || hugeResp.Poll.CloseDate == nil || hugeResp.Poll.CloseDate.Before(time.Now().Add(300*24*time.Hour)) {
		t.Fatalf("P1-2 REGRESSION: ClosePeriod not capped cleanly to %d: period=%d date=%v", maxPollClosePeriodSec, hugeResp.Poll.ClosePeriod, hugeResp.Poll.CloseDate)
	}

	// (c) >10 options under allow_poll_extensions=false rejected 403 on handleCreatePoll (while 10 succeeds & 13 -> 400).
	noExtSet := origSet
	noExtSet.Features.AllowPollExtensions = false
	_ = st.UpdateSettings(ctx, noExtSet)
	opts11 := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}
	opts10 := opts11[:10]
	opts13 := append(append([]string(nil), opts11...), "12", "13")
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "11 opts", "options": opts11,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION: 11 options with allow_poll_extensions=false expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "13 opts", "options": opts13,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 13 options -> 400 MESSAGE_TOO_LONG, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "10 opts", "option_meta_json": "{}", "options": opts10,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("expected 10 options + empty {} option_meta_json -> 201, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UpdateSettings(ctx, origSet)

	// (d) Direct handleCreatePoll enforces group embed_links (NoLinks) BEFORE CreatePoll!
	nlGrp := &models.Group{
		GroupID: "g_r29_r8_nolinks", Name: "R8 NoLinks", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	_ = st.CreateGroup(ctx, nlGrp)
	for _, body := range []map[string]any{
		{"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "Visit https://evil.com", "options": []string{"A", "B"}},
		{"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "Clean", "description": "Check evil.com", "options": []string{"A", "B"}},
		{"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup, "question": "Clean", "option_meta_json": `{"0":{"media_url":"https://evil.com/x.png"}}`, "options": []string{"A", "B"}},
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, body); rec.Code != http.StatusForbidden {
			t.Fatalf("P1-2 REGRESSION: direct handleCreatePoll bypassed group embed_links: got %d %s", rec.Code, rec.Body.String())
		}
	}
	if nlMsgs, _ := st.ListChannelMessages(ctx, nlGrp.GroupID, models.ChannelTypeGroup, 10); len(nlMsgs) != 0 {
		t.Fatalf("expected 0 messages persisted in NoLinks group after rejected polls, got %d", len(nlMsgs))
	}
	// Seed Bob's legitimate uploaded media files (required by SRV-R31-02 poll option media ACL guard).
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "file_ok", UploaderUID: "u_r6_bob", Kind: "image", FileName: "file_ok.jpg", MimeType: "image/jpeg", SizeBytes: 64})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_1", UploaderUID: "u_r6_bob", Kind: "image", FileName: "f_1.jpg", MimeType: "image/jpeg", SizeBytes: 64})
	// Clean poll with relative /api/v1/media/ path succeeds in NoLinks group!
	cleanNLRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Clean Poll", "open_answers": true,
		"option_meta_json": `{"0":{"media_url":"/api/v1/media/file_ok"}}`,
		"options":          []string{"Yes", "No"},
	})
	if cleanNLRec.Code != http.StatusCreated {
		t.Fatalf("clean poll with relative media_url in NoLinks group failed: %d %s", cleanNLRec.Code, cleanNLRec.Body.String())
	}
	var cleanNLResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(cleanNLRec.Body.Bytes(), &cleanNLResp)

	// ==================== 4. P1-2: REST handleAddPollAnswer group mute / SendMessages / SendPolls / EmbedLinks ====================
	// (a) NoLinks group blocks Bob adding options with URL in text, link_url, mixed-case entities, or media_json!
	for _, body := range []map[string]any{
		{"text": "See https://evil.com"},
		{"text": "Bare evil.com"},
		{"text": "Plain", "link_url": "https://evil.com/opt"},
		{"text": "Plain", "entities": []map[string]any{{"Type": "text_url", "URL": "https://evil.com/e"}}},
		{"text": "Plain", "media_json": `{"caption":"visit https://evil.com"}`},
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanNLResp.Poll.PollID+"/answers", bobTok, body); rec.Code != http.StatusForbidden {
			t.Fatalf("P1-2 REGRESSION (REST AddPollAnswer EmbedLinks): expected 403 for %+v, got %d %s", body, rec.Code, rec.Body.String())
		}
	}
	// Plain option + relative media_json succeeds for Bob in NoLinks group!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanNLResp.Poll.PollID+"/answers", bobTok, map[string]any{
		"text": "Safe Option", "media_json": `{"file_id":"f_1","media_url":"/api/v1/media/f_1"}`,
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected clean AddPollAnswer in NoLinks group to succeed, got %d %s", rec.Code, rec.Body.String())
	}
	// Group owner Alice CAN still add a link option in NoLinks group!
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanNLResp.Poll.PollID+"/answers", aliceTok, map[string]any{
		"text": "Admin Link", "link_url": "https://allowed-admin.example",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected group owner AddPollAnswer with link to succeed, got %d %s", rec.Code, rec.Body.String())
	}

	// (b) SendPolls, SendMessages, IsMutedAll, and individual group mute MUST block non-admin Bob!
	openPollRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": sharedGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Restrictions Poll", "open_answers": true, "options": []string{"A", "B"},
	})
	var openPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(openPollRec.Body.Bytes(), &openPollResp)

	// SendPolls restricted
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, sharedGrp.GroupID, false, `{"send_polls":true}`)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+openPollResp.Poll.PollID+"/answers", bobTok, map[string]any{"text": "Blocked SendPolls"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION (REST AddPollAnswer SendPolls): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// SendMessages restricted
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, sharedGrp.GroupID, false, `{"send_messages":true}`)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+openPollResp.Poll.PollID+"/answers", bobTok, map[string]any{"text": "Blocked SendMessages"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION (REST AddPollAnswer SendMessages): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// IsMutedAll
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, sharedGrp.GroupID, true, `{}`)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+openPollResp.Poll.PollID+"/answers", bobTok, map[string]any{"text": "Blocked MutedAll"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION (REST AddPollAnswer IsMutedAll): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	// Individual group mute
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, sharedGrp.GroupID, false, `{}`)
	mutedTrue := true
	mutedFalse := false
	_ = st.UpdateGroupMember(ctx, sharedGrp.GroupID, "u_r6_bob", nil, &mutedTrue)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+openPollResp.Poll.PollID+"/answers", bobTok, map[string]any{"text": "Blocked MemberMuted"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-2 REGRESSION (REST AddPollAnswer MemberMuted): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	_ = st.UpdateGroupMember(ctx, sharedGrp.GroupID, "u_r6_bob", nil, &mutedFalse)

	// ==================== 5. P2-1: Fail-Closed DB Error Checks ====================
	failSt := &failInjectStoreR8{MemoryStore: st, failSettings: true}
	failSrv := NewServer(srv.cfg, failSt, nil)
	if !failSrv.isGlobalProtectContentActive(ctx, &Claims{UID: "u_r6_bob", Role: "user"}) {
		t.Fatalf("P2-1 REGRESSION: isGlobalProtectContentActive must fail closed (true) on GetSettings error")
	}
	failSt.failSettings = false
	failSt.failGroup = true
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r8_failgrp", OwnerUID: "u_r6_bob", ChannelID: sharedGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: `{"type":1,"text":"must fail closed on GetGroup error"}`,
		SendAt:      time.Now().UTC().Add(-time.Minute), Status: "pending",
	})
	if n := failSrv.DispatchDueScheduled(ctx); n != 0 {
		t.Fatalf("P2-1 REGRESSION: DispatchDueScheduled must fail closed on target GetGroup error, dispatched=%d", n)
	}
}

func TestRound29_R9_MediaPathSmugglingAndNestedEntitiesValidation(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	nlGrp := &models.Group{
		GroupID: "g_r29_r9_nolinks", Name: "R9 NoLinks", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	if err := st.CreateGroup(ctx, nlGrp); err != nil {
		t.Fatalf("CreateGroup(nlGrp): %v", err)
	}
	openGrp := &models.Group{
		GroupID: "g_r29_r9_open", Name: "R9 Open", Kind: models.GroupKindGroup,
		OwnerUID: "u_r6_alice", MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	if err := st.CreateGroup(ctx, openGrp); err != nil {
		t.Fatalf("CreateGroup(openGrp): %v", err)
	}

	// ==================== 1. P1-1: Legitimate canonical internal relative media paths (ZERO false positives) ====================
	legitPaths := []string{
		"/api/v1/media/file_1",
		"/api/v1/media/file_1/m",
		"/api/v1/media/file_1?exp=1700000000&sig=abcdef0123",
		"/oss-media/thumb_1.jpg",
		"/oss-media/2026/12/fid_r16_rest_pic.jpg",
	}
	for _, p := range legitPaths {
		if !isInternalRelativeMediaPath(p) {
			t.Fatalf("R9 P1-1 FALSE POSITIVE: expected isInternalRelativeMediaPath(%q)=true", p)
		}
		if isExternalURLOrLinkValue(p) {
			t.Fatalf("R9 P1-1 FALSE POSITIVE: expected isExternalURLOrLinkValue(%q)=false", p)
		}
		metaBytes, _ := json.Marshal(map[string]any{"0": map[string]any{"media_url": p, "thumb_url": "/oss-media/thumb_1.jpg"}})
		if err := ValidatePollOptionMetaJSON(string(metaBytes)); err != nil {
			t.Fatalf("R9 P1-1 FALSE POSITIVE: ValidatePollOptionMetaJSON rejected %q: %v", p, err)
		}
		poll := &models.Poll{
			Question:       "Clean Poll",
			OptionMetaJSON: string(metaBytes),
			Options: []models.PollOption{
				{Index: 0, Text: "A", MediaJSON: fmt.Sprintf(`{"file_id":"f1","media_url":%q}`, p)},
				{Index: 1, Text: "B"},
			},
		}
		if PollContainsLink(poll) {
			t.Fatalf("R9 P1-1 FALSE POSITIVE: PollContainsLink flagged legitimate canonical media path %q", p)
		}
	}

	// Seed Bob's legitimate uploaded media files (required by SRV-R31-02 poll option media ACL guard).
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "file_1", UploaderUID: "u_r6_bob", Kind: "image", FileName: "file_1.jpg", MimeType: "image/jpeg", SizeBytes: 64, StorageKey: "file_1.jpg"})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{FileID: "thumb_1", UploaderUID: "u_r6_bob", Kind: "image", FileName: "thumb_1.jpg", MimeType: "image/jpeg", SizeBytes: 64, StorageKey: "thumb_1.jpg"})
	// Legitimate signed media URL and /oss-media/ thumb succeed in NoLinks group across handleCreatePoll and handleAddPollAnswer!
	cleanCreateRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
		"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "R9 Clean Signed Poll", "open_answers": true,
		"option_meta_json": `{"0":{"media_url":"/api/v1/media/file_1?exp=1700000000&sig=abcdef0123","thumb_url":"/oss-media/thumb_1.jpg"}}`,
		"options":          []string{"Yes", "No"},
	})
	if cleanCreateRec.Code != http.StatusCreated {
		t.Fatalf("expected clean signed/oss relative media poll in NoLinks group -> 201, got %d %s", cleanCreateRec.Code, cleanCreateRec.Body.String())
	}
	var cleanPollResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(cleanCreateRec.Body.Bytes(), &cleanPollResp)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanPollResp.Poll.PollID+"/answers", bobTok, map[string]any{
		"text":       "Safe Signed Opt",
		"media_json": `{"file_id":"file_1","media_url":"/api/v1/media/file_1/m?exp=1700000000&sig=abcdef0123","thumb_url":"/oss-media/thumb_1.jpg"}`,
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected clean signed AddPollAnswer in NoLinks group -> 200, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== 2. P1-1 + Logic P2-1: All isInternalRelativeMediaPath & generic-string smuggling vectors ====================
	smuggledPaths := []string{
		"/api/v1/media/../../redirect?next=evil.com",
		"/api/v1/media/?next=evil.com",
		"/api/v1/media/f1?next=https%3A%2F%2Fevil.com",
		"/api/v1/media/f1?next=https%3A%2F%2Fevil%2ecom",
		"/api/v1/media/f1#evil.com",
		"/api/v1/media/evil.com",
		"/api/v1/media/visit_evil.com",
		"/api/v1/media/f1\x0bevil.com",
		"/api/v1/media/f1\\..\\evil.com",
		"/api/v1/media/f1?exp=1700000000&sig=abc&next=evil.com",
		"/api/v1/media/f1?exp=notdigits&sig=abc",
		"/api/v1/media/f1?exp=1700000000&sig=evil.com",
		"/api/v1/media/f1?",
		"/oss-media/../../x?u=www.evil.com",
		"/oss-media/evil.com/click",
		"/oss-media/thumb_1.jpg?next=evil.com",
		"/oss-media/visit_evil.com",
		"tel:+12345",
		"tg://resolve?domain=x",
		"mailto:phish@evil.com",
		"fdb://open",
		"//1.2.3.4/x",
		"javascript:alert(1)",
		"data:text/html,<script>1</script>",
	}
	for _, bad := range smuggledPaths {
		if isInternalRelativeMediaPath(bad) {
			t.Fatalf("R9 P1-1 REGRESSION: isInternalRelativeMediaPath(%q) returned true", bad)
		}
		if !isExternalURLOrLinkValue(bad) {
			t.Fatalf("R9 P1-1 REGRESSION: isExternalURLOrLinkValue(%q) returned false", bad)
		}
		metaBytes, _ := json.Marshal(map[string]any{"0": map[string]any{"media_url": bad}})
		poll := &models.Poll{
			Question:       "Smuggle Poll",
			OptionMetaJSON: string(metaBytes),
			Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		}
		if !PollContainsLink(poll) {
			t.Fatalf("R9 P1-1 REGRESSION: PollContainsLink missed smuggled media_url %q", bad)
		}
		// Must be rejected in NoLinks group (400 if scheme/control-char invalid, 403 if NoLinks blocked) on BOTH handleCreatePoll & handleAddPollAnswer!
		createRec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
			"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "Smuggle Test", "option_meta_json": string(metaBytes), "options": []string{"A", "B"},
		})
		if createRec.Code != http.StatusForbidden && createRec.Code != http.StatusBadRequest {
			t.Fatalf("R9 P1-1 REGRESSION (handleCreatePoll NoLinks): expected 400/403 for %q, got %d %s", bad, createRec.Code, createRec.Body.String())
		}
		mediaBytes, _ := json.Marshal(map[string]any{"media_url": bad})
		addRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanPollResp.Poll.PollID+"/answers", bobTok, map[string]any{
			"text": "Smuggle Opt", "media_json": string(mediaBytes),
		})
		if addRec.Code != http.StatusForbidden && addRec.Code != http.StatusBadRequest {
			t.Fatalf("R9 P1-1 REGRESSION (handleAddPollAnswer NoLinks): expected 400/403 for %q, got %d %s", bad, addRec.Code, addRec.Body.String())
		}
	}

	// Generic string fields (caption/note) must NEVER bypass via isInternalRelativeMediaPath!
	for _, genericSmuggle := range []string{
		`{"caption":"/api/v1/media/visit_www.evil.com"}`,
		`{"caption":"/api/v1/media/f1\u000bevil.com"}`,
		`{"note":"/oss-media/evil.com"}`,
	} {
		poll := &models.Poll{
			Question: "Generic Smuggle",
			Options:  []models.PollOption{{Index: 0, Text: "A", MediaJSON: genericSmuggle}, {Index: 1, Text: "B"}},
		}
		if !PollContainsLink(poll) {
			t.Fatalf("R9 P1-1 REGRESSION: generic string smuggling %s bypassed PollContainsLink", genericSmuggle)
		}
		addRec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanPollResp.Poll.PollID+"/answers", bobTok, map[string]any{
			"text": "Caption Smuggle", "media_json": genericSmuggle,
		})
		if addRec.Code != http.StatusForbidden {
			t.Fatalf("R9 P1-1 REGRESSION (AddPollAnswer generic string NoLinks): expected 403 for %s, got %d %s", genericSmuggle, addRec.Code, addRec.Body.String())
		}
	}

	// ==================== 3. P1-2: "entities" recursion / non-map / depth>8, sibling URL keys, and dangerous-scheme string guard ====================
	badMetaPayloads := []struct {
		name string
		raw  string
	}{
		{"entities_media_url_js", `{"0":{"entities":[{"type":"bold","media_url":"javascript:alert(1)"}]}}`},
		{"entities_thumb_url_data", `{"0":{"entities":[{"type":"bold","thumb_url":"data:text/html,<script>alert(1)</script>"}]}}`},
		{"entities_link_url_vbscript", `{"0":{"entities":[{"type":"bold","link_url":"vbscript:msgbox(1)"}]}}`},
		{"entities_nested_media_json_js", `{"0":{"entities":[{"type":"bold","media_json":"{\"url\":\"javascript:alert(1)\"}"}]}}`},
		{"entities_nested_obj_href_js", `{"0":{"entities":[{"nested":{"href":"javascript:alert(1)"}}]}}`},
		{"entities_non_map_nested_slice", `{"0":{"entities":[[{"url":"javascript:alert(1)"}]]}}`},
		{"entities_non_map_scalar", `{"0":{"entities":["javascript:alert(1)"]}}`},
		{"entities_depth_gt_8", `{"0":{"entities":[{"d1":{"d2":{"d3":{"d4":{"d5":{"d6":{"d7":{"d8":{"d9":{"url":"https://ok.example"}}}}}}}}}}]}}`},
		{"poster_url_js", `{"0":{"poster_url":"javascript:alert(1)"}}`},
		{"preview_url_data", `{"0":{"preview_url":"data:text/html,<script>"}}`},
		{"display_url_file", `{"0":{"display_url":"file:///etc/passwd"}}`},
		{"avatar_url_js", `{"0":{"avatar_url":"javascript:alert(1)"}}`},
		{"avatar_video_url_vb", `{"0":{"avatar_video_url":"vbscript:msgbox(1)"}}`},
		{"image_url_js", `{"0":{"image_url":"javascript:alert(1)"}}`},
		{"thumbnail_url_data", `{"0":{"thumbnail_url":"data:text/html,1"}}`},
		{"file_url_file", `{"0":{"file_url":"file:///etc/shadow"}}`},
		{"video_url_js", `{"0":{"video_url":"javascript:alert(1)"}}`},
		{"download_url_js", `{"0":{"download_url":"javascript:alert(1)"}}`},
		{"external_url_js", `{"0":{"external_url":"javascript:alert(1)"}}`},
		{"camel_mediaUrl_js", `{"0":{"mediaUrl":"javascript:alert(1)"}}`},
		{"camel_thumbUrl_data", `{"0":{"thumbUrl":"data:text/html,x"}}`},
		{"camel_imageUrl_js", `{"0":{"imageUrl":"javascript:alert(1)"}}`},
		{"src_js", `{"0":{"src":"javascript:alert(1)"}}`},
		{"uri_data", `{"0":{"uri":"data:text/html,x"}}`},
		{"link_js", `{"0":{"link":"javascript:alert(1)"}}`},
		{"redirect_js", `{"0":{"redirect":"javascript:alert(1)"}}`},
		{"website_js", `{"0":{"website":"javascript:alert(1)"}}`},
		{"arbitrary_key_js_obfuscated", `{"0":{"custom_label":"  JaVa\tScRiPt : alert(1)"}}`},
		{"arbitrary_key_data", `{"0":{"custom_blob":"data:text/html,<script>1</script>"}}`},
		{"arbitrary_key_file", `{"0":{"custom_path":"file:///etc/passwd"}}`},
	}
	for _, tc := range badMetaPayloads {
		if err := ValidatePollOptionMetaJSON(tc.raw); err == nil {
			t.Fatalf("R9 P1-2 REGRESSION: ValidatePollOptionMetaJSON accepted %s (%s)", tc.name, tc.raw)
		}
		if err := ValidatePollOptionMediaJSON(tc.raw); err == nil {
			t.Fatalf("R9 P1-2 REGRESSION: ValidatePollOptionMediaJSON accepted %s (%s)", tc.name, tc.raw)
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": openGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "Bad Meta " + tc.name, "option_meta_json": tc.raw, "options": []string{"A", "B"},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("R9 P1-2 REGRESSION (handleCreatePoll %s): expected 400, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Sibling URL keys with external schemes (//1.2.3.4, mailto:, fdb:) MUST be caught by PollContainsLink & NoLinks!
	for _, siblingLink := range []string{
		`{"0":{"poster_url":"//1.2.3.4/x"}}`,
		`{"0":{"preview_url":"mailto:phish@evil.com"}}`,
		`{"0":{"display_url":"fdb://open"}}`,
		`{"0":{"imageUrl":"//1.2.3.4/img.png"}}`,
		`{"0":{"src":"mailto:a@b.c"}}`,
		`{"0":{"uri":"fdb://join"}}`,
		`{"0":{"link":"/api/v1/media/file_1"}}`,
		`{"0":{"redirect":"/api/v1/media/file_1"}}`,
		`{"0":{"website":"/api/v1/media/file_1"}}`,
	} {
		poll := &models.Poll{
			Question:       "Sibling Link",
			OptionMetaJSON: siblingLink,
			Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
		}
		if !PollContainsLink(poll) {
			t.Fatalf("R9 P1-2 REGRESSION: PollContainsLink missed sibling URL key %s", siblingLink)
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", bobTok, map[string]any{
			"channel_id": nlGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "Sibling NoLinks", "option_meta_json": siblingLink, "options": []string{"A", "B"},
		}); rec.Code != http.StatusForbidden {
			t.Fatalf("R9 P1-2 REGRESSION (NoLinks sibling %s): expected 403, got %d %s", siblingLink, rec.Code, rec.Body.String())
		}
	}

	// handleAddPollAnswer req.Entities MUST also validate nested media_url / media_json / non-map / depth>8 AND enforce NoLinks!
	for _, badEntBody := range []map[string]any{
		{"text": "Opt", "entities": []any{map[string]any{"type": "bold", "media_url": "javascript:alert(1)"}}},
		{"text": "Opt", "entities": []any{map[string]any{"type": "bold", "media_json": `{"url":"javascript:alert(1)"}`}}},
		{"text": "Opt", "entities": []any{[]any{map[string]any{"url": "javascript:alert(1)"}}}},
		{"text": "Opt", "entities": []any{map[string]any{"d1": map[string]any{"d2": map[string]any{"d3": map[string]any{"d4": map[string]any{"d5": map[string]any{"d6": map[string]any{"d7": map[string]any{"d8": map[string]any{"d9": map[string]any{"url": "https://ok.example"}}}}}}}}}}}},
	} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanPollResp.Poll.PollID+"/answers", aliceTok, badEntBody); rec.Code != http.StatusBadRequest {
			t.Fatalf("R9 P1-2 REGRESSION (AddPollAnswer bad entities): expected 400 for %+v, got %d %s", badEntBody, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/polls/"+cleanPollResp.Poll.PollID+"/answers", bobTok, map[string]any{
		"text":     "Opt With Entity MediaURL",
		"entities": []any{map[string]any{"type": "bold", "media_url": "https://evil.com/x.png"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("R9 P1-2 REGRESSION (AddPollAnswer entity media_url NoLinks): expected 403, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== 4. Sec P2-1: handleCreatePoll & inline scheduled CloseDate upper/lower bounds ====================
	for _, badCloseDate := range []int64{-1, maxPollCloseDateUnix + 1, int64(1) << 50} {
		if rec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
			"channel_id": openGrp.GroupID, "channel_type": models.ChannelTypeGroup,
			"question": "Extreme CloseDate", "close_date": badCloseDate, "options": []string{"A", "B"},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("R9 P2-1 REGRESSION (handleCreatePoll close_date=%d): expected 400, got %d %s", badCloseDate, rec.Code, rec.Body.String())
		}
	}
	validCloseRec := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": openGrp.GroupID, "channel_type": models.ChannelTypeGroup,
		"question": "Valid CloseDate", "close_date": time.Now().UTC().Add(time.Hour).Unix(), "options": []string{"A", "B"},
	})
	if validCloseRec.Code != http.StatusCreated {
		t.Fatalf("expected valid close_date -> 201, got %d %s", validCloseRec.Code, validCloseRec.Body.String())
	}
	var validCloseResp struct {
		Poll models.Poll `json:"poll"`
	}
	_ = json.Unmarshal(validCloseRec.Body.Bytes(), &validCloseResp)
	if validCloseResp.Poll.MessageID == "" {
		t.Fatalf("expected valid close_date poll to persist cleanly")
	}
	if audit, err := st.GetAuditMessage(ctx, validCloseResp.Poll.MessageID); err != nil || audit == nil || strings.TrimSpace(audit.PayloadJSON) == "" {
		t.Fatalf("expected valid JSON payload on saved audit message, err=%v", err)
	}
}

func TestRound29_W3T5_P1SEC01_P1SEC02_REST_SuggestBirthdayAndGroupCallMute(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Create a non-contact stranger and a group admin/manager.
	stranger := &models.User{
		UID:      "u_w3t5_stranger",
		Username: "w3t5_stranger",
		Nickname: "W3T5 Stranger",
		Role:     models.RoleMember,
		Status:   "active",
	}
	grpMgr := &models.User{
		UID:      "u_w3t5_rest_mgr",
		Username: "w3t5_rest_mgr",
		Nickname: "W3T5 REST Mgr",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, stranger); err != nil {
		t.Fatalf("CreateUser(stranger): %v", err)
	}
	if err := st.CreateUser(ctx, grpMgr); err != nil {
		t.Fatalf("CreateUser(grpMgr): %v", err)
	}
	if err := st.CreateSession(ctx, &models.UserSession{SessionID: "sess_w3t5_rest_mgr", UID: grpMgr.UID, Platform: "web", DeviceName: "MgrTest", LastActiveAt: time.Now()}); err != nil {
		t.Fatalf("CreateSession(grpMgr): %v", err)
	}
	mgrTok, err := srv.signJWTWithSession(grpMgr, "sess_w3t5_rest_mgr")
	if err != nil {
		t.Fatalf("signJWTWithSession(mgr): %v", err)
	}

	// ==================== P1-SEC-01: REST POST /api/v1/users/{uid}/suggest-birthday ====================
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowStrangerDM = false
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	if err := st.UpdateSettings(ctx, curSet); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// 1. Stranger DM disabled -> 403 & zero conversation history poisoning.
	strangerDMKey := auditChannelKey("u_r6_alice", stranger.UID, models.ChannelTypePerson)
	if rec := doReq(t, h, http.MethodPost, "/api/v1/users/"+stranger.UID+"/suggest-birthday", aliceTok, map[string]any{
		"day": 14, "month": 7, "year": 1996,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SEC-01 REGRESSION (REST stranger suggest-birthday): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if st.HasConversationHistory(ctx, "u_r6_alice", stranger.UID) {
		t.Fatalf("P1-SEC-01 REGRESSION (REST): rejected stranger suggest-birthday poisoned HasConversationHistory")
	}
	if msgs, err := st.ListChannelMessages(ctx, strangerDMKey, models.ChannelTypePerson, 20); err != nil || len(msgs) != 0 {
		t.Fatalf("P1-SEC-01 REGRESSION (REST): expected 0 audit rows for stranger, got len=%d err=%v", len(msgs), err)
	}

	// 2. Frozen or disabled target user MUST be rejected (400) with 0 audit rows.
	bobDMKey := auditChannelKey("u_r6_alice", "u_r6_bob", models.ChannelTypePerson)
	for _, badStatus := range []string{models.UserStatusFrozen, "disabled"} {
		if _, err := st.BatchSetUserStatus(ctx, []string{"u_r6_bob"}, badStatus, "w3t5_rest_status"); err != nil {
			t.Fatalf("BatchSetUserStatus(%s): %v", badStatus, err)
		}
		if rec := doReq(t, h, http.MethodPost, "/api/v1/users/u_r6_bob/suggest-birthday", aliceTok, map[string]any{
			"day": 14, "month": 7, "year": 1996,
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("P1-SEC-01 REGRESSION (REST target status=%s): expected 400, got %d %s", badStatus, rec.Code, rec.Body.String())
		}
		if msgs, err := st.ListChannelMessages(ctx, bobDMKey, models.ChannelTypePerson, 20); err != nil || len(msgs) != 0 {
			t.Fatalf("P1-SEC-01 REGRESSION (REST target status=%s): persisted %d audit rows (err=%v)", badStatus, len(msgs), err)
		}
	}
	if _, err := st.BatchSetUserStatus(ctx, []string{"u_r6_bob"}, "active", ""); err != nil {
		t.Fatalf("restore bob active: %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, "/api/v1/users/u_r6_bob/suggest-birthday", aliceTok, map[string]any{
		"day": 14, "month": 7, "year": 1996,
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected active contact REST suggest-birthday -> 200, got %d %s", rec.Code, rec.Body.String())
	}

	// ==================== P1-SEC-02: REST POST /api/v1/group-calls/{callID}/comments ====================
	grp := &models.Group{
		GroupID:    "g_r29_w3t5_rest_sec02",
		Name:       "W3T5 REST Call Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob", grpMgr.UID, "u_admin"},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, grp.GroupID, grpMgr.UID, "u_r6_alice", "admin", map[string]bool{"delete_messages": true}, "管理员"); err != nil {
		t.Fatalf("SetGroupAdmin: %v", err)
	}
	gc, err := st.CreateOrGetGroupCall(ctx, grp.GroupID, "u_r6_alice", "W3T5 REST Call", false)
	if err != nil || gc == nil {
		t.Fatalf("CreateOrGetGroupCall: %v", err)
	}
	for _, uid := range []string{"u_r6_alice", "u_r6_bob", grpMgr.UID, "u_admin"} {
		if _, jErr := st.JoinGroupCall(ctx, gc.CallID, uid, false, false); jErr != nil {
			t.Fatalf("JoinGroupCall(%s): %v", uid, jErr)
		}
	}

	commentPath := "/api/v1/group-calls/" + gc.CallID + "/comments"
	expectedSaved := 0

	// Baseline: normal unmuted member succeeds.
	if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "baseline ok"}); rec.Code != http.StatusCreated {
		t.Fatalf("baseline REST comment failed: %d %s", rec.Code, rec.Body.String())
	}
	expectedSaved++

	// 1. Global mute on bob -> 403 USER_MUTED.
	muteUntil := time.Now().UTC().Add(time.Hour)
	if _, err := st.BatchSetUserMute(ctx, []string{"u_r6_bob"}, &muteUntil, "w3t5_rest_global_mute"); err != nil {
		t.Fatalf("BatchSetUserMute: %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "blocked global mute"}); rec.Code != http.StatusForbidden {
		t.Fatalf("P1-SEC-02 REGRESSION (REST global mute): expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := st.BatchSetUserMute(ctx, []string{"u_r6_bob"}, nil, ""); err != nil {
		t.Fatalf("unmute bob: %v", err)
	}

	// 2. Group IsMutedAll=true -> blocks bob (403 CHAT_WRITE_FORBIDDEN), allows owner/group-admin/sysadmin (201).
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, true, `{}`); err != nil {
		t.Fatalf("UpdateGroupDefaultBannedRights(IsMutedAll): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "blocked muted-all"}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION (REST IsMutedAll): expected 403 CHAT_WRITE_FORBIDDEN, got %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		label string
		tok   string
	}{
		{"owner", aliceTok},
		{"group_admin", mgrTok},
		{"sysadmin", adminTok},
	} {
		if rec := doReq(t, h, http.MethodPost, commentPath, tc.tok, map[string]any{"text": tc.label + " ok muted-all"}); rec.Code != http.StatusCreated {
			t.Fatalf("expected %s allowed under IsMutedAll, got %d %s", tc.label, rec.Code, rec.Body.String())
		}
		expectedSaved++
	}
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, `{}`); err != nil {
		t.Fatalf("clear IsMutedAll: %v", err)
	}

	// 3. Per-member mi.IsMuted=true -> blocks bob (403 CHAT_WRITE_FORBIDDEN).
	mutedTrue := true
	mutedFalse := false
	if err := st.UpdateGroupMember(ctx, grp.GroupID, "u_r6_bob", nil, &mutedTrue); err != nil {
		t.Fatalf("UpdateGroupMember(muted=true): %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "blocked member mute"}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION (REST mi.IsMuted): expected 403 CHAT_WRITE_FORBIDDEN, got %d %s", rec.Code, rec.Body.String())
	}
	if err := st.UpdateGroupMember(ctx, grp.GroupID, "u_r6_bob", nil, &mutedFalse); err != nil {
		t.Fatalf("UpdateGroupMember(muted=false): %v", err)
	}

	// 4. Group DefaultBannedRightsJSON restricting send_messages OR send_plain -> blocks bob, allows managers.
	for _, brJSON := range []string{`{"send_messages":true}`, `{"send_plain":true}`} {
		if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, brJSON); err != nil {
			t.Fatalf("UpdateGroupDefaultBannedRights(%s): %v", brJSON, err)
		}
		if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "blocked def " + brJSON}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CHAT_WRITE_FORBIDDEN") {
			t.Fatalf("P1-SEC-02 REGRESSION (REST DefaultBannedRights %s): expected 403 CHAT_WRITE_FORBIDDEN, got %d %s", brJSON, rec.Code, rec.Body.String())
		}
		if rec := doReq(t, h, http.MethodPost, commentPath, mgrTok, map[string]any{"text": "mgr ok " + brJSON}); rec.Code != http.StatusCreated {
			t.Fatalf("expected group admin allowed under DefaultBannedRights %s, got %d %s", brJSON, rec.Code, rec.Body.String())
		}
		expectedSaved++
	}
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, `{}`); err != nil {
		t.Fatalf("clear DefaultBannedRights: %v", err)
	}

	// 5. Per-member BannedRightsJSON restricting send_messages OR send_plain -> blocks bob; clearing restores access.
	futureUntil := time.Now().UTC().Add(time.Hour)
	for _, brJSON := range []string{`{"send_messages":true}`, `{"send_plain":true}`} {
		if err := st.UpdateGroupMemberBannedRights(ctx, grp.GroupID, "u_r6_bob", false, brJSON, &futureUntil); err != nil {
			t.Fatalf("UpdateGroupMemberBannedRights(%s): %v", brJSON, err)
		}
		if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "blocked member br " + brJSON}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CHAT_WRITE_FORBIDDEN") {
			t.Fatalf("P1-SEC-02 REGRESSION (REST per-member BannedRights %s): expected 403 CHAT_WRITE_FORBIDDEN, got %d %s", brJSON, rec.Code, rec.Body.String())
		}
	}
	if err := st.UpdateGroupMemberBannedRights(ctx, grp.GroupID, "u_r6_bob", false, `{}`, nil); err != nil {
		t.Fatalf("clear per-member BannedRights: %v", err)
	}
	if rec := doReq(t, h, http.MethodPost, commentPath, bobTok, map[string]any{"text": "restored bob ok"}); rec.Code != http.StatusCreated {
		t.Fatalf("expected restored bob comment -> 201, got %d %s", rec.Code, rec.Body.String())
	}
	expectedSaved++

	saved, err := st.ListGroupCallMessages(ctx, gc.CallID, 50)
	if err != nil || len(saved) != expectedSaved {
		t.Fatalf("expected exactly %d persisted group call comments (0 from rejected requests), got %d err=%v", expectedSaved, len(saved), err)
	}
}





