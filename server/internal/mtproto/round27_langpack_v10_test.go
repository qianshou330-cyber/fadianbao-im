package mtproto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"fadianbao/server/internal/config"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestRound27_LangPackV10_VersionAndRPCs(t *testing.T) {
	if fdbLangPackVersion != 11 {
		t.Fatalf("expected fdbLangPackVersion == 11, got %d", fdbLangPackVersion)
	}

	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	s1, _ := signInTestSession(t, gw, 92701, "test01", "Test123456!")

	// 1. langpack.getLanguages
	langsRes, err := callRPC(t, gw, s1, &tg.LangpackGetLanguagesRequest{LangPack: "tdesktop"})
	if err != nil {
		t.Fatalf("langpack.getLanguages failed: %v", err)
	}
	langsVec, ok := langsRes.(*tg.LangPackLanguageVector)
	if !ok || len(langsVec.Elems) != 2 {
		t.Fatalf("expected 2 langpack languages, got %T len=%d", langsRes, len(langsVec.Elems))
	}
	zhLang := langsVec.Elems[0]
	enLang := langsVec.Elems[1]
	if zhLang.LangCode != "zh-hans" || zhLang.StringsCount != 6511 || zhLang.TranslatedCount != zhLang.StringsCount {
		t.Fatalf("unexpected zh-hans LangPackLanguage (expected exact 6511): %+v", zhLang)
	}
	if langPackZhCount != 6511 || len(langPackZhAll) != 6511 {
		t.Fatalf("expected exact 1:1 langpack wire count 6511, got count=%d all=%d", langPackZhCount, len(langPackZhAll))
	}
	if zhLang.TranslationsURL != "https://"+config.DefaultPublicLinkDomain+"/lang/zh-hans" {
		t.Fatalf("unexpected zh-hans TranslationsURL: %q", zhLang.TranslationsURL)
	}
	if enLang.LangCode != "en" || enLang.TranslationsURL != "https://"+config.DefaultPublicLinkDomain+"/lang/en" {
		t.Fatalf("unexpected en LangPackLanguage: %+v", enLang)
	}

	// 2. langpack.getLanguage
	for _, tc := range []struct {
		code    string
		wantURL string
	}{
		{"zh-hans", "https://" + config.DefaultPublicLinkDomain + "/lang/zh-hans"},
		{"en", "https://" + config.DefaultPublicLinkDomain + "/lang/en"},
	} {
		res, err := callRPC(t, gw, s1, &tg.LangpackGetLanguageRequest{LangPack: "tdesktop", LangCode: tc.code})
		if err != nil {
			t.Fatalf("langpack.getLanguage(%q) failed: %v", tc.code, err)
		}
		langObj, ok := res.(*tg.LangPackLanguage)
		if !ok || langObj.LangCode != tc.code || langObj.TranslationsURL != tc.wantURL {
			t.Fatalf("unexpected langpack.getLanguage(%q): %+v", tc.code, res)
		}
	}

	// 3. langpack.getLangPack (tdesktop full v11 pack vs android/ios empty non-clobbering delta)
	lpRes, err := callRPC(t, gw, s1, &tg.LangpackGetLangPackRequest{
		LangPack: "tdesktop",
		LangCode: "zh-hans",
	})
	if err != nil {
		t.Fatalf("langpack.getLangPack(tdesktop) failed: %v", err)
	}
	lpDiff, ok := lpRes.(*tg.LangPackDifference)
	if !ok {
		t.Fatalf("expected *tg.LangPackDifference, got %T", lpRes)
	}
	if lpDiff.Version != 11 || lpDiff.FromVersion != 0 || lpDiff.LangCode != "zh-hans" {
		t.Fatalf("unexpected tdesktop getLangPack metadata: from=%d ver=%d code=%q", lpDiff.FromVersion, lpDiff.Version, lpDiff.LangCode)
	}
	if len(lpDiff.Strings) != 6511 {
		t.Fatalf("expected exact 6511 strings in tdesktop v11 pack, got %d", len(lpDiff.Strings))
	}
	pluralCount := 0
	for _, item := range lpDiff.Strings {
		if p, ok := item.(*tg.LangPackStringPluralized); ok {
			pluralCount++
			oneVal, hasOne := p.GetOneValue()
			if !hasOne || strings.TrimSpace(oneVal) == "" || strings.TrimSpace(p.OtherValue) == "" {
				t.Fatalf("plural key %q missing OneValue or OtherValue: %+v", p.Key, p)
			}
		}
	}
	if pluralCount != 376 {
		t.Fatalf("expected exact 376 LangPackStringPluralized entries, got %d", pluralCount)
	}

	for _, mobPack := range []string{"android", "ios"} {
		mobRes, err := callRPC(t, gw, s1, &tg.LangpackGetLangPackRequest{
			LangPack: mobPack,
			LangCode: "zh-hans",
		})
		if err != nil {
			t.Fatalf("langpack.getLangPack(%s) failed: %v", mobPack, err)
		}
		mobDiff := mobRes.(*tg.LangPackDifference)
		if mobDiff.Version != 11 || len(mobDiff.Strings) != 0 {
			t.Fatalf("expected %s getLangPack Version=11 Strings=0, got v=%d len=%d", mobPack, mobDiff.Version, len(mobDiff.Strings))
		}
	}

	// 4. langpack.getStrings for priority new v10 keys
	priorityKeys := []string{
		"lng_translate_cocoon_done",
		"lng_translate_cocoon_efficient_text",
		"lng_translate_cocoon_efficient_title",
		"lng_translate_cocoon_everyone_domain",
		"lng_translate_cocoon_everyone_text",
		"lng_translate_cocoon_everyone_title",
		"lng_translate_cocoon_explain",
		"lng_translate_cocoon_link",
		"lng_translate_cocoon_menu",
		"lng_translate_cocoon_private_mention",
		"lng_translate_cocoon_private_text",
		"lng_translate_cocoon_subtitle",
		"lng_translate_cocoon_text",
		"lng_translate_cocoon_text_link",
		"lng_translate_cocoon_title",
		"lng_confcall_create_call",
		"lng_confcall_already_joined_many",
		"lng_confcall_join_button",
		"lng_effect_none",
		"lng_effect_send",
		"lng_saved_music_added",
		"lng_saved_gif_limit_more",
		"lng_mini_apps_disclaimer_button",
		"lng_mini_apps_disclaimer_link",
		"lng_mini_apps_tos_url",
		"lng_dictation_voice_about",
		"lng_business_title",
		"lng_business_unlocked",
		"lng_business_limit_reached",
		"lng_chatbots_not_supported",
		"lng_community_request_added_toast",
		"lng_community_request_declined_toast",
		"lng_premium_summary_new_badge",
		"lng_paid_react_undo",
		"lng_passport_app_out_of_date",
		"lng_payments_webview_install_webkit",
		"lng_suggest_hide_new_title",
		"lng_terms_signup_sorry",
		"lng_terms_update_sorry",
		"lng_stories_views",
	}
	strRes, err := callRPC(t, gw, s1, &tg.LangpackGetStringsRequest{
		LangPack: "tdesktop",
		LangCode: "zh-hans",
		Keys:     priorityKeys,
	})
	if err != nil {
		t.Fatalf("langpack.getStrings failed: %v", err)
	}
	strVec := strRes.(*tg.LangPackStringClassVector)
	if len(strVec.Elems) != len(priorityKeys) {
		t.Fatalf("expected all %d priority keys returned, got %d", len(priorityKeys), len(strVec.Elems))
	}
	gotFlat := map[string]string{}
	gotPlural := map[string]*tg.LangPackStringPluralized{}
	for _, elem := range strVec.Elems {
		switch s := elem.(type) {
		case *tg.LangPackString:
			gotFlat[s.Key] = s.Value
		case *tg.LangPackStringPluralized:
			gotPlural[s.Key] = s
		}
	}
	for _, pk := range []string{
		"lng_confcall_already_joined_many",
		"lng_saved_gif_limit_more",
		"lng_business_limit_reached",
		"lng_community_request_added_toast",
		"lng_community_request_declined_toast",
		"lng_stories_views",
	} {
		p, ok := gotPlural[pk]
		if !ok {
			t.Fatalf("expected %q to be *tg.LangPackStringPluralized", pk)
		}
		if !strings.Contains(p.OtherValue, "{count}") {
			t.Fatalf("plural key %q must preserve {count}, got %q", pk, p.OtherValue)
		}
	}
	if gotFlat["lng_dictation_voice_about"] != "云端语音转写准确度更高，支持更多语言。" {
		t.Fatalf("unexpected lng_dictation_voice_about: %q", gotFlat["lng_dictation_voice_about"])
	}
	if gotFlat["lng_business_title"] != "发电报商务功能" {
		t.Fatalf("unexpected lng_business_title: %q", gotFlat["lng_business_title"])
	}
	if gotFlat["lng_translate_cocoon_everyone_domain"] != config.DefaultPublicLinkDomain {
		t.Fatalf("unexpected lng_translate_cocoon_everyone_domain: %q", gotFlat["lng_translate_cocoon_everyone_domain"])
	}
	if gotFlat["lng_premium_summary_new_badge"] != "新" {
		t.Fatalf("unexpected lng_premium_summary_new_badge: %q", gotFlat["lng_premium_summary_new_badge"])
	}

	// 5. langpack.getDifference: v10 -> v11 returns full pack; v11 -> v11 returns 0 strings; mobile returns 0 strings
	diff10Res, err := callRPC(t, gw, s1, &tg.LangpackGetDifferenceRequest{
		LangPack:    "tdesktop",
		LangCode:    "zh-hans",
		FromVersion: 10,
	})
	if err != nil {
		t.Fatalf("langpack.getDifference(from=10) failed: %v", err)
	}
	diff10 := diff10Res.(*tg.LangPackDifference)
	if diff10.FromVersion != 10 || diff10.Version != 11 || len(diff10.Strings) < 6511 {
		t.Fatalf("expected from=10 -> v11 full pack (>=6511), got from=%d ver=%d len=%d", diff10.FromVersion, diff10.Version, len(diff10.Strings))
	}
	diff10Plurals := 0
	for _, it := range diff10.Strings {
		if _, ok := it.(*tg.LangPackStringPluralized); ok {
			diff10Plurals++
		}
	}
	if diff10Plurals < 376 {
		t.Fatalf("expected >= 376 pluralized entries in v10->v11 diff, got %d", diff10Plurals)
	}

	diff11Res, err := callRPC(t, gw, s1, &tg.LangpackGetDifferenceRequest{
		LangPack:    "tdesktop",
		LangCode:    "zh-hans",
		FromVersion: 11,
	})
	if err != nil {
		t.Fatalf("langpack.getDifference(from=11) failed: %v", err)
	}
	diff11 := diff11Res.(*tg.LangPackDifference)
	if diff11.FromVersion != 11 || diff11.Version != 11 || len(diff11.Strings) != 0 {
		t.Fatalf("expected from=11 -> v11 empty strings, got from=%d ver=%d len=%d", diff11.FromVersion, diff11.Version, len(diff11.Strings))
	}

	for _, mobPack := range []string{"android", "ios"} {
		mobDiffRes, err := callRPC(t, gw, s1, &tg.LangpackGetDifferenceRequest{
			LangPack:    mobPack,
			LangCode:    "zh-hans",
			FromVersion: 10,
		})
		if err != nil {
			t.Fatalf("langpack.getDifference(%s, from=10) failed: %v", mobPack, err)
		}
		mobDiff := mobDiffRes.(*tg.LangPackDifference)
		if mobDiff.Version != 11 || len(mobDiff.Strings) != 0 {
			t.Fatalf("expected %s diff Version=11 Strings=0, got v=%d len=%d", mobPack, mobDiff.Version, len(mobDiff.Strings))
		}
	}
}

