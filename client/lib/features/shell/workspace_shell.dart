import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:intl/intl.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/storage/app_lock_service.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../admin/admin_panel_screen.dart';
import '../auth/login_screen.dart';
import '../broadcast/broadcast_workbench.dart';
import '../chat/chat_pane.dart';
import '../chat/info_media_drawer.dart';
import '../folders/folders_dialog.dart';
import '../settings/settings_dialog.dart';
import 'quick_switcher_dialog.dart';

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
  final _chatPaneKey = GlobalKey<ChatPaneState>();
  bool _mobileInChat = false;
  bool _showArchived = false;
  bool _infoDrawerOpen = false;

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
                      icon: FdbIcon(FdbIconName.addAccount, size: 17),
                      label: Text('添加好友')),
                  ButtonSegment(
                      value: true,
                      icon: FdbIcon(FdbIconName.groups, size: 17),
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

  Future<void> _showConvContextMenu(
      ChatConversation c, Offset globalPos) async {
    final box = Overlay.of(context).context.findRenderObject() as RenderBox;
    final action = await showMenu<String>(
      context: context,
      position: RelativeRect.fromRect(
        Rect.fromLTWH(globalPos.dx, globalPos.dy, 1, 1),
        Offset.zero & box.size,
      ),
      items: [
        PopupMenuItem(
          value: 'pin',
          child: ListTile(
            dense: true,
            leading: FdbIcon(c.isPinned ? FdbIconName.unpin : FdbIconName.pin,
                size: 17),
            title: Text(c.isPinned ? '取消置顶' : '置顶会话'),
          ),
        ),
        PopupMenuItem(
          value: 'mute',
          child: ListTile(
            dense: true,
            leading: FdbIcon(c.isMuted ? FdbIconName.unmute : FdbIconName.mute,
                size: 17),
            title: Text(c.isMuted ? '开启消息提醒' : '静音此会话'),
          ),
        ),
        if (!c.isSavedMessages)
          PopupMenuItem(
            value: 'archive',
            child: ListTile(
              dense: true,
              leading: FdbIcon(
                  c.isArchived ? FdbIconName.archiveOpen : FdbIconName.archive,
                  size: 17),
              title: Text(c.isArchived ? '移出归档' : '归档此会话'),
            ),
          ),
      ],
    );
    if (!mounted || action == null) return;
    switch (action) {
      case 'pin':
        await widget.manager.togglePinConversation(c);
        break;
      case 'mute':
        await widget.manager.toggleMuteConversation(c);
        break;
      case 'archive':
        await widget.manager.toggleArchiveConversation(c);
        break;
    }
  }

  void _openQuickSwitcher() {
    QuickSwitcherDialog.show(
      context,
      manager: widget.manager,
      onSelectConversation: (conv) async {
        await widget.manager.selectConversation(conv);
        if (mounted && MediaQuery.of(context).size.width < 840) {
          setState(() => _mobileInChat = true);
        }
      },
    );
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

  void _openMobileInfoDrawer(ChatConversation conv) {
    Navigator.of(context).push(MaterialPageRoute(
      builder: (ctx) => Scaffold(
        body: SafeArea(
          child: InfoMediaDrawer(
            manager: widget.manager,
            conversation: conv,
            onClose: () => Navigator.pop(ctx),
            onJumpToMessage: (msg) {
              Navigator.pop(ctx);
              _chatPaneKey.currentState?.jumpToMessage(msg.messageId);
            },
          ),
        ),
      ),
    ));
  }

  @override
  Widget build(BuildContext context) {
    return CallbackShortcuts(
      bindings: <ShortcutActivator, VoidCallback>{
        const SingleActivator(LogicalKeyboardKey.keyK, control: true):
            _openQuickSwitcher,
        const SingleActivator(LogicalKeyboardKey.keyK, meta: true):
            _openQuickSwitcher,
        const SingleActivator(LogicalKeyboardKey.keyF, control: true): () =>
            _chatPaneKey.currentState?.toggleSearchBar(openOnly: true),
        const SingleActivator(LogicalKeyboardKey.keyF, meta: true): () =>
            _chatPaneKey.currentState?.toggleSearchBar(openOnly: true),
      },
      child: Focus(
        autofocus: true,
        child: AnimatedBuilder(
          animation: Listenable.merge([widget.manager, widget.lockService]),
          builder: (context, _) {
            final session = widget.manager.activeSession;
            if (session == null) return const SizedBox.shrink();

            final width = MediaQuery.of(context).size.width;
            final isDesktopLayout = width >= 840;
            final selected = widget.manager.selectedConversation;
            final canShowSideDrawer =
                isDesktopLayout && width >= 1120 && _infoDrawerOpen && selected != null;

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
                    VerticalDivider(
                        width: 1, color: context.fdbColors.dividerColor),
                    Expanded(
                      child: _buildChatArea(
                        selected,
                        onToggleInfo: () {
                          if (selected == null) return;
                          if (width >= 1120) {
                            setState(() => _infoDrawerOpen = !_infoDrawerOpen);
                          } else {
                            _openMobileInfoDrawer(selected);
                          }
                        },
                      ),
                    ),
                    if (canShowSideDrawer) ...[
                      VerticalDivider(
                          width: 1, color: context.fdbColors.dividerColor),
                      SizedBox(
                        key: const Key('desktop_info_media_drawer'),
                        width: 320,
                        child: InfoMediaDrawer(
                          manager: widget.manager,
                          conversation: selected,
                          onClose: () =>
                              setState(() => _infoDrawerOpen = false),
                          onJumpToMessage: (msg) => _chatPaneKey.currentState
                              ?.jumpToMessage(msg.messageId),
                        ),
                      ),
                    ],
                  ],
                ),
              );
            }

            // Mobile adaptive layout (< 840px)
            if (_mobileInChat && selected != null) {
              return Scaffold(
                key: const Key('mobile_chat_scaffold'),
                body: SafeArea(
                  child: ChatPane(
                    key: _chatPaneKey,
                    manager: widget.manager,
                    conversation: selected,
                    onBackMobile: () => setState(() => _mobileInChat = false),
                    onToggleInfoDrawer: () => _openMobileInfoDrawer(selected),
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
                    icon: const FdbIcon(FdbIconName.broadcast, size: 20),
                    onPressed: _openBroadcast,
                  ),
                  IconButton(
                    tooltip: '新建聊天/群聊',
                    icon: const FdbIcon(FdbIconName.add, size: 20),
                    onPressed: _showNewChatDialog,
                  ),
                ],
              ),
              drawer: _buildMobileDrawer(session),
              body: _buildConversationColumn(session, isDesktop: false),
            );
          },
        ),
      ),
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
                    icon: const FdbIcon(FdbIconName.addAccount,
                        color: Colors.white70, size: 22),
                  ),
                ),
              ],
            ),
          ),
          // Tool shortcuts using FdbIcon
          IconButton(
            tooltip: '收藏夹（Saved Messages）',
            onPressed: () => widget.manager.openSavedMessages(),
            icon: const FdbIcon(FdbIconName.savedMessages,
                color: Colors.white70, size: 20),
          ),
          IconButton(
            tooltip: '快捷跳转 (Ctrl+K)',
            onPressed: _openQuickSwitcher,
            icon: const FdbIcon(FdbIconName.search,
                color: Colors.white70, size: 20),
          ),
          IconButton(
            tooltip: '快捷群发工作台',
            onPressed: _openBroadcast,
            icon: const FdbIcon(FdbIconName.broadcast,
                color: Colors.white70, size: 20),
          ),
          IconButton(
            tooltip: '标签分组管理',
            onPressed: _openFolders,
            icon: const FdbIcon(FdbIconName.settingsFolders,
                color: Colors.white70, size: 20),
          ),
          if (active.profile.isAdmin)
            IconButton(
              tooltip: '私有管理后台',
              onPressed: _openAdmin,
              icon: const FdbIcon(FdbIconName.admin,
                  color: Color(0xFF4ADE80), size: 20),
            ),
          if (widget.lockService.isEnabled)
            IconButton(
              tooltip: '立即锁定工作区',
              onPressed: widget.lockService.lockNow,
              icon: const FdbIcon(FdbIconName.dialogsLockOn,
                  color: Colors.amberAccent, size: 20),
            ),
          IconButton(
            tooltip: '切换浅色 / 深色主题',
            onPressed: () {
              final next = widget.manager.themeMode == ThemeMode.dark
                  ? ThemeMode.light
                  : ThemeMode.dark;
              widget.manager.setThemeMode(next);
            },
            icon: FdbIcon(
              FdbIconName.nightMode,
              color: widget.manager.themeMode == ThemeMode.dark
                  ? const Color(0xFF4ADE80)
                  : Colors.white70,
              size: 20,
            ),
          ),
          IconButton(
            tooltip: '设置与更新',
            onPressed: _openSettings,
            icon: const FdbIcon(FdbIconName.settings,
                color: Colors.white70, size: 20),
          ),
        ],
      ),
    );
  }

  Widget _buildConversationColumn(AccountSession session,
      {required bool isDesktop}) {
    final fdb = context.fdbColors;
    final query = _searchCtrl.text;
    final convs = widget.manager.filteredConversations(query);
    final archived = widget.manager.archivedConversations;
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
                          session.connected ? '私有安全通道在线' : '离线（重连中）',
                          style: TextStyle(fontSize: 11, color: fdb.subtleText),
                        ),
                      ],
                    ),
                  ),
                  IconButton(
                    tooltip: '新建私聊或群聊',
                    icon: const FdbIcon(FdbIconName.edit, size: 19),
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
              decoration: InputDecoration(
                hintText: isDesktop ? '搜索会话 / Ctrl+K 速切...' : '搜索联系人、群聊或消息...',
                prefixIcon: const Padding(
                  padding: EdgeInsets.all(11),
                  child: FdbIcon(FdbIconName.search, size: 17),
                ),
                suffixIcon: _searchCtrl.text.isNotEmpty
                    ? IconButton(
                        icon: const FdbIcon(FdbIconName.clear, size: 15),
                        onPressed: () {
                          _searchCtrl.clear();
                          setState(() {});
                        },
                      )
                    : null,
                isDense: true,
              ),
              onChanged: (_) => setState(() {}),
            ),
          ),
          // Folder / Tag horizontal filter tabs with FdbIcon folder icons
          SizedBox(
            height: 38,
            child: ListView(
              scrollDirection: Axis.horizontal,
              padding: const EdgeInsets.symmetric(horizontal: 10),
              children: [
                Padding(
                  padding: const EdgeInsets.only(right: 6),
                  child: ChoiceChip(
                    avatar: const FdbIcon(FdbIconName.folderAll, size: 14),
                    label: const Text('全部', style: TextStyle(fontSize: 12)),
                    selected: widget.manager.selectedFolderId == null,
                    onSelected: (_) => widget.manager.selectFolder(null),
                  ),
                ),
                ...folders.map((f) => Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: ChoiceChip(
                        avatar: FdbIcon(
                          FdbIconName.folderFromKey(f.iconName),
                          size: 14,
                        ),
                        label: Text(f.name, style: const TextStyle(fontSize: 12)),
                        selected: widget.manager.selectedFolderId == f.id,
                        onSelected: (_) => widget.manager.selectFolder(f.id),
                      ),
                    )),
                ActionChip(
                  avatar: const FdbIcon(FdbIconName.add, size: 14),
                  label: const Text('分组', style: TextStyle(fontSize: 12)),
                  onPressed: _openFolders,
                ),
              ],
            ),
          ),
          const SizedBox(height: 6),
          Divider(height: 1, color: fdb.dividerColor),

          // Collapsible Archive section (when searching is empty)
          if (query.trim().isEmpty &&
              widget.manager.selectedFolderId == null &&
              archived.isNotEmpty)
            Column(
              children: [
                Material(
                  color: fdb.dividerColor.withValues(alpha: 0.22),
                  child: InkWell(
                    onTap: () => setState(() => _showArchived = !_showArchived),
                    child: Padding(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 14, vertical: 9),
                      child: Row(
                        children: [
                          CircleAvatar(
                            radius: 14,
                            backgroundColor: fdb.subtleText.withValues(alpha: 0.2),
                            child: FdbIcon(
                              _showArchived
                                  ? FdbIconName.archiveOpen
                                  : FdbIconName.archive,
                              size: 15,
                              color: fdb.subtleText,
                            ),
                          ),
                          const SizedBox(width: 10),
                          Expanded(
                            child: Text(
                              '已归档会话 (${archived.length})',
                              style: const TextStyle(
                                  fontSize: 13, fontWeight: FontWeight.w600),
                            ),
                          ),
                          if (session.archivedUnread > 0)
                            Container(
                              padding: const EdgeInsets.symmetric(
                                  horizontal: 6, vertical: 1.5),
                              decoration: BoxDecoration(
                                color: fdb.subtleText,
                                borderRadius: BorderRadius.circular(10),
                              ),
                              child: Text(
                                '${session.archivedUnread}',
                                style: const TextStyle(
                                    color: Colors.white, fontSize: 10.5),
                              ),
                            ),
                          const SizedBox(width: 4),
                          Icon(
                            _showArchived
                                ? Icons.expand_less
                                : Icons.expand_more,
                            size: 18,
                            color: fdb.subtleText,
                          ),
                        ],
                      ),
                    ),
                  ),
                ),
                if (_showArchived)
                  ...archived.map((c) {
                    final selected =
                        widget.manager.selectedChannelKey == c.channelKey;
                    return _buildConvTile(c, selected, isDesktop, fdb);
                  }),
                Divider(height: 1, color: fdb.dividerColor),
              ],
            ),

          // Main Conversation list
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
      child: GestureDetector(
        onSecondaryTapDown: (d) => _showConvContextMenu(c, d.globalPosition),
        onLongPressStart: (d) => _showConvContextMenu(c, d.globalPosition),
        child: InkWell(
          onTap: () async {
            await widget.manager.selectConversation(c);
            if (!isDesktop && mounted) {
              setState(() => _mobileInChat = true);
            }
          },
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
            child: Row(
              children: [
                CircleAvatar(
                  radius: 23,
                  backgroundColor: c.isSavedMessages
                      ? BrandConfig.primaryColor
                      : (c.isGroup
                          ? const Color(0xFF0EA5E9).withValues(alpha: 0.16)
                          : BrandConfig.primaryColor.withValues(alpha: 0.15)),
                  child: FdbIcon(
                    c.isSavedMessages
                        ? FdbIconName.savedMessages
                        : (c.isGroup ? FdbIconName.groups : FdbIconName.profile),
                    size: 21,
                    color: c.isSavedMessages
                        ? Colors.white
                        : (c.isGroup
                            ? const Color(0xFF0284C7)
                            : BrandConfig.primaryColor),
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
                              child: FdbIcon(FdbIconName.dialogsPinned,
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
                          if (c.isMuted)
                            Padding(
                              padding: const EdgeInsets.only(right: 4),
                              child: FdbIcon(FdbIconName.dialogsMute,
                                  size: 13, color: fdb.subtleText),
                            ),
                          Text(timeStr,
                              style: TextStyle(
                                  fontSize: 11, color: fdb.subtleText)),
                        ],
                      ),
                      const SizedBox(height: 4),
                      Row(
                        children: [
                          if (c.hasDraft)
                            Expanded(
                              child: RichText(
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                text: TextSpan(
                                  style: TextStyle(
                                      fontSize: 12.5, color: fdb.subtleText),
                                  children: [
                                    const TextSpan(
                                      text: '[草稿] ',
                                      style: TextStyle(
                                        color: Colors.redAccent,
                                        fontWeight: FontWeight.w700,
                                      ),
                                    ),
                                    TextSpan(text: c.draftText),
                                  ],
                                ),
                              ),
                            )
                          else ...[
                            if (c.hasRecalled)
                              const Padding(
                                padding: EdgeInsets.only(right: 4),
                                child: FdbIcon(FdbIconName.shield,
                                    size: 13, color: Colors.amber),
                              ),
                            Expanded(
                              child: Text(
                                c.lastMessage,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                    fontSize: 12.5, color: fdb.subtleText),
                              ),
                            ),
                          ],
                          if (c.hasUnreadMention)
                            Container(
                              margin: const EdgeInsets.only(left: 5),
                              width: 20,
                              height: 20,
                              decoration: const BoxDecoration(
                                color: BrandConfig.primaryColor,
                                shape: BoxShape.circle,
                              ),
                              child: const Center(
                                child: FdbIcon(FdbIconName.dialogsMention,
                                    size: 12, color: Colors.white),
                              ),
                            ),
                          if (c.unreadCount > 0)
                            Container(
                              margin: const EdgeInsets.only(left: 5),
                              padding: const EdgeInsets.symmetric(
                                  horizontal: 7, vertical: 2),
                              decoration: BoxDecoration(
                                color: c.isMuted
                                    ? fdb.subtleText.withValues(alpha: 0.65)
                                    : BrandConfig.primaryColor,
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
      ),
    );
  }

  Widget _buildChatArea(
    ChatConversation? conv, {
    required VoidCallback onToggleInfo,
  }) {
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
    return ChatPane(
      key: _chatPaneKey,
      manager: widget.manager,
      conversation: conv,
      onToggleInfoDrawer: onToggleInfo,
      infoDrawerOpen: _infoDrawerOpen,
    );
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
              leading: const FdbIcon(FdbIconName.addAccount, size: 20),
              title: const Text('添加新账号'),
              onTap: () {
                Navigator.pop(context);
                _openAddAccount();
              },
            ),
            const Divider(),
            ListTile(
              leading: const FdbIcon(FdbIconName.savedMessages,
                  size: 20, color: BrandConfig.primaryColor),
              title: const Text('收藏夹（Saved Messages）'),
              onTap: () async {
                Navigator.pop(context);
                await widget.manager.openSavedMessages();
                if (mounted) setState(() => _mobileInChat = true);
              },
            ),
            ListTile(
              leading: const FdbIcon(FdbIconName.broadcast, size: 20),
              title: const Text('快捷群发工作台'),
              onTap: () {
                Navigator.pop(context);
                _openBroadcast();
              },
            ),
            ListTile(
              leading: const FdbIcon(FdbIconName.settingsFolders, size: 20),
              title: const Text('自定义标签分组'),
              onTap: () {
                Navigator.pop(context);
                _openFolders();
              },
            ),
            if (active.profile.isAdmin)
              ListTile(
                leading: const FdbIcon(FdbIconName.admin, size: 20),
                title: const Text('私有管理后台'),
                onTap: () {
                  Navigator.pop(context);
                  _openAdmin();
                },
              ),
            ListTile(
              leading: const FdbIcon(FdbIconName.settings, size: 20),
              title: const Text('设置与壁纸 / 更新'),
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
