package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
)

type r28MTProtoFailStore struct {
	store.Store
	failAuthKeyLookup atomic.Bool
	failTTLChecked    atomic.Bool
	failGetSystemKV   atomic.Bool
	failGetSettings   atomic.Bool
	failProtForUser   atomic.Bool
	failMarkBurned    atomic.Bool
	failGlobalPrivacy  atomic.Bool
	failUserPrivacy    atomic.Bool
	failGetMediaFile   atomic.Bool
	failListUserGIFs   atomic.Bool
	failCanAccessMedia atomic.Bool
	saveMediaCalls     atomic.Int64

	hookMu             sync.Mutex
	onBeforeClaimSched func(schedID string)
}

func (f *r28MTProtoFailStore) SaveMediaFile(ctx context.Context, mf *models.MediaFile) error {
	f.saveMediaCalls.Add(1)
	return f.Store.SaveMediaFile(ctx, mf)
}

func (f *r28MTProtoFailStore) GetMTProtoAuthKey(ctx context.Context, authKeyID int64) (*models.MTProtoAuthKey, error) {
	if f.failAuthKeyLookup.Load() {
		return nil, errors.New("simulated pg transient outage")
	}
	return f.Store.GetMTProtoAuthKey(ctx, authKeyID)
}

func (f *r28MTProtoFailStore) IsTTLMediaBurned(ctx context.Context, fileID string) (bool, error) {
	if f.failTTLChecked.Load() {
		return false, errors.New("simulated ttl lookup outage")
	}
	return f.Store.IsTTLMediaBurned(ctx, fileID)
}

func (f *r28MTProtoFailStore) GetSystemKV(ctx context.Context, key string) (string, error) {
	if f.failGetSystemKV.Load() {
		return "", errors.New("simulated kv outage")
	}
	return f.Store.GetSystemKV(ctx, key)
}

func (f *r28MTProtoFailStore) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	if f.failGetSettings.Load() {
		return models.SystemSettings{}, errors.New("simulated settings outage")
	}
	return f.Store.GetSettings(ctx)
}

func (f *r28MTProtoFailStore) IsMediaFileProtectedForUser(ctx context.Context, uid, fileID string) (bool, error) {
	if f.failProtForUser.Load() {
		return false, errors.New("simulated media protect outage")
	}
	return f.Store.IsMediaFileProtectedForUser(ctx, uid, fileID)
}

func (f *r28MTProtoFailStore) MarkTTLMediaBurned(ctx context.Context, fileID, msgID string) error {
	if f.failMarkBurned.Load() {
		return errors.New("simulated burn write outage")
	}
	return f.Store.MarkTTLMediaBurned(ctx, fileID, msgID)
}

func (f *r28MTProtoFailStore) GetUserGlobalPrivacy(ctx context.Context, uid string) (models.GlobalPrivacySettings, error) {
	if f.failGlobalPrivacy.Load() {
		return models.GlobalPrivacySettings{}, errors.New("simulated global privacy outage")
	}
	return f.Store.GetUserGlobalPrivacy(ctx, uid)
}

func (f *r28MTProtoFailStore) GetUserPrivacySettings(ctx context.Context, uid string) (map[string]models.PrivacyRule, error) {
	if f.failUserPrivacy.Load() {
		return nil, errors.New("simulated privacy settings outage")
	}
	return f.Store.GetUserPrivacySettings(ctx, uid)
}

func (f *r28MTProtoFailStore) ClaimScheduledMessageByID(ctx context.Context, senderUID, id string) (*models.ScheduledMessage, error) {
	f.hookMu.Lock()
	fn := f.onBeforeClaimSched
	f.hookMu.Unlock()
	if fn != nil {
		fn(id)
	}
	return f.Store.ClaimScheduledMessageByID(ctx, senderUID, id)
}

func (f *r28MTProtoFailStore) GetMediaFile(ctx context.Context, fileID string) (*models.MediaFile, error) {
	if f.failGetMediaFile.Load() {
		return nil, errors.New("simulated media file lookup outage")
	}
	return f.Store.GetMediaFile(ctx, fileID)
}

func (f *r28MTProtoFailStore) ListUserGIFs(ctx context.Context, uid string, limit int) ([]models.SavedGIF, error) {
	if f.failListUserGIFs.Load() {
		return nil, errors.New("simulated list user gifs outage")
	}
	return f.Store.ListUserGIFs(ctx, uid, limit)
}

func (f *r28MTProtoFailStore) CanUserAccessMediaFile(ctx context.Context, uid, fileID string) (bool, error) {
	if f.failCanAccessMedia.Load() {
		return false, errors.New("simulated media access lookup outage")
	}
	return f.Store.CanUserAccessMediaFile(ctx, uid, fileID)
}

func makeR28SmallJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestRound28_SRVP001_BindTempAuthKeyThreeWaySplit(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	var permRaw, tempRaw, unknownPermRaw crypto.Key
	_, _ = rand.Read(permRaw[:])
	_, _ = rand.Read(tempRaw[:])
	_, _ = rand.Read(unknownPermRaw[:])
	permKey := permRaw.WithID()
	tempKey := tempRaw.WithID()
	unknownPermKey := unknownPermRaw.WithID()
	permID := int64(binary.LittleEndian.Uint64(permKey.ID[:]))
	tempID := int64(binary.LittleEndian.Uint64(tempKey.ID[:]))
	unknownPermID := int64(binary.LittleEndian.Uint64(unknownPermKey.ID[:]))

	gw.saveAuthKeyWithMeta(ctx, permKey, 0, false, 0)
	tempEntry := gw.saveAuthKeyWithMeta(ctx, tempKey, 0, true, int(time.Now().Unix())+86400)
	sess, _ := gw.ensureLiveSession(0x2800112233445566, tempEntry, nil)

	nonce := int64(0x1122334455667788)
	expiresAt := int(time.Now().Unix()) + 86400

	// 1. Confirmed absent perm key (lookupErr == nil && !ok) -> 400 ENCRYPTED_MESSAGE_INVALID!
	encUnknown, err := crypto.EncryptBindMessage(rand.Reader, unknownPermKey, time.Now().Unix()<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID,
		PermAuthKeyID: unknownPermID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage(unknown): %v", err)
	}
	_, err = callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    unknownPermID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encUnknown,
	})
	assertTGError(t, "unknown perm key", err, 400, "ENCRYPTED_MESSAGE_INVALID")

	// 2. Transient DB lookup error (using fresh uncached perm ID) -> 500 INTERNAL!
	var transientPermRaw crypto.Key
	_, _ = rand.Read(transientPermRaw[:])
	transientPermKey := transientPermRaw.WithID()
	transientPermID := int64(binary.LittleEndian.Uint64(transientPermKey.ID[:]))
	encTransient, err := crypto.EncryptBindMessage(rand.Reader, transientPermKey, (time.Now().Unix()+1)<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID,
		PermAuthKeyID: transientPermID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage(transient): %v", err)
	}
	failSt.failAuthKeyLookup.Store(true)
	_, err = callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    transientPermID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encTransient,
	})
	failSt.failAuthKeyLookup.Store(false)
	assertTGError(t, "transient DB error", err, 500, "INTERNAL")

	// 3. Valid perm key + post-decryption temp/session mismatch -> 400 TEMP_AUTH_KEY_EMPTY!
	encMismatch, err := crypto.EncryptBindMessage(rand.Reader, permKey, (time.Now().Unix()+1)<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID ^ 0x55AA,
		PermAuthKeyID: permID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage(mismatch): %v", err)
	}
	_, err = callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encMismatch,
	})
	assertTGError(t, "temp/session mismatch", err, 400, "TEMP_AUTH_KEY_EMPTY")

	// 4. Exact match -> BoolTrue!
	encOK, err := crypto.EncryptBindMessage(rand.Reader, permKey, (time.Now().Unix()+2)<<32, &crypto.BindAuthKeyInner{
		Nonce:         nonce,
		TempAuthKeyID: tempID,
		PermAuthKeyID: permID,
		TempSessionID: sess.SessionID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		t.Fatalf("EncryptBindMessage(ok): %v", err)
	}
	res, err := callRPC(t, gw, sess, &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    permID,
		Nonce:            nonce,
		ExpiresAt:        expiresAt,
		EncryptedMessage: encOK,
	})
	if err != nil {
		t.Fatalf("exact bindTempAuthKey failed: %v", err)
	}
	if _, ok := res.(*tg.BoolTrue); !ok {
		t.Fatalf("expected *tg.BoolTrue, got %T", res)
	}
}

func TestRound28_SRVP002_DiscussionGroupBidirectionalAndBanChecks(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928001, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 928002, "test02", "Test123456!")

	// Seed broadcast channel + discussion group with UNIDIRECTIONAL broken link first!
	const chID = "ch_r28_bidir"
	const discID = "g_r28_bidir"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 chID,
		Name:                    "Bidir Channel",
		OwnerUID:                u1.UID,
		Kind:                    models.GroupKindChannel,
		LinkedDiscussionGroupID: discID, // one-way only!
	})
	_ = st.AddGroupMembers(ctx, chID, []string{u1.UID, u2.UID})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:  discID,
		Name:     "Bidir Disc",
		OwnerUID: u1.UID,
		Kind:     models.GroupKindGroup,
	})
	_ = st.AddGroupMembers(ctx, discID, []string{u1.UID, u2.UID})

	postMsgID := "m_r28_ch_post_1"
	postTGID := gw.idMap.MsgID(postMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   postMsgID,
		ChannelID:   chID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"channel post"}`,
		TGMsgID:     postTGID,
	})
	// Discussion reply stored in discID tagged with postMsgID
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_disc_reply_1",
		ChannelID:   discID,
		ChannelType: models.ChannelTypeGroup,
		TopicID:     postMsgID,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"secret disc comment"}`,
	})

	tgChID := gw.idMap.GroupID(ctx, st, chID)
	inCh := &tg.InputChannel{ChannelID: tgChID, AccessHash: gw.idMap.AccessHash("channel", tgChID)}
	inPeerCh := &tg.InputPeerChannel{ChannelID: tgChID, AccessHash: gw.idMap.AccessHash("channel", tgChID)}

	// 1. Unidirectional link: getFullChannel omits LinkedChatID, getDiscussionMessage -> 400, getReplies omits disc comments!
	fullRes, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("getFullChannel (unidir): %v", err)
	}
	if lid, ok := fullRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).GetLinkedChatID(); ok && lid != 0 {
		t.Fatalf("SRV-P0-02: unidirectional link must not expose LinkedChatID, got %d", lid)
	}
	_, err = callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{Peer: inPeerCh, MsgID: postTGID})
	assertTGError(t, "unidirectional getDiscussionMessage", err, 400, "MSG_ID_INVALID")

	repRes, err := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: inPeerCh, MsgID: postTGID, Limit: 20})
	if err != nil {
		t.Fatalf("getReplies (unidir): %v", err)
	}
	if len(repRes.(*tg.MessagesChannelMessages).Messages) != 0 {
		t.Fatalf("SRV-P0-02: unidirectional link leaked discussion comments: %+v", repRes.(*tg.MessagesChannelMessages).Messages)
	}

	// 2. Establish bidirectional link, then BAN u2 in discID!
	chIDCopy := chID
	_, _ = st.UpdateGroupV34Settings(ctx, discID, nil, nil, &chIDCopy, nil, nil)
	_ = st.AddGroupBan(ctx, discID, u2.UID)

	fullBanned, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("getFullChannel (banned): %v", err)
	}
	if lid, ok := fullBanned.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).GetLinkedChatID(); ok && lid != 0 {
		t.Fatalf("SRV-P0-02: banned user must not see LinkedChatID, got %d", lid)
	}
	_, err = callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{Peer: inPeerCh, MsgID: postTGID})
	assertTGError(t, "banned user getDiscussionMessage", err, 403, "CHANNEL_PRIVATE")

	repBanned, err := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: inPeerCh, MsgID: postTGID, Limit: 20})
	if err != nil {
		t.Fatalf("getReplies (banned): %v", err)
	}
	if len(repBanned.(*tg.MessagesChannelMessages).Messages) != 0 {
		t.Fatalf("SRV-P0-02: banned user leaked discussion comments")
	}

	// 3. Unban u2 -> now getFullChannel exposes LinkedChatID and getDiscussionMessage & getReplies succeed!
	_ = st.RemoveGroupBan(ctx, discID, u2.UID)
	fullOK, err := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("getFullChannel (ok): %v", err)
	}
	if lid, ok := fullOK.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).GetLinkedChatID(); !ok || lid == 0 {
		t.Fatalf("expected valid LinkedChatID after bidirectional unban, got ok=%v lid=%d", ok, lid)
	}
	if _, err := callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{Peer: inPeerCh, MsgID: postTGID}); err != nil {
		t.Fatalf("getDiscussionMessage (ok): %v", err)
	}
	repOK, err := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: inPeerCh, MsgID: postTGID, Limit: 20})
	if err != nil || len(repOK.(*tg.MessagesChannelMessages).Messages) != 1 {
		t.Fatalf("expected 1 discussion comment for unbanned member, err=%v got=%d", err, len(repOK.(*tg.MessagesChannelMessages).Messages))
	}
	_ = s1
}

func TestRound28_SRVP003_SRV21_MTProtoBurnDerivativesWSAndFailClosed(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 928011, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 928012, "test02", "Test123456!")

	// Seed view-once message with primary + derivative URLs + nested item file_id.
	msgID := "m_r28_mt_ttl_1"
	tgMsgID := gw.idMap.MsgID(msgID)
	payloadBytes, _ := json.Marshal(map[string]any{
		"type":        models.MsgTypeImage,
		"message_id":  msgID,
		"from_uid":    u1.UID,
		"ttl_seconds": 10,
		"file_id":     "f_mt_main",
		"url":         "/api/v1/media/f_mt_main",
		"thumb_url":   "/api/v1/media/f_mt_thumb",
		"poster_url":  "/api/v1/media/f_mt_poster",
		"preview_url": "/api/v1/media/f_mt_prev",
		"items":       []any{map[string]any{"file_id": "f_mt_nested", "url": "/api/v1/media/f_mt_nested"}},
	})
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: string(payloadBytes),
		TGMsgID:     tgMsgID,
	})

	// Capture WS message.contents_read pushed by MTProto (origin="mtproto").
	var mu sync.Mutex
	var wsEvts []wshub.Event
	gw.hub.AddEventListener(func(_ []string, evt wshub.Event) {
		if evt.Type == "message.contents_read" {
			mu.Lock()
			wsEvts = append(wsEvts, evt)
			mu.Unlock()
		}
	})

	if _, err := callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{tgMsgID}}); err != nil {
		t.Fatalf("messages.readMessageContents failed: %v", err)
	}

	// 1. All 5 file IDs must be marked burned!
	for _, fid := range []string{"f_mt_main", "f_mt_thumb", "f_mt_poster", "f_mt_prev", "f_mt_nested"} {
		if burned, err := memSt.IsTTLMediaBurned(ctx, fid); err != nil || !burned {
			t.Fatalf("SRV-P0-03: expected derivative file %s burned, got burned=%v err=%v", fid, burned, err)
		}
	}

	// 2. SRV-21: is_edited MUST stay false!
	afterAudit, _ := memSt.GetAuditMessage(ctx, msgID)
	if afterAudit.IsEdited {
		t.Fatalf("SRV-21 regression: MTProto burn set is_edited=true")
	}
	if !bytes.Contains([]byte(afterAudit.PayloadJSON), []byte(`"ttl_read":true`)) ||
		bytes.Contains([]byte(afterAudit.PayloadJSON), []byte("f_mt_nested")) {
		t.Fatalf("expected ttl_read=true and nested media scrubbed, got %s", afterAudit.PayloadJSON)
	}

	// 3. WS event message.contents_read emitted with origin="mtproto" and burned=true!
	mu.Lock()
	foundWS := false
	for _, ev := range wsEvts {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		if p["message_id"] == msgID && p["origin"] == "mtproto" && p["burned"] == true && p["reader_uid"] == u2.UID {
			foundWS = true
		}
	}
	mu.Unlock()
	if !foundWS {
		t.Fatalf("expected WS message.contents_read(origin=mtproto, burned=true), got %d events", len(wsEvts))
	}

	// 4. upload.getFile on burned file -> 400 FILE_REFERENCE_EXPIRED; DB error -> 500 INTERNAL (fail-closed)!
	burnedDocID := gw.idMap.FileID("f_mt_main")
	_, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{
			ID:         burnedDocID,
			AccessHash: gw.idMap.AccessHash("doc", burnedDocID),
		},
		Limit: 4096,
	})
	assertTGError(t, "upload.getFile burned", err, 400, "FILE_REFERENCE_EXPIRED")

	failSt.failTTLChecked.Store(true)
	_, err = callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{
			ID:         burnedDocID,
			AccessHash: gw.idMap.AccessHash("doc", burnedDocID),
		},
		Limit: 4096,
	})
	assertTGError(t, "upload.getFile fail-closed DB error", err, 500, "INTERNAL")
	if err := gw.checkTTLMediaReuseBlocked(ctx, "f_mt_main"); err == nil {
		t.Fatalf("checkTTLMediaReuseBlocked must fail-closed on DB error")
	} else {
		assertTGError(t, "checkTTLMediaReuseBlocked fail-closed", err, 500, "INTERNAL")
	}
	failSt.failTTLChecked.Store(false)
}

func TestRound28_LIVE02_SixRPCsAndDecision5Quotas(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928021, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928022, "test02", "Test123456!")

	tgU2 := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}

	// ---- Decision #5 Quotas in help.getAppConfig ----
	kv := appConfigKV(t, gw, s1)
	if v, ok := kv["fdb_version"].(*tg.JSONString); !ok || v.Value != "4.6.19" {
		t.Fatalf("expected fdb_version=4.6.19, got %#v", kv["fdb_version"])
	}
	for k, want := range map[string]float64{
		"dialogs_pinned_limit_default":        20,
		"dialogs_pinned_limit_premium":        20,
		"dialogs_folder_pinned_limit_default": 20,
		"dialogs_folder_pinned_limit_premium": 20,
		"dialog_filters_limit_default":        20,
		"dialog_filters_limit_premium":        20,
		"dialog_filters_chats_limit_default":  200,
		"dialog_filters_chats_limit_premium":  200,
		"pm_read_date_expire_period":          604800,
	} {
		if num, ok := kv[k].(*tg.JSONNumber); !ok || num.Value != want {
			t.Fatalf("quota %s: expected %v, got %#v", k, want, kv[k])
		}
	}

	// ---- LIVE-02 #1: messages.getOutboxReadDate ----
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	freshMsgID := "m_r28_read_date_1"
	freshTGID := gw.idMap.MsgID(freshMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   freshMsgID,
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"did you read this?"}`,
		TGMsgID:     freshTGID,
		CreatedAt:   time.Now().UTC(),
	})
	// Unread -> 400 MESSAGE_NOT_READ_YET
	_, err := callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: freshTGID})
	assertTGError(t, "getOutboxReadDate unread", err, 400, "MESSAGE_NOT_READ_YET")

	// Mark read -> returns valid OutboxReadDate
	_ = st.RecordMessageRead(ctx, freshMsgID, dmKey, models.ChannelTypePerson, u2.UID)
	rdRes, err := callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: freshTGID})
	if err != nil {
		t.Fatalf("getOutboxReadDate read failed: %v", err)
	}
	if rd := rdRes.(*tg.OutboxReadDate); rd.Date <= 0 {
		t.Fatalf("expected positive OutboxReadDate.Date, got %d", rd.Date)
	}

	// Peer hides read marks -> 403 USER_PRIVACY_RESTRICTED
	_ = st.SetUserGlobalPrivacy(ctx, u2.UID, models.GlobalPrivacySettings{ShouldHideReadMarks: true})
	_, err = callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: freshTGID})
	assertTGError(t, "getOutboxReadDate peer hid read marks", err, 403, "USER_PRIVACY_RESTRICTED")
	_ = st.SetUserGlobalPrivacy(ctx, u2.UID, models.GlobalPrivacySettings{ShouldHideReadMarks: false})

	// Message older than 7 days -> 400 MESSAGE_TOO_OLD
	oldMsgID := "m_r28_read_date_old"
	oldTGID := gw.idMap.MsgID(oldMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   oldMsgID,
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"ancient"}`,
		TGMsgID:     oldTGID,
		CreatedAt:   time.Now().UTC().Add(-8 * 24 * time.Hour),
	})
	_, err = callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: oldTGID})
	assertTGError(t, "getOutboxReadDate >7d", err, 400, "MESSAGE_TOO_OLD")

	// ---- LIVE-02 #2: account.getWallPaper ----
	wpSlug := builtinWallpapers[0].Slug
	wpRes, err := callRPC(t, gw, s1, &tg.AccountGetWallPaperRequest{Wallpaper: &tg.InputWallPaperSlug{Slug: wpSlug}})
	if err != nil {
		t.Fatalf("account.getWallPaper(slug) failed: %v", err)
	}
	if wpNoFile, ok := wpRes.(*tg.WallPaperNoFile); !ok || wpNoFile.ID != builtinWallpapers[0].ID {
		t.Fatalf("unexpected account.getWallPaper response: %#v", wpRes)
	}
	_, err = callRPC(t, gw, s1, &tg.AccountGetWallPaperRequest{Wallpaper: &tg.InputWallPaperSlug{Slug: "nonexistent_slug"}})
	assertTGError(t, "account.getWallPaper invalid", err, 400, "WALLPAPER_INVALID")

	// ---- LIVE-02 #3: messages.getRecentLocations ----
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowLocationShare = true
	_ = st.UpdateSettings(ctx, sys)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r28_geolive_1",
		ChannelID:   dmKey,
		ChannelType: models.ChannelTypePerson,
		FromUID:     u2.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"media_kind":"geo_live","geo":{"lat":31.23,"long":121.47,"period":900}}`,
		CreatedAt:   time.Now().UTC(),
	})
	locRes, err := callRPC(t, gw, s1, &tg.MessagesGetRecentLocationsRequest{Peer: peerU2, Limit: 20})
	if err != nil {
		t.Fatalf("messages.getRecentLocations failed: %v", err)
	}
	if len(locRes.(*tg.MessagesMessages).Messages) != 1 {
		t.Fatalf("expected 1 live location message, got %d", len(locRes.(*tg.MessagesMessages).Messages))
	}
	sys.Features.AllowLocationShare = false
	_ = st.UpdateSettings(ctx, sys)
	locOff, err := callRPC(t, gw, s1, &tg.MessagesGetRecentLocationsRequest{Peer: peerU2, Limit: 20})
	if err != nil || len(locOff.(*tg.MessagesMessages).Messages) != 0 {
		t.Fatalf("expected 0 live locations when allow_location_share=false, got err=%v len=%d", err, len(locOff.(*tg.MessagesMessages).Messages))
	}

	// ---- LIVE-02 #4: channels.getAdminedPublicChannels ----
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "ch_pub_adm", Name: "Public Broadcast", OwnerUID: u1.UID, Kind: models.GroupKindChannel, PublicUsername: "r28pubchan"})
	_ = st.AddGroupMembers(ctx, "ch_pub_adm", []string{u1.UID})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_pub_adm", Name: "Public Supergroup", OwnerUID: u1.UID, Kind: models.GroupKindGroup, PublicUsername: "r28pubgrp"})
	_ = st.AddGroupMembers(ctx, "g_pub_adm", []string{u1.UID})
	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_priv_adm", Name: "Private Group", OwnerUID: u1.UID, Kind: models.GroupKindGroup})
	_ = st.AddGroupMembers(ctx, "g_priv_adm", []string{u1.UID})

	admAll, err := callRPC(t, gw, s1, &tg.ChannelsGetAdminedPublicChannelsRequest{})
	if err != nil {
		t.Fatalf("channels.getAdminedPublicChannels failed: %v", err)
	}
	if len(admAll.(*tg.MessagesChats).Chats) != 2 {
		t.Fatalf("expected 2 public admined channels/groups, got %d", len(admAll.(*tg.MessagesChats).Chats))
	}
	admPersonal, err := callRPC(t, gw, s1, &tg.ChannelsGetAdminedPublicChannelsRequest{ForPersonal: true})
	if err != nil || len(admPersonal.(*tg.MessagesChats).Chats) != 1 {
		t.Fatalf("expected 1 broadcast channel for ForPersonal=true, got err=%v len=%d", err, len(admPersonal.(*tg.MessagesChats).Chats))
	}

	// ---- LIVE-02 #5: help.saveAppLog ----
	logRes, err := callRPC(t, gw, s1, &tg.HelpSaveAppLogRequest{})
	if err != nil {
		t.Fatalf("help.saveAppLog failed: %v", err)
	}
	if _, ok := logRes.(*tg.BoolTrue); !ok {
		t.Fatalf("expected *tg.BoolTrue from help.saveAppLog, got %T", logRes)
	}

	// ---- LIVE-02 #6: channels.checkSearchPostsFlood ----
	floodRes, err := callRPC(t, gw, s1, &tg.ChannelsCheckSearchPostsFloodRequest{Query: "test"})
	if err != nil {
		t.Fatalf("channels.checkSearchPostsFlood failed: %v", err)
	}
	flood := floodRes.(*tg.SearchPostsFlood)
	if !flood.QueryIsFree || flood.TotalDaily != 100 || flood.Remains != 100 || flood.StarsAmount != 0 {
		t.Fatalf("unexpected SearchPostsFlood: %+v", flood)
	}
}

func TestRound28_SRV10_SRV11_SRV12_ScheduledEditTodoCloneAndAtomicRace(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928031, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928032, "test02", "Test123456!")

	tgU2 := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}

	// 1. SRV-10: Web A "sch_" scheduled message editable via MTProto AND gated on allow_message_edit!
	schID := "sch_r28_weba_1"
	schTGID := gw.idMap.MsgID(schID)
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          schID,
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"from web a"}`,
		SendAt:      time.Now().Add(2 * time.Hour),
		Status:      "pending",
		CreatedAt:   time.Now(),
	})

	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowMessageEdit = false
	_ = st.UpdateSettings(ctx, sys)

	editReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: schTGID}
	editReq.SetMessage("blocked edit")
	_, err := callRPC(t, gw, s1, editReq)
	assertTGError(t, "SRV-10 scheduled edit disabled", err, 403, "MESSAGE_EDIT_DISABLED_BY_ADMIN")

	sys.Features.AllowMessageEdit = true
	_ = st.UpdateSettings(ctx, sys)
	editReq2 := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: schTGID}
	editReq2.SetMessage("edited web a sch_ msg")
	if _, err := callRPC(t, gw, s1, editReq2); err != nil {
		t.Fatalf("SRV-10 editing sch_ scheduled message failed: %v", err)
	}
	smAfter, _ := st.GetScheduledMessage(ctx, schID)
	if !bytes.Contains([]byte(smAfter.PayloadJSON), []byte("edited web a sch_ msg")) {
		t.Fatalf("expected updated sch_ payload, got %s", smAfter.PayloadJSON)
	}

	// 2. SRV-12: Re-check disabled feature flags on sendScheduledMessages!
	diceSchedID := "sched_r28_dice_1"
	diceTGID := gw.idMap.MsgID(diceSchedID)
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          diceSchedID,
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":12,"emoji":"🎲","value":5}`,
		SendAt:      time.Now().Add(2 * time.Hour),
		Status:      "pending",
		CreatedAt:   time.Now(),
	})
	sys.Features.AllowDiceGames = false
	_ = st.UpdateSettings(ctx, sys)
	_, err = callRPC(t, gw, s1, &tg.MessagesSendScheduledMessagesRequest{Peer: peerU2, ID: []int{diceTGID}})
	assertTGError(t, "SRV-12 sendScheduledMessages dice disabled", err, 403, "CHAT_SEND_GAMES_FORBIDDEN")

	// 3. SRV-11 + SRV-12 Concurrent Atomic Race: 8 goroutines calling sendScheduledMessages on a scheduled TodoList ->
	//    EXACTLY 1 delivered message AND cloned todo_lists row exists under the new message_id!
	origTodoID := "m_r28_sched_todo_orig"
	origTodo := &models.TodoList{
		MessageID:   origTodoID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		CreatorUID:  u1.UID,
		Title:       "MTProto 定时待办",
		Items:       []models.TodoItem{{ItemID: 1, Title: "步骤一"}},
	}
	_ = st.CreateTodoList(ctx, origTodo)
	todoSchedPayload, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeTodoList,
		"message_id": origTodoID,
		"text":       "📋 MTProto 定时待办",
		"todo":       origTodo,
	})
	todoSchedID := "sched_r28_todo_race"
	todoSchedTGID := gw.idMap.MsgID(todoSchedID)
	_ = st.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID:          todoSchedID,
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: string(todoSchedPayload),
		SendAt:      time.Now().Add(2 * time.Hour),
		Status:      "pending",
		CreatedAt:   time.Now(),
	})

	const workers = 8
	var deliveredCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			res, err := callRPC(t, gw, s1, &tg.MessagesSendScheduledMessagesRequest{Peer: peerU2, ID: []int{todoSchedTGID}})
			if err == nil {
				if upds, ok := res.(*tg.Updates); ok && len(upds.Updates) > 0 {
					deliveredCount.Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if deliveredCount.Load() != 1 {
		t.Fatalf("SRV-12 race violation: expected exactly 1 goroutine to deliver scheduled message, got %d", deliveredCount.Load())
	}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	msgs, _ := st.ListChannelMessages(ctx, dmKey, models.ChannelTypePerson, 20)
	var todoDeliveredID string
	for _, m := range msgs {
		if m.MsgType == models.MsgTypeTodoList {
			todoDeliveredID = m.MessageID
		}
	}
	if todoDeliveredID == "" {
		t.Fatalf("SRV-11: delivered scheduled todo message not found in audit logs")
	}
	clonedSchedTodo, err := st.GetTodoList(ctx, todoDeliveredID)
	if err != nil || clonedSchedTodo == nil || clonedSchedTodo.Title != "MTProto 定时待办" {
		t.Fatalf("SRV-11: expected cloned todo_lists row for scheduled delivery %s, got %+v err=%v", todoDeliveredID, clonedSchedTodo, err)
	}

	// 4. SRV-11: Forward TodoList via MTProto -> creates independent cloned todo_lists row!
	deliveredTGID := gw.idMap.MsgID(todoDeliveredID)
	fwdRes, err := callRPC(t, gw, s1, &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2,
		ToPeer:   &tg.InputPeerSelf{},
		ID:       []int{deliveredTGID},
		RandomID: []int64{9283301},
	})
	if err != nil {
		t.Fatalf("forward TodoList failed: %v", err)
	}
	var fwdTGID int
	for _, u := range fwdRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewMessage); ok {
			if m, ok2 := nm.Message.(*tg.Message); ok2 {
				fwdTGID = m.ID
			}
		}
	}
	fwdGoID := gw.idMap.ResolveGoMsgID(fwdTGID)
	clonedFwdTodo, err := st.GetTodoList(ctx, fwdGoID)
	if err != nil || clonedFwdTodo == nil || clonedFwdTodo.Title != "MTProto 定时待办" {
		t.Fatalf("SRV-11: expected cloned todo_lists row for forwarded todo %s, got %+v err=%v", fwdGoID, clonedFwdTodo, err)
	}
}

