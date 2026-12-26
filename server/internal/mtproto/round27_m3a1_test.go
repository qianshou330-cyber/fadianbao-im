package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func newRound27Gateway(t *testing.T, linkDomain string) (*Gateway, *store.MemoryStore, *api.Server) {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:                "0",
		ClusterID:           "fdb-r27-test",
		JWTSecret:           "round27-m3a1-jwt-secret",
		AdminUsername:       "admin",
		AdminPassword:       "Admin123456!",
		SeedTestAccounts:    true,
		TestAccountPassword: "Test123456!",
		MediaDir:            t.TempDir(),
		DefaultRegMode:      models.RegModeInviteOnly,
		PublicLinkDomain:    linkDomain,
	}
	apiSrv := api.NewServer(cfg, st, nil)
	if err := apiSrv.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}
	if err := apiSrv.EnsureTestAccounts(ctx); err != nil {
		t.Fatalf("EnsureTestAccounts: %v", err)
	}
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	gw, err := NewGateway(cfg, st, apiSrv.Hub(), apiSrv, &Options{
		RSAKey:     privKey,
		PublicHost: "127.0.0.1",
		PublicPort: 443,
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	return gw, st, apiSrv
}

func makeValidJPEGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func uploadTestPhotoPart(t *testing.T, gw *Gateway, sess *liveSession, fileID int64, c color.RGBA) *tg.InputFile {
	t.Helper()
	raw := makeValidJPEGBytes(t, c)
	if _, err := callRPC(t, gw, sess, &tg.UploadSaveFilePartRequest{
		FileID:   fileID,
		FilePart: 0,
		Bytes:    raw,
	}); err != nil {
		t.Fatalf("UploadSaveFilePart(%d): %v", fileID, err)
	}
	return &tg.InputFile{
		ID:    fileID,
		Parts: 1,
		Name:  "sample.jpg",
	}
}

func extractSentMessage(t *testing.T, res any) *tg.Message {
	t.Helper()
	upds, ok := res.(*tg.Updates)
	if !ok {
		t.Fatalf("expected *tg.Updates, got %T", res)
	}
	for _, u := range upds.Updates {
		switch v := u.(type) {
		case *tg.UpdateNewMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m
			}
		case *tg.UpdateNewChannelMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m
			}
		case *tg.UpdateEditMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m
			}
		case *tg.UpdateEditChannelMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m
			}
		case *tg.UpdateNewScheduledMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				return m
			}
		}
	}
	t.Fatalf("no tg.Message found in updates: %#v", upds.Updates)
	return nil
}

func TestRound27_BroadcastChannelLinkedDiscussionCommentsAndManagement(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970101, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970102, "test02", "Test123456!")

	bGrp := &models.Group{
		GroupID:           "g_r27_broadcast",
		Name:              "R27 Broadcast",
		Kind:              models.GroupKindChannel,
		OwnerUID:          u1.UID,
		MemberUIDs:        []string{u1.UID, u2.UID},
		MemberCount:       2,
		SignaturesEnabled: true,
		CreatedAt:         time.Now().UTC(),
	}
	dGrp := &models.Group{
		GroupID:     "g_r27_disc",
		Name:        "R27 Discussion",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID, u2.UID},
		MemberCount: 2,
		CreatedAt:   time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, bGrp)
	_ = st.CreateGroup(ctx, dGrp)

	bChID := gw.idMap.RegisterGroup(bGrp)
	bInCh := &tg.InputChannel{ChannelID: bChID, AccessHash: gw.idMap.AccessHash("channel", bChID)}
	bPeer := &tg.InputPeerChannel{ChannelID: bChID, AccessHash: bInCh.AccessHash}

	dChID := gw.idMap.RegisterGroup(dGrp)
	dInCh := &tg.InputChannel{ChannelID: dChID, AccessHash: gw.idMap.AccessHash("channel", dChID)}
	dPeer := &tg.InputPeerChannel{ChannelID: dChID, AccessHash: dInCh.AccessHash}

	// Non-admin cannot link discussion group
	_, err := callRPC(t, gw, s2, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: bInCh, Group: dInCh})
	assertTGError(t, "non-admin setDiscussionGroup", err, 403, "CHAT_ADMIN_REQUIRED")

	// Broadcast must be broadcast channel; target must be megagroup
	_, err = callRPC(t, gw, s1, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: dInCh, Group: bInCh})
	assertTGError(t, "megagroup as broadcast", err, 400, "BROADCAST_REQUIRED")
	_, err = callRPC(t, gw, s1, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: bInCh, Group: bInCh})
	assertTGError(t, "self link", err, 400, "LINK_NOT_MODIFIED")

	// Valid bidirectional link
	if _, err := callRPC(t, gw, s1, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: bInCh, Group: dInCh}); err != nil {
		t.Fatalf("ChannelsSetDiscussionGroup link failed: %v", err)
	}

	// ChannelsGetFullChannel returns LinkedChatID + both chats; mapChannel sets HasLink & Signatures
	fullObj, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: bInCh})
	if err != nil {
		t.Fatalf("ChannelsGetFullChannel: %v", err)
	}
	full := fullObj.(*tg.MessagesChatFull)
	cf := full.FullChat.(*tg.ChannelFull)
	if linkedID, ok := cf.GetLinkedChatID(); !ok || linkedID != dChID {
		t.Fatalf("expected LinkedChatID=%d, got (%d, %v)", dChID, linkedID, ok)
	}
	if len(full.Chats) < 2 {
		t.Fatalf("expected both broadcast & discussion chats in MessagesChatFull, got %d", len(full.Chats))
	}
	bChat := full.Chats[0].(*tg.Channel)
	if !bChat.HasLink || !bChat.Signatures || !bChat.Broadcast {
		t.Fatalf("expected HasLink=true Signatures=true Broadcast=true, got %+v", bChat)
	}

	// Owner posts in broadcast channel -> Post=true, FromID==nil, PostAuthor set, Replies.Comments=true
	postRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     bPeer,
		Message:  "Official channel announcement",
		RandomID: 9701001,
	})
	if err != nil {
		t.Fatalf("broadcast post: %v", err)
	}
	postMsg := extractSentMessage(t, postRes)
	if !postMsg.Post {
		t.Fatalf("expected Post=true on broadcast post")
	}
	if postMsg.FromID != nil {
		t.Fatalf("expected FromID==nil on broadcast post (hide admin UID), got %#v", postMsg.FromID)
	}
	if author, ok := postMsg.GetPostAuthor(); !ok || author == "" {
		t.Fatalf("expected PostAuthor set when SignaturesEnabled=true")
	}
	if replies, ok := postMsg.GetReplies(); !ok || !replies.Comments || replies.ChannelID != dChID {
		t.Fatalf("expected Replies(Comments=true, ChannelID=%d), got (%+v, %v)", dChID, replies, ok)
	}

	// MessagesGetDiscussionMessage returns starter message in discussion group
	discResObj, err := callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{
		Peer:  bPeer,
		MsgID: postMsg.ID,
	})
	if err != nil {
		t.Fatalf("MessagesGetDiscussionMessage: %v", err)
	}
	discRes := discResObj.(*tg.MessagesDiscussionMessage)
	if len(discRes.Messages) != 1 || len(discRes.Chats) != 2 {
		t.Fatalf("expected 1 starter message & 2 chats, got msgs=%d chats=%d", len(discRes.Messages), len(discRes.Chats))
	}

	// Member u2 comments on post inside linked discussion group
	commentRes, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer:     dPeer,
		Message:  "Great announcement!",
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: postMsg.ID},
		RandomID: 9701002,
	})
	if err != nil {
		t.Fatalf("discussion comment send: %v", err)
	}
	commentMsg := extractSentMessage(t, commentRes)

	// MessagesGetReplies works on BOTH broadcast channel peer AND discussion group peer with zero duplicates
	repBroadObj, err := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: bPeer, MsgID: postMsg.ID, Limit: 20})
	if err != nil {
		t.Fatalf("MessagesGetReplies(broadcast): %v", err)
	}
	repBroad := repBroadObj.(*tg.MessagesChannelMessages)
	if len(repBroad.Messages) != 1 || repBroad.Messages[0].(*tg.Message).ID != commentMsg.ID {
		t.Fatalf("expected exactly 1 comment in getReplies(broadcast), got %d (%#v)", len(repBroad.Messages), repBroad.Messages)
	}

	repDiscObj, err := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: dPeer, MsgID: postMsg.ID, Limit: 20})
	if err != nil {
		t.Fatalf("MessagesGetReplies(discussion): %v", err)
	}
	if len(repDiscObj.(*tg.MessagesChannelMessages).Messages) != 1 {
		t.Fatalf("expected 1 comment in getReplies(discussion), got %d", len(repDiscObj.(*tg.MessagesChannelMessages).Messages))
	}

	// Re-fetch broadcast history -> Replies.Replies == 1
	histObj, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: bPeer, Limit: 10})
	if err != nil {
		t.Fatalf("getHistory(broadcast): %v", err)
	}
	fetchedPost := histObj.(*tg.MessagesChannelMessages).Messages[0].(*tg.Message)
	if r2, ok := fetchedPost.GetReplies(); !ok || r2.Replies != 1 {
		t.Fatalf("expected Replies.Replies==1 after comment, got %+v (%v)", r2, ok)
	}

	// Disable allow_channel_comments -> 403 on comments RPCs & HasLink/Replies omitted for member
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowChannelComments = false
	_ = st.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{Peer: bPeer, MsgID: postMsg.ID})
	assertTGError(t, "getDiscussionMessage disabled", err, 403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: bPeer, MsgID: postMsg.ID, Limit: 10})
	assertTGError(t, "getReplies disabled", err, 403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: dPeer, Message: "blocked comment", ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: postMsg.ID}, RandomID: 9701003,
	})
	assertTGError(t, "send comment disabled", err, 403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: bInCh, Group: &tg.InputChannelEmpty{}})
	assertTGError(t, "setDiscussionGroup disabled", err, 403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")

	histDisabledObj, _ := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: bPeer, Limit: 10})
	if _, hasRep := histDisabledObj.(*tg.MessagesChannelMessages).Messages[0].(*tg.Message).GetReplies(); hasRep {
		t.Fatalf("expected Replies omitted when allow_channel_comments=false")
	}

	// Re-enable comments and unlink discussion group
	sys.Features.AllowChannelComments = true
	_ = st.UpdateSettings(ctx, sys)
	if _, err := callRPC(t, gw, s1, &tg.ChannelsSetDiscussionGroupRequest{Broadcast: bInCh, Group: &tg.InputChannelEmpty{}}); err != nil {
		t.Fatalf("unlink discussion group: %v", err)
	}
	bAfter, _ := st.GetGroup(ctx, bGrp.GroupID)
	dAfter, _ := st.GetGroup(ctx, dGrp.GroupID)
	if bAfter.LinkedDiscussionGroupID != "" || dAfter.LinkedDiscussionGroupID != "" {
		t.Fatalf("expected both sides unlinked, got b=%q d=%q", bAfter.LinkedDiscussionGroupID, dAfter.LinkedDiscussionGroupID)
	}

	// ChannelsCheckUsername & ChannelsUpdateUsername
	_, err = callRPC(t, gw, s1, &tg.ChannelsCheckUsernameRequest{Channel: bInCh, Username: "ab"})
	assertTGError(t, "short username", err, 400, "USERNAME_INVALID")
	_, err = callRPC(t, gw, s1, &tg.ChannelsCheckUsernameRequest{Channel: bInCh, Username: "test01"})
	assertTGError(t, "occupied by user", err, 400, "USERNAME_OCCUPIED")
	if _, err := callRPC(t, gw, s1, &tg.ChannelsCheckUsernameRequest{Channel: bInCh, Username: "r27_news_chan"}); err != nil {
		t.Fatalf("ChannelsCheckUsername valid failed: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsUpdateUsernameRequest{Channel: bInCh, Username: "r27_news_chan"}); err != nil {
		t.Fatalf("ChannelsUpdateUsername set failed: %v", err)
	}
	_, err = callRPC(t, gw, s1, &tg.ChannelsCheckUsernameRequest{Channel: dInCh, Username: "r27_news_chan"})
	assertTGError(t, "occupied by other channel", err, 400, "USERNAME_OCCUPIED")
	if _, err := callRPC(t, gw, s1, &tg.ChannelsUpdateUsernameRequest{Channel: bInCh, Username: ""}); err != nil {
		t.Fatalf("ChannelsUpdateUsername clear failed: %v", err)
	}

	// ChannelsToggleJoinRequest & ChannelsToggleParticipantsHidden
	if _, err := callRPC(t, gw, s1, &tg.ChannelsToggleJoinRequestRequest{Channel: dInCh, Enabled: true}); err != nil {
		t.Fatalf("ChannelsToggleJoinRequest: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsToggleParticipantsHiddenRequest{Channel: dInCh, Enabled: true}); err != nil {
		t.Fatalf("ChannelsToggleParticipantsHidden: %v", err)
	}
	dFullObj, _ := callRPC(t, gw, s1, &tg.ChannelsGetFullChannelRequest{Channel: dInCh})
	dFull := dFullObj.(*tg.MessagesChatFull)
	if !dFull.FullChat.(*tg.ChannelFull).ParticipantsHidden {
		t.Fatalf("expected ParticipantsHidden=true on ChannelFull")
	}
	if !dFull.Chats[0].(*tg.Channel).JoinRequest {
		t.Fatalf("expected JoinRequest=true on Channel")
	}

	// Feature gate on join requests
	sys.Features.AllowGroupJoinRequests = false
	_ = st.UpdateSettings(ctx, sys)
	_, err = callRPC(t, gw, s1, &tg.ChannelsToggleJoinRequestRequest{Channel: dInCh, Enabled: true})
	assertTGError(t, "toggleJoinRequest disabled", err, 403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
}

func TestRound27_GeoLiveVenueContactAndFeatureGates(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970201, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 970202, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// Verify privacy-first default: allow_location_share & allow_contact_share start disabled or enable cleanly.
	gp := &tg.InputGeoPoint{Lat: 31.2304, Long: 121.4737}
	gp.SetAccuracyRadius(25)
	_, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaGeoPoint{GeoPoint: gp}, RandomID: 9702000,
	})
	assertTGError(t, "default GeoPoint disabled", err, 403, "LOCATION_SHARE_FORBIDDEN")

	// Enable allow_location_share & allow_contact_share to test full round-trip
	sysOn, _ := st.GetSettings(ctx)
	sysOn.Features.AllowLocationShare = true
	sysOn.Features.AllowContactShare = true
	_ = st.UpdateSettings(ctx, sysOn)

	// 1. GeoPoint
	geoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaGeoPoint{GeoPoint: gp}, RandomID: 9702001,
	})
	if err != nil {
		t.Fatalf("send GeoPoint: %v", err)
	}
	geoMsg := extractSentMessage(t, geoRes)
	mmGeo, ok := geoMsg.Media.(*tg.MessageMediaGeo)
	if !ok {
		t.Fatalf("expected *tg.MessageMediaGeo, got %T", geoMsg.Media)
	}
	pt := mmGeo.Geo.(*tg.GeoPoint)
	if pt.Lat != 31.2304 || pt.Long != 121.4737 || pt.AccuracyRadius != 25 {
		t.Fatalf("unexpected geo point: %+v", pt)
	}

	// 2. GeoLive + Edit live location stop
	glReq := &tg.InputMediaGeoLive{GeoPoint: &tg.InputGeoPoint{Lat: 39.9042, Long: 116.4074}}
	glReq.SetPeriod(900)
	glReq.SetHeading(180)
	glReq.SetProximityNotificationRadius(500)
	glRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: glReq, RandomID: 9702002,
	})
	if err != nil {
		t.Fatalf("send GeoLive: %v", err)
	}
	glMsg := extractSentMessage(t, glRes)
	mmGL, ok := glMsg.Media.(*tg.MessageMediaGeoLive)
	if !ok || mmGL.Period != 900 || mmGL.Heading != 180 || mmGL.ProximityNotificationRadius != 500 {
		t.Fatalf("unexpected MessageMediaGeoLive: %#v", glMsg.Media)
	}

	editGL := &tg.InputMediaGeoLive{
		Stopped:  true,
		GeoPoint: &tg.InputGeoPoint{Lat: 39.9100, Long: 116.4100},
	}
	editGLReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: glMsg.ID}
	editGLReq.SetMedia(editGL)
	editGLRes, err := callRPC(t, gw, s1, editGLReq)
	if err != nil {
		t.Fatalf("edit GeoLive stop: %v", err)
	}
	editedGL := extractSentMessage(t, editGLRes).Media.(*tg.MessageMediaGeoLive)
	if editedGL.Period != 0 || editedGL.Geo.(*tg.GeoPoint).Lat != 39.9100 {
		t.Fatalf("expected stopped GeoLive (Period=0, Lat=39.91), got %+v", editedGL)
	}

	// 3. Venue
	venueRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaVenue{
			GeoPoint:  &tg.InputGeoPoint{Lat: 22.3193, Long: 114.1694},
			Title:     "Central Plaza",
			Address:   "18 Harbour Rd",
			Provider:  "foursquare",
			VenueID:   "v_001",
			VenueType: "building",
		},
		RandomID: 9702003,
	})
	if err != nil {
		t.Fatalf("send Venue: %v", err)
	}
	mmVenue, ok := extractSentMessage(t, venueRes).Media.(*tg.MessageMediaVenue)
	if !ok || mmVenue.Title != "Central Plaza" || mmVenue.Address != "18 Harbour Rd" || mmVenue.VenueID != "v_001" {
		t.Fatalf("unexpected MessageMediaVenue: %#v", extractSentMessage(t, venueRes).Media)
	}

	// 4. Contact card (matches registered user phone)
	regContact := &models.User{
		UID:      "u_r27_contact_phone",
		Username: "r27contact",
		Nickname: "Contact User",
		Phone:    "+8613800270099",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, regContact); err != nil {
		t.Fatalf("CreateUser regContact: %v", err)
	}
	regContactTGID := gw.idMap.UserID(ctx, st, regContact.UID)
	contactRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaContact{
			PhoneNumber: regContact.Phone,
			FirstName:   "Test",
			LastName:    "Two",
			Vcard:       "BEGIN:VCARD\nEND:VCARD",
		},
		RandomID: 9702004,
	})
	if err != nil {
		t.Fatalf("send Contact: %v", err)
	}
	mmContact, ok := extractSentMessage(t, contactRes).Media.(*tg.MessageMediaContact)
	if !ok || mmContact.PhoneNumber != regContact.Phone || mmContact.FirstName != "Test" || mmContact.UserID != regContactTGID {
		t.Fatalf("unexpected MessageMediaContact (want UserID=%d): %#v", regContactTGID, mmContact)
	}

	// 5. Feature flag gating: allow_location_share=false & allow_contact_share=false
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowLocationShare = false
	sys.Features.AllowContactShare = false
	_ = st.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaGeoPoint{GeoPoint: gp}, RandomID: 9702005,
	})
	assertTGError(t, "GeoPoint disabled", err, 403, "LOCATION_SHARE_FORBIDDEN")

	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: glReq, RandomID: 9702006,
	})
	assertTGError(t, "GeoLive disabled", err, 403, "LOCATION_SHARE_FORBIDDEN")

	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaVenue{GeoPoint: gp, Title: "V"}, RandomID: 9702007,
	})
	assertTGError(t, "Venue disabled", err, 403, "LOCATION_SHARE_FORBIDDEN")

	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaContact{PhoneNumber: "+8613800000001", FirstName: "A"}, RandomID: 9702008,
	})
	assertTGError(t, "Contact disabled", err, 403, "CONTACT_SHARE_FORBIDDEN")
}

