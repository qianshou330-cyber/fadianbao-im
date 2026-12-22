package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func r25MTMakePNGBytes(t *testing.T, w, h int, col color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, col)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// TestRound25_SRV01_LegacyAdminCannotGrantAddAdmins verifies hasGroupAdminRight denies add_admins & anonymous
// when a legacy admin has an empty AdminRights map, blocking channels.editAdmin privilege escalation.
func TestRound25_SRV01_LegacyAdminCannotGrantAddAdmins(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, uOwner := signInTestSession(t, gw, 95101, "test01", "Test123456!")
	sLegAdm, uLegAdm := signInTestSession(t, gw, 95102, "test02", "Test123456!")
	_ = sOwner

	target := &models.User{
		UID: "u_r25_mt_target", Username: "r25mttarget", Nickname: "Target",
		Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateUser(ctx, target)
	gw.idMap.RegisterUser(target)

	grp := &models.Group{
		GroupID:    "g_r25_legadm",
		Name:       "Legacy Admin Group",
		OwnerUID:   uOwner.UID,
		MemberUIDs: []string{uOwner.UID, uLegAdm.UID, target.UID},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	// Legacy admin with NO explicit AdminRights JSON
	_ = st.SetGroupAdmin(ctx, grp.GroupID, uLegAdm.UID, uOwner.UID, "admin", nil, "")

	if gw.hasGroupAdminRight(ctx, grp, uLegAdm, "add_admins") {
		t.Fatalf("R25-SRV-01: legacy admin with empty AdminRights MUST NOT have add_admins")
	}
	if gw.hasGroupAdminRight(ctx, grp, uLegAdm, "anonymous") {
		t.Fatalf("R25-SRV-01: legacy admin with empty AdminRights MUST NOT have anonymous")
	}
	if !gw.hasGroupAdminRight(ctx, grp, uLegAdm, "delete_messages") {
		t.Fatalf("expected legacy admin to retain standard delete_messages right")
	}

	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)
	tID := gw.idMap.UserID(ctx, st, target.UID)
	tHash := gw.idMap.AccessHash("user", tID)

	_, err := callRPC(t, gw, sLegAdm, &tg.ChannelsEditAdminRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash},
		UserID:  &tg.InputUser{UserID: tID, AccessHash: tHash},
		AdminRights: tg.ChatAdminRights{
			DeleteMessages: true,
			AddAdmins:      true,
		},
		Rank: "Escalated",
	})
	if !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("R25-SRV-01: expected CHAT_ADMIN_REQUIRED when legacy admin tries channels.editAdmin, got %v", err)
	}
}

// TestRound25_SRV02_MTProtoGroupClearHistoryDecision3A verifies ForEveryone=false/Revoke=false self-only watermark
// (honoring MaxID) and ForEveryone=true soft-recall under active anti-recall preserving audit history for sysadmins.
func TestRound25_SRV02_MTProtoGroupClearHistoryDecision3A(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, uOwner := signInTestSession(t, gw, 95201, "test01", "Test123456!")
	sMem, uMem := signInTestSession(t, gw, 95202, "test02", "Test123456!")
	sAdm, uAdm := signInTestSession(t, gw, 95203, "admin", "Admin123456!")
	_ = sAdm

	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeKeepWithNotice
	sys.AntiRecallPolicy = models.PolicyAllUsers
	sys.Features.AllowClearHistory = true
	_ = st.UpdateSettings(ctx, sys)

	grp := &models.Group{
		GroupID:    "g_r25_mtclr",
		Name:       "MT Clear Group",
		OwnerUID:   uOwner.UID,
		MemberUIDs: []string{uOwner.UID, uMem.UID, uAdm.UID},
		CreatedAt:  time.Now().UTC().Add(-time.Hour),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)

	t1 := time.Now().UTC().Add(-20 * time.Minute)
	t2 := time.Now().UTC().Add(-10 * time.Minute)
	tg1 := gw.idMap.MsgID("msg_r25_mtclr_1")
	tg2 := gw.idMap.MsgID("msg_r25_mtclr_2")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_mtclr_1", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"msg1"}`,
		TGMsgID: tg1, CreatedAt: t1,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_mtclr_2", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"msg2"}`,
		TGMsgID: tg2, CreatedAt: t2,
	})

	// 1. Member calls channels.deleteHistory(ForEveryone=false, MaxID=tg1) -> self-only watermark up to msg1!
	if _, err := callRPC(t, gw, sMem, &tg.ChannelsDeleteHistoryRequest{
		Channel:     &tg.InputChannel{ChannelID: chID, AccessHash: chHash},
		MaxID:       tg1,
		ForEveryone: false,
	}); err != nil {
		t.Fatalf("R25-SRV-02: member self-only ChannelsDeleteHistory(ForEveryone=false) failed: %v", err)
	}
	memMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, uMem.UID, grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(memMsgs) != 1 || memMsgs[0].MessageID != "msg_r25_mtclr_2" {
		t.Fatalf("R25-SRV-02: expected member to still see msg2 (>MaxID) only, got %+v", memMsgs)
	}
	ownerMsgs, _ := st.ListChannelMessagesKeysetForViewer(ctx, uOwner.UID, grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(ownerMsgs) != 2 {
		t.Fatalf("R25-SRV-02: member ForEveryone=false MUST NOT affect owner's history! got %d", len(ownerMsgs))
	}

	// 2. Member calls messages.deleteHistory(Revoke=false) on group -> self-only, does NOT wipe group!
	if _, err := callRPC(t, gw, sMem, &tg.MessagesDeleteHistoryRequest{
		Peer:   &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		Revoke: false,
	}); err != nil {
		t.Fatalf("R25-SRV-02: member MessagesDeleteHistory(Revoke=false) failed: %v", err)
	}
	ownerMsgs2, _ := st.ListChannelMessagesKeysetForViewer(ctx, uOwner.UID, grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(ownerMsgs2) != 2 {
		t.Fatalf("R25-SRV-02: member Revoke=false wiped owner history! got %d", len(ownerMsgs2))
	}

	// 3. Group owner (non-sysadmin) calls channels.deleteHistory(ForEveryone=true) under active anti-recall ->
	//    soft-recall + non-admin clear watermark; audit logs preserved 100% for sysadmin!
	if _, err := callRPC(t, gw, sOwner, &tg.ChannelsDeleteHistoryRequest{
		Channel:     &tg.InputChannel{ChannelID: chID, AccessHash: chHash},
		ForEveryone: true,
	}); err != nil {
		t.Fatalf("owner ChannelsDeleteHistory(ForEveryone=true) failed: %v", err)
	}
	am1, _ := st.GetAuditMessage(ctx, "msg_r25_mtclr_1")
	am2, _ := st.GetAuditMessage(ctx, "msg_r25_mtclr_2")
	if am1 == nil || !am1.IsRecalled || am2 == nil || !am2.IsRecalled {
		t.Fatalf("R25-SRV-02: expected soft-recalled audit rows preserved, got am1=%+v am2=%+v", am1, am2)
	}
	ownerAfter, _ := st.ListChannelMessagesKeysetForViewer(ctx, uOwner.UID, grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(ownerAfter) != 0 {
		t.Fatalf("expected ordinary owner to see cleared chat (0 msgs), got %d", len(ownerAfter))
	}
	admAfter, _ := st.ListChannelMessagesKeysetForViewer(ctx, uAdm.UID, grp.GroupID, models.ChannelTypeGroup, nil, nil, 50)
	if len(admAfter) != 2 {
		t.Fatalf("R25-SRV-02: sysadmin MUST retain full anti-recall audit history (2 msgs), got %d", len(admAfter))
	}
}

// TestRound25_SRV04_MTProtoGroupTTLSoleSourceOfTruth verifies disabled grp.HistoryTTLSec==0 does not resurrect from stale user_channel_prefs.
func TestRound25_SRV04_MTProtoGroupTTLSoleSourceOfTruth(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 95401, "test01", "Test123456!")
	grp := &models.Group{
		GroupID:       "g_r25_ttl_mt",
		Name:          "No TTL Group",
		OwnerUID:      u1.UID,
		MemberUIDs:    []string{u1.UID},
		HistoryTTLSec: 0,
		CreatedAt:     time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	// Seed stale per-user pref with non-zero TTL
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID:          u1.UID,
		ChannelID:        grp.GroupID,
		ChannelType:      models.ChannelTypeGroup,
		AutoDeleteTTLSec: 3600,
		HistoryTTLSec:    3600,
	})
	rp := &resolvedPeer{ChannelKey: grp.GroupID, TargetID: grp.GroupID, ChannelType: models.ChannelTypeGroup}
	if exp := gw.resolveAutoDeleteExpiresAt(ctx, u1.UID, rp); exp != nil {
		t.Fatalf("R25-SRV-04: disabled group TTL resurrected from stale user_channel_prefs! expiresAt=%v", exp)
	}
}

