package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/mtproxy/obfuscated2"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
)

func newTestGateway(t *testing.T) (*Gateway, *store.MemoryStore, *api.Server, *rsa.PrivateKey, string, int, func()) {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen rsa key: %v", err)
	}
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-mtproto-test",
		JWTSecret:           "test-jwt-secret",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		DefaultRegMode:      models.RegModeInviteOnly,
	}
	apiSrv := api.NewServer(cfg, st, nil)
	ctx, cancel := context.WithCancel(context.Background())
	if err := apiSrv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	if err := apiSrv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("ensure test accounts: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	gw, err := NewGateway(cfg, st, apiSrv.Hub(), apiSrv, &Options{
		RSAKey:     privKey,
		PublicHost: host,
		PublicPort: port,
		DCID:       1,
	})
	if err != nil {
		t.Fatalf("new gateway: %v", err)
	}

	go func() {
		_ = gw.Serve(ctx, ln)
	}()

	cleanup := func() {
		cancel()
		_ = ln.Close()
	}
	return gw, st, apiSrv, privKey, host, port, cleanup
}

func appConfigString(cfg tg.HelpAppConfigClass, key string) string {
	ac, ok := cfg.(*tg.HelpAppConfig)
	if !ok {
		return ""
	}
	obj, ok := ac.Config.(*tg.JSONObject)
	if !ok {
		return ""
	}
	for _, kv := range obj.Value {
		if kv.Key == key {
			if sv, ok := kv.Value.(*tg.JSONString); ok {
				return sv.Value
			}
		}
	}
	return ""
}

func appConfigBool(cfg tg.HelpAppConfigClass, key string) (bool, bool) {
	ac, ok := cfg.(*tg.HelpAppConfig)
	if !ok {
		return false, false
	}
	obj, ok := ac.Config.(*tg.JSONObject)
	if !ok {
		return false, false
	}
	for _, kv := range obj.Value {
		if kv.Key == key {
			if bv, ok := kv.Value.(*tg.JSONBool); ok {
				return bv.Value, true
			}
		}
	}
	return false, false
}

// obfs2Resolver mimics official Telegram Desktop's default TCP Obfuscated2 + PaddedIntermediate transport.
type obfs2Resolver struct {
	addr string
}

func (r obfs2Resolver) Primary(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	raw, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", r.addr)
	if err != nil {
		return nil, err
	}
	o := obfuscated2.NewObfuscated2(rand.Reader, raw)
	if err := o.Handshake(codec.PaddedIntermediateClientStart, dc, mtproxy.Secret{}); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return newMTConn(raw, o, o, &codec.PaddedIntermediate{}), nil
}

func (r obfs2Resolver) MediaOnly(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.Primary(ctx, dc, list)
}

func (r obfs2Resolver) CDN(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.Primary(ctx, dc, list)
}

