import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/storage/app_lock_service.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../../theme/tg_theme_reveal.dart';
import 'tg_peer_avatar.dart';

/// 1:1 replica of official Telegram Desktop `274px` slide-out Main Menu Drawer
/// (`window_main_menu.style`: `mainMenuWidth: 274px`, `mainMenuCoverHeight: 134px`),
/// housing inline expandable multi-account switching, Saved Messages, New Group,
/// Broadcast Workbench, Folders, Admin Panel, live Night Mode toggle & Settings.
class TgMainDrawer extends StatefulWidget {
  final AccountManager manager;
  final AppLockService lockService;
  final VoidCallback onClose;
  final VoidCallback onNewGroup;
  final VoidCallback onAddContact;
  final VoidCallback onAddAccount;
  final VoidCallback onOpenBroadcast;
  final VoidCallback onOpenFolders;
  final VoidCallback onOpenAdmin;
  final VoidCallback onOpenSettings;
  final VoidCallback onOpenSavedMessages;

  const TgMainDrawer({
    super.key,
    required this.manager,
    required this.lockService,
    required this.onClose,
    required this.onNewGroup,
    required this.onAddContact,
    required this.onAddAccount,
    required this.onOpenBroadcast,
    required this.onOpenFolders,
    required this.onOpenAdmin,
    required this.onOpenSettings,
    required this.onOpenSavedMessages,
  });

  @override
  State<TgMainDrawer> createState() => _TgMainDrawerState();
}

class _TgMainDrawerState extends State<TgMainDrawer> {
  bool _accountsExpanded = false;

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final active = widget.manager.activeSession;
    if (active == null) return const SizedBox.shrink();
    final isDark = Theme.of(context).brightness == Brightness.dark;

