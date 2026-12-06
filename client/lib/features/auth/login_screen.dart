import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/network/api_client.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../../theme/tg_theme_reveal.dart';

/// 1:1 minimalist centered Telegram Desktop intro / login screen.
/// Private server API/WS settings live cleanly inside the top-right gear modal.
class LoginScreen extends StatefulWidget {
  final AccountManager accountManager;
  final bool isAddingAccount;

  const LoginScreen({
    super.key,
    required this.accountManager,
    this.isAddingAccount = false,
  });

  @override
  State<LoginScreen> createState() => _LoginScreenState();
}

class _LoginScreenState extends State<LoginScreen> {
  late final TextEditingController _apiCtrl;
  late final TextEditingController _wsCtrl;
  final _userCtrl = TextEditingController();
  final _nickCtrl = TextEditingController();
  final _passCtrl = TextEditingController();
  final _inviteCtrl = TextEditingController(text: 'FDB2026');

  bool _isRegister = false;
  bool _loading = false;
  String? _statusMsg;
  bool _statusOk = false;

  @override
  void initState() {
    super.initState();
    _apiCtrl = TextEditingController(text: widget.accountManager.lastApiUrl);
    _wsCtrl = TextEditingController(text: widget.accountManager.lastWsUrl);
  }

  @override
  void dispose() {
    _apiCtrl.dispose();
    _wsCtrl.dispose();
    _userCtrl.dispose();
    _nickCtrl.dispose();
    _passCtrl.dispose();
    _inviteCtrl.dispose();
    super.dispose();
  }

