package mtproto

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
)

type failOnceSaveMediaStore struct {
	store.Store
	failNext atomic.Bool
}

func (f *failOnceSaveMediaStore) SaveMediaFile(ctx context.Context, mf *models.MediaFile) error {
	if f.failNext.Swap(false) {
		return errors.New("simulated transient db error")
	}
	return f.Store.SaveMediaFile(ctx, mf)
}

// TestRound22_MTProto_P0_SRV3_DirectUploadKindCompat verifies MTProto refuses to consume
// a kind:"video" or kind:"file" direct-upload stub when sent as image/photo/static avatar.
func TestRound22_MTProto_P0_SRV3_DirectUploadKindCompat(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 92201, "test01", "Test123456!")
	gw.RegisterDirectUploadMedia(u1.UID, 777001, &models.MediaFile{
		FileID:      "mf_r22_vid_stub",
		UploaderUID: u1.UID,
		Kind:        "video",
		MimeType:    "video/mp4",
		FileName:    "clip.mp4",
		StorageKey:  "video/clip.mp4",
		SizeBytes:   4096,
	})
	gw.RegisterDirectUploadMedia(u1.UID, 777002, &models.MediaFile{
		FileID:      "mf_r22_file_stub",
		UploaderUID: u1.UID,
		Kind:        "file",
		MimeType:    "application/pdf",
		FileName:    "doc.pdf",
		StorageKey:  "file/doc.pdf",
		SizeBytes:   4096,
	})

	// Attempting to commit video stub as image MUST fail (P0-SRV-3)
	if _, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{ID: 777001, Parts: 1, Name: "fake.jpg"}, nil, "image", "image/jpeg"); err == nil {
		t.Fatalf("P0-SRV-3: expected error consuming kind=video direct stub as image")
	}
	// Attempting to commit file stub as static avatar MUST fail (P0-SRV-3)
	if _, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{ID: 777002, Parts: 1, Name: "fake.jpg"}, nil, "avatar", "image/jpeg"); err == nil {
		t.Fatalf("P0-SRV-3: expected error consuming kind=file direct stub as static avatar")
	}
	// Same video stub committed as video MUST succeed (and stub was NOT prematurely deleted on prior error!)
	mf, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{ID: 777001, Parts: 1, Name: "clip.mp4"}, nil, "video", "video/mp4")
	if err != nil || mf == nil || mf.FileID != "mf_r22_vid_stub" {
		t.Fatalf("expected valid commit as video after prior rejection, got mf=%+v err=%v", mf, err)
	}
}

// TestRound22_MTProto_P1_OTP_SuppressModalPopup verifies onHubEvent("service.banner")
// suppresses UpdateServiceNotification modal popup for OTP notifications, while keeping
// non-OTP service banners working.
func TestRound22_MTProto_P1_OTP_SuppressModalPopup(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	_, u1 := signInTestSession(t, gw, 92211, "test01", "Test123456!")
	_, ak, mc, closePipe := attachLivePushPipe(t, gw, u1.UID, 92212)
	defer closePipe()

	otpBanner, _ := json.Marshal(map[string]any{
		"type":    "FDB_SERVICE_OTP",
		"title":   "登录验证码",
		"message": "您的登录验证码为 654321，请勿向他人泄露。",
		"popup":   true,
	})
	gw.onHubEvent([]string{u1.UID}, wshub.Event{
		Type:      "service.banner",
		Payload:   otpBanner,
		Timestamp: time.Now().UnixMilli(),
	})
	if upd, ok := readPushedUpdatesOpt(gw, ak, mc, 180*time.Millisecond); ok {
		t.Fatalf("P1-OTP-SRV: OTP service.banner MUST NOT push UpdateServiceNotification modal, got %+v", upd)
	}

	normalBanner, _ := json.Marshal(map[string]any{
		"type":    "FDB_SERVICE_INFO",
		"title":   "系统维护公告",
		"message": "今晚 03:00 维护",
		"popup":   true,
	})
	gw.onHubEvent([]string{u1.UID}, wshub.Event{
		Type:      "service.banner",
		Payload:   normalBanner,
		Timestamp: time.Now().UnixMilli(),
	})
	upd, ok := readPushedUpdatesOpt(gw, ak, mc, 600*time.Millisecond)
	if !ok {
		t.Fatalf("expected non-OTP service.banner to push UpdateServiceNotification")
	}
	us, isShort := upd.(*tg.UpdateShort)
	if !isShort {
		t.Fatalf("expected UpdateShort, got %T", upd)
	}
	if _, isSvc := us.Update.(*tg.UpdateServiceNotification); !isSvc {
		t.Fatalf("expected UpdateServiceNotification, got %T", us.Update)
	}
}

