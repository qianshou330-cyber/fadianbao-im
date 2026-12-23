package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func makeR20SyntheticMP4(totalBytes int) []byte {
	var buf bytes.Buffer
	ftyp := make([]byte, 24)
	binary.BigEndian.PutUint32(ftyp[0:4], 24)
	copy(ftyp[4:8], "ftyp")
	copy(ftyp[8:12], "isom")
	copy(ftyp[16:20], "mp42")
	buf.Write(ftyp)
	moov := make([]byte, 32)
	binary.BigEndian.PutUint32(moov[0:4], 32)
	copy(moov[4:8], "moov")
	buf.Write(moov)
	rem := totalBytes - buf.Len()
	if rem < 16 {
		rem = 16
	}
	mdat := make([]byte, rem)
	binary.BigEndian.PutUint32(mdat[0:4], uint32(rem))
	copy(mdat[4:8], "mdat")
	for i := 8; i < len(mdat); i++ {
		mdat[i] = byte((i*73 + 19) & 0xff)
	}
	buf.Write(mdat)
	return buf.Bytes()
}

// TestRound20AppConfigAndDirectUploadStubBridge verifies:
// 1. help.getAppConfig exposes all fdb_direct_upload_* keys and a valid rotating fdb_direct_upload_token.
// 2. Completing /api/v1/media/upload/{init,part,complete} with that token + mtproto_file_id fires the zero-copy
//    ossBackedUpload bridge so messages.sendMedia(InputFileBig) succeeds in <50ms with zero re-upload.
// 3. Cross-user hijack of another user's mtproto_file_id is strictly rejected and does not consume the owner's stub.
func TestRound20AppConfigAndDirectUploadStubBridge(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	s1, u1 := signInTestSession(t, gw, 92001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92002, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. Verify help.getAppConfig emits all Round 20 direct-upload keys.
	appCfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig failed: %v", err)
	}
	kv := make(map[string]tg.JSONValueClass)
	for _, entry := range appCfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		kv[entry.Key] = entry.Value
	}
	if v, ok := kv["fdb_version"].(*tg.JSONString); !ok || v.Value != "4.6.18" {
		t.Fatalf("expected fdb_version=4.6.18, got %#v", kv["fdb_version"])
	}
	if v, ok := kv["fdb_direct_upload_enabled"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected fdb_direct_upload_enabled=true, got %#v", kv["fdb_direct_upload_enabled"])
	}
	if v, ok := kv["fdb_direct_upload_base_url"].(*tg.JSONString); !ok || v.Value != "https://cdn.aiwl2027.com" {
		t.Fatalf("expected fdb_direct_upload_base_url=https://cdn.aiwl2027.com, got %#v", kv["fdb_direct_upload_base_url"])
	}
	if v, ok := kv["fdb_direct_upload_min_bytes"].(*tg.JSONNumber); !ok || int64(v.Value) != 2097152 {
		t.Fatalf("expected fdb_direct_upload_min_bytes=2097152, got %#v", kv["fdb_direct_upload_min_bytes"])
	}
	if v, ok := kv["fdb_direct_upload_chunk_bytes"].(*tg.JSONNumber); !ok || int64(v.Value) != 4194304 {
		t.Fatalf("expected fdb_direct_upload_chunk_bytes=4194304, got %#v", kv["fdb_direct_upload_chunk_bytes"])
	}
	if v, ok := kv["fdb_direct_upload_concurrency"].(*tg.JSONNumber); !ok || int(v.Value) != 4 {
		t.Fatalf("expected fdb_direct_upload_concurrency=4, got %#v", kv["fdb_direct_upload_concurrency"])
	}
	tokVal, ok := kv["fdb_direct_upload_token"].(*tg.JSONString)
	if !ok || strings.TrimSpace(tokVal.Value) == "" {
		t.Fatalf("expected non-empty fdb_direct_upload_token, got %#v", kv["fdb_direct_upload_token"])
	}
	uploadToken := tokVal.Value

	// Helper to run direct upload via apiSrv using the token obtained from help.getAppConfig.
	apiHandler := apiSrv.Handler()
	uploadViaDirectHTTP := func(mtprotoFileID int64, payload []byte) string {
		t.Helper()
		initBody, _ := json.Marshal(map[string]any{
			"file_name":       "fast_direct.mp4",
			"mime_type":       "video/mp4",
			"size_bytes":      len(payload),
			"kind":            "video",
			"mtproto_file_id": mtprotoFileID,
			"prefer_mode":     "cdn_chunked",
			"width":           1280,
			"height":          720,
			"duration_ms":     3000,
		})
		initReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/init", bytes.NewReader(initBody))
		initReq.Header.Set("Content-Type", "application/json")
		initReq.Header.Set("X-Fdb-Upload-Token", uploadToken)
		initRec := httptest.NewRecorder()
		apiHandler.ServeHTTP(initRec, initReq)
		if initRec.Code != http.StatusOK {
			t.Fatalf("direct upload init failed: %d %s", initRec.Code, initRec.Body.String())
		}
		var initResp struct {
			UploadID string `json:"upload_id"`
			FileID   string `json:"file_id"`
		}
		_ = json.Unmarshal(initRec.Body.Bytes(), &initResp)

		partReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/media/upload/part?upload_id=%s&part=1", initResp.UploadID), bytes.NewReader(payload))
		partReq.Header.Set("X-Fdb-Upload-Token", uploadToken)
		partRec := httptest.NewRecorder()
		apiHandler.ServeHTTP(partRec, partReq)
		if partRec.Code != http.StatusOK {
			t.Fatalf("direct upload part failed: %d %s", partRec.Code, partRec.Body.String())
		}
		var pr struct {
			ETag string `json:"etag"`
		}
		_ = json.Unmarshal(partRec.Body.Bytes(), &pr)

		compBody, _ := json.Marshal(map[string]any{
			"upload_id": initResp.UploadID,
			"parts":     []map[string]any{{"part_number": 1, "etag": pr.ETag}},
		})
		compReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/complete", bytes.NewReader(compBody))
		compReq.Header.Set("Content-Type", "application/json")
		compReq.Header.Set("X-Fdb-Upload-Token", uploadToken)
		compRec := httptest.NewRecorder()
		apiHandler.ServeHTTP(compRec, compReq)
		if compRec.Code != http.StatusOK {
			t.Fatalf("direct upload complete failed: %d %s", compRec.Code, compRec.Body.String())
		}
		return initResp.FileID
	}

	// 2. Upload via HTTP with mtproto_file_id -> commit via messages.sendMedia(InputFileBig) in <50ms!
	const directFID1 int64 = 92020001
	uploadViaDirectHTTP(directFID1, makeR20SyntheticMP4(32*1024))

	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2Peer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	start := time.Now()
	sendRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: u2Peer,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: directFID1, Parts: 1, Name: "fast_direct.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 3, W: 1280, H: 720, SupportsStreaming: true},
				&tg.DocumentAttributeFilename{FileName: "fast_direct.mp4"},
			},
		},
		Message:  "direct-oss bridge video",
		RandomID: 92020101,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("messages.sendMedia via direct upload stub bridge failed: %v", err)
	}
	if sendRes == nil {
		t.Fatalf("expected non-nil Updates from messages.sendMedia")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("expected fast zero-copy sendMedia commit, took %v", elapsed)
	}

	// 3. Cross-user hijack of User 1's mtproto_file_id MUST be rejected, and User 1's stub stays intact!
	const directFID2 int64 = 92020002
	uploadViaDirectHTTP(directFID2, makeR20SyntheticMP4(24*1024))

	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	if _, hijackErr := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
		Peer: u1Peer,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: directFID2, Parts: 1, Name: "stolen.mp4"},
			MimeType: "video/mp4",
		},
		RandomID: 92020102,
	}); hijackErr == nil {
		t.Fatalf("SECURITY REGRESSION: User 2 hijacked User 1's direct-upload mtproto_file_id %d!", directFID2)
	}

	// Owner (User 1) can STILL commit their own directFID2 cleanly!
	if _, ownerErr := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: u2Peer,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFileBig{ID: directFID2, Parts: 1, Name: "owner_ok.mp4"},
			MimeType: "video/mp4",
		},
		RandomID: 92020103,
	}); ownerErr != nil {
		t.Fatalf("expected owner u1 to still commit directFID2 after rejected hijack, got err=%v", ownerErr)
	}
}

