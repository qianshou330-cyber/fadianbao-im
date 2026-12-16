package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
)

const (
	ossMediaKeyPrefix          = "media/"
	ossMediaSyncThresholdBytes = 10 << 20        // <= 10MB sync write-through; > 10MB async worker
	ossLocalCacheMaxAge        = 7 * 24 * time.Hour
	ossLocalCacheMaxBytes      = int64(30) << 30 // 30 GB local SSD hot-cache cap
	ossBackfillMaxConcurrency  = 8
)

// Package-level vars (rather than consts) so unit tests can exercise real multipart upload with small payloads.
var (
	ossMultipartThresholdBytes int64 = 20 << 20 // >20MB files use Alibaba Cloud OSS Multipart Upload
	ossMultipartPartSize       int64 = 8 << 20  // 8MB parts (OSS minimum 100KB except last part; 8MB supports up to 80GB)
)

// MediaObjectStore provides pure-Go zero-dependency Alibaba Cloud OSS V4
// PUT/Multipart/GET/HEAD/DELETE + Range support under the bucket's media/ prefix (and raw keys like branding/).
type MediaObjectStore struct {
	cfg        *ossRuntimeConfig
	httpClient *http.Client

	workerOnce sync.Once
	asyncQueue chan ossSyncJob

	backfillMu       sync.Mutex
	backfillInFlight map[string]struct{}
	backfillSem      chan struct{}
}

type ossSyncJob struct {
	fileID   string
	mediaDir string
	keys     []ossUploadKeySpec
	onSynced func()
}

type ossUploadKeySpec struct {
	relKey      string
	contentType string
}

type ossInitiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

type ossCompleteMultipartRequest struct {
	XMLName xml.Name           `xml:"CompleteMultipartUpload"`
	Parts   []ossCompletedPart `xml:"Part"`
}

type ossCompletedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// NewMediaObjectStore creates a MediaObjectStore directly from config & optional HTTP client (used by tests too).
// Streaming downloads and large multipart uploads rely on ResponseHeaderTimeout + per-call contexts rather than a
// fixed total http.Client.Timeout that would kill 100MB-2GB transfers.
func NewMediaObjectStore(cfg *ossRuntimeConfig, client *http.Client) *MediaObjectStore {
	if cfg == nil {
		return nil
	}
	if client == nil {
		transport := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		client = &http.Client{
			Transport: transport,
		}
	}
	return &MediaObjectStore{
		cfg:              cfg,
		httpClient:       client,
		backfillInFlight: make(map[string]struct{}),
		backfillSem:      make(chan struct{}, ossBackfillMaxConcurrency),
	}
}

// NewMediaObjectStoreWithClient constructs a MediaObjectStore with explicit parameters and custom HTTP client.
func NewMediaObjectStoreWithClient(bucket, region, endpoint, accessKeyID, accessKeySecret string, client *http.Client) *MediaObjectStore {
	return NewMediaObjectStore(&ossRuntimeConfig{
		Bucket:          bucket,
		Region:          region,
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		AccessKeySecret: accessKeySecret,
	}, client)
}

// NewMediaObjectStoreFromEnvFile loads OSS credentials from OSS_SYNC_ENV_FILE; returns nil silently if unconfigured.
func NewMediaObjectStoreFromEnvFile(envFilePath string) *MediaObjectStore {
	if strings.TrimSpace(envFilePath) == "" {
		return nil
	}
	cfg, err := loadOSSConfigFromEnvFile(envFilePath)
	if err != nil {
		log.Printf("[oss-media] OSS not enabled (%s): %v", envFilePath, err)
		return nil
	}
	log.Printf("[oss-media] initialized bucket=%s region=%s prefix=%s", cfg.Bucket, cfg.Region, ossMediaKeyPrefix)
	return NewMediaObjectStore(cfg, nil)
}

// ConfigSummary returns bucket, region, and media prefix for Admin OSS status diagnostics (never leaks secrets).
func (m *MediaObjectStore) ConfigSummary() (bucket, region, prefix string) {
	if m == nil || m.cfg == nil {
		return "", "", ossMediaKeyPrefix
	}
	return m.cfg.Bucket, m.cfg.Region, ossMediaKeyPrefix
}

func ossMediaObjectKey(relKey string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimLeft(strings.TrimSpace(relKey), "/")))
	clean = strings.TrimPrefix(clean, "./")
	if strings.HasPrefix(clean, ossMediaKeyPrefix) {
		return clean
	}
	return ossMediaKeyPrefix + clean
}

func ossRawObjectKey(rawKey string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimLeft(strings.TrimSpace(rawKey), "/")))
	return strings.TrimPrefix(clean, "./")
}

