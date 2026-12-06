import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

/// Telegram / Slack style Ctrl+K Quick Switcher for jumping rapidly to any
/// conversation, archived chat, Saved Messages, or matched local message.
class QuickSwitcherDialog extends StatefulWidget {
  final AccountManager manager;
  final ValueChanged<ChatConversation> onSelectConversation;

  const QuickSwitcherDialog({
    super.key,
    required this.manager,
    required this.onSelectConversation,
  });

  static Future<void> show(
    BuildContext context, {
    required AccountManager manager,
    required ValueChanged<ChatConversation> onSelectConversation,
  }) {
    return showDialog<void>(
      context: context,
      builder: (_) => QuickSwitcherDialog(
        manager: manager,
        onSelectConversation: onSelectConversation,
      ),
    );
  }

  @override
  State<QuickSwitcherDialog> createState() => _QuickSwitcherDialogState();
}

class _QuickSwitcherDialogState extends State<QuickSwitcherDialog> {
  final _queryCtrl = TextEditingController();
  int _selectedIdx = 0;
  List<ChatMessage> _matchedMessages = [];
  Map<String, dynamic>? _resolvedPublicGroup;

  @override
  void dispose() {
    _queryCtrl.dispose();
    super.dispose();
  }

  Future<void> _onQueryChanged(String q) async {
    setState(() => _selectedIdx = 0);
    final trimmed = q.trim();
    if (trimmed.length >= 2) {
      final hits = await widget.manager.searchAllMessages(trimmed);
      Map<String, dynamic>? pubGroup;
      if (trimmed.startsWith('@') && trimmed.length >= 5) {
        pubGroup = await widget.manager.resolvePublicGroup(trimmed);
      }
      if (mounted) {
        setState(() {
          _matchedMessages = hits.take(6).toList();
          _resolvedPublicGroup = pubGroup;
        });
      }
    } else if (_matchedMessages.isNotEmpty || _resolvedPublicGroup != null) {
      setState(() {
        _matchedMessages = [];
        _resolvedPublicGroup = null;
      });
    }
  }

  List<ChatConversation> _filteredConvs() {
    final s = widget.manager.activeSession;
    if (s == null) return const [];
    final q = _queryCtrl.text.trim().toLowerCase();
    if (q.isEmpty) return s.conversations;
    return s.conversations
        .where((c) =>
            c.title.toLowerCase().contains(q) ||
            c.subtitle.toLowerCase().contains(q) ||
            c.lastMessage.toLowerCase().contains(q))
        .toList();
  }

