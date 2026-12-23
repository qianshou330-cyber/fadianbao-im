package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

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
		return g.serveUploadGetFileForViewer(r.ctx, me.UID, &req)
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
	directUploadPartSize      = 512 * 1024 // standard Telegram saveBigFilePart uniform chunk size
	directUploadMinParts      = 8          // >= 4 MiB immediately opens direct-offset temp file
	ossBackedUploadMaxEntries = 4096
)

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
	if ok && (entry.MediaFile == nil || entry.UID != uid || now.After(entry.ExpiresAt)) {
		if now.After(entry.ExpiresAt) {
			delete(g.ossBackedUploads, key)
		}
		g.ossBackedMu.Unlock()
		return nil
	}
	g.ossBackedMu.Unlock()
	if !ok {
		return nil
	}
	cp := *entry.MediaFile
	return &cp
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
	if ok && entry.UID == uid {
		delete(g.ossBackedUploads, key)
	}
	g.ossBackedMu.Unlock()
	if !ok || entry.MediaFile == nil || entry.UID != uid || now.After(entry.ExpiresAt) {
		return nil
	}
	cp := *entry.MediaFile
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
	case "video", "video_note":
		return (dk == "video" || dk == "video_note" || dk == "gif" || dk == "avatar") && strings.HasPrefix(dm, "video/")
	case "voice":
		return (dk == "voice" || dk == "audio") && (strings.HasPrefix(dm, "audio/") || dm == "application/ogg")
	case "gif":
		if dk == "gif" {
			return true
		}
		if (dk == "video" || dk == "video_note") && dm == "video/mp4" {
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
		// P2-1: Limit concurrent in-flight upload files per user (<= 32) to prevent upload map/FD exhaustion.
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
		if evictOversize && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			buf.ioMu.Lock()
			buf.mu.Lock()
			freed := buf.totalBytes
			buf.cleanup()
			buf.mu.Unlock()
			buf.ioMu.Unlock()
			delete(g.uploads, key)
			g.decUserUploadCountLocked(uploaderUID)
			if freed > 0 {
				g.globalUploadBytes.Add(-freed)
				g.userUploadBytes[uploaderUID] -= freed
				if g.userUploadBytes[uploaderUID] <= 0 {
					delete(g.userUploadBytes, uploaderUID)
				}
			}
		}
		g.uploadsMu.Unlock()
	}()

	// Hold ioMu.RLock across the part write so multiple concurrent parts can execute WriteAt
	// in parallel while commit/cleanup waits via ioMu.Lock() (strict lock order: ioMu -> mu).
	// Registered AFTER the outer defer so LIFO guarantees ioMu.RUnlock() runs before evictOversize.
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
		return tgerr.New(400, "FILE_PART_TOO_BIG")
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
		if committed && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			buf.ioMu.Lock()
			buf.mu.Lock()
			freed := buf.totalBytes
			buf.cleanup()
			buf.mu.Unlock()
			buf.ioMu.Unlock()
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
		if skipDedup {
			// R27-Iter4: Never bind a view-once (TTL) message onto a shared/deduped direct-upload file_id;
			// allocate an isolated MediaFile record with SHA256="" so burning it cannot affect any permanent copy.
			cloned := *directMF
			cloned.FileID = "m_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			cloned.SHA256 = ""
			cloned.CreatedAt = time.Now()
			if err := g.store.SaveMediaFile(ctx, &cloned); err != nil {
				return nil, 0, 0, err
			}
			if g.store != nil {
				_ = g.store.SetSystemKV(ctx, "ttl_media_file:"+cloned.FileID, uploaderUID)
			}
			directMF = &cloned
		}
		if thumbIn != nil {
			if tb, tErr := g.readUploadedFileBytes(uploaderUID, thumbIn, 2<<20); tErr == nil && validateMTProtoThumbBytes(tb) {
				mediaDir := g.mediaDirPath()
				if err := os.MkdirAll(mediaDir, 0o755); err == nil {
					tKey := directMF.FileID + ".thumb.jpg"
					if wErr := os.WriteFile(filepath.Join(mediaDir, tKey), tb, 0o644); wErr == nil {
						changed := false
						if directMF.ThumbKey == "" {
							directMF.ThumbKey = tKey
							directMF.ThumbSizeBytes = int64(len(tb))
							changed = true
						}
						if directMF.PosterKey == "" && strings.EqualFold(directMF.Kind, "video") {
							directMF.PosterKey = tKey
							directMF.PosterSizeBytes = int64(len(tb))
							changed = true
						}
						if changed {
							directMF.OSSSynced = false
							directMF.LocalEvicted = false
							_ = g.store.MarkMediaOSSSynced(ctx, directMF.FileID, false)
							_ = g.store.UpdateMediaFileMetadata(ctx, directMF)
							if g.apiSrv != nil {
								g.apiSrv.SyncMediaFileToOSS(ctx, directMF)
							}
						}
					}
				}
			}
		}
		_ = g.idMap.FileID(directMF.FileID)
		g.setMediaDims(directMF.FileID, directMF.Width, directMF.Height)
		g.putMediaFileCache(directMF)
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
	defer func() {
		g.uploadsMu.Lock()
		buf.committing--
		if committed && buf.committing == 0 && buf.inFlight == 0 && g.uploads[key] == buf {
			buf.ioMu.Lock()
			buf.mu.Lock()
			freed := buf.totalBytes
			buf.cleanup()
			buf.mu.Unlock()
			buf.ioMu.Unlock()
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
			if buf.directLayout && !buf.irregularPart && buf.directPartSz > 0 && buf.spillPath != "" {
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

	// Optional client-uploaded thumbnail (e.g., JPEG/PNG/WebP preview for GIF or video)
	var uploadedThumbBytes []byte
	if thumbIn != nil {
		if tb, tErr := g.readUploadedFileBytes(uploaderUID, thumbIn, 2<<20); tErr == nil && validateMTProtoThumbBytes(tb) {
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
					committed = true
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
				committed = true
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
		} else if kind == "video" || isVideoAvatar {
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
		if skipDedup {
			// R27-Iter4: Omit SHA-256 dedup indexing for view-once (TTL) uploads so they never shadow
			// permanent media or get returned to any later upload across MemoryStore/Postgres/Direct-OSS.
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
		if err := g.store.SaveMediaFile(ctx, mf); err != nil {
			// P1-SRV-5: On DB failure after canDirectRename, attempt to roll back the spill file so retries
			// still have all parts intact; if rollback is not possible, mark committed=true to avoid quota leak!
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
					committed = true
				}
			} else {
				_ = os.Remove(fullPath)
			}
			return nil, 0, 0, err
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
	} else if kind == "video" || isVideoAvatar {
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
	if skipDedup {
		// R27-Iter4: Omit SHA-256 dedup indexing for view-once (TTL) uploads so they never shadow
		// permanent media or get returned to any later upload across MemoryStore/Postgres/Direct-OSS.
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

// normalizeCommittedMediaMeta enforces safe MIME types and extensions.
// For voice messages, ALWAYS force audio/ogg + .ogg and never allow iOS's hardcoded "file.jpg" to poison MIME!
// For non-voice files, only consult mime.TypeByExtension when defaultMime is empty or application/octet-stream.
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
		case "video":
			finalName = "video.mp4"
		default:
			finalName = "file.bin"
		}
	}
	mimeType = strings.TrimSpace(defaultMime)
	if mimeType == "" || mimeType == "application/octet-stream" {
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

// isGIFUploadedDocument detects GIF / silent looping animation uploads across Desktop, Android, and iOS
// (NosoundVideo flag, image/gif MIME, DocumentAttributeAnimated, or .gif filename — excluding stickers/voice/round videos).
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
	return media.NosoundVideo || mt == "image/gif" || hasAnimated || hasGifExt
}

func isImageUploadedDocument(media *tg.InputMediaUploadedDocument) bool {
	if media == nil || isGIFUploadedDocument(media) {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(media.MimeType))
	if strings.HasPrefix(mt, "image/") {
		return true
	}
	for _, attr := range media.Attributes {
		switch attr.(type) {
		case *tg.DocumentAttributeAudio, *tg.DocumentAttributeVideo, *tg.DocumentAttributeSticker, *tg.DocumentAttributeAnimated:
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
	dcID := g.sessionDC(r)
	switch media := req.Media.(type) {
	case *tg.InputMediaUploadedPhoto:
		if err := g.checkMediaAllowed(r.ctx, me, "image"); err != nil {
			return nil, true, err
		}
		ttl, hasTTL := media.GetTTLSeconds()
		isTTL := hasTTL && ttl > 0
		mf, w, h, err := g.commitInputFileWithThumbOpts(r.ctx, me.UID, media.File, nil, "image", "image/jpeg", isTTL)
		if err != nil {
			log.Printf("[mtproto] handleUploadMedia photo commitInputFile failed uid=%s err=%v", me.UID, err)
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return nil, true, rpcErr
			}
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(r.ctx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		g.consumeDirectUploadMedia(me.UID, inputFileIDOf(media.File))
		pid := g.idMap.FileIDNotEqual(mf.FileID, inputFileIDOf(media.File))
		mPhoto := &tg.MessageMediaPhoto{
			Photo: g.buildPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID),
		}
		if isTTL {
			mPhoto.SetTTLSeconds(ttl)
		}
		return mPhoto, true, nil

	case *tg.InputMediaUploadedDocument:
		kind := "file"
		roundMessage := false
		isGIF := !media.ForceFile && isGIFUploadedDocument(media)
		if isGIF {
			kind = "gif"
		} else if !media.ForceFile {
			for _, attr := range media.Attributes {
				switch a := attr.(type) {
				case *tg.DocumentAttributeSticker:
					kind = "sticker"
				case *tg.DocumentAttributeAudio:
					if a.Voice {
						kind = "voice"
					}
				case *tg.DocumentAttributeVideo:
					if kind != "sticker" {
						kind = "video"
						if a.RoundMessage {
							roundMessage = true
						}
					}
				}
			}
		}
		if kind == "file" && isImageUploadedDocument(media) {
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
		thumbIn, _ := media.GetThumb()
		mf, w, h, err := g.commitInputFileWithThumbOpts(r.ctx, me.UID, media.File, thumbIn, kind, media.MimeType, isTTL)
		if err != nil {
			log.Printf("[mtproto] handleUploadMedia doc commitInputFile failed uid=%s kind=%s mime=%s err=%v", me.UID, kind, media.MimeType, err)
			var rpcErr *tgerr.Error
			if errors.As(err, &rpcErr) {
				return nil, true, rpcErr
			}
			return nil, true, tgerr.New(400, "FILE_INVALID")
		}
		if isTTL && g.store != nil {
			_ = g.store.SetSystemKV(r.ctx, "ttl_media_file:"+mf.FileID, me.UID)
		}
		g.consumeDirectUploadMedia(me.UID, inputFileIDOf(media.File))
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
				if aa, ok := a.(*tg.DocumentAttributeAudio); ok && aa.Voice && aa.Duration <= 0 && mf.DurationMS > 0 {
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
		doc := &tg.Document{
			ID:            did,
			AccessHash:    g.idMap.AccessHash("doc", did),
			FileReference: g.buildCDNFileReference(mf.FileID, "raw"),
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
	if burned, bErr := g.store.IsTTLMediaBurned(ctx, goFileID); bErr == nil && burned {
		return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	}
	if ownerUID, kvErr := g.store.GetSystemKV(ctx, "ttl_media_file:"+goFileID); kvErr == nil && strings.TrimSpace(ownerUID) != "" {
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
		settings, _ := g.store.GetSettings(ctx)
		adminBypass := isAdmin && settings.AdminBypassFlags
		if !adminBypass {
			if settings.Features.GlobalProtectContent && !isUploader {
				return nil, tgerr.New(403, "CHAT_FORWARDS_RESTRICTED")
			}
			if protected, pErr := g.store.IsMediaFileProtectedForUser(ctx, me.UID, goFileID); pErr == nil && protected {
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
	return g.serveUploadGetFileForViewer(ctx, "", req)
}

func (g *Gateway) serveUploadGetFileForViewer(ctx context.Context, viewerUID string, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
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
		if burned, bErr := g.store.IsTTLMediaBurned(ctx, goFileID); bErr == nil && burned {
			return nil, true, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
	}
	mf, err := g.getMediaFileCached(ctx, goFileID)
	if err != nil || mf == nil {
		return nil, true, tgerr.New(404, "FILE_ID_INVALID")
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
