package api

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/go-chi/chi/v5"
)

const (
	miniAppAuthCookieName     = "_fdb_ma_auth"
	miniAppProxyDefaultUA     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	miniAppProxyMaxRewriteLen = 4 << 20 // 4 MiB cap for HTML/CSS rewriting (P1-D4)
	miniAppProxyTimeout       = 30 * time.Second
)

var (
	errProxySSRFBlocked = errors.New("proxy target blocked by SSRF policy")

	rxMiniAppProxyRefererPath = regexp.MustCompile(`^/api/v1/mini-apps/([0-9]+)/proxy(?:/|$)`)
	rxHTMLHeadOpen            = regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>`)
	rxHTMLMetaCSP             = regexp.MustCompile(`(?is)<meta\b[^>]*\bhttp-equiv\s*=\s*["']?Content-Security-Policy(?:-Report-Only)?["']?[^>]*>`)
	rxHTMLAttrURL             = regexp.MustCompile(`(?i)(\b(?:href|src|action|poster|data-src)\s*=\s*)(["'])([^"']+)(["'])`)
	rxHTMLSrcset              = regexp.MustCompile(`(?i)(\bsrcset\s*=\s*)(["'])([^"']+)(["'])`)
	rxHTMLStyleBlock          = regexp.MustCompile(`(?is)(<style\b[^>]*>)(.*?)(</style>)`)
	rxCSSURL                  = regexp.MustCompile(`(?i)url\(\s*(["']?)([^)"'\s]+)(["']?)\s*\)`)
	rxCSSImport               = regexp.MustCompile(`(?i)(@import\s+)(["'])([^"']+)(["'])`)
)

// isSSRFBlockedIP reports whether ip belongs to any blocked IPv4 or IPv6 private, loopback,
// link-local, multicast, unspecified, CGNAT, benchmark, reserved, or IPv6 transition/reserved ranges.
func isSSRFBlockedIP(ip net.IP) bool {
	if isBlockedIP(ip) {
		return true
	}
	if ip.To4() != nil {
		return false
	}
	ip16 := ip.To16()
	if len(ip16) != 16 {
		return true
	}
	// IPv6 NAT64 64:ff9b::/96 & 64:ff9b:1::/48
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b {
		return true
	}
	// IPv6 discard 100::/64
	if ip16[0] == 0x01 && ip16[1] == 0x00 &&
		ip16[2] == 0 && ip16[3] == 0 && ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 {
		return true
	}
	// IPv6 6to4 2002::/16 (block deprecated 6to4 relay space outright)
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		return true
	}
	// IPv6 deprecated IPv4-compatible ::/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0 && ip16[9] == 0 && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 SIIT IPv4-translated ::ffff:0:0/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0xff && ip16[9] == 0xff && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 deprecated site-local fec0::/10
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0xc0 {
		return true
	}
	// IPv6 Teredo 2001:0000::/32 & Documentation 2001:db8::/32
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ((ip16[2] == 0x00 && ip16[3] == 0x00) || (ip16[2] == 0x0d && ip16[3] == 0xb8)) {
		return true
	}
	return false
}

func isSSRFBlockedHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	if h == "" || strings.ContainsRune(h, '%') {
		return true
	}
	h = strings.TrimRight(h, ".")
	if h == "" || h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") ||
		strings.HasSuffix(h, ".home.arpa") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return isSSRFBlockedIP(ip)
	}
	return false
}

func (s *Server) proxyDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if s.allowLocalProxyTargetsForTest.Load() {
		return dialer.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if isSSRFBlockedHostname(host) {
		return nil, errProxySSRFBlocked
	}
	if ip := net.ParseIP(host); ip != nil {
		if isSSRFBlockedIP(ip) {
			return nil, errProxySSRFBlocked
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("resolve upstream host %q: %w", host, err)
	}
	// Strictly validate EVERY resolved IP before dialing to defeat DNS rebinding / multi-A bypass.
	for _, ipAddr := range ips {
		if isSSRFBlockedIP(ipAddr.IP) {
			return nil, errProxySSRFBlocked
		}
	}
	var lastErr error
	for _, ipAddr := range ips {
		conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
		if dErr == nil {
			return conn, nil
		}
		lastErr = dErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("upstream dial failed")
}

func buildMiniAppTLSConfig(allowInsecureSSL bool, pinnedSSLSHA256 string) *tls.Config {
	pin := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(pinnedSSLSHA256), ":", ""))
	if !allowInsecureSSL && pin == "" {
		return nil
	}
	cfg := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // Explicitly opt-in per admin-whitelisted Mini App; pin verified below when configured.
	}
	if pin != "" {
		expectedBytes := []byte(pin)
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("upstream presented no TLS certificate for pinned verification")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			actualHex := hex.EncodeToString(sum[:])
			if subtle.ConstantTimeCompare([]byte(actualHex), expectedBytes) != 1 {
				return fmt.Errorf("upstream TLS certificate SHA-256 fingerprint mismatch")
			}
			return nil
		}
	}
	return cfg
}

