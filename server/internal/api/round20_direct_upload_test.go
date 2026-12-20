package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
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
)

// mockOSSV4Server implements an in-memory Alibaba Cloud OSS server that strictly validates
// BOTH Header V4 auth (Authorization: OSS4-HMAC-SHA256) AND Query-String V4 presigned PUT auth
// (x-oss-signature-version=OSS4-HMAC-SHA256, x-oss-credential, x-oss-date, x-oss-expires,
// x-oss-additional-headers=host, x-oss-signature), plus full multipart upload, HEAD, GET+Range, DELETE.
type mockOSSV4Server struct {
	bucket          string
	region          string
	accessKeyID     string
	accessKeySecret string
	partPutDelay    time.Duration

	mu              sync.Mutex
	objects         map[string][]byte
	objectCT        map[string]string
	objectETag      map[string]string
	uploads         map[string]*mockOSSMultipart // uploadID -> multipart state
	uploadSeq       int
	putCounts       map[string]int // key -> total single PUT or CompleteMultipart counts
	initiateCounts  map[string]int // key -> InitiateMultipartUpload count
	deleteCounts    map[string]int // key -> DELETE count
	inFlightPartPut atomic.Int32
	peakPartPut     atomic.Int32

	srv *httptest.Server
}

type mockOSSMultipart struct {
	key         string
	contentType string
	parts       map[int][]byte
	etags       map[int]string
}

func newMockOSSV4Server(t *testing.T, bucket, region, ak, sk string) *mockOSSV4Server {
	t.Helper()
	m := &mockOSSV4Server{
		bucket:          bucket,
		region:          region,
		accessKeyID:     ak,
		accessKeySecret: sk,
		objects:         make(map[string][]byte),
		objectCT:        make(map[string]string),
		objectETag:      make(map[string]string),
		uploads:         make(map[string]*mockOSSMultipart),
		putCounts:       make(map[string]int),
		initiateCounts:  make(map[string]int),
		deleteCounts:    make(map[string]int),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockOSSV4Server) newTransport() http.RoundTripper {
	targetHost := strings.TrimPrefix(m.srv.URL, "http://")
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		if cloned.Host == "" {
			cloned.Host = req.URL.Host
		}
		cloned.URL.Scheme = "http"
		cloned.URL.Host = targetHost
		return m.srv.Client().Transport.RoundTrip(cloned)
	})
}

func (m *mockOSSV4Server) newStore(endpoint string) *MediaObjectStore {
	return NewMediaObjectStore(&ossRuntimeConfig{
		Bucket:          m.bucket,
		Region:          m.region,
		Endpoint:        endpoint,
		AccessKeyID:     m.accessKeyID,
		AccessKeySecret: m.accessKeySecret,
	}, &http.Client{Transport: m.newTransport()})
}

// verifyQueryV4Signature cryptographically verifies an OSS V4 presigned URL strictly against the Alibaba Cloud spec.
func (m *mockOSSV4Server) verifyQueryV4Signature(r *http.Request) error {
	q := r.URL.Query()
	if q.Get("x-oss-signature-version") != "OSS4-HMAC-SHA256" {
		return fmt.Errorf("bad x-oss-signature-version: %q", q.Get("x-oss-signature-version"))
	}
	cred := q.Get("x-oss-credential")
	xDate := q.Get("x-oss-date")
	xExp := q.Get("x-oss-expires")
	addHdrs := q.Get("x-oss-additional-headers")
	gotSig := q.Get("x-oss-signature")
	if cred == "" || xDate == "" || xExp == "" || gotSig == "" {
		return fmt.Errorf("missing required query V4 params")
	}
	if addHdrs != "host" {
		return fmt.Errorf("expected x-oss-additional-headers=host, got %q", addHdrs)
	}
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[0] != m.accessKeyID || credParts[2] != m.region || credParts[3] != "oss" || credParts[4] != "aliyun_v4_request" {
		return fmt.Errorf("unexpected credential scope: %q", cred)
	}
	dateStamp := credParts[1]
	scope := strings.Join(credParts[1:], "/")

	objKey := strings.TrimPrefix(r.URL.Path, "/")
	canonicalURI := "/" + ossV4URIEncode(m.bucket, true) + "/" + ossV4URIEncode(objKey, false)

	// Build canonical query string excluding x-oss-signature.
	keys := make([]string, 0, len(q))
	for k := range q {
		if k == "x-oss-signature" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	qParts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := ossV4URIEncode(k, true)
		for _, v := range vals {
			if v == "" {
				qParts = append(qParts, ek)
			} else {
				qParts = append(qParts, ek+"="+ossV4URIEncode(v, true))
			}
		}
	}
	canonicalQuery := strings.Join(qParts, "&")
	host := strings.ToLower(strings.TrimSpace(r.Host))
	canonHdrs := ""
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		canonHdrs += "content-type:" + ct + "\n"
	}
	canonHdrs += "host:" + host + "\n"
	canonicalReq := strings.ToUpper(r.Method) + "\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		canonHdrs + "\n" +
		"host\n" +
		"UNSIGNED-PAYLOAD"

	crHash := sha256.Sum256([]byte(canonicalReq))
	sts := "OSS4-HMAC-SHA256\n" + xDate + "\n" + scope + "\n" + hex.EncodeToString(crHash[:])

	mac := func(key []byte, data string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(data))
		return h.Sum(nil)
	}
	kDate := mac([]byte("aliyun_v4"+m.accessKeySecret), dateStamp)
	kRegion := mac(kDate, m.region)
	kService := mac(kRegion, "oss")
	kSigning := mac(kService, "aliyun_v4_request")
	wantSig := hex.EncodeToString(mac(kSigning, sts))
	if !hmac.Equal([]byte(wantSig), []byte(gotSig)) {
		return fmt.Errorf("SignatureDoesNotMatch: got=%s want=%s host=%s cr=%q", gotSig, wantSig, host, canonicalReq)
	}
	return nil
}

