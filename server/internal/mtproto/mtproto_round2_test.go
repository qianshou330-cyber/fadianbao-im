package mtproto

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/crypto/bcrypt"
)

func round2HashPass(t *testing.T, pass string) string {
	t.Helper()
	b, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt hash: %v", err)
	}
	return string(b)
}

func makeTinyTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 32, G: 128, B: 224, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func round2RunClient(
	t *testing.T,
	ctx context.Context,
	host string,
	port int,
	pubKeys []telegram.PublicKey,
	username, password string,
	fn func(ctx context.Context, api *tg.Client, self *tg.User) error,
) {
	t.Helper()
	dcList := dcs.List{
		Options: []tg.DCOption{{ID: 1, IPAddress: host, Port: port}},
	}
	client := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
		DC:         1,
		DCList:     dcList,
		PublicKeys: pubKeys,
		Resolver:   dcs.Plain(dcs.PlainOptions{}),
		NoUpdates:  true,
	})
	if err := client.Run(ctx, func(ctx context.Context) error {
		api := client.API()
		res, err := api.AuthSignIn(ctx, &tg.AuthSignInRequest{
			PhoneNumber:   username,
			PhoneCodeHash: "fdb-login",
			PhoneCode:     password,
		})
		if err != nil {
			return err
		}
		aa, ok := res.(*tg.AuthAuthorization)
		if !ok {
			t.Fatalf("expected *tg.AuthAuthorization for %s, got %T", username, res)
		}
		u, ok := aa.User.(*tg.User)
		if !ok {
			t.Fatalf("expected *tg.User for %s, got %T", username, aa.User)
		}
		return fn(ctx, api, u)
	}); err != nil {
		t.Fatalf("client %s failed: %v", username, err)
	}
}

func extractFirstSentMsgID(t *testing.T, upds tg.UpdatesClass) int {
	t.Helper()
	u, ok := upds.(*tg.Updates)
	if !ok {
		t.Fatalf("expected *tg.Updates, got %T", upds)
	}
	for _, item := range u.Updates {
		switch v := item.(type) {
		case *tg.UpdateNewMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m.ID
			}
		case *tg.UpdateNewChannelMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m.ID
			}
		}
	}
	t.Fatalf("no message found in updates: %#v", u.Updates)
	return 0
}

