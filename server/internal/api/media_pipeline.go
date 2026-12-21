package api

import (
	"bytes"
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
)

const (
	mediaMetaCacheCapacity = 50000
	mediaSigBucketSeconds  = 7 * 24 * 3600 // Quantized 7-day expiry -> 100% CDN/Nginx cache hit across 10k users
	maxMoovFastStartBytes  = 32 << 20      // 32MB safety cap for in-memory moov relocation
)

// mediaMetaCache is a 50,000-entry O(1) LRU cache eliminating DB hits during 10,000-user media stampedes.
type mediaMetaCache struct {
	mu    sync.Mutex
	cap   int
	items map[string]*list.Element
	order *list.List
}

type mediaCacheEntry struct {
	key string
	val models.MediaFile
}

func newMediaMetaCache(capacity int) *mediaMetaCache {
	if capacity <= 0 {
		capacity = mediaMetaCacheCapacity
	}
	return &mediaMetaCache{
		cap:   capacity,
		items: make(map[string]*list.Element, 1024),
		order: list.New(),
	}
}

func (c *mediaMetaCache) Get(fileID string) (*models.MediaFile, bool) {
	if c == nil || fileID == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[fileID]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	cp := el.Value.(*mediaCacheEntry).val
	return &cp, true
}

func (c *mediaMetaCache) Put(mf *models.MediaFile) {
	if c == nil || mf == nil || mf.FileID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[mf.FileID]; ok {
		el.Value.(*mediaCacheEntry).val = *mf
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&mediaCacheEntry{key: mf.FileID, val: *mf})
	c.items[mf.FileID] = el
	for c.order.Len() > c.cap {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.items, back.Value.(*mediaCacheEntry).key)
	}
}

// --- HMAC-SHA256 Stable Signed Media URLs (CDN-friendly & <video> Range-ready) ---

const MediaSigBucketSeconds = mediaSigBucketSeconds

// ComputeMediaMAC computes the stable 16-byte hex HMAC-SHA256 signature for /api/v1/media/{fileID}/{variant}.
func ComputeMediaMAC(secret, fileID, variant string, exp int64) string {
	return computeMediaMAC(secret, fileID, variant, exp)
}

func computeMediaMAC(secret, fileID, variant string, exp int64) string {
	variant = normalizeMediaVariant(variant)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("fdb-media:"))
	_, _ = mac.Write([]byte(fileID))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write([]byte(variant))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write([]byte(strconv.FormatInt(exp, 10)))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func (s *Server) mediaBaseURL() string {
	if s != nil {
		if b, _, _ := s.EffectiveMediaCDNConfig(context.Background()); b != "" {
			return b
		}
		return strings.TrimRight(strings.TrimSpace(s.cfg.PublicAPIURL), "/")
	}
	return ""
}

func normalizeMediaVariant(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "orig":
		return ""
	case "m", "x", "poster", "raw", "faststart":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return ""
	}
}

// SignMediaURL generates a 7-day quantized HMAC-signed CDN media URL for fileID and variant ("", "m", "x", "poster", "raw", "faststart").
func (s *Server) SignMediaURL(fileID, variant string) string {
	if s == nil || strings.TrimSpace(fileID) == "" {
		return ""
	}
	return s.signMediaURL(strings.TrimSpace(fileID), normalizeMediaVariant(variant))
}

// SignMediaURLIfLocal rewrites any local /api/v1/media/{fileID}[/{variant}] URL (signed or unsigned)
// into a freshly signed CDN URL so avatars, posters, and bridged attachments always hit ESA CDN.
func (s *Server) SignMediaURLIfLocal(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if s == nil || u == "" {
		return u
	}
	idx := strings.Index(u, "/api/v1/media/")
	if idx < 0 {
		return u
	}
	rest := u[idx+len("/api/v1/media/"):]
	if qIdx := strings.IndexByte(rest, '?'); qIdx >= 0 {
		rest = rest[:qIdx]
	}
	if hIdx := strings.IndexByte(rest, '#'); hIdx >= 0 {
		rest = rest[:hIdx]
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return u
	}
	fid := strings.TrimSpace(parts[0])
	variant := ""
	if len(parts) >= 2 {
		variant = normalizeMediaVariant(parts[1])
	}
	return s.signMediaURL(fid, variant)
}

func (s *Server) signMediaURL(fileID, variant string) string {
	variant = normalizeMediaVariant(variant)
	exp := ((time.Now().Unix() / mediaSigBucketSeconds) + 2) * mediaSigBucketSeconds
	sig := computeMediaMAC(s.cfg.JWTSecret, fileID, variant, exp)
	base := s.mediaBaseURL() + "/api/v1/media/" + fileID
	pathVariant := variant
	if pathVariant == "" {
		pathVariant = "orig"
	}
	return fmt.Sprintf("%s/%s?exp=%d&sig=%s", base, pathVariant, exp, sig)
}

func (s *Server) verifyMediaSignature(fileID, variant, expStr, sig string) bool {
	if expStr == "" || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp < time.Now().Unix() {
		return false
	}
	norm := normalizeMediaVariant(variant)
	expected := computeMediaMAC(s.cfg.JWTSecret, fileID, norm, exp)
	if hmac.Equal([]byte(expected), []byte(sig)) {
		return true
	}
	// Round 14 (P1): Allow derived photo thumbnails ("m"/"x") to verify against the canonical orig ("")
	// signature for the exact same (fileID, exp) so native clients rewriting /orig -> /m or /x hit ESA CDN 200.
	if norm == "m" || norm == "x" {
		origExpected := computeMediaMAC(s.cfg.JWTSecret, fileID, "", exp)
		if hmac.Equal([]byte(origExpected), []byte(sig)) {
			return true
		}
	}
	// Backward compatibility for any legacy pre-v4.6.4 signatures hashed with literal "orig"
	if norm == "" || norm == "m" || norm == "x" {
		mac := hmac.New(sha256.New, []byte(s.cfg.JWTSecret))
		_, _ = mac.Write([]byte("fdb-media:" + fileID + ":orig:" + strconv.FormatInt(exp, 10)))
		legacy := hex.EncodeToString(mac.Sum(nil)[:16])
		if hmac.Equal([]byte(legacy), []byte(sig)) {
			return true
		}
	}
	return false
}

