package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/coder/websocket"
)

// Vector 4: Spoofed Ali-CDN-Real-IP / CF-Connecting-IP MUST NOT bypass rate limits unless TRUSTED_CDN_HEADER
// (+ ORIGIN_AUTH_SECRET if configured) is explicitly enabled and verified!
func TestRound14AntiDDoS_V4_SpoofedCDNHeaderAndOriginAuth(t *testing.T) {
	// 4a. Default config (TRUSTED_CDN_HEADER empty): spoofing Ali-CDN-Real-IP with rotating IPs MUST still 429!
	{
		st := store.NewMemoryStore()
		cfg := config.Config{
			JWTSecret:        "r14-v4-default-secret",
			MediaDir:         t.TempDir(),
			PublicAPIURL:     "http://127.0.0.1:8080",
			RateLimitEnabled: true,
		}
		srv := NewServer(cfg, st, nil)
		h := srv.Handler()

		got429 := false
		for i := 0; i < 40; i++ {
			body := fmt.Sprintf(`{"phone":"1391400%04d","purpose":"login"}`, i)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sms/send", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:45000"
			req.Header.Set("Content-Type", "application/json")
			// Attacker spoofs a different CDN IP on every request!
			req.Header.Set("Ali-CDN-Real-IP", fmt.Sprintf("198.51.100.%d", i+1))
			req.Header.Set("CF-Connecting-IP", fmt.Sprintf("203.0.113.%d", i+1))
			// Real reverse proxy writes X-Real-IP for the attacker's true source IP.
			req.Header.Set("X-Real-IP", "192.0.2.99")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				got429 = true
				break
			}
		}
		if !got429 {
			t.Fatalf("P0-D4 REGRESSION: rotating spoofed Ali-CDN-Real-IP bypassed /api/v1/auth/sms/send rate limit!")
		}
	}

	// 4b. ORIGIN_AUTH_SECRET + TRUSTED_CDN_HEADER=Ali-CDN-Real-IP:
	//     - Requests without X-Origin-Auth get 403 Forbidden (except /api/v1/health)
	//     - Requests WITH valid X-Origin-Auth succeed and trust Ali-CDN-Real-IP
	{
		st := store.NewMemoryStore()
		cfg := config.Config{
			JWTSecret:        "r14-v4-origin-secret",
			MediaDir:         t.TempDir(),
			PublicAPIURL:     "http://127.0.0.1:8080",
			RateLimitEnabled: true,
			TrustedCDNHeader: "Ali-CDN-Real-IP",
			OriginAuthSecret: "edge-token-r14-xyz",
		}
		srv := NewServer(cfg, st, nil)
		h := srv.Handler()

		// /api/v1/health remains accessible without X-Origin-Auth for container liveness probes.
		hRec := httptest.NewRecorder()
		h.ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
		if hRec.Code != http.StatusOK {
			t.Fatalf("expected /api/v1/health 200 even with ORIGIN_AUTH_SECRET set, got %d", hRec.Code)
		}

		// Public endpoint WITHOUT X-Origin-Auth -> 403 Forbidden!
		noAuthReq := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
		noAuthRec := httptest.NewRecorder()
		h.ServeHTTP(noAuthRec, noAuthReq)
		if noAuthRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 without X-Origin-Auth, got %d %s", noAuthRec.Code, noAuthRec.Body.String())
		}

		// Public endpoint WITH wrong X-Origin-Auth -> 403 Forbidden!
		badAuthReq := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
		badAuthReq.Header.Set("X-Origin-Auth", "wrong-secret")
		badAuthRec := httptest.NewRecorder()
		h.ServeHTTP(badAuthRec, badAuthReq)
		if badAuthRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 with wrong X-Origin-Auth, got %d", badAuthRec.Code)
		}

		// Public endpoint WITH valid X-Origin-Auth -> 200 OK AND extracts Ali-CDN-Real-IP!
		okReq := httptest.NewRequest(http.MethodGet, "/api/v1/config/public", nil)
		okReq.RemoteAddr = "127.0.0.1:45001"
		okReq.Header.Set("X-Origin-Auth", "edge-token-r14-xyz")
		okReq.Header.Set("Ali-CDN-Real-IP", "198.51.100.77")
		okReq.Header.Set("X-Real-IP", "10.0.0.5")
		if gotIP := extractClientIPWithCDN(okReq, nil, false, cfg.TrustedCDNHeader, cfg.OriginAuthSecret); gotIP != "198.51.100.77" {
			t.Fatalf("expected trusted Ali-CDN-Real-IP 198.51.100.77, got %q", gotIP)
		}
		okRec := httptest.NewRecorder()
		h.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("expected 200 with valid X-Origin-Auth, got %d %s", okRec.Code, okRec.Body.String())
		}
	}
}

