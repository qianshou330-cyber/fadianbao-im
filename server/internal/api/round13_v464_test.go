package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"
)

func TestRound13CDNHeadersRawFaststartAndPreTranscodeCache(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	srv.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	h := srv.Handler()
	ctx := context.Background()

	// Create fake video files: raw (original) vs faststart (transcoded), simulating a >4MB video.
	rawBytes := []byte("RAW-IMMUTABLE-ORIGINAL-VIDEO-BYTES-0123456789")
	fastBytes := []byte("FASTSTART-TRANSCODED-VIDEO-BYTES")
	rawRel := "r13_vid_raw.mp4"
	fastRel := "r13_vid_fast.mp4"
	if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, rawRel), rawBytes, 0o600); err != nil {
		t.Fatalf("write raw: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srv.cfg.MediaDir, fastRel), fastBytes, 0o600); err != nil {
		t.Fatalf("write faststart: %v", err)
	}

	mf := &models.MediaFile{
		FileID:         "fid_r13_bigvid",
		UploaderUID:    "u_r6_alice",
		Kind:           "video",
		FileName:       "big_clip.mp4",
		MimeType:       "video/mp4",
		StorageKey:     rawRel,
		SizeBytes:      6 << 20, // >4MB triggers pre-transcode 30s cache guard
		FastStartReady: false,
		CreatedAt:      time.Now(),
	}
	if err := st.SaveMediaFile(ctx, mf); err != nil {
		t.Fatalf("SaveMediaFile: %v", err)
	}

	exp := time.Now().Add(time.Hour).Unix()

	// 1. Pre-faststart >4MB video with valid sig on default/orig variant MUST emit Cache-Control: public, max-age=30 (no 7d cache poisoning!)
	//    AND MUST strip Vary + emit Access-Control-Allow-Origin: * even when Origin header is present!
	sigOrig := ComputeMediaMAC(srv.cfg.JWTSecret, mf.FileID, "orig", exp)
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/%s?exp=%d&sig=%s", mf.FileID, exp, sigOrig), nil)
	req.Header.Set("Origin", "https://web.aiwl2027.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("pre-faststart media GET status=%d body=%s", rec.Code, rec.Body.String())
	}
	if vary := rec.Header().Get("Vary"); vary != "" {
		t.Fatalf("P0 REGRESSION: expected empty Vary header on media, got %q", vary)
	}
	if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Fatalf("expected Access-Control-Allow-Origin=*, got %q", acao)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=30" {
		t.Fatalf("P0 REGRESSION: expected 30s Cache-Control for pre-faststart >4MB video, got %q", cc)
	}

	// 2. Explicit variant="raw" on the SAME pre-faststart >4MB video IS immutable (7d cache) and serves rawBytes.
	sigRaw := ComputeMediaMAC(srv.cfg.JWTSecret, mf.FileID, "raw", exp)
	reqRaw := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/%s/raw?exp=%d&sig=%s", mf.FileID, exp, sigRaw), nil)
	reqRaw.Header.Set("Origin", "https://web.aiwl2027.com")
	recRaw := httptest.NewRecorder()
	h.ServeHTTP(recRaw, reqRaw)
	if recRaw.Code != http.StatusOK || !bytes.Equal(recRaw.Body.Bytes(), rawBytes) {
		t.Fatalf("variant=raw mismatch: code=%d body=%q", recRaw.Code, recRaw.Body.String())
	}
	if !strings.Contains(recRaw.Header().Get("Cache-Control"), "604800") || !strings.Contains(recRaw.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected 7d immutable Cache-Control on variant=raw, got %q", recRaw.Header().Get("Cache-Control"))
	}

	// 3. Mark FastStartReady=true with TranscodedKey:
	//    - variant="raw" STILL serves rawBytes (1:1 match with tg.Document.Size!)
	//    - variant="faststart" serves fastBytes!
	//    - default/orig serves fastBytes with 7d immutable Cache-Control!
	mf.FastStartReady = true
	mf.TranscodedKey = fastRel
	_ = st.UpdateMediaFileMetadata(ctx, mf)

	recRawAfter := httptest.NewRecorder()
	h.ServeHTTP(recRawAfter, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/%s/raw?exp=%d&sig=%s", mf.FileID, exp, sigRaw), nil))
	if recRawAfter.Code != http.StatusOK || !bytes.Equal(recRawAfter.Body.Bytes(), rawBytes) {
		t.Fatalf("P0 REGRESSION: variant=raw MUST never substitute TranscodedKey! code=%d body=%q", recRawAfter.Code, recRawAfter.Body.String())
	}

	sigFast := ComputeMediaMAC(srv.cfg.JWTSecret, mf.FileID, "faststart", exp)
	recFast := httptest.NewRecorder()
	h.ServeHTTP(recFast, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/%s/faststart?exp=%d&sig=%s", mf.FileID, exp, sigFast), nil))
	if recFast.Code != http.StatusOK || !bytes.Equal(recFast.Body.Bytes(), fastBytes) {
		t.Fatalf("variant=faststart mismatch: code=%d body=%q", recFast.Code, recFast.Body.String())
	}

	recDefaultAfter := httptest.NewRecorder()
	h.ServeHTTP(recDefaultAfter, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/media/%s?exp=%d&sig=%s", mf.FileID, exp, sigOrig), nil))
	if recDefaultAfter.Code != http.StatusOK || !bytes.Equal(recDefaultAfter.Body.Bytes(), fastBytes) {
		t.Fatalf("default variant after FastStartReady mismatch: code=%d body=%q", recDefaultAfter.Code, recDefaultAfter.Body.String())
	}
	if !strings.Contains(recDefaultAfter.Header().Get("Cache-Control"), "604800") {
		t.Fatalf("expected 7d Cache-Control after FastStartReady=true, got %q", recDefaultAfter.Header().Get("Cache-Control"))
	}

	// 4. Verify Vary stripped + ACAO=* on built-in GIFs, branding files, and builtin stickers.
	gifReq := httptest.NewRequest(http.MethodGet, "/api/v1/gifs/builtin/celebrate.gif", nil)
	gifReq.Header.Set("Origin", "https://web.aiwl2027.com")
	gifRec := httptest.NewRecorder()
	h.ServeHTTP(gifRec, gifReq)
	if gifRec.Code == http.StatusOK {
		if gifRec.Header().Get("Vary") != "" || gifRec.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("builtin gif headers mismatch: Vary=%q ACAO=%q", gifRec.Header().Get("Vary"), gifRec.Header().Get("Access-Control-Allow-Origin"))
		}
	}

	brandDir := filepath.Join(srv.cfg.MediaDir, "branding")
	_ = os.MkdirAll(brandDir, 0o755)
	_ = os.WriteFile(filepath.Join(brandDir, "logo_test.png"), []byte("\x89PNG\r\n\x1a\nfake"), 0o644)
	brandReq := httptest.NewRequest(http.MethodGet, "/uploads/branding/logo_test.png", nil)
	brandReq.Header.Set("Origin", "https://web.aiwl2027.com")
	brandRec := httptest.NewRecorder()
	h.ServeHTTP(brandRec, brandReq)
	if brandRec.Code != http.StatusOK || brandRec.Header().Get("Vary") != "" || brandRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("branding headers mismatch: code=%d Vary=%q ACAO=%q", brandRec.Code, brandRec.Header().Get("Vary"), brandRec.Header().Get("Access-Control-Allow-Origin"))
	}

	// Verify /api/v1/config/public reports version 4.6.4
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public config status=%d", pubRec.Code)
	}
	var pub map[string]any
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pub)
	if pub["version"] != "4.6.22" {
		t.Fatalf("expected version 4.6.22, got %v", pub["version"])
	}
}