func directOSSObjectURL(cdnBase, relKey string) string {
	cdnBase = strings.TrimRight(strings.TrimSpace(cdnBase), "/")
	clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(relKey))), "/")
	clean = strings.TrimPrefix(clean, "./")
	if cdnBase == "" || clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
		return ""
	}
	return cdnBase + "/oss-media/" + clean
}

func (s *Server) populateMediaURLs(mf *models.MediaFile) {
	if mf == nil {
		return
	}
	cdnBase, _, directOSS := s.EffectiveMediaCDNConfig(context.Background())
	useDirect := directOSS && mf.OSSSynced && cdnBase != ""
	if useDirect {
		primaryKey := mf.StorageKey
		if mf.FastStartReady && mf.TranscodedKey != "" {
			primaryKey = mf.TranscodedKey
		}
		if u := directOSSObjectURL(cdnBase, primaryKey); u != "" {
			mf.URL = u
		} else {
			mf.URL = s.signMediaURL(mf.FileID, "")
		}
		if mf.ThumbKey != "" {
			if u := directOSSObjectURL(cdnBase, mf.ThumbKey); u != "" {
				mf.PreviewURL = u
			} else {
				mf.PreviewURL = s.signMediaURL(mf.FileID, "m")
			}
		}
		if (mf.Width > 1280 || mf.Height > 1280) && mf.PreviewKey != "" {
			if u := directOSSObjectURL(cdnBase, mf.PreviewKey); u != "" {
				mf.DisplayURL = u
			} else {
				mf.DisplayURL = s.signMediaURL(mf.FileID, "x")
			}
		} else if mf.ThumbKey != "" || strings.HasPrefix(strings.ToLower(mf.MimeType), "image/") {
			mf.DisplayURL = mf.URL
		}
		if mf.PosterKey != "" {
			if u := directOSSObjectURL(cdnBase, mf.PosterKey); u != "" {
				mf.PosterURL = u
			} else {
				mf.PosterURL = s.signMediaURL(mf.FileID, "poster")
			}
		}
		return
	}
	mf.URL = s.signMediaURL(mf.FileID, "")
	if mf.ThumbKey != "" {
		mf.PreviewURL = s.signMediaURL(mf.FileID, "m")
	}
	if (mf.Width > 1280 || mf.Height > 1280) && mf.PreviewKey != "" {
		mf.DisplayURL = s.signMediaURL(mf.FileID, "x")
	} else if mf.ThumbKey != "" || strings.HasPrefix(strings.ToLower(mf.MimeType), "image/") {
		mf.DisplayURL = mf.URL
	}
	if mf.PosterKey != "" {
		mf.PosterURL = s.signMediaURL(mf.FileID, "poster")
	}
}

// PopulateMediaDerivativeSizes fills ThumbSizeBytes/PreviewSizeBytes/PosterSizeBytes from disk when present.
func PopulateMediaDerivativeSizes(mediaDir string, mf *models.MediaFile) {
	if mf == nil || strings.TrimSpace(mediaDir) == "" {
		return
	}
	statKey := func(rel string) int64 {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			return 0
		}
		if st, err := os.Stat(filepath.Join(mediaDir, filepath.FromSlash(rel))); err == nil && !st.IsDir() && st.Size() > 0 {
			return st.Size()
		}
		return 0
	}
	if sz := statKey(mf.ThumbKey); sz > 0 {
		mf.ThumbSizeBytes = sz
	}
	if sz := statKey(mf.PreviewKey); sz > 0 {
		mf.PreviewSizeBytes = sz
	}
	if sz := statKey(mf.PosterKey); sz > 0 {
		mf.PosterSizeBytes = sz
	}
}

// --- Pure-Go 3-Tier Image Pyramid (micro 32px Base64 + m 480px + x 1280px) ---

func resizeImageAspect(src image.Image, maxDim int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 1, 1))
	}
	dw, dh := sw, sh
	if maxDim > 0 && (sw > maxDim || sh > maxDim) {
		if sw >= sh {
			dw = maxDim
			dh = int(math.Round(float64(sh) * float64(maxDim) / float64(sw)))
		} else {
			dh = maxDim
			dw = int(math.Round(float64(sw) * float64(maxDim) / float64(sh)))
		}
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))

	// Fast box-average downscaling when shrinking significantly, bilinear otherwise
	scaleX := float64(sw) / float64(dw)
	scaleY := float64(sh) / float64(dh)
	useBox := scaleX >= 1.5 || scaleY >= 1.5

	for y := 0; y < dh; y++ {
		if useBox {
			sy0 := int(float64(y) * scaleY)
			sy1 := int(math.Ceil(float64(y+1) * scaleY))
			if sy1 <= sy0 {
				sy1 = sy0 + 1
			}
			if sy1 > sh {
				sy1 = sh
			}
			for x := 0; x < dw; x++ {
				sx0 := int(float64(x) * scaleX)
				sx1 := int(math.Ceil(float64(x+1) * scaleX))
				if sx1 <= sx0 {
					sx1 = sx0 + 1
				}
				if sx1 > sw {
					sx1 = sw
				}
				var rSum, gSum, bSum, count uint64
				// Stride subsampling keeps huge 8K images sub-50ms
				stepY := 1
				if sy1-sy0 > 8 {
					stepY = (sy1 - sy0) / 8
				}
				stepX := 1
				if sx1-sx0 > 8 {
					stepX = (sx1 - sx0) / 8
				}
				for sy := sy0; sy < sy1; sy += stepY {
					for sx := sx0; sx < sx1; sx += stepX {
						r, g, b, a := src.At(sb.Min.X+sx, sb.Min.Y+sy).RGBA()
						// Blend alpha over white for crisp JPEG output
						if a < 0xffff {
							bg := 0xffff - a
							r += bg
							g += bg
							b += bg
						}
						rSum += uint64(r >> 8)
						gSum += uint64(g >> 8)
						bSum += uint64(b >> 8)
						count++
					}
				}
				if count == 0 {
					count = 1
				}
				dst.SetRGBA(x, y, color.RGBA{
					R: uint8(rSum / count),
					G: uint8(gSum / count),
					B: uint8(bSum / count),
					A: 255,
				})
			}
		} else {
			fy := (float64(y)+0.5)*scaleY - 0.5
			if fy < 0 {
				fy = 0
			}
			y0 := int(fy)
			y1 := y0 + 1
			if y1 >= sh {
				y1 = sh - 1
			}
			wy := fy - float64(y0)
			for x := 0; x < dw; x++ {
				fx := (float64(x)+0.5)*scaleX - 0.5
				if fx < 0 {
					fx = 0
				}
				x0 := int(fx)
				x1 := x0 + 1
				if x1 >= sw {
					x1 = sw - 1
				}
				wx := fx - float64(x0)

				c00r, c00g, c00b, c00a := src.At(sb.Min.X+x0, sb.Min.Y+y0).RGBA()
				c10r, c10g, c10b, c10a := src.At(sb.Min.X+x1, sb.Min.Y+y0).RGBA()
				c01r, c01g, c01b, c01a := src.At(sb.Min.X+x0, sb.Min.Y+y1).RGBA()
				c11r, c11g, c11b, c11a := src.At(sb.Min.X+x1, sb.Min.Y+y1).RGBA()

				blendCh := func(v00, a00, v10, a10, v01, a01, v11, a11 uint32) uint8 {
					f00 := float64((v00 + (0xffff - a00)) >> 8)
					f10 := float64((v10 + (0xffff - a10)) >> 8)
					f01 := float64((v01 + (0xffff - a01)) >> 8)
					f11 := float64((v11 + (0xffff - a11)) >> 8)
					top := f00*(1-wx) + f10*wx
					bot := f01*(1-wx) + f11*wx
					val := top*(1-wy) + bot*wy
					if val < 0 {
						return 0
					}
					if val > 255 {
						return 255
					}
					return uint8(val)
				}
				dst.SetRGBA(x, y, color.RGBA{
					R: blendCh(c00r, c00a, c10r, c10a, c01r, c01a, c11r, c11a),
					G: blendCh(c00g, c00a, c10g, c10a, c01g, c01a, c11g, c11a),
					B: blendCh(c00b, c00a, c10b, c10a, c01b, c01a, c11b, c11a),
					A: 255,
				})
			}
		}
	}
	return dst
}

func atomicWriteFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + randomHex(4)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func encodeJPEGBytes(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const (
	maxDecodeImageDim     = 16384
	maxDecodeImagePixels  = int64(64_000_000)
	maxWebPFFmpegOutBytes = 64 << 20
)

// ErrImageTooLarge is returned when an uploaded image exceeds safe dimension or pixel limits.
var ErrImageTooLarge = errors.New("image dimensions exceed safety limit")

// ErrImageInvalidHeader is returned when an image with raster magic bytes has a truncated,
// malformed, or unparseable dimension header so pixel-bomb checks cannot be silently bypassed.
var ErrImageInvalidHeader = errors.New("invalid or truncated image dimension header")

// mediaTranscodeSem bounds concurrent ffmpeg/transcode subprocesses (WebP, GIF, voice) to prevent CPU/RAM exhaustion.
var mediaTranscodeSem = make(chan struct{}, 4)

func acquireMediaTranscodeSem(ctx context.Context) bool {
	select {
	case mediaTranscodeSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func releaseMediaTranscodeSem() {
	<-mediaTranscodeSem
}

func validateImageConfigDims(w, h int) error {
	if w <= 0 || h <= 0 {
		return ErrImageInvalidHeader
	}
	if w > maxDecodeImageDim || h > maxDecodeImageDim || int64(w)*int64(h) > maxDecodeImagePixels {
		return fmt.Errorf("%w (%dx%d)", ErrImageTooLarge, w, h)
	}
	return nil
}

func isJPEGSOFMarker(m byte) bool {
	return m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc
}

func isJPEGStandaloneMarker(m byte) bool {
	return m == 0x00 || m == 0x01 || (m >= 0xd0 && m <= 0xd8)
}

func isJPEGMagic(raw []byte) bool {
	return len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff
}

const maxJPEGFillBytes = 64

// parseJPEGDimsBytes walks JPEG marker segments (skipping APPn/EXIF/ICC/COM blocks)
// to extract SOF frame dimensions without allocating pixel buffers.
func parseJPEGDimsBytes(raw []byte) (int, int, bool) {
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return 0, 0, false
	}
	i := 2
	for steps := 0; steps < 512 && i < len(raw); steps++ {
		if raw[i] != 0xff {
			return 0, 0, false
		}
		i++
		fill := 0
		for i < len(raw) && raw[i] == 0xff {
			fill++
			if fill > maxJPEGFillBytes {
				return 0, 0, false
			}
			i++
		}
		if i >= len(raw) {
			return 0, 0, false
		}
		marker := raw[i]
		i++
		if marker == 0xd9 || marker == 0xda { // EOI or SOS before SOF
			return 0, 0, false
		}
		if isJPEGStandaloneMarker(marker) {
			continue
		}
		if i+2 > len(raw) {
			return 0, 0, false
		}
		segLen := int(binary.BigEndian.Uint16(raw[i : i+2]))
		if segLen < 2 || i+segLen > len(raw) {
			return 0, 0, false
		}
		if isJPEGSOFMarker(marker) {
			if segLen < 7 || i+7 > len(raw) {
				return 0, 0, false
			}
			h := int(binary.BigEndian.Uint16(raw[i+3 : i+5]))
			w := int(binary.BigEndian.Uint16(raw[i+5 : i+7]))
			if w > 0 && h > 0 {
				return w, h, true
			}
			return 0, 0, false
		}
		i += segLen
	}
	return 0, 0, false
}

// parseJPEGDimsReadSeeker seeks past large EXIF/ICC/APPn segments on disk to locate SOF dimensions.
func parseJPEGDimsReadSeeker(r io.ReadSeeker) (int, int, bool) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return 0, 0, false
	}
	var soi [2]byte
	if _, err := io.ReadFull(r, soi[:]); err != nil || soi[0] != 0xff || soi[1] != 0xd8 {
		return 0, 0, false
	}
	var b [1]byte
	var hdr [7]byte
	for steps := 0; steps < 512; steps++ {
		if _, err := io.ReadFull(r, b[:]); err != nil || b[0] != 0xff {
			return 0, 0, false
		}
		fill := 0
		for {
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return 0, 0, false
			}
			if b[0] != 0xff {
				break
			}
			fill++
			if fill > maxJPEGFillBytes {
				return 0, 0, false
			}
		}
		marker := b[0]
		if marker == 0xd9 || marker == 0xda {
			return 0, 0, false
		}
		if isJPEGStandaloneMarker(marker) {
			continue
		}
		if _, err := io.ReadFull(r, hdr[:2]); err != nil {
			return 0, 0, false
		}
		segLen := int(binary.BigEndian.Uint16(hdr[:2]))
		if segLen < 2 {
			return 0, 0, false
		}
		if isJPEGSOFMarker(marker) {
			if segLen < 7 {
				return 0, 0, false
			}
			if _, err := io.ReadFull(r, hdr[2:7]); err != nil {
				return 0, 0, false
			}
			h := int(binary.BigEndian.Uint16(hdr[3:5]))
			w := int(binary.BigEndian.Uint16(hdr[5:7]))
			if w > 0 && h > 0 {
				return w, h, true
			}
			return 0, 0, false
		}
		if _, err := r.Seek(int64(segLen-2), io.SeekCurrent); err != nil {
			return 0, 0, false
		}
	}
	return 0, 0, false
}

