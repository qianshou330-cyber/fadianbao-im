import 'package:flutter/material.dart';

/// 发电报 (FaDianBao) 单一品牌真相源
/// 如需换标，修改 client/brand/brand.yaml 后执行:
///   python3 scripts/generate_icons.py && dart run scripts/apply_brand.dart
class BrandConfig {
  static const String appName = '发电报';
  static const String appNameEn = 'FaDianBao';
  static const String appSubtitle = '私有化多端即时通讯工作台';
  static const String packageId = 'com.fadianbao.im';
  static const String versionName = '2.2.0';
  static const int versionCode = 4;

  static const String defaultApiUrl = 'http://127.0.0.1:8080';
  static const String defaultWsUrl = 'ws://127.0.0.1:5200';
  static const String publicRepoUrl =
      'https://github.com/qianshou330-cyber/fadianbao-im';
  static const String publicReleaseManifestUrl =
      'https://github.com/qianshou330-cyber/fadianbao-im/releases/latest/download/update-manifest.json';
  static const String publicRouteManifestUrl =
      'https://github.com/qianshou330-cyber/fadianbao-im/releases/latest/download/routes.signed.json';
  // Replace with your own offline-generated Ed25519 public key before production rollout
  static const String routePublicKeyB64 = '';

  static const Color primaryColor = Color(0xFF16A34A);
  static const Color primaryLight = Color(0xFF22C55E);
  static const Color primaryDark = Color(0xFF065F46);
  static const Color gradientTop = Color(0xFF3FD93B);
  static const Color gradientBottom = Color(0xFF064E23);

  static const String logoAsset = 'assets/logo.png';
  static const String logoRoundedAsset = 'assets/logo_rounded.png';
  static const String copyright = 'Copyright © 2026 发电报 (FaDianBao)';
}
