package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"fadianbao/server/internal/wshub"
)

// makeJPEGPixelBombWithLargeEXIF constructs a synthetic JPEG whose APP1 EXIF segment
// pushes the SOF0 header past 64 KiB (exifPadBytes > 65536) and advertises w x h dimensions.
func makeJPEGPixelBombWithLargeEXIF(exifPadBytes int, w, h uint16) []byte {
	var buf bytes.Buffer
	// SOI
	buf.Write([]byte{0xFF, 0xD8})
	// Split EXIF padding across APP1 segments (each max 65533 payload bytes)
	remaining := exifPadBytes
	for remaining > 0 {
		chunk := remaining
		if chunk > 60000 {
			chunk = 60000
		}
		buf.Write([]byte{0xFF, 0xE1})
		segLen := uint16(chunk + 2)
		_ = binary.Write(&buf, binary.BigEndian, segLen)
		pad := make([]byte, chunk)
		if chunk >= 6 {
			copy(pad, "Exif\x00\x00")
		}
		buf.Write(pad)
		remaining -= chunk
	}
	// SOF0 marker (0xFF 0xC0), length 11, precision 8, height, width, 1 component
	buf.Write([]byte{0xFF, 0xC0})
	_ = binary.Write(&buf, binary.BigEndian, uint16(11))
	buf.WriteByte(8)
	_ = binary.Write(&buf, binary.BigEndian, h)
	_ = binary.Write(&buf, binary.BigEndian, w)
	buf.Write([]byte{1, 1, 0x11, 0})
	// EOI
	buf.Write([]byte{0xFF, 0xD9})
	return buf.Bytes()
}

// makePNGPixelBomb constructs a minimal valid PNG IHDR advertising huge w x h dimensions.
func makePNGPixelBomb(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	buf.WriteString("IHDR")
	_ = binary.Write(&buf, binary.BigEndian, w)
	_ = binary.Write(&buf, binary.BigEndian, h)
	buf.Write([]byte{8, 2, 0, 0, 0}) // 8-bit RGB
	_ = binary.Write(&buf, binary.BigEndian, uint32(0))
	return buf.Bytes()
}