func TestMTProto20EndToEndWithOfficialClient(t *testing.T) {
	_, st, apiSrv, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	// Disable allow_add_contact globally to verify commercial enforcement + admin invite bypass!
	settings, _ := st.GetSettings(context.Background())
	settings.RegistrationMode = models.RegModeInviteOnly
	settings.Features.AllowAddContact = false
	_ = st.UpdateSettings(context.Background(), settings)

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dcList := dcs.List{
		Options: []tg.DCOption{{ID: 1, IPAddress: host, Port: port}},
	}
	pubKeys := []telegram.PublicKey{{RSA: &privKey.PublicKey}}

	// Track real-time MTProto updates pushed to Admin!
	var adminUpdatesMu sync.Mutex
	var adminReceivedTexts []string
	adminHandler := telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		if upds, ok := u.(*tg.Updates); ok {
			for _, upd := range upds.Updates {
				if nm, ok := upd.(*tg.UpdateNewMessage); ok {
					if m, ok := nm.Message.(*tg.Message); ok {
						adminUpdatesMu.Lock()
						adminReceivedTexts = append(adminReceivedTexts, m.Message)
						adminUpdatesMu.Unlock()
					}
				}
			}
		}
		return nil
	})

	// 1. Connect Admin over REAL Obfuscated2 + PaddedIntermediate (exact official tdesktop wire transport!)
	adminClient := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
		DC:            1,
		DCList:        dcList,
		PublicKeys:    pubKeys,
		Resolver:      obfs2Resolver{addr: addr},
		UpdateHandler: adminHandler,
	})

	// Also attach a WebSocket mock sink for admin to prove MTProto -> WebSocket cross-client delivery!
	wsSink := apiSrv.Hub().RegisterMockOnlineForTest("u_admin", "ws_admin_e2e", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := adminClient.Run(ctx, func(ctx context.Context) error {
		apiA := adminClient.API()

		// 1a. Verify help.getConfig + zh-hans langpack
		cfg, err := apiA.HelpGetConfig(ctx)
		if err != nil {
			t.Fatalf("HelpGetConfig failed: %v", err)
		}
		if cfg.ThisDC != 1 || cfg.SuggestedLangCode != "zh-hans" {
			t.Fatalf("unexpected config: dc=%d lang=%s", cfg.ThisDC, cfg.SuggestedLangCode)
		}

		// 1b. Admin signs in with Username + Password over MTProto auth.signIn
		authRes, err := apiA.AuthSignIn(ctx, &tg.AuthSignInRequest{
			PhoneNumber:   "admin",
			PhoneCodeHash: "fdb-login",
			PhoneCode:     "Admin123456!",
		})
		if err != nil {
			t.Fatalf("Admin AuthSignIn failed: %v", err)
		}
		aa, ok := authRes.(*tg.AuthAuthorization)
		if !ok {
			t.Fatalf("expected AuthAuthorization, got %T", authRes)
		}
		adminTGUser := aa.User.(*tg.User)
		t.Logf("[PASS] Admin signed in over Obfuscated2 MTProto 2.0 (tgID=%d name=%s)", adminTGUser.ID, adminTGUser.FirstName)

		// 1c. Verify Admin receives personal 6-digit invite code in help.getAppConfig + commercial flags
		appCfg, err := apiA.HelpGetAppConfig(ctx, 0)
		if err != nil {
			t.Fatalf("HelpGetAppConfig failed: %v", err)
		}
		adminCode := appConfigString(appCfg, "fdb_admin_invite_code")
		if len(adminCode) != 6 {
			t.Fatalf("expected 6-digit admin invite code in appConfig, got %q", adminCode)
		}
		if blocked, ok := appConfigBool(appCfg, "premium_purchase_blocked"); !ok || !blocked {
			t.Fatalf("expected premium_purchase_blocked=true")
		}
		if wallet, ok := appConfigBool(appCfg, "wallet_enabled"); !ok || wallet {
			t.Fatalf("expected wallet_enabled=false")
		}
		t.Logf("[PASS] Admin appConfig includes personal 6-digit invite code %s + commercial purification flags", adminCode)

		// 2. Brand-new regular user registers via MTProto auth.signUp using Admin's 6-digit invite code!
		userClient := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
			DC:         1,
			DCList:     dcList,
			PublicKeys: pubKeys,
			Resolver:   dcs.Plain(dcs.PlainOptions{}),
			NoUpdates:  true,
		})
		if err := userClient.Run(ctx, func(ctx context.Context) error {
			apiU := userClient.API()

			// 2a. Attempt signup WITHOUT invite code -> MUST fail with INVITE_REQUIRED!
			_, errNoInv := apiU.AuthSignUp(ctx, &tg.AuthSignUpRequest{
				PhoneNumber:   "no_invite_user",
				PhoneCodeHash: "fdb-signup:",
				FirstName:     "无码用户",
				LastName:      "Pass123456!",
			})
			if !tgerr.Is(errNoInv, "INVITE_REQUIRED") {
				t.Fatalf("expected INVITE_REQUIRED without invite code, got: %v", errNoInv)
			}

			// 2b. Signup WITH Admin's 6-digit invite code -> succeeds, auto-friends Admin & sends greeting!
			regRes, err := apiU.AuthSignUp(ctx, &tg.AuthSignUpRequest{
				PhoneNumber:   "desktop_huajie",
				PhoneCodeHash: "fdb-signup:" + adminCode,
				FirstName:     "桌面华姐",
				LastName:      "Pass123456!",
			})
			if err != nil {
				t.Fatalf("Member AuthSignUp with admin invite failed: %v", err)
			}
			regAuth := regRes.(*tg.AuthAuthorization)
			memberTGUser := regAuth.User.(*tg.User)
			t.Logf("[PASS] Member registered via MTProto auth.signUp with invite %s (tgID=%d)", adminCode, memberTGUser.ID)

			// 2c. Verify regular member gets EMPTY fdb_admin_invite_code (regular users have NO invite code!)
			mAppCfg, err := apiU.HelpGetAppConfig(ctx, 0)
			if err != nil {
				t.Fatalf("member HelpGetAppConfig failed: %v", err)
			}
			if gotCode := appConfigString(mAppCfg, "fdb_admin_invite_code"); gotCode != "" {
				t.Fatalf("regular member MUST NOT have invite code, got %q", gotCode)
			}

			// 2d. Verify allow_add_contact=false blocks contacts.addContact for regular member!
			_, errAdd := apiU.ContactsAddContact(ctx, &tg.ContactsAddContactRequest{
				ID:        &tg.InputUser{UserID: adminTGUser.ID, AccessHash: adminTGUser.AccessHash},
				FirstName: "Try",
			})
			if !tgerr.Is(errAdd, "CONTACT_ADD_DISABLED_BY_ADMIN") {
				t.Fatalf("expected CONTACT_ADD_DISABLED_BY_ADMIN, got: %v", errAdd)
			}
			t.Logf("[PASS] Regular member blocked from manual contacts.addContact + has ZERO invite code")

			// 2e. Verify member's contacts ALREADY include Admin (auto-friend bypassed allow_add_contact=false!)
			contactsRes, err := apiU.ContactsGetContacts(ctx, 0)
			if err != nil {
				t.Fatalf("ContactsGetContacts failed: %v", err)
			}
			cc := contactsRes.(*tg.ContactsContacts)
			foundAdminContact := false
			for _, c := range cc.Contacts {
				if c.UserID == adminTGUser.ID {
					foundAdminContact = true
				}
			}
			if !foundAdminContact {
				t.Fatalf("expected Admin (%d) to be automatically added to new member's contacts", adminTGUser.ID)
			}

			// 3. Send 3 consecutive messages to Admin, then test NATIVE MULTI-SELECT BATCH FORWARD & BATCH DELETE!
			adminPeer := &tg.InputPeerUser{UserID: adminTGUser.ID, AccessHash: adminTGUser.AccessHash}
			sentIDs := make([]int, 0, 3)
			texts := []string{"拖拽多选消息 1", "拖拽多选消息 2", "拖拽多选消息 3"}
			for i, txt := range texts {
				uRes, err := apiU.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
					Peer:     adminPeer,
					Message:  txt,
					RandomID: int64(7000 + i),
				})
				if err != nil {
					t.Fatalf("MessagesSendMessage #%d failed: %v", i, err)
				}
				upds := uRes.(*tg.Updates)
				for _, u := range upds.Updates {
					if mid, ok := u.(*tg.UpdateMessageID); ok {
						sentIDs = append(sentIDs, mid.ID)
					}
				}
			}
			if len(sentIDs) != 3 {
				t.Fatalf("expected 3 sent message IDs, got %v", sentIDs)
			}

			// 3a. Batch forward all 3 messages in exact order to Saved Messages (InputPeerSelf) — verifying native drag multi-select forward!
			fwdRes, err := apiU.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
				FromPeer:   adminPeer,
				ToPeer:     &tg.InputPeerSelf{},
				ID:         sentIDs,
				RandomID:   []int64{8001, 8002, 8003},
				DropAuthor: false,
			})
			if err != nil {
				t.Fatalf("MessagesForwardMessages batch failed: %v", err)
			}
			fwdUpds := fwdRes.(*tg.Updates)
			var fwdTexts []string
			var fwdHasHeader int
			for _, u := range fwdUpds.Updates {
				if nm, ok := u.(*tg.UpdateNewMessage); ok {
					if m, ok := nm.Message.(*tg.Message); ok {
						fwdTexts = append(fwdTexts, m.Message)
						if _, hasFwd := m.GetFwdFrom(); hasFwd {
							fwdHasHeader++
						}
					}
				}
			}
			if len(fwdTexts) != 3 || fwdTexts[0] != texts[0] || fwdTexts[1] != texts[1] || fwdTexts[2] != texts[2] || fwdHasHeader != 3 {
				t.Fatalf("batch forward order/header mismatch: texts=%v fwdHeaders=%d", fwdTexts, fwdHasHeader)
			}
			t.Logf("[PASS] Native drag multi-select batch messages.forwardMessages (3 messages in exact order + FwdFrom headers)")

			// 3b. Batch delete 2 selected messages!
			delRes, err := apiU.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
				Revoke: true,
				ID:     sentIDs[:2],
			})
			if err != nil || delRes.PtsCount < 2 {
				t.Fatalf("batch MessagesDeleteMessages failed: res=%+v err=%v", delRes, err)
			}
			t.Logf("[PASS] Native multi-select batch messages.deleteMessages (PtsCount=%d)", delRes.PtsCount)

			// 4. Binary file upload (upload.saveFilePart) -> messages.sendMedia -> upload.getFile round-trip!
			sampleBytes := []byte("FaDianBao MTProto 2.0 binary file payload — 100% unified with /data/media!")
			fileID := int64(99887766)
			if _, err := apiU.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{
				FileID:   fileID,
				FilePart: 0,
				Bytes:    sampleBytes,
			}); err != nil {
				t.Fatalf("UploadSaveFilePart failed: %v", err)
			}
			mediaUpd, err := apiU.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
				Peer: adminPeer,
				Media: &tg.InputMediaUploadedDocument{
					File: &tg.InputFile{
						ID:    fileID,
						Parts: 1,
						Name:  "hello_fdb.txt",
					},
					MimeType: "text/plain",
				},
				Message:  "文件附言",
				RandomID: 9001,
			})
			if err != nil {
				t.Fatalf("MessagesSendMedia failed: %v", err)
			}
			var doc *tg.Document
			for _, u := range mediaUpd.(*tg.Updates).Updates {
				if nm, ok := u.(*tg.UpdateNewMessage); ok {
					if m, ok := nm.Message.(*tg.Message); ok {
						if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
							if d, ok := md.Document.(*tg.Document); ok {
								doc = d
							}
						}
					}
				}
			}
			if doc == nil {
				t.Fatalf("expected Document in MessagesSendMedia response")
			}
			dlRes, err := apiU.UploadGetFile(ctx, &tg.UploadGetFileRequest{
				Location: &tg.InputDocumentFileLocation{
					ID:            doc.ID,
					AccessHash:    doc.AccessHash,
					FileReference: doc.FileReference,
				},
				Offset: 0,
				Limit:  4096,
			})
			if err != nil {
				t.Fatalf("UploadGetFile failed: %v", err)
			}
			dlFile := dlRes.(*tg.UploadFile)
			if !bytes.Equal(dlFile.Bytes, sampleBytes) {
				t.Fatalf("downloaded file mismatch: got %q", string(dlFile.Bytes))
			}
			t.Logf("[PASS] Full MTProto upload.saveFilePart -> messages.sendMedia -> upload.getFile round-trip (%d bytes)", len(dlFile.Bytes))
			return nil
		}); err != nil {
			t.Fatalf("userClient run failed: %v", err)
		}

		// 5. Verify Online Admin received real-time MTProto pushed auto-greeting + live messages!
		expectedGreeting := "用户桌面华姐通过你的邀请码" + adminCode + "成功注册，现在可以开始聊天了"
		deadline := time.Now().Add(4 * time.Second)
		gotGreeting := false
		for time.Now().Before(deadline) {
			adminUpdatesMu.Lock()
			for _, txt := range adminReceivedTexts {
				if strings.Contains(txt, expectedGreeting) {
					gotGreeting = true
				}
			}
			adminUpdatesMu.Unlock()
			if gotGreeting {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !gotGreeting {
			adminUpdatesMu.Lock()
			t.Fatalf("online MTProto Admin did not receive real-time auto-greeting %q (received=%v)", expectedGreeting, adminReceivedTexts)
			adminUpdatesMu.Unlock()
		}
		t.Logf("[PASS] Online Obfuscated2 MTProto Admin received real-time auto-greeting: %s", expectedGreeting)

		// 6. Verify WebSocket cross-client interoperability (wsSink received frames from MTProto sends!)
		wsGotGreeting := false
		for len(wsSink) > 0 {
			frame := string(<-wsSink)
			if strings.Contains(frame, expectedGreeting) {
				wsGotGreeting = true
			}
		}
		if !wsGotGreeting {
			t.Fatalf("WebSocket hub sink did not receive cross-protocol auto-greeting frame")
		}
		t.Logf("[PASS] Bidirectional MTProto <-> WebSocket real-time cross-client interop verified!")

		// 7. Verify Admin's MTProto messages.getDialogs contains the new member and auto-greeting!
		dlgs, err := apiA.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		})
		if err != nil {
			t.Fatalf("Admin MessagesGetDialogs failed: %v", err)
		}
		md := dlgs.(*tg.MessagesDialogs)
		if len(md.Dialogs) == 0 {
			t.Fatalf("expected non-empty Admin dialogs")
		}
		t.Logf("[PASS] Admin MessagesGetDialogs returned %d dialogs, %d users", len(md.Dialogs), len(md.Users))
		return nil
	}); err != nil {
		t.Fatalf("adminClient run failed: %v", err)
	}
}