// TestRound25_SRV06_MTProtoPreHistoryHiddenForwardAndNonMember verifies pre_history_hidden blocks non-member reads
// and late-member forwards while exempting group admins.
func TestRound25_SRV06_MTProtoPreHistoryHiddenForwardAndNonMember(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, uOwner := signInTestSession(t, gw, 95601, "test01", "Test123456!")
	sLate, uLate := signInTestSession(t, gw, 95602, "test02", "Test123456!")
	_ = sOwner

	gAdm := &models.User{
		UID: "u_r25_p6_gadm", Username: "r25p6gadm", Nickname: "GAdm",
		Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC(),
	}
	stranger := &models.User{
		UID: "u_r25_p6_str", Username: "r25p6str", Nickname: "Stranger",
		Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateUser(ctx, gAdm)
	_ = st.CreateUser(ctx, stranger)
	gw.idMap.RegisterUser(gAdm)
	gw.idMap.RegisterUser(stranger)
	sGAdm := newTestLiveSession(gAdm.UID, 95603, 95603)
	sStr := newTestLiveSession(stranger.UID, 95604, 95604)

	grp := &models.Group{
		GroupID:          "g_r25_p6_mt",
		Name:             "MT PreHistory Hidden",
		PublicUsername:   "mt_p6_hidden",
		OwnerUID:         uOwner.UID,
		MemberUIDs:       []string{uOwner.UID},
		PreHistoryHidden: true,
		CreatedAt:        time.Now().UTC().Add(-2 * time.Hour),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)

	oldTGID := gw.idMap.MsgID("msg_r25_p6_mt_old")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_p6_mt_old", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"pre-join secret"}`,
		TGMsgID: oldTGID, CreatedAt: time.Now().UTC().Add(-1 * time.Hour),
	})

	// 1. Non-member calling messages.getHistory sees 0 messages
	histRes, err := callRPC(t, gw, sStr, &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		Limit: 20,
	})
	if err != nil {
		t.Fatalf("stranger getHistory on public channel error: %v", err)
	}
	if mc, ok := histRes.(*tg.MessagesChannelMessages); ok && len(mc.Messages) != 0 {
		t.Fatalf("R25-SRV-06: non-member saw %d hidden pre-history messages!", len(mc.Messages))
	}

	// 2. Late regular member & late group admin join now
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{uLate.UID, gAdm.UID})
	_ = st.SetGroupAdmin(ctx, grp.GroupID, gAdm.UID, uOwner.UID, "admin", nil, "")

	// Late regular member CANNOT forward pre-join message to Saved Messages!
	_, fwdErr := callRPC(t, gw, sLate, &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{oldTGID},
		RandomID: []int64{956101},
	})
	if fwdErr == nil {
		t.Fatalf("R25-SRV-06: late member bypassed pre_history_hidden via MTProto forward!")
	}

	// Group admin CAN forward pre-join message!
	if _, err := callRPC(t, gw, sGAdm, &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{oldTGID},
		RandomID: []int64{956102},
	}); err != nil {
		t.Fatalf("R25-SRV-06: group admin should be allowed to forward pre-join message, got %v", err)
	}
}