    return Material(
      color: fdb.sidebarBg,
      elevation: 10,
      child: SizedBox(
        width: 274,
        child: Column(
          children: [
            // 134px Cover Header (official `mainMenuCoverHeight: 134px`)
            Container(
              height: 134,
              width: double.infinity,
              color: fdb.drawerCoverBg,
              padding: const EdgeInsets.fromLTRB(18, 16, 12, 12),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Row(
                    children: [
                      TgPeerAvatar(
                        seedId: active.profile.uid,
                        displayName: active.profile.nickname,
                        size: 50,
                      ),
                      const Spacer(),
                      // Brand emerald paper-plane mark
                      ClipRRect(
                        borderRadius: BorderRadius.circular(10),
                        child: Image.asset(
                          BrandConfig.logoAsset,
                          width: 30,
                          height: 30,
                        ),
                      ),
                    ],
                  ),
                  const Spacer(),
                  InkWell(
                    onTap: () =>
                        setState(() => _accountsExpanded = !_accountsExpanded),
                    child: Row(
                      children: [
                        Expanded(
                          child: Column(
                            crossAxisAlignment: CrossAxisAlignment.start,
                            children: [
                              Text(
                                active.profile.nickname,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: const TextStyle(
                                  color: Colors.white,
                                  fontSize: 14.5,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                              Text(
                                '@${active.profile.username}${active.profile.isDemo ? ' · 本地体验' : (active.connected ? ' · 在线' : ' · 重连中')}',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: Colors.white.withValues(alpha: 0.8),
                                  fontSize: 12,
                                ),
                              ),
                            ],
                          ),
                        ),
                        Icon(
                          _accountsExpanded
                              ? Icons.keyboard_arrow_up_rounded
                              : Icons.keyboard_arrow_down_rounded,
                          color: Colors.white,
                          size: 22,
                        ),
                      ],
                    ),
                  ),
                ],
              ),
            ),

            // Expandable Multi-Account Switcher (exact TG Desktop behavior)
            if (_accountsExpanded) ...[
              Container(
                color: fdb.sidebarBg,
                padding: const EdgeInsets.symmetric(vertical: 4),
                child: Column(
                  children: [
                    ...widget.manager.sessions.map((s) {
                      final isCurrent =
                          s.profile.accountId == active.profile.accountId;
                      final unread = s.totalUnread;
                      return InkWell(
                        onTap: () {
                          widget.manager.switchAccount(s.profile.accountId);
                          widget.onClose();
                        },
                        child: Padding(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 16, vertical: 7),
                          child: Row(
                            children: [
                              Stack(
                                clipBehavior: Clip.none,
                                children: [
                                  TgPeerAvatar(
                                    seedId: s.profile.uid,
                                    displayName: s.profile.nickname,
                                    size: 32,
                                  ),
                                  if (isCurrent)
                                    Positioned(
                                      right: -2,
                                      bottom: -2,
                                      child: Container(
                                        width: 14,
                                        height: 14,
                                        decoration: BoxDecoration(
                                          color: const Color(0xFF22C55E),
                                          shape: BoxShape.circle,
                                          border: Border.all(
                                              color: fdb.sidebarBg, width: 2),
                                        ),
                                        child: const Icon(Icons.check,
                                            size: 9, color: Colors.white),
                                      ),
                                    ),
                                ],
                              ),
                              const SizedBox(width: 14),
                              Expanded(
                                child: Text(
                                  s.profile.nickname,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    fontSize: 13.5,
                                    fontWeight: isCurrent
                                        ? FontWeight.w700
                                        : FontWeight.w500,
                                  ),
                                ),
                              ),
                              if (unread > 0)
                                Container(
                                  padding: const EdgeInsets.symmetric(
                                      horizontal: 7, vertical: 2),
                                  decoration: BoxDecoration(
                                    color: fdb.unreadBg,
                                    borderRadius: BorderRadius.circular(10),
                                  ),
                                  child: Text(
                                    unread > 99 ? '99+' : '$unread',
                                    style: const TextStyle(
                                        color: Colors.white,
                                        fontSize: 11,
                                        fontWeight: FontWeight.w700),
                                  ),
                                ),
                            ],
                          ),
                        ),
                      );
                    }),
                    _drawerItem(
                      icon: FdbIconName.addAccount,
                      label: '添加新账号',
                      onTap: () {
                        widget.onClose();
                        widget.onAddAccount();
                      },
                      fdb: fdb,
                    ),
                  ],
                ),
              ),
              Divider(height: 1, color: fdb.dividerColor),
            ],

            // Main TG Menu Items
            Expanded(
              child: ListView(
                padding: const EdgeInsets.symmetric(vertical: 6),
                children: [
                  _drawerItem(
                    icon: FdbIconName.groups,
                    label: '新建私有群组',
                    onTap: () {
                      widget.onClose();
                      widget.onNewGroup();
                    },
                    fdb: fdb,
                  ),
                  _drawerItem(
                    icon: FdbIconName.profile,
                    label: '添加联系人',
                    onTap: () {
                      widget.onClose();
                      widget.onAddContact();
                    },
                    fdb: fdb,
                  ),
                  _drawerItem(
                    icon: FdbIconName.savedMessages,
                    label: '收藏夹（Saved Messages）',
                    onTap: () {
                      widget.onClose();
                      widget.onOpenSavedMessages();
                    },
                    fdb: fdb,
                  ),
                  Divider(height: 12, color: fdb.dividerColor),
                  _drawerItem(
                    icon: FdbIconName.broadcast,
                    label: '快捷群发工作台',
                    onTap: () {
                      widget.onClose();
                      widget.onOpenBroadcast();
                    },
                    fdb: fdb,
                  ),
                  _drawerItem(
                    icon: FdbIconName.settingsFolders,
                    label: '自定义文件夹分组',
                    onTap: () {
                      widget.onClose();
                      widget.onOpenFolders();
                    },
                    fdb: fdb,
                  ),
                  if (active.profile.isAdmin)
                    _drawerItem(
                      icon: FdbIconName.admin,
                      label: '私有管理后台',
                      iconColor: fdb.accent,
                      onTap: () {
                        widget.onClose();
                        widget.onOpenAdmin();
                      },
                      fdb: fdb,
                    ),
                  if (widget.lockService.isEnabled)
                    _drawerItem(
                      icon: FdbIconName.dialogsLockOn,
                      label: '立即锁定工作区',
                      iconColor: Colors.amber.shade700,
                      onTap: () {
                        widget.onClose();
                        widget.lockService.lockNow();
                      },
                      fdb: fdb,
                    ),
                  Divider(height: 12, color: fdb.dividerColor),
                  // Night Mode row with live switch + 380ms circular reveal (1:1 TG Desktop)
                  Builder(
                    builder: (rowCtx) {
                      void toggleNight() {
                        final box = rowCtx.findRenderObject() as RenderBox?;
                        final origin = box != null
                            ? box.localToGlobal(
                                Offset(box.size.width - 36, box.size.height / 2),
                              )
                            : const Offset(220, 420);
                        final nextMode =
                            isDark ? ThemeMode.light : ThemeMode.dark;
                        final reveal = TgCircularRevealScope.maybeOf(context);
                        if (reveal != null) {
                          reveal.triggerThemeReveal(
                            globalOrigin: origin,
                            onSwitchTheme: () =>
                                widget.manager.setThemeMode(nextMode),
                          );
                        } else {
                          widget.manager.setThemeMode(nextMode);
                        }
                      }

                      return InkWell(
                        onTap: toggleNight,
                        child: SizedBox(
                          height: 44,
                          child: Padding(
                            padding: const EdgeInsets.symmetric(horizontal: 18),
                            child: Row(
                              children: [
                                FdbIcon(FdbIconName.nightMode,
                                    size: 20, color: fdb.subtleText),
                                const SizedBox(width: 20),
                                const Expanded(
                                  child: Text(
                                    '夜间模式',
                                    style: TextStyle(
                                        fontSize: 13.5,
                                        fontWeight: FontWeight.w500),
                                  ),
                                ),
                                Transform.scale(
                                  scale: 0.78,
                                  child: Switch(
                                    value: isDark,
                                    onChanged: (_) => toggleNight(),
                                  ),
                                ),
                              ],
                            ),
                          ),
                        ),
                      );
                    },
                  ),
                  _drawerItem(
                    icon: FdbIconName.settings,
                    label: '设置中心与在线更新',
                    onTap: () {
                      widget.onClose();
                      widget.onOpenSettings();
                    },
                    fdb: fdb,
                  ),
                ],
              ),
            ),

            // Footer version info matching Telegram Desktop bottom label
            Padding(
              padding: const EdgeInsets.fromLTRB(18, 8, 18, 14),
              child: Align(
                alignment: Alignment.centerLeft,
                child: Text(
                  '${BrandConfig.appName} 桌面端 · v${BrandConfig.versionName}',
                  style: TextStyle(fontSize: 12, color: fdb.subtleText),
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _drawerItem({
    required FdbIconName icon,
    required String label,
    required VoidCallback onTap,
    required FaDianBaoColors fdb,
    Color? iconColor,
  }) {
    return InkWell(
      onTap: onTap,
      child: SizedBox(
        height: 44,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 18),
          child: Row(
            children: [
              FdbIcon(icon, size: 20, color: iconColor ?? fdb.subtleText),
              const SizedBox(width: 20),
              Expanded(
                child: Text(
                  label,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: const TextStyle(
                    fontSize: 13.5,
                    fontWeight: FontWeight.w500,
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