func buildOSSQueryString(query url.Values) string {
	if len(query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), query[k]...)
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
	return strings.Join(parts, "&")
}

func (m *MediaObjectStore) signRequestWithQuery(method, objectKey, contentType string, query url.Values, extraHeaders map[string]string) (reqURL, host string, signed ossV4SignResult, err error) {
	_, host, reqURL, err = ossVirtualHostedTarget(m.cfg.Endpoint, m.cfg.Bucket, objectKey)
	if err != nil {
		return "", "", ossV4SignResult{}, err
	}
	if qs := buildOSSQueryString(query); qs != "" {
		reqURL += "?" + qs
	}
	now := time.Now().UTC()
	headers := map[string]string{
		"host":                 host,
		"x-oss-content-sha256": "UNSIGNED-PAYLOAD",
		"x-oss-date":           now.Format("20060102T150405Z"),
	}
	if contentType != "" {
		headers["content-type"] = contentType
	}
	if m.cfg.SecurityToken != "" {
		headers["x-oss-security-token"] = m.cfg.SecurityToken
	}
	for k, v := range extraHeaders {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "" && v != "" {
			headers[lk] = v
		}
	}
	signed = buildOSSV4Signature(ossV4SignInput{
		Method:            method,
		Bucket:            m.cfg.Bucket,
		ObjectKey:         objectKey,
		Query:             query,
		Headers:           headers,
		AdditionalHeaders: []string{"host"},
		Region:            m.cfg.Region,
		AccessKeyID:       m.cfg.AccessKeyID,
		AccessKeySecret:   m.cfg.AccessKeySecret,
		TimestampUTC:      now,
	})
	return reqURL, host, signed, nil
}

func (m *MediaObjectStore) signRequest(method, objectKey, contentType string, extraHeaders map[string]string) (reqURL, host string, signed ossV4SignResult, err error) {
	return m.signRequestWithQuery(method, objectKey, contentType, nil, extraHeaders)
}

