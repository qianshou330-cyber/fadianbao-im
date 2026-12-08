package mtproto

import (
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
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
			LangPackVersion:         1,
			BaseLangPackVersion:     1,
		}
		return cfg, true, nil

	case tg.HelpGetAppConfigRequestTypeID:
		var req tg.HelpGetAppConfigRequest
		_ = req.Decode(r.buf)
		return g.buildAppConfig(r), true, nil

	case tg.HelpGetNearestDCRequestTypeID:
		var req tg.HelpGetNearestDCRequest
		_ = req.Decode(r.buf)
		thisDC := g.dcID
		if r.session != nil && r.session.Conn != nil && r.session.Conn.dcID > 0 {
			thisDC = r.session.Conn.dcID
		}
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

	// LangPack (Simplified Chinese zh-hans with FaDianBao branding)
	case tg.LangpackGetLanguagesRequestTypeID:
		var req tg.LangpackGetLanguagesRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackLanguageVector{Elems: []tg.LangPackLanguage{fdbZhHansLang()}}, true, nil

	case tg.LangpackGetLanguageRequestTypeID:
		var req tg.LangpackGetLanguageRequest
		_ = req.Decode(r.buf)
		return fdbZhHansLangPtr(), true, nil

	case tg.LangpackGetStringsRequestTypeID:
		var req tg.LangpackGetStringsRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackStringClassVector{Elems: fdbZhHansStrings(req.Keys)}, true, nil

	case tg.LangpackGetDifferenceRequestTypeID:
		var req tg.LangpackGetDifferenceRequest
		_ = req.Decode(r.buf)
		return &tg.LangPackDifference{
			LangCode:    "zh-hans",
			FromVersion: req.FromVersion,
			Version:     1,
			Strings:     fdbZhHansStrings(nil),
		}, true, nil

	// Account / UI bootstrap RPCs invoked immediately by Telegram Desktop after login
	case tg.AccountGetNotifySettingsRequestTypeID:
		var req tg.AccountGetNotifySettingsRequest
		_ = req.Decode(r.buf)
		return &tg.PeerNotifySettings{ShowPreviews: true, Silent: false}, true, nil

	case tg.AccountUpdateNotifySettingsRequestTypeID:
		var req tg.AccountUpdateNotifySettingsRequest
		_ = req.Decode(r.buf)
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
		return &tg.MessagesAvailableReactions{Hash: 1}, true, nil

	case tg.MessagesGetAvailableEffectsRequestTypeID:
		var req tg.MessagesGetAvailableEffectsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesAvailableEffects{Hash: 1}, true, nil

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
		var req tg.MessagesGetPinnedDialogsRequest
		_ = req.Decode(r.buf)
		return &tg.MessagesPeerDialogs{
			State: tg.UpdatesState{
				Pts:  int(g.ptsCounter.Load()),
				Qts:  int(g.qtsCounter.Load()),
				Date: int(time.Now().Unix()),
				Seq:  int(g.seqCounter.Load()),
			},
		}, true, nil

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

	case tg.PaymentsGetStarsStatusRequestTypeID:
		var req tg.PaymentsGetStarsStatusRequest
		_ = req.Decode(r.buf)
		return &tg.PaymentsStarsStatus{Balance: &tg.StarsAmount{Amount: 0}}, true, nil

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
		{Key: "fdb_version", Value: &tg.JSONString{Value: "4.0.0"}},
		{Key: "fdb_is_admin", Value: &tg.JSONBool{Value: isAdmin}},
		{Key: "fdb_admin_invite_code", Value: &tg.JSONString{Value: adminInviteCode}},
		{Key: "fdb_registration_mode", Value: &tg.JSONString{Value: settings.RegistrationMode}},
		{Key: "fdb_allow_add_contact", Value: &tg.JSONBool{Value: flagBool(f.AllowAddContact)}},
		{Key: "fdb_allow_create_group", Value: &tg.JSONBool{Value: flagBool(f.AllowCreateGroup)}},
		{Key: "fdb_allow_send_image", Value: &tg.JSONBool{Value: flagBool(f.AllowSendImage)}},
		{Key: "fdb_allow_send_file", Value: &tg.JSONBool{Value: flagBool(f.AllowSendFile)}},
		{Key: "fdb_allow_send_voice", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVoice)}},
		{Key: "fdb_allow_send_video", Value: &tg.JSONBool{Value: flagBool(f.AllowSendVideo)}},
		{Key: "fdb_allow_voice_call", Value: &tg.JSONBool{Value: flagBool(f.AllowVoiceCall)}},
		{Key: "fdb_allow_video_call", Value: &tg.JSONBool{Value: flagBool(f.AllowVideoCall)}},
		{Key: "fdb_allow_polls", Value: &tg.JSONBool{Value: flagBool(f.AllowCreatePoll)}},
		{Key: "fdb_allow_todo_lists", Value: &tg.JSONBool{Value: flagBool(f.AllowTodoLists)}},
		{Key: "fdb_allow_forward", Value: &tg.JSONBool{Value: flagBool(f.AllowForwardMessages)}},
		{Key: "fdb_allow_recall", Value: &tg.JSONBool{Value: flagBool(f.AllowMessageRecall)}},
		{Key: "fdb_global_protect_content", Value: &tg.JSONBool{Value: f.GlobalProtectContent}},
	}
	return &tg.HelpAppConfig{
		Hash:   int(time.Now().Unix() / 60),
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

func fdbZhHansLang() tg.LangPackLanguage {
	return tg.LangPackLanguage{
		Official:        true,
		Name:            "Chinese (Simplified)",
		NativeName:      "简体中文 (发电报)",
		LangCode:        "zh-hans",
		PluralCode:      "zh",
		StringsCount:    120,
		TranslatedCount: 120,
		TranslationsURL: "https://fadianbao.local/lang/zh-hans",
	}
}

func fdbZhHansLangPtr() *tg.LangPackLanguage {
	l := fdbZhHansLang()
	return &l
}

func fdbZhHansStrings(filter []string) []tg.LangPackStringClass {
	dict := map[string]string{
		"lng_intro_about":                "欢迎使用发电报原生桌面端。\n极速、安全、稳定加密。",
		"lng_start_msgs":                 "开始使用发电报",
		"lng_menu_my_profile":            "我的资料",
		"lng_menu_contacts":              "联系人",
		"lng_menu_calls":                 "通话记录",
		"lng_menu_settings":              "设置",
		"lng_menu_night_mode":            "夜间模式",
		"lng_menu_about":                 "关于发电报",
		"lng_create_group_title":         "新建群组",
		"lng_create_channel_title":       "新建频道",
		"lng_saved_messages":             "收藏夹",
		"lng_archived_name":              "已归档对话",
		"lng_selected_forward":           "转发",
		"lng_selected_delete":            "删除",
		"lng_selected_cancel":            "取消",
		"lng_selected_clear":             "取消选择",
		"lng_context_reply_msg":          "回复",
		"lng_context_edit_msg":           "编辑",
		"lng_context_pin_msg":            "置顶",
		"lng_context_unpin_msg":          "取消置顶",
		"lng_context_copy_text":          "复制文本",
		"lng_context_forward_msg":        "转发",
		"lng_context_delete_msg":         "删除",
		"lng_context_select_msg":         "多选",
		"lng_message_ph":                 "输入消息...",
		"lng_dlg_filter":                 "搜索",
		"lng_status_online":              "在线",
		"lng_status_offline":             "离线",
		"lng_status_recently":            "近期在线",
		"lng_status_lastseen_now":        "刚刚在线",
		"lng_settings_my_account":        "我的账号",
		"lng_settings_section_notify":    "通知与声音",
		"lng_settings_section_privacy":   "隐私与安全",
		"lng_settings_section_chat_settings": "聊天设置",
		"lng_settings_section_filters":   "对话分组",
		"lng_settings_advanced":          "高级设置",
		"lng_settings_section_devices":   "语音与视频",
		"lng_settings_power_menu":        "省电模式",
		"lng_settings_language":          "语言",
		"lng_settings_logout":            "退出登录",
		"lng_settings_current_version":   "版本 {version}",
		"lng_profile_add_contact":        "添加联系人",
		"lng_profile_send_message":       "发送消息",
		"lng_polls_public":               "公开投票",
		"lng_polls_anonymous":            "匿名投票",
		"lng_polls_create_title":         "发起投票",
		"lng_polls_submit_votes":         "提交投票",
		"lng_polls_view_results":         "查看结果",
		"lng_polls_stop":                 "结束投票",
		"lng_todo_create_title":          "新建待办清单",
		"lng_forward_choose":             "转发给...",
		"lng_forward_send":               "立即转发",
		"lng_forward_hide_author":        "隐藏发送者姓名",
		"lng_forward_hide_captions":      "隐藏媒体说明",
		"lng_sure_delete_selected":       "确定要删除所选消息吗？",
		"lng_box_delete":                 "删除",
		"lng_cancel":                     "取消",
		"lng_box_ok":                     "确定",
		"lng_close":                      "关闭",
	}
	if len(filter) > 0 {
		out := make([]tg.LangPackStringClass, 0, len(filter))
		for _, k := range filter {
			if v, ok := dict[k]; ok {
				out = append(out, &tg.LangPackString{Key: k, Value: v})
			}
		}
		return out
	}
	out := make([]tg.LangPackStringClass, 0, len(dict))
	for k, v := range dict {
		out = append(out, &tg.LangPackString{Key: k, Value: v})
	}
	return out
}
