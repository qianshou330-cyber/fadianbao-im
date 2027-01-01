package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const helpTestRequestTypeID uint32 = 0xc0e202f7

func privacyKeyName(k tg.InputPrivacyKeyClass) string {
	switch k.(type) {
	case *tg.InputPrivacyKeyStatusTimestamp:
		return "lastSeen"
	case *tg.InputPrivacyKeyPhoneNumber:
		return "phoneNumber"
	case *tg.InputPrivacyKeyAddedByPhone:
		return "addedByPhone"
	case *tg.InputPrivacyKeyProfilePhoto:
		return "profilePhoto"
	case *tg.InputPrivacyKeyForwards:
		return "forwards"
	case *tg.InputPrivacyKeyChatInvite:
		return "chatInvite"
	case *tg.InputPrivacyKeyPhoneCall:
		return "phoneCall"
	case *tg.InputPrivacyKeyPhoneP2P:
		return "phoneP2P"
	case *tg.InputPrivacyKeyVoiceMessages:
		return "voiceMessages"
	case *tg.InputPrivacyKeyAbout:
		return "bio"
	case *tg.InputPrivacyKeyBirthday:
		return "birthday"
	case *tg.InputPrivacyKeyStarGiftsAutoSave:
		return "starGiftsAutoSave"
	case *tg.InputPrivacyKeyNoPaidMessages:
		return "noPaidMessages"
	case *tg.InputPrivacyKeySavedMusic:
		return "savedMusic"
	default:
		return "other"
	}
}

func (g *Gateway) tgPrivacyRulesFromModel(ctx context.Context, rule models.PrivacyRule, viewerUID string) ([]tg.PrivacyRuleClass, []tg.UserClass) {
	var out []tg.PrivacyRuleClass
	var users []tg.UserClass
	seenUsers := map[string]struct{}{}
	addUser := func(uid string) int64 {
		if uid == "" {
			return 0
		}
		if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
			tu := g.mapUser(ctx, u, viewerUID, false)
			if _, ok := seenUsers[uid]; !ok {
				seenUsers[uid] = struct{}{}
				users = append(users, tu)
			}
			return tu.ID
		}
		return g.idMap.UserID(ctx, g.store, uid)
	}

	if len(rule.AllowUserIDs) > 0 {
		ids := make([]int64, 0, len(rule.AllowUserIDs))
		for _, uid := range rule.AllowUserIDs {
			if id := addUser(uid); id > 0 {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			out = append(out, &tg.PrivacyValueAllowUsers{Users: ids})
		}
	}
	if len(rule.BlockUserIDs) > 0 {
		ids := make([]int64, 0, len(rule.BlockUserIDs))
		for _, uid := range rule.BlockUserIDs {
			if id := addUser(uid); id > 0 {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			out = append(out, &tg.PrivacyValueDisallowUsers{Users: ids})
		}
	}
	switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
	case "contacts":
		out = append(out, &tg.PrivacyValueAllowContacts{})
	case "nobody":
		out = append(out, &tg.PrivacyValueDisallowAll{})
	default:
		out = append(out, &tg.PrivacyValueAllowAll{})
	}
	return out, users
}

func (g *Gateway) modelPrivacyRuleFromTG(ctx context.Context, me *models.User, rules []tg.InputPrivacyRuleClass) models.PrivacyRule {
	const maxPrivacyUsersPerRule = 200
	res := models.PrivacyRule{Visibility: "everybody"}
	seenAllow := map[string]struct{}{}
	seenBlock := map[string]struct{}{}
	for _, r := range rules {
		switch v := r.(type) {
		case *tg.InputPrivacyValueAllowAll:
			res.Visibility = "everybody"
		case *tg.InputPrivacyValueAllowContacts:
			res.Visibility = "contacts"
		case *tg.InputPrivacyValueDisallowAll:
			if res.Visibility != "contacts" {
				res.Visibility = "nobody"
			}
		case *tg.InputPrivacyValueAllowUsers:
			for _, in := range v.Users {
				if len(res.AllowUserIDs) >= maxPrivacyUsersPerRule {
					break
				}
				if uid, _, err := g.checkUserAccessHash(ctx, me, in); err == nil && uid != "" {
					if _, dup := seenAllow[uid]; !dup {
						seenAllow[uid] = struct{}{}
						res.AllowUserIDs = append(res.AllowUserIDs, uid)
					}
				}
			}
		case *tg.InputPrivacyValueDisallowUsers:
			for _, in := range v.Users {
				if len(res.BlockUserIDs) >= maxPrivacyUsersPerRule {
					break
				}
				if uid, _, err := g.checkUserAccessHash(ctx, me, in); err == nil && uid != "" {
					if _, dup := seenBlock[uid]; !dup {
						seenBlock[uid] = struct{}{}
						res.BlockUserIDs = append(res.BlockUserIDs, uid)
					}
				}
			}
		}
	}
	return res
}