func TestRound28_SRV14_W14_SRV18_SRV20_FlagsVideoNoteAndForwardScheduleDate(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928041, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928042, "test02", "Test123456!")

	tgU2 := gw.idMap.UserID(ctx, st, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}

	// 1. Contract W1-4: allow_video_notes=true && allow_send_video=false -> round video SUCCEEDS, regular video FAILS!
	sys, _ := st.GetSettings(ctx)
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = false
	_ = st.UpdateSettings(ctx, sys)

	mp4Bytes := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 9284001, FilePart: 0, Bytes: mp4Bytes})
	roundDoc := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: 9284001, Parts: 1, Name: "round.mp4"},
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{RoundMessage: true, Duration: 3, W: 384, H: 384},
		},
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: roundDoc, RandomID: 9284101}); err != nil {
		t.Fatalf("W1-4: round video note MUST succeed when allow_video_notes=true && allow_send_video=false: %v", err)
	}
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 9284002, FilePart: 0, Bytes: mp4Bytes})
	regularDoc := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: 9284002, Parts: 1, Name: "normal.mp4"},
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{RoundMessage: false, Duration: 3, W: 640, H: 360},
		},
	}
	_, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: regularDoc, RandomID: 9284102})
	assertTGError(t, "W1-4 regular video blocked when allow_send_video=false", err, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

	// 2. SRV-14: allow_forum_topics, allow_auto_delete, allow_clear_history
	sys.Features.AllowForumTopics = false
	sys.Features.AllowAutoDelete = false
	sys.Features.AllowClearHistory = false
	sys.Features.AllowStories = false
	sys.Features.AllowSharedFolders = false
	sys.Features.AllowQuickReplies = false
	_ = st.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, s1, &tg.ChannelsCreateChannelRequest{Title: "Blocked Forum", Megagroup: true, Forum: true})
	assertTGError(t, "SRV-14 create forum channel", err, 403, "FORUM_TOPICS_DISABLED_BY_ADMIN")

	jpgBytes := makeR28SmallJPEG(t)
	_, _ = callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{FileID: 9284003, FilePart: 0, Bytes: jpgBytes})
	ttlPhoto := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 9284003, Parts: 1, Name: "ttl.jpg"}}
	ttlPhoto.SetTTLSeconds(10)
	_, err = callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{Peer: peerU2, Media: ttlPhoto, RandomID: 9284103})
	assertTGError(t, "SRV-14 sendMedia TTL photo", err, 403, "AUTO_DELETE_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{Peer: peerU2, Media: ttlPhoto})
	assertTGError(t, "SRV-14 uploadMedia TTL photo", err, 403, "AUTO_DELETE_DISABLED_BY_ADMIN")

	_, err = callRPC(t, gw, s1, &tg.MessagesDeleteSavedHistoryRequest{Peer: &tg.InputPeerSelf{}})
	assertTGError(t, "SRV-14 deleteSavedHistory", err, 403, "CLEAR_HISTORY_DISABLED_BY_ADMIN")

	// 3. SRV-18 & SRV-20 secondary gates
	_, err = callRPC(t, gw, s1, &tg.StoriesTogglePinnedRequest{Peer: &tg.InputPeerSelf{}, ID: []int{1}, Pinned: true})
	assertTGError(t, "SRV-18 StoriesTogglePinned", err, 403, "STORIES_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.StoriesReadStoriesRequest{Peer: peerU2, MaxID: 1})
	assertTGError(t, "SRV-20 StoriesReadStories", err, 403, "STORIES_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.StoriesIncrementStoryViewsRequest{Peer: peerU2, ID: []int{1}})
	assertTGError(t, "SRV-20 StoriesIncrementStoryViews", err, 403, "STORIES_DISABLED_BY_ADMIN")
	if archRes, aErr := callRPC(t, gw, s1, &tg.StoriesGetStoriesArchiveRequest{Peer: &tg.InputPeerSelf{}}); aErr != nil || len(archRes.(*tg.StoriesStories).Stories) != 0 {
		t.Fatalf("SRV-20 StoriesGetStoriesArchive expected empty, got err=%v", aErr)
	}
	if vwRes, vErr := callRPC(t, gw, s1, &tg.StoriesGetStoriesViewsRequest{Peer: peerU2, ID: []int{1}}); vErr != nil || len(vwRes.(*tg.StoriesStoryViews).Views) != 0 {
		t.Fatalf("SRV-20 StoriesGetStoriesViews expected empty, got err=%v", vErr)
	}
	if vlRes, vlErr := callRPC(t, gw, s1, &tg.StoriesGetStoryViewsListRequest{Peer: peerU2, ID: 1}); vlErr != nil || len(vlRes.(*tg.StoriesStoryViewsList).Views) != 0 {
		t.Fatalf("SRV-20 StoriesGetStoryViewsList expected empty, got err=%v", vlErr)
	}

	_, err = callRPC(t, gw, s1, &tg.ChatlistsCheckChatlistInviteRequest{Slug: "any"})
	assertTGError(t, "SRV-20 ChatlistsCheckChatlistInvite", err, 403, "SHARED_FOLDERS_DISABLED_BY_ADMIN")

	_ = st.CreateQuickReply(ctx, &models.QuickReply{ID: "qr_r28_1", OwnerUID: u1.UID, Title: "hi", Content: "hello"})
	qrRes, err := callRPC(t, gw, s1, &tg.MessagesGetQuickReplyMessagesRequest{})
	if err != nil || len(qrRes.(*tg.MessagesMessages).Messages) != 0 {
		t.Fatalf("SRV-20 MessagesGetQuickReplyMessages expected empty when disabled, got err=%v len=%d", err, len(qrRes.(*tg.MessagesMessages).Messages))
	}

	_ = st.CreateGroup(ctx, &models.Group{GroupID: "g_r28_forum", Name: "Forum", OwnerUID: u1.UID, Kind: models.GroupKindForum})
	_ = st.AddGroupMembers(ctx, "g_r28_forum", []string{u1.UID})
	tgForumID := gw.idMap.GroupID(ctx, st, "g_r28_forum")
	peerForum := &tg.InputPeerChannel{ChannelID: tgForumID, AccessHash: gw.idMap.AccessHash("channel", tgForumID)}
	_, err = callRPC(t, gw, s1, &tg.MessagesEditForumTopicRequest{Peer: peerForum, TopicID: 1})
	assertTGError(t, "SRV-20 MessagesEditForumTopic", err, 403, "FORUM_TOPICS_DISABLED_BY_ADMIN")
	_, err = callRPC(t, gw, s1, &tg.MessagesUpdatePinnedForumTopicRequest{Peer: peerForum, TopicID: 1, Pinned: true})
	assertTGError(t, "SRV-20 MessagesUpdatePinnedForumTopic", err, 403, "FORUM_TOPICS_DISABLED_BY_ADMIN")

	// 4. SRV-20: messages.forwardMessages honors ScheduleDate!
	srcMsgID := "m_r28_fwd_sched_src"
	srcTGID := gw.idMap.MsgID(srcMsgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   srcMsgID,
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"forward me later"}`,
		TGMsgID:     srcTGID,
	})
	futureTS := int(time.Now().Add(2 * time.Hour).Unix())

	sys.Features.AllowScheduledMessages = false
	_ = st.UpdateSettings(ctx, sys)
	fwdSchedBlocked := &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2, ToPeer: peerU2, ID: []int{srcTGID}, RandomID: []int64{9284901},
	}
	fwdSchedBlocked.SetScheduleDate(futureTS)
	_, err = callRPC(t, gw, s1, fwdSchedBlocked)
	assertTGError(t, "SRV-20 forward ScheduleDate disabled", err, 403, "SCHEDULE_DISABLED_BY_ADMIN")

	sys.Features.AllowScheduledMessages = true
	_ = st.UpdateSettings(ctx, sys)
	fwdSchedOK := &tg.MessagesForwardMessagesRequest{
		FromPeer: peerU2, ToPeer: peerU2, ID: []int{srcTGID}, RandomID: []int64{9284902},
	}
	fwdSchedOK.SetScheduleDate(futureTS)
	fwdSchedRes, err := callRPC(t, gw, s1, fwdSchedOK)
	if err != nil {
		t.Fatalf("SRV-20 forward ScheduleDate failed: %v", err)
	}
	foundNewSched := false
	for _, u := range fwdSchedRes.(*tg.Updates).Updates {
		if _, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			foundNewSched = true
		}
	}
	if !foundNewSched {
		t.Fatalf("SRV-20 expected UpdateNewScheduledMessage from scheduled forward, got %+v", fwdSchedRes.(*tg.Updates).Updates)
	}
}

func TestRound28_Iter2_SRVP002_RealCommentLeakAuditAll5MTProtoSites(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928601, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 928602, "test02", "Test123456!")

	const chID = "ch_r28_i2_leak"
	const discID = "g_r28_i2_leak"
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 chID,
		Name:                    "Iter2 Broadcast",
		OwnerUID:                u1.UID,
		Kind:                    models.GroupKindChannel,
		LinkedDiscussionGroupID: discID,
	})
	_ = st.AddGroupMembers(ctx, chID, []string{u1.UID, u2.UID})
	_ = st.CreateGroup(ctx, &models.Group{
		GroupID:                 discID,
		Name:                    "Iter2 Discussion",
		OwnerUID:                u1.UID,
		Kind:                    models.GroupKindGroup,
		LinkedDiscussionGroupID: chID,
	})
	_ = st.AddGroupMembers(ctx, discID, []string{u1.UID, u2.UID})

	tgChID := gw.idMap.GroupID(ctx, st, chID)
	tgDiscID := gw.idMap.GroupID(ctx, st, discID)
	inCh := &tg.InputChannel{ChannelID: tgChID, AccessHash: gw.idMap.AccessHash("channel", tgChID)}
	peerCh := &tg.InputPeerChannel{ChannelID: tgChID, AccessHash: gw.idMap.AccessHash("channel", tgChID)}
	peerDisc := &tg.InputPeerChannel{ChannelID: tgDiscID, AccessHash: gw.idMap.AccessHash("channel", tgDiscID)}

	// Send real MTProto broadcast post + real MTProto discussion reply (populates BOTH disc audit & channel_comments!).
	postRes, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerCh,
		Message:  "Iter2 Official Post",
		RandomID: 9286101,
	})
	if err != nil {
		t.Fatalf("broadcast post failed: %v", err)
	}
	postMsg := extractSentMessage(t, postRes)
	postGoID := gw.idMap.ResolveGoMsgID(postMsg.ID)

	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerDisc,
		Message:  "CONFIDENTIAL DISCUSSION COMMENT",
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: postMsg.ID},
		RandomID: 9286102,
	}); err != nil {
		t.Fatalf("discussion reply failed: %v", err)
	}
	cmts, _ := st.ListChannelComments(ctx, postGoID, 50)
	if len(cmts) != 1 {
		t.Fatalf("expected real MTProto reply to populate channel_comments (1), got %d", len(cmts))
	}

	assertZeroLeaks := func(label string, expectDiscErrCode int, expectDiscErrType string) {
		t.Helper()
		fullObj, fErr := callRPC(t, gw, s2, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
		if fErr != nil {
			t.Fatalf("%s getFullChannel: %v", label, fErr)
		}
		full := fullObj.(*tg.MessagesChatFull)
		if lid, ok := full.FullChat.(*tg.ChannelFull).GetLinkedChatID(); ok && lid != 0 {
			t.Fatalf("%s LEAK: ChannelFull.LinkedChatID=%d", label, lid)
		}
		if bChat, ok := full.Chats[0].(*tg.Channel); !ok || bChat.HasLink {
			t.Fatalf("%s LEAK: Channel.HasLink=%v (expected false)", label, bChat.HasLink)
		}
		_, dErr := callRPC(t, gw, s2, &tg.MessagesGetDiscussionMessageRequest{Peer: peerCh, MsgID: postMsg.ID})
		assertTGError(t, label+" getDiscussionMessage", dErr, expectDiscErrCode, expectDiscErrType)

		repObj, rErr := callRPC(t, gw, s2, &tg.MessagesGetRepliesRequest{Peer: peerCh, MsgID: postMsg.ID, Limit: 20})
		if rErr != nil {
			t.Fatalf("%s getReplies: %v", label, rErr)
		}
		if len(repObj.(*tg.MessagesChannelMessages).Messages) != 0 {
			t.Fatalf("%s LEAK: getReplies returned %d comments via channel_comments fallback!", label, len(repObj.(*tg.MessagesChannelMessages).Messages))
		}
		histObj, hErr := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{Peer: peerCh, Limit: 10})
		if hErr != nil {
			t.Fatalf("%s getHistory: %v", label, hErr)
		}
		for _, mc := range histObj.(*tg.MessagesChannelMessages).Messages {
			if m, ok := mc.(*tg.Message); ok && m.ID == postMsg.ID {
				if rep, hasRep := m.GetReplies(); hasRep {
					t.Fatalf("%s LEAK: getHistory exposed MessageReplies=%+v", label, rep)
				}
			}
		}
	}

	// 1. Viewer banned in valid bidirectionally linked discussion group -> ZERO leaks across all 4 read paths!
	_ = st.AddGroupBan(ctx, discID, u2.UID)
	assertZeroLeaks("banned_viewer", 403, "CHANNEL_PRIVATE")
	_ = st.RemoveGroupBan(ctx, discID, u2.UID)

	// 2. Unidirectional stale link (ch -> disc, disc -> "") -> ZERO leaks across all 4 read paths!
	empty := ""
	_, _ = st.UpdateGroupV34Settings(ctx, discID, nil, nil, &empty, nil, nil)
	assertZeroLeaks("unidirectional_stale", 400, "MSG_ID_INVALID")

	// 3. Stale reverse link (ch -> "", disc -> ch) -> applyReplyToPayload MUST NOT inject ChannelComment!
	chCopy := chID
	_, _ = st.UpdateGroupV34Settings(ctx, chID, nil, nil, &empty, nil, nil)
	_, _ = st.UpdateGroupV34Settings(ctx, discID, nil, nil, &chCopy, nil, nil)

	replyReq := &tg.MessagesSendMessageRequest{
		Peer:     peerDisc,
		Message:  "INJECTED VIA STALE REVERSE LINK",
		ReplyTo:  &tg.InputReplyToMessage{ReplyToMsgID: postMsg.ID, TopMsgID: postMsg.ID},
		RandomID: 9286103,
	}
	if _, err := callRPC(t, gw, s1, replyReq); err != nil {
		t.Fatalf("send in disc with stale reverse link: %v", err)
	}
	cmtsAfter, _ := st.ListChannelComments(ctx, postGoID, 50)
	if len(cmtsAfter) != 1 {
		t.Fatalf("SRV-P0-02 LEAK: stale reverse link injected ChannelComment! expected 1, got %d (%+v)", len(cmtsAfter), cmtsAfter)
	}
}

func TestRound28_Iter2_MTProtoFailClosedDBErrors(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928701, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 928702, "test02", "Test123456!")

	// Seed media file for reuse checks.
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i2_mt_reuse", UploaderUID: u1.UID, Kind: "image",
		FileName: "r.jpg", MimeType: "image/jpeg", SizeBytes: 64, StorageKey: "f_i2_mt_reuse.jpg", CreatedAt: time.Now(),
	})
	tgFID := gw.idMap.FileID("f_i2_mt_reuse")
	photoHash := gw.idMap.AccessHash("photo", tgFID)

	// 1. checkTTLMediaReuseBlocked: GetSystemKV DB error -> 500 INTERNAL!
	failSt.failGetSystemKV.Store(true)
	err := gw.checkTTLMediaReuseBlocked(ctx, "f_i2_mt_reuse")
	failSt.failGetSystemKV.Store(false)
	assertTGError(t, "checkTTLMediaReuseBlocked GetSystemKV error", err, 500, "INTERNAL")

	// 2. authorizeExistingMediaReuse: GetSettings DB error & IsMediaFileProtectedForUser DB error -> 500 INTERNAL!
	failSt.failGetSettings.Store(true)
	_, err = gw.authorizeExistingMediaReuse(ctx, u1, "photo", tgFID, photoHash, true)
	failSt.failGetSettings.Store(false)
	assertTGError(t, "authorizeExistingMediaReuse GetSettings error", err, 500, "INTERNAL")

	failSt.failProtForUser.Store(true)
	_, err = gw.authorizeExistingMediaReuse(ctx, u1, "photo", tgFID, photoHash, true)
	failSt.failProtForUser.Store(false)
	assertTGError(t, "authorizeExistingMediaReuse IsMediaFileProtectedForUser error", err, 500, "INTERNAL")

	// 3. burnTTLMediaIfApplicable: MarkTTLMediaBurned DB error -> 500 INTERNAL & payload_json NOT scrubbed!
	dmMsgID := "m_i2_burn_fail_dm"
	dmTGID := gw.idMap.MsgID(dmMsgID)
	dmPayload := `{"type":2,"ttl_seconds":10,"file_id":"f_i2_burn_fail","url":"/api/v1/media/f_i2_burn_fail"}`
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   dmMsgID,
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: dmPayload,
		TGMsgID:     dmTGID,
	})
	failSt.failMarkBurned.Store(true)
	_, err = callRPC(t, gw, s2, &tg.MessagesReadMessageContentsRequest{ID: []int{dmTGID}})
	failSt.failMarkBurned.Store(false)
	assertTGError(t, "MessagesReadMessageContents MarkTTLMediaBurned error", err, 500, "INTERNAL")
	afterFail, _ := memSt.GetAuditMessage(ctx, dmMsgID)
	if afterFail == nil || afterFail.PayloadJSON != dmPayload {
		t.Fatalf("expected payload_json preserved when MarkTTLMediaBurned fails, got %+v", afterFail)
	}

	// Same check on ChannelsReadMessageContents!
	_ = memSt.CreateGroup(ctx, &models.Group{GroupID: "g_i2_burn_fail", Name: "BurnFail", OwnerUID: u1.UID})
	_ = memSt.AddGroupMembers(ctx, "g_i2_burn_fail", []string{u1.UID, u2.UID})
	tgGID := gw.idMap.GroupID(ctx, memSt, "g_i2_burn_fail")
	grpMsgID := "m_i2_burn_fail_grp"
	grpTGID := gw.idMap.MsgID(grpMsgID)
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   grpMsgID,
		ChannelID:   "g_i2_burn_fail",
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeImage,
		PayloadJSON: dmPayload,
		TGMsgID:     grpTGID,
	})
	failSt.failMarkBurned.Store(true)
	_, err = callRPC(t, gw, s2, &tg.ChannelsReadMessageContentsRequest{
		Channel: &tg.InputChannel{ChannelID: tgGID, AccessHash: gw.idMap.AccessHash("channel", tgGID)},
		ID:      []int{grpTGID},
	})
	failSt.failMarkBurned.Store(false)
	assertTGError(t, "ChannelsReadMessageContents MarkTTLMediaBurned error", err, 500, "INTERNAL")
	afterGrpFail, _ := memSt.GetAuditMessage(ctx, grpMsgID)
	if afterGrpFail == nil || afterGrpFail.PayloadJSON != dmPayload {
		t.Fatalf("expected group payload_json preserved when MarkTTLMediaBurned fails, got %+v", afterGrpFail)
	}

	// 4. messages.getOutboxReadDate: fail closed 500 INTERNAL on GetUserGlobalPrivacy / GetUserPrivacySettings DB errors!
	outMsgID := "m_i2_outbox_rd"
	outTGID := gw.idMap.MsgID(outMsgID)
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   outMsgID,
		ChannelID:   auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"read me"}`,
		TGMsgID:     outTGID,
		CreatedAt:   time.Now().UTC(),
	})
	_ = memSt.RecordMessageRead(ctx, outMsgID, auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson), models.ChannelTypePerson, u2.UID)
	tgU2 := gw.idMap.UserID(ctx, memSt, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}

	failSt.failGetSettings.Store(true)
	_, err = callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: outTGID})
	failSt.failGetSettings.Store(false)
	assertTGError(t, "getOutboxReadDate GetSettings error", err, 500, "INTERNAL")

	failSt.failGlobalPrivacy.Store(true)
	_, err = callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: outTGID})
	failSt.failGlobalPrivacy.Store(false)
	assertTGError(t, "getOutboxReadDate GetUserGlobalPrivacy error", err, 500, "INTERNAL")

	failSt.failUserPrivacy.Store(true)
	_, err = callRPC(t, gw, s1, &tg.MessagesGetOutboxReadDateRequest{Peer: peerU2, MsgID: outTGID})
	failSt.failUserPrivacy.Store(false)
	assertTGError(t, "getOutboxReadDate GetUserPrivacySettings error", err, 500, "INTERNAL")
}

