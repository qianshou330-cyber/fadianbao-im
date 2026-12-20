-- Round 21 (v4.6.12): Update default seeded xwl1287 mini app URL to https://dasfdjghgkghgd.com
-- and restore official inline_webview (non-fullscreen) modal mode with clean SSL/route defaults.
-- Fully idempotent: only updates rows still pointing at the legacy xwl1287.com default URL,
-- and leaves use_compat_proxy unchanged for compatibility fallback.

UPDATE mini_apps
SET url = 'https://dasfdjghgkghgd.com',
    open_mode = 'inline_webview',
    allow_insecure_ssl = FALSE,
    pinned_ssl_sha256 = '',
    fallback_url = '',
    route_mode = 'enterprise_first',
    updated_at = NOW()
WHERE slug = 'xwl1287'
  AND (url = 'https://xwl1287.com' OR url = 'https://xwl1287.com/');
