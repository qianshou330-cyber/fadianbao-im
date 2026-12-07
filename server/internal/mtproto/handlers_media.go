package mtproto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func (g *Gateway) handleMediaRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.UploadSaveFilePartRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UploadSaveFilePartRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		g.storeUploadPart(r.session.AuthKeyID64, req.FileID, req.FilePart, 0, req.Bytes)
		return &tg.BoolTrue{}, true, nil

	case tg.UploadSaveBigFilePartRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UploadSaveBigFilePartRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		g.storeUploadPart(r.session.AuthKeyID64, req.FileID, req.FilePart, req.FileTotalParts, req.Bytes)
		return &tg.BoolTrue{}, true, nil

	case tg.UploadGetFileRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UploadGetFileRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.serveUploadGetFile(r.ctx, &req)
	}
	return nil, false, nil
}

func (g *Gateway) storeUploadPart(authKeyID, fileID int64, partIdx, totalParts int, data []byte) {
	g.uploadsMu.Lock()
	defer g.uploadsMu.Unlock()
	key := uploadKey{AuthKeyID: authKeyID, FileID: fileID}
	buf, ok := g.uploads[key]
	if !ok {
		buf = &uploadBuffer{
			parts:     make(map[int][]byte),
			createdAt: time.Now(),
		}
		g.uploads[key] = buf
	}
	if totalParts > 0 {
		buf.totalParts = totalParts
	}
	buf.parts[partIdx] = append([]byte(nil), data...)
}

func (g *Gateway) commitInputFile(ctx context.Context, authKeyID int64, uploaderUID string, in tg.InputFileClass, kind, defaultMime string) (*models.MediaFile, error) {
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
		return nil, errors.New("unsupported input file type")
	}

	g.uploadsMu.Lock()
	key := uploadKey{AuthKeyID: authKeyID, FileID: fileID}
	buf, ok := g.uploads[key]
	delete(g.uploads, key)
	g.uploadsMu.Unlock()

	if !ok || buf == nil {
		return nil, errors.New("uploaded file parts not found")
	}
	if partsCount <= 0 {
		partsCount = len(buf.parts)
	}
	var assembled []byte
	for i := 0; i < partsCount; i++ {
		chunk, exists := buf.parts[i]
		if !exists {
			return nil, errors.New("missing upload part")
		}
		assembled = append(assembled, chunk...)
	}

	sum := sha256.Sum256(assembled)
	shaHex := hex.EncodeToString(sum[:])

	// Reuse existing file on SHA-256 deduplication hit!
	if existing, err := g.store.GetMediaFileBySHA256(ctx, shaHex); err == nil && existing != nil {
		return existing, nil
	}

	if strings.TrimSpace(fileName) == "" {
		fileName = "file.bin"
	}
	mimeType := defaultMime
	if ext := filepath.Ext(fileName); ext != "" {
		if detected := mime.TypeByExtension(ext); detected != "" {
			mimeType = detected
		}
	}
	if mimeType == "" || mimeType == "application/octet-stream" {
		if len(assembled) > 0 {
			mimeType = http.DetectContentType(assembled)
		} else {
			mimeType = "application/octet-stream"
		}
	}

	mediaDir := g.cfg.MediaDir
	if mediaDir == "" {
		mediaDir = "./media"
	}
	goFileID := "m_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	ext := filepath.Ext(fileName)
	if len(ext) > 12 {
		ext = ""
	}
	relKey := goFileID + ext
	fullPath := filepath.Join(mediaDir, relKey)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(fullPath, assembled, 0o644); err != nil {
		return nil, err
	}

	mf := &models.MediaFile{
		FileID:      goFileID,
		UploaderUID: uploaderUID,
		Kind:        kind,
		FileName:    fileName,
		MimeType:    mimeType,
		SizeBytes:   int64(len(assembled)),
		SHA256:      shaHex,
		StorageKey:  relKey,
		CreatedAt:   time.Now(),
	}
	if err := g.store.SaveMediaFile(ctx, mf); err != nil {
		return nil, err
	}
	return mf, nil
}

func (g *Gateway) serveUploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
	var goFileID string
	switch loc := req.Location.(type) {
	case *tg.InputDocumentFileLocation:
		goFileID = g.idMap.ResolveGoFileID(loc.ID)
	case *tg.InputPhotoFileLocation:
		goFileID = g.idMap.ResolveGoFileID(loc.ID)
	case *tg.InputPeerPhotoFileLocation:
		goFileID = g.idMap.ResolveGoFileID(loc.PhotoID)
	default:
		return nil, true, tgerr.New(400, "LOCATION_INVALID")
	}

	if goFileID == "" {
		return nil, true, tgerr.New(404, "FILE_ID_INVALID")
	}
	mf, err := g.store.GetMediaFile(ctx, goFileID)
	if err != nil || mf == nil {
		return nil, true, tgerr.New(404, "FILE_REFERENCE_EXPIRED")
	}

	mediaDir := g.cfg.MediaDir
	if mediaDir == "" {
		mediaDir = "./media"
	}
	fullPath := filepath.Join(mediaDir, filepath.FromSlash(mf.StorageKey))
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, true, tgerr.New(404, "FILE_PARTS_INVALID")
	}
	defer f.Close()

	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	limit := req.Limit
	if limit <= 0 || limit > 1024*1024 {
		limit = 512 * 1024
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, true, tgerr.New(400, "OFFSET_INVALID")
	}
	chunk := make([]byte, limit)
	n, err := io.ReadFull(f, chunk)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, true, tgerr.New(500, "FILE_READ_FAILED")
	}
	chunk = chunk[:n]

	return &tg.UploadFile{
		Type:  storageFileTypeForMime(mf.MimeType),
		Mtime: int(mf.CreatedAt.Unix()),
		Bytes: chunk,
	}, true, nil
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

func (g *Gateway) buildPhoto(photoID int64, createdAt time.Time, w, h, size int) *tg.Photo {
	if w <= 0 {
		w = 800
	}
	if h <= 0 {
		h = 600
	}
	if size <= 0 {
		size = 16384
	}
	return &tg.Photo{
		ID:            photoID,
		AccessHash:    g.idMap.AccessHash("photo", photoID),
		FileReference: []byte("fdb"),
		Date:          int(createdAt.Unix()),
		DCID:          g.dcID,
		Sizes: []tg.PhotoSizeClass{
			&tg.PhotoSize{Type: "m", W: minInt(w, 320), H: minInt(h, 320), Size: size},
			&tg.PhotoSize{Type: "x", W: w, H: h, Size: size},
		},
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