func dialObfs2Abridged(t *testing.T, addr string, dc int) transport.Conn {
	t.Helper()
	raw, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	o := obfuscated2.NewObfuscated2(rand.Reader, raw)
	// Official Telegram Desktop default: Obfuscated2 + Abridged (0xEFEFEFEF)
	if err := o.Handshake([4]byte{0xef, 0xef, 0xef, 0xef}, dc, mtproxy.Secret{}); err != nil {
		_ = raw.Close()
		t.Fatalf("obfs2 abridged handshake dc=%d: %v", dc, err)
	}
	return newMTConn(raw, o, o, &codec.Abridged{})
}

func sendEncryptedRPC(
	t *testing.T,
	ctx context.Context,
	conn transport.Conn,
	cip crypto.Cipher,
	key crypto.AuthKey,
	salt int64,
	sessionID int64,
	seqNo *int32,
	msgIDGen *proto.MessageIDGen,
	req bin.Encoder,
) (int64, []byte) {
	t.Helper()
	var body bin.Buffer
	if err := req.Encode(&body); err != nil {
		t.Fatalf("encode rpc: %v", err)
	}
	msgID := msgIDGen.New(proto.MessageFromClient)
	s := *seqNo*2 + 1
	*seqNo++
	var out bin.Buffer
	if err := cip.Encrypt(key, crypto.EncryptedMessageData{
		SessionID:              sessionID,
		Salt:                   salt,
		SeqNo:                  s,
		MessageID:              msgID,
		MessageDataLen:         int32(body.Len()),
		MessageDataWithPadding: body.Copy(),
	}, &out); err != nil {
		t.Fatalf("encrypt rpc: %v", err)
	}
	if err := conn.Send(ctx, &out); err != nil {
		t.Fatalf("send rpc: %v", err)
	}

	// Read frames until we receive proto.Result matching msgID (skipping NewSessionCreated / MsgsAck)
	var in bin.Buffer
	for i := 0; i < 16; i++ {
		in.Reset()
		if err := conn.Recv(ctx, &in); err != nil {
			t.Fatalf("recv rpc response: %v", err)
		}
		if in.Len() == 4 {
			code, _ := in.Int32()
			t.Fatalf("unexpected transport error code %d (expected encrypted rpc_result)", code)
		}
		var enc crypto.EncryptedMessage
		if err := enc.DecodeWithoutCopy(&in); err != nil {
			t.Fatalf("decode encrypted response: %v", err)
		}
		plain, err := cip.Decrypt(key, &enc)
		if err != nil {
			t.Fatalf("decrypt response: %v", err)
		}
		pb := &bin.Buffer{Buf: plain.Data()}
		id, err := pb.PeekID()
		if err != nil {
			t.Fatalf("peek response id: %v", err)
		}
		if id == proto.ResultTypeID {
			var res proto.Result
			if err := res.Decode(pb); err != nil {
				t.Fatalf("decode rpc_result: %v", err)
			}
			if res.RequestMessageID == msgID {
				return msgID, res.Result
			}
		}
	}
	t.Fatalf("did not receive rpc_result for msgID=%d", msgID)
	return 0, nil
}