func (s *Server) makeMiniAppProxyClient(allowInsecureSSL bool, pinnedSSLSHA256 string) *http.Client {
	tr := &http.Transport{
		DialContext:           s.proxyDialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true, // We explicitly manage gzip/deflate so non-HTML streams zero-copy
		TLSClientConfig:       buildMiniAppTLSConfig(allowInsecureSSL, pinnedSSLSHA256),
	}
	return &http.Client{
		Transport: tr,
		Timeout:   miniAppProxyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *Server) getMiniAppProxyClient(allowInsecureSSL bool, pinnedSSLSHA256 string) *http.Client {
	s.miniAppProxyOnce.Do(func() {
		s.miniAppProxySafeClient = s.makeMiniAppProxyClient(false, "")
		s.miniAppProxyInsecureClient = s.makeMiniAppProxyClient(true, "")
	})
	pin := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(pinnedSSLSHA256), ":", ""))
	if pin != "" {
		s.miniAppProxyPinnedMu.Lock()
		defer s.miniAppProxyPinnedMu.Unlock()
		if s.miniAppProxyPinnedClients == nil {
			s.miniAppProxyPinnedClients = make(map[string]*http.Client)
		}
		if cli, ok := s.miniAppProxyPinnedClients[pin]; ok {
			return cli
		}
		cli := s.makeMiniAppProxyClient(true, pin)
		if len(s.miniAppProxyPinnedClients) >= 64 {
			s.miniAppProxyPinnedClients = make(map[string]*http.Client)
		}
		s.miniAppProxyPinnedClients[pin] = cli
		return cli
	}
	if allowInsecureSSL {
		return s.miniAppProxyInsecureClient
	}
	return s.miniAppProxySafeClient
}

func (s *Server) parseRawJWTClaims(ctx context.Context, raw string) (*Claims, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	claims, err := s.parseHS256Claims(raw)
	if err != nil {
		return nil, false
	}
	if claims.SessionID != "" {
		revoked, revErr := s.store.IsSessionRevoked(ctx, claims.SessionID)
		if revErr != nil || revoked {
			return nil, false
		}
	}
	u, err := s.store.GetUserByUID(ctx, claims.UID)
	if err != nil || u == nil || u.Status != "active" || u.IsFrozen() {
		return nil, false
	}
	claims.Role = u.Role
	return claims, true
}

func isRequestHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func stripProxyTokenQuery(rawQuery string) string {
	if rawQuery == "" || (!strings.Contains(rawQuery, "fdb_proxy_token") && !strings.Contains(rawQuery, "fdb_proxy_ticket")) {
		return rawQuery
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	q.Del("fdb_proxy_token")
	q.Del("fdb_proxy_ticket")
	return q.Encode()
}

func stripInternalCookie(cookieHeader string) string {
	if cookieHeader == "" || !strings.Contains(cookieHeader, miniAppAuthCookieName) {
		return cookieHeader
	}
	parts := strings.Split(cookieHeader, ";")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		name := trimmed
		if eq >= 0 {
			name = strings.TrimSpace(trimmed[:eq])
		}
		if name == miniAppAuthCookieName {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "; ")
}

func isFaDianBaoOwnPath(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	lower := strings.ToLower(p)
	slashPrefixes := []string{
		"/api/v1/",
		"/uploads/",
		"/assets/",
		"/img-apple-64/",
	}
	for _, pref := range slashPrefixes {
		if strings.HasPrefix(lower, pref) {
			return true
		}
	}
	dirOrExact := []string{
		"/admin",
		"/showcase",
		"/downloads",
		"/updates",
		"/stickers",
		"/ws",
		"/health",
	}
	for _, pref := range dirOrExact {
		if lower == pref || strings.HasPrefix(lower, pref+"/") {
			return true
		}
	}
	filePrefixes := []string{
		"/favicon",
		"/serviceworker",
	}
	for _, pref := range filePrefixes {
		if strings.HasPrefix(lower, pref) {
			return true
		}
	}
	exactFiles := []string{
		"/site.webmanifest",
		"/sw.js",
		"/compattest.js",
		"/redirect.js",
		"/initialchat.js",
		"/fdb-logo.tgs",
		"/fdb-version.json",
	}
	for _, f := range exactFiles {
		if lower == f {
			return true
		}
	}
	return false
}

func normalizeHostDefaultPort(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimSuffix(h, ":80")
	h = strings.TrimSuffix(h, ":443")
	return h
}

func (s *Server) isTrustedProxyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	cidrs := parseTrustedProxyCIDRs(s.cfg.TrustedProxyCIDRs)
	return isTrustedProxyIP(ip, cidrs, len(cidrs) > 0)
}

