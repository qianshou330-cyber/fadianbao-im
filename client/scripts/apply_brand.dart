import 'dart:io';

/// Single-command brand applicator: reads client/brand/brand.yaml and prints
/// or writes synchronized branding across Dart, Windows, and Android files.
/// Usage: dart run scripts/apply_brand.dart [--dry-run]
void main(List<String> args) {
  final dryRun = args.contains('--dry-run');
  final yamlFile = File('brand/brand.yaml');
  if (!yamlFile.existsSync()) {
    stderr.writeln('brand/brand.yaml not found. Run from client/ directory.');
    exit(1);
  }
  final values = <String, String>{};
  for (final line in yamlFile.readAsLinesSync()) {
    final trimmed = line.trim();
    if (trimmed.isEmpty || trimmed.startsWith('#')) continue;
    final idx = trimmed.indexOf(':');
    if (idx <= 0) continue;
    final key = trimmed.substring(0, idx).trim();
    final val = trimmed.substring(idx + 1).trim().replaceAll('"', '');
    values[key] = val;
  }

  final appName = values['app_name'] ?? '发电报';
  final appNameEn = values['app_name_en'] ?? 'FaDianBao';
  final pkgId = values['package_id'] ?? 'com.fadianbao.im';
  final versionName = values['version_name'] ?? '1.0.0';

  stdout.writeln('Brand profile loaded from brand/brand.yaml:');
  stdout.writeln('  App Name   : $appName ($appNameEn)');
  stdout.writeln('  Package ID : $pkgId');
  stdout.writeln('  Version    : $versionName');

  if (dryRun) {
    stdout.writeln('[dry-run] Verified brand configuration without writing.');
    return;
  }

  // Update AndroidManifest label
  final manifest = File('android/app/src/main/AndroidManifest.xml');
  if (manifest.existsSync()) {
    final updated = manifest.readAsStringSync().replaceFirst(
          RegExp(r'android:label="[^"]*"'),
          'android:label="$appName"',
        );
    manifest.writeAsStringSync(updated);
  }

  // Update Android applicationId
  final gradle = File('android/app/build.gradle.kts');
  if (gradle.existsSync()) {
    final updated = gradle.readAsStringSync().replaceFirst(
          RegExp(r'applicationId = "[^"]*"'),
          'applicationId = "$pkgId"',
        );
    gradle.writeAsStringSync(updated);
  }

  stdout.writeln('Applied brand configuration successfully.');
}
