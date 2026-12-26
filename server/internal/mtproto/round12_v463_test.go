package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestRound12P0FramingQuickAckPaddedIntermediateAndOOMReject(t *testing.T) {
	ctx := context.Background()

	// 1. Built-in Inspector Probe 10 loopback verifies Abridged QuickAck + PaddedIntermediate 0..15B + >8MB reject.
	if ok, detail := ProbeMTProtoFramingLoopback(ctx); !ok {
		t.Fatalf("ProbeMTProtoFramingLoopback failed: %s", detail)
	}

	// 2. Abridged: QuickAck bit (0x80) on short packet (0x86 => 6 words = 24 bytes) & extended 3-byte packet (0xff).
	t.Run("abridged_quickack_short_and_extended", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		wantShort := bytes.Repeat([]byte{0x42}, 24)
		wantLong := bytes.Repeat([]byte{0x55}, 520) // 130 words > 126 => 3-byte LE header
		go func() {
			// Short frame with QuickAck bit 0x80 set: 0x80 | (24/4) = 0x86
			_, _ = c1.Write(append([]byte{0x80 | 6}, wantShort...))
			// Extended frame with QuickAck bit 0x80 set: 0x80 | 0x7f = 0xff + 3-byte LE word count (130)
			words := len(wantLong) / 4
			hdr := []byte{0xff, byte(words), byte(words >> 8), byte(words >> 16)}
			_, _ = c1.Write(append(hdr, wantLong...))
		}()

		codec := &serverAbridgedCodec{}
		var buf bin.Buffer
		if err := codec.Read(c2, &buf); err != nil {
			t.Fatalf("abridged short QuickAck Read failed: %v", err)
		}
		if !bytes.Equal(buf.Raw(), wantShort) {
			t.Fatalf("abridged short mismatch: got %d bytes, want %d", buf.Len(), len(wantShort))
		}
		buf.Reset()
		if err := codec.Read(c2, &buf); err != nil {
			t.Fatalf("abridged extended QuickAck Read failed: %v", err)
		}
		if !bytes.Equal(buf.Raw(), wantLong) {
			t.Fatalf("abridged extended mismatch: got %d bytes, want %d", buf.Len(), len(wantLong))
		}
	})

	// 3. Abridged: 64MB forged 3-byte length MUST be rejected BEFORE allocating (>8MB maxMTProtoPacketSize).
	t.Run("abridged_reject_64mb_oom", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() {
			// 0x7f + 0xffffff words = 67,108,860 bytes (~64MB)
			_, _ = c1.Write([]byte{0x7f, 0xff, 0xff, 0xff})
		}()
		codec := &serverAbridgedCodec{}
		var buf bin.Buffer
		if err := codec.Read(c2, &buf); err == nil {
			t.Fatalf("expected error rejecting 64MB abridged frame, got nil")
		}
	})

	// 4. Intermediate: QuickAck bit (0x80000000) masked cleanly, and >8MB rejected.
	t.Run("intermediate_quickack_and_limit", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		payload := bytes.Repeat([]byte{0x33}, 32)
		go func() {
			var hdr [4]byte
			binary.LittleEndian.PutUint32(hdr[:], uint32(len(payload))|0x80000000)
			_, _ = c1.Write(append(hdr[:], payload...))
			// Next frame: 16MB > 8MB limit
			binary.LittleEndian.PutUint32(hdr[:], 16<<20)
			_, _ = c1.Write(hdr[:])
		}()
		codec := &serverIntermediateCodec{}
		var buf bin.Buffer
		if err := codec.Read(c2, &buf); err != nil {
			t.Fatalf("intermediate QuickAck Read failed: %v", err)
		}
		if !bytes.Equal(buf.Raw(), payload) {
			t.Fatalf("intermediate payload mismatch")
		}
		buf.Reset()
		if err := codec.Read(c2, &buf); err == nil {
			t.Fatalf("expected error rejecting 16MB intermediate frame, got nil")
		}
	})

	// 5. PaddedIntermediate: strips 0..15B official random padding on BOTH encrypted (authKeyID!=0) and unencrypted (authKeyID==0) frames.
	t.Run("padded_intermediate_0_to_15_bytes", func(t *testing.T) {
		for padLen := 0; padLen <= 15; padLen++ {
			c1, c2 := net.Pipe()
			// Encrypted MTProto 2.0 packet: 8B authKeyID (!=0) + 16B msgKey + 32B encrypted blocks = 56 bytes
			encPayload := make([]byte, 8+16+32)
			binary.LittleEndian.PutUint64(encPayload[:8], 0x1122334455667788)
			for i := 8; i < len(encPayload); i++ {
				encPayload[i] = byte(i)
			}
			// Unencrypted MTProto packet: 8B zero authKeyID + 8B msgID + 4B msgDataLen(16) + 16B body = 36 bytes
			plainPayload := make([]byte, 20+16)
			binary.LittleEndian.PutUint32(plainPayload[16:20], 16)
			for i := 20; i < len(plainPayload); i++ {
				plainPayload[i] = byte(0xa0 + i)
			}
			pad := bytes.Repeat([]byte{0xee}, padLen)
			go func() {
				var hdr [4]byte
				binary.LittleEndian.PutUint32(hdr[:], uint32(len(encPayload)+padLen)|0x80000000)
				_, _ = c1.Write(append(append(hdr[:], encPayload...), pad...))

				binary.LittleEndian.PutUint32(hdr[:], uint32(len(plainPayload)+padLen))
				_, _ = c1.Write(append(append(hdr[:], plainPayload...), pad...))
				_ = c1.Close()
			}()

			codec := &serverPaddedIntermediateCodec{}
			var buf bin.Buffer
			if err := codec.Read(c2, &buf); err != nil {
				t.Fatalf("pad=%d encrypted Read failed: %v", padLen, err)
			}
			if !bytes.Equal(buf.Raw(), encPayload) {
				t.Fatalf("pad=%d encrypted stripped len=%d want=%d", padLen, buf.Len(), len(encPayload))
			}
			buf.Reset()
			if err := codec.Read(c2, &buf); err != nil {
				t.Fatalf("pad=%d unencrypted Read failed: %v", padLen, err)
			}
			if !bytes.Equal(buf.Raw(), plainPayload) {
				t.Fatalf("pad=%d unencrypted stripped len=%d want=%d", padLen, buf.Len(), len(plainPayload))
			}
			_ = c2.Close()
		}
	})
}

