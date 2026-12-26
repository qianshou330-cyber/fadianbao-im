package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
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
	"fadianbao/server/internal/store"
)

const (
	DirectUploadMinBytes           int64 = 2 << 20   // >= 2 MiB uses direct/chunked upload
	DirectUploadLargeFileThreshold int64 = 256 << 20 // > 256 MiB bumps chunk size to 8 MiB
	DirectUploadMaxParts           int   = 1000
	DirectUploadMaxPartBytes       int64 = 16 << 20 // hard cap per Mode 2 PUT /part body
	DirectUploadPresignBatchMax    int   = 64
	DirectUploadPresignTTL               = 15 * time.Minute
	DirectUploadSessionMaxAge            = 6 * time.Hour
	DirectUploadMaxSessionsPerUser       = 32
	DirectUploadDefaultConcurrency       = 4
	DirectUploadTokenTTL                 = 24 * time.Hour
	DirectUploadMaxPosterBytes           = 256 << 10 // 256 KB optional client poster JPEG/PNG
	DirectUploadCompleteCacheTTL         = 2 * time.Minute
	DirectUploadCompleteCacheMax         = 2048
	DirectUploadSyncVerifySHA256MaxBytes = int64(8 << 20)  // <= 8 MiB synchronously verified from OSS on /complete
	DirectUploadAsyncVerifySHA256MaxBytes = int64(64 << 20) // 8..64 MiB verified asynchronously before indexing sha256
)

// Package-level vars (default 4 MiB / 8 MiB) so unit tests can exercise multi-part flows with small payloads.
var (
	directUploadDefaultPartSize int64 = 4 << 20
	directUploadLargePartSize   int64 = 8 << 20
	directUploadHashSem               = make(chan struct{}, 2)
)

type completedDirectUploadEntry struct {
	UID       string
	Payload   map[string]any
	ExpiresAt time.Time
}

type directUploadedPart struct {
	PartNumber int
	ETag       string
	Size       int64
}

type directUploadSession struct {
	mu             sync.Mutex   // protects metadata, ReceivedParts, Completing, Completed, Aborted
	ioMu           sync.RWMutex // RLock for concurrent Mode 2 WriteAt; Lock for Close/Rename/Remove
	UploadID       string
	UID            string
	Mode           string // "oss_presigned" | "cdn_chunked"
	FileID         string
	BlobBaseRel    string
	StorageKey     string
	FileName       string
	MimeType       string
	Kind           string
	SizeBytes      int64
	SHA256         string
	MTProtoFileID  int64
	ClientPlatform string
	Width          int
	Height         int
	DurationMS     int
	OSSUploadID    string
	PartSize       int64
	TotalParts     int
	TmpPath        string
	TmpFile        *os.File
	ReceivedParts  map[int]directUploadedPart
	CreatedAt      time.Time
	Completing     bool
	Completed      bool
	Aborted        bool
}

// SanitizeMediaExt returns a safe lowercase extension for filename, fixing concrete MIME vs filename
// mismatches (e.g., video/mp4 mistakenly named *.jpg -> .mp4 so FastStart & streaming work reliably).
func SanitizeMediaExt(filename, mimeType string) string {
	ext := sanitizeMediaExt(filename)
	ml := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	if ml == "" || ml == "application/octet-stream" {
		return ext
	}
	isImageExt := func(e string) bool {
		switch e {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".heic", ".heif", ".avif":
			return true
		}
		return false
	}
	isVideoExt := func(e string) bool {
		switch e {
		case ".mp4", ".m4v", ".mov", ".webm", ".mkv", ".avi", ".3gp", ".ts":
			return true
		}
		return false
	}
	isAudioExt := func(e string) bool {
		switch e {
		case ".ogg", ".opus", ".mp3", ".m4a", ".wav", ".aac", ".flac":
			return true
		}
		return false
	}
	switch ml {
	case "video/mp4", "video/m4v":
		if ext != ".mp4" && ext != ".m4v" {
			return ".mp4"
		}
	case "video/quicktime":
		if ext != ".mov" {
			return ".mov"
		}
	case "video/webm":
		if ext != ".webm" {
			return ".webm"
		}
	case "video/x-matroska":
		if ext != ".mkv" {
			return ".mkv"
		}
	case "audio/ogg", "audio/opus", "application/ogg":
		if ext != ".ogg" && ext != ".opus" {
			return ".ogg"
		}
	case "audio/mpeg":
		if ext != ".mp3" {
			return ".mp3"
		}
	case "audio/mp4", "audio/x-m4a":
		if ext != ".m4a" && ext != ".mp4" {
			return ".m4a"
		}
	default:
		if strings.HasPrefix(ml, "video/") {
			if ext == "" || isImageExt(ext) || isAudioExt(ext) {
				return ".mp4"
			}
		} else if strings.HasPrefix(ml, "image/") {
			if ext == "" || isVideoExt(ext) || isAudioExt(ext) {
				switch ml {
				case "image/png":
					return ".png"
				case "image/webp":
					return ".webp"
				case "image/gif":
					return ".gif"
				case "image/heic":
					return ".heic"
				case "image/avif":
					return ".avif"
				default:
					return ".jpg"
				}
			}
		}
	}
	return ext
}

// NormalizeMediaFileNameForMIME fixes misleading extensions on video filenames (e.g. clip.jpg with video/mp4 -> clip.mp4)
// so downstream ffprobe/ffmpeg/browser players treat the file consistently.
func NormalizeMediaFileNameForMIME(filename, mimeType string) string {
	clean := SanitizeFilename(filename)
	if clean == "" {
		clean = "file"
	}
	desiredExt := SanitizeMediaExt(clean, mimeType)
	curExt := sanitizeMediaExt(clean)
	ml := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	if desiredExt != "" && desiredExt != curExt && (strings.HasPrefix(ml, "video/") || ml == "audio/ogg" || ml == "audio/opus") {
		if curExt != "" && strings.HasSuffix(strings.ToLower(clean), curExt) {
			return clean[:len(clean)-len(curExt)] + desiredExt
		}
		return clean + desiredExt
	}
	return clean
}

// mp4HasFastStartMoov inspects the leading bytes (typically first 64 KB) of an MP4/MOV stream
// and reports true when a top-level "moov" box appears before any "mdat" box.
func mp4HasFastStartMoov(head []byte) bool {
	if len(head) < 16 {
		return false
	}
	seenFtyp := false
	pos := int64(0)
	n := int64(len(head))
	for boxes := 0; boxes < 64 && pos+8 <= n; boxes++ {
		size32 := binary.BigEndian.Uint32(head[pos : pos+4])
		typ := string(head[pos+4 : pos+8])
		var boxSize int64
		var hdrLen int64 = 8
		switch size32 {
		case 0:
			// Extends to end of file
			boxSize = -1
		case 1:
			if pos+16 > n {
				// Box header itself truncated; still check its type
				return seenFtyp && typ == "moov"
			}
			boxSize = int64(binary.BigEndian.Uint64(head[pos+8 : pos+16]))
			hdrLen = 16
		default:
			boxSize = int64(size32)
		}
		switch typ {
		case "ftyp":
			seenFtyp = true
		case "moov":
			return seenFtyp
		case "mdat":
			return false
		}
		if boxSize < hdrLen {
			// size32 == 0 or malformed box cannot be skipped past
			return false
		}
		if pos+boxSize <= pos {
			return false
		}
		pos += boxSize
	}
	return false
}

func hasImageHeaderMagic(head []byte) bool {
	if len(head) >= 8 && bytes.Equal(head[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return true
	}
	if len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff {
		return true
	}
	if len(head) >= 6 && (bytes.Equal(head[:6], []byte("GIF87a")) || bytes.Equal(head[:6], []byte("GIF89a"))) {
		return true
	}
	if isWebPMagic(head) {
		return true
	}
	return false
}

// ============================================================================
// Rotating HMAC-SHA256 Direct Upload Token (24h, bound to uid + session_id)
// ============================================================================

func (s *Server) directUploadTokenHMAC(payloadB64 string) []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.JWTSecret+"|fdb-direct-upload-v1"))
	_, _ = mac.Write([]byte(payloadB64))
	return mac.Sum(nil)
}

// IssueDirectUploadToken creates a 24h rotating HMAC-SHA256 upload token bound to uid and sessionID
// (emitted via MTProto help.getAppConfig so native clients can call /api/v1/media/upload/* with X-Fdb-Upload-Token).
func (s *Server) IssueDirectUploadToken(uid, sessionID string) string {
	if s == nil || strings.TrimSpace(uid) == "" {
		return ""
	}
	uid = strings.TrimSpace(uid)
	sessionID = strings.TrimSpace(sessionID)
	exp := time.Now().UTC().Add(DirectUploadTokenTTL).Unix()
	raw := uid + "|" + sessionID + "|" + strconv.FormatInt(exp, 10)
	payloadB64 := base64.RawURLEncoding.EncodeToString([]byte(raw))
	sigHex := hex.EncodeToString(s.directUploadTokenHMAC(payloadB64))
	return payloadB64 + "." + sigHex
}

