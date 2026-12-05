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

  const UpdateCheckResult({
    required this.hasUpdate,
    this.latest,
    required this.message,
  });
}

class UpdateService {
  static const _platformChannel = MethodChannel('com.fadianbao.im/platform');

  static String get currentPlatform =>
      Platform.isAndroid ? 'android' : 'windows';

  static Future<UpdateCheckResult> checkForUpdates(String apiUrl) async {
    try {
      final api = ApiClient(apiUrl);
      final data =
          await api.checkUpdate(currentPlatform, BrandConfig.versionCode);
      final hasUpdate = (data['has_update'] as bool?) ?? false;
      final latestJson = data['latest'] as Map<String, dynamic>?;
      if (!hasUpdate || latestJson == null) {
        return const UpdateCheckResult(
          hasUpdate: false,
          message: '当前已是最新版本 v${BrandConfig.versionName}',
        );
      }
      final rel = AppReleaseInfo.fromJson(latestJson);
      return UpdateCheckResult(
        hasUpdate: true,
        latest: rel,
        message: '发现新版本 v${rel.versionName}',
      );
    } catch (e) {
      return UpdateCheckResult(
        hasUpdate: false,
        message: '检查更新失败（未连接服务器或未发布版本）：$e',
      );
    }
  }

  /// Downloads installer with progress callback, verifies SHA-256, and triggers native install.
  static Future<File> downloadAndVerify(
    AppReleaseInfo release, {
    void Function(double progress)? onProgress,
  }) async {
    final req = http.Request('GET', Uri.parse(release.downloadUrl));
    final resp = await http.Client().send(req);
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
  }

  static Future<void> launchInstaller(File file) async {
    if (Platform.isWindows) {
      await Process.start(file.path, const [], mode: ProcessStartMode.detached);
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
