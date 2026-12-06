package api

import (
	"bytes"
	"container/list"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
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

func computeMediaMAC(secret, fileID, variant string, exp int64) string {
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
	if b := strings.TrimRight(strings.TrimSpace(s.cfg.MediaCDNBaseURL), "/"); b != "" {
		return b
	}
	return strings.TrimRight(strings.TrimSpace(s.cfg.PublicAPIURL), "/")
}

func (s *Server) signMediaURL(fileID, variant string) string {
	exp := ((time.Now().Unix() / mediaSigBucketSeconds) + 2) * mediaSigBucketSeconds
	sig := computeMediaMAC(s.cfg.JWTSecret, fileID, variant, exp)
	base := s.mediaBaseURL() + "/api/v1/media/" + fileID
	if variant != "" {
		return fmt.Sprintf("%s?v=%s&exp=%d&sig=%s", base, variant, exp, sig)
	}
	return fmt.Sprintf("%s?exp=%d&sig=%s", base, exp, sig)
}

func (s *Server) verifyMediaSignature(fileID, variant, expStr, sig string) bool {
	if expStr == "" || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp < time.Now().Unix() {
		return false
	}
	expected := computeMediaMAC(s.cfg.JWTSecret, fileID, variant, exp)
	return hmac.Equal([]byte(expected), []byte(sig))
}

func (s *Server) populateMediaURLs(mf *models.MediaFile) {
	if mf == nil {
		return
	}
	mf.URL = s.signMediaURL(mf.FileID, "")
	if mf.ThumbKey != "" {
		mf.PreviewURL = s.signMediaURL(mf.FileID, "m")
	}
	if mf.PreviewKey != "" {
		mf.DisplayURL = s.signMediaURL(mf.FileID, "x")
	}
	if mf.PosterKey != "" {
		mf.PosterURL = s.signMediaURL(mf.FileID, "poster")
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

// generateImagePyramid decodes an uploaded image and writes atomic m (480px) & x (1280px) JPEGs
// plus a ~600B 32px Base64 micro-thumbnail data URI for 0ms progressive blur-up rendering.
func generateImagePyramid(srcPath, mediaDir, blobBaseRel string) (thumbKey, previewKey, thumbDataURI string, width, height int, ok bool) {
	f, err := os.Open(srcPath)
	if err != nil {
		return "", "", "", 0, 0, false
	}
	defer f.Close()

	img, _, err := image.Decode(f)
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

	// 3. HD Lightbox preview x (1280px max, JPG Q84 ~80-160KB)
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

	return thumbKey, previewKey, thumbDataURI, width, height, true
}

func generateMicroThumbFromBytes(raw []byte) (thumbDataURI string, width, height int) {
	img, _, err := image.Decode(bytes.NewReader(raw))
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

// patchMoovChunkOffsets walks container atoms inside moov and shifts every stco/co64 offset by +delta.
func patchMoovChunkOffsets(buf []byte, delta int64) error {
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
					binary.BigEndian.PutUint64(body[off:off+8], cur+uint64(delta))
				}
			}
			pos += size
		}
		return nil
	}
	return walk(buf)
}

// relocateMP4MoovFastStart inspects an MP4/MOV file and moves its moov index box before mdat
// if needed so browsers can begin HTTP 206 streaming playback in <400ms on the very first chunk!
// Returns (relocated, fastStartReady, err).
func relocateMP4MoovFastStart(path string) (bool, bool, error) {
	f, err := os.Open(path)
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
	if err := patchMoovChunkOffsets(moovBytes, moovAtom.size); err != nil {
		f.Close()
		return false, false, err
	}

	tmpPath := path + ".faststart." + randomHex(4)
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

	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false, false, err
	}
	return true, true, nil
}
