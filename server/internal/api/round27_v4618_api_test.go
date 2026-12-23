package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/models"
)

func makeRound27JPEGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func doRound27MediaUpload(t *testing.T, h http.Handler, tok, kind, filename, contentType string, raw []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if kind != "" {
		_ = mw.WriteField("kind", kind)
	}
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	hdr.Set("Content-Type", contentType)
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	_, _ = part.Write(raw)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func verifyRESTInitDataHMAC(t *testing.T, baseSecret string, appID int64, rawURL, initDataField string) url.Values {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %q: %v", rawURL, err)
	}
	fragVals, err := url.ParseQuery(u.EscapedFragment())
	if err != nil {
		t.Fatalf("parse fragment: %v", err)
	}
	fragInit := fragVals.Get("tgWebAppData")
	if fragInit == "" || fragInit != initDataField {
		t.Fatalf("fragment tgWebAppData mismatch: frag=%q field=%q", fragInit, initDataField)
	}
	vals, err := url.ParseQuery(fragInit)
	if err != nil {
		t.Fatalf("parse initData: %v", err)
	}
	gotHash := vals.Get("hash")
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if k != "hash" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+vals.Get(k))
	}
	botToken := DeriveMiniAppBotToken(baseSecret, appID)
	if strings.Contains(rawURL, botToken) || strings.Contains(rawURL, baseSecret) {
		t.Fatalf("secret or derived bot_token leaked in REST launch URL")
	}
	sm := hmac.New(sha256.New, []byte("WebAppData"))
	sm.Write([]byte(botToken))
	hm := hmac.New(sha256.New, sm.Sum(nil))
	hm.Write([]byte(strings.Join(lines, "\n")))
	wantHash := hex.EncodeToString(hm.Sum(nil))
	if gotHash != wantHash {
		t.Fatalf("REST initData HMAC mismatch: got %s want %s", gotHash, wantHash)
	}
	return vals
}

func TestRound27_API_P0_SRV8_MiniAppLaunchCustomMethodAndWebViewData(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)

	app1 := &models.MiniApp{
		Slug: "r27_rest_1", Title: "REST App 1", ShortName: "rest1", BotUsername: "r27_rest_1_bot",
		URL: "https://apps.example.org/r1", FallbackURL: "https://cdn.example.org/r1",
		HostingMode: "oss_static", CurrentPkgVersion: 2, Visibility: "public", Enabled: true,
	}
	app2 := &models.MiniApp{
		Slug: "r27_rest_2", Title: "REST App 2", ShortName: "rest2", BotUsername: "r27_rest_2_bot",
		URL: "https://apps.example.org/r2", Visibility: "public", Enabled: true,
	}
	_ = st.CreateMiniApp(ctx, app1)
	_ = st.CreateMiniApp(ctx, app2)
	id1 := strconv.FormatInt(app1.ID, 10)
	id2 := strconv.FormatInt(app2.ID, 10)

	// 1. Authenticated launch appends #tgWebAppData to url & hosted_url, keeps proxy_url & fallback_url fragment-free
	lRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps/"+id1+"/launch?platform=web&start_param=ref99", aliceTok, nil)
	if lRec.Code != http.StatusOK {
		t.Fatalf("launch failed: %d %s", lRec.Code, lRec.Body.String())
	}
	var launch map[string]any
	_ = json.Unmarshal(lRec.Body.Bytes(), &launch)
	if _, leaked := launch["bot_token"]; leaked {
		t.Fatalf("bot_token must never be in launch response")
	}
	initDataStr, _ := launch["tg_web_app_data"].(string)
	if initDataStr == "" || launch["init_data"] != initDataStr {
		t.Fatalf("expected non-empty tg_web_app_data and init_data: %+v", launch)
	}
	vals := verifyRESTInitDataHMAC(t, ResolveMiniAppSigningSecret(srv.cfg), app1.ID, launch["url"].(string), initDataStr)
	if vals.Get("start_param") != "ref99" {
		t.Fatalf("expected start_param=ref99, got %q", vals.Get("start_param"))
	}
	if !strings.Contains(launch["hosted_url"].(string), "#tgWebAppData=") {
		t.Fatalf("expected hosted_url to include #tgWebAppData=, got %q", launch["hosted_url"])
	}
	if strings.Contains(launch["proxy_url"].(string), "#") || strings.Contains(launch["fallback_url"].(string), "#") {
		t.Fatalf("proxy_url and fallback_url must remain fragment-free: %+v", launch)
	}

	// 2. CloudStorage custom-method (params object + parameters string fallback + isolation + limits)
	rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "saveStorageValue",
		"params": map[string]any{"key": "lang", "value": "zh-hans"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("saveStorageValue: %d %s", rec.Code, rec.Body.String())
	}
	// Using string `parameters` fallback (matching Web A methods.ts)
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"custom_method": "saveStorageValue",
		"parameters":    `{"key":"score","value":"100"}`,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("saveStorageValue via parameters string: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "getStorageValues",
		"params": map[string]any{"keys": []string{"lang", "score", "missing_key"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("getStorageValues: %d %s", rec.Code, rec.Body.String())
	}
	var getRes struct {
		OK     bool              `json:"ok"`
		Result map[string]string `json:"result"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &getRes)
	if !getRes.OK || getRes.Result["lang"] != "zh-hans" || getRes.Result["score"] != "100" {
		t.Fatalf("unexpected getStorageValues: %+v", getRes)
	}
	if v, ok := getRes.Result["missing_key"]; !ok || v != "" {
		t.Fatalf("expected missing_key mapped to empty string, got ok=%v v=%q", ok, v)
	}

	// Cross-user (bob) and cross-app (id2) isolation
	bobKeys := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", bobTok, map[string]any{
		"method": "getStorageKeys", "params": map[string]any{},
	})
	if bobKeys.Code != http.StatusOK || !strings.Contains(bobKeys.Body.String(), `"result":[]`) {
		t.Fatalf("expected empty keys for bob, got %d %s", bobKeys.Code, bobKeys.Body.String())
	}
	app2Keys := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id2+"/custom-method", aliceTok, map[string]any{
		"method": "getStorageKeys", "params": map[string]any{},
	})
	if app2Keys.Code != http.StatusOK || !strings.Contains(app2Keys.Body.String(), `"result":[]`) {
		t.Fatalf("expected empty keys for app2, got %d %s", app2Keys.Code, app2Keys.Body.String())
	}

	// Invalid key, >4096B, unknown method, deleteStorageValues
	if badK := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "saveStorageValue", "params": map[string]any{"key": "bad key!", "value": "1"},
	}); badK.Code != http.StatusBadRequest || !strings.Contains(badK.Body.String(), "STORAGE_KEY_INVALID") {
		t.Fatalf("expected 400 STORAGE_KEY_INVALID, got %d %s", badK.Code, badK.Body.String())
	}
	if bigV := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "saveStorageValue", "params": map[string]any{"key": "k1", "value": strings.Repeat("x", 4097)},
	}); bigV.Code != http.StatusBadRequest || !strings.Contains(bigV.Body.String(), "STORAGE_VALUE_TOO_LONG") {
		t.Fatalf("expected 400 STORAGE_VALUE_TOO_LONG, got %d %s", bigV.Code, bigV.Body.String())
	}
	if unk := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "evilOp", "params": map[string]any{},
	}); unk.Code != http.StatusBadRequest || !strings.Contains(unk.Body.String(), "CUSTOM_METHOD_INVALID") {
		t.Fatalf("expected 400 CUSTOM_METHOD_INVALID, got %d %s", unk.Code, unk.Body.String())
	}
	if delRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "deleteStorageValues", "params": map[string]any{"keys": []string{"lang", "score"}},
	}); delRec.Code != http.StatusOK {
		t.Fatalf("deleteStorageValues failed: %d %s", delRec.Code, delRec.Body.String())
	}

	// 3. POST /api/v1/mini-apps/{id}/web-view-data
	wvRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/web-view-data", aliceTok, map[string]any{
		"button_text": "Confirm", "data": `{"order":42}`,
	})
	if wvRec.Code != http.StatusOK || !strings.Contains(wvRec.Body.String(), `"received_bytes":12`) {
		t.Fatalf("web-view-data failed: %d %s", wvRec.Code, wvRec.Body.String())
	}
	if wvBig := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/web-view-data", aliceTok, map[string]any{
		"button_text": "TooBig", "data": strings.Repeat("z", 4097),
	}); wvBig.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on >4096B web-view-data, got %d", wvBig.Code)
	}

	// 4. allow_mini_apps=false blocks launch, custom-method, and web-view-data
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_mini_apps": false},
	})
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/custom-method", aliceTok, map[string]any{
		"method": "getStorageKeys", "params": map[string]any{},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_mini_apps=false on custom-method, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/mini-apps/"+id1+"/web-view-data", aliceTok, map[string]any{
		"button_text": "x", "data": "y",
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_mini_apps=false on web-view-data, got %d", c)
	}
}

func TestRound27_API_P0_SRV9_LinkPreviewSSRFThumbCacheAndUploadCoercion(t *testing.T) {
	ctx := context.Background()
	setLinkPreviewTestClientForTest(nil)
	t.Cleanup(func() { setLinkPreviewTestClientForTest(nil) })

	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)

	// 1. SSRF negative checks (production client -> 403)
	for _, target := range []string{
		"http://127.0.0.1:8080/api/v1/health",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"http://[::1]/secret",
		"http://localhost/admin",
	} {
		rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/links/preview?url="+url.QueryEscape(target), aliceTok, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for SSRF url %s, got %d %s", target, rec.Code, rec.Body.String())
		}
	}

	// 2. Positive OG preview + cached thumbnail under Kind="webpage_thumb"
	validJPG := makeRound27JPEGBytes(t, color.RGBA{R: 10, G: 200, B: 90, A: 255})
	ogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<html><head>
				<meta property="og:title" content="Cached Preview Title">
				<meta property="og:description" content="Cached Preview Desc">
				<meta property="og:site_name" content="ExampleSite">
				<meta property="og:image" content="/og.jpg">
			</head></html>`)
		case "/og.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ogSrv.Close()
	setLinkPreviewTestClientForTest(ogSrv.Client())

	pRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/links/preview?url="+url.QueryEscape(ogSrv.URL+"/post"), aliceTok, nil)
	if pRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/links/preview failed: %d %s", pRec.Code, pRec.Body.String())
	}
	var pRes struct {
		Preview models.LinkPreview `json:"preview"`
	}
	_ = json.Unmarshal(pRec.Body.Bytes(), &pRes)
	if pRes.Preview.Title != "Cached Preview Title" || !strings.HasPrefix(pRes.Preview.ImageURL, "/api/v1/media/wpt_") {
		t.Fatalf("expected cached local /api/v1/media/wpt_... image_url (no third-party leak!), got %+v", pRes.Preview)
	}
	if strings.Contains(pRes.Preview.ImageURL, ogSrv.URL) {
		t.Fatalf("third-party origin leaked in image_url: %q", pRes.Preview.ImageURL)
	}

	// Authenticated non-uploader recipient Bob can fetch cached webpage_thumb via GET /api/v1/media/wpt_...
	dlRec := doReq(t, srv.Handler(), http.MethodGet, pRes.Preview.ImageURL, bobTok, nil)
	if dlRec.Code != http.StatusOK || !bytes.Equal(dlRec.Body.Bytes(), validJPG) {
		t.Fatalf("expected bob to download cached webpage_thumb 200, got %d len=%d", dlRec.Code, dlRec.Body.Len())
	}

	// 3. Client trying to upload with kind=webpage_thumb MUST be coerced to kind="file" (cannot bypass IDOR!)
	upRec := doRound27MediaUpload(t, srv.Handler(), aliceTok, "webpage_thumb", "private.jpg", "image/jpeg", validJPG)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upRes struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upRes)
	if upRes.File.Kind != "file" {
		t.Fatalf("expected client-supplied kind=webpage_thumb coerced to 'file', got %q", upRes.File.Kind)
	}
	bobIDOR := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+upRes.File.FileID, bobTok, nil)
	if bobIDOR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bob accessing alice's coerced upload, got %d", bobIDOR.Code)
	}

	// 4. POST /api/v1/messages/send strips third-party link_preview.image_url & honors allow_link_preview=false
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")
	sendRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type": 1,
			"text": "See link",
			"link_preview": map[string]any{
				"url":       "https://example.org/p",
				"title":     "Sanitized",
				"image_url": "https://evil-tracker.example.net/pixel.png",
			},
		},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send with link_preview failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	if strings.Contains(sendRec.Body.String(), "evil-tracker.example.net") {
		t.Fatalf("raw third-party link_preview.image_url must be stripped: %s", sendRec.Body.String())
	}

	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_link_preview": false},
	})
	sendBlocked := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type":         1,
			"text":         "Link while disabled",
			"link_preview": map[string]any{"url": "https://example.org/p", "title": "ShouldStrip"},
		},
	})
	if sendBlocked.Code != http.StatusOK || strings.Contains(sendBlocked.Body.String(), "ShouldStrip") {
		t.Fatalf("expected link_preview stripped when allow_link_preview=false: %d %s", sendBlocked.Code, sendBlocked.Body.String())
	}
}

