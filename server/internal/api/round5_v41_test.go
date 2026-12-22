package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

func utf16Slice(s string, offset, length int) string {
	u := utf16.Encode([]rune(s))
	if offset < 0 || length <= 0 || offset+length > len(u) {
		return ""
	}
	return string(utf16.Decode(u[offset : offset+length]))
}

func loginTestToken(t *testing.T, srv *Server, username, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("login %s failed: %d %s", username, rr.Code, rr.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		t.Fatalf("login %s invalid json: %s", username, rr.Body.String())
	}
	return resp.Token
}

func TestTranslatePreserveEntitiesAndLongChunking(t *testing.T) {
	ctx := context.Background()
	srv, st := newRound3APIServer(t)
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("EnsureTestAccounts: %v", err)
	}
	tok := loginTestToken(t, srv, "test01", "Test123456!")

	// 1. Mock OpenAI-compatible upstream server that translates phrases (changing UTF-16 lengths!),
	// preserves <eN>...</eN> tags and ⟦EN⟧ placeholders, and records max chunk rune count + concurrency.
	var (
		llmMu          sync.Mutex
		llmChunkRunes  []int
		llmInFlight    atomic.Int32
		llmMaxInFlight atomic.Int32
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := llmInFlight.Add(1)
		for {
			prev := llmMaxInFlight.Load()
			if cur <= prev || llmMaxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer llmInFlight.Add(-1)

		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		userText := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				userText = m.Content
			}
		}
		llmMu.Lock()
		llmChunkRunes = append(llmChunkRunes, utf8.RuneCountInString(userText))
		llmMu.Unlock()

		// Deterministic translation that intentionally changes string length to test UTF-16 offset recomputation.
		out := userText
		out = strings.ReplaceAll(out, "Hello", "你好世界")
		out = strings.ReplaceAll(out, "important notice", "超级重要公告")
		out = strings.ReplaceAll(out, "click here", "点击查看详细文档")
		out = strings.ReplaceAll(out, "Paragraph", "段落")
		out = strings.ReplaceAll(out, "test content", "测试内容")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": out}},
			},
		})
	}))
	defer mockLLM.Close()

	srv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.TranslateAPIURL = mockLLM.URL + "/v1/chat/completions"
	sys.TranslateAPIKey = "sk-test-round5"
	sys.TranslateModel = "mock-llm"
	if err := st.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// Build rich message with non-BMP emoji (🚀🔥 = 4 UTF-16 units) before entities!
	// Text: "🚀🔥 Hello important notice, click here and run fmt.Println(1) @admin"
	richText := "🚀🔥 Hello important notice, click here and run fmt.Println(1) @admin"
	boldStart := utf16LenOf("🚀🔥 Hello ")
	boldLen := utf16LenOf("important notice")
	urlStart := utf16LenOf("🚀🔥 Hello important notice, ")
	urlLen := utf16LenOf("click here")
	codeStart := utf16LenOf("🚀🔥 Hello important notice, click here and run ")
	codeLen := utf16LenOf("fmt.Println(1)")
	mentionStart := utf16LenOf("🚀🔥 Hello important notice, click here and run fmt.Println(1) ")
	mentionLen := utf16LenOf("@admin")

	richReqBody, _ := json.Marshal(map[string]any{
		"to": "zh-CN",
		"items": []map[string]any{
			{
				"text": richText,
				"entities": []TranslateEntity{
					{Type: "bold", Offset: boldStart, Length: boldLen},
					{Type: "text_url", Offset: urlStart, Length: urlLen, URL: "https://example.com/docs"},
					{Type: "code", Offset: codeStart, Length: codeLen},
					{Type: "mention", Offset: mentionStart, Length: mentionLen},
				},
			},
		},
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/translate", bytes.NewReader(richReqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("rich translate failed: %d %s", rr.Code, rr.Body.String())
	}
	var richResp struct {
		Translations []string        `json:"translations"`
		Text         string          `json:"text"`
		Results      []TranslateItem `json:"results"`
		Engine       string          `json:"engine"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &richResp); err != nil {
		t.Fatalf("decode richResp: %v", err)
	}
	if len(richResp.Results) != 1 || len(richResp.Translations) != 1 {
		t.Fatalf("expected 1 result & 1 legacy translation, got %+v", richResp)
	}
	gotText := richResp.Results[0].Text
	if strings.Contains(gotText, "<e") || strings.Contains(gotText, "⟦E") {
		t.Fatalf("placeholder leaked into translated text: %q", gotText)
	}
	if !strings.Contains(gotText, "超级重要公告") || !strings.Contains(gotText, "点击查看详细文档") || !strings.Contains(gotText, "fmt.Println(1)") || !strings.Contains(gotText, "@admin") {
		t.Fatalf("unexpected translated text: %q", gotText)
	}
	foundByType := make(map[string]TranslateEntity)
	for _, ent := range richResp.Results[0].Entities {
		foundByType[ent.Type] = ent
	}
	for _, want := range []struct {
		typ   string
		slice string
		url   string
	}{
		{"bold", "超级重要公告", ""},
		{"text_url", "点击查看详细文档", "https://example.com/docs"},
		{"code", "fmt.Println(1)", ""},
		{"mention", "@admin", ""},
	} {
		ent, ok := foundByType[want.typ]
		if !ok {
			t.Fatalf("missing preserved entity %q in %+v (text=%q)", want.typ, richResp.Results[0].Entities, gotText)
		}
		actualSlice := utf16Slice(gotText, ent.Offset, ent.Length)
		if actualSlice != want.slice {
			t.Fatalf("entity %q UTF-16 slice mismatch: got %q (offset=%d len=%d) want %q in %q",
				want.typ, actualSlice, ent.Offset, ent.Length, want.slice, gotText)
		}
		if want.url != "" && ent.URL != want.url {
			t.Fatalf("entity %q URL mismatch: got %q want %q", want.typ, ent.URL, want.url)
		}
	}

	// 2. Verify legacy {texts, to} schema still works cleanly.
	legacyBody, _ := json.Marshal(map[string]any{
		"texts": []string{"Hello", "important notice"},
		"to":    "zh-CN",
	})
	rrLegacy := httptest.NewRecorder()
	reqLegacy := httptest.NewRequest(http.MethodPost, "/api/v1/messages/translate", bytes.NewReader(legacyBody))
	reqLegacy.Header.Set("Content-Type", "application/json")
	reqLegacy.Header.Set("Authorization", "Bearer "+tok)
	srv.Handler().ServeHTTP(rrLegacy, reqLegacy)
	if rrLegacy.Code != http.StatusOK {
		t.Fatalf("legacy translate failed: %d %s", rrLegacy.Code, rrLegacy.Body.String())
	}
	var legacyResp struct {
		Translations []string        `json:"translations"`
		Results      []TranslateItem `json:"results"`
	}
	_ = json.Unmarshal(rrLegacy.Body.Bytes(), &legacyResp)
	if len(legacyResp.Translations) != 2 || legacyResp.Translations[0] != "你好世界" || legacyResp.Translations[1] != "超级重要公告" {
		t.Fatalf("unexpected legacy translations: %+v", legacyResp)
	}

	// 3. Long text (>3500 runes) MUST be split into chunks <= 1500 runes each and reassembled in order.
	llmMu.Lock()
	llmChunkRunes = nil
	llmMu.Unlock()

	var longBuilder strings.Builder
	for i := 0; i < 60; i++ {
		longBuilder.WriteString("Paragraph test content for long message translation splitting verification. ")
		if i%10 == 9 {
			longBuilder.WriteString("\n\n")
		}
	}
	longText := longBuilder.String()
	if utf8.RuneCountInString(longText) <= 3000 {
		t.Fatalf("test setup expected >3000 runes, got %d", utf8.RuneCountInString(longText))
	}
	longBody, _ := json.Marshal(map[string]any{
		"texts": []string{longText},
		"to":    "zh-CN",
	})
	rrLong := httptest.NewRecorder()
	reqLong := httptest.NewRequest(http.MethodPost, "/api/v1/messages/translate", bytes.NewReader(longBody))
	reqLong.Header.Set("Content-Type", "application/json")
	reqLong.Header.Set("Authorization", "Bearer "+tok)
	srv.Handler().ServeHTTP(rrLong, reqLong)
	if rrLong.Code != http.StatusOK {
		t.Fatalf("long translate failed: %d %s", rrLong.Code, rrLong.Body.String())
	}
	var longResp struct {
		Translations []string `json:"translations"`
	}
	_ = json.Unmarshal(rrLong.Body.Bytes(), &longResp)
	llmMu.Lock()
	chunksSeen := append([]int(nil), llmChunkRunes...)
	llmMu.Unlock()
	if len(chunksSeen) < 3 {
		t.Fatalf("expected >= 3 LLM chunks for >3000-rune text, got %d (%v)", len(chunksSeen), chunksSeen)
	}
	for i, rc := range chunksSeen {
		if rc > translateLLMMaxRunes {
			t.Fatalf("LLM chunk %d exceeded %d runes: got %d", i, translateLLMMaxRunes, rc)
		}
	}
	if strings.Count(longResp.Translations[0], "段落 测试内容") != 60 {
		t.Fatalf("expected all 60 paragraphs reassembled in order, got count=%d", strings.Count(longResp.Translations[0], "段落 测试内容"))
	}

	// 4. MyMemory fallback MUST sub-chunk every query to <= 450 UTF-8 bytes when Gemini is geo-blocked.
	var (
		mmMu         sync.Mutex
		mmQueryBytes []int
	)
	mockMyMemory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		mmMu.Lock()
		mmQueryBytes = append(mmQueryBytes, len(q))
		mmMu.Unlock()
		if len(q) > 500 {
			http.Error(w, "QUERY LENGTH LIMIT EXCEEDED", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"responseStatus": 200,
			"responseData": map[string]string{
				"translatedText": "[MM]" + q,
			},
		})
	}))
	defer mockMyMemory.Close()

	mockGeoBlockedGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"User location is not supported for the API use."}}`))
	}))
	defer mockGeoBlockedGemini.Close()

	origMyMemoryURL := myMemoryTranslateBaseURL
	myMemoryTranslateBaseURL = mockMyMemory.URL
	defer func() { myMemoryTranslateBaseURL = origMyMemoryURL }()

	sys.TranslateAPIURL = mockGeoBlockedGemini.URL + "/v1beta/models/gemini-2.5-flash:generateContent"
	sys.TranslateAPIKey = "AIzaSyMockGeoBlockedKeyForUnitTest"
	sys.TranslateModel = "gemini-2.5-flash"
	_ = st.UpdateSettings(ctx, sys)

	// >1200 UTF-8 bytes of Chinese text (400+ Chinese chars = 1200+ bytes)
	var zhLong strings.Builder
	for i := 0; i < 40; i++ {
		zhLong.WriteString("这是一段用于验证公共翻译通道自动分段能力的中文长文本。")
	}
	if len(zhLong.String()) <= 1200 {
		t.Fatalf("expected >1200 UTF-8 bytes for MyMemory test, got %d", len(zhLong.String()))
	}
	mmBody, _ := json.Marshal(map[string]any{
		"texts": []string{zhLong.String()},
		"to":    "en",
	})
	rrMM := httptest.NewRecorder()
	reqMM := httptest.NewRequest(http.MethodPost, "/api/v1/messages/translate", bytes.NewReader(mmBody))
	reqMM.Header.Set("Content-Type", "application/json")
	reqMM.Header.Set("Authorization", "Bearer "+tok)
	srv.Handler().ServeHTTP(rrMM, reqMM)
	if rrMM.Code != http.StatusOK {
		t.Fatalf("MyMemory fallback translate failed: %d %s", rrMM.Code, rrMM.Body.String())
	}
	var mmResp struct {
		Translations []string `json:"translations"`
		Engine       string   `json:"engine"`
	}
	_ = json.Unmarshal(rrMM.Body.Bytes(), &mmResp)
	if mmResp.Engine != "mymemory" {
		t.Fatalf("expected fallback engine=mymemory, got %q (body=%s)", mmResp.Engine, rrMM.Body.String())
	}
	mmMu.Lock()
	mmBytesSeen := append([]int(nil), mmQueryBytes...)
	mmMu.Unlock()
	if len(mmBytesSeen) < 3 {
		t.Fatalf("expected >= 3 MyMemory sub-chunks, got %d (%v)", len(mmBytesSeen), mmBytesSeen)
	}
	for i, nb := range mmBytesSeen {
		if nb > translateMyMemoryMaxBytes {
			t.Fatalf("MyMemory chunk %d exceeded %d UTF-8 bytes: got %d", i, translateMyMemoryMaxBytes, nb)
		}
	}
	if !strings.Contains(mmResp.Translations[0], "[MM]") {
		t.Fatalf("expected MyMemory translated output, got %q", mmResp.Translations[0])
	}
}