func (g *Gateway) handleSystemRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.HelpGetConfigRequestTypeID:
		var req tg.HelpGetConfigRequest
		_ = req.Decode(r.buf)
		now := int(time.Now().Unix())
		linkDomain := g.cfg.LinkDomain()
		updPrefix := "https://cdn." + linkDomain + "/downloads/tdesktop"
		if dlBase := strings.TrimRight(strings.TrimSpace(g.cfg.DownloadsCDNBaseURL), "/"); dlBase != "" && strings.HasPrefix(strings.ToLower(dlBase), "https://") {
			if strings.HasSuffix(strings.ToLower(dlBase), "/downloads/tdesktop") {
				updPrefix = dlBase
			} else {
				updPrefix = dlBase + "/downloads/tdesktop"
			}
		}
		thisDC := g.sessionDC(r)
		type dcHostPort struct {
			host string
			port int
		}
		seenAddr := make(map[string]struct{}, 8)
		ordered := make([]dcHostPort, 0, 8)
		routeEPs := g.currentRouteEndpoints()
		sort.SliceStable(routeEPs, func(i, j int) bool {
			return routeEPs[i].Priority < routeEPs[j].Priority
		})
		for _, ep := range routeEPs {
			host := strings.TrimSpace(ep.MTProtoHost)
			if host == "" || ep.MTProtoPort <= 0 {
				continue
			}
			k := fmt.Sprintf("%s:%d", host, ep.MTProtoPort)
			if _, dup := seenAddr[k]; dup {
				continue
			}
			seenAddr[k] = struct{}{}
			ordered = append(ordered, dcHostPort{host: host, port: ep.MTProtoPort})
		}
		if strings.TrimSpace(g.publicHost) != "" && g.publicPort > 0 {
			k := fmt.Sprintf("%s:%d", g.publicHost, g.publicPort)
			if _, dup := seenAddr[k]; !dup {
				ordered = append(ordered, dcHostPort{host: g.publicHost, port: g.publicPort})
			}
		}
		dcOptions := make([]tg.DCOption, 0, len(ordered)*5)
		for _, ep := range ordered {
			for dc := 1; dc <= 5; dc++ {
				dcOptions = append(dcOptions, tg.DCOption{
					ID:        dc,
					IPAddress: ep.host,
					Port:      ep.port,
					Static:    true,
				})
			}
		}
		revokeLimit := 86400 * 365
		revokePmLimit := 86400 * 365
		revokePmInbox := false
		if settings, err := g.store.GetSettings(r.ctx); err == nil {
			mode := models.EffectiveAntiRecallMode(settings)
			isAdmin := false
			if uid := r.session.getUserUID(); uid != "" {
				if u, uErr := g.store.GetUserByUID(r.ctx, uid); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
					isAdmin = true
				}
			}
			if mode == models.AntiRecallModeHideMemberRevoke && !isAdmin {
				revokeLimit = 0
				revokePmLimit = 0
				revokePmInbox = false
			} else if isAdmin || mode == models.AntiRecallModeAllowNormal {
				revokePmInbox = true
			}
		}
		cfg := &tg.Config{
			Date:                    now,
			Expires:                 now + 3600,
			TestMode:                false,
			ThisDC:                  thisDC,
			DCOptions:               dcOptions,
			DCTxtDomainName:         linkDomain,
			ChatSizeMax:             50000,
			MegagroupSizeMax:        50000,
			ForwardedCountMax:       100,
			OnlineUpdatePeriodMs:    120000,
			OfflineBlurTimeoutMs:    5000,
			OfflineIdleTimeoutMs:    30000,
			OnlineCloudTimeoutMs:    300000,
			NotifyCloudDelayMs:      30000,
			NotifyDefaultDelayMs:    1500,
			PushChatPeriodMs:        60000,
			PushChatLimit:           2,
			EditTimeLimit:           86400 * 365,
			RevokeTimeLimit:         revokeLimit,
			RevokePmTimeLimit:       revokePmLimit,
			RevokePmInbox:           revokePmInbox,
			RatingEDecay:            2419200,
			StickersRecentLimit:     50,
			ChannelsReadMediaPeriod: 604800,
			CallReceiveTimeoutMs:    20000,
			CallRingTimeoutMs:       90000,
			CallConnectTimeoutMs:    30000,
			CallPacketTimeoutMs:     10000,
			MeURLPrefix:             "https://" + linkDomain + "/u/",
			AutoupdateURLPrefix:     updPrefix,
			CaptionLengthMax:        api.MaxMediaCaptionRunes,
			MessageLengthMax:        api.MaxMessageTextRunes,
			WebfileDCID:             thisDC,
			SuggestedLangCode:       "zh-hans",
			LangPackVersion:         fdbLangPackVersion,
			BaseLangPackVersion:     fdbLangPackVersion,
		}
		cfg.SetGifSearchUsername("gif")
		return cfg, true, nil

	case tg.HelpGetAppConfigRequestTypeID:
		var req tg.HelpGetAppConfigRequest
		_ = req.Decode(r.buf)
		return g.buildAppConfig(r), true, nil

	case tg.HelpGetNearestDCRequestTypeID:
		var req tg.HelpGetNearestDCRequest
		_ = req.Decode(r.buf)
		thisDC := g.sessionDC(r)
		return &tg.NearestDC{Country: "CN", ThisDC: thisDC, NearestDC: thisDC}, true, nil

	case tg.HelpGetCountriesListRequestTypeID:
		var req tg.HelpGetCountriesListRequest
		_ = req.Decode(r.buf)
		return &tg.HelpCountriesList{
			Hash: 1,
			Countries: []tg.HelpCountry{
				{
					ISO2:        "CN",
					DefaultName: "China",
					Name:        "中国大陆",
					CountryCodes: []tg.HelpCountryCode{
						{CountryCode: "86", Patterns: []string{"XXX XXXX XXXX"}},
					},
				},
			},
		}, true, nil

	case tg.HelpGetTermsOfServiceUpdateRequestTypeID:
		var req tg.HelpGetTermsOfServiceUpdateRequest
		_ = req.Decode(r.buf)
		return &tg.HelpTermsOfServiceUpdateEmpty{Expires: int(time.Now().Unix()) + 86400}, true, nil

	case tg.HelpGetPromoDataRequestTypeID:
		var req tg.HelpGetPromoDataRequest
		_ = req.Decode(r.buf)
		return &tg.HelpPromoDataEmpty{Expires: int(time.Now().Unix()) + 86400}, true, nil

	case tg.HelpGetPremiumPromoRequestTypeID:
		var req tg.HelpGetPremiumPromoRequest
		_ = req.Decode(r.buf)
		return &tg.HelpPremiumPromo{
			StatusText: "发电报商业版已包含全部核心加密通讯功能",
		}, true, nil

	case tg.HelpGetPeerColorsRequestTypeID:
		var req tg.HelpGetPeerColorsRequest
		_ = req.Decode(r.buf)
		return &tg.HelpPeerColors{Hash: 1, Colors: []tg.HelpPeerColorOption{}}, true, nil

	case tg.HelpGetPeerProfileColorsRequestTypeID:
		var req tg.HelpGetPeerProfileColorsRequest
		_ = req.Decode(r.buf)
		return &tg.HelpPeerColors{Hash: 1, Colors: []tg.HelpPeerColorOption{}}, true, nil

	case tg.HelpGetSupportRequestTypeID:
		var req tg.HelpGetSupportRequest
		_ = req.Decode(r.buf)
		return nil, true, tgerr.New(400, "SUPPORT_UNAVAILABLE")

	case tg.HelpGetInviteTextRequestTypeID:
		var req tg.HelpGetInviteTextRequest
		_ = req.Decode(r.buf)
		return &tg.HelpInviteText{Message: "欢迎使用发电报私有加密即时通讯"}, true, nil

	case tg.HelpGetAppUpdateRequestTypeID:
		var req tg.HelpGetAppUpdateRequest
		_ = req.Decode(r.buf)
		return &tg.HelpNoAppUpdate{}, true, nil

	case tg.HelpSaveAppLogRequestTypeID:
		var req tg.HelpSaveAppLogRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case tg.HelpGetTimezonesListRequestTypeID:
		var req tg.HelpGetTimezonesListRequest
		_ = req.Decode(r.buf)
		return &tg.HelpTimezonesList{
			Hash: 1,
			Timezones: []tg.Timezone{
				{ID: "Asia/Shanghai", Name: "中国标准时间", UtcOffset: 28800},
			},
		}, true, nil

	// LangPack (Full embedded Simplified Chinese zh-hans for tdesktop; non-clobbering empty delta for ios/android)
	case tg.LangpackGetLanguagesRequestTypeID:
		var req tg.LangpackGetLanguagesRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackLanguageVector{Elems: []tg.LangPackLanguage{fdbZhHansLangForDomain(g.cfg.LinkDomain()), fdbEnLangForDomain(g.cfg.LinkDomain())}}, true, nil

	case 0x800fd57d: // Legacy Android no-arg langpack.getLanguages
		_, _ = r.buf.ID()
		return &tg.LangPackLanguageVector{Elems: []tg.LangPackLanguage{fdbZhHansLangForDomain(g.cfg.LinkDomain()), fdbEnLangForDomain(g.cfg.LinkDomain())}}, true, nil

	case tg.PremiumGetBoostsStatusRequestTypeID:
		var req tg.PremiumGetBoostsStatusRequest
		_ = req.Decode(r.buf)
		res := &tg.PremiumBoostsStatus{Level: 1, Boosts: 1, CurrentLevelBoosts: 0}
		res.SetNextLevelBoosts(1)
		return res, true, nil

	case tg.PremiumGetMyBoostsRequestTypeID:
		var req tg.PremiumGetMyBoostsRequest
		_ = req.Decode(r.buf)
		return &tg.PremiumMyBoosts{}, true, nil

	case tg.MessagesGetOnlinesRequestTypeID:
		var req tg.MessagesGetOnlinesRequest
		_ = req.Decode(r.buf)
		onlines := 0
		if me, authErr := g.requireAuth(r); authErr == nil && me != nil {
			if rp, pErr := g.resolveInputPeer(r.ctx, me, req.Peer); pErr == nil && rp != nil {
				if rp.ChannelType == models.ChannelTypeGroup {
					uids := g.groupMemberUIDs(r.ctx, rp.TargetID, nil)
					for _, uid := range uids {
						if g.isUserOnline(uid) {
							onlines++
						}
					}
				} else if rp.TargetID != "" && g.isUserOnline(rp.TargetID) {
					onlines = 1
				}
			}
			if onlines == 0 && g.isUserOnline(me.UID) {
				onlines = 1
			}
		}
		return &tg.ChatOnlines{Onlines: onlines}, true, nil

	case tg.MessagesGetSavedHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSavedHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return &tg.MessagesMessages{}, true, nil
		}
		savedKey := auditChannelKey(me.UID, me.UID, models.ChannelTypePerson)
		meTGID := g.idMap.UserID(r.ctx, g.store, me.UID)
		savedRP := &resolvedPeer{
			TargetID:    me.UID,
			ChannelKey:  savedKey,
			ChannelType: models.ChannelTypePerson,
			TGPeer:      &tg.PeerUser{UserID: meTGID},
		}
		var filterSavedPeerKey string
		if req.Peer != nil {
			switch req.Peer.(type) {
			case *tg.InputPeerEmpty, *tg.InputPeerSelf:
			default:
				if peerRP, pErr := g.resolveInputPeer(r.ctx, me, req.Peer); pErr == nil && peerRP != nil {
					if peerRP.ChannelType == models.ChannelTypeGroup {
						filterSavedPeerKey = "c:" + peerRP.TargetID
					} else if peerRP.TargetID != "" && peerRP.TargetID != me.UID {
						filterSavedPeerKey = "u:" + peerRP.TargetID
					}
				}
			}
		}
		if filterSavedPeerKey == "" {
			histReq := &tg.MessagesGetHistoryRequest{
				Peer:       &tg.InputPeerSelf{},
				OffsetID:   req.OffsetID,
				OffsetDate: req.OffsetDate,
				AddOffset:  req.AddOffset,
				Limit:      req.Limit,
				MaxID:      req.MaxID,
				MinID:      req.MinID,
				Hash:       req.Hash,
			}
			res, hErr := g.handleMessagesGetHistory(r.ctx, me, savedRP, histReq)
			if hErr != nil {
				return nil, true, hErr
			}
			return res, true, nil
		}
		// Filter saved messages forwarded from a specific user or channel/group peer
		limit := req.Limit
		if limit <= 0 || limit > 100 {
			limit = 40
		}
		settings, _ := g.store.GetSettings(r.ctx)
		excludeRecalled := !g.shouldRetainRecalledForViewer(r.ctx, settings, me.UID)
		rawMsgs, _, qErr := g.store.ListChannelMessagesByTGID(r.ctx, models.TGHistoryQuery{
			ChannelID:       savedKey,
			ChannelType:     models.ChannelTypePerson,
			OffsetID:        req.OffsetID,
			OffsetDate:      req.OffsetDate,
			MaxID:           req.MaxID,
			MinID:           req.MinID,
			Limit:           500,
			ViewerUID:       me.UID,
			ExcludeRecalled: excludeRecalled,
		})
		if qErr != nil {
			return nil, true, tgerr.New(500, "INTERNAL")
		}
		matched := make([]models.AuditMessage, 0, len(rawMsgs))
		for i := range rawMsgs {
			if savedMessagePeerKey(rawMsgs[i].PayloadJSON, me.UID) != filterSavedPeerKey {
				continue
			}
			matched = append(matched, rawMsgs[i])
		}
		totalMatched := len(matched)
		startIdx := 0
		if req.AddOffset > 0 {
			startIdx = req.AddOffset
			if startIdx > len(matched) {
				startIdx = len(matched)
			}
		}
		endIdx := startIdx + limit
		if endIdx > len(matched) {
			endIdx = len(matched)
		}
		page := matched[startIdx:endIdx]
		if req.Hash != 0 {
			var acc uint64
			for i := range page {
				acc = combineInt64Hash(acc, uint64(uint32(page[i].TGMsgID)))
			}
			if int64(acc) == req.Hash {
				return &tg.MessagesMessagesNotModified{Count: totalMatched}, true, nil
			}
		}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		userMap := map[int64]*tg.User{meTG.ID: meTG}
		chatMap := map[int64]*tg.Channel{}
		bc := g.newAuditMessageBatchCtx(r.ctx, me.UID)
		out := make([]tg.MessageClass, 0, len(page))
		for i := range page {
			m, us, cs := g.mapAuditMessageClassWithBatch(r.ctx, &page[i], me.UID, bc)
			collectUsersAndChats(userMap, chatMap, us, cs)
			g.ensureMessageClassPeersPopulated(r.ctx, me.UID, m, userMap, chatMap)
			out = append(out, m)
		}
		if totalMatched > len(out) || startIdx > 0 {
			sliceRes := &tg.MessagesMessagesSlice{
				Count:    totalMatched,
				Messages: out,
				Chats:    mapValuesChats(chatMap),
				Users:    mapValuesUsers(userMap),
			}
			sliceRes.SetOffsetIDOffset(startIdx)
			return sliceRes, true, nil
		}
		return &tg.MessagesMessages{
			Messages: out,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}, true, nil

	case tg.MessagesGetMessagesReactionsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetMessagesReactionsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !g.canReadChannel(r.ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		cappedIDs := capDedupIntIDs(req.ID, maxMTProtoBatchIDs)
		goMsgIDs := make([]string, 0, len(cappedIDs))
		tgByGoID := make(map[string]int, len(cappedIDs))
		for _, mid := range cappedIDs {
			if goID := g.idMap.ResolveGoMsgID(mid); goID != "" {
				goMsgIDs = append(goMsgIDs, goID)
				tgByGoID[goID] = mid
			}
		}
		var upds []tg.UpdateClass
		userMap := map[int64]*tg.User{}
		if len(goMsgIDs) > 0 && g.store != nil {
			reactByMsg, _ := g.store.GetReactionsForMessages(r.ctx, goMsgIDs)
			for _, goID := range goMsgIDs {
				reacts := reactByMsg[goID]
				if len(reacts) == 0 {
					continue
				}
				results := make([]tg.ReactionCount, 0, len(reacts))
				var recentReacts []tg.MessagePeerReaction
				for emo, uids := range reacts {
					if len(uids) == 0 {
						continue
					}
					rc := tg.ReactionCount{
						Reaction: &tg.ReactionEmoji{Emoticon: emo},
						Count:    len(uids),
					}
					for i, u := range uids {
						if u == me.UID {
							rc.SetChosenOrder(i)
						}
						if len(recentReacts) < 3 {
							uTGID := g.idMap.UserID(r.ctx, g.store, u)
							recentReacts = append(recentReacts, tg.MessagePeerReaction{
								PeerID:   &tg.PeerUser{UserID: uTGID},
								Reaction: &tg.ReactionEmoji{Emoticon: emo},
								Date:     int(time.Now().Unix()),
							})
							if userObj, uErr := g.store.GetUserByUID(r.ctx, u); uErr == nil && userObj != nil {
								tu := g.mapUser(r.ctx, userObj, me.UID, u == me.UID)
								userMap[tu.ID] = tu
							}
						}
					}
					results = append(results, rc)
				}
				if len(results) > 0 {
					mr := tg.MessageReactions{Results: results}
					if len(recentReacts) > 0 {
						mr.SetRecentReactions(recentReacts)
					}
					upds = append(upds, &tg.UpdateMessageReactions{
						Peer:      rp.TGPeer,
						MsgID:     tgByGoID[goID],
						Reactions: mr,
					})
				}
			}
		}
		return &tg.Updates{
			Updates: upds,
			Users:   mapValuesUsers(userMap),
			Date:    int(time.Now().Unix()),
		}, true, nil

	case tg.ContactsGetBirthdaysRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.ContactsGetBirthdaysRequest
		_ = req.Decode(r.buf)
		if g.store == nil {
			return &tg.ContactsContactBirthdays{}, true, nil
		}
		contacts, err := g.store.ListContacts(r.ctx, me.UID)
		if err != nil || len(contacts) == 0 {
			return &tg.ContactsContactBirthdays{}, true, nil
		}
		isAdmin := models.IsAdminRole(me.Role)
		outContacts := make([]tg.ContactBirthday, 0, len(contacts))
		userMap := map[int64]*tg.User{}
		seen := make(map[string]struct{}, len(contacts))
		for _, c := range contacts {
			if c.UID == "" || c.UID == me.UID {
				continue
			}
			if _, dup := seen[c.UID]; dup {
				continue
			}
			seen[c.UID] = struct{}{}
			u, uErr := g.store.GetUserByUID(r.ctx, c.UID)
			if uErr != nil || u == nil || strings.TrimSpace(u.Birthday) == "" {
				continue
			}
			if !isAdmin && g.store.IsBlocked(r.ctx, u.UID, me.UID) {
				continue
			}
			if rules := g.getUserPrivacyCached(r.ctx, u.UID); rules != nil {
				if rule, hasRule := rules["birthday"]; hasRule {
					cp := rule
					isReverseContact := g.store.HasContact(r.ctx, u.UID, me.UID)
					if !evalPrivacyRule(me, u, isReverseContact, &cp) {
						continue
					}
				}
			}
			bParts := strings.Split(strings.TrimSpace(u.Birthday), "-")
			if len(bParts) != 3 {
				continue
			}
			yr, _ := strconv.Atoi(bParts[0])
			mo, _ := strconv.Atoi(bParts[1])
			dy, _ := strconv.Atoi(bParts[2])
			if mo < 1 || mo > 12 || dy < 1 || dy > 31 {
				continue
			}
			bday := tg.Birthday{Day: dy, Month: mo}
			if yr >= 1900 && yr <= 2100 {
				bday.SetYear(yr)
			}
			tu := g.mapUser(r.ctx, u, me.UID, false)
			userMap[tu.ID] = tu
			outContacts = append(outContacts, tg.ContactBirthday{
				ContactID: tu.ID,
				Birthday:  bday,
			})
		}
		return &tg.ContactsContactBirthdays{
			Contacts: outContacts,
			Users:    mapValuesUsers(userMap),
		}, true, nil

	case tg.AccountGetWebBrowserSettingsRequestTypeID:
		var req tg.AccountGetWebBrowserSettingsRequest
		_ = req.Decode(r.buf)
		return &tg.AccountWebBrowserSettings{Hash: 1}, true, nil

	case tg.LangpackGetLanguageRequestTypeID:
		var req tg.LangpackGetLanguageRequest
		_ = req.Decode(r.buf)
		return fdbLangByCodeForDomain(req.LangCode, g.cfg.LinkDomain()), true, nil

	case tg.LangpackGetLangPackRequestTypeID:
		var req tg.LangpackGetLangPackRequest
		_ = req.Decode(r.buf)
		return buildLangPackResponseForDomain(req.LangPack, req.LangCode, g.cfg.LinkDomain()), true, nil

	case 0x9ab5c58e: // Android legacy langpack.getLangPack#9ab5c58e lang_code:string
		if err := r.buf.ConsumeID(0x9ab5c58e); err != nil {
			return nil, true, err
		}
		langCode, err := r.buf.String()
		if err != nil {
			return nil, true, err
		}
		lp := "android"
		if r.session != nil {
			r.session.mu.Lock()
			if strings.TrimSpace(r.session.LangPack) != "" {
				lp = r.session.LangPack
			}
			r.session.mu.Unlock()
		}
		return buildLangPackResponseForDomain(lp, langCode, g.cfg.LinkDomain()), true, nil

	case tg.LangpackGetStringsRequestTypeID:
		var req tg.LangpackGetStringsRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackStringClassVector{Elems: fdbLangStringsForPackForDomain(req.LangPack, req.LangCode, req.Keys, g.cfg.LinkDomain())}, true, nil

	case 0x2e1ee318: // Android legacy langpack.getStrings#2e1ee318 lang_code:string keys:Vector<string>
		if err := r.buf.ConsumeID(0x2e1ee318); err != nil {
			return nil, true, err
		}
		langCode, err := r.buf.String()
		if err != nil {
			return nil, true, err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return nil, true, err
		}
		if n < 0 || n > 500 {
			return nil, true, tgerr.New(400, "INPUT_FETCH_ERROR")
		}
		keys := make([]string, 0, n)
		for i := 0; i < n; i++ {
			k, kErr := r.buf.String()
			if kErr != nil {
				return nil, true, kErr
			}
			keys = append(keys, k)
		}
		lp := "android"
		if r.session != nil {
			r.session.mu.Lock()
			if strings.TrimSpace(r.session.LangPack) != "" {
				lp = r.session.LangPack
			}
			r.session.mu.Unlock()
		}
		return &tg.LangPackStringClassVector{Elems: fdbLangStringsForPackForDomain(lp, langCode, keys, g.cfg.LinkDomain())}, true, nil

	case tg.LangpackGetDifferenceRequestTypeID:
		var req tg.LangpackGetDifferenceRequest
		_ = req.Decode(r.buf)
		return buildLangPackDifferenceResponseForDomain(req.LangPack, req.LangCode, req.FromVersion, g.cfg.LinkDomain()), true, nil

	// Account / UI bootstrap RPCs invoked immediately by Telegram Desktop/Mobile after login
	case tg.AccountGetNotifySettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetNotifySettingsRequest
		_ = req.Decode(r.buf)
		res := &tg.PeerNotifySettings{}
		res.SetShowPreviews(true)
		res.SetSilent(false)
		nowTime := time.Now()
		if g.store != nil {
			switch p := req.Peer.(type) {
			case *tg.InputNotifyPeer:
				if rp, err := g.resolveInputPeer(r.ctx, me, p.Peer); err == nil {
					pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
					if pref.MuteUntil != nil && !pref.MuteUntil.IsZero() {
						if pref.MuteUntil.After(nowTime) {
							res.SetSilent(true)
							res.SetMuteUntil(int(pref.MuteUntil.Unix()))
						} else {
							res.SetSilent(false)
						}
					} else if pref.IsMuted {
						res.SetSilent(true)
						res.SetMuteUntil(2147483647)
					} else {
						res.SetSilent(false)
					}
				}
			case *tg.InputNotifyUsers:
				if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
					res.SetShowPreviews(ns.Private.ShowPreviews)
					effectiveMuted := ns.Private.MuteUntil > int(nowTime.Unix()) || (ns.Private.MuteUntil == 0 && ns.Private.Silent)
					res.SetSilent(effectiveMuted)
					if ns.Private.MuteUntil > int(nowTime.Unix()) {
						res.SetMuteUntil(ns.Private.MuteUntil)
					}
				}
			case *tg.InputNotifyChats:
				if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
					res.SetShowPreviews(ns.Group.ShowPreviews)
					effectiveMuted := ns.Group.MuteUntil > int(nowTime.Unix()) || (ns.Group.MuteUntil == 0 && ns.Group.Silent)
					res.SetSilent(effectiveMuted)
					if ns.Group.MuteUntil > int(nowTime.Unix()) {
						res.SetMuteUntil(ns.Group.MuteUntil)
					}
				}
			case *tg.InputNotifyBroadcasts:
				if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
					res.SetShowPreviews(ns.Channels.ShowPreviews)
					effectiveMuted := ns.Channels.MuteUntil > int(nowTime.Unix()) || (ns.Channels.MuteUntil == 0 && ns.Channels.Silent)
					res.SetSilent(effectiveMuted)
					if ns.Channels.MuteUntil > int(nowTime.Unix()) {
						res.SetMuteUntil(ns.Channels.MuteUntil)
					}
				}
			}
		}
		return res, true, nil

	case tg.AccountUpdateNotifySettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountUpdateNotifySettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		now := int(time.Now().Unix())
		var syncNotifyPeer tg.NotifyPeerClass
		peerNS := tg.PeerNotifySettings{}
		showPrev, hasShowPrev := req.Settings.GetShowPreviews()
		silentVal, hasSilent := req.Settings.GetSilent()
		muteUntilVal, hasMuteUntil := req.Settings.GetMuteUntil()
		switch p := req.Peer.(type) {
		case *tg.InputNotifyPeer:
			if rp, err := g.resolveInputPeer(r.ctx, me, p.Peer); err == nil {
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				if hasMuteUntil {
					if muteUntilVal > now {
						pref.IsMuted = true
						ts := time.Unix(int64(muteUntilVal), 0)
						pref.MuteUntil = &ts
					} else {
						pref.IsMuted = hasSilent && silentVal
						pref.MuteUntil = nil
					}
				} else if hasSilent {
					pref.IsMuted = silentVal
					if !silentVal {
						pref.MuteUntil = nil
					}
				}
				_ = g.store.UpsertChannelPref(r.ctx, pref)
				g.emitChannelPrefSyncWS(me.UID, &pref)
				peerNS.SetShowPreviews(!hasShowPrev || showPrev)
				peerNS.SetSilent(pref.IsMuted)
				if pref.MuteUntil != nil && pref.MuteUntil.Unix() > int64(now) {
					peerNS.SetMuteUntil(int(pref.MuteUntil.Unix()))
				} else if pref.IsMuted {
					peerNS.SetMuteUntil(2147483647)
				}
				if rp.ChannelType == models.ChannelTypeGroup {
					syncNotifyPeer = &tg.NotifyPeer{Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, rp.TargetID)}}
				} else {
					syncNotifyPeer = &tg.NotifyPeer{Peer: &tg.PeerUser{UserID: g.idMap.UserID(r.ctx, g.store, rp.TargetID)}}
				}
			}
		case *tg.InputNotifyUsers, *tg.InputNotifyChats, *tg.InputNotifyBroadcasts:
			ns, _ := g.store.GetUserNotificationSettings(r.ctx, me.UID)
			var scope models.NotificationScopeSetting
			switch req.Peer.(type) {
			case *tg.InputNotifyUsers:
				scope = ns.Private
				syncNotifyPeer = &tg.NotifyUsers{}
			case *tg.InputNotifyChats:
				scope = ns.Group
				syncNotifyPeer = &tg.NotifyChats{}
			case *tg.InputNotifyBroadcasts:
				scope = ns.Channels
				syncNotifyPeer = &tg.NotifyBroadcasts{}
			}
			if hasShowPrev {
				scope.ShowPreviews = showPrev
			}
			if hasMuteUntil {
				scope.MuteUntil = muteUntilVal
				scope.Silent = (hasSilent && silentVal) || muteUntilVal > now
			} else if hasSilent {
				scope.Silent = silentVal
				if !silentVal {
					scope.MuteUntil = 0
				}
			}
			switch req.Peer.(type) {
			case *tg.InputNotifyUsers:
				ns.Private = scope
			case *tg.InputNotifyChats:
				ns.Group = scope
			case *tg.InputNotifyBroadcasts:
				ns.Channels = scope
			}
			_ = g.store.SetUserNotificationSettings(r.ctx, me.UID, ns)
			peerNS.SetShowPreviews(scope.ShowPreviews)
			peerNS.SetSilent(scope.Silent)
			if scope.MuteUntil > 0 {
				peerNS.SetMuteUntil(scope.MuteUntil)
			}
		}
		if syncNotifyPeer != nil {
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.UpdateShort{
					Update: &tg.UpdateNotifySettings{
						Peer:           syncNotifyPeer,
						NotifySettings: peerNS,
					},
					Date: now,
				}
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountRegisterDeviceRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountRegisterDeviceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if strings.TrimSpace(req.Token) != "" && g.store != nil {
			devModel, sysVer := r.session.getDeviceInfo()
			_ = g.store.UpsertPushDeviceToken(r.ctx, &models.PushDeviceToken{
				UID:           me.UID,
				TokenType:     req.TokenType,
				Token:         strings.TrimSpace(req.Token),
				AppSandbox:    req.AppSandbox,
				Secret:        append([]byte(nil), req.Secret...),
				DeviceModel:   devModel,
				SystemVersion: sysVer,
			})
		}
		return &tg.BoolTrue{}, true, nil

	case 0x637ea878: // Legacy Android tgnet ConnectionTypePush account.registerDevice#637ea878 token_type:int token:string = Bool
		if err := r.buf.ConsumeID(0x637ea878); err != nil {
			return nil, true, err
		}
		tokenType, err := r.buf.Int()
		if err != nil {
			return nil, true, err
		}
		token, err := r.buf.String()
		if err != nil {
			return nil, true, err
		}
		// Android tgnet ConnectionTypePush sends internal socket keepalive token_type=7 immediately after DH
		// (often racing ahead of ConnectionTypeGeneric's auth.bindTempAuthKey). It never persists to DB, so
		// returning BoolTrue directly avoids spurious 401 AUTH_KEY_PERM_EMPTY -> authKeyTemp destruction loops!
		if tokenType == 7 {
			return &tg.BoolTrue{}, true, nil
		}
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if trimmedTok := strings.TrimSpace(token); trimmedTok != "" && g.store != nil {
			devModel, sysVer := r.session.getDeviceInfo()
			_ = g.store.UpsertPushDeviceToken(r.ctx, &models.PushDeviceToken{
				UID:           me.UID,
				TokenType:     tokenType,
				Token:         trimmedTok,
				DeviceModel:   devModel,
				SystemVersion: sysVer,
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountUnregisterDeviceRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountUnregisterDeviceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if strings.TrimSpace(req.Token) != "" && g.store != nil {
			_ = g.store.DeletePushDeviceToken(r.ctx, me.UID, req.TokenType, strings.TrimSpace(req.Token))
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountSaveAutoDownloadSettingsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountSaveAutoDownloadSettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountGetPrivacyRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetPrivacyRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if g.store != nil {
			if rulesMap := g.getUserPrivacyCached(r.ctx, me.UID); rulesMap != nil {
				if rule, ok := rulesMap[privacyKeyName(req.Key)]; ok {
					tgRules, users := g.tgPrivacyRulesFromModel(r.ctx, rule, me.UID)
					return &tg.AccountPrivacyRules{Rules: tgRules, Users: users}, true, nil
				}
			}
		}
		return &tg.AccountPrivacyRules{
			Rules: []tg.PrivacyRuleClass{&tg.PrivacyValueAllowAll{}},
		}, true, nil

	case tg.AccountSetPrivacyRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountSetPrivacyRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rule := g.modelPrivacyRuleFromTG(r.ctx, me, req.Rules)
		_ = g.store.SetUserPrivacyRule(r.ctx, me.UID, privacyKeyName(req.Key), rule)
		g.invalidateUserPrivacyCache(me.UID)
		tgRules, users := g.tgPrivacyRulesFromModel(r.ctx, rule, me.UID)
		if privKey := inputPrivacyKeyToTG(req.Key); privKey != nil {
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdatePrivacy{Key: privKey, Rules: tgRules}},
					Users:   users,
					Date:    nowSec,
				}
			})
		}
		return &tg.AccountPrivacyRules{Rules: tgRules, Users: users}, true, nil

	case tg.AccountGetGlobalPrivacySettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetGlobalPrivacySettingsRequest
		_ = req.Decode(r.buf)
		res := &tg.GlobalPrivacySettings{}
		if g.store != nil {
			if gp, err := g.store.GetUserGlobalPrivacy(r.ctx, me.UID); err == nil {
				res.ArchiveAndMuteNewNoncontactPeers = gp.ShouldArchiveAndMuteNewNonContact
				res.HideReadMarks = gp.ShouldHideReadMarks
			}
			ext := g.loadGlobalPrivacyExt(r.ctx, me.UID)
			res.KeepArchivedUnmuted = ext.KeepArchivedUnmuted
			res.KeepArchivedFolders = ext.KeepArchivedFolders
			res.NewNoncontactPeersRequirePremium = ext.NewNoncontactPeersRequirePremium
			res.DisplayGiftsButton = ext.DisplayGiftsButton
		}
		return res, true, nil

	case tg.AccountSetGlobalPrivacySettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountSetGlobalPrivacySettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		_ = g.store.SetUserGlobalPrivacy(r.ctx, me.UID, models.GlobalPrivacySettings{
			ShouldArchiveAndMuteNewNonContact: req.Settings.ArchiveAndMuteNewNoncontactPeers,
			ShouldHideReadMarks:               req.Settings.HideReadMarks,
		})
		_ = g.saveGlobalPrivacyExt(r.ctx, me.UID, storedGlobalPrivacyExt{
			KeepArchivedUnmuted:              req.Settings.KeepArchivedUnmuted,
			KeepArchivedFolders:              req.Settings.KeepArchivedFolders,
			NewNoncontactPeersRequirePremium: req.Settings.NewNoncontactPeersRequirePremium,
			DisplayGiftsButton:               req.Settings.DisplayGiftsButton,
		})
		res := req.Settings
		return &res, true, nil

	case tg.AccountGetContentSettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetContentSettingsRequest
		_ = req.Decode(r.buf)
		res := &tg.AccountContentSettings{SensitiveCanChange: true}
		if g.store != nil {
			if raw, kvErr := g.store.GetSystemKV(r.ctx, api.ContentSettingsKVKey(me.UID)); kvErr == nil && strings.TrimSpace(raw) != "" {
				var cs struct {
					SensitiveEnabled bool `json:"sensitive_enabled"`
				}
				if json.Unmarshal([]byte(raw), &cs) == nil {
					res.SensitiveEnabled = cs.SensitiveEnabled
				}
			}
		}
		return res, true, nil

	case tg.AccountSetContentSettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountSetContentSettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if g.store != nil {
			raw, _ := json.Marshal(map[string]any{"sensitive_enabled": req.SensitiveEnabled})
			_ = g.store.SetSystemKV(r.ctx, api.ContentSettingsKVKey(me.UID), string(raw))
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountGetContactSignUpNotificationRequestTypeID:
		var req tg.AccountGetContactSignUpNotificationRequest
		_ = req.Decode(r.buf)
		return &tg.BoolFalse{}, true, nil

	case tg.AccountGetAutoDownloadSettingsRequestTypeID:
		var req tg.AccountGetAutoDownloadSettingsRequest
		_ = req.Decode(r.buf)
		ds := tg.AutoDownloadSettings{
			PhotoSizeMax:          10 * 1024 * 1024,
			VideoSizeMax:          20 * 1024 * 1024,
			FileSizeMax:           0,
			VideoUploadMaxbitrate: 100,
		}
		return &tg.AccountAutoDownloadSettings{Low: ds, Medium: ds, High: ds}, true, nil

	case tg.AccountGetAccountTTLRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountGetAccountTTLRequest
		_ = req.Decode(r.buf)
		days := 365
		if g.store != nil {
			if d, err := g.store.GetAccountTTL(r.ctx, me.UID); err == nil && d > 0 {
				days = d
			}
		}
		return &tg.AccountDaysTTL{Days: days}, true, nil

	case tg.AccountSetAccountTTLRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountSetAccountTTLRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		days := req.TTL.Days
		if days <= 0 {
			days = 365
		}
		_ = g.store.SetAccountTTL(r.ctx, me.UID, days)
		return &tg.BoolTrue{}, true, nil

	case tg.AccountGetPasswordRequestTypeID:
		return g.handleAccountGetPassword(r)

	case tg.AccountGetPasswordSettingsRequestTypeID:
		return g.handleAccountGetPasswordSettings(r)

	case tg.AccountUpdatePasswordSettingsRequestTypeID:
		return g.handleAccountUpdatePasswordSettings(r)

	case tg.AccountGetThemesRequestTypeID:
		var req tg.AccountGetThemesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountThemes{Hash: 1}, true, nil

	case tg.AccountGetSavedRingtonesRequestTypeID:
		var req tg.AccountGetSavedRingtonesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountSavedRingtones{Hash: 1}, true, nil

	case tg.AccountGetDefaultEmojiStatusesRequestTypeID:
		var req tg.AccountGetDefaultEmojiStatusesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountEmojiStatuses{Hash: 1}, true, nil

	case tg.AccountGetReactionsNotifySettingsRequestTypeID:
		var req tg.AccountGetReactionsNotifySettingsRequest
		_ = req.Decode(r.buf)
		return &tg.ReactionsNotifySettings{
			Sound:        &tg.NotificationSoundDefault{},
			ShowPreviews: true,
		}, true, nil

	case tg.AccountGetNotifyExceptionsRequestTypeID:
		return g.handleAccountGetNotifyExceptions(r)

	case tg.MessagesGetAvailableReactionsRequestTypeID:
		var req tg.MessagesGetAvailableReactionsRequest
		_ = req.Decode(r.buf)
		return g.buildAvailableReactions(g.sessionDC(r), req.Hash), true, nil

	case tg.MessagesGetAvailableEffectsRequestTypeID:
		var req tg.MessagesGetAvailableEffectsRequest
		_ = req.Decode(r.buf)
		allowEffects := true
		if g.store != nil {
			if uid := r.session.getUserUID(); uid != "" {
				if u, uErr := g.store.GetUserByUID(r.ctx, uid); uErr == nil && u != nil {
					allowEffects = g.isFeatureAllowed(r.ctx, u, "allow_message_effects")
				} else if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil {
					allowEffects = sys.Features.AllowMessageEffects
				}
			} else if sys, sErr := g.store.GetSettings(r.ctx); sErr == nil {
				allowEffects = sys.Features.AllowMessageEffects
			}
		}
		if !allowEffects {
			return &tg.MessagesAvailableEffects{Hash: 0}, true, nil
		}
		return g.buildAvailableEffects(g.sessionDC(r), req.Hash), true, nil

	// 1-on-1 Voice/Video Calls are handled in handlers_calls.go;
	// Multi-party Group Calls (14 phone.*GroupCall RPCs) are handled in handlers_group_calls.go.

	case tg.MessagesGetDialogFiltersRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetDialogFiltersRequest
		_ = req.Decode(r.buf)
		filters := []tg.DialogFilterClass{&tg.DialogFilterDefault{}}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_folders") {
			return &tg.MessagesDialogFilters{
				TagsEnabled: false,
				Filters:     filters,
			}, true, nil
		}
		if g.store != nil {
			inviteByFolder := map[string]bool{}
			if invs, err := g.store.ListChatlistInvites(r.ctx, me.UID); err == nil {
				for _, inv := range invs {
					if inv.FolderID != "" {
						inviteByFolder[inv.FolderID] = true
					}
				}
			}
			if folders, err := g.store.ListFolders(r.ctx, me.UID); err == nil && len(folders) > 0 {
				sort.Slice(folders, func(i, j int) bool {
					if folders[i].SortOrder != folders[j].SortOrder {
						return folders[i].SortOrder < folders[j].SortOrder
					}
					return folders[i].CreatedAt.Before(folders[j].CreatedAt)
				})
				usedIDs := make(map[int]bool, len(folders))
				for _, f := range folders {
					if parsed, ok := parseMTProtoFolderID(f.ID, me.UID); ok {
						usedIDs[parsed] = true
					}
				}
				nextAutoID := 2
				for _, f := range folders {
					var fid int
					if parsed, ok := parseMTProtoFolderID(f.ID, me.UID); ok {
						fid = parsed
					} else {
						for usedIDs[nextAutoID] {
							nextAutoID++
						}
						fid = nextAutoID
						usedIDs[fid] = true
						nextAutoID++
					}
					filters = append(filters, g.buildDialogFilterClass(r.ctx, f, fid, inviteByFolder[f.ID]))
				}
			}
		}
		return &tg.MessagesDialogFilters{
			TagsEnabled: true,
			Filters:     filters,
		}, true, nil

	case tg.MessagesToggleDialogFilterTagsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_folders") {
			return nil, true, tgerr.New(403, "CHAT_FOLDERS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesToggleDialogFilterTagsRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesUpdateDialogFilterRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_folders") {
			return nil, true, tgerr.New(403, "CHAT_FOLDERS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesUpdateDialogFilterRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.ID < 2 {
			return nil, true, tgerr.New(400, "FILTER_ID_INVALID")
		}
		folderID := mtprotoFolderID(me.UID, req.ID)
		legacyFolderID := legacyMTProtoFolderID(req.ID)
		flt, hasFilter := req.GetFilter()
		if !hasFilter || flt == nil {
			_ = g.store.DeleteFolder(r.ctx, me.UID, folderID)
			_ = g.store.DeleteFolder(r.ctx, me.UID, legacyFolderID)
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateDialogFilter{ID: req.ID}},
					Date:    nowSec,
				}
			})
			if g.hub != nil {
				wsRaw, _ := json.Marshal(map[string]any{
					"folder_id": folderID,
					"action":    "deleted",
					"origin":    "mtproto",
				})
				g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
					Type:      "folders.updated",
					TargetUID: me.UID,
					Payload:   wsRaw,
					Timestamp: time.Now().UnixMilli(),
				})
			}
			return &tg.BoolTrue{}, true, nil
		}
		var title, emoticon string
		var includePeers []tg.InputPeerClass
		var meta storedDialogFilterMeta
		switch v := flt.(type) {
		case *tg.DialogFilter:
			title = strings.TrimSpace(v.Title.Text)
			emoticon = v.Emoticon
			includePeers = v.IncludePeers
			meta = storedDialogFilterMeta{
				Contacts:        v.Contacts,
				NonContacts:     v.NonContacts,
				Groups:          v.Groups,
				Broadcasts:      v.Broadcasts,
				Bots:            v.Bots,
				ExcludeMuted:    v.ExcludeMuted,
				ExcludeRead:     v.ExcludeRead,
				ExcludeArchived: v.ExcludeArchived,
				TitleNoanimate:  v.TitleNoanimate,
				PinnedPeers:     g.inputPeersToFolderItems(r.ctx, me, v.PinnedPeers),
				ExcludePeers:    g.inputPeersToFolderItems(r.ctx, me, v.ExcludePeers),
			}
			if col, hasCol := v.GetColor(); hasCol {
				meta.HasColor = true
				meta.Color = col
			}
		case *tg.DialogFilterChatlist:
			title = strings.TrimSpace(v.Title.Text)
			emoticon = v.Emoticon
			includePeers = v.IncludePeers
			meta = storedDialogFilterMeta{
				IsChatlist:     true,
				HasMyInvites:   v.HasMyInvites,
				TitleNoanimate: v.TitleNoanimate,
				PinnedPeers:    g.inputPeersToFolderItems(r.ctx, me, v.PinnedPeers),
			}
			if col, hasCol := v.GetColor(); hasCol {
				meta.HasColor = true
				meta.Color = col
			}
		case *tg.DialogFilterDefault:
			return &tg.BoolTrue{}, true, nil
		default:
			return nil, true, tgerr.New(400, "FILTER_INVALID")
		}
		if title == "" {
			title = "分组 " + strconv.Itoa(req.ID)
		}
		metaBytes, _ := json.Marshal(meta)
		filterJSON := string(metaBytes)
		exists := false
		targetID := folderID
		sortOrder := req.ID
		if folders, err := g.store.ListFolders(r.ctx, me.UID); err == nil {
			for _, f := range folders {
				if f.ID == folderID {
					exists = true
					targetID = f.ID
					sortOrder = f.SortOrder
					break
				}
				if f.ID == legacyFolderID && !exists {
					exists = true
					targetID = f.ID
					sortOrder = f.SortOrder
				}
			}
		}
		if exists {
			if err := g.store.UpdateFolder(r.ctx, me.UID, targetID, title, "", emoticon, sortOrder); err != nil {
				return nil, true, tgerr.New(500, "FILTER_UPDATE_FAILED")
			}
			if err := g.store.UpdateFolderFilterJSON(r.ctx, me.UID, targetID, filterJSON); err != nil {
				return nil, true, tgerr.New(500, "FILTER_UPDATE_FAILED")
			}
		} else {
			if err := g.store.CreateFolder(r.ctx, &models.Folder{
				ID:         targetID,
				OwnerUID:   me.UID,
				Name:       title,
				IconName:   emoticon,
				SortOrder:  sortOrder,
				FilterJSON: filterJSON,
				CreatedAt:  time.Now(),
			}); err != nil {
				return nil, true, tgerr.New(500, "FILTER_CREATE_FAILED")
			}
		}
		items := g.inputPeersToFolderItems(r.ctx, me, includePeers)
		if err := g.store.SetFolderItems(r.ctx, me.UID, targetID, items); err != nil {
			return nil, true, tgerr.New(500, "FILTER_ITEMS_SAVE_FAILED")
		}
		savedFolder := models.Folder{
			ID:         targetID,
			OwnerUID:   me.UID,
			Name:       title,
			IconName:   emoticon,
			SortOrder:  sortOrder,
			FilterJSON: filterJSON,
			Items:      items,
		}
		updFilter := &tg.UpdateDialogFilter{ID: req.ID}
		updFilter.SetFilter(g.buildDialogFilterClass(r.ctx, savedFolder, req.ID, meta.HasMyInvites))
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{updFilter},
				Date:    nowSec,
			}
		})
		if g.hub != nil {
			wsRaw, _ := json.Marshal(map[string]any{
				"folder_id": targetID,
				"action":    "updated",
				"origin":    "mtproto",
			})
			g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
				Type:      "folders.updated",
				TargetUID: me.UID,
				Payload:   wsRaw,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesUpdateDialogFiltersOrderRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_chat_folders") {
			return nil, true, tgerr.New(403, "CHAT_FOLDERS_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesUpdateDialogFiltersOrderRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		folders, _ := g.store.ListFolders(r.ctx, me.UID)
		byID := make(map[string]models.Folder, len(folders))
		for _, f := range folders {
			byID[f.ID] = f
		}
		for idx, fidNum := range req.Order {
			if f, ok := byID[mtprotoFolderID(me.UID, fidNum)]; ok {
				_ = g.store.UpdateFolder(r.ctx, me.UID, f.ID, f.Name, f.ColorHex, f.IconName, idx+1)
			} else if f, ok := byID[legacyMTProtoFolderID(fidNum)]; ok {
				_ = g.store.UpdateFolder(r.ctx, me.UID, f.ID, f.Name, f.ColorHex, f.IconName, idx+1)
			}
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDialogFilters{}},
				Date:    nowSec,
			}
		})
		if g.hub != nil {
			wsRaw, _ := json.Marshal(map[string]any{
				"action": "reordered",
				"origin": "mtproto",
			})
			g.hub.PushToUIDs([]string{me.UID}, wshub.Event{
				Type:      "folders.updated",
				TargetUID: me.UID,
				Payload:   wsRaw,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetSuggestedDialogFiltersRequestTypeID:
		var req tg.MessagesGetSuggestedDialogFiltersRequest
		_ = req.Decode(r.buf)
		return &tg.DialogFilterSuggestedVector{}, true, nil

	case tg.MessagesGetPinnedDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetPinnedDialogsRequest
		_ = req.Decode(r.buf)
		return g.buildPinnedDialogsResponse(r.ctx, me, req.FolderID), true, nil

	case tg.MessagesGetPeerSettingsRequestTypeID:
		return g.handleMessagesGetPeerSettings(r)

	case tg.MessagesGetTopReactionsRequestTypeID:
		var req tg.MessagesGetTopReactionsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetTopReactions(&req), true, nil

	case tg.MessagesGetRecentReactionsRequestTypeID:
		var req tg.MessagesGetRecentReactionsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetTopReactions(&tg.MessagesGetTopReactionsRequest{Limit: req.Limit, Hash: req.Hash}), true, nil

	case tg.MessagesGetSavedReactionTagsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetSavedReactionTagsRequest
		_ = req.Decode(r.buf)
		var out []tg.SavedReactionTag
		h := fnv.New64a()
		if g.store != nil {
			if tags, err := g.store.ListSavedReactionTags(r.ctx, me.UID); err == nil {
				for _, t := range tags {
					reaction := decodeReactionKeyR27(t.Emoji)
					item := tg.SavedReactionTag{
						Reaction: reaction,
						Count:    t.Count,
					}
					if t.Title != "" {
						item.SetTitle(t.Title)
					}
					out = append(out, item)
					_, _ = h.Write([]byte(fmt.Sprintf("%s:%s:%d;", t.Emoji, t.Title, t.Count)))
				}
			}
		}
		hashVal := int64(h.Sum64()&0x7fffffffffffffff) + 1
		if req.Hash != 0 && req.Hash == hashVal {
			return &tg.MessagesSavedReactionTagsNotModified{}, true, nil
		}
		return &tg.MessagesSavedReactionTags{Tags: out, Hash: hashVal}, true, nil

	case tg.MessagesUpdateSavedReactionTagRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesUpdateSavedReactionTagRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		emoji, ok := encodeReactionKey(req.Reaction)
		if !ok || emoji == "" {
			return nil, true, tgerr.New(400, "REACTION_INVALID")
		}
		if err := g.store.UpsertSavedReactionTag(r.ctx, me.UID, emoji, strings.TrimSpace(req.Title)); err != nil {
			return nil, true, tgerr.New(500, "TAG_UPDATE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetDefaultTagReactionsRequestTypeID:
		var req tg.MessagesGetDefaultTagReactionsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesReactions{
			Hash: 9001,
			Reactions: []tg.ReactionClass{
				&tg.ReactionEmoji{Emoticon: "👍"},
				&tg.ReactionEmoji{Emoticon: "❤️"},
				&tg.ReactionEmoji{Emoticon: "🔥"},
				&tg.ReactionEmoji{Emoticon: "⭐"},
				&tg.ReactionEmoji{Emoticon: "🎉"},
			},
		}, true, nil

	case tg.MessagesGetQuickRepliesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetQuickRepliesRequest
		_ = req.Decode(r.buf)
		if g.store == nil {
			return &tg.MessagesQuickReplies{}, true, nil
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_quick_replies") {
			return &tg.MessagesQuickReplies{}, true, nil
		}
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		qrs := make([]tg.QuickReply, 0, len(list))
		msgs := make([]tg.MessageClass, 0, len(list))
		for _, item := range list {
			sid := quickReplyShortcutID(item.ID)
			shortcut := strings.TrimSpace(item.Title)
			if shortcut == "" {
				shortcut = "qr_" + strconv.Itoa(sid)
			}
			qrs = append(qrs, tg.QuickReply{
				ShortcutID: sid,
				Shortcut:   shortcut,
				TopMessage: sid,
				Count:      1,
			})
			ts := int(item.CreatedAt.Unix())
			if ts <= 0 {
				ts = int(time.Now().Unix())
			}
			m := &tg.Message{
				ID:      sid,
				Out:     true,
				PeerID:  &tg.PeerUser{UserID: meTG.ID},
				FromID:  &tg.PeerUser{UserID: meTG.ID},
				Date:    ts,
				Message: item.Content,
			}
			m.SetQuickReplyShortcutID(sid)
			msgs = append(msgs, m)
		}
		return &tg.MessagesQuickReplies{
			QuickReplies: qrs,
			Messages:     msgs,
			Users:        []tg.UserClass{meTG},
		}, true, nil

	case tg.MessagesGetQuickReplyMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetQuickReplyMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_quick_replies") {
			return &tg.MessagesMessages{Messages: []tg.MessageClass{}, Users: []tg.UserClass{}}, true, nil
		}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		var msgs []tg.MessageClass
		for _, item := range list {
			sid := quickReplyShortcutID(item.ID)
			if req.ShortcutID > 0 && sid != req.ShortcutID {
				continue
			}
			ts := int(item.CreatedAt.Unix())
			if ts <= 0 {
				ts = int(time.Now().Unix())
			}
			m := &tg.Message{
				ID:      sid,
				Out:     true,
				PeerID:  &tg.PeerUser{UserID: meTG.ID},
				FromID:  &tg.PeerUser{UserID: meTG.ID},
				Date:    ts,
				Message: item.Content,
			}
			m.SetQuickReplyShortcutID(sid)
			msgs = append(msgs, m)
		}
		return &tg.MessagesMessages{
			Messages: msgs,
			Users:    []tg.UserClass{meTG},
		}, true, nil

	case tg.MessagesSendQuickReplyMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_quick_replies") {
			return nil, true, tgerr.New(403, "QUICK_REPLIES_DISABLED")
		}
		var req tg.MessagesSendQuickReplyMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rp, err := g.resolveInputPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if err := g.checkCanSendBase(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		var matched *models.QuickReply
		for i := range list {
			sid := quickReplyShortcutID(list[i].ID)
			if sid == req.ShortcutID {
				matched = &list[i]
				break
			}
			for _, idReq := range req.ID {
				if sid == idReq {
					matched = &list[i]
					break
				}
			}
			if matched != nil {
				break
			}
		}
		if matched == nil {
			return nil, true, tgerr.New(400, "SHORTCUT_INVALID")
		}
		if err := g.checkGroupGranularMediaAllowed(r.ctx, me, rp, "text", messageHasLinkOrTextURL(matched.Content, nil)); err != nil {
			return nil, true, err
		}
		if err := g.checkAndConsumeSlowMode(r.ctx, me, rp); err != nil {
			return nil, true, err
		}
		var randID int64
		if len(req.RandomID) > 0 {
			randID = req.RandomID[0]
		}
		msgID := uuid.NewString()
		payload := map[string]any{
			"type":          models.MsgTypeText,
			"text":          matched.Content,
			"message_id":    msgID,
			"from_uid":      me.UID,
			"from_name":     me.Nickname,
			"from_username": me.Username,
			"sent_at":       time.Now().UTC().Format(time.RFC3339),
		}
		return g.persistAndFanoutMessage(r.ctx, r.session.key(), me, rp, msgID, models.MsgTypeText, payload, randID)

	case tg.MessagesEditQuickReplyShortcutRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesEditQuickReplyShortcutRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		newShortcut := strings.TrimSpace(req.Shortcut)
		if newShortcut == "" {
			return nil, true, tgerr.New(400, "SHORTCUT_INVALID")
		}
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		for _, item := range list {
			if quickReplyShortcutID(item.ID) == req.ShortcutID {
				_ = g.store.DeleteQuickReply(r.ctx, me.UID, item.ID)
				item.Title = newShortcut
				_ = g.store.CreateQuickReply(r.ctx, &item)
				return &tg.BoolTrue{}, true, nil
			}
		}
		return nil, true, tgerr.New(400, "SHORTCUT_INVALID")

	case tg.MessagesDeleteQuickReplyShortcutRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteQuickReplyShortcutRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		for _, item := range list {
			if quickReplyShortcutID(item.ID) == req.ShortcutID {
				_ = g.store.DeleteQuickReply(r.ctx, me.UID, item.ID)
			}
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesDeleteQuickReplyMessagesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteQuickReplyMessagesRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		list, _ := g.store.ListQuickReplies(r.ctx, me.UID)
		for _, item := range list {
			sid := quickReplyShortcutID(item.ID)
			if sid == req.ShortcutID {
				_ = g.store.DeleteQuickReply(r.ctx, me.UID, item.ID)
			}
		}
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil

	case tg.MessagesGetWebPageRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetWebPageRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleMessagesGetWebPage(r.ctx, me, &req), true, nil

	case tg.MessagesGetSponsoredMessagesRequestTypeID:
		var req tg.MessagesGetSponsoredMessagesRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesSponsoredMessagesEmpty{}, true, nil

	case tg.MessagesGetShareThemeBackdropsRequestTypeID:
		var req tg.MessagesGetShareThemeBackdropsRequest
		_ = req.Decode(r.buf)
		return &tg.ShareThemeBackdrops{Hash: 1}, true, nil

	case tg.MessagesGetVoipModelsRequestTypeID:
		var req tg.MessagesGetVoipModelsRequest
		_ = req.Decode(r.buf)
		return &tg.VoipModelVector{}, true, nil

	case tg.MessagesGetTranscriptionModelsRequestTypeID:
		var req tg.MessagesGetTranscriptionModelsRequest
		_ = req.Decode(r.buf)
		return &tg.TranscriptionModelVector{}, true, nil

	case tg.MessagesGetEmojiGroupsRequestTypeID:
		var req tg.MessagesGetEmojiGroupsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetEmojiGroups(req.Hash), true, nil

	case tg.MessagesGetEmojiStickerGroupsRequestTypeID:
		var req tg.MessagesGetEmojiStickerGroupsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetEmojiGroups(req.Hash), true, nil

	case tg.MessagesGetEmojiProfilePhotoGroupsRequestTypeID:
		var req tg.MessagesGetEmojiProfilePhotoGroupsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetEmojiGroups(req.Hash), true, nil

	case tg.MessagesGetEmojiStatusGroupsRequestTypeID:
		var req tg.MessagesGetEmojiStatusGroupsRequest
		_ = req.Decode(r.buf)
		return g.handleMessagesGetEmojiGroups(req.Hash), true, nil

	case tg.MessagesGetDefaultHistoryTTLRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetDefaultHistoryTTLRequest
		_ = req.Decode(r.buf)
		return &tg.DefaultHistoryTTL{Period: g.effectiveDefaultHistoryTTL(r.ctx, me.UID)}, true, nil

	case tg.MessagesSetDefaultHistoryTTLRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_auto_delete") {
			return nil, true, tgerr.New(403, "AUTO_DELETE_DISABLED_BY_ADMIN")
		}
		var req tg.MessagesSetDefaultHistoryTTLRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		siteTTL := g.sitePrivateRetentionSec(r.ctx)
		period := req.Period
		if period < 0 {
			period = 0
		}
		if siteTTL > 0 && (period == 0 || period > siteTTL) {
			period = siteTTL
		}
		if err := g.store.SetUserDefaultHistoryTTL(r.ctx, me.UID, period); err != nil {
			return nil, true, tgerr.New(500, "TTL_UPDATE_FAILED")
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetEmojiKeywordsLanguagesRequestTypeID:
		var req tg.MessagesGetEmojiKeywordsLanguagesRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiLanguageVector{Elems: []tg.EmojiLanguage{{LangCode: "zh-hans"}}}, true, nil

	case tg.MessagesGetEmojiKeywordsRequestTypeID:
		var req tg.MessagesGetEmojiKeywordsRequest
		_ = req.Decode(r.buf)
		langCode := req.LangCode
		if langCode == "" {
			langCode = "zh-hans"
		}
		return &tg.EmojiKeywordsDifference{LangCode: langCode, Version: 1}, true, nil

	case tg.MessagesGetEmojiKeywordsDifferenceRequestTypeID:
		var req tg.MessagesGetEmojiKeywordsDifferenceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		langCode := req.LangCode
		if langCode == "" {
			langCode = "zh-hans"
		}
		return &tg.EmojiKeywordsDifference{
			LangCode:    langCode,
			FromVersion: req.FromVersion,
			Version:     1,
		}, true, nil

	// Post-login iOS / Mobile / Desktop bootstrap RPCs (prevents retryRequest loops & "正在刷新...")
	case tg.MessagesGetOldFeaturedStickersRequestTypeID:
		var req tg.MessagesGetOldFeaturedStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesFeaturedStickers{Hash: 1}, true, nil

	case tg.MessagesReceivedQueueRequestTypeID:
		var req tg.MessagesReceivedQueueRequest
		_ = req.Decode(r.buf)
		return &tg.LongVector{}, true, nil

	case tg.StoriesGetPeerMaxIDsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetPeerMaxIDsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		peers := req.ID
		if len(peers) > maxMTProtoBatchIDs {
			peers = peers[:maxMTProtoBatchIDs]
		}
		elems := make([]tg.RecentStory, len(peers))
		if g.store != nil && g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			peerUIDs := make([]string, len(peers))
			uniq := make([]string, 0, len(peers))
			seen := make(map[string]struct{}, len(peers))
			for i, p := range peers {
				rp, err := g.resolveInputPeer(r.ctx, me, p)
				if err != nil || rp.ChannelType != models.ChannelTypePerson || rp.TargetID == "" {
					continue
				}
				peerUIDs[i] = rp.TargetID
				if _, dup := seen[rp.TargetID]; !dup {
					seen[rp.TargetID] = struct{}{}
					uniq = append(uniq, rp.TargetID)
				}
			}
			if len(uniq) > 0 {
				activeMap, _ := g.store.ListUsersWithActiveStories(r.ctx, me.UID, uniq)
				for i, targetUID := range peerUIDs {
					if targetUID == "" {
						continue
					}
					if st, ok := activeMap[targetUID]; ok && st.StoryID != "" {
						if maxID := g.idMap.MsgID(st.StoryID); maxID > 0 {
							elems[i].SetMaxID(maxID)
						}
					}
				}
			}
		}
		return &tg.RecentStoryVector{Elems: elems}, true, nil

	case tg.UsersGetRequirementsToContactRequestTypeID:
		var req tg.UsersGetRequirementsToContactRequest
		_ = req.Decode(r.buf)
		elems := make([]tg.RequirementToContactClass, len(req.ID))
		for i := range elems {
			elems[i] = &tg.RequirementToContactEmpty{}
		}
		return &tg.RequirementToContactClassVector{Elems: elems}, true, nil

	case tg.AccountUpdateDeviceLockedRequestTypeID:
		var req tg.AccountUpdateDeviceLockedRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case helpTestRequestTypeID:
		_, _ = r.buf.ID()
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesGetMaskStickersRequestTypeID:
		var req tg.MessagesGetMaskStickersRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesAllStickers{Hash: 1}, true, nil

	case tg.MessagesGetPinnedSavedDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetPinnedSavedDialogsRequest
		_ = req.Decode(r.buf)
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return &tg.MessagesSavedDialogs{}, true, nil
		}
		return g.buildSavedDialogsResponse(r.ctx, me, true, false, 0, 100), true, nil

	case tg.MessagesToggleSavedDialogPinRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesToggleSavedDialogPinRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return nil, true, tgerr.New(403, "SAVED_MESSAGES_DISABLED_BY_ADMIN")
		}
		peerKey, tgPeer, pErr := g.resolveSavedDialogPeerKey(r.ctx, me, req.Peer)
		if pErr != nil || peerKey == "" {
			return nil, true, tgerr.New(400, "PEER_ID_INVALID")
		}
		aliases := savedDialogPeerKeyAliasesMT(peerKey)
		if !req.Pinned {
			var firstErr error
			for _, ak := range aliases {
				if err := g.store.SetSavedDialogPinned(r.ctx, me.UID, ak, false); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			if firstErr != nil {
				return nil, true, tgerr.New(500, "SAVED_PIN_FAILED")
			}
		} else {
			for _, ak := range aliases {
				if ak != peerKey {
					_ = g.store.SetSavedDialogPinned(r.ctx, me.UID, ak, false)
				}
			}
			if err := g.store.SetSavedDialogPinned(r.ctx, me.UID, peerKey, true); err != nil {
				return nil, true, tgerr.New(500, "SAVED_PIN_FAILED")
			}
		}
		// Maintain explicit pin order in SystemKV for deterministic ordering alongside saved_dialog_pins.
		aliasSet := make(map[string]bool, len(aliases))
		for _, ak := range aliases {
			aliasSet[ak] = true
		}
		order := g.loadSavedPinOrder(r.ctx, me.UID)
		nextOrder := make([]string, 0, len(order)+1)
		if req.Pinned {
			nextOrder = append(nextOrder, peerKey)
		}
		for _, k := range order {
			if k != "" && !aliasSet[k] {
				nextOrder = append(nextOrder, k)
			}
		}
		g.saveSavedPinOrder(r.ctx, me.UID, nextOrder)
		if tgPeer != nil {
			upd := &tg.UpdateSavedDialogPinned{
				Pinned: req.Pinned,
				Peer:   &tg.DialogPeer{Peer: tgPeer},
			}
			nowSec := int(time.Now().Unix())
			g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Date:    nowSec,
				}
			})
		}
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesReorderPinnedSavedDialogsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesReorderPinnedSavedDialogsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return nil, true, tgerr.New(403, "SAVED_MESSAGES_DISABLED_BY_ADMIN")
		}
		orderedKeys := make([]string, 0, len(req.Order))
		orderedSet := make(map[string]bool, len(req.Order))
		dialogPeers := make([]tg.DialogPeerClass, 0, len(req.Order))
		for _, inPeer := range req.Order {
			pk, tgPeer, pErr := g.resolveSavedDialogPeerKey(r.ctx, me, inPeer)
			if pErr != nil || pk == "" || orderedSet[pk] {
				continue
			}
			orderedSet[pk] = true
			orderedKeys = append(orderedKeys, pk)
			_ = g.store.SetSavedDialogPinned(r.ctx, me.UID, pk, true)
			if tgPeer != nil {
				dialogPeers = append(dialogPeers, &tg.DialogPeer{Peer: tgPeer})
			}
		}
		if req.Force {
			existing, _ := g.store.ListPinnedSavedDialogs(r.ctx, me.UID)
			for _, ex := range existing {
				if !orderedSet[ex] {
					_ = g.store.SetSavedDialogPinned(r.ctx, me.UID, ex, false)
				}
			}
		}
		g.saveSavedPinOrder(r.ctx, me.UID, orderedKeys)
		upd := &tg.UpdatePinnedSavedDialogs{}
		if len(dialogPeers) > 0 {
			upd.SetOrder(dialogPeers)
		}
		nowSec := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{me.UID}, r.session.key(), func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{upd},
				Date:    nowSec,
			}
		})
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesDeleteSavedHistoryRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesDeleteSavedHistoryRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_saved_messages") {
			return nil, true, tgerr.New(403, "SAVED_MESSAGES_DISABLED_BY_ADMIN")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_clear_history") {
			return nil, true, tgerr.New(403, "CLEAR_HISTORY_DISABLED_BY_ADMIN")
		}
		targetKey := "u:" + me.UID
		if req.Peer != nil {
			switch req.Peer.(type) {
			case *tg.InputPeerSelf, *tg.InputPeerEmpty:
				targetKey = "u:" + me.UID
			default:
				if peerRP, pErr := g.resolveInputPeer(r.ctx, me, req.Peer); pErr == nil && peerRP != nil {
					if peerRP.ChannelType == models.ChannelTypeGroup {
						targetKey = "c:" + peerRP.TargetID
					} else if peerRP.TargetID != "" {
						targetKey = "u:" + peerRP.TargetID
					}
				} else {
					return nil, true, tgerr.New(400, "PEER_ID_INVALID")
				}
			}
		}
		minDate, hasMinDate := req.GetMinDate()
		maxDate, hasMaxDate := req.GetMaxDate()
		savedKey := auditChannelKey(me.UID, me.UID, models.ChannelTypePerson)
		delTGIDs := make([]int, 0)
		seenSavedIDs := make(map[string]struct{})
		offsetID := 0
		for pageIter := 0; pageIter < 50; pageIter++ {
			rawMsgs, _, listErr := g.store.ListChannelMessagesByTGID(r.ctx, models.TGHistoryQuery{
				ChannelID:       savedKey,
				ChannelType:     models.ChannelTypePerson,
				OffsetID:        offsetID,
				Limit:           200,
				ViewerUID:       me.UID,
				ExcludeRecalled: true,
			})
			if listErr != nil || len(rawMsgs) == 0 {
				break
			}
			minPageTGID := 0
			for i := range rawMsgs {
				m := &rawMsgs[i]
				if _, dup := seenSavedIDs[m.MessageID]; dup {
					continue
				}
				seenSavedIDs[m.MessageID] = struct{}{}
				tgID := m.TGMsgID
				if tgID <= 0 {
					tgID = g.idMap.MsgID(m.MessageID)
				}
				if tgID > 0 && (minPageTGID == 0 || tgID < minPageTGID) {
					minPageTGID = tgID
				}
				if savedMessagePeerKey(m.PayloadJSON, me.UID) != targetKey {
					continue
				}
				if req.MaxID > 0 && tgID > req.MaxID {
					continue
				}
				ts := int(m.CreatedAt.Unix())
				if hasMinDate && minDate > 0 && ts < minDate {
					continue
				}
				if hasMaxDate && maxDate > 0 && ts > maxDate {
					continue
				}
				_ = g.store.HideMessageForUser(r.ctx, me.UID, savedKey, m.MessageID)
				_ = g.store.MarkMessageRecalled(r.ctx, m.MessageID, me.UID)
				if tgID > 0 {
					delTGIDs = append(delTGIDs, tgID)
				}
			}
			if len(rawMsgs) < 200 || minPageTGID <= 1 || (offsetID > 0 && minPageTGID >= offsetID) {
				break
			}
			offsetID = minPageTGID
		}
		pts := g.currentUserPts(me.UID)
		ptsCount := 0
		if len(delTGIDs) > 0 {
			ptsCount = 1
			g.pushDMUpdatesSerialized(r.ctx, []string{me.UID}, r.session.key(), func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
				pts = g.logUserPtsDelete(sessCtx, viewerUID, delTGIDs, 1)
				if !hasLive {
					return nil
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateDeleteMessages{Messages: delTGIDs, Pts: pts, PtsCount: 1}},
					Date:    int(time.Now().Unix()),
				}
			})
		}
		return &tg.MessagesAffectedHistory{
			Pts:      pts,
			PtsCount: ptsCount,
			Offset:   0,
		}, true, nil

	case tg.MessagesGetEmojiGameInfoRequestTypeID:
		var req tg.MessagesGetEmojiGameInfoRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesEmojiGameUnavailable{}, true, nil

	case tg.AccountGetRecentEmojiStatusesRequestTypeID:
		var req tg.AccountGetRecentEmojiStatusesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountEmojiStatuses{Hash: 1}, true, nil

	case tg.AccountGetChannelDefaultEmojiStatusesRequestTypeID:
		var req tg.AccountGetChannelDefaultEmojiStatusesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountEmojiStatuses{Hash: 1}, true, nil

	case tg.AccountGetCollectibleEmojiStatusesRequestTypeID:
		var req tg.AccountGetCollectibleEmojiStatusesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountEmojiStatuses{Hash: 1}, true, nil

	case tg.AccountGetDefaultProfilePhotoEmojisRequestTypeID:
		var req tg.AccountGetDefaultProfilePhotoEmojisRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiList{Hash: 1}, true, nil

	case tg.AccountGetDefaultGroupPhotoEmojisRequestTypeID:
		var req tg.AccountGetDefaultGroupPhotoEmojisRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiList{Hash: 1}, true, nil

	case tg.AccountGetDefaultBackgroundEmojisRequestTypeID:
		var req tg.AccountGetDefaultBackgroundEmojisRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiList{Hash: 1}, true, nil

	case tg.AccountGetChannelRestrictedStatusEmojisRequestTypeID:
		var req tg.AccountGetChannelRestrictedStatusEmojisRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiList{Hash: 1}, true, nil

	case tg.AccountSetContactSignUpNotificationRequestTypeID:
		var req tg.AccountSetContactSignUpNotificationRequest
		_ = req.Decode(r.buf)
		return &tg.BoolTrue{}, true, nil

	case tg.AccountSetReactionsNotifySettingsRequestTypeID:
		var req tg.AccountSetReactionsNotifySettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		res := req.Settings
		return &res, true, nil

	case tg.StoriesGetAllReadPeerStoriesRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.StoriesGetAllReadPeerStoriesRequest
		_ = req.Decode(r.buf)
		now := int(time.Now().Unix())
		var upds []tg.UpdateClass
		if g.store != nil && g.isFeatureAllowed(r.ctx, me, "allow_stories") {
			readMap, _ := g.store.ListReadPeerStories(r.ctx, me.UID)
			for ownerUID, maxStoryID := range readMap {
				if ownerUID == "" || maxStoryID == "" {
					continue
				}
				maxID := g.idMap.MsgID(maxStoryID)
				if maxID <= 0 {
					continue
				}
				upds = append(upds, &tg.UpdateReadStories{
					Peer:  &tg.PeerUser{UserID: g.idMap.UserID(r.ctx, g.store, ownerUID)},
					MaxID: maxID,
				})
			}
		}
		return &tg.Updates{Updates: upds, Date: now}, true, nil

	case tg.StoriesGetAlbumsRequestTypeID:
		var req tg.StoriesGetAlbumsRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesAlbums{Hash: 1}, true, nil

	case tg.PaymentsGetStarsStatusRequestTypeID:
		var req tg.PaymentsGetStarsStatusRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsStarsStatus{Balance: &tg.StarsAmount{Amount: 0}}, true, nil

	case tg.PaymentsGetStarGiftActiveAuctionsRequestTypeID:
		var req tg.PaymentsGetStarGiftActiveAuctionsRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsStarGiftActiveAuctions{}, true, nil

	case tg.PaymentsGetSavedStarGiftsRequestTypeID:
		var req tg.PaymentsGetSavedStarGiftsRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsSavedStarGifts{}, true, nil
	}
	return nil, false, nil
}