func TestRound13OSSMultipartReliabilityFallbackAndAdminAPIs(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Build a full in-memory Alibaba Cloud OSS mock supporting Single PUT, Multipart Upload
	// (Initiate/UploadPart/Complete/Abort), HEAD, GET (with Range + 416), and DELETE.
	var mu sync.Mutex
	objects := map[string][]byte{}
	partsByUpload := map[string]map[int][]byte{}
	uploadKeyByID := map[string]string{}
	var uploadSeq atomic.Int64
	var headCount, getCount, abortCount atomic.Int64
	var failPartNum atomic.Int64

	mockOSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		q := r.URL.Query()
		switch r.Method {
		case http.MethodPost:
			if _, isInit := q["uploads"]; isInit {
				uid := fmt.Sprintf("up-%d", uploadSeq.Add(1))
				mu.Lock()
				partsByUpload[uid] = map[int][]byte{}
				uploadKeyByID[uid] = key
				mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", uid)
				return
			}
			if uid := q.Get("uploadId"); uid != "" {
				bodyBytes, _ := io.ReadAll(r.Body)
				var comp struct {
					Parts []struct {
						PartNumber int    `xml:"PartNumber"`
						ETag       string `xml:"ETag"`
					} `xml:"Part"`
				}
				_ = xml.Unmarshal(bodyBytes, &comp)
				sort.Slice(comp.Parts, func(i, j int) bool { return comp.Parts[i].PartNumber < comp.Parts[j].PartNumber })
				mu.Lock()
				pm := partsByUpload[uid]
				var assembled bytes.Buffer
				for _, p := range comp.Parts {
					assembled.Write(pm[p.PartNumber])
				}
				objects[uploadKeyByID[uid]] = assembled.Bytes()
				delete(partsByUpload, uid)
				delete(uploadKeyByID, uid)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprint(w, "<CompleteMultipartUploadResult><ETag>\"complete-etag\"</ETag></CompleteMultipartUploadResult>")
				return
			}
		case http.MethodPut:
			if uid := q.Get("uploadId"); uid != "" {
				pn, _ := strconv.Atoi(q.Get("partNumber"))
				if int64(pn) == failPartNum.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				if partsByUpload[uid] != nil {
					partsByUpload[uid][pn] = data
				}
				mu.Unlock()
				w.Header().Set("ETag", fmt.Sprintf("\"etag-part-%d\"", pn))
				w.WriteHeader(http.StatusOK)
				return
			}
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = data
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if uid := q.Get("uploadId"); uid != "" {
				abortCount.Add(1)
				mu.Lock()
				delete(partsByUpload, uid)
				delete(uploadKeyByID, uid)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Lock()
			delete(objects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case http.MethodHead:
			headCount.Add(1)
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			getCount.Add(1)
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				parts := strings.SplitN(spec, "-", 2)
				start, _ := strconv.Atoi(parts[0])
				end := len(data) - 1
				if len(parts) == 2 && parts[1] != "" {
					end, _ = strconv.Atoi(parts[1])
				}
				if start >= len(data) || start > end {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if end >= len(data) {
					end = len(data) - 1
				}
				slice := data[start : end+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		}
	}))
	defer mockOSS.Close()

	mockTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = "http"
		cloned.URL.Host = strings.TrimPrefix(mockOSS.URL, "http://")
		return mockOSS.Client().Transport.RoundTrip(cloned)
	})
	ossStore := NewMediaObjectStore(&ossRuntimeConfig{
		Bucket:          "fdb-test-bucket",
		Region:          "cn-hongkong",
		Endpoint:        "oss-cn-hongkong.aliyuncs.com",
		AccessKeyID:     "AKID_TEST",
		AccessKeySecret: "SECRET_TEST",
	}, &http.Client{Transport: mockTransport})
	srv.mediaOSS = ossStore

	// 1. Multipart upload (>threshold) reassembles cleanly AND failure aborts cleanly.
	origThresh := ossMultipartThresholdBytes
	origPart := ossMultipartPartSize
	ossMultipartThresholdBytes = 100
	ossMultipartPartSize = 40
	defer func() {
		ossMultipartThresholdBytes = origThresh
		ossMultipartPartSize = origPart
	}()

	bigPayload := bytes.Repeat([]byte("ABCDEFGH"), 20) // 160 bytes -> 4 parts of 40 bytes
	bigFile := filepath.Join(srv.cfg.MediaDir, "multi_ok.bin")
	_ = os.WriteFile(bigFile, bigPayload, 0o600)
	if err := ossStore.PutFile(ctx, "multi_ok.bin", bigFile, "application/octet-stream"); err != nil {
		t.Fatalf("multipart PutFile failed: %v", err)
	}
	mu.Lock()
	gotBig := append([]byte(nil), objects["media/multi_ok.bin"]...)
	mu.Unlock()
	if !bytes.Equal(gotBig, bigPayload) {
		t.Fatalf("multipart reassembly mismatch: got %d bytes want %d", len(gotBig), len(bigPayload))
	}

	failPartNum.Store(2)
	if err := ossStore.PutFile(ctx, "multi_abort.bin", bigFile, "application/octet-stream"); err == nil {
		t.Fatalf("expected multipart PutFile error when part 2 fails")
	}
	failPartNum.Store(0)
	if abortCount.Load() == 0 {
		t.Fatalf("expected AbortMultipartUpload to be called on part upload failure")
	}

	// 2. SyncMediaFileToOSS race safety + Admin OSS status & retry APIs.
	unsyncedRel := "unsynced_retry.bin"
	unsyncedData := []byte("RETRY-SELF-HEAL-PAYLOAD")
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, unsyncedRel), unsyncedData, 0o600)
	mfUnsynced := &models.MediaFile{
		FileID:      "fid_r13_unsynced",
		UploaderUID: "u_r6_alice",
		Kind:        "file",
		FileName:    "retry.bin",
		MimeType:    "application/octet-stream",
		StorageKey:  unsyncedRel,
		SizeBytes:   int64(len(unsyncedData)),
		OSSSynced:   false,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveMediaFile(ctx, mfUnsynced)

	// Verify concurrent reads/writes on caller's struct while SyncMediaFileToOSS runs asynchronously do NOT race!
	srv.SyncMediaFileToOSS(ctx, mfUnsynced)
	mfUnsynced.FileName = "caller-mutated-safely.bin"
	time.Sleep(100 * time.Millisecond)

	// Create a second unsynced row and test GET /api/v1/admin/media/oss-status + POST /api/v1/admin/media/oss-retry!
	unsyncedRel2 := "unsynced_retry2.bin"
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, unsyncedRel2), []byte("BATCH-RETRY-2"), 0o600)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fid_r13_unsynced2",
		UploaderUID: "u_r6_alice",
		Kind:        "file",
		FileName:    "retry2.bin",
		MimeType:    "application/octet-stream",
		StorageKey:  unsyncedRel2,
		SizeBytes:   13,
		OSSSynced:   false,
		CreatedAt:   time.Now(),
	})

	statusRec := doReq(t, h, http.MethodGet, "/api/v1/admin/media/oss-status", adminTok, nil)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET oss-status code=%d body=%s", statusRec.Code, statusRec.Body.String())
	}
	var stResp struct {
		OSSEnabled    bool   `json:"oss_enabled"`
		Bucket        string `json:"bucket"`
		UnsyncedMedia int64  `json:"unsynced_media"`
	}
	_ = json.Unmarshal(statusRec.Body.Bytes(), &stResp)
	if !stResp.OSSEnabled || stResp.Bucket != "fdb-test-bucket" || stResp.UnsyncedMedia < 1 {
		t.Fatalf("unexpected oss-status: %+v", stResp)
	}

	retryRec := doReq(t, h, http.MethodPost, "/api/v1/admin/media/oss-retry", adminTok, nil)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("POST oss-retry code=%d body=%s", retryRec.Code, retryRec.Body.String())
	}
	var rtResp struct {
		Synced    int   `json:"synced"`
		Remaining int64 `json:"remaining"`
	}
	_ = json.Unmarshal(retryRec.Body.Bytes(), &rtResp)
	if rtResp.Synced < 1 || rtResp.Remaining != 0 {
		t.Fatalf("expected oss-retry to heal unsynced media, got %+v", rtResp)
	}

	// 3. handleMediaDownload OSS fallback fixes:
	//    (a) Evicted _m MUST fetch _m from OSS BEFORE falling back to local origPath!
	//    (b) HEAD MUST call OSS HeadObject (NOT GetObject)!
	//    (c) Out-of-range Range request MUST return 416 (NOT 404)!
	origData := []byte("ORIGINAL-LOCAL-IMAGE-BYTES")
	thumbData := []byte("OSS-THUMB-M-BYTES")
	_ = os.WriteFile(filepath.Join(srv.cfg.MediaDir, "img_orig.jpg"), origData, 0o600)
	mu.Lock()
	objects["media/img_thumb_m.jpg"] = thumbData
	objects["media/img_evicted.bin"] = []byte("EVICTED-10")
	mu.Unlock()

	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:         "fid_r13_thumb_evict",
		UploaderUID:    "u_r6_alice",
		Kind:           "image",
		FileName:       "photo.jpg",
		MimeType:       "image/jpeg",
		StorageKey:     "img_orig.jpg",
		ThumbKey:       "img_thumb_m.jpg", // missing on local SSD, present in OSS!
		SizeBytes:      int64(len(origData)),
		ThumbSizeBytes: int64(len(thumbData)),
		OSSSynced:      true,
		CreatedAt:      time.Now(),
	})
	recM := doReq(t, h, http.MethodGet, "/api/v1/media/fid_r13_thumb_evict/m", aliceTok, nil)
	if recM.Code != http.StatusOK || !bytes.Equal(recM.Body.Bytes(), thumbData) {
		t.Fatalf("P0 REGRESSION: evicted _m should fetch from OSS before local origPath! code=%d body=%q", recM.Code, recM.Body.String())
	}
	// Let recM's async local-SSD backfill finish before asserting HEAD causes 0 OSS GETs.
	for dl := time.Now().Add(time.Second); time.Now().Before(dl); {
		if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir, "img_thumb_m.jpg")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fid_r13_evicted",
		UploaderUID: "u_r6_alice",
		Kind:        "file",
		FileName:    "evicted.bin",
		MimeType:    "application/octet-stream",
		StorageKey:  "img_evicted.bin", // missing on local SSD, present in OSS
		SizeBytes:   10,
		OSSSynced:   true,
		CreatedAt:   time.Now(),
	})
	beforeHead := headCount.Load()
	beforeGet := getCount.Load()
	recHead := doReq(t, h, http.MethodHead, "/api/v1/media/fid_r13_evicted", aliceTok, nil)
	if recHead.Code != http.StatusOK {
		t.Fatalf("HEAD evicted media failed: %d", recHead.Code)
	}
	if headCount.Load() <= beforeHead || getCount.Load() != beforeGet {
		t.Fatalf("expected HEAD to invoke OSS HeadObject without GetObject: headDelta=%d getDelta=%d",
			headCount.Load()-beforeHead, getCount.Load()-beforeGet)
	}

	req416 := httptest.NewRequest(http.MethodGet, "/api/v1/media/fid_r13_evicted", nil)
	req416.Header.Set("Authorization", "Bearer "+aliceTok)
	req416.Header.Set("Range", "bytes=999-1024")
	rec416 := httptest.NewRecorder()
	h.ServeHTTP(rec416, req416)
	if rec416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected HTTP 416 passthrough from OSS, got %d", rec416.Code)
	}

	// 4. Singleflight backfill dedup: 8 concurrent calls for same missing local key trigger at most 1 OSS GET!
	mu.Lock()
	objects["media/sf_key.bin"] = []byte("SINGLEFLIGHT-DATA")
	mu.Unlock()
	sfLocal := filepath.Join(srv.cfg.MediaDir, "sf_key.bin")
	beforeSF := getCount.Load()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ossStore.TriggerLocalCacheBackfill("sf_key.bin", sfLocal)
		}()
	}
	wg.Wait()
	// Wait briefly for background backfill goroutine to complete
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sfLocal); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := getCount.Load() - beforeSF; got != 1 {
		t.Fatalf("expected singleflight backfill to perform exactly 1 OSS GET, got %d", got)
	}

	// 5. Branding logo (.tgs) OSS upload + OSS fallback when local file is deleted.
	var tgsBuf bytes.Buffer
	gzw := gzip.NewWriter(&tgsBuf)
	_, _ = gzw.Write([]byte(`{"v":"5.5.2","fr":30,"ip":0,"op":30,"w":512,"h":512,"layers":[]}`))
	_ = gzw.Close()
	tgsBytes := tgsBuf.Bytes()

	var brandBody bytes.Buffer
	mw := multipart.NewWriter(&brandBody)
	fw, _ := mw.CreateFormFile("file", "brand_logo.tgs")
	_, _ = fw.Write(tgsBytes)
	_ = mw.Close()
	upBrandReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/settings/login-logo", &brandBody)
	upBrandReq.Header.Set("Authorization", "Bearer "+adminTok)
	upBrandReq.Header.Set("Content-Type", mw.FormDataContentType())
	upBrandRec := httptest.NewRecorder()
	h.ServeHTTP(upBrandRec, upBrandReq)
	if upBrandRec.Code != http.StatusOK {
		t.Fatalf("branding upload failed: %d %s", upBrandRec.Code, upBrandRec.Body.String())
	}
	var brandUpResp struct {
		LoginLogoTgsURL string `json:"login_logo_tgs_url"`
	}
	_ = json.Unmarshal(upBrandRec.Body.Bytes(), &brandUpResp)
	brandFile := filepath.Base(brandUpResp.LoginLogoTgsURL)
	if brandFile == "" || brandFile == "." {
		t.Fatalf("missing login_logo_tgs_url in response: %s", upBrandRec.Body.String())
	}
	_ = os.Remove(filepath.Join(srv.cfg.MediaDir, "branding", brandFile))
	getBrandRec := httptest.NewRecorder()
	h.ServeHTTP(getBrandRec, httptest.NewRequest(http.MethodGet, "/uploads/branding/"+brandFile, nil))
	if getBrandRec.Code != http.StatusOK || !bytes.Equal(getBrandRec.Body.Bytes(), tgsBytes) {
		t.Fatalf("expected branding OSS fallback 200 exact bytes, got code=%d len=%d", getBrandRec.Code, getBrandRec.Body.Len())
	}

	// 6. Dynamic multi-CDN media_cdn_urls[] + media_cdn_direct_oss_enabled (/oss-media/<relKey>)!
	updRec := doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"media_cdn_urls":               []string{"https://cdn1.aiwl2027.com", "https://cdn2.aiwl2027.com"},
		"media_cdn_direct_oss_enabled": true,
	})
	if updRec.Code != http.StatusOK {
		t.Fatalf("update settings CDN failed: %d %s", updRec.Code, updRec.Body.String())
	}
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", "", nil)
	var pubCfg struct {
		MediaCDNBaseURL          string   `json:"media_cdn_base_url"`
		MediaCDNURLs             []string `json:"media_cdn_urls"`
		MediaCDNDirectOSSEnabled bool     `json:"media_cdn_direct_oss_enabled"`
	}
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubCfg)
	if pubCfg.MediaCDNBaseURL != "https://cdn1.aiwl2027.com" || len(pubCfg.MediaCDNURLs) != 2 || !pubCfg.MediaCDNDirectOSSEnabled {
		t.Fatalf("unexpected public multi-CDN config: %+v", pubCfg)
	}
	mfDirect := &models.MediaFile{
		FileID:     "fid_r13_direct",
		StorageKey: "2026/12/direct.jpg",
		OSSSynced:  true,
	}
	srv.populateMediaURLs(mfDirect)
	if !strings.HasPrefix(mfDirect.URL, "https://cdn1.aiwl2027.com/oss-media/2026/12/direct.jpg") {
		t.Fatalf("expected direct ESA->OSS /oss-media/ URL when enabled & synced, got %q", mfDirect.URL)
	}

	// 7. Signed URLs on Saved GIFs & Stories!
	saveGifRec := doReq(t, h, http.MethodPost, "/api/v1/gifs/saved", aliceTok, map[string]any{
		"gif_id": "gif_r13_1",
		"url":    "/api/v1/media/fid_r13_evicted",
		"width":  200,
		"height": 200,
	})
	if saveGifRec.Code != http.StatusOK {
		t.Fatalf("save gif failed: %d %s", saveGifRec.Code, saveGifRec.Body.String())
	}
	listGifRec := doReq(t, h, http.MethodGet, "/api/v1/gifs/saved", aliceTok, nil)
	if !strings.Contains(listGifRec.Body.String(), "sig=") {
		t.Fatalf("expected saved GIF URL to be HMAC-signed, got %s", listGifRec.Body.String())
	}

	storyRec := doReq(t, h, http.MethodPost, "/api/v1/stories", aliceTok, map[string]any{
		"media_url":  "/api/v1/media/fid_r13_evicted",
		"media_type": "image",
		"caption":    "hello story",
	})
	if storyRec.Code != http.StatusOK && storyRec.Code != http.StatusCreated {
		t.Fatalf("create story failed: %d %s", storyRec.Code, storyRec.Body.String())
	}
	listStoryRec := doReq(t, h, http.MethodGet, "/api/v1/stories/feed", aliceTok, nil)
	if listStoryRec.Code != http.StatusOK || !strings.Contains(listStoryRec.Body.String(), "sig=") {
		t.Fatalf("expected story media_url to be HMAC-signed, got code=%d body=%s", listStoryRec.Code, listStoryRec.Body.String())
	}
}