func TestRound28_Iter2_SRV12_ScheduledPostClaimRefreshAndOriginalImageParity(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928801, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928802, "test02", "Test123456!")

	tgU2 := gw.idMap.UserID(ctx, memSt, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)

	// 1. Concurrent edit BEFORE ClaimScheduledMessageByID: allowed edit -> delivers FRESH edited text (not stale)!
	sched1 := &models.ScheduledMessage{
		ID:          "sched_i2_fresh",
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"stale pre-claim text"}`,
		SendAt:      time.Now().Add(1 * time.Hour),
		Status:      "pending",
	}
	_ = memSt.CreateScheduledMessage(ctx, sched1)
	sched1TGID := gw.idMap.MsgID(sched1.ID)

	failSt.hookMu.Lock()
	failSt.onBeforeClaimSched = func(id string) {
		if id == sched1.ID {
			_, _ = memSt.UpdateScheduledMessage(ctx, sched1.ID, u1.UID, `{"type":1,"text":"fresh post-claim edited text"}`, nil)
		}
	}
	failSt.hookMu.Unlock()

	res1, err := callRPC(t, gw, s1, &tg.MessagesSendScheduledMessagesRequest{Peer: peerU2, ID: []int{sched1TGID}})
	failSt.hookMu.Lock()
	failSt.onBeforeClaimSched = nil
	failSt.hookMu.Unlock()
	if err != nil {
		t.Fatalf("sendScheduledMessages(fresh): %v", err)
	}
	sentMsg1 := extractSentMessage(t, res1)
	if sentMsg1.Message != "fresh post-claim edited text" {
		t.Fatalf("SRV-12 stale snapshot delivered: expected %q, got %q", "fresh post-claim edited text", sentMsg1.Message)
	}

	// 2. Concurrent edit BEFORE ClaimScheduledMessageByID switches to disallowed MsgTypeImage -> skipped & marked failed!
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowSendImage = false
	_ = memSt.UpdateSettings(ctx, sys)

	sched2 := &models.ScheduledMessage{
		ID:          "sched_i2_denied",
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"clean before edit"}`,
		SendAt:      time.Now().Add(1 * time.Hour),
		Status:      "pending",
	}
	_ = memSt.CreateScheduledMessage(ctx, sched2)
	sched2TGID := gw.idMap.MsgID(sched2.ID)

	failSt.hookMu.Lock()
	failSt.onBeforeClaimSched = func(id string) {
		if id == sched2.ID {
			_, _ = memSt.UpdateScheduledMessage(ctx, sched2.ID, u1.UID, `{"type":2,"file_id":"f_blocked_img","text":"edited to image"}`, nil)
		}
	}
	failSt.hookMu.Unlock()

	res2, err := callRPC(t, gw, s1, &tg.MessagesSendScheduledMessagesRequest{Peer: peerU2, ID: []int{sched2TGID}})
	failSt.hookMu.Lock()
	failSt.onBeforeClaimSched = nil
	failSt.hookMu.Unlock()
	if err != nil {
		t.Fatalf("sendScheduledMessages(post-claim denied) unexpected RPC error: %v", err)
	}
	if len(res2.(*tg.Updates).Updates) != 0 {
		t.Fatalf("SRV-12 post-claim disallowed edit MUST skip delivery, got updates=%+v", res2.(*tg.Updates).Updates)
	}
	sched2After, gErr := memSt.GetScheduledMessage(ctx, sched2.ID)
	if gErr != nil || sched2After == nil || sched2After.Status != "failed" {
		t.Fatalf("SRV-12 post-claim disallowed edit expected status='failed' (not stuck in 'sending'), got sm=%+v err=%v", sched2After, gErr)
	}

	// 3. validateScheduledPayloadForSend image & original-image parity!
	rp := &resolvedPeer{ChannelType: models.ChannelTypePerson, TargetID: u2.UID, ChannelKey: dmKey}
	// 3a. MsgTypeFile with image/png blocked when allow_send_image=false (even if allow_send_original_image=true)!
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendFile = true
	_ = memSt.UpdateSettings(ctx, sys)
	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeFile, map[string]any{
		"type": models.MsgTypeFile, "mime_type": "image/png", "file_name": "orig.png",
	})
	assertTGError(t, "file image/png with allow_send_image=false", err, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	// 3b. MsgTypeFile with image/png blocked when allow_send_original_image=false!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	_ = memSt.UpdateSettings(ctx, sys)
	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeFile, map[string]any{
		"type": models.MsgTypeFile, "mime_type": "image/png", "file_name": "orig.png",
	})
	assertTGError(t, "file image/png with allow_send_original_image=false", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	// 3c. MsgTypeImage with is_original=true blocked when allow_send_original_image=false!
	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeImage, map[string]any{
		"type": models.MsgTypeImage, "is_original": true,
	})
	assertTGError(t, "MsgTypeImage is_original=true with allow_send_original_image=false", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")
}

func TestRound28_Iter3_PublicProtectedChannelReuseAndAlbumScheduledValidation(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 928901, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928902, "test02", "Test123456!")

	// 1. Public ProtectContent=true channel: non-member u2 authorizeExistingMediaReuse MUST fail 403 CHAT_FORWARDS_RESTRICTED!
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_mt_pub_prot",
		Name:             "MT VIP Public",
		OwnerUID:         u1.UID,
		Kind:             models.GroupKindChannel,
		PublicUsername:   "mt_vip_pub",
		PreHistoryHidden: false,
		ProtectContent:   true,
	})
	_ = memSt.AddGroupMembers(ctx, "ch_i3_mt_pub_prot", []string{u1.UID})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i3_mt_pub_prot", UploaderUID: u1.UID, Kind: "image",
		FileName: "vip.jpg", MimeType: "image/jpeg", SizeBytes: 64, StorageKey: "f_i3_mt_pub_prot.jpg", CreatedAt: time.Now(),
	})
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_mt_pub_prot", ChannelID: "ch_i3_mt_pub_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_mt_pub_prot","url":"/api/v1/media/f_i3_mt_pub_prot"}`,
	})
	tgProtFID := gw.idMap.FileID("f_i3_mt_pub_prot")
	_, err := gw.authorizeExistingMediaReuse(ctx, u2, "photo", tgProtFID, gw.idMap.AccessHash("photo", tgProtFID), true)
	assertTGError(t, "Fix1 non-member public protected channel reuse", err, 403, "CHAT_FORWARDS_RESTRICTED")

	// Unprotected public channel: non-member u2 reuse succeeds!
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID:          "ch_i3_mt_pub_open",
		Name:             "MT Open Public",
		OwnerUID:         u1.UID,
		Kind:             models.GroupKindChannel,
		PublicUsername:   "mt_open_pub",
		PreHistoryHidden: false,
		ProtectContent:   false,
	})
	_ = memSt.AddGroupMembers(ctx, "ch_i3_mt_pub_open", []string{u1.UID})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i3_mt_pub_open", UploaderUID: u1.UID, Kind: "image",
		FileName: "open.jpg", MimeType: "image/jpeg", SizeBytes: 64, StorageKey: "f_i3_mt_pub_open.jpg", CreatedAt: time.Now(),
	})
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i3_mt_pub_open", ChannelID: "ch_i3_mt_pub_open", ChannelType: models.ChannelTypeGroup,
		FromUID: u1.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"f_i3_mt_pub_open","url":"/api/v1/media/f_i3_mt_pub_open"}`,
	})
	tgOpenFID := gw.idMap.FileID("f_i3_mt_pub_open")
	if mf, reuseErr := gw.authorizeExistingMediaReuse(ctx, u2, "photo", tgOpenFID, gw.idMap.AccessHash("photo", tgOpenFID), true); reuseErr != nil || mf == nil {
		t.Fatalf("Fix1 non-member unprotected public channel reuse expected success, got mf=%+v err=%v", mf, reuseErr)
	}

	// 2. Fix4: validateScheduledPayloadForSend for MsgTypeAlbum (plain and with spoofed is_animated=true) enforces allow_send_image & allow_send_original_image!
	dmKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)
	rp := &resolvedPeer{ChannelType: models.ChannelTypePerson, TargetID: u2.UID, ChannelKey: dmKey}
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowSendImage = false
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeAlbum, map[string]any{
		"type": models.MsgTypeAlbum,
	})
	assertTGError(t, "Fix4 MsgTypeAlbum plain with allow_send_image=false", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeAlbum, map[string]any{
		"type": models.MsgTypeAlbum, "is_animated": true,
	})
	assertTGError(t, "Fix4 MsgTypeAlbum spoofed is_animated=true with allow_send_image=false", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	_ = memSt.UpdateSettings(ctx, sys)
	err = gw.validateScheduledPayloadForSend(ctx, u1, rp, models.MsgTypeAlbum, map[string]any{
		"type": models.MsgTypeAlbum, "is_original": true, "is_animated": true,
	})
	assertTGError(t, "Fix4 MsgTypeAlbum is_original=true + spoofed is_animated=true", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")
}

func TestRound28_Iter4_MTProtoGIFRoundVideoSaveGifScheduledAndRecalledProt(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 928951, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 928952, "test02", "Test123456!")
	uCarol := &models.User{
		UID: "u_r28_i4_carol", Username: "i4_carol", Nickname: "Carol",
		PasswordHash: uAlice.PasswordHash, Role: "user", Status: "active",
	}
	_ = memSt.CreateUser(ctx, uCarol)
	sCarol, _ := signInTestSession(t, gw, 928953, "i4_carol", "Test123456!")

	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")
	_ = memSt.AddFriend(ctx, uCarol.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uCarol.UID, "")

	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}

	// Helper: valid 8x8 PNG bytes.
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	pngBytes := pngBuf.Bytes()

	// Helper: valid GIF bytes via makeMTProtoTestGIFBytes (existing helper in round6_v42_test.go).
	gifBytes := makeMTProtoTestGIFBytes(t, 16, 16)

	// --- C.1a: Live group SendRoundvideos=true & SendMedia=true MUST block round video + DocumentAttributeAnimated! ---
	const grpRoundID = "g_r28_i4_noround"
	bannedJSON, _ := encodeChatBannedRights(tg.ChatBannedRights{
		SendMedia:       true,
		SendRoundvideos: true,
		SendGifs:        false,
	})
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: grpRoundID, Name: "NoRound", OwnerUID: uAlice.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: bannedJSON,
	})
	_ = memSt.AddGroupMembers(ctx, grpRoundID, []string{uAlice.UID, uBob.UID})
	grpTGID := gw.idMap.GroupID(ctx, memSt, grpRoundID)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}

	uploadPart := func(sess *liveSession, upID int64, data []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sess, &tg.UploadSaveFilePartRequest{
			FileID: upID, FilePart: 0, Bytes: data,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", upID, err)
		}
	}

	uploadPart(sBob, 4400101, []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	_, err := callRPC(t, gw, sBob, &tg.MessagesSendMediaRequest{
		Peer:     grpPeer,
		RandomID: 4400101,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 4400101, Parts: 1, Name: "round_anim.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 3, W: 240, H: 240, RoundMessage: true},
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeFilename{FileName: "round_anim.mp4"},
			},
		},
	})
	assertTGError(t, "FixC.1a live round video + DocumentAttributeAnimated in SendRoundvideos=true group", err, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	// --- C.1b: Scheduled round video + DocumentAttributeAnimated MUST be blocked when allow_video_notes=false! ---
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowScheduledMessages = true
	_ = memSt.UpdateSettings(ctx, sys)

	uploadPart(sAlice, 4400102, []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	schedReq := &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400102,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 4400102, Parts: 1, Name: "round_sched.mp4"},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 3, W: 240, H: 240, RoundMessage: true},
				&tg.DocumentAttributeAnimated{},
			},
		},
	}
	schedReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	schedRes, sErr := callRPC(t, gw, sAlice, schedReq)
	if sErr != nil {
		t.Fatalf("seed scheduled round video failed: %v", sErr)
	}
	schedList, _ := memSt.ListScheduledMessages(ctx, uAlice.UID)
	if len(schedList) == 0 {
		t.Fatalf("expected scheduled round video saved, res=%T", schedRes)
	}
	var roundSchedTGID int
	for _, sm := range schedList {
		if sm.Status == "pending" && sm.ChannelID == uBob.UID {
			roundSchedTGID = gw.idMap.MsgID(sm.ID)
		}
	}
	if roundSchedTGID == 0 {
		t.Fatalf("could not find scheduled round video TG ID")
	}

	sys.Features.AllowVideoNotes = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer,
		ID:   []int{roundSchedTGID},
	})
	assertTGError(t, "FixC.1b scheduled round video + DocumentAttributeAnimated with allow_video_notes=false", err, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	// --- C.2a: InputMediaUploadedDocument static PNG + DocumentAttributeAnimated MUST be blocked when image/original/file=false! ---
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	uploadPart(sAlice, 4400201, pngBytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400201,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 4400201, Parts: 1, Name: "secret_orig.png"},
			MimeType: "image/png",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeFilename{FileName: "secret_orig.png"},
			},
		},
	})
	if err == nil {
		t.Fatalf("FixC.2a static PNG + DocumentAttributeAnimated MUST fail when allow_send_image/original/file=false")
	}

	// --- C.2b: Static PNG & PDF bytes uploaded with spoofed MimeType="image/gif" MUST fail 400 MEDIA_INVALID! ---
	uploadPart(sAlice, 4400202, pngBytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400202,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 4400202, Parts: 1, Name: "spoof.gif"},
			MimeType: "image/gif",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
			},
		},
	})
	assertTGError(t, "FixC.2b PNG bytes disguised as image/gif", err, 400, "MEDIA_INVALID")

	uploadPart(sAlice, 4400203, []byte("%PDF-1.7\n%fake-gif-pdf\n"))
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400203,
		Media: &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: 4400203, Parts: 1, Name: "spoof_pdf.gif"},
			MimeType: "image/gif",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
			},
		},
	})
	assertTGError(t, "FixC.2b PDF bytes disguised as image/gif", err, 400, "MEDIA_INVALID")

	// Positive control: genuine GIF bytes with image/gif STILL succeed under allow_stickers_and_gif=true!
	uploadPart(sAlice, 4400204, gifBytes)
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400204,
		Media: &tg.InputMediaUploadedDocument{
			NosoundVideo: true,
			File:         &tg.InputFile{ID: 4400204, Parts: 1, Name: "real.gif"},
			MimeType:     "image/gif",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
			},
		},
	}); err != nil {
		t.Fatalf("FixC.2 positive control genuine GIF failed: %v", err)
	}

	// --- C.3: MessagesSaveGif MUST reject PDF with 400 GIF_ID_INVALID, and InputMediaDocument/SendInlineBotResult MUST NOT launder PDF ---
	const pdfFID = "f_r28_i4_pdf"
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: pdfFID, UploaderUID: uAlice.UID, Kind: "file", FileName: "contract.pdf",
		MimeType: "application/pdf", SizeBytes: 64, StorageKey: pdfFID + ".pdf", CreatedAt: time.Now(),
	})
	pdfTGID := gw.idMap.FileID(pdfFID)
	pdfHash := gw.idMap.AccessHash("doc", pdfTGID)

	_, err = callRPC(t, gw, sAlice, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: pdfTGID, AccessHash: pdfHash},
	})
	assertTGError(t, "FixC.3 MessagesSaveGif on PDF", err, 400, "GIF_ID_INVALID")

	// Even if a legacy DB row pre-seeded PDF into user_saved_gifs, InputMediaDocument & MessagesSendInlineBotResult MUST still reject!
	_ = memSt.SaveUserGIF(ctx, &models.SavedGIF{
		UserUID: uAlice.UID, GifID: pdfFID, Title: "contract.pdf", URL: "/api/v1/media/" + pdfFID,
		MimeType: "application/pdf", SavedAt: time.Now(),
	})
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400301,
		Media: &tg.InputMediaDocument{
			ID: &tg.InputDocument{ID: pdfTGID, AccessHash: pdfHash},
		},
	})
	assertTGError(t, "FixC.3 InputMediaDocument saved PDF with allow_send_file=false", err, 403, "CHAT_SEND_DOCS_FORBIDDEN")

	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendInlineBotResultRequest{
		Peer:     bobPeer,
		RandomID: 4400302,
		QueryID:  1,
		ID:       "saved:" + pdfFID,
	})
	assertTGError(t, "FixC.3 MessagesSendInlineBotResult saved PDF", err, 403, "MEDIA_INVALID")

	// --- C.4a: MessagesSendScheduledMessages MUST reject scheduled static PNG & original PNG with spoofed is_animated=true ---
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_r28_i4_png_img", UploaderUID: uAlice.UID, Kind: "image", FileName: "pic.png",
		MimeType: "image/png", SizeBytes: 64, StorageKey: "f_r28_i4_png_img.png", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_r28_i4_png_file", UploaderUID: uAlice.UID, Kind: "file", FileName: "orig.png",
		MimeType: "image/png", SizeBytes: 64, StorageKey: "f_r28_i4_png_file.png", CreatedAt: time.Now(),
	})
	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r28_i4_png_img", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":2,"file_id":"f_r28_i4_png_img","url":"/api/v1/media/f_r28_i4_png_img","is_animated":true}`,
		SendAt:      time.Now().Add(2 * time.Hour), Status: "pending",
	})
	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r28_i4_png_file", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":3,"file_id":"f_r28_i4_png_file","url":"/api/v1/media/f_r28_i4_png_file","is_animated":true}`,
		SendAt:      time.Now().Add(2 * time.Hour), Status: "pending",
	})
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_r28_i4_png_img")},
	})
	assertTGError(t, "FixC.4a scheduled MsgTypeImage static PNG with spoofed is_animated=true", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_r28_i4_png_file")},
	})
	assertTGError(t, "FixC.4a scheduled MsgTypeFile original PNG with spoofed is_animated=true", err, 403, "CHAT_SEND_DOCS_FORBIDDEN")

	// --- C.4b: MessagesSendScheduledMessages MUST reject REST-scheduled built-in GIF (without is_animated) when allow_stickers_and_gif=false! ---
	sys.Features.AllowStickersAndGIF = false
	sys.Features.AllowSendFile = true
	_ = memSt.UpdateSettings(ctx, sys)

	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_r28_i4_builtin_gif", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":3,"builtin_gif_id":"builtin_ok_pulse","url":"/api/v1/gifs/builtin/ok_pulse.gif"}`,
		SendAt:      time.Now().Add(2 * time.Hour), Status: "pending",
	})
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_r28_i4_builtin_gif")},
	})
	assertTGError(t, "FixC.4b REST-scheduled built-in GIF with allow_stickers_and_gif=false", err, 403, "CHAT_SEND_GIFS_FORBIDDEN")

	// --- Fix D (MTProto E2E): Recalled copy in unprotected public channel MUST NOT let Carol bypass protect_content=true! ---
	sys.Features.AllowSendImage = true
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: "ch_i4_mt_prot", Name: "MTProt", OwnerUID: uAlice.UID,
		Kind: models.GroupKindChannel, PublicUsername: "i4_mt_prot",
		PreHistoryHidden: false, ProtectContent: true,
	})
	_ = memSt.AddGroupMembers(ctx, "ch_i4_mt_prot", []string{uAlice.UID})

	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: "ch_i4_mt_open", Name: "MTOpen", OwnerUID: uAlice.UID,
		Kind: models.GroupKindChannel, PublicUsername: "i4_mt_open",
		PreHistoryHidden: false, ProtectContent: false,
	})
	_ = memSt.AddGroupMembers(ctx, "ch_i4_mt_open", []string{uAlice.UID})

	const recalledProtFID = "f_r28_i4_recalled_prot"
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: recalledProtFID, UploaderUID: uAlice.UID, Kind: "image", FileName: "secret.jpg",
		MimeType: "image/jpeg", SizeBytes: 64, StorageKey: recalledProtFID + ".jpg", CreatedAt: time.Now(),
	})
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i4_mt_prot", ChannelID: "ch_i4_mt_prot", ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypeImage,
		PayloadJSON: `{"type":2,"file_id":"` + recalledProtFID + `","url":"/api/v1/media/` + recalledProtFID + `"}`,
	})
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i4_mt_open_recalled", ChannelID: "ch_i4_mt_open", ChannelType: models.ChannelTypeGroup,
		FromUID: uAlice.UID, MsgType: models.MsgTypeImage, IsRecalled: true,
		PayloadJSON: `{"type":2,"file_id":"` + recalledProtFID + `","url":"/api/v1/media/` + recalledProtFID + `"}`,
	})
	recPhotoTGID := gw.idMap.FileID(recalledProtFID)
	_, err = callRPC(t, gw, sCarol, &tg.MessagesSendMediaRequest{
		Peer:     bobPeer,
		RandomID: 4400901,
		Media: &tg.InputMediaPhoto{
			ID: &tg.InputPhoto{ID: recPhotoTGID, AccessHash: gw.idMap.AccessHash("photo", recPhotoTGID)},
		},
	})
	assertTGError(t, "FixD Carol exfiltrating live protected public channel photo via recalled unprotected copy", err, 403, "CHAT_FORWARDS_RESTRICTED")
}

