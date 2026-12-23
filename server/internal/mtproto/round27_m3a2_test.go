package mtproto

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/color"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func verifyTelegramInitDataHMAC(t *testing.T, baseSecret string, appID int64, launchURL string) url.Values {
	t.Helper()
	u, err := url.Parse(launchURL)
	if err != nil {
		t.Fatalf("parse launch url %q: %v", launchURL, err)
	}
	rawFrag := u.EscapedFragment()
	if rawFrag == "" {
		t.Fatalf("expected #tgWebAppData fragment in %q", launchURL)
	}
	fragVals, err := url.ParseQuery(rawFrag)
	if err != nil {
		t.Fatalf("parse fragment %q: %v", rawFrag, err)
	}
	initData := fragVals.Get("tgWebAppData")
	if initData == "" {
		t.Fatalf("missing tgWebAppData in fragment %q", u.Fragment)
	}
	if fragVals.Get("tgWebAppVersion") != "8.0" {
		t.Fatalf("expected tgWebAppVersion=8.0, got %q", fragVals.Get("tgWebAppVersion"))
	}
	if fragVals.Get("tgWebAppPlatform") == "" {
		t.Fatalf("expected non-empty tgWebAppPlatform in %q", u.Fragment)
	}

	vals, err := url.ParseQuery(initData)
	if err != nil {
		t.Fatalf("parse initData %q: %v", initData, err)
	}
	gotHash := vals.Get("hash")
	if len(gotHash) != 64 {
		t.Fatalf("expected 64-hex hash, got %q", gotHash)
	}

	keys := make([]string, 0, len(vals))
	for k := range vals {
		if k == "hash" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+vals.Get(k))
	}
	dataCheckString := strings.Join(lines, "\n")

	botToken := api.DeriveMiniAppBotToken(baseSecret, appID)
	if strings.Contains(launchURL, botToken) || strings.Contains(launchURL, baseSecret) {
		t.Fatalf("secret or derived bot_token leaked in launch URL: %q", launchURL)
	}

	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	secretKey := secretMAC.Sum(nil)

	hashMAC := hmac.New(sha256.New, secretKey)
	hashMAC.Write([]byte(dataCheckString))
	wantHash := hex.EncodeToString(hashMAC.Sum(nil))
	if gotHash != wantHash {
		t.Fatalf("HMAC mismatch for app %d: got %s, want %s (checkString=%q)", appID, gotHash, wantHash, dataCheckString)
	}
	return vals
}

func TestRound27_M3a2_P0_SRV8_MiniAppInitDataSigning(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	sessAlice, _ := signInTestSession(t, gw, 27001, "test01", "Test123456!")
	sessAdmin, _ := signInTestSession(t, gw, 27002, "admin", "Admin123456!")

	app1 := &models.MiniApp{
		Slug:             "r27_app1",
		Title:            "App One",
		ShortName:        "appone",
		BotUsername:      "r27_app1_bot",
		URL:              "https://mini.example.org/app1",
		OpenMode:         "inline_webview",
		Visibility:       "public",
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		Enabled:          true,
	}
	if err := st.CreateMiniApp(ctx, app1); err != nil {
		t.Fatalf("CreateMiniApp app1: %v", err)
	}
	app2 := &models.MiniApp{
		Slug:             "r27_app2",
		Title:            "App Hash Frag",
		ShortName:        "apptwo",
		BotUsername:      "r27_app2_bot",
		URL:              "https://mini.example.org/app2#/home",
		OpenMode:         "fullscreen",
		Visibility:       "public",
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		Enabled:          true,
	}
	if err := st.CreateMiniApp(ctx, app2); err != nil {
		t.Fatalf("CreateMiniApp app2: %v", err)
	}
	adminApp := &models.MiniApp{
		Slug:             "r27_admin_ops",
		Title:            "Admin Ops",
		ShortName:        "adminops",
		BotUsername:      "r27_admin_ops_bot",
		URL:              "https://mini.example.org/admin",
		OpenMode:         "fullscreen",
		Visibility:       "admin_only",
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		Enabled:          true,
	}
	if err := st.CreateMiniApp(ctx, adminApp); err != nil {
		t.Fatalf("CreateMiniApp adminApp: %v", err)
	}

	bot1ID := miniAppBotID(app1.ID)
	bot1In := &tg.InputUser{UserID: bot1ID, AccessHash: gw.idMap.AccessHash("user", bot1ID)}
	bot2ID := miniAppBotID(app2.ID)
	bot2In := &tg.InputUser{UserID: bot2ID, AccessHash: gw.idMap.AccessHash("user", bot2ID)}
	adminBotID := miniAppBotID(adminApp.ID)
	adminBotIn := &tg.InputUser{UserID: adminBotID, AccessHash: gw.idMap.AccessHash("user", adminBotID)}

	baseSecret := api.ResolveMiniAppSigningSecret(gw.cfg)
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	wantAliceTGID := gw.idMap.UserID(ctx, st, aliceUser.UID)

	// 1. MessagesRequestSimpleWebView
	simpleReq := &tg.MessagesRequestSimpleWebViewRequest{Bot: bot1In, Platform: "android"}
	simpleReq.SetStartParam("ref_simple_42")
	simpleRes, err := callRPC(t, gw, sessAlice, simpleReq)
	if err != nil {
		t.Fatalf("RequestSimpleWebView: %v", err)
	}
	simpleWV := simpleRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(simpleWV.URL, app1.URL+"#tgWebAppData=") {
		t.Fatalf("expected #tgWebAppData prefix, got %q", simpleWV.URL)
	}
	v1 := verifyTelegramInitDataHMAC(t, baseSecret, app1.ID, simpleWV.URL)
	if v1.Get("start_param") != "ref_simple_42" {
		t.Fatalf("expected start_param=ref_simple_42, got %q", v1.Get("start_param"))
	}
	var userObj struct {
		ID              int64  `json:"id"`
		Username        string `json:"username"`
		LanguageCode    string `json:"language_code"`
		AllowsWriteToPM bool   `json:"allows_write_to_pm"`
	}
	if err := json.Unmarshal([]byte(v1.Get("user")), &userObj); err != nil {
		t.Fatalf("unmarshal user json: %v", err)
	}
	if userObj.ID != wantAliceTGID || userObj.Username != "test01" || !userObj.AllowsWriteToPM {
		t.Fatalf("unexpected initData user payload: %+v (want id=%d)", userObj, wantAliceTGID)
	}

	// 2. MessagesRequestWebView (QueryID matches initData query_id)
	wvReq := &tg.MessagesRequestWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: bot1In, Platform: "ios"}
	wvReq.SetStartParam("from_menu")
	wvRes, err := callRPC(t, gw, sessAlice, wvReq)
	if err != nil {
		t.Fatalf("RequestWebView: %v", err)
	}
	wv := wvRes.(*tg.WebViewResultURL)
	if wv.QueryID == 0 {
		t.Fatalf("expected non-zero QueryID")
	}
	v2 := verifyTelegramInitDataHMAC(t, baseSecret, app1.ID, wv.URL)
	if v2.Get("query_id") != strconv.FormatInt(wv.QueryID, 10) {
		t.Fatalf("expected query_id=%d in initData, got %q", wv.QueryID, v2.Get("query_id"))
	}

	// 3. MessagesRequestMainWebView on app2 (existing #/home fragment -> joins with &tgWebAppData=)
	mainRes, err := callRPC(t, gw, sessAlice, &tg.MessagesRequestMainWebViewRequest{
		Peer:     &tg.InputPeerSelf{},
		Bot:      bot2In,
		Platform: "tdesktop",
	})
	if err != nil {
		t.Fatalf("RequestMainWebView: %v", err)
	}
	mainWV := mainRes.(*tg.WebViewResultURL)
	if !strings.HasPrefix(mainWV.URL, "https://mini.example.org/app2#/home&tgWebAppData=") {
		t.Fatalf("expected existing fragment join with &tgWebAppData=, got %q", mainWV.URL)
	}
	v3 := verifyTelegramInitDataHMAC(t, baseSecret, app2.ID, mainWV.URL)
	if v3.Get("hash") == v1.Get("hash") {
		t.Fatalf("distinct apps must produce distinct HMAC hashes")
	}

	// 4. MessagesRequestAppWebView
	appWVReq := &tg.MessagesRequestAppWebViewRequest{
		Peer:     &tg.InputPeerSelf{},
		App:      &tg.InputBotAppID{ID: app1.ID, AccessHash: gw.idMap.AccessHash("bot_app", app1.ID)},
		Platform: "macos",
	}
	appWVReq.SetStartParam("direct_link")
	appWVRes, err := callRPC(t, gw, sessAlice, appWVReq)
	if err != nil {
		t.Fatalf("RequestAppWebView: %v", err)
	}
	v4 := verifyTelegramInitDataHMAC(t, baseSecret, app1.ID, appWVRes.(*tg.WebViewResultURL).URL)
	if v4.Get("start_param") != "direct_link" {
		t.Fatalf("expected start_param=direct_link, got %q", v4.Get("start_param"))
	}

	// 5. admin_only rejected for member, allowed for admin
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesRequestSimpleWebViewRequest{Bot: adminBotIn, Platform: "tdesktop"}); err == nil {
		t.Fatalf("expected admin_only mini app to be rejected for member")
	}
	if adminRes, err := callRPC(t, gw, sessAdmin, &tg.MessagesRequestSimpleWebViewRequest{Bot: adminBotIn, Platform: "tdesktop"}); err != nil {
		t.Fatalf("expected admin to launch admin_only mini app, got %v", err)
	} else {
		verifyTelegramInitDataHMAC(t, baseSecret, adminApp.ID, adminRes.(*tg.WebViewResultURL).URL)
	}

	// 6. allow_mini_apps=false returns 403 MINI_APPS_DISABLED_BY_ADMIN
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowMiniApps = false
	_ = st.UpdateSettings(ctx, sys)
	_, err = callRPC(t, gw, sessAlice, &tg.MessagesRequestSimpleWebViewRequest{Bot: bot1In, Platform: "tdesktop"})
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 403 || rpcErr.Message != "MINI_APPS_DISABLED_BY_ADMIN" {
		t.Fatalf("expected 403 MINI_APPS_DISABLED_BY_ADMIN, got %v", err)
	}
}