// VerifyDirectUploadToken validates an X-Fdb-Upload-Token's HMAC signature, expiry, session revocation,
// and active/unfrozen user status.
func (s *Server) VerifyDirectUploadToken(ctx context.Context, token string) (*models.User, string, error) {
	if s == nil || s.store == nil {
		return nil, "", errors.New("server store unavailable")
	}
	tok := strings.TrimSpace(token)
	dot := strings.IndexByte(tok, '.')
	if dot <= 0 || dot >= len(tok)-1 {
		return nil, "", errors.New("malformed upload token")
	}
	payloadB64 := tok[:dot]
	sigHex := tok[dot+1:]
	gotSig, err := hex.DecodeString(sigHex)
	if err != nil || len(gotSig) != sha256.Size {
		return nil, "", errors.New("invalid upload token signature encoding")
	}
	expectedSig := s.directUploadTokenHMAC(payloadB64)
	if !hmac.Equal(gotSig, expectedSig) {
		return nil, "", errors.New("invalid upload token signature")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, "", errors.New("invalid upload token payload")
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 3 {
		return nil, "", errors.New("invalid upload token fields")
	}
	uid := strings.TrimSpace(parts[0])
	sessionID := strings.TrimSpace(parts[1])
	exp, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
	if uid == "" || err != nil {
		return nil, "", errors.New("invalid upload token claims")
	}
	if time.Now().UTC().Unix() > exp {
		return nil, "", errors.New("upload token expired")
	}
	if sessionID != "" {
		revoked, revErr := s.store.IsSessionRevoked(ctx, sessionID)
		if revErr != nil {
			return nil, "", fmt.Errorf("session check error: %w", revErr)
		}
		if revoked {
			return nil, "", errors.New("session revoked")
		}
	}
	u, err := s.store.GetUserByUID(ctx, uid)
	if err != nil || u == nil {
		return nil, "", errors.New("user not found")
	}
	if u.IsFrozen() {
		return nil, "", errors.New("account frozen")
	}
	if u.Status != "active" {
		return nil, "", errors.New("account disabled")
	}
	return u, sessionID, nil
}

// authenticateUploadRequest authenticates either standard "Authorization: Bearer <jwt>" OR
// native "X-Fdb-Upload-Token: <token>", verifying active/unfrozen user & non-revoked session.
func (s *Server) authenticateUploadRequest(r *http.Request) (*Claims, int, string, string) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(hdr, "Bearer ") {
		raw := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
		claims, err := s.parseHS256Claims(raw)
		if err != nil {
			return nil, http.StatusUnauthorized, "invalid or expired token", ""
		}
		u, err := s.store.GetUserByUID(r.Context(), claims.UID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return nil, http.StatusServiceUnavailable, "服务暂时繁忙，请稍后重试", ""
			}
			return nil, http.StatusUnauthorized, "账号不存在或已被删除", ""
		}
		if u == nil {
			return nil, http.StatusUnauthorized, "账号不存在或已被删除", ""
		}
		if u.IsFrozen() {
			return nil, http.StatusForbidden, "账号已被冻结，请联系管理员", "ACCOUNT_FROZEN"
		}
		if u.Status != "active" {
			return nil, http.StatusForbidden, "账号已被管理员禁用", "ACCOUNT_BANNED"
		}
		if claims.SessionID != "" {
			revoked, revErr := s.store.IsSessionRevoked(r.Context(), claims.SessionID)
			if revErr != nil {
				return nil, http.StatusServiceUnavailable, "服务暂时繁忙，请稍后重试", ""
			}
			if revoked {
				return nil, http.StatusUnauthorized, "当前设备登录已被踢出，请重新登录", ""
			}
			s.touchSessionThrottled(r.Context(), claims.SessionID)
		}
		claims.Role = u.Role
		return claims, 0, "", ""
	}

	if upTok := strings.TrimSpace(r.Header.Get("X-Fdb-Upload-Token")); upTok != "" {
		u, sid, err := s.VerifyDirectUploadToken(r.Context(), upTok)
		if err != nil {
			if strings.Contains(err.Error(), "account frozen") {
				return nil, http.StatusForbidden, "账号已被冻结，请联系管理员", "ACCOUNT_FROZEN"
			}
			if strings.Contains(err.Error(), "account disabled") {
				return nil, http.StatusForbidden, "账号已被管理员禁用", "ACCOUNT_BANNED"
			}
			return nil, http.StatusUnauthorized, "invalid or expired upload token", ""
		}
		if sid != "" {
			s.touchSessionThrottled(r.Context(), sid)
		}
		return &Claims{
			UID:       u.UID,
			Username:  u.Username,
			Role:      u.Role,
			SessionID: sid,
		}, 0, "", ""
	}

	return nil, http.StatusUnauthorized, "missing bearer or upload token", ""
}

func (s *Server) uploadAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, statusCode, msg, code := s.authenticateUploadRequest(r)
		if statusCode != 0 || claims == nil {
			if code == "ACCOUNT_FROZEN" {
				writeFrozenAccountError(w)
				return
			}
			if code != "" {
				writeJSON(w, statusCode, map[string]any{
					"error": msg,
					"code":  code,
				})
				return
			}
			writeErr(w, statusCode, msg)
			return
		}
		ctx := context.WithValue(r.Context(), ctxClaimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ============================================================================
// Direct Upload Settings & Cross-Package Bridges (api -> mtproto)
// ============================================================================

func (s *Server) isDirectOSSUploadEnabled(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if s.store == nil {
		return true
	}
	sys, err := s.store.GetSettings(ctx)
	if err != nil {
		return true
	}
	return models.EffectiveDirectOSSUploadEnabled(sys)
}

func (s *Server) getOSSUploadEndpointOverride(ctx context.Context) string {
	if s == nil || s.store == nil {
		return ""
	}
	sys, err := s.store.GetSettings(ctx)
	if err != nil {
		return ""
	}
	ep := strings.TrimSpace(sys.OSSUploadEndpoint)
	if ep == "" {
		return ""
	}
	validated, err := ValidateOSSUploadEndpoint(ep)
	if err != nil {
		return ""
	}
	return validated
}

func isOSSUploadEndpointAccelerated(ep string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(ep)), "accelerate")
}

// SetDirectUploadReadyHook registers the MTProto gateway callback invoked when a direct upload
// with a non-zero mtproto_file_id completes (zero-copy bridge to messages.sendMedia).
func (s *Server) SetDirectUploadReadyHook(fn func(uid string, mtprotoFileID int64, mf *models.MediaFile)) {
	s.directUploadHookMu.Lock()
	s.onDirectUploadReady = fn
	s.directUploadHookMu.Unlock()
}

func (s *Server) notifyDirectUploadReady(uid string, mtprotoFileID int64, mf *models.MediaFile) {
	if s == nil || uid == "" || mtprotoFileID == 0 || mf == nil {
		return
	}
	s.directUploadHookMu.RLock()
	fn := s.onDirectUploadReady
	s.directUploadHookMu.RUnlock()
	if fn != nil {
		cp := *mf
		fn(uid, mtprotoFileID, &cp)
	}
}

// SetAuthCacheInvalidator wires API account/session mutation endpoints to immediately
// invalidate the MTProto Gateway's short-TTL authCache.
func (s *Server) SetAuthCacheInvalidator(onUser func(uid string), onSession func(sessionID string)) {
	s.authInvalidatorMu.Lock()
	s.onInvalidateUserAuth = onUser
	s.onInvalidateSessAuth = onSession
	s.authInvalidatorMu.Unlock()
}

func (s *Server) notifyAuthCacheInvalidateUser(uid string) {
	if s == nil || strings.TrimSpace(uid) == "" {
		return
	}
	s.authInvalidatorMu.RLock()
	fn := s.onInvalidateUserAuth
	s.authInvalidatorMu.RUnlock()
	if fn != nil {
		fn(uid)
	}
}

func (s *Server) notifyAuthCacheInvalidateSession(sessionID string) {
	if s == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	s.authInvalidatorMu.RLock()
	fn := s.onInvalidateSessAuth
	s.authInvalidatorMu.RUnlock()
	if fn != nil {
		fn(sessionID)
	}
}

func (s *Server) requireMediaKindFeature(w http.ResponseWriter, r *http.Request, kindLower string) bool {
	switch kindLower {
	case "image", "photo":
		return s.requireFeature(w, r, "allow_send_image")
	case "voice", "audio":
		return s.requireFeature(w, r, "allow_send_voice")
	case "video":
		return s.requireFeature(w, r, "allow_send_video")
	case "video_note", "round_video", "roundvideo":
		return s.requireFeature(w, r, "allow_video_notes")
	case "sticker", "gif":
		return s.requireFeature(w, r, "allow_stickers_and_gif")
	case "avatar":
		return s.requireFeature(w, r, "allow_change_avatar")
	case "wallpaper":
		return s.requireFeature(w, r, "allow_chat_themes")
	default:
		return s.requireFeature(w, r, "allow_send_file")
	}
}

