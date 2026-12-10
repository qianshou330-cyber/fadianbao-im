package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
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

func (g *Gateway) maxUploadBytes(_ context.Context) int64 {
	mb := g.cfg.MaxUploadMB
	if mb <= 0 {
		mb = 50
	}
	return int64(mb) * 1024 * 1024
}

const (
	maxPerUserUploadBufBytes = 64 * 1024 * 1024
	maxGlobalUploadBufBytes  = 256 * 1024 * 1024
)

func (g *Gateway) storeUploadPart(ctx context.Context, uploaderUID string, fileID int64, partIdx, totalParts int, data []byte) error {
	if partIdx < 0 || partIdx > 8192 || totalParts < 0 || totalParts > 8192 {
		return tgerr.New(400, "FILE_PART_INVALID")
	}
	maxBytes := g.maxUploadBytes(ctx)
	now := time.Now()
	g.uploadsMu.Lock()
	defer g.uploadsMu.Unlock()
	// Evict stale incomplete uploads older than 15 minutes
	var globalBytes int64
	var userBytes int64
	for k, v := range g.uploads {
		if now.Sub(v.createdAt) > 15*time.Minute {
			delete(g.uploads, k)
			continue
		}
		globalBytes += v.totalBytes
		if k.UploaderUID == uploaderUID {
			userBytes += v.totalBytes
		}
	}
	key := uploadKey{UploaderUID: uploaderUID, FileID: fileID}
	buf, ok := g.uploads[key]
	var prevLen int64
	var curFileTotal int64
	if ok && buf != nil {
		prevLen = int64(len(buf.parts[partIdx]))
		curFileTotal = buf.totalBytes
	}
	delta := int64(len(data)) - prevLen
	newTotal := curFileTotal + delta
	if newTotal > maxBytes {
		delete(g.uploads, key)
		return tgerr.New(400, "FILE_TOO_BIG")
	}
	if userBytes+delta > maxPerUserUploadBufBytes {
		return tgerr.New(400, "FILE_PART_TOO_BIG")
	}
	if globalBytes+delta > maxGlobalUploadBufBytes {
		return tgerr.New(420, "FLOOD_WAIT_10")
	}
	if !ok || buf == nil {
		buf = &uploadBuffer{
			parts:     make(map[int][]byte),
			createdAt: now,
		}
		g.uploads[key] = buf
	}
	if totalParts > 0 {
		buf.totalParts = totalParts
	}
	buf.parts[partIdx] = append([]byte(nil), data...)
	buf.totalBytes = newTotal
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

func (g *Gateway) commitInputFile(ctx context.Context, uploaderUID string, in tg.InputFileClass, kind, defaultMime string) (*models.MediaFile, int, int, error) {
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

	g.uploadsMu.Lock()
	key := uploadKey{UploaderUID: uploaderUID, FileID: fileID}
	buf, ok := g.uploads[key]
	delete(g.uploads, key)
	g.uploadsMu.Unlock()

	if !ok || buf == nil {
		return nil, 0, 0, errors.New("uploaded file parts not found")
	}
	if partsCount <= 0 {
		partsCount = len(buf.parts)
	}
	var totalLen int64
	for i := 0; i < partsCount; i++ {
		chunk, exists := buf.parts[i]
		if !exists {
			return nil, 0, 0, errors.New("missing upload part")
		}
		totalLen += int64(len(chunk))
	}
	if totalLen > g.maxUploadBytes(ctx) {
		return nil, 0, 0, tgerr.New(400, "FILE_TOO_BIG")
	}
	assembled := make([]byte, 0, totalLen)
	for i := 0; i < partsCount; i++ {
		assembled = append(assembled, buf.parts[i]...)
	}

	w, h := detectImageDims(assembled)
	sum := sha256.Sum256(assembled)
	shaHex := hex.EncodeToString(sum[:])

	// Reuse existing file on SHA-256 deduplication hit!
	if existing, err := g.store.GetMediaFileBySHA256(ctx, shaHex); err == nil && existing != nil {
		if w <= 0 || h <= 0 {
			w, h = existing.Width, existing.Height
		}
		g.setMediaDims(existing.FileID, w, h)
		return existing, w, h, nil
	}

	if strings.TrimSpace(fileName) == "" {
		if kind == "image" {
			fileName = "photo.jpg"
		} else {
			fileName = "file.bin"
		}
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
	if ext == "" && strings.HasPrefix(mimeType, "image/") {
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
	relKey := goFileID + ext
	fullPath := filepath.Join(mediaDir, relKey)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return nil, 0, 0, err
	}
	if err := os.WriteFile(fullPath, assembled, 0o644); err != nil {
		return nil, 0, 0, err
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
		Width:       w,
		Height:      h,
		CreatedAt:   time.Now(),
	}
	if err := g.store.SaveMediaFile(ctx, mf); err != nil {
		return nil, 0, 0, err
	}
	g.setMediaDims(mf.FileID, w, h)
	return mf, w, h, nil
}

func isImageUploadedDocument(media *tg.InputMediaUploadedDocument) bool {
	if media == nil {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(media.MimeType))
	if strings.HasPrefix(mt, "image/") {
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
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".heic", ".heif", ".tif", ".tiff", ".avif":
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
		mf, w, h, err := g.commitInputFile(r.ctx, me.UID, media.File, "image", "image/jpeg")
		if err != nil {
			return nil, true, tgerr.New(400, "PHOTO_INVALID")
		}
		pid := g.idMap.FileID(mf.FileID)
		return &tg.MessageMediaPhoto{
			Photo: g.buildPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID),
		}, true, nil

	case *tg.InputMediaUploadedDocument:
		kind := "file"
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
		mf, w, h, err := g.commitInputFile(r.ctx, me.UID, media.File, kind, media.MimeType)
		if err != nil {
			return nil, true, tgerr.New(400, "FILE_INVALID")
		}
		did := g.idMap.FileID(mf.FileID)
		attrs := make([]tg.DocumentAttributeClass, 0, len(media.Attributes)+2)
		attrs = append(attrs, media.Attributes...)
		hasFilename := false
		for _, a := range attrs {
			if _, ok := a.(*tg.DocumentAttributeFilename); ok {
				hasFilename = true
				break
			}
		}
		if !hasFilename {
			attrs = append(attrs, &tg.DocumentAttributeFilename{FileName: mf.FileName})
		}
		if w > 0 && h > 0 && strings.HasPrefix(mf.MimeType, "image/") {
			attrs = append(attrs, &tg.DocumentAttributeImageSize{W: w, H: h})
		}
		doc := &tg.Document{
			ID:            did,
			AccessHash:    g.idMap.AccessHash("doc", did),
			FileReference: []byte("fdb"),
			Date:          int(mf.CreatedAt.Unix()),
			MimeType:      mf.MimeType,
			Size:          mf.SizeBytes,
			DCID:          dcID,
			Attributes:    attrs,
		}
		if strings.EqualFold(mf.MimeType, "application/x-tgsticker") && len(defaultStickerVectorThumb) > 0 {
			doc.SetThumbs([]tg.PhotoSizeClass{&tg.PhotoPathSize{Type: "j", Bytes: append([]byte(nil), defaultStickerVectorThumb...)}})
		}
		return &tg.MessageMediaDocument{Document: doc}, true, nil

	case *tg.InputMediaPhoto:
		if ip, ok := media.ID.(*tg.InputPhoto); ok {
			goFileID := g.idMap.ResolveGoFileID(ip.ID)
			if goFileID != "" {
				if mf, err := g.store.GetMediaFile(r.ctx, goFileID); err == nil && mf != nil {
					w, h := g.getMediaDims(mf.FileID)
					return &tg.MessageMediaPhoto{
						Photo: g.buildPhotoForDC(ip.ID, mf.CreatedAt, w, h, int(mf.SizeBytes), dcID),
					}, true, nil
				}
			}
		}
		return nil, true, tgerr.New(400, "PHOTO_INVALID")

	case *tg.InputMediaDocument:
		if idoc, ok := media.ID.(*tg.InputDocument); ok {
			if doc, ok := g.lookupAnyStickerDocument(r.ctx, me.UID, idoc.ID, dcID); ok {
				return &tg.MessageMediaDocument{Document: doc}, true, nil
			}
			goFileID := g.idMap.ResolveGoFileID(idoc.ID)
			if goFileID != "" {
				if mf, err := g.store.GetMediaFile(r.ctx, goFileID); err == nil && mf != nil {
					return &tg.MessageMediaDocument{
						Document: &tg.Document{
							ID:            idoc.ID,
							AccessHash:    g.idMap.AccessHash("doc", idoc.ID),
							FileReference: []byte("fdb"),
							Date:          int(mf.CreatedAt.Unix()),
							MimeType:      mf.MimeType,
							Size:          mf.SizeBytes,
							DCID:          dcID,
							Attributes:    []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: mf.FileName}},
						},
					}, true, nil
				}
			}
		}
		return nil, true, tgerr.New(400, "DOCUMENT_INVALID")

	default:
		return nil, true, tgerr.New(400, "MEDIA_INVALID")
	}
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

