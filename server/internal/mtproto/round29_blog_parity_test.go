package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/gotd/td/bin"
	gotdsrp "github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func TestRound29_MTProto_AllBlogParityGaps_SRP_AI_Takeout_And_LangPackV12(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAdmin, _ := signInTestSession(t, gw, 92900, "admin", "Admin123456!")
	s1, u1 := signInTestSession(t, gw, 92901, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92902, "test02", "Test123456!")

	// Create group owned by u1 (u2 joins later to verify welcome delivery)
	grp := &models.Group{
		GroupID: "g_r29_mtp", Name: "R29 MTProto Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, PublicUsername: "r29_mtp_pub", MemberUIDs: []string{u1.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chAH := gw.idMap.AccessHash("channel", chID)
	inChPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: chAH}
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: chAH}

	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2AH := gw.idMap.AccessHash("user", u2TGID)
	inUser2 := &tg.InputUser{UserID: u2TGID, AccessHash: u2AH}
	inPeer2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH}

	// ==================== GAP-01: Ephemeral Welcome Messages ====================
	for i := 1; i <= 5; i++ {
		if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
			Welcome:    true,
			Peer:       inChPeer,
			ReceiverID: &tg.InputUserEmpty{},
			Message:    fmt.Sprintf("群欢迎语 #%d", i),
			RandomID:   int64(29000 + i),
		}); err != nil {
			t.Fatalf("EphemeralSendMessage #%d failed: %v", i, err)
		}
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
		Welcome: true, Peer: inChPeer, ReceiverID: &tg.InputUserEmpty{}, Message: "overflow 6", RandomID: 29006,
	}); !tgerr.Is(err, "WELCOME_MESSAGES_TOO_MUCH") {
		t.Fatalf("expected WELCOME_MESSAGES_TOO_MUCH on 6th welcome, got %v", err)
	}
	// Non-welcome EphemeralSendMessage MUST reject non-member ReceiverID with 400 USER_NOT_PARTICIPANT (Sec P2-1 / Logic P2-4b),
	// MUST NOT mutate templates when targeting a member, and EphemeralDeleteMessage MUST NOT delete templates!
	if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
		Welcome: false, Peer: inChPeer, ReceiverID: inUser2, Message: "non-member ephemeral", RandomID: 29007,
	}); !tgerr.Is(err, "USER_NOT_PARTICIPANT") {
		t.Fatalf("SECURITY REGRESSION (Sec P2-1): expected USER_NOT_PARTICIPANT for non-member ReceiverID, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
		Welcome: false, Peer: inChPeer, ReceiverID: &tg.InputUserSelf{}, Message: "one-off ephemeral", RandomID: 29008,
	}); err != nil {
		t.Fatalf("non-welcome EphemeralSendMessage to member failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralDeleteMessageRequest{
		Peer: inChPeer, ReceiverID: inUser2, ID: 1,
	}); err != nil {
		t.Fatalf("EphemeralDeleteMessage failed: %v", err)
	}
	wRes, err := callRPC(t, gw, s1, &tg.EphemeralGetWelcomeMessagesRequest{Peer: inChPeer, Hash: 0})
	if err != nil {
		t.Fatalf("EphemeralGetWelcomeMessages failed: %v", err)
	}
	wList := wRes.(*tg.EphemeralWelcomeMessages)
	if len(wList.Messages) != 5 {
		t.Fatalf("expected all 5 welcome templates intact after EphemeralDeleteMessage, got %d", len(wList.Messages))
	}
	// Hash NotModified check
	nmRes, err := callRPC(t, gw, s1, &tg.EphemeralGetWelcomeMessagesRequest{Peer: inChPeer, Hash: wList.Hash})
	if err != nil {
		t.Fatalf("EphemeralGetWelcomeMessages(hash) failed: %v", err)
	}
	if _, ok := nmRes.(*tg.EphemeralWelcomeMessagesNotModified); !ok {
		t.Fatalf("expected EphemeralWelcomeMessagesNotModified, got %T", nmRes)
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralEditMessageRequest{
		Welcome: true, Peer: inChPeer, ReceiverID: &tg.InputUserEmpty{}, ID: 1, Message: "更新后的第1条欢迎语",
	}); err != nil {
		t.Fatalf("EphemeralEditMessage failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.EphemeralDeleteWelcomeMessageRequest{Peer: inChPeer, ID: 5}); err != nil {
		t.Fatalf("EphemeralDeleteWelcomeMessage failed: %v", err)
	}

	// u2 joins public channel -> becomes member (and receives welcome push)
	if _, err := callRPC(t, gw, s2, &tg.ChannelsJoinChannelRequest{Channel: inCh}); err != nil {
		t.Fatalf("u2 ChannelsJoinChannel failed: %v", err)
	}
	// Now that u2 is a group member, non-welcome EphemeralSendMessage to u2 succeeds without mutating templates.
	if _, err := callRPC(t, gw, s1, &tg.EphemeralSendMessageRequest{
		Welcome: false, Peer: inChPeer, ReceiverID: inUser2, Message: "member ephemeral", RandomID: 29009,
	}); err != nil {
		t.Fatalf("non-welcome EphemeralSendMessage to joined member failed: %v", err)
	}

	// ==================== GAP-02: Member Tags (Rank) ====================
	if _, err := callRPC(t, gw, s2, &tg.MessagesEditChatParticipantRankRequest{
		Peer: inChPeer, Participant: &tg.InputPeerSelf{}, Rank: "产品经理",
	}); err != nil {
		t.Fatalf("u2 self MessagesEditChatParticipantRank failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesEditChatParticipantRankRequest{
		Peer: inChPeer, Participant: &tg.InputPeerSelf{}, Rank: strings.Repeat("长", 17),
	}); !tgerr.Is(err, "RANK_INVALID") {
		t.Fatalf("expected RANK_INVALID for 17-rune rank, got %v", err)
	}
	// u2 sends group message -> FromRank MUST be stamped on mapped Message!
	sentObj, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: inChPeer, Message: "Hello with custom rank!", RandomID: 29100,
	})
	if err != nil {
		t.Fatalf("u2 send group message failed: %v", err)
	}
	histObj, err := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{Peer: inChPeer, Limit: 5})
	if err != nil {
		t.Fatalf("get group history failed: %v", err)
	}
	foundRank := false
	for _, m := range histObj.(*tg.MessagesChannelMessages).Messages {
		if tm, ok := m.(*tg.Message); ok && tm.Message == "Hello with custom rank!" {
			if rnk, okR := tm.GetFromRank(); okR && rnk == "产品经理" {
				foundRank = true
			}
		}
	}
	if !foundRank {
		t.Fatalf("expected FromRank='产品经理' stamped on group message, sent=%T", sentObj)
	}
	// When allow_member_tags=false, mapChannelParticipant MUST hide Rank!
	tagSet, _ := st.GetSettings(ctx)
	tagSet.Features.AllowMemberTags = false
	_ = st.UpdateSettings(ctx, tagSet)
	u2TGObj := gw.mapUser(ctx, u2, u1.UID, false)
	if cpHidden, ok := gw.mapChannelParticipant(ctx, grp, u2.UID, u1, u2TGObj).(*tg.ChannelParticipant); ok {
		if rnk, has := cpHidden.GetRank(); has && rnk != "" {
			t.Fatalf("expected Rank hidden when allow_member_tags=false, got %q", rnk)
		}
	}
	tagSet.Features.AllowMemberTags = true
	_ = st.UpdateSettings(ctx, tagSet)

	// Owner bans EditRank in DefaultBannedRights -> u2 self-edit MUST return CHAT_ADMIN_REQUIRED!
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
		Peer: inChPeer, BannedRights: tg.ChatBannedRights{EditRank: true},
	}); err != nil {
		t.Fatalf("MessagesEditChatDefaultBannedRights(EditRank=true) failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesEditChatParticipantRankRequest{
		Peer: inChPeer, Participant: &tg.InputPeerSelf{}, Rank: "BlockedRank",
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("expected CHAT_ADMIN_REQUIRED when DefaultBannedRights.EditRank=true, got %v", err)
	}

	// ==================== GAP-03: Real 2FA SRP + Native Preflights (iOS/Win/Android) + Owner Transfer ====================
	callLegacyEditCreator := func(sess *liveSession, ch tg.InputChannelClass, usr tg.InputUserClass, pw tg.InputCheckPasswordSRPClass) error {
		var legacyBuf bin.Buffer
		legacyBuf.PutID(channelsEditCreatorLegacyTypeID)
		_ = ch.Encode(&legacyBuf)
		_ = usr.Encode(&legacyBuf)
		_ = pw.Encode(&legacyBuf)
		_, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sess, buf: &legacyBuf}, channelsEditCreatorLegacyTypeID)
		return err
	}

	// 1. Without 2FA enabled -> ALL 4 native preflight shapes MUST fail with 400 PASSWORD_MISSING!
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: &tg.InputPeerEmpty{}, UserID: inUser2, Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "PASSWORD_MISSING") {
		t.Fatalf("iOS preflight (2FA off) expected PASSWORD_MISSING, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: inChPeer, UserID: &tg.InputUserEmpty{}, Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "PASSWORD_MISSING") {
		t.Fatalf("Windows preflight (2FA off) expected PASSWORD_MISSING, got %v", err)
	}
	if err := callLegacyEditCreator(s1, &tg.InputChannelEmpty{}, inUser2, &tg.InputCheckPasswordEmpty{}); !tgerr.Is(err, "PASSWORD_MISSING") {
		t.Fatalf("Android basic-group preflight (2FA off) expected PASSWORD_MISSING, got %v", err)
	}
	if err := callLegacyEditCreator(s1, inCh, inUser2, &tg.InputCheckPasswordEmpty{}); !tgerr.Is(err, "PASSWORD_MISSING") {
		t.Fatalf("Android channel preflight (2FA off) expected PASSWORD_MISSING, got %v", err)
	}

	// 2. Enable 2FA via real Telegram SRP AccountGetPassword -> NewHash (100k PBKDF2 #1) -> AccountUpdatePasswordSettings!
	pwRes, err := callRPC(t, gw, s1, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword failed: %v", err)
	}
	ap := pwRes.(*tg.AccountPassword)
	if ap.HasPassword {
		t.Fatalf("expected HasPassword=false initially")
	}
	newAlgo, ok := ap.NewAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
	if !ok {
		t.Fatalf("expected real SHA256ModPow NewAlgo, got %T", ap.NewAlgo)
	}
	cliSRP := gotdsrp.NewSRP(rand.Reader)
	twoFAPw := []byte("OwnerSRP#2026")
	vHash, newSalt1, err := cliSRP.NewHash(twoFAPw, gotdsrp.Input{
		Salt1: newAlgo.Salt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
	})
	if err != nil {
		t.Fatalf("cliSRP.NewHash: %v", err)
	}
	setAlgo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: newSalt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
	}
	updPwReq := &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{},
		NewSettings: tg.AccountPasswordInputSettings{
			NewAlgo:         setAlgo,
			NewPasswordHash: vHash,
			Hint:            "owner-hint",
		},
	}
	updPwReq.NewSettings.SetNewAlgo(setAlgo)
	updPwReq.NewSettings.SetNewPasswordHash(vHash)
	updPwReq.NewSettings.SetHint("owner-hint")
	if _, err := callRPC(t, gw, s1, updPwReq); err != nil {
		t.Fatalf("AccountUpdatePasswordSettings(enable 2FA) failed: %v", err)
	}

	// 3. With 2FA enabled -> ALL 4 native preflight shapes MUST return 400 PASSWORD_HASH_INVALID!
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: &tg.InputPeerEmpty{}, UserID: inUser2, Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("iOS preflight (2FA on) expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: inChPeer, UserID: &tg.InputUserEmpty{}, Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("Windows preflight (2FA on) expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if err := callLegacyEditCreator(s1, &tg.InputChannelEmpty{}, inUser2, &tg.InputCheckPasswordEmpty{}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("Android basic-group preflight (2FA on) expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if err := callLegacyEditCreator(s1, inCh, inUser2, &tg.InputCheckPasswordEmpty{}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("Android channel preflight (2FA on) expected PASSWORD_HASH_INVALID, got %v", err)
	}

	solveSRP := func(sess *liveSession, pw []byte) *tg.InputCheckPasswordSRP {
		res, gErr := callRPC(t, gw, sess, &tg.AccountGetPasswordRequest{})
		if gErr != nil {
			t.Fatalf("AccountGetPassword: %v", gErr)
		}
		p := res.(*tg.AccountPassword)
		if !p.HasPassword {
			t.Fatalf("expected HasPassword=true")
		}
		curAlgo := p.CurrentAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
		srpID, _ := p.GetSRPID()
		srpB, _ := p.GetSRPB()
		var rnd [256]byte
		_, _ = rand.Read(rnd[:])
		ans, hErr := cliSRP.Hash(pw, srpB, rnd[:], gotdsrp.Input{
			Salt1: curAlgo.Salt1, Salt2: curAlgo.Salt2, G: curAlgo.G, P: curAlgo.P,
		})
		if hErr != nil {
			t.Fatalf("cliSRP.Hash: %v", hErr)
		}
		return &tg.InputCheckPasswordSRP{SRPID: srpID, A: ans.A, M1: ans.M1}
	}

	// 4. Tampered SRP proof -> 400 PASSWORD_HASH_INVALID (0 duplicate 100k PBKDF2)!
	badChallengeRes, _ := callRPC(t, gw, s1, &tg.AccountGetPasswordRequest{})
	badSRPID, _ := badChallengeRes.(*tg.AccountPassword).GetSRPID()
	badA := make([]byte, 256)
	badA[255] = 7
	badM1 := make([]byte, 32)
	badM1[0] = 0xab
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: inChPeer, UserID: inUser2, Password: &tg.InputCheckPasswordSRP{SRPID: badSRPID, A: badA, M1: badM1},
	}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("expected PASSWORD_HASH_INVALID for invalid SRP proof, got %v", err)
	}

	// 5. Valid SRP proof (100k PBKDF2 #2) via Layer 236 MessagesEditChatCreator -> transfers owner of grp to u2!
	validProof := solveSRP(s1, twoFAPw)
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatCreatorRequest{
		Peer: inChPeer, UserID: inUser2, Password: validProof,
	}); err != nil {
		t.Fatalf("MessagesEditChatCreator with valid SRP failed: %v", err)
	}
	if afterG, _ := st.GetGroup(ctx, grp.GroupID); afterG.OwnerUID != u2.UID {
		t.Fatalf("expected owner transferred to u2, got %s", afterG.OwnerUID)
	}

	// 6. Reuse u1's real 2FA (100k PBKDF2 #3) on grp2 to test Android legacy channels.editCreator#8f38cd1f!
	grp2 := &models.Group{
		GroupID: "g_r29_mtp_legacy", Name: "R29 Legacy Transfer", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, grp2)
	ch2ID := gw.idMap.GroupID(ctx, st, grp2.GroupID)
	inCh2 := &tg.InputChannel{ChannelID: ch2ID, AccessHash: gw.idMap.AccessHash("channel", ch2ID)}
	legacyProof := solveSRP(s1, twoFAPw)
	if err := callLegacyEditCreator(s1, inCh2, inUser2, legacyProof); err != nil {
		t.Fatalf("legacy Android channels.editCreator#8f38cd1f failed: %v", err)
	}
	if afterG2, _ := st.GetGroup(ctx, grp2.GroupID); afterG2.OwnerUID != u2.UID {
		t.Fatalf("expected legacy channels.editCreator to transfer grp2 owner to u2, got %s", afterG2.OwnerUID)
	}
	// Restore u1 as owner of grp for subsequent tests
	_ = st.TransferGroupOwner(ctx, grp.GroupID, u2.UID, u1.UID)

	// ==================== GAP-04: Super Polls + Description + Real voted_at + HideResultsUntilClose ====================
	pollSend, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:    inChPeer,
		Message: "投票说明文字",
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				Question:         tg.TextWithEntities{Text: "R29 Super Poll"},
				PublicVoters:     true,
				OpenAnswers:      true,
				RevotingDisabled: true,
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt0"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt1"}, Option: []byte("1")},
				},
			},
		},
		RandomID: 29200,
	})
	if err != nil {
		t.Fatalf("create MTProto super poll failed: %v", err)
	}
	var pollMsgID int
	for _, u := range pollSend.(*tg.Updates).Updates {
		if um, ok := u.(*tg.UpdateNewChannelMessage); ok {
			pollMsgID = um.Message.GetID()
		}
	}
	// Assert Poll Description persisted & round-trips in MessagesGetHistory!
	histPoll, _ := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: inChPeer, Limit: 3})
	foundPollDesc := false
	for _, m := range histPoll.(*tg.MessagesChannelMessages).Messages {
		if tm, ok := m.(*tg.Message); ok && tm.ID == pollMsgID && tm.Message == "投票说明文字" {
			foundPollDesc = true
		}
	}
	if !foundPollDesc {
		t.Fatalf("expected InputMediaPoll Description '投票说明文字' to round-trip on Message.Message")
	}
	u1WS := apiSrv.Hub().RegisterMockOnlineForTest(u1.UID, "ws_u1_r29_mtp", []string{grp.GroupID})
	waitWS := func(wantSubstr, label string) {
		t.Helper()
		deadline := time.After(500 * time.Millisecond)
		for {
			select {
			case raw := <-u1WS:
				if strings.Contains(string(raw), wantSubstr) {
					return
				}
			case <-deadline:
				t.Fatalf("expected WS fanout containing %q for %s", wantSubstr, label)
			}
		}
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesAddPollAnswerRequest{
		Peer:   inChPeer,
		MsgID:  pollMsgID,
		Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Opt2"}},
	}); err != nil {
		t.Fatalf("MessagesAddPollAnswer failed: %v", err)
	}
	waitWS("Opt2", "MTProto AddPollAnswer")
	// Sleep >1s to prove voted_at > poll.CreatedAt (V-06)!
	goPollMsgID := gw.idMap.ResolveGoMsgID(pollMsgID)
	pollAudit, _ := st.GetAuditMessage(ctx, goPollMsgID)
	var pAuditPayload map[string]any
	_ = json.Unmarshal([]byte(pollAudit.PayloadJSON), &pAuditPayload)
	pollIDStr, _ := pAuditPayload["poll"].(map[string]any)["poll_id"].(string)
	pollModelBefore, _ := st.GetPoll(ctx, pollIDStr)
	time.Sleep(1100 * time.Millisecond)

	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: inChPeer, MsgID: pollMsgID, Options: [][]byte{[]byte("2")},
	}); err != nil {
		t.Fatalf("MessagesSendVote failed: %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer: inChPeer, MsgID: pollMsgID, Options: [][]byte{[]byte("0")},
	}); !tgerr.Is(err, "REVOTE_NOT_ALLOWED") {
		t.Fatalf("expected REVOTE_NOT_ALLOWED when RevotingDisabled=true, got %v", err)
	}
	votesObj, err := callRPC(t, gw, s1, &tg.MessagesGetPollVotesRequest{Peer: inChPeer, ID: pollMsgID, Limit: 20})
	if err != nil {
		t.Fatalf("MessagesGetPollVotes failed: %v", err)
	}
	votesList := votesObj.(*tg.MessagesVotesList)
	if votesList.Count != 1 || len(votesList.Votes) != 1 {
		t.Fatalf("expected 1 poll vote, got %d", votesList.Count)
	}
	mpv, ok := votesList.Votes[0].(*tg.MessagePeerVote)
	if !ok || mpv.Date <= int(pollModelBefore.CreatedAt.Unix()) {
		t.Fatalf("V-06 REGRESSION: expected real vote.Date > poll.CreatedAt (%d), got %+v", pollModelBefore.CreatedAt.Unix(), votesList.Votes[0])
	}
	// Invalid req.Option MUST return Count == 0!
	badOptReq := &tg.MessagesGetPollVotesRequest{Peer: inChPeer, ID: pollMsgID, Limit: 20}
	badOptReq.SetOption([]byte("notanint"))
	badOptRes, err := callRPC(t, gw, s1, badOptReq)
	if err != nil || badOptRes.(*tg.MessagesVotesList).Count != 0 {
		t.Fatalf("expected Count=0 on invalid req.Option, got err=%v count=%d", err, badOptRes.(*tg.MessagesVotesList).Count)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeletePollAnswerRequest{
		Peer: inChPeer, MsgID: pollMsgID, Option: []byte("2"),
	}); err != nil {
		t.Fatalf("MessagesDeletePollAnswer failed: %v", err)
	}
	waitWS(pollIDStr, "MTProto DeletePollAnswer")
	// Close poll -> MessagesDeletePollAnswer MUST return MESSAGE_POLL_CLOSED!
	_, _ = st.AddPollOption(ctx, pollIDStr, models.PollOption{Text: "OptCloseTest", AddedBy: u1.UID}, 12)
	_, _ = st.ClosePoll(ctx, pollIDStr, u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeletePollAnswerRequest{
		Peer: inChPeer, MsgID: pollMsgID, Option: []byte("2"),
	}); !tgerr.Is(err, "MESSAGE_POLL_CLOSED") {
		t.Fatalf("expected MESSAGE_POLL_CLOSED deleting option on closed poll, got %v", err)
	}

	// HideResultsUntilClose=true: non-creator voter preserves Chosen=true without Voters flag, while creator sees SetVoters(0) & TotalVoters!
	hidPoll := &models.Poll{
		PollID: "poll_r29_hide_test", MessageID: "m_r29_hide_test", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: u1.UID, Question: "Hidden Poll", HideResultsUntilClose: true,
		Options: []models.PollOption{{Index: 0, Text: "Yes"}, {Index: 1, Text: "No"}},
	}
	_ = st.CreatePoll(ctx, hidPoll)
	hidVoted, _ := st.VotePoll(ctx, hidPoll.PollID, u2.UID, []int{0})
	_, voterRes := gw.mapPoll(ctx, hidVoted, u2.UID)
	if _, hasTotal := voterRes.GetTotalVoters(); hasTotal {
		t.Fatalf("expected TotalVoters omitted when HideResultsUntilClose=true for non-creator")
	}
	if len(voterRes.Results) != 1 || !voterRes.Results[0].Chosen {
		t.Fatalf("expected Chosen=true preserved for voter under HideResultsUntilClose, got %+v", voterRes.Results)
	}
	if _, hasVoters := voterRes.Results[0].GetVoters(); hasVoters {
		t.Fatalf("expected Voters flag omitted for voter under HideResultsUntilClose, got %+v", voterRes.Results[0])
	}
	_, creatorRes := gw.mapPoll(ctx, hidVoted, u1.UID)
	if tot, hasTotal := creatorRes.GetTotalVoters(); !hasTotal || tot != 1 {
		t.Fatalf("expected creator TotalVoters=1, got %d (has=%v)", tot, hasTotal)
	}
	if len(creatorRes.Results) != 2 {
		t.Fatalf("expected 2 result entries for creator, got %d", len(creatorRes.Results))
	}
	if v1, hasV1 := creatorRes.Results[1].GetVoters(); !hasV1 || v1 != 0 {
		t.Fatalf("expected SetVoters(0) flag set on 0-vote option for creator, got v=%d has=%v", v1, hasV1)
	}

	// ==================== GAP-05: Repeat & Silent Scheduled Messages ====================
	schedReq := &tg.MessagesSendMessageRequest{
		Peer: inChPeer, Message: "Repeat daily", Silent: true, RandomID: 29300,
	}
	schedReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	schedReq.SetScheduleRepeatPeriod(86400)
	if _, err := callRPC(t, gw, s1, schedReq); err != nil {
		t.Fatalf("repeat scheduled MessagesSendMessage failed: %v", err)
	}
	shObj, err := callRPC(t, gw, s1, &tg.MessagesGetScheduledHistoryRequest{Peer: inChPeer})
	if err != nil {
		t.Fatalf("MessagesGetScheduledHistory failed: %v", err)
	}
	shMsgs := shObj.(*tg.MessagesMessages).Messages
	if len(shMsgs) != 1 {
		t.Fatalf("expected 1 scheduled message, got %d", len(shMsgs))
	}
	smTG := shMsgs[0].(*tg.Message)
	if rp, ok := smTG.GetScheduleRepeatPeriod(); !ok || rp != 86400 || !smTG.Silent {
		t.Fatalf("expected ScheduleRepeatPeriod=86400 and Silent=true, got rp=%d ok=%v silent=%v", rp, ok, smTG.Silent)
	}

	// ==================== GAP-06: Admin Delete Participant Reactions ====================
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendReactionRequest{
		Peer: inChPeer, MsgID: pollMsgID, Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "👍"}},
	}); err != nil {
		t.Fatalf("u2 send reaction failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: inChPeer, MsgID: pollMsgID, Participant: inPeer2,
	}); err != nil {
		t.Fatalf("MessagesDeleteParticipantReaction failed: %v", err)
	}
	waitWS(`"message.reactions_updated"`, "MTProto DeleteParticipantReaction")
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendReactionRequest{
		Peer: inChPeer, MsgID: pollMsgID, Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "🔥"}},
	}); err != nil {
		t.Fatalf("u2 send reaction 2 failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteParticipantReactionsRequest{
		Peer: inChPeer, Participant: inPeer2,
	}); err != nil {
		t.Fatalf("MessagesDeleteParticipantReactions failed: %v", err)
	}

	// ==================== GAP-07: MessageEntityFormattedDate Round-Trip ====================
	fdSend, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:    inChPeer,
		Message: "Meeting at 2026-12-31",
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityFormattedDate{
				Offset: 11, Length: 10, Date: 1798700000, ShortDate: true, DayOfWeek: true,
			},
		},
		RandomID: 29400,
	})
	if err != nil {
		t.Fatalf("send FormattedDate entity failed: %v", err)
	}
	var fdMsgID int
	for _, u := range fdSend.(*tg.Updates).Updates {
		if um, ok := u.(*tg.UpdateNewChannelMessage); ok {
			fdMsgID = um.Message.GetID()
		}
	}
	histFD, _ := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: inChPeer, Limit: 3})
	foundFD := false
	for _, m := range histFD.(*tg.MessagesChannelMessages).Messages {
		if tm, ok := m.(*tg.Message); ok && tm.Message == "Meeting at 2026-12-31" {
			for _, e := range tm.Entities {
				if fde, ok := e.(*tg.MessageEntityFormattedDate); ok && fde.Date == 1798700000 && fde.ShortDate && fde.DayOfWeek {
					foundFD = true
				}
			}
		}
	}
	if !foundFD {
		t.Fatalf("MessageEntityFormattedDate did not round-trip intact")
	}

	// ==================== GAP-08: Group Call Comments + Active Participant + Per-Call + Flag Revocation ====================
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	_ = st.UpdateSettings(ctx, curSet)
	gcCreate, err := callRPC(t, gw, s1, &tg.PhoneCreateGroupCallRequest{Peer: inChPeer, RandomID: 29500, Title: "R29 Room"})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall failed: %v", err)
	}
	gcObj := gcCreate.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	if !gcObj.MessagesEnabled {
		t.Fatalf("expected new GroupCall MessagesEnabled=true when allow_group_call_comments=true")
	}
	inGC := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}
	// Non-joined u2 MUST be rejected with GROUPCALL_JOIN_MISSING!
	if _, err := callRPC(t, gw, s2, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 295001, Message: tg.TextWithEntities{Text: "未入房"},
	}); !tgerr.Is(err, "GROUPCALL_JOIN_MISSING") {
		t.Fatalf("expected GROUPCALL_JOIN_MISSING for non-joined member, got %v", err)
	}
	// Join call -> comment succeeds!
	activeGC, _ := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
	if _, jErr := st.JoinGroupCall(ctx, activeGC.CallID, u2.UID, false, false); jErr != nil {
		t.Fatalf("JoinGroupCall u2 failed: %v", jErr)
	}
	cmSend, err := callRPC(t, gw, s2, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 29501, Message: tg.TextWithEntities{Text: "大家好！"},
	})
	if err != nil {
		t.Fatalf("PhoneSendGroupCallMessage failed: %v", err)
	}
	sentCMID := cmSend.(*tg.Updates).Updates[0].(*tg.UpdateGroupCallMessage).Message.ID
	if _, err := callRPC(t, gw, s1, &tg.PhoneDeleteGroupCallMessagesRequest{
		Call: inGC, Messages: []int{sentCMID},
	}); err != nil {
		t.Fatalf("PhoneDeleteGroupCallMessages failed: %v", err)
	}
	// Disable per-call MessagesEnabled -> GROUPCALL_MESSAGES_DISABLED!
	_ = st.SetSystemKV(ctx, "group_call_msgs_enabled:"+activeGC.CallID, "false")
	if _, err := callRPC(t, gw, s2, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 295015, Message: tg.TextWithEntities{Text: "PerCallOff"},
	}); !tgerr.Is(err, "GROUPCALL_MESSAGES_DISABLED") {
		t.Fatalf("expected GROUPCALL_MESSAGES_DISABLED when per-call disabled, got %v", err)
	}
	_ = st.SetSystemKV(ctx, "group_call_msgs_enabled:"+activeGC.CallID, "true")
	// Disable allow_group_call_comments -> GROUPCALL_MESSAGES_DISABLED_BY_ADMIN!
	curSet.Features.AllowGroupCallComments = false
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, s2, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 29502, Message: tg.TextWithEntities{Text: "Blocked"},
	}); !tgerr.Is(err, "GROUPCALL_MESSAGES_DISABLED_BY_ADMIN") {
		t.Fatalf("expected GROUPCALL_MESSAGES_DISABLED_BY_ADMIN, got %v", err)
	}
	// Disable allow_group_call (with comments=true) -> GROUPCALL_FORBIDDEN!
	curSet.Features.AllowGroupCallComments = true
	curSet.Features.AllowGroupCall = false
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, s2, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 29503, Message: tg.TextWithEntities{Text: "CallOff"},
	}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
		t.Fatalf("expected GROUPCALL_FORBIDDEN when allow_group_call=false, got %v", err)
	}

	// ==================== GAP-09: UsersSuggestBirthday ====================
	bday := tg.Birthday{Day: 10, Month: 10}
	bday.SetYear(1998)
	bdayUpds, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday})
	if err != nil {
		t.Fatalf("UsersSuggestBirthday failed: %v", err)
	}
	svcAction := bdayUpds.(*tg.Updates).Updates[0].(*tg.UpdateNewMessage).Message.(*tg.MessageService).Action.(*tg.MessageActionSuggestBirthday)
	if svcAction.Birthday.Day != 10 || svcAction.Birthday.Month != 10 {
		t.Fatalf("unexpected MessageActionSuggestBirthday: %+v", svcAction)
	}

	// ==================== GAP-17: Private AI (Real mockAI + SSRF + AccessHash + Recalled + AppConfig + Limits) ====================
	kvOff := appConfigKV(t, gw, s1)
	if v, ok := kvOff["ai_compose_enabled"].(*tg.JSONBool); !ok || v.Value {
		t.Fatalf("expected ai_compose_enabled=false by default, got %#v", kvOff["ai_compose_enabled"])
	}
	// Admin non-bypass when allow_ai_tools=false!
	if _, err := callRPC(t, gw, sAdmin, &tg.MessagesComposeMessageWithAIRequest{
		Text: tg.TextWithEntities{Text: "admin bypass attempt"}, Proofread: true,
	}); !tgerr.Is(err, "AI_DISABLED_BY_ADMIN") {
		t.Fatalf("SECURITY REGRESSION: admin bypassed allow_ai_tools=false, got %v", err)
	}

	var lastAIMsgCount int
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]string `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastAIMsgCount = len(body.Messages)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"MTProto AI Output"}}]}`))
	}))
	defer mockAI.Close()

	// Point at mockAI while allowLocalProxyTargetsForTest == false -> MUST block with AI_ENDPOINT_INVALID!
	curSet.Features.AllowAITools = true
	curSet.AIAPIURL = mockAI.URL + "/v1"
	curSet.AIAPIKey = "sk-r29-mtp-key"
	curSet.AIRPMLimit = 5
	curSet.AIDailyLimit = 6
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, s1, &tg.MessagesComposeMessageWithAIRequest{
		Text: tg.TextWithEntities{Text: "ssrf test"}, Proofread: true,
	}); !tgerr.Is(err, "AI_ENDPOINT_INVALID") {
		t.Fatalf("SECURITY REGRESSION: expected AI_ENDPOINT_INVALID when allowLocalProxyTargetsForTest=false, got %v", err)
	}

	// Enable local mockAI on real apiSrv for end-to-end MTProto AI tests!
	apiSrv.SetAllowLocalProxyTargetsForTest(true)
	defer apiSrv.SetAllowLocalProxyTargetsForTest(false)

	kvOn := appConfigKV(t, gw, s1)
	if v, ok := kvOn["ai_compose_enabled"].(*tg.JSONBool); !ok || !v.Value {
		t.Fatalf("expected ai_compose_enabled=true when allow_ai_tools=true & configured, got %#v", kvOn["ai_compose_enabled"])
	}
	if v, ok := kvOn["poll_answers_max"].(*tg.JSONNumber); !ok || v.Value != 12 {
		t.Fatalf("expected poll_answers_max=12, got %#v", kvOn["poll_answers_max"])
	}
	if v, ok := kvOn["chat_participant_rank_length_max"].(*tg.JSONNumber); !ok || v.Value != 16 {
		t.Fatalf("expected chat_participant_rank_length_max=16, got %#v", kvOn["chat_participant_rank_length_max"])
	}
	if v, ok := kvOn["welcome_messages_max"].(*tg.JSONNumber); !ok || v.Value != 5 {
		t.Fatalf("expected welcome_messages_max=5, got %#v", kvOn["welcome_messages_max"])
	}
	if v, ok := kvOn["aicompose_tone_saved_limit_default"].(*tg.JSONNumber); !ok || v.Value != 20 {
		t.Fatalf("V-07 REGRESSION: expected aicompose_tone_saved_limit_default=20, got %#v", kvOn["aicompose_tone_saved_limit_default"])
	}
	if v, ok := kvOn["aicompose_tone_saved_limit_premium"].(*tg.JSONNumber); !ok || v.Value != 20 {
		t.Fatalf("V-07 REGRESSION: expected aicompose_tone_saved_limit_premium=20, got %#v", kvOn["aicompose_tone_saved_limit_premium"])
	}

	// Tone CRUD + AccessHash verification + real mockAI execution (V-05)!
	createdToneObj, err := callRPC(t, gw, s1, &tg.AicomposeCreateToneRequest{
		Title: "简报风格", Prompt: "用三点式总结", DisplayAuthor: true,
	})
	if err != nil {
		t.Fatalf("AicomposeCreateTone failed: %v", err)
	}
	createdTone := createdToneObj.(*tg.AiComposeTone)
	inTone := &tg.InputAiComposeToneID{ID: createdTone.ID, AccessHash: createdTone.AccessHash}
	badHashTone := &tg.InputAiComposeToneID{ID: createdTone.ID, AccessHash: createdTone.AccessHash ^ 0x5555}
	if _, err := callRPC(t, gw, s1, &tg.AicomposeGetToneRequest{Tone: badHashTone}); !tgerr.Is(err, "TONE_INVALID") {
		t.Fatalf("SECURITY REGRESSION: invalid AccessHash accepted on AicomposeGetTone, got %v", err)
	}
	badCompReq := &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: "bad hash"}}
	badCompReq.SetTone(badHashTone)
	if _, err := callRPC(t, gw, s1, badCompReq); !tgerr.Is(err, "TONE_INVALID") {
		t.Fatalf("SECURITY REGRESSION: invalid AccessHash accepted on MessagesComposeMessageWithAI, got %v", err)
	}

	// Real mockAI call #1: MessagesSummarizeTextRequest
	sumObj, err := callRPC(t, gw, s1, &tg.MessagesSummarizeTextRequest{Peer: inChPeer, ID: fdMsgID})
	if err != nil || sumObj.(*tg.TextWithEntities).Text != "MTProto AI Output" || lastAIMsgCount != 2 {
		t.Fatalf("real mockAI MessagesSummarizeText failed: err=%v res=%#v msgCount=%d", err, sumObj, lastAIMsgCount)
	}
	// Recall message -> MessagesSummarizeTextRequest MUST fail with MESSAGE_ID_INVALID!
	fdGoID := gw.idMap.ResolveGoMsgID(fdMsgID)
	_ = st.MarkMessageRecalled(ctx, fdGoID, u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSummarizeTextRequest{Peer: inChPeer, ID: fdMsgID}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("SECURITY REGRESSION: MessagesSummarizeText accepted recalled message, got %v", err)
	}
	// Expired message -> MessagesSummarizeTextRequest MUST fail with MESSAGE_ID_INVALID!
	expAt := time.Now().UTC().Add(-time.Minute)
	expGoID := "m_r29_mtp_expired"
	expTGID := gw.idMap.MsgID(expGoID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: expGoID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"expired secret"}`,
		TGMsgID: expTGID, ExpiresAt: &expAt, CreatedAt: time.Now().UTC().Add(-time.Hour),
	})
	if _, err := callRPC(t, gw, s1, &tg.MessagesSummarizeTextRequest{Peer: inChPeer, ID: expTGID}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("SECURITY REGRESSION: MessagesSummarizeText accepted expired message, got %v", err)
	}
	// PreHistoryHidden message before member joined -> MessagesSummarizeTextRequest MUST fail with MESSAGE_ID_INVALID!
	phGrp := &models.Group{
		GroupID: "g_r29_mtp_prehist", Name: "PreHist Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, PreHistoryHidden: true, MemberUIDs: []string{u1.UID},
	}
	_ = st.CreateGroup(ctx, phGrp)
	phGoID := "m_r29_mtp_prehist_old"
	phTGID := gw.idMap.MsgID(phGoID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: phGoID, ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"prehistory secret"}`,
		TGMsgID: phTGID, CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
	})
	_ = st.AddGroupMembers(ctx, phGrp.GroupID, []string{u2.UID})
	phChID := gw.idMap.GroupID(ctx, st, phGrp.GroupID)
	phInPeer := &tg.InputPeerChannel{ChannelID: phChID, AccessHash: gw.idMap.AccessHash("channel", phChID)}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSummarizeTextRequest{Peer: phInPeer, ID: phTGID}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("SECURITY REGRESSION: MessagesSummarizeText accepted PreHistoryHidden message, got %v", err)
	}

	// Real mockAI call #2: MessagesComposeMessageWithAIRequest with valid InputAiComposeToneID
	compReq := &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: "draft message"}, Proofread: true}
	compReq.SetTone(inTone)
	compObj, err := callRPC(t, gw, s1, compReq)
	if err != nil || compObj.(*tg.MessagesComposedMessageWithAI).ResultText.Text != "MTProto AI Output" || lastAIMsgCount != 2 {
		t.Fatalf("real mockAI MessagesComposeMessageWithAI failed: err=%v res=%#v msgCount=%d", err, compObj, lastAIMsgCount)
	}
	// Real mockAI call #3: AicomposeGetToneExampleRequest
	exObj, err := callRPC(t, gw, s1, &tg.AicomposeGetToneExampleRequest{Tone: inTone, Num: 0})
	if err != nil || exObj.(*tg.AiComposeToneExample).To.Text != "MTProto AI Output" {
		t.Fatalf("real mockAI AicomposeGetToneExample failed: err=%v res=%#v", err, exObj)
	}
	// Calls #4, #5 succeed -> call #6 hits 5/min RPM limit (FLOOD_WAIT_60)!
	for i := 4; i <= 5; i++ {
		if _, err := callRPC(t, gw, s1, &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: fmt.Sprintf("burst %d", i)}, Proofread: true}); err != nil {
			t.Fatalf("AI burst call #%d failed: %v", i, err)
		}
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: "burst 6"}, Proofread: true}); err == nil {
		t.Fatalf("expected FLOOD_WAIT_60 on 6th call in 1 min, got nil")
	} else if floodErr, ok := tgerr.As(err); !ok || floodErr.Type != "FLOOD_WAIT" || floodErr.Argument != 60 {
		t.Fatalf("expected FLOOD_WAIT (60) on 6th call in 1 min, got %v", err)
	}
	// Daily limit test with u2 (dailyLimit=2 -> 3rd call hits AI_DAILY_LIMIT_EXCEEDED!)
	curSet.AIRPMLimit = 20
	curSet.AIDailyLimit = 2
	_ = st.UpdateSettings(ctx, curSet)
	for i := 1; i <= 2; i++ {
		if _, err := callRPC(t, gw, s2, &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: "u2 daily"}, Proofread: true}); err != nil {
			t.Fatalf("u2 AI daily #%d failed: %v", i, err)
		}
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesComposeMessageWithAIRequest{Text: tg.TextWithEntities{Text: "u2 daily 3"}, Proofread: true}); !tgerr.Is(err, "AI_DAILY_LIMIT_EXCEEDED") {
		t.Fatalf("expected AI_DAILY_LIMIT_EXCEEDED on 3rd daily call, got %v", err)
	}

	if _, err := callRPC(t, gw, s1, &tg.AicomposeGetTonesRequest{Hash: 0}); err != nil {
		t.Fatalf("AicomposeGetTones failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.AicomposeGetToneRequest{Tone: inTone}); err != nil {
		t.Fatalf("AicomposeGetTone failed: %v", err)
	}
	updToneReq := &tg.AicomposeUpdateToneRequest{Tone: inTone}
	updToneReq.SetTitle("高管简报")
	if _, err := callRPC(t, gw, s1, updToneReq); err != nil {
		t.Fatalf("AicomposeUpdateTone failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.AicomposeSaveToneRequest{Tone: inTone, Unsave: false}); err != nil {
		t.Fatalf("AicomposeSaveTone failed: %v", err)
	}
	styleReq := &tg.AicomposeSetChatStyleRequest{Peer: inChPeer}
	styleReq.SetStyle(tg.InputAiComposeStyle{Proofread: true})
	if _, err := callRPC(t, gw, s1, styleReq); err != nil {
		t.Fatalf("AicomposeSetChatStyle failed: %v", err)
	}
	if styleSaved, sErr := st.GetAIChatStyle(ctx, u1.UID, fmt.Sprintf("%d:%s", models.ChannelTypeGroup, grp.GroupID)); sErr != nil || !strings.Contains(styleSaved, "proofread") {
		t.Fatalf("expected MTProto SetChatStyle stored in ai_chat_styles, got err=%v val=%q", sErr, styleSaved)
	}
	if _, err := callRPC(t, gw, s1, &tg.AicomposeDeleteToneRequest{Tone: inTone}); err != nil {
		t.Fatalf("AicomposeDeleteTone failed: %v", err)
	}

	// ==================== GAP-20: Account Takeout DLP & Session Binding (V-03) ====================
	callWithTakeout := func(sess *liveSession, tkID int64, inner bin.Encoder) (bin.Encoder, error) {
		var b bin.Buffer
		b.PutID(tg.InvokeWithTakeoutRequestTypeID)
		b.PutLong(tkID)
		if err := inner.Encode(&b); err != nil {
			t.Fatalf("encode inner takeout rpc: %v", err)
		}
		return gw.dispatchRPC(&reqCtx{ctx: ctx, session: sess, buf: &b}, tg.InvokeWithTakeoutRequestTypeID)
	}

	// 1. allow_media_download=false -> 403 TAKEOUT_DISABLED_BY_ADMIN
	curSet.Features.AllowMediaDownload = false
	curSet.Features.GlobalProtectContent = false
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{Contacts: true}); !tgerr.Is(err, "TAKEOUT_DISABLED_BY_ADMIN") {
		t.Fatalf("V-03 REGRESSION: expected TAKEOUT_DISABLED_BY_ADMIN when allow_media_download=false, got %v", err)
	}
	// 2. allow_media_download=true && global_protect_content=true -> 403 TAKEOUT_DISABLED_BY_ADMIN
	curSet.Features.AllowMediaDownload = true
	curSet.Features.GlobalProtectContent = true
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{Contacts: true}); !tgerr.Is(err, "TAKEOUT_DISABLED_BY_ADMIN") {
		t.Fatalf("V-03 REGRESSION: expected TAKEOUT_DISABLED_BY_ADMIN when global_protect_content=true, got %v", err)
	}
	// 3. Both allowed -> init succeeds
	curSet.Features.AllowMediaDownload = true
	curSet.Features.GlobalProtectContent = false
	_ = st.UpdateSettings(ctx, curSet)
	tkObj, err := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{Contacts: true, MessageUsers: true})
	if err != nil || tkObj.(*tg.AccountTakeout).ID == 0 {
		t.Fatalf("AccountInitTakeoutSession failed: err=%v obj=%#v", err, tkObj)
	}
	s1TkID := tkObj.(*tg.AccountTakeout).ID
	// 4. Forged takeoutID -> 400 TAKEOUT_INVALID
	if _, err := callWithTakeout(s1, s1TkID+1, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("expected TAKEOUT_INVALID for forged takeoutID, got %v", err)
	}
	// 5. Cross-user takeoutID -> 400 TAKEOUT_INVALID
	if _, err := callWithTakeout(s2, s1TkID, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("expected TAKEOUT_INVALID for cross-user takeoutID, got %v", err)
	}
	// 6. Owner with valid takeoutID -> succeeds!
	if _, err := callWithTakeout(s1, s1TkID, &tg.HelpGetConfigRequest{}); err != nil {
		t.Fatalf("InvokeWithTakeout valid owner failed: %v", err)
	}
	// 7. Mid-session live revocation (global_protect_content=true) -> 403 TAKEOUT_DISABLED_BY_ADMIN & evicted!
	curSet.Features.GlobalProtectContent = true
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callWithTakeout(s1, s1TkID, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_DISABLED_BY_ADMIN") {
		t.Fatalf("expected TAKEOUT_DISABLED_BY_ADMIN on live revocation, got %v", err)
	}
	curSet.Features.GlobalProtectContent = false
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callWithTakeout(s1, s1TkID, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("expected revoked takeout session to be evicted (TAKEOUT_INVALID), got %v", err)
	}
	// 8. Per-user cap (2): init 3 sessions -> 1st evicted, 2nd & 3rd valid, finish clears them!
	tk1 := func() int64 { o, _ := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{}); return o.(*tg.AccountTakeout).ID }()
	tk2 := func() int64 { o, _ := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{}); return o.(*tg.AccountTakeout).ID }()
	tk3 := func() int64 { o, _ := callRPC(t, gw, s1, &tg.AccountInitTakeoutSessionRequest{}); return o.(*tg.AccountTakeout).ID }()
	if _, err := callWithTakeout(s1, tk1, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("expected oldest takeout session beyond per-user cap 2 to be evicted, got %v", err)
	}
	if _, err := callWithTakeout(s1, tk2, &tg.HelpGetConfigRequest{}); err != nil {
		t.Fatalf("expected tk2 active, got %v", err)
	}
	if _, err := callWithTakeout(s1, tk3, &tg.HelpGetConfigRequest{}); err != nil {
		t.Fatalf("expected tk3 active, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.AccountFinishTakeoutSessionRequest{Success: true}); err != nil {
		t.Fatalf("AccountFinishTakeoutSession failed: %v", err)
	}
	if _, err := callWithTakeout(s1, tk3, &tg.HelpGetConfigRequest{}); !tgerr.Is(err, "TAKEOUT_INVALID") {
		t.Fatalf("expected TAKEOUT_INVALID after AccountFinishTakeoutSession, got %v", err)
	}

	// ==================== Contract D: LangPack v12 Exact 10 Locked Entries (9 JSON Base Keys) ====================
	expectedFlat := map[string]string{
		"lng_settings_power_avatars":  "暂停动态头像",
		"lng_dialogs_select":          "选择会话",
		"lng_dialogs_batch_archive":   "归档",
		"lng_dialogs_batch_unarchive": "取消归档",
		"lng_dialogs_batch_mute":      "静音",
		"lng_dialogs_batch_unmute":    "取消静音",
		"lng_dialogs_batch_delete":    "删除",
		"lng_export_topic":            "导出话题记录",
	}
	contractDKeys := []string{
		"lng_settings_power_avatars",
		"lng_dialogs_select",
		"lng_dialogs_selected_count",
		"lng_dialogs_batch_archive",
		"lng_dialogs_batch_unarchive",
		"lng_dialogs_batch_mute",
		"lng_dialogs_batch_unmute",
		"lng_dialogs_batch_delete",
		"lng_export_topic",
	}
	lpStrsRes, err := callRPC(t, gw, s1, &tg.LangpackGetStringsRequest{
		LangPack: "tdesktop", LangCode: "zh-hans", Keys: contractDKeys,
	})
	if err != nil {
		t.Fatalf("LangpackGetStrings failed: %v", err)
	}
	vec := lpStrsRes.(*tg.LangPackStringClassVector)
	if len(vec.Elems) != len(contractDKeys) {
		t.Fatalf("expected %d Contract D base keys, got %d", len(contractDKeys), len(vec.Elems))
	}
	seenPlural := false
	seenFlat := 0
	for _, elem := range vec.Elems {
		switch s := elem.(type) {
		case *tg.LangPackString:
			want, ok := expectedFlat[s.Key]
			if !ok || s.Value != want {
				t.Fatalf("Contract D flat key %q mismatch: got %q want %q", s.Key, s.Value, want)
			}
			low := strings.ToLower(s.Value)
			if strings.Contains(low, "telegram") || strings.Contains(low, "cocoon") || strings.Contains(low, "premium") || strings.Contains(low, "stars") {
				t.Fatalf("Contract D forbidden term leaked in %s: %q", s.Key, s.Value)
			}
			seenFlat++
		case *tg.LangPackStringPluralized:
			if s.Key != "lng_dialogs_selected_count" {
				t.Fatalf("unexpected plural key %q", s.Key)
			}
			oneVal, hasOne := s.GetOneValue()
			if !hasOne || oneVal != "已选 {count} 个会话" || s.OtherValue != "已选 {count} 个会话" {
				t.Fatalf("Contract D plural key lng_dialogs_selected_count mismatch: one=%q (has=%v) other=%q", oneVal, hasOne, s.OtherValue)
			}
			seenPlural = true
		default:
			t.Fatalf("unexpected LangPackStringClass element %T", elem)
		}
	}
	if seenFlat != len(expectedFlat) || !seenPlural {
		t.Fatalf("Contract D verification incomplete: flat=%d/%d plural=%v", seenFlat, len(expectedFlat), seenPlural)
	}
}