func (s *Server) maxUploadBytes() int64 {
	mb := s.cfg.MaxUploadMB
	if mb <= 0 {
		mb = 500
	}
	if mb > 2048 {
		mb = 2048
	}
	return mb << 20
}

// ============================================================================
// Direct Upload Session Store & Reaper
// ============================================================================

func (s *Server) startDirectUploadReaper() {
	s.directUploadReaperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-s.directUploadStopCh:
					return
				case now := <-ticker.C:
					s.SweepStaleDirectUploads(now)
				}
			}
		}()
	})
}

func (s *Server) cleanupDirectUploadSession(sess *directUploadSession) {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	sess.Aborted = true
	mode := sess.Mode
	storageKey := sess.StorageKey
	ossUploadID := sess.OSSUploadID
	sess.mu.Unlock()

	if mode == "oss_presigned" && ossUploadID != "" {
		if ossStore := s.MediaObjectStore(); ossStore != nil {
			ossStore.AbortMultipartUpload(storageKey, ossUploadID)
		}
	}
	sess.ioMu.Lock()
	if sess.TmpFile != nil {
		_ = sess.TmpFile.Close()
		sess.TmpFile = nil
	}
	if sess.TmpPath != "" {
		_ = os.Remove(sess.TmpPath)
		sess.TmpPath = ""
	}
	sess.ioMu.Unlock()
}

// SweepStaleDirectUploads aborts and cleans up any direct upload session older than 6 hours,
// and prunes expired 2-minute idempotent /complete result cache entries.
func (s *Server) SweepStaleDirectUploads(now time.Time) int {
	if s == nil {
		return 0
	}
	var stale []*directUploadSession
	s.directUploadMu.Lock()
	for id, sess := range s.directUploads {
		if sess == nil {
			delete(s.directUploads, id)
			continue
		}
		sess.mu.Lock()
		expired := !sess.Completing && !sess.Completed && now.Sub(sess.CreatedAt) > DirectUploadSessionMaxAge
		if expired {
			sess.Aborted = true
		}
		sess.mu.Unlock()
		if expired {
			stale = append(stale, sess)
			delete(s.directUploads, id)
		}
	}
	for id, done := range s.directUploadDone {
		if now.After(done.ExpiresAt) {
			delete(s.directUploadDone, id)
		}
	}
	s.directUploadMu.Unlock()
	for _, sess := range stale {
		s.cleanupDirectUploadSession(sess)
	}
	return len(stale)
}

func (s *Server) getDirectUploadSession(uploadID string) *directUploadSession {
	s.directUploadMu.Lock()
	sess := s.directUploads[uploadID]
	s.directUploadMu.Unlock()
	return sess
}

func (s *Server) deleteDirectUploadSession(uploadID string) *directUploadSession {
	s.directUploadMu.Lock()
	sess := s.directUploads[uploadID]
	delete(s.directUploads, uploadID)
	s.directUploadMu.Unlock()
	return sess
}

func (s *Server) cacheCompletedDirectUploadAndDelete(uploadID, uid string, resp map[string]any) {
	if s == nil || uploadID == "" {
		return
	}
	now := time.Now().UTC()
	cp := make(map[string]any, len(resp)+1)
	for k, v := range resp {
		cp[k] = v
	}
	s.directUploadMu.Lock()
	if s.directUploadDone == nil {
		s.directUploadDone = make(map[string]completedDirectUploadEntry)
	}
	if len(s.directUploadDone) >= DirectUploadCompleteCacheMax {
		for k, v := range s.directUploadDone {
			if now.After(v.ExpiresAt) {
				delete(s.directUploadDone, k)
			}
		}
		if len(s.directUploadDone) >= DirectUploadCompleteCacheMax {
			for k := range s.directUploadDone {
				delete(s.directUploadDone, k)
				if len(s.directUploadDone) < DirectUploadCompleteCacheMax-128 {
					break
				}
			}
		}
	}
	s.directUploadDone[uploadID] = completedDirectUploadEntry{
		UID:       uid,
		Payload:   cp,
		ExpiresAt: now.Add(DirectUploadCompleteCacheTTL),
	}
	delete(s.directUploads, uploadID)
	s.directUploadMu.Unlock()
}

func (s *Server) lookupCompletedDirectUpload(uploadID string) (completedDirectUploadEntry, bool) {
	if s == nil || uploadID == "" {
		return completedDirectUploadEntry{}, false
	}
	now := time.Now().UTC()
	s.directUploadMu.Lock()
	defer s.directUploadMu.Unlock()
	entry, ok := s.directUploadDone[uploadID]
	if !ok {
		return completedDirectUploadEntry{}, false
	}
	if now.After(entry.ExpiresAt) {
		delete(s.directUploadDone, uploadID)
		return completedDirectUploadEntry{}, false
	}
	return entry, true
}

// validateOSSImageHeader validates image dimensions for a Mode 1 OSS direct upload without downloading
// the entire file. For JPEGs with large EXIF/ICC/APPn segments exceeding 64 KiB, it jumps segments via
// bounded OSS Range GETs to locate the SOF frame header; if valid dimensions still cannot be resolved,
// it refuses to silently pass (returns ErrImageInvalidHeader).
func validateOSSImageHeader(ctx context.Context, ossStore *MediaObjectStore, storageKey string, sizeBytes int64, headBytes []byte, mimeLower string) (int, int, error) {
	if len(headBytes) == 0 {
		return 0, 0, ErrImageInvalidHeader
	}
	// 1. WebP (dimensions always inside first 30 bytes)
	if isWebPMagic(headBytes) {
		w, h, ok := parseWebPHeaderDims(headBytes)
		if !ok {
			return 0, 0, ErrImageInvalidHeader
		}
		if err := validateImageConfigDims(w, h); err != nil {
			return w, h, err
		}
		return w, h, nil
	}
	// 2. JPEG: walk segments across headBytes and jump past large EXIF/ICC blocks via OSS Range GETs
	if isJPEGMagic(headBytes) {
		if w, h, ok := parseJPEGDimsBytes(headBytes); ok {
			if err := validateImageConfigDims(w, h); err != nil {
				return w, h, err
			}
			return w, h, nil
		}
		// Walk marker segments starting at offset 2, fetching 256 KiB windows from OSS on demand.
		const (
			windowSize    int64 = 256 << 10
			maxOSSJumps         = 16
			maxScanOffset int64 = 16 << 20
		)
		buf := headBytes
		bufStart := int64(0)
		pos := int64(2)
		jumps := 0

		ensureAt := func(needPos, needLen int64) error {
			if needPos < 0 || needPos+needLen > sizeBytes {
				return io.ErrUnexpectedEOF
			}
			if needPos >= bufStart && needPos+needLen <= bufStart+int64(len(buf)) {
				return nil
			}
			if needPos >= maxScanOffset || jumps >= maxOSSJumps || ossStore == nil {
				return ErrImageInvalidHeader
			}
			jumps++
			end := needPos + windowSize - 1
			if end >= sizeBytes {
				end = sizeBytes - 1
			}
			if end < needPos+needLen-1 {
				end = needPos + needLen - 1
			}
			chunk, err := ossStore.ReadObjectRange(ctx, storageKey, needPos, end)
			if err != nil || int64(len(chunk)) < needLen {
				return ErrImageInvalidHeader
			}
			buf = chunk
			bufStart = needPos
			return nil
		}
		readByteAt := func(p int64) (byte, error) {
			if err := ensureAt(p, 1); err != nil {
				return 0, err
			}
			return buf[p-bufStart], nil
		}

		for steps := 0; steps < 512 && pos < sizeBytes; steps++ {
			b, err := readByteAt(pos)
			if err != nil || b != 0xff {
				return 0, 0, ErrImageInvalidHeader
			}
			pos++
			fill := 0
			for pos < sizeBytes {
				b, err = readByteAt(pos)
				if err != nil {
					return 0, 0, ErrImageInvalidHeader
				}
				if b != 0xff {
					break
				}
				fill++
				if fill > maxJPEGFillBytes {
					return 0, 0, ErrImageInvalidHeader
				}
				pos++
			}
			if pos >= sizeBytes {
				return 0, 0, ErrImageInvalidHeader
			}
			marker := b
			pos++
			if marker == 0xd9 || marker == 0xda {
				return 0, 0, ErrImageInvalidHeader
			}
			if isJPEGStandaloneMarker(marker) {
				continue
			}
			if err := ensureAt(pos, 2); err != nil {
				return 0, 0, ErrImageInvalidHeader
			}
			segLen := int64(binary.BigEndian.Uint16(buf[pos-bufStart : pos-bufStart+2]))
			if segLen < 2 || pos+segLen > sizeBytes {
				return 0, 0, ErrImageInvalidHeader
			}
			if isJPEGSOFMarker(marker) {
				if segLen < 7 {
					return 0, 0, ErrImageInvalidHeader
				}
				if err := ensureAt(pos, 7); err != nil {
					return 0, 0, ErrImageInvalidHeader
				}
				off := pos - bufStart
				h := int(binary.BigEndian.Uint16(buf[off+3 : off+5]))
				w := int(binary.BigEndian.Uint16(buf[off+5 : off+7]))
				if err := validateImageConfigDims(w, h); err != nil {
					return w, h, err
				}
				return w, h, nil
			}
			pos += segLen
		}
		return 0, 0, ErrImageInvalidHeader
	}
	// 3. PNG / GIF / other Go-decodable formats
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(headBytes)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		if err := validateImageConfigDims(cfg.Width, cfg.Height); err != nil {
			return cfg.Width, cfg.Height, err
		}
		return cfg.Width, cfg.Height, nil
	}
	// Allow ISO-BMFF HEIC/HEIF/AVIF only when valid ftyp box is present (Go stdlib lacks HEIC/AVIF decoder)
	if (mimeLower == "image/heic" || mimeLower == "image/heif" || mimeLower == "image/avif") &&
		len(headBytes) >= 12 && string(headBytes[4:8]) == "ftyp" {
		return 0, 0, nil
	}
	return 0, 0, ErrImageInvalidHeader
}