func quickReplyShortcutID(qrID string) int {
	return int(fnvPositive64("qr", qrID, 900_000, 1000))
}

// mtprotoTTLFromDays maps retention days to Telegram's canonical MTProto TTL period seconds.
// Telegram Desktop divides by 31*86400 (2678400s) to display months, so 30*86400 (2592000s)
// renders as "0月"! Mapping 28..31 days to 31*86400 fixes the "0月" UI bug while keeping
// actual DB retention cleanup strictly at the exact configured day count.
func mtprotoTTLFromDays(days int) int {
	if days <= 0 {
		return 0
	}
	if days >= 28 && days <= 31 {
		return 31 * 86400 // 2678400 -> tdesktop displays "1月"
	}
	if days > 31 && days < 365 {
		months := (days + 15) / 30
		if months < 1 {
			months = 1
		}
		return months * 31 * 86400
	}
	if days >= 365 {
		return 365 * 86400
	}
	return days * 86400
}

func (g *Gateway) sitePrivateRetentionSec(ctx context.Context) int {
	days := 30
	if g.store != nil {
		if sys, err := g.store.GetSettings(ctx); err == nil && sys.PrivateMessageRetentionDays > 0 {
			days = sys.PrivateMessageRetentionDays
		}
	}
	return mtprotoTTLFromDays(days)
}