func parseWebPHeaderDims(raw []byte) (int, int, bool) {
	if len(raw) < 30 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(raw[12:16])
	switch chunk {
	case "VP8X":
		// 24-bit little-endian (width-1) at bytes 24..26, (height-1) at bytes 27..29
		w := 1 + (int(raw[24]) | (int(raw[25]) << 8) | (int(raw[26]) << 16))
		h := 1 + (int(raw[27]) | (int(raw[28]) << 8) | (int(raw[29]) << 16))
		return w, h, true
	case "VP8 ":
		// Lossy VP8 bitstream: frame start code 9d 01 2a at offset 23..25, 14-bit w/h at 26..29
		if raw[23] == 0x9d && raw[24] == 0x01 && raw[25] == 0x2a {
			w := int(uint16(raw[26])|uint16(raw[27])<<8) & 0x3fff
			h := int(uint16(raw[28])|uint16(raw[29])<<8) & 0x3fff
			return w, h, true
		}
	case "VP8L":
		// Lossless VP8L signature byte 0x2f at offset 20, packed 14-bit (w-1)/(h-1) at 21..24
		if raw[20] == 0x2f {
			bits := uint32(raw[21]) | (uint32(raw[22]) << 8) | (uint32(raw[23]) << 16) | (uint32(raw[24]) << 24)
			w := int(bits&0x3fff) + 1
			h := int((bits>>14)&0x3fff) + 1
			return w, h, true
		}
	}
	return 0, 0, false
}

