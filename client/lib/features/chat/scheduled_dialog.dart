import 'package:flutter/material.dart';
import 'package:intl/intl.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

/// Picker dialog for scheduling a message to be delivered later by the server
/// (or local timer in demo mode).
class ScheduleTimeDialog extends StatefulWidget {
  final String messagePreview;

  const ScheduleTimeDialog({super.key, required this.messagePreview});

  static Future<DateTime?> show(
    BuildContext context, {
    required String messagePreview,
  }) {
    return showDialog<DateTime>(
      context: context,
      builder: (_) => ScheduleTimeDialog(messagePreview: messagePreview),
    );
  }

  @override
  State<ScheduleTimeDialog> createState() => _ScheduleTimeDialogState();
}

class _ScheduleTimeDialogState extends State<ScheduleTimeDialog> {
  late DateTime _selectedTime;

  @override
  void initState() {
    super.initState();
    _selectedTime = DateTime.now().add(const Duration(minutes: 10));
  }

  Future<void> _pickCustomDateTime() async {
    final now = DateTime.now();
    final date = await showDatePicker(
      context: context,
      initialDate: _selectedTime.isAfter(now) ? _selectedTime : now,
      firstDate: now,
      lastDate: now.add(const Duration(days: 365)),
    );
    if (date == null || !mounted) return;
    final time = await showTimePicker(
      context: context,
      initialTime: TimeOfDay.fromDateTime(_selectedTime),
    );
    if (time == null || !mounted) return;
    setState(() {
      _selectedTime = DateTime(
        date.year,
        date.month,
        date.day,
        time.hour,
        time.minute,
      );
    });
  }

  @override
  Widget build(BuildContext context) {
    final fmt = DateFormat('yyyy-MM-dd HH:mm');
    final now = DateTime.now();
    final tomorrow9am = DateTime(now.year, now.month, now.day + 1, 9, 0);

    return AlertDialog(
      title: const Row(
        children: [
          FdbIcon(FdbIconName.inputSchedule,
              size: 20, color: BrandConfig.primaryColor),
          SizedBox(width: 8),
          Text('定时发送消息', style: TextStyle(fontWeight: FontWeight.w700)),
        ],
      ),
      content: SizedBox(
        width: 400,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Container(
              width: double.infinity,
              padding: const EdgeInsets.all(10),
              decoration: BoxDecoration(
                color: BrandConfig.primaryColor.withValues(alpha: 0.08),
                borderRadius: BorderRadius.circular(10),
              ),
              child: Text(
                widget.messagePreview,
                maxLines: 3,
                overflow: TextOverflow.ellipsis,
                style: const TextStyle(fontSize: 13),
              ),
            ),
            const SizedBox(height: 12),
            const Text('快捷预设时间：',
                style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w600)),
            const SizedBox(height: 8),
            Wrap(
              spacing: 8,
              runSpacing: 8,
              children: [
                ActionChip(
                  label: const Text('10 秒后（体验测试）'),
                  onPressed: () => setState(() => _selectedTime =
                      DateTime.now().add(const Duration(seconds: 10))),
                ),
                ActionChip(
                  label: const Text('10 分钟后'),
                  onPressed: () => setState(() => _selectedTime =
                      DateTime.now().add(const Duration(minutes: 10))),
                ),
                ActionChip(
                  label: const Text('1 小时后'),
                  onPressed: () => setState(() => _selectedTime =
                      DateTime.now().add(const Duration(hours: 1))),
                ),
                ActionChip(
                  label: const Text('明天 09:00'),
                  onPressed: () => setState(() => _selectedTime = tomorrow9am),
                ),
                ActionChip(
                  avatar: const Icon(Icons.calendar_today, size: 14),
                  label: const Text('自定义日期时间'),
                  onPressed: _pickCustomDateTime,
                ),
              ],
            ),
            const SizedBox(height: 14),
            Row(
              children: [
                const Text('计划发送时间：',
                    style: TextStyle(fontWeight: FontWeight.w600)),
                Text(
                  fmt.format(_selectedTime),
                  style: const TextStyle(
                    fontWeight: FontWeight.w700,
                    color: BrandConfig.primaryColor,
                  ),
                ),
              ],
            ),
            const SizedBox(height: 4),
            Text(
              '连接私有服务端时由 Go 后台定时调度，客户端关闭也会准时送达。',
              style: TextStyle(
                fontSize: 11.5,
                color: context.fdbColors.subtleText,
              ),
            ),
          ],
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('取消'),
        ),
        FilledButton(
          onPressed: () => Navigator.pop(context, _selectedTime),
          child: const Text('加入定时队列'),
        ),
      ],
    );
  }
}

