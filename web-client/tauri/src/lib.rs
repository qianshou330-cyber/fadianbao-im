use std::collections::HashMap;
use std::sync::{LazyLock, Mutex};

use serde_json::json;
use tauri::{Emitter, LogicalPosition, Manager, webview::DownloadEvent};
use url::Url;
use uuid::Uuid;

mod deeplink;
use deeplink::Deeplink;

mod tray;
mod window;
use crate::window::{WINDOW_STATES, WindowState};

#[cfg(target_os = "macos")]
mod mac;
#[cfg(target_os = "macos")]
mod webkit;

#[derive(Debug)]
pub struct AppStateStruct {
  pub notification_count: i32,
  pub is_muted: bool,
}

impl Default for AppStateStruct {
  fn default() -> Self {
    Self {
      notification_count: 0,
      is_muted: false,
    }
  }
}

pub type AppState = Mutex<AppStateStruct>;

pub const TRAFFIC_LIGHT_POSITION_OVERLAY_LEGACY: LogicalPosition<f64> = LogicalPosition::new(26.0, 46.0);
pub const TRAFFIC_LIGHT_POSITION_OVERLAY_26: LogicalPosition<f64> = LogicalPosition::new(26.0, 50.0);
pub const TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE_LEGACY: LogicalPosition<f64> = LogicalPosition::new(16.0, 30.0);
pub const TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE_26: LogicalPosition<f64> = LogicalPosition::new(16.0, 34.0);
pub const TRAFFIC_LIGHT_POSITION_DEFAULT: LogicalPosition<f64> = LogicalPosition::new(14.0, 19.0);

pub static TRAFFIC_LIGHT_POSITION_OVERLAY: LazyLock<LogicalPosition<f64>> = LazyLock::new(|| {
  if let tauri_plugin_os::Version::Semantic(major, _, _) = tauri_plugin_os::version() {
      if major >= 26 {
          return TRAFFIC_LIGHT_POSITION_OVERLAY_26;
      }
  }
  TRAFFIC_LIGHT_POSITION_OVERLAY_LEGACY
});

pub static TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE: LazyLock<LogicalPosition<f64>> = LazyLock::new(|| {
  if let tauri_plugin_os::Version::Semantic(major, _, _) = tauri_plugin_os::version() {
      if major >= 26 {
          return TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE_26;
      }
  }
  TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE_LEGACY
});

pub const WINDOW_WIDTH: f64 = 1088.0;
pub const WINDOW_HEIGHT: f64 = 700.0;
pub const WINDOW_MIN_WIDTH: f64 = 360.0;
pub const WINDOW_MIN_HEIGHT: f64 = 200.0;

pub static LAST_URL: LazyLock<std::sync::Mutex<String>> =
  LazyLock::new(|| std::sync::Mutex::new(BASE_URL.to_string()));

pub const DEFAULT_WINDOW_TITLE: &str = match std::option_env!("APP_TITLE") {
  Some(title) => title,
  None => "发电报",
};

pub const BASE_URL: &str = match std::option_env!("BASE_URL") {
  Some(url) => url,
  None => "index.html",
};

pub const WITH_UPDATER: &str = match std::option_env!("WITH_UPDATER") {
  Some(str) => str,
  None => "false",
};

pub(crate) fn strip_hash_from_url(url: &str) -> String {
  if let Ok(mut parsed_url) = Url::parse(url) {
    parsed_url.set_fragment(None);
    parsed_url.to_string()
  } else {
    url.to_string()
  }
}

pub(crate) fn save_window_url(app: &tauri::AppHandle, window_label: &str) {
  if let Some(webview_window) = app.get_webview_window(window_label) {
    if let Ok(current_url) = webview_window.url() {
      let url_without_hash = strip_hash_from_url(current_url.as_str());
      if let Ok(mut last_url) = LAST_URL.lock() {
        *last_url = url_without_hash;
      }
    }
  }
}

