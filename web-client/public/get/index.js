const DOWNLOAD_CENTER_URL = 'https://dl.aiwl2027.com/';
const LATEST_RELEASE_API_URL = `${DOWNLOAD_CENTER_URL}latest.json`;
const LATEST_RELEASE_WEB_URL = DOWNLOAD_CENTER_URL;
const WEB_APP_URL = '/';

const platform = getPlatform();
const currentPage = location.href.includes('mac.html')
  ? 'mac'
  : location.href.includes('unsupported.html')
    ? 'unsupported'
    : 'index';

// Request latest release manifest from FaDianBao download center (China-accessible)
const packagesPromise = fetch(LATEST_RELEASE_API_URL, { cache: 'no-store' })
  .then((response) => (response.ok ? response.json() : undefined))
  .then((data) => {
    if (!data || typeof data !== 'object') {
      return { $version: '4.6.4' };
    }
    const platforms = data.platforms || {};
    return {
      $version: data.version || data.name || '4.6.4',
      win: platforms.windows?.url || data.win || DOWNLOAD_CENTER_URL,
      linux: platforms.linux?.url || data.linux || DOWNLOAD_CENTER_URL,
      'mac-arm': platforms['darwin-aarch64']?.url || data.mac_arm || DOWNLOAD_CENTER_URL,
      'mac-x64': platforms['darwin-x86_64']?.url || data.mac_x64 || DOWNLOAD_CENTER_URL,
    };
  })
  .catch(() => ({
    $version: '4.6.4',
    win: DOWNLOAD_CENTER_URL,
    linux: DOWNLOAD_CENTER_URL,
    'mac-arm': DOWNLOAD_CENTER_URL,
    'mac-x64': DOWNLOAD_CENTER_URL,
  }));

(function init() {
  if (platform === 'Windows') {
    if (currentPage === 'index') {
      setupDownloadButton();
      setupVersion();
    }
  } else if (platform === 'macOS') {
    if (currentPage !== 'mac') {
      redirectToMac();
    } else {
      setupVersion();
    }
  } else if (currentPage !== 'unsupported') {
    redirectToUnsupported();
  }
}());

function getPlatform() {
  const {
    userAgent,
    platform,
  } = window.navigator;

  const iosPlatforms = ['iPhone', 'iPad', 'iPod'];
  if (
    iosPlatforms.indexOf(platform) !== -1
    || (platform === 'MacIntel' && ('maxTouchPoints' in navigator && navigator.maxTouchPoints > 2))
  ) {
    return 'iOS';
  }

  const macosPlatforms = ['Macintosh', 'MacIntel', 'MacPPC', 'Mac68K'];
  if (macosPlatforms.indexOf(platform) !== -1) return 'macOS';

  const windowsPlatforms = ['Win32', 'Win64', 'Windows', 'WinCE'];
  if (windowsPlatforms.indexOf(platform) !== -1) return 'Windows';

  if (/Android/.test(userAgent)) return 'Android';

  if (/Linux/.test(platform)) return 'Linux';

  return undefined;
}

function setupDownloadButton() {
  document.addEventListener('DOMContentLoaded', () => {
    const downloadBtn = document.querySelector('.download-btn');
    if (downloadBtn && platform) {
      downloadBtn.textContent = `立即下载（${platform}）`;
    }
  });
}

function setupVersion() {
  document.addEventListener('DOMContentLoaded', () => {
    packagesPromise.then((packages) => {
      const version = packages?.$version;
      if (typeof version !== 'string' || !/^[\w .-]+$/.test(version)) return;

      const versionEl = document.querySelector('.version');
      if (versionEl) {
        versionEl.textContent = `v${version} · `;
      }
    });
  });
}

function redirectToMac() {
  location.href = './mac.html';
}

function redirectToUnsupported() {
  location.href = './unsupported.html';
}

function redirectToWeb() {
  location.href = WEB_APP_URL;
}

function redirectToFullList() {
  location.href = LATEST_RELEASE_WEB_URL;
}

function downloadDefault() {
  if (platform === 'Windows') {
    download('win');
  } else if (platform === 'macOS') {
    redirectToMac();
  } else {
    redirectToFullList();
  }
}

function download(targetPlatform) {
  packagesPromise.then((packages) => {
    const targetUrl = packages?.[targetPlatform] || DOWNLOAD_CENTER_URL;
    location.href = targetUrl;
  });
}
