package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"

	"github.com/coder/websocket"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/mtproxy/obfuscated2"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
)

func makeTestPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRound9MTProtoTempKeyPermEmptySessionRevokedAndAuthorizations(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	if u1 == nil {
		t.Fatal("missing test01")
	}

	// 1. Unbound PFS temp key MUST return 401 AUTH_KEY_PERM_EMPTY (NEVER AUTH_KEY_UNREGISTERED!)
	var tempRaw crypto.Key
	_, _ = rand.Read(tempRaw[:])
	tempKey := tempRaw.WithID()
	tempEntry := gw.saveAuthKeyWithMeta(ctx, tempKey, 0, true, 86400)
	tempSess := &liveSession{
		SessionID:   7701,
		AuthKeyID64: tempEntry.KeyID64,
		AuthKey:     tempEntry.Key,
		Salt:        tempEntry.Salt,
		Layer:       tg.Layer,
	}
	if _, err := callRPC(t, gw, tempSess, &tg.UsersGetUsersRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}}); !tgerr.Is(err, "AUTH_KEY_PERM_EMPTY") {
		t.Fatalf("expected 401 AUTH_KEY_PERM_EMPTY for unbound temp key, got %v", err)
	}

	// 2. Sign in on device 1 and device 2 -> device 2 is Unconfirmed, IP masked as 安全加密连接
	var raw1, raw2 crypto.Key
	_, _ = rand.Read(raw1[:])
	_, _ = rand.Read(raw2[:])
	e1 := gw.saveAuthKeyWithMeta(ctx, raw1.WithID(), 0, false, 0)
	e2 := gw.saveAuthKeyWithMeta(ctx, raw2.WithID(), 0, false, 0)
	s1, _ := gw.ensureLiveSession(8801, e1, nil)
	s2, _ := gw.ensureLiveSession(8802, e2, nil)
	s1.setClientMeta(2040, "MacBook Pro", "macOS 15", "4.5.0", "tdesktop")
	s2.setClientMeta(2040, "iPhone 16 Pro", "iOS 18", "4.5.0", "ios")

	if _, err := callRPC(t, gw, s1, &tg.AuthSignInRequest{
		PhoneNumber: "test01", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
	}); err != nil {
		t.Fatalf("device 1 signIn failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.AuthSignInRequest{
		PhoneNumber: "test01", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
	}); err != nil {
		t.Fatalf("device 2 signIn failed: %v", err)
	}

	// account.getAuthorizations masks IP & marks device 2 unconfirmed
	authsRes, err := callRPC(t, gw, s1, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("AccountGetAuthorizations: %v", err)
	}
	auths := authsRes.(*tg.AccountAuthorizations)
	var d2Hash int64
	foundUnconfirmed := false
	for _, a := range auths.Authorizations {
		if a.IP != "安全加密连接" {
			t.Fatalf("expected masked IP 安全加密连接, got %q", a.IP)
		}
		if a.Hash != 0 && a.Unconfirmed {
			d2Hash = a.Hash
			foundUnconfirmed = true
		}
	}
	if !foundUnconfirmed || d2Hash == 0 {
		t.Fatalf("expected device 2 authorization unconfirmed=true, got %+v", auths.Authorizations)
	}

	// account.changeAuthorizationSettings confirms device 2
	if _, err := callRPC(t, gw, s1, &tg.AccountChangeAuthorizationSettingsRequest{
		Confirmed: true,
		Hash:      d2Hash,
	}); err != nil {
		t.Fatalf("AccountChangeAuthorizationSettings: %v", err)
	}
	// account.setAuthorizationTTL succeeds
	if _, err := callRPC(t, gw, s1, &tg.AccountSetAuthorizationTTLRequest{AuthorizationTTLDays: 365}); err != nil {
		t.Fatalf("AccountSetAuthorizationTTL: %v", err)
	}

	// 3. account.resetAuthorization physically deletes device 2 key & device 2 immediately gets 401 SESSION_REVOKED!
	gw.kickFlushDelay = 10 * time.Millisecond
	if _, err := callRPC(t, gw, s1, &tg.AccountResetAuthorizationRequest{Hash: d2Hash}); err != nil {
		t.Fatalf("AccountResetAuthorization: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.UpdatesGetStateRequest{}); !tgerr.Is(err, "SESSION_REVOKED") {
		t.Fatalf("expected 401 SESSION_REVOKED on kicked device 2, got %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, dbErr := st.GetMTProtoAuthKey(ctx, e2.KeyID64); dbErr == nil {
		t.Fatalf("expected kicked device 2 auth key to be physically deleted from store")
	}

	// 4. AccountUpdatePasswordSettings revokes other sessions cleanly
	var raw3 crypto.Key
	_, _ = rand.Read(raw3[:])
	e3 := gw.saveAuthKeyWithMeta(ctx, raw3.WithID(), 0, false, 0)
	s3, _ := gw.ensureLiveSession(8803, e3, nil)
	if _, err := callRPC(t, gw, s3, &tg.AuthSignInRequest{
		PhoneNumber: "test01", PhoneCodeHash: "fdb-login", PhoneCode: "Test123456!",
	}); err != nil {
		t.Fatalf("device 3 signIn failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{},
		NewSettings: tg.AccountPasswordInputSettings{
			NewAlgo:         &tg.PasswordKdfAlgoUnknown{},
			Hint:            "fdb-change-pw",
			Email:           "Test123456!",
			NewPasswordHash: []byte("NewPass999!"),
		},
	}); err != nil {
		t.Fatalf("AccountUpdatePasswordSettings failed: %v", err)
	}
	if _, err := callRPC(t, gw, s3, &tg.UpdatesGetStateRequest{}); !tgerr.Is(err, "SESSION_REVOKED") {
		t.Fatalf("expected device 3 revoked with SESSION_REVOKED after password change, got %v", err)
	}
}

func TestRound9MTProtoInAppOTPResendAndCancelCode(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// Seed an existing phone user with an active logged-in session
	phoneUser := &models.User{
		UID:      "u_r9_phone",
		Username: "r9_phone",
		Nickname: "PhoneUser",
		Phone:    "13800138999",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, phoneUser); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_ = st.CreateSession(ctx, &models.UserSession{
		SessionID: "sess_phone_active", UID: phoneUser.UID, Platform: "web", DeviceName: "Web", LastActiveAt: time.Now(),
	})

	// Configure mock SMS gateway so auth.resendCode can upgrade from app OTP -> SMS!
	smsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","Message":"ok","RemainPoint":999,"TaskID":"t_mt_r9","SuccessCounts":1}`))
	}))
	defer smsSrv.Close()

	gw.apiSrv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeSMSOpen
	sys.SMSEnabled = true
	sys.SMSGatewayURL = smsSrv.URL + "/v2sms.aspx"
	sys.SMSUserID = "100"
	sys.SMSAccount = "demoacct"
	sys.SMSPassword = "demopass"
	sys.SMSTemplate = "【发电报】验证码：{code}"
	_ = st.UpdateSettings(ctx, sys)

	var raw crypto.Key
	_, _ = rand.Read(raw[:])
	e := gw.saveAuthKeyWithMeta(ctx, raw.WithID(), 0, false, 0)
	sess, _ := gw.ensureLiveSession(9901, e, nil)

	// 1. AuthSendCode for existing logged-in user returns AuthSentCodeTypeApp + NextType=AuthCodeTypeSMS
	res, err := callRPC(t, gw, sess, &tg.AuthSendCodeRequest{PhoneNumber: "13800138999"})
	if err != nil {
		t.Fatalf("AuthSendCode failed: %v", err)
	}
	sc := res.(*tg.AuthSentCode)
	if _, ok := sc.Type.(*tg.AuthSentCodeTypeApp); !ok {
		t.Fatalf("expected AuthSentCodeTypeApp for logged-in user, got %T", sc.Type)
	}
	if nt, hasNext := sc.GetNextType(); !hasNext {
		t.Fatalf("expected NextType present on app OTP")
	} else if _, ok := nt.(*tg.AuthCodeTypeSMS); !ok {
		t.Fatalf("expected AuthCodeTypeSMS as NextType, got %T", nt)
	}

	// 2. AuthResendCode upgrades immediately to SMS and returns AuthSentCodeTypeSMS!
	resendRes, err := callRPC(t, gw, sess, &tg.AuthResendCodeRequest{
		PhoneNumber: "13800138999", PhoneCodeHash: sc.PhoneCodeHash,
	})
	if err != nil {
		t.Fatalf("AuthResendCode failed: %v", err)
	}
	rsc := resendRes.(*tg.AuthSentCode)
	if _, ok := rsc.Type.(*tg.AuthSentCodeTypeSMS); !ok {
		t.Fatalf("expected AuthSentCodeTypeSMS from AuthResendCode, got %T", rsc.Type)
	}

	// 3. AuthCancelCode returns BoolTrue
	cancelRes, err := callRPC(t, gw, sess, &tg.AuthCancelCodeRequest{
		PhoneNumber: "13800138999", PhoneCodeHash: rsc.PhoneCodeHash,
	})
	if err != nil {
		t.Fatalf("AuthCancelCode failed: %v", err)
	}
	if _, ok := cancelRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue from AuthCancelCode, got %T", cancelRes)
	}
}