func TestRound28_Iter5_Fixes1_2_4_5_6_MTProtoDeepSecurity(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 929501, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 929502, "test02", "Test123456!")
	uCarol := &models.User{
		UID: "u_r28_i5_carol", Username: "i5_carol", Nickname: "Carol",
		PasswordHash: uAlice.PasswordHash, Role: "user", Status: "active",
	}
	_ = memSt.CreateUser(ctx, uCarol)
	_, _ = signInTestSession(t, gw, 929503, "i5_carol", "Test123456!")

	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uCarol.UID, "")
	_ = memSt.AddFriend(ctx, uCarol.UID, uBob.UID, "")

	aliceTGID := gw.idMap.UserID(ctx, memSt, uAlice.UID)
	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	carolTGID := gw.idMap.UserID(ctx, memSt, uCarol.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	carolPeer := &tg.InputPeerUser{UserID: carolTGID, AccessHash: gw.idMap.AccessHash("user", carolTGID)}

	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	pngBytes := pngBuf.Bytes()
	gifBytes := makeMTProtoTestGIFBytes(t, 16, 16)
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")

	uploadPart := func(sess *liveSession, upID int64, data []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sess, &tg.UploadSaveFilePartRequest{
			FileID: upID, FilePart: 0, Bytes: data,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", upID, err)
		}
	}

	// Seed media files for Alice.
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_png", UploaderUID: uAlice.UID, Kind: "image", FileName: "pic.png",
		MimeType: "image/png", SizeBytes: 64, StorageKey: "f_i5_mt_png.png", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_pdf", UploaderUID: uAlice.UID, Kind: "file", FileName: "doc.pdf",
		MimeType: "application/pdf", SizeBytes: 64, StorageKey: "f_i5_mt_pdf.pdf", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_gif", UploaderUID: uAlice.UID, Kind: "gif", FileName: "real.gif",
		MimeType: "image/gif", SizeBytes: int64(len(gifBytes)), StorageKey: "f_i5_mt_gif.gif", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_mp4gif", UploaderUID: uAlice.UID, Kind: "gif", FileName: "anim.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Bytes)), StorageKey: "f_i5_mt_mp4gif.mp4", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_regvid", UploaderUID: uAlice.UID, Kind: "video", FileName: "clip.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Bytes)), StorageKey: "f_i5_mt_regvid.mp4", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i5_mt_round", UploaderUID: uAlice.UID, Kind: "video_note", FileName: "round.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Bytes)), StorageKey: "f_i5_mt_round.mp4", CreatedAt: time.Now(),
	})

	dmAliceBob := auditChannelKey(uAlice.UID, uBob.UID, models.ChannelTypePerson)

	// --- Fix 4 + Fix 1 + Fix 2: thumb_url="/api/v1/gifs/builtin/ok_pulse.gif" on PNG/PDF,
	//     secondary media smuggling, and uploaded GIF + media_file_id MUST be blocked in BOTH Scheduled AND Forward! ---
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	_ = memSt.UpdateSettings(ctx, sys)

	schedAttackPayloads := []struct {
		id      string
		payload string
		wantErr string
	}{
		{"sch_i5_png_thumb_builtin", `{"type":2,"file_id":"f_i5_mt_png","url":"/api/v1/media/f_i5_mt_png","thumb_url":"/api/v1/gifs/builtin/ok_pulse.gif"}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"sch_i5_pdf_thumb_builtin", `{"type":3,"file_id":"f_i5_mt_pdf","url":"/api/v1/media/f_i5_mt_pdf","thumb_url":"/api/v1/gifs/builtin/ok_pulse.gif"}`, "CHAT_SEND_DOCS_FORBIDDEN"},
		{"sch_i5_builtin_plus_thfid", `{"type":2,"url":"/api/v1/gifs/builtin/ok_pulse.gif","thumb_file_id":"f_i5_mt_pdf"}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"sch_i5_builtin_plus_murl", `{"type":2,"url":"/api/v1/gifs/builtin/ok_pulse.gif","media_url":"https://example.com/dummy"}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"sch_i5_builtin_query_smug", `{"type":3,"builtin_gif_id":"ok_pulse","poster_url":"/api/v1/gifs/builtin/ok_pulse.gif?/api/v1/media/f_i5_mt_pdf"}`, "CHAT_SEND_DOCS_FORBIDDEN"},
		{"sch_i5_ext_url_anim", `{"type":2,"url":"https://example.com/photo.jpg","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"sch_i5_gif_plus_mfid", `{"type":2,"file_id":"f_i5_mt_gif","media_file_id":"f_i5_mt_png","media_url":"/api/v1/media/f_i5_mt_png","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"sch_i5_gif_plus_map_att", `{"type":3,"file_id":"f_i5_mt_gif","attachments":{"file_id":"f_i5_mt_pdf"},"is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN"},
	}
	for _, tc := range schedAttackPayloads {
		_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: tc.id, OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
			PayloadJSON: tc.payload, SendAt: time.Now().Add(2 * time.Hour), Status: "pending",
		})
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: bobPeer, ID: []int{gw.idMap.MsgID(tc.id)},
		})
		assertTGError(t, "Fix4/1/2 scheduled "+tc.id, err, 403, tc.wantErr)
	}

	// Same vectors via MessagesForwardMessages!
	fwdAttackCases := []struct {
		mid     string
		msgType int
		payload string
		wantErr string
	}{
		{"m_i5_fwd_png_thumb", models.MsgTypeImage, `{"type":2,"file_id":"f_i5_mt_png","url":"/api/v1/media/f_i5_mt_png","thumb_url":"/api/v1/gifs/builtin/ok_pulse.gif"}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"m_i5_fwd_pdf_thumb", models.MsgTypeFile, `{"type":3,"file_id":"f_i5_mt_pdf","url":"/api/v1/media/f_i5_mt_pdf","thumb_url":"/api/v1/gifs/builtin/ok_pulse.gif"}`, "CHAT_SEND_DOCS_FORBIDDEN"},
		{"m_i5_fwd_gif_mfid", models.MsgTypeFile, `{"type":3,"file_id":"f_i5_mt_gif","media_file_id":"f_i5_mt_pdf","is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN"},
	}
	for idx, tc := range fwdAttackCases {
		_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID: tc.mid, ChannelID: dmAliceBob, ChannelType: models.ChannelTypePerson,
			FromUID: uAlice.UID, MsgType: tc.msgType, PayloadJSON: tc.payload, CreatedAt: time.Now(),
		})
		_, err := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: bobPeer, ToPeer: bobPeer,
			ID: []int{gw.idMap.MsgID(tc.mid)}, RandomID: []int64{5500100 + int64(idx)},
		})
		assertTGError(t, "Fix4/1/2 forward "+tc.mid, err, 403, tc.wantErr)
	}

	// Positive control: genuine scheduled built-in GIF STILL succeeds under allow_stickers_and_gif=true & allow_send_file=false!
	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_i5_genuine_builtin_gif", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":3,"builtin_gif_id":"ok_pulse","file_id":"builtin_ok_pulse","url":"/api/v1/gifs/builtin/ok_pulse.gif","thumb_url":"/api/v1/gifs/builtin/ok_pulse.gif","is_animated":true}`,
		SendAt:      time.Now().Add(2 * time.Hour), Status: "pending",
	})
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_i5_genuine_builtin_gif")},
	}); err != nil {
		t.Fatalf("Fix4 positive control genuine scheduled built-in GIF failed: %v", err)
	}

	// --- Fix 4 (Forward Group SendGifs & srcIsRound): ---
	sys.Features.AllowSendImage = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = false
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	// Group banning SendGifs=true (SendPhotos=false)
	noGifsRights, _ := encodeChatBannedRights(tg.ChatBannedRights{SendGifs: true})
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: "g_i5_mt_nogifs", Name: "MTNoGifs", OwnerUID: uAlice.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: noGifsRights,
	})
	_ = memSt.AddGroupMembers(ctx, "g_i5_mt_nogifs", []string{uAlice.UID, uBob.UID})
	noGifsTGID := gw.idMap.GroupID(ctx, memSt, "g_i5_mt_nogifs")
	noGifsPeer := &tg.InputPeerChannel{ChannelID: noGifsTGID, AccessHash: gw.idMap.AccessHash("channel", noGifsTGID)}

	// Non-admin Bob forwards PNG+thumb_url(/api/v1/gifs/builtin/ok_pulse.gif) into SendGifs=true group -> MUST fail 403!
	_, err := callRPC(t, gw, sBob, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: noGifsPeer,
		ID: []int{gw.idMap.MsgID("m_i5_fwd_png_thumb")}, RandomID: []int64{5500201},
	})
	assertTGError(t, "Fix4 forward PNG+builtin thumb into SendGifs=true group", err, 403, "CHAT_SEND_GIFS_FORBIDDEN")

	// Group banning SendRoundvideos=true (SendVideos=false)
	noRoundRights, _ := encodeChatBannedRights(tg.ChatBannedRights{SendRoundvideos: true})
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: "g_i5_mt_noround", Name: "MTNoRound", OwnerUID: uAlice.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: noRoundRights,
	})
	_ = memSt.AddGroupMembers(ctx, "g_i5_mt_noround", []string{uAlice.UID, uBob.UID})
	noRoundTGID := gw.idMap.GroupID(ctx, memSt, "g_i5_mt_noround")
	noRoundPeer := &tg.InputPeerChannel{ChannelID: noRoundTGID, AccessHash: gw.idMap.AccessHash("channel", noRoundTGID)}

	// Source round video backed by MediaFile{Kind:"video_note"} WITHOUT round_message in JSON!
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i5_fwd_round_mfkind", ChannelID: dmAliceBob, ChannelType: models.ChannelTypePerson,
		FromUID: uAlice.UID, MsgType: models.MsgTypeVideoNote,
		PayloadJSON: `{"type":5,"file_id":"f_i5_mt_round","url":"/api/v1/media/f_i5_mt_round"}`,
		CreatedAt:   time.Now(),
	})
	_, err = callRPC(t, gw, sBob, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: noRoundPeer,
		ID: []int{gw.idMap.MsgID("m_i5_fwd_round_mfkind")}, RandomID: []int64{5500202},
	})
	assertTGError(t, "Fix4 forward Kind=video_note without JSON round_message into SendRoundvideos=true group", err, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	// Contract W1-4 decoupling positive control: same Kind=video_note forward succeeds in DM when allow_video_notes=true & allow_send_video=false!
	if _, err := callRPC(t, gw, sBob, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: carolPeer,
		ID: []int{gw.idMap.MsgID("m_i5_fwd_round_mfkind")}, RandomID: []int64{5500203},
	}); err != nil {
		t.Fatalf("Fix4 positive control Kind=video_note forward under allow_video_notes=true & allow_send_video=false failed: %v", err)
	}

	// --- Fix 5: Regular video (Kind=video, video/mp4) rejected as GIF; GlobalProtectContent & 500 INTERNAL on MessagesSendInlineBotResult ---
	regVidTGID := gw.idMap.FileID("f_i5_mt_regvid")
	regVidHash := gw.idMap.AccessHash("doc", regVidTGID)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: regVidTGID, AccessHash: regVidHash},
	})
	assertTGError(t, "Fix5 MessagesSaveGif on regular video/mp4 (Kind=video)", err, 400, "GIF_ID_INVALID")

	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendInlineBotResultRequest{
		Peer: bobPeer, RandomID: 5500301, QueryID: 1, ID: "saved:f_i5_mt_regvid",
	})
	assertTGError(t, "Fix5 MessagesSendInlineBotResult on regular video/mp4 (Kind=video)", err, 403, "MEDIA_INVALID")

	// Genuine MP4 GIF (Kind=gif, video/mp4) STILL accepted by MessagesSaveGif & MessagesSendInlineBotResult!
	mp4GifTGID := gw.idMap.FileID("f_i5_mt_mp4gif")
	mp4GifHash := gw.idMap.AccessHash("doc", mp4GifTGID)
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSaveGifRequest{
		ID: &tg.InputDocument{ID: mp4GifTGID, AccessHash: mp4GifHash},
	}); err != nil {
		t.Fatalf("Fix5 positive control MessagesSaveGif on Kind=gif video/mp4 failed: %v", err)
	}

	// Share Alice's genuine GIF in DM so Bob can access it, then enable GlobalProtectContent=true -> Bob MUST get 403 CHAT_FORWARDS_RESTRICTED!
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i5_shared_gif", ChannelID: dmAliceBob, ChannelType: models.ChannelTypePerson,
		FromUID: uAlice.UID, MsgType: models.MsgTypeFile,
		PayloadJSON: `{"type":3,"file_id":"f_i5_mt_gif","url":"/api/v1/media/f_i5_mt_gif","is_animated":true}`,
		CreatedAt:   time.Now(),
	})
	sys.Features.GlobalProtectContent = true
	_ = memSt.UpdateSettings(ctx, sys)

	_, err = callRPC(t, gw, sBob, &tg.MessagesSendInlineBotResultRequest{
		Peer: carolPeer, RandomID: 5500302, QueryID: 1, ID: "saved:f_i5_mt_gif",
	})
	assertTGError(t, "Fix5 MessagesSendInlineBotResult GlobalProtectContent blocks Bob", err, 403, "CHAT_FORWARDS_RESTRICTED")

	// Uploader Alice STILL succeeds under GlobalProtectContent=true!
	if _, err := callRPC(t, gw, sAlice, &tg.MessagesSendInlineBotResultRequest{
		Peer: bobPeer, RandomID: 5500303, QueryID: 1, ID: "saved:f_i5_mt_gif",
	}); err != nil {
		t.Fatalf("Fix5 uploader Alice sending own GIF under GlobalProtectContent=true failed: %v", err)
	}

	sys.Features.GlobalProtectContent = false
	_ = memSt.UpdateSettings(ctx, sys)

	// DB error injection -> MessagesSendInlineBotResult MUST fail-closed with 500 INTERNAL!
	failSt.failGetMediaFile.Store(true)
	_, err = callRPC(t, gw, sBob, &tg.MessagesSendInlineBotResultRequest{
		Peer: carolPeer, RandomID: 5500304, QueryID: 1, ID: "saved:f_i5_mt_gif",
	})
	failSt.failGetMediaFile.Store(false)
	assertTGError(t, "Fix5 MessagesSendInlineBotResult GetMediaFile DB error", err, 500, "INTERNAL")

	failSt.failListUserGIFs.Store(true)
	_, err = callRPC(t, gw, sBob, &tg.MessagesSendInlineBotResultRequest{
		Peer: carolPeer, RandomID: 5500305, QueryID: 1, ID: "saved:f_i5_mt_gif",
	})
	failSt.failListUserGIFs.Store(false)
	assertTGError(t, "Fix5 MessagesSendInlineBotResult ListUserGIFs DB error", err, 500, "INTERNAL")

	failSt.failCanAccessMedia.Store(true)
	_, err = callRPC(t, gw, sBob, &tg.MessagesSendInlineBotResultRequest{
		Peer: carolPeer, RandomID: 5500306, QueryID: 1, ID: "saved:f_i5_mt_gif",
	})
	failSt.failCanAccessMedia.Store(false)
	assertTGError(t, "Fix5 MessagesSendInlineBotResult CanUserAccessMediaFile DB error", err, 500, "INTERNAL")

	failSt.failProtForUser.Store(true)
	_, err = callRPC(t, gw, sBob, &tg.MessagesSendInlineBotResultRequest{
		Peer: carolPeer, RandomID: 5500307, QueryID: 1, ID: "saved:f_i5_mt_gif",
	})
	failSt.failProtForUser.Store(false)
	assertTGError(t, "Fix5 MessagesSendInlineBotResult IsMediaFileProtectedForUser DB error", err, 500, "INTERNAL")

	// --- Fix 6: GIF Upload Allowlist + Post-Sniff application/octet-stream PNG/MP4 Gate ---
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	_ = memSt.UpdateSettings(ctx, sys)

	badGIFPayloads := []struct {
		name string
		mime string
		data []byte
	}{
		{"leading_newline_pdf", "image/gif", []byte("\n%PDF-1.7\n%smuggled-pdf-body\n%%EOF\n")},
		{"svg_payload", "image/gif", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><text>secret</text></svg>`)},
		{"tiff_payload", "image/gif", []byte{'I', 'I', 0x2a, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		{"csv_plaintext", "image/gif", []byte("name,salary,ssn\nalice,999999,123-45-6789\n")},
		{"elf_as_video_gif", "video/mp4", []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
	}
	for idx, tc := range badGIFPayloads {
		upID := int64(5500400 + idx)
		uploadPart(sAlice, upID, tc.data)
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:       &tg.InputFile{ID: upID, Parts: 1, Name: tc.name + ".gif"},
				MimeType:   tc.mime,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAnimated{}},
			},
		})
		assertTGError(t, "Fix6 GIF allowlist "+tc.name, err, 400, "MEDIA_INVALID")
	}

	// Verify positive container magic allowlist (GIF87a, GIF89a, video ISO BMFF MP4/MOV, WebM EBML; OggS strictly removed).
	for _, tc := range []struct {
		mime string
		data []byte
	}{
		{"image/gif", gifBytes},
		{"video/mp4", gifBytes},
		{"video/mp4", mp4Bytes},
		{"video/webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81}},
	} {
		if !isAllowedGIFUploadBytes(tc.data, tc.mime) {
			t.Fatalf("Fix6 isAllowedGIFUploadBytes(%q, %x) unexpectedly rejected valid container magic", tc.mime, tc.data[:4])
		}
	}

	// Post-sniff gate: ForceFile=true, MimeType="application/octet-stream", Name="secret_photo.dat" with real PNG bytes!
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = true
	_ = memSt.UpdateSettings(ctx, sys)

	uploadPart(sAlice, 5500501, pngBytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 5500501,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: 5500501, Parts: 1, Name: "secret_photo.dat"},
			MimeType:  "application/octet-stream",
		},
	})
	assertTGError(t, "Fix6 post-sniff octet-stream PNG in SendMedia (allow_send_image=false)", err, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	uploadPart(sAlice, 5500502, pngBytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: bobPeer,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: 5500502, Parts: 1, Name: "secret_photo.dat"},
			MimeType:  "application/octet-stream",
		},
	})
	assertTGError(t, "Fix6 post-sniff octet-stream PNG in UploadMedia (allow_send_image=false)", err, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	// When allow_send_image=true & allow_send_original_image=false -> MUST block 403 CHAT_SEND_MEDIA_FORBIDDEN!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	_ = memSt.UpdateSettings(ctx, sys)

	uploadPart(sAlice, 5500503, pngBytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 5500503,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: 5500503, Parts: 1, Name: "secret_photo.dat"},
			MimeType:  "application/octet-stream",
		},
	})
	assertTGError(t, "Fix6 post-sniff octet-stream PNG in SendMedia (allow_send_original_image=false)", err, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	// Post-sniff video gate: ForceFile=true, MimeType="application/octet-stream", Name="secret_vid.dat" with MP4 bytes when allow_send_video=false!
	sys.Features.AllowSendVideo = false
	_ = memSt.UpdateSettings(ctx, sys)

	uploadPart(sAlice, 5500504, mp4Bytes)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 5500504,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: 5500504, Parts: 1, Name: "secret_vid.dat"},
			MimeType:  "application/octet-stream",
		},
	})
	assertTGError(t, "Fix6 post-sniff octet-stream MP4 in SendMedia (allow_send_video=false)", err, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")
}

func TestRound28_Iter6_MTProto_PreCommitSniffISOBMFFSecondaryAndInline500(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 929601, "test01", "Test123456!")
	_, uBob := signInTestSession(t, gw, 929602, "test02", "Test123456!")
	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")

	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	aliceTGID := gw.idMap.UserID(ctx, memSt, uAlice.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}

	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	pngBytes := pngBuf.Bytes()
	gifBytes := makeMTProtoTestGIFBytes(t, 16, 16)
	mp4Isom := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomavc1")
	mp4Mp42 := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	movQt := []byte("\x00\x00\x00\x14ftypqt  \x20\x05\x03\x00qt  ")
	avifBytes := []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1")
	heicBytes := []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00heicmif1")
	m4aBytes := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A isom")
	oggBytes := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00OpusHead")
	evilFtyp := []byte("\x00\x00\x00\x18ftypEVIL\x00\x00\x00\x00SECRET_DATA")
	webmBytes := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81}

	uploadPart := func(sess *liveSession, upID int64, data []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sess, &tg.UploadSaveFilePartRequest{
			FileID: upID, FilePart: 0, Bytes: data,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", upID, err)
		}
	}

	// --- Root Fix 3A: Strict ISO BMFF brand allowlist, remove OggS, enforce image/gif magic alignment ---
	for _, tc := range []struct {
		name string
		mime string
		data []byte
		want bool
	}{
		{"gif89a_as_image_gif", "image/gif", gifBytes, true},
		{"gif87a_as_image_gif", "image/gif", []byte("GIF87a\x01\x00\x01\x00\x00\x00\x00;"), true},
		{"mp4_isom_as_video", "video/mp4", mp4Isom, true},
		{"mp4_mp42_as_video", "video/mp4", mp4Mp42, true},
		{"mov_qt_as_video", "video/quicktime", movQt, true},
		{"webm_as_video", "video/webm", webmBytes, true},
		{"mp4_as_image_gif_rejected", "image/gif", mp4Mp42, false},
		{"webm_as_image_gif_rejected", "image/gif", webmBytes, false},
		{"avif_rejected", "video/mp4", avifBytes, false},
		{"heic_rejected", "video/mp4", heicBytes, false},
		{"m4a_rejected", "video/mp4", m4aBytes, false},
		{"ogg_rejected", "video/mp4", oggBytes, false},
		{"evil_ftyp_rejected", "video/mp4", evilFtyp, false},
		{"bad_boxsize_rejected", "video/mp4", []byte("\x00\x00\x00\x08ftypisom\x00\x00\x00\x00"), false},
	} {
		if got := isAllowedGIFUploadBytes(tc.data, tc.mime); got != tc.want {
			t.Fatalf("isAllowedGIFUploadBytes[%s] = %v, want %v", tc.name, got, tc.want)
		}
	}

	// E2E MessagesSendMedia with bad GIF brands & image/gif+mp4 -> 400 MEDIA_INVALID!
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowSendVoice = false
	_ = memSt.UpdateSettings(ctx, sys)

	for i, tc := range []struct {
		name string
		mime string
		data []byte
	}{
		{"e2e_avif_gif", "video/mp4", avifBytes},
		{"e2e_heic_gif", "video/mp4", heicBytes},
		{"e2e_m4a_gif", "video/mp4", m4aBytes},
		{"e2e_ogg_gif", "video/mp4", oggBytes},
		{"e2e_evil_ftyp_gif", "video/mp4", evilFtyp},
		{"e2e_mp4_with_image_gif_mime", "image/gif", mp4Mp42},
	} {
		upID := int64(6600100 + i)
		uploadPart(sAlice, upID, tc.data)
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:       &tg.InputFile{ID: upID, Parts: 1, Name: tc.name + ".mp4"},
				MimeType:   tc.mime,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAnimated{}},
			},
		})
		assertTGError(t, "Iter6 GIF strict allowlist "+tc.name, err, 400, "MEDIA_INVALID")
	}

	// --- Root Fix 3B: Always-sniff pre-commit gate across BOTH MessagesSendMedia & MessagesUploadMedia (0 orphans!) ---
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	_ = memSt.UpdateSettings(ctx, sys)

	beforeSaves := failSt.saveMediaCalls.Load()
	beforeDirEntries, _ := os.ReadDir(gw.mediaDirPath())

	preCommitCases := []struct {
		name     string
		mime     string
		fileName string
		data     []byte
		wantCode string
	}{
		{"xbinary_png", "application/x-binary", "secret_photo.png", pngBytes, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"xbinary_png_fake_gif_name", "application/x-binary", "fake.gif", pngBytes, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"xbinary_mp4_isom", "application/x-binary", "secret_vid.mp4", mp4Isom, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"octet_stream_ftypisom_dat", "application/octet-stream", "secret.dat", mp4Isom, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"octet_stream_ftypqt_dat", "application/octet-stream", "secret.dat", movQt, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"octet_stream_heic_dat", "application/octet-stream", "secret.dat", heicBytes, "CHAT_SEND_PHOTOS_FORBIDDEN"},
	}
	for i, tc := range preCommitCases {
		idSend := int64(6600200 + i*2)
		uploadPart(sAlice, idSend, tc.data)
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: idSend,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: idSend, Parts: 1, Name: tc.fileName},
				MimeType:  tc.mime,
			},
		})
		assertTGError(t, "Iter6 pre-commit SendMedia "+tc.name, err, 403, tc.wantCode)

		idUp := int64(6600201 + i*2)
		uploadPart(sAlice, idUp, tc.data)
		_, err = callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
			Peer: bobPeer,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: idUp, Parts: 1, Name: tc.fileName},
				MimeType:  tc.mime,
			},
		})
		assertTGError(t, "Iter6 pre-commit UploadMedia "+tc.name, err, 403, tc.wantCode)
	}
	if afterSaves := failSt.saveMediaCalls.Load(); afterSaves != beforeSaves {
		t.Fatalf("Iter6 in-RAM pre-commit rejection leaked %d orphaned SaveMediaFile calls!", afterSaves-beforeSaves)
	}
	if afterDirEntries, _ := os.ReadDir(gw.mediaDirPath()); len(afterDirEntries) != len(beforeDirEntries) {
		t.Fatalf("Iter6 in-RAM pre-commit rejection wrote %d orphaned disk files!", len(afterDirEntries)-len(beforeDirEntries))
	}

	// Also verify >4MB spill path (9 x 512KB InputFileBig) rejects application/x-binary ftypisom MP4 pre-commit with 0 committed DB/disk media files!
	const spillBigID int64 = 6600299
	const spillParts = 9
	chunk512K := make([]byte, 512*1024)
	for p := 0; p < spillParts; p++ {
		partBytes := chunk512K
		if p == 0 {
			firstPart := make([]byte, 512*1024)
			copy(firstPart, mp4Isom)
			partBytes = firstPart
		}
		if _, err := callRPC(t, gw, sAlice, &tg.UploadSaveBigFilePartRequest{
			FileID: spillBigID, FilePart: p, FileTotalParts: spillParts, Bytes: partBytes,
		}); err != nil {
			t.Fatalf("UploadSaveBigFilePart(%d): %v", p, err)
		}
	}
	_, errSpill := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: spillBigID,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFileBig{ID: spillBigID, Parts: spillParts, Name: "big_secret.dat"},
			MimeType:  "application/x-binary",
		},
	})
	assertTGError(t, "Iter6 pre-commit >4MB spill x-binary ftypisom MP4", errSpill, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

	if afterSaves := failSt.saveMediaCalls.Load(); afterSaves != beforeSaves {
		t.Fatalf("Iter6 >4MB spill pre-commit rejection leaked %d orphaned SaveMediaFile calls!", afterSaves-beforeSaves)
	}
	if afterDirEntries, _ := os.ReadDir(gw.mediaDirPath()); len(afterDirEntries) > 0 {
		for _, e := range afterDirEntries {
			if len(e.Name()) >= 2 && e.Name()[:2] == "m_" {
				t.Fatalf("Iter6 >4MB spill pre-commit rejection left committed media file %q on disk!", e.Name())
			}
		}
	}

	// --- Root Fix 2: extractMediaFileIDFromURL ?/# stripping ---
	if got := extractMediaFileIDFromURL("https://evil.example/secret.png?/api/v1/media/f_i6_mt_gif"); got != "" {
		t.Fatalf("extractMediaFileIDFromURL query launder returned %q, want empty", got)
	}
	if got := extractMediaFileIDFromURL("https://evil.example/secret.png#/api/v1/media/f_i6_mt_gif"); got != "" {
		t.Fatalf("extractMediaFileIDFromURL fragment launder returned %q, want empty", got)
	}
	if got := extractMediaFileIDFromURL("f_i6_mt_gif?/api/v1/media/other"); got != "" {
		t.Fatalf("extractMediaFileIDFromURL bare-with-query returned %q, want empty", got)
	}
	if got := extractMediaFileIDFromURL("/api/v1/media/f_i6_mt_gif?exp=1&sig=2"); got != "f_i6_mt_gif" {
		t.Fatalf("extractMediaFileIDFromURL signed URL returned %q, want f_i6_mt_gif", got)
	}
	if got := extractMediaFileIDFromURL("f_i6_mt_gif"); got != "f_i6_mt_gif" {
		t.Fatalf("extractMediaFileIDFromURL bare token returned %q, want f_i6_mt_gif", got)
	}

	// Seed media files for secondary smuggling & external URL tests.
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i6_mt_gif", UploaderUID: uAlice.UID, Kind: "gif", FileName: "g.gif",
		MimeType: "image/gif", SizeBytes: int64(len(gifBytes)), StorageKey: "f_i6_mt_gif.gif", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i6_mt_png", UploaderUID: uAlice.UID, Kind: "image", FileName: "p.png",
		MimeType: "image/png", SizeBytes: int64(len(pngBytes)), StorageKey: "f_i6_mt_png.png", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i6_mt_mp4", UploaderUID: uAlice.UID, Kind: "video", FileName: "v.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Isom)), StorageKey: "f_i6_mt_mp4.mp4", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i6_mt_pdf", UploaderUID: uAlice.UID, Kind: "file", FileName: "d.pdf",
		MimeType: "application/pdf", SizeBytes: 64, StorageKey: "f_i6_mt_pdf.pdf", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i6_mt_vn", UploaderUID: uAlice.UID, Kind: "video_note", FileName: "vn.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Isom)), StorageKey: "f_i6_mt_vn.mp4", CreatedAt: time.Now(),
	})

	dmAliceSelf := auditChannelKey(uAlice.UID, uAlice.UID, models.ChannelTypePerson)

	// --- Root Fix 1: Secondary media smuggling across url/thumb_url/items, MsgTypeImage+PDF, MsgTypeFile+video_note, MsgTypeDice+PNG ---
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowDiceGames = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	_ = memSt.UpdateSettings(ctx, sys)

	secCases := []struct {
		name     string
		msgType  int
		payload  string
		wantCode string
	}{
		{"file_gif_plus_url_png", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_gif","url":"/api/v1/media/f_i6_mt_png"}`, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"file_gif_plus_thumb_url_png", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_gif","thumb_url":"/api/v1/media/f_i6_mt_png"}`, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"file_gif_plus_poster_url_mp4", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_gif","poster_url":"/api/v1/media/f_i6_mt_mp4"}`, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"file_gif_plus_items_png", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_gif","items":[{"file_id":"f_i6_mt_png"}]}`, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"file_pdf_plus_video_note", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_pdf","thumb_file_id":"f_i6_mt_vn"}`, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN"},
		{"dice_plus_png", models.MsgTypeDice, `{"type":16,"emoji":"🎲","file_id":"f_i6_mt_png"}`, "CHAT_SEND_PHOTOS_FORBIDDEN"},
	}
	for i, tc := range secCases {
		sid := "sch_i6_sec_" + tc.name
		_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
			PayloadJSON: tc.payload, SendAt: time.Now().Add(time.Hour), Status: "pending",
		})
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: bobPeer, ID: []int{gw.idMap.MsgID(sid)},
		})
		assertTGError(t, "Iter6 scheduled secondary "+tc.name, err, 403, tc.wantCode)

		mid := "m_i6_sec_" + tc.name
		audit := &models.AuditMessage{
			MessageID: mid, ChannelID: dmAliceSelf, ChannelType: models.ChannelTypePerson,
			FromUID: uAlice.UID, MsgType: tc.msgType, PayloadJSON: tc.payload, CreatedAt: time.Now(),
		}
		_ = memSt.SaveAuditMessage(ctx, audit)
		_, err = callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{audit.TGMsgID}, RandomID: []int64{int64(6600300 + i)},
		})
		assertTGError(t, "Iter6 forward secondary "+tc.name, err, 403, tc.wantCode)
	}

	// MsgTypeImage + secondary PDF when allow_send_image=true & allow_send_file=false -> MUST block 403 CHAT_SEND_DOCS_FORBIDDEN!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendFile = false
	_ = memSt.UpdateSettings(ctx, sys)

	imgPlusPDF := `{"type":2,"file_id":"f_i6_mt_png","thumb_file_id":"f_i6_mt_pdf"}`
	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_i6_img_pdf", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: imgPlusPDF, SendAt: time.Now().Add(time.Hour), Status: "pending",
	})
	_, err := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_i6_img_pdf")},
	})
	assertTGError(t, "Iter6 scheduled MsgTypeImage+PDF", err, 403, "CHAT_SEND_DOCS_FORBIDDEN")

	imgPDFAudit := &models.AuditMessage{
		MessageID: "m_i6_img_pdf", ChannelID: dmAliceSelf, ChannelType: models.ChannelTypePerson,
		FromUID: uAlice.UID, MsgType: models.MsgTypeImage, PayloadJSON: imgPlusPDF, CreatedAt: time.Now(),
	}
	_ = memSt.SaveAuditMessage(ctx, imgPDFAudit)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{imgPDFAudit.TGMsgID}, RandomID: []int64{6600350},
	})
	assertTGError(t, "Iter6 forward MsgTypeImage+PDF", err, 403, "CHAT_SEND_DOCS_FORBIDDEN")

	// External URL alongside uploaded GIF file_id & query/fragment GIF laundering -> blocked in BOTH Scheduled & Forward!
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendFile = false
	_ = memSt.UpdateSettings(ctx, sys)

	extCases := []struct {
		name     string
		msgType  int
		payload  string
		wantCode string
	}{
		{"query_gif_on_ext_png", models.MsgTypeImage, `{"type":2,"url":"https://evil.example/secret.png?/api/v1/media/f_i6_mt_gif","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"frag_gif_on_ext_pdf", models.MsgTypeFile, `{"type":3,"url":"https://evil.example/secret.pdf#/api/v1/media/f_i6_mt_gif","is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN"},
		{"fid_gif_plus_ext_png", models.MsgTypeImage, `{"type":2,"file_id":"f_i6_mt_gif","url":"https://evil.example/secret.png","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"fid_gif_plus_ext_pdf", models.MsgTypeFile, `{"type":3,"file_id":"f_i6_mt_gif","url":"https://evil.example/secret.pdf","is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN"},
	}
	for i, tc := range extCases {
		sid := "sch_i6_ext_" + tc.name
		_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
			PayloadJSON: tc.payload, SendAt: time.Now().Add(time.Hour), Status: "pending",
		})
		_, err := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: bobPeer, ID: []int{gw.idMap.MsgID(sid)},
		})
		assertTGError(t, "Iter6 scheduled extURL "+tc.name, err, 403, tc.wantCode)

		mid := "m_i6_ext_" + tc.name
		audit := &models.AuditMessage{
			MessageID: mid, ChannelID: dmAliceSelf, ChannelType: models.ChannelTypePerson,
			FromUID: uAlice.UID, MsgType: tc.msgType, PayloadJSON: tc.payload, CreatedAt: time.Now(),
		}
		_ = memSt.SaveAuditMessage(ctx, audit)
		_, err = callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{audit.TGMsgID}, RandomID: []int64{int64(6600400 + i)},
		})
		assertTGError(t, "Iter6 forward extURL "+tc.name, err, 403, tc.wantCode)
	}

	// Verify Bob STILL cannot access any of Alice's blocked files!
	for _, fid := range []string{"f_i6_mt_png", "f_i6_mt_mp4", "f_i6_mt_pdf", "f_i6_mt_vn"} {
		can, aErr := memSt.CanUserAccessMediaFile(ctx, uBob.UID, fid)
		if aErr != nil || can {
			t.Fatalf("Iter6 Bob CanUserAccessMediaFile(%s) = (%v, %v), want (false, nil)", fid, can, aErr)
		}
	}

	// --- Root Fix 4: MessagesSendInlineBotResult whole-RPC GetSettings DB outage MUST return 500 INTERNAL ---
	failSt.failGetSettings.Store(true)
	_, err = callRPC(t, gw, sAlice, &tg.MessagesSendInlineBotResultRequest{
		Peer: bobPeer, RandomID: 6600501, QueryID: 1, ID: "saved:f_i6_mt_gif",
	})
	failSt.failGetSettings.Store(false)
	assertTGError(t, "Iter6 MessagesSendInlineBotResult whole-RPC GetSettings DB outage", err, 500, "INTERNAL")
}