func TestRound27_SearchFiltersURLFixCalendarPositionsAndUnreadMentionsReactions(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970301, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970302, "test02", "Test123456!")

	grp := &models.Group{
		GroupID:     "g_r27_search",
		Name:        "R27 Search Group",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID, u2.UID},
		MemberCount: 2,
		CreatedAt:   time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowLocationShare = true
	sys.Features.AllowContactShare = true
	_ = st.UpdateSettings(ctx, sys)

	// Send photo (its JSON has signed /api/v1/media or CDN URL — MUST NOT match FilterURL!)
	inPhoto := uploadTestPhotoPart(t, gw, s1, 9703001, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	photoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     chPeer,
		Media:    &tg.InputMediaUploadedPhoto{File: inPhoto},
		Message:  "just a caption without link",
		RandomID: 9703101,
	})
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}
	photoMsg := extractSentMessage(t, photoRes)

	// Send real URL message
	urlRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: chPeer, Message: "check https://docs.example.com/r27", RandomID: 9703102,
	})
	if err != nil {
		t.Fatalf("send url msg: %v", err)
	}
	urlMsg := extractSentMessage(t, urlRes)

	// Send poll
	pollRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: chPeer,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				Question: tg.TextWithEntities{Text: "Lunch?"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Ramen"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Sushi"}, Option: []byte("1")},
				},
			},
		},
		RandomID: 9703103,
	})
	if err != nil {
		t.Fatalf("send poll: %v", err)
	}
	pollMsg := extractSentMessage(t, pollRes)

	// Send Geo & Contact
	geoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: chPeer, Media: &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 35.6762, Long: 139.6503}}, RandomID: 9703104,
	})
	if err != nil {
		t.Fatalf("send geo: %v", err)
	}
	geoMsg := extractSentMessage(t, geoRes)

	contactRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: chPeer, Media: &tg.InputMediaContact{PhoneNumber: "+8613900001111", FirstName: "Bob"}, RandomID: 9703105,
	})
	if err != nil {
		t.Fatalf("send contact: %v", err)
	}
	contactMsg := extractSentMessage(t, contactRes)

	// Send mention to @test02
	mentionRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: chPeer, Message: "hey @" + u2.Username + " please review", RandomID: 9703106,
	})
	if err != nil {
		t.Fatalf("send mention: %v", err)
	}
	mentionMsg := extractSentMessage(t, mentionRes)

	// u2 reacts to u1's urlMsg -> u1 gets unread reaction!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendReactionRequest{
		Peer:     chPeer,
		MsgID:    urlMsg.ID,
		Reaction: []tg.ReactionClass{&tg.ReactionEmoji{Emoticon: "🔥"}},
	}); err != nil {
		t.Fatalf("send reaction: %v", err)
	}

	// Verify URL filter matches ONLY urlMsg (NEVER photoMsg!) across Search, Calendar, Positions, and Counters!
	srURLObj, err := callRPC(t, gw, s1, &tg.MessagesSearchRequest{Peer: chPeer, Filter: &tg.InputMessagesFilterURL{}, Limit: 20})
	if err != nil {
		t.Fatalf("Search(URL): %v", err)
	}
	srURL := srURLObj.(*tg.MessagesChannelMessages)
	if len(srURL.Messages) != 1 || srURL.Messages[0].(*tg.Message).ID != urlMsg.ID {
		t.Fatalf("URL filter regression: expected ONLY urlMsg(%d), got %d msgs (photo=%d)", urlMsg.ID, len(srURL.Messages), photoMsg.ID)
	}

	calObj, err := callRPC(t, gw, s1, &tg.MessagesGetSearchResultsCalendarRequest{Peer: chPeer, Filter: &tg.InputMessagesFilterURL{}})
	if err != nil {
		t.Fatalf("SearchCalendar(URL): %v", err)
	}
	if cal := calObj.(*tg.MessagesSearchResultsCalendar); cal.Count != 1 {
		t.Fatalf("expected calendar URL count=1 (no false positive on photo JSON), got %d", cal.Count)
	}

	posObj, err := callRPC(t, gw, s1, &tg.MessagesGetSearchResultsPositionsRequest{Peer: chPeer, Filter: &tg.InputMessagesFilterURL{}, Limit: 50})
	if err != nil {
		t.Fatalf("SearchPositions(URL): %v", err)
	}
	if pos := posObj.(*tg.MessagesSearchResultsPositions); pos.Count != 1 || len(pos.Positions) != 1 || pos.Positions[0].MsgID != urlMsg.ID {
		t.Fatalf("expected positions URL count=1 msgID=%d, got %+v", urlMsg.ID, pos)
	}

	// Verify Poll, Geo, Contact, MyMentions filters
	checkSingleFilter := func(name string, flt tg.MessagesFilterClass, sess *liveSession, wantID int) {
		t.Helper()
		obj, err := callRPC(t, gw, sess, &tg.MessagesSearchRequest{Peer: chPeer, Filter: flt, Limit: 20})
		if err != nil {
			t.Fatalf("Search(%s): %v", name, err)
		}
		msgs := obj.(*tg.MessagesChannelMessages).Messages
		if len(msgs) != 1 || msgs[0].(*tg.Message).ID != wantID {
			t.Fatalf("Search(%s): expected 1 msg id=%d, got %d", name, wantID, len(msgs))
		}
	}
	checkSingleFilter("Poll", &tg.InputMessagesFilterPoll{}, s1, pollMsg.ID)
	checkSingleFilter("Geo", &tg.InputMessagesFilterGeo{}, s1, geoMsg.ID)
	checkSingleFilter("Contacts", &tg.InputMessagesFilterContacts{}, s1, contactMsg.ID)
	checkSingleFilter("MyMentions", &tg.InputMessagesFilterMyMentions{}, s2, mentionMsg.ID)

	// Verify SearchCounters covers all new filters cleanly
	cntObj, err := callRPC(t, gw, s2, &tg.MessagesGetSearchCountersRequest{
		Peer: chPeer,
		Filters: []tg.MessagesFilterClass{
			&tg.InputMessagesFilterURL{},
			&tg.InputMessagesFilterPoll{},
			&tg.InputMessagesFilterGeo{},
			&tg.InputMessagesFilterContacts{},
			&tg.InputMessagesFilterMyMentions{},
		},
	})
	if err != nil {
		t.Fatalf("GetSearchCounters: %v", err)
	}
	for _, c := range cntObj.(*tg.MessagesSearchCounterVector).Elems {
		if c.Count != 1 {
			t.Fatalf("expected counter=1 for filter %T, got %d", c.Filter, c.Count)
		}
	}

	// Unread Mentions (u2) -> ReadMentions clears it
	umObj, err := callRPC(t, gw, s2, &tg.MessagesGetUnreadMentionsRequest{Peer: chPeer, Limit: 20})
	if err != nil {
		t.Fatalf("GetUnreadMentions: %v", err)
	}
	if len(umObj.(*tg.MessagesChannelMessages).Messages) != 1 {
		t.Fatalf("expected 1 unread mention for u2, got %d", len(umObj.(*tg.MessagesChannelMessages).Messages))
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesReadMentionsRequest{Peer: chPeer}); err != nil {
		t.Fatalf("ReadMentions: %v", err)
	}
	umAfterObj, _ := callRPC(t, gw, s2, &tg.MessagesGetUnreadMentionsRequest{Peer: chPeer, Limit: 20})
	if len(umAfterObj.(*tg.MessagesChannelMessages).Messages) != 0 {
		t.Fatalf("expected 0 unread mentions after ReadMentions, got %d", len(umAfterObj.(*tg.MessagesChannelMessages).Messages))
	}

	// Unread Reactions (u1) -> ReadReactions clears it
	urObj, err := callRPC(t, gw, s1, &tg.MessagesGetUnreadReactionsRequest{Peer: chPeer, Limit: 20})
	if err != nil {
		t.Fatalf("GetUnreadReactions: %v", err)
	}
	if len(urObj.(*tg.MessagesChannelMessages).Messages) != 1 {
		t.Fatalf("expected 1 unread reaction for u1, got %d", len(urObj.(*tg.MessagesChannelMessages).Messages))
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesReadReactionsRequest{Peer: chPeer}); err != nil {
		t.Fatalf("ReadReactions: %v", err)
	}
	urAfterObj, _ := callRPC(t, gw, s1, &tg.MessagesGetUnreadReactionsRequest{Peer: chPeer, Limit: 20})
	if len(urAfterObj.(*tg.MessagesChannelMessages).Messages) != 0 {
		t.Fatalf("expected 0 unread reactions after ReadReactions, got %d", len(urAfterObj.(*tg.MessagesChannelMessages).Messages))
	}
}

func TestRound27_ScheduledAlbumsScheduledEditAndMediaReplacement(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970401, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 970402, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// 1. Schedule a 2-photo album via SendMultiMedia(ScheduleDate)
	f1 := uploadTestPhotoPart(t, gw, s1, 9704001, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	f2 := uploadTestPhotoPart(t, gw, s1, 9704002, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	futureTS := int(time.Now().Add(2 * time.Hour).Unix())
	albumReq := &tg.MessagesSendMultiMediaRequest{
		Peer: peerU2,
		MultiMedia: []tg.InputSingleMedia{
			{Media: &tg.InputMediaUploadedPhoto{File: f1}, Message: "album item 1", RandomID: 9704101},
			{Media: &tg.InputMediaUploadedPhoto{File: f2}, Message: "album item 2", RandomID: 9704102},
		},
	}
	albumReq.SetScheduleDate(futureTS)
	schedAlbumObj, err := callRPC(t, gw, s1, albumReq)
	if err != nil {
		t.Fatalf("SendMultiMedia(scheduled): %v", err)
	}
	var schedMsgs []*tg.Message
	for _, u := range schedAlbumObj.(*tg.Updates).Updates {
		if nsm, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			schedMsgs = append(schedMsgs, nsm.Message.(*tg.Message))
		}
	}
	if len(schedMsgs) != 2 {
		t.Fatalf("expected 2 UpdateNewScheduledMessage updates, got %d", len(schedMsgs))
	}
	if schedMsgs[0].GroupedID == 0 || schedMsgs[0].GroupedID != schedMsgs[1].GroupedID {
		t.Fatalf("expected scheduled album items to share non-zero GroupedID, got %d vs %d", schedMsgs[0].GroupedID, schedMsgs[1].GroupedID)
	}

	// Regular DM history must still have 0 messages (not sent immediately!)
	histObj, _ := callRPC(t, gw, s1, &tg.MessagesGetHistoryRequest{Peer: peerU2, Limit: 20})
	if len(histObj.(*tg.MessagesMessages).Messages) != 0 {
		t.Fatalf("expected 0 immediate messages for scheduled album")
	}

	// Scheduled history returns both items
	shObj, err := callRPC(t, gw, s1, &tg.MessagesGetScheduledHistoryRequest{Peer: peerU2})
	if err != nil {
		t.Fatalf("GetScheduledHistory: %v", err)
	}
	if len(shObj.(*tg.MessagesMessages).Messages) != 2 {
		t.Fatalf("expected 2 scheduled messages, got %d", len(shObj.(*tg.MessagesMessages).Messages))
	}

	// 2. Edit scheduled message text & schedule_date
	newFutureTS := int(time.Now().Add(4 * time.Hour).Unix())
	editSchedReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: schedMsgs[0].ID}
	editSchedReq.SetMessage("album item 1 edited")
	editSchedReq.SetScheduleDate(newFutureTS)
	editSchedObj, err := callRPC(t, gw, s1, editSchedReq)
	if err != nil {
		t.Fatalf("EditMessage(scheduled): %v", err)
	}
	editedSched := extractSentMessage(t, editSchedObj)
	if editedSched.Message != "album item 1 edited" || editedSched.Date != newFutureTS {
		t.Fatalf("expected updated scheduled text & date %d, got msg=%q date=%d", newFutureTS, editedSched.Message, editedSched.Date)
	}

	// 3. Sent message photo media replacement + feature flag gating + InputMediaEmpty rejection
	pOrig := uploadTestPhotoPart(t, gw, s1, 9704003, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	sentRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: &tg.InputMediaUploadedPhoto{File: pOrig}, Message: "v1 photo", RandomID: 9704103,
	})
	if err != nil {
		t.Fatalf("send orig photo: %v", err)
	}
	origMsg := extractSentMessage(t, sentRes)
	origPhotoID := origMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo).ID

	pNew := uploadTestPhotoPart(t, gw, s1, 9704004, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	editMediaReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: origMsg.ID}
	editMediaReq.SetMedia(&tg.InputMediaUploadedPhoto{File: pNew})
	editMediaReq.SetMessage("v2 photo")
	editMediaObj, err := callRPC(t, gw, s1, editMediaReq)
	if err != nil {
		t.Fatalf("EditMessage(photo replace): %v", err)
	}
	replacedMsg := extractSentMessage(t, editMediaObj)
	newPhotoID := replacedMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo).ID
	if newPhotoID == origPhotoID || replacedMsg.Message != "v2 photo" {
		t.Fatalf("expected replaced photo ID (orig=%d new=%d) & caption 'v2 photo', got %q", origPhotoID, newPhotoID, replacedMsg.Message)
	}

	// Empty media still rejected with MEDIA_EDIT_INVALID
	badEdit := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: origMsg.ID}
	badEdit.SetMedia(&tg.InputMediaEmpty{})
	_, err = callRPC(t, gw, s1, badEdit)
	assertTGError(t, "empty media edit", err, 400, "MEDIA_EDIT_INVALID")

	// Disable allow_send_image -> photo replacement fails with 403
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowSendImage = false
	_ = st.UpdateSettings(ctx, sys)
	pBlocked := uploadTestPhotoPart(t, gw, s1, 9704005, color.RGBA{R: 50, G: 50, B: 50, A: 255})
	blockedEdit := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: origMsg.ID}
	blockedEdit.SetMedia(&tg.InputMediaUploadedPhoto{File: pBlocked})
	if _, err := callRPC(t, gw, s1, blockedEdit); err == nil {
		t.Fatalf("expected 403 when replacing photo with allow_send_image=false")
	}
}

func TestRound27_SavedDialogsMultiPeerPinReorderDeleteAndSavedReactionTags(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970501, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970502, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU1 := &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	grp := &models.Group{
		GroupID: "g_r27_saved", Name: "R27 Saved Src", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, MemberCount: 2, CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	// 1. Self note in Saved Messages
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer: &tg.InputPeerSelf{}, Message: "my private note", RandomID: 9705101,
	}); err != nil {
		t.Fatalf("self note: %v", err)
	}
	// 2. Message from u2 -> forward to Saved Messages
	u2MsgRes, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: peerU1, Message: "msg from u2", RandomID: 9705102,
	})
	if err != nil {
		t.Fatalf("u2 send dm: %v", err)
	}
	u2Msg := extractSentMessage(t, u2MsgRes)
	fwdU2Res, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2, ToPeer: &tg.InputPeerSelf{}, ID: []int{u2Msg.ID}, RandomID: []int64{9705103},
	})
	if err != nil {
		t.Fatalf("forward from u2 to saved: %v", err)
	}
	fwdU2Saved := extractSentMessage(t, fwdU2Res)

	// 3. Message from Group -> forward to Saved Messages
	grpMsgRes, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: chPeer, Message: "msg from group", RandomID: 9705104,
	})
	if err != nil {
		t.Fatalf("group send: %v", err)
	}
	grpMsg := extractSentMessage(t, grpMsgRes)
	if _, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: chPeer, ToPeer: &tg.InputPeerSelf{}, ID: []int{grpMsg.ID}, RandomID: []int64{9705105},
	}); err != nil {
		t.Fatalf("forward from group to saved: %v", err)
	}

	// Verify GetSavedDialogs groups into 3 distinct SavedDialogs
	sdObj, err := callRPC(t, gw, s1, &tg.MessagesGetSavedDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("GetSavedDialogs: %v", err)
	}
	sdRes := sdObj.(*tg.MessagesSavedDialogs)
	if len(sdRes.Dialogs) != 3 {
		t.Fatalf("expected 3 grouped SavedDialogs (self, u2, group), got %d", len(sdRes.Dialogs))
	}
	// Verify SavedPeerID stamped on saved messages
	if sp, ok := fwdU2Saved.GetSavedPeerID(); !ok || sp.(*tg.PeerUser).UserID != u2ID {
		t.Fatalf("expected SavedPeerID=PeerUser(%d), got (%#v, %v)", u2ID, sp, ok)
	}

	// GetSavedHistory(InputPeerChannel) filters strictly to channel-forwarded saved messages
	chSavedObj, err := callRPC(t, gw, s1, &tg.MessagesGetSavedHistoryRequest{Peer: chPeer, Limit: 20})
	if err != nil {
		t.Fatalf("GetSavedHistory(channel): %v", err)
	}
	chSavedMsgs := chSavedObj.(*tg.MessagesMessages).Messages
	if len(chSavedMsgs) != 1 || chSavedMsgs[0].(*tg.Message).Message != "msg from group" {
		t.Fatalf("expected 1 channel-saved message, got %d", len(chSavedMsgs))
	}

	// ToggleSavedDialogPin + ReorderPinnedSavedDialogs(Force: true)
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleSavedDialogPinRequest{
		Pinned: true, Peer: &tg.InputDialogPeer{Peer: peerU2},
	}); err != nil {
		t.Fatalf("pin u2 saved: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleSavedDialogPinRequest{
		Pinned: true, Peer: &tg.InputDialogPeer{Peer: chPeer},
	}); err != nil {
		t.Fatalf("pin ch saved: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesReorderPinnedSavedDialogsRequest{
		Force: true,
		Order: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: chPeer},
			&tg.InputDialogPeer{Peer: peerU2},
		},
	}); err != nil {
		t.Fatalf("reorder pinned saved dialogs: %v", err)
	}
	pinnedObj, err := callRPC(t, gw, s1, &tg.MessagesGetPinnedSavedDialogsRequest{})
	if err != nil {
		t.Fatalf("GetPinnedSavedDialogs: %v", err)
	}
	pinnedDlgs := pinnedObj.(*tg.MessagesSavedDialogs).Dialogs
	if len(pinnedDlgs) != 2 {
		t.Fatalf("expected 2 pinned saved dialogs, got %d", len(pinnedDlgs))
	}
	if p0, ok := pinnedDlgs[0].(*tg.SavedDialog).Peer.(*tg.PeerChannel); !ok || p0.ChannelID != chID {
		t.Fatalf("expected first pinned saved dialog to be channel %d, got %#v", chID, pinnedDlgs[0].(*tg.SavedDialog).Peer)
	}

	// Force reorder with only [peerU2] must unpin chPeer!
	if _, err := callRPC(t, gw, s1, &tg.MessagesReorderPinnedSavedDialogsRequest{
		Force: true,
		Order: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peerU2}},
	}); err != nil {
		t.Fatalf("reorder force unpin: %v", err)
	}
	pinnedAfterObj, _ := callRPC(t, gw, s1, &tg.MessagesGetPinnedSavedDialogsRequest{})
	if len(pinnedAfterObj.(*tg.MessagesSavedDialogs).Dialogs) != 1 {
		t.Fatalf("expected 1 pinned saved dialog after Force reorder, got %d", len(pinnedAfterObj.(*tg.MessagesSavedDialogs).Dialogs))
	}

	// Custom emoji reaction tag on Saved Message + Search(SavedPeerID + SavedReaction)
	customRx := &tg.ReactionCustomEmoji{DocumentID: 555777888}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendReactionRequest{
		Peer: &tg.InputPeerSelf{}, MsgID: fwdU2Saved.ID, Reaction: []tg.ReactionClass{customRx},
	}); err != nil {
		t.Fatalf("react saved msg custom emoji: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdateSavedReactionTagRequest{
		Reaction: customRx, Title: "Important",
	}); err != nil {
		t.Fatalf("UpdateSavedReactionTag: %v", err)
	}
	tagsObj, err := callRPC(t, gw, s1, &tg.MessagesGetSavedReactionTagsRequest{})
	if err != nil {
		t.Fatalf("GetSavedReactionTags: %v", err)
	}
	foundTag := false
	for _, tag := range tagsObj.(*tg.MessagesSavedReactionTags).Tags {
		if ce, ok := tag.Reaction.(*tg.ReactionCustomEmoji); ok && ce.DocumentID == 555777888 {
			foundTag = true
			if tag.Title != "Important" || tag.Count != 1 {
				t.Fatalf("expected custom tag Title=Important Count=1, got Title=%q Count=%d", tag.Title, tag.Count)
			}
		}
	}
	if !foundTag {
		t.Fatalf("custom emoji tag 555777888 not returned in GetSavedReactionTags: %+v", tagsObj.(*tg.MessagesSavedReactionTags).Tags)
	}

	srSavedReq := &tg.MessagesSearchRequest{
		Peer:   &tg.InputPeerSelf{},
		Filter: &tg.InputMessagesFilterEmpty{},
		Limit:  20,
	}
	srSavedReq.SetSavedPeerID(peerU2)
	srSavedReq.SetSavedReaction([]tg.ReactionClass{customRx})
	srSavedObj, err := callRPC(t, gw, s1, srSavedReq)
	if err != nil {
		t.Fatalf("Search(SavedPeerID+SavedReaction): %v", err)
	}
	if len(srSavedObj.(*tg.MessagesMessagesSlice).Messages) != 1 {
		t.Fatalf("expected 1 saved search result matching SavedPeerID+SavedReaction, got %d", len(srSavedObj.(*tg.MessagesMessagesSlice).Messages))
	}

	// DeleteSavedHistory for channel deletes only channel's saved messages
	if _, err := callRPC(t, gw, s1, &tg.MessagesDeleteSavedHistoryRequest{Peer: chPeer}); err != nil {
		t.Fatalf("DeleteSavedHistory: %v", err)
	}
	sdAfterDelObj, _ := callRPC(t, gw, s1, &tg.MessagesGetSavedDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      20,
	})
	if len(sdAfterDelObj.(*tg.MessagesSavedDialogs).Dialogs) != 2 {
		t.Fatalf("expected 2 remaining saved dialogs after deleting channel saved history, got %d", len(sdAfterDelObj.(*tg.MessagesSavedDialogs).Dialogs))
	}
}

func TestRound27_ViewOnceHardBurnMTProtoAndREST410Gone(t *testing.T) {
	gw, st, apiSrv := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970601, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970602, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// Upload photo & send view-once (TTLSeconds: 5)
	inPhoto := uploadTestPhotoPart(t, gw, s1, 9706001, color.RGBA{R: 255, G: 128, B: 0, A: 255})
	upMedia := &tg.InputMediaUploadedPhoto{File: inPhoto}
	upMedia.SetTTLSeconds(5)
	sentObj, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2, Media: upMedia, RandomID: 9706101,
	})
	if err != nil {
		t.Fatalf("send view-once photo: %v", err)
	}
	sentMsg := extractSentMessage(t, sentObj)
	tgPhoto := sentMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)

	// Resolve underlying Go file_id from audit payload BEFORE burning
	goMsgID := gw.idMap.ResolveGoMsgID(sentMsg.ID)
	auditBefore, _ := st.GetAuditMessage(ctx, goMsgID)
	var pmBefore map[string]any
	_ = json.Unmarshal([]byte(auditBefore.PayloadJSON), &pmBefore)
	goFileID, _ := pmBefore["file_id"].(string)
	if goFileID == "" {
		t.Fatalf("expected non-empty file_id before burn")
	}

	// Before burn: MTProto UploadGetFile succeeds AND REST GET /api/v1/media/{fileID} returns 200 OK
	loc := &tg.InputPhotoFileLocation{
		ID:            tgPhoto.ID,
		AccessHash:    tgPhoto.AccessHash,
		FileReference: tgPhoto.FileReference,
		ThumbSize:     "y",
	}
	if _, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{Location: loc, Offset: 0, Limit: 65536}); err != nil {
		t.Fatalf("expected UploadGetFile to succeed before burn, got: %v", err)
	}
	signedURL := apiSrv.SignMediaURL(goFileID, "")
	reqBefore := httptest.NewRequest(http.MethodGet, signedURL, nil)
	recBefore := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(recBefore, reqBefore)
	if recBefore.Code != http.StatusOK {
		t.Fatalf("expected REST 200 OK before burn, got %d (%s)", recBefore.Code, recBefore.Body.String())
	}

	// Track sender PTS before u2 reads contents (verifies real-time sender notification!)
	senderPtsBefore := gw.currentUserPts(u1.UID)

	// Recipient u2 opens/burns view-once media via MessagesReadMessageContents
	if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{sentMsg.ID}}); err != nil {
		t.Fatalf("MessagesReadMessageContents: %v", err)
	}

	// 1. Sender PTS advanced for UpdateReadMessagesContents
	if gw.currentUserPts(u1.UID) <= senderPtsBefore {
		t.Fatalf("expected sender PTS to advance on view-once read_contents (before=%d after=%d)", senderPtsBefore, gw.currentUserPts(u1.UID))
	}

	// 2. Audit payload scrubbed of url/thumb_url/file_id & ttl_read=true
	auditAfter, _ := st.GetAuditMessage(ctx, goMsgID)
	var pmAfter map[string]any
	_ = json.Unmarshal([]byte(auditAfter.PayloadJSON), &pmAfter)
	if pmAfter["url"] != nil || pmAfter["file_id"] != nil || pmAfter["ttl_read"] != true {
		t.Fatalf("expected scrubbed url/file_id & ttl_read=true, got %+v", pmAfter)
	}

	// 3. MTProto UploadGetFile MUST now fail with 400 FILE_REFERENCE_EXPIRED
	_, err = callRPC(t, gw, s2, &tg.UploadGetFileRequest{Location: loc, Offset: 0, Limit: 65536})
	assertTGError(t, "UploadGetFile after burn", err, 400, "FILE_REFERENCE_EXPIRED")

	// 4. REST GET /api/v1/media/{fileID} MUST now return 410 Gone with Cache-Control: no-store
	reqAfter := httptest.NewRequest(http.MethodGet, signedURL, nil)
	recAfter := httptest.NewRecorder()
	apiSrv.Handler().ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusGone {
		t.Fatalf("expected REST 410 Gone after view-once burn, got %d (%s)", recAfter.Code, recAfter.Body.String())
	}
	if !strings.Contains(recAfter.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store on 410 Gone, got %q", recAfter.Header().Get("Cache-Control"))
	}

	// 5. Also verify ChannelsReadMessageContents burns group view-once media cleanly
	grp := &models.Group{
		GroupID: "g_r27_burn", Name: "BurnGroup", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, MemberCount: 2, CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: inCh.AccessHash}

	grpPhoto := uploadTestPhotoPart(t, gw, s1, 9706002, color.RGBA{R: 0, G: 128, B: 255, A: 255})
	grpUp := &tg.InputMediaUploadedPhoto{File: grpPhoto}
	grpUp.SetTTLSeconds(3)
	grpSentObj, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: chPeer, Media: grpUp, RandomID: 9706102,
	})
	if err != nil {
		t.Fatalf("send group view-once: %v", err)
	}
	grpMsg := extractSentMessage(t, grpSentObj)
	grpPhotoObj := grpMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)

	if _, err := callRPC(t, gw, s2, &tg.ChannelsReadMessageContentsRequest{Channel: inCh, ID: []int{grpMsg.ID}}); err != nil {
		t.Fatalf("ChannelsReadMessageContents: %v", err)
	}
	_, err = callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{
			ID: grpPhotoObj.ID, AccessHash: grpPhotoObj.AccessHash, FileReference: grpPhotoObj.FileReference, ThumbSize: "y",
		},
		Limit: 65536,
	})
	assertTGError(t, "group UploadGetFile after burn", err, 400, "FILE_REFERENCE_EXPIRED")
}