func TestRound2SecurityIDORsAndAccessControl(t *testing.T) {
	gw, st, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Create an outsider account "eve" (not in g_fdb_test_room, not in test01<->test02 DM)
	evePass := round2HashPass(t, "Eve123456!")
	eveUser := &models.User{
		UID:          "u_eve_outsider",
		Username:     "eve_outsider",
		Nickname:     "外人Eve",
		PasswordHash: evePass,
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	if err := st.CreateUser(ctx, eveUser); err != nil {
		t.Fatalf("create eve: %v", err)
	}

	pubKeys := []telegram.PublicKey{{RSA: &privKey.PublicKey}}

	var (
		test01TGID, test02TGID int64
		test02Hash             int64
		grpID, grpHash         int64
		dmMsgID, grpMsgID      int
		uploadedPhotoID        int64
		uploadedDocID          int64
	)

	// 1. test01 sends secret DM to test02 + secret message to g_fdb_test_room + uploads a photo & doc.
	round2RunClient(t, ctx, host, port, pubKeys, "test01", "Test123456!", func(ctx context.Context, api1 *tg.Client, self1 *tg.User) error {
		test01TGID = self1.ID
		u2, err := st.GetUserByUsernameOrPhone(ctx, "test02")
		if err != nil || u2 == nil {
			t.Fatalf("get test02: %v", err)
		}
		test02TGID = gw.idMap.RegisterUser(u2)
		test02Hash = gw.idMap.AccessHash("user", test02TGID)

		grp, err := st.GetGroup(ctx, "g_fdb_test_room")
		if err != nil || grp == nil {
			t.Fatalf("get group: %v", err)
		}
		grpID = gw.idMap.RegisterGroup(grp)
		grpHash = gw.idMap.AccessHash("channel", grpID)

		dmUpd, err := api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerUser{UserID: test02TGID, AccessHash: test02Hash},
			Message:  "TOP_SECRET_DM_999",
			RandomID: 10001,
		})
		if err != nil {
			t.Fatalf("send DM: %v", err)
		}
		dmMsgID = extractFirstSentMsgID(t, dmUpd)

		grpUpd, err := api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Message:  "TOP_SECRET_GRP_888",
			RandomID: 10002,
		})
		if err != nil {
			t.Fatalf("send group msg: %v", err)
		}
		grpMsgID = extractFirstSentMsgID(t, grpUpd)

		// Upload a small document so we can verify AccessHash enforcement on upload.getFile
		if _, err := api1.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{
			FileID:   555101,
			FilePart: 0,
			Bytes:    []byte("secret-doc-payload"),
		}); err != nil {
			t.Fatalf("save doc part: %v", err)
		}
		medRes, err := api1.MessagesUploadMedia(ctx, &tg.MessagesUploadMediaRequest{
			Peer: &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: 555101, Parts: 1, Name: "note.txt"},
				MimeType: "text/plain",
			},
		})
		if err != nil {
			t.Fatalf("upload doc media: %v", err)
		}
		if md, ok := medRes.(*tg.MessageMediaDocument); ok {
			if doc, ok := md.Document.(*tg.Document); ok {
				uploadedDocID = doc.ID
			}
		}

		// Send a tiny PNG photo in-chat to test02 so Decision #3 verifies authorized in-chat rendering when allow_media_download=false (SRV-4)
		pngData := makeTinyTestPNG(t, 4, 4)
		if _, err := api1.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{
			FileID:   555102,
			FilePart: 0,
			Bytes:    pngData,
		}); err != nil {
			t.Fatalf("save photo part: %v", err)
		}
		phUpd, err := api1.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: &tg.InputPeerUser{UserID: test02TGID, AccessHash: test02Hash},
			Media: &tg.InputMediaUploadedPhoto{
				File: &tg.InputFile{ID: 555102, Parts: 1, Name: "tiny.png"},
			},
			RandomID: 10003,
		})
		if err != nil {
			t.Fatalf("send photo media: %v", err)
		}
		if us, ok := phUpd.(*tg.Updates); ok {
			for _, u := range us.Updates {
				if unm, ok := u.(*tg.UpdateNewMessage); ok {
					if m, ok := unm.Message.(*tg.Message); ok {
						if mp, ok := m.Media.(*tg.MessageMediaPhoto); ok {
							if ph, ok := mp.Photo.(*tg.Photo); ok {
								uploadedPhotoID = ph.ID
							}
						}
					}
				}
			}
		}
		return nil
	})

	// 2. Outsider "eve" tries EVERY P0-1 / P0-2 / P0-3 / P0-4 IDOR attack — ALL MUST BE BLOCKED!
	round2RunClient(t, ctx, host, port, pubKeys, "eve_outsider", "Eve123456!", func(ctx context.Context, apiE *tg.Client, selfE *tg.User) error {
		// P0-1: messages.getMessages for unrelated DM + group
		gmRes, err := apiE.MessagesGetMessages(ctx, []tg.InputMessageClass{
			&tg.InputMessageID{ID: dmMsgID},
			&tg.InputMessageID{ID: grpMsgID},
		})
		if err != nil {
			t.Fatalf("eve MessagesGetMessages unexpected error: %v", err)
		}
		if mm, ok := gmRes.(*tg.MessagesMessages); !ok || len(mm.Messages) != 0 {
			t.Fatalf("P0-1 IDOR: eve read unrelated messages via messages.getMessages: %#v", gmRes)
		}

		// P0-1: channels.getMessages on private group
		if _, err := apiE.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: grpMsgID}},
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-1 IDOR: expected CHANNEL_PRIVATE on channels.getMessages, got: %v", err)
		}

		// P0-1: messages.searchGlobal MUST NOT return test01/test02 secrets
		sgRes, err := apiE.MessagesSearchGlobal(ctx, &tg.MessagesSearchGlobalRequest{
			Q:          "TOP_SECRET",
			Filter:     &tg.InputMessagesFilterEmpty{},
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		})
		if err != nil {
			t.Fatalf("eve MessagesSearchGlobal unexpected err: %v", err)
		}
		switch s := sgRes.(type) {
		case *tg.MessagesMessagesSlice:
			if len(s.Messages) != 0 {
				t.Fatalf("P0-1 IDOR: eve searchGlobal leaked %d messages!", len(s.Messages))
			}
		case *tg.MessagesMessages:
			if len(s.Messages) != 0 {
				t.Fatalf("P0-1 IDOR: eve searchGlobal leaked %d messages!", len(s.Messages))
			}
		}

		// P0-1: messages.forwardMessages from unrelated group -> blocked
		if _, err := apiE.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
			FromPeer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ToPeer:   &tg.InputPeerSelf{},
			ID:       []int{grpMsgID},
			RandomID: []int64{20001},
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-1 IDOR: expected CHANNEL_PRIVATE on group forward, got: %v", err)
		}

		// P0-1: messages.forwardMessages smuggling test01<->test02 DM msgID using InputPeerSelf as FromPeer -> blocked!
		if _, err := apiE.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
			FromPeer: &tg.InputPeerSelf{},
			ToPeer:   &tg.InputPeerSelf{},
			ID:       []int{dmMsgID},
			RandomID: []int64{20002},
		}); !tgerr.Is(err, "MESSAGE_ID_INVALID") {
			t.Fatalf("P0-1 IDOR: expected MESSAGE_ID_INVALID on cross-channel forward smuggling, got: %v", err)
		}

		// P0-2: messages.deleteMessages on test01's DM msg -> blocked!
		if _, err := apiE.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
			Revoke: true,
			ID:     []int{dmMsgID},
		}); !tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") {
			t.Fatalf("P0-2 IDOR: expected MESSAGE_DELETE_FORBIDDEN on cross-user delete, got: %v", err)
		}

		// P0-2: channels.deleteMessages & deleteHistory on private group -> blocked!
		if _, err := apiE.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:      []int{grpMsgID},
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-2 IDOR: expected CHANNEL_PRIVATE on channels.deleteMessages, got: %v", err)
		}
		if _, err := apiE.ChannelsDeleteHistory(ctx, &tg.ChannelsDeleteHistoryRequest{
			Channel:     &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ForEveryone: false,
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-2 IDOR: expected CHANNEL_PRIVATE on channels.deleteHistory, got: %v", err)
		}

		// P0-3: group membership enforcement across history, fullChannel, participants, send, invite, reaction, pin
		if _, err := apiE.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:  &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Limit: 10,
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on MessagesGetHistory, got: %v", err)
		}
		if _, err := apiE.ChannelsGetFullChannel(ctx, &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on ChannelsGetFullChannel, got: %v", err)
		}
		if _, err := apiE.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			Filter:  &tg.ChannelParticipantsRecent{},
			Limit:   20,
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on ChannelsGetParticipants, got: %v", err)
		}
		if _, err := apiE.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Message:  "intruder",
			RandomID: 20003,
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on outsider group send, got: %v", err)
		}
		if _, err := apiE.ChannelsInviteToChannel(ctx, &tg.ChannelsInviteToChannelRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			Users:   []tg.InputUserClass{&tg.InputUserSelf{}},
		}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("P0-3 IDOR: expected CHAT_ADMIN_REQUIRED on outsider inviteToChannel, got: %v", err)
		}
		if _, err := apiE.MessagesSendReaction(ctx, &tg.MessagesSendReactionRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			MsgID:    grpMsgID,
			Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "👍"}},
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on outsider sendReaction, got: %v", err)
		}
		if _, err := apiE.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
			Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:   grpMsgID,
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("P0-3 IDOR: expected CHANNEL_PRIVATE on outsider pin, got: %v", err)
		}

		// P0-4: upload.getFile with forged AccessHash must be rejected!
		if uploadedDocID > 0 {
			if _, err := apiE.UploadGetFile(ctx, &tg.UploadGetFileRequest{
				Location: &tg.InputDocumentFileLocation{ID: uploadedDocID, AccessHash: 99999999},
				Limit:    1024,
			}); !tgerr.Is(err, "FILE_ID_INVALID") {
				t.Fatalf("P0-4: expected FILE_ID_INVALID on forged doc AccessHash, got: %v", err)
			}
		}
		if uploadedPhotoID > 0 {
			if _, err := apiE.UploadGetFile(ctx, &tg.UploadGetFileRequest{
				Location: &tg.InputPhotoFileLocation{ID: uploadedPhotoID, AccessHash: 99999999, ThumbSize: "x"},
				Limit:    1024,
			}); !tgerr.Is(err, "FILE_ID_INVALID") {
				t.Fatalf("P0-4: expected FILE_ID_INVALID on forged photo AccessHash, got: %v", err)
			}
		}
		return nil
	})

	// 3. Regular member "test02" (in DM & group, but NOT author of test01's msgs and NOT group admin)
	round2RunClient(t, ctx, host, port, pubKeys, "test02", "Test123456!", func(ctx context.Context, api2 *tg.Client, self2 *tg.User) error {
		// Legitimate searchGlobal finds both TOP_SECRET messages!
		sgRes, err := api2.MessagesSearchGlobal(ctx, &tg.MessagesSearchGlobalRequest{
			Q:          "TOP_SECRET",
			Filter:     &tg.InputMessagesFilterEmpty{},
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		})
		if err != nil {
			t.Fatalf("test02 MessagesSearchGlobal failed: %v", err)
		}
		var foundCount int
		if sl, ok := sgRes.(*tg.MessagesMessagesSlice); ok {
			foundCount = len(sl.Messages)
		}
		if foundCount < 2 {
			t.Fatalf("expected test02 searchGlobal to find >=2 messages, got %d", foundCount)
		}

		// Non-author cannot delete test01's DM message
		if _, err := api2.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
			Revoke: true,
			ID:     []int{dmMsgID},
		}); !tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") {
			t.Fatalf("P0-2: non-author test02 deleted test01 DM! err=%v", err)
		}

		// Non-admin group member cannot delete test01's group message, clear group history, pin, or invite
		if _, err := api2.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:      []int{grpMsgID},
		}); !tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN") {
			t.Fatalf("P0-2: non-admin test02 deleted test01 group msg! err=%v", err)
		}
		if _, err := api2.ChannelsDeleteHistory(ctx, &tg.ChannelsDeleteHistoryRequest{
			Channel:     &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ForEveryone: true,
		}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("P0-2: non-admin test02 cleared group history! err=%v", err)
		}
		if _, err := api2.ChannelsInviteToChannel(ctx, &tg.ChannelsInviteToChannelRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			Users:   []tg.InputUserClass{&tg.InputUser{UserID: test01TGID}},
		}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("P0-3: non-admin test02 invited to group! err=%v", err)
		}
		if _, err := api2.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
			Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:   grpMsgID,
		}); !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("P0-3: non-admin test02 pinned in group! err=%v", err)
		}

		// Decision #3: even when allow_media_download=false, valid AccessHash upload.getFile still renders in-chat photos!
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowMediaDownload = false
		_ = st.UpdateSettings(ctx, settings)
		defer func() {
			settings.Features.AllowMediaDownload = true
			_ = st.UpdateSettings(ctx, settings)
		}()
		if uploadedPhotoID > 0 {
			fRes, err := api2.UploadGetFile(ctx, &tg.UploadGetFileRequest{
				Location: &tg.InputPhotoFileLocation{
					ID:         uploadedPhotoID,
					AccessHash: gw.idMap.AccessHash("photo", uploadedPhotoID),
					ThumbSize:  "x",
				},
				Limit: 1024 * 64,
			})
			if err != nil {
				t.Fatalf("Decision #3 broken: in-chat photo download failed when allow_media_download=false: %v", err)
			}
			if uf, ok := fRes.(*tg.UploadFile); !ok || len(uf.Bytes) == 0 {
				t.Fatalf("expected non-empty photo bytes, got %#v", fRes)
			}
		}
		return nil
	})
}