func (g *Gateway) serveUploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (*tg.UploadFile, bool, error) {
	// 1. Fast zero-disk RAM path for embedded 60fps animated .tgs stickers, DB stickers, built-in GIFs & sticker set thumbs!
	switch loc := req.Location.(type) {
	case *tg.InputDocumentFileLocation:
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
		if raw, ok := g.lookupBuiltinGIFBytesByDocID(loc.ID); ok {
			return &tg.UploadFile{
				Type:  &tg.StorageFileGif{},
				Mtime: builtinStickerInstall,
				Bytes: sliceUploadBytes(raw, req.Offset, req.Limit),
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

	// 2. Standard media store path (photos, files, voice notes, videos, avatars)
	// Note: in-chat rendering must remain functional even when allow_media_download=false;
	// AccessHash verification prevents unauthorized arbitrary file ID enumeration.
	var goFileID string
	switch loc := req.Location.(type) {
	case *tg.InputDocumentFileLocation:
		if loc.AccessHash != g.idMap.AccessHash("doc", loc.ID) {
			return nil, true, tgerr.New(400, "FILE_ID_INVALID")
		}
		goFileID = g.idMap.ResolveGoFileID(loc.ID)
	case *tg.InputPhotoFileLocation:
		if loc.AccessHash != g.idMap.AccessHash("photo", loc.ID) {
			return nil, true, tgerr.New(400, "FILE_ID_INVALID")
		}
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
	absBase, err := filepath.Abs(mediaDir)
	if err != nil {
		return nil, true, tgerr.New(500, "FILE_READ_FAILED")
	}
	fullPath := filepath.Join(absBase, filepath.FromSlash(mf.StorageKey))
	absFull, err := filepath.Abs(fullPath)
	if err != nil {
		return nil, true, tgerr.New(404, "FILE_PARTS_INVALID")
	}
	if rel, relErr := filepath.Rel(absBase, absFull); relErr != nil || strings.HasPrefix(rel, "..") {
		return nil, true, tgerr.New(400, "FILE_ID_INVALID")
	}
	f, err := os.Open(absFull)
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
	return g.buildPhotoForDC(photoID, createdAt, w, h, size, g.dcID)
}

func (g *Gateway) buildPhotoForDC(photoID int64, createdAt time.Time, w, h, size, dcID int) *tg.Photo {
	if w <= 0 || h <= 0 {
		w, h = 1024, 768
	}
	if size <= 0 {
		size = 16384
	}
	if dcID <= 0 {
		dcID = g.dcID
	}
	// Preserve exact aspect ratio for medium thumbnail ("m") and full size ("x")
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
	return &tg.Photo{
		ID:            photoID,
		AccessHash:    g.idMap.AccessHash("photo", photoID),
		FileReference: []byte("fdb"),
		Date:          int(createdAt.Unix()),
		DCID:          dcID,
		Sizes: []tg.PhotoSizeClass{
			&tg.PhotoSize{Type: "m", W: mw, H: mh, Size: size},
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

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
