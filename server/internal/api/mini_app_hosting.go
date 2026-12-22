package api

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/models"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
)

const (
	miniAppMaxZipBytes          = 100 << 20 // 100 MB compressed zip
	miniAppMaxZipFiles          = 2000
	miniAppMaxUncompressedBytes = 250 << 20 // 250 MB uncompressed anti-zip-bomb cap
	miniAppMaxPkgHistory        = 50
	miniAppWSReadLimit          = 4 << 20 // 4 MiB per WebSocket frame
	miniAppWSMeterFlushBytes    = 64 << 10
	miniAppWSMeterFlushInterval = 10 * time.Second
)

var forbiddenMiniAppExts = map[string]struct{}{
	".php":  {},
	".exe":  {},
	".sh":   {},
	".bat":  {},
	".cmd":  {},
	".jsp":  {},
	".asp":  {},
	".aspx": {},
	".cgi":  {},
	".dll":  {},
	".so":   {},
	".ps1":  {},
}

// ============================================================================
// Pure-Go Zero-Dependency Alibaba Cloud OSS V4 Signature Uploader
// ============================================================================

type ossRuntimeConfig struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
}

func loadOSSConfigFromEnvFile(envFilePath string) (*ossRuntimeConfig, error) {
	p := strings.TrimSpace(envFilePath)
	if p == "" {
		return nil, errors.New("OSS_SYNC_ENV_FILE is not configured")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("open OSS env file: %w", err)
	}
	defer f.Close()

	kv := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		kv[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read OSS env file: %w", err)
	}

	cfg := &ossRuntimeConfig{
		Bucket:          strings.TrimSpace(kv["OSS_BUCKET"]),
		Region:          strings.TrimSpace(kv["OSS_REGION"]),
		Endpoint:        strings.TrimSpace(kv["OSS_ENDPOINT"]),
		AccessKeyID:     strings.TrimSpace(kv["OSS_ACCESS_KEY_ID"]),
		AccessKeySecret: strings.TrimSpace(kv["OSS_ACCESS_KEY_SECRET"]),
		SecurityToken:   strings.TrimSpace(kv["OSS_SECURITY_TOKEN"]),
	}
	// Normalize region ID for OSS V4 scope (e.g. "oss-cn-hongkong" -> "cn-hongkong").
	cfg.Region = strings.TrimPrefix(strings.ToLower(cfg.Region), "oss-")
	if cfg.Region == "" && cfg.Endpoint != "" {
		epHost := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(cfg.Endpoint), "https://"), "http://")
		epHost = strings.Split(epHost, "/")[0]
		if strings.HasPrefix(epHost, "oss-") {
			if dot := strings.IndexByte(epHost, '.'); dot > 4 {
				cfg.Region = strings.TrimPrefix(epHost[:dot], "oss-")
			}
		}
	}
	if cfg.Endpoint == "" && cfg.Region != "" {
		cfg.Endpoint = fmt.Sprintf("https://oss-%s.aliyuncs.com", cfg.Region)
	}
	if cfg.Bucket == "" || cfg.Region == "" || cfg.Endpoint == "" || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return nil, errors.New("incomplete OSS config in OSS_SYNC_ENV_FILE (need OSS_BUCKET, OSS_REGION, OSS_ENDPOINT, OSS_ACCESS_KEY_ID, OSS_ACCESS_KEY_SECRET)")
	}
	return cfg, nil
}

func ossV4URIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	const upperHex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

func hmacSHA256Bytes(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

type ossV4SignInput struct {
	Method            string
	Bucket            string
	ObjectKey         string
	Query             url.Values
	Headers           map[string]string
	AdditionalHeaders []string
	Region            string
	AccessKeyID       string
	AccessKeySecret   string
	TimestampUTC      time.Time
}

type ossV4SignResult struct {
	XOSSDate         string
	DateStamp        string
	Scope            string
	CanonicalRequest string
	CanonicalHash    string
	StringToSign     string
	SigningKeyHex    string
	Signature        string
	Authorization    string
}

// buildOSSV4Signature computes the Alibaba Cloud OSS V4 Signature (OSS4-HMAC-SHA256)
// strictly following the official specification.
func buildOSSV4Signature(in ossV4SignInput) ossV4SignResult {
	ts := in.TimestampUTC.UTC()
	xOssDate := ts.Format("20060102T150405Z")
	dateStamp := ts.Format("20060102")
	region := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(in.Region)), "oss-")
	scope := fmt.Sprintf("%s/%s/oss/aliyun_v4_request", dateStamp, region)

	// 1. Canonical URI: /{bucket}/{encodedObjectKey}
	objKey := strings.TrimPrefix(in.ObjectKey, "/")
	canonicalURI := "/"
	if in.Bucket != "" {
		canonicalURI = "/" + ossV4URIEncode(in.Bucket, true) + "/"
		if objKey != "" {
			canonicalURI += ossV4URIEncode(objKey, false)
		}
	}

	// 2. Canonical Query String
	var canonicalQuery string
	if len(in.Query) > 0 {
		qKeys := make([]string, 0, len(in.Query))
		for k := range in.Query {
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		parts := make([]string, 0, len(qKeys))
		for _, k := range qKeys {
			vals := append([]string(nil), in.Query[k]...)
			sort.Strings(vals)
			ek := ossV4URIEncode(k, true)
			if len(vals) == 0 {
				parts = append(parts, ek)
				continue
			}
			for _, v := range vals {
				if v == "" {
					parts = append(parts, ek)
				} else {
					parts = append(parts, ek+"="+ossV4URIEncode(v, true))
				}
			}
		}
		canonicalQuery = strings.Join(parts, "&")
	}

	// 3. Canonical Headers & Additional Headers
	addSet := make(map[string]struct{}, len(in.AdditionalHeaders))
	addList := make([]string, 0, len(in.AdditionalHeaders))
	for _, ah := range in.AdditionalHeaders {
		lh := strings.ToLower(strings.TrimSpace(ah))
		if lh == "" || lh == "content-type" || lh == "content-md5" || strings.HasPrefix(lh, "x-oss-") {
			continue
		}
		if _, dup := addSet[lh]; !dup {
			addSet[lh] = struct{}{}
			addList = append(addList, lh)
		}
	}
	sort.Strings(addList)
	additionalHeadersStr := strings.Join(addList, ";")

	lowerHeaders := make(map[string]string, len(in.Headers)+2)
	for k, v := range in.Headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		lowerHeaders[lk] = strings.TrimSpace(v)
	}
	if _, ok := lowerHeaders["x-oss-content-sha256"]; !ok {
		lowerHeaders["x-oss-content-sha256"] = "UNSIGNED-PAYLOAD"
	}
	if _, ok := lowerHeaders["x-oss-date"]; !ok {
		lowerHeaders["x-oss-date"] = xOssDate
	}

	signedKeys := make([]string, 0, len(lowerHeaders))
	for k := range lowerHeaders {
		if k == "content-type" || k == "content-md5" || strings.HasPrefix(k, "x-oss-") {
			signedKeys = append(signedKeys, k)
			continue
		}
		if _, ok := addSet[k]; ok {
			signedKeys = append(signedKeys, k)
		}
	}
	sort.Strings(signedKeys)

	var hdrBuf strings.Builder
	for _, k := range signedKeys {
		hdrBuf.WriteString(k)
		hdrBuf.WriteByte(':')
		hdrBuf.WriteString(lowerHeaders[k])
		hdrBuf.WriteByte('\n')
	}

	hashedPayload := lowerHeaders["x-oss-content-sha256"]
	canonicalRequest := strings.ToUpper(strings.TrimSpace(in.Method)) + "\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		hdrBuf.String() + "\n" +
		additionalHeadersStr + "\n" +
		hashedPayload

	crSum := sha256.Sum256([]byte(canonicalRequest))
	crHash := hex.EncodeToString(crSum[:])

	stringToSign := "OSS4-HMAC-SHA256\n" +
		xOssDate + "\n" +
		scope + "\n" +
		crHash

	dateKey := hmacSHA256Bytes([]byte("aliyun_v4"+in.AccessKeySecret), dateStamp)
	dateRegionKey := hmacSHA256Bytes(dateKey, region)
	dateRegionServiceKey := hmacSHA256Bytes(dateRegionKey, "oss")
	signingKey := hmacSHA256Bytes(dateRegionServiceKey, "aliyun_v4_request")
	signature := hex.EncodeToString(hmacSHA256Bytes(signingKey, stringToSign))

	auth := fmt.Sprintf("OSS4-HMAC-SHA256 Credential=%s/%s", in.AccessKeyID, scope)
	if additionalHeadersStr != "" {
		auth += ",AdditionalHeaders=" + additionalHeadersStr
	}
	auth += ",Signature=" + signature

	return ossV4SignResult{
		XOSSDate:         xOssDate,
		DateStamp:        dateStamp,
		Scope:            scope,
		CanonicalRequest: canonicalRequest,
		CanonicalHash:    crHash,
		StringToSign:     stringToSign,
		SigningKeyHex:    hex.EncodeToString(signingKey),
		Signature:        signature,
		Authorization:    auth,
	}
}