func TestRound29_R3_SecurityRemediations_P1_And_P2(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92951, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92952, "test02", "Test123456!")
	malloryHash, err := bcrypt.GenerateFromPassword([]byte("Mallory123!"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	if err := st.CreateUser(ctx, &models.User{
		UID:          "u_r29_r3_mallory",
		Username:     "r29r3mallory",
		Nickname:     "Mallory",
		PasswordHash: string(malloryHash),
		Role:         "user",
		Status:       "active",
	}); err != nil {
		t.Fatalf("CreateUser mallory: %v", err)
	}
	s3, u3 := signInTestSession(t, gw, 92953, "r29r3mallory", "Mallory123!")

	privGrp := &models.Group{
		GroupID:    "g_r29_r3_priv",
		Name:       "Private Sec Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
	}
	if err := st.CreateGroup(ctx, privGrp); err != nil {
		t.Fatalf("CreateGroup privGrp: %v", err)
	}
	privChID := gw.idMap.GroupID(ctx, st, privGrp.GroupID)
	privPeer := &tg.InputPeerChannel{ChannelID: privChID, AccessHash: gw.idMap.AccessHash("channel", privChID)}

	u1WSCh := apiSrv.Hub().RegisterMockOnlineForTest(u1.UID, "r29_r3_ws_u1", []string{privGrp.GroupID})

	// u1 posts message in private group, u2 reacts.
	sentObj, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: privPeer, Message: "private group secret", RandomID: 29901,
	})
	if err != nil {
		t.Fatalf("u1 send private msg: %v", err)
	}
	var privMsgID int
	for _, u := range sentObj.(*tg.Updates).Updates {
		if um, ok := u.(*tg.UpdateNewChannelMessage); ok {
			privMsgID = um.Message.GetID()
		}
	}
	if privMsgID == 0 {
		t.Fatalf("failed to capture privMsgID")
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendReactionRequest{
		Peer: privPeer, MsgID: privMsgID, Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "🔥"}},
	}); err != nil {
		t.Fatalf("u2 send reaction: %v", err)
	}
	// Drain initial WS events before testing negative non-member calls.
	for len(u1WSCh) > 0 {
		<-u1WSCh
	}

	// ==================== R2 P1-1: GAP-06 Reaction Delete Access & Hidden-Message Guard ====================
	// 1. Non-member Mallory calling single reaction delete with Participant=InputPeerSelf MUST return 403 CHANNEL_PRIVATE,
	// leak ZERO reactions, and trigger ZERO WS broadcasts!
	if res, err := callRPC(t, gw, s3, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: privMsgID, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") || res != nil {
		t.Fatalf("R2 P1-1 REGRESSION: non-member single reaction self-delete expected 403 CHANNEL_PRIVATE, got res=%#v err=%v", res, err)
	}
	// 2. Non-member Mallory calling bulk reaction delete with Participant=InputPeerSelf MUST return 403 CHANNEL_PRIVATE!
	if res, err := callRPC(t, gw, s3, &tg.MessagesDeleteParticipantReactionsRequest{
		Peer: privPeer, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") || res != nil {
		t.Fatalf("R2 P1-1 REGRESSION: non-member bulk reaction self-delete expected 403 CHANNEL_PRIVATE, got res=%#v err=%v", res, err)
	}
	select {
	case leaked := <-u1WSCh:
		t.Fatalf("R2 P1-1 REGRESSION: rejected non-member reaction delete broadcasted WS event: %s", string(leaked))
	case <-time.After(80 * time.Millisecond):
	}
	goPrivMsgID := gw.idMap.ResolveGoMsgID(privMsgID)
	if reacts, _ := st.GetReactions(ctx, goPrivMsgID); len(reacts["🔥"]) != 1 {
		t.Fatalf("R2 P1-1 REGRESSION: u2 reaction altered by rejected non-member call: %+v", reacts)
	}

	// 3. PreHistoryHidden / expired message non-admin self-delete MUST return 400 MESSAGE_ID_INVALID (zero reaction leak)!
	phGrp := &models.Group{
		GroupID: "g_r29_r3_ph", Name: "PH React Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, PreHistoryHidden: true, MemberUIDs: []string{u1.UID},
	}
	_ = st.CreateGroup(ctx, phGrp)
	phGoMsgID := "m_r29_r3_ph_old"
	phTGMsgID := gw.idMap.MsgID(phGoMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: phGoMsgID, ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"prehistory msg"}`,
		TGMsgID: phTGMsgID, CreatedAt: time.Now().UTC().Add(-15 * time.Minute),
	})
	_, _ = st.ToggleReaction(ctx, phGoMsgID, u1.UID, "👍")
	_ = st.AddGroupMembers(ctx, phGrp.GroupID, []string{u2.UID})
	phChID := gw.idMap.GroupID(ctx, st, phGrp.GroupID)
	phPeer := &tg.InputPeerChannel{ChannelID: phChID, AccessHash: gw.idMap.AccessHash("channel", phChID)}
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: phPeer, MsgID: phTGMsgID, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("R2 P1-1 REGRESSION: PreHistoryHidden self-delete expected 400 MESSAGE_ID_INVALID, got %v", err)
	}
	// Expired message non-admin self-delete MUST return 400 MESSAGE_ID_INVALID!
	expAt := time.Now().UTC().Add(-time.Minute)
	expGoID := "m_r29_r3_exp_react"
	expTGID := gw.idMap.MsgID(expGoID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: expGoID, ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"expired msg"}`,
		TGMsgID: expTGID, ExpiresAt: &expAt, CreatedAt: time.Now().UTC().Add(-time.Hour),
	})
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: expTGID, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("R2 P1-1 REGRESSION: expired message self-delete expected 400 MESSAGE_ID_INVALID, got %v", err)
	}

	// 4. Banned member calling single/bulk reaction delete with self MUST return 403 CHANNEL_PRIVATE!
	_ = st.AddGroupBan(ctx, privGrp.GroupID, u2.UID)
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: privMsgID, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("R2 P1-1 REGRESSION: banned member single reaction self-delete expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionsRequest{
		Peer: privPeer, Participant: &tg.InputPeerSelf{},
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("R2 P1-1 REGRESSION: banned member bulk reaction self-delete expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	_ = st.RemoveGroupBan(ctx, privGrp.GroupID, u2.UID)

	// ==================== R2 P1-2: GAP-20 InvokeWithTakeout + MessageContainer Wire-Path Guard ====================
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowMediaDownload = true
	curSet.Features.GlobalProtectContent = false
	_ = st.UpdateSettings(ctx, curSet)

	ls, ak, clientMC, closePipe := attachLivePushPipe(t, gw, u1.UID, 92980)
	defer closePipe()

	tkObj, err := callRPC(t, gw, ls, &tg.AccountInitTakeoutSessionRequest{Contacts: true})
	if err != nil || tkObj.(*tg.AccountTakeout).ID == 0 {
		t.Fatalf("AccountInitTakeoutSession failed: err=%v obj=%#v", err, tkObj)
	}
	validTkID := tkObj.(*tg.AccountTakeout).ID
	forgedTkID := validTkID + 777

	readWireRPCError := func(wantMsgID int64) *mt.RPCError {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			buf := readPushedTL(t, gw, ak, clientMC, time.Until(deadline))
			id, err := buf.PeekID()
			if err != nil {
				continue
			}
			if id == proto.ResultTypeID {
				var res proto.Result
				if err := res.Decode(buf); err == nil && res.RequestMessageID == wantMsgID {
					_, rpcErr := decodeStage1RPCResult(res.Result)
					return rpcErr
				}
			}
		}
		t.Fatalf("timed out waiting for wire RPCError for msgID=%d", wantMsgID)
		return nil
	}

	encodeContainer := func(inner bin.Encoder, childMsgID int64) []byte {
		var innerBuf bin.Buffer
		if err := inner.Encode(&innerBuf); err != nil {
			t.Fatalf("encode container inner: %v", err)
		}
		cont := &proto.MessageContainer{
			Messages: []proto.Message{
				{ID: childMsgID, SeqNo: 1, Bytes: len(innerBuf.Buf), Body: innerBuf.Buf},
			},
		}
		var cb bin.Buffer
		if err := cont.Encode(&cb); err != nil {
			t.Fatalf("encode MessageContainer: %v", err)
		}
		return cb.Buf
	}

	wrapTakeoutRaw := func(tkID int64, rawInner []byte) *bin.Buffer {
		b := &bin.Buffer{}
		b.PutID(tg.InvokeWithTakeoutRequestTypeID)
		b.PutLong(tkID)
		b.Put(rawInner)
		return b
	}

	dispatchWire := func(msgID int64, payload *bin.Buffer) *mt.RPCError {
		t.Helper()
		if err := gw.dispatchEnvelope(&reqCtx{
			ctx:        ctx,
			session:    ls,
			reqConn:    ls.getConn(),
			msgID:      msgID,
			buf:        payload,
			rpcTracker: newConnRPCTracker(),
		}); err != nil {
			t.Fatalf("dispatchEnvelope(msgID=%d) returned transport err: %v", msgID, err)
		}
		return readWireRPCError(msgID)
	}

	// 1. InvokeWithTakeout(forgedID, MessageContainer([HelpGetConfigRequest])) -> 400 TAKEOUT_INVALID
	if rpcErr := dispatchWire(929101, wrapTakeoutRaw(forgedTkID, encodeContainer(&tg.HelpGetConfigRequest{}, 929102))); rpcErr == nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "TAKEOUT_INVALID" {
		t.Fatalf("R2 P1-2 REGRESSION: forgedID+MessageContainer expected 400 TAKEOUT_INVALID, got %+v", rpcErr)
	}
	// 2. InvokeWithTakeout(validID, MessageContainer([HelpGetConfigRequest])) -> 400 TAKEOUT_INVALID
	if rpcErr := dispatchWire(929103, wrapTakeoutRaw(validTkID, encodeContainer(&tg.HelpGetConfigRequest{}, 929104))); rpcErr == nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "TAKEOUT_INVALID" {
		t.Fatalf("R2 P1-2 REGRESSION: validID+MessageContainer expected 400 TAKEOUT_INVALID, got %+v", rpcErr)
	}
	// 3. InvokeWithTakeout(validID, GZIP(MessageContainer([HelpGetConfigRequest]))) -> 400 TAKEOUT_INVALID
	{
		contBytes := encodeContainer(&tg.HelpGetConfigRequest{}, 929106)
		var gzBytes bytes.Buffer
		gzw := gzip.NewWriter(&gzBytes)
		_, _ = gzw.Write(contBytes)
		_ = gzw.Close()
		var gzBuf bin.Buffer
		gzBuf.PutID(proto.GZIPTypeID)
		gzBuf.PutBytes(gzBytes.Bytes())
		if rpcErr := dispatchWire(929105, wrapTakeoutRaw(validTkID, gzBuf.Buf)); rpcErr == nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "TAKEOUT_INVALID" {
			t.Fatalf("R2 P1-2 REGRESSION: validID+GZIP(MessageContainer) expected 400 TAKEOUT_INVALID, got %+v", rpcErr)
		}
	}
	// 4. InvokeWithTakeout(validID, InvokeWithTakeout(validID, HelpGetConfigRequest)) -> 400 TAKEOUT_INVALID
	{
		var cfgBuf bin.Buffer
		_ = (&tg.HelpGetConfigRequest{}).Encode(&cfgBuf)
		nested := wrapTakeoutRaw(validTkID, wrapTakeoutRaw(validTkID, cfgBuf.Buf).Buf)
		if rpcErr := dispatchWire(929107, nested); rpcErr == nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "TAKEOUT_INVALID" {
			t.Fatalf("R2 P1-2 REGRESSION: nested InvokeWithTakeout expected 400 TAKEOUT_INVALID, got %+v", rpcErr)
		}
	}
	// 5. InvokeWithTakeout(revokedID, HelpGetConfigRequest) via dispatchEnvelope -> 403 TAKEOUT_DISABLED_BY_ADMIN & evicted!
	{
		curSet.Features.GlobalProtectContent = true
		_ = st.UpdateSettings(ctx, curSet)
		var cfgBuf bin.Buffer
		_ = (&tg.HelpGetConfigRequest{}).Encode(&cfgBuf)
		if rpcErr := dispatchWire(929108, wrapTakeoutRaw(validTkID, cfgBuf.Buf)); rpcErr == nil || rpcErr.ErrorCode != 403 || rpcErr.ErrorMessage != "TAKEOUT_DISABLED_BY_ADMIN" {
			t.Fatalf("R2 P1-2 REGRESSION: revoked takeout via dispatchEnvelope expected 403 TAKEOUT_DISABLED_BY_ADMIN, got %+v", rpcErr)
		}
		curSet.Features.GlobalProtectContent = false
		_ = st.UpdateSettings(ctx, curSet)
		var cfgBuf2 bin.Buffer
		_ = (&tg.HelpGetConfigRequest{}).Encode(&cfgBuf2)
		if rpcErr := dispatchWire(929109, wrapTakeoutRaw(validTkID, cfgBuf2.Buf)); rpcErr == nil || rpcErr.ErrorCode != 400 || rpcErr.ErrorMessage != "TAKEOUT_INVALID" {
			t.Fatalf("R2 P1-2 REGRESSION: evicted takeout session via dispatchEnvelope expected 400 TAKEOUT_INVALID, got %+v", rpcErr)
		}
	}

	// ==================== R2 P1-3: GAP-17 MTProto aicompose.setChatStyle Access & DM Block Guard ====================
	curSet.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, curSet)

	// 1. Non-member Mallory calling AicomposeSetChatStyle on private group -> 403 CHANNEL_PRIVATE, nothing written!
	styleReqPriv := &tg.AicomposeSetChatStyleRequest{Peer: privPeer}
	styleReqPriv.SetStyle(tg.InputAiComposeStyle{Proofread: true})
	if _, err := callRPC(t, gw, s3, styleReqPriv); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("R2 P1-3 REGRESSION: non-member AicomposeSetChatStyle expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	if stored, _ := st.GetAIChatStyle(ctx, u3.UID, fmt.Sprintf("%d:%s", models.ChannelTypeGroup, privGrp.GroupID)); stored != "" {
		t.Fatalf("R2 P1-3 REGRESSION: ai_chat_styles written for non-member private group: %q", stored)
	}
	// 2. Blocked DM peer -> 403 USER_IS_BLOCKED!
	_ = st.BlockUser(ctx, u1.UID, u3.UID)
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	inPeerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	styleReqDM := &tg.AicomposeSetChatStyleRequest{Peer: inPeerU1}
	styleReqDM.SetStyle(tg.InputAiComposeStyle{Emojify: true})
	if _, err := callRPC(t, gw, s3, styleReqDM); !tgerr.Is(err, "USER_IS_BLOCKED") {
		t.Fatalf("R2 P1-3 REGRESSION: blocked DM peer AicomposeSetChatStyle expected 403 USER_IS_BLOCKED, got %v", err)
	}
	if stored, _ := st.GetAIChatStyle(ctx, u3.UID, fmt.Sprintf("%d:%s", models.ChannelTypePerson, u1.UID)); stored != "" {
		t.Fatalf("R2 P1-3 REGRESSION: ai_chat_styles written for blocked DM peer: %q", stored)
	}

	// ==================== Bonus Sec P2-3: SRP Salt Upper Cap (<= 256 bytes) ====================
	overSalt := make([]byte, 257)
	validSalt := make([]byte, 16)
	_, _ = rand.Read(overSalt)
	_, _ = rand.Read(validSalt)
	if _, err := callRPC(t, gw, s3, &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{},
		NewSettings: tg.AccountPasswordInputSettings{
			NewAlgo: &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
				Salt1: overSalt, Salt2: validSalt, G: models.TelegramSRPG, P: models.TelegramSRPPrime(),
			},
			NewPasswordHash: make([]byte, 256),
		},
	}); !tgerr.Is(err, "NEW_SALT_INVALID") {
		t.Fatalf("Sec P2-3 REGRESSION: Salt1 > 256 bytes expected NEW_SALT_INVALID, got %v", err)
	}

	// ==================== Bonus Sec P2-4a: Kicked Group Call Creator Loses Delete Moderation ====================
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	_ = st.UpdateSettings(ctx, curSet)
	callGrp := &models.Group{
		GroupID: "g_r29_r3_call", Name: "Call Kick Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID},
	}
	_ = st.CreateGroup(ctx, callGrp)
	_ = st.SetGroupAdmin(ctx, callGrp.GroupID, u2.UID, u1.UID, "admin", map[string]bool{"manage_call": true}, "")
	callChID := gw.idMap.GroupID(ctx, st, callGrp.GroupID)
	callPeer := &tg.InputPeerChannel{ChannelID: callChID, AccessHash: gw.idMap.AccessHash("channel", callChID)}
	gcCreate, err := callRPC(t, gw, s2, &tg.PhoneCreateGroupCallRequest{Peer: callPeer, RandomID: 29950, Title: "Kick Test"})
	if err != nil {
		t.Fatalf("u2 PhoneCreateGroupCall failed: %v", err)
	}
	gcTG := gcCreate.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inGC := &tg.InputGroupCall{ID: gcTG.ID, AccessHash: gcTG.AccessHash}
	activeGC, _ := st.GetActiveGroupCallByGroup(ctx, callGrp.GroupID)
	_, _ = st.JoinGroupCall(ctx, activeGC.CallID, u1.UID, false, false)
	u1Comment, err := callRPC(t, gw, s1, &tg.PhoneSendGroupCallMessageRequest{
		Call: inGC, RandomID: 29951, Message: tg.TextWithEntities{Text: "owner comment"},
	})
	if err != nil {
		t.Fatalf("u1 send group call comment: %v", err)
	}
	u1CMID := u1Comment.(*tg.Updates).Updates[0].(*tg.UpdateGroupCallMessage).Message.ID
	// Kick & ban u2 (the call creator) from group -> u2 MUST NOT be able to delete comments!
	_ = st.RemoveGroupMember(ctx, callGrp.GroupID, u2.UID)
	_ = st.AddGroupBan(ctx, callGrp.GroupID, u2.UID)
	if _, err := callRPC(t, gw, s2, &tg.PhoneDeleteGroupCallMessagesRequest{
		Call: inGC, Messages: []int{u1CMID},
	}); !tgerr.Is(err, "GROUPCALL_FORBIDDEN") {
		t.Fatalf("Sec P2-4a REGRESSION: kicked/banned call creator expected 403 GROUPCALL_FORBIDDEN, got %v", err)
	}

	// ==================== Bonus Logic P2-3: MTProto Add/DeletePollAnswer Creator-Scoped WS Refresh ====================
	for len(u1WSCh) > 0 {
		<-u1WSCh
	}
	hidPoll := &models.Poll{
		PollID: "poll_r29_r3_hide_ws", MessageID: "m_r29_r3_hide_ws", ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: u1.UID, Question: "Hidden Creator WS Poll", OpenAnswers: true, HideResultsUntilClose: true,
		Options: []models.PollOption{{Index: 0, Text: "Yes"}, {Index: 1, Text: "No"}},
	}
	hidTGMsgID := gw.idMap.MsgID(hidPoll.MessageID)
	_ = st.CreatePoll(ctx, hidPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: hidPoll.MessageID, ChannelID: privGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypePoll,
		PayloadJSON: fmt.Sprintf(`{"type":13,"poll_id":%q,"poll":{"poll_id":%q}}`, hidPoll.PollID, hidPoll.PollID),
		TGMsgID:     hidTGMsgID, CreatedAt: time.Now().UTC(),
	})
	_, _ = st.VotePoll(ctx, hidPoll.PollID, u2.UID, []int{0})
	if _, err := callRPC(t, gw, s2, &tg.MessagesAddPollAnswerRequest{
		Peer: privPeer, MsgID: hidTGMsgID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Maybe"}},
	}); err != nil {
		t.Fatalf("u2 MessagesAddPollAnswer failed: %v", err)
	}
	waitCreatorCount := func(op string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case raw := <-u1WSCh:
				s := string(raw)
				if strings.Contains(s, hidPoll.PollID) && strings.Contains(s, `"total_voters":1`) {
					return
				}
			case <-deadline:
				t.Fatalf("Logic P2-3 REGRESSION: timed out waiting for creator-scoped WS event with total_voters=1 on %s", op)
			}
		}
	}
	waitCreatorCount("MessagesAddPollAnswer")
	for len(u1WSCh) > 0 {
		<-u1WSCh
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeletePollAnswerRequest{
		Peer: privPeer, MsgID: hidTGMsgID, Option: []byte("2"),
	}); err != nil {
		t.Fatalf("u2 MessagesDeletePollAnswer failed: %v", err)
	}
	waitCreatorCount("MessagesDeletePollAnswer")
}