// TestRound22_MTProto_P1_ENT_SYNC_ShortAndLongKeys verifies decodeMessageEntities
// decodes BOTH MTProto short JSON keys (t/o/l/uid/doc_id/lang) AND Web A long JSON keys
// (type/offset/length/user_id/document_id/language) including Spoiler, Bold, Code, Pre, TextURL, MentionName, CustomEmoji, Blockquote.
func TestRound22_MTProto_P1_ENT_SYNC_ShortAndLongKeys(t *testing.T) {
	raw := []any{
		// Short-key entities (MTProto format)
		map[string]any{"t": "spoiler", "o": 0, "l": 6},
		map[string]any{"t": "bold", "o": 7, "l": 4},
		map[string]any{"t": "pre", "o": 12, "l": 5, "lang": "go"},
		map[string]any{"t": "mention_name", "o": 18, "l": 3, "uid": float64(42001)},
		map[string]any{"t": "custom_emoji", "o": 22, "l": 2, "doc_id": float64(99001)},
		// Long-key entities (Web A format)
		map[string]any{"type": "MessageEntitySpoiler", "offset": 25, "length": 6},
		map[string]any{"type": "code", "offset": 32, "length": 4},
		map[string]any{"type": "pre", "offset": 37, "length": 5, "language": "ts"},
		map[string]any{"type": "text_url", "offset": 43, "length": 4, "url": "https://example.com"},
		map[string]any{"type": "mention_name", "offset": 48, "length": 3, "user_id": "42002"},
		map[string]any{"type": "custom_emoji", "offset": 52, "length": 2, "document_id": "99002"},
		map[string]any{"type": "blockquote", "offset": 55, "length": 5, "collapsed": true},
	}

	ents := decodeMessageEntities(raw)
	if len(ents) != 12 {
		t.Fatalf("P1-ENT-SYNC: expected 12 decoded entities, got %d (%#v)", len(ents), ents)
	}
	if sp1, ok := ents[0].(*tg.MessageEntitySpoiler); !ok || sp1.Offset != 0 || sp1.Length != 6 {
		t.Fatalf("unexpected short spoiler: %#v", ents[0])
	}
	if pre1, ok := ents[2].(*tg.MessageEntityPre); !ok || pre1.Language != "go" {
		t.Fatalf("unexpected short pre: %#v", ents[2])
	}
	if mn1, ok := ents[3].(*tg.MessageEntityMentionName); !ok || mn1.UserID != 42001 {
		t.Fatalf("unexpected short mention_name: %#v", ents[3])
	}
	if ce1, ok := ents[4].(*tg.MessageEntityCustomEmoji); !ok || ce1.DocumentID != 99001 {
		t.Fatalf("unexpected short custom_emoji: %#v", ents[4])
	}
	if sp2, ok := ents[5].(*tg.MessageEntitySpoiler); !ok || sp2.Offset != 25 || sp2.Length != 6 {
		t.Fatalf("P1-ENT-SYNC: expected Web A long-key MessageEntitySpoiler, got %#v", ents[5])
	}
	if code2, ok := ents[6].(*tg.MessageEntityCode); !ok || code2.Offset != 32 || code2.Length != 4 {
		t.Fatalf("P1-ENT-SYNC: expected long-key code entity, got %#v", ents[6])
	}
	if pre2, ok := ents[7].(*tg.MessageEntityPre); !ok || pre2.Language != "ts" {
		t.Fatalf("P1-ENT-SYNC: expected long-key pre(language=ts), got %#v", ents[7])
	}
	if tu2, ok := ents[8].(*tg.MessageEntityTextURL); !ok || tu2.URL != "https://example.com" {
		t.Fatalf("P1-ENT-SYNC: expected long-key text_url, got %#v", ents[8])
	}
	if mn2, ok := ents[9].(*tg.MessageEntityMentionName); !ok || mn2.UserID != 42002 {
		t.Fatalf("P1-ENT-SYNC: expected long-key mention_name(user_id=42002), got %#v", ents[9])
	}
	if ce2, ok := ents[10].(*tg.MessageEntityCustomEmoji); !ok || ce2.DocumentID != 99002 {
		t.Fatalf("P1-ENT-SYNC: expected long-key custom_emoji(document_id=99002), got %#v", ents[10])
	}
	if bq, ok := ents[11].(*tg.MessageEntityBlockquote); !ok || !bq.Collapsed {
		t.Fatalf("P1-ENT-SYNC: expected long-key collapsed blockquote, got %#v", ents[11])
	}
}