func (s *Server) sameOriginRefererHost(refHost string, r *http.Request) bool {
	rh := normalizeHostDefaultPort(refHost)
	if rh == "" {
		return false
	}
	if rh == normalizeHostDefaultPort(r.Host) {
		return true
	}
	if s.isTrustedProxyRequest(r) {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			first := strings.TrimSpace(strings.Split(xfh, ",")[0])
			if rh == normalizeHostDefaultPort(first) {
				return true
			}
		}
	}
	return false
}

// isFdbIssuedJWT returns true if raw is a JWT signed with our JWTSecret (even if expired or revoked)
// so we NEVER leak FDB session tokens to third-party Mini-App upstreams.
func (s *Server) isFdbIssuedJWT(raw string) bool {
	raw = strings.TrimSpace(raw)
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return false
	}
	if _, err := s.parseHS256Claims(raw); err == nil {
		return true
	}
	// Check HS256 signature directly even if expired!
	if s.verifyHS256Signature(parts[0]+"."+parts[1], parts[2]) {
		return true
	}
	return false
}

// miniAppProxyRefererMiddleware transparently forwards SPA root-relative asset and API calls
// (e.g. Nuxt/Vite dynamic ES imports `/_nuxt/chunk.js`, `/js/flexible.js`, `/img/*`, `/api/*`)
// when they do not collide with FaDianBao's own routes and carry a same-host Referer under
// `/api/v1/mini-apps/{id}/proxy`.
func (s *Server) miniAppProxyRefererMiddleware(next http.Handler) http.Handler {
	return s.miniAppProxyRefererMiddlewareWithLimiter(nil)(next)
}

func (s *Server) miniAppProxyRefererMiddlewareWithLimiter(limiter *IPRateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ref := strings.TrimSpace(r.Header.Get("Referer"))
			if ref == "" || !strings.Contains(ref, "/api/v1/mini-apps/") || isFaDianBaoOwnPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			refURL, err := url.Parse(ref)
			if err != nil || !s.sameOriginRefererHost(refURL.Host, r) {
				next.ServeHTTP(w, r)
				return
			}
			m := rxMiniAppProxyRefererPath.FindStringSubmatch(refURL.Path)
			if len(m) != 2 {
				next.ServeHTTP(w, r)
				return
			}
			id, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil || id <= 0 {
				next.ServeHTTP(w, r)
				return
			}
			if limiter != nil && r.Method != http.MethodOptions {
				key := "miniapp_proxy:" + limiter.clientIP(r)
				if ok, retryAfter := limiter.Allow(key); !ok {
					w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
					writeErr(w, http.StatusTooManyRequests, "请求过于频繁，请稍后重试")
					return
				}
			}
			s.serveMiniAppProxyByID(w, r, id, r.URL.Path)
		})
	}
}

// handleMiniAppProxy serves ALL /api/v1/mini-apps/{id}/proxy and /api/v1/mini-apps/{id}/proxy/*.
func (s *Server) handleMiniAppProxy(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}
	s.serveMiniAppProxyByID(w, r, id, "")
}

func (s *Server) isMiniAppSandboxOrigin(r *http.Request) bool {
	sandbox := strings.TrimSpace(s.cfg.MiniAppSandboxBaseURL)
	if sandbox == "" || r == nil {
		return false
	}
	u, err := url.Parse(sandbox)
	if err != nil || u.Host == "" {
		return false
	}
	sandboxHost := normalizeHostDefaultPort(u.Host)
	if normalizeHostDefaultPort(r.Host) == sandboxHost {
		return true
	}
	if s.isTrustedProxyRequest(r) {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			first := strings.TrimSpace(strings.Split(xfh, ",")[0])
			if normalizeHostDefaultPort(first) == sandboxHost {
				return true
			}
		}
	}
	return false
}

func (s *Server) miniAppSandboxURL(relOrAbs string) string {
	raw := strings.TrimSpace(relOrAbs)
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return raw
	}
	sandbox := strings.TrimRight(strings.TrimSpace(s.cfg.MiniAppSandboxBaseURL), "/")
	if sandbox == "" {
		return raw
	}
	return sandbox + raw
}

