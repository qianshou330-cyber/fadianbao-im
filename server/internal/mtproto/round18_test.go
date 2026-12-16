package mtproto

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
)

type r18RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r18RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeTestJPEGBytes(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 32, G: 112, B: 230, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	return buf.Bytes()
}

func assertHasAvatarSizesABC(t *testing.T, label string, ph *tg.Photo) {
	t.Helper()
	if ph == nil {
		t.Fatalf("%s: expected non-nil *tg.Photo", label)
	}
	found := map[string]bool{}
	for _, sc := range ph.Sizes {
		if ps, ok := sc.(*tg.PhotoSize); ok {
			found[ps.Type] = true
		}
	}
	for _, want := range []string{"a", "b", "c"} {
		if !found[want] {
			t.Fatalf("P0-AV-S1 [%s]: missing required Telegram avatar PhotoSize %q in %#v", label, want, ph.Sizes)
		}
	}
}

func TestRound18VideoAvatarSizesOSSEvictionPureVideoAndGroupHistory(t *testing.T) {
	gw, st, apiSrv, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	// Enable CDN URL so we can also assert P1-AV-S5 poster CDN FileReference on video MediaFiles
	curSet, _ := st.GetSettings(ctx)
	curSet.MediaCDNURLs = []string{"https://cdn.aiwl2027.com"}
	_ = st.UpdateSettings(ctx, curSet)

	s1, u1 := signInTestSession(t, gw, 98101, "test01", "Test123456!")
	s2, _ := signInTestSession(t, gw, 98102, "test02", "Test123456!")

	// Attach mock OSS server for P0-AV-S2 cold-tier video avatar eviction verification
	var ossMu sync.RWMutex
	ossObjects := map[string][]byte{}
	ossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		ossMu.RLock()
		data, exists := ossObjects[key]
		ossMu.RUnlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ := strconv.Atoi(parts[0])
			end := len(data) - 1
			if len(parts) > 1 && parts[1] != "" {
				if parsed, err := strconv.Atoi(parts[1]); err == nil && parsed < end {
					end = parsed
				}
			}
			if start >= len(data) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			slice := data[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer ossServer.Close()

	mockTransport := r18RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = "http"
		cloned.URL.Host = strings.TrimPrefix(ossServer.URL, "http://")
		return ossServer.Client().Transport.RoundTrip(cloned)
	})
	apiSrv.SetMediaObjectStore(api.NewMediaObjectStoreWithClient(
		"test-bucket", "cn-hongkong", "oss-cn-hongkong.aliyuncs.com", "AK_R18", "SK_R18",
		&http.Client{Transport: mockTransport},
	))

	// 1. P0-AV-S2: Static JPEG poster stays on local SSD, linked video MP4 is evicted to OSS -> ThumbSize="u" MUST return MP4 from OSS (NEVER static JPEG)!
	jpegBytes := makeTestJPEGBytes(640, 640)
	mp4Bytes := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00}, bytes.Repeat([]byte("V"), 512)...)

	staticFID := "fid_r18_av_static"
	videoFID := "fid_r18_av_video"
	staticKey := staticFID + ".jpg"
	videoKey := videoFID + ".mp4"
	videoPosterKey := videoFID + "_poster.jpg"

	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, staticKey), jpegBytes, 0o644)
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, videoPosterKey), jpegBytes, 0o644)
	// Deliberately DO NOT keep videoKey on local disk — put it ONLY in mock OSS to simulate LRU SSD eviction!
	ossMu.Lock()
	ossObjects["media/"+videoKey] = mp4Bytes
	ossMu.Unlock()

	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      staticFID,
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  staticKey,
		SizeBytes:   int64(len(jpegBytes)),
		Width:       640,
		Height:      640,
		CreatedAt:   time.Now(),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:          videoFID,
		UploaderUID:     u1.UID,
		Kind:            "avatar",
		MimeType:        "video/mp4",
		StorageKey:      videoKey,
		PosterKey:       videoPosterKey,
		PosterSizeBytes: int64(len(jpegBytes)),
		SizeBytes:       int64(len(mp4Bytes)),
		Width:           640,
		Height:          640,
		OSSSynced:       true,
		CreatedAt:       time.Now(),
	})
	_ = st.AddUserProfilePhoto(ctx, &models.UserProfilePhoto{
		PhotoID:     staticFID,
		UserUID:     u1.UID,
		URL:         "/api/v1/media/" + staticFID,
		VideoFileID: videoFID,
		IsPrimary:   true,
		CreatedAt:   time.Now(),
	})
	avURL := "/api/v1/media/" + staticFID
	_, _ = st.UpdateUserProfile(ctx, u1.UID, nil, nil, &avURL, nil)

	staticTGID := gw.idMap.FileID(staticFID)
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1InputUser := &tg.InputUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}

	// Verify P0-AV-S1: UsersGetFullUser & PhotosGetUserPhotos emit "a"/"b"/"c" + VideoSizes
	fullRes, err := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: u1InputUser})
	if err != nil {
		t.Fatalf("users.getFullUser failed: %v", err)
	}
	profPhoto, ok := fullRes.(*tg.UsersUserFull).FullUser.ProfilePhoto.(*tg.Photo)
	if !ok {
		t.Fatalf("expected *tg.Photo on FullUser.ProfilePhoto, got %#v", fullRes.(*tg.UsersUserFull).FullUser.ProfilePhoto)
	}
	assertHasAvatarSizesABC(t, "UsersGetFullUser", profPhoto)
	if len(profPhoto.VideoSizes) == 0 {
		t.Fatal("expected VideoSizes on FullUser.ProfilePhoto")
	}

	// Verify P0-AV-S2: upload.getFile(ThumbSize="u") reads evicted MP4 from OSS, NEVER static JPEG!
	upRes, err := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{
			ID:            staticTGID,
			AccessHash:    gw.idMap.AccessHash("photo", staticTGID),
			FileReference: profPhoto.FileReference,
			ThumbSize:     "u",
		},
		Offset: 0,
		Limit:  4096,
	})
	if err != nil {
		t.Fatalf("P0-AV-S2 REGRESSION: upload.getFile(ThumbSize=u) failed on OSS-evicted video avatar: %v", err)
	}
	uf := upRes.(*tg.UploadFile)
	if _, isMP4 := uf.Type.(*tg.StorageFileMp4); !isMP4 {
		t.Fatalf("P0-AV-S2 REGRESSION: expected StorageFileMp4 for ThumbSize=u, got %T", uf.Type)
	}
	if !bytes.Equal(uf.Bytes, mp4Bytes) {
		t.Fatalf("P0-AV-S2 REGRESSION: ThumbSize=u returned non-OSS bytes (len=%d prefix=%x), expected authentic MP4", len(uf.Bytes), uf.Bytes[:min(8, len(uf.Bytes))])
	}

	// When video is ALSO missing from OSS, ThumbSize="u" MUST return error — NEVER fall back to static JPEG!
	ossMu.Lock()
	delete(ossObjects, "media/"+videoKey)
	ossMu.Unlock()
	if badRes, badErr := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{
			ID:            staticTGID,
			AccessHash:    gw.idMap.AccessHash("photo", staticTGID),
			FileReference: profPhoto.FileReference,
			ThumbSize:     "u",
		},
		Offset: 0,
		Limit:  4096,
	}); badErr == nil {
		t.Fatalf("P0-AV-S2 REGRESSION: ThumbSize=u fell back to static bytes when video missing from both SSD and OSS: %T len=%d", badRes.(*tg.UploadFile).Type, len(badRes.(*tg.UploadFile).Bytes))
	}

	// Verify P1-AV-S5: buildAvatarPhotoForDC on a video/* MediaFile emits "poster" CDN FileReference (NEVER "orig" MP4)
	vidTGID := gw.idMap.FileID(videoFID)
	vidPhoto := gw.buildAvatarPhotoForDC(vidTGID, time.Now(), 640, 640, 0, 2)
	assertHasAvatarSizesABC(t, "buildAvatarPhotoForDC(video)", vidPhoto)
	refStr := string(vidPhoto.FileReference)
	if strings.Contains(refStr, "|orig|") || !strings.Contains(refStr, "|poster|") {
		t.Fatalf("P1-AV-S5 REGRESSION: expected poster CDN ref on video MediaFile avatar, got %q", refStr)
	}
	// Static cover fetch ("a"/"b"/"c") on video MediaFile MUST return JPEG, NEVER MP4!
	for _, sz := range []string{"a", "b", "c"} {
		coverRes, cErr := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{
				ID:            vidTGID,
				AccessHash:    gw.idMap.AccessHash("photo", vidTGID),
				FileReference: vidPhoto.FileReference,
				ThumbSize:     sz,
			},
			Offset: 0,
			Limit:  4096,
		})
		if cErr != nil {
			t.Fatalf("static cover ThumbSize=%q on video MediaFile failed: %v", sz, cErr)
		}
		if _, isJPG := coverRes.(*tg.UploadFile).Type.(*tg.StorageFileJpeg); !isJPG {
			t.Fatalf("P0-AV-S1 REGRESSION: static cover ThumbSize=%q returned %T instead of JPEG", sz, coverRes.(*tg.UploadFile).Type)
		}
	}

	// 2. P0-AV-S3: Pure video avatar (URL == "", synthetic REST PhotoID="av_...", VideoFileID != "")
	// Delete old static avatar first, add pure video avatar
	_, _ = st.DeleteUserProfilePhoto(ctx, u1.UID, staticFID)
	emptyStr := ""
	_, _ = st.UpdateUserProfile(ctx, u1.UID, nil, nil, &emptyStr, nil)
	_ = st.AddUserProfilePhoto(ctx, &models.UserProfilePhoto{
		PhotoID:     "av_rest_pure_vid",
		UserUID:     u1.UID,
		URL:         "",
		VideoFileID: videoFID,
		IsPrimary:   true,
		CreatedAt:   time.Now(),
	})

	// PhotosGetUserPhotos MUST return the pure video avatar with "a"/"b"/"c" + VideoSizes!
	listRes, err := callRPC(t, gw, s2, &tg.PhotosGetUserPhotosRequest{UserID: u1InputUser, Limit: 20})
	if err != nil {
		t.Fatalf("photos.getUserPhotos failed: %v", err)
	}
	phList := listRes.(*tg.PhotosPhotos).Photos
	if len(phList) != 1 {
		t.Fatalf("P0-AV-S3 REGRESSION: expected 1 pure video avatar in photos.getUserPhotos, got %d", len(phList))
	}
	purePh := phList[0].(*tg.Photo)
	assertHasAvatarSizesABC(t, "PhotosGetUserPhotos(pure video)", purePh)
	if len(purePh.VideoSizes) == 0 {
		t.Fatal("P0-AV-S3 REGRESSION: missing VideoSizes on pure video avatar in photos.getUserPhotos")
	}
	// PhotosDeletePhotos MUST cleanly delete pure video avatar by VideoFileID without resurrecting!
	if _, err := callRPC(t, gw, s1, &tg.PhotosDeletePhotosRequest{
		ID: []tg.InputPhotoClass{&tg.InputPhoto{ID: purePh.ID, AccessHash: purePh.AccessHash}},
	}); err != nil {
		t.Fatalf("photos.deletePhotos on pure video avatar failed: %v", err)
	}
	afterDelRes, _ := callRPC(t, gw, s2, &tg.PhotosGetUserPhotosRequest{UserID: u1InputUser, Limit: 20})
	if len(afterDelRes.(*tg.PhotosPhotos).Photos) != 0 {
		t.Fatalf("P0-AV-S3 REGRESSION: pure video avatar resurrected after PhotosDeletePhotos: %d", len(afterDelRes.(*tg.PhotosPhotos).Photos))
	}

	// 3. P0-AV-S3 & P0-AV-S4: Group pure video avatar in ChannelsGetFullChannel + ChannelsEditPhoto service message + InputMessagesFilterChatPhotos!
	grp := &models.Group{
		GroupID:     "g_r18_av_grp",
		Name:        "AvatarGalleryGroup",
		Kind:        models.GroupKindGroup,
		OwnerUID:    u1.UID,
		MemberUIDs:  []string{u1.UID, "u_test02"},
		VideoFileID: videoFID,
		AvatarURL:   "",
		CreatedAt:   time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{"u_test02"})
	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	inCh := &tg.InputChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)}

	fullChRes, err := callRPC(t, gw, s1, &tg.ChannelsGetFullChannelRequest{Channel: inCh})
	if err != nil {
		t.Fatalf("channels.getFullChannel failed: %v", err)
	}
	chPh, ok := fullChRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).ChatPhoto.(*tg.Photo)
	if !ok {
		t.Fatalf("P0-AV-S3 REGRESSION: expected *tg.Photo for pure-video group ChatPhoto, got %T", fullChRes.(*tg.MessagesChatFull).FullChat.(*tg.ChannelFull).ChatPhoto)
	}
	assertHasAvatarSizesABC(t, "ChannelsGetFullChannel(pure video)", chPh)
	if len(chPh.VideoSizes) == 0 {
		t.Fatal("P0-AV-S3 REGRESSION: missing VideoSizes on pure-video group ChatPhoto")
	}

	// Upload a static JPEG via upload.saveFilePart and call ChannelsEditPhoto -> must persist MessageActionChatEditPhoto & be returned by InputMessagesFilterChatPhotos!
	const upFileID int64 = 981199
	if _, err := callRPC(t, gw, s1, &tg.UploadSaveFilePartRequest{
		FileID:   upFileID,
		FilePart: 0,
		Bytes:    jpegBytes,
	}); err != nil {
		t.Fatalf("upload.saveFilePart failed: %v", err)
	}
	editPhotoReq := &tg.ChannelsEditPhotoRequest{
		Channel: inCh,
		Photo: &tg.InputChatUploadedPhoto{
			File: &tg.InputFile{ID: upFileID, Parts: 1, Name: "group_avatar.jpg"},
		},
	}
	editUpdRes, err := callRPC(t, gw, s1, editPhotoReq)
	if err != nil {
		t.Fatalf("channels.editPhoto failed: %v", err)
	}
	var gotEditSvc *tg.MessageService
	for _, u := range editUpdRes.(*tg.Updates).Updates {
		if nm, ok := u.(*tg.UpdateNewChannelMessage); ok {
			if ms, ok := nm.Message.(*tg.MessageService); ok {
				gotEditSvc = ms
			}
		}
	}
	if gotEditSvc == nil {
		t.Fatalf("P0-AV-S4 REGRESSION: expected UpdateNewChannelMessage(MessageService) from ChannelsEditPhoto, got %#v", editUpdRes.(*tg.Updates).Updates)
	}
	actEdit, ok := gotEditSvc.Action.(*tg.MessageActionChatEditPhoto)
	if !ok {
		t.Fatalf("P0-AV-S4 REGRESSION: expected MessageActionChatEditPhoto, got %T", gotEditSvc.Action)
	}
	assertHasAvatarSizesABC(t, "MessageActionChatEditPhoto", actEdit.Photo.(*tg.Photo))

	// Query messages.search with InputMessagesFilterChatPhotos -> must return that MessageService!
	srchRes, err := callRPC(t, gw, s1, &tg.MessagesSearchRequest{
		Peer:   &tg.InputPeerChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)},
		Filter: &tg.InputMessagesFilterChatPhotos{},
		Limit:  20,
	})
	if err != nil {
		t.Fatalf("messages.search(InputMessagesFilterChatPhotos) failed: %v", err)
	}
	chMsgs := srchRes.(*tg.MessagesChannelMessages).Messages
	if len(chMsgs) != 1 {
		t.Fatalf("P0-AV-S4 REGRESSION: expected 1 chat_edit_photo service message in InputMessagesFilterChatPhotos search, got %d", len(chMsgs))
	}
	msFound, ok := chMsgs[0].(*tg.MessageService)
	if !ok {
		t.Fatalf("expected *tg.MessageService, got %T", chMsgs[0])
	}
	actFound, ok := msFound.Action.(*tg.MessageActionChatEditPhoto)
	if !ok {
		t.Fatalf("expected *tg.MessageActionChatEditPhoto, got %T", msFound.Action)
	}
	assertHasAvatarSizesABC(t, "InputMessagesFilterChatPhotos", actFound.Photo.(*tg.Photo))
}