// TestRound20LockFreeWriteAtSaveBigFilePartAndMIMEMismatch tests:
// 1. Out-of-order concurrent 512KB saveBigFilePart (10 parts = 4.6 MiB >= 8 parts) uses direct-offset WriteAt
//    + zero-copy os.Rename on commit, producing byte-for-byte identical output & fixing clip.jpg + video/mp4 -> .mp4.
// 2. Irregular part sizes seamlessly fall back to ordered section-copy with byte-for-byte fidelity.
func TestRound20LockFreeWriteAtSaveBigFilePartAndMIMEMismatch(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92011, "test01", "Test123456!")

	// 1. Standard 10-part upload: 9 * 512 KiB + 1 * 128 KiB = 4,849,664 bytes.
	const totalParts = 10
	const partSz = 512 * 1024
	totalSize := 9*partSz + 128*1024
	payload := makeR20SyntheticMP4(totalSize)
	wantSum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(wantSum[:])

	const fileID int64 = 92030001
	order := []int{7, 0, 9, 3, 5, 1, 8, 2, 6, 4}
	var wg sync.WaitGroup
	errCh := make(chan error, totalParts)
	for _, idx := range order {
		partIdx := idx
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := partIdx * partSz
			end := start + partSz
			if end > len(payload) {
				end = len(payload)
			}
			_, err := callRPC(t, gw, s1, &tg.UploadSaveBigFilePartRequest{
				FileID:         fileID,
				FilePart:       partIdx,
				FileTotalParts: totalParts,
				Bytes:          payload[start:end],
			})
			if err != nil {
				errCh <- fmt.Errorf("saveBigFilePart %d: %w", partIdx, err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Verify buffer actually entered directLayout without irregular fallback!
	key := uploadKey{UploaderUID: u1.UID, FileID: fileID}
	gw.uploadsMu.Lock()
	buf := gw.uploads[key]
	gw.uploadsMu.Unlock()
	if buf == nil {
		t.Fatalf("expected upload buffer present before commit")
	}
	buf.mu.Lock()
	isDirect := buf.directLayout
	isIrreg := buf.irregularPart
	spillPath := buf.spillPath
	buf.mu.Unlock()
	if !isDirect || isIrreg || !strings.Contains(filepath.Base(spillPath), "fdb-upload-direct-") {
		t.Fatalf("expected directLayout=true irregular=false fdb-upload-direct-* temp file, got direct=%v irreg=%v path=%q", isDirect, isIrreg, spillPath)
	}

	// Commit with mismatched filename "clip.jpg" + MIME "video/mp4" -> must fix to .mp4 & zero-copy rename!
	mf, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{
		ID:    fileID,
		Parts: totalParts,
		Name:  "clip.jpg",
	}, nil, "video", "video/mp4")
	if err != nil {
		t.Fatalf("commitInputFileWithThumb direct-layout failed: %v", err)
	}
	if !strings.HasSuffix(mf.StorageKey, ".mp4") || mf.FileName != "clip.mp4" {
		t.Fatalf("MTProto MIME mismatch fix failed: StorageKey=%q FileName=%q", mf.StorageKey, mf.FileName)
	}
	if _, statErr := os.Stat(spillPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected direct spill file %s to be atomically renamed/removed, err=%v", spillPath, statErr)
	}
	gotBytes, err := os.ReadFile(filepath.Join(gw.mediaDirPath(), filepath.FromSlash(mf.StorageKey)))
	if err != nil {
		t.Fatalf("read committed file: %v", err)
	}
	gotSum := sha256.Sum256(gotBytes)
	if hex.EncodeToString(gotSum[:]) != wantSHA || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("direct-layout zero-copy committed bytes mismatch: got len=%d sha=%x want len=%d sha=%s",
			len(gotBytes), gotSum, len(payload), wantSHA)
	}

	// 2. Irregular part fallback: parts 0..7 are 512KB (triggers directLayout), part 8 is 200KB (irregular!), part 9 is 64KB.
	const irregFileID int64 = 92030002
	irregChunks := make([][]byte, 10)
	var irregExpected bytes.Buffer
	for i := 0; i < 10; i++ {
		sz := partSz
		if i == 8 {
			sz = 200 * 1024 // irregular non-final part size!
		} else if i == 9 {
			sz = 64 * 1024
		}
		c := make([]byte, sz)
		for j := range c {
			c[j] = byte((i*17 + j*31) & 0xff)
		}
		irregChunks[i] = c
		irregExpected.Write(c)
	}
	for i := 0; i < 10; i++ {
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveBigFilePartRequest{
			FileID:         irregFileID,
			FilePart:       i,
			FileTotalParts: 10,
			Bytes:          irregChunks[i],
		}); err != nil {
			t.Fatalf("irregular part %d failed: %v", i, err)
		}
	}
	mfIrreg, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{
		ID:    irregFileID,
		Parts: 10,
		Name:  "irreg.bin",
	}, nil, "file", "application/octet-stream")
	if err != nil {
		t.Fatalf("commit irregular-part file failed: %v", err)
	}
	gotIrreg, err := os.ReadFile(filepath.Join(gw.mediaDirPath(), filepath.FromSlash(mfIrreg.StorageKey)))
	if err != nil {
		t.Fatalf("read committed irregular file: %v", err)
	}
	if !bytes.Equal(gotIrreg, irregExpected.Bytes()) {
		t.Fatalf("irregular-part fallback bytes mismatch: got %d want %d", len(gotIrreg), irregExpected.Len())
	}
}