func (s *Server) serveMiniAppProxyByID(w http.ResponseWriter, r *http.Request, id int64, upstreamPathOverride string) {
	optClaims, _, _ := s.parseMiniAppRequestClaimsForApp(r, id)
	if !s.checkFeature(r.Context(), optClaims, "allow_mini_apps") {
		writeErr(w, http.StatusForbidden, "管理员已关闭小程序功能")
		return
	}
	app, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || app == nil || !app.Enabled {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}

	proxyPrefix := fmt.Sprintf("/api/v1/mini-apps/%d/proxy", app.ID)
	isSandbox := s.isMiniAppSandboxOrigin(r)

	// Admin-only Mini App authorization:
	// Accept Authorization: Bearer <jwt>, ?fdb_proxy_token=<jwt>, or HttpOnly cookie _fdb_ma_auth.
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	bearerIsFdbJWT := false
	var bearerClaims *Claims
	if strings.HasPrefix(authHdr, "Bearer ") {
		rawTok := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		if c, ok := s.parseRawJWTClaims(r.Context(), rawTok); ok {
			bearerClaims = c
			bearerIsFdbJWT = true
		} else if s.isFdbIssuedJWT(rawTok) {
			// Strip even revoked/expired FDB JWTs so they NEVER leak to third-party upstreams!
			bearerIsFdbJWT = true
		}
	}

	if strings.EqualFold(app.Visibility, "admin_only") {
		queryTicket := strings.TrimSpace(r.URL.Query().Get("fdb_proxy_ticket"))
		if queryTicket != "" {
			if c, ok := s.redeemMiniAppProxyTicket(r.Context(), queryTicket, app.ID); ok && models.IsAdminRole(c.Role) {
				if sErr := s.setMiniAppScopedSessionCookie(w, r, app.ID, c); sErr != nil {
					writeErr(w, http.StatusInternalServerError, "failed to set mini app session")
					return
				}
				cleanPath := r.URL.Path
				if cleanQuery := stripProxyTokenQuery(r.URL.RawQuery); cleanQuery != "" {
					cleanPath += "?" + cleanQuery
				}
				w.Header().Del("X-Frame-Options")
				w.Header().Set("Referrer-Policy", "same-origin")
				http.Redirect(w, r, cleanPath, http.StatusFound)
				return
			}
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}
		queryTok := strings.TrimSpace(r.URL.Query().Get("fdb_proxy_token"))
		if queryTok != "" {
			if c, ok := s.parseRawJWTClaims(r.Context(), queryTok); ok && models.IsAdminRole(c.Role) {
				// Convert legacy ?fdb_proxy_token= into an app-scoped signed session cookie (never storing raw main Bearer JWT).
				if sErr := s.setMiniAppScopedSessionCookie(w, r, app.ID, c); sErr != nil {
					writeErr(w, http.StatusInternalServerError, "failed to set mini app session")
					return
				}
				cleanPath := r.URL.Path
				if cleanQuery := stripProxyTokenQuery(r.URL.RawQuery); cleanQuery != "" {
					cleanPath += "?" + cleanQuery
				}
				w.Header().Del("X-Frame-Options")
				w.Header().Set("Referrer-Policy", "same-origin")
				http.Redirect(w, r, cleanPath, http.StatusFound)
				return
			}
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}

		isAdmin := bearerClaims != nil && models.IsAdminRole(bearerClaims.Role)
		if !isAdmin {
			if ck, ckErr := r.Cookie(miniAppAuthCookieName); ckErr == nil && ck != nil {
				if c, ok := s.parseMiniAppAuthCookie(r.Context(), ck.Value, app.ID); ok && models.IsAdminRole(c.Role) {
					isAdmin = true
				}
			}
		}
		if !isAdmin {
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}
	}

	rawTargetURL := strings.TrimSpace(app.URL)
	if rawTargetURL == "" {
		rawTargetURL = strings.TrimSpace(app.FallbackURL)
	}
	if strings.HasPrefix(rawTargetURL, "/api/v1/mini-apps/") {
		w.Header().Del("X-Frame-Options")
		w.Header().Set("Referrer-Policy", "same-origin")
		http.Redirect(w, r, rawTargetURL, http.StatusFound)
		return
	}
	baseURL, err := url.Parse(rawTargetURL)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Hostname() == "" {
		writeErr(w, http.StatusBadGateway, "invalid mini app target url")
		return
	}

	// Upfront SSRF check before opening any upstream request (DialContext also enforces on every resolved IP).
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(baseURL.Hostname()) {
		writeErr(w, http.StatusForbidden, "target host blocked by SSRF policy")
		return
	}

	// Resolve upstream target path and query safely without allowing host override.
	cleanInQuery := stripProxyTokenQuery(r.URL.RawQuery)
	var targetPath string
	var targetQuery string
	if upstreamPathOverride != "" {
		targetPath = upstreamPathOverride
		targetQuery = cleanInQuery
	} else {
		rest := strings.TrimPrefix(r.URL.Path, proxyPrefix)
		if rest == "" || rest == "/" {
			targetPath = baseURL.Path
			if targetPath == "" {
				targetPath = "/"
			}
			if cleanInQuery != "" && baseURL.RawQuery != "" {
				targetQuery = baseURL.RawQuery + "&" + cleanInQuery
			} else if cleanInQuery != "" {
				targetQuery = cleanInQuery
			} else {
				targetQuery = baseURL.RawQuery
			}
		} else {
			targetPath = rest
			targetQuery = cleanInQuery
		}
	}
	if !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}
	for strings.HasPrefix(targetPath, "//") {
		targetPath = targetPath[1:]
	}

	targetURL := &url.URL{
		Scheme:   baseURL.Scheme,
		Host:     baseURL.Host,
		Path:     targetPath,
		RawQuery: targetQuery,
	}
	targetOrigin := baseURL.Scheme + "://" + baseURL.Host

	var body io.Reader
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Body != nil {
		body = r.Body
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "failed to create upstream request")
		return
	}
	if body != nil && r.ContentLength > 0 {
		upReq.ContentLength = r.ContentLength
	}
	upReq.Host = targetURL.Host

	// Copy safe incoming request headers while preventing hop-by-hop / internal credential leakage.
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		switch lk {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailers", "transfer-encoding", "upgrade",
			"host", "origin", "referer", "accept-encoding",
			"x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip",
			"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest":
			continue
		case "authorization":
			if bearerIsFdbJWT {
				continue
			}
		case "cookie":
			for _, v := range vals {
				if filtered := stripInternalCookie(v); filtered != "" {
					upReq.Header.Add("Cookie", filtered)
				}
			}
			continue
		}
		for _, v := range vals {
			upReq.Header.Add(k, v)
		}
	}

	inUA := strings.TrimSpace(r.Header.Get("User-Agent"))
	if inUA != "" && strings.Contains(inUA, "Mozilla/") && !strings.Contains(inUA, "Go-http-client") {
		upReq.Header.Set("User-Agent", inUA)
	} else {
		upReq.Header.Set("User-Agent", miniAppProxyDefaultUA)
	}
	if strings.TrimSpace(upReq.Header.Get("Accept-Language")) == "" {
		upReq.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	}
	upReq.Header.Set("Accept-Encoding", "gzip, deflate")
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		upReq.Header.Set("Origin", targetOrigin)
	}
	upReq.Header.Set("Referer", rewriteIncomingReferer(r.Header.Get("Referer"), proxyPrefix, targetOrigin, targetPath))

	client := s.getMiniAppProxyClient(app.AllowInsecureSSL, app.PinnedSSLSHA256)
	resp, err := client.Do(upReq)
	if err != nil {
		if errors.Is(err, errProxySSRFBlocked) {
			writeErr(w, http.StatusForbidden, "target host blocked by SSRF policy")
			return
		}
		writeErr(w, http.StatusBadGateway, "upstream mini app unreachable")
		return
	}
	defer resp.Body.Close()

	// Strip restrictive framing / CSP / HSTS / hop-by-hop headers (including defaults set by securityHeadersMiddleware).
	w.Header().Del("X-Frame-Options")
	w.Header().Del("Content-Security-Policy")
	w.Header().Del("Content-Security-Policy-Report-Only")
	w.Header().Del("Cross-Origin-Embedder-Policy")
	w.Header().Del("Cross-Origin-Opener-Policy")
	w.Header().Del("Strict-Transport-Security")
	w.Header().Del("Transfer-Encoding")

	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	willRewriteBody := r.Method != http.MethodHead &&
		resp.StatusCode != http.StatusNoContent &&
		resp.StatusCode != http.StatusNotModified &&
		(mediaType == "text/html" || mediaType == "application/xhtml+xml" || mediaType == "text/css")

	inHTTPS := isRequestHTTPS(r)
	cookieScopePath := proxyPrefix
	if isSandbox {
		cookieScopePath = "/"
	}

	for k, vals := range resp.Header {
		lk := strings.ToLower(k)
		switch lk {
		case "x-frame-options",
			"content-security-policy",
			"content-security-policy-report-only",
			"cross-origin-embedder-policy",
			"cross-origin-opener-policy",
			"strict-transport-security",
			"transfer-encoding",
			"connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailers", "upgrade",
			"cross-origin-resource-policy",
			"referrer-policy":
			continue
		case "content-length", "content-encoding", "etag":
			if willRewriteBody {
				continue
			}
		case "set-cookie":
			for _, rawCK := range vals {
				if rewritten := rewriteProxySetCookie(rawCK, inHTTPS, cookieScopePath); rewritten != "" {
					w.Header().Add("Set-Cookie", rewritten)
				}
			}
			continue
		case "location":
			if resp.StatusCode >= 300 && resp.StatusCode < 400 && len(vals) > 0 {
				w.Header().Set("Location", rewriteProxyLocation(vals[0], proxyPrefix, baseURL, targetURL))
				continue
			}
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}

	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("Referrer-Policy", "same-origin")
	if !isSandbox {
		// R18-D3: Enforce opaque-origin CSP sandbox (strictly NO allow-same-origin) when served on main origin
		// so Mini Apps cannot read main-origin localStorage (fdb_token, fdb_admin_session_v3) or window.parent.document.
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-modals; base-uri 'self'; object-src 'none'")
	}

	if !willRewriteBody {
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
		return
	}

	rawBody, err := readPossiblyCompressedBody(resp.Body, resp.Header.Get("Content-Encoding"), miniAppProxyMaxRewriteLen)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "failed to read upstream body")
		return
	}

	var outBytes []byte
	if mediaType == "text/css" {
		outBytes = []byte(rewriteMiniAppCSS(string(rawBody), proxyPrefix, baseURL))
	} else {
		outBytes = []byte(rewriteMiniAppHTML(string(rawBody), proxyPrefix, baseURL))
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(outBytes)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(outBytes)
}