pub fn run() {
  let app = tauri::Builder::default()
    .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
      let active_windows = app.windows();
      if active_windows.len() >= 1 {
        let window = active_windows.values().next().unwrap();
        window.set_focus().unwrap_or_default();
      } else {
        open_new_window(app.clone(), BASE_URL.to_string()).unwrap();
      }
    }))
    .plugin(tauri_plugin_os::init())
    .plugin(tauri_plugin_fs::init())
    .plugin(tauri_plugin_shell::init())
    .plugin(tauri_plugin_notification::init())
    .plugin(tauri_plugin_log::Builder::default().build())
    .plugin(tauri_plugin_window_state::Builder::default().build())
    .plugin(tauri_plugin_deep_link::init())
    .plugin(tauri_plugin_process::init());

  let app = app.on_window_event(|window, event| match event {
    tauri::WindowEvent::CloseRequested { api, .. } => {
      let active_windows = window.app_handle().windows();

      if active_windows.len() == 1 {
        // Save current URL before hiding the last window
        save_window_url(&window.app_handle(), window.label());

        #[cfg(target_os = "macos")]
        window.app_handle().hide().unwrap_or_default();
        #[cfg(not(target_os = "macos"))]
        window.hide().unwrap_or_default();
        api.prevent_close();
      }
    }
    tauri::WindowEvent::ThemeChanged(_) => {
      #[cfg(target_os = "macos")]
      if let Some(base_window) = window.app_handle().get_window(window.label()) {
        if let Ok(mut states) = WINDOW_STATES.lock() {
          if let Some(state) = states.get_mut(window.label()) {
            let title = if state.is_overlay {
              "".to_string()
            } else {
              state.title.clone()
            };
            let traffic_position = if state.is_overlay {
              if state.is_mobile {
                *TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE
              } else {
                *TRAFFIC_LIGHT_POSITION_OVERLAY
              }
            } else {
              TRAFFIC_LIGHT_POSITION_DEFAULT
            };
            mac::update_window_title(base_window.clone(), title, traffic_position);
          }
        }
      }
    }
    tauri::WindowEvent::Destroyed => {
      if let Ok(mut states) = WINDOW_STATES.lock() {
        states.remove(window.label());
      }
    }
    _ => {}
  });

  let app = app.setup(|app| {
    // Manage app state
    app.manage(AppState::new(AppStateStruct::default()));

    let _main_window = open_new_window(app.handle().clone(), BASE_URL.to_string())
      .expect("Failed to open main window");

    let deeplink = Deeplink::init();
    if let Err(err) = deeplink.setup(app.handle()) {
      log::error!("Failed to setup deeplink: {:?}", err);
    }

    if WITH_UPDATER == "true" {
      app
        .handle()
        .plugin(tauri_plugin_updater::Builder::new().build())?;
    }

    crate::tray::TrayManager::init(app.handle().clone())?;

    Ok(())
  });

  let app = app.invoke_handler(tauri::generate_handler![
    mark_title_bar_overlay,
    set_notifications_count,
    set_window_title,
    open_new_window_cmd,
    save_current_url,
    set_menu_translations,
    native_http_request,
    native_http_binary,
    native_install_exe_update
  ]);

  app
    .run(tauri::generate_context!())
    .expect("error while running tauri application");
}