func TestRound27_LangPackV10_JSONIntegrityAndPlaceholders(t *testing.T) {
	if bytes.Contains(embeddedZhHansLangJSON, []byte(`\u`)) {
		t.Fatalf("embedded langpack_zh_hans.json must use raw UTF-8 without \\uXXXX escapes")
	}

	var parsed map[string]langEntryJSON
	if err := json.Unmarshal(embeddedZhHansLangJSON, &parsed); err != nil {
		t.Fatalf("failed to unmarshal embeddedZhHansLangJSON: %v", err)
	}
	if len(parsed) < 6496 || len(parsed) != 6511 {
		t.Fatalf("expected exactly 6511 keys (>=6496 plan target), got %d", len(parsed))
	}

	phRe := regexp.MustCompile(`\{[a-zA-Z0-9_]+\}`)
	pluralCount := 0
	for k, entry := range parsed {
		if strings.Contains(k, "#") {
			t.Fatalf("JSON key %q must not contain '#' plural suffix", k)
		}
		if strings.TrimSpace(entry.ZH) == "" {
			t.Fatalf("JSON key %q has empty/whitespace value", k)
		}
		if strings.Count(entry.ZH, "{") != strings.Count(entry.ZH, "}") {
			t.Fatalf("JSON key %q has unbalanced braces: %q", k, entry.ZH)
		}
		if entry.Plural {
			pluralCount++
		}
	}
	if pluralCount != 376 {
		t.Fatalf("expected 376 plural keys in langpack_zh_hans.json, got %d", pluralCount)
	}

	// Optional on-disk cross-check against Windows canonical lang.strings
	const winLangStringsPath = "/home/antigravity/fadianbao-tdesktop/Telegram/Resources/langs/lang.strings"
	if _, err := os.Stat(winLangStringsPath); err != nil {
		return
	}

	srcBases, err := parseWindowsLangStrings(winLangStringsPath)
	if err != nil {
		t.Fatalf("failed to parse %s: %v", winLangStringsPath, err)
	}
	// 5 documented intentional legacy v9 placeholder exceptions (see explorer/handoff.md §3.4)
	legacyExceptions := map[string]bool{
		"lng_mac_menu_about_telegram":        true,
		"lng_mac_menu_hide_telegram":         true,
		"lng_mac_menu_quit_telegram":         true,
		"lng_channel_earn_learn_coin_title":  true,
		"lng_unconfirmed_auth_denied_title":  true,
	}

	for k, entry := range parsed {
		src, ok := srcBases[k]
		if !ok {
			t.Fatalf("orphan key %q in langpack_zh_hans.json not found in Windows lang.strings", k)
		}
		if entry.Plural != src.plural {
			t.Fatalf("plural flag mismatch on %q: json=%v lang.strings=%v", k, entry.Plural, src.plural)
		}
		if legacyExceptions[k] {
			continue
		}
		enPH := phRe.FindAllString(src.refVal, -1)
		zhPH := phRe.FindAllString(entry.ZH, -1)
		sort.Strings(enPH)
		sort.Strings(zhPH)
		if strings.Join(enPH, ",") != strings.Join(zhPH, ",") {
			t.Fatalf("placeholder mismatch on %q: en=%v zh=%v (en=%q zh=%q)", k, enPH, zhPH, src.refVal, entry.ZH)
		}
	}
}