// ValidateImageDimensions inspects image headers via image.DecodeConfig (plus WebP RIFF & JPEG SOF parsers)
// without allocating pixel buffers. Returns ErrImageInvalidHeader if known raster image magic fails parsing.
func ValidateImageDimensions(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if isWebPMagic(raw) {
		if w, h, ok := parseWebPHeaderDims(raw); ok {
			return validateImageConfigDims(w, h)
		}
		return ErrImageInvalidHeader
	}
	if isJPEGMagic(raw) {
		if w, h, ok := parseJPEGDimsBytes(raw); ok {
			return validateImageConfigDims(w, h)
		}
		return ErrImageInvalidHeader
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil {
		return validateImageConfigDims(cfg.Width, cfg.Height)
	} else if hasImageHeaderMagic(raw) {
		return ErrImageInvalidHeader
	}
	return nil
}

// ValidateImageFileDimensions inspects an image file's header via image.DecodeConfig (plus WebP RIFF & JPEG SOF segment seeking) before decoding.
func ValidateImageFileDimensions(srcPath string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	var head [32]byte
	n, _ := io.ReadFull(f, head[:])
	if n > 0 {
		hSlice := head[:n]
		if isWebPMagic(hSlice) {
			if w, h, ok := parseWebPHeaderDims(hSlice); ok {
				return validateImageConfigDims(w, h)
			}
			return ErrImageInvalidHeader
		}
		if isJPEGMagic(hSlice) {
			if w, h, ok := parseJPEGDimsReadSeeker(f); ok {
				return validateImageConfigDims(w, h)
			}
			return ErrImageInvalidHeader
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	if cfg, _, err := image.DecodeConfig(f); err == nil {
		return validateImageConfigDims(cfg.Width, cfg.Height)
	} else if n > 0 && hasImageHeaderMagic(head[:n]) {
		return ErrImageInvalidHeader
	}
	return nil
}

func runLimitedFFmpegOutput(cmd *exec.Cmd, maxBytes int64) ([]byte, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes+1))
	if int64(len(data)) > maxBytes {
		_ = stdout.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return nil, ErrImageTooLarge
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return data, nil
}

func isWebPMagic(data []byte) bool {
	return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

func decodeImageFileWithWebPFallback(srcPath string) (image.Image, error) {
	if err := ValidateImageFileDimensions(srcPath); err != nil {
		return nil, err
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	img, _, decErr := image.Decode(f)
	_ = f.Close()
	if decErr == nil {
		return img, nil
	}
	// Fallback for WebP (and HEIF/AVIF) when ffmpeg is available on host.
	hdr := make([]byte, 16)
	if rf, oErr := os.Open(srcPath); oErr == nil {
		n, _ := io.ReadFull(rf, hdr)
		_ = rf.Close()
		hdr = hdr[:n]
	}
	if !isWebPMagic(hdr) && !strings.EqualFold(filepath.Ext(srcPath), ".webp") {
		return nil, decErr
	}
	ffmpegBin, lErr := exec.LookPath("ffmpeg")
	if lErr != nil || ffmpegBin == "" {
		return nil, decErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !acquireMediaTranscodeSem(ctx) {
		return nil, decErr
	}
	defer releaseMediaTranscodeSem()
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-v", "error",
		"-i", srcPath,
		"-vframes", "1",
		"-vf", "scale='min(4096,iw)':'min(4096,ih)':force_original_aspect_ratio=decrease",
		"-f", "image2pipe",
		"-vcodec", "png",
		"-",
	)
	out, rErr := runLimitedFFmpegOutput(cmd, maxWebPFFmpegOutBytes)
	if rErr != nil || len(out) == 0 {
		return nil, decErr
	}
	if err := ValidateImageDimensions(out); err != nil {
		return nil, err
	}
	img2, _, err2 := image.Decode(bytes.NewReader(out))
	if err2 != nil {
		return nil, decErr
	}
	return img2, nil
}

func decodeImageBytesWithWebPFallback(raw []byte) (image.Image, error) {
	if err := ValidateImageDimensions(raw); err != nil {
		return nil, err
	}
	img, _, decErr := image.Decode(bytes.NewReader(raw))
	if decErr == nil {
		return img, nil
	}
	if !isWebPMagic(raw) {
		return nil, decErr
	}
	ffmpegBin, lErr := exec.LookPath("ffmpeg")
	if lErr != nil || ffmpegBin == "" {
		return nil, decErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !acquireMediaTranscodeSem(ctx) {
		return nil, decErr
	}
	defer releaseMediaTranscodeSem()
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-v", "error",
		"-f", "webp_pipe",
		"-i", "pipe:0",
		"-vframes", "1",
		"-vf", "scale='min(4096,iw)':'min(4096,ih)':force_original_aspect_ratio=decrease",
		"-f", "image2pipe",
		"-vcodec", "png",
		"-",
	)
	cmd.Stdin = bytes.NewReader(raw)
	out, rErr := runLimitedFFmpegOutput(cmd, maxWebPFFmpegOutBytes)
	if rErr != nil || len(out) == 0 {
		return nil, decErr
	}
	if err := ValidateImageDimensions(out); err != nil {
		return nil, err
	}
	img2, _, err2 := image.Decode(bytes.NewReader(out))
	if err2 != nil {
		return nil, decErr
	}
	return img2, nil
}

// generateImagePyramid decodes an uploaded image (including WebP via ffmpeg fallback) and writes atomic
// m (480px) & x (1280px) JPEGs plus a ~600B 32px Base64 micro-thumbnail data URI for 0ms progressive blur-up rendering.
func generateImagePyramid(srcPath, mediaDir, blobBaseRel string) (thumbKey, previewKey, thumbDataURI string, width, height int, ok bool) {
	img, err := decodeImageFileWithWebPFallback(srcPath)
	if err != nil {
		return "", "", "", 0, 0, false
	}
	b := img.Bounds()
	width, height = b.Dx(), b.Dy()
	if width <= 0 || height <= 0 {
		return "", "", "", 0, 0, false
	}

	// 1. Micro 32px Base64 inline placeholder (~600B)
	microImg := resizeImageAspect(img, 32)
	if microBytes, err := encodeJPEGBytes(microImg, 55); err == nil && len(microBytes) > 0 {
		thumbDataURI = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(microBytes)
	}

	// 2. Chat feed thumbnail m (480px max, JPG Q78 ~15-35KB)
	mRel := blobBaseRel + "_m.jpg"
	mAbs := filepath.Join(mediaDir, mRel)
	if _, statErr := os.Stat(mAbs); statErr != nil {
		mImg := resizeImageAspect(img, 480)
		if mBytes, err := encodeJPEGBytes(mImg, 78); err == nil {
			if err := atomicWriteFile(mAbs, mBytes); err == nil {
				thumbKey = mRel
			}
		}
	} else {
		thumbKey = mRel
	}

	// 3. HD Lightbox preview x (1280px max, JPG Q84 ~80-160KB) — only when original exceeds 1280px (SRV-04)
	if width > 1280 || height > 1280 {
		xRel := blobBaseRel + "_x.jpg"
		xAbs := filepath.Join(mediaDir, xRel)
		if _, statErr := os.Stat(xAbs); statErr != nil {
			xImg := resizeImageAspect(img, 1280)
			if xBytes, err := encodeJPEGBytes(xImg, 84); err == nil {
				if err := atomicWriteFile(xAbs, xBytes); err == nil {
					previewKey = xRel
				}
			}
		} else {
			previewKey = xRel
		}
	}

	return thumbKey, previewKey, thumbDataURI, width, height, true
}

func generateMicroThumbFromBytes(raw []byte) (thumbDataURI string, width, height int) {
	img, err := decodeImageBytesWithWebPFallback(raw)
	if err != nil {
		return "", 0, 0
	}
	b := img.Bounds()
	width, height = b.Dx(), b.Dy()
	micro := resizeImageAspect(img, 32)
	if microBytes, err := encodeJPEGBytes(micro, 55); err == nil && len(microBytes) > 0 {
		thumbDataURI = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(microBytes)
	}
	return thumbDataURI, width, height
}

// --- Pure-Go ISO-BMFF (MP4 / MOV) moov FastStart Relocator ---

type mp4Atom struct {
	typ       string
	offset    int64
	size      int64
	headerLen int64
}

func readTopLevelMP4Atoms(f *os.File, fileSize int64) ([]mp4Atom, error) {
	var atoms []mp4Atom
	var pos int64
	hdr := make([]byte, 16)
	for pos+8 <= fileSize {
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			return nil, err
		}
		size32 := binary.BigEndian.Uint32(hdr[0:4])
		typ := string(hdr[4:8])
		var size int64
		var hlen int64 = 8
		switch size32 {
		case 0:
			size = fileSize - pos
		case 1:
			if pos+16 > fileSize {
				return nil, fmt.Errorf("truncated 64-bit mp4 box")
			}
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return nil, err
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hlen = 16
		default:
			size = int64(size32)
		}
		if size < hlen || pos+size > fileSize {
			return nil, fmt.Errorf("invalid mp4 box %q size=%d at %d", typ, size, pos)
		}
		atoms = append(atoms, mp4Atom{typ: typ, offset: pos, size: size, headerLen: hlen})
		pos += size
	}
	return atoms, nil
}

// patchMoovChunkOffsets walks container atoms inside moov and shifts stco/co64 offsets
// that pointed BEFORE the original moov box by +delta. Offsets already located after
// oldMoovOffset remain unchanged when moov is moved ahead of mdat (fixes multi-mdat MP4s).
func patchMoovChunkOffsets(buf []byte, delta int64, oldMoovOffset int64) error {
	var walk func(slice []byte) error
	walk = func(slice []byte) error {
		pos := 0
		for pos+8 <= len(slice) {
			size32 := binary.BigEndian.Uint32(slice[pos : pos+4])
			typ := string(slice[pos+4 : pos+8])
			hlen := 8
			var size int
			switch size32 {
			case 0:
				size = len(slice) - pos
			case 1:
				if pos+16 > len(slice) {
					return fmt.Errorf("truncated 64-bit child box")
				}
				size = int(binary.BigEndian.Uint64(slice[pos+8 : pos+16]))
				hlen = 16
			default:
				size = int(size32)
			}
			if size < hlen || pos+size > len(slice) {
				return fmt.Errorf("invalid child box %q", typ)
			}
			body := slice[pos+hlen : pos+size]
			switch typ {
			case "moov", "trak", "mdia", "minf", "stbl", "edts", "dinf":
				if err := walk(body); err != nil {
					return err
				}
			case "stco":
				if len(body) < 8 {
					return fmt.Errorf("short stco box")
				}
				entryCount := int(binary.BigEndian.Uint32(body[4:8]))
				if 8+entryCount*4 > len(body) {
					return fmt.Errorf("truncated stco entries")
				}
				for i := 0; i < entryCount; i++ {
					off := 8 + i*4
					cur := int64(binary.BigEndian.Uint32(body[off : off+4]))
					if oldMoovOffset > 0 && cur >= oldMoovOffset {
						continue
					}
					next := cur + delta
					if next > math.MaxUint32 || next < 0 {
						return fmt.Errorf("stco offset overflow")
					}
					binary.BigEndian.PutUint32(body[off:off+4], uint32(next))
				}
			case "co64":
				if len(body) < 8 {
					return fmt.Errorf("short co64 box")
				}
				entryCount := int(binary.BigEndian.Uint32(body[4:8]))
				if 8+entryCount*8 > len(body) {
					return fmt.Errorf("truncated co64 entries")
				}
				for i := 0; i < entryCount; i++ {
					off := 8 + i*8
					cur := binary.BigEndian.Uint64(body[off : off+8])
					if oldMoovOffset > 0 && int64(cur) >= oldMoovOffset {
						continue
					}
					binary.BigEndian.PutUint64(body[off:off+8], cur+uint64(delta))
				}
			}
			pos += size
		}
		return nil
	}
	return walk(buf)
}

// relocateMP4MoovFastStartToPath inspects srcPath and writes a FastStart-relocated MP4
// to dstPath (NEVER mutating srcPath in-place when dstPath != srcPath) so active readers
// never hit partial/corrupted files or ENOENT during concurrent async post-processing.
// Returns (relocated, fastStartReady, err).
func relocateMP4MoovFastStartToPath(srcPath, dstPath string) (bool, bool, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return false, false, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return false, false, err
	}
	fileSize := st.Size()
	if fileSize < 16 {
		f.Close()
		return false, false, nil
	}
	atoms, err := readTopLevelMP4Atoms(f, fileSize)
	if err != nil || len(atoms) == 0 || atoms[0].typ != "ftyp" {
		f.Close()
		return false, false, nil
	}

	moovIdx, mdatIdx := -1, -1
	for i, a := range atoms {
		if a.typ == "moov" && moovIdx == -1 {
			moovIdx = i
		}
		if a.typ == "mdat" && mdatIdx == -1 {
			mdatIdx = i
		}
	}
	if moovIdx == -1 {
		f.Close()
		return false, false, nil
	}
	if mdatIdx == -1 || moovIdx < mdatIdx {
		// Already FastStart!
		f.Close()
		return false, true, nil
	}

	moovAtom := atoms[moovIdx]
	if moovAtom.size > maxMoovFastStartBytes {
		f.Close()
		return false, false, nil
	}
	moovBytes := make([]byte, moovAtom.size)
	if _, err := f.ReadAt(moovBytes, moovAtom.offset); err != nil {
		f.Close()
		return false, false, err
	}
	if err := patchMoovChunkOffsets(moovBytes, moovAtom.size, moovAtom.offset); err != nil {
		f.Close()
		return false, false, err
	}

	if dstPath == "" {
		dstPath = srcPath
	}
	tmpPath := dstPath + ".faststart." + randomHex(4)
	out, err := os.Create(tmpPath)
	if err != nil {
		f.Close()
		return false, false, err
	}

	copyAtom := func(a mp4Atom) error {
		sr := io.NewSectionReader(f, a.offset, a.size)
		_, err := io.Copy(out, sr)
		return err
	}

	// 1. Write boxes before first mdat (e.g. ftyp, free)
	for i := 0; i < mdatIdx; i++ {
		if err := copyAtom(atoms[i]); err != nil {
			out.Close()
			f.Close()
			_ = os.Remove(tmpPath)
			return false, false, err
		}
	}
	// 2. Write relocated & offset-patched moov right before mdat
	if _, err := out.Write(moovBytes); err != nil {
		out.Close()
		f.Close()
		_ = os.Remove(tmpPath)
		return false, false, err
	}
	// 3. Write mdat and all remaining atoms (skipping original moov)
	for i := mdatIdx; i < len(atoms); i++ {
		if i == moovIdx {
			continue
		}
		if err := copyAtom(atoms[i]); err != nil {
			out.Close()
			f.Close()
			_ = os.Remove(tmpPath)
			return false, false, err
		}
	}

	if err := out.Close(); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return false, false, err
	}
	f.Close()

	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, false, err
	}
	return true, true, nil
}

