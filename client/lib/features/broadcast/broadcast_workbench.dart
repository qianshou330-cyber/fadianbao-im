import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:uuid/uuid.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../theme/fdb_icons.dart';

class BroadcastWorkbenchScreen extends StatefulWidget {
  final AccountManager manager;

  const BroadcastWorkbenchScreen({super.key, required this.manager});

  @override
  State<BroadcastWorkbenchScreen> createState() =>
      _BroadcastWorkbenchScreenState();
}

class _BroadcastWorkbenchScreenState extends State<BroadcastWorkbenchScreen> {
  final _titleCtrl = TextEditingController();
  final _templateCtrl = TextEditingController(
    text: '你好 {nickname}，发电报私有化通知：请查收最新安排！',
  );
  final _selectedKeys = <String>{};
  double _throttleMs = 250;
  File? _attachment;
  int _attachmentType = MsgTypes.text;
  bool _sending = false;

  @override
  void dispose() {
    _titleCtrl.dispose();
    _templateCtrl.dispose();
    super.dispose();
  }

  void _selectByFolder(ChatFolder folder) {
    setState(() {
      _selectedKeys.addAll(folder.channelKeys);
    });
  }

  Future<void> _pickAttachment({required bool isImage}) async {
    final picked = await FilePicker.pickFile(
      type: isImage ? FileType.image : FileType.any,
    );
    if (picked != null && picked.path != null) {
      setState(() {
        _attachment = File(picked.path!);
        _attachmentType = isImage ? MsgTypes.image : MsgTypes.file;
      });
    }
  }