type winLangBase struct {
	plural bool
	refVal string
}

func parseWindowsLangStrings(path string) (map[string]winLangBase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	lineRe := regexp.MustCompile(`^"([^"]+)"\s*=\s*"((?:[^"\\]|\\.)*)"\s*;\s*$`)
	bases := make(map[string]winLangBase)
	inComment := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		s := strings.TrimSpace(sc.Text())
		if inComment {
			if strings.Contains(s, "*/") {
				inComment = false
			}
			continue
		}
		if strings.HasPrefix(s, "/*") {
			if !strings.Contains(s, "*/") {
				inComment = true
			}
			continue
		}
		if s == "" || strings.HasPrefix(s, "//") {
			continue
		}
		m := lineRe.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		key, val := m[1], m[2]
		if idx := strings.IndexByte(key, '#'); idx >= 0 {
			base := key[:idx]
			suf := key[idx+1:]
			cur := bases[base]
			cur.plural = true
			if suf == "other" || cur.refVal == "" {
				cur.refVal = val
			}
			bases[base] = cur
		} else {
			bases[key] = winLangBase{plural: false, refVal: val}
		}
	}
	return bases, sc.Err()
}

func TestRound27_LangPackV10_ZeroCommercialBrandLeaks(t *testing.T) {
	commRe := regexp.MustCompile(`(?i)cocoon\.org|cocoon|telegram\.org|telegram|t\.me|fragment|toncoin|\bton\b|stars|premium|gram`)
	bannedLiterals := []string{
		"ANGLE", "Direct3D", "OpenGL", "MTProxy", "无效 JSON",
		"发电报 API", "Fragment", "Toncoin", "{telegram}", "telegram.org",
		"Gram", "钱包", "助记词", "区块链", "高级功能", "付费", "内购", "会员", "充值",
		"订阅发电报高级功能", "订阅高级功能", "开通高级功能", "升级至高级功能",
		"购买积分", "金币收益", "可供购买", "专属特权", "订阅费用", "订阅续费", "付费订阅",
	}

	checkValue := func(src, key, val string) {
		t.Helper()
		if commRe.MatchString(val) {
			t.Fatalf("[%s] commercial/brand leak in %q: %q", src, key, val)
		}
		for _, b := range bannedLiterals {
			if strings.Contains(val, b) {
				t.Fatalf("[%s] banned literal %q in %q: %q", src, b, key, val)
			}
		}
		if idx := strings.Index(val, "电报"); idx >= 0 {
			// Verify every occurrence of "电报" is preceded by "发"
			rest := val
			for {
				pos := strings.Index(rest, "电报")
				if pos < 0 {
					break
				}
				if pos < len("发") || rest[pos-len("发"):pos] != "发" {
					t.Fatalf("[%s] bare '电报' without '发' in %q: %q", src, key, val)
				}
				rest = rest[pos+len("电报"):]
			}
		}
	}

	// 1. Scan 100% of embeddedZhHansLangJSON
	var parsed map[string]langEntryJSON
	if err := json.Unmarshal(embeddedZhHansLangJSON, &parsed); err != nil {
		t.Fatalf("unmarshal embeddedZhHansLangJSON failed: %v", err)
	}
	for k, e := range parsed {
		checkValue("json", k, e.ZH)
	}

	// 2. Scan 100% of rendered buildLangPackResponse("tdesktop", "zh-hans").Strings
	lp := buildLangPackResponse("tdesktop", "zh-hans")
	if len(lp.Strings) < 6511 {
		t.Fatalf("expected >= 6511 rendered strings, got %d", len(lp.Strings))
	}
	for _, item := range lp.Strings {
		switch s := item.(type) {
		case *tg.LangPackString:
			checkValue("rendered", s.Key, s.Value)
		case *tg.LangPackStringPluralized:
			checkValue("rendered-other", s.Key, s.OtherValue)
			if oneVal, ok := s.GetOneValue(); ok {
				checkValue("rendered-one", s.Key, oneVal)
			}
		}
	}
}