func rewriteIncomingReferer(rawRef, proxyPrefix, targetOrigin, fallbackPath string) string {
	if rawRef != "" {
		if u, err := url.Parse(rawRef); err == nil && strings.HasPrefix(u.Path, proxyPrefix) {
			sub := strings.TrimPrefix(u.Path, proxyPrefix)
			if sub == "" {
				sub = "/"
			}
			if !strings.HasPrefix(sub, "/") {
				sub = "/" + sub
			}
			out := targetOrigin + sub
			if q := stripProxyTokenQuery(u.RawQuery); q != "" {
				out += "?" + q
			}
			return out
		}
	}
	if fallbackPath == "" {
		fallbackPath = "/"
	}
	return targetOrigin + fallbackPath
}

func isSameUpstreamHost(cand, base *url.URL) bool {
	if cand == nil || base == nil {
		return false
	}
	if !strings.EqualFold(cand.Hostname(), base.Hostname()) {
		return false
	}
	effectivePort := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	cp := effectivePort(cand)
	bp := effectivePort(base)
	if cp == bp {
		return true
	}
	// Allow http <-> https standard-port redirects on the exact same hostname.
	return (cp == "80" || cp == "443") && (bp == "80" || bp == "443")
}

func rewriteProxyLocation(rawLoc, proxyPrefix string, baseURL, targetURL *url.URL) string {
	loc := strings.TrimSpace(rawLoc)
	if loc == "" {
		return loc
	}
	if strings.HasPrefix(loc, proxyPrefix+"/") || loc == proxyPrefix {
		return loc
	}
	// Protocol-relative //host/path
	if strings.HasPrefix(loc, "//") {
		if parsed, err := url.Parse(baseURL.Scheme + ":" + loc); err == nil && isSameUpstreamHost(parsed, baseURL) {
			return buildProxiedURLFromParsed(proxyPrefix, parsed)
		}
		return loc
	}
	// Root-relative /path
	if strings.HasPrefix(loc, "/") {
		return proxyPrefix + loc
	}
	// Absolute http(s)://...
	lower := strings.ToLower(loc)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		parsed, err := url.Parse(loc)
		if err != nil {
			return loc
		}
		if isSameUpstreamHost(parsed, baseURL) {
			return buildProxiedURLFromParsed(proxyPrefix, parsed)
		}
		// External different domain redirect: leave untouched (never become an open proxy).
		return loc
	}
	// Relative path without leading slash (e.g. "login" or "./zh")
	if resolved, err := targetURL.Parse(loc); err == nil && isSameUpstreamHost(resolved, baseURL) {
		return buildProxiedURLFromParsed(proxyPrefix, resolved)
	}
	return loc
}

