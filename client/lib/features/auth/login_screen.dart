import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/network/api_client.dart';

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
  bool _showServerSettings = false;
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

  Future<void> _testServer() async {
    setState(() {
      _loading = true;
      _statusMsg = null;
    });
    try {
      final res = await ApiClient(_apiCtrl.text.trim()).checkHealth();
      final wkReady = res['wukongim_ready'] == true;
      setState(() {
        _statusOk = wkReady;
        _statusMsg = wkReady
            ? '连接成功！私有节点与 WuKongIM 实时网关均在线'
            : '业务接口在线，但 WuKongIM 网关未就绪';
      });
    } catch (e) {
      setState(() {
        _statusOk = false;
        _statusMsg = '无法连接该服务器：$e';
      });
    } finally {
      setState(() => _loading = false);
    }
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
    final isWide = MediaQuery.of(context).size.width >= 820;

    return Scaffold(
      appBar: widget.isAddingAccount
          ? AppBar(title: const Text('添加新账号到工作区'))
          : null,
      body: Row(
        children: [
          if (isWide)
            Expanded(
              flex: 5,
              child: Container(
                decoration: const BoxDecoration(
                  gradient: LinearGradient(
                    begin: Alignment.topLeft,
                    end: Alignment.bottomRight,
                    colors: [
                      BrandConfig.gradientTop,
                      BrandConfig.primaryColor,
                      BrandConfig.gradientBottom,
                    ],
                  ),
                ),
                padding: const EdgeInsets.all(48),
                child: Column(
                  mainAxisAlignment: MainAxisAlignment.center,
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Container(
                      decoration: BoxDecoration(
                        borderRadius: BorderRadius.circular(26),
                        boxShadow: [
                          BoxShadow(
                            color: Colors.black.withValues(alpha: 0.22),
                            blurRadius: 28,
                            offset: const Offset(0, 12),
                          ),
                        ],
                      ),
                      child: ClipRRect(
                        borderRadius: BorderRadius.circular(26),
                        child: Image.asset(
                          BrandConfig.logoAsset,
                          width: 96,
                          height: 96,
                        ),
                      ),
                    ),
                    const SizedBox(height: 28),
                    const Text(
                      BrandConfig.appName,
                      style: TextStyle(
                        fontSize: 40,
                        fontWeight: FontWeight.w800,
                        color: Colors.white,
                        letterSpacing: 1.5,
                      ),
                    ),
                    const SizedBox(height: 8),
                    Text(
                      BrandConfig.appSubtitle,
                      style: TextStyle(
                        fontSize: 16,
                        color: Colors.white.withValues(alpha: 0.9),
                      ),
                    ),
                    const SizedBox(height: 36),
                    _featureRow(Icons.workspaces_outline, '多账号工作区并行保活，0 延迟切换'),
                    const SizedBox(height: 14),
                    _featureRow(Icons.shield_outlined, '防撤回本地永久留存 + 聊天记录多格式导出'),
                    const SizedBox(height: 14),
                    _featureRow(Icons.campaign_outlined, '自定义标签分组 + 变量模板快捷群发台'),
                    const SizedBox(height: 14),
                    _featureRow(Icons.dns_outlined, '100% 私有化独立部署，数据完全自主掌控'),
                  ],
                ),
              ),
            ),
          Expanded(
            flex: 6,
            child: Center(
              child: SingleChildScrollView(
                padding: const EdgeInsets.all(28),
                child: ConstrainedBox(
                  constraints: const BoxConstraints(maxWidth: 420),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      if (!isWide) ...[
                        Center(
                          child: ClipRRect(
                            borderRadius: BorderRadius.circular(20),
                            child: Image.asset(
                              BrandConfig.logoAsset,
                              width: 72,
                              height: 72,
                            ),
                          ),
                        ),
                        const SizedBox(height: 12),
                        const Center(
                          child: Text(
                            BrandConfig.appName,
                            style: TextStyle(
                                fontSize: 26, fontWeight: FontWeight.w800),
                          ),
                        ),
                        const SizedBox(height: 20),
                      ],
                      Row(
                        children: [
                          Text(
                            _isRegister ? '邀请码注册新账号' : '登录私有服务器',
                            style: const TextStyle(
                                fontSize: 24, fontWeight: FontWeight.w700),
                          ),
                          const Spacer(),
                          TextButton(
                            onPressed: () =>
                                setState(() => _isRegister = !_isRegister),
                            child: Text(_isRegister ? '已有账号？去登录' : '注册新账号'),
                          ),
                        ],
                      ),
                      const SizedBox(height: 16),
                      TextField(
                        controller: _userCtrl,
                        decoration: const InputDecoration(
                          labelText: '用户名或手机号',
                          prefixIcon: Icon(Icons.person_outline),
                        ),
                      ),
                      if (_isRegister) ...[
                        const SizedBox(height: 12),
                        TextField(
                          controller: _nickCtrl,
                          decoration: const InputDecoration(
                            labelText: '显示昵称（选填）',
                            prefixIcon: Icon(Icons.badge_outlined),
                          ),
                        ),
                      ],
                      const SizedBox(height: 12),
                      TextField(
                        controller: _passCtrl,
                        obscureText: true,
                        decoration: const InputDecoration(
                          labelText: '密码（至少 6 位）',
                          prefixIcon: Icon(Icons.lock_outline),
                        ),
                        onSubmitted: (_) => _submit(),
                      ),
                      if (_isRegister) ...[
                        const SizedBox(height: 12),
                        TextField(
                          controller: _inviteCtrl,
                          decoration: const InputDecoration(
                            labelText: '邀请码（默认初始码 FDB2026）',
                            prefixIcon: Icon(Icons.vpn_key_outlined),
                          ),
                        ),
                      ],
                      const SizedBox(height: 12),
                      InkWell(
                        borderRadius: BorderRadius.circular(10),
                        onTap: () => setState(
                            () => _showServerSettings = !_showServerSettings),
                        child: Padding(
                          padding: const EdgeInsets.symmetric(
                              vertical: 8, horizontal: 4),
                          child: Row(
                            children: [
                              const Icon(Icons.dns_outlined, size: 18),
                              const SizedBox(width: 8),
                              Expanded(
                                child: Text(
                                  '私有服务器：${_apiCtrl.text}',
                                  overflow: TextOverflow.ellipsis,
                                  style: const TextStyle(fontSize: 13),
                                ),
                              ),
                              Icon(_showServerSettings
                                  ? Icons.expand_less
                                  : Icons.expand_more),
                            ],
                          ),
                        ),
                      ),
                      if (_showServerSettings) ...[
                        const SizedBox(height: 8),
                        TextField(
                          controller: _apiCtrl,
                          decoration: const InputDecoration(
                            labelText: '业务 API 地址 (im-api)',
                            hintText: 'http://your-server:8080',
                          ),
                        ),
                        const SizedBox(height: 8),
                        TextField(
                          controller: _wsCtrl,
                          decoration: const InputDecoration(
                            labelText: '实时长连接地址 (WuKongIM WS)',
                            hintText: 'ws://your-server:5200',
                          ),
                        ),
                        const SizedBox(height: 8),
                        Align(
                          alignment: Alignment.centerRight,
                          child: OutlinedButton.icon(
                            onPressed: _loading ? null : _testServer,
                            icon: const Icon(Icons.network_check, size: 18),
                            label: const Text('检测服务器连通性'),
                          ),
                        ),
                      ],
                      if (_statusMsg != null) ...[
                        const SizedBox(height: 12),
                        Container(
                          padding: const EdgeInsets.all(12),
                          decoration: BoxDecoration(
                            color: (_statusOk ? Colors.green : Colors.red)
                                .withValues(alpha: 0.1),
                            borderRadius: BorderRadius.circular(10),
                            border: Border.all(
                              color: (_statusOk ? Colors.green : Colors.red)
                                  .withValues(alpha: 0.4),
                            ),
                          ),
                          child: Text(
                            _statusMsg!,
                            style: TextStyle(
                              fontSize: 13,
                              color: _statusOk
                                  ? Colors.green.shade800
                                  : Colors.red.shade700,
                            ),
                          ),
                        ),
                      ],
                      const SizedBox(height: 18),
                      FilledButton(
                        onPressed: _loading ? null : _submit,
                        child: _loading
                            ? const SizedBox(
                                height: 20,
                                width: 20,
                                child: CircularProgressIndicator(
                                  strokeWidth: 2,
                                  color: Colors.white,
                                ),
                              )
                            : Text(
                                _isRegister ? '注册并进入发电报' : '登录进入发电报',
                                style: const TextStyle(
                                    fontSize: 15, fontWeight: FontWeight.w600),
                              ),
                      ),
                      const SizedBox(height: 14),
                      const Row(
                        children: [
                          Expanded(child: Divider()),
                          Padding(
                            padding: EdgeInsets.symmetric(horizontal: 12),
                            child: Text('或', style: TextStyle(fontSize: 12)),
                          ),
                          Expanded(child: Divider()),
                        ],
                      ),
                      const SizedBox(height: 14),
                      OutlinedButton.icon(
                        onPressed: _loading ? null : _enterLocalDemo,
                        icon: const Icon(Icons.rocket_launch_outlined),
                        label: const Text('暂未部署服务器？一键进入本地完整体验工作区'),
                        style: OutlinedButton.styleFrom(
                          padding: const EdgeInsets.symmetric(vertical: 14),
                          shape: RoundedRectangleBorder(
                            borderRadius: BorderRadius.circular(12),
                          ),
                        ),
                      ),
                      const SizedBox(height: 20),
                      Center(
                        child: Text(
                          '${BrandConfig.copyright} · v${BrandConfig.versionName}',
                          style: TextStyle(
                            fontSize: 12,
                            color: Theme.of(context)
                                .colorScheme
                                .onSurfaceVariant,
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }

  Widget _featureRow(IconData icon, String text) {
    return Row(
      children: [
        Container(
          padding: const EdgeInsets.all(8),
          decoration: BoxDecoration(
            color: Colors.white.withValues(alpha: 0.16),
            borderRadius: BorderRadius.circular(10),
          ),
          child: Icon(icon, color: Colors.white, size: 20),
        ),
        const SizedBox(width: 14),
        Expanded(
          child: Text(
            text,
            style: const TextStyle(
                color: Colors.white, fontSize: 14, fontWeight: FontWeight.w500),
          ),
        ),
      ],
    );
  }
}