// TestRound22_MTProto_P1_NEW1_TextUrlSchemeGuard verifies decodeMessageEntities
// refuses to construct MessageEntityTextURL for javascript:/file:/data: or empty URLs.
func TestRound22_MTProto_P1_NEW1_TextUrlSchemeGuard(t *testing.T) {
	raw := []any{
		map[string]any{"type": "MessageEntityTextUrl", "offset": 0, "length": 4, "url": "javascript:alert(1)"},
		map[string]any{"type": "text_url", "offset": 5, "length": 4, "url": "file:///etc/passwd"},
		map[string]any{"t": "MessageEntityTextUrl", "o": 10, "l": 4, "url": "data:text/html,<script>alert(1)</script>"},
		map[string]any{"type": "MessageEntityTextUrl", "offset": 15, "length": 4, "url": ""},
		map[string]any{"type": "MessageEntityTextUrl", "offset": 20, "length": 4, "url": "https://safe.example.com"},
		map[string]any{"type": "text_url", "offset": 25, "length": 4, "url": "mailto:support@example.com"},
	}
	ents := decodeMessageEntities(raw)
	if len(ents) != 2 {
		t.Fatalf("P1-NEW-1: expected only 2 safe TextURL entities, got %d (%#v)", len(ents), ents)
	}
	if u0, ok := ents[0].(*tg.MessageEntityTextURL); !ok || u0.URL != "https://safe.example.com" {
		t.Fatalf("unexpected entity[0]: %#v", ents[0])
	}
	if u1, ok := ents[1].(*tg.MessageEntityTextURL); !ok || u1.URL != "mailto:support@example.com" {
		t.Fatalf("unexpected entity[1]: %#v", ents[1])
	}
}