func TestRound13AntiBombSecurityMiniAppTicketAndLegalPages(t *testing.T) {
	srv, st, adminTok, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. Anti-bomb: >4096 runes text -> 400 MESSAGE_TOO_LONG
	recLongText := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"msg_type":     models.MsgTypeText,
		"payload":      map[string]any{"text": strings.Repeat("电", 4097)},
	})
	if recLongText.Code != http.StatusBadRequest || !strings.Contains(recLongText.Body.String(), "MESSAGE_TOO_LONG") {
		t.Fatalf("expected 400 MESSAGE_TOO_LONG for >4096 text, got %d %s", recLongText.Code, recLongText.Body.String())
	}

	// 2. Anti-bomb: >1024 runes media caption -> 400 MESSAGE_TOO_LONG
	recLongCap := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"msg_type":     models.MsgTypeImage,
		"payload":      map[string]any{"file_id": "fid_1", "text": strings.Repeat("图", 1025)},
	})
	if recLongCap.Code != http.StatusBadRequest || !strings.Contains(recLongCap.Body.String(), "MESSAGE_TOO_LONG") {
		t.Fatalf("expected 400 MESSAGE_TOO_LONG for >1024 caption, got %d %s", recLongCap.Code, recLongCap.Body.String())
	}

	// 3. Anti-bomb: >100 entities, out-of-bounds offset/length, and javascript:/data:/file: schemes rejected; https/fdb/mailto allowed!
	tooManyEnts := make([]map[string]any, 101)
	for i := range tooManyEnts {
		tooManyEnts[i] = map[string]any{"type": "bold", "offset": 0, "length": 1}
	}
	recTooManyEnts := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"msg_type":     models.MsgTypeText,
		"payload":      map[string]any{"text": "hello world", "entities": tooManyEnts},
	})
	if recTooManyEnts.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 101 entities, got %d", recTooManyEnts.Code)
	}

	for _, badURL := range []string{"javascript:alert(1)", "data:text/html,<script>", "file:///etc/passwd"} {
		recBadScheme := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id":   "u_r6_bob",
			"channel_type": 1,
			"msg_type":     models.MsgTypeText,
			"payload": map[string]any{
				"text":     "click",
				"entities": []map[string]any{{"type": "text_url", "offset": 0, "length": 5, "url": badURL}},
			},
		})
		if recBadScheme.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 rejecting disallowed scheme %q, got %d", badURL, recBadScheme.Code)
		}
	}

	for _, goodURL := range []string{"https://aiwl2027.com", "http://aiwl2027.com", "fdb://open", "mailto:hi@aiwl2027.com"} {
		recGood := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id":   "u_r6_bob",
			"channel_type": 1,
			"msg_type":     models.MsgTypeText,
			"payload": map[string]any{
				"text":     "click",
				"entities": []map[string]any{{"type": "text_url", "offset": 0, "length": 5, "url": goodURL}},
			},
		})
		if recGood.Code != http.StatusOK {
			t.Fatalf("expected 200 allowing scheme %q, got %d %s", goodURL, recGood.Code, recGood.Body.String())
		}
	}

	// 4. Anti-bomb: >64KB JSON body rejected!
	hugeJSON := fmt.Sprintf(`{"channel_id":"u_r6_bob","channel_type":1,"msg_type":1,"payload":{"text":"ok","pad":"%s"}}`, strings.Repeat("x", 70<<10))
	reqHuge := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", strings.NewReader(hugeJSON))
	reqHuge.Header.Set("Authorization", "Bearer "+aliceTok)
	reqHuge.Header.Set("Content-Type", "application/json")
	recHuge := httptest.NewRecorder()
	h.ServeHTTP(recHuge, reqHuge)
	if recHuge.Code == http.StatusOK {
		t.Fatalf("expected >64KB JSON body rejected, got 200")
	}

	// 5. Anti-bomb: Poll 12 options accepted (Round 29 GAP-04), >12 options & Todo >30 items rejected!
	opts12 := make([]string, 12)
	for i := range opts12 {
		opts12[i] = fmt.Sprintf("opt-%d", i)
	}
	if recPoll12 := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "question": "q12?", "options": opts12,
	}); recPoll12.Code != http.StatusCreated {
		t.Fatalf("expected 201 for 12 poll options, got %d %s", recPoll12.Code, recPoll12.Body.String())
	}
	opts13 := make([]string, 13)
	for i := range opts13 {
		opts13[i] = fmt.Sprintf("opt-%d", i)
	}
	recPoll := doReq(t, h, http.MethodPost, "/api/v1/polls", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "question": "q?", "options": opts13,
	})
	if recPoll.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 13 poll options, got %d %s", recPoll.Code, recPoll.Body.String())
	}
	todo31 := make([]string, 31)
	for i := range todo31 {
		todo31[i] = fmt.Sprintf("task-%d", i)
	}
	recTodo := doReq(t, h, http.MethodPost, "/api/v1/todos", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "title": "tasks", "items": todo31,
	})
	if recTodo.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 31 todo items, got %d %s", recTodo.Code, recTodo.Body.String())
	}

	// 6. Edit history retention cap (20 entries max).
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "msg_type": models.MsgTypeText,
		"payload": map[string]any{"text": "v0"},
	})
	var sendResp struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(sendRec.Body.Bytes(), &sendResp)
	for i := 1; i <= 25; i++ {
		eRec := doReq(t, h, http.MethodPost, "/api/v1/messages/edit", aliceTok, map[string]any{
			"message_id": sendResp.Message.MessageID,
			"new_text":   fmt.Sprintf("v%d", i),
		})
		if eRec.Code != http.StatusOK {
			t.Fatalf("edit %d failed: %d %s", i, eRec.Code, eRec.Body.String())
		}
	}
	editedMsg, _ := st.GetAuditMessage(ctx, sendResp.Message.MessageID)
	var hist []map[string]any
	_ = json.Unmarshal([]byte(editedMsg.EditHistoryJSON), &hist)
	if len(hist) != MaxEditHistoryEntries {
		t.Fatalf("expected edit history capped at %d, got %d", MaxEditHistoryEntries, len(hist))
	}

	// 7. Filename & Content-Disposition sanitization (BiDi, path traversal, CR/LF, quotes).
	clean := SanitizeFilename("../../evil\r\n\"\u202Egpj.exe")
	if strings.ContainsAny(clean, "/\\\r\n\"") || strings.ContainsRune(clean, '\u202E') || strings.Contains(clean, "..") {
		t.Fatalf("SanitizeFilename left unsafe chars: %q", clean)
	}
	cd := BuildContentDisposition("attachment", "../../bad\r\nname\".pdf")
	if strings.ContainsAny(cd, "\r\n") || !strings.HasPrefix(cd, "attachment; filename=") {
		t.Fatalf("BuildContentDisposition invalid: %q", cd)
	}

	// 8. Mini-App WS Ticket isolation: issued for appID, verified for appID, REJECTED on normal /api/v1/* routes!
	app := &models.MiniApp{
		Slug:        "r13_sec_app",
		Title:       "Security Test App",
		BotUsername: "r13_sec_bot",
		URL:         "https://app.aiwl2027.com/r13",
		Enabled:     true,
	}
	_ = st.CreateMiniApp(ctx, app)
	ticketRec := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/mini-apps/%d/ws-ticket", app.ID), aliceTok, nil)
	if ticketRec.Code != http.StatusOK {
		t.Fatalf("ws-ticket failed: %d %s", ticketRec.Code, ticketRec.Body.String())
	}
	var tResp struct {
		Ticket    string `json:"ticket"`
		MiniAppID int64  `json:"mini_app_id"`
	}
	_ = json.Unmarshal(ticketRec.Body.Bytes(), &tResp)
	if tResp.Ticket == "" || tResp.MiniAppID != app.ID {
		t.Fatalf("unexpected ws-ticket response: %+v", tResp)
	}
	if claims, err := srv.VerifyMiniAppWSTicket(tResp.Ticket, app.ID); err != nil || claims == nil || claims.UID != "u_r6_alice" {
		t.Fatalf("expected valid ws-ticket for matching appID, got claims=%+v err=%v", claims, err)
	}
	if _, err := srv.VerifyMiniAppWSTicket(tResp.Ticket, app.ID+999); err == nil {
		t.Fatalf("SECURITY REGRESSION: ws-ticket accepted for mismatched appID")
	}
	// Using ws-ticket on main IM API or Admin API MUST return 401!
	meWithTicket := doReq(t, h, http.MethodGet, "/api/v1/auth/me", tResp.Ticket, nil)
	if meWithTicket.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY REGRESSION: mini-app ws-ticket accepted on /api/v1/auth/me! code=%d", meWithTicket.Code)
	}
	adminWithTicket := doReq(t, h, http.MethodGet, "/api/v1/admin/users", tResp.Ticket, nil)
	if adminWithTicket.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY REGRESSION: mini-app ws-ticket accepted on /api/v1/admin/users! code=%d", adminWithTicket.Code)
	}
	_ = adminTok

	// 9. Compliant Chinese legal pages (/privacy, /terms, /tos) + dark/light mode + Privacy Rules REST!
	for _, p := range []string{"/privacy", "/terms", "/tos"} {
		lRec := httptest.NewRecorder()
		h.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, p, nil))
		if lRec.Code != http.StatusOK || !strings.Contains(lRec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("legal page %s failed: code=%d ct=%q", p, lRec.Code, lRec.Header().Get("Content-Type"))
		}
		if !strings.Contains(lRec.Body.String(), "发电报") || !strings.Contains(lRec.Body.String(), "prefers-color-scheme") {
			t.Fatalf("legal page %s missing Chinese branding or dark/light CSS", p)
		}
	}

	putPriv := doReq(t, h, http.MethodPut, "/api/v1/privacy/rules", aliceTok, map[string]any{
		"rules": map[string]any{
			"phoneNumber": map[string]any{"visibility": "nobody"},
			"lastSeen":    map[string]any{"visibility": "contacts"},
		},
	})
	if putPriv.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/privacy/rules failed: %d %s", putPriv.Code, putPriv.Body.String())
	}
	getPriv := doReq(t, h, http.MethodGet, "/api/v1/privacy/rules", aliceTok, nil)
	if getPriv.Code != http.StatusOK || !strings.Contains(getPriv.Body.String(), `"nobody"`) {
		t.Fatalf("GET /api/v1/privacy/rules mismatch: %d %s", getPriv.Code, getPriv.Body.String())
	}

	// 10. TruncateSID redaction
	if got := TruncateSID("sess_1234567890abcdef"); got != "sess_123..." {
		t.Fatalf("TruncateSID mismatch: %q", got)
	}
}

