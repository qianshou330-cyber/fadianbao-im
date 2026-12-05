import 'package:flutter/material.dart';
import 'package:intl/intl.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/storage/app_lock_service.dart';
import '../../theme/fadianbao_theme.dart';
import '../admin/admin_panel_screen.dart';
import '../auth/login_screen.dart';
import '../broadcast/broadcast_workbench.dart';
import '../chat/chat_pane.dart';
import '../folders/folders_dialog.dart';
import '../settings/settings_dialog.dart';

class WorkspaceShell extends StatefulWidget {
  final AccountManager manager;
  final AppLockService lockService;

  const WorkspaceShell({
    super.key,
    required this.manager,
    required this.lockService,
  });

  @override
  State<WorkspaceShell> createState() => _WorkspaceShellState();
}

class _WorkspaceShellState extends State<WorkspaceShell> {
  final _searchCtrl = TextEditingController();
  bool _mobileInChat = false;

  @override
  void dispose() {
    _searchCtrl.dispose();
    super.dispose();
  }

  Future<void> _showNewChatDialog() async {
    final ctrl = TextEditingController();
    var isGroup = false;
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => StatefulBuilder(
        builder: (ctx, setS) => AlertDialog(
          title: const Text('发起新私聊或创建私有群组'),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              SegmentedButton<bool>(
                segments: const [
                  ButtonSegment(
                      value: false,
                      icon: Icon(Icons.person_add_alt_1),
                      label: Text('添加好友')),
                  ButtonSegment(
                      value: true,
                      icon: Icon(Icons.group_add),
                      label: Text('新建群聊')),
                ],
                selected: {isGroup},
                onSelectionChanged: (s) => setS(() => isGroup = s.first),
              ),
              const SizedBox(height: 14),
              TextField(
                controller: ctrl,
                autofocus: true,
                decoration: InputDecoration(
                  labelText: isGroup ? '群聊名称' : '对方用户名或手机号',
                  hintText: isGroup ? '如：产品研发核心群' : '如：alice',
                ),
              ),
            ],
          ),
          actions: [
            TextButton(
                onPressed: () => Navigator.pop(ctx, false),
                child: const Text('取消')),
            FilledButton(
                onPressed: () => Navigator.pop(ctx, true),
                child: const Text('确定')),
          ],
        ),
      ),
    );
    if (ok == true && ctrl.text.trim().isNotEmpty) {
      try {
        await widget.manager.addContactOrGroup(
          isGroup: isGroup,
          nameOrUsername: ctrl.text.trim(),
        );
      } catch (e) {
        if (mounted) {
          ScaffoldMessenger.of(context)
              .showSnackBar(SnackBar(content: Text('操作失败：$e')));
        }
      }
    }
  }

  void _openAddAccount() {
    Navigator.of(context).push(MaterialPageRoute(
      builder: (_) => LoginScreen(
        accountManager: widget.manager,
        isAddingAccount: true,
      ),
    ));
  }

  void _openFolders() {
    showDialog<void>(
      context: context,
      builder: (_) => FoldersDialog(manager: widget.manager),
    );
  }

  void _openBroadcast() {
    Navigator.of(context).push(MaterialPageRoute(
      builder: (_) => BroadcastWorkbenchScreen(manager: widget.manager),
    ));
  }

  void _openAdmin() {
    Navigator.of(context).push(MaterialPageRoute(
      builder: (_) => AdminPanelScreen(manager: widget.manager),
    ));
  }

  void _openSettings() {
    showDialog<void>(
      context: context,
      builder: (_) => SettingsDialog(
        manager: widget.manager,
        lockService: widget.lockService,
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: Listenable.merge([widget.manager, widget.lockService]),
      builder: (context, _) {
        final session = widget.manager.activeSession;
        if (session == null) return const SizedBox.shrink();

        final width = MediaQuery.of(context).size.width;
        final isDesktopLayout = width >= 840;

        if (isDesktopLayout) {
          return Scaffold(
            key: const Key('desktop_workspace_shell'),
            body: Row(
              children: [
                _buildAccountRail(session),
                SizedBox(
                  width: 318,
                  child: _buildConversationColumn(session, isDesktop: true),
                ),
                VerticalDivider(width: 1, color: context.fdbColors.dividerColor),
                Expanded(child: _buildChatArea()),
              ],
            ),
          );
        }

        // Mobile adaptive layout (< 840px)
        final selected = widget.manager.selectedConversation;
        if (_mobileInChat && selected != null) {
          return Scaffold(
            key: const Key('mobile_chat_scaffold'),
            body: SafeArea(
              child: ChatPane(
                manager: widget.manager,
                conversation: selected,
                onBackMobile: () => setState(() => _mobileInChat = false),
              ),
            ),
          );
        }

        return Scaffold(
          key: const Key('mobile_workspace_shell'),
          appBar: AppBar(
            title: Row(
              children: [
                ClipRRect(
                  borderRadius: BorderRadius.circular(8),
                  child: Image.asset(BrandConfig.logoAsset,
                      width: 26, height: 26),
                ),
                const SizedBox(width: 8),
                Expanded(
                  child: Text(
                    '${BrandConfig.appName} · ${session.profile.nickname}',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: const TextStyle(
                        fontSize: 16, fontWeight: FontWeight.w700),
                  ),
                ),
              ],
            ),
            actions: [
              IconButton(
                tooltip: '快捷群发',
                icon: const Icon(Icons.campaign_outlined),
                onPressed: _openBroadcast,
              ),
              IconButton(
                tooltip: '新建聊天/群聊',
                icon: const Icon(Icons.add_comment_outlined),
                onPressed: _showNewChatDialog,
              ),
            ],
          ),
          drawer: _buildMobileDrawer(session),
          body: _buildConversationColumn(session, isDesktop: false),
        );
      },
    );
  }

  Widget _buildAccountRail(AccountSession active) {
    final fdb = context.fdbColors;
    return Container(
      width: 68,
      color: fdb.railBg,
      padding: const EdgeInsets.symmetric(vertical: 12),
      child: Column(
        children: [
          Tooltip(
            message: '${BrandConfig.appName} v${BrandConfig.versionName}',
            child: ClipRRect(
              borderRadius: BorderRadius.circular(14),
              child: Image.asset(BrandConfig.logoAsset, width: 42, height: 42),
            ),
          ),
          const SizedBox(height: 14),
          const Padding(
            padding: EdgeInsets.symmetric(horizontal: 14),
            child: Divider(color: Colors.white24, height: 1),
          ),
          const SizedBox(height: 12),
          // Multi-Account Workspace Switcher
          Expanded(
            child: ListView(
              children: [
                ...widget.manager.sessions.map((s) {
                  final isSelected =
                      s.profile.accountId == active.profile.accountId;
                  final unread = s.totalUnread;
                  return Padding(
                    padding: const EdgeInsets.only(bottom: 12),
                    child: Tooltip(
                      message:
                          '${s.profile.nickname} (@${s.profile.username})${s.connected ? ' · 在线' : ' · 离线'}',
                      child: InkWell(
                        onTap: () =>
                            widget.manager.switchAccount(s.profile.accountId),
                        child: Center(
                          child: Stack(
                            clipBehavior: Clip.none,
                            children: [
                              Container(
                                padding: const EdgeInsets.all(2.5),
                                decoration: BoxDecoration(
                                  shape: BoxShape.circle,
                                  border: Border.all(
                                    color: isSelected
                                        ? BrandConfig.primaryLight
                                        : Colors.transparent,
                                    width: 2.5,
                                  ),
                                ),
                                child: CircleAvatar(
                                  radius: 20,
                                  backgroundColor: isSelected
                                      ? BrandConfig.primaryColor
                                      : Colors.white12,
                                  child: Text(
                                    s.profile.nickname.characters.first,
                                    style: const TextStyle(
                                      color: Colors.white,
                                      fontWeight: FontWeight.w700,
                                    ),
                                  ),
                                ),
                              ),
                              Positioned(
                                right: 0,
                                bottom: 0,
                                child: Container(
                                  width: 11,
                                  height: 11,
                                  decoration: BoxDecoration(
                                    color: s.connected
                                        ? const Color(0xFF22C55E)
                                        : Colors.grey,
                                    shape: BoxShape.circle,
                                    border: Border.all(
                                        color: fdb.railBg, width: 2),
                                  ),
                                ),
                              ),
                              if (unread > 0)
                                Positioned(
                                  right: -4,
                                  top: -4,
                                  child: Container(
                                    padding: const EdgeInsets.symmetric(
                                        horizontal: 5, vertical: 1.5),
                                    decoration: BoxDecoration(
                                      color: Colors.redAccent,
                                      borderRadius: BorderRadius.circular(10),
                                    ),
                                    child: Text(
                                      unread > 99 ? '99+' : '$unread',
                                      style: const TextStyle(
                                        color: Colors.white,
                                        fontSize: 10,
                                        fontWeight: FontWeight.w700,
                                      ),
                                    ),
                                  ),
                                ),
                            ],
                          ),
                        ),
                      ),
                    ),
                  );
                }),
                Center(
                  child: IconButton(
                    tooltip: '添加新账号到多账号工作区',
                    onPressed: _openAddAccount,
                    icon: const Icon(Icons.add_circle_outline,
                        color: Colors.white70, size: 28),
                  ),
                ),
              ],
            ),
          ),
          // Tool shortcuts
          IconButton(
            tooltip: '快捷群发工作台',
            onPressed: _openBroadcast,
            icon: const Icon(Icons.campaign_outlined, color: Colors.white70),
          ),
          IconButton(
            tooltip: '标签分组管理',
            onPressed: _openFolders,
            icon: const Icon(Icons.folder_special_outlined,
                color: Colors.white70),
          ),
          if (active.profile.isAdmin)
            IconButton(
              tooltip: '私有管理后台',
              onPressed: _openAdmin,
              icon: const Icon(Icons.admin_panel_settings_outlined,
                  color: Color(0xFF4ADE80)),
            ),
          if (widget.lockService.isEnabled)
            IconButton(
              tooltip: '立即锁定工作区',
              onPressed: widget.lockService.lockNow,
              icon: const Icon(Icons.lock_outline, color: Colors.amberAccent),
            ),
          IconButton(
            tooltip: '切换浅色 / 深色主题',
            onPressed: () {
              final next = widget.manager.themeMode == ThemeMode.dark
                  ? ThemeMode.light
                  : ThemeMode.dark;
              widget.manager.setThemeMode(next);
            },
            icon: Icon(
              widget.manager.themeMode == ThemeMode.dark
                  ? Icons.light_mode_outlined
                  : Icons.dark_mode_outlined,
              color: Colors.white70,
            ),
          ),
          IconButton(
            tooltip: '设置与更新',
            onPressed: _openSettings,
            icon: const Icon(Icons.settings_outlined, color: Colors.white70),
          ),
        ],
      ),
    );
  }

  Widget _buildConversationColumn(AccountSession session,
      {required bool isDesktop}) {
    final fdb = context.fdbColors;
    final convs = widget.manager.filteredConversations(_searchCtrl.text);
    final folders = session.folders;

    return Container(
      color: fdb.sidebarBg,
      child: Column(
        children: [
          if (isDesktop)
            Padding(
              padding: const EdgeInsets.fromLTRB(14, 12, 10, 8),
              child: Row(
                children: [
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Row(
                          children: [
                            Flexible(
                              child: Text(
                                session.profile.nickname,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: const TextStyle(
                                  fontSize: 15,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                            if (session.profile.isDemo)
                              Container(
                                margin: const EdgeInsets.only(left: 6),
                                padding: const EdgeInsets.symmetric(
                                    horizontal: 6, vertical: 1.5),
                                decoration: BoxDecoration(
                                  color: BrandConfig.primaryColor
                                      .withValues(alpha: 0.14),
                                  borderRadius: BorderRadius.circular(6),
                                ),
                                child: const Text(
                                  '本地体验',
                                  style: TextStyle(
                                    fontSize: 10,
                                    fontWeight: FontWeight.w700,
                                    color: BrandConfig.primaryColor,
                                  ),
                                ),
                              ),
                          ],
                        ),
                        Text(
                          session.connected
                              ? '私有安全通道在线'
                              : '离线（重连中）',
                          style: TextStyle(fontSize: 11, color: fdb.subtleText),
                        ),
                      ],
                    ),
                  ),
                  IconButton(
                    tooltip: '新建私聊或群聊',
                    icon: const Icon(Icons.edit_square, size: 20),
                    onPressed: _showNewChatDialog,
                  ),
                ],
              ),
            ),
          // Search bar
          Padding(
            padding: const EdgeInsets.fromLTRB(12, 4, 12, 8),
            child: TextField(
              controller: _searchCtrl,
              decoration: const InputDecoration(
                hintText: '搜索联系人、群聊或消息...',
                prefixIcon: Icon(Icons.search, size: 18),
                isDense: true,
              ),
              onChanged: (_) => setState(() {}),
            ),
          ),
          // Folder / Tag horizontal filter tabs
          SizedBox(
            height: 38,
            child: ListView(
              scrollDirection: Axis.horizontal,
              padding: const EdgeInsets.symmetric(horizontal: 10),
              children: [
                Padding(
                  padding: const EdgeInsets.only(right: 6),
                  child: ChoiceChip(
                    label: const Text('全部', style: TextStyle(fontSize: 12)),
                    selected: widget.manager.selectedFolderId == null,
                    onSelected: (_) => widget.manager.selectFolder(null),
                  ),
                ),
                ...folders.map((f) => Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: ChoiceChip(
                        label: Text(f.name, style: const TextStyle(fontSize: 12)),
                        selected: widget.manager.selectedFolderId == f.id,
                        onSelected: (_) => widget.manager.selectFolder(f.id),
                      ),
                    )),
                ActionChip(
                  avatar: const Icon(Icons.add, size: 14),
                  label: const Text('分组', style: TextStyle(fontSize: 12)),
                  onPressed: _openFolders,
                ),
              ],
            ),
          ),
          const SizedBox(height: 6),
          Divider(height: 1, color: fdb.dividerColor),
          // Conversation list
          Expanded(
            child: convs.isEmpty
                ? Center(
                    child: Text(
                      '暂无会话，点击右上角添加好友或建群',
                      style: TextStyle(color: fdb.subtleText, fontSize: 13),
                    ),
                  )
                : ListView.builder(
                    itemCount: convs.length,
                    itemBuilder: (ctx, i) {
                      final c = convs[i];
                      final selected =
                          widget.manager.selectedChannelKey == c.channelKey;
                      return _buildConvTile(c, selected, isDesktop, fdb);
                    },
                  ),
          ),
        ],
      ),
    );
  }

  Widget _buildConvTile(
    ChatConversation c,
    bool selected,
    bool isDesktop,
    FaDianBaoColors fdb,
  ) {
    final timeStr = DateFormat('HH:mm').format(c.lastMessageAt);
    return Material(
      color: selected
          ? BrandConfig.primaryColor.withValues(alpha: 0.12)
          : Colors.transparent,
      child: InkWell(
        onTap: () async {
          await widget.manager.selectConversation(c);
          if (!isDesktop && mounted) {
            setState(() => _mobileInChat = true);
          }
        },
        onLongPress: () => widget.manager.togglePinConversation(c),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
          child: Row(
            children: [
              CircleAvatar(
                radius: 23,
                backgroundColor: c.isGroup
                    ? const Color(0xFF0EA5E9).withValues(alpha: 0.16)
                    : BrandConfig.primaryColor.withValues(alpha: 0.15),
                child: Icon(
                  c.isGroup ? Icons.groups_rounded : Icons.person_rounded,
                  color: c.isGroup
                      ? const Color(0xFF0284C7)
                      : BrandConfig.primaryColor,
                ),
              ),
              const SizedBox(width: 11),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Row(
                      children: [
                        if (c.isPinned)
                          const Padding(
                            padding: EdgeInsets.only(right: 4),
                            child: Icon(Icons.push_pin,
                                size: 13, color: BrandConfig.primaryColor),
                          ),
                        Expanded(
                          child: Text(
                            c.title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: const TextStyle(
                              fontWeight: FontWeight.w700,
                              fontSize: 14,
                            ),
                          ),
                        ),
                        Text(timeStr,
                            style:
                                TextStyle(fontSize: 11, color: fdb.subtleText)),
                      ],
                    ),
                    const SizedBox(height: 4),
                    Row(
                      children: [
                        if (c.hasRecalled)
                          const Padding(
                            padding: EdgeInsets.only(right: 4),
                            child: Icon(Icons.shield_outlined,
                                size: 13, color: Colors.amber),
                          ),
                        Expanded(
                          child: Text(
                            c.lastMessage,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style:
                                TextStyle(fontSize: 12.5, color: fdb.subtleText),
                          ),
                        ),
                        if (c.unreadCount > 0)
                          Container(
                            margin: const EdgeInsets.only(left: 6),
                            padding: const EdgeInsets.symmetric(
                                horizontal: 7, vertical: 2),
                            decoration: BoxDecoration(
                              color: BrandConfig.primaryColor,
                              borderRadius: BorderRadius.circular(10),
                            ),
                            child: Text(
                              '${c.unreadCount}',
                              style: const TextStyle(
                                color: Colors.white,
                                fontSize: 11,
                                fontWeight: FontWeight.w700,
                              ),
                            ),
                          ),
                      ],
                    ),
                  ],
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }

  Widget _buildChatArea() {
    final conv = widget.manager.selectedConversation;
    if (conv == null) {
      return Center(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            ClipRRect(
              borderRadius: BorderRadius.circular(22),
              child: Image.asset(BrandConfig.logoAsset, width: 72, height: 72),
            ),
            const SizedBox(height: 14),
            const Text(
              BrandConfig.appName,
              style: TextStyle(fontSize: 20, fontWeight: FontWeight.w700),
            ),
            const SizedBox(height: 6),
            Text(
              '在左侧选择一个会话开始私有安全通讯',
              style: TextStyle(color: context.fdbColors.subtleText),
            ),
          ],
        ),
      );
    }
    return ChatPane(manager: widget.manager, conversation: conv);
  }

  Widget _buildMobileDrawer(AccountSession active) {
    return Drawer(
      child: SafeArea(
        child: ListView(
          padding: EdgeInsets.zero,
          children: [
            DrawerHeader(
              decoration: const BoxDecoration(
                gradient: LinearGradient(
                  colors: [
                    BrandConfig.gradientTop,
                    BrandConfig.gradientBottom,
                  ],
                ),
              ),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisAlignment: MainAxisAlignment.end,
                children: [
                  ClipRRect(
                    borderRadius: BorderRadius.circular(14),
                    child: Image.asset(BrandConfig.logoAsset,
                        width: 48, height: 48),
                  ),
                  const SizedBox(height: 10),
                  Text(
                    active.profile.nickname,
                    style: const TextStyle(
                        color: Colors.white,
                        fontSize: 17,
                        fontWeight: FontWeight.w700),
                  ),
                  Text(
                    '@${active.profile.username} · ${active.profile.isDemo ? '本地体验模式' : '私有节点'}',
                    style: const TextStyle(color: Colors.white70, fontSize: 12),
                  ),
                ],
              ),
            ),
            const Padding(
              padding: EdgeInsets.fromLTRB(16, 8, 16, 4),
              child: Text('切换多账号工作区',
                  style: TextStyle(fontSize: 12, fontWeight: FontWeight.w700)),
            ),
            ...widget.manager.sessions.map((s) => ListTile(
                  leading: CircleAvatar(
                    backgroundColor:
                        BrandConfig.primaryColor.withValues(alpha: 0.16),
                    child: Text(s.profile.nickname.characters.first),
                  ),
                  title: Text(s.profile.nickname),
                  trailing: s.totalUnread > 0
                      ? Badge.count(count: s.totalUnread)
                      : (s.profile.accountId == active.profile.accountId
                          ? const Icon(Icons.check,
                              color: BrandConfig.primaryColor)
                          : null),
                  onTap: () {
                    Navigator.pop(context);
                    widget.manager.switchAccount(s.profile.accountId);
                  },
                )),
            ListTile(
              leading: const Icon(Icons.person_add_outlined),
              title: const Text('添加新账号'),
              onTap: () {
                Navigator.pop(context);
                _openAddAccount();
              },
            ),
            const Divider(),
            ListTile(
              leading: const Icon(Icons.campaign_outlined),
              title: const Text('快捷群发工作台'),
              onTap: () {
                Navigator.pop(context);
                _openBroadcast();
              },
            ),
            ListTile(
              leading: const Icon(Icons.folder_special_outlined),
              title: const Text('自定义标签分组'),
              onTap: () {
                Navigator.pop(context);
                _openFolders();
              },
            ),
            if (active.profile.isAdmin)
              ListTile(
                leading: const Icon(Icons.admin_panel_settings_outlined),
                title: const Text('私有管理后台'),
                onTap: () {
                  Navigator.pop(context);
                  _openAdmin();
                },
              ),
            ListTile(
              leading: const Icon(Icons.settings_outlined),
              title: const Text('设置与检查更新'),
              onTap: () {
                Navigator.pop(context);
                _openSettings();
              },
            ),
          ],
        ),
      ),
    );
  }
}