func (m *MediaObjectStore) putRawBytes(ctx context.Context, objKey, contentType string, data []byte) error {
	if m == nil || m.cfg == nil {
		return errors.New("oss media store not configured")
	}
	if contentType == "" {
		contentType = detectMediaContentType(objKey)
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
		reqURL, host, signed, err := m.signRequest(http.MethodPut, objKey, contentType, nil)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Host = host
		req.ContentLength = int64(len(data))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
		req.Header.Set("x-oss-date", signed.XOSSDate)
		req.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
		if m.cfg.SecurityToken != "" {
			req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
		}
		req.Header.Set("Authorization", signed.Authorization)

		resp, err := m.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("OSS PUT %s failed: HTTP %d: %s", objKey, resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	return lastErr
}

// PutBytes uploads raw bytes to oss://<bucket>/media/<relKey> with retry.
func (m *MediaObjectStore) PutBytes(ctx context.Context, relKey, contentType string, data []byte) error {
	return m.putRawBytes(ctx, ossMediaObjectKey(relKey), contentType, data)
}

// PutRawBytes uploads raw bytes to an exact bucket key (e.g. branding/<filename>) without adding media/.
func (m *MediaObjectStore) PutRawBytes(ctx context.Context, rawKey, contentType string, data []byte) error {
	return m.putRawBytes(ctx, ossRawObjectKey(rawKey), contentType, data)
}

// PutFile streams a local file from disk to oss://<bucket>/media/<relKey> without buffering large videos in RAM.
// Files larger than ossMultipartThresholdBytes (default 20MB) automatically use Alibaba Cloud OSS Multipart Upload
// with 8MB parts, per-part retry, and AbortMultipartUpload cleanup on failure.
func (m *MediaObjectStore) PutFile(ctx context.Context, relKey, absPath, contentType string) error {
	if m == nil || m.cfg == nil {
		return errors.New("oss media store not configured")
	}
	st, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	if contentType == "" {
		contentType = detectMediaContentType(relKey)
	}
	objKey := ossMediaObjectKey(relKey)
	if ossMultipartThresholdBytes > 0 && st.Size() > ossMultipartThresholdBytes {
		return m.putFileMultipart(ctx, objKey, absPath, st.Size(), contentType)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		f, openErr := os.Open(absPath)
		if openErr != nil {
			return openErr
		}
		reqURL, host, signed, err := m.signRequest(http.MethodPut, objKey, contentType, nil)
		if err != nil {
			f.Close()
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, f)
		if err != nil {
			f.Close()
			return err
		}
		req.Host = host
		req.ContentLength = st.Size()
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
		req.Header.Set("x-oss-date", signed.XOSSDate)
		req.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
		if m.cfg.SecurityToken != "" {
			req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
		}
		req.Header.Set("Authorization", signed.Authorization)

		resp, doErr := m.httpClient.Do(req)
		_ = f.Close()
		if doErr != nil {
			lastErr = doErr
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("OSS PUT file %s failed: HTTP %d: %s", objKey, resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	return lastErr
}

func (m *MediaObjectStore) putFileMultipart(ctx context.Context, objKey, absPath string, totalSize int64, contentType string) error {
	partSize := ossMultipartPartSize
	if partSize <= 0 {
		partSize = 8 << 20
	}
	// Ensure <= 10,000 parts (OSS hard limit)
	if totalSize/partSize >= 9999 {
		partSize = (totalSize / 9999) + 1
	}

	uploadID, err := m.initiateMultipartUpload(ctx, objKey, contentType)
	if err != nil {
		return err
	}

	f, err := os.Open(absPath)
	if err != nil {
		m.abortMultipartUpload(objKey, uploadID)
		return err
	}
	defer f.Close()

	var parts []ossCompletedPart
	partNum := 1
	for offset := int64(0); offset < totalSize; offset += partSize {
		n := partSize
		if offset+n > totalSize {
			n = totalSize - offset
		}
		etag, upErr := m.uploadMultipartPart(ctx, objKey, uploadID, partNum, f, offset, n)
		if upErr != nil {
			m.abortMultipartUpload(objKey, uploadID)
			return upErr
		}
		parts = append(parts, ossCompletedPart{
			PartNumber: partNum,
			ETag:       etag,
		})
		partNum++
	}

	if err := m.completeMultipartUpload(ctx, objKey, uploadID, parts); err != nil {
		m.abortMultipartUpload(objKey, uploadID)
		return err
	}
	return nil
}

func (m *MediaObjectStore) initiateMultipartUpload(ctx context.Context, objKey, contentType string) (string, error) {
	query := url.Values{"uploads": {""}}
	reqURL, host, signed, err := m.signRequestWithQuery(http.MethodPost, objKey, contentType, query, nil)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, nil)
	if err != nil {
		return "", err
	}
	req.Host = host
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("x-oss-date", signed.XOSSDate)
	req.Header.Set("Cache-Control", "public, max-age=31536000, immutable")
	if m.cfg.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
	}
	req.Header.Set("Authorization", signed.Authorization)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("OSS InitiateMultipartUpload %s failed: HTTP %d: %s", objKey, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed ossInitiateMultipartResult
	if err := xml.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.UploadID) == "" {
		return "", fmt.Errorf("OSS InitiateMultipartUpload %s missing UploadId: %s", objKey, strings.TrimSpace(string(body)))
	}
	return strings.TrimSpace(parsed.UploadID), nil
}

func (m *MediaObjectStore) uploadMultipartPart(ctx context.Context, objKey, uploadID string, partNumber int, ra io.ReaderAt, offset, length int64) (string, error) {
	query := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		reqURL, host, signed, err := m.signRequestWithQuery(http.MethodPut, objKey, "", query, nil)
		if err != nil {
			return "", err
		}
		sr := io.NewSectionReader(ra, offset, length)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, sr)
		if err != nil {
			return "", err
		}
		req.Host = host
		req.ContentLength = length
		req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
		req.Header.Set("x-oss-date", signed.XOSSDate)
		if m.cfg.SecurityToken != "" {
			req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
		}
		req.Header.Set("Authorization", signed.Authorization)

		resp, doErr := m.httpClient.Do(req)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if etag == "" {
				return "", fmt.Errorf("OSS UploadPart %s part=%d missing ETag", objKey, partNumber)
			}
			return etag, nil
		}
		lastErr = fmt.Errorf("OSS UploadPart %s part=%d failed: HTTP %d: %s", objKey, partNumber, resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	return "", lastErr
}

func (m *MediaObjectStore) completeMultipartUpload(ctx context.Context, objKey, uploadID string, parts []ossCompletedPart) error {
	payload, err := xml.Marshal(ossCompleteMultipartRequest{Parts: parts})
	if err != nil {
		return err
	}
	query := url.Values{"uploadId": {uploadID}}
	const xmlCT = "application/xml"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		reqURL, host, signed, err := m.signRequestWithQuery(http.MethodPost, objKey, xmlCT, query, nil)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Host = host
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", xmlCT)
		req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
		req.Header.Set("x-oss-date", signed.XOSSDate)
		if m.cfg.SecurityToken != "" {
			req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
		}
		req.Header.Set("Authorization", signed.Authorization)

		resp, doErr := m.httpClient.Do(req)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("OSS CompleteMultipartUpload %s failed: HTTP %d: %s", objKey, resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	return lastErr
}

func (m *MediaObjectStore) abortMultipartUpload(objKey, uploadID string) {
	if m == nil || m.cfg == nil || uploadID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	query := url.Values{"uploadId": {uploadID}}
	reqURL, host, signed, err := m.signRequestWithQuery(http.MethodDelete, objKey, "", query, nil)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return
	}
	req.Host = host
	req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("x-oss-date", signed.XOSSDate)
	if m.cfg.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
	}
	req.Header.Set("Authorization", signed.Authorization)
	resp, err := m.httpClient.Do(req)
	if err == nil && resp != nil {
		resp.Body.Close()
	}
}

func (m *MediaObjectStore) getRawObject(ctx context.Context, objKey, rangeHeader string) (*http.Response, error) {
	if m == nil || m.cfg == nil {
		return nil, errors.New("oss media store not configured")
	}
	reqURL, host, signed, err := m.signRequest(http.MethodGet, objKey, "", nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("x-oss-date", signed.XOSSDate)
	if m.cfg.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
	}
	if strings.TrimSpace(rangeHeader) != "" {
		req.Header.Set("Range", strings.TrimSpace(rangeHeader))
	}
	req.Header.Set("Authorization", signed.Authorization)
	return m.httpClient.Do(req)
}

// GetObject fetches an object under media/<relKey> (optionally with an HTTP Range header) from OSS. Caller must close resp.Body.
func (m *MediaObjectStore) GetObject(ctx context.Context, relKey, rangeHeader string) (*http.Response, error) {
	return m.getRawObject(ctx, ossMediaObjectKey(relKey), rangeHeader)
}

// GetRawObject fetches an exact bucket key (e.g. branding/<filename>) from OSS. Caller must close resp.Body.
func (m *MediaObjectStore) GetRawObject(ctx context.Context, rawKey, rangeHeader string) (*http.Response, error) {
	return m.getRawObject(ctx, ossRawObjectKey(rawKey), rangeHeader)
}

func (m *MediaObjectStore) headRawObject(ctx context.Context, objKey string) (int64, string, bool, error) {
	if m == nil || m.cfg == nil {
		return 0, "", false, errors.New("oss media store not configured")
	}
	reqURL, host, signed, err := m.signRequest(http.MethodHead, objKey, "", nil)
	if err != nil {
		return 0, "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, reqURL, nil)
	if err != nil {
		return 0, "", false, err
	}
	req.Host = host
	req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("x-oss-date", signed.XOSSDate)
	if m.cfg.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
	}
	req.Header.Set("Authorization", signed.Authorization)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return 0, "", false, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, "", false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, "", false, fmt.Errorf("OSS HEAD %s failed: HTTP %d", objKey, resp.StatusCode)
	}
	cl, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return cl, resp.Header.Get("Content-Type"), true, nil
}

