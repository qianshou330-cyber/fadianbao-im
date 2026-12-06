import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/storage/app_lock_service.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../chat/chat_wallpaper.dart';

class SettingsDialog extends StatefulWidget {
  final AccountManager manager;
  final AppLockService lockService;

  const SettingsDialog({
    super.key,
    required this.manager,
    required this.lockService,
  });

  @override
  State<SettingsDialog> createState() => _SettingsDialogState();
}

class _SettingsDialogState extends State<SettingsDialog> {
  late final TextEditingController _mirrorCtrl;

  @override
  void initState() {
    super.initState();
    _mirrorCtrl =
        TextEditingController(text: widget.manager.updateMirrorPrefix);
  }

  @override
  void dispose() {
    _mirrorCtrl.dispose();
    super.dispose();
  }

  Future<void> _pickCustomWallpaper() async {
    try {
      final picked = await FilePicker.pickFile(type: FileType.image);
      if (picked != null && picked.path != null) {
        await widget.manager.setWallpaper(
          WallpaperPreset.customImage,
          customPath: picked.path!,
        );
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('选择自定义壁纸失败：$e')));
      }
    }
  }

  Future<void> _configurePin() async {
    final ctrl = TextEditingController();
    final pin = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('设置本地 PIN 锁屏密码'),
        content: TextField(
          controller: ctrl,
          keyboardType: TextInputType.number,
          obscureText: true,
          maxLength: 6,
          decoration: const InputDecoration(
            labelText: '输入 4~6 位数字密码',
            hintText: '如 123456',
          ),
        ),
        actions: [
          TextButton(
              onPressed: () => Navigator.pop(ctx), child: const Text('取消')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, ctrl.text.trim()),
            child: const Text('确认开启'),
          ),
        ],
      ),
    );
    if (pin != null && pin.length >= 4) {
      await widget.lockService.setPin(pin);
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(const SnackBar(content: Text('本地 PIN 锁屏已启用')));
      }
    }
  }

  Future<void> _checkUpdatesNow() async {
    await widget.manager.setUpdateMirrorPrefix(_mirrorCtrl.text);
    final res = await widget.manager.checkForUpdates(silent: false);
    if (!mounted) return;
    if (res.hasUpdate && res.latest != null) {
      final rel = res.latest!;
      final install = await showDialog<bool>(
        context: context,
        barrierDismissible: !rel.forceUpdate,
        builder: (ctx) => AlertDialog(
          title: Text('发现新版本 v${rel.versionName}'),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Text(rel.changelog.isNotEmpty ? rel.changelog : '界面与性能优化升级'),
              if (rel.sha256.isNotEmpty) ...[
                const SizedBox(height: 8),
                Text('SHA-256: ${rel.sha256}',
                    style: const TextStyle(fontSize: 11)),
              ],
            ],
          ),
          actions: [
            if (!rel.forceUpdate)
              TextButton(
                  onPressed: () => Navigator.pop(ctx, false),
                  child: const Text('稍后')),
            FilledButton(
                onPressed: () => Navigator.pop(ctx, true),
                child: const Text('立即在线更新并重启')),
          ],
        ),
      );
      if (install == true) {
        await widget.manager.startInAppUpdate();
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final isWindows = !kIsWeb && Platform.isWindows;
    return AnimatedBuilder(
      animation: Listenable.merge([widget.manager, widget.lockService]),
      builder: (context, _) {
        final fdb = context.fdbColors;
        final available = widget.manager.availableUpdate;
        final progress = widget.manager.updateDownloadProgress;
        final checking = widget.manager.isCheckingUpdate;
        final downloading = widget.manager.isDownloadingUpdate;

        return Dialog(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 590, maxHeight: 700),
            child: Padding(
              padding: const EdgeInsets.all(20),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Row(
                    children: [
                      ClipRRect(
                        borderRadius: BorderRadius.circular(10),
                        child: Image.asset(BrandConfig.logoAsset,
                            width: 34, height: 34),
                      ),
                      const SizedBox(width: 10),
                      const Text('${BrandConfig.appName} 设置中心',
                          style: TextStyle(
                              fontSize: 18, fontWeight: FontWeight.w700)),
                      const Spacer(),
                      IconButton(
                          icon: const FdbIcon(FdbIconName.infoClose, size: 18),
                          onPressed: () => Navigator.pop(context)),
                    ],
                  ),
                  const Divider(),
                  Expanded(
                    child: ListView(
                      children: [
                        Row(
                          children: [
                            FdbIcon(FdbIconName.settingsPalette,
                                size: 18, color: fdb.accent),
                            const SizedBox(width: 6),
                            const Text('配色风格与明暗主题',
                                style: TextStyle(fontWeight: FontWeight.w700)),
                          ],
                        ),
                        const SizedBox(height: 8),
                        SegmentedButton<AppColorSchemePreset>(
                          segments: const [
                            ButtonSegment(
                              value: AppColorSchemePreset.tgClassic,
                              label: Text('TG 经典蓝白 / 深海蓝'),
                            ),
                            ButtonSegment(
                              value: AppColorSchemePreset.fdbEmerald,
                              label: Text('发电报翠绿 / 暗夜墨绿'),
                            ),
                          ],
                          selected: {widget.manager.colorSchemePreset},
                          onSelectionChanged: (s) =>
                              widget.manager.setColorSchemePreset(s.first),
                        ),
                        const SizedBox(height: 10),
                        SegmentedButton<ThemeMode>(
                          segments: const [
                            ButtonSegment(
                                value: ThemeMode.light,
                                icon: Icon(Icons.light_mode_outlined),
                                label: Text('日间模式')),
                            ButtonSegment(
                                value: ThemeMode.dark,
                                icon: FdbIcon(FdbIconName.nightMode, size: 16),
                                label: Text('夜间模式')),
                            ButtonSegment(
                                value: ThemeMode.system,
                                icon: Icon(Icons.brightness_auto_outlined),
                                label: Text('跟随系统')),
                          ],
                          selected: {widget.manager.themeMode},
                          onSelectionChanged: (s) =>
                              widget.manager.setThemeMode(s.first),
                        ),
                        const SizedBox(height: 14),
                        const Text('聊天背景壁纸',
                            style: TextStyle(
                                fontSize: 13, fontWeight: FontWeight.w600)),
                        const SizedBox(height: 8),
                        Wrap(
                          spacing: 8,
                          runSpacing: 8,
                          children: [
                            ...[
                              WallpaperPreset.tgClassicDoodle,
                              WallpaperPreset.emeraldPattern,
                              WallpaperPreset.midnightAurora,
                              WallpaperPreset.minimalDots,
                              WallpaperPreset.pureSolid,
                            ].map((preset) {
                              final selected =
                                  widget.manager.wallpaperPreset == preset;
                              return InkWell(
                                borderRadius: BorderRadius.circular(10),
                                onTap: () => widget.manager.setWallpaper(preset),
                                child: Container(
                                  width: 102,
                                  decoration: BoxDecoration(
                                    borderRadius: BorderRadius.circular(10),
                                    border: Border.all(
                                      color: selected
                                          ? fdb.accent
                                          : Theme.of(context).dividerColor,
                                      width: selected ? 2.2 : 1,
                                    ),
                                  ),
                                  child: Column(
                                    children: [
                                      ClipRRect(
                                        borderRadius: const BorderRadius.vertical(
                                            top: Radius.circular(8)),
                                        child: SizedBox(
                                          height: 48,
                                          width: double.infinity,
                                          child: ChatWallpaper(
                                            preset: preset,
                                            child: Center(
                                              child: selected
                                                  ? Icon(Icons.check_circle,
                                                      color: fdb.accent,
                                                      size: 20)
                                                  : const SizedBox.shrink(),
                                            ),
                                          ),
                                        ),
                                      ),
                                      Padding(
                                        padding: const EdgeInsets.symmetric(
                                            vertical: 4, horizontal: 4),
                                        child: Text(
                                          preset.label,
                                          maxLines: 1,
                                          overflow: TextOverflow.ellipsis,
                                          style: TextStyle(
                                            fontSize: 11.5,
                                            fontWeight: selected
                                                ? FontWeight.w700
                                                : FontWeight.w500,
                                          ),
                                        ),
                                      ),
                                    ],
                                  ),
                                ),
                              );
                            }),
                            OutlinedButton.icon(
                              onPressed: _pickCustomWallpaper,
                              icon: const FdbIcon(FdbIconName.infoMediaPhoto,
                                  size: 16),
                              label: Text(widget.manager.wallpaperPreset ==
                                      WallpaperPreset.customImage
                                  ? '更换本地壁纸 ✓'
                                  : '自定义本地壁纸'),
                            ),
                          ],
                        ),
                        const SizedBox(height: 16),
                        const Divider(),
                        Row(
                          children: [
                            FdbIcon(FdbIconName.download,
                                size: 18, color: fdb.accent),
                            const SizedBox(width: 6),
                            const Text('公开仓在线自动热更新',
                                style: TextStyle(fontWeight: FontWeight.w700)),
                          ],
                        ),
                        ListTile(
                          contentPadding: EdgeInsets.zero,
                          title: const Text(
                              '${BrandConfig.appName} v${BrandConfig.versionName} (Build ${BrandConfig.versionCode})'),
                          subtitle: Text(
                            widget.manager.updateStatusMessage ??
                                '更新源：GitHub 公开 Release 自动检测，免手动重装',
                            style: const TextStyle(fontSize: 12),
                          ),
                          trailing: available != null && !downloading
                              ? FilledButton(
                                  onPressed: widget.manager.startInAppUpdate,
                                  child: Text('更新 v${available.versionName}'),
                                )
                              : FilledButton.tonal(
                                  onPressed: (checking || downloading)
                                      ? null
                                      : _checkUpdatesNow,
                                  child: (checking || downloading)
                                      ? const SizedBox(
                                          width: 16,
                                          height: 16,
                                          child: CircularProgressIndicator(
                                              strokeWidth: 2),
                                        )
                                      : const Text('检查更新'),
                                ),
                        ),
                        if (progress != null)
                          Padding(
                            padding: const EdgeInsets.only(bottom: 8),
                            child: LinearProgressIndicator(value: progress),
                          ),
                        TextField(
                          controller: _mirrorCtrl,
                          decoration: const InputDecoration(
                            labelText: '国内加速镜像前缀（选填，留空则直连 GitHub）',
                            hintText: '如 https://ghfast.top/',
                            isDense: true,
                          ),
                          onSubmitted: widget.manager.setUpdateMirrorPrefix,
                        ),
                        const SizedBox(height: 14),
                        const Divider(),
                        Row(
                          children: [
                            FdbIcon(FdbIconName.settingsNotifications,
                                size: 18, color: fdb.accent),
                            const SizedBox(width: 6),
                            const Text('桌面窗口与多账号保活',
                                style: TextStyle(fontWeight: FontWeight.w700)),
                          ],
                        ),
                        SwitchListTile(
                          contentPadding: EdgeInsets.zero,
                          title: const Text('关闭窗口时最小化到「发电报」系统托盘'),
                          subtitle: Text(isWindows
                              ? '开启后点击右上角 × 将隐藏至任务栏右下角托盘继续接收消息；托盘右键可彻底退出'
                              : '此选项在 Windows 桌面端生效'),
                          value: widget.manager.minimizeToTrayOnClose,
                          onChanged: widget.manager.setMinimizeToTrayOnClose,
                        ),
                        SwitchListTile(
                          contentPadding: EdgeInsets.zero,
                          title: const Text('移动端多账号同时保活'),
                          subtitle: const Text(
                              'Windows 桌面端默认全号并行保活；手机端开启后会增加后台耗电'),
                          value: widget.manager.mobileAllAlive,
                          onChanged: widget.manager.setMobileAllAlive,
                        ),
                        const Divider(),
                        Row(
                          children: [
                            FdbIcon(FdbIconName.lock,
                                size: 18, color: fdb.accent),
                            const SizedBox(width: 6),
                            const Text('本地隐私与锁屏',
                                style: TextStyle(fontWeight: FontWeight.w700)),
                          ],
                        ),
                        ListTile(
                          contentPadding: EdgeInsets.zero,
                          leading: const FdbIcon(FdbIconName.dialogsLockOn,
                              size: 20),
                          title: Text(widget.lockService.isEnabled
                              ? '本地 PIN 锁屏已启用（闲置 ${widget.lockService.autoLockMinutes} 分钟自动锁）'
                              : '本地 PIN 锁屏未开启'),
                          trailing: widget.lockService.isEnabled
                              ? TextButton(
                                  onPressed: () =>
                                      widget.lockService.disablePin(),
                                  child: const Text('关闭锁屏'),
                                )
                              : FilledButton.tonal(
                                  onPressed: _configurePin,
                                  child: const Text('设置 PIN'),
                                ),
                        ),
                        const Divider(),
                        const Text('当前工作区账号',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        const SizedBox(height: 6),
                        ...widget.manager.sessions.map((s) => ListTile(
                              dense: true,
                              contentPadding: EdgeInsets.zero,
                              leading: CircleAvatar(
                                backgroundColor:
                                    fdb.accent.withValues(alpha: 0.16),
                                child: Text(s.profile.nickname.characters.first),
                              ),
                              title: Text(
                                  '${s.profile.nickname} (${s.profile.isDemo ? '本地演示' : s.profile.role})'),
                              subtitle: Text(
                                  '@${s.profile.username} · ${s.connected ? '已连接' : '待连接'}'),
                              trailing: IconButton(
                                tooltip: '退出此账号',
                                icon: const Icon(Icons.logout, size: 18),
                                onPressed: () => widget.manager
                                    .removeAccount(s.profile.accountId),
                              ),
                            )),
                      ],
                    ),
                  ),
                ],
              ),
            ),
          ),
        );
      },
    );
  }
}
