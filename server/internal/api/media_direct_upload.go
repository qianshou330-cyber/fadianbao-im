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
)

// Package-level vars (default 4 MiB / 8 MiB) so unit tests can exercise multi-part flows with small payloads.
var (
	directUploadDefaultPartSize int64 = 4 << 20
	directUploadLargePartSize   int64 = 8 << 20
)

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
	case "video", "video_note":
		return s.requireFeature(w, r, "allow_send_video")
	case "sticker", "gif":
		return s.requireFeature(w, r, "allow_stickers_and_gif")
	case "avatar":
		return s.requireFeature(w, r, "allow_change_avatar")
	case "wallpaper":
		return true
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

// SweepStaleDirectUploads aborts and cleans up any direct upload session older than 6 hours.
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
		expired := !sess.Completing && now.Sub(sess.CreatedAt) > DirectUploadSessionMaxAge
		sess.mu.Unlock()
		if expired {
			stale = append(stale, sess)
			delete(s.directUploads, id)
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
	if kind == "" {
		kind = "file"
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
	fileName := NormalizeMediaFileNameForMIME(rawName, mimeType)
	ext := SanitizeMediaExt(fileName, mimeType)
	shaHex := normalizeValidSHA256Hex(req.SHA256)

	// 1. Same-User SHA-256 Instant Dedup (STRICTLY scoped to uploader_uid == claims.UID AND oss_synced == true;
	// ZERO cross-user existence oracle!).
	if shaHex != "" && kindLower != "voice" {
		if existing, err := s.store.FindSyncedMediaByUploaderSHA256(r.Context(), claims.UID, shaHex, req.SizeBytes); err == nil && existing != nil {
			if existing.UploaderUID == claims.UID && existing.OSSSynced && existing.SizeBytes == req.SizeBytes && strings.EqualFold(existing.Kind, kind) {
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

	// Enforce per-user active direct upload session cap to prevent FD/memory exhaustion.
	s.directUploadMu.Lock()
	activeForUser := 0
	for _, existing := range s.directUploads {
		if existing != nil && existing.UID == claims.UID {
			activeForUser++
		}
	}
	s.directUploadMu.Unlock()
	if activeForUser >= DirectUploadMaxSessionsPerUser {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent direct upload sessions")
		return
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
				s.directUploadMu.Lock()
				s.directUploads[uploadID] = sess
				s.directUploadMu.Unlock()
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
	s.directUploadMu.Lock()
	s.directUploads[uploadID] = sess
	s.directUploadMu.Unlock()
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
	if sess.Completed || sess.Completing {
		sess.mu.Unlock()
		writeErr(w, http.StatusConflict, "upload session already completing or completed")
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
	shaHex := sess.SHA256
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
		shaHex = s2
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

		headSize, _, _, exists, headErr := ossStore.HeadObjectMeta(r.Context(), storageKey)
		if headErr != nil || !exists || headSize != sizeBytes {
			_ = ossStore.DeleteObject(context.Background(), storageKey)
			s.deleteDirectUploadSession(uploadID)
			sess.mu.Lock()
			sess.Aborted = true
			sess.mu.Unlock()
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("uploaded object size mismatch: oss=%d expected=%d", headSize, sizeBytes))
			return
		}

		// Security check (Round 19 parity): inspect first 64 KB directly from OSS via Range GET!
		rangeEnd := int64(65535)
		if sizeBytes-1 < rangeEnd {
			rangeEnd = sizeBytes - 1
		}
		headBytes, rangeErr := ossStore.ReadObjectRange(r.Context(), storageKey, 0, rangeEnd)
		if rangeErr != nil {
			_ = ossStore.DeleteObject(context.Background(), storageKey)
			s.deleteDirectUploadSession(uploadID)
			sess.mu.Lock()
			sess.Aborted = true
			sess.mu.Unlock()
			writeErr(w, http.StatusBadGateway, "failed to verify uploaded object header")
			return
		}

		isVideo := strings.HasPrefix(mimeLower, "video/") || kindLower == "video" || kindLower == "video_note"
		isImageCheck := !isVideo && mimeLower != "image/svg+xml" &&
			(kindLower == "image" || kindLower == "photo" || kindLower == "sticker" || kindLower == "avatar" || kindLower == "gif" ||
				strings.HasPrefix(mimeLower, "image/") || hasImageHeaderMagic(headBytes))
		if isImageCheck {
			if dimErr := ValidateImageDimensions(headBytes); errors.Is(dimErr, ErrImageTooLarge) {
				_ = ossStore.DeleteObject(context.Background(), storageKey)
				s.deleteDirectUploadSession(uploadID)
				sess.mu.Lock()
				sess.Aborted = true
				sess.mu.Unlock()
				writeErr(w, http.StatusBadRequest, "图片尺寸过大，拒绝解码处理")
				return
			}
			if width <= 0 || height <= 0 {
				if pw, ph, ok := parseWebPHeaderDims(headBytes); ok && pw > 0 && ph > 0 {
					width, height = pw, ph
				} else if cfg, _, err := image.DecodeConfig(bytes.NewReader(headBytes)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
					width, height = cfg.Width, cfg.Height
				}
			}
		}

		fastStartReady := false
		if isVideo || strings.HasSuffix(strings.ToLower(storageKey), ".mp4") || strings.HasSuffix(strings.ToLower(storageKey), ".m4v") {
			fastStartReady = mp4HasFastStartMoov(headBytes)
		}

		var posterKey, thumbDataURI string
		var posterSize int64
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
				// Upload small client poster to OSS asynchronously (or inline <256KB) without blocking main video!
				go func(rk string, raw []byte) {
					pctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					_ = ossStore.PutBytes(pctx, rk, "image/jpeg", raw)
				}(posterKey, append([]byte(nil), posterBytes...))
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
			SHA256:          shaHex,
			StorageKey:      storageKey,
			PosterKey:       posterKey,
			PosterSizeBytes: posterSize,
			ThumbDataURI:    thumbDataURI,
			Width:           width,
			Height:          height,
			DurationMS:      durationMS,
			FastStartReady:  fastStartReady,
			OSSSynced:       true,
			LocalEvicted:    true,
			CreatedAt:       time.Now().UTC(),
		}
		if err := s.store.SaveMediaFile(r.Context(), mf); err != nil {
			_ = ossStore.DeleteObject(context.Background(), storageKey)
			s.deleteDirectUploadSession(uploadID)
			sess.mu.Lock()
			sess.Aborted = true
			sess.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.store.MarkMediaLocalEvicted(r.Context(), mf.FileID, true)
		s.ensureMTProtoFileIDMapped(r.Context(), mf.FileID)
		s.populateMediaURLs(mf)
		s.mediaCache.Put(mf)

		sess.mu.Lock()
		sess.Completed = true
		sess.mu.Unlock()
		s.deleteDirectUploadSession(uploadID)

		if mtprotoFileID != 0 {
			s.notifyDirectUploadReady(claims.UID, mtprotoFileID, mf)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"file_id":         mf.FileID,
			"url":             mf.URL,
			"media":           mf,
			"file":            mf,
			"mtproto_file_id": mtprotoFileID,
		})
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

	if tmpPath == "" {
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, http.StatusInternalServerError, "missing temporary upload file")
		return
	}
	st, statErr := os.Stat(tmpPath)
	if statErr != nil || st.Size() != sizeBytes {
		_ = os.Remove(tmpPath)
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, http.StatusBadRequest, "assembled upload size mismatch")
		return
	}

	if shaHex == "" {
		if computed, _, hErr := FileSHA256(tmpPath); hErr == nil && computed != "" {
			shaHex = computed
		}
	}

	dstPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		_ = os.Remove(tmpPath)
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess.ioMu.Lock()
	sess.TmpPath = ""
	sess.ioMu.Unlock()

	// Security check (Round 19 parity): reject pixel-bombs before pyramid/ffmpeg!
	isFileKind := kindLower == "file"
	ext := strings.ToLower(filepath.Ext(storageKey))
	isVideo := !isFileKind && (strings.HasPrefix(mimeLower, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".m4v" || ext == ".mkv" || kindLower == "video" || kindLower == "video_note")
	isImage := !isVideo && mimeLower != "image/svg+xml" &&
		(strings.HasPrefix(mimeLower, "image/") || kindLower == "image" || kindLower == "photo" || kindLower == "avatar" || kindLower == "sticker" || kindLower == "gif")
	if !isImage && !isVideo && mimeLower != "image/svg+xml" {
		// Also sniff magic bytes to block disguised image bombs.
		if fSniff, err := os.Open(dstPath); err == nil {
			var hbuf [32]byte
			n, _ := fSniff.Read(hbuf[:])
			_ = fSniff.Close()
			if hasImageHeaderMagic(hbuf[:n]) {
				isImage = true
			}
		}
	}
	if isImage {
		if dimErr := ValidateImageFileDimensions(dstPath); errors.Is(dimErr, ErrImageTooLarge) {
			_ = os.Remove(dstPath)
			s.deleteDirectUploadSession(uploadID)
			sess.mu.Lock()
			sess.Aborted = true
			sess.mu.Unlock()
			writeErr(w, http.StatusBadRequest, "图片尺寸过大，拒绝解码处理")
			return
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
		_ = os.Remove(dstPath)
		s.deleteDirectUploadSession(uploadID)
		writeErr(w, http.StatusInternalServerError, err.Error())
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

	sess.mu.Lock()
	sess.Completed = true
	sess.mu.Unlock()
	s.deleteDirectUploadSession(uploadID)

	if mtprotoFileID != 0 {
		s.notifyDirectUploadReady(claims.UID, mtprotoFileID, mf)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"file_id":         mf.FileID,
		"url":             mf.URL,
		"media":           mf,
		"file":            mf,
		"mtproto_file_id": mtprotoFileID,
	})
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
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "aborted": false})
		return
	}
	sess.mu.Lock()
	ownerUID := sess.UID
	sess.mu.Unlock()
	if ownerUID != claims.UID {
		writeErr(w, http.StatusForbidden, "upload session belongs to another user")
		return
	}
	s.deleteDirectUploadSession(uploadID)
	s.cleanupDirectUploadSession(sess)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "aborted": true})
}
