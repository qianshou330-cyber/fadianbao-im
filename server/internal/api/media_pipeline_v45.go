package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

// Bounded worker pool (3 workers) for CPU-intensive ffmpeg video transcoding so uploads never OOM/starve the server.
var (
	videoTranscodeSem = make(chan struct{}, 3)

	asyncVideoOnce  sync.Once
	asyncVideoQueue chan VideoPostProcessJob

	// Per-StorageKey serialization mutexes so duplicate concurrent uploads NEVER race on the same path.
	videoKeyMuMapMu sync.Mutex
	videoKeyMuMap   = make(map[string]*sync.Mutex)

	// Shared cross-cache invalidation callback (wired to both api.Server and mtproto.Gateway).
	mediaUpdatedHookMu sync.RWMutex
	mediaUpdatedHooks  []func(*models.MediaFile)
)

// RegisterMediaUpdatedHook registers a process-wide cache invalidation/refresh hook
// invoked whenever media metadata or StorageKey changes (async video post-processing, backfill, inspector).
func RegisterMediaUpdatedHook(fn func(*models.MediaFile)) {
	if fn == nil {
		return
	}
	mediaUpdatedHookMu.Lock()
	mediaUpdatedHooks = append(mediaUpdatedHooks, fn)
	mediaUpdatedHookMu.Unlock()
}

// BroadcastMediaUpdated invokes all registered cache-invalidation callbacks (api.Server + mtproto.Gateway).
func BroadcastMediaUpdated(mf *models.MediaFile) {
	if mf == nil {
		return
	}
	mediaUpdatedHookMu.RLock()
	hooks := make([]func(*models.MediaFile), len(mediaUpdatedHooks))
	copy(hooks, mediaUpdatedHooks)
	mediaUpdatedHookMu.RUnlock()
	for _, fn := range hooks {
		fn(mf)
	}
}

