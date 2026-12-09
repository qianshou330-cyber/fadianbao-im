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

func extractInviteSlug(link string) string {
	s := strings.TrimSpace(link)
	for _, prefix := range []string{"https://fdb.im/+", "http://fdb.im/+", "https://t.me/+", "http://t.me/+", "https://fadianbao.local/+", "+"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimPrefix(s, prefix)
			break
		}
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimPrefix(s, "+")
	return strings.TrimSpace(s)
}

func (g *Gateway) mapGroupInvite(ctx context.Context, inv *models.GroupInvite) *tg.ChatInviteExported {
	res := &tg.ChatInviteExported{
		Revoked:       inv.IsRevoked,
		Permanent:     inv.IsPermanent,
		RequestNeeded: inv.RequestNeeded,
		Link:          "https://fdb.im/+" + inv.Slug,
		AdminID:       g.idMap.UserID(ctx, g.store, inv.CreatorUID),
		Date:          int(inv.CreatedAt.Unix()),
	}
	if inv.UsageLimit > 0 {
		res.SetUsageLimit(inv.UsageLimit)
	}
	if inv.UsageCount > 0 {
		res.SetUsage(inv.UsageCount)
	}
	if inv.Title != "" {
		res.SetTitle(inv.Title)
	}
	if inv.ExpiresAt != nil {
		res.SetExpireDate(int(inv.ExpiresAt.Unix()))
	}
	return res
}

func (g *Gateway) mapChannelParticipant(ctx context.Context, grp *models.Group, memberUID string, me *models.User, tu *tg.User) tg.ChannelParticipantClass {
	if memberUID == grp.OwnerUID {
		return &tg.ChannelParticipantCreator{
			UserID: tu.ID,
			AdminRights: tg.ChatAdminRights{
				ChangeInfo:     true,
				PostMessages:   true,
				EditMessages:   true,
				DeleteMessages: true,
				BanUsers:       true,
				InviteUsers:    true,
				PinMessages:    true,
				AddAdmins:      true,
				ManageCall:     true,
			},
		}
	}
	if g.store.IsGroupAdminOrOwner(ctx, grp.GroupID, memberUID) {
		return &tg.ChannelParticipantAdmin{
			CanEdit:    me != nil && (grp.OwnerUID == me.UID || models.IsAdminRole(me.Role)),
			Self:       me != nil && memberUID == me.UID,
			UserID:     tu.ID,
			PromotedBy: g.idMap.UserID(ctx, g.store, grp.OwnerUID),
			Date:       int(grp.CreatedAt.Unix()),
			AdminRights: tg.ChatAdminRights{
				ChangeInfo:     true,
				PostMessages:   true,
				EditMessages:   true,
				DeleteMessages: true,
				BanUsers:       true,
				InviteUsers:    true,
				PinMessages:    true,
				ManageCall:     true,
			},
		}
	}
	return &tg.ChannelParticipant{UserID: tu.ID, Date: int(grp.CreatedAt.Unix())}
}