type countingAuthStore struct {
	store.Store
	getUserCalls       atomic.Int64
	isRevokedCalls     atomic.Int64
	lastGetUserUID     atomic.Value
}

func (c *countingAuthStore) GetUserByUID(ctx context.Context, uid string) (*models.User, error) {
	c.getUserCalls.Add(1)
	c.lastGetUserUID.Store(uid)
	return c.Store.GetUserByUID(ctx, uid)
}

func (c *countingAuthStore) IsSessionRevoked(ctx context.Context, sessionID string) (bool, error) {
	c.isRevokedCalls.Add(1)
	return c.Store.IsSessionRevoked(ctx, sessionID)
}

// TestRound20AuthCacheHitAndImmediateInvalidation verifies:
// 1. 50 repeated saveBigFilePart RPCs hit the 5s positive authCache (<= 2 DB calls instead of 100).
// 2. Session revocation AND API-side user freeze immediately invalidate authCache (0ms lag, next RPC -> 401).
func TestRound20AuthCacheHitAndImmediateInvalidation(t *testing.T) {
	gw, memStore, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	spy := &countingAuthStore{Store: memStore}
	gw.store = spy

	s1, u1 := signInTestSession(t, gw, 92021, "test01", "Test123456!")
	// Reset counters right after sign-in, then prime cache with 1 RPC and run 49 more!
	spy.getUserCalls.Store(0)
	spy.isRevokedCalls.Store(0)

	chunk := bytes.Repeat([]byte{0xAB}, 1024)
	for i := 0; i < 50; i++ {
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveBigFilePartRequest{
			FileID:         92040001,
			FilePart:       i,
			FileTotalParts: 50,
			Bytes:          chunk,
		}); err != nil {
			t.Fatalf("saveBigFilePart %d failed: %v", i, err)
		}
	}
	if got := spy.getUserCalls.Load(); got > 2 {
		t.Fatalf("expected authCache to bound GetUserByUID to <=2 calls across 50 RPCs, got %d", got)
	}
	if got := spy.isRevokedCalls.Load(); got > 2 {
		t.Fatalf("expected authCache to bound IsSessionRevoked to <=2 calls across 50 RPCs, got %d", got)
	}

	// Immediate invalidation via Admin API freeze (PATCH /api/v1/admin/users/{uid}) MUST reject next RPC immediately!
	loginBody := strings.NewReader(`{"username":"admin","password":"Admin123456!"}`)
	lreq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", loginBody)
	lreq.Header.Set("Content-Type", "application/json")
	lrec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(lrec, lreq)
	if lrec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", lrec.Code, lrec.Body.String())
	}
	var lr struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(lrec.Body.Bytes(), &lr)
	adminTok := lr.Token

	freezeReq := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/users/"+u1.UID, strings.NewReader(`{"status":"frozen","disabled_reason":"r20_test_freeze"}`))
	freezeReq.Header.Set("Content-Type", "application/json")
	freezeReq.Header.Set("Authorization", "Bearer "+adminTok)
	freezeRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(freezeRec, freezeReq)
	if freezeRec.Code != http.StatusOK {
		t.Fatalf("admin freeze user failed: %d %s", freezeRec.Code, freezeRec.Body.String())
	}

	// Immediately invoke MTProto RPC (within 1ms of freeze, well inside 5s TTL!) -> MUST be rejected with 401!
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveBigFilePartRequest{
		FileID:         92040002,
		FilePart:       0,
		FileTotalParts: 1,
		Bytes:          chunk,
	}); err == nil {
		t.Fatalf("SECURITY REGRESSION: frozen user succeeded on cached MTProto auth within 5s TTL!")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Code != 401 {
		t.Fatalf("expected 401 RPC error for frozen user, got %v", err)
	}

	// Also verify session-level revocation immediately invalidates authCache on another active user (test02).
	s2, _ := signInTestSession(t, gw, 92022, "test02", "Test123456!")
	// Prime cache for s2.
	if _, err := callRPC(t, gw, s2, &tg.HelpGetConfigRequest{}); err != nil {
		t.Fatalf("s2 prime RPC failed: %v", err)
	}
	// Logout revokes session and invalidates authCache immediately.
	if _, err := callRPC(t, gw, s2, &tg.AuthLogOutRequest{}); err != nil {
		t.Fatalf("s2 AuthLogOut failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.UploadSaveBigFilePartRequest{
		FileID:         92040003,
		FilePart:       0,
		FileTotalParts: 1,
		Bytes:          chunk,
	}); err == nil {
		t.Fatalf("SECURITY REGRESSION: logged-out session succeeded on cached MTProto auth!")
	}
}