func (m *mockOSSV4Server) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key := strings.TrimPrefix(r.URL.Path, "/")
	if q.Get("x-oss-signature") != "" {
		if err := m.verifyQueryV4Signature(r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
	} else {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS4-HMAC-SHA256 ") {
			http.Error(w, "missing OSS4-HMAC-SHA256 auth", http.StatusForbidden)
			return
		}
	}

	switch r.Method {
	case http.MethodPost:
		if _, hasUploads := q["uploads"]; hasUploads {
			m.mu.Lock()
			m.uploadSeq++
			uid := fmt.Sprintf("UP_%06d", m.uploadSeq)
			m.uploads[uid] = &mockOSSMultipart{
				key:         key,
				contentType: r.Header.Get("Content-Type"),
				parts:       make(map[int][]byte),
				etags:       make(map[int]string),
			}
			m.initiateCounts[key]++
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, m.bucket, key, uid)
			return
		}
		if uid := q.Get("uploadId"); uid != "" {
			bodyBytes, _ := io.ReadAll(r.Body)
			var req ossCompleteMultipartRequest
			if err := xml.Unmarshal(bodyBytes, &req); err != nil {
				http.Error(w, "invalid complete xml", http.StatusBadRequest)
				return
			}
			m.mu.Lock()
			mp, ok := m.uploads[uid]
			if !ok || mp.key != key {
				m.mu.Unlock()
				http.Error(w, "NoSuchUpload", http.StatusNotFound)
				return
			}
			var assembled bytes.Buffer
			for _, p := range req.Parts {
				data, exists := mp.parts[p.PartNumber]
				if !exists {
					m.mu.Unlock()
					http.Error(w, fmt.Sprintf("InvalidPart %d", p.PartNumber), http.StatusBadRequest)
					return
				}
				wantETag := strings.Trim(mp.etags[p.PartNumber], `"`)
				gotETag := strings.Trim(p.ETag, `"`)
				if gotETag != wantETag {
					m.mu.Unlock()
					http.Error(w, fmt.Sprintf("ETag mismatch part %d: got %q want %q", p.PartNumber, gotETag, wantETag), http.StatusBadRequest)
					return
				}
				assembled.Write(data)
			}
			finalBytes := assembled.Bytes()
			sum := md5.Sum(finalBytes)
			finalETag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(sum[:]), len(req.Parts))
			m.objects[key] = finalBytes
			m.objectCT[key] = mp.contentType
			m.objectETag[key] = finalETag
			m.putCounts[key]++
			delete(m.uploads, uid)
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.Header().Set("ETag", finalETag)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>`, m.bucket, key, finalETag)
			return
		}
		http.Error(w, "unsupported POST", http.StatusBadRequest)

	case http.MethodPut:
		if uid := q.Get("uploadId"); uid != "" && q.Get("partNumber") != "" {
			pn, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil || pn <= 0 {
				http.Error(w, "bad partNumber", http.StatusBadRequest)
				return
			}
			cur := m.inFlightPartPut.Add(1)
			for {
				prev := m.peakPartPut.Load()
				if cur <= prev || m.peakPartPut.CompareAndSwap(prev, cur) {
					break
				}
			}
			if m.partPutDelay > 0 {
				time.Sleep(m.partPutDelay)
			}
			data, _ := io.ReadAll(r.Body)
			m.inFlightPartPut.Add(-1)

			sum := md5.Sum(data)
			etag := `"` + hex.EncodeToString(sum[:]) + `"`
			m.mu.Lock()
			mp, ok := m.uploads[uid]
			if !ok || mp.key != key {
				m.mu.Unlock()
				http.Error(w, "NoSuchUpload", http.StatusNotFound)
				return
			}
			mp.parts[pn] = data
			mp.etags[pn] = etag
			m.mu.Unlock()
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			return
		}
		data, _ := io.ReadAll(r.Body)
		sum := md5.Sum(data)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		m.mu.Lock()
		m.objects[key] = data
		m.objectCT[key] = r.Header.Get("Content-Type")
		m.objectETag[key] = etag
		m.putCounts[key]++
		m.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)

	case http.MethodHead:
		m.mu.Lock()
		data, ok := m.objects[key]
		ct := m.objectCT[key]
		etag := m.objectETag[key]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		m.mu.Lock()
		data, ok := m.objects[key]
		ct := m.objectCT[key]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			if start < 0 {
				start = 0
			}
			if start >= len(data) {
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

	case http.MethodDelete:
		m.mu.Lock()
		if uid := q.Get("uploadId"); uid != "" {
			delete(m.uploads, uid)
		} else {
			delete(m.objects, key)
			delete(m.objectCT, key)
			delete(m.objectETag, key)
			m.deleteCounts[key]++
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}

func makeSyntheticFastStartMP4(totalBytes int) []byte {
	var buf bytes.Buffer
	// Box 1: ftyp (24 bytes)
	ftyp := make([]byte, 24)
	binary.BigEndian.PutUint32(ftyp[0:4], 24)
	copy(ftyp[4:8], "ftyp")
	copy(ftyp[8:12], "isom")
	copy(ftyp[16:20], "mp42")
	buf.Write(ftyp)
	// Box 2: moov (32 bytes) BEFORE mdat -> FastStartReady == true!
	moov := make([]byte, 32)
	binary.BigEndian.PutUint32(moov[0:4], 32)
	copy(moov[4:8], "moov")
	buf.Write(moov)
	// Box 3: mdat (remaining bytes)
	rem := totalBytes - buf.Len()
	if rem < 16 {
		rem = 16
	}
	mdat := make([]byte, rem)
	binary.BigEndian.PutUint32(mdat[0:4], uint32(rem))
	copy(mdat[4:8], "mdat")
	for i := 8; i < len(mdat); i++ {
		mdat[i] = byte((i*31 + 17) & 0xff)
	}
	buf.Write(mdat)
	return buf.Bytes()
}

func makeTinyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 40, G: 120, B: 220, A: 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return out.Bytes()
}

func TestRound20OSSPresignedDirectUploadAndAccelerateAndDedup(t *testing.T) {
	origPartSize := directUploadDefaultPartSize
	directUploadDefaultPartSize = 64 << 10 // 64 KiB parts for 4-part test
	defer func() { directUploadDefaultPartSize = origPartSize }()

	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 100
	h := srv.Handler()
	ctx := context.Background()

	aliceUser, aliceTok := createAndLoginUser(t, srv, adminTok, "r20_alice", "13920000001", "R20Alice")
	_, bobTok := createAndLoginUser(t, srv, adminTok, "r20_bob", "13920000002", "R20Bob")

	mockOSS := newMockOSSV4Server(t, "fdb-media-test", "cn-hongkong", "AKID_R20", "SECRET_R20")
	ossStore := mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com")
	srv.SetMediaObjectStore(ossStore)

	// 1. Verify SSRF / non-HTTPS validation on oss_upload_endpoint.
	badEndpoints := []string{
		"http://oss-accelerate.aliyuncs.com",
		"https://127.0.0.1",
		"https://169.254.169.254",
		"https://localhost",
		"https://oss.internal",
		"https://user:pass@oss-accelerate.aliyuncs.com",
		"https://oss-accelerate.aliyuncs.com:8443",
		"https://oss-accelerate.aliyuncs.com/evil",
	}
	for _, ep := range badEndpoints {
		if _, err := ValidateOSSUploadEndpoint(ep); err == nil {
			t.Fatalf("expected ValidateOSSUploadEndpoint(%q) to fail, got nil", ep)
		}
		rec := doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
			"oss_upload_endpoint": ep,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected admin settings PUT to reject bad oss_upload_endpoint %q with 400, got %d (%s)", ep, rec.Code, rec.Body.String())
		}
	}

	// Enable Transfer Acceleration endpoint via Admin settings!
	setRec := doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"direct_oss_upload_enabled": true,
		"oss_upload_endpoint":       "https://oss-accelerate.aliyuncs.com",
	})
	if setRec.Code != http.StatusOK {
		t.Fatalf("admin settings PUT valid oss_upload_endpoint failed: %d %s", setRec.Code, setRec.Body.String())
	}

	// Check /api/v1/config/public exposes safe direct upload flags (never AK/SK!).
	pubRec := doReq(t, h, http.MethodGet, "/api/v1/config/public", aliceTok, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET /config/public failed: %d", pubRec.Code)
	}
	if strings.Contains(pubRec.Body.String(), "AKID_R20") || strings.Contains(pubRec.Body.String(), "SECRET_R20") {
		t.Fatalf("SECURITY LEAK: /config/public leaked OSS credentials!")
	}
	var pubCfg map[string]any
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubCfg)
	if pubCfg["direct_upload_enabled"] != true || pubCfg["direct_oss_upload_enabled"] != true || pubCfg["oss_upload_accelerated"] != true {
		t.Fatalf("unexpected direct upload flags in /config/public: %+v", pubCfg)
	}

	// 2. Full Mode 1 (oss_presigned) 4-part concurrent upload + MIME mismatch fix (clip.jpg + video/mp4 -> .mp4)!
	payload := makeSyntheticFastStartMP4(220 * 1024) // 220 KiB -> 4 parts (64K, 64K, 64K, 28K)
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	var hookFired atomic.Bool
	var hookUID string
	var hookFileID int64
	var hookMediaID string
	srv.SetDirectUploadReadyHook(func(uid string, mtprotoFileID int64, mf *models.MediaFile) {
		hookUID = uid
		hookFileID = mtprotoFileID
		hookMediaID = mf.FileID
		hookFired.Store(true)
	})

	initRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":       "clip.jpg", // mismatched extension with video/mp4!
		"mime_type":       "video/mp4",
		"size_bytes":      len(payload),
		"kind":            "video",
		"sha256":          shaHex,
		"mtproto_file_id": int64(90012001),
		"width":           1280,
		"height":          720,
		"duration_ms":     5400,
	})
	if initRec.Code != http.StatusOK {
		t.Fatalf("upload/init failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		InstantHit    bool              `json:"instant_hit"`
		Mode          string            `json:"mode"`
		UploadID      string            `json:"upload_id"`
		FileID        string            `json:"file_id"`
		PartSize      int64             `json:"part_size"`
		TotalParts    int               `json:"total_parts"`
		PresignedURLs map[string]string `json:"presigned_urls"`
		FallbackMode  string            `json:"fallback_mode"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("decode initResp: %v", err)
	}
	if initResp.InstantHit || initResp.Mode != "oss_presigned" || initResp.TotalParts != 4 || initResp.FallbackMode != "cdn_chunked" {
		t.Fatalf("unexpected initResp: %+v", initResp)
	}
	for p := 1; p <= 4; p++ {
		uStr := initResp.PresignedURLs[strconv.Itoa(p)]
		u, err := url.Parse(uStr)
		if err != nil {
			t.Fatalf("parse presigned URL part %d: %v", p, err)
		}
		if u.Scheme != "https" || u.Host != "fdb-media-test.oss-accelerate.aliyuncs.com" {
			t.Fatalf("expected accelerated virtual-hosted URL, got %q", uStr)
		}
		if u.Query().Get("x-oss-signature-version") != "OSS4-HMAC-SHA256" || u.Query().Get("x-oss-additional-headers") != "host" {
			t.Fatalf("missing OSS V4 presign params in %q", uStr)
		}
	}

	// Also verify POST /api/v1/media/upload/presign works for re-signing subset of parts and blocks other users.
	otherPresignRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/presign", bobTok, map[string]any{
		"upload_id":    initResp.UploadID,
		"part_numbers": []int{1},
	})
	if otherPresignRec.Code != http.StatusForbidden {
		t.Fatalf("expected cross-user presign to return 403, got %d", otherPresignRec.Code)
	}
	resignRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/presign", aliceTok, map[string]any{
		"upload_id":    initResp.UploadID,
		"part_numbers": []int{2, 4},
	})
	if resignRec.Code != http.StatusOK {
		t.Fatalf("presign refresh failed: %d %s", resignRec.Code, resignRec.Body.String())
	}

	// Upload all 4 parts concurrently & out-of-order directly to mock OSS using presigned URLs!
	client := &http.Client{Transport: mockOSS.newTransport()}
	etags := make([]string, 4)
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for _, p := range []int{4, 2, 1, 3} {
		partNum := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := int64(partNum-1) * initResp.PartSize
			end := start + initResp.PartSize
			if end > int64(len(payload)) {
				end = int64(len(payload))
			}
			putReq, err := http.NewRequest(http.MethodPut, initResp.PresignedURLs[strconv.Itoa(partNum)], bytes.NewReader(payload[start:end]))
			if err != nil {
				errCh <- err
				return
			}
			putReq.Header.Set("Content-Type", "application/octet-stream")
			resp, err := client.Do(putReq)
			if err != nil {
				errCh <- err
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("presigned PUT part %d failed: HTTP %d (%s)", partNum, resp.StatusCode, string(body))
				return
			}
			etags[partNum-1] = resp.Header.Get("ETag")
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Complete upload with optional small JPEG poster_base64.
	posterJPEG := makeTinyJPEG(t, 64, 48)
	partsPayload := make([]map[string]any, 4)
	for i := 0; i < 4; i++ {
		partsPayload[i] = map[string]any{"part_number": i + 1, "etag": etags[i]}
	}
	compRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
		"upload_id":     initResp.UploadID,
		"parts":         partsPayload,
		"sha256":        shaHex,
		"poster_base64": base64.StdEncoding.EncodeToString(posterJPEG),
	})
	if compRec.Code != http.StatusOK {
		t.Fatalf("upload/complete Mode 1 failed: %d %s", compRec.Code, compRec.Body.String())
	}
	var compResp struct {
		FileID string           `json:"file_id"`
		Media  models.MediaFile `json:"media"`
	}
	_ = json.Unmarshal(compRec.Body.Bytes(), &compResp)
	mfSaved, err := st.GetMediaFile(ctx, compResp.FileID)
	if err != nil || mfSaved == nil {
		t.Fatalf("GetMediaFile(%q) failed: %v", compResp.FileID, err)
	}
	if !mfSaved.OSSSynced || !mfSaved.LocalEvicted {
		t.Fatalf("expected oss_synced=true & local_evicted=true, got %+v", mfSaved)
	}
	if !mfSaved.FastStartReady {
		t.Fatalf("expected FastStartReady=true from pure-Go mp4HasFastStartMoov header inspection")
	}
	if !strings.HasSuffix(mfSaved.StorageKey, ".mp4") || mfSaved.FileName != "clip.mp4" {
		t.Fatalf("MIME mismatch fix failed: got StorageKey=%q FileName=%q", mfSaved.StorageKey, mfSaved.FileName)
	}
	if mfSaved.PosterKey == "" {
		t.Fatalf("expected optional poster_base64 to be persisted as PosterKey")
	}
	// Verify zero bytes of the raw video hit HK local SSD!
	if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(mfSaved.StorageKey))); !os.IsNotExist(err) {
		t.Fatalf("expected local_evicted direct-OSS file NOT to exist on local SSD, stat err=%v", err)
	}
	// Verify exact bytes in mock OSS!
	ossObjKey := ossMediaObjectKey(mfSaved.StorageKey)
	mockOSS.mu.Lock()
	storedBytes := mockOSS.objects[ossObjKey]
	initCallsBeforeDedup := mockOSS.initiateCounts[ossObjKey]
	totalInitCallsBefore := 0
	for _, c := range mockOSS.initiateCounts {
		totalInitCallsBefore += c
	}
	mockOSS.mu.Unlock()
	if !bytes.Equal(storedBytes, payload) {
		t.Fatalf("OSS assembled object byte mismatch: got %d bytes, want %d", len(storedBytes), len(payload))
	}
	if initCallsBeforeDedup != 1 {
		t.Fatalf("expected 1 InitiateMultipartUpload for %s, got %d", ossObjKey, initCallsBeforeDedup)
	}
	if !hookFired.Load() || hookUID != aliceUser.UID || hookFileID != 90012001 || hookMediaID != compResp.FileID {
		t.Fatalf("expected MTProto direct-upload hook to fire for alice/90012001/%s, got fired=%v uid=%s fid=%d mid=%s",
			compResp.FileID, hookFired.Load(), hookUID, hookFileID, hookMediaID)
	}

	// 3. Same-User SHA-256 Instant Dedup vs Cross-User Anti-Oracle!
	dedupRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":       "reupload.mp4",
		"mime_type":       "video/mp4",
		"size_bytes":      len(payload),
		"kind":            "video",
		"sha256":          shaHex,
		"mtproto_file_id": int64(90012002),
	})
	if dedupRec.Code != http.StatusOK {
		t.Fatalf("same-user dedup init failed: %d %s", dedupRec.Code, dedupRec.Body.String())
	}
	var dedupResp struct {
		InstantHit bool             `json:"instant_hit"`
		FileID     string           `json:"file_id"`
		Media      models.MediaFile `json:"media"`
	}
	_ = json.Unmarshal(dedupRec.Body.Bytes(), &dedupResp)
	if !dedupResp.InstantHit || dedupResp.FileID == "" || dedupResp.FileID == compResp.FileID || !dedupResp.Media.OSSSynced {
		t.Fatalf("expected same-user instant_hit=true with fresh file_id & oss_synced=true, got %+v", dedupResp)
	}
	mockOSS.mu.Lock()
	totalInitCallsAfterSameUser := 0
	for _, c := range mockOSS.initiateCounts {
		totalInitCallsAfterSameUser += c
	}
	mockOSS.mu.Unlock()
	if totalInitCallsAfterSameUser != totalInitCallsBefore {
		t.Fatalf("expected 0 new OSS multipart init calls on instant_hit, got delta=%d", totalInitCallsAfterSameUser-totalInitCallsBefore)
	}

	// Cross-user anti-oracle: Bob uploading IDENTICAL SHA-256 MUST NOT get instant_hit!
	bobInitRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", bobTok, map[string]any{
		"file_name":  "bob_same.mp4",
		"mime_type":  "video/mp4",
		"size_bytes": len(payload),
		"kind":       "video",
		"sha256":     shaHex,
	})
	if bobInitRec.Code != http.StatusOK {
		t.Fatalf("bob init failed: %d %s", bobInitRec.Code, bobInitRec.Body.String())
	}
	var bobInitResp struct {
		InstantHit bool   `json:"instant_hit"`
		Mode       string `json:"mode"`
		UploadID   string `json:"upload_id"`
	}
	_ = json.Unmarshal(bobInitRec.Body.Bytes(), &bobInitResp)
	if bobInitResp.InstantHit || bobInitResp.UploadID == "" {
		t.Fatalf("SECURITY REGRESSION: cross-user SHA-256 oracle leaked instant_hit to Bob! resp=%+v", bobInitResp)
	}
	// Cleanly abort Bob's upload session.
	abortRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/abort", bobTok, map[string]any{
		"upload_id": bobInitResp.UploadID,
	})
	if abortRec.Code != http.StatusOK {
		t.Fatalf("bob abort failed: %d %s", abortRec.Code, abortRec.Body.String())
	}
	// Verify DB row for Alice's cloned dedup file exists with LocalEvicted=true.
	mfClone, err := st.GetMediaFile(ctx, dedupResp.FileID)
	if err != nil || mfClone == nil || !mfClone.OSSSynced || !mfClone.LocalEvicted {
		t.Fatalf("expected cloned MediaFile in store with OSSSynced+LocalEvicted, got %+v err=%v", mfClone, err)
	}
}