// handleGroupsRPC handles Group/Channel management, Invites, History Clear, Dialog Pin/Archive/Unread & Join RPCs.
func (g *Gateway) handleGroupsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.ChannelsGetChannelRecommendationsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetChannelRecommendationsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesChats{Chats: []tg.ChatClass{}}, true, nil

	case tg.ChannelsJoinChannelRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsJoinChannelRequest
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
		isMember := g.store.IsGroupMember(r.ctx, gid, me.UID)
		if !isMember {
			if strings.TrimSpace(grp.PublicUsername) == "" {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			if grp.JoinRequestRequired {
				_ = g.store.CreateGroupJoinRequest(r.ctx, &models.GroupJoinRequest{
					GroupID:   gid,
					UserUID:   me.UID,
					Status:    "pending",
					CreatedAt: time.Now(),
				})
				return nil, true, tgerr.New(400, "INVITE_REQUEST_SENT")
			}
			if err := g.store.AddGroupMembers(r.ctx, gid, []string{me.UID}); err != nil {
				return nil, true, tgerr.New(500, "CHANNEL_JOIN_FAILED")
			}
			if refreshed, err := g.store.GetGroup(r.ctx, gid); err == nil && refreshed != nil {
				grp = refreshed
			}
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

	case tg.ChannelsGetParticipantRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetParticipantRequest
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
		if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
		if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		if !g.store.IsGroupMember(r.ctx, gid, targetRP.TargetID) {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		allowViewMembers := g.isFeatureAllowed(r.ctx, me, "allow_view_group_members") || g.isGroupManager(r.ctx, grp, me)
		isTargetMgr := targetRP.TargetID == grp.OwnerUID || g.store.IsGroupAdminOrOwner(r.ctx, gid, targetRP.TargetID)
		if !allowViewMembers && targetRP.TargetID != me.UID && !isTargetMgr {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		u, err := g.store.GetUserByUID(r.ctx, targetRP.TargetID)
		if err != nil || u == nil {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		tu := g.mapUser(r.ctx, u, me.UID, false)
		return &tg.ChannelsChannelParticipant{
			Participant: g.mapChannelParticipant(r.ctx, grp, u.UID, me, tu),
			Chats:       []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
			Users:       []tg.UserClass{tu},
		}, true, nil

	case tg.MessagesCreateChatRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesCreateChatRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_create_group") {
			return nil, true, tgerr.New(403, "GROUP_CREATE_DISABLED")
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			return nil, true, tgerr.New(400, "CHAT_TITLE_EMPTY")
		}
		seen := map[string]struct{}{me.UID: {}}
		memberUIDs := []string{me.UID}
		users := []tg.UserClass{g.mapUser(r.ctx, me, me.UID, true)}
		for _, in := range req.Users {
			var uid string
			switch iu := in.(type) {
			case *tg.InputUser:
				uid = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
			case *tg.InputUserFromMessage:
				uid = g.idMap.ResolveUserUID(r.ctx, g.store, iu.UserID)
			case *tg.InputUserSelf:
				uid = me.UID
			}
			if uid == "" {
				continue
			}
			if _, dup := seen[uid]; dup {
				continue
			}
			if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
				seen[uid] = struct{}{}
				memberUIDs = append(memberUIDs, uid)
				users = append(users, g.mapUser(r.ctx, u, me.UID, false))
			}
		}
		grp := &models.Group{
			GroupID:     "g_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
			Name:        title,
			Kind:        models.GroupKindGroup,
			OwnerUID:    me.UID,
			MemberUIDs:  memberUIDs,
			MemberCount: len(memberUIDs),
			CreatedAt:   time.Now(),
		}
		if err := g.store.CreateGroup(r.ctx, grp); err != nil {
			return nil, true, tgerr.New(500, "GROUP_CREATE_FAILED")
		}
		if len(memberUIDs) > 1 {
			_ = g.store.AddGroupMembers(r.ctx, grp.GroupID, memberUIDs[1:])
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.MessagesInvitedUsers{
			Updates: &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
				Chats:   []tg.ChatClass{ch},
				Users:   users,
				Date:    int(time.Now().Unix()),
				Seq:     0,
			},
		}, true, nil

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

	case tg.MessagesEditChatDefaultBannedRightsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesEditChatDefaultBannedRightsRequest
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
		mutedAll := req.BannedRights.SendMessages
		updated, err := g.store.UpdateGroupSettings(r.ctx, grp.GroupID, nil, nil, nil, nil, nil, &mutedAll)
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
		if !g.isFeatureAllowed(r.ctx, me, "allow_multi_invites") {
			if existing, err := g.store.ListGroupInvites(r.ctx, grp.GroupID, false); err == nil {
				now := time.Now()
				activeCount := 0
				for _, e := range existing {
					if e.IsRevoked {
						continue
					}
					if e.ExpiresAt != nil && now.After(*e.ExpiresAt) {
						continue
					}
					activeCount++
				}
				if activeCount >= 1 {
					return nil, true, tgerr.New(403, "MULTI_INVITES_DISABLED_BY_ADMIN")
				}
			}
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
		return g.mapGroupInvite(r.ctx, inv), true, nil

	case tg.MessagesGetExportedChatInvitesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetExportedChatInvitesRequest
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
		list, _ := g.store.ListGroupInvites(r.ctx, grp.GroupID, req.Revoked)
		var out []tg.ExportedChatInviteClass
		userMap := map[int64]*tg.User{}
		for i := range list {
			if list[i].IsRevoked != req.Revoked {
				continue
			}
			out = append(out, g.mapGroupInvite(r.ctx, &list[i]))
			if list[i].CreatorUID != "" {
				if u, err := g.store.GetUserByUID(r.ctx, list[i].CreatorUID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
				}
			}
		}
		return &tg.MessagesExportedChatInvites{
			Count:   len(out),
			Invites: out,
			Users:   mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesEditExportedChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesEditExportedChatInviteRequest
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
		slug := extractInviteSlug(req.Link)
		var titlePtr *string
		if t, ok := req.GetTitle(); ok {
			trimmed := strings.TrimSpace(t)
			titlePtr = &trimmed
		}
		var limitPtr *int
		if ul, ok := req.GetUsageLimit(); ok {
			limitPtr = &ul
		}
		var expPtr *time.Time
		if ed, ok := req.GetExpireDate(); ok && ed > 0 {
			ts := time.Unix(int64(ed), 0)
			expPtr = &ts
		}
		var reqNeededPtr *bool
		if rn, ok := req.GetRequestNeeded(); ok {
			reqNeededPtr = &rn
		}
		var revokedPtr *bool
		if req.Revoked {
			rv := true
			revokedPtr = &rv
		}
		updated, err := g.store.UpdateGroupInvite(r.ctx, grp.GroupID, slug, titlePtr, limitPtr, expPtr, reqNeededPtr, revokedPtr)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(400, "INVITE_HASH_INVALID")
		}
		var users []tg.UserClass
		if u, err := g.store.GetUserByUID(r.ctx, updated.CreatorUID); err == nil && u != nil {
			users = append(users, g.mapUser(r.ctx, u, me.UID, false))
		}
		return &tg.MessagesExportedChatInvite{
			Invite: g.mapGroupInvite(r.ctx, updated),
			Users:  users,
		}, true, nil

	case tg.MessagesDeleteExportedChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteExportedChatInviteRequest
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
		slug := extractInviteSlug(req.Link)
		if err := g.store.DeleteGroupInvite(r.ctx, grp.GroupID, slug); err != nil {
			return nil, true, tgerr.New(400, "INVITE_HASH_INVALID")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesCheckChatInviteRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesCheckChatInviteRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		slug := extractInviteSlug(req.Hash)
		inv, err := g.store.GetGroupInviteBySlug(r.ctx, slug)
		if err != nil || inv == nil || inv.IsRevoked {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		grp, err := g.store.GetGroup(r.ctx, inv.GroupID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "INVITE_HASH_INVALID")
		}
		if g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) {
			return &tg.ChatInviteAlready{Chat: g.mapChannel(r.ctx, grp, me.UID)}, true, nil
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
		slug := extractInviteSlug(req.Hash)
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
		grp, err := g.store.GetGroup(r.ctx, inv.GroupID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.store.IsGroupMember(r.ctx, inv.GroupID, me.UID) {
			if inv.RequestNeeded || grp.JoinRequestRequired {
				_ = g.store.CreateGroupJoinRequest(r.ctx, &models.GroupJoinRequest{
					GroupID:    inv.GroupID,
					UserUID:    me.UID,
					InviteSlug: slug,
					Status:     "pending",
					CreatedAt:  time.Now(),
				})
				return nil, true, tgerr.New(400, "INVITE_REQUEST_SENT")
			}
			_ = g.store.AddGroupMembers(r.ctx, inv.GroupID, []string{me.UID})
			_ = g.store.RecordGroupInviteUse(r.ctx, slug, inv.GroupID, me.UID)
			if refreshed, err := g.store.GetGroup(r.ctx, inv.GroupID); err == nil && refreshed != nil {
				grp = refreshed
			}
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
		if !g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if rp.ChannelType == models.ChannelTypeGroup {
			grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
			if err != nil || grp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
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
		if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		if !g.isGroupManager(r.ctx, grp, me) {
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
			if rp, err := g.resolveInputPeer(r.ctx, me, idp.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsPinned = req.Pinned
				_ = g.store.UpsertChannelPref(r.ctx, pref)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesMarkDialogUnreadRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesMarkDialogUnreadRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if idp, ok := req.Peer.(*tg.InputDialogPeer); ok {
			if rp, err := g.resolveInputPeer(r.ctx, me, idp.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.MarkedUnread = req.Unread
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
			if rp, err := g.resolveInputPeer(r.ctx, me, fp.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsArchived = fp.FolderID == 1
				_ = g.store.UpsertChannelPref(r.ctx, pref)
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix()), Seq: 0}, true, nil
	}
	return nil, false, nil
}