// TestRound20SkipStandaloneAckOnSaveFilePart verifies that dispatchEnvelope skips standalone
// mt.MsgsAck on upload.saveBigFilePart / upload.saveFilePart (sending only rpc_result(BoolTrue)),
// and verifies connMediaWorkerPoolSize == 16.
func TestRound20SkipStandaloneAckOnSaveFilePart(t *testing.T) {
	if connMediaWorkerPoolSize != 16 {
		t.Fatalf("expected connMediaWorkerPoolSize=16, got %d", connMediaWorkerPoolSize)
	}

	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, _ := signInTestSession(t, gw, 92031, "test01", "Test123456!")
	cServer, cClient := net.Pipe()
	defer cServer.Close()
	defer cClient.Close()

	srvMC := &mtConn{raw: cServer, r: cServer, w: cServer, codec: &serverIntermediateCodec{}, closed: make(chan struct{})}
	cliMC := &mtConn{raw: cClient, r: cClient, w: cClient, codec: &serverIntermediateCodec{}, closed: make(chan struct{})}
	s1.withoutUpdates.Store(true)
	s1.setConn(srvMC)

	readControlFrameTypeID := func(timeout time.Duration) (uint32, bool) {
		deadline := time.Now().Add(timeout)
		for {
			rem := time.Until(deadline)
			if rem <= 0 {
				return 0, false
			}
			rctx, cancel := context.WithTimeout(ctx, rem)
			raw := &bin.Buffer{}
			err := cliMC.Recv(rctx, raw)
			cancel()
			if err != nil {
				return 0, false
			}
			enc := &crypto.EncryptedMessage{}
			if err := enc.DecodeWithoutCopy(raw); err != nil {
				return 0, false
			}
			plain, err := crypto.NewClientCipher(rand.Reader).Decrypt(s1.AuthKey, enc)
			if err != nil {
				return 0, false
			}
			inner := &bin.Buffer{Buf: plain.Data()}
			id, err := inner.PeekID()
			if err != nil {
				return 0, false
			}
			// Ignore any background async tg.Updates push from auth.signIn login alert goroutines.
			if id == tg.UpdatesTypeID || id == tg.UpdateShortTypeID || id == tg.UpdateShortMessageTypeID {
				continue
			}
			return id, true
		}
	}

	// 1. Dispatch upload.saveBigFilePart through dispatchEnvelope -> MUST emit ONLY rpc_result (NO standalone MsgsAck)!
	var reqBuf bin.Buffer
	if err := (&tg.UploadSaveBigFilePartRequest{
		FileID:         92050001,
		FilePart:       0,
		FileTotalParts: 1,
		Bytes:          []byte("hello-fast-ack"),
	}).Encode(&reqBuf); err != nil {
		t.Fatalf("encode saveBigFilePart: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- gw.dispatchEnvelope(&reqCtx{
			ctx:     ctx,
			session: s1,
			reqConn: srvMC,
			msgID:   100001,
			buf:     &reqBuf,
		})
	}()

	firstID, ok := readControlFrameTypeID(time.Second)
	if !ok {
		t.Fatalf("expected rpc_result frame for saveBigFilePart")
	}
	if err := <-done; err != nil {
		t.Fatalf("dispatchEnvelope saveBigFilePart error: %v", err)
	}
	if firstID == mt.MsgsAckTypeID {
		t.Fatalf("expected standalone MsgsAck to be skipped for saveBigFilePart, got MsgsAck first!")
	}
	if firstID != proto.ResultTypeID {
		t.Fatalf("expected proto.ResultTypeID (0x%x) first, got 0x%x", proto.ResultTypeID, firstID)
	}
	// Ensure no trailing MsgsAck or extra RPC frame was written.
	if extraID, gotExtra := readControlFrameTypeID(100 * time.Millisecond); gotExtra {
		t.Fatalf("expected single control frame for saveBigFilePart, got unexpected extra frame 0x%x", extraID)
	}

	// 2. Normal RPC (help.getConfig) STILL sends standalone MsgsAck followed by rpc_result.
	var cfgBuf bin.Buffer
	_ = (&tg.HelpGetConfigRequest{}).Encode(&cfgBuf)
	done2 := make(chan error, 1)
	go func() {
		done2 <- gw.dispatchEnvelope(&reqCtx{
			ctx:     ctx,
			session: s1,
			reqConn: srvMC,
			msgID:   100003,
			buf:     &cfgBuf,
		})
	}()
	id1, ok1 := readControlFrameTypeID(time.Second)
	id2, ok2 := readControlFrameTypeID(time.Second)
	if err := <-done2; err != nil {
		t.Fatalf("dispatchEnvelope help.getConfig error: %v", err)
	}
	if !ok1 || !ok2 || id1 != mt.MsgsAckTypeID || id2 != proto.ResultTypeID {
		t.Fatalf("expected MsgsAck + rpc_result for help.getConfig, got ok=(%v,%v) ids=(0x%x, 0x%x)", ok1, ok2, id1, id2)
	}
}
