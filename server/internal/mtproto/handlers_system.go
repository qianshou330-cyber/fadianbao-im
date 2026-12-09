package mtproto

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func privacyKeyName(k tg.InputPrivacyKeyClass) string {
	switch k.(type) {
	case *tg.InputPrivacyKeyStatusTimestamp:
		return "lastSeen"
	case *tg.InputPrivacyKeyPhoneNumber:
		return "phoneNumber"
	case *tg.InputPrivacyKeyProfilePhoto:
		return "profilePhoto"
	case *tg.InputPrivacyKeyForwards:
		return "forwards"
	case *tg.InputPrivacyKeyChatInvite:
		return "chatInvite"
	case *tg.InputPrivacyKeyPhoneCall, *tg.InputPrivacyKeyPhoneP2P:
		return "phoneCall"
	case *tg.InputPrivacyKeyVoiceMessages:
		return "voiceMessages"
	case *tg.InputPrivacyKeyAbout:
		return "bio"
	case *tg.InputPrivacyKeyBirthday:
		return "birthday"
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

func (g *Gateway) modelPrivacyRuleFromTG(ctx context.Context, rules []tg.InputPrivacyRuleClass) models.PrivacyRule {
	res := models.PrivacyRule{Visibility: "everybody"}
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
				if iu, ok := in.(*tg.InputUser); ok {
					if uid := g.idMap.ResolveUserUID(ctx, g.store, iu.UserID); uid != "" {
						res.AllowUserIDs = append(res.AllowUserIDs, uid)
					}
				}
			}
		case *tg.InputPrivacyValueDisallowUsers:
			for _, in := range v.Users {
				if iu, ok := in.(*tg.InputUser); ok {
					if uid := g.idMap.ResolveUserUID(ctx, g.store, iu.UserID); uid != "" {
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
		updPrefix := ""
		if g.cfg.PublicAPIURL != "" {
			updPrefix = strings.TrimRight(g.cfg.PublicAPIURL, "/") + "/downloads/tdesktop"
		}
		thisDC := g.sessionDC(r)
		cfg := &tg.Config{
			Date:     now,
			Expires:  now + 3600,
			TestMode: false,
			ThisDC:   thisDC,
			DCOptions: []tg.DCOption{
				{ID: 1, IPAddress: g.publicHost, Port: g.publicPort, Static: true},
				{ID: 2, IPAddress: g.publicHost, Port: g.publicPort, Static: true},
				{ID: 3, IPAddress: g.publicHost, Port: g.publicPort, Static: true},
				{ID: 4, IPAddress: g.publicHost, Port: g.publicPort, Static: true},
				{ID: 5, IPAddress: g.publicHost, Port: g.publicPort, Static: true},
			},
			DCTxtDomainName:         "fadianbao.local",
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
			RevokeTimeLimit:         86400 * 365,
			RevokePmTimeLimit:       86400 * 365,
			RevokePmInbox:           true,
			RatingEDecay:            2419200,
			StickersRecentLimit:     50,
			ChannelsReadMediaPeriod: 604800,
			CallReceiveTimeoutMs:    20000,
			CallRingTimeoutMs:       90000,
			CallConnectTimeoutMs:    30000,
			CallPacketTimeoutMs:     10000,
			MeURLPrefix:             "https://fadianbao.local/",
			AutoupdateURLPrefix:     updPrefix,
			CaptionLengthMax:        4096,
			MessageLengthMax:        8192,
			WebfileDCID:             thisDC,
			SuggestedLangCode:       "zh-hans",
			LangPackVersion:         fdbLangPackVersion,
			BaseLangPackVersion:     fdbLangPackVersion,
		}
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
		return &tg.HelpSupport{PhoneNumber: "", User: &tg.UserEmpty{ID: 1}}, true, nil

	case tg.HelpGetInviteTextRequestTypeID:
		var req tg.HelpGetInviteTextRequest
		_ = req.Decode(r.buf)
		return &tg.HelpInviteText{Message: "欢迎使用发电报私有加密即时通讯"}, true, nil

	case tg.HelpGetAppUpdateRequestTypeID:
		var req tg.HelpGetAppUpdateRequest
		_ = req.Decode(r.buf)
		return &tg.HelpNoAppUpdate{}, true, nil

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
		return &tg.LangPackLanguageVector{Elems: []tg.LangPackLanguage{fdbZhHansLang(), fdbEnLang()}}, true, nil

	case tg.LangpackGetLanguageRequestTypeID:
		var req tg.LangpackGetLanguageRequest
		_ = req.Decode(r.buf)
		return fdbLangByCode(req.LangCode), true, nil

	case tg.LangpackGetLangPackRequestTypeID:
		var req tg.LangpackGetLangPackRequest
		_ = req.Decode(r.buf)
		return buildLangPackResponse(req.LangPack, req.LangCode), true, nil

	case tg.LangpackGetStringsRequestTypeID:
		var req tg.LangpackGetStringsRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackStringClassVector{Elems: fdbLangStringsForPack(req.LangPack, req.LangCode, req.Keys)}, true, nil

	case tg.LangpackGetDifferenceRequestTypeID:
		var req tg.LangpackGetDifferenceRequest
		_ = req.Decode(r.buf)
		return buildLangPackDifferenceResponse(req.LangPack, req.LangCode, req.FromVersion), true, nil

	// Account / UI bootstrap RPCs invoked immediately by Telegram Desktop/Mobile after login
	case tg.AccountGetNotifySettingsRequestTypeID:
		var req tg.AccountGetNotifySettingsRequest
		_ = req.Decode(r.buf)
		res := &tg.PeerNotifySettings{ShowPreviews: true, Silent: false}
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if me, err := g.store.GetUserByUID(r.ctx, uid); err == nil && me != nil {
				switch p := req.Peer.(type) {
				case *tg.InputNotifyPeer:
					if rp, err := g.resolveInputPeer(r.ctx, me, p.Peer); err == nil {
						pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
						res.Silent = pref.IsMuted
						if pref.MuteUntil != nil && pref.MuteUntil.After(time.Now()) {
							res.SetMuteUntil(int(pref.MuteUntil.Unix()))
						} else if pref.IsMuted {
							res.SetMuteUntil(2147483647)
						}
					}
				case *tg.InputNotifyUsers:
					if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
						res.ShowPreviews = ns.Private.ShowPreviews
						res.Silent = ns.Private.Silent
						if ns.Private.MuteUntil > 0 {
							res.SetMuteUntil(ns.Private.MuteUntil)
						}
					}
				case *tg.InputNotifyChats:
					if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
						res.ShowPreviews = ns.Group.ShowPreviews
						res.Silent = ns.Group.Silent
						if ns.Group.MuteUntil > 0 {
							res.SetMuteUntil(ns.Group.MuteUntil)
						}
					}
				case *tg.InputNotifyBroadcasts:
					if ns, err := g.store.GetUserNotificationSettings(r.ctx, me.UID); err == nil {
						res.ShowPreviews = ns.Channels.ShowPreviews
						res.Silent = ns.Channels.Silent
						if ns.Channels.MuteUntil > 0 {
							res.SetMuteUntil(ns.Channels.MuteUntil)
						}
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
		switch p := req.Peer.(type) {
		case *tg.InputNotifyPeer:
			if rp, err := g.resolveInputPeer(r.ctx, me, p.Peer); err == nil {
				isMuted := req.Settings.Silent || req.Settings.MuteUntil > now
				pref := g.loadChannelPref(r.ctx, me.UID, rp.TargetID, rp.ChannelType)
				pref.IsMuted = isMuted
				if req.Settings.MuteUntil > now {
					ts := time.Unix(int64(req.Settings.MuteUntil), 0)
					pref.MuteUntil = &ts
				} else {
					pref.MuteUntil = nil
				}
				_ = g.store.UpsertChannelPref(r.ctx, pref)
			}
		case *tg.InputNotifyUsers, *tg.InputNotifyChats, *tg.InputNotifyBroadcasts:
			ns, _ := g.store.GetUserNotificationSettings(r.ctx, me.UID)
			scope := models.NotificationScopeSetting{
				ShowPreviews: req.Settings.ShowPreviews,
				Silent:       req.Settings.Silent || req.Settings.MuteUntil > now,
				MuteUntil:    req.Settings.MuteUntil,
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
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountRegisterDeviceRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountRegisterDeviceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountUnregisterDeviceRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.AccountUnregisterDeviceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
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
		var req tg.AccountGetPrivacyRequest
		_ = req.Decode(r.buf)
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if rulesMap, err := g.store.GetUserPrivacySettings(r.ctx, uid); err == nil {
				if rule, ok := rulesMap[privacyKeyName(req.Key)]; ok {
					tgRules, users := g.tgPrivacyRulesFromModel(r.ctx, rule, uid)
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
		rule := g.modelPrivacyRuleFromTG(r.ctx, req.Rules)
		_ = g.store.SetUserPrivacyRule(r.ctx, me.UID, privacyKeyName(req.Key), rule)
		tgRules, users := g.tgPrivacyRulesFromModel(r.ctx, rule, me.UID)
		return &tg.AccountPrivacyRules{Rules: tgRules, Users: users}, true, nil

	case tg.AccountGetGlobalPrivacySettingsRequestTypeID:
		var req tg.AccountGetGlobalPrivacySettingsRequest
		_ = req.Decode(r.buf)
		res := &tg.GlobalPrivacySettings{}
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if gp, err := g.store.GetUserGlobalPrivacy(r.ctx, uid); err == nil {
				res.ArchiveAndMuteNewNoncontactPeers = gp.ShouldArchiveAndMuteNewNonContact
				res.HideReadMarks = gp.ShouldHideReadMarks
			}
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
		res := req.Settings
		return &res, true, nil

	case tg.AccountGetContentSettingsRequestTypeID:
		var req tg.AccountGetContentSettingsRequest
		_ = req.Decode(r.buf)
		return &tg.AccountContentSettings{}, true, nil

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
		var req tg.AccountGetAccountTTLRequest
		_ = req.Decode(r.buf)
		days := 365
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if d, err := g.store.GetAccountTTL(r.ctx, uid); err == nil && d > 0 {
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
		var req tg.AccountGetPasswordRequest
		_ = req.Decode(r.buf)
		return &tg.AccountPassword{
			NewAlgo:       &tg.PasswordKdfAlgoUnknown{},
			NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{},
		}, true, nil

	case tg.AccountGetThemesRequestTypeID:
		var req tg.AccountGetThemesRequest
		_ = req.Decode(r.buf)
		return &tg.AccountThemes{Hash: 1}, true, nil

	case tg.AccountGetWallPapersRequestTypeID:
		var req tg.AccountGetWallPapersRequest
		_ = req.Decode(r.buf)
		return &tg.AccountWallPapers{Hash: 1}, true, nil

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
		var req tg.AccountGetNotifyExceptionsRequest
		_ = req.Decode(r.buf)
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil

	case tg.MessagesGetAvailableReactionsRequestTypeID:
		var req tg.MessagesGetAvailableReactionsRequest
		_ = req.Decode(r.buf)
		return g.buildAvailableReactions(g.sessionDC(r), req.Hash), true, nil

	case tg.MessagesGetAvailableEffectsRequestTypeID:
		var req tg.MessagesGetAvailableEffectsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesAvailableEffects{Hash: 1}, true, nil

	// Voice / Video Call RPCs: respect Admin feature flags and return clean MTProto errors instead of METHOD_NOT_IMPLEMENTED
	case tg.PhoneGetCallConfigRequestTypeID:
		var req tg.PhoneGetCallConfigRequest
		_ = req.Decode(r.buf)
		return &tg.DataJSON{Data: "{}"}, true, nil

	case tg.PhoneRequestCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneRequestCallRequest
		_ = req.Decode(r.buf)
		if sys, err := g.store.GetSettings(r.ctx); err == nil {
			bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
			if !bypass {
				if req.Video && !sys.Features.AllowVideoCall {
					return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
				}
				if !req.Video && !sys.Features.AllowVoiceCall {
					return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
				}
			}
		}
		return nil, true, tgerr.New(400, "CALL_PROTOCOL_UNSUPPORTED")

	case tg.PhoneCreateGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneCreateGroupCallRequest
		_ = req.Decode(r.buf)
		if sys, err := g.store.GetSettings(r.ctx); err == nil {
			bypass := sys.AdminBypassFlags && models.IsAdminRole(me.Role)
			if !bypass && !sys.Features.AllowGroupCall {
				return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
			}
		}
		return nil, true, tgerr.New(400, "GROUPCALL_INVALID")

	case tg.PhoneGetGroupCallRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupCallRequest
		_ = req.Decode(r.buf)
		return nil, true, tgerr.New(400, "GROUPCALL_INVALID")

	case tg.MessagesGetDialogFiltersRequestTypeID:
		var req tg.MessagesGetDialogFiltersRequest
		_ = req.Decode(r.buf)
		filters := []tg.DialogFilterClass{&tg.DialogFilterDefault{}}
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if folders, err := g.store.ListFolders(r.ctx, uid); err == nil && len(folders) > 0 {
				sort.Slice(folders, func(i, j int) bool {
					if folders[i].SortOrder != folders[j].SortOrder {
						return folders[i].SortOrder < folders[j].SortOrder
					}
					return folders[i].CreatedAt.Before(folders[j].CreatedAt)
				})
				nextAutoID := 2
				for _, f := range folders {
					fid := nextAutoID
					if strings.HasPrefix(f.ID, "tgf_") {
						if parsed, err := strconv.Atoi(strings.TrimPrefix(f.ID, "tgf_")); err == nil && parsed >= 2 {
							fid = parsed
						}
					} else {
						nextAutoID++
					}
					inc := make([]tg.InputPeerClass, 0, len(f.Items))
					for _, it := range f.Items {
						if it.ChannelType == models.ChannelTypeGroup {
							chID := g.idMap.GroupID(r.ctx, g.store, it.ChannelID)
							inc = append(inc, &tg.InputPeerChannel{
								ChannelID:  chID,
								AccessHash: g.idMap.AccessHash("channel", chID),
							})
						} else {
							uID := g.idMap.UserID(r.ctx, g.store, it.ChannelID)
							inc = append(inc, &tg.InputPeerUser{
								UserID:     uID,
								AccessHash: g.idMap.AccessHash("user", uID),
							})
						}
					}
					df := &tg.DialogFilter{
						ID:           fid,
						Title:        tg.TextWithEntities{Text: f.Name},
						IncludePeers: inc,
					}
					if f.IconName != "" {
						df.SetEmoticon(f.IconName)
					}
					filters = append(filters, df)
				}
			}
		}
		return &tg.MessagesDialogFilters{
			Filters: filters,
		}, true, nil

	case tg.MessagesUpdateDialogFilterRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.MessagesUpdateDialogFilterRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.ID < 2 {
			return nil, true, tgerr.New(400, "FILTER_ID_INVALID")
		}
		folderID := "tgf_" + strconv.Itoa(req.ID)
		flt, hasFilter := req.GetFilter()
		if !hasFilter || flt == nil {
			_ = g.store.DeleteFolder(r.ctx, me.UID, folderID)
			return &tg.BoolTrue{}, true, nil
		}
		var title, emoticon string
		var includePeers []tg.InputPeerClass
		switch v := flt.(type) {
		case *tg.DialogFilter:
			title = strings.TrimSpace(v.Title.Text)
			emoticon = v.Emoticon
			includePeers = v.IncludePeers
		case *tg.DialogFilterChatlist:
			title = strings.TrimSpace(v.Title.Text)
			emoticon = v.Emoticon
			includePeers = v.IncludePeers
		case *tg.DialogFilterDefault:
			return &tg.BoolTrue{}, true, nil
		default:
			return nil, true, tgerr.New(400, "FILTER_INVALID")
		}
		if title == "" {
			title = "分组 " + strconv.Itoa(req.ID)
		}
		exists := false
		sortOrder := req.ID
		if folders, err := g.store.ListFolders(r.ctx, me.UID); err == nil {
			for _, f := range folders {
				if f.ID == folderID {
					exists = true
					sortOrder = f.SortOrder
					break
				}
			}
		}
		if exists {
			_ = g.store.UpdateFolder(r.ctx, me.UID, folderID, title, "", emoticon, sortOrder)
		} else {
			_ = g.store.CreateFolder(r.ctx, &models.Folder{
				ID:        folderID,
				OwnerUID:  me.UID,
				Name:      title,
				IconName:  emoticon,
				SortOrder: sortOrder,
				CreatedAt: time.Now(),
			})
		}
		items := make([]models.FolderItem, 0, len(includePeers))
		for _, ip := range includePeers {
			if rp, err := g.resolveInputPeer(r.ctx, me, ip); err == nil {
				items = append(items, models.FolderItem{
					ChannelID:   rp.TargetID,
					ChannelType: rp.ChannelType,
				})
			}
		}
		_ = g.store.SetFolderItems(r.ctx, me.UID, folderID, items)
		return &tg.BoolTrue{}, true, nil

	case tg.MessagesUpdateDialogFiltersOrderRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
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
			fid := "tgf_" + strconv.Itoa(fidNum)
			if f, ok := byID[fid]; ok {
				_ = g.store.UpdateFolder(r.ctx, me.UID, f.ID, f.Name, f.ColorHex, f.IconName, idx+1)
			}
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
		var req tg.MessagesGetPeerSettingsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesPeerSettings{Settings: tg.PeerSettings{}}, true, nil

	case tg.MessagesGetAttachMenuBotsRequestTypeID:
		var req tg.MessagesGetAttachMenuBotsRequest
		_ = req.Decode(r.buf)
		return &tg.AttachMenuBots{Hash: 1}, true, nil

	case tg.MessagesGetTopReactionsRequestTypeID:
		var req tg.MessagesGetTopReactionsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesReactions{Hash: 1}, true, nil

	case tg.MessagesGetRecentReactionsRequestTypeID:
		var req tg.MessagesGetRecentReactionsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesReactions{Hash: 1}, true, nil

	case tg.MessagesGetSavedReactionTagsRequestTypeID:
		var req tg.MessagesGetSavedReactionTagsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesSavedReactionTags{Hash: 1}, true, nil

	case tg.MessagesGetDefaultTagReactionsRequestTypeID:
		var req tg.MessagesGetDefaultTagReactionsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesReactions{Hash: 1}, true, nil

	case tg.MessagesGetQuickRepliesRequestTypeID:
		var req tg.MessagesGetQuickRepliesRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesQuickReplies{}, true, nil

	case tg.MessagesGetWebPageRequestTypeID:
		var req tg.MessagesGetWebPageRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesWebPage{Webpage: &tg.WebPageEmpty{}}, true, nil

	case tg.MessagesGetScheduledHistoryRequestTypeID:
		var req tg.MessagesGetScheduledHistoryRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesMessages{}, true, nil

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

	case tg.AicomposeGetTonesRequestTypeID:
		var req tg.AicomposeGetTonesRequest
		_ = req.Decode(r.buf)
		return &tg.AicomposeTonesNotModified{}, true, nil

	case tg.MessagesGetEmojiGroupsRequestTypeID:
		var req tg.MessagesGetEmojiGroupsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesEmojiGroups{Hash: 1}, true, nil

	case tg.MessagesGetEmojiStickerGroupsRequestTypeID:
		var req tg.MessagesGetEmojiStickerGroupsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesEmojiGroups{Hash: 1}, true, nil

	case tg.MessagesGetDefaultHistoryTTLRequestTypeID:
		var req tg.MessagesGetDefaultHistoryTTLRequest
		_ = req.Decode(r.buf)
		period := 0
		if uid := r.session.getUserUID(); uid != "" && g.store != nil {
			if p, err := g.store.GetUserDefaultHistoryTTL(r.ctx, uid); err == nil && p > 0 {
				period = p
			}
		}
		return &tg.DefaultHistoryTTL{Period: period}, true, nil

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

	case tg.StoriesGetAllStoriesRequestTypeID:
		var req tg.StoriesGetAllStoriesRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesAllStories{State: "1"}, true, nil

	case tg.StoriesGetAllReadPeerStoriesRequestTypeID:
		var req tg.StoriesGetAllReadPeerStoriesRequest
		_ = req.Decode(r.buf)
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil

	case tg.StoriesGetStoriesArchiveRequestTypeID:
		var req tg.StoriesGetStoriesArchiveRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesStories{}, true, nil

	case tg.StoriesGetPinnedStoriesRequestTypeID:
		var req tg.StoriesGetPinnedStoriesRequest
		_ = req.Decode(r.buf)
		return &tg.StoriesStories{}, true, nil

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

	case tg.BotsGetPopularAppBotsRequestTypeID:
		var req tg.BotsGetPopularAppBotsRequest
		_ = req.Decode(r.buf)
		return &tg.BotsPopularAppBots{}, true, nil
	}
	return nil, false, nil
}

func (g *Gateway) buildAppConfig(r *reqCtx) *tg.HelpAppConfig {
	settings, err := g.store.GetSettings(r.ctx)
	if err != nil {
		settings = storeDefaultSettings()
	}
	f := settings.Features
	isAdmin := false
	adminInviteCode := ""
	if uid := r.session.getUserUID(); uid != "" {
		if u, err := g.store.GetUserByUID(r.ctx, uid); err == nil && u != nil && models.IsAdminRole(u.Role) {
			isAdmin = true
			if inv, err := g.store.EnsureAdminInviteCode(r.ctx, u.UID); err == nil && inv != nil {
				adminInviteCode = inv.Code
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

	items := []tg.JSONObjectValue{
		{Key: "mtproto_engine_rust_disabled", Value: &tg.JSONBool{Value: true}},
		{Key: "premium_purchase_blocked", Value: &tg.JSONBool{Value: true}},
		{Key: "wallet_enabled", Value: &tg.JSONBool{Value: false}},
		{Key: "dialog_filters_enabled", Value: &tg.JSONBool{Value: true}},
		{Key: "todo_items_max", Value: &tg.JSONNumber{Value: 30}},
		{Key: "todo_title_length_max", Value: &tg.JSONNumber{Value: 128}},
		{Key: "todo_item_length_max", Value: &tg.JSONNumber{Value: 256}},
		{Key: "fdb_brand", Value: &tg.JSONString{Value: "发电报"}},
		{Key: "fdb_version", Value: &tg.JSONString{Value: "4.0.4"}},
		{Key: "fdb_is_admin", Value: &tg.JSONBool{Value: isAdmin}},
		{Key: "fdb_admin_invite_code", Value: &tg.JSONString{Value: adminInviteCode}},
		{Key: "fdb_registration_mode", Value: &tg.JSONString{Value: settings.RegistrationMode}},
		{Key: "fdb_sms_register_enabled", Value: &tg.JSONBool{Value: api.IsSMSRegisterRequired(settings, g.cfg)}},
		{Key: "fdb_group_retention_days", Value: &tg.JSONNumber{Value: float64(settings.GroupMessageRetentionDays)}},
		{Key: "fdb_private_retention_days", Value: &tg.JSONNumber{Value: float64(settings.PrivateMessageRetentionDays)}},

		// Full 48 Enterprise Feature Flags (live-synced via UpdateConfig)
		{Key: "fdb_allow_send_image", Value: &tg.JSONBool{Value: flagBool(f.AllowSendImage)}},
		{Key: "fdb_allow_send_original_image", Value: &tg.JSONBool{Value: flagBool(f.AllowSendOriginalImage)}},
		{Key: "fdb_allow_send_file", Value: &tg.JSONBool{Value: flagBool(f.AllowSendFile)}},
		{Key: "fdb_allow_send_voice", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVoice)}},
		{Key: "fdb_allow_send_video", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVideo)}},
		{Key: "fdb_allow_stickers_and_gif", Value: &tg.JSONBool{Value: flagBool(f.AllowStickersAndGIF)}},
		{Key: "fdb_allow_link_preview", Value: &tg.JSONBool{Value: flagBool(f.AllowLinkPreview)}},
		{Key: "fdb_allow_voice_call", Value: &tg.JSONBool{Value: flagBool(f.AllowVoiceCall)}},
		{Key: "fdb_allow_video_call", Value: &tg.JSONBool{Value: flagBool(f.AllowVideoCall)}},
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
		{Key: "fdb_allow_group_call", Value: &tg.JSONBool{Value: flagBool(f.AllowGroupCall)}},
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
	}
	return &tg.HelpAppConfig{
		Hash:   int(time.Now().Unix()),
		Config: &tg.JSONObject{Value: items},
	}
}

func storeDefaultSettings() models.SystemSettings {
	return models.SystemSettings{
		RegistrationMode:       models.RegModeInviteOnly,
		AntiRecallPolicy:       models.PolicyAllUsers,
		BroadcastPolicy:        models.PolicyAllUsers,
		AdminBypassFlags:       true,
		InviteGreetingTemplate: models.DefaultInviteGreetingTemplate,
		Features:               models.DefaultFeatureFlags(),
	}
}
