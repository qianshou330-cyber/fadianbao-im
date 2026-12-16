package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"fadianbao/server/internal/models"
)

func TestMiniAppCompatFlagsAndPublicInsecureHosts(t *testing.T) {
	srv, _, adminTok, aliceTok, _ := newRound6APITestServer(t)

	// 1. Seeded xwl1287 defaults: use_compat_proxy=true, allow_insecure_ssl=false
	rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/mini-apps", aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list mini apps status %d: %s", rec.Code, rec.Body.String())
	}
	var listRes struct {
		MiniApps []models.MiniApp `json:"mini_apps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.MiniApps) != 1 || !listRes.MiniApps[0].UseCompatProxy || listRes.MiniApps[0].AllowInsecureSSL {
		t.Fatalf("expected seeded app use_compat_proxy=true allow_insecure_ssl=false, got %+v", listRes.MiniApps)
	}

	// 2. /api/v1/config/public exposes fdb_miniapp_insecure_hosts as [] (not null) when empty
	pubRec := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("config/public status %d", pubRec.Code)
	}
	if !strings.Contains(pubRec.Body.String(), `"fdb_miniapp_insecure_hosts":[]`) {
		t.Fatalf("expected empty JSON array fdb_miniapp_insecure_hosts:[], got %s", pubRec.Body.String())
	}

	// 3. Create app omitting flags -> defaults use_compat_proxy=true, allow_insecure_ssl=false
	crDefault := doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":         "default_flags_app",
		"title":        "默认开关应用",
		"bot_username": "default_flags_bot",
		"url":          "https://PORTAL.Example.COM:8443/app",
	})
	if crDefault.Code != http.StatusCreated {
		t.Fatalf("create default flags app: %d %s", crDefault.Code, crDefault.Body.String())
	}
	var created1 struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(crDefault.Body.Bytes(), &created1)
	if !created1.MiniApp.UseCompatProxy || created1.MiniApp.AllowInsecureSSL {
		t.Fatalf("expected default use_compat_proxy=true, allow_insecure_ssl=false, got %+v", created1.MiniApp)
	}

	// 4. Patch to allow_insecure_ssl=true, use_compat_proxy=false -> reflected in DB & /config/public
	patchRec := doReq(t, srv.Handler(), http.MethodPatch, "/api/v1/admin/mini-apps/"+strconv.FormatInt(created1.MiniApp.ID, 10), adminTok, map[string]any{
		"use_compat_proxy":   false,
		"allow_insecure_ssl": true,
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch flags failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	var patched struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(patchRec.Body.Bytes(), &patched)
	if patched.MiniApp.UseCompatProxy || !patched.MiniApp.AllowInsecureSSL {
		t.Fatalf("expected patched flags false/true, got %+v", patched.MiniApp)
	}

	// Add a duplicate host + a disabled insecure app to verify dedup & enabled filtering
	_ = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":               "dup_host_app",
		"title":              "同域应用",
		"bot_username":       "dup_host_bot",
		"url":                "https://portal.example.com/other",
		"allow_insecure_ssl": true,
	})
	_ = doReq(t, srv.Handler(), http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":               "disabled_insecure_app",
		"title":              "禁用站点",
		"bot_username":       "disabled_insecure_bot",
		"url":                "https://disabled.example.com/",
		"enabled":            false,
		"allow_insecure_ssl": true,
	})

	pubRec2 := doReq(t, srv.Handler(), http.MethodGet, "/api/v1/config/public", "", nil)
	var pubData struct {
		InsecureHosts []string `json:"fdb_miniapp_insecure_hosts"`
	}
	if err := json.Unmarshal(pubRec2.Body.Bytes(), &pubData); err != nil {
		t.Fatal(err)
	}
	if len(pubData.InsecureHosts) != 1 || pubData.InsecureHosts[0] != "portal.example.com" {
		t.Fatalf("expected [portal.example.com], got %+v", pubData.InsecureHosts)
	}
}

func TestMiniAppProxyHeadersHTMLCSSShimAndTLS(t *testing.T) {
	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/index":
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; default-src 'self'")
			w.Header().Set("Content-Security-Policy-Report-Only", "default-src 'none'")
			w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
			w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")

			html := `<!DOCTYPE html><html><head>` +
				`<meta http-equiv="Content-Security-Policy" content="frame-ancestors 'none'">` +
				`<link rel="stylesheet" href="/_nuxt/entry.css">` +
				`<script src="/js/flexible.js"></script>` +
				`<script type="module" src="/_nuxt/app.js"></script>` +
				`<link rel="icon" href="//cdn.external.test/favicon.ico">` +
				`<style>.hero{background-image:url('/img/hero.png');}</style>` +
				`</head><body>` +
				`<img src="` + upstreamURL + `/img/logo.png" srcset="/img/a.png 1x, /img/b.png 2x">` +
				`<a href="/home">Home</a>` +
				`<a href="/api/v1/mini-apps/1/proxy/already">Already</a>` +
				`<form action="/api/submit"></form>` +
				`</body></html>`

			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && r.URL.Query().Get("gz") == "1" {
				w.Header().Set("Content-Encoding", "gzip")
				gz := gzip.NewWriter(w)
				_, _ = gz.Write([]byte(html))
				_ = gz.Close()
				return
			}
			_, _ = w.Write([]byte(html))
		case "/_nuxt/entry.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte(`@import "/_nuxt/base.css"; .icon { background: url("/img/icon.svg"); } .ext { background: url(//cdn.external.test/a.png); }`))
		case "/_nuxt/chunk.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`export const ok = true;`))
		case "/api/mini/submit":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"method":"` + r.Method + `","echo":` + strconv.Quote(string(body)) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL

	srv, st, _, _, _ := newRound6APITestServer(t)
	srv.allowLocalProxyTargetsForTest.Store(true)

	app := &models.MiniApp{
		Slug:             "nuxt_demo",
		Title:            "Nuxt Demo",
		ShortName:        "Nuxt",
		BotUsername:      "nuxt_demo_bot",
		URL:              upstream.URL,
		Enabled:          true,
		ShowInSideMenu:   true,
		ShowInAttachMenu: true,
		OpenMode:         "inline_webview",
		Visibility:       "all",
		UseCompatProxy:   true,
	}
	if err := st.CreateMiniApp(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	prefix := "/api/v1/mini-apps/" + strconv.FormatInt(app.ID, 10) + "/proxy"

	// 1. Plain & Gzipped HTML both strip framing headers, rewrite URLs, and inject runtime shim
	for _, query := range []string{"", "?gz=1"} {
		req := httptest.NewRequest(http.MethodGet, prefix+"/"+query, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("proxy HTML (%s) status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		for _, forbidden := range []string{
			"X-Frame-Options",
			"Content-Security-Policy-Report-Only",
			"Cross-Origin-Embedder-Policy",
			"Cross-Origin-Opener-Policy",
			"Strict-Transport-Security",
			"Content-Encoding",
		} {
			if got := rec.Header().Get(forbidden); got != "" {
				t.Fatalf("expected header %s stripped, got %q", forbidden, got)
			}
		}
		if gotCSP := rec.Header().Get("Content-Security-Policy"); gotCSP != "sandbox allow-scripts allow-forms allow-popups allow-modals; base-uri 'self'; object-src 'none'" {
			t.Fatalf("expected strict main-origin sandbox CSP, got %q", gotCSP)
		}
		if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
			t.Fatalf("expected CORP cross-origin, got %q", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
			t.Fatalf("expected Referrer-Policy same-origin, got %q", got)
		}

		body := rec.Body.String()
		if gotCL := rec.Header().Get("Content-Length"); gotCL != strconv.Itoa(len(body)) {
			t.Fatalf("expected Content-Length=%d, got %q", len(body), gotCL)
		}
		if strings.Contains(body, `http-equiv="Content-Security-Policy"`) {
			t.Fatalf("expected meta CSP stripped from HTML")
		}
		for _, wantSub := range []string{
			`<head><script data-fdb-proxy-shim="1">`,
			`window.fetch`,
			`XMLHttpRequest.prototype.open`,
			`pushState`,
			`Element.prototype.setAttribute`,
			`href="` + prefix + `/_nuxt/entry.css"`,
			`src="` + prefix + `/js/flexible.js"`,
			`src="` + prefix + `/_nuxt/app.js"`,
			`href="//cdn.external.test/favicon.ico"`,
			`url('` + prefix + `/img/hero.png')`,
			`src="` + prefix + `/img/logo.png"`,
			`srcset="` + prefix + `/img/a.png 1x, ` + prefix + `/img/b.png 2x"`,
			`href="` + prefix + `/home"`,
			`href="/api/v1/mini-apps/1/proxy/already"`,
			`action="` + prefix + `/api/submit"`,
		} {
			if !strings.Contains(body, wantSub) {
				t.Fatalf("proxy HTML (%s) missing expected substring %q\nbody=%s", query, wantSub, body)
			}
		}
	}

	// 2. CSS rewriting
	cssReq := httptest.NewRequest(http.MethodGet, prefix+"/_nuxt/entry.css", nil)
	cssRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cssRec, cssReq)
	if cssRec.Code != http.StatusOK {
		t.Fatalf("proxy CSS status=%d", cssRec.Code)
	}
	cssBody := cssRec.Body.String()
	if !strings.Contains(cssBody, `@import "`+prefix+`/_nuxt/base.css"`) ||
		!strings.Contains(cssBody, `url("`+prefix+`/img/icon.svg")`) ||
		!strings.Contains(cssBody, `url(//cdn.external.test/a.png)`) {
		t.Fatalf("unexpected rewritten CSS: %s", cssBody)
	}

	// 3. Referer fallback routes /_nuxt/chunk.js and POST /api/mini/submit when Referer is same-host proxy
	refReq := httptest.NewRequest(http.MethodGet, "http://fdb.example.com/_nuxt/chunk.js", nil)
	refReq.Header.Set("Referer", "http://fdb.example.com"+prefix+"/")
	refRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK || !strings.Contains(refRec.Body.String(), "export const ok = true;") {
		t.Fatalf("Referer fallback GET failed: status=%d body=%s", refRec.Code, refRec.Body.String())
	}

	postRefReq := httptest.NewRequest(http.MethodPost, "http://fdb.example.com/api/mini/submit", strings.NewReader(`hello`))
	postRefReq.Header.Set("Referer", "http://fdb.example.com"+prefix+"/home")
	postRefRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(postRefRec, postRefReq)
	if postRefRec.Code != http.StatusOK || !strings.Contains(postRefRec.Body.String(), `"echo":"hello"`) {
		t.Fatalf("Referer fallback POST failed: status=%d body=%s", postRefRec.Code, postRefRec.Body.String())
	}

	// Cross-host Referer must NOT be forwarded
	crossReq := httptest.NewRequest(http.MethodGet, "http://fdb.example.com/_nuxt/chunk.js", nil)
	crossReq.Header.Set("Referer", "https://evil.other.com"+prefix+"/")
	crossRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-host Referer must be rejected (404), got %d", crossRec.Code)
	}

	// FaDianBao's own /api/v1/health must NEVER be hijacked by Referer fallback
	ownReq := httptest.NewRequest(http.MethodGet, "http://fdb.example.com/api/v1/health", nil)
	ownReq.Header.Set("Referer", "http://fdb.example.com"+prefix+"/")
	ownRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ownRec, ownReq)
	if ownRec.Code != http.StatusOK || !strings.Contains(ownRec.Body.String(), `"status":"ok"`) {
		t.Fatalf("FaDianBao /api/v1/health should not be hijacked, got %d %s", ownRec.Code, ownRec.Body.String())
	}

	// 4. Per-app AllowInsecureSSL against self-signed TLS server
	tlsUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("tls-ok"))
	}))
	defer tlsUpstream.Close()

	strictTLSApp := &models.MiniApp{
		Slug: "strict_tls", Title: "Strict TLS", BotUsername: "strict_tls_bot",
		URL: tlsUpstream.URL, Enabled: true, UseCompatProxy: true, AllowInsecureSSL: false,
	}
	_ = st.CreateMiniApp(context.Background(), strictTLSApp)
	strictRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(strictRec, httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/"+strconv.FormatInt(strictTLSApp.ID, 10)+"/proxy/", nil))
	if strictRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for self-signed TLS when allow_insecure_ssl=false, got %d", strictRec.Code)
	}

	strictTLSApp.AllowInsecureSSL = true
	_, _ = st.UpdateMiniApp(context.Background(), strictTLSApp)
	insecureRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(insecureRec, httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/"+strconv.FormatInt(strictTLSApp.ID, 10)+"/proxy/", nil))
	if insecureRec.Code != http.StatusOK || insecureRec.Body.String() != "tls-ok" {
		t.Fatalf("expected 200 tls-ok when allow_insecure_ssl=true, got %d %s", insecureRec.Code, insecureRec.Body.String())
	}
}