func TestRound29_R4_SecurityRemediations_P1_And_Siblings(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92961, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 92962, "test02", "Test123456!")

	mkUser := func(uid, username, nick string, ak int64) (*liveSession, *models.User) {
		h, err := bcrypt.GenerateFromPassword([]byte("Pass123456!"), bcrypt.MinCost)
		if err != nil {
			t.Fatalf("bcrypt: %v", err)
		}
		if err := st.CreateUser(ctx, &models.User{
			UID:          uid,
			Username:     username,
			Nickname:     nick,
			PasswordHash: string(h),
			Role:         "user",
			Status:       "active",
		}); err != nil {
			t.Fatalf("CreateUser %s: %v", uid, err)
		}
		return signInTestSession(t, gw, ak, username, "Pass123456!")
	}
	sMallory, uMallory := mkUser("u_r29_r4_mallory", "r29r4mallory", "Mallory", 92963)
	sBannedAdm, uBannedAdm := mkUser("u_r29_r4_badm", "r29r4badm", "BannedAdm", 92964)
	_, uOutsider := mkUser("u_r29_r4_out", "r29r4out", "Outsider", 92965)

	privGrp := &models.Group{
		GroupID:            "g_r29_r4_priv",
		Name:               "R4 Private Group",
		Kind:               models.GroupKindGroup,
		OwnerUID:           u1.UID,
		ParticipantsHidden: true,
		MemberUIDs:         []string{u1.UID, u2.UID, uBannedAdm.UID},
	}
	if err := st.CreateGroup(ctx, privGrp); err != nil {
		t.Fatalf("CreateGroup privGrp: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, privGrp.GroupID, uBannedAdm.UID, u1.UID, "admin", map[string]bool{
		"manage_ranks":            true,
		"manage_welcome_messages": true,
		"delete_messages":         true,
		"change_info":             true,
	}, "Adm"); err != nil {
		t.Fatalf("SetGroupAdmin: %v", err)
	}
	if err := st.AddGroupBan(ctx, privGrp.GroupID, uBannedAdm.UID); err != nil {
		t.Fatalf("AddGroupBan admin: %v", err)
	}

	privChID := gw.idMap.GroupID(ctx, st, privGrp.GroupID)
	privPeer := &tg.InputPeerChannel{ChannelID: privChID, AccessHash: gw.idMap.AccessHash("channel", privChID)}
	privPeerZeroAH := &tg.InputPeerChannel{ChannelID: privChID, AccessHash: 0}

	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	outTGID := gw.idMap.UserID(ctx, st, uOutsider.UID)
	peerU1 := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	peerU2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)}
	peerOutsider := &tg.InputPeerUser{UserID: outTGID, AccessHash: gw.idMap.AccessHash("user", outTGID)}

	// ==================== R3 P1-1: GAP-02 MessagesEditChatParticipantRank ====================
	// 1. Non-member Mallory probing private group (even with AccessHash: 0) for BOTH member and non-member target
	// MUST receive identical 403 CHANNEL_PRIVATE (zero private-group membership oracle).
	for _, tc := range []struct {
		name   string
		target tg.InputPeerClass
	}{
		{"member_target", peerU2},
		{"non_member_target", peerOutsider},
		{"self_target", &tg.InputPeerSelf{}},
	} {
		res, err := callRPC(t, gw, sMallory, &tg.MessagesEditChatParticipantRankRequest{
			Peer:        privPeerZeroAH,
			Participant: tc.target,
			Rank:        "oracle-probe",
		})
		if !tgerr.Is(err, "CHANNEL_PRIVATE") || res != nil {
			t.Fatalf("R3 P1-1 REGRESSION (%s): non-member expected 403 CHANNEL_PRIVATE, got res=%#v err=%v", tc.name, res, err)
		}
	}

	// 2. Banned ordinary member AND banned group admin MUST receive 403 CHANNEL_PRIVATE (self & other target).
	_ = st.AddGroupBan(ctx, privGrp.GroupID, u2.UID)
	if _, err := callRPC(t, gw, s2, &tg.MessagesEditChatParticipantRankRequest{
		Peer: privPeer, Participant: &tg.InputPeerSelf{}, Rank: "banned-self",
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("R3 P1-1 REGRESSION: banned member self rank edit expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	_ = st.RemoveGroupBan(ctx, privGrp.GroupID, u2.UID)
	if _, err := callRPC(t, gw, sBannedAdm, &tg.MessagesEditChatParticipantRankRequest{
		Peer: privPeer, Participant: peerU2, Rank: "banned-adm-edit",
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("R3 P1-1 REGRESSION: banned admin rank edit expected 403 CHANNEL_PRIVATE, got %v", err)
	}

	// 3. Ordinary member targeting another member vs non-member in participants_hidden group MUST receive
	// IDENTICAL 403 CHAT_ADMIN_REQUIRED (zero participants_hidden oracle) and mutate zero ranks!
	for _, tc := range []struct {
		name   string
		target tg.InputPeerClass
	}{
		{"member_u1", peerU1},
		{"non_member_outsider", peerOutsider},
	} {
		res, err := callRPC(t, gw, s2, &tg.MessagesEditChatParticipantRankRequest{
			Peer: privPeer, Participant: tc.target, Rank: "hidden-probe",
		})
		if !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") || res != nil {
			t.Fatalf("R3 P1-1 REGRESSION (%s): ordinary member targeting other expected 403 CHAT_ADMIN_REQUIRED, got res=%#v err=%v", tc.name, res, err)
		}
	}
	if mi, _ := st.GetGroupMemberInfo(ctx, privGrp.GroupID, u2.UID); mi != nil && mi.CustomTitle != "" {
		t.Fatalf("R3 P1-1 REGRESSION: u2 rank unexpectedly mutated to %q", mi.CustomTitle)
	}

	// ==================== R3 P1-2: GAP-04 Poll Access, Ban & Hidden/Recalled/Expired Guards ====================
	assertAllFivePollRPCsRejected := func(label string, sess *liveSession, peer tg.InputPeerClass, tgMsgID int, pollID string, wantErr string) {
		t.Helper()
		beforePoll, _ := st.GetPoll(ctx, pollID)
		beforeOpts := len(beforePoll.Options)
		beforeVotes := beforePoll.TotalVoters

		if res, err := callRPC(t, gw, sess, &tg.MessagesAddPollAnswerRequest{
			Peer: peer, MsgID: tgMsgID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Injected"}},
		}); !tgerr.Is(err, wantErr) || res != nil {
			t.Fatalf("R3 P1-2 REGRESSION (%s / AddPollAnswer): expected %s, got res=%#v err=%v", label, wantErr, res, err)
		}
		if res, err := callRPC(t, gw, sess, &tg.MessagesDeletePollAnswerRequest{
			Peer: peer, MsgID: tgMsgID, Option: []byte("0"),
		}); !tgerr.Is(err, wantErr) || res != nil {
			t.Fatalf("R3 P1-2 REGRESSION (%s / DeletePollAnswer): expected %s, got res=%#v err=%v", label, wantErr, res, err)
		}
		if res, err := callRPC(t, gw, sess, &tg.MessagesGetPollVotesRequest{
			Peer: peer, ID: tgMsgID, Limit: 20,
		}); !tgerr.Is(err, wantErr) || res != nil {
			t.Fatalf("R3 P1-2 REGRESSION (%s / GetPollVotes): expected %s, got res=%#v err=%v", label, wantErr, res, err)
		}
		if res, err := callRPC(t, gw, sess, &tg.MessagesGetPollResultsRequest{
			Peer: peer, MsgID: tgMsgID,
		}); !tgerr.Is(err, wantErr) || res != nil {
			t.Fatalf("R3 P1-2 REGRESSION (%s / GetPollResults): expected %s, got res=%#v err=%v", label, wantErr, res, err)
		}
		if res, err := callRPC(t, gw, sess, &tg.MessagesSendVoteRequest{
			Peer: peer, MsgID: tgMsgID, Options: [][]byte{[]byte("0")},
		}); !tgerr.Is(err, wantErr) || res != nil {
			t.Fatalf("R3 P1-2 REGRESSION (%s / SendVote): expected %s, got res=%#v err=%v", label, wantErr, res, err)
		}

		afterPoll, _ := st.GetPoll(ctx, pollID)
		if len(afterPoll.Options) != beforeOpts || afterPoll.TotalVoters != beforeVotes {
			t.Fatalf("R3 P1-2 REGRESSION (%s): poll mutated! opts %d->%d votes %d->%d", label, beforeOpts, len(afterPoll.Options), beforeVotes, afterPoll.TotalVoters)
		}
	}

	seedGroupPoll := func(groupID, pollID, msgID string, createdAt time.Time, recalled bool, expiresAt *time.Time) int {
		tgID := gw.idMap.MsgID(msgID)
		p := &models.Poll{
			PollID: pollID, MessageID: msgID, ChannelID: groupID, ChannelType: models.ChannelTypeGroup,
			CreatorUID: u1.UID, Question: "Secret Poll " + pollID, OpenAnswers: true, IsAnonymous: false,
			Options:   []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
			CreatedAt: createdAt,
		}
		if err := st.CreatePoll(ctx, p); err != nil {
			t.Fatalf("CreatePoll %s: %v", pollID, err)
		}
		if _, err := st.VotePoll(ctx, pollID, u1.UID, []int{0}); err != nil {
			t.Fatalf("VotePoll %s: %v", pollID, err)
		}
		if err := st.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: msgID, ChannelID: groupID, ChannelType: models.ChannelTypeGroup,
			FromUID: u1.UID, MsgType: models.MsgTypePoll,
			PayloadJSON: fmt.Sprintf(`{"type":12,"poll_id":%q,"poll":{"poll_id":%q}}`, pollID, pollID),
			TGMsgID:     tgID, IsRecalled: recalled, ExpiresAt: expiresAt, CreatedAt: createdAt,
		}); err != nil {
			t.Fatalf("SaveAuditMessage %s: %v", msgID, err)
		}
		return tgID
	}

	// 1. PreHistoryHidden=true group: newly-joined u2 MUST be blocked on all 5 poll RPCs with 400 MESSAGE_ID_INVALID!
	phPollGrp := &models.Group{
		GroupID: "g_r29_r4_ph_poll", Name: "R4 PH Poll Group", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, PreHistoryHidden: true, MemberUIDs: []string{u1.UID},
	}
	if err := st.CreateGroup(ctx, phPollGrp); err != nil {
		t.Fatalf("CreateGroup phPollGrp: %v", err)
	}
	phPollTGID := seedGroupPoll(phPollGrp.GroupID, "poll_r29_r4_ph", "m_r29_r4_ph_poll", time.Now().UTC().Add(-20*time.Minute), false, nil)
	if err := st.AddGroupMembers(ctx, phPollGrp.GroupID, []string{u2.UID}); err != nil {
		t.Fatalf("AddGroupMembers u2 to phPollGrp: %v", err)
	}
	phPollChID := gw.idMap.GroupID(ctx, st, phPollGrp.GroupID)
	phPollPeer := &tg.InputPeerChannel{ChannelID: phPollChID, AccessHash: gw.idMap.AccessHash("channel", phPollChID)}
	assertAllFivePollRPCsRejected("PreHistoryHidden", s2, phPollPeer, phPollTGID, "poll_r29_r4_ph", "MESSAGE_ID_INVALID")

	// 2. Recalled poll message: active member u2 MUST be blocked on all 5 poll RPCs with 400 MESSAGE_ID_INVALID!
	recPollTGID := seedGroupPoll(privGrp.GroupID, "poll_r29_r4_rec", "m_r29_r4_rec_poll", time.Now().UTC().Add(-2*time.Minute), true, nil)
	assertAllFivePollRPCsRejected("Recalled", s2, privPeer, recPollTGID, "poll_r29_r4_rec", "MESSAGE_ID_INVALID")

	// 3. Auto-delete expired poll message: active member u2 MUST be blocked on all 5 poll RPCs with 400 MESSAGE_ID_INVALID!
	expTime := time.Now().UTC().Add(-time.Minute)
	expPollTGID := seedGroupPoll(privGrp.GroupID, "poll_r29_r4_exp", "m_r29_r4_exp_poll", time.Now().UTC().Add(-10*time.Minute), false, &expTime)
	assertAllFivePollRPCsRejected("Expired", s2, privPeer, expPollTGID, "poll_r29_r4_exp", "MESSAGE_ID_INVALID")

	// 4. Banned member on active visible poll: MUST be blocked on all 5 poll RPCs with 403 CHANNEL_PRIVATE!
	visPollTGID := seedGroupPoll(privGrp.GroupID, "poll_r29_r4_vis", "m_r29_r4_vis_poll", time.Now().UTC(), false, nil)
	_ = st.AddGroupBan(ctx, privGrp.GroupID, u2.UID)
	assertAllFivePollRPCsRejected("BannedMember", s2, privPeer, visPollTGID, "poll_r29_r4_vis", "CHANNEL_PRIVATE")
	_ = st.RemoveGroupBan(ctx, privGrp.GroupID, u2.UID)

	// 5. Non-member Mallory probing active poll with Peer=privPeer (403 CHANNEL_PRIVATE) & Peer=InputPeerSelf (400 MESSAGE_ID_INVALID, zero oracle)!
	assertAllFivePollRPCsRejected("NonMemberGroupPeer", sMallory, privPeer, visPollTGID, "poll_r29_r4_vis", "CHANNEL_PRIVATE")
	if res, err := callRPC(t, gw, sMallory, &tg.MessagesSendVoteRequest{
		Peer: &tg.InputPeerSelf{}, MsgID: visPollTGID, Options: [][]byte{[]byte("0")},
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") || res != nil {
		t.Fatalf("R3 P1-2 REGRESSION: cross-peer SendVote expected 400 MESSAGE_ID_INVALID, got res=%#v err=%v", res, err)
	}
	if res, err := callRPC(t, gw, sMallory, &tg.MessagesGetPollResultsRequest{
		Peer: &tg.InputPeerSelf{}, MsgID: visPollTGID,
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") || res != nil {
		t.Fatalf("R3 P1-2 REGRESSION: cross-peer GetPollResults expected 400 MESSAGE_ID_INVALID, got res=%#v err=%v", res, err)
	}

	// ==================== Exhaustive-Sweep Sibling MTProto Guards ====================
	// 1. Banned admin calling welcome-message RPCs MUST be blocked with 403 CHANNEL_PRIVATE (zero mutation/disclosure)!
	_ = st.UpsertGroupWelcomeMessage(ctx, &models.GroupWelcomeMessage{
		GroupID: privGrp.GroupID, MsgSeq: 1, PayloadJSON: `{"text":"Welcome"}`, CreatedBy: u1.UID,
	})
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralGetWelcomeMessagesRequest{Peer: privPeer}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin GetWelcomeMessages expected CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralSendMessageRequest{
		Welcome: true, Peer: privPeer, ReceiverID: &tg.InputUserEmpty{}, Message: "hijack", RandomID: 29991,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin EphemeralSendMessage expected CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralEditMessageRequest{
		Welcome: true, Peer: privPeer, ReceiverID: &tg.InputUserEmpty{}, ID: 1, Message: "hijack",
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin EphemeralEditMessage expected CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralDeleteWelcomeMessageRequest{Peer: privPeer, ID: 1}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin DeleteWelcomeMessage expected CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralDeleteAllWelcomeMessagesRequest{Peer: privPeer}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin DeleteAllWelcomeMessages expected CHANNEL_PRIVATE, got %v", err)
	}
	if _, err := callRPC(t, gw, sBannedAdm, &tg.EphemeralDeleteMessageRequest{Peer: privPeer, ReceiverID: &tg.InputUserEmpty{}, ID: 1}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned admin EphemeralDeleteMessage expected CHANNEL_PRIVATE, got %v", err)
	}
	if wms, _ := st.ListGroupWelcomeMessages(ctx, privGrp.GroupID); len(wms) != 1 {
		t.Fatalf("SIBLING REGRESSION: welcome messages mutated by banned admin: %+v", wms)
	}

	// 2. GAP-06 MessagesDeleteParticipantReaction: ordinary member targeting u1 on hidden/recalled vs nonexistent MsgID
	// MUST receive identical 403 CHAT_ADMIN_REQUIRED (zero hidden-message oracle), and owner/admin on recalled MsgID receives 400 MESSAGE_ID_INVALID!
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: recPollTGID, Participant: peerU1,
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SIBLING REGRESSION: ordinary member targeting u1 on recalled msg expected CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: 9999999, Participant: peerU1,
	}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("SIBLING REGRESSION: ordinary member targeting u1 on nonexistent msg expected CHAT_ADMIN_REQUIRED, got %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteParticipantReactionRequest{
		Peer: privPeer, MsgID: recPollTGID, Participant: peerU2,
	}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
		t.Fatalf("SIBLING REGRESSION: group owner deleting reaction on recalled msg expected MESSAGE_ID_INVALID, got %v", err)
	}

	// 3. GAP-17 MessagesSummarizeText: banned group member MUST receive 403 CHANNEL_PRIVATE!
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowAITools = true
	_ = st.UpdateSettings(ctx, curSet)
	if _, err := callRPC(t, gw, sBannedAdm, &tg.MessagesSummarizeTextRequest{
		Peer: privPeer, ID: visPollTGID,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("SIBLING REGRESSION: banned member MessagesSummarizeText expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	_ = uMallory
}

func TestRound29_R5_SRPStaleChallengeAndPolish(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwnerA, uOwner := signInTestSession(t, gw, 92981, "test01", "Test123456!")
	sOwnerB, _ := signInTestSession(t, gw, 92982, "test01", "Test123456!")
	sMember, uMember := signInTestSession(t, gw, 92983, "test02", "Test123456!")
	// Confirm second owner session so AccountUpdatePasswordSettings reaches the SRP verification check (not FRESH_CHANGE_AUTHORISATION_FORBIDDEN).
	if sessions, err := st.ListSessions(ctx, uOwner.UID); err == nil {
		for _, sess := range sessions {
			_ = st.ConfirmSession(ctx, uOwner.UID, sess.SessionID)
		}
	}
	gw.InvalidateAuthCacheForUser(uOwner.UID)

	pwHash, err := bcrypt.GenerateFromPassword([]byte("Pass123456!"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	uBannedAdm := &models.User{
		UID: "u_r29_r5_badm", Username: "r29r5badm", Nickname: "R5BannedAdm",
		PasswordHash: string(pwHash), Role: "user", Status: "active",
	}
	if err := st.CreateUser(ctx, uBannedAdm); err != nil {
		t.Fatalf("CreateUser uBannedAdm: %v", err)
	}

	grp := &models.Group{
		GroupID: "g_r29_r5_srp", Name: "R5 SRP Group", Kind: models.GroupKindGroup,
		OwnerUID: uOwner.UID, MemberUIDs: []string{uOwner.UID, uMember.UID, uBannedAdm.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, grp.GroupID, uBannedAdm.UID, uOwner.UID, "admin", map[string]bool{
		"change_info":     true,
		"delete_messages": true,
		"ban_users":       true,
		"manage_ranks":    true,
	}, "Adm"); err != nil {
		t.Fatalf("SetGroupAdmin: %v", err)
	}
	if err := st.AddGroupBan(ctx, grp.GroupID, uBannedAdm.UID); err != nil {
		t.Fatalf("AddGroupBan: %v", err)
	}

	// Verify R5 P2: banned admin fails hasGroupAdminRight and isGroupManager!
	if gw.hasGroupAdminRight(ctx, grp, uBannedAdm, "change_info") {
		t.Fatalf("R5 P2 REGRESSION: banned admin passed hasGroupAdminRight(change_info)")
	}
	if gw.hasGroupAdminRight(ctx, grp, uBannedAdm, "") {
		t.Fatalf("R5 P2 REGRESSION: banned admin passed hasGroupAdminRight(\"\")")
	}
	if gw.isGroupManager(ctx, grp, uBannedAdm) {
		t.Fatalf("R5 P2 REGRESSION: banned admin passed isGroupManager")
	}

	grpTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	grpHash := gw.idMap.AccessHash("channel", grpTGID)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: grpHash}
	grpCh := &tg.InputChannel{ChannelID: grpTGID, AccessHash: grpHash}
	uMemberTGID := gw.idMap.UserID(ctx, st, uMember.UID)
	inUserMember := &tg.InputUser{UserID: uMemberTGID, AccessHash: gw.idMap.AccessHash("user", uMemberTGID)}

	cliSRP := gotdsrp.NewSRP(rand.Reader)
	callLegacyEditCreator := func(sess *liveSession, ch tg.InputChannelClass, usr tg.InputUserClass, pw tg.InputCheckPasswordSRPClass) error {
		var legacyBuf bin.Buffer
		legacyBuf.PutID(channelsEditCreatorLegacyTypeID)
		_ = ch.Encode(&legacyBuf)
		_ = usr.Encode(&legacyBuf)
		_ = pw.Encode(&legacyBuf)
		_, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sess, buf: &legacyBuf}, channelsEditCreatorLegacyTypeID)
		return err
	}
	makeNewSettings := func(pw []byte, hint string) tg.AccountPasswordInputSettings {
		apRes, err := callRPC(t, gw, sOwnerA, &tg.AccountGetPasswordRequest{})
		if err != nil {
			t.Fatalf("AccountGetPassword(newAlgo): %v", err)
		}
		newAlgo := apRes.(*tg.AccountPassword).NewAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
		vHash, newSalt1, err := cliSRP.NewHash(pw, gotdsrp.Input{
			Salt1: newAlgo.Salt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
		})
		if err != nil {
			t.Fatalf("cliSRP.NewHash: %v", err)
		}
		setAlgo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
			Salt1: newSalt1, Salt2: newAlgo.Salt2, G: newAlgo.G, P: newAlgo.P,
		}
		var ns tg.AccountPasswordInputSettings
		ns.SetNewAlgo(setAlgo)
		ns.SetNewPasswordHash(vHash)
		ns.SetHint(hint)
		return ns
	}
	prefetchSRPProof := func(sess *liveSession, pw []byte) *tg.InputCheckPasswordSRP {
		res, err := callRPC(t, gw, sess, &tg.AccountGetPasswordRequest{})
		if err != nil {
			t.Fatalf("AccountGetPassword: %v", err)
		}
		p := res.(*tg.AccountPassword)
		if !p.HasPassword {
			t.Fatalf("expected HasPassword=true")
		}
		curAlgo := p.CurrentAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
		srpID, _ := p.GetSRPID()
		srpB, _ := p.GetSRPB()
		var rnd [256]byte
		_, _ = rand.Read(rnd[:])
		ans, err := cliSRP.Hash(pw, srpB, rnd[:], gotdsrp.Input{
			Salt1: curAlgo.Salt1, Salt2: curAlgo.Salt2, G: curAlgo.G, P: curAlgo.P,
		})
		if err != nil {
			t.Fatalf("cliSRP.Hash: %v", err)
		}
		return &tg.InputCheckPasswordSRP{SRPID: srpID, A: ans.A, M1: ans.M1}
	}
	assertStaleProofRejectedEverywhere := func(label string, staleForEdit, staleForLegacy, staleForPwUpdate *tg.InputCheckPasswordSRP) {
		t.Helper()
		if _, err := callRPC(t, gw, sOwnerB, &tg.MessagesEditChatCreatorRequest{
			Peer: grpPeer, UserID: inUserMember, Password: staleForEdit,
		}); !tgerr.Is(err, "SRP_ID_INVALID") {
			t.Fatalf("R4 P1-1 REGRESSION (%s / MessagesEditChatCreator): expected SRP_ID_INVALID, got %v", label, err)
		}
		if err := callLegacyEditCreator(sOwnerB, grpCh, inUserMember, staleForLegacy); !tgerr.Is(err, "SRP_ID_INVALID") {
			t.Fatalf("R4 P1-1 REGRESSION (%s / ChannelsEditCreator): expected SRP_ID_INVALID, got %v", label, err)
		}
		// Stale proof MUST NOT disable or overwrite the rotated 2FA password!
		var disableNS tg.AccountPasswordInputSettings
		disableNS.SetNewAlgo(&tg.PasswordKdfAlgoUnknown{})
		disableNS.SetNewPasswordHash([]byte{})
		if _, err := callRPC(t, gw, sOwnerB, &tg.AccountUpdatePasswordSettingsRequest{
			Password: staleForPwUpdate, NewSettings: disableNS,
		}); !tgerr.Is(err, "SRP_ID_INVALID") {
			t.Fatalf("R4 P1-1 REGRESSION (%s / AccountUpdatePasswordSettings): expected SRP_ID_INVALID, got %v", label, err)
		}
		// Verify group owner was NOT hijacked and 2FA is still enabled!
		curGrp, _ := st.GetGroup(ctx, grp.GroupID)
		if curGrp.OwnerUID != uOwner.UID {
			t.Fatalf("R4 P1-1 REGRESSION (%s): group ownership was hijacked to %s!", label, curGrp.OwnerUID)
		}
		cur2FA, _ := st.GetUser2FAPassword(ctx, uOwner.UID)
		if cur2FA == nil || !cur2FA.Enabled {
			t.Fatalf("R4 P1-1 REGRESSION (%s): 2FA was disabled by stale SRP challenge!", label)
		}
	}

	// Enable initial 2FA ("OldPass#1")
	oldPass := []byte("OldPass#1")
	if _, err := callRPC(t, gw, sOwnerA, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    &tg.InputCheckPasswordEmpty{},
		NewSettings: makeNewSettings(oldPass, "v1"),
	}); err != nil {
		t.Fatalf("enable initial 2FA failed: %v", err)
	}

	// (a) MTProto 2FA password rotation (OldPass#1 -> NewPass#2): pre-fetched srpIDs for OldPass#1 MUST fail!
	staleEditA := prefetchSRPProof(sOwnerB, oldPass)
	staleLegacyA := prefetchSRPProof(sOwnerB, oldPass)
	staleUpdA := prefetchSRPProof(sOwnerB, oldPass)
	mtRotateProof := prefetchSRPProof(sOwnerA, oldPass)
	newPass2 := []byte("NewPass#2")
	if _, err := callRPC(t, gw, sOwnerA, &tg.AccountUpdatePasswordSettingsRequest{
		Password:    mtRotateProof,
		NewSettings: makeNewSettings(newPass2, "v2"),
	}); err != nil {
		t.Fatalf("MTProto rotate 2FA OldPass#1 -> NewPass#2 failed: %v", err)
	}
	assertStaleProofRejectedEverywhere("MTProto_Rotation", staleEditA, staleLegacyA, staleUpdA)

	// (b) Store/REST 2FA password rotation (UpsertUser2FAPassword NewPass#2 -> NewPass#3, simulating POST /api/v1/account/2fa):
	// pre-fetched srpIDs for NewPass#2 MUST fail even though REST does not hold Gateway.srpCache!
	staleEditB := prefetchSRPProof(sOwnerB, newPass2)
	staleLegacyB := prefetchSRPProof(sOwnerB, newPass2)
	staleUpdB := prefetchSRPProof(sOwnerB, newPass2)
	newPass3 := []byte("NewPass#3")
	s1REST, s2REST, err := models.GenerateTelegramSRPSalts()
	if err != nil {
		t.Fatalf("GenerateTelegramSRPSalts: %v", err)
	}
	vREST, err := models.ComputeTelegramSRPVerifier(newPass3, s1REST, s2REST)
	if err != nil {
		t.Fatalf("ComputeTelegramSRPVerifier: %v", err)
	}
	if err := st.UpsertUser2FAPassword(ctx, &models.User2FAPassword{
		UserUID: uOwner.UID, Salt1: s1REST, Salt2: s2REST, Verifier: vREST, Hint: "v3-rest", Enabled: true,
	}); err != nil {
		t.Fatalf("REST-simulated UpsertUser2FAPassword failed: %v", err)
	}
	assertStaleProofRejectedEverywhere("REST_Upsert_Rotation", staleEditB, staleLegacyB, staleUpdB)

	// (c) 2FA disable (DeleteUser2FAPassword) -> re-enable (NewPass#4): pre-fetched srpIDs for NewPass#3 MUST fail!
	staleEditC := prefetchSRPProof(sOwnerB, newPass3)
	staleLegacyC := prefetchSRPProof(sOwnerB, newPass3)
	staleUpdC := prefetchSRPProof(sOwnerB, newPass3)
	if err := st.DeleteUser2FAPassword(ctx, uOwner.UID); err != nil {
		t.Fatalf("DeleteUser2FAPassword: %v", err)
	}
	newPass4 := []byte("NewPass#4")
	s1Re, s2Re, err := models.GenerateTelegramSRPSalts()
	if err != nil {
		t.Fatalf("GenerateTelegramSRPSalts(re-enable): %v", err)
	}
	vRe, err := models.ComputeTelegramSRPVerifier(newPass4, s1Re, s2Re)
	if err != nil {
		t.Fatalf("ComputeTelegramSRPVerifier(re-enable): %v", err)
	}
	if err := st.UpsertUser2FAPassword(ctx, &models.User2FAPassword{
		UserUID: uOwner.UID, Salt1: s1Re, Salt2: s2Re, Verifier: vRe, Hint: "v4-reenable", Enabled: true,
	}); err != nil {
		t.Fatalf("re-enable UpsertUser2FAPassword failed: %v", err)
	}
	assertStaleProofRejectedEverywhere("Disable_Reenable", staleEditC, staleLegacyC, staleUpdC)

	// (d) Fresh account.getPassword + NewPass#4 MUST succeed cleanly on MessagesEditChatCreatorRequest!
	freshProof := prefetchSRPProof(sOwnerA, newPass4)
	if _, err := callRPC(t, gw, sOwnerA, &tg.MessagesEditChatCreatorRequest{
		Peer: grpPeer, UserID: inUserMember, Password: freshProof,
	}); err != nil {
		t.Fatalf("expected fresh SRP proof with NewPass#4 to succeed, got %v", err)
	}
	afterTransfer, _ := st.GetGroup(ctx, grp.GroupID)
	if afterTransfer.OwnerUID != uMember.UID {
		t.Fatalf("expected owner to transfer to %s, got %s", uMember.UID, afterTransfer.OwnerUID)
	}

	// ==================== R5 P2: MessagesEditMessage Hidden/Recalled Oracle Elimination ====================
	phGrp := &models.Group{
		GroupID: "g_r29_r5_ph_edit", Name: "R5 PH Edit", Kind: models.GroupKindGroup,
		OwnerUID: uOwner.UID, PreHistoryHidden: true, MemberUIDs: []string{uOwner.UID},
	}
	if err := st.CreateGroup(ctx, phGrp); err != nil {
		t.Fatalf("CreateGroup phGrp: %v", err)
	}
	phTGID := gw.idMap.GroupID(ctx, st, phGrp.GroupID)
	phPeer := &tg.InputPeerChannel{ChannelID: phTGID, AccessHash: gw.idMap.AccessHash("channel", phTGID)}

	// Seed pre-history hidden message authored by uOwner BEFORE uMember joins, plus a recalled message authored by uOwner.
	hiddenMsgID := "m_r29_r5_hidden_edit"
	hiddenTGID := gw.idMap.MsgID(hiddenMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: hiddenMsgID, ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"secret pre-history"}`,
		TGMsgID: hiddenTGID, CreatedAt: time.Now().UTC().Add(-15 * time.Minute),
	})
	_ = st.AddGroupMembers(ctx, phGrp.GroupID, []string{uMember.UID})

	recalledMsgID := "m_r29_r5_recalled_edit"
	recalledTGID := gw.idMap.MsgID(recalledMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: recalledMsgID, ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"recalled msg"}`,
		TGMsgID: recalledTGID, IsRecalled: true, CreatedAt: time.Now().UTC(),
	})

	visibleOtherMsgID := "m_r29_r5_visible_other"
	visibleOtherTGID := gw.idMap.MsgID(visibleOtherMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: visibleOtherMsgID, ChannelID: phGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uOwner.UID, MsgType: models.MsgTypeText, PayloadJSON: `{"type":1,"text":"visible other"}`,
		TGMsgID: visibleOtherTGID, CreatedAt: time.Now().UTC().Add(time.Second),
	})

	// Non-author active member probing PreHistoryHidden, recalled, and nonexistent IDs MUST get identical 400 MESSAGE_ID_INVALID!
	for _, tc := range []struct {
		name string
		id   int
	}{
		{"PreHistoryHidden", hiddenTGID},
		{"Recalled", recalledTGID},
		{"Nonexistent", 9876543},
	} {
		ed := &tg.MessagesEditMessageRequest{Peer: phPeer, ID: tc.id}
		ed.SetMessage("probe")
		if _, err := callRPC(t, gw, sMember, ed); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
			t.Fatalf("R5 P2 REGRESSION (MessagesEditMessage %s): expected 400 MESSAGE_ID_INVALID, got %v", tc.name, err)
		}
	}
	// While a visible message authored by another user still returns 403 MESSAGE_AUTHOR_REQUIRED!
	edVis := &tg.MessagesEditMessageRequest{Peer: phPeer, ID: visibleOtherTGID}
	edVis.SetMessage("probe-visible")
	if _, err := callRPC(t, gw, sMember, edVis); !tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED") {
		t.Fatalf("expected 403 MESSAGE_AUTHOR_REQUIRED for visible non-authored message, got %v", err)
	}
}

