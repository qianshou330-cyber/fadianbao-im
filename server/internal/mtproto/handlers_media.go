package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const uploadReadPoolBufSize = 512 * 1024

var uploadReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, uploadReadPoolBufSize)
		return &b
	},
}

func readFileRangePooled(f *os.File, offset int64, limit int) ([]byte, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 1024*1024 {
		limit = uploadReadPoolBufSize
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	if limit <= uploadReadPoolBufSize {
		bp := uploadReadBufPool.Get().(*[]byte)
		defer uploadReadBufPool.Put(bp)
		buf := (*bp)[:limit]
		n, err := io.ReadFull(f, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, err
		}
		out := make([]byte, n)
		copy(out, buf[:n])
		return out, nil
	}
	chunk := make([]byte, limit)
	n, err := io.ReadFull(f, chunk)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return chunk[:n], nil
}

func (g *Gateway) handleMediaRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.UploadSaveFilePartRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UploadSaveFilePartRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.storeUploadPart(r.ctx, me.UID, req.FileID, req.FilePart, 0, req.Bytes); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil

	case tg.UploadSaveBigFilePartRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UploadSaveBigFilePartRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.storeUploadPart(r.ctx, me.UID, req.FileID, req.FilePart, req.FileTotalParts, req.Bytes); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil

	case tg.UploadGetFileRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UploadGetFileRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.serveUploadGetFileForViewerWithTakeout(r.ctx, me, r.takeoutID, &req)
	}
	return nil, false, nil
}

func (g *Gateway) maxUploadBytes(_ context.Context) int64 {
	mb := g.cfg.MaxUploadMB
	if mb <= 0 {
		mb = 500
	}
	if mb > 2048 {
		mb = 2048
	}
	return int64(mb) * 1024 * 1024
}

const (
	uploadSpillThresholdBytes = 4 * 1024 * 1024
	maxPerUserUploadBufBytes  = 2 * 1024 * 1024 * 1024 // 2 GB per user hard cap (spilled to temp disk files > 4 MB)
	maxGlobalUploadBufBytes   = 8 * 1024 * 1024 * 1024 // 8 GB global in-flight disk/RAM cap
	maxUploadPartIndex        = 65536
	directUploadPartSize          = 512 * 1024 // standard Telegram saveBigFilePart uniform chunk size
	directUploadMinParts          = 8          // >= 4 MiB immediately opens direct-offset temp file
	ossBackedUploadMaxEntries     = 4096
	ossBackedUploadIdempotencyTTL = 60 * time.Second
)

func detachedCommitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// RegisterDirectUploadMedia binds a direct-to-OSS / CDN-chunked MediaFile to an MTProto file_id
// scoped strictly to uid (15-min TTL) so the immediately-following messages.sendMedia(InputFileBig)
// commits in <50ms with zero disk I/O and zero OSS re-upload.
func (g *Gateway) RegisterDirectUploadMedia(uid string, mtprotoFileID int64, mf *models.MediaFile) {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 || mf == nil {
		return
	}
	cp := *mf
	now := time.Now()
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	g.ossBackedMu.Lock()
	if g.ossBackedUploads == nil {
		g.ossBackedUploads = make(map[uploadKey]ossBackedUpload)
	}
	if len(g.ossBackedUploads) >= ossBackedUploadMaxEntries {
		for k, v := range g.ossBackedUploads {
			if now.After(v.ExpiresAt) {
				delete(g.ossBackedUploads, k)
			}
		}
		if len(g.ossBackedUploads) >= ossBackedUploadMaxEntries {
			for k := range g.ossBackedUploads {
				delete(g.ossBackedUploads, k)
				if len(g.ossBackedUploads) < ossBackedUploadMaxEntries-64 {
					break
				}
			}
		}
	}
	g.ossBackedUploads[key] = ossBackedUpload{
		UID:       uid,
		MediaFile: &cp,
		ExpiresAt: now.Add(ossBackedUploadTTL),
	}
	g.ossBackedMu.Unlock()
}

// peekDirectUploadMedia returns a copy of a valid direct-upload stub owned by uid WITHOUT removing it,
// so validation failures or transient send/DB errors can retry cleanly (P1-SRV-5).
func (g *Gateway) peekDirectUploadMedia(uid string, mtprotoFileID int64) *models.MediaFile {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 {
		return nil
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	g.ossBackedMu.Lock()
	entry, ok := g.ossBackedUploads[key]
	if !ok || entry.MediaFile == nil || entry.UID != uid || now.After(entry.ExpiresAt) {
		if ok && now.After(entry.ExpiresAt) {
			delete(g.ossBackedUploads, key)
		}
		g.ossBackedMu.Unlock()
		return nil
	}
	cp := *entry.MediaFile
	g.ossBackedMu.Unlock()
	return &cp
}

// syncDirectUploadMediaMetadata propagates updated thumbnail/poster/OSS-sync fields back into
// an active direct-upload stub using copy-on-write so 60s idempotent retries never overwrite
// mediaMetaCache with stale empty ThumbKey/PosterKey (SRV-3).
func (g *Gateway) syncDirectUploadMediaMetadata(uid string, mtprotoFileID int64, mf *models.MediaFile) {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 || mf == nil {
		return
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	g.ossBackedMu.Lock()
	if entry, ok := g.ossBackedUploads[key]; ok && entry.UID == uid && entry.MediaFile != nil && !now.After(entry.ExpiresAt) && entry.MediaFile.FileID == mf.FileID {
		updated := *entry.MediaFile
		if mf.ThumbKey != "" {
			updated.ThumbKey = mf.ThumbKey
			updated.ThumbSizeBytes = mf.ThumbSizeBytes
		}
		if mf.PosterKey != "" {
			updated.PosterKey = mf.PosterKey
			updated.PosterSizeBytes = mf.PosterSizeBytes
		}
		updated.OSSSynced = mf.OSSSynced
		updated.LocalEvicted = mf.LocalEvicted
		entry.MediaFile = &updated
		g.ossBackedUploads[key] = entry
	}
	g.ossBackedMu.Unlock()
}

// peekIsolatedDirectUploadMedia returns a copy of a previously isolated thumb-bearing MediaFile
// bound to (uid, mtprotoFileID, isoKey) so 60s retries of handleUploadMedia/sendMultiMedia return
// the exact same MediaFile with its attached thumbnail intact and zero duplicate DB rows (SRV-3).
func (g *Gateway) peekIsolatedDirectUploadMedia(uid string, mtprotoFileID int64, isoKey string) *models.MediaFile {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 || isoKey == "" {
		return nil
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	g.ossBackedMu.Lock()
	entry, ok := g.ossBackedUploads[key]
	if !ok || entry.UID != uid || now.After(entry.ExpiresAt) || entry.IsolatedByThumb == nil {
		g.ossBackedMu.Unlock()
		return nil
	}
	isoMF := entry.IsolatedByThumb[isoKey]
	if isoMF == nil {
		g.ossBackedMu.Unlock()
		return nil
	}
	cp := *isoMF
	g.ossBackedMu.Unlock()
	return &cp
}

// acquireDirectThumbFlight serializes concurrent direct-upload custom-thumb attachments sharing the
// same (uid, mtproto_file_id) so overlapping handleUploadMedia retries never race to create duplicate
// isolated DB rows, drop thumbs, or overwrite mediaMetaCache with stale empty ThumbKey/PosterKey.
// g.ossBackedMu remains a pure leaf lock and is NEVER held while waiting or during I/O (Iter3 P1-2).
func (g *Gateway) acquireDirectThumbFlight(ctx context.Context, key uploadKey) (func(), bool, error) {
	if g == nil || strings.TrimSpace(key.UploaderUID) == "" || key.FileID == 0 {
		return func() {}, false, nil
	}
	waited := false
	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, waited, errRequestCanceled
		}
		g.ossBackedMu.Lock()
		if ch := g.directThumbInFlight[key]; ch != nil {
			g.ossBackedMu.Unlock()
			if ctx != nil {
				select {
				case <-ch:
					waited = true
				case <-ctx.Done():
					return nil, waited, errRequestCanceled
				}
			} else {
				<-ch
				waited = true
			}
			continue
		}
		if g.directThumbInFlight == nil {
			g.directThumbInFlight = make(map[uploadKey]chan struct{})
		}
		ch := make(chan struct{})
		g.directThumbInFlight[key] = ch
		g.ossBackedMu.Unlock()

		var once sync.Once
		release := func() {
			once.Do(func() {
				g.ossBackedMu.Lock()
				if cur, ok := g.directThumbInFlight[key]; ok && cur == ch {
					delete(g.directThumbInFlight, key)
				}
				g.ossBackedMu.Unlock()
				close(ch)
			})
		}
		return release, waited, nil
	}
}

func mergeDirectThumbMeta(dst, src *models.MediaFile) {
	if dst == nil || src == nil || dst.FileID != src.FileID {
		return
	}
	adopted := false
	if dst.ThumbKey == "" && src.ThumbKey != "" {
		dst.ThumbKey = src.ThumbKey
		dst.ThumbSizeBytes = src.ThumbSizeBytes
		adopted = true
	}
	if dst.PosterKey == "" && src.PosterKey != "" {
		dst.PosterKey = src.PosterKey
		dst.PosterSizeBytes = src.PosterSizeBytes
		adopted = true
	}
	if adopted {
		dst.OSSSynced = src.OSSSynced
		dst.LocalEvicted = src.LocalEvicted
	}
}

// putMediaFileCachePreservingThumb atomically inserts/updates mf in mediaMetaCache while merging
// any already-cached non-empty ThumbKey/PosterKey into mf under c.mu (pure leaf lock), closing
// the TOCTOU window where a concurrent thumb-less direct-upload call could regress mediaMetaCache.
func (g *Gateway) putMediaFileCachePreservingThumb(mf *models.MediaFile) {
	if g == nil || g.mediaMetaCache == nil || mf == nil || mf.FileID == "" {
		return
	}
	c := g.mediaMetaCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[mf.FileID]; ok {
		entry := el.Value.(*mtMediaCacheEntry)
		if mf.ThumbKey == "" || mf.PosterKey == "" {
			mergeDirectThumbMeta(mf, &entry.val)
		}
		entry.val = *mf
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&mtMediaCacheEntry{key: mf.FileID, val: *mf})
	c.items[mf.FileID] = el
	for c.order.Len() > c.cap {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.items, back.Value.(*mtMediaCacheEntry).key)
	}
}