  Future<void> _addQuickReplyDialog() async {
    final titleCtrl = TextEditingController();
    final contentCtrl = TextEditingController(text: _templateCtrl.text);
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('保存为常用话术模板'),
        content: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            TextField(
              controller: titleCtrl,
              decoration: const InputDecoration(labelText: '模板名称'),
            ),
            const SizedBox(height: 10),
            TextField(
              controller: contentCtrl,
              maxLines: 3,
              decoration: const InputDecoration(
                  labelText: '模板正文（支持 {nickname} 变量）'),
            ),
          ],
        ),
        actions: [
          TextButton(
              onPressed: () => Navigator.pop(ctx, false),
              child: const Text('取消')),
          FilledButton(
              onPressed: () => Navigator.pop(ctx, true),
              child: const Text('保存')),
        ],
      ),
    );
    if (ok == true &&
        titleCtrl.text.trim().isNotEmpty &&
        contentCtrl.text.trim().isNotEmpty) {
      await widget.manager.saveQuickReply(QuickReplyTemplate(
        id: 'qr_${const Uuid().v4().substring(0, 6)}',
        category: '群发话术',
        title: titleCtrl.text.trim(),
        content: contentCtrl.text.trim(),
      ));
      setState(() {});
    }
  }

  Future<void> _startBroadcast() async {
    final session = widget.manager.activeSession;
    if (session == null) return;
    if (!session.profile.canBroadcast) {
      ScaffoldMessenger.of(context).showSnackBar(
        const SnackBar(content: Text('管理员已限制当前账号无法发起群发')),
      );
      return;
    }
    final targets = session.conversations
        .where((c) => _selectedKeys.contains(c.channelKey))
        .toList();
    if (targets.isEmpty) {
      ScaffoldMessenger.of(context).showSnackBar(
        const SnackBar(content: Text('请至少选择一个群发目标（私聊或群聊）')),
      );
      return;
    }
    setState(() => _sending = true);
    try {
      await widget.manager.runBroadcast(
        title: _titleCtrl.text.trim(),
        templateText: _templateCtrl.text,
        targets: targets,
        throttleMs: _throttleMs.round(),
        attachment: _attachment,
        attachmentType: _attachmentType,
      );
      if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          SnackBar(content: Text('群发完成！共向 ${targets.length} 个目标投递')),
        );
      }
    } finally {
      if (mounted) setState(() => _sending = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: widget.manager,
      builder: (context, _) {
        final session = widget.manager.activeSession;
        final convs = session?.conversations ?? [];
        final folders = session?.folders ?? [];
        final replies = session?.quickReplies ?? [];
        final tasks = session?.broadcastTasks ?? [];

        return Scaffold(
          appBar: AppBar(
            title: const Text('快捷群发工作台'),
            actions: [
              TextButton.icon(
                onPressed: _addQuickReplyDialog,
                icon: const FdbIcon(FdbIconName.inputSave, size: 17),
                label: const Text('存为话术模板'),
              ),
              const SizedBox(width: 8),
            ],
          ),
          body: ListView(
            padding: const EdgeInsets.all(20),
            children: [
              // 1. Target picker
              Card(
                child: Padding(
                  padding: const EdgeInsets.all(16),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Row(
                        children: [
                          const Text('1. 选择群发目标（支持私聊 + 群聊，接收方互不可见）',
                              style: TextStyle(
                                  fontWeight: FontWeight.w700, fontSize: 15)),
                          const Spacer(),
                          Text('已选 ${_selectedKeys.length} 个',
                              style: const TextStyle(
                                  color: BrandConfig.primaryColor,
                                  fontWeight: FontWeight.w700)),
                        ],
                      ),
                      const SizedBox(height: 10),
                      Wrap(
                        spacing: 8,
                        runSpacing: 8,
                        children: [
                          ActionChip(
                            label: const Text('全选会话'),
                            onPressed: () => setState(() => _selectedKeys
                                .addAll(convs.map((c) => c.channelKey))),
                          ),
                          ActionChip(
                            label: const Text('清空选择'),
                            onPressed: () =>
                                setState(() => _selectedKeys.clear()),
                          ),
                          ...folders.map((f) => ActionChip(
                                avatar: FdbIcon(
                                    FdbIconName.folderFromKey(f.iconName),
                                    size: 15),
                                label: Text('按分组：${f.name}'),
                                onPressed: () => _selectByFolder(f),
                              )),
                        ],
                      ),
                      const SizedBox(height: 10),
                      Wrap(
                        spacing: 8,
                        runSpacing: 6,
                        children: convs.map((c) {
                          final sel = _selectedKeys.contains(c.channelKey);
                          return FilterChip(
                            selected: sel,
                            avatar: FdbIcon(
                              c.isSavedMessages
                                  ? FdbIconName.savedMessages
                                  : (c.isGroup
                                      ? FdbIconName.groups
                                      : FdbIconName.profile),
                              size: 15,
                            ),
                            label: Text(c.title),
                            onSelected: (v) {
                              setState(() {
                                if (v) {
                                  _selectedKeys.add(c.channelKey);
                                } else {
                                  _selectedKeys.remove(c.channelKey);
                                }
                              });
                            },
                          );
                        }).toList(),
                      ),
                    ],
                  ),
                ),
              ),
              const SizedBox(height: 14),

              // 2. Compose & Quick Replies
              Card(
                child: Padding(
                  padding: const EdgeInsets.all(16),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      const Text('2. 编辑群发文案与附件',
                          style: TextStyle(
                              fontWeight: FontWeight.w700, fontSize: 15)),
                      const SizedBox(height: 10),
                      TextField(
                        controller: _titleCtrl,
                        decoration: const InputDecoration(
                          labelText: '任务名称（选填，便于归档追踪）',
                          isDense: true,
                        ),
                      ),
                      const SizedBox(height: 10),
                      TextField(
                        controller: _templateCtrl,
                        maxLines: 4,
                        decoration: const InputDecoration(
                          labelText: '消息正文（使用 {nickname} 自动替换为每个收件人/群名称）',
                        ),
                      ),
                      const SizedBox(height: 10),
                      Wrap(
                        spacing: 8,
                        runSpacing: 8,
                        children: [
                          OutlinedButton.icon(
                            onPressed: () {
                              _templateCtrl.text =
                                  '${_templateCtrl.text}{nickname}';
                            },
                            icon: const Icon(Icons.code, size: 16),
                            label: const Text('插入 {nickname} 变量'),
                          ),
                          OutlinedButton.icon(
                            onPressed: () => _pickAttachment(isImage: true),
                            icon: const Icon(Icons.image_outlined, size: 16),
                            label: const Text('附带图片'),
                          ),
                          OutlinedButton.icon(
                            onPressed: () => _pickAttachment(isImage: false),
                            icon: const Icon(Icons.attach_file, size: 16),
                            label: const Text('附带文件'),
                          ),
                          if (_attachment != null)
                            Chip(
                              label: Text(_attachment!.path
                                  .split(Platform.pathSeparator)
                                  .last),
                              onDeleted: () => setState(() {
                                _attachment = null;
                                _attachmentType = MsgTypes.text;
                              }),
                            ),
                        ],
                      ),
                      if (replies.isNotEmpty) ...[
                        const SizedBox(height: 12),
                        const Text('快速套用常用话术：',
                            style: TextStyle(fontSize: 13)),
                        const SizedBox(height: 6),
                        Wrap(
                          spacing: 8,
                          runSpacing: 6,
                          children: replies
                              .map((qr) => InputChip(
                                    label: Text(qr.title),
                                    onPressed: () =>
                                        _templateCtrl.text = qr.content,
                                    onDeleted: () => widget.manager
                                        .deleteQuickReply(qr.id),
                                  ))
                              .toList(),
                        ),
                      ],
                      const SizedBox(height: 12),
                      Row(
                        children: [
                          Text('发送节流间隔：${_throttleMs.round()} ms/条'),
                          Expanded(
                            child: Slider(
                              value: _throttleMs,
                              min: 50,
                              max: 1500,
                              divisions: 29,
                              onChanged: (v) =>
                                  setState(() => _throttleMs = v),
                            ),
                          ),
                        ],
                      ),
                      SizedBox(
                        width: double.infinity,
                        child: FilledButton.icon(
                          onPressed: _sending ? null : _startBroadcast,
                          icon: _sending
                              ? const SizedBox(
                                  width: 18,
                                  height: 18,
                                  child: CircularProgressIndicator(
                                      strokeWidth: 2, color: Colors.white),
                                )
                              : const Icon(Icons.campaign_rounded),
                          label: Text(_sending
                              ? '正在节流逐条投递中...'
                              : '立即开始群发（${_selectedKeys.length} 个目标）'),
                        ),
                      ),
                    ],
                  ),
                ),
              ),
              const SizedBox(height: 14),

              // 3. Real-time Progress & History
              if (tasks.isNotEmpty)
                Card(
                  child: Padding(
                    padding: const EdgeInsets.all(16),
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        const Text('3. 群发进度与投递记录',
                            style: TextStyle(
                                fontWeight: FontWeight.w700, fontSize: 15)),
                        const SizedBox(height: 10),
                        ...tasks.map((t) {
                          final progress = t.totalCount == 0
                              ? 1.0
                              : (t.sentCount + t.failedCount) / t.totalCount;
                          return Container(
                            margin: const EdgeInsets.only(bottom: 12),
                            padding: const EdgeInsets.all(12),
                            decoration: BoxDecoration(
                              borderRadius: BorderRadius.circular(10),
                              border: Border.all(
                                  color: Theme.of(context).dividerColor),
                            ),
                            child: Column(
                              crossAxisAlignment: CrossAxisAlignment.start,
                              children: [
                                Row(
                                  children: [
                                    Expanded(
                                      child: Text(t.title,
                                          style: const TextStyle(
                                              fontWeight: FontWeight.w700)),
                                    ),
                                    Chip(
                                      label: Text(
                                        '成功 ${t.sentCount}/${t.totalCount}${t.failedCount > 0 ? ' · 失败 ${t.failedCount}' : ''}',
                                        style: const TextStyle(fontSize: 12),
                                      ),
                                    ),
                                  ],
                                ),
                                const SizedBox(height: 6),
                                LinearProgressIndicator(value: progress),
                                const SizedBox(height: 8),
                                Wrap(
                                  spacing: 6,
                                  runSpacing: 4,
                                  children: t.targets
                                      .map((tg) => Chip(
                                            visualDensity:
                                                VisualDensity.compact,
                                            avatar: Icon(
                                              tg.status == 'sent'
                                                  ? Icons.check_circle
                                                  : (tg.status == 'failed'
                                                      ? Icons.error
                                                      : Icons.schedule),
                                              size: 15,
                                              color: tg.status == 'sent'
                                                  ? Colors.green
                                                  : (tg.status == 'failed'
                                                      ? Colors.red
                                                      : Colors.grey),
                                            ),
                                            label: Text(tg.targetName,
                                                style: const TextStyle(
                                                    fontSize: 12)),
                                          ))
                                      .toList(),
                                ),
                              ],
                            ),
                          );
                        }),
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
}