func (g *Gateway) effectiveDefaultHistoryTTL(ctx context.Context, uid string) int {
	siteTTL := g.sitePrivateRetentionSec(ctx)
	if uid != "" && g.store != nil {
		if p, err := g.store.GetUserDefaultHistoryTTL(ctx, uid); err == nil && p > 0 {
			if p >= 28*86400 && p <= 30*86400 {
				p = 31 * 86400
			}
			if siteTTL <= 0 || p <= siteTTL {
				return p
			}
		}
	}
	return siteTTL
}

type builtinEffectDef struct {
	ID       int64
	Emoticon string
	DocID    int64
}

var builtinEffects = []builtinEffectDef{
	{ID: 5104841245755180586, Emoticon: "❤️", DocID: 900104},
	{ID: 5104841245755180587, Emoticon: "🎉", DocID: 900316},
	{ID: 5104841245755180588, Emoticon: "🔥", DocID: 900314},
	{ID: 5104841245755180589, Emoticon: "👍", DocID: 900611},
	{ID: 5104841245755180590, Emoticon: "⭐", DocID: 900313},
	{ID: 5104841245755180591, Emoticon: "💎", DocID: 900106},
}

func (g *Gateway) buildAvailableEffects(dcID int, reqHash int) tg.MessagesAvailableEffectsClass {
	const effectsHash = 900406
	if reqHash == effectsHash {
		return &tg.MessagesAvailableEffectsNotModified{}
	}
	effects := make([]tg.AvailableEffect, 0, len(builtinEffects))
	docs := make([]tg.DocumentClass, 0, len(builtinEffects))
	seenDocs := make(map[int64]bool, len(builtinEffects))
	for _, ef := range builtinEffects {
		item, ok := builtinStickerByID[ef.DocID]
		if !ok {
			continue
		}
		ae := tg.AvailableEffect{
			PremiumRequired: false,
			ID:              ef.ID,
			Emoticon:        ef.Emoticon,
			EffectStickerID: item.DocID,
		}
		ae.SetEffectAnimationID(item.DocID)
		effects = append(effects, ae)
		if !seenDocs[item.DocID] {
			seenDocs[item.DocID] = true
			docs = append(docs, g.buildStickerDocument(item, dcID))
		}
	}
	return &tg.MessagesAvailableEffects{
		Hash:      effectsHash,
		Effects:   effects,
		Documents: docs,
	}
}