// storeIsolatedDirectUploadMedia records a copy of an isolated thumb-bearing MediaFile on the
// active direct-upload stub under g.ossBackedMu so 60s retries are idempotent without retaining
// g.uploads[thumbFID] (SRV-3).
func (g *Gateway) storeIsolatedDirectUploadMedia(uid string, mtprotoFileID int64, isoKey string, mf *models.MediaFile) {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 || isoKey == "" || mf == nil {
		return
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	g.ossBackedMu.Lock()
	if entry, ok := g.ossBackedUploads[key]; ok && entry.UID == uid && !now.After(entry.ExpiresAt) {
		if entry.IsolatedByThumb == nil {
			entry.IsolatedByThumb = make(map[string]*models.MediaFile, 2)
		}
		if cur, exists := entry.IsolatedByThumb[isoKey]; exists {
			if cur != nil && cur.FileID == mf.FileID {
				cp := *mf
				entry.IsolatedByThumb[isoKey] = &cp
				g.ossBackedUploads[key] = entry
			}
		} else if len(entry.IsolatedByThumb) < 16 {
			cp := *mf
			entry.IsolatedByThumb[isoKey] = &cp
			g.ossBackedUploads[key] = entry
		}
	}
	g.ossBackedMu.Unlock()
}

// shortenDirectUploadMediaTTL clamps an existing direct-upload stub's ExpiresAt to at most
// now+ttl (never extending an already-shorter TTL) so retried messages.uploadMedia calls within
// the 60s idempotency window succeed cleanly while stale stubs expire promptly (SRV-3).
func (g *Gateway) shortenDirectUploadMediaTTL(uid string, mtprotoFileID int64, ttl time.Duration) {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 || ttl <= 0 {
		return
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	newExp := now.Add(ttl)
	g.ossBackedMu.Lock()
	if entry, ok := g.ossBackedUploads[key]; ok && entry.UID == uid {
		if now.After(entry.ExpiresAt) {
			delete(g.ossBackedUploads, key)
		} else if newExp.Before(entry.ExpiresAt) {
			entry.ExpiresAt = newExp
			g.ossBackedUploads[key] = entry
		}
	}
	g.ossBackedMu.Unlock()
}

// consumeDirectUploadMedia removes a direct-upload stub strictly owned by uid after send/persist succeeds.
func (g *Gateway) consumeDirectUploadMedia(uid string, mtprotoFileID int64) *models.MediaFile {
	if g == nil || strings.TrimSpace(uid) == "" || mtprotoFileID == 0 {
		return nil
	}
	key := uploadKey{UploaderUID: uid, FileID: mtprotoFileID}
	now := time.Now()
	g.ossBackedMu.Lock()
	entry, ok := g.ossBackedUploads[key]
	var cp models.MediaFile
	valid := ok && entry.MediaFile != nil && entry.UID == uid && !now.After(entry.ExpiresAt)
	if valid {
		cp = *entry.MediaFile
	}
	if ok && entry.UID == uid {
		delete(g.ossBackedUploads, key)
	}
	g.ossBackedMu.Unlock()
	if !valid {
		return nil
	}
	return &cp
}

func (g *Gateway) consumeDirectUploadMediaFromInputMedia(uid string, mediaIn tg.InputMediaClass) {
	if g == nil || uid == "" || mediaIn == nil {
		return
	}
	switch m := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto:
		if fid := inputFileIDOf(m.File); fid != 0 {
			g.consumeDirectUploadMedia(uid, fid)
		}
	case *tg.InputMediaUploadedDocument:
		if fid := inputFileIDOf(m.File); fid != 0 {
			g.consumeDirectUploadMedia(uid, fid)
		}
	}
}

// evictUploadBufferLocked cleans up buf and removes key from g.uploads + byte/count accounting.
// Caller MUST hold g.uploadsMu and verify buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf.
// Preserves global lock order: uploadsMu -> buf.ioMu -> buf.mu.
func (g *Gateway) evictUploadBufferLocked(key uploadKey, buf *uploadBuffer) {
	buf.ioMu.Lock()
	buf.mu.Lock()
	freed := buf.totalBytes
	buf.cleanup()
	buf.mu.Unlock()
	buf.ioMu.Unlock()
	delete(g.uploads, key)
	g.decUserUploadCountLocked(key.UploaderUID)
	if freed > 0 {
		g.globalUploadBytes.Add(-freed)
		if g.userUploadBytes != nil {
			g.userUploadBytes[key.UploaderUID] -= freed
			if g.userUploadBytes[key.UploaderUID] <= 0 {
				delete(g.userUploadBytes, key.UploaderUID)
			}
		}
	}
}

// releaseUploadBuffer cleans up and removes a deferred upload buffer strictly after Phase 2 commits,
// obeying the global lock order: uploadsMu -> buf.ioMu -> buf.mu (SRV-3). If another goroutine is
// still unwinding a concurrent commit/read/part write (committing > 0 || inFlight > 0), marks
// buf.releasePending = true so the last unwinding goroutine performs cleanup with zero slot/FD/spill leak.
func (g *Gateway) releaseUploadBuffer(uid string, fileID int64) {
	if g == nil || strings.TrimSpace(uid) == "" || fileID == 0 {
		return
	}
	key := uploadKey{UploaderUID: uid, FileID: fileID}
	g.uploadsMu.Lock()
	buf, ok := g.uploads[key]
	if ok && buf != nil {
		buf.releasePending = true
		if buf.committing == 0 && buf.inFlight == 0 {
			g.evictUploadBufferLocked(key, buf)
		}
	}
	g.uploadsMu.Unlock()
}

// releaseUploadedInputMedia releases both main file and optional thumbnail upload buffers
// for an InputMedia after Phase 2 message persistence succeeds (SRV-3).
func (g *Gateway) releaseUploadedInputMedia(uid string, mediaIn tg.InputMediaClass) {
	if g == nil || strings.TrimSpace(uid) == "" || mediaIn == nil {
		return
	}
	switch m := mediaIn.(type) {
	case *tg.InputMediaUploadedPhoto:
		if fid := inputFileIDOf(m.File); fid != 0 {
			g.releaseUploadBuffer(uid, fid)
		}
	case *tg.InputMediaUploadedDocument:
		if fid := inputFileIDOf(m.File); fid != 0 {
			g.releaseUploadBuffer(uid, fid)
		}
		if thumb, ok := m.GetThumb(); ok && thumb != nil {
			if tid := inputFileIDOf(thumb); tid != 0 {
				g.releaseUploadBuffer(uid, tid)
			}
		}
	}
}

// isDirectUploadCompatible enforces P0-SRV-3: prevents using a direct-uploaded file declared as
// kind:"video" or kind:"file" (which could otherwise evade image/avatar constraints) as a photo, avatar, or sticker.
func isDirectUploadCompatible(mf *models.MediaFile, targetKind, targetDefaultMime string) bool {
	if mf == nil {
		return false
	}
	dk := strings.ToLower(strings.TrimSpace(mf.Kind))
	dm := strings.ToLower(strings.TrimSpace(mf.MimeType))
	tk := strings.ToLower(strings.TrimSpace(targetKind))
	tm := strings.ToLower(strings.TrimSpace(targetDefaultMime))

	switch tk {
	case "image", "photo":
		if dm == "image/svg+xml" || !strings.HasPrefix(dm, "image/") {
			return false
		}
		return dk == "image" || dk == "photo" || dk == "avatar" || dk == "gif"
	case "avatar":
		if strings.HasPrefix(tm, "video/") {
			return (dk == "avatar" || dk == "video") && strings.HasPrefix(dm, "video/")
		}
		if dm == "image/svg+xml" || !strings.HasPrefix(dm, "image/") {
			return false
		}
		return dk == "avatar" || dk == "image" || dk == "photo"
	case "sticker":
		if dk == "sticker" {
			return true
		}
		return (dk == "image" || dk == "photo") && (dm == "image/webp" || dm == "image/png")
	case "video", "video_note", "roundvideo":
		return (dk == "video" || dk == "video_note" || dk == "roundvideo" || dk == "gif" || dk == "avatar") && strings.HasPrefix(dm, "video/")
	case "voice":
		return (dk == "voice" || dk == "audio") && (strings.HasPrefix(dm, "audio/") || dm == "application/ogg")
	case "gif":
		if dk == "gif" {
			return dm == "image/gif" || strings.HasPrefix(dm, "video/")
		}
		if (dk == "video" || dk == "video_note") && strings.HasPrefix(dm, "video/") {
			return true
		}
		return (dk == "image" || dk == "photo") && dm == "image/gif"
	case "file":
		return true
	default:
		return dk == tk
	}
}

func (g *Gateway) maxPerUserUploadBytes(ctx context.Context) int64 {
	single := g.maxUploadBytes(ctx)
	capBytes := single * 2
	if capBytes > maxPerUserUploadBufBytes {
		capBytes = maxPerUserUploadBufBytes
	}
	if capBytes < single {
		capBytes = single
	}
	return capBytes
}

func (g *Gateway) decUserUploadCountLocked(uid string) {
	if uid == "" || g.userUploadCount == nil {
		return
	}
	if cur := g.userUploadCount[uid]; cur <= 1 {
		delete(g.userUploadCount, uid)
	} else {
		g.userUploadCount[uid] = cur - 1
	}
}

func (g *Gateway) cleanupAllUploads() {
	g.uploadsMu.Lock()
	for k, v := range g.uploads {
		if v != nil {
			v.ioMu.Lock()
			v.mu.Lock()
			v.cleanup()
			v.mu.Unlock()
			v.ioMu.Unlock()
		}
		delete(g.uploads, k)
	}
	g.userUploadBytes = make(map[string]int64)
	g.userUploadCount = make(map[string]int)
	g.globalUploadBytes.Store(0)
	g.uploadsMu.Unlock()

	g.ossBackedMu.Lock()
	g.ossBackedUploads = make(map[uploadKey]ossBackedUpload)
	g.ossBackedMu.Unlock()
}

func (g *Gateway) sweepStaleUploads(now time.Time) {
	g.uploadsMu.Lock()
	for k, v := range g.uploads {
		if v == nil {
			delete(g.uploads, k)
			g.decUserUploadCountLocked(k.UploaderUID)
			continue
		}
		if v.committing != 0 || v.inFlight != 0 {
			continue
		}
		v.ioMu.Lock()
		v.mu.Lock()
		lastAct := v.lastActiveAt
		if lastAct.IsZero() {
			lastAct = v.createdAt
		}
		if now.Sub(lastAct) > uploadStaleMaxAge {
			freed := v.totalBytes
			v.cleanup()
			v.mu.Unlock()
			v.ioMu.Unlock()
			delete(g.uploads, k)
			g.decUserUploadCountLocked(k.UploaderUID)
			if freed > 0 {
				g.globalUploadBytes.Add(-freed)
				if g.userUploadBytes != nil {
					g.userUploadBytes[k.UploaderUID] -= freed
					if g.userUploadBytes[k.UploaderUID] <= 0 {
						delete(g.userUploadBytes, k.UploaderUID)
					}
				}
			}
			continue
		}
		v.mu.Unlock()
		v.ioMu.Unlock()
	}
	g.uploadsMu.Unlock()

	g.ossBackedMu.Lock()
	for k, v := range g.ossBackedUploads {
		if now.After(v.ExpiresAt) {
			delete(g.ossBackedUploads, k)
		}
	}
	g.ossBackedMu.Unlock()
}

func (b *uploadBuffer) openDirectSpillLocked(tmpDir string, fileID int64, totalParts int) error {
	if b.spillFile != nil {
		return nil
	}
	if strings.TrimSpace(tmpDir) != "" {
		_ = os.MkdirAll(tmpDir, 0o755)
	}
	tmp, err := os.CreateTemp(tmpDir, fmt.Sprintf("fdb-upload-direct-%d-*.tmp", fileID))
	if err != nil {
		return err
	}
	b.spillFile = tmp
	b.spillPath = tmp.Name()
	b.directLayout = true
	b.directPartSz = directUploadPartSize
	b.irregularPart = false
	b.spillWriteOff = int64(totalParts) * int64(directUploadPartSize)
	b.partLocs = make(map[int]uploadPartLoc, totalParts)
	b.parts = nil
	return nil
}

func (b *uploadBuffer) spillToDiskLocked(tmpDir string, fileID int64, maxBytes int64) error {
	if b.spillFile != nil {
		return nil
	}
	if strings.TrimSpace(tmpDir) != "" {
		_ = os.MkdirAll(tmpDir, 0o755)
	}
	// Check if all existing buffered parts conform to standard 512KB uniform saveBigFilePart layout.
	canDirect := b.totalParts > 0 && int64(b.totalParts)*int64(directUploadPartSize) <= maxBytes+int64(directUploadPartSize)
	if canDirect {
		for idx, chunk := range b.parts {
			if idx < 0 || idx >= b.totalParts {
				canDirect = false
				break
			}
			if idx < b.totalParts-1 {
				if len(chunk) != directUploadPartSize {
					canDirect = false
					break
				}
			} else if len(chunk) == 0 || len(chunk) > directUploadPartSize {
				canDirect = false
				break
			}
		}
	}

	prefix := "fdb-upload-*.tmp"
	if canDirect {
		prefix = fmt.Sprintf("fdb-upload-direct-%d-*.tmp", fileID)
	}
	tmp, err := os.CreateTemp(tmpDir, prefix)
	if err != nil {
		return err
	}
	locs := make(map[int]uploadPartLoc, len(b.parts))
	idxs := make([]int, 0, len(b.parts))
	for idx := range b.parts {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	var off int64
	for _, idx := range idxs {
		chunk := b.parts[idx]
		writeOff := off
		if canDirect {
			writeOff = int64(idx) * int64(directUploadPartSize)
		}
		if len(chunk) > 0 {
			if _, err := tmp.WriteAt(chunk, writeOff); err != nil {
				_ = tmp.Close()
				_ = os.Remove(tmp.Name())
				return err
			}
		}
		locs[idx] = uploadPartLoc{offset: writeOff, length: len(chunk)}
		if !canDirect {
			off += int64(len(chunk))
		}
	}
	b.spillFile = tmp
	b.spillPath = tmp.Name()
	if canDirect {
		b.directLayout = true
		b.directPartSz = directUploadPartSize
		b.irregularPart = false
		b.spillWriteOff = int64(b.totalParts) * int64(directUploadPartSize)
	} else {
		b.directLayout = false
		b.directPartSz = 0
		b.spillWriteOff = off
	}
	b.partLocs = locs
	b.parts = nil
	return nil
}

func (g *Gateway) storeUploadPart(ctx context.Context, uploaderUID string, fileID int64, partIdx, totalParts int, data []byte) error {
	// Allow totalParts == -1 (legitimate streaming voice/big-file uploads from Android FileUploadOperation & iOS Download.swift).
	if partIdx < 0 || partIdx > maxUploadPartIndex || totalParts < -1 || totalParts > maxUploadPartIndex || (totalParts > 0 && partIdx >= totalParts) {
		return tgerr.New(400, "FILE_PART_INVALID")
	}
	maxBytes := g.maxUploadBytes(ctx)
	maxUserBytes := g.maxPerUserUploadBytes(ctx)
	now := time.Now()

	// Periodic stale upload eviction (at most once per uploadSweepIntervalSec, never on every part).
	lastSweep := g.lastUploadSweep.Load()
	if now.Unix()-lastSweep >= uploadSweepIntervalSec && g.lastUploadSweep.CompareAndSwap(lastSweep, now.Unix()) {
		g.sweepStaleUploads(now)
	}

	key := uploadKey{UploaderUID: uploaderUID, FileID: fileID}

	// Ultra-brief map lookup/creation under global uploadsMu; zero disk I/O under global lock.
	g.uploadsMu.Lock()
	buf, ok := g.uploads[key]
	if !ok || buf == nil {
		// P2-1 / SRV-4: Limit concurrent in-flight upload files per user (<= 64) to prevent upload map/FD exhaustion.
		if g.userUploadCount == nil {
			g.userUploadCount = make(map[string]int)
		}
		if g.userUploadCount[uploaderUID] >= maxConcurrentUploadsPerUser {
			g.uploadsMu.Unlock()
			return tgerr.New(420, "FLOOD_WAIT_5")
		}
		buf = &uploadBuffer{
			parts:        make(map[int][]byte),
			createdAt:    now,
			lastActiveAt: now,
		}
		g.uploads[key] = buf
		g.userUploadCount[uploaderUID]++
	}
	buf.inFlight++
	curUserBytes := g.userUploadBytes[uploaderUID]
	g.uploadsMu.Unlock()

	var appliedDelta int64
	evictOversize := false
	partFailed := true
	defer func() {
		g.uploadsMu.Lock()
		buf.inFlight--
		if appliedDelta != 0 {
			g.globalUploadBytes.Add(appliedDelta)
			if g.userUploadBytes == nil {
				g.userUploadBytes = make(map[string]int64)
			}
			g.userUploadBytes[uploaderUID] += appliedDelta
			if g.userUploadBytes[uploaderUID] <= 0 {
				delete(g.userUploadBytes, uploaderUID)
			}
		}
		// SRV-4 / SRV-3: Evict on oversize error, pending deferred release, OR when a failing part
		// leaves a brand-new empty 0-part slot (prevents 60-minute slot leaks without destroying
		// valid partially-uploaded buffers on transient 420).
		if (evictOversize || partFailed || buf.releasePending) && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			buf.ioMu.Lock()
			buf.mu.Lock()
			shouldEvict := evictOversize || buf.releasePending || (partFailed && buf.totalBytes == 0 && len(buf.parts) == 0 && len(buf.partLocs) == 0)
			var freed int64
			if shouldEvict {
				freed = buf.totalBytes
				buf.cleanup()
			}
			buf.mu.Unlock()
			buf.ioMu.Unlock()
			if shouldEvict {
				delete(g.uploads, key)
				g.decUserUploadCountLocked(uploaderUID)
				if freed > 0 {
					g.globalUploadBytes.Add(-freed)
					if g.userUploadBytes != nil {
						g.userUploadBytes[uploaderUID] -= freed
						if g.userUploadBytes[uploaderUID] <= 0 {
							delete(g.userUploadBytes, uploaderUID)
						}
					}
				}
			}
		}
		g.uploadsMu.Unlock()
	}()

	// Hold ioMu.RLock across the part write so multiple concurrent parts can execute WriteAt
	// in parallel while commit/cleanup waits via ioMu.Lock() (strict lock order: uploadsMu -> ioMu -> mu).
	// Registered AFTER the outer defer so LIFO guarantees ioMu.RUnlock() runs before eviction.
	buf.ioMu.RLock()
	defer buf.ioMu.RUnlock()

	buf.mu.Lock()
	var prevLen int64
	if buf.spillFile != nil {
		if loc, exists := buf.partLocs[partIdx]; exists {
			prevLen = int64(loc.length)
		}
	} else if existing, exists := buf.parts[partIdx]; exists {
		prevLen = int64(len(existing))
	}
	delta := int64(len(data)) - prevLen
	newTotal := buf.totalBytes + delta
	if newTotal > maxBytes {
		evictOversize = true
		buf.mu.Unlock()
		return tgerr.New(400, "FILE_TOO_BIG")
	}
	if curUserBytes+delta > maxUserBytes {
		buf.mu.Unlock()
		return tgerr.New(420, "FLOOD_WAIT_3")
	}
	if g.globalUploadBytes.Load()+delta > maxGlobalUploadBufBytes {
		buf.mu.Unlock()
		return tgerr.New(420, "FLOOD_WAIT_10")
	}

	if totalParts > 0 {
		if buf.directLayout && buf.totalParts > 0 && buf.totalParts != totalParts {
			buf.irregularPart = true
		} else if buf.totalParts == 0 {
			buf.totalParts = totalParts
		} else {
			buf.totalParts = totalParts
		}
	}

	tmpDir := filepath.Join(g.mediaDirPath(), ".tmp")

	if buf.spillFile == nil {
		// Fast path: uniform 512KB saveBigFilePart with totalParts >= 8 (>= 4 MiB) opens direct-offset temp file immediately!
		isDirectCandidate := len(buf.parts) == 0 &&
			buf.totalParts >= directUploadMinParts &&
			partIdx < buf.totalParts &&
			int64(buf.totalParts)*int64(directUploadPartSize) <= maxBytes+int64(directUploadPartSize) &&
			int64(partIdx)*int64(directUploadPartSize)+int64(len(data)) <= maxBytes &&
			((partIdx < buf.totalParts-1 && len(data) == directUploadPartSize) ||
				(partIdx == buf.totalParts-1 && len(data) > 0 && len(data) <= directUploadPartSize))
		if isDirectCandidate {
			if err := buf.openDirectSpillLocked(tmpDir, fileID, buf.totalParts); err != nil {
				buf.mu.Unlock()
				return tgerr.New(500, "FILE_PART_WRITE_FAILED")
			}
		} else if newTotal > uploadSpillThresholdBytes {
			if err := buf.spillToDiskLocked(tmpDir, fileID, maxBytes); err != nil {
				buf.mu.Unlock()
				return tgerr.New(500, "FILE_PART_WRITE_FAILED")
			}
		}
	}

	if buf.spillFile != nil {
		// Compute write offset under brief buf.mu, then release buf.mu and execute pwrite (WriteAt) lock-free!
		isRegularDirect := buf.directLayout &&
			!buf.irregularPart &&
			buf.directPartSz > 0 &&
			buf.totalParts > 0 &&
			partIdx < buf.totalParts &&
			int64(partIdx)*int64(buf.directPartSz)+int64(len(data)) <= maxBytes &&
			((partIdx < buf.totalParts-1 && len(data) == buf.directPartSz) ||
				(partIdx == buf.totalParts-1 && len(data) > 0 && len(data) <= buf.directPartSz))

		var writeOff int64
		if isRegularDirect {
			writeOff = int64(partIdx) * int64(buf.directPartSz)
		} else {
			if buf.directLayout && !buf.irregularPart {
				buf.irregularPart = true
				directEnd := int64(buf.totalParts) * int64(buf.directPartSz)
				if buf.spillWriteOff < directEnd {
					buf.spillWriteOff = directEnd
				}
			}
			if buf.spillWriteOff+int64(len(data)) > maxBytes*2+uploadSpillThresholdBytes {
				evictOversize = true
				buf.mu.Unlock()
				return tgerr.New(400, "FILE_TOO_BIG")
			}
			writeOff = buf.spillWriteOff
			buf.spillWriteOff = writeOff + int64(len(data))
		}
		f := buf.spillFile
		buf.mu.Unlock()

		// Lock-free parallel WriteAt (protected against close/rename by buf.ioMu.RLock()).
		if len(data) > 0 {
			if _, err := f.WriteAt(data, writeOff); err != nil {
				return tgerr.New(500, "FILE_PART_WRITE_FAILED")
			}
		}

		// Re-acquire brief buf.mu to commit exact part location and byte delta.
		buf.mu.Lock()
		var curPrev int64
		if loc, exists := buf.partLocs[partIdx]; exists {
			curPrev = int64(loc.length)
		}
		finalDelta := int64(len(data)) - curPrev
		if buf.totalBytes+finalDelta > maxBytes {
			evictOversize = true
			buf.mu.Unlock()
			return tgerr.New(400, "FILE_TOO_BIG")
		}
		if buf.partLocs == nil {
			buf.partLocs = make(map[int]uploadPartLoc)
		}
		buf.partLocs[partIdx] = uploadPartLoc{offset: writeOff, length: len(data)}
		buf.totalBytes += finalDelta
		buf.lastActiveAt = now
		appliedDelta = finalDelta
		partFailed = false
		buf.mu.Unlock()
		return nil
	}

	// Fast in-RAM path for small uploads (<= 4 MiB)
	if buf.parts == nil {
		buf.parts = make(map[int][]byte)
	}
	buf.parts[partIdx] = append([]byte(nil), data...)
	buf.totalBytes = newTotal
	buf.lastActiveAt = now
	appliedDelta = delta
	partFailed = false
	buf.mu.Unlock()
	return nil
}

func detectImageDims(data []byte) (int, int) {
	if len(data) == 0 {
		return 0, 0
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func detectImageDimsFromFile(path string) (int, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// validateMTProtoThumbBytes strictly enforces that uploaded thumbnails are valid JPEG, PNG, or WebP images
// within safe dimension bounds (R25-SRV-19).
func validateMTProtoThumbBytes(tb []byte) bool {
	if len(tb) == 0 {
		return false
	}
	if err := api.ValidateImageDimensions(tb); err != nil {
		return false
	}
	if len(tb) >= 12 && string(tb[:4]) == "RIFF" && string(tb[8:12]) == "WEBP" {
		return true
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(tb))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return false
	}
	return format == "jpeg" || format == "png"
}

func inputFileIDOf(in tg.InputFileClass) int64 {
	switch f := in.(type) {
	case *tg.InputFile:
		return f.ID
	case *tg.InputFileBig:
		return f.ID
	default:
		return 0
	}
}

func (g *Gateway) readUploadedFileBytes(uploaderUID string, in tg.InputFileClass, maxBytes int64) ([]byte, error) {
	return g.readUploadedFileBytesOpts(uploaderUID, in, maxBytes, false)
}

func (g *Gateway) readUploadedFileBytesOpts(uploaderUID string, in tg.InputFileClass, maxBytes int64, deferCleanup bool) ([]byte, error) {
	if in == nil {
		return nil, nil
	}
	var fileID int64
	var partsCount int
	switch f := in.(type) {
	case *tg.InputFile:
		fileID = f.ID
		partsCount = f.Parts
	case *tg.InputFileBig:
		fileID = f.ID
		partsCount = f.Parts
	default:
		return nil, errors.New("unsupported input file type")
	}
	key := uploadKey{UploaderUID: uploaderUID, FileID: fileID}
	g.uploadsMu.Lock()
	buf, ok := g.uploads[key]
	if !ok || buf == nil {
		g.uploadsMu.Unlock()
		return nil, fmt.Errorf("uploaded file not found (file_id=%d)", fileID)
	}
	buf.committing++
	g.uploadsMu.Unlock()

	committed := false
	defer func() {
		g.uploadsMu.Lock()
		buf.committing--
		if (buf.releasePending || (committed && !deferCleanup)) && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			g.evictUploadBufferLocked(key, buf)
		}
		g.uploadsMu.Unlock()
	}()

	buf.ioMu.RLock()
	defer buf.ioMu.RUnlock()
	buf.mu.Lock()
	defer buf.mu.Unlock()
	if partsCount <= 0 {
		if buf.spillFile != nil {
			partsCount = len(buf.partLocs)
		} else {
			partsCount = len(buf.parts)
		}
	}
	if partsCount <= 0 {
		return nil, errors.New("empty uploaded file")
	}
	var out bytes.Buffer
	for i := 0; i < partsCount; i++ {
		if buf.spillFile != nil {
			loc, exists := buf.partLocs[i]
			if !exists {
				return nil, fmt.Errorf("missing part %d", i)
			}
			if maxBytes > 0 && int64(out.Len()+loc.length) > maxBytes {
				return nil, errors.New("uploaded thumb too large")
			}
			chunk := make([]byte, loc.length)
			if _, err := buf.spillFile.ReadAt(chunk, loc.offset); err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			out.Write(chunk)
		} else {
			chunk, exists := buf.parts[i]
			if !exists {
				return nil, fmt.Errorf("missing part %d", i)
			}
			if maxBytes > 0 && int64(out.Len()+len(chunk)) > maxBytes {
				return nil, errors.New("uploaded thumb too large")
			}
			out.Write(chunk)
		}
	}
	committed = true
	return out.Bytes(), nil
}

func (g *Gateway) mediaDirPath() string {
	if g.cfg.MediaDir != "" {
		return g.cfg.MediaDir
	}
	return "./media"
}

func (g *Gateway) absMediaDirPath() (string, error) {
	if g.absMediaDir != "" {
		return g.absMediaDir, nil
	}
	return filepath.Abs(g.mediaDirPath())
}

func (g *Gateway) mediaVariantAbsPath(relKey string) (string, int64, bool) {
	relKey = strings.TrimSpace(relKey)
	if relKey == "" {
		return "", 0, false
	}
	absBase, err := g.absMediaDirPath()
	if err != nil {
		return "", 0, false
	}
	full := filepath.Join(absBase, filepath.FromSlash(relKey))
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", 0, false
	}
	if rel, relErr := filepath.Rel(absBase, absFull); relErr != nil || strings.HasPrefix(rel, "..") {
		return "", 0, false
	}
	if st, err := os.Stat(absFull); err == nil && !st.IsDir() && st.Size() > 0 {
		return absFull, st.Size(), true
	}
	return "", 0, false
}

func (g *Gateway) mediaThumbPathAndSize(mf *models.MediaFile) (string, int64, bool) {
	if mf == nil {
		return "", 0, false
	}
	var candidates []string
	if strings.TrimSpace(mf.PosterKey) != "" {
		candidates = append(candidates, mf.PosterKey)
	}
	if strings.TrimSpace(mf.ThumbKey) != "" {
		candidates = append(candidates, mf.ThumbKey)
	}
	if strings.TrimSpace(mf.FileID) != "" {
		candidates = append(candidates, mf.FileID+".thumb.jpg")
	}
	for _, relKey := range candidates {
		if absFull, sz, ok := g.mediaVariantAbsPath(relKey); ok {
			return absFull, sz, true
		}
	}
	return "", 0, false
}

func scaledThumbDims(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 320, 240
	}
	mw, mh := w, h
	if mw > 320 || mh > 320 {
		if mw >= mh {
			mh = maxInt(1, h*320/w)
			mw = 320
		} else {
			mw = maxInt(1, w*320/h)
			mh = 320
		}
	}
	return mw, mh
}