func TestRound18LocalOnlyGroupDeletePrivacyPhotoGroupSyncAndIOSChecker(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98201, "test01", "Test123456!")
	s2, u2 := signInTestSession(t, gw, 98202, "test02", "Test123456!")
	sAdm, _ := signInTestSession(t, gw, 98203, "admin", "Admin123456!")

	// 1. P0-SYNC-1: Group local_only message.deleted MUST NOT broadcast to other MTProto members or advance shared channel PTS!
	grp := &models.Group{
		GroupID:    "g_r18_sync_del",
		Name:       "SyncDelRoom",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u2.UID})
	msgID := "m_r18_local_del_1"
	tgMsgID := gw.idMap.MsgID(msgID)
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   msgID,
		TGMsgID:     tgMsgID,
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: `{"type":1,"text":"hello"}`,
		CreatedAt:   time.Now(),
	})

	_, u1Key, u1Conn, u1Close := attachLivePushPipe(t, gw, u1.UID, 98211)
	defer u1Close()
	_, u2Key, u2Conn, u2Close := attachLivePushPipe(t, gw, u2.UID, 98212)
	defer u2Close()

	ptsBefore := gw.currentChannelPts(grp.GroupID)
	delPayload, _ := json.Marshal(map[string]any{
		"message_ids": []string{msgID},
		"tg_msg_id":   tgMsgID,
		"tg_msg_ids":  []int{tgMsgID},
		"local_only":  true,
	})
	gw.hub.PushToUIDs([]string{u1.UID}, wshub.Event{
		Type:        "message.deleted",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		Payload:     delPayload,
		Timestamp:   time.Now().UnixMilli(),
	})

	// Initiating user u1's MTProto device receives UpdateDeleteChannelMessages with PtsCount == 0
	u1Push, gotU1Push := readPushedUpdatesOpt(gw, u1Key, u1Conn, 2*time.Second)
	if !gotU1Push {
		t.Fatal("expected u1 device to receive UpdateDeleteChannelMessages(PtsCount=0)")
	}
	gotU1LocalDel := false
	if upds, ok := u1Push.(*tg.Updates); ok {
		for _, u := range upds.Updates {
			if dc, ok := u.(*tg.UpdateDeleteChannelMessages); ok && dc.PtsCount == 0 {
				gotU1LocalDel = true
			}
		}
	}
	if !gotU1LocalDel {
		t.Fatalf("expected u1 device to receive UpdateDeleteChannelMessages(PtsCount=0), got %#v", u1Push)
	}
	// Shared channel PTS MUST NOT have advanced!
	if ptsAfter := gw.currentChannelPts(grp.GroupID); ptsAfter != ptsBefore {
		t.Fatalf("P0-SYNC-1 REGRESSION: local_only group delete advanced channel PTS from %d to %d", ptsBefore, ptsAfter)
	}
	// Other group member u2 MUST NOT receive any pushed UpdateDeleteChannelMessages!
	if u2Push, gotU2Push := readPushedUpdatesOpt(gw, u2Key, u2Conn, 250*time.Millisecond); gotU2Push {
		t.Fatalf("P0-SYNC-1 REGRESSION: other group member u2 received push on u1 local_only delete: %#v", u2Push)
	}

	// 2. P1-PRIV-1: PrivacyKeyProfilePhoto enforced across mapUser, UsersGetFullUser, PhotosGetUserPhotos, and authorizePeerPhotoLocation
	avFID := "fid_r18_priv_av"
	avKey := avFID + ".jpg"
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, avKey), makeTestJPEGBytes(320, 320), 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      avFID,
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  avKey,
		SizeBytes:   2048,
		CreatedAt:   time.Now(),
	})
	avURL := "/api/v1/media/" + avFID
	_, _ = st.UpdateUserProfile(ctx, u1.UID, nil, nil, &avURL, nil)
	_ = st.AddUserProfilePhoto(ctx, &models.UserProfilePhoto{PhotoID: avFID, UserUID: u1.UID, URL: avURL, IsPrimary: true, CreatedAt: time.Now()})
	_ = st.SetUserPrivacyRule(ctx, u1.UID, models.PrivacyKeyProfilePhoto, models.PrivacyRule{Visibility: "nobody"})
	gw.InvalidatePrivacyCache(u1.UID)

	u1Fresh, _ := st.GetUserByUID(ctx, u1.UID)
	u1TGID := gw.idMap.UserID(ctx, st, u1.UID)
	u1InUser := &tg.InputUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}
	u1Peer := &tg.InputPeerUser{UserID: u1TGID, AccessHash: gw.idMap.AccessHash("user", u1TGID)}

	// Regular viewer u2 MUST NOT see u1's avatar anywhere in MTProto
	mappedForU2 := gw.mapUser(ctx, u1Fresh, u2.UID, false)
	if mappedForU2.Photo != nil {
		if _, empty := mappedForU2.Photo.(*tg.UserProfilePhotoEmpty); !empty {
			t.Fatalf("P1-PRIV-1 REGRESSION: mapUser leaked photo under nobody privacy: %#v", mappedForU2.Photo)
		}
	}
	fullForU2, _ := callRPC(t, gw, s2, &tg.UsersGetFullUserRequest{ID: u1InUser})
	if fullForU2.(*tg.UsersUserFull).FullUser.ProfilePhoto != nil {
		t.Fatalf("P1-PRIV-1 REGRESSION: UsersGetFullUser leaked ProfilePhoto under nobody privacy")
	}
	photosForU2, _ := callRPC(t, gw, s2, &tg.PhotosGetUserPhotosRequest{UserID: u1InUser, Limit: 10})
	if len(photosForU2.(*tg.PhotosPhotos).Photos) != 0 {
		t.Fatalf("P1-PRIV-1 REGRESSION: PhotosGetUserPhotos leaked photos under nobody privacy")
	}
	if _, dlErr := callRPC(t, gw, s2, &tg.UploadGetFileRequest{
		Location: &tg.InputPeerPhotoFileLocation{Peer: u1Peer, PhotoID: gw.idMap.FileID(avFID)},
		Offset:   0,
		Limit:    4096,
	}); dlErr == nil {
		t.Fatal("P1-PRIV-1 REGRESSION: authorizePeerPhotoLocation allowed downloading avatar under nobody privacy")
	}
	// Self (s1) & Admin (sAdm) MUST still see u1's avatar
	fullForAdm, _ := callRPC(t, gw, sAdm, &tg.UsersGetFullUserRequest{ID: u1InUser})
	if fullForAdm.(*tg.UsersUserFull).FullUser.ProfilePhoto == nil {
		t.Fatal("expected admin to bypass PrivacyKeyProfilePhoto")
	}
	fullForSelf, _ := callRPC(t, gw, s1, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
	if fullForSelf.(*tg.UsersUserFull).FullUser.ProfilePhoto == nil {
		t.Fatal("expected self to always see own ProfilePhoto")
	}

	// 3. P1-SYNC-5: MessagesEditChatDefaultBannedRights & ChannelsEditBanned (kick) push group.updated to WS hub (kicked user notified BEFORE LeaveGroupOnline)
	u2WS := gw.hub.RegisterMockOnlineForTest(u2.UID, "u2_ws_r18_mt", []string{grp.GroupID})

	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	chPeer := &tg.InputPeerChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)}
	if _, err := callRPC(t, gw, s1, &tg.MessagesEditChatDefaultBannedRightsRequest{
		Peer:         chPeer,
		BannedRights: tg.ChatBannedRights{SendMessages: true},
	}); err != nil {
		t.Fatalf("MessagesEditChatDefaultBannedRights failed: %v", err)
	}
	select {
	case raw := <-u2WS:
		var ev struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &ev)
		if ev.Type != "group.updated" {
			t.Fatalf("P1-SYNC-5: expected group.updated WS event on DefaultBannedRights edit, got %q", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("P1-SYNC-5: timed out waiting for group.updated WS event")
	}

	// Kick u2 via ChannelsEditBanned -> u2 MUST receive WS group.updated BEFORE LeaveGroupOnline!
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      &tg.InputChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)},
		Participant:  &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned(kick) failed: %v", err)
	}
	select {
	case raw := <-u2WS:
		var ev struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &ev)
		if ev.Type != "group.updated" {
			t.Fatalf("P1-SYNC-5: expected kicked u2 to receive group.updated before LeaveGroupOnline, got %q", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("P1-SYNC-5: kicked u2 never received WS group.updated notification")
	}

	// 4. P1-PUSH-1: HasLiveIOSForegroundSession returns false for Windows Desktop session and true for iOS session!
	winSess := &liveSession{
		AuthKeyID64: 98290,
		SessionID:   1,
		UserUID:     u1.UID,
	}
	winSess.setClientMeta(2040, "Windows PC", "Windows 11", "4.0.19", "tdesktop")
	gw.mu.Lock()
	if gw.sessionsByUser[u1.UID] == nil {
		gw.sessionsByUser[u1.UID] = map[sessionKey]*liveSession{}
	}
	// Replace u1 sessions temporarily with only Windows session
	origU1Sessions := gw.sessionsByUser[u1.UID]
	gw.sessionsByUser[u1.UID] = map[sessionKey]*liveSession{{authKeyID: 98290, sessionID: 1}: winSess}
	gw.mu.Unlock()
	if !gw.HasLiveNonAuxSession(u1.UID) {
		t.Fatal("expected Windows session to count as HasLiveNonAuxSession")
	}
	if gw.HasLiveIOSForegroundSession(u1.UID) {
		t.Fatal("P1-PUSH-1 REGRESSION: Windows Desktop MTProto session was misclassified as iOS foreground session!")
	}
	iosSess := &liveSession{
		AuthKeyID64: 98291,
		SessionID:   2,
		UserUID:     u1.UID,
	}
	iosSess.setClientMeta(10840, "iPhone 16 Pro", "iOS 18.2", "4.0.17", "ios")
	gw.mu.Lock()
	gw.sessionsByUser[u1.UID][sessionKey{authKeyID: 98291, sessionID: 2}] = iosSess
	gw.mu.Unlock()
	if !gw.HasLiveIOSForegroundSession(u1.UID) {
		t.Fatal("P1-PUSH-1 REGRESSION: active foreground iOS session was not detected by HasLiveIOSForegroundSession!")
	}
	gw.mu.Lock()
	gw.sessionsByUser[u1.UID] = origU1Sessions
	gw.mu.Unlock()
}