// HeadObject checks whether media/<relKey> exists in OSS and returns its size & Content-Type.
func (m *MediaObjectStore) HeadObject(ctx context.Context, relKey string) (int64, string, bool, error) {
	return m.headRawObject(ctx, ossMediaObjectKey(relKey))
}

// HeadRawObject checks whether an exact bucket key exists in OSS.
func (m *MediaObjectStore) HeadRawObject(ctx context.Context, rawKey string) (int64, string, bool, error) {
	return m.headRawObject(ctx, ossRawObjectKey(rawKey))
}

// DeleteObject removes media/<relKey> from OSS (404 treated as idempotent success).
func (m *MediaObjectStore) DeleteObject(ctx context.Context, relKey string) error {
	if m == nil || m.cfg == nil || strings.TrimSpace(relKey) == "" {
		return nil
	}
	objKey := ossMediaObjectKey(relKey)
	reqURL, host, signed, err := m.signRequest(http.MethodDelete, objKey, "", nil)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("x-oss-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("x-oss-date", signed.XOSSDate)
	if m.cfg.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", m.cfg.SecurityToken)
	}
	req.Header.Set("Authorization", signed.Authorization)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("OSS DELETE %s failed: HTTP %d", objKey, resp.StatusCode)
}

// ReadRange fetches an exact [offset, offset+limit-1] byte slice from OSS (used by MTProto upload.getFile fallback).
func (m *MediaObjectStore) ReadRange(ctx context.Context, relKey string, offset int64, limit int) ([]byte, error) {
	if m == nil || m.cfg == nil {
		return nil, os.ErrNotExist
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 1024*1024 {
		limit = 512 * 1024
	}
	rangeHdr := fmt.Sprintf("bytes=%d-%d", offset, offset+int64(limit)-1)
	resp, err := m.GetObject(ctx, relKey, rangeHdr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return []byte{}, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("OSS range GET %s status %d", relKey, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
}

// ReadBytes downloads an entire small object (e.g. sticker or thumbnail) from OSS up to maxBytes.
func (m *MediaObjectStore) ReadBytes(ctx context.Context, relKey string, maxBytes int64) ([]byte, error) {
	if m == nil || m.cfg == nil {
		return nil, os.ErrNotExist
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	resp, err := m.GetObject(ctx, relKey, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OSS GET %s status %d", relKey, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

// DownloadToLocalCache downloads an object from OSS and atomically populates absPath in the local SSD hot cache.
func (m *MediaObjectStore) DownloadToLocalCache(ctx context.Context, relKey, absPath string) error {
	if m == nil || m.cfg == nil {
		return os.ErrNotExist
	}
	resp, err := m.GetObject(ctx, relKey, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("OSS GET %s failed: HTTP %d", relKey, resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return err
	}
	tmp := absPath + ".oss." + randomHex(4)
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, absPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// TriggerLocalCacheBackfill schedules a bounded, deduplicated (singleflight + 8-slot semaphore) background
// download from OSS to the local SSD hot cache so concurrent requests never trigger thundering herds.
func (m *MediaObjectStore) TriggerLocalCacheBackfill(relKey, absPath string) bool {
	return m.TriggerLocalCacheBackfillWithCallback(relKey, absPath, nil)
}

// TriggerLocalCacheBackfillWithCallback runs TriggerLocalCacheBackfill and invokes onSuccess if the file was written locally.
func (m *MediaObjectStore) TriggerLocalCacheBackfillWithCallback(relKey, absPath string, onSuccess func()) bool {
	if m == nil || m.cfg == nil || strings.TrimSpace(relKey) == "" || strings.TrimSpace(absPath) == "" {
		return false
	}
	m.backfillMu.Lock()
	if m.backfillInFlight == nil {
		m.backfillInFlight = make(map[string]struct{})
	}
	if m.backfillSem == nil {
		m.backfillSem = make(chan struct{}, ossBackfillMaxConcurrency)
	}
	if _, exists := m.backfillInFlight[relKey]; exists {
		m.backfillMu.Unlock()
		return false
	}
	select {
	case m.backfillSem <- struct{}{}:
		m.backfillInFlight[relKey] = struct{}{}
	default:
		// All 8 backfill slots busy; skip background cache warming to protect origin bandwidth & goroutine count.
		m.backfillMu.Unlock()
		return false
	}
	m.backfillMu.Unlock()

	go func(rk, ap string) {
		defer func() {
			m.backfillMu.Lock()
			delete(m.backfillInFlight, rk)
			m.backfillMu.Unlock()
			<-m.backfillSem
		}()
		bctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := m.DownloadToLocalCache(bctx, rk, ap); err == nil && onSuccess != nil {
			onSuccess()
		}
	}(relKey, absPath)
	return true
}

func (m *MediaObjectStore) ensureWorkers() {
	m.workerOnce.Do(func() {
		m.asyncQueue = make(chan ossSyncJob, 512)
		for i := 0; i < 4; i++ {
			go func() {
				for job := range m.asyncQueue {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
					allOK := true
					uploadedAny := false
					for _, k := range job.keys {
						abs := filepath.Join(job.mediaDir, filepath.FromSlash(k.relKey))
						if _, statErr := os.Stat(abs); statErr != nil {
							continue
						}
						if err := m.PutFile(ctx, k.relKey, abs, k.contentType); err != nil {
							log.Printf("[oss-media] async upload failed file_id=%s key=%s: %v", job.fileID, k.relKey, err)
							allOK = false
						} else {
							uploadedAny = true
						}
					}
					cancel()
					if allOK && uploadedAny && job.onSynced != nil {
						job.onSynced()
					}
				}
			}()
		}
	})
}

func (m *MediaObjectStore) enqueueAsync(job ossSyncJob) bool {
	if m == nil {
		return false
	}
	m.ensureWorkers()
	select {
	case m.asyncQueue <- job:
		return true
	default:
		log.Printf("[oss-media] async queue full; dropping upload task for file_id=%s", job.fileID)
		return false
	}
}

func detectMediaContentType(relKey string) string {
	ext := strings.ToLower(filepath.Ext(relKey))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".tgs":
		return "application/x-tgsticker"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".mp3":
		return "audio/mpeg"
	case ".pdf":
		return "application/pdf"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func mediaKeysForOSS(mf *models.MediaFile) []ossUploadKeySpec {
	if mf == nil {
		return nil
	}
	seen := make(map[string]struct{}, 5)
	var out []ossUploadKeySpec
	add := func(relKey, ct string) {
		relKey = strings.TrimSpace(relKey)
		if relKey == "" {
			return
		}
		if _, dup := seen[relKey]; dup {
			return
		}
		seen[relKey] = struct{}{}
		if ct == "" {
			ct = detectMediaContentType(relKey)
		}
		out = append(out, ossUploadKeySpec{relKey: relKey, contentType: ct})
	}
	add(mf.StorageKey, mf.MimeType)
	add(mf.TranscodedKey, "video/mp4")
	add(mf.ThumbKey, "image/jpeg")
	add(mf.PreviewKey, "image/jpeg")
	add(mf.PosterKey, "image/jpeg")
	return out
}

// SetMediaObjectStore attaches or overrides the OSS MediaObjectStore (also used in unit tests).
func (s *Server) SetMediaObjectStore(store *MediaObjectStore) {
	s.mediaOSSMu.Lock()
	s.mediaOSS = store
	s.mediaOSSMu.Unlock()
}

// MediaObjectStore returns the configured OSS media store, or nil when OSS is not configured.
func (s *Server) MediaObjectStore() *MediaObjectStore {
	if s == nil {
		return nil
	}
	s.mediaOSSMu.RLock()
	m := s.mediaOSS
	s.mediaOSSMu.RUnlock()
	return m
}

func (s *Server) getMediaOSS() *MediaObjectStore {
	return s.MediaObjectStore()
}

// SyncMediaFileToOSS uploads mf and its derivatives to OSS media/ (sync <= 10MB, async > 10MB)
// and sets media_files.oss_synced = TRUE once all present objects are stored in OSS.
// Safe under concurrent callers: snapshots all needed fields before launching async workers and NEVER mutates
// the caller's *models.MediaFile pointer from background goroutines.
func (s *Server) SyncMediaFileToOSS(ctx context.Context, mf *models.MediaFile) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil || mf == nil || mf.FileID == "" {
		return
	}
	// Snapshot immutable values before any async boundary to eliminate data races.
	snap := *mf
	fileID := snap.FileID
	mediaDir := s.cfg.MediaDir
	sizeBytes := snap.SizeBytes
	keys := mediaKeysForOSS(&snap)
	if len(keys) == 0 {
		return
	}

	markSyncedDB := func() {
		if s.store != nil {
			mctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.store.MarkMediaOSSSynced(mctx, fileID, true)
			latest, err := s.store.GetMediaFile(mctx, fileID)
			cancel()
			if err == nil && latest != nil {
				latest.OSSSynced = true
				s.mediaCache.Put(latest)
				return
			}
		}
		cached := snap
		cached.OSSSynced = true
		s.mediaCache.Put(&cached)
	}

	if sizeBytes <= ossMediaSyncThresholdBytes {
		upCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		allOK := true
		uploadedAny := false
		for _, k := range keys {
			abs := filepath.Join(mediaDir, filepath.FromSlash(k.relKey))
			if _, statErr := os.Stat(abs); statErr != nil {
				continue
			}
			if err := ossStore.PutFile(upCtx, k.relKey, abs, k.contentType); err != nil {
				log.Printf("[oss-media] sync upload failed file_id=%s key=%s: %v", fileID, k.relKey, err)
				allOK = false
			} else {
				uploadedAny = true
			}
		}
		if allOK && uploadedAny {
			mf.OSSSynced = true
			markSyncedDB()
		}
		return
	}

	ossStore.enqueueAsync(ossSyncJob{
		fileID:   fileID,
		mediaDir: mediaDir,
		keys:     keys,
		onSynced: markSyncedDB,
	})
}

// StartOSSRetryLoop runs a periodic 5-minute DB sweeper querying media_files WHERE oss_synced = FALSE (limit 50/batch)
// to self-heal any dropped/failed async uploads or transient OSS network outages.
func (s *Server) StartOSSRetryLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.MediaObjectStore() == nil || s.store == nil {
				continue
			}
			queued, synced, remaining, err := s.RunOSSRetryBatch(ctx, 50)
			if err != nil {
				log.Printf("[oss-media] retry sweeper error: %v", err)
			} else if queued > 0 || synced > 0 {
				log.Printf("[oss-media] retry sweeper batch synced=%d queued=%d remaining=%d", synced, queued, remaining)
			}
		}
	}
}

// RunOSSRetryBatch scans up to limit unsynced media_files records (oldest first), uploads local files to OSS
// (sync <= 10MB, async > 10MB), and returns counts of queued, synced, and remaining unsynced records.
func (s *Server) RunOSSRetryBatch(ctx context.Context, limit int) (queued, synced, remaining int, err error) {
	if s == nil || s.store == nil {
		return 0, 0, 0, nil
	}
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		stats, _ := s.store.GetMediaOSSStats(ctx)
		return 0, 0, int(stats.UnsyncedMedia), nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	unsynced, err := s.store.ListUnsyncedMediaFiles(ctx, limit)
	if err != nil {
		return 0, 0, 0, err
	}
	for i := range unsynced {
		mf := unsynced[i]
		keys := mediaKeysForOSS(&mf)
		if len(keys) == 0 {
			continue
		}
		hasLocal := false
		for _, k := range keys {
			abs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(k.relKey))
			if _, statErr := os.Stat(abs); statErr == nil {
				hasLocal = true
				break
			}
		}
		if !hasLocal {
			// Check if primary object already exists in OSS (e.g., DB flag lost after crash)
			if mf.StorageKey != "" {
				hctx, hcancel := context.WithTimeout(ctx, 10*time.Second)
				_, _, exists, hErr := ossStore.HeadObject(hctx, mf.StorageKey)
				hcancel()
				if hErr == nil && exists {
					_ = s.store.MarkMediaOSSSynced(ctx, mf.FileID, true)
					mf.OSSSynced = true
					s.mediaCache.Put(&mf)
					synced++
				}
			}
			continue
		}
		if mf.SizeBytes <= ossMediaSyncThresholdBytes {
			s.SyncMediaFileToOSS(ctx, &mf)
			if mf.OSSSynced {
				synced++
			}
		} else {
			snap := mf
			fileID := snap.FileID
			mediaDir := s.cfg.MediaDir
			enq := ossStore.enqueueAsync(ossSyncJob{
				fileID:   fileID,
				mediaDir: mediaDir,
				keys:     keys,
				onSynced: func() {
					mctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = s.store.MarkMediaOSSSynced(mctx, fileID, true)
					if latest, gErr := s.store.GetMediaFile(mctx, fileID); gErr == nil && latest != nil {
						latest.OSSSynced = true
						s.mediaCache.Put(latest)
					}
					cancel()
				},
			})
			if enq {
				queued++
			}
		}
	}
	if stats, sErr := s.store.GetMediaOSSStats(ctx); sErr == nil {
		remaining = int(stats.UnsyncedMedia)
	}
	return queued, synced, remaining, nil
}

// ReadMediaRangeFromOSS fetches an exact byte range from OSS when a local SSD hot-cache file was evicted.
func (s *Server) ReadMediaRangeFromOSS(ctx context.Context, relKey string, offset int64, limit int) ([]byte, error) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		return nil, os.ErrNotExist
	}
	return ossStore.ReadRange(ctx, relKey, offset, limit)
}

// ReadMediaBytesFromOSS fetches a full small media object (e.g. custom DB sticker) from OSS when evicted locally.
func (s *Server) ReadMediaBytesFromOSS(ctx context.Context, relKey string, maxBytes int64) ([]byte, error) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		return nil, os.ErrNotExist
	}
	return ossStore.ReadBytes(ctx, relKey, maxBytes)
}