func (g *Gateway) buildThumbPhotoSizes(mf *models.MediaFile, w, h int) []tg.PhotoSizeClass {
	if mf == nil {
		return nil
	}
	_, sz, ok := g.mediaThumbPathAndSize(mf)
	if !ok || sz <= 0 {
		// 7-day local SSD eviction resilience: use true persisted derivative sizes from DB;
		// NEVER fabricate a fake 16384 size that would trigger Content-Length mismatch rejection.
		if strings.TrimSpace(mf.PosterKey) != "" {
			if mf.PosterSizeBytes > 0 {
				sz = mf.PosterSizeBytes
				ok = true
			}
		} else if strings.TrimSpace(mf.ThumbKey) != "" {
			if mf.ThumbSizeBytes > 0 {
				sz = mf.ThumbSizeBytes
				ok = true
			}
		}
	}
	if !ok || sz <= 0 {
		return nil
	}
	mw, mh := scaledThumbDims(w, h)
	return []tg.PhotoSizeClass{
		&tg.PhotoSize{Type: "m", W: mw, H: mh, Size: int(sz)},
	}
}

func (g *Gateway) commitInputFile(ctx context.Context, uploaderUID string, in tg.InputFileClass, kind, defaultMime string) (*models.MediaFile, int, int, error) {
	return g.commitInputFileWithThumbOpts(ctx, uploaderUID, in, nil, kind, defaultMime, false)
}

func (g *Gateway) commitInputFileWithThumb(ctx context.Context, uploaderUID string, in tg.InputFileClass, thumbIn tg.InputFileClass, kind, defaultMime string) (*models.MediaFile, int, int, error) {
	return g.commitInputFileWithThumbOpts(ctx, uploaderUID, in, thumbIn, kind, defaultMime, false)
}

func (g *Gateway) commitInputFileWithThumbOpts(ctx context.Context, uploaderUID string, in tg.InputFileClass, thumbIn tg.InputFileClass, kind, defaultMime string, skipDedup bool) (*models.MediaFile, int, int, error) {
	return g.commitInputFileWithPreCheck(ctx, uploaderUID, in, thumbIn, kind, defaultMime, skipDedup, nil)
}

func (g *Gateway) commitInputFileWithPreCheck(
	ctx context.Context,
	uploaderUID string,
	in tg.InputFileClass,
	thumbIn tg.InputFileClass,
	kind, defaultMime string,
	skipDedup bool,
	preCommitCheck func(headBytes []byte, directMF *models.MediaFile) error,
) (*models.MediaFile, int, int, error) {
	return g.commitInputFileWithPreCheckOpts(ctx, uploaderUID, in, thumbIn, kind, defaultMime, skipDedup, preCommitCheck, false)
}

