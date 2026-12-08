package mtproto

import (
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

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
		thisDC := g.dcID
		if r.session != nil && r.session.Conn != nil && r.session.Conn.dcID > 0 {
			thisDC = r.session.Conn.dcID
		}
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

	// LangPack (Full embedded Simplified Chinese zh-hans + English fallback)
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
		code := strings.TrimSpace(req.LangCode)
		if code == "" {
			code = "zh-hans"
		}
		return &tg.LangPackDifference{
			LangCode:    code,
			FromVersion: 0,
			Version:     fdbLangPackVersion,
			Strings:     fdbLangStrings(code, nil),
		}, true, nil

	case tg.LangpackGetStringsRequestTypeID:
		var req tg.LangpackGetStringsRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackStringClassVector{Elems: fdbLangStrings(req.LangCode, req.Keys)}, true, nil

	case tg.LangpackGetDifferenceRequestTypeID:
		var req tg.LangpackGetDifferenceRequest
		_ = req.Decode(r.buf)
		code := strings.TrimSpace(req.LangCode)
		if code == "" {
			code = "zh-hans"
		}
		var strs []tg.LangPackStringClass
		if req.FromVersion < fdbLangPackVersion {
			strs = fdbLangStrings(code, nil)
		}
		return &tg.LangPackDifference{
			LangCode:    code,
			FromVersion: req.FromVersion,
			Version:     fdbLangPackVersion,
			Strings:     strs,
		}, true, nil

	// Account / UI bootstrap RPCs invoked immediately by Telegram Desktop after login
	case tg.AccountGetNotifySettingsRequestTypeID:
		var req tg.AccountGetNotifySettingsRequest
		_ = req.Decode(r.buf)
		return &tg.PeerNotifySettings{ShowPreviews: true, Silent: false}, true, nil

	case tg.AccountUpdateNotifySettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.AccountUpdateNotifySettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if inp, ok := req.Peer.(*tg.InputNotifyPeer); ok {
			if rp, err := g.resolveInputPeer(r.ctx, me, inp.Peer); err == nil {
				now := int(time.Now().Unix())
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
		}
		return &tg.BoolTrue{}, true, nil

	case tg.AccountGetPrivacyRequestTypeID:
		var req tg.AccountGetPrivacyRequest
		_ = req.Decode(r.buf)
		return &tg.AccountPrivacyRules{
			Rules: []tg.PrivacyRuleClass{&tg.PrivacyValueAllowAll{}},
		}, true, nil

	case tg.AccountGetGlobalPrivacySettingsRequestTypeID:
		var req tg.AccountGetGlobalPrivacySettingsRequest
		_ = req.Decode(r.buf)
		return &tg.GlobalPrivacySettings{}, true, nil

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
			FileSizeMax:           10 * 1024 * 1024,
			VideoUploadMaxbitrate: 100,
		}
		return &tg.AccountAutoDownloadSettings{Low: ds, Medium: ds, High: ds}, true, nil

	case tg.AccountGetAccountTTLRequestTypeID:
		var req tg.AccountGetAccountTTLRequest
		_ = req.Decode(r.buf)
		return &tg.AccountDaysTTL{Days: 365}, true, nil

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
		return &tg.MessagesDialogFilters{
			Filters: []tg.DialogFilterClass{&tg.DialogFilterDefault{}},
		}, true, nil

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
		return &tg.DefaultHistoryTTL{Period: 0}, true, nil

	case tg.MessagesGetEmojiKeywordsLanguagesRequestTypeID:
		var req tg.MessagesGetEmojiKeywordsLanguagesRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiLanguageVector{Elems: []tg.EmojiLanguage{{LangCode: "zh-hans"}}}, true, nil

	case tg.MessagesGetEmojiKeywordsRequestTypeID:
		var req tg.MessagesGetEmojiKeywordsRequest
		_ = req.Decode(r.buf)
		return &tg.EmojiKeywordsDifference{LangCode: "zh-hans", Version: 1}, true, nil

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
	if r.session != nil && r.session.UserUID != "" {
		if u, err := g.store.GetUserByUID(r.ctx, r.session.UserUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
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
		{Key: "premium_purchase_blocked", Value: &tg.JSONBool{Value: true}},
		{Key: "wallet_enabled", Value: &tg.JSONBool{Value: false}},
		{Key: "dialog_filters_enabled", Value: &tg.JSONBool{Value: true}},
		{Key: "todo_items_max", Value: &tg.JSONNumber{Value: 30}},
		{Key: "todo_title_length_max", Value: &tg.JSONNumber{Value: 128}},
		{Key: "todo_item_length_max", Value: &tg.JSONNumber{Value: 256}},
		{Key: "fdb_brand", Value: &tg.JSONString{Value: "发电报"}},
		{Key: "fdb_version", Value: &tg.JSONString{Value: "4.0.2"}},
		{Key: "fdb_is_admin", Value: &tg.JSONBool{Value: isAdmin}},
		{Key: "fdb_admin_invite_code", Value: &tg.JSONString{Value: adminInviteCode}},
		{Key: "fdb_registration_mode", Value: &tg.JSONString{Value: settings.RegistrationMode}},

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
		{Key: "fdb_global_protect_content", Value: &tg.JSONBool{Value: f.GlobalProtectContent}},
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