func ossVirtualHostedTarget(endpoint, bucket, objectKey string) (scheme, host, reqURL string, err error) {
	raw := strings.TrimSpace(endpoint)
	if !strings.HasPrefix(strings.ToLower(raw), "http://") && !strings.HasPrefix(strings.ToLower(raw), "https://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "", "", "", fmt.Errorf("invalid OSS endpoint %q", endpoint)
	}
	scheme = parsed.Scheme
	epHost := strings.TrimRight(parsed.Host, "/")
	if !strings.HasPrefix(strings.ToLower(epHost), strings.ToLower(bucket)+".") {
		host = bucket + "." + epHost
	} else {
		host = epHost
	}
	encodedKey := ossV4URIEncode(strings.TrimPrefix(objectKey, "/"), false)
	reqURL = fmt.Sprintf("%s://%s/%s", scheme, host, encodedKey)
	return scheme, host, reqURL, nil
}

// ValidateOSSUploadEndpoint strictly validates an optional custom/accelerated OSS upload endpoint
// (e.g. "https://oss-accelerate.aliyuncs.com" or "https://oss-cn-hongkong.aliyuncs.com").
// Rejects non-HTTPS schemes, credentials, paths/queries, IP literals (SSRF/private IPs), and internal hostnames.
func ValidateOSSUploadEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid OSS upload endpoint: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("OSS upload endpoint must use https://")
	}
	if u.User != nil {
		return "", errors.New("OSS upload endpoint must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("OSS upload endpoint must not contain query or fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New("OSS upload endpoint must not contain a path")
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", errors.New("OSS upload endpoint must use standard HTTPS port 443")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || !strings.Contains(host, ".") || len(host) > 253 {
		return "", errors.New("OSS upload endpoint must specify a valid public hostname")
	}
	if net.ParseIP(host) != nil {
		return "", errors.New("OSS upload endpoint must not be an IP address")
	}
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") ||
		strings.HasSuffix(host, ".arpa") ||
		strings.HasSuffix(host, ".localdomain") {
		return "", errors.New("OSS upload endpoint host is blocked")
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return "", errors.New("invalid OSS upload endpoint hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid OSS upload endpoint hostname label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", errors.New("invalid character in OSS upload endpoint hostname")
			}
		}
	}
	return "https://" + host, nil
}

type ossV4PresignInput struct {
	Method          string
	Bucket          string
	ObjectKey       string
	Endpoint        string
	ContentType     string
	Query           url.Values
	Region          string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	TimestampUTC    time.Time
	Expires         time.Duration
}

type ossV4PresignResult struct {
	URL              string
	Host             string
	XOSSDate         string
	DateStamp        string
	Scope            string
	CanonicalRequest string
	StringToSign     string
	Signature        string
	ExpiresSeconds   int64
}

