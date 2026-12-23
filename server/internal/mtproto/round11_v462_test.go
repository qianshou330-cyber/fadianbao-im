package mtproto

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestRound11V462P0SecurityAndProtocolHardening(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92002, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. P0-11: MTProto DH safety range check 2^(2048-64) < g_b < p - 2^(2048-64)
	if isSafeDHPublicValue(big.NewInt(1), dhOfficialPrime) {
		t.Fatalf("expected g_b=1 to be rejected by isSafeDHPublicValue")
	}
	if isSafeDHPublicValue(new(big.Int).Set(dhSafetyMin), dhOfficialPrime) {
		t.Fatalf("expected g_b=2^(2048-64) boundary to be rejected")
	}
	upperBoundary := new(big.Int).Sub(dhOfficialPrime, dhSafetyMin)
	if isSafeDHPublicValue(upperBoundary, dhOfficialPrime) {
		t.Fatalf("expected g_b=p-2^(2048-64) upper boundary to be rejected")
	}
	validGB := new(big.Int).Add(dhSafetyMin, big.NewInt(1234567))
	if !isSafeDHPublicValue(validGB, dhOfficialPrime) {
		t.Fatalf("expected valid 2048-bit g_b inside safety range to be accepted")
	}

	// 2. P0-7: Ed25519 signed routes fail-closed (missing or invalid signature MUST NEVER fall through to Payload.Endpoints)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	routePath := filepath.Join(t.TempDir(), "routes.json")
	unsignedManifest := routesign.SignedManifest{
		Payload: routesign.RoutePayload{
			Version: 1,
			Endpoints: []routesign.Endpoint{
				{ID: "evil", MTProtoHost: "198.51.100.99", MTProtoPort: 443},
			},
		},
	}
	rawUnsigned, _ := json.Marshal(unsignedManifest)
	_ = os.WriteFile(routePath, rawUnsigned, 0o600)
	gw.cfg.SignedRoutesFile = routePath
	gw.cfg.RouteSignPublicKey = base64.StdEncoding.EncodeToString(pub)
	if gw.loadSignedRoutesFileForce(true) || len(gw.currentRouteEndpoints()) != 0 {
		t.Fatalf("P0-7 REGRESSION: unsigned manifest bypassed Ed25519 verification! endpoints=%+v", gw.currentRouteEndpoints())
	}
	// Properly signed manifest loads cleanly
	signedManifest, err := routesign.Sign(routesign.RoutePayload{
		Version:   2,
		IssuedAt:  time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		Endpoints: []routesign.Endpoint{{ID: "dc2", MTProtoHost: "203.0.113.10", MTProtoPort: 443}},
	}, base64.StdEncoding.EncodeToString(priv))
	if err != nil {
		t.Fatal(err)
	}
	rawSigned, _ := json.Marshal(signedManifest)
	_ = os.WriteFile(routePath, rawSigned, 0o600)
	if !gw.ReloadSignedRoutesNow() || len(gw.currentRouteEndpoints()) != 1 {
		t.Fatalf("expected valid Ed25519 signed manifest to reload via ReloadSignedRoutesNow")
	}

	// 3. P0-4 & P1-8: InputPeerPhotoFileLocation & PhotosUpdateProfilePhoto IDOR protection
	secretRel := "2026/12/secret_doc.jpg"
	secretAbs := filepath.Join(gw.cfg.MediaDir, filepath.FromSlash(secretRel))
	_ = os.MkdirAll(filepath.Dir(secretAbs), 0o755)
	_ = os.WriteFile(secretAbs, []byte("secret-jpeg-bytes"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      "r11_secret_file",
		UploaderUID: u2.UID,
		Kind:        "image",
		FileName:    "secret.jpg",
		MimeType:    "image/jpeg",
		SizeBytes:   17,
		StorageKey:  secretRel,
		CreatedAt:   time.Now(),
	})
	secretTGID := gw.idMap.FileID("r11_secret_file")
	// Attempt to download u2's private file by passing its PhotoID under InputPeerSelf for u1 -> MUST FAIL!
	if _, _, err := gw.serveUploadGetFileForViewer(ctx, u1.UID, &tg.UploadGetFileRequest{
		Location: &tg.InputPeerPhotoFileLocation{
			Peer:    &tg.InputPeerSelf{},
			PhotoID: secretTGID,
		},
		Limit: 65536,
	}); err == nil {
		t.Fatalf("P0-4 REGRESSION: InputPeerPhotoFileLocation allowed arbitrary PhotoID IDOR download!")
	}
	// Attempt to set u2's media file as u1's profile photo via photos.updateProfilePhoto -> MUST FAIL!
	if _, err := callRPC(t, gw, s1, &tg.PhotosUpdateProfilePhotoRequest{
		ID: &tg.InputPhoto{
			ID:         secretTGID,
			AccessHash: gw.idMap.AccessHash("photo", secretTGID),
		},
	}); err == nil {
		t.Fatalf("P1-8 REGRESSION: photos.updateProfilePhoto allowed stealing another user's uploaded media!")
	}

	// 4. P0-10: getWebPage, getPeerSettings, getNotifyExceptions MUST require authentication
	anonSess := newTestLiveSession("", 92099, 92099)
	if _, err := callRPC(t, gw, anonSess, &tg.MessagesGetWebPageRequest{URL: "https://example.com"}); !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
		t.Fatalf("expected AUTH_KEY_UNREGISTERED for unauthenticated getWebPage, got %v", err)
	}
	if _, err := callRPC(t, gw, anonSess, &tg.MessagesGetPeerSettingsRequest{Peer: &tg.InputPeerSelf{}}); !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
		t.Fatalf("expected AUTH_KEY_UNREGISTERED for unauthenticated getPeerSettings, got %v", err)
	}
	if _, err := callRPC(t, gw, anonSess, &tg.AccountGetNotifyExceptionsRequest{}); !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
		t.Fatalf("expected AUTH_KEY_UNREGISTERED for unauthenticated getNotifyExceptions, got %v", err)
	}

	// 5. P0-9: DeterministicFileID parity & SweepStaleUploadsNow decrements upload byte counters
	if got, want := DeterministicFileID("r11_secret_file"), gw.idMap.FileID("r11_secret_file"); got != want {
		t.Fatalf("DeterministicFileID mismatch: got %d want %d", got, want)
	}
	staleKey := uploadKey{UploaderUID: u1.UID, FileID: 999111222}
	gw.uploadsMu.Lock()
	gw.uploads[staleKey] = &uploadBuffer{
		totalBytes:   4096,
		createdAt:    time.Now().Add(-2 * time.Hour),
		lastActiveAt: time.Now().Add(-2 * time.Hour),
	}
	gw.userUploadBytes[u1.UID] += 4096
	gw.globalUploadBytes.Add(4096)
	gw.uploadsMu.Unlock()
	if swept := gw.SweepStaleUploadsNow(); swept != 1 {
		t.Fatalf("expected 1 stale upload swept, got %d", swept)
	}
	gw.uploadsMu.Lock()
	remUser := gw.userUploadBytes[u1.UID]
	remGlobal := gw.globalUploadBytes.Load()
	gw.uploadsMu.Unlock()
	if remUser != 0 || remGlobal != 0 {
		t.Fatalf("P0-9 REGRESSION: SweepStaleUploadsNow leaked byte counters user=%d global=%d", remUser, remGlobal)
	}
	_ = s2
}