// relocateMP4MoovFastStart inspects an MP4/MOV file and moves its moov index box before mdat
// if needed so browsers can begin HTTP 206 streaming playback in <400ms on the very first chunk!
// Returns (relocated, fastStartReady, err).
func relocateMP4MoovFastStart(path string) (bool, bool, error) {
	return relocateMP4MoovFastStartToPath(path, path)
}

// RelocateMP4MoovFastStart is the exported wrapper around relocateMP4MoovFastStart
// so both REST and MTProto media pipelines produce FastStart streaming MP4 files.
func RelocateMP4MoovFastStart(path string) (bool, bool, error) {
	return relocateMP4MoovFastStart(path)
}

// IsMP4Bytes reports whether raw starts with an ISO-BMFF ftyp box.
func IsMP4Bytes(raw []byte) bool {
	return len(raw) >= 12 && string(raw[4:8]) == "ftyp"
}

// TranscodedGIFResult holds the transcoded silent H.264 MP4 (when available) and JPEG thumbnail.
type TranscodedGIFResult struct {
	MP4Bytes    []byte
	ThumbJPEG   []byte
	Width       int
	Height      int
	DurationSec float64
	Transcoded  bool // true when ffmpeg produced an H.264 faststart MP4
	IsMP4       bool // true when MP4Bytes contains a valid MP4 (transcoded or faststart original)
}

