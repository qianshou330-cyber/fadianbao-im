package mtproto

import (
	_ "embed"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"sync"

	"fadianbao/server/internal/config"

	"github.com/gotd/td/tg"
)

//go:embed langpack_zh_hans.json
var embeddedZhHansLangJSON []byte

const fdbLangPackVersion = 12

type langEntryJSON struct {
	ZH     string `json:"zh"`
	Plural bool   `json:"plural"`
}

var (
	langPackOnce     sync.Once
	langPackZhDict   map[string]langEntryJSON
	langPackZhAll    []tg.LangPackStringClass
	langPackZhCount  int
)

func initLangPack() {
	langPackOnce.Do(func() {
		langPackZhDict = make(map[string]langEntryJSON)
		_ = json.Unmarshal(embeddedZhHansLangJSON, &langPackZhDict)

		// Guarantee critical core UI overrides are always present with FaDianBao branding
		overrides := map[string]langEntryJSON{
			"lng_language_name":                {ZH: "简体中文 (发电报)", Plural: false},
			"lng_switch_to_this":               {ZH: "切换为简体中文", Plural: false},
			"lng_intro_about":                  {ZH: "欢迎使用发电报原生桌面端。\n极速、安全、稳定加密。", Plural: false},
			"lng_start_msgs":                   {ZH: "开始使用发电报", Plural: false},
			"lng_willbe_history":               {ZH: "选择一个聊天开始发送消息", Plural: false},
			"lng_menu_my_profile":              {ZH: "我的资料", Plural: false},
			"lng_menu_contacts":                {ZH: "联系人", Plural: false},
			"lng_menu_calls":                   {ZH: "通话记录", Plural: false},
			"lng_menu_settings":                {ZH: "设置", Plural: false},
			"lng_menu_night_mode":              {ZH: "夜间模式", Plural: false},
			"lng_menu_about":                   {ZH: "关于发电报", Plural: false},
			"lng_menu_set_status":              {ZH: "设置状态表情", Plural: false},
			"lng_menu_change_status":           {ZH: "更换状态表情", Plural: false},
			"lng_create_group_title":           {ZH: "新建群组", Plural: false},
			"lng_create_channel_title":         {ZH: "新建频道", Plural: false},
			"lng_saved_messages":               {ZH: "我的收藏", Plural: false},
			"lng_archived_name":                {ZH: "已归档对话", Plural: false},
			"lng_message_ph":                   {ZH: "输入消息...", Plural: false},
			"lng_dlg_filter":                   {ZH: "搜索", Plural: false},
			"lng_open_from_tray":               {ZH: "打开发电报", Plural: false},
			"lng_quit_from_tray":               {ZH: "退出发电报", Plural: false},
			"lng_selected_forward":             {ZH: "转发", Plural: false},
			"lng_selected_delete":              {ZH: "删除", Plural: false},
			"lng_ttl_about_tooltip":            {ZH: "此会话中的新消息将在 {duration} 后自动删除。", Plural: false},
			"lng_ttl_about_tooltip_channel":    {ZH: "此频道中的新消息将在 {duration} 后自动删除。", Plural: false},
			"lng_ttl_about_tooltip_off":        {ZH: "已关闭消息自动删除。", Plural: false},
			"lng_profile_action_short_message": {ZH: "发消息", Plural: false},
			"lng_notification_groups":          {ZH: "群组", Plural: false},
			"lng_settings_theme_day":           {ZH: "日间", Plural: false},
			"lng_notification_preview_title":   {ZH: "林小雨", Plural: false},
			"lng_notification_preview_text":    {ZH: "早上好，今天也要元气满满 😊", Plural: false},
			"lng_selected_clear":        {ZH: "取消选择", Plural: false},
			"lng_month1":                {ZH: "1月", Plural: false},
			"lng_month2":                {ZH: "2月", Plural: false},
			"lng_month3":                {ZH: "3月", Plural: false},
			"lng_month4":                {ZH: "4月", Plural: false},
			"lng_month5":                {ZH: "5月", Plural: false},
			"lng_month6":                {ZH: "6月", Plural: false},
			"lng_month7":                {ZH: "7月", Plural: false},
			"lng_month8":                {ZH: "8月", Plural: false},
			"lng_month9":                {ZH: "9月", Plural: false},
			"lng_month10":               {ZH: "10月", Plural: false},
			"lng_month11":               {ZH: "11月", Plural: false},
			"lng_month12":               {ZH: "12月", Plural: false},
			"lng_month1_small":          {ZH: "1月", Plural: false},
			"lng_month2_small":          {ZH: "2月", Plural: false},
			"lng_month3_small":          {ZH: "3月", Plural: false},
			"lng_month4_small":          {ZH: "4月", Plural: false},
			"lng_month5_small":          {ZH: "5月", Plural: false},
			"lng_month6_small":          {ZH: "6月", Plural: false},
			"lng_month7_small":          {ZH: "7月", Plural: false},
			"lng_month8_small":          {ZH: "8月", Plural: false},
			"lng_month9_small":          {ZH: "9月", Plural: false},
			"lng_month10_small":         {ZH: "10月", Plural: false},
			"lng_month11_small":         {ZH: "11月", Plural: false},
			"lng_month12_small":         {ZH: "12月", Plural: false},
			"lng_month_day":                    {ZH: "{month}{day}日", Plural: false},
			"lng_month_day_year":               {ZH: "{year}年{month}{day}日", Plural: false},
			"lng_month_year":                   {ZH: "{year}年{month}", Plural: false},
			// Round 29 (v4.6.21) Contract D locked Chinese UI keys (10 lang.strings entries -> 9 base keys incl. plural #one/#other)
			"lng_settings_power_avatars":  {ZH: "暂停动态头像", Plural: false},
			"lng_dialogs_select":          {ZH: "选择会话", Plural: false},
			"lng_dialogs_selected_count":  {ZH: "已选 {count} 个会话", Plural: true},
			"lng_dialogs_batch_archive":   {ZH: "归档", Plural: false},
			"lng_dialogs_batch_unarchive": {ZH: "取消归档", Plural: false},
			"lng_dialogs_batch_mute":      {ZH: "静音", Plural: false},
			"lng_dialogs_batch_unmute":    {ZH: "取消静音", Plural: false},
			"lng_dialogs_batch_delete":    {ZH: "删除", Plural: false},
			"lng_export_topic":            {ZH: "导出话题记录", Plural: false},
		}
		for k, v := range overrides {
			langPackZhDict[k] = v
		}

		keys := make([]string, 0, len(langPackZhDict))
		for k := range langPackZhDict {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		langPackZhAll = make([]tg.LangPackStringClass, 0, len(keys))
		for _, k := range keys {
			entry := langPackZhDict[k]
			if strings.TrimSpace(entry.ZH) == "" {
				continue
			}
			langPackZhAll = append(langPackZhAll, buildTGLangString(k, entry))
		}
		langPackZhCount = len(langPackZhAll)
	})
}

func buildTGLangString(key string, entry langEntryJSON) tg.LangPackStringClass {
	if entry.Plural {
		p := &tg.LangPackStringPluralized{
			Key:        key,
			OtherValue: entry.ZH,
		}
		p.SetOneValue(entry.ZH)
		return p
	}
	return &tg.LangPackString{
		Key:   key,
		Value: entry.ZH,
	}
}

func isZhHansCode(code string) bool {
	c := strings.ToLower(strings.TrimSpace(code))
	return c == "" || c == "zh" || c == "zh-hans" || c == "zh-cn" || strings.HasPrefix(c, "zh-hans")
}

func fdbLangLinkDomain(override string) string {
	if strings.TrimSpace(override) != "" {
		return (config.Config{PublicLinkDomain: override}).LinkDomain()
	}
	pubAPI := strings.TrimSpace(os.Getenv("PUBLIC_API_URL"))
	if pubAPI == "" {
		pubAPI = strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL"))
	}
	return (config.Config{
		PublicLinkDomain: strings.TrimSpace(os.Getenv("PUBLIC_LINK_DOMAIN")),
		PublicAPIURL:     pubAPI,
	}).LinkDomain()
}

func fdbZhHansLangForDomain(linkDomain string) tg.LangPackLanguage {
	initLangPack()
	cnt := langPackZhCount
	if cnt < 100 {
		cnt = 100
	}
	return tg.LangPackLanguage{
		Official:        true,
		Name:            "Chinese (Simplified)",
		NativeName:      "简体中文 (发电报)",
		LangCode:        "zh-hans",
		PluralCode:      "zh",
		StringsCount:    cnt,
		TranslatedCount: cnt,
		TranslationsURL: "https://" + fdbLangLinkDomain(linkDomain) + "/lang/zh-hans",
	}
}

func fdbZhHansLang() tg.LangPackLanguage {
	return fdbZhHansLangForDomain("")
}

func fdbEnLangForDomain(linkDomain string) tg.LangPackLanguage {
	initLangPack()
	cnt := langPackZhCount
	if cnt < 100 {
		cnt = 100
	}
	return tg.LangPackLanguage{
		Official:        true,
		Name:            "English",
		NativeName:      "English",
		LangCode:        "en",
		PluralCode:      "en",
		StringsCount:    cnt,
		TranslatedCount: cnt,
		TranslationsURL: "https://" + fdbLangLinkDomain(linkDomain) + "/lang/en",
	}
}

func fdbEnLang() tg.LangPackLanguage {
	return fdbEnLangForDomain("")
}

func fdbLangByCodeForDomain(code, linkDomain string) *tg.LangPackLanguage {
	if strings.EqualFold(strings.TrimSpace(code), "en") {
		l := fdbEnLangForDomain(linkDomain)
		return &l
	}
	l := fdbZhHansLangForDomain(linkDomain)
	return &l
}

func fdbLangByCode(code string) *tg.LangPackLanguage {
	return fdbLangByCodeForDomain(code, "")
}

func rewriteLangStringsForDomain(items []tg.LangPackStringClass, linkDomain string) []tg.LangPackStringClass {
	if len(items) == 0 {
		return items
	}
	domain := fdbLangLinkDomain(linkDomain)
	isDefault := domain == config.DefaultPublicLinkDomain

	pluralCount := 0
	for _, item := range items {
		if p, ok := item.(*tg.LangPackStringPluralized); ok && p != nil {
			pluralCount++
		}
	}
	if isDefault && pluralCount == 0 {
		return items
	}

	out := make([]tg.LangPackStringClass, len(items))
	var plurals []tg.LangPackStringPluralized
	if pluralCount > 0 {
		plurals = make([]tg.LangPackStringPluralized, pluralCount)
	}
	pIdx := 0

	for i, item := range items {
		switch s := item.(type) {
		case *tg.LangPackString:
			if s != nil && !isDefault && strings.Contains(s.Value, config.DefaultPublicLinkDomain) {
				cp := *s
				cp.Value = strings.ReplaceAll(cp.Value, config.DefaultPublicLinkDomain, domain)
				out[i] = &cp
			} else {
				out[i] = item
			}
		case *tg.LangPackStringPluralized:
			if s == nil {
				out[i] = item
				continue
			}
			// Always copy into a per-response contiguous slab: gotd/td's
			// (*tg.LangPackStringPluralized).EncodeBare calls SetFlags(), which
			// mutates l.Flags in place during concurrent wire encoding.
			plurals[pIdx] = *s
			cp := &plurals[pIdx]
			pIdx++
			if !isDefault && (strings.Contains(cp.OtherValue, config.DefaultPublicLinkDomain) ||
				strings.Contains(cp.OneValue, config.DefaultPublicLinkDomain) ||
				strings.Contains(cp.ZeroValue, config.DefaultPublicLinkDomain) ||
				strings.Contains(cp.TwoValue, config.DefaultPublicLinkDomain) ||
				strings.Contains(cp.FewValue, config.DefaultPublicLinkDomain) ||
				strings.Contains(cp.ManyValue, config.DefaultPublicLinkDomain)) {
				cp.OtherValue = strings.ReplaceAll(cp.OtherValue, config.DefaultPublicLinkDomain, domain)
				if cp.OneValue != "" {
					cp.OneValue = strings.ReplaceAll(cp.OneValue, config.DefaultPublicLinkDomain, domain)
				}
				if cp.ZeroValue != "" {
					cp.ZeroValue = strings.ReplaceAll(cp.ZeroValue, config.DefaultPublicLinkDomain, domain)
				}
				if cp.TwoValue != "" {
					cp.TwoValue = strings.ReplaceAll(cp.TwoValue, config.DefaultPublicLinkDomain, domain)
				}
				if cp.FewValue != "" {
					cp.FewValue = strings.ReplaceAll(cp.FewValue, config.DefaultPublicLinkDomain, domain)
				}
				if cp.ManyValue != "" {
					cp.ManyValue = strings.ReplaceAll(cp.ManyValue, config.DefaultPublicLinkDomain, domain)
				}
			}
			out[i] = cp
		default:
			out[i] = item
		}
	}
	return out
}

func isDesktopLangPack(langPack string) bool {
	lp := strings.ToLower(strings.TrimSpace(langPack))
	return lp == "" || lp == "tdesktop"
}

func fdbLangStringsForDomain(langCode string, filter []string, linkDomain string) []tg.LangPackStringClass {
	initLangPack()
	if !isZhHansCode(langCode) {
		return nil
	}
	if len(filter) == 0 {
		return rewriteLangStringsForDomain(langPackZhAll, linkDomain)
	}
	out := make([]tg.LangPackStringClass, 0, len(filter))
	for _, k := range filter {
		if entry, ok := langPackZhDict[k]; ok && strings.TrimSpace(entry.ZH) != "" {
			out = append(out, buildTGLangString(k, entry))
		}
	}
	return rewriteLangStringsForDomain(out, linkDomain)
}

func fdbLangStrings(langCode string, filter []string) []tg.LangPackStringClass {
	return fdbLangStringsForDomain(langCode, filter, "")
}

func fdbLangStringsForPackForDomain(langPack, langCode string, filter []string, linkDomain string) []tg.LangPackStringClass {
	if !isDesktopLangPack(langPack) {
		return nil
	}
	return fdbLangStringsForDomain(langCode, filter, linkDomain)
}

func fdbLangStringsForPack(langPack, langCode string, filter []string) []tg.LangPackStringClass {
	return fdbLangStringsForPackForDomain(langPack, langCode, filter, "")
}

func buildLangPackResponseForDomain(langPack, langCode, linkDomain string) *tg.LangPackDifference {
	code := strings.TrimSpace(langCode)
	if code == "" {
		code = "zh-hans"
	}
	if !isDesktopLangPack(langPack) {
		return &tg.LangPackDifference{
			LangCode:    code,
			FromVersion: 0,
			Version:     fdbLangPackVersion,
			Strings:     nil,
		}
	}
	return &tg.LangPackDifference{
		LangCode:    code,
		FromVersion: 0,
		Version:     fdbLangPackVersion,
		Strings:     fdbLangStringsForDomain(code, nil, linkDomain),
	}
}

func buildLangPackResponse(langPack, langCode string) *tg.LangPackDifference {
	return buildLangPackResponseForDomain(langPack, langCode, "")
}

func buildLangPackDifferenceResponseForDomain(langPack, langCode string, fromVersion int, linkDomain string) *tg.LangPackDifference {
	code := strings.TrimSpace(langCode)
	if code == "" {
		code = "zh-hans"
	}
	if !isDesktopLangPack(langPack) {
		return &tg.LangPackDifference{
			LangCode:    code,
			FromVersion: fromVersion,
			Version:     fdbLangPackVersion,
			Strings:     nil,
		}
	}
	var strs []tg.LangPackStringClass
	if fromVersion < fdbLangPackVersion {
		strs = fdbLangStringsForDomain(code, nil, linkDomain)
	}
	return &tg.LangPackDifference{
		LangCode:    code,
		FromVersion: fromVersion,
		Version:     fdbLangPackVersion,
		Strings:     strs,
	}
}

func buildLangPackDifferenceResponse(langPack, langCode string, fromVersion int) *tg.LangPackDifference {
	return buildLangPackDifferenceResponseForDomain(langPack, langCode, fromVersion, "")
}