// Vector 5: WebSocket 64 KiB read limit, presence.subscribe <= 100 UID cap before DB, and per-session WS cap!
func TestRound14AntiDDoS_V5_WebSocketLimitsAndPresenceCap(t *testing.T) {
	srv, _, _, aliceTok, _ := newRound6APITestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?token=" + aliceTok

	// 5a. presence.subscribe with 250 UIDs (< 64 KiB) MUST truncate to <= 100 UIDs!
	{
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("ws dial: %v", err)
		}

		uids := make([]string, 250)
		for i := range uids {
			uids[i] = fmt.Sprintf("u_fake_%03d", i)
		}
		reqJSON, _ := json.Marshal(map[string]any{
			"type": "presence.subscribe",
			"uids": uids,
		})
		if err := conn.Write(ctx, websocket.MessageText, reqJSON); err != nil {
			t.Fatalf("ws write presence.subscribe: %v", err)
		}

		foundSnapshot := false
		for i := 0; i < 5; i++ {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("ws read snapshot: %v", err)
			}
			var evt struct {
				Type    string `json:"type"`
				Payload struct {
					Online map[string]bool `json:"online"`
				} `json:"payload"`
			}
			_ = json.Unmarshal(raw, &evt)
			if evt.Type == "presence.snapshot" {
				foundSnapshot = true
				if len(evt.Payload.Online) > 100 {
					t.Fatalf("P0-D5 REGRESSION: presence.subscribe returned %d UIDs (> max 100)!", len(evt.Payload.Online))
				}
				break
			}
		}
		if !foundSnapshot {
			t.Fatalf("expected presence.snapshot frame")
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}

	// 5b. Oversized WS frame (> 64 KiB) MUST immediately terminate the connection!
	{
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("ws dial big frame: %v", err)
		}
		bigPayload := bytes.Repeat([]byte("A"), 96*1024) // 96 KiB > 64 KiB limit
		_ = conn.Write(ctx, websocket.MessageText, bigPayload)
		closed := false
		for i := 0; i < 6; i++ {
			if _, _, err := conn.Read(ctx); err != nil {
				closed = true
				break
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
		if !closed {
			t.Fatalf("P0-D5 REGRESSION: server did not close WS connection after >64KiB frame!")
		}
	}

	// 5c. Per-session WS cap (8): 9th concurrent WS connection on the same session MUST fail/close!
	time.Sleep(100 * time.Millisecond)
	{
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		conns := make([]*websocket.Conn, 0, 8)
		defer func() {
			for _, c := range conns {
				_ = c.Close(websocket.StatusNormalClosure, "done")
			}
		}()
		for i := 0; i < 8; i++ {
			c, _, err := websocket.Dial(ctx, wsURL, nil)
			if err != nil {
				t.Fatalf("ws dial conn %d/8 failed: %v", i+1, err)
			}
			conns = append(conns, c)
		}
		c9, resp, err := websocket.Dial(ctx, wsURL, nil)
		if err == nil {
			rctx, rcancel := context.WithTimeout(context.Background(), time.Second)
			_ = c9.Write(rctx, websocket.MessageText, []byte(`{"type":"ping"}`))
			closed := false
			for i := 0; i < 4; i++ {
				if _, _, rerr := c9.Read(rctx); rerr != nil {
					closed = true
					break
				}
			}
			rcancel()
			_ = c9.Close(websocket.StatusNormalClosure, "done")
			if !closed {
				t.Fatalf("P1-D2 REGRESSION: 9th WS connection on same session stayed alive!")
			}
		} else if resp != nil && resp.StatusCode == http.StatusOK {
			t.Fatalf("unexpected 200 on rejected 9th WS conn")
		}
	}
}