func TestRound28_Iter7_UniversalInvariants_MTProto(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 928701, "test01", "Test123456!")
	_, uBob := signInTestSession(t, gw, 928702, "test02", "Test123456!")
	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")

	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	aliceTGID := gw.idMap.UserID(ctx, memSt, uAlice.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}

	uploadPart := func(upID int64, data []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sAlice, &tg.UploadSaveFilePartRequest{
			FileID: upID, FilePart: 0, Bytes: data,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", upID, err)
		}
	}

	pngBytes := makeTinyTestPNG(t, 4, 4)
	mp4Isom := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2mp41")
	movQt := []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  ")
	heicBytes := []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic")
	f4vBytes := []byte("\x00\x00\x00\x18ftypf4v \x00\x00\x00\x00f4v isom")
	gp7Bytes := []byte("\x00\x00\x00\x18ftyp3gp7\x00\x00\x00\x003gp7isom")
	gifBytes := makeMTProtoTestGIFBytes(t, 16, 16)
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	elfBytes := []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	commentSVG := []byte("<!-- hidden comment -->\n<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"10\" height=\"10\"></svg>")
	jp2Bytes := []byte{0x00, 0x00, 0x00, 0x0c, 'j', 'P', ' ', ' ', 0x0d, 0x0a, 0x87, 0x0a, 0x00, 0x00, 0x00, 0x14}

	// ==================== Invariant 3 (BreakA): 2-Step Canonical MIME Commit + Revocation ====================
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowForwardMessages = true
	sys.Features.AllowSavedMessages = true
	sys.Features.AllowDiceGames = true
	_ = memSt.UpdateSettings(ctx, sys)

	type breakACase struct {
		name      string
		fileName  string
		mimeType  string
		raw       []byte
		wantMIME  string
		docObj    *tg.Document
		savedMsg  int
		schedTGID int
	}
	breakACases := []*breakACase{
		{name: "xbinary_png", fileName: "secret.png", mimeType: "application/x-binary", raw: pngBytes, wantMIME: "image/png"},
		{name: "octet_ftypisom_dat", fileName: "clip1.dat", mimeType: "application/octet-stream", raw: mp4Isom, wantMIME: "video/mp4"},
		{name: "octet_ftypqt_dat", fileName: "clip2.dat", mimeType: "application/octet-stream", raw: movQt, wantMIME: "video/quicktime"},
		{name: "octet_ftypheic_dat", fileName: "img.dat", mimeType: "application/octet-stream", raw: heicBytes, wantMIME: "image/heic"},
	}
	for i, tc := range breakACases {
		baseID := int64(7700100 + i*10)
		// 1. Upload via MessagesUploadMedia
		uploadPart(baseID, tc.raw)
		upRes, uErr := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
			Peer: &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: baseID, Parts: 1, Name: tc.fileName},
				MimeType:  tc.mimeType,
			},
		})
		if uErr != nil {
			t.Fatalf("Iter7 BreakA T=0 upload %s failed: %v", tc.name, uErr)
		}
		tc.docObj = upRes.(*tg.MessageMediaDocument).Document.(*tg.Document)
		goFID := gw.idMap.ResolveGoFileID(tc.docObj.ID)
		mf, mfErr := memSt.GetMediaFile(ctx, goFID)
		if mfErr != nil || mf == nil || mf.MimeType != tc.wantMIME {
			t.Fatalf("Iter7 BreakA canonical MIME [%s]: got %+v err=%v, want MimeType=%q", tc.name, mf, mfErr, tc.wantMIME)
		}

		// 2. Send to Saved Messages for Forward test
		uploadPart(baseID+1, tc.raw)
		savedRes, sErr := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerSelf{},
			RandomID: baseID + 1,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: baseID + 1, Parts: 1, Name: tc.fileName},
				MimeType:  tc.mimeType,
			},
		})
		if sErr != nil {
			t.Fatalf("Iter7 BreakA T=0 saved %s failed: %v", tc.name, sErr)
		}
		tc.savedMsg = extractSentMessage(t, savedRes).ID

		// 3. Schedule to Bob for Scheduled delivery test
		uploadPart(baseID+2, tc.raw)
		schedReq := &tg.MessagesSendMediaRequest{
			Peer:     bobPeer,
			RandomID: baseID + 2,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: baseID + 2, Parts: 1, Name: tc.fileName},
				MimeType:  tc.mimeType,
			},
		}
		schedReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
		scRes, scErr := callRPC(t, gw, sAlice, schedReq)
		if scErr != nil {
			t.Fatalf("Iter7 BreakA T=0 schedule %s failed: %v", tc.name, scErr)
		}
		tc.schedTGID = extractScheduledMsgID(t, scRes)
	}

	// T=1: Admin revokes image, original_image, and video (keeps allow_send_file=true)!
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowSendFile = true
	_ = memSt.UpdateSettings(ctx, sys)

	// T=2: ALL 12/12 vectors MUST be blocked 403!
	for i, tc := range breakACases {
		_, errDoc := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer:     bobPeer,
			RandomID: int64(7700500 + i),
			Media:    &tg.InputMediaDocument{ID: &tg.InputDocument{ID: tc.docObj.ID, AccessHash: tc.docObj.AccessHash}},
		})
		if errDoc == nil {
			t.Fatalf("Iter7 BreakA InputMediaDocument [%s] DELIVERED after flag revocation!", tc.name)
		}
		_, errFwd := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{tc.savedMsg}, RandomID: []int64{int64(7700600 + i)},
		})
		if errFwd == nil {
			t.Fatalf("Iter7 BreakA Forward [%s] DELIVERED after flag revocation!", tc.name)
		}
		_, errSch := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: bobPeer, ID: []int{tc.schedTGID},
		})
		if errSch == nil {
			t.Fatalf("Iter7 BreakA Scheduled [%s] DELIVERED after flag revocation!", tc.name)
		}
	}

	// Legacy DB row category fallback (pre-existing DB row with application/x-binary + .png / .mp4)
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_legacy_png", UploaderUID: uAlice.UID, Kind: "file", FileName: "legacy.png",
		MimeType: "application/x-binary", SizeBytes: int64(len(pngBytes)), StorageKey: "f_i7_legacy_png.bin", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_legacy_mp4", UploaderUID: uAlice.UID, Kind: "file", FileName: "legacy.mp4",
		MimeType: "application/x-binary", SizeBytes: int64(len(mp4Isom)), StorageKey: "f_i7_legacy_mp4.bin", CreatedAt: time.Now(),
	})
	for i, fid := range []string{"f_i7_legacy_png", "f_i7_legacy_mp4"} {
		did := gw.idMap.FileID(fid)
		_, errLeg := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: int64(7700700 + i),
			Media: &tg.InputMediaDocument{ID: &tg.InputDocument{ID: did, AccessHash: gw.idMap.AccessHash("doc", did)}},
		})
		if errLeg == nil {
			t.Fatalf("Iter7 legacy fallback InputMediaDocument [%s] expected 403, got nil", fid)
		}
	}

	// ==================== Invariant 4 (BreakD): Thumb Guard, Sticker/Video Magic Allowlists & Edge Containers ====================
	beforeSaves := failSt.saveMediaCalls.Load()

	// BreakD1: Client Thumb PNG on ForceFile .txt MUST return 403 CHAT_SEND_PHOTOS_FORBIDDEN (0 orphans)!
	uploadPart(7701001, []byte("benign text document"))
	uploadPart(7701002, pngBytes)
	thumbDoc := &tg.InputMediaUploadedDocument{
		ForceFile: true,
		File:      &tg.InputFile{ID: 7701001, Parts: 1, Name: "note.txt"},
		MimeType:  "text/plain",
	}
	thumbDoc.SetThumb(&tg.InputFile{ID: 7701002, Parts: 1, Name: "thumb.png"})
	_, errThumbSend := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 7701001, Media: thumbDoc})
	assertTGError(t, "Iter7 BreakD1 sendMedia ForceFile+Thumb PNG", errThumbSend, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")
	_, errThumbUp := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{Peer: bobPeer, Media: thumbDoc})
	assertTGError(t, "Iter7 BreakD1 uploadMedia ForceFile+Thumb PNG", errThumbUp, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	// BreakD4: Edge containers (<!--><svg>, JP2, f4v, 3gp7) on ForceFile with application/x-binary -> 403 (0 orphans)!
	edgeCases := []struct {
		name     string
		raw      []byte
		wantCode string
	}{
		{"comment_svg", commentSVG, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"jp2_sigbox", jp2Bytes, "CHAT_SEND_PHOTOS_FORBIDDEN"},
		{"mp4_f4v", f4vBytes, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"mp4_3gp7", gp7Bytes, "CHAT_SEND_VIDEOS_FORBIDDEN"},
	}
	for i, tc := range edgeCases {
		upID := int64(7701100 + i)
		uploadPart(upID, tc.raw)
		_, errEdge := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      &tg.InputFile{ID: upID, Parts: 1, Name: "edge.dat"},
				MimeType:  "application/x-binary",
			},
		})
		assertTGError(t, "Iter7 BreakD4 "+tc.name, errEdge, 403, tc.wantCode)
	}

	// BreakD2: DocumentAttributeSticker with PDF/ELF/HEIC/MP4 -> 400 MEDIA_INVALID (0 orphans)!
	sys.Features.AllowSendFile = false
	sys.Features.AllowStickersAndGIF = true
	_ = memSt.UpdateSettings(ctx, sys)

	badStickers := []struct {
		name string
		raw  []byte
	}{
		{"sticker_pdf", pdfBytes},
		{"sticker_elf", elfBytes},
		{"sticker_heic", heicBytes},
		{"sticker_mp4", mp4Isom},
	}
	for i, tc := range badStickers {
		upID := int64(7701200 + i)
		uploadPart(upID, tc.raw)
		_, errStk := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: upID, Parts: 1, Name: "fake.webp"},
				MimeType: "image/webp",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}},
				},
			},
		})
		assertTGError(t, "Iter7 BreakD2 "+tc.name, errStk, 400, "MEDIA_INVALID")
	}

	// BreakD3: DocumentAttributeVideo (normal & round) with PNG/PDF -> 400 MEDIA_INVALID (0 orphans)!
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	_ = memSt.UpdateSettings(ctx, sys)

	badVideos := []struct {
		name  string
		raw   []byte
		round bool
	}{
		{"video_png", pngBytes, false},
		{"video_pdf", pdfBytes, false},
		{"video_elf", elfBytes, false},
		{"video_heic", heicBytes, false},
		{"round_pdf", pdfBytes, true},
	}
	for i, tc := range badVideos {
		upID := int64(7701300 + i)
		uploadPart(upID, tc.raw)
		_, errVid := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: upID, Parts: 1, Name: "fake.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 3, W: 320, H: 240, RoundMessage: tc.round},
				},
			},
		})
		assertTGError(t, "Iter7 BreakD3 "+tc.name, errVid, 400, "MEDIA_INVALID")
	}

	if afterSaves := failSt.saveMediaCalls.Load(); afterSaves != beforeSaves {
		t.Fatalf("Iter7 BreakD pre-commit rejections leaked %d orphaned SaveMediaFile calls!", afterSaves-beforeSaves)
	}

	// ==================== Invariant 1 (BreakB): Tight skipPrimaryID & No MsgTypeText exemption ====================
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_gif", UploaderUID: uAlice.UID, Kind: "gif", FileName: "g.gif",
		MimeType: "image/gif", SizeBytes: int64(len(gifBytes)), StorageKey: "f_i7_mt_gif.gif", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_png", UploaderUID: uAlice.UID, Kind: "image", FileName: "p.png",
		MimeType: "image/png", SizeBytes: int64(len(pngBytes)), StorageKey: "f_i7_mt_png.png", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_origpng", UploaderUID: uAlice.UID, Kind: "file", FileName: "orig.png",
		MimeType: "image/png", SizeBytes: int64(len(pngBytes)), StorageKey: "f_i7_mt_origpng.png", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_mp4", UploaderUID: uAlice.UID, Kind: "video", FileName: "v.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Isom)), StorageKey: "f_i7_mt_mp4.mp4", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_pdf", UploaderUID: uAlice.UID, Kind: "file", FileName: "d.pdf",
		MimeType: "application/pdf", SizeBytes: int64(len(pdfBytes)), StorageKey: "f_i7_mt_pdf.pdf", CreatedAt: time.Now(),
	})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i7_mt_vn", UploaderUID: uAlice.UID, Kind: "video_note", FileName: "vn.mp4",
		MimeType: "video/mp4", SizeBytes: int64(len(mp4Isom)), StorageKey: "f_i7_mt_vn.mp4", CreatedAt: time.Now(),
	})

	dmAliceSelf := auditChannelKey(uAlice.UID, uAlice.UID, models.ChannelTypePerson)

	assertSchedAndFwdBlocked := func(label string, targetPeer tg.InputPeerClass, targetChID string, targetChType uint8, msgType int, payloadJSON string, wantCode string, randSeed int64) {
		t.Helper()
		sid := "sch_i7_" + label
		_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
			ID: sid, OwnerUID: uAlice.UID, ChannelID: targetChID, ChannelType: targetChType,
			PayloadJSON: payloadJSON, SendAt: time.Now().Add(time.Hour), Status: "pending",
		})
		_, sErr := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: targetPeer, ID: []int{gw.idMap.MsgID(sid)},
		})
		assertTGError(t, "Iter7 Scheduled "+label, sErr, 403, wantCode)

		mid := "m_i7_" + label
		audit := &models.AuditMessage{
			MessageID: mid, ChannelID: dmAliceSelf, ChannelType: models.ChannelTypePerson,
			FromUID: uAlice.UID, MsgType: msgType, PayloadJSON: payloadJSON, CreatedAt: time.Now(),
		}
		_ = memSt.SaveAuditMessage(ctx, audit)
		_, fErr := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: alicePeer, ToPeer: targetPeer, ID: []int{audit.TGMsgID}, RandomID: []int64{randSeed},
		})
		assertTGError(t, "Iter7 Forward "+label, fErr, 403, wantCode)
	}

	// BreakB1 & B2: allow_send_image=true, allow_send_original_image=false, allow_send_file=false, allow_send_video=false
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = true
	_ = memSt.UpdateSettings(ctx, sys)

	assertSchedAndFwdBlocked("B1_img_primary_pdf", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_pdf"}`, "CHAT_SEND_DOCS_FORBIDDEN", 7702001)
	assertSchedAndFwdBlocked("B1_img_primary_mp4", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_mp4"}`, "CHAT_SEND_VIDEOS_FORBIDDEN", 7702002)
	assertSchedAndFwdBlocked("B2_img_primary_origpng", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_origpng"}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702003)
	assertSchedAndFwdBlocked("B3_round_vn_primary_regvid", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeVideoNote,
		`{"type":9,"file_id":"f_i7_mt_mp4","round_message":true}`, "CHAT_SEND_VIDEOS_FORBIDDEN", 7702004)

	// MsgTypeText with secondary attachment MUST also be blocked!
	sys.Features.AllowSendImage = false
	_ = memSt.UpdateSettings(ctx, sys)
	assertSchedAndFwdBlocked("B4_text_attachments_png", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeText,
		`{"type":1,"text":"hi","attachments":[{"file_id":"f_i7_mt_png"}]}`, "CHAT_SEND_PHOTOS_FORBIDDEN", 7702005)

	// ==================== Invariant 5 (BreakC): External-Host & Path-Prefix URL Laundering ====================
	for _, badURL := range []string{
		"https://evil.example/secret.png/api/v1/media/f_i7_mt_gif",
		"/secret.png/api/v1/media/f_i7_mt_gif",
		"/api/v1/media/f_i7_mt_gif/secret.png",
		"//evil.example/api/v1/media/f_i7_mt_gif",
	} {
		if got := extractMediaFileIDFromURL(badURL); got != "" {
			t.Fatalf("Iter7 BreakC extractMediaFileIDFromURL(%q) = %q, want empty", badURL, got)
		}
	}
	for _, badOSS := range []string{
		"https://evil.example/secret.png/oss-media/f_i7_mt_gif.gif",
		"/secret.png/oss-media/f_i7_mt_gif.gif",
		"/oss-media/../f_i7_mt_gif.gif",
	} {
		if got := extractOSSStorageKeyFromURLMT(badOSS); got != "" {
			t.Fatalf("Iter7 BreakC extractOSSStorageKeyFromURLMT(%q) = %q, want empty", badOSS, got)
		}
	}

	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	_ = memSt.UpdateSettings(ctx, sys)

	assertSchedAndFwdBlocked("C1_ext_path_prefix_media", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_gif","url":"https://evil.example/secret.png/api/v1/media/f_i7_mt_gif","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702101)
	assertSchedAndFwdBlocked("C2_ext_host_media", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_gif","url":"https://evil.example/api/v1/media/f_i7_mt_gif","is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN", 7702102)
	assertSchedAndFwdBlocked("C3_trailing_seg_png", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_gif","url":"/api/v1/media/f_i7_mt_gif/secret.png","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702103)
	assertSchedAndFwdBlocked("C4_ext_path_prefix_oss", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeImage,
		`{"type":2,"file_id":"f_i7_mt_gif","url":"https://evil.example/secret.png/oss-media/f_i7_mt_gif.gif","is_animated":true}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702104)
	assertSchedAndFwdBlocked("C5_ext_host_oss", bobPeer, uBob.UID, models.ChannelTypePerson, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_gif","url":"https://evil.example/oss-media/f_i7_mt_gif.gif","is_animated":true}`, "CHAT_SEND_DOCS_FORBIDDEN", 7702105)

	// ==================== Invariant 1 (BreakE): Group Granular Secondary Media Restrictions ====================
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowDiceGames = true
	_ = memSt.UpdateSettings(ctx, sys)

	const grpRestricted = "g_i7_mt_restricted"
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: grpRestricted, Name: "Iter7 Restricted", OwnerUID: uBob.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_photos":true,"send_videos":true,"send_roundvideos":true,"send_gifs":true}`,
	})
	_ = memSt.AddGroupMembers(ctx, grpRestricted, []string{uBob.UID, uAlice.UID})
	grpTGID := gw.idMap.GroupID(ctx, memSt, grpRestricted)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}

	assertSchedAndFwdBlocked("E1_file_thumb_png", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_pdf","thumb_url":"/api/v1/media/f_i7_mt_png"}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702201)
	assertSchedAndFwdBlocked("E2_file_poster_mp4", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_pdf","poster_url":"/api/v1/media/f_i7_mt_mp4"}`, "CHAT_SEND_VIDEOS_FORBIDDEN", 7702202)
	assertSchedAndFwdBlocked("E3_file_items_vn", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_pdf","items":[{"file_id":"f_i7_mt_vn"}]}`, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN", 7702203)
	assertSchedAndFwdBlocked("E4_dice_png", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeDice,
		`{"type":12,"emoji":"🎲","file_id":"f_i7_mt_png"}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702204)
	assertSchedAndFwdBlocked("E5_file_gif_dummy_thumb", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_gif","thumb_url":"https://example.com/dummy","is_animated":true}`, "CHAT_SEND_GIFS_FORBIDDEN", 7702205)
	assertSchedAndFwdBlocked("E6_store_parity_sub_png", grpPeer, grpRestricted, models.ChannelTypeGroup, models.MsgTypeFile,
		`{"type":3,"file_id":"f_i7_mt_pdf","thumb_url":"/foo/api/v1/media/f_i7_mt_png"}`, "CHAT_SEND_MEDIA_FORBIDDEN", 7702206)

	// Verify Bob STILL cannot access any blocked files!
	for _, fid := range []string{"f_i7_mt_png", "f_i7_mt_origpng", "f_i7_mt_mp4", "f_i7_mt_pdf", "f_i7_mt_vn"} {
		can, aErr := memSt.CanUserAccessMediaFile(ctx, uBob.UID, fid)
		if aErr != nil || can {
			t.Fatalf("Iter7 Bob CanUserAccessMediaFile(%s) = (%v, %v), want (false, nil)", fid, can, aErr)
		}
	}
}

func TestRound28_Iter8_MTProto_ThumbRevocationDirectGroupForceFileAndVideoMagic(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 928801, "test01", "Test123456!")
	_, uBob := signInTestSession(t, gw, 928802, "test02", "Test123456!")
	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")

	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}
	aliceTGID := gw.idMap.UserID(ctx, memSt, uAlice.UID)
	alicePeer := &tg.InputPeerUser{UserID: aliceTGID, AccessHash: gw.idMap.AccessHash("user", aliceTGID)}

	uploadPart := func(upID int64, data []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sAlice, &tg.UploadSaveFilePartRequest{
			FileID: upID, FilePart: 0, Bytes: data,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", upID, err)
		}
	}
	countDiskFiles := func() int {
		entries, _ := os.ReadDir(gw.mediaDirPath())
		return len(entries)
	}

	pngBytes := makeTinyTestPNG(t, 4, 4)
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	gifBytes := makeMTProtoTestGIFBytes(t, 16, 16)
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	oggBytes := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00OpusHead\x01\x01\x00\x00\x80\xbb\x00\x00")
	tgsBytes := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03, 0xab, 0xae, 0x05, 0x00}
	mpegPS := []byte{0x00, 0x00, 0x01, 0xba, 0x44, 0x00, 0x04, 0x00, 0x04, 0x01, 0x01, 0x89, 0xc3, 0xf8, 0x00, 0x00}
	mpegTS := make([]byte, 564)
	for i := 0; i < 3; i++ {
		mpegTS[i*188] = 0x47
		mpegTS[i*188+1] = 0x40
		mpegTS[i*188+2] = 0x00
		mpegTS[i*188+3] = byte(0x10 + i)
	}
	asciiG := bytes.Repeat([]byte("A"), 400)
	asciiG[0] = 'G'
	asciiG[188] = 'G'
	asciiG[376] = 'G'

	// ==================== Fix 3 (BreakF): Voice/Sticker Thumb, 2-Step ThumbKey Revocation & Multi-Path Group SendPhotos ====================
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVoice = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowMessageEdit = true
	sys.Features.AllowForwardMessages = true
	sys.Features.AllowScheduledMessages = true
	sys.Features.AllowSavedMessages = true
	_ = memSt.UpdateSettings(ctx, sys)

	beforeDB := failSt.saveMediaCalls.Load()
	beforeDisk := countDiskFiles()

	// BreakF1a: Voice + Thumb PNG blocked 403 when allow_send_image=false (0 orphans)
	uploadPart(8801001, oggBytes)
	uploadPart(8801002, pngBytes)
	voiceThumbDoc := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: 8801001, Parts: 1, Name: "voice.ogg"},
		MimeType: "audio/ogg",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeAudio{Voice: true, Duration: 2},
		},
	}
	voiceThumbDoc.SetThumb(&tg.InputFile{ID: 8801002, Parts: 1, Name: "thumb.png"})
	_, errVT := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 8801001, Media: voiceThumbDoc})
	assertTGError(t, "Iter8 BreakF1a Voice+Thumb", errVT, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	// BreakF1b: Sticker (.tgs) + Thumb PNG blocked 403 when allow_send_image=false (0 orphans)
	uploadPart(8801003, tgsBytes)
	uploadPart(8801004, pngBytes)
	stkThumbDoc := &tg.InputMediaUploadedDocument{
		File:     &tg.InputFile{ID: 8801003, Parts: 1, Name: "s.tgs"},
		MimeType: "application/x-tgsticker",
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}},
		},
	}
	stkThumbDoc.SetThumb(&tg.InputFile{ID: 8801004, Parts: 1, Name: "thumb.png"})
	_, errST := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 8801003, Media: stkThumbDoc})
	assertTGError(t, "Iter8 BreakF1b Sticker+Thumb", errST, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	if failSt.saveMediaCalls.Load() != beforeDB || countDiskFiles() != beforeDisk {
		t.Fatalf("Iter8 BreakF1 leaked orphans: db=%d->%d disk=%d->%d", beforeDB, failSt.saveMediaCalls.Load(), beforeDisk, countDiskFiles())
	}

	// BreakF2: 2-step revocation for pre-uploaded ForceFile .txt + Thumb PNG!
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	_ = memSt.UpdateSettings(ctx, sys)

	// Even with image flags enabled, voice+Thumb MUST strip ThumbKey!
	uploadPart(8801005, oggBytes)
	uploadPart(8801006, pngBytes)
	voiceOKDoc := &tg.InputMediaUploadedDocument{
		File:       &tg.InputFile{ID: 8801005, Parts: 1, Name: "voice.ogg"},
		MimeType:   "audio/ogg",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 2}},
	}
	voiceOKDoc.SetThumb(&tg.InputFile{ID: 8801006, Parts: 1, Name: "thumb.png"})
	vUpRes, vUpErr := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: voiceOKDoc})
	if vUpErr != nil {
		t.Fatalf("Iter8 voice+Thumb strip upload failed: %v", vUpErr)
	}
	vGoFID := gw.idMap.ResolveGoFileID(vUpRes.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if vMF, _ := memSt.GetMediaFile(ctx, vGoFID); vMF == nil || vMF.ThumbKey != "" {
		t.Fatalf("Iter8 voice MUST strip ThumbKey unconditionally, got %+v", vMF)
	}

	// T=0: Upload ForceFile note.txt + PNG Thumb across UploadMedia, Saved Messages, and Scheduled.
	noteBody := []byte("benign text document iter8 thumb revocation")
	makeFileWithThumb := func(fileID, thumbID int64) *tg.InputMediaUploadedDocument {
		uploadPart(fileID, noteBody)
		uploadPart(thumbID, pngBytes)
		d := &tg.InputMediaUploadedDocument{
			ForceFile: true,
			File:      &tg.InputFile{ID: fileID, Parts: 1, Name: "note.txt"},
			MimeType:  "text/plain",
		}
		d.SetThumb(&tg.InputFile{ID: thumbID, Parts: 1, Name: "thumb.png"})
		return d
	}
	upThumbRes, uErr := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: makeFileWithThumb(8801101, 8801102)})
	if uErr != nil {
		t.Fatalf("Iter8 BreakF2 T=0 upload failed: %v", uErr)
	}
	thDocObj := upThumbRes.(*tg.MessageMediaDocument).Document.(*tg.Document)

	savedThRes, sErr := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: &tg.InputPeerSelf{}, RandomID: 8801103, Media: makeFileWithThumb(8801103, 8801104)})
	if sErr != nil {
		t.Fatalf("Iter8 BreakF2 T=0 saved failed: %v", sErr)
	}
	savedThMsgID := extractSentMessage(t, savedThRes).ID

	schedThReq := &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 8801105, Media: makeFileWithThumb(8801105, 8801106)}
	schedThReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	schedThRes, scErr := callRPC(t, gw, sAlice, schedThReq)
	if scErr != nil {
		t.Fatalf("Iter8 BreakF2 T=0 schedule failed: %v", scErr)
	}
	schedThTGID := extractScheduledMsgID(t, schedThRes)

	// T=1: Revoke allow_send_image=false & allow_send_original_image=false (keep allow_send_file=true)!
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	_ = memSt.UpdateSettings(ctx, sys)

	// T=2: InputMediaDocument, Forward, Scheduled MUST ALL fail 403!
	_, errF2a := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 8801201,
		Media: &tg.InputMediaDocument{ID: &tg.InputDocument{ID: thDocObj.ID, AccessHash: thDocObj.AccessHash}},
	})
	assertTGError(t, "Iter8 BreakF2a InputMediaDocument ThumbKey revocation", errF2a, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	_, errF2b := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{savedThMsgID}, RandomID: []int64{8801202},
	})
	assertTGError(t, "Iter8 BreakF2b Forward ThumbKey revocation", errF2b, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	_, errF2c := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{schedThTGID},
	})
	assertTGError(t, "Iter8 BreakF2c Scheduled ThumbKey revocation", errF2c, 403, "CHAT_SEND_PHOTOS_FORBIDDEN")

	// Dedup check: re-uploading identical noteBody WITHOUT Thumb MUST NOT inherit prior ThumbKey!
	uploadPart(8801205, noteBody)
	cleanRes, cleanErr := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true, File: &tg.InputFile{ID: 8801205, Parts: 1, Name: "note.txt"}, MimeType: "text/plain",
		},
	})
	if cleanErr != nil {
		t.Fatalf("Iter8 clean note upload failed: %v", cleanErr)
	}
	cleanGoFID := gw.idMap.ResolveGoFileID(cleanRes.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if cleanMF, _ := memSt.GetMediaFile(ctx, cleanGoFID); cleanMF == nil || cleanMF.ThumbKey != "" {
		t.Fatalf("Iter8 dedup MUST NOT inherit old ThumbKey, got %+v", cleanMF)
	}

	// ==================== BreakF3 & Fix 4 (BreakG): Group Granular Restrictions Across ALL Direct & Indirect Paths ====================
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendFile = true
	_ = memSt.UpdateSettings(ctx, sys)

	const grpI8 = "g_i8_granular"
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: grpI8, Name: "Iter8 Granular", OwnerUID: uBob.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_photos":true,"send_videos":true,"send_gifs":true}`,
	})
	_ = memSt.AddGroupMembers(ctx, grpI8, []string{uBob.UID, uAlice.UID})
	grpTGID := gw.idMap.GroupID(ctx, memSt, grpI8)
	grpPeer := &tg.InputPeerChannel{ChannelID: grpTGID, AccessHash: gw.idMap.AccessHash("channel", grpTGID)}

	// Seed a sent text message and a pending scheduled message in grpI8 for EditMessage & EditScheduledMessage tests.
	seedGrpMsgRes, err := callRPC(t, gw, sAlice, &tg.MessagesSendMessageRequest{
		Peer: grpPeer, Message: "edit target i8", RandomID: 8802001,
	})
	if err != nil {
		t.Fatalf("seed group msg failed: %v", err)
	}
	seedGrpMsgID := extractSentMessage(t, seedGrpMsgRes).ID

	seedGrpSchReq := &tg.MessagesSendMessageRequest{Peer: grpPeer, Message: "sched edit target i8", RandomID: 8802002}
	seedGrpSchReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
	seedGrpSchRes, err := callRPC(t, gw, sAlice, seedGrpSchReq)
	if err != nil {
		t.Fatalf("seed group sched msg failed: %v", err)
	}
	seedGrpSchTGID := extractScheduledMsgID(t, seedGrpSchRes)

	// Pre-upload ForceFile PNG/MP4/GIF via UploadMedia for InputMediaDocument reuse tests in grpI8.
	preUp := func(upID int64, name, mime string, raw []byte) *tg.Document {
		uploadPart(upID, raw)
		r, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
			Peer:  &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedDocument{ForceFile: true, File: &tg.InputFile{ID: upID, Parts: 1, Name: name}, MimeType: mime},
		})
		if err != nil {
			t.Fatalf("preUp %s failed: %v", name, err)
		}
		return r.(*tg.MessageMediaDocument).Document.(*tg.Document)
	}
	prePNG := preUp(8802010, "p.png", "image/png", pngBytes)
	preMP4 := preUp(8802011, "v.mp4", "video/mp4", mp4Bytes)
	preGIF := preUp(8802012, "g.gif", "image/gif", gifBytes)

	beforeGrpDB := failSt.saveMediaCalls.Load()
	beforeGrpDisk := countDiskFiles()

	// BreakF3a: SendMedia ForceFile:false PDF + Thumb in SendPhotos=true group -> 403, 0 orphans!
	uploadPart(8802101, pdfBytes)
	uploadPart(8802102, pngBytes)
	pdfThumbDoc := &tg.InputMediaUploadedDocument{
		ForceFile: false, File: &tg.InputFile{ID: 8802101, Parts: 1, Name: "doc.pdf"}, MimeType: "application/pdf",
	}
	pdfThumbDoc.SetThumb(&tg.InputFile{ID: 8802102, Parts: 1, Name: "thumb.png"})
	_, errF3a := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: grpPeer, RandomID: 8802101, Media: pdfThumbDoc})
	assertTGError(t, "Iter8 BreakF3a SendMedia ForceFile:false PDF+Thumb", errF3a, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	// BreakF3b/c/d: SendMultiMedia, EditMessage, EditScheduledMessage, Forward with Thumb in SendPhotos=true group -> 403, 0 orphans!
	thForGrp := makeFileWithThumb(8802103, 8802104)
	_, errF3b := callRPC(t, gw, sAlice, &tg.MessagesSendMultiMediaRequest{
		Peer:       grpPeer,
		MultiMedia: []tg.InputSingleMedia{{Media: thForGrp, RandomID: 8802103}},
	})
	assertTGError(t, "Iter8 BreakF3b SendMultiMedia ForceFile+Thumb", errF3b, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	editThReq := &tg.MessagesEditMessageRequest{Peer: grpPeer, ID: seedGrpMsgID}
	editThReq.SetMedia(thForGrp)
	_, errF3c := callRPC(t, gw, sAlice, editThReq)
	assertTGError(t, "Iter8 BreakF3c EditMessage ForceFile+Thumb", errF3c, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	editSchThReq := &tg.MessagesEditMessageRequest{Peer: grpPeer, ID: seedGrpSchTGID}
	editSchThReq.SetMedia(thForGrp)
	editSchThReq.SetScheduleDate(int(time.Now().Add(3 * time.Hour).Unix()))
	_, errF3e := callRPC(t, gw, sAlice, editSchThReq)
	assertTGError(t, "Iter8 BreakF3e EditScheduledMessage ForceFile+Thumb", errF3e, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	_, errF3d := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: grpPeer, ID: []int{savedThMsgID}, RandomID: []int64{8802105},
	})
	assertTGError(t, "Iter8 BreakF3d Forward ForceFile+ThumbKey", errF3d, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	// BreakG: ForceFile / uncompressed PNG, MP4, GIF blocked across SendMedia, SendMultiMedia, EditMessage, EditScheduledMessage (0 orphans)!
	breakGCases := []struct {
		name      string
		forceFile bool
		fileName  string
		mime      string
		raw       []byte
		wantCode  string
	}{
		{"forcefile_png", true, "a.png", "image/png", pngBytes, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"uncompressed_png_noforce", false, "b.png", "image/png", pngBytes, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"forcefile_mp4", true, "c.mp4", "video/mp4", mp4Bytes, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"forcefile_gif", true, "d.gif", "image/gif", gifBytes, "CHAT_SEND_GIFS_FORBIDDEN"},
	}
	for i, tc := range breakGCases {
		upID := int64(8802200 + i*10)
		uploadPart(upID, tc.raw)
		docMedia := &tg.InputMediaUploadedDocument{
			ForceFile: tc.forceFile,
			File:      &tg.InputFile{ID: upID, Parts: 1, Name: tc.fileName},
			MimeType:  tc.mime,
		}
		_, e1 := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: grpPeer, RandomID: upID, Media: docMedia})
		assertTGError(t, "Iter8 BreakG SendMedia "+tc.name, e1, 403, tc.wantCode)

		_, e2 := callRPC(t, gw, sAlice, &tg.MessagesSendMultiMediaRequest{
			Peer: grpPeer, MultiMedia: []tg.InputSingleMedia{{Media: docMedia, RandomID: upID + 1}},
		})
		assertTGError(t, "Iter8 BreakG SendMultiMedia "+tc.name, e2, 403, tc.wantCode)

		edReq := &tg.MessagesEditMessageRequest{Peer: grpPeer, ID: seedGrpMsgID}
		edReq.SetMedia(docMedia)
		_, e3 := callRPC(t, gw, sAlice, edReq)
		assertTGError(t, "Iter8 BreakG EditMessage "+tc.name, e3, 403, tc.wantCode)

		edSchReq := &tg.MessagesEditMessageRequest{Peer: grpPeer, ID: seedGrpSchTGID}
		edSchReq.SetMedia(docMedia)
		edSchReq.SetScheduleDate(int(time.Now().Add(3 * time.Hour).Unix()))
		_, e4 := callRPC(t, gw, sAlice, edSchReq)
		assertTGError(t, "Iter8 BreakG EditScheduledMessage "+tc.name, e4, 403, tc.wantCode)
	}

	// InputMediaDocument reuse of ForceFile PNG/MP4/GIF into restricted group MUST also fail 403!
	for i, rc := range []struct {
		name     string
		doc      *tg.Document
		wantCode string
	}{
		{"reuse_png", prePNG, "CHAT_SEND_MEDIA_FORBIDDEN"},
		{"reuse_mp4", preMP4, "CHAT_SEND_VIDEOS_FORBIDDEN"},
		{"reuse_gif", preGIF, "CHAT_SEND_GIFS_FORBIDDEN"},
	} {
		_, errR := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: grpPeer, RandomID: int64(8802300 + i),
			Media: &tg.InputMediaDocument{ID: &tg.InputDocument{ID: rc.doc.ID, AccessHash: rc.doc.AccessHash}},
		})
		assertTGError(t, "Iter8 BreakG "+rc.name, errR, 403, rc.wantCode)
	}

	if failSt.saveMediaCalls.Load() != beforeGrpDB || countDiskFiles() != beforeGrpDisk {
		t.Fatalf("Iter8 BreakF3/BreakG leaked orphans: db=%d->%d disk=%d->%d", beforeGrpDB, failSt.saveMediaCalls.Load(), beforeGrpDisk, countDiskFiles())
	}

	// Positive control: benign PDF (no thumb) succeeds in SendPhotos/Videos/Gifs=true, SendDocs=false group!
	uploadPart(8802399, pdfBytes)
	if _, errOK := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpPeer, RandomID: 8802399,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: false, File: &tg.InputFile{ID: 8802399, Parts: 1, Name: "ok.pdf"}, MimeType: "application/pdf",
		},
	}); errOK != nil {
		t.Fatalf("Iter8 BreakG benign PDF positive control expected success, got: %v", errOK)
	}

	// ==================== Fix 5 (BreakH): Video Magic Hygiene (ASCII 'G' & OggS Rejected) + MPEG-TS/MPEG-PS Normalization ====================
	beforeVidDB := failSt.saveMediaCalls.Load()
	beforeVidDisk := countDiskFiles()

	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVoice = false
	sys.Features.AllowSendVideo = true
	sys.Features.AllowVideoNotes = true
	_ = memSt.UpdateSettings(ctx, sys)

	// BreakH1a & H1b: Plain ASCII text 'G'...'G' and OggS Opus audio rejected 400 MEDIA_INVALID on DocumentAttributeVideo!
	for i, bc := range []struct {
		name  string
		raw   []byte
		round bool
	}{
		{"ascii_G_video", asciiG, false},
		{"ascii_G_round", asciiG, true},
		{"oggs_opus_video", oggBytes, false},
		{"oggs_opus_round", oggBytes, true},
	} {
		upID := int64(8803000 + i)
		uploadPart(upID, bc.raw)
		_, errBadV := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:     &tg.InputFile{ID: upID, Parts: 1, Name: "fake.mp4"},
				MimeType: "video/mp4",
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeVideo{Duration: 3, W: 320, H: 240, RoundMessage: bc.round},
				},
			},
		})
		assertTGError(t, "Iter8 BreakH1 "+bc.name, errBadV, 400, "MEDIA_INVALID")
	}

	// BreakH2: Single-RPC ForceFile genuine 3-packet binary MPEG-TS & MPEG-PS blocked 403 under allow_send_video=false!
	sys.Features.AllowSendFile = true
	sys.Features.AllowSendVideo = false
	_ = memSt.UpdateSettings(ctx, sys)

	for i, mc := range []struct {
		name string
		raw  []byte
	}{
		{"single_rpc_mpegts", mpegTS},
		{"single_rpc_mpegps", mpegPS},
	} {
		upID := int64(8803100 + i)
		uploadPart(upID, mc.raw)
		_, errM := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true, File: &tg.InputFile{ID: upID, Parts: 1, Name: "stream.dat"}, MimeType: "application/x-binary",
			},
		})
		assertTGError(t, "Iter8 BreakH2 "+mc.name, errM, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")
	}

	if failSt.saveMediaCalls.Load() != beforeVidDB || countDiskFiles() != beforeVidDisk {
		t.Fatalf("Iter8 BreakH1/H2 leaked orphans: db=%d->%d disk=%d->%d", beforeVidDB, failSt.saveMediaCalls.Load(), beforeVidDisk, countDiskFiles())
	}

	// 2-step revocation for MPEG-PS & MPEG-TS: T=0 upload -> verify canonical MIME -> T=1 revoke -> T=2 blocked!
	sys.Features.AllowSendVideo = true
	_ = memSt.UpdateSettings(ctx, sys)

	type mpegRevCase struct {
		name     string
		raw      []byte
		wantMIME string
		doc      *tg.Document
		savedID  int
		schedID  int
	}
	mpegCases := []*mpegRevCase{
		{name: "mpeg_ps", raw: mpegPS, wantMIME: "video/mpeg"},
		{name: "mpeg_ts", raw: mpegTS, wantMIME: "video/mp2t"},
	}
	for i, tc := range mpegCases {
		base := int64(8803200 + i*10)
		uploadPart(base, tc.raw)
		rUp, eUp := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
			Peer: &tg.InputPeerSelf{},
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true, File: &tg.InputFile{ID: base, Parts: 1, Name: "clip.dat"}, MimeType: "application/x-binary",
			},
		})
		if eUp != nil {
			t.Fatalf("Iter8 BreakH 2-step T=0 upload %s failed: %v", tc.name, eUp)
		}
		tc.doc = rUp.(*tg.MessageMediaDocument).Document.(*tg.Document)
		goFID := gw.idMap.ResolveGoFileID(tc.doc.ID)
		if mf, _ := memSt.GetMediaFile(ctx, goFID); mf == nil || mf.MimeType != tc.wantMIME {
			t.Fatalf("Iter8 BreakH canonical MIME %s got %+v, want %q", tc.name, mf, tc.wantMIME)
		}

		uploadPart(base+1, tc.raw)
		rSav, eSav := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: &tg.InputPeerSelf{}, RandomID: base + 1,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true, File: &tg.InputFile{ID: base + 1, Parts: 1, Name: "clip.dat"}, MimeType: "application/x-binary",
			},
		})
		if eSav != nil {
			t.Fatalf("Iter8 BreakH 2-step T=0 saved %s failed: %v", tc.name, eSav)
		}
		tc.savedID = extractSentMessage(t, rSav).ID

		uploadPart(base+2, tc.raw)
		scReq := &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: base + 2,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true, File: &tg.InputFile{ID: base + 2, Parts: 1, Name: "clip.dat"}, MimeType: "application/x-binary",
			},
		}
		scReq.SetScheduleDate(int(time.Now().Add(2 * time.Hour).Unix()))
		scRes, eSc := callRPC(t, gw, sAlice, scReq)
		if eSc != nil {
			t.Fatalf("Iter8 BreakH 2-step T=0 sched %s failed: %v", tc.name, eSc)
		}
		tc.schedID = extractScheduledMsgID(t, scRes)
		if tc.schedID == 0 {
			t.Fatalf("Iter8 BreakH 2-step T=0 sched %s got zero schedID", tc.name)
		}
	}
	if mpegCases[0].schedID == mpegCases[1].schedID {
		t.Fatalf("Iter8 BreakH scheduled IDs collided: %d == %d", mpegCases[0].schedID, mpegCases[1].schedID)
	}

	// Revoke allow_send_video=false!
	sys.Features.AllowSendVideo = false
	_ = memSt.UpdateSettings(ctx, sys)

	for i, tc := range mpegCases {
		_, eD := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: int64(8803300 + i),
			Media: &tg.InputMediaDocument{ID: &tg.InputDocument{ID: tc.doc.ID, AccessHash: tc.doc.AccessHash}},
		})
		assertTGError(t, "Iter8 BreakH 2-step InputMediaDocument "+tc.name, eD, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

		_, eF := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
			FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{tc.savedID}, RandomID: []int64{int64(8803310 + i)},
		})
		assertTGError(t, "Iter8 BreakH 2-step Forward "+tc.name, eF, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

		_, eS := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
			Peer: bobPeer, ID: []int{tc.schedID},
		})
		assertTGError(t, "Iter8 BreakH 2-step Scheduled "+tc.name, eS, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")
	}

	// Legacy/direct Kind="video", MimeType="application/x-binary" via MsgTypeFile on Forward & Scheduled -> 403!
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{
		FileID: "f_i8_mt_vid_xbin", UploaderUID: uAlice.UID, Kind: "video", FileName: "clip.dat",
		MimeType: "application/x-binary", SizeBytes: int64(len(mpegPS)), StorageKey: "f_i8_mt_vid_xbin.dat", CreatedAt: time.Now(),
	})
	_ = memSt.CreateScheduledMessage(ctx, &models.ScheduledMessage{
		ID: "sch_i8_vid_xbin", OwnerUID: uAlice.UID, ChannelID: uBob.UID, ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":3,"file_id":"f_i8_mt_vid_xbin"}`, SendAt: time.Now().Add(time.Hour), Status: "pending",
	})
	_, eSchV := callRPC(t, gw, sAlice, &tg.MessagesSendScheduledMessagesRequest{
		Peer: bobPeer, ID: []int{gw.idMap.MsgID("sch_i8_vid_xbin")},
	})
	assertTGError(t, "Iter8 Fix5 Scheduled Kind=video(x-binary) via MsgTypeFile", eSchV, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

	dmAliceSelf := auditChannelKey(uAlice.UID, uAlice.UID, models.ChannelTypePerson)
	auditV := &models.AuditMessage{
		MessageID: "m_i8_vid_xbin", ChannelID: dmAliceSelf, ChannelType: models.ChannelTypePerson,
		FromUID: uAlice.UID, MsgType: models.MsgTypeFile, PayloadJSON: `{"type":3,"file_id":"f_i8_mt_vid_xbin"}`, CreatedAt: time.Now(),
	}
	_ = memSt.SaveAuditMessage(ctx, auditV)
	_, eFwdV := callRPC(t, gw, sAlice, &tg.MessagesForwardMessagesRequest{
		FromPeer: alicePeer, ToPeer: bobPeer, ID: []int{auditV.TGMsgID}, RandomID: []int64{8803401},
	})
	assertTGError(t, "Iter8 Fix5 Forward Kind=video(x-binary) via MsgTypeFile", eFwdV, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")
}

func extractScheduledMsgID(t *testing.T, res any) int {
	t.Helper()
	upds, ok := res.(*tg.Updates)
	if !ok {
		t.Fatalf("expected *tg.Updates from scheduled send, got %T", res)
	}
	for _, u := range upds.Updates {
		if nsm, ok := u.(*tg.UpdateNewScheduledMessage); ok {
			if m, ok := nsm.Message.(*tg.Message); ok && m.ID > 0 {
				return m.ID
			}
		}
	}
	t.Fatalf("expected UpdateNewScheduledMessage in %+v", upds.Updates)
	return 0
}

func TestRound28_Iter9_MTProto_DedupThumbOrderConfusionVoiceAndTTLGuard(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	failSt := &r28MTProtoFailStore{Store: memSt}
	gw.store = failSt
	ctx := context.Background()

	sAlice, uAlice := signInTestSession(t, gw, 928901, "test01", "Test123456!")
	sBob, uBob := signInTestSession(t, gw, 928902, "test02", "Test123456!")
	_ = memSt.AddFriend(ctx, uAlice.UID, uBob.UID, "")
	_ = memSt.AddFriend(ctx, uBob.UID, uAlice.UID, "")

	bobTGID := gw.idMap.UserID(ctx, memSt, uBob.UID)
	bobPeer := &tg.InputPeerUser{UserID: bobTGID, AccessHash: gw.idMap.AccessHash("user", bobTGID)}

	// Seed Eve for non-owner TTL burn guard tests.
	uEve := &models.User{UID: "u_i9_mt_eve", Username: "eve_mt_i9", Nickname: "EveMT9", Role: models.RoleMember}
	_ = memSt.CreateUser(ctx, uEve)

	// Build valid PNG thumbnail, gzip .tgs sticker, OggS voice, PDF, ELF, and video MP4 fixtures.
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	pngBytes := pngBuf.Bytes()
	tgsBytes := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0xab, 0x56, 0xca, 0x4b, 0xcc, 0x4d, 0x55, 0xb2, 0x52, 0xaa, 0x05, 0x00}
	oggBytes := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00Iter9-OpusHead-Voice-Payload")
	pdfBytes := []byte("%PDF-1.4\nIter9-Secret-PDF-Payload\n%%EOF")
	elfBytes := []byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00Iter9-ELF")
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isomIter9MP4")
	isomBytes := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00isomiso2Iter9ISOM")

	uploadPart := func(fileID int64, raw []byte) {
		t.Helper()
		if _, err := callRPC(t, gw, sAlice, &tg.UploadSaveFilePartRequest{
			FileID: fileID, FilePart: 0, Bytes: raw,
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%d): %v", fileID, err)
		}
	}
	uploadBigParts := func(fileID int64, raw []byte) int {
		t.Helper()
		const chunkSz = 512 * 1024
		totalParts := (len(raw) + chunkSz - 1) / chunkSz
		for p := 0; p < totalParts; p++ {
			start := p * chunkSz
			end := start + chunkSz
			if end > len(raw) {
				end = len(raw)
			}
			if _, err := callRPC(t, gw, sAlice, &tg.UploadSaveBigFilePartRequest{
				FileID: fileID, FilePart: p, FileTotalParts: totalParts, Bytes: raw[start:end],
			}); err != nil {
				t.Fatalf("UploadSaveBigFilePart(%d, part=%d): %v", fileID, p, err)
			}
		}
		return totalParts
	}
	countDiskFiles := func() int {
		entries, _ := os.ReadDir(gw.mediaDirPath())
		return len(entries)
	}

	// ==================== Fix 2 (BreakI): Symmetric SHA-256 Dedup & Direct-Upload Isolation ====================
	sys, _ := memSt.GetSettings(ctx)
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	sys.Features.AllowSendFile = true
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendVoice = true
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowSendVideo = true
	sys.Features.AllowAutoDelete = true
	_ = memSt.UpdateSettings(ctx, sys)

	const grpI9NoPhoto = "g_i9_nophoto"
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: grpI9NoPhoto, Name: "Iter9 NoPhoto", OwnerUID: uEve.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_photos":true}`,
	})
	_ = memSt.AddGroupMembers(ctx, grpI9NoPhoto, []string{uEve.UID, uAlice.UID, uBob.UID})
	grpNoPhotoTGID := gw.idMap.GroupID(ctx, memSt, grpI9NoPhoto)
	grpNoPhotoPeer := &tg.InputPeerChannel{ChannelID: grpNoPhotoTGID, AccessHash: gw.idMap.AccessHash("channel", grpNoPhotoTGID)}

	verifyBobCannotFetchThumb := func(label string, doc *tg.Document) {
		t.Helper()
		_, err := callRPC(t, gw, sBob, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
				ThumbSize:     "m",
			},
			Offset: 0,
			Limit:  65536,
		})
		if err == nil {
			t.Fatalf("Iter9 BreakI [%s]: Bob in SendPhotos=true group MUST NOT fetch ThumbSize='m'!", label)
		}
	}

	// BreakI-1: Clean .txt file sent to SendPhotos=true group -> then identical .txt + PNG Thumb uploaded to InputPeerSelf!
	cleanTxt := []byte("Iter9 BreakI1 clean report.txt content")
	uploadPart(9901001, cleanTxt)
	resCleanFile, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpNoPhotoPeer, RandomID: 9901001,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true, File: &tg.InputFile{ID: 9901001, Parts: 1, Name: "report.txt"}, MimeType: "text/plain",
		},
	})
	if err != nil {
		t.Fatalf("BreakI1 clean file send failed: %v", err)
	}
	cleanFileDoc := extractSentMessage(t, resCleanFile).Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
	cleanFileGoID := gw.idMap.ResolveGoFileID(cleanFileDoc.ID)

	uploadPart(9901002, cleanTxt)
	uploadPart(9901003, pngBytes)
	thFileMedia := &tg.InputMediaUploadedDocument{
		ForceFile: true, File: &tg.InputFile{ID: 9901002, Parts: 1, Name: "report.txt"}, MimeType: "text/plain",
	}
	thFileMedia.SetThumb(&tg.InputFile{ID: 9901003, Parts: 1, Name: "thumb.png"})
	resThFile, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{}, Media: thFileMedia,
	})
	if err != nil {
		t.Fatalf("BreakI1 thumbed upload failed: %v", err)
	}
	thFileGoID := gw.idMap.ResolveGoFileID(resThFile.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if thFileGoID == cleanFileGoID {
		t.Fatalf("BreakI1 Clean->Thumb dedup collided on FileID %s", cleanFileGoID)
	}
	if mfClean, _ := memSt.GetMediaFile(ctx, cleanFileGoID); mfClean == nil || mfClean.ThumbKey != "" {
		t.Fatalf("BreakI1 group clean file ThumbKey was mutated: %+v", mfClean)
	}
	if mfTh, _ := memSt.GetMediaFile(ctx, thFileGoID); mfTh == nil || mfTh.SHA256 != "" || mfTh.ThumbKey == "" {
		t.Fatalf("BreakI1 thumbed file must omit SHA256 and carry isolated ThumbKey: %+v", mfTh)
	}
	verifyBobCannotFetchThumb("BreakI1_file", cleanFileDoc)

	// BreakI-2: Clean .tgs sticker sent to SendPhotos=true group -> then identical .tgs + PNG Thumb uploaded to InputPeerSelf!
	uploadPart(9901011, tgsBytes)
	resCleanStk, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpNoPhotoPeer, RandomID: 9901011,
		Media: &tg.InputMediaUploadedDocument{
			File:       &tg.InputFile{ID: 9901011, Parts: 1, Name: "ok.tgs"},
			MimeType:   "application/x-tgsticker",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}}},
		},
	})
	if err != nil {
		t.Fatalf("BreakI2 clean sticker send failed: %v", err)
	}
	cleanStkDoc := extractSentMessage(t, resCleanStk).Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
	cleanStkGoID := gw.idMap.ResolveGoFileID(cleanStkDoc.ID)

	uploadPart(9901012, tgsBytes)
	uploadPart(9901013, pngBytes)
	thStkMedia := &tg.InputMediaUploadedDocument{
		File:       &tg.InputFile{ID: 9901012, Parts: 1, Name: "ok.tgs"},
		MimeType:   "application/x-tgsticker",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}}},
	}
	thStkMedia.SetThumb(&tg.InputFile{ID: 9901013, Parts: 1, Name: "thumb.png"})
	resThStk, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{}, Media: thStkMedia,
	})
	if err != nil {
		t.Fatalf("BreakI2 thumbed sticker upload failed: %v", err)
	}
	thStkGoID := gw.idMap.ResolveGoFileID(resThStk.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if thStkGoID == cleanStkGoID {
		t.Fatalf("BreakI2 Clean->Thumb sticker dedup collided on FileID %s", cleanStkGoID)
	}
	if mfCleanStk, _ := memSt.GetMediaFile(ctx, cleanStkGoID); mfCleanStk == nil || mfCleanStk.ThumbKey != "" {
		t.Fatalf("BreakI2 group clean sticker ThumbKey was mutated: %+v", mfCleanStk)
	}
	verifyBobCannotFetchThumb("BreakI2_sticker", cleanStkDoc)

	// BreakI-3: >4MB Spill Clean->Thumb dedup isolation!
	bigTxt := bytes.Repeat([]byte("I9-BIG-CLEAN-TXT-"), (4*1024*1024/17)+128) // > 4MB triggers spill path
	bigParts1 := uploadBigParts(9901021, bigTxt)
	resBigClean, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpNoPhotoPeer, RandomID: 9901021,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile: true, File: &tg.InputFileBig{ID: 9901021, Parts: bigParts1, Name: "big.txt"}, MimeType: "text/plain",
		},
	})
	if err != nil {
		t.Fatalf("BreakI3 >4MB clean file send failed: %v", err)
	}
	bigCleanDoc := extractSentMessage(t, resBigClean).Media.(*tg.MessageMediaDocument).Document.(*tg.Document)
	bigCleanGoID := gw.idMap.ResolveGoFileID(bigCleanDoc.ID)

	bigParts2 := uploadBigParts(9901022, bigTxt)
	uploadPart(9901023, pngBytes)
	thBigMedia := &tg.InputMediaUploadedDocument{
		ForceFile: true, File: &tg.InputFileBig{ID: 9901022, Parts: bigParts2, Name: "big.txt"}, MimeType: "text/plain",
	}
	thBigMedia.SetThumb(&tg.InputFile{ID: 9901023, Parts: 1, Name: "thumb.png"})
	resBigTh, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{}, Media: thBigMedia,
	})
	if err != nil {
		t.Fatalf("BreakI3 >4MB thumbed upload failed: %v", err)
	}
	bigThGoID := gw.idMap.ResolveGoFileID(resBigTh.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if bigThGoID == bigCleanGoID {
		t.Fatalf("BreakI3 >4MB spill Clean->Thumb dedup collided on FileID %s", bigCleanGoID)
	}
	if mfBigClean, _ := memSt.GetMediaFile(ctx, bigCleanGoID); mfBigClean == nil || mfBigClean.ThumbKey != "" {
		t.Fatalf("BreakI3 >4MB group clean file ThumbKey was mutated: %+v", mfBigClean)
	}
	if mfBigTh, _ := memSt.GetMediaFile(ctx, bigThGoID); mfBigTh == nil || mfBigTh.SHA256 != "" || mfBigTh.ThumbKey == "" {
		t.Fatalf("BreakI3 >4MB thumbed file must omit SHA256 and carry isolated ThumbKey: %+v", mfBigTh)
	}
	verifyBobCannotFetchThumb("BreakI3_spill", bigCleanDoc)

	// BreakI-4: directMF stub path isolation (attaching Thumb on directMF file must clone instead of mutating directMF in-place!)
	origDirectMF := &models.MediaFile{
		FileID: "f_i9_direct_clean", UploaderUID: uAlice.UID, Kind: "file", FileName: "direct.txt",
		MimeType: "text/plain", SizeBytes: 12, StorageKey: "f_i9_direct_clean.txt", CreatedAt: time.Now(),
	}
	_ = os.WriteFile(gw.mediaDirPath()+"/f_i9_direct_clean.txt", []byte("direct clean"), 0o600)
	_ = memSt.SaveMediaFile(ctx, origDirectMF)
	gw.RegisterDirectUploadMedia(uAlice.UID, 9901031, origDirectMF)
	uploadPart(9901032, pngBytes)
	dirThMedia := &tg.InputMediaUploadedDocument{
		ForceFile: true, File: &tg.InputFile{ID: 9901031, Parts: 1, Name: "direct.txt"}, MimeType: "text/plain",
	}
	dirThMedia.SetThumb(&tg.InputFile{ID: 9901032, Parts: 1, Name: "thumb.png"})
	resDirTh, err := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{}, Media: dirThMedia,
	})
	if err != nil {
		t.Fatalf("BreakI4 directMF thumbed upload failed: %v", err)
	}
	dirThGoID := gw.idMap.ResolveGoFileID(resDirTh.(*tg.MessageMediaDocument).Document.(*tg.Document).ID)
	if dirThGoID == origDirectMF.FileID {
		t.Fatalf("BreakI4 directMF thumb upload MUST allocate isolated clone FileID, got original %s", dirThGoID)
	}
	if mfOrig, _ := memSt.GetMediaFile(ctx, origDirectMF.FileID); mfOrig == nil || mfOrig.ThumbKey != "" {
		t.Fatalf("BreakI4 original directMF ThumbKey was mutated in-place: %+v", mfOrig)
	}

	// ==================== Fix 3 (BreakJ): Strict Sticker Attribute Precedence ====================
	// J1 (DM): allow_stickers_and_gif=false & allow_send_image=false, ONLY allow_video_notes=true!
	sys.Features.AllowStickersAndGIF = false
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVoice = true
	sys.Features.AllowVideoNotes = true
	_ = memSt.UpdateSettings(ctx, sys)

	beforeJDB := failSt.saveMediaCalls.Load()
	beforeJDisk := countDiskFiles()

	makeConfusedSticker := func(fileID, thumbID int64, attrs []tg.DocumentAttributeClass, mimeStr string) *tg.InputMediaUploadedDocument {
		uploadPart(fileID, tgsBytes)
		d := &tg.InputMediaUploadedDocument{
			File:       &tg.InputFile{ID: fileID, Parts: 1, Name: "s.tgs"},
			MimeType:   mimeStr,
			Attributes: attrs,
		}
		if thumbID > 0 {
			uploadPart(thumbID, pngBytes)
			d.SetThumb(&tg.InputFile{ID: thumbID, Parts: 1, Name: "thumb.png"})
		}
		return d
	}

	j1ReversedAttrs := []tg.DocumentAttributeClass{
		&tg.DocumentAttributeVideo{Duration: 2, W: 240, H: 240, RoundMessage: true},
		&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}},
	}
	j1VoiceAttrs := []tg.DocumentAttributeClass{
		&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}},
		&tg.DocumentAttributeAudio{Voice: true, Duration: 2},
	}

	// SendMedia + UploadMedia must BOTH classify as sticker -> 403 CHAT_SEND_STICKERS_FORBIDDEN!
	_, errJ1a := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 9902001,
		Media: makeConfusedSticker(9902001, 9902002, j1ReversedAttrs, "application/octet-stream"),
	})
	assertTGError(t, "BreakJ1a SendMedia [RoundVideo, Sticker]", errJ1a, 403, "CHAT_SEND_STICKERS_FORBIDDEN")

	_, errJ1b := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer:  &tg.InputPeerSelf{},
		Media: makeConfusedSticker(9902003, 9902004, j1VoiceAttrs, "application/octet-stream"),
	})
	assertTGError(t, "BreakJ1b UploadMedia [Sticker, Voice]", errJ1b, 403, "CHAT_SEND_STICKERS_FORBIDDEN")

	_, errJ1c := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{
		Peer: &tg.InputPeerSelf{},
		Media: makeConfusedSticker(9902005, 0, []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{Duration: 2, W: 240, H: 240, RoundMessage: true},
		}, "application/x-tgsticker"),
	})
	assertTGError(t, "BreakJ1c UploadMedia application/x-tgsticker + RoundVideo", errJ1c, 403, "CHAT_SEND_STICKERS_FORBIDDEN")

	// J2 & J3 (Groups): SendPhotos=true AND SendStickers=true groups -> 403 pre-commit with 0 orphans!
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = true
	sys.Features.AllowSendOriginalImage = true
	_ = memSt.UpdateSettings(ctx, sys)

	const grpI9NoStk = "g_i9_nostk"
	_ = memSt.CreateGroup(ctx, &models.Group{
		GroupID: grpI9NoStk, Name: "Iter9 NoStk", OwnerUID: uEve.UID, Kind: models.GroupKindGroup,
		DefaultBannedRightsJSON: `{"send_stickers":true}`,
	})
	_ = memSt.AddGroupMembers(ctx, grpI9NoStk, []string{uEve.UID, uAlice.UID, uBob.UID})
	grpNoStkTGID := gw.idMap.GroupID(ctx, memSt, grpI9NoStk)
	grpNoStkPeer := &tg.InputPeerChannel{ChannelID: grpNoStkTGID, AccessHash: gw.idMap.AccessHash("channel", grpNoStkTGID)}

	_, errJ2 := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpNoPhotoPeer, RandomID: 9902011,
		Media: makeConfusedSticker(9902011, 9902012, j1ReversedAttrs, "application/octet-stream"),
	})
	assertTGError(t, "BreakJ2 SendPhotos=true [RoundVideo, Sticker]+Thumb", errJ2, 403, "CHAT_SEND_MEDIA_FORBIDDEN")

	_, errJ3 := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: grpNoStkPeer, RandomID: 9902021,
		Media: makeConfusedSticker(9902021, 0, j1ReversedAttrs, "application/octet-stream"),
	})
	assertTGError(t, "BreakJ3 SendStickers=true [RoundVideo, Sticker]", errJ3, 403, "CHAT_SEND_STICKERS_FORBIDDEN")

	if failSt.saveMediaCalls.Load() != beforeJDB || countDiskFiles() != beforeJDisk {
		t.Fatalf("BreakJ leaked orphans: db=%d->%d disk=%d->%d", beforeJDB, failSt.saveMediaCalls.Load(), beforeJDisk, countDiskFiles())
	}

	// ==================== Fix 4 (BreakK): Pre-Commit isAllowedVoiceUploadBytes ====================
	sys.Features.AllowSendImage = false
	sys.Features.AllowSendOriginalImage = false
	sys.Features.AllowSendFile = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowStickersAndGIF = false
	sys.Features.AllowSendVoice = true
	_ = memSt.UpdateSettings(ctx, sys)

	beforeKDB := failSt.saveMediaCalls.Load()
	beforeKDisk := countDiskFiles()

	badVoicePayloads := []struct {
		name string
		raw  []byte
	}{
		{"png", pngBytes},
		{"pdf", pdfBytes},
		{"elf", elfBytes},
		{"mp4_mp42", mp4Bytes},
		{"mp4_isom", isomBytes},
		{"gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		{"zip", []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00")},
		{"html", []byte("<html><body>hello</body></html>")},
		{"text", []byte("plain text is not voice")},
	}
	for i, tc := range badVoicePayloads {
		upID := int64(9903000 + i)
		uploadPart(upID, tc.raw)
		_, errK := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
			Peer: bobPeer, RandomID: upID,
			Media: &tg.InputMediaUploadedDocument{
				File:       &tg.InputFile{ID: upID, Parts: 1, Name: "voice.ogg"},
				MimeType:   "audio/ogg",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 2}},
			},
		})
		assertTGError(t, "BreakK RAM voice "+tc.name, errK, 400, "MEDIA_INVALID")
	}

	// >4MB spill path with PNG header masquerading as Voice -> MUST reject 400 MEDIA_INVALID with 0 orphans!
	bigPNG := append(append([]byte(nil), pngBytes...), bytes.Repeat([]byte("X"), 4*1024*1024+512)...)
	bigPNGParts := uploadBigParts(9903050, bigPNG)
	_, errKSpill := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 9903050,
		Media: &tg.InputMediaUploadedDocument{
			File:       &tg.InputFileBig{ID: 9903050, Parts: bigPNGParts, Name: "voice.ogg"},
			MimeType:   "audio/ogg",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 2}},
		},
	})
	assertTGError(t, "BreakK >4MB spill voice png", errKSpill, 400, "MEDIA_INVALID")

	if failSt.saveMediaCalls.Load() != beforeKDB || countDiskFiles() != beforeKDisk {
		t.Fatalf("BreakK leaked orphans: db=%d->%d disk=%d->%d", beforeKDB, failSt.saveMediaCalls.Load(), beforeKDisk, countDiskFiles())
	}

	// Unit matrix for isAllowedVoiceUploadBytes (valid audio headers accepted; video/non-audio rejected).
	for _, tc := range []struct {
		name string
		raw  []byte
		want bool
	}{
		{"ogg", oggBytes, true},
		{"webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x00}, true},
		{"wav", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), true},
		{"flac", []byte("fLaC\x00\x00\x00\x22"), true},
		{"id3_mp3", []byte("ID3\x03\x00\x00\x00\x00\x00\x00"), true},
		{"mpeg_sync", []byte{0xff, 0xfb, 0x90, 0x00}, true},
		{"aac_adts", []byte{0xff, 0xf1, 0x50, 0x80, 0x00, 0x1f, 0xfc}, true},
		{"m4a", []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A "), true},
		{"m4b", []byte("\x00\x00\x00\x18ftypM4B \x00\x00\x00\x00M4B "), true},
		{"amr", []byte("#!AMR\n\x00\x01"), true},
		{"amr_wb", []byte("#!AMR-WB\n\x00\x01"), true},
		{"caf", []byte("caff\x00\x01\x00\x00"), true},
		{"reject_jpeg", []byte{0xff, 0xd8, 0xff, 0xe0}, false},
		{"reject_webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), false},
		{"reject_qt", []byte("\x00\x00\x00\x18ftypqt  \x00\x00\x00\x00qt  "), false},
		{"reject_mp42", mp4Bytes, false},
	} {
		if got := isAllowedVoiceUploadBytes(tc.raw); got != tc.want {
			t.Fatalf("isAllowedVoiceUploadBytes(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Positive control: genuine OggS voice upload succeeds!
	uploadPart(9903099, oggBytes)
	if _, errOK := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{
		Peer: bobPeer, RandomID: 9903099,
		Media: &tg.InputMediaUploadedDocument{
			File:       &tg.InputFile{ID: 9903099, Parts: 1, Name: "voice.ogg"},
			MimeType:   "audio/ogg",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 2}},
		},
	}); errOK != nil {
		t.Fatalf("BreakK positive control OggS voice expected success, got: %v", errOK)
	}

	// ==================== Fix 1 MTProto Symmetry: Public/Sticker TTL Rejection & Non-Owner Burn Guard ====================
	sys.Features.AllowStickersAndGIF = true
	sys.Features.AllowSendImage = true
	sys.Features.AllowAutoDelete = true
	_ = memSt.UpdateSettings(ctx, sys)

	// Sticker with TTLSeconds > 0 MUST be rejected 403 MEDIA_INVALID on both SendMedia & UploadMedia!
	uploadPart(9904001, tgsBytes)
	ttlStk := &tg.InputMediaUploadedDocument{
		File:       &tg.InputFile{ID: 9904001, Parts: 1, Name: "s.tgs"},
		MimeType:   "application/x-tgsticker",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetEmpty{}}},
	}
	ttlStk.SetTTLSeconds(10)
	_, errTTLStk1 := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 9904001, Media: ttlStk})
	assertTGError(t, "Iter9 MTProto SendMedia sticker TTL", errTTLStk1, 403, "MEDIA_INVALID")

	_, errTTLStk2 := callRPC(t, gw, sAlice, &tg.MessagesUploadMediaRequest{Peer: &tg.InputPeerSelf{}, Media: ttlStk})
	assertTGError(t, "Iter9 MTProto UploadMedia sticker TTL", errTTLStk2, 403, "MEDIA_INVALID")

	// Seeded DB TTL audit message referencing Eve's private file, public sticker, Eve's story, and Admin's avatar:
	// markTTLMediaPayloadFiles MUST NOT lock them, and MessagesReadMessageContents MUST NOT burn them!
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_i9_mt_eve_priv", UploaderUID: uEve.UID, Kind: "image", MimeType: "image/png", StorageKey: "f_i9_mt_eve_priv.png", CreatedAt: time.Now()})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_i9_mt_pub_stk", UploaderUID: uAlice.UID, Kind: "sticker", MimeType: "application/x-tgsticker", StorageKey: "f_i9_mt_pub_stk.tgs", CreatedAt: time.Now()})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_i9_mt_alice_av", UploaderUID: uAlice.UID, Kind: "avatar", MimeType: "image/png", StorageKey: "f_i9_mt_alice_av.png", CreatedAt: time.Now()})
	_ = memSt.SaveMediaFile(ctx, &models.MediaFile{FileID: "f_i9_mt_alice_st", UploaderUID: uAlice.UID, Kind: "story", MimeType: "image/png", StorageKey: "f_i9_mt_alice_st.png", CreatedAt: time.Now()})

	badMTPayload := map[string]any{
		"type":        models.MsgTypeText,
		"ttl_seconds": 10,
		"file_id":     "f_i9_mt_eve_priv",
		"display_url": "/api/v1/media/f_i9_mt_pub_stk",
		"thumb_url":   "/api/v1/media/f_i9_mt_alice_av",
		"poster_url":  "/api/v1/media/f_i9_mt_alice_st",
	}
	gw.markTTLMediaPayloadFiles(ctx, uAlice.UID, badMTPayload)
	for _, fid := range []string{"f_i9_mt_eve_priv", "f_i9_mt_pub_stk", "f_i9_mt_alice_av", "f_i9_mt_alice_st"} {
		if kv, _ := memSt.GetSystemKV(ctx, "ttl_media_file:"+fid); strings.TrimSpace(kv) != "" {
			t.Fatalf("Iter9 MTProto markTTLMediaPayloadFiles locked disallowed file %s: %q", fid, kv)
		}
	}
	badMTRaw, _ := json.Marshal(badMTPayload)
	badMTTgID := gw.idMap.MsgID("m_i9_mt_bad_ttl")
	_ = memSt.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID: "m_i9_mt_bad_ttl", ChannelID: auditChannelKey(uAlice.UID, uBob.UID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson, FromUID: uAlice.UID, MsgType: models.MsgTypeText,
		PayloadJSON: string(badMTRaw), TGMsgID: badMTTgID, CreatedAt: time.Now(),
	})
	if _, err := callRPC(t, gw, sBob, &tg.MessagesReadMessageContentsRequest{ID: []int{badMTTgID}}); err != nil {
		t.Fatalf("Iter9 MTProto MessagesReadMessageContents bad_ttl failed: %v", err)
	}
	for _, fid := range []string{"f_i9_mt_eve_priv", "f_i9_mt_pub_stk", "f_i9_mt_alice_av", "f_i9_mt_alice_st"} {
		if burned, _ := memSt.IsTTLMediaBurned(ctx, fid); burned {
			t.Fatalf("Iter9 MTProto burnTTLMediaIfApplicable MUST NOT burn disallowed file %s!", fid)
		}
	}

	// Positive control: legitimate Alice own-file MTProto view-once photo STILL burns on MessagesReadMessageContents!
	uploadPart(9904099, pngBytes)
	ownTTLM := &tg.InputMediaUploadedPhoto{File: &tg.InputFile{ID: 9904099, Parts: 1, Name: "vo.png"}}
	ownTTLM.SetTTLSeconds(10)
	voSentRes, err := callRPC(t, gw, sAlice, &tg.MessagesSendMediaRequest{Peer: bobPeer, RandomID: 9904099, Media: ownTTLM})
	if err != nil {
		t.Fatalf("Iter9 MTProto own view-once photo send failed: %v", err)
	}
	voMsg := extractSentMessage(t, voSentRes)
	voPhoto := voMsg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo)
	voGoFID := gw.idMap.ResolveGoFileID(voPhoto.ID)
	if _, err := callRPC(t, gw, sBob, &tg.MessagesReadMessageContentsRequest{ID: []int{voMsg.ID}}); err != nil {
		t.Fatalf("Iter9 MTProto Bob ReadMessageContents own view-once failed: %v", err)
	}
	if burned, _ := memSt.IsTTLMediaBurned(ctx, voGoFID); !burned {
		t.Fatalf("Iter9 MTProto positive control expected %s burned==true", voGoFID)
	}
}