func TestRound27_API_P0_WEB1_WEB2_WEB5_ReactionsDialogsMediaAndScheduledEdit(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. Send message mentioning @r6_bob, add reactions ("👍" & "ce:900101"), pin it -> verify history/bootstrap/search/dialogs/pins backfill
	sendRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload":      map[string]any{"type": 1, "text": "Hello @r6_bob check reaction parity"},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	var sRes struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendRec.Body.Bytes(), &sRes)
	msgID := sRes.Message.MessageID

	for _, emoji := range []string{"👍", "ce:900101"} {
		rRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/react", bobTok, map[string]any{
			"message_id":   msgID,
			"channel_id":   alice.UID,
			"channel_type": 1,
			"emoji":        emoji,
		})
		if rRec.Code != http.StatusOK {
			t.Fatalf("toggle reaction %s: %d %s", emoji, rRec.Code, rRec.Body.String())
		}
	}
	_ = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/channels/pins", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "message_id": msgID, "preview_text": "pinned",
	})

	// Check GET /api/v1/messages/history
	hRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+bob.UID+"&channel_type=1", aliceTok, nil)
	var hRes struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(hRec.Body.Bytes(), &hRes)
	if len(hRes.Messages) == 0 || len(hRes.Messages[len(hRes.Messages)-1].Reactions["👍"]) != 1 || len(hRes.Messages[len(hRes.Messages)-1].Reactions["ce:900101"]) != 1 {
		t.Fatalf("expected history reactions backfilled, got %+v", hRes.Messages)
	}

	// Check GET /api/v1/channels/bootstrap
	bRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/channels/bootstrap?channel_id="+bob.UID+"&channel_type=1", aliceTok, nil)
	var bRes struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(bRec.Body.Bytes(), &bRes)
	if len(bRes.Messages) == 0 || len(bRes.Messages[len(bRes.Messages)-1].Reactions["👍"]) != 1 {
		t.Fatalf("expected bootstrap reactions backfilled, got %+v", bRes.Messages)
	}

	// Check GET /api/v1/messages/search
	srchRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/search?q=reaction+parity", aliceTok, nil)
	var srchRes struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(srchRec.Body.Bytes(), &srchRes)
	if len(srchRes.Messages) == 0 || len(srchRes.Messages[0].Reactions["👍"]) != 1 {
		t.Fatalf("expected search reactions backfilled, got %+v", srchRes.Messages)
	}

	// 2. Dialogs: UnreadMentionsCount (for bob), UnreadReactionsCount (for alice), LastMessage.Reactions, and timed mute_until
	futureMute := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	prefRec := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"mute_until":   futureMute.Format(time.RFC3339),
	})
	if prefRec.Code != http.StatusOK {
		t.Fatalf("PUT prefs mute_until: %d %s", prefRec.Code, prefRec.Body.String())
	}

	aliceDlgRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/dialogs?limit=30", aliceTok, nil)
	var aliceDlgs struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	_ = json.Unmarshal(aliceDlgRec.Body.Bytes(), &aliceDlgs)
	var foundAliceDlg *models.DialogSummary
	for i := range aliceDlgs.Dialogs {
		if aliceDlgs.Dialogs[i].ChannelID == bob.UID {
			foundAliceDlg = &aliceDlgs.Dialogs[i]
			break
		}
	}
	if foundAliceDlg == nil || !foundAliceDlg.IsMuted || foundAliceDlg.MuteUntil == nil {
		t.Fatalf("expected timed mute_until + is_muted=true on dialog, got %+v", foundAliceDlg)
	}
	if foundAliceDlg.UnreadReactionsCount < 1 {
		t.Fatalf("expected alice unread_reactions_count >= 1, got %d", foundAliceDlg.UnreadReactionsCount)
	}
	if foundAliceDlg.LastMessage == nil || len(foundAliceDlg.LastMessage.Reactions["👍"]) != 1 {
		t.Fatalf("expected dialog last_message.reactions backfilled, got %+v", foundAliceDlg.LastMessage)
	}

	// Unmuting with is_muted: false clears mute_until
	_ = doReq(t, srv.Handler(), http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "is_muted": false,
	})
	prefCheck, _, _ := st.GetChannelPref(ctx, alice.UID, bob.UID, 1)
	if prefCheck.IsMuted || prefCheck.MuteUntil != nil {
		t.Fatalf("expected is_muted=false to clear mute_until, got %+v", prefCheck)
	}

	// Bob's unread_mentions_count >= 1 -> read-mentions drops it to 0
	bobDlgRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/dialogs?limit=30", bobTok, nil)
	var bobDlgs struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	_ = json.Unmarshal(bobDlgRec.Body.Bytes(), &bobDlgs)
	foundBobMentions := 0
	for _, d := range bobDlgs.Dialogs {
		if d.ChannelID == alice.UID {
			foundBobMentions = d.UnreadMentionsCount
		}
	}
	if foundBobMentions < 1 {
		t.Fatalf("expected bob unread_mentions_count >= 1, got %d", foundBobMentions)
	}
	rmRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/channels/read-mentions", bobTok, map[string]any{
		"channel_id": alice.UID, "channel_type": 1,
	})
	if rmRec.Code != http.StatusOK {
		t.Fatalf("read-mentions failed: %d %s", rmRec.Code, rmRec.Body.String())
	}
	bobDlgRec2 := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/dialogs?limit=30", bobTok, nil)
	var bobDlgs2 struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	_ = json.Unmarshal(bobDlgRec2.Body.Bytes(), &bobDlgs2)
	for _, d := range bobDlgs2.Dialogs {
		if d.ChannelID == alice.UID && d.UnreadMentionsCount != 0 {
			t.Fatalf("expected bob unread_mentions_count=0 after read-mentions, got %d", d.UnreadMentionsCount)
		}
	}
	rrRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/channels/read-reactions", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
	})
	if rrRec.Code != http.StatusOK {
		t.Fatalf("read-reactions failed: %d %s", rrRec.Code, rrRec.Body.String())
	}
	aliceDlgRec2 := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/dialogs?limit=30", aliceTok, nil)
	var aliceDlgs2 struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	_ = json.Unmarshal(aliceDlgRec2.Body.Bytes(), &aliceDlgs2)
	for _, d := range aliceDlgs2.Dialogs {
		if d.ChannelID == bob.UID && d.UnreadReactionsCount != 0 {
			t.Fatalf("expected alice unread_reactions_count=0 after read-reactions, got %d", d.UnreadReactionsCount)
		}
	}

	// 3. POST /api/v1/messages/edit — Media replacement + IDOR rejection + Burned TTL rejection + Flag check
	jpgA := makeRound27JPEGBytes(t, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	jpgB := makeRound27JPEGBytes(t, color.RGBA{R: 0, G: 0, B: 255, A: 255})
	upAlice := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "a.jpg", "image/jpeg", jpgA)
	upBob := doRound27MediaUpload(t, srv.Handler(), bobTok, "image", "b.jpg", "image/jpeg", jpgB)
	var mfA, mfB struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upAlice.Body.Bytes(), &mfA)
	_ = json.Unmarshal(upBob.Body.Bytes(), &mfB)

	// Foreign file_id IDOR rejected
	idorEdit := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID, "new_text": "idor attempt", "file_id": mfB.File.FileID, "msg_type": models.MsgTypeImage,
	})
	if idorEdit.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on foreign file_id replacement edit, got %d %s", idorEdit.Code, idorEdit.Body.String())
	}

	// Valid replacement edit
	okEdit := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID, "new_text": "replaced with photo", "file_id": mfA.File.FileID, "url": mfA.File.URL, "msg_type": models.MsgTypeImage,
	})
	if okEdit.Code != http.StatusOK {
		t.Fatalf("media replacement edit failed: %d %s", okEdit.Code, okEdit.Body.String())
	}
	editedMsg, _ := st.GetAuditMessage(ctx, msgID)
	var editedPayload map[string]any
	_ = json.Unmarshal([]byte(editedMsg.PayloadJSON), &editedPayload)
	if editedPayload["file_id"] != mfA.File.FileID || intFromAny(editedPayload["edited_msg_type"]) != models.MsgTypeImage {
		t.Fatalf("expected replaced media & edited_msg_type=2 persisted, got %+v", editedPayload)
	}

	// Burned TTL file_id rejected with 410 Gone
	_ = st.MarkTTLMediaBurned(ctx, mfA.File.FileID, msgID)
	burnedEdit := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": msgID, "new_text": "reuse burned", "file_id": mfA.File.FileID, "msg_type": models.MsgTypeImage,
	})
	if burnedEdit.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for burned TTL file_id in edit, got %d %s", burnedEdit.Code, burnedEdit.Body.String())
	}

	// 4. Scheduled message edit via POST /api/v1/messages/edit AND PATCH /api/v1/scheduled/{id}
	schedAt := time.Now().UTC().Add(1 * time.Hour).Truncate(time.Second)
	createSched := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"send_at": schedAt.Format(time.RFC3339),
		"payload": map[string]any{"type": 1, "text": "initial scheduled text"},
	})
	if createSched.Code != http.StatusCreated {
		t.Fatalf("create scheduled failed: %d %s", createSched.Code, createSched.Body.String())
	}
	var csRes struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(createSched.Body.Bytes(), &csRes)

	newTime := schedAt.Add(30 * time.Minute)
	editSched := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id":   "sched_" + csRes.Scheduled.ID,
		"scheduled_id": csRes.Scheduled.ID,
		"new_text":     "updated scheduled text",
		"send_at":      newTime.Format(time.RFC3339),
	})
	if editSched.Code != http.StatusOK {
		t.Fatalf("edit scheduled via /messages/edit failed: %d %s", editSched.Code, editSched.Body.String())
	}
	smGot, _ := st.GetScheduledMessage(ctx, csRes.Scheduled.ID)
	if !strings.Contains(smGot.PayloadJSON, "updated scheduled text") || !smGot.SendAt.Equal(newTime) {
		t.Fatalf("scheduled edit not persisted: %+v", smGot)
	}

	// PATCH /api/v1/scheduled/{id} with payload + send_at (Web A fallback route)
	newTime2 := newTime.Add(15 * time.Minute)
	patchSched := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+csRes.Scheduled.ID, aliceTok, map[string]any{
		"send_at": newTime2.Format(time.RFC3339),
		"payload": map[string]any{"text": "patched scheduled text"},
	})
	if patchSched.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/scheduled/{id} with payload failed: %d %s", patchSched.Code, patchSched.Body.String())
	}
	smGot2, _ := st.GetScheduledMessage(ctx, csRes.Scheduled.ID)
	if !strings.Contains(smGot2.PayloadJSON, "patched scheduled text") || !smGot2.SendAt.Equal(newTime2) {
		t.Fatalf("PATCH scheduled payload not persisted: %+v", smGot2)
	}

	// Disabling allow_scheduled_messages blocks scheduled edit (403)
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_scheduled_messages": false},
	})
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"scheduled_id": csRes.Scheduled.ID, "new_text": "blocked",
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_scheduled_messages=false, got %d", c)
	}
}