#[tauri::command]
#[cfg(target_os = "macos")]
fn mark_title_bar_overlay(window: tauri::WebviewWindow, is_overlay: bool, is_mobile: Option<bool>) {
  use crate::mac;

  let mut is_mobile_val = false;

  if let Ok(mut states) = WINDOW_STATES.lock() {
    if let Some(state) = states.get_mut(window.label()) {
      state.is_overlay = is_overlay;
      // Only `Some` updates the stored flag; `None` keeps the previous value
      if let Some(mobile) = is_mobile {
        state.is_mobile = mobile;
      }
      is_mobile_val = state.is_mobile;
    }
  }

  if is_overlay {
    let position = if is_mobile_val {
      *TRAFFIC_LIGHT_POSITION_OVERLAY_MOBILE
    } else {
      *TRAFFIC_LIGHT_POSITION_OVERLAY
    };

    window
      .set_title_bar_style(tauri::utils::TitleBarStyle::Overlay)
      .unwrap_or_default();

    if let Some(base_window) = window.app_handle().get_window(window.label()) {
      mac::update_window_title(
        base_window.clone(),
        "".to_string(),
        position,
      );
    }
  } else {
    window
      .set_title_bar_style(tauri::utils::TitleBarStyle::Visible)
      .unwrap_or_default();

    // Determine the title we should restore.
    let mut title_to_set = DEFAULT_WINDOW_TITLE.to_string();
    if let Ok(states) = WINDOW_STATES.lock() {
      if let Some(state) = states.get(window.label()) {
        title_to_set = state.title.clone();
      }
    }

    if let Some(base_window) = window.app_handle().get_window(window.label()) {
      mac::update_window_title(
        base_window.clone(),
        title_to_set,
        TRAFFIC_LIGHT_POSITION_DEFAULT,
      );
    }
  }
}

#[tauri::command]
#[cfg(not(target_os = "macos"))]
#[allow(unused_variables)]
fn mark_title_bar_overlay(window: tauri::WebviewWindow, is_overlay: bool, is_mobile: Option<bool>) {
  // noop
}

#[tauri::command]
fn set_notifications_count(
  window: tauri::WebviewWindow,
  amount: i32,
  is_muted: bool,
  state: tauri::State<'_, AppState>,
) {
  // Update app state
  if let Ok(mut app_state) = state.lock() {
    app_state.notification_count = amount;
    app_state.is_muted = is_muted;
  }

  crate::tray::set_notifications_count(&window, amount, is_muted);
}

#[tauri::command]
fn set_menu_translations(translations: HashMap<String, String>) {
  crate::tray::set_menu_translations(translations);
}

#[tauri::command]
fn set_window_title(window: tauri::WebviewWindow, title: String) {
  if let Ok(mut states) = WINDOW_STATES.lock() {
    if let Some(state) = states.get_mut(window.label()) {
      state.title = title.clone();
      if !state.is_overlay {
        window.set_title(&title).unwrap_or_default();
      }
    }
  }
}

#[tauri::command]
async fn open_new_window_cmd(app: tauri::AppHandle, url: String) -> bool {
  open_new_window(app, url).is_ok()
}

static DIRECT_HTTP_CLIENT: LazyLock<reqwest::Client> = LazyLock::new(|| {
  reqwest::Client::builder()
    .no_proxy()
    .pool_max_idle_per_host(16)
    .connect_timeout(std::time::Duration::from_secs(6))
    .build()
    .expect("direct reqwest client")
});

static PROXY_HTTP_CLIENT: LazyLock<reqwest::Client> = LazyLock::new(|| {
  reqwest::Client::builder()
    .pool_max_idle_per_host(16)
    .connect_timeout(std::time::Duration::from_secs(6))
    .build()
    .expect("proxy reqwest client")
});

fn pooled_http_client(no_proxy: bool) -> &'static reqwest::Client {
  if no_proxy {
    &DIRECT_HTTP_CLIENT
  } else {
    &PROXY_HTTP_CLIENT
  }
}

fn encode_base64(input: &[u8]) -> String {
  const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  let mut out = String::with_capacity(((input.len() + 2) / 3) * 4);
  for chunk in input.chunks(3) {
    let b0 = chunk[0] as u32;
    let b1 = if chunk.len() > 1 { chunk[1] as u32 } else { 0 };
    let b2 = if chunk.len() > 2 { chunk[2] as u32 } else { 0 };
    let triple = (b0 << 16) | (b1 << 8) | b2;
    out.push(TABLE[((triple >> 18) & 0x3F) as usize] as char);
    out.push(TABLE[((triple >> 12) & 0x3F) as usize] as char);
    if chunk.len() > 1 {
      out.push(TABLE[((triple >> 6) & 0x3F) as usize] as char);
    } else {
      out.push('=');
    }
    if chunk.len() > 2 {
      out.push(TABLE[(triple & 0x3F) as usize] as char);
    } else {
      out.push('=');
    }
  }
  out
}