// computeOSSObjectSHA256 streams an OSS object directly into sha256.New() with O(1) RAM.
func computeOSSObjectSHA256(ctx context.Context, ossStore *MediaObjectStore, storageKey string, expectedSize int64) (string, int64, error) {
	if ossStore == nil {
		return "", 0, errors.New("oss store unavailable")
	}
	resp, err := ossStore.GetObject(ctx, storageKey, "")
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("oss get %s status %d", storageKey, resp.StatusCode)
	}
	hasher := sha256.New()
	buf := make([]byte, 64*1024)
	n, cpErr := io.CopyBuffer(hasher, io.LimitReader(resp.Body, expectedSize+1), buf)
	if cpErr != nil {
		return "", n, cpErr
	}
	if n != expectedSize {
		return "", n, fmt.Errorf("oss size mismatch: read=%d expected=%d", n, expectedSize)
	}
	return hex.EncodeToString(hasher.Sum(nil)), n, nil
}

func (s *Server) computeDirectUploadLayout(sizeBytes int64) (partSize int64, totalParts int) {
	partSize = directUploadDefaultPartSize
	if partSize <= 0 {
		partSize = 4 << 20
	}
	if sizeBytes > DirectUploadLargeFileThreshold && directUploadLargePartSize > partSize {
		partSize = directUploadLargePartSize
	}
	totalParts = int((sizeBytes + partSize - 1) / partSize)
	if totalParts < 1 {
		totalParts = 1
	}
	if totalParts > DirectUploadMaxParts {
		// Raise partSize (rounded up to 1 MiB) to keep totalParts <= 1000.
		minPart := (sizeBytes + int64(DirectUploadMaxParts) - 1) / int64(DirectUploadMaxParts)
		const align = int64(1 << 20)
		partSize = ((minPart + align - 1) / align) * align
		if partSize < minPart {
			partSize = minPart
		}
		totalParts = int((sizeBytes + partSize - 1) / partSize)
	}
	return partSize, totalParts
}