// buildOSSV4PresignedURL computes an Alibaba Cloud OSS V4 Query-String presigned URL
// (OSS4-HMAC-SHA256) strictly following the official specification:
// - x-oss-signature-version=OSS4-HMAC-SHA256
// - x-oss-credential=<AK>/<YYYYMMDD>/<region>/oss/aliyun_v4_request
// - x-oss-date=<YYYYMMDDTHHMMSSZ>
// - x-oss-expires=<sec>
// - x-oss-additional-headers=host
// - CanonicalHeaders contains ONLY "host:<virtual-host>\n" (no x-oss-date/x-oss-content-sha256 headers)
// - HashedPayload is literally "UNSIGNED-PAYLOAD".
func buildOSSV4PresignedURL(in ossV4PresignInput) (ossV4PresignResult, error) {
	if strings.TrimSpace(in.Bucket) == "" || strings.TrimSpace(in.AccessKeyID) == "" || strings.TrimSpace(in.AccessKeySecret) == "" {
		return ossV4PresignResult{}, errors.New("incomplete OSS presign credentials")
	}
	_, host, baseURL, err := ossVirtualHostedTarget(in.Endpoint, in.Bucket, in.ObjectKey)
	if err != nil {
		return ossV4PresignResult{}, err
	}

	ts := in.TimestampUTC.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	xOssDate := ts.Format("20060102T150405Z")
	dateStamp := ts.Format("20060102")
	region := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(in.Region)), "oss-")
	if region == "" {
		return ossV4PresignResult{}, errors.New("missing OSS region for V4 presign")
	}
	scope := fmt.Sprintf("%s/%s/oss/aliyun_v4_request", dateStamp, region)
	credential := fmt.Sprintf("%s/%s", in.AccessKeyID, scope)

	expiresSec := int64(in.Expires / time.Second)
	if expiresSec < 1 {
		expiresSec = 900
	}
	maxExpires := int64(604800) // 7 days for long-term AK/SK
	if strings.TrimSpace(in.SecurityToken) != "" {
		maxExpires = 43200 // 12 hours for STS
	}
	if expiresSec > maxExpires {
		expiresSec = maxExpires
	}

	// Build canonical query parameters (strictly excluding x-oss-signature).
	q := url.Values{}
	for k, vals := range in.Query {
		if strings.EqualFold(k, "x-oss-signature") {
			continue
		}
		q[k] = append([]string(nil), vals...)
	}
	q.Set("x-oss-signature-version", "OSS4-HMAC-SHA256")
	q.Set("x-oss-credential", credential)
	q.Set("x-oss-date", xOssDate)
	q.Set("x-oss-expires", strconv.FormatInt(expiresSec, 10))
	q.Set("x-oss-additional-headers", "host")
	if st := strings.TrimSpace(in.SecurityToken); st != "" {
		q.Set("x-oss-security-token", st)
	}

	// 1. Canonical URI: /{bucket}/{encodedObjectKey}
	objKey := strings.TrimPrefix(in.ObjectKey, "/")
	canonicalURI := "/" + ossV4URIEncode(in.Bucket, true) + "/"
	if objKey != "" {
		canonicalURI += ossV4URIEncode(objKey, false)
	}

	// 2. Canonical Query String (sorted, URI-encoded)
	canonicalQuery := buildOSSQueryString(q)

	// 3. Canonical Headers & Additional Headers (OSS V4 default-signs content-type when present; host is in x-oss-additional-headers)
	canonicalHeaders := ""
	if ct := strings.TrimSpace(in.ContentType); ct != "" {
		canonicalHeaders += "content-type:" + ct + "\n"
	}
	canonicalHeaders += "host:" + host + "\n"
	additionalHeaders := "host"

	canonicalRequest := strings.ToUpper(strings.TrimSpace(in.Method)) + "\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		canonicalHeaders + "\n" +
		additionalHeaders + "\n" +
		"UNSIGNED-PAYLOAD"

	crSum := sha256.Sum256([]byte(canonicalRequest))
	crHash := hex.EncodeToString(crSum[:])

	stringToSign := "OSS4-HMAC-SHA256\n" +
		xOssDate + "\n" +
		scope + "\n" +
		crHash

	dateKey := hmacSHA256Bytes([]byte("aliyun_v4"+in.AccessKeySecret), dateStamp)
	dateRegionKey := hmacSHA256Bytes(dateKey, region)
	dateRegionServiceKey := hmacSHA256Bytes(dateRegionKey, "oss")
	signingKey := hmacSHA256Bytes(dateRegionServiceKey, "aliyun_v4_request")
	signature := hex.EncodeToString(hmacSHA256Bytes(signingKey, stringToSign))

	finalURL := baseURL + "?" + canonicalQuery + "&x-oss-signature=" + signature

	return ossV4PresignResult{
		URL:              finalURL,
		Host:             host,
		XOSSDate:         xOssDate,
		DateStamp:        dateStamp,
		Scope:            scope,
		CanonicalRequest: canonicalRequest,
		StringToSign:     stringToSign,
		Signature:        signature,
		ExpiresSeconds:   expiresSec,
	}, nil
}

// ossV4PutObject uploads an object to Alibaba Cloud OSS using pure-Go OSS4-HMAC-SHA256 signing.
func ossV4PutObject(ctx context.Context, cfg *ossRuntimeConfig, httpClient *http.Client, objectKey, contentType string, data []byte) error {
	if cfg == nil {
		return errors.New("nil OSS config")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	_, host, reqURL, err := ossVirtualHostedTarget(cfg.Endpoint, cfg.Bucket, objectKey)
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 400 * time.Millisecond):
			}
		}
		now := time.Now().UTC()
		headers := map[string]string{
			"content-type":         contentType,
			"host":                 host,
			"x-oss-content-sha256": "UNSIGNED-PAYLOAD",
			"x-oss-date":           now.Format("20060102T150405Z"),
		}
		if cfg.SecurityToken != "" {
			headers["x-oss-security-token"] = cfg.SecurityToken
		}
		signed := buildOSSV4Signature(ossV4SignInput{
			Method:            http.MethodPut,
			Bucket:            cfg.Bucket,
			ObjectKey:         objectKey,
			Headers:           headers,
			AdditionalHeaders: []string{"host"},
			Region:            cfg.Region,
			AccessKeyID:       cfg.AccessKeyID,
			AccessKeySecret:   cfg.AccessKeySecret,
			TimestampUTC:      now,
		})

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Host = host
		req.ContentLength = int64(len(data))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
		req.Header.Set("x-oss-date", signed.XOSSDate)
		if cfg.SecurityToken != "" {
			req.Header.Set("x-oss-security-token", cfg.SecurityToken)
		}
		req.Header.Set("Authorization", signed.Authorization)

		// Set Cache-Control headers for optimal CDN/ESA caching on immutable versioned assets.
		if strings.HasSuffix(strings.ToLower(objectKey), ".html") {
			req.Header.Set("Cache-Control", "public, max-age=60")
		} else {
			req.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("OSS PUT %s failed: HTTP %d: %s", objectKey, resp.StatusCode, strings.TrimSpace(string(respBody)))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}

	// Optional ossutil CLI fallback if installed on host and pure-Go PUT hit transient transport issues.
	if bin, lookErr := exec.LookPath("ossutil"); lookErr == nil && bin != "" {
		if fbErr := ossUtilPutFallback(ctx, bin, cfg, objectKey, contentType, data); fbErr == nil {
			return nil
		}
	}
	return lastErr
}