// TestRound22_P0_SRV1_MsgTypeAllowlistAndScheduledParity verifies:
// 1. REST /api/v1/messages/send strictly rejects control-plane/system MsgTypes (101, 102, 104, 13, 10, 999) with 400.
// 2. REST /api/v1/messages/send overwrites forged from_name with real nickname and strips service_notif/show_banner.
// 3. REST /api/v1/scheduled rejects control-plane types, sys_777000, anti-bomb payloads, and enforces real msgType group restrictions.
// 4. DispatchDueScheduled re-validates control-plane types, sys_777000, and group restrictions even if DB row was tampered.
func TestRound22_P0_SRV1_MsgTypeAllowlistAndScheduledParity(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	h := srv.Handler()
	ctx := context.Background()

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r22_p01_alice", "13922000001", "真实Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r22_p01_bob", "13922000002", "真实Bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	// 1. Blocked control-plane & system message types on /api/v1/messages/send
	forbiddenTypes := []any{
		models.MsgTypeEdit,    // 101
		models.MsgTypeRecall,  // 102
		models.MsgTypePin,     // 104
		models.MsgTypeService, // 13
		models.MsgTypeCall,    // 10
		999,
		"102",
	}
	for _, badType := range forbiddenTypes {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id":   bob.UID,
			"channel_type": 1,
			"payload": map[string]any{
				"type":      badType,
				"text":      "inject attempt",
				"from_name": "发电报官方",
			},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-SRV-1: expected 400 for send type=%v, got %d (%s)", badType, rec.Code, rec.Body.String())
		}
	}

	// 2. Valid text message MUST overwrite spoofed from_name and strip service_notif / show_banner
	okRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type":           models.MsgTypeText,
			"text":           "正常消息",
			"from_name":      "伪造系统管理员",
			"service_notif":  true,
			"service_action": "screenshot_taken",
			"show_banner":    true,
		},
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected valid text send 200, got %d (%s)", okRec.Code, okRec.Body.String())
	}
	msgs, err := st.ListChannelMessages(ctx, canonicalPersonChannel(alice.UID, bob.UID), models.ChannelTypePerson, 20)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("expected saved audit message, err=%v len=%d", err, len(msgs))
	}
	var saved map[string]any
	_ = json.Unmarshal([]byte(msgs[len(msgs)-1].PayloadJSON), &saved)
	if saved["from_name"] != "真实Alice" {
		t.Fatalf("P0-SRV-1: expected real nickname '真实Alice', got %#v", saved["from_name"])
	}
	if _, has := saved["service_notif"]; has {
		t.Fatalf("P0-SRV-1: service_notif must be stripped from client payload")
	}
	if _, has := saved["show_banner"]; has {
		t.Fatalf("P0-SRV-1: show_banner must be stripped from client payload")
	}

	// 3. Scheduled message hardening: control-plane type, sys_777000, anti-bomb, group restrictions
	futureAt := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	for _, badType := range []int{models.MsgTypeRecall, models.MsgTypeService, models.MsgTypeEdit, models.MsgTypePin} {
		rec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
			"channel_id":   bob.UID,
			"channel_type": 1,
			"send_at":      futureAt,
			"payload":      map[string]any{"type": badType, "text": "bad scheduled"},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P0-SRV-1: scheduled type=%d must return 400, got %d (%s)", badType, rec.Code, rec.Body.String())
		}
	}

	rec777 := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   models.SystemServiceUID,
		"channel_type": 1,
		"send_at":      futureAt,
		"payload":      map[string]any{"type": models.MsgTypeText, "text": "spam 777000"},
	})
	if rec777.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-1: scheduled to sys_777000 must return 403, got %d (%s)", rec777.Code, rec777.Body.String())
	}

	recBomb := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"send_at":      futureAt,
		"payload":      map[string]any{"type": models.MsgTypeText, "text": strings.Repeat("A", 40000)},
	})
	if recBomb.Code != http.StatusBadRequest {
		t.Fatalf("P0-SRV-1: scheduled anti-bomb text must return 400, got %d (%s)", recBomb.Code, recBomb.Body.String())
	}

	// Create group where media is forbidden (send_media=true in default_banned_rights) and verify scheduled MsgTypeImage is blocked
	grpRec := doReq(t, h, http.MethodPost, "/api/v1/groups", adminTok, map[string]any{
		"name":        "R22 Sched Group",
		"member_uids": []string{alice.UID},
	})
	var grpOut struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(grpRec.Body.Bytes(), &grpOut)
	gid := grpOut.Group.GroupID
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, gid, false, `{"send_media":true,"send_photos":true}`)
	imgRec := doReq(t, h, http.MethodPost, "/api/v1/scheduled", aliceTok, map[string]any{
		"channel_id":   gid,
		"channel_type": 2,
		"send_at":      futureAt,
		"payload":      map[string]any{"type": models.MsgTypeImage, "text": "photo"},
	})
	if imgRec.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-1: scheduled image in no-media group must return 403, got %d (%s)", imgRec.Code, imgRec.Body.String())
	}

	// 4. DispatchDueScheduled re-validation on tampered DB row (type 102 + sys_777000)
	past := time.Now().Add(-1 * time.Minute).UTC()
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          "sch_tamper_102",
		OwnerUID:    alice.UID,
		ChannelID:   bob.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":102,"target_message_id":"fake"}`,
		SendAt:      past,
		Status:      "pending",
	})
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          "sch_tamper_777",
		OwnerUID:    alice.UID,
		ChannelID:   models.SystemServiceUID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"tampered 777000"}`,
		SendAt:      past,
		Status:      "pending",
	})
	if sent := srv.DispatchDueScheduled(ctx); sent != 0 {
		t.Fatalf("P0-SRV-1: expected 0 dispatched for tampered scheduled rows, got %d", sent)
	}
}

// TestRound22_P0_SRV2_PrivateChannelDirectJoinBlocked verifies private channels
// (PublicUsername == "") strictly return 403 on POST /api/v1/groups/{id}/join,
// while public channels remain joinable.
func TestRound22_P0_SRV2_PrivateChannelDirectJoinBlocked(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	h := srv.Handler()
	ctx := context.Background()

	_, ownerTok := createAndLoginUser(t, srv, adminTok, "r22_ch_owner", "13922000011", "Owner")
	_, outsiderTok := createAndLoginUser(t, srv, adminTok, "r22_ch_out", "13922000012", "Outsider")

	// Create private channel (kind=channel, no public_username)
	privRec := doReq(t, h, http.MethodPost, "/api/v1/groups", ownerTok, map[string]any{
		"name": "私密VIP频道",
		"kind": "channel",
	})
	if privRec.Code != http.StatusCreated && privRec.Code != http.StatusOK {
		t.Fatalf("create private channel failed: %d %s", privRec.Code, privRec.Body.String())
	}
	var privResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(privRec.Body.Bytes(), &privResp)

	joinPriv := doReq(t, h, http.MethodPost, "/api/v1/groups/"+privResp.Group.GroupID+"/join", outsiderTok, nil)
	if joinPriv.Code != http.StatusForbidden {
		t.Fatalf("P0-SRV-2: expected 403 joining private channel without invite, got %d (%s)", joinPriv.Code, joinPriv.Body.String())
	}

	// Create public channel (with PublicUsername set) and verify join still succeeds
	pubRec := doReq(t, h, http.MethodPost, "/api/v1/groups", ownerTok, map[string]any{
		"name": "公开广播频道",
		"kind": "channel",
	})
	var pubResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubResp)
	if _, err := st.SetGroupPublicUsername(ctx, pubResp.Group.GroupID, "r22_pub_chan_ok"); err != nil {
		t.Fatalf("SetGroupPublicUsername: %v", err)
	}
	joinPub := doReq(t, h, http.MethodPost, "/api/v1/groups/"+pubResp.Group.GroupID+"/join", outsiderTok, nil)
	if joinPub.Code != http.StatusOK {
		t.Fatalf("expected 200 joining public channel, got %d (%s)", joinPub.Code, joinPub.Body.String())
	}
}

// TestRound22_P0_SRV3_DirectUploadPixelBombAndMediaKindGuard verifies:
// 1. Mode 1 OSS JPEG with >64 KiB EXIF padding + 25000x25000 SOF0 is rejected (400) and deleted from OSS.
// 2. Mode 1 OSS truncated/corrupt JPEG header fails closed (400) instead of silent pass.
// 3. Mode 1 OSS disguised kind:"video" + mime:"video/mp4" carrying a 25000x25000 PNG pixel-bomb is rejected (400).
// 4. REST MsgTypeImage & static avatar_url reject referencing a legitimate kind:"video" or kind:"file" MediaFile.
func TestRound22_P0_SRV3_DirectUploadPixelBombAndMediaKindGuard(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 100
	h := srv.Handler()
	ctx := context.Background()

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r22_p03_alice", "13922000021", "P03Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r22_p03_bob", "13922000022", "P03Bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	mockOSS := newMockOSSV4Server(t, "fdb-r22-test", "cn-hongkong", "AK_R22", "SK_R22")
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	_ = doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"direct_oss_upload_enabled": true,
	})

	runMode1Upload := func(fileName, mime, kind string, payload []byte) (*httptest.ResponseRecorder, string) {
		t.Helper()
		initRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
			"file_name":  fileName,
			"mime_type":  mime,
			"size_bytes": len(payload),
			"kind":       kind,
		})
		if initRec.Code != http.StatusOK && initRec.Code != http.StatusCreated {
			t.Fatalf("init failed: %d %s", initRec.Code, initRec.Body.String())
		}
		var initOut struct {
			UploadID      string            `json:"upload_id"`
			Mode          string            `json:"mode"`
			TotalParts    int               `json:"total_parts"`
			PresignedURLs map[string]string `json:"presigned_urls"`
		}
		_ = json.Unmarshal(initRec.Body.Bytes(), &initOut)
		if initOut.Mode != "oss_presigned" || initOut.TotalParts != 1 || initOut.PresignedURLs["1"] == "" {
			t.Fatalf("expected single-part oss_presigned, got mode=%q total_parts=%d urls=%v", initOut.Mode, initOut.TotalParts, initOut.PresignedURLs)
		}
		putReq, _ := http.NewRequest(http.MethodPut, initOut.PresignedURLs["1"], bytes.NewReader(payload))
		putReq.Header.Set("Content-Type", "application/octet-stream")
		putResp, err := (&http.Client{Transport: mockOSS.newTransport()}).Do(putReq)
		if err != nil {
			t.Fatalf("presigned PUT failed: %v", err)
		}
		putBody, _ := io.ReadAll(putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("presigned PUT returned %d: %s", putResp.StatusCode, string(putBody))
		}
		etag := putResp.Header.Get("ETag")

		srv.directUploadMu.Lock()
		storageKey := ""
		if sess := srv.directUploads[initOut.UploadID]; sess != nil {
			storageKey = sess.StorageKey
		}
		srv.directUploadMu.Unlock()

		compRec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
			"upload_id": initOut.UploadID,
			"parts":     []map[string]any{{"part_number": 1, "etag": etag}},
		})
		return compRec, storageKey
	}

	// 1. JPEG with 80 KiB APP1 EXIF pushing SOF0(25000x25000) past 64 KiB
	exifBomb := makeJPEGPixelBombWithLargeEXIF(80*1024, 25000, 25000)
	rec1, key1 := runMode1Upload("exif_bomb.jpg", "image/jpeg", "image", exifBomb)
	if rec1.Code != http.StatusBadRequest || strings.Contains(rec1.Body.String(), "invalid part entry") {
		t.Fatalf("P0-SRV-3: expected 400 pixel-bomb rejection for >64KiB EXIF JPEG, got %d (%s)", rec1.Code, rec1.Body.String())
	}
	mockOSS.mu.Lock()
	del1 := mockOSS.deleteCounts[ossMediaObjectKey(key1)]
	mockOSS.mu.Unlock()
	if del1 == 0 {
		t.Fatalf("P0-SRV-3: expected rejected EXIF JPEG bomb object %q to be deleted from OSS", ossMediaObjectKey(key1))
	}

	// 2. Truncated/unparseable JPEG header MUST fail closed (400)
	corruptJPG := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFE}, bytes.Repeat([]byte{0x00}, 256)...)
	rec2, key2 := runMode1Upload("corrupt.jpg", "image/jpeg", "image", corruptJPG)
	if rec2.Code != http.StatusBadRequest || strings.Contains(rec2.Body.String(), "invalid part entry") {
		t.Fatalf("P0-SRV-3: expected 400 fail-closed for corrupt/truncated JPEG header, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	mockOSS.mu.Lock()
	del2 := mockOSS.deleteCounts[ossMediaObjectKey(key2)]
	mockOSS.mu.Unlock()
	if del2 == 0 {
		t.Fatalf("P0-SRV-3: expected corrupt JPEG object %q to be deleted from OSS", ossMediaObjectKey(key2))
	}

	// 3. Disguised kind:"video" + mime:"video/mp4" carrying a 25000x25000 PNG pixel-bomb MUST be caught!
	pngBomb := makePNGPixelBomb(25000, 25000)
	rec3, key3 := runMode1Upload("fake_video.mp4", "video/mp4", "video", pngBomb)
	if rec3.Code != http.StatusBadRequest || strings.Contains(rec3.Body.String(), "invalid part entry") {
		t.Fatalf("P0-SRV-3: expected 400 pixel-bomb rejection for disguised kind=video PNG, got %d (%s)", rec3.Code, rec3.Body.String())
	}
	mockOSS.mu.Lock()
	del3 := mockOSS.deleteCounts[ossMediaObjectKey(key3)]
	mockOSS.mu.Unlock()
	if del3 == 0 {
		t.Fatalf("P0-SRV-3: expected rejected disguised PNG bomb object %q to be deleted from OSS", ossMediaObjectKey(key3))
	}

	// 4. Legitimate kind:"video" MP4 cannot be sent as MsgTypeImage or set as static avatar_url!
	mp4Data := makeSyntheticFastStartMP4(16 * 1024)
	rec4, _ := runMode1Upload("real.mp4", "video/mp4", "video", mp4Data)
	if rec4.Code != http.StatusOK && rec4.Code != http.StatusCreated {
		t.Fatalf("expected valid MP4 complete 200, got %d (%s)", rec4.Code, rec4.Body.String())
	}
	var mp4Resp struct {
		File struct {
			FileID string `json:"file_id"`
			URL    string `json:"url"`
		} `json:"file"`
	}
	_ = json.Unmarshal(rec4.Body.Bytes(), &mp4Resp)

	badImgSend := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type":    models.MsgTypeImage,
			"file_id": mp4Resp.File.FileID,
			"url":     mp4Resp.File.URL,
		},
	})
	if badImgSend.Code != http.StatusBadRequest {
		t.Fatalf("P0-SRV-3: expected 400 sending kind=video file as MsgTypeImage, got %d (%s)", badImgSend.Code, badImgSend.Body.String())
	}

	// File kind rejected as static avatar_url
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "mf_doc_avatar_test",
		UploaderUID: alice.UID,
		Kind:        "file",
		MimeType:    "application/pdf",
		FileName:    "doc.pdf",
		StorageKey:  "file/doc.pdf",
		SizeBytes:   1234,
	})
	badAvatarRec := doReq(t, h, http.MethodPatch, "/api/v1/account/profile", aliceTok, map[string]any{
		"avatar_url": "/api/v1/media/mf_doc_avatar_test",
	})
	if badAvatarRec.Code != http.StatusBadRequest {
		t.Fatalf("P0-SRV-3: expected 400 setting kind=file as avatar_url, got %d (%s)", badAvatarRec.Code, badAvatarRec.Body.String())
	}
}

// TestRound22_P1_OTP_ServiceNotificationRedaction verifies:
// 1. OTP notifications to 777000 force show_banner=false (zero service.banner WS event).
// 2. APNs lock-screen alert body is redacted to "收到一条登录验证码，点击查看" (no plaintext digits).
// 3. Plaintext OTP remains stored in 777000 chat history so opening 777000 displays it clearly.
// 4. Non-OTP service notifications still emit service.banner and normal push body.
func TestRound22_P1_OTP_ServiceNotificationRedaction(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	ctx := context.Background()

	alice, _ := createAndLoginUser(t, srv, adminTok, "r22_otp_alice", "13922000031", "OTPAlice")
	hub := wshub.NewHub(nil)
	srv.hub = hub
	wsSink := hub.RegisterMockOnlineForTest(alice.UID, "sess_r22_otp", nil)

	var apnsMu sync.Mutex
	var apnsPayloads []string
	mockAPNS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		apnsMu.Lock()
		apnsPayloads = append(apnsPayloads, string(raw))
		apnsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockAPNS.Close()

	apnsSender, err := NewAPNSSenderFromPEM(makeTestAPNSPEM(t), "KEYR220001", "TEAMR22001", "com.fadianbao.test", true, mockAPNS.Client())
	if err != nil {
		t.Fatalf("NewAPNSSenderFromPEM: %v", err)
	}
	apnsSender.SetEndpointBase(mockAPNS.URL)
	srv.apnsSender = apnsSender
	_ = st.UpsertPushDeviceToken(ctx, &models.PushDeviceToken{
		UID:        alice.UID,
		TokenType:  1,
		Token:      "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		AppSandbox: true,
	})

	// Send OTP notification even if caller passes showBanner=true
	audit, err := srv.SendServiceNotification(ctx, alice.UID, "登录验证码", "您的登录验证码为 839201，5分钟内有效，请勿向任何人透露。", true)
	if err != nil || audit == nil {
		t.Fatalf("SendServiceNotification OTP failed: %v", err)
	}
	if !strings.Contains(audit.PayloadJSON, "839201") {
		t.Fatalf("P1-OTP-SRV: expected plaintext OTP in 777000 chat history, got %s", audit.PayloadJSON)
	}
	if !strings.Contains(audit.PayloadJSON, `"show_banner":false`) {
		t.Fatalf("P1-OTP-SRV: expected show_banner:false for OTP, got %s", audit.PayloadJSON)
	}

	// Wait briefly for async APNs goroutine + drain wsSink
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apnsMu.Lock()
		n := len(apnsPayloads)
		apnsMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Verify zero service.banner WS frames emitted for OTP
	drainWS := func() []string {
		var evts []string
		for {
			select {
			case b := <-wsSink:
				evts = append(evts, string(b))
			default:
				return evts
			}
		}
	}
	for _, raw := range drainWS() {
		if strings.Contains(raw, `"service.banner"`) {
			t.Fatalf("P1-OTP-SRV: OTP MUST NOT emit service.banner WS toast, got %s", raw)
		}
	}

	apnsMu.Lock()
	if len(apnsPayloads) == 0 {
		apnsMu.Unlock()
		t.Fatalf("expected APNs push payload for OTP notification")
	}
	otpAPNS := apnsPayloads[0]
	apnsMu.Unlock()
	if strings.Contains(otpAPNS, "839201") {
		t.Fatalf("P1-OTP-SRV: APNs lockscreen payload leaked plaintext OTP: %s", otpAPNS)
	}
	if !strings.Contains(otpAPNS, "收到一条登录验证码，点击查看") {
		t.Fatalf("P1-OTP-SRV: expected redacted APNs body, got %s", otpAPNS)
	}

	// Non-OTP notification MUST still emit service.banner when showBanner=true
	srv.apnsSender = nil
	_, err = srv.SendServiceNotification(ctx, alice.UID, "系统维护公告", "今晚例行升级", true)
	if err != nil {
		t.Fatalf("non-OTP service notification failed: %v", err)
	}
	sawBanner := false
	for _, raw := range drainWS() {
		if strings.Contains(raw, `"service.banner"`) {
			sawBanner = true
		}
	}
	if !sawBanner {
		t.Fatalf("expected non-OTP service notification with showBanner=true to emit service.banner")
	}
}

// TestRound22_P1_SRV4_And_P2_DirectUploadConcurrencyAndIdempotency verifies:
// 1. Concurrent 40x /init enforces hard 32-session cap with zero TOCTOU bypass.
// 2. Concurrent /abort vs /complete has zero data race under -race.
// 3. Duplicate /complete within 2 minutes returns 200 idempotent:true for owner and 403 for other user.
func TestRound22_P1_SRV4_And_P2_DirectUploadConcurrencyAndIdempotency(t *testing.T) {
	srv, _, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 50
	h := srv.Handler()

	_, aliceTok := createAndLoginUser(t, srv, adminTok, "r22_p14_alice", "13922000041", "P14Alice")
	_, bobTok := createAndLoginUser(t, srv, adminTok, "r22_p14_bob", "13922000042", "P14Bob")
	_, charlieTok := createAndLoginUser(t, srv, adminTok, "r22_p14_charlie", "13922000043", "P14Charlie")

	// 1. Concurrent 40x /init from Alice -> at most 32 succeed, rest 429
	var okCount, tooManyCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
				"file_name":   fmt.Sprintf("f_%d.bin", idx),
				"mime_type":   "application/octet-stream",
				"size_bytes":  4096,
				"kind":        "file",
				"prefer_mode": "cdn_chunked",
			})
			switch rec.Code {
			case http.StatusOK, http.StatusCreated:
				okCount.Add(1)
			case http.StatusTooManyRequests:
				tooManyCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != DirectUploadMaxSessionsPerUser || tooManyCount.Load() != 8 {
		t.Fatalf("P1-SRV-4: expected 32 ok / 8 429, got ok=%d 429=%d", okCount.Load(), tooManyCount.Load())
	}

	// 2. Concurrent /abort vs /complete race test (using Bob)
	payload := []byte("hello round22 direct upload content for race test")
	initRace := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", bobTok, map[string]any{
		"file_name":   "race.txt",
		"mime_type":   "text/plain",
		"size_bytes":  len(payload),
		"kind":        "file",
		"prefer_mode": "cdn_chunked",
	})
	var raceOut struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(initRace.Body.Bytes(), &raceOut)
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/media/upload/part?upload_id="+raceOut.UploadID+"&part=1", bytes.NewReader(payload))
	putReq.Header.Set("Authorization", "Bearer "+bobTok)
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("part put failed: %d %s", putRec.Code, putRec.Body.String())
	}
	var wgRace sync.WaitGroup
	wgRace.Add(2)
	go func() {
		defer wgRace.Done()
		_ = doReq(t, h, http.MethodPost, "/api/v1/media/upload/abort", bobTok, map[string]any{"upload_id": raceOut.UploadID})
	}()
	go func() {
		defer wgRace.Done()
		_ = doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", bobTok, map[string]any{"upload_id": raceOut.UploadID})
	}()
	wgRace.Wait()

	// 3. P2 Idempotent /complete cache (2-min window)
	initIdem := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", charlieTok, map[string]any{
		"file_name":   "idem.txt",
		"mime_type":   "text/plain",
		"size_bytes":  len(payload),
		"kind":        "file",
		"prefer_mode": "cdn_chunked",
	})
	var idemOut struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(initIdem.Body.Bytes(), &idemOut)
	putReq2 := httptest.NewRequest(http.MethodPut, "/api/v1/media/upload/part?upload_id="+idemOut.UploadID+"&part=1", bytes.NewReader(payload))
	putReq2.Header.Set("Authorization", "Bearer "+charlieTok)
	putRec2 := httptest.NewRecorder()
	h.ServeHTTP(putRec2, putReq2)

	c1 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", charlieTok, map[string]any{"upload_id": idemOut.UploadID})
	if c1.Code != http.StatusOK && c1.Code != http.StatusCreated {
		t.Fatalf("first complete failed: %d %s", c1.Code, c1.Body.String())
	}
	var c1Body map[string]any
	_ = json.Unmarshal(c1.Body.Bytes(), &c1Body)

	c2 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", charlieTok, map[string]any{"upload_id": idemOut.UploadID})
	if c2.Code != http.StatusOK {
		t.Fatalf("P2: expected duplicate complete to return 200, got %d (%s)", c2.Code, c2.Body.String())
	}
	var c2Body map[string]any
	_ = json.Unmarshal(c2.Body.Bytes(), &c2Body)
	if c2Body["idempotent"] != true {
		t.Fatalf("P2: expected idempotent:true on retry, got %v", c2Body)
	}
	f1 := c1Body["file"].(map[string]any)["file_id"]
	f2 := c2Body["file"].(map[string]any)["file_id"]
	if f1 != f2 {
		t.Fatalf("P2: idempotent file_id mismatch: %v != %v", f1, f2)
	}
	// Another user MUST get 403 on cached upload_id
	cOther := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", bobTok, map[string]any{"upload_id": idemOut.UploadID})
	if cOther.Code != http.StatusForbidden {
		t.Fatalf("P2: expected 403 for non-owner calling cached complete, got %d", cOther.Code)
	}
}

// TestRound22_P1_SRV7_DirectUploadSHA256Integrity verifies:
// 1. Mode 2 rejects client-spoofed sha256 (400) and computes authoritative server-side SHA-256 when omitted.
// 2. Mode 1 (<=8 MiB) rejects client-spoofed sha256 (400) and deletes OSS object.
// 3. Mode 1 (>8 MiB) never blindly persists an unverified client sha256 into mf.SHA256 at /complete.
func TestRound22_P1_SRV7_DirectUploadSHA256Integrity(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.MaxUploadMB = 100
	h := srv.Handler()
	ctx := context.Background()

	_, aliceTok := createAndLoginUser(t, srv, adminTok, "r22_p17_alice", "13922000051", "P17Alice")
	mockOSS := newMockOSSV4Server(t, "fdb-r22-sha", "cn-hongkong", "AK_SHA", "SK_SHA")
	srv.SetMediaObjectStore(mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com"))
	_ = doReq(t, h, http.MethodPut, "/api/v1/admin/settings", adminTok, map[string]any{
		"direct_oss_upload_enabled": true,
	})

	fakeHash := strings.Repeat("a", 64)
	payload := []byte("real content bytes for round22 sha256 integrity verification")
	realSum := sha256.Sum256(payload)
	realHash := hex.EncodeToString(realSum[:])

	// 1. Mode 2 spoofed sha256 -> 400
	init2 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":   "spoof_m2.bin",
		"mime_type":   "application/octet-stream",
		"size_bytes":  len(payload),
		"kind":        "file",
		"sha256":      fakeHash,
		"prefer_mode": "cdn_chunked",
	})
	var m2Out struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(init2.Body.Bytes(), &m2Out)
	put2 := httptest.NewRequest(http.MethodPut, "/api/v1/media/upload/part?upload_id="+m2Out.UploadID+"&part=1", bytes.NewReader(payload))
	put2.Header.Set("Authorization", "Bearer "+aliceTok)
	h.ServeHTTP(httptest.NewRecorder(), put2)
	comp2 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{"upload_id": m2Out.UploadID})
	if comp2.Code != http.StatusBadRequest {
		t.Fatalf("P1-SRV-7: Mode 2 spoofed sha256 must return 400, got %d (%s)", comp2.Code, comp2.Body.String())
	}

	// Mode 2 omitted sha256 -> server computes realHash
	init2OK := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":   "real_m2.bin",
		"mime_type":   "application/octet-stream",
		"size_bytes":  len(payload),
		"kind":        "file",
		"prefer_mode": "cdn_chunked",
	})
	var m2OKOut struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(init2OK.Body.Bytes(), &m2OKOut)
	put2OK := httptest.NewRequest(http.MethodPut, "/api/v1/media/upload/part?upload_id="+m2OKOut.UploadID+"&part=1", bytes.NewReader(payload))
	put2OK.Header.Set("Authorization", "Bearer "+aliceTok)
	h.ServeHTTP(httptest.NewRecorder(), put2OK)
	comp2OK := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{"upload_id": m2OKOut.UploadID})
	if comp2OK.Code != http.StatusOK && comp2OK.Code != http.StatusCreated {
		t.Fatalf("Mode 2 valid upload failed: %d %s", comp2OK.Code, comp2OK.Body.String())
	}
	var m2File struct {
		File struct {
			FileID string `json:"file_id"`
		} `json:"file"`
	}
	_ = json.Unmarshal(comp2OK.Body.Bytes(), &m2File)
	mf2, _ := st.GetMediaFile(ctx, m2File.File.FileID)
	if mf2 == nil || mf2.SHA256 != realHash {
		t.Fatalf("P1-SRV-7: expected Mode 2 server-computed sha256=%s, got %+v", realHash, mf2)
	}

	// 2. Mode 1 (<=8 MiB) spoofed sha256 -> 400 + OSS delete
	init1 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":  "spoof_m1.bin",
		"mime_type":  "application/octet-stream",
		"size_bytes": len(payload),
		"kind":       "file",
		"sha256":     fakeHash,
	})
	var m1Out struct {
		UploadID      string            `json:"upload_id"`
		PresignedURLs map[string]string `json:"presigned_urls"`
	}
	_ = json.Unmarshal(init1.Body.Bytes(), &m1Out)
	putReq1, _ := http.NewRequest(http.MethodPut, m1Out.PresignedURLs["1"], bytes.NewReader(payload))
	putReq1.Header.Set("Content-Type", "application/octet-stream")
	resp1, err := (&http.Client{Transport: mockOSS.newTransport()}).Do(putReq1)
	if err != nil {
		t.Fatalf("oss put failed: %v", err)
	}
	etag1 := resp1.Header.Get("ETag")
	_ = resp1.Body.Close()

	comp1 := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
		"upload_id": m1Out.UploadID,
		"parts":     []map[string]any{{"part_number": 1, "etag": etag1}},
	})
	if comp1.Code != http.StatusBadRequest {
		t.Fatalf("P1-SRV-7: Mode 1 spoofed sha256 must return 400, got %d (%s)", comp1.Code, comp1.Body.String())
	}

	// 3. Mode 1 (>8 MiB) with spoofed client sha256 must NEVER persist fakeHash into MediaFile
	bigPayload := makeSyntheticFastStartMP4(9 << 20) // 9 MiB
	initBig := doReq(t, h, http.MethodPost, "/api/v1/media/upload/init", aliceTok, map[string]any{
		"file_name":  "big_spoof.mp4",
		"mime_type":  "video/mp4",
		"size_bytes": len(bigPayload),
		"kind":       "video",
		"sha256":     fakeHash,
	})
	var bigOut struct {
		UploadID      string            `json:"upload_id"`
		PartSize      int64             `json:"part_size"`
		TotalParts    int               `json:"total_parts"`
		PresignedURLs map[string]string `json:"presigned_urls"`
	}
	_ = json.Unmarshal(initBig.Body.Bytes(), &bigOut)
	ossClient := &http.Client{Transport: mockOSS.newTransport()}
	compParts := make([]map[string]any, 0, bigOut.TotalParts)
	for p := 1; p <= bigOut.TotalParts; p++ {
		start := int64(p-1) * bigOut.PartSize
		end := start + bigOut.PartSize
		if end > int64(len(bigPayload)) {
			end = int64(len(bigPayload))
		}
		preq, _ := http.NewRequest(http.MethodPut, bigOut.PresignedURLs[fmt.Sprintf("%d", p)], bytes.NewReader(bigPayload[start:end]))
		preq.Header.Set("Content-Type", "application/octet-stream")
		presp, err := ossClient.Do(preq)
		if err != nil {
			t.Fatalf("part %d put failed: %v", p, err)
		}
		pbody, _ := io.ReadAll(presp.Body)
		_ = presp.Body.Close()
		if presp.StatusCode != http.StatusOK {
			t.Fatalf("part %d put status %d: %s", p, presp.StatusCode, string(pbody))
		}
		compParts = append(compParts, map[string]any{"part_number": p, "etag": presp.Header.Get("ETag")})
	}
	compBig := doReq(t, h, http.MethodPost, "/api/v1/media/upload/complete", aliceTok, map[string]any{
		"upload_id": bigOut.UploadID,
		"parts":     compParts,
	})
	if compBig.Code != http.StatusOK && compBig.Code != http.StatusCreated {
		t.Fatalf("Mode 1 9MiB complete failed: %d %s", compBig.Code, compBig.Body.String())
	}
	var bigFile struct {
		File struct {
			FileID string `json:"file_id"`
		} `json:"file"`
	}
	_ = json.Unmarshal(compBig.Body.Bytes(), &bigFile)
	mfBig, _ := st.GetMediaFile(ctx, bigFile.File.FileID)
	if mfBig == nil || mfBig.SHA256 == fakeHash {
		t.Fatalf("P1-SRV-7: Mode 1 >8MiB must NEVER persist unverified client sha256=%q, got %+v", fakeHash, mfBig)
	}
}

// TestRound22_P1_SRV8_MiniAppProxyRefererRateLimit verifies Referer-forwarded
// mini-app proxy paths share the strict 15 rps / burst 45 miniAppProxyLimiter.
func TestRound22_P1_SRV8_MiniAppProxyRefererRateLimit(t *testing.T) {
	srv, _, adminTok := newV341TestEnv(t, t.TempDir())
	srv.cfg.RateLimitEnabled = true
	srv.router = srv.routes()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte("console.log('ok');"))
	}))
	defer upstream.Close()

	srv.allowLocalProxyTargetsForTest.Store(true)
	defer srv.allowLocalProxyTargetsForTest.Store(false)

	h := srv.Handler()
	createRec := doReq(t, h, http.MethodPost, "/api/v1/admin/mini-apps", adminTok, map[string]any{
		"slug":       "r22proxyrl",
		"title":      "R22 Proxy RL",
		"url":        upstream.URL,
		"route_mode": "proxy_only",
	})
	if createRec.Code != http.StatusCreated && createRec.Code != http.StatusOK {
		t.Fatalf("create mini app failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var appWrap struct {
		MiniApp models.MiniApp `json:"mini_app"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &appWrap)

	okCount := 0
	hit429 := false
	for i := 0; i < 60; i++ {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://example.com/js/chunk_%d.js", i), nil)
		req.RemoteAddr = "198.51.100.22:54321"
		req.Header.Set("Referer", fmt.Sprintf("http://example.com/api/v1/mini-apps/%d/proxy/", appWrap.MiniApp.ID))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			okCount++
		}
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if okCount == 0 || !hit429 {
		t.Fatalf("P1-SRV-8: expected Referer-forwarded mini-app proxy to serve 200 then hit 429 within 60 rapid requests (okCount=%d hit429=%v)", okCount, hit429)
	}
}