func buildProxiedURLFromParsed(proxyPrefix string, u *url.URL) string {
	p := u.Path
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	out := proxyPrefix + p
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + u.Fragment
	}
	return out
}

func rewriteProxySetCookie(raw string, incomingHTTPS bool, scopedPath string) string {
	parts := strings.Split(raw, ";")
	if len(parts) == 0 {
		return ""
	}
	nv := strings.TrimSpace(parts[0])
	if nv == "" {
		return ""
	}
	if eq := strings.IndexByte(nv, '='); eq > 0 {
		if strings.EqualFold(strings.TrimSpace(nv[:eq]), miniAppAuthCookieName) {
			// Prevent upstream site from overwriting FaDianBao's internal admin auth cookie.
			return ""
		}
	}
	out := []string{nv}
	for _, attr := range parts[1:] {
		t := strings.TrimSpace(attr)
		if t == "" {
			continue
		}
		lt := strings.ToLower(t)
		switch {
		case strings.HasPrefix(lt, "domain="):
			continue
		case strings.HasPrefix(lt, "path="):
			continue
		case strings.HasPrefix(lt, "samesite="):
			continue
		case lt == "secure":
			if incomingHTTPS {
				out = append(out, "Secure")
			}
			continue
		case lt == "partitioned":
			if incomingHTTPS {
				out = append(out, "Partitioned")
			}
			continue
		default:
			out = append(out, t)
		}
	}
	if strings.TrimSpace(scopedPath) == "" {
		scopedPath = "/"
	}
	out = append(out, "Path="+scopedPath, "SameSite=Lax")
	return strings.Join(out, "; ")
}