#[derive(serde::Deserialize)]
struct NativeHttpRequest {
  url: String,
  method: String,
  headers: Option<HashMap<String, String>>,
  body: Option<String>,
  timeout_ms: Option<u64>,
  bypass_proxy: Option<bool>,
}

#[derive(serde::Serialize)]
struct NativeHttpResponse {
  status: u16,
  body: String,
  content_type: String,
  refresh_token: Option<String>,
}

#[derive(serde::Serialize)]
struct NativeBinaryResponse {
  status: u16,
  body_b64: String,
  content_type: String,
  content_range: Option<String>,
  content_length: Option<u64>,
}

async fn send_native_http(req: &NativeHttpRequest, no_proxy: bool) -> Result<NativeHttpResponse, String> {
  let timeout = std::time::Duration::from_millis(req.timeout_ms.unwrap_or(10_000).clamp(1_000, 180_000));
  let client = pooled_http_client(no_proxy);
  let method = reqwest::Method::from_bytes(req.method.as_bytes()).unwrap_or(reqwest::Method::GET);
  let mut rb = client.request(method, &req.url).timeout(timeout);
  if let Some(hdrs) = &req.headers {
    for (k, v) in hdrs {
      rb = rb.header(k, v);
    }
  }
  if let Some(body) = &req.body {
    rb = rb.body(body.clone());
  }
  let resp = rb.send().await.map_err(|e| e.to_string())?;
  let status = resp.status().as_u16();
  let content_type = resp
    .headers()
    .get(reqwest::header::CONTENT_TYPE)
    .and_then(|v| v.to_str().ok())
    .unwrap_or("")
    .to_string();
  let refresh_token = resp
    .headers()
    .get("x-fdb-refresh-token")
    .and_then(|v| v.to_str().ok())
    .map(|s| s.trim().to_string())
    .filter(|s| !s.is_empty());
  let body = resp.text().await.map_err(|e| e.to_string())?;
  Ok(NativeHttpResponse { status, body, content_type, refresh_token })
}

async fn send_native_binary(req: &NativeHttpRequest, no_proxy: bool) -> Result<NativeBinaryResponse, String> {
  let timeout = std::time::Duration::from_millis(req.timeout_ms.unwrap_or(30_000).clamp(2_000, 300_000));
  let client = pooled_http_client(no_proxy);
  let method = reqwest::Method::from_bytes(req.method.as_bytes()).unwrap_or(reqwest::Method::GET);
  let mut rb = client.request(method, &req.url).timeout(timeout);
  if let Some(hdrs) = &req.headers {
    for (k, v) in hdrs {
      rb = rb.header(k, v);
    }
  }
  let resp = rb.send().await.map_err(|e| e.to_string())?;
  let status = resp.status().as_u16();
  let content_type = resp
    .headers()
    .get(reqwest::header::CONTENT_TYPE)
    .and_then(|v| v.to_str().ok())
    .unwrap_or("application/octet-stream")
    .to_string();
  let content_range = resp
    .headers()
    .get(reqwest::header::CONTENT_RANGE)
    .and_then(|v| v.to_str().ok())
    .map(|s| s.to_string());
  let content_length = resp.content_length();
  let bytes = resp.bytes().await.map_err(|e| e.to_string())?;
  Ok(NativeBinaryResponse {
    status,
    body_b64: encode_base64(&bytes),
    content_type,
    content_range,
    content_length,
  })
}