func lockVideoStorageKey(storageKey string) func() {
	if storageKey == "" {
		return func() {}
	}
	videoKeyMuMapMu.Lock()
	if len(videoKeyMuMap) > 10000 {
		// Reclaim map periodically when idle
		for k, mu := range videoKeyMuMap {
			if mu.TryLock() {
				delete(videoKeyMuMap, k)
				mu.Unlock()
			}
		}
	}
	mu, ok := videoKeyMuMap[storageKey]
	if !ok {
		mu = &sync.Mutex{}
		videoKeyMuMap[storageKey] = mu
	}
	videoKeyMuMapMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// VideoPostProcessJob describes an asynchronous background FastStart / lossless remux / H.264 transcode task.
type VideoPostProcessJob struct {
	FileID      string
	MediaDir    string
	BlobBaseRel string
	StorageKey  string
	AbsPath     string
	OrigName    string
	Store       store.Store
	OnUpdated   func(*models.MediaFile)
}

func startAsyncVideoWorkers() {
	asyncVideoOnce.Do(func() {
		asyncVideoQueue = make(chan VideoPostProcessJob, 256)
		for i := 0; i < 3; i++ {
			go func() {
				for job := range asyncVideoQueue {
					runAsyncVideoPostProcessJob(job)
				}
			}()
		}
	})
}

// EnqueueVideoPostProcess queues a large or non-MP4 video for asynchronous background FastStart / remux / transcode
// so upload/send hot-paths ALWAYS complete in <1.5s and never time out on >100MB videos.
func EnqueueVideoPostProcess(job VideoPostProcessJob) bool {
	if job.FileID == "" || job.AbsPath == "" || job.Store == nil {
		return false
	}
	startAsyncVideoWorkers()
	select {
	case asyncVideoQueue <- job:
		return true
	default:
		log.Printf("[media] async video queue full; skipping background transcode for file_id=%s", job.FileID)
		return false
	}
}

func safeCleanupOldMediaPath(ctx context.Context, st store.Store, oldStorageKey, oldAbsPath, newStorageKey, newAbsPath, fileID string) {
	if oldAbsPath == "" || oldAbsPath == newAbsPath || oldStorageKey == "" || oldStorageKey == newStorageKey {
		return
	}
	if st != nil {
		refs, err := st.CountMediaStorageKeyRefs(ctx, oldStorageKey, fileID)
		if err != nil || refs > 0 {
			return
		}
	}
	_ = os.Remove(oldAbsPath)
}

func runAsyncVideoPostProcessJob(job VideoPostProcessJob) {
	unlock := lockVideoStorageKey(job.StorageKey)
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	vres := ProcessUploadedVideo(ctx, job.MediaDir, job.BlobBaseRel, job.StorageKey, job.AbsPath, job.OrigName, true)
	if vres == nil {
		return
	}
	mf, err := job.Store.GetMediaFile(ctx, job.FileID)
	if err != nil || mf == nil {
		return
	}
	// Round 12 (P0-5): NEVER overwrite or delete the active mf.StorageKey / mf.SizeBytes!
	// MTProto upload.getFile relies on immutable StorageKey matching tg.Document.Size already broadcast to clients.
	// Store the transcoded / faststart MP4 separately in mf.TranscodedKey for HTTP streaming.
	derivativesChanged := false
	if vres.StorageKey != "" && vres.StorageKey != mf.StorageKey && vres.StorageKey != mf.TranscodedKey {
		mf.TranscodedKey = vres.StorageKey
		derivativesChanged = true
	}
	if vres.FastStartReady {
		mf.FastStartReady = true
	}
	if mf.PosterKey == "" && vres.PosterKey != "" {
		mf.PosterKey = vres.PosterKey
		derivativesChanged = true
	}
	if mf.ThumbDataURI == "" && vres.ThumbDataURI != "" {
		mf.ThumbDataURI = vres.ThumbDataURI
	}
	if vres.Width > 0 && vres.Height > 0 {
		mf.Width = vres.Width
		mf.Height = vres.Height
	}
	if mf.DurationMS <= 0 && vres.DurationMS > 0 {
		mf.DurationMS = vres.DurationMS
	}
	PopulateMediaDerivativeSizes(job.MediaDir, mf)
	if derivativesChanged {
		// Round 14 (P1): Reset oss_synced=FALSE in DB before persisting new derivative keys so
		// directOSS URLs never point to un-uploaded transcoded/poster objects; OnUpdated uploads to OSS and restores TRUE.
		mf.OSSSynced = false
		mf.LocalEvicted = false
		_ = job.Store.MarkMediaOSSSynced(ctx, mf.FileID, false)
		_ = job.Store.MarkMediaLocalEvicted(ctx, mf.FileID, false)
	}
	if err := job.Store.UpdateMediaFileMetadata(ctx, mf); err != nil {
		return
	}
	if job.OnUpdated != nil {
		job.OnUpdated(mf)
	}
	BroadcastMediaUpdated(mf)
}

// GenerateImagePyramid is the exported unified REST + MTProto 3-tier image pyramid generator.
// Produces _m.jpg (480px), _x.jpg (1280px), 32px blur ThumbDataURI, and image dimensions.
func GenerateImagePyramid(srcPath, mediaDir, blobBaseRel string) (thumbKey, previewKey, thumbDataURI string, width, height int, ok bool) {
	tk, pk, uri, w, h, success := generateImagePyramid(srcPath, mediaDir, blobBaseRel)
	return filepath.ToSlash(tk), filepath.ToSlash(pk), uri, w, h, success
}

// BuildTelegramStrippedThumb encodes img into Telegram's PhotoStrippedSize ("i") binary format:
// [0x01, height, width, ...JPEG SOS scan data without trailing EOI 0xFF 0xD9].
// Using standard Annex-K Quality=20 4:2:0 JPEG encoding matches Telegram Android/iOS/Desktop clients'
// hardcoded Quality=20 stripped JPEG DQT header byte-for-byte.
func BuildTelegramStrippedThumb(img image.Image) []byte {
	if img == nil {
		return nil
	}
	small := resizeImageAspect(img, 40)
	b := small.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > 255 || h > 255 {
		return nil
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, small, &jpeg.Options{Quality: 20}); err != nil {
		return nil
	}
	return stripJPEGToTelegramBytes(buf.Bytes(), w, h)
}

func stripJPEGToTelegramBytes(rawJPEG []byte, w, h int) []byte {
	if len(rawJPEG) < 16 || w <= 0 || h <= 0 || w > 255 || h > 255 {
		return nil
	}
	// Verify SOI marker (0xFF 0xD8).
	if rawJPEG[0] != 0xFF || rawJPEG[1] != 0xD8 {
		return nil
	}
	// Walk JPEG markers cleanly using each segment's 2-byte big-endian length until SOS (0xFF 0xDA).
	scanStart := -1
	for i := 2; i < len(rawJPEG); {
		if rawJPEG[i] != 0xFF {
			return nil
		}
		for i < len(rawJPEG) && rawJPEG[i] == 0xFF {
			i++
		}
		if i >= len(rawJPEG) {
			return nil
		}
		marker := rawJPEG[i]
		i++
		// Standalone markers with no payload length field.
		if marker == 0x00 || marker == 0x01 || marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		// EOI reached before SOS.
		if marker == 0xD9 {
			return nil
		}
		if i+2 > len(rawJPEG) {
			return nil
		}
		segLen := int(binary.BigEndian.Uint16(rawJPEG[i : i+2]))
		if segLen < 2 || i+segLen > len(rawJPEG) {
			return nil
		}
		if marker == 0xDA { // SOS
			scanStart = i + segLen
			break
		}
		i += segLen
	}
	if scanStart < 0 || scanStart >= len(rawJPEG) {
		return nil
	}
	scanEnd := len(rawJPEG)
	if scanEnd >= 2 && rawJPEG[scanEnd-2] == 0xFF && rawJPEG[scanEnd-1] == 0xD9 {
		scanEnd -= 2
	}
	if scanEnd <= scanStart {
		return nil
	}
	out := make([]byte, 3+(scanEnd-scanStart))
	out[0] = 0x01
	out[1] = byte(h)
	out[2] = byte(w)
	copy(out[3:], rawJPEG[scanStart:scanEnd])
	return out
}

// BuildTelegramStrippedThumbFromDataURI converts a stored "data:image/jpeg;base64,..." micro thumbnail
// into Telegram's PhotoStrippedSize ("i") bytes without re-reading the full original image from disk.
func BuildTelegramStrippedThumbFromDataURI(dataURI string) []byte {
	const prefix = "data:image/jpeg;base64,"
	if !strings.HasPrefix(dataURI, prefix) {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURI, prefix))
	if err != nil || len(raw) == 0 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	return BuildTelegramStrippedThumb(img)
}