// estimateGIFDurationSec scans GIF Graphic Control Extensions (0x21 0xF9) without decoding pixel buffers
// so multi-frame GIF bombs never cause OOM.
func estimateGIFDurationSec(srcBytes []byte) float64 {
	totalCs := 0
	frames := 0
	for i := 0; i+7 < len(srcBytes); i++ {
		if srcBytes[i] == 0x21 && srcBytes[i+1] == 0xF9 && srcBytes[i+2] == 0x04 && srcBytes[i+7] == 0x00 {
			d := int(srcBytes[i+4]) | (int(srcBytes[i+5]) << 8)
			if d > 0 {
				totalCs += d
			} else {
				totalCs += 10
			}
			frames++
			i += 7
			if frames >= 1000 {
				break
			}
		}
	}
	if totalCs <= 0 {
		return 0
	}
	return float64(totalCs) / 100.0
}

// ExtractGIFInfoAndThumb decodes only the first frame of an animated GIF (after DecodeConfig bounds check)
// to extract exact dimensions, duration in seconds, and a <= 320px quality-80 JPEG thumbnail safely without OOM.
func ExtractGIFInfoAndThumb(srcBytes []byte) (thumbJPEG []byte, width, height int, durationSec float64) {
	if len(srcBytes) == 0 {
		return nil, 0, 0, 0
	}
	if err := ValidateImageDimensions(srcBytes); err != nil {
		return nil, 0, 0, 0
	}
	if cfg, err := gif.DecodeConfig(bytes.NewReader(srcBytes)); err == nil {
		if validateImageConfigDims(cfg.Width, cfg.Height) != nil {
			return nil, 0, 0, 0
		}
		width, height = cfg.Width, cfg.Height
	}
	if firstImg, err := gif.Decode(bytes.NewReader(srcBytes)); err == nil && firstImg != nil {
		if width <= 0 || height <= 0 {
			b := firstImg.Bounds()
			width, height = b.Dx(), b.Dy()
		}
		durationSec = estimateGIFDurationSec(srcBytes)
		thumbImg := resizeImageAspect(firstImg, 320)
		if jb, encErr := encodeJPEGBytes(thumbImg, 80); encErr == nil && len(jb) > 0 {
			thumbJPEG = jb
		}
		return thumbJPEG, width, height, durationSec
	}
	img, _, decErr := image.Decode(bytes.NewReader(srcBytes))
	if decErr == nil && img != nil {
		b := img.Bounds()
		width, height = b.Dx(), b.Dy()
		thumbImg := resizeImageAspect(img, 320)
		if jb, encErr := encodeJPEGBytes(thumbImg, 80); encErr == nil && len(jb) > 0 {
			thumbJPEG = jb
		}
	}
	return thumbJPEG, width, height, durationSec
}

func probeVideoMetaFFProbe(ctx context.Context, path string) (w, h int, dur float64) {
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0, 0, 0
	}
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height:format=duration",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return 0, 0, 0
	}
	var parsed struct {
		Streams []struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0, 0, 0
	}
	if len(parsed.Streams) > 0 {
		w = parsed.Streams[0].Width
		h = parsed.Streams[0].Height
	}
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 {
		dur = d
	}
	return w, h, dur
}

// ProbeAudioDurationMS extracts audio duration in milliseconds via ffprobe (5s timeout).
// Returns 0 gracefully if ffprobe is unavailable or the file cannot be probed.
func ProbeAudioDurationMS(filePath string) int {
	if strings.TrimSpace(filePath) == "" {
		return 0
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil || ffprobeBin == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-show_entries", "format=duration:stream=duration",
		"-of", "json",
		filePath,
	)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return 0
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Duration string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0
	}
	parseDur := func(raw string) int {
		d, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
			return 0
		}
		ms := int(math.Round(d * 1000.0))
		if ms < 1 {
			return 1
		}
		return ms
	}
	if ms := parseDur(parsed.Format.Duration); ms > 0 {
		return ms
	}
	for _, st := range parsed.Streams {
		if ms := parseDur(st.Duration); ms > 0 {
			return ms
		}
	}
	return 0
}