func TestRound27_M3a2_P0_SRV8_MiniAppCloudStorageAndSiblingRPCs(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	sessAlice, _ := signInTestSession(t, gw, 27011, "test01", "Test123456!")
	sessBob, _ := signInTestSession(t, gw, 27012, "test02", "Test123456!")

	app1 := &models.MiniApp{
		Slug: "cs_app1", Title: "CS1", ShortName: "cs1", BotUsername: "cs_app1_bot",
		URL: "https://mini.example.org/cs1", Visibility: "public", Enabled: true,
	}
	app2 := &models.MiniApp{
		Slug: "cs_app2", Title: "CS2", ShortName: "cs2", BotUsername: "cs_app2_bot",
		URL: "https://mini.example.org/cs2", Visibility: "public", Enabled: true,
	}
	_ = st.CreateMiniApp(ctx, app1)
	_ = st.CreateMiniApp(ctx, app2)

	bot1In := &tg.InputUser{UserID: miniAppBotID(app1.ID), AccessHash: gw.idMap.AccessHash("user", miniAppBotID(app1.ID))}
	bot2In := &tg.InputUser{UserID: miniAppBotID(app2.ID), AccessHash: gw.idMap.AccessHash("user", miniAppBotID(app2.ID))}

	invokeCS := func(sess *liveSession, bot tg.InputUserClass, method, params string) (*tg.DataJSON, error) {
		res, err := callRPC(t, gw, sess, &tg.BotsInvokeWebViewCustomMethodRequest{
			Bot:          bot,
			CustomMethod: method,
			Params:       tg.DataJSON{Data: params},
		})
		if err != nil {
			return nil, err
		}
		return res.(*tg.DataJSON), nil
	}

	// 1. saveStorageValue / getStorageValues (incl. missing keys) / getStorageKeys / deleteStorageValues
	out, err := invokeCS(sessAlice, bot1In, "saveStorageValue", `{"key":"theme_mode","value":"dark"}`)
	if err != nil || out.Data != "true" {
		t.Fatalf("saveStorageValue failed: out=%+v err=%v", out, err)
	}
	if _, err := invokeCS(sessAlice, bot1In, "saveStorageValue", `{"key":"empty_val","value":""}`); err != nil {
		t.Fatalf("saveStorageValue empty string failed: %v", err)
	}

	got, err := invokeCS(sessAlice, bot1In, "getStorageValues", `{"keys":["theme_mode","empty_val","non_existent"]}`)
	if err != nil {
		t.Fatalf("getStorageValues failed: %v", err)
	}
	var kv map[string]string
	if err := json.Unmarshal([]byte(got.Data), &kv); err != nil {
		t.Fatalf("unmarshal getStorageValues: %v", err)
	}
	if kv["theme_mode"] != "dark" || kv["empty_val"] != "" {
		t.Fatalf("unexpected getStorageValues: %+v", kv)
	}
	if v, exists := kv["non_existent"]; !exists || v != "" {
		t.Fatalf("expected missing key mapped to empty string, got exists=%v val=%q", exists, v)
	}

	// Cross-user isolation (Bob does NOT see Alice's keys) & Cross-app isolation (App2 does NOT see App1's keys)
	bobKeysRes, err := invokeCS(sessBob, bot1In, "getStorageKeys", `{}`)
	if err != nil || bobKeysRes.Data != "[]" {
		t.Fatalf("expected empty keys for bob, got %+v err=%v", bobKeysRes, err)
	}
	app2KeysRes, err := invokeCS(sessAlice, bot2In, "getStorageKeys", `{}`)
	if err != nil || app2KeysRes.Data != "[]" {
		t.Fatalf("expected empty keys for app2, got %+v err=%v", app2KeysRes, err)
	}

	// getStorageKeys & deleteStorageValues
	keysRes, err := invokeCS(sessAlice, bot1In, "getStorageKeys", `{}`)
	if err != nil {
		t.Fatalf("getStorageKeys: %v", err)
	}
	var keys []string
	_ = json.Unmarshal([]byte(keysRes.Data), &keys)
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys, got %v", keys)
	}
	if _, err := invokeCS(sessAlice, bot1In, "deleteStorageValues", `{"keys":["theme_mode"]}`); err != nil {
		t.Fatalf("deleteStorageValues: %v", err)
	}
	// saveStorageValue with null value deletes the key cleanly
	if _, err := invokeCS(sessAlice, bot1In, "saveStorageValue", `{"key":"empty_val","value":null}`); err != nil {
		t.Fatalf("saveStorageValue null delete: %v", err)
	}
	if keysAfter, err := invokeCS(sessAlice, bot1In, "getStorageKeys", `{}`); err != nil || keysAfter.Data != "[]" {
		t.Fatalf("expected [] after deletes, got %+v err=%v", keysAfter, err)
	}

	// Validation & quota enforcement
	if _, err := invokeCS(sessAlice, bot1In, "saveStorageValue", `{"key":"bad key!","value":"x"}`); err == nil {
		t.Fatalf("expected invalid key rejected")
	}
	if _, err := invokeCS(sessAlice, bot1In, "saveStorageValue", fmt.Sprintf(`{"key":"big","value":"%s"}`, strings.Repeat("a", 4097))); err == nil {
		t.Fatalf("expected >4096B value rejected")
	}
	if _, err := invokeCS(sessAlice, bot1In, "unknownMethod", `{}`); err == nil {
		t.Fatalf("expected unknownMethod rejected with CUSTOM_METHOD_INVALID")
	}

	// 1024-key quota enforcement
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	for i := 0; i < 1024; i++ {
		if err := st.MiniAppCloudStorageSet(ctx, aliceUser.UID, app2.ID, fmt.Sprintf("k_%04d", i), "v"); err != nil {
			t.Fatalf("seed key %d failed: %v", i, err)
		}
	}
	_, err = invokeCS(sessAlice, bot2In, "saveStorageValue", `{"key":"k_overflow","value":"x"}`)
	if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "STORAGE_QUOTA_EXCEEDED" {
		t.Fatalf("expected STORAGE_QUOTA_EXCEEDED on 1025th key, got %v", err)
	}

	// 2. messages.sendWebViewData (success + idempotency + >4096B rejection)
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendWebViewDataRequest{
		Bot: bot1In, RandomID: 777001, ButtonText: "Submit Order", Data: `{"item":"coffee"}`,
	}); err != nil {
		t.Fatalf("MessagesSendWebViewData: %v", err)
	}
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendWebViewDataRequest{
		Bot: bot1In, RandomID: 777001, ButtonText: "Submit Order", Data: `{"item":"coffee"}`,
	}); err != nil {
		t.Fatalf("MessagesSendWebViewData idempotent retry: %v", err)
	}
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendWebViewDataRequest{
		Bot: bot1In, RandomID: 777002, ButtonText: "Big", Data: strings.Repeat("x", 4097),
	}); err == nil {
		t.Fatalf("expected >4096B sendWebViewData rejected")
	}

	// 3. messages.getBotCallbackAnswer (auth/channel/msgID checks + miniapp: signed URL)
	sentSelf, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer: &tg.InputPeerSelf{}, Message: "bot menu msg", RandomID: 777010,
	})
	if err != nil {
		t.Fatalf("send self msg: %v", err)
	}
	selfMsg := extractSentMessage(t, sentSelf)
	cbReq := &tg.MessagesGetBotCallbackAnswerRequest{Peer: &tg.InputPeerSelf{}, MsgID: selfMsg.ID}
	cbReq.SetData([]byte(fmt.Sprintf("miniapp:%d", app1.ID)))
	cbRes, err := callRPC(t, gw, sessAlice, cbReq)
	if err != nil {
		t.Fatalf("MessagesGetBotCallbackAnswer(miniapp): %v", err)
	}
	cbAns := cbRes.(*tg.MessagesBotCallbackAnswer)
	if !cbAns.HasURL || !strings.HasPrefix(cbAns.URL, app1.URL+"#tgWebAppData=") {
		t.Fatalf("expected signed miniapp callback URL, got %+v", cbAns)
	}
	verifyTelegramInitDataHMAC(t, api.ResolveMiniAppSigningSecret(gw.cfg), app1.ID, cbAns.URL)

	// Cross-user channel isolation: Bob cannot query Alice's saved message ID
	bobCBReq := &tg.MessagesGetBotCallbackAnswerRequest{Peer: &tg.InputPeerSelf{}, MsgID: selfMsg.ID}
	bobCBReq.SetData([]byte("noop"))
	if _, err := callRPC(t, gw, sessBob, bobCBReq); err == nil {
		t.Fatalf("expected cross-chat callback answer rejected")
	}
	// Unsafe scheme rejected
	badURLReq := &tg.MessagesGetBotCallbackAnswerRequest{Peer: &tg.InputPeerSelf{}, MsgID: selfMsg.ID}
	badURLReq.SetData([]byte("url:javascript:alert(1)"))
	if _, err := callRPC(t, gw, sessAlice, badURLReq); err == nil {
		t.Fatalf("expected javascript: callback URL rejected")
	}

	// 4. messages.prolongWebView, bots.canSendMessage, bots.allowSendMessage, bots.checkDownloadFileParams
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesProlongWebViewRequest{
		Peer: &tg.InputPeerSelf{}, Bot: bot1In, QueryID: 0,
	}); err == nil {
		t.Fatalf("expected QueryID=0 rejected with QUERY_ID_INVALID")
	}
	if pRes, err := callRPC(t, gw, sessAlice, &tg.MessagesProlongWebViewRequest{
		Peer: &tg.InputPeerSelf{}, Bot: bot1In, QueryID: 999123,
	}); err != nil {
		t.Fatalf("MessagesProlongWebView: %v", err)
	} else if _, ok := pRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from prolongWebView, got %T", pRes)
	}

	if can1, err := callRPC(t, gw, sessAlice, &tg.BotsCanSendMessageRequest{Bot: bot1In}); err != nil {
		t.Fatalf("BotsCanSendMessage(initial): %v", err)
	} else if _, ok := can1.(*tg.BoolFalse); !ok {
		t.Fatalf("expected BoolFalse initially, got %T", can1)
	}
	if _, err := callRPC(t, gw, sessAlice, &tg.BotsAllowSendMessageRequest{Bot: bot1In}); err != nil {
		t.Fatalf("BotsAllowSendMessage: %v", err)
	}
	if can2, err := callRPC(t, gw, sessAlice, &tg.BotsCanSendMessageRequest{Bot: bot1In}); err != nil {
		t.Fatalf("BotsCanSendMessage(after allow): %v", err)
	} else if _, ok := can2.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue after allow, got %T", can2)
	}

	if dlOK, err := callRPC(t, gw, sessAlice, &tg.BotsCheckDownloadFileParamsRequest{
		Bot: bot1In, FileName: "report.pdf", URL: "https://cdn.example.org/report.pdf",
	}); err != nil {
		t.Fatalf("BotsCheckDownloadFileParams(valid): %v", err)
	} else if _, ok := dlOK.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue for valid download params, got %T", dlOK)
	}
	if dlBad, err := callRPC(t, gw, sessAlice, &tg.BotsCheckDownloadFileParamsRequest{
		Bot: bot1In, FileName: "../secret.txt", URL: "https://cdn.example.org/x",
	}); err != nil {
		t.Fatalf("BotsCheckDownloadFileParams(traversal): %v", err)
	} else if _, ok := dlBad.(*tg.BoolFalse); !ok {
		t.Fatalf("expected BoolFalse for path traversal filename, got %T", dlBad)
	}

	// Global protect content / media download disabled blocks checkDownloadFileParams
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowMediaDownload = false
	_ = st.UpdateSettings(ctx, sys)
	if dlBlocked, err := callRPC(t, gw, sessAlice, &tg.BotsCheckDownloadFileParamsRequest{
		Bot: bot1In, FileName: "report.pdf", URL: "https://cdn.example.org/report.pdf",
	}); err != nil {
		t.Fatalf("BotsCheckDownloadFileParams(disabled): %v", err)
	} else if _, ok := dlBlocked.(*tg.BoolFalse); !ok {
		t.Fatalf("expected BoolFalse when allow_media_download=false, got %T", dlBlocked)
	}

	// allow_mini_apps=false blocks CloudStorage & sendWebViewData
	sys.Features.AllowMiniApps = false
	_ = st.UpdateSettings(ctx, sys)
	if _, err := invokeCS(sessAlice, bot1In, "getStorageKeys", `{}`); err == nil {
		t.Fatalf("expected CloudStorage blocked when allow_mini_apps=false")
	}
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendWebViewDataRequest{
		Bot: bot1In, RandomID: 777003, ButtonText: "x", Data: "y",
	}); err == nil {
		t.Fatalf("expected sendWebViewData blocked when allow_mini_apps=false")
	}
}