func TestRound27_ChatlistsFullLifecycleAndStoriesPinnedToTopCustomEmoji(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "im.custom-domain.test")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970701, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970702, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	mkGroup := func(id, name string) (int64, *tg.InputPeerChannel) {
		g := &models.Group{
			GroupID: id, Name: name, Kind: models.GroupKindGroup,
			OwnerUID: u1.UID, MemberUIDs: []string{u1.UID}, MemberCount: 1, CreatedAt: time.Now().UTC(),
		}
		_ = st.CreateGroup(ctx, g)
		cid := gw.idMap.RegisterGroup(g)
		return cid, &tg.InputPeerChannel{ChannelID: cid, AccessHash: gw.idMap.AccessHash("channel", cid)}
	}
	c1, p1 := mkGroup("g_r27_cl1", "CL Group 1")
	c2, p2 := mkGroup("g_r27_cl2", "CL Group 2")
	c3, p3 := mkGroup("g_r27_cl3", "CL Group 3")

	// Create folder ID=2 with g1 and export chatlist invite
	updFilterReq := &tg.MessagesUpdateDialogFilterRequest{ID: 2}
	updFilterReq.SetFilter(&tg.DialogFilter{
		ID:           2,
		Title:        tg.TextWithEntities{Text: "Work"},
		IncludePeers: []tg.InputPeerClass{p1},
	})
	if _, err := callRPC(t, gw, s1, updFilterReq); err != nil {
		t.Fatalf("UpdateDialogFilter: %v", err)
	}
	expObj, err := callRPC(t, gw, s1, &tg.ChatlistsExportChatlistInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Title:    "Work Link",
		Peers:    []tg.InputPeerClass{p1},
	})
	if err != nil {
		t.Fatalf("ExportChatlistInvite: %v", err)
	}
	exp := expObj.(*tg.ChatlistsExportedChatlistInvite)
	if !strings.HasPrefix(exp.Invite.URL, "https://im.custom-domain.test/addlist/") {
		t.Fatalf("expected custom LinkDomain in chatlist URL, got %q", exp.Invite.URL)
	}
	slug := extractChatlistSlugWithDomain(exp.Invite.URL, "im.custom-domain.test")

	// u2 joins chatlist
	joinObj, err := callRPC(t, gw, s2, &tg.ChatlistsJoinChatlistInviteRequest{
		Slug:  exp.Invite.URL,
		Peers: []tg.InputPeerClass{p1},
	})
	if err != nil {
		t.Fatalf("JoinChatlistInvite: %v", err)
	}
	var u2FilterID int
	for _, u := range joinObj.(*tg.Updates).Updates {
		if df, ok := u.(*tg.UpdateDialogFilter); ok {
			u2FilterID = df.ID
		}
	}
	if u2FilterID < 2 {
		t.Fatalf("expected joined filterID >= 2, got %d", u2FilterID)
	}

	// GetLeaveChatlistSuggestions returns [c1]
	suggObj, err := callRPC(t, gw, s2, &tg.ChatlistsGetLeaveChatlistSuggestionsRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
	})
	if err != nil {
		t.Fatalf("GetLeaveChatlistSuggestions: %v", err)
	}
	sugg := suggObj.(*tg.PeerClassVector).Elems
	if len(sugg) != 1 || sugg[0].(*tg.PeerChannel).ChannelID != c1 {
		t.Fatalf("expected leave suggestion [%d], got %+v", c1, sugg)
	}

	// u1 edits invite to add g2 -> u2 sees g2 in GetChatlistUpdates
	editInvReq := &tg.ChatlistsEditExportedInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Slug:     slug,
	}
	editInvReq.SetTitle("Work Link v2")
	editInvReq.SetPeers([]tg.InputPeerClass{p1, p2})
	editedInvObj, err := callRPC(t, gw, s1, editInvReq)
	if err != nil {
		t.Fatalf("EditExportedInvite: %v", err)
	}
	if editedInvObj.(*tg.ExportedChatlistInvite).Title != "Work Link v2" {
		t.Fatalf("expected updated title 'Work Link v2'")
	}

	updObj, err := callRPC(t, gw, s2, &tg.ChatlistsGetChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
	})
	if err != nil {
		t.Fatalf("GetChatlistUpdates: %v", err)
	}
	if cu := updObj.(*tg.ChatlistsChatlistUpdates); len(cu.MissingPeers) != 1 || cu.MissingPeers[0].(*tg.PeerChannel).ChannelID != c2 {
		t.Fatalf("expected missing peer [%d], got %+v", c2, cu.MissingPeers)
	}

	// HideChatlistUpdates dismisses current missing set; adding g3 re-surfaces updates!
	if _, err := callRPC(t, gw, s2, &tg.ChatlistsHideChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
	}); err != nil {
		t.Fatalf("HideChatlistUpdates: %v", err)
	}
	updHiddenObj, _ := callRPC(t, gw, s2, &tg.ChatlistsGetChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
	})
	if len(updHiddenObj.(*tg.ChatlistsChatlistUpdates).MissingPeers) != 0 {
		t.Fatalf("expected 0 missing peers after HideChatlistUpdates")
	}

	editInvReq2 := &tg.ChatlistsEditExportedInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Slug:     slug,
	}
	editInvReq2.SetPeers([]tg.InputPeerClass{p1, p2, p3})
	if _, err := callRPC(t, gw, s1, editInvReq2); err != nil {
		t.Fatalf("EditExportedInvite +g3: %v", err)
	}
	updNewObj, _ := callRPC(t, gw, s2, &tg.ChatlistsGetChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
	})
	if len(updNewObj.(*tg.ChatlistsChatlistUpdates).MissingPeers) != 2 {
		t.Fatalf("expected 2 missing peers [g2, g3] after invite changed, got %d", len(updNewObj.(*tg.ChatlistsChatlistUpdates).MissingPeers))
	}

	// JoinChatlistUpdates joins g2 & g3
	if _, err := callRPC(t, gw, s2, &tg.ChatlistsJoinChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: u2FilterID},
		Peers:    []tg.InputPeerClass{p2, p3},
	}); err != nil {
		t.Fatalf("JoinChatlistUpdates: %v", err)
	}
	if !st.IsGroupMember(ctx, "g_r27_cl2", u2.UID) || !st.IsGroupMember(ctx, "g_r27_cl3", u2.UID) {
		t.Fatalf("expected u2 to be member of g2 & g3 after JoinChatlistUpdates")
	}
	_ = c3

	// DeleteExportedInvite clears HasMyInvites
	if _, err := callRPC(t, gw, s1, &tg.ChatlistsDeleteExportedInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 2},
		Slug:     slug,
	}); err != nil {
		t.Fatalf("DeleteExportedInvite: %v", err)
	}
	fltsObj, _ := callRPC(t, gw, s1, &tg.MessagesGetDialogFiltersRequest{})
	for _, f := range fltsObj.(*tg.MessagesDialogFilters).Filters {
		if dfc, ok := f.(*tg.DialogFilterChatlist); ok && dfc.ID == 2 && dfc.HasMyInvites {
			t.Fatalf("expected HasMyInvites=false after deleting last invite")
		}
	}

	// Stories: StoriesTogglePinnedToTop (cap 3) + PinnedToTop + custom emoji ce: reaction
	var storyIDs []int
	for i := 0; i < 4; i++ {
		stID := "st_r27_" + string(rune('a'+i))
		_ = st.CreateStory(ctx, &models.UserStory{
			StoryID:   stID,
			UserUID:   u1.UID,
			MediaType: "photo",
			Caption:   "story " + stID,
			Privacy:   "everybody",
			CreatedAt: time.Now().Add(time.Duration(i) * time.Second),
			ExpiresAt: time.Now().Add(24 * time.Hour),
		})
		storyIDs = append(storyIDs, gw.idMap.MsgID(stID))
	}
	if _, err := callRPC(t, gw, s1, &tg.StoriesTogglePinnedToTopRequest{
		Peer: &tg.InputPeerSelf{},
		ID:   storyIDs,
	}); err != nil {
		t.Fatalf("StoriesTogglePinnedToTop: %v", err)
	}
	pinStoriesObj, err := callRPC(t, gw, s1, &tg.StoriesGetPinnedStoriesRequest{
		Peer: &tg.InputPeerSelf{}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("StoriesGetPinnedStories: %v", err)
	}
	pinStories := pinStoriesObj.(*tg.StoriesStories)
	topIDs, ok := pinStories.GetPinnedToTop()
	if !ok || len(topIDs) != 3 {
		t.Fatalf("expected PinnedToTop capped at 3 stories, got (%v, %v)", topIDs, ok)
	}

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	peerU1 := &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}
	if _, err := callRPC(t, gw, s2, &tg.StoriesSendReactionRequest{
		Peer:     peerU1,
		StoryID:  storyIDs[0],
		Reaction: &tg.ReactionCustomEmoji{DocumentID: 99112233},
	}); err != nil {
		t.Fatalf("StoriesSendReaction(custom emoji): %v", err)
	}
	viewsObj, err := callRPC(t, gw, s1, &tg.StoriesGetStoryViewsListRequest{
		Peer: &tg.InputPeerSelf{}, ID: storyIDs[0], Limit: 20,
	})
	if err != nil {
		t.Fatalf("StoriesGetStoryViewsList: %v", err)
	}
	views := viewsObj.(*tg.StoriesStoryViewsList).Views
	if len(views) != 1 {
		t.Fatalf("expected 1 story viewer, got %d", len(views))
	}
	rx, ok := views[0].(*tg.StoryView).GetReaction()
	if !ok {
		t.Fatalf("expected reaction on story view")
	}
	if ce, ok := rx.(*tg.ReactionCustomEmoji); !ok || ce.DocumentID != 99112233 {
		t.Fatalf("expected ReactionCustomEmoji{99112233}, got %#v", rx)
	}
}

func TestRound27_SessionTTLAuthSettingsGlobalPrivacyDrafts64FlagsAndLinkDomain(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "links.enterprise.test")
	ctx := context.Background()

	sMem, u1 := signInTestSession(t, gw, 970801, "test01", "Test123456!")
	_, _ = signInTestSession(t, gw, 970802, "test01", "Test123456!")
	sAdm, _ := signInTestSession(t, gw, 970803, "admin", "Admin123456!")
	_, u2 := signInTestSession(t, gw, 970804, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// 1. Independent Session TTL vs Account TTL
	if _, err := callRPC(t, gw, sMem, &tg.AccountSetAuthorizationTTLRequest{AuthorizationTTLDays: 45}); err != nil {
		t.Fatalf("SetAuthorizationTTL: %v", err)
	}
	if _, err := callRPC(t, gw, sMem, &tg.AccountSetAccountTTLRequest{TTL: tg.AccountDaysTTL{Days: 180}}); err != nil {
		t.Fatalf("SetAccountTTL: %v", err)
	}
	authsObj, err := callRPC(t, gw, sMem, &tg.AccountGetAuthorizationsRequest{})
	if err != nil {
		t.Fatalf("GetAuthorizations: %v", err)
	}
	auths := authsObj.(*tg.AccountAuthorizations)
	if auths.AuthorizationTTLDays != 45 {
		t.Fatalf("expected AuthorizationTTLDays=45 (independent from AccountTTL=180), got %d", auths.AuthorizationTTLDays)
	}
	accTTLObj, _ := callRPC(t, gw, sMem, &tg.AccountGetAccountTTLRequest{})
	if accTTLObj.(*tg.AccountDaysTTL).Days != 180 {
		t.Fatalf("expected AccountDaysTTL=180, got %d", accTTLObj.(*tg.AccountDaysTTL).Days)
	}

	// 2. Persist CallRequestsDisabled & EncryptedRequestsDisabled on a session
	var remoteHash int64
	for _, a := range auths.Authorizations {
		if !a.Current && a.Hash != 0 {
			remoteHash = a.Hash
			break
		}
	}
	if remoteHash == 0 {
		t.Fatalf("expected second session with non-zero hash")
	}
	chAuthReq := &tg.AccountChangeAuthorizationSettingsRequest{Hash: remoteHash}
	chAuthReq.SetCallRequestsDisabled(true)
	chAuthReq.SetEncryptedRequestsDisabled(true)
	if _, err := callRPC(t, gw, sMem, chAuthReq); err != nil {
		t.Fatalf("ChangeAuthorizationSettings: %v", err)
	}
	authsAfterObj, _ := callRPC(t, gw, sMem, &tg.AccountGetAuthorizationsRequest{})
	foundUpdated := false
	for _, a := range authsAfterObj.(*tg.AccountAuthorizations).Authorizations {
		if a.Hash == remoteHash {
			foundUpdated = true
			if !a.CallRequestsDisabled || !a.EncryptedRequestsDisabled {
				t.Fatalf("expected persisted CallRequestsDisabled=true & EncryptedRequestsDisabled=true, got %+v", a)
			}
		}
	}
	if !foundUpdated {
		t.Fatalf("remote session not found after ChangeAuthorizationSettings")
	}

	// 3. GlobalPrivacySettings all 6 booleans
	gpIn := tg.GlobalPrivacySettings{
		ArchiveAndMuteNewNoncontactPeers: true,
		KeepArchivedUnmuted:              true,
		KeepArchivedFolders:              true,
		HideReadMarks:                    true,
		NewNoncontactPeersRequirePremium: true,
		DisplayGiftsButton:               true,
	}
	if _, err := callRPC(t, gw, sMem, &tg.AccountSetGlobalPrivacySettingsRequest{Settings: gpIn}); err != nil {
		t.Fatalf("SetGlobalPrivacySettings: %v", err)
	}
	gpOutObj, err := callRPC(t, gw, sMem, &tg.AccountGetGlobalPrivacySettingsRequest{})
	if err != nil {
		t.Fatalf("GetGlobalPrivacySettings: %v", err)
	}
	gpOut := gpOutObj.(*tg.GlobalPrivacySettings)
	if !gpOut.ArchiveAndMuteNewNoncontactPeers || !gpOut.KeepArchivedUnmuted ||
		!gpOut.KeepArchivedFolders || !gpOut.HideReadMarks ||
		!gpOut.NewNoncontactPeersRequirePremium || !gpOut.DisplayGiftsButton {
		t.Fatalf("expected all 6 GlobalPrivacySettings fields persisted, got %+v", gpOut)
	}

	// 4. MessagesClearAllDrafts + allow_cloud_drafts gate
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	if _, err := callRPC(t, gw, sMem, &tg.MessagesSaveDraftRequest{Peer: peerU2, Message: "draft 1"}); err != nil {
		t.Fatalf("SaveDraft 1: %v", err)
	}
	if _, err := callRPC(t, gw, sMem, &tg.MessagesSaveDraftRequest{Peer: &tg.InputPeerSelf{}, Message: "draft 2"}); err != nil {
		t.Fatalf("SaveDraft 2: %v", err)
	}
	allDraftsObj, _ := callRPC(t, gw, sMem, &tg.MessagesGetAllDraftsRequest{})
	if len(allDraftsObj.(*tg.Updates).Updates) != 2 {
		t.Fatalf("expected 2 drafts, got %d", len(allDraftsObj.(*tg.Updates).Updates))
	}
	if _, err := callRPC(t, gw, sMem, &tg.MessagesClearAllDraftsRequest{}); err != nil {
		t.Fatalf("ClearAllDrafts: %v", err)
	}
	afterClearObj, _ := callRPC(t, gw, sMem, &tg.MessagesGetAllDraftsRequest{})
	if len(afterClearObj.(*tg.Updates).Updates) != 0 {
		t.Fatalf("expected 0 drafts after ClearAllDrafts, got %d", len(afterClearObj.(*tg.Updates).Updates))
	}

	sys, _ := st.GetSettings(ctx)
	sys.AdminBypassFlags = true
	sys.Features.AllowCloudDrafts = false
	sys.Features.AllowCustomProxy = false
	_ = st.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, sMem, &tg.MessagesSaveDraftRequest{Peer: peerU2, Message: "blocked draft"})
	assertTGError(t, "SaveDraft disabled", err, 403, "CLOUD_DRAFTS_FORBIDDEN")

	// 5. 64-Flag AppConfig: verify all 5 new flags + global non-bypass on fdb_allow_custom_proxy!
	kvMem := appConfigKV(t, gw, sMem)
	kvAdm := appConfigKV(t, gw, sAdm)
	for _, key := range []string{
		"fdb_allow_location_share",
		"fdb_allow_contact_share",
		"fdb_allow_custom_proxy",
		"fdb_allow_cloud_drafts",
		"fdb_allow_channel_comments",
	} {
		if _, ok := kvMem[key].(*tg.JSONBool); !ok {
			t.Fatalf("missing AppConfig key %s", key)
		}
	}
	if kvMem["fdb_allow_cloud_drafts"].(*tg.JSONBool).Value {
		t.Fatalf("expected member fdb_allow_cloud_drafts=false")
	}
	if !kvAdm["fdb_allow_cloud_drafts"].(*tg.JSONBool).Value {
		t.Fatalf("expected admin bypass fdb_allow_cloud_drafts=true")
	}
	if kvAdm["fdb_allow_custom_proxy"].(*tg.JSONBool).Value {
		t.Fatalf("expected admin fdb_allow_custom_proxy=false (global non-bypass!)")
	}

	// 6. Dynamic LinkDomain across HelpGetConfig, ContactsExportContactToken, and ChatInvite
	cfgObj, err := callRPC(t, gw, sMem, &tg.HelpGetConfigRequest{})
	if err != nil {
		t.Fatalf("HelpGetConfig: %v", err)
	}
	tgCfg := cfgObj.(*tg.Config)
	if tgCfg.DCTxtDomainName != "links.enterprise.test" || tgCfg.MeURLPrefix != "https://links.enterprise.test/u/" {
		t.Fatalf("expected dynamic LinkDomain in HelpGetConfig, got txt=%q me=%q", tgCfg.DCTxtDomainName, tgCfg.MeURLPrefix)
	}
	tokObj, err := callRPC(t, gw, sMem, &tg.ContactsExportContactTokenRequest{})
	if err != nil {
		t.Fatalf("ExportContactToken: %v", err)
	}
	if !strings.HasPrefix(tokObj.(*tg.ExportedContactToken).URL, "https://links.enterprise.test/contact/") {
		t.Fatalf("expected dynamic LinkDomain in ExportContactToken, got %q", tokObj.(*tg.ExportedContactToken).URL)
	}
}

