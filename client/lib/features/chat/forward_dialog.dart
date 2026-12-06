import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

class ForwardDialogResult {
  final List<ChatConversation> targets;
  final bool hideSender;
  final bool mergeCard;

  const ForwardDialogResult({
    required this.targets,
    required this.hideSender,
    required this.mergeCard,
  });
}

/// Telegram + WeCom hybrid forward dialog supporting BOTH per-message forward
/// (with optional Hide Sender) AND merged chat-record card forwarding.
class ForwardDialog extends StatefulWidget {
  final List<ChatConversation> conversations;
  final int messageCount;

  const ForwardDialog({
    super.key,
    required this.conversations,
    required this.messageCount,
  });

  static Future<ForwardDialogResult?> show(
    BuildContext context, {
    required List<ChatConversation> conversations,
    required int messageCount,
  }) {
    return showDialog<ForwardDialogResult>(
      context: context,
      builder: (_) => ForwardDialog(
        conversations: conversations,
        messageCount: messageCount,
      ),
    );
  }

  @override
  State<ForwardDialog> createState() => _ForwardDialogState();
}

class _ForwardDialogState extends State<ForwardDialog> {
  final _searchCtrl = TextEditingController();
  final Set<String> _selectedKeys = {};
  bool _hideSender = false;
  bool _mergeCard = false;

  @override
  void initState() {
    super.initState();
    _mergeCard = widget.messageCount > 1;
  }

  @override
  void dispose() {
    _searchCtrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final q = _searchCtrl.text.trim().toLowerCase();
    final filtered = widget.conversations
        .where((c) => q.isEmpty || c.title.toLowerCase().contains(q))
        .toList();

    return Dialog(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 460, maxHeight: 590),
        child: Padding(
          padding: const EdgeInsets.all(18),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  const FdbIcon(FdbIconName.forward,
                      size: 20, color: BrandConfig.primaryColor),
                  const SizedBox(width: 8),
                  Text(
                    '转发 ${widget.messageCount} 条消息',
                    style: const TextStyle(
                        fontSize: 17, fontWeight: FontWeight.w700),
                  ),
                  const Spacer(),
                  IconButton(
                    icon: const FdbIcon(FdbIconName.infoClose, size: 18),
                    onPressed: () => Navigator.pop(context),
                  ),
                ],
              ),
              const SizedBox(height: 8),
              // Forward mode segmented control
              SizedBox(
                width: double.infinity,
                child: SegmentedButton<bool>(
                  segments: const [
                    ButtonSegment(value: false, label: Text('逐条转发')),
                    ButtonSegment(value: true, label: Text('合并为聊天记录卡片')),
                  ],
                  selected: {_mergeCard},
                  onSelectionChanged: (s) =>
                      setState(() => _mergeCard = s.first),
                ),
              ),
              SwitchListTile(
                dense: true,
                contentPadding: EdgeInsets.zero,
                title: const Text('隐藏原发送者姓名'),
                subtitle: Text(
                  _mergeCard
                      ? '卡片内发送者将显示为「匿名成员」'
                      : '作为纯内容发出，不附带「转发自」来源标签',
                  style: const TextStyle(fontSize: 12),
                ),
                value: _hideSender,
                onChanged: (v) => setState(() => _hideSender = v),
              ),
              const SizedBox(height: 6),
              TextField(
                controller: _searchCtrl,
                decoration: const InputDecoration(
                  hintText: '搜索联系人、群聊或收藏夹...',
                  prefixIcon: Padding(
                    padding: EdgeInsets.all(11),
                    child: FdbIcon(FdbIconName.search, size: 17),
                  ),
                  isDense: true,
                ),
                onChanged: (_) => setState(() {}),
              ),
              const SizedBox(height: 8),
              Expanded(
                child: ListView.builder(
                  itemCount: filtered.length,
                  itemBuilder: (ctx, i) {
                    final c = filtered[i];
                    final checked = _selectedKeys.contains(c.channelKey);
                    return CheckboxListTile(
                      dense: true,
                      value: checked,
                      secondary: CircleAvatar(
                        radius: 16,
                        backgroundColor: c.isSavedMessages
                            ? BrandConfig.primaryColor
                            : BrandConfig.primaryColor.withValues(alpha: 0.14),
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
                      title: Text(c.title, overflow: TextOverflow.ellipsis),
                      subtitle: Text(c.isSavedMessages
                          ? '保存到个人云端收藏夹'
                          : (c.isGroup ? '私有群聊' : '私聊')),
                      onChanged: (v) {
                        setState(() {
                          if (v == true) {
                            _selectedKeys.add(c.channelKey);
                          } else {
                            _selectedKeys.remove(c.channelKey);
                          }
                        });
                      },
                    );
                  },
                ),
              ),
              const SizedBox(height: 10),
              Row(
                children: [
                  Text('已选 ${_selectedKeys.length} 个会话',
                      style: TextStyle(
                          fontSize: 12.5, color: context.fdbColors.subtleText)),
                  const Spacer(),
                  TextButton(
                    onPressed: () => Navigator.pop(context),
                    child: const Text('取消'),
                  ),
                  const SizedBox(width: 8),
                  FilledButton.icon(
                    onPressed: _selectedKeys.isEmpty
                        ? null
                        : () {
                            final targets = widget.conversations
                                .where((c) =>
                                    _selectedKeys.contains(c.channelKey))
                                .toList();
                            Navigator.pop(
                              context,
                              ForwardDialogResult(
                                targets: targets,
                                hideSender: _hideSender,
                                mergeCard: _mergeCard,
                              ),
                            );
                          },
                    icon: const FdbIcon(FdbIconName.send,
                        size: 16, color: Colors.white),
                    label: const Text('立即转发'),
                  ),
                ],
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// Detail modal opened when tapping a Merged Forward Chat-Record Card bubble.
class MergedForwardDetailDialog extends StatelessWidget {
  final String title;
  final List<MergedForwardRecord> records;

  const MergedForwardDetailDialog({
    super.key,
    required this.title,
    required this.records,
  });

  static Future<void> show(
    BuildContext context, {
    required String title,
    required List<MergedForwardRecord> records,
  }) {
    return showDialog<void>(
      context: context,
      builder: (_) =>
          MergedForwardDetailDialog(title: title, records: records),
    );
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    return Dialog(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 480, maxHeight: 560),
        child: Padding(
          padding: const EdgeInsets.all(18),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  const FdbIcon(FdbIconName.forward,
                      size: 20, color: BrandConfig.primaryColor),
                  const SizedBox(width: 8),
                  Expanded(
                    child: Text(
                      title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: const TextStyle(
                          fontSize: 16, fontWeight: FontWeight.w700),
                    ),
                  ),
                  IconButton(
                    icon: const FdbIcon(FdbIconName.infoClose, size: 18),
                    onPressed: () => Navigator.pop(context),
                  ),
                ],
              ),
              const Divider(),
              Expanded(
                child: ListView.separated(
                  itemCount: records.length,
                  separatorBuilder: (_, __) =>
                      Divider(height: 16, color: fdb.dividerColor),
                  itemBuilder: (ctx, i) {
                    final r = records[i];
                    return Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text(
                          r.fromName.isNotEmpty ? r.fromName : '匿名成员',
                          style: const TextStyle(
                            fontSize: 12,
                            fontWeight: FontWeight.w700,
                            color: BrandConfig.primaryColor,
                          ),
                        ),
                        const SizedBox(height: 4),
                        SelectableText(
                          r.text,
                          style: const TextStyle(fontSize: 14, height: 1.4),
                        ),
                      ],
                    );
                  },
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