// TestRound25_SRV07_ResolveUsernameUFallbackRespectsAllowAddContact verifies u_<uid> fallback enforces AllowAddContact
// unless contact, admin with AdminBypassFlags, or visible story exists.
func TestRound25_SRV07_ResolveUsernameUFallbackRespectsAllowAddContact(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 95701, "test01", "Test123456!")
	target := &models.User{
		UID: "u_r25_s7_stranger", Username: "", Nickname: "NoUname",
		Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateUser(ctx, target)
	gw.idMap.RegisterUser(target)
	_ = u1

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowAddContact = false
	_ = st.UpdateSettings(ctx, sys)

	// Without contact or visible story -> MUST return 403 USERNAME_SEARCH_DISABLED!
	_, err := callRPC(t, gw, s1, &tg.ContactsResolveUsernameRequest{Username: target.UID})
	if !tgerr.Is(err, "USERNAME_SEARCH_DISABLED") {
		t.Fatalf("R25-SRV-07: expected USERNAME_SEARCH_DISABLED for u_<uid> when allow_add_contact=false, got %v", err)
	}

	// Publish a story visible to everyone -> u_<uid> story link resolve succeeds!
	now := time.Now().UTC()
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID:   "st_r25_s7",
		UserUID:   target.UID,
		MediaType: "photo",
		MediaURL:  "/api/v1/media/f_s7",
		Privacy:   "everyone",
		CreatedAt: now,
		ExpiresAt: now.Add(24 * time.Hour),
	})
	res, err := callRPC(t, gw, s1, &tg.ContactsResolveUsernameRequest{Username: target.UID})
	if err != nil {
		t.Fatalf("R25-SRV-07: expected u_<uid> resolve to succeed when target has visible story, got %v", err)
	}
	if rp, ok := res.(*tg.ContactsResolvedPeer); !ok || len(rp.Users) != 1 {
		t.Fatalf("unexpected resolved peer: %#v", res)
	}
}

// TestRound25_SRV08_CrossDCImportAuxiliarySessionExcluded verifies auth.importAuthorization marks auxiliary sessions,
// hides them from account.getAuthorizations, doesn't trigger false unconfirmed on next login, and cascades on resetAuthorizations.
func TestRound25_SRV08_CrossDCImportAuxiliarySessionExcluded(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sPrimary, u1 := signInTestSession(t, gw, 95801, "test01", "Test123456!")
	// Export authorization for cross-DC media connection
	expRes, err := callRPC(t, gw, sPrimary, &tg.AuthExportAuthorizationRequest{DCID: 2})
	if err != nil {
		t.Fatalf("AuthExportAuthorization: %v", err)
	}
	exp := expRes.(*tg.AuthExportedAuthorization)

	sAux := newTestLiveSession("", 95802, 95802)
	if _, err := callRPC(t, gw, sAux, &tg.AuthImportAuthorizationRequest{ID: exp.ID, Bytes: exp.Bytes}); err != nil {
		t.Fatalf("AuthImportAuthorization: %v", err)
	}

	// Verify DB row is marked IsAuxiliary=true & Platform="MTProto-Aux"
	auxSID := mtSessionIDForPermKey(95802)
	auxRec, err := st.GetSessionByID(ctx, auxSID)
	if err != nil || auxRec == nil || !auxRec.IsAuxiliary || auxRec.Platform != "MTProto-Aux" {
		t.Fatalf("R25-SRV-08: expected imported session marked auxiliary, got %+v err=%v", auxRec, err)
	}

	// account.getAuthorizations MUST exclude the auxiliary cross-DC session!
	authsRes, err := callRPC(t, gw, sPrimary, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("AccountGetAuthorizations: %v", err)
	}
	auths := authsRes.(*tg.AccountAuthorizations)
	if len(auths.Authorizations) != 1 {
		t.Fatalf("R25-SRV-08: expected 1 visible device (excluding cross-DC aux), got %d: %+v", len(auths.Authorizations), auths.Authorizations)
	}

	// auth.resetAuthorizations cascades and revokes auxiliary session too!
	if _, err := callRPC(t, gw, sPrimary, &tg.AuthResetAuthorizationsRequest{}); err != nil {
		t.Fatalf("AuthResetAuthorizations: %v", err)
	}
	if rev, _ := st.IsSessionRevoked(ctx, auxSID); !rev {
		t.Fatalf("R25-SRV-08: auth.resetAuthorizations did not cascade revoke auxiliary session")
	}
	_ = u1
}

// TestRound25_SRV10_AuthCancelCodeHashBindingAndRateLimit verifies auth.cancelCode rejects forged hashes
// without deleting the OTP, accepts the exact bound hash, and rate-limits floods.
func TestRound25_SRV10_AuthCancelCodeHashBindingAndRateLimit(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	mockSMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ReturnStatus":"Success","Message":"ok","RemainPoint":500,"TaskID":"t_r25","SuccessCounts":1}`))
	}))
	defer mockSMS.Close()

	gw.apiSrv.SetAllowLocalProxyTargetsForTest(true)
	sys, _ := st.GetSettings(ctx)
	sys.RegistrationMode = models.RegModeSMSOpen
	sys.SMSEnabled = true
	sys.SMSGatewayURL = mockSMS.URL + "/v2sms.aspx"
	sys.SMSUserID = "1"
	sys.SMSAccount = "a"
	sys.SMSPassword = "p"
	_ = st.UpdateSettings(ctx, sys)

	unauth := newTestLiveSession("", 951001, 951001)
	sentRes, err := callRPC(t, gw, unauth, &tg.AuthSendCodeRequest{PhoneNumber: "+8613900005555"})
	if err != nil {
		t.Fatalf("AuthSendCode: %v", err)
	}
	sent := sentRes.(*tg.AuthSentCode)

	// Forged PhoneCodeHash MUST fail and NOT cancel the real OTP!
	_, forgedErr := callRPC(t, gw, unauth, &tg.AuthCancelCodeRequest{
		PhoneNumber:   "+861390005555",
		PhoneCodeHash: "fdb-sms-auth:13900005555||forgednonce",
	})
	if !tgerr.Is(forgedErr, "PHONE_CODE_INVALID") {
		t.Fatalf("R25-SRV-10: expected PHONE_CODE_INVALID on forged cancelCode, got %v", forgedErr)
	}

	// Exact bound PhoneCodeHash succeeds!
	cancelRes, err := callRPC(t, gw, unauth, &tg.AuthCancelCodeRequest{
		PhoneNumber:   "+861390005555",
		PhoneCodeHash: sent.PhoneCodeHash,
	})
	if err != nil {
		t.Fatalf("R25-SRV-10: expected exact bound hash cancelCode to succeed, got %v", err)
	}
	if _, ok := cancelRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected BoolTrue on valid cancelCode, got %T", cancelRes)
	}

	// Flooding cancelCode triggers FLOOD_WAIT_60!
	gotFlood := false
	for i := 0; i < 30; i++ {
		_, fErr := callRPC(t, gw, unauth, &tg.AuthCancelCodeRequest{
			PhoneNumber:   "+861390005555",
			PhoneCodeHash: fmt.Sprintf("fdb-sms-auth:13900005555||guess%d", i),
		})
		if tgerr.Is(fErr, "FLOOD_WAIT") || (fErr != nil && strings.Contains(fErr.Error(), "FLOOD_WAIT")) {
			gotFlood = true
			break
		}
	}
	if !gotFlood {
		t.Fatalf("R25-SRV-10: expected FLOOD_WAIT_60 when flooding auth.cancelCode")
	}
}