func TestRound27_ParticipantsFilterAdminLogNotifyExceptionsSlowModeTypingAndPollFallback(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 970901, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 970902, "test02", "Test123456!")
	u3 := &models.User{
		UID:      "u_r27_test03",
		Username: "r27test03",
		Nickname: "R27 User 3",
		Phone:    "+8613800270003",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("CreateUser u3: %v", err)
	}

	grp := &models.Group{
		GroupID: "g_r27_ops", Name: "R27 Ops", Kind: models.GroupKindGroup,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID, u3.UID}, MemberCount: 3, CreatedAt: time.Now().UTC(),
	}
	bGrp := &models.Group{
		GroupID: "g_r27_ops_b", Name: "R27 Ops Broadcast", Kind: models.GroupKindChannel,
		OwnerUID: u1.UID, MemberUIDs: []string{u1.UID, u2.UID}, MemberCount: 2, CreatedAt: time.Now().UTC(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.CreateGroup(ctx, bGrp)
	chID := gw.idMap.RegisterGroup(grp)
	inCh := &tg.InputChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: inCh.AccessHash}

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u2InUser := &tg.InputUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	u3Peer := &tg.InputPeerUser{UserID: u3ID, AccessHash: gw.idMap.AccessHash("user", u3ID)}

	// 1. Kick u3, promote u2, enable slow mode -> test ChannelsGetParticipants filters & ChannelsGetAdminLog!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel: inCh, Participant: u3Peer, BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); err != nil {
		t.Fatalf("kick u3: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel: inCh, UserID: u2InUser, AdminRights: tg.ChatAdminRights{DeleteMessages: true}, Rank: "Mod",
	}); err != nil {
		t.Fatalf("promote u2: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsToggleSlowModeRequest{Channel: inCh, Seconds: 30}); err != nil {
		t.Fatalf("toggle slowmode: %v", err)
	}

	kickedObj, _ := callRPC(t, gw, s1, &tg.ChannelsGetParticipantsRequest{Channel: inCh, Filter: &tg.ChannelParticipantsKicked{}})
	if len(kickedObj.(*tg.ChannelsChannelParticipants).Participants) != 1 {
		t.Fatalf("expected 1 kicked participant, got %d", len(kickedObj.(*tg.ChannelsChannelParticipants).Participants))
	}
	adminsObj, _ := callRPC(t, gw, s1, &tg.ChannelsGetParticipantsRequest{Channel: inCh, Filter: &tg.ChannelParticipantsAdmins{}})
	if len(adminsObj.(*tg.ChannelsChannelParticipants).Participants) != 2 {
		t.Fatalf("expected 2 admins (owner+u2), got %d", len(adminsObj.(*tg.ChannelsChannelParticipants).Participants))
	}
	searchObj, _ := callRPC(t, gw, s1, &tg.ChannelsGetParticipantsRequest{Channel: inCh, Filter: &tg.ChannelParticipantsSearch{Q: "test02"}})
	if len(searchObj.(*tg.ChannelsChannelParticipants).Participants) != 1 {
		t.Fatalf("expected 1 search participant for 'test02', got %d", len(searchObj.(*tg.ChannelsChannelParticipants).Participants))
	}

	// Admin log contains ParticipantToggleAdmin + ToggleSlowMode
	logObj, err := callRPC(t, gw, s1, &tg.ChannelsGetAdminLogRequest{Channel: inCh, Limit: 20})
	if err != nil {
		t.Fatalf("GetAdminLog: %v", err)
	}
	var gotSlowMode, gotEditAdmin bool
	for _, ev := range logObj.(*tg.ChannelsAdminLogResults).Events {
		switch a := ev.Action.(type) {
		case *tg.ChannelAdminLogEventActionToggleSlowMode:
			if a.NewValue == 30 {
				gotSlowMode = true
			}
		case *tg.ChannelAdminLogEventActionParticipantToggleAdmin:
			gotEditAdmin = true
		}
	}
	if !gotSlowMode || !gotEditAdmin {
		t.Fatalf("expected ToggleSlowMode & ParticipantToggleAdmin in admin log (slow=%v admin=%v)", gotSlowMode, gotEditAdmin)
	}

	// 2. Slow-mode validation order: demote u2 back to member, disable location share ->
	//    rejected location send MUST NOT burn slow mode, so immediate valid text send succeeds, then 2nd text hits SLOWMODE_WAIT!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel: inCh, UserID: u2InUser, AdminRights: tg.ChatAdminRights{},
	}); err != nil {
		t.Fatalf("demote u2: %v", err)
	}
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowLocationShare = false
	_ = st.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
		Peer: chPeer, Media: &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 1, Long: 2}}, RandomID: 9709101,
	})
	assertTGError(t, "rejected location in slowmode", err, 403, "LOCATION_SHARE_FORBIDDEN")

	// Immediate valid text send MUST succeed!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: chPeer, Message: "valid after rejected send", RandomID: 9709102,
	}); err != nil {
		t.Fatalf("SLOWMODE ORDER REGRESSION: rejected send burned slow-mode slot! got: %v", err)
	}
	// Immediate 2nd valid text send MUST now hit SLOWMODE_WAIT_*
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
		Peer: chPeer, Message: "2nd valid send", RandomID: 9709103,
	}); err == nil {
		t.Fatalf("expected SLOWMODE_WAIT on 2nd valid send")
	} else if rpcErr, ok := tgerr.As(err); !ok || !strings.HasPrefix(rpcErr.Message, "SLOWMODE_WAIT_") {
		t.Fatalf("expected SLOWMODE_WAIT_*, got %v", err)
	}

	// 3. AccountGetNotifyExceptions respects req.Peer filter (Users vs Chats vs Broadcasts)
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{UserUID: u1.UID, ChannelID: u2.UID, ChannelType: models.ChannelTypePerson, IsMuted: true})
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{UserUID: u1.UID, ChannelID: grp.GroupID, ChannelType: models.ChannelTypeGroup, IsMuted: true})
	_ = st.UpsertChannelPref(ctx, models.ChannelPref{UserUID: u1.UID, ChannelID: bGrp.GroupID, ChannelType: models.ChannelTypeGroup, IsMuted: true})

	checkNotify := func(label string, p tg.InputNotifyPeerClass, want int) {
		t.Helper()
		req := &tg.AccountGetNotifyExceptionsRequest{}
		req.SetPeer(p)
		resObj, err := callRPC(t, gw, s1, req)
		if err != nil {
			t.Fatalf("GetNotifyExceptions(%s): %v", label, err)
		}
		if got := len(resObj.(*tg.Updates).Updates); got != want {
			t.Fatalf("GetNotifyExceptions(%s): want %d, got %d", label, want, got)
		}
	}
	checkNotify("Users", &tg.InputNotifyUsers{}, 1)
	checkNotify("Chats", &tg.InputNotifyChats{}, 1)
	checkNotify("Broadcasts", &tg.InputNotifyBroadcasts{}, 1)

	// 4. Typing subtypes + TopMsgID across wshub bridge
	var typingMu sync.Mutex
	var lastAction string
	var lastTopID int
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "typing.update" {
			var tp struct {
				Action   string `json:"action"`
				TopMsgID int    `json:"top_msg_id"`
			}
			_ = json.Unmarshal(evt.Payload, &tp)
			typingMu.Lock()
			lastAction = tp.Action
			lastTopID = tp.TopMsgID
			typingMu.Unlock()
		}
	})
	typReq := &tg.MessagesSetTypingRequest{Peer: chPeer, Action: &tg.SpeakingInGroupCallAction{}}
	typReq.SetTopMsgID(42)
	if _, err := callRPC(t, gw, s1, typReq); err != nil {
		t.Fatalf("SetTyping(SpeakingInGroupCallAction): %v", err)
	}
	typingMu.Lock()
	gotAct, gotTop := lastAction, lastTopID
	typingMu.Unlock()
	if gotAct != "speakingInGroupCall" || gotTop != 42 {
		t.Fatalf("expected action=speakingInGroupCall top_msg_id=42, got action=%q top=%d", gotAct, gotTop)
	}
	if _, ok := decodeTypingActionClassR27("chooseContact", "").(*tg.SendMessageChooseContactAction); !ok {
		t.Fatalf("expected SendMessageChooseContactAction")
	}
	if _, ok := decodeTypingActionClassR27("gamePlay", "").(*tg.SendMessageGamePlayAction); !ok {
		t.Fatalf("expected SendMessageGamePlayAction")
	}
	if _, ok := decodeTypingActionClassR27("speakingInGroupCall", "").(*tg.SpeakingInGroupCallAction); !ok {
		t.Fatalf("expected SpeakingInGroupCallAction")
	}
	if _, ok := decodeTypingActionClassR27("uploadFile", "").(*tg.SendMessageUploadDocumentAction); !ok {
		t.Fatalf("expected SendMessageUploadDocumentAction")
	}
}

func TestRound27_MultiDevicePushesAndStandalonePollVote(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 971001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 971002, "test02", "Test123456!")
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	// Attach a real encrypted second device pipe for u1 to verify multi-device pushes!
	_, ak1B, mc1B, cleanup1B := attachLivePushPipe(t, gw, u1.UID, 971003)
	defer cleanup1B()

	readOne := func(label string, match func(tg.UpdateClass) bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		var seen []tg.UpdatesClass
		for time.Now().Before(deadline) {
			remain := time.Until(deadline)
			if remain <= 0 {
				break
			}
			updObj, ok := readPushedUpdatesOpt(gw, ak1B, mc1B, remain)
			if !ok || updObj == nil {
				break
			}
			seen = append(seen, updObj)
			if upds, ok := updObj.(*tg.Updates); ok {
				for _, u := range upds.Updates {
					if match(u) {
						return
					}
				}
			}
		}
		t.Fatalf("%s: did not receive matching push update before deadline (seen=%#v)", label, seen)
	}

	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// 1. AccountSetPrivacy -> UpdatePrivacy on device B
	if _, err := callRPC(t, gw, s1, &tg.AccountSetPrivacyRequest{
		Key:   &tg.InputPrivacyKeyStatusTimestamp{},
		Rules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowContacts{}},
	}); err != nil {
		t.Fatalf("SetPrivacy: %v", err)
	}
	readOne("AccountSetPrivacy", func(u tg.UpdateClass) bool {
		p, ok := u.(*tg.UpdatePrivacy)
		if !ok {
			return false
		}
		_, isStatus := p.Key.(*tg.PrivacyKeyStatusTimestamp)
		return isStatus
	})

	// 2. MessagesUpdateDialogFilter -> UpdateDialogFilter on device B
	dfReq := &tg.MessagesUpdateDialogFilterRequest{ID: 3}
	dfReq.SetFilter(&tg.DialogFilter{ID: 3, Title: tg.TextWithEntities{Text: "SyncFolder"}, IncludePeers: []tg.InputPeerClass{peerU2}})
	if _, err := callRPC(t, gw, s1, dfReq); err != nil {
		t.Fatalf("UpdateDialogFilter: %v", err)
	}
	readOne("MessagesUpdateDialogFilter", func(u tg.UpdateClass) bool {
		df, ok := u.(*tg.UpdateDialogFilter)
		return ok && df.ID == 3
	})

	// 3. MessagesUpdateDialogFiltersOrder -> UpdateDialogFilters on device B
	if _, err := callRPC(t, gw, s1, &tg.MessagesUpdateDialogFiltersOrderRequest{Order: []int{3}}); err != nil {
		t.Fatalf("UpdateDialogFiltersOrder: %v", err)
	}
	readOne("MessagesUpdateDialogFiltersOrder", func(u tg.UpdateClass) bool {
		_, ok := u.(*tg.UpdateDialogFilters)
		return ok
	})

	// 4. MessagesToggleDialogPin -> UpdateDialogPinned on device B
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleDialogPinRequest{
		Pinned: true, Peer: &tg.InputDialogPeer{Peer: peerU2},
	}); err != nil {
		t.Fatalf("ToggleDialogPin: %v", err)
	}
	readOne("MessagesToggleDialogPin", func(u tg.UpdateClass) bool {
		dp, ok := u.(*tg.UpdateDialogPinned)
		return ok && dp.Pinned
	})

	// 5. MessagesToggleSavedDialogPin -> UpdateSavedDialogPinned on device B
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleSavedDialogPinRequest{
		Pinned: true, Peer: &tg.InputDialogPeer{Peer: peerU2},
	}); err != nil {
		t.Fatalf("ToggleSavedDialogPin: %v", err)
	}
	readOne("MessagesToggleSavedDialogPin", func(u tg.UpdateClass) bool {
		sp, ok := u.(*tg.UpdateSavedDialogPinned)
		return ok && sp.Pinned
	})

	// 6. MessagesReorderPinnedSavedDialogs -> UpdatePinnedSavedDialogs on device B
	if _, err := callRPC(t, gw, s1, &tg.MessagesReorderPinnedSavedDialogsRequest{
		Force: true, Order: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peerU2}},
	}); err != nil {
		t.Fatalf("ReorderPinnedSavedDialogs: %v", err)
	}
	readOne("MessagesReorderPinnedSavedDialogs", func(u tg.UpdateClass) bool {
		_, ok := u.(*tg.UpdatePinnedSavedDialogs)
		return ok
	})

	// 7. Standalone MessagesSendVote (hub == nil) directly pushes UpdateMessagePoll to other participant!
	gw.hub = nil
	pollRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaPoll{
			Poll: tg.Poll{
				Question: tg.TextWithEntities{Text: "Standalone Poll?"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Yes"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "No"}, Option: []byte("1")},
				},
			},
		},
		RandomID: 9710101,
	})
	if err != nil {
		t.Fatalf("send poll standalone: %v", err)
	}
	pollMsg := extractSentMessage(t, pollRes)
	// Vote by u2 -> u1's live device B MUST receive UpdateMessagePoll directly even when gw.hub == nil!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendVoteRequest{
		Peer:    peerU2,
		MsgID:   pollMsg.ID,
		Options: [][]byte{[]byte("0")},
	}); err != nil {
		t.Fatalf("SendVote standalone: %v", err)
	}
	readOne("StandaloneMessagesSendVote", func(u tg.UpdateClass) bool {
		mp, ok := u.(*tg.UpdateMessagePoll)
		return ok && mp.Results.TotalVoters == 1
	})
}

func TestRound27_Iter2_SearchPaginationEditedTypeAndUnreadLimits(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 972001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 972002, "test02", "Test123456!")

	// Enable location share for FilterGeo test.
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowLocationShare = true
	_ = st.UpdateSettings(ctx, settings)

	// Create a megagroup with u1 and u2.
	grp := &models.Group{
		GroupID:     "g_r27_iter2_search",
		Name:        "Search Pagination Group",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID, u2.UID},
		MemberCount: 2,
		CreatedAt:   time.Now().Add(-2 * time.Hour),
	}
	if err := st.CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}

	chID := gw.idMap.RegisterGroup(grp)
	chPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

	// 1. Seed 1 Geo message, 1 @test02 mention, and 1 photo message BEFORE 52 newer messages
	// (including 52 URL messages so Positions(Limit: 50) proves >40 rows returned).
	geoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     chPeer,
		Media:    &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 31.2304, Long: 121.4737}},
		RandomID: 9720101,
	})
	if err != nil {
		t.Fatalf("send geo: %v", err)
	}
	geoMsg := extractSentMessage(t, geoRes)

	mentionRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     chPeer,
		Message:  "hey @test02 early mention",
		RandomID: 9720102,
	})
	if err != nil {
		t.Fatalf("send mention: %v", err)
	}
	mentionMsg := extractSentMessage(t, mentionRes)

	// Photo message to test photo -> document edited_msg_type consistency AND old_text preservation!
	photoFile := uploadTestPhotoPart(t, gw, s1, 9720201, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	photoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     chPeer,
		Media:    &tg.InputMediaUploadedPhoto{File: photoFile},
		Message:  "orig photo cap",
		RandomID: 9720103,
	})
	if err != nil {
		t.Fatalf("send photo: %v", err)
	}
	photoMsg := extractSentMessage(t, photoRes)

	// Edit photo -> PDF document AND update caption simultaneously!
	pdfBytes := []byte("%PDF-1.4\n1 0 obj <<>> endobj\n%%EOF\n")
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   9720202,
		FilePart: 0,
		Bytes:    pdfBytes,
	}); err != nil {
		t.Fatalf("upload pdf: %v", err)
	}
	editReq := &tg.MessagesEditMessageRequest{
		Peer: chPeer,
		ID:   photoMsg.ID,
	}
	editReq.SetMessage("edited doc cap")
	editReq.SetMedia(&tg.InputMediaUploadedDocument{
		ForceFile: true,
		File:      &tg.InputFile{ID: 9720202, Parts: 1, Name: "report.pdf"},
		MimeType:  "application/pdf",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeFilename{FileName: "report.pdf"},
		},
	})
	if _, err := callRPC(t, gw, s1, editReq); err != nil {
		t.Fatalf("edit photo->doc: %v", err)
	}

	// Verify old_text preserved in edit_history_json AND ChannelAdminLog.PrevValue!
	editedGoID := gw.idMap.ResolveGoMsgID(photoMsg.ID)
	editedAudit, err := st.GetAuditMessage(ctx, editedGoID)
	if err != nil || editedAudit == nil {
		t.Fatalf("GetAuditMessage edited: %v", err)
	}
	var hist []map[string]any
	if err := json.Unmarshal([]byte(editedAudit.EditHistoryJSON), &hist); err != nil || len(hist) == 0 {
		t.Fatalf("expected non-empty edit_history_json, got %q err=%v", editedAudit.EditHistoryJSON, err)
	}
	if gotOld, _ := hist[len(hist)-1]["old_text"].(string); gotOld != "orig photo cap" {
		t.Fatalf("expected edit_history old_text=%q, got %q", "orig photo cap", gotOld)
	}
	adminLogs, _ := st.ListChannelAdminLogs(ctx, grp.GroupID, "", 0, 0, 20)
	foundEditLog := false
	for _, al := range adminLogs {
		if al.Action == "edit_message" && al.MessageID == editedGoID {
			foundEditLog = true
			if al.PrevValue != "orig photo cap" || al.NewValue != "edited doc cap" {
				t.Fatalf("expected admin log PrevValue=%q NewValue=%q, got Prev=%q New=%q",
					"orig photo cap", "edited doc cap", al.PrevValue, al.NewValue)
			}
		}
	}
	if !foundEditLog {
		t.Fatalf("expected edit_message entry in ChannelAdminLog")
	}

	// Send 52 newer messages (35 total unread mentions for u2 + 52 links) to push geo/mention/edited doc beyond 40-msg window!
	for i := 0; i < 52; i++ {
		body := fmt.Sprintf("filler link https://example.org/item/%d", i)
		if i < 34 {
			body = fmt.Sprintf("ping @test02 https://example.org/item/%d", i)
		}
		if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer:     chPeer,
			Message:  body,
			RandomID: int64(9721000 + i),
		}); err != nil {
			t.Fatalf("send filler %d: %v", i, err)
		}
	}

	// 2. Verify buried Geo message is found across Search, SearchGlobal, Counters, Calendar, Positions!
	geoSearch, err := callRPC(t, gw, s2, &tg.MessagesSearchRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterGeo{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("MessagesSearch(FilterGeo): %v", err)
	}
	if chMsgs := geoSearch.(*tg.MessagesChannelMessages); len(chMsgs.Messages) != 1 || chMsgs.Messages[0].GetID() != geoMsg.ID {
		t.Fatalf("expected buried Geo msg %d in MessagesSearch, got count=%d", geoMsg.ID, len(chMsgs.Messages))
	}

	geoGlobal, err := callRPC(t, gw, s2, &tg.MessagesSearchGlobalRequest{
		Filter:     &tg.InputMessagesFilterGeo{},
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("MessagesSearchGlobal(FilterGeo): %v", err)
	}
	switch v := geoGlobal.(type) {
	case *tg.MessagesMessages:
		if len(v.Messages) != 1 || v.Messages[0].GetID() != geoMsg.ID {
			t.Fatalf("expected buried Geo msg %d in SearchGlobal, got %d", geoMsg.ID, len(v.Messages))
		}
	case *tg.MessagesMessagesSlice:
		if len(v.Messages) != 1 || v.Messages[0].GetID() != geoMsg.ID {
			t.Fatalf("expected buried Geo msg %d in SearchGlobal slice, got %d", geoMsg.ID, len(v.Messages))
		}
	default:
		t.Fatalf("unexpected SearchGlobal response type %T", geoGlobal)
	}

	cntRes, err := callRPC(t, gw, s2, &tg.MessagesGetSearchCountersRequest{
		Peer: chPeer,
		Filters: []tg.MessagesFilterClass{
			&tg.InputMessagesFilterGeo{},
			&tg.InputMessagesFilterURL{},
			&tg.InputMessagesFilterMyMentions{},
			&tg.InputMessagesFilterDocument{},
			&tg.InputMessagesFilterPhotos{},
		},
	})
	if err != nil {
		t.Fatalf("MessagesGetSearchCounters: %v", err)
	}
	counts := cntRes.(*tg.MessagesSearchCounterVector).Elems
	if counts[0].Count != 1 {
		t.Fatalf("expected FilterGeo counter=1, got %d", counts[0].Count)
	}
	if counts[1].Count != 52 {
		t.Fatalf("expected FilterURL counter=52, got %d", counts[1].Count)
	}
	if counts[2].Count != 35 {
		t.Fatalf("expected FilterMyMentions counter=35, got %d", counts[2].Count)
	}
	if counts[3].Count != 1 {
		t.Fatalf("expected FilterDocument counter=1 (photo->doc edited_msg_type), got %d", counts[3].Count)
	}
	if counts[4].Count != 0 {
		t.Fatalf("expected FilterPhotos counter=0 (photo->doc edited_msg_type), got %d", counts[4].Count)
	}

	// Verify Calendar & Positions beyond 40-msg clamp!
	calGeo, err := callRPC(t, gw, s2, &tg.MessagesGetSearchResultsCalendarRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterGeo{},
	})
	if err != nil || calGeo.(*tg.MessagesSearchResultsCalendar).Count != 1 {
		t.Fatalf("expected Calendar(FilterGeo) count=1, got %+v err=%v", calGeo, err)
	}
	posURL, err := callRPC(t, gw, s2, &tg.MessagesGetSearchResultsPositionsRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterURL{},
		Limit:  50,
	})
	if err != nil {
		t.Fatalf("Positions(FilterURL, Limit:50): %v", err)
	}
	posRes := posURL.(*tg.MessagesSearchResultsPositions)
	if posRes.Count != 52 || len(posRes.Positions) != 50 {
		t.Fatalf("expected Positions(Limit:50) Count=52 len=50 (no 40-row clamp), got Count=%d len=%d", posRes.Count, len(posRes.Positions))
	}

	// 3. Verify photo->doc edited_msg_type across MessagesSearch, SearchGlobal, Calendar, Positions!
	docSearch, err := callRPC(t, gw, s2, &tg.MessagesSearchRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterDocument{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("MessagesSearch(FilterDocument): %v", err)
	}
	if chMsgs := docSearch.(*tg.MessagesChannelMessages); len(chMsgs.Messages) != 1 || chMsgs.Messages[0].GetID() != photoMsg.ID {
		t.Fatalf("expected edited doc msg %d in FilterDocument, got %d", photoMsg.ID, len(chMsgs.Messages))
	}
	photoSearch, err := callRPC(t, gw, s2, &tg.MessagesSearchRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterPhotos{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("MessagesSearch(FilterPhotos): %v", err)
	}
	if chMsgs := photoSearch.(*tg.MessagesChannelMessages); len(chMsgs.Messages) != 0 {
		t.Fatalf("expected 0 matches in FilterPhotos after photo->doc edit, got %d", len(chMsgs.Messages))
	}
	calDoc, err := callRPC(t, gw, s2, &tg.MessagesGetSearchResultsCalendarRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterDocument{},
	})
	if err != nil || calDoc.(*tg.MessagesSearchResultsCalendar).Count != 1 {
		t.Fatalf("expected Calendar(FilterDocument)=1, got %+v err=%v", calDoc, err)
	}
	calPhoto, err := callRPC(t, gw, s2, &tg.MessagesGetSearchResultsCalendarRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterPhotos{},
	})
	if err != nil || calPhoto.(*tg.MessagesSearchResultsCalendar).Count != 0 {
		t.Fatalf("expected Calendar(FilterPhotos)=0, got %+v err=%v", calPhoto, err)
	}
	posDoc, err := callRPC(t, gw, s2, &tg.MessagesGetSearchResultsPositionsRequest{
		Peer:   chPeer,
		Filter: &tg.InputMessagesFilterDocument{},
		Limit:  20,
	})
	if err != nil || posDoc.(*tg.MessagesSearchResultsPositions).Count != 1 {
		t.Fatalf("expected Positions(FilterDocument)=1, got %+v err=%v", posDoc, err)
	}

	// 4. Verify MessagesGetUnreadMentions returns all 35 unread mentions (>30 store clamp)!
	unreadMentions, err := callRPC(t, gw, s2, &tg.MessagesGetUnreadMentionsRequest{
		Peer:  chPeer,
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("MessagesGetUnreadMentions: %v", err)
	}
	umRes := unreadMentions.(*tg.MessagesChannelMessages)
	if len(umRes.Messages) != 35 {
		t.Fatalf("expected 35 unread mentions (avoiding 30-row clamp), got %d (early mention=%d)", len(umRes.Messages), mentionMsg.ID)
	}
}