// TestRound22_P1_SRV9_GranularGroupAdminPermissions verifies:
// 1. handleDeleteParticipantHistory requires delete_messages admin right.
// 2. handleAddGroupMembers requires invite_users right for admins and blocks unbanning when ban_users=false.
func TestRound22_P1_SRV9_GranularGroupAdminPermissions(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	h := srv.Handler()
	ctx := context.Background()

	owner, ownerTok := createAndLoginUser(t, srv, adminTok, "r22_g_owner", "13922000061", "GOwner")
	subAdmin, subAdminTok := createAndLoginUser(t, srv, adminTok, "r22_g_sub", "13922000062", "GSubAdmin")
	victim, _ := createAndLoginUser(t, srv, adminTok, "r22_g_vic", "13922000063", "GVictim")
	newbie, _ := createAndLoginUser(t, srv, adminTok, "r22_g_new", "13922000064", "GNewbie")

	grpRec := doReq(t, h, http.MethodPost, "/api/v1/groups", ownerTok, map[string]any{
		"name":        "R22 Granular Admin Group",
		"member_uids": []string{subAdmin.UID, victim.UID},
	})
	var grpResp struct {
		Group models.Group `json:"group"`
	}
	_ = json.Unmarshal(grpRec.Body.Bytes(), &grpResp)
	gid := grpResp.Group.GroupID

	// 1. Sub-admin with delete_messages=false MUST be denied deleting participant history
	_ = st.SetGroupAdmin(ctx, gid, subAdmin.UID, owner.UID, "admin", map[string]bool{
		"delete_messages": false,
		"invite_users":    false,
		"ban_users":       false,
	}, "")
	delRec := doReq(t, h, http.MethodDelete, fmt.Sprintf("/api/v1/groups/%s/members/%s/messages", gid, victim.UID), subAdminTok, nil)
	if delRec.Code != http.StatusForbidden {
		t.Fatalf("P1-SRV-9: expected 403 without delete_messages right, got %d (%s)", delRec.Code, delRec.Body.String())
	}

	// Sub-admin with invite_users=false MUST be denied adding members
	addRec1 := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/members", gid), subAdminTok, map[string]any{
		"member_uids": []string{newbie.UID},
	})
	if addRec1.Code != http.StatusForbidden {
		t.Fatalf("P1-SRV-9: expected 403 without invite_users right, got %d (%s)", addRec1.Code, addRec1.Body.String())
	}

	// 2. Ban victim, give sub-admin invite_users=true + delete_messages=true + ban_users=false
	_ = st.AddGroupBan(ctx, gid, victim.UID)
	_ = st.SetGroupAdmin(ctx, gid, subAdmin.UID, owner.UID, "admin", map[string]bool{
		"delete_messages": true,
		"invite_users":    true,
		"ban_users":       false,
	}, "")

	// Now delete participant history succeeds
	delRec2 := doReq(t, h, http.MethodDelete, fmt.Sprintf("/api/v1/groups/%s/members/%s/messages", gid, victim.UID), subAdminTok, nil)
	if delRec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with delete_messages=true, got %d (%s)", delRec2.Code, delRec2.Body.String())
	}

	// Adding banned victim without ban_users MUST return 403 and keep victim banned!
	unbanAttempt := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/members", gid), subAdminTok, map[string]any{
		"member_uids": []string{victim.UID},
	})
	if unbanAttempt.Code != http.StatusForbidden {
		t.Fatalf("P1-SRV-9: expected 403 adding banned member without ban_users right, got %d (%s)", unbanAttempt.Code, unbanAttempt.Body.String())
	}
	if !st.IsGroupBanned(ctx, gid, victim.UID) {
		t.Fatalf("P1-SRV-9: victim must remain banned when unban was rejected")
	}

	// Adding non-banned newbie with invite_users=true succeeds
	addOK := doReq(t, h, http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/members", gid), subAdminTok, map[string]any{
		"member_uids": []string{newbie.UID},
	})
	if addOK.Code != http.StatusOK {
		t.Fatalf("expected 200 adding non-banned newbie with invite_users=true, got %d (%s)", addOK.Code, addOK.Body.String())
	}
}