// TestRound22_MTProto_P1_SRV1_OSSStaticHostedURL verifies both resolveMiniAppLaunchURL
// and help.getAppConfig emit /api/v1/mini-apps/{id}/hosted/v{ver}/index.html for oss_static apps.
func TestRound22_MTProto_P1_SRV1_OSSStaticHostedURL(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.PublicAPIURL = "https://im.example.com"
	gw.cfg.MiniAppSandboxBaseURL = "https://apps.example.com"

	app := &models.MiniApp{
		Slug:              "r22static",
		Title:             "R22 OSS Static",
		URL:               "https://origin.example.com",
		HostingMode:       "oss_static",
		CurrentPkgVersion: 7,
		Enabled:           true,
	}
	if err := st.CreateMiniApp(ctx, app); err != nil {
		t.Fatalf("CreateMiniApp: %v", err)
	}

	got := gw.resolveMiniAppLaunchURL(app)
	wantSuffix := "/api/v1/mini-apps/" + strings.TrimSpace(strings.Split(got, "/api/v1/mini-apps/")[1])
	if !strings.HasSuffix(got, "/hosted/v7/index.html") {
		t.Fatalf("P1-SRV-1: resolveMiniAppLaunchURL expected /hosted/v7/index.html, got %q (suffix=%q)", got, wantSuffix)
	}

	// Verify help.getAppConfig fdb_miniapp_routes entry also emits /hosted/v7/index.html for both url and hosted_url
	s1, _ := signInTestSession(t, gw, 92221, "test01", "Test123456!")
	cfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig: %v", err)
	}
	foundStatic := false
	for _, entry := range cfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		if entry.Key != "fdb_miniapp_routes" {
			continue
		}
		if routesObj, ok := entry.Value.(*tg.JSONObject); ok {
			for _, routeEntry := range routesObj.Value {
				obj, ok := routeEntry.Value.(*tg.JSONObject)
				if !ok {
					continue
				}
				var idVal int64
				var launchURL, hostedURL string
				for _, f := range obj.Value {
					switch f.Key {
					case "id":
						if nv, ok := f.Value.(*tg.JSONNumber); ok {
							idVal = int64(nv.Value)
						}
					case "url":
						if sv, ok := f.Value.(*tg.JSONString); ok {
							launchURL = sv.Value
						}
					case "hosted_url":
						if sv, ok := f.Value.(*tg.JSONString); ok {
							hostedURL = sv.Value
						}
					}
				}
				if idVal == app.ID {
					foundStatic = true
					if !strings.HasSuffix(launchURL, "/hosted/v7/index.html") {
						t.Fatalf("P1-SRV-1: help.getAppConfig url expected /hosted/v7/index.html, got %q", launchURL)
					}
					if !strings.HasSuffix(hostedURL, "/hosted/v7/index.html") {
						t.Fatalf("P1-SRV-1: help.getAppConfig hosted_url expected /hosted/v7/index.html, got %q", hostedURL)
					}
				}
			}
		}
	}
	if !foundStatic {
		t.Fatalf("P1-SRV-1: app id=%d not found in help.getAppConfig fdb_miniapp_routes", app.ID)
	}
}

