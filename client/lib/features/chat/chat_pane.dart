import 'dart:io';

import 'package:audioplayers/audioplayers.dart';
import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:intl/intl.dart';
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';
import 'package:record/record.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/storage/account_database.dart';
import '../../theme/fadianbao_theme.dart';
import '../updater/update_service.dart';

class ChatPane extends StatefulWidget {
  final AccountManager manager;
  final ChatConversation conversation;
  final VoidCallback? onBackMobile;

  const ChatPane({
    super.key,
    required this.manager,
    required this.conversation,
    this.onBackMobile,
  });

  @override
  State<ChatPane> createState() => _ChatPaneState();
}

class _ChatPaneState extends State<ChatPane> {
  final _inputCtrl = TextEditingController();
  final _searchCtrl = TextEditingController();
  final _scrollCtrl = ScrollController();
  AudioPlayer? _audioPlayer;
  AudioRecorder? _audioRecorder;

  ChatMessage? _replyingTo;
  bool _showSearch = false;
  bool _showEmoji = false;
  bool _isRecording = false;
  DateTime? _recordStart;
  String? _playingMsgId;

  static const _quickEmojis = [
    '😀', '😂', '🥰', '👍', '🎉', '🔥', '🚀', '✅',
    '⚡', '🙏', '🤝', '💡', '📌', '🛡️', '📦', '✨',
  ];

  AudioPlayer _ensurePlayer() {
    if (_audioPlayer == null) {
      final p = AudioPlayer();
      p.onPlayerComplete.listen((_) {
        if (mounted) setState(() => _playingMsgId = null);
      });
      _audioPlayer = p;
    }
    return _audioPlayer!;
  }

  AudioRecorder _ensureRecorder() {
    return _audioRecorder ??= AudioRecorder();
  }

  @override
  void dispose() {
    _inputCtrl.dispose();
    _searchCtrl.dispose();
    _scrollCtrl.dispose();
    _audioPlayer?.dispose();
    _audioRecorder?.dispose();
    super.dispose();
  }

  Future<void> _sendText() async {
    final text = _inputCtrl.text.trim();
    if (text.isEmpty) return;
    _inputCtrl.clear();
    final reply = _replyingTo;
    setState(() => _replyingTo = null);
    await widget.manager.sendMessage(
      conv: widget.conversation,
      text: text,
      replyTo: reply,
    );
    _scrollToBottom();
  }