func (g *Gateway) buildAppConfig(r *reqCtx) *tg.HelpAppConfig {
	settings, err := g.store.GetSettings(r.ctx)
	if err != nil {
		settings = storeDefaultSettings()
	}
	f := settings.Features
	userRole := models.RoleMember
	isAdmin := false
	usernameLocked := false
	adminInviteCode := ""
	if uid := r.session.getUserUID(); uid != "" {
		if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil {
			userRole = u.Role
			if models.IsAdminRole(u.Role) {
				isAdmin = true
				if inv, err := g.store.EnsureAdminInviteCode(r.ctx, u.UID); err == nil && inv != nil {
					adminInviteCode = inv.Code
				}
			} else {
				usernameLocked = isEffectiveUsernameLocked(u)
			}
		}
	}
	bypass := isAdmin && settings.AdminBypassFlags
	flagBool := func(v bool) bool {
		if bypass {
			return true
		}
		return v
	}
	voicePolicy := models.EffectiveVoiceCallPolicy(settings)
	canInitiateVoice := models.CanInitiateVoiceCall(settings, userRole)
	canReceiveAdminCall := models.CanReceiveAdminVoiceCall(settings)

	insecureHosts := api.CollectMiniAppInsecureHosts(r.ctx, g.store)
	insecureHostValues := make([]tg.JSONValueClass, 0, len(insecureHosts))
	for _, h := range insecureHosts {
		insecureHostValues = append(insecureHostValues, &tg.JSONString{Value: h})
	}
	miniAppRouteEntries := []tg.JSONObjectValue{}
	if g.store != nil && flagBool(f.AllowMiniApps) {
		var viewerUser *models.User
		if uid := r.session.getUserUID(); uid != "" {
			viewerUser, _ = g.store.GetUserByUID(r.ctx, uid)
		}
		var apps []models.MiniApp
		if viewerUser != nil {
			apps = g.visibleMiniAppsForUser(r.ctx, viewerUser)
		} else if allApps, aErr := g.store.ListMiniApps(r.ctx, true); aErr == nil {
			for _, a := range allApps {
				if a.Enabled && a.Visibility != "admin_only" {
					apps = append(apps, a)
				}
			}
		}
		for _, a := range apps {
			routeMode := strings.TrimSpace(a.RouteMode)
			if routeMode == "" {
				if a.UseCompatProxy {
					routeMode = "proxy_only"
				} else {
					routeMode = "enterprise_first"
				}
			}
			hostedURL := ""
			if a.HostingMode == "oss_static" && a.CurrentPkgVersion > 0 {
				hostedURL = g.resolveMiniAppSandboxURL(fmt.Sprintf("/api/v1/mini-apps/%d/hosted/v%d/index.html", a.ID, a.CurrentPkgVersion))
			}
			botID := a.BotID
			if botID <= 0 {
				botID = miniAppBotID(a.ID)
			}
			openMode := strings.ToLower(strings.TrimSpace(a.OpenMode))
			if openMode == "" {
				openMode = "inline_webview"
			}
			miniAppRouteEntries = append(miniAppRouteEntries, tg.JSONObjectValue{
				Key: strconv.FormatInt(a.ID, 10),
				Value: &tg.JSONObject{Value: []tg.JSONObjectValue{
					{Key: "id", Value: &tg.JSONNumber{Value: float64(a.ID)}},
					{Key: "url", Value: &tg.JSONString{Value: g.resolveMiniAppLaunchURL(&a)}},
					{Key: "fallback_url", Value: &tg.JSONString{Value: g.resolveMiniAppSandboxURL(a.FallbackURL)}},
					{Key: "route_mode", Value: &tg.JSONString{Value: routeMode}},
					{Key: "open_mode", Value: &tg.JSONString{Value: openMode}},
					{Key: "hosted_url", Value: &tg.JSONString{Value: hostedURL}},
					{Key: "pinned_ssl_sha256", Value: &tg.JSONString{Value: strings.ToLower(strings.TrimSpace(a.PinnedSSLSHA256))}},
					{Key: "allow_insecure_ssl", Value: &tg.JSONBool{Value: a.AllowInsecureSSL}},
					{Key: "bot_id", Value: &tg.JSONNumber{Value: float64(botID)}},
					{Key: "bot_username", Value: &tg.JSONString{Value: strings.TrimSpace(a.BotUsername)}},
				}},
			})
		}
	}

	maxUploadMB := g.cfg.MaxUploadMB
	if maxUploadMB <= 0 {
		maxUploadMB = 500
	}
	maxFileParts := float64(maxUploadMB * 2) // 512KB per MTProto big file part
	antiRecallMode := models.EffectiveAntiRecallMode(settings)

	cdnBase, cdnURLs, directOSS := g.effectiveMediaCDNConfig(r.ctx)
	cdnURLVals := make([]tg.JSONValueClass, 0, len(cdnURLs))
	for _, u := range cdnURLs {
		cdnURLVals = append(cdnURLVals, &tg.JSONString{Value: u})
	}
	resolvedLogoURL := strings.TrimSpace(settings.LoginLogoTgsURL)
	if strings.HasPrefix(resolvedLogoURL, "/uploads/branding/") && cdnBase != "" {
		resolvedLogoURL = cdnBase + resolvedLogoURL
	}

	directUploadBaseURL := cdnBase
	if directUploadBaseURL == "" {
		directUploadBaseURL = strings.TrimRight(strings.TrimSpace(g.cfg.PublicAPIURL), "/")
	}
	if directUploadBaseURL == "" {
		directUploadBaseURL = "https://cdn." + g.cfg.LinkDomain()
	}
	directUploadToken := ""
	if r != nil && r.session != nil {
		if uid := r.session.getUserUID(); uid != "" && g.apiSrv != nil {
			_, _, _, _, _, _, dbSid := r.session.getClientMeta()
			if dbSid == "" {
				if permID := g.permKeyForAuthKey(r.session.AuthKeyID64); permID != 0 {
					dbSid = mtSessionIDForPermKey(permID)
				}
			}
			directUploadToken = g.apiSrv.IssueDirectUploadToken(uid, dbSid)
		}
	}
	directUploadEnabled := models.EffectiveDirectOSSUploadEnabled(settings)
	diceEmojis := []tg.JSONValueClass{}
	if flagBool(f.AllowDiceGames) {
		diceEmojis = []tg.JSONValueClass{
			&tg.JSONString{Value: "🎲"},
			&tg.JSONString{Value: "🎯"},
			&tg.JSONString{Value: "🏀"},
			&tg.JSONString{Value: "⚽"},
			&tg.JSONString{Value: "🎳"},
			&tg.JSONString{Value: "🎰"},
		}
	}

	eff := models.EffectiveFeatureFlagsForRole(settings, userRole)
	aiComposeEnabled := eff.AllowAITools && models.HasEffectiveAIConfig(settings)
	items := []tg.JSONObjectValue{
		{Key: "mtproto_engine_rust_disabled", Value: &tg.JSONBool{Value: true}},
		{Key: "premium_purchase_blocked", Value: &tg.JSONBool{Value: true}},
		{Key: "stargifts_blocked", Value: &tg.JSONBool{Value: true}},
		{Key: "stars_purchase_blocked", Value: &tg.JSONBool{Value: true}},
		{Key: "giveaway_gifts_purchase_available", Value: &tg.JSONBool{Value: false}},
		{Key: "ai_compose_enabled", Value: &tg.JSONBool{Value: aiComposeEnabled}},
		{Key: "passkeys_account_passkeys_max", Value: &tg.JSONNumber{Value: 0}},
		{Key: "settings_display_passkeys", Value: &tg.JSONBool{Value: false}},
		{Key: "wallet_enabled", Value: &tg.JSONBool{Value: false}},
		{Key: "news_feed", Value: &tg.JSONString{Value: "disabled"}},
		{Key: "rich_message_posting", Value: &tg.JSONString{Value: "disabled"}},
		{Key: "poll_answers_max", Value: &tg.JSONNumber{Value: float64(api.MaxPollOptions)}},
		{Key: "chat_participant_rank_length_max", Value: &tg.JSONNumber{Value: float64(models.MaxMemberRankRunes)}},
		{Key: "welcome_messages_max", Value: &tg.JSONNumber{Value: float64(models.MaxWelcomeMessagesPerGroup)}},
		{Key: "ephemeral_welcome_messages_max", Value: &tg.JSONNumber{Value: float64(models.MaxWelcomeMessagesPerGroup)}},
		{Key: "aicompose_tone_title_length_max", Value: &tg.JSONNumber{Value: float64(models.MaxAIComposeToneTitleRunes)}},
		{Key: "aicompose_tone_prompt_length_max", Value: &tg.JSONNumber{Value: float64(models.MaxAIComposeTonePromptRunes)}},
		{Key: "aicompose_tone_examples_num", Value: &tg.JSONNumber{Value: float64(models.AIComposeToneExamplesNum)}},
		{Key: "aicompose_tone_saved_limit_default", Value: &tg.JSONNumber{Value: float64(models.MaxAIComposeTonesPerUser)}},
		{Key: "aicompose_tone_saved_limit_premium", Value: &tg.JSONNumber{Value: float64(models.MaxAIComposeTonesPerUser)}},
		{Key: "dialog_filters_enabled", Value: &tg.JSONBool{Value: flagBool(f.AllowChatFolders)}},
		{Key: "getfile_experimental_params", Value: &tg.JSONBool{Value: true}},
		{Key: "keep_alive_service", Value: &tg.JSONBool{Value: true}},
		{Key: "background_connection", Value: &tg.JSONBool{Value: true}},
		{Key: "contact_note_length_limit", Value: &tg.JSONNumber{Value: 256}},
		{Key: "todo_items_max", Value: &tg.JSONNumber{Value: 30}},
		{Key: "todo_title_length_max", Value: &tg.JSONNumber{Value: 128}},
		{Key: "todo_item_length_max", Value: &tg.JSONNumber{Value: 256}},
		{Key: "upload_max_fileparts_default", Value: &tg.JSONNumber{Value: maxFileParts}},
		{Key: "upload_max_fileparts_premium", Value: &tg.JSONNumber{Value: maxFileParts}},
		// S2: Official interactive dice/game animations (empty when allow_dice_games=false)
		{Key: "emojies_send_dice", Value: &tg.JSONArray{Value: diceEmojis}},
		// S4 + Round 28 Decision #5: Free Enterprise Premium Unlocked Quotas (no paid subscription required)
		{Key: "dialogs_pinned_limit_default", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialogs_pinned_limit_premium", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialogs_folder_pinned_limit_default", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialogs_folder_pinned_limit_premium", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialog_filters_limit_default", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialog_filters_limit_premium", Value: &tg.JSONNumber{Value: 20}},
		{Key: "dialog_filters_chats_limit_default", Value: &tg.JSONNumber{Value: 200}},
		{Key: "dialog_filters_chats_limit_premium", Value: &tg.JSONNumber{Value: 200}},
		{Key: "pm_read_date_expire_period", Value: &tg.JSONNumber{Value: 604800}},
		{Key: "caption_length_limit_default", Value: &tg.JSONNumber{Value: api.MaxMediaCaptionRunes}},
		{Key: "caption_length_limit_premium", Value: &tg.JSONNumber{Value: api.MaxMediaCaptionRunes}},
		{Key: "message_length_limit_default", Value: &tg.JSONNumber{Value: api.MaxMessageTextRunes}},
		{Key: "message_length_limit_premium", Value: &tg.JSONNumber{Value: api.MaxMessageTextRunes}},
		{Key: "about_length_limit_default", Value: &tg.JSONNumber{Value: 140}},
		{Key: "about_length_limit_premium", Value: &tg.JSONNumber{Value: 140}},
		{Key: "reactions_user_max_default", Value: &tg.JSONNumber{Value: 3}},
		{Key: "reactions_user_max_premium", Value: &tg.JSONNumber{Value: 3}},
		{Key: "saved_gifs_limit_default", Value: &tg.JSONNumber{Value: 400}},
		{Key: "saved_gifs_limit_premium", Value: &tg.JSONNumber{Value: 400}},
		{Key: "stickers_faved_limit_default", Value: &tg.JSONNumber{Value: 15}},
		{Key: "stickers_faved_limit_premium", Value: &tg.JSONNumber{Value: 15}},
		{Key: "chatlists_joined_limit_default", Value: &tg.JSONNumber{Value: 20}},
		{Key: "chatlists_joined_limit_premium", Value: &tg.JSONNumber{Value: 20}},
		{Key: "channels_limit_default", Value: &tg.JSONNumber{Value: 500}},
		{Key: "channels_limit_premium", Value: &tg.JSONNumber{Value: 500}},
		// Round 16: Stories Native Activation & Commercial Controls
		{Key: "stories_posting", Value: &tg.JSONString{Value: func() string {
			if flagBool(f.AllowStories) {
				return "enabled"
			}
			return "disabled"
		}()}},
		{Key: "stories_entities", Value: &tg.JSONString{Value: "enabled"}},
		{Key: "story_caption_length_limit_default", Value: &tg.JSONNumber{Value: models.MaxStoryCaptionRunes}},
		{Key: "story_caption_length_limit_premium", Value: &tg.JSONNumber{Value: models.MaxStoryCaptionRunes}},
		{Key: "story_expiring_limit_default", Value: &tg.JSONNumber{Value: 50}},
		{Key: "story_expiring_limit_premium", Value: &tg.JSONNumber{Value: 50}},
		{Key: "stories_sent_weekly_limit_default", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryDailyLimit(settings) * 7)}},
		{Key: "stories_sent_weekly_limit_premium", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryDailyLimit(settings) * 7)}},
		{Key: "stories_sent_monthly_limit_default", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryDailyLimit(settings) * 30)}},
		{Key: "stories_sent_monthly_limit_premium", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryDailyLimit(settings) * 30)}},
		{Key: "stories_suggested_reactions_limit_default", Value: &tg.JSONNumber{Value: 5}},
		{Key: "stories_suggested_reactions_limit_premium", Value: &tg.JSONNumber{Value: 5}},
		{Key: "stories_stealth_cooldown_period", Value: &tg.JSONNumber{Value: 0}},
		{Key: "stories_stealth_past_period", Value: &tg.JSONNumber{Value: 0}},
		{Key: "stories_stealth_future_period", Value: &tg.JSONNumber{Value: 0}},
		{Key: "fdb_story_daily_limit", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryDailyLimit(settings))}},
		{Key: "fdb_story_max_video_sec", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryMaxVideoSec(settings))}},
		{Key: "fdb_story_archive_retention_days", Value: &tg.JSONNumber{Value: float64(models.EffectiveStoryArchiveRetentionDays(settings))}},
		{Key: "fdb_story_default_noforwards", Value: &tg.JSONBool{Value: settings.StoryDefaultNoForwards}},

		{Key: "fdb_brand", Value: &tg.JSONString{Value: "发电报"}},
		{Key: "fdb_version", Value: &tg.JSONString{Value: models.ServerVersion}},
		{Key: "fdb_media_cdn_base_url", Value: &tg.JSONString{Value: cdnBase}},
		{Key: "fdb_media_cdn_urls", Value: &tg.JSONArray{Value: cdnURLVals}},
		{Key: "fdb_media_cdn_direct_oss_enabled", Value: &tg.JSONBool{Value: directOSS}},
		{Key: "fdb_direct_upload_enabled", Value: &tg.JSONBool{Value: directUploadEnabled}},
		{Key: "fdb_oss_upload_accelerated", Value: &tg.JSONBool{Value: strings.TrimSpace(settings.OSSUploadEndpoint) != ""}},
		{Key: "fdb_direct_upload_base_url", Value: &tg.JSONString{Value: directUploadBaseURL}},
		{Key: "fdb_direct_upload_min_bytes", Value: &tg.JSONNumber{Value: float64(api.DirectUploadMinBytes)}},
		{Key: "fdb_direct_upload_chunk_bytes", Value: &tg.JSONNumber{Value: 4194304}},
		{Key: "fdb_direct_upload_concurrency", Value: &tg.JSONNumber{Value: float64(api.DirectUploadDefaultConcurrency)}},
		{Key: "fdb_direct_upload_token", Value: &tg.JSONString{Value: directUploadToken}},
		{Key: "fdb_is_admin", Value: &tg.JSONBool{Value: isAdmin}},
		{Key: "fdb_username_locked", Value: &tg.JSONBool{Value: usernameLocked}},
		{Key: "fdb_username_one_time_only", Value: &tg.JSONBool{Value: true}},
		{Key: "fdb_admin_invite_code", Value: &tg.JSONString{Value: adminInviteCode}},
		{Key: "fdb_registration_mode", Value: &tg.JSONString{Value: settings.RegistrationMode}},
		{Key: "fdb_sms_register_enabled", Value: &tg.JSONBool{Value: api.IsSMSRegisterRequired(settings, g.cfg)}},
		{Key: "fdb_group_retention_days", Value: &tg.JSONNumber{Value: float64(settings.GroupMessageRetentionDays)}},
		{Key: "fdb_private_retention_days", Value: &tg.JSONNumber{Value: float64(settings.PrivateMessageRetentionDays)}},
		{Key: "fdb_login_logo_tgs_url", Value: &tg.JSONString{Value: resolvedLogoURL}},
		{Key: "fdb_miniapp_insecure_hosts", Value: &tg.JSONArray{Value: insecureHostValues}},
		{Key: "fdb_miniapp_routes", Value: &tg.JSONObject{Value: miniAppRouteEntries}},
		{Key: "fdb_voice_call_policy", Value: &tg.JSONString{Value: voicePolicy}},
		{Key: "fdb_allow_incoming_admin_call", Value: &tg.JSONBool{Value: canReceiveAdminCall}},
		{Key: "fdb_anti_recall_mode", Value: &tg.JSONString{Value: antiRecallMode}},
		{Key: "fdb_anti_recall_policy", Value: &tg.JSONString{Value: settings.AntiRecallPolicy}},

		// Full 59 Enterprise Feature Flags (live-synced via UpdateConfig; global non-bypass flags have no blind admin bypass)
		{Key: "fdb_allow_send_image", Value: &tg.JSONBool{Value: flagBool(f.AllowSendImage)}},
		{Key: "fdb_allow_send_original_image", Value: &tg.JSONBool{Value: flagBool(f.AllowSendOriginalImage)}},
		{Key: "fdb_allow_send_file", Value: &tg.JSONBool{Value: flagBool(f.AllowSendFile)}},
		{Key: "fdb_allow_send_voice", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVoice)}},
		{Key: "fdb_allow_send_video", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVideo)}},
		{Key: "fdb_allow_stickers_and_gif", Value: &tg.JSONBool{Value: flagBool(f.AllowStickersAndGIF)}},
		{Key: "fdb_allow_link_preview", Value: &tg.JSONBool{Value: flagBool(f.AllowLinkPreview)}},
		{Key: "fdb_allow_voice_call", Value: &tg.JSONBool{Value: canInitiateVoice}},
		{Key: "fdb_allow_video_call", Value: &tg.JSONBool{Value: f.AllowVideoCall}},
		{Key: "fdb_allow_screen_share", Value: &tg.JSONBool{Value: flagBool(f.AllowScreenShare)}},
		{Key: "fdb_allow_typing_indicator", Value: &tg.JSONBool{Value: flagBool(f.AllowTypingIndicator)}},
		{Key: "fdb_allow_online_presence", Value: &tg.JSONBool{Value: flagBool(f.AllowOnlinePresence)}},
		{Key: "fdb_allow_read_receipts", Value: &tg.JSONBool{Value: flagBool(f.AllowReadReceipts)}},
		{Key: "fdb_allow_reactions", Value: &tg.JSONBool{Value: flagBool(f.AllowReactions)}},
		{Key: "fdb_allow_add_contact", Value: &tg.JSONBool{Value: flagBool(f.AllowAddContact)}},
		{Key: "fdb_allow_create_group", Value: &tg.JSONBool{Value: flagBool(f.AllowCreateGroup)}},
		{Key: "fdb_allow_create_channel", Value: &tg.JSONBool{Value: flagBool(f.AllowCreateChannel)}},
		{Key: "fdb_allow_polls", Value: &tg.JSONBool{Value: flagBool(f.AllowCreatePoll)}},
		{Key: "fdb_allow_create_poll", Value: &tg.JSONBool{Value: flagBool(f.AllowCreatePoll)}},
		{Key: "fdb_allow_forum_topics", Value: &tg.JSONBool{Value: flagBool(f.AllowForumTopics)}},
		{Key: "fdb_allow_message_edit", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageEdit)}},
		{Key: "fdb_allow_recall", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageRecall)}},
		{Key: "fdb_allow_message_recall", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageRecall)}},
		{Key: "fdb_allow_forward", Value: &tg.JSONBool{Value: flagBool(f.AllowForwardMessages)}},
		{Key: "fdb_allow_forward_messages", Value: &tg.JSONBool{Value: flagBool(f.AllowForwardMessages)}},
		{Key: "fdb_allow_auto_delete", Value: &tg.JSONBool{Value: flagBool(f.AllowAutoDelete)}},
		{Key: "fdb_allow_user_register", Value: &tg.JSONBool{Value: f.AllowUserRegister}},
		{Key: "fdb_global_protect_content", Value: &tg.JSONBool{Value: !bypass && f.GlobalProtectContent}},
		{Key: "fdb_allow_multi_account", Value: &tg.JSONBool{Value: flagBool(f.AllowMultiAccount)}},
		{Key: "fdb_allow_gif_search", Value: &tg.JSONBool{Value: flagBool(f.AllowGIFSearch)}},
		{Key: "fdb_allow_message_translate", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageTranslate)}},
		{Key: "fdb_allow_user_reports", Value: &tg.JSONBool{Value: flagBool(f.AllowUserReports)}},
		{Key: "fdb_allow_group_join_requests", Value: &tg.JSONBool{Value: flagBool(f.AllowGroupJoinRequests)}},
		{Key: "fdb_allow_multi_invites", Value: &tg.JSONBool{Value: flagBool(f.AllowMultiInvites)}},
		{Key: "fdb_allow_group_call", Value: &tg.JSONBool{Value: f.AllowGroupCall}},
		{Key: "fdb_allow_stories", Value: &tg.JSONBool{Value: flagBool(f.AllowStories)}},
		{Key: "fdb_allow_todo_lists", Value: &tg.JSONBool{Value: flagBool(f.AllowTodoLists)}},
		{Key: "fdb_allow_quick_replies", Value: &tg.JSONBool{Value: flagBool(f.AllowQuickReplies)}},
		{Key: "fdb_allow_shared_folders", Value: &tg.JSONBool{Value: flagBool(f.AllowSharedFolders)}},
		{Key: "fdb_allow_channel_stats", Value: &tg.JSONBool{Value: flagBool(f.AllowChannelStats)}},
		{Key: "fdb_allow_stranger_dm", Value: &tg.JSONBool{Value: flagBool(f.AllowStrangerDM)}},
		{Key: "fdb_allow_change_profile", Value: &tg.JSONBool{Value: flagBool(f.AllowChangeProfile)}},
		{Key: "fdb_allow_change_avatar", Value: &tg.JSONBool{Value: flagBool(f.AllowChangeAvatar)}},
		{Key: "fdb_allow_change_username", Value: &tg.JSONBool{Value: flagBool(f.AllowChangeUsername)}},
		{Key: "fdb_allow_view_group_members", Value: &tg.JSONBool{Value: flagBool(f.AllowViewGroupMembers)}},
		{Key: "fdb_allow_group_invite_link", Value: &tg.JSONBool{Value: flagBool(f.AllowGroupInviteLink)}},
		{Key: "fdb_allow_pin_messages", Value: &tg.JSONBool{Value: flagBool(f.AllowPinMessages)}},
		{Key: "fdb_allow_clear_history", Value: &tg.JSONBool{Value: flagBool(f.AllowClearHistory)}},
		{Key: "fdb_allow_saved_messages", Value: &tg.JSONBool{Value: flagBool(f.AllowSavedMessages)}},
		{Key: "fdb_allow_global_search", Value: &tg.JSONBool{Value: flagBool(f.AllowGlobalSearch)}},
		{Key: "fdb_allow_media_download", Value: &tg.JSONBool{Value: flagBool(f.AllowMediaDownload)}},
		{Key: "fdb_enable_screenshot_notify", Value: &tg.JSONBool{Value: models.EffectiveEnableScreenshotNotify(settings)}},
		// Round 26: 10 new flags (50..59)
		{Key: "fdb_allow_voice_transcription", Value: &tg.JSONBool{Value: f.AllowVoiceTranscription}},
		{Key: "fdb_allow_mini_apps", Value: &tg.JSONBool{Value: flagBool(f.AllowMiniApps)}},
		{Key: "fdb_allow_message_effects", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageEffects)}},
		{Key: "fdb_allow_scheduled_messages", Value: &tg.JSONBool{Value: flagBool(f.AllowScheduledMessages)}},
		{Key: "fdb_allow_video_avatar", Value: &tg.JSONBool{Value: flagBool(f.AllowVideoAvatar)}},
		{Key: "fdb_allow_video_notes", Value: &tg.JSONBool{Value: flagBool(f.AllowVideoNotes)}},
		{Key: "fdb_allow_dice_games", Value: &tg.JSONBool{Value: flagBool(f.AllowDiceGames)}},
		{Key: "fdb_allow_chat_folders", Value: &tg.JSONBool{Value: flagBool(f.AllowChatFolders)}},
		{Key: "fdb_allow_chat_themes", Value: &tg.JSONBool{Value: flagBool(f.AllowChatThemes)}},
		{Key: "fdb_allow_qr_login", Value: &tg.JSONBool{Value: flagBool(f.AllowQRLogin)}},
		// Round 27: 5 new flags (60..64; allow_custom_proxy is global non-bypass)
		{Key: "fdb_allow_location_share", Value: &tg.JSONBool{Value: eff.AllowLocationShare}},
		{Key: "fdb_allow_contact_share", Value: &tg.JSONBool{Value: eff.AllowContactShare}},
		{Key: "fdb_allow_custom_proxy", Value: &tg.JSONBool{Value: eff.AllowCustomProxy}},
		{Key: "fdb_allow_cloud_drafts", Value: &tg.JSONBool{Value: eff.AllowCloudDrafts}},
		{Key: "fdb_allow_channel_comments", Value: &tg.JSONBool{Value: eff.AllowChannelComments}},
		// Round 29: 6 new flags (65..70; allow_ai_tools is global non-bypass)
		{Key: "fdb_allow_welcome_messages", Value: &tg.JSONBool{Value: eff.AllowWelcomeMessages}},
		{Key: "fdb_allow_member_tags", Value: &tg.JSONBool{Value: eff.AllowMemberTags}},
		{Key: "fdb_allow_poll_extensions", Value: &tg.JSONBool{Value: eff.AllowPollExtensions}},
		{Key: "fdb_allow_repeat_scheduled", Value: &tg.JSONBool{Value: eff.AllowRepeatScheduled}},
		{Key: "fdb_allow_group_call_comments", Value: &tg.JSONBool{Value: eff.AllowGroupCallComments}},
		{Key: "fdb_allow_ai_tools", Value: &tg.JSONBool{Value: eff.AllowAITools}},
	}
	return &tg.HelpAppConfig{
		Hash:   int(time.Now().Unix()),
		Config: &tg.JSONObject{Value: items},
	}
}