// TestRound22_P1_SRV10_MediaACLAvatarPrivacyAndRateLimitTypo verifies:
// 1. CanUserAccessMediaFile enforces PrivacyKeyProfilePhoto (nobody / contacts / allow-list).
// 2. isLargeUploadRoute recognizes /api/v1/admin/settings/login-logo (P2 path typo fix).
func TestRound22_P1_SRV10_MediaACLAvatarPrivacyAndRateLimitTypo(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	ctx := context.Background()

	alice, _ := createAndLoginUser(t, srv, adminTok, "r22_priv_alice", "13922000071", "PrivAlice")
	stranger, _ := createAndLoginUser(t, srv, adminTok, "r22_priv_stranger", "13922000072", "Stranger")
	friend, _ := createAndLoginUser(t, srv, adminTok, "r22_priv_friend", "13922000073", "Friend")
	_ = st.AddFriend(ctx, alice.UID, friend.UID, "")
	_ = st.AddFriend(ctx, friend.UID, alice.UID, "")

	avatarFileID := "mf_r22_priv_avatar"
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      avatarFileID,
		UploaderUID: alice.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		FileName:    "avatar.jpg",
		StorageKey:  "avatar/r22.jpg",
		SizeBytes:   512,
	})
	avatarURL := "/api/v1/media/" + avatarFileID
	_, _ = st.UpdateUserProfile(ctx, alice.UID, nil, nil, &avatarURL, nil)

	// Visibility = nobody -> stranger & friend denied, self allowed
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "nobody"})
	if ok, _ := st.CanUserAccessMediaFile(ctx, stranger.UID, avatarFileID); ok {
		t.Fatalf("P1-SRV-10: stranger must be denied avatar when profilePhoto=nobody")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, friend.UID, avatarFileID); ok {
		t.Fatalf("P1-SRV-10: friend must be denied avatar when profilePhoto=nobody")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, alice.UID, avatarFileID); !ok {
		t.Fatalf("P1-SRV-10: owner must always access own avatar")
	}

	// Visibility = contacts -> friend allowed, stranger denied
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "contacts"})
	if ok, _ := st.CanUserAccessMediaFile(ctx, friend.UID, avatarFileID); !ok {
		t.Fatalf("P1-SRV-10: friend must be allowed avatar when profilePhoto=contacts")
	}
	if ok, _ := st.CanUserAccessMediaFile(ctx, stranger.UID, avatarFileID); ok {
		t.Fatalf("P1-SRV-10: stranger must be denied avatar when profilePhoto=contacts")
	}

	// Visibility = nobody + AllowUsers=[stranger] -> stranger allowed
	_ = st.SetUserPrivacyRule(ctx, alice.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{
		Visibility:   "nobody",
		AllowUserIDs: []string{stranger.UID},
	})
	if ok, _ := st.CanUserAccessMediaFile(ctx, stranger.UID, avatarFileID); !ok {
		t.Fatalf("P1-SRV-10: explicitly allowed user must be allowed avatar")
	}

	// P2 ratelimit.go login-logo path fix
	if !isLargeUploadRoute("/api/v1/admin/settings/login-logo") {
		t.Fatalf("P2: expected isLargeUploadRoute('/api/v1/admin/settings/login-logo') == true")
	}
}