func ossUtilPutFallback(ctx context.Context, bin string, cfg *ossRuntimeConfig, objectKey, contentType string, data []byte) error {
	tmp, err := os.CreateTemp("", "fdb-oss-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dst := fmt.Sprintf("oss://%s/%s", cfg.Bucket, strings.TrimPrefix(objectKey, "/"))
	cmd := exec.CommandContext(ctx, bin, "cp", "-f",
		"--endpoint", cfg.Endpoint,
		"--access-key-id", cfg.AccessKeyID,
		"--access-key-secret", cfg.AccessKeySecret,
		"--meta", "Content-Type:"+contentType,
		tmpPath, dst,
	)
	return cmd.Run()
}

// ============================================================================
// Secure ZIP Package Extraction, Validation, Upload & Rollback
// ============================================================================

type extractedMiniAppFile struct {
	RelPath     string
	ContentType string
	Data        []byte
}

func miniAppContentType(relPath string) string {
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs", ".cjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".mp3":
		return "audio/mpeg"
	case ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".txt", ".atlas", ".fnt":
		return "text/plain; charset=utf-8"
	case ".xml":
		return "application/xml; charset=utf-8"
	}
	if detected := mime.TypeByExtension(ext); detected != "" {
		return detected
	}
	return "application/octet-stream"
}

func validateZipEntryPath(rawName string) (string, error) {
	if rawName == "" || strings.ContainsRune(rawName, 0) {
		return "", errors.New("压缩包包含非法空文件名")
	}
	if strings.HasPrefix(rawName, "/") || strings.HasPrefix(rawName, "\\") {
		return "", fmt.Errorf("禁止包含绝对路径：%s", rawName)
	}
	if len(rawName) >= 2 && rawName[1] == ':' {
		return "", fmt.Errorf("禁止包含绝对盘符路径：%s", rawName)
	}
	normalized := strings.ReplaceAll(rawName, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("禁止包含路径穿越 (..)：%s", rawName)
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("非法压缩包路径：%s", rawName)
	}
	return cleaned, nil
}

func isIgnoredZipJunk(cleaned string) bool {
	if strings.HasPrefix(cleaned, "__MACOSX/") || cleaned == "__MACOSX" {
		return true
	}
	base := path.Base(cleaned)
	if base == ".DS_Store" || strings.HasPrefix(base, "._") {
		return true
	}
	return false
}

func parseAndValidateMiniAppZip(zr *zip.Reader) ([]extractedMiniAppFile, int64, error) {
	if zr == nil || len(zr.File) == 0 {
		return nil, 0, errors.New("压缩包为空")
	}

	type rawEntry struct {
		file    *zip.File
		cleaned string
	}
	entries := make([]rawEntry, 0, len(zr.File))
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, 0, fmt.Errorf("安全策略禁止符号链接：%s", f.Name)
		}
		cleaned, err := validateZipEntryPath(f.Name)
		if err != nil {
			return nil, 0, err
		}
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		if isIgnoredZipJunk(cleaned) {
			continue
		}
		ext := strings.ToLower(path.Ext(cleaned))
		if _, banned := forbiddenMiniAppExts[ext]; banned {
			return nil, 0, fmt.Errorf("安全策略禁止可执行文件类型 (%s)：%s", ext, cleaned)
		}
		entries = append(entries, rawEntry{file: f, cleaned: cleaned})
		if len(entries) > miniAppMaxZipFiles {
			return nil, 0, fmt.Errorf("压缩包文件数量超过上限（最多 %d 个文件）", miniAppMaxZipFiles)
		}
	}

	if len(entries) == 0 {
		return nil, 0, errors.New("压缩包内未找到有效静态文件")
	}

	// Automatically strip a single common top-level wrapper folder (e.g. dist/ or my-game/).
	var commonPrefix string
	canStrip := true
	for i, e := range entries {
		slash := strings.IndexByte(e.cleaned, '/')
		if slash <= 0 {
			canStrip = false
			break
		}
		top := e.cleaned[:slash]
		if i == 0 {
			commonPrefix = top
		} else if top != commonPrefix {
			canStrip = false
			break
		}
	}

	files := make([]extractedMiniAppFile, 0, len(entries))
	var totalBytes int64
	hasIndexHTML := false
	seenPaths := make(map[string]struct{}, len(entries))

	for _, e := range entries {
		rel := e.cleaned
		if canStrip && commonPrefix != "" {
			rel = strings.TrimPrefix(rel, commonPrefix+"/")
		}
		rel = path.Clean(rel)
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			return nil, 0, fmt.Errorf("非法解压路径：%s", rel)
		}
		if _, dup := seenPaths[rel]; dup {
			continue
		}
		seenPaths[rel] = struct{}{}

		if e.file.UncompressedSize64 > uint64(miniAppMaxUncompressedBytes) {
			return nil, 0, errors.New("压缩包解压后总体积超过 250 MB 上限")
		}
		remaining := int64(miniAppMaxUncompressedBytes) - totalBytes
		if remaining < 0 {
			return nil, 0, errors.New("压缩包解压后总体积超过 250 MB 上限")
		}
		rc, err := e.file.Open()
		if err != nil {
			return nil, 0, fmt.Errorf("读取压缩包条目 %s 失败：%w", rel, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, remaining+1))
		rc.Close()
		if readErr != nil {
			return nil, 0, fmt.Errorf("解压条目 %s 失败：%w", rel, readErr)
		}
		totalBytes += int64(len(data))
		if totalBytes > miniAppMaxUncompressedBytes {
			return nil, 0, errors.New("压缩包解压后总体积超过 250 MB 上限（疑似压缩炸弹）")
		}
		if strings.EqualFold(rel, "index.html") {
			rel = "index.html"
			hasIndexHTML = true
		}
		files = append(files, extractedMiniAppFile{
			RelPath:     rel,
			ContentType: miniAppContentType(rel),
			Data:        data,
		})
	}

	if !hasIndexHTML {
		return nil, 0, errors.New("压缩包根目录缺少入口文件 index.html")
	}
	return files, totalBytes, nil
}

func (s *Server) miniAppLocalBaseDir() string {
	mediaDir := strings.TrimSpace(s.cfg.MediaDir)
	if mediaDir == "" {
		mediaDir = "/data/media"
	}
	return filepath.Join(mediaDir, "miniapps")
}