// DeleteMediaFileFromOSS removes all unreferenced OSS objects for a deleted MediaFile record.
func (s *Server) DeleteMediaFileFromOSS(ctx context.Context, mf models.MediaFile) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		return
	}
	for _, k := range mediaKeysForOSS(&mf) {
		if s.store != nil {
			if refs, err := s.store.CountMediaStorageKeyRefs(ctx, k.relKey, mf.FileID); err != nil || refs > 0 {
				continue
			}
		}
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = ossStore.DeleteObject(dctx, k.relKey)
		cancel()
	}
}

// StartLocalMediaCacheEvictionLoop periodically evicts local SSD copies ONLY when oss_synced=TRUE
// and the file is older than 7 days (or local media disk usage exceeds 30GB), NEVER touching unsynced files!
func (s *Server) StartLocalMediaCacheEvictionLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.MediaObjectStore() == nil {
				continue
			}
			_, _ = s.EvictOldLocalMediaCache(ctx, ossLocalCacheMaxAge, ossLocalCacheMaxBytes)
		}
	}
}

// EvictOldLocalMediaCache removes local SSD hot-cache copies for OSS-synced media older than maxAge
// (and continues oldest-first if local media dir still exceeds maxLocalBytes). Unsynced media is NEVER evicted.
func (s *Server) EvictOldLocalMediaCache(ctx context.Context, maxAge time.Duration, maxLocalBytes int64) (evictedFiles int, freedBytes int64) {
	if s == nil || s.store == nil || s.MediaObjectStore() == nil || strings.TrimSpace(s.cfg.MediaDir) == "" {
		return 0, 0
	}
	evictKeys := func(mf models.MediaFile) {
		if !mf.OSSSynced {
			return
		}
		allEvicted := true
		for _, k := range mediaKeysForOSS(&mf) {
			if refs, err := s.store.CountMediaStorageKeyRefs(ctx, k.relKey, mf.FileID); err != nil {
				allEvicted = false
				continue
			} else if refs > 0 {
				continue
			}
			abs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(k.relKey))
			st, err := os.Stat(abs)
			if err != nil {
				if !os.IsNotExist(err) {
					allEvicted = false
				}
				continue
			}
			if remErr := os.Remove(abs); remErr == nil {
				evictedFiles++
				freedBytes += st.Size()
			} else if !os.IsNotExist(remErr) {
				allEvicted = false
			}
		}
		if allEvicted {
			_ = s.store.MarkMediaLocalEvicted(ctx, mf.FileID, true)
		}
	}

	if maxAge > 0 {
		cutoff := time.Now().UTC().Add(-maxAge)
		if oldFiles, err := s.store.ListOSSSyncedMediaFilesOlderThan(ctx, cutoff, 500); err == nil {
			for _, mf := range oldFiles {
				evictKeys(mf)
			}
		}
	}

	if maxLocalBytes > 0 {
		var totalBytes int64
		_ = filepath.Walk(s.cfg.MediaDir, func(_ string, info os.FileInfo, err error) error {
			if err == nil && info != nil && !info.IsDir() {
				totalBytes += info.Size()
			}
			return nil
		})
		if totalBytes > maxLocalBytes {
			if syncedFiles, err := s.store.ListOSSSyncedMediaFilesOlderThan(ctx, time.Time{}, 1000); err == nil {
				for _, mf := range syncedFiles {
					if totalBytes <= maxLocalBytes {
						break
					}
					before := freedBytes
					evictKeys(mf)
					totalBytes -= (freedBytes - before)
				}
			}
		}
	}
	return evictedFiles, freedBytes
}