func TestRound2LiveHKAndLayer236RPCs(t *testing.T) {
	gw, st, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Seed an outsider user and a public group + a private group for joinChannel & dialog pagination tests
	evePass := round2HashPass(t, "Eve123456!")
	_ = st.CreateUser(ctx, &models.User{
		UID:          "u_eve_rpc",
		Username:     "eve_rpc",
		Nickname:     "EveRPC",
		PasswordHash: evePass,
		Role:         models.RoleMember,
		Status:       "active",
		CreatedAt:    time.Now(),
	})
	pubGrp := &models.Group{
		GroupID:        "g_public_lobby",
		Name:           "公共大厅",
		Kind:           "group",
		OwnerUID:       "u_admin",
		PublicUsername: "public_lobby",
		MemberUIDs:     []string{"u_admin"},
		MemberCount:    1,
		CreatedAt:      time.Now(),
	}
	_ = st.CreateGroup(ctx, pubGrp)

	privGrp := &models.Group{
		GroupID:     "g_private_vault",
		Name:        "私密金库",
		Kind:        "group",
		OwnerUID:    "u_admin",
		MemberUIDs:  []string{"u_admin"},
		MemberCount: 1,
		CreatedAt:   time.Now(),
	}
	_ = st.CreateGroup(ctx, privGrp)

	pubKeys := []telegram.PublicKey{{RSA: &privKey.PublicKey}}
	var grpID, grpHash, test02TGID, test02Hash int64
	var readCheckMsgID int

	// 1. test01 exercises Live HK RPCs + Layer 236 RPCs + P1-17 fixes
	round2RunClient(t, ctx, host, port, pubKeys, "test01", "Test123456!", func(ctx context.Context, api1 *tg.Client, self1 *tg.User) error {
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		test02TGID = gw.idMap.RegisterUser(u2)
		test02Hash = gw.idMap.AccessHash("user", test02TGID)
		grp, _ := st.GetGroup(ctx, "g_fdb_test_room")
		grpID = gw.idMap.RegisterGroup(grp)
		grpHash = gw.idMap.AccessHash("channel", grpID)

		// Live HK #1: account.getWebAuthorizations
		webAuths, err := api1.AccountGetWebAuthorizations(ctx)
		if err != nil {
			t.Fatalf("AccountGetWebAuthorizations failed: %v", err)
		}
		if len(webAuths.Authorizations) != 0 {
			t.Fatalf("expected 0 web authorizations, got %d", len(webAuths.Authorizations))
		}

		// Live HK #2: channels.getChannelRecommendations
		recs, err := api1.ChannelsGetChannelRecommendations(ctx, &tg.ChannelsGetChannelRecommendationsRequest{})
		if err != nil {
			t.Fatalf("ChannelsGetChannelRecommendations failed: %v", err)
		}
		if mc, ok := recs.(*tg.MessagesChats); !ok || len(mc.Chats) != 0 {
			t.Fatalf("expected empty MessagesChats, got %#v", recs)
		}

		// Live HK #4: messages.getEmojiKeywordsDifference
		ekd, err := api1.MessagesGetEmojiKeywordsDifference(ctx, &tg.MessagesGetEmojiKeywordsDifferenceRequest{
			LangCode:    "zh-hans",
			FromVersion: 0,
		})
		if err != nil {
			t.Fatalf("MessagesGetEmojiKeywordsDifference failed: %v", err)
		}
		if ekd.LangCode != "zh-hans" || ekd.Version != 1 {
			t.Fatalf("unexpected EmojiKeywordsDifference: %+v", ekd)
		}

		// High-impact: account.checkUsername (SRV-6: non-auto user test01 is effectively username-locked -> USERNAME_CHANGE_LOCKED)
		if _, err := api1.AccountCheckUsername(ctx, "fresh_unique_99"); !tgerr.Is(err, "USERNAME_CHANGE_LOCKED") {
			t.Fatalf("expected USERNAME_CHANGE_LOCKED for locked test01, got err=%v", err)
		}
		// Admin session can still check username availability for free/taken usernames.
		adminU, _ := st.GetUserByUsername(ctx, "admin")
		adminSess := newTestLiveSession(adminU.UID, 99155, 99155)
		if availObj, err := callRPC(t, gw, adminSess, &tg.AccountCheckUsernameRequest{Username: "fresh_unique_99"}); err != nil {
			t.Fatalf("admin checkUsername fresh_unique_99 failed: %v", err)
		} else if _, ok := availObj.(*tg.BoolTrue); !ok {
			t.Fatalf("expected fresh_unique_99 available=true for admin, got %T", availObj)
		}
		if takenObj, err := callRPC(t, gw, adminSess, &tg.AccountCheckUsernameRequest{Username: "test02"}); err != nil {
			t.Fatalf("admin checkUsername test02 failed: %v", err)
		} else if _, ok := takenObj.(*tg.BoolFalse); !ok {
			t.Fatalf("expected test02 available=false for admin, got %T", takenObj)
		}

		// High-impact: photos.deletePhotos
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		fakeAvatar := "/api/v1/media/fake_avatar"
		_, _ = st.UpdateUserProfile(ctx, u1.UID, nil, nil, &fakeAvatar, nil)
		curPhotoID := gw.idMap.FileID("fake_avatar")
		delPhotos, err := api1.PhotosDeletePhotos(ctx, []tg.InputPhotoClass{&tg.InputPhoto{ID: curPhotoID}})
		if err != nil || len(delPhotos) != 1 || delPhotos[0] != curPhotoID {
			t.Fatalf("PhotosDeletePhotos failed: ids=%v err=%v", delPhotos, err)
		}
		u1After, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		if u1After.AvatarURL != "" {
			t.Fatalf("expected avatar cleared after PhotosDeletePhotos, got %q", u1After.AvatarURL)
		}

		// P1-17 #3: account.updateProfile with LastName-only change
		if _, err := api1.AccountUpdateProfile(ctx, &tg.AccountUpdateProfileRequest{
			Flags:    1 << 1, // LastName only
			LastName: "二号姓氏",
		}); err != nil {
			t.Fatalf("AccountUpdateProfile LastName-only failed: %v", err)
		}
		u1Prof, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		if !strings.Contains(u1Prof.Nickname, "二号姓氏") {
			t.Fatalf("expected LastName applied to nickname, got %q", u1Prof.Nickname)
		}

		// P1-17 #4: users.getFullUser with invalid ID -> USER_ID_INVALID
		if _, err := api1.UsersGetFullUser(ctx, &tg.InputUser{UserID: 999999999}); !tgerr.Is(err, "USER_ID_INVALID") {
			t.Fatalf("expected USER_ID_INVALID for unknown user, got: %v", err)
		}

		// P1-17 #2: account.updateNotifySettings + account.getNotifySettings persistence
		peerNotify := &tg.InputNotifyPeer{Peer: &tg.InputPeerUser{UserID: test02TGID, AccessHash: test02Hash}}
		if _, err := api1.AccountUpdateNotifySettings(ctx, &tg.AccountUpdateNotifySettingsRequest{
			Peer: peerNotify,
			Settings: tg.InputPeerNotifySettings{
				Silent:    true,
				MuteUntil: 2147483647,
			},
		}); err != nil {
			t.Fatalf("AccountUpdateNotifySettings failed: %v", err)
		}
		gotNotify, err := api1.AccountGetNotifySettings(ctx, peerNotify)
		if err != nil {
			t.Fatalf("AccountGetNotifySettings failed: %v", err)
		}
		if !gotNotify.Silent || gotNotify.MuteUntil == 0 {
			t.Fatalf("P1-17 #2: expected persisted muted PeerNotifySettings, got %+v", gotNotify)
		}

		// Send group message for Live HK #3 (read participants) + edit/reactions/views/searchCounters
		grpUpd, err := api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Message:  "group msg for read receipt & edit",
			RandomID: 30001,
		})
		if err != nil {
			t.Fatalf("send grp msg: %v", err)
		}
		readCheckMsgID = extractFirstSentMsgID(t, grpUpd)

		// P1-17 #8: editMessage without Flag 11 (Message) must NOT wipe existing text!
		editReq := &tg.MessagesEditMessageRequest{
			Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:   readCheckMsgID,
		}
		if _, err := api1.MessagesEditMessage(ctx, editReq); err != nil {
			t.Fatalf("MessagesEditMessage without text flag failed: %v", err)
		}
		checkRes, err := api1.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: readCheckMsgID}},
		})
		if err != nil {
			t.Fatalf("ChannelsGetMessages failed: %v", err)
		}
		cm := checkRes.(*tg.MessagesChannelMessages)
		if len(cm.Messages) != 1 || cm.Messages[0].(*tg.Message).Message != "group msg for read receipt & edit" {
			t.Fatalf("P1-17 #8: edit without Flag 11 wiped text! got %#v", cm.Messages)
		}

		// P1-17 #9: sendReaction add then clear (empty reaction slice)
		if _, err := api1.MessagesSendReaction(ctx, &tg.MessagesSendReactionRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			MsgID:    readCheckMsgID,
			Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "🔥"}},
		}); err != nil {
			t.Fatalf("send reaction add failed: %v", err)
		}
		rl, err := api1.MessagesGetMessageReactionsList(ctx, &tg.MessagesGetMessageReactionsListRequest{
			Peer:  &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:    readCheckMsgID,
			Limit: 10,
		})
		if err != nil || rl.Count != 1 {
			t.Fatalf("expected 1 reaction in list, got count=%d err=%v", rl.Count, err)
		}
		if _, err := api1.MessagesSendReaction(ctx, &tg.MessagesSendReactionRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			MsgID:    readCheckMsgID,
			Reaction: nil,
		}); err != nil {
			t.Fatalf("send reaction clear failed: %v", err)
		}
		rl2, err := api1.MessagesGetMessageReactionsList(ctx, &tg.MessagesGetMessageReactionsListRequest{
			Peer:  &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:    readCheckMsgID,
			Limit: 10,
		})
		if err != nil || rl2.Count != 0 {
			t.Fatalf("P1-17 #9: expected 0 reactions after empty clear, got count=%d err=%v", rl2.Count, err)
		}

		// High-impact: messages.getSearchCounters + getMessagesViews + markDialogUnread + setHistoryTTL + translateText + report + getSavedDialogs
		counters, err := api1.MessagesGetSearchCounters(ctx, &tg.MessagesGetSearchCountersRequest{
			Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Filters: []tg.MessagesFilterClass{
				&tg.InputMessagesFilterEmpty{},
				&tg.InputMessagesFilterPhotos{},
			},
		})
		if err != nil || len(counters) != 2 || counters[0].Count < 1 {
			t.Fatalf("MessagesGetSearchCounters failed: %+v err=%v", counters, err)
		}
		views, err := api1.MessagesGetMessagesViews(ctx, &tg.MessagesGetMessagesViewsRequest{
			Peer:      &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:        []int{readCheckMsgID},
			Increment: true,
		})
		if err != nil || len(views.Views) != 1 || views.Views[0].Views < 1 {
			t.Fatalf("MessagesGetMessagesViews failed: %+v err=%v", views, err)
		}
		if ok, err := api1.MessagesMarkDialogUnread(ctx, &tg.MessagesMarkDialogUnreadRequest{
			Unread: true,
			Peer:   &tg.InputDialogPeer{Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash}},
		}); err != nil || !ok {
			t.Fatalf("MessagesMarkDialogUnread failed: ok=%v err=%v", ok, err)
		}
		if _, err := api1.MessagesSetHistoryTTL(ctx, &tg.MessagesSetHistoryTTLRequest{
			Peer:   &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Period: 86400,
		}); err != nil {
			t.Fatalf("MessagesSetHistoryTTL failed: %v", err)
		}
		if _, err := api1.MessagesUnpinAllMessages(ctx, &tg.MessagesUnpinAllMessagesRequest{
			Peer: &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
		}); err != nil {
			t.Fatalf("MessagesUnpinAllMessages failed: %v", err)
		}
		tr, err := api1.MessagesTranslateText(ctx, &tg.MessagesTranslateTextRequest{
			Text:   []tg.TextWithEntities{{Text: "hello"}},
			ToLang: "zh",
		})
		if err != nil || len(tr.Result) != 1 {
			t.Fatalf("MessagesTranslateText failed: %+v err=%v", tr, err)
		}
		if _, err := api1.MessagesReport(ctx, &tg.MessagesReportRequest{
			Peer:    &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			ID:      []int{readCheckMsgID},
			Message: "spam test",
		}); err != nil {
			t.Fatalf("MessagesReport failed: %v", err)
		}
		if _, err := api1.MessagesGetSavedDialogs(ctx, &tg.MessagesGetSavedDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      20,
		}); err != nil {
			t.Fatalf("MessagesGetSavedDialogs failed: %v", err)
		}

		// High-impact: account.registerDevice / unregisterDevice / saveAutoDownloadSettings / setPrivacy / setGlobalPrivacySettings / setAccountTTL / contacts.getStatuses
		if ok, err := api1.AccountRegisterDevice(ctx, &tg.AccountRegisterDeviceRequest{TokenType: 1, Token: "tok123"}); err != nil || !ok {
			t.Fatalf("AccountRegisterDevice failed: %v", err)
		}
		if ok, err := api1.AccountUnregisterDevice(ctx, &tg.AccountUnregisterDeviceRequest{TokenType: 1, Token: "tok123"}); err != nil || !ok {
			t.Fatalf("AccountUnregisterDevice failed: %v", err)
		}
		if ok, err := api1.AccountSaveAutoDownloadSettings(ctx, &tg.AccountSaveAutoDownloadSettingsRequest{}); err != nil || !ok {
			t.Fatalf("AccountSaveAutoDownloadSettings failed: %v", err)
		}
		if _, err := api1.AccountSetPrivacy(ctx, &tg.AccountSetPrivacyRequest{
			Key:   &tg.InputPrivacyKeyStatusTimestamp{},
			Rules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowContacts{}},
		}); err != nil {
			t.Fatalf("AccountSetPrivacy failed: %v", err)
		}
		if _, err := api1.AccountSetGlobalPrivacySettings(ctx, tg.GlobalPrivacySettings{KeepArchivedUnmuted: true}); err != nil {
			t.Fatalf("AccountSetGlobalPrivacySettings failed: %v", err)
		}
		if ok, err := api1.AccountSetAccountTTL(ctx, tg.AccountDaysTTL{Days: 180}); err != nil || !ok {
			t.Fatalf("AccountSetAccountTTL failed: %v", err)
		}
		if _, err := api1.ContactsGetStatuses(ctx); err != nil {
			t.Fatalf("ContactsGetStatuses failed: %v", err)
		}

		// High-impact: messages.createChat + channels.getParticipant + editChatDefaultBannedRights + invite CRUD
		created, err := api1.MessagesCreateChat(ctx, &tg.MessagesCreateChatRequest{
			Title: "新建项目群",
			Users: []tg.InputUserClass{&tg.InputUser{UserID: test02TGID, AccessHash: test02Hash}},
		})
		if err != nil || created.Updates == nil {
			t.Fatalf("MessagesCreateChat failed: %v", err)
		}
		partRes, err := api1.ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
			Channel:     &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			Participant: &tg.InputPeerSelf{},
		})
		if err != nil {
			t.Fatalf("ChannelsGetParticipant failed: %v", err)
		}
		if _, ok := partRes.Participant.(*tg.ChannelParticipantCreator); !ok {
			t.Fatalf("expected ChannelParticipantCreator for test01, got %T", partRes.Participant)
		}
		if _, err := api1.MessagesEditChatDefaultBannedRights(ctx, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			BannedRights: tg.ChatBannedRights{SendMessages: true},
		}); err != nil {
			t.Fatalf("MessagesEditChatDefaultBannedRights failed: %v", err)
		}
		// Unmute again so subsequent tests can send
		_, _ = api1.MessagesEditChatDefaultBannedRights(ctx, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			BannedRights: tg.ChatBannedRights{SendMessages: false},
		})

		// Invite link with RequestNeeded=true -> verify P1-17 #6 + getExportedChatInvites + edit + delete
		invRes, err := api1.MessagesExportChatInvite(ctx, &tg.MessagesExportChatInviteRequest{
			Peer:          &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			RequestNeeded: true,
			Title:         "审批链接",
		})
		if err != nil {
			t.Fatalf("MessagesExportChatInvite failed: %v", err)
		}
		invExp := invRes.(*tg.ChatInviteExported)
		if !invExp.RequestNeeded {
			t.Fatalf("expected RequestNeeded=true on exported invite")
		}
		invList, err := api1.MessagesGetExportedChatInvites(ctx, &tg.MessagesGetExportedChatInvitesRequest{
			Peer:    &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			AdminID: &tg.InputUserSelf{},
			Limit:   20,
		})
		if err != nil || invList.Count < 1 {
			t.Fatalf("MessagesGetExportedChatInvites failed: count=%d err=%v", invList.Count, err)
		}
		if _, err := api1.MessagesEditExportedChatInvite(ctx, &tg.MessagesEditExportedChatInviteRequest{
			Peer:  &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			Link:  invExp.Link,
			Title: "更新审批链接",
		}); err != nil {
			t.Fatalf("MessagesEditExportedChatInvite failed: %v", err)
		}

		// P1-17 #1: messages.getDialogs real pagination (test01 now has Saved + test02 + g_fdb_test_room + 新建项目群)
		_, _ = api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerSelf{}, Message: "saved note", RandomID: 30010,
		})
		_, _ = api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerUser{UserID: test02TGID, AccessHash: test02Hash}, Message: "dm note", RandomID: 30011,
		})
		page1, err := api1.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("MessagesGetDialogs page1 failed: %v", err)
		}
		sl1, ok := page1.(*tg.MessagesDialogsSlice)
		if !ok || len(sl1.Dialogs) != 2 || sl1.Count < 3 {
			t.Fatalf("P1-17 #1: expected MessagesDialogsSlice(len=2, count>=3), got %T len=%d", page1, len(sl1.Dialogs))
		}
		lastDlg := sl1.Dialogs[1].(*tg.Dialog)
		var lastDate int
		for _, mc := range sl1.Messages {
			if m, ok := mc.(*tg.Message); ok && m.ID == lastDlg.TopMessage {
				lastDate = m.Date
			}
		}
		var offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
		switch lp := lastDlg.Peer.(type) {
		case *tg.PeerUser:
			offsetPeer = &tg.InputPeerUser{UserID: lp.UserID}
		case *tg.PeerChannel:
			offsetPeer = &tg.InputPeerChannel{ChannelID: lp.ChannelID}
		}
		page2, err := api1.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetDate: lastDate,
			OffsetID:   lastDlg.TopMessage,
			OffsetPeer: offsetPeer,
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("MessagesGetDialogs page2 failed: %v", err)
		}
		sl2, ok := page2.(*tg.MessagesDialogsSlice)
		if !ok || len(sl2.Dialogs) == 0 {
			t.Fatalf("P1-17 #1: expected non-empty page2 MessagesDialogsSlice, got %#v", page2)
		}
		// Ensure page 2 does not repeat page 1's first dialog
		if sl2.Dialogs[0].(*tg.Dialog).Peer.String() == sl1.Dialogs[0].(*tg.Dialog).Peer.String() ||
			sl2.Dialogs[0].(*tg.Dialog).Peer.String() == sl1.Dialogs[1].(*tg.Dialog).Peer.String() {
			t.Fatalf("P1-17 #1: page2 duplicated dialog from page1! p1=%v p2=%v", sl1.Dialogs, sl2.Dialogs)
		}
		return nil
	})

	// 2. test02 reads the group message -> test01 verifies Live HK #3 (messages.getMessageReadParticipants)!
	round2RunClient(t, ctx, host, port, pubKeys, "test02", "Test123456!", func(ctx context.Context, api2 *tg.Client, self2 *tg.User) error {
		if _, err := api2.ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
			Channel: &tg.InputChannel{ChannelID: grpID, AccessHash: grpHash},
			MaxID:   readCheckMsgID,
		}); err != nil {
			t.Fatalf("test02 ChannelsReadHistory failed: %v", err)
		}
		return nil
	})

	round2RunClient(t, ctx, host, port, pubKeys, "test01", "Test123456!", func(ctx context.Context, api1 *tg.Client, self1 *tg.User) error {
		readers, err := api1.MessagesGetMessageReadParticipants(ctx, &tg.MessagesGetMessageReadParticipantsRequest{
			Peer:  &tg.InputPeerChannel{ChannelID: grpID, AccessHash: grpHash},
			MsgID: readCheckMsgID,
		})
		if err != nil {
			t.Fatalf("Live HK #3 MessagesGetMessageReadParticipants failed: %v", err)
		}
		foundTest02 := false
		for _, rd := range readers {
			if rd.UserID == test02TGID {
				foundTest02 = true
			}
		}
		if !foundTest02 {
			t.Fatalf("Live HK #3: expected test02 (%d) in read participants, got %+v", test02TGID, readers)
		}
		return nil
	})

	// 3. eve tests channels.joinChannel (private blocked, public allowed) + P1-17 #6 importChatInvite RequestNeeded!
	round2RunClient(t, ctx, host, port, pubKeys, "eve_rpc", "Eve123456!", func(ctx context.Context, apiE *tg.Client, selfE *tg.User) error {
		privID := gw.idMap.RegisterGroup(privGrp)
		privHash := gw.idMap.AccessHash("channel", privID)
		if _, err := apiE.ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{
			Channel: &tg.InputChannel{ChannelID: privID, AccessHash: privHash},
		}); !tgerr.Is(err, "CHANNEL_PRIVATE") {
			t.Fatalf("expected CHANNEL_PRIVATE joining private group, got: %v", err)
		}

		pubID := gw.idMap.RegisterGroup(pubGrp)
		pubHash := gw.idMap.AccessHash("channel", pubID)
		joinRes, err := apiE.ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{
			Channel: &tg.InputChannel{ChannelID: pubID, AccessHash: pubHash},
		})
		if err != nil {
			t.Fatalf("ChannelsJoinChannel on public group failed: %v", err)
		}
		if _, ok := joinRes.(*tg.MessagesChatInviteJoinResultOk); !ok {
			t.Fatalf("expected *tg.MessagesChatInviteJoinResultOk, got %T", joinRes)
		}
		if !st.IsGroupMember(ctx, pubGrp.GroupID, "u_eve_rpc") {
			t.Fatalf("expected eve to be member of public group after ChannelsJoinChannel")
		}

		// P1-17 #6: importChatInvite on RequestNeeded invite -> INVITE_REQUEST_SENT
		invites, _ := st.ListGroupInvites(ctx, "g_fdb_test_room", false)
		var reqHash string
		for _, iv := range invites {
			if iv.RequestNeeded && !iv.IsRevoked {
				reqHash = iv.Slug
				break
			}
		}
		if reqHash == "" {
			t.Fatalf("expected RequestNeeded invite to exist")
		}
		if _, err := apiE.MessagesImportChatInvite(ctx, reqHash); !tgerr.Is(err, "INVITE_REQUEST_SENT") {
			t.Fatalf("P1-17 #6: expected INVITE_REQUEST_SENT, got: %v", err)
		}
		return nil
	})
}