func TestRound27_M3a2_P0_SRV9_WebPageSSRFAndOGThumbCache(t *testing.T) {
	ctx := context.Background()
	clearWebPagePreviewCacheForTest()
	setWebPagePreviewTestClientForTest(nil)
	t.Cleanup(func() {
		setWebPagePreviewTestClientForTest(nil)
		clearWebPagePreviewCacheForTest()
	})

	// 1. Strict SSRF IP matrix verification (including IPv4-mapped IPv6, NAT64, 6to4, Teredo, CGNAT, metadata)
	blockedIPs := []string{
		"127.0.0.1", "127.255.255.254", "0.0.0.1",
		"10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "192.0.0.1", "192.0.2.1",
		"198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.0.0.1",
		"::1", "::", "::ffff:127.0.0.1", "::ffff:169.254.169.254",
		"fc00::1", "fd12::1", "fe80::1", "ff02::1",
		"64:ff9b::1", "100::1", "2002:7f00:0001::1", "2001:0000::1", "2001:db8::1",
	}
	for _, s := range blockedIPs {
		ip := net.ParseIP(s)
		if !isStrictBlockedSSRFIP(ip) {
			t.Fatalf("expected SSRF IP %s to be blocked", s)
		}
	}
	if isStrictBlockedSSRFIP(net.ParseIP("93.184.216.34")) {
		t.Fatalf("expected public IP 93.184.216.34 to be allowed")
	}

	// Verify production CheckRedirect blocks 302 -> loopback and >3 hops
	prodClient := newStrictSSRFWebPageHTTPClient()
	redirLoopbackReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/secret", nil)
	if err := prodClient.CheckRedirect(redirLoopbackReq, []*http.Request{{}}); err == nil {
		t.Fatalf("expected CheckRedirect to block redirect to 127.0.0.1")
	}
	redirPublicReq, _ := http.NewRequest(http.MethodGet, "https://93.184.216.34/page", nil)
	if err := prodClient.CheckRedirect(redirPublicReq, []*http.Request{{}, {}, {}}); err == nil {
		t.Fatalf("expected CheckRedirect to reject >3 redirects")
	}

	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	sessAlice, _ := signInTestSession(t, gw, 27021, "test01", "Test123456!")
	sessBob, _ := signInTestSession(t, gw, 27022, "test02", "Test123456!")
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	bobUser, _ := st.GetUserByUsername(ctx, "test02")
	_ = st.AddFriend(ctx, aliceUser.UID, bobUser.UID, "")
	_ = st.AddFriend(ctx, bobUser.UID, aliceUser.UID, "")

	// Production SSRF negative RPC tests (with NO test client installed)
	ssrfBadURLs := []string{
		"http://127.0.0.1:8080/admin",
		"http://[::1]/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"http://100.64.0.1/cgnat",
		"http://localhost/health",
		"http://db.internal/status",
		"http://user:pass@93.184.216.34/",
		"file:///etc/passwd",
		"ftp://example.com/file",
	}
	for _, badU := range ssrfBadURLs {
		wpRes, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPageRequest{URL: badU})
		if err != nil {
			t.Fatalf("MessagesGetWebPage(%s) unexpected error: %v", badU, err)
		}
		if _, isEmpty := wpRes.(*tg.MessagesWebPage).Webpage.(*tg.WebPageEmpty); !isEmpty {
			t.Fatalf("expected WebPageEmpty for SSRF url %s, got %T", badU, wpRes.(*tg.MessagesWebPage).Webpage)
		}
	}

	// 2. Positive OG HTML + JPEG thumbnail caching & cross-user UploadGetFile download via httptest.Server
	validJPG := makeValidJPEGBytes(t, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	oversizedImg := bytes.Repeat([]byte{0xff}, webPageMaxImageBytes+512)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head>
				<meta property="og:title" content="Round 27 Parity Launch">
				<meta property="og:description" content="Genuine OG fetch &amp; cached thumbnail">
				<meta property="og:site_name" content="FaDianBao News">
				<meta property="og:image" content="/thumb.jpg">
			</head><body>hello</body></html>`)
		case "/thumb.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPG)
		case "/oversized-page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<html><head><meta property="og:title" content="Big Img Page"><meta property="og:image" content="/big.jpg"></head></html>`)
		case "/big.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(oversizedImg)
		case "/svg-page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<html><head><meta property="og:title" content="SVG Blocked"><meta property="og:image" content="/evil.svg"></head></html>`)
		case "/evil.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		case "/redir-1":
			http.Redirect(w, r, "/redir-2", http.StatusFound)
		case "/redir-2":
			http.Redirect(w, r, "/redir-3", http.StatusFound)
		case "/redir-3":
			http.Redirect(w, r, "/redir-4", http.StatusFound)
		case "/redir-4":
			http.Redirect(w, r, "/article", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	setWebPagePreviewTestClientForTest(ts.Client())

	// >3 redirect hops must be rejected
	redirRes, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPageRequest{URL: ts.URL + "/redir-1"})
	if err != nil {
		t.Fatalf("MessagesGetWebPage(redir-1): %v", err)
	}
	if _, isEmpty := redirRes.(*tg.MessagesWebPage).Webpage.(*tg.WebPageEmpty); !isEmpty {
		t.Fatalf("expected >3 redirects rejected as WebPageEmpty, got %T", redirRes.(*tg.MessagesWebPage).Webpage)
	}

	// Oversized >2MB image and SVG image must degrade safely to text-only WebPage (Photo == nil)
	for _, path := range []string{"/oversized-page", "/svg-page"} {
		res, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPageRequest{URL: ts.URL + path})
		if err != nil {
			t.Fatalf("MessagesGetWebPage(%s): %v", path, err)
		}
		wp, ok := res.(*tg.MessagesWebPage).Webpage.(*tg.WebPage)
		if !ok {
			t.Fatalf("expected text-only WebPage for %s, got %T", path, res.(*tg.MessagesWebPage).Webpage)
		}
		if _, hasPhoto := wp.GetPhoto(); hasPhoto {
			t.Fatalf("expected NO photo attached for %s (oversized/SVG must be rejected)", path)
		}
	}

	// Valid article with OG JPEG -> cached into media store & attached as tg.Photo
	wpRes, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPageRequest{URL: ts.URL + "/article"})
	if err != nil {
		t.Fatalf("MessagesGetWebPage(article): %v", err)
	}
	wp, ok := wpRes.(*tg.MessagesWebPage).Webpage.(*tg.WebPage)
	if !ok {
		t.Fatalf("expected *tg.WebPage, got %T", wpRes.(*tg.MessagesWebPage).Webpage)
	}
	if wp.Title != "Round 27 Parity Launch" || wp.Description != "Genuine OG fetch & cached thumbnail" || wp.SiteName != "FaDianBao News" {
		t.Fatalf("unexpected WebPage fields: %+v", wp)
	}
	photoClass, hasPhoto := wp.GetPhoto()
	if !hasPhoto {
		t.Fatalf("expected cached OG tg.Photo on WebPage")
	}
	tgPhoto := photoClass.(*tg.Photo)
	goThumbID := gw.idMap.ResolveGoFileID(tgPhoto.ID)
	mf, mfErr := st.GetMediaFile(ctx, goThumbID)
	if mfErr != nil || mf == nil || mf.Kind != "webpage_thumb" || mf.UploaderUID != "sys_webpage_cache" {
		t.Fatalf("expected cached MediaFile with Kind=webpage_thumb, got %+v err=%v", mf, mfErr)
	}

	// MessagesGetWebPagePreview returns MessageMediaWebPage with cached Photo
	prevRes, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPagePreviewRequest{
		Message: "Check this out: " + ts.URL + "/article",
	})
	if err != nil {
		t.Fatalf("MessagesGetWebPagePreview: %v", err)
	}
	prevMedia, ok := prevRes.(*tg.MessagesWebPagePreview).Media.(*tg.MessageMediaWebPage)
	if !ok || prevMedia.Webpage.(*tg.WebPage).Title != "Round 27 Parity Launch" {
		t.Fatalf("unexpected MessagesGetWebPagePreview result: %+v", prevRes)
	}

	// MessagesSendMessage (Alice -> Bob) attaches MessageMediaWebPage & Bob can download cached tg.Photo via UploadGetFile!
	bobTGID := gw.idMap.UserID(ctx, st, bobUser.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	sentUpd, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer:     bobPeer,
		Message:  "Read: " + ts.URL + "/article",
		RandomID: 270901,
	})
	if err != nil {
		t.Fatalf("MessagesSendMessage with link: %v", err)
	}
	sentMsg := extractSentMessage(t, sentUpd)
	sentWP, ok := sentMsg.Media.(*tg.MessageMediaWebPage)
	if !ok {
		t.Fatalf("expected MessageMediaWebPage on sent message, got %T", sentMsg.Media)
	}
	sentPhoto := sentWP.Webpage.(*tg.WebPage).Photo.(*tg.Photo)

	// CRITICAL ACL VERIFICATION: Bob (recipient, non-uploader) downloads cached OG thumb via UploadGetFile -> MUST SUCCEED (NOT 403)!
	dlRes, err := callRPC(t, gw, sessBob, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{
			ID:            sentPhoto.ID,
			AccessHash:    sentPhoto.AccessHash,
			FileReference: sentPhoto.FileReference,
			ThumbSize:     "x",
		},
		Limit: 65536,
	})
	if err != nil {
		t.Fatalf("recipient Bob failed to download cached webpage_thumb tg.Photo: %v", err)
	}
	if !bytes.Equal(dlRes.(*tg.UploadFile).Bytes, validJPG) {
		t.Fatalf("downloaded webpage_thumb bytes mismatch: got %d bytes, want %d", len(dlRes.(*tg.UploadFile).Bytes), len(validJPG))
	}

	// NoWebpage: true on SendMessage omits preview
	sentNoWP, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer:      bobPeer,
		Message:   "No preview: " + ts.URL + "/article",
		NoWebpage: true,
		RandomID:  270902,
	})
	if err != nil {
		t.Fatalf("MessagesSendMessage(NoWebpage): %v", err)
	}
	if m := extractSentMessage(t, sentNoWP); m.Media != nil {
		t.Fatalf("expected nil Media when NoWebpage=true, got %T", m.Media)
	}

	// MessagesEditMessage with NoWebpage=true strips existing preview
	editReq := &tg.MessagesEditMessageRequest{
		Peer:      bobPeer,
		ID:        sentMsg.ID,
		NoWebpage: true,
	}
	if _, err := callRPC(t, gw, sessAlice, editReq); err != nil {
		t.Fatalf("MessagesEditMessage(NoWebpage=true): %v", err)
	}
	histRes, err := callRPC(t, gw, sessBob, &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: gw.idMap.UserID(ctx, st, aliceUser.UID), AccessHash: gw.idMap.AccessHash("user", gw.idMap.UserID(ctx, st, aliceUser.UID))},
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("MessagesGetHistory: %v", err)
	}
	for _, mc := range histRes.(*tg.MessagesMessages).Messages {
		if m, ok := mc.(*tg.Message); ok && m.ID == sentMsg.ID && m.Media != nil {
			t.Fatalf("expected MessageMediaWebPage stripped after EditMessage(NoWebpage=true), got %T", m.Media)
		}
	}

	// allow_link_preview=false disables both GetWebPagePreview and SendMessage preview
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowLinkPreview = false
	_ = st.UpdateSettings(ctx, sys)
	disabledPrev, err := callRPC(t, gw, sessAlice, &tg.MessagesGetWebPagePreviewRequest{Message: ts.URL + "/article"})
	if err != nil {
		t.Fatalf("MessagesGetWebPagePreview(disabled): %v", err)
	}
	if _, isEmpty := disabledPrev.(*tg.MessagesWebPagePreview).Media.(*tg.MessageMediaEmpty); !isEmpty {
		t.Fatalf("expected MessageMediaEmpty when allow_link_preview=false, got %T", disabledPrev.(*tg.MessagesWebPagePreview).Media)
	}

	// Re-enable allow_link_preview and verify group EmbedLinks ban blocks link send
	sys.Features.AllowLinkPreview = true
	_ = st.UpdateSettings(ctx, sys)
	grp := &models.Group{
		GroupID:                 "grp_embed_ban",
		Name:                    "No Links Group",
		OwnerUID:                bobUser.UID,
		Kind:                    models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{bobUser.UID, aliceUser.UID})
	grpTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)},
		Message:  "Link in restricted group: " + ts.URL + "/article",
		RandomID: 270903,
	}); err == nil {
		t.Fatalf("expected group EmbedLinks ban to block member link send")
	}

	// 3. Verify REST kind:"location" fallback in reconstructGeoOrContactMedia
	restLocPayload, _ := json.Marshal(map[string]any{
		"type": models.MsgTypeText,
		"kind": "location",
		"location": map[string]any{
			"lat":     31.2304,
			"long":    121.4737,
			"title":   "Shanghai Bund",
			"address": "Zhongshan East 1st Rd",
		},
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "msg_rest_loc_1",
		ChannelID:   auditChannelKey(aliceUser.UID, bobUser.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     aliceUser.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(restLocPayload),
		CreatedAt:   time.Now(),
	})
	auditRow, _ := st.GetAuditMessage(ctx, "msg_rest_loc_1")
	mapped, _, _ := gw.mapAuditMessage(ctx, auditRow, bobUser.UID)
	venue, ok := mapped.Media.(*tg.MessageMediaVenue)
	if !ok || venue.Title != "Shanghai Bund" {
		t.Fatalf("expected REST kind=location reconstructed as MessageMediaVenue, got %T (%+v)", mapped.Media, mapped.Media)
	}
}