func (s *Server) uploadMiniAppFilesToOSS(ctx context.Context, slug string, ver int, files []extractedMiniAppFile) error {
	var uploadOne func(ctx context.Context, key, ct string, data []byte) error
	if s.ossUploader != nil {
		uploadOne = s.ossUploader
	} else {
		ossCfg, err := loadOSSConfigFromEnvFile(s.cfg.OSSSyncEnvFile)
		if err != nil {
			return err
		}
		client := &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     60 * time.Second,
			},
		}
		uploadOne = func(c context.Context, key, ct string, data []byte) error {
			return ossV4PutObject(c, ossCfg, client, key, ct, data)
		}
	}

	workers := 8
	if len(files) < workers {
		workers = len(files)
	}
	if workers < 1 {
		workers = 1
	}

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan extractedMiniAppFile, len(files))
	for _, f := range files {
		ch <- f
	}
	close(ch)

	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range ch {
				if uploadCtx.Err() != nil {
					return
				}
				objectKey := fmt.Sprintf("miniapps/%s/v%d/%s", slug, ver, f.RelPath)
				if err := uploadOne(uploadCtx, objectKey, f.ContentType, f.Data); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func (s *Server) writeMiniAppFilesLocally(slug string, ver int, files []extractedMiniAppFile) error {
	rootDir := filepath.Join(s.miniAppLocalBaseDir(), slug, fmt.Sprintf("v%d", ver))
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	for _, f := range files {
		dst := filepath.Join(absRoot, filepath.FromSlash(f.RelPath))
		absDst, err := filepath.Abs(dst)
		if err != nil {
			return err
		}
		if absDst != absRoot && !strings.HasPrefix(absDst, absRoot+string(os.PathSeparator)) {
			return fmt.Errorf("refusing write outside root: %s", f.RelPath)
		}
		if err := os.MkdirAll(filepath.Dir(absDst), 0o755); err != nil {
			return err
		}
		if err := atomicWriteFile(absDst, f.Data); err != nil {
			return err
		}
	}
	return nil
}

// handleAdminUploadMiniAppPackage serves POST /api/v1/admin/mini-apps/{id}/upload-package.
func (s *Server) handleAdminUploadMiniAppPackage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	existing, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, miniAppMaxZipBytes+(4<<20))
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "上传包超过 100 MB 或 multipart 表单无效")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少 file 上传字段")
		return
	}
	defer file.Close()

	if header != nil && header.Filename != "" {
		if ext := strings.ToLower(filepath.Ext(header.Filename)); ext != "" && ext != ".zip" {
			writeErr(w, http.StatusBadRequest, "仅支持上传 .zip 静态资源压缩包")
			return
		}
	}

	tmpZip, err := os.CreateTemp("", "fdb-miniapp-zip-*.zip")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := tmpZip.Name()
	defer os.Remove(tmpPath)

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmpZip, hasher), io.LimitReader(file, miniAppMaxZipBytes+1))
	closeErr := tmpZip.Close()
	if copyErr != nil || closeErr != nil {
		writeErr(w, http.StatusBadRequest, "读取上传 ZIP 包失败")
		return
	}
	if written == 0 {
		writeErr(w, http.StatusBadRequest, "上传的 ZIP 文件为空")
		return
	}
	if written > miniAppMaxZipBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "ZIP 压缩包不能超过 100 MB")
		return
	}

	zr, err := zip.OpenReader(tmpPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "无效的 ZIP 压缩包")
		return
	}
	files, totalUncompressed, err := parseAndValidateMiniAppZip(&zr.Reader)
	zr.Close()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	archiveSHA := hex.EncodeToString(hasher.Sum(nil))
	nextVer := existing.CurrentPkgVersion + 1
	for _, h := range existing.PkgHistory {
		if h.Version >= nextVer {
			nextVer = h.Version + 1
		}
	}

	useOSS := s.ossUploader != nil || strings.TrimSpace(s.cfg.OSSSyncEnvFile) != ""
	var entryURL string
	storageKind := "local"
	if useOSS {
		if err := s.uploadMiniAppFilesToOSS(r.Context(), existing.Slug, nextVer, files); err != nil {
			writeErr(w, http.StatusBadGateway, "上传静态资源至 OSS 失败："+err.Error())
			return
		}
		cdnBase := strings.TrimRight(strings.TrimSpace(s.cfg.MiniAppCDNBaseURL), "/")
		if cdnBase == "" {
			cdnBase = "https://app.aiwl2027.com"
		}
		entryURL = fmt.Sprintf("%s/miniapps/%s/v%d/index.html", cdnBase, existing.Slug, nextVer)
		storageKind = "oss"
	} else {
		if err := s.writeMiniAppFilesLocally(existing.Slug, nextVer, files); err != nil {
			writeErr(w, http.StatusInternalServerError, "写入本地托管目录失败："+err.Error())
			return
		}
		entryURL = fmt.Sprintf("/api/v1/mini-apps/%d/hosted/v%d/index.html", existing.ID, nextVer)
		storageKind = "local"
	}

	note := truncateUTF8(strings.TrimSpace(r.FormValue("note")), 200)
	uploadedBy := ""
	if claims := getClaims(r.Context()); claims != nil {
		uploadedBy = claims.Username
	}
	pkgEntry := models.MiniAppPkgVersion{
		Version:    nextVer,
		URL:        entryURL,
		SHA256:     archiveSHA,
		FileCount:  len(files),
		SizeBytes:  totalUncompressed,
		Note:       note,
		UploadedBy: uploadedBy,
		UploadedAt: time.Now().UTC(),
		Storage:    storageKind,
	}

	patched := *existing
	patched.HostingMode = "oss_static"
	patched.CurrentPkgVersion = nextVer
	patched.FallbackURL = entryURL
	hist := append([]models.MiniAppPkgVersion(nil), existing.PkgHistory...)
	hist = append(hist, pkgEntry)
	if len(hist) > miniAppMaxPkgHistory {
		hist = hist[len(hist)-miniAppMaxPkgHistory:]
	}
	patched.PkgHistory = hist
	if strings.TrimSpace(patched.URL) == "" || (existing.HostingMode == "oss_static" && existing.URL == existing.FallbackURL) {
		patched.URL = entryURL
	}

	updated, err := s.store.UpdateMiniApp(r.Context(), &patched)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated.WSActiveConns = s.getMiniAppWSActiveConns(updated.ID)

	s.recordAdminAction(r, "upload_mini_app_package", "mini_app", strconv.FormatInt(updated.ID, 10), map[string]any{
		"version":    nextVer,
		"url":        entryURL,
		"sha256":     archiveSHA,
		"file_count": len(files),
		"size_bytes": totalUncompressed,
		"storage":    storageKind,
	})
	s.broadcastMiniAppsUpdated(r.Context())

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"version":    nextVer,
		"url":        entryURL,
		"sha256":     archiveSHA,
		"file_count": len(files),
		"size_bytes": totalUncompressed,
		"mini_app":   updated,
	})
}