  void _scrollToBottom() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (_scrollCtrl.hasClients) {
        _scrollCtrl.animateTo(
          _scrollCtrl.position.maxScrollExtent + 120,
          duration: const Duration(milliseconds: 220),
          curve: Curves.easeOut,
        );
      }
    });
  }

  Future<void> _pickAndSendFile({required bool isImage}) async {
    try {
      final result = await FilePicker.platform.pickFiles(
        type: isImage ? FileType.image : FileType.any,
      );
      if (result == null || result.files.single.path == null) return;
      final file = File(result.files.single.path!);
      await widget.manager.sendMediaFile(
        conv: widget.conversation,
        file: file,
        msgType: isImage ? MsgTypes.image : MsgTypes.file,
      );
      _scrollToBottom();
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('发送附件失败：$e')));
      }
    }
  }

  Future<void> _toggleVoiceRecord() async {
    final recorder = _ensureRecorder();
    if (_isRecording) {
      try {
        final path = await recorder.stop();
        final durationMs = _recordStart != null
            ? DateTime.now().difference(_recordStart!).inMilliseconds
            : 2000;
        setState(() {
          _isRecording = false;
          _recordStart = null;
        });
        if (path != null && File(path).existsSync()) {
          await widget.manager.sendMediaFile(
            conv: widget.conversation,
            file: File(path),
            msgType: MsgTypes.voice,
            durationMs: durationMs.clamp(1000, 120000),
          );
          _scrollToBottom();
        }
      } catch (e) {
        setState(() => _isRecording = false);
        if (mounted) {
          ScaffoldMessenger.of(context)
              .showSnackBar(SnackBar(content: Text('停止录音失败：$e')));
        }
      }
      return;
    }

    try {
      final hasPerm = await recorder.hasPermission();
      if (!hasPerm) {
        if (mounted) {
          ScaffoldMessenger.of(context).showSnackBar(
              const SnackBar(content: Text('请授予麦克风录音权限后再发送语音')));
        }
        return;
      }
      final dir = await getTemporaryDirectory();
      final outPath = p.join(
          dir.path, 'fdb_voice_${DateTime.now().millisecondsSinceEpoch}.m4a');
      await recorder.start(
        const RecordConfig(encoder: AudioEncoder.aacLc),
        path: outPath,
      );
      setState(() {
        _isRecording = true;
        _recordStart = DateTime.now();
      });
    } catch (e) {
      setState(() => _isRecording = false);
      if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            SnackBar(content: Text('未检测到可用麦克风（$e）')));
      }
    }
  }

  Future<void> _togglePlayVoice(ChatMessage msg) async {
    final player = _ensurePlayer();
    if (_playingMsgId == msg.messageId) {
      await player.stop();
      setState(() => _playingMsgId = null);
      return;
    }
    try {
      if (msg.localPath.isNotEmpty && File(msg.localPath).existsSync()) {
        await player.play(DeviceFileSource(msg.localPath));
        setState(() => _playingMsgId = msg.messageId);
      } else if (msg.mediaUrl.isNotEmpty) {
        await player.play(UrlSource(msg.mediaUrl));
        setState(() => _playingMsgId = msg.messageId);
      } else if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          const SnackBar(content: Text('示例语音占位（真实录音后支持原声波形播放）')),
        );
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('播放语音失败：$e')));
      }
    }
  }

  Future<void> _exportChat(String format) async {
    final msgs = widget.manager.activeMessages;
    final content = AccountDatabase.formatExport(
      conversationTitle: widget.conversation.title,
      messages: msgs,
      format: format,
    );
    try {
      final dir = await getApplicationDocumentsDirectory();
      final safeName = widget.conversation.title
          .replaceAll(RegExp(r'[^\w\u4e00-\u9fa5\-]+'), '_');
      final stamp = DateFormat('yyyyMMdd_HHmmss').format(DateTime.now());
      final file =
          File(p.join(dir.path, 'FaDianBao_${safeName}_$stamp.$format'));
      await file.writeAsString(content);
      if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          SnackBar(
            content: Text('聊天记录（含防撤回留存）已导出：${file.path}'),
            action: SnackBarAction(
              label: '打开',
              onPressed: () => UpdateService.openLocalFile(file.path),
            ),
          ),
        );
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('导出失败：$e')));
      }
    }
  }

  Future<void> _showEditDialog(ChatMessage msg) async {
    final ctrl = TextEditingController(text: msg.text);
    final saved = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('编辑消息'),
        content: TextField(
          controller: ctrl,
          maxLines: 4,
          autofocus: true,
          decoration: const InputDecoration(hintText: '输入修改后的消息内容'),
        ),
        actions: [
          TextButton(
              onPressed: () => Navigator.pop(ctx), child: const Text('取消')),
          FilledButton(
              onPressed: () => Navigator.pop(ctx, ctrl.text),
              child: const Text('保存修改')),
        ],
      ),
    );
    if (saved != null && saved.trim().isNotEmpty) {
      await widget.manager.editMessage(msg, saved.trim());
    }
  }

  Future<void> _showMessageMenu(ChatMessage msg, Offset? globalPos) async {
    final session = widget.manager.activeSession;
    if (session == null) return;
    final isMine = msg.fromUid == session.profile.uid;
    final canRecall = isMine || session.profile.isAdmin;

    final items = <PopupMenuEntry<String>>[
      const PopupMenuItem(
        value: 'reply',
        child: ListTile(
          dense: true,
          leading: Icon(Icons.reply, size: 18),
          title: Text('引用回复'),
        ),
      ),
      const PopupMenuItem(
        value: 'copy',
        child: ListTile(
          dense: true,
          leading: Icon(Icons.copy, size: 18),
          title: Text('复制文本'),
        ),
      ),
      if (isMine && msg.msgType == MsgTypes.text && !msg.isRecalled)
        const PopupMenuItem(
          value: 'edit',
          child: ListTile(
            dense: true,
            leading: Icon(Icons.edit_outlined, size: 18),
            title: Text('编辑消息'),
          ),
        ),
      if (canRecall && !msg.isRecalled)
        const PopupMenuItem(
          value: 'recall',
          child: ListTile(
            dense: true,
            leading: Icon(Icons.undo, size: 18, color: Colors.orange),
            title: Text('撤回（触发防撤回留存）'),
          ),
        ),
      const PopupMenuItem(
        value: 'delete_local',
        child: ListTile(
          dense: true,
          leading: Icon(Icons.delete_outline, size: 18, color: Colors.red),
          title: Text('仅从本地移除'),
        ),
      ),
    ];

    final box = Overlay.of(context).context.findRenderObject() as RenderBox;
    final pos = globalPos ?? box.size.center(Offset.zero);
    final action = await showMenu<String>(
      context: context,
      position: RelativeRect.fromRect(
        Rect.fromLTWH(pos.dx, pos.dy, 1, 1),
        Offset.zero & box.size,
      ),
      items: items,
    );
    if (!mounted || action == null) return;
    switch (action) {
      case 'reply':
        setState(() => _replyingTo = msg);
        break;
      case 'copy':
        await Clipboard.setData(ClipboardData(text: msg.text));
        if (mounted) {
          ScaffoldMessenger.of(context)
              .showSnackBar(const SnackBar(content: Text('已复制到剪贴板')));
        }
        break;
      case 'edit':
        await _showEditDialog(msg);
        break;
      case 'recall':
        await widget.manager.recallMessage(msg);
        if (mounted) {
          ScaffoldMessenger.of(context).showSnackBar(
            const SnackBar(
              content: Text('已执行撤回：根据防撤回策略，本地已保留原文并标注留存徽标'),
            ),
          );
        }
        break;
      case 'delete_local':
        await widget.manager.deleteMessageLocally(msg);
        break;
    }
  }

  Future<void> _showQuickReplySheet() async {
    final replies = widget.manager.activeSession?.quickReplies ?? [];
    final picked = await showModalBottomSheet<String>(
      context: context,
      showDragHandle: true,
      builder: (ctx) => Padding(
        padding: const EdgeInsets.all(16),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            const Text('插入常用话术模板',
                style: TextStyle(fontSize: 16, fontWeight: FontWeight.w700)),
            const SizedBox(height: 12),
            if (replies.isEmpty)
              const Padding(
                padding: EdgeInsets.all(20),
                child: Text('暂无话术模板，可在「快捷群发台」添加常用话术'),
              )
            else
              ...replies.map(
                (qr) => ListTile(
                  leading: const Icon(Icons.flash_on, color: BrandConfig.primaryColor),
                  title: Text(qr.title),
                  subtitle: Text(qr.content, maxLines: 2, overflow: TextOverflow.ellipsis),
                  onTap: () => Navigator.pop(
                    ctx,
                    AccountManager.renderBroadcastTemplate(
                        qr.content, widget.conversation.title),
                  ),
                ),
              ),
          ],
        ),
      ),
    );
    if (picked != null) {
      _inputCtrl.text = picked;
    }
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final session = widget.manager.activeSession;
    final allMsgs = widget.manager.activeMessages;
    final query = _searchCtrl.text.trim().toLowerCase();
    final msgs = query.isEmpty
        ? allMsgs
        : allMsgs
            .where((m) =>
                m.text.toLowerCase().contains(query) ||
                m.fileName.toLowerCase().contains(query))
            .toList();

    return Column(
      children: [
        // Chat Header
        Container(
          height: 62,
          padding: const EdgeInsets.symmetric(horizontal: 14),
          decoration: BoxDecoration(
            color: fdb.sidebarBg,
            border: Border(bottom: BorderSide(color: fdb.dividerColor)),
          ),
          child: Row(
            children: [
              if (widget.onBackMobile != null)
                IconButton(
                  icon: const Icon(Icons.arrow_back),
                  onPressed: widget.onBackMobile,
                ),
              CircleAvatar(
                radius: 20,
                backgroundColor: widget.conversation.isGroup
                    ? const Color(0xFF0EA5E9).withValues(alpha: 0.16)
                    : BrandConfig.primaryColor.withValues(alpha: 0.15),
                child: Icon(
                  widget.conversation.isGroup
                      ? Icons.groups_rounded
                      : Icons.person_rounded,
                  color: widget.conversation.isGroup
                      ? const Color(0xFF0284C7)
                      : BrandConfig.primaryColor,
                ),
              ),
              const SizedBox(width: 12),
              Expanded(
                child: Column(
                  mainAxisAlignment: MainAxisAlignment.center,
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text(
                      widget.conversation.title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: const TextStyle(
                        fontSize: 15,
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                    Text(
                      widget.conversation.subtitle.isNotEmpty
                          ? widget.conversation.subtitle
                          : (widget.conversation.isGroup ? '私有群聊' : '在线'),
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(fontSize: 12, color: fdb.subtleText),
                    ),
                  ],
                ),
              ),
              Tooltip(
                message: '仅查看本会话已撤回留存消息',
                child: FilterChip(
                  selected: widget.manager.recalledOnlyFilter,
                  avatar: Icon(
                    Icons.shield_outlined,
                    size: 16,
                    color: widget.manager.recalledOnlyFilter
                        ? Colors.amber.shade900
                        : null,
                  ),
                  label: const Text('防撤回留存', style: TextStyle(fontSize: 12)),
                  onSelected: (_) => widget.manager.toggleRecalledOnlyFilter(),
                ),
              ),
              const SizedBox(width: 6),
              IconButton(
                tooltip: '会话内搜索',
                icon: Icon(_showSearch ? Icons.search_off : Icons.search),
                onPressed: () {
                  setState(() {
                    _showSearch = !_showSearch;
                    if (!_showSearch) _searchCtrl.clear();
                  });
                },
              ),
              PopupMenuButton<String>(
                tooltip: '导出聊天记录',
                icon: const Icon(Icons.download_outlined),
                onSelected: _exportChat,
                itemBuilder: (_) => const [
                  PopupMenuItem(value: 'html', child: Text('导出为 HTML 网页（推荐）')),
                  PopupMenuItem(value: 'txt', child: Text('导出为 TXT 纯文本')),
                  PopupMenuItem(value: 'json', child: Text('导出为 JSON 结构化数据')),
                ],
              ),
            ],
          ),
        ),
        if (_showSearch)
          Container(
            padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 8),
            color: fdb.sidebarBg,
            child: TextField(
              controller: _searchCtrl,
              autofocus: true,
              decoration: const InputDecoration(
                hintText: '搜索当前会话内的消息或文件名...',
                prefixIcon: Icon(Icons.search, size: 18),
                isDense: true,
              ),
              onChanged: (_) => setState(() {}),
            ),
          ),

        // Message List
        Expanded(
          child: Container(
            color: fdb.chatCanvasBg,
            child: msgs.isEmpty
                ? Center(
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Icon(
                          widget.manager.recalledOnlyFilter
                              ? Icons.shield_outlined
                              : Icons.chat_bubble_outline,
                          size: 44,
                          color: fdb.subtleText,
                        ),
                        const SizedBox(height: 10),
                        Text(
                          widget.manager.recalledOnlyFilter
                              ? '本会话暂无已撤回留存的消息'
                              : '开始在私有安全通道中发第一条消息吧',
                          style: TextStyle(color: fdb.subtleText),
                        ),
                      ],
                    ),
                  )
                : ListView.builder(
                    controller: _scrollCtrl,
                    padding: const EdgeInsets.symmetric(
                        horizontal: 16, vertical: 14),
                    itemCount: msgs.length,
                    itemBuilder: (ctx, i) {
                      final m = msgs[i];
                      final isMine = m.fromUid == session?.profile.uid;
                      return _buildBubble(m, isMine, fdb);
                    },
                  ),
          ),
        ),

        // Reply bar
        if (_replyingTo != null)
          Container(
            padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 8),
            decoration: BoxDecoration(
              color: fdb.sidebarBg,
              border: Border(top: BorderSide(color: fdb.dividerColor)),
            ),
            child: Row(
              children: [
                Container(
                  width: 3,
                  height: 30,
                  decoration: BoxDecoration(
                    color: BrandConfig.primaryColor,
                    borderRadius: BorderRadius.circular(2),
                  ),
                ),
                const SizedBox(width: 10),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        '回复 ${_replyingTo!.fromName}',
                        style: const TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w700,
                          color: BrandConfig.primaryColor,
                        ),
                      ),
                      Text(
                        _replyingTo!.previewText,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(fontSize: 12, color: fdb.subtleText),
                      ),
                    ],
                  ),
                ),
                IconButton(
                  icon: const Icon(Icons.close, size: 18),
                  onPressed: () => setState(() => _replyingTo = null),
                ),
              ],
            ),
          ),

        // Quick Emoji Bar
        if (_showEmoji)
          Container(
            padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
            decoration: BoxDecoration(
              color: fdb.sidebarBg,
              border: Border(top: BorderSide(color: fdb.dividerColor)),
            ),
            child: Wrap(
              spacing: 6,
              runSpacing: 6,
              children: _quickEmojis
                  .map(
                    (e) => InkWell(
                      borderRadius: BorderRadius.circular(8),
                      onTap: () {
                        _inputCtrl.text = '${_inputCtrl.text}$e';
                        _inputCtrl.selection = TextSelection.collapsed(
                            offset: _inputCtrl.text.length);
                      },
                      child: Padding(
                        padding: const EdgeInsets.all(6),
                        child: Text(e, style: const TextStyle(fontSize: 22)),
                      ),
                    ),
                  )
                  .toList(),
            ),
          ),

        // Composer Bar
        Container(
          padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
          decoration: BoxDecoration(
            color: fdb.sidebarBg,
            border: Border(top: BorderSide(color: fdb.dividerColor)),
          ),
          child: Row(
            crossAxisAlignment: CrossAxisAlignment.end,
            children: [
              IconButton(
                tooltip: '表情',
                icon: Icon(
                  _showEmoji
                      ? Icons.keyboard_alt_outlined
                      : Icons.emoji_emotions_outlined,
                ),
                onPressed: () => setState(() => _showEmoji = !_showEmoji),
              ),
              IconButton(
                tooltip: '发送图片',
                icon: const Icon(Icons.image_outlined),
                onPressed: () => _pickAndSendFile(isImage: true),
              ),
              IconButton(
                tooltip: '发送文件',
                icon: const Icon(Icons.attach_file_rounded),
                onPressed: () => _pickAndSendFile(isImage: false),
              ),
              IconButton(
                tooltip: '常用话术模板',
                icon: const Icon(Icons.flash_on_outlined),
                onPressed: _showQuickReplySheet,
              ),
              const SizedBox(width: 4),
              Expanded(
                child: Focus(
                  onKeyEvent: (_, event) {
                    if (event is KeyDownEvent &&
                        event.logicalKey == LogicalKeyboardKey.enter &&
                        !HardwareKeyboard.instance.isShiftPressed) {
                      _sendText();
                      return KeyEventResult.handled;
                    }
                    return KeyEventResult.ignored;
                  },
                  child: TextField(
                    controller: _inputCtrl,
                    minLines: 1,
                    maxLines: 5,
                    decoration: InputDecoration(
                      hintText: _isRecording
                          ? '正在录音中... 点击右侧红色停止键发送'
                          : '输入消息（Enter 发送，Shift+Enter 换行）...',
                      isDense: true,
                    ),
                  ),
                ),
              ),
              const SizedBox(width: 6),
              IconButton(
                tooltip: _isRecording ? '停止并发送语音' : '录制语音消息',
                icon: Icon(
                  _isRecording ? Icons.stop_circle : Icons.mic_none_rounded,
                  color: _isRecording ? Colors.red : null,
                ),
                onPressed: _toggleVoiceRecord,
              ),
              const SizedBox(width: 4),
              FilledButton(
                onPressed: _sendText,
                style: FilledButton.styleFrom(
                  padding: const EdgeInsets.symmetric(
                      horizontal: 16, vertical: 12),
                  minimumSize: const Size(44, 44),
                ),
                child: const Icon(Icons.send_rounded, size: 18),
              ),
            ],
          ),
        ),
      ],
    );
  }

  Widget _buildBubble(ChatMessage m, bool isMine, FaDianBaoColors fdb) {
    final timeStr = DateFormat('HH:mm').format(m.createdAt);
    final bg = m.isRecalled
        ? fdb.recalledBannerBg
        : (isMine ? fdb.outgoingBubble : fdb.incomingBubble);
    final textColor = isMine ? fdb.outgoingBubbleText : fdb.incomingBubbleText;

    return Align(
      alignment: isMine ? Alignment.centerRight : Alignment.centerLeft,
      child: GestureDetector(
        onSecondaryTapDown: (d) => _showMessageMenu(m, d.globalPosition),
        onLongPressStart: (d) => _showMessageMenu(m, d.globalPosition),
        child: Container(
          constraints: const BoxConstraints(maxWidth: 520),
          margin: const EdgeInsets.only(bottom: 10),
          padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 10),
          decoration: BoxDecoration(
            color: bg,
            borderRadius: BorderRadius.only(
              topLeft: const Radius.circular(16),
              topRight: const Radius.circular(16),
              bottomLeft: Radius.circular(isMine ? 16 : 4),
              bottomRight: Radius.circular(isMine ? 4 : 16),
            ),
            border: m.isRecalled
                ? Border.all(color: fdb.recalledBannerBorder, width: 1.2)
                : Border.all(color: fdb.dividerColor.withValues(alpha: 0.6)),
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              if (!isMine && widget.conversation.isGroup)
                Padding(
                  padding: const EdgeInsets.only(bottom: 4),
                  child: Text(
                    m.fromName.isNotEmpty ? m.fromName : m.fromUid,
                    style: const TextStyle(
                      fontSize: 12,
                      fontWeight: FontWeight.w700,
                      color: BrandConfig.primaryColor,
                    ),
                  ),
                ),
              if (m.isRecalled)
                Container(
                  margin: const EdgeInsets.only(bottom: 6),
                  padding:
                      const EdgeInsets.symmetric(horizontal: 8, vertical: 3),
                  decoration: BoxDecoration(
                    color: fdb.recalledBannerBorder.withValues(alpha: 0.16),
                    borderRadius: BorderRadius.circular(6),
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Icon(Icons.shield_outlined,
                          size: 13, color: fdb.recalledBannerText),
                      const SizedBox(width: 4),
                      Text(
                        m.isRedacted
                            ? '对方已撤回（当前策略仅管理员可见原文）'
                            : '对方已撤回 · 本地防撤回已留存原文',
                        style: TextStyle(
                          fontSize: 11,
                          fontWeight: FontWeight.w600,
                          color: fdb.recalledBannerText,
                        ),
                      ),
                    ],
                  ),
                ),
              if (m.replyPreview.isNotEmpty)
                Container(
                  margin: const EdgeInsets.only(bottom: 6),
                  padding:
                      const EdgeInsets.symmetric(horizontal: 8, vertical: 5),
                  decoration: BoxDecoration(
                    color: BrandConfig.primaryColor.withValues(alpha: 0.08),
                    borderRadius: BorderRadius.circular(8),
                    border: const Border(
                      left: BorderSide(
                          color: BrandConfig.primaryColor, width: 3),
                    ),
                  ),
                  child: Text(
                    m.replyPreview,
                    maxLines: 2,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(fontSize: 12, color: fdb.subtleText),
                  ),
                ),
              _buildMessageContent(m, textColor, fdb),
              const SizedBox(height: 5),
              Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  if (m.isEdited)
                    Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: Text(
                        '已编辑',
                        style: TextStyle(fontSize: 11, color: fdb.subtleText),
                      ),
                    ),
                  Text(
                    timeStr,
                    style: TextStyle(fontSize: 11, color: fdb.subtleText),
                  ),
                  if (isMine) ...[
                    const SizedBox(width: 4),
                    Icon(
                      m.isReadByPeer ? Icons.done_all : Icons.done,
                      size: 14,
                      color: m.isReadByPeer
                          ? BrandConfig.primaryColor
                          : fdb.subtleText,
                    ),
                  ],
                ],
              ),
            ],
          ),
        ),
      ),
    );
  }

  Widget _buildMessageContent(
      ChatMessage m, Color textColor, FaDianBaoColors fdb) {
    if (m.msgType == MsgTypes.image && !m.isRedacted) {
      Widget? img;
      if (m.localPath.isNotEmpty && File(m.localPath).existsSync()) {
        img = Image.file(File(m.localPath), width: 240, fit: BoxFit.cover);
      } else if (m.mediaUrl.isNotEmpty) {
        img = Image.network(m.mediaUrl, width: 240, fit: BoxFit.cover);
      }
      return Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          if (img != null)
            ClipRRect(borderRadius: BorderRadius.circular(10), child: img)
          else
            Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                const Icon(Icons.image_outlined, size: 20),
                const SizedBox(width: 6),
                Text('[图片] ${m.fileName}', style: TextStyle(color: textColor)),
              ],
            ),
          if (m.text.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 6),
              child: Text(m.text, style: TextStyle(color: textColor)),
            ),
        ],
      );
    }

    if (m.msgType == MsgTypes.file && !m.isRedacted) {
      final kb = (m.fileSize / 1024).toStringAsFixed(1);
      return InkWell(
        onTap: m.localPath.isNotEmpty
            ? () => UpdateService.openLocalFile(m.localPath)
            : null,
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Container(
              padding: const EdgeInsets.all(10),
              decoration: BoxDecoration(
                color: BrandConfig.primaryColor.withValues(alpha: 0.14),
                borderRadius: BorderRadius.circular(10),
              ),
              child: const Icon(Icons.insert_drive_file_rounded,
                  color: BrandConfig.primaryColor),
            ),
            const SizedBox(width: 10),
            Flexible(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    m.fileName.isNotEmpty ? m.fileName : '附件文件',
                    style: TextStyle(
                        fontWeight: FontWeight.w600, color: textColor),
                  ),
                  Text('$kb KB · 点击打开',
                      style: TextStyle(fontSize: 12, color: fdb.subtleText)),
                ],
              ),
            ),
          ],
        ),
      );
    }

    if (m.msgType == MsgTypes.voice && !m.isRedacted) {
      final playing = _playingMsgId == m.messageId;
      final sec = (m.durationMs / 1000).ceil().clamp(1, 300);
      return InkWell(
        onTap: () => _togglePlayVoice(m),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            CircleAvatar(
              radius: 17,
              backgroundColor: BrandConfig.primaryColor,
              child: Icon(
                playing ? Icons.stop_rounded : Icons.play_arrow_rounded,
                color: Colors.white,
                size: 20,
              ),
            ),
            const SizedBox(width: 10),
            Row(
              children: List.generate(
                14,
                (idx) => Container(
                  width: 3,
                  height: 6.0 + ((idx * 7) % 16),
                  margin: const EdgeInsets.symmetric(horizontal: 1.5),
                  decoration: BoxDecoration(
                    color: playing
                        ? BrandConfig.primaryColor
                        : BrandConfig.primaryColor.withValues(alpha: 0.45),
                    borderRadius: BorderRadius.circular(2),
                  ),
                ),
              ),
            ),
            const SizedBox(width: 10),
            Text('${sec}s',
                style: TextStyle(
                    fontWeight: FontWeight.w600,
                    fontSize: 13,
                    color: textColor)),
          ],
        ),
      );
    }

    return SelectableText(
      m.text,
      style: TextStyle(fontSize: 14.5, height: 1.4, color: textColor),
    );
  }
}