func TestRound27_Iter2_BroadcastAnonymityViewOnceAuthPrivacyAndEditGuards(t *testing.T) {
	gw, st, _ := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 973001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 973002, "test02", "Test123456!")
	u3 := &models.User{
		UID:      "u_r27_iter2_u3",
		Username: "r27iter2u3",
		Nickname: "Iter2 User 3",
		Phone:    "+8613800270033",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("CreateUser u3: %v", err)
	}
	_ = st.AddFriend(ctx, u1.UID, u2.UID, "")
	_ = st.AddFriend(ctx, u2.UID, u1.UID, "")

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	peerU1 := &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}

	// ---- 1. Broadcast Channel Admin Anonymity (Users slice + Forward PeerChannel) ----
	bcGrp := &models.Group{
		GroupID:           "g_r27_iter2_bc",
		Name:              "Anonymous Broadcast",
		Kind:              models.GroupKindChannel,
		OwnerUID:          u1.UID,
		SignaturesEnabled: false,
		MemberUIDs:        []string{u1.UID, u2.UID},
		MemberCount:       2,
		CreatedAt:         time.Now().Add(-time.Hour),
	}
	if err := st.CreateGroup(ctx, bcGrp); err != nil {
		t.Fatalf("CreateGroup broadcast: %v", err)
	}
	bcChID := gw.idMap.RegisterGroup(bcGrp)
	bcPeer := &tg.InputPeerChannel{ChannelID: bcChID, AccessHash: gw.idMap.AccessHash("channel", bcChID)}

	post1Res, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     bcPeer,
		Message:  "unsigned channel announcement",
		RandomID: 9730101,
	})
	if err != nil {
		t.Fatalf("post broadcast 1: %v", err)
	}
	post1 := extractSentMessage(t, post1Res)

	histRes, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: bcPeer, Limit: 10})
	if err != nil {
		t.Fatalf("get broadcast history: %v", err)
	}
	bcHist := histRes.(*tg.MessagesChannelMessages)
	for _, u := range bcHist.Users {
		if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
			t.Fatalf("ANONYMITY LEAK: broadcast MessagesChannelMessages.Users exposed admin u1ID=%d", u1ID)
		}
	}

	// Forward unsigned broadcast post as non-admin u2 -> MUST emit PeerChannel, NEVER PeerUser{u1ID}!
	fwdUnsignedRes, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
		FromPeer: bcPeer,
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{post1.ID},
		RandomID: []int64{9730102},
	})
	if err != nil {
		t.Fatalf("forward unsigned broadcast: %v", err)
	}
	fwdUnsignedUpds := fwdUnsignedRes.(*tg.Updates)
	fwdUnsignedMsg := extractSentMessage(t, fwdUnsignedRes)
	fwdHdr, hasFwd := fwdUnsignedMsg.GetFwdFrom()
	if !hasFwd {
		t.Fatalf("expected FwdFrom on forwarded broadcast post")
	}
	fwdChPeer, okCh := fwdHdr.FromID.(*tg.PeerChannel)
	if !okCh || fwdChPeer.ChannelID != bcChID {
		t.Fatalf("ANONYMITY LEAK: expected fwd.FromID=PeerChannel(%d), got %#v", bcChID, fwdHdr.FromID)
	}
	if fwdHdr.FromName != bcGrp.Name || fwdHdr.PostAuthor != "" {
		t.Fatalf("expected fwd.FromName=%q PostAuthor=\"\", got FromName=%q PostAuthor=%q", bcGrp.Name, fwdHdr.FromName, fwdHdr.PostAuthor)
	}
	for _, u := range fwdUnsignedUpds.Users {
		if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
			t.Fatalf("ANONYMITY LEAK: broadcast forward Updates.Users exposed admin u1ID=%d", u1ID)
		}
	}

	// Enable SignaturesEnabled and forward 2nd broadcast post -> MUST keep PeerChannel AND set PostAuthor!
	sigOn := true
	if _, err := st.UpdateGroupV33Flags(ctx, bcGrp.GroupID, nil, &sigOn, nil); err != nil {
		t.Fatalf("UpdateGroupV33Flags sigOn: %v", err)
	}
	post2Res, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     bcPeer,
		Message:  "signed channel announcement",
		RandomID: 9730103,
	})
	if err != nil {
		t.Fatalf("post broadcast 2: %v", err)
	}
	post2 := extractSentMessage(t, post2Res)
	fwdSignedRes, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
		FromPeer: bcPeer,
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{post2.ID},
		RandomID: []int64{9730104},
	})
	if err != nil {
		t.Fatalf("forward signed broadcast: %v", err)
	}
	fwdSignedHdr, _ := extractSentMessage(t, fwdSignedRes).GetFwdFrom()
	if chP, ok := fwdSignedHdr.FromID.(*tg.PeerChannel); !ok || chP.ChannelID != bcChID {
		t.Fatalf("expected signed broadcast forward PeerChannel(%d), got %#v", bcChID, fwdSignedHdr.FromID)
	}
	if strings.TrimSpace(fwdSignedHdr.PostAuthor) == "" {
		t.Fatalf("expected signed broadcast forward PostAuthor to be set")
	}

	// ---- 2. View-Once (ttl_seconds > 0) Forward Block, TTL-Strip Block, Burned Reuse Block & thumb_path Scrub ----
	ttlPhotoFile := uploadTestPhotoPart(t, gw, s1, 9730201, color.RGBA{R: 99, G: 11, B: 22, A: 255})
	ttlPhotoIn := &tg.InputMediaUploadedPhoto{File: ttlPhotoFile}
	ttlPhotoIn.SetTTLSeconds(10)
	ttlPhotoSend, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    ttlPhotoIn,
		RandomID: 9730202,
	})
	if err != nil {
		t.Fatalf("send ttl photo: %v", err)
	}
	ttlPhotoMsg := extractSentMessage(t, ttlPhotoSend)
	if !ttlPhotoMsg.Noforwards {
		t.Fatalf("expected Noforwards=true on view-once photo")
	}
	ttlPhotoObj := ttlPhotoMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)

	// 2a. Recipient u2 cannot forward view-once photo!
	if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU1,
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{ttlPhotoMsg.ID},
		RandomID: []int64{9730203},
	}); err == nil || !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED forwarding view-once photo, got %v", err)
	}

	// 2b. Recipient u2 cannot clone/strip TTL via InputMediaPhoto!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: ttlPhotoObj.ID, AccessHash: ttlPhotoObj.AccessHash}},
		RandomID: 9730204,
	}); err == nil || !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
		t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on view-once TTL-strip reuse, got %v", err)
	}

	// 2c. Send view-once video document with Thumb -> burn -> verify thumb_path scrubbed (zero docFileID leak)!
	vidBytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isomview-once-video-payload")
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 9730205, FilePart: 0, Bytes: vidBytes}); err != nil {
		t.Fatalf("upload video: %v", err)
	}
	thumbIn := uploadTestPhotoPart(t, gw, s1, 9730206, color.RGBA{R: 5, G: 5, B: 5, A: 255})
	ttlDocIn := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: 9730205, Parts: 1, Name: "secret.mp4"},
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{Duration: 5, W: 16, H: 16},
			&tg.DocumentAttributeFilename{FileName: "secret.mp4"},
		},
	}
	ttlDocIn.SetThumb(thumbIn)
	ttlDocIn.SetTTLSeconds(10)
	ttlDocSend, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    ttlDocIn,
		RandomID: 9730207,
	})
	if err != nil {
		t.Fatalf("send ttl doc: %v", err)
	}
	ttlDocMsg := extractSentMessage(t, ttlDocSend)
	ttlDocGoID := gw.idMap.ResolveGoMsgID(ttlDocMsg.ID)
	preBurnAudit, _ := st.GetAuditMessage(ctx, ttlDocGoID)
	var prePM map[string]any
	_ = json.Unmarshal([]byte(preBurnAudit.PayloadJSON), &prePM)
	docFileID, _ := prePM["file_id"].(string)
	if docFileID == "" {
		t.Fatalf("expected file_id before burn")
	}

	// Recipient u2 burns BOTH view-once messages!
	if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{
		ID: []int{ttlPhotoMsg.ID, ttlDocMsg.ID},
	}); err != nil {
		t.Fatalf("ReadMessageContents burn: %v", err)
	}
	postBurnAudit, _ := st.GetAuditMessage(ctx, ttlDocGoID)
	if strings.Contains(postBurnAudit.PayloadJSON, docFileID) || strings.Contains(postBurnAudit.PayloadJSON, "thumb_path") {
		t.Fatalf("BURNED PAYLOAD LEAK: docFileID %q or thumb_path remained in PayloadJSON: %s", docFileID, postBurnAudit.PayloadJSON)
	}

	// 2d. Even uploader u1 cannot reuse burned view-once photo -> 400 FILE_REFERENCE_EXPIRED!
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     &tg.InputPeerSelf{},
		Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: ttlPhotoObj.ID, AccessHash: ttlPhotoObj.AccessHash}},
		RandomID: 9730208,
	}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
		t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED reusing burned photo, got %v", err)
	}

	// ---- 3. Auth & Privacy Hardening ----
	// 3a. Non-owner ChatlistsDeleteExportedInvite -> 400 INVITE_SLUG_INVALID!
	clGrp := &models.Group{
		GroupID:     "g_r27_iter2_cl",
		Name:        "Chatlist Auth Group",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID, u2.UID, u3.UID},
		MemberCount: 3,
		CreatedAt:   time.Now().Add(-time.Hour),
	}
	_ = st.CreateGroup(ctx, clGrp)
	clChID := gw.idMap.RegisterGroup(clGrp)
	clPeer := &tg.InputPeerChannel{ChannelID: clChID, AccessHash: gw.idMap.AccessHash("channel", clChID)}
	clInCh := &tg.InputChannel{ChannelID: clChID, AccessHash: gw.idMap.AccessHash("channel", clChID)}

	dfReq := &tg.MessagesUpdateDialogFilterRequest{ID: 4}
	dfReq.SetFilter(&tg.DialogFilter{ID: 4, Title: tg.TextWithEntities{Text: "OwnedCL"}, IncludePeers: []tg.InputPeerClass{clPeer}})
	if _, err := callRPC(t, gw, s1, dfReq); err != nil {
		t.Fatalf("UpdateDialogFilter: %v", err)
	}
	expRes, err := callRPC(t, gw, s1, &tg.ChatlistsExportChatlistInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 4},
		Title:    "PrivateInvite",
		Peers:    []tg.InputPeerClass{clPeer},
	})
	if err != nil {
		t.Fatalf("ExportChatlistInvite: %v", err)
	}
	invURL := expRes.(*tg.ChatlistsExportedChatlistInvite).Invite.URL
	if _, err := callRPC(t, gw, s2, &tg.ChatlistsDeleteExportedInviteRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 4},
		Slug:     invURL,
	}); err == nil || !tgerr.Is(err, "INVITE_SLUG_INVALID") {
		t.Fatalf("expected non-owner ChatlistsDeleteExportedInvite to fail with 400 INVITE_SLUG_INVALID, got %v", err)
	}

	// 3b. Non-admin ChannelParticipantsBanned -> empty (admin sees restricted member u3)!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      clInCh,
		Participant:  &tg.InputPeerUser{UserID: u3ID, AccessHash: gw.idMap.AccessHash("user", u3ID)},
		BannedRights: tg.ChatBannedRights{SendMessages: true, SendPlain: true, UntilDate: int(time.Now().Add(time.Hour).Unix())},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned u3: %v", err)
	}
	nonAdminBanned, err := callRPC(t, gw, s2, &tg.ChannelsGetParticipantsRequest{
		Channel: clInCh,
		Filter:  &tg.ChannelParticipantsBanned{},
		Limit:   20,
	})
	if err != nil {
		t.Fatalf("non-admin GetParticipants(Banned): %v", err)
	}
	if len(nonAdminBanned.(*tg.ChannelsChannelParticipants).Participants) != 0 {
		t.Fatalf("PRIVACY LEAK: non-admin saw %d banned/restricted participants", len(nonAdminBanned.(*tg.ChannelsChannelParticipants).Participants))
	}
	adminBanned, err := callRPC(t, gw, s1, &tg.ChannelsGetParticipantsRequest{
		Channel: clInCh,
		Filter:  &tg.ChannelParticipantsBanned{},
		Limit:   20,
	})
	if err != nil || len(adminBanned.(*tg.ChannelsChannelParticipants).Participants) != 1 {
		t.Fatalf("expected admin to see 1 restricted participant, got %+v err=%v", adminBanned, err)
	}

	// 3c. StoriesGetPinnedStories PinnedToTop isolation for private stories!
	pubStory := &models.UserStory{
		StoryID:   "st_r27_iter2_pub",
		UserUID:   u1.UID,
		MediaType: "image",
		MediaURL:  "/api/v1/media/pub",
		Privacy:   "all",
		IsPinned:  true,
		CreatedAt: time.Now().Add(-2 * time.Minute),
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	privStory := &models.UserStory{
		StoryID:      "st_r27_iter2_priv",
		UserUID:      u1.UID,
		MediaType:    "image",
		MediaURL:     "/api/v1/media/priv",
		Privacy:      "selected",
		AllowUserIDs: []string{u3.UID},
		IsPinned:     true,
		CreatedAt:    time.Now().Add(-1 * time.Minute),
		ExpiresAt:    time.Now().Add(24 * time.Hour),
	}
	_ = st.CreateStory(ctx, pubStory)
	_ = st.CreateStory(ctx, privStory)
	_ = st.SetStoryPinnedToTop(ctx, u1.UID, pubStory.StoryID, true)
	_ = st.SetStoryPinnedToTop(ctx, u1.UID, privStory.StoryID, true)
	pubStoryTGID := gw.idMap.MsgID(pubStory.StoryID)
	privStoryTGID := gw.idMap.MsgID(privStory.StoryID)

	pinnedForU2Res, err := callRPC(t, gw, s2, &tg.StoriesGetPinnedStoriesRequest{Peer: peerU1, Limit: 10})
	if err != nil {
		t.Fatalf("StoriesGetPinnedStories(u2->u1): %v", err)
	}
	pinnedForU2 := pinnedForU2Res.(*tg.StoriesStories)
	if len(pinnedForU2.Stories) != 1 || pinnedForU2.Stories[0].GetID() != pubStoryTGID {
		t.Fatalf("expected u2 to see only pubStory %d, got %+v", pubStoryTGID, pinnedForU2.Stories)
	}
	topIDs, _ := pinnedForU2.GetPinnedToTop()
	for _, tid := range topIDs {
		if tid == privStoryTGID {
			t.Fatalf("PRIVACY LEAK: private story ID %d leaked in StoriesGetPinnedStories.PinnedToTop=%v", privStoryTGID, topIDs)
		}
	}
	if len(topIDs) != 1 || topIDs[0] != pubStoryTGID {
		t.Fatalf("expected PinnedToTop=[%d], got %v", pubStoryTGID, topIDs)
	}

	// 3d. allow_cloud_drafts=false zero-leak on MessagesGetDialogs, MessagesGetPeerDialogs & MessagesGetPinnedDialogs!
	if _, err := callRPC(t, gw, s1, &tg.MessagesToggleDialogPinRequest{
		Pinned: true, Peer: &tg.InputDialogPeer{Peer: peerU2},
	}); err != nil {
		t.Fatalf("ToggleDialogPin u2: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSaveDraftRequest{
		Peer:    peerU2,
		Message: "secret preexisting draft",
	}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	settings, _ := st.GetSettings(ctx)
	settings.Features.AllowCloudDrafts = false
	settings.Features.AllowLocationShare = true
	settings.Features.AllowContactShare = true
	settings.Features.AllowSharedFolders = false
	_ = st.UpdateSettings(ctx, settings)

	// Verify ChatlistsGetChatlistUpdates returns empty when allow_shared_folders=false!
	clUpdRes, err := callRPC(t, gw, s1, &tg.ChatlistsGetChatlistUpdatesRequest{
		Chatlist: tg.InputChatlistDialogFilter{FilterID: 4},
	})
	if err != nil || len(clUpdRes.(*tg.ChatlistsChatlistUpdates).MissingPeers) != 0 {
		t.Fatalf("expected empty ChatlistsGetChatlistUpdates when allow_shared_folders=false, got %+v err=%v", clUpdRes, err)
	}

	dlgsRes, err := callRPC(t, gw, s1, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      50,
	})
	if err != nil {
		t.Fatalf("MessagesGetDialogs: %v", err)
	}
	checkNoDrafts := func(label string, dlgs []tg.DialogClass) {
		t.Helper()
		for _, dc := range dlgs {
			if d, ok := dc.(*tg.Dialog); ok {
				if dr, has := d.GetDraft(); has {
					if dm, okDM := dr.(*tg.DraftMessage); okDM && dm.Message != "" {
						t.Fatalf("DRAFT LEAK (%s): leaked cloud draft %q when allow_cloud_drafts=false", label, dm.Message)
					}
				}
			}
		}
	}
	switch v := dlgsRes.(type) {
	case *tg.MessagesDialogs:
		checkNoDrafts("GetDialogs", v.Dialogs)
	case *tg.MessagesDialogsSlice:
		checkNoDrafts("GetDialogsSlice", v.Dialogs)
	}
	peerDlgsRes, err := callRPC(t, gw, s1, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peerU2}},
	})
	if err != nil {
		t.Fatalf("MessagesGetPeerDialogs: %v", err)
	}
	checkNoDrafts("GetPeerDialogs", peerDlgsRes.(*tg.MessagesPeerDialogs).Dialogs)
	pinnedDlgsRes, err := callRPC(t, gw, s1, &tg.MessagesGetPinnedDialogsRequest{FolderID: 0})
	if err != nil {
		t.Fatalf("MessagesGetPinnedDialogs: %v", err)
	}
	checkNoDrafts("GetPinnedDialogs", pinnedDlgsRes.(*tg.MessagesPeerDialogs).Dialogs)

	// ---- 4. Scheduled Edit Mute/Group-Right Gates & Geo/Contact Validation ----
	schedSendReq := &tg.MessagesSendMessageRequest{
		Peer:     clPeer,
		Message:  "scheduled text msg",
		RandomID: 9730401,
	}
	schedSendReq.SetScheduleDate(int(time.Now().Add(time.Hour).Unix()))
	schedSendRes, err := callRPC(t, gw, s2, schedSendReq)
	if err != nil {
		t.Fatalf("schedule group msg: %v", err)
	}
	var schedMsgID int
	for _, u := range schedSendRes.(*tg.Updates).Updates {
		if ns, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			schedMsgID = ns.Message.GetID()
		}
	}
	if schedMsgID <= 0 {
		t.Fatalf("expected scheduled msg ID")
	}

	// 4a. Global mute blocks scheduled edit!
	muteUntil := time.Now().Add(time.Hour)
	_, _ = st.BatchSetUserMute(ctx, []string{u2.UID}, &muteUntil, "test mute")
	gw.InvalidateAuthCacheForUser(u2.UID)
	editSchedMute := &tg.MessagesEditMessageRequest{Peer: clPeer, ID: schedMsgID}
	editSchedMute.SetMessage("muted attempt")
	if _, err := callRPC(t, gw, s2, editSchedMute); err == nil || !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_WRITE_FORBIDDEN on muted scheduled edit, got %v", err)
	}
	_, _ = st.BatchSetUserMute(ctx, []string{u2.UID}, nil, "")
	gw.InvalidateAuthCacheForUser(u2.UID)

	// 4b. Group mute/SendPlain & EmbedLinks rights block scheduled edit!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      clInCh,
		Participant:  peerU2,
		BannedRights: tg.ChatBannedRights{SendPlain: true, UntilDate: int(time.Now().Add(time.Hour).Unix())},
	}); err != nil {
		t.Fatalf("restrict u2 SendPlain: %v", err)
	}
	editSchedPlain := &tg.MessagesEditMessageRequest{Peer: clPeer, ID: schedMsgID}
	editSchedPlain.SetMessage("blocked plain edit")
	if _, err := callRPC(t, gw, s2, editSchedPlain); err == nil || !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_WRITE_FORBIDDEN on per-member muted/SendPlain scheduled edit, got %v", err)
	}
	// Clear per-member mute and set group default SendPlain=true -> hits checkGroupGranularMediaAllowed (CHAT_SEND_PLAIN_FORBIDDEN)!
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      clInCh,
		Participant:  peerU2,
		BannedRights: tg.ChatBannedRights{},
	}); err != nil {
		t.Fatalf("unrestrict u2: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
		Peer:         clPeer,
		BannedRights: tg.ChatBannedRights{SendPlain: true},
	}); err != nil {
		t.Fatalf("set default SendPlain: %v", err)
	}
	if _, err := callRPC(t, gw, s2, editSchedPlain); err == nil || !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_WRITE_FORBIDDEN on default-SendPlain (mutedAll) scheduled edit, got %v", err)
	}
	// Pure granular send_plain without mutedAll -> hits checkGroupGranularMediaAllowed (CHAT_SEND_PLAIN_FORBIDDEN)!
	if _, err := st.UpdateGroupDefaultBannedRights(ctx, clGrp.GroupID, false, `{"send_plain":true}`); err != nil {
		t.Fatalf("set granular send_plain: %v", err)
	}
	if _, err := callRPC(t, gw, s2, editSchedPlain); err == nil || !tgerr.Is(err, "CHAT_SEND_PLAIN_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_SEND_PLAIN_FORBIDDEN on granular SendPlain scheduled edit, got %v", err)
	}
	// Clear default SendPlain, set per-member EmbedLinks+SendMedia -> hits CHAT_SEND_WEBPAGE_FORBIDDEN & CHAT_SEND_MEDIA_FORBIDDEN!
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
		Peer:         clPeer,
		BannedRights: tg.ChatBannedRights{},
	}); err != nil {
		t.Fatalf("clear default SendPlain: %v", err)
	}
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      clInCh,
		Participant:  peerU2,
		BannedRights: tg.ChatBannedRights{EmbedLinks: true, SendMedia: true, UntilDate: int(time.Now().Add(time.Hour).Unix())},
	}); err != nil {
		t.Fatalf("restrict u2 EmbedLinks+SendMedia: %v", err)
	}
	editSchedLink := &tg.MessagesEditMessageRequest{Peer: clPeer, ID: schedMsgID}
	editSchedLink.SetMessage("check https://blocked.example")
	if _, err := callRPC(t, gw, s2, editSchedLink); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on scheduled link edit, got %v", err)
	}

	// 4c. Group SendMedia blocks GeoPoint & Contact!
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
		Peer:     clPeer,
		Media:    &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 10, Long: 20}},
		RandomID: 9730402,
	}); err == nil || !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_SEND_MEDIA_FORBIDDEN sending GeoPoint when SendMedia restricted, got %v", err)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
		Peer:     clPeer,
		Media:    &tg.InputMediaContact{PhoneNumber: "+15550001111", FirstName: "Bob"},
		RandomID: 9730403,
	}); err == nil || !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
		t.Fatalf("expected 403 CHAT_SEND_MEDIA_FORBIDDEN sending Contact when SendMedia restricted, got %v", err)
	}

	// 4d. Geo NaN / Inf / out-of-range -> 400 GEO_POINT_INVALID (on send AND on geo_live edit)!
	for _, tc := range []struct {
		name     string
		lat, lng float64
	}{
		{"NaN", math.NaN(), 10},
		{"PosInf", math.Inf(1), 10},
		{"LatOutOfRange", 91.0, 10},
		{"LngOutOfRange", 10, -181.0},
	} {
		if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: tc.lat, Long: tc.lng}},
			RandomID: 9730410,
		}); err == nil || !tgerr.Is(err, "GEO_POINT_INVALID") {
			t.Fatalf("expected 400 GEO_POINT_INVALID for %s, got %v", tc.name, err)
		}
	}
	geoLiveIn := &tg.InputMediaGeoLive{GeoPoint: &tg.InputGeoPoint{Lat: 31.23, Long: 121.47}}
	geoLiveIn.SetPeriod(900)
	liveRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    geoLiveIn,
		RandomID: 9730415,
	})
	if err != nil {
		t.Fatalf("send valid geo_live: %v", err)
	}
	liveMsg := extractSentMessage(t, liveRes)
	badLiveCoordsEdit := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: liveMsg.ID}
	badLiveCoordsEdit.SetMedia(&tg.InputMediaGeoLive{GeoPoint: &tg.InputGeoPoint{Lat: math.NaN(), Long: 121.47}})
	if _, err := callRPC(t, gw, s1, badLiveCoordsEdit); err == nil || !tgerr.Is(err, "GEO_POINT_INVALID") {
		t.Fatalf("expected 400 GEO_POINT_INVALID editing geo_live with NaN, got %v", err)
	}

	// 4e. Editing non-geo_live text message with InputMediaGeoLive -> 400 MEDIA_EDIT_INVALID!
	plainRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "ordinary text message",
		RandomID: 9730420,
	})
	if err != nil {
		t.Fatalf("send plain: %v", err)
	}
	plainMsg := extractSentMessage(t, plainRes)
	badGeoLiveEdit := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: plainMsg.ID}
	badGeoLiveEdit.SetMedia(&tg.InputMediaGeoLive{GeoPoint: &tg.InputGeoPoint{Lat: 31.2, Long: 121.4}})
	if _, err := callRPC(t, gw, s1, badGeoLiveEdit); err == nil || !tgerr.Is(err, "MEDIA_EDIT_INVALID") {
		t.Fatalf("expected 400 MEDIA_EDIT_INVALID editing text with InputMediaGeoLive, got %v", err)
	}
}