func TestRound9MTProtoMediaPipelineGroupBanForwardRecalledAndStrangerDM(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
	s1 := newTestLiveSession(u1.UID, 9101, 9201)
	s2 := newTestLiveSession(u2.UID, 9102, 9202)

	// 1. MTProto photo upload generates _m.jpg, stripped thumb "i", and honors ThumbSize="m"
	pngBytes := makeTestPNGBytes(t, 1600, 1200)
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 551122, FilePart: 0, Bytes: pngBytes}); err != nil {
		t.Fatalf("save part: %v", err)
	}
	upRes, err := callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedPhoto{
			File: &tg.InputFile{ID: 551122, Parts: 1, Name: "big.png"},
		},
	})
	if err != nil {
		t.Fatalf("uploadMedia photo: %v", err)
	}
	photo := upRes.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
	hasStripped := false
	hasY := false
	for _, sz := range photo.Sizes {
		if ps, ok := sz.(*tg.PhotoStrippedSize); ok && ps.Type == "i" && len(ps.Bytes) > 3 {
			hasStripped = true
		}
		if ps, ok := sz.(*tg.PhotoSize); ok && ps.Type == "y" {
			hasY = true
		}
	}
	if !hasStripped || !hasY {
		t.Fatalf("expected PhotoStrippedSize('i') and full 'y' for 1600x1200 photo, got sizes=%+v", photo.Sizes)
	}
	// Download ThumbSize="m" -> must return _m.jpg (smaller than original 1600x1200 PNG)
	dlM, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: "m"},
		Limit:    512 * 1024,
	})
	if err != nil {
		t.Fatalf("download m thumb failed: %v", err)
	}
	if _, ok := dlM.(*tg.UploadFile).Type.(*tg.StorageFileJpeg); !ok {
		t.Fatalf("expected JPEG for ThumbSize=m, got %T", dlM.(*tg.UploadFile).Type)
	}

	// 2. Missing video thumb returns 404 THUMB_NOT_FOUND (NEVER falls through to raw MP4 bytes!) & missing DB row returns FILE_ID_INVALID
	vidPath := filepath.Join(gw.mediaDirPath(), "m_mt_vid.mp4")
	_ = os.WriteFile(vidPath, []byte("mp4-bytes-do-not-serve-as-thumb"), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "m_mt_vid", UploaderUID: u1.UID, Kind: "video", FileName: "v.mp4", MimeType: "video/mp4", SizeBytes: 31, StorageKey: "m_mt_vid.mp4",
	})
	vidDocID := gw.idMap.FileID("m_mt_vid")
	if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: vidDocID, AccessHash: gw.idMap.AccessHash("doc", vidDocID), ThumbSize: "m"},
		Limit:    512 * 1024,
	}); !tgerr.Is(err, "THUMB_NOT_FOUND") {
		t.Fatalf("expected 404 THUMB_NOT_FOUND for missing video thumb, got %v", err)
	}
	ghostDocID := gw.idMap.FileID("m_ghost_missing")
	if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: ghostDocID, AccessHash: gw.idMap.AccessHash("doc", ghostDocID)},
		Limit:    512 * 1024,
	}); !tgerr.Is(err, "FILE_ID_INVALID") {
		t.Fatalf("expected 404 FILE_ID_INVALID for missing DB row, got %v", err)
	}

	// 3. ChannelsEditBanned kick persists ban list & blocks rejoin via ChannelsJoinChannel!
	grp := &models.Group{
		GroupID: "g_r9_ban", Name: "BanTest", OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID},
		PublicUsername: "ban_test_grp",
	}
	_ = st.CreateGroup(ctx, grp)
	grpTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	inCh := &tg.InputChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned kick failed: %v", err)
	}
	if !st.IsGroupBanned(ctx, grp.GroupID, u2.UID) {
		t.Fatalf("expected u2 persisted in group ban list after MTProto kick")
	}
	if _, err := callRPC(t, gw, s2, &tg.ChannelsJoinChannelRequest{Channel: inCh}); !tgerr.Is(err, "USER_BANNED_IN_CHANNEL") {
		t.Fatalf("expected kicked user blocked from rejoining with USER_BANNED_IN_CHANNEL, got %v", err)
	}

	// 4. Forwarding recalled messages is blocked & editing recalled message is blocked (under keep_with_notice mode)
	sysR9, _ := st.GetSettings(ctx)
	sysR9.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	_ = st.UpdateSettings(ctx, sysR9)
	dmPeer := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	sentRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{Peer: dmPeer, Message: "will recall", RandomID: 778899})
	if err != nil {
		t.Fatalf("send DM: %v", err)
	}
	var sentTGID int
	for _, u := range sentRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			sentTGID = nm.Message.(*tg.Message).ID
		}
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteMessagesRequest{Revoke: true, ID: []int{sentTGID}}); err != nil {
		t.Fatalf("delete revoke=true: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: dmPeer, ToPeer: &tg.InputPeerSelf{}, ID: []int{sentTGID}, RandomID: []int64{112233},
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("expected forwarding recalled message blocked with MESSAGE_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditMessageRequest{
		Peer: dmPeer, ID: sentTGID, Message: "edited after recall", Flags: 1 << 11,
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("expected editing recalled message blocked with MESSAGE_ID_INVALID, got %v", err)
	}

	// 5. v4.6.6 P1-2: MessagesGetHistory never returns 403 on AllowStrangerDM=false (prevents Android white-screen spinner),
	// while MessagesSendMessage still strictly enforces AllowStrangerDM=false for strangers.
	stranger := &models.User{UID: "u_r9_stranger", Username: "r9_stranger", Nickname: "Stranger", Role: models.RoleMember, Status: "active"}
	_ = st.CreateUser(ctx, stranger)
	strangerTGID := gw.idMap.UserID(ctx, st, stranger.UID)
	strangerPeer := &tg.InputPeerUser{UserID: strangerTGID, AccessHash: gw.idMap.AccessHash("user", strangerTGID)}
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowStrangerDM = false
	_ = st.UpdateSettings(ctx, sys)
	if _, err := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{
		Peer: strangerPeer, Limit: 10,
	}); err != nil {
		t.Fatalf("v4.6.6 P1-2: MessagesGetHistory to stranger must not error, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: strangerPeer, Message: "hi stranger", RandomID: 998877,
	}); !tgerr.Is(err, "PEER_STRANGER_DM_DISABLED") {
		t.Fatalf("expected PEER_STRANGER_DM_DISABLED on MessagesSendMessage to stranger, got %v", err)
	}
}

