package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound12VideoAvatarNormalizationAndHydration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	srv.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	h := srv.Handler()

	// Generate a real 12-second 800x600 MP4 WITH audio via ffmpeg.
	tmpDir := t.TempDir()
	srcMP4 := filepath.Join(tmpDir, "long_avatar_with_audio.mp4")
	cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=12:size=800x600:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", srcMP4,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate fixture failed: %v (%s)", err, string(out))
	}
	rawMP4, err := os.ReadFile(srcMP4)
	if err != nil {
		t.Fatalf("read fixture mp4: %v", err)
	}

	// Upload as kind=avatar with start_sec=1, end_sec=12 (>10s, MUST be clamped to <=10.0s), cover_sec=2.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", "avatar")
	_ = mw.WriteField("start_sec", "1")
	_ = mw.WriteField("end_sec", "12")
	_ = mw.WriteField("cover_sec", "2")
	fw, err := mw.CreateFormFile("file", "avatar_clip.mp4")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write(rawMP4)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("avatar video upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var upWrap struct {
		File struct {
			FileID     string `json:"file_id"`
			URL        string `json:"url"`
			PosterURL  string `json:"poster_url"`
			DurationMS int    `json:"duration_ms"`
			Width      int    `json:"width"`
			Height     int    `json:"height"`
		} `json:"file"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &upWrap); err != nil {
		t.Fatalf("unmarshal upload resp: %v", err)
	}
	upResp := upWrap.File
	if upResp.FileID == "" || upResp.PosterURL == "" {
		t.Fatalf("expected FileID and PosterURL, got %+v", upResp)
	}
	if upResp.DurationMS <= 0 || upResp.DurationMS > 10500 {
		t.Fatalf("expected trimmed duration <= 10.5s, got %dms", upResp.DurationMS)
	}
	if upResp.Width != upResp.Height || upResp.Width > 640 {
		t.Fatalf("expected 1:1 <= 640x640 video avatar, got %dx%d", upResp.Width, upResp.Height)
	}
	mf, err := st.GetMediaFile(context.Background(), upResp.FileID)
	if err != nil || mf == nil || mf.PosterKey == "" {
		t.Fatalf("expected persisted video avatar MediaFile with PosterKey, got %+v err=%v", mf, err)
	}
	outAbs := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(mf.StorageKey))
	if ProbeVideoHasAudio(context.Background(), outAbs) {
		t.Fatalf("expected NormalizeVideoAvatar to strip audio (-an), but audio stream still present")
	}

	// Set as profile video avatar & verify GET /api/v1/auth/me returns CDN-signed avatar_url + avatar_video_url!
	patchRec := doReq(t, h, http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"avatar_url":            "/api/v1/media/" + upResp.FileID + "/poster",
		"video_file_id":         upResp.FileID,
		"avatar_video_start_ts": 1.5,
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch profile video avatar failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	meRec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", aliceTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/me failed: %d %s", meRec.Code, meRec.Body.String())
	}
	var meResp struct {
		User models.User `json:"user"`
	}
	_ = json.Unmarshal(meRec.Body.Bytes(), &meResp)
	if !strings.HasPrefix(meResp.User.AvatarURL, "https://cdn.aiwl2027.com/api/v1/media/") {
		t.Fatalf("expected CDN-signed avatar_url, got %q", meResp.User.AvatarURL)
	}
	if !meResp.User.HasVideoAvatar || meResp.User.VideoFileID != upResp.FileID || !strings.HasPrefix(meResp.User.AvatarVideoURL, "https://cdn.aiwl2027.com/api/v1/media/") {
		t.Fatalf("expected hydrated video avatar fields on /auth/me, got %+v", meResp.User)
	}
}

func TestRound12OSSMediaObjectStoreAndLocalLRUFallback(t *testing.T) {
	srv, st, _, aliceTok, _ := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Mock Aliyun OSS HTTP endpoint supporting PUT, GET (+Range 206), HEAD, DELETE.
	var mu sync.Mutex
	objects := map[string][]byte{}
	ossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS4-HMAC-SHA256 ") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[key] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			b, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			b, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				parts := strings.SplitN(spec, "-", 2)
				start, _ := strconv.Atoi(parts[0])
				end, _ := strconv.Atoi(parts[1])
				if end >= len(b) {
					end = len(b) - 1
				}
				slice := b[start : end+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer ossServer.Close()

	// Point MediaObjectStore to our mock OSS endpoint via custom RoundTripper forwarding virtual-hosted requests.
	mockTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = "http"
		cloned.URL.Host = strings.TrimPrefix(ossServer.URL, "http://")
		return ossServer.Client().Transport.RoundTrip(cloned)
	})
	ossStore := NewMediaObjectStore(&ossRuntimeConfig{
		Bucket:          "test-bucket",
		Region:          "cn-hongkong",
		Endpoint:        "oss-cn-hongkong.aliyuncs.com",
		AccessKeyID:     "AKID_TEST",
		AccessKeySecret: "SECRET_TEST",
	}, &http.Client{Transport: mockTransport})
	srv.mediaOSS = ossStore

	// 1. Upload file -> syncs to OSS and marks oss_synced=true!
	payloadData := []byte("Round12 OSS Media Object Store Payload Bytes 0123456789ABCDEF")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", "file")
	fw, _ := mw.CreateFormFile("file", "report.txt")
	_, _ = fw.Write(payloadData)
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated && upRec.Code != http.StatusOK {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upResp struct {
		File struct {
			FileID string `json:"file_id"`
		} `json:"file"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upResp)
	mf, _ := st.GetMediaFile(ctx, upResp.File.FileID)
	if mf == nil || !mf.OSSSynced {
		t.Fatalf("expected mf.OSSSynced=true after sync OSS upload, got %+v", mf)
	}

	// 2. Delete local file (simulating 7-day LRU eviction) -> REST download & MTProto Range fallback MUST serve exact bytes from OSS!
	localAbs := filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(mf.StorageKey))
	_ = os.Remove(localAbs)

	dlRec := doReq(t, h, http.MethodGet, "/api/v1/media/"+mf.FileID, aliceTok, nil)
	if dlRec.Code != http.StatusOK || !bytes.Equal(dlRec.Body.Bytes(), payloadData) {
		t.Fatalf("expected OSS fallback HTTP 200 exact bytes, got code=%d body=%q", dlRec.Code, dlRec.Body.String())
	}

	// Range read helper used by MTProto upload.getFile when local SSD cache evicted:
	_ = os.Remove(localAbs)
	chunk, err := srv.ReadMediaRangeFromOSS(ctx, mf.StorageKey, 8, 12)
	if err != nil || string(chunk) != string(payloadData[8:20]) {
		t.Fatalf("ReadMediaRangeFromOSS mismatch: chunk=%q err=%v", string(chunk), err)
	}

	// 3. Eviction safety: unsynced old file MUST NOT be deleted, while synced old file IS evicted!
	unsyncedPath := filepath.Join(srv.cfg.MediaDir, "unsynced_old.bin")
	_ = os.WriteFile(unsyncedPath, []byte("never-delete-me"), 0o600)
	oldTS := time.Now().Add(-15 * 24 * time.Hour)
	_ = os.Chtimes(unsyncedPath, oldTS, oldTS)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fid_unsynced_old",
		UploaderUID: "u_r6_alice",
		Kind:        "file",
		MimeType:    "application/octet-stream",
		StorageKey:  "unsynced_old.bin",
		SizeBytes:   15,
		OSSSynced:   false,
		CreatedAt:   oldTS,
	})
	_ = os.WriteFile(localAbs, payloadData, 0o600)
	_ = os.Chtimes(localAbs, oldTS, oldTS)
	mf.CreatedAt = oldTS
	_ = st.SaveMediaFile(ctx, mf)

	evicted, _ := srv.EvictOldLocalMediaCache(ctx, 7*24*time.Hour, 0)
	if evicted < 1 {
		t.Fatalf("expected at least 1 synced old local cache file evicted, got %d", evicted)
	}
	if _, err := os.Stat(unsyncedPath); err != nil {
		t.Fatalf("SAFETY REGRESSION: unsynced file was evicted! err=%v", err)
	}

	// 4. Delete from OSS cleans up remote object.
	srv.DeleteMediaFileFromOSS(ctx, *mf)
	if _, _, exists, _ := ossStore.HeadObject(ctx, mf.StorageKey); exists {
		t.Fatalf("expected OSS object deleted after DeleteMediaFileFromOSS")
	}
}