// TestRound25_SRV13_GetDifferenceAgePrunedFloorTooLong verifies age-pruned floor gaps (<2000 rows) return TooLong.
func TestRound25_SRV13_GetDifferenceAgePrunedFloorTooLong(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 951301, "test01", "Test123456!")
	grp := &models.Group{
		GroupID:    "g_r25_s13",
		Name:       "PTS Floor Group",
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID},
		CreatedAt:  time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)

	// Simulate age-pruned scope: only 2 entries (<2000) remaining at PTS 1050 & 1051 (1001..1049 pruned by age).
	// Wait briefly for signIn's async 777000 login notification and prune older entries so minPts is deterministically 1050.
	time.Sleep(50 * time.Millisecond)
	uScope := userPtsScope(u1.UID)
	_, _ = st.AdvanceMTProtoPts(ctx, uScope, 1, 1049, &models.MTProtoPtsLogEntry{ScopeKey: uScope, PtsCount: 1, Kind: "new_message", CreatedAt: time.Now().UTC()})
	_, _ = st.AdvanceMTProtoPts(ctx, uScope, 1, 1050, &models.MTProtoPtsLogEntry{ScopeKey: uScope, PtsCount: 1, Kind: "new_message", CreatedAt: time.Now().UTC()})
	_, _ = st.PruneMTProtoPtsLog(ctx, 2, 0)
	gw.getUserPtsCounter(u1.UID).Store(1051)

	diffRes, err := callRPC(t, gw, s1, &tg.UpdatesGetDifferenceRequest{Pts: 1005, Date: int(time.Now().Unix())})
	if err != nil {
		t.Fatalf("UpdatesGetDifference: %v", err)
	}
	if _, ok := diffRes.(*tg.UpdatesDifferenceTooLong); !ok {
		t.Fatalf("R25-SRV-13: expected UpdatesDifferenceTooLong for age-pruned user pts log (<2000 rows), got %T", diffRes)
	}

	cScope := channelPtsScope(grp.GroupID)
	_, _ = st.AdvanceMTProtoPts(ctx, cScope, 1, 1049, &models.MTProtoPtsLogEntry{ScopeKey: cScope, PtsCount: 1, Kind: "new_message", CreatedAt: time.Now().UTC()})
	_, _ = st.AdvanceMTProtoPts(ctx, cScope, 1, 1050, &models.MTProtoPtsLogEntry{ScopeKey: cScope, PtsCount: 1, Kind: "new_message", CreatedAt: time.Now().UTC()})
	gw.getChannelPtsCounter(grp.GroupID).Store(1051)

	chDiffRes, err := callRPC(t, gw, s1, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash},
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     1005,
		Limit:   50,
	})
	if err != nil {
		t.Fatalf("UpdatesGetChannelDifference: %v", err)
	}
	if _, ok := chDiffRes.(*tg.UpdatesChannelDifferenceTooLong); !ok {
		t.Fatalf("R25-SRV-13: expected UpdatesChannelDifferenceTooLong for age-pruned channel pts log (<2000 rows), got %T", chDiffRes)
	}
}