func TestRound2FlagsAntiRecallRateLimitAppConfigAndLangPack(t *testing.T) {
	gw, st, _, privKey, host, port, cleanup := newTestGateway(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pubKeys := []telegram.PublicKey{{RSA: &privKey.PublicKey}}

	// 1. Verify help.getAppConfig includes mtproto_engine_rust_disabled=true,
	//    langpack ios/android vs tdesktop, OnlineUserCount, allow_send_original_image,
	//    allow_online_presence, global_protect_content, and AntiRecallPolicy!
	round2RunClient(t, ctx, host, port, pubKeys, "test01", "Test123456!", func(ctx context.Context, api1 *tg.Client, self1 *tg.User) error {
		if gw.OnlineUserCount() < 1 {
			t.Fatalf("expected OnlineUserCount >= 1 while test01 signed in, got %d", gw.OnlineUserCount())
		}

		// help.getAppConfig -> mtproto_engine_rust_disabled: true
		appCfg, err := api1.HelpGetAppConfig(ctx, 0)
		if err != nil {
			t.Fatalf("HelpGetAppConfig failed: %v", err)
		}
		if v, ok := appConfigBool(appCfg, "mtproto_engine_rust_disabled"); !ok || !v {
			t.Fatalf("expected mtproto_engine_rust_disabled=true in appConfig, got ok=%v val=%v", ok, v)
		}

		// LangPack: all platforms share fdbLangPackVersion (v8) so mobile clients don't loop getDifference!
		lpDesktop, err := api1.LangpackGetLangPack(ctx, &tg.LangpackGetLangPackRequest{
			LangPack: "tdesktop",
			LangCode: "zh-hans",
		})
		if err != nil {
			t.Fatalf("LangpackGetLangPack(tdesktop) failed: %v", err)
		}
		if lpDesktop.Version != fdbLangPackVersion || len(lpDesktop.Strings) < 4000 {
			t.Fatalf("expected tdesktop zh-hans v%d with >4000 keys, got v=%d len=%d", fdbLangPackVersion, lpDesktop.Version, len(lpDesktop.Strings))
		}
		for _, mobPack := range []string{"ios", "android"} {
			lpMob, err := api1.LangpackGetLangPack(ctx, &tg.LangpackGetLangPackRequest{
				LangPack: mobPack,
				LangCode: "zh-hans",
			})
			if err != nil {
				t.Fatalf("LangpackGetLangPack(%s) failed: %v", mobPack, err)
			}
			if lpMob.Version != fdbLangPackVersion || len(lpMob.Strings) != 0 {
				t.Fatalf("expected %s langpack empty delta v%d, got v=%d len=%d", mobPack, fdbLangPackVersion, lpMob.Version, len(lpMob.Strings))
			}
			lpDiff, err := api1.LangpackGetDifference(ctx, &tg.LangpackGetDifferenceRequest{
				LangPack:    mobPack,
				LangCode:    "zh-hans",
				FromVersion: 0,
			})
			if err != nil || lpDiff.Version != fdbLangPackVersion || len(lpDiff.Strings) != 0 {
				t.Fatalf("expected %s langpack diff empty v%d, got v=%d len=%d err=%v", mobPack, fdbLangPackVersion, lpDiff.Version, len(lpDiff.Strings), err)
			}
		}

		// allow_send_original_image = false blocks InputMediaUploadedDocument with image/png, allows photo!
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowSendOriginalImage = false
		settings.Features.AllowOnlinePresence = false
		settings.Features.GlobalProtectContent = true
		_ = st.UpdateSettings(ctx, settings)

		pngBytes := makeTinyTestPNG(t, 4, 4)
		_, _ = api1.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{FileID: 777101, FilePart: 0, Bytes: pngBytes})
		if _, err := api1.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: 777101, Parts: 1, Name: "orig.png"},
				MimeType: "image/png",
			},
			RandomID: 40001,
		}); !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
			t.Fatalf("expected CHAT_SEND_MEDIA_FORBIDDEN for original image when allow_send_original_image=false, got: %v", err)
		}

		// Compressed InputMediaUploadedPhoto still works!
		_, _ = api1.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{FileID: 777102, FilePart: 0, Bytes: pngBytes})
		if _, err := api1.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer: &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedPhoto{
				File: &tg.InputFile{ID: 777102, Parts: 1, Name: "comp.png"},
			},
			RandomID: 40002,
		}); err != nil {
			t.Fatalf("compressed InputMediaUploadedPhoto should succeed, got: %v", err)
		}

		// allow_online_presence = false -> contacts.getStatuses returns UserStatusEmpty!
		statuses, err := api1.ContactsGetStatuses(ctx)
		if err != nil {
			t.Fatalf("ContactsGetStatuses failed: %v", err)
		}
		for _, cs := range statuses {
			if _, ok := cs.Status.(*tg.UserStatusEmpty); !ok {
				t.Fatalf("expected UserStatusEmpty when allow_online_presence=false, got %T", cs.Status)
			}
		}

		// global_protect_content = true -> Noforwards=true on mapped messages & channels!
		sentUpd, err := api1.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer:     &tg.InputPeerSelf{},
			Message:  "protected text",
			RandomID: 40003,
		})
		if err != nil {
			t.Fatalf("send protected text: %v", err)
		}
		for _, u := range sentUpd.(*tg.Updates).Updates {
			if nm, ok := u.(*tg.UpdateNewMessage); ok {
				if !nm.Message.(*tg.Message).Noforwards {
					t.Fatalf("expected Noforwards=true when GlobalProtectContent=true")
				}
			}
		}

		// Restore flags for AntiRecallPolicy test
		settings.Features.AllowSendOriginalImage = true
		settings.Features.AllowOnlinePresence = true
		settings.Features.GlobalProtectContent = false
		_ = st.UpdateSettings(ctx, settings)

		// P1-6: AntiRecallPolicy per-viewer check (admins_only vs all_users vs disabled)
		u1, _ := st.GetUserByUsernameOrPhone(ctx, "test01")
		u2, _ := st.GetUserByUsernameOrPhone(ctx, "test02")
		uAdmin, _ := st.GetUserByUsernameOrPhone(ctx, "admin")
		recalledAudit := &models.AuditMessage{
			MessageID:   "msg_antirecall_test",
			ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
			ChannelType: models.ChannelTypePerson,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeText,
			PayloadJSON: `{"type":1,"text":"CONFIDENTIAL_RECALLED_BODY"}`,
			IsRecalled:  true,
			CreatedAt:   time.Now(),
		}

		// admins_only under keep_with_notice mode: regular user sees "该消息已撤回", admin sees original text + banner!
		settings.AntiRecallMode = models.AntiRecallModeKeepWithNotice
		settings.AntiRecallPolicy = models.PolicyAdminsOnly
		_ = st.UpdateSettings(ctx, settings)
		msgMember, _, _ := gw.mapAuditMessage(ctx, recalledAudit, u2.UID)
		if strings.Contains(msgMember.Message, "CONFIDENTIAL_RECALLED_BODY") || msgMember.Message != "该消息已撤回" {
			t.Fatalf("P1-6: PolicyAdminsOnly leaked recalled text to regular user! got %q", msgMember.Message)
		}
		msgAdmin, _, _ := gw.mapAuditMessage(ctx, recalledAudit, uAdmin.UID)
		if !strings.Contains(msgAdmin.Message, "CONFIDENTIAL_RECALLED_BODY") || !strings.Contains(msgAdmin.Message, "防撤回已保留") {
			t.Fatalf("P1-6: PolicyAdminsOnly did not retain recalled text for admin! got %q", msgAdmin.Message)
		}

		// disabled: regular user sees "该消息已撤回"
		settings.AntiRecallPolicy = "disabled"
		_ = st.UpdateSettings(ctx, settings)
		msgDisabled, _, _ := gw.mapAuditMessage(ctx, recalledAudit, u2.UID)
		if msgDisabled.Message != "该消息已撤回" {
			t.Fatalf("P1-6: disabled policy expected '该消息已撤回', got %q", msgDisabled.Message)
		}

		// P1-4: merged_records support in mapAuditMessage
		mergedAudit := &models.AuditMessage{
			MessageID:   "msg_merged_records_test",
			ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
			ChannelType: models.ChannelTypePerson,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeMergedForward,
			PayloadJSON: `{"type":6,"title":"周报汇总","merged_records":[{"from_name":"张三","text":"已完成A"},{"sender":"李四","content":"已完成B"}]}`,
			CreatedAt:   time.Now(),
		}
		mergedMsg, _, _ := gw.mapAuditMessage(ctx, mergedAudit, u2.UID)
		if !strings.Contains(mergedMsg.Message, "张三: 已完成A") || !strings.Contains(mergedMsg.Message, "李四: 已完成B") {
			t.Fatalf("P1-4: merged_records not rendered! got %q", mergedMsg.Message)
		}

		return nil
	})

	// 2. P2-4: auth.signIn brute-force failure rate limiter -> 15 failures allowed, 16th returns FLOOD_WAIT_60!
	dcList := dcs.List{Options: []tg.DCOption{{ID: 1, IPAddress: host, Port: port}}}
	rateClient := telegram.NewClient(2040, "b18441a1ff607e10a989891a5462e627", telegram.Options{
		DC:         1,
		DCList:     dcList,
		PublicKeys: pubKeys,
		Resolver:   dcs.Plain(dcs.PlainOptions{}),
		NoUpdates:  true,
	})
	if err := rateClient.Run(ctx, func(ctx context.Context) error {
		apiR := rateClient.API()
		hitFlood := false
		for i := 0; i < 18; i++ {
			_, err := apiR.AuthSignIn(ctx, &tg.AuthSignInRequest{
				PhoneNumber:   "test01",
				PhoneCodeHash: "fdb-login",
				PhoneCode:     "WrongPass_" + strconv.Itoa(i),
			})
			if tgerr.Is(err, "FLOOD_WAIT_60") || (err != nil && strings.Contains(err.Error(), "FLOOD_WAIT")) {
				hitFlood = true
				break
			}
		}
		if !hitFlood {
			t.Fatalf("P2-4: expected FLOOD_WAIT_60 after 15 failed auth.signIn attempts")
		}
		return nil
	}); err != nil {
		t.Fatalf("rate limit test client error: %v", err)
	}
}