  void _openConversation(ChatConversation conv) {
    Navigator.pop(context);
    widget.onSelectConversation(conv);
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final convs = _filteredConvs();

    return Dialog(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 520, maxHeight: 540),
        child: Focus(
          onKeyEvent: (_, event) {
            if (event is KeyDownEvent) {
              if (event.logicalKey == LogicalKeyboardKey.arrowDown &&
                  convs.isNotEmpty) {
                setState(() => _selectedIdx = (_selectedIdx + 1) % convs.length);
                return KeyEventResult.handled;
              }
              if (event.logicalKey == LogicalKeyboardKey.arrowUp &&
                  convs.isNotEmpty) {
                setState(() => _selectedIdx =
                    (_selectedIdx - 1 + convs.length) % convs.length);
                return KeyEventResult.handled;
              }
              if (event.logicalKey == LogicalKeyboardKey.enter &&
                  convs.isNotEmpty) {
                _openConversation(convs[_selectedIdx.clamp(0, convs.length - 1)]);
                return KeyEventResult.handled;
              }
            }
            return KeyEventResult.ignored;
          },
          child: Padding(
            padding: const EdgeInsets.all(16),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                TextField(
                  controller: _queryCtrl,
                  autofocus: true,
                  decoration: const InputDecoration(
                    hintText: '快速跳转会话、收藏夹或搜索历史消息 (↑/↓ 选择, Enter 进入)...',
                    prefixIcon: Padding(
                      padding: EdgeInsets.all(12),
                      child: FdbIcon(FdbIconName.search, size: 18),
                    ),
                  ),
                  onChanged: _onQueryChanged,
                ),
                const SizedBox(height: 10),
                Expanded(
                  child: ListView(
                    children: [
                      if (_resolvedPublicGroup != null) ...[
                        Padding(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 6, vertical: 4),
                          child: Text(
                            '公开群组 (@短链直达)',
                            style: TextStyle(
                              fontSize: 11.5,
                              fontWeight: FontWeight.w700,
                              color: fdb.accent,
                            ),
                          ),
                        ),
                        ListTile(
                          dense: true,
                          leading: CircleAvatar(
                            radius: 17,
                            backgroundColor:
                                BrandConfig.primaryColor.withValues(alpha: 0.16),
                            child: const FdbIcon(
                              FdbIconName.groups,
                              size: 16,
                              color: BrandConfig.primaryColor,
                            ),
                          ),
                          title: Text(
                            (_resolvedPublicGroup!['name'] ?? '公开群组')
                                .toString(),
                            style: const TextStyle(fontWeight: FontWeight.w700),
                          ),
                          subtitle: Text(
                            '@${_resolvedPublicGroup!['public_username'] ?? ''} · 成员 ${_resolvedPublicGroup!['member_count'] ?? 1}',
                          ),
                          onTap: () {
                            final gid =
                                (_resolvedPublicGroup!['group_id'] ?? '')
                                    .toString();
                            if (gid.isEmpty) return;
                            _openConversation(ChatConversation(
                              channelId: gid,
                              channelType: ChannelTypes.group,
                              title: (_resolvedPublicGroup!['name'] ?? '公开群组')
                                  .toString(),
                              subtitle:
                                  '@${_resolvedPublicGroup!['public_username'] ?? ''}',
                              lastMessageAt: DateTime.now(),
                            ));
                          },
                        ),
                      ],
                      if (convs.isNotEmpty) ...[
                        Padding(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 6, vertical: 4),
                          child: Text(
                            '会话列表 (${convs.length})',
                            style: TextStyle(
                              fontSize: 11.5,
                              fontWeight: FontWeight.w700,
                              color: fdb.subtleText,
                            ),
                          ),
                        ),
                        ...List.generate(convs.length, (i) {
                          final c = convs[i];
                          final active = i == _selectedIdx;
                          return Container(
                            decoration: BoxDecoration(
                              color: active
                                  ? BrandConfig.primaryColor
                                      .withValues(alpha: 0.12)
                                  : Colors.transparent,
                              borderRadius: BorderRadius.circular(10),
                            ),
                            child: ListTile(
                              dense: true,
                              leading: CircleAvatar(
                                radius: 17,
                                backgroundColor: c.isSavedMessages
                                    ? BrandConfig.primaryColor
                                    : BrandConfig.primaryColor
                                        .withValues(alpha: 0.14),
                                child: FdbIcon(
                                  c.isSavedMessages
                                      ? FdbIconName.savedMessages
                                      : (c.isGroup
                                          ? FdbIconName.groups
                                          : FdbIconName.profile),
                                  size: 16,
                                  color: c.isSavedMessages
                                      ? Colors.white
                                      : BrandConfig.primaryColor,
                                ),
                              ),
                              title: Row(
                                children: [
                                  Expanded(
                                    child: Text(c.title,
                                        overflow: TextOverflow.ellipsis,
                                        style: const TextStyle(
                                            fontWeight: FontWeight.w600)),
                                  ),
                                  if (c.isArchived)
                                    Container(
                                      padding: const EdgeInsets.symmetric(
                                          horizontal: 6, vertical: 1),
                                      decoration: BoxDecoration(
                                        color: fdb.dividerColor,
                                        borderRadius: BorderRadius.circular(6),
                                      ),
                                      child: const Text('已归档',
                                          style: TextStyle(fontSize: 10)),
                                    ),
                                ],
                              ),
                              subtitle: Text(
                                c.hasDraft
                                    ? '[草稿] ${c.draftText}'
                                    : c.lastMessage,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                              ),
                              onTap: () => _openConversation(c),
                            ),
                          );
                        }),
                      ],
                      if (_matchedMessages.isNotEmpty) ...[
                        const Divider(height: 20),
                        Padding(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 6, vertical: 4),
                          child: Text(
                            '匹配的历史消息 (${_matchedMessages.length})',
                            style: TextStyle(
                              fontSize: 11.5,
                              fontWeight: FontWeight.w700,
                              color: fdb.subtleText,
                            ),
                          ),
                        ),
                        ..._matchedMessages.map((m) {
                          final conv = widget.manager.activeSession
                              ?.conversations
                              .where((c) =>
                                  c.channelId == m.channelId &&
                                  c.channelType == m.channelType)
                              .firstOrNull;
                          return ListTile(
                            dense: true,
                            leading: const FdbIcon(FdbIconName.search,
                                size: 16, color: BrandConfig.primaryColor),
                            title: Text(
                              m.previewText,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                            ),
                            subtitle: Text(
                              '${conv?.title ?? m.channelId} · ${m.fromName}',
                              style: const TextStyle(fontSize: 11.5),
                            ),
                            onTap: conv != null
                                ? () => _openConversation(conv)
                                : null,
                          );
                        }),
                      ],
                      if (convs.isEmpty && _matchedMessages.isEmpty)
                        Padding(
                          padding: const EdgeInsets.all(28),
                          child: Center(
                            child: Text(
                              '未找到匹配的会话或消息',
                              style: TextStyle(color: fdb.subtleText),
                            ),
                          ),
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
}