func (g *Gateway) effectiveMediaCDNConfig(ctx context.Context) (baseURL string, urls []string, directOSS bool) {
	if g == nil {
		return "", nil, false
	}
	if g.apiSrv != nil {
		baseURL, urls, directOSS = g.apiSrv.EffectiveMediaCDNConfig(ctx)
		if baseURL != "" || len(urls) > 0 {
			return baseURL, urls, directOSS
		}
	}
	if g.store != nil {
		if sys, err := g.store.GetSettings(ctx); err == nil {
			for _, raw := range sys.MediaCDNURLs {
				if u := strings.TrimRight(strings.TrimSpace(raw), "/"); u != "" {
					urls = append(urls, u)
				}
			}
			directOSS = directOSS || sys.MediaCDNDirectOSSEnabled
		}
	}
	cfgBase := strings.TrimRight(strings.TrimSpace(g.cfg.MediaCDNBaseURL), "/")
	if len(urls) == 0 && cfgBase != "" {
		urls = []string{cfgBase}
	}
	if len(urls) > 0 {
		baseURL = urls[0]
	} else {
		baseURL = cfgBase
	}
	return baseURL, urls, directOSS
}

func storeDefaultSettings() models.SystemSettings {
	return store.DefaultSettings()
}

func mtprotoFolderID(uid string, filterID int) string {
	return "tgf_" + uid + "_" + strconv.Itoa(filterID)
}

