package mtproto

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type storedBannedRights struct {
	ViewMessages    bool `json:"view_messages,omitempty"`
	SendMessages    bool `json:"send_messages,omitempty"`
	SendMedia       bool `json:"send_media,omitempty"`
	SendStickers    bool `json:"send_stickers,omitempty"`
	SendGifs        bool `json:"send_gifs,omitempty"`
	SendGames       bool `json:"send_games,omitempty"`
	SendInline      bool `json:"send_inline,omitempty"`
	EmbedLinks      bool `json:"embed_links,omitempty"`
	SendPolls       bool `json:"send_polls,omitempty"`
	ChangeInfo      bool `json:"change_info,omitempty"`
	InviteUsers     bool `json:"invite_users,omitempty"`
	PinMessages     bool `json:"pin_messages,omitempty"`
	ManageTopics    bool `json:"manage_topics,omitempty"`
	SendPhotos      bool `json:"send_photos,omitempty"`
	SendVideos      bool `json:"send_videos,omitempty"`
	SendRoundvideos bool `json:"send_roundvideos,omitempty"`
	SendAudios      bool `json:"send_audios,omitempty"`
	SendVoices      bool `json:"send_voices,omitempty"`
	SendDocs        bool `json:"send_docs,omitempty"`
	SendPlain       bool `json:"send_plain,omitempty"`
	EditRank        bool `json:"edit_rank,omitempty"`
	UntilDate       int  `json:"until_date,omitempty"`
}

func encodeChatBannedRights(br tg.ChatBannedRights) (string, *time.Time) {
	s := storedBannedRights{
		ViewMessages:    br.ViewMessages,
		SendMessages:    br.SendMessages,
		SendMedia:       br.SendMedia,
		SendStickers:    br.SendStickers,
		SendGifs:        br.SendGifs,
		SendGames:       br.SendGames,
		SendInline:      br.SendInline,
		EmbedLinks:      br.EmbedLinks,
		SendPolls:       br.SendPolls,
		ChangeInfo:      br.ChangeInfo,
		InviteUsers:     br.InviteUsers,
		PinMessages:     br.PinMessages,
		ManageTopics:    br.ManageTopics,
		SendPhotos:      br.SendPhotos,
		SendVideos:      br.SendVideos,
		SendRoundvideos: br.SendRoundvideos,
		SendAudios:      br.SendAudios,
		SendVoices:      br.SendVoices,
		SendDocs:        br.SendDocs,
		SendPlain:       br.SendPlain,
		EditRank:        br.EditRank,
		UntilDate:       br.UntilDate,
	}
	hasAny := s.ViewMessages || s.SendMessages || s.SendMedia || s.SendStickers ||
		s.SendGifs || s.SendGames || s.SendInline || s.EmbedLinks || s.SendPolls ||
		s.ChangeInfo || s.InviteUsers || s.PinMessages || s.ManageTopics ||
		s.SendPhotos || s.SendVideos || s.SendRoundvideos || s.SendAudios ||
		s.SendVoices || s.SendDocs || s.SendPlain || s.EditRank
	if !hasAny {
		return "", nil
	}
	raw, _ := json.Marshal(s)
	var until *time.Time
	if br.UntilDate > 0 && br.UntilDate < 2147483600 {
		t := time.Unix(int64(br.UntilDate), 0)
		until = &t
	}
	return string(raw), until
}

func decodeChatBannedRights(raw string, isMuted bool, until *time.Time) (tg.ChatBannedRights, bool) {
	now := time.Now()
	if until != nil && !until.After(now) {
		return tg.ChatBannedRights{}, false
	}
	var s storedBannedRights
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &s)
		if s.UntilDate > 0 && s.UntilDate < 2147483600 && time.Unix(int64(s.UntilDate), 0).Before(now) {
			return tg.ChatBannedRights{}, false
		}
	}
	if isMuted || s.SendMessages {
		s.SendMessages = true
		s.SendPlain = true
		s.SendMedia = true
		s.SendPhotos = true
		s.SendVideos = true
		s.SendRoundvideos = true
		s.SendAudios = true
		s.SendVoices = true
		s.SendDocs = true
		s.SendStickers = true
		s.SendGifs = true
		s.SendPolls = true
	}
	hasAny := s.ViewMessages || s.SendMessages || s.SendMedia || s.SendStickers ||
		s.SendGifs || s.SendGames || s.SendInline || s.EmbedLinks || s.SendPolls ||
		s.ChangeInfo || s.InviteUsers || s.PinMessages || s.ManageTopics ||
		s.SendPhotos || s.SendVideos || s.SendRoundvideos || s.SendAudios ||
		s.SendVoices || s.SendDocs || s.SendPlain || s.EditRank
	if !hasAny {
		return tg.ChatBannedRights{}, false
	}
	untilDate := s.UntilDate
	if until != nil {
		untilDate = int(until.Unix())
	} else if untilDate == 0 {
		untilDate = 2147483647
	}
	return tg.ChatBannedRights{
		ViewMessages:    s.ViewMessages,
		SendMessages:    s.SendMessages,
		SendMedia:       s.SendMedia,
		SendStickers:    s.SendStickers,
		SendGifs:        s.SendGifs,
		SendGames:       s.SendGames,
		SendInline:      s.SendInline,
		EmbedLinks:      s.EmbedLinks,
		SendPolls:       s.SendPolls,
		ChangeInfo:      s.ChangeInfo,
		InviteUsers:     s.InviteUsers,
		PinMessages:     s.PinMessages,
		ManageTopics:    s.ManageTopics,
		SendPhotos:      s.SendPhotos,
		SendVideos:      s.SendVideos,
		SendRoundvideos: s.SendRoundvideos,
		SendAudios:      s.SendAudios,
		SendVoices:      s.SendVoices,
		SendDocs:        s.SendDocs,
		SendPlain:       s.SendPlain,
		EditRank:        s.EditRank,
		UntilDate:       untilDate,
	}, true
}

func (g *Gateway) loadChannelPref(ctx context.Context, userUID, channelID string, channelType uint8) models.ChannelPref {
	pref := models.ChannelPref{
		UserUID:     userUID,
		ChannelID:   channelID,
		ChannelType: channelType,
	}
	if g.store == nil || userUID == "" || channelID == "" {
		return pref
	}
	if p, found, err := g.store.GetChannelPref(ctx, userUID, channelID, channelType); err == nil && found {
		return p
	}
	return pref
}

func (g *Gateway) isGroupManager(ctx context.Context, grp *models.Group, me *models.User) bool {
	if grp == nil || me == nil {
		return false
	}
	if models.IsAdminRole(me.Role) {
		return true
	}
	if g.store != nil && g.store.IsGroupBanned(ctx, grp.GroupID, me.UID) {
		return false
	}
	if grp.IsActiveOwner(me.UID) {
		return true
	}
	if g.store == nil {
		return false
	}
	return g.store.IsGroupAdminOrOwner(ctx, grp.GroupID, me.UID)
}

// hasGroupAdminRight enforces granular Telegram ChatAdminRights for group admins while granting
// full authority to the group owner and system admins (and preserving safe default rights for legacy
// admins whose AdminRights map is empty, strictly excluding add_admins and anonymous).
func (g *Gateway) hasGroupAdminRight(ctx context.Context, grp *models.Group, me *models.User, right string) bool {
	if grp == nil || me == nil {
		return false
	}
	if models.IsAdminRole(me.Role) {
		return true
	}
	if g.store != nil && g.store.IsGroupBanned(ctx, grp.GroupID, me.UID) {
		return false
	}
	if grp.IsActiveOwner(me.UID) {
		return true
	}
	if g.store == nil {
		return false
	}
	info, err := g.store.GetGroupMemberInfo(ctx, grp.GroupID, me.UID)
	if err != nil || info == nil {
		return false
	}
	if info.Role == "owner" {
		return true
	}
	if info.Role != "admin" {
		return false
	}
	if len(info.AdminRights) == 0 {
		// Round 25 (R25-SRV-01): Align with REST security_v404.go — legacy empty AdminRights
		// MUST NEVER grant add_admins (privilege escalation) or anonymous rights!
		return right != "add_admins" && right != "anonymous"
	}
	if right == "" {
		return true
	}
	return info.AdminRights[right]
}

func extractInviteSlug(link string) string {
	return extractInviteSlugWithDomain(link, "")
}