func normalizeValidSHA256Hex(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func decodeOptionalPosterBase64(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if idx := strings.Index(s, ","); idx >= 0 && strings.HasPrefix(strings.ToLower(s[:idx]), "data:image/") {
		s = s[idx+1:]
	}
	if len(s) > DirectUploadMaxPosterBytes*2 {
		return nil, errors.New("poster_base64 exceeds 256 KB limit")
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("invalid poster_base64 encoding")
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	if len(data) > DirectUploadMaxPosterBytes {
		return nil, errors.New("poster_base64 exceeds 256 KB limit")
	}
	if err := ValidateImageDimensions(data); err != nil {
		return nil, err
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, errors.New("poster_base64 must be valid JPEG or PNG")
	}
	return data, nil
}

// ============================================================================
// HTTP Handlers: /api/v1/media/upload/{init,presign,part,complete,abort}
// ============================================================================

type directUploadInitReq struct {
	FileName       string `json:"file_name"`
	MimeType       string `json:"mime_type"`
	SizeBytes      int64  `json:"size_bytes"`
	Kind           string `json:"kind"`
	SHA256         string `json:"sha256"`
	MTProtoFileID  int64  `json:"mtproto_file_id"`
	ClientPlatform string `json:"client_platform"`
	PreferMode     string `json:"prefer_mode"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	DurationMS     int    `json:"duration_ms"`
}

// handleDirectUploadInit serves POST /api/v1/media/upload/init.
func (s *Server) handleDirectUploadInit(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req directUploadInitReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	maxBytes := s.maxUploadBytes()
	if req.SizeBytes <= 0 {
		writeErr(w, http.StatusBadRequest, "size_bytes must be positive")
		return
	}
	if req.SizeBytes > maxBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "文件超出大小限制")
		return
	}

	kind := strings.TrimSpace(req.Kind)
	if kind == "" || strings.EqualFold(kind, "webpage_thumb") {
		kind = "file"
	}
	if isRoundVideoKindStringAPI(kind) {
		kind = "video_note"
	}
	kindLower := strings.ToLower(kind)
	if !s.requireMediaKindFeature(w, r, kindLower) {
		return
	}

	mimeType := strings.TrimSpace(req.MimeType)
	rawName := SanitizeFilename(req.FileName)
	if mimeType == "" || mimeType == "application/octet-stream" {
		if e := sanitizeMediaExt(rawName); e != "" {
			if det := mime.TypeByExtension(e); det != "" {
				mimeType = det
			}
		}
	}
	if mimeType == "" {
		switch kindLower {
		case "video", "video_note":
			mimeType = "video/mp4"
		case "voice":
			mimeType = "audio/ogg"
		case "image", "photo", "avatar":
			mimeType = "image/jpeg"
		default:
			mimeType = "application/octet-stream"
		}
	}
	if kindLower == "avatar" && strings.HasPrefix(strings.ToLower(mimeType), "video/") {
		if !s.requireFeature(w, r, "allow_video_avatar") {
			return
		}
	}
	fileName := NormalizeMediaFileNameForMIME(rawName, mimeType)
	ext := SanitizeMediaExt(fileName, mimeType)
	shaHex := normalizeValidSHA256Hex(req.SHA256)

	// 1. Same-User SHA-256 Instant Dedup (STRICTLY scoped to uploader_uid == claims.UID AND oss_synced == true;
	// ZERO cross-user existence oracle!).
	if shaHex != "" && kindLower != "voice" {
		if existing, err := s.store.FindSyncedMediaByUploaderSHA256(r.Context(), claims.UID, shaHex, req.SizeBytes); err == nil && existing != nil {
			if burned, bErr := s.store.IsTTLMediaBurned(r.Context(), existing.FileID); bErr == nil && !burned &&
				!s.isActiveTTLMediaFile(r.Context(), existing.FileID) &&
				existing.UploaderUID == claims.UID && existing.OSSSynced && existing.SizeBytes == req.SizeBytes && strings.EqualFold(existing.Kind, kind) {
				cloned := &models.MediaFile{
					FileID:           "f_" + randomHex(8),
					UploaderUID:      claims.UID,
					Kind:             existing.Kind,
					FileName:         fileName,
					MimeType:         existing.MimeType,
					SizeBytes:        existing.SizeBytes,
					SHA256:           existing.SHA256,
					StorageKey:       existing.StorageKey,
					TranscodedKey:    existing.TranscodedKey,
					ThumbKey:         existing.ThumbKey,
					PreviewKey:       existing.PreviewKey,
					PosterKey:        existing.PosterKey,
					ThumbSizeBytes:   existing.ThumbSizeBytes,
					PreviewSizeBytes: existing.PreviewSizeBytes,
					PosterSizeBytes:  existing.PosterSizeBytes,
					ThumbDataURI:     existing.ThumbDataURI,
					Width:            existing.Width,
					Height:           existing.Height,
					FastStartReady:   existing.FastStartReady,
					DurationMS:       existing.DurationMS,
					OSSSynced:        true,
					LocalEvicted:     existing.LocalEvicted,
				}
				if cloned.Width <= 0 && req.Width > 0 {
					cloned.Width = req.Width
				}
				if cloned.Height <= 0 && req.Height > 0 {
					cloned.Height = req.Height
				}
				if cloned.DurationMS <= 0 && req.DurationMS > 0 {
					cloned.DurationMS = req.DurationMS
				}
				if err := s.store.SaveMediaFile(r.Context(), cloned); err == nil {
					if cloned.LocalEvicted {
						_ = s.store.MarkMediaLocalEvicted(r.Context(), cloned.FileID, true)
					}
					s.ensureMTProtoFileIDMapped(r.Context(), cloned.FileID)
					s.populateMediaURLs(cloned)
					s.mediaCache.Put(cloned)
					if req.MTProtoFileID != 0 {
						s.notifyDirectUploadReady(claims.UID, req.MTProtoFileID, cloned)
					}
					writeJSON(w, http.StatusOK, map[string]any{
						"instant_hit":     true,
						"file_id":         cloned.FileID,
						"url":             cloned.URL,
						"media":           cloned,
						"file":            cloned,
						"mtproto_file_id": req.MTProtoFileID,
					})
					return
				}
			}
		}
	}

	// Enforce per-user active direct upload session cap atomically (active + pending slot reservation)
	// so concurrent /init bursts can never TOCTOU-bypass DirectUploadMaxSessionsPerUser (32).
	s.directUploadMu.Lock()
	activeForUser := s.directUploadPending[claims.UID]
	for _, existing := range s.directUploads {
		if existing != nil && existing.UID == claims.UID {
			activeForUser++
		}
	}
	if activeForUser >= DirectUploadMaxSessionsPerUser {
		s.directUploadMu.Unlock()
		writeErr(w, http.StatusTooManyRequests, "too many concurrent direct upload sessions")
		return
	}
	if s.directUploadPending == nil {
		s.directUploadPending = make(map[string]int)
	}
	s.directUploadPending[claims.UID]++
	s.directUploadMu.Unlock()

	pendingCommitted := false
	defer func() {
		if pendingCommitted {
			return
		}
		s.directUploadMu.Lock()
		if s.directUploadPending[claims.UID] <= 1 {
			delete(s.directUploadPending, claims.UID)
		} else {
			s.directUploadPending[claims.UID]--
		}
		s.directUploadMu.Unlock()
	}()

	commitSession := func(sess *directUploadSession) {
		s.directUploadMu.Lock()
		s.directUploads[sess.UploadID] = sess
		if !pendingCommitted {
			pendingCommitted = true
			if s.directUploadPending[claims.UID] <= 1 {
				delete(s.directUploadPending, claims.UID)
			} else {
				s.directUploadPending[claims.UID]--
			}
		}
		s.directUploadMu.Unlock()
	}

	partSize, totalParts := s.computeDirectUploadLayout(req.SizeBytes)
	uploadID := "up_" + randomHex(12)
	fileID := "f_" + randomHex(8)
	blobBaseRel := filepath.ToSlash(filepath.Join("blobs", fileID[2:4], fileID[4:6], fileID))
	storageKey := blobBaseRel + ext

	// 2. Mode 1 (oss_presigned): direct-to-OSS V4 presigned multipart upload.
	preferMode := strings.ToLower(strings.TrimSpace(req.PreferMode))
	ossStore := s.MediaObjectStore()
	if ossStore != nil && s.isDirectOSSUploadEnabled(r.Context()) && preferMode != "cdn_chunked" {
		if ossUploadID, err := ossStore.InitiateMultipartUpload(r.Context(), storageKey, mimeType); err == nil && ossUploadID != "" {
			epOverride := s.getOSSUploadEndpointOverride(r.Context())
			initialCount := totalParts
			if initialCount > DirectUploadPresignBatchMax {
				initialCount = DirectUploadPresignBatchMax
			}
			presignedURLs := make(map[string]string, initialCount)
			signOK := true
			for pn := 1; pn <= initialCount; pn++ {
				u, sErr := ossStore.PresignUploadPartURL(storageKey, ossUploadID, pn, DirectUploadPresignTTL, epOverride)
				if sErr != nil {
					signOK = false
					log.Printf("[direct-upload] presign failed upload_id=%s part=%d: %v", uploadID, pn, sErr)
					break
				}
				presignedURLs[strconv.Itoa(pn)] = u
			}
			if signOK {
				sess := &directUploadSession{
					UploadID:       uploadID,
					UID:            claims.UID,
					Mode:           "oss_presigned",
					FileID:         fileID,
					BlobBaseRel:    blobBaseRel,
					StorageKey:     storageKey,
					FileName:       fileName,
					MimeType:       mimeType,
					Kind:           kind,
					SizeBytes:      req.SizeBytes,
					SHA256:         shaHex,
					MTProtoFileID:  req.MTProtoFileID,
					ClientPlatform: strings.TrimSpace(req.ClientPlatform),
					Width:          req.Width,
					Height:         req.Height,
					DurationMS:     req.DurationMS,
					OSSUploadID:    ossUploadID,
					PartSize:       partSize,
					TotalParts:     totalParts,
					ReceivedParts:  make(map[int]directUploadedPart),
					CreatedAt:      time.Now().UTC(),
				}
				commitSession(sess)
				s.startDirectUploadReaper()

				writeJSON(w, http.StatusOK, map[string]any{
					"instant_hit":       false,
					"mode":              "oss_presigned",
					"upload_id":         uploadID,
					"file_id":           fileID,
					"mtproto_file_id":   req.MTProtoFileID,
					"part_size":         partSize,
					"total_parts":       totalParts,
					"part_content_type": "application/octet-stream",
					"presigned_urls":    presignedURLs,
					"presign_endpoint":  "/api/v1/media/upload/presign",
					"complete_endpoint": "/api/v1/media/upload/complete",
					"abort_endpoint":    "/api/v1/media/upload/abort",
					"fallback_mode":     "cdn_chunked",
				})
				return
			}
			ossStore.AbortMultipartUpload(storageKey, ossUploadID)
		} else if err != nil {
			log.Printf("[direct-upload] OSS InitiateMultipartUpload failed, falling back to cdn_chunked: %v", err)
		}
	}

	// 3. Mode 2 (cdn_chunked): ESA HTTP/3 / CDN chunked upload directly into preallocated local temp file.
	tmpDir := filepath.Join(s.cfg.MediaDir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := filepath.Join(tmpDir, "fdb-direct-"+uploadID+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := f.Truncate(req.SizeBytes); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	sess := &directUploadSession{
		UploadID:       uploadID,
		UID:            claims.UID,
		Mode:           "cdn_chunked",
		FileID:         fileID,
		BlobBaseRel:    blobBaseRel,
		StorageKey:     storageKey,
		FileName:       fileName,
		MimeType:       mimeType,
		Kind:           kind,
		SizeBytes:      req.SizeBytes,
		SHA256:         shaHex,
		MTProtoFileID:  req.MTProtoFileID,
		ClientPlatform: strings.TrimSpace(req.ClientPlatform),
		Width:          req.Width,
		Height:         req.Height,
		DurationMS:     req.DurationMS,
		PartSize:       partSize,
		TotalParts:     totalParts,
		TmpPath:        tmpPath,
		TmpFile:        f,
		ReceivedParts:  make(map[int]directUploadedPart, totalParts),
		CreatedAt:      time.Now().UTC(),
	}
	commitSession(sess)
	s.startDirectUploadReaper()

	writeJSON(w, http.StatusOK, map[string]any{
		"instant_hit":       false,
		"mode":              "cdn_chunked",
		"upload_id":         uploadID,
		"file_id":           fileID,
		"mtproto_file_id":   req.MTProtoFileID,
		"part_size":         partSize,
		"total_parts":       totalParts,
		"part_url_template": "/api/v1/media/upload/part?upload_id=" + uploadID + "&part={part}",
		"complete_endpoint": "/api/v1/media/upload/complete",
		"abort_endpoint":    "/api/v1/media/upload/abort",
	})
}

// handleDirectUploadPresign serves POST /api/v1/media/upload/presign.
func (s *Server) handleDirectUploadPresign(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		UploadID    string `json:"upload_id"`
		PartNumbers []int  `json:"part_numbers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	sess := s.getDirectUploadSession(strings.TrimSpace(req.UploadID))
	if sess == nil {
		writeErr(w, http.StatusNotFound, "upload session not found")
		return
	}
	sess.mu.Lock()
	ownerUID := sess.UID
	mode := sess.Mode
	totalParts := sess.TotalParts
	storageKey := sess.StorageKey
	ossUploadID := sess.OSSUploadID
	closed := sess.Completed || sess.Aborted
	sess.mu.Unlock()

	if ownerUID != claims.UID {
		writeErr(w, http.StatusForbidden, "upload session belongs to another user")
		return
	}
	if closed {
		writeErr(w, http.StatusConflict, "upload session already finished")
		return
	}
	if mode != "oss_presigned" || ossUploadID == "" {
		writeErr(w, http.StatusBadRequest, "upload session is not in oss_presigned mode")
		return
	}
	if len(req.PartNumbers) == 0 || len(req.PartNumbers) > DirectUploadPresignBatchMax {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("part_numbers must contain 1..%d items", DirectUploadPresignBatchMax))
		return
	}
	ossStore := s.MediaObjectStore()
	if ossStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "OSS store unavailable")
		return
	}
	epOverride := s.getOSSUploadEndpointOverride(r.Context())
	urls := make(map[string]string, len(req.PartNumbers))
	for _, pn := range req.PartNumbers {
		if pn < 1 || pn > totalParts {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("invalid part_number %d (expected 1..%d)", pn, totalParts))
			return
		}
		u, err := ossStore.PresignUploadPartURL(storageKey, ossUploadID, pn, DirectUploadPresignTTL, epOverride)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		urls[strconv.Itoa(pn)] = u
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"upload_id":      req.UploadID,
		"presigned_urls": urls,
	})
}