func (g *Gateway) commitInputFileWithPreCheckOpts(
	ctx context.Context,
	uploaderUID string,
	in tg.InputFileClass,
	thumbIn tg.InputFileClass,
	kind, defaultMime string,
	skipDedup bool,
	preCommitCheck func(headBytes []byte, directMF *models.MediaFile) error,
	deferCleanup bool,
) (*models.MediaFile, int, int, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, 0, 0, errRequestCanceled
	}
	var fileID int64
	var partsCount int
	var fileName string

	switch f := in.(type) {
	case *tg.InputFile:
		fileID = f.ID
		partsCount = f.Parts
		fileName = f.Name
	case *tg.InputFileBig:
		fileID = f.ID
		partsCount = f.Parts
		fileName = f.Name
	default:
		return nil, 0, 0, errors.New("unsupported input file type")
	}

	// Round 20/22 Zero-Copy Direct-OSS Stub Bridge:
	// Peek without consuming so validation/send retries still hit, and strictly validate kind/MIME compatibility (P0-SRV-3/P1-SRV-5).
	if directMF := g.peekDirectUploadMedia(uploaderUID, fileID); directMF != nil {
		if !isDirectUploadCompatible(directMF, kind, defaultMime) {
			if kind == "image" || kind == "avatar" {
				return nil, 0, 0, tgerr.New(400, "PHOTO_INVALID")
			}
			return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
		}
		if err := g.checkTTLMediaReuseBlocked(ctx, directMF.FileID); err != nil {
			return nil, 0, 0, err
		}
		if preCommitCheck != nil {
			if err := preCommitCheck(nil, directMF); err != nil {
				return nil, 0, 0, err
			}
		}
		if skipDedup && (directMF.UploaderUID != uploaderUID || isPublicMTProtoMediaKind(directMF.Kind) || strings.EqualFold(directMF.Kind, "avatar") || strings.EqualFold(directMF.Kind, "story")) {
			return nil, 0, 0, tgerr.New(403, "MEDIA_INVALID")
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, 0, 0, errRequestCanceled
		}
		if !skipDedup && thumbIn != nil && !strings.EqualFold(kind, "voice") {
			releaseFlight, _, fErr := g.acquireDirectThumbFlight(ctx, uploadKey{UploaderUID: uploaderUID, FileID: fileID})
			if fErr != nil {
				return nil, 0, 0, fErr
			}
			defer releaseFlight()
			// Re-peek unconditionally after acquiring flight so any Call 1 that completed either while
			// we waited on directThumbInFlight OR while we were inside checkTTLMediaReuseBlocked / preCommitCheck
			// is immediately reflected on directMF; if the stub was hard-consumed or expired while waiting,
			// reject cleanly instead of bypassing hard-consume or inserting duplicate orphan rows (Iter3 P1-2).
			refreshed := g.peekDirectUploadMedia(uploaderUID, fileID)
			if refreshed == nil {
				if kind == "image" || kind == "avatar" {
					return nil, 0, 0, tgerr.New(400, "PHOTO_INVALID")
				}
				return nil, 0, 0, tgerr.New(400, "FILE_INVALID")
			}
			directMF = refreshed
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, 0, 0, errRequestCanceled
		}
		isolateDirectThumb := thumbIn != nil && (strings.EqualFold(kind, "file") || strings.EqualFold(kind, "sticker"))
		thumbFID := inputFileIDOf(thumbIn)
		isoKey := ""
		if !skipDedup && isolateDirectThumb && thumbFID != 0 {
			isoKey = fmt.Sprintf("%s:%d", strings.ToLower(strings.TrimSpace(kind)), thumbFID)
			if existingIso := g.peekIsolatedDirectUploadMedia(uploaderUID, fileID, isoKey); existingIso != nil {
				if !deferCleanup {
					g.releaseUploadBuffer(uploaderUID, thumbFID)
				}
				_ = g.idMap.FileID(existingIso.FileID)
				g.setMediaDims(existingIso.FileID, existingIso.Width, existingIso.Height)
				g.putMediaFileCache(existingIso)
				return existingIso, existingIso.Width, existingIso.Height, nil
			}
		}
		if skipDedup || isolateDirectThumb {
			// R27-Iter4 / R28-Iter9 (BreakI): Never bind a view-once (TTL) message OR a thumb-bearing
			// file/sticker onto a shared/deduped direct-upload file_id; allocate an isolated MediaFile
			// record with SHA256="" so burning or attaching ThumbKey never mutates or shadows the shared row.
			cloned := *directMF
			cloned.FileID = "m_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			cloned.SHA256 = ""
			if isolateDirectThumb {
				cloned.ThumbKey = ""
				cloned.ThumbSizeBytes = 0
			}
			cloned.CreatedAt = time.Now()
			if err := g.store.SaveMediaFile(ctx, &cloned); err != nil {
				return nil, 0, 0, err
			}
			if skipDedup && g.store != nil {
				_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+cloned.FileID, uploaderUID)
			}
			directMF = &cloned
		}
		if thumbIn != nil && !strings.EqualFold(kind, "voice") {
			isVideoDirect := strings.EqualFold(directMF.Kind, "video") || strings.EqualFold(directMF.Kind, "video_note") || strings.EqualFold(directMF.Kind, "roundvideo")
			needThumbAttach := directMF.ThumbKey == "" || (isVideoDirect && directMF.PosterKey == "")
			if !needThumbAttach {
				if !deferCleanup && thumbFID != 0 {
					g.releaseUploadBuffer(uploaderUID, thumbFID)
				}
			} else if tb, tErr := g.readUploadedFileBytesOpts(uploaderUID, thumbIn, 2<<20, true); tErr == nil {
				if validateMTProtoThumbBytes(tb) {
					mediaDir := g.mediaDirPath()
					if err := os.MkdirAll(mediaDir, 0o755); err == nil {
						prevThumbKey := directMF.ThumbKey
						prevPosterKey := directMF.PosterKey
						tKey := directMF.FileID + ".thumb.jpg"
						tKeyPath := filepath.Join(mediaDir, tKey)
						cleanupNewThumb := func() {
							if prevThumbKey != tKey && prevPosterKey != tKey {
								_ = os.Remove(tKeyPath)
							}
						}
						if ctx != nil && ctx.Err() != nil {
							return nil, 0, 0, errRequestCanceled
						}
						if wErr := os.WriteFile(tKeyPath, tb, 0o644); wErr == nil {
							changed := false
							if directMF.ThumbKey == "" {
								directMF.ThumbKey = tKey
								directMF.ThumbSizeBytes = int64(len(tb))
								changed = true
							}
							if directMF.PosterKey == "" && isVideoDirect {
								directMF.PosterKey = tKey
								directMF.PosterSizeBytes = int64(len(tb))
								changed = true
							}
							if changed {
								if ctx != nil && ctx.Err() != nil {
									cleanupNewThumb()
									return nil, 0, 0, errRequestCanceled
								}
								directMF.OSSSynced = false
								directMF.LocalEvicted = false
								if g.store != nil {
									if ossErr := g.store.MarkMediaOSSSynced(ctx, directMF.FileID, false); ossErr != nil {
										cleanupNewThumb()
										if ctx != nil && ctx.Err() != nil {
											return nil, 0, 0, errRequestCanceled
										}
										return nil, 0, 0, ossErr
									}
									if updErr := g.store.UpdateMediaFileMetadata(ctx, directMF); updErr != nil {
										cleanupNewThumb()
										if ctx != nil && ctx.Err() != nil {
											return nil, 0, 0, errRequestCanceled
										}
										return nil, 0, 0, updErr
									}
								}
								// Publish updated metadata immediately after DB write succeeds (BEFORE synchronous OSS upload)
								// so any concurrent reader observes ThumbKey/PosterKey/IsolatedByThumb immediately.
								if !skipDedup && !isolateDirectThumb {
									g.syncDirectUploadMediaMetadata(uploaderUID, fileID, directMF)
								}
								if isoKey != "" && directMF.ThumbKey != "" {
									g.storeIsolatedDirectUploadMedia(uploaderUID, fileID, isoKey, directMF)
								}
								if g.apiSrv != nil {
									g.apiSrv.SyncMediaFileToOSS(ctx, directMF)
								}
								if !skipDedup && !isolateDirectThumb {
									g.syncDirectUploadMediaMetadata(uploaderUID, fileID, directMF)
								}
							}
						}
					}
				}
				if !deferCleanup && thumbFID != 0 {
					g.releaseUploadBuffer(uploaderUID, thumbFID)
				}
			}
		}
		if isoKey != "" && directMF.ThumbKey != "" {
			g.storeIsolatedDirectUploadMedia(uploaderUID, fileID, isoKey, directMF)
		}
		// Defense-in-depth (Iter3 P2-1): before updating mediaMetaCache for shared direct uploads
		// (including thumb-less direct video calls), merge any fresher ThumbKey/PosterKey from the
		// live direct stub or mediaMetaCache so cache entries never regress to empty keys.
		if !skipDedup && !isolateDirectThumb && (directMF.ThumbKey == "" || directMF.PosterKey == "") {
			if refreshed := g.peekDirectUploadMedia(uploaderUID, fileID); refreshed != nil {
				mergeDirectThumbMeta(directMF, refreshed)
			}
		}
		_ = g.idMap.FileID(directMF.FileID)
		g.setMediaDims(directMF.FileID, directMF.Width, directMF.Height)
		if !skipDedup && !isolateDirectThumb {
			g.putMediaFileCachePreservingThumb(directMF)
		} else {
			g.putMediaFileCache(directMF)
		}
		return directMF, directMF.Width, directMF.Height, nil
	}

	key := uploadKey{UploaderUID: uploaderUID, FileID: fileID}

	// Acquire buffer reference WITHOUT deleting g.uploads[key] yet so network retries never lose parts on error!
	g.uploadsMu.Lock()
	buf, ok := g.uploads[key]
	if !ok || buf == nil {
		g.uploadsMu.Unlock()
		return nil, 0, 0, fmt.Errorf("uploaded file parts not found (file_id=%d)", fileID)
	}
	buf.committing++
	g.uploadsMu.Unlock()

	committed := false
	forceEvict := false
	defer func() {
		g.uploadsMu.Lock()
		buf.committing--
		shouldCleanup := forceEvict || buf.releasePending || (committed && !deferCleanup)
		if shouldCleanup && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			g.evictUploadBufferLocked(key, buf)
		}
		g.uploadsMu.Unlock()
	}()

	var isSpilled bool
	var canDirectRename bool
	var directSpillPath string
	var memParts [][]byte
	var diskLocs []uploadPartLoc
	var totalLen int64

	snapErr := func() error {
		buf.ioMu.RLock()
		defer buf.ioMu.RUnlock()
		buf.mu.Lock()
		defer buf.mu.Unlock()

		isSpilled = buf.spillFile != nil
		var actualParts int
		if isSpilled {
			actualParts = len(buf.partLocs)
		} else {
			actualParts = len(buf.parts)
		}
		if partsCount <= 0 || partsCount > maxUploadPartIndex+1 {
			return tgerr.New(400, "FILE_PARTS_INVALID")
		}
		if actualParts <= 0 {
			return tgerr.New(400, "FILE_PARTS_INVALID")
		}
		// Verify every part index exists BEFORE allocating slice so oversized partsCount > actualParts allocates zero memory.
		if isSpilled {
			for i := 0; i < partsCount; i++ {
				if _, exists := buf.partLocs[i]; !exists {
					return tgerr.New(400, fmt.Sprintf("FILE_PART_%d_MISSING", i))
				}
			}
			diskLocs = make([]uploadPartLoc, partsCount)
			for i := 0; i < partsCount; i++ {
				loc := buf.partLocs[i]
				diskLocs[i] = loc
				totalLen += int64(loc.length)
			}
			// SRV-3: MUST disable destructive os.Rename whenever deferCleanup == true so spilled >=4 MiB
			// buffers remain intact on disk if a later album item fails or the client disconnects mid-Phase-1.
			if !deferCleanup && buf.directLayout && !buf.irregularPart && buf.directPartSz > 0 && buf.spillPath != "" {
				contiguous := true
				var expectedOff int64
				for i := 0; i < partsCount; i++ {
					if diskLocs[i].offset != expectedOff {
						contiguous = false
						break
					}
					expectedOff += int64(diskLocs[i].length)
				}
				if contiguous && expectedOff == totalLen {
					canDirectRename = true
					directSpillPath = buf.spillPath
				}
			}
		} else {
			for i := 0; i < partsCount; i++ {
				if _, exists := buf.parts[i]; !exists {
					return tgerr.New(400, fmt.Sprintf("FILE_PART_%d_MISSING", i))
				}
			}
			memParts = make([][]byte, partsCount)
			for i := 0; i < partsCount; i++ {
				chunk := buf.parts[i]
				memParts[i] = chunk
				totalLen += int64(len(chunk))
			}
		}
		return nil
	}()
	if snapErr != nil {
		return nil, 0, 0, snapErr
	}

	if totalLen > g.maxUploadBytes(ctx) {
		return nil, 0, 0, tgerr.New(400, "FILE_TOO_BIG")
	}

	mediaDir := g.mediaDirPath()
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		return nil, 0, 0, err
	}

	// Optional client-uploaded thumbnail (e.g., JPEG/PNG/WebP preview for GIF or video; never voice)
	var uploadedThumbBytes []byte
	if thumbIn != nil && !strings.EqualFold(kind, "voice") {
		if tb, tErr := g.readUploadedFileBytesOpts(uploaderUID, thumbIn, 2<<20, deferCleanup); tErr == nil && validateMTProtoThumbBytes(tb) {
			uploadedThumbBytes = tb
		}
	}

	canReuseExisting := func(existing *models.MediaFile) bool {
		if skipDedup || existing == nil || strings.EqualFold(kind, "voice") || !strings.EqualFold(existing.Kind, kind) {
			return false
		}
		// P1-SRV-6: Strictly restrict MTProto SHA-256 deduplication to the same uploader account
		// so cross-user uploads never leak private filenames or overwrite another user's thumbnail.
		if existing.UploaderUID != uploaderUID {
			return false
		}
		// R28-Iter9 (BreakI): Refuse SHA-256 deduplication symmetrically in BOTH directions whenever
		// a file/sticker upload carries a client thumbnail OR the existing row carries a ThumbKey —
		// prevents retroactive in-place ThumbKey injection into clean group files/stickers and silent thumb overwrite.
		if (strings.EqualFold(kind, "file") || strings.EqualFold(kind, "sticker")) &&
			(thumbIn != nil || len(uploadedThumbBytes) > 0 || strings.TrimSpace(existing.ThumbKey) != "") {
			return false
		}
		// R27-Iter4: Never deduplicate onto an active or burned view-once (TTL) media file.
		if g.checkTTLMediaReuseBlocked(ctx, existing.FileID) != nil {
			return false
		}
		if _, err := os.Stat(filepath.Join(mediaDir, filepath.FromSlash(existing.StorageKey))); err != nil {
			return false
		}
		return true
	}

	saveThumbForFile := func(goFileID string, thumbBytes []byte) string {
		if !validateMTProtoThumbBytes(thumbBytes) {
			return ""
		}
		tKey := goFileID + ".thumb.jpg"
		tAbs := filepath.Join(mediaDir, tKey)
		if err := os.WriteFile(tAbs, thumbBytes, 0o644); err == nil {
			return tKey
		}
		return ""
	}

	// Stream assembled data to a staging file while computing SHA-256 & sniffing the header (O(1) RAM for large files).
	var assembled []byte
	var headBytes []byte
	var stagingPath string
	hasher := sha256.New()

	if isSpilled {
		var shaHex string
		var w, h int
		cleanupStage := false

		if canDirectRename {
			// Zero-copy fast path: parts were written lock-free directly at [partIdx*512KB] in spillFile.
			// Stream-hash once without copying a single byte to a second staging file!
			hashErr := func() error {
				buf.ioMu.RLock()
				defer buf.ioMu.RUnlock()
				buf.mu.Lock()
				sf := buf.spillFile
				buf.mu.Unlock()
				if sf == nil {
					return errors.New("spill file closed")
				}
				sr := io.NewSectionReader(sf, 0, totalLen)
				copyBuf := make([]byte, 256*1024)
				if totalLen > 0 {
					headLen := totalLen
					if headLen > 512 {
						headLen = 512
					}
					hb := make([]byte, headLen)
					if _, err := io.ReadFull(sr, hb); err != nil {
						return err
					}
					headBytes = hb
					_, _ = hasher.Write(hb)
				}
				if _, err := io.CopyBuffer(hasher, sr, copyBuf); err != nil {
					return err
				}
				return nil
			}()
			if hashErr != nil {
				return nil, 0, 0, hashErr
			}
			shaHex = hex.EncodeToString(hasher.Sum(nil))
			if kind == "image" || kind == "avatar" || kind == "sticker" || kind == "file" || kind == "gif" {
				w, h = detectImageDimsFromFile(directSpillPath)
			}
		} else {
			stageFile, err := os.CreateTemp(mediaDir, ".fdb-stage-*.tmp")
			if err != nil {
				return nil, 0, 0, err
			}
			stagingPath = stageFile.Name()
			cleanupStage = true
			defer func() {
				if cleanupStage && stagingPath != "" {
					_ = os.Remove(stagingPath)
				}
			}()

			copyErr := func() error {
				buf.ioMu.RLock()
				defer buf.ioMu.RUnlock()
				buf.mu.Lock()
				sf := buf.spillFile
				buf.mu.Unlock()
				if sf == nil {
					return errors.New("spill file closed")
				}
				copyBuf := make([]byte, 256*1024)
				mw := io.MultiWriter(stageFile, hasher)
				for _, loc := range diskLocs {
					if loc.length == 0 {
						continue
					}
					sr := io.NewSectionReader(sf, loc.offset, int64(loc.length))
					if len(headBytes) < 512 {
						need := 512 - len(headBytes)
						if loc.length < need {
							need = loc.length
						}
						hb := make([]byte, need)
						if _, err := io.ReadFull(sr, hb); err != nil {
							return err
						}
						headBytes = append(headBytes, hb...)
						if _, err := mw.Write(hb); err != nil {
							return err
						}
					}
					if _, err := io.CopyBuffer(mw, sr, copyBuf); err != nil {
						return err
					}
				}
				return nil
			}()
			if copyErr != nil {
				_ = stageFile.Close()
				return nil, 0, 0, copyErr
			}
			if err := stageFile.Close(); err != nil {
				return nil, 0, 0, err
			}
			shaHex = hex.EncodeToString(hasher.Sum(nil))
			if kind == "image" || kind == "avatar" || kind == "sticker" || kind == "file" || kind == "gif" {
				w, h = detectImageDimsFromFile(stagingPath)
			}
		}

		if kind == "gif" && !isAllowedGIFUploadBytes(headBytes, defaultMime) {
			return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
		}
		if kind == "sticker" && !isAllowedStickerUploadBytes(headBytes) {
			return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
		}
		if (kind == "video" || kind == "video_note" || kind == "roundvideo") && !isAllowedVideoUploadBytes(headBytes) {
			return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
		}
		if strings.EqualFold(kind, "voice") && !isAllowedVoiceUploadBytes(headBytes) {
			return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
		}
		if preCommitCheck != nil {
			if err := preCommitCheck(headBytes, nil); err != nil {
				return nil, 0, 0, err
			}
		}

		// SHA-256 deduplication hit — strictly skipped for voice and view-once (skipDedup) so every voice/TTL message gets a fresh file_id!
		if !skipDedup && !strings.EqualFold(kind, "voice") {
			if existing, err := g.store.GetMediaFileBySHA256(ctx, shaHex); err == nil && canReuseExisting(existing) {
				if len(uploadedThumbBytes) > 0 && existing.ThumbKey == "" {
					if tk := saveThumbForFile(existing.FileID, uploadedThumbBytes); tk != "" {
						existing.ThumbKey = tk
						existing.ThumbSizeBytes = int64(len(uploadedThumbBytes))
						existing.OSSSynced = false
						existing.LocalEvicted = false
						_ = g.store.MarkMediaOSSSynced(ctx, existing.FileID, false)
						_ = g.store.UpdateMediaFileMetadata(ctx, existing)
					}
				}
				if w <= 0 || h <= 0 {
					w, h = existing.Width, existing.Height
				}
				if !existing.OSSSynced && g.apiSrv != nil {
					g.apiSrv.SyncMediaFileToOSS(ctx, existing)
				}
				g.setMediaDims(existing.FileID, w, h)
				g.putMediaFileCache(existing)
				_ = g.idMap.FileID(existing.FileID)
				committed = true
				return existing, w, h, nil
			}
		}

		if ctx != nil && ctx.Err() != nil {
			return nil, 0, 0, errRequestCanceled
		}
		finalName, mimeType, ext := normalizeCommittedMediaMeta(kind, defaultMime, api.SanitizeFilename(fileName), headBytes)
		finalName = api.SanitizeFilename(finalName)
		goFileID := "m_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		relKey := goFileID + ext
		fullPath := filepath.Join(mediaDir, relKey)

		origFullPath := fullPath
		origSpillPath := ""
		if canDirectRename {
			// Atomically truncate, close, and rename direct-layout spill file straight to final m_<uuid><ext> (ZERO 2nd disk write!).
			renameErr := func() error {
				buf.ioMu.Lock()
				defer buf.ioMu.Unlock()
				buf.mu.Lock()
				sf := buf.spillFile
				srcPath := buf.spillPath
				buf.spillFile = nil
				buf.mu.Unlock()
				if sf != nil {
					_ = sf.Truncate(totalLen)
					if err := sf.Close(); err != nil {
						return err
					}
				}
				if srcPath == "" {
					return errors.New("direct spill path missing")
				}
				origSpillPath = srcPath
				_ = os.Chmod(srcPath, 0o644)
				if err := os.Rename(srcPath, fullPath); err != nil {
					// Fallback copy if cross-device EXDEV
					inF, oErr := os.Open(srcPath)
					if oErr != nil {
						return err
					}
					outF, cErr := os.OpenFile(fullPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
					if cErr != nil {
						_ = inF.Close()
						return cErr
					}
					_, cpErr := io.Copy(outF, io.LimitReader(inF, totalLen))
					_ = inF.Close()
					clErr := outF.Close()
					if cpErr != nil {
						_ = os.Remove(fullPath)
						return cpErr
					}
					if clErr != nil {
						_ = os.Remove(fullPath)
						return clErr
					}
					_ = os.Remove(srcPath)
				}
				buf.mu.Lock()
				buf.spillPath = ""
				buf.mu.Unlock()
				return nil
			}()
			if renameErr != nil {
				// Restore spill file handle if still on disk so retry works; otherwise free upload quota cleanly.
				restored := false
				if origSpillPath != "" {
					if reopened, oErr := os.OpenFile(origSpillPath, os.O_RDWR, 0o600); oErr == nil {
						buf.ioMu.Lock()
						buf.mu.Lock()
						buf.spillFile = reopened
						buf.spillPath = origSpillPath
						buf.mu.Unlock()
						buf.ioMu.Unlock()
						restored = true
					}
				}
				if !restored {
					forceEvict = true
				}
				return nil, 0, 0, renameErr
			}
		} else {
			if err := os.Chmod(stagingPath, 0o644); err != nil {
				_ = err
			}
			if err := os.Rename(stagingPath, fullPath); err != nil {
				return nil, 0, 0, err
			}
			cleanupStage = false
		}

		sizeBytes := totalLen
		var thumbKey, previewKey, posterKey, thumbDataURI string
		var durationMS int
		var fastStartReady bool

		isVideoAvatar := kind == "avatar" && (strings.HasPrefix(strings.ToLower(mimeType), "video/") || ext == ".mp4" || ext == ".mov" || ext == ".webm")
		isImageMime := strings.HasPrefix(strings.ToLower(mimeType), "image/") && !strings.EqualFold(mimeType, "image/svg+xml")
		isRasterKind := kind == "gif" || ((kind == "image" || kind == "photo" || kind == "avatar") && !isVideoAvatar)
		if (isImageMime || isRasterKind || (kind == "sticker" && !isVideoAvatar)) && !strings.EqualFold(mimeType, "image/svg+xml") {
			if dimErr := api.ValidateImageFileDimensions(fullPath); errors.Is(dimErr, api.ErrImageTooLarge) ||
				((isImageMime || isRasterKind) && errors.Is(dimErr, api.ErrImageInvalidHeader)) {
				_ = os.Remove(fullPath)
				forceEvict = true
				return nil, 0, 0, tgerr.New(400, "IMAGE_PROCESS_FAILED")
			}
		}

		if kind == "gif" && totalLen <= 32<<20 {
			if rawBytes, rErr := os.ReadFile(fullPath); rErr == nil {
				if res, tErr := api.TranscodeGIFToMP4AndThumb(rawBytes, ext); tErr == nil && res != nil {
					if res.IsMP4 && len(res.MP4Bytes) > 0 {
						mp4Key := goFileID + ".mp4"
						mp4Path := filepath.Join(mediaDir, mp4Key)
						if wErr := os.WriteFile(mp4Path, res.MP4Bytes, 0o644); wErr == nil {
							if mp4Path != fullPath {
								_ = os.Remove(fullPath)
							}
							relKey = mp4Key
							fullPath = mp4Path
							mimeType = "video/mp4"
							sizeBytes = int64(len(res.MP4Bytes))
							fastStartReady = true
							if finalName == "" || strings.HasSuffix(strings.ToLower(finalName), ".gif") {
								finalName = "animation.mp4"
							}
						}
					}
					if len(uploadedThumbBytes) == 0 && len(res.ThumbJPEG) > 0 {
						uploadedThumbBytes = res.ThumbJPEG
					}
					if res.Width > 0 && res.Height > 0 {
						w, h = res.Width, res.Height
					}
					if res.DurationSec > 0 {
						durationMS = int(res.DurationSec * 1000)
					}
				}
			}
		}
		needsAsyncVideo := false
		if kind == "gif" {
			// already handled above
		} else if (kind == "image" || kind == "avatar") && !isVideoAvatar {
			if tk, pk, uri, pw, ph, ok := api.GenerateImagePyramid(fullPath, mediaDir, goFileID); ok {
				thumbKey = tk
				previewKey = pk
				thumbDataURI = uri
				if pw > 0 && ph > 0 {
					w, h = pw, ph
				}
			}
		} else if kind == "video" || kind == "video_note" || kind == "roundvideo" || isVideoAvatar {
			hasClientPoster := len(uploadedThumbBytes) > 0
			if vRes, asyncNeeded := api.ProcessUploadedVideoFast(ctx, mediaDir, goFileID, relKey, fullPath, finalName, hasClientPoster); vRes != nil {
				if !isVideoAvatar {
					needsAsyncVideo = asyncNeeded
				}
				if vRes.StorageKey != "" {
					relKey = vRes.StorageKey
				}
				if vRes.AbsPath != "" {
					fullPath = vRes.AbsPath
				}
				if vRes.MimeType != "" {
					mimeType = vRes.MimeType
				}
				if vRes.SizeBytes > 0 {
					sizeBytes = vRes.SizeBytes
				}
				if vRes.SHA256 != "" {
					shaHex = vRes.SHA256
				}
				if vRes.PosterKey != "" {
					posterKey = vRes.PosterKey
				}
				if vRes.ThumbDataURI != "" {
					thumbDataURI = vRes.ThumbDataURI
				}
				if vRes.Width > 0 && vRes.Height > 0 {
					w, h = vRes.Width, vRes.Height
				}
				if vRes.DurationMS > 0 {
					durationMS = vRes.DurationMS
				}
				fastStartReady = vRes.FastStartReady
			}
		} else if strings.EqualFold(kind, "voice") {
			if oggKey, oggAbs, oggMime, oggSize, oggSHA, ok := api.TranscodeVoiceToOgg(ctx, mediaDir, goFileID, fullPath, mimeType, finalName); ok {
				if oggAbs != "" && oggAbs != fullPath {
					_ = os.Remove(fullPath)
				}
				relKey = oggKey
				fullPath = oggAbs
				mimeType = oggMime
				sizeBytes = oggSize
				shaHex = oggSHA
			}
			if durationMS <= 0 {
				if probed := api.ProbeAudioDurationMS(fullPath); probed > 0 {
					durationMS = probed
				}
			}
		}
		if len(uploadedThumbBytes) > 0 && thumbKey == "" {
			thumbKey = saveThumbForFile(goFileID, uploadedThumbBytes)
		}

		storedSHA := shaHex
		if skipDedup || ((strings.EqualFold(kind, "file") || strings.EqualFold(kind, "sticker")) && thumbKey != "") {
			// R27-Iter4 / R28-Iter9 (BreakI): Omit SHA-256 dedup indexing for view-once (TTL) uploads AND
			// thumb-bearing file/sticker uploads so they never shadow clean uploads across MTProto/REST/Direct-OSS.
			storedSHA = ""
		}
		mf := &models.MediaFile{
			FileID:         goFileID,
			UploaderUID:    uploaderUID,
			Kind:           kind,
			FileName:       finalName,
			MimeType:       mimeType,
			SizeBytes:      sizeBytes,
			SHA256:         storedSHA,
			StorageKey:     relKey,
			ThumbKey:       thumbKey,
			PreviewKey:     previewKey,
			PosterKey:      posterKey,
			ThumbDataURI:   thumbDataURI,
			Width:          w,
			Height:         h,
			DurationMS:     durationMS,
			FastStartReady: fastStartReady,
			CreatedAt:      time.Now(),
		}
		api.PopulateMediaDerivativeSizes(mediaDir, mf)
		var saveErr error
		if ctx != nil && ctx.Err() != nil {
			saveErr = errRequestCanceled
		} else {
			saveErr = g.store.SaveMediaFile(ctx, mf)
		}
		if saveErr != nil {
			// P1-SRV-5: On DB failure or cancellation after canDirectRename, attempt to roll back the spill file so retries
			// still have all parts intact; if rollback is not possible, mark forceEvict=true to avoid quota leak!
			if canDirectRename {
				restored := false
				if origSpillPath != "" && fullPath == origFullPath {
					if rErr := os.Rename(fullPath, origSpillPath); rErr == nil {
						if reopened, oErr := os.OpenFile(origSpillPath, os.O_RDWR, 0o600); oErr == nil {
							buf.ioMu.Lock()
							buf.mu.Lock()
							buf.spillFile = reopened
							buf.spillPath = origSpillPath
							buf.mu.Unlock()
							buf.ioMu.Unlock()
							restored = true
						} else {
							_ = os.Remove(origSpillPath)
						}
					}
				}
				if !restored {
					_ = os.Remove(fullPath)
					forceEvict = true
				}
			} else {
				_ = os.Remove(fullPath)
			}
			return nil, 0, 0, saveErr
		}
		if skipDedup && g.store != nil {
			_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+mf.FileID, uploaderUID)
		}
		g.setMediaDims(mf.FileID, w, h)
		g.putMediaFileCache(mf)
		_ = g.idMap.FileID(mf.FileID)
		if g.apiSrv != nil {
			g.apiSrv.SyncMediaFileToOSS(ctx, mf)
		}
		if needsAsyncVideo {
			api.EnqueueVideoPostProcess(api.VideoPostProcessJob{
				FileID:      mf.FileID,
				MediaDir:    mediaDir,
				BlobBaseRel: goFileID,
				StorageKey:  relKey,
				AbsPath:     fullPath,
				OrigName:    finalName,
				Store:       g.store,
				OnUpdated: func(updated *models.MediaFile) {
					if updated != nil {
						g.setMediaDims(updated.FileID, updated.Width, updated.Height)
						g.putMediaFileCache(updated)
						if g.apiSrv != nil {
							g.apiSrv.SyncMediaFileToOSS(context.Background(), updated)
						}
					}
				},
			})
		}
		committed = true
		return mf, w, h, nil
	}

	// Fast in-RAM path for files <= 4 MB (avatars, photos, voice notes, stickers, GIFs, small docs)
	assembled = make([]byte, 0, totalLen)
	for _, chunk := range memParts {
		assembled = append(assembled, chunk...)
	}
	if len(assembled) > 512 {
		headBytes = assembled[:512]
	} else {
		headBytes = assembled
	}

	var w, h int
	if kind != "voice" {
		w, h = detectImageDims(assembled)
	}
	sum := sha256.Sum256(assembled)
	shaHex := hex.EncodeToString(sum[:])

	if kind == "gif" && !isAllowedGIFUploadBytes(assembled, defaultMime) {
		return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
	}
	if kind == "sticker" && !isAllowedStickerUploadBytes(headBytes) {
		return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
	}
	if (kind == "video" || kind == "video_note" || kind == "roundvideo") && !isAllowedVideoUploadBytes(headBytes) {
		return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
	}
	if strings.EqualFold(kind, "voice") && !isAllowedVoiceUploadBytes(headBytes) {
		return nil, 0, 0, tgerr.New(400, "MEDIA_INVALID")
	}
	if preCommitCheck != nil {
		if err := preCommitCheck(headBytes, nil); err != nil {
			return nil, 0, 0, err
		}
	}

	// Reuse existing file on SHA-256 deduplication hit — strictly skipped for voice and view-once (skipDedup) so every voice/TTL message gets a fresh file_id!
	if !skipDedup && !strings.EqualFold(kind, "voice") {
		if existing, err := g.store.GetMediaFileBySHA256(ctx, shaHex); err == nil && canReuseExisting(existing) {
			if len(uploadedThumbBytes) > 0 && existing.ThumbKey == "" {
				if tk := saveThumbForFile(existing.FileID, uploadedThumbBytes); tk != "" {
					existing.ThumbKey = tk
					existing.ThumbSizeBytes = int64(len(uploadedThumbBytes))
					existing.OSSSynced = false
					existing.LocalEvicted = false
					_ = g.store.MarkMediaOSSSynced(ctx, existing.FileID, false)
					_ = g.store.UpdateMediaFileMetadata(ctx, existing)
				}
			}
			if w <= 0 || h <= 0 {
				w, h = existing.Width, existing.Height
			}
			if !existing.OSSSynced && g.apiSrv != nil {
				g.apiSrv.SyncMediaFileToOSS(ctx, existing)
			}
			_ = g.idMap.FileID(existing.FileID)
			g.setMediaDims(existing.FileID, w, h)
			g.putMediaFileCache(existing)
			committed = true
			return existing, w, h, nil
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return nil, 0, 0, errRequestCanceled
	}
	finalName, mimeType, ext := normalizeCommittedMediaMeta(kind, defaultMime, api.SanitizeFilename(fileName), headBytes)
	finalName = api.SanitizeFilename(finalName)
	goFileID := "m_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	var thumbKey, previewKey, posterKey, thumbDataURI string
	var durationMS int
	var fastStartReady bool

	isVideoAvatar := kind == "avatar" && (strings.HasPrefix(strings.ToLower(mimeType), "video/") || ext == ".mp4" || ext == ".mov" || ext == ".webm")
	isImageMime := strings.HasPrefix(strings.ToLower(mimeType), "image/") && !strings.EqualFold(mimeType, "image/svg+xml")
	isRasterKind := kind == "gif" || ((kind == "image" || kind == "photo" || kind == "avatar") && !isVideoAvatar)
	if (isImageMime || isRasterKind || (kind == "sticker" && !isVideoAvatar)) && !strings.EqualFold(mimeType, "image/svg+xml") {
		if dimErr := api.ValidateImageDimensions(assembled); errors.Is(dimErr, api.ErrImageTooLarge) ||
			((isImageMime || isRasterKind) && errors.Is(dimErr, api.ErrImageInvalidHeader)) {
			return nil, 0, 0, tgerr.New(400, "IMAGE_PROCESS_FAILED")
		}
	}

	if kind == "gif" {
		if res, tErr := api.TranscodeGIFToMP4AndThumb(assembled, ext); tErr == nil && res != nil {
			if res.IsMP4 && len(res.MP4Bytes) > 0 {
				assembled = res.MP4Bytes
				mimeType = "video/mp4"
				ext = ".mp4"
				fastStartReady = true
				if finalName == "" || strings.HasSuffix(strings.ToLower(finalName), ".gif") {
					finalName = "animation.mp4"
				}
			}
			if len(uploadedThumbBytes) == 0 && len(res.ThumbJPEG) > 0 {
				uploadedThumbBytes = res.ThumbJPEG
			}
			if res.Width > 0 && res.Height > 0 {
				w, h = res.Width, res.Height
			}
			if res.DurationSec > 0 {
				durationMS = int(res.DurationSec * 1000)
			}
		}
	}

	relKey := goFileID + ext
	fullPath := filepath.Join(mediaDir, relKey)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return nil, 0, 0, err
	}
	if err := os.WriteFile(fullPath, assembled, 0o644); err != nil {
		return nil, 0, 0, err
	}
	sizeBytes := int64(len(assembled))
	needsAsyncVideo := false
	if (kind == "image" || kind == "avatar") && !isVideoAvatar {
		if tk, pk, uri, pw, ph, ok := api.GenerateImagePyramid(fullPath, mediaDir, goFileID); ok {
			thumbKey = tk
			previewKey = pk
			thumbDataURI = uri
			if pw > 0 && ph > 0 {
				w, h = pw, ph
			}
		}
	} else if kind == "video" || kind == "video_note" || kind == "roundvideo" || isVideoAvatar {
		hasClientPoster := len(uploadedThumbBytes) > 0
		if vRes, asyncNeeded := api.ProcessUploadedVideoFast(ctx, mediaDir, goFileID, relKey, fullPath, finalName, hasClientPoster); vRes != nil {
			if !isVideoAvatar {
				needsAsyncVideo = asyncNeeded
			}
			if vRes.StorageKey != "" {
				relKey = vRes.StorageKey
			}
			if vRes.AbsPath != "" {
				fullPath = vRes.AbsPath
			}
			if vRes.MimeType != "" {
				mimeType = vRes.MimeType
			}
			if vRes.SizeBytes > 0 {
				sizeBytes = vRes.SizeBytes
			}
			if vRes.SHA256 != "" {
				shaHex = vRes.SHA256
			}
			if vRes.PosterKey != "" {
				posterKey = vRes.PosterKey
			}
			if vRes.ThumbDataURI != "" {
				thumbDataURI = vRes.ThumbDataURI
			}
			if vRes.Width > 0 && vRes.Height > 0 {
				w, h = vRes.Width, vRes.Height
			}
			if vRes.DurationMS > 0 {
				durationMS = vRes.DurationMS
			}
			fastStartReady = vRes.FastStartReady
		}
	} else if strings.EqualFold(kind, "voice") {
		if oggKey, oggAbs, oggMime, oggSize, oggSHA, ok := api.TranscodeVoiceToOgg(ctx, mediaDir, goFileID, fullPath, mimeType, finalName); ok {
			if oggAbs != "" && oggAbs != fullPath {
				_ = os.Remove(fullPath)
			}
			relKey = oggKey
			fullPath = oggAbs
			mimeType = oggMime
			sizeBytes = oggSize
			shaHex = oggSHA
		}
		if durationMS <= 0 {
			if probed := api.ProbeAudioDurationMS(fullPath); probed > 0 {
				durationMS = probed
			}
		}
	}
	if len(uploadedThumbBytes) > 0 && thumbKey == "" {
		thumbKey = saveThumbForFile(goFileID, uploadedThumbBytes)
	}

	storedSHA := shaHex
	if skipDedup || ((strings.EqualFold(kind, "file") || strings.EqualFold(kind, "sticker")) && thumbKey != "") {
		// R27-Iter4 / R28-Iter9 (BreakI): Omit SHA-256 dedup indexing for view-once (TTL) uploads AND
		// thumb-bearing file/sticker uploads so they never shadow clean uploads across MTProto/REST/Direct-OSS.
		storedSHA = ""
	}
	mf := &models.MediaFile{
		FileID:         goFileID,
		UploaderUID:    uploaderUID,
		Kind:           kind,
		FileName:       finalName,
		MimeType:       mimeType,
		SizeBytes:      sizeBytes,
		SHA256:         storedSHA,
		StorageKey:     relKey,
		ThumbKey:       thumbKey,
		PreviewKey:     previewKey,
		PosterKey:      posterKey,
		ThumbDataURI:   thumbDataURI,
		Width:          w,
		Height:         h,
		DurationMS:     durationMS,
		FastStartReady: fastStartReady,
		CreatedAt:      time.Now(),
	}
	api.PopulateMediaDerivativeSizes(mediaDir, mf)
	if ctx != nil && ctx.Err() != nil {
		_ = os.Remove(fullPath)
		return nil, 0, 0, errRequestCanceled
	}
	if err := g.store.SaveMediaFile(ctx, mf); err != nil {
		_ = os.Remove(fullPath)
		return nil, 0, 0, err
	}
	if skipDedup && g.store != nil {
		_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+mf.FileID, uploaderUID)
	}
	_ = g.idMap.FileID(mf.FileID)
	g.setMediaDims(mf.FileID, w, h)
	g.putMediaFileCache(mf)
	if g.apiSrv != nil {
		g.apiSrv.SyncMediaFileToOSS(ctx, mf)
	}
	if needsAsyncVideo {
		api.EnqueueVideoPostProcess(api.VideoPostProcessJob{
			FileID:      mf.FileID,
			MediaDir:    mediaDir,
			BlobBaseRel: goFileID,
			StorageKey:  relKey,
			AbsPath:     fullPath,
			OrigName:    finalName,
			Store:       g.store,
			OnUpdated: func(updated *models.MediaFile) {
				if updated != nil {
					g.setMediaDims(updated.FileID, updated.Width, updated.Height)
					g.putMediaFileCache(updated)
					if g.apiSrv != nil {
						g.apiSrv.SyncMediaFileToOSS(context.Background(), updated)
					}
				}
			},
		})
	}
	committed = true
	return mf, w, h, nil
}