// handleAdminRollbackMiniAppPackage serves POST /api/v1/admin/mini-apps/{id}/rollback.
func (s *Server) handleAdminRollbackMiniAppPackage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	existing, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || existing == nil {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}
	var req struct {
		Version int `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Version <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid target version")
		return
	}

	var target *models.MiniAppPkgVersion
	wasHostedURL := existing.URL == "" || existing.URL == existing.FallbackURL
	for i := range existing.PkgHistory {
		if existing.PkgHistory[i].URL == existing.URL {
			wasHostedURL = true
		}
		if existing.PkgHistory[i].Version == req.Version {
			cp := existing.PkgHistory[i]
			target = &cp
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, fmt.Sprintf("未找到历史版本 v%d", req.Version))
		return
	}

	patched := *existing
	patched.CurrentPkgVersion = target.Version
	patched.FallbackURL = target.URL
	if wasHostedURL {
		patched.URL = target.URL
	}

	updated, err := s.store.UpdateMiniApp(r.Context(), &patched)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated.WSActiveConns = s.getMiniAppWSActiveConns(updated.ID)

	s.recordAdminAction(r, "rollback_mini_app_package", "mini_app", strconv.FormatInt(updated.ID, 10), map[string]any{
		"version": target.Version,
		"url":     target.URL,
	})
	s.broadcastMiniAppsUpdated(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"mini_app": updated,
	})
}

// handleServeHostedMiniApp serves GET/HEAD /api/v1/mini-apps/{id}/hosted/* for local fallback hosting.
func (s *Server) handleServeHostedMiniApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	optClaims, _, _ := s.parseMiniAppRequestClaimsForApp(r, id)
	if !s.checkFeature(r.Context(), optClaims, "allow_mini_apps") {
		writeErr(w, http.StatusForbidden, "管理员已关闭小程序功能")
		return
	}
	app, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || app == nil || !app.Enabled {
		http.NotFound(w, r)
		return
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
		claims, ok, _ := s.parseMiniAppRequestClaimsForApp(r, app.ID)
		if !ok || claims == nil || !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}
	}

	wildcard := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if wildcard == "" || strings.ContainsRune(wildcard, 0) {
		http.NotFound(w, r)
		return
	}
	cleaned, err := validateZipEntryPath(wildcard)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	appRoot := filepath.Join(s.miniAppLocalBaseDir(), app.Slug)
	absRoot, err := filepath.Abs(appRoot)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	absTarget, err := filepath.Abs(filepath.Join(absRoot, filepath.FromSlash(cleaned)))
	if err != nil || !strings.HasPrefix(absTarget, absRoot+string(os.PathSeparator)) {
		http.NotFound(w, r)
		return
	}
	st, err := os.Stat(absTarget)
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(absTarget)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Del("X-Frame-Options")
	w.Header().Set("Referrer-Policy", "same-origin")
	if !s.isMiniAppSandboxOrigin(r) {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-modals; base-uri 'self'; object-src 'none'")
	} else {
		w.Header().Del("Content-Security-Policy")
	}
	w.Header().Set("Content-Type", miniAppContentType(cleaned))
	if strings.HasSuffix(strings.ToLower(cleaned), ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, filepath.Base(absTarget), st.ModTime(), f)
}

// handleLaunchMiniApp serves GET /api/v1/mini-apps/{id}/launch returning failover & relay metadata.
func (s *Server) handleLaunchMiniApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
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
	if strings.EqualFold(app.Visibility, "admin_only") {
		claims, ok, _ := s.parseMiniAppRequestClaimsForApp(r, app.ID)
		if !ok || claims == nil || !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}
	}

	proxyURL := s.miniAppSandboxURL(fmt.Sprintf("/api/v1/mini-apps/%d/proxy/", app.ID))
	launchURL := app.URL
	if strings.HasPrefix(strings.TrimSpace(launchURL), "/api/v1/mini-apps/") {
		launchURL = s.miniAppSandboxURL(launchURL)
	}
	fallbackURL := app.FallbackURL
	if strings.HasPrefix(strings.TrimSpace(fallbackURL), "/api/v1/mini-apps/") {
		fallbackURL = s.miniAppSandboxURL(fallbackURL)
	}
	hostedURL := ""
	if app.CurrentPkgVersion > 0 {
		hostedURL = s.miniAppSandboxURL(fmt.Sprintf("/api/v1/mini-apps/%d/hosted/v%d/index.html", app.ID, app.CurrentPkgVersion))
	}
	wsRelayURL := ""
	if app.WSRelayEnabled && strings.TrimSpace(app.WSUpstreamURL) != "" {
		wsRelayURL = fmt.Sprintf("/api/v1/mini-apps/%d/ws/", app.ID)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                  app.ID,
		"slug":                app.Slug,
		"title":               app.Title,
		"url":                 launchURL,
		"fallback_url":        fallbackURL,
		"hosted_url":          hostedURL,
		"proxy_url":           proxyURL,
		"route_mode":          app.RouteMode,
		"hosting_mode":        app.HostingMode,
		"open_mode":           app.OpenMode,
		"use_compat_proxy":    app.UseCompatProxy,
		"allow_insecure_ssl":  app.AllowInsecureSSL,
		"ws_relay_enabled":    app.WSRelayEnabled,
		"ws_relay_url":        wsRelayURL,
		"current_pkg_version": app.CurrentPkgVersion,
	})
}

// ============================================================================
// Transparent Authenticated Mini-App WSS Relay with Quota & Concurrency Limits
// ============================================================================

func (s *Server) miniAppWSActiveCounter(appID int64) *atomic.Int64 {
	s.miniAppWSMu.Lock()
	defer s.miniAppWSMu.Unlock()
	if s.miniAppWSConns == nil {
		s.miniAppWSConns = make(map[int64]*atomic.Int64)
	}
	c, ok := s.miniAppWSConns[appID]
	if !ok {
		c = &atomic.Int64{}
		s.miniAppWSConns[appID] = c
	}
	return c
}

func (s *Server) acquireMiniAppWSConn(appID int64, maxConns int) bool {
	if maxConns <= 0 {
		maxConns = 200
	}
	counter := s.miniAppWSActiveCounter(appID)
	for {
		cur := counter.Load()
		if cur >= int64(maxConns) {
			return false
		}
		if counter.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (s *Server) releaseMiniAppWSConn(appID int64) {
	counter := s.miniAppWSActiveCounter(appID)
	for {
		cur := counter.Load()
		if cur <= 0 {
			return
		}
		if counter.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

func (s *Server) getMiniAppWSActiveConns(appID int64) int {
	s.miniAppWSMu.Lock()
	c := s.miniAppWSConns[appID]
	s.miniAppWSMu.Unlock()
	if c == nil {
		return 0
	}
	v := c.Load()
	if v < 0 {
		return 0
	}
	return int(v)
}

func (s *Server) notifyMiniAppQuotaExceededOnce(ctx context.Context, app *models.MiniApp, monthKey string, usedBytes, quotaBytes int64) {
	alertKey := fmt.Sprintf("%d:%s", app.ID, monthKey)
	s.miniAppQuotaAlertMu.Lock()
	if s.miniAppQuotaAlerted == nil {
		s.miniAppQuotaAlerted = make(map[string]bool)
	}
	if s.miniAppQuotaAlerted[alertKey] {
		s.miniAppQuotaAlertMu.Unlock()
		return
	}
	s.miniAppQuotaAlerted[alertKey] = true
	s.miniAppQuotaAlertMu.Unlock()

	usedGB := float64(usedBytes) / float64(1<<30)
	quotaGB := float64(quotaBytes) / float64(1<<30)
	msg := fmt.Sprintf(
		"小程序「%s」(%s) 在 %s 的 WebSocket 中继流量已达上限（%.2f GB / %.0f GB），系统已自动熔断新增中继连接。",
		app.Title, app.Slug, monthKey, usedGB, quotaGB,
	)
	_, _, _ = s.store.UpsertTelemetryIssue(ctx, &models.TelemetryIssue{
		Fingerprint:  computeTelemetryFingerprint("miniapp", "ws_quota_exceeded", app.Slug+":"+monthKey, "/api/v1/mini-apps/"+app.Slug+"/ws"),
		Platform:     "miniapp",
		Category:     "ws_quota_exceeded",
		Severity:     "P1",
		Message:      msg,
		RouteHint:    "/api/v1/mini-apps/" + app.Slug + "/ws",
		SuggestedFix: "请前往管理后台调高该小程序的月度流量配额或检查异常中继连接。",
		HotUpdatable: true,
	})
}

func (s *Server) parseMiniAppRequestClaims(r *http.Request) (*Claims, bool, bool) {
	return s.parseMiniAppRequestClaimsForApp(r, 0)
}

func (s *Server) parseMiniAppRequestClaimsForApp(r *http.Request, expectedAppID int64) (*Claims, bool, bool) {
	if hdr := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(hdr, "Bearer ") {
		if c, ok := s.parseRawJWTClaims(r.Context(), strings.TrimPrefix(hdr, "Bearer ")); ok {
			return c, true, false
		}
	}
	if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
		if c, ok := s.parseRawJWTClaims(r.Context(), qTok); ok {
			return c, true, false
		}
	}
	if qProxyTok := strings.TrimSpace(r.URL.Query().Get("fdb_proxy_token")); qProxyTok != "" {
		if c, ok := s.parseRawJWTClaims(r.Context(), qProxyTok); ok {
			return c, true, false
		}
	}
	if ck, err := r.Cookie(miniAppAuthCookieName); err == nil && ck != nil {
		if c, ok := s.parseMiniAppAuthCookie(r.Context(), ck.Value, expectedAppID); ok {
			return c, true, true
		}
	}
	return nil, false, false
}

func (s *Server) isAllowedMiniAppWSOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	ou, err := url.Parse(origin)
	if err != nil || ou.Host == "" {
		return false
	}
	oh := normalizeHostDefaultPort(ou.Host)
	if oh == normalizeHostDefaultPort(r.Host) {
		return true
	}
	if s.isTrustedProxyRequest(r) {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			if oh == normalizeHostDefaultPort(strings.TrimSpace(strings.Split(xfh, ",")[0])) {
				return true
			}
		}
	}
	for _, base := range []string{s.cfg.PublicAPIURL, s.cfg.MiniAppSandboxBaseURL, s.cfg.MiniAppCDNBaseURL} {
		if bu, bErr := url.Parse(strings.TrimSpace(base)); bErr == nil && bu.Host != "" && oh == normalizeHostDefaultPort(bu.Host) {
			return true
		}
	}
	for _, allowed := range strings.Split(s.cfg.CORSAllowedOrigins, ",") {
		if au, aErr := url.Parse(strings.TrimSpace(allowed)); aErr == nil && au.Host != "" && oh == normalizeHostDefaultPort(au.Host) {
			return true
		}
	}
	return false
}

// ValidateMiniAppWSURL validates an upstream WebSocket relay URL (ws:// or wss://).
func ValidateMiniAppWSURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", nil
	}
	if len(u) > 2048 {
		return "", errors.New("WebSocket 上游地址过长")
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("WebSocket 上游地址包含非法控制字符")
		}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", errors.New("WebSocket 上游地址格式无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "ws" && scheme != "wss" {
		return "", errors.New("WebSocket 上游地址仅支持 wss:// 或 ws:// 协议")
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("WebSocket 上游地址缺少有效域名")
	}
	if parsed.User != nil {
		return "", errors.New("WebSocket 上游地址不允许包含认证信息")
	}
	return parsed.String(), nil
}

func buildMiniAppWSUpstreamTarget(baseRaw, wildcardSubpath, rawClientQuery string) (*url.URL, error) {
	base, err := url.Parse(strings.TrimSpace(baseRaw))
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(base.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return nil, errors.New("invalid ws scheme")
	}
	target := *base
	sub := strings.TrimPrefix(strings.TrimSpace(wildcardSubpath), "/")
	if sub != "" {
		basePath := strings.TrimRight(target.Path, "/")
		target.Path = basePath + "/" + sub
	}
	mergedQuery := target.Query()
	if rawClientQuery != "" {
		if cq, qErr := url.ParseQuery(rawClientQuery); qErr == nil {
			for k, vals := range cq {
				lk := strings.ToLower(k)
				if lk == "token" || lk == "fdb_proxy_token" || lk == "fdb_proxy_ticket" || lk == "ticket" {
					continue
				}
				for _, v := range vals {
					mergedQuery.Add(k, v)
				}
			}
		}
	}
	target.RawQuery = mergedQuery.Encode()
	return &target, nil
}

func parseWSRequestedSubprotocols(r *http.Request) []string {
	raw := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// handleMiniAppWSRelay serves GET /api/v1/mini-apps/{id}/ws and /api/v1/mini-apps/{id}/ws/*.
func (s *Server) handleMiniAppWSRelay(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}

	var claims *Claims
	var ok, authedByCookie bool
	// Preferred: short-lived scoped WS ticket bound strictly to (user_id, session_id, mini_app_id, purpose="miniapp_ws").
	rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if rawTicket == "" {
		rawTicket = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if rawTicket == "" {
		if ah := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(ah, "Bearer ") {
			rawTicket = strings.TrimSpace(strings.TrimPrefix(ah, "Bearer "))
		}
	}
	if rawTicket != "" {
		if tc, tErr := s.VerifyMiniAppWSTicket(rawTicket, id); tErr == nil && tc != nil {
			// R25-SRV-11: Re-verify live user status (active & !frozen), live Role, and !IsSessionRevoked!
			if liveClaims, liveOK := s.verifyLiveClaims(r.Context(), tc.UID, tc.SessionID); liveOK && liveClaims != nil {
				claims = liveClaims
				ok = true
			}
		}
	}
	if !ok {
		claims, ok, authedByCookie = s.parseMiniAppRequestClaimsForApp(r, id)
	}
	if !ok || claims == nil {
		writeErr(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	if !s.checkFeature(r.Context(), claims, "allow_mini_apps") {
		writeErr(w, http.StatusForbidden, "管理员已关闭小程序功能")
		return
	}
	if authedByCookie && !s.isAllowedMiniAppWSOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-origin cookie websocket rejected")
		return
	}

	app, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || app == nil || !app.Enabled {
		writeErr(w, http.StatusNotFound, "mini app not found")
		return
	}
	if strings.EqualFold(app.Visibility, "admin_only") && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "admin permission required")
		return
	}
	if !app.WSRelayEnabled || strings.TrimSpace(app.WSUpstreamURL) == "" {
		writeErr(w, http.StatusForbidden, "该小程序未开启 WebSocket 中继")
		return
	}

	targetURL, err := buildMiniAppWSUpstreamTarget(app.WSUpstreamURL, chi.URLParam(r, "*"), r.URL.RawQuery)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "invalid ws upstream url")
		return
	}
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(targetURL.Hostname()) {
		writeErr(w, http.StatusForbidden, "WebSocket 上游目标被 SSRF 安全策略拦截")
		return
	}

	monthKey := time.Now().UTC().Format("2006-01")
	quotaGB := app.MonthlyQuotaGB
	if quotaGB <= 0 {
		quotaGB = 50
	}
	quotaBytes := int64(quotaGB) * (1 << 30)
	currentUsed := int64(0)
	if app.UsedBytesMonthKey == monthKey {
		currentUsed = app.UsedBytesMonth
	}
	if currentUsed >= quotaBytes {
		s.notifyMiniAppQuotaExceededOnce(r.Context(), app, monthKey, currentUsed, quotaBytes)
		writeErr(w, http.StatusTooManyRequests, "小程序本月 WebSocket 中继流量已达配额上限")
		return
	}

	maxConns := app.WSMaxConns
	if maxConns <= 0 {
		maxConns = 200
	}
	if !s.acquireMiniAppWSConn(app.ID, maxConns) {
		writeErr(w, http.StatusTooManyRequests, "小程序 WebSocket 并发连接数已达上限")
		return
	}
	defer s.releaseMiniAppWSConn(app.ID)

	// Dial upstream FIRST using SSRF-safe dialer (Timeout: 0 so long-lived WS connections never time out!).
	wsTransport := &http.Transport{
		DialContext:         s.proxyDialContext,
		TLSHandshakeTimeout: 12 * time.Second,
		TLSClientConfig:     buildMiniAppTLSConfig(app.AllowInsecureSSL, app.PinnedSSLSHA256),
	}
	defer wsTransport.CloseIdleConnections()

	subprotocols := parseWSRequestedSubprotocols(r)
	dialCtx, dialCancel := context.WithTimeout(r.Context(), 15*time.Second)
	upConn, _, dialErr := websocket.Dial(dialCtx, targetURL.String(), &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: wsTransport},
		Subprotocols: subprotocols,
	})
	dialCancel()
	if dialErr != nil {
		if errors.Is(dialErr, errProxySSRFBlocked) {
			writeErr(w, http.StatusForbidden, "WebSocket 上游目标被 SSRF 安全策略拦截")
			return
		}
		log.Printf("[mini-app-ws] upstream dial failed app_id=%d: %v", app.ID, dialErr)
		writeErr(w, http.StatusBadGateway, "无法连接小程序 WebSocket 上游")
		return
	}
	upConn.SetReadLimit(miniAppWSReadLimit)

	var acceptProtos []string
	if negotiated := upConn.Subprotocol(); negotiated != "" {
		acceptProtos = []string{negotiated}
	}
	clientConn, accErr := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		Subprotocols:       acceptProtos,
	})
	if accErr != nil {
		_ = upConn.Close(websocket.StatusInternalError, "client accept failed")
		return
	}
	clientConn.SetReadLimit(miniAppWSReadLimit)

	relayCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var pendingBytes atomic.Int64
	flushBytes := func() bool {
		delta := pendingBytes.Swap(0)
		if delta <= 0 {
			return false
		}
		fctx, fcancel := context.WithTimeout(context.Background(), 3*time.Second)
		total, fErr := s.store.AddMiniAppRelayBytes(fctx, app.ID, monthKey, delta)
		fcancel()
		if fErr == nil && total >= quotaBytes {
			s.notifyMiniAppQuotaExceededOnce(context.Background(), app, monthKey, total, quotaBytes)
			return true
		}
		return false
	}

	var wg sync.WaitGroup
	wg.Add(4)

	// Periodic traffic flusher & live quota enforcer.
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(miniAppWSMeterFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-relayCtx.Done():
				return
			case <-ticker.C:
				if flushBytes() {
					_ = clientConn.Close(websocket.StatusPolicyViolation, "monthly quota exceeded")
					_ = upConn.Close(websocket.StatusNormalClosure, "monthly quota exceeded")
					cancel()
					return
				}
			}
		}
	}()

	// 25s ping/pong keepalive on both legs to reclaim zombie/half-open relay connections.
	go func() {
		defer wg.Done()
		pingTicker := time.NewTicker(25 * time.Second)
		defer pingTicker.Stop()
		for {
			select {
			case <-relayCtx.Done():
				return
			case <-pingTicker.C:
				pctx, pcancel := context.WithTimeout(relayCtx, 10*time.Second)
				cErr := clientConn.Ping(pctx)
				uErr := upConn.Ping(pctx)
				pcancel()
				if cErr != nil || uErr != nil {
					cancel()
					return
				}
			}
		}
	}()

	pump := func(src, dst *websocket.Conn) {
		defer wg.Done()
		for {
			rctx, rcancel := context.WithTimeout(relayCtx, 90*time.Second)
			msgType, data, err := src.Read(rctx)
			rcancel()
			if err != nil {
				cancel()
				return
			}
			if len(data) > 0 {
				if pendingBytes.Add(int64(len(data))) >= miniAppWSMeterFlushBytes {
					if flushBytes() {
						_ = clientConn.Close(websocket.StatusPolicyViolation, "monthly quota exceeded")
						_ = upConn.Close(websocket.StatusNormalClosure, "monthly quota exceeded")
						cancel()
						return
					}
				}
			}
			wctx, wcancel := context.WithTimeout(relayCtx, 15*time.Second)
			wErr := dst.Write(wctx, msgType, data)
			wcancel()
			if wErr != nil {
				cancel()
				return
			}
		}
	}

	go pump(clientConn, upConn)
	go pump(upConn, clientConn)

	<-relayCtx.Done()
	_ = clientConn.Close(websocket.StatusNormalClosure, "relay closed")
	_ = upConn.Close(websocket.StatusNormalClosure, "relay closed")
	wg.Wait()
	flushBytes()
}
