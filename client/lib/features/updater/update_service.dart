import 'dart:convert';
import 'dart:io';

import 'package:crypto/crypto.dart';
import 'package:flutter/services.dart';
import 'package:http/http.dart' as http;
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';

import '../../brand/brand_config.dart';
import '../../core/models/models.dart';
import '../../core/network/api_client.dart';

class UpdateCheckResult {
  final bool hasUpdate;
  final AppReleaseInfo? latest;
  final String message;
  final String source; // 'private_server' | 'public_github' | 'none'

  const UpdateCheckResult({
    required this.hasUpdate,
    this.latest,
    required this.message,
    this.source = 'none',
  });
}

/// Dual-source self-updater:
/// 1. Checks private server `/api/v1/updater/check` first when connected;
/// 2. Automatically falls back to the public GitHub Release `update-manifest.json`
///    (works zero-config even without a deployed private server), with optional
///    mirror acceleration prefix fallback.
class UpdateService {
  static const _platformChannel = MethodChannel('com.fadianbao.im/platform');

  static String get currentPlatform =>
      Platform.isAndroid ? 'android' : 'windows';

  /// Applies optional acceleration mirror prefix (e.g. `https://ghfast.top/`)
  /// to a GitHub release URL cleanly.
  static String applyMirror(String rawUrl, String mirrorPrefix) {
    final clean = mirrorPrefix.trim();
    if (clean.isEmpty) return rawUrl;
    if (!rawUrl.startsWith('https://github.com/')) return rawUrl;
    final prefix = clean.endsWith('/') ? clean : '$clean/';
    return '$prefix$rawUrl';
  }

  /// Parses the public GitHub Release `update-manifest.json` payload into an
  /// [AppReleaseInfo] for the requested platform (`windows` or `android`).
  static AppReleaseInfo? parsePublicManifestJson(
    Map<String, dynamic> manifest, {
    required String platform,
    String mirrorPrefix = '',
  }) {
    final versionName = (manifest['version_name'] as String?) ?? '';
    final versionCode = (manifest['version_code'] as int?) ?? 0;
    final changelog = (manifest['changelog'] as String?) ?? '';
    final platObj = manifest[platform];
    if (versionName.isEmpty || versionCode <= 0 || platObj is! Map) {
      return null;
    }
    final rawUrl = (platObj['download_url'] as String?) ?? '';
    if (rawUrl.isEmpty) return null;
    return AppReleaseInfo(
      platform: platform,
      versionName: versionName,
      versionCode: versionCode,
      downloadUrl: applyMirror(rawUrl, mirrorPrefix),
      sha256: (platObj['sha256'] as String?) ?? '',
      changelog: changelog.isNotEmpty
          ? changelog
          : '发电报 v$versionName 正式版：界面与体验优化、性能与稳定性提升。',
      forceUpdate: (manifest['force_update'] as bool?) ?? false,
    );
  }