  Future<void> _showServerSettingsDialog() async {
    String? testMsg;
    bool testOk = false;
    bool testing = false;

    await showDialog<void>(
      context: context,
      builder: (ctx) => StatefulBuilder(
        builder: (ctx, setS) => AlertDialog(
          title: const Row(
            children: [
              FdbIcon(FdbIconName.settings, size: 20),
              SizedBox(width: 8),
              Text('私有服务器连接设置',
                  style: TextStyle(fontSize: 16, fontWeight: FontWeight.w700)),
            ],
          ),
          content: SizedBox(
            width: 400,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                TextField(
                  controller: _apiCtrl,
                  decoration: const InputDecoration(
                    labelText: '业务 API 地址 (im-api)',
                    hintText: 'http://your-server:8080',
                  ),
                ),
                const SizedBox(height: 10),
                TextField(
                  controller: _wsCtrl,
                  decoration: const InputDecoration(
                    labelText: '实时长连接地址 (WuKongIM WS)',
                    hintText: 'ws://your-server:5200',
                  ),
                ),
                const SizedBox(height: 12),
                if (testMsg != null)
                  Container(
                    padding: const EdgeInsets.all(10),
                    margin: const EdgeInsets.only(bottom: 10),
                    decoration: BoxDecoration(
                      color: (testOk ? Colors.green : Colors.red)
                          .withValues(alpha: 0.1),
                      borderRadius: BorderRadius.circular(8),
                    ),
                    child: Text(
                      testMsg!,
                      style: TextStyle(
                        fontSize: 12.5,
                        color: testOk
                            ? Colors.green.shade700
                            : Colors.red.shade600,
                      ),
                    ),
                  ),
                OutlinedButton(
                  onPressed: testing
                      ? null
                      : () async {
                          setS(() {
                            testing = true;
                            testMsg = null;
                          });
                          try {
                            final res = await ApiClient(_apiCtrl.text.trim())
                                .checkHealth();
                            final wkReady = res['wukongim_ready'] == true;
                            setS(() {
                              testOk = wkReady;
                              testMsg = wkReady
                                  ? '连接成功！私有节点与 WuKongIM 实时网关均在线'
                                  : '业务接口在线，但 WuKongIM 网关未就绪';
                            });
                          } catch (e) {
                            setS(() {
                              testOk = false;
                              testMsg = '无法连接该服务器：$e';
                            });
                          } finally {
                            setS(() => testing = false);
                          }
                        },
                  child: Text(testing ? '正在检测连通性...' : '检测服务器连通性'),
                ),
              ],
            ),
          ),
          actions: [
            TextButton(
              onPressed: () => Navigator.pop(ctx),
              child: const Text('完成'),
            ),
          ],
        ),
      ),
    );
    await widget.accountManager
        .saveLastServer(_apiCtrl.text.trim(), _wsCtrl.text.trim());
    if (mounted) setState(() {});
  }

  Future<void> _submit() async {
    if (_userCtrl.text.trim().isEmpty || _passCtrl.text.length < 6) {
      setState(() {
        _statusOk = false;
        _statusMsg = '请输入账号且密码不少于 6 位';
      });
      return;
    }
    setState(() {
      _loading = true;
      _statusMsg = null;
    });
    try {
      if (_isRegister) {
        await widget.accountManager.registerToServer(
          apiUrl: _apiCtrl.text.trim(),
          wsUrl: _wsCtrl.text.trim(),
          username: _userCtrl.text.trim(),
          nickname: _nickCtrl.text.trim(),
          password: _passCtrl.text,
          inviteCode: _inviteCtrl.text.trim(),
        );
      } else {
        await widget.accountManager.loginToServer(
          apiUrl: _apiCtrl.text.trim(),
          wsUrl: _wsCtrl.text.trim(),
          login: _userCtrl.text.trim(),
          password: _passCtrl.text,
        );
      }
      if (widget.isAddingAccount && mounted) {
        Navigator.of(context).pop();
      }
    } catch (e) {
      setState(() {
        _statusOk = false;
        _statusMsg = e.toString();
      });
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  Future<void> _enterLocalDemo() async {
    setState(() => _loading = true);
    try {
      await widget.accountManager.startLocalDemoWorkspace();
      if (widget.isAddingAccount && mounted) {
        Navigator.of(context).pop();
      }
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final isDark = Theme.of(context).brightness == Brightness.dark;

    return Scaffold(
      backgroundColor: fdb.sidebarBg,
      body: SafeArea(
        child: Column(
          children: [
            // Top bar matching Telegram Desktop Intro top actions
            Padding(
              padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 10),
              child: Row(
                children: [
                  if (widget.isAddingAccount)
                    IconButton(
                      tooltip: '返回',
                      icon: const FdbIcon(FdbIconName.infoBack, size: 20),
                      onPressed: () => Navigator.of(context).pop(),
                    ),
                  const Spacer(),
                  TextButton.icon(
                    onPressed: _showServerSettingsDialog,
                    icon: FdbIcon(FdbIconName.settings,
                        size: 16, color: fdb.accent),
                    label: Text(
                      '智能线路设置',
                      style: TextStyle(
                        color: fdb.accent,
                        fontSize: 13,
                        fontWeight: FontWeight.w500,
                      ),
                    ),
                  ),
                  const SizedBox(width: 4),
                  Builder(
                    builder: (btnCtx) => IconButton(
                      tooltip: '切换浅色 / 夜间模式',
                      icon: FdbIcon(
                        FdbIconName.nightMode,
                        size: 18,
                        color: fdb.subtleText,
                      ),
                      onPressed: () {
                        final box = btnCtx.findRenderObject() as RenderBox?;
                        final origin = box != null
                            ? box.localToGlobal(box.size.center(Offset.zero))
                            : const Offset(360, 24);
                        final nextMode =
                            isDark ? ThemeMode.light : ThemeMode.dark;
                        final reveal = TgCircularRevealScope.maybeOf(context);
                        if (reveal != null) {
                          reveal.triggerThemeReveal(
                            globalOrigin: origin,
                            onSwitchTheme: () =>
                                widget.accountManager.setThemeMode(nextMode),
                          );
                        } else {
                          widget.accountManager.setThemeMode(nextMode);
                        }
                      },
                    ),
                  ),
                ],
              ),
            ),

            // Minimalist centered hero & login form
            Expanded(
              child: Center(
                child: SingleChildScrollView(
                  padding: const EdgeInsets.symmetric(
                      horizontal: 28, vertical: 12),
                  child: ConstrainedBox(
                    constraints: const BoxConstraints(maxWidth: 348),
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.stretch,
                      children: [
                        Center(
                          child: ClipRRect(
                            borderRadius: BorderRadius.circular(28),
                            child: Image.asset(
                              BrandConfig.logoAsset,
                              width: 108,
                              height: 108,
                            ),
                          ),
                        ),
                        const SizedBox(height: 18),
                        const Center(
                          child: Text(
                            BrandConfig.appName,
                            style: TextStyle(
                              fontSize: 28,
                              fontWeight: FontWeight.w700,
                              letterSpacing: 0.5,
                            ),
                          ),
                        ),
                        const SizedBox(height: 6),
                        Center(
                          child: Text(
                            _isRegister
                                ? '使用邀请码加入你的私有安全节点'
                                : '安全、极速、完全自主掌控的私有即时通讯',
                            textAlign: TextAlign.center,
                            style: TextStyle(
                              fontSize: 13.5,
                              color: fdb.subtleText,
                            ),
                          ),
                        ),
                        const SizedBox(height: 28),
                        TextField(
                          controller: _userCtrl,
                          decoration: const InputDecoration(
                            hintText: '用户名或手机号',
                            isDense: true,
                          ),
                        ),
                        if (_isRegister) ...[
                          const SizedBox(height: 10),
                          TextField(
                            controller: _nickCtrl,
                            decoration: const InputDecoration(
                              hintText: '显示昵称（选填）',
                              isDense: true,
                            ),
                          ),
                        ],
                        const SizedBox(height: 10),
                        TextField(
                          controller: _passCtrl,
                          obscureText: true,
                          decoration: const InputDecoration(
                            hintText: '密码（至少 6 位）',
                            isDense: true,
                          ),
                          onSubmitted: (_) => _submit(),
                        ),
                        if (_isRegister) ...[
                          const SizedBox(height: 10),
                          TextField(
                            controller: _inviteCtrl,
                            decoration: const InputDecoration(
                              hintText: '邀请码（默认 FDB2026）',
                              isDense: true,
                            ),
                          ),
                        ],
                        if (_statusMsg != null) ...[
                          const SizedBox(height: 12),
                          Text(
                            _statusMsg!,
                            textAlign: TextAlign.center,
                            style: TextStyle(
                              fontSize: 12.5,
                              color: _statusOk
                                  ? Colors.green.shade600
                                  : fdb.draftFg,
                            ),
                          ),
                        ],
                        const SizedBox(height: 18),
                        SizedBox(
                          height: 44,
                          child: FilledButton(
                            onPressed: _loading ? null : _submit,
                            style: FilledButton.styleFrom(
                              backgroundColor: fdb.accent,
                              shape: RoundedRectangleBorder(
                                borderRadius: BorderRadius.circular(8),
                              ),
                            ),
                            child: _loading
                                ? const SizedBox(
                                    height: 18,
                                    width: 18,
                                    child: CircularProgressIndicator(
                                      strokeWidth: 2,
                                      color: Colors.white,
                                    ),
                                  )
                                : Text(
                                    _isRegister ? '注册并开始使用' : '开始发消息',
                                    style: const TextStyle(
                                      fontSize: 15,
                                      fontWeight: FontWeight.w600,
                                    ),
                                  ),
                          ),
                        ),
                        const SizedBox(height: 12),
                        Row(
                          mainAxisAlignment: MainAxisAlignment.center,
                          children: [
                            TextButton(
                              onPressed: () =>
                                  setState(() => _isRegister = !_isRegister),
                              child: Text(
                                _isRegister ? '已有账号？返回登录' : '注册新账号',
                                style: TextStyle(
                                  color: fdb.accent,
                                  fontSize: 13.5,
                                ),
                              ),
                            ),
                          ],
                        ),
                        const SizedBox(height: 4),
                        TextButton(
                          onPressed: _loading ? null : _enterLocalDemo,
                          child: Text(
                            '暂未部署服务器？一键进入本地完整体验工作区',
                            style: TextStyle(
                              color: fdb.subtleText,
                              fontSize: 13,
                              decoration: TextDecoration.underline,
                            ),
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
              ),
            ),

            Padding(
              padding: const EdgeInsets.only(bottom: 14),
              child: Text(
                '${BrandConfig.appName} v${BrandConfig.versionName} · 节点 ${_apiCtrl.text}',
                style: TextStyle(fontSize: 11.5, color: fdb.subtleText),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