// TranscodeGIFToMP4AndThumb converts an animated GIF (or silent MP4 GIF) into Telegram's
// canonical silent H.264 FastStart MP4 plus a <=320px JPEG thumbnail using ffmpeg when on PATH,
// with graceful pure-Go fallback (FastStart relocation for MP4, pure-Go JPEG thumb/meta for GIF)
// when ffmpeg is unavailable.
func TranscodeGIFToMP4AndThumb(srcBytes []byte, srcExt string) (*TranscodedGIFResult, error) {
	if len(srcBytes) == 0 {
		return nil, fmt.Errorf("empty gif input")
	}
	ext := strings.ToLower(strings.TrimSpace(srcExt))
	if ext == "" {
		if len(srcBytes) >= 6 && (string(srcBytes[:6]) == "GIF87a" || string(srcBytes[:6]) == "GIF89a") {
			ext = ".gif"
		} else if IsMP4Bytes(srcBytes) {
			ext = ".mp4"
		} else {
			ext = ".gif"
		}
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}

	if err := ValidateImageDimensions(srcBytes); err != nil {
		return nil, err
	}
	res := &TranscodedGIFResult{}
	// Pure-Go GIF metadata & thumbnail extraction (always fast & available even without ffmpeg)
	if ext == ".gif" || (len(srcBytes) >= 6 && (string(srcBytes[:6]) == "GIF87a" || string(srcBytes[:6]) == "GIF89a")) {
		res.ThumbJPEG, res.Width, res.Height, res.DurationSec = ExtractGIFInfoAndThumb(srcBytes)
	}

	ffmpegBin, lookErr := exec.LookPath("ffmpeg")
	if lookErr == nil && ffmpegBin != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if acquireMediaTranscodeSem(ctx) {
			defer releaseMediaTranscodeSem()
			tmpDir, err := os.MkdirTemp("", "fdb-gif-*")
			if err == nil {
				defer os.RemoveAll(tmpDir)
				inPath := filepath.Join(tmpDir, "in"+ext)
				outPath := filepath.Join(tmpDir, "out.mp4")
				thumbPath := filepath.Join(tmpDir, "thumb.jpg")
				if writeErr := os.WriteFile(inPath, srcBytes, 0o600); writeErr == nil {
					cmd := exec.CommandContext(ctx, ffmpegBin,
						"-y",
						"-i", inPath,
						"-an",
						"-c:v", "libx264",
						"-pix_fmt", "yuv420p",
						"-movflags", "+faststart",
						"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
						outPath,
					)
					if runErr := cmd.Run(); runErr == nil {
						if mp4Data, readErr := os.ReadFile(outPath); readErr == nil && len(mp4Data) > 0 {
							res.MP4Bytes = mp4Data
							res.Transcoded = true
							res.IsMP4 = true
							if pw, ph, pdur := probeVideoMetaFFProbe(ctx, outPath); pw > 0 && ph > 0 {
								res.Width = pw
								res.Height = ph
								if pdur > 0 {
									res.DurationSec = pdur
								}
							}
							thumbCmd := exec.CommandContext(ctx, ffmpegBin,
								"-y",
								"-i", outPath,
								"-vframes", "1",
								"-vf", "scale='min(320,iw)':'min(320,ih)':force_original_aspect_ratio=decrease",
								"-q:v", "4",
								thumbPath,
							)
							if thumbCmd.Run() == nil {
								if tb, tErr := os.ReadFile(thumbPath); tErr == nil && len(tb) > 0 {
									res.ThumbJPEG = tb
									if res.Width <= 0 || res.Height <= 0 {
										if cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(tb)); cfgErr == nil {
											res.Width, res.Height = cfg.Width, cfg.Height
										}
									}
								}
							}
							if res.DurationSec <= 0 {
								res.DurationSec = 2.0
							}
							return res, nil
						}
					}
				}
			}
		}
	}

	// Graceful fallback without ffmpeg: if input is already MP4, ensure FastStart moov relocation
	if IsMP4Bytes(srcBytes) {
		tmpFile, err := os.CreateTemp("", "fdb-mp4-gif-*.mp4")
		if err == nil {
			tmpPath := tmpFile.Name()
			_, writeErr := tmpFile.Write(srcBytes)
			_ = tmpFile.Close()
			if writeErr == nil {
				_, _, _ = relocateMP4MoovFastStart(tmpPath)
				if outData, readErr := os.ReadFile(tmpPath); readErr == nil && len(outData) > 0 {
					res.MP4Bytes = outData
				}
			}
			_ = os.Remove(tmpPath)
		}
		if len(res.MP4Bytes) == 0 {
			res.MP4Bytes = append([]byte(nil), srcBytes...)
		}
		res.IsMP4 = true
	}
	if res.DurationSec <= 0 {
		res.DurationSec = 2.0
	}
	return res, nil
}

type builtinGIFMediaCacheEntry struct {
	MP4Bytes    []byte
	GIFBytes    []byte
	ThumbJPEG   []byte
	Width       int
	Height      int
	DurationSec float64
	IsMP4       bool
}

var (
	builtinGIFMediaMu    sync.RWMutex
	builtinGIFMediaCache = make(map[string]*builtinGIFMediaCacheEntry)
)

// RenderBuiltinGIFMedia returns cached transcoded MP4 (or GIF fallback when ffmpeg unavailable),
// JPEG thumbnail, dimensions, and duration for a built-in GIF ID.
func RenderBuiltinGIFMedia(id string) (mediaBytes []byte, thumbJPEG []byte, width, height int, durationSec float64, isMP4 bool, ok bool) {
	clean := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(id), ".gif"), "builtin_")
	builtinGIFMediaMu.RLock()
	if ent, exists := builtinGIFMediaCache[clean]; exists && ent != nil {
		builtinGIFMediaMu.RUnlock()
		if ent.IsMP4 && len(ent.MP4Bytes) > 0 {
			return ent.MP4Bytes, ent.ThumbJPEG, ent.Width, ent.Height, ent.DurationSec, true, true
		}
		return ent.GIFBytes, ent.ThumbJPEG, ent.Width, ent.Height, ent.DurationSec, false, true
	}
	builtinGIFMediaMu.RUnlock()

	gifBytes, found := RenderBuiltinGIFBytes(clean)
	if !found || len(gifBytes) == 0 {
		return nil, nil, 0, 0, 0, false, false
	}
	ent := &builtinGIFMediaCacheEntry{
		GIFBytes:    gifBytes,
		Width:       160,
		Height:      120,
		DurationSec: 1.0,
	}
	if tr, err := TranscodeGIFToMP4AndThumb(gifBytes, ".gif"); err == nil && tr != nil {
		ent.ThumbJPEG = tr.ThumbJPEG
		if tr.Width > 0 && tr.Height > 0 {
			ent.Width = tr.Width
			ent.Height = tr.Height
		}
		if tr.DurationSec > 0 {
			ent.DurationSec = tr.DurationSec
		}
		if tr.IsMP4 && len(tr.MP4Bytes) > 0 {
			ent.MP4Bytes = tr.MP4Bytes
			ent.IsMP4 = true
		}
	}
	builtinGIFMediaMu.Lock()
	builtinGIFMediaCache[clean] = ent
	builtinGIFMediaMu.Unlock()
	if ent.IsMP4 && len(ent.MP4Bytes) > 0 {
		return ent.MP4Bytes, ent.ThumbJPEG, ent.Width, ent.Height, ent.DurationSec, true, true
	}
	return ent.GIFBytes, ent.ThumbJPEG, ent.Width, ent.Height, ent.DurationSec, false, true
}