// TestRound27_Iter3_SecurityHardeningAllEdgeCases exercises all 6 Iteration 3 surgical security/privacy fixes:
// 1. Rejects TTL>0 on reused InputMediaPhoto/InputMediaDocument (400 MEDIA_TTL_INVALID), keeping victim permanent media intact.
// 2. Real ChannelsCreateChannel(Broadcast:true) + ChannelsEditPhoto + MessagesSetHistoryTTL preserve broadcast admin anonymity on MsgTypeService.
// 3. allow_cloud_drafts=false leaks ZERO draft via UpdatesGetChannelDifference(Pts:0) (UpdatesChannelDifferenceTooLong).
// 4. MessagesForwardMessages enforces effectiveAuditMsgType (Photo->PDF), allow_location_share/allow_contact_share, and group SendMedia/EmbedLinks.
// 5. Group EmbedLinks=true & SendPlain=true enforced on regular MessagesEditMessage (URL/www/TextURL/entities-only), MessagesSendMedia & MessagesSendMultiMedia captions.
// 6. StoriesSendStory & PhotosUpdateProfilePhoto block both pre-burn (403 CHAT_FORWARDS_RESTRICTED) and post-burn (400 FILE_REFERENCE_EXPIRED) view-once media reuse.
func TestRound27_Iter3_SecurityHardeningAllEdgeCases(t *testing.T) {
	gw, st, apiSrv := newRound27Gateway(t, "iter3.fdb.example")
	ctx := context.Background()

	sAdm, adm := signInTestSession(t, gw, 97400, "admin", "Admin123456!")
	s1, u1 := signInTestSession(t, gw, 97401, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 97402, "test02", "Test123456!")
	_ = adm

	u3 := &models.User{
		UID:      "u_r27_iter3_u3",
		Username: "r27_iter3_u3",
		Phone:    "13927004003",
		Nickname: "Iter3Member3",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("create u3: %v", err)
	}
	s3 := newTestLiveSession(u3.UID, 97403, 9740301)
	gw.bindSessionUser(ctx, s3, u3.UID)

	for _, pair := range [][2]string{{u1.UID, u2.UID}, {u1.UID, u3.UID}, {u2.UID, u3.UID}} {
		_ = st.AddFriend(ctx, pair[0], pair[1], "")
		_ = st.AddFriend(ctx, pair[1], pair[0], "")
	}

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	peerU3 := &tg.InputPeerUser{UserID: u3ID, AccessHash: gw.idMap.AccessHash("user", u3ID)}

	// ---- Fix 1: Block Cross-User Permanent Media Destruction via TTL-Wrap Reuse ----
	t.Run("1_TTLWrapReuseBlocked_VictimMediaIntact", func(t *testing.T) {
		normalPhotoFile := uploadTestPhotoPart(t, gw, s1, 974101, color.RGBA{R: 12, G: 134, B: 200, A: 255})
		photoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    &tg.InputMediaUploadedPhoto{File: normalPhotoFile},
			RandomID: 974102,
		})
		if err != nil {
			t.Fatalf("u1 send normal photo: %v", err)
		}
		photoMsg := extractSentMessage(t, photoRes)
		tgPhoto := photoMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		photoGoFID := gw.idMap.ResolveGoFileID(tgPhoto.ID)

		pdfBytes := []byte("%PDF-1.4\n1 0 obj <<>> endobj\n%%EOF\n")
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 974103, FilePart: 0, Bytes: pdfBytes}); err != nil {
			t.Fatalf("upload pdf: %v", err)
		}
		docRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer: peerU2,
			Media: &tg.InputMediaUploadedDocument{
				File:       &tg.InputFile{ID: 974103, Parts: 1, Name: "victim.pdf"},
				MimeType:   "application/pdf",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "victim.pdf"}},
			},
			RandomID: 974104,
		})
		if err != nil {
			t.Fatalf("u1 send normal pdf: %v", err)
		}
		docMsg := extractSentMessage(t, docRes)
		tgDoc := docMsg.Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
		docGoFID := gw.idMap.ResolveGoFileID(tgDoc.ID)

		// Attacker u2 attempts to TTL-wrap u1's permanent photo -> MUST fail 400 MEDIA_TTL_INVALID!
		ttlWrapPhoto := &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: tgPhoto.ID, AccessHash: tgPhoto.AccessHash}}
		ttlWrapPhoto.SetTTLSeconds(10)
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    ttlWrapPhoto,
			RandomID: 974105,
		}); err == nil || !tgerr.Is(err, "MEDIA_TTL_INVALID") {
			t.Fatalf("expected 400 MEDIA_TTL_INVALID on InputMediaPhoto TTL wrap, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesUploadMediaRequest{
			Peer:  peerU3,
			Media: ttlWrapPhoto,
		}); err == nil || !tgerr.Is(err, "MEDIA_TTL_INVALID") {
			t.Fatalf("expected 400 MEDIA_TTL_INVALID on MessagesUploadMedia(InputMediaPhoto) TTL wrap, got %v", err)
		}

		// Attacker u2 attempts to TTL-wrap u1's permanent PDF -> MUST fail 400 MEDIA_TTL_INVALID!
		ttlWrapDoc := &tg.InputMediaDocument{ID: &tg.InputDocument{ID: tgDoc.ID, AccessHash: tgDoc.AccessHash}}
		ttlWrapDoc.SetTTLSeconds(10)
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    ttlWrapDoc,
			RandomID: 974106,
		}); err == nil || !tgerr.Is(err, "MEDIA_TTL_INVALID") {
			t.Fatalf("expected 400 MEDIA_TTL_INVALID on InputMediaDocument TTL wrap, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesUploadMediaRequest{
			Peer:  peerU3,
			Media: ttlWrapDoc,
		}); err == nil || !tgerr.Is(err, "MEDIA_TTL_INVALID") {
			t.Fatalf("expected 400 MEDIA_TTL_INVALID on MessagesUploadMedia(InputMediaDocument) TTL wrap, got %v", err)
		}

		// Victim u1's original photo & PDF MUST remain 100% intact (UploadGetFile OK + REST 200 OK)!
		if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{
				ID:            tgPhoto.ID,
				AccessHash:    tgPhoto.AccessHash,
				FileReference: tgPhoto.FileReference,
				ThumbSize:     "y",
			},
			Offset: 0,
			Limit:  65536,
		}); err != nil {
			t.Fatalf("victim photo UploadGetFile failed after blocked TTL wrap: %v", err)
		}
		if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{
				ID:            tgDoc.ID,
				AccessHash:    tgDoc.AccessHash,
				FileReference: tgDoc.FileReference,
			},
			Offset: 0,
			Limit:  65536,
		}); err != nil {
			t.Fatalf("victim doc UploadGetFile failed after blocked TTL wrap: %v", err)
		}
		for label, fid := range map[string]string{"photo": photoGoFID, "doc": docGoFID} {
			signedURL := apiSrv.SignMediaURL(fid, "")
			rec := httptest.NewRecorder()
			apiSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, signedURL, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("expected victim %s REST 200 OK, got %d (%s)", label, rec.Code, rec.Body.String())
			}
			if burned, _ := st.IsTTLMediaBurned(ctx, fid); burned {
				t.Fatalf("victim %s must not be marked burned", label)
			}
		}

		// Non-TTL reuse still succeeds (no over-blocking)
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: tgPhoto.ID, AccessHash: tgPhoto.AccessHash}},
			RandomID: 974107,
		}); err != nil {
			t.Fatalf("expected normal non-TTL photo reuse to succeed, got %v", err)
		}
	})

	// ---- Fix 2: Real Broadcast Channel MsgTypeService Admin Anonymity ----
	t.Run("2_BroadcastChannelServiceMsgAdminAnonymity", func(t *testing.T) {
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowCreateChannel = true
		_ = st.UpdateSettings(ctx, settings)

		createReq := &tg.ChannelsCreateChannelRequest{
			Broadcast: true,
			Title:     "Iter3 Anonymous Broadcast",
			About:     "Privacy test broadcast",
		}
		createRes, err := callRPC(t, gw, s1, createReq)
		if err != nil {
			t.Fatalf("ChannelsCreateChannel(Broadcast:true): %v", err)
		}
		createUpds := createRes.(*tg.Updates)
		var bcCh *tg.Channel
		for _, c := range createUpds.Chats {
			if ch, ok := c.(*tg.Channel); ok {
				bcCh = ch
				break
			}
		}
		if bcCh == nil || !bcCh.Broadcast {
			t.Fatalf("expected broadcast *tg.Channel in create response, got %#v", createUpds.Chats)
		}
		// Creator MUST NOT appear in create response Users, and create service message MUST have Post=true, FromID=nil!
		for _, u := range createUpds.Users {
			if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
				t.Fatalf("ANONYMITY LEAK: ChannelsCreateChannel(Broadcast:true).Users exposed creator u1ID=%d", u1ID)
			}
		}
		var createSvc *tg.MessageService
		for _, u := range createUpds.Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if ms, ok := nm.Message.(*tg.MessageService); ok {
					createSvc = ms
				}
			}
		}
		if createSvc == nil || !createSvc.Post || createSvc.FromID != nil {
			t.Fatalf("ANONYMITY LEAK: expected create MessageService Post=true FromID=nil, got %#v", createSvc)
		}

		// Repeat identical ChannelsCreateChannel within dedup window -> dedup response MUST also preserve anonymity!
		dedupRes, err := callRPC(t, gw, s1, createReq)
		if err != nil {
			t.Fatalf("dedup ChannelsCreateChannel: %v", err)
		}
		dedupUpds := dedupRes.(*tg.Updates)
		for _, u := range dedupUpds.Users {
			if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
				t.Fatalf("ANONYMITY LEAK: dedup ChannelsCreateChannel.Users exposed creator u1ID=%d", u1ID)
			}
		}
		for _, u := range dedupUpds.Updates {
			if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if ms, ok := nm.Message.(*tg.MessageService); ok {
					if !ms.Post || ms.FromID != nil {
						t.Fatalf("ANONYMITY LEAK: dedup MessageService Post=%v FromID=%#v", ms.Post, ms.FromID)
					}
				}
			}
		}

		bcGID := gw.idMap.ResolveGroupID(ctx, st, bcCh.ID)
		_ = st.AddGroupMembers(ctx, bcGID, []string{u2.UID})
		bcInCh := &tg.InputChannel{ChannelID: bcCh.ID, AccessHash: bcCh.AccessHash}
		bcPeer := &tg.InputPeerChannel{ChannelID: bcCh.ID, AccessHash: bcCh.AccessHash}

		// Admin edits channel photo & history TTL -> creates additional MsgTypeService entries!
		chPhotoFile := uploadTestPhotoPart(t, gw, s1, 974201, color.RGBA{R: 220, G: 80, B: 40, A: 255})
		editPhoto := &tg.InputChatUploadedPhoto{}
		editPhoto.SetFile(chPhotoFile)
		if _, err := callRPC(t, gw, s1, &tg.ChannelsEditPhotoRequest{
			Channel: bcInCh,
			Photo:   editPhoto,
		}); err != nil {
			t.Fatalf("ChannelsEditPhoto on broadcast channel: %v", err)
		}
		if _, err := callRPC(t, gw, s1, &tg.MessagesSetHistoryTTLRequest{
			Peer:   bcPeer,
			Period: 86400,
		}); err != nil {
			t.Fatalf("MessagesSetHistoryTTL on broadcast channel: %v", err)
		}

		// Non-admin subscriber u2 fetches MessagesGetHistory -> EVERY MessageService must have Post=true, FromID=nil, and u1 absent from Users!
		histRes, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: bcPeer, Limit: 20})
		if err != nil {
			t.Fatalf("u2 MessagesGetHistory on broadcast channel: %v", err)
		}
		bcHist := histRes.(*tg.MessagesChannelMessages)
		svcCount := 0
		for _, mc := range bcHist.Messages {
			if ms, ok := mc.(*tg.MessageService); ok {
				svcCount++
				if !ms.Post || ms.FromID != nil {
					t.Fatalf("ANONYMITY LEAK in MessagesGetHistory: MessageService(%d, %T) has Post=%v FromID=%#v", ms.ID, ms.Action, ms.Post, ms.FromID)
				}
			}
		}
		if svcCount < 3 {
			t.Fatalf("expected >= 3 service messages (create, edit_photo, set_ttl), got %d", svcCount)
		}
		for _, u := range bcHist.Users {
			if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
				t.Fatalf("ANONYMITY LEAK: broadcast MessagesGetHistory.Users exposed admin u1ID=%d", u1ID)
			}
		}

		// Non-admin subscriber u2 fetches MessagesGetDialogs -> top message is MsgTypeService, must NOT leak admin u1ID!
		dlgRes, err := callRPC(t, gw, s2, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      50,
		})
		if err != nil {
			t.Fatalf("u2 MessagesGetDialogs: %v", err)
		}
		var dlgMsgs []tg.MessageClass
		switch d := dlgRes.(type) {
		case *tg.MessagesDialogs:
			dlgMsgs = d.Messages
		case *tg.MessagesDialogsSlice:
			dlgMsgs = d.Messages
		}
		for _, mc := range dlgMsgs {
			if ms, ok := mc.(*tg.MessageService); ok {
				if pch, okCh := ms.PeerID.(*tg.PeerChannel); okCh && pch.ChannelID == bcCh.ID {
					if !ms.Post || ms.FromID != nil {
						t.Fatalf("ANONYMITY LEAK in MessagesGetDialogs: broadcast MessageService has Post=%v FromID=%#v", ms.Post, ms.FromID)
					}
				}
			}
		}
		// Check PeerDialogs specifically for the broadcast channel (isolated from any DM dialogs u2 has with u1!)
		peerDlgRes, err := callRPC(t, gw, s2, &tg.MessagesGetPeerDialogsRequest{
			Peers: []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: bcPeer}},
		})
		if err != nil {
			t.Fatalf("u2 MessagesGetPeerDialogs(broadcast): %v", err)
		}
		peerDlgs := peerDlgRes.(*tg.MessagesPeerDialogs)
		for _, u := range peerDlgs.Users {
			if tu, ok := u.(*tg.User); ok && tu.ID == u1ID {
				t.Fatalf("ANONYMITY LEAK: broadcast MessagesGetPeerDialogs.Users exposed admin u1ID=%d", u1ID)
			}
		}
	})

	// ---- Fix 3: allow_cloud_drafts=false Draft Zero-Leak on UpdatesGetChannelDifference ----
	t.Run("3_AllowCloudDraftsFalse_GetChannelDifferenceZeroLeak", func(t *testing.T) {
		draftGrp := &models.Group{
			GroupID:     "g_r27_iter3_draft",
			Name:        "Iter3 Draft Group",
			Kind:        models.GroupKindGroup,
			OwnerUID:    u1.UID,
			MemberUIDs:  []string{u1.UID, u2.UID},
			MemberCount: 2,
			CreatedAt:   time.Now().Add(-time.Hour),
		}
		_ = st.CreateGroup(ctx, draftGrp)
		dChID := gw.idMap.RegisterGroup(draftGrp)
		dPeer := &tg.InputPeerChannel{ChannelID: dChID, AccessHash: gw.idMap.AccessHash("channel", dChID)}
		dInCh := &tg.InputChannel{ChannelID: dChID, AccessHash: gw.idMap.AccessHash("channel", dChID)}

		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowCloudDrafts = true
		_ = st.UpdateSettings(ctx, settings)

		if _, err := callRPC(t, gw, s2, &tg.MessagesSaveDraftRequest{
			Peer:    dPeer,
			Message: "group secret iter3 draft",
		}); err != nil {
			t.Fatalf("SaveDraft on group: %v", err)
		}

		// Disable allow_cloud_drafts and verify UpdatesGetChannelDifference(Pts:0) leaks ZERO draft!
		settings, _ = st.GetSettings(ctx)
		settings.Features.AllowCloudDrafts = false
		_ = st.UpdateSettings(ctx, settings)
		defer func() {
			s, _ := st.GetSettings(ctx)
			s.Features.AllowCloudDrafts = true
			_ = st.UpdateSettings(ctx, s)
		}()

		diffRes, err := callRPC(t, gw, s2, &tg.UpdatesGetChannelDifferenceRequest{
			Channel: dInCh,
			Filter:  &tg.ChannelMessagesFilterEmpty{},
			Pts:     0,
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("UpdatesGetChannelDifference(Pts:0): %v", err)
		}
		tooLong, ok := diffRes.(*tg.UpdatesChannelDifferenceTooLong)
		if !ok {
			t.Fatalf("expected *tg.UpdatesChannelDifferenceTooLong, got %T", diffRes)
		}
		if dlg, ok := tooLong.Dialog.(*tg.Dialog); ok {
			if dr, has := dlg.GetDraft(); has {
				if dm, okDM := dr.(*tg.DraftMessage); okDM && dm.Message != "" {
					t.Fatalf("DRAFT LEAK in UpdatesChannelDifferenceTooLong: leaked %q when allow_cloud_drafts=false", dm.Message)
				}
			}
		}
	})

	// ---- Fix 4: MessagesForwardMessages Effective MsgType (Photo->PDF), Geo/Contact Flags & Group SendMedia/EmbedLinks ----
	t.Run("4_ForwardMessages_EffectiveMsgType_GeoContact_FlagsAndGroupRights", func(t *testing.T) {
		fwdGrp := &models.Group{
			GroupID:     "g_r27_iter3_fwd",
			Name:        "Iter3 Forward Target Group",
			Kind:        models.GroupKindGroup,
			OwnerUID:    u1.UID,
			MemberUIDs:  []string{u1.UID, u2.UID},
			MemberCount: 2,
			CreatedAt:   time.Now().Add(-time.Hour),
		}
		_ = st.CreateGroup(ctx, fwdGrp)
		fChID := gw.idMap.RegisterGroup(fwdGrp)
		fPeer := &tg.InputPeerChannel{ChannelID: fChID, AccessHash: gw.idMap.AccessHash("channel", fChID)}

		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowSendImage = true
		settings.Features.AllowSendFile = true
		settings.Features.AllowLocationShare = true
		settings.Features.AllowContactShare = true
		settings.Features.AllowMessageEdit = true
		_ = st.UpdateSettings(ctx, settings)

		// u2 sends a Photo to u3, then edits it into a PDF Document
		phFile := uploadTestPhotoPart(t, gw, s2, 974401, color.RGBA{R: 50, G: 180, B: 90, A: 255})
		phRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaUploadedPhoto{File: phFile},
			Message:  "initial photo",
			RandomID: 974402,
		})
		if err != nil {
			t.Fatalf("u2 send photo: %v", err)
		}
		phMsg := extractSentMessage(t, phRes)

		if _, err := callRPC(t, gw, s2, &tg.UploadSaveFilePartRequest{
			FileID: 974403, FilePart: 0, Bytes: []byte("%PDF-1.4\n%%EOF\n"),
		}); err != nil {
			t.Fatalf("upload pdf for edit: %v", err)
		}
		editToPDF := &tg.MessagesEditMessageRequest{Peer: peerU3, ID: phMsg.ID}
		editToPDF.SetMedia(&tg.InputMediaUploadedDocument{
			File:       &tg.InputFile{ID: 974403, Parts: 1, Name: "edited.pdf"},
			MimeType:   "application/pdf",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "edited.pdf"}},
		})
		if _, err := callRPC(t, gw, s2, editToPDF); err != nil {
			t.Fatalf("edit photo->pdf: %v", err)
		}

		// u2 sends GeoPoint, Venue, Contact, and TextURL message to u3
		geoRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaGeoPoint{GeoPoint: &tg.InputGeoPoint{Lat: 31.23, Long: 121.47}},
			RandomID: 974404,
		})
		if err != nil {
			t.Fatalf("u2 send geo: %v", err)
		}
		geoMsg := extractSentMessage(t, geoRes)

		venueRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: peerU3,
			Media: &tg.InputMediaVenue{
				GeoPoint: &tg.InputGeoPoint{Lat: 31.24, Long: 121.48},
				Title:    "HQ",
				Address:  "Main St",
			},
			RandomID: 974405,
		})
		if err != nil {
			t.Fatalf("u2 send venue: %v", err)
		}
		venueMsg := extractSentMessage(t, venueRes)

		contactRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: peerU3,
			Media: &tg.InputMediaContact{
				PhoneNumber: "+15550001234",
				FirstName:   "Alice",
			},
			RandomID: 974406,
		})
		if err != nil {
			t.Fatalf("u2 send contact: %v", err)
		}
		contactMsg := extractSentMessage(t, contactRes)

		linkEntityReq := &tg.MessagesSendMessageRequest{
			Peer:     peerU3,
			Message:  "click here now",
			RandomID: 974407,
		}
		linkEntityReq.SetEntities([]tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: 0, Length: 10, URL: "https://forwarded-phish.example"},
		})
		linkEntityRes, err := callRPC(t, gw, s2, linkEntityReq)
		if err != nil {
			t.Fatalf("u2 send texturl msg: %v", err)
		}
		linkEntityMsg := extractSentMessage(t, linkEntityRes)

		// Disable allow_send_file, allow_location_share, allow_contact_share
		settings, _ = st.GetSettings(ctx)
		settings.Features.AllowSendFile = false
		settings.Features.AllowLocationShare = false
		settings.Features.AllowContactShare = false
		_ = st.UpdateSettings(ctx, settings)

		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: &tg.InputPeerSelf{}, ID: []int{phMsg.ID}, RandomID: []int64{974410},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_DOCS_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_DOCS_FORBIDDEN forwarding edited Photo->PDF when allow_send_file=false, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: &tg.InputPeerSelf{}, ID: []int{geoMsg.ID}, RandomID: []int64{974411},
		}); err == nil || !tgerr.Is(err, "LOCATION_SHARE_FORBIDDEN") {
			t.Fatalf("expected 403 LOCATION_SHARE_FORBIDDEN forwarding GeoPoint when allow_location_share=false, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: &tg.InputPeerSelf{}, ID: []int{venueMsg.ID}, RandomID: []int64{974412},
		}); err == nil || !tgerr.Is(err, "LOCATION_SHARE_FORBIDDEN") {
			t.Fatalf("expected 403 LOCATION_SHARE_FORBIDDEN forwarding Venue when allow_location_share=false, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: &tg.InputPeerSelf{}, ID: []int{contactMsg.ID}, RandomID: []int64{974413},
		}); err == nil || !tgerr.Is(err, "CONTACT_SHARE_FORBIDDEN") {
			t.Fatalf("expected 403 CONTACT_SHARE_FORBIDDEN forwarding Contact when allow_contact_share=false, got %v", err)
		}

		// Re-enable global flags; verify group SendMedia=true blocks forwarding Geo/Contact AND EmbedLinks=true blocks TextURL!
		settings, _ = st.GetSettings(ctx)
		settings.Features.AllowSendFile = true
		settings.Features.AllowLocationShare = true
		settings.Features.AllowContactShare = true
		_ = st.UpdateSettings(ctx, settings)

		if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         fPeer,
			BannedRights: tg.ChatBannedRights{SendMedia: true, EmbedLinks: true},
		}); err != nil {
			t.Fatalf("set group SendMedia+EmbedLinks banned rights: %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: fPeer, ID: []int{geoMsg.ID}, RandomID: []int64{974414},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_MEDIA_FORBIDDEN forwarding GeoPoint into SendMedia=true group, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: fPeer, ID: []int{contactMsg.ID}, RandomID: []int64{974415},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_MEDIA_FORBIDDEN forwarding Contact into SendMedia=true group, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: fPeer, ID: []int{linkEntityMsg.ID}, RandomID: []int64{974416},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN forwarding TextURL into EmbedLinks=true group, got %v", err)
		}

		// Forward Photo->PDF when allowed -> newAudit.MsgType MUST be MsgTypeFile with no stale edited_msg_type!
		fwdPDFRes, err := callRPC(t, gw, s2, &tg.MessagesForwardMessagesRequest{
			FromPeer: peerU3, ToPeer: &tg.InputPeerSelf{}, ID: []int{phMsg.ID}, RandomID: []int64{974417},
		})
		if err != nil {
			t.Fatalf("forward Photo->PDF when allowed: %v", err)
		}
		fwdPDFMsg := extractSentMessage(t, fwdPDFRes)
		fwdGoID := gw.idMap.ResolveGoMsgID(fwdPDFMsg.ID)
		fwdAudit, _ := st.GetAuditMessage(ctx, fwdGoID)
		if fwdAudit == nil || fwdAudit.MsgType != models.MsgTypeFile {
			t.Fatalf("expected forwarded Photo->PDF MsgType=MsgTypeFile(%d), got %+v", models.MsgTypeFile, fwdAudit)
		}
		if strings.Contains(fwdAudit.PayloadJSON, "edited_msg_type") {
			t.Fatalf("expected stale edited_msg_type stripped from forwarded payload, got %s", fwdAudit.PayloadJSON)
		}
	})

	// ---- Fix 5: Group EmbedLinks=true & SendPlain=true on Regular Edit, SendMedia & SendMultiMedia Captions ----
	t.Run("5_GroupEmbedLinksAndSendPlain_RegularEditAndMediaCaptions", func(t *testing.T) {
		edGrp := &models.Group{
			GroupID:     "g_r27_iter3_embed",
			Name:        "Iter3 EmbedLinks Group",
			Kind:        models.GroupKindGroup,
			OwnerUID:    u1.UID,
			MemberUIDs:  []string{u1.UID, u2.UID},
			MemberCount: 2,
			CreatedAt:   time.Now().Add(-time.Hour),
		}
		_ = st.CreateGroup(ctx, edGrp)
		eChID := gw.idMap.RegisterGroup(edGrp)
		ePeer := &tg.InputPeerChannel{ChannelID: eChID, AccessHash: gw.idMap.AccessHash("channel", eChID)}

		// u2 sends a clean plain text message and a clean photo before EmbedLinks is enabled
		cleanRes, err := callRPC(t, gw, s2, &tg.MessagesSendMessageRequest{
			Peer: ePeer, Message: "clean hello world", RandomID: 974501,
		})
		if err != nil {
			t.Fatalf("u2 send clean text: %v", err)
		}
		cleanMsg := extractSentMessage(t, cleanRes)

		cleanPhoto := uploadTestPhotoPart(t, gw, s2, 974502, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		cleanPhotoRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: ePeer, Media: &tg.InputMediaUploadedPhoto{File: cleanPhoto}, Message: "clean caption", RandomID: 974503,
		})
		if err != nil {
			t.Fatalf("u2 send clean photo: %v", err)
		}
		cleanPhotoMsg := extractSentMessage(t, cleanPhotoRes)

		// Enable group EmbedLinks=true
		if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         ePeer,
			BannedRights: tg.ChatBannedRights{EmbedLinks: true},
		}); err != nil {
			t.Fatalf("enable group EmbedLinks=true: %v", err)
		}

		// 5a. Regular MessagesEditMessage with https:// URL -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		editURL := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editURL.SetMessage("visit https://phish.example now")
		if _, err := callRPC(t, gw, s2, editURL); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on regular edit URL, got %v", err)
		}

		// 5b. Regular MessagesEditMessage with www. -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		editWWW := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editWWW.SetMessage("visit www.phish.example now")
		if _, err := callRPC(t, gw, s2, editWWW); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on regular edit www., got %v", err)
		}

		// 5c. Regular MessagesEditMessage with MessageEntityTextURL -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		editTextURL := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editTextURL.SetMessage("click here")
		editTextURL.SetEntities([]tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: 0, Length: 10, URL: "https://hidden-phish.example"},
		})
		if _, err := callRPC(t, gw, s2, editTextURL); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on regular edit TextURL, got %v", err)
		}

		// 5d. Entities-only MessagesEditMessage (Flags.Has(3) without Flags.Has(11)) -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		editEntsOnly := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editEntsOnly.SetEntities([]tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "https://entities-only.example"},
		})
		if _, err := callRPC(t, gw, s2, editEntsOnly); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on entities-only TextURL edit, got %v", err)
		}

		// 5e. Regular MessagesEditMessage on photo caption with URL -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		editCapURL := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanPhotoMsg.ID}
		editCapURL.SetMessage("caption https://phish.example")
		if _, err := callRPC(t, gw, s2, editCapURL); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on photo caption edit URL, got %v", err)
		}

		// 5f. Clean non-URL edit still succeeds!
		editClean := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editClean.SetMessage("still clean text")
		if _, err := callRPC(t, gw, s2, editClean); err != nil {
			t.Fatalf("expected clean non-URL edit to succeed, got %v", err)
		}

		// 5g. MessagesSendMedia caption URL AND TextURL -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		capPh1 := uploadTestPhotoPart(t, gw, s2, 974504, color.RGBA{R: 77, G: 88, B: 99, A: 255})
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     ePeer,
			Media:    &tg.InputMediaUploadedPhoto{File: capPh1},
			Message:  "check https://media-caption.example",
			RandomID: 974505,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on MessagesSendMedia caption URL, got %v", err)
		}
		capPh2 := uploadTestPhotoPart(t, gw, s2, 974506, color.RGBA{R: 77, G: 88, B: 99, A: 255})
		sendMediaTextURL := &tg.MessagesSendMediaRequest{
			Peer:     ePeer,
			Media:    &tg.InputMediaUploadedPhoto{File: capPh2},
			Message:  "click photo",
			RandomID: 974507,
		}
		sendMediaTextURL.SetEntities([]tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: 0, Length: 5, URL: "https://media-texturl.example"},
		})
		if _, err := callRPC(t, gw, s2, sendMediaTextURL); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on MessagesSendMedia caption TextURL, got %v", err)
		}

		// 5h. MessagesSendMultiMedia caption URL & TextURL -> 403 CHAT_SEND_WEBPAGE_FORBIDDEN
		albPh1 := uploadTestPhotoPart(t, gw, s2, 974508, color.RGBA{R: 11, G: 22, B: 33, A: 255})
		albPh2 := uploadTestPhotoPart(t, gw, s2, 974509, color.RGBA{R: 44, G: 55, B: 66, A: 255})
		albItem1 := tg.InputSingleMedia{
			Media:    &tg.InputMediaUploadedPhoto{File: albPh1},
			Message:  "album link",
			RandomID: 974510,
		}
		albItem1.SetEntities([]tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: 0, Length: 10, URL: "https://album-texturl.example"},
		})
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMultiMediaRequest{
			Peer: ePeer,
			MultiMedia: []tg.InputSingleMedia{
				albItem1,
				{Media: &tg.InputMediaUploadedPhoto{File: albPh2}, Message: "", RandomID: 974511},
			},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on MessagesSendMultiMedia caption TextURL, got %v", err)
		}

		// 5i. Group SendPlain=true blocks regular text MessagesEditMessage (both mutedAll -> CHAT_WRITE_FORBIDDEN and pure granular send_plain -> CHAT_SEND_PLAIN_FORBIDDEN)!
		if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         ePeer,
			BannedRights: tg.ChatBannedRights{SendPlain: true},
		}); err != nil {
			t.Fatalf("enable group SendPlain=true: %v", err)
		}
		editPlain := &tg.MessagesEditMessageRequest{Peer: ePeer, ID: cleanMsg.ID}
		editPlain.SetMessage("try editing while SendPlain=true")
		if _, err := callRPC(t, gw, s2, editPlain); err == nil || !tgerr.Is(err, "CHAT_WRITE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_WRITE_FORBIDDEN editing plain text while default SendPlain (mutedAll)=true, got %v", err)
		}
		if _, err := st.UpdateGroupDefaultBannedRights(ctx, edGrp.GroupID, false, `{"send_plain":true}`); err != nil {
			t.Fatalf("set granular send_plain=true: %v", err)
		}
		if _, err := callRPC(t, gw, s2, editPlain); err == nil || !tgerr.Is(err, "CHAT_SEND_PLAIN_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_PLAIN_FORBIDDEN editing plain text while granular send_plain=true, got %v", err)
		}
	})

	// ---- Fix 6: StoriesSendStory & PhotosUpdateProfilePhoto Pre-Burn & Post-Burn View-Once Reuse Block ----
	t.Run("6_StoriesAndProfilePhoto_TTLMediaReuseBlocked", func(t *testing.T) {
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowStories = true
		settings.Features.AllowChangeAvatar = true
		_ = st.UpdateSettings(ctx, settings)

		// u1 sends view-once photo AND view-once video doc to u2
		voPhFile := uploadTestPhotoPart(t, gw, s1, 974601, color.RGBA{R: 180, G: 30, B: 60, A: 255})
		voPhIn := &tg.InputMediaUploadedPhoto{File: voPhFile}
		voPhIn.SetTTLSeconds(10)
		voPhSend, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer: peerU2, Media: voPhIn, RandomID: 974602,
		})
		if err != nil {
			t.Fatalf("send view-once photo: %v", err)
		}
		voPhMsg := extractSentMessage(t, voPhSend)
		voPhObj := voPhMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)

		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID: 974603, FilePart: 0, Bytes: []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isomiter3-view-once-vid"),
		}); err != nil {
			t.Fatalf("upload view-once video: %v", err)
		}
		voDocIn := &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 974603, Parts: 1, Name: "vo.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 4, W: 16, H: 16},
				&tg.DocumentAttributeFilename{FileName: "vo.mp4"},
			},
		}
		voDocIn.SetTTLSeconds(10)
		voDocSend, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer: peerU2, Media: voDocIn, RandomID: 974604,
		})
		if err != nil {
			t.Fatalf("send view-once doc: %v", err)
		}
		voDocMsg := extractSentMessage(t, voDocSend)
		voDocObj := voDocMsg.Media.(*tg.MessageMediaDocument).Document.(*tg.Document)

		// Pre-burn: even admin CANNOT clone u1's view-once photo/doc into a Story -> 403 CHAT_FORWARDS_RESTRICTED!
		if _, err := callRPC(t, gw, sAdm, &tg.StoriesSendStoryRequest{
			Peer:         &tg.InputPeerSelf{},
			Media:        &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: voPhObj.ID, AccessHash: voPhObj.AccessHash}},
			PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			RandomID:     974605,
		}); err == nil || !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
			t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on admin pre-burn StoriesSendStory(Photo), got %v", err)
		}
		if _, err := callRPC(t, gw, sAdm, &tg.StoriesSendStoryRequest{
			Peer:         &tg.InputPeerSelf{},
			Media:        &tg.InputMediaDocument{ID: &tg.InputDocument{ID: voDocObj.ID, AccessHash: voDocObj.AccessHash}},
			PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			RandomID:     974606,
		}); err == nil || !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
			t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on admin pre-burn StoriesSendStory(Doc), got %v", err)
		}
		// Pre-burn: uploader u1 CANNOT set view-once photo as profile avatar -> 403 CHAT_FORWARDS_RESTRICTED!
		if _, err := callRPC(t, gw, s1, &tg.PhotosUpdateProfilePhotoRequest{
			ID: &tg.InputPhoto{ID: voPhObj.ID, AccessHash: voPhObj.AccessHash},
		}); err == nil || !tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED") {
			t.Fatalf("expected 403 CHAT_FORWARDS_RESTRICTED on pre-burn PhotosUpdateProfilePhoto, got %v", err)
		}

		// u2 burns BOTH view-once items!
		if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{
			ID: []int{voPhMsg.ID, voDocMsg.ID},
		}); err != nil {
			t.Fatalf("burn view-once items: %v", err)
		}

		// Post-burn: even uploader u1 CANNOT reuse burned photo/doc in StoriesSendStory or PhotosUpdateProfilePhoto -> 400 FILE_REFERENCE_EXPIRED!
		if _, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
			Peer:         &tg.InputPeerSelf{},
			Media:        &tg.InputMediaPhoto{ID: &tg.InputPhoto{ID: voPhObj.ID, AccessHash: voPhObj.AccessHash}},
			PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			RandomID:     974607,
		}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED on post-burn StoriesSendStory(Photo), got %v", err)
		}
		if _, err := callRPC(t, gw, s1, &tg.StoriesSendStoryRequest{
			Peer:         &tg.InputPeerSelf{},
			Media:        &tg.InputMediaDocument{ID: &tg.InputDocument{ID: voDocObj.ID, AccessHash: voDocObj.AccessHash}},
			PrivacyRules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			RandomID:     974608,
		}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED on post-burn StoriesSendStory(Doc), got %v", err)
		}
		if _, err := callRPC(t, gw, s1, &tg.PhotosUpdateProfilePhotoRequest{
			ID: &tg.InputPhoto{ID: voPhObj.ID, AccessHash: voPhObj.AccessHash},
		}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED on post-burn PhotosUpdateProfilePhoto, got %v", err)
		}
	})
}