func TestRound27_M3a2_Iter2_SecurityAndParityRegressions(t *testing.T) {
	ctx := context.Background()
	clearWebPagePreviewCacheForTest()
	setWebPagePreviewTestClientForTest(nil)
	t.Cleanup(func() {
		setWebPagePreviewTestClientForTest(nil)
		clearWebPagePreviewCacheForTest()
	})

	// 1. SSRF IPv6 deprecated ::/96, ::ffff:0:0/96, and fec0::/10 blocks + public IPv6 allow
	for _, s := range []string{"::127.0.0.1", "::169.254.169.254", "::ffff:0:127.0.0.1", "fec0::1"} {
		if !isStrictBlockedSSRFIP(net.ParseIP(s)) {
			t.Fatalf("expected SSRF IPv6 %s to be blocked", s)
		}
	}
	if isStrictBlockedSSRFIP(net.ParseIP("2606:2800:220:1:248:1893:25c8:1946")) {
		t.Fatalf("expected public IPv6 to be allowed")
	}

	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	apiSrv := api.NewServer(gw.cfg, st, gw.hub)
	sessAlice, _ := signInTestSession(t, gw, 27201, "test01", "Test123456!")
	sessBob, _ := signInTestSession(t, gw, 27202, "test02", "Test123456!")
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	bobUser, _ := st.GetUserByUsername(ctx, "test02")
	_ = st.AddFriend(ctx, aliceUser.UID, bobUser.UID, "")
	_ = st.AddFriend(ctx, bobUser.UID, aliceUser.UID, "")

	// 2. Mini App start_param newline/control-char injection rejected on all 4 Request*WebView RPCs + 200-rune UTF-8 truncation
	app := &models.MiniApp{
		Slug:        "r27_iter2_app",
		Title:       "Iter2 App",
		ShortName:   "iter2",
		BotUsername: "r27_iter2_bot",
		URL:         "https://mini.example.test/iter2",
		Enabled:     true,
		Visibility:  "all",
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}
	botTGID := miniAppBotID(app.ID)
	botIn := &tg.InputUser{UserID: botTGID, AccessHash: gw.idMap.AccessHash("user", botTGID)}
	appIn := &tg.InputBotAppID{ID: app.ID, AccessHash: gw.idMap.AccessHash("bot_app", app.ID)}
	for _, badSP := range []string{"ok\nt_role=super_admin", "ok\r\nuser=evil", "ok\x00bad"} {
		rSimple := &tg.MessagesRequestSimpleWebViewRequest{Bot: botIn, Platform: "tdesktop"}
		rSimple.SetStartParam(badSP)
		if _, err := callRPC(t, gw, sessAlice, rSimple); err == nil {
			t.Fatalf("expected RequestSimpleWebView to reject control-char start_param %q", badSP)
		}
		rWeb := &tg.MessagesRequestWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botIn, Platform: "tdesktop"}
		rWeb.SetStartParam(badSP)
		if _, err := callRPC(t, gw, sessAlice, rWeb); err == nil {
			t.Fatalf("expected RequestWebView to reject control-char start_param %q", badSP)
		}
		rMain := &tg.MessagesRequestMainWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botIn, Platform: "tdesktop"}
		rMain.SetStartParam(badSP)
		if _, err := callRPC(t, gw, sessAlice, rMain); err == nil {
			t.Fatalf("expected RequestMainWebView to reject control-char start_param %q", badSP)
		}
		rApp := &tg.MessagesRequestAppWebViewRequest{Peer: &tg.InputPeerSelf{}, App: appIn, Platform: "tdesktop"}
		rApp.SetStartParam(badSP)
		if _, err := callRPC(t, gw, sessAlice, rApp); err == nil {
			t.Fatalf("expected RequestAppWebView to reject control-char start_param %q", badSP)
		}
	}

	// 200-rune Chinese start_param (600 bytes) must truncate cleanly on UTF-8 rune boundary (<=512 bytes) with valid HMAC
	longCN := strings.Repeat("测", 200)
	rCN := &tg.MessagesRequestSimpleWebViewRequest{Bot: botIn, Platform: "tdesktop"}
	rCN.SetStartParam(longCN)
	resCN, err := callRPC(t, gw, sessAlice, rCN)
	if err != nil {
		t.Fatalf("RequestSimpleWebView(200 Chinese runes): %v", err)
	}
	baseSecret := api.ResolveMiniAppSigningSecret(gw.cfg)
	valsCN := verifyTelegramInitDataHMAC(t, baseSecret, app.ID, resCN.(*tg.WebViewResultURL).URL)
	gotSP := valsCN.Get("start_param")
	if len(gotSP) == 0 || len(gotSP) > 512 || !utf8.ValidString(gotSP) {
		t.Fatalf("expected valid UTF-8 truncated start_param <= 512 bytes, got len=%d valid=%v", len(gotSP), utf8.ValidString(gotSP))
	}

	// 3. buildTGWebPage MUST NOT attach photo for non-webpage_thumb media IDs; parseWebPagePreviewFromMap supports CDN URLs
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_private_victim_mt", UploaderUID: bobUser.UID, Kind: "image",
		FileName: "secret.jpg", MimeType: "image/jpeg", SizeBytes: 1024, Width: 800, Height: 600,
		StorageKey: "blobs/secret.jpg", CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "wpt_fake_kind_mt", UploaderUID: bobUser.UID, Kind: "image",
		FileName: "spoof.jpg", MimeType: "image/jpeg", SizeBytes: 1024, Width: 800, Height: 600,
		StorageKey: "blobs/spoof.jpg", CreatedAt: time.Now(),
	})
	for _, badFID := range []string{"f_private_victim_mt", "wpt_fake_kind_mt"} {
		wp := gw.buildTGWebPage(ctx, &webPagePreviewData{
			URL: "https://example.test", Title: "Probe", ImageFileID: badFID,
		}, 1)
		if _, hasPhoto := wp.GetPhoto(); hasPhoto {
			t.Fatalf("buildTGWebPage must ignore non-webpage_thumb file_id %s", badFID)
		}
	}
	parsedCDN := parseWebPagePreviewFromMap(map[string]any{
		"url":       "https://example.test",
		"title":     "CDN",
		"image_url": "https://cdn.example.test/api/v1/media/wpt_deadbeef01234567/orig?exp=999&sig=abc",
	})
	if parsedCDN == nil || parsedCDN.ImageFileID != "wpt_deadbeef01234567" {
		t.Fatalf("expected CDN-prefixed wpt_ extracted, got %+v", parsedCDN)
	}
	parsedForeign := parseWebPagePreviewFromMap(map[string]any{
		"url":       "https://example.test",
		"title":     "Foreign",
		"image_url": "/api/v1/media/f_private_victim_mt",
	})
	if parsedForeign == nil || parsedForeign.ImageFileID != "" {
		t.Fatalf("expected non-wpt_ image_url ignored by parseWebPagePreviewFromMap, got %+v", parsedForeign)
	}

	// 4. Zombie MessageMediaWebPage resurrection fix on MessagesEditMessage (URL removed with NoWebpage=false + NoWebpage=true)
	validJPG := makeValidJPEGBytes(t, color.RGBA{R: 40, G: 180, B: 90, A: 255})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><head><meta property="og:title" content="Iter2 Title"><meta property="og:image" content="/thumb.jpg"></head></html>`)
		case "/thumb.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	setWebPagePreviewTestClientForTest(ts.Client())

	bobTGID := gw.idMap.UserID(ctx, st, bobUser.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	aliceTGID := gw.idMap.UserID(ctx, st, aliceUser.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}

	sentUpd, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer: bobPeer, Message: "Check " + ts.URL + "/article", RandomID: 272901,
	})
	if err != nil {
		t.Fatalf("MessagesSendMessage: %v", err)
	}
	sentMsg := extractSentMessage(t, sentUpd)
	sentWP, ok := sentMsg.Media.(*tg.MessageMediaWebPage)
	if !ok {
		t.Fatalf("expected MessageMediaWebPage initially, got %T", sentMsg.Media)
	}
	// Verify cached webpage_thumb has empty SHA256 (no user dedup collision)
	thumbPhoto := sentWP.Webpage.(*tg.WebPage).Photo.(*tg.Photo)
	thumbMF, _ := st.GetMediaFile(ctx, gw.idMap.ResolveGoFileID(thumbPhoto.ID))
	if thumbMF == nil || thumbMF.SHA256 != "" {
		t.Fatalf("expected webpage_thumb SHA256 cleared to empty string, got %+v", thumbMF)
	}

	// Edit removing the URL with NoWebpage: false!
	editPlain := &tg.MessagesEditMessageRequest{Peer: bobPeer, ID: sentMsg.ID, NoWebpage: false}
	editPlain.SetMessage("Plain text without any link")
	editUpd, err := callRPC(t, gw, sessAlice, editPlain)
	if err != nil {
		t.Fatalf("MessagesEditMessage(remove URL): %v", err)
	}
	editedMsg := extractSentMessage(t, editUpd)
	if editedMsg.Media != nil {
		t.Fatalf("expected UpdateEditMessage Media==nil after removing URL, got %T", editedMsg.Media)
	}
	histRes, err := callRPC(t, gw, sessBob, &tg.MessagesGetHistoryRequest{Peer: alicePeer, Limit: 10})
	if err != nil {
		t.Fatalf("MessagesGetHistory: %v", err)
	}
	for _, mc := range histRes.(*tg.MessagesMessages).Messages {
		if m, ok := mc.(*tg.Message); ok && m.ID == sentMsg.ID && m.Media != nil {
			t.Fatalf("expected MessagesGetHistory Media==nil after removing URL (no zombie preview), got %T", m.Media)
		}
	}

	// Verify REST GET /api/v1/messages/history also sees LinkPreviewJSON == "" and no payload.link_preview
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"test01","password":"Test123456!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("REST login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	aliceTok := loginResp.Token
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/messages/history?channel_id="+bobUser.UID+"&channel_type=1&limit=10", nil)
	hReq.Header.Set("Authorization", "Bearer "+aliceTok)
	hRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("REST history failed: %d %s", hRec.Code, hRec.Body.String())
	}
	var restHist struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(hRec.Body.Bytes(), &restHist)
	goMsgID := gw.idMap.ResolveGoMsgID(sentMsg.ID)
	foundEdited := false
	for _, m := range restHist.Messages {
		if m.MessageID == goMsgID {
			foundEdited = true
			if strings.TrimSpace(m.LinkPreviewJSON) != "" {
				t.Fatalf("expected REST LinkPreviewJSON==\"\" after removing URL, got %q", m.LinkPreviewJSON)
			}
			if strings.Contains(m.PayloadJSON, `"link_preview"`) {
				t.Fatalf("expected REST PayloadJSON without link_preview after removing URL, got %s", m.PayloadJSON)
			}
		}
	}
	if !foundEdited {
		t.Fatalf("edited message %s not found in REST history", goMsgID)
	}

	// Also verify NoWebpage=true edit clears REST LinkPreviewJSON
	sentUpd2, err := callRPC(t, gw, sessAlice, &tg.MessagesSendMessageRequest{
		Peer: bobPeer, Message: "Second " + ts.URL + "/article", RandomID: 272902,
	})
	if err != nil {
		t.Fatalf("MessagesSendMessage #2: %v", err)
	}
	sentMsg2 := extractSentMessage(t, sentUpd2)
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesEditMessageRequest{
		Peer: bobPeer, ID: sentMsg2.ID, NoWebpage: true,
	}); err != nil {
		t.Fatalf("MessagesEditMessage(NoWebpage=true): %v", err)
	}
	hReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/messages/history?channel_id="+bobUser.UID+"&channel_type=1&limit=10", nil)
	hReq2.Header.Set("Authorization", "Bearer "+aliceTok)
	hRec2 := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(hRec2, hReq2)
	var restHist2 struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(hRec2.Body.Bytes(), &restHist2)
	goMsgID2 := gw.idMap.ResolveGoMsgID(sentMsg2.ID)
	for _, m := range restHist2.Messages {
		if m.MessageID == goMsgID2 && strings.TrimSpace(m.LinkPreviewJSON) != "" {
			t.Fatalf("expected REST LinkPreviewJSON==\"\" after NoWebpage=true edit, got %q", m.LinkPreviewJSON)
		}
	}
}

func TestRound27_M3a2_Iter3_PolishSecurityRegressions(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	apiSrv := api.NewServer(gw.cfg, st, gw.hub)
	sessAlice, _ := signInTestSession(t, gw, 27301, "test01", "Test123456!")
	sessBob, _ := signInTestSession(t, gw, 27302, "test02", "Test123456!")
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	bobUser, _ := st.GetUserByUsername(ctx, "test02")
	_ = st.AddFriend(ctx, aliceUser.UID, bobUser.UID, "")
	_ = st.AddFriend(ctx, bobUser.UID, aliceUser.UID, "")

	loginREST := func(username, password string) string {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("REST login %s failed: %d %s", username, rec.Code, rec.Body.String())
		}
		var resp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp.Token
	}
	aliceTok := loginREST("test01", "Test123456!")
	bobTok := loginREST("test02", "Test123456!")

	aliceTGID := gw.idMap.UserID(ctx, st, aliceUser.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}

	// 1. Burned view-once voice with cached transcription: messages.readMessageContents scrubs BOTH stored PayloadJSON AND REST /messages/history
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_vo_voice_i3", UploaderUID: aliceUser.UID, Kind: "voice",
		FileName: "vo.ogg", MimeType: "audio/ogg", SizeBytes: 32, StorageKey: "blobs/vo_voice_i3.ogg", CreatedAt: time.Now(),
	})
	_ = st.SetSystemKV(ctx, "ttl_media_file:f_vo_voice_i3", aliceUser.UID)
	voVoicePayload, _ := json.Marshal(map[string]any{
		"type":          models.MsgTypeVoice,
		"file_id":       "f_vo_voice_i3",
		"url":           "/api/v1/media/f_vo_voice_i3",
		"ttl_seconds":   10,
		"transcription": "TOP_SECRET_VOICE_PIN_8848",
	})
	voAudit := &models.AuditMessage{
		MessageID:   "msg_vo_voice_burn_i3",
		ChannelID:   auditChannelKey(aliceUser.UID, bobUser.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     aliceUser.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: string(voVoicePayload),
		CreatedAt:   time.Now(),
	}
	if err := st.SaveAuditMessage(ctx, voAudit); err != nil {
		t.Fatalf("SaveAuditMessage vo voice: %v", err)
	}
	voTGID, err := st.GetOrCreateMTProtoMsgID(ctx, voAudit.MessageID)
	if err != nil || voTGID <= 0 {
		t.Fatalf("GetOrCreateMTProtoMsgID: id=%d err=%v", voTGID, err)
	}
	if _, err := callRPC(t, gw, sessBob, &tg.MessagesReadMessageContentsRequest{ID: []int{voTGID}}); err != nil {
		t.Fatalf("MessagesReadMessageContents: %v", err)
	}
	afterBurn, _ := st.GetAuditMessage(ctx, voAudit.MessageID)
	if afterBurn == nil || !strings.Contains(afterBurn.PayloadJSON, `"ttl_read":true`) {
		t.Fatalf("expected ttl_read=true persisted after burn, got %+v", afterBurn)
	}
	if strings.Contains(afterBurn.PayloadJSON, "TOP_SECRET_VOICE_PIN_8848") || strings.Contains(afterBurn.PayloadJSON, `"transcription"`) {
		t.Fatalf("expected burned PayloadJSON to scrub transcription, got %s", afterBurn.PayloadJSON)
	}
	// REST GET /api/v1/messages/history MUST also have zero transcription leak
	histReq := httptest.NewRequest(http.MethodGet, "/api/v1/messages/history?channel_id="+aliceUser.UID+"&channel_type=1&limit=20", nil)
	histReq.Header.Set("Authorization", "Bearer "+bobTok)
	histRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(histRec, histReq)
	if histRec.Code != http.StatusOK {
		t.Fatalf("REST history failed: %d %s", histRec.Code, histRec.Body.String())
	}
	if strings.Contains(histRec.Body.String(), "TOP_SECRET_VOICE_PIN_8848") || strings.Contains(histRec.Body.String(), `"transcription"`) {
		t.Fatalf("expected REST history to have zero burned transcription leak, got %s", histRec.Body.String())
	}

	// 2. VideoNote (is_round=true, round_message=true, transcription) replaced with PDF via REST edit renders in MTProto MessagesGetHistory with Round==false
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_mt_vn_i3", UploaderUID: aliceUser.UID, Kind: "video_note",
		FileName: "vn.mp4", MimeType: "video/mp4", SizeBytes: 64, StorageKey: "blobs/mt_vn_i3.mp4", CreatedAt: time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_mt_pdf_i3", UploaderUID: aliceUser.UID, Kind: "file",
		FileName: "clean_doc.pdf", MimeType: "application/pdf", SizeBytes: 48, StorageKey: "blobs/mt_pdf_i3.pdf", CreatedAt: time.Now(),
	})
	sendVNBody, _ := json.Marshal(map[string]any{
		"channel_id":   bobUser.UID,
		"channel_type": 1,
		"is_round":     true,
		"payload": map[string]any{
			"type":          models.MsgTypeVideoNote,
			"file_id":       "f_mt_vn_i3",
			"transcription": "old round note transcript",
		},
	})
	sendVNReq := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", bytes.NewReader(sendVNBody))
	sendVNReq.Header.Set("Authorization", "Bearer "+aliceTok)
	sendVNReq.Header.Set("Content-Type", "application/json")
	sendVNRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(sendVNRec, sendVNReq)
	if sendVNRec.Code != http.StatusOK {
		t.Fatalf("REST send video note failed: %d %s", sendVNRec.Code, sendVNRec.Body.String())
	}
	var vnSent struct {
		Message models.AuditMessage `json:"message"`
	}
	_ = json.Unmarshal(sendVNRec.Body.Bytes(), &vnSent)
	editVNBody, _ := json.Marshal(map[string]any{
		"message_id": vnSent.Message.MessageID,
		"new_text":   "replaced with pdf",
		"file_id":    "f_mt_pdf_i3",
		"msg_type":   models.MsgTypeFile,
		"mime_type":  "application/pdf",
	})
	editVNReq := httptest.NewRequest(http.MethodPost, "/api/v1/messages/edit", bytes.NewReader(editVNBody))
	editVNReq.Header.Set("Authorization", "Bearer "+aliceTok)
	editVNReq.Header.Set("Content-Type", "application/json")
	editVNRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(editVNRec, editVNReq)
	if editVNRec.Code != http.StatusOK {
		t.Fatalf("REST edit VideoNote->PDF failed: %d %s", editVNRec.Code, editVNRec.Body.String())
	}
	vnTGID, _ := st.GetOrCreateMTProtoMsgID(ctx, vnSent.Message.MessageID)
	mtHistRes, err := callRPC(t, gw, sessBob, &tg.MessagesGetHistoryRequest{Peer: alicePeer, Limit: 20})
	if err != nil {
		t.Fatalf("MessagesGetHistory: %v", err)
	}
	foundPDF := false
	for _, mc := range mtHistRes.(*tg.MessagesMessages).Messages {
		m, ok := mc.(*tg.Message)
		if !ok || m.ID != vnTGID {
			continue
		}
		foundPDF = true
		docMedia, okDoc := m.Media.(*tg.MessageMediaDocument)
		if !okDoc {
			t.Fatalf("expected MessageMediaDocument after VideoNote->PDF edit, got %T", m.Media)
		}
		if docMedia.Round || docMedia.Voice {
			t.Fatalf("expected Round==false & Voice==false on replaced PDF, got Round=%v Voice=%v", docMedia.Round, docMedia.Voice)
		}
	}
	if !foundPDF {
		t.Fatalf("replaced VideoNote->PDF message (tgID=%d) not found in MessagesGetHistory", vnTGID)
	}

	// 3. BotsCheckDownloadFileParams rejects trailing/leading control chars BEFORE TrimSpace and rejects "." / ".."
	app := &models.MiniApp{
		Slug:        "r27_iter3_dl_app",
		Title:       "Iter3 DL App",
		ShortName:   "i3dl",
		BotUsername: "r27_i3dl_bot",
		URL:         "https://mini.example.test/i3dl",
		Enabled:     true,
		Visibility:  "all",
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}
	botTGID := miniAppBotID(app.ID)
	botIn := &tg.InputUser{UserID: botTGID, AccessHash: gw.idMap.AccessHash("user", botTGID)}

	// Valid control case -> BoolTrue
	okRes, err := callRPC(t, gw, sessAlice, &tg.BotsCheckDownloadFileParamsRequest{
		Bot:      botIn,
		FileName: "report.pdf",
		URL:      "https://example.com/report.pdf",
	})
	if err != nil {
		t.Fatalf("BotsCheckDownloadFileParams valid: %v", err)
	}
	if _, isTrue := okRes.(*tg.BoolTrue); !isTrue {
		t.Fatalf("expected BoolTrue for valid download params, got %T", okRes)
	}
	// Hardened rejections -> BoolFalse
	badCases := []struct {
		name string
		fn   string
		u    string
	}{
		{"trailing_lf", "report.pdf\n", "https://example.com/report.pdf"},
		{"leading_lf", "\nreport.pdf", "https://example.com/report.pdf"},
		{"trailing_cr", "report.pdf\r", "https://example.com/report.pdf"},
		{"single_dot", ".", "https://example.com/report.pdf"},
		{"padded_dot", " . ", "https://example.com/report.pdf"},
		{"double_dot", "..", "https://example.com/report.pdf"},
		{"url_trailing_lf", "report.pdf", "https://example.com/report.pdf\n"},
	}
	for _, tc := range badCases {
		res, err := callRPC(t, gw, sessAlice, &tg.BotsCheckDownloadFileParamsRequest{
			Bot:      botIn,
			FileName: tc.fn,
			URL:      tc.u,
		})
		if err != nil {
			t.Fatalf("BotsCheckDownloadFileParams(%s): unexpected err %v", tc.name, err)
		}
		if _, isFalse := res.(*tg.BoolFalse); !isFalse {
			t.Fatalf("BotsCheckDownloadFileParams(%s): expected BoolFalse, got %T", tc.name, res)
		}
	}
}

func TestRound27_M3a2_Iter4_ScheduledTTLDispatchAndBurnRegressions(t *testing.T) {
	ctx := context.Background()
	gw, st, _ := newRound27Gateway(t, "aiwl2027.com")
	apiSrv := api.NewServer(gw.cfg, st, gw.hub)
	sessAlice, _ := signInTestSession(t, gw, 27401, "test01", "Test123456!")
	sessBob, _ := signInTestSession(t, gw, 27402, "test02", "Test123456!")
	aliceUser, _ := st.GetUserByUsername(ctx, "test01")
	bobUser, _ := st.GetUserByUsername(ctx, "test02")
	_ = st.AddFriend(ctx, aliceUser.UID, bobUser.UID, "")
	_ = st.AddFriend(ctx, bobUser.UID, aliceUser.UID, "")

	charlieUser := &models.User{
		UID:      "u_mt_charlie_i4",
		Username: "mt_charlie_i4",
		Nickname: "查理MT4",
		Phone:    "13800138444",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, charlieUser); err != nil {
		t.Fatalf("CreateUser charlie: %v", err)
	}
	_ = st.AddFriend(ctx, bobUser.UID, charlieUser.UID, "")
	_ = st.AddFriend(ctx, charlieUser.UID, bobUser.UID, "")

	loginREST := func(username, password string) string {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("REST login %s failed: %d %s", username, rec.Code, rec.Body.String())
		}
		var resp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp.Token
	}
	aliceTok := loginREST("test01", "Test123456!")
	bobTok := loginREST("test02", "Test123456!")

	bobTGID := gw.idMap.UserID(ctx, st, bobUser.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}

	// Helper to schedule a fresh MTProto view-once photo to Bob
	scheduleMTViewOncePhoto := func(fileID int64, randID int64, col color.RGBA) (sm models.ScheduledMessage, goFID string, schedTGID int) {
		t.Helper()
		jpg := makeValidJPEGBytes(t, col)
		if _, err := callRPC(t, gw, sessAlice, &tg.UploadSaveFilePartRequest{
			FileID:   fileID,
			FilePart: 0,
			Bytes:    jpg,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", fileID, err)
		}
		mediaIn := &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: fileID, Parts: 1, Name: fmt.Sprintf("vo_%d.jpg", fileID)},
		}
		mediaIn.SetTTLSeconds(10)
		sendReq := &tg.MessagesSendMediaRequest{
			Peer:     bobPeer,
			Media:    mediaIn,
			Message:  "scheduled mtproto view-once",
			RandomID: randID,
		}
		sendReq.SetScheduleDate(int(time.Now().Unix()) + 120)
		res, err := callRPC(t, gw, sessAlice, sendReq)
		if err != nil {
			t.Fatalf("MessagesSendMedia(scheduled TTL): %v", err)
		}
		upds, ok := res.(*tg.Updates)
		if !ok {
			t.Fatalf("expected *tg.Updates, got %T", res)
		}
		for _, u := range upds.Updates {
			if nsm, ok := u.(*tg.UpdateNewScheduledMessage); ok {
				if m, okM := nsm.Message.(*tg.Message); okM {
					schedTGID = m.ID
				}
			}
		}
		if schedTGID <= 0 {
			t.Fatalf("expected scheduled TG message ID from UpdateNewScheduledMessage")
		}
		list, err := st.ListScheduledMessages(ctx, aliceUser.UID)
		if err != nil {
			t.Fatalf("ListScheduledMessages: %v", err)
		}
		for _, item := range list {
			if gw.idMap.MsgID(item.ID) == schedTGID {
				sm = item
				break
			}
		}
		if sm.ID == "" {
			t.Fatalf("scheduled message tgID=%d not found in store", schedTGID)
		}
		var pm map[string]any
		_ = json.Unmarshal([]byte(sm.PayloadJSON), &pm)
		goFID, _ = pm["file_id"].(string)
		if goFID == "" {
			t.Fatalf("expected file_id in scheduled payload, got %s", sm.PayloadJSON)
		}
		return sm, goFID, schedTGID
	}

	// 1. MTProto scheduled view-once photo -> bound to "sched:<sm.ID>:<alice>" -> DispatchDueScheduled delivers (dispatched==1) & promotes -> Bob forward blocked 403
	sm1, goFID1, _ := scheduleMTViewOncePhoto(274001, 274901, color.RGBA{R: 240, G: 80, B: 40, A: 255})
	wantPending1 := "sched:" + sm1.ID + ":" + aliceUser.UID
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+goFID1); kvErr != nil || gotKV != wantPending1 {
		t.Fatalf("expected MTProto scheduled view-once KV %q, got %q (err=%v)", wantPending1, gotKV, kvErr)
	}
	// While pending, REST reuse by Alice MUST be blocked (403)
	{
		body, _ := json.Marshal(map[string]any{
			"channel_id": bobUser.UID, "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeImage, "file_id": goFID1},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 blocking reuse of pending MTProto scheduled view-once photo, got %d %s", rec.Code, rec.Body.String())
		}
	}
	// Make sm1 due and run DispatchDueScheduled -> MUST succeed (dispatched == 1, NOT status="failed"!)
	past := time.Now().UTC().Add(-3 * time.Second)
	if _, err := st.UpdateScheduledMessage(ctx, sm1.ID, aliceUser.UID, "", &past); err != nil {
		t.Fatalf("UpdateScheduledMessage due: %v", err)
	}
	if n := apiSrv.DispatchDueScheduled(ctx); n != 1 {
		smChk, _ := st.GetScheduledMessage(ctx, sm1.ID)
		t.Fatalf("expected DispatchDueScheduled==1 for MTProto scheduled view-once photo, got %d (sm=%+v)", n, smChk)
	}
	sm1After, _ := st.GetScheduledMessage(ctx, sm1.ID)
	if sm1After == nil || sm1After.Status != "sent" {
		t.Fatalf("expected sm1 status==sent after DispatchDueScheduled, got %+v", sm1After)
	}
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+goFID1); kvErr != nil || gotKV != aliceUser.UID {
		t.Fatalf("expected DispatchDueScheduled to promote MTProto view-once KV to %q, got %q (err=%v)", aliceUser.UID, gotKV, kvErr)
	}
	// Bob attempting to forward delivered MTProto view-once photo to Charlie via REST MUST get 403
	{
		body, _ := json.Marshal(map[string]any{
			"channel_id": charlieUser.UID, "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeImage, "file_id": goFID1, "text": "leak"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bobTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 blocking bob forwarding delivered MTProto scheduled view-once photo, got %d %s", rec.Code, rec.Body.String())
		}
	}

	// 2. MTProto MessagesSendScheduledMessages early send promotes ttl_media_file from "sched:<id>:<uid>" to "<uid>"
	sm2, goFID2, schedTGID2 := scheduleMTViewOncePhoto(274002, 274902, color.RGBA{R: 50, G: 190, B: 230, A: 255})
	wantPending2 := "sched:" + sm2.ID + ":" + aliceUser.UID
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+goFID2); kvErr != nil || gotKV != wantPending2 {
		t.Fatalf("expected second MTProto scheduled view-once KV %q, got %q (err=%v)", wantPending2, gotKV, kvErr)
	}
	if _, err := callRPC(t, gw, sessAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer,
		ID:   []int{schedTGID2},
	}); err != nil {
		t.Fatalf("MessagesSendScheduledMessages early send: %v", err)
	}
	if gotKV, kvErr := st.GetSystemKV(ctx, "ttl_media_file:"+goFID2); kvErr != nil || gotKV != aliceUser.UID {
		t.Fatalf("expected MessagesSendScheduledMessages to promote ttl_media_file to %q, got %q (err=%v)", aliceUser.UID, gotKV, kvErr)
	}
	{
		body, _ := json.Marshal(map[string]any{
			"channel_id": charlieUser.UID, "channel_type": 1,
			"payload": map[string]any{"type": models.MsgTypeImage, "file_id": goFID2},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bobTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 blocking bob forwarding early-sent MTProto scheduled view-once photo, got %d %s", rec.Code, rec.Body.String())
		}
	}

	// 3. [P2-I3-2] burnTTLMediaIfApplicable burns media_file_id (IsTTLMediaBurned==true) AND scrubs thumb_data_uri
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_iter4_mfid_only", UploaderUID: aliceUser.UID, Kind: "voice",
		FileName: "mfid_only.ogg", MimeType: "audio/ogg", SizeBytes: 32, StorageKey: "blobs/mfid_only_i4.ogg", CreatedAt: time.Now(),
	})
	mfidPayload, _ := json.Marshal(map[string]any{
		"type":           models.MsgTypeVoice,
		"media_file_id":  "f_iter4_mfid_only",
		"thumb_data_uri": "data:image/jpeg;base64,/9j/SECRET_INLINE_THUMB_I4",
		"ttl_seconds":    10,
		"transcription":  "SECRET_MFID_TRANSCRIPT_I4",
	})
	mfidAudit := &models.AuditMessage{
		MessageID:   "msg_burn_mfid_i4",
		ChannelID:   auditChannelKey(aliceUser.UID, bobUser.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     aliceUser.UID,
		MsgType:     models.MsgTypeVoice,
		PayloadJSON: string(mfidPayload),
		CreatedAt:   time.Now(),
	}
	if err := st.SaveAuditMessage(ctx, mfidAudit); err != nil {
		t.Fatalf("SaveAuditMessage mfid_only: %v", err)
	}
	mfidTGID, err := st.GetOrCreateMTProtoMsgID(ctx, mfidAudit.MessageID)
	if err != nil || mfidTGID <= 0 {
		t.Fatalf("GetOrCreateMTProtoMsgID mfid_only: id=%d err=%v", mfidTGID, err)
	}
	if _, err := callRPC(t, gw, sessBob, &tg.MessagesReadMessageContentsRequest{ID: []int{mfidTGID}}); err != nil {
		t.Fatalf("MessagesReadMessageContents(mfid_only): %v", err)
	}
	if burned, bErr := st.IsTTLMediaBurned(ctx, "f_iter4_mfid_only"); bErr != nil || !burned {
		t.Fatalf("expected IsTTLMediaBurned(f_iter4_mfid_only)==true, got burned=%v err=%v", burned, bErr)
	}
	afterMFID, _ := st.GetAuditMessage(ctx, mfidAudit.MessageID)
	if afterMFID == nil || !strings.Contains(afterMFID.PayloadJSON, `"ttl_read":true`) {
		t.Fatalf("expected ttl_read=true on burned mfid_only row, got %+v", afterMFID)
	}
	for _, forbidden := range []string{"thumb_data_uri", "SECRET_INLINE_THUMB_I4", "media_file_id", "f_iter4_mfid_only", "SECRET_MFID_TRANSCRIPT_I4"} {
		if strings.Contains(afterMFID.PayloadJSON, forbidden) {
			t.Fatalf("expected %q scrubbed from burned mfid_only PayloadJSON, got %s", forbidden, afterMFID.PayloadJSON)
		}
	}
}