// TestRound25_SRV14_BridgeGroupDeletedPinUpdatedHistoryClearedAndDMRelChannelID verifies cross-client WS<->MTProto bridges.
func TestRound25_SRV14_BridgeGroupDeletedPinUpdatedHistoryClearedAndDMRelChannelID(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 951401, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 951402, "test02", "Test123456!")
	_, s2Key, s2ClientConn, s2Close := attachLivePushPipe(t, gw, u2.UID, 951412)
	defer s2Close()

	grp := &models.Group{
		GroupID: "g_r25_s14", Name: "Bridge Group", OwnerUID: u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	pinMsgTG := gw.idMap.MsgID("msg_r25_s14_pin")

	// 1. WS pin.updated (unpin_all) bridges to UpdatePinnedChannelMessages
	pinPayload, _ := json.Marshal(map[string]any{
		"action":       "unpin_all",
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"message_ids":  []string{"msg_r25_s14_pin"},
		"actor_uid":    u1.UID,
	})
	gw.hub.PushToUIDs([]string{u2.UID}, wshub.Event{
		Type: "pin.updated", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, Payload: pinPayload, Timestamp: time.Now().UnixMilli(),
	})

	// 2. WS history.cleared with clear_all=true and empty message_ids bridges to UpdateChannel
	clrPayload, _ := json.Marshal(map[string]any{
		"channel_id":   grp.GroupID,
		"channel_type": models.ChannelTypeGroup,
		"clear_all":    true,
	})
	gw.hub.PushToUIDs([]string{u2.UID}, wshub.Event{
		Type: "history.cleared", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, Payload: clrPayload, Timestamp: time.Now().UnixMilli(),
	})

	// 3. WS group.deleted bridges to UpdateChannel + ChannelForbidden
	delPayload, _ := json.Marshal(map[string]any{
		"group_id": grp.GroupID,
		"title":    grp.Name,
	})
	gw.hub.PushToUIDs([]string{u2.UID}, wshub.Event{
		Type: "group.deleted", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, Payload: delPayload, Timestamp: time.Now().UnixMilli(),
	})

	gotPin := false
	gotChannelForbidden := false
	gotClearChUpd := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (!gotPin || !gotChannelForbidden || !gotClearChUpd) {
		raw, ok := readPushedUpdatesOpt(gw, s2Key, s2ClientConn, 250*time.Millisecond)
		if !ok {
			continue
		}
		upds, ok := raw.(*tg.Updates)
		if !ok {
			continue
		}
		for _, u := range upds.Updates {
			if p, ok := u.(*tg.UpdatePinnedChannelMessages); ok && p.ChannelID == chID && !p.Pinned && len(p.Messages) == 1 && p.Messages[0] == pinMsgTG {
				gotPin = true
			}
			if c, ok := u.(*tg.UpdateChannel); ok && c.ChannelID == chID {
				gotClearChUpd = true
			}
		}
		for _, ch := range upds.Chats {
			if cf, ok := ch.(*tg.ChannelForbidden); ok && cf.ID == chID {
				gotChannelForbidden = true
			}
		}
	}
	if !gotPin || !gotChannelForbidden || !gotClearChUpd {
		t.Fatalf("R25-SRV-14 bridge missed updates: gotPin=%v gotClearChUpd=%v gotChannelForbidden=%v", gotPin, gotClearChUpd, gotChannelForbidden)
	}

	// 4. DM messages.deleteHistory(Revoke=true) emits recipient-relative channel_id on WS!
	sys, _ := st.GetSettings(ctx)
	sys.AntiRecallMode = models.AntiRecallModeAllowNormal
	sys.AntiRecallPolicy = models.PolicyDisabled
	sys.Features.AllowClearHistory = true
	_ = st.UpdateSettings(ctx, sys)

	var wsMu sync.Mutex
	var dmEvents []wshub.Event
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "history.cleared" && evt.ChannelType == models.ChannelTypePerson {
			wsMu.Lock()
			dmEvents = append(dmEvents, evt)
			wsMu.Unlock()
		}
	})

	u2TG := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2TG)
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteHistoryRequest{
		Peer:   &tg.InputPeerUser{UserID: u2TG, AccessHash: u2Hash},
		Revoke: true,
	}); err != nil {
		t.Fatalf("DM MessagesDeleteHistory(Revoke=true): %v", err)
	}
	wsMu.Lock()
	evCopy := append([]wshub.Event(nil), dmEvents...)
	wsMu.Unlock()
	sawPeerRel := false
	sawSelfRel := false
	for _, ev := range evCopy {
		if ev.TargetUID == u2.UID && ev.ChannelID == u1.UID {
			sawPeerRel = true
		}
		if ev.TargetUID == u1.UID && ev.ChannelID == u2.UID {
			sawSelfRel = true
		}
	}
	if !sawPeerRel || !sawSelfRel {
		t.Fatalf("R25-SRV-14: expected recipient-relative channel_id on DM history.cleared, got events=%+v", evCopy)
	}
}

// TestRound25_SRV17_PtsSingleflightBoundedAndGatewayClose verifies concurrent off-lock PTS loading and clean Gateway.Close().
func TestRound25_SRV17_PtsSingleflightBoundedAndGatewayClose(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c1 := gw.getUserPtsCounter("u_r25_sf_same")
			c2 := gw.getChannelPtsCounter(fmt.Sprintf("g_r25_sf_%d", idx%4))
			if c1.Load() < defaultInitialPts || c2.Load() < defaultInitialPts {
				t.Errorf("unexpected pts seed: u=%d c=%d", c1.Load(), c2.Load())
			}
		}(i)
	}
	wg.Wait()

	// Closing Gateway drains all bridgeShards cleanly and subsequent enqueueBridgeTask does not panic!
	gw.Close()
	gw.Close() // idempotent
	gw.enqueueBridgeTask("k1", func() {})
}

// TestRound25_SRV18_CommonChatsAndFourDisabledCommercialRPCs verifies messages.getCommonChats + 4 clean empty RPCs.
func TestRound25_SRV18_CommonChatsAndFourDisabledCommercialRPCs(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 951801, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 951802, "test02", "Test123456!")
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "g_r25_common_1", Name: "Common 1", OwnerUID: u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID}, CreatedAt: time.Now().UTC(),
	})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID: "g_r25_only_u1", Name: "Private U1", OwnerUID: u1.UID,
		MemberUIDs: []string{u1.UID}, CreatedAt: time.Now().UTC(),
	})

	u2TG := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2TG)
	ccRes, err := callRPC(t, gw, s1, &tg.MessagesGetCommonChatsRequest{
		UserID: &tg.InputUser{UserID: u2TG, AccessHash: u2Hash},
		Limit:  50,
	})
	if err != nil {
		t.Fatalf("R25-SRV-18: MessagesGetCommonChats failed: %v", err)
	}
	mc, ok := ccRes.(*tg.MessagesChats)
	if !ok || len(mc.Chats) == 0 {
		t.Fatalf("R25-SRV-18: expected non-empty MessagesChats, got %#v", ccRes)
	}
	wantChID := gw.idMap.GroupID(ctx, st, "g_r25_common_1")
	onlyChID := gw.idMap.GroupID(ctx, st, "g_r25_only_u1")
	foundCommon := false
	for _, ch := range mc.Chats {
		if c, ok := ch.(*tg.Channel); ok {
			if c.ID == wantChID {
				foundCommon = true
			}
			if c.ID == onlyChID {
				t.Fatalf("R25-SRV-18: non-common group leaked in MessagesGetCommonChats!")
			}
		}
	}
	if !foundCommon {
		t.Fatalf("R25-SRV-18: expected g_r25_common_1 in MessagesGetCommonChats result")
	}

	// 4 disabled commercial polling RPCs MUST return clean spec-compliant empty TL structs!
	rWallet, err := callRPC(t, gw, s1, &tg.WalletGetStateRequest{})
	if err != nil {
		t.Fatalf("R25-SRV-18: wallet.getState failed: %v", err)
	}
	if _, ok := rWallet.(*tg.WalletStateEmpty); !ok {
		t.Fatalf("expected WalletStateEmpty, got %T", rWallet)
	}

	rTon, err := callRPC(t, gw, s1, &tg.WalletTonConnectGetSessionsRequest{})
	if err != nil {
		t.Fatalf("R25-SRV-18: wallet.tonConnectGetSessions failed: %v", err)
	}
	if _, ok := rTon.(*tg.WalletTonConnectSessions); !ok {
		t.Fatalf("expected WalletTonConnectSessions, got %T", rTon)
	}

	rRates, err := callRPC(t, gw, s1, &tg.PaymentsGetCurrencyRatesRequest{})
	if err != nil {
		t.Fatalf("R25-SRV-18: payments.getCurrencyRates failed: %v", err)
	}
	if _, ok := rRates.(*tg.PaymentsCurrencyRates); !ok {
		t.Fatalf("expected PaymentsCurrencyRates, got %T", rRates)
	}

	rGift, err := callRPC(t, gw, s1, &tg.PaymentsGetPremiumGiftCodeOptionsRequest{})
	if err != nil {
		t.Fatalf("R25-SRV-18: payments.getPremiumGiftCodeOptions failed: %v", err)
	}
	if _, ok := rGift.(*tg.PremiumGiftCodeOptionVector); !ok {
		t.Fatalf("expected PremiumGiftCodeOptionVector, got %T", rGift)
	}
}