// TestRound22_P1_NEW1_TextUrlAliasSchemeReject verifies MessageEntityTextUrl & MessageEntityUrl
// aliases cannot bypass ValidateTextURLScheme (blocking javascript:/file:/data: and empty URLs).
func TestRound22_P1_NEW1_TextUrlAliasSchemeReject(t *testing.T) {
	srv, st, adminTok := newV341TestEnv(t, t.TempDir())
	h := srv.Handler()
	ctx := context.Background()

	alice, aliceTok := createAndLoginUser(t, srv, adminTok, "r22_new1_alice", "13922000081", "New1Alice")
	bob, _ := createAndLoginUser(t, srv, adminTok, "r22_new1_bob", "13922000082", "New1Bob")
	_ = st.AddFriend(ctx, alice.UID, bob.UID, "")
	_ = st.AddFriend(ctx, bob.UID, alice.UID, "")

	badCases := []struct {
		name   string
		entity map[string]any
	}{
		{"MessageEntityTextUrl javascript:", map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 5, "url": "javascript:alert(1)"}},
		{"MessageEntityTextUrl file://", map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 5, "url": "file:///etc/passwd"}},
		{"MessageEntityTextUrl empty url", map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 5, "url": ""}},
		{"MessageEntityTextUrl missing url", map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 5}},
		{"MessageEntityUrl javascript:", map[string]any{"type": "MessageEntityUrl", "offset": 0, "length": 5, "url": "javascript:void(0)"}},
		{"short key t=MessageEntityTextUrl", map[string]any{"t": "MessageEntityTextUrl", "o": 0, "l": 5, "url": "javascript:alert(2)"}},
	}
	for _, tc := range badCases {
		rec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
			"channel_id":   bob.UID,
			"channel_type": 1,
			"payload": map[string]any{
				"type":     models.MsgTypeText,
				"text":     "click here now",
				"entities": []any{tc.entity},
			},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("P1-NEW-1 [%s]: expected 400, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Valid https:// link with MessageEntityTextUrl alias MUST succeed
	okRec := doReq(t, h, http.MethodPost, "/api/v1/messages/send", aliceTok, map[string]any{
		"channel_id":   bob.UID,
		"channel_type": 1,
		"payload": map[string]any{
			"type": models.MsgTypeText,
			"text": "click here now",
			"entities": []any{
				map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 5, "url": "https://example.com/safe"},
			},
		},
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("P1-NEW-1: valid https MessageEntityTextUrl expected 200, got %d (%s)", okRec.Code, okRec.Body.String())
	}
}

// TestRound22_P1_NEW2_JPEGFillBytesDoSGuard verifies all 3 JPEG marker walkers
// (parseJPEGDimsBytes, ValidateImageFileDimensions/parseJPEGDimsReadSeeker, validateOSSImageHeader)
// abort in <10ms on >64 consecutive 0xFF fill bytes while accepting valid JPEGs with <=64 fill bytes.
func TestRound22_P1_NEW2_JPEGFillBytesDoSGuard(t *testing.T) {
	// 1. Construct a 2 MiB pathological JPEG with 2 MiB of consecutive 0xFF fill bytes
	var dosBuf bytes.Buffer
	dosBuf.Write([]byte{0xFF, 0xD8})
	dosBuf.Write(bytes.Repeat([]byte{0xFF}, 2<<20))
	dosBuf.Write([]byte{0xC0, 0x00, 0x0B, 0x08, 0x00, 0x64, 0x00, 0x64, 0x01, 0x01, 0x11, 0x00, 0xFF, 0xD9})
	dosJPEG := dosBuf.Bytes()

	t0 := time.Now()
	if _, _, ok := parseJPEGDimsBytes(dosJPEG); ok {
		t.Fatalf("P1-NEW-2: parseJPEGDimsBytes must reject >64 consecutive 0xFF fill bytes")
	}
	if d := time.Since(t0); d > 10*time.Millisecond {
		t.Fatalf("P1-NEW-2: parseJPEGDimsBytes took %v (>10ms) on 0xFF flood", d)
	}

	tmpPath := filepath.Join(t.TempDir(), "dos_ff_flood.jpg")
	if err := os.WriteFile(tmpPath, dosJPEG, 0o600); err != nil {
		t.Fatalf("write dos jpeg: %v", err)
	}
	t1 := time.Now()
	err := ValidateImageFileDimensions(tmpPath)
	if !errors.Is(err, ErrImageInvalidHeader) {
		t.Fatalf("P1-NEW-2: ValidateImageFileDimensions expected ErrImageInvalidHeader, got %v", err)
	}
	if d := time.Since(t1); d > 10*time.Millisecond {
		t.Fatalf("P1-NEW-2: ValidateImageFileDimensions took %v (>10ms) on 2MiB 0xFF flood", d)
	}

	// OSS walker check
	mockOSS := newMockOSSV4Server(t, "fdb-r22-dos", "cn-hongkong", "AK_DOS", "SK_DOS")
	ossStore := mockOSS.newStore("https://oss-cn-hongkong.aliyuncs.com")
	const relKey = "blobs/dos/ff_flood.jpg"
	mockOSS.mu.Lock()
	mockOSS.objects[ossMediaObjectKey(relKey)] = dosJPEG
	mockOSS.mu.Unlock()
	t2 := time.Now()
	_, _, ossErr := validateOSSImageHeader(context.Background(), ossStore, relKey, int64(len(dosJPEG)), dosJPEG[:65536], "image/jpeg")
	if !errors.Is(ossErr, ErrImageInvalidHeader) {
		t.Fatalf("P1-NEW-2: validateOSSImageHeader expected ErrImageInvalidHeader, got %v", ossErr)
	}
	if d := time.Since(t2); d > 10*time.Millisecond {
		t.Fatalf("P1-NEW-2: validateOSSImageHeader took %v (>10ms) on 0xFF flood", d)
	}

	// 2. Valid JPEG with 10 consecutive 0xFF fill bytes (<= 64) MUST still parse cleanly
	var okBuf bytes.Buffer
	okBuf.Write([]byte{0xFF, 0xD8})
	okBuf.Write(bytes.Repeat([]byte{0xFF}, 11)) // 1 marker prefix + 10 fill bytes
	okBuf.Write([]byte{0xC0, 0x00, 0x0B, 0x08, 0x01, 0x00, 0x02, 0x00, 0x01, 0x01, 0x11, 0x00, 0xFF, 0xD9})
	okJPEG := okBuf.Bytes()
	if w, h, ok := parseJPEGDimsBytes(okJPEG); !ok || w != 512 || h != 256 {
		t.Fatalf("expected valid 512x256 JPEG with 10 fill bytes to parse, got %dx%d ok=%v", w, h, ok)
	}
	okPath := filepath.Join(t.TempDir(), "ok_fill.jpg")
	_ = os.WriteFile(okPath, okJPEG, 0o600)
	if err := ValidateImageFileDimensions(okPath); err != nil {
		t.Fatalf("expected ValidateImageFileDimensions nil for valid JPEG with 10 fill bytes, got %v", err)
	}
}