#[tauri::command]
async fn native_http_request(req: NativeHttpRequest) -> Result<NativeHttpResponse, String> {
  let prefer_direct = req.bypass_proxy.unwrap_or(true);
  match send_native_http(&req, prefer_direct).await {
    Ok(res) => Ok(res),
    Err(first_err) => {
      // Automatically retry toggling system proxy mode so EXE works both behind corporate proxies AND broken Clash/PAC rules!
      send_native_http(&req, !prefer_direct).await.map_err(|second_err| {
        format!("direct/proxy failed: {} | {}", first_err, second_err)
      })
    }
  }
}

#[tauri::command]
async fn native_http_binary(req: NativeHttpRequest) -> Result<NativeBinaryResponse, String> {
  let prefer_direct = req.bypass_proxy.unwrap_or(true);
  match send_native_binary(&req, prefer_direct).await {
    Ok(res) => Ok(res),
    Err(first_err) => {
      send_native_binary(&req, !prefer_direct).await.map_err(|second_err| {
        format!("binary direct/proxy failed: {} | {}", first_err, second_err)
      })
    }
  }
}

#[derive(serde::Deserialize)]
struct NativeInstallUpdateRequest {
  download_url: String,
  fallback_url: Option<String>,
  sha256: Option<String>,
  version: String,
}

async fn download_update_file(
  app: &tauri::AppHandle,
  url: &str,
  dest: &std::path::Path,
  no_proxy: bool,
) -> Result<String, String> {
  use sha2::{Digest, Sha256};
  use std::io::Write;

  if !url.starts_with("https://") {
    return Err("update download requires HTTPS URL".to_string());
  }
  let client = pooled_http_client(no_proxy);
  let mut resp = client
    .get(url)
    .timeout(std::time::Duration::from_secs(600))
    .send()
    .await
    .map_err(|e| format!("request failed: {}", e))?;
  if !resp.status().is_success() {
    return Err(format!("HTTP {}", resp.status().as_u16()));
  }
  let ct = resp
    .headers()
    .get(reqwest::header::CONTENT_TYPE)
    .and_then(|v| v.to_str().ok())
    .unwrap_or("")
    .to_lowercase();
  if ct.contains("text/html") || ct.contains("application/xhtml+xml") {
    return Err("rejected HTML response from update endpoint".to_string());
  }
  let total = resp.content_length().unwrap_or(0);
  let mut file = std::fs::File::create(dest).map_err(|e| format!("create temp file failed: {}", e))?;
  let mut hasher = Sha256::new();
  let mut downloaded: u64 = 0;
  let mut last_percent: i32 = -1;

  while let Some(chunk) = resp.chunk().await.map_err(|e| format!("stream error: {}", e))? {
    file.write_all(&chunk).map_err(|e| format!("write error: {}", e))?;
    hasher.update(&chunk);
    downloaded += chunk.len() as u64;
    let percent = if total > 0 {
      ((downloaded.saturating_mul(100)) / total).min(100) as i32
    } else {
      0
    };
    if percent != last_percent {
      last_percent = percent;
      let _ = app.emit(
        "fdb-update-progress",
        json!({
          "stage": "downloading",
          "percent": percent,
          "downloaded": downloaded,
          "total": total,
        }),
      );
    }
  }
  file.flush().map_err(|e| format!("flush error: {}", e))?;
  let digest = hasher.finalize();
  let hex_digest: String = digest.iter().map(|b| format!("{:02x}", b)).collect();
  Ok(hex_digest)
}

