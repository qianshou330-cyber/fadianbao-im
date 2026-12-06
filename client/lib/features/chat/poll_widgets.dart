import 'package:flutter/material.dart';

import '../../brand/brand_config.dart';
import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

class CreatePollResult {
  final String question;
  final List<String> options;
  final bool allowMultiple;
  final bool isAnonymous;

  const CreatePollResult({
    required this.question,
    required this.options,
    required this.allowMultiple,
    required this.isAnonymous,
  });
}

class CreatePollDialog extends StatefulWidget {
  const CreatePollDialog({super.key});

  static Future<CreatePollResult?> show(BuildContext context) {
    return showDialog<CreatePollResult>(
      context: context,
      builder: (_) => const CreatePollDialog(),
    );
  }

  @override
  State<CreatePollDialog> createState() => _CreatePollDialogState();
}

class _CreatePollDialogState extends State<CreatePollDialog> {
  final _questionCtrl = TextEditingController();
  final List<TextEditingController> _optCtrls = [
    TextEditingController(),
    TextEditingController(),
    TextEditingController(),
  ];
  bool _allowMultiple = false;
  bool _isAnonymous = false;

  @override
  void dispose() {
    _questionCtrl.dispose();
    for (final c in _optCtrls) {
      c.dispose();
    }
    super.dispose();
  }

  void _addOption() {
    if (_optCtrls.length >= 8) return;
    setState(() => _optCtrls.add(TextEditingController()));
  }

  void _removeOption(int idx) {
    if (_optCtrls.length <= 2) return;
    setState(() {
      _optCtrls[idx].dispose();
      _optCtrls.removeAt(idx);
    });
  }

  void _submit() {
    final q = _questionCtrl.text.trim();
    final opts =
        _optCtrls.map((c) => c.text.trim()).where((s) => s.isNotEmpty).toList();
    if (q.isEmpty || opts.length < 2) {
      ScaffoldMessenger.of(context).showSnackBar(
        const SnackBar(content: Text('请填写投票主题，并至少填写 2 个选项')),
      );
      return;
    }
    Navigator.pop(
      context,
      CreatePollResult(
        question: q,
        options: opts,
        allowMultiple: _allowMultiple,
        isAnonymous: _isAnonymous,
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    return AlertDialog(
      title: const Row(
        children: [
          FdbIcon(FdbIconName.poll, size: 22, color: BrandConfig.primaryColor),
          SizedBox(width: 8),
          Text('发起群投票', style: TextStyle(fontWeight: FontWeight.w700)),
        ],
      ),
      content: SizedBox(
        width: 440,
        child: SingleChildScrollView(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              TextField(
                controller: _questionCtrl,
                autofocus: true,
                decoration: const InputDecoration(
                  labelText: '投票主题 / 问题',
                  hintText: '例如：本周五团建去哪里？',
                ),
              ),
              const SizedBox(height: 14),
              const Text('投票选项（2 ~ 8 项）',
                  style: TextStyle(fontSize: 13, fontWeight: FontWeight.w600)),
              const SizedBox(height: 8),
              ...List.generate(_optCtrls.length, (i) {
                return Padding(
                  padding: const EdgeInsets.only(bottom: 8),
                  child: Row(
                    children: [
                      Expanded(
                        child: TextField(
                          controller: _optCtrls[i],
                          decoration: InputDecoration(
                            hintText: '选项 ${i + 1}',
                            isDense: true,
                          ),
                        ),
                      ),
                      if (_optCtrls.length > 2)
                        IconButton(
                          tooltip: '移除选项',
                          icon: const FdbIcon(FdbIconName.cancel, size: 18),
                          onPressed: () => _removeOption(i),
                        ),
                    ],
                  ),
                );
              }),
              if (_optCtrls.length < 8)
                TextButton.icon(
                  onPressed: _addOption,
                  icon: const FdbIcon(FdbIconName.add,
                      size: 16, color: BrandConfig.primaryColor),
                  label: const Text('添加一个选项'),
                ),
              const Divider(),
              SwitchListTile(
                dense: true,
                contentPadding: EdgeInsets.zero,
                title: const Text('允许多选'),
                value: _allowMultiple,
                onChanged: (v) => setState(() => _allowMultiple = v),
              ),
              SwitchListTile(
                dense: true,
                contentPadding: EdgeInsets.zero,
                title: const Text('匿名投票'),
                subtitle: const Text('开启后不展示投票人名单'),
                value: _isAnonymous,
                onChanged: (v) => setState(() => _isAnonymous = v),
              ),
            ],
          ),
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('取消'),
        ),
        FilledButton(
          onPressed: _submit,
          child: const Text('发布投票'),
        ),
      ],
    );
  }
}

/// Interactive Telegram-style Poll bubble with animated percentage bars.
class PollBubble extends StatefulWidget {
  final PollModel poll;
  final String currentUid;
  final bool canClose;
  final Color textColor;
  final ValueChanged<List<int>> onVote;
  final VoidCallback onClosePoll;

  const PollBubble({
    super.key,
    required this.poll,
    required this.currentUid,
    required this.canClose,
    required this.textColor,
    required this.onVote,
    required this.onClosePoll,
  });

  @override
  State<PollBubble> createState() => _PollBubbleState();
}

class _PollBubbleState extends State<PollBubble> {
  final Set<int> _pendingMulti = {};

  @override
  void initState() {
    super.initState();
    _pendingMulti.addAll(widget.poll.selectedIndicesBy(widget.currentUid));
  }