func extractInviteSlugWithDomain(link, domain string) string {
	s := strings.TrimSpace(link)
	prefixes := []string{
		"https://aiwl2027.com/join/", "http://aiwl2027.com/join/",
		"https://aiwl2027.com/+", "http://aiwl2027.com/+",
		"https://fdb.im/+", "http://fdb.im/+",
		"https://t.me/+", "http://t.me/+",
	}
	if d := strings.TrimSpace(domain); d != "" {
		prefixes = append([]string{
			"https://" + d + "/join/", "http://" + d + "/join/",
			"https://" + d + "/+", "http://" + d + "/+",
		}, prefixes...)
	}
	prefixes = append(prefixes, "+")
	for _, prefix := range prefixes {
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
		Link:          "https://" + g.cfg.LinkDomain() + "/join/" + inv.Slug,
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

func adminRightsFromMap(rights map[string]bool, isCreator bool, allowGroupCall bool) tg.ChatAdminRights {
	if isCreator {
		return tg.ChatAdminRights{
			ChangeInfo:            true,
			PostMessages:          true,
			EditMessages:          true,
			DeleteMessages:        true,
			BanUsers:              true,
			InviteUsers:           true,
			PinMessages:           true,
			AddAdmins:             true,
			ManageCall:            allowGroupCall,
			Other:                 true,
			ManageTopics:          true,
			ManageRanks:           true,
			ManageWelcomeMessages: true,
		}
	}
	if len(rights) == 0 {
		return tg.ChatAdminRights{
			ChangeInfo:            true,
			PostMessages:          true,
			EditMessages:          true,
			DeleteMessages:        true,
			BanUsers:              true,
			InviteUsers:           true,
			PinMessages:           true,
			ManageCall:            allowGroupCall,
			ManageRanks:           true,
			ManageWelcomeMessages: true,
		}
	}
	return tg.ChatAdminRights{
		ChangeInfo:            rights["change_info"],
		PostMessages:          rights["post_messages"],
		EditMessages:          rights["edit_messages"],
		DeleteMessages:        rights["delete_messages"],
		BanUsers:              rights["ban_users"],
		InviteUsers:           rights["invite_users"],
		PinMessages:           rights["pin_messages"],
		AddAdmins:             rights["add_admins"],
		Anonymous:             rights["anonymous"],
		ManageCall:            allowGroupCall && rights["manage_call"],
		Other:                 rights["other"],
		ManageTopics:          rights["manage_topics"],
		ManageRanks:           rights["manage_ranks"] || rights["change_info"],
		ManageWelcomeMessages: rights["manage_welcome_messages"] || rights["change_info"],
	}
}

func (g *Gateway) mapChannelParticipant(ctx context.Context, grp *models.Group, memberUID string, me *models.User, tu *tg.User) tg.ChannelParticipantClass {
	info, _ := g.store.GetGroupMemberInfo(ctx, grp.GroupID, memberUID)
	allowGroupCall := g.isFeatureAllowed(ctx, me, "allow_group_call")
	allowMemberTags := g.isFeatureAllowed(ctx, me, "allow_member_tags")
	joinDate := int(grp.CreatedAt.Unix())
	if info != nil && !info.JoinedAt.IsZero() {
		joinDate = int(info.JoinedAt.Unix())
	}
	if grp.IsActiveOwner(memberUID) {
		creator := &tg.ChannelParticipantCreator{
			UserID:      tu.ID,
			AdminRights: adminRightsFromMap(nil, true, allowGroupCall),
		}
		if allowMemberTags && info != nil && strings.TrimSpace(info.CustomTitle) != "" {
			creator.SetRank(strings.TrimSpace(info.CustomTitle))
		}
		return creator
	}
	isAdmin := (info != nil && info.Role == "admin") || g.store.IsGroupAdminOrOwner(ctx, grp.GroupID, memberUID)
	if isAdmin {
		promotedByUID := grp.OwnerUID
		var rightsMap map[string]bool
		var customTitle string
		if info != nil {
			if info.PromotedBy != "" {
				promotedByUID = info.PromotedBy
			}
			rightsMap = info.AdminRights
			customTitle = strings.TrimSpace(info.CustomTitle)
		}
		adm := &tg.ChannelParticipantAdmin{
			CanEdit:     me != nil && (grp.IsActiveOwner(me.UID) || models.IsAdminRole(me.Role)),
			Self:        me != nil && memberUID == me.UID,
			UserID:      tu.ID,
			PromotedBy:  g.idMap.UserID(ctx, g.store, promotedByUID),
			Date:        joinDate,
			AdminRights: adminRightsFromMap(rightsMap, false, allowGroupCall),
		}
		if allowMemberTags && customTitle != "" {
			adm.SetRank(customTitle)
		}
		return adm
	}
	if info != nil {
		if br, restricted := decodeChatBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); restricted {
			banned := &tg.ChannelParticipantBanned{
				Left:         false,
				Peer:         &tg.PeerUser{UserID: tu.ID},
				KickedBy:     g.idMap.UserID(ctx, g.store, grp.OwnerUID),
				Date:         joinDate,
				BannedRights: br,
			}
			if allowMemberTags && strings.TrimSpace(info.CustomTitle) != "" {
				banned.SetRank(strings.TrimSpace(info.CustomTitle))
			}
			return banned
		}
	}
	p := &tg.ChannelParticipant{UserID: tu.ID, Date: joinDate}
	if allowMemberTags && info != nil && strings.TrimSpace(info.CustomTitle) != "" {
		p.SetRank(strings.TrimSpace(info.CustomTitle))
	}
	return p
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
			if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, gid, me.UID) {
				return nil, true, tgerr.New(403, "USER_BANNED_IN_CHANNEL")
			}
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
			if g.hub != nil {
				g.hub.JoinGroupOnline(me.UID, gid)
			}
			g.deliverWelcomeMessagesOnJoin(r.ctx, gid, me.UID)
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
		isMgr := g.isGroupManager(r.ctx, grp, me)
		allowViewMembers := isMgr || (!grp.ParticipantsHidden && g.isFeatureAllowed(r.ctx, me, "allow_view_group_members"))
		isTargetMgr := grp.IsActiveOwner(targetRP.TargetID) || g.store.IsGroupAdminOrOwner(r.ctx, gid, targetRP.TargetID)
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

	case tg.MessagesCreateChatRequestTypeID, 0x34a818: // Layer 236 & Android legacy messages.createChat#34a818
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var reqUsers []tg.InputUserClass
		var reqTitle string
		if id == 0x34a818 {
			// Android TLRPC.TL_messages_createChat#34a818: flags:# users:Vector<InputUser> title:string ttl_period:flags.0?int
			if err := r.buf.ConsumeID(0x34a818); err != nil {
				return nil, true, err
			}
			var flags bin.Fields
			if err := flags.Decode(r.buf); err != nil {
				return nil, true, err
			}
			n, vErr := r.buf.VectorHeader()
			if vErr != nil {
				return nil, true, vErr
			}
			if n < 0 || n > 200 {
				return nil, true, tgerr.New(400, "USERS_TOO_MUCH")
			}
			reqUsers = make([]tg.InputUserClass, 0, n)
			for i := 0; i < n; i++ {
				iu, uErr := tg.DecodeInputUser(r.buf)
				if uErr != nil {
					return nil, true, uErr
				}
				reqUsers = append(reqUsers, iu)
			}
			reqTitle, err = r.buf.String()
			if err != nil {
				return nil, true, err
			}
			if flags.Has(0) {
				if _, tErr := r.buf.Int(); tErr != nil {
					return nil, true, tErr
				}
			}
		} else {
			var req tg.MessagesCreateChatRequest
			if err := req.Decode(r.buf); err != nil {
				return nil, true, err
			}
			reqUsers = req.Users
			reqTitle = req.Title
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_create_group") {
			return nil, true, tgerr.New(403, "GROUP_CREATE_DISABLED")
		}
		title := strings.TrimSpace(reqTitle)
		if title == "" {
			return nil, true, tgerr.New(400, "CHAT_TITLE_EMPTY")
		}
		isAdmin := models.IsAdminRole(me.Role)
		seen := map[string]struct{}{me.UID: {}}
		memberUIDs := []string{me.UID}
		blockedCount := 0
		for _, in := range reqUsers {
			uid, _, hashErr := g.checkUserAccessHash(r.ctx, me, in)
			if hashErr != nil || uid == "" {
				return nil, true, tgerr.New(400, "USER_ID_INVALID")
			}
			if _, dup := seen[uid]; dup {
				continue
			}
			if !isAdmin && g.store.IsBlocked(r.ctx, uid, me.UID) {
				blockedCount++
				continue
			}
			if u, uErr := g.store.GetUserByUID(r.ctx, uid); uErr == nil && u != nil {
				seen[uid] = struct{}{}
				memberUIDs = append(memberUIDs, uid)
			}
		}
		if len(memberUIDs) == 1 && blockedCount > 0 {
			return nil, true, tgerr.New(403, "USER_IS_BLOCKED")
		}
		grp, svcMsg, chPts, users, fErr := g.finalizeGroupCreation(r.ctx, r.session.key(), me, models.GroupKindGroup, title, "", memberUIDs)
		if fErr != nil {
			return nil, true, fErr
		}
		ch := g.mapChannel(r.ctx, grp, me.UID)
		upds := []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}}
		if svcMsg != nil {
			upds = append(upds, &tg.UpdateNewChannelMessage{
				Message:  svcMsg,
				Pts:      chPts,
				PtsCount: 1,
			})
		}
		return &tg.MessagesInvitedUsers{
			Updates: &tg.Updates{
				Updates: upds,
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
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
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  me.UID,
			Action:    "change_title",
			PrevValue: grp.Name,
			NewValue:  title,
		})
		g.broadcastChannelUpdate(r.ctx, updated)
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		about := strings.TrimSpace(req.About)
		updated, err := g.store.UpdateGroupSettings(r.ctx, grp.GroupID, nil, &about, nil, nil, nil, nil)
		if err != nil {
			return nil, true, tgerr.New(500, "CHAT_ABOUT_FAILED")
		}
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   grp.GroupID,
			ActorUID:  me.UID,
			Action:    "change_about",
			PrevValue: grp.Description,
			NewValue:  about,
		})
		if updated != nil {
			g.broadcastChannelUpdate(r.ctx, updated)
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "ban_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		mutedAll := req.BannedRights.SendMessages || req.BannedRights.SendPlain
		brJSON, _ := encodeChatBannedRights(req.BannedRights)
		updated, err := g.store.UpdateGroupDefaultBannedRights(r.ctx, grp.GroupID, mutedAll, brJSON)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "CHAT_EDIT_FAILED")
		}
		defBR, hasDef := decodeChatBannedRights(updated.DefaultBannedRightsJSON, updated.IsMutedAll, nil)
		if !hasDef {
			defBR = tg.ChatBannedRights{ChangeInfo: true, PinMessages: true, UntilDate: 0}
		}
		now := int(time.Now().Unix())
		ch := g.mapChannel(r.ctx, updated, me.UID)
		memberUIDs := g.groupMemberUIDs(r.ctx, updated.GroupID, updated.MemberUIDs)
		g.emitGroupUpdatedHub(r.ctx, updated, memberUIDs, me.UID)
		g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, updated, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateChannel{ChannelID: vch.ID},
					&tg.UpdateChatDefaultBannedRights{
						Peer:                &tg.PeerChannel{ChannelID: vch.ID},
						DefaultBannedRights: defBR,
						Version:             now,
					},
				},
				Chats: []tg.ChatClass{vch},
				Date:  now,
				Seq:   0,
			}
		})
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateChannel{ChannelID: ch.ID},
				&tg.UpdateChatDefaultBannedRights{
					Peer:                &tg.PeerChannel{ChannelID: ch.ID},
					DefaultBannedRights: defBR,
					Version:             now,
				},
			},
			Chats: []tg.ChatClass{ch},
			Date:  now,
			Seq:   0,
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		avatarURL := ""
		videoFileID := ""
		photoFileID := ""
		var photoW, photoH int
		var photoSizeBytes int64
		var videoStartTS float64
		videoEmojiMarkup := ""
		isDeletePhoto := false
		switch ph := req.Photo.(type) {
		case *tg.InputChatUploadedPhoto:
			if vObj, ok := ph.GetVideo(); ok && vObj != nil {
				if !g.isFeatureAllowed(r.ctx, me, "allow_video_avatar") {
					return nil, true, tgerr.New(403, "VIDEO_AVATAR_DISABLED_BY_ADMIN")
				}
				vmf, vw, vh, err := g.commitInputFile(r.ctx, me.UID, vObj, "avatar", "video/mp4")
				if err != nil {
					return nil, true, tgerr.New(400, "VIDEO_FILE_INVALID")
				}
				if ts, ok := ph.GetVideoStartTs(); ok && ts > 0 {
					videoStartTS = ts
				}
				g.ensureNormalizedVideoAvatar(r.ctx, vmf, videoStartTS)
				_ = g.idMap.FileID(vmf.FileID)
				videoFileID = vmf.FileID
				photoFileID = vmf.FileID
				photoW, photoH = vw, vh
				if vmf.Width > 0 && vmf.Height > 0 {
					photoW, photoH = vmf.Width, vmf.Height
				}
				photoSizeBytes = vmf.SizeBytes
				if vmf.PosterKey != "" {
					avatarURL = "/api/v1/media/" + vmf.FileID + "/poster"
				} else {
					avatarURL = ""
				}
			}
			if fObj, ok := ph.GetFile(); ok && fObj != nil {
				mf, fw, fh, err := g.commitInputFile(r.ctx, me.UID, fObj, "avatar", "image/jpeg")
				if err != nil {
					return nil, true, tgerr.New(400, "PHOTO_INVALID")
				}
				_ = g.idMap.FileID(mf.FileID)
				avatarURL = "/api/v1/media/" + mf.FileID
				photoFileID = mf.FileID
				photoW, photoH = fw, fh
				if mf.Width > 0 && mf.Height > 0 {
					photoW, photoH = mf.Width, mf.Height
				}
				photoSizeBytes = mf.SizeBytes
			}
			if em, ok := ph.GetVideoEmojiMarkup(); ok && em != nil {
				videoEmojiMarkup = encodeVideoEmojiMarkupJSON(em)
			}
		case *tg.InputChatPhotoEmpty:
			avatarURL = ""
			isDeletePhoto = true
		}
		updated, err := g.store.UpdateGroupAvatarVideo(r.ctx, gid, avatarURL, videoFileID, videoStartTS, videoEmojiMarkup)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "CHAT_PHOTO_FAILED")
		}
		if ph, ok := req.Photo.(*tg.InputChatUploadedPhoto); ok {
			if vObj, okV := ph.GetVideo(); okV && vObj != nil {
				g.consumeDirectUploadMedia(me.UID, inputFileIDOf(vObj))
			}
			if fObj, okF := ph.GetFile(); okF && fObj != nil {
				g.consumeDirectUploadMedia(me.UID, inputFileIDOf(fObj))
			}
		}
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  me.UID,
			Action:    "change_photo",
			PrevValue: grp.AvatarURL,
			NewValue:  avatarURL,
		})

		// P0-AV-S4: Persist MessageActionChatEditPhoto / MessageActionChatDeletePhoto service message so
		// messages.search(InputMessagesFilterChatPhotos) and group avatar history galleries work natively!
		now := time.Now()
		svcMsgID := uuid.NewString()
		tgMsgID := g.idMap.MsgID(svcMsgID)
		svcAction := "chat_edit_photo"
		svcText := "更新了群头像"
		if updated.Kind == models.GroupKindChannel {
			svcText = "更新了频道头像"
		}
		if isDeletePhoto || (photoFileID == "" && avatarURL == "" && videoFileID == "") {
			svcAction = "chat_delete_photo"
			svcText = "删除了群头像"
			if updated.Kind == models.GroupKindChannel {
				svcText = "删除了频道头像"
			}
		}
		payloadMap := map[string]any{
			"type":           models.MsgTypeService,
			"message_id":     svcMsgID,
			"tg_msg_id":      tgMsgID,
			"from_uid":       me.UID,
			"from_name":      me.Nickname,
			"from_username":  me.Username,
			"service_action": svcAction,
			"text":           svcText,
			"sent_at":        now.UTC().Format(time.RFC3339),
		}
		if svcAction == "chat_edit_photo" {
			if photoFileID != "" {
				payloadMap["file_id"] = photoFileID
			}
			if avatarURL != "" {
				payloadMap["avatar_url"] = avatarURL
			}
			if videoFileID != "" {
				payloadMap["video_file_id"] = videoFileID
				payloadMap["is_video"] = true
			}
			if videoStartTS > 0 {
				payloadMap["video_start_ts"] = videoStartTS
			}
			if videoEmojiMarkup != "" {
				payloadMap["video_emoji_markup"] = videoEmojiMarkup
			}
			if photoW > 0 {
				payloadMap["width"] = photoW
			}
			if photoH > 0 {
				payloadMap["height"] = photoH
			}
			if photoSizeBytes > 0 {
				payloadMap["size_bytes"] = photoSizeBytes
			}
		}
		payloadBytes, _ := json.Marshal(payloadMap)
		audit := &models.AuditMessage{
			MessageID:   svcMsgID,
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			FromUID:     me.UID,
			MsgType:     models.MsgTypeService,
			PayloadJSON: string(payloadBytes),
			TGMsgID:     tgMsgID,
			CreatedAt:   now,
		}
		_ = g.store.SaveAuditMessage(r.ctx, audit)
		chPts := g.logChannelPtsMessage(r.ctx, gid, "new_message", audit)
		g.markOriginSession(svcMsgID, r.session.key(), chPts)

		memberUIDs := g.groupMemberUIDs(r.ctx, updated.GroupID, updated.MemberUIDs)
		g.emitGroupUpdatedHub(r.ctx, updated, memberUIDs, me.UID)
		g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			vch := g.mapChannel(sessCtx, updated, viewerUID)
			svcMsg, svcUsers, _ := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateChannel{ChannelID: vch.ID},
					&tg.UpdateNewChannelMessage{
						Message:  svcMsg,
						Pts:      chPts,
						PtsCount: 1,
					},
				},
				Users: svcUsers,
				Chats: []tg.ChatClass{vch},
				Date:  int(now.Unix()),
				Seq:   0,
			}
		})
		ch := g.mapChannel(r.ctx, updated, me.UID)
		callerSvcMsg, callerUsers, _ := g.mapAuditMessageClass(r.ctx, audit, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateChannel{ChannelID: ch.ID},
				&tg.UpdateNewChannelMessage{
					Message:  callerSvcMsg,
					Pts:      chPts,
					PtsCount: 1,
				},
			},
			Users: callerUsers,
			Chats: []tg.ChatClass{ch},
			Date:  int(now.Unix()),
			Seq:   0,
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "ban_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		targetRP, err := g.resolveInputPeer(r.ctx, me, req.Participant)
		if err != nil || targetRP.ChannelType != models.ChannelTypePerson {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		if grp.IsActiveOwner(targetRP.TargetID) {
			return nil, true, tgerr.New(403, "USER_CREATOR")
		}
		if !grp.IsActiveOwner(me.UID) && !models.IsAdminRole(me.Role) {
			if targetInfo, _ := g.store.GetGroupMemberInfo(r.ctx, gid, targetRP.TargetID); targetInfo != nil && (targetInfo.Role == "admin" || targetInfo.Role == "owner") {
				return nil, true, tgerr.New(403, "USER_ADMIN_INVALID")
			}
		}
		var kickedUID string
		if req.BannedRights.ViewMessages {
			// Kick / ban from group: persist ban list, notify kicked user BEFORE removing online membership!
			kickedUID = targetRP.TargetID
			_ = g.store.RemoveGroupMember(r.ctx, gid, kickedUID)
			_ = g.store.AddGroupBan(r.ctx, gid, kickedUID)
			g.invalidateMediaACLForUser(kickedUID)
			_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
				GroupID:   gid,
				ActorUID:  me.UID,
				Action:    "kick",
				TargetUID: kickedUID,
			})
		} else {
			// Granular restrictions (mute, no media, no stickers, no links, timed until_date)
			_ = g.store.RemoveGroupBan(r.ctx, gid, targetRP.TargetID)
			muted := req.BannedRights.SendMessages || req.BannedRights.SendPlain
			brJSON, until := encodeChatBannedRights(req.BannedRights)
			_ = g.store.UpdateGroupMemberBannedRights(r.ctx, gid, targetRP.TargetID, muted, brJSON, until)
			_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
				GroupID:   gid,
				ActorUID:  me.UID,
				Action:    "ban",
				TargetUID: targetRP.TargetID,
				NewValue:  brJSON,
			})
		}
		grpAfter, _ := g.store.GetGroup(r.ctx, gid)
		if kickedUID != "" {
			// P1-SYNC-5: Notify kicked user on BOTH MTProto (Left=true) and WebSocket BEFORE LeaveGroupOnline!
			if grpAfter != nil {
				g.emitGroupUpdatedHubWithTarget(r.ctx, grpAfter, []string{kickedUID}, me.UID, kickedUID)
				tgChanID := g.idMap.GroupID(r.ctx, g.store, grpAfter.GroupID)
				nowSec := int(time.Now().Unix())
				g.pushUpdatesToUsers([]string{kickedUID}, sessionKey{}, func(pctx context.Context, targetUID string) tg.UpdatesClass {
					ch := g.mapChannel(pctx, grpAfter, targetUID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChanID}},
						Chats:   []tg.ChatClass{ch},
						Date:    nowSec,
					}
				})
			}
			if g.hub != nil {
				g.hub.LeaveGroupOnline(kickedUID, gid)
				g.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, kickedUID)
			}
		}
		var chats []tg.ChatClass
		if grpAfter != nil {
			g.broadcastChannelUpdateWithTarget(r.ctx, grpAfter, targetRP.TargetID)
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
		isTopAuth := grp.IsActiveOwner(me.UID) || models.IsAdminRole(me.Role)
		if !isTopAuth && !g.hasGroupAdminRight(r.ctx, grp, me, "add_admins") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		targetUID, _, uErr := g.checkUserAccessHash(r.ctx, me, req.UserID)
		if uErr != nil || targetUID == "" {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		if grp.IsActiveOwner(targetUID) && !isTopAuth {
			return nil, true, tgerr.New(403, "USER_CREATOR")
		}
		ar := req.AdminRights
		hasAny := ar.ChangeInfo || ar.PostMessages || ar.EditMessages || ar.DeleteMessages ||
			ar.BanUsers || ar.InviteUsers || ar.PinMessages || ar.AddAdmins || ar.ManageCall ||
			ar.Anonymous || ar.Other || ar.ManageTopics || ar.ManageRanks || ar.ManageWelcomeMessages
		role := "member"
		if grp.IsActiveOwner(targetUID) {
			role = "owner"
		} else if hasAny {
			role = "admin"
		}
		rights := map[string]bool{
			"change_info":             ar.ChangeInfo,
			"post_messages":           ar.PostMessages,
			"edit_messages":           ar.EditMessages,
			"delete_messages":         ar.DeleteMessages,
			"ban_users":               ar.BanUsers,
			"invite_users":            ar.InviteUsers,
			"pin_messages":            ar.PinMessages,
			"add_admins":              ar.AddAdmins,
			"anonymous":               ar.Anonymous,
			"manage_call":             ar.ManageCall,
			"other":                   ar.Other,
			"manage_topics":           ar.ManageTopics,
			"manage_ranks":            ar.ManageRanks,
			"manage_welcome_messages": ar.ManageWelcomeMessages,
		}
		if !isTopAuth {
			if targetInfo, _ := g.store.GetGroupMemberInfo(r.ctx, gid, targetUID); targetInfo != nil && targetInfo.Role == "admin" && targetInfo.PromotedBy != me.UID {
				return nil, true, tgerr.New(403, "USER_ADMIN_INVALID")
			}
			for rk, granted := range rights {
				if granted && !g.hasGroupAdminRight(r.ctx, grp, me, rk) {
					return nil, true, tgerr.New(403, "RIGHT_FORBIDDEN")
				}
			}
		}
		prevInfo, _ := g.store.GetGroupMemberInfo(r.ctx, gid, targetUID)
		prevRole := "member"
		var prevRights map[string]bool
		prevRank := ""
		if prevInfo != nil {
			if prevInfo.Role != "" {
				prevRole = prevInfo.Role
			}
			prevRights = prevInfo.AdminRights
			prevRank = prevInfo.CustomTitle
		}
		desiredRank := strings.TrimSpace(req.Rank)
		if !g.isFeatureAllowed(r.ctx, me, "allow_member_tags") {
			if desiredRank != "" && desiredRank != prevRank {
				return nil, true, tgerr.New(403, "MEMBER_TAGS_DISABLED_BY_ADMIN")
			}
			// Preserve existing title when member tags are disabled and caller sent empty rank.
			if desiredRank == "" && role != "member" {
				desiredRank = prevRank
			}
		}
		if err := g.store.SetGroupAdmin(r.ctx, gid, targetUID, me.UID, role, rights, desiredRank); err != nil {
			return nil, true, tgerr.New(500, "ADMIN_EDIT_FAILED")
		}
		prevJSON, _ := json.Marshal(map[string]any{"role": prevRole, "rights": prevRights, "rank": prevRank})
		newJSON, _ := json.Marshal(map[string]any{"role": role, "rights": rights, "rank": desiredRank})
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  me.UID,
			Action:    "edit_admin",
			TargetUID: targetUID,
			PrevValue: string(prevJSON),
			NewValue:  string(newJSON),
		})
		g.broadcastChannelUpdateWithTarget(r.ctx, grp, targetUID)
		ch := g.mapChannel(r.ctx, grp, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.ChannelsToggleSlowModeRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsToggleSlowModeRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		sec := req.Seconds
		if sec < 0 {
			sec = 0
		}
		if sec > 3600 {
			sec = 3600
		}
		updated, err := g.store.UpdateGroupSettings(r.ctx, gid, nil, nil, nil, nil, &sec, nil)
		if err != nil || updated == nil {
			return nil, true, tgerr.New(500, "SLOWMODE_UPDATE_FAILED")
		}
		_ = g.store.AppendChannelAdminLog(r.ctx, &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  me.UID,
			Action:    "slow_mode",
			PrevValue: strconv.Itoa(grp.SlowModeSec),
			NewValue:  strconv.Itoa(sec),
		})
		g.broadcastChannelUpdate(r.ctx, updated)
		ch := g.mapChannel(r.ctx, updated, me.UID)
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
		grpBefore, _ := g.store.GetGroup(r.ctx, gid)
		var fallbackMembers []string
		if grpBefore != nil {
			fallbackMembers = grpBefore.MemberUIDs
		}
		memberUIDsBefore := g.groupMemberUIDs(r.ctx, gid, fallbackMembers)
		wasActiveOwner := grpBefore != nil && grpBefore.IsActiveOwner(me.UID)
		newOwnerUID, dissolved, _ := g.store.LeaveGroupWithSuccession(r.ctx, gid, me.UID)
		if !dissolved && newOwnerUID != "" && wasActiveOwner {
			g.emitMTProtoCreatorServiceMessage(r.ctx, r.session.key(), gid, me.UID, newOwnerUID, "new_creator_pending")
		}
		g.invalidateMediaACLForUser(me.UID)
		if g.hub != nil {
			wsTargets := memberUIDsBefore
			if len(wsTargets) == 0 {
				wsTargets = []string{me.UID}
			}
			if dissolved {
				title := ""
				if grpBefore != nil {
					title = grpBefore.Name
				}
				delPayload, _ := json.Marshal(map[string]any{
					"group_id":  gid,
					"title":     title,
					"actor_uid": me.UID,
					"origin":    "mtproto",
				})
				g.hub.PushToUIDs(wsTargets, wshub.Event{
					Type:        "group.deleted",
					ChannelID:   gid,
					ChannelType: models.ChannelTypeGroup,
					FromUID:     me.UID,
					Payload:     delPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			} else {
				updPayload, _ := json.Marshal(map[string]any{
					"group_id":      gid,
					"action":        "left",
					"target_uid":    me.UID,
					"actor_uid":     me.UID,
					"new_owner_uid": newOwnerUID,
					"origin":        "mtproto",
				})
				g.hub.PushToUIDs(wsTargets, wshub.Event{
					Type:        "group.updated",
					ChannelID:   gid,
					ChannelType: models.ChannelTypeGroup,
					FromUID:     me.UID,
					TargetUID:   me.UID,
					Payload:     updPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
			g.hub.LeaveGroupOnline(me.UID, gid)
			g.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, me.UID)
			if dissolved {
				g.hub.RemoveGroup(gid)
			}
		}
		var chats []tg.ChatClass
		var leftCh *tg.Channel
		if !dissolved {
			if grpAfter, gErr := g.store.GetGroup(r.ctx, gid); gErr == nil && grpAfter != nil {
				leftCh = g.mapChannel(r.ctx, grpAfter, me.UID)
				leftCh.Left = true
				leftCh.Creator = false
				if newOwnerUID != "" {
					g.broadcastChannelUpdate(r.ctx, grpAfter)
				}
			}
		} else if grpBefore != nil {
			leftCh = g.mapChannel(r.ctx, grpBefore, me.UID)
			leftCh.Left = true
			leftCh.Creator = false
		}
		if leftCh != nil {
			chats = []tg.ChatClass{leftCh}
		}
		now := int(time.Now().Unix())
		// Multi-device sync: notify caller's other devices that this group was left.
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
				Chats:   chats,
				Date:    now,
				Seq:     0,
			}
		})
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Chats:   chats,
			Date:    now,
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
		if !grp.IsActiveOwner(me.UID) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		memberUIDs := g.groupMemberUIDs(r.ctx, gid, grp.MemberUIDs)
		if err := g.store.DeleteGroup(r.ctx, gid); err != nil {
			return nil, true, tgerr.New(500, "CHANNEL_DELETE_FAILED")
		}
		g.invalidateMediaACLCache()
		if g.hub != nil {
			delPayload, _ := json.Marshal(map[string]any{
				"group_id":  gid,
				"title":     grp.Name,
				"actor_uid": me.UID,
				"origin":    "mtproto",
			})
			if len(memberUIDs) > 0 {
				g.hub.PushToUIDs(memberUIDs, wshub.Event{
					Type:        "group.deleted",
					ChannelID:   gid,
					ChannelType: models.ChannelTypeGroup,
					FromUID:     me.UID,
					Payload:     delPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
			g.hub.RemoveGroup(gid)
		}
		leftCh := g.mapChannel(r.ctx, grp, me.UID)
		leftCh.Left = true
		leftCh.Creator = false
		now := int(time.Now().Unix())
		if len(memberUIDs) > 0 {
			g.pushUpdatesToUsers(memberUIDs, r.session.key(), func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				vch := g.mapChannel(sessCtx, grp, viewerUID)
				vch.Left = true
				vch.Creator = false
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
					Chats:   []tg.ChatClass{vch},
					Date:    now,
					Seq:     0,
				}
			})
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Chats:   []tg.ChatClass{leftCh},
			Date:    now,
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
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
		if req.RequestNeeded && !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
			return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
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
			if rn && !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
				return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
			}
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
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
		if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
			return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
		}
		if inv.UsageLimit > 0 && inv.UsageCount >= inv.UsageLimit {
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

	case tg.MessagesImportChatInviteRequestTypeID, 0x6c50051c: // Layer 236 & Android legacy messages.importChatInvite#6c50051c
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var hash string
		if id == 0x6c50051c {
			if err := r.buf.ConsumeID(0x6c50051c); err != nil {
				return nil, true, err
			}
			hash, err = r.buf.String()
			if err != nil {
				return nil, true, err
			}
		} else {
			var req tg.MessagesImportChatInviteRequest
			if err := req.Decode(r.buf); err != nil {
				return nil, true, err
			}
			hash = req.Hash
		}
		slug := extractInviteSlug(hash)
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
			if !models.IsAdminRole(me.Role) && g.store.IsGroupBanned(r.ctx, inv.GroupID, me.UID) {
				return nil, true, tgerr.New(403, "USER_BANNED_IN_CHANNEL")
			}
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
			// P1-15: Atomically consume invite usage BEFORE adding the member so concurrent joins cannot exceed UsageLimit.
			if err := g.store.RecordGroupInviteUse(r.ctx, slug, inv.GroupID, me.UID); err != nil {
				return nil, true, tgerr.New(400, "INVITE_HASH_EXPIRED")
			}
			_ = g.store.AddGroupMembers(r.ctx, inv.GroupID, []string{me.UID})
			if g.hub != nil {
				g.hub.JoinGroupOnline(me.UID, inv.GroupID)
			}
			g.deliverWelcomeMessagesOnJoin(r.ctx, inv.GroupID, me.UID)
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
			if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			enabled := req.Enabled
			updated, _ := g.store.UpdateGroupExtra(r.ctx, grp.GroupID, nil, nil, &enabled)
			var chats []tg.ChatClass
			if updated != nil {
				chats = append(chats, g.mapChannel(r.ctx, updated, me.UID))
				if g.hub != nil {
					gCopy := *updated
					gCopy.InviteSlug = ""
					gCopy.BannedUIDs = nil
					if gb, jErr := json.Marshal(map[string]any{"group": &gCopy}); jErr == nil {
						g.hub.PushToGroupOnline(updated.GroupID, "", wshub.Event{
							Type:        "group.updated",
							ChannelID:   updated.GroupID,
							ChannelType: models.ChannelTypeGroup,
							FromUID:     me.UID,
							Payload:     gb,
							Timestamp:   time.Now().UnixMilli(),
						})
					}
				}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, grp.GroupID)}},
				Chats:   chats,
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}, true, nil
		}
		pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
		prevValue := pref.ProtectContent
		pref.ProtectContent = req.Enabled
		_ = g.store.UpsertChannelPref(r.ctx, pref)
		callerUpdates, _ := g.push1v1NoForwardsUpdates(r.ctx, r.session.key(), me.UID, rp.TargetID, prevValue, req.Enabled)
		if g.hub != nil && rp.TargetID != "" && rp.TargetID != me.UID {
			peerPref := g.loadChannelPref(r.ctx, rp.TargetID, me.UID, models.ChannelTypePerson)
			nowMS := time.Now().UnixMilli()
			actorPayload, _ := json.Marshal(map[string]any{
				"channel_id":               rp.TargetID,
				"channel_type":             models.ChannelTypePerson,
				"actor_uid":                me.UID,
				"peer_uid":                 rp.TargetID,
				"prev_value":               prevValue,
				"enabled":                  req.Enabled,
				"no_forwards_my_enabled":   req.Enabled,
				"no_forwards_peer_enabled": peerPref.ProtectContent,
				"from_mtproto":             true,
				"perspective":              "actor",
			})
			g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
				Type:        "noforwards.updated",
				ChannelID:   rp.TargetID,
				ChannelType: models.ChannelTypePerson,
				FromUID:     me.UID,
				TargetUID:   rp.TargetID,
				Payload:     actorPayload,
				Timestamp:   nowMS,
			})
			peerPayload, _ := json.Marshal(map[string]any{
				"channel_id":               me.UID,
				"channel_type":             models.ChannelTypePerson,
				"actor_uid":                me.UID,
				"peer_uid":                 rp.TargetID,
				"prev_value":               prevValue,
				"enabled":                  req.Enabled,
				"no_forwards_my_enabled":   peerPref.ProtectContent,
				"no_forwards_peer_enabled": req.Enabled,
				"from_mtproto":             true,
				"perspective":              "peer",
				"skip_mtproto_bridge":      true,
			})
			g.hub.PushToUIDs([]string{rp.TargetID}, wshub.Event{
				Type:        "noforwards.updated",
				ChannelID:   me.UID,
				ChannelType: models.ChannelTypePerson,
				FromUID:     me.UID,
				TargetUID:   rp.TargetID,
				Payload:     peerPayload,
				Timestamp:   nowMS,
			})
		}
		return callerUpdates, true, nil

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
			chID := g.idMap.GroupID(r.ctx, g.store, grp.GroupID)
			chPts, ptsCount, _, cErr := g.clearGroupHistoryR25(r, me, grp, chID, req.Revoke, req.MaxID)
			if cErr != nil {
				return nil, true, cErr
			}
			return &tg.MessagesAffectedHistory{
				Pts:      chPts,
				PtsCount: ptsCount,
				Offset:   0,
			}, true, nil
		}
		delTGIDs := g.collectChannelTGMsgIDsForDelete(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType, 5000)
		// P1-5 + Round 12 + R17-D3: In 1v1 DM, enforce anti-recall policy on Revoke==true AND preserve screenshot_taken evidence for non-admins.
		revokeAllowed := req.Revoke
		isAdmin := models.IsAdminRole(me.Role)
		if revokeAllowed {
			settings, _ := g.store.GetSettings(r.ctx)
			mode := models.EffectiveAntiRecallMode(settings)
			if !isAdmin && mode != models.AntiRecallModeAllowNormal {
				revokeAllowed = false
			}
		}
		var delGoIDs []string
		if !isAdmin {
			msgs, _ := g.store.ListChannelMessages(r.ctx, rp.ChannelKey, rp.ChannelType, 5000)
			hasScreenshot := false
			filteredDelIDs := make([]int, 0, len(msgs))
			delGoIDs = make([]string, 0, len(msgs))
			for i := range msgs {
				if models.IsScreenshotTakenServiceMessage(&msgs[i]) {
					hasScreenshot = true
					continue
				}
				delGoIDs = append(delGoIDs, msgs[i].MessageID)
				if tgID, err := g.store.GetOrCreateMTProtoMsgID(r.ctx, msgs[i].MessageID); err == nil && tgID > 0 {
					filteredDelIDs = append(filteredDelIDs, tgID)
				}
			}
			delTGIDs = filteredDelIDs
			if revokeAllowed {
				if !hasScreenshot {
					_ = g.store.ClearChannelHistory(r.ctx, rp.ChannelKey, rp.ChannelType)
				} else {
					for i := range msgs {
						if !models.IsScreenshotTakenServiceMessage(&msgs[i]) && !msgs[i].IsRecalled {
							_ = g.store.MarkMessageRecalled(r.ctx, msgs[i].MessageID, me.UID)
						}
					}
				}
			}
		} else if revokeAllowed {
			msgs, _ := g.store.ListChannelMessages(r.ctx, rp.ChannelKey, rp.ChannelType, 5000)
			delGoIDs = make([]string, 0, len(msgs))
			for i := range msgs {
				delGoIDs = append(delGoIDs, msgs[i].MessageID)
			}
			_ = g.store.ClearChannelHistory(r.ctx, rp.ChannelKey, rp.ChannelType)
		}
		if revokeAllowed {
			g.invalidateMediaACLCache()
			peerUID := rp.TargetID
			if peerUID != "" && peerUID != me.UID {
				g.pushDMUpdatesSerialized(r.ctx, []string{peerUID}, sessionKey{}, func(sessCtx context.Context, viewerUID string, _ bool) tg.UpdatesClass {
					pPts := g.logUserPtsDelete(sessCtx, viewerUID, delTGIDs, 1)
					if len(delTGIDs) == 0 {
						return nil
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateDeleteMessages{Messages: delTGIDs, Pts: pPts, PtsCount: 1}},
						Date:    int(time.Now().Unix()),
					}
				})
				if g.hub != nil {
					tsNow := time.Now().UnixMilli()
					// Round 25 (R25-SRV-14): Emit recipient-relative peer UID as channel_id so Web clients
					// match their conversation ID cleanly (peerUID sees me.UID; me.UID sees peerUID).
					peerPayload, _ := json.Marshal(map[string]any{
						"channel_id":       me.UID,
						"audit_channel_id": rp.ChannelKey,
						"channel_type":     models.ChannelTypePerson,
						"peer_uid":         me.UID,
						"actor_uid":        me.UID,
						"revoke":           true,
						"clear_all":        true,
						"message_ids":      delGoIDs,
						"tg_msg_ids":       delTGIDs,
						"origin":           "mtproto",
					})
					g.hub.PushToUIDs([]string{peerUID}, wshub.Event{
						Type:        "history.cleared",
						ChannelID:   me.UID,
						ChannelType: models.ChannelTypePerson,
						FromUID:     me.UID,
						TargetUID:   peerUID,
						Payload:     peerPayload,
						Timestamp:   tsNow,
					})
					selfPayload, _ := json.Marshal(map[string]any{
						"channel_id":       peerUID,
						"audit_channel_id": rp.ChannelKey,
						"channel_type":     models.ChannelTypePerson,
						"peer_uid":         peerUID,
						"actor_uid":        me.UID,
						"revoke":           true,
						"clear_all":        true,
						"message_ids":      delGoIDs,
						"tg_msg_ids":       delTGIDs,
						"origin":           "mtproto",
					})
					g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
						Type:        "history.cleared",
						ChannelID:   peerUID,
						ChannelType: models.ChannelTypePerson,
						FromUID:     me.UID,
						TargetUID:   me.UID,
						Payload:     selfPayload,
						Timestamp:   tsNow,
					})
				}
			}
		} else {
			_ = g.store.SetUserChannelClearWatermark(r.ctx, me.UID, rp.ChannelKey, time.Now())
			g.invalidateMediaACLForUser(me.UID)
			if g.hub != nil {
				selfPeer := rp.TargetID
				if selfPeer == "" {
					selfPeer = rp.ChannelKey
				}
				evPayload, _ := json.Marshal(map[string]any{
					"channel_id":       selfPeer,
					"audit_channel_id": rp.ChannelKey,
					"channel_type":     models.ChannelTypePerson,
					"peer_uid":         selfPeer,
					"actor_uid":        me.UID,
					"scope":            "self",
					"revoke":           false,
					"clear_all":        true,
					"message_ids":      delGoIDs,
					"tg_msg_ids":       delTGIDs,
					"origin":           "mtproto",
				})
				g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
					Type:        "history.cleared",
					ChannelID:   selfPeer,
					ChannelType: models.ChannelTypePerson,
					FromUID:     me.UID,
					TargetUID:   me.UID,
					Payload:     evPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		}
		var myPts int
		g.pushDMUpdatesSerialized(r.ctx, []string{me.UID}, r.session.key(), func(sessCtx context.Context, viewerUID string, _ bool) tg.UpdatesClass {
			myPts = g.logUserPtsDelete(sessCtx, viewerUID, delTGIDs, 1)
			if len(delTGIDs) == 0 {
				return nil
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDeleteMessages{Messages: delTGIDs, Pts: myPts, PtsCount: 1}},
				Date:    int(time.Now().Unix()),
			}
		})
		return &tg.MessagesAffectedHistory{
			Pts:      myPts,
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
		_, _, upds, cErr := g.clearGroupHistoryR25(r, me, grp, ic.ChannelID, req.ForEveryone, req.MaxID)
		if cErr != nil {
			return nil, true, cErr
		}
		return &tg.Updates{
			Updates: upds,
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
				upd := &tg.UpdateDialogPinned{
					Pinned: req.Pinned,
					Peer:   &tg.DialogPeer{Peer: rp.TGPeer},
				}
				if pref.IsArchived {
					upd.SetFolderID(1)
				}
				now := int(time.Now().Unix())
				g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
					return &tg.Updates{
						Updates: []tg.UpdateClass{upd},
						Date:    now,
					}
				})
				g.emitChannelPrefSyncWS(me.UID, &pref)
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
				now := int(time.Now().Unix())
				g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateDialogUnreadMark{
								Unread: req.Unread,
								Peer:   &tg.DialogPeer{Peer: rp.TGPeer},
							},
						},
						Date: now,
					}
				})
				g.emitChannelPrefSyncWS(me.UID, &pref)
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
		folderPeers := make([]tg.FolderPeer, 0, len(req.FolderPeers))
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{}
		for _, fp := range req.FolderPeers {
			if rp, err := g.resolveInputPeer(r.ctx, me, fp.Peer); err == nil && g.canAccessChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsArchived = fp.FolderID == 1
				_ = g.store.UpsertChannelPref(r.ctx, pref)
				g.emitChannelPrefSyncWS(me.UID, &pref)
				folderPeers = append(folderPeers, tg.FolderPeer{
					Peer:     rp.TGPeer,
					FolderID: fp.FolderID,
				})
				if rp.ChannelType == models.ChannelTypeGroup {
					if grp, gErr := g.store.GetGroup(r.ctx, rp.TargetID); gErr == nil && grp != nil {
						ch := g.mapChannel(r.ctx, grp, me.UID)
						chatMap[ch.ID] = ch
					}
				} else if u, uErr := g.store.GetUserByUID(r.ctx, rp.TargetID); uErr == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
				}
			}
		}
		nowUnix := int(time.Now().Unix())
		var upds []tg.UpdateClass
		if len(folderPeers) > 0 {
			upds = append(upds, &tg.UpdateFolderPeers{
				FolderPeers: folderPeers,
				Pts:         g.currentUserPts(me.UID),
				PtsCount:    0,
			})
		}
		resp := &tg.Updates{
			Updates: upds,
			Users:   mapValuesUsers(userMap),
			Chats:   mapValuesChats(chatMap),
			Date:    nowUnix,
			Seq:     0,
		}
		if len(upds) > 0 {
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return resp
			})
		}
		return resp, true, nil

	// A2: Join Request Queue & Invite Importers
	case tg.MessagesGetChatInviteImportersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetChatInviteImportersRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.Requested && !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
			return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		slugFilter := ""
		if link, ok := req.GetLink(); ok && strings.TrimSpace(link) != "" {
			slugFilter = extractInviteSlug(link)
		}
		var importers []tg.ChatInviteImporter
		userMap := map[int64]*tg.User{}
		if req.Requested {
			reqs, _ := g.store.ListGroupJoinRequests(r.ctx, grp.GroupID, "pending", limit)
			for _, jr := range reqs {
				if slugFilter != "" && jr.InviteSlug != slugFilter {
					continue
				}
				tgUID := g.idMap.UserID(r.ctx, g.store, jr.UserUID)
				if u, err := g.store.GetUserByUID(r.ctx, jr.UserUID); err == nil && u != nil {
					tu := g.mapUser(r.ctx, u, me.UID, false)
					userMap[tu.ID] = tu
					tgUID = tu.ID
				}
				imp := tg.ChatInviteImporter{
					Requested: true,
					UserID:    tgUID,
					Date:      int(jr.CreatedAt.Unix()),
				}
				if strings.TrimSpace(jr.Bio) != "" {
					imp.SetAbout(strings.TrimSpace(jr.Bio))
				}
				importers = append(importers, imp)
			}
		} else {
			var slugs []string
			if slugFilter != "" {
				if inv, iErr := g.store.GetGroupInviteBySlug(r.ctx, slugFilter); iErr == nil && inv != nil && inv.GroupID == grp.GroupID {
					slugs = []string{slugFilter}
				}
			} else if invs, err := g.store.ListGroupInvites(r.ctx, grp.GroupID, true); err == nil {
				for _, inv := range invs {
					slugs = append(slugs, inv.Slug)
				}
			}
			for _, sl := range slugs {
				uses, _ := g.store.ListGroupInviteUses(r.ctx, grp.GroupID, sl, limit)
				for _, use := range uses {
					tgUID := g.idMap.UserID(r.ctx, g.store, use.UserUID)
					if u, err := g.store.GetUserByUID(r.ctx, use.UserUID); err == nil && u != nil {
						tu := g.mapUser(r.ctx, u, me.UID, false)
						userMap[tu.ID] = tu
						tgUID = tu.ID
					}
					importers = append(importers, tg.ChatInviteImporter{
						UserID: tgUID,
						Date:   int(use.JoinedAt.Unix()),
					})
					if len(importers) >= limit {
						break
					}
				}
				if len(importers) >= limit {
					break
				}
			}
		}
		return &tg.MessagesChatInviteImporters{
			Count:     len(importers),
			Importers: importers,
			Users:     mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesHideChatJoinRequestRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
			return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesHideChatJoinRequestRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		targetUID, _, uErr := g.checkUserAccessHash(r.ctx, me, req.UserID)
		if uErr != nil || targetUID == "" {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		if err := g.store.ReviewGroupJoinRequest(r.ctx, grp.GroupID, targetUID, me.UID, req.Approved); err != nil {
			return nil, true, tgerr.New(400, "HIDE_REQUESTER_MISSING")
		}
		if req.Approved {
			if g.hub != nil {
				g.hub.JoinGroupOnline(targetUID, grp.GroupID)
				_ = g.hub.AddSubscribers(r.ctx, grp.GroupID, models.ChannelTypeGroup, []string{targetUID})
			}
			g.deliverWelcomeMessagesOnJoin(r.ctx, grp.GroupID, targetUID)
		}
		updatedGrp, _ := g.store.GetGroup(r.ctx, grp.GroupID)
		if updatedGrp == nil {
			updatedGrp = grp
		}
		ch := g.mapChannel(r.ctx, updatedGrp, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesHideAllChatJoinRequestsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
			return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesHideAllChatJoinRequestsRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		pending, _ := g.store.ListGroupJoinRequests(r.ctx, grp.GroupID, "pending", 200)
		_, _ = g.store.ReviewAllGroupJoinRequests(r.ctx, grp.GroupID, me.UID, req.Approved)
		if req.Approved && len(pending) > 0 {
			uids := make([]string, 0, len(pending))
			for _, pr := range pending {
				if g.hub != nil {
					g.hub.JoinGroupOnline(pr.UserUID, grp.GroupID)
				}
				uids = append(uids, pr.UserUID)
			}
			if g.hub != nil {
				_ = g.hub.AddSubscribers(r.ctx, grp.GroupID, models.ChannelTypeGroup, uids)
			}
			for _, uid := range uids {
				g.deliverWelcomeMessagesOnJoin(r.ctx, grp.GroupID, uid)
			}
		}
		updatedGrp, _ := g.store.GetGroup(r.ctx, grp.GroupID)
		if updatedGrp == nil {
			updatedGrp = grp
		}
		ch := g.mapChannel(r.ctx, updatedGrp, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.MessagesDeleteRevokedExportedChatInvitesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteRevokedExportedChatInvitesRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "invite_users") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		_ = g.store.DeleteRevokedGroupInvites(r.ctx, grp.GroupID)
		return &tg.BoolTrue{}, true, nil

	// Round 25 (R25-SRV-18): Implement messages.getCommonChats#e40ca104 using store.ListCommonGroups
	case tg.MessagesGetCommonChatsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetCommonChatsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		targetUID, _, err := g.checkUserAccessHash(r.ctx, me, req.UserID)
		if err != nil || targetUID == "" {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 100
		}
		groups, gErr := g.store.ListCommonGroups(r.ctx, me.UID, targetUID, 200)
		if gErr != nil {
			return &tg.MessagesChats{Chats: []tg.ChatClass{}}, true, nil
		}
		chats := make([]tg.ChatClass, 0, len(groups))
		for i := range groups {
			ch := g.mapChannel(r.ctx, &groups[i], me.UID)
			if ch == nil {
				continue
			}
			if req.MaxID > 0 && ch.ID >= req.MaxID {
				continue
			}
			chats = append(chats, ch)
			if len(chats) >= limit {
				break
			}
		}
		return &tg.MessagesChats{Chats: chats}, true, nil

	// Round 25 (R25-SRV-24): Implement messages.getFutureChatCreatorAfterLeave#3b7d0ea6 for owner leave modal
	case tg.MessagesGetFutureChatCreatorAfterLeaveRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetFutureChatCreatorAfterLeaveRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil || rp.ChannelType != models.ChannelTypeGroup {
			return nil, true, tgerr.New(400, "CHANNEL_ID_INVALID")
		}
		grp, err := g.store.GetGroup(r.ctx, rp.TargetID)
		if err != nil || grp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_ID_INVALID")
		}
		if !g.canAccessChannel(r.ctx, me.UID, grp.GroupID, models.ChannelTypeGroup) {
			return nil, true, tgerr.New(400, "CHANNEL_ID_INVALID")
		}
		if !grp.IsActiveOwner(me.UID) {
			return &tg.UserEmpty{}, true, nil
		}
		succUID, _ := g.store.PredictGroupSuccessor(r.ctx, grp.GroupID, me.UID)
		if succUID == "" {
			return &tg.UserEmpty{}, true, nil
		}
		u, uErr := g.store.GetUserByUID(r.ctx, succUID)
		if uErr != nil || u == nil {
			return &tg.UserEmpty{}, true, nil
		}
		return g.mapUser(r.ctx, u, me.UID, u.UID == me.UID), true, nil

	// Round 25 (R25-SRV-24): Clean admin-gated responses for channels.toggleAntiSpam & channels.setStickers
	case tg.ChannelsToggleAntiSpamRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsToggleAntiSpamRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ic.ChannelID}},
			Chats:   []tg.ChatClass{g.mapChannel(r.ctx, grp, me.UID)},
			Date:    int(time.Now().Unix()),
		}, true, nil

	case tg.ChannelsSetStickersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsSetStickersRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		return &tg.BoolTrue{}, true, nil

	// Round 27 (P0-SRV-1): Broadcast Channel Linked Discussion Group
	case tg.ChannelsSetDiscussionGroupRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_channel_comments") {
			return nil, true, tgerr.New(403, "CHANNEL_COMMENTS_DISABLED_BY_ADMIN")
		}
		var req tg.ChannelsSetDiscussionGroupRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		bIC, ok := req.Broadcast.(*tg.InputChannel)
		if !ok {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		bGID := g.idMap.ResolveGroupID(r.ctx, g.store, bIC.ChannelID)
		bGrp, err := g.store.GetGroup(r.ctx, bGID)
		if err != nil || bGrp == nil {
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}
		if bGrp.Kind != models.GroupKindChannel {
			return nil, true, tgerr.New(400, "BROADCAST_REQUIRED")
		}
		if !g.hasGroupAdminRight(r.ctx, bGrp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}

		emptyStr := ""
		switch gIn := req.Group.(type) {
		case *tg.InputChannelEmpty, nil:
			prevDiscID := strings.TrimSpace(bGrp.LinkedDiscussionGroupID)
			updatedB, uErr := g.store.UpdateGroupV34Settings(r.ctx, bGID, nil, nil, &emptyStr, nil, nil)
			if uErr != nil {
				return nil, true, tgerr.New(500, "DISCUSSION_UPDATE_FAILED")
			}
			if prevDiscID != "" && prevDiscID != bGID {
				if prevGrp, pErr := g.store.GetGroup(r.ctx, prevDiscID); pErr == nil && prevGrp != nil && prevGrp.LinkedDiscussionGroupID == bGID {
					if updatedPrev, _ := g.store.UpdateGroupV34Settings(r.ctx, prevDiscID, nil, nil, &emptyStr, nil, nil); updatedPrev != nil {
						g.broadcastChannelUpdate(r.ctx, updatedPrev)
					}
				}
			}
			if updatedB != nil {
				g.broadcastChannelUpdate(r.ctx, updatedB)
			}
			return &tg.BoolTrue{}, true, nil

		case *tg.InputChannel:
			discGID := g.idMap.ResolveGroupID(r.ctx, g.store, gIn.ChannelID)
			discGrp, dErr := g.store.GetGroup(r.ctx, discGID)
			if dErr != nil || discGrp == nil {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if discGrp.GroupID == bGID {
				return nil, true, tgerr.New(400, "LINK_NOT_MODIFIED")
			}
			if discGrp.Kind == models.GroupKindChannel {
				return nil, true, tgerr.New(400, "MEGAGROUP_REQUIRED")
			}
			if !g.hasGroupAdminRight(r.ctx, discGrp, me, "change_info") {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			// Clean up any stale links on previously linked peers before establishing new bidirectional link.
			if prevDisc := strings.TrimSpace(bGrp.LinkedDiscussionGroupID); prevDisc != "" && prevDisc != discGID {
				if pg, pErr := g.store.GetGroup(r.ctx, prevDisc); pErr == nil && pg != nil && pg.LinkedDiscussionGroupID == bGID {
					if upPrev, _ := g.store.UpdateGroupV34Settings(r.ctx, prevDisc, nil, nil, &emptyStr, nil, nil); upPrev != nil {
						g.broadcastChannelUpdate(r.ctx, upPrev)
					}
				}
			}
			if prevBroad := strings.TrimSpace(discGrp.LinkedDiscussionGroupID); prevBroad != "" && prevBroad != bGID {
				if pb, pErr := g.store.GetGroup(r.ctx, prevBroad); pErr == nil && pb != nil && pb.LinkedDiscussionGroupID == discGID {
					if upPrev, _ := g.store.UpdateGroupV34Settings(r.ctx, prevBroad, nil, nil, &emptyStr, nil, nil); upPrev != nil {
						g.broadcastChannelUpdate(r.ctx, upPrev)
					}
				}
			}
			updatedB, uErr := g.store.UpdateGroupV34Settings(r.ctx, bGID, nil, nil, &discGID, nil, nil)
			if uErr != nil {
				return nil, true, tgerr.New(500, "DISCUSSION_UPDATE_FAILED")
			}
			updatedD, _ := g.store.UpdateGroupV34Settings(r.ctx, discGID, nil, nil, &bGID, nil, nil)
			if updatedB != nil {
				g.broadcastChannelUpdate(r.ctx, updatedB)
			}
			if updatedD != nil {
				g.broadcastChannelUpdate(r.ctx, updatedD)
			}
			return &tg.BoolTrue{}, true, nil

		default:
			return nil, true, tgerr.New(400, "CHANNEL_INVALID")
		}

	// Round 27 (P0-SRV-1): Channel Public Username Check & Update
	case tg.ChannelsCheckUsernameRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsCheckUsernameRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		uname := strings.TrimSpace(req.Username)
		if !channelPublicUsernameRe.MatchString(uname) {
			return nil, true, tgerr.New(400, "USERNAME_INVALID")
		}
		avail, aErr := g.store.IsGroupUsernameAvailable(r.ctx, uname, grp.GroupID)
		if aErr != nil || !avail {
			return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
		}
		if u, uErr := g.store.GetUserByUsername(r.ctx, uname); uErr == nil && u != nil {
			return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.ChannelsUpdateUsernameRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsUpdateUsernameRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		uname := strings.TrimSpace(req.Username)
		if uname != "" {
			if !channelPublicUsernameRe.MatchString(uname) {
				return nil, true, tgerr.New(400, "USERNAME_INVALID")
			}
			avail, aErr := g.store.IsGroupUsernameAvailable(r.ctx, uname, grp.GroupID)
			if aErr != nil || !avail {
				return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
			}
			if u, uErr := g.store.GetUserByUsername(r.ctx, uname); uErr == nil && u != nil {
				return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
			}
		}
		updated, uErr := g.store.SetGroupPublicUsername(r.ctx, grp.GroupID, uname)
		if uErr != nil || updated == nil {
			return nil, true, tgerr.New(400, "USERNAME_OCCUPIED")
		}
		g.broadcastChannelUpdate(r.ctx, updated)
		return &tg.BoolTrue{}, true, nil

	// Round 27 (P0-SRV-1): Channel Join Request & Participants Hidden toggles
	case tg.ChannelsToggleJoinRequestRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsToggleJoinRequestRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.Enabled && !g.isFeatureAllowed(r.ctx, me, "allow_group_join_requests") {
			return nil, true, tgerr.New(403, "JOIN_REQUESTS_DISABLED_BY_ADMIN")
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		en := req.Enabled
		updated, uErr := g.store.UpdateGroupV33Flags(r.ctx, grp.GroupID, nil, nil, &en)
		if uErr != nil || updated == nil {
			return nil, true, tgerr.New(500, "GROUP_UPDATE_FAILED")
		}
		g.broadcastChannelUpdate(r.ctx, updated)
		ch := g.mapChannel(r.ctx, updated, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
		}, true, nil

	case tg.ChannelsToggleParticipantsHiddenRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsToggleParticipantsHiddenRequest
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
		if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		en := req.Enabled
		updated, uErr := g.store.UpdateGroupV33Flags(r.ctx, grp.GroupID, &en, nil, nil)
		if uErr != nil || updated == nil {
			return nil, true, tgerr.New(500, "GROUP_UPDATE_FAILED")
		}
		g.broadcastChannelUpdate(r.ctx, updated)
		ch := g.mapChannel(r.ctx, updated, me.UID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
			Chats:   []tg.ChatClass{ch},
			Date:    int(time.Now().Unix()),
		}, true, nil

	case tg.ChannelsGetAdminedPublicChannelsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ChannelsGetAdminedPublicChannelsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		chats := make([]tg.ChatClass, 0)
		if !req.ByLocation && g.store != nil {
			groups, _ := g.store.ListGroupsForUser(r.ctx, me.UID)
			for i := range groups {
				grp := &groups[i]
				if strings.TrimSpace(grp.PublicUsername) == "" {
					continue
				}
				if req.ForPersonal && grp.Kind != models.GroupKindChannel {
					continue
				}
				if !g.hasGroupAdminRight(r.ctx, grp, me, "change_info") {
					continue
				}
				chats = append(chats, g.mapChannel(r.ctx, grp, me.UID))
			}
		}
		return &tg.MessagesChats{Chats: chats}, true, nil

	case tg.ChannelsCheckSearchPostsFloodRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.ChannelsCheckSearchPostsFloodRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.SearchPostsFlood{
			QueryIsFree: true,
			TotalDaily:  100,
			Remains:     100,
			StarsAmount: 0,
		}, true, nil
	}
	return nil, false, nil
}

var channelPublicUsernameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{4,31}$`)

// clearGroupHistoryR25 implements Decision 3A (R25-SRV-02):
//  1. When forEveryone == false, NEVER clears group history — only advances caller's clear watermark (honoring maxID).
//  2. When forEveryone == true, requires delete_messages admin right; if anti-recall is active and caller is NOT
//     a system admin with AdminBypassFlags, soft-recalls messages and advances non-admin members' clear watermarks
//     so message_audit_logs and admin anti-recall history remain 100% intact.
func (g *Gateway) clearGroupHistoryR25(r *reqCtx, me *models.User, grp *models.Group, tgChID int64, forEveryone bool, maxID int) (int, int, []tg.UpdateClass, error) {
	ctx := r.ctx
	gid := grp.GroupID
	var maxCreatedAt *time.Time
	if maxID > 0 {
		if goMax := g.idMap.ResolveGoMsgID(maxID); goMax != "" {
			if am, err := g.store.GetAuditMessage(ctx, goMax); err == nil && am != nil &&
				am.ChannelID == gid && am.ChannelType == models.ChannelTypeGroup {
				ts := am.CreatedAt
				maxCreatedAt = &ts
			}
		}
	}
	filterMaxID := func(ids []int) []int {
		if maxID <= 0 || len(ids) == 0 {
			return ids
		}
		out := make([]int, 0, len(ids))
		for _, id := range ids {
			if id <= maxID {
				out = append(out, id)
			}
		}
		return out
	}

	clearTS := time.Now().UTC()
	if maxCreatedAt != nil {
		clearTS = *maxCreatedAt
	}

	// Branch 1: Self-only clear (ForEveryone == false / Revoke == false).
	// Allowed for any group member; NEVER touches group messages or other members' history/PTS.
	if !forEveryone {
		delTGIDs := filterMaxID(g.collectChannelTGMsgIDsForDelete(ctx, me.UID, gid, models.ChannelTypeGroup, 5000))
		_ = g.store.SetUserChannelClearWatermark(ctx, me.UID, gid, clearTS)
		g.invalidateMediaACLForUser(me.UID)
		if g.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"channel_id":   gid,
				"channel_type": models.ChannelTypeGroup,
				"actor_uid":    me.UID,
				"scope":        "self",
				"clear_all":    maxID <= 0,
				"tg_msg_ids":   delTGIDs,
				"origin":       "mtproto",
			})
			g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
				Type:        "history.cleared",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     me.UID,
				TargetUID:   me.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		curPts := g.currentChannelPts(gid)
		upds := []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChID}}
		return curPts, 0, upds, nil
	}

	// Branch 2: Clear for everyone — requires delete_messages admin right.
	if !g.hasGroupAdminRight(ctx, grp, me, "delete_messages") {
		return 0, 0, nil, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}

	delTGIDs := filterMaxID(g.collectChannelTGMsgIDsForDelete(ctx, "", gid, models.ChannelTypeGroup, 5000))
	settings, _ := g.store.GetSettings(ctx)
	mode := models.EffectiveAntiRecallMode(settings)
	antiRecallActive := mode != models.AntiRecallModeAllowNormal ||
		settings.AntiRecallPolicy == models.PolicyAllUsers ||
		settings.AntiRecallPolicy == models.PolicyAdminsOnly
	canPhysicalDelete := !antiRecallActive || (models.IsAdminRole(me.Role) && settings.AdminBypassFlags)

	memberUIDs := g.groupMemberUIDs(ctx, gid, grp.MemberUIDs)
	var notifyUIDs []string

	if !canPhysicalDelete {
		// Decision 3A: Preserve message_audit_logs 100% intact via soft-recall + non-admin clear watermarks.
		_, _ = g.store.SoftRecallChannelHistory(ctx, gid, models.ChannelTypeGroup, me.UID, maxCreatedAt)
		for _, uid := range memberUIDs {
			u, uErr := g.store.GetUserByUID(ctx, uid)
			if uErr == nil && u != nil && models.IsAdminRole(u.Role) {
				// System admins retain full anti-recall audit history!
				continue
			}
			_ = g.store.SetUserChannelClearWatermark(ctx, uid, gid, clearTS)
			notifyUIDs = append(notifyUIDs, uid)
		}
	} else {
		_, _ = g.store.ClearChannelHistoryBefore(ctx, gid, models.ChannelTypeGroup, maxCreatedAt)
		notifyUIDs = memberUIDs
	}

	g.invalidateMediaACLCache()
	chPts := g.logChannelPtsDelete(ctx, gid, delTGIDs, 1)
	upds := []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChID}}
	if len(delTGIDs) > 0 {
		upds = append(upds, &tg.UpdateDeleteChannelMessages{
			ChannelID: tgChID,
			Messages:  delTGIDs,
			Pts:       chPts,
			PtsCount:  1,
		})
		if len(notifyUIDs) > 0 {
			g.pushUpdatesToUsers(notifyUIDs, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: upds,
					Date:    int(time.Now().Unix()),
				}
			})
		}
	}
	if g.hub != nil {
		evPayload, _ := json.Marshal(map[string]any{
			"channel_id":   gid,
			"channel_type": models.ChannelTypeGroup,
			"actor_uid":    me.UID,
			"clear_all":    maxID <= 0,
			"tg_msg_ids":   delTGIDs,
			"origin":       "mtproto",
		})
		if !canPhysicalDelete {
			if len(notifyUIDs) > 0 {
				g.hub.PushToUIDs(notifyUIDs, wshub.Event{
					Type:        "history.cleared",
					ChannelID:   gid,
					ChannelType: models.ChannelTypeGroup,
					FromUID:     me.UID,
					Payload:     evPayload,
					Timestamp:   time.Now().UnixMilli(),
				})
			}
		} else {
			g.hub.PushToGroupOnline(gid, "", wshub.Event{
				Type:        "history.cleared",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     me.UID,
				Payload:     evPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	return chPts, 1, upds, nil
}

func (g *Gateway) collectChannelTGMsgIDsForDelete(ctx context.Context, viewerUID, channelKey string, channelType uint8, maxTotal int) []int {
	if maxTotal <= 0 {
		maxTotal = 5000
	}
	const pageSize = 200
	seen := make(map[int]struct{}, 256)
	delTGIDs := make([]int, 0, 256)
	var beforeTS *time.Time
	for len(delTGIDs) < maxTotal {
		var batch []models.AuditMessage
		var err error
		if viewerUID != "" {
			batch, err = g.store.ListChannelMessagesKeysetForViewer(ctx, viewerUID, channelKey, channelType, beforeTS, nil, pageSize)
		} else {
			batch, err = g.store.ListChannelMessagesKeyset(ctx, channelKey, channelType, beforeTS, nil, pageSize)
		}
		if err != nil || len(batch) == 0 {
			break
		}
		var oldest time.Time
		for i := range batch {
			em := &batch[i]
			if oldest.IsZero() || em.CreatedAt.Before(oldest) {
				oldest = em.CreatedAt
			}
			tid := em.TGMsgID
			if tid <= 0 {
				tid = g.idMap.LookupMsgID(em.MessageID)
			}
			if tid > 0 {
				if _, dup := seen[tid]; !dup {
					seen[tid] = struct{}{}
					delTGIDs = append(delTGIDs, tid)
					if len(delTGIDs) >= maxTotal {
						break
					}
				}
			}
		}
		if len(batch) < pageSize || oldest.IsZero() {
			break
		}
		if beforeTS != nil && !oldest.Before(*beforeTS) {
			break
		}
		tsCopy := oldest
		beforeTS = &tsCopy
	}
	return delTGIDs
}

func (g *Gateway) emitChannelPrefSyncWS(uid string, pref *models.ChannelPref) {
	if g == nil || g.hub == nil || uid == "" || pref == nil {
		return
	}
	var muteUntil int64
	if pref.MuteUntil != nil && !pref.MuteUntil.IsZero() {
		muteUntil = pref.MuteUntil.Unix()
	}
	payload, _ := json.Marshal(map[string]any{
		"channel_id":    pref.ChannelID,
		"channel_type":  pref.ChannelType,
		"is_pinned":     pref.IsPinned,
		"is_archived":   pref.IsArchived,
		"is_muted":      pref.IsMuted,
		"mute_until":    muteUntil,
		"marked_unread": pref.MarkedUnread,
		"origin":        "mtproto",
	})
	g.hub.PushToUIDs([]string{uid}, wshub.Event{
		Type:        "channel.pref_updated",
		ChannelID:   pref.ChannelID,
		ChannelType: pref.ChannelType,
		FromUID:     uid,
		TargetUID:   uid,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
}