func TestRound12P0AsyncVideoImmutabilityAndRESTContentNormalization(t *testing.T) {
	srv, st, _, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")

	// 1. P0-2: REST POST /api/v1/messages/send with legacy {"content": "..."} MUST populate payload["text"]!
	sendRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   "u_r6_bob",
		"channel_type": 1,
		"msg_type":     models.MsgTypeText,
		"payload": map[string]any{
			"content": "REST legacy content field",
		},
	})
	if sendRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/messages/send failed: %d %s", sendRec.Code, sendRec.Body.String())
	}
	dmKey := canonicalPersonChannel("u_r6_alice", "u_r6_bob")
	msgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 10)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 saved DM message, got %d", len(msgs))
	}
	var savedPayload map[string]any
	_ = json.Unmarshal([]byte(msgs[0].PayloadJSON), &savedPayload)
	if savedPayload["text"] != "REST legacy content field" {
		t.Fatalf("P0-2 REGRESSION: expected payload[text] populated from content, got %+v", savedPayload)
	}

	// 2. P0-5: runAsyncVideoPostProcessJob writes faststart variant to TranscodedKey without mutating StorageKey or SizeBytes!
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		origName := "p05_orig_video.mp4"
		origAbs := filepath.Join(srv.cfg.MediaDir, origName)
		cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=15",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", origAbs,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg p05 fixture failed: %v (%s)", err, string(out))
		}
		fi, _ := os.Stat(origAbs)
		origSize := fi.Size()
		mf := &models.MediaFile{
			FileID:      "fid_p05_video",
			UploaderUID: "u_r6_alice",
			Kind:        "video",
			FileName:    "clip.mp4",
			MimeType:    "video/mp4",
			StorageKey:  origName,
			SizeBytes:   origSize,
			CreatedAt:   time.Now(),
		}
		_ = st.SaveMediaFile(ctx, mf)
		done := make(chan struct{})
		runAsyncVideoPostProcessJob(VideoPostProcessJob{
			MediaDir:    srv.cfg.MediaDir,
			BlobBaseRel: "p05_orig_video",
			StorageKey:  origName,
			AbsPath:     origAbs,
			OrigName:    "clip.mp4",
			Store:       st,
			FileID:      mf.FileID,
			OnUpdated: func(*models.MediaFile) {
				close(done)
			},
		})
		<-done
		updated, _ := st.GetMediaFile(ctx, mf.FileID)
		if updated.StorageKey != origName || updated.SizeBytes != origSize {
			t.Fatalf("P0-5 REGRESSION: StorageKey/SizeBytes mutated! got key=%q size=%d want key=%q size=%d",
				updated.StorageKey, updated.SizeBytes, origName, origSize)
		}
		if _, err := os.Stat(origAbs); err != nil {
			t.Fatalf("P0-5 REGRESSION: original file deleted while MTProto relies on it: %v", err)
		}
		if updated.TranscodedKey == "" || updated.TranscodedKey == updated.StorageKey {
			t.Fatalf("expected separate TranscodedKey populated, got %q", updated.TranscodedKey)
		}
		if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir, filepath.FromSlash(updated.TranscodedKey))); err != nil {
			t.Fatalf("expected TranscodedKey file to exist on disk: %v", err)
		}
	}
	_ = bobTok
}