func TestMiniAppProxyRedirectAndSetCookieRewriting(t *testing.T) {
	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rel-redirect":
			w.Header().Add("Set-Cookie", "i18n_redirected=zh; Domain=.xwl1287.com; Path=/sub; Secure; HttpOnly; SameSite=None")
			w.Header().Add("Set-Cookie", "_fdb_ma_auth=spoofed; Path=/")
			w.Header().Set("Location", "/zh/home?tab=1")
			w.WriteHeader(http.StatusFound)
		case "/abs-same-redirect":
			w.Header().Set("Location", upstreamURL+"/dashboard?a=2")
			w.WriteHeader(http.StatusFound)
		case "/ext-redirect":
			w.Header().Set("Location", "https://external.partner.example/oauth")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL

	srv, st, _, _, _ := newRound6APITestServer(t)
	srv.allowLocalProxyTargetsForTest.Store(true)

	app := &models.MiniApp{
		Slug: "redir_demo", Title: "Redir Demo", BotUsername: "redir_demo_bot",
		URL: upstream.URL, Enabled: true, UseCompatProxy: true,
	}
	_ = st.CreateMiniApp(context.Background(), app)
	prefix := "/api/v1/mini-apps/" + strconv.FormatInt(app.ID, 10) + "/proxy"

	// 1. Relative 302 Location + Set-Cookie rewrite (main origin scopes Path=<proxyPrefix> instead of bare Path=/, strips Domain, SameSite=Lax, drops spoofed _fdb_ma_auth)
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, prefix+"/rel-redirect", nil))
	if rec1.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec1.Code)
	}
	if loc := rec1.Header().Get("Location"); loc != prefix+"/zh/home?tab=1" {
		t.Fatalf("expected rewritten relative Location %q, got %q", prefix+"/zh/home?tab=1", loc)
	}
	cookies := rec1.Header().Values("Set-Cookie")
	if len(cookies) != 1 {
		t.Fatalf("expected 1 sanitized Set-Cookie (spoofed _fdb_ma_auth dropped), got %v", cookies)
	}
	ck := cookies[0]
	if strings.Contains(strings.ToLower(ck), "domain=") ||
		strings.Contains(strings.ToLower(ck), "; secure") ||
		!strings.Contains(ck, "i18n_redirected=zh") ||
		!strings.Contains(ck, "HttpOnly") ||
		!strings.Contains(ck, "Path="+prefix) ||
		!strings.Contains(ck, "SameSite=Lax") {
		t.Fatalf("unexpected rewritten Set-Cookie: %q", ck)
	}

	// 2. Absolute same-origin 302 Location
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, prefix+"/abs-same-redirect", nil))
	if loc := rec2.Header().Get("Location"); loc != prefix+"/dashboard?a=2" {
		t.Fatalf("expected rewritten same-origin Location %q, got %q", prefix+"/dashboard?a=2", loc)
	}

	// 3. External redirect stays untouched (never open proxy)
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, prefix+"/ext-redirect", nil))
	if loc := rec3.Header().Get("Location"); loc != "https://external.partner.example/oauth" {
		t.Fatalf("expected external Location unchanged, got %q", loc)
	}
}

