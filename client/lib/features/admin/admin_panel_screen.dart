import 'package:flutter/material.dart';
import 'package:uuid/uuid.dart';

import '../../core/accounts/account_manager.dart';
import '../../core/network/api_client.dart';
import '../../theme/fdb_icons.dart';

class AdminPanelScreen extends StatefulWidget {
  final AccountManager manager;

  const AdminPanelScreen({super.key, required this.manager});

  @override
  State<AdminPanelScreen> createState() => _AdminPanelScreenState();
}

class _AdminPanelScreenState extends State<AdminPanelScreen> {
  final _newUserCtrl = TextEditingController();
  final _newNickCtrl = TextEditingController();
  final _newPassCtrl = TextEditingController();
  List<Map<String, dynamic>> _invites = [];
  List<Map<String, dynamic>> _auditRecalled = [];
  bool _loading = false;

  @override
  void initState() {
    super.initState();
    _loadData();
  }

  @override
  void dispose() {
    _newUserCtrl.dispose();
    _newNickCtrl.dispose();
    _newPassCtrl.dispose();
    super.dispose();
  }

  Future<void> _loadData() async {
    final s = widget.manager.activeSession;
    if (s == null) return;
    if (s.profile.isDemo) {
      setState(() {
        _invites = List<Map<String, dynamic>>.from(widget.manager.demoInvites);
        _auditRecalled = s.messageCache.values
            .expand((e) => e)
            .where((m) => m.isRecalled)
            .map((m) => {
                  'message_id': m.messageId,
                  'from_uid': m.fromName,
                  'payload_json': m.text,
                  'recalled_by': m.recalledBy,
                })
            .toList();
      });
      return;
    }
    setState(() => _loading = true);
    try {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      final invs = await api.adminListInvites();
      final audit = await api.adminRecalledAudit();
      if (mounted) {
        setState(() {
          _invites = invs;
          _auditRecalled = audit;
        });
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('拉取管理数据失败：$e')));
      }
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  Future<void> _createInvite() async {
    final s = widget.manager.activeSession;
    if (s == null) return;
    if (s.profile.isDemo) {
      final code =
          'FDB-${const Uuid().v4().substring(0, 6).toUpperCase()}';
      widget.manager.demoInvites.insert(0, {
        'code': code,
        'max_uses': 10,
        'used_count': 0,
        'enabled': true,
      });
      await _loadData();
      return;
    }
    final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
    await api.adminCreateInvite(maxUses: 10);
    await _loadData();
  }