// handleDirectUploadPart serves PUT /api/v1/media/upload/part?upload_id=...&part=... (Mode 2 cdn_chunked).
func (s *Server) handleDirectUploadPart(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	uploadID := strings.TrimSpace(r.URL.Query().Get("upload_id"))
	partNum, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("part")))
	if uploadID == "" || err != nil {
		writeErr(w, http.StatusBadRequest, "missing or invalid upload_id / part")
		return
	}
	sess := s.getDirectUploadSession(uploadID)
	if sess == nil {
		writeErr(w, http.StatusNotFound, "upload session not found")
		return
	}
	sess.mu.Lock()
	ownerUID := sess.UID
	mode := sess.Mode
	partSize := sess.PartSize
	totalParts := sess.TotalParts
	sizeBytes := sess.SizeBytes
	closed := sess.Completed || sess.Aborted || sess.Completing
	sess.mu.Unlock()

	if ownerUID != claims.UID {
		writeErr(w, http.StatusForbidden, "upload session belongs to another user")
		return
	}
	if closed {
		writeErr(w, http.StatusConflict, "upload session already finished")
		return
	}
	if mode != "cdn_chunked" {
		writeErr(w, http.StatusBadRequest, "upload session is not in cdn_chunked mode")
		return
	}
	if partNum < 1 || partNum > totalParts {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("part must be between 1 and %d", totalParts))
		return
	}

	offset := int64(partNum-1) * partSize
	expectedLen := partSize
	if partNum == totalParts {
		expectedLen = sizeBytes - offset
	}
	if expectedLen <= 0 || expectedLen > DirectUploadMaxPartBytes {
		writeErr(w, http.StatusBadRequest, "invalid part byte range")
		return
	}

	data, readErr := io.ReadAll(io.LimitReader(r.Body, expectedLen+1))
	if readErr != nil {
		writeErr(w, http.StatusBadRequest, "failed to read part body")
		return
	}
	if int64(len(data)) != expectedLen {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("part %d length mismatch: got %d want %d", partNum, len(data), expectedLen))
		return
	}

	// Lock-free concurrent offset WriteAt OUTSIDE sess.mu (guarded only by shared ioMu.RLock against Close).
	sess.ioMu.RLock()
	f := sess.TmpFile
	if f == nil {
		sess.ioMu.RUnlock()
		writeErr(w, http.StatusConflict, "upload session closed")
		return
	}
	nWritten, writeErrAt := f.WriteAt(data, offset)
	sess.ioMu.RUnlock()
	if writeErrAt != nil || int64(nWritten) != expectedLen {
		writeErr(w, http.StatusInternalServerError, "failed to write upload part")
		return
	}

	md5Sum := md5.Sum(data)
	etag := fmt.Sprintf("\"%x\"", md5Sum)

	sess.mu.Lock()
	if sess.Completed || sess.Aborted {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session already finished")
		return
	}
	if sess.ReceivedParts == nil {
		sess.ReceivedParts = make(map[int]directUploadedPart, totalParts)
	}
	sess.ReceivedParts[partNum] = directUploadedPart{
		PartNumber: partNum,
		ETag:       etag,
		Size:       int64(len(data)),
	}
	sess.mu.Unlock()

	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, map[string]any{
		"part_number": partNum,
		"etag":        etag,
		"size":        len(data),
	})
}

type directUploadCompleteReq struct {
	UploadID     string             `json:"upload_id"`
	Parts        []OSSCompletedPart `json:"parts"`
	SHA256       string             `json:"sha256"`
	Width        int                `json:"width"`
	Height       int                `json:"height"`
	DurationMS   int                `json:"duration_ms"`
	PosterBase64 string             `json:"poster_base64"`
}