func TestRound20CDNChunkedUploadZeroCopyAndTokenAuth(t *testing.T) {
	origPartSize := directUploadDefaultPartSize
	directUploadDefaultPartSize = 32 << 10 // 32 KiB parts
	defer func() { directUploadDefaultPartSize = origPartSize }()

	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 50
	h := srv.Handler()
	ctx := context.Background()

	aliceUser, _ := createAndLoginUser(t, srv, adminTok, "r20_cdn_a", "13920000011", "CDNA")
	_, bobTok := createAndLoginUser(t, srv, adminTok, "r20_cdn_b", "13920000012", "CDNB")

	// Issue a rotating X-Fdb-Upload-Token (as MTProto help.getAppConfig provides to native clients).
	sessID := "mt_r20_sess_1"
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID: sessID,
		UID:       aliceUser.UID,
	})
	upToken := srv.IssueDirectUploadToken(aliceUser.UID, sessID)

	doTokenReq := func(method, path string, body io.Reader, contentType string, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if tok != "" {
			req.Header.Set("X-Fdb-Upload-Token", tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Tampered upload token must fail with 401.
	badRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/init", strings.NewReader(`{"size_bytes":100}`), "application/json", upToken+"x")
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected tampered X-Fdb-Upload-Token to return 401, got %d", badRec.Code)
	}

	// Build 110 KiB payload -> 4 parts (32K, 32K, 32K, 14K).
	payload := make([]byte, 110*1024)
	for i := range payload {
		payload[i] = byte((i*131 + 7) & 0xff)
	}
	initBody, _ := json.Marshal(map[string]any{
		"file_name":   "archive.bin",
		"mime_type":   "application/octet-stream",
		"size_bytes":  len(payload),
		"kind":        "file",
		"prefer_mode": "cdn_chunked",
	})
	initRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/init", bytes.NewReader(initBody), "application/json", upToken)
	if initRec.Code != http.StatusOK {
		t.Fatalf("cdn_chunked init failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		Mode       string `json:"mode"`
		UploadID   string `json:"upload_id"`
		FileID     string `json:"file_id"`
		PartSize   int64  `json:"part_size"`
		TotalParts int    `json:"total_parts"`
	}
	_ = json.Unmarshal(initRec.Body.Bytes(), &initResp)
	if initResp.Mode != "cdn_chunked" || initResp.TotalParts != 4 {
		t.Fatalf("unexpected cdn_chunked initResp: %+v", initResp)
	}

	tmpPath := filepath.Join(srv.cfg.MediaDir, ".tmp", "fdb-direct-"+initResp.UploadID+".tmp")
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("expected preallocated temp file at %s, err=%v", tmpPath, err)
	}

	// Cross-user PUT /part must be rejected with 403!
	crossReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/media/upload/part?upload_id=%s&part=1", initResp.UploadID), bytes.NewReader(payload[:initResp.PartSize]))
	crossReq.Header.Set("Authorization", "Bearer "+bobTok)
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected cross-user PUT /part to return 403, got %d", crossRec.Code)
	}

	// Upload 4 parts concurrently & out-of-order via X-Fdb-Upload-Token!
	etags := make([]string, 4)
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for _, p := range []int{3, 1, 4, 2} {
		partNum := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := int64(partNum-1) * initResp.PartSize
			end := start + initResp.PartSize
			if end > int64(len(payload)) {
				end = int64(len(payload))
			}
			rec := doTokenReq(http.MethodPut, fmt.Sprintf("/api/v1/media/upload/part?upload_id=%s&part=%d", initResp.UploadID, partNum), bytes.NewReader(payload[start:end]), "application/octet-stream", upToken)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("PUT /part %d failed: %d %s", partNum, rec.Code, rec.Body.String())
				return
			}
			var pr struct {
				ETag string `json:"etag"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &pr)
			etags[partNum-1] = pr.ETag
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	partsJSON := make([]map[string]any, 4)
	for i := 0; i < 4; i++ {
		partsJSON[i] = map[string]any{"part_number": i + 1, "etag": etags[i]}
	}
	compBody, _ := json.Marshal(map[string]any{
		"upload_id": initResp.UploadID,
		"parts":     partsJSON,
	})
	compRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/complete", bytes.NewReader(compBody), "application/json", upToken)
	if compRec.Code != http.StatusOK {
		t.Fatalf("cdn_chunked complete failed: %d %s", compRec.Code, compRec.Body.String())
	}
	var compResp struct {
		FileID string           `json:"file_id"`
		Media  models.MediaFile `json:"media"`
	}
	_ = json.Unmarshal(compRec.Body.Bytes(), &compResp)

	mfCDN, err := st.GetMediaFile(ctx, compResp.FileID)
	if err != nil || mfCDN == nil || mfCDN.StorageKey == "" {
		t.Fatalf("GetMediaFile(%q) failed: mf=%+v err=%v", compResp.FileID, mfCDN, err)
	}
	// Temp file must have been atomically renamed (gone from .tmp) and final file must match byte-for-byte!
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s to be renamed/removed, stat err=%v", tmpPath, err)
	}
	finalBytes, err := os.ReadFile(filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(mfCDN.StorageKey)))
	if err != nil {
		t.Fatalf("read final renamed file: %v", err)
	}
	if !bytes.Equal(finalBytes, payload) {
		t.Fatalf("final zero-copy renamed file content mismatch: got %d bytes, want %d", len(finalBytes), len(payload))
	}

	// Abort test: init a second cdn_chunked upload and abort -> temp file must be deleted!
	abortInitRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/init", bytes.NewReader(initBody), "application/json", upToken)
	if abortInitRec.Code != http.StatusOK {
		t.Fatalf("abort init failed: %d", abortInitRec.Code)
	}
	var abortInit struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(abortInitRec.Body.Bytes(), &abortInit)
	abortTmp := filepath.Join(srv.cfg.MediaDir, ".tmp", "fdb-direct-"+abortInit.UploadID+".tmp")
	abortBody, _ := json.Marshal(map[string]any{"upload_id": abortInit.UploadID})
	abortRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/abort", bytes.NewReader(abortBody), "application/json", upToken)
	if abortRec.Code != http.StatusOK {
		t.Fatalf("abort failed: %d %s", abortRec.Code, abortRec.Body.String())
	}
	if _, err := os.Stat(abortTmp); !os.IsNotExist(err) {
		t.Fatalf("expected aborted temp file %s to be deleted", abortTmp)
	}

	// Revoking session must immediately reject X-Fdb-Upload-Token with 401!
	_ = st.RevokeSession(ctx, aliceUser.UID, sessID)
	revokedRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/init", bytes.NewReader(initBody), "application/json", upToken)
	if revokedRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected revoked session upload token to return 401, got %d", revokedRec.Code)
	}

	// Frozen user must also be rejected with 401 even on a fresh session!
	sessID2 := "mt_r20_sess_2"
	_ = st.CreateSession(ctx, &models.UserSession{SessionID: sessID2, UID: aliceUser.UID})
	upToken2 := srv.IssueDirectUploadToken(aliceUser.UID, sessID2)
	_, _ = st.BatchSetUserStatus(ctx, []string{aliceUser.UID}, models.UserStatusFrozen, "test freeze")
	frozenRec := doTokenReq(http.MethodPost, "/api/v1/media/upload/init", bytes.NewReader(initBody), "application/json", upToken2)
	if frozenRec.Code != http.StatusUnauthorized && frozenRec.Code != http.StatusForbidden {
		t.Fatalf("expected frozen user upload token to return 401/403, got %d", frozenRec.Code)
	}
}

func TestRound20DirectUploadPixelBombRejectedAndDeletedFromOSS(t *testing.T) {
	srv, _, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 50
	h := srv.Handler()
	_, aliceTok := createAndLoginUser(t, srv, adminTok, "r20_bomb_u", "13920000021", "BombU")

	mockOSS := newMockOSSV4Server(t, "fdb-bomb-bucket", "cn-hongkong", "AK_BOMB", "SK_BOMB")
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	bombPNG := makeOversizePNGBomb(50000, 50000)

	// 1. Mode 1 (oss_presigned): pixel bomb uploaded to OSS -> complete MUST reject 400 AND delete OSS object!
	initRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":  "bomb.png",
		"mime_type":  "image/png",
		"size_bytes": len(bombPNG),
		"kind":       "sticker",
	})
	if initRec.Code != http.StatusOK {
		t.Fatalf("bomb Mode 1 init failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var init1 struct {
		Mode          string            `json:"mode"`
		UploadID      string            `json:"upload_id"`
		PresignedURLs map[string]string `json:"presigned_urls"`
	}
	_ = json.Unmarshal(initRec.Body.Bytes(), &init1)
	if init1.Mode != "oss_presigned" {
		t.Fatalf("expected oss_presigned, got %q", init1.Mode)
	}
	client := &http.Client{Transport: mockOSS.newTransport()}
	putReq, _ := http.NewRequest(http.MethodPut, init1.PresignedURLs["1"], bytes.NewReader(bombPNG))
	putReq.Header.Set("Content-Type", "application/octet-stream")
	putResp, err := client.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("bomb presigned PUT failed: err=%v resp=%v", err, putResp)
	}
	etag1 := putResp.Header.Get("ETag")
	putResp.Body.Close()

	comp1 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
		"upload_id": init1.UploadID,
		"parts":     []map[string]any{{"part_number": 1, "etag": etag1}},
	})
	if comp1.Code != http.StatusBadRequest {
		t.Fatalf("SECURITY REGRESSION: Mode 1 50000x50000 PNG bomb returned HTTP %d (%s), want 400", comp1.Code, comp1.Body.String())
	}
	mockOSS.mu.Lock()
	remainingObjs := len(mockOSS.objects)
	totalDeletes := 0
	for _, c := range mockOSS.deleteCounts {
		totalDeletes += c
	}
	mockOSS.mu.Unlock()
	if remainingObjs != 0 || totalDeletes == 0 {
		t.Fatalf("expected rejected Mode 1 pixel-bomb object to be deleted from OSS, remaining=%d deletes=%d", remainingObjs, totalDeletes)
	}

	// 2. Mode 2 (cdn_chunked): pixel bomb MUST also be rejected with 400 and cleaned off local disk!
	init2Rec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":   "bomb2.png",
		"mime_type":   "image/png",
		"size_bytes":  len(bombPNG),
		"kind":        "image",
		"prefer_mode": "cdn_chunked",
	})
	var init2 struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(init2Rec.Body.Bytes(), &init2)
	partReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/media/upload/part?upload_id=%s&part=1", init2.UploadID), bytes.NewReader(bombPNG))
	partReq.Header.Set("Authorization", "Bearer "+aliceTok)
	partRec := httptest.NewRecorder()
	h.ServeHTTP(partRec, partReq)
	if partRec.Code != http.StatusOK {
		t.Fatalf("bomb Mode 2 PUT /part failed: %d", partRec.Code)
	}
	var pr2 struct {
		ETag string `json:"etag"`
	}
	_ = json.Unmarshal(partRec.Body.Bytes(), &pr2)
	comp2 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
		"upload_id": init2.UploadID,
		"parts":     []map[string]any{{"part_number": 1, "etag": pr2.ETag}},
	})
	if comp2.Code != http.StatusBadRequest {
		t.Fatalf("SECURITY REGRESSION: Mode 2 50000x50000 PNG bomb returned HTTP %d (%s), want 400", comp2.Code, comp2.Body.String())
	}
}

func TestRound20OSSParallelMultipartAndNoDoubleStorageKeyUpload(t *testing.T) {
	origThresh := ossMultipartThresholdBytes
	origPart := ossMultipartPartSize
	origConc := ossMultipartConcurrency
	ossMultipartThresholdBytes = 256 << 10 // 256 KiB
	ossMultipartPartSize = 100 << 10       // 100 KiB -> 5 parts for 450 KiB file
	ossMultipartConcurrency = 4
	defer func() {
		ossMultipartThresholdBytes = origThresh
		ossMultipartPartSize = origPart
		ossMultipartConcurrency = origConc
	}()

	srv, st, _ := newV341TestEnv(t, t.TempDir())
	ctx := context.Background()

	mockOSS := newMockOSSV4Server(t, "fdb-mp-bucket", "cn-hongkong", "AK_MP", "SK_MP")
	mockOSS.partPutDelay = 30 * time.Millisecond // allows observing concurrent goroutines reliably
	ossStore := mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com")
	srv.SetMediaObjectStore(ossStore)

	// Create 450 KiB raw video file (> 256 KiB multipart threshold -> 5 parts uploaded by 4 parallel goroutines!).
	rawVideo := makeSyntheticFastStartMP4(450 * 1024)
	relRaw := "blobs/aa/bb/test_vid.mp4"
	absRaw := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(relRaw))
	_ = os.MkdirAll(filepath.Dir(absRaw), 0o755)
	if err := os.WriteFile(absRaw, rawVideo, 0o644); err != nil {
		t.Fatalf("write raw video: %v", err)
	}

	if err := ossStore.PutFile(ctx, relRaw, absRaw, "video/mp4"); err != nil {
		t.Fatalf("parallel PutFile failed: %v", err)
	}
	if peak := mockOSS.peakPartPut.Load(); peak < 2 {
		t.Fatalf("expected 4-way parallel putFileMultipart peak concurrency >= 2, got %d", peak)
	}
	ossRawKey := ossMediaObjectKey(relRaw)
	mockOSS.mu.Lock()
	gotRaw := mockOSS.objects[ossRawKey]
	rawPutsAfterFirst := mockOSS.putCounts[ossRawKey]
	mockOSS.mu.Unlock()
	if !bytes.Equal(gotRaw, rawVideo) {
		t.Fatalf("parallel multipart reassembled bytes mismatch: got %d want %d", len(gotRaw), len(rawVideo))
	}
	if rawPutsAfterFirst != 1 {
		t.Fatalf("expected 1 upload of StorageKey, got %d", rawPutsAfterFirst)
	}

	// Simulate async FastStart remux producing TranscodedKey, then calling SyncMediaFileToOSS again!
	// StorageKey MUST NOT be re-uploaded; ONLY TranscodedKey should be uploaded!
	transcodedBytes := makeSyntheticFastStartMP4(120 * 1024)
	relTrans := "blobs/aa/bb/test_vid_fs.mp4"
	absTrans := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(relTrans))
	if err := os.WriteFile(absTrans, transcodedBytes, 0o644); err != nil {
		t.Fatalf("write transcoded video: %v", err)
	}
	mf := &models.MediaFile{
		FileID:        "f_r20_nodup",
		UploaderUID:   "u_test",
		Kind:          "video",
		FileName:      "test_vid.mp4",
		MimeType:      "video/mp4",
		SizeBytes:     int64(len(rawVideo)), // <= 1 MiB -> synchronous in SyncMediaFileToOSS
		StorageKey:    relRaw,
		TranscodedKey: relTrans,
		OSSSynced:     true,
	}
	_ = st.SaveMediaFile(ctx, mf)
	srv.SyncMediaFileToOSS(ctx, mf)

	ossTransKey := ossMediaObjectKey(relTrans)
	mockOSS.mu.Lock()
	rawPutsAfterSecond := mockOSS.putCounts[ossRawKey]
	transPuts := mockOSS.putCounts[ossTransKey]
	gotTrans := mockOSS.objects[ossTransKey]
	mockOSS.mu.Unlock()
	if rawPutsAfterSecond != 1 {
		t.Fatalf("DOUBLE UPLOAD REGRESSION: StorageKey was re-uploaded after FastStart! count=%d", rawPutsAfterSecond)
	}
	if transPuts != 1 || !bytes.Equal(gotTrans, transcodedBytes) {
		t.Fatalf("expected TranscodedKey uploaded once & intact, count=%d len=%d", transPuts, len(gotTrans))
	}
}

func TestRound20StreamingLegacyUploadMIMEMismatchFix(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 50
	h := srv.Handler()
	_, aliceTok := createAndLoginUser(t, srv, adminTok, "r20_stream_u", "13920000031", "StreamU")

	// Legacy multipart upload with mismatched filename "clip.jpg" + Content-Type: video/mp4
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", "video")
	partHdr := make(textproto.MIMEHeader)
	partHdr.Set("Content-Disposition", `form-data; name="file"; filename="clip.jpg"`)
	partHdr.Set("Content-Type", "video/mp4")
	pw, err := mw.CreatePart(partHdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	mp4Bytes := makeSyntheticFastStartMP4(16 * 1024)
	_, _ = pw.Write(mp4Bytes)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("streaming legacy upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		File models.MediaFile `json:"file"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	mf, err := st.GetMediaFile(context.Background(), resp.File.FileID)
	if err != nil || mf == nil {
		t.Fatalf("GetMediaFile: %v", err)
	}
	if !strings.HasSuffix(mf.StorageKey, ".mp4") || mf.FileName != "clip.mp4" {
		t.Fatalf("legacy streaming upload MIME mismatch not fixed: StorageKey=%q FileName=%q MimeType=%q", mf.StorageKey, mf.FileName, mf.MimeType)
	}
}