func TestRound12SecuritySSRFMediaIDORAdminHierarchyAndEndpoints(t *testing.T) {
	srv, st, adminTok, aliceTok, bobTok := newRound6APITestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// 1. P0-6: WebPush SSRF blocks http://, loopback, RFC1918, and CGNAT 100.64.0.0/10!
	for _, badEndpoint := range []string{
		"http://fcm.googleapis.com/fcm/send/abc",
		"https://127.0.0.1/push",
		"https://100.64.0.1/push",
		"https://10.0.0.5/push",
		"https://0.0.0.1/push",
		"https://198.18.0.1/push",
	} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/push/subscribe", aliceTok, map[string]any{
			"endpoint": badEndpoint,
			"p256dh":   "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
			"auth":     "tBHItJI5svbpez7KI4CCXg",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-6 SSRF REGRESSION: expected 400 for endpoint %q, got %d %s", badEndpoint, rec.Code, rec.Body.String())
		}
	}
	if !isPrivateOrBlockedHost("100.64.10.20") || !isPrivateOrBlockedHost("0.0.0.0") || !isPrivateOrBlockedHost("198.18.1.1") {
		t.Fatalf("expected CGNAT/0.0.0.0/benchmark CIDRs blocked by isPrivateOrBlockedHost")
	}

	// 2. Media IDOR: Charlie (3rd party) CANNOT download Alice's private DM file, while Alice & signed URL can!
	charlie := &models.User{
		UID:          "u_r12_charlie",
		Username:     "r12charlie",
		Nickname:     "Charlie",
		PasswordHash: "x",
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	_ = st.CreateUser(ctx, charlie)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_r12_charlie",
		UID:          charlie.UID,
		DeviceName:   "CharlieTest",
		Platform:     "web",
		CreatedAt:    time.Now(),
		LastActiveAt: time.Now(),
	})
	charlieTok, _ := srv.signJWTWithSession(charlie, "sess_r12_charlie")

	privBytes := []byte("top-secret-dm-doc-payload")
	var upBody bytes.Buffer
	mw := multipart.NewWriter(&upBody)
	_ = mw.WriteField("kind", "file")
	fw, _ := mw.CreateFormFile("file", "secret.pdf")
	_, _ = fw.Write(privBytes)
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &upBody)
	upReq.Header.Set("Authorization", "Bearer "+aliceTok)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated && upRec.Code != http.StatusOK {
		t.Fatalf("alice upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upRes struct {
		File struct {
			FileID string `json:"file_id"`
		} `json:"file"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upRes)

	// Charlie has no access -> 403!
	charlieDL := doReq(t, h, http.MethodGet, "/api/v1/media/"+upRes.File.FileID, charlieTok, nil)
	if charlieDL.Code != http.StatusForbidden {
		t.Fatalf("IDOR REGRESSION: expected 403 for unrelated user Charlie, got %d", charlieDL.Code)
	}
	// Alice (uploader) -> 200!
	aliceDL := doReq(t, h, http.MethodGet, "/api/v1/media/"+upRes.File.FileID, aliceTok, nil)
	if aliceDL.Code != http.StatusOK {
		t.Fatalf("expected 200 for uploader Alice, got %d", aliceDL.Code)
	}
	// Cross-user SHA256 dedup: Bob uploads identical bytes -> gets Bob's OWN file_id pointing to shared StorageKey!
	var upBodyBob bytes.Buffer
	mwBob := multipart.NewWriter(&upBodyBob)
	_ = mwBob.WriteField("kind", "file")
	fwBob, _ := mwBob.CreateFormFile("file", "secret_copy.pdf")
	_, _ = fwBob.Write(privBytes)
	_ = mwBob.Close()
	upReqBob := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &upBodyBob)
	upReqBob.Header.Set("Authorization", "Bearer "+bobTok)
	upReqBob.Header.Set("Content-Type", mwBob.FormDataContentType())
	upRecBob := httptest.NewRecorder()
	h.ServeHTTP(upRecBob, upReqBob)
	var upResBob struct {
		File struct {
			FileID string `json:"file_id"`
		} `json:"file"`
	}
	_ = json.Unmarshal(upRecBob.Body.Bytes(), &upResBob)
	if upResBob.File.FileID == "" || upResBob.File.FileID == upRes.File.FileID {
		t.Fatalf("expected distinct per-uploader file_id on cross-user SHA256 dedup, got alice=%q bob=%q", upRes.File.FileID, upResBob.File.FileID)
	}
	mfAlice, _ := st.GetMediaFile(ctx, upRes.File.FileID)
	mfBob, _ := st.GetMediaFile(ctx, upResBob.File.FileID)
	if mfBob.UploaderUID != "u_r6_bob" || mfBob.StorageKey == mfAlice.StorageKey {
		t.Fatalf("R25-SRV-16: expected bob UploaderUID with isolated per-uploader StorageKey, got bob=%+v alice=%+v", mfBob, mfAlice)
	}

	// 3. Admin batch hierarchy: regular admin CANNOT freeze another admin!
	regAdmin1 := &models.User{UID: "u_r12_adm1", Username: "r12adm1", Nickname: "Adm1", PasswordHash: "x", Role: models.RoleAdmin, Status: "active", CreatedAt: time.Now()}
	regAdmin2 := &models.User{UID: "u_r12_adm2", Username: "r12adm2", Nickname: "Adm2", PasswordHash: "x", Role: models.RoleAdmin, Status: "active", CreatedAt: time.Now()}
	_ = st.CreateUser(ctx, regAdmin1)
	_ = st.CreateUser(ctx, regAdmin2)
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "sess_r12_adm1",
		UID:          regAdmin1.UID,
		DeviceName:   "Admin1Test",
		Platform:     "web",
		CreatedAt:    time.Now(),
		LastActiveAt: time.Now(),
	})
	regAdmin1Tok, _ := srv.signJWTWithSession(regAdmin1, "sess_r12_adm1")

	batchRec := doReq(t, h, http.MethodPost, "/api/v1/admin/users/batch", regAdmin1Tok, map[string]any{
		"action": "freeze",
		"uids":   []string{regAdmin2.UID},
	})
	if batchRec.Code == http.StatusOK {
		// Even if endpoint returns 200 with skipped count, regAdmin2 MUST remain active!
		adm2After, _ := st.GetUserByUID(ctx, regAdmin2.UID)
		if adm2After.Status != "active" {
			t.Fatalf("ADMIN HIERARCHY REGRESSION: regular admin froze peer admin! status=%q", adm2After.Status)
		}
	} else if batchRec.Code != http.StatusForbidden {
		t.Fatalf("unexpected status for regular admin freezing peer admin: %d %s", batchRec.Code, batchRec.Body.String())
	}

	// 4. Deep-link landing pages (/u/*, /join/*, /contact/*) and /api/v1/groups/resolve/{username} 200 not-found!
	for _, path := range []string{"/u/test01", "/join/invite123", "/contact/tok999"} {
		dl := doReq(t, h, http.MethodGet, path, "", nil)
		if dl.Code != http.StatusOK || !strings.Contains(dl.Body.String(), "fdb://") || !strings.Contains(dl.Body.String(), "https://dl.aiwl2027.com/") {
			t.Fatalf("unexpected deep-link page for %s: code=%d", path, dl.Code)
		}
	}
	resNotFound := doReq(t, h, http.MethodGet, "/api/v1/groups/resolve/does_not_exist_999", aliceTok, nil)
	if resNotFound.Code != http.StatusOK || !strings.Contains(resNotFound.Body.String(), `"found":false`) {
		t.Fatalf("expected 200 found:false on missing group resolve, got %d %s", resNotFound.Code, resNotFound.Body.String())
	}
	resStrict := doReq(t, h, http.MethodGet, "/api/v1/groups/resolve/does_not_exist_999?strict=1", aliceTok, nil)
	if resStrict.Code != http.StatusNotFound {
		t.Fatalf("expected 404 with ?strict=1, got %d", resStrict.Code)
	}

	// 5. 13-Probe Inspector + POST /api/v1/admin/health/mark-read!
	srv.SetInspectorHooks(InspectorHooks{
		CheckBuiltinStickers:     func() (int, []string) { return 10, nil },
		ProbeMTProtoFraming:      func(context.Context) (bool, string) { return true, "ok" },
		ProbeTextParity:          func(context.Context) (bool, string) { return true, "ok" },
		ProbeReconnectDeviceMeta: func(context.Context) (bool, string) { return true, "ok" },
	})
	scanRec := doReq(t, h, http.MethodPost, "/api/v1/admin/inspector/scan", adminTok, nil)
	if scanRec.Code != http.StatusOK {
		t.Fatalf("inspector scan failed: %d %s", scanRec.Code, scanRec.Body.String())
	}
	var scanResp struct {
		Results []InspectorProbeResult `json:"results"`
	}
	_ = json.Unmarshal(scanRec.Body.Bytes(), &scanResp)
	if len(scanResp.Results) != len(inspectorAllProbeKeys) {
		t.Fatalf("expected %d inspector probes, got %d (%s)", len(inspectorAllProbeKeys), len(scanResp.Results), scanRec.Body.String())
	}
	markReadRec := doReq(t, h, http.MethodPost, "/api/v1/admin/health/mark-read", adminTok, nil)
	if markReadRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/admin/health/mark-read failed: %d %s", markReadRec.Code, markReadRec.Body.String())
	}

	// 6. SanitizeDeviceDisplay scrubs go1.*, linux, unknownAndroid, Go-http-client!
	dev, sys := SanitizeDeviceDisplay("go1.26.0 (linux)", "linux", "")
	if strings.Contains(strings.ToLower(dev+sys), "go1.") || strings.Contains(strings.ToLower(dev+sys), "linux") {
		t.Fatalf("SanitizeDeviceDisplay leaked technical words: dev=%q sys=%q", dev, sys)
	}
	dev2, _ := SanitizeDeviceDisplay("unknownAndroid SDK built for x86_64", "Android 14", "android")
	if dev2 != "Android 设备" {
		t.Fatalf("expected sanitized Android 设备, got %q", dev2)
	}

	// 7. ListDialogs Migration 017 filtering (local hidden + recalled fallback)!
	_ = st.AddFriend(ctx, "u_r6_alice", "u_r6_bob", "")
	_ = st.AddFriend(ctx, "u_r6_bob", "u_r6_alice", "")
	dmKey := canonicalPersonChannel("u_r6_alice", "u_r6_bob")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r12_dlg_1",
		FromUID:     "u_r6_alice",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"kept msg"}`,
		CreatedAt:   time.Now().Add(-2 * time.Minute),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r12_dlg_2",
		FromUID:     "u_r6_alice",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"hidden msg"}`,
		CreatedAt:   time.Now().Add(-1 * time.Minute),
	})
	_ = st.HideMessageForUser(ctx, "u_r6_bob", dmKey, "r12_dlg_2")
	dlgs, _, err := st.ListDialogs(ctx, "u_r6_bob", false, "", 50)
	if err != nil {
		t.Fatalf("ListDialogs: %v", err)
	}
	foundBobDlg := false
	for _, d := range dlgs {
		if d.ChannelID == "u_r6_alice" && d.ChannelType == models.ChannelTypePerson {
			foundBobDlg = true
			if d.LastMessage == nil || d.LastMessage.MessageID != "r12_dlg_1" {
				t.Fatalf("expected ListDialogs to skip hidden r12_dlg_2 and show r12_dlg_1, got %+v", d.LastMessage)
			}
		}
	}
	if !foundBobDlg {
		t.Fatalf("expected dialog with alice in Bob's ListDialogs")
	}
}

func TestRound12WebQRLoginBridgeAndDeepLinkRedirect(t *testing.T) {
	srv, _, adminTok, _, _ := newRound6APITestServer(t)
	h := srv.Handler()

	// 1. Create QR login token
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/qr/create", strings.NewReader(`{"device_name":"发电报网页端","platform":"web"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("qr create status=%d body=%s", w.Code, w.Body.String())
	}
	var createResp struct {
		Token string `json:"token"`
		QRURL string `json:"qr_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &createResp); err != nil || createResp.Token == "" || !strings.HasPrefix(createResp.QRURL, "tg://login?token=") {
		t.Fatalf("unexpected qr create resp: %s", w.Body.String())
	}

	// 2. Poll before accept -> pending
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/v1/auth/qr/status?token="+createResp.Token, nil))
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"pending"`) {
		t.Fatalf("expected pending, got status=%d body=%s", w2.Code, w2.Body.String())
	}

	// 3. Accept the QR token as authenticated admin
	w3 := httptest.NewRecorder()
	accReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/qr/accept", strings.NewReader(`{"token":"`+createResp.QRURL+`"}`))
	accReq.Header.Set("Authorization", "Bearer "+adminTok)
	accReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w3, accReq)
	if w3.Code != http.StatusOK {
		t.Fatalf("qr accept status=%d body=%s", w3.Code, w3.Body.String())
	}

	// 4. Poll after accept -> authorized with JWT and user
	w4 := httptest.NewRecorder()
	h.ServeHTTP(w4, httptest.NewRequest(http.MethodGet, "/api/v1/auth/qr/status?token="+createResp.Token, nil))
	if w4.Code != http.StatusOK || !strings.Contains(w4.Body.String(), `"authorized"`) || !strings.Contains(w4.Body.String(), `"token"`) {
		t.Fatalf("expected authorized with token, got status=%d body=%s", w4.Code, w4.Body.String())
	}

	// 5. Re-poll consumed token -> expired
	w5 := httptest.NewRecorder()
	h.ServeHTTP(w5, httptest.NewRequest(http.MethodGet, "/api/v1/auth/qr/status?token="+createResp.Token, nil))
	if w5.Code != http.StatusOK || !strings.Contains(w5.Body.String(), `"expired"`) {
		t.Fatalf("expected expired after consume, got status=%d body=%s", w5.Code, w5.Body.String())
	}

	// 6. Deep-link /+86... and Host: aiwl2027.com omits web-origin hash link
	w6 := httptest.NewRecorder()
	dlReq := httptest.NewRequest(http.MethodGet, "https://aiwl2027.com/+8613800000001", nil)
	dlReq.Host = "aiwl2027.com"
	h.ServeHTTP(w6, dlReq)
	if w6.Code != http.StatusOK || !strings.Contains(w6.Body.String(), "fdb://resolve?phone=8613800000001") || strings.Contains(w6.Body.String(), "在网页版中继续") {
		t.Fatalf("unexpected /+86 deep-link resp: status=%d body=%s", w6.Code, w6.Body.String())
	}
}