func TestRound27_Iter4_SHA256DedupTTLIsolationAndGranularLinkGuards(t *testing.T) {
	gw, st, apiSrv := newRound27Gateway(t, "")
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 975001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 975002, "test02", "Test123456!")
	u3 := &models.User{
		UID:      "u_r27_iter4_u3",
		Username: "r27_iter4_u3",
		Phone:    "13927005003",
		Nickname: "Iter4Member3",
		Role:     models.RoleMember,
		Status:   "active",
	}
	if err := st.CreateUser(ctx, u3); err != nil {
		t.Fatalf("create u3: %v", err)
	}
	s3 := newTestLiveSession(u3.UID, 975003, 9750031)
	gw.bindSessionUser(ctx, s3, u3.UID)
	for _, pair := range [][2]string{{u1.UID, u2.UID}, {u2.UID, u1.UID}, {u1.UID, u3.UID}, {u3.UID, u1.UID}, {u2.UID, u3.UID}, {u3.UID, u2.UID}} {
		_ = st.AddFriend(ctx, pair[0], pair[1], "")
	}

	u1ID := gw.idMap.UserID(ctx, st, u1.UID)
	u2ID := gw.idMap.UserID(ctx, st, u2.UID)
	u3ID := gw.idMap.UserID(ctx, st, u3.UID)
	peerU1 := &tg.InputPeerUser{UserID: u1ID, AccessHash: gw.idMap.AccessHash("user", u1ID)}
	peerU2 := &tg.InputPeerUser{UserID: u2ID, AccessHash: gw.idMap.AccessHash("user", u2ID)}
	peerU3 := &tg.InputPeerUser{UserID: u3ID, AccessHash: gw.idMap.AccessHash("user", u3ID)}

	checkRESTStatus := func(t *testing.T, label, goFileID string, wantCode int) {
		t.Helper()
		signedURL := apiSrv.SignMediaURL(goFileID, "")
		rec := httptest.NewRecorder()
		apiSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, signedURL, nil))
		if rec.Code != wantCode {
			t.Fatalf("%s: expected REST status %d for file_id=%s, got %d (%s)", label, wantCode, goFileID, rec.Code, rec.Body.String())
		}
	}

	// ---- Fix 1 [P0]: SHA-256 Deduplication x View-Once TTL Mutual Isolation ----
	t.Run("1B_SHA256DedupTTLIsolation", func(t *testing.T) {
		// 1B-i: Permanent photo to u3 -> same-bytes view-once photo to u2 -> u2 burns -> u3's permanent photo stays OK!
		sharedJPEG1 := makeValidJPEGBytes(t, color.RGBA{R: 211, G: 44, B: 88, A: 255})
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975101, FilePart: 0, Bytes: sharedJPEG1}); err != nil {
			t.Fatalf("upload perm photo: %v", err)
		}
		permPhotoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975101, Parts: 1, Name: "perm1.jpg"}},
			RandomID: 975102,
		})
		if err != nil {
			t.Fatalf("send perm photo to u3: %v", err)
		}
		permPhoto := extractSentMessage(t, permPhotoRes).Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		permPhotoGoFID := gw.idMap.ResolveGoFileID(permPhoto.ID)

		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975103, FilePart: 0, Bytes: sharedJPEG1}); err != nil {
			t.Fatalf("upload same-bytes view-once photo: %v", err)
		}
		voPhotoIn := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975103, Parts: 1, Name: "vo1.jpg"}}
		voPhotoIn.SetTTLSeconds(10)
		voPhotoRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    voPhotoIn,
			RandomID: 975104,
		})
		if err != nil {
			t.Fatalf("send view-once photo to u2: %v", err)
		}
		voPhotoMsg := extractSentMessage(t, voPhotoRes)
		voPhoto := voPhotoMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		voPhotoGoFID := gw.idMap.ResolveGoFileID(voPhoto.ID)
		if voPhotoGoFID == permPhotoGoFID {
			t.Fatalf("1B-i: view-once photo deduplicated onto permanent file_id=%s!", permPhotoGoFID)
		}

		if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{voPhotoMsg.ID}}); err != nil {
			t.Fatalf("u2 burn view-once photo: %v", err)
		}
		// Burned view-once photo MUST be blocked (400 FILE_REFERENCE_EXPIRED / 410 Gone)
		if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: voPhoto.ID, AccessHash: voPhoto.AccessHash, FileReference: voPhoto.FileReference, ThumbSize: "y"},
			Offset:   0, Limit: 65536,
		}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED on burned view-once photo, got %v", err)
		}
		checkRESTStatus(t, "1B-i burned view-once photo", voPhotoGoFID, http.StatusGone)

		// u3's permanent photo MUST remain 100% intact (UploadGetFile OK & REST 200 OK)!
		if _, err := callRPC(t, gw, s3, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: permPhoto.ID, AccessHash: permPhoto.AccessHash, FileReference: permPhoto.FileReference, ThumbSize: "y"},
			Offset:   0, Limit: 65536,
		}); err != nil {
			t.Fatalf("1B-i: u3 permanent photo UploadGetFile failed after view-once burn: %v", err)
		}
		checkRESTStatus(t, "1B-i permanent photo intact", permPhotoGoFID, http.StatusOK)

		// 1B-ii: View-once photo to u2 -> u2 burns -> same-bytes normal permanent photo to u3 -> fresh file_id, OK!
		sharedJPEG2 := makeValidJPEGBytes(t, color.RGBA{R: 33, G: 199, B: 77, A: 255})
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975105, FilePart: 0, Bytes: sharedJPEG2}); err != nil {
			t.Fatalf("upload view-once photo 2: %v", err)
		}
		voPhoto2In := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975105, Parts: 1, Name: "vo2.jpg"}}
		voPhoto2In.SetTTLSeconds(10)
		voPhoto2Res, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    voPhoto2In,
			RandomID: 975106,
		})
		if err != nil {
			t.Fatalf("send view-once photo 2: %v", err)
		}
		voPhoto2Msg := extractSentMessage(t, voPhoto2Res)
		voPhoto2 := voPhoto2Msg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		voPhoto2GoFID := gw.idMap.ResolveGoFileID(voPhoto2.ID)
		if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{voPhoto2Msg.ID}}); err != nil {
			t.Fatalf("u2 burn view-once photo 2: %v", err)
		}

		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975107, FilePart: 0, Bytes: sharedJPEG2}); err != nil {
			t.Fatalf("upload normal photo 2 (same bytes): %v", err)
		}
		normPhoto2Res, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975107, Parts: 1, Name: "norm2.jpg"}},
			RandomID: 975108,
		})
		if err != nil {
			t.Fatalf("send normal photo 2 to u3: %v", err)
		}
		normPhoto2 := extractSentMessage(t, normPhoto2Res).Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		normPhoto2GoFID := gw.idMap.ResolveGoFileID(normPhoto2.ID)
		if normPhoto2GoFID == voPhoto2GoFID {
			t.Fatalf("1B-ii: normal photo deduplicated onto burned view-once file_id=%s!", voPhoto2GoFID)
		}
		if _, err := callRPC(t, gw, s3, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{ID: normPhoto2.ID, AccessHash: normPhoto2.AccessHash, FileReference: normPhoto2.FileReference, ThumbSize: "y"},
			Offset:   0, Limit: 65536,
		}); err != nil {
			t.Fatalf("1B-ii: u3 normal photo UploadGetFile failed: %v", err)
		}
		checkRESTStatus(t, "1B-ii normal photo alive", normPhoto2GoFID, http.StatusOK)

		// 1B-ii-legacy: Even if a legacy burned view-once MediaFile ALREADY has SHA256 indexed in store,
		// canReuseExisting MUST reject it so a subsequent normal upload gets a fresh healthy file_id!
		legacyJPEG := makeValidJPEGBytes(t, color.RGBA{R: 77, G: 11, B: 233, A: 255})
		legacySum := sha256.Sum256(legacyJPEG)
		legacyFID := "m_legacyburned0001"
		if err := os.WriteFile(filepath.Join(gw.mediaDirPath(), legacyFID+".jpg"), legacyJPEG, 0o644); err != nil {
			t.Fatalf("write legacy file: %v", err)
		}
		if err := st.SaveMediaFile(ctx, &models.MediaFile{
			FileID:      legacyFID,
			UploaderUID: u1.UID,
			Kind:        "image",
			FileName:    "legacy_vo.jpg",
			MimeType:    "image/jpeg",
			SizeBytes:   int64(len(legacyJPEG)),
			SHA256:      hex.EncodeToString(legacySum[:]),
			StorageKey:  legacyFID + ".jpg",
			CreatedAt:   time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatalf("save legacy media file: %v", err)
		}
		_ = st.MarkTTLMediaBurned(ctx, legacyFID, "msg_legacy_burned")
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975114, FilePart: 0, Bytes: legacyJPEG}); err != nil {
			t.Fatalf("upload normal photo matching legacy burned SHA256: %v", err)
		}
		freshFromLegacyRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU3,
			Media:    &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975114, Parts: 1, Name: "fresh_after_legacy.jpg"}},
			RandomID: 975115,
		})
		if err != nil {
			t.Fatalf("send normal photo after legacy burned SHA256: %v", err)
		}
		freshFromLegacyPhoto := extractSentMessage(t, freshFromLegacyRes).Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		freshFromLegacyGoFID := gw.idMap.ResolveGoFileID(freshFromLegacyPhoto.ID)
		if freshFromLegacyGoFID == legacyFID {
			t.Fatalf("1B-ii-legacy: canReuseExisting reused legacy burned file_id=%s!", legacyFID)
		}
		checkRESTStatus(t, "1B-ii-legacy fresh normal photo alive", freshFromLegacyGoFID, http.StatusOK)

		// 1B-iii: Permanent video to u3 -> same-bytes view-once video to u2 -> u2 burns -> u3's permanent video stays OK!
		sharedMP4 := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isomr27-iter4-dedup-isolation-video-payload")
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975109, FilePart: 0, Bytes: sharedMP4}); err != nil {
			t.Fatalf("upload perm video: %v", err)
		}
		permVidRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer: peerU3,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: 975109, Parts: 1, Name: "perm.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 3, W: 16, H: 16},
					&tg.DocumentAttributeFilename{FileName: "perm.mp4"},
				},
			},
			RandomID: 975110,
		})
		if err != nil {
			t.Fatalf("send perm video to u3: %v", err)
		}
		permVid := extractSentMessage(t, permVidRes).Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
		permVidGoFID := gw.idMap.ResolveGoFileID(permVid.ID)

		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975111, FilePart: 0, Bytes: sharedMP4}); err != nil {
			t.Fatalf("upload same-bytes view-once video: %v", err)
		}
		voVidIn := &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 975111, Parts: 1, Name: "vo.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 3, W: 16, H: 16},
				&tg.DocumentAttributeFilename{FileName: "vo.mp4"},
			},
		}
		voVidIn.SetTTLSeconds(10)
		voVidRes, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
			Peer:     peerU2,
			Media:    voVidIn,
			RandomID: 975112,
		})
		if err != nil {
			t.Fatalf("send view-once video to u2: %v", err)
		}
		voVidMsg := extractSentMessage(t, voVidRes)
		voVid := voVidMsg.Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
		voVidGoFID := gw.idMap.ResolveGoFileID(voVid.ID)
		if voVidGoFID == permVidGoFID {
			t.Fatalf("1B-iii: view-once video deduplicated onto permanent file_id=%s!", permVidGoFID)
		}

		if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{voVidMsg.ID}}); err != nil {
			t.Fatalf("u2 burn view-once video: %v", err)
		}
		if _, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{ID: voVid.ID, AccessHash: voVid.AccessHash, FileReference: voVid.FileReference},
			Offset:   0, Limit: 65536,
		}); err == nil || !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("expected 400 FILE_REFERENCE_EXPIRED on burned view-once video, got %v", err)
		}
		checkRESTStatus(t, "1B-iii burned view-once video", voVidGoFID, http.StatusGone)

		if _, err := callRPC(t, gw, s3, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{ID: permVid.ID, AccessHash: permVid.AccessHash, FileReference: permVid.FileReference},
			Offset:   0, Limit: 65536,
		}); err != nil {
			t.Fatalf("1B-iii: u3 permanent video UploadGetFile failed after view-once burn: %v", err)
		}
		checkRESTStatus(t, "1B-iii permanent video intact", permVidGoFID, http.StatusOK)

		// 1B-iv: MessagesUploadMedia with TTLSeconds>0 allocates distinct file_id & never taints permPhotoGoFID!
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 975113, FilePart: 0, Bytes: sharedJPEG1}); err != nil {
			t.Fatalf("uploadMedia TTL photo part: %v", err)
		}
		upTTLPhotoIn := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 975113, Parts: 1, Name: "up_vo.jpg"}}
		upTTLPhotoIn.SetTTLSeconds(10)
		upTTLRes, err := callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{Peer: peerU2, Media: upTTLPhotoIn})
		if err != nil {
			t.Fatalf("MessagesUploadMedia(TTL): %v", err)
		}
		upTTLPhoto := upTTLRes.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
		upTTLGoFID := gw.idMap.ResolveGoFileID(upTTLPhoto.ID)
		if upTTLGoFID == permPhotoGoFID {
			t.Fatalf("1B-iv: MessagesUploadMedia(TTL) deduplicated onto permanent file_id=%s!", permPhotoGoFID)
		}
		if err := gw.checkTTLMediaReuseBlocked(ctx, permPhotoGoFID); err != nil {
			t.Fatalf("1B-iv: permanent photo was tainted by MessagesUploadMedia(TTL): %v", err)
		}
	})

	// ---- Fix 2 [P1] & Fix 3 [P1]: QuickReply & Non-File InputMedia* Group EmbedLinks=true / SendMedia=true ----
	t.Run("2_3_QuickReplyAndNonFileInputMedia_EmbedLinksAndSendMedia", func(t *testing.T) {
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowQuickReplies = true
		settings.Features.AllowLocationShare = true
		settings.Features.AllowContactShare = true
		settings.Features.AllowTodoLists = true
		settings.Features.AllowCreatePoll = true
		settings.Features.AllowDiceGames = true
		_ = st.UpdateSettings(ctx, settings)

		grp := &models.Group{
			GroupID:     "g_r27_iter4_embed",
			Name:        "Iter4 Granular Rights Group",
			Kind:        models.GroupKindGroup,
			OwnerUID:    u1.UID,
			MemberUIDs:  []string{u1.UID, u2.UID},
			MemberCount: 2,
			CreatedAt:   time.Now().Add(-time.Hour),
		}
		_ = st.CreateGroup(ctx, grp)
		chID := gw.idMap.RegisterGroup(grp)
		gPeer := &tg.InputPeerChannel{ChannelID: chID, AccessHash: gw.idMap.AccessHash("channel", chID)}

		// Enable group EmbedLinks=true
		if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         gPeer,
			BannedRights: tg.ChatBannedRights{EmbedLinks: true},
		}); err != nil {
			t.Fatalf("set group EmbedLinks=true: %v", err)
		}

		// Fix 2: QuickReply URL blocked 403 CHAT_SEND_WEBPAGE_FORBIDDEN; clean QuickReply succeeds!
		qrLink := &models.QuickReply{ID: "qr_iter4_link", OwnerUID: u2.UID, Category: "mtproto", Title: "phish", Content: "click https://phishing.example now", CreatedAt: time.Now()}
		qrClean := &models.QuickReply{ID: "qr_iter4_clean", OwnerUID: u2.UID, Category: "mtproto", Title: "hi", Content: "clean quick reply hello", CreatedAt: time.Now()}
		_ = st.CreateQuickReply(ctx, qrLink)
		_ = st.CreateQuickReply(ctx, qrClean)
		sidLink := quickReplyShortcutID(qrLink.ID)
		sidClean := quickReplyShortcutID(qrClean.ID)

		if _, err := callRPC(t, gw, s2, &tg.MessagesSendQuickReplyMessagesRequest{
			Peer: gPeer, ShortcutID: sidLink, ID: []int{sidLink}, RandomID: []int64{975201},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on URL QuickReply, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendQuickReplyMessagesRequest{
			Peer: gPeer, ShortcutID: sidClean, ID: []int{sidClean}, RandomID: []int64{975202},
		}); err != nil {
			t.Fatalf("expected clean QuickReply to succeed in EmbedLinks=true group, got %v", err)
		}

		// Fix 3: Non-file InputMedia* EmbedLinks=true enforcement
		textURLEnt := []tg.MessageEntityClass{&tg.MessageEntityTextURL{Offset: 0, Length: 4, URL: "https://hidden.example"}}
		gp := &tg.InputGeoPoint{Lat: 31.2304, Long: 121.4737}

		// 3a. InputMediaVenue Title URL & Address URL
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     gPeer,
			Media:    &tg.InputMediaVenue{GeoPoint: gp, Title: "https://venue-title.example", Address: "1 Main St"},
			RandomID: 975203,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Venue title URL, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     gPeer,
			Media:    &tg.InputMediaVenue{GeoPoint: gp, Title: "Coffee Shop", Address: "www.venue-addr.example"},
			RandomID: 975204,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Venue address URL, got %v", err)
		}

		// 3b. InputMediaGeoPoint + MessageEntityTextURL & InputMediaGeoLive + MessageEntityTextURL
		geoReq := &tg.MessagesSendMediaRequest{Peer: gPeer, Media: &tg.InputMediaGeoPoint{GeoPoint: gp}, Message: "here", RandomID: 975205}
		geoReq.SetEntities(textURLEnt)
		if _, err := callRPC(t, gw, s2, geoReq); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on GeoPoint + TextURL, got %v", err)
		}
		geoLiveReq := &tg.MessagesSendMediaRequest{Peer: gPeer, Media: &tg.InputMediaGeoLive{GeoPoint: gp}, Message: "here", RandomID: 975206}
		geoLiveReq.SetEntities(textURLEnt)
		if _, err := callRPC(t, gw, s2, geoLiveReq); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on GeoLive + TextURL, got %v", err)
		}

		// 3c. InputMediaContact with URL in Vcard
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer:     gPeer,
			Media:    &tg.InputMediaContact{PhoneNumber: "+8613800001234", FirstName: "Bob", Vcard: "BEGIN:VCARD\nURL:https://vcard.example\nEND:VCARD"},
			RandomID: 975207,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Contact Vcard URL, got %v", err)
		}

		// 3d. InputMediaTodo + TextURL & InputMediaTodo item URL
		todoReq := &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaTodo{Todo: tg.TodoList{
				Title: tg.TextWithEntities{Text: "Tasks"},
				List:  []tg.TodoItem{{ID: 1, Title: tg.TextWithEntities{Text: "Do work"}}},
			}},
			Message:  "here",
			RandomID: 975208,
		}
		todoReq.SetEntities(textURLEnt)
		if _, err := callRPC(t, gw, s2, todoReq); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Todo + TextURL, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaTodo{Todo: tg.TodoList{
				Title: tg.TextWithEntities{Text: "Tasks"},
				List:  []tg.TodoItem{{ID: 1, Title: tg.TextWithEntities{Text: "Open https://todo-item.example"}}},
			}},
			RandomID: 975209,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Todo item URL, got %v", err)
		}

		// Clean InputMediaTodo succeeds when only EmbedLinks=true, and MessagesAppendTodoList URL is blocked!
		cleanTodoRes, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaTodo{Todo: tg.TodoList{
				Title:           tg.TextWithEntities{Text: "Clean Tasks"},
				OthersCanAppend: true,
				List:            []tg.TodoItem{{ID: 1, Title: tg.TextWithEntities{Text: "Buy milk"}}},
			}},
			RandomID: 975210,
		})
		if err != nil {
			t.Fatalf("expected clean Todo to succeed in EmbedLinks=true group, got %v", err)
		}
		cleanTodoMsg := extractSentMessage(t, cleanTodoRes)
		if _, err := callRPC(t, gw, s2, &tg.MessagesAppendTodoListRequest{
			Peer:  gPeer,
			MsgID: cleanTodoMsg.ID,
			List:  []tg.TodoItem{{ID: 2, Title: tg.TextWithEntities{Text: "check https://append-phish.example"}}},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN appending URL item to Todo, got %v", err)
		}

		// 3e. InputMediaPoll URL (question / answer / solution)
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaPoll{
				Poll: tg.Poll{
					Question: tg.TextWithEntities{Text: "Vote https://poll-q.example"},
					Answers: []tg.PollAnswerClass{
						&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Yes"}, Option: []byte("0")},
						&tg.PollAnswer{Text: tg.TextWithEntities{Text: "No"}, Option: []byte("1")},
					},
				},
			},
			RandomID: 975211,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Poll question URL, got %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaPoll{
				Poll: tg.Poll{
					Question: tg.TextWithEntities{Text: "Clean Question"},
					Answers: []tg.PollAnswerClass{
						&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Visit www.poll-ans.example"}, Option: []byte("0")},
						&tg.PollAnswer{Text: tg.TextWithEntities{Text: "No"}, Option: []byte("1")},
					},
				},
			},
			RandomID: 975212,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Poll answer URL, got %v", err)
		}
		solPoll := &tg.InputMediaPoll{
			Poll: tg.Poll{
				Quiz:     true,
				Question: tg.TextWithEntities{Text: "Quiz Question"},
				Answers: []tg.PollAnswerClass{
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "A"}, Option: []byte("0")},
					&tg.PollAnswer{Text: tg.TextWithEntities{Text: "B"}, Option: []byte("1")},
				},
			},
		}
		solPoll.SetCorrectAnswers([]int{0})
		solPoll.SetSolution("See https://poll-solution.example")
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer, Media: solPoll, RandomID: 975216,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Poll solution URL, got %v", err)
		}

		// 3f. InputMediaDice + TextURL
		diceReq := &tg.MessagesSendMediaRequest{Peer: gPeer, Media: &tg.InputMediaDice{Emoticon: "🎲"}, Message: "here", RandomID: 975213}
		diceReq.SetEntities(textURLEnt)
		if _, err := callRPC(t, gw, s2, diceReq); err == nil || !tgerr.Is(err, "CHAT_SEND_WEBPAGE_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_WEBPAGE_FORBIDDEN on Dice + TextURL, got %v", err)
		}

		// 3g. Group SendMedia=true blocks clean InputMediaTodo -> 403 CHAT_SEND_MEDIA_FORBIDDEN!
		if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
			Peer:         gPeer,
			BannedRights: tg.ChatBannedRights{SendMedia: true},
		}); err != nil {
			t.Fatalf("set group SendMedia=true: %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendMediaRequest{
			Peer: gPeer,
			Media: &tg.InputMediaTodo{Todo: tg.TodoList{
				Title: tg.TextWithEntities{Text: "Blocked Todo"},
				List:  []tg.TodoItem{{ID: 1, Title: tg.TextWithEntities{Text: "Item 1"}}},
			}},
			RandomID: 975214,
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_MEDIA_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_MEDIA_FORBIDDEN on InputMediaTodo when SendMedia=true, got %v", err)
		}

		// 3h. Granular send_plain=true also blocks clean QuickReply -> 403 CHAT_SEND_PLAIN_FORBIDDEN!
		if _, err := st.UpdateGroupDefaultBannedRights(ctx, grp.GroupID, false, `{"send_plain":true}`); err != nil {
			t.Fatalf("set granular send_plain=true: %v", err)
		}
		if _, err := callRPC(t, gw, s2, &tg.MessagesSendQuickReplyMessagesRequest{
			Peer: gPeer, ShortcutID: sidClean, ID: []int{sidClean}, RandomID: []int64{975215},
		}); err == nil || !tgerr.Is(err, "CHAT_SEND_PLAIN_FORBIDDEN") {
			t.Fatalf("expected 403 CHAT_SEND_PLAIN_FORBIDDEN on clean QuickReply when granular send_plain=true, got %v", err)
		}
	})

	// ---- Fix 4 [P2 Polish]: Broadcast MessagesSetChatTheme Admin Gate & MessagesSearch FromID Zero-Oracle ----
	t.Run("4_BroadcastSetChatThemeAndSearchFromIDHardening", func(t *testing.T) {
		settings, _ := st.GetSettings(ctx)
		settings.Features.AllowChatThemes = true
		_ = st.UpdateSettings(ctx, settings)

		bcGrp := &models.Group{
			GroupID:     "g_r27_iter4_bc",
			Name:        "Iter4 Broadcast",
			Kind:        models.GroupKindChannel,
			OwnerUID:    u1.UID,
			MemberUIDs:  []string{u1.UID, u2.UID},
			MemberCount: 2,
			CreatedAt:   time.Now().Add(-time.Hour),
		}
		_ = st.CreateGroup(ctx, bcGrp)
		bcID := gw.idMap.RegisterGroup(bcGrp)
		bcPeer := &tg.InputPeerChannel{ChannelID: bcID, AccessHash: gw.idMap.AccessHash("channel", bcID)}

		if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
			Peer: bcPeer, Message: "Official broadcast post 1", RandomID: 975301,
		}); err != nil {
			t.Fatalf("u1 broadcast post: %v", err)
		}

		// Non-admin u2 CANNOT call MessagesSetChatTheme on broadcast channel -> 403 CHAT_ADMIN_REQUIRED!
		if _, err := callRPC(t, gw, s2, &tg.MessagesSetChatThemeRequest{
			Peer:  bcPeer,
			Theme: &tg.InputChatTheme{Emoticon: "🔥"},
		}); err == nil || !tgerr.Is(err, "CHAT_ADMIN_REQUIRED") {
			t.Fatalf("expected 403 CHAT_ADMIN_REQUIRED for non-admin broadcast MessagesSetChatTheme, got %v", err)
		}
		// Owner u1 CAN call MessagesSetChatTheme on broadcast channel!
		if _, err := callRPC(t, gw, s1, &tg.MessagesSetChatThemeRequest{
			Peer:  bcPeer,
			Theme: &tg.InputChatTheme{Emoticon: "🔥"},
		}); err != nil {
			t.Fatalf("expected owner broadcast MessagesSetChatTheme to succeed, got %v", err)
		}

		// Non-admin u2 MessagesSearch with FromID=u1 vs FromID=u3 MUST BOTH return 0 (no admin-authorship oracle)!
		srU1Req := &tg.MessagesSearchRequest{Peer: bcPeer, Filter: &tg.InputMessagesFilterEmpty{}, Limit: 20}
		srU1Req.SetFromID(peerU1)
		srU1Obj, err := callRPC(t, gw, s2, srU1Req)
		if err != nil {
			t.Fatalf("u2 search broadcast FromID=u1: %v", err)
		}
		if n := len(srU1Obj.(*tg.MessagesChannelMessages).Messages); n != 0 {
			t.Fatalf("expected 0 results for non-admin broadcast MessagesSearch(FromID=u1), got %d", n)
		}
		srU3Req := &tg.MessagesSearchRequest{Peer: bcPeer, Filter: &tg.InputMessagesFilterEmpty{}, Limit: 20}
		srU3Req.SetFromID(peerU3)
		srU3Obj, err := callRPC(t, gw, s2, srU3Req)
		if err != nil {
			t.Fatalf("u2 search broadcast FromID=u3: %v", err)
		}
		if n := len(srU3Obj.(*tg.MessagesChannelMessages).Messages); n != 0 {
			t.Fatalf("expected 0 results for non-admin broadcast MessagesSearch(FromID=u3), got %d", n)
		}
		// Non-admin normal search (without FromID) still finds the broadcast post!
		srAllObj, err := callRPC(t, gw, s2, &tg.MessagesSearchRequest{
			Peer: bcPeer, Q: "Official broadcast post 1", Filter: &tg.InputMessagesFilterEmpty{}, Limit: 20,
		})
		if err != nil {
			t.Fatalf("u2 normal broadcast search: %v", err)
		}
		if n := len(srAllObj.(*tg.MessagesChannelMessages).Messages); n != 1 {
			t.Fatalf("expected 1 result for non-admin normal broadcast search, got %d", n)
		}
		// Owner u1 can still filter by FromID=u1
		srOwnerReq := &tg.MessagesSearchRequest{Peer: bcPeer, Filter: &tg.InputMessagesFilterEmpty{}, Limit: 20}
		srOwnerReq.SetFromID(peerU1)
		srOwnerObj, err := callRPC(t, gw, s1, srOwnerReq)
		if err != nil {
			t.Fatalf("owner search broadcast FromID=u1: %v", err)
		}
		if n := len(srOwnerObj.(*tg.MessagesChannelMessages).Messages); n == 0 {
			t.Fatalf("expected owner broadcast MessagesSearch(FromID=u1) to return posts, got 0")
		}
	})
}