#[tauri::command]
async fn native_install_exe_update(
  app: tauri::AppHandle,
  req: NativeInstallUpdateRequest,
) -> Result<String, String> {
  // Security (B-P0-14): SHA-256 checksum is strictly mandatory before downloading or executing any installer.
  let expected_sha256 = req
    .sha256
    .as_deref()
    .map(|s| s.trim().to_lowercase())
    .unwrap_or_default();
  if expected_sha256.len() != 64 || !expected_sha256.chars().all(|c| c.is_ascii_hexdigit()) {
    return Err("missing or invalid SHA-256 checksum; refusing to install unverified update".to_string());
  }

  let safe_ver: String = req
    .version
    .chars()
    .filter(|c| c.is_ascii_alphanumeric() || *c == '.' || *c == '-' || *c == '_')
    .collect();
  let file_name = if safe_ver.is_empty() {
    "FaDianBao-Setup-latest.exe".to_string()
  } else {
    format!("FaDianBao-Setup-{}.exe", safe_ver)
  };
  let dest = std::env::temp_dir().join(file_name);

  let mut urls = Vec::new();
  if !req.download_url.trim().is_empty() {
    urls.push(req.download_url.trim().to_string());
  }
  if let Some(fb) = &req.fallback_url {
    let trimmed = fb.trim();
    if !trimmed.is_empty() && !urls.iter().any(|u| u == trimmed) {
      urls.push(trimmed.to_string());
    }
  }
  if urls.is_empty() {
    return Err("no download URL provided".to_string());
  }

  let mut downloaded_hash: Option<String> = None;
  let mut last_err = String::new();
  'outer: for url in &urls {
    for no_proxy in [true, false] {
      match download_update_file(&app, url, &dest, no_proxy).await {
        Ok(h) => {
          downloaded_hash = Some(h);
          break 'outer;
        }
        Err(e) => {
          last_err = e;
          let _ = std::fs::remove_file(&dest);
        }
      }
    }
  }
  let actual_hash = downloaded_hash.ok_or_else(|| format!("download failed: {}", last_err))?;

  let _ = app.emit(
    "fdb-update-progress",
    json!({ "stage": "verifying", "percent": 100 }),
  );
  if actual_hash.to_lowercase() != expected_sha256 {
    let _ = std::fs::remove_file(&dest);
    return Err(format!("SHA-256 mismatch: expected {}, got {}", expected_sha256, actual_hash));
  }

  let _ = app.emit(
    "fdb-update-progress",
    json!({ "stage": "installing", "percent": 100 }),
  );

  #[cfg(target_os = "windows")]
  {
    use std::os::windows::process::CommandExt;
    const CREATE_NO_WINDOW: u32 = 0x08000000;

    let exe_path = std::env::current_exe().map_err(|e| format!("current_exe error: {}", e))?;
    let install_dir = exe_path
      .parent()
      .map(|p| p.to_path_buf())
      .ok_or_else(|| "unable to resolve install directory".to_string())?;

    // Launch the verified installer directly without cmd.exe or batch file interpolation.
    let dir_arg = format!("/D={}", install_dir.to_string_lossy());
    std::process::Command::new(&dest)
      .args(["/S", dir_arg.as_str()])
      .creation_flags(CREATE_NO_WINDOW)
      .spawn()
      .map_err(|e| format!("launch silent updater failed: {}", e))?;

    let app_clone = app.clone();
    std::thread::spawn(move || {
      std::thread::sleep(std::time::Duration::from_millis(350));
      app_clone.exit(0);
    });
    return Ok(dest.to_string_lossy().to_string());
  }

  #[cfg(not(target_os = "windows"))]
  {
    Ok(dest.to_string_lossy().to_string())
  }
}

#[tauri::command]
fn save_current_url(window: tauri::WebviewWindow) {
  if let Ok(current_url) = window.url() {
    let url_without_hash = strip_hash_from_url(current_url.as_str());
    if let Ok(mut last_url) = LAST_URL.lock() {
      *last_url = url_without_hash;
    }
  }
}