func TestRound29_R6_CrossClient2FAAndParity(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sOwner, uOwner := signInTestSession(t, gw, 92991, "test01", "Test123456!")
	sMember, uMember := signInTestSession(t, gw, 92992, "test02", "Test123456!")
	for _, uid := range []string{uOwner.UID, uMember.UID} {
		if sessions, err := st.ListSessions(ctx, uid); err == nil {
			for _, sess := range sessions {
				_ = st.ConfirmSession(ctx, uid, sess.SessionID)
			}
		}
		gw.InvalidateAuthCacheForUser(uid)
	}

	// ==================== 1. P0-1: handleAccountGetPassword returns PBKDF2 NewSecureAlgo (8B salt) + 32B SecureRandom ====================
	ap1Enc, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword #1: %v", err)
	}
	ap2Enc, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword #2: %v", err)
	}
	ap1 := ap1Enc.(*tg.AccountPassword)
	ap2 := ap2Enc.(*tg.AccountPassword)
	secAlgo1, ok := ap1.NewSecureAlgo.(*tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000)
	if !ok || secAlgo1 == nil || len(secAlgo1.Salt) != 8 {
		t.Fatalf("R5 P0-1 REGRESSION: expected SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000 with 8B salt, got %T (len=%d)", ap1.NewSecureAlgo, len(secAlgo1.Salt))
	}
	secAlgo2, ok := ap2.NewSecureAlgo.(*tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000)
	if !ok || secAlgo2 == nil || len(secAlgo2.Salt) != 8 {
		t.Fatalf("R5 P0-1 REGRESSION: call #2 NewSecureAlgo mismatch: %T", ap2.NewSecureAlgo)
	}
	if len(ap1.SecureRandom) != 32 || len(ap2.SecureRandom) != 32 {
		t.Fatalf("R5 P0-1 REGRESSION: expected 32B SecureRandom, got %d / %d", len(ap1.SecureRandom), len(ap2.SecureRandom))
	}
	if bytes.Equal(secAlgo1.Salt, secAlgo2.Salt) || bytes.Equal(ap1.SecureRandom, ap2.SecureRandom) {
		t.Fatalf("R5 P0-1 REGRESSION: expected fresh random secSalt & SecureRandom per AccountGetPassword call")
	}

	// Pre-2FA account.getPasswordSettings MUST return 400 PASSWORD_MISSING.
	if _, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{},
	}); !tgerr.Is(err, "PASSWORD_MISSING") {
		t.Fatalf("expected 400 PASSWORD_MISSING for pre-2FA account.getPasswordSettings, got %v", err)
	}

	// Pre-2FA email-only update (Flags = 1<<1) succeeds without panic; empty Flags=0 -> NEW_SETTINGS_INVALID; explicit disable -> PASSWORD_HASH_INVALID.
	var preEmailNS tg.AccountPasswordInputSettings
	preEmailNS.SetEmail("recovery@example.com")
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{}, NewSettings: preEmailNS,
	}); err != nil {
		t.Fatalf("expected pre-2FA email-only update to succeed cleanly, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{}, NewSettings: tg.AccountPasswordInputSettings{},
	}); !tgerr.Is(err, "NEW_SETTINGS_INVALID") {
		t.Fatalf("expected 400 NEW_SETTINGS_INVALID for pre-2FA empty settings, got %v", err)
	}
	var preDisNS tg.AccountPasswordInputSettings
	preDisNS.SetNewAlgo(&tg.PasswordKdfAlgoUnknown{})
	preDisNS.SetNewPasswordHash([]byte{})
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: &tg.InputCheckPasswordEmpty{}, NewSettings: preDisNS,
	}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("expected 400 PASSWORD_HASH_INVALID for pre-2FA explicit disable, got %v", err)
	}

	// Setup group & helpers for 2FA + Android two-step ownership transfer.
	grp := &models.Group{
		GroupID: "g_r29_r6_2fa", Name: "R6 2FA Group", Kind: models.GroupKindGroup,
		OwnerUID: uOwner.UID, MemberUIDs: []string{uOwner.UID, uMember.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	grpTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	grpHash := gw.idMap.AccessHash("channel", grpTGID)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: grpHash}
	grpCh := &tg.InputChannel{ChannelID: grpTGID, AccessHash: grpHash}
	uMemberTGID := gw.idMap.UserID(ctx, st, uMember.UID)
	inUserMember := &tg.InputUser{UserID: uMemberTGID, AccessHash: gw.idMap.AccessHash("user", uMemberTGID)}

	cliSRP := gotdsrp.NewSRP(rand.Reader)
	callLegacyEditCreator := func(sess *liveSession, ch tg.InputChannelClass, usr tg.InputUserClass, pw tg.InputCheckPasswordSRPClass) error {
		var legacyBuf bin.Buffer
		legacyBuf.PutID(channelsEditCreatorLegacyTypeID)
		_ = ch.Encode(&legacyBuf)
		_ = usr.Encode(&legacyBuf)
		_ = pw.Encode(&legacyBuf)
		_, err := gw.dispatchRPC(&reqCtx{ctx: ctx, session: sess, buf: &legacyBuf}, channelsEditCreatorLegacyTypeID)
		return err
	}
	enable2FA := func(sess *liveSession, pass []byte, hint string) {
		t.Helper()
		res, err := callRPC(t, gw, sess, &tg.AccountGetPasswordRequest{})
		if err != nil {
			t.Fatalf("AccountGetPassword: %v", err)
		}
		na := res.(*tg.AccountPassword).NewAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
		vHash, newSalt1, err := cliSRP.NewHash(pass, gotdsrp.Input{Salt1: na.Salt1, Salt2: na.Salt2, G: na.G, P: na.P})
		if err != nil {
			t.Fatalf("cliSRP.NewHash: %v", err)
		}
		var ns tg.AccountPasswordInputSettings
		ns.SetNewAlgo(&tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
			Salt1: newSalt1, Salt2: na.Salt2, G: na.G, P: na.P,
		})
		ns.SetNewPasswordHash(vHash)
		ns.SetHint(hint)
		if _, err := callRPC(t, gw, sess, &tg.AccountUpdatePasswordSettingsRequest{
			Password: &tg.InputCheckPasswordEmpty{}, NewSettings: ns,
		}); err != nil {
			t.Fatalf("enable 2FA: %v", err)
		}
	}
	makeProof := func(sess *liveSession, pass []byte) *tg.InputCheckPasswordSRP {
		t.Helper()
		res, err := callRPC(t, gw, sess, &tg.AccountGetPasswordRequest{})
		if err != nil {
			t.Fatalf("AccountGetPassword: %v", err)
		}
		p := res.(*tg.AccountPassword)
		if !p.HasPassword {
			t.Fatalf("expected HasPassword=true")
		}
		// Post-2FA AccountGetPassword MUST also keep valid NewSecureAlgo & 32B SecureRandom!
		if sa, ok := p.NewSecureAlgo.(*tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000); !ok || len(sa.Salt) != 8 || len(p.SecureRandom) != 32 {
			t.Fatalf("post-2FA AccountGetPassword missing valid NewSecureAlgo/SecureRandom")
		}
		cur := p.CurrentAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
		srpID, _ := p.GetSRPID()
		srpB, _ := p.GetSRPB()
		var rnd [256]byte
		_, _ = rand.Read(rnd[:])
		ans, err := cliSRP.Hash(pass, srpB, rnd[:], gotdsrp.Input{Salt1: cur.Salt1, Salt2: cur.Salt2, G: cur.G, P: cur.P})
		if err != nil {
			t.Fatalf("cliSRP.Hash: %v", err)
		}
		return &tg.InputCheckPasswordSRP{SRPID: srpID, A: ans.A, M1: ans.M1}
	}

	ownerPass := []byte("OwnerR6#2FA")
	memberPass := []byte("MemberR6#2FA")
	enable2FA(sOwner, ownerPass, "owner-r6")
	enable2FA(sMember, memberPass, "member-r6")

	// ==================== 2. P0-2: Full Android two-step ownership transfer + exact SRP_ID_INVALID vs PASSWORD_HASH_INVALID ====================
	// Empty preflight returns 400 PASSWORD_HASH_INVALID on all 3 RPCs.
	if _, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordSettingsRequest{Password: &tg.InputCheckPasswordEmpty{}}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("empty getPasswordSettings expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if err := callLegacyEditCreator(sOwner, grpCh, inUserMember, &tg.InputCheckPasswordEmpty{}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("empty channels.editCreator expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.MessagesEditChatCreatorRequest{Peer: grpPeer, UserID: inUserMember, Password: &tg.InputCheckPasswordEmpty{}}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("empty messages.editChatCreator expected PASSWORD_HASH_INVALID, got %v", err)
	}

	// Wrong M1 on active srpID Z -> 400 PASSWORD_HASH_INVALID (and consumes Z so retry -> 400 SRP_ID_INVALID).
	proofZ := makeProof(sOwner, ownerPass)
	wrongZ := &tg.InputCheckPasswordSRP{SRPID: proofZ.SRPID, A: append([]byte(nil), proofZ.A...), M1: append([]byte(nil), proofZ.M1...)}
	wrongZ.M1[0] ^= 0xff
	if _, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordSettingsRequest{Password: wrongZ}); !tgerr.Is(err, "PASSWORD_HASH_INVALID") {
		t.Fatalf("wrong M1 on active Z expected PASSWORD_HASH_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordSettingsRequest{Password: proofZ}); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("consumed Z retry expected SRP_ID_INVALID, got %v", err)
	}

	// Cross-user srpID (Member probing Owner's active X) -> 400 SRP_ID_INVALID WITHOUT evicting Owner's active X!
	proofX := makeProof(sOwner, ownerPass)
	if _, err := callRPC(t, gw, sMember, &tg.AccountGetPasswordSettingsRequest{Password: proofX}); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("cross-user srpID expected SRP_ID_INVALID, got %v", err)
	}

	// Android Step 1: account.getPasswordSettings(X) succeeds returning *tg.AccountPasswordSettings!
	psEnc, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordSettingsRequest{Password: proofX})
	if err != nil {
		t.Fatalf("R5 P0-2 REGRESSION: account.getPasswordSettings(X) failed: %v", err)
	}
	if _, ok := psEnc.(*tg.AccountPasswordSettings); !ok {
		t.Fatalf("expected *tg.AccountPasswordSettings, got %T", psEnc)
	}

	// Android Step 2: Reusing consumed X on BOTH channels.editCreator(X) and messages.editChatCreator(X) returns 400 SRP_ID_INVALID!
	if err := callLegacyEditCreator(sOwner, grpCh, inUserMember, proofX); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("R5 P0-2 REGRESSION: channels.editCreator(consumed X) expected SRP_ID_INVALID, got %v", err)
	}
	if _, err := callRPC(t, gw, sOwner, &tg.MessagesEditChatCreatorRequest{
		Peer: grpPeer, UserID: inUserMember, Password: proofX,
	}); !tgerr.Is(err, "SRP_ID_INVALID") {
		t.Fatalf("R5 P0-2 REGRESSION: messages.editChatCreator(consumed X) expected SRP_ID_INVALID, got %v", err)
	}

	// Android Step 3: Automatic account.getPassword() refresh -> fresh Y -> channels.editCreator(Y) transfers owner cleanly!
	proofY := makeProof(sOwner, ownerPass)
	if err := callLegacyEditCreator(sOwner, grpCh, inUserMember, proofY); err != nil {
		t.Fatalf("R5 P0-2 REGRESSION: channels.editCreator(fresh Y) failed: %v", err)
	}
	if afterGrp, _ := st.GetGroup(ctx, grp.GroupID); afterGrp == nil || afterGrp.OwnerUID != uMember.UID {
		t.Fatalf("expected owner transferred to %s, got %+v", uMember.UID, afterGrp)
	}

	// ==================== 3. P1-1: account.updatePasswordSettings Flags.Has(0) Guard ====================
	// Email-only update (Flags = 1<<1) MUST preserve enabled 2FA!
	var emailOnlyNS tg.AccountPasswordInputSettings
	emailOnlyNS.SetEmail("owner@example.com")
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: makeProof(sOwner, ownerPass), NewSettings: emailOnlyNS,
	}); err != nil {
		t.Fatalf("email-only updatePasswordSettings failed: %v", err)
	}
	apAfterEmail := func() *tg.AccountPassword {
		res, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordRequest{})
		if err != nil {
			t.Fatalf("AccountGetPassword after email-only: %v", err)
		}
		return res.(*tg.AccountPassword)
	}()
	if !apAfterEmail.HasPassword {
		t.Fatalf("R5 P1-1 REGRESSION: email-only updatePasswordSettings wiped enabled 2FA!")
	}

	// Secure-settings-only update (Flags = 1<<2) MUST preserve enabled 2FA!
	var secOnlyNS tg.AccountPasswordInputSettings
	secOnlyNS.SetNewSecureSettings(tg.SecureSecretSettings{
		SecureAlgo:     &tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000{Salt: []byte("12345678")},
		SecureSecret:   make([]byte, 32),
		SecureSecretID: 42,
	})
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: makeProof(sOwner, ownerPass), NewSettings: secOnlyNS,
	}); err != nil {
		t.Fatalf("secure-only updatePasswordSettings failed: %v", err)
	}
	apAfterSecEnc, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword after secure-only: %v", err)
	}
	if !apAfterSecEnc.(*tg.AccountPassword).HasPassword {
		t.Fatalf("R5 P1-1 REGRESSION: secure-only updatePasswordSettings wiped enabled 2FA!")
	}

	// Explicit disable (Flags.Has(0) + PasswordKdfAlgoUnknown + empty NewPasswordHash) cleanly disables 2FA!
	var explicitDisableNS tg.AccountPasswordInputSettings
	explicitDisableNS.SetNewAlgo(&tg.PasswordKdfAlgoUnknown{})
	explicitDisableNS.SetNewPasswordHash([]byte{})
	if _, err := callRPC(t, gw, sOwner, &tg.AccountUpdatePasswordSettingsRequest{
		Password: makeProof(sOwner, ownerPass), NewSettings: explicitDisableNS,
	}); err != nil {
		t.Fatalf("explicit disable updatePasswordSettings failed: %v", err)
	}
	apAfterDisEnc, err := callRPC(t, gw, sOwner, &tg.AccountGetPasswordRequest{})
	if err != nil {
		t.Fatalf("AccountGetPassword after explicit disable: %v", err)
	}
	if apAfterDisEnc.(*tg.AccountPassword).HasPassword {
		t.Fatalf("expected HasPassword=false after explicit disable")
	}

	// ==================== 4. Logic P2-2: handlePhoneSendGroupCallMessage Entity Validation ====================
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	curSet.Features.AllowScheduledMessages = true
	curSet.Features.AllowCreatePoll = true
	curSet.Features.AllowPollExtensions = true
	_ = st.UpdateSettings(ctx, curSet)

	gcCreate, err := callRPC(t, gw, sMember, &tg.PhoneCreateGroupCallRequest{Peer: grpPeer, RandomID: 929901, Title: "R6 Entity Call"})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	var inCall *tg.InputGroupCall
	if upds, ok := gcCreate.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if ugc, ok := u.(*tg.UpdateGroupCall); ok {
				if gcObj, ok := ugc.Call.(*tg.GroupCall); ok {
					inCall = &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}
				}
			}
		}
	}
	if inCall == nil {
		t.Fatalf("failed to extract InputGroupCall")
	}
	activeGC, gcErr := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
	if gcErr != nil || activeGC == nil {
		t.Fatalf("GetActiveGroupCallByGroup: %v", gcErr)
	}
	if _, err := st.JoinGroupCall(ctx, activeGC.CallID, uMember.UID, false, false); err != nil {
		t.Fatalf("JoinGroupCall: %v", err)
	}

	for _, tc := range []struct {
		name string
		msg  tg.TextWithEntities
	}{
		{
			name: "javascript_url",
			msg: tg.TextWithEntities{
				Text:     "click me",
				Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "javascript:alert(1)"}},
			},
		},
		{
			name: "data_url",
			msg: tg.TextWithEntities{
				Text:     "click me",
				Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "data:text/html,<h1>x</h1>"}},
			},
		},
		{
			name: "out_of_bounds",
			msg: tg.TextWithEntities{
				Text:     "short",
				Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 99}},
			},
		},
	} {
		if _, err := callRPC(t, gw, sMember, &tg.PhoneSendGroupCallMessageRequest{
			Call: inCall, RandomID: 929910, Message: tc.msg,
		}); !tgerr.Is(err, "MESSAGE_TOO_LONG") {
			t.Fatalf("R5 P2-2 REGRESSION (%s): expected 400 MESSAGE_TOO_LONG, got %v", tc.name, err)
		}
	}
	// Valid https:// entity MUST pass cleanly!
	if _, err := callRPC(t, gw, sMember, &tg.PhoneSendGroupCallMessageRequest{
		Call:     inCall,
		RandomID: 929915,
		Message: tg.TextWithEntities{
			Text:     "visit docs",
			Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "https://example.com/docs"}},
		},
	}); err != nil {
		t.Fatalf("expected valid https:// entity in PhoneSendGroupCallMessage to pass, got %v", err)
	}

	// ==================== 5. Logic P1-1: Scheduled Poll Clone/Rebind via MessagesSendScheduledMessages ====================
	schedTime := int(time.Now().Add(2 * time.Hour).Unix())
	pollReq := &tg.MessagesSendMediaRequest{
		Peer:     grpPeer,
		RandomID: 929920,
		Message:  "R6 Scheduled Poll Description",
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				Question:       tg.TextWithEntities{Text: "R6 Scheduled Poll?"},
				OpenAnswers:    true,
				ShuffleAnswers: true,
				PublicVoters:   true,
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt A"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt B"}, Option: []byte("1")},
				},
			},
		},
	}
	pollReq.Media.(*tg.InputMediaPoll).Poll.SetClosePeriod(600)
	pollReq.SetScheduleDate(schedTime)

	schedEnc, err := callRPC(t, gw, sMember, pollReq)
	if err != nil {
		t.Fatalf("MessagesSendMedia(scheduled poll): %v", err)
	}
	var schedTGID int
	var templatePollID string
	if upds, ok := schedEnc.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if ns, ok := u.(*tg.UpdateNewScheduledMessage); ok {
				if m, ok := ns.Message.(*tg.Message); ok {
					schedTGID = m.ID
				}
			}
		}
	}
	if schedTGID == 0 {
		t.Fatalf("expected UpdateNewScheduledMessage with non-zero ID, got %+v", schedEnc)
	}
	schedList, err := st.ListScheduledMessages(ctx, uMember.UID)
	if err != nil || len(schedList) == 0 {
		t.Fatalf("ListScheduledMessages: len=%d err=%v", len(schedList), err)
	}
	var tplPayload map[string]any
	_ = json.Unmarshal([]byte(schedList[0].PayloadJSON), &tplPayload)
	templatePollID, _ = tplPayload["poll_id"].(string)
	if templatePollID == "" {
		if pm, ok := tplPayload["poll"].(map[string]any); ok {
			templatePollID, _ = pm["poll_id"].(string)
		}
	}
	if templatePollID == "" {
		t.Fatalf("expected template poll_id in scheduled payload: %s", schedList[0].PayloadJSON)
	}
	tplPoll, err := st.GetPoll(ctx, templatePollID)
	if err != nil || tplPoll == nil {
		t.Fatalf("GetPoll(template): %v", err)
	}
	if _, err := st.GetMessageByID(ctx, tplPoll.MessageID); err == nil {
		t.Fatalf("expected NO audit message for unsent scheduled poll template %s", tplPoll.MessageID)
	}

	beforeSendNow := time.Now().UTC()
	sendNowEnc, err := callRPC(t, gw, sMember, &tg.MessagesSendScheduledMessagesRequest{
		Peer: grpPeer,
		ID:   []int{schedTGID},
	})
	if err != nil {
		t.Fatalf("MessagesSendScheduledMessages(poll): %v", err)
	}
	var deliveredTGMsgID int
	var deliveredMediaPoll *tg.MessageMediaPoll
	if upds, ok := sendNowEnc.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if ncm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if m, ok := ncm.Message.(*tg.Message); ok {
					deliveredTGMsgID = m.ID
					deliveredMediaPoll, _ = m.Media.(*tg.MessageMediaPoll)
				}
			}
		}
	}
	if deliveredTGMsgID == 0 || deliveredMediaPoll == nil {
		t.Fatalf("expected delivered UpdateNewChannelMessage with MessageMediaPoll, got %+v", sendNowEnc)
	}
	deliveredGoMsgID := gw.idMap.ResolveGoMsgID(deliveredTGMsgID)
	deliveredAudit, err := st.GetAuditMessage(ctx, deliveredGoMsgID)
	if err != nil || deliveredAudit == nil {
		t.Fatalf("GetAuditMessage(delivered): %v", err)
	}
	var delPayload map[string]any
	_ = json.Unmarshal([]byte(deliveredAudit.PayloadJSON), &delPayload)
	deliveredPollID, _ := delPayload["poll_id"].(string)
	if deliveredPollID == "" || deliveredPollID == templatePollID {
		t.Fatalf("R5 Logic P1-1 REGRESSION: expected fresh cloned poll_id != %q, got %q", templatePollID, deliveredPollID)
	}
	delPoll, err := st.GetPoll(ctx, deliveredPollID)
	if err != nil || delPoll == nil {
		t.Fatalf("GetPoll(delivered): %v", err)
	}
	if delPoll.MessageID != deliveredGoMsgID {
		t.Fatalf("R5 Logic P1-1 REGRESSION: delivered poll MessageID=%q != audit MessageID=%q", delPoll.MessageID, deliveredGoMsgID)
	}
	if delPoll.IsClosed || delPoll.TotalVoters != 0 || !delPoll.OpenAnswers || !delPoll.ShuffleAnswers || delPoll.Description != "R6 Scheduled Poll Description" {
		t.Fatalf("delivered poll metadata mismatch: %+v", delPoll)
	}
	if delPoll.CloseDate == nil || delPoll.CloseDate.Before(beforeSendNow.Add(590*time.Second)) {
		t.Fatalf("expected CloseDate recomputed relative to delivery time (+600s), got %v (before=%v)", delPoll.CloseDate, beforeSendNow)
	}
	// Voting on the delivered poll MUST succeed while leaving the template poll untouched with 0 votes!
	if _, err := callRPC(t, gw, sOwner, &tg.MessagesSendVoteRequest{
		Peer: grpPeer, MsgID: deliveredTGMsgID, Options: [][]byte{[]byte("0")},
	}); err != nil {
		t.Fatalf("MessagesSendVote on delivered scheduled poll failed: %v", err)
	}
	afterDelPoll, _ := st.GetPoll(ctx, deliveredPollID)
	afterTplPoll, _ := st.GetPoll(ctx, templatePollID)
	if afterDelPoll.TotalVoters != 1 || afterTplPoll.TotalVoters != 0 {
		t.Fatalf("expected delivered TotalVoters=1 & template TotalVoters=0, got %d / %d", afterDelPoll.TotalVoters, afterTplPoll.TotalVoters)
	}
}