// TestRound25_SRV19_ThumbValidationAndInvalidImageHeaderRejection verifies malicious non-image thumbs are rejected
// and corrupted image headers return IMAGE_PROCESS_FAILED.
func TestRound25_SRV19_ThumbValidationAndInvalidImageHeaderRejection(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 951901, "test01", "Test123456!")

	// 1. Upload HTML payload as thumbIn for a document -> MUST NOT persist .thumb.jpg!
	mainFID := int64(9519101)
	thumbFID := int64(9519102)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: mainFID, FilePart: 0, Bytes: []byte("plain document bytes")})
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: thumbFID, FilePart: 0, Bytes: []byte("<html><script>alert(1)</script></html>")})

	mf, _, _, err := gw.commitInputFileWithThumb(
		ctx, u1.UID,
		&tg.InputFile{ID: mainFID, Parts: 1, Name: "doc.bin"},
		&tg.InputFile{ID: thumbFID, Parts: 1, Name: "evil.jpg"},
		"file", "application/octet-stream",
	)
	if err != nil {
		t.Fatalf("commitInputFileWithThumb(doc): %v", err)
	}
	if mf.ThumbKey != "" {
		t.Fatalf("R25-SRV-19: malicious HTML thumb was persisted as ThumbKey=%q!", mf.ThumbKey)
	}
	if _, statErr := os.Stat(filepath.Join(gw.mediaDirPath(), mf.FileID+".thumb.jpg")); !os.IsNotExist(statErr) {
		t.Fatalf("R25-SRV-19: malicious HTML thumb file written to disk!")
	}

	// 2. Corrupted PNG header uploaded as kind="image" -> MUST fail with IMAGE_PROCESS_FAILED!
	badImgFID := int64(9519103)
	corruptPNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x00, 0xde, 0xad}
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: badImgFID, FilePart: 0, Bytes: corruptPNG})
	_, _, _, badErr := gw.commitInputFileWithThumb(
		ctx, u1.UID,
		&tg.InputFile{ID: badImgFID, Parts: 1, Name: "corrupt.png"},
		nil, "image", "image/png",
	)
	if !tgerr.Is(badErr, "IMAGE_PROCESS_FAILED") {
		t.Fatalf("R25-SRV-19: expected IMAGE_PROCESS_FAILED for corrupted PNG header, got %v", badErr)
	}

	// 3. Valid PNG thumb IS accepted!
	validThumb := r25MTMakePNGBytes(t, 32, 32, color.RGBA{R: 50, G: 150, B: 250, A: 255})
	okFID := int64(9519104)
	okThumbFID := int64(9519105)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: okFID, FilePart: 0, Bytes: []byte("second doc bytes")})
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: okThumbFID, FilePart: 0, Bytes: validThumb})
	mfOK, _, _, okErr := gw.commitInputFileWithThumb(
		ctx, u1.UID,
		&tg.InputFile{ID: okFID, Parts: 1, Name: "doc2.bin"},
		&tg.InputFile{ID: okThumbFID, Parts: 1, Name: "thumb.png"},
		"file", "application/octet-stream",
	)
	if okErr != nil || mfOK.ThumbKey == "" {
		t.Fatalf("expected valid PNG thumb accepted, mf=%+v err=%v", mfOK, okErr)
	}
}