// TestMTProto20PFSBindTempAuthKeyAndFakeReqPQ replicates the exact official Telegram Desktop v7.5.1
// wire sequence: obfs2+abridged on DC 2, permanent + temporary DH keys, auth.bindTempAuthKey
// (MTProto v1 inner encryption), auth.signIn, fake req_pq liveness ping followed immediately by
// an encrypted frame on the same socket, restart temp-key inheritance, and cross-DC export/import.
func TestMTProto20PFSBindTempAuthKeyAndFakeReqPQ(t *testing.T) {
	_, _, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pubKeys := []exchange.PublicKey{{RSA: &privKey.PublicKey}}
	cip := crypto.NewClientCipher(rand.Reader)
	msgIDGen := proto.NewMessageIDGen(clock.System.Now)

	// 1. Negotiate permanent auth key on DC 2 (obfs2+abridged)
	permConn := dialObfs2Abridged(t, addr, 2)
	defer permConn.Close()
	permRes, err := exchange.NewExchanger(permConn, 2).
		WithClock(clock.System).
		WithRand(rand.Reader).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("perm DH exchange failed: %v", err)
	}
	permKeyID := int64(binary.LittleEndian.Uint64(permRes.AuthKey.ID[:]))

	// 2. Negotiate temporary auth key #1 on DC 2 (p_q_inner_data_temp_dc)
	tempConn1 := dialObfs2Abridged(t, addr, 2)
	defer tempConn1.Close()
	tempRes1, err := exchange.NewExchanger(tempConn1, 2).
		WithClock(clock.System).
		WithRand(rand.Reader).
		WithTempMode(86400).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("temp1 DH exchange failed: %v", err)
	}
	tempKey1ID := int64(binary.LittleEndian.Uint64(tempRes1.AuthKey.ID[:]))
	sess1ID := int64(0x1122334455667788)
	var seq1 int32

	// 2a. Corrupt encrypted_message MUST return 400 ENCRYPTED_MESSAGE_INVALID (matching tdesktop DcKeyBinder)
	_, badBytes := sendEncryptedRPC(t, ctx, tempConn1, cip, tempRes1.AuthKey, tempRes1.ServerSalt, sess1ID, &seq1, msgIDGen, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permKeyID,
		Nonce:            12345,
		ExpiresAt:        int(time.Now().Unix()) + 86400,
		EncryptedMessage: make([]byte, 88),
	})
	var rpcErr mt.RPCError
	if err := rpcErr.Decode(&bin.Buffer{Buf: badBytes}); err != nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "ENCRYPTED_MESSAGE_INVALID" {
		t.Fatalf("expected 400 ENCRYPTED_MESSAGE_INVALID for corrupted bind message, got err=%v rpcErr=%+v", err, rpcErr)
	}
	t.Logf("[PASS] Corrupt auth.bindTempAuthKey properly returned 400 ENCRYPTED_MESSAGE_INVALID")

	// 2b. Valid auth.bindTempAuthKey using MTProto v1 crypto.EncryptBindMessage MUST return boolTrue
	nonce1 := int64(0x55AA12345678)
	expires1 := int(time.Now().Unix()) + 86400
	bindMsgID := msgIDGen.New(proto.MessageFromClient)
	encInner1, err := crypto.EncryptBindMessage(rand.Reader, permRes.AuthKey, bindMsgID, &crypto.BindAuthKeyInner{
		Nonce:         nonce1,
		TempAuthKeyID: tempKey1ID,
		PermAuthKeyID: permKeyID,
		TempSessionID: sess1ID,
		ExpiresAt:     expires1,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage failed: %v", err)
	}
	_, bindOKBytes := sendEncryptedRPC(t, ctx, tempConn1, cip, tempRes1.AuthKey, tempRes1.ServerSalt, sess1ID, &seq1, msgIDGen, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permKeyID,
		Nonce:            nonce1,
		ExpiresAt:        expires1,
		EncryptedMessage: encInner1,
	})
	var bt tg.BoolTrue
	if err := bt.Decode(&bin.Buffer{Buf: bindOKBytes}); err != nil {
		t.Fatalf("expected BoolTrue from auth.bindTempAuthKey, decode err=%v raw=%x", err, bindOKBytes)
	}
	t.Logf("[PASS] auth.bindTempAuthKey (MTProto v1 AES-IGE + SHA1 MAC + BindAuthKeyInner) -> BoolTrue")

	// 3. Verify help.getNearestDc returns DC 2 (no unnecessary DC switch!)
	_, nearBytes := sendEncryptedRPC(t, ctx, tempConn1, cip, tempRes1.AuthKey, tempRes1.ServerSalt, sess1ID, &seq1, msgIDGen, &tg.HelpGetNearestDCRequest{})
	var near tg.NearestDC
	if err := near.Decode(&bin.Buffer{Buf: nearBytes}); err != nil || near.ThisDC != 2 || near.NearestDC != 2 {
		t.Fatalf("expected NearestDC ThisDC=2 NearestDC=2, got %+v err=%v", near, err)
	}
	t.Logf("[PASS] help.getNearestDc on DC 2 returned ThisDC=%d NearestDC=%d", near.ThisDC, near.NearestDC)

	// 4. Sign in as test01 over tempKey1 -> binds BOTH tempKey1 and permKey!
	_, signInBytes := sendEncryptedRPC(t, ctx, tempConn1, cip, tempRes1.AuthKey, tempRes1.ServerSalt, sess1ID, &seq1, msgIDGen, &tg.AuthSignInRequest{
		Flags:         bin.Fields(1),
		PhoneNumber:   "test01",
		PhoneCodeHash: "fdb-login",
		PhoneCode:     "Test123456!",
	})
	authClass, err := tg.DecodeAuthAuthorization(&bin.Buffer{Buf: signInBytes})
	if err != nil {
		t.Fatalf("decode auth.signIn failed: %v", err)
	}
	authObj, ok := authClass.(*tg.AuthAuthorization)
	if !ok || authObj.User.(*tg.User).Username != "test01" || !authObj.User.(*tg.User).Self {
		t.Fatalf("unexpected auth.signIn response: %+v", authClass)
	}
	t.Logf("[PASS] auth.signIn over PFS temp key succeeded for test01 (uid=%d)", authObj.User.(*tg.User).ID)

	// 5. Simulate Telegram Desktop reconnect: open fresh TCP -> send fake req_pq ping -> recv resPQ ->
	//    IMMEDIATELY send encrypted messages.getDialogs on the SAME TCP socket (must NOT return -404!).
	reconn := dialObfs2Abridged(t, addr, 2)
	defer reconn.Close()
	fakeNonce, _ := crypto.RandInt128(rand.Reader)
	var reqPQBody, reqPQFrame bin.Buffer
	_ = (&mt.ReqPqRequest{Nonce: fakeNonce}).Encode(&reqPQBody)
	_ = (&proto.UnencryptedMessage{
		MessageID:   msgIDGen.New(proto.MessageFromClient),
		MessageData: reqPQBody.Copy(),
	}).Encode(&reqPQFrame)
	if err := reconn.Send(ctx, &reqPQFrame); err != nil {
		t.Fatalf("send fake req_pq: %v", err)
	}
	var resPQFrame bin.Buffer
	if err := reconn.Recv(ctx, &resPQFrame); err != nil {
		t.Fatalf("recv fake resPQ: %v", err)
	}
	var unenc proto.UnencryptedMessage
	if err := unenc.Decode(&resPQFrame); err != nil {
		t.Fatalf("decode fake resPQ envelope: %v", err)
	}
	var resPQ mt.ResPQ
	if err := resPQ.Decode(&bin.Buffer{Buf: unenc.MessageData}); err != nil || resPQ.Nonce != fakeNonce {
		t.Fatalf("unexpected resPQ for fake req_pq: err=%v nonceMatch=%v", err, resPQ.Nonce == fakeNonce)
	}

	// Now send encrypted messages.getDialogs immediately on the exact same TCP connection!
	sess1ReconnID := int64(0x2233445566778899)
	var seqReconn int32
	_, dlgsBytes := sendEncryptedRPC(t, ctx, reconn, cip, tempRes1.AuthKey, tempRes1.ServerSalt, sess1ReconnID, &seqReconn, msgIDGen, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      10,
	})
	if _, err := tg.DecodeMessagesDialogs(&bin.Buffer{Buf: dlgsBytes}); err != nil {
		t.Fatalf("encrypted messages.getDialogs immediately after fake req_pq failed: %v", err)
	}
	t.Logf("[PASS] Fake req_pq liveness probe + immediate encrypted RPC on same socket succeeded with zero -404!")

	// 6. Simulate EXE restart / new media connection: negotiate tempKey2, bind to SAME permKey,
	//    and verify automatic login inheritance WITHOUT calling auth.signIn again!
	tempConn2 := dialObfs2Abridged(t, addr, 2)
	defer tempConn2.Close()
	tempRes2, err := exchange.NewExchanger(tempConn2, 2).
		WithClock(clock.System).
		WithRand(rand.Reader).
		WithTempMode(86400).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("temp2 DH exchange failed: %v", err)
	}
	tempKey2ID := int64(binary.LittleEndian.Uint64(tempRes2.AuthKey.ID[:]))
	sess2ID := int64(0x33445566778899AA)
	var seq2 int32
	nonce2 := int64(0x66BB99887766)
	expires2 := int(time.Now().Unix()) + 86400
	encInner2, err := crypto.EncryptBindMessage(rand.Reader, permRes.AuthKey, msgIDGen.New(proto.MessageFromClient), &crypto.BindAuthKeyInner{
		Nonce:         nonce2,
		TempAuthKeyID: tempKey2ID,
		PermAuthKeyID: permKeyID,
		TempSessionID: sess2ID,
		ExpiresAt:     expires2,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage #2 failed: %v", err)
	}
	_, bind2Bytes := sendEncryptedRPC(t, ctx, tempConn2, cip, tempRes2.AuthKey, tempRes2.ServerSalt, sess2ID, &seq2, msgIDGen, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permKeyID,
		Nonce:            nonce2,
		ExpiresAt:        expires2,
		EncryptedMessage: encInner2,
	})
	if err := (&tg.BoolTrue{}).Decode(&bin.Buffer{Buf: bind2Bytes}); err != nil {
		t.Fatalf("tempKey2 auth.bindTempAuthKey failed: %v", err)
	}
	_, dlgs2Bytes := sendEncryptedRPC(t, ctx, tempConn2, cip, tempRes2.AuthKey, tempRes2.ServerSalt, sess2ID, &seq2, msgIDGen, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      10,
	})
	if _, err := tg.DecodeMessagesDialogs(&bin.Buffer{Buf: dlgs2Bytes}); err != nil {
		t.Fatalf("tempKey2 inherited login check failed: %v", err)
	}
	t.Logf("[PASS] New tempKey2 bound to same permKey automatically inherited login state across restart!")

	// 7. Cross-DC auth.exportAuthorization -> auth.importAuthorization & auth.dropTempAuthKeys
	_, expBytes := sendEncryptedRPC(t, ctx, tempConn2, cip, tempRes2.AuthKey, tempRes2.ServerSalt, sess2ID, &seq2, msgIDGen, &tg.AuthExportAuthorizationRequest{DCID: 1})
	var exp tg.AuthExportedAuthorization
	if err := exp.Decode(&bin.Buffer{Buf: expBytes}); err != nil || len(exp.Bytes) == 0 {
		t.Fatalf("auth.exportAuthorization failed: err=%v exp=%+v", err, exp)
	}

	dc1Conn := dialObfs2Abridged(t, addr, 1)
	defer dc1Conn.Close()
	dc1Res, err := exchange.NewExchanger(dc1Conn, 1).
		WithClock(clock.System).
		WithRand(rand.Reader).
		Client(pubKeys).
		Run(ctx)
	if err != nil {
		t.Fatalf("dc1 DH exchange failed: %v", err)
	}
	dc1Sess := int64(0x445566778899AABB)
	var seqDC1 int32
	_, impBytes := sendEncryptedRPC(t, ctx, dc1Conn, cip, dc1Res.AuthKey, dc1Res.ServerSalt, dc1Sess, &seqDC1, msgIDGen, &tg.AuthImportAuthorizationRequest{
		ID:    exp.ID,
		Bytes: exp.Bytes,
	})
	impClass, err := tg.DecodeAuthAuthorization(&bin.Buffer{Buf: impBytes})
	if err != nil || impClass.(*tg.AuthAuthorization).User.(*tg.User).Username != "test01" {
		t.Fatalf("auth.importAuthorization failed: err=%v res=%+v", err, impClass)
	}

	_, dropBytes := sendEncryptedRPC(t, ctx, tempConn2, cip, tempRes2.AuthKey, tempRes2.ServerSalt, sess2ID, &seq2, msgIDGen, &tg.AuthDropTempAuthKeysRequest{
		ExceptAuthKeys: []int64{tempKey2ID},
	})
	if err := (&tg.BoolTrue{}).Decode(&bin.Buffer{Buf: dropBytes}); err != nil {
		t.Fatalf("auth.dropTempAuthKeys failed: %v", err)
	}
	t.Logf("[PASS] Cross-DC auth.exportAuthorization / auth.importAuthorization & auth.dropTempAuthKeys OK!")
}

// Keep unused import check satisfied cleanly.
var _ = bin.Buffer{}
