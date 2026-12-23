package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/tg"
)

const (
	webPageMaxRedirects    = 3
	webPageMaxHTMLBytes    = 512 << 10 // 512 KB
	webPageMaxImageBytes   = 2 << 20   // 2 MB
	webPageMaxImageDim     = 8192
	webPageCacheTTL        = 10 * time.Minute
	webPageCacheMaxEntries = 512
	webPageFetchTimeout    = 5 * time.Second
	webPageSendTimeout     = 3 * time.Second
)

var (
	reWebPageSchemePrefix = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
	reWebPageExtractURL   = regexp.MustCompile(`https?://[^\s<>"{}|\\^\x60\[\]]+`)

	strictSSRFClientOnce sync.Once
	strictSSRFClient     *http.Client

	webPagePreviewTestClientMu sync.RWMutex
	webPagePreviewTestClient   *http.Client

	webPagePreviewCacheMu sync.RWMutex
	webPagePreviewCache   = map[string]cachedWebPageEntry{}
)

type webPagePreviewData struct {
	URL         string `json:"url"`
	DisplayURL  string `json:"display_url,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	SiteName    string `json:"site_name,omitempty"`
	ImageURL    string `json:"image_url,omitempty"`
	ImageFileID string `json:"image_file_id,omitempty"`
	ImageWidth  int    `json:"image_width,omitempty"`
	ImageHeight int    `json:"image_height,omitempty"`
	ImageSize   int    `json:"image_size,omitempty"`
}

type cachedWebPageEntry struct {
	data      webPagePreviewData
	expiresAt time.Time
}

// setWebPagePreviewTestClientForTest installs a package-internal test HTTP client so unit tests
// can exercise real OG HTML + JPEG/PNG fetching against httptest.Server without bypassing SSRF in production.
func setWebPagePreviewTestClientForTest(c *http.Client) {
	webPagePreviewTestClientMu.Lock()
	webPagePreviewTestClient = c
	webPagePreviewTestClientMu.Unlock()
}

func clearWebPagePreviewCacheForTest() {
	webPagePreviewCacheMu.Lock()
	webPagePreviewCache = map[string]cachedWebPageEntry{}
	webPagePreviewCacheMu.Unlock()
	webPageRateMu.Lock()
	webPageRate = map[string][]time.Time{}
	webPageRateMu.Unlock()
}

func isBlockedSSRFHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(host, ".")))
	if h == "" || h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") ||
		strings.HasSuffix(h, ".home.arpa") {
		return true
	}
	return false
}

// isStrictBlockedSSRFIP strictly rejects loopback, RFC1918, link-local, CGNAT, ULA, multicast,
// unspecified, documentation/benchmark/reserved, IPv4-mapped IPv6, NAT64, discard, 6to4, and Teredo IPs.
func isStrictBlockedSSRFIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4.IsLoopback() || v4.IsPrivate() || v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() ||
			v4.IsMulticast() || v4.IsUnspecified() {
			return true
		}
		if v4[0] == 0 { // 0.0.0.0/8
			return true
		}
		if v4[0] == 10 { // 10.0.0.0/8
			return true
		}
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 { // 100.64.0.0/10 CGNAT
			return true
		}
		if v4[0] == 127 { // 127.0.0.0/8
			return true
		}
		if v4[0] == 169 && v4[1] == 254 { // 169.254.0.0/16 link-local / cloud metadata
			return true
		}
		if v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31 { // 172.16.0.0/12
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && (v4[2] == 0 || v4[2] == 2) { // 192.0.0.0/24, 192.0.2.0/24
			return true
		}
		if v4[0] == 192 && v4[1] == 168 { // 192.168.0.0/16
			return true
		}
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) { // 198.18.0.0/15 benchmark
			return true
		}
		if v4[0] == 198 && v4[1] == 51 && v4[2] == 100 { // 198.51.100.0/24 TEST-NET-2
			return true
		}
		if v4[0] == 203 && v4[1] == 0 && v4[2] == 113 { // 203.0.113.0/24 TEST-NET-3
			return true
		}
		if v4[0] >= 224 { // 224.0.0.0/4 multicast + 240.0.0.0/4 reserved/broadcast
			return true
		}
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	ip16 := ip.To16()
	if len(ip16) != 16 {
		return true
	}
	// IPv6 NAT64 well-known 64:ff9b::/96 and local-use 64:ff9b:1::/48
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b {
		return true
	}
	// IPv6 discard-only 100::/64
	if ip16[0] == 0x01 && ip16[1] == 0x00 &&
		ip16[2] == 0 && ip16[3] == 0 && ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 {
		return true
	}
	// IPv6 6to4 2002::/16 — check embedded IPv4
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		embedded := net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5])
		return isStrictBlockedSSRFIP(embedded)
	}
	// IPv6 Teredo 2001:0000::/32
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ip16[2] == 0x00 && ip16[3] == 0x00 {
		return true
	}
	// IPv6 deprecated IPv4-compatible ::/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0 && ip16[9] == 0 && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 IPv4-translated ::ffff:0:0/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0xff && ip16[9] == 0xff && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 deprecated site-local fec0::/10
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0xc0 {
		return true
	}
	// IPv6 documentation 2001:db8::/32
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ip16[2] == 0x0d && ip16[3] == 0xb8 {
		return true
	}
	return false
}

func validateStrictWebPageURL(rawURL string, allowImplicitHTTPS, allowTestLoopback bool) (*url.URL, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" || len(s) > 2048 {
		return nil, errors.New("empty or oversized url")
	}
	low := strings.ToLower(s)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		if !allowImplicitHTTPS {
			return nil, errors.New("unsupported scheme")
		}
		if strings.Contains(s, "://") {
			return nil, errors.New("unsupported scheme")
		}
		if reWebPageSchemePrefix.MatchString(s) {
			colonIdx := strings.IndexByte(s, ':')
			prefix := s[:colonIdx]
			// Reject schemes like file:, ftp:, data:, javascript:, gopher:; only allow bare host:port with dot
			if !strings.Contains(prefix, ".") {
				return nil, errors.New("unsupported scheme")
			}
		}
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u == nil {
		return nil, errors.New("invalid url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("unsupported scheme")
	}
	if u.User != nil {
		return nil, errors.New("url userinfo forbidden")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("empty host")
	}
	if !allowTestLoopback {
		if isBlockedSSRFHostname(host) {
			return nil, errors.New("blocked hostname")
		}
		if ip := net.ParseIP(host); ip != nil && isStrictBlockedSSRFIP(ip) {
			return nil, errors.New("blocked ip")
		}
	}
	return u, nil
}

func newStrictSSRFWebPageHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 3 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errors.New("ssrf invalid dial address")
			}
			ip := net.ParseIP(host)
			if ip == nil || isStrictBlockedSSRFIP(ip) {
				return fmt.Errorf("ssrf blocked connect ip: %s", host)
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if isBlockedSSRFHostname(host) {
				return nil, errors.New("ssrf blocked hostname")
			}
			if ip := net.ParseIP(host); ip != nil {
				if isStrictBlockedSSRFIP(ip) {
					return nil, fmt.Errorf("ssrf blocked ip: %s", ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("dns lookup failed")
			}
			for _, ipa := range ips {
				if isStrictBlockedSSRFIP(ipa.IP) {
					return nil, fmt.Errorf("ssrf blocked resolved ip: %s", ipa.IP.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       15 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
	}
	return &http.Client{
		Timeout:   webPageFetchTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= webPageMaxRedirects {
				return errors.New("too many redirects")
			}
			if _, err := validateStrictWebPageURL(req.URL.String(), false, false); err != nil {
				return fmt.Errorf("ssrf redirect blocked: %w", err)
			}
			return nil
		},
	}
}

func getStrictWebPageHTTPClient() (*http.Client, bool) {
	webPagePreviewTestClientMu.RLock()
	tc := webPagePreviewTestClient
	webPagePreviewTestClientMu.RUnlock()
	if tc != nil {
		// Copy test client and enforce max 3 redirects + scheme/userinfo checks even in tests.
		cp := *tc
		origCheck := tc.CheckRedirect
		cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= webPageMaxRedirects {
				return errors.New("too many redirects")
			}
			if _, err := validateStrictWebPageURL(req.URL.String(), false, true); err != nil {
				return err
			}
			if origCheck != nil {
				return origCheck(req, via)
			}
			return nil
		}
		if cp.Timeout <= 0 || cp.Timeout > webPageFetchTimeout {
			cp.Timeout = webPageFetchTimeout
		}
		return &cp, true
	}
	strictSSRFClientOnce.Do(func() {
		strictSSRFClient = newStrictSSRFWebPageHTTPClient()
	})
	return strictSSRFClient, false
}

func getCachedWebPagePreview(urlKey string) (webPagePreviewData, bool) {
	now := time.Now()
	webPagePreviewCacheMu.RLock()
	ent, ok := webPagePreviewCache[urlKey]
	webPagePreviewCacheMu.RUnlock()
	if !ok || now.After(ent.expiresAt) {
		return webPagePreviewData{}, false
	}
	return ent.data, true
}

func putCachedWebPagePreview(urlKey string, data webPagePreviewData) {
	now := time.Now()
	webPagePreviewCacheMu.Lock()
	defer webPagePreviewCacheMu.Unlock()
	if len(webPagePreviewCache) >= webPageCacheMaxEntries {
		for k, v := range webPagePreviewCache {
			if now.After(v.expiresAt) {
				delete(webPagePreviewCache, k)
			}
		}
		for len(webPagePreviewCache) >= webPageCacheMaxEntries {
			for k := range webPagePreviewCache {
				delete(webPagePreviewCache, k)
				break
			}
		}
	}
	webPagePreviewCache[urlKey] = cachedWebPageEntry{
		data:      data,
		expiresAt: now.Add(webPageCacheTTL),
	}
}

func decodeWebPDimensions(raw []byte) (int, int, bool) {
	if len(raw) < 30 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(raw[12:16])
	switch chunk {
	case "VP8X":
		if len(raw) < 30 {
			return 0, 0, false
		}
		w := 1 + (int(raw[24]) | (int(raw[25]) << 8) | (int(raw[26]) << 16))
		h := 1 + (int(raw[27]) | (int(raw[28]) << 8) | (int(raw[29]) << 16))
		return w, h, w > 0 && h > 0
	case "VP8 ":
		if len(raw) < 30 || raw[23] != 0x9d || raw[24] != 0x01 || raw[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(raw[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(raw[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if len(raw) < 25 || raw[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(raw[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	default:
		return 0, 0, false
	}
}

func validateAndDecodeWebPageImage(headerCT string, raw []byte) (canonicalMime, ext string, width, height int, ok bool) {
	if len(raw) == 0 || len(raw) > webPageMaxImageBytes {
		return "", "", 0, 0, false
	}
	ct := strings.ToLower(strings.TrimSpace(headerCT))
	if parsedCT, _, err := mime.ParseMediaType(ct); err == nil {
		ct = strings.ToLower(strings.TrimSpace(parsedCT))
	}
	// Strictly allow ONLY raster image types (NEVER image/svg+xml or HTML).
	if ct != "" {
		switch ct {
		case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif":
		default:
			return "", "", 0, 0, false
		}
	}
	sniff := strings.ToLower(http.DetectContentType(raw))
	switch sniff {
	case "image/jpeg":
		canonicalMime, ext = "image/jpeg", ".jpg"
	case "image/png":
		canonicalMime, ext = "image/png", ".png"
	case "image/gif":
		canonicalMime, ext = "image/gif", ".gif"
	case "image/webp":
		canonicalMime, ext = "image/webp", ".webp"
	default:
		return "", "", 0, 0, false
	}
	if canonicalMime == "image/webp" {
		w, h, valid := decodeWebPDimensions(raw)
		if !valid || w <= 0 || h <= 0 || w > webPageMaxImageDim || h > webPageMaxImageDim {
			return "", "", 0, 0, false
		}
		return canonicalMime, ext, w, h, true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > webPageMaxImageDim || cfg.Height > webPageMaxImageDim {
		return "", "", 0, 0, false
	}
	return canonicalMime, ext, cfg.Width, cfg.Height, true
}

func (g *Gateway) cacheWebPageThumbnail(ctx context.Context, client *http.Client, allowTestLoopback bool, basePageURL *url.URL, rawImageURL string) (fileID string, width, height, size int) {
	if g.store == nil || strings.TrimSpace(rawImageURL) == "" {
		return "", 0, 0, 0
	}
	rel, err := url.Parse(strings.TrimSpace(rawImageURL))
	if err != nil {
		return "", 0, 0, 0
	}
	resolved := rel
	if basePageURL != nil {
		resolved = basePageURL.ResolveReference(rel)
	}
	imgURL, err := validateStrictWebPageURL(resolved.String(), false, allowTestLoopback)
	if err != nil {
		return "", 0, 0, 0
	}

	imgCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(imgCtx, http.MethodGet, imgURL.String(), nil)
	if err != nil {
		return "", 0, 0, 0
	}
	req.Header.Set("User-Agent", fmt.Sprintf("FaDianBaoBot/4.6 (+https://%s)", g.cfg.LinkDomain()))
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/gif;q=0.9,*/*;q=0.1")

	resp, err := client.Do(req)
	if err != nil {
		return "", 0, 0, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, 0, 0
	}
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, webPageMaxImageBytes+1))
	if err != nil || len(rawBytes) == 0 || len(rawBytes) > webPageMaxImageBytes {
		return "", 0, 0, 0
	}
	canonicalMime, ext, w, h, ok := validateAndDecodeWebPageImage(resp.Header.Get("Content-Type"), rawBytes)
	if !ok {
		return "", 0, 0, 0
	}

	sum := sha256.Sum256(rawBytes)
	shaHex := hex.EncodeToString(sum[:])
	fileID = "wpt_" + shaHex[:16]
	storageKey := fmt.Sprintf("webpage_thumbs/%s/%s%s", shaHex[:2], fileID, ext)

	mediaDir := g.absMediaDir
	if mediaDir == "" {
		mediaDir = g.cfg.MediaDir
	}
	if mediaDir == "" {
		mediaDir = "./media"
	}
	dstPath := filepath.Join(mediaDir, filepath.FromSlash(storageKey))

	if existing, gErr := g.store.GetMediaFile(ctx, fileID); gErr == nil && existing != nil &&
		strings.EqualFold(existing.Kind, "webpage_thumb") && strings.HasPrefix(existing.FileID, "wpt_") {
		if _, stErr := os.Stat(dstPath); stErr == nil || existing.OSSSynced {
			g.idMap.FileID(fileID)
			return fileID, existing.Width, existing.Height, int(existing.SizeBytes)
		}
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return "", 0, 0, 0
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), fileID+".*.tmp")
	if err != nil {
		return "", 0, 0, 0
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(rawBytes); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", 0, 0, 0
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, 0, 0
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, 0, 0
	}

	mf := &models.MediaFile{
		FileID:      fileID,
		UploaderUID: "sys_webpage_cache",
		Kind:        "webpage_thumb",
		FileName:    fileID + ext,
		MimeType:    canonicalMime,
		SizeBytes:   int64(len(rawBytes)),
		SHA256:      "",
		StorageKey:  storageKey,
		Width:       w,
		Height:      h,
		CreatedAt:   time.Now().UTC(),
	}
	if err := g.store.SaveMediaFile(ctx, mf); err != nil {
		if existing, gErr := g.store.GetMediaFile(ctx, fileID); gErr == nil && existing != nil &&
			strings.EqualFold(existing.Kind, "webpage_thumb") && strings.HasPrefix(existing.FileID, "wpt_") {
			g.idMap.FileID(fileID)
			ew, eh, esz := existing.Width, existing.Height, int(existing.SizeBytes)
			if ew <= 0 {
				ew = w
			}
			if eh <= 0 {
				eh = h
			}
			if esz <= 0 {
				esz = len(rawBytes)
			}
			return fileID, ew, eh, esz
		}
		return "", 0, 0, 0
	}
	g.idMap.FileID(fileID)
	return fileID, w, h, len(rawBytes)
}

func (g *Gateway) fetchAndCacheWebPagePreview(ctx context.Context, uid, rawURL string, allowImplicitHTTPS bool, timeout time.Duration) (*webPagePreviewData, bool) {
	client, allowTestLoopback := getStrictWebPageHTTPClient()
	parsed, err := validateStrictWebPageURL(rawURL, allowImplicitHTTPS, allowTestLoopback)
	if err != nil {
		return nil, false
	}
	normURL := parsed.String()
	if cached, ok := getCachedWebPagePreview(normURL); ok {
		// Ensure fileID stays registered in idMap even after restart/cache warm.
		if cached.ImageFileID != "" {
			g.idMap.FileID(cached.ImageFileID)
		}
		return &cached, true
	}
	if !allowWebPageFetchForUser(uid) {
		return nil, false
	}

	if timeout <= 0 || timeout > webPageFetchTimeout {
		timeout = webPageFetchTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, normURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", fmt.Sprintf("FaDianBaoBot/4.6 (+https://%s)", g.cfg.LinkDomain()))
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, false
	}
	if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
		med, _, mErr := mime.ParseMediaType(ct)
		if mErr != nil {
			return nil, false
		}
		med = strings.ToLower(strings.TrimSpace(med))
		if !strings.HasPrefix(med, "text/") && med != "application/xhtml+xml" && med != "application/xml" {
			return nil, false
		}
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, webPageMaxHTMLBytes))
	if err != nil || len(bodyBytes) == 0 {
		return nil, false
	}

	title, desc, siteName, rawImgURL := parseHTMLOpenGraph(string(bodyBytes))
	if title == "" && desc == "" {
		return nil, false
	}
	finalURL := parsed
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	if siteName == "" {
		siteName = finalURL.Hostname()
	}
	title = models.TruncateRunes(title, 200)
	desc = models.TruncateRunes(desc, 500)
	siteName = models.TruncateRunes(siteName, 128)

	out := webPagePreviewData{
		URL:         normURL,
		DisplayURL:  parsed.Host + parsed.Path,
		Title:       title,
		Description: desc,
		SiteName:    siteName,
	}
	if rawImgURL != "" {
		if fid, w, h, sz := g.cacheWebPageThumbnail(fetchCtx, client, allowTestLoopback, finalURL, rawImgURL); fid != "" {
			out.ImageFileID = fid
			out.ImageURL = "/api/v1/media/" + fid
			out.ImageWidth = w
			out.ImageHeight = h
			out.ImageSize = sz
		}
	}
	putCachedWebPagePreview(normURL, out)
	return &out, true
}

func (p *webPagePreviewData) toPayloadMap() map[string]any {
	if p == nil {
		return nil
	}
	m := map[string]any{
		"url":         p.URL,
		"display_url": p.DisplayURL,
		"title":       p.Title,
		"description": p.Description,
		"site_name":   p.SiteName,
	}
	if p.ImageFileID != "" {
		m["image_file_id"] = p.ImageFileID
		m["image_url"] = p.ImageURL
		m["image_width"] = p.ImageWidth
		m["image_height"] = p.ImageHeight
		m["image_size"] = p.ImageSize
	} else if p.ImageURL != "" && strings.HasPrefix(p.ImageURL, "/api/v1/media/") {
		m["image_url"] = p.ImageURL
	}
	return m
}

func parseWebPagePreviewFromMap(m map[string]any) *webPagePreviewData {
	if len(m) == 0 {
		return nil
	}
	lp := &webPagePreviewData{
		URL:         strings.TrimSpace(firstNonEmptyString(m["url"])),
		DisplayURL:  strings.TrimSpace(firstNonEmptyString(m["display_url"])),
		Title:       strings.TrimSpace(firstNonEmptyString(m["title"])),
		Description: strings.TrimSpace(firstNonEmptyString(m["description"])),
		SiteName:    strings.TrimSpace(firstNonEmptyString(m["site_name"])),
		ImageURL:    strings.TrimSpace(firstNonEmptyString(m["image_url"])),
		ImageFileID: strings.TrimSpace(firstNonEmptyString(m["image_file_id"])),
		ImageWidth:  int(asFloat(m["image_width"])),
		ImageHeight: int(asFloat(m["image_height"])),
		ImageSize:   int(asFloat(m["image_size"])),
	}
	if lp.URL == "" && lp.Title == "" && lp.Description == "" {
		return nil
	}
	if lp.ImageFileID == "" && lp.ImageURL != "" {
		var pathPart string
		if strings.HasPrefix(lp.ImageURL, "/api/v1/media/") {
			pathPart = lp.ImageURL
		} else if u, err := url.Parse(lp.ImageURL); err == nil && u != nil &&
			(strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) &&
			strings.HasPrefix(u.Path, "/api/v1/media/") {
			pathPart = u.Path
		}
		if strings.HasPrefix(pathPart, "/api/v1/media/") {
			rest := strings.TrimPrefix(pathPart, "/api/v1/media/")
			if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
				rest = rest[:idx]
			}
			rest = strings.TrimSpace(rest)
			if strings.HasPrefix(rest, "wpt_") {
				lp.ImageFileID = rest
			}
		}
	}
	if lp.DisplayURL == "" && lp.URL != "" {
		if u, err := url.Parse(lp.URL); err == nil && u.Host != "" {
			lp.DisplayURL = u.Host + u.Path
		} else {
			lp.DisplayURL = lp.URL
		}
	}
	return lp
}

func (g *Gateway) buildTGWebPage(ctx context.Context, lp *webPagePreviewData, dcID int) *tg.WebPage {
	if lp == nil {
		return nil
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(lp.URL + "|" + lp.Title + "|" + lp.Description + "|" + lp.ImageFileID))
	wpID := int64(h.Sum64()&0x7fffffffffffffff) + 1
	wpHash := int(h.Sum64() & 0x7fffffff)
	if wpHash == 0 {
		wpHash = 1
	}
	displayURL := lp.DisplayURL
	if displayURL == "" {
		displayURL = lp.URL
	}
	wp := &tg.WebPage{
		ID:         wpID,
		URL:        lp.URL,
		DisplayURL: displayURL,
		Hash:       wpHash,
	}
	wp.SetType("article")
	if lp.SiteName != "" {
		wp.SetSiteName(lp.SiteName)
	}
	if lp.Title != "" {
		wp.SetTitle(lp.Title)
	}
	if lp.Description != "" {
		wp.SetDescription(lp.Description)
	}
	if strings.HasPrefix(lp.ImageFileID, "wpt_") && g.store != nil {
		w, hPx, sz := lp.ImageWidth, lp.ImageHeight, lp.ImageSize
		createdAt := time.Now().UTC()
		if mf, err := g.store.GetMediaFile(ctx, lp.ImageFileID); err == nil && mf != nil &&
			strings.HasPrefix(mf.FileID, "wpt_") && strings.EqualFold(mf.Kind, "webpage_thumb") {
			if w <= 0 {
				w = mf.Width
			}
			if hPx <= 0 {
				hPx = mf.Height
			}
			if sz <= 0 {
				sz = int(mf.SizeBytes)
			}
			if !mf.CreatedAt.IsZero() {
				createdAt = mf.CreatedAt
			}
			if w <= 0 {
				w = 320
			}
			if hPx <= 0 {
				hPx = 180
			}
			pid := g.idMap.FileID(lp.ImageFileID)
			wp.SetPhoto(g.buildPhotoForDC(pid, createdAt, w, hPx, sz, dcID))
		}
	}
	return wp
}

func extractFirstWebPageURL(message string, entities []tg.MessageEntityClass) string {
	for _, ent := range entities {
		switch v := ent.(type) {
		case *tg.MessageEntityTextURL:
			if u := strings.TrimSpace(v.URL); u != "" {
				return u
			}
		case *tg.MessageEntityURL:
			if v.Offset >= 0 && v.Length > 0 {
				u16 := utf16.Encode([]rune(message))
				end := v.Offset + v.Length
				if v.Offset < len(u16) && end <= len(u16) {
					sub := strings.TrimSpace(string(utf16.Decode(u16[v.Offset:end])))
					if sub != "" {
						return sub
					}
				}
			}
		}
	}
	if m := reWebPageExtractURL.FindString(message); m != "" {
		return strings.TrimRight(m, ".,;:!?)]}。，；：！？）］｝")
	}
	return ""
}

func (g *Gateway) isLinkPreviewAllowedForViewer(ctx context.Context, viewerUID string) bool {
	if g.store == nil {
		return true
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return true
	}
	if settings.Features.AllowLinkPreview {
		return true
	}
	if settings.AdminBypassFlags && viewerUID != "" {
		if u, uErr := g.store.GetUserByUID(ctx, viewerUID); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
			return true
		}
	}
	return false
}

func (g *Gateway) buildMessageMediaWebPageFromAudit(ctx context.Context, audit *models.AuditMessage, payload map[string]any, dcID int) *tg.MessageMediaWebPage {
	var lp *webPagePreviewData
	if rawMap, ok := payload["link_preview"].(map[string]any); ok && len(rawMap) > 0 {
		lp = parseWebPagePreviewFromMap(rawMap)
	}
	if lp == nil && audit != nil && strings.TrimSpace(audit.LinkPreviewJSON) != "" {
		var fallbackMap map[string]any
		if err := json.Unmarshal([]byte(audit.LinkPreviewJSON), &fallbackMap); err == nil && len(fallbackMap) > 0 {
			lp = parseWebPagePreviewFromMap(fallbackMap)
		}
	}
	if lp == nil {
		return nil
	}
	wp := g.buildTGWebPage(ctx, lp, dcID)
	if wp == nil {
		return nil
	}
	return &tg.MessageMediaWebPage{
		Safe:    true,
		Webpage: wp,
	}
}

func (g *Gateway) handleMessagesGetWebPageV4618(ctx context.Context, me *models.User, req *tg.MessagesGetWebPageRequest, dcID int) *tg.MessagesWebPage {
	if me == nil || !g.isFeatureAllowed(ctx, me, "allow_link_preview") {
		return &tg.MessagesWebPage{Webpage: &tg.WebPageEmpty{}}
	}
	lp, ok := g.fetchAndCacheWebPagePreview(ctx, me.UID, req.URL, true, webPageFetchTimeout)
	if !ok || lp == nil {
		return &tg.MessagesWebPage{Webpage: &tg.WebPageEmpty{}}
	}
	wp := g.buildTGWebPage(ctx, lp, dcID)
	if wp == nil {
		return &tg.MessagesWebPage{Webpage: &tg.WebPageEmpty{}}
	}
	if req.Hash != 0 && req.Hash == wp.Hash {
		return &tg.MessagesWebPage{Webpage: &tg.WebPageNotModified{}}
	}
	return &tg.MessagesWebPage{Webpage: wp}
}

func (g *Gateway) handleMessagesGetWebPagePreviewV4618(ctx context.Context, me *models.User, req *tg.MessagesGetWebPagePreviewRequest, dcID int) *tg.MessagesWebPagePreview {
	if me == nil || !g.isFeatureAllowed(ctx, me, "allow_link_preview") {
		return &tg.MessagesWebPagePreview{Media: &tg.MessageMediaEmpty{}}
	}
	targetURL := extractFirstWebPageURL(req.Message, req.Entities)
	if targetURL == "" {
		return &tg.MessagesWebPagePreview{Media: &tg.MessageMediaEmpty{}}
	}
	lp, ok := g.fetchAndCacheWebPagePreview(ctx, me.UID, targetURL, true, webPageFetchTimeout)
	if !ok || lp == nil {
		return &tg.MessagesWebPagePreview{Media: &tg.MessageMediaEmpty{}}
	}
	wp := g.buildTGWebPage(ctx, lp, dcID)
	if wp == nil {
		return &tg.MessagesWebPagePreview{Media: &tg.MessageMediaEmpty{}}
	}
	return &tg.MessagesWebPagePreview{
		Media: &tg.MessageMediaWebPage{
			Safe:    true,
			Webpage: wp,
		},
	}
}