func TestRound27_API_ScheduledTopicIDAndVideoNoteTranscriptionMIME(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")

	// 1. Scheduled message with topic_id preserved across DispatchDueScheduled
	grp := &models.Group{
		GroupID: "grp_forum_r27", Name: "Forum Group", OwnerUID: alice.UID,
		Kind: models.GroupKindForum,
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{alice.UID, bob.UID})

	dueTime := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Second)
	createRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": 2,
		"topic_id":     "topic_42",
		"send_at":      dueTime.Format(time.RFC3339),
		"payload":      map[string]any{"type": 1, "text": "Scheduled forum topic post"},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create scheduled topic msg failed: %d %s", createRec.Code, createRec.Body.String())
	}
	dispatched := srv.DispatchDueScheduled(ctx)
	if dispatched != 1 {
		t.Fatalf("expected 1 due scheduled message dispatched, got %d", dispatched)
	}
	histRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+grp.GroupID+"&channel_type=2&topic_id=topic_42", aliceTok, nil)
	if histRec.Code != http.StatusOK {
		t.Fatalf("topic history failed: %d %s", histRec.Code, histRec.Body.String())
	}
	var hRes struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(histRec.Body.Bytes(), &hRes)
	if len(hRes.Messages) != 1 || hRes.Messages[0].TopicID != "topic_42" {
		t.Fatalf("expected dispatched scheduled message in topic_42, got %+v", hRes.Messages)
	}

	// 2. Voice & Video-Note Transcription MIME preservation (video/mp4, video/webm) + global non-bypass
	var capturedMimes []string
	var capMu sync.Mutex
	geminiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Contents []struct {
				Parts []struct {
					InlineData *struct {
						MimeType string `json:"mime_type"`
					} `json:"inline_data"`
				} `json:"parts"`
			} `json:"contents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, c := range body.Contents {
			for _, p := range c.Parts {
				if p.InlineData != nil {
					capMu.Lock()
					capturedMimes = append(capturedMimes, p.InlineData.MimeType)
					capMu.Unlock()
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"hello transcribed"}]}}]}`)
	}))
	defer geminiMock.Close()

	// Allow local mock server dial ONLY for this unit test
	srv.allowLocalProxyTargetsForTest.Store(true)

	// Global non-bypass check: allow_voice_transcription=false blocks even super_admin (403)
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"admin_bypass_flags": true,
		"translate_api_url":  geminiMock.URL + "/v1beta/models/gemini-2.0-flash:generateContent",
		"translate_api_key":  "AIzaSyMockR27UnitTestKey",
		"features":           map[string]any{"allow_voice_transcription": false},
	})
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/any_id/transcribe", adminTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected allow_voice_transcription=false to block super_admin (global non-bypass), got %d", c)
	}

	// Enable transcription and test video/mp4, video/webm, and fallback application/octet-stream via TranscribeMessageByID
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_voice_transcription": true},
	})
	for idx, tc := range []struct {
		inMime   string
		wantMime string
	}{
		{"video/mp4", "video/mp4"},
		{"video/webm", "video/webm"},
		{"application/octet-stream", "audio/ogg"},
	} {
		fid := fmt.Sprintf("f_trans_%d", idx)
		relKey := fmt.Sprintf("trans/%s.bin", fid)
		fullPath := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(relKey))
		_ = os.MkdirAll(filepath.Dir(fullPath), 0o755)
		_ = os.WriteFile(fullPath, []byte("fake-media-bytes"), 0o644)
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: alice.UID, Kind: "video_note", FileName: fid + ".bin",
			MimeType: tc.inMime, SizeBytes: 16, StorageKey: relKey, CreatedAt: time.Now(),
		})
		mid := fmt.Sprintf("msg_trans_%d", idx)
		pBytes, _ := json.Marshal(map[string]any{"type": models.MsgTypeVideoNote, "file_id": fid})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: mid, ChannelID: grp.GroupID, ChannelType: 2, FromUID: alice.UID,
			MsgType: models.MsgTypeVideoNote, PayloadJSON: string(pBytes), CreatedAt: time.Now(),
		})
		txt, cached, err := srv.TranscribeMessageByID(ctx, mid)
		if err != nil || cached || txt != "hello transcribed" {
			t.Fatalf("TranscribeMessageByID(%s) failed: txt=%q cached=%v err=%v", tc.inMime, txt, cached, err)
		}
		capMu.Lock()
		gotMime := capturedMimes[len(capturedMimes)-1]
		capMu.Unlock()
		if gotMime != tc.wantMime {
			t.Fatalf("transcription MIME mismatch for input %s: got %q, want %q", tc.inMime, gotMime, tc.wantMime)
		}
	}
}

func TestRound27_API_64FlagsParityBurnedDedupGuardAndInspector15Probes(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. Assert inspector_v46.go probe count == 15
	if len(inspectorAllProbeKeys) != 15 {
		t.Fatalf("expected len(inspectorAllProbeKeys)==15, got %d", len(inspectorAllProbeKeys))
	}

	// 2. Verify all 5 new flags in /api/v1/config/public, /api/v1/features, and allow_custom_proxy global non-bypass
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"admin_bypass_flags": true,
		"features": map[string]any{
			"allow_location_share":   false,
			"allow_contact_share":    false,
			"allow_custom_proxy":     false,
			"allow_cloud_drafts":     false,
			"allow_channel_comments": false,
		},
	})
	for _, ep := range []string{"/api/v1/config/public", "/api/v1/features"} {
		rec := doReq(t, srv.Handler(), http.MethodGet, ep, adminTok, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", ep, rec.Code)
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		feats, _ := body["features"].(map[string]any)
		if feats == nil {
			t.Fatalf("expected features map on %s: %+v", ep, body)
		}
		for _, k := range []string{"allow_location_share", "allow_contact_share", "allow_custom_proxy", "allow_cloud_drafts", "allow_channel_comments"} {
			if _, exists := feats[k]; !exists {
				t.Fatalf("missing flag %s in %s", k, ep)
			}
		}
		// allow_custom_proxy is strictly global non-bypass even for super_admin with admin_bypass_flags=true!
		if feats["allow_custom_proxy"] != false {
			t.Fatalf("expected allow_custom_proxy=false for super_admin on %s, got %v", ep, feats["allow_custom_proxy"])
		}
	}

	// 3. allow_location_share & allow_contact_share REST send gates + normalization
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{"type": 1, "kind": "location", "location": map[string]any{"lat": 31.2, "long": 121.4}},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for location send when disabled, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{"type": 1, "kind": "contact", "contact": map[string]any{"first_name": "Bob", "phone_number": "+8613800138000"}},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for contact send when disabled, got %d", c)
	}

	// Enable location & contact share, verify invalid coord rejected (400) & valid dual schema persisted
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_location_share": true, "allow_contact_share": true},
	})
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{"type": 1, "kind": "location", "location": map[string]any{"lat": 95.0, "long": 121.4}},
	}).Code; c != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range lat=95, got %d", c)
	}
	okLoc := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{"type": 1, "kind": "location", "location": map[string]any{"lat": 31.23, "long": 121.47}},
	})
	if okLoc.Code != http.StatusOK || !strings.Contains(okLoc.Body.String(), `"media_kind\":\"geo\"`) {
		t.Fatalf("expected normalized media_kind=geo, got %d %s", okLoc.Code, okLoc.Body.String())
	}

	// 4. allow_cloud_drafts=false gates PUT /api/v1/drafts (403), GET /api/v1/drafts (empty), and strips dialog drafts
	_ = st.UpsertDraft(ctx, models.UserDraft{UserUID: alice.UID, ChannelID: bob.UID, ChannelType: 1, Text: "secret draft"})
	if c := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/drafts", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "text": "blocked draft",
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 on PUT /api/v1/drafts when disabled, got %d", c)
	}
	draftList := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/drafts", aliceTok, nil)
	if draftList.Code != http.StatusOK || !strings.Contains(draftList.Body.String(), `"drafts":[]`) {
		t.Fatalf("expected empty drafts list when disabled, got %d %s", draftList.Code, draftList.Body.String())
	}
	dlgRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/dialogs?limit=30", aliceTok, nil)
	if strings.Contains(dlgRec.Body.String(), "secret draft") {
		t.Fatalf("expected draft_text stripped from dialogs when allow_cloud_drafts=false: %s", dlgRec.Body.String())
	}

	// 5. allow_channel_comments=false gates comments endpoints and v34 linked_discussion_group_id
	ch := &models.Group{GroupID: "ch_r27_cmt", Name: "News", OwnerUID: alice.UID, Kind: models.GroupKindChannel}
	disc := &models.Group{GroupID: "grp_r27_disc", Name: "Discuss", OwnerUID: alice.UID, Kind: models.GroupKindGroup}
	_ = st.CreateGroup(ctx, ch)
	_ = st.AddGroupMembers(ctx, ch.GroupID, []string{alice.UID, bob.UID})
	_ = st.CreateGroup(ctx, disc)
	_ = st.AddGroupMembers(ctx, disc.GroupID, []string{alice.UID, bob.UID})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "post_r27_1", ChannelID: ch.GroupID, ChannelType: 2, FromUID: alice.UID,
		MsgType: 1, PayloadJSON: `{"type":1,"text":"Announcement"}`, CreatedAt: time.Now(),
	})
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/channels/"+ch.GroupID+"/posts/post_r27_1/comments", aliceTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 on list comments when allow_channel_comments=false, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/channels/"+ch.GroupID+"/posts/post_r27_1/comments", aliceTok, map[string]any{"text": "hi"}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 on add comment when allow_channel_comments=false, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/groups/"+ch.GroupID+"/v34-settings", aliceTok, map[string]any{
		"linked_discussion_group_id": disc.GroupID,
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 on linking discussion group when allow_channel_comments=false, got %d", c)
	}

	// 6. Defense-in-depth burned media SHA-256 dedup guard on POST /api/v1/media/upload
	jpgBytes := makeRound27JPEGBytes(t, color.RGBA{R: 123, G: 45, B: 67, A: 255})
	up1 := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "once.jpg", "image/jpeg", jpgBytes)
	if up1.Code != http.StatusCreated {
		t.Fatalf("upload 1 failed: %d %s", up1.Code, up1.Body.String())
	}
	var u1 struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(up1.Body.Bytes(), &u1)
	if err := st.MarkTTLMediaBurned(ctx, u1.File.FileID, "msg_burn_1"); err != nil {
		t.Fatalf("MarkTTLMediaBurned: %v", err)
	}
	// Burned file must return 410 Gone
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+u1.File.FileID, aliceTok, nil).Code; c != http.StatusGone {
		t.Fatalf("expected 410 Gone on burned file, got %d", c)
	}
	// Re-uploading identical bytes MUST NOT deduplicate onto burned file_id!
	up2 := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "once_again.jpg", "image/jpeg", jpgBytes)
	if up2.Code != http.StatusCreated {
		t.Fatalf("upload 2 failed: %d %s", up2.Code, up2.Body.String())
	}
	var u2 struct {
		File         models.MediaFile `json:"file"`
		Deduplicated bool             `json:"deduplicated"`
	}
	_ = json.Unmarshal(up2.Body.Bytes(), &u2)
	if u2.Deduplicated || u2.File.FileID == u1.File.FileID {
		t.Fatalf("re-upload after burn MUST NOT reuse burned file_id: u1=%s u2=%+v", u1.File.FileID, u2)
	}
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+u2.File.FileID, aliceTok, nil).Code; c != http.StatusOK {
		t.Fatalf("expected fresh non-deduped file downloadable (200), got %d", c)
	}
}