func TestRound28_T5_P103_MTProtoVideoNoteDefenseInDepth(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	_, u1 := signInTestSession(t, gw, 928901, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 928902, "test02", "Test123456!")
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)

	// Seed 3 MediaFiles: video_note, legacy round_video alias, and regular video.
	now := time.Now().UTC()
	for _, mf := range []*models.MediaFile{
		{
			FileID: "f_p103_mt_vn", UploaderUID: u1.UID, Kind: "video_note",
			FileName: "vn.mp4", MimeType: "video/mp4", SizeBytes: 2048,
			StorageKey: "blobs/p103_mt_vn.mp4", Width: 400, Height: 400, DurationMS: 4000, CreatedAt: now,
		},
		{
			FileID: "f_p103_mt_rv_alias", UploaderUID: u1.UID, Kind: "round_video",
			FileName: "rv.mp4", MimeType: "video/mp4", SizeBytes: 2048,
			StorageKey: "blobs/p103_mt_rv.mp4", Width: 400, Height: 400, DurationMS: 3000, CreatedAt: now,
		},
		{
			FileID: "f_p103_mt_regular", UploaderUID: u1.UID, Kind: "video",
			FileName: "movie.mp4", MimeType: "video/mp4", SizeBytes: 4096,
			StorageKey: "blobs/p103_mt_reg.mp4", Width: 1920, Height: 1080, DurationMS: 10000, CreatedAt: now,
		},
	} {
		if err := memSt.SaveMediaFile(ctx, mf); err != nil {
			t.Fatalf("SaveMediaFile(%s): %v", mf.FileID, err)
		}
	}

	// Seed AuditMessages omitting is_round / round_message / kind (plus one with spoofed is_animated=true).
	cases := []struct {
		mid       string
		payload   string
		wantRound bool
	}{
		{
			mid:       "m_p103_mt_vn_bare",
			payload:   `{"type":9,"file_id":"f_p103_mt_vn","url":"/api/v1/media/f_p103_mt_vn","width":1920,"height":1080}`,
			wantRound: true,
		},
		{
			mid:       "m_p103_mt_vn_spoof_anim",
			payload:   `{"type":9,"file_id":"f_p103_mt_vn","url":"/api/v1/media/f_p103_mt_vn","is_animated":true}`,
			wantRound: true,
		},
		{
			mid:       "m_p103_mt_rv_alias_bare",
			payload:   `{"type":9,"file_id":"f_p103_mt_rv_alias","url":"/api/v1/media/f_p103_mt_rv_alias"}`,
			wantRound: true,
		},
		{
			mid:       "m_p103_mt_regular_video",
			payload:   `{"type":9,"file_id":"f_p103_mt_regular","url":"/api/v1/media/f_p103_mt_regular","width":1920,"height":1080}`,
			wantRound: false,
		},
	}

	tgIDByMID := make(map[string]int, len(cases))
	for i, tc := range cases {
		tgID := gw.idMap.MsgID(tc.mid)
		tgIDByMID[tc.mid] = tgID
		if err := memSt.SaveAuditMessage(ctx, &models.AuditMessage{
			MessageID:   tc.mid,
			ChannelID:   chKey,
			ChannelType: models.ChannelTypePerson,
			FromUID:     u1.UID,
			MsgType:     models.MsgTypeVideoNote,
			PayloadJSON: tc.payload,
			TGMsgID:     tgID,
			CreatedAt:   now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("SaveAuditMessage(%s): %v", tc.mid, err)
		}
	}

	u1TGID := gw.idMap.UserID(ctx, memSt, u1.UID)
	histRes, err := callRPC(t, gw, s2, &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)},
		Limit: 20,
	})
	if err != nil {
		t.Fatalf("MessagesGetHistoryRequest: %v", err)
	}
	var tgMsgs []tg.MessageClass
	switch hm := histRes.(type) {
	case *tg.MessagesMessages:
		tgMsgs = hm.Messages
	case *tg.MessagesMessagesSlice:
		tgMsgs = hm.Messages
	default:
		t.Fatalf("unexpected history type: %T", histRes)
	}
	byID := make(map[int]*tg.Message, len(tgMsgs))
	for _, mc := range tgMsgs {
		if m, ok := mc.(*tg.Message); ok {
			byID[m.ID] = m
		}
	}

	for _, tc := range cases {
		m := byID[tgIDByMID[tc.mid]]
		if m == nil {
			t.Fatalf("P1-03 MTProto message %s (tgID=%d) missing from history", tc.mid, tgIDByMID[tc.mid])
		}
		mDoc, ok := m.Media.(*tg.MessageMediaDocument)
		if !ok || mDoc == nil {
			t.Fatalf("P1-03 MTProto %s expected *tg.MessageMediaDocument, got %T", tc.mid, m.Media)
		}
		if mDoc.Round != tc.wantRound {
			t.Fatalf("P1-03 MTProto %s expected MessageMediaDocument.Round=%v, got %v", tc.mid, tc.wantRound, mDoc.Round)
		}
		doc, ok := mDoc.Document.(*tg.Document)
		if !ok || doc == nil {
			t.Fatalf("P1-03 MTProto %s expected *tg.Document, got %T", tc.mid, mDoc.Document)
		}
		foundVidAttr := false
		for _, attr := range doc.Attributes {
			if _, isAnim := attr.(*tg.DocumentAttributeAnimated); isAnim && tc.wantRound {
				t.Fatalf("P1-03 MTProto %s round video MUST NOT serialize DocumentAttributeAnimated", tc.mid)
			}
			if va, ok := attr.(*tg.DocumentAttributeVideo); ok {
				foundVidAttr = true
				if va.RoundMessage != tc.wantRound {
					t.Fatalf("P1-03 MTProto %s expected DocumentAttributeVideo.RoundMessage=%v, got %v", tc.mid, tc.wantRound, va.RoundMessage)
				}
			}
		}
		if !foundVidAttr {
			t.Fatalf("P1-03 MTProto %s missing DocumentAttributeVideo in attrs=%#v", tc.mid, doc.Attributes)
		}
	}
}