// Vector 9: 3 MiB JSON body to /api/v1/auth/login -> immediate 413 Request Entity Too Large;
// /api/v1/media/* rate limiter active (60/s burst 200).
func TestRound14AntiDDoS_V9_BodyLimitAndMediaRateLimit(t *testing.T) {
	srv, st, _, _, _ := newRound6APITestServer(t)
	srv.cfg.RateLimitEnabled = true
	h := srv.routes()

	// 9a. 3 MiB JSON body on /api/v1/auth/login MUST return 413 Request Entity Too Large!
	bigBody := `{"identifier":"test","password":"` + strings.Repeat("x", 3<<20) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(bigBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("P1-D1 REGRESSION: expected 413 for 3MiB JSON body, got %d %s", rec.Code, rec.Body.String())
	}

	// 9b. /api/v1/media/* rate limiter enforces 60/s burst 200 cap (no unlimited exemption!)
	ctx := context.Background()
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "r14_rl.bin"), []byte("hello"), 0o600)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fid_r14_rl",
		UploaderUID: "u_r6_alice",
		Kind:        "file",
		FileName:    "r14_rl.bin",
		MimeType:    "application/octet-stream",
		StorageKey:  "r14_rl.bin",
		SizeBytes:   5,
		CreatedAt:   time.Now(),
	})
	exp := time.Now().Add(time.Hour).Unix()
	sig := ComputeMediaMAC(srv.cfg.JWTSecret, "fid_r14_rl", "orig", exp)
	url := fmt.Sprintf("/api/v1/media/fid_r14_rl?exp=%d&sig=%s", exp, sig)
	hit429 := false
	for i := 0; i < 230; i++ {
		mReq := httptest.NewRequest(http.MethodGet, url, nil)
		mReq.RemoteAddr = "198.51.100.200:12345"
		mRec := httptest.NewRecorder()
		h.ServeHTTP(mRec, mReq)
		if mRec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("P1-D4 REGRESSION: /api/v1/media/* failed to trigger 429 after exceeding 200-request burst!")
	}
}