func TestMiniAppProxySSRFGuardAndAuthEnforcement(t *testing.T) {
	var localHits atomic.Int32
	localUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		if strings.Contains(r.Header.Get("Cookie"), miniAppAuthCookieName) {
			http.Error(w, "leaked internal cookie", http.StatusInternalServerError)
			return
		}
		if r.URL.Query().Get("fdb_proxy_token") != "" {
			http.Error(w, "leaked proxy token", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "leaked fdb bearer auth", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("secret-admin-ok"))
	}))
	defer localUpstream.Close()

	// 1. Unit test IP SSRF classifier directly
	blockedIPs := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.5", "192.168.1.10",
		"169.254.169.254", "0.0.0.0", "100.64.0.1",
		"::1", "fe80::1", "fc00::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
	}
	for _, raw := range blockedIPs {
		if !isSSRFBlockedIP(net.ParseIP(raw)) {
			t.Fatalf("expected IP %s to be blocked by SSRF guard", raw)
		}
	}
	if isSSRFBlockedIP(net.ParseIP("8.8.8.8")) {
		t.Fatalf("expected public IP 8.8.8.8 to be allowed")
	}

	// 2. Production SSRF enforcement (allowLocalProxyTargetsForTest == false)
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)

	for i, target := range []string{localUpstream.URL, "http://10.0.0.1/internal", "http://169.254.169.254/latest/meta-data", "http://localhost:8080/"} {
		ssrfApp := &models.MiniApp{
			Slug: "ssrf_" + strconv.Itoa(i), Title: "SSRF", BotUsername: "ssrf_bot_" + strconv.Itoa(i),
			URL: target, Enabled: true, UseCompatProxy: true,
		}
		_ = st.CreateMiniApp(context.Background(), ssrfApp)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/"+strconv.FormatInt(ssrfApp.ID, 10)+"/proxy/", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SSRF target %s MUST return 403, got %d %s", target, rec.Code, rec.Body.String())
		}
	}
	if localHits.Load() != 0 {
		t.Fatalf("SSRF guard leaked %d requests to local upstream!", localHits.Load())
	}

	// 3. Non-existent & disabled mini apps return 404
	notFoundRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(notFoundRec, httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/99999/proxy/", nil))
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown mini app, got %d", notFoundRec.Code)
	}

	disabledApp := &models.MiniApp{
		Slug: "disabled_app", Title: "Disabled", BotUsername: "disabled_bot_app",
		URL: localUpstream.URL, Enabled: false, UseCompatProxy: true,
	}
	_ = st.CreateMiniApp(context.Background(), disabledApp)
	disRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(disRec, httptest.NewRequest(http.MethodGet, "/api/v1/mini-apps/"+strconv.FormatInt(disabledApp.ID, 10)+"/proxy/", nil))
	if disRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled mini app, got %d", disRec.Code)
	}

	// 4. admin_only authorization: reject anon/member (403); accept ?fdb_proxy_token= (302 + HttpOnly cookie), cookie, and Bearer
	srv.allowLocalProxyTargetsForTest.Store(true)
	adminApp := &models.MiniApp{
		Slug: "admin_secret_app", Title: "Admin App", BotUsername: "admin_secret_bot",
		URL: localUpstream.URL, Enabled: true, Visibility: "admin_only", UseCompatProxy: true,
	}
	_ = st.CreateMiniApp(context.Background(), adminApp)
	adminPrefix := "/api/v1/mini-apps/" + strconv.FormatInt(adminApp.ID, 10) + "/proxy"

	// Anon -> 403
	anonRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(anonRec, httptest.NewRequest(http.MethodGet, adminPrefix+"/", nil))
	if anonRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for anon on admin_only app, got %d", anonRec.Code)
	}

	// Member Bearer -> 403
	memReq := httptest.NewRequest(http.MethodGet, adminPrefix+"/", nil)
	memReq.Header.Set("Authorization", "Bearer "+aliceTok)
	memRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(memRec, memReq)
	if memRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member on admin_only app, got %d", memRec.Code)
	}

	// Member query token -> 403
	memQRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(memQRec, httptest.NewRequest(http.MethodGet, adminPrefix+"/?fdb_proxy_token="+url.QueryEscape(aliceTok), nil))
	if memQRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member query token on admin_only app, got %d", memQRec.Code)
	}

	// Admin query token -> 302 redirect without token + sets HttpOnly _fdb_ma_auth cookie scoped to / (covers /proxy/, /hosted/, & referer assets)
	admQRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(admQRec, httptest.NewRequest(http.MethodGet, adminPrefix+"/?foo=bar&fdb_proxy_token="+url.QueryEscape(adminTok), nil))
	if admQRec.Code != http.StatusFound {
		t.Fatalf("expected 302 for admin ?fdb_proxy_token=, got %d %s", admQRec.Code, admQRec.Body.String())
	}
	if loc := admQRec.Header().Get("Location"); loc != adminPrefix+"/?foo=bar" {
		t.Fatalf("expected clean redirect %q, got %q", adminPrefix+"/?foo=bar", loc)
	}
	var authCookie *http.Cookie
	for _, ck := range admQRec.Result().Cookies() {
		if ck.Name == miniAppAuthCookieName {
			authCookie = ck
		}
	}
	expectedCookiePath := fmt.Sprintf("/api/v1/mini-apps/%d/", adminApp.ID)
	if authCookie == nil || !authCookie.HttpOnly || authCookie.Path != expectedCookiePath || authCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly SameSite=Lax cookie scoped to %q, got %+v", expectedCookiePath, authCookie)
	}

	// Follow-up request with _fdb_ma_auth cookie succeeds AND does NOT leak cookie upstream
	cookieReq := httptest.NewRequest(http.MethodGet, adminPrefix+"/", nil)
	cookieReq.AddCookie(authCookie)
	cookieRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK || cookieRec.Body.String() != "secret-admin-ok" {
		t.Fatalf("expected 200 with _fdb_ma_auth cookie, got %d %s", cookieRec.Code, cookieRec.Body.String())
	}

	// Direct Bearer admin token succeeds AND does NOT leak FaDianBao JWT upstream
	bearerReq := httptest.NewRequest(http.MethodGet, adminPrefix+"/", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+adminTok)
	bearerRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusOK || bearerRec.Body.String() != "secret-admin-ok" {
		t.Fatalf("expected 200 with admin Bearer token, got %d %s", bearerRec.Code, bearerRec.Body.String())
	}
}