// TestRound28_T5_P104_MTProtoWritePathsStampCanonicalRoundVideo verifies that ALL 4 MTProto media
// write paths (+ scheduled edit) under allow_send_video=false && allow_video_notes=true &&
// admin_bypass_flags=false stamp canonical is_round=true, round_message=true, AND kind="video_note"
// in persisted PayloadJSON (closing the MTProto->Web A P1-04 bypass), store MediaFile.Kind="video_note",
// and strictly block regular non-round videos (403 CHAT_SEND_VIDEOS_FORBIDDEN).
func TestRound28_T5_P104_MTProtoWritePathsStampCanonicalRoundVideo(t *testing.T) {
	gw, memSt, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 928911, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 928912, "test02", "Test123456!")
	chKey := auditChannelKey(u1.UID, u2.UID, models.ChannelTypePerson)

	tgU2 := gw.idMap.UserID(ctx, memSt, u2.UID)
	peerU2 := &tg.InputPeerUser{UserID: tgU2, AccessHash: gw.idMap.AccessHash("user", tgU2)}

	sys, err := memSt.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	sys.AdminBypassFlags = false
	sys.Features.AllowSendVideo = false
	sys.Features.AllowVideoNotes = true
	sys.Features.AllowMessageEdit = true
	if err := memSt.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	makeMP4 := func(tag string) []byte {
		base := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'a', 'v', 'c', '1'}
		return append(base, []byte("P104_"+tag)...)
	}
	uploadRoundDoc := func(fid int64, name, tag string, round bool) *tg.InputMediaUploadedDocument {
		if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
			FileID:   fid,
			FilePart: 0,
			Bytes:    makeMP4(tag),
		}); err != nil {
			t.Fatalf("UploadSaveFilePart(%s): %v", tag, err)
		}
		return &tg.InputMediaUploadedDocument{
			File:     &tg.InputFile{ID: fid, Parts: 1, Name: name},
			MimeType: "video/mp4",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{RoundMessage: round, Duration: 4, W: 1920, H: 1080},
				&tg.DocumentAttributeFilename{FileName: name},
			},
		}
	}
	assertCanonicalRoundPayload := func(label, rawJSON string) map[string]any {
		t.Helper()
		var pm map[string]any
		if err := json.Unmarshal([]byte(rawJSON), &pm); err != nil {
			t.Fatalf("%s invalid PayloadJSON: %v (raw=%s)", label, err, rawJSON)
		}
		if b, _ := pm["is_round"].(bool); !b {
			t.Fatalf("%s expected is_round==true, got %#v (payload=%s)", label, pm["is_round"], rawJSON)
		}
		if b, _ := pm["round_message"].(bool); !b {
			t.Fatalf("%s expected round_message==true, got %#v (payload=%s)", label, pm["round_message"], rawJSON)
		}
		if k, _ := pm["kind"].(string); k != "video_note" {
			t.Fatalf("%s expected kind==\"video_note\", got %#v (payload=%s)", label, pm["kind"], rawJSON)
		}
		if anim, _ := pm["is_animated"].(bool); anim {
			t.Fatalf("%s round video MUST NOT set is_animated=true (payload=%s)", label, rawJSON)
		}
		return pm
	}
	findAuditByCaption := func(caption string) *models.AuditMessage {
		t.Helper()
		msgs, err := memSt.ListChannelMessages(ctx, chKey, models.ChannelTypePerson, 100)
		if err != nil {
			t.Fatalf("ListChannelMessages: %v", err)
		}
		for i := range msgs {
			var pm map[string]any
			if json.Unmarshal([]byte(msgs[i].PayloadJSON), &pm) == nil {
				if txt, _ := pm["text"].(string); txt == caption {
					return &msgs[i]
				}
			}
		}
		t.Fatalf("audit message with caption %q not found in channel %s", caption, chKey)
		return nil
	}

	// 1. M1: MessagesSendMedia with InputMediaUploadedDocument (RoundMessage: true, 1920x1080)
	m1Doc := uploadRoundDoc(9289201, "mt_m1_1080p.mp4", "M1", true)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m1Doc,
		Message:  "P104_M1_UPLOADED_ROUND",
		RandomID: 9289301,
	}); err != nil {
		t.Fatalf("P1-04 M1 MessagesSendMedia(InputMediaUploadedDocument): %v", err)
	}
	m1Audit := findAuditByCaption("P104_M1_UPLOADED_ROUND")
	m1PM := assertCanonicalRoundPayload("P1-04 M1", m1Audit.PayloadJSON)
	if fid, _ := m1PM["file_id"].(string); fid == "" {
		t.Fatalf("P1-04 M1 missing file_id in payload=%s", m1Audit.PayloadJSON)
	} else if mf, mErr := memSt.GetMediaFile(ctx, fid); mErr != nil || mf == nil || mf.Kind != "video_note" {
		t.Fatalf("P1-04 M1 expected stored MediaFile.Kind==\"video_note\", got mf=%+v err=%v", mf, mErr)
	}

	// 2. M2: MessagesUploadMedia (RoundMessage: true) -> MessagesSendMedia with InputMediaDocument
	m2Upload := uploadRoundDoc(9289202, "mt_m2_1080p.mp4", "M2", true)
	upRes, err := callRPC(t, gw, s1, &tg.MessagesUploadMediaRequest{
		Peer:  peerU2,
		Media: m2Upload,
	})
	if err != nil {
		t.Fatalf("P1-04 M2 MessagesUploadMedia: %v", err)
	}
	upMMDoc, ok := upRes.(*tg.MessageMediaDocument)
	if !ok || upMMDoc == nil {
		t.Fatalf("P1-04 M2 expected *tg.MessageMediaDocument, got %T", upRes)
	}
	upDoc, ok := upMMDoc.Document.(*tg.Document)
	if !ok || upDoc == nil {
		t.Fatalf("P1-04 M2 expected *tg.Document, got %T", upMMDoc.Document)
	}
	m2InDoc := &tg.InputMediaDocument{
		ID: &tg.InputDocument{
			ID:            upDoc.ID,
			AccessHash:    upDoc.AccessHash,
			FileReference: upDoc.FileReference,
		},
	}
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m2InDoc,
		Message:  "P104_M2_INPUT_DOC_ROUND",
		RandomID: 9289302,
	}); err != nil {
		t.Fatalf("P1-04 M2 MessagesSendMedia(InputMediaDocument): %v", err)
	}
	m2Audit := findAuditByCaption("P104_M2_INPUT_DOC_ROUND")
	m2PM := assertCanonicalRoundPayload("P1-04 M2", m2Audit.PayloadJSON)
	if fid, _ := m2PM["file_id"].(string); fid == "" {
		t.Fatalf("P1-04 M2 missing file_id in payload=%s", m2Audit.PayloadJSON)
	} else if mf, mErr := memSt.GetMediaFile(ctx, fid); mErr != nil || mf == nil || mf.Kind != "video_note" {
		t.Fatalf("P1-04 M2 expected stored MediaFile.Kind==\"video_note\", got mf=%+v err=%v", mf, mErr)
	}

	// 2b. M2-alias: Legacy MediaFile{Kind:"round_video"} via InputMediaDocument also stamps canonical fields
	aliasMF := &models.MediaFile{
		FileID: "f_p104_legacy_rv_alias", UploaderUID: u1.UID, Kind: "round_video",
		FileName: "legacy_rv.mp4", MimeType: "video/mp4", SizeBytes: 1024,
		StorageKey: "blobs/p104_legacy_rv.mp4", Width: 400, Height: 400, DurationMS: 3000, CreatedAt: time.Now().UTC(),
	}
	if err := memSt.SaveMediaFile(ctx, aliasMF); err != nil {
		t.Fatalf("SaveMediaFile(aliasMF): %v", err)
	}
	aliasDocID := gw.idMap.FileID(aliasMF.FileID)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer: peerU2,
		Media: &tg.InputMediaDocument{
			ID: &tg.InputDocument{ID: aliasDocID, AccessHash: gw.idMap.AccessHash("doc", aliasDocID)},
		},
		Message:  "P104_M2B_LEGACY_ALIAS",
		RandomID: 9289303,
	}); err != nil {
		t.Fatalf("P1-04 M2b legacy round_video InputMediaDocument: %v", err)
	}
	m2bAudit := findAuditByCaption("P104_M2B_LEGACY_ALIAS")
	assertCanonicalRoundPayload("P1-04 M2b legacy alias", m2bAudit.PayloadJSON)

	// 3. M3: MessagesSendMultiMedia with InputMediaUploadedDocument (RoundMessage: true, 1920x1080)
	m3Doc := uploadRoundDoc(9289203, "mt_m3_1080p.mp4", "M3", true)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMultiMediaRequest{
		Peer: peerU2,
		MultiMedia: []tg.InputSingleMedia{
			{Media: m3Doc, Message: "P104_M3_MULTIMEDIA_ROUND", RandomID: 9289304},
		},
	}); err != nil {
		t.Fatalf("P1-04 M3 MessagesSendMultiMedia: %v", err)
	}
	m3Audit := findAuditByCaption("P104_M3_MULTIMEDIA_ROUND")
	assertCanonicalRoundPayload("P1-04 M3", m3Audit.PayloadJSON)

	// 4. M4: MessagesEditMessage replacing media with InputMediaUploadedDocument (RoundMessage: true, 1920x1080)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMessageRequest{
		Peer:     peerU2,
		Message:  "P104_M4_SEED_TEXT",
		RandomID: 9289305,
	}); err != nil {
		t.Fatalf("P1-04 M4 seed text send: %v", err)
	}
	m4Seed := findAuditByCaption("P104_M4_SEED_TEXT")
	m4TGID := m4Seed.TGMsgID
	if m4TGID <= 0 {
		m4TGID = gw.idMap.MsgID(m4Seed.MessageID)
	}
	m4Doc := uploadRoundDoc(9289204, "mt_m4_1080p.mp4", "M4", true)
	editReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: m4TGID}
	editReq.SetMessage("P104_M4_EDITED_ROUND")
	editReq.SetMedia(m4Doc)
	if _, err := callRPC(t, gw, s1, editReq); err != nil {
		t.Fatalf("P1-04 M4 MessagesEditMessage: %v", err)
	}
	m4After, err := memSt.GetAuditMessage(ctx, m4Seed.MessageID)
	if err != nil || m4After == nil {
		t.Fatalf("P1-04 M4 GetAuditMessage(%s): %v", m4Seed.MessageID, err)
	}
	assertCanonicalRoundPayload("P1-04 M4 editMessage", m4After.PayloadJSON)

	// 4b. M4b: handleEditScheduledMessage replacing media with InputMediaUploadedDocument (RoundMessage: true)
	schedAt := time.Now().UTC().Add(2 * time.Hour)
	schMsg := &models.ScheduledMessage{
		ID:          "sched_p104_edit_round",
		OwnerUID:    u1.UID,
		ChannelID:   u2.UID,
		ChannelType: models.ChannelTypePerson,
		PayloadJSON: `{"type":1,"text":"P104_M4B_SCHED_SEED"}`,
		Status:      "pending",
		SendAt:      schedAt,
		CreatedAt:   time.Now().UTC(),
	}
	if err := memSt.CreateScheduledMessage(ctx, schMsg); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}
	schTGID := gw.idMap.MsgID(schMsg.ID)
	m4bDoc := uploadRoundDoc(9289205, "mt_m4b_1080p.mp4", "M4B", true)
	editSchReq := &tg.MessagesEditMessageRequest{Peer: peerU2, ID: schTGID}
	editSchReq.SetMessage("P104_M4B_SCHED_EDITED_ROUND")
	editSchReq.SetMedia(m4bDoc)
	editSchReq.SetScheduleDate(int(schedAt.Unix()))
	if _, err := callRPC(t, gw, s1, editSchReq); err != nil {
		t.Fatalf("P1-04 M4b handleEditScheduledMessage: %v", err)
	}
	schAfter, err := memSt.GetScheduledMessage(ctx, schMsg.ID)
	if err != nil || schAfter == nil {
		t.Fatalf("P1-04 M4b GetScheduledMessage: %v", err)
	}
	assertCanonicalRoundPayload("P1-04 M4b editScheduled", schAfter.PayloadJSON)

	// 5. Control M5: MessagesSendMedia with RoundMessage: false MUST be blocked 403 CHAT_SEND_VIDEOS_FORBIDDEN
	m5RegDoc := uploadRoundDoc(9289206, "mt_m5_regular_1080p.mp4", "M5", false)
	_, errM5 := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m5RegDoc,
		Message:  "P104_M5_REGULAR_BLOCKED",
		RandomID: 9289306,
	})
	assertTGError(t, "P1-04 M5 control regular video blocked when allow_send_video=false", errM5, 403, "CHAT_SEND_VIDEOS_FORBIDDEN")

	// 6. Flipped-flag control: allow_video_notes=false, allow_send_video=true blocks round videos
	//    while allowing regular non-round videos WITHOUT stamping round metadata.
	sys.Features.AllowVideoNotes = false
	sys.Features.AllowSendVideo = true
	if err := memSt.UpdateSettings(ctx, sys); err != nil {
		t.Fatalf("UpdateSettings(flipped): %v", err)
	}
	m6RoundDoc := uploadRoundDoc(9289207, "mt_m6_round_blocked.mp4", "M6", true)
	_, errM6Round := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m6RoundDoc,
		Message:  "P104_M6_ROUND_BLOCKED",
		RandomID: 9289307,
	})
	assertTGError(t, "P1-04 M6 round video blocked when allow_video_notes=false", errM6Round, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	_, errM6InDoc := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m2InDoc,
		Message:  "P104_M6_INDOC_BLOCKED",
		RandomID: 9289308,
	})
	assertTGError(t, "P1-04 M6 InputMediaDocument video_note blocked when allow_video_notes=false", errM6InDoc, 403, "CHAT_SEND_ROUNDVIDEOS_FORBIDDEN")

	m6RegDoc := uploadRoundDoc(9289208, "mt_m6_regular_ok.mp4", "M6REG", false)
	if _, err := callRPC(t, gw, s1, &tg.MessagesSendMediaRequest{
		Peer:     peerU2,
		Media:    m6RegDoc,
		Message:  "P104_M6_REGULAR_ALLOWED",
		RandomID: 9289309,
	}); err != nil {
		t.Fatalf("P1-04 M6 regular video allowed when allow_send_video=true: %v", err)
	}
	m6RegAudit := findAuditByCaption("P104_M6_REGULAR_ALLOWED")
	var m6PM map[string]any
	if err := json.Unmarshal([]byte(m6RegAudit.PayloadJSON), &m6PM); err != nil {
		t.Fatalf("P1-04 M6 regular unmarshal: %v", err)
	}
	kStr, _ := m6PM["kind"].(string)
	if boolFromAny(m6PM["is_round"]) || boolFromAny(m6PM["round_message"]) || kStr == "video_note" {
		t.Fatalf("P1-04 M6 regular video MUST NOT stamp round metadata, got payload=%s", m6RegAudit.PayloadJSON)
	}
}

