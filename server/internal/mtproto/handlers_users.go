package mtproto

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func isValidUsernameFormat(u string) bool {
	return models.IsValidUsername(u)
}

func (g *Gateway) handleUsersRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.UsersGetUsersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UsersGetUsersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		out := make([]tg.UserClass, 0, len(req.ID))
		for _, in := range req.ID {
			switch v := in.(type) {
			case *tg.InputUserSelf:
				out = append(out, g.mapUser(r.ctx, me, me.UID, true))
			case *tg.InputUser:
				if app, ok := g.resolveMiniAppByBotID(r.ctx, me, v.UserID); ok {
					out = append(out, g.buildMiniAppBotUser(*app))
					continue
				}
				uid := g.idMap.ResolveUserUID(r.ctx, g.store, v.UserID)
				if uid != "" {
					if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
						out = append(out, g.mapUser(r.ctx, u, me.UID, false))
						continue
					}
				}
				out = append(out, &tg.UserEmpty{ID: v.UserID})
			case *tg.InputUserFromMessage:
				if app, ok := g.resolveMiniAppByBotID(r.ctx, me, v.UserID); ok {
					out = append(out, g.buildMiniAppBotUser(*app))
					continue
				}
				uid := g.idMap.ResolveUserUID(r.ctx, g.store, v.UserID)
				if uid != "" {
					if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
						out = append(out, g.mapUser(r.ctx, u, me.UID, false))
						continue
					}
				}
				out = append(out, &tg.UserEmpty{ID: v.UserID})
			}
		}
		return &tg.UserClassVector{Elems: out}, true, nil

	case tg.UsersGetFullUserRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UsersGetFullUserRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if app, ok := g.resolveMiniAppFromInputUser(r.ctx, me, req.ID); ok {
			return g.buildMiniAppFullUser(*app), true, nil
		}
		var target *models.User
		switch v := req.ID.(type) {
		case *tg.InputUserSelf:
			target = me
		case *tg.InputUser:
			if uid := g.idMap.ResolveUserUID(r.ctx, g.store, v.UserID); uid != "" {
				if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
					target = u
				}
			}
		case *tg.InputUserFromMessage:
			if uid := g.idMap.ResolveUserUID(r.ctx, g.store, v.UserID); uid != "" {
				if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
					target = u
				}
			}
		}
		if target == nil {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		tgUser := g.mapUser(r.ctx, target, me.UID, target.UID == me.UID)
		blocked := g.store.IsBlocked(r.ctx, me.UID, target.UID)
		commonGroups, _ := g.store.ListCommonGroups(r.ctx, me.UID, target.UID, 100)
		notify := tg.PeerNotifySettings{}
		notify.SetShowPreviews(true)
		ttlPeriod := 0
		var dmPref models.ChannelPref
		var peerPref models.ChannelPref
		if target.UID != me.UID {
			dmPref = g.loadChannelPref(r.ctx, me.UID, target.UID, models.ChannelTypePerson)
			peerPref = g.loadChannelPref(r.ctx, target.UID, me.UID, models.ChannelTypePerson)
			notify.SetSilent(dmPref.IsMuted)
			if dmPref.MuteUntil != nil && dmPref.MuteUntil.After(time.Now()) {
				notify.SetMuteUntil(int(dmPref.MuteUntil.Unix()))
			} else if dmPref.IsMuted {
				notify.SetMuteUntil(2147483647)
			}
			ttlPeriod = dmPref.HistoryTTLSec
			if ttlPeriod <= 0 {
				ttlPeriod = g.effectiveDefaultHistoryTTL(r.ctx, me.UID)
			} else {
				if ttlPeriod >= 28*86400 && ttlPeriod <= 30*86400 {
					ttlPeriod = 31 * 86400
				}
				if siteTTL := g.sitePrivateRetentionSec(r.ctx); siteTTL > 0 && ttlPeriod > siteTTL {
					ttlPeriod = siteTTL
				}
			}
		} else {
			dmPref = g.loadChannelPref(r.ctx, me.UID, target.UID, models.ChannelTypePerson)
		}
		allowVoice := g.isFeatureAllowed(r.ctx, me, "allow_voice_call")
		allowVideo := g.isFeatureAllowed(r.ctx, me, "allow_video_call")
		isTargetSys := models.IsSystemUser(target.UID, target.Role)
		full := tg.UserFull{
			ID:               tgUser.ID,
			About:            target.Bio,
			Blocked:          blocked,
			CanPinMessage:    !isTargetSys,
			CommonChatsCount: len(commonGroups),
			NotifySettings:   notify,
			Settings:         tg.PeerSettings{},
		}
		full.SetPhoneCallsAvailable(allowVoice && target.UID != me.UID && !isTargetSys)
		full.SetVideoCallsAvailable(allowVideo && target.UID != me.UID && !isTargetSys)
		if target.UID != me.UID {
			if dmPref.ProtectContent {
				full.SetNoforwardsMyEnabled(true)
			}
			if peerPref.ProtectContent {
				full.SetNoforwardsPeerEnabled(true)
			}
			if _, note, _, err := g.store.GetFriendship(r.ctx, me.UID, target.UID); err == nil && strings.TrimSpace(note) != "" {
				full.SetNote(tg.TextWithEntities{Text: note})
			}
		}
		if ttlPeriod > 0 {
			full.SetTTLPeriod(ttlPeriod)
		}
		// Emit Birthday if configured on user profile (stored as YYYY-MM-DD or 0000-MM-DD)
		if bParts := strings.Split(strings.TrimSpace(target.Birthday), "-"); len(bParts) == 3 {
			yr, _ := strconv.Atoi(bParts[0])
			mo, _ := strconv.Atoi(bParts[1])
			dy, _ := strconv.Atoi(bParts[2])
			if mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
				bday := tg.Birthday{Day: dy, Month: mo}
				if yr >= 1900 && yr <= 2100 {
					bday.SetYear(yr)
				}
				full.SetBirthday(bday)
			}
		}
		// Emit per-chat ThemeEmoticon and custom Wallpaper
		if strings.TrimSpace(dmPref.ThemeEmoticon) != "" {
			full.SetTheme(&tg.ChatTheme{Emoticon: strings.TrimSpace(dmPref.ThemeEmoticon)})
		}
		if wp := g.loadChatWallpaper(r.ctx, me.UID, target.UID, models.ChannelTypePerson); wp != nil {
			full.SetWallpaper(wp)
		}
		if fid, _, _, videoFileID, videoStartTS, videoEmojiMarkup := g.resolveUserAvatarMeta(r.ctx, target); fid != "" {
			w, h := g.getMediaDims(fid)
			photo := g.buildPhotoForDC(g.idMap.FileID(fid), target.CreatedAt, w, h, 0, g.dcFromCtx(r.ctx))
			if vs := g.buildAvatarVideoSizes(r.ctx, videoFileID, videoStartTS, videoEmojiMarkup); len(vs) > 0 {
				photo.SetVideoSizes(vs)
			}
			full.SetProfilePhoto(photo)
		}
		if target.UID != me.UID {
			if customPhotos, err := g.store.ListContactCustomPhotos(r.ctx, me.UID); err == nil {
				if customURL := strings.TrimSpace(customPhotos[target.UID]); customURL != "" {
					if cfid := extractMediaFileIDFromURL(customURL); cfid != "" {
						cw, ch := g.getMediaDims(cfid)
						full.SetPersonalPhoto(g.buildPhotoForDC(g.idMap.FileID(cfid), time.Now(), cw, ch, 0, g.dcFromCtx(r.ctx)))
					}
				}
			}
		}
		dmKey := auditChannelKey(me.UID, target.UID, models.ChannelTypePerson)
		if pins, err := g.store.ListChannelPins(r.ctx, dmKey, models.ChannelTypePerson); err == nil && len(pins) > 0 {
			if pid := g.idMap.MsgID(pins[0].MessageID); pid > 0 {
				full.SetPinnedMsgID(pid)
			}
		} else if pin, err := g.store.GetPinnedMessage(r.ctx, dmKey, models.ChannelTypePerson); err == nil && pin != nil && pin.MessageID != "" {
			if pid := g.idMap.MsgID(pin.MessageID); pid > 0 {
				full.SetPinnedMsgID(pid)
			}
		}
		return &tg.UsersUserFull{
			FullUser: full,
			Users:    []tg.UserClass{tgUser},
		}, true, nil

	case tg.AccountUpdateProfileRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_profile") {
			return nil, true, tgerr.New(403, "PROFILE_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.AccountUpdateProfileRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var nickPtr, bioPtr *string
		fn, hasFN := req.GetFirstName()
		ln, hasLN := req.GetLastName()
		if hasFN || hasLN {
			firstPart := strings.TrimSpace(fn)
			lastPart := strings.TrimSpace(ln)
			if !hasFN {
				existing := strings.TrimSpace(me.Nickname)
				if sp := strings.IndexByte(existing, ' '); sp >= 0 {
					firstPart = strings.TrimSpace(existing[:sp])
				} else {
					firstPart = existing
				}
			}
			full := strings.TrimSpace(strings.TrimSpace(firstPart) + " " + strings.TrimSpace(lastPart))
			if full != "" {
				nickPtr = &full
			}
		}
		if about, ok := req.GetAbout(); ok {
			a := strings.TrimSpace(about)
			bioPtr = &a
		}
		updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nickPtr, bioPtr, nil, nil)
		if err != nil {
			return nil, true, tgerr.New(400, "PROFILE_UPDATE_FAILED")
		}
		g.broadcastProfileUpdate(r.ctx, updated)
		return g.mapUser(r.ctx, updated, me.UID, true), true, nil

	case tg.AccountCheckUsernameRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_username") {
			return nil, true, tgerr.New(403, "USERNAME_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.AccountCheckUsernameRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !models.IsAdminRole(me.Role) && me.UsernameLocked {
			return nil, true, tgerr.New(400, "USERNAME_CHANGE_LOCKED")
		}
		uname := strings.TrimPrefix(strings.TrimSpace(req.Username), "@")
		if !isValidUsernameFormat(uname) {
			return nil, true, tgerr.New(400, "USERNAME_INVALID")
		}
		if strings.EqualFold(uname, me.Username) {
			return &tg.BoolTrue{}, true, nil
		}
		avail, err := g.store.IsUsernameAvailable(r.ctx, uname)
		if err != nil || !avail {
			return &tg.BoolFalse{}, true, nil
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountUpdateUsernameRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_username") {
			return nil, true, tgerr.New(403, "USERNAME_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.AccountUpdateUsernameRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		isAdmin := models.IsAdminRole(me.Role)
		if !isAdmin && me.UsernameLocked {
			return nil, true, tgerr.New(400, "USERNAME_CHANGE_LOCKED")
		}
		uname := strings.TrimPrefix(strings.TrimSpace(req.Username), "@")
		if !isValidUsernameFormat(uname) {
			return nil, true, tgerr.New(400, "USERNAME_INVALID")
		}
		updated, err := g.store.UpdateUsernameWithLock(r.ctx, me.UID, uname, !isAdmin)
		if err != nil {
			if errors.Is(err, store.ErrUsernameLocked) {
				return nil, true, tgerr.New(400, "USERNAME_CHANGE_LOCKED")
			}
			return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
		}
		g.broadcastProfileUpdate(r.ctx, updated)
		if !isAdmin {
			now := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{updated.UID}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.UpdateShort{Update: &tg.UpdateConfig{}, Date: now}
			})
			g.sendServiceNotification(
				r.ctx,
				updated.UID,
				"用户名已锁定",
				fmt.Sprintf("您已成功设置用户名 @%s。根据系统安全策略，用户名仅支持设置一次并已自动锁定；如需后续修改，请联系管理员解锁。", updated.Username),
				false,
			)
		}
		return g.mapUser(r.ctx, updated, me.UID, true), true, nil

	case tg.AccountUpdateStatusRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountUpdateStatusRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.Offline {
			_ = g.store.UpdateUserLastSeen(r.ctx, me.UID, time.Now())
		}
		return &tg.BoolTrue{}, true, nil

	case tg.PhotosUploadProfilePhotoRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_avatar") {
			return nil, true, tgerr.New(403, "AVATAR_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.PhotosUploadProfilePhotoRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		startTS, _ := req.GetVideoStartTs()
		var emojiMarkupJSON string
		if em, ok := req.GetVideoEmojiMarkup(); ok && em != nil {
			emojiMarkupJSON = encodeVideoEmojiMarkupJSON(em)
		}

		videoObj, hasVideoObj := req.GetVideo()
		fileObj, hasFileObj := req.GetFile()

		if hasVideoObj && videoObj != nil {
			vmf, vw, vh, err := g.commitInputFile(r.ctx, me.UID, videoObj, "avatar", "video/mp4")
			if err != nil {
				return nil, true, tgerr.New(400, "VIDEO_FILE_INVALID")
			}
			primaryMF := vmf
			w, h := vw, vh
			// If client also provided a static poster image, store it as primary static photo linked to videoFileID!
			if hasFileObj && fileObj != nil {
				if pmf, pw, ph, pErr := g.commitInputFile(r.ctx, me.UID, fileObj, "avatar", "image/jpeg"); pErr == nil && pmf != nil {
					primaryMF = pmf
					if pw > 0 && ph > 0 {
						w, h = pw, ph
					}
				}
			}
			if w <= 0 || h <= 0 {
				w, h = 640, 640
			}
			avatarURL := "/api/v1/media/" + primaryMF.FileID
			_ = g.store.AddUserProfilePhoto(r.ctx, &models.UserProfilePhoto{
				PhotoID:          primaryMF.FileID,
				UserUID:          me.UID,
				URL:              avatarURL,
				VideoFileID:      vmf.FileID,
				VideoStartTS:     startTS,
				VideoEmojiMarkup: emojiMarkupJSON,
				IsPrimary:        true,
				CreatedAt:        primaryMF.CreatedAt,
			})
			updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nil, nil, &avatarURL, nil)
			if err == nil && updated != nil {
				g.broadcastProfileUpdate(r.ctx, updated)
				pid := g.idMap.FileID(primaryMF.FileID)
				photo := g.buildPhotoForDC(pid, primaryMF.CreatedAt, w, h, int(primaryMF.SizeBytes), g.sessionDC(r))
				if vs := g.buildAvatarVideoSizes(r.ctx, vmf.FileID, startTS, emojiMarkupJSON); len(vs) > 0 {
					photo.SetVideoSizes(vs)
				}
				return &tg.PhotosPhoto{
					Photo: photo,
					Users: []tg.UserClass{g.mapUser(r.ctx, updated, me.UID, true)},
				}, true, nil
			}
		}
		if hasFileObj && fileObj != nil {
			mf, w, h, err := g.commitInputFile(r.ctx, me.UID, fileObj, "avatar", "image/jpeg")
			if err != nil {
				return nil, true, tgerr.New(400, "PHOTO_INVALID")
			}
			if w <= 0 || h <= 0 {
				w, h = 512, 512
			}
			avatarURL := "/api/v1/media/" + mf.FileID
			_ = g.store.AddUserProfilePhoto(r.ctx, &models.UserProfilePhoto{
				PhotoID:          mf.FileID,
				UserUID:          me.UID,
				URL:              avatarURL,
				VideoStartTS:     startTS,
				VideoEmojiMarkup: emojiMarkupJSON,
				IsPrimary:        true,
				CreatedAt:        mf.CreatedAt,
			})
			updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nil, nil, &avatarURL, nil)
			if err == nil && updated != nil {
				g.broadcastProfileUpdate(r.ctx, updated)
				pid := g.idMap.FileID(mf.FileID)
				photo := g.buildPhotoForDC(pid, mf.CreatedAt, w, h, int(mf.SizeBytes), g.sessionDC(r))
				if vs := g.buildAvatarVideoSizes(r.ctx, "", startTS, emojiMarkupJSON); len(vs) > 0 {
					photo.SetVideoSizes(vs)
				}
				return &tg.PhotosPhoto{
					Photo: photo,
					Users: []tg.UserClass{g.mapUser(r.ctx, updated, me.UID, true)},
				}, true, nil
			}
		}
		return &tg.PhotosPhoto{
			Photo: &tg.PhotoEmpty{ID: 0},
			Users: []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)},
		}, true, nil

	case tg.PhotosUpdateProfilePhotoRequestTypeID:
		return g.handlePhotosUpdateProfilePhoto(r)

	case tg.PhotosUploadContactProfilePhotoRequestTypeID:
		return g.handlePhotosUploadContactProfilePhoto(r)

	case tg.PhotosDeletePhotosRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_change_avatar") {
			return nil, true, tgerr.New(403, "AVATAR_EDIT_DISABLED_BY_ADMIN")
		}
		var req tg.PhotosDeletePhotosRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		curAvatarFID := extractMediaFileIDFromURL(me.AvatarURL)
		var curAvatarTGID int64
		if curAvatarFID != "" {
			curAvatarTGID = g.idMap.FileID(curAvatarFID)
		}
		profilePhotos, _ := g.store.ListUserProfilePhotos(r.ctx, me.UID)
		deletedIDs := make([]int64, 0, len(req.ID))
		nextAvatarURL := me.AvatarURL
		avatarCleared := false
		for _, in := range req.ID {
			ip, ok := in.(*tg.InputPhoto)
			if !ok {
				continue
			}
			deletedIDs = append(deletedIDs, ip.ID)
			goFID := g.idMap.ResolveGoFileID(ip.ID)
			matchedProfile := false
			for _, pp := range profilePhotos {
				ppFID := extractMediaFileIDFromURL(pp.URL)
				if (goFID != "" && ppFID == goFID) || (ppFID != "" && g.idMap.FileID(ppFID) == ip.ID) {
					if fallbackURL, err := g.store.DeleteUserProfilePhoto(r.ctx, me.UID, pp.PhotoID); err == nil {
						nextAvatarURL = fallbackURL
						avatarCleared = true
						matchedProfile = true
					}
				}
			}
			if !matchedProfile && (ip.ID == curAvatarTGID || (goFID != "" && goFID == curAvatarFID) || len(profilePhotos) == 0) {
				nextAvatarURL = ""
				avatarCleared = true
			}
		}
		if avatarCleared {
			if updated, err := g.store.UpdateUserProfile(r.ctx, me.UID, nil, nil, &nextAvatarURL, nil); err == nil && updated != nil {
				g.broadcastProfileUpdate(r.ctx, updated)
			}
		}
		return &tg.LongVector{Elems: deletedIDs}, true, nil

	case tg.PhotosGetUserPhotosRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhotosGetUserPhotosRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		targetUID := me.UID
		switch v := req.UserID.(type) {
		case *tg.InputUser:
			if uid := g.idMap.ResolveUserUID(r.ctx, g.store, v.UserID); uid != "" {
				targetUID = uid
			}
		}
		u, _ := g.store.GetUserByUID(r.ctx, targetUID)
		var photos []tg.PhotoClass
		var users []tg.UserClass
		if u != nil {
			users = append(users, g.mapUser(r.ctx, u, me.UID, targetUID == me.UID))
			seenFID := map[string]struct{}{}
			dcID := g.dcFromCtx(r.ctx)
			history, _ := g.store.ListUserProfilePhotos(r.ctx, targetUID)
			metaByFID := map[string]models.UserProfilePhoto{}
			for _, pp := range history {
				if pfid := extractMediaFileIDFromURL(pp.URL); pfid != "" {
					metaByFID[pfid] = pp
				}
			}
			appendAvatarByURL := func(rawURL string, createdAt time.Time) {
				fid := extractMediaFileIDFromURL(rawURL)
				if fid == "" {
					return
				}
				if _, dup := seenFID[fid]; dup {
					return
				}
				seenFID[fid] = struct{}{}
				w, h := g.getMediaDims(fid)
				if w <= 0 || h <= 0 {
					w, h = 512, 512
				}
				if createdAt.IsZero() {
					createdAt = u.CreatedAt
				}
				photo := g.buildPhotoForDC(g.idMap.FileID(fid), createdAt, w, h, 0, dcID)
				videoFID := ""
				var startTS float64
				var emojiMarkup string
				if pp, ok := metaByFID[fid]; ok {
					videoFID = pp.VideoFileID
					startTS = pp.VideoStartTS
					emojiMarkup = pp.VideoEmojiMarkup
				}
				if videoFID == "" {
					if mf, err := g.getMediaFileCached(r.ctx, fid); err == nil && mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
						videoFID = mf.FileID
					}
				}
				if vs := g.buildAvatarVideoSizes(r.ctx, videoFID, startTS, emojiMarkup); len(vs) > 0 {
					photo.SetVideoSizes(vs)
				}
				photos = append(photos, photo)
			}
			// Primary avatar first, then full historical multi-avatar gallery from store.ListUserProfilePhotos
			if u.AvatarURL != "" {
				appendAvatarByURL(u.AvatarURL, u.CreatedAt)
			}
			for _, pp := range history {
				appendAvatarByURL(pp.URL, pp.CreatedAt)
			}
			if req.Offset > 0 {
				if req.Offset >= len(photos) {
					photos = nil
				} else {
					photos = photos[req.Offset:]
				}
			}
			if req.Limit > 0 && req.Limit < len(photos) {
				photos = photos[:req.Limit]
			}
		}
		return &tg.PhotosPhotos{Photos: photos, Users: users}, true, nil

	case tg.ContactsGetContactsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetContactsRequest
		_ = req.Decode(r.buf)
		list, _ := g.store.ListContacts(r.ctx, me.UID)
		contacts := make([]tg.Contact, 0, len(list))
		users := make([]tg.UserClass, 0, len(list))
		for _, c := range list {
			u, err := g.store.GetUserByUID(r.ctx, c.UID)
			if err != nil || u == nil {
				continue
			}
			tu := g.mapUser(r.ctx, u, me.UID, true)
			contacts = append(contacts, tg.Contact{UserID: tu.ID, Mutual: true})
			users = append(users, tu)
		}
		return &tg.ContactsContacts{
			Contacts:   contacts,
			SavedCount: len(contacts),
			Users:      users,
		}, true, nil

	case tg.ContactsGetStatusesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetStatusesRequest
		_ = req.Decode(r.buf)
		list, _ := g.store.ListContacts(r.ctx, me.UID)
		allowPresence := g.isOnlinePresenceAllowedForViewer(r.ctx, me.UID)
		out := make([]tg.ContactStatus, 0, len(list))
		now := int(time.Now().Unix())
		for _, c := range list {
			u, err := g.store.GetUserByUID(r.ctx, c.UID)
			if err != nil || u == nil {
				continue
			}
			tgID := g.idMap.RegisterUser(u)
			var st tg.UserStatusClass
			if !allowPresence {
				st = &tg.UserStatusEmpty{}
			} else if g.isUserOnline(u.UID) {
				st = &tg.UserStatusOnline{Expires: now + 300}
			} else if u.LastSeenAt != nil && !u.LastSeenAt.IsZero() {
				st = &tg.UserStatusOffline{WasOnline: int(u.LastSeenAt.Unix())}
			} else {
				st = &tg.UserStatusRecently{}
			}
			out = append(out, tg.ContactStatus{
				UserID: tgID,
				Status: st,
			})
		}
		return &tg.ContactStatusVector{Elems: out}, true, nil

	case tg.ContactsGetTopPeersRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetTopPeersRequest
		_ = req.Decode(r.buf)
		return &tg.ContactsTopPeers{}, true, nil

	case tg.ContactsResolveUsernameRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsResolveUsernameRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		uname := strings.TrimPrefix(strings.TrimSpace(req.Username), "@")
		// S8: Virtual @gif inline bot so Telegram clients' built-in GIF search works natively!
		if strings.EqualFold(uname, "gif") {
			botUser := g.virtualGifBotUser()
			return &tg.ContactsResolvedPeer{
				Peer:  &tg.PeerUser{UserID: botUser.ID},
				Users: []tg.UserClass{botUser},
			}, true, nil
		}
		// Official Mini Apps synthetic bots (e.g. @xwl1287_app_bot)
		if app, ok := g.resolveMiniAppByUsername(r.ctx, me, uname); ok {
			botUser := g.buildMiniAppBotUser(*app)
			return &tg.ContactsResolvedPeer{
				Peer:  &tg.PeerUser{UserID: botUser.ID},
				Users: []tg.UserClass{botUser},
			}, true, nil
		}
		if u, err := g.store.GetUserByUsernameOrPhone(r.ctx, uname); err == nil && u != nil {
			settings, _ := g.store.GetSettings(r.ctx)
			allowStranger := settings.Features.AllowAddContact || (models.IsAdminRole(me.Role) && settings.AdminBypassFlags)
			if u.UID != me.UID && !allowStranger && !g.store.IsFriend(r.ctx, me.UID, u.UID) {
				return nil, true, tgerr.New(403, "USERNAME_SEARCH_DISABLED")
			}
			tu := g.mapUser(r.ctx, u, me.UID, false)
			return &tg.ContactsResolvedPeer{
				Peer:  &tg.PeerUser{UserID: tu.ID},
				Users: []tg.UserClass{tu},
			}, true, nil
		}
		if grp, err := g.store.GetGroupByPublicUsername(r.ctx, uname); err == nil && grp != nil {
			ch := g.mapChannel(r.ctx, grp, me.UID)
			return &tg.ContactsResolvedPeer{
				Peer:  &tg.PeerChannel{ChannelID: ch.ID},
				Chats: []tg.ChatClass{ch},
			}, true, nil
		}
		return nil, true, tgerr.New(400, "USERNAME_NOT_OCCUPIED")

	case tg.ContactsExportContactTokenRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsExportContactTokenRequest
		_ = req.Decode(r.buf)
		exp := time.Now().UTC().Add(15 * time.Minute).Unix()
		token := g.signContactToken(me.UID, exp)
		return &tg.ExportedContactToken{
			URL:     "https://t.me/contact/" + token,
			Expires: int(exp),
		}, true, nil

	case tg.ContactsImportContactTokenRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsImportContactTokenRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		targetUID, ok := g.verifyContactToken(req.Token)
		if !ok || targetUID == "" {
			return nil, true, tgerr.New(400, "IMPORT_TOKEN_INVALID")
		}
		targetUser, err := g.store.GetUserByUID(r.ctx, targetUID)
		if err != nil || targetUser == nil {
			return nil, true, tgerr.New(400, "IMPORT_TOKEN_INVALID")
		}
		settings, _ := g.store.GetSettings(r.ctx)
		allowStranger := settings.Features.AllowAddContact || (models.IsAdminRole(me.Role) && settings.AdminBypassFlags)
		if targetUser.UID != me.UID && !allowStranger && !g.store.IsFriend(r.ctx, me.UID, targetUser.UID) {
			return nil, true, tgerr.New(403, "CONTACT_ADD_DISABLED_BY_ADMIN")
		}
		return g.mapUser(r.ctx, targetUser, me.UID, targetUser.UID == me.UID), true, nil

	case tg.ContactsResolvePhoneRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsResolvePhoneRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rawPhone := strings.TrimSpace(req.Phone)
		cleanDigits := strings.Map(func(c rune) rune {
			if c >= '0' && c <= '9' {
				return c
			}
			return -1
		}, rawPhone)
		if cleanDigits == "" {
			return nil, true, tgerr.New(400, "PHONE_NOT_OCCUPIED")
		}
		candidates := []string{rawPhone, "+" + cleanDigits, cleanDigits}
		if strings.HasPrefix(cleanDigits, "86") && len(cleanDigits) > 10 {
			candidates = append(candidates, strings.TrimPrefix(cleanDigits, "86"))
		}
		var found *models.User
		for _, cand := range candidates {
			if cand == "" {
				continue
			}
			if u, err := g.store.GetUserByUsernameOrPhone(r.ctx, cand); err == nil && u != nil && u.Phone != "" {
				found = u
				break
			}
		}
		if found == nil {
			return nil, true, tgerr.New(400, "PHONE_NOT_OCCUPIED")
		}
		settings, _ := g.store.GetSettings(r.ctx)
		allowStranger := settings.Features.AllowAddContact || (models.IsAdminRole(me.Role) && settings.AdminBypassFlags)
		if found.UID != me.UID && !allowStranger && !g.store.IsFriend(r.ctx, me.UID, found.UID) {
			return nil, true, tgerr.New(403, "USERNAME_SEARCH_DISABLED")
		}
		tu := g.mapUser(r.ctx, found, me.UID, found.UID == me.UID)
		return &tg.ContactsResolvedPeer{
			Peer:  &tg.PeerUser{UserID: tu.ID},
			Users: []tg.UserClass{tu},
		}, true, nil

	case tg.ContactsSearchRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsSearchRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		q := strings.TrimSpace(req.Q)
		limit := req.Limit
		if limit <= 0 || limit > 50 {
			limit = 20
		}
		settings, _ := g.store.GetSettings(r.ctx)
		adminBypass := models.IsAdminRole(me.Role) && settings.AdminBypassFlags
		allowGlobalSearch := (settings.Features.AllowAddContact && settings.Features.AllowGlobalSearch) || adminBypass

		var myRes, globalRes []tg.PeerClass
		var users []tg.UserClass
		var chats []tg.ChatClass
		seenUsers := map[string]struct{}{}

		// Always search own contacts
		contacts, _ := g.store.ListContacts(r.ctx, me.UID)
		ql := strings.ToLower(q)
		for _, c := range contacts {
			if ql == "" || strings.Contains(strings.ToLower(c.Nickname), ql) || strings.Contains(strings.ToLower(c.Username), ql) {
				if u, err := g.store.GetUserByUID(r.ctx, c.UID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, true)
					myRes = append(myRes, &tg.PeerUser{UserID: tu.ID})
					users = append(users, tu)
					seenUsers[u.UID] = struct{}{}
				}
			}
		}
		// Always search joined groups
		groups, _ := g.store.ListGroupsForUser(r.ctx, me.UID)
		for i := range groups {
			if ql == "" || strings.Contains(strings.ToLower(groups[i].Name), ql) {
				ch := g.mapChannel(r.ctx, &groups[i], me.UID)
				myRes = append(myRes, &tg.PeerChannel{ChannelID: ch.ID})
				chats = append(chats, ch)
			}
		}
		// Global user search ONLY when allow_add_contact & allow_global_search are enabled or user is admin
		if allowGlobalSearch && q != "" {
			found, _ := g.store.ListUsers(r.ctx, q, limit)
			for i := range found {
				if found[i].UID == me.UID {
					continue
				}
				if _, dup := seenUsers[found[i].UID]; dup {
					continue
				}
				tu := g.mapUser(r.ctx, &found[i], me.UID, false)
				globalRes = append(globalRes, &tg.PeerUser{UserID: tu.ID})
				users = append(users, tu)
			}
		}
		return &tg.ContactsFound{
			MyResults: myRes,
			Results:   globalRes,
			Chats:     chats,
			Users:     users,
		}, true, nil

	case tg.ContactsImportContactsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsImportContactsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_add_contact") {
			return nil, true, tgerr.New(403, "CONTACT_ADD_DISABLED_BY_ADMIN")
		}
		var imported []tg.ImportedContact
		var users []tg.UserClass
		seenTarget := map[string]struct{}{}
		for _, c := range req.Contacts {
			// Support matching by phone, username (typed in phone or first/last name), or exact nickname
			cands := []string{
				strings.TrimSpace(c.Phone),
				strings.TrimPrefix(strings.TrimSpace(c.Phone), "+"),
				strings.TrimPrefix(strings.TrimSpace(c.Phone), "@"),
				strings.TrimPrefix(strings.TrimSpace(c.FirstName), "@"),
			}
			var target *models.User
			for _, cand := range cands {
				if cand == "" {
					continue
				}
				if u, err := g.store.GetUserByUsernameOrPhone(r.ctx, cand); err == nil && u != nil && u.UID != me.UID {
					target = u
					break
				}
				if u, err := g.store.GetUserByPhone(r.ctx, cand); err == nil && u != nil && u.UID != me.UID {
					target = u
					break
				}
			}
			if target == nil && strings.TrimSpace(c.Phone) != "" {
				// Strip non-alphanumeric separators (e.g. "+86 138-0000-0000" or "@alice") and try again
				cleaned := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(strings.TrimSpace(c.Phone))
				if u, err := g.store.GetUserByUsernameOrPhone(r.ctx, strings.TrimPrefix(cleaned, "+")); err == nil && u != nil && u.UID != me.UID {
					target = u
				}
			}
			if target == nil || models.IsSystemUser(target.UID, target.Role) || target.Status != "active" || target.IsFrozen() {
				continue
			}
			remark := models.TruncateRunes(strings.TrimSpace(strings.TrimSpace(c.FirstName)+" "+strings.TrimSpace(c.LastName)), models.ContactRemarkMaxRunes)
			_ = g.store.AddFriend(r.ctx, me.UID, target.UID, remark)
			tu := g.mapUser(r.ctx, target, me.UID, true)
			imported = append(imported, tg.ImportedContact{
				UserID:   tu.ID,
				ClientID: c.ClientID,
			})
			if _, dup := seenTarget[target.UID]; !dup {
				seenTarget[target.UID] = struct{}{}
				users = append(users, tu)
				// Notify the newly added friend in real time so both sides see each other immediately
				g.pushUpdatesToUsers([]string{target.UID}, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
					meU := g.mapUser(sessCtx, me, target.UID, true)
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateUserName{UserID: meU.ID, FirstName: meU.FirstName}},
						Users:   []tg.UserClass{meU},
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				})
			}
		}
		return &tg.ContactsImportedContacts{
			Imported: imported,
			Users:    users,
		}, true, nil

	case tg.ContactsAddContactRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsAddContactRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var targetUID string
		switch iu := req.ID.(type) {
		case *tg.InputUser:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		case *tg.InputUserFromMessage:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		}
		if targetUID == "" || targetUID == me.UID {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		targetUser, uErr := g.store.GetUserByUID(r.ctx, targetUID)
		if uErr != nil || targetUser == nil || models.IsSystemUser(targetUser.UID, targetUser.Role) || targetUser.Status != "active" || targetUser.IsFrozen() {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		// Existing friends may always update their contact remark even when allow_add_contact=false!
		alreadyFriend := g.store.IsFriend(r.ctx, me.UID, targetUID)
		if !alreadyFriend && !models.IsAdminRole(me.Role) && !g.isFeatureAllowed(r.ctx, me, "allow_add_contact") {
			return nil, true, tgerr.New(403, "CONTACT_ADD_DISABLED_BY_ADMIN")
		}
		remark := models.TruncateRunes(strings.TrimSpace(strings.TrimSpace(req.FirstName)+" "+strings.TrimSpace(req.LastName)), models.ContactRemarkMaxRunes)
		_ = g.store.AddFriend(r.ctx, me.UID, targetUID, remark)
		if noteVal, hasNote := req.GetNote(); hasNote {
			note := models.TruncateRunes(noteVal.Text, models.ContactNoteMaxRunes)
			_ = g.store.UpdateContactNote(r.ctx, me.UID, targetUID, note)
		}
		u := targetUser
		var users []tg.UserClass
		var updList []tg.UpdateClass
		if u != nil {
			tu := g.mapUser(r.ctx, u, me.UID, true)
			users = append(users, tu)
			updList = append(updList, &tg.UpdateUser{UserID: tu.ID})
			g.pushUpdatesToUsers([]string{targetUID}, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
				meU := g.mapUser(sessCtx, me, targetUID, true)
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateUserName{UserID: meU.ID, FirstName: meU.FirstName}},
					Users:   []tg.UserClass{meU},
					Date:    int(time.Now().Unix()),
					Seq:     0,
				}
			})
		}
		return &tg.Updates{
			Updates: updList,
			Users:   users,
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ContactsUpdateContactNoteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsUpdateContactNoteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var targetUID string
		switch iu := req.ID.(type) {
		case *tg.InputUser:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		case *tg.InputUserFromMessage:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		case *tg.InputUserSelf:
			targetUID = me.UID
		}
		if targetUID == "" {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		// Must work for admins even if allow_add_contact=false; regular users may update notes on existing contacts or when allow_add_contact is enabled.
		if !models.IsAdminRole(me.Role) && !g.store.IsFriend(r.ctx, me.UID, targetUID) && !g.isFeatureAllowed(r.ctx, me, "allow_add_contact") {
			return nil, true, tgerr.New(403, "CONTACT_ADD_DISABLED_BY_ADMIN")
		}
		note := models.TruncateRunes(req.Note.Text, models.ContactNoteMaxRunes)
		if err := g.store.UpdateContactNote(r.ctx, me.UID, targetUID, note); err != nil {
			return nil, true, tgerr.New(500, "CONTACT_NOTE_SAVE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.ContactsDeleteContactsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsDeleteContactsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		for _, in := range req.ID {
			if iu, ok := in.(*tg.InputUser); ok {
				if uid := g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID); uid != "" {
					_ = g.store.DeleteContact(r.ctx, me.UID, uid)
				}
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil

	case tg.ContactsGetBlockedRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetBlockedRequest
		_ = req.Decode(r.buf)
		list, _ := g.store.ListBlockedUsers(r.ctx, me.UID)
		blocked := make([]tg.PeerBlocked, 0, len(list))
		users := make([]tg.UserClass, 0, len(list))
		for i := range list {
			tu := g.mapUser(r.ctx, &list[i], me.UID, false)
			blocked = append(blocked, tg.PeerBlocked{PeerID: &tg.PeerUser{UserID: tu.ID}, Date: int(time.Now().Unix())})
			users = append(users, tu)
		}
		return &tg.ContactsBlocked{Blocked: blocked, Users: users}, true, nil

	case tg.ContactsBlockRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsBlockRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var targetTGID int64
		switch ip := req.ID.(type) {
		case *tg.InputPeerUser:
			targetTGID = ip.UserID
		case *tg.InputPeerUserFromMessage:
			targetTGID = ip.UserID
		}
		if targetTGID > 0 {
			if uid := g.idMap.ResolveUserUID(r.ctx, g.store, targetTGID); uid != "" {
				_ = g.store.BlockUser(r.ctx, me.UID, uid)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.ContactsUnblockRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsUnblockRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		var targetTGID int64
		switch ip := req.ID.(type) {
		case *tg.InputPeerUser:
			targetTGID = ip.UserID
		case *tg.InputPeerUserFromMessage:
			targetTGID = ip.UserID
		}
		if targetTGID > 0 {
			if uid := g.idMap.ResolveUserUID(r.ctx, g.store, targetTGID); uid != "" {
				_ = g.store.UnblockUser(r.ctx, me.UID, uid)
			}
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

func (g *Gateway) broadcastProfileUpdate(ctx context.Context, u *models.User) {
	if u == nil {
		return
	}
	uCopy := *u
	uCopy.PasswordHash = ""
	payload, _ := json.Marshal(map[string]any{"user": uCopy})
	seen := map[string]struct{}{u.UID: {}}
	targets := []string{u.UID}
	addTarget := func(uid string) {
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; !ok {
			seen[uid] = struct{}{}
			targets = append(targets, uid)
		}
	}
	if contacts, err := g.store.ListContacts(ctx, u.UID); err == nil {
		for _, c := range contacts {
			addTarget(c.UID)
		}
	}
	if groups, err := g.store.ListGroupsForUser(ctx, u.UID); err == nil {
		for _, grp := range groups {
			for _, mUID := range g.groupMemberUIDs(ctx, grp.GroupID, grp.MemberUIDs) {
				addTarget(mUID)
			}
		}
	}
	if g.hub != nil {
		g.hub.PushToUIDs(targets, wshub.Event{
			Type:      "user.updated",
			FromUID:   u.UID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	// Always push tg.UpdateUser across all MTProto sessions (contacts, co-members, and other own devices)
	// so iOS/Android/Desktop immediately refresh changed avatars & profile metadata.
	tgUserID := g.idMap.UserID(ctx, g.store, u.UID)
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers(targets, sessionKey{}, func(pctx context.Context, targetUID string) tg.UpdatesClass {
		tu := g.mapUser(pctx, &uCopy, targetUID, targetUID == u.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateUser{UserID: tgUserID}},
			Users:   []tg.UserClass{tu},
			Date:    now,
		}
	})
}

func (g *Gateway) broadcastChannelUpdate(ctx context.Context, grp *models.Group) {
	if grp == nil {
		return
	}
	targets := g.groupMemberUIDs(ctx, grp.GroupID, grp.MemberUIDs)
	if len(targets) == 0 {
		return
	}
	tgChanID := g.idMap.GroupID(ctx, g.store, grp.GroupID)
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers(targets, sessionKey{}, func(pctx context.Context, targetUID string) tg.UpdatesClass {
		ch := g.mapChannel(pctx, grp, targetUID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChanID}},
			Chats:   []tg.ChatClass{ch},
			Date:    now,
		}
	})
}

func (g *Gateway) contactTokenSecret() []byte {
	sec := strings.TrimSpace(g.cfg.JWTSecret)
	if sec == "" {
		sec = "fdb-contact-token-fallback"
	}
	return []byte("fdb-contact-token:" + sec)
}

func (g *Gateway) signContactToken(uid string, exp int64) string {
	body := fmt.Sprintf("%s|%d", uid, exp)
	mac := hmac.New(sha256.New, g.contactTokenSecret())
	_, _ = mac.Write([]byte(body))
	sig := mac.Sum(nil)[:16]
	raw := body + "|" + base64.RawURLEncoding.EncodeToString(sig)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func (g *Gateway) verifyContactToken(token string) (string, bool) {
	t := strings.TrimSpace(token)
	for _, pfx := range []string{
		"https://t.me/contact/", "http://t.me/contact/",
		"https://telegram.me/contact/", "tg://contact?token=",
	} {
		if strings.HasPrefix(t, pfx) {
			t = strings.TrimPrefix(t, pfx)
			break
		}
	}
	rawBytes, err := base64.RawURLEncoding.DecodeString(t)
	if err != nil {
		return "", false
	}
	parts := strings.Split(string(rawBytes), "|")
	if len(parts) != 3 {
		return "", false
	}
	uid := strings.TrimSpace(parts[0])
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || uid == "" || time.Now().UTC().Unix() > exp {
		return "", false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(gotSig) != 16 {
		return "", false
	}
	body := fmt.Sprintf("%s|%d", uid, exp)
	mac := hmac.New(sha256.New, g.contactTokenSecret())
	_, _ = mac.Write([]byte(body))
	wantSig := mac.Sum(nil)[:16]
	if !hmac.Equal(gotSig, wantSig) {
		return "", false
	}
	return uid, true
}