func TestVoiceUploadSkipsSHA256DedupAndIsolatesStorage(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)

	uploadVoice := func(kind, filename string, payload []byte) (models.MediaFile, bool) {
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		part, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(payload)
		_ = mw.WriteField("kind", kind)
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &mp)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s failed: %d %s", kind, rec.Code, rec.Body.String())
		}
		var resp struct {
			File         models.MediaFile `json:"file"`
			Deduplicated bool             `json:"deduplicated"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.File, resp.Deduplicated
	}

	identicalVoiceBytes := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00short-silent-voice-sample-bytes")
	v1, dedup1 := uploadVoice("voice", "voice1.ogg", identicalVoiceBytes)
	v2, dedup2 := uploadVoice("voice", "voice2.ogg", identicalVoiceBytes)

	if dedup1 || dedup2 {
		t.Fatalf("voice uploads MUST NEVER deduplicate, got dedup1=%v dedup2=%v", dedup1, dedup2)
	}
	if v1.FileID == "" || v2.FileID == "" || v1.FileID == v2.FileID {
		t.Fatalf("expected two distinct file_ids for identical voice bytes, got %q and %q", v1.FileID, v2.FileID)
	}
	mf1, err := st.GetMediaFile(context.Background(), v1.FileID)
	if err != nil || mf1 == nil {
		t.Fatalf("GetMediaFile(v1): %v", err)
	}
	mf2, err := st.GetMediaFile(context.Background(), v2.FileID)
	if err != nil || mf2 == nil {
		t.Fatalf("GetMediaFile(v2): %v", err)
	}
	if mf1.StorageKey == mf2.StorageKey {
		t.Fatalf("expected isolated storage files for consecutive voice uploads, both got %q", mf1.StorageKey)
	}
	for _, sk := range []string{mf1.StorageKey, mf2.StorageKey} {
		if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(sk))); err != nil {
			t.Fatalf("expected voice storage file %s on disk: %v", sk, err)
		}
	}

	// Non-voice files with identical bytes MUST still deduplicate cleanly
	fileBytes := []byte("identical-regular-document-payload-for-dedup-check")
	f1, fDedup1 := uploadVoice("file", "doc1.txt", fileBytes)
	f2, fDedup2 := uploadVoice("file", "doc2.txt", fileBytes)
	if fDedup1 || !fDedup2 || f1.FileID != f2.FileID {
		t.Fatalf("expected regular file upload to still deduplicate, got f1=%s(%v) f2=%s(%v)", f1.FileID, fDedup1, f2.FileID, fDedup2)
	}
}