  static Future<UpdateCheckResult> checkForUpdates(
    String apiUrl, {
    bool isDemo = false,
    String mirrorPrefix = '',
    http.Client? client,
  }) async {
    final ownsClient = client == null;
    final httpClient = client ?? http.Client();
    final platform = currentPlatform;

    try {
      // 1. Try private server first if not in local demo mode
      if (!isDemo && apiUrl.trim().isNotEmpty) {
        try {
          final api = ApiClient(apiUrl, client: httpClient);
          final data =
              await api.checkUpdate(platform, BrandConfig.versionCode);
          final hasUpdate = (data['has_update'] as bool?) ?? false;
          final latestJson = data['latest'] as Map<String, dynamic>?;
          if (hasUpdate && latestJson != null) {
            final rel = AppReleaseInfo.fromJson(latestJson);
            return UpdateCheckResult(
              hasUpdate: true,
              latest: rel,
              message: '发现私有服务器新版本 v${rel.versionName}',
              source: 'private_server',
            );
          }
        } catch (_) {
          // Fall through smoothly to public GitHub Release manifest
        }
      }

      // 2. Public GitHub Release manifest (direct first, optional mirror fallback)
      final urls = <String>[
        if (mirrorPrefix.trim().isNotEmpty)
          applyMirror(BrandConfig.publicReleaseManifestUrl, mirrorPrefix),
        BrandConfig.publicReleaseManifestUrl,
      ];

      Object? lastError;
      for (final url in urls) {
        try {
          final resp = await httpClient
              .get(Uri.parse(url))
              .timeout(const Duration(seconds: 8));
          if (resp.statusCode == 200) {
            final jsonMap = jsonDecode(utf8.decode(resp.bodyBytes))
                as Map<String, dynamic>;
            final rel = parsePublicManifestJson(
              jsonMap,
              platform: platform,
              mirrorPrefix: mirrorPrefix,
            );
            if (rel == null) {
              return const UpdateCheckResult(
                hasUpdate: false,
                message: '当前已是最新版本 v${BrandConfig.versionName}',
                source: 'public_github',
              );
            }
            if (rel.versionCode > BrandConfig.versionCode) {
              return UpdateCheckResult(
                hasUpdate: true,
                latest: rel,
                message: '发现公开版本更新 v${rel.versionName}',
                source: 'public_github',
              );
            }
            return const UpdateCheckResult(
              hasUpdate: false,
              message: '当前已是最新版本 v${BrandConfig.versionName}',
              source: 'public_github',
            );
          }
          lastError = 'HTTP ${resp.statusCode}';
        } catch (e) {
          lastError = e;
        }
      }

      return UpdateCheckResult(
        hasUpdate: false,
        message: '检查更新失败（请检查网络或配置镜像加速）：$lastError',
      );
    } finally {
      if (ownsClient) {
        httpClient.close();
      }
    }
  }

  /// Downloads installer with live progress callback and verifies SHA-256.
  static Future<File> downloadAndVerify(
    AppReleaseInfo release, {
    void Function(double progress)? onProgress,
    String mirrorPrefix = '',
  }) async {
    final targetUrl = applyMirror(release.downloadUrl, mirrorPrefix);
    final req = http.Request('GET', Uri.parse(targetUrl));
    final client = http.Client();
    try {
      final resp = await client.send(req);
      if (resp.statusCode != 200) {
        throw Exception('下载失败: HTTP ${resp.statusCode}');
      }
      final total = resp.contentLength ?? 0;
      final dir = await getTemporaryDirectory();
      final ext = Platform.isAndroid ? '.apk' : '.exe';
      final dst = File(p.join(
        dir.path,
        'FaDianBao-${release.versionName}$ext',
      ));
      final sink = dst.openWrite();
      final bytes = <int>[];
      var received = 0;
      await for (final chunk in resp.stream) {
        sink.add(chunk);
        bytes.addAll(chunk);
        received += chunk.length;
        if (total > 0 && onProgress != null) {
          onProgress((received / total).clamp(0.0, 1.0));
        }
      }
      await sink.close();

      if (release.sha256.trim().isNotEmpty) {
        final actual = sha256.convert(bytes).toString().toLowerCase();
        if (actual != release.sha256.trim().toLowerCase()) {
          await dst.delete();
          throw Exception('安装包 SHA-256 校验失败，已中止安装');
        }
      }
      return dst;
    } finally {
      client.close();
    }
  }

  /// Launches installer. When [autoUpdate] is true on Windows, passes silent
  /// overwrite & auto-relaunch flags to Inno Setup and exits the old process so
  /// all binaries replace cleanly without user clicking Next.
  static Future<void> launchInstaller(
    File file, {
    bool autoUpdate = true,
  }) async {
    if (Platform.isWindows) {
      final args = autoUpdate
          ? const [
              '/SILENT',
              '/CLOSEAPPLICATIONS',
              '/NORESTART',
              '/AUTOUPDATE=1',
            ]
          : const <String>[];
      await Process.start(file.path, args, mode: ProcessStartMode.detached);
      if (autoUpdate) {
        await Future<void>.delayed(const Duration(milliseconds: 350));
        exit(0);
      }
    } else if (Platform.isAndroid) {
      await _platformChannel.invokeMethod('installApk', {'path': file.path});
    }
  }

  static Future<void> openLocalFile(String path, {String mime = '*/*'}) async {
    if (Platform.isWindows) {
      await Process.start('cmd', ['/c', 'start', '', path],
          mode: ProcessStartMode.detached);
    } else if (Platform.isAndroid) {
      await _platformChannel
          .invokeMethod('openFile', {'path': path, 'mime': mime});
    }
  }
}