// TestRound22_MTProto_P1_SRV5_DirectStubRetryAndSpillRollback verifies:
// 1. Direct-upload stub survives a failed messages.sendMedia (e.g. blocked peer) and succeeds on retry,
//    then is consumed after send succeeds.
// 2. canDirectRename rolls back spill file on transient SaveMediaFile failure so retry succeeds cleanly.
func TestRound22_MTProto_P1_SRV5_DirectStubRetryAndSpillRollback(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failStore := &failOnceSaveMediaStore{Store: gw.store}
	gw.store = failStore
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92231, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 92232, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	const directFID int64 = 9223001
	gw.RegisterDirectUploadMedia(u1.UID, directFID, &models.MediaFile{
		FileID:      "mf_r22_retry_vid",
		UploaderUID: u1.UID,
		Kind:        "video",
		MimeType:    "video/mp4",
		FileName:    "retry.mp4",
		StorageKey:  "video/retry.mp4",
		SizeBytes:   8192,
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "mf_r22_retry_vid",
		UploaderUID: u1.UID,
		Kind:        "video",
		MimeType:    "video/mp4",
		FileName:    "retry.mp4",
		StorageKey:  "video/retry.mp4",
		SizeBytes:   8192,
	})

	// Block u1 from u2 so first messages.sendMedia fails
	_ = st.BlockUser(ctx, u2.UID, u1.UID)
	peerU2 := &tg.InputPeerUser{UserID: gw.idMap.UserID(ctx, st, u2.UID)}
	sendReq := func(rnd int64) error {
		_, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer: peerU2,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFileBig{ID: directFID, Parts: 1, Name: "retry.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 5, W: 640, H: 480},
				},
			},
			RandomID: rnd,
		})
		return err
	}
	if err := sendReq(9223101); err == nil {
		t.Fatalf("expected sendMedia to fail while blocked")
	}
	// Stub MUST still exist in ossBackedUploads for retry!
	if peeked := gw.peekDirectUploadMedia(u1.UID, directFID); peeked == nil {
		t.Fatalf("P1-SRV-5: direct upload stub was prematurely deleted after failed send")
	}

	// Unblock u1 and retry -> MUST succeed, then stub is consumed
	_ = st.UnblockUser(ctx, u2.UID, u1.UID)
	if err := sendReq(9223102); err != nil {
		t.Fatalf("P1-SRV-5: retry sendMedia after unblock failed: %v", err)
	}
	if peeked := gw.peekDirectUploadMedia(u1.UID, directFID); peeked != nil {
		t.Fatalf("P1-SRV-5: direct upload stub should be consumed after successful send")
	}

	// 2. canDirectRename rollback when SaveMediaFile transiently fails
	const spillFID int64 = 9223002
	partSize := 512 * 1024
	totalParts := 9 // 4.5 MiB -> triggers disk spill + canDirectRename
	chunk := make([]byte, partSize)
	for i := range chunk {
		chunk[i] = byte((i*13 + 7) & 0xff)
	}
	for p := 0; p < totalParts; p++ {
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveBigFilePartRequest{
			FileID:         spillFID,
			FilePart:       p,
			FileTotalParts: totalParts,
			Bytes:          chunk,
		}); err != nil {
			t.Fatalf("saveBigFilePart %d failed: %v", p, err)
		}
	}

	failStore.failNext.Store(true)
	if _, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{
		ID:    spillFID,
		Parts: totalParts,
		Name:  "big_rollback.bin",
	}, nil, "file", "application/octet-stream"); err == nil {
		t.Fatalf("expected first commitInputFileWithThumb to fail on simulated DB error")
	}
	// Retry MUST succeed because spill file was rolled back intact!
	mf2, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFileBig{
		ID:    spillFID,
		Parts: totalParts,
		Name:  "big_rollback.bin",
	}, nil, "file", "application/octet-stream")
	if err != nil || mf2 == nil {
		t.Fatalf("P1-SRV-5: retry commitInputFileWithThumb after spill rollback failed: %v", err)
	}
}

// TestRound22_MTProto_P1_SRV6_NoCrossUserDedupLeak verifies two different accounts uploading
// identical bytes via MTProto receive separate MediaFile records (no cross-user filename leak).
func TestRound22_MTProto_P1_SRV6_NoCrossUserDedupLeak(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92241, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92242, "test02", "Test123456!")

	sharedBytes := []byte("confidential identical document payload for round22 dedup isolation")
	_, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   9224001,
		FilePart: 0,
		Bytes:    sharedBytes,
	})
	if err != nil {
		t.Fatalf("u1 saveFilePart: %v", err)
	}
	mf1, _, _, err := gw.commitInputFileWithThumb(ctx, u1.UID, &tg.InputFile{
		ID:    9224001,
		Parts: 1,
		Name:  "alice_secret_salary_2026.txt",
	}, nil, "file", "text/plain")
	if err != nil {
		t.Fatalf("u1 commit: %v", err)
	}

	_, err = callRPC(t, gw, s2, &tg.UploadSaveFilePartRequest{
		FileID:   9224002,
		FilePart: 0,
		Bytes:    sharedBytes,
	})
	if err != nil {
		t.Fatalf("u2 saveFilePart: %v", err)
	}
	mf2, _, _, err := gw.commitInputFileWithThumb(ctx, u2.UID, &tg.InputFile{
		ID:    9224002,
		Parts: 1,
		Name:  "bob_public_note.txt",
	}, nil, "file", "text/plain")
	if err != nil {
		t.Fatalf("u2 commit: %v", err)
	}

	if mf1.FileID == mf2.FileID {
		t.Fatalf("P1-SRV-6: cross-user SHA-256 dedup reused u1 FileID %q for u2!", mf1.FileID)
	}
	if mf2.FileName != "bob_public_note.txt" || mf2.UploaderUID != u2.UID {
		t.Fatalf("P1-SRV-6: expected u2 own metadata, got name=%q owner=%q", mf2.FileName, mf2.UploaderUID)
	}
}