func TestRound12P0TextParityDeviceMetadataAndLiveSessionSync(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// 1. P0-2: REST payload["content"] and payload["caption"] map cleanly to tg.Message.Message!
	if ok, detail := gw.ProbeTextParity(ctx); !ok {
		t.Fatalf("ProbeTextParity failed: %s", detail)
	}
	s1, u1 := signInTestSession(t, gw, 93001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93002, "test02", "Test123456!")
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)

	legacyAudit := &models.AuditMessage{
		MessageID:   "r12_legacy_content_1",
		FromUID:     u1.UID,
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"content":"来自Web的旧content字段消息"}`,
		CreatedAt:   time.Now().UTC(),
	}
	mapped, _, _ := gw.mapAuditMessage(ctx, legacyAudit, u2.UID)
	if mapped == nil || mapped.Message != "来自Web的旧content字段消息" {
		t.Fatalf("P0-2 REGRESSION: expected REST content field mapped to Message.Message, got %+v", mapped)
	}

	// 2. P0-3: Reconnect device metadata preservation + Windows APIID=2040 preserved + technical word scrub + stale pruning.
	if ok, detail := gw.ProbeReconnectDeviceMeta(ctx); !ok {
		t.Fatalf("ProbeReconnectDeviceMeta failed: %s", detail)
	}
	winAPI, winApp, winVer, winDev := resolveAuthorizationBranding(2040, "windows", "Desktop PC", "4.0.13")
	if winAPI != 2040 || winApp != "发电报桌面版" || winVer != "4.0.13" || winDev != "Desktop PC" {
		t.Fatalf("P0-3 REGRESSION: Windows APIID=2040 should be preserved, got api=%d app=%q ver=%q dev=%q", winAPI, winApp, winVer, winDev)
	}
	macAPI, _, _, _ := resolveAuthorizationBranding(2834, "macos", "MacBook Pro", "4.0.11")
	if macAPI != 2834 {
		t.Fatalf("expected macOS APIID=2834, got %d", macAPI)
	}
	iosAPI, iosApp, _, _ := resolveAuthorizationBranding(10840, "ios", "iPhone 16 Pro", "4.0.11")
	if iosAPI != 10840 || iosApp != "发电报 iOS" {
		t.Fatalf("expected iOS APIID=10840, got %d %q", iosAPI, iosApp)
	}
	// Seed a 45-day-old stale session and verify AccountGetAuthorizations prunes it cleanly.
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:    "mtproto_stale_999999",
		UID:          u1.UID,
		DeviceName:   "GhostDevice",
		Platform:     "android",
		AppVersion:   "4.0.1",
		LastActiveAt: time.Now().Add(-45 * 24 * time.Hour),
		CreatedAt:    time.Now().Add(-45 * 24 * time.Hour),
	})
	authsObj, err := callRPC(t, gw, s1, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("AccountGetAuthorizations: %v", err)
	}
	for _, a := range authsObj.(*tg.AccountAuthorizations).Authorizations {
		if a.DeviceModel == "GhostDevice" {
			t.Fatalf("expected 45-day stale session to be pruned from AccountGetAuthorizations")
		}
	}

	// 3. P0-4: bindSessionUser propagates uid to sibling live download workers sharing PermAuthKeyID.
	var permRaw, tempRaw crypto.Key
	_, _ = rand.Read(permRaw[:])
	_, _ = rand.Read(tempRaw[:])
	permEntry := gw.saveAuthKeyWithMeta(ctx, permRaw.WithID(), 0, false, 0)
	tempEntry := gw.saveAuthKeyWithMeta(ctx, tempRaw.WithID(), 0, true, 3600)
	mainSess, _ := gw.ensureLiveSession(93098, permEntry, nil)
	downloadWorker, _ := gw.ensureLiveSession(93099, tempEntry, nil)
	gw.linkTempToPermKey(ctx, downloadWorker, permEntry.KeyID64)
	if downloadWorker.getUserUID() != "" {
		t.Fatalf("expected fresh download worker to start unbound")
	}
	gw.bindSessionUser(ctx, mainSess, u2.UID)
	if got := downloadWorker.getUserUID(); got != u2.UID {
		t.Fatalf("P0-4 REGRESSION: expected bindSessionUser to propagate uid=%s to sibling download worker, got %q", u2.UID, got)
	}

	// 4. P0-4: authorizePeerPhotoLocation handles InputPeerUserFromMessage, InputPeerChannelFromMessage, InputPeerChat.
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1PhotoID := gw.idMap.FileID("fake_av_u1")
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fake_av_u1",
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  "fake_av_u1.jpg",
		SizeBytes:   128,
		CreatedAt:   time.Now(),
	})
	_, _ = st.UpdateUserProfile(ctx, u1.UID, nil, nil, ptrStr("/api/v1/media/fake_av_u1"), nil)
	if fid, err := gw.authorizePeerPhotoLocation(ctx, u2.UID, &tg.InputPeerUserFromMessage{Peer: &tg.InputPeerSelf{}, MsgID: 1, UserID: u1TGID}, u1PhotoID); err != nil || fid != "fake_av_u1" {
		t.Fatalf("P0-4 REGRESSION: InputPeerUserFromMessage avatar auth failed: fid=%q err=%v", fid, err)
	}
	grp := &models.Group{
		GroupID:    "g_r12_avatar_room",
		Name:       "AvatarRoom",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	grpPhotoID := gw.idMap.FileID("fake_av_grp")
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "fake_av_grp",
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  "fake_av_grp.jpg",
		SizeBytes:   128,
		CreatedAt:   time.Now(),
	})
	_, _ = st.UpdateGroupAvatarVideo(ctx, grp.GroupID, "/api/v1/media/fake_av_grp", "", 0, "")
	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	if fid, err := gw.authorizePeerPhotoLocation(ctx, u2.UID, &tg.InputPeerChannelFromMessage{Peer: &tg.InputPeerSelf{}, MsgID: 1, ChannelID: chTGID}, grpPhotoID); err != nil || fid != "fake_av_grp" {
		t.Fatalf("P0-4 REGRESSION: InputPeerChannelFromMessage avatar auth failed: fid=%q err=%v", fid, err)
	}
	if fid, err := gw.authorizePeerPhotoLocation(ctx, u2.UID, &tg.InputPeerChat{ChatID: chTGID}, grpPhotoID); err != nil || fid != "fake_av_grp" {
		t.Fatalf("P0-4 REGRESSION: InputPeerChat avatar auth failed: fid=%q err=%v", fid, err)
	}

	// 5. v4.6.4: InvokeWithoutUpdates is scoped per-request and does NOT permanently mute the live session.
	if s2.withoutUpdates.Load() {
		t.Fatalf("expected withoutUpdates=false initially")
	}
	var iwBuf bin.Buffer
	iwReq := &tg.InvokeWithoutUpdatesRequest{Query: &tg.HelpGetNearestDCRequest{}}
	_ = iwReq.Encode(&iwBuf)
	rc := &reqCtx{ctx: ctx, session: s2, buf: &iwBuf}
	if err := gw.dispatchEnvelope(rc); err != nil && !strings.Contains(err.Error(), "nil session") && !strings.Contains(err.Error(), "nil conn") {
		t.Fatalf("InvokeWithoutUpdatesRequest failed: %v", err)
	}
	if !rc.withoutUpdates {
		t.Fatalf("expected InvokeWithoutUpdatesRequest to set rc.withoutUpdates=true on this request")
	}
	if s2.withoutUpdates.Load() {
		t.Fatalf("expected InvokeWithoutUpdatesRequest NOT to permanently mute s2.withoutUpdates")
	}
}

func TestRound12CDNFileRefVideoAvatarDomainsAndUsernameLock(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	gw.cfg.MediaCDNBaseURL = "https://cdn.aiwl2027.com"
	gw.cfg.JWTSecret = "round12-test-cdn-secret"

	s1, u1 := signInTestSession(t, gw, 93101, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93102, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. help.getConfig -> unified aiwl2027.com domain.
	cfgObj, err := callRPC(t, gw, s1, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("help.getConfig: %v", err)
	}
	tgCfg := cfgObj.(*tg.Config)
	if tgCfg.MeURLPrefix != "https://aiwl2027.com/u/" || tgCfg.DCTxtDomainName != "aiwl2027.com" {
		t.Fatalf("unexpected help.getConfig domain: MeURLPrefix=%q DCTxt=%q", tgCfg.MeURLPrefix, tgCfg.DCTxtDomainName)
	}

	// 2. help.getAppConfig -> fdb_version=4.6.4, fdb_media_cdn_base_url, fdb_username_locked=true for test01!
	appCfgObj, err := callRPC(t, gw, s1, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("help.getAppConfig: %v", err)
	}
	kvMap := map[string]any{}
	for _, kv := range appCfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		switch v := kv.Value.(type) {
		case *tg.JSONString:
			kvMap[kv.Key] = v.Value
		case *tg.JSONBool:
			kvMap[kv.Key] = v.Value
		}
	}
	if kvMap["fdb_version"] != "4.6.19" {
		t.Fatalf("expected fdb_version=4.6.19, got %v", kvMap["fdb_version"])
	}
	if kvMap["fdb_media_cdn_base_url"] != "https://cdn.aiwl2027.com" {
		t.Fatalf("expected fdb_media_cdn_base_url=https://cdn.aiwl2027.com, got %v", kvMap["fdb_media_cdn_base_url"])
	}
	if locked, _ := kvMap["fdb_username_locked"].(bool); !locked {
		t.Fatalf("expected fdb_username_locked=true for non-auto user test01")
	}
	if _, err := callRPC(t, gw, s1, &tg.AccountUpdateUsernameRequest{Username: "test01_newname"}); err == nil {
		t.Fatalf("expected USERNAME_CHANGE_LOCKED for test01")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "USERNAME_CHANGE_LOCKED" {
		t.Fatalf("expected USERNAME_CHANGE_LOCKED, got %v", err)
	}

	// 3. buildCDNFileReference -> fdb1|<fid>|<variant>|<exp>|<sig> verified with api.ComputeMediaMAC!
	fref := string(gw.buildCDNFileReference("media_abc_123", "x"))
	parts := strings.Split(fref, "|")
	if len(parts) != 5 || parts[0] != "fdb1" || parts[1] != "media_abc_123" || parts[2] != "x" {
		t.Fatalf("unexpected FileReference format: %q", fref)
	}
	expMac := api.ComputeMediaMAC(gw.cfg.JWTSecret, "media_abc_123", "x", mustParseInt64(t, parts[3]))
	if parts[4] != expMac {
		t.Fatalf("CDN FileReference HMAC mismatch: got %q want %q", parts[4], expMac)
	}

	// 4. User.Premium==false + 11-digit CN phone normalized to 86...
	cnUser := &models.User{
		UID:          "u_r12_cn_phone",
		Username:     "r12cnphone",
		Phone:        "13912345678",
		Nickname:     "CNPhoneUser",
		PasswordHash: "x",
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	_ = st.CreateUser(ctx, cnUser)
	cnTG := gw.mapUser(ctx, cnUser, cnUser.UID, true)
	if cnTG.Premium {
		t.Fatalf("expected fake User.Premium removed (Premium=false)")
	}
	if phone, ok := cnTG.GetPhone(); !ok || phone != "8613912345678" {
		t.Fatalf("expected 86-prefixed phone, got (%q, %v)", phone, ok)
	}

	// 5. MessagesGetPeerDialogs filters Migration 017 recalled/hidden messages and falls back to previous visible!
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r12_pd_1",
		FromUID:     u1.UID,
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"older visible msg"}`,
		CreatedAt:   time.Now().Add(-2 * time.Minute),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "r12_pd_2",
		FromUID:     u1.UID,
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"text":"latest hidden msg"}`,
		CreatedAt:   time.Now().Add(-1 * time.Minute),
	})
	_ = st.HideMessageForUser(ctx, u2.UID, dmKey, "r12_pd_2")
	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	pdObj, err := callRPC(t, gw, s2, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}},
		},
	})
	if err != nil {
		t.Fatalf("MessagesGetPeerDialogs: %v", err)
	}
	pd := pdObj.(*tg.MessagesPeerDialogs)
	if len(pd.Messages) != 1 || pd.Messages[0].(*tg.Message).Message != "older visible msg" {
		t.Fatalf("expected PeerDialogs to skip hidden latest message and fall back to older visible, got %+v", pd.Messages)
	}
}

func TestRound12P1CallsWatchdogPrivacyChannelWriteQRStickersAndStories(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 93201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 93202, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// Enable voice call for members so we can test callee privacy & active call watchdog cleanly.
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowVoiceCall = true
	sys.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
	_ = st.UpdateSettings(ctx, sys)

	// 1. Privacy key isolation (phoneP2P != phoneCall, addedByPhone, starGiftsAutoSave, noPaidMessages, savedMusic) + auth check.
	if privacyKeyName(&tg.InputPrivacyKeyPhoneCall{}) == privacyKeyName(&tg.InputPrivacyKeyPhoneP2P{}) {
		t.Fatalf("expected distinct privacy key names for PhoneCall vs PhoneP2P")
	}
	if privacyKeyName(&tg.InputPrivacyKeyAddedByPhone{}) != "addedByPhone" ||
		privacyKeyName(&tg.InputPrivacyKeyStarGiftsAutoSave{}) != "starGiftsAutoSave" ||
		privacyKeyName(&tg.InputPrivacyKeyNoPaidMessages{}) != "noPaidMessages" ||
		privacyKeyName(&tg.InputPrivacyKeySavedMusic{}) != "savedMusic" {
		t.Fatalf("unexpected privacyKeyName mapping")
	}

	// 2. Callee phoneCall=nobody blocks requestCallCore!
	_ = st.SetUserPrivacyRule(ctx, u2.UID, "phoneCall", models.PrivacyRule{Visibility: "nobody"})
	gw.invalidateUserPrivacyCache(u2.UID)
	gA := bytes.Repeat([]byte{0x07}, 256)
	gAHash := sha256.Sum256(gA)
	if _, err := gw.requestCallCore(ctx, u1.UID, u1.Role, u2.UID, gAHash[:], false, defaultPhoneCallProtocol()); !errors.Is(err, api.ErrCallPolicyDenied) {
		t.Fatalf("expected ErrCallPolicyDenied when callee phoneCall=nobody, got %v", err)
	}
	// Restore callee phoneCall=everybody -> test accept state validation + active-call watchdog auto-cleanup!
	_ = st.SetUserPrivacyRule(ctx, u2.UID, "phoneCall", models.PrivacyRule{Visibility: "everybody"})
	gw.invalidateUserPrivacyCache(u2.UID)

	prevOverride := activeCallMaxDurationOverride
	activeCallMaxDurationOverride = 80 * time.Millisecond
	defer func() { activeCallMaxDurationOverride = prevOverride }()

	call, err := gw.requestCallCore(ctx, u1.UID, u1.Role, u2.UID, gAHash[:], false, defaultPhoneCallProtocol())
	if err != nil {
		t.Fatalf("requestCallCore: %v", err)
	}
	gB := bytes.Repeat([]byte{0x09}, 256)
	if _, err := gw.acceptCallCore(ctx, u2.UID, call.ID, gB, defaultPhoneCallProtocol()); err != nil {
		t.Fatalf("acceptCallCore 1st: %v", err)
	}
	// Second accept on already-accepted call MUST fail with ErrCallInvalidState!
	if _, err := gw.acceptCallCore(ctx, u2.UID, call.ID, gB, defaultPhoneCallProtocol()); !errors.Is(err, api.ErrCallInvalidState) {
		t.Fatalf("expected ErrCallInvalidState on duplicate acceptCallCore, got %v", err)
	}
	if _, err := gw.confirmCallCore(ctx, u1.UID, call.ID, gA, 12345, defaultPhoneCallProtocol()); err != nil {
		t.Fatalf("confirmCallCore: %v", err)
	}
	// Wait for watchdog to auto-discard active call and free both users from PARTICIPANT_BUSY!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gw.callsMu.Lock()
		_, stillActive := gw.activeCalls[call.ID]
		_, u1Busy := gw.callByUser[u1.UID]
		gw.callsMu.Unlock()
		if !stillActive && !u1Busy {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	gw.callsMu.Lock()
	_, stillActive := gw.activeCalls[call.ID]
	gw.callsMu.Unlock()
	if stillActive {
		t.Fatalf("expected active-call watchdog to clean up stale active call")
	}

	// 3. Broadcast Channel (GroupKindChannel): non-admin member write blocked with CHAT_WRITE_FORBIDDEN!
	chGrp := &models.Group{
		GroupID:    "g_r12_broadcast_news",
		Name:       "BroadcastNews",
		Kind:       models.GroupKindChannel,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	if err := st.CreateGroup(ctx, chGrp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	chID := gw.idMap.GroupID(ctx, st, chGrp.GroupID)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "member post", RandomID: 88101}); err == nil {
		t.Fatalf("expected CHAT_WRITE_FORBIDDEN for regular member posting to broadcast channel")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "CHAT_WRITE_FORBIDDEN" {
		t.Fatalf("expected CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: chPeer, Message: "owner post", RandomID: 88102}); err != nil {
		t.Fatalf("expected channel owner to post cleanly, got %v", err)
	}

	// 4. QR Login: unconfirmed session CANNOT accept QR login token!
	unconfSess, _ := signInTestSession(t, gw, 93203, "test01", "Test123456!")
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID:     "mtproto_unconf_test",
		UID:           u1.UID,
		PermAuthKeyID: unconfSess.AuthKeyID64,
		Unconfirmed:   true,
		CreatedAt:     time.Now(),
		LastActiveAt:  time.Now(),
	})
	var waiterKey crypto.Key
	_, _ = rand.Read(waiterKey[:])
	waiterEntry := gw.saveAuthKeyWithMeta(ctx, waiterKey.WithID(), 0, false, 0)
	waiterSess, _ := gw.ensureLiveSession(93204, waiterEntry, nil)
	expObj, err := callRPC(t, gw, waiterSess, &tg.AuthExportLoginTokenRequest{APIID: 2040, APIHash: "test"})
	if err != nil {
		t.Fatalf("AuthExportLoginToken: %v", err)
	}
	qrTok := expObj.(*tg.AuthLoginToken).Token
	if _, err := callRPC(t, gw, unconfSess, &tg.AuthAcceptLoginTokenRequest{Token: qrTok}); err == nil {
		t.Fatalf("expected unconfirmed session to be rejected on AuthAcceptLoginToken")
	} else if rpcErr, ok := tgerr.As(err); !ok || rpcErr.Message != "FRESH_ACCEPT_AUTHORISATION_FORBIDDEN" {
		t.Fatalf("expected FRESH_ACCEPT_AUTHORISATION_FORBIDDEN, got %v", err)
	}

	// 5. StoriesSendStory: referencing another user's MediaFile MUST be rejected!
	otherPhotoPath := filepath.Join(gw.cfg.MediaDir, "u1_private_story.jpg")
	_ = os.WriteFile(otherPhotoPath, []byte{0xff, 0xd8, 0xff, 0xd9}, 0o600)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "u1_private_story_fid",
		UploaderUID: u1.UID,
		Kind:        "image",
		MimeType:    "image/jpeg",
		StorageKey:  "u1_private_story.jpg",
		SizeBytes:   4,
		CreatedAt:   time.Now(),
	})
	u1StoryPID := gw.idMap.FileID("u1_private_story_fid")
	if _, err := callRPC(t, gw, s2, &tg.StoriesSendStoryRequest{
		Peer:  &tg.InputPeerSelf{},
		Media: &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: u1StoryPID, AccessHash: gw.idMap.AccessHash("photo", u1StoryPID)}},
	}); err == nil {
		t.Fatalf("expected StoriesSendStory to reject foreign user's InputPhoto")
	}

	// 6. ContactsResolvePhone respects addedByPhone=nobody for non-contact!
	u3 := &models.User{
		UID:          "u_r12_phone_priv",
		Username:     "r12phonepriv",
		Phone:        "13766667777",
		Nickname:     "PrivPhone",
		PasswordHash: "x",
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	_ = st.CreateUser(ctx, u3)
	_ = st.SetUserPrivacyRule(ctx, u3.UID, "addedByPhone", models.PrivacyRule{Visibility: "nobody"})
	gw.invalidateUserPrivacyCache(u3.UID)
	if _, err := callRPC(t, gw, s2, &tg.ContactsResolvePhoneRequest{Phone: "13766667777"}); err == nil {
		t.Fatalf("expected ContactsResolvePhone to block when target addedByPhone=nobody")
	}

	// 7. Sticker hash (combineInt64Hash), sticker management RPCs, and benign iOS startup RPCs!
	sets, hash1 := gw.buildAllStickerSetsMerged(ctx, u1.UID, 1, false)
	if len(sets) == 0 || hash1 != computeStickerSetsHash(sets) {
		t.Fatalf("expected combineInt64Hash match, sets=%d hash=%d want=%d", len(sets), hash1, computeStickerSetsHash(sets))
	}
	for _, rpc := range []bin.Encoder{
		&tg.MessagesGetMyStickersRequest{Limit: 20},
		&tg.MessagesInstallStickerSetRequest{Stickerset: &tg.InputStickerSetShortName{ShortName: sets[0].ShortName}},
		&tg.MessagesUninstallStickerSetRequest{Stickerset: &tg.InputStickerSetShortName{ShortName: sets[0].ShortName}},
		&tg.MessagesReorderStickerSetsRequest{Order: []int64{sets[0].ID}},
		&tg.MessagesToggleStickerSetsRequest{Stickersets: []tg.InputStickerSetClass{&tg.InputStickerSetShortName{ShortName: sets[0].ShortName}}},
		&tg.MessagesSearchStickersRequest{Q: "😀", Limit: 10},
		&tg.AccountGetConnectedBotsRequest{},
		&tg.AccountGetSavedMusicIDsRequest{},
		&tg.PaymentsGetStarGiftsRequest{},
		&tg.PaymentsGetStarGiftCollectionsRequest{Peer: &tg.InputPeerSelf{}},
		&tg.UsersGetSavedMusicRequest{ID: &tg.InputUserSelf{}, Limit: 10},
		&tg.UsersGetSavedMusicByIDRequest{ID: &tg.InputUserSelf{}},
		&tg.CommunitiesGetJoinedCommunitiesRequest{},
	} {
		if _, err := callRPC(t, gw, s1, rpc); err != nil {
			t.Fatalf("Round 12 RPC %T failed: %v", rpc, err)
		}
	}
}

func ptrStr(s string) *string { return &s }

func mustParseInt64(t *testing.T, s string) int64 {
	t.Helper()
	var v int64
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("invalid int64 %q", s)
		}
		v = v*10 + int64(c-'0')
	}
	return v
}