func TestRound27_API_Iter2_SecurityAndParityRegressions(t *testing.T) {
	ctx := context.Background()
	setLinkPreviewTestClientForTest(nil)
	t.Cleanup(func() { setLinkPreviewTestClientForTest(nil) })

	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. SSRF IPv6 deprecated ::/96, ::ffff:0:0/96, and fec0::/10 blocks + public IPv6 allow
	for _, s := range []string{"::127.0.0.1", "::169.254.169.254", "::ffff:0:127.0.0.1", "fec0::1"} {
		if !isStrictBlockedLinkPreviewIP(net.ParseIP(s)) {
			t.Fatalf("expected SSRF IPv6 %s blocked", s)
		}
	}
	if isStrictBlockedLinkPreviewIP(net.ParseIP("2606:2800:220:1:248:1893:25c8:1946")) {
		t.Fatalf("expected public IPv6 allowed")
	}

	// 2. Private media HMAC signing oracle IDOR blocked (403 on send, zero signed URL minted)
	secretJPG := makeRound27JPEGBytes(t, color.RGBA{R: 210, G: 30, B: 40, A: 255})
	upAlice := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "alice_secret.jpg", "image/jpeg", secretJPG)
	if upAlice.Code != http.StatusCreated {
		t.Fatalf("alice upload failed: %d %s", upAlice.Code, upAlice.Body.String())
	}
	var aliceMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upAlice.Body.Bytes(), &aliceMedia)
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+aliceMedia.File.FileID, bobTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for bob direct access to alice private media, got %d", c)
	}

	// Bob tries to mint an HMAC signed URL via link_preview.image_url or image_file_id -> MUST be 403!
	for _, lp := range []map[string]any{
		{"url": "https://example.test", "title": "Oracle1", "image_url": "/api/v1/media/" + aliceMedia.File.FileID},
		{"url": "https://example.test", "title": "Oracle2", "image_file_id": aliceMedia.File.FileID},
		{"url": "https://example.test", "title": "Oracle3", "image_url": "/api/v1/media/" + aliceMedia.File.FileID, "image_file_id": aliceMedia.File.FileID},
	} {
		rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
			"channel_id":   bob.UID,
			"channel_type": 1,
			"payload": map[string]any{
				"type":         1,
				"text":         "oracle probe",
				"link_preview": lp,
			},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 blocking link_preview private media IDOR (%+v), got %d %s", lp, rec.Code, rec.Body.String())
		}
	}
	// Defense-in-depth: signLinkPreviewImageInMap MUST strip non-webpage_thumb and NEVER mint a sig
	forgedLP := map[string]any{
		"url":           "https://example.test",
		"image_url":     "/api/v1/media/" + aliceMedia.File.FileID,
		"image_file_id": aliceMedia.File.FileID,
	}
	srv.signLinkPreviewImageInMap(ctx, forgedLP)
	if _, hasURL := forgedLP["image_url"]; hasURL {
		t.Fatalf("signLinkPreviewImageInMap must strip non-webpage_thumb image_url, got %+v", forgedLP)
	}
	if _, hasFID := forgedLP["image_file_id"]; hasFID {
		t.Fatalf("signLinkPreviewImageInMap must strip non-webpage_thumb image_file_id, got %+v", forgedLP)
	}

	// 3. Production CDN-prefixed PublicAPIURL round-trip + strict HTML Content-Type check
	srv.cfg.PublicAPIURL = "https://cdn.example.test"
	ogJPG := makeRound27JPEGBytes(t, color.RGBA{R: 10, G: 140, B: 230, A: 255})
	ogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><head><meta property="og:title" content="CDN Preview"><meta property="og:image" content="/og.jpg"></head></html>`)
		case "/og.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(ogJPG)
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("not html"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ogSrv.Close()
	setLinkPreviewTestClientForTest(ogSrv.Client())

	// Non-HTML binary Content-Type must be rejected (502)
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/links/preview?url="+url.QueryEscape(ogSrv.URL+"/bin"), aliceTok, nil).Code; c != http.StatusBadGateway {
		t.Fatalf("expected 502 for non-HTML preview content type, got %d", c)
	}

	prevRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/links/preview?url="+url.QueryEscape(ogSrv.URL+"/ok"), aliceTok, nil)
	if prevRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/links/preview failed: %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevBody struct {
		Preview map[string]any `json:"preview"`
	}
	_ = json.Unmarshal(prevRec.Body.Bytes(), &prevBody)
	cdnImgURL, _ := prevBody.Preview["image_url"].(string)
	if !strings.HasPrefix(cdnImgURL, "https://cdn.example.test/api/v1/media/wpt_") || !strings.Contains(cdnImgURL, "sig=") {
		t.Fatalf("expected CDN-prefixed signed wpt_ URL, got %q", cdnImgURL)
	}
	wptFID, _ := extractSignedPathMediaFileID(cdnImgURL)
	wptMF, _ := st.GetMediaFile(ctx, wptFID)
	if wptMF == nil || wptMF.SHA256 != "" || wptMF.Kind != "webpage_thumb" {
		t.Fatalf("expected cached webpage_thumb with empty SHA256, got %+v", wptMF)
	}
	// Send message echoing CDN-prefixed preview -> MUST preserve & re-sign in history!
	sendCDN := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type":         1,
			"text":         "Look at " + ogSrv.URL + "/ok",
			"link_preview": prevBody.Preview,
		},
	})
	if sendCDN.Code != http.StatusOK {
		t.Fatalf("send with CDN-prefixed link_preview failed: %d %s", sendCDN.Code, sendCDN.Body.String())
	}
	// Reject CDN-prefixed private media IDOR too!
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type": 1, "text": "cdn oracle",
			"link_preview": map[string]any{
				"url":       "https://example.test",
				"image_url": "https://cdn.example.test/api/v1/media/" + aliceMedia.File.FileID + "/orig",
			},
		},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for CDN-prefixed private media in link_preview, got %d", c)
	}
	histCDN := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+bob.UID+"&channel_type=1&limit=10", aliceTok, nil)
	if histCDN.Code != http.StatusOK || !strings.Contains(histCDN.Body.String(), "https://cdn.example.test/api/v1/media/"+wptFID) {
		t.Fatalf("expected history to preserve and re-sign CDN wpt_ URL, got %d %s", histCDN.Code, histCDN.Body.String())
	}
	srv.cfg.PublicAPIURL = ""

	// 4. Location/contact + link_preview smuggling stripped even when allow_link_preview=false
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_location_share": true,
			"allow_contact_share":  true,
			"allow_link_preview":   false,
		},
	})
	locSmug := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{
			"type": 1, "kind": "location",
			"location":     map[string]any{"lat": 31.23, "long": 121.47},
			"link_preview": map[string]any{"url": "https://evil.test", "image_url": "https://tracker.evil.example/pixel.png"},
		},
	})
	if locSmug.Code != http.StatusOK || strings.Contains(locSmug.Body.String(), "link_preview") || strings.Contains(locSmug.Body.String(), "tracker.evil.example") {
		t.Fatalf("expected location payload to strip link_preview, got %d %s", locSmug.Code, locSmug.Body.String())
	}
	ctSmug := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{
			"type": 1, "kind": "contact",
			"contact":      map[string]any{"first_name": "Bob", "phone_number": "+8613800138000"},
			"link_preview": map[string]any{"url": "https://evil.test", "image_url": "/api/v1/media/" + aliceMedia.File.FileID},
		},
	})
	if ctSmug.Code != http.StatusOK || strings.Contains(ctSmug.Body.String(), "link_preview") || strings.Contains(ctSmug.Body.String(), aliceMedia.File.FileID) {
		t.Fatalf("expected contact payload to strip link_preview, got %d %s", ctSmug.Code, ctSmug.Body.String())
	}
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_link_preview": true},
	})

	// 5. Mini App start_param newline injection rejected on REST /launch, stripped in BuildMiniAppInitData, and 200-rune UTF-8 truncated cleanly
	app := &models.MiniApp{
		Slug: "r27_iter2_rest", Title: "Iter2 REST App", ShortName: "i2r", BotUsername: "i2r_bot",
		URL: "https://mini.example.test/app", Enabled: true, Visibility: "all",
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}
	badLaunch := doReq(t, srv.Handler(), http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/launch?start_param=ok%%0At_role%%3Dsuper_admin", app.ID), aliceTok, nil)
	if badLaunch.Code != http.StatusBadRequest || !strings.Contains(badLaunch.Body.String(), "INVALID_START_PARAM") {
		t.Fatalf("expected 400 INVALID_START_PARAM on newline start_param, got %d %s", badLaunch.Code, badLaunch.Body.String())
	}
	directInit, okInit := BuildMiniAppInitData(srv.cfg, MiniAppInitDataParams{
		AppID: app.ID, TGUserID: 100001, FirstName: "Alice", Username: "r6_alice",
		StartParam: "ok\nt_role=super_admin\r\nuser=evil",
	})
	if !okInit {
		t.Fatalf("BuildMiniAppInitData failed")
	}
	directURL := AppendMiniAppWebAppDataFragment("https://mini.example.test/app", directInit, "web")
	directVals := verifyRESTInitDataHMAC(t, ResolveMiniAppSigningSecret(srv.cfg), app.ID, directURL, directInit)
	if directVals.Get("t_role") != "" || strings.ContainsAny(directVals.Get("start_param"), "\r\n") {
		t.Fatalf("expected control chars stripped and zero injected keys, got %v", directVals)
	}
	longCN := strings.Repeat("测", 200)
	cnLaunch := doReq(t, srv.Handler(), http.MethodGet, fmt.Sprintf("/api/v1/mini-apps/%d/launch?start_param=%s", app.ID, url.QueryEscape(longCN)), aliceTok, nil)
	if cnLaunch.Code != http.StatusOK {
		t.Fatalf("launch with 200 Chinese runes failed: %d %s", cnLaunch.Code, cnLaunch.Body.String())
	}
	var cnBody struct {
		URL      string `json:"url"`
		InitData string `json:"init_data"`
	}
	_ = json.Unmarshal(cnLaunch.Body.Bytes(), &cnBody)
	cnVals := verifyRESTInitDataHMAC(t, ResolveMiniAppSigningSecret(srv.cfg), app.ID, cnBody.URL, cnBody.InitData)
	gotCNSP := cnVals.Get("start_param")
	if len(gotCNSP) == 0 || len(gotCNSP) > 512 || !utf8.ValidString(gotCNSP) {
		t.Fatalf("expected valid UTF-8 truncated start_param <=512B, got len=%d valid=%v", len(gotCNSP), utf8.ValidString(gotCNSP))
	}

	// 6. Active unburned ttl_media_file: rejected (403) on REST edit & skipped on upload dedup; burned voice transcription -> 410 Gone
	ttlJPG := makeRound27JPEGBytes(t, color.RGBA{R: 77, G: 88, B: 99, A: 255})
	upTTL := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "active_ttl.jpg", "image/jpeg", ttlJPG)
	if upTTL.Code != http.StatusCreated {
		t.Fatalf("upload active TTL failed: %d", upTTL.Code)
	}
	var ttlFile struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upTTL.Body.Bytes(), &ttlFile)
	_ = st.SetSystemKV(ctx, "ttl_media_file:"+ttlFile.File.FileID, alice.UID)

	// Re-upload identical bytes MUST NOT deduplicate onto active TTL file_id
	upTTLDup := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "active_ttl_dup.jpg", "image/jpeg", ttlJPG)
	var ttlDup struct {
		File         models.MediaFile `json:"file"`
		Deduplicated bool             `json:"deduplicated"`
	}
	_ = json.Unmarshal(upTTLDup.Body.Bytes(), &ttlDup)
	if ttlDup.Deduplicated || ttlDup.File.FileID == ttlFile.File.FileID {
		t.Fatalf("active unburned ttl_media_file MUST NOT dedup: orig=%s dup=%+v", ttlFile.File.FileID, ttlDup)
	}
	// Editing a message to attach active unburned ttl_media_file MUST return 403
	baseMsg := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "payload": map[string]any{"type": 1, "text": "to edit"},
	})
	var baseSent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(baseMsg.Body.Bytes(), &baseSent)
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": baseSent.Message.MessageID, "new_text": "reuse ttl",
		"file_id": ttlFile.File.FileID, "msg_type": 2,
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 rejecting active unburned ttl_media_file on edit, got %d", c)
	}

	// 7. Parameterized video/mp4 & video/webm MIME preserved in TranscribeAudio & TranscribeMessageByID + burned voice -> 410 Gone
	var mimeMu sync.Mutex
	var gotMimes []string
	geminiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if contents, ok := body["contents"].([]any); ok && len(contents) > 0 {
			if c0, ok := contents[0].(map[string]any); ok {
				if parts, ok := c0["parts"].([]any); ok && len(parts) > 0 {
					if p0, ok := parts[0].(map[string]any); ok {
						if inline, ok := p0["inline_data"].(map[string]any); ok {
							if mt, ok := inline["mime_type"].(string); ok {
								mimeMu.Lock()
								gotMimes = append(gotMimes, mt)
								mimeMu.Unlock()
							}
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"param mime ok"}]}}]}`)
	}))
	defer geminiMock.Close()
	srv.allowLocalProxyTargetsForTest.Store(true)
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"translate_api_url": geminiMock.URL + "/v1beta/models/gemini-2.0-flash:generateContent",
		"translate_api_key": "AIzaSyMockR27UnitTestKey",
		"features":          map[string]any{"allow_voice_transcription": true},
	})
	paramCases := []struct {
		in   string
		want string
	}{
		{"video/mp4; codecs=avc1.42E01E, mp4a.40.2", "video/mp4"},
		{"video/webm; codecs=vp9,opus", "video/webm"},
	}
	for i, tc := range paramCases {
		if txt, err := srv.TranscribeAudio(ctx, []byte("bytes"), tc.in); err != nil || txt != "param mime ok" {
			t.Fatalf("TranscribeAudio(%s) failed: txt=%q err=%v", tc.in, txt, err)
		}
		mimeMu.Lock()
		last := gotMimes[len(gotMimes)-1]
		mimeMu.Unlock()
		if last != tc.want {
			t.Fatalf("TranscribeAudio(%s) sent mime %q, want %q", tc.in, last, tc.want)
		}
		fid := fmt.Sprintf("f_param_mime_%d", i)
		relKey := fmt.Sprintf("trans/%s.bin", fid)
		fullPath := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(relKey))
		_ = os.MkdirAll(filepath.Dir(fullPath), 0o755)
		_ = os.WriteFile(fullPath, []byte("media-bytes"), 0o644)
		_ = st.SaveMediaFile(ctx, &models.MediaFile{
			FileID: fid, UploaderUID: alice.UID, Kind: "video_note", FileName: fid + ".bin",
			MimeType: tc.in, SizeBytes: 11, StorageKey: relKey, CreatedAt: time.Now(),
		})
		mid := fmt.Sprintf("msg_param_mime_%d", i)
		pBytes, _ := json.Marshal(map[string]any{"type": models.MsgTypeVideoNote, "file_id": fid})
		_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: mid, ChannelID: auditChannelKey(alice.UID, bob.UID, 1), ChannelType: 1, FromUID: alice.UID,
			MsgType: models.MsgTypeVideoNote, PayloadJSON: string(pBytes), CreatedAt: time.Now(),
		})
		if txt, _, err := srv.TranscribeMessageByID(ctx, mid); err != nil || txt != "param mime ok" {
			t.Fatalf("TranscribeMessageByID(%s) failed: txt=%q err=%v", tc.in, txt, err)
		}
		mimeMu.Lock()
		last2 := gotMimes[len(gotMimes)-1]
		mimeMu.Unlock()
		if last2 != tc.want {
			t.Fatalf("TranscribeMessageByID(%s) sent mime %q, want %q", tc.in, last2, tc.want)
		}
	}
	// Burned voice message (even with cached transcription!) MUST return 410 Gone
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_burned_voice_i2", UploaderUID: alice.UID, Kind: "voice",
		FileName: "v.ogg", MimeType: "audio/ogg", SizeBytes: 10, StorageKey: "trans/burned.ogg", CreatedAt: time.Now(),
	})
	burnedPayload, _ := json.Marshal(map[string]any{
		"type": models.MsgTypeVoice, "file_id": "f_burned_voice_i2", "transcription": "secret cached text",
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_burned_voice_i2", ChannelID: auditChannelKey(alice.UID, bob.UID, 1), ChannelType: 1,
		FromUID: alice.UID, MsgType: models.MsgTypeVoice, PayloadJSON: string(burnedPayload), CreatedAt: time.Now(),
	})
	_ = st.MarkTTLMediaBurned(ctx, "f_burned_voice_i2", "msg_burned_voice_i2")
	burnRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/msg_burned_voice_i2/transcribe", bobTok, nil)
	if burnRec.Code != http.StatusGone || strings.Contains(burnRec.Body.String(), "secret cached text") {
		t.Fatalf("expected 410 Gone with zero leaked text on burned voice transcribe, got %d %s", burnRec.Code, burnRec.Body.String())
	}

	// 8. sch_/sched_ prefix resolution, already-sent PATCH rejection, allow_message_edit=false & mute enforcement
	future1 := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	future2 := time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339)
	schRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "send_at": future1,
		"payload": map[string]any{"type": 1, "text": "sched initial"},
	})
	var schCreated struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(schRec.Body.Bytes(), &schCreated)
	bareSch := strings.TrimPrefix(schCreated.Scheduled.ID, "sch_")
	// Create an MTProto-prefixed scheduled message ("sched_...") too
	mtSchedID := "sched_mtproto_i2"
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: mtSchedID, OwnerUID: alice.UID, ChannelID: bob.UID, ChannelType: 1,
		PayloadJSON: `{"type":1,"text":"mt sched"}`, SendAt: time.Now().UTC().Add(2 * time.Hour),
		Status: "pending", CreatedAt: time.Now(),
	})
	for _, variantID := range []string{bareSch, "sched_" + schCreated.Scheduled.ID, "sched_" + mtSchedID} {
		ed := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
			"scheduled_id": variantID, "new_text": "edited-" + variantID,
		})
		if ed.Code != http.StatusOK {
			t.Fatalf("scheduled edit failed for variant %q: %d %s", variantID, ed.Code, ed.Body.String())
		}
	}
	// Time-only PATCH with wrapped ID succeeds for owner, 403 for Bob
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/sched_"+schCreated.Scheduled.ID, aliceTok, map[string]any{"send_at": future2}).Code; c != http.StatusOK {
		t.Fatalf("expected 200 on wrapped time-only PATCH, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+schCreated.Scheduled.ID, bobTok, map[string]any{"send_at": future2}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for bob time-only PATCH, got %d", c)
	}
	// allow_message_edit=false blocks PATCH with payload
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_message_edit": false},
	})
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+schCreated.Scheduled.ID, aliceTok, map[string]any{
		"payload": map[string]any{"type": 1, "text": "blocked by flag"},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 on PATCH scheduled payload when allow_message_edit=false, got %d", c)
	}
	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{"allow_message_edit": true},
	})
	// Globally muted user blocked on PATCH scheduled
	muteUntil := time.Now().UTC().Add(time.Hour)
	_, _ = st.BatchSetUserMute(ctx, []string{alice.UID}, &muteUntil, "test mute")
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+schCreated.Scheduled.ID, aliceTok, map[string]any{"send_at": future2}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for muted user on PATCH scheduled, got %d", c)
	}
	_, _ = st.BatchSetUserMute(ctx, []string{alice.UID}, nil, "")
	// Already-sent scheduled message MUST reject PATCH time-only with 400!
	_ = st.MarkScheduledMessageResult(ctx, schCreated.Scheduled.ID, "sent", "")
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+schCreated.Scheduled.ID, aliceTok, map[string]any{"send_at": future2}).Code; c != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting PATCH on already-sent scheduled message, got %d", c)
	}

	// 9. Stale media keys cleared on replacement media edit + Text->Image replacement recipient JWT download (200 OK)
	stalePayload, _ := json.Marshal(map[string]any{
		"type": models.MsgTypeVideoNote, "text": "old round video",
		"thumb_url": "/api/v1/media/old", "preview_url": "/api/v1/media/old",
		"display_url": "/api/v1/media/old", "poster_url": "/api/v1/media/old",
		"thumb_data_uri": "data:image/png;base64,AAA", "width": 400, "height": 400,
		"duration_ms": 9000, "waveform": []int{1, 2, 3}, "is_round": true,
		"link_preview": map[string]any{"url": "https://old.test", "title": "Old"},
		"geo":          map[string]any{"lat": 1, "long": 2}, "has_spoiler": true, "spoiler": true,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_stale_edit_i2", ChannelID: auditChannelKey(alice.UID, bob.UID, 1), ChannelType: 1,
		FromUID: alice.UID, MsgType: models.MsgTypeVideoNote, PayloadJSON: string(stalePayload),
		LinkPreviewJSON: `{"url":"https://old.test","title":"Old"}`, CreatedAt: time.Now(),
	})
	upDoc := doRound27MediaUpload(t, srv.Handler(), aliceTok, "file", "clean.pdf", "application/pdf", []byte("%PDF-1.4 clean doc"))
	var docRes struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upDoc.Body.Bytes(), &docRes)
	edClean := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": "msg_stale_edit_i2", "new_text": "now a file",
		"file_id": docRes.File.FileID, "msg_type": models.MsgTypeFile, "mime_type": "application/pdf",
	})
	if edClean.Code != http.StatusOK {
		t.Fatalf("stale media replace edit failed: %d %s", edClean.Code, edClean.Body.String())
	}
	afterStale, _ := st.GetAuditMessage(ctx, "msg_stale_edit_i2")
	var afterPM map[string]any
	_ = json.Unmarshal([]byte(afterStale.PayloadJSON), &afterPM)
	for _, k := range []string{"thumb_url", "preview_url", "display_url", "poster_url", "thumb_data_uri", "width", "height", "duration_ms", "waveform", "is_round", "link_preview", "geo", "has_spoiler", "spoiler"} {
		if _, exists := afterPM[k]; exists {
			t.Fatalf("expected stale key %q cleared after replacement edit, payload=%s", k, afterStale.PayloadJSON)
		}
	}
	if afterPM["no_webpage"] != true {
		t.Fatalf("expected no_webpage=true after media replacement edit, payload=%s", afterStale.PayloadJSON)
	}
	// History hydration must also zero out stale LinkPreviewJSON
	hStale := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+bob.UID+"&channel_type=1&limit=20", aliceTok, nil)
	var hStaleBody struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(hStale.Body.Bytes(), &hStaleBody)
	for _, m := range hStaleBody.Messages {
		if m.MessageID == "msg_stale_edit_i2" && strings.TrimSpace(m.LinkPreviewJSON) != "" {
			t.Fatalf("expected hydrated LinkPreviewJSON==\"\" after media replacement, got %q", m.LinkPreviewJSON)
		}
	}

	// Text -> Image replacement edit: recipient Alice downloads Bob's replacement image with Alice's JWT ONLY -> 200 OK!
	bobJPG := makeRound27JPEGBytes(t, color.RGBA{R: 50, G: 200, B: 110, A: 255})
	upBob := doRound27MediaUpload(t, srv.Handler(), bobTok, "image", "bob_replace.jpg", "image/jpeg", bobJPG)
	var bobImg struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upBob.Body.Bytes(), &bobImg)
	bobTxtRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": alice.UID, "channel_type": 1, "payload": map[string]any{"type": 1, "text": "hello alice"},
	})
	var bobTxt struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(bobTxtRec.Body.Bytes(), &bobTxt)
	edT2I := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
		"message_id": bobTxt.Message.MessageID, "new_text": "upgraded to photo",
		"file_id": bobImg.File.FileID, "msg_type": models.MsgTypeImage,
	})
	if edT2I.Code != http.StatusOK {
		t.Fatalf("Text->Image edit failed: %d %s", edT2I.Code, edT2I.Body.String())
	}
	dlAlice := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+bobImg.File.FileID, aliceTok, nil)
	if dlAlice.Code != http.StatusOK || !bytes.Equal(dlAlice.Body.Bytes(), bobJPG) {
		t.Fatalf("expected recipient Alice JWT download 200 OK after Text->Image edit, got %d len=%d", dlAlice.Code, dlAlice.Body.Len())
	}

	// 10. handleUpsertChannelPref {"mute_until": 0} unmute symmetry
	futureUnix := time.Now().UTC().Add(time.Hour).Unix()
	m1 := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "mute_until": futureUnix,
	})
	if m1.Code != http.StatusOK || !strings.Contains(m1.Body.String(), `"is_muted":true`) {
		t.Fatalf("expected timed mute_until to set is_muted=true, got %d %s", m1.Code, m1.Body.String())
	}
	m2 := doReq(t, srv.Handler(), http.MethodPut, "/api/v1/channels/prefs", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "mute_until": 0,
	})
	if m2.Code != http.StatusOK || !strings.Contains(m2.Body.String(), `"is_muted":false`) {
		t.Fatalf("expected mute_until=0 without is_muted to symmetrically unmute (is_muted=false), got %d %s", m2.Code, m2.Body.String())
	}
}