func legacyMTProtoFolderID(filterID int) string {
	return "tgf_" + strconv.Itoa(filterID)
}

func parseMTProtoFolderID(folderID, uid string) (int, bool) {
	if uid != "" {
		scopedPrefix := "tgf_" + uid + "_"
		if strings.HasPrefix(folderID, scopedPrefix) {
			if n, err := strconv.Atoi(strings.TrimPrefix(folderID, scopedPrefix)); err == nil && n >= 2 {
				return n, true
			}
		}
	}
	if strings.HasPrefix(folderID, "tgf_") {
		rest := strings.TrimPrefix(folderID, "tgf_")
		if n, err := strconv.Atoi(rest); err == nil && n >= 2 {
			return n, true
		}
	}
	return 0, false
}

func inputPrivacyKeyToTG(k tg.InputPrivacyKeyClass) tg.PrivacyKeyClass {
	switch k.(type) {
	case *tg.InputPrivacyKeyStatusTimestamp:
		return &tg.PrivacyKeyStatusTimestamp{}
	case *tg.InputPrivacyKeyChatInvite:
		return &tg.PrivacyKeyChatInvite{}
	case *tg.InputPrivacyKeyPhoneCall:
		return &tg.PrivacyKeyPhoneCall{}
	case *tg.InputPrivacyKeyPhoneP2P:
		return &tg.PrivacyKeyPhoneP2P{}
	case *tg.InputPrivacyKeyForwards:
		return &tg.PrivacyKeyForwards{}
	case *tg.InputPrivacyKeyProfilePhoto:
		return &tg.PrivacyKeyProfilePhoto{}
	case *tg.InputPrivacyKeyPhoneNumber:
		return &tg.PrivacyKeyPhoneNumber{}
	case *tg.InputPrivacyKeyAddedByPhone:
		return &tg.PrivacyKeyAddedByPhone{}
	case *tg.InputPrivacyKeyVoiceMessages:
		return &tg.PrivacyKeyVoiceMessages{}
	case *tg.InputPrivacyKeyAbout:
		return &tg.PrivacyKeyAbout{}
	case *tg.InputPrivacyKeyBirthday:
		return &tg.PrivacyKeyBirthday{}
	case *tg.InputPrivacyKeyStarGiftsAutoSave:
		return &tg.PrivacyKeyStarGiftsAutoSave{}
	case *tg.InputPrivacyKeyNoPaidMessages:
		return &tg.PrivacyKeyNoPaidMessages{}
	case *tg.InputPrivacyKeySavedMusic:
		return &tg.PrivacyKeySavedMusic{}
	default:
		return nil
	}
}