// canonicalMagicMIME derives the authoritative canonical MIME type directly from headBytes
// magic headers regardless of client-declared MIME (e.g. application/x-binary or
// application/octet-stream) so persisted MediaFile.MimeType is always trustworthy.
func canonicalMagicMIME(headBytes []byte) string {
	if len(headBytes) == 0 {
		return ""
	}
	if len(headBytes) >= 6 && (string(headBytes[:6]) == "GIF87a" || string(headBytes[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(headBytes) >= 4 &&
		((headBytes[0] == 'I' && headBytes[1] == 'I' && headBytes[2] == 0x2a && headBytes[3] == 0x00) ||
			(headBytes[0] == 'M' && headBytes[1] == 'M' && headBytes[2] == 0x00 && headBytes[3] == 0x2a)) {
		return "image/tiff"
	}
	if (len(headBytes) >= 12 && bytes.Equal(headBytes[:12], []byte{0x00, 0x00, 0x00, 0x0c, 'j', 'P', ' ', ' ', 0x0d, 0x0a, 0x87, 0x0a})) ||
		(len(headBytes) >= 4 && headBytes[0] == 0xff && headBytes[1] == 0x4f && headBytes[2] == 0xff && headBytes[3] == 0x51) {
		return "image/jp2"
	}
	if isImageISOBMFF(headBytes) {
		switch string(headBytes[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "jp2 ", "jpx ":
			return "image/jp2"
		default:
			return "image/heic"
		}
	}
	if isAllowedVideoISOBMFF(headBytes) {
		if string(headBytes[8:12]) == "qt  " {
			return "video/quicktime"
		}
		return "video/mp4"
	}
	if len(headBytes) >= 4 && headBytes[0] == 0x1a && headBytes[1] == 0x45 && headBytes[2] == 0xdf && headBytes[3] == 0xa3 {
		return "video/webm"
	}
	if len(headBytes) >= 12 && string(headBytes[0:4]) == "RIFF" && string(headBytes[8:12]) == "AVI " {
		return "video/x-msvideo"
	}
	if len(headBytes) >= 4 && headBytes[0] == 'F' && headBytes[1] == 'L' && headBytes[2] == 'V' && headBytes[3] == 0x01 {
		return "video/x-flv"
	}
	if len(headBytes) >= 4 && headBytes[0] == 0x00 && headBytes[1] == 0x00 && headBytes[2] == 0x01 && (headBytes[3] == 0xba || headBytes[3] == 0xb3) {
		return "video/mpeg"
	}
	if isValidMPEGTSHeader(headBytes) {
		return "video/mp2t"
	}
	trimmed := bytes.TrimPrefix(headBytes, []byte{0xef, 0xbb, 0xbf})
	trimmedLower := strings.ToLower(strings.TrimSpace(string(trimmed)))
	if strings.HasPrefix(trimmedLower, "<svg") ||
		((strings.HasPrefix(trimmedLower, "<?xml") || strings.HasPrefix(trimmedLower, "<!doctype") || strings.HasPrefix(trimmedLower, "<!--")) &&
			strings.Contains(trimmedLower, "<svg")) {
		return "image/svg+xml"
	}
	sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(headBytes)))
	if semi := strings.IndexByte(sniffed, ';'); semi >= 0 {
		sniffed = strings.TrimSpace(sniffed[:semi])
	}
	if strings.HasPrefix(sniffed, "image/") || strings.HasPrefix(sniffed, "video/") {
		return sniffed
	}
	return ""
}

// normalizeCommittedMediaMeta enforces safe MIME types and extensions.
// For voice messages, ALWAYS force audio/ogg + .ogg and never allow iOS's hardcoded "file.jpg" to poison MIME!
// For non-voice files, ALWAYS derive canonical image/video/gif MIME from magic bytes FIRST regardless of
// client-declared MIME (such as application/x-binary or application/octet-stream).
func normalizeCommittedMediaMeta(kind, defaultMime, fileName string, headBytes []byte) (finalName, mimeType, ext string) {
	finalName = strings.TrimSpace(fileName)
	if kind == "voice" {
		if finalName == "" || !strings.HasSuffix(strings.ToLower(finalName), ".ogg") {
			finalName = "voice.ogg"
		}
		return finalName, "audio/ogg", ".ogg"
	}

	if finalName == "" {
		switch kind {
		case "image", "avatar":
			finalName = "photo.jpg"
		case "gif":
			finalName = "animation.mp4"
		case "video", "video_note", "roundvideo":
			finalName = "video.mp4"
		default:
			finalName = "file.bin"
		}
	}
	if magicMIME := canonicalMagicMIME(headBytes); magicMIME != "" {
		mimeType = magicMIME
	} else {
		mimeType = strings.TrimSpace(defaultMime)
		if mimeType == "" || mimeType == "application/octet-stream" || mimeType == "application/x-binary" {
			if e := filepath.Ext(finalName); e != "" {
				if detected := mime.TypeByExtension(e); detected != "" {
					mimeType = detected
				}
			}
		}
		if mimeType == "" || mimeType == "application/octet-stream" {
			if len(headBytes) > 0 {
				mimeType = http.DetectContentType(headBytes)
			} else {
				mimeType = "application/octet-stream"
			}
		}
	}
	finalName = api.NormalizeMediaFileNameForMIME(finalName, mimeType)
	ext = api.SanitizeMediaExt(finalName, mimeType)
	if ext == "" {
		ext = filepath.Ext(finalName)
		if len(ext) > 12 {
			ext = ""
		}
	}
	if ext == "" {
		switch {
		case strings.Contains(mimeType, "mp4"):
			ext = ".mp4"
		case strings.HasPrefix(mimeType, "image/"):
			switch {
			case strings.Contains(mimeType, "png"):
				ext = ".png"
			case strings.Contains(mimeType, "gif"):
				ext = ".gif"
			case strings.Contains(mimeType, "webp"):
				ext = ".webp"
			default:
				ext = ".jpg"
			}
		}
	}
	return finalName, mimeType, ext
}

// isAllowedVideoISOBMFF strictly validates an ISO BMFF ftyp box header (box size 12..512 and
// explicit video/MP4/MOV major brand), rejecting still-image brands (avif/avis/heic/heix/hevc/hevx/
// mif1/msf1/jp2 /jpx /crx ), audio-only brands (M4A /M4B ), and arbitrary ftypXXXX prefixes.
func isAllowedVideoISOBMFF(data []byte) bool {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return false
	}
	boxSize := binary.BigEndian.Uint32(data[0:4])
	if boxSize < 12 || boxSize > 512 {
		return false
	}
	switch string(data[8:12]) {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8",
		"mp41", "mp42", "avc1", "M4V ", "qt  ",
		"3gp4", "3gp5", "3gp6", "3gp7", "3gp8", "3gp9",
		"3g2a", "3g2b", "3g2c",
		"dash", "msdh", "msix", "msnv", "mp71", "f4v ", "mmp4", "cmfc", "hev1", "hvc1", "av01":
		return true
	default:
		return false
	}
}

func isImageISOBMFF(data []byte) bool {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return false
	}
	boxSize := binary.BigEndian.Uint32(data[0:4])
	if boxSize < 12 || boxSize > 512 {
		return false
	}
	switch string(data[8:12]) {
	case "avif", "avis", "heic", "heix", "hevc", "hevx", "mif1", "msf1", "jp2 ", "jpx ":
		return true
	default:
		return false
	}
}

// isAllowedGIFUploadBytes enforces an explicit container-magic allowlist and MIME-vs-magic
// consistency when kind == "gif" so attackers cannot smuggle static HEIC/AVIF/PNG/JPEG/TIFF/SVG
// photos, M4A/OggS audio, PDFs, ELF binaries, or arbitrary ftypXXXX payloads as GIF animations.
func isAllowedGIFUploadBytes(data []byte, clientMime string) bool {
	isGIFMagic := len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	mimeLower := strings.ToLower(strings.TrimSpace(clientMime))
	if semi := strings.IndexByte(mimeLower, ';'); semi >= 0 {
		mimeLower = strings.TrimSpace(mimeLower[:semi])
	}
	if mimeLower == "image/gif" {
		return isGIFMagic
	}
	if mimeLower != "" && !strings.HasPrefix(mimeLower, "video/") {
		return false
	}
	if isGIFMagic {
		return true
	}
	if isAllowedVideoISOBMFF(data) {
		return true
	}
	// WebM / Matroska EBML header
	if len(data) >= 4 && data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3 {
		return true
	}
	return false
}

// isAllowedStickerUploadBytes strictly limits kind == "sticker" uploads to PNG, WebP,
// WebM video sticker, or gzip-compressed Lottie .tgs containers, rejecting PDF/ELF/HEIC/MP4.
func isAllowedStickerUploadBytes(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	// PNG (\x89PNG\r\n\x1a\n)
	if len(data) >= 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' &&
		data[4] == 0x0d && data[5] == 0x0a && data[6] == 0x1a && data[7] == 0x0a {
		return true
	}
	// WebP (RIFF....WEBP)
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return true
	}
	// WebM / Matroska EBML header
	if data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3 {
		return true
	}
	// Gzip-compressed .tgs Lottie sticker
	if data[0] == 0x1f && data[1] == 0x8b {
		return true
	}
	return false
}

// isValidMPEGTSHeader strictly validates 3 consecutive 188-byte MPEG-TS binary sync packets
// (offsets 0, 188, 376 with TEI==0 and non-zero AFC) while rejecting GIF and plain ASCII/UTF-8 text.
func isValidMPEGTSHeader(data []byte) bool {
	if len(data) < 380 {
		return false
	}
	if data[0] != 0x47 || data[188] != 0x47 || data[376] != 0x47 {
		return false
	}
	if string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a" {
		return false
	}
	for _, off := range [3]int{0, 188, 376} {
		if (data[off+1]&0x80) != 0 || (data[off+3]&0x30) == 0 {
			return false
		}
	}
	limit := 380
	for i := 0; i < limit; {
		b := data[i]
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			return true
		}
		if b < 0x80 {
			i++
			continue
		}
		r, size := utf8.DecodeRune(data[i:limit])
		if r == utf8.RuneError && size == 1 {
			if limit-i < 4 && !utf8.FullRune(data[i:limit]) {
				break
			}
			return true
		}
		i += size
	}
	return false
}

// isAllowedVideoUploadBytes strictly limits kind == "video" / "video_note" uploads to
// valid video container headers (ISO BMFF video brands, WebM/Matroska EBML, AVI, FLV,
// MPEG-PS/elementary, or strict 3-packet binary MPEG-TS), rejecting PNG/PDF/ELF/HEIC/OggS/ASCII text.
func isAllowedVideoUploadBytes(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	if isAllowedVideoISOBMFF(data) {
		return true
	}
	// WebM / Matroska EBML header
	if data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3 {
		return true
	}
	// AVI (RIFF....AVI )
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "AVI " {
		return true
	}
	// FLV (FLV\x01)
	if data[0] == 'F' && data[1] == 'L' && data[2] == 'V' && data[3] == 0x01 {
		return true
	}
	// MPEG-PS / MPEG-1/2 elementary video (\x00\x00\x01\xba or \x00\x00\x01\xb3)
	if data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && (data[3] == 0xba || data[3] == 0xb3) {
		return true
	}
	// Strict 3-packet binary MPEG-TS (never matching GIF or plain ASCII/UTF-8 text)
	if isValidMPEGTSHeader(data) {
		return true
	}
	return false
}

// isAllowedVoiceUploadBytes strictly limits kind == "voice" uploads to genuine audio container
// headers (Ogg, WebM/EBML, WAV, FLAC, MP3/ID3/MPEG sync, AAC ADTS, audio-only M4A/M4B ISOBMFF,
// AMR/AMR-WB, CoreAudio CAF), rejecting PNG/JPEG/GIF/WebP/PDF/ELF/ZIP/HTML/plain-text & video MP4.
func isAllowedVoiceUploadBytes(data []byte) bool {
	if len(data) < 2 {
		return false
	}
	// Ogg (Opus / Vorbis)
	if len(data) >= 4 && string(data[0:4]) == "OggS" {
		return true
	}
	// WebM / Matroska EBML header
	if len(data) >= 4 && data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3 {
		return true
	}
	// WAV (RIFF....WAVE)
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return true
	}
	// FLAC
	if len(data) >= 4 && string(data[0:4]) == "fLaC" {
		return true
	}
	// MP3 ID3 tag
	if len(data) >= 3 && string(data[0:3]) == "ID3" {
		return true
	}
	// MPEG audio frame sync (MP1/MP2/MP3) or AAC ADTS frame sync
	if data[0] == 0xff && (data[1]&0xe0) == 0xe0 && (data[1]&0x18) != 0x08 && (data[1]&0x06) != 0x00 {
		return true
	}
	if data[0] == 0xff && (data[1]&0xf6) == 0xf0 {
		return true
	}
	// Audio-only ISO BMFF (M4A / M4B ONLY — never video mp41/mp42/isom/qt  )
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		boxSize := binary.BigEndian.Uint32(data[0:4])
		if boxSize >= 12 && boxSize <= 512 {
			switch string(data[8:12]) {
			case "M4A ", "M4B ":
				return true
			}
		}
	}
	// AMR / AMR-WB
	if (len(data) >= 6 && string(data[:6]) == "#!AMR\n") || (len(data) >= 9 && string(data[:9]) == "#!AMR-WB\n") {
		return true
	}
	// CoreAudio CAF
	if len(data) >= 4 && string(data[0:4]) == "caff" {
		return true
	}
	return false
}