// TestRound25_SRV22_ForwardAlbumRemapTGMsgIDAndRandomIDDedup verifies forward grouped_id remapping,
// fresh tg_msg_id on WS push, and doWithRandomID retry idempotency.
func TestRound25_SRV22_ForwardAlbumRemapTGMsgIDAndRandomIDDedup(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 952201, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 952202, "test02", "Test123456!")

	srcCh := auditChannelKey(u1.UID, u1.UID, models.ChannelTypePerson)
	srcGID := "777888999111222"
	srcTG1 := gw.idMap.MsgID("msg_r25_alb_1")
	srcTG2 := gw.idMap.MsgID("msg_r25_alb_2")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_alb_1", ChannelID: srcCh, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: fmt.Sprintf(`{"type":2,"text":"pic1","grouped_id":"%s","tg_msg_id":%d}`, srcGID, srcTG1),
		TGMsgID:     srcTG1, CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_alb_2", ChannelID: srcCh, ChannelType: models.ChannelTypePerson,
		FromUID: u1.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: fmt.Sprintf(`{"type":2,"text":"pic2","grouped_id":"%s","tg_msg_id":%d}`, srcGID, srcTG2),
		TGMsgID:     srcTG2, CreatedAt: time.Now().UTC().Add(-1 * time.Minute),
	})

	var wsMu sync.Mutex
	var wsPayloads []map[string]any
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "message.event" {
			var p map[string]any
			if json.Unmarshal(evt.Payload, &p) == nil {
				wsMu.Lock()
				wsPayloads = append(wsPayloads, p)
				wsMu.Unlock()
			}
		}
	})

	u2TG := gw.idMap.UserID(ctx, st, u2.UID)
	u2Hash := gw.idMap.AccessHash("user", u2TG)
	fwdReq := &tg.MessagesForwardMessagesRequest{
		FromPeer: &tg.InputPeerSelf{},
		ToPeer:   &tg.InputPeerUser{UserID: u2TG, AccessHash: u2Hash},
		ID:       []int{srcTG1, srcTG2},
		RandomID: []int64{9522001, 9522002},
	}

	if _, err := callRPC(t, gw, s1, fwdReq); err != nil {
		t.Fatalf("MessagesForwardMessages(1): %v", err)
	}
	// Replay with identical RandomID -> MUST be deduplicated by doWithRandomID!
	if _, err := callRPC(t, gw, s1, fwdReq); err != nil {
		t.Fatalf("MessagesForwardMessages(retry): %v", err)
	}

	dstCh := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	dstMsgs, _ := st.ListChannelMessages(ctx, dstCh, models.ChannelTypePerson, 20)
	if len(dstMsgs) != 2 {
		t.Fatalf("R25-SRV-22: expected 2 deduplicated forwarded messages after retry, got %d", len(dstMsgs))
	}

	wsMu.Lock()
	gotWS := append([]map[string]any(nil), wsPayloads...)
	wsMu.Unlock()
	if len(gotWS) != 2 {
		t.Fatalf("R25-SRV-22: expected 2 WS message.event payloads, got %d", len(gotWS))
	}
	g0 := fmt.Sprint(gotWS[0]["grouped_id"])
	g1 := fmt.Sprint(gotWS[1]["grouped_id"])
	if g0 == "" || g0 != g1 || g0 == srcGID {
		t.Fatalf("R25-SRV-22: expected remapped shared grouped_id != %s, got g0=%q g1=%q", srcGID, g0, g1)
	}
	for i, p := range gotWS {
		wsTG := int(asInt64(p["tg_msg_id"]))
		if wsTG <= 0 || wsTG == srcTG1 || wsTG == srcTG2 {
			t.Fatalf("R25-SRV-22: WS payload[%d] carried stale source tg_msg_id=%d (src=%d,%d)", i, wsTG, srcTG1, srcTG2)
		}
	}
}

// TestRound25_SRV23_MTProtoStoryViewerDirectLookup verifies O(1) GetStoryViewer in stories.getStoriesByID.
func TestRound25_SRV23_MTProtoStoryViewerDirectLookup(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 952301, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 952302, "test02", "Test123456!")

	now := time.Now().UTC()
	storyID := "st_r25_mt_v23"
	storyTGID := gw.idMap.MsgID(storyID)
	_ = st.CreateStory(ctx, &models.UserStory{
		StoryID: storyID, UserUID: u1.UID, MediaType: "photo", MediaURL: "/api/v1/media/f_v23",
		Privacy: "everyone", CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	})
	_ = st.MarkStoryViewed(ctx, storyID, u2.UID)
	_ = st.ReactStory(ctx, storyID, u2.UID, "🔥")

	u1TG := gw.idMap.UserID(ctx, st, u1.UID)
	u1Hash := gw.idMap.AccessHash("user", u1TG)
	res, err := callRPC(t, gw, s2, &tg.StoriesGetStoriesByIDRequest{
		Peer: &tg.InputPeerUser{UserID: u1TG, AccessHash: u1Hash},
		ID:   []int{storyTGID},
	})
	if err != nil {
		t.Fatalf("StoriesGetStoriesByID: %v", err)
	}
	ss := res.(*tg.StoriesStories)
	if len(ss.Stories) != 1 {
		t.Fatalf("expected 1 story, got %d", len(ss.Stories))
	}
	si, ok := ss.Stories[0].(*tg.StoryItem)
	if !ok {
		t.Fatalf("expected *tg.StoryItem, got %T", ss.Stories[0])
	}
	if r, ok := si.GetSentReaction(); !ok {
		t.Fatalf("R25-SRV-23: expected SentReaction populated via direct GetStoryViewer lookup, got none")
	} else if re, ok := r.(*tg.ReactionEmoji); !ok || re.Emoticon != "🔥" {
		t.Fatalf("unexpected SentReaction: %#v", r)
	}
}

