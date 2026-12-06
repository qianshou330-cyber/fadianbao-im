import 'dart:io';

import 'package:flutter/material.dart';
import 'package:intl/intl.dart';
import 'package:url_launcher/url_launcher.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../updater/update_service.dart';
import 'image_lightbox.dart';

/// Right-hand 320px collapsible Telegram-style Info & 5-Tab Shared Media Drawer
/// (Photos / Files / Voice / Links / Recalled Retention).
/// Works both embedded on desktop and pushed as a full screen on mobile.
class InfoMediaDrawer extends StatefulWidget {
  final AccountManager manager;
  final ChatConversation conversation;
  final VoidCallback? onClose;
  final ValueChanged<ChatMessage>? onJumpToMessage;

  const InfoMediaDrawer({
    super.key,
    required this.manager,
    required this.conversation,
    this.onClose,
    this.onJumpToMessage,
  });

  @override
  State<InfoMediaDrawer> createState() => _InfoMediaDrawerState();
}

class _InfoMediaDrawerState extends State<InfoMediaDrawer>
    with SingleTickerProviderStateMixin {
  late final TabController _tabCtrl;
  static final _urlRegex = RegExp(r'https?://[^\s]+', caseSensitive: false);

  static const _tabs = [
    ('photos', '图片', FdbIconName.infoMediaPhoto),
    ('files', '文件', FdbIconName.infoMediaFile),
    ('voice', '语音', FdbIconName.infoMediaVoice),
    ('links', '链接', FdbIconName.infoMediaLink),
    ('recalled', '留存', FdbIconName.shield),
  ];

  @override
  void initState() {
    super.initState();
    _tabCtrl = TabController(length: _tabs.length, vsync: this);
  }

  @override
  void dispose() {
    _tabCtrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final conv = widget.conversation;
    final folders = widget.manager.activeSession?.folders ?? const [];

    return Container(
      color: fdb.sidebarBg,
      child: Column(
        children: [
          // Header
          Container(
            height: 62,
            padding: const EdgeInsets.symmetric(horizontal: 14),
            decoration: BoxDecoration(
              border: Border(bottom: BorderSide(color: fdb.dividerColor)),
            ),
            child: Row(
              children: [
                const FdbIcon(FdbIconName.info,
                    size: 20, color: BrandConfig.primaryColor),
                const SizedBox(width: 8),
                Text(
                  conv.isGroup ? '群组资料与媒体' : '会话资料与媒体',
                  style: const TextStyle(
                      fontSize: 15, fontWeight: FontWeight.w700),
                ),
                const Spacer(),
                if (widget.onClose != null)
                  IconButton(
                    tooltip: '关闭资料面板',
                    icon: const FdbIcon(FdbIconName.infoClose, size: 18),
                    onPressed: widget.onClose,
                  ),
              ],
            ),
          ),

          // Profile summary + quick toggles
          Padding(
            padding: const EdgeInsets.all(14),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Row(
                  children: [
                    CircleAvatar(
                      radius: 26,
                      backgroundColor: conv.isSavedMessages
                          ? BrandConfig.primaryColor
                          : (conv.isGroup
                              ? const Color(0xFF0EA5E9).withValues(alpha: 0.16)
                              : BrandConfig.primaryColor
                                  .withValues(alpha: 0.15)),
                      child: FdbIcon(
                        conv.isSavedMessages
                            ? FdbIconName.savedMessages
                            : (conv.isGroup
                                ? FdbIconName.groups
                                : FdbIconName.profile),
                        size: 24,
                        color: conv.isSavedMessages
                            ? Colors.white
                            : (conv.isGroup
                                ? const Color(0xFF0284C7)
                                : BrandConfig.primaryColor),
                      ),
                    ),
                    const SizedBox(width: 12),
                    Expanded(
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            conv.title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: const TextStyle(
                                fontSize: 15.5, fontWeight: FontWeight.w700),
                          ),
                          const SizedBox(height: 2),
                          Text(
                            conv.subtitle.isNotEmpty
                                ? conv.subtitle
                                : (conv.isGroup
                                    ? '${conv.memberCount} 位群成员'
                                    : '私有端直连会话'),
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style:
                                TextStyle(fontSize: 12, color: fdb.subtleText),
                          ),
                        ],
                      ),
                    ),
                  ],
                ),
                const SizedBox(height: 12),
                // Quick controls row
                Row(
                  children: [
                    Expanded(
                      child: _quickActionTile(
                        icon: conv.isMuted
                            ? FdbIconName.unmute
                            : FdbIconName.mute,
                        label: conv.isMuted ? '已静音' : '静音',
                        active: conv.isMuted,
                        onTap: () =>
                            widget.manager.toggleMuteConversation(conv),
                      ),
                    ),
                    const SizedBox(width: 6),
                    Expanded(
                      child: _quickActionTile(
                        icon:
                            conv.isPinned ? FdbIconName.unpin : FdbIconName.pin,
                        label: conv.isPinned ? '已置顶' : '置顶',
                        active: conv.isPinned,
                        onTap: () =>
                            widget.manager.togglePinConversation(conv),
                      ),
                    ),
                    if (!conv.isSavedMessages) ...[
                      const SizedBox(width: 6),
                      Expanded(
                        child: _quickActionTile(
                          icon: conv.isArchived
                              ? FdbIconName.archiveOpen
                              : FdbIconName.archive,
                          label: conv.isArchived ? '取消归档' : '归档',
                          active: conv.isArchived,
                          onTap: () =>
                              widget.manager.toggleArchiveConversation(conv),
                        ),
                      ),
                    ],
                  ],
                ),
                if (folders.isNotEmpty) ...[
                  const SizedBox(height: 10),
                  Text('所属分组标签',
                      style: TextStyle(
                          fontSize: 11.5,
                          fontWeight: FontWeight.w600,
                          color: fdb.subtleText)),
                  const SizedBox(height: 6),
                  Wrap(
                    spacing: 6,
                    runSpacing: 4,
                    children: folders.map((f) {
                      final inFolder = f.channelKeys.contains(conv.channelKey);
                      return FilterChip(
                        visualDensity: VisualDensity.compact,
                        selected: inFolder,
                        label: Text(f.name, style: const TextStyle(fontSize: 11.5)),
                        onSelected: (_) =>
                            widget.manager.toggleConversationInFolder(f, conv),
                      );
                    }).toList(),
                  ),
                ],
              ],
            ),
          ),

          Divider(height: 1, color: fdb.dividerColor),

          // 5-Tab Shared Media Bar
          TabBar(
            controller: _tabCtrl,
            isScrollable: false,
            labelPadding: EdgeInsets.zero,
            indicatorColor: BrandConfig.primaryColor,
            labelColor: BrandConfig.primaryColor,
            unselectedLabelColor: fdb.subtleText,
            labelStyle:
                const TextStyle(fontSize: 11.5, fontWeight: FontWeight.w700),
            tabs: _tabs
                .map((t) => Tab(
                      height: 44,
                      child: Column(
                        mainAxisAlignment: MainAxisAlignment.center,
                        children: [
                          FdbIcon(t.$3, size: 15),
                          const SizedBox(height: 2),
                          Text(t.$2),
                        ],
                      ),
                    ))
                .toList(),
          ),
          Divider(height: 1, color: fdb.dividerColor),

          Expanded(
            child: TabBarView(
              controller: _tabCtrl,
              children: _tabs
                  .map((t) => _buildMediaTab(conv, t.$1, fdb))
                  .toList(),
            ),
          ),
        ],
      ),
    );
  }

  Widget _quickActionTile({
    required FdbIconName icon,
    required String label,
    required bool active,
    required VoidCallback onTap,
  }) {
    final color = active ? BrandConfig.primaryColor : context.fdbColors.subtleText;
    return InkWell(
      borderRadius: BorderRadius.circular(10),
      onTap: onTap,
      child: Container(
        padding: const EdgeInsets.symmetric(vertical: 8),
        decoration: BoxDecoration(
          borderRadius: BorderRadius.circular(10),
          color: active
              ? BrandConfig.primaryColor.withValues(alpha: 0.12)
              : context.fdbColors.dividerColor.withValues(alpha: 0.32),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            FdbIcon(icon, size: 17, color: color),
            const SizedBox(height: 3),
            Text(
              label,
              style: TextStyle(
                fontSize: 11,
                fontWeight: FontWeight.w600,
                color: color,
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _buildMediaTab(
      ChatConversation conv, String category, FaDianBaoColors fdb) {
    final items = widget.manager.sharedMediaCached(conv, category);
    if (items.isEmpty) {
      return Center(
        child: Text(
          '暂无共享记录',
          style: TextStyle(fontSize: 12.5, color: fdb.subtleText),
        ),
      );
    }

    if (category == 'photos') {
      return GridView.builder(
        padding: const EdgeInsets.all(10),
        gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
          crossAxisCount: 3,
          crossAxisSpacing: 6,
          mainAxisSpacing: 6,
        ),
        itemCount: items.length,
        itemBuilder: (ctx, i) {
          final m = items[i];
          return InkWell(
            onTap: () => ImageLightboxDialog.show(
              context,
              localPath: m.localPath,
              imageUrl: m.mediaUrl,
              title: m.fileName.isNotEmpty ? m.fileName : '图片预览',
              caption: m.text,
            ),
            child: ClipRRect(
              borderRadius: BorderRadius.circular(8),
              child: m.localPath.isNotEmpty && File(m.localPath).existsSync()
                  ? Image.file(File(m.localPath), fit: BoxFit.cover)
                  : (m.mediaUrl.isNotEmpty
                      ? Image.network(m.mediaUrl, fit: BoxFit.cover)
                      : Container(
                          color:
                              BrandConfig.primaryColor.withValues(alpha: 0.12),
                          child: const Center(
                            child: FdbIcon(FdbIconName.infoMediaPhoto,
                                size: 22, color: BrandConfig.primaryColor),
                          ),
                        )),
            ),
          );
        },
      );
    }

    final fmt = DateFormat('MM-dd HH:mm');
    return ListView.separated(
      padding: const EdgeInsets.symmetric(vertical: 6),
      itemCount: items.length,
      separatorBuilder: (_, __) => Divider(height: 1, color: fdb.dividerColor),
      itemBuilder: (ctx, i) {
        final m = items[i];
        if (category == 'links') {
          final match = _urlRegex.firstMatch(m.text);
          final url = match?.group(0) ?? m.text;
          return ListTile(
            dense: true,
            leading: const FdbIcon(FdbIconName.infoMediaLink,
                size: 18, color: BrandConfig.primaryColor),
            title: Text(
              url,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: const TextStyle(
                color: BrandConfig.primaryColor,
                decoration: TextDecoration.underline,
                fontSize: 12.5,
              ),
            ),
            subtitle: Text('${m.fromName} · ${fmt.format(m.createdAt)}',
                style: const TextStyle(fontSize: 11)),
            onTap: () {
              final uri = Uri.tryParse(url);
              if (uri != null) {
                launchUrl(uri, mode: LaunchMode.externalApplication);
              }
            },
          );
        }

        if (category == 'files') {
          final kb = (m.fileSize / 1024).toStringAsFixed(1);
          return ListTile(
            dense: true,
            leading: const FdbIcon(FdbIconName.file,
                size: 19, color: BrandConfig.primaryColor),
            title: Text(
              m.fileName.isNotEmpty ? m.fileName : '附件文件',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: const TextStyle(fontSize: 13),
            ),
            subtitle: Text('$kb KB · ${fmt.format(m.createdAt)}',
                style: const TextStyle(fontSize: 11)),
            onTap: m.localPath.isNotEmpty
                ? () => UpdateService.openLocalFile(m.localPath)
                : null,
          );
        }

        if (category == 'voice') {
          final sec = (m.durationMs / 1000).ceil().clamp(1, 300);
          return ListTile(
            dense: true,
            leading: const FdbIcon(FdbIconName.infoMediaVoice,
                size: 19, color: BrandConfig.primaryColor),
            title: Text('语音消息 ${sec}s', style: const TextStyle(fontSize: 13)),
            subtitle: Text('${m.fromName} · ${fmt.format(m.createdAt)}',
                style: const TextStyle(fontSize: 11)),
            onTap: () => widget.onJumpToMessage?.call(m),
          );
        }

        // Recalled retention tab
        return ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.shield,
              size: 18, color: fdb.recalledBannerBorder),
          title: Text(
            m.isRedacted ? '[策略隐藏原文]' : m.text,
            maxLines: 2,
            overflow: TextOverflow.ellipsis,
            style: const TextStyle(fontSize: 12.5),
          ),
          subtitle: Text(
            '${m.fromName} · ${fmt.format(m.createdAt)}',
            style: const TextStyle(fontSize: 11),
          ),
          onTap: () => widget.onJumpToMessage?.call(m),
        );
      },
    );
  }
}