// detectUploadedMediaCategory ALWAYS inspects headBytes magic, fileName extension, and clientMime
// regardless of client-declared MIME (such as application/x-binary or application/octet-stream).
// Magic bytes take precedence over declared extension/MIME so real PNG/MP4/SVG/JP2/HEIC bytes
// cannot masquerade under a spoofed filename or MIME type.
func detectUploadedMediaCategory(headBytes []byte, fileName, clientMime string) string {
	if len(headBytes) > 0 {
		sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(headBytes)))
		if semi := strings.IndexByte(sniffed, ';'); semi >= 0 {
			sniffed = strings.TrimSpace(sniffed[:semi])
		}
		isTIFF := len(headBytes) >= 4 &&
			((headBytes[0] == 'I' && headBytes[1] == 'I' && headBytes[2] == 0x2a && headBytes[3] == 0x00) ||
				(headBytes[0] == 'M' && headBytes[1] == 'M' && headBytes[2] == 0x00 && headBytes[3] == 0x2a))
		isJP2 := (len(headBytes) >= 12 &&
			bytes.Equal(headBytes[:12], []byte{0x00, 0x00, 0x00, 0x0c, 'j', 'P', ' ', ' ', 0x0d, 0x0a, 0x87, 0x0a})) ||
			(len(headBytes) >= 4 && headBytes[0] == 0xff && headBytes[1] == 0x4f && headBytes[2] == 0xff && headBytes[3] == 0x51)
		trimmed := bytes.TrimPrefix(headBytes, []byte{0xef, 0xbb, 0xbf})
		trimmedLower := strings.ToLower(strings.TrimSpace(string(trimmed)))
		isSVG := strings.HasPrefix(trimmedLower, "<svg") ||
			((strings.HasPrefix(trimmedLower, "<?xml") || strings.HasPrefix(trimmedLower, "<!doctype") || strings.HasPrefix(trimmedLower, "<!--")) &&
				strings.Contains(trimmedLower, "<svg"))

		if (strings.HasPrefix(sniffed, "image/") && sniffed != "image/gif") || isTIFF || isJP2 || isSVG || isImageISOBMFF(headBytes) {
			return "image"
		}
		isEBML := len(headBytes) >= 4 && headBytes[0] == 0x1a && headBytes[1] == 0x45 && headBytes[2] == 0xdf && headBytes[3] == 0xa3
		isAVI := len(headBytes) >= 12 && string(headBytes[0:4]) == "RIFF" && string(headBytes[8:12]) == "AVI "
		isFLV := len(headBytes) >= 4 && headBytes[0] == 'F' && headBytes[1] == 'L' && headBytes[2] == 'V' && headBytes[3] == 0x01
		isMPEG := len(headBytes) >= 4 && headBytes[0] == 0x00 && headBytes[1] == 0x00 && headBytes[2] == 0x01 && (headBytes[3] == 0xba || headBytes[3] == 0xb3)
		if strings.HasPrefix(sniffed, "video/") || isAllowedVideoISOBMFF(headBytes) || isEBML || isAVI || isFLV || isMPEG || isValidMPEGTSHeader(headBytes) {
			return "video"
		}
		if len(headBytes) >= 6 && (string(headBytes[:6]) == "GIF87a" || string(headBytes[:6]) == "GIF89a") {
			return "gif"
		}
	}

	mimeLower := strings.ToLower(strings.TrimSpace(clientMime))
	if semi := strings.IndexByte(mimeLower, ';'); semi >= 0 {
		mimeLower = strings.TrimSpace(mimeLower[:semi])
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))
	if mimeLower == "image/gif" || ext == ".gif" {
		return "gif"
	}
	if strings.HasPrefix(mimeLower, "image/") {
		return "image"
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp", ".bmp", ".heic", ".heif", ".avif", ".tif", ".tiff", ".svg", ".jp2", ".j2k", ".jpx", ".ico":
		return "image"
	}
	if strings.HasPrefix(mimeLower, "video/") {
		return "video"
	}
	switch ext {
	case ".mp4", ".mov", ".m4v", ".webm", ".mkv", ".avi", ".3gp", ".3g2", ".flv", ".f4v", ".ts", ".mpeg", ".mpg", ".ogv":
		return "video"
	}
	return ""
}

func (g *Gateway) buildFileUploadPreCommitCheck(
	ctx context.Context,
	me *models.User,
	rp *resolvedPeer,
	kind string,
	media *tg.InputMediaUploadedDocument,
) func(headBytes []byte, directMF *models.MediaFile) error {
	if kind != "file" || media == nil {
		return nil
	}
	var names []string
	switch f := media.File.(type) {
	case *tg.InputFile:
		if strings.TrimSpace(f.Name) != "" {
			names = append(names, f.Name)
		}
	case *tg.InputFileBig:
		if strings.TrimSpace(f.Name) != "" {
			names = append(names, f.Name)
		}
	}
	for _, attr := range media.Attributes {
		if fn, ok := attr.(*tg.DocumentAttributeFilename); ok && strings.TrimSpace(fn.FileName) != "" {
			names = append(names, fn.FileName)
		}
	}
	if len(names) == 0 {
		names = []string{""}
	}
	checkCat := func(cat string) error {
		switch cat {
		case "gif":
			if !g.isFeatureAllowed(ctx, me, "allow_stickers_and_gif") {
				return tgerr.New(403, "CHAT_SEND_GIFS_FORBIDDEN")
			}
			if rp != nil {
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "gif", false); err != nil {
					return err
				}
			}
		case "image":
			if !g.isFeatureAllowed(ctx, me, "allow_send_image") {
				return tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if !g.isFeatureAllowed(ctx, me, "allow_send_original_image") {
				return tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
			if rp != nil {
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "image", false); err != nil {
					return err
				}
			}
		case "video":
			if !g.isFeatureAllowed(ctx, me, "allow_send_video") {
				return tgerr.New(403, "CHAT_SEND_VIDEOS_FORBIDDEN")
			}
			if rp != nil {
				if err := g.checkGroupGranularMediaAllowed(ctx, me, rp, "video", false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return func(headBytes []byte, directMF *models.MediaFile) error {
		if directMF != nil {
			dk := strings.ToLower(strings.TrimSpace(directMF.Kind))
			if dk == "video" {
				if err := checkCat("video"); err != nil {
					return err
				}
			} else if dk == "image" || dk == "photo" || dk == "avatar" {
				if err := checkCat("image"); err != nil {
					return err
				}
			}
			if dk != "gif" && strings.TrimSpace(directMF.ThumbKey) != "" {
				if err := checkCat("image"); err != nil {
					return err
				}
			}
			if err := checkCat(detectUploadedMediaCategory(nil, directMF.FileName, directMF.MimeType)); err != nil {
				return err
			}
		}
		for _, name := range names {
			if err := checkCat(detectUploadedMediaCategory(headBytes, name, media.MimeType)); err != nil {
				return err
			}
		}
		return nil
	}
}

// isGIFUploadedDocument detects GIF / explicit animated document uploads across Desktop, Android, and iOS
// (image/gif MIME, or video/* with DocumentAttributeAnimated/.gif — excluding stickers/voice/round videos
// and ordinary muted videos carrying NosoundVideo without DocumentAttributeAnimated, SRV-5).
func isGIFUploadedDocument(media *tg.InputMediaUploadedDocument) bool {
	if media == nil || media.ForceFile {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(media.MimeType))
	if mt == "application/x-tgsticker" {
		return false
	}
	hasAnimated := false
	hasGifExt := false
	for _, attr := range media.Attributes {
		switch a := attr.(type) {
		case *tg.DocumentAttributeSticker:
			return false
		case *tg.DocumentAttributeAudio:
			if a.Voice {
				return false
			}
		case *tg.DocumentAttributeVideo:
			if a.RoundMessage {
				return false
			}
		case *tg.DocumentAttributeAnimated:
			hasAnimated = true
		case *tg.DocumentAttributeFilename:
			if strings.EqualFold(filepath.Ext(strings.TrimSpace(a.FileName)), ".gif") {
				hasGifExt = true
			}
		}
	}
	if !hasGifExt {
		switch f := media.File.(type) {
		case *tg.InputFile:
			hasGifExt = strings.EqualFold(filepath.Ext(strings.TrimSpace(f.Name)), ".gif")
		case *tg.InputFileBig:
			hasGifExt = strings.EqualFold(filepath.Ext(strings.TrimSpace(f.Name)), ".gif")
		}
	}
	if mt == "image/gif" {
		return true
	}
	if strings.HasPrefix(mt, "video/") {
		return hasAnimated || hasGifExt
	}
	return false
}

func isImageUploadedDocument(media *tg.InputMediaUploadedDocument) bool {
	if media == nil || isGIFUploadedDocument(media) {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(media.MimeType))
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = strings.TrimSpace(mt[:semi])
	}
	if strings.HasPrefix(mt, "image/") && mt != "image/gif" {
		return true
	}
	for _, attr := range media.Attributes {
		switch attr.(type) {
		case *tg.DocumentAttributeAudio, *tg.DocumentAttributeVideo, *tg.DocumentAttributeSticker:
			return false
		}
	}
	if mt != "" && mt != "application/octet-stream" {
		return false
	}
	checkName := func(name string) bool {
		switch strings.ToLower(filepath.Ext(strings.TrimSpace(name))) {
		case ".jpg", ".jpeg", ".png", ".webp", ".bmp", ".heic", ".heif", ".tif", ".tiff", ".avif":
			return true
		}
		return false
	}
	for _, attr := range media.Attributes {
		if fn, ok := attr.(*tg.DocumentAttributeFilename); ok && checkName(fn.FileName) {
			return true
		}
	}
	switch f := media.File.(type) {
	case *tg.InputFile:
		return checkName(f.Name)
	case *tg.InputFileBig:
		return checkName(f.Name)
	}
	return false
}

// handleUploadMedia handles messages.uploadMedia#14967978 (required for official Telegram Desktop
// multi-photo albums / sendMultiMedia and pre-uploaded media references).
func (g *Gateway) handleUploadMedia(r *reqCtx, me *models.User, req *tg.MessagesUploadMediaRequest) (bin.Encoder, bool, error) {
	if r.ctx != nil && r.ctx.Err() != nil {
		return nil, true, errRequestCanceled
	}
	dcID := g.sessionDC(r)
	switch media := req.Media.(type) {
	case *tg.InputMediaUploadedPhoto:
		if err := g.checkMediaAllowed(r.ctx, me, "image"); err != nil {
			return nil, true, err
		}
		ttl, hasTTL := media.GetTTLSeconds()
		isTTL := hasTTL && ttl > 0
		if isTTL && !g.isFeatureAllowed(r.ctx, me, "allow_auto_delete") {
			return nil, true, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(r.ctx, me.UID, media.File, nil, "image", "image/jpeg", isTTL, nil, true)
		if err != nil {
			if errors.Is(err, errRequestCanceled) || (r.ctx != nil && r.ctx.Err() != nil) {
				return nil, true, errRequestCanceled
			}
			log.Printf("[mtproto] handleUploadMedia photo commitInputFile failed uid=%s err=%v", me.UID, err)
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return nil, true, rpcErr
			}
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		commitCtx, commitCancel := detachedCommitContext(r.ctx)
		defer commitCancel()
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(commitCtx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		g.releaseUploadedInputMedia(me.UID, req.Media)
		// SRV-3: Clamp direct-upload stub TTL to 60s idempotency window (instead of immediate hard delete)
		// so retried messages.uploadMedia calls on the same mtproto_file_id succeed cleanly.
		g.shortenDirectUploadMediaTTL(me.UID, inputFileIDOf(media.File), ossBackedUploadIdempotencyTTL)
		pid := g.idMap.FileIDNotEqual(mf.FileID, inputFileIDOf(media.File))
		builtPhoto := g.buildPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID)
		if isTTL && builtPhoto != nil {
			builtPhoto.FileReference = []byte("fdb-ttl")
		}
		mPhoto := &tg.MessageMediaPhoto{
			Photo: builtPhoto,
		}
		if isTTL {
			mPhoto.SetTTLSeconds(ttl)
		}
		return mPhoto, true, nil

	case *tg.InputMediaUploadedDocument:
		kind := "file"
		isSticker := false
		roundMessage := false
		isVoice := false
		isVideo := false
		isGIF := !media.ForceFile && isGIFUploadedDocument(media)
		if !media.ForceFile {
			if strings.EqualFold(strings.TrimSpace(media.MimeType), "application/x-tgsticker") {
				isSticker = true
			}
			for _, attr := range media.Attributes {
				switch a := attr.(type) {
				case *tg.DocumentAttributeSticker:
					isSticker = true
				case *tg.DocumentAttributeAudio:
					if a.Voice {
						isVoice = true
					}
				case *tg.DocumentAttributeVideo:
					isVideo = true
					if a.RoundMessage {
						roundMessage = true
					}
				}
			}
			if isSticker {
				// R28-Iter9 (BreakJ): Strict sticker precedence regardless of attribute order.
				kind = "sticker"
				roundMessage = false
				isGIF = false
				isVoice = false
			} else if roundMessage {
				kind = "video_note"
				isGIF = false
				isVoice = false
			} else if isGIF {
				kind = "gif"
				isVoice = false
			} else if isVoice {
				kind = "voice"
			} else if isVideo {
				kind = "video"
			}
		}
		if kind == "file" && isImageUploadedDocument(media) {
			if !g.isFeatureAllowed(r.ctx, me, "allow_send_image") {
				return nil, true, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
			}
			if !g.isFeatureAllowed(r.ctx, me, "allow_send_original_image") {
				return nil, true, tgerr.New(403, "CHAT_SEND_MEDIA_FORBIDDEN")
			}
		}
		if err := g.checkMediaAllowed(r.ctx, me, kind); err != nil {
			return nil, true, err
		}
		if roundMessage && !g.isFeatureAllowed(r.ctx, me, "allow_video_notes") {
			return nil, true, tgerr.New(403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")
		}
		ttl, hasTTL := media.GetTTLSeconds()
		isTTL := hasTTL && ttl > 0
		if isTTL && !g.isFeatureAllowed(r.ctx, me, "allow_auto_delete") {
			return nil, true, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		if isTTL && (isPublicMTProtoMediaKind(kind) || strings.EqualFold(kind, "avatar") || strings.EqualFold(kind, "story")) {
			return nil, true, tgerr.New(403, "MEDIA_INVALID")
		}
		thumbIn, _ := media.GetThumb()
		if thumbIn != nil {
			switch kind {
			case "voice":
				if !g.isFeatureAllowed(r.ctx, me, "allow_send_image") || !g.isFeatureAllowed(r.ctx, me, "allow_send_original_image") {
					return nil, true, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
				// Voice notes never carry downloadable image thumbnails.
				thumbIn = nil
			case "file", "sticker":
				if !g.isFeatureAllowed(r.ctx, me, "allow_send_image") || !g.isFeatureAllowed(r.ctx, me, "allow_send_original_image") {
					return nil, true, tgerr.New(403, "CHAT_SEND_PHOTOS_FORBIDDEN")
				}
			}
		}
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		mf, w, h, err := g.commitInputFileWithPreCheckOpts(r.ctx, me.UID, media.File, thumbIn, kind, media.MimeType, isTTL, g.buildFileUploadPreCommitCheck(r.ctx, me, nil, kind, media), true)
		if err != nil {
			if errors.Is(err, errRequestCanceled) || (r.ctx != nil && r.ctx.Err() != nil) {
				return nil, true, errRequestCanceled
			}
			log.Printf("[mtproto] handleUploadMedia doc commitInputFile failed uid=%s kind=%s mime=%s err=%v", me.UID, kind, media.MimeType, err)
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return nil, true, rpcErr
			}
			return nil, true, tgerr.New(400, "FILE_INVALID")
		}
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, true, errRequestCanceled
		}
		commitCtx, commitCancel := detachedCommitContext(r.ctx)
		defer commitCancel()
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(commitCtx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		g.releaseUploadedInputMedia(me.UID, req.Media)
		// SRV-3: Clamp direct-upload stub TTL to 60s idempotency window (instead of immediate hard delete)
		// so retried messages.uploadMedia calls on the same mtproto_file_id succeed cleanly.
		g.shortenDirectUploadMediaTTL(me.UID, inputFileIDOf(media.File), ossBackedUploadIdempotencyTTL)
		// Strictly guarantee returned docID != client's uploaded InputFile.ID so tdesktop clears uploadingData!
		did := g.idMap.FileIDNotEqual(mf.FileID, inputFileIDOf(media.File))
		var attrs []tg.DocumentAttributeClass
		if kind == "gif" {
			gw, gh := w, h
			if gw <= 0 || gh <= 0 {
				gw, gh = 320, 240
			}
			dur := float64(mf.DurationMS) / 1000.0
			if dur <= 0 {
				dur = 2
			}
			fn := mf.FileName
			if strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
				if fn == "" || strings.HasSuffix(strings.ToLower(fn), ".gif") {
					fn = "animation.mp4"
				}
				attrs = []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: fn},
					&tg.DocumentAttributeVideo{W: gw, H: gh, Duration: dur, SupportsStreaming: mf != nil && mf.FastStartReady},
					&tg.DocumentAttributeAnimated{},
				}
			} else {
				if fn == "" {
					fn = "animation.gif"
				}
				attrs = []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: fn},
					&tg.DocumentAttributeImageSize{W: gw, H: gh},
					&tg.DocumentAttributeAnimated{},
				}
			}
		} else {
			attrs = make([]tg.DocumentAttributeClass, 0, len(media.Attributes)+2)
			hasFilename := false
			for _, a := range media.Attributes {
				if _, ok := a.(*tg.DocumentAttributeFilename); ok {
					hasFilename = true
					if kind == "voice" {
						attrs = append(attrs, &tg.DocumentAttributeFilename{FileName: "voice.ogg"})
						continue
					}
				}
				if aa, ok := a.(*tg.DocumentAttributeAudio); ok && aa.Duration <= 0 && mf.DurationMS > 0 {
					cp := *aa
					cp.Duration = (mf.DurationMS + 500) / 1000
					if cp.Duration <= 0 {
						cp.Duration = 1
					}
					attrs = append(attrs, &cp)
					continue
				}
				if av, ok := a.(*tg.DocumentAttributeVideo); ok {
					cp := *av
					cp.SupportsStreaming = mf != nil && mf.FastStartReady
					if mf != nil && mf.Width > 0 && mf.Height > 0 {
						cp.W = mf.Width
						cp.H = mf.Height
					}
					if mf != nil && mf.DurationMS > 0 && cp.Duration <= 0 {
						cp.Duration = float64(mf.DurationMS) / 1000.0
					}
					attrs = append(attrs, &cp)
					continue
				}
				attrs = append(attrs, a)
			}
			if !hasFilename {
				fn := mf.FileName
				if kind == "voice" {
					fn = "voice.ogg"
				}
				attrs = append(attrs, &tg.DocumentAttributeFilename{FileName: fn})
			}
			if w > 0 && h > 0 && strings.HasPrefix(mf.MimeType, "image/") {
				attrs = append(attrs, &tg.DocumentAttributeImageSize{W: w, H: h})
			}
		}
		fileRef := g.buildCDNFileReference(mf.FileID, "raw")
		if isTTL {
			fileRef = []byte("fdb-ttl")
		}
		doc := &tg.Document{
			ID:            did,
			AccessHash:    g.idMap.AccessHash("doc", did),
			FileReference: fileRef,
			Date:          int(mf.CreatedAt.Unix()),
			MimeType:      mf.MimeType,
			Size:          mf.SizeBytes,
			DCID:          dcID,
			Attributes:    attrs,
		}
		if strings.EqualFold(mf.MimeType, "application/x-tgsticker") && len(defaultStickerVectorThumb) > 0 {
			doc.SetThumbs([]tg.PhotoSizeClass{&tg.PhotoPathSize{Type: "j", Bytes: append([]byte(nil), defaultStickerVectorThumb...)}})
		} else if thumbs := g.buildThumbPhotoSizes(mf, w, h); len(thumbs) > 0 {
			doc.SetThumbs(thumbs)
		}
		mDoc := &tg.MessageMediaDocument{Document: doc}
		if kind == "voice" {
			mDoc.SetVoice(true)
		}
		if isTTL {
			mDoc.SetTTLSeconds(ttl)
		}
		return mDoc, true, nil

	case *tg.InputMediaPhoto:
		if ttl, hasTTL := media.GetTTLSeconds(); hasTTL && ttl > 0 {
			return nil, true, tgerr.New(400, "MEDIA_TTL_INVALID")
		}
		ip, ok := media.ID.(*tg.InputPhoto)
		if !ok {
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
		mf, authErr := g.authorizeExistingMediaReuse(r.ctx, me, "photo", ip.ID, ip.AccessHash, true)
		if authErr != nil {
			return nil, true, authErr
		}
		w, h := g.getMediaDims(mf.FileID)
		return &tg.MessageMediaPhoto{
			Photo: g.buildPhotoForDC(ip.ID, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID),
		}, true, nil

	case *tg.InputMediaDocument:
		if ttl, hasTTL := media.GetTTLSeconds(); hasTTL && ttl > 0 {
			return nil, true, tgerr.New(400, "MEDIA_TTL_INVALID")
		}
		idoc, ok := media.ID.(*tg.InputDocument)
		if !ok {
			return nil, true, tgerr.New(400, "DOCUMENT_INVALID")
		}
		if doc, ok := g.lookupAnyStickerDocument(r.ctx, me.UID, idoc.ID, dcID); ok {
			return &tg.MessageMediaDocument{Document: doc}, true, nil
		}
		mf, authErr := g.authorizeExistingMediaReuse(r.ctx, me, "doc", idoc.ID, idoc.AccessHash, true)
		if authErr != nil {
			return nil, true, authErr
		}
		doc := &tg.Document{
			ID:            idoc.ID,
			AccessHash:    g.idMap.AccessHash("doc", idoc.ID),
			FileReference: g.buildCDNFileReference(mf.FileID, "raw"),
			Date:          int(mf.CreatedAt.Unix()),
			MimeType:      mf.MimeType,
			Size:          mf.SizeBytes,
			DCID:          dcID,
			Attributes:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: mf.FileName}},
		}
		if thumbs := g.buildThumbPhotoSizes(mf, mf.Width, mf.Height); len(thumbs) > 0 {
			doc.SetThumbs(thumbs)
		}
		return &tg.MessageMediaDocument{Document: doc}, true, nil

	default:
		return nil, true, tgerr.New(400, "MEDIA_INVALID")
	}
}