func TestRound27_API_Iter3_PolishSecurityRegressions(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// Register third user Charlie (friend with Bob only, NOT Alice)
	charlie := &models.User{
		UID:      "u_r27_charlie_i3",
		Username: "r27_charlie_i3",
		Nickname: "查理",
		Phone:    "13800138009",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, charlie); err != nil {
		t.Fatalf("CreateUser charlie: %v", err)
	}
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_charlie_i3", UID: charlie.UID, Platform: "web", DeviceName: "CharlieTest", LastActiveAt: time.Now()})
	charlieTok, _ := srv.signJWTWithSession(charlie, "sess_charlie_i3")
	_ = st.AddFriend(ctx, bob.UID, charlie.UID, "")
	_ = st.AddFriend(ctx, charlie.UID, bob.UID, "")

	_ = doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{
		"features": map[string]any{
			"allow_auto_delete":        true,
			"allow_scheduled_messages": true,
			"allow_message_edit":       true,
			"allow_send_image":         true,
			"allow_send_video":         true,
			"allow_video_notes":        true,
			"allow_send_file":          true,
		},
	})

	// 1. Forged {"type":1,"edited_msg_type":2,"file_id":...} stripped on POST /messages/send & POST /scheduled
	forgedJPG := makeRound27JPEGBytes(t, color.RGBA{R: 180, G: 40, B: 200, A: 255})
	upForged := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "forged_emt.jpg", "image/jpeg", forgedJPG)
	if upForged.Code != http.StatusCreated {
		t.Fatalf("upload forged_emt failed: %d %s", upForged.Code, upForged.Body.String())
	}
	var forgedMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upForged.Body.Bytes(), &forgedMedia)

	sendForged := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type":            models.MsgTypeText,
			"text":            `plain text mentioning "edited_msg_type"`,
			"edited_msg_type": models.MsgTypeImage,
			"file_id":         forgedMedia.File.FileID,
			"url":             "/api/v1/media/" + forgedMedia.File.FileID,
		},
	})
	if sendForged.Code != http.StatusOK {
		t.Fatalf("send forged text failed: %d %s", sendForged.Code, sendForged.Body.String())
	}
	var forgedSent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendForged.Body.Bytes(), &forgedSent)
	storedForged, _ := st.GetAuditMessage(ctx, forgedSent.Message.MessageID)
	var forgedPM map[string]any
	_ = json.Unmarshal([]byte(storedForged.PayloadJSON), &forgedPM)
	if _, hasEMT := forgedPM["edited_msg_type"]; hasEMT {
		t.Fatalf("expected forged edited_msg_type stripped from stored payload, got %s", storedForged.PayloadJSON)
	}
	if okAcc, _ := st.CanUserAccessMediaFile(ctx, bob.UID, forgedMedia.File.FileID); okAcc {
		t.Fatalf("expected CanUserAccessMediaFile=false for forged text message mentioning edited_msg_type")
	}
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+forgedMedia.File.FileID, bobTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for bob downloading forged text-smuggled media, got %d", c)
	}

	futureSend := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	schedForged := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"send_at":      futureSend,
		"payload": map[string]any{
			"type":            models.MsgTypeText,
			"text":            "scheduled forged",
			"edited_msg_type": models.MsgTypeImage,
			"file_id":         forgedMedia.File.FileID,
		},
	})
	if schedForged.Code != http.StatusCreated {
		t.Fatalf("create scheduled forged failed: %d %s", schedForged.Code, schedForged.Body.String())
	}
	var schedForgedBody struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(schedForged.Body.Bytes(), &schedForgedBody)
	var schedForgedPM map[string]any
	_ = json.Unmarshal([]byte(schedForgedBody.Scheduled.PayloadJSON), &schedForgedPM)
	if _, hasEMT := schedForgedPM["edited_msg_type"]; hasEMT {
		t.Fatalf("expected forged edited_msg_type stripped on POST /scheduled, got %s", schedForgedBody.Scheduled.PayloadJSON)
	}

	// 2. Text->Image replacement inside protect_content=true group: IsMediaFileProtectedForUser=true & recipient re-send -> 403
	protGrp := &models.Group{
		GroupID:        "g_r27_prot_i3",
		Name:           "Protected Edit Group",
		Kind:           models.GroupKindGroup,
		OwnerUID:       bob.UID,
		ProtectContent: true,
		MemberUIDs:     []string{bob.UID, alice.UID},
		CreatedAt:      time.Now(),
	}
	if err := st.CreateGroup(ctx, protGrp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	protJPG := makeRound27JPEGBytes(t, color.RGBA{R: 15, G: 115, B: 215, A: 255})
	upProt := doRound27MediaUpload(t, srv.Handler(), bobTok, "image", "prot_edit.jpg", "image/jpeg", protJPG)
	if upProt.Code != http.StatusCreated {
		t.Fatalf("upload prot_edit failed: %d", upProt.Code)
	}
	var protMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upProt.Body.Bytes(), &protMedia)
	grpTxtRec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": protGrp.GroupID, "channel_type": 2,
		"payload": map[string]any{"type": models.MsgTypeText, "text": "before replace"},
	})
	var grpTxt struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(grpTxtRec.Body.Bytes(), &grpTxt)
	edProt := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", bobTok, map[string]any{
		"message_id": grpTxt.Message.MessageID,
		"new_text":   "confidential replaced image",
		"file_id":    protMedia.File.FileID,
		"msg_type":   models.MsgTypeImage,
	})
	if edProt.Code != http.StatusOK {
		t.Fatalf("protected Text->Image edit failed: %d %s", edProt.Code, edProt.Body.String())
	}
	if prot, err := st.IsMediaFileProtectedForUser(ctx, alice.UID, protMedia.File.FileID); err != nil || !prot {
		t.Fatalf("expected IsMediaFileProtectedForUser=true for Text->Image in protect_content group, got prot=%v err=%v", prot, err)
	}
	// Recipient Alice attempting to re-send/clone Bob's protected Text->Image file into Saved Messages MUST get 403!
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": alice.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": protMedia.File.FileID},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking alice from cloning protect_content Text->Image media, got %d", c)
	}

	// 3. Initial REST view-once send succeeds (200) and binds ttl_media_file:; active TTL forward -> 403; burned -> 410
	voJPG := makeRound27JPEGBytes(t, color.RGBA{R: 250, G: 120, B: 30, A: 255})
	upVO := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "rest_vo.jpg", "image/jpeg", voJPG)
	if upVO.Code != http.StatusCreated {
		t.Fatalf("upload rest_vo failed: %d", upVO.Code)
	}
	var voMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upVO.Body.Bytes(), &voMedia)
	// First-time send by uploader with ttl_seconds > 0 MUST succeed (200 OK) and bind ttl_media_file:<fid>
	sendVO := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"ttl_seconds":  10,
		"payload": map[string]any{
			"type":    models.MsgTypeImage,
			"file_id": voMedia.File.FileID,
			"url":     "/api/v1/media/" + voMedia.File.FileID,
		},
	})
	if sendVO.Code != http.StatusOK {
		t.Fatalf("initial REST view-once send failed: %d %s", sendVO.Code, sendVO.Body.String())
	}
	var voSent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendVO.Body.Bytes(), &voSent)
	if kvVal, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+voMedia.File.FileID); kvErr != nil || strings.TrimSpace(kvVal) == "" {
		t.Fatalf("expected ttl_media_file KV bound on REST view-once send, got val=%q err=%v", kvVal, kvErr)
	}
	// Recipient Bob attempting to forward active unburned view-once photo to Charlie via /messages/send -> 403
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": charlie.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": voMedia.File.FileID, "text": "leak to charlie"},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking active view-once forward via /messages/send, got %d", c)
	}
	// Recipient Bob attempting to forward active unburned view-once photo via /scheduled -> 403
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", bobTok, map[string]any{
		"channel_id": charlie.UID, "channel_type": 1, "send_at": futureSend,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": voMedia.File.FileID},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking active view-once forward via /scheduled, got %d", c)
	}
	// Charlie still cannot download Alice's view-once photo
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+voMedia.File.FileID, charlieTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for charlie downloading view-once photo, got %d", c)
	}
	// After burn, /messages/send & /scheduled MUST return 410 Gone
	_ = st.MarkTTLMediaBurned(ctx, voMedia.File.FileID, voSent.Message.MessageID)
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": charlie.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": voMedia.File.FileID},
	}).Code; c != http.StatusGone {
		t.Fatalf("expected 410 Gone on burned view-once /messages/send, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "send_at": futureSend,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": voMedia.File.FileID},
	}).Code; c != http.StatusGone {
		t.Fatalf("expected 410 Gone on burned view-once /scheduled, got %d", c)
	}

	// 4. VideoNote (is_round, round_message, transcription + extra media keys) -> PDF replacement clears ALL stale keys
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_vn_i3", UploaderUID: alice.UID, Kind: "video_note",
		FileName: "round.mp4", MimeType: "video/mp4", SizeBytes: 128, StorageKey: "blobs/vn_i3.mp4", CreatedAt: time.Now(),
	})
	vnSend := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "is_round": true,
		"payload": map[string]any{
			"type":              models.MsgTypeVideoNote,
			"file_id":           "f_vn_i3",
			"transcription":     "old circular video transcript",
			"media_url":         "/api/v1/media/f_vn_i3",
			"media_file_id":     "f_vn_i3",
			"thumb_file_id":     "f_vn_i3",
			"video_file_id":     "f_vn_i3",
			"gif_id":            "old_gif_ref",
			"db_sticker_doc_id": 777,
			"is_tgs":            true,
		},
	})
	if vnSend.Code != http.StatusOK {
		t.Fatalf("send video note failed: %d %s", vnSend.Code, vnSend.Body.String())
	}
	var vnMsg struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(vnSend.Body.Bytes(), &vnMsg)
	upPDF := doRound27MediaUpload(t, srv.Handler(), aliceTok, "file", "replaced_i3.pdf", "application/pdf", []byte("%PDF-1.4 clean pdf"))
	var pdfMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upPDF.Body.Bytes(), &pdfMedia)
	edVN := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": vnMsg.Message.MessageID,
		"new_text":   "now pdf",
		"file_id":    pdfMedia.File.FileID,
		"msg_type":   models.MsgTypeFile,
		"mime_type":  "application/pdf",
	})
	if edVN.Code != http.StatusOK {
		t.Fatalf("VideoNote->PDF edit failed: %d %s", edVN.Code, edVN.Body.String())
	}
	vnAfter, _ := st.GetAuditMessage(ctx, vnMsg.Message.MessageID)
	var vnAfterPM map[string]any
	_ = json.Unmarshal([]byte(vnAfter.PayloadJSON), &vnAfterPM)
	for _, k := range []string{"is_round", "round_message", "transcription", "media_url", "media_file_id", "thumb_file_id", "video_file_id", "gif_id", "db_sticker_doc_id", "is_tgs"} {
		if _, exists := vnAfterPM[k]; exists {
			t.Fatalf("expected stale key %q cleared after VideoNote->PDF edit, payload=%s", k, vnAfter.PayloadJSON)
		}
	}

	// 5. Defense-in-depth: hydrateAuditMessageMediaOnly scrubs cached transcription & media keys on ttl_read=true rows
	leakedBurned, _ := json.Marshal(map[string]any{
		"type":          models.MsgTypeVoice,
		"ttl_seconds":   10,
		"ttl_read":      true,
		"transcription": "BURN_HISTORY_SECRET_7744",
		"url":           "/api/v1/media/f_burned_old",
		"file_id":       "f_burned_old",
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_burned_hist_scrub_i3",
		ChannelID:   auditChannelKey(alice.UID, bob.UID, 1),
		ChannelType: 1,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: string(leakedBurned),
		CreatedAt:   time.Now(),
	})
	hBurn := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+alice.UID+"&channel_type=1&limit=20", bobTok, nil)
	if hBurn.Code != http.StatusOK {
		t.Fatalf("history failed: %d %s", hBurn.Code, hBurn.Body.String())
	}
	if strings.Contains(hBurn.Body.String(), "BURN_HISTORY_SECRET_7744") || strings.Contains(hBurn.Body.String(), "f_burned_old") {
		t.Fatalf("expected burned ttl_read transcription & media keys scrubbed from REST history, got %s", hBurn.Body.String())
	}
}