func TestRound2LiveSessionsConcurrencyAndAuthKeyIsolation(t *testing.T) {
	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()

	ctx := context.Background()

	// 1. P0-7: Two connections with DIFFERENT authKeyIDs sharing the EXACT SAME sessionID MUST NOT collide!
	const sharedSessionID int64 = 777777
	c1, c1Peer := net.Pipe()
	defer c1.Close()
	defer c1Peer.Close()
	c2, c2Peer := net.Pipe()
	defer c2.Close()
	defer c2Peer.Close()

	mc1 := &mtConn{raw: c1}
	mc2 := &mtConn{raw: c2}

	e1 := &authKeyEntry{KeyID64: 1001, Key: crypto.Key{}.WithID(), Salt: 11, Layer: tg.Layer}
	e2 := &authKeyEntry{KeyID64: 2002, Key: crypto.Key{}.WithID(), Salt: 22, Layer: tg.Layer}
	gw.mu.Lock()
	gw.authKeys[1001] = e1
	gw.authKeys[2002] = e2
	gw.mu.Unlock()

	s1, created1 := gw.ensureLiveSession(sharedSessionID, e1, mc1)
	s2, created2 := gw.ensureLiveSession(sharedSessionID, e2, mc2)
	if !created1 || !created2 || s1 == s2 {
		t.Fatalf("P0-7 COLLISION: two authKeys with same sessionID got same liveSession! s1=%p s2=%p", s1, s2)
	}
	gw.bindSessionUser(ctx, s1, "u_alpha")
	gw.bindSessionUser(ctx, s2, "u_beta")
	if s1.getUserUID() != "u_alpha" || s2.getUserUID() != "u_beta" {
		t.Fatalf("P0-7: session user isolation broken: s1=%q s2=%q", s1.getUserUID(), s2.getUserUID())
	}
	if got := gw.OnlineUserCount(); got != 2 {
		t.Fatalf("expected OnlineUserCount() == 2, got %d", got)
	}

	// 2. P0-7: Hammer liveSessions + getters/setters + OnlineUserCount concurrently under -race!
	var wg sync.WaitGroup
	for gIdx := 0; gIdx < 16; gIdx++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			keyID := int64(5000 + id)
			ent := &authKeyEntry{KeyID64: keyID, Salt: int64(id), Layer: tg.Layer}
			gw.mu.Lock()
			gw.authKeys[keyID] = ent
			gw.mu.Unlock()

			uid := "u_race_" + strconv.Itoa(id%4)
			for iter := 0; iter < 50; iter++ {
				conn := &mtConn{}
				sess, _ := gw.ensureLiveSession(sharedSessionID, ent, conn)
				sess.setLayer(tg.Layer)
				_ = sess.getLayer()
				_ = sess.getConn()
				gw.bindSessionUser(ctx, sess, uid)
				_ = sess.getUserUID()
				_ = gw.OnlineUserCount()
				if iter%5 == 0 {
					gw.unregisterLiveSession(sess.key(), conn)
				}
			}
			gw.unregisterLiveSession(sessionKey{authKeyID: uint64(keyID), sessionID: sharedSessionID}, nil)
		}(gIdx)
	}
	wg.Wait()

	// 3. P0-4: Verify per-user upload buffer cap (2 * MaxUploadMB = 64 MB when MaxUploadMB=32) in storeUploadPart!
	gw.cfg.MaxUploadMB = 32
	defer gw.cleanupAllUploads()
	chunk := make([]byte, 1024*1024) // 1 MB
	var capErr error
	for part := 0; part < 70; part++ {
		if err := gw.storeUploadPart(ctx, "u_upload_dos", int64(9000+part/10), part%10, 10, chunk); err != nil {
			capErr = err
			break
		}
	}
	var te *tgerr.Error
	if !errors.As(capErr, &te) || te.Code != 420 || te.Message != "FLOOD_WAIT_3" {
		t.Fatalf("P0-4/SRV-4: expected 420 FLOOD_WAIT_3 when exceeding 64 MB per-user upload cap, got: %v", capErr)
	}
	// Verify bin package import is clean and unused-free
	_ = bin.Buffer{}
}
