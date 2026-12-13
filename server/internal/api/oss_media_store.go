package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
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
)

// MediaObjectStore provides pure-Go zero-dependency Alibaba Cloud OSS V4
// PUT/GET/HEAD/DELETE + Range support under the bucket's media/ prefix.
type MediaObjectStore struct {
	cfg        *ossRuntimeConfig
	httpClient *http.Client

	workerOnce sync.Once
	asyncQueue chan ossSyncJob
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

// NewMediaObjectStore creates a MediaObjectStore directly from config & optional HTTP client (used by tests too).
func NewMediaObjectStore(cfg *ossRuntimeConfig, client *http.Client) *MediaObjectStore {
	if cfg == nil {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	return &MediaObjectStore{
		cfg:        cfg,
		httpClient: client,
	}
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

func ossMediaObjectKey(relKey string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimLeft(strings.TrimSpace(relKey), "/")))
	clean = strings.TrimPrefix(clean, "./")
	if strings.HasPrefix(clean, ossMediaKeyPrefix) {
		return clean
	}
	return ossMediaKeyPrefix + clean
}

func (m *MediaObjectStore) signRequest(method, objectKey, contentType string, extraHeaders map[string]string) (reqURL, host string, signed ossV4SignResult, err error) {
	_, host, reqURL, err = ossVirtualHostedTarget(m.cfg.Endpoint, m.cfg.Bucket, objectKey)
	if err != nil {
		return "", "", ossV4SignResult{}, err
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
		Headers:           headers,
		AdditionalHeaders: []string{"host"},
		Region:            m.cfg.Region,
		AccessKeyID:       m.cfg.AccessKeyID,
		AccessKeySecret:   m.cfg.AccessKeySecret,
		TimestampUTC:      now,
	})
	return reqURL, host, signed, nil
}

// PutBytes uploads raw bytes to oss://<bucket>/media/<relKey> with retry.
func (m *MediaObjectStore) PutBytes(ctx context.Context, relKey, contentType string, data []byte) error {
	if m == nil || m.cfg == nil {
		return errors.New("oss media store not configured")
	}
	if contentType == "" {
		contentType = detectMediaContentType(relKey)
	}
	objKey := ossMediaObjectKey(relKey)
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

// PutFile streams a local file from disk to oss://<bucket>/media/<relKey> without buffering >100MB videos in RAM.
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

// GetObject fetches an object (optionally with an HTTP Range header) from OSS. Caller must close resp.Body.
func (m *MediaObjectStore) GetObject(ctx context.Context, relKey, rangeHeader string) (*http.Response, error) {
	if m == nil || m.cfg == nil {
		return nil, errors.New("oss media store not configured")
	}
	objKey := ossMediaObjectKey(relKey)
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

// HeadObject checks whether media/<relKey> exists in OSS and returns its size & Content-Type.
func (m *MediaObjectStore) HeadObject(ctx context.Context, relKey string) (int64, string, bool, error) {
	if m == nil || m.cfg == nil {
		return 0, "", false, errors.New("oss media store not configured")
	}
	objKey := ossMediaObjectKey(relKey)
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

func (m *MediaObjectStore) ensureWorkers() {
	m.workerOnce.Do(func() {
		m.asyncQueue = make(chan ossSyncJob, 512)
		for i := 0; i < 4; i++ {
			go func() {
				for job := range m.asyncQueue {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					allOK := true
					for _, k := range job.keys {
						abs := filepath.Join(job.mediaDir, filepath.FromSlash(k.relKey))
						if _, statErr := os.Stat(abs); statErr != nil {
							continue
						}
						if err := m.PutFile(ctx, k.relKey, abs, k.contentType); err != nil {
							log.Printf("[oss-media] async upload failed file_id=%s key=%s: %v", job.fileID, k.relKey, err)
							allOK = false
						}
					}
					cancel()
					if allOK && job.onSynced != nil {
						job.onSynced()
					}
				}
			}()
		}
	})
}

func (m *MediaObjectStore) enqueueAsync(job ossSyncJob) {
	if m == nil {
		return
	}
	m.ensureWorkers()
	select {
	case m.asyncQueue <- job:
	default:
		log.Printf("[oss-media] async queue full; dropping upload task for file_id=%s", job.fileID)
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
func (s *Server) SyncMediaFileToOSS(ctx context.Context, mf *models.MediaFile) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil || mf == nil || mf.FileID == "" {
		return
	}
	keys := mediaKeysForOSS(mf)
	if len(keys) == 0 {
		return
	}
	markSynced := func() {
		mf.OSSSynced = true
		if s.store != nil {
			mctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.store.MarkMediaOSSSynced(mctx, mf.FileID, true)
			cancel()
		}
		s.mediaCache.Put(mf)
	}
	if mf.SizeBytes <= ossMediaSyncThresholdBytes {
		upCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		allOK := true
		for _, k := range keys {
			abs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(k.relKey))
			if _, statErr := os.Stat(abs); statErr != nil {
				continue
			}
			if err := ossStore.PutFile(upCtx, k.relKey, abs, k.contentType); err != nil {
				log.Printf("[oss-media] sync upload failed file_id=%s key=%s: %v", mf.FileID, k.relKey, err)
				allOK = false
			}
		}
		if allOK {
			markSynced()
		}
		return
	}
	ossStore.enqueueAsync(ossSyncJob{
		fileID:   mf.FileID,
		mediaDir: s.cfg.MediaDir,
		keys:     keys,
		onSynced: markSynced,
	})
}

// ReadMediaRangeFromOSS fetches an exact byte range from OSS when a local SSD hot-cache file was evicted.
func (s *Server) ReadMediaRangeFromOSS(ctx context.Context, relKey string, offset int64, limit int) ([]byte, error) {
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		return nil, os.ErrNotExist
	}
	return ossStore.ReadRange(ctx, relKey, offset, limit)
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
		for _, k := range mediaKeysForOSS(&mf) {
			if refs, err := s.store.CountMediaStorageKeyRefs(ctx, k.relKey, mf.FileID); err != nil || refs > 0 {
				continue
			}
			abs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(k.relKey))
			st, err := os.Stat(abs)
			if err != nil {
				continue
			}
			if os.Remove(abs) == nil {
				evictedFiles++
				freedBytes += st.Size()
			}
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
