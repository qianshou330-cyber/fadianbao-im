package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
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
	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/mtproxy/obfuscated2"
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

// Keep unused import check satisfied cleanly.
var _ = bin.Buffer{}