  Future<void> _createUser() async {
    final s = widget.manager.activeSession;
    if (s == null) return;
    final u = _newUserCtrl.text.trim();
    final p = _newPassCtrl.text;
    if (u.isEmpty || p.length < 6) {
      ScaffoldMessenger.of(context).showSnackBar(
          const SnackBar(content: Text('请输入用户名且密码至少 6 位')));
      return;
    }
    if (s.profile.isDemo) {
      ScaffoldMessenger.of(context).showSnackBar(
          SnackBar(content: Text('演示模式已模拟创建账号：$u')));
      _newUserCtrl.clear();
      _newNickCtrl.clear();
      _newPassCtrl.clear();
      return;
    }
    try {
      final api = ApiClient(s.profile.apiUrl, jwtToken: s.profile.jwtToken);
      await api.adminCreateUser(
        username: u,
        nickname: _newNickCtrl.text.trim(),
        password: p,
      );
      _newUserCtrl.clear();
      _newNickCtrl.clear();
      _newPassCtrl.clear();
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('已直接创建私有账号：$u')));
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('建号失败：$e')));
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: widget.manager,
      builder: (context, _) {
        final profile = widget.manager.activeSession?.profile;
        if (profile == null) return const SizedBox.shrink();

        return Scaffold(
          appBar: AppBar(
            title: const Text('发电报私有管理后台'),
            actions: [
              IconButton(
                  icon: const Icon(Icons.refresh), onPressed: _loadData),
            ],
          ),
          body: _loading
              ? const Center(child: CircularProgressIndicator())
              : ListView(
                  padding: const EdgeInsets.all(20),
                  children: [
                    Card(
                      child: Padding(
                        padding: const EdgeInsets.all(16),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            const Text('全局策略热切换（实时生效）',
                                style: TextStyle(
                                    fontSize: 16, fontWeight: FontWeight.w700)),
                            const SizedBox(height: 12),
                            _policyRow(
                              label: '注册准入模式',
                              value: profile.registrationMode,
                              options: const {
                                'invite_only': '邀请码注册',
                                'open': '开放自助注册',
                                'admin_only': '仅管理员建号',
                              },
                              onChanged: (v) => widget.manager
                                  .updatePolicyLocalOrRemote(
                                      registrationMode: v),
                            ),
                            const SizedBox(height: 10),
                            _policyRow(
                              label: '防撤回原文可见范围',
                              value: profile.antiRecallPolicy,
                              options: const {
                                'all_users': '全员可见留存原文',
                                'admins_only': '仅管理员可见原文',
                              },
                              onChanged: (v) => widget.manager
                                  .updatePolicyLocalOrRemote(
                                      antiRecallPolicy: v),
                            ),
                            const SizedBox(height: 10),
                            _policyRow(
                              label: '快捷群发权限',
                              value: profile.broadcastPolicy,
                              options: const {
                                'all_users': '全员可用群发',
                                'admins_only': '仅管理员可用群发',
                              },
                              onChanged: (v) => widget.manager
                                  .updatePolicyLocalOrRemote(
                                      broadcastPolicy: v),
                            ),
                          ],
                        ),
                      ),
                    ),
                    const SizedBox(height: 14),
                    Card(
                      child: Padding(
                        padding: const EdgeInsets.all(16),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            Row(
                              children: [
                                const Text('邀请码管理',
                                    style: TextStyle(
                                        fontSize: 16,
                                        fontWeight: FontWeight.w700)),
                                const Spacer(),
                                FilledButton.icon(
                                  onPressed: _createInvite,
                                  icon: const FdbIcon(FdbIconName.add,
                                      size: 17, color: Colors.white),
                                  label: const Text('生成新邀请码'),
                                ),
                              ],
                            ),
                            const SizedBox(height: 10),
                            ..._invites.map((inv) => ListTile(
                                  dense: true,
                                  leading:
                                      const FdbIcon(FdbIconName.lock, size: 18),
                                  title: SelectableText(
                                    inv['code'].toString(),
                                    style: const TextStyle(
                                        fontWeight: FontWeight.w700),
                                  ),
                                  subtitle: Text(
                                      '已使用 ${inv['used_count']} / ${inv['max_uses']} 次'),
                                )),
                          ],
                        ),
                      ),
                    ),
                    const SizedBox(height: 14),
                    Card(
                      child: Padding(
                        padding: const EdgeInsets.all(16),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            const Text('管理员直接建号',
                                style: TextStyle(
                                    fontSize: 16, fontWeight: FontWeight.w700)),
                            const SizedBox(height: 10),
                            Row(
                              children: [
                                Expanded(
                                  child: TextField(
                                    controller: _newUserCtrl,
                                    decoration: const InputDecoration(
                                        labelText: '用户名', isDense: true),
                                  ),
                                ),
                                const SizedBox(width: 10),
                                Expanded(
                                  child: TextField(
                                    controller: _newNickCtrl,
                                    decoration: const InputDecoration(
                                        labelText: '昵称', isDense: true),
                                  ),
                                ),
                                const SizedBox(width: 10),
                                Expanded(
                                  child: TextField(
                                    controller: _newPassCtrl,
                                    obscureText: true,
                                    decoration: const InputDecoration(
                                        labelText: '初始密码', isDense: true),
                                  ),
                                ),
                                const SizedBox(width: 10),
                                FilledButton(
                                    onPressed: _createUser,
                                    child: const Text('创建')),
                              ],
                            ),
                          ],
                        ),
                      ),
                    ),
                    const SizedBox(height: 14),
                    Card(
                      child: Padding(
                        padding: const EdgeInsets.all(16),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            const Text('服务端防撤回审计留痕记录',
                                style: TextStyle(
                                    fontSize: 16, fontWeight: FontWeight.w700)),
                            const SizedBox(height: 8),
                            if (_auditRecalled.isEmpty)
                              const Text('暂无被撤回消息记录')
                            else
                              ..._auditRecalled.map((r) => ListTile(
                                    dense: true,
                                    leading: const FdbIcon(FdbIconName.shield,
                                        size: 18, color: Colors.amber),
                                    title: Text(r['payload_json'].toString()),
                                    subtitle: Text(
                                        '发送者：${r['from_uid']} · 撤回操作人：${r['recalled_by']}'),
                                  )),
                          ],
                        ),
                      ),
                    ),
                  ],
                ),
        );
      },
    );
  }

  Widget _policyRow({
    required String label,
    required String value,
    required Map<String, String> options,
    required ValueChanged<String> onChanged,
  }) {
    return Wrap(
      crossAxisAlignment: WrapCrossAlignment.center,
      spacing: 10,
      runSpacing: 8,
      children: [
        SizedBox(
          width: 150,
          child: Text(label, style: const TextStyle(fontWeight: FontWeight.w600)),
        ),
        ...options.entries.map(
          (e) => ChoiceChip(
            label: Text(e.value),
            selected: value == e.key,
            onSelected: (_) => onChanged(e.key),
          ),
        ),
      ],
    );
  }
}
