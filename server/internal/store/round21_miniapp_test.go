package store

import (
	"context"
	"strings"
	"testing"

	"fadianbao/server/internal/models"
	"fadianbao/server/migrations"
)

func TestRound21DefaultSeedMiniAppAndNormalizeOpenMode(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()

	seed, err := st.GetMiniAppBySlug(ctx, "xwl1287")
	if err != nil || seed == nil {
		t.Fatalf("expected seeded xwl1287 mini app, err=%v", err)
	}
	if seed.URL != "https://dasfdjghgkghgd.com" {
		t.Fatalf("expected default seed URL https://dasfdjghgkghgd.com, got %q", seed.URL)
	}
	if seed.OpenMode != "inline_webview" {
		t.Fatalf("expected default seed OpenMode inline_webview, got %q", seed.OpenMode)
	}
	if !seed.UseCompatProxy {
		t.Fatalf("expected default seed UseCompatProxy=true preserved")
	}
	if seed.AllowInsecureSSL || seed.PinnedSSLSHA256 != "" || seed.FallbackURL != "" || seed.RouteMode != "enterprise_first" {
		t.Fatalf("unexpected default seed SSL/route settings: %+v", seed)
	}

	// Empty and invalid open_mode must normalize to inline_webview
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: "inline_webview"},
		{name: "invalid", input: "bogus_mode", want: "inline_webview"},
		{name: "inline", input: "inline_webview", want: "inline_webview"},
		{name: "fullscreen_webview", input: "fullscreen_webview", want: "fullscreen_webview"},
		{name: "fullscreen", input: "fullscreen", want: "fullscreen"},
		{name: "external_browser", input: "external_browser", want: "external_browser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &models.MiniApp{
				Slug:        "r21_" + tc.name,
				Title:       "R21 " + tc.name,
				BotUsername: "r21_" + tc.name + "_bot",
				URL:         "https://example.invalid/" + tc.name,
				OpenMode:    tc.input,
				Enabled:     true,
			}
			if err := st.CreateMiniApp(ctx, app); err != nil {
				t.Fatalf("CreateMiniApp(%s): %v", tc.name, err)
			}
			if app.OpenMode != tc.want {
				t.Fatalf("OpenMode(%q): got %q, want %q", tc.input, app.OpenMode, tc.want)
			}
		})
	}

	// Verify embedded migration 024 SQL is present, idempotent, and preserves use_compat_proxy
	sqlText := migrations.V4612Round21MiniAppDefaultURLAndInlineSQL
	for _, mustContain := range []string{
		"UPDATE mini_apps",
		"url = 'https://dasfdjghgkghgd.com'",
		"open_mode = 'inline_webview'",
		"allow_insecure_ssl = FALSE",
		"pinned_ssl_sha256 = ''",
		"fallback_url = ''",
		"route_mode = 'enterprise_first'",
		"WHERE slug = 'xwl1287'",
		"url = 'https://xwl1287.com'",
		"url = 'https://xwl1287.com/'",
	} {
		if !strings.Contains(sqlText, mustContain) {
			t.Fatalf("migration 024 missing expected clause %q:\n%s", mustContain, sqlText)
		}
	}
	if strings.Contains(strings.ToLower(sqlText), "use_compat_proxy") {
		// Comment mention is fine; ensure no SET assignment modifies use_compat_proxy
		for _, line := range strings.Split(sqlText, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "--") {
				continue
			}
			if strings.Contains(strings.ToLower(trimmed), "use_compat_proxy") {
				t.Fatalf("migration 024 must preserve use_compat_proxy unchanged, found SQL line: %q", line)
			}
		}
	}
}
