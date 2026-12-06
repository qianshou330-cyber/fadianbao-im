// FaDianBao (发电报) Browser Compatibility Check & HTTP Non-Secure Context Polyfills
(function initFdbCompat() {
  // 1. Lightweight in-memory WebLocks polyfill for plain http://<IP>:<PORT> deployments
  if (typeof navigator !== 'undefined' && typeof navigator.locks === 'undefined') {
    var lockQueues = {};
    var locksPolyfill = {
      request: function(name, optionsOrCallback, maybeCallback) {
        var opts = typeof optionsOrCallback === 'function' ? {} : (optionsOrCallback || {});
        var cb = typeof optionsOrCallback === 'function' ? optionsOrCallback : maybeCallback;
        if (typeof cb !== 'function') return Promise.resolve();
        var prev = lockQueues[name] || Promise.resolve();
        if (opts && opts.ifAvailable && lockQueues[name]) {
          return Promise.resolve().then(function() { return cb(null); });
        }
        var run = prev.catch(function() {}).then(function() {
          return cb({ name: name, mode: (opts && opts.mode) || 'exclusive' });
        });
        var cleanup = run.finally(function() {
          if (lockQueues[name] === cleanup) {
            delete lockQueues[name];
          }
        });
        lockQueues[name] = cleanup;
        return run;
      },
      query: function() {
        return Promise.resolve({ held: [], pending: [] });
      },
    };
    try {
      Object.defineProperty(navigator, 'locks', {
        value: locksPolyfill,
        configurable: true,
        writable: false,
      });
    } catch (e) {
      // ignore read-only navigator
    }
  }

  // 2. crypto.randomUUID polyfill for plain http://<IP>:<PORT> non-secure contexts
  if (typeof window !== 'undefined' && window.crypto && typeof window.crypto.randomUUID !== 'function') {
    try {
      window.crypto.randomUUID = function() {
        var bytes = new Uint8Array(16);
        window.crypto.getRandomValues(bytes);
        bytes[6] = (bytes[6] & 0x0f) | 0x40;
        bytes[8] = (bytes[8] & 0x3f) | 0x80;
        var hex = Array.from(bytes, function(b) { return b.toString(16).padStart(2, '0'); }).join('');
        return hex.slice(0, 8) + '-' + hex.slice(8, 12) + '-' + hex.slice(12, 16) + '-' + hex.slice(16, 20) + '-' + hex.slice(20);
      };
    } catch (e) {
      // ignore
    }
  }

  var hasPromise = typeof Promise !== 'undefined';
  var hasWebSockets = typeof WebSocket !== 'undefined';
  var hasObjectFromEntries = typeof Object.fromEntries !== 'undefined';
  var hasResizeObserver = typeof window.ResizeObserver !== 'undefined';
  var hasCssSupports = window.CSS && typeof window.CSS.supports === 'function';
  var hasIntl = typeof window.Intl !== 'undefined';
  var hasDisplayNames = hasIntl && typeof Intl.DisplayNames !== 'undefined';
  var hasPluralRules = hasIntl && typeof Intl.PluralRules !== 'undefined';
  var hasNumberFormat = hasIntl && typeof Intl.NumberFormat !== 'undefined';
  var hasBigInt = typeof BigInt !== 'undefined';
  var hasBroadcastChannel = typeof BroadcastChannel !== 'undefined';
  var hasArrayAt = typeof new Array(0).at !== 'undefined';
  var hasDecompressionStream = typeof DecompressionStream !== 'undefined';

  // Note: WebCrypto subtle & WebLocks are intentionally NOT required so HTTP IP:port private nodes work cleanly.
  var isCompatible = hasPromise && hasWebSockets && hasObjectFromEntries && hasResizeObserver
    && hasCssSupports && hasDisplayNames && hasPluralRules && hasNumberFormat && hasBigInt && hasBroadcastChannel
    && hasArrayAt && hasDecompressionStream;

  if (isCompatible || (window.localStorage && window.localStorage.getItem('tt-ignore-compat'))) {
    window.isCompatTestPassed = true;
    return;
  }

  document.title = '浏览器版本过低 - 发电报';
  document.body.setAttribute('style', 'height: 100%; margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: #0f1115; color: #e5e7eb;');
  document.body.innerHTML = '<table style="width:100%;height:100%;border-collapse:collapse"><tr><td style="vertical-align:middle;text-align:center"><div style="display:inline-block;padding:24px"><img src="./fadianbao-logo.png" style="width:72px;height:72px;border-radius:18px;margin-bottom:16px"><h3>当前浏览器版本过低</h3><p style="color:#9ca3af">请升级至最新版 Chrome / Edge / Safari 浏览器，或下载发电报桌面客户端。</p><a id="ignore" href="#" style="color:#3390ec">仍要继续访问</a></div></table>';

  if (!window.ignore || !window.ignore.addEventListener) return;
  window.ignore.addEventListener('click', function() {
    window.localStorage.setItem('tt-ignore-compat', '1');
    window.location.reload();
  });
})();