func readPossiblyCompressedBody(r io.Reader, contentEncoding string, maxBytes int64) ([]byte, error) {
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch enc {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		return io.ReadAll(io.LimitReader(gz, maxBytes))
	case "deflate":
		raw, err := io.ReadAll(io.LimitReader(r, maxBytes))
		if err != nil {
			return nil, err
		}
		// HTTP deflate is RFC 1950 zlib-wrapped; fall back to raw RFC 1951 deflate if needed.
		if zr, zErr := zlib.NewReader(bytes.NewReader(raw)); zErr == nil {
			defer zr.Close()
			if dec, rErr := io.ReadAll(io.LimitReader(zr, maxBytes)); rErr == nil {
				return dec, nil
			}
		}
		fr := flate.NewReader(bytes.NewReader(raw))
		defer fr.Close()
		return io.ReadAll(io.LimitReader(fr, maxBytes))
	default:
		return io.ReadAll(io.LimitReader(r, maxBytes))
	}
}

func rewriteMiniAppURLValue(rawVal, proxyPrefix string, baseURL *url.URL) string {
	val := rawVal
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return val
	}
	// Never double-prefix already proxied paths or non-HTTP schemes.
	if trimmed == proxyPrefix || strings.HasPrefix(trimmed, proxyPrefix+"/") || strings.HasPrefix(trimmed, "/api/v1/mini-apps/") {
		return val
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "blob:") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(trimmed, "#") {
		return val
	}
	// Protocol-relative URL: leave external //cdn/... untouched; rewrite only if matching exact upstream host.
	if strings.HasPrefix(trimmed, "//") {
		if parsed, err := url.Parse(baseURL.Scheme + ":" + trimmed); err == nil && isSameUpstreamHost(parsed, baseURL) {
			return buildProxiedURLFromParsed(proxyPrefix, parsed)
		}
		return val
	}
	// Root-relative URL: /_nuxt/app.js -> /api/v1/mini-apps/{id}/proxy/_nuxt/app.js
	if strings.HasPrefix(trimmed, "/") {
		return proxyPrefix + trimmed
	}
	// Exact upstream origin URL: https://xwl1287.com/... -> /api/v1/mini-apps/{id}/proxy/...
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if parsed, err := url.Parse(trimmed); err == nil && isSameUpstreamHost(parsed, baseURL) {
			return buildProxiedURLFromParsed(proxyPrefix, parsed)
		}
	}
	return val
}

func rewriteMiniAppCSS(css, proxyPrefix string, baseURL *url.URL) string {
	out := rxCSSURL.ReplaceAllStringFunc(css, func(m string) string {
		sub := rxCSSURL.FindStringSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		q1, rawURL, q2 := sub[1], sub[2], sub[3]
		rewritten := rewriteMiniAppURLValue(rawURL, proxyPrefix, baseURL)
		if rewritten == rawURL {
			return m
		}
		return "url(" + q1 + rewritten + q2 + ")"
	})
	out = rxCSSImport.ReplaceAllStringFunc(out, func(m string) string {
		sub := rxCSSImport.FindStringSubmatch(m)
		if len(sub) != 5 {
			return m
		}
		prefix, q1, rawURL, q2 := sub[1], sub[2], sub[3], sub[4]
		rewritten := rewriteMiniAppURLValue(rawURL, proxyPrefix, baseURL)
		if rewritten == rawURL {
			return m
		}
		return prefix + q1 + rewritten + q2
	})
	return out
}