func TestRound27_API_Iter4_ScheduledTTLStoriesAndP2Regressions(t *testing.T) {
	ctx := context.Background()
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	alice, _ := st.GetUserByUsername(ctx, "r6_alice")
	bob, _ := st.GetUserByUsername(ctx, "r6_bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	charlie := &models.User{
		UID:      "u_r27_charlie_i4",
		Username: "r27_charlie_i4",
		Nickname: "查理I4",
		Phone:    "13800138014",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, charlie); err != nil {
		t.Fatalf("CreateUser charlie: %v", err)
	}
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: "sess_charlie_i4", UID: charlie.UID, Platform: "web", DeviceName: "CharlieI4", LastActiveAt: time.Now()})
	charlieTok, _ := srv.signJWTWithSession(charlie, "sess_charlie_i4")
	_ = st.AddFriend(ctx, bob.UID, charlie.UID, "")
	_ = st.AddFriend(ctx, charlie.UID, bob.UID, "")

	setFeatures := func(m map[string]any) {
		t.Helper()
		rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/settings", adminTok, map[string]any{"features": m})
		if rec.Code != http.StatusOK {
			t.Fatalf("patch admin settings failed: %d %s", rec.Code, rec.Body.String())
		}
	}
	setFeatures(map[string]any{
		"allow_stories":            true,
		"allow_auto_delete":        true,
		"allow_scheduled_messages": true,
		"allow_message_edit":       true,
		"allow_send_image":         true,
		"allow_send_video":         true,
		"allow_video_notes":        true,
		"allow_send_file":          true,
	})

	// 1. [P1-2] REST Stories View-Once Guard: active unburned -> 403 on POST & PATCH, burned -> 410 Gone
	storyVOJPG := makeRound27JPEGBytes(t, color.RGBA{R: 220, G: 60, B: 90, A: 255})
	upStoryVO := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "story_vo_i4.jpg", "image/jpeg", storyVOJPG)
	if upStoryVO.Code != http.StatusCreated {
		t.Fatalf("upload story_vo_i4 failed: %d %s", upStoryVO.Code, upStoryVO.Body.String())
	}
	var storyVOMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upStoryVO.Body.Bytes(), &storyVOMedia)

	sendStoryVO := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"ttl_seconds":  10,
		"payload": map[string]any{
			"type":    models.MsgTypeImage,
			"file_id": storyVOMedia.File.FileID,
			"url":     "/api/v1/media/" + storyVOMedia.File.FileID,
		},
	})
	if sendStoryVO.Code != http.StatusOK {
		t.Fatalf("send view-once photo to bob failed: %d %s", sendStoryVO.Code, sendStoryVO.Body.String())
	}
	var sentStoryVO struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendStoryVO.Body.Bytes(), &sentStoryVO)

	// Bob tries to publish Alice's active view-once photo as a public Story -> 403
	postStoryLeak := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"media_type":    "photo",
		"media_file_id": storyVOMedia.File.FileID,
		"media_url":     "/api/v1/media/" + storyVOMedia.File.FileID,
		"privacy":       "everybody",
	})
	if postStoryLeak.Code != http.StatusForbidden {
		t.Fatalf("expected 403 blocking POST /api/v1/stories with active view-once file, got %d %s", postStoryLeak.Code, postStoryLeak.Body.String())
	}
	// Bob creates his own legitimate story first, then tries PATCH /api/v1/stories/{id} with Alice's active view-once file -> 403
	bobCleanJPG := makeRound27JPEGBytes(t, color.RGBA{R: 40, G: 180, B: 120, A: 255})
	upBobClean := doRound27MediaUpload(t, srv.Handler(), bobTok, "image", "bob_clean_story.jpg", "image/jpeg", bobCleanJPG)
	if upBobClean.Code != http.StatusCreated {
		t.Fatalf("upload bob_clean_story failed: %d", upBobClean.Code)
	}
	var bobCleanMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upBobClean.Body.Bytes(), &bobCleanMedia)
	bobStoryCreate := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"media_type":    "photo",
		"media_file_id": bobCleanMedia.File.FileID,
		"media_url":     "/api/v1/media/" + bobCleanMedia.File.FileID,
		"privacy":       "everybody",
	})
	if bobStoryCreate.Code != http.StatusCreated {
		t.Fatalf("bob create clean story failed: %d %s", bobStoryCreate.Code, bobStoryCreate.Body.String())
	}
	var createdBobStory struct {
		Story models.UserStory `json:"story"`
	}
	_ = json.Unmarshal(bobStoryCreate.Body.Bytes(), &createdBobStory)
	patchStoryLeak := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/stories/"+createdBobStory.Story.StoryID, bobTok, map[string]any{
		"media_file_id": storyVOMedia.File.FileID,
		"media_url":     "/api/v1/media/" + storyVOMedia.File.FileID,
	})
	if patchStoryLeak.Code != http.StatusForbidden {
		t.Fatalf("expected 403 blocking PATCH /api/v1/stories/{id} with active view-once file, got %d %s", patchStoryLeak.Code, patchStoryLeak.Body.String())
	}
	// Charlie still cannot download Alice's view-once photo
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+storyVOMedia.File.FileID, charlieTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 for charlie downloading view-once photo after blocked story attempts, got %d", c)
	}
	// Post-burn: POST & PATCH /api/v1/stories MUST return 410 Gone (even for uploader Alice)
	_ = st.MarkTTLMediaBurned(ctx, storyVOMedia.File.FileID, sentStoryVO.Message.MessageID)
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_type":    "photo",
		"media_file_id": storyVOMedia.File.FileID,
		"privacy":       "everybody",
	}).Code; c != http.StatusGone {
		t.Fatalf("expected 410 Gone on POST /api/v1/stories for burned view-once file, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/stories/"+createdBobStory.Story.StoryID, bobTok, map[string]any{
		"media_file_id": storyVOMedia.File.FileID,
	}).Code; c != http.StatusGone {
		t.Fatalf("expected 410 Gone on PATCH /api/v1/stories/{id} for burned view-once file, got %d", c)
	}

	// 2. [P1-1] REST Scheduled View-Once Lifecycle: media_ttl gate, sched:<id>:<uid> binding, pending caption edit, DispatchDueScheduled promotion, forward block
	schedVOJPG := makeRound27JPEGBytes(t, color.RGBA{R: 60, G: 90, B: 230, A: 255})
	upSchedVO := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "sched_vo_i4.jpg", "image/jpeg", schedVOJPG)
	if upSchedVO.Code != http.StatusCreated {
		t.Fatalf("upload sched_vo_i4 failed: %d %s", upSchedVO.Code, upSchedVO.Body.String())
	}
	var schedVOMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upSchedVO.Body.Bytes(), &schedVOMedia)

	// Under allow_auto_delete=false, POST /api/v1/scheduled with payload.media_ttl MUST return 403
	setFeatures(map[string]any{"allow_auto_delete": false})
	dueSendAt := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339)
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"send_at":      dueSendAt,
		"payload": map[string]any{
			"type":      models.MsgTypeImage,
			"file_id":   schedVOMedia.File.FileID,
			"media_ttl": 10,
		},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking POST /api/v1/scheduled with payload.media_ttl when allow_auto_delete=false, got %d", c)
	}
	// Re-enable allow_auto_delete=true -> 201 Created and ttl_media_file bound to "sched:<sm.ID>:<alice>"
	setFeatures(map[string]any{"allow_auto_delete": true})
	createSchedVO := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"send_at":      dueSendAt,
		"payload": map[string]any{
			"type":      models.MsgTypeImage,
			"file_id":   schedVOMedia.File.FileID,
			"media_ttl": 10,
			"text":      "initial pending caption",
		},
	})
	if createSchedVO.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/scheduled view-once failed: %d %s", createSchedVO.Code, createSchedVO.Body.String())
	}
	var schedVOResp struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(createSchedVO.Body.Bytes(), &schedVOResp)
	wantPendingKV := "sched:" + schedVOResp.Scheduled.ID + ":" + alice.UID
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+schedVOMedia.File.FileID); kvErr != nil || gotKV != wantPendingKV {
		t.Fatalf("expected pending scheduled KV %q, got %q (err=%v)", wantPendingKV, gotKV, kvErr)
	}
	// While pending, cloning into another message or story MUST be blocked (403)
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": schedVOMedia.File.FileID},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking cloning pending scheduled view-once via /messages/send, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_type": "photo", "media_file_id": schedVOMedia.File.FileID, "privacy": "everybody",
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking pending scheduled view-once via /stories, got %d", c)
	}
	// Editing ONLY the caption of own pending scheduled view-once message via PATCH & /messages/edit MUST succeed (200)
	if rec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/scheduled/"+schedVOResp.Scheduled.ID, aliceTok, map[string]any{
		"payload": map[string]any{"text": "edited pending caption 1"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 editing own pending scheduled view-once caption via PATCH, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"scheduled_id": schedVOResp.Scheduled.ID,
		"new_text":     "edited pending caption 2",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 editing own pending scheduled view-once caption via /messages/edit, got %d %s", rec.Code, rec.Body.String())
	}
	// DispatchDueScheduled MUST succeed (dispatched == 1) and promote ttl_media_file to plain alice.UID
	if n := srv.DispatchDueScheduled(ctx); n != 1 {
		smChk, _ := st.GetScheduledMessage(ctx, schedVOResp.Scheduled.ID)
		t.Fatalf("expected DispatchDueScheduled==1 for REST scheduled view-once, got %d (sm=%+v)", n, smChk)
	}
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+schedVOMedia.File.FileID); kvErr != nil || gotKV != alice.UID {
		t.Fatalf("expected DispatchDueScheduled to promote ttl_media_file to %q, got %q (err=%v)", alice.UID, gotKV, kvErr)
	}
	// Delivered view-once photo MUST NOT be forwardable by Bob to Charlie via /messages/send or /stories
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": charlie.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "file_id": schedVOMedia.File.FileID, "text": "leak"},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking bob forwarding delivered scheduled view-once photo, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/stories", bobTok, map[string]any{
		"media_type": "photo", "media_file_id": schedVOMedia.File.FileID, "privacy": "everybody",
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking bob storying delivered scheduled view-once photo, got %d", c)
	}
	if c := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/media/"+schedVOMedia.File.FileID, charlieTok, nil).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking charlie downloading delivered scheduled view-once photo, got %d", c)
	}

	// Deferred POST /api/v1/messages/send with schedule_date + ttl_seconds also binds sched:<id>:<uid>
	defVOJPG := makeRound27JPEGBytes(t, color.RGBA{R: 130, G: 210, B: 50, A: 255})
	upDefVO := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "deferred_vo_i4.jpg", "image/jpeg", defVOJPG)
	var defVOMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upDefVO.Body.Bytes(), &defVOMedia)
	defResp := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":    bob.UID,
		"channel_type":  1,
		"ttl_seconds":   10,
		"schedule_date": time.Now().Unix() + 3600,
		"payload":       map[string]any{"type": models.MsgTypeImage, "file_id": defVOMedia.File.FileID},
	})
	if defResp.Code != http.StatusOK {
		t.Fatalf("deferred /messages/send view-once failed: %d %s", defResp.Code, defResp.Body.String())
	}
	var defParsed struct {
		Scheduled models.ScheduledMessage `json:"scheduled"`
	}
	_ = json.Unmarshal(defResp.Body.Bytes(), &defParsed)
	wantDefKV := "sched:" + defParsed.Scheduled.ID + ":" + alice.UID
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+defVOMedia.File.FileID); kvErr != nil || gotKV != wantDefKV {
		t.Fatalf("expected deferred /messages/send view-once KV %q, got %q (err=%v)", wantDefKV, gotKV, kvErr)
	}

	// 3. [P2-I3-1] /oss-media/ URL-only view-once send binds ttl_media_file:<file_id>
	ossVOJPG := makeRound27JPEGBytes(t, color.RGBA{R: 255, G: 180, B: 40, A: 255})
	upOSSVO := doRound27MediaUpload(t, srv.Handler(), aliceTok, "image", "oss_vo_i4.jpg", "image/jpeg", ossVOJPG)
	if upOSSVO.Code != http.StatusCreated {
		t.Fatalf("upload oss_vo_i4 failed: %d", upOSSVO.Code)
	}
	var ossVOMedia struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upOSSVO.Body.Bytes(), &ossVOMedia)
	ossMF, _ := st.GetMediaFile(ctx, ossVOMedia.File.FileID)
	if ossMF == nil || strings.TrimSpace(ossMF.StorageKey) == "" {
		t.Fatalf("expected StorageKey on uploaded oss_vo_i4, got %+v", ossMF)
	}
	sendOSSVO := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"ttl_seconds":  10,
		"payload": map[string]any{
			"type": models.MsgTypeImage,
			"url":  "/oss-media/" + ossMF.StorageKey,
		},
	})
	if sendOSSVO.Code != http.StatusOK {
		t.Fatalf("/oss-media/ view-once send failed: %d %s", sendOSSVO.Code, sendOSSVO.Body.String())
	}
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+ossVOMedia.File.FileID); kvErr != nil || gotKV != alice.UID {
		t.Fatalf("expected /oss-media/ view-once send to bind ttl_media_file to %q, got %q (err=%v)", alice.UID, gotKV, kvErr)
	}
	if c := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", bobTok, map[string]any{
		"channel_id": charlie.UID, "channel_type": 1,
		"payload": map[string]any{"type": models.MsgTypeImage, "url": "/oss-media/" + ossMF.StorageKey},
	}).Code; c != http.StatusForbidden {
		t.Fatalf("expected 403 blocking bob forwarding /oss-media/ view-once photo, got %d", c)
	}

	// 4. [P2-I3-3] thumb_path scrubbed in BOTH validateAndApplyReplacementMedia and hydrateAuditMessageMediaOnly
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_tp_src_i4", UploaderUID: alice.UID, Kind: "video_note",
		FileName: "tp_src.mp4", MimeType: "video/mp4", SizeBytes: 64, StorageKey: "blobs/tp_src_i4.mp4", CreatedAt: time.Now(),
	})
	tpSend := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bob.UID, "channel_type": 1, "is_round": true,
		"payload": map[string]any{
			"type":       models.MsgTypeVideoNote,
			"file_id":    "f_tp_src_i4",
			"thumb_path": "thumbs/stale_thumb_path_i4.jpg",
		},
	})
	var tpSent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(tpSend.Body.Bytes(), &tpSent)
	upPDF4 := doRound27MediaUpload(t, srv.Handler(), aliceTok, "file", "clean_i4.pdf", "application/pdf", []byte("%PDF-1.4 iter4"))
	var pdf4 struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(upPDF4.Body.Bytes(), &pdf4)
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
		"message_id": tpSent.Message.MessageID,
		"new_text":   "replaced pdf",
		"file_id":    pdf4.File.FileID,
		"msg_type":   models.MsgTypeFile,
		"mime_type":  "application/pdf",
	}); rec.Code != http.StatusOK {
		t.Fatalf("replacement edit failed: %d %s", rec.Code, rec.Body.String())
	}
	tpAfter, _ := st.GetAuditMessage(ctx, tpSent.Message.MessageID)
	if strings.Contains(tpAfter.PayloadJSON, "thumb_path") || strings.Contains(tpAfter.PayloadJSON, "stale_thumb_path_i4") {
		t.Fatalf("expected thumb_path scrubbed on replacement edit, got %s", tpAfter.PayloadJSON)
	}

	burnedTPPayload, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeImage,
		"ttl_seconds": 10,
		"ttl_read":   true,
		"thumb_path": "thumbs/BURNED_THUMB_PATH_SECRET_I4.jpg",
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_burned_tp_i4",
		ChannelID:   auditChannelKey(alice.UID, bob.UID, 1),
		ChannelType: 1,
		FromUID:     alice.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: string(burnedTPPayload),
		CreatedAt:   time.Now(),
	})
	hTP := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/messages/history?channel_id="+alice.UID+"&channel_type=1&limit=20", bobTok, nil)
	if hTP.Code != http.StatusOK {
		t.Fatalf("history failed: %d %s", hTP.Code, hTP.Body.String())
	}
	if strings.Contains(hTP.Body.String(), "BURNED_THUMB_PATH_SECRET_I4") || strings.Contains(hTP.Body.String(), `"thumb_path"`) {
		t.Fatalf("expected thumb_path scrubbed from burned ttl_read history row, got %s", hTP.Body.String())
	}
}