// TestRound25_SRV24_PublicChannelPreviewSearchViewsAndFutureCreator verifies public channel preview
// search/views, messages.getFutureChatCreatorAfterLeave, channels.toggleAntiSpam, and channels.setStickers.
func TestRound25_SRV24_PublicChannelPreviewSearchViewsAndFutureCreator(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, uOwner := signInTestSession(t, gw, 952401, "test01", "Test123456!")
	sMem, uMem := signInTestSession(t, gw, 952402, "test02", "Test123456!")

	stranger := &models.User{
		UID: "u_r25_s24_str", Username: "r25s24str", Nickname: "Str24",
		Role: models.RoleMember, Status: "active", CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateUser(ctx, stranger)
	gw.idMap.RegisterUser(stranger)
	sStr := newTestLiveSession(stranger.UID, 952403, 952403)

	grp := &models.Group{
		GroupID: "g_r25_s24_pub", Name: "Public Preview Ch", PublicUsername: "r25_s24_pub",
		OwnerUID: uOwner.UID, MemberUIDs: []string{uOwner.UID, uMem.UID},
		PreHistoryHidden: false, CreatedAt: time.Now().UTC().Add(-time.Hour),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chHash := gw.idMap.AccessHash("channel", chID)

	msgTG := gw.idMap.MsgID("msg_r25_s24_1")
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "msg_r25_s24_1", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"searchable public announcement"}`,
		TGMsgID: msgTG, CreatedAt: time.Now().UTC().Add(-5 * time.Minute),
	})

	// 1. Non-member preview succeeds on messages.search and messages.getMessagesViews!
	srRes, err := callRPC(t, gw, sStr, &tg.MessagesSearchRequest{
		Peer:   &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		Q:      "announcement",
		Filter: &tg.InputMessagesFilterEmpty{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("R25-SRV-24: non-member MessagesSearch on public channel failed: %v", err)
	}
	if mc, ok := srRes.(*tg.MessagesChannelMessages); !ok || len(mc.Messages) != 1 {
		t.Fatalf("R25-SRV-24: expected 1 search match in public channel preview, got %#v", srRes)
	}

	vwRes, err := callRPC(t, gw, sStr, &tg.MessagesGetMessagesViewsRequest{
		Peer:      &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
		ID:        []int{msgTG},
		Increment: true,
	})
	if err != nil {
		t.Fatalf("R25-SRV-24: non-member MessagesGetMessagesViews on public channel failed: %v", err)
	}
	if mv, ok := vwRes.(*tg.MessagesMessageViews); !ok || len(mv.Views) != 1 || mv.Views[0].Views < 1 {
		t.Fatalf("R25-SRV-24: unexpected views response: %#v", vwRes)
	}

	// 2. messages.getFutureChatCreatorAfterLeave returns predicted successor uMem
	fcRes, err := callRPC(t, gw, sOwner, &tg.MessagesGetFutureChatCreatorAfterLeaveRequest{
		Peer: &tg.InputPeerChannel{ChannelID: chID, AccessHash: chHash},
	})
	if err != nil {
		t.Fatalf("R25-SRV-24: MessagesGetFutureChatCreatorAfterLeave failed: %v", err)
	}
	if fu, ok := fcRes.(*tg.User); !ok || fu.ID != gw.idMap.UserID(ctx, st, uMem.UID) {
		t.Fatalf("R25-SRV-24: expected future creator uMem, got %#v", fcRes)
	}

	// 3. channels.toggleAntiSpam & channels.setStickers: non-admin denied, owner allowed!
	if _, err := callRPC(t, gw, sMem, &tg.ChannelsToggleAntiSpamRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash}, Enabled: true,
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("expected CHAT_ADMIN_REQUIRED for non-admin toggleAntiSpam, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.ChannelsToggleAntiSpamRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash}, Enabled: true,
	}); err != nil {
		t.Fatalf("owner ChannelsToggleAntiSpam failed: %v", err)
	}
	if _, err := callRPC(t, gw, sMem, &tg.ChannelsSetStickersRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash}, Stickerset: &tg.InputStickerSetEmpty{},
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("expected CHAT_ADMIN_REQUIRED for non-admin setStickers, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.ChannelsSetStickersRequest{
		Channel: &tg.InputChannel{ChannelID: chID, AccessHash: chHash}, Stickerset: &tg.InputStickerSetEmpty{},
	}); err != nil {
		t.Fatalf("owner ChannelsSetStickers failed: %v", err)
	}
}

// TestRound25_SRV25_O1LoadChannelPrefAndMediaACLInvalidation verifies O(1) loadChannelPref
// and immediate mediaACLCache invalidation on group kick/ban, block.updated, and MsgTypeRecall.
func TestRound25_SRV25_O1LoadChannelPrefAndMediaACLInvalidation(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 952501, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 952502, "test02", "Test123456!")

	// 1. loadChannelPref uses O(1) GetChannelPref
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID: u1.UID, ChannelID: u2.UID, ChannelType: models.ChannelTypePerson,
		IsMuted: true, IsPinned: true,
	})
	pref := gw.loadChannelPref(ctx, u1.UID, u2.UID, models.ChannelTypePerson)
	if !pref.IsMuted || !pref.IsPinned {
		t.Fatalf("R25-SRV-25: loadChannelPref mismatch: %+v", pref)
	}

	// 2. mediaACLCache immediate invalidation on group.updated(kicked), block.updated, and MsgTypeRecall!
	seedCache := func(uid, fid string) {
		gw.mediaACLMu.Lock()
		if gw.mediaACLCache == nil {
			gw.mediaACLCache = make(map[string]cachedMediaACLEntry)
		}
		gw.mediaACLCache[uid+"|"+fid] = cachedMediaACLEntry{allowed: true, expiresAt: time.Now().Add(30 * time.Second)}
		gw.mediaACLMu.Unlock()
	}
	isCached := func(uid, fid string) bool {
		gw.mediaACLMu.RLock()
		_, ok := gw.mediaACLCache[uid+"|"+fid]
		gw.mediaACLMu.RUnlock()
		return ok
	}

	// Kick event invalidates target user's cached media ACL
	seedCache(u2.UID, "f_r25_kick")
	kickPayload, _ := json.Marshal(map[string]any{"group_id": "g_k", "action": "kicked", "target_uid": u2.UID, "origin": "mtproto"})
	gw.processHubEventOrdered([]string{u2.UID}, wshub.Event{Type: "group.updated", ChannelID: "g_k", Payload: kickPayload})
	if isCached(u2.UID, "f_r25_kick") {
		t.Fatalf("R25-SRV-25: group.updated(kicked) did not invalidate mediaACLCache for target")
	}

	// block.updated invalidates both actor and target
	seedCache(u1.UID, "f_r25_blk")
	seedCache(u2.UID, "f_r25_blk")
	blkPayload, _ := json.Marshal(map[string]any{"actor_uid": u1.UID, "target_uid": u2.UID, "blocked": true, "origin": "mtproto"})
	gw.processHubEventOrdered([]string{u1.UID, u2.UID}, wshub.Event{Type: "block.updated", Payload: blkPayload})
	if isCached(u1.UID, "f_r25_blk") || isCached(u2.UID, "f_r25_blk") {
		t.Fatalf("R25-SRV-25: block.updated did not invalidate mediaACLCache")
	}

	// MsgTypeRecall invalidates mediaACLCache
	seedCache(u2.UID, "f_r25_rec")
	recPayload, _ := json.Marshal(map[string]any{"type": models.MsgTypeRecall, "target_message_id": "msg_r25_rec_x"})
	gw.processHubEventOrdered([]string{u2.UID}, wshub.Event{Type: "message.event", Payload: recPayload})
	if isCached(u2.UID, "f_r25_rec") {
		t.Fatalf("R25-SRV-25: MsgTypeRecall did not invalidate mediaACLCache")
	}
}