func TestRound27_LangPackV10_DynamicLinkDomain(t *testing.T) {
	initLangPack()

	allDomainKeys := []string{
		"lng_bot_earn_balance_about_url",
		"lng_channel_earn_learn_coin_link",
		"lng_factcheck_links",
		"lng_group_invite_subscription_about_url",
		"lng_mini_apps_tos_url",
		"lng_profile_bot_privacy_url",
		"lng_settings_faq_link",
		"lng_settings_suggestion_phone_number_about_link",
		"lng_telegram_features_url",
		"lng_translate_cocoon_everyone_domain",
		"lng_translate_cocoon_text_link",
	}

	// 1. Default domain behavior & fast path
	t.Setenv("PUBLIC_LINK_DOMAIN", "")
	t.Setenv("PUBLIC_API_URL", "")
	t.Setenv("PUBLIC_BASE_URL", "")

	if got := fdbZhHansLang().TranslationsURL; got != "https://"+config.DefaultPublicLinkDomain+"/lang/zh-hans" {
		t.Fatalf("default zh-hans URL mismatch: %q", got)
	}
	if got := fdbEnLang().TranslationsURL; got != "https://"+config.DefaultPublicLinkDomain+"/lang/en" {
		t.Fatalf("default en URL mismatch: %q", got)
	}
	// Flat-only filtered default-domain requests take the zero-alloc fast path
	// and share read-only *tg.LangPackString pointers cleanly.
	flatOnly := fdbLangStringsForDomain("zh-hans", []string{"lng_settings_faq_link"}, "")
	if len(flatOnly) != 1 {
		t.Fatalf("expected 1 flat filtered string, got %d", len(flatOnly))
	}
	flatFast := rewriteLangStringsForDomain(flatOnly, "")
	if len(flatFast) != 1 || &flatFast[0] != &flatOnly[0] ||
		flatFast[0].(*tg.LangPackString) != flatOnly[0].(*tg.LangPackString) {
		t.Fatalf("expected zero-alloc fast path sharing read-only *tg.LangPackString for flat-only default-domain slice")
	}
	flatFastExplicit := rewriteLangStringsForDomain(flatOnly, config.DefaultPublicLinkDomain)
	if len(flatFastExplicit) != 1 || &flatFastExplicit[0] != &flatOnly[0] ||
		flatFastExplicit[0].(*tg.LangPackString) != flatOnly[0].(*tg.LangPackString) {
		t.Fatalf("expected zero-alloc fast path for explicit DefaultPublicLinkDomain on flat-only slice")
	}

	// Full-pack default-domain responses share read-only *tg.LangPackString pointers
	// with langPackZhAll while EVERY *tg.LangPackStringPluralized pointer is freshly
	// cloned into a per-response slab so concurrent Encode() cannot race on l.Flags.
	resp1 := buildLangPackResponseForDomain("tdesktop", "zh-hans", "")
	resp2 := buildLangPackResponseForDomain("tdesktop", "zh-hans", config.DefaultPublicLinkDomain)
	if len(resp1.Strings) != len(langPackZhAll) || len(resp2.Strings) != len(langPackZhAll) {
		t.Fatalf("expected full pack len=%d, got resp1=%d resp2=%d", len(langPackZhAll), len(resp1.Strings), len(resp2.Strings))
	}
	sharedFlatCount, clonedPluralCount := 0, 0
	for i, cached := range langPackZhAll {
		switch cs := cached.(type) {
		case *tg.LangPackString:
			s1, ok1 := resp1.Strings[i].(*tg.LangPackString)
			s2, ok2 := resp2.Strings[i].(*tg.LangPackString)
			if !ok1 || !ok2 || s1 != cs || s2 != cs {
				t.Fatalf("expected read-only *tg.LangPackString pointer sharing at idx=%d key=%q", i, cs.Key)
			}
			sharedFlatCount++
		case *tg.LangPackStringPluralized:
			p1, ok1 := resp1.Strings[i].(*tg.LangPackStringPluralized)
			p2, ok2 := resp2.Strings[i].(*tg.LangPackStringPluralized)
			if !ok1 || !ok2 {
				t.Fatalf("expected *tg.LangPackStringPluralized at idx=%d key=%q", i, cs.Key)
			}
			if p1 == cs || p2 == cs || p1 == p2 {
				t.Fatalf("plural key %q must be distinct per response to prevent concurrent Encode() SetFlags() race", cs.Key)
			}
			if p1.Key != cs.Key || p1.OtherValue != cs.OtherValue || p1.OneValue != cs.OneValue || p1.Flags != cs.Flags {
				t.Fatalf("cloned plural key %q drifted from cache: got=%+v want=%+v", cs.Key, p1, cs)
			}
			clonedPluralCount++
		}
	}
	if sharedFlatCount < 6135 || clonedPluralCount < 376 {
		t.Fatalf("unexpected default-domain pointer counts: sharedFlat=%d clonedPlural=%d", sharedFlatCount, clonedPluralCount)
	}

	// 2. Env override: PUBLIC_LINK_DOMAIN rewrites language URLs AND domain-bearing strings
	const customDomain = "chat.custom.example"
	t.Setenv("PUBLIC_LINK_DOMAIN", customDomain)

	if got := fdbZhHansLang().TranslationsURL; got != "https://"+customDomain+"/lang/zh-hans" {
		t.Fatalf("env zh-hans URL mismatch: %q", got)
	}
	if got := fdbEnLang().TranslationsURL; got != "https://"+customDomain+"/lang/en" {
		t.Fatalf("env en URL mismatch: %q", got)
	}
	if got := fdbLangByCode("zh-hans").TranslationsURL; got != "https://"+customDomain+"/lang/zh-hans" {
		t.Fatalf("env fdbLangByCode(zh-hans) URL mismatch: %q", got)
	}
	if got := fdbLangByCode("en").TranslationsURL; got != "https://"+customDomain+"/lang/en" {
		t.Fatalf("env fdbLangByCode(en) URL mismatch: %q", got)
	}

	rewrittenFiltered := fdbLangStrings("zh-hans", allDomainKeys)
	if len(rewrittenFiltered) != len(allDomainKeys) {
		t.Fatalf("expected %d filtered domain keys, got %d", len(allDomainKeys), len(rewrittenFiltered))
	}
	for _, it := range rewrittenFiltered {
		s := it.(*tg.LangPackString)
		if !strings.Contains(s.Value, customDomain) || strings.Contains(s.Value, config.DefaultPublicLinkDomain) {
			t.Fatalf("expected key %q rewritten to %q, got %q", s.Key, customDomain, s.Value)
		}
	}

	// Also verify pluralized string cloning/rewriting leaves original untouched on BOTH custom and default domains
	origPlural := &tg.LangPackStringPluralized{
		Key:        "test_domain_plural",
		OtherValue: "Visit " + config.DefaultPublicLinkDomain + " ({count})",
	}
	origPlural.SetOneValue("Visit " + config.DefaultPublicLinkDomain + " ({count})")
	rewrittenPlural := rewriteLangStringsForDomain([]tg.LangPackStringClass{origPlural}, customDomain)
	gotP := rewrittenPlural[0].(*tg.LangPackStringPluralized)
	if gotP == origPlural {
		t.Fatalf("expected cloned pluralized struct when rewriting domain")
	}
	if !strings.Contains(gotP.OtherValue, customDomain) || !strings.Contains(origPlural.OtherValue, config.DefaultPublicLinkDomain) {
		t.Fatalf("plural rewrite failed or mutated original: orig=%q got=%q", origPlural.OtherValue, gotP.OtherValue)
	}
	if gotP.Flags != origPlural.Flags {
		t.Fatalf("plural rewrite failed to preserve Flags: orig=%v got=%v", origPlural.Flags, gotP.Flags)
	}
	defaultPluralClone := rewriteLangStringsForDomain([]tg.LangPackStringClass{origPlural}, config.DefaultPublicLinkDomain)
	gotDefP := defaultPluralClone[0].(*tg.LangPackStringPluralized)
	if gotDefP == origPlural {
		t.Fatalf("expected cloned pluralized struct even on default domain to avoid Encode() SetFlags() race")
	}
	if gotDefP.OtherValue != origPlural.OtherValue || gotDefP.OneValue != origPlural.OneValue || gotDefP.Flags != origPlural.Flags {
		t.Fatalf("default-domain plural clone drifted: orig=%+v got=%+v", origPlural, gotDefP)
	}

	// Custom-domain full-pack responses also keep non-domain *tg.LangPackString shared
	// while cloning every domain-bearing flat string and every *tg.LangPackStringPluralized.
	customResp1 := buildLangPackResponseForDomain("tdesktop", "zh-hans", customDomain)
	customResp2 := buildLangPackResponseForDomain("tdesktop", "zh-hans", customDomain)
	customSharedFlat, customClonedDomain, customClonedPlural := 0, 0, 0
	for i, cached := range langPackZhAll {
		switch cs := cached.(type) {
		case *tg.LangPackString:
			s1 := customResp1.Strings[i].(*tg.LangPackString)
			s2 := customResp2.Strings[i].(*tg.LangPackString)
			if strings.Contains(cs.Value, config.DefaultPublicLinkDomain) {
				if s1 == cs || s2 == cs || s1 == s2 || !strings.Contains(s1.Value, customDomain) {
					t.Fatalf("expected custom-domain clone for domain key %q", cs.Key)
				}
				customClonedDomain++
			} else {
				if s1 != cs || s2 != cs {
					t.Fatalf("expected read-only pointer sharing for non-domain key %q", cs.Key)
				}
				customSharedFlat++
			}
		case *tg.LangPackStringPluralized:
			p1 := customResp1.Strings[i].(*tg.LangPackStringPluralized)
			p2 := customResp2.Strings[i].(*tg.LangPackStringPluralized)
			if p1 == cs || p2 == cs || p1 == p2 {
				t.Fatalf("custom-domain plural key %q must be distinct per response", cs.Key)
			}
			customClonedPlural++
		}
	}
	if customSharedFlat < 6124 || customClonedDomain != len(allDomainKeys) || customClonedPlural < 376 {
		t.Fatalf("unexpected custom-domain pointer counts: sharedFlat=%d clonedDomain=%d clonedPlural=%d",
			customSharedFlat, customClonedDomain, customClonedPlural)
	}

	validateStringsDomain := func(label string, elems []tg.LangPackStringClass, wantDomain string, requireFullPack bool, forbiddenDomains ...string) error {
		if requireFullPack && len(elems) < 6511 {
			return fmt.Errorf("[%s] expected full pack (>=6511 strings), got %d", label, len(elems))
		}
		foundValues := make(map[string]string, len(allDomainKeys))
		domainKeySet := make(map[string]struct{}, len(allDomainKeys))
		for _, k := range allDomainKeys {
			domainKeySet[k] = struct{}{}
		}
		checkNoForbidden := func(key, val string) error {
			for _, bad := range forbiddenDomains {
				if bad != "" && strings.Contains(val, bad) {
					return fmt.Errorf("[%s] key %q leaked forbidden domain %q: %q", label, key, bad, val)
				}
			}
			return nil
		}
		for _, item := range elems {
			switch s := item.(type) {
			case *tg.LangPackString:
				if err := checkNoForbidden(s.Key, s.Value); err != nil {
					return err
				}
				if _, ok := domainKeySet[s.Key]; ok {
					foundValues[s.Key] = s.Value
				}
			case *tg.LangPackStringPluralized:
				for _, v := range []string{s.OtherValue, s.OneValue, s.ZeroValue, s.TwoValue, s.FewValue, s.ManyValue} {
					if err := checkNoForbidden(s.Key, v); err != nil {
						return err
					}
				}
				if _, ok := domainKeySet[s.Key]; ok {
					foundValues[s.Key] = s.OtherValue
				}
			}
		}
		if len(foundValues) != len(allDomainKeys) {
			return fmt.Errorf("[%s] expected all %d domain-bearing keys present, got %d", label, len(allDomainKeys), len(foundValues))
		}
		for _, k := range allDomainKeys {
			v := foundValues[k]
			if !strings.Contains(v, wantDomain) {
				return fmt.Errorf("[%s] domain-bearing key %q missing expected domain %q: got %q", label, k, wantDomain, v)
			}
		}
		return nil
	}

	assertStringsDomain := func(label string, elems []tg.LangPackStringClass, wantDomain string, requireFullPack bool, forbiddenDomains ...string) {
		t.Helper()
		if err := validateStringsDomain(label, elems, wantDomain, requireFullPack, forbiddenDomains...); err != nil {
			t.Fatal(err)
		}
	}

	assertAllGatewayLangPackRPCs := func(label string, gw *Gateway, s *liveSession, wantDomain string, forbiddenDomains ...string) {
		t.Helper()
		s.mu.Lock()
		s.LangPack = "tdesktop"
		s.mu.Unlock()

		// 1a. LangpackGetLanguages
		langsRes, err := callRPC(t, gw, s, &tg.LangpackGetLanguagesRequest{LangPack: "tdesktop"})
		if err != nil {
			t.Fatalf("[%s] LangpackGetLanguages failed: %v", label, err)
		}
		langs := langsRes.(*tg.LangPackLanguageVector).Elems
		if langs[0].TranslationsURL != "https://"+wantDomain+"/lang/zh-hans" ||
			langs[1].TranslationsURL != "https://"+wantDomain+"/lang/en" {
			t.Fatalf("[%s] LangpackGetLanguages mismatch: %+v", label, langs)
		}

		// 1b. Legacy Android no-arg langpack.getLanguages#800fd57d
		var rawGetLangs bin.Buffer
		rawGetLangs.PutID(0x800fd57d)
		legacyLangsRes, err := gw.dispatchRPC(&reqCtx{
			ctx:     t.Context(),
			session: s,
			buf:     &rawGetLangs,
		}, 0x800fd57d)
		if err != nil {
			t.Fatalf("[%s] legacy langpack.getLanguages#800fd57d failed: %v", label, err)
		}
		legacyLangs := legacyLangsRes.(*tg.LangPackLanguageVector).Elems
		if legacyLangs[0].TranslationsURL != "https://"+wantDomain+"/lang/zh-hans" ||
			legacyLangs[1].TranslationsURL != "https://"+wantDomain+"/lang/en" {
			t.Fatalf("[%s] legacy 0x800fd57d mismatch: %+v", label, legacyLangs)
		}

		// 2. LangpackGetLanguage (both zh-hans and en)
		for _, tc := range []struct {
			code    string
			wantURL string
		}{
			{"zh-hans", "https://" + wantDomain + "/lang/zh-hans"},
			{"en", "https://" + wantDomain + "/lang/en"},
		} {
			langRes, err := callRPC(t, gw, s, &tg.LangpackGetLanguageRequest{LangPack: "tdesktop", LangCode: tc.code})
			if err != nil {
				t.Fatalf("[%s] LangpackGetLanguage(%s) failed: %v", label, tc.code, err)
			}
			if got := langRes.(*tg.LangPackLanguage).TranslationsURL; got != tc.wantURL {
				t.Fatalf("[%s] LangpackGetLanguage(%s) mismatch: got %q want %q", label, tc.code, got, tc.wantURL)
			}
		}

		// 3a. LangpackGetLangPack
		lpRes, err := callRPC(t, gw, s, &tg.LangpackGetLangPackRequest{
			LangPack: "tdesktop",
			LangCode: "zh-hans",
		})
		if err != nil {
			t.Fatalf("[%s] LangpackGetLangPack failed: %v", label, err)
		}
		lpDiff := lpRes.(*tg.LangPackDifference)
		if lpDiff.Version != fdbLangPackVersion {
			t.Fatalf("[%s] LangpackGetLangPack version=%d want %d", label, lpDiff.Version, fdbLangPackVersion)
		}
		assertStringsDomain(label+"/LangpackGetLangPack", lpDiff.Strings, wantDomain, true, forbiddenDomains...)

		// 3b. Legacy langpack.getLangPack#9ab5c58e
		var rawGetLP bin.Buffer
		rawGetLP.PutID(0x9ab5c58e)
		rawGetLP.PutString("zh-hans")
		legacyLPRes, err := gw.dispatchRPC(&reqCtx{
			ctx:     t.Context(),
			session: s,
			buf:     &rawGetLP,
		}, 0x9ab5c58e)
		if err != nil {
			t.Fatalf("[%s] legacy langpack.getLangPack#9ab5c58e failed: %v", label, err)
		}
		legacyLPDiff := legacyLPRes.(*tg.LangPackDifference)
		if legacyLPDiff.Version != fdbLangPackVersion {
			t.Fatalf("[%s] legacy 0x9ab5c58e version=%d want %d", label, legacyLPDiff.Version, fdbLangPackVersion)
		}
		assertStringsDomain(label+"/legacy-0x9ab5c58e", legacyLPDiff.Strings, wantDomain, true, forbiddenDomains...)

		// 4a. LangpackGetStrings (all 11 domain-bearing keys)
		strRes, err := callRPC(t, gw, s, &tg.LangpackGetStringsRequest{
			LangPack: "tdesktop",
			LangCode: "zh-hans",
			Keys:     allDomainKeys,
		})
		if err != nil {
			t.Fatalf("[%s] LangpackGetStrings failed: %v", label, err)
		}
		strElems := strRes.(*tg.LangPackStringClassVector).Elems
		if len(strElems) != len(allDomainKeys) {
			t.Fatalf("[%s] LangpackGetStrings returned %d strings, want %d", label, len(strElems), len(allDomainKeys))
		}
		assertStringsDomain(label+"/LangpackGetStrings", strElems, wantDomain, false, forbiddenDomains...)

		// 4b. Legacy langpack.getStrings#2e1ee318 (all 11 domain-bearing keys)
		var rawGetStr bin.Buffer
		rawGetStr.PutID(0x2e1ee318)
		rawGetStr.PutString("zh-hans")
		rawGetStr.PutVectorHeader(len(allDomainKeys))
		for _, k := range allDomainKeys {
			rawGetStr.PutString(k)
		}
		legacyStrRes, err := gw.dispatchRPC(&reqCtx{
			ctx:     t.Context(),
			session: s,
			buf:     &rawGetStr,
		}, 0x2e1ee318)
		if err != nil {
			t.Fatalf("[%s] legacy langpack.getStrings#2e1ee318 failed: %v", label, err)
		}
		legacyStrElems := legacyStrRes.(*tg.LangPackStringClassVector).Elems
		if len(legacyStrElems) != len(allDomainKeys) {
			t.Fatalf("[%s] legacy 0x2e1ee318 returned %d strings, want %d", label, len(legacyStrElems), len(allDomainKeys))
		}
		assertStringsDomain(label+"/legacy-0x2e1ee318", legacyStrElems, wantDomain, false, forbiddenDomains...)

		// 5. LangpackGetDifference (FromVersion: 9 -> Version: 10)
		diffRes, err := callRPC(t, gw, s, &tg.LangpackGetDifferenceRequest{
			LangPack:    "tdesktop",
			LangCode:    "zh-hans",
			FromVersion: 9,
		})
		if err != nil {
			t.Fatalf("[%s] LangpackGetDifference failed: %v", label, err)
		}
		diff := diffRes.(*tg.LangPackDifference)
		if diff.FromVersion != 9 || diff.Version != fdbLangPackVersion {
			t.Fatalf("[%s] LangpackGetDifference metadata mismatch: from=%d ver=%d", label, diff.FromVersion, diff.Version)
		}
		assertStringsDomain(label+"/LangpackGetDifference", diff.Strings, wantDomain, true, forbiddenDomains...)
	}

	// 3. Direct Gateway cfg.PublicLinkDomain override (100% isolated from env vars!)
	t.Setenv("PUBLIC_LINK_DOMAIN", "")
	t.Setenv("PUBLIC_API_URL", "")
	t.Setenv("PUBLIC_BASE_URL", "")

	gw, _, _, _, _, _, cleanup := newTestGateway(t)
	defer cleanup()
	gw.cfg.PublicLinkDomain = "https://Chat.Custom.Example/"
	s1, _ := signInTestSession(t, gw, 92702, "test01", "Test123456!")

	assertAllGatewayLangPackRPCs("direct-cfg-normalized", gw, s1, customDomain, config.DefaultPublicLinkDomain)

	// Confirm non-desktop packs remain empty even with custom domain
	for _, mob := range []string{"android", "ios"} {
		if elems := fdbLangStringsForPackForDomain(mob, "zh-hans", allDomainKeys, customDomain); len(elems) != 0 {
			t.Fatalf("expected nil/empty strings for mobile pack %q with custom domain, got %d", mob, len(elems))
		}
		if lp := buildLangPackResponseForDomain(mob, "zh-hans", customDomain); len(lp.Strings) != 0 || lp.Version != fdbLangPackVersion {
			t.Fatalf("expected empty mobile pack %q response v%d, got len=%d ver=%d", mob, fdbLangPackVersion, len(lp.Strings), lp.Version)
		}
		if diff := buildLangPackDifferenceResponseForDomain(mob, "zh-hans", 9, customDomain); len(diff.Strings) != 0 || diff.Version != fdbLangPackVersion {
			t.Fatalf("expected empty mobile pack %q diff v%d, got len=%d ver=%d", mob, fdbLangPackVersion, len(diff.Strings), diff.Version)
		}
	}

	// 3b. Split-brain guard: gw.cfg.PublicLinkDomain MUST override conflicting PUBLIC_LINK_DOMAIN env var across ALL 5 RPCs
	const envOnlyDomain = "env-only.example.net"
	const cfgOnlyDomain = "cfg-only.example.org"
	t.Setenv("PUBLIC_LINK_DOMAIN", envOnlyDomain)
	gw.cfg.PublicLinkDomain = cfgOnlyDomain

	assertAllGatewayLangPackRPCs("split-brain-cfg-precedence", gw, s1, cfgOnlyDomain, envOnlyDomain, config.DefaultPublicLinkDomain)

	// 4. Concurrent -race safety: simultaneous rewrites, *ForDomain builders, AND real TL wire Encode(&buf)
	// must NEVER race on (*tg.LangPackStringPluralized).Flags or mutate shared langPackZhAll cache.
	t.Setenv("PUBLIC_LINK_DOMAIN", "")
	t.Setenv("PUBLIC_API_URL", "")
	t.Setenv("PUBLIC_BASE_URL", "")

	var wg sync.WaitGroup
	startMixed := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startMixed
			dom := fmt.Sprintf("tenant-%d.example.org", idx)
			if idx%4 == 0 {
				// Concurrent default-domain full pack + real TL wire Encode(&buf)
				defLP := buildLangPackResponseForDomain("tdesktop", "zh-hans", config.DefaultPublicLinkDomain)
				if len(defLP.Strings) != len(langPackZhAll) {
					t.Errorf("goroutine %d unexpected default pack len=%d want %d", idx, len(defLP.Strings), len(langPackZhAll))
					return
				}
				checkedFlat, checkedPlural := false, false
				for j, cached := range langPackZhAll {
					switch cs := cached.(type) {
					case *tg.LangPackString:
						if !checkedFlat {
							if s, ok := defLP.Strings[j].(*tg.LangPackString); !ok || s != cs {
								t.Errorf("goroutine %d expected read-only *tg.LangPackString sharing on %q", idx, cs.Key)
							}
							checkedFlat = true
						}
					case *tg.LangPackStringPluralized:
						if !checkedPlural {
							if p, ok := defLP.Strings[j].(*tg.LangPackStringPluralized); !ok || p == cs {
								t.Errorf("goroutine %d expected distinct cloned *tg.LangPackStringPluralized on %q", idx, cs.Key)
							}
							checkedPlural = true
						}
					}
					if checkedFlat && checkedPlural {
						break
					}
				}
				var defBuf bin.Buffer
				if err := defLP.Encode(&defBuf); err != nil || defBuf.Len() == 0 {
					t.Errorf("goroutine %d default defLP.Encode failed: err=%v len=%d", idx, err, defBuf.Len())
				}
			}

			items := rewriteLangStringsForDomain(langPackZhAll, dom)
			found := false
			for _, it := range items {
				if s, ok := it.(*tg.LangPackString); ok && s.Key == "lng_translate_cocoon_everyone_domain" {
					if s.Value != dom {
						t.Errorf("goroutine %d expected %q, got %q", idx, dom, s.Value)
					}
					found = true
					break
				}
			}
			if !found {
				t.Errorf("goroutine %d missing lng_translate_cocoon_everyone_domain", idx)
			}
			var itemsBuf bin.Buffer
			if err := (&tg.LangPackDifference{
				LangCode:    "zh-hans",
				FromVersion: 0,
				Version:     fdbLangPackVersion,
				Strings:     items,
			}).Encode(&itemsBuf); err != nil || itemsBuf.Len() == 0 {
				t.Errorf("goroutine %d rewritten items Encode failed: err=%v len=%d", idx, err, itemsBuf.Len())
			}

			filtered := fdbLangStringsForDomain("zh-hans", allDomainKeys, dom)
			if len(filtered) != len(allDomainKeys) {
				t.Errorf("goroutine %d fdbLangStringsForDomain len=%d want %d", idx, len(filtered), len(allDomainKeys))
			}
			for _, it := range filtered {
				if s, ok := it.(*tg.LangPackString); ok {
					if !strings.Contains(s.Value, dom) || strings.Contains(s.Value, config.DefaultPublicLinkDomain) {
						t.Errorf("goroutine %d filtered key %q=%q not rewritten to %q", idx, s.Key, s.Value, dom)
					}
				}
			}
			var filteredBuf bin.Buffer
			if err := (&tg.LangPackStringClassVector{Elems: filtered}).Encode(&filteredBuf); err != nil || filteredBuf.Len() == 0 {
				t.Errorf("goroutine %d filtered vector Encode failed: err=%v len=%d", idx, err, filteredBuf.Len())
			}

			diff := buildLangPackDifferenceResponseForDomain("tdesktop", "zh-hans", 9, dom)
			if diff.Version != fdbLangPackVersion || len(diff.Strings) != len(langPackZhAll) {
				t.Errorf("goroutine %d unexpected diff meta ver=%d len=%d", idx, diff.Version, len(diff.Strings))
			}
			var diffBuf bin.Buffer
			if err := diff.Encode(&diffBuf); err != nil || diffBuf.Len() == 0 {
				t.Errorf("goroutine %d custom diff.Encode failed: err=%v len=%d", idx, err, diffBuf.Len())
			}
		}(i)
	}
	close(startMixed)
	wg.Wait()

	// 4b. Real concurrent wire-level callRPC + Encode(&buf) -race tests on BOTH default and custom domains
	pluralProbeKeys := []string{
		"lng_confcall_already_joined_many",
		"lng_saved_gif_limit_more",
		"lng_business_limit_reached",
		"lng_stories_views",
	}
	pluralAndDomainKeys := make([]string, 0, len(allDomainKeys)+len(pluralProbeKeys))
	pluralAndDomainKeys = append(pluralAndDomainKeys, allDomainKeys...)
	pluralAndDomainKeys = append(pluralAndDomainKeys, pluralProbeKeys...)

	s2, _ := signInTestSession(t, gw, 92721, "test02", "Test123456!")
	s3, _ := signInTestSession(t, gw, 92722, "admin", "Admin123456!")
	s4, _ := signInTestSession(t, gw, 92723, "test01", "Test123456!")
	wireSessions := []*liveSession{s1, s2, s3, s4}

	runConcurrentWireGatewayProbe := func(label string, cfgDomain string, wantDomain string, forbiddenDomains ...string) {
		t.Helper()
		gw.cfg.PublicLinkDomain = cfgDomain

		const workers = 8
		startCh := make(chan struct{})
		var wireWG sync.WaitGroup
		for i := 0; i < workers; i++ {
			wireWG.Add(1)
			go func(idx int, sess *liveSession) {
				defer wireWG.Done()
				<-startCh
				for iter := 0; iter < 2; iter++ {
					// 1) LangpackGetDifference(FromVersion: 9) via real callRPC + explicit wire Encode(&buf)
					diffRes, err := callRPC(t, gw, sess, &tg.LangpackGetDifferenceRequest{
						LangPack:    "tdesktop",
						LangCode:    "zh-hans",
						FromVersion: 9,
					})
					if err != nil {
						t.Errorf("[%s] worker=%d iter=%d LangpackGetDifference failed: %v", label, idx, iter, err)
						return
					}
					diffObj, ok := diffRes.(*tg.LangPackDifference)
					if !ok || diffObj.FromVersion != 9 || diffObj.Version != fdbLangPackVersion || len(diffObj.Strings) < 6511 {
						t.Errorf("[%s] worker=%d iter=%d unexpected diff response: %T", label, idx, iter, diffRes)
						return
					}
					if err := validateStringsDomain(label+"/diff", diffObj.Strings, wantDomain, true, forbiddenDomains...); err != nil {
						t.Error(err)
						return
					}
					var diffWire bin.Buffer
					if err := diffObj.Encode(&diffWire); err != nil || diffWire.Len() == 0 {
						t.Errorf("[%s] worker=%d iter=%d direct diffObj.Encode failed: err=%v len=%d", label, idx, iter, err, diffWire.Len())
						return
					}

					// 2) LangpackGetLangPack via real callRPC + explicit wire Encode(&buf)
					lpRes, err := callRPC(t, gw, sess, &tg.LangpackGetLangPackRequest{
						LangPack: "tdesktop",
						LangCode: "zh-hans",
					})
					if err != nil {
						t.Errorf("[%s] worker=%d iter=%d LangpackGetLangPack failed: %v", label, idx, iter, err)
						return
					}
					lpObj, ok := lpRes.(*tg.LangPackDifference)
					if !ok || lpObj.Version != fdbLangPackVersion || len(lpObj.Strings) < 6511 {
						t.Errorf("[%s] worker=%d iter=%d unexpected getLangPack response: %T", label, idx, iter, lpRes)
						return
					}
					if err := validateStringsDomain(label+"/getLangPack", lpObj.Strings, wantDomain, true, forbiddenDomains...); err != nil {
						t.Error(err)
						return
					}
					var lpWire bin.Buffer
					if err := lpObj.Encode(&lpWire); err != nil || lpWire.Len() == 0 {
						t.Errorf("[%s] worker=%d iter=%d direct lpObj.Encode failed: err=%v len=%d", label, idx, iter, err, lpWire.Len())
						return
					}

					// 3) LangpackGetStrings with BOTH plural keys and all 11 domain keys via real callRPC + explicit wire Encode(&buf)
					strRes, err := callRPC(t, gw, sess, &tg.LangpackGetStringsRequest{
						LangPack: "tdesktop",
						LangCode: "zh-hans",
						Keys:     pluralAndDomainKeys,
					})
					if err != nil {
						t.Errorf("[%s] worker=%d iter=%d LangpackGetStrings failed: %v", label, idx, iter, err)
						return
					}
					strVec, ok := strRes.(*tg.LangPackStringClassVector)
					if !ok || len(strVec.Elems) != len(pluralAndDomainKeys) {
						t.Errorf("[%s] worker=%d iter=%d unexpected getStrings response: %T len=%d", label, idx, iter, strRes, len(strVec.Elems))
						return
					}
					pluralHits := 0
					for _, elem := range strVec.Elems {
						if _, isP := elem.(*tg.LangPackStringPluralized); isP {
							pluralHits++
						}
					}
					if pluralHits != len(pluralProbeKeys) {
						t.Errorf("[%s] worker=%d iter=%d expected %d plural strings, got %d", label, idx, iter, len(pluralProbeKeys), pluralHits)
						return
					}
					if err := validateStringsDomain(label+"/getStrings", strVec.Elems, wantDomain, false, forbiddenDomains...); err != nil {
						t.Error(err)
						return
					}
					var strWire bin.Buffer
					if err := strVec.Encode(&strWire); err != nil || strWire.Len() == 0 {
						t.Errorf("[%s] worker=%d iter=%d direct strVec.Encode failed: err=%v len=%d", label, idx, iter, err, strWire.Len())
						return
					}
				}
			}(i, wireSessions[i%len(wireSessions)])
		}
		close(startCh)
		wireWG.Wait()
	}

	runConcurrentWireGatewayProbe("concurrent-wire-default-domain", "", config.DefaultPublicLinkDomain)
	runConcurrentWireGatewayProbe("concurrent-wire-custom-domain", "custom.example.org", "custom.example.org", config.DefaultPublicLinkDomain)

	// Verify shared cache still holds DefaultPublicLinkDomain intact on ALL 11 domain-bearing keys
	// AND all 376 pluralized entries remain intact and unmutated.
	cacheDomainHits := 0
	cachePluralHits := 0
	domainKeySet := make(map[string]struct{}, len(allDomainKeys))
	for _, k := range allDomainKeys {
		domainKeySet[k] = struct{}{}
	}
	for _, it := range langPackZhAll {
		switch s := it.(type) {
		case *tg.LangPackString:
			if _, tracked := domainKeySet[s.Key]; tracked {
				cacheDomainHits++
				if !strings.Contains(s.Value, config.DefaultPublicLinkDomain) {
					t.Fatalf("shared langPackZhAll cache key %q was mutated! got %q", s.Key, s.Value)
				}
			}
		case *tg.LangPackStringPluralized:
			cachePluralHits++
			if oneVal, ok := s.GetOneValue(); !ok || strings.TrimSpace(oneVal) == "" || strings.TrimSpace(s.OtherValue) == "" {
				t.Fatalf("shared langPackZhAll plural key %q was corrupted: %+v", s.Key, s)
			}
		}
	}
	if cacheDomainHits != len(allDomainKeys) {
		t.Fatalf("expected %d domain keys in shared langPackZhAll cache, found %d", len(allDomainKeys), cacheDomainHits)
	}
	if cachePluralHits < 376 {
		t.Fatalf("expected >= 376 plural keys intact in shared langPackZhAll cache, found %d", cachePluralHits)
	}
}