func TestRound9MTProtoProxyV2RoutesMergeMTProtoWSSVoiceCallsAndFullscreenMiniApp(t *testing.T) {
	// 1. PROXY Protocol v2 integration test over net.Pipe with trustedProxyFn
	var v2 bytes.Buffer
	v2.Write(proxyProtoV2Sig[:])
	v2.WriteByte(0x21) // ver 2, PROXY
	v2.WriteByte(0x11) // AF_INET + STREAM
	_ = binary.Write(&v2, binary.BigEndian, uint16(12))
	v2.Write(net.ParseIP("198.51.100.42").To4()) // src
	v2.Write(net.ParseIP("10.88.0.1").To4())     // dst
	_ = binary.Write(&v2, binary.BigEndian, uint16(54321))
	_ = binary.Write(&v2, binary.BigEndian, uint16(18802))
	v2.Write(codec.IntermediateClientStart[:])

	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()
	go func() {
		_, _ = clientPipe.Write(v2.Bytes())
	}()
	mc, protoName, err := acceptMTProtoConnWithOptions(serverPipe, acceptOptions{
		handshakeTimeout: 2 * time.Second,
		trustedProxyFn:   func(net.Addr) bool { return true },
	})
	if err != nil || protoName != "intermediate" || mc.RemoteAddr().String() != "198.51.100.42:54321" {
		t.Fatalf("PROXY v2 acceptMTProtoConnWithOptions failed: proto=%q addr=%v err=%v", protoName, mc, err)
	}

	// 2. Gateway + Signed Routes hot-reload -> merged into help.getConfig DCOptions
	gw, st, apiSrv, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	kp, _ := routesign.GenerateKeyPair()
	manifest, _ := routesign.Sign(routesign.RoutePayload{
		Version:   3,
		ClusterID: "fdb-test",
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		Endpoints: []routesign.Endpoint{{
			ID: "edge-mt-1", MTProtoHost: "203.0.113.50", MTProtoPort: 18802, Priority: 1,
		}},
	}, kp.PrivateKeyB64)
	routeFile := filepath.Join(t.TempDir(), "signed_routes.json")
	rawM, _ := json.Marshal(manifest)
	_ = os.WriteFile(routeFile, rawM, 0o644)
	gw.cfg.SignedRoutesFile = routeFile
	gw.cfg.RouteSignPublicKey = kp.PublicKeyB64
	gw.loadSignedRoutesFile()

	admin, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
	u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
	sAdmin := newTestLiveSession(admin.UID, 9301, 9401)
	sMem := newTestLiveSession(u1.UID, 9302, 9402)

	cfgRes, err := callRPC(t, gw, sAdmin, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetConfig: %v", err)
	}
	foundEdgeDC := false
	for _, opt := range cfgRes.(*tg.Config).DCOptions {
		if opt.IPAddress == "203.0.113.50" && opt.Port == 18802 {
			foundEdgeDC = true
		}
	}
	if !foundEdgeDC {
		t.Fatalf("expected signed route MTProto endpoint merged into help.getConfig DCOptions")
	}

	// 3. MTProto-over-WSS (/mtproto-ws) real Obfuscated2 client handshake + help.getConfig!
	apiSrv.SetMTProtoWSHandler(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		netConn := websocket.NetConn(ctx, c, websocket.MessageBinary)
		gw.HandleRawConn(ctx, netConn)
	})
	httpTS := httptest.NewServer(apiSrv.Handler())
	defer httpTS.Close()
	mtWSURL := "ws" + strings.TrimPrefix(httpTS.URL, "http") + "/mtproto-ws"

	wsCtx, wsCancel := context.WithTimeout(ctx, 10*time.Second)
	defer wsCancel()
	wsClient := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
		DC:         1,
		DCList:     dcs.List{Options: []tg.DCOption{{ID: 1, IPAddress: host, Port: port}}},
		PublicKeys: []telegram.PublicKey{{RSA: &privKey.PublicKey}},
		Resolver:   wsMTProtoResolver{wsURL: mtWSURL, connCtx: wsCtx},
	})
	if err := wsClient.Run(wsCtx, func(ctx context.Context) error {
		c, err := wsClient.API().HelpGetConfig(ctx)
		if err != nil {
			return err
		}
		if c.ThisDC != 1 {
			t.Fatalf("unexpected ThisDC over /mtproto-ws: %d", c.ThisDC)
		}
		return nil
	}); err != nil {
		t.Fatalf("MTProto-over-WSS (/mtproto-ws) handshake failed: %v", err)
	}

	// 4. Full MTProto phone.* + Web Bridge E2E Voice Call flow
	gw.cfg.TURNHost = "turn.example.invalid"
	gw.cfg.TURNPort = 3478
	gw.cfg.TURNSecret = "mtproto-turn-secret"
	dhRes, err := callRPC(t, gw, sAdmin, &tg.MessagesGetDhConfigRequest{Version: 0, RandomLength: 256})
	if err != nil {
		t.Fatalf("MessagesGetDhConfig: %v", err)
	}
	dh := dhRes.(*tg.MessagesDhConfig)
	if dh.G != 3 || !bytes.Equal(dh.P, api.StandardDHPrime2048()) || len(dh.Random) != 256 {
		t.Fatalf("unexpected DH config: g=%d len(p)=%d len(rand)=%d", dh.G, len(dh.P), len(dh.Random))
	}

	// Member blocked under default admin_to_member
	adminTGID := gw.idMap.UserID(ctx, st, admin.UID)
	if _, err := callRPC(t, gw, sMem, &tg.PhoneRequestCallRequest{
		UserID: &tg.InputUser{UserID: adminTGID, AccessHash: gw.idMap.AccessHash("user", adminTGID)},
		GAHash: make([]byte, 32),
	}); !tgerr.Is(err, "USER_PRIVACY_RESTRICTED") {
		t.Fatalf("expected member voice call blocked under admin_to_member, got %v", err)
	}

	// Web Admin starts call via MTProtoCallBridge -> Native Member accepts -> Admin confirms -> signaling -> discard(missed)!
	testGA := make([]byte, 256)
	testGAHash := sha256.Sum256(testGA)
	callDTO, err := gw.RequestCall(ctx, admin.UID, admin.Role, u1.UID, testGAHash[:], false)
	if err != nil || callDTO.CallID == 0 {
		t.Fatalf("Web Bridge RequestCall failed: %v", err)
	}
	inCall := tg.InputPhoneCall{ID: callDTO.CallID, AccessHash: callDTO.AccessHash}
	if _, err := callRPC(t, gw, sMem, &tg.PhoneReceivedCallRequest{Peer: inCall}); err != nil {
		t.Fatalf("PhoneReceivedCall: %v", err)
	}
	if _, err := callRPC(t, gw, sMem, &tg.PhoneAcceptCallRequest{
		Peer:     inCall,
		GB:       make([]byte, 256),
		Protocol: defaultPhoneCallProtocol(),
	}); err != nil {
		t.Fatalf("PhoneAcceptCall: %v", err)
	}
	confDTO, err := gw.ConfirmCall(ctx, admin.UID, callDTO.CallID, testGA, 123456789)
	if err != nil || confDTO.State != "active" || len(confDTO.Connections) == 0 {
		t.Fatalf("ConfirmCall failed: err=%v dto=%+v", err, confDTO)
	}
	if _, err := callRPC(t, gw, sMem, &tg.PhoneSendSignalingDataRequest{Peer: inCall, Data: []byte("sdp-answer")}); err != nil {
		t.Fatalf("PhoneSendSignalingData: %v", err)
	}
	if _, err := callRPC(t, gw, sAdmin, &tg.PhoneDiscardCallRequest{
		Peer: inCall, Duration: 0, Reason: &tg.PhoneCallDiscardReasonMissed{},
	}); err != nil {
		t.Fatalf("PhoneDiscardCall: %v", err)
	}

	// 5. Round 21: MiniApp WebViewResultURL honors open_mode (inline_webview default -> non-fullscreen;
	// explicit fullscreen_webview / fullscreen -> Fullscreen=true && Fullsize=true) & fdb_miniapp_routes exposes open_mode.
	app := &models.MiniApp{
		Slug: "r9_mode_app", BotUsername: "r9_fs_bot", Title: "模式切换应用", ShortName: "fsapp",
		URL: "https://mini.example.invalid/app", Enabled: true,
	}
	if err := st.CreateMiniApp(ctx, app); err != nil || app.ID == 0 {
		t.Fatalf("create mini app: err=%v id=%d", err, app.ID)
	}
	if app.OpenMode != "inline_webview" {
		t.Fatalf("expected omitted OpenMode to normalize to inline_webview, got %q", app.OpenMode)
	}
	botTGID := miniAppBotID(app.ID)
	botInput := &tg.InputUser{UserID: botTGID, AccessHash: gw.idMap.AccessHash("user", botTGID)}

	assertWebViewFullscreen := func(want bool, label string) {
		t.Helper()
		sRes, err := callRPC(t, gw, sAdmin, &tg.MessagesRequestSimpleWebViewRequest{Bot: botInput, URL: app.URL})
		if err != nil {
			t.Fatalf("%s RequestSimpleWebView: %v", label, err)
		}
		if got := sRes.(*tg.WebViewResultURL); got.Fullscreen != want || got.Fullsize != want {
			t.Fatalf("%s RequestSimpleWebView: expected Fullscreen=%v Fullsize=%v, got %+v", label, want, want, got)
		}
		wRes, err := callRPC(t, gw, sAdmin, &tg.MessagesRequestWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botInput, URL: app.URL})
		if err != nil {
			t.Fatalf("%s RequestWebView: %v", label, err)
		}
		if got := wRes.(*tg.WebViewResultURL); got.Fullscreen != want || got.Fullsize != want {
			t.Fatalf("%s RequestWebView: expected Fullscreen=%v Fullsize=%v, got %+v", label, want, want, got)
		}
		mRes, err := callRPC(t, gw, sAdmin, &tg.MessagesRequestMainWebViewRequest{Peer: &tg.InputPeerSelf{}, Bot: botInput})
		if err != nil {
			t.Fatalf("%s RequestMainWebView: %v", label, err)
		}
		if got := mRes.(*tg.WebViewResultURL); got.Fullscreen != want || got.Fullsize != want {
			t.Fatalf("%s RequestMainWebView: expected Fullscreen=%v Fullsize=%v, got %+v", label, want, want, got)
		}
	}

	assertWebViewFullscreen(false, "inline_webview default")

	for _, fsMode := range []string{"fullscreen_webview", "fullscreen"} {
		app.OpenMode = fsMode
		if _, err := st.UpdateMiniApp(ctx, app); err != nil {
			t.Fatalf("UpdateMiniApp(%s): %v", fsMode, err)
		}
		assertWebViewFullscreen(true, fsMode)
	}

	// Verify help.getAppConfig fdb_miniapp_routes exposes open_mode for both seeded xwl1287 & custom app
	appCfgRes, err := callRPC(t, gw, sAdmin, &tg.HelpGetAppConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetAppConfig: %v", err)
	}
	var routesObj *tg.JSONObject
	for _, kv := range appCfgRes.(*tg.HelpAppConfig).Config.(*tg.JSONObject).Value {
		if kv.Key == "fdb_miniapp_routes" {
			routesObj, _ = kv.Value.(*tg.JSONObject)
			break
		}
	}
	if routesObj == nil {
		t.Fatalf("expected fdb_miniapp_routes in help.getAppConfig")
	}
	openModesByBot := map[string]string{}
	for _, entry := range routesObj.Value {
		sub, ok := entry.Value.(*tg.JSONObject)
		if !ok {
			continue
		}
		var bUser, oMode string
		for _, f := range sub.Value {
			if f.Key == "bot_username" {
				if s, ok := f.Value.(*tg.JSONString); ok {
					bUser = s.Value
				}
			}
			if f.Key == "open_mode" {
				if s, ok := f.Value.(*tg.JSONString); ok {
					oMode = s.Value
				}
			}
		}
		if bUser != "" {
			openModesByBot[bUser] = oMode
		}
	}
	if openModesByBot["xwl1287_app_bot"] != "inline_webview" {
		t.Fatalf("expected fdb_miniapp_routes xwl1287_app_bot open_mode=inline_webview, got %q (all=%+v)", openModesByBot["xwl1287_app_bot"], openModesByBot)
	}
	if openModesByBot["r9_fs_bot"] != "fullscreen" {
		t.Fatalf("expected fdb_miniapp_routes r9_fs_bot open_mode=fullscreen, got %q (all=%+v)", openModesByBot["r9_fs_bot"], openModesByBot)
	}
}

type wsMTProtoResolver struct {
	wsURL   string
	connCtx context.Context
}

func (r wsMTProtoResolver) Primary(dialCtx context.Context, dc int, _ dcs.List) (transport.Conn, error) {
	c, _, err := websocket.Dial(dialCtx, r.wsURL, nil)
	if err != nil {
		return nil, err
	}
	raw := websocket.NetConn(r.connCtx, c, websocket.MessageBinary)
	o := obfuscated2.NewObfuscated2(rand.Reader, raw)
	if err := o.Handshake(codec.PaddedIntermediateClientStart, dc, mtproxy.Secret{}); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return newMTConn(raw, o, o, &codec.PaddedIntermediate{}), nil
}

func (r wsMTProtoResolver) MediaOnly(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.Primary(ctx, dc, list)
}

func (r wsMTProtoResolver) CDN(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.Primary(ctx, dc, list)
}

// Ensure bin.Buffer import isn't unused if adjusted later
var _ = (*bin.Buffer)(nil)