type storedGlobalPrivacyExt struct {
	KeepArchivedUnmuted              bool `json:"keep_archived_unmuted,omitempty"`
	KeepArchivedFolders              bool `json:"keep_archived_folders,omitempty"`
	NewNoncontactPeersRequirePremium bool `json:"new_noncontact_peers_require_premium,omitempty"`
	DisplayGiftsButton               bool `json:"display_gifts_button,omitempty"`
}

func (g *Gateway) loadGlobalPrivacyExt(ctx context.Context, uid string) storedGlobalPrivacyExt {
	var out storedGlobalPrivacyExt
	if g.store == nil || uid == "" {
		return out
	}
	if raw, err := g.store.GetSystemKV(ctx, "global_privacy_ext:"+uid); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (g *Gateway) saveGlobalPrivacyExt(ctx context.Context, uid string, ext storedGlobalPrivacyExt) error {
	if g.store == nil || uid == "" {
		return nil
	}
	raw, _ := json.Marshal(ext)
	return g.store.SetSystemKV(ctx, "global_privacy_ext:"+uid, string(raw))
}

func savedDialogPeerKeyAliasesMT(peerKey string) []string {
	pk := strings.TrimSpace(peerKey)
	if pk == "" {
		return nil
	}
	if strings.HasPrefix(pk, "c:") || strings.HasPrefix(pk, "g:") {
		id := strings.TrimSpace(pk[2:])
		if id == "" {
			return []string{pk}
		}
		return []string{"c:" + id, "g:" + id, id}
	}
	if strings.HasPrefix(pk, "u:") {
		id := strings.TrimSpace(pk[2:])
		if id == "" {
			return []string{pk}
		}
		return []string{"u:" + id, id}
	}
	return []string{pk, "u:" + pk, "c:" + pk, "g:" + pk}
}

func savedMessagePeerKey(payloadJSON, selfUID string) string {
	var pm map[string]any
	if json.Unmarshal([]byte(payloadJSON), &pm) == nil && pm != nil {
		if sp, _ := pm["saved_peer_id"].(string); strings.TrimSpace(sp) != "" {
			sp = strings.TrimSpace(sp)
			if pt, ok := pm["saved_peer_type"].(float64); ok && int(pt) == int(models.ChannelTypeGroup) {
				return "c:" + strings.TrimPrefix(strings.TrimPrefix(sp, "g:"), "c:")
			}
			if strings.HasPrefix(sp, "g:") {
				return "c:" + strings.TrimPrefix(sp, "g:")
			}
			if strings.HasPrefix(sp, "c:") || strings.HasPrefix(sp, "u:") {
				return sp
			}
			return "u:" + sp
		}
		if chID, _ := pm["fwd_from_channel_id"].(string); strings.TrimSpace(chID) != "" {
			return "c:" + strings.TrimSpace(chID)
		}
		if uid, _ := pm["fwd_from_uid"].(string); strings.TrimSpace(uid) != "" {
			return "u:" + strings.TrimSpace(uid)
		}
	}
	return "u:" + selfUID
}

func (g *Gateway) savedPeerClassFromKey(ctx context.Context, me *models.User, peerKey string, userMap map[int64]*tg.User, chatMap map[int64]*tg.Channel) tg.PeerClass {
	if strings.HasPrefix(peerKey, "c:") {
		gid := strings.TrimPrefix(peerKey, "c:")
		if gid != "" {
			chID := g.idMap.GroupID(ctx, g.store, gid)
			if grp, err := g.store.GetGroup(ctx, gid); err == nil && grp != nil {
				ch := g.mapChannel(ctx, grp, me.UID)
				if chatMap != nil {
					chatMap[ch.ID] = ch
				}
				chID = ch.ID
			}
			return &tg.PeerChannel{ChannelID: chID}
		}
	}
	uid := strings.TrimPrefix(peerKey, "u:")
	if uid == "" {
		uid = me.UID
	}
	tgUID := g.idMap.UserID(ctx, g.store, uid)
	if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
		tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
		if userMap != nil {
			userMap[tu.ID] = tu
		}
		tgUID = tu.ID
	}
	return &tg.PeerUser{UserID: tgUID}
}

func (g *Gateway) resolveSavedDialogPeerKey(ctx context.Context, me *models.User, inPeer tg.InputDialogPeerClass) (string, tg.PeerClass, error) {
	idp, ok := inPeer.(*tg.InputDialogPeer)
	if !ok || idp == nil || idp.Peer == nil {
		return "", nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	switch idp.Peer.(type) {
	case *tg.InputPeerSelf, *tg.InputPeerEmpty:
		meTGID := g.idMap.UserID(ctx, g.store, me.UID)
		return "u:" + me.UID, &tg.PeerUser{UserID: meTGID}, nil
	}
	rp, err := g.resolveInputPeer(ctx, me, idp.Peer)
	if err != nil || rp == nil {
		return "", nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	if rp.ChannelType == models.ChannelTypeGroup {
		return "c:" + rp.TargetID, rp.TGPeer, nil
	}
	return "u:" + rp.TargetID, rp.TGPeer, nil
}

func (g *Gateway) loadSavedPinOrder(ctx context.Context, uid string) []string {
	if g.store == nil || uid == "" {
		return nil
	}
	raw, err := g.store.GetSystemKV(ctx, "saved_pin_order:"+uid)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func (g *Gateway) saveSavedPinOrder(ctx context.Context, uid string, order []string) {
	if g.store == nil || uid == "" {
		return
	}
	raw, _ := json.Marshal(order)
	_ = g.store.SetSystemKV(ctx, "saved_pin_order:"+uid, string(raw))
}

func (g *Gateway) buildSavedDialogsResponse(ctx context.Context, me *models.User, pinnedOnly, excludePinned bool, offsetID, limit int) *tg.MessagesSavedDialogs {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	savedKey := auditChannelKey(me.UID, me.UID, models.ChannelTypePerson)
	settings, _ := g.store.GetSettings(ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
	rawMsgs, _, err := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
		ChannelID:       savedKey,
		ChannelType:     models.ChannelTypePerson,
		Limit:           2000,
		ViewerUID:       me.UID,
		ExcludeRecalled: !retainRecalled,
	})
	if err != nil || len(rawMsgs) == 0 {
		return &tg.MessagesSavedDialogs{}
	}

	type savedGroup struct {
		peerKey string
		topMsg  models.AuditMessage
		topID   int
	}
	byPeer := make(map[string]*savedGroup)
	for i := range rawMsgs {
		m := rawMsgs[i]
		if m.IsRecalled && !retainRecalled {
			continue
		}
		pk := savedMessagePeerKey(m.PayloadJSON, me.UID)
		tid := m.TGMsgID
		if tid <= 0 {
			tid = g.idMap.MsgID(m.MessageID)
		}
		if cur, ok := byPeer[pk]; !ok {
			byPeer[pk] = &savedGroup{peerKey: pk, topMsg: m, topID: tid}
		} else if m.CreatedAt.After(cur.topMsg.CreatedAt) || (m.CreatedAt.Equal(cur.topMsg.CreatedAt) && tid > cur.topID) {
			cur.topMsg = m
			cur.topID = tid
		}
	}
	if len(byPeer) == 0 {
		return &tg.MessagesSavedDialogs{}
	}

	normalizePinKey := func(raw string) string {
		pk := strings.TrimSpace(raw)
		if pk == "" {
			return ""
		}
		if strings.HasPrefix(pk, "g:") {
			return "c:" + strings.TrimPrefix(pk, "g:")
		}
		if strings.HasPrefix(pk, "c:") || strings.HasPrefix(pk, "u:") {
			return pk
		}
		if _, ok := byPeer["c:"+pk]; ok {
			return "c:" + pk
		}
		if _, ok := byPeer["u:"+pk]; ok {
			return "u:" + pk
		}
		return pk
	}

	pinnedList, _ := g.store.ListPinnedSavedDialogs(ctx, me.UID)
	pinnedSet := make(map[string]bool, len(pinnedList))
	normPinned := make([]string, 0, len(pinnedList))
	for _, rawPK := range pinnedList {
		pk := normalizePinKey(rawPK)
		if pk != "" {
			pinnedSet[pk] = true
			normPinned = append(normPinned, pk)
		}
	}
	pinRank := make(map[string]int, len(pinnedSet))
	nextRank := 0
	for _, rawPK := range g.loadSavedPinOrder(ctx, me.UID) {
		pk := normalizePinKey(rawPK)
		if pinnedSet[pk] {
			if _, exists := pinRank[pk]; !exists {
				pinRank[pk] = nextRank
				nextRank++
			}
		}
	}
	for _, pk := range normPinned {
		if _, exists := pinRank[pk]; !exists {
			pinRank[pk] = nextRank
			nextRank++
		}
	}

	groups := make([]*savedGroup, 0, len(byPeer))
	for _, grp := range byPeer {
		isPinned := pinnedSet[grp.peerKey]
		if pinnedOnly && !isPinned {
			continue
		}
		if excludePinned && isPinned {
			continue
		}
		if offsetID > 0 && grp.topID >= offsetID {
			continue
		}
		groups = append(groups, grp)
	}
	sort.Slice(groups, func(i, j int) bool {
		pi := pinnedSet[groups[i].peerKey]
		pj := pinnedSet[groups[j].peerKey]
		if pi != pj {
			return pi
		}
		if pi && pj {
			ri, rj := pinRank[groups[i].peerKey], pinRank[groups[j].peerKey]
			if ri != rj {
				return ri < rj
			}
		}
		if !groups[i].topMsg.CreatedAt.Equal(groups[j].topMsg.CreatedAt) {
			return groups[i].topMsg.CreatedAt.After(groups[j].topMsg.CreatedAt)
		}
		return groups[i].topID > groups[j].topID
	})
	if len(groups) > limit {
		groups = groups[:limit]
	}

	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap := map[int64]*tg.User{meTG.ID: meTG}
	chatMap := map[int64]*tg.Channel{}
	bc := g.newAuditMessageBatchCtx(ctx, me.UID)
	dialogs := make([]tg.SavedDialogClass, 0, len(groups))
	messages := make([]tg.MessageClass, 0, len(groups))
	for _, sg := range groups {
		topMsg, us, cs := g.mapAuditMessageWithBatch(ctx, &sg.topMsg, me.UID, bc)
		collectUsersAndChats(userMap, chatMap, us, cs)
		tgPeer := g.savedPeerClassFromKey(ctx, me, sg.peerKey, userMap, chatMap)
		dialogs = append(dialogs, &tg.SavedDialog{
			Pinned:     pinnedSet[sg.peerKey],
			Peer:       tgPeer,
			TopMessage: topMsg.ID,
		})
		messages = append(messages, topMsg)
	}
	return &tg.MessagesSavedDialogs{
		Dialogs:  dialogs,
		Messages: messages,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