func TestRound18GatekeeperMTProtoP1VideoAvatar404HistoricalAndTargetUID(t *testing.T) {
	gw, st, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	ctx := context.Background()

	s1, u1 := signInTestSession(t, gw, 98301, "test01", "Test123456!")
	_, u2 := signInTestSession(t, gw, 98302, "test02", "Test123456!")

	jpegBytes := makeTestJPEGBytes(320, 320)
	mp4Bytes := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00}, bytes.Repeat([]byte("H"), 512)...)

	// ==================== P1-3A: Static-only photo requested with ThumbSize="u"/"v"/"p" MUST return 404 (NEVER static JPEG) ====================
	staticOnlyFID := "fid_r18_gk_static_only"
	staticOnlyKey := staticOnlyFID + ".jpg"
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, staticOnlyKey), jpegBytes, 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      staticOnlyFID,
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  staticOnlyKey,
		SizeBytes:   int64(len(jpegBytes)),
		Width:       320,
		Height:      320,
		CreatedAt:   time.Now(),
	})
	staticOnlyTGID := gw.idMap.FileID(staticOnlyFID)
	for _, ts := range []string{"u", "v", "p"} {
		res, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
			Location: &tg.InputPhotoFileLocation{
				ID:         staticOnlyTGID,
				AccessHash: gw.idMap.AccessHash("photo", staticOnlyTGID),
				ThumbSize:  ts,
			},
			Offset: 0,
			Limit:  4096,
		})
		if err == nil {
			t.Fatalf("P1-3 REGRESSION: static-only avatar with ThumbSize=%q returned %T (len=%d) instead of 404 FILE_PARTS_INVALID", ts, res.(*tg.UploadFile).Type, len(res.(*tg.UploadFile).Bytes))
		}
		if !strings.Contains(err.Error(), "FILE_PARTS_INVALID") {
			t.Fatalf("P1-3: expected FILE_PARTS_INVALID error for ThumbSize=%q, got %v", ts, err)
		}
	}

	// ==================== P1-3B: Historical group video avatar stored in chat_edit_photo stays streamable after group switches to newer avatar ====================
	grp := &models.Group{
		GroupID:    "g_r18_gk_hist",
		Name:       "GKHistGroup",
		Kind:       models.GroupKindGroup,
		OwnerUID:   u1.UID,
		MemberUIDs: []string{u1.UID, u2.UID},
		CreatedAt:  time.Now(),
	}
	_ = st.CreateGroup(ctx, grp)
	_ = st.AddGroupMembers(ctx, grp.GroupID, []string{u2.UID})
	chTGID := gw.idMap.GroupID(ctx, st, grp.GroupID)
	inCh := &tg.InputChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)}

	// Seed an older static photo + linked video MP4 persisted via chat_edit_photo service message,
	// then supersede the group's current avatar with a brand new static photo (no video).
	oldStaticFID := "fid_r18_gk_old_grp_static"
	oldVideoFID := "fid_r18_gk_old_grp_video"
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, oldStaticFID+".jpg"), jpegBytes, 0o644)
	_ = os.WriteFile(filepath.Join(gw.cfg.MediaDir, oldVideoFID+".mp4"), mp4Bytes, 0o644)
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      oldStaticFID,
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "image/jpeg",
		StorageKey:  oldStaticFID + ".jpg",
		SizeBytes:   int64(len(jpegBytes)),
		Width:       320,
		Height:      320,
		CreatedAt:   time.Now().Add(-2 * time.Minute),
	})
	_ = st.SaveMediaFile(ctx, &models.MediaFile{
		FileID:      oldVideoFID,
		UploaderUID: u1.UID,
		Kind:        "avatar",
		MimeType:    "video/mp4",
		StorageKey:  oldVideoFID + ".mp4",
		SizeBytes:   int64(len(mp4Bytes)),
		Width:       320,
		Height:      320,
		CreatedAt:   time.Now().Add(-2 * time.Minute),
	})
	oldSvcPayload, _ := json.Marshal(map[string]any{
		"type":           models.MsgTypeService,
		"service_action": "chat_edit_photo",
		"file_id":        oldStaticFID,
		"avatar_url":     "/api/v1/media/" + oldStaticFID,
		"video_file_id":  oldVideoFID,
		"is_video":       true,
	})
	_ = st.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   "m_r18_gk_old_grp_av",
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     u1.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(oldSvcPayload),
		TGMsgID:     gw.idMap.MsgID("m_r18_gk_old_grp_av"),
		CreatedAt:   time.Now().Add(-2 * time.Minute),
	})
	// Now change group's CURRENT avatar to staticOnlyFID (no video_file_id on groups row)
	_, _ = st.UpdateGroupAvatarVideo(ctx, grp.GroupID, "/api/v1/media/"+staticOnlyFID, "", 0, "")

	// Fetch historical video avatar via messages.search(InputMessagesFilterChatPhotos) and download ThumbSize="u"!
	srchRes, err := callRPC(t, gw, s1, &tg.MessagesSearchRequest{
		Peer:   &tg.InputPeerChannel{ChannelID: chTGID, AccessHash: gw.idMap.AccessHash("channel", chTGID)},
		Filter: &tg.InputMessagesFilterChatPhotos{},
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("messages.search(InputMessagesFilterChatPhotos) failed: %v", err)
	}
	msgs := srchRes.(*tg.MessagesChannelMessages).Messages
	if len(msgs) == 0 {
		t.Fatal("expected historical chat_edit_photo service message")
	}
	histPh := msgs[0].(*tg.MessageService).Action.(*tg.MessageActionChatEditPhoto).Photo.(*tg.Photo)
	histUp, err := callRPC(t, gw, s1, &tg.UploadGetFileRequest{
		Location: &tg.InputPhotoFileLocation{
			ID:            histPh.ID,
			AccessHash:    histPh.AccessHash,
			FileReference: histPh.FileReference,
			ThumbSize:     "u",
		},
		Offset: 0,
		Limit:  4096,
	})
	if err != nil {
		t.Fatalf("P1-3 REGRESSION: failed to stream historical group video avatar ThumbSize=u: %v", err)
	}
	histUF := histUp.(*tg.UploadFile)
	if _, isMP4 := histUF.Type.(*tg.StorageFileMp4); !isMP4 || !bytes.Equal(histUF.Bytes, mp4Bytes) {
		t.Fatalf("P1-3 REGRESSION: historical group video avatar returned %T len=%d, want MP4 bytes", histUF.Type, len(histUF.Bytes))
	}

	// ==================== P1-1 (MTProto): ChannelsEditAdmin & ChannelsEditBanned include target_uid in group.updated ====================
	u2WS := gw.hub.RegisterMockOnlineForTest(u2.UID, "u2_ws_r18_gk_mt", []string{grp.GroupID})
	u2TGID := gw.idMap.UserID(ctx, st, u2.UID)
	readMTProtoGroupTarget := func(label string) string {
		t.Helper()
		select {
		case raw := <-u2WS:
			var ev struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			_ = json.Unmarshal(raw, &ev)
			if ev.Type != "group.updated" {
				t.Fatalf("P1-1 MTProto [%s]: expected group.updated, got %q", label, ev.Type)
			}
			tid, _ := ev.Payload["target_uid"].(string)
			return tid
		case <-time.After(time.Second):
			t.Fatalf("P1-1 MTProto [%s]: timed out waiting for group.updated WS event", label)
			return ""
		}
	}

	// 1) ChannelsEditAdmin -> target_uid == u2.UID
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditAdminRequest{
		Channel:     inCh,
		UserID:      &tg.InputUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		AdminRights: tg.ChatAdminRights{ChangeInfo: true},
		Rank:        "Mod",
	}); err != nil {
		t.Fatalf("ChannelsEditAdmin failed: %v", err)
	}
	if got := readMTProtoGroupTarget("ChannelsEditAdmin"); got != u2.UID {
		t.Fatalf("P1-1 REGRESSION: ChannelsEditAdmin target_uid=%q want %q", got, u2.UID)
	}

	// 2) ChannelsEditBanned (restrict/mute) -> target_uid == u2.UID
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		BannedRights: tg.ChatBannedRights{SendMessages: true},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned(mute) failed: %v", err)
	}
	if got := readMTProtoGroupTarget("ChannelsEditBanned(mute)"); got != u2.UID {
		t.Fatalf("P1-1 REGRESSION: ChannelsEditBanned(mute) target_uid=%q want %q", got, u2.UID)
	}

	// 3) ChannelsEditBanned (kick) -> kicked u2 receives group.updated with target_uid == u2.UID BEFORE LeaveGroupOnline
	if _, err := callRPC(t, gw, s1, &tg.ChannelsEditBannedRequest{
		Channel:      inCh,
		Participant:  &tg.InputPeerUser{UserID: u2TGID, AccessHash: gw.idMap.AccessHash("user", u2TGID)},
		BannedRights: tg.ChatBannedRights{ViewMessages: true},
	}); err != nil {
		t.Fatalf("ChannelsEditBanned(kick) failed: %v", err)
	}
	if got := readMTProtoGroupTarget("ChannelsEditBanned(kick)"); got != u2.UID {
		t.Fatalf("P1-1 REGRESSION: ChannelsEditBanned(kick) target_uid=%q want %q", got, u2.UID)
	}
}