// checkTTLMediaReuseBlocked rejects reusing any burned or active view-once (TTL) media file
// across messages, stories, profile photos, or saved GIFs (P0-SRV-1 / R27-Iter3).
func (g *Gateway) checkTTLMediaReuseBlocked(ctx context.Context, goFileID string) error {
	goFileID = strings.TrimSpace(goFileID)
	if g == nil || g.store == nil || goFileID == "" {
		return nil
	}
	if burned, bErr := g.store.IsTTLMediaBurned(ctx, goFileID); bErr != nil {
		return tgerr.New(500, "INTERNAL")
	} else if burned {
		return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	}
	if ownerUID, kvErr := g.store.GetSystemKV(ctx, "ttl_media_file:"+goFileID); kvErr != nil {
		if !errors.Is(kvErr, store.ErrNotFound) {
			return tgerr.New(500, "INTERNAL")
		}
	} else if strings.TrimSpace(ownerUID) != "" {
		return tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
	}
	return nil
}

// authorizeExistingMediaReuse verifies AccessHash, caller access (uploader/admin/CanUserAccessMediaFile),
// and optional source protect_content/noforwards restrictions before allowing an existing tgFileID
// to be reused in uploadMedia, sendMedia, sendMultiMedia, or saveGif (P0-SRV-1).
func (g *Gateway) authorizeExistingMediaReuse(
	ctx context.Context,
	me *models.User,
	hashKind string,
	tgFileID int64,
	accessHash int64,
	checkNoForwards bool,
) (*models.MediaFile, error) {
	invalidCode := "DOCUMENT_INVALID"
	if hashKind == "photo" {
		invalidCode = "PHOTO_INVALID"
	}
	if me == nil || me.UID == "" {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	if tgFileID <= 0 || accessHash != g.idMap.AccessHash(hashKind, tgFileID) {
		return nil, tgerr.New(400, invalidCode)
	}
	goFileID := g.idMap.ResolveGoFileID(tgFileID)
	if goFileID == "" {
		return nil, tgerr.New(400, invalidCode)
	}
	mf, err := g.store.GetMediaFile(ctx, goFileID)
	if err != nil || mf == nil {
		return nil, tgerr.New(400, invalidCode)
	}
	if err := g.checkTTLMediaReuseBlocked(ctx, goFileID); err != nil {
		return nil, err
	}
	isAdmin := models.IsAdminRole(me.Role)
	isUploader := mf.UploaderUID != "" && mf.UploaderUID == me.UID
	if !isUploader && !isAdmin {
		canAccess, cErr := g.store.CanUserAccessMediaFile(ctx, me.UID, goFileID)
		if cErr != nil || !canAccess {
			return nil, tgerr.New(403, "CHAT_FORBIDDEN")
		}
	}
	if checkNoForwards {
		settings, sErr := g.store.GetSettings(ctx)
		if sErr != nil {
			return nil, tgerr.New(500, "INTERNAL")
		}
		adminBypass := isAdmin && settings.AdminBypassFlags
		if !adminBypass {
			if settings.Features.GlobalProtectContent && !isUploader {
				return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
			protected, pErr := g.store.IsMediaFileProtectedForUser(ctx, me.UID, goFileID)
			if pErr != nil {
				return nil, tgerr.New(500, "INTERNAL")
			}
			if protected {
				return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
		}
	}
	return mf, nil
}

func sliceUploadBytes(raw []byte, offset int64, limit int) []byte {
	if offset < 0 {
		offset = 0
	}
	if int(offset) >= len(raw) {
		return nil
	}
	if limit <= 0 || limit > 1024*1024 {
		limit = 512 * 1024
	}
	end := int(offset) + limit
	if end > len(raw) {
		end = len(raw)
	}
	return raw[offset:end]
}

func isPublicMTProtoMediaKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "sticker", "wallpaper", "miniapp", "brand", "branding", "webpage_thumb":
		return true
	default:
		return false
	}
}

func (g *Gateway) serveUploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
	return g.serveUploadGetFileForViewerWithTakeout(ctx, nil, 0, req)
}

func (g *Gateway) serveUploadGetFileForViewer(ctx context.Context, viewerUID string, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
	var viewer *models.User
	if viewerUID != "" && g.store != nil {
		viewer, _ = g.store.GetUserByUID(ctx, viewerUID)
	}
	return g.serveUploadGetFileForViewerWithTakeout(ctx, viewer, 0, req)
}

func (g *Gateway) serveUploadGetFileForViewerWithTakeout(ctx context.Context, viewer *models.User, takeoutID int64, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	// 0. Zero-disk RAM brand avatars for 777000 / @gif / MiniApp bots
	if brandBytes, ok := g.lookupBrandAvatarBytes(ctx, req.Location); ok && len(brandBytes) > 0 {
		return &tg.UploadFile{
			Type:  &tg.StorageFileJpeg{},
			Mtime: builtinStickerInstall,
			Bytes: sliceUploadBytes(brandBytes, req.Offset, req.Limit),
		}, true, nil
	}

	// 1. Fast zero-disk RAM path for Mini App icons, embedded 60fps .tgs stickers, DB stickers, built-in GIFs & sticker set thumbs!
	switch loc := req.Location.(type) {
	case *tg.InputDocumentFileLocation:
		if raw, ft, ok := g.lookupMiniAppIconBytes(ctx, loc.ID); ok {
			return &tg.UploadFile{
				Type:  ft,
				Mtime: builtinStickerInstall,
				Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
			}, true, nil
		}
		if raw, ok := lookupBuiltinStickerBytes(loc.ID); ok {
			return &tg.UploadFile{
				Type:  &tg.StorageFilePartial{},
				Mtime: builtinStickerInstall,
				Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
			}, true, nil
		}
		if raw, ok := g.lookupDBStickerBytes(ctx, loc.ID); ok {
			return &tg.UploadFile{
				Type:  &tg.StorageFilePartial{},
				Mtime: builtinStickerInstall,
				Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
			}, true, nil
		}
		if data, thumbJPEG, isMP4, ok := g.lookupBuiltinGIFMediaByDocID(loc.ID); ok {
			if strings.TrimSpace(loc.ThumbSize) != "" {
				if len(thumbJPEG) > 0 {
					return &tg.UploadFile{
						Type:  &tg.StorageFileJpeg{},
						Mtime: builtinStickerInstall,
						Bytes: sliceUploadBytes(thumbJPEG, req.Offset, req.Limit),
					}, true, nil
				}
				return nil, true, tgerr.New(404, "THUMB_NOT_FOUND")
			}
			var ft tg.StorageFileTypeClass = &tg.StorageFileGif{}
			if isMP4 {
				ft = &tg.StorageFileMp4{}
			}
			return &tg.UploadFile{
				Type:  ft,
				Mtime: builtinStickerInstall,
				Bytes: sliceUploadBytes(data, req.Offset, req.Limit),
			}, true, nil
		}
	case *tg.InputStickerSetThumb:
		var setID int64
		switch ss := loc.Stickerset.(type) {
		case *tg.InputStickerSetID:
			setID = ss.ID
		case *tg.InputStickerSetShortName:
			if p, ok := builtinPackByShort[ss.ShortName]; ok {
				setID = p.SetID
			} else {
				g.refreshDBStickerCache(ctx, "")
				g.dbStickerMu.RLock()
				if dp, ok := g.dbStickerByShort[strings.ToLower(strings.TrimSpace(ss.ShortName))]; ok {
					setID = dbStickerSetID(dp.PackID)
				}
				g.dbStickerMu.RUnlock()
			}
		case *tg.InputStickerSetDice:
			if dp, ok := builtinDicePacks[strings.TrimSpace(ss.Emoticon)]; ok {
				setID = dp.SetID
			}
		}
		if p, ok := builtinPackByID[setID]; ok && len(p.Items) > 0 {
			if raw, ok := lookupBuiltinStickerBytes(p.Items[0].DocID); ok {
				return &tg.UploadFile{
					Type:  &tg.StorageFilePartial{},
					Mtime: builtinStickerInstall,
					Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
				}, true, nil
			}
		}
		g.dbStickerMu.RLock()
		dp, hasDB := g.dbStickerBySetID[setID]
		g.dbStickerMu.RUnlock()
		if hasDB && len(dp.Items) > 0 {
			if raw, _ := g.readDBStickerBytes(ctx, dp.Items[0]); len(raw) > 0 {
				return &tg.UploadFile{
					Type:  &tg.StorageFilePartial{},
					Mtime: builtinStickerInstall,
					Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
				}, true, nil
			}
		}
		return nil, true, tgerr.New(404, "STICKERSET_INVALID")
	}

	// 2. Standard media store path (photos, files, GIFs, voice notes, videos, avatars)
	// AccessHash verification prevents unauthorized arbitrary file ID enumeration.
	var goFileID string
	var docThumbRequested bool
	var photoThumbSize string
	var isPhotoOrPeerAvatar bool
	var requireMediaAuthCheck bool
	switch loc := req.Location.(type) {
	case *tg.InputDocumentFileLocation:
		if loc.AccessHash != g.idMap.AccessHash("doc", loc.ID) {
			return nil, true, tgerr.New(400, "FILE_ID_INVALID")
		}
		goFileID = g.idMap.ResolveGoFileID(loc.ID)
		docThumbRequested = strings.TrimSpace(loc.ThumbSize) != ""
		requireMediaAuthCheck = true
	case *tg.InputPhotoFileLocation:
		if loc.AccessHash != g.idMap.AccessHash("photo", loc.ID) {
			return nil, true, tgerr.New(400, "FILE_ID_INVALID")
		}
		goFileID = g.idMap.ResolveGoFileID(loc.ID)
		photoThumbSize = strings.ToLower(strings.TrimSpace(loc.ThumbSize))
		isPhotoOrPeerAvatar = true
		requireMediaAuthCheck = true
	case *tg.InputPeerPhotoFileLocation:
		// P0-4: Strictly verify caller authorization to view loc.Peer AND verify loc.PhotoID belongs to loc.Peer!
		resolvedFID, authErr := g.authorizePeerPhotoLocation(ctx, viewerUID, loc.Peer, loc.PhotoID)
		if authErr != nil {
			return nil, true, authErr
		}
		goFileID = resolvedFID
		if !loc.Big {
			photoThumbSize = "m"
		}
		isPhotoOrPeerAvatar = true
	default:
		return nil, true, tgerr.New(400, "LOCATION_INVALID")
	}

	if goFileID == "" {
		return nil, true, tgerr.New(404, "FILE_ID_INVALID")
	}
	if g.store != nil {
		if burned, bErr := g.store.IsTTLMediaBurned(ctx, goFileID); bErr != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		} else if burned {
			return nil, true, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
	}
	mf, err := g.getMediaFileCached(ctx, goFileID)
	if err != nil || mf == nil {
		return nil, true, tgerr.New(404, "FILE_ID_INVALID")
	}
	if takeoutID != 0 {
		if tErr := g.checkTakeoutFileAllowed(ctx, viewer, takeoutID, goFileID, mf.SizeBytes); tErr != nil {
			return nil, true, tErr
		}
	}
	if requireMediaAuthCheck && !isPublicMTProtoMediaKind(mf.Kind) {
		allowed := false
		if viewerUID != "" {
			if mf.UploaderUID != "" && mf.UploaderUID == viewerUID {
				allowed = true
			} else if u, uErr := g.store.GetUserByUID(ctx, viewerUID); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
				allowed = true
			} else if g.canUserAccessMediaCached(ctx, viewerUID, goFileID) {
				allowed = true
			}
		}
		if !allowed {
			return nil, true, tgerr.New(403, "CHAT_FORBIDDEN")
		}
	}

	// Honor InputDocumentFileLocation.ThumbSize != "" strictly: NEVER fall through to full video/MP4 bytes!
	if docThumbRequested {
		thumbAbs, _, ok := g.mediaThumbPathAndSize(mf)
		if !ok {
			if fresh, fErr := g.store.GetMediaFile(ctx, goFileID); fErr == nil && fresh != nil {
				g.mediaMetaCache.Put(fresh)
				mf = fresh
				thumbAbs, _, ok = g.mediaThumbPathAndSize(mf)
			}
		}
		if !ok {
			// OSS fallback for evicted thumbnail/poster variants (PosterKey first, ThumbKey fallback)
			if g.apiSrv != nil {
				thumbKey := mf.PosterKey
				if thumbKey == "" {
					thumbKey = mf.ThumbKey
				}
				if thumbKey != "" {
					if ossChunk, oErr := g.apiSrv.ReadMediaRangeFromOSS(ctx, thumbKey, req.Offset, req.Limit); oErr == nil {
						return &tg.UploadFile{
							Type:  &tg.StorageFileJpeg{},
							Mtime: int(mf.CreatedAt.Unix()),
							Bytes: ossChunk,
						}, true, nil
					}
				}
			}
			return nil, true, tgerr.New(404, "THUMB_NOT_FOUND")
		}
		tf, tErr := os.Open(thumbAbs)
		if tErr != nil {
			return nil, true, tgerr.New(404, "THUMB_NOT_FOUND")
		}
		defer tf.Close()
		chunk, rErr := readFileRangePooled(tf, req.Offset, req.Limit)
		if rErr != nil {
			return nil, true, tgerr.New(500, "FILE_READ_FAILED")
		}
		return &tg.UploadFile{
			Type:  &tg.StorageFileJpeg{},
			Mtime: int(mf.CreatedAt.Unix()),
			Bytes: chunk,
		}, true, nil
	}

	isVideoAvatarStreamReq := isPhotoOrPeerAvatar && (photoThumbSize == "u" || photoThumbSize == "v" || photoThumbSize == "f" || photoThumbSize == "p")
	resolveTarget := func(cur *models.MediaFile) (relKey string, fType tg.StorageFileTypeClass, isVid bool, brandFallback bool, missingVideo bool, resolvedFileID string) {
		relKey = cur.StorageKey
		fType = storageFileTypeForMime(cur.MimeType)
		isVid = strings.HasPrefix(strings.ToLower(cur.MimeType), "video/")
		resolvedFileID = cur.FileID

		if isVideoAvatarStreamReq {
			if isVid {
				relKey = cur.StorageKey
				fType = &tg.StorageFileMp4{}
				resolvedFileID = cur.FileID
			} else if vmf := g.resolveLinkedVideoAvatarFileID(ctx, cur.FileID); vmf != nil {
				relKey = vmf.StorageKey
				fType = &tg.StorageFileMp4{}
				isVid = true
				resolvedFileID = vmf.FileID
			} else {
				// P1-3: Never fall through to static JPEG StorageKey when a video avatar stream ("u"/"v"/"f"/"p") has no linked video!
				missingVideo = true
			}
		} else if isPhotoOrPeerAvatar && isVid {
			// NEVER serve MP4 bytes when a static photo/avatar size ("a"/"b"/"c"/"m"/"x"/"") is requested on a video MediaFile!
			preferThumbFirst := photoThumbSize == "a" || photoThumbSize == "b" || photoThumbSize == "m" || photoThumbSize == "s"
			tryVariant := func(key string) bool {
				if key == "" {
					return false
				}
				if _, _, ok := g.mediaVariantAbsPath(key); ok || cur.OSSSynced {
					relKey = key
					fType = &tg.StorageFileJpeg{}
					return true
				}
				return false
			}
			if preferThumbFirst {
				if !tryVariant(cur.ThumbKey) {
					tryVariant(cur.PosterKey)
				}
			} else {
				if !tryVariant(cur.PosterKey) {
					tryVariant(cur.ThumbKey)
				}
			}
			if _, isJPEG := fType.(*tg.StorageFileJpeg); !isJPEG {
				brandFallback = true
			}
		} else {
			switch photoThumbSize {
			case "a", "b", "m", "s":
				if cur.ThumbKey != "" {
					if _, _, ok := g.mediaVariantAbsPath(cur.ThumbKey); ok || cur.OSSSynced {
						relKey = cur.ThumbKey
						fType = &tg.StorageFileJpeg{}
					}
				}
			case "c":
				// Telegram avatar full display size (640x640 / original static avatar JPEG).
			case "x":
				if (cur.Width > 1280 || cur.Height > 1280) && cur.PreviewKey != "" {
					if _, _, ok := g.mediaVariantAbsPath(cur.PreviewKey); ok || cur.OSSSynced {
						relKey = cur.PreviewKey
						fType = &tg.StorageFileJpeg{}
					}
				}
			}
		}
		return
	}

	targetRelKey, targetFileType, isVideoMF, brandFallback, missingVideo, targetFileID := resolveTarget(mf)
	if missingVideo {
		return nil, true, tgerr.New(404, "FILE_PARTS_INVALID")
	}
	if brandFallback {
		initBrandAvatars()
		return &tg.UploadFile{
			Type:  &tg.StorageFileJpeg{},
			Mtime: int(mf.CreatedAt.Unix()),
			Bytes: sliceUploadBytes(brandAvatar777000.JPEGBytes, req.Offset, req.Limit),
		}, true, nil
	}

	absBase, err := g.absMediaDirPath()
	if err != nil {
		return nil, true, tgerr.New(500, "FILE_READ_FAILED")
	}
	openRel := func(relKey string) (*os.File, error) {
		fullPath := filepath.Join(absBase, filepath.FromSlash(relKey))
		absFull, aErr := filepath.Abs(fullPath)
		if aErr != nil {
			return nil, tgerr.New(404, "FILE_PARTS_INVALID")
		}
		if rel, relErr := filepath.Rel(absBase, absFull); relErr != nil || strings.HasPrefix(rel, "..") {
			return nil, tgerr.New(400, "FILE_ID_INVALID")
		}
		return os.Open(absFull)
	}

	f, err := openRel(targetRelKey)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		// P0-3 & P0-AV-S2: Cached StorageKey may be stale after transcode/normalization; refresh BOTH vmf (if linked video) and mf from DB.
		if g.store != nil {
			if targetFileID != "" && targetFileID != goFileID {
				if freshV, vErr := g.store.GetMediaFile(ctx, targetFileID); vErr == nil && freshV != nil {
					g.mediaMetaCache.Put(freshV)
					if freshV.StorageKey != "" {
						targetRelKey = freshV.StorageKey
						f, err = openRel(targetRelKey)
					}
				}
			}
			if err != nil && errors.Is(err, os.ErrNotExist) {
				if fresh, fErr := g.store.GetMediaFile(ctx, goFileID); fErr == nil && fresh != nil {
					g.mediaMetaCache.Put(fresh)
					mf = fresh
					targetRelKey, targetFileType, isVideoMF, brandFallback, missingVideo, targetFileID = resolveTarget(mf)
					if missingVideo {
						return nil, true, tgerr.New(404, "FILE_PARTS_INVALID")
					}
					if brandFallback {
						initBrandAvatars()
						return &tg.UploadFile{
							Type:  &tg.StorageFileJpeg{},
							Mtime: int(mf.CreatedAt.Unix()),
							Bytes: sliceUploadBytes(brandAvatar777000.JPEGBytes, req.Offset, req.Limit),
						}, true, nil
					}
					f, err = openRel(targetRelKey)
				}
			}
		}
		// P0-AV-S2 (CRITICAL): Check OSS cold-tier fallback BEFORE any local mf.StorageKey fallback so
		// SSD-evicted video avatars ("u"/"v"/"f"/"p") stream authentic MP4 bytes from OSS instead of static JPEG!
		if err != nil && errors.Is(err, os.ErrNotExist) && g.apiSrv != nil && targetRelKey != "" {
			if ossChunk, oErr := g.apiSrv.ReadMediaRangeFromOSS(ctx, targetRelKey, req.Offset, req.Limit); oErr == nil {
				return &tg.UploadFile{
					Type:  targetFileType,
					Mtime: int(mf.CreatedAt.Unix()),
					Bytes: ossChunk,
				}, true, nil
			}
		}
		// P2-2 & P0-AV-S2: Fallback missing non-video thumb/preview variant to original StorageKey;
		// NEVER fall back a video avatar stream request ("u"/"v"/"f"/"p") to static JPEG bytes!
		if err != nil && errors.Is(err, os.ErrNotExist) && !isVideoMF && !isVideoAvatarStreamReq && targetRelKey != mf.StorageKey && mf.StorageKey != "" {
			if f2, err2 := openRel(mf.StorageKey); err2 == nil {
				f = f2
				err = nil
				targetFileType = storageFileTypeForMime(mf.MimeType)
			}
		}
	}
	if err != nil {
		var tge *tgerr.Error
		if errors.As(err, &tge) {
			return nil, true, tge
		}
		return nil, true, tgerr.New(404, "FILE_PARTS_INVALID")
	}
	defer f.Close()

	chunk, err := readFileRangePooled(f, req.Offset, req.Limit)
	if err != nil {
		return nil, true, tgerr.New(500, "FILE_READ_FAILED")
	}

	return &tg.UploadFile{
		Type:  targetFileType,
		Mtime: int(mf.CreatedAt.Unix()),
		Bytes: chunk,
	}, true, nil
}