// FileSHA256 computes the SHA-256 hex digest and exact byte size of a file on disk.
func FileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// VideoProbeInfo captures detailed stream metadata from ffprobe (rotation-aware).
type VideoProbeInfo struct {
	Width      int
	Height     int
	DurationMS int
	CodecName  string
}

func probeVideoStreamDetails(ctx context.Context, path string) VideoProbeInfo {
	return probeVideoStreamDetailsWithTimeout(ctx, path, 8*time.Second)
}

func probeVideoStreamDetailsWithTimeout(ctx context.Context, path string, timeout time.Duration) VideoProbeInfo {
	var info VideoProbeInfo
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil || ffprobeBin == "" {
		return info
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	pCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(pCtx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,codec_name:stream_tags=rotate:stream_side_data=rotation:format=duration",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return info
	}
	var parsed struct {
		Streams []struct {
			Width     int               `json:"width"`
			Height    int               `json:"height"`
			CodecName string            `json:"codec_name"`
			Tags      map[string]string `json:"tags"`
			SideData  []struct {
				Rotation any `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return info
	}
	if len(parsed.Streams) > 0 {
		st := parsed.Streams[0]
		w, h := st.Width, st.Height
		rot := 0
		if rStr, ok := st.Tags["rotate"]; ok {
			rot, _ = strconv.Atoi(strings.TrimSpace(rStr))
		}
		if rot == 0 {
			for _, sd := range st.SideData {
				switch v := sd.Rotation.(type) {
				case float64:
					rot = int(math.Round(v))
				case string:
					rot, _ = strconv.Atoi(strings.TrimSpace(v))
				}
				if rot != 0 {
					break
				}
			}
		}
		absRot := rot
		if absRot < 0 {
			absRot = -absRot
		}
		if absRot%180 == 90 {
			w, h = h, w
		}
		info.Width = w
		info.Height = h
		info.CodecName = strings.ToLower(strings.TrimSpace(st.CodecName))
	}
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 && !math.IsNaN(d) && !math.IsInf(d, 0) {
		info.DurationMS = int(math.Round(d * 1000))
	}
	return info
}

// VideoProcessResult holds post-processed video path, metadata, poster, and faststart status.
type VideoProcessResult struct {
	StorageKey     string
	AbsPath        string
	MimeType       string
	SizeBytes      int64
	SHA256         string
	PosterKey      string
	ThumbDataURI   string
	Width          int
	Height         int
	DurationMS     int
	FastStartReady bool
	Transcoded     bool
}

func extractVideoPosterFast(ctx context.Context, ffmpegBin, mediaDir, blobBaseRel, videoAbs string, timeout time.Duration, res *VideoProcessResult) {
	if ffmpegBin == "" || res == nil {
		return
	}
	posterRel := blobBaseRel + "_poster.jpg"
	posterAbs := filepath.Join(mediaDir, filepath.FromSlash(posterRel))
	if _, statErr := os.Stat(posterAbs); statErr == nil {
		res.PosterKey = filepath.ToSlash(posterRel)
		if raw, rErr := os.ReadFile(posterAbs); rErr == nil && len(raw) > 0 {
			if uri, pw, ph := generateMicroThumbFromBytes(raw); uri != "" {
				res.ThumbDataURI = uri
				if res.Width <= 0 && pw > 0 {
					res.Width = pw
				}
				if res.Height <= 0 && ph > 0 {
					res.Height = ph
				}
			}
		}
		return
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	extractAt := func(ts string) bool {
		pCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		tmpPoster := posterAbs + ".tmp." + randomHex(4) + ".jpg"
		cmd := exec.CommandContext(pCtx, ffmpegBin,
			"-y",
			"-ss", ts,
			"-i", videoAbs,
			"-vframes", "1",
			"-vf", "scale='min(720,iw)':'min(720,ih)':force_original_aspect_ratio=decrease",
			"-q:v", "4",
			tmpPoster,
		)
		if cmd.Run() == nil {
			if data, rErr := os.ReadFile(tmpPoster); rErr == nil && len(data) > 0 {
				_ = os.Remove(tmpPoster)
				if atomicWriteFile(posterAbs, data) == nil {
					res.PosterKey = filepath.ToSlash(posterRel)
					if uri, pw, ph := generateMicroThumbFromBytes(data); uri != "" {
						res.ThumbDataURI = uri
						if res.Width <= 0 && pw > 0 {
							res.Width = pw
						}
						if res.Height <= 0 && ph > 0 {
							res.Height = ph
						}
					}
					return true
				}
			}
		}
		_ = os.Remove(tmpPoster)
		return false
	}
	if !extractAt("00:00:00.500") {
		extractAt("00:00:00")
	}
}

// ProcessUploadedVideoFast runs the Round 10 <1.5s upload hot-path:
//   - strict 3s ffprobe
//   - strict 3s poster extraction (SKIPPED when client already supplied thumb/poster)
//   - pure-Go instant moov FastStart ONLY for tiny <=4MB H.264 .mp4 files
//   - sets needsAsync=true for >4MB MP4s, .mov/.mkv/.avi/.webm, or HEVC/non-H.264 so heavy work
//     runs asynchronously in the bounded background worker queue without ever blocking sendMedia/upload!
func ProcessUploadedVideoFast(ctx context.Context, mediaDir, blobBaseRel, curStorageKey, absPath, origName string, hasClientPoster bool) (*VideoProcessResult, bool) {
	res := &VideoProcessResult{
		StorageKey: curStorageKey,
		AbsPath:    absPath,
	}
	probe := probeVideoStreamDetailsWithTimeout(ctx, absPath, 3*time.Second)
	res.Width = probe.Width
	res.Height = probe.Height
	res.DurationMS = probe.DurationMS

	ext := strings.ToLower(filepath.Ext(origName))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(absPath))
	}
	var fileSize int64
	if st, err := os.Stat(absPath); err == nil {
		fileSize = st.Size()
		res.SizeBytes = fileSize
	}

	if !hasClientPoster {
		if ffmpegBin, _ := exec.LookPath("ffmpeg"); ffmpegBin != "" {
			extractVideoPosterFast(ctx, ffmpegBin, mediaDir, blobBaseRel, absPath, 3*time.Second, res)
		}
	}

	needTranscodeOrRemux := (probe.CodecName != "" && probe.CodecName != "h264") ||
		ext == ".mov" || ext == ".mkv" || ext == ".avi" || ext == ".webm" || ext == ".m4v"

	if !needTranscodeOrRemux && fileSize > 0 && fileSize <= 4<<20 {
		// Small H.264 MP4 (<=4MB): pure-Go moov relocation finishes in <5ms synchronously!
		// Write to a new distinct _fs.mp4 path so we never mutate an existing file in-place.
		fsRel := blobBaseRel + "_fs.mp4"
		fsAbs := filepath.Join(mediaDir, filepath.FromSlash(fsRel))
		if fsAbs == absPath {
			fsRel = blobBaseRel + "_fs2.mp4"
			fsAbs = filepath.Join(mediaDir, filepath.FromSlash(fsRel))
		}
		if changed, fsReady, err := relocateMP4MoovFastStartToPath(absPath, fsAbs); err == nil && fsReady {
			res.FastStartReady = true
			if changed {
				res.StorageKey = filepath.ToSlash(fsRel)
				res.AbsPath = fsAbs
				if sha, sz, sErr := FileSHA256(fsAbs); sErr == nil {
					res.SHA256 = sha
					res.SizeBytes = sz
				}
			}
			return res, false
		}
	}

	// Large MP4 (>4MB) or non-MP4 / HEVC: return immediately and process asynchronously!
	return res, true
}

// ProcessUploadedVideo runs unified video post-processing for BOTH REST and MTProto uploads (and async workers):
// 1. ffprobe (rotation-aware width/height, duration, codec)
// 2. Lossless -c copy -movflags +faststart remux for H.264 .mov/.m4v/.mkv and large H.264 .mp4
// 3. Bounded-semaphore (3 workers) ffmpeg H.264/AAC faststart transcode for HEVC/H.265/non-H.264
// 4. Pure-Go MP4 moov FastStart fallback when ffmpeg is absent
// 5. Server-side 0.5s JPEG poster extraction (fallback 0s) + 32px blur ThumbDataURI.
//
// Round 11 (P0-3): NEVER overwrites absPath in-place and NEVER removes absPath before callers
// commit the new StorageKey to DB; outputs are always written to a new content-addressed path.
func ProcessUploadedVideo(ctx context.Context, mediaDir, blobBaseRel, curStorageKey, absPath, origName string, allowTranscode bool) *VideoProcessResult {
	res := &VideoProcessResult{
		StorageKey: curStorageKey,
		AbsPath:    absPath,
	}
	probe := probeVideoStreamDetails(ctx, absPath)
	res.Width = probe.Width
	res.Height = probe.Height
	res.DurationMS = probe.DurationMS

	ext := strings.ToLower(filepath.Ext(origName))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(absPath))
	}
	var fileSize int64
	if st, err := os.Stat(absPath); err == nil {
		fileSize = st.Size()
	}

	isNonMP4Container := ext == ".mov" || ext == ".m4v" || ext == ".mkv" || ext == ".avi" || ext == ".webm"
	isH264 := probe.CodecName == "h264"
	needLosslessRemux := allowTranscode && isH264 && (ext == ".mov" || ext == ".m4v" || ext == ".mkv" || (ext == ".mp4" && fileSize > 32<<20))
	needFullTranscode := allowTranscode && !needLosslessRemux &&
		((probe.CodecName != "" && probe.CodecName != "h264") || isNonMP4Container)

	cleanBase := strings.TrimSuffix(blobBaseRel, "_fs")
	ffmpegBin, _ := exec.LookPath("ffmpeg")
	if (needLosslessRemux || needFullTranscode) && ffmpegBin != "" {
		select {
		case videoTranscodeSem <- struct{}{}:
			func() {
				defer func() { <-videoTranscodeSem }()
				tCtx, cancel := context.WithTimeout(ctx, 240*time.Second)
				defer cancel()
				tmpOut := filepath.Join(mediaDir, filepath.FromSlash(cleanBase)) + ".x264." + randomHex(4) + ".mp4"

				var args []string
				if needLosslessRemux {
					// Sub-second lossless container remux for H.264 .mov/.m4v/.mkv and >32MB MP4 faststart!
					args = []string{"-y", "-i", absPath, "-c", "copy", "-movflags", "+faststart", tmpOut}
				} else {
					args = []string{
						"-y", "-i", absPath,
						"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p",
						"-c:a", "aac", "-movflags", "+faststart",
						tmpOut,
					}
				}
				cmd := exec.CommandContext(tCtx, ffmpegBin, args...)
				if err := cmd.Run(); err != nil && needLosslessRemux {
					// Audio stream incompatible with mp4 container (e.g. PCM in .mov): keep video copy, transcode audio to AAC
					_ = os.Remove(tmpOut)
					cmd2 := exec.CommandContext(tCtx, ffmpegBin,
						"-y", "-i", absPath,
						"-c:v", "copy", "-c:a", "aac", "-movflags", "+faststart", tmpOut,
					)
					err = cmd2.Run()
					if err != nil {
						_ = os.Remove(tmpOut)
						return
					}
				} else if err != nil {
					_ = os.Remove(tmpOut)
					return
				}
				if st, stErr := os.Stat(tmpOut); stErr == nil && st.Size() > 0 {
					shaHex, sz, shaErr := FileSHA256(tmpOut)
					outRel := cleanBase + "_fs.mp4"
					if shaErr == nil && len(shaHex) >= 12 {
						outRel = cleanBase + "_" + shaHex[:12] + "_fs.mp4"
					}
					outAbs := filepath.Join(mediaDir, filepath.FromSlash(outRel))
					if outAbs == absPath {
						outRel = cleanBase + "_" + randomHex(4) + "_fs.mp4"
						outAbs = filepath.Join(mediaDir, filepath.FromSlash(outRel))
					}
					if os.Rename(tmpOut, outAbs) == nil {
						// NEVER remove absPath here; caller cleans up only after DB update succeeds & refcount==0!
						res.StorageKey = filepath.ToSlash(outRel)
						res.AbsPath = outAbs
						res.MimeType = "video/mp4"
						res.FastStartReady = true
						res.Transcoded = true
						if shaErr == nil {
							res.SHA256 = shaHex
							res.SizeBytes = sz
						}
						reprobe := probeVideoStreamDetails(tCtx, outAbs)
						if reprobe.Width > 0 && reprobe.Height > 0 {
							res.Width = reprobe.Width
							res.Height = reprobe.Height
						}
						if reprobe.DurationMS > 0 {
							res.DurationMS = reprobe.DurationMS
						}
						return
					}
				}
				_ = os.Remove(tmpOut)
			}()
		case <-ctx.Done():
		}
	}

	if !res.Transcoded {
		fsRel := cleanBase + "_fs.mp4"
		fsAbs := filepath.Join(mediaDir, filepath.FromSlash(fsRel))
		if fsAbs == res.AbsPath {
			fsRel = cleanBase + "_" + randomHex(4) + "_fs.mp4"
			fsAbs = filepath.Join(mediaDir, filepath.FromSlash(fsRel))
		}
		if changed, fsReady, err := relocateMP4MoovFastStartToPath(res.AbsPath, fsAbs); err == nil && fsReady {
			res.FastStartReady = true
			if changed {
				res.StorageKey = filepath.ToSlash(fsRel)
				res.AbsPath = fsAbs
			}
		}
	}

	// Recompute SHA-256 and exact size if not already computed above!
	if res.SHA256 == "" || res.SizeBytes <= 0 {
		if sha, sz, err := FileSHA256(res.AbsPath); err == nil {
			res.SHA256 = sha
			res.SizeBytes = sz
		}
	}

	// Extract 0.5s JPEG poster (fallback 0s) when ffmpeg is available.
	if ffmpegBin != "" {
		extractVideoPosterFast(ctx, ffmpegBin, mediaDir, blobBaseRel, res.AbsPath, 15*time.Second, res)
	}

	return res
}

// isOggSMagic reports whether the file at absPath starts with standard Ogg container magic bytes ("OggS").
func isOggSMagic(absPath string) bool {
	f, err := os.Open(absPath)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [4]byte
	n, err := io.ReadFull(f, hdr[:])
	return err == nil && n == 4 && hdr[0] == 'O' && hdr[1] == 'g' && hdr[2] == 'g' && hdr[3] == 'S'
}

// TranscodeVoiceToOgg converts any non-OggS voice note (WebM, M4A, MP4, AAC, WAV, or misnamed .ogg)
// into standard audio/ogg (libopus) so iOS, Android, Windows, and Web clients all play voice messages cleanly.
func TranscodeVoiceToOgg(ctx context.Context, mediaDir, blobBaseRel, absPath, mimeType, origName string) (newStorageKey, newAbsPath, newMime string, size int64, sha string, ok bool) {
	if strings.TrimSpace(absPath) == "" {
		return "", "", "", 0, "", false
	}
	// Already a genuine Ogg container -> no transcode needed.
	if isOggSMagic(absPath) {
		return "", "", "", 0, "", false
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil || ffmpegBin == "" {
		return "", "", "", 0, "", false
	}
	tCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if !acquireMediaTranscodeSem(tCtx) {
		return "", "", "", 0, "", false
	}
	defer releaseMediaTranscodeSem()
	outRel := blobBaseRel + ".ogg"
	outAbs := filepath.Join(mediaDir, filepath.FromSlash(outRel))
	tmpOut := outAbs + ".opus." + randomHex(4) + ".ogg"
	cmd := exec.CommandContext(tCtx, ffmpegBin,
		"-y",
		"-i", absPath,
		"-vn",
		"-c:a", "libopus",
		"-b:a", "32k",
		"-vbr", "on",
		"-application", "voip",
		tmpOut,
	)
	if runErr := cmd.Run(); runErr != nil {
		_ = os.Remove(tmpOut)
		return "", "", "", 0, "", false
	}
	if err := os.Rename(tmpOut, outAbs); err != nil {
		_ = os.Remove(tmpOut)
		return "", "", "", 0, "", false
	}
	shaHex, sz, shaErr := FileSHA256(outAbs)
	if shaErr != nil || sz <= 0 {
		return "", "", "", 0, "", false
	}
	return filepath.ToSlash(outRel), outAbs, "audio/ogg", sz, shaHex, true
}

// handleAdminMediaBackfill serves POST /api/v1/admin/media/backfill, non-destructively generating
// missing thumbnails, video posters, dimensions, and MP4 FastStart relocation for legacy media_files.
func (s *Server) handleAdminMediaBackfill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Limit int `json:"limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}
	files, err := s.store.ListMediaFilesForBackfill(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var updated, skipped, failed int
	for i := range files {
		mf := files[i]
		rel := filepath.ToSlash(filepath.Clean(mf.StorageKey))
		if rel == "" || strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, "/") {
			skipped++
			continue
		}
		absPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(rel))
		if _, statErr := os.Stat(absPath); statErr != nil {
			skipped++
			continue
		}
		ext := filepath.Ext(rel)
		blobBaseRel := strings.TrimSuffix(rel, ext)
		kindLower := strings.ToLower(strings.TrimSpace(mf.Kind))
		mimeLower := strings.ToLower(strings.TrimSpace(mf.MimeType))
		changed := false

		isImage := (strings.HasPrefix(mimeLower, "image/") || kindLower == "image" || kindLower == "photo" || kindLower == "avatar") &&
			mimeLower != "image/svg+xml" && mimeLower != "image/gif" && kindLower != "gif"
		isVideo := strings.HasPrefix(mimeLower, "video/") || kindLower == "video" || kindLower == "video_note" ||
			strings.EqualFold(ext, ".mp4") || strings.EqualFold(ext, ".mov") || strings.EqualFold(ext, ".m4v")

		if isImage {
			if mf.ThumbKey == "" || mf.PreviewKey == "" || mf.ThumbDataURI == "" || mf.Width <= 0 || mf.Height <= 0 {
				if tk, pk, uri, wPx, hPx, ok := GenerateImagePyramid(absPath, s.cfg.MediaDir, blobBaseRel); ok {
					if tk != "" && mf.ThumbKey == "" {
						mf.ThumbKey = tk
						changed = true
					}
					if pk != "" && mf.PreviewKey == "" {
						mf.PreviewKey = pk
						changed = true
					}
					if uri != "" && mf.ThumbDataURI == "" {
						mf.ThumbDataURI = uri
						changed = true
					}
					if wPx > 0 && mf.Width <= 0 {
						mf.Width = wPx
						changed = true
					}
					if hPx > 0 && mf.Height <= 0 {
						mf.Height = hPx
						changed = true
					}
				}
			}
		} else if isVideo {
			oldKey := mf.StorageKey
			oldAbs := absPath
			// Non-destructive backfill: faststart + ffprobe dims + poster (never overwrite codec destructively).
			vres := ProcessUploadedVideo(r.Context(), s.cfg.MediaDir, blobBaseRel, mf.StorageKey, absPath, mf.FileName, false)
			if vres != nil {
				if vres.StorageKey != "" && vres.StorageKey != mf.StorageKey {
					mf.StorageKey = vres.StorageKey
					changed = true
				}
				if vres.MimeType != "" && vres.MimeType != mf.MimeType {
					mf.MimeType = vres.MimeType
					changed = true
				}
				if vres.FastStartReady && !mf.FastStartReady {
					mf.FastStartReady = true
					changed = true
				}
				if vres.SHA256 != "" && vres.SHA256 != mf.SHA256 {
					mf.SHA256 = vres.SHA256
					changed = true
				}
				if vres.SizeBytes > 0 && vres.SizeBytes != mf.SizeBytes {
					mf.SizeBytes = vres.SizeBytes
					changed = true
				}
				if vres.PosterKey != "" && mf.PosterKey == "" {
					mf.PosterKey = vres.PosterKey
					changed = true
				}
				if vres.ThumbDataURI != "" && mf.ThumbDataURI == "" {
					mf.ThumbDataURI = vres.ThumbDataURI
					changed = true
				}
				if vres.Width > 0 && mf.Width <= 0 {
					mf.Width = vres.Width
					changed = true
				}
				if vres.Height > 0 && mf.Height <= 0 {
					mf.Height = vres.Height
					changed = true
				}
				if vres.DurationMS > 0 && mf.DurationMS <= 0 {
					mf.DurationMS = vres.DurationMS
					changed = true
				}
				if changed {
					PopulateMediaDerivativeSizes(s.cfg.MediaDir, &mf)
					mf.OSSSynced = false
					mf.LocalEvicted = false
					_ = s.store.MarkMediaOSSSynced(r.Context(), mf.FileID, false)
					if err := s.store.UpdateMediaFileMetadata(r.Context(), &mf); err != nil {
						failed++
						continue
					}
					s.SyncMediaFileToOSS(r.Context(), &mf)
					s.populateMediaURLs(&mf)
					s.mediaCache.Put(&mf)
					BroadcastMediaUpdated(&mf)
					safeCleanupOldMediaPath(r.Context(), s.store, oldKey, oldAbs, mf.StorageKey, vres.AbsPath, mf.FileID)
					updated++
					continue
				}
			}
		} else if kindLower == "voice" && mf.DurationMS <= 0 {
			if dur := ProbeAudioDurationMS(absPath); dur > 0 {
				mf.DurationMS = dur
				changed = true
			}
		}

		// Also backfill missing derivative byte sizes even when derivative keys already existed.
		prevThumbSz, prevPreviewSz, prevPosterSz := mf.ThumbSizeBytes, mf.PreviewSizeBytes, mf.PosterSizeBytes
		PopulateMediaDerivativeSizes(s.cfg.MediaDir, &mf)
		if mf.ThumbSizeBytes != prevThumbSz || mf.PreviewSizeBytes != prevPreviewSz || mf.PosterSizeBytes != prevPosterSz {
			changed = true
		}

		if !changed {
			if !mf.OSSSynced {
				s.SyncMediaFileToOSS(r.Context(), &mf)
			}
			skipped++
			continue
		}
		mf.OSSSynced = false
		_ = s.store.MarkMediaOSSSynced(r.Context(), mf.FileID, false)
		if err := s.store.UpdateMediaFileMetadata(r.Context(), &mf); err != nil {
			failed++
			continue
		}
		s.SyncMediaFileToOSS(r.Context(), &mf)
		s.populateMediaURLs(&mf)
		s.mediaCache.Put(&mf)
		BroadcastMediaUpdated(&mf)
		updated++
	}

	s.recordAdminAction(r, "media_backfill", "media", "batch", map[string]any{
		"scanned": len(files),
		"updated": updated,
		"skipped": skipped,
		"failed":  failed,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"scanned": len(files),
		"updated": updated,
		"skipped": skipped,
		"failed":  failed,
	})
}

// ProbeVideoHasAudio reports whether path contains an audio stream via ffprobe.
func ProbeVideoHasAudio(ctx context.Context, path string) bool {
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil || ffprobeBin == "" {
		return false
	}
	pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pCtx, ffprobeBin,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_type",
		"-of", "csv=p=0",
		path,
	).Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "audio")
}

// VideoAvatarOptions configures server-side dynamic video avatar normalization (trim, 1:1 crop, cover frame).
type VideoAvatarOptions struct {
	StartSec float64
	EndSec   float64
	CoverSec float64
	CropX    float64 // normalized 0..1 left offset (optional)
	CropY    float64 // normalized 0..1 top offset (optional)
	CropW    float64 // normalized 0..1 width (optional)
	CropH    float64 // normalized 0..1 height (optional)
}

// VideoAvatarResult holds the normalized 640x640 silent faststart H.264 MP4 and extracted static JPEG poster/thumb.
type VideoAvatarResult struct {
	StorageKey   string
	AbsPath      string
	MimeType     string
	SizeBytes    int64
	SHA256       string
	PosterKey    string
	PosterAbs    string
	ThumbKey     string
	ThumbDataURI string
	Width        int
	Height       int
	DurationMS   int
}

// NormalizeVideoAvatar normalizes any uploaded avatar video (.mp4/.mov/.webm/.m4v) via ffmpeg:
//   - enforces duration <= 10.0s (starting at StartSec)
//   - crops 1:1 square (honoring normalized CropX/Y/W/H or centered square) and scales <= 640x640, 30fps
//   - strips audio (-an) completely
//   - encodes Baseline H.264 level 3.1 yuv420p CRF 24 +faststart
//   - extracts a static JPEG poster at CoverSec (default 0.0) + _m.jpg thumb & 32px ThumbDataURI.
func NormalizeVideoAvatar(ctx context.Context, mediaDir, blobBaseRel, srcAbsPath string, opts VideoAvatarOptions) (*VideoAvatarResult, error) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil || ffmpegBin == "" {
		return nil, errors.New("ffmpeg unavailable")
	}
	probe := probeVideoStreamDetails(ctx, srcAbsPath)

	startSec := opts.StartSec
	if startSec < 0 || math.IsNaN(startSec) || math.IsInf(startSec, 0) {
		startSec = 0
	}
	totalSec := float64(probe.DurationMS) / 1000.0
	if totalSec > 0 && startSec >= totalSec {
		startSec = 0
	}
	durSec := 0.0
	if opts.EndSec > startSec && !math.IsNaN(opts.EndSec) && !math.IsInf(opts.EndSec, 0) {
		durSec = opts.EndSec - startSec
	} else if totalSec > startSec {
		durSec = totalSec - startSec
	} else {
		durSec = 10.0
	}
	if durSec <= 0 {
		durSec = 10.0
	}
	if durSec > 10.0 {
		durSec = 10.0
	}

	// Build 1:1 crop + <=640x640 scale + 30fps video filter
	var cropExpr string
	if opts.CropW > 0 && opts.CropH > 0 && probe.Width > 0 && probe.Height > 0 {
		cx := math.Max(0, math.Min(1, opts.CropX))
		cy := math.Max(0, math.Min(1, opts.CropY))
		cw := math.Max(0.05, math.Min(1-cx, opts.CropW))
		ch := math.Max(0.05, math.Min(1-cy, opts.CropH))
		pxW := int(math.Round(cw * float64(probe.Width)))
		pxH := int(math.Round(ch * float64(probe.Height)))
		side := pxW
		if pxH < side {
			side = pxH
		}
		if side < 16 {
			side = min(probe.Width, probe.Height)
		}
		side = side &^ 1
		pxX := int(math.Round(cx * float64(probe.Width)))
		pxY := int(math.Round(cy * float64(probe.Height)))
		if pxX+side > probe.Width {
			pxX = max(0, probe.Width-side)
		}
		if pxY+side > probe.Height {
			pxY = max(0, probe.Height-side)
		}
		cropExpr = fmt.Sprintf("crop=%d:%d:%d:%d", side, side, pxX, pxY)
	} else {
		cropExpr = "crop='min(iw,ih)':'min(iw,ih)'"
	}
	vf := cropExpr + ",scale='min(640,iw)':'min(640,ih)':force_original_aspect_ratio=decrease,scale=trunc(iw/2)*2:trunc(ih/2)*2,fps=30"

	outRel := filepath.ToSlash(blobBaseRel + "_avatar.mp4")
	outAbs := filepath.Join(mediaDir, filepath.FromSlash(outRel))
	if err := os.MkdirAll(filepath.Dir(outAbs), 0o755); err != nil {
		return nil, err
	}
	tmpOut := outAbs + ".tmp." + randomHex(4) + ".mp4"

	args := []string{"-y"}
	if startSec > 0.01 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startSec))
	}
	args = append(args,
		"-i", srcAbsPath,
		"-t", fmt.Sprintf("%.3f", durSec),
		"-vf", vf,
		"-an",
		"-c:v", "libx264",
		"-profile:v", "baseline",
		"-level", "3.1",
		"-pix_fmt", "yuv420p",
		"-crf", "24",
		"-movflags", "+faststart",
		tmpOut,
	)

	select {
	case videoTranscodeSem <- struct{}{}:
		defer func() { <-videoTranscodeSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	tCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if outLog, runErr := exec.CommandContext(tCtx, ffmpegBin, args...).CombinedOutput(); runErr != nil {
		_ = os.Remove(tmpOut)
		return nil, fmt.Errorf("ffmpeg normalize video avatar failed: %w (%s)", runErr, strings.TrimSpace(string(outLog)))
	}
	if err := os.Rename(tmpOut, outAbs); err != nil {
		_ = os.Remove(tmpOut)
		return nil, err
	}

	shaHex, sz, err := FileSHA256(outAbs)
	if err != nil || sz <= 0 {
		return nil, fmt.Errorf("stat normalized video avatar failed: %w", err)
	}
	reprobe := probeVideoStreamDetails(tCtx, outAbs)
	w, h := reprobe.Width, reprobe.Height
	if w <= 0 || h <= 0 {
		w, h = 640, 640
	}
	durMS := reprobe.DurationMS
	if durMS <= 0 {
		durMS = int(math.Round(durSec * 1000))
	}

	// Extract static JPEG poster at coverSec (relative to normalized clip) + _m.jpg thumb & ThumbDataURI.
	coverSec := opts.CoverSec
	if coverSec < 0 || math.IsNaN(coverSec) || math.IsInf(coverSec, 0) {
		coverSec = 0
	}
	if startSec > 0 && coverSec >= startSec && coverSec <= startSec+durSec {
		coverSec = coverSec - startSec
	}
	if coverSec >= durSec {
		coverSec = 0
	}

	posterRel := filepath.ToSlash(blobBaseRel + "_poster.jpg")
	posterAbs := filepath.Join(mediaDir, filepath.FromSlash(posterRel))
	extractCover := func(ts float64) bool {
		pCtx, pCancel := context.WithTimeout(tCtx, 10*time.Second)
		defer pCancel()
		tmpP := posterAbs + ".tmp." + randomHex(4) + ".jpg"
		c := exec.CommandContext(pCtx, ffmpegBin,
			"-y",
			"-ss", fmt.Sprintf("%.3f", ts),
			"-i", outAbs,
			"-vframes", "1",
			"-q:v", "3",
			tmpP,
		)
		if c.Run() == nil {
			if data, rErr := os.ReadFile(tmpP); rErr == nil && len(data) > 0 {
				_ = os.Remove(tmpP)
				if atomicWriteFile(posterAbs, data) == nil {
					return true
				}
			}
		}
		_ = os.Remove(tmpP)
		return false
	}
	hasPoster := extractCover(coverSec)
	if !hasPoster && coverSec > 0 {
		hasPoster = extractCover(0)
	}

	var thumbKey, thumbDataURI string
	if hasPoster {
		if tk, _, uri, _, _, ok := GenerateImagePyramid(posterAbs, mediaDir, blobBaseRel); ok {
			thumbKey = tk
			thumbDataURI = uri
		} else if rawP, rErr := os.ReadFile(posterAbs); rErr == nil {
			thumbDataURI, _, _ = generateMicroThumbFromBytes(rawP)
		}
	}

	res := &VideoAvatarResult{
		StorageKey:   outRel,
		AbsPath:      outAbs,
		MimeType:     "video/mp4",
		SizeBytes:    sz,
		SHA256:       shaHex,
		ThumbKey:     thumbKey,
		ThumbDataURI: thumbDataURI,
		Width:        w,
		Height:       h,
		DurationMS:   durMS,
	}
	if hasPoster {
		res.PosterKey = posterRel
		res.PosterAbs = posterAbs
	}
	return res, nil
}