  @override
  void didUpdateWidget(covariant PollBubble oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.poll != widget.poll) {
      _pendingMulti
        ..clear()
        ..addAll(widget.poll.selectedIndicesBy(widget.currentUid));
    }
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final poll = widget.poll;
    final myVotes = poll.selectedIndicesBy(widget.currentUid);
    final total = poll.totalVotes;
    final showResults = myVotes.isNotEmpty || poll.isClosed || total > 0;

    return ConstrainedBox(
      constraints: const BoxConstraints(minWidth: 260, maxWidth: 360),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Row(
            children: [
              const FdbIcon(FdbIconName.poll,
                  size: 16, color: BrandConfig.primaryColor),
              const SizedBox(width: 6),
              Text(
                '${poll.isAnonymous ? '匿名' : '实名'}${poll.allowMultiple ? '多选投票' : '单选投票'}${poll.isClosed ? ' · 已结束' : ''}',
                style: TextStyle(
                  fontSize: 11.5,
                  fontWeight: FontWeight.w600,
                  color: fdb.subtleText,
                ),
              ),
            ],
          ),
          const SizedBox(height: 6),
          Text(
            poll.question,
            style: TextStyle(
              fontSize: 15,
              fontWeight: FontWeight.w700,
              color: widget.textColor,
            ),
          ),
          const SizedBox(height: 10),
          ...poll.options.map((opt) {
            final ratio = total == 0 ? 0.0 : opt.voteCount / total;
            final pct = (ratio * 100).round();
            final isSelected = poll.allowMultiple
                ? _pendingMulti.contains(opt.index)
                : myVotes.contains(opt.index);
            return Padding(
              padding: const EdgeInsets.only(bottom: 7),
              child: InkWell(
                borderRadius: BorderRadius.circular(10),
                onTap: poll.isClosed
                    ? null
                    : () {
                        if (poll.allowMultiple) {
                          setState(() {
                            if (_pendingMulti.contains(opt.index)) {
                              _pendingMulti.remove(opt.index);
                            } else {
                              _pendingMulti.add(opt.index);
                            }
                          });
                        } else {
                          widget.onVote([opt.index]);
                        }
                      },
                child: Container(
                  padding:
                      const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
                  decoration: BoxDecoration(
                    borderRadius: BorderRadius.circular(10),
                    border: Border.all(
                      color: isSelected
                          ? BrandConfig.primaryColor
                          : fdb.dividerColor,
                      width: isSelected ? 1.5 : 1,
                    ),
                    color: isSelected
                        ? BrandConfig.primaryColor.withValues(alpha: 0.08)
                        : Colors.transparent,
                  ),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Row(
                        children: [
                          Icon(
                            isSelected
                                ? Icons.check_circle_rounded
                                : (poll.allowMultiple
                                    ? Icons.check_box_outline_blank_rounded
                                    : Icons.radio_button_unchecked),
                            size: 17,
                            color: isSelected
                                ? BrandConfig.primaryColor
                                : fdb.subtleText,
                          ),
                          const SizedBox(width: 8),
                          Expanded(
                            child: Text(
                              opt.text,
                              style: TextStyle(
                                fontSize: 13.5,
                                fontWeight: isSelected
                                    ? FontWeight.w700
                                    : FontWeight.w500,
                                color: widget.textColor,
                              ),
                            ),
                          ),
                          if (showResults)
                            Text(
                              '$pct%',
                              style: TextStyle(
                                fontSize: 12,
                                fontWeight: FontWeight.w700,
                                color: isSelected
                                    ? BrandConfig.primaryColor
                                    : fdb.subtleText,
                              ),
                            ),
                        ],
                      ),
                      if (showResults) ...[
                        const SizedBox(height: 5),
                        ClipRRect(
                          borderRadius: BorderRadius.circular(4),
                          child: TweenAnimationBuilder<double>(
                            tween: Tween<double>(begin: 0, end: ratio),
                            duration: const Duration(milliseconds: 300),
                            builder: (_, v, __) => LinearProgressIndicator(
                              value: v,
                              minHeight: 5,
                              backgroundColor:
                                  fdb.dividerColor.withValues(alpha: 0.5),
                              valueColor: AlwaysStoppedAnimation<Color>(
                                isSelected
                                    ? BrandConfig.primaryColor
                                    : BrandConfig.primaryColor
                                        .withValues(alpha: 0.45),
                              ),
                            ),
                          ),
                        ),
                      ],
                    ],
                  ),
                ),
              ),
            );
          }),
          const SizedBox(height: 4),
          Row(
            children: [
              Text(
                '${poll.uniqueVoterCount} 人参与 · 共 $total 票',
                style: TextStyle(fontSize: 11.5, color: fdb.subtleText),
              ),
              const Spacer(),
              if (poll.allowMultiple && !poll.isClosed)
                TextButton(
                  style: TextButton.styleFrom(
                      visualDensity: VisualDensity.compact),
                  onPressed: _pendingMulti.isEmpty
                      ? null
                      : () => widget.onVote(_pendingMulti.toList()),
                  child: const Text('提交投票'),
                ),
              if (widget.canClose && !poll.isClosed)
                TextButton(
                  style: TextButton.styleFrom(
                      visualDensity: VisualDensity.compact),
                  onPressed: widget.onClosePoll,
                  child: const Text('结束投票'),
                ),
            ],
          ),
        ],
      ),
    );
  }
}