// authorizePeerPhotoLocation enforces P0-4 IDOR protection for InputPeerPhotoFileLocation:
// 1. Verifies the caller is authorized to view loc.Peer (active membership for private groups, valid AccessHash for peers).
// 2. Verifies loc.PhotoID actually belongs to loc.Peer (current avatar, video avatar, or user_profile_photos history).
func (g *Gateway) authorizePeerPhotoLocation(ctx context.Context, viewerUID string, peer tg.InputPeerClass, photoID int64) (string, error) {
	if g.store == nil || peer == nil {
		return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
	}
	requestedFID := ""
	if photoID > 0 {
		requestedFID = g.idMap.ResolveGoFileID(photoID)
	}

	matchAllowed := func(allowed []string) (string, error) {
		var valid []string
		for _, a := range allowed {
			if a != "" {
				valid = append(valid, a)
			}
		}
		if len(valid) == 0 {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		if photoID <= 0 {
			return valid[0], nil
		}
		for _, a := range valid {
			if (requestedFID != "" && a == requestedFID) || g.idMap.FileID(a) == photoID {
				return a, nil
			}
		}
		// Reject any PhotoID that does not belong to the requested peer (prevents arbitrary file IDOR!).
		if requestedFID != "" {
			return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
		}
		// Mobile fallback only when PhotoID is unknown in idMap (stale client cache): serve peer's current avatar.
		return valid[0], nil
	}

	var viewerUser *models.User
	if viewerUID != "" {
		viewerUser, _ = g.store.GetUserByUID(ctx, viewerUID)
	}

	authorizeUserByTGID := func(userID int64) (string, error) {
		uid := g.idMap.ResolveUserUID(ctx, g.store, userID)
		if uid == "" {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		u, err := g.store.GetUserByUID(ctx, uid)
		if err != nil || u == nil {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		if !g.canViewUserProfilePhoto(ctx, viewerUser, u) {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		allowed := []string{extractMediaFileIDFromURL(u.AvatarURL)}
		if photos, pErr := g.store.ListUserProfilePhotos(ctx, u.UID); pErr == nil {
			for _, pp := range photos {
				allowed = append(allowed, pp.PhotoID, extractMediaFileIDFromURL(pp.URL), pp.VideoFileID)
			}
		}
		return matchAllowed(allowed)
	}

	authorizeGroupByTGID := func(groupTGID int64) (string, error) {
		gid := g.idMap.ResolveGroupID(ctx, g.store, groupTGID)
		if gid == "" {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		grp, err := g.store.GetGroup(ctx, gid)
		if err != nil || grp == nil {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		// Require active membership (or admin) to view private group avatars; public groups with PublicUsername are viewable.
		if strings.TrimSpace(grp.PublicUsername) == "" && !g.canAccessChannel(ctx, viewerUID, gid, models.ChannelTypeGroup) {
			return "", tgerr.New(403, "CHANNEL_PRIVATE")
		}
		allowed := []string{extractMediaFileIDFromURL(grp.AvatarURL), grp.VideoFileID}
		return matchAllowed(allowed)
	}

	switch p := peer.(type) {
	case *tg.InputPeerSelf:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		u := viewerUser
		if u == nil {
			return "", tgerr.New(404, "FILE_ID_INVALID")
		}
		allowed := []string{extractMediaFileIDFromURL(u.AvatarURL)}
		if photos, pErr := g.store.ListUserProfilePhotos(ctx, u.UID); pErr == nil {
			for _, pp := range photos {
				allowed = append(allowed, pp.PhotoID, extractMediaFileIDFromURL(pp.URL), pp.VideoFileID)
			}
		}
		return matchAllowed(allowed)

	case *tg.InputPeerUser:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		if _, _, err := g.checkPeerUserAccessHash(ctx, viewerUser, p); err != nil {
			return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
		}
		return authorizeUserByTGID(p.UserID)

	case *tg.InputPeerUserFromMessage:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		if _, _, err := g.checkPeerUserAccessHash(ctx, viewerUser, p); err != nil {
			return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
		}
		return authorizeUserByTGID(p.UserID)

	case *tg.InputPeerChannel:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		if p.AccessHash != 0 && p.AccessHash != g.idMap.AccessHash("channel", p.ChannelID) {
			return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
		}
		return authorizeGroupByTGID(p.ChannelID)

	case *tg.InputPeerChannelFromMessage:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		return authorizeGroupByTGID(p.ChannelID)

	case *tg.InputPeerChat:
		if viewerUID == "" {
			return "", tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		return authorizeGroupByTGID(p.ChatID)

	default:
		return "", tgerr.New(400, "FILE_REFERENCE_INVALID")
	}
}

func storageFileTypeForMime(mt string) tg.StorageFileTypeClass {
	low := strings.ToLower(mt)
	switch {
	case strings.Contains(low, "jpeg"), strings.Contains(low, "jpg"):
		return &tg.StorageFileJpeg{}
	case strings.Contains(low, "png"):
		return &tg.StorageFilePng{}
	case strings.Contains(low, "webp"):
		return &tg.StorageFileWebp{}
	case strings.Contains(low, "gif"):
		return &tg.StorageFileGif{}
	case strings.Contains(low, "mp4"):
		return &tg.StorageFileMp4{}
	case strings.Contains(low, "mpeg"), strings.Contains(low, "mp3"):
		return &tg.StorageFileMp3{}
	case strings.Contains(low, "pdf"):
		return &tg.StorageFilePdf{}
	default:
		return &tg.StorageFilePartial{}
	}
}

func clampPhotoDims(w, h, maxSide int) (int, int) {
	if w <= 0 || h <= 0 {
		return maxSide, maxSide
	}
	if w <= maxSide && h <= maxSide {
		return w, h
	}
	if w >= h {
		return maxSide, maxInt(1, h*maxSide/w)
	}
	return maxInt(1, w*maxSide/h), maxSide
}

func (g *Gateway) buildPhoto(photoID int64, createdAt time.Time, w, h, size int) *tg.Photo {
	return g.buildPhotoForDC(photoID, createdAt, w, h, size, g.dcID)
}

func (g *Gateway) buildPhotoForDC(photoID int64, createdAt time.Time, w, h, size, dcID int) *tg.Photo {
	return g.buildPhotoForDCWithMode(photoID, createdAt, w, h, size, dcID, false)
}

// buildAvatarPhotoForDC builds an official Telegram profile/channel/chat avatar tg.Photo carrying
// canonical avatar PhotoSize types "a" (160x160), "b" (320x320), and "c" (640x640) so Android
// PhotoViewer/ProfileGalleryView (local_id == 'c'), iOS, and Desktop match video avatars reliably (P0-AV-S1).
func (g *Gateway) buildAvatarPhotoForDC(photoID int64, createdAt time.Time, w, h, size, dcID int) *tg.Photo {
	return g.buildPhotoForDCWithMode(photoID, createdAt, w, h, size, dcID, true)
}

func (g *Gateway) buildPhotoForDCWithMode(photoID int64, createdAt time.Time, w, h, size, dcID int, isAvatar bool) *tg.Photo {
	if dcID <= 0 {
		dcID = g.dcID
	}

	var mf *models.MediaFile
	if goID := g.idMap.ResolveGoFileID(photoID); goID != "" {
		mf, _ = g.getMediaFileCached(context.Background(), goID)
	}
	missingVariantSize := false
	isVideoMF := false
	if mf != nil {
		if (w <= 0 || h <= 0) && mf.Width > 0 && mf.Height > 0 {
			w, h = mf.Width, mf.Height
		}
		isVideoMF = strings.HasPrefix(strings.ToLower(mf.MimeType), "video/")
		if isVideoMF {
			// Static PhotoSize entries on a video avatar serve the JPEG poster/thumb in upload.getFile.
			if mf.PosterKey != "" {
				if _, pBytes, ok := g.mediaVariantAbsPath(mf.PosterKey); ok && pBytes > 0 {
					size = int(pBytes)
				} else if mf.PosterSizeBytes > 0 {
					size = int(mf.PosterSizeBytes)
				} else {
					missingVariantSize = true
				}
			} else if mf.ThumbKey != "" {
				if _, tBytes, ok := g.mediaVariantAbsPath(mf.ThumbKey); ok && tBytes > 0 {
					size = int(tBytes)
				} else if mf.ThumbSizeBytes > 0 {
					size = int(mf.ThumbSizeBytes)
				} else {
					missingVariantSize = true
				}
			} else {
				missingVariantSize = true
			}
		} else if size <= 0 {
			if mf.SizeBytes > 0 {
				size = int(mf.SizeBytes)
			} else if mf.StorageKey != "" {
				if _, fBytes, ok := g.mediaVariantAbsPath(mf.StorageKey); ok && fBytes > 0 {
					size = int(fBytes)
				}
			}
		}
	}
	if w <= 0 || h <= 0 {
		if isAvatar {
			w, h = 640, 640
		} else {
			w, h = 1024, 768
		}
	}
	if size <= 0 {
		size = 16384
		missingVariantSize = true
	}

	sizes := make([]tg.PhotoSizeClass, 0, 5)
	if mf != nil {
		if mf.ThumbDataURI != "" {
			if stripped := api.BuildTelegramStrippedThumbFromDataURI(mf.ThumbDataURI); len(stripped) > 3 {
				sizes = append(sizes, &tg.PhotoStrippedSize{Type: "i", Bytes: stripped})
			}
		} else if isAvatar {
			if stripped := g.avatarStrippedThumb(context.Background(), mf); len(stripped) > 3 {
				sizes = append(sizes, &tg.PhotoStrippedSize{Type: "i", Bytes: stripped})
			}
		}
	}

	// Compute real medium/thumb byte size without fabricating fake CDN sizes.
	mw, mh := clampPhotoDims(w, h, 320)
	mSize := size
	if mf != nil && mf.ThumbKey != "" {
		if mPath, mBytes, ok := g.mediaVariantAbsPath(mf.ThumbKey); ok {
			mSize = int(mBytes)
			if tw, th := detectImageDimsFromFile(mPath); tw > 0 && th > 0 {
				mw, mh = tw, th
			}
		} else if mf.ThumbSizeBytes > 0 {
			mSize = int(mf.ThumbSizeBytes)
		} else {
			missingVariantSize = true
		}
	}

	if isAvatar {
		aw, ah := clampPhotoDims(w, h, 160)
		bw, bh := mw, mh
		cw, ch := clampPhotoDims(w, h, 640)
		sizes = append(sizes,
			&tg.PhotoSize{Type: "a", W: aw, H: ah, Size: mSize},
			&tg.PhotoSize{Type: "b", W: bw, H: bh, Size: mSize},
			&tg.PhotoSize{Type: "c", W: cw, H: ch, Size: size},
		)
	} else {
		sizes = append(sizes, &tg.PhotoSize{Type: "m", W: mw, H: mh, Size: mSize})
		// Display preview ("x") + full original ("y") when original >1280px and true _x.jpg byte size is known.
		if mf != nil && (w > 1280 || h > 1280) && mf.PreviewKey != "" {
			xw, xh := clampPhotoDims(w, h, 1280)
			if xPath, xBytes, ok := g.mediaVariantAbsPath(mf.PreviewKey); ok {
				if pw, ph := detectImageDimsFromFile(xPath); pw > 0 && ph > 0 {
					xw, xh = pw, ph
				}
				sizes = append(sizes, &tg.PhotoSize{Type: "x", W: xw, H: xh, Size: int(xBytes)})
				sizes = append(sizes, &tg.PhotoSize{Type: "y", W: w, H: h, Size: size})
			} else if mf.PreviewSizeBytes > 0 {
				sizes = append(sizes, &tg.PhotoSize{Type: "x", W: xw, H: xh, Size: int(mf.PreviewSizeBytes)})
				sizes = append(sizes, &tg.PhotoSize{Type: "y", W: w, H: h, Size: size})
			} else {
				missingVariantSize = true
				sizes = append(sizes, &tg.PhotoSize{Type: "x", W: w, H: h, Size: size})
			}
		} else {
			sizes = append(sizes, &tg.PhotoSize{Type: "x", W: w, H: h, Size: size})
		}
	}

	refFileID := ""
	if mf != nil {
		refFileID = mf.FileID
	} else {
		refFileID = g.idMap.ResolveGoFileID(photoID)
	}
	fileRef := []byte("fdb")
	if !missingVariantSize {
		if isVideoMF {
			// P1-AV-S5: Never emit "" (/orig MP4) CDN reference on a video MediaFile's static photo cover!
			if mf != nil && mf.PosterKey != "" {
				fileRef = g.buildCDNFileReference(refFileID, "poster")
			}
		} else {
			fileRef = g.buildCDNFileReference(refFileID, "")
		}
	}
	return &tg.Photo{
		ID:            photoID,
		AccessHash:    g.idMap.AccessHash("photo", photoID),
		FileReference: fileRef,
		Date:          int(createdAt.Unix()),
		DCID:          dcID,
		Sizes:         sizes,
	}
}

// buildCDNFileReference encodes an optional 7-day quantized HMAC CDN offload hint inside MTProto
// FileReference ("fdb1|<fileID>|<pathVariant>|<exp>|<sig>") so native clients can fetch static/video
// media directly from ESA CDN (using help.getAppConfig fdb_media_cdn_base_url / fdb_media_cdn_urls)
// with automatic fallback to MTProto upload.getFile.
// Documents emit variant="raw" (immutable StorageKey matching tg.Document.Size 1:1); photos emit "orig".
func (g *Gateway) buildCDNFileReference(fileID, variant string) []byte {
	fid := strings.TrimSpace(fileID)
	if g == nil || fid == "" {
		return []byte("fdb")
	}
	cdnBase, _, _ := g.effectiveMediaCDNConfig(context.Background())
	if strings.TrimSpace(cdnBase) == "" {
		return []byte("fdb")
	}
	v := strings.ToLower(strings.TrimSpace(variant))
	switch v {
	case "", "orig":
		v = ""
	case "m", "x", "poster", "raw", "faststart":
		// valid explicit variants
	default:
		v = ""
	}
	pathVariant := v
	if pathVariant == "" {
		pathVariant = "orig"
	}
	exp := ((time.Now().Unix() / api.MediaSigBucketSeconds) + 2) * api.MediaSigBucketSeconds
	sig := api.ComputeMediaMAC(g.cfg.JWTSecret, fid, v, exp)
	return []byte(fmt.Sprintf("fdb1|%s|%s|%d|%s", fid, pathVariant, exp, sig))
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