func TestRound13DraftClearGroupLocalHideReadStateHistoryAndWS(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Subscribe to wshub events for alice & bob to verify WS payloads (draft.updated, tg_msg_id on edit/recall/read/777000)
	var mu sync.Mutex
	var events []wshub.Event
	srv.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		mu.Lock()
		events = append(events, evt)
		mu.Unlock()
	})

	// 1. Save a cloud draft, then send a REST message -> draft MUST be atomically cleared + draft.updated broadcast!
	_ = st.UpsertDraft(ctx, models.UserDraft{
		UserUID:     "u_r6_alice",
		ChannelID:   "u_r6_bob",
		ChannelType: models.ChannelTypePerson,
		Text:        "unsent ghost draft",
	})
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id": "u_r6_bob", "channel_type": 1, "msg_type": models.MsgTypeText,
		"payload": map[string]any{"text": "final message"},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("send failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	drafts, _ := st.ListDrafts(ctx, "u_r6_alice")
	for _, d := range drafts {
		if d.ChannelID == "u_r6_bob" && d.Text != "" {
			t.Fatalf("expected ghost draft cleared after REST send, still got %+v", d)
		}
	}

	// 2. Group chat revoke=false MUST locally hide via HideMessageForUser instead of globally deleting for Bob!
	grp := &models.Group{
		GroupID:    "g_r13_hide",
		Name:       "Round13 群",
		OwnerUID:   "u_r6_alice",
		MemberUIDs: []string{"u_r6_alice", "u_r6_bob"},
	}
	_ = st.CreateGroup(ctx, grp)
	var grpMsgIDs []string
	var grpTGIDs []int
	for i := 1; i <= 5; i++ {
		sr := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id": grp.GroupID, "channel_type": 2, "msg_type": models.MsgTypeText,
			"payload": map[string]any{"text": fmt.Sprintf("grp-msg-%d", i)},
		})
		var rBody struct {
			Message struct {
				MessageID string `json:"message_id"`
				TGMsgID   int    `json:"tg_msg_id"`
			} `json:"message"`
		}
		_ = json.Unmarshal(sr.Body.Bytes(), &rBody)
		grpMsgIDs = append(grpMsgIDs, rBody.Message.MessageID)
		grpTGIDs = append(grpTGIDs, rBody.Message.TGMsgID)
	}

	// Bob hides message #3 locally (revoke=false)
	hideRec := doReq(t, h, http.MethodPost, "/api/v1/messages/recall", bobTok, map[string]any{
		"message_id": grpMsgIDs[2],
		"revoke":     false,
	})
	if hideRec.Code != http.StatusOK {
		t.Fatalf("group local hide revoke=false failed: %d %s", hideRec.Code, hideRec.Body.String())
	}
	// Bob's history omits message #3, Alice's history STILL sees message #3 (not recalled globally)!
	msg3, _ := st.GetAuditMessage(ctx, grpMsgIDs[2])
	if msg3 == nil || msg3.IsRecalled {
		t.Fatalf("P0 REGRESSION: group revoke=false globally recalled message!")
	}
	bobHist := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+grp.GroupID+"&channel_type=2&limit=20", bobTok, nil)
	if strings.Contains(bobHist.Body.String(), grpMsgIDs[2]) {
		t.Fatalf("expected locally hidden message omitted for Bob")
	}
	aliceHist := doReq(t, h, http.MethodGet, "/api/v1/messages/history?channel_id="+grp.GroupID+"&channel_type=2&limit=20", aliceTok, nil)
	if !strings.Contains(aliceHist.Body.String(), grpMsgIDs[2]) {
		t.Fatalf("expected message still visible for Alice after Bob's revoke=false")
	}

	// 3. Monotonic before_tg_msg_id / after_tg_msg_id / around_tg_msg_id history pagination!
	beforeRec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&before_tg_msg_id=%d&limit=10", grp.GroupID, grpTGIDs[3]), aliceTok, nil)
	if beforeRec.Code != http.StatusOK {
		t.Fatalf("before_tg_msg_id failed: %d", beforeRec.Code)
	}
	var histResp struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.Unmarshal(beforeRec.Body.Bytes(), &histResp)
	if len(histResp.Messages) != 3 {
		t.Fatalf("expected 3 messages before tg_msg_id=%d, got %d", grpTGIDs[3], len(histResp.Messages))
	}
	afterRec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&after_tg_msg_id=%d&limit=10", grp.GroupID, grpTGIDs[2]), aliceTok, nil)
	_ = json.Unmarshal(afterRec.Body.Bytes(), &histResp)
	if len(histResp.Messages) != 2 {
		t.Fatalf("expected 2 messages after tg_msg_id=%d, got %d", grpTGIDs[2], len(histResp.Messages))
	}
	aroundRec := doReq(t, h, http.MethodGet, fmt.Sprintf("/api/v1/messages/history?channel_id=%s&channel_type=2&around_tg_msg_id=%d&limit=3", grp.GroupID, grpTGIDs[2]), aliceTok, nil)
	_ = json.Unmarshal(aroundRec.Body.Bytes(), &histResp)
	if len(histResp.Messages) == 0 {
		t.Fatalf("expected messages around tg_msg_id=%d", grpTGIDs[2])
	}

	// 4. Mark unread -> read clears marked_unread=false AND emits tg_msg_id in read WS event + 777000 service notify!
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:      "u_r6_bob",
		ChannelID:    grp.GroupID,
		ChannelType:  models.ChannelTypeGroup,
		MarkedUnread: true,
	})
	readRec := doReq(t, h, http.MethodPost, "/api/v1/messages/read", bobTok, map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": 2,
		"last_msg_id":  grpMsgIDs[4],
	})
	if readRec.Code != http.StatusOK {
		t.Fatalf("read failed: %d %s", readRec.Code, readRec.Body.String())
	}
	prefs, _ := st.ListChannelPrefs(ctx, "u_r6_bob")
	for _, p := range prefs {
		if p.ChannelID == grp.GroupID && p.MarkedUnread {
			t.Fatalf("expected marked_unread cleared after reading chat")
		}
	}

	// Trigger 777000 service notification and verify tg_msg_id is included in WS event!
	srv.SendServiceNotification(ctx, "u_r6_alice", "安全提醒", "测试777000消息", false)
	mu.Lock()
	foundDraftCleared := false
	foundReadTGID := false
	found777000TGID := false
	for _, ev := range events {
		if ev.Type == "draft.updated" {
			foundDraftCleared = true
		}
		if ev.Type == "message.event" && bytes.Contains(ev.Payload, []byte(`"tg_msg_id"`)) {
			if bytes.Contains(ev.Payload, []byte(grpMsgIDs[4])) {
				foundReadTGID = true
			}
			if ev.FromUID == models.SystemServiceUID {
				found777000TGID = true
			}
		}
	}
	mu.Unlock()
	if !foundDraftCleared || !foundReadTGID || !found777000TGID {
		t.Fatalf("missing expected WS events: draft=%v readTGID=%v svc777000TGID=%v", foundDraftCleared, foundReadTGID, found777000TGID)
	}

	// 5. Verify /api/v1/dialogs exposes monotonic tg_msg_id on last_message + read watermarks!
	dlgRec := doReq(t, h, http.MethodGet, "/api/v1/dialogs?limit=50", bobTok, nil)
	if dlgRec.Code != http.StatusOK {
		t.Fatalf("dialogs failed: %d %s", dlgRec.Code, dlgRec.Body.String())
	}
	var dlgResp struct {
		Dialogs []models.DialogSummary `json:"dialogs"`
	}
	if err := json.Unmarshal(dlgRec.Body.Bytes(), &dlgResp); err != nil {
		t.Fatalf("unmarshal dialogs: %v", err)
	}
	var grpDlg *models.DialogSummary
	for i := range dlgResp.Dialogs {
		if dlgResp.Dialogs[i].ChannelID == grp.GroupID {
			grpDlg = &dlgResp.Dialogs[i]
			break
		}
	}
	if grpDlg == nil || grpDlg.LastMessage == nil || grpDlg.LastMessage.TGMsgID != grpTGIDs[4] {
		t.Fatalf("expected group dialog last_message.tg_msg_id=%d, got %+v", grpTGIDs[4], grpDlg)
	}
	if grpDlg.LastReadInboxTGMsgID != grpTGIDs[4] {
		t.Fatalf("expected group dialog last_read_inbox_tg_msg_id=%d, got %d", grpTGIDs[4], grpDlg.LastReadInboxTGMsgID)
	}
}

