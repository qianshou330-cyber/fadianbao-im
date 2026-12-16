package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func makeOversizePNGBomb(w, h uint32) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	ihdr[9] = 2
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 13)
	out.Write(lenBuf[:])
	out.WriteString("IHDR")
	out.Write(ihdr)
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...))
	binary.BigEndian.PutUint32(lenBuf[:], crc)
	out.Write(lenBuf[:])
	return out.Bytes()
}

func makeOversizeWebPV8XBomb(w, h uint32) []byte {
	raw := make([]byte, 30)
	copy(raw[0:4], "RIFF")
	binary.LittleEndian.PutUint32(raw[4:8], 22)
	copy(raw[8:12], "WEBP")
	copy(raw[12:16], "VP8X")
	binary.LittleEndian.PutUint32(raw[16:20], 10)
	wm := w - 1
	hm := h - 1
	raw[24], raw[25], raw[26] = byte(wm), byte(wm>>8), byte(wm>>16)
	raw[27], raw[28], raw[29] = byte(hm), byte(hm>>8), byte(hm>>16)
	return raw
}

func TestRound19GatekeeperP0StickerAndWebPBombGuards(t *testing.T) {
	// 1. WebP VP8X 16383x16383 (>64M pixels) rejected before ffmpeg
	webpBomb := makeOversizeWebPV8XBomb(16383, 16383)
	if err := ValidateImageDimensions(webpBomb); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge for 16383x16383 WebP bomb, got %v", err)
	}

	// 2. REST upload ?kind=sticker with 50000x50000 PNG bomb rejected with HTTP 400
	srv, _, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 50
	_, tok1 := createAndLoginUser(t, srv, adminTok, "r19_gk_u1", "13919990001", "GK19")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "bomb.png")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write(makeOversizePNGBomb(50000, 50000))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload?kind=sticker", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+tok1)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("P0-1 REGRESSION: kind=sticker 50000x50000 PNG bomb returned HTTP %d (%s), want 400", rec.Code, rec.Body.String())
	}
}
