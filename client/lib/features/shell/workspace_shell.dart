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
import '../chat/tg_animations.dart';
import '../folders/folders_dialog.dart';
import '../settings/settings_dialog.dart';
import '../stickers/sticker_registry.dart';
import 'quick_switcher_dialog.dart';
import 'tg_main_drawer.dart';
import 'tg_peer_avatar.dart';

/// 1:1 Telegram Desktop (`>= 840px`) and Telegram Android (`< 840px`) main shell:
/// - Desktop: 72px vertical folder rail + 274px slide-out drawer + resizable
///   320px conversation column (54px pill search + 4-tab global search, 62px
///   solid-active rows + mark-unread dot, bottom-left auto-update banner) +
///   ChatPane + collapsible 300px InfoDrawer.
/// - Mobile: TG solid AppBar + underlined horizontal Folder TabBar + 62px list +
///   bottom-right circular Compose FAB.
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
  bool _mobileSearching = false;
  bool _showArchived = false;
  bool _infoDrawerOpen = false;
  bool _desktopDrawerOpen = false;
  double _sidebarWidth = 320.0;
  String? _hoveredChannelKey;
  // v2.2.0: 4-tab global search ('chats' | 'messages' | 'media' | 'links')
  String _searchCategory = 'chats';
  List<ChatMessage> _globalSearchResults = const [];

  @override
  void dispose() {
    _searchCtrl.dispose();
    super.dispose();
  }

  Future<void> _runGlobalSearch() async {
    if (_searchCategory == 'chats') {
      if (_globalSearchResults.isNotEmpty) {
        setState(() => _globalSearchResults = const []);
      }
      return;
    }
    final res = await widget.manager.searchGlobalMessages(
      _searchCtrl.text,
      category: _searchCategory,
    );
    if (mounted) {
      setState(() => _globalSearchResults = res);
    }
  }

  Future<void> _showNewChatDialog({bool defaultGroup = false}) async {
    final ctrl = TextEditingController();
    var isGroup = defaultGroup;
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => StatefulBuilder(
        builder: (ctx, setS) => AlertDialog(
          title: Text(isGroup ? '新建私有群组' : '添加好友 / 发起私聊'),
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
          value: 'mark_unread',
          child: ListTile(
            dense: true,
            leading: Icon(
              (c.markedUnread || c.unreadCount > 0)
                  ? Icons.mark_chat_read_outlined
                  : Icons.mark_chat_unread_outlined,
              size: 18,
            ),
            title: Text(
              (c.markedUnread || c.unreadCount > 0) ? '标为已读' : '标记为未读',
            ),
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
        if (mounted) {
          TgAnimatedToast.show(
            context,
            c.isPinned ? '已取消置顶会话' : '已置顶会话',
            tgsAsset: c.isPinned
                ? StickerRegistry.toastUnpin
                : StickerRegistry.toastPin,
            animate: widget.manager.animationsEnabled,
          );
        }
        break;
      case 'mark_unread':
        await widget.manager.toggleMarkConversationUnread(c);
        break;
      case 'mute':
        await widget.manager.toggleMuteConversation(c);
        if (mounted) {
          TgAnimatedToast.show(
            context,
            c.isMuted ? '已恢复会话提醒' : '已静音此会话',
            tgsAsset: c.isMuted
                ? StickerRegistry.toastUnmute
                : StickerRegistry.toastMute,
            animate: widget.manager.animationsEnabled,
          );
        }
        break;
      case 'archive':
        await widget.manager.toggleArchiveConversation(c);
        if (mounted) {
          TgAnimatedToast.show(
            context,
            c.isArchived ? '已移出归档' : '会话已归档',
            tgsAsset: StickerRegistry.toastArchived,
            animate: widget.manager.animationsEnabled,
          );
        }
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
        const SingleActivator(LogicalKeyboardKey.escape): () {
          if (_desktopDrawerOpen) {
            setState(() => _desktopDrawerOpen = false);
          }
        },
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
            final canShowSideDrawer = isDesktopLayout &&
                width >= 1120 &&
                _infoDrawerOpen &&
                selected != null;

            if (isDesktopLayout) {
              return _buildDesktopShell(
                session: session,
                selected: selected,
                width: width,
                canShowSideDrawer: canShowSideDrawer,
              );
            }

            return _buildMobileShell(session: session, selected: selected);
          },
        ),
      ),
    );
  }

  /// 1:1 Official Telegram Desktop 3-column shell + 274px slide-out drawer.
  Widget _buildDesktopShell({
    required AccountSession session,
    required ChatConversation? selected,
    required double width,
    required bool canShowSideDrawer,
  }) {
    final fdb = context.fdbColors;
    return Scaffold(
      key: const Key('desktop_workspace_shell'),
      body: Stack(
        children: [
          Row(
            children: [
              // 1. Official 72px vertical Folder Rail (`windowFiltersWidth: 72px`)
              _buildTgFolderRail(session, fdb),
              // 2. Resizable Conversation List Column (260px ~ 460px, default 320px)
              SizedBox(
                width: _sidebarWidth,
                child: _buildConversationColumn(session, isDesktop: true),
              ),
              // Draggable hairline splitter matching TG Desktop
              MouseRegion(
                cursor: SystemMouseCursors.resizeColumn,
                child: GestureDetector(
                  behavior: HitTestBehavior.translucent,
                  onHorizontalDragUpdate: (d) {
                    setState(() {
                      _sidebarWidth =
                          (_sidebarWidth + d.delta.dx).clamp(260.0, 460.0);
                    });
                  },
                  child: Container(
                    width: 4,
                    color: Colors.transparent,
                    child: Center(
                      child: Container(width: 1, color: fdb.dividerColor),
                    ),
                  ),
                ),
              ),
              // 3. Main Chat Area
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
              // 4. Optional Right 300px Info & 5-Tab Shared Media Drawer
              if (canShowSideDrawer) ...[
                Container(width: 1, color: fdb.dividerColor),
                SizedBox(
                  key: const Key('desktop_info_media_drawer'),
                  width: 300,
                  child: InfoMediaDrawer(
                    manager: widget.manager,
                    conversation: selected!,
                    onClose: () => setState(() => _infoDrawerOpen = false),
                    onJumpToMessage: (msg) =>
                        _chatPaneKey.currentState?.jumpToMessage(msg.messageId),
                  ),
                ),
              ],
            ],
          ),

          // Scrim + Animated 274px Telegram Slide-out Main Menu Drawer
          if (_desktopDrawerOpen)
            Positioned.fill(
              child: GestureDetector(
                onTap: () => setState(() => _desktopDrawerOpen = false),
                child: AnimatedContainer(
                  duration: const Duration(milliseconds: 180),
                  color: Colors.black.withValues(alpha: 0.38),
                ),
              ),
            ),
          AnimatedPositioned(
            duration: const Duration(milliseconds: 210),
            curve: Curves.easeOutCubic,
            top: 0,
            bottom: 0,
            left: _desktopDrawerOpen ? 0 : -280,
            child: IgnorePointer(
              ignoring: !_desktopDrawerOpen,
              child: TgMainDrawer(
                key: const Key('tg_desktop_main_drawer'),
                manager: widget.manager,
                lockService: widget.lockService,
                onClose: () => setState(() => _desktopDrawerOpen = false),
                onNewGroup: () => _showNewChatDialog(defaultGroup: true),
                onAddContact: () => _showNewChatDialog(defaultGroup: false),
                onAddAccount: _openAddAccount,
                onOpenBroadcast: _openBroadcast,
                onOpenFolders: _openFolders,
                onOpenAdmin: _openAdmin,
                onOpenSettings: _openSettings,
                onOpenSavedMessages: () => widget.manager.openSavedMessages(),
              ),
            ),
          ),
        ],
      ),
    );
  }

  /// 1:1 Official Telegram Desktop 72px vertical Folder Rail.
  Widget _buildTgFolderRail(AccountSession session, FaDianBaoColors fdb) {
    final otherAccountsUnread = widget.manager.sessions
        .where((s) => s.profile.accountId != session.profile.accountId)
        .fold<int>(0, (sum, s) => sum + s.totalUnread);
    final folders = session.folders;

    return Container(
      key: const Key('tg_folder_rail'),
      width: 72,
      color: fdb.railBg,
      child: Column(
        children: [
          // Top 54px Hamburger Menu trigger (`dialogs/dialogs_menu`)
          SizedBox(
            height: 54,
            width: 72,
            child: InkWell(
              key: const Key('tg_hamburger_btn'),
              onTap: () => setState(() => _desktopDrawerOpen = true),
              child: Center(
                child: Stack(
                  clipBehavior: Clip.none,
                  children: [
                    FdbIcon(FdbIconName.menu,
                        size: 22, color: fdb.railIconFg),
                    if (otherAccountsUnread > 0)
                      Positioned(
                        right: -4,
                        top: -4,
                        child: Container(
                          width: 8,
                          height: 8,
                          decoration: BoxDecoration(
                            color: fdb.unreadBg,
                            shape: BoxShape.circle,
                          ),
                        ),
                      ),
                  ],
                ),
              ),
            ),
          ),
          // Vertical Folder Tabs
          Expanded(
            child: ListView(
              padding: EdgeInsets.zero,
              children: [
                _folderRailItem(
                  icon: FdbIconName.folderAll,
                  label: '全部会话',
                  selected: widget.manager.selectedFolderId == null,
                  unreadCount: widget.manager.folderUnreadCount(null),
                  onTap: () => widget.manager.selectFolder(null),
                  fdb: fdb,
                ),
                ...folders.map((f) => _folderRailItem(
                      icon: FdbIconName.folderFromKey(f.iconName),
                      label: f.name,
                      selected: widget.manager.selectedFolderId == f.id,
                      unreadCount: widget.manager.folderUnreadCount(f.id),
                      onTap: () => widget.manager.selectFolder(f.id),
                      fdb: fdb,
                    )),
                _folderRailItem(
                  icon: FdbIconName.folderEdit,
                  label: '编辑',
                  selected: false,
                  unreadCount: 0,
                  onTap: _openFolders,
                  fdb: fdb,
                ),
              ],
            ),
          ),
          // Bottom subtle brand badge tooltip
          Padding(
            padding: const EdgeInsets.only(bottom: 10),
            child: Tooltip(
              message: '${BrandConfig.appName} v${BrandConfig.versionName}',
              child: ClipRRect(
                borderRadius: BorderRadius.circular(8),
                child: Image.asset(BrandConfig.logoAsset, width: 28, height: 28),
              ),
            ),
          ),
        ],
      ),
    );
  }

  Widget _folderRailItem({
    required FdbIconName icon,
    required String label,
    required bool selected,
    required int unreadCount,
    required VoidCallback onTap,
    required FaDianBaoColors fdb,
  }) {
    final fg = selected ? fdb.railIconActiveFg : fdb.railIconFg;
    return Material(
      color: selected ? fdb.railActiveBg : Colors.transparent,
      child: InkWell(
        onTap: onTap,
        child: SizedBox(
          height: 62,
          width: 72,
          child: Stack(
            children: [
              Center(
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    FdbIcon(icon, size: 24, color: fg),
                    const SizedBox(height: 4),
                    Padding(
                      padding: const EdgeInsets.symmetric(horizontal: 4),
                      child: Text(
                        label,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          fontSize: 10.5,
                          fontWeight:
                              selected ? FontWeight.w600 : FontWeight.w400,
                          color: fg,
                        ),
                      ),
                    ),
                  ],
                ),
              ),
              if (unreadCount > 0)
                Positioned(
                  right: 8,
                  top: 7,
                  child: Container(
                    padding:
                        const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
                    decoration: BoxDecoration(
                      color: fdb.unreadBg,
                      borderRadius: BorderRadius.circular(9),
                    ),
                    child: Text(
                      unreadCount > 99 ? '99+' : '$unreadCount',
                      style: const TextStyle(
                        color: Colors.white,
                        fontSize: 9.5,
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  /// 1:1 Official Telegram Android layout (`< 840px`).
  Widget _buildMobileShell({
    required AccountSession session,
    required ChatConversation? selected,
  }) {
    final fdb = context.fdbColors;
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

    final folders = session.folders;
    return Scaffold(
      key: const Key('mobile_workspace_shell'),
      appBar: AppBar(
        backgroundColor: fdb.drawerCoverBg,
        foregroundColor: Colors.white,
        titleSpacing: 4,
        title: _mobileSearching
            ? TextField(
                controller: _searchCtrl,
                autofocus: true,
                style: const TextStyle(color: Colors.white, fontSize: 16),
                cursorColor: Colors.white,
                decoration: InputDecoration(
                  hintText: '搜索会话或消息...',
                  hintStyle:
                      TextStyle(color: Colors.white.withValues(alpha: 0.72)),
                  border: InputBorder.none,
                  enabledBorder: InputBorder.none,
                  focusedBorder: InputBorder.none,
                  filled: false,
                  isDense: true,
                ),
                onChanged: (_) => setState(() {}),
              )
            : const Text(
                BrandConfig.appName,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(fontSize: 19, fontWeight: FontWeight.w600),
              ),
        actions: [
          IconButton(
            tooltip: _mobileSearching ? '关闭搜索' : '搜索',
            icon: FdbIcon(
              _mobileSearching ? FdbIconName.clear : FdbIconName.search,
              size: 20,
              color: Colors.white,
            ),
            onPressed: () {
              setState(() {
                _mobileSearching = !_mobileSearching;
                if (!_mobileSearching) _searchCtrl.clear();
              });
            },
          ),
        ],
        // Underlined Horizontal Folder TabBar matching Telegram Android!
        bottom: PreferredSize(
          preferredSize: const Size.fromHeight(40),
          child: SizedBox(
            height: 40,
            child: ListView(
              scrollDirection: Axis.horizontal,
              padding: const EdgeInsets.symmetric(horizontal: 10),
              children: [
                _mobileFolderTab(
                  label: '全部会话',
                  unread: widget.manager.folderUnreadCount(null),
                  selected: widget.manager.selectedFolderId == null,
                  onTap: () => widget.manager.selectFolder(null),
                ),
                ...folders.map((f) => _mobileFolderTab(
                      label: f.name,
                      unread: widget.manager.folderUnreadCount(f.id),
                      selected: widget.manager.selectedFolderId == f.id,
                      onTap: () => widget.manager.selectFolder(f.id),
                    )),
              ],
            ),
          ),
        ),
      ),
      drawer: Drawer(
        width: 274,
        child: SafeArea(
          child: TgMainDrawer(
            manager: widget.manager,
            lockService: widget.lockService,
            onClose: () => Navigator.of(context).pop(),
            onNewGroup: () => _showNewChatDialog(defaultGroup: true),
            onAddContact: () => _showNewChatDialog(defaultGroup: false),
            onAddAccount: _openAddAccount,
            onOpenBroadcast: _openBroadcast,
            onOpenFolders: _openFolders,
            onOpenAdmin: _openAdmin,
            onOpenSettings: _openSettings,
            onOpenSavedMessages: () async {
              await widget.manager.openSavedMessages();
              if (mounted) setState(() => _mobileInChat = true);
            },
          ),
        ),
      ),
      body: _buildConversationColumn(session, isDesktop: false),
      // Iconic Telegram Android circular compose FAB
      floatingActionButton: FloatingActionButton(
        key: const Key('tg_mobile_compose_fab'),
        backgroundColor: fdb.accent,
        foregroundColor: Colors.white,
        shape: const CircleBorder(),
        onPressed: () => _showNewChatDialog(defaultGroup: false),
        child: const FdbIcon(FdbIconName.edit, size: 22, color: Colors.white),
      ),
    );
  }

  Widget _mobileFolderTab({
    required String label,
    required int unread,
    required bool selected,
    required VoidCallback onTap,
  }) {
    return InkWell(
      onTap: onTap,
      child: Container(
        padding: const EdgeInsets.symmetric(horizontal: 14),
        decoration: BoxDecoration(
          border: Border(
            bottom: BorderSide(
              color: selected ? Colors.white : Colors.transparent,
              width: 3,
            ),
          ),
        ),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Text(
              label,
              style: TextStyle(
                color: selected
                    ? Colors.white
                    : Colors.white.withValues(alpha: 0.72),
                fontSize: 13.5,
                fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
              ),
            ),
            if (unread > 0) ...[
              const SizedBox(width: 5),
              Container(
                padding:
                    const EdgeInsets.symmetric(horizontal: 5.5, vertical: 1),
                decoration: BoxDecoration(
                  color: Colors.white.withValues(alpha: selected ? 0.95 : 0.35),
                  borderRadius: BorderRadius.circular(10),
                ),
                child: Text(
                  '$unread',
                  style: TextStyle(
                    color: selected
                        ? context.fdbColors.drawerCoverBg
                        : Colors.white,
                    fontSize: 10.5,
                    fontWeight: FontWeight.w700,
                  ),
                ),
              ),
            ],
          ],
        ),
      ),
    );
  }

  Widget _buildConversationColumn(AccountSession session,
      {required bool isDesktop}) {
    final fdb = context.fdbColors;
    final query = _searchCtrl.text;
    final convs = widget.manager.filteredConversations(query);
    final archived = widget.manager.archivedConversations;
    final update = widget.manager.availableUpdate;

    return Container(
      color: fdb.sidebarBg,
      child: Column(
        children: [
          // 54px Top Pill Search Bar on Desktop (aligned with 54px Chat Header!)
          if (isDesktop)
            Container(
              height: 54,
              padding: const EdgeInsets.symmetric(horizontal: 10),
              alignment: Alignment.center,
              child: Container(
                height: 34,
                decoration: BoxDecoration(
                  color: fdb.filterInputBg,
                  borderRadius: BorderRadius.circular(18),
                ),
                child: Row(
                  children: [
                    const SizedBox(width: 12),
                    FdbIcon(FdbIconName.search,
                        size: 16, color: fdb.subtleText),
                    const SizedBox(width: 8),
                    Expanded(
                      child: TextField(
                        controller: _searchCtrl,
                        style: const TextStyle(fontSize: 13.5),
                        decoration: InputDecoration(
                          hintText: '搜索',
                          hintStyle:
                              TextStyle(fontSize: 13.5, color: fdb.subtleText),
                          border: InputBorder.none,
                          enabledBorder: InputBorder.none,
                          focusedBorder: InputBorder.none,
                          filled: false,
                          isDense: true,
                          contentPadding: EdgeInsets.zero,
                        ),
                        onChanged: (_) {
                          setState(() {});
                          _runGlobalSearch();
                        },
                      ),
                    ),
                    if (_searchCtrl.text.isNotEmpty)
                      IconButton(
                        padding: EdgeInsets.zero,
                        constraints:
                            const BoxConstraints(minWidth: 28, minHeight: 28),
                        icon: FdbIcon(FdbIconName.clear,
                            size: 14, color: fdb.subtleText),
                        onPressed: () {
                          _searchCtrl.clear();
                          setState(() {
                            _searchCategory = 'chats';
                            _globalSearchResults = const [];
                          });
                        },
                      )
                    else
                      const SizedBox(width: 10),
                  ],
                ),
              ),
            ),

          // v2.2.0: 4-Tab Categorized Global Search Strip when query is active
          if (query.trim().isNotEmpty)
            Container(
              height: 34,
              padding: const EdgeInsets.symmetric(horizontal: 8),
              decoration: BoxDecoration(
                border: Border(bottom: BorderSide(color: fdb.dividerColor)),
              ),
              child: Row(
                children: const [
                  ('chats', '会话'),
                  ('messages', '消息'),
                  ('media', '媒体'),
                  ('links', '链接'),
                ].map((tab) {
                  final active = _searchCategory == tab.$1;
                  return Expanded(
                    child: InkWell(
                      onTap: () {
                        setState(() => _searchCategory = tab.$1);
                        _runGlobalSearch();
                      },
                      child: Container(
                        alignment: Alignment.center,
                        decoration: BoxDecoration(
                          border: Border(
                            bottom: BorderSide(
                              color: active ? fdb.accent : Colors.transparent,
                              width: 2.2,
                            ),
                          ),
                        ),
                        child: Text(
                          tab.$2,
                          style: TextStyle(
                            fontSize: 12,
                            fontWeight:
                                active ? FontWeight.w700 : FontWeight.w500,
                            color: active ? fdb.accent : fdb.subtleText,
                          ),
                        ),
                      ),
                    ),
                  );
                }).toList(),
              ),
            ),

          // Collapsible Archive section
          if (query.trim().isEmpty &&
              widget.manager.selectedFolderId == null &&
              archived.isNotEmpty)
            Column(
              children: [
                InkWell(
                  onTap: () => setState(() => _showArchived = !_showArchived),
                  child: SizedBox(
                    height: 48,
                    child: Padding(
                      padding: const EdgeInsets.symmetric(horizontal: 12),
                      child: Row(
                        children: [
                          Container(
                            width: 38,
                            height: 38,
                            decoration: BoxDecoration(
                              color: fdb.unreadMutedBg,
                              shape: BoxShape.circle,
                            ),
                            child: Center(
                              child: FdbIcon(
                                _showArchived
                                    ? FdbIconName.archiveOpen
                                    : FdbIconName.archive,
                                size: 18,
                                color: Colors.white,
                              ),
                            ),
                          ),
                          const SizedBox(width: 12),
                          Expanded(
                            child: Text(
                              '已归档会话 (${archived.length})',
                              style: const TextStyle(
                                fontSize: 13.5,
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                          ),
                          if (session.archivedUnread > 0)
                            Container(
                              padding: const EdgeInsets.symmetric(
                                  horizontal: 6, vertical: 1.5),
                              decoration: BoxDecoration(
                                color: fdb.unreadMutedBg,
                                borderRadius: BorderRadius.circular(10),
                              ),
                              child: Text(
                                '${session.archivedUnread}',
                                style: const TextStyle(
                                    color: Colors.white,
                                    fontSize: 11,
                                    fontWeight: FontWeight.w600),
                              ),
                            ),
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
                    final selected = isDesktop &&
                        widget.manager.selectedChannelKey == c.channelKey;
                    return _buildConvTile(c, selected, isDesktop, fdb);
                  }),
                Divider(height: 1, color: fdb.dividerColor),
              ],
            ),

          // Main 62px Conversation List OR Categorized Global Search Results
          Expanded(
            child: (query.trim().isNotEmpty && _searchCategory != 'chats')
                ? (_globalSearchResults.isEmpty
                    ? Center(
                        child: Text(
                          '未找到匹配结果',
                          style:
                              TextStyle(color: fdb.subtleText, fontSize: 13),
                        ),
                      )
                    : ListView.separated(
                        itemCount: _globalSearchResults.length,
                        separatorBuilder: (_, __) =>
                            Divider(height: 1, color: fdb.dividerColor),
                        itemBuilder: (ctx, i) {
                          final m = _globalSearchResults[i];
                          final key = '${m.channelType}:${m.channelId}';
                          final convMatch = session.conversations
                              .where((c) => c.channelKey == key);
                          final convTitle = convMatch.isNotEmpty
                              ? convMatch.first.title
                              : m.fromName;
                          return ListTile(
                            dense: true,
                            title: Text(
                              convTitle,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: const TextStyle(
                                  fontSize: 13, fontWeight: FontWeight.w600),
                            ),
                            subtitle: Text(
                              m.previewText,
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                  fontSize: 12, color: fdb.subtleText),
                            ),
                            trailing: Text(
                              DateFormat('MM/dd').format(m.createdAt),
                              style: TextStyle(
                                  fontSize: 11, color: fdb.subtleText),
                            ),
                            onTap: () async {
                              if (convMatch.isNotEmpty) {
                                await widget.manager
                                    .selectConversation(convMatch.first);
                                if (!isDesktop && mounted) {
                                  setState(() => _mobileInChat = true);
                                }
                                WidgetsBinding.instance
                                    .addPostFrameCallback((_) {
                                  _chatPaneKey.currentState
                                      ?.jumpToMessage(m.messageId);
                                });
                              }
                            },
                          );
                        },
                      ))
                : (convs.isEmpty
                    ? Center(
                        child: Text(
                          '暂无会话，点击左上角 ☰ 添加好友或建群',
                          style:
                              TextStyle(color: fdb.subtleText, fontSize: 13),
                        ),
                      )
                    : ListView.builder(
                        itemCount: convs.length,
                        itemBuilder: (ctx, i) {
                          final c = convs[i];
                          final selected = isDesktop &&
                              widget.manager.selectedChannelKey ==
                                  c.channelKey;
                          return _buildConvTile(c, selected, isDesktop, fdb);
                        },
                      )),
          ),

          // Iconic Telegram Desktop bottom-left "UPDATE" solid pill banner!
          if (update != null || widget.manager.isDownloadingUpdate)
            _buildBottomUpdateBanner(fdb),
        ],
      ),
    );
  }

  Widget _buildBottomUpdateBanner(FaDianBaoColors fdb) {
    final update = widget.manager.availableUpdate;
    final progress = widget.manager.updateDownloadProgress;
    final downloading = widget.manager.isDownloadingUpdate;

    return Material(
      key: const Key('tg_update_banner'),
      color: fdb.dialogActiveBg,
      child: InkWell(
        onTap: downloading ? null : () => widget.manager.startInAppUpdate(),
        child: SizedBox(
          height: 46,
          width: double.infinity,
          child: Column(
            mainAxisAlignment: MainAxisAlignment.center,
            children: [
              Row(
                mainAxisAlignment: MainAxisAlignment.center,
                children: [
                  const FdbIcon(FdbIconName.download,
                      size: 16, color: Colors.white),
                  const SizedBox(width: 8),
                  Text(
                    downloading
                        ? '正在更新 ${((progress ?? 0) * 100).round()}%...'
                        : '更新${BrandConfig.appName} v${update?.versionName ?? ''}',
                    style: const TextStyle(
                      color: Colors.white,
                      fontSize: 13.5,
                      fontWeight: FontWeight.w700,
                      letterSpacing: 0.3,
                    ),
                  ),
                ],
              ),
              if (downloading && progress != null)
                Padding(
                  padding: const EdgeInsets.fromLTRB(16, 4, 16, 0),
                  child: LinearProgressIndicator(
                    value: progress,
                    minHeight: 3,
                    backgroundColor: Colors.white24,
                    valueColor:
                        const AlwaysStoppedAnimation<Color>(Colors.white),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  /// 1:1 Official Telegram Desktop `62px` conversation row (`dialogsRowHeight: 62px`).
  Widget _buildConvTile(
    ChatConversation c,
    bool selected,
    bool isDesktop,
    FaDianBaoColors fdb,
  ) {
    final timeStr = DateFormat('HH:mm').format(c.lastMessageAt);
    final isHovered = _hoveredChannelKey == c.channelKey && !selected;
    final rowBg = selected
        ? fdb.dialogActiveBg
        : (isHovered ? fdb.dialogHoverBg : Colors.transparent);
    final titleColor = selected ? Colors.white : null;
    final subColor =
        selected ? Colors.white.withValues(alpha: 0.88) : fdb.subtleText;
    final timeColor =
        selected ? Colors.white.withValues(alpha: 0.85) : fdb.subtleText;

    return MouseRegion(
      onEnter: (_) => setState(() => _hoveredChannelKey = c.channelKey),
      onExit: (_) {
        if (_hoveredChannelKey == c.channelKey) {
          setState(() => _hoveredChannelKey = null);
        }
      },
      child: Material(
        color: rowBg,
        child: GestureDetector(
          onSecondaryTapDown: (d) => _showConvContextMenu(c, d.globalPosition),
          onLongPressStart: (d) => _showConvContextMenu(c, d.globalPosition),
          child: InkWell(
            hoverColor: Colors.transparent,
            onTap: () async {
              await widget.manager.selectConversation(c);
              if (!isDesktop && mounted) {
                setState(() => _mobileInChat = true);
              }
            },
            child: SizedBox(
              height: 62,
              child: Padding(
                padding: const EdgeInsets.symmetric(horizontal: 10),
                child: Row(
                  children: [
                    TgPeerAvatar.fromConversation(c, size: 46),
                    const SizedBox(width: 11),
                    Expanded(
                      child: Column(
                        mainAxisAlignment: MainAxisAlignment.center,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Row(
                            children: [
                              if (c.isGroup)
                                Padding(
                                  padding: const EdgeInsets.only(right: 4),
                                  child: FdbIcon(
                                    FdbIconName.groups,
                                    size: 14,
                                    color: selected
                                        ? Colors.white.withValues(alpha: 0.9)
                                        : fdb.subtleText,
                                  ),
                                ),
                              Expanded(
                                child: Text(
                                  c.title,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    fontWeight: FontWeight.w600,
                                    fontSize: 14,
                                    color: titleColor,
                                  ),
                                ),
                              ),
                              if (c.isMuted)
                                Padding(
                                  padding: const EdgeInsets.only(right: 4),
                                  child: FdbIcon(
                                    FdbIconName.dialogsMute,
                                    size: 13,
                                    color: timeColor,
                                  ),
                                ),
                              Text(
                                timeStr,
                                style:
                                    TextStyle(fontSize: 11.5, color: timeColor),
                              ),
                            ],
                          ),
                          const SizedBox(height: 3.5),
                          Row(
                            children: [
                              if (c.hasDraft)
                                Expanded(
                                  child: RichText(
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    text: TextSpan(
                                      style: TextStyle(
                                          fontSize: 13, color: subColor),
                                      children: [
                                        TextSpan(
                                          text: '草稿: ',
                                          style: TextStyle(
                                            color: selected
                                                ? Colors.white
                                                : fdb.draftFg,
                                            fontWeight: FontWeight.w600,
                                          ),
                                        ),
                                        TextSpan(text: c.draftText),
                                      ],
                                    ),
                                  ),
                                )
                              else ...[
                                if (c.hasRecalled)
                                  Padding(
                                    padding: const EdgeInsets.only(right: 4),
                                    child: FdbIcon(
                                      FdbIconName.shield,
                                      size: 13,
                                      color: selected
                                          ? Colors.amber.shade200
                                          : Colors.amber.shade700,
                                    ),
                                  ),
                                Expanded(
                                  child: Text(
                                    c.lastMessage,
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    style:
                                        TextStyle(fontSize: 13, color: subColor),
                                  ),
                                ),
                              ],
                              if (c.hasUnreadMention)
                                Container(
                                  margin: const EdgeInsets.only(left: 5),
                                  width: 20,
                                  height: 20,
                                  decoration: BoxDecoration(
                                    color:
                                        selected ? Colors.white : fdb.unreadBg,
                                    shape: BoxShape.circle,
                                  ),
                                  child: Center(
                                    child: FdbIcon(
                                      FdbIconName.dialogsMention,
                                      size: 12,
                                      color: selected
                                          ? fdb.dialogActiveBg
                                          : Colors.white,
                                    ),
                                  ),
                                ),
                              if (c.unreadCount > 0)
                                Container(
                                  margin: const EdgeInsets.only(left: 5),
                                  padding: const EdgeInsets.symmetric(
                                      horizontal: 6.5, vertical: 1.5),
                                  decoration: BoxDecoration(
                                    color: selected
                                        ? Colors.white
                                        : (c.isMuted
                                            ? fdb.unreadMutedBg
                                            : fdb.unreadBg),
                                    borderRadius: BorderRadius.circular(11),
                                  ),
                                  child: Text(
                                    '${c.unreadCount}',
                                    style: TextStyle(
                                      color: selected
                                          ? fdb.dialogActiveBg
                                          : Colors.white,
                                      fontSize: 11.5,
                                      fontWeight: FontWeight.w700,
                                    ),
                                  ),
                                )
                              else if (c.markedUnread)
                                Container(
                                  key: Key('marked_unread_dot_${c.channelKey}'),
                                  margin: const EdgeInsets.only(left: 6),
                                  width: 11,
                                  height: 11,
                                  decoration: BoxDecoration(
                                    color: selected
                                        ? Colors.white
                                        : (c.isMuted
                                            ? fdb.unreadMutedBg
                                            : fdb.unreadBg),
                                    shape: BoxShape.circle,
                                  ),
                                )
                              else if (c.isPinned)
                                Padding(
                                  padding: const EdgeInsets.only(left: 6),
                                  child: FdbIcon(
                                    FdbIconName.dialogsPinned,
                                    size: 14,
                                    color: timeColor,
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
        ),
      ),
    );
  }

  Widget _buildChatArea(
    ChatConversation? conv, {
    required VoidCallback onToggleInfo,
  }) {
    final fdb = context.fdbColors;
    if (conv == null) {
      return ColoredBox(
        color: fdb.chatCanvasBg,
        child: Center(
          child: Container(
            padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 8),
            decoration: BoxDecoration(
              color: fdb.servicePillBg,
              borderRadius: BorderRadius.circular(16),
            ),
            child: const Text(
              '选择一个聊天开始发送消息',
              style: TextStyle(
                color: Colors.white,
                fontSize: 13,
                fontWeight: FontWeight.w500,
              ),
            ),
          ),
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
}
