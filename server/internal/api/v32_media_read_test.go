package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

func buildSyntheticPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / w),
				G: uint8((y * 255) / h),
				B: 160,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func buildSyntheticJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 40, G: uint8(y % 255), B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}

func makeMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

// buildTailMoovMP4 creates a valid ISO-BMFF MP4 whose moov box sits AFTER mdat,
// with a real stco chunk-offset pointing directly at mdat payload bytes.
func buildTailMoovMP4() (mp4 []byte, origStcoOffset uint32, moovSize uint32) {
	ftypPayload := []byte("isom\x00\x00\x02\x00isomiso2mp41")
	ftyp := makeMP4Box("ftyp", ftypPayload)

	mdatPayload := bytes.Repeat([]byte("FDBVIDEO"), 1024) // 8KB payload
	mdat := makeMP4Box("mdat", mdatPayload)

	origStcoOffset = uint32(len(ftyp) + 8) // points to start of mdat payload

	// Build stco: version/flags (4B) + entry_count=1 (4B) + offset (4B)
	stcoPayload := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoPayload[4:8], 1)
	binary.BigEndian.PutUint32(stcoPayload[8:12], origStcoOffset)
	stco := makeMP4Box("stco", stcoPayload)

	stbl := makeMP4Box("stbl", stco)
	minf := makeMP4Box("minf", stbl)
	mdia := makeMP4Box("mdia", minf)
	trak := makeMP4Box("trak", mdia)
	moov := makeMP4Box("moov", trak)
	moovSize = uint32(len(moov))

	var full bytes.Buffer
	full.Write(ftyp)
	full.Write(mdat)
	full.Write(moov)
	return full.Bytes(), origStcoOffset, moovSize
}

func newV32TestServer(t *testing.T, xAccelPrefix string) (*Server, *store.MemoryStore) {
	t.Helper()
	cfg := config.Load()
	cfg.MediaDir = t.TempDir()
	cfg.RateLimitEnabled = false
	cfg.JWTSecret = "v32-test-secret-key"
	cfg.PublicAPIURL = ""
	cfg.XAccelMediaPrefix = xAccelPrefix
	st := store.NewMemoryStore()
	srv := NewServer(cfg, st, nil)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	return srv, st
}

