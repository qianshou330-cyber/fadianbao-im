import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/storage/app_lock_service.dart';
import '../updater/update_service.dart';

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
  bool _checkingUpdate = false;
  double? _downloadProgress;
  String? _updateMessage;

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

  Future<void> _checkUpdates() async {
    final apiUrl =
        widget.manager.activeSession?.profile.apiUrl ?? BrandConfig.defaultApiUrl;
    setState(() {
      _checkingUpdate = true;
      _updateMessage = null;
    });
    final res = await UpdateService.checkForUpdates(apiUrl);
    if (!mounted) return;
    setState(() {
      _checkingUpdate = false;
      _updateMessage = res.message;
    });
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
              Text(rel.changelog.isNotEmpty ? rel.changelog : '性能与安全优化'),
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
                child: const Text('立即下载并安装')),
          ],
        ),
      );
      if (install == true) {
        try {
          setState(() => _downloadProgress = 0);
          final file = await UpdateService.downloadAndVerify(
            rel,
            onProgress: (p) {
              if (mounted) setState(() => _downloadProgress = p);
            },
          );
          await UpdateService.launchInstaller(file);
        } catch (e) {
          if (mounted) {
            setState(() => _updateMessage = e.toString());
          }
        } finally {
          if (mounted) setState(() => _downloadProgress = null);
        }
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: Listenable.merge([widget.manager, widget.lockService]),
      builder: (context, _) {
        final session = widget.manager.activeSession;
        return Dialog(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 540, maxHeight: 620),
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
                          icon: const Icon(Icons.close),
                          onPressed: () => Navigator.pop(context)),
                    ],
                  ),
                  const Divider(),
                  Expanded(
                    child: ListView(
                      children: [
                        const Text('外观主题',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        const SizedBox(height: 8),
                        SegmentedButton<ThemeMode>(
                          segments: const [
                            ButtonSegment(
                                value: ThemeMode.light,
                                icon: Icon(Icons.light_mode_outlined),
                                label: Text('清爽浅绿')),
                            ButtonSegment(
                                value: ThemeMode.dark,
                                icon: Icon(Icons.dark_mode_outlined),
                                label: Text('午夜深绿')),
                            ButtonSegment(
                                value: ThemeMode.system,
                                icon: Icon(Icons.brightness_auto_outlined),
                                label: Text('跟随系统')),
                          ],
                          selected: {widget.manager.themeMode},
                          onSelectionChanged: (s) =>
                              widget.manager.setThemeMode(s.first),
                        ),
                        const SizedBox(height: 18),
                        const Text('多账号与连接策略',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        SwitchListTile(
                          contentPadding: EdgeInsets.zero,
                          title: const Text('移动端多账号同时保活'),
                          subtitle: const Text(
                              'Windows 桌面端默认全号并行保活；手机端开启后会增加后台耗电'),
                          value: widget.manager.mobileAllAlive,
                          onChanged: widget.manager.setMobileAllAlive,
                        ),
                        const Divider(),
                        const Text('本地隐私与锁屏',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        ListTile(
                          contentPadding: EdgeInsets.zero,
                          leading: const Icon(Icons.lock_outline),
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
                        const Text('版本与独立自更新',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        ListTile(
                          contentPadding: EdgeInsets.zero,
                          leading: const Icon(Icons.system_update_outlined),
                          title: const Text(
                              '${BrandConfig.appName} v${BrandConfig.versionName} (${BrandConfig.packageId})'),
                          subtitle: Text(_updateMessage ??
                              '服务器：${session?.profile.apiUrl ?? BrandConfig.defaultApiUrl}'),
                          trailing: FilledButton.tonal(
                            onPressed: _checkingUpdate ? null : _checkUpdates,
                            child: _checkingUpdate
                                ? const SizedBox(
                                    width: 16,
                                    height: 16,
                                    child: CircularProgressIndicator(
                                        strokeWidth: 2),
                                  )
                                : const Text('检查更新'),
                          ),
                        ),
                        if (_downloadProgress != null)
                          Padding(
                            padding: const EdgeInsets.symmetric(vertical: 6),
                            child: LinearProgressIndicator(
                                value: _downloadProgress),
                          ),
                        const Divider(),
                        const Text('当前工作区账号',
                            style: TextStyle(fontWeight: FontWeight.w700)),
                        const SizedBox(height: 6),
                        ...widget.manager.sessions.map((s) => ListTile(
                              dense: true,
                              contentPadding: EdgeInsets.zero,
                              leading: CircleAvatar(
                                backgroundColor: BrandConfig.primaryColor
                                    .withValues(alpha: 0.16),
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
