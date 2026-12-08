package mtproto

import (
	"context"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func (g *Gateway) loadChannelPref(ctx context.Context, userUID, channelID string, channelType uint8) models.ChannelPref {
	pref := models.ChannelPref{
		UserUID:     userUID,
		ChannelID:   channelID,
		ChannelType: channelType,
	}
	if prefs, err := g.store.ListChannelPrefs(ctx, userUID); err == nil {
		for _, p := range prefs {
			if p.ChannelID == channelID && p.ChannelType == channelType {
				return p
			}
		}
	}
	return pref
}

func (g *Gateway) isGroupManager(ctx context.Context, grp *models.Group, me *models.User) bool {
	if grp == nil || me == nil {
		return false
	}
	if grp.OwnerUID == me.UID || models.IsAdminRole(me.Role) {
		return true
	}
	return g.store.IsGroupAdminOrOwner(ctx, grp.GroupID, me.UID)
}

// handleGroupsRPC handles the 12 core Group/Channel management RPCs plus dialog pin/archive actions.
func (g *Gateway) handleGroupsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.ChannelsEditTitleRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsEditTitleRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			return nil, true, tgerr.New(400, "CHAT_TITLE_EMPTY")
		}
		updated, err := g.store.UpdateGroupSettings(r.ctx, gid, &title, nil, nil, nil, nil, nil)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "CHAT_EDIT_FAILED")
		}
		ch := g.mapChannel(r.ctx, updated, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesEditChatAboutRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesEditChatAboutRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		about := strings.TrimSpace(req.About)
		if _, err := g.store.UpdateGroupSettings(r.ctx, grp.GroupID, nil, &about, nil, nil, nil, nil); err != nil {
			return nil, true, tgerr.New(500, "CHAT_ABOUT_FAILED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.ChannelsEditPhotoRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsEditPhotoRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		avatarURL := ""
		switch ph := req.Photo.(type) {
		case *tg.InputChatUploadedPhoto:
			if ph.File != nil {
				mf, _, _, err := g.commitInputFile(r.ctx, me.UID, ph.File, "image", "image/jpeg")
				if err != nil {
					return nil, true, tgerr.New(400, "PHOTO_INVALID")
				}
				_ = g.idMap.FileID(mf.FileID)
				avatarURL = "/api/v1/media/" + mf.FileID
			}
		case *tg.InputChatPhotoEmpty:
			avatarURL = ""
		}
		updated, err := g.store.UpdateGroupExtra(r.ctx, gid, &avatarURL, nil, nil)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "CHAT_PHOTO_FAILED")
		}
		ch := g.mapChannel(r.ctx, updated, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ChannelsEditBannedRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsEditBannedRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
		if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		if targetRP.TargetID == grp.OwnerUID {
			return nil, true, tgerr.New(403, "USER_CREATOR")
		}
		if req.BannedRights.ViewMessages {
			// Kick / ban from group
			_ = g.store.RemoveGroupMember(r.ctx, gid, targetRP.TargetID)
		} else {
			// Mute or unmute in group
			muted := req.BannedRights.SendMessages
			_ = g.store.UpdateGroupMember(r.ctx, gid, targetRP.TargetID, nil, &muted)
		}
		grpAfter, _ := g.store.GetGroup(r.ctx, gid)
		var chats []tg.ChatClass
		if grpAfter != nil {
			chats = append(chats, g.mapChannel(r.ctx, grpAfter, me.UID))
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Chats:   chats,
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ChannelsEditAdminRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsEditAdminRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if grp.OwnerUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		var targetUID string
		switch iu := req.UserID.(type) {
		case *tg.InputUser:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		case *tg.InputUserFromMessage:
			targetUID = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
		}
		if targetUID == "" {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		ar := req.AdminRights
		hasAny := ar.ChangeInfo || ar.PostMessages || ar.EditMessages || ar.DeleteMessages ||
			ar.BanUsers || ar.InviteUsers || ar.PinMessages || ar.AddAdmins || ar.ManageCall
		role := "member"
		if hasAny {
			role = "admin"
		}
		rights := map[string]bool{
			"change_info":     ar.ChangeInfo,
			"delete_messages": ar.DeleteMessages,
			"ban_users":       ar.BanUsers,
			"invite_users":    ar.InviteUsers,
			"pin_messages":    ar.PinMessages,
			"add_admins":      ar.AddAdmins,
		}
		if err := g.store.SetGroupAdmin(r.ctx, gid, targetUID, me.UID, role, rights, strings.TrimSpace(req.Rank)); err != nil {
			return nil, true, tgerr.New(500, "ADMIN_EDIT_FAILED")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ChannelsLeaveChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsLeaveChannelRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		if gid == "" {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		_ = g.store.RemoveGroupMember(r.ctx, gid, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ChannelsDeleteChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsDeleteChannelRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if grp.OwnerUID != me.UID && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if err := g.store.DeleteGroup(r.ctx, gid); err != nil {
			return nil, true, tgerr.New(500, "CHANNEL_DELETE_FAILED")
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesExportChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesExportChatInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_invite_link") {
			return nil, true, tgerr.New(403, "INVITE_LINK_DISABLED_BY_ADMIN")
		}
		slug := "inv_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		inv := &models.GroupInvite{
			Slug:          slug,
			GroupID:       grp.GroupID,
			CreatorUID:    me.UID,
			Title:         strings.TrimSpace(req.Title),
			UsageLimit:    req.UsageLimit,
			RequestNeeded: req.RequestNeeded,
			IsPermanent:   req.ExpireDate == 0 && req.UsageLimit == 0,
			CreatedAt:     time.Now(),
		}
		if req.ExpireDate > 0 {
			ts := time.Unix(int64(req.ExpireDate), 0)
			inv.ExpiresAt = &ts
		}
		if err := g.store.CreateGroupInvite(r.ctx, inv); err != nil {
			return nil, true, tgerr.New(500, "INVITE_CREATE_FAILED")
		}
		res := &tg.ChatInviteExported{
			Link:          "https://fdb.im/+" + slug,
			AdminID:       g.idMap.RegisterUser(me),
			Date:          int(inv.CreatedAt.Unix()),
			Permanent:     inv.IsPermanent,
			RequestNeeded: inv.RequestNeeded,
		}
		if inv.UsageLimit > 0 {
			res.SetUsageLimit(inv.UsageLimit)
		}
		if inv.Title != "" {
			res.SetTitle(inv.Title)
		}
		if inv.ExpiresAt != nil {
			res.SetExpireDate(int(inv.ExpiresAt.Unix()))
		}
		return res, true, nil

	case tg.MessagesCheckChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesCheckChatInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := strings.TrimPrefix(strings.TrimSpace(req.Hash), "+")
		inv, err := g.store.GetGroupInviteBySlug(r.ctx, slug)
		if err != nil || inv == nil || inv.IsRevoked {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		grp, err := g.store.GetGroup(r.ctx, inv.GroupID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "INVITE_HASH_INVALID")
		}
		for _, m := range grp.MemberUIDs {
			if m == me.UID {
				return &tg.ChatInviteAlready{Chat: g.mapChannel(r.ctx, grp, me.UID)}, true, nil
			}
		}
		cnt := grp.MemberCount
		if len(grp.MemberUIDs) > cnt {
			cnt = len(grp.MemberUIDs)
		}
		ci := &tg.ChatInvite{
			Channel:           true,
			Megagroup:         grp.Kind != "channel",
			Broadcast:         grp.Kind == "channel",
			RequestNeeded:     inv.RequestNeeded,
			Title:             grp.Name,
			Photo:             &tg.PhotoEmpty{ID: 0},
			ParticipantsCount: cnt,
		}
		if grp.Description != "" {
			ci.SetAbout(grp.Description)
		}
		return ci, true, nil

	case tg.MessagesImportChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesImportChatInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := strings.TrimPrefix(strings.TrimSpace(req.Hash), "+")
		inv, err := g.store.GetGroupInviteBySlug(r.ctx, slug)
		if err != nil || inv == nil || inv.IsRevoked {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		if inv.UsageLimit > 0 && inv.UsageCount >= inv.UsageLimit {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		_ = g.store.AddGroupMembers(r.ctx, inv.GroupID, []string{me.UID})
		_ = g.store.RecordGroupInviteUse(r.ctx, slug, inv.GroupID, me.UID)
		grp, err := g.store.GetGroup(r.ctx, inv.GroupID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.MessagesChatInviteJoinResultOk{
			Updates: &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
				Chats:   []tg.ChatClass{ch},
				Date:    int(time.Now().Unix()),
				Seq:     0,
			},
		}, true, nil

	case tg.MessagesToggleNoForwardsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesToggleNoForwardsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
			if err != nil || grp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			enabled := req.Enabled
			updated, _ := g.store.UpdateGroupExtra(r.ctx, grp.GroupID, nil, nil, &enabled)
			var chats []tg.ChatClass
			if updated != nil {
				chats = append(chats, g.mapChannel(r.ctx, updated, me.UID))
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, grp.GroupID)}},
				Chats:   chats,
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}, true, nil
		}
		pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
		pref.ProtectContent = req.Enabled
		_ = g.store.UpsertChannelPref(r.ctx, pref)
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil

	case tg.MessagesDeleteHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_clear_history") {
			return nil, true, tgerr.New(403, "HISTORY_CLEAR_DISABLED_BY_ADMIN")
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		_ = g.store.ClearChannelHistory(r.ctx, rp.ChannelKey, rp.ChannelType)
		return &tg.MessagesAffectedHistory{
			Pts:      g.nextUserPts(me.UID),
			PtsCount: 1,
			Offset:   0,
		}, true, nil

	case tg.ChannelsDeleteHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsDeleteHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_clear_history") {
			return nil, true, tgerr.New(403, "HISTORY_CLEAR_DISABLED_BY_ADMIN")
		}
		ic, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		gid := g.idMap.ResolveGroupID(r.ctx, g.store, ic.ChannelID)
		grp, err := g.store.GetGroup(r.ctx, gid)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if req.ForEveryone && !g.isGroupManager(r.ctx, grp, me) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		_ = g.store.ClearChannelHistory(r.ctx, gid, models.ChannelTypeGroup)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesToggleDialogPinRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesToggleDialogPinRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if idp, ok := req.Peer.(*tg.InputDialogPeer); ok {
			if rp, err := g.resolveInputPeer(r.ctx, me, idp.Peer); err == nil {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsPinned = req.Pinned
				_ = g.store.UpsertChannelPref(r.ctx, pref)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.FoldersEditPeerFoldersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.FoldersEditPeerFoldersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		for _, fp := range req.FolderPeers {
			if rp, err := g.resolveInputPeer(r.ctx, me, fp.Peer); err == nil {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsArchived = fp.FolderID == 1
				_ = g.store.UpsertChannelPref(r.ctx, pref)
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil
	}
	return nil, false, nil
}