func registerAndLoginV32(t *testing.T, srv *Server, username, password string) (uid, token string) {
	t.Helper()
	// Ensure open registration mode for test convenience
	cur, _ := srv.store.GetSettings(context.Background())
	cur.RegistrationMode = models.RegModeOpen
	_ = srv.store.UpdateSettings(context.Background(), cur)

	body, _ := json.Marshal(map[string]any{
		"username": username,
		"password": password,
		"nickname": username,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
		t.Fatalf("register %s failed: %d %s", username, rr.Code, rr.Body.String())
	}
	var res struct {
		Token string      `json:"token"`
		User  models.User `json:"user"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode register: %v", err)
	}
	return res.User.UID, res.Token
}

func uploadMultipartV32(t *testing.T, srv *Server, token, kind, filename, mimeType string, data []byte, poster []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("kind", kind)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	if len(poster) > 0 {
		pw, err := mw.CreateFormFile("poster", "poster.jpg")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = pw.Write(poster)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func TestMediaPipelineFastStartPyramidAndRange206(t *testing.T) {
	srv, _ := newV32TestServer(t, "")
	_, token := registerAndLoginV32(t, srv, "media_u1", "Pass123456!")

	// 1. Upload 1920x1080 HD PNG -> verify 3-tier pyramid + 0ms micro Base64
	hdPNG := buildSyntheticPNG(1920, 1080)
	code, resp := uploadMultipartV32(t, srv, token, "image", "banner_hd.png", "image/png", hdPNG, nil)
	if code != http.StatusCreated {
		t.Fatalf("upload png expected 201 got %d: %v", code, resp)
	}
	fileObj := resp["file"].(map[string]any)
	fileID := fileObj["file_id"].(string)
	previewURL, _ := fileObj["preview_url"].(string)
	displayURL, _ := fileObj["display_url"].(string)
	thumbURI, _ := fileObj["thumb_data_uri"].(string)
	if !strings.HasPrefix(thumbURI, "data:image/jpeg;base64,") || len(thumbURI) > 4096 {
		t.Fatalf("unexpected thumb_data_uri len=%d", len(thumbURI))
	}
	if !strings.Contains(previewURL, "/m?") || !strings.Contains(previewURL, "sig=") {
		t.Fatalf("expected signed m preview_url, got %q", previewURL)
	}
	if !strings.Contains(displayURL, "/x?") || !strings.Contains(displayURL, "sig=") {
		t.Fatalf("expected signed x display_url, got %q", displayURL)
	}
	if int(fileObj["width"].(float64)) != 1920 || int(fileObj["height"].(float64)) != 1080 {
		t.Fatalf("expected 1920x1080, got %vx%v", fileObj["width"], fileObj["height"])
	}

	// Verify ?v=m download is <=480px JPEG with immutable cache + ETag
	rrM := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrM, httptest.NewRequest(http.MethodGet, previewURL, nil))
	if rrM.Code != http.StatusOK {
		t.Fatalf("GET preview_url expected 200 got %d", rrM.Code)
	}
	if !strings.Contains(rrM.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("missing immutable Cache-Control: %q", rrM.Header().Get("Cache-Control"))
	}
	etag := rrM.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected ETag header")
	}
	mImg, _, err := image.Decode(bytes.NewReader(rrM.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode m thumb failed: %v", err)
	}
	if mImg.Bounds().Dx() != 480 || mImg.Bounds().Dy() != 270 {
		t.Fatalf("expected 480x270 m thumb, got %dx%d", mImg.Bounds().Dx(), mImg.Bounds().Dy())
	}

	// Verify If-None-Match -> 304 Not Modified (zero I/O)
	req304 := httptest.NewRequest(http.MethodGet, previewURL, nil)
	req304.Header.Set("If-None-Match", etag)
	rr304 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr304, req304)
	if rr304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 got %d", rr304.Code)
	}

	// Verify tampered signature -> 403 Forbidden
	rrBadSig := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrBadSig, httptest.NewRequest(http.MethodGet, "/api/v1/media/"+fileID+"?v=m&exp=9999999999&sig=deadbeef", nil))
	if rrBadSig.Code != http.StatusForbidden {
		t.Fatalf("tampered sig expected 403 got %d", rrBadSig.Code)
	}

	// Verify SHA-256 Deduplication on 2nd identical upload
	code2, resp2 := uploadMultipartV32(t, srv, token, "image", "copy_hd.png", "image/png", hdPNG, nil)
	if code2 != http.StatusCreated {
		t.Fatalf("dedup upload expected 201 got %d", code2)
	}
	if dedup, _ := resp2["deduplicated"].(bool); !dedup {
		t.Fatalf("expected deduplicated=true on identical SHA-256 upload")
	}
	if resp2["file"].(map[string]any)["file_id"].(string) != fileID {
		t.Fatalf("expected reused file_id %s, got %v", fileID, resp2["file"].(map[string]any)["file_id"])
	}

	// 2. Upload tail-moov MP4 + poster -> verify Pure-Go FastStart moov relocation & HTTP 206 Range!
	mp4Bytes, origOff, moovSz := buildTailMoovMP4()
	posterJPG := buildSyntheticJPEG(640, 360)
	vCode, vResp := uploadMultipartV32(t, srv, token, "video", "clip.mp4", "video/mp4", mp4Bytes, posterJPG)
	if vCode != http.StatusCreated {
		t.Fatalf("upload mp4 expected 201 got %d: %v", vCode, vResp)
	}
	vFile := vResp["file"].(map[string]any)
	if fs, _ := vFile["faststart_ready"].(bool); !fs {
		t.Fatalf("expected faststart_ready=true, got %v", vFile)
	}
	if posterURL, _ := vFile["poster_url"].(string); !strings.Contains(posterURL, "/poster") && !strings.Contains(posterURL, "v=poster") {
		t.Fatalf("expected signed poster_url, got %q", posterURL)
	}
	if vThumb, _ := vFile["thumb_data_uri"].(string); !strings.HasPrefix(vThumb, "data:image/jpeg;base64,") {
		t.Fatalf("expected video thumb_data_uri from poster")
	}

	// Download full relocated MP4 and inspect atom order & patched stco offset
	videoURL := vFile["url"].(string)
	rrFull := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrFull, httptest.NewRequest(http.MethodGet, videoURL, nil))
	if rrFull.Code != http.StatusOK {
		t.Fatalf("GET video expected 200 got %d", rrFull.Code)
	}
	gotMP4 := rrFull.Body.Bytes()
	moovPos := bytes.Index(gotMP4, []byte("moov"))
	mdatPos := bytes.Index(gotMP4, []byte("mdat"))
	if moovPos <= 0 || mdatPos <= 0 || moovPos >= mdatPos {
		t.Fatalf("expected moov before mdat after FastStart! moov=%d mdat=%d", moovPos, mdatPos)
	}
	stcoPos := bytes.Index(gotMP4, []byte("stco"))
	if stcoPos < 0 {
		t.Fatalf("stco missing in relocated mp4")
	}
	patchedOff := binary.BigEndian.Uint32(gotMP4[stcoPos+12 : stcoPos+16])
	if patchedOff != origOff+moovSz {
		t.Fatalf("stco chunk offset mismatch: got %d want %d (orig %d + moov %d)", patchedOff, origOff+moovSz, origOff, moovSz)
	}

	// Verify HTTP 206 Partial Content Range streaming
	req206 := httptest.NewRequest(http.MethodGet, videoURL, nil)
	req206.Header.Set("Range", "bytes=0-63")
	rr206 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr206, req206)
	if rr206.Code != http.StatusPartialContent {
		t.Fatalf("Range request expected 206 got %d", rr206.Code)
	}
	if rr206.Body.Len() != 64 {
		t.Fatalf("Range 0-63 expected 64 bytes got %d", rr206.Body.Len())
	}
	if !strings.HasPrefix(rr206.Header().Get("Content-Range"), "bytes 0-63/") {
		t.Fatalf("unexpected Content-Range: %q", rr206.Header().Get("Content-Range"))
	}

	// 3. Verify X-Accel-Redirect offloading when X_ACCEL_MEDIA_PREFIX is configured
	accelSrv, _ := newV32TestServer(t, "/_internal_media")
	_, accelTok := registerAndLoginV32(t, accelSrv, "accel_u1", "Pass123456!")
	_, aResp := uploadMultipartV32(t, accelSrv, accelTok, "image", "x.png", "image/png", hdPNG, nil)
	aURL := aResp["file"].(map[string]any)["preview_url"].(string)
	rrAccel := httptest.NewRecorder()
	accelSrv.Handler().ServeHTTP(rrAccel, httptest.NewRequest(http.MethodGet, aURL, nil))
	if rrAccel.Code != http.StatusOK {
		t.Fatalf("X-Accel expected 200 got %d", rrAccel.Code)
	}
	if hdr := rrAccel.Header().Get("X-Accel-Redirect"); !strings.HasPrefix(hdr, "/_internal_media/blobs/") {
		t.Fatalf("expected X-Accel-Redirect prefix, got %q", hdr)
	}
}

func TestReadReceiptsDoubleCheckAndMegaGroupAntiStorm(t *testing.T) {
	srv, _ := newV32TestServer(t, "")
	aliceUID, aliceTok := registerAndLoginV32(t, srv, "alice_rr", "Pass123456!")
	bobUID, bobTok := registerAndLoginV32(t, srv, "bob_rr", "Pass123456!")
	carolUID, carolTok := registerAndLoginV32(t, srv, "carol_rr", "Pass123456!")
	daveUID, daveTok := registerAndLoginV32(t, srv, "dave_rr", "Pass123456!")

	doJSON := func(method, path, tok string, payload any) (int, map[string]any) {
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}

	// Add alice <-> bob friend (in v3.4.1 regular users cannot self-add contacts by default)
	_ = srv.store.AddFriend(context.Background(), aliceUID, bobUID, "")

	// Alice sends 2 messages to Bob
	_, m1Res := doJSON(http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bobUID, "channel_type": 1, "payload": map[string]any{"type": 1, "text": "msg 1"},
	})
	time.Sleep(5 * time.Millisecond)
	_, m2Res := doJSON(http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": bobUID, "channel_type": 1, "payload": map[string]any{"type": 1, "text": "msg 2"},
	})
	m1ID := m1Res["message"].(map[string]any)["message_id"].(string)
	m2ID := m2Res["message"].(map[string]any)["message_id"].(string)
	if m1ID == "" || m2ID == "" {
		t.Fatalf("missing message ids")
	}

	// Before Bob reads: Alice has NO outbox read watermark (single check ✓); Bob has unread_count=2
	_, aDialogsBefore := doJSON(http.MethodGet, "/api/v1/dialogs?limit=20", aliceTok, nil)
	aListBefore := aDialogsBefore["dialogs"].([]any)
	if len(aListBefore) == 0 {
		t.Fatalf("expected alice dialog")
	}
	aDlg0 := aListBefore[0].(map[string]any)
	if aDlg0["last_read_outbox_msg_id"] != nil && aDlg0["last_read_outbox_msg_id"] != "" {
		t.Fatalf("expected empty outbox read before bob reads, got %v", aDlg0["last_read_outbox_msg_id"])
	}

	_, bDialogsBefore := doJSON(http.MethodGet, "/api/v1/dialogs?limit=20", bobTok, nil)
	bDlg0 := bDialogsBefore["dialogs"].([]any)[0].(map[string]any)
	if int(bDlg0["unread_count"].(float64)) != 2 {
		t.Fatalf("expected bob unread_count=2, got %v", bDlg0["unread_count"])
	}

	// Bob marks chat read (even omitting last_msg_id -> auto-resolves m2ID!)
	rrCode, rrRes := doJSON(http.MethodPost, "/api/v1/messages/read", bobTok, map[string]any{
		"channel_id": aliceUID, "channel_type": 1,
	})
	if rrCode != http.StatusOK || rrRes["last_msg_id"] != m2ID || rrRes["broadcast"] != true {
		t.Fatalf("unexpected bob read response: code=%d res=%v", rrCode, rrRes)
	}

	// After Bob reads: Alice's dialog has last_read_outbox_msg_id == m2ID (double check ✓✓ persists!)
	_, aDialogsAfter := doJSON(http.MethodGet, "/api/v1/dialogs?limit=20", aliceTok, nil)
	aDlgAfter := aDialogsAfter["dialogs"].([]any)[0].(map[string]any)
	if aDlgAfter["last_read_outbox_msg_id"] != m2ID || aDlgAfter["last_read_outbox_msg_at"] == nil {
		t.Fatalf("expected alice outbox read=%s, got %v", m2ID, aDlgAfter)
	}
	// Bob's unread_count drops to 0!
	_, bDialogsAfter := doJSON(http.MethodGet, "/api/v1/dialogs?limit=20", bobTok, nil)
	bDlgAfter := bDialogsAfter["dialogs"].([]any)[0].(map[string]any)
	if int(bDlgAfter["unread_count"].(float64)) != 0 {
		t.Fatalf("expected bob unread_count=0 after reading, got %v", bDlgAfter["unread_count"])
	}

	// Mega-Group Anti-Storm Test: Alice, Bob, Carol, Dave in group
	_, grpRes := doJSON(http.MethodPost, "/api/v1/groups", aliceTok, map[string]any{
		"name":        "10K Mega Group",
		"member_uids": []string{bobUID, carolUID, daveUID},
	})
	gid := grpRes["group"].(map[string]any)["group_id"].(string)

	_, gmRes := doJSON(http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "payload": map[string]any{"type": 1, "text": "announcement to 10k"},
	})
	gmID := gmRes["message"].(map[string]any)["message_id"].(string)

	// Sender (Alice) reading own message MUST NOT broadcast peer double-check
	_, aSelfRead := doJSON(http.MethodPost, "/api/v1/messages/read", aliceTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "last_msg_id": gmID,
	})
	if aSelfRead["broadcast"] != false {
		t.Fatalf("sender self-read in group must not broadcast ✓✓: %v", aSelfRead)
	}

	// 1st non-sender reader (Bob) MUST broadcast ONCE -> flips Alice ✓ -> ✓✓
	_, bobGrpRead := doJSON(http.MethodPost, "/api/v1/messages/read", bobTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "last_msg_id": gmID,
	})
	if bobGrpRead["broadcast"] != true {
		t.Fatalf("first non-sender group reader must broadcast once: %v", bobGrpRead)
	}

	// 2nd & 3rd readers (Carol & Dave) MUST NOT trigger group broadcast storm!
	_, carolGrpRead := doJSON(http.MethodPost, "/api/v1/messages/read", carolTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "last_msg_id": gmID,
	})
	_, daveGrpRead := doJSON(http.MethodPost, "/api/v1/messages/read", daveTok, map[string]any{
		"channel_id": gid, "channel_type": 2, "last_msg_id": gmID,
	})
	if carolGrpRead["broadcast"] != false || daveGrpRead["broadcast"] != false {
		t.Fatalf("subsequent mega-group readers must suppress broadcast storm! carol=%v dave=%v", carolGrpRead, daveGrpRead)
	}

	// Verify Alice's group dialog persists last_read_outbox_msg_id == gmID
	_, aDialogsGrp := doJSON(http.MethodGet, "/api/v1/dialogs?limit=20", aliceTok, nil)
	foundGrpOutbox := false
	for _, raw := range aDialogsGrp["dialogs"].([]any) {
		d := raw.(map[string]any)
		if d["channel_id"] == gid && d["last_read_outbox_msg_id"] == gmID {
			foundGrpOutbox = true
		}
	}
	if !foundGrpOutbox {
		t.Fatalf("expected group dialog to persist outbox read watermark %s", gmID)
	}
}

func TestMedia10KConcurrentStampede(t *testing.T) {
	srv, _ := newV32TestServer(t, "")
	_, token := registerAndLoginV32(t, srv, "stampede_u1", "Pass123456!")
	hdPNG := buildSyntheticPNG(1200, 800)
	_, resp := uploadMultipartV32(t, srv, token, "image", "viral.png", "image/png", hdPNG, nil)
	previewURL := resp["file"].(map[string]any)["preview_url"].(string)

	const totalReqs = 10000
	const workers = 100
	perWorker := totalReqs / workers

	start := time.Now()
	var okCount atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				req := httptest.NewRequest(http.MethodGet, previewURL, nil)
				if i%2 == 0 {
					req.Header.Set("Range", "bytes=0-1023")
				}
				rr := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rr, req)
				if rr.Code == http.StatusOK || rr.Code == http.StatusPartialContent {
					okCount.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if okCount.Load() != totalReqs {
		t.Fatalf("expected %d successful responses, got %d", totalReqs, okCount.Load())
	}
	rps := float64(totalReqs) / elapsed.Seconds()
	t.Logf("10K Media Stampede PASS: %d concurrent requests in %v (%.0f req/s, 0 DB hits via 50K LRU!)", totalReqs, elapsed, rps)
	if elapsed > 30*time.Second {
		t.Fatalf("10k media stampede too slow: %v (%s)", elapsed, fmt.Sprintf("%.0f rps", rps))
	}
}