func buildMiniAppRuntimeShimScript(proxyPrefix string, baseURL *url.URL) string {
	prefixJSON, _ := json.Marshal(proxyPrefix)
	hostJSON, _ := json.Marshal(strings.ToLower(baseURL.Host))
	hostnameJSON, _ := json.Marshal(strings.ToLower(baseURL.Hostname()))
	stdPort := baseURL.Port() == "" || baseURL.Port() == "80" || baseURL.Port() == "443"
	stdPortStr := "false"
	if stdPort {
		stdPortStr = "true"
	}
	return `<script data-fdb-proxy-shim="1">(function(){if(window.__FDB_PROXY_SHIM__)return;window.__FDB_PROXY_SHIM__=true;var P=` + string(prefixJSON) + `,H=` + string(hostJSON) + `,HN=` + string(hostnameJSON) + `,SP=` + stdPortStr + `;` +
		`function sameHost(u){var uh=u.host.toLowerCase();if(uh===H)return true;return SP&&u.hostname.toLowerCase()===HN&&(!u.port||u.port==="80"||u.port==="443");}` +
		`function rw(u){try{if(u==null)return u;if(typeof URL!=="undefined"&&u instanceof URL)u=u.href;if(typeof u!=="string")return u;var s=u.trim();if(!s||s===P||s.indexOf(P+"/")===0||s.indexOf("/api/v1/mini-apps/")===0)return u;var l=s.toLowerCase();if(l.indexOf("data:")===0||l.indexOf("blob:")===0||l.indexOf("javascript:")===0||l.indexOf("mailto:")===0||s.charAt(0)==="#")return u;` +
		`if(s.indexOf("//")===0){var p0=new URL(window.location.protocol+s);if(sameHost(p0)){return P+(p0.pathname||"/")+p0.search+p0.hash;}return u;}` +
		`if(s.charAt(0)==="/")return P+s;` +
		`if(l.indexOf("http://")===0||l.indexOf("https://")===0){var p1=new URL(s);if(sameHost(p1)){return P+(p1.pathname||"/")+p1.search+p1.hash;}}` +
		`}catch(_){}return u;}` +
		`if(typeof window.fetch==="function"){var origFetch=window.fetch;window.fetch=function(input,init){try{if(typeof input==="string"||(typeof URL!=="undefined"&&input instanceof URL)){input=rw(input);}else if(input&&typeof input.url==="string"){var nu=rw(input.url);if(nu!==input.url){input=new Request(nu,input);}}}catch(_){}return origFetch.call(this,input,init);};}` +
		`if(typeof XMLHttpRequest!=="undefined"&&XMLHttpRequest.prototype&&XMLHttpRequest.prototype.open){var origOpen=XMLHttpRequest.prototype.open;XMLHttpRequest.prototype.open=function(m,u){arguments[1]=rw(u);return origOpen.apply(this,arguments);};}` +
		`if(window.history){["pushState","replaceState"].forEach(function(fn){var orig=window.history[fn];if(typeof orig==="function"){window.history[fn]=function(st,ti,url){if(typeof url==="string"&&url.length>0){arguments[2]=rw(url);}return orig.apply(this,arguments);};}});}` +
		`if(typeof Element!=="undefined"&&Element.prototype&&Element.prototype.setAttribute){var origSetAttr=Element.prototype.setAttribute;Element.prototype.setAttribute=function(name,val){if(typeof name==="string"&&typeof val==="string"){var ln=name.toLowerCase();if(ln==="src"||ln==="href"||ln==="action"||ln==="poster"){val=rw(val);}}return origSetAttr.call(this,name,val);};}` +
		`try{[[window.HTMLScriptElement,"src"],[window.HTMLLinkElement,"href"],[window.HTMLImageElement,"src"],[window.HTMLSourceElement,"src"]].forEach(function(pair){var C=pair[0],prop=pair[1];if(!C||!C.prototype)return;var d=Object.getOwnPropertyDescriptor(C.prototype,prop);if(d&&d.set&&d.configurable){Object.defineProperty(C.prototype,prop,{configurable:true,enumerable:d.enumerable,get:d.get,set:function(v){d.set.call(this,typeof v==="string"?rw(v):v);}});}});}catch(_){}` +
		`})();</script>`
}

func rewriteMiniAppHTML(htmlStr, proxyPrefix string, baseURL *url.URL) string {
	// 1. Strip meta CSP tags that would block iframe rendering or our same-origin runtime shim.
	out := rxHTMLMetaCSP.ReplaceAllString(htmlStr, "")

	// 2. Rewrite inline <style> blocks.
	out = rxHTMLStyleBlock.ReplaceAllStringFunc(out, func(m string) string {
		sub := rxHTMLStyleBlock.FindStringSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		return sub[1] + rewriteMiniAppCSS(sub[2], proxyPrefix, baseURL) + sub[3]
	})

	// 3. Rewrite root-relative and exact upstream-origin URL attributes (href, src, action, poster, data-src).
	out = rxHTMLAttrURL.ReplaceAllStringFunc(out, func(m string) string {
		sub := rxHTMLAttrURL.FindStringSubmatch(m)
		if len(sub) != 5 {
			return m
		}
		attrPrefix, q1, val, q2 := sub[1], sub[2], sub[3], sub[4]
		rewritten := rewriteMiniAppURLValue(val, proxyPrefix, baseURL)
		if rewritten == val {
			return m
		}
		return attrPrefix + q1 + rewritten + q2
	})

	// 4. Rewrite srcset attribute entries.
	out = rxHTMLSrcset.ReplaceAllStringFunc(out, func(m string) string {
		sub := rxHTMLSrcset.FindStringSubmatch(m)
		if len(sub) != 5 {
			return m
		}
		attrPrefix, q1, val, q2 := sub[1], sub[2], sub[3], sub[4]
		entries := strings.Split(val, ",")
		changed := false
		for i, entry := range entries {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) == 0 {
				continue
			}
			rewritten := rewriteMiniAppURLValue(fields[0], proxyPrefix, baseURL)
			if rewritten != fields[0] {
				fields[0] = rewritten
				entries[i] = strings.Join(fields, " ")
				changed = true
			}
		}
		if !changed {
			return m
		}
		return attrPrefix + q1 + strings.Join(entries, ", ") + q2
	})

	// 5. Inject runtime shim immediately after <head> (or at start of document if no <head>).
	shim := buildMiniAppRuntimeShimScript(proxyPrefix, baseURL)
	if loc := rxHTMLHeadOpen.FindStringIndex(out); loc != nil {
		out = out[:loc[1]] + shim + out[loc[1]:]
	} else {
		out = shim + out
	}
	return out
}