// handleDirectUploadComplete serves POST /api/v1/media/upload/complete.
func (s *Server) handleDirectUploadComplete(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req directUploadCompleteReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	uploadID := strings.TrimSpace(req.UploadID)
	sess := s.getDirectUploadSession(uploadID)
	if sess == nil {
		// P2: 2-minute idempotent /complete result cache so retries after transient response drop succeed cleanly.
		if done, ok := s.lookupCompletedDirectUpload(uploadID); ok {
			if done.UID != claims.UID {
				writeErr(w, http.StatusForbidden, "upload session belongs to another user")
				return
			}
			resp := make(map[string]any, len(done.Payload)+1)
			for k, v := range done.Payload {
				resp[k] = v
			}
			resp["idempotent"] = true
			writeJSON(w, http.StatusOK, resp)
			return
		}
		writeErr(w, http.StatusNotFound, "upload session not found")
		return
	}

	sess.mu.Lock()
	if sess.UID != claims.UID {
		sess.mu.Unlock()
		writeErr(w, http.StatusForbidden, "upload session belongs to another user")
		return
	}
	if sess.Aborted {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session was aborted")
		return
	}
	if sess.Completed {
		sess.mu.Unlock()
		if done, ok := s.lookupCompletedDirectUpload(uploadID); ok && done.UID == claims.UID {
			resp := make(map[string]any, len(done.Payload)+1)
			for k, v := range done.Payload {
				resp[k] = v
			}
			resp["idempotent"] = true
			writeJSON(w, http.StatusOK, resp)
			return
		}
		writeErr(w, http.StatusConflict, "upload session already completed")
		return
	}
	if sess.Completing {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session already completing")
		return
	}
	sess.Completing = true
	mode := sess.Mode
	totalParts := sess.TotalParts
	sizeBytes := sess.SizeBytes
	storageKey := sess.StorageKey
	blobBaseRel := sess.BlobBaseRel
	fileID := sess.FileID
	fileName := sess.FileName
	mimeType := sess.MimeType
	kind := sess.Kind
	clientSHA := sess.SHA256
	width := sess.Width
	height := sess.Height
	durationMS := sess.DurationMS
	mtprotoFileID := sess.MTProtoFileID
	ossUploadID := sess.OSSUploadID
	receivedCopy := make(map[int]directUploadedPart, len(sess.ReceivedParts))
	for k, v := range sess.ReceivedParts {
		receivedCopy[k] = v
	}
	sess.mu.Unlock()

	releaseCompleting := func() {
		sess.mu.Lock()
		if !sess.Completed && !sess.Aborted {
			sess.Completing = false
		}
		sess.mu.Unlock()
	}

	if s2 := normalizeValidSHA256Hex(req.SHA256); s2 != "" {
		clientSHA = s2
	}
	if req.Width > 0 {
		width = req.Width
	}
	if req.Height > 0 {
		height = req.Height
	}
	if req.DurationMS > 0 {
		durationMS = req.DurationMS
	}

	posterBytes, posterErr := decodeOptionalPosterBase64(req.PosterBase64)
	if posterErr != nil {
		releaseCompleting()
		writeErr(w, http.StatusBadRequest, posterErr.Error())
		return
	}

	kindLower := strings.ToLower(strings.TrimSpace(kind))
	mimeLower := strings.ToLower(strings.TrimSpace(mimeType))

	// =========================================================================
	// Mode 1: Direct-to-OSS Presigned Multipart Completion (0 bytes via HK SSD)
	// =========================================================================
	if mode == "oss_presigned" {
		if len(req.Parts) != totalParts {
			releaseCompleting()
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("expected %d parts, got %d", totalParts, len(req.Parts)))
			return
		}
		partMap := make(map[int]OSSCompletedPart, totalParts)
		for _, p := range req.Parts {
			etag := strings.TrimSpace(p.ETag)
			if p.PartNumber < 1 || p.PartNumber > totalParts || etag == "" {
				releaseCompleting()
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("invalid part entry part_number=%d", p.PartNumber))
				return
			}
			partMap[p.PartNumber] = OSSCompletedPart{PartNumber: p.PartNumber, ETag: etag}
		}
		if len(partMap) != totalParts {
			releaseCompleting()
			writeErr(w, http.StatusBadRequest, "missing or duplicate part numbers")
			return
		}
		sortedParts := make([]OSSCompletedPart, totalParts)
		for i := 1; i <= totalParts; i++ {
			sortedParts[i-1] = partMap[i]
		}

		ossStore := s.MediaObjectStore()
		if ossStore == nil {
			releaseCompleting()
			writeErr(w, http.StatusServiceUnavailable, "OSS store unavailable")
			return
		}
		if err := ossStore.CompleteMultipartUpload(r.Context(), storageKey, ossUploadID, sortedParts); err != nil {
			releaseCompleting()
			writeErr(w, http.StatusBadGateway, fmt.Sprintf("OSS complete multipart failed: %v", err))
			return
		}

		abortOSSObject := func(status int, errMsg string) {
			_ = ossStore.DeleteObject(context.Background(), storageKey)
			sess.mu.Lock()
			sess.Aborted = true
			sess.Completing = false
			sess.mu.Unlock()
			s.deleteDirectUploadSession(uploadID)
			writeErr(w, status, errMsg)
		}

		headSize, _, _, exists, headErr := ossStore.HeadObjectMeta(r.Context(), storageKey)
		if headErr != nil || !exists || headSize != sizeBytes {
			abortOSSObject(http.StatusBadRequest, fmt.Sprintf("uploaded object size mismatch: oss=%d expected=%d", headSize, sizeBytes))
			return
		}

		// Security check (Round 22 P0-SRV-3): inspect initial 64 KiB directly from OSS via Range GET,
		// and walk JPEG APPn/EXIF/ICC segments across OSS via bounded Range GETs when needed.
		rangeEnd := int64(65535)
		if sizeBytes-1 < rangeEnd {
			rangeEnd = sizeBytes - 1
		}
		headBytes, rangeErr := ossStore.ReadObjectRange(r.Context(), storageKey, 0, rangeEnd)
		if rangeErr != nil {
			abortOSSObject(http.StatusBadGateway, "failed to verify uploaded object header")
			return
		}

		hasImgMagic := hasImageHeaderMagic(headBytes)
		isLottieTGS := mimeLower == "application/x-tgsticker" || strings.HasSuffix(strings.ToLower(storageKey), ".tgs")
		isVideo := strings.HasPrefix(mimeLower, "video/") || kindLower == "video" || isRoundVideoKindStringAPI(kindLower)
		isDeclaredImage := !isVideo && !isLottieTGS && mimeLower != "image/svg+xml" &&
			(kindLower == "image" || kindLower == "photo" || kindLower == "sticker" || kindLower == "avatar" || kindLower == "gif" ||
				strings.HasPrefix(mimeLower, "image/"))
		// Always check pixel bombs if raster image magic is present (even when caller lied kind:"video"/"file") OR declared as image!
		if hasImgMagic || isDeclaredImage {
			wPx, hPx, dimErr := validateOSSImageHeader(r.Context(), ossStore, storageKey, sizeBytes, headBytes, mimeLower)
			if dimErr != nil {
				if errors.Is(dimErr, ErrImageTooLarge) {
					abortOSSObject(http.StatusBadRequest, "图片尺寸过大，拒绝解码处理")
					return
				}
				abortOSSObject(http.StatusBadRequest, "无法解析合法图片尺寸，拒绝上传")
				return
			}
			if (width <= 0 || height <= 0) && wPx > 0 && hPx > 0 {
				width, height = wPx, hPx
			}
		}

		// P1-SRV-7: Never write unverified client-supplied sha256 straight into media_files.sha256 / ETag!
		verifiedSHA := ""
		scheduleAsyncVerifySHA := false
		if clientSHA != "" {
			if sizeBytes <= DirectUploadSyncVerifySHA256MaxBytes {
				computed, _, hErr := computeOSSObjectSHA256(r.Context(), ossStore, storageKey, sizeBytes)
				if hErr != nil {
					abortOSSObject(http.StatusBadGateway, "failed to verify uploaded object checksum")
					return
				}
				if !strings.EqualFold(computed, clientSHA) {
					abortOSSObject(http.StatusBadRequest, "uploaded file sha256 mismatch")
					return
				}
				verifiedSHA = computed
			} else if sizeBytes <= DirectUploadAsyncVerifySHA256MaxBytes {
				scheduleAsyncVerifySHA = true
			}
		}

		fastStartReady := false
		if isVideo || strings.HasSuffix(strings.ToLower(storageKey), ".mp4") || strings.HasSuffix(strings.ToLower(storageKey), ".m4v") {
			fastStartReady = mp4HasFastStartMoov(headBytes)
		}

		var posterKey, thumbDataURI string
		var posterSize int64
		ossSynced := true
		localEvicted := true
		if len(posterBytes) > 0 {
			pRel := blobBaseRel + "_poster.jpg"
			pAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(pRel))
			if err := atomicWriteFile(pAbs, posterBytes); err == nil {
				posterKey = filepath.ToSlash(pRel)
				posterSize = int64(len(posterBytes))
				if uri, pw, ph := generateMicroThumbFromBytes(posterBytes); uri != "" {
					thumbDataURI = uri
					if width <= 0 && pw > 0 {
						width = pw
					}
					if height <= 0 && ph > 0 {
						height = ph
					}
				}
				// SRV-15: Upload poster synchronously to OSS before setting OSSSynced/LocalEvicted=true,
				// and unlink local pAbs only once OSS confirms the upload.
				pctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
				putErr := ossStore.PutBytes(pctx, posterKey, "image/jpeg", posterBytes)
				cancel()
				if putErr == nil {
					ossStore.markKeySynced(posterKey, posterSize)
					_ = os.Remove(pAbs)
				} else {
					ossSynced = false
					localEvicted = false
				}
			}
		}

		ossStore.markKeySynced(storageKey, sizeBytes)

		mf := &models.MediaFile{
			FileID:          fileID,
			UploaderUID:     claims.UID,
			Kind:            kind,
			FileName:        fileName,
			MimeType:        mimeType,
			SizeBytes:       sizeBytes,
			SHA256:          verifiedSHA,
			StorageKey:      storageKey,
			PosterKey:       posterKey,
			PosterSizeBytes: posterSize,
			ThumbDataURI:    thumbDataURI,
			Width:           width,
			Height:          height,
			DurationMS:      durationMS,
			FastStartReady:  fastStartReady,
			OSSSynced:       ossSynced,
			LocalEvicted:    localEvicted,
			CreatedAt:       time.Now().UTC(),
		}
		if err := s.store.SaveMediaFile(r.Context(), mf); err != nil {
			abortOSSObject(http.StatusInternalServerError, err.Error())
			return
		}
		if localEvicted {
			_ = s.store.MarkMediaLocalEvicted(r.Context(), mf.FileID, true)
		}
		s.ensureMTProtoFileIDMapped(r.Context(), mf.FileID)
		s.populateMediaURLs(mf)
		s.mediaCache.Put(mf)

		if scheduleAsyncVerifySHA {
			go func(mfSnap models.MediaFile, wantSHA string, storeRef *MediaObjectStore) {
				select {
				case directUploadHashSem <- struct{}{}:
					defer func() { <-directUploadHashSem }()
				default:
					return
				}
				vctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				computed, _, err := computeOSSObjectSHA256(vctx, storeRef, mfSnap.StorageKey, mfSnap.SizeBytes)
				if err != nil {
					return
				}
				if !strings.EqualFold(computed, wantSHA) {
					log.Printf("[direct-upload] async sha256 mismatch ignored file_id=%s", mfSnap.FileID)
					return
				}
				mfSnap.SHA256 = computed
				if err := s.store.UpdateMediaFileMetadata(vctx, &mfSnap); err == nil {
					s.populateMediaURLs(&mfSnap)
					s.mediaCache.Put(&mfSnap)
				}
			}(*mf, clientSHA, ossStore)
		}

		respPayload := map[string]any{
			"ok":              true,
			"file_id":         mf.FileID,
			"url":             mf.URL,
			"media":           mf,
			"file":            mf,
			"mtproto_file_id": mtprotoFileID,
		}
		sess.mu.Lock()
		sess.Completed = true
		sess.Completing = false
		sess.mu.Unlock()
		s.cacheCompletedDirectUploadAndDelete(uploadID, claims.UID, respPayload)

		if mtprotoFileID != 0 {
			s.notifyDirectUploadReady(claims.UID, mtprotoFileID, mf)
		}

		writeJSON(w, http.StatusOK, respPayload)
		return
	}

	// =========================================================================
	// Mode 2: ESA HTTP/3 CDN Chunked Completion (zero-copy atomic os.Rename)
	// =========================================================================
	for pn := 1; pn <= totalParts; pn++ {
		if _, ok := receivedCopy[pn]; !ok {
			releaseCompleting()
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("missing part %d of %d", pn, totalParts))
			return
		}
	}
	if len(req.Parts) > 0 {
		for _, p := range req.Parts {
			if rec, ok := receivedCopy[p.PartNumber]; ok && strings.TrimSpace(p.ETag) != "" {
				want := strings.Trim(rec.ETag, "\"")
				got := strings.Trim(strings.TrimSpace(p.ETag), "\"")
				if !strings.EqualFold(want, got) {
					releaseCompleting()
					writeErr(w, http.StatusBadRequest, fmt.Sprintf("part %d ETag mismatch", p.PartNumber))
					return
				}
			}
		}
	}

	// Close temp file exclusively under ioMu.Lock before stat/hash/rename.
	sess.ioMu.Lock()
	tmpPath := sess.TmpPath
	if sess.TmpFile != nil {
		_ = sess.TmpFile.Close()
		sess.TmpFile = nil
	}
	sess.ioMu.Unlock()

	abortLocalFile := func(pathToRemove string, status int, errMsg string) {
		if pathToRemove != "" {
			_ = os.Remove(pathToRemove)
		}
		sess.mu.Lock()
		sess.Aborted = true
		sess.Completing = false
		sess.mu.Unlock()
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, status, errMsg)
	}

	if tmpPath == "" {
		abortLocalFile("", http.StatusInternalServerError, "missing temporary upload file")
		return
	}
	st, statErr := os.Stat(tmpPath)
	if statErr != nil || st.Size() != sizeBytes {
		abortLocalFile(tmpPath, http.StatusBadRequest, "assembled upload size mismatch")
		return
	}

	// P1-SRV-7: Mode 2 ALWAYS computes authoritative server-side SHA-256 from assembled bytes (never trusts client-supplied sha256).
	computedSHA, _, hErr := FileSHA256(tmpPath)
	if hErr != nil || computedSHA == "" {
		abortLocalFile(tmpPath, http.StatusInternalServerError, "failed to compute uploaded file checksum")
		return
	}
	if clientSHA != "" && !strings.EqualFold(clientSHA, computedSHA) {
		abortLocalFile(tmpPath, http.StatusBadRequest, "uploaded file sha256 mismatch")
		return
	}
	shaHex := computedSHA

	dstPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		abortLocalFile(tmpPath, http.StatusInternalServerError, err.Error())
		return
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		abortLocalFile(tmpPath, http.StatusInternalServerError, err.Error())
		return
	}
	sess.ioMu.Lock()
	sess.TmpPath = ""
	sess.ioMu.Unlock()

	// Security check (Round 22 P0-SRV-3): sniff header magic unconditionally and reject pixel bombs / unparseable images
	// even if caller lied kind:"video" or kind:"file"!
	isFileKind := kindLower == "file"
	ext := strings.ToLower(filepath.Ext(storageKey))
	isLottieTGS := mimeLower == "application/x-tgsticker" || ext == ".tgs"
	isVideo := !isFileKind && (strings.HasPrefix(mimeLower, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".m4v" || ext == ".mkv" || kindLower == "video" || isRoundVideoKindStringAPI(kindLower))
	hasImgMagic := false
	if fSniff, err := os.Open(dstPath); err == nil {
		var hbuf [32]byte
		n, _ := fSniff.Read(hbuf[:])
		_ = fSniff.Close()
		hasImgMagic = hasImageHeaderMagic(hbuf[:n])
	}
	isImage := !isVideo && !isLottieTGS && mimeLower != "image/svg+xml" &&
		(strings.HasPrefix(mimeLower, "image/") || kindLower == "image" || kindLower == "photo" || kindLower == "avatar" || kindLower == "sticker" || kindLower == "gif")
	if hasImgMagic || isImage {
		if dimErr := ValidateImageFileDimensions(dstPath); dimErr != nil {
			if errors.Is(dimErr, ErrImageTooLarge) {
				abortLocalFile(dstPath, http.StatusBadRequest, "图片尺寸过大，拒绝解码处理")
				return
			}
			if errors.Is(dimErr, ErrImageInvalidHeader) {
				abortLocalFile(dstPath, http.StatusBadRequest, "无法解析合法图片尺寸，拒绝上传")
				return
			}
		}
	}

	var thumbKey, previewKey, posterKey, thumbDataURI string
	var fastStartReady bool
	var needAsyncVideo bool
	finalSize := sizeBytes

	if len(posterBytes) > 0 {
		pRel := blobBaseRel + "_poster.jpg"
		pAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(pRel))
		if err := atomicWriteFile(pAbs, posterBytes); err == nil {
			posterKey = filepath.ToSlash(pRel)
			if uri, pw, ph := generateMicroThumbFromBytes(posterBytes); uri != "" {
				thumbDataURI = uri
				if width <= 0 && pw > 0 {
					width = pw
				}
				if height <= 0 && ph > 0 {
					height = ph
				}
			}
		}
	}

	if isImage && !isFileKind && kindLower != "sticker" {
		if tk, pk, uri, wPx, hPx, ok := GenerateImagePyramid(dstPath, s.cfg.MediaDir, blobBaseRel); ok {
			thumbKey = tk
			previewKey = pk
			if thumbDataURI == "" {
				thumbDataURI = uri
			}
			if wPx > 0 && hPx > 0 {
				width, height = wPx, hPx
			}
		}
	} else if isVideo {
		vres, asyncNeeded := ProcessUploadedVideoFast(r.Context(), s.cfg.MediaDir, blobBaseRel, storageKey, dstPath, fileName, posterKey != "")
		needAsyncVideo = asyncNeeded
		if vres != nil {
			storageKey = vres.StorageKey
			dstPath = vres.AbsPath
			if vres.MimeType != "" {
				mimeType = vres.MimeType
			}
			if vres.SizeBytes > 0 {
				finalSize = vres.SizeBytes
			}
			if vres.SHA256 != "" {
				shaHex = vres.SHA256
			}
			fastStartReady = vres.FastStartReady
			if posterKey == "" && vres.PosterKey != "" {
				posterKey = vres.PosterKey
			}
			if thumbDataURI == "" && vres.ThumbDataURI != "" {
				thumbDataURI = vres.ThumbDataURI
			}
			if vres.Width > 0 && vres.Height > 0 {
				width, height = vres.Width, vres.Height
			}
			if durationMS <= 0 && vres.DurationMS > 0 {
				durationMS = vres.DurationMS
			}
		}
	}

	mf := &models.MediaFile{
		FileID:         fileID,
		UploaderUID:    claims.UID,
		Kind:           kind,
		FileName:       fileName,
		MimeType:       mimeType,
		SizeBytes:      finalSize,
		SHA256:         shaHex,
		StorageKey:     storageKey,
		ThumbKey:       thumbKey,
		PreviewKey:     previewKey,
		PosterKey:      posterKey,
		ThumbDataURI:   thumbDataURI,
		Width:          width,
		Height:         height,
		FastStartReady: fastStartReady,
		DurationMS:     durationMS,
		CreatedAt:      time.Now().UTC(),
	}
	PopulateMediaDerivativeSizes(s.cfg.MediaDir, mf)
	if err := s.store.SaveMediaFile(r.Context(), mf); err != nil {
		abortLocalFile(dstPath, http.StatusInternalServerError, err.Error())
		return
	}
	s.ensureMTProtoFileIDMapped(r.Context(), mf.FileID)
	s.SyncMediaFileToOSS(r.Context(), mf)
	if needAsyncVideo {
		EnqueueVideoPostProcess(VideoPostProcessJob{
			FileID:      mf.FileID,
			MediaDir:    s.cfg.MediaDir,
			BlobBaseRel: blobBaseRel,
			StorageKey:  storageKey,
			AbsPath:     dstPath,
			OrigName:    fileName,
			Store:       s.store,
			OnUpdated: func(updated *models.MediaFile) {
				s.populateMediaURLs(updated)
				s.mediaCache.Put(updated)
				BroadcastMediaUpdated(updated)
				s.SyncMediaFileToOSS(context.Background(), updated)
			},
		})
	}
	s.populateMediaURLs(mf)
	s.mediaCache.Put(mf)

	respPayload := map[string]any{
		"ok":              true,
		"file_id":         mf.FileID,
		"url":             mf.URL,
		"media":           mf,
		"file":            mf,
		"mtproto_file_id": mtprotoFileID,
	}
	sess.mu.Lock()
	sess.Completed = true
	sess.Completing = false
	sess.mu.Unlock()
	s.cacheCompletedDirectUploadAndDelete(uploadID, claims.UID, respPayload)

	if mtprotoFileID != 0 {
		s.notifyDirectUploadReady(claims.UID, mtprotoFileID, mf)
	}

	writeJSON(w, http.StatusOK, respPayload)
}

// handleDirectUploadAbort serves POST /api/v1/media/upload/abort.
func (s *Server) handleDirectUploadAbort(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	uploadID := strings.TrimSpace(req.UploadID)
	sess := s.getDirectUploadSession(uploadID)
	if sess == nil {
		if done, ok := s.lookupCompletedDirectUpload(uploadID); ok {
			if done.UID != claims.UID {
				writeErr(w, http.StatusForbidden, "upload session belongs to another user")
				return
			}
			writeErr(w, http.StatusConflict, "upload session already completed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "aborted": false})
		return
	}
	// P1-SRV-4: Atomic state-machine guard under sess.mu so /abort and /complete can never race.
	sess.mu.Lock()
	if sess.UID != claims.UID {
		sess.mu.Unlock()
		writeErr(w, http.StatusForbidden, "upload session belongs to another user")
		return
	}
	if sess.Completed {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session already completed")
		return
	}
	if sess.Completing {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session is currently completing")
		return
	}
	if sess.Aborted {
		sess.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "aborted": false})
		return
	}
	sess.Aborted = true
	sess.mu.Unlock()

	s.deleteDirectUploadSession(uploadID)
	s.cleanupDirectUploadSession(sess)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "aborted": true})
}