/// Queue manager dialog showing pending scheduled messages for a conversation.
class ScheduledQueueDialog extends StatelessWidget {
  final AccountManager manager;
  final ChatConversation conversation;

  const ScheduledQueueDialog({
    super.key,
    required this.manager,
    required this.conversation,
  });

  static Future<void> show(
    BuildContext context, {
    required AccountManager manager,
    required ChatConversation conversation,
  }) {
    return showDialog<void>(
      context: context,
      builder: (_) => ScheduledQueueDialog(
        manager: manager,
        conversation: conversation,
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final fmt = DateFormat('MM-dd HH:mm:ss');
    return AnimatedBuilder(
      animation: manager,
      builder: (context, _) {
        final items = manager.pendingScheduledFor(conversation);
        return Dialog(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 460, maxHeight: 500),
            child: Padding(
              padding: const EdgeInsets.all(18),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Row(
                    children: [
                      const FdbIcon(FdbIconName.inputSchedule,
                          size: 20, color: BrandConfig.primaryColor),
                      const SizedBox(width: 8),
                      Text(
                        '待发定时消息 (${items.length})',
                        style: const TextStyle(
                            fontSize: 16, fontWeight: FontWeight.w700),
                      ),
                      const Spacer(),
                      IconButton(
                        icon: const FdbIcon(FdbIconName.infoClose, size: 18),
                        onPressed: () => Navigator.pop(context),
                      ),
                    ],
                  ),
                  const Divider(),
                  Expanded(
                    child: items.isEmpty
                        ? Center(
                            child: Text(
                              '当前会话没有待发送的定时消息',
                              style: TextStyle(
                                  color: context.fdbColors.subtleText),
                            ),
                          )
                        : ListView.separated(
                            itemCount: items.length,
                            separatorBuilder: (_, __) => const Divider(),
                            itemBuilder: (ctx, i) {
                              final sm = items[i];
                              return ListTile(
                                dense: true,
                                contentPadding: EdgeInsets.zero,
                                title: Text(sm.text,
                                    maxLines: 2,
                                    overflow: TextOverflow.ellipsis),
                                subtitle: Text(
                                  '将于 ${fmt.format(sm.sendAt)} 自动发送',
                                  style: const TextStyle(
                                      fontSize: 12,
                                      color: BrandConfig.primaryColor),
                                ),
                                trailing: Row(
                                  mainAxisSize: MainAxisSize.min,
                                  children: [
                                    IconButton(
                                      tooltip: '立即发送',
                                      icon: const FdbIcon(FdbIconName.send,
                                          size: 18,
                                          color: BrandConfig.primaryColor),
                                      onPressed: () =>
                                          manager.sendScheduledNow(sm),
                                    ),
                                    IconButton(
                                      tooltip: '取消定时',
                                      icon: const FdbIcon(FdbIconName.delete,
                                          size: 18, color: Colors.redAccent),
                                      onPressed: () =>
                                          manager.cancelScheduledMessage(sm.id),
                                    ),
                                  ],
                                ),
                              );
                            },
                          ),
                  ),
                ],
              ),
            ),
          ),
        );
      },
    );
  }
}