func TestRound29_R7_MTProtoPollNilMapExfilProtectInlineAndRecover(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, uAlice := signInTestSession(t, gw, 92995, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 92996, "test02", "Test123456!")

	// ==================== 1. P0-1 + P2-1: messages.addPollAnswer on stored OptionMetaJSON=="null" MUST NOT panic ====================
	grp := &models.Group{
		GroupID: "g_r29_r7_mt_open", Name: "R7 MT Open", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	grpTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}
	bobSelfPeer := &tg.InputPeerSelf{}

	nullMsgID := "m_r29_r7_nullmeta_mt"
	nullPoll := &models.Poll{
		PollID:         "poll_r29_r7_nullmeta_mt",
		MessageID:      nullMsgID,
		ChannelID:      grp.GroupID,
		ChannelType:    models.ChannelTypeGroup,
		CreatorUID:     uAlice.UID,
		Question:       "MTProto Null Meta Poll?",
		OpenAnswers:    true,
		OptionMetaJSON: "null",
		Options:        []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	if err := st.CreatePoll(ctx, nullPoll); err != nil {
		t.Fatalf("CreatePoll(nullPoll): %v", err)
	}
	nullPayloadRaw, _ := json.Marshal(map[string]any{
		"type": models.MsgTypePoll, "message_id": nullMsgID, "from_uid": uAlice.UID,
		"poll_id": nullPoll.PollID, "poll": nullPoll, "text": "[投票] " + nullPoll.Question,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: nullMsgID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: string(nullPayloadRaw),
	})
	nullTGMsgID := gw.idMap.MsgID(nullMsgID)
	// Even if a pre-existing row in storage had raw "null", messages.addPollAnswer MUST NOT panic!
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer:   grpPeer,
		MsgID:  nullTGMsgID,
		Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Option C Safe"}},
	}); err != nil {
		t.Fatalf("P0-1 REGRESSION: messages.addPollAnswer failed on null OptionMetaJSON: %v", err)
	}
	afterAdd, _ := st.GetPoll(ctx, nullPoll.PollID)
	if afterAdd == nil || len(afterAdd.Options) != 3 || afterAdd.OptionMetaJSON == "null" {
		t.Fatalf("expected 3 options and normalized OptionMetaJSON after addPollAnswer, got %+v", afterAdd)
	}

	// Defense-in-depth P2-1: connMediaPool panic recovery + dispatchEnvelopeSafe closeConn on panic.
	mp := newConnMediaPool(2)
	mp.submit(func() { panic("synthetic mediaPool panic") })
	mp.wait() // MUST NOT deadlock or crash!
	closedOnPanic := false
	// Calling dispatchEnvelopeSafe with a nil *bin.Buffer triggers a nil-pointer dereference inside dispatchEnvelope;
	// verify it is recovered cleanly and calls closeConn.
	_, panicked := gw.dispatchEnvelopeSafe(&reqCtx{
		ctx:       ctx,
		session:   sBob,
		closeConn: func() { closedOnPanic = true },
		buf:       nil,
	})
	if !panicked || !closedOnPanic {
		t.Fatalf("P2-1 REGRESSION: expected dispatchEnvelopeSafe to recover panic & closeConn, got panicked=%v closed=%v", panicked, closedOnPanic)
	}

	// ==================== 2. P1-1: Block Exfiltration of PreHistoryHidden, Recalled, Unsent, Post-Ban & ProtectContent Polls ====================
	scheduleAndSendNow := func(sess *liveSession, targetUID, targetChanID string, targetChanType uint8, peer tg.InputPeerClass, schedID string, payload map[string]any) (bin.Encoder, error) {
		raw, _ := json.Marshal(payload)
		if err := st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: schedID, OwnerUID: targetUID, ChannelID: targetChanID, ChannelType: targetChanType,
			PayloadJSON: string(raw), SendAt: time.Now().UTC().Add(time.Hour), Status: "pending",
		}); err != nil {
			t.Fatalf("CreateScheduledMessage(%s): %v", schedID, err)
		}
		tgID := gw.idMap.MsgID(schedID)
		return callRPC(t, gw, sess, &tg.MessagesSendScheduledMessagesRequest{
			Peer: peer,
			ID:   []int{tgID},
		})
	}

	// (a) PreHistoryHidden group poll created BEFORE Bob joined:
	preGrp := &models.Group{
		GroupID: "g_r29_r7_prehist", Name: "R7 PreHistoryHidden", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID}, PreHistoryHidden: true,
	}
	if err := st.CreateGroup(ctx, preGrp); err != nil {
		t.Fatalf("CreateGroup(prehist): %v", err)
	}
	prePoll := &models.Poll{
		PollID: "poll_r7_prehist", MessageID: "m_r7_prehist", ChannelID: preGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uAlice.UID, Question: "SECRET_PREHISTORY_POLL",
		Options: []models.PollOption{{Index: 0, Text: "S1"}, {Index: 1, Text: "S2"}}, CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
	}
	_ = st.CreatePoll(ctx, prePoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: prePoll.MessageID, ChannelID: preGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`, CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
	})
	// Bob joins AFTER prePoll was created.
	if err := st.AddGroupMembers(ctx, preGrp.GroupID, []string{uBob.UID}); err != nil {
		t.Fatalf("AddGroupMembers(bob->prehist): %v", err)
	}
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_prehist", map[string]any{
		"type": models.MsgTypePoll, "poll_id": prePoll.PollID,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("P1-1 REGRESSION (PreHistoryHidden): expected 403 CHANNEL_PRIVATE, got %v", err)
	}

	// (b) Recalled poll in shared group:
	recPoll := &models.Poll{
		PollID: "poll_r7_recalled", MessageID: "m_r7_recalled", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uAlice.UID, Question: "SECRET_RECALLED_POLL",
		Options: []models.PollOption{{Index: 0, Text: "R1"}, {Index: 1, Text: "R2"}},
	}
	_ = st.CreatePoll(ctx, recPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: recPoll.MessageID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`, IsRecalled: true,
	})
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_recalled", map[string]any{
		"type": models.MsgTypePoll, "poll_id": recPoll.PollID,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("P1-1 REGRESSION (Recalled): expected 403 CHANNEL_PRIVATE, got %v", err)
	}

	// (c) Alice's unsent scheduled template poll in shared group (no audit message row):
	unsentPoll := &models.Poll{
		PollID: "poll_r7_unsent_tpl", MessageID: "m_r7_unsent_tpl_absent", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uAlice.UID, Question: "SECRET_UNSENT_POLL",
		Options: []models.PollOption{{Index: 0, Text: "U1"}, {Index: 1, Text: "U2"}},
	}
	_ = st.CreatePoll(ctx, unsentPoll)
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_unsent", map[string]any{
		"type": models.MsgTypePoll, "poll_id": unsentPoll.PollID,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("P1-1 REGRESSION (Unsent template): expected 403 CHANNEL_PRIVATE, got %v", err)
	}

	// (d) Post-ban creator Bob cloning his own group poll into Saved Messages:
	banGrp := &models.Group{
		GroupID: "g_r29_r7_mt_ban", Name: "R7 MT Ban", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
	}
	_ = st.CreateGroup(ctx, banGrp)
	bobOwnPoll := &models.Poll{
		PollID: "poll_r7_mt_bob_ban", MessageID: "m_r7_mt_bob_ban", ChannelID: banGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uBob.UID, Question: "Bob Own Poll", OpenAnswers: true,
		Options: []models.PollOption{{Index: 0, Text: "A"}, {Index: 1, Text: "B"}},
	}
	_ = st.CreatePoll(ctx, bobOwnPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: bobOwnPoll.MessageID, ChannelID: banGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uBob.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`,
	})
	_ = st.AddGroupBan(ctx, banGrp.GroupID, uBob.UID)
	_ = st.RemoveGroupMember(ctx, banGrp.GroupID, uBob.UID)
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_postban", map[string]any{
		"type": models.MsgTypePoll, "poll_id": bobOwnPoll.PollID,
	}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("P1-1 REGRESSION (Post-ban creator): expected 403 CHANNEL_PRIVATE, got %v", err)
	}

	// (e) Cross-channel ProtectContent group, GlobalProtectContent, and 1v1 DM NoForwards:
	protGrp := &models.Group{
		GroupID: "g_r29_r7_mt_prot", Name: "R7 MT Protected", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, protGrp)
	protPoll := &models.Poll{
		PollID: "poll_r7_mt_prot", MessageID: "m_r7_mt_prot", ChannelID: protGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uAlice.UID, Question: "Protected Poll",
		Options: []models.PollOption{{Index: 0, Text: "P1"}, {Index: 1, Text: "P2"}},
	}
	_ = st.CreatePoll(ctx, protPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: protPoll.MessageID, ChannelID: protGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`,
	})
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_prot_grp", map[string]any{
		"type": models.MsgTypePoll, "poll_id": protPoll.PollID,
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("P1-1 REGRESSION (ProtectContent group): expected 403 CHAT_FORWARDS_RESTRICTED, got %v", err)
	}

	// GlobalProtectContent=true blocks cross-channel clone of open group poll:
	origSettings, _ := st.GetSettings(ctx)
	gpcSettings := origSettings
	gpcSettings.Features.GlobalProtectContent = true
	_ = st.UpdateSettings(ctx, gpcSettings)
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_gpc", map[string]any{
		"type": models.MsgTypePoll, "poll_id": nullPoll.PollID,
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("P1-1 REGRESSION (GlobalProtectContent): expected 403 CHAT_FORWARDS_RESTRICTED, got %v", err)
	}
	_ = st.UpdateSettings(ctx, origSettings)

	// 1v1 DM NoForwards blocks cross-channel clone into Saved Messages:
	dmCanon := auditChannelKey(uAlice.UID, uBob.UID, models.ChannelTypePerson)
	dmPoll := &models.Poll{
		PollID: "poll_r7_mt_dm_nf", MessageID: "m_r7_mt_dm_nf", ChannelID: dmCanon, ChannelType: models.ChannelTypePerson,
		CreatorUID: uAlice.UID, Question: "DM NoForwards Poll",
		Options: []models.PollOption{{Index: 0, Text: "D1"}, {Index: 1, Text: "D2"}},
	}
	_ = st.CreatePoll(ctx, dmPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: dmPoll.MessageID, ChannelID: dmCanon, ChannelType: models.ChannelTypePerson,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`,
	})
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{
		UserUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson, ProtectContent: true,
	})
	if _, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_dm_nf", map[string]any{
		"type": models.MsgTypePoll, "poll_id": dmPoll.PollID,
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("P1-1 REGRESSION (DM NoForwards): expected 403 CHAT_FORWARDS_RESTRICTED, got %v", err)
	}

	// ==================== 3. P1-2: Inline Validation, XSS, MediaJSON, allow_poll_extensions=false, embed_links & AddedBy Strip ====================
	if _, err := scheduleAndSendNow(sBob, uBob.UID, grp.GroupID, models.ChannelTypeGroup, grpPeer, "sch_r7_mt_xss", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "MT XSS?",
			"options":  []map[string]any{{"text": "A", "link_url": "javascript:alert(1)"}, {"text": "B"}},
		},
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P1-2 REGRESSION (MT inline javascript:): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	if _, err := scheduleAndSendNow(sBob, uBob.UID, grp.GroupID, models.ChannelTypeGroup, grpPeer, "sch_r7_mt_badmedia", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "MT BadMedia?",
			"options":  []map[string]any{{"text": "A", "media_json": `{"url":"data:text/html,xss"}`}, {"text": "B"}},
		},
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P1-2 REGRESSION (MT inline bad media_json): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	if _, err := scheduleAndSendNow(sBob, uBob.UID, grp.GroupID, models.ChannelTypeGroup, grpPeer, "sch_r7_mt_nullmeta", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question":         "MT NullMeta?",
			"option_meta_json": "null",
			"options":          []map[string]any{{"text": "A"}, {"text": "B"}},
		},
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P1-2 REGRESSION (MT inline option_meta_json=null): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}

	// allow_poll_extensions=false blocks inline option link_url:
	noExt := origSettings
	noExt.Features.AllowPollExtensions = false
	_ = st.UpdateSettings(ctx, noExt)
	if _, err := scheduleAndSendNow(sBob, uBob.UID, grp.GroupID, models.ChannelTypeGroup, grpPeer, "sch_r7_mt_noext", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "MT NoExt Link?",
			"options":  []map[string]any{{"text": "A", "link_url": "https://example.com"}, {"text": "B"}},
		},
	}); !tgerr.Is(err, "POLL_EXTENSIONS_DISABLED_BY_ADMIN") {
		t.Fatalf("P1-2 REGRESSION (MT allow_poll_extensions=false option link_url): expected 403 POLL_EXTENSIONS_DISABLED_BY_ADMIN, got %v", err)
	}
	_ = st.UpdateSettings(ctx, origSettings)

	// Group embed_links restriction MUST block BOTH inline link poll AND DB poll_id link poll BEFORE CreatePoll:
	nlGrp := &models.Group{
		GroupID: "g_r29_r7_mt_nolinks", Name: "R7 MT NoLinks", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	_ = st.CreateGroup(ctx, nlGrp)
	nlTGID := gw.idMap.GroupID(ctx, st, nlGrp.GroupID)
	nlPeer := &tg.InputPeerChannel{ChannelID: nlTGID, AccessHash: gw.idMap.AccessHash("channel", nlTGID)}
	if _, err := scheduleAndSendNow(sBob, uBob.UID, nlGrp.GroupID, models.ChannelTypeGroup, nlPeer, "sch_r7_mt_nl_inline", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "NoLinks Inline MT",
			"options":  []map[string]any{{"text": "A", "link_url": "https://blocked.example/mt"}, {"text": "B"}},
		},
	}); !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT group embed_links inline): expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN, got %v", err)
	}
	dbLinkPoll := &models.Poll{
		PollID: "poll_r7_mt_dblink", MessageID: "m_r7_mt_dblink", ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		CreatorUID: uAlice.UID, Question: "DB Plain", Description: "Visit https://blocked.example/desc",
		Options: []models.PollOption{{Index: 0, Text: "X"}, {Index: 1, Text: "Y"}},
	}
	_ = st.CreatePoll(ctx, dbLinkPoll)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: dbLinkPoll.MessageID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypePoll, PayloadJSON: `{"type":5}`,
	})
	if _, err := scheduleAndSendNow(sBob, uBob.UID, nlGrp.GroupID, models.ChannelTypeGroup, nlPeer, "sch_r7_mt_nl_db", map[string]any{
		"type": models.MsgTypePoll, "poll_id": dbLinkPoll.PollID,
	}); !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT group embed_links DB poll_id): expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN, got %v", err)
	}
	// Verify both NoLinks-rejected scheduled entries remained pending (rejected BEFORE ClaimScheduledMessageByID & CreatePoll -> 0 orphan polls).
	if bobScheds, sErr := st.ListScheduledMessages(ctx, uBob.UID); sErr == nil {
		pendingCount := 0
		for _, sm := range bobScheds {
			if (sm.ID == "sch_r7_mt_nl_inline" || sm.ID == "sch_r7_mt_nl_db") && sm.Status == "pending" {
				pendingCount++
			}
		}
		if pendingCount != 2 {
			t.Fatalf("expected both NoLinks-rejected scheduled polls to remain pending before CreatePoll, got %d/2", pendingCount)
		}
	}

	// Valid inline poll strips spoofed added_by="u_admin":
	stripRes, err := scheduleAndSendNow(sBob, uBob.UID, uBob.UID, models.ChannelTypePerson, bobSelfPeer, "sch_r7_mt_strip", map[string]any{
		"type": models.MsgTypePoll,
		"poll": map[string]any{
			"question": "MT Strip AddedBy",
			"options": []map[string]any{
				{"text": "Opt 1", "added_by": "u_admin", "link_url": "https://example.com/mt-ok"},
				{"text": "Opt 2"},
			},
		},
	})
	if err != nil {
		t.Fatalf("expected valid MT inline scheduled poll to succeed, got %v", err)
	}
	var stripMsgID string
	if upds, ok := stripRes.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					stripMsgID = gw.idMap.ResolveGoMsgID(m.ID)
				}
			}
		}
	}
	if stripMsgID == "" {
		t.Fatalf("expected UpdateNewMessage for MT inline scheduled poll, got %+v", stripRes)
	}
	stripAudit, _ := st.GetAuditMessage(ctx, stripMsgID)
	var stripPayload map[string]any
	_ = json.Unmarshal([]byte(stripAudit.PayloadJSON), &stripPayload)
	stripPollID, _ := stripPayload["poll_id"].(string)
	stripPoll, _ := st.GetPoll(ctx, stripPollID)
	if stripPoll == nil || stripPoll.Options[0].AddedBy != "" || stripPoll.Options[0].AddedAt != nil {
		t.Fatalf("P1-2 REGRESSION (MT added_by strip): got %+v", stripPoll)
	}
	if stripPoll.Options[0].LinkURL != "https://example.com/mt-ok" {
		t.Fatalf("expected valid https link_url preserved on MT inline poll: %+v", stripPoll.Options[0])
	}
}

func TestRound29_R8_MTProtoPollAuditBindingForwardAndParity(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 92980, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 92981, "test02", "Test123456!")
	malHash, _ := bcrypt.GenerateFromPassword([]byte("Mallory123456!"), bcrypt.MinCost)
	if err := st.CreateUser(ctx, &models.User{
		UID: "u_r29_r8_mallory", Username: "mallory_r8", Nickname: "MalloryR8",
		PasswordHash: string(malHash), Role: "user", Status: "active", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateUser(mallory_r8): %v", err)
	}
	sMallory, uMallory := signInTestSession(t, gw, 92982, "mallory_r8", "Mallory123456!")

	// ==================== 1. P0-1: ALL 7 MTProto Poll RPCs Reject Unbound/Forged AuditMessage ====================
	secretGrp := &models.Group{
		GroupID: "g_r29_r8_mt_secret", Name: "R8 MT Secret", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, secretGrp)
	secretTGID := gw.idMap.GroupID(ctx, st, secretGrp.GroupID)
	secretPeer := &tg.InputPeerChannel{ChannelID: secretTGID, AccessHash: gw.idMap.AccessHash("channel", secretTGID)}

	// Alice creates a legitimate non-anonymous OpenAnswers=false poll in secretGrp via MTProto InputMediaPoll.
	createRes, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     secretPeer,
		RandomID: 929801,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				PublicVoters: true,
				OpenAnswers:  false,
				Question:     tg.TextWithEntities{Text: "Secret Executive Vote"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Option Alpha"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Option Beta"}, Option: []byte("1")},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Alice create secret poll: %v", err)
	}
	var secretPollTGMsgID int
	if upds, ok := createRes.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					secretPollTGMsgID = m.ID
				}
			}
		}
	}
	if secretPollTGMsgID == 0 {
		t.Fatalf("expected secret poll msg ID, got %+v", createRes)
	}
	// Alice votes on Option 0 so voter PII & tallies exist.
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendVoteRequest{
		Peer: secretPeer, MsgID: secretPollTGMsgID, Options: [][]byte{[]byte("0")},
	}); err != nil {
		t.Fatalf("Alice SendVote on secret poll: %v", err)
	}
	secretAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(secretPollTGMsgID))
	var secretPayload map[string]any
	_ = json.Unmarshal([]byte(secretAudit.PayloadJSON), &secretPayload)
	victimPollID, _ := secretPayload["poll_id"].(string)
	if victimPollID == "" {
		t.Fatalf("expected victimPollID in secretAudit, got %s", secretAudit.PayloadJSON)
	}

	// Attacker Mallory owns malGrp and plants a forged AuditMessage pointing to victimPollID (plus one in Saved Messages).
	malGrp := &models.Group{
		GroupID: "g_r29_r8_mt_mal", Name: "R8 MT Mal", Kind: models.GroupKindGroup,
		OwnerUID: uMallory.UID, MemberUIDs: []string{uMallory.UID},
	}
	_ = st.CreateGroup(ctx, malGrp)
	malTGID := gw.idMap.GroupID(ctx, st, malGrp.GroupID)
	malPeer := &tg.InputPeerChannel{ChannelID: malTGID, AccessHash: gw.idMap.AccessHash("channel", malTGID)}
	malSelfPeer := &tg.InputPeerSelf{}

	forgedGrpMsgID := "m_r8_forged_grp"
	forgedGrpTGID := gw.idMap.MsgID(forgedGrpMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: forgedGrpMsgID, ChannelID: malGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		FromUID: uMallory.UID, MsgType: models.MsgTypePoll, TGMsgID: forgedGrpTGID,
		PayloadJSON: fmt.Sprintf(`{"type":5,"poll_id":%q,"poll":{"poll_id":%q}}`, victimPollID, victimPollID),
		CreatedAt:   time.Now().UTC(),
	})
	forgedSavedMsgID := "m_r8_forged_saved"
	forgedSavedTGID := gw.idMap.MsgID(forgedSavedMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: forgedSavedMsgID, ChannelID: auditChannelKey(uMallory.UID, uMallory.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson, FromUID: uMallory.UID, MsgType: models.MsgTypePoll, TGMsgID: forgedSavedTGID,
		PayloadJSON: fmt.Sprintf(`{"type":5,"poll_id":%q,"poll":{"poll_id":%q}}`, victimPollID, victimPollID),
		CreatedAt:   time.Now().UTC(),
	})

	// Site 5: MessagesGetHistory (mapAuditMessage) MUST NOT leak foreign DB poll!
	histObj, err := callRPC(t, gw, sMallory, &tg.MessagesGetHistoryRequest{Peer: malPeer, Limit: 10})
	if err != nil {
		t.Fatalf("Mallory GetHistory(malPeer): %v", err)
	}
	var histMsgs []tg.MessageClass
	switch hm := histObj.(type) {
	case *tg.MessagesChannelMessages:
		histMsgs = hm.Messages
	case *tg.MessagesMessages:
		histMsgs = hm.Messages
	case *tg.MessagesMessagesSlice:
		histMsgs = hm.Messages
	}
	for _, mc := range histMsgs {
		if m, ok := mc.(*tg.Message); ok && m.ID == forgedGrpTGID {
			if m.Media != nil {
				t.Fatalf("P0-1 REGRESSION (mapAuditMessage): foreign poll leaked into GetHistory media: %#v", m.Media)
			}
		}
	}

	// Site 3: MessagesGetPollResults MUST reject unbound forged audit!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesGetPollResultsRequest{Peer: malPeer, MsgID: forgedGrpTGID}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (GetPollResults): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 4: MessagesGetPollVotes MUST reject unbound forged audit!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesGetPollVotesRequest{Peer: malPeer, ID: forgedGrpTGID, Limit: 20}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (GetPollVotes): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 2: MessagesSendVote MUST reject unbound forged audit!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesSendVoteRequest{Peer: malPeer, MsgID: forgedGrpTGID, Options: [][]byte{[]byte("1")}}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (SendVote): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 1a: MessagesAddPollAnswer MUST reject unbound forged audit (blocks OpenAnswers=false privilege escalation)!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesAddPollAnswerRequest{
		Peer: malPeer, MsgID: forgedGrpTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Hijacked Opt"}},
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (AddPollAnswer): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 1b: MessagesDeletePollAnswer MUST reject unbound forged audit!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesDeletePollAnswerRequest{
		Peer: malPeer, MsgID: forgedGrpTGID, Option: []byte("0"),
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (DeletePollAnswer): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 6: MessagesEditMessage (ClosePoll) MUST reject unbound forged audit (from both malGrp and Saved Messages)!
	closeReqGrp := &tg.MessagesEditMessageRequest{Peer: malPeer, ID: forgedGrpTGID}
	closeReqGrp.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sMallory, closeReqGrp); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (EditMessage ClosePoll malGrp): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	closeReqSaved := &tg.MessagesEditMessageRequest{Peer: malSelfPeer, ID: forgedSavedTGID}
	closeReqSaved.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sMallory, closeReqSaved); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (EditMessage ClosePoll Saved): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	// Site 7: MessagesForwardMessages MUST reject unbound forged audit!
	if _, err := callRPC(t, gw, sMallory, &tg.MessagesForwardMessagesRequest{
		FromPeer: malPeer, ToPeer: malSelfPeer, ID: []int{forgedGrpTGID}, RandomID: []int64{929809},
	}); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (ForwardMessages): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}

	// Verify victim poll remained 100% untouched!
	victimAfter, _ := st.GetPoll(ctx, victimPollID)
	if victimAfter == nil || victimAfter.IsClosed || len(victimAfter.Options) != 2 || victimAfter.TotalVoters != 1 {
		t.Fatalf("P0-1 REGRESSION: victim poll mutated after hijack attempts: %+v", victimAfter)
	}

	// Post-ban creator closing an old group poll via Saved Messages forged audit OR group peer MUST fail!
	banGrp := &models.Group{
		GroupID: "g_r29_r8_mt_ban", Name: "R8 Ban", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
	}
	_ = st.CreateGroup(ctx, banGrp)
	banTGID := gw.idMap.GroupID(ctx, st, banGrp.GroupID)
	banPeer := &tg.InputPeerChannel{ChannelID: banTGID, AccessHash: gw.idMap.AccessHash("channel", banTGID)}
	bobBanCreate, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer: banPeer, RandomID: 929810,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			Question: tg.TextWithEntities{Text: "Bob Group Poll"},
			Answers:  []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "A"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "B"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("Bob create poll in banGrp: %v", err)
	}
	var bobBanTGMsgID int
	for _, u := range bobBanCreate.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				bobBanTGMsgID = m.ID
			}
		}
	}
	bobBanAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(bobBanTGMsgID))
	var bobBanPayload map[string]any
	_ = json.Unmarshal([]byte(bobBanAudit.PayloadJSON), &bobBanPayload)
	bobBanPollID, _ := bobBanPayload["poll_id"].(string)
	// Kick & ban Bob from banGrp, then try closing via BOTH banPeer and forged Saved Messages audit.
	_ = st.AddGroupBan(ctx, banGrp.GroupID, uBob.UID)
	_ = st.RemoveGroupMember(ctx, banGrp.GroupID, uBob.UID)
	bobCloseGrp := &tg.MessagesEditMessageRequest{Peer: banPeer, ID: bobBanTGMsgID}
	bobCloseGrp.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sBob, bobCloseGrp); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("P0-1 REGRESSION (post-ban ClosePoll group): expected 403 CHANNEL_PRIVATE, got %v", err)
	}
	bobForgedSavedID := "m_r8_bob_saved_close"
	bobForgedSavedTGID := gw.idMap.MsgID(bobForgedSavedID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: bobForgedSavedID, ChannelID: auditChannelKey(uBob.UID, uBob.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson, FromUID: uBob.UID, MsgType: models.MsgTypePoll, TGMsgID: bobForgedSavedTGID,
		PayloadJSON: fmt.Sprintf(`{"type":5,"poll_id":%q,"poll":{"poll_id":%q}}`, bobBanPollID, bobBanPollID),
		CreatedAt:   time.Now().UTC(),
	})
	bobCloseSaved := &tg.MessagesEditMessageRequest{Peer: &tg.InputPeerSelf{}, ID: bobForgedSavedTGID}
	bobCloseSaved.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sBob, bobCloseSaved); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("P0-1 REGRESSION (post-ban ClosePoll Saved): expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	if pAfter, _ := st.GetPoll(ctx, bobBanPollID); pAfter == nil || pAfter.IsClosed {
		t.Fatalf("P0-1 REGRESSION: banned creator closed group poll: %+v", pAfter)
	}

	// ==================== 2. Positive Regression Checks: Bound Polls Across Group, 1v1 DM & Saved Messages ====================
	// (a) Group positive flow (using Alice's legitimate secretGrp poll):
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesGetPollResultsRequest{Peer: secretPeer, MsgID: secretPollTGMsgID}); err != nil {
		t.Fatalf("legitimate group GetPollResults failed: %v", err)
	}
	if vList, err := callRPC(t, gw, sAlice, &tg.MessagesGetPollVotesRequest{Peer: secretPeer, ID: secretPollTGMsgID, Limit: 10}); err != nil || vList.(*tg.MessagesVotesList).Count != 1 {
		t.Fatalf("legitimate group GetPollVotes failed: res=%+v err=%v", vList, err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesAddPollAnswerRequest{
		Peer: secretPeer, MsgID: secretPollTGMsgID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Gamma"}},
	}); err != nil {
		t.Fatalf("legitimate group creator AddPollAnswer failed: %v", err)
	}
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesDeletePollAnswerRequest{
		Peer: secretPeer, MsgID: secretPollTGMsgID, Option: []byte("2"),
	}); err != nil {
		t.Fatalf("legitimate group creator DeletePollAnswer failed: %v", err)
	}
	aliceCloseGrp := &tg.MessagesEditMessageRequest{Peer: secretPeer, ID: secretPollTGMsgID}
	aliceCloseGrp.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sAlice, aliceCloseGrp); err != nil {
		t.Fatalf("legitimate group EditMessage ClosePoll failed: %v", err)
	}

	// (b) 1v1 DM positive flow (Alice -> Bob):
	bobTGUID := gw.idMap.UserID(ctx, st, uBob.UID)
	aliceTGUID := gw.idMap.UserID(ctx, st, uAlice.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGUID, AccessHash: gw.idMap.AccessHash("user", bobTGUID)}
	alicePeer := &tg.InputPeerUser{UserID: aliceTGUID, AccessHash: gw.idMap.AccessHash("user", aliceTGUID)}
	dmCreate, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 929820,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			PublicVoters: true, OpenAnswers: true,
			Question: tg.TextWithEntities{Text: "DM Lunch?"},
			Answers:  []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Ramen"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "Sushi"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("legitimate DM InputMediaPoll failed: %v", err)
	}
	var dmPollTGMsgID int
	for _, u := range dmCreate.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				dmPollTGMsgID = m.ID
			}
		}
	}
	if dmPollTGMsgID == 0 {
		t.Fatalf("expected DM poll msg ID")
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSendVoteRequest{Peer: alicePeer, MsgID: dmPollTGMsgID, Options: [][]byte{[]byte("0")}}); err != nil {
		t.Fatalf("legitimate DM SendVote failed: %v", err)
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesGetPollResultsRequest{Peer: alicePeer, MsgID: dmPollTGMsgID}); err != nil {
		t.Fatalf("legitimate DM GetPollResults failed: %v", err)
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{Peer: alicePeer, MsgID: dmPollTGMsgID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Tacos"}}}); err != nil {
		t.Fatalf("legitimate DM AddPollAnswer failed: %v", err)
	}

	// (c) Saved Messages positive flow:
	savedCreate, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: &tg.InputPeerSelf{}, RandomID: 929821,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			OpenAnswers: true,
			Question:    tg.TextWithEntities{Text: "Saved Checklist?"},
			Answers:     []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "One"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "Two"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("legitimate Saved Messages InputMediaPoll failed: %v", err)
	}
	var savedPollTGMsgID int
	for _, u := range savedCreate.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				savedPollTGMsgID = m.ID
			}
		}
	}
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendVoteRequest{Peer: &tg.InputPeerSelf{}, MsgID: savedPollTGMsgID, Options: [][]byte{[]byte("1")}}); err != nil {
		t.Fatalf("legitimate Saved Messages SendVote failed: %v", err)
	}
	savedClose := &tg.MessagesEditMessageRequest{Peer: &tg.InputPeerSelf{}, ID: savedPollTGMsgID}
	savedClose.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
	if _, err := callRPC(t, gw, sAlice, savedClose); err != nil {
		t.Fatalf("legitimate Saved Messages ClosePoll failed: %v", err)
	}

	// ==================== 3. P1-1: MessagesForwardMessages allow_poll_extensions & live DB PollContainsLink ====================
	openGrp := &models.Group{
		GroupID: "g_r29_r8_mt_open", Name: "R8 MT Open", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
	}
	_ = st.CreateGroup(ctx, openGrp)
	openTGID := gw.idMap.GroupID(ctx, st, openGrp.GroupID)
	openPeer := &tg.InputPeerChannel{ChannelID: openTGID, AccessHash: gw.idMap.AccessHash("channel", openTGID)}

	nlGrp := &models.Group{
		GroupID: "g_r29_r8_mt_nolinks", Name: "R8 MT NoLinks", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
		DefaultBannedRightsJSON: `{"embed_links":true}`,
	}
	_ = st.CreateGroup(ctx, nlGrp)
	nlTGID := gw.idMap.GroupID(ctx, st, nlGrp.GroupID)
	nlPeer := &tg.InputPeerChannel{ChannelID: nlTGID, AccessHash: gw.idMap.AccessHash("channel", nlTGID)}

	// Create an open poll in openGrp with clean question/options initially, then append a link option dynamically (stale audit payload has NO link!).
	fwdSrcCreate, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: openPeer, RandomID: 929830,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			OpenAnswers: true,
			Question:    tg.TextWithEntities{Text: "Clean Forward Poll"},
			Answers:     []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Alpha"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "Beta"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("create fwdSrc poll: %v", err)
	}
	var fwdSrcTGID int
	for _, u := range fwdSrcCreate.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				fwdSrcTGID = m.ID
			}
		}
	}
	// (a) allow_poll_extensions=false MUST block forwarding an OpenAnswers=true poll!
	origSet, _ := st.GetSettings(ctx)
	noExtSet := origSet
	noExtSet.Features.AllowPollExtensions = false
	_ = st.UpdateSettings(ctx, noExtSet)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesForwardMessagesRequest{
		FromPeer: openPeer, ToPeer: &tg.InputPeerSelf{}, ID: []int{fwdSrcTGID}, RandomID: []int64{929831},
	}); !tgerr.Is(err, "POLL_EXTENSIONS_DISABLED_BY_ADMIN") {
		t.Fatalf("P1-1 REGRESSION (ForwardMessages allow_poll_extensions=false): expected 403 POLL_EXTENSIONS_DISABLED_BY_ADMIN, got %v", err)
	}
	_ = st.UpdateSettings(ctx, origSet)

	// (b) Append a link option to the live DB poll (so stale audit payload lacks it) -> forwarding into NoLinks group MUST fail!
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesAddPollAnswerRequest{
		Peer: openPeer, MsgID: fwdSrcTGID,
		Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Check https://evil.example/live"}},
	}); err != nil {
		t.Fatalf("Alice append link option: %v", err)
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesForwardMessagesRequest{
		FromPeer: openPeer, ToPeer: nlPeer, ID: []int{fwdSrcTGID}, RandomID: []int64{929832},
	}); !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
		t.Fatalf("P1-1 REGRESSION (ForwardMessages live DB PollContainsLink): expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN, got %v", err)
	}

	// ==================== 4. P1-2: MTProto InputMediaPoll >10 Options & handleMessagesAddPollAnswer Parity ====================
	// (a) InputMediaPoll >10 options blocked under allow_poll_extensions=false (10 succeeds, 13 -> MESSAGE_TOO_LONG).
	makeAnswers := func(n int) []tg.PollAnswerClass {
		out := make([]tg.PollAnswerClass, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, &tg.PollAnswer{Text: tg.TextWithEntities{Text: fmt.Sprintf("Opt %d", i+1)}, Option: []byte(fmt.Sprintf("%d", i))})
		}
		return out
	}
	_ = st.UpdateSettings(ctx, noExtSet)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer: openPeer, RandomID: 929840,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{Question: tg.TextWithEntities{Text: "11 opts MT"}, Answers: makeAnswers(11)}},
	}); !tgerr.Is(err, "POLL_EXTENSIONS_DISABLED_BY_ADMIN") {
		t.Fatalf("P1-2 REGRESSION (MT InputMediaPoll 11 opts !allow_poll_extensions): expected 403 POLL_EXTENSIONS_DISABLED_BY_ADMIN, got %v", err)
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer: openPeer, RandomID: 929841,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{Question: tg.TextWithEntities{Text: "13 opts MT"}, Answers: makeAnswers(13)}},
	}); !tgerr.Is(err, "MESSAGE_TOO_LONG") {
		t.Fatalf("expected 13 opts MT -> 400 MESSAGE_TOO_LONG, got %v", err)
	}
	if _, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer: openPeer, RandomID: 929842,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{Question: tg.TextWithEntities{Text: "10 opts MT"}, Answers: makeAnswers(10)}},
	}); err != nil {
		t.Fatalf("expected 10 opts MT under !allow_poll_extensions to succeed, got %v", err)
	}
	_ = st.UpdateSettings(ctx, origSet)

	// (b) handleMessagesAddPollAnswer: validateMTProtoMessageAndEntities + group mute / IsMutedAll / SendMessages / SendPolls / EmbedLinks!
	nlPollCreate, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: nlPeer, RandomID: 929850,
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			OpenAnswers: true,
			Question:    tg.TextWithEntities{Text: "NL Open Poll"},
			Answers:     []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "A"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "B"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("Alice create NL open poll: %v", err)
	}
	var nlPollTGID int
	for _, u := range nlPollCreate.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				nlPollTGID = m.ID
			}
		}
	}
	// Unsafe javascript: entity -> 400 MESSAGE_TOO_LONG!
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: nlPeer, MsgID: nlPollTGID,
		Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{
			Text:     "Click",
			Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "javascript:alert(1)"}},
		}},
	}); !tgerr.Is(err, "MESSAGE_TOO_LONG") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer unsafe entity): expected 400 MESSAGE_TOO_LONG, got %v", err)
	}
	// Out-of-bounds entity offset -> 400 MESSAGE_TOO_LONG!
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: nlPeer, MsgID: nlPollTGID,
		Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{
			Text:     "Hi",
			Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 99}},
		}},
	}); !tgerr.Is(err, "MESSAGE_TOO_LONG") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer OOB entity): expected 400 MESSAGE_TOO_LONG, got %v", err)
	}
	// Group EmbedLinks blocks Bob adding URL in text, bare domain, TextURL entity, or InputMediaWebPage!
	for _, ans := range []tg.PollAnswerClass{
		&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Go https://evil.com"}},
		&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Go evil.com"}},
		&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Click", Entities: []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "https://evil.com"}}}},
		&tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Web"}, Media: &tg.InputMediaWebPage{URL: "https://evil.com"}},
	} {
		if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
			Peer: nlPeer, MsgID: nlPollTGID, Answer: ans,
		}); !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer EmbedLinks): expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN, got %v", err)
		}
	}
	// Clean text option succeeds for Bob in NoLinks group!
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: nlPeer, MsgID: nlPollTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "Clean Option"}},
	}); err != nil {
		t.Fatalf("expected clean MT AddPollAnswer in NoLinks group to succeed, got %v", err)
	}

	// SendPolls, SendMessages, IsMutedAll, and member mute block Bob on openGrp poll!
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, openGrp.GroupID, false, `{"send_polls":true}`)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: openPeer, MsgID: fwdSrcTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "No SendPolls"}},
	}); !tgerr.Is(err, "CHAT_SEND_POLL_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer SendPolls): expected 403 CHAT_SEND_POLL_FORBIDDEN, got %v", err)
	}
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, openGrp.GroupID, false, `{"send_messages":true}`)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: openPeer, MsgID: fwdSrcTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "No SendMessages"}},
	}); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer SendMessages): expected 403 CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, openGrp.GroupID, true, `{}`)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: openPeer, MsgID: fwdSrcTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "No MutedAll"}},
	}); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer IsMutedAll): expected 403 CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	_, _ = st.UpdateGroupDefaultBannedRights(ctx, openGrp.GroupID, false, `{}`)
	mutedTrue := true
	mutedFalse := false
	_ = st.UpdateGroupMember(ctx, openGrp.GroupID, uBob.UID, nil, &mutedTrue)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesAddPollAnswerRequest{
		Peer: openPeer, MsgID: fwdSrcTGID, Answer: &tg.InputPollAnswer{Text: tg.TextWithEntities{Text: "No MemberMute"}},
	}); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-2 REGRESSION (MT AddPollAnswer MemberMute): expected 403 CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	_ = st.UpdateGroupMember(ctx, openGrp.GroupID, uBob.UID, nil, &mutedFalse)
}

type failInjectStoreR9MT struct {
	*store.MemoryStore
	failSettings  bool
	failGroup     bool
	groupNotFound bool
}

func (f *failInjectStoreR9MT) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	if f.failSettings {
		return models.SystemSettings{}, errors.New("injected db settings error")
	}
	return f.MemoryStore.GetSettings(ctx)
}

func (f *failInjectStoreR9MT) GetGroup(ctx context.Context, groupID string) (*models.Group, error) {
	if f.groupNotFound {
		return nil, store.ErrNotFound
	}
	if f.failGroup {
		return nil, errors.New("injected db group error")
	}
	return f.MemoryStore.GetGroup(ctx, groupID)
}

func TestRound29_R9_ScheduledPollPreviewAndGroupAdminClosePoll(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	// Note: gw.hub == nil (standalone gateway) so this also exercises standalone push parity on ClosePoll!
	sAlice, uAlice := signInTestSession(t, gw, 92991, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 92992, "test02", "Test123456!")
	createUser := func(uid, username, nick string, sessID int64) (*liveSession, *models.User) {
		h, _ := bcrypt.GenerateFromPassword([]byte("Pass123456!"), bcrypt.MinCost)
		if err := st.CreateUser(ctx, &models.User{
			UID: uid, Username: username, Nickname: nick,
			PasswordHash: string(h), Role: "user", Status: "active", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", uid, err)
		}
		return signInTestSession(t, gw, sessID, username, "Pass123456!")
	}
	sCarol, uCarol := createUser("u_r29_r9_carol", "carol_r9", "CarolR9", 92993)
	sDave, uDave := createUser("u_r29_r9_dave", "dave_r9", "DaveR9", 92994)
	sMallory, uMallory := createUser("u_r29_r9_mallory", "mallory_r9", "MalloryR9", 92995)

	// ==================== 1. Logic P1-1: Scheduled Poll Preview Restoration (ZERO Security Weakening) ====================
	mainGrp := &models.Group{
		GroupID: "g_r29_r9_main", Name: "R9 Main Group", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID, uCarol.UID, uDave.UID},
	}
	if err := st.CreateGroup(ctx, mainGrp); err != nil {
		t.Fatalf("CreateGroup(mainGrp): %v", err)
	}
	if err := st.SetGroupAdmin(ctx, mainGrp.GroupID, uBob.UID, uAlice.UID, "admin", map[string]bool{"edit_messages": true}, "Admin"); err != nil {
		t.Fatalf("promote Bob to admin: %v", err)
	}
	mainTGID := gw.idMap.GroupID(ctx, st, mainGrp.GroupID)
	mainPeer := &tg.InputPeerChannel{ChannelID: mainTGID, AccessHash: gw.idMap.AccessHash("channel", mainTGID)}

	targetGrp := &models.Group{
		GroupID: "g_r29_r9_target", Name: "R9 Target Group", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID},
	}
	_ = st.CreateGroup(ctx, targetGrp)
	targetTGID := gw.idMap.GroupID(ctx, st, targetGrp.GroupID)
	targetPeer := &tg.InputPeerChannel{ChannelID: targetTGID, AccessHash: gw.idMap.AccessHash("channel", targetTGID)}

	extractSchedPollMsg := func(upds *tg.Updates) (*tg.Message, *tg.MessageMediaPoll) {
		if upds == nil {
			return nil, nil
		}
		for _, u := range upds.Updates {
			if snm, ok := u.(*tg.UpdateNewScheduledMessage); ok {
				if m, ok := snm.Message.(*tg.Message); ok {
					mp, _ := m.Media.(*tg.MessageMediaPoll)
					return m, mp
				}
			}
		}
		return nil, nil
	}

	// (a) Schedule super poll via MessagesSendMediaRequest (with ScheduleDate + Description + RepeatPeriod)
	schedDate := int(time.Now().UTC().Add(2 * time.Hour).Unix())
	schedCreateReq := &tg.MessagesSendMediaRequest{
		Peer:         mainPeer,
		RandomID:     929901,
		Message:      "Scheduled Poll Description",
		ScheduleDate: schedDate,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				PublicVoters: true,
				OpenAnswers:  true,
				Question:     tg.TextWithEntities{Text: "Scheduled R9 Question?"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt 1"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Opt 2"}, Option: []byte("1")},
				},
			},
		},
	}
	schedCreateReq.SetScheduleRepeatPeriod(86400)
	schedCreateObj, err := callRPC(t, gw, sAlice, schedCreateReq)
	if err != nil {
		t.Fatalf("schedule poll failed: %v", err)
	}
	schedMsg, schedMP := extractSchedPollMsg(schedCreateObj.(*tg.Updates))
	if schedMsg == nil || schedMP == nil {
		t.Fatalf("R9 P1-1 REGRESSION: UpdateNewScheduledMessage stripped *tg.MessageMediaPoll: msg=%+v", schedMsg)
	}
	if schedMP.Poll.Question.Text != "Scheduled R9 Question?" || schedMsg.Message != "Scheduled Poll Description" {
		t.Fatalf("unexpected scheduled poll preview: question=%q desc=%q", schedMP.Poll.Question.Text, schedMsg.Message)
	}

	// (b) MessagesGetScheduledHistory & MessagesGetScheduledMessages MUST return *tg.MessageMediaPoll (even if allow_poll_extensions is later toggled off!)
	origSet, _ := st.GetSettings(ctx)
	noExtSet := origSet
	noExtSet.Features.AllowPollExtensions = false
	_ = st.UpdateSettings(ctx, noExtSet)
	histObj, err := callRPC(t, gw, sAlice, &tg.MessagesGetScheduledHistoryRequest{Peer: mainPeer})
	if err != nil {
		t.Fatalf("MessagesGetScheduledHistory: %v", err)
	}
	histMsgs := histObj.(*tg.MessagesMessages).Messages
	foundHistPoll := false
	for _, mc := range histMsgs {
		if m, ok := mc.(*tg.Message); ok && m.ID == schedMsg.ID {
			if mp, ok := m.Media.(*tg.MessageMediaPoll); ok && mp.Poll.Question.Text == "Scheduled R9 Question?" && m.Message == "Scheduled Poll Description" {
				foundHistPoll = true
			}
		}
	}
	if !foundHistPoll {
		t.Fatalf("R9 P1-1 REGRESSION: MessagesGetScheduledHistory missing *tg.MessageMediaPoll preview when allow_poll_extensions=false")
	}

	byIDObj, err := callRPC(t, gw, sAlice, &tg.MessagesGetScheduledMessagesRequest{Peer: mainPeer, ID: []int{schedMsg.ID}})
	if err != nil {
		t.Fatalf("MessagesGetScheduledMessages: %v", err)
	}
	foundByIDPoll := false
	for _, mc := range byIDObj.(*tg.MessagesMessages).Messages {
		if m, ok := mc.(*tg.Message); ok && m.ID == schedMsg.ID {
			if mp, ok := m.Media.(*tg.MessageMediaPoll); ok && mp.Poll.Question.Text == "Scheduled R9 Question?" {
				foundByIDPoll = true
			}
		}
	}
	if !foundByIDPoll {
		t.Fatalf("R9 P1-1 REGRESSION: MessagesGetScheduledMessages missing *tg.MessageMediaPoll preview")
	}
	_ = st.UpdateSettings(ctx, origSet)

	// (c) handleEditScheduledMessage (reschedule ScheduleDate) MUST preserve *tg.MessageMediaPoll!
	reschedReq := &tg.MessagesEditMessageRequest{
		Peer: mainPeer,
		ID:   schedMsg.ID,
	}
	reschedReq.SetScheduleDate(int(time.Now().UTC().Add(4 * time.Hour).Unix()))
	reschedObj, err := callRPC(t, gw, sAlice, reschedReq)
	if err != nil {
		t.Fatalf("handleEditScheduledMessage failed: %v", err)
	}
	reschedMsg, reschedMP := extractSchedPollMsg(reschedObj.(*tg.Updates))
	if reschedMsg == nil || reschedMP == nil || reschedMP.Poll.Question.Text != "Scheduled R9 Question?" {
		t.Fatalf("R9 P1-1 REGRESSION: handleEditScheduledMessage stripped *tg.MessageMediaPoll: msg=%+v", reschedMsg)
	}

	// (d) Scheduled forward of a live poll MUST return *tg.MessageMediaPoll!
	liveCreateObj, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: mainPeer, RandomID: 929902, Message: "Live Poll Desc",
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			Question: tg.TextWithEntities{Text: "Forwardable Poll"},
			Answers:  []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "X"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "Y"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("create live forwardable poll: %v", err)
	}
	var livePollTGID int
	for _, u := range liveCreateObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				livePollTGID = m.ID
			}
		}
	}
	fwdSchedReq := &tg.MessagesForwardMessagesRequest{
		FromPeer: mainPeer,
		ToPeer:   targetPeer,
		ID:       []int{livePollTGID},
		RandomID: []int64{929903},
	}
	fwdSchedReq.SetScheduleDate(int(time.Now().UTC().Add(3 * time.Hour).Unix()))
	fwdSchedObj, err := callRPC(t, gw, sAlice, fwdSchedReq)
	if err != nil {
		t.Fatalf("scheduled poll forward failed: %v", err)
	}
	fwdSchedMsg, fwdSchedMP := extractSchedPollMsg(fwdSchedObj.(*tg.Updates))
	if fwdSchedMsg == nil || fwdSchedMP == nil || fwdSchedMP.Poll.Question.Text != "Forwardable Poll" {
		t.Fatalf("R9 P1-1 REGRESSION: scheduled poll forward stripped *tg.MessageMediaPoll: msg=%+v", fwdSchedMsg)
	}

	// (e) REST inline scheduled poll (no DB poll_id) renders *tg.MessageMediaPoll with non-zero Poll.ID & Description!
	if err := st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r9_inline_poll", OwnerUID: uAlice.UID, ChannelID: targetGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: fmt.Sprintf(`{"type":%d,"text":"[投票] Inline Q","poll":{"question":"Inline Q","description":"Inline Desc","options":[{"text":"One"},{"text":"Two"}]}}`, models.MsgTypePoll),
		SendAt:      time.Now().UTC().Add(5 * time.Hour), Status: "pending",
	}); err != nil {
		t.Fatalf("CreateScheduledMessage(inline): %v", err)
	}
	targetHistObj, err := callRPC(t, gw, sAlice, &tg.MessagesGetScheduledHistoryRequest{Peer: targetPeer})
	if err != nil {
		t.Fatalf("MessagesGetScheduledHistory(target): %v", err)
	}
	foundInline := false
	for _, mc := range targetHistObj.(*tg.MessagesMessages).Messages {
		if m, ok := mc.(*tg.Message); ok && m.ID == gw.idMap.MsgID("sch_r9_inline_poll") {
			if mp, ok := m.Media.(*tg.MessageMediaPoll); ok && mp.Poll.ID != 0 && mp.Poll.Creator && mp.Poll.Question.Text == "Inline Q" && m.Message == "Inline Desc" {
				foundInline = true
			}
		}
	}
	if !foundInline {
		t.Fatalf("R9 P1-1 REGRESSION: inline REST scheduled poll missing *tg.MessageMediaPoll preview in MessagesGetScheduledHistory")
	}

	// (f) SECURITY NEGATIVE: Forged foreign/unauthorized poll_id in scheduled_messages MUST return Media == nil (ZERO leak)!
	secretGrp := &models.Group{
		GroupID: "g_r29_r9_secret", Name: "R9 Secret", Kind: models.GroupKindGroup,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID}, ProtectContent: true,
	}
	_ = st.CreateGroup(ctx, secretGrp)
	secretTGID := gw.idMap.GroupID(ctx, st, secretGrp.GroupID)
	secretPeer := &tg.InputPeerChannel{ChannelID: secretTGID, AccessHash: gw.idMap.AccessHash("channel", secretTGID)}
	secCreateObj, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: secretPeer, RandomID: 929904, Message: "Top Secret Desc",
		Media: &tg.InputMediaPoll{Poll: tg.Poll{
			Question: tg.TextWithEntities{Text: "Top Secret Poll"},
			Answers:  []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "SecretA"}, Option: []byte("0")}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "SecretB"}, Option: []byte("1")}},
		}},
	})
	if err != nil {
		t.Fatalf("create secret poll: %v", err)
	}
	var secretTGMsgID int
	for _, u := range secCreateObj.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				secretTGMsgID = m.ID
			}
		}
	}
	secretAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(secretTGMsgID))
	var secPayload map[string]any
	_ = json.Unmarshal([]byte(secretAudit.PayloadJSON), &secPayload)
	secretPollID := extractPollIDFromPayload(secPayload)

	malloryGrp := &models.Group{
		GroupID: "g_r29_r9_mallory", Name: "R9 Mallory", Kind: models.GroupKindGroup,
		OwnerUID: uMallory.UID, MemberUIDs: []string{uMallory.UID},
	}
	_ = st.CreateGroup(ctx, malloryGrp)
	malloryTGID := gw.idMap.GroupID(ctx, st, malloryGrp.GroupID)
	malloryPeer := &tg.InputPeerChannel{ChannelID: malloryTGID, AccessHash: gw.idMap.AccessHash("channel", malloryTGID)}
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r9_forged_foreign", OwnerUID: uMallory.UID, ChannelID: malloryGrp.GroupID, ChannelType: models.ChannelTypeGroup,
		PayloadJSON: fmt.Sprintf(`{"type":%d,"text":"[投票] Probe","poll_id":%q}`, models.MsgTypePoll, secretPollID),
		SendAt:      time.Now().UTC().Add(5 * time.Hour), Status: "pending",
	})
	malHistObj, err := callRPC(t, gw, sMallory, &tg.MessagesGetScheduledHistoryRequest{Peer: malloryPeer})
	if err != nil {
		t.Fatalf("Mallory MessagesGetScheduledHistory: %v", err)
	}
	foundForgedStub := false
	for _, mc := range malHistObj.(*tg.MessagesMessages).Messages {
		if m, ok := mc.(*tg.Message); ok && m.ID == gw.idMap.MsgID("sch_r9_forged_foreign") {
			foundForgedStub = true
			if m.Media != nil {
				t.Fatalf("R9 P1-1 SECURITY REGRESSION: forged foreign scheduled poll_id leaked Media=%+v", m.Media)
			}
			if strings.Contains(m.Message, "Top Secret") {
				t.Fatalf("R9 P1-1 SECURITY REGRESSION: forged foreign scheduled poll_id leaked Description=%q", m.Message)
			}
		}
	}
	if !foundForgedStub {
		t.Fatalf("expected forged scheduled stub row to be present in Mallory's scheduled history")
	}

	// ==================== 2. Logic P1-2 & P2-2: Group Owner, Group Admin & Broadcast Co-Admin ClosePoll + Standalone Push ====================
	createGroupPoll := func(sess *liveSession, peer tg.InputPeerClass, randID int64, q string) (int, string) {
		res, err := callRPC(t, gw, sess, &tg.MessagesSendMediaRequest{
			Peer: peer, RandomID: randID,
			Media: &tg.InputMediaPoll{Poll: tg.Poll{
				Question: tg.TextWithEntities{Text: q},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Yes"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "No"}, Option: []byte("1")},
				},
			}},
		})
		if err != nil {
			t.Fatalf("createGroupPoll(%s): %v", q, err)
		}
		var tgID int
		for _, u := range res.(*tg.Updates).Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if m, ok := nm.Message.(*tg.Message); ok {
					tgID = m.ID
				}
			}
		}
		audit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(tgID))
		var pl map[string]any
		_ = json.Unmarshal([]byte(audit.PayloadJSON), &pl)
		return tgID, extractPollIDFromPayload(pl)
	}

	// Regular member Carol creates 3 polls + 1 regular text message in mainGrp.
	carolPoll1TG, carolPoll1ID := createGroupPoll(sCarol, mainPeer, 929910, "Carol Poll 1 (Owner closes)")
	carolPoll2TG, carolPoll2ID := createGroupPoll(sCarol, mainPeer, 929911, "Carol Poll 2 (Admin closes)")
	carolPoll3TG, carolPoll3ID := createGroupPoll(sCarol, mainPeer, 929912, "Carol Poll 3 (Non-admin denied)")
	carolTextRes, err := callRPC(t, gw, sCarol, &tg.MessagesSendMessageRequest{
		Peer: mainPeer, Message: "Original Carol Text", RandomID: 929913,
	})
	if err != nil {
		t.Fatalf("Carol send text: %v", err)
	}
	var carolTextTGID int
	for _, u := range carolTextRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if m, ok := nm.Message.(*tg.Message); ok {
				carolTextTGID = m.ID
			}
		}
	}

	// Attach live encrypted push pipe for Carol to verify standalone (g.hub == nil) UpdateMessagePoll push parity!
	_, akCarolPush, mcCarolPush, cleanupCarolPush := attachLivePushPipe(t, gw, uCarol.UID, 929999)
	defer cleanupCarolPush()

	closeReq := func(peer tg.InputPeerClass, msgID int) *tg.MessagesEditMessageRequest {
		r := &tg.MessagesEditMessageRequest{Peer: peer, ID: msgID}
		r.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: true}})
		return r
	}

	// (a) Group Owner Alice closes Carol's Poll 1 -> MUST succeed AND push UpdateMessagePoll{Closed: true} to Carol!
	ownerCloseObj, err := callRPC(t, gw, sAlice, closeReq(mainPeer, carolPoll1TG))
	if err != nil {
		t.Fatalf("R9 P1-2 REGRESSION: Group Owner ClosePoll failed: %v", err)
	}
	if p1, _ := st.GetPoll(ctx, carolPoll1ID); p1 == nil || !p1.IsClosed {
		t.Fatalf("R9 P1-2 REGRESSION: Poll 1 not closed in store after Group Owner ClosePoll, resp=%+v", ownerCloseObj)
	}
	// Verify standalone multi-device / member push parity on Carol's live push pipe!
	gotStandalonePush := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		updObj, ok := readPushedUpdatesOpt(gw, akCarolPush, mcCarolPush, time.Until(deadline))
		if !ok || updObj == nil {
			break
		}
		if upds, ok := updObj.(*tg.Updates); ok {
			for _, u := range upds.Updates {
				if ump, ok := u.(*tg.UpdateMessagePoll); ok && ump.PollID == gw.idMap.PollID(carolPoll1ID) && ump.Poll.Closed {
					gotStandalonePush = true
					break
				}
			}
		}
		if gotStandalonePush {
			break
		}
	}
	if !gotStandalonePush {
		t.Fatalf("R9 P2-2 REGRESSION: standalone (g.hub==nil) ClosePoll did not push UpdateMessagePoll{Closed:true} to peer session")
	}

	// (b) Group Admin Bob closes Carol's Poll 2 -> MUST succeed!
	if _, err := callRPC(t, gw, sBob, closeReq(mainPeer, carolPoll2TG)); err != nil {
		t.Fatalf("R9 P1-2 REGRESSION: Group Admin ClosePoll failed: %v", err)
	}
	if p2, _ := st.GetPoll(ctx, carolPoll2ID); p2 == nil || !p2.IsClosed {
		t.Fatalf("R9 P1-2 REGRESSION: Poll 2 not closed in store after Group Admin ClosePoll")
	}

	// (c) Broadcast Channel Co-Admin Bob closes Channel Owner Alice's poll -> MUST succeed!
	bcChan := &models.Group{
		GroupID: "g_r29_r9_bcast", Name: "R9 Broadcast", Kind: models.GroupKindChannel,
		OwnerUID: uAlice.UID, MemberUIDs: []string{uAlice.UID, uBob.UID, uCarol.UID},
	}
	if err := st.CreateGroup(ctx, bcChan); err != nil {
		t.Fatalf("CreateGroup(bcChan): %v", err)
	}
	if err := st.SetGroupAdmin(ctx, bcChan.GroupID, uBob.UID, uAlice.UID, "admin", map[string]bool{"edit_messages": true}, "CoAdmin"); err != nil {
		t.Fatalf("promote Bob to broadcast co-admin: %v", err)
	}
	bcTGID := gw.idMap.GroupID(ctx, st, bcChan.GroupID)
	bcPeer := &tg.InputPeerChannel{ChannelID: bcTGID, AccessHash: gw.idMap.AccessHash("channel", bcTGID)}
	bcPollTG, bcPollID := createGroupPoll(sAlice, bcPeer, 929914, "Broadcast Owner Poll")
	if _, err := callRPC(t, gw, sBob, closeReq(bcPeer, bcPollTG)); err != nil {
		t.Fatalf("R9 P1-2 REGRESSION: Broadcast Co-Admin ClosePoll failed: %v", err)
	}
	if pBC, _ := st.GetPoll(ctx, bcPollID); pBC == nil || !pBC.IsClosed {
		t.Fatalf("R9 P1-2 REGRESSION: Broadcast poll not closed in store after Co-Admin ClosePoll")
	}

	// (d) Safety: Non-author Group Admin Bob sending isClosePollReq on Carol's NON-poll text message MUST fail (400 MESSAGE_POLL_INVALID) and NEVER edit text!
	hijackTextReq := closeReq(mainPeer, carolTextTGID)
	hijackTextReq.SetMessage("HIJACKED TEXT BY ADMIN")
	if _, err := callRPC(t, gw, sBob, hijackTextReq); !tgerr.Is(err, "MESSAGE_POLL_INVALID") {
		t.Fatalf("R9 P1-2 SECURITY REGRESSION: Group Admin ClosePoll on non-poll text expected 400 MESSAGE_POLL_INVALID, got %v", err)
	}
	if textAudit, _ := st.GetAuditMessage(ctx, gw.idMap.ResolveGoMsgID(carolTextTGID)); textAudit == nil || !strings.Contains(textAudit.PayloadJSON, "Original Carol Text") || strings.Contains(textAudit.PayloadJSON, "HIJACKED") {
		t.Fatalf("R9 P1-2 SECURITY REGRESSION: non-poll text message mutated after rejected ClosePoll: %+v", textAudit)
	}

	// (e) Safety: Non-author Group Admin Bob sending InputMediaPoll{Closed:false} MUST fail 403 MESSAGE_AUTHOR_REQUIRED!
	nonCloseReq := &tg.MessagesEditMessageRequest{Peer: mainPeer, ID: carolPoll3TG}
	nonCloseReq.SetMedia(&tg.InputMediaPoll{Poll: tg.Poll{Closed: false}})
	if _, err := callRPC(t, gw, sBob, nonCloseReq); !tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED") {
		t.Fatalf("expected non-author Group Admin InputMediaPoll{Closed:false} -> 403 MESSAGE_AUTHOR_REQUIRED, got %v", err)
	}

	// (f) Safety: Regular non-admin member Dave MUST fail 403 MESSAGE_AUTHOR_REQUIRED!
	if _, err := callRPC(t, gw, sDave, closeReq(mainPeer, carolPoll3TG)); !tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED") {
		t.Fatalf("expected non-admin member ClosePoll -> 403 MESSAGE_AUTHOR_REQUIRED, got %v", err)
	}
	if p3, _ := st.GetPoll(ctx, carolPoll3ID); p3 == nil || p3.IsClosed {
		t.Fatalf("Poll 3 should remain open after non-admin rejection")
	}

	// (g) Safety: Banned former admin Bob MUST fail 403 CHANNEL_PRIVATE!
	if err := st.AddGroupBan(ctx, mainGrp.GroupID, uBob.UID); err != nil {
		t.Fatalf("AddGroupBan: %v", err)
	}
	if _, err := callRPC(t, gw, sBob, closeReq(mainPeer, carolPoll3TG)); !tgerr.Is(err, "CHANNEL_PRIVATE") {
		t.Fatalf("expected banned former admin ClosePoll -> 403 CHANNEL_PRIVATE, got %v", err)
	}

	// ==================== 3. Sec P2-1 & Logic P2-2: Fail-Closed GetSettings & Forward Source ErrNotFound ====================
	// (a) resolveAndAuthorizeScheduledPoll fails closed (403 CHAT_FORWARDS_RESTRICTED) on cross-channel GetSettings DB error!
	failSt := &failInjectStoreR9MT{MemoryStore: st, failSettings: true}
	failGW := &Gateway{cfg: gw.cfg, store: failSt, idMap: gw.idMap}
	if _, err := failGW.resolveAndAuthorizeScheduledPoll(ctx, uAlice, targetGrp.GroupID, models.ChannelTypeGroup, map[string]any{"poll_id": carolPoll1ID}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("R9 P2-1 REGRESSION: cross-channel resolveAndAuthorizeScheduledPoll must fail closed (403 CHAT_FORWARDS_RESTRICTED) on GetSettings error, got %v", err)
	}

	// (b) MessagesForwardMessages source GetGroup: ErrNotFound -> 400 CHANNEL_INVALID, transient DB error -> 403 CHAT_FORWARDS_RESTRICTED!
	failSt.failSettings = false
	failSt.groupNotFound = true
	failMainTGID := failGW.idMap.GroupID(ctx, st, mainGrp.GroupID)
	failMainPeer := &tg.InputPeerChannel{ChannelID: failMainTGID, AccessHash: failGW.idMap.AccessHash("channel", failMainTGID)}
	failTargetTGID := failGW.idMap.GroupID(ctx, st, targetGrp.GroupID)
	failTargetPeer := &tg.InputPeerChannel{ChannelID: failTargetTGID, AccessHash: failGW.idMap.AccessHash("channel", failTargetTGID)}
	if _, _, err := failGW.handleForwardMessages(ctx, sessionKey{}, uAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: failMainPeer, ToPeer: failTargetPeer, ID: []int{1}, RandomID: []int64{929920},
	}); !tgerr.Is(err, "CHANNEL_INVALID") {
		t.Fatalf("R9 P2-2 REGRESSION: source GetGroup ErrNotFound must map to 400 CHANNEL_INVALID, got %v", err)
	}
	failSt.groupNotFound = false
	failSt.failGroup = true
	if _, _, err := failGW.handleForwardMessages(ctx, sessionKey{}, uAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: failMainPeer, ToPeer: failTargetPeer, ID: []int{1}, RandomID: []int64{929921},
	}); !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("R9 P2-2 REGRESSION: transient source GetGroup error must fail closed (403 CHAT_FORWARDS_RESTRICTED), got %v", err)
	}
}

// deepCloneUserStore wraps a Store and returns a fresh deep-copied *models.User on every
// GetUserByUID call, faithfully reproducing real Postgres non-aliasing row materialization.
type deepCloneUserStore struct {
	store.Store
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func (d *deepCloneUserStore) GetUserByUID(ctx context.Context, uid string) (*models.User, error) {
	u, err := d.Store.GetUserByUID(ctx, uid)
	if err != nil || u == nil {
		return u, err
	}
	cp := *u
	cp.LastSeenAt = cloneTimePtr(u.LastSeenAt)
	cp.UsernameChangedAt = cloneTimePtr(u.UsernameChangedAt)
	cp.MutedUntil = cloneTimePtr(u.MutedUntil)
	return &cp, nil
}

// TestRound29_RC1_BirthdayAuthCacheInvalidationAndFreshFullUser verifies RC-1 under a
// non-aliasing Postgres-faithful store wrapper:
//  1. Initial requireAuth caches me with empty Birthday inside the 5s positive authCache.
//  2. AccountUpdateBirthday immediately invalidates authCache for me.UID, and immediate
//     UsersGetFullUser(&tg.InputUserSelf{}) returns the exact updated Birthday.
//  3. Direct store.SetUserBirthday mutation (simulating cross-surface/external Postgres update
//     while authCache still holds a stale cached *models.User) is ALSO immediately reflected
//     by UsersGetFullUser(&tg.InputUserSelf{}) because self lookup reads fresh DB state.
//  4. REST PUT /api/v1/account/birthday invalidates MTProto authCache via SetAuthCacheInvalidator
//     and immediately reflects in UsersGetFullUser(&tg.InputUserSelf{}).
//  5. UsersGetUsers(&tg.InputUserSelf{}) also reloads fresh self profile fields even while
//     authCache still holds a stale cached entry, and clearing birthday reflects immediately.
func TestRound29_RC1_BirthdayAuthCacheInvalidationAndFreshFullUser(t *testing.T) {
	gw, memStore, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	cloneSt := &deepCloneUserStore{Store: memStore}
	gw.store = cloneSt

	s2, u2 := signInTestSession(t, gw, 92995, "test02", "Test123456!")
	authCacheBirthday := func(uid string) (bday string, found bool) {
		gw.authCacheMu.RLock()
		defer gw.authCacheMu.RUnlock()
		for _, entry := range gw.authCache {
			if entry.uid == uid {
				return entry.user.Birthday, true
			}
		}
		return "", false
	}

	// 1. Prime 5s authCache via UsersGetFullUser(&tg.InputUserSelf{}) -> empty Birthday cached.
	fullBeforeEnc, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(before) failed: %v", err)
	}
	if b, hasB := fullBeforeEnc.(*tg.UsersUserFull).FullUser.GetBirthday(); hasB {
		t.Fatalf("expected empty initial birthday, got %+v", b)
	}
	if cachedBday, found := authCacheBirthday(u2.UID); !found || cachedBday != "" {
		t.Fatalf("expected primed authCache entry with empty birthday, found=%v birthday=%q", found, cachedBday)
	}

	// 2. Immediately call AccountUpdateBirthday (within 5s cache TTL) -> MUST invalidate authCache
	// and immediately return the exact updated Birthday from UsersGetFullUser(&tg.InputUserSelf{}).
	bday1 := tg.Birthday{Day: 15, Month: 8}
	bday1.SetYear(1996)
	updReq := &tg.AccountUpdateBirthdayRequest{}
	updReq.SetBirthday(bday1)
	if _, err := callRPC(t, gw, s2, updReq); err != nil {
		t.Fatalf("AccountUpdateBirthday failed: %v", err)
	}
	if _, stillCached := authCacheBirthday(u2.UID); stillCached {
		t.Fatalf("RC-1 REGRESSION: AccountUpdateBirthday failed to invalidate authCache for %s", u2.UID)
	}

	fullAfterEnc, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(after AccountUpdateBirthday) failed: %v", err)
	}
	gotBday1, hasBday1 := fullAfterEnc.(*tg.UsersUserFull).FullUser.GetBirthday()
	yr1, hasYr1 := gotBday1.GetYear()
	if !hasBday1 || gotBday1.Day != 15 || gotBday1.Month != 8 || !hasYr1 || yr1 != 1996 {
		t.Fatalf("RC-1 REGRESSION: expected Birthday 1996-08-15, got has=%v %+v (hasYear=%v year=%d)", hasBday1, gotBday1, hasYr1, yr1)
	}
	// authCache is now re-populated with 1996-08-15.
	if cachedBday, found := authCacheBirthday(u2.UID); !found || cachedBday != "1996-08-15" {
		t.Fatalf("expected re-populated authCache birthday=1996-08-15, found=%v birthday=%q", found, cachedBday)
	}

	// 3. Mutate birthday directly in store (simulating REST/external DB write while authCache STILL
	// holds stale 1996-08-15) -> UsersGetFullUser(&tg.InputUserSelf{}) MUST still return 1995-10-20!
	if err := memStore.SetUserBirthday(ctx, u2.UID, "1995-10-20"); err != nil {
		t.Fatalf("direct store.SetUserBirthday failed: %v", err)
	}
	if cachedBday, found := authCacheBirthday(u2.UID); !found || cachedBday != "1996-08-15" {
		t.Fatalf("test precondition failed: expected stale authCache birthday=1996-08-15, found=%v birthday=%q", found, cachedBday)
	}
	fullDirectEnc, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(after direct store mutation) failed: %v", err)
	}
	gotBday2, hasBday2 := fullDirectEnc.(*tg.UsersUserFull).FullUser.GetBirthday()
	yr2, hasYr2 := gotBday2.GetYear()
	if !hasBday2 || gotBday2.Day != 20 || gotBday2.Month != 10 || !hasYr2 || yr2 != 1995 {
		t.Fatalf("RC-1 REGRESSION: UsersGetFullUser(InputUserSelf) served stale authCache birthday instead of fresh DB value; got has=%v %+v (hasYear=%v year=%d)", hasBday2, gotBday2, hasYr2, yr2)
	}

	// 4. Real REST PUT /api/v1/account/birthday -> MUST invalidate MTProto authCache and immediately
	// reflect in UsersGetFullUser(&tg.InputUserSelf{}).
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"test02","password":"Test123456!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("REST login test02 failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var lr struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &lr); err != nil || lr.Token == "" {
		t.Fatalf("REST login decode failed: %v %s", err, loginRec.Body.String())
	}
	bdayPutReq := httptest.NewRequest(http.MethodPut, "/api/v1/account/birthday", strings.NewReader(`{"birthday":"1998-03-07"}`))
	bdayPutReq.Header.Set("Content-Type", "application/json")
	bdayPutReq.Header.Set("Authorization", "Bearer "+lr.Token)
	bdayPutRec := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(bdayPutRec, bdayPutReq)
	if bdayPutRec.Code != http.StatusOK {
		t.Fatalf("REST PUT /api/v1/account/birthday failed: %d %s", bdayPutRec.Code, bdayPutRec.Body.String())
	}
	if _, stillCached := authCacheBirthday(u2.UID); stillCached {
		t.Fatalf("RC-1 REGRESSION: REST PUT /api/v1/account/birthday failed to invalidate MTProto authCache for %s", u2.UID)
	}
	fullRestEnc, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(after REST PUT birthday) failed: %v", err)
	}
	gotBday3, hasBday3 := fullRestEnc.(*tg.UsersUserFull).FullUser.GetBirthday()
	yr3, hasYr3 := gotBday3.GetYear()
	if !hasBday3 || gotBday3.Day != 7 || gotBday3.Month != 3 || !hasYr3 || yr3 != 1998 {
		t.Fatalf("RC-1 REGRESSION: expected Birthday 1998-03-07 after REST PUT, got has=%v %+v (hasYear=%v year=%d)", hasBday3, gotBday3, hasYr3, yr3)
	}

	// 5. UsersGetUsers(&tg.InputUserSelf{}) MUST also serve fresh profile fields even when store
	// is mutated directly while authCache holds the previous cached *models.User.
	freshNick := "FreshSelfNickR29"
	if _, err := memStore.UpdateUserProfile(ctx, u2.UID, &freshNick, nil, nil, nil); err != nil {
		t.Fatalf("direct store.UpdateUserProfile failed: %v", err)
	}
	usersEnc, err := callRPC(t, gw, s2, &tg.UsersGetUsersRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}})
	if err != nil {
		t.Fatalf("UsersGetUsers(InputUserSelf) failed: %v", err)
	}
	vec := usersEnc.(*tg.UserClassVector).Elems
	if len(vec) != 1 {
		t.Fatalf("expected 1 user from UsersGetUsers, got %d", len(vec))
	}
	selfTG, ok := vec[0].(*tg.User)
	if !ok || selfTG.FirstName != freshNick {
		t.Fatalf("RC-1 REGRESSION: UsersGetUsers(InputUserSelf) served stale nickname %q, want %q", selfTG.FirstName, freshNick)
	}

	// 6. Clearing birthday via AccountUpdateBirthday immediately reflects as absent in UsersGetFullUser.
	if _, err := callRPC(t, gw, s2, &tg.AccountUpdateBirthdayRequest{}); err != nil {
		t.Fatalf("AccountUpdateBirthday(clear) failed: %v", err)
	}
	fullClearedEnc, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if err != nil {
		t.Fatalf("UsersGetFullUser(cleared) failed: %v", err)
	}
	if b, hasB := fullClearedEnc.(*tg.UsersUserFull).FullUser.GetBirthday(); hasB {
		t.Fatalf("RC-1 REGRESSION: expected cleared birthday to be absent, got %+v", b)
	}
}

func TestRound29_W3T5_P1SEC01_SuggestBirthdayAntiPoachingMuteAndTargetStatus(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 92981, "test01", "Test123456!")
	pwHash, _ := bcrypt.GenerateFromPassword([]byte("Test123456!"), bcrypt.MinCost)
	u2 := &models.User{
		UID:          "u_w3t5_sec01_stranger",
		Username:     "w3t5_sec01_stranger",
		Nickname:     "W3T5 Stranger",
		PasswordHash: string(pwHash),
		Role:         models.RoleMember,
		Status:       "active",
	}
	if err := st.CreateUser(ctx, u2); err != nil {
		t.Fatalf("CreateUser(u2): %v", err)
	}

	// Put u1 and u2 in a shared group without adding them as contacts, and disable stranger DMs.
	grp := &models.Group{
		GroupID:    "g_r29_w3t5_sec01",
		Name:       "W3T5 SEC01 Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowStrangerDM = false
	curSet.Features.AllowAddContact = false
	if err := st.UpdateSettings(ctx, curSet); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	u2AH := gw.idMap.AccessHash("user", u2TGID)
	inUser2 := &tg.InputUser{UserID: u2TGID, AccessHash: u2AH}
	inPeer2 := &tg.InputPeerUser{UserID: u2TGID, AccessHash: u2AH}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)

	if st.HasContact(ctx, u2.UID, u1.UID) || st.HasConversationHistory(ctx, u1.UID, u2.UID) {
		t.Fatalf("precondition failed: expected u1 & u2 to be non-contacts with no DM history")
	}

	bday := tg.Birthday{Day: 14, Month: 7}
	bday.SetYear(1996)

	// 1. allow_stranger_dm=false MUST reject users.suggestBirthday with 403 PEER_STRANGER_DM_DISABLED
	// and MUST NOT poison HasConversationHistory or persist any audit row.
	if _, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday}); !tgerr.Is(err, "PEER_STRANGER_DM_DISABLED") {
		t.Fatalf("P1-SEC-01 REGRESSION: expected PEER_STRANGER_DM_DISABLED for stranger suggestBirthday, got %v", err)
	}
	if st.HasConversationHistory(ctx, u1.UID, u2.UID) {
		t.Fatalf("P1-SEC-01 REGRESSION: rejected users.suggestBirthday poisoned HasConversationHistory=true")
	}
	if msgs, err := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20); err != nil || len(msgs) != 0 {
		t.Fatalf("P1-SEC-01 REGRESSION: expected 0 audit messages after rejected suggestBirthday, got len=%d err=%v", len(msgs), err)
	}
	// Subsequent messages.sendMessage to that stranger MUST STILL be rejected!
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     inPeer2,
		Message:  "poaching attempt after rejected suggestBirthday",
		RandomID: 9298101,
	}); !tgerr.Is(err, "PEER_STRANGER_DM_DISABLED") {
		t.Fatalf("P1-SEC-01 REGRESSION: subsequent messages.sendMessage bypassed allow_stranger_dm=false, got %v", err)
	}

	// Make u1 & u2 mutual contacts to test global mute, target status, and blocklist checks.
	if err := st.AddFriend(ctx, u1.UID, u2.UID, ""); err != nil {
		t.Fatalf("AddFriend u1->u2: %v", err)
	}
	if err := st.AddFriend(ctx, u2.UID, u1.UID, ""); err != nil {
		t.Fatalf("AddFriend u2->u1: %v", err)
	}

	// 2. Globally muted sender calling users.suggestBirthday MUST be rejected (403 CHAT_WRITE_FORBIDDEN) with 0 audit rows.
	muteUntil := time.Now().UTC().Add(time.Hour)
	if _, err := st.BatchSetUserMute(ctx, []string{u1.UID}, &muteUntil, "w3t5_sec01_mute"); err != nil {
		t.Fatalf("BatchSetUserMute: %v", err)
	}
	gw.InvalidateAuthCacheForUser(u1.UID)
	if _, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday}); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-01 REGRESSION: globally muted sender expected CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	if msgs, err := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20); err != nil || len(msgs) != 0 {
		t.Fatalf("P1-SEC-01 REGRESSION: globally muted suggestBirthday persisted %d audit rows (err=%v)", len(msgs), err)
	}
	if _, err := st.BatchSetUserMute(ctx, []string{u1.UID}, nil, ""); err != nil {
		t.Fatalf("unmute u1: %v", err)
	}
	gw.InvalidateAuthCacheForUser(u1.UID)

	// 3. Frozen or disabled target user MUST be rejected with 400 USER_ID_INVALID and 0 audit rows.
	for _, badStatus := range []string{models.UserStatusFrozen, "disabled"} {
		if _, err := st.BatchSetUserStatus(ctx, []string{u2.UID}, badStatus, "w3t5_sec01_status"); err != nil {
			t.Fatalf("BatchSetUserStatus(%s): %v", badStatus, err)
		}
		if _, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday}); !tgerr.Is(err, "USER_ID_INVALID") {
			t.Fatalf("P1-SEC-01 REGRESSION: target status=%s expected USER_ID_INVALID, got %v", badStatus, err)
		}
		if msgs, err := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20); err != nil || len(msgs) != 0 {
			t.Fatalf("P1-SEC-01 REGRESSION: target status=%s persisted %d audit rows (err=%v)", badStatus, len(msgs), err)
		}
	}
	if _, err := st.BatchSetUserStatus(ctx, []string{u2.UID}, "active", ""); err != nil {
		t.Fatalf("restore u2 active: %v", err)
	}

	// 4. Bidirectional block: caller blocked target -> 403 USER_IS_BLOCKED, 0 audit rows.
	if err := st.BlockUser(ctx, u1.UID, u2.UID); err != nil {
		t.Fatalf("BlockUser: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday}); !tgerr.Is(err, "USER_IS_BLOCKED") {
		t.Fatalf("P1-SEC-01 REGRESSION: caller-blocked target expected USER_IS_BLOCKED, got %v", err)
	}
	if err := st.UnblockUser(ctx, u1.UID, u2.UID); err != nil {
		t.Fatalf("UnblockUser: %v", err)
	}

	// 5. Active, non-muted mutual contact succeeds cleanly.
	upds, err := callRPC(t, gw, s1, &tg.UsersSuggestBirthdayRequest{ID: inUser2, Birthday: bday})
	if err != nil {
		t.Fatalf("expected active contact users.suggestBirthday to succeed, got %v", err)
	}
	svcAction := upds.(*tg.Updates).Updates[0].(*tg.UpdateNewMessage).Message.(*tg.MessageService).Action.(*tg.MessageActionSuggestBirthday)
	if svcAction.Birthday.Day != 14 || svcAction.Birthday.Month != 7 {
		t.Fatalf("unexpected MessageActionSuggestBirthday payload: %+v", svcAction)
	}
}

func TestRound29_W3T5_P1SEC02_GroupCallCommentsGlobalAndGroupMute(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAdmin, uAdmin := signInTestSession(t, gw, 92990, "admin", "Admin123456!")
	sOwner, uOwner := signInTestSession(t, gw, 92991, "test01", "Test123456!")
	sMember, uMember := signInTestSession(t, gw, 92992, "test02", "Test123456!")

	// Create a third user to serve as a non-sysadmin group admin/manager.
	pwHash, _ := bcrypt.GenerateFromPassword([]byte("Test123456!"), bcrypt.MinCost)
	uMgr := &models.User{
		UID:          "u_w3t5_grp_mgr",
		Username:     "w3t5_mgr",
		Nickname:     "W3T5 Mgr",
		PasswordHash: string(pwHash),
		Role:         models.RoleMember,
		Status:       "active",
	}
	if err := st.CreateUser(ctx, uMgr); err != nil {
		t.Fatalf("CreateUser(uMgr): %v", err)
	}
	sMgr, _ := signInTestSession(t, gw, 92993, "w3t5_mgr", "Test123456!")

	grp := &models.Group{
		GroupID:    "g_r29_w3t5_sec02",
		Name:       "W3T5 SEC02 Call Group",
		Kind:       models.GroupKindGroup,
		OwnerUID:   uOwner.UID,
		MemberUIDs: []string{uOwner.UID, uMember.UID, uMgr.UID, uAdmin.UID},
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := st.SetGroupAdmin(ctx, grp.GroupID, uMgr.UID, uOwner.UID, "admin", map[string]bool{"delete_messages": true}, "管理员"); err != nil {
		t.Fatalf("SetGroupAdmin: %v", err)
	}

	curSet, _ := st.GetSettings(ctx)
	curSet.Features.AllowGroupCall = true
	curSet.Features.AllowGroupCallComments = true
	if err := st.UpdateSettings(ctx, curSet); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	chID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chAH := gw.idMap.AccessHash("channel", chID)
	inChPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: chAH}

	gcCreate, err := callRPC(t, gw, sOwner, &tg.PhoneCreateGroupCallRequest{Peer: inChPeer, RandomID: 929901, Title: "SEC02 Room"})
	if err != nil {
		t.Fatalf("PhoneCreateGroupCall: %v", err)
	}
	gcObj := gcCreate.(*tg.Updates).Updates[0].(*tg.UpdateGroupCall).Call.(*tg.GroupCall)
	inGC := &tg.InputGroupCall{ID: gcObj.ID, AccessHash: gcObj.AccessHash}
	activeGC, err := st.GetActiveGroupCallByGroup(ctx, grp.GroupID)
	if err != nil || activeGC == nil {
		t.Fatalf("GetActiveGroupCallByGroup: %v", err)
	}
	for _, uid := range []string{uMember.UID, uMgr.UID, uAdmin.UID} {
		if _, jErr := st.JoinGroupCall(ctx, activeGC.CallID, uid, false, false); jErr != nil {
			t.Fatalf("JoinGroupCall(%s): %v", uid, jErr)
		}
	}

	var randSeq int64 = 929910
	sendComment := func(sess *liveSession, text string) error {
		randSeq++
		_, err := callRPC(t, gw, sess, &tg.PhoneSendGroupCallMessageRequest{
			Call:     inGC,
			RandomID: randSeq,
			Message:  tg.TextWithEntities{Text: text},
		})
		return err
	}

	// Baseline: unmuted member can comment.
	if err := sendComment(sMember, "baseline ok"); err != nil {
		t.Fatalf("baseline member comment failed: %v", err)
	}

	// 1. Globally muted non-admin member MUST be rejected (403 CHAT_WRITE_FORBIDDEN).
	muteUntil := time.Now().UTC().Add(time.Hour)
	if _, err := st.BatchSetUserMute(ctx, []string{uMember.UID}, &muteUntil, "w3t5_global_mute"); err != nil {
		t.Fatalf("BatchSetUserMute(member): %v", err)
	}
	gw.InvalidateAuthCacheForUser(uMember.UID)
	if err := sendComment(sMember, "blocked global mute member"); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION: globally muted member expected CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	// Globally muted non-sysadmin group owner MUST ALSO be rejected (403 CHAT_WRITE_FORBIDDEN).
	if _, err := st.BatchSetUserMute(ctx, []string{uOwner.UID}, &muteUntil, "w3t5_owner_global_mute"); err != nil {
		t.Fatalf("BatchSetUserMute(owner): %v", err)
	}
	gw.InvalidateAuthCacheForUser(uOwner.UID)
	if err := sendComment(sOwner, "blocked global mute owner"); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION: globally muted group owner expected CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	if _, err := st.BatchSetUserMute(ctx, []string{uMember.UID, uOwner.UID}, nil, ""); err != nil {
		t.Fatalf("unmute users: %v", err)
	}
	gw.InvalidateAuthCacheForUser(uMember.UID)
	gw.InvalidateAuthCacheForUser(uOwner.UID)

	// 2. Group IsMutedAll=true -> blocks normal member (403 CHAT_WRITE_FORBIDDEN), allows owner/group-admin/sysadmin.
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, true, `{}`); err != nil {
		t.Fatalf("UpdateGroupDefaultBannedRights(IsMutedAll): %v", err)
	}
	if err := sendComment(sMember, "blocked muted-all"); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION: IsMutedAll expected CHAT_WRITE_FORBIDDEN for member, got %v", err)
	}
	if err := sendComment(sOwner, "owner ok muted-all"); err != nil {
		t.Fatalf("expected group owner allowed under IsMutedAll, got %v", err)
	}
	if err := sendComment(sMgr, "group admin ok muted-all"); err != nil {
		t.Fatalf("expected group admin allowed under IsMutedAll, got %v", err)
	}
	if err := sendComment(sAdmin, "sysadmin ok muted-all"); err != nil {
		t.Fatalf("expected sysadmin allowed under IsMutedAll, got %v", err)
	}
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, `{}`); err != nil {
		t.Fatalf("clear IsMutedAll: %v", err)
	}

	// 3. Per-member mi.IsMuted=true -> blocks normal member (403 CHAT_WRITE_FORBIDDEN).
	mutedTrue := true
	mutedFalse := false
	if err := st.UpdateGroupMember(ctx, grp.GroupID, uMember.UID, nil, &mutedTrue); err != nil {
		t.Fatalf("UpdateGroupMember(muted=true): %v", err)
	}
	if err := sendComment(sMember, "blocked per-member mute"); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("P1-SEC-02 REGRESSION: per-member mi.IsMuted expected CHAT_WRITE_FORBIDDEN, got %v", err)
	}
	if err := st.UpdateGroupMember(ctx, grp.GroupID, uMember.UID, nil, &mutedFalse); err != nil {
		t.Fatalf("UpdateGroupMember(muted=false): %v", err)
	}

	// 4. Group DefaultBannedRightsJSON restricting send_messages OR send_plain -> blocks member, allows managers.
	for _, brJSON := range []string{`{"send_messages":true}`, `{"send_plain":true}`} {
		if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, brJSON); err != nil {
			t.Fatalf("UpdateGroupDefaultBannedRights(%s): %v", brJSON, err)
		}
		if err := sendComment(sMember, "blocked default br "+brJSON); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
			t.Fatalf("P1-SEC-02 REGRESSION: DefaultBannedRights %s expected CHAT_WRITE_FORBIDDEN for member, got %v", brJSON, err)
		}
		if err := sendComment(sMgr, "mgr ok default br "+brJSON); err != nil {
			t.Fatalf("expected group admin allowed under DefaultBannedRights %s, got %v", brJSON, err)
		}
	}
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, `{}`); err != nil {
		t.Fatalf("clear DefaultBannedRights: %v", err)
	}

	// 5. Per-member BannedRightsJSON restricting send_messages OR send_plain -> blocks member; clearing restores access.
	futureUntil := time.Now().UTC().Add(time.Hour)
	for _, brJSON := range []string{`{"send_messages":true}`, `{"send_plain":true}`} {
		if err := st.UpdateGroupMemberBannedRights(ctx, grp.GroupID, uMember.UID, false, brJSON, &futureUntil); err != nil {
			t.Fatalf("UpdateGroupMemberBannedRights(%s): %v", brJSON, err)
		}
		if err := sendComment(sMember, "blocked member br "+brJSON); !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
			t.Fatalf("P1-SEC-02 REGRESSION: per-member BannedRights %s expected CHAT_WRITE_FORBIDDEN, got %v", brJSON, err)
		}
	}
	if err := st.UpdateGroupMemberBannedRights(ctx, grp.GroupID, uMember.UID, false, `{}`, nil); err != nil {
		t.Fatalf("clear per-member BannedRights: %v", err)
	}
	if err := sendComment(sMember, "restored member ok"); err != nil {
		t.Fatalf("expected member comment to succeed after clearing restrictions, got %v", err)
	}
}