// Round 14 Media, Privacy, History, and Group Fixes verified on REST API!
func TestRound14MediaPrivacyAndHistoryAudit(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. Thumb CDN signature fallback: /m and /x MUST accept orig ("") signature (eliminates 403 CDN fallback!)
	{
		_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "r14_img.jpg"), []byte("orig-jpg"), 0o600)
		_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "r14_img_m.jpg"), []byte("thumb-m-jpg"), 0o600)
		_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "r14_img_x.jpg"), []byte("preview-x-jpg"), 0o600)
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      "fid_r14_thumb_sig",
			UploaderUID: "u_r6_alice",
			Kind:        "image",
			FileName:    "photo.jpg",
			MimeType:    "image/jpeg",
			StorageKey:  "r14_img.jpg",
			ThumbKey:    "r14_img_m.jpg",
			PreviewKey:  "r14_img_x.jpg",
			Width:       2048,
			Height:      1536,
			SizeBytes:   8,
			CreatedAt:   time.Now(),
		})
		exp := time.Now().Add(time.Hour).Unix()
		sigOrig := ComputeMediaMAC(srv.cfg.JWTSecret, "fid_r14_thumb_sig", "orig", exp)
		for _, tc := range []struct {
			variant string
			want    string
		}{
			{"m", "thumb-m-jpg"},
			{"x", "preview-x-jpg"},
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/fid_r14_thumb_sig/%s?exp=%d&sig=%s", tc.variant, exp, sigOrig), nil))
			if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
				t.Fatalf("P0 THUMB SIG REGRESSION (%s): code=%d body=%q want=%q", tc.variant, rec.Code, rec.Body.String(), tc.want)
			}
		}
	}

	// 2. Local SSD LRU eviction past >500 rows (local_evicted flag breaks 500-row stall!)
	{
		headOKClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Length": []string{"10"}, "Content-Type": []string{"application/octet-stream"}},
					ContentLength: 10,
					Body:          http.NoBody,
					Request:       req,
				}, nil
			}),
		}
		srv.mediaOSS = NewMediaObjectStore(&ossRuntimeConfig{
			Bucket:          "r14-test-bucket",
			Region:          "cn-hongkong",
			Endpoint:        "oss-cn-hongkong.aliyuncs.com",
			AccessKeyID:     "AKID_R14",
			AccessKeySecret: "SECRET_R14",
		}, headOKClient)
		oldTime := time.Now().Add(-10 * 24 * time.Hour)
		for i := 0; i < 550; i++ {
			key := fmt.Sprintf("r14_evict_%03d.bin", i)
			_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, key), []byte("0123456789"), 0o600)
			_ = st.SaveMediaFile(ctx, &models.MediaFile{
				FileID:      fmt.Sprintf("fid_r14_evict_%03d", i),
				UploaderUID: "u_r6_alice",
				Kind:        "file",
				FileName:    key,
				MimeType:    "application/octet-stream",
				StorageKey:  key,
				SizeBytes:   10,
				OSSSynced:   true,
				CreatedAt:   oldTime.Add(time.Duration(i) * time.Second),
			})
		}
		ev1, _ := srv.EvictOldLocalMediaCache(ctx, 7*24*time.Hour, 0)
		ev2, _ := srv.EvictOldLocalMediaCache(ctx, 7*24*time.Hour, 0)
		if ev1 != 500 || ev2 != 50 {
			t.Fatalf("P0 LRU STALL REGRESSION: expected batch1=500 batch2=50, got batch1=%d batch2=%d", ev1, ev2)
		}
		// Third run should evict 0 because all 550 are marked local_evicted=TRUE!
		ev3, _ := srv.EvictOldLocalMediaCache(ctx, 7*24*time.Hour, 0)
		if ev3 != 0 {
			t.Fatalf("expected 0 evicted on 3rd pass, got %d", ev3)
		}
		// Verify backfill clears local_evicted=FALSE
		_ = st.MarkMediaLocalEvicted(ctx, "fid_r14_evict_000", false)
		mf0, _ := st.GetMediaFile(ctx, "fid_r14_evict_000")
		if mf0.LocalEvicted {
			t.Fatalf("expected LocalEvicted reset to false")
		}
		// Reset mock OSS so subsequent local upload tests don't make real HTTP calls to Aliyun.
		srv.mediaOSS = nil
	}

	// 3. Transparent REST sticker skips white-bg JPEG pyramid + ZERO /tmp/multipart-* leak!
	{
		beforeTmp, _ := filepath.Glob(filepath.Join(os.TempDir(), "multipart-*"))
		beforeSet := make(map[string]struct{}, len(beforeTmp))
		for _, p := range beforeTmp {
			beforeSet[p] = struct{}{}
		}

		// Generate a real transparent 64x64 RGBA PNG
		img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
		img.SetNRGBA(32, 32, color.NRGBA{R: 255, G: 0, B: 0, A: 128})
		var pngBuf bytes.Buffer
		_ = png.Encode(&pngBuf, img)

		var mpBody bytes.Buffer
		mw := multipart.NewWriter(&mpBody)
		_ = mw.WriteField("kind", "sticker")
		fw, _ := mw.CreateFormFile("file", "alpha_sticker.png")
		_, _ = fw.Write(pngBuf.Bytes())
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mpBody)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("sticker upload failed: %d %s", rec.Code, rec.Body.String())
		}
		var upRes struct {
			File struct {
				FileID string `json:"file_id"`
			} `json:"file"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &upRes)
		mf, err := st.GetMediaFile(ctx, upRes.File.FileID)
		if err != nil || mf == nil {
			t.Fatalf("GetMediaFile sticker (%q): %v (body=%s)", upRes.File.FileID, err, rec.Body.String())
		}
		if mf.ThumbKey != "" || mf.PreviewKey != "" {
			t.Fatalf("P2 STICKER PYRAMID REGRESSION: transparent sticker should skip white-bg JPEG pyramid, got thumb=%q preview=%q", mf.ThumbKey, mf.PreviewKey)
		}

		afterTmp, _ := filepath.Glob(filepath.Join(os.TempDir(), "multipart-*"))
		for _, p := range afterTmp {
			if _, existed := beforeSet[p]; !existed {
				t.Fatalf("P0 /TMP LEAK REGRESSION: leaked multipart temp file %s after handleMediaUpload!", p)
			}
		}
	}

	// 4. Privacy addByPhone <-> addedByPhone normalization + cache hook + phone reverse-lookup guard!
	{
		var hookCalls atomic.Int32
		srv.SetPrivacyUpdatedHook(func(uid string) {
			if uid == "u_r6_bob" {
				hookCalls.Add(1)
			}
		})

		// Bob sets phoneNumber=nobody & addByPhone=nobody (legacy Web alias)
		rec1 := doReq(t, h, http.MethodPut, "/api/v1/account/privacy", bobTok, map[string]any{
			"key":        "phoneNumber",
			"visibility": "nobody",
		})
		rec2 := doReq(t, h, http.MethodPut, "/api/v1/account/privacy", bobTok, map[string]any{
			"key":        "addByPhone",
			"visibility": "nobody",
		})
		if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK {
			t.Fatalf("set privacy failed: %d / %d", rec1.Code, rec2.Code)
		}
		if hookCalls.Load() < 2 {
			t.Fatalf("expected privacyUpdatedHook called on updates, got %d", hookCalls.Load())
		}
		// GET privacy MUST return BOTH addByPhone and addedByPhone mirrored as "nobody"!
		getRec := doReq(t, h, http.MethodGet, "/api/v1/account/privacy", bobTok, nil)
		var privRes struct {
			Rules map[string]models.PrivacyRule `json:"rules"`
		}
		_ = json.Unmarshal(getRec.Body.Bytes(), &privRes)
		if privRes.Rules["addedByPhone"].Visibility != "nobody" || privRes.Rules["addByPhone"].Visibility != "nobody" {
			t.Fatalf("P1 PRIVACY ALIAS REGRESSION: expected both addedByPhone & addByPhone=nobody, got %+v", privRes.Rules)
		}

		bobUser, _ := st.GetUserByUID(ctx, "u_r6_bob")
		// Non-admin Alice searching Bob strictly by phone -> hidden!
		sRec := doReq(t, h, http.MethodGet, "/api/v1/users/search?q="+bobUser.Phone, aliceTok, nil)
		var sRes struct {
			Users []models.User `json:"users"`
		}
		_ = json.Unmarshal(sRec.Body.Bytes(), &sRes)
		for _, u := range sRes.Users {
			if u.UID == bobUser.UID {
				t.Fatalf("P1 PRIVACY REGRESSION: non-admin discovered hidden-phone user via /api/v1/users/search?q=<phone>!")
			}
		}
		// Non-admin /api/v1/users/by-phone -> 403/404!
		bpRec := doReq(t, h, http.MethodGet, "/api/v1/users/by-phone?phone="+bobUser.Phone, aliceTok, nil)
		if bpRec.Code == http.StatusOK {
			t.Fatalf("P1 PRIVACY REGRESSION: non-admin bypassed hidden phone via /api/v1/users/by-phone!")
		}
		// Admin STILL discovers Bob by phone and sees Bob's phone!
		adminBP := doReq(t, h, http.MethodGet, "/api/v1/users/by-phone?phone="+bobUser.Phone, adminTok, nil)
		if adminBP.Code != http.StatusOK {
			t.Fatalf("expected admin to still find hidden-phone user via /api/v1/users/by-phone, got %d %s", adminBP.Code, adminBP.Body.String())
		}
	}

	// 5. REST include_offset=1 history + REST group creation service msg + owner leave succession/dissolution!
	{
		grpRec := doReq(t, h, http.MethodPost, "/api/v1/groups", aliceTok, map[string]any{
			"name":        "REST R14 Group",
			"member_uids": []string{"u_r6_bob"},
		})
		if grpRec.Code != http.StatusOK && grpRec.Code != http.StatusCreated {
			t.Fatalf("REST create group failed: %d %s", grpRec.Code, grpRec.Body.String())
		}
		var gOut struct {
			Group models.Group `json:"group"`
		}
		_ = json.Unmarshal(grpRec.Body.Bytes(), &gOut)
		gid := gOut.Group.GroupID

		// Send 2 more messages so we have 3 messages total (including initial channel_create service msg)
		for i := 1; i <= 2; i++ {
			sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
				"channel_id":   gid,
				"channel_type": 2,
				"payload":      map[string]any{"type": 1, "text": fmt.Sprintf("rest-msg-%d", i)},
			})
			if sendRec.Code != http.StatusOK {
				t.Fatalf("send group msg %d failed: %d %s", i, sendRec.Code, sendRec.Body.String())
			}
		}

		// Fetch full history -> verify initial MsgTypeService (13) exists and test include_offset=1!
		histRec := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+gid+"&channel_type=2&limit=20", aliceTok, nil)
		var hist struct {
			Messages []struct {
				MessageID string `json:"message_id"`
				MsgType   int    `json:"msg_type"`
				TGMsgID   int    `json:"tg_msg_id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(histRec.Body.Bytes(), &hist)
		hasService := false
		for _, m := range hist.Messages {
			if m.MsgType == models.MsgTypeService {
				hasService = true
			}
		}
		if !hasService {
			t.Fatalf("expected REST group creation to persist initial MsgTypeService (13), got %+v", hist.Messages)
		}
		if len(hist.Messages) >= 3 && hist.Messages[1].TGMsgID > 0 {
			midID := hist.Messages[1].TGMsgID
			incRec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&before_tg_msg_id=%d&include_offset=1&limit=10", gid, midID), aliceTok, nil)
			var incHist struct {
				Messages []struct {
					TGMsgID int `json:"tg_msg_id"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(incRec.Body.Bytes(), &incHist)
			foundAnchor := false
			for _, m := range incHist.Messages {
				if m.TGMsgID == midID {
					foundAnchor = true
				}
			}
			if !foundAnchor {
				t.Fatalf("expected include_offset=1 with before_tg_msg_id=%d to include anchor message", midID)
			}
		}

		// Owner Alice leaves -> Round 30 (SRV-P1-6) 7-day grace period preserves OwnerUID & sets PendingCreatorUID=u_r6_bob!
		leaveRec := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+gid+"/members/u_r6_alice", aliceTok, nil)
		if leaveRec.Code != http.StatusOK {
			t.Fatalf("owner leave failed: %d %s", leaveRec.Code, leaveRec.Body.String())
		}
		grpAfter, err := st.GetGroup(ctx, gid)
		if err != nil || grpAfter == nil || grpAfter.OwnerUID != "u_r6_alice" || grpAfter.PendingCreatorUID != "u_r6_bob" || grpAfter.PendingCreatorAt == nil || grpAfter.IsActiveOwner("u_r6_alice") {
			t.Fatalf("expected REST owner leave to enter 7-day grace with PendingCreatorUID=u_r6_bob, got err=%v grp=%+v", err, grpAfter)
		}
		// Day-7 settlement transfers ownership cleanly to Bob (no self-transfer).
		pastAt := time.Now().UTC().Add(-8 * 24 * time.Hour)
		if err := st.SetGroupPendingCreator(ctx, gid, "u_r6_bob", &pastAt); err != nil {
			t.Fatalf("SetGroupPendingCreator: %v", err)
		}
		if settled := srv.SettlePendingGroupCreators(ctx, time.Now().UTC()); settled != 1 {
			t.Fatalf("expected 1 settled group after 7-day grace, got %d", settled)
		}
		grpSettled, err := st.GetGroup(ctx, gid)
		if err != nil || grpSettled == nil || grpSettled.OwnerUID != "u_r6_bob" || grpSettled.PendingCreatorUID != "" {
			t.Fatalf("expected day-7 settlement to transfer ownership to u_r6_bob, got err=%v grp=%+v", err, grpSettled)
		}

		// Sole remaining owner Bob leaves -> group auto-dissolved!
		leaveRec2 := doReq(t, h, http.MethodDelete, "/api/v1/groups/"+gid+"/members/u_r6_bob", bobTok, nil)
		if leaveRec2.Code != http.StatusOK {
			t.Fatalf("sole owner leave failed: %d %s", leaveRec2.Code, leaveRec2.Body.String())
		}
		if _, err := st.GetGroup(ctx, gid); err == nil {
			t.Fatalf("expected sole-member REST owner leave to dissolve group %s", gid)
		}
	}
}