// normalizeCDNURLs trims trailing slashes, validates http(s) schemes, and deduplicates media CDN base URLs.
func normalizeCDNURLs(urls []string) []string {
	if len(urls) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(urls))
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		u := strings.TrimRight(strings.TrimSpace(raw), "/")
		if u == "" {
			continue
		}
		low := strings.ToLower(u)
		if !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "http://") {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

// EffectiveMediaCDNConfig resolves dynamic media_cdn_urls[], primary media_cdn_base_url, and direct_oss_enabled
// from SystemSettings with seamless fallback to Config.MediaCDNBaseURL.
func (s *Server) EffectiveMediaCDNConfig(ctx context.Context) (baseURL string, urls []string, directOSS bool) {
	if s == nil {
		return "", nil, false
	}
	if s.store != nil {
		if sys, err := s.store.GetSettings(ctx); err == nil {
			urls = normalizeCDNURLs(sys.MediaCDNURLs)
			directOSS = sys.MediaCDNDirectOSSEnabled
		}
	}
	cfgBase := strings.TrimRight(strings.TrimSpace(s.cfg.MediaCDNBaseURL), "/")
	if len(urls) == 0 && cfgBase != "" {
		urls = []string{cfgBase}
	} else if cfgBase != "" {
		found := false
		for _, u := range urls {
			if u == cfgBase {
				found = true
				break
			}
		}
		if !found {
			urls = append(urls, cfgBase)
		}
	}
	if len(urls) > 0 {
		baseURL = urls[0]
	} else {
		baseURL = cfgBase
	}
	return baseURL, urls, directOSS
}

// handleAdminMediaOSSStatus serves GET /api/v1/admin/media/oss-status.
func (s *Server) handleAdminMediaOSSStatus(w http.ResponseWriter, r *http.Request) {
	ossStore := s.MediaObjectStore()
	ossEnabled := ossStore != nil
	bucket, region, prefix := ossStore.ConfigSummary()
	stats, err := s.store.GetMediaOSSStats(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	baseURL, cdnURLs, directOSS := s.EffectiveMediaCDNConfig(r.Context())
	if cdnURLs == nil {
		cdnURLs = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"oss_enabled":        ossEnabled,
		"bucket":             bucket,
		"region":             region,
		"prefix":             prefix,
		"total_media":        stats.TotalMedia,
		"synced_media":       stats.SyncedMedia,
		"unsynced_media":     stats.UnsyncedMedia,
		"media_cdn_base_url": baseURL,
		"media_cdn_urls":     cdnURLs,
		"direct_oss_enabled": directOSS,
	})
}

// handleAdminMediaOSSRetry serves POST /api/v1/admin/media/oss-retry.
func (s *Server) handleAdminMediaOSSRetry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Limit int `json:"limit"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	queued, synced, remaining, err := s.RunOSSRetryBatch(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "media_oss_retry", "media", "batch", map[string]any{
		"limit":     limit,
		"queued":    queued,
		"synced":    synced,
		"remaining": remaining,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"queued":    queued,
		"synced":    synced,
		"remaining": remaining,
	})
}