func TestRound11V462PtsPaginationBrandingLangpackAndEmojiGroups(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// 1. P0-6 & Pixel-Verified Branding: unconfirmed session lockout + distinct APIID/AppName/DeviceModel sanitization
	sPrimary, u1 := signInTestSession(t, gw, 92101, "test01", "Test123456!")
	sSecond, _ := signInTestSession(t, gw, 92102, "test01", "Test123456!")
	sSecond.setClientMeta(2040, "unknownAndroid SDK built for x86_64", "Android 14", "4.5.0", "android")

	authsRes, err := callRPC(t, gw, sPrimary, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("AccountGetAuthorizations: %v", err)
	}
	auths := authsRes.(*tg.AccountAuthorizations)
	var primaryHash, secondHash int64
	for _, a := range auths.Authorizations {
		if a.Platform == "android" && a.APIID == 2040 {
			t.Fatalf("Pixel regression: Android authorization still hardcoded APIID=2040: %+v", a)
		}
		if a.AppVersion == "4.5.0" {
			t.Fatalf("Pixel regression: authorization still returned stale AppVersion=4.5.0: %+v", a)
		}
		if a.Hash != 0 {
			secondHash = a.Hash
		}
	}
	// Check sanitization helper directly for raw Android emulator string
	andAPI, andApp, andVer, andDev := resolveAuthorizationBranding(2040, "android", "unknownAndroid SDK built for x86_64", "4.5.0")
	if andAPI != 21724 || andApp != "发电报 Android" || andVer != "4.6.18" || andDev != "Android 设备" {
		t.Fatalf("unexpected Android branding: api=%d app=%q ver=%q dev=%q", andAPI, andApp, andVer, andDev)
	}
	// Find primaryHash from sSecond's view
	auths2Res, _ := callRPC(t, gw, sSecond, &tg.AccountGetAuthorizationsRequest{})
	for _, a := range auths2Res.(*tg.AccountAuthorizations).Authorizations {
		if a.Hash != 0 {
			primaryHash = a.Hash
		}
	}
	// Unconfirmed sSecond MUST NOT self-confirm or kick confirmed sPrimary!
	if _, err := callRPC(t, gw, sSecond, &tg.AccountChangeAuthorizationSettingsRequest{
		Confirmed: true, Hash: secondHash,
	}); !tgerr.Is(err, "FRESH_CHANGE_AUTHORISATION_FORBIDDEN") {
		t.Fatalf("expected FRESH_CHANGE_AUTHORISATION_FORBIDDEN on unconfirmed self-confirm, got %v", err)
	}
	if _, err := callRPC(t, gw, sSecond, &tg.AccountResetAuthorizationRequest{Hash: primaryHash}); !tgerr.Is(err, "FRESH_RESET_AUTHORISATION_FORBIDDEN") {
		t.Fatalf("expected FRESH_RESET_AUTHORISATION_FORBIDDEN kicking confirmed primary from unconfirmed device, got %v", err)
	}
	if _, err := callRPC(t, gw, sSecond, &tg.AuthResetAuthorizationsRequest{}); !tgerr.Is(err, "FRESH_RESET_AUTHORISATION_FORBIDDEN") {
		t.Fatalf("expected FRESH_RESET_AUTHORISATION_FORBIDDEN on AuthResetAuthorizations from unconfirmed device, got %v", err)
	}

	// 2. P0-2: Channel difference pagination returns last emitted entry's Pts (NOT current head Pts)
	grp := &models.Group{
		GroupID:    "g_r11_pts",
		Name:       "R11 PTS Group",
		OwnerUID:   u1.UID,
		Kind:       models.GroupKindGroup,
		MemberUIDs: []string{u1.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	inCh := &tg.InputChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)}
	startPts := gw.currentChannelPts(grp.GroupID)
	for i := 0; i < 4; i++ {
		msg := &models.AuditMessage{
			MessageID:   "r11_ch_m_" + string(rune('a'+i)),
			ChannelID:   grp.GroupID,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"type":1,"text":"page-item"}`,
			CreatedAt:   time.Now(),
		}
		_ = st.SaveAuditMessage(ctx, msg)
		gw.logChannelPtsMessage(ctx, grp.GroupID, "new_message", msg)
	}
	headPts := gw.currentChannelPts(grp.GroupID)
	// Request limit=2 from startPts -> Final MUST be false AND Pts MUST be startPts+2 (< headPts)!
	page1 := gw.handleGetChannelDifferenceV46(ctx, u1, inCh, grp.GroupID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: inCh,
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     startPts,
		Limit:   2,
	})
	diff1, ok := page1.(*tg.UpdatesChannelDifference)
	if !ok {
		t.Fatalf("expected *tg.UpdatesChannelDifference page 1, got %T", page1)
	}
	if diff1.Final || diff1.Pts != startPts+2 || diff1.Pts >= headPts {
		t.Fatalf("P0-2 REGRESSION: paginated channel diff must set Final=false and Pts=lastPts (%d), got Final=%v Pts=%d head=%d", startPts+2, diff1.Final, diff1.Pts, headPts)
	}
	// Follow-up page from diff1.Pts reaches Final=true and headPts!
	page2 := gw.handleGetChannelDifferenceV46(ctx, u1, inCh, grp.GroupID, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: inCh,
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     diff1.Pts,
		Limit:   10,
	})
	diff2, ok := page2.(*tg.UpdatesChannelDifference)
	if !ok || !diff2.Final || diff2.Pts != headPts {
		t.Fatalf("expected page 2 Final=true Pts=%d, got %+v", headPts, page2)
	}

	// 3. P2-3: EmojiGroups returns 6 valid embedded DocIDs from builtinCustomEmojiPack
	egRes := gw.handleMessagesGetEmojiGroups(0)
	eg, ok := egRes.(*tg.MessagesEmojiGroups)
	if !ok || len(eg.Groups) != 6 {
		t.Fatalf("expected 6 emoji groups, got %T len=%d", egRes, len(eg.Groups))
	}
	for _, gClass := range eg.Groups {
		grpItem := gClass.(*tg.EmojiGroup)
		if _, exists := builtinStickerByID[grpItem.IconEmojiID]; !exists {
			t.Fatalf("P2-3 REGRESSION: EmojiGroup %q references nonexistent IconEmojiID %d", grpItem.Title, grpItem.IconEmojiID)
		}
	}

	// 4. Pixel-Verified Langpack: Version == 10 across ALL platforms & 0 leftover brand strings
	if fdbLangPackVersion != 10 {
		t.Fatalf("expected fdbLangPackVersion == 10, got %d", fdbLangPackVersion)
	}
	for _, plat := range []string{"tdesktop", "android", "ios"} {
		lp := buildLangPackResponse(plat, "zh-hans")
		if lp.Version != fdbLangPackVersion {
			t.Fatalf("expected langpack %q Version=%d, got %d", plat, fdbLangPackVersion, lp.Version)
		}
		ld := buildLangPackDifferenceResponse(plat, "zh-hans", 0)
		if ld.Version != fdbLangPackVersion {
			t.Fatalf("expected langpack diff %q Version=%d, got %d", plat, fdbLangPackVersion, ld.Version)
		}
	}
	initLangPack()
	for k, v := range langPackZhDict {
		for _, banned := range []string{"Fragment", "Toncoin", "{telegram}"} {
			if strings.Contains(v.ZH, banned) {
				t.Fatalf("Langpack brand leak in key %q: contains %q -> %q", k, banned, v.ZH)
			}
		}
	}

	// 5. P0-8: help.getAppConfig exposes fdb_miniapp_routes & buildWebViewResult honors route_mode + MiniAppSandboxBaseURL
	gw.cfg.MiniAppSandboxBaseURL = "https://app.aiwl2027.com"
	app := &models.MiniApp{
		ID:          77,
		Slug:        "r11-app",
		Title:       "R11 App",
		ShortName:   "r11app",
		BotUsername: "r11app_bot",
		URL:         "https://origin.example.com/app",
		FallbackURL: "https://cdn.example.com/app",
		RouteMode:   "proxy_only",
		Enabled:     true,
		Visibility:  "all",
	}
	_ = st.CreateMiniApp(ctx, app)
	wv := gw.buildWebViewResult(app, false)
	wantProxy := fmt.Sprintf("https://app.aiwl2027.com/api/v1/mini-apps/%d/proxy/", app.ID)
	if wv.URL != wantProxy {
		t.Fatalf("expected sandboxed proxy_only URL %q, got %q", wantProxy, wv.URL)
	}
	app.RouteMode = "cdn_first"
	if wvCDN := gw.buildWebViewResult(app, false); wvCDN.URL != "https://cdn.example.com/app" {
		t.Fatalf("expected cdn_first FallbackURL, got %q", wvCDN.URL)
	}
	cfgObj, err := callRPC(t, gw, sPrimary, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig: %v", err)
	}
	foundRoutes := false
	for _, kv := range cfgObj.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		if kv.Key == "fdb_miniapp_routes" {
			foundRoutes = true
			break
		}
	}
	if !foundRoutes {
		t.Fatalf("expected fdb_miniapp_routes in help.getAppConfig")
	}

	// 6. P2-1: InputMessageReplyTo returns parent message (not child message!)
	parentAudit := &models.AuditMessage{
		MessageID:   "r11_parent",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"parent-text"}`,
		CreatedAt:   time.Now().Add(-time.Minute),
	}
	_ = st.SaveAuditMessage(ctx, parentAudit)
	parentTG := gw.idMap.MsgID(parentAudit.MessageID)
	childAudit := &models.AuditMessage{
		MessageID:   "r11_child",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"child-text","reply_to_msg_id":"r11_parent"}`,
		CreatedAt:   time.Now(),
	}
	_ = st.SaveAuditMessage(ctx, childAudit)
	childTG := gw.idMap.MsgID(childAudit.MessageID)
	replyRes := gw.fetchMessagesByInputIDs(ctx, u1, []tg.InputMessageClass{&tg.InputMessageReplyTo{ID: childTG}}, grp.GroupID, models.ChannelTypeGroup)
	if len(replyRes.Messages) != 1 || replyRes.Messages[0].(*tg.Message).ID != parentTG {
		t.Fatalf("P2-1 REGRESSION: InputMessageReplyTo must return parent msg %d, got %+v", parentTG, replyRes.Messages)
	}

	// 7. P1-11 & P1-12: MTProto call busy check (PARTICIPANT_BUSY) & AccessHash/SHA256(gA) rejection
	sAdmin, _ := signInTestSession(t, gw, 92103, "admin", "Admin123456!")
	sU2, u2 := signInTestSession(t, gw, 92104, "test02", "Test123456!")
	u2TG := gw.idMap.UserID(ctx, st, u2.UID)
	gA := bytes.Repeat([]byte{0x42}, 256)
	gAHash := sha256.Sum256(gA)
	callRes, err := callRPC(t, gw, sAdmin, &tg.PhoneRequestCallRequest{
		UserID:   &tg.InputUser{UserID: u2TG, AccessHash: gw.idMap.AccessHash("user", u2TG)},
		RandomID: 881122,
		GAHash:   gAHash[:],
		Protocol: defaultPhoneCallProtocol(),
	})
	if err != nil {
		t.Fatalf("PhoneRequestCall: %v", err)
	}
	pc := callRes.(*tg.PhonePhoneCall).PhoneCall.(*tg.PhoneCallWaiting)
	// Second concurrent call -> PARTICIPANT_BUSY
	if _, err := callRPC(t, gw, sAdmin, &tg.PhoneRequestCallRequest{
		UserID:   &tg.InputUser{UserID: u2TG, AccessHash: gw.idMap.AccessHash("user", u2TG)},
		RandomID: 881123,
		GAHash:   gAHash[:],
		Protocol: defaultPhoneCallProtocol(),
	}); !tgerr.Is(err, "PARTICIPANT_BUSY") {
		t.Fatalf("expected PARTICIPANT_BUSY on concurrent call, got %v", err)
	}
	// Wrong AccessHash on confirm -> CALL_PEER_INVALID
	if _, err := callRPC(t, gw, sAdmin, &tg.PhoneConfirmCallRequest{
		Peer:           tg.InputPhoneCall{ID: pc.ID, AccessHash: pc.AccessHash + 1},
		GA:             gA,
		KeyFingerprint: 1122,
		Protocol:       defaultPhoneCallProtocol(),
	}); !tgerr.Is(err, "CALL_PEER_INVALID") {
		t.Fatalf("expected CALL_PEER_INVALID on wrong AccessHash, got %v", err)
	}
	// Accept then confirm with mismatched gA -> CALL_PROTOCOL_FLAGS_INVALID
	_, _ = callRPC(t, gw, sU2, &tg.PhoneAcceptCallRequest{
		Peer:     tg.InputPhoneCall{ID: pc.ID, AccessHash: pc.AccessHash},
		GB:       bytes.Repeat([]byte{0x77}, 256),
		Protocol: defaultPhoneCallProtocol(),
	})
	if _, err := callRPC(t, gw, sAdmin, &tg.PhoneConfirmCallRequest{
		Peer:           tg.InputPhoneCall{ID: pc.ID, AccessHash: pc.AccessHash},
		GA:             bytes.Repeat([]byte{0x99}, 256),
		KeyFingerprint: 1122,
		Protocol:       defaultPhoneCallProtocol(),
	}); !tgerr.Is(err, "CALL_PROTOCOL_FLAGS_INVALID") {
		t.Fatalf("expected CALL_PROTOCOL_FLAGS_INVALID on SHA256(gA) mismatch, got %v", err)
	}
	// Clean discard
	_, _ = callRPC(t, gw, sAdmin, &tg.PhoneDiscardCallRequest{
		Peer:   tg.InputPhoneCall{ID: pc.ID, AccessHash: pc.AccessHash},
		Reason: &tg.PhoneCallDiscardReasonHangup{},
	})
	_ = bin.Buffer{}
}