pub(crate) fn open_new_window(
  app: tauri::AppHandle,
  url: String,
) -> Result<tauri::WebviewWindow, String> {
  // The WebKit configuration can only be created on the main thread
  #[cfg(target_os = "macos")]
  let Some(mtm) = objc2::MainThreadMarker::new() else {
    return open_new_window_on_main_thread(app, url);
  };

  let webview_url = if url.starts_with("http://") || url.starts_with("https://") {
    match Url::parse(&url) {
      Ok(parsed) if is_allowed_tauri_origin(&parsed) => tauri::WebviewUrl::External(parsed),
      _ => tauri::WebviewUrl::App("index.html".into()),
    }
  } else {
    tauri::WebviewUrl::App("index.html".into())
  };
  let window_label = Uuid::new_v4().to_string();
  let new_window_builder = tauri::WebviewWindowBuilder::new(
    &app,
    window_label.clone(),
    webview_url,
  )
  .additional_browser_args("--autoplay-policy=no-user-gesture-required --disable-features=BlockInsecurePrivateNetworkRequests,PrivateNetworkAccessRespectPreflightResults")
  .fullscreen(false)
  .resizable(true)
  .title(DEFAULT_WINDOW_TITLE)
  .inner_size(WINDOW_WIDTH, WINDOW_HEIGHT)
  .min_inner_size(WINDOW_MIN_WIDTH, WINDOW_MIN_HEIGHT)
  .disable_drag_drop_handler() // Required for Drag & Drop on Windows
  .initialization_script(&format!(
    "window.tauri = {{ version: '{}' }};",
    env!("CARGO_PKG_VERSION")
  ))
  .on_navigation(|url| is_allowed_tauri_origin(url))
  .on_download(|window, event| {
    match event {
      #[allow(unused_variables)]
      DownloadEvent::Requested { destination, .. } => {
        // On macOS, Webview does not provide basic download logic
        #[cfg(target_os = "macos")]
        if let Some(filename) = destination.file_name() {
          if let Ok(downloads_dir) = window.app_handle().path().download_dir() {
            let new_destination = downloads_dir.join(filename);
            *destination = new_destination;
          }
        }
      }
      DownloadEvent::Finished { url, success, .. } => {
        window
          .emit_to(
            window.label(),
            "download-finished",
            json!({
              "url": url.to_string(),
              "success": success
            }),
          )
          .unwrap_or_default();
      }
      _ => {}
    };
    true
  });

  if let Ok(mut states) = WINDOW_STATES.lock() {
    let new_state = WindowState {
      title: DEFAULT_WINDOW_TITLE.to_string(),
      is_overlay: cfg!(target_os = "macos"),
      is_mobile: false,
    };
    states.insert(window_label.to_string(), new_state);
  }

  #[cfg(target_os = "macos")]
  let new_window_builder = new_window_builder.title_bar_style(tauri::TitleBarStyle::Overlay);
  #[cfg(target_os = "macos")]
  let new_window_builder = new_window_builder.title("");
  #[cfg(target_os = "macos")]
  let new_window_builder =
    new_window_builder.with_webview_configuration(webkit::create_webview_configuration(mtm));

  let window = new_window_builder.build().map_err(|err| err.to_string())?;

  #[cfg(target_os = "macos")]
  if let Some(base_window) = app.get_window(&window_label) {
    mac::setup_traffic_light_positioner(&base_window, *TRAFFIC_LIGHT_POSITION_OVERLAY);
  }

  // Apply stored notification count to the new window
  if let Some(state) = app.try_state::<AppState>() {
    if let Ok(app_state) = state.lock() {
      crate::tray::set_notifications_count(
        &window,
        app_state.notification_count,
        app_state.is_muted,
      );
    }
  }

  Ok(window)
}

#[cfg(target_os = "macos")]
fn open_new_window_on_main_thread(
  app: tauri::AppHandle,
  url: String,
) -> Result<tauri::WebviewWindow, String> {
  let (sender, receiver) = std::sync::mpsc::channel();
  let app_handle = app.clone();
  app
    .run_on_main_thread(move || {
      sender
        .send(open_new_window(app_handle, url))
        .unwrap_or_default();
    })
    .map_err(|err| err.to_string())?;

  receiver.recv().map_err(|err| err.to_string())?
}

fn is_allowed_tauri_origin(url: &Url) -> bool {
  match url.scheme() {
    "tauri" | "asset" | "blob" | "data" => true,
    "http" | "https" => matches!(
      url.host_str(),
      Some("tauri.localhost") | Some("localhost") | Some("127.0.0.1")
    ),
    _ => false,
  }
}
