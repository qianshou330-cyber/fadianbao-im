import 'dart:async';
import 'dart:io';

import 'package:audioplayers/audioplayers.dart';
import 'package:desktop_drop/desktop_drop.dart';
import 'package:file_picker/file_picker.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:intl/intl.dart';
import 'package:pasteboard/pasteboard.dart';
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';
import 'package:record/record.dart';
import 'package:url_launcher/url_launcher.dart';

import '../../brand/brand_config.dart';
import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/storage/account_database.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../updater/update_service.dart';
import 'chat_wallpaper.dart';
import 'forward_dialog.dart';
import 'image_lightbox.dart';
import 'poll_widgets.dart';
import 'scheduled_dialog.dart';

class ChatPane extends StatefulWidget {
  final AccountManager manager;
  final ChatConversation conversation;
  final VoidCallback? onBackMobile;
  final VoidCallback? onToggleInfoDrawer;
  final bool infoDrawerOpen;

  const ChatPane({
    super.key,
    required this.manager,
    required this.conversation,
    this.onBackMobile,
    this.onToggleInfoDrawer,
    this.infoDrawerOpen = false,
  });

  @override
  State<ChatPane> createState() => ChatPaneState();
}

class ChatPaneState extends State<ChatPane> {
  final _inputCtrl = TextEditingController();
  final _searchCtrl = TextEditingController();
  final _scrollCtrl = ScrollController();
  final _inputFocus = FocusNode();
  final Map<String, GlobalKey> _messageKeys = {};

  AudioPlayer? _audioPlayer;
  AudioRecorder? _audioRecorder;

  ChatMessage? _replyingTo;
  bool _showSearch = false;
  bool _showEmoji = false;
  bool _isRecording = false;
  bool _isDraggingFile = false;
  bool _showScrollToBottom = false;
  DateTime? _recordStart;
  String? _playingMsgId;
  String? _hoveredMsgId;
  String? _highlightedMsgId;
  Timer? _highlightTimer;
  Timer? _draftTimer;

  // Multi-select mode
  bool _multiSelectMode = false;
  final Set<String> _selectedMsgIds = {};

  // @ Mention autocomplete
  String? _mentionQuery;

  static const _quickEmojis = [
    '😀', '😂', '🥰', '👍', '🎉', '🔥', '🚀', '✅',
    '⚡', '🙏', '🤝', '💡', '📌', '🛡️', '📦', '✨',
  ];

  static const _reactionEmojis = ['👍', '❤️', '🔥', '😂', '🎉', '🙏', '👀'];

  static final _urlRegex = RegExp(r'https?://[^\s<>"]+', caseSensitive: false);
  static final _imgExts = {'.png', '.jpg', '.jpeg', '.gif', '.webp', '.bmp'};

  bool get _isDesktop =>
      !kIsWeb && (Platform.isWindows || Platform.isLinux || Platform.isMacOS);

  @override
  void initState() {
    super.initState();
    _inputCtrl.text = widget.conversation.draftText;
    _inputCtrl.addListener(_onInputChanged);
    _scrollCtrl.addListener(_onScrollChanged);
  }

  @override
  void didUpdateWidget(covariant ChatPane oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.conversation.channelKey != widget.conversation.channelKey) {
      // Flush previous conversation draft
      _draftTimer?.cancel();
      unawaited(widget.manager.saveDraft(oldWidget.conversation, _inputCtrl.text));
      // Restore new conversation draft & reset per-chat transient UI state
      _inputCtrl.removeListener(_onInputChanged);
      _inputCtrl.text = widget.conversation.draftText;
      _inputCtrl.selection =
          TextSelection.collapsed(offset: _inputCtrl.text.length);
      _inputCtrl.addListener(_onInputChanged);
      _replyingTo = null;
      _multiSelectMode = false;
      _selectedMsgIds.clear();
      _mentionQuery = null;
      _showSearch = false;
      _searchCtrl.clear();
      _messageKeys.clear();
      _showScrollToBottom = false;
    }
  }

  /// External hook called by Ctrl+F from WorkspaceShell.
  void toggleSearchBar({bool openOnly = false}) {
    setState(() {
      _showSearch = openOnly ? true : !_showSearch;
      if (!_showSearch) _searchCtrl.clear();
    });
  }

  /// External hook to jump to & flash a specific message (used by Pinned Banner & Info Drawer).
  void jumpToMessage(String messageId) {
    final key = _messageKeys[messageId];
    final ctx = key?.currentContext;
    if (ctx != null) {
      Scrollable.ensureVisible(
        ctx,
        duration: const Duration(milliseconds: 280),
        curve: Curves.easeOutCubic,
        alignment: 0.35,
      );
    }
    _highlightTimer?.cancel();
    setState(() => _highlightedMsgId = messageId);
    _highlightTimer = Timer(const Duration(milliseconds: 1600), () {
      if (mounted) setState(() => _highlightedMsgId = null);
    });
  }

  void _onScrollChanged() {
    if (!_scrollCtrl.hasClients) return;
    final distFromBottom =
        _scrollCtrl.position.maxScrollExtent - _scrollCtrl.offset;
    final shouldShow = distFromBottom > 180;
    if (shouldShow != _showScrollToBottom) {
      setState(() => _showScrollToBottom = shouldShow);
    }
  }

  void _onInputChanged() {
    // Debounced per-chat draft save
    _draftTimer?.cancel();
    final conv = widget.conversation;
    final currentText = _inputCtrl.text;
    _draftTimer = Timer(const Duration(milliseconds: 300), () {
      if (mounted) {
        unawaited(widget.manager.saveDraft(conv, currentText));
      }
    });

    // @ mention autocomplete detection in group chats
    if (widget.conversation.isGroup) {
      final sel = _inputCtrl.selection;
      final cursor = sel.isValid ? sel.baseOffset : currentText.length;
      final before =
          cursor >= 0 && cursor <= currentText.length ? currentText.substring(0, cursor) : '';
      final match = RegExp(r'@([^\s@]*)$').firstMatch(before);
      final nextQuery = match?.group(1);
      if (nextQuery != _mentionQuery) {
        setState(() => _mentionQuery = nextQuery);
      }
    } else if (_mentionQuery != null) {
      setState(() => _mentionQuery = null);
    }
  }

  AudioPlayer _ensurePlayer() {
    if (_audioPlayer == null) {
      final player = AudioPlayer();
      player.onPlayerComplete.listen((_) {
        if (mounted) setState(() => _playingMsgId = null);
      });
      _audioPlayer = player;
    }
    return _audioPlayer!;
  }

  AudioRecorder _ensureRecorder() {
    return _audioRecorder ??= AudioRecorder();
  }

  @override
  void dispose() {
    _draftTimer?.cancel();
    _highlightTimer?.cancel();
    unawaited(widget.manager.saveDraft(widget.conversation, _inputCtrl.text));
    _inputCtrl.removeListener(_onInputChanged);
    _scrollCtrl.removeListener(_onScrollChanged);
    _inputCtrl.dispose();
    _searchCtrl.dispose();
    _scrollCtrl.dispose();
    _inputFocus.dispose();
    _audioPlayer?.dispose();
    _audioRecorder?.dispose();
    super.dispose();
  }

  Future<void> _sendText() async {
    final text = _inputCtrl.text.trim();
    if (text.isEmpty) return;
    _draftTimer?.cancel();
    _inputCtrl.clear();
    final reply = _replyingTo;
    setState(() {
      _replyingTo = null;
      _mentionQuery = null;
    });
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
          _scrollCtrl.position.maxScrollExtent + 140,
          duration: const Duration(milliseconds: 220),
          curve: Curves.easeOut,
        );
      }
    });
  }

  Future<void> _handlePasteShortcut() async {
    try {
      final imgBytes = await Pasteboard.image;
      if (imgBytes != null && imgBytes.isNotEmpty && mounted) {
        final caption = await SendImagePreviewDialog.show(
          context,
          memoryBytes: imgBytes,
          fileName: 'clipboard_image.png',
          targetTitle: widget.conversation.title,
        );
        if (caption == null) return;
        final dir = await getTemporaryDirectory();
        final file = File(p.join(
            dir.path, 'fdb_paste_${DateTime.now().millisecondsSinceEpoch}.png'));
        await file.writeAsBytes(imgBytes);
        await widget.manager.sendMediaFile(
          conv: widget.conversation,
          file: file,
          msgType: MsgTypes.image,
          caption: caption,
        );
        _scrollToBottom();
      }
    } catch (_) {
      // Fall back silently to normal text paste
    }
  }

  Future<void> _handleDroppedFiles(List<DropItem> files) async {
    for (final item in files) {
      final path = item.path;
      if (path.isEmpty) continue;
      final file = File(path);
      if (!file.existsSync()) continue;
      final ext = p.extension(path).toLowerCase();
      final isImg = _imgExts.contains(ext);
      if (isImg && mounted) {
        final caption = await SendImagePreviewDialog.show(
          context,
          file: file,
          fileName: p.basename(path),
          targetTitle: widget.conversation.title,
        );
        if (caption == null) continue;
        await widget.manager.sendMediaFile(
          conv: widget.conversation,
          file: file,
          msgType: MsgTypes.image,
          caption: caption,
        );
      } else {
        await widget.manager.sendMediaFile(
          conv: widget.conversation,
          file: file,
          msgType: MsgTypes.file,
        );
      }
    }
    _scrollToBottom();
  }

  Future<void> _pickAndSendFile({required bool isImage}) async {
    try {
      final picked = await FilePicker.pickFile(
        type: isImage ? FileType.image : FileType.any,
      );
      if (picked == null || picked.path == null) return;
      final file = File(picked.path!);
      var caption = '';
      if (isImage && mounted) {
        final c = await SendImagePreviewDialog.show(
          context,
          file: file,
          fileName: p.basename(file.path),
          targetTitle: widget.conversation.title,
        );
        if (c == null) return;
        caption = c;
      }
      await widget.manager.sendMediaFile(
        conv: widget.conversation,
        file: file,
        msgType: isImage ? MsgTypes.image : MsgTypes.file,
        caption: caption,
      );
      _scrollToBottom();
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('发送附件失败：$e')));
      }
    }
  }

  Future<void> _openPollCreator() async {
    final res = await CreatePollDialog.show(context);
    if (res == null) return;
    await widget.manager.createPoll(
      conv: widget.conversation,
      question: res.question,
      options: res.options,
      allowMultiple: res.allowMultiple,
      isAnonymous: res.isAnonymous,
    );
    _scrollToBottom();
  }

  Future<void> _openScheduleAction() async {
    final text = _inputCtrl.text.trim();
    if (text.isEmpty) {
      await ScheduledQueueDialog.show(
        context,
        manager: widget.manager,
        conversation: widget.conversation,
      );
      return;
    }
    final sendAt = await ScheduleTimeDialog.show(
      context,
      messagePreview: text,
    );
    if (sendAt == null) return;
    _inputCtrl.clear();
    await widget.manager.scheduleMessage(
      conv: widget.conversation,
      text: text,
      sendAt: sendAt,
    );
    if (mounted) {
      final fmt = DateFormat('MM-dd HH:mm:ss');
      ScaffoldMessenger.of(context).showSnackBar(
        SnackBar(content: Text('已加入定时队列，将于 ${fmt.format(sendAt)} 发送')),
      );
    }
  }

  Future<void> _forwardMessages(List<ChatMessage> messages) async {
    final convs = widget.manager.activeSession?.conversations ?? const [];
    if (convs.isEmpty || messages.isEmpty) return;
    final res = await ForwardDialog.show(
      context,
      conversations: convs,
      messageCount: messages.length,
    );
    if (res == null || res.targets.isEmpty) return;
    await widget.manager.forwardMessages(
      messages: messages,
      targets: res.targets,
      hideSender: res.hideSender,
      mergeCard: res.mergeCard,
      sourceTitle: widget.conversation.title,
    );
    if (mounted) {
      setState(() {
        _multiSelectMode = false;
        _selectedMsgIds.clear();
      });
      ScaffoldMessenger.of(context).showSnackBar(
        SnackBar(
          content: Text(
            '已${res.mergeCard ? '合并' : '逐条'}转发 ${messages.length} 条消息至 ${res.targets.length} 个会话',
          ),
        ),
      );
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
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('未检测到可用麦克风（$e）')));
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

  void _editLastOwnMessage() {
    final uid = widget.manager.activeSession?.profile.uid;
    if (uid == null) return;
    final msgs = widget.manager.activeMessages;
    for (var i = msgs.length - 1; i >= 0; i--) {
      final m = msgs[i];
      if (m.fromUid == uid && m.msgType == MsgTypes.text && !m.isRecalled) {
        unawaited(_showEditDialog(m));
        return;
      }
    }
  }

  Future<void> _showMessageMenu(ChatMessage msg, Offset? globalPos) async {
    final session = widget.manager.activeSession;
    if (session == null) return;
    final isMine = msg.fromUid == session.profile.uid;
    final canRecall = isMine || session.profile.isAdmin;

    final items = <PopupMenuEntry<String>>[
      // Top quick emoji reaction strip
      PopupMenuItem<String>(
        enabled: false,
        height: 40,
        padding: const EdgeInsets.symmetric(horizontal: 8),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: _reactionEmojis
              .map(
                (emoji) => InkWell(
                  borderRadius: BorderRadius.circular(14),
                  onTap: () {
                    Navigator.pop(context, 'react:$emoji');
                  },
                  child: Padding(
                    padding: const EdgeInsets.symmetric(
                        horizontal: 4, vertical: 2),
                    child: Text(emoji, style: const TextStyle(fontSize: 19)),
                  ),
                ),
              )
              .toList(),
        ),
      ),
      const PopupMenuDivider(),
      const PopupMenuItem(
        value: 'reply',
        child: ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.reply, size: 17),
          title: Text('引用回复'),
        ),
      ),
      const PopupMenuItem(
        value: 'forward',
        child: ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.forward, size: 17),
          title: Text('转发消息'),
        ),
      ),
      const PopupMenuItem(
        value: 'pin',
        child: ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.pin, size: 17),
          title: Text('置顶到会话顶部'),
        ),
      ),
      const PopupMenuItem(
        value: 'multiselect',
        child: ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.select, size: 17),
          title: Text('多选消息（批量转发/整理）'),
        ),
      ),
      const PopupMenuItem(
        value: 'copy',
        child: ListTile(
          dense: true,
          leading: FdbIcon(FdbIconName.copy, size: 17),
          title: Text('复制文本'),
        ),
      ),
      if (isMine && msg.msgType == MsgTypes.text && !msg.isRecalled)
        const PopupMenuItem(
          value: 'edit',
          child: ListTile(
            dense: true,
            leading: FdbIcon(FdbIconName.edit, size: 17),
            title: Text('编辑消息'),
          ),
        ),
      if (canRecall && !msg.isRecalled)
        const PopupMenuItem(
          value: 'recall',
          child: ListTile(
            dense: true,
            leading:
                FdbIcon(FdbIconName.shield, size: 17, color: Colors.orange),
            title: Text('撤回（触发防撤回留存）'),
          ),
        ),
      const PopupMenuItem(
        value: 'delete_local',
        child: ListTile(
          dense: true,
          leading:
              FdbIcon(FdbIconName.delete, size: 17, color: Colors.redAccent),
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
    if (action.startsWith('react:')) {
      await widget.manager.toggleReaction(msg, action.substring(6));
      return;
    }
    switch (action) {
      case 'reply':
        setState(() => _replyingTo = msg);
        _inputFocus.requestFocus();
        break;
      case 'forward':
        await _forwardMessages([msg]);
        break;
      case 'pin':
        await widget.manager.pinMessage(widget.conversation, msg);
        break;
      case 'multiselect':
        setState(() {
          _multiSelectMode = true;
          _selectedMsgIds
            ..clear()
            ..add(msg.messageId);
        });
        break;
      case 'copy':
        await Clipboard.setData(ClipboardData(
            text: msg.text.isNotEmpty ? msg.text : msg.previewText));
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
                  leading: const FdbIcon(FdbIconName.quickReply,
                      size: 19, color: BrandConfig.primaryColor),
                  title: Text(qr.title),
                  subtitle: Text(qr.content,
                      maxLines: 2, overflow: TextOverflow.ellipsis),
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
      _inputCtrl.selection = TextSelection.collapsed(offset: picked.length);
    }
  }

  List<String> _mentionCandidates(List<ChatMessage> msgs) {
    final set = <String>{'所有人'};
    for (final m in msgs) {
      if (m.fromName.isNotEmpty) set.add(m.fromName);
    }
    final q = (_mentionQuery ?? '').toLowerCase();
    return set
        .where((name) => q.isEmpty || name.toLowerCase().contains(q))
        .take(6)
        .toList();
  }

  void _insertMention(String name) {
    final text = _inputCtrl.text;
    final cursor = _inputCtrl.selection.isValid
        ? _inputCtrl.selection.baseOffset
        : text.length;
    final before = text.substring(0, cursor);
    final after = text.substring(cursor);
    final replaced = before.replaceFirst(RegExp(r'@[^\s@]*$'), '@$name ');
    _inputCtrl.value = TextEditingValue(
      text: replaced + after,
      selection: TextSelection.collapsed(offset: replaced.length),
    );
    setState(() => _mentionQuery = null);
    _inputFocus.requestFocus();
  }

  static String _formatDayLabel(DateTime dt) {
    final now = DateTime.now();
    final today = DateTime(now.year, now.month, now.day);
    final target = DateTime(dt.year, dt.month, dt.day);
    final diff = today.difference(target).inDays;
    if (diff == 0) return '今天';
    if (diff == 1) return '昨天';
    if (dt.year == now.year) return DateFormat('M月d日').format(dt);
    return DateFormat('yyyy年M月d日').format(dt);
  }

  static bool _isSameDay(DateTime a, DateTime b) =>
      a.year == b.year && a.month == b.month && a.day == b.day;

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
    final pendingScheduled =
        widget.manager.pendingScheduledFor(widget.conversation);

    Widget body = Column(
      children: [
        _buildHeader(fdb),
        if (_showSearch)
          Container(
            padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 8),
            color: fdb.sidebarBg,
            child: TextField(
              controller: _searchCtrl,
              autofocus: true,
              decoration: InputDecoration(
                hintText: '搜索当前会话内的消息或文件名...',
                prefixIcon: const Padding(
                  padding: EdgeInsets.all(11),
                  child: FdbIcon(FdbIconName.search, size: 17),
                ),
                suffixIcon: IconButton(
                  icon: const FdbIcon(FdbIconName.clear, size: 16),
                  onPressed: () {
                    setState(() {
                      _searchCtrl.clear();
                      _showSearch = false;
                    });
                  },
                ),
                isDense: true,
              ),
              onChanged: (_) => setState(() {}),
            ),
          ),

        // Pinned Message Banner
        if (widget.conversation.hasPinnedMessage)
          _buildPinnedBanner(fdb),

        // Message List with ChatWallpaper + Floating Scroll-to-Bottom FAB
        Expanded(
          child: ChatWallpaper(
            preset: widget.manager.wallpaperPreset,
            customImagePath: widget.manager.customWallpaperPath,
            child: Stack(
              children: [
                msgs.isEmpty
                    ? Center(
                        child: Container(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 20, vertical: 14),
                          decoration: BoxDecoration(
                            color: fdb.sidebarBg.withValues(alpha: 0.85),
                            borderRadius: BorderRadius.circular(14),
                          ),
                          child: Column(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              FdbIcon(
                                widget.manager.recalledOnlyFilter
                                    ? FdbIconName.shield
                                    : FdbIconName.savedMessages,
                                size: 36,
                                color: fdb.subtleText,
                              ),
                              const SizedBox(height: 8),
                              Text(
                                widget.manager.recalledOnlyFilter
                                    ? '本会话暂无已撤回留存的消息'
                                    : '开始在私有安全通道中发第一条消息吧',
                                style: TextStyle(color: fdb.subtleText),
                              ),
                            ],
                          ),
                        ),
                      )
                    : ListView.builder(
                        controller: _scrollCtrl,
                        padding: const EdgeInsets.fromLTRB(16, 12, 16, 18),
                        itemCount: msgs.length,
                        itemBuilder: (ctx, i) {
                          final m = msgs[i];
                          final prev = i > 0 ? msgs[i - 1] : null;
                          final next = i < msgs.length - 1 ? msgs[i + 1] : null;
                          final isMine = m.fromUid == session?.profile.uid;

                          final showDateHeader =
                              prev == null || !_isSameDay(prev.createdAt, m.createdAt);
                          final groupedWithPrev = !showDateHeader &&
                              prev.fromUid == m.fromUid &&
                              m.createdAt.difference(prev.createdAt).inMinutes < 2 &&
                              !m.isRecalled &&
                              !prev.isRecalled;
                          final groupedWithNext = next != null &&
                              _isSameDay(next.createdAt, m.createdAt) &&
                              next.fromUid == m.fromUid &&
                              next.createdAt.difference(m.createdAt).inMinutes < 2 &&
                              !m.isRecalled &&
                              !next.isRecalled;

                          final msgKey = _messageKeys.putIfAbsent(
                              m.messageId, () => GlobalKey());

                          return Column(
                            key: msgKey,
                            children: [
                              if (showDateHeader) _buildDatePill(m.createdAt, fdb),
                              _buildMessageRow(
                                m,
                                isMine: isMine,
                                isFirstInGroup: !groupedWithPrev,
                                isLastInGroup: !groupedWithNext,
                                fdb: fdb,
                              ),
                            ],
                          );
                        },
                      ),

                // Floating Scroll-to-Bottom Button
                if (_showScrollToBottom)
                  Positioned(
                    right: 18,
                    bottom: 16,
                    child: Material(
                      elevation: 4,
                      shape: const CircleBorder(),
                      color: fdb.sidebarBg,
                      child: InkWell(
                        customBorder: const CircleBorder(),
                        onTap: _scrollToBottom,
                        child: Container(
                          width: 42,
                          height: 42,
                          decoration: BoxDecoration(
                            shape: BoxShape.circle,
                            border: Border.all(color: fdb.dividerColor),
                          ),
                          child: Center(
                            child: FdbIcon(
                              FdbIconName.historyDown,
                              size: 20,
                              color: fdb.subtleText,
                            ),
                          ),
                        ),
                      ),
                    ),
                  ),

                // Drag & Drop Overlay
                if (_isDraggingFile)
                  Positioned.fill(
                    child: Container(
                      color: BrandConfig.primaryColor.withValues(alpha: 0.14),
                      child: Center(
                        child: Container(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 28, vertical: 20),
                          decoration: BoxDecoration(
                            color: fdb.sidebarBg,
                            borderRadius: BorderRadius.circular(18),
                            border: Border.all(
                                color: BrandConfig.primaryColor, width: 2),
                          ),
                          child: const Column(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              FdbIcon(FdbIconName.inputAttach,
                                  size: 36, color: BrandConfig.primaryColor),
                              SizedBox(height: 10),
                              Text(
                                '松开鼠标，立即发送文件或图片到当前会话',
                                style: TextStyle(
                                  fontSize: 15,
                                  fontWeight: FontWeight.w700,
                                  color: BrandConfig.primaryColor,
                                ),
                              ),
                            ],
                          ),
                        ),
                      ),
                    ),
                  ),
              ],
            ),
          ),
        ),

        // @ Mention Popup
        if (_mentionQuery != null && widget.conversation.isGroup)
          _buildMentionBar(_mentionCandidates(allMsgs), fdb),

        // Reply Bar
        if (_replyingTo != null) _buildReplyBar(fdb),

        // Quick Emoji Bar
        if (_showEmoji) _buildEmojiBar(fdb),

        // Multi-Select Batch Action Bar OR Composer Bar
        if (_multiSelectMode)
          _buildMultiSelectBar(allMsgs, fdb)
        else
          _buildComposerBar(pendingScheduled.length, fdb),
      ],
    );

    if (_isDesktop) {
      body = DropTarget(
        onDragEntered: (_) => setState(() => _isDraggingFile = true),
        onDragExited: (_) => setState(() => _isDraggingFile = false),
        onDragDone: (details) {
          setState(() => _isDraggingFile = false);
          unawaited(_handleDroppedFiles(details.files));
        },
        child: body,
      );
    }

    return body;
  }

  Widget _buildHeader(FaDianBaoColors fdb) {
    final conv = widget.conversation;
    return Container(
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
              icon: const FdbIcon(FdbIconName.infoBack, size: 20),
              onPressed: widget.onBackMobile,
            ),
          CircleAvatar(
            radius: 20,
            backgroundColor: conv.isSavedMessages
                ? BrandConfig.primaryColor
                : (conv.isGroup
                    ? const Color(0xFF0EA5E9).withValues(alpha: 0.16)
                    : BrandConfig.primaryColor.withValues(alpha: 0.15)),
            child: FdbIcon(
              conv.isSavedMessages
                  ? FdbIconName.savedMessages
                  : (conv.isGroup ? FdbIconName.groups : FdbIconName.profile),
              size: 20,
              color: conv.isSavedMessages
                  ? Colors.white
                  : (conv.isGroup
                      ? const Color(0xFF0284C7)
                      : BrandConfig.primaryColor),
            ),
          ),
          const SizedBox(width: 11),
          Expanded(
            child: InkWell(
              onTap: widget.onToggleInfoDrawer,
              child: Column(
                mainAxisAlignment: MainAxisAlignment.center,
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Row(
                    children: [
                      Flexible(
                        child: Text(
                          conv.title,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: const TextStyle(
                            fontSize: 15,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                      if (conv.isMuted)
                        Padding(
                          padding: const EdgeInsets.only(left: 5),
                          child: FdbIcon(FdbIconName.dialogsMute,
                              size: 13, color: fdb.subtleText),
                        ),
                    ],
                  ),
                  Text(
                    conv.subtitle.isNotEmpty
                        ? conv.subtitle
                        : (conv.isGroup ? '私有群聊' : '在线'),
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(fontSize: 12, color: fdb.subtleText),
                  ),
                ],
              ),
            ),
          ),
          Tooltip(
            message: '仅查看本会话已撤回留存消息',
            child: FilterChip(
              selected: widget.manager.recalledOnlyFilter,
              avatar: FdbIcon(
                FdbIconName.shield,
                size: 15,
                color: widget.manager.recalledOnlyFilter
                    ? Colors.amber.shade900
                    : fdb.subtleText,
              ),
              label: const Text('防撤回留存', style: TextStyle(fontSize: 12)),
              onSelected: (_) => widget.manager.toggleRecalledOnlyFilter(),
            ),
          ),
          const SizedBox(width: 4),
          IconButton(
            tooltip: '会话内搜索 (Ctrl+F)',
            icon: FdbIcon(
              _showSearch ? FdbIconName.clear : FdbIconName.search,
              size: 19,
            ),
            onPressed: () => toggleSearchBar(),
          ),
          PopupMenuButton<String>(
            tooltip: '导出聊天记录',
            icon: const FdbIcon(FdbIconName.exportChat, size: 19),
            onSelected: _exportChat,
            itemBuilder: (_) => const [
              PopupMenuItem(value: 'html', child: Text('导出为 HTML 网页（推荐）')),
              PopupMenuItem(value: 'txt', child: Text('导出为 TXT 纯文本')),
              PopupMenuItem(value: 'json', child: Text('导出为 JSON 结构化数据')),
            ],
          ),
          if (widget.onToggleInfoDrawer != null)
            IconButton(
              key: const Key('toggle_info_drawer_btn'),
              tooltip: '资料与共享媒体面板',
              icon: FdbIcon(
                FdbIconName.info,
                size: 20,
                color: widget.infoDrawerOpen
                    ? BrandConfig.primaryColor
                    : null,
              ),
              onPressed: widget.onToggleInfoDrawer,
            ),
        ],
      ),
    );
  }

  Widget _buildPinnedBanner(FaDianBaoColors fdb) {
    return Material(
      color: fdb.sidebarBg,
      child: InkWell(
        onTap: () => jumpToMessage(widget.conversation.pinnedMessageId),
        child: Container(
          padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 7),
          decoration: BoxDecoration(
            border: Border(bottom: BorderSide(color: fdb.dividerColor)),
          ),
          child: Row(
            children: [
              Container(
                width: 3,
                height: 28,
                decoration: BoxDecoration(
                  color: BrandConfig.primaryColor,
                  borderRadius: BorderRadius.circular(2),
                ),
              ),
              const SizedBox(width: 10),
              const FdbIcon(FdbIconName.pin,
                  size: 16, color: BrandConfig.primaryColor),
              const SizedBox(width: 8),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    const Text(
                      '置顶消息',
                      style: TextStyle(
                        fontSize: 11.5,
                        fontWeight: FontWeight.w700,
                        color: BrandConfig.primaryColor,
                      ),
                    ),
                    Text(
                      widget.conversation.pinnedPreview,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(fontSize: 12.5, color: fdb.subtleText),
                    ),
                  ],
                ),
              ),
              IconButton(
                tooltip: '取消置顶',
                icon: FdbIcon(FdbIconName.infoClose,
                    size: 16, color: fdb.subtleText),
                onPressed: () =>
                    widget.manager.unpinMessage(widget.conversation),
              ),
            ],
          ),
        ),
      ),
    );
  }

  Widget _buildDatePill(DateTime dt, FaDianBaoColors fdb) {
    final isDark = Theme.of(context).brightness == Brightness.dark;
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 10),
      child: Center(
        child: Container(
          padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
          decoration: BoxDecoration(
            color: isDark
                ? Colors.black.withValues(alpha: 0.45)
                : const Color(0xFF0C2418).withValues(alpha: 0.14),
            borderRadius: BorderRadius.circular(14),
          ),
          child: Text(
            _formatDayLabel(dt),
            style: TextStyle(
              fontSize: 11.5,
              fontWeight: FontWeight.w600,
              color: isDark ? Colors.white70 : const Color(0xFF133622),
            ),
          ),
        ),
      ),
    );
  }

  Widget _buildMessageRow(
    ChatMessage m, {
    required bool isMine,
    required bool isFirstInGroup,
    required bool isLastInGroup,
    required FaDianBaoColors fdb,
  }) {
    final isSelected = _selectedMsgIds.contains(m.messageId);
    final isHighlighted = _highlightedMsgId == m.messageId;
    final isHovered = _hoveredMsgId == m.messageId && !_multiSelectMode;

    Widget rowContent = Row(
      mainAxisAlignment:
          isMine ? MainAxisAlignment.end : MainAxisAlignment.start,
      crossAxisAlignment: CrossAxisAlignment.end,
      children: [
        if (_multiSelectMode)
          Padding(
            padding: const EdgeInsets.only(right: 8, bottom: 8),
            child: Checkbox(
              value: isSelected,
              onChanged: (v) {
                setState(() {
                  if (v == true) {
                    _selectedMsgIds.add(m.messageId);
                  } else {
                    _selectedMsgIds.remove(m.messageId);
                  }
                });
              },
            ),
          ),
        if (isMine && isHovered && _isDesktop)
          _buildHoverToolbar(m, fdb),
        Flexible(
          child: _buildBubble(
            m,
            isMine: isMine,
            isFirstInGroup: isFirstInGroup,
            isLastInGroup: isLastInGroup,
            isHighlighted: isHighlighted,
            fdb: fdb,
          ),
        ),
        if (!isMine && isHovered && _isDesktop)
          _buildHoverToolbar(m, fdb),
      ],
    );

    if (_multiSelectMode) {
      rowContent = InkWell(
        borderRadius: BorderRadius.circular(12),
        onTap: () {
          setState(() {
            if (isSelected) {
              _selectedMsgIds.remove(m.messageId);
            } else {
              _selectedMsgIds.add(m.messageId);
            }
          });
        },
        child: Container(
          decoration: BoxDecoration(
            color: isSelected
                ? BrandConfig.primaryColor.withValues(alpha: 0.12)
                : Colors.transparent,
            borderRadius: BorderRadius.circular(12),
          ),
          child: rowContent,
        ),
      );
    }

    return MouseRegion(
      onEnter: (_) => setState(() => _hoveredMsgId = m.messageId),
      onExit: (_) {
        if (_hoveredMsgId == m.messageId) {
          setState(() => _hoveredMsgId = null);
        }
      },
      child: Padding(
        padding: EdgeInsets.only(bottom: isLastInGroup ? 9 : 3),
        child: rowContent,
      ),
    );
  }

  Widget _buildHoverToolbar(ChatMessage m, FaDianBaoColors fdb) {
    return Container(
      margin: const EdgeInsets.symmetric(horizontal: 6, vertical: 4),
      padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 2),
      decoration: BoxDecoration(
        color: fdb.sidebarBg.withValues(alpha: 0.96),
        borderRadius: BorderRadius.circular(18),
        border: Border.all(color: fdb.dividerColor),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: 0.08),
            blurRadius: 6,
            offset: const Offset(0, 2),
          ),
        ],
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _hoverActionBtn(
            tooltip: '点赞 👍',
            onTap: () => widget.manager.toggleReaction(m, '👍'),
            child: const Text('👍', style: TextStyle(fontSize: 14)),
          ),
          _hoverActionBtn(
            tooltip: '回复',
            onTap: () {
              setState(() => _replyingTo = m);
              _inputFocus.requestFocus();
            },
            child: FdbIcon(FdbIconName.reply, size: 15, color: fdb.subtleText),
          ),
          _hoverActionBtn(
            tooltip: '转发',
            onTap: () => _forwardMessages([m]),
            child:
                FdbIcon(FdbIconName.forward, size: 15, color: fdb.subtleText),
          ),
        ],
      ),
    );
  }

  Widget _hoverActionBtn({
    required String tooltip,
    required VoidCallback onTap,
    required Widget child,
  }) {
    return Tooltip(
      message: tooltip,
      child: InkWell(
        borderRadius: BorderRadius.circular(14),
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.all(5),
          child: child,
        ),
      ),
    );
  }

  Widget _buildBubble(
    ChatMessage m, {
    required bool isMine,
    required bool isFirstInGroup,
    required bool isLastInGroup,
    required bool isHighlighted,
    required FaDianBaoColors fdb,
  }) {
    final timeStr = DateFormat('HH:mm').format(m.createdAt);
    final bg = m.isRecalled
        ? fdb.recalledBannerBg
        : (isMine ? fdb.outgoingBubble : fdb.incomingBubble);
    final textColor = isMine ? fdb.outgoingBubbleText : fdb.incomingBubbleText;
    final myUid = widget.manager.activeSession?.profile.uid ?? '';

    final radius = BorderRadius.only(
      topLeft: Radius.circular(!isMine && !isFirstInGroup ? 6 : 16),
      topRight: Radius.circular(isMine && !isFirstInGroup ? 6 : 16),
      bottomLeft: Radius.circular(!isMine && isLastInGroup ? 4 : 16),
      bottomRight: Radius.circular(isMine && isLastInGroup ? 4 : 16),
    );

    return GestureDetector(
      onSecondaryTapDown: (d) => _showMessageMenu(m, d.globalPosition),
      onLongPressStart: (d) => _showMessageMenu(m, d.globalPosition),
      child: Column(
        crossAxisAlignment:
            isMine ? CrossAxisAlignment.end : CrossAxisAlignment.start,
        children: [
          AnimatedContainer(
            duration: const Duration(milliseconds: 240),
            constraints: const BoxConstraints(maxWidth: 520),
            padding: const EdgeInsets.symmetric(horizontal: 13, vertical: 9),
            decoration: BoxDecoration(
              color: bg,
              borderRadius: radius,
              border: isHighlighted
                  ? Border.all(color: BrandConfig.primaryColor, width: 2.2)
                  : (m.isRecalled
                      ? Border.all(color: fdb.recalledBannerBorder, width: 1.2)
                      : Border.all(
                          color: fdb.dividerColor.withValues(alpha: 0.65))),
              boxShadow: [
                BoxShadow(
                  color: Colors.black.withValues(alpha: 0.03),
                  blurRadius: 4,
                  offset: const Offset(0, 1),
                ),
              ],
            ),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                if (!isMine && widget.conversation.isGroup && isFirstInGroup)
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
                if (m.forwardedFrom.isNotEmpty)
                  Padding(
                    padding: const EdgeInsets.only(bottom: 4),
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        const FdbIcon(FdbIconName.forward,
                            size: 13, color: BrandConfig.primaryColor),
                        const SizedBox(width: 4),
                        Text(
                          '转发自 ${m.forwardedFrom}',
                          style: const TextStyle(
                            fontSize: 11.5,
                            fontStyle: FontStyle.italic,
                            color: BrandConfig.primaryColor,
                          ),
                        ),
                      ],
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
                        FdbIcon(FdbIconName.shield,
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
                  InkWell(
                    onTap: m.replyToId.isNotEmpty
                        ? () => jumpToMessage(m.replyToId)
                        : null,
                    child: Container(
                      margin: const EdgeInsets.only(bottom: 6),
                      padding: const EdgeInsets.symmetric(
                          horizontal: 8, vertical: 5),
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
                      FdbIcon(
                        m.isReadByPeer
                            ? FdbIconName.dialogsReceived
                            : FdbIconName.dialogsSent,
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

          // Emoji Reaction Pills
          if (m.reactions.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 4),
              child: Wrap(
                spacing: 5,
                runSpacing: 4,
                children: m.reactions.entries.map((entry) {
                  final voted = entry.value.contains(myUid);
                  return InkWell(
                    borderRadius: BorderRadius.circular(12),
                    onTap: () => widget.manager.toggleReaction(m, entry.key),
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 7, vertical: 2.5),
                      decoration: BoxDecoration(
                        color: voted
                            ? BrandConfig.primaryColor.withValues(alpha: 0.16)
                            : fdb.sidebarBg.withValues(alpha: 0.92),
                        borderRadius: BorderRadius.circular(12),
                        border: Border.all(
                          color: voted
                              ? BrandConfig.primaryColor
                              : fdb.dividerColor,
                        ),
                      ),
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Text(entry.key, style: const TextStyle(fontSize: 13)),
                          const SizedBox(width: 3),
                          Text(
                            '${entry.value.length}',
                            style: TextStyle(
                              fontSize: 11,
                              fontWeight: FontWeight.w700,
                              color: voted
                                  ? BrandConfig.primaryColor
                                  : fdb.subtleText,
                            ),
                          ),
                        ],
                      ),
                    ),
                  );
                }).toList(),
              ),
            ),
        ],
      ),
    );
  }

  Widget _buildMessageContent(
      ChatMessage m, Color textColor, FaDianBaoColors fdb) {
    final session = widget.manager.activeSession;

    // Poll Bubble
    if (m.msgType == MsgTypes.poll && m.pollData != null && !m.isRedacted) {
      final poll = m.pollData!;
      final uid = session?.profile.uid ?? '';
      return PollBubble(
        poll: poll,
        currentUid: uid,
        canClose:
            poll.creatorUid == uid || (session?.profile.isAdmin ?? false),
        textColor: textColor,
        onVote: (indices) => widget.manager.votePoll(m, indices),
        onClosePoll: () => widget.manager.closePoll(m),
      );
    }

    // Merged Forward Record Card
    if (m.msgType == MsgTypes.mergedForward && !m.isRedacted) {
      final preview = m.mergedRecords.take(3).toList();
      return InkWell(
        onTap: () => MergedForwardDetailDialog.show(
          context,
          title: m.text.isNotEmpty ? m.text : '合并聊天记录',
          records: m.mergedRecords,
        ),
        child: ConstrainedBox(
          constraints: const BoxConstraints(minWidth: 230, maxWidth: 340),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  const FdbIcon(FdbIconName.forward,
                      size: 15, color: BrandConfig.primaryColor),
                  const SizedBox(width: 6),
                  Expanded(
                    child: Text(
                      m.text.isNotEmpty ? m.text : '合并转发的聊天记录',
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                          fontWeight: FontWeight.w700,
                          fontSize: 14,
                          color: textColor),
                    ),
                  ),
                ],
              ),
              const SizedBox(height: 6),
              Container(
                padding: const EdgeInsets.only(left: 8),
                decoration: BoxDecoration(
                  border: Border(
                    left: BorderSide(
                      color: BrandConfig.primaryColor.withValues(alpha: 0.45),
                      width: 2.5,
                    ),
                  ),
                ),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: preview
                      .map((r) => Padding(
                            padding: const EdgeInsets.only(bottom: 2),
                            child: Text(
                              '${r.fromName}: ${r.text}',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                  fontSize: 12.5, color: fdb.subtleText),
                            ),
                          ))
                      .toList(),
                ),
              ),
              const SizedBox(height: 6),
              Divider(height: 1, color: fdb.dividerColor),
              const SizedBox(height: 5),
              Text(
                '聊天记录 · 共 ${m.mergedRecords.length} 条（点击展开详情）',
                style: const TextStyle(
                  fontSize: 11.5,
                  color: BrandConfig.primaryColor,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ],
          ),
        ),
      );
    }

    // Image Message -> Click opens Zoomable ImageLightbox
    if (m.msgType == MsgTypes.image && !m.isRedacted) {
      Widget? img;
      if (m.localPath.isNotEmpty && File(m.localPath).existsSync()) {
        img = Image.file(File(m.localPath), width: 250, fit: BoxFit.cover);
      } else if (m.mediaUrl.isNotEmpty) {
        img = Image.network(m.mediaUrl, width: 250, fit: BoxFit.cover);
      }
      return Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          if (img != null)
            InkWell(
              onTap: () => ImageLightboxDialog.show(
                context,
                localPath: m.localPath,
                imageUrl: m.mediaUrl,
                title: m.fileName.isNotEmpty ? m.fileName : '图片预览',
                caption: m.text,
              ),
              child:
                  ClipRRect(borderRadius: BorderRadius.circular(10), child: img),
            )
          else
            Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                const FdbIcon(FdbIconName.infoMediaPhoto, size: 19),
                const SizedBox(width: 6),
                Text('[图片] ${m.fileName}', style: TextStyle(color: textColor)),
              ],
            ),
          if (m.text.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 6),
              child: _buildRichText(m.text, textColor),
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
              child: const FdbIcon(FdbIconName.file,
                  size: 22, color: BrandConfig.primaryColor),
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
              child: FdbIcon(
                playing ? FdbIconName.pause : FdbIconName.play,
                color: Colors.white,
                size: 17,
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

    return _buildRichText(m.text, textColor);
  }

  /// Renders plain text with clickable HTTP/HTTPS URLs and highlighted @mentions.
  Widget _buildRichText(String text, Color textColor) {
    final matches = _urlRegex.allMatches(text).toList();
    if (matches.isEmpty) {
      return SelectableText(
        text,
        style: TextStyle(fontSize: 14.5, height: 1.42, color: textColor),
      );
    }
    final spans = <InlineSpan>[];
    var cursor = 0;
    for (final m in matches) {
      if (m.start > cursor) {
        spans.add(TextSpan(text: text.substring(cursor, m.start)));
      }
      final url = m.group(0)!;
      spans.add(TextSpan(
        text: url,
        style: const TextStyle(
          color: BrandConfig.primaryColor,
          decoration: TextDecoration.underline,
          decorationColor: BrandConfig.primaryColor,
        ),
        recognizer: TapGestureRecognizer()
          ..onTap = () {
            final uri = Uri.tryParse(url);
            if (uri != null) {
              unawaited(launchUrl(uri, mode: LaunchMode.externalApplication));
            }
          },
      ));
      cursor = m.end;
    }
    if (cursor < text.length) {
      spans.add(TextSpan(text: text.substring(cursor)));
    }
    return SelectableText.rich(
      TextSpan(
        style: TextStyle(fontSize: 14.5, height: 1.42, color: textColor),
        children: spans,
      ),
    );
  }

  Widget _buildMentionBar(List<String> candidates, FaDianBaoColors fdb) {
    if (candidates.isEmpty) return const SizedBox.shrink();
    return Container(
      width: double.infinity,
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 6),
      decoration: BoxDecoration(
        color: fdb.sidebarBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Wrap(
        spacing: 8,
        runSpacing: 6,
        crossAxisAlignment: WrapCrossAlignment.center,
        children: [
          Text('提及成员：',
              style: TextStyle(fontSize: 12, color: fdb.subtleText)),
          ...candidates.map(
            (name) => ActionChip(
              visualDensity: VisualDensity.compact,
              label: Text('@$name', style: const TextStyle(fontSize: 12)),
              onPressed: () => _insertMention(name),
            ),
          ),
        ],
      ),
    );
  }

  Widget _buildReplyBar(FaDianBaoColors fdb) {
    return Container(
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
            icon: const FdbIcon(FdbIconName.infoClose, size: 17),
            onPressed: () => setState(() => _replyingTo = null),
          ),
        ],
      ),
    );
  }

  Widget _buildEmojiBar(FaDianBaoColors fdb) {
    return Container(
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
                  _inputCtrl.selection =
                      TextSelection.collapsed(offset: _inputCtrl.text.length);
                },
                child: Padding(
                  padding: const EdgeInsets.all(6),
                  child: Text(e, style: const TextStyle(fontSize: 22)),
                ),
              ),
            )
            .toList(),
      ),
    );
  }

  Widget _buildMultiSelectBar(List<ChatMessage> allMsgs, FaDianBaoColors fdb) {
    final chosen =
        allMsgs.where((m) => _selectedMsgIds.contains(m.messageId)).toList();
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 10),
      decoration: BoxDecoration(
        color: fdb.sidebarBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        children: [
          Text(
            '已选择 ${chosen.length} 条消息',
            style: const TextStyle(fontWeight: FontWeight.w700),
          ),
          const Spacer(),
          FilledButton.icon(
            onPressed: chosen.isEmpty ? null : () => _forwardMessages(chosen),
            icon: const FdbIcon(FdbIconName.forward,
                size: 16, color: Colors.white),
            label: const Text('转发 / 合并转发'),
          ),
          const SizedBox(width: 8),
          OutlinedButton.icon(
            onPressed: chosen.isEmpty
                ? null
                : () async {
                    for (final m in chosen) {
                      await widget.manager.deleteMessageLocally(m);
                    }
                    setState(() {
                      _multiSelectMode = false;
                      _selectedMsgIds.clear();
                    });
                  },
            icon: const FdbIcon(FdbIconName.delete,
                size: 16, color: Colors.redAccent),
            label: const Text('本地移除'),
          ),
          const SizedBox(width: 8),
          TextButton(
            onPressed: () => setState(() {
              _multiSelectMode = false;
              _selectedMsgIds.clear();
            }),
            child: const Text('取消多选'),
          ),
        ],
      ),
    );
  }

  Widget _buildComposerBar(int pendingScheduledCount, FaDianBaoColors fdb) {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
      decoration: BoxDecoration(
        color: fdb.sidebarBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.end,
        children: [
          IconButton(
            tooltip: '表情',
            icon: FdbIcon(
              FdbIconName.inputSmile,
              size: 21,
              color: _showEmoji ? BrandConfig.primaryColor : null,
            ),
            onPressed: () => setState(() => _showEmoji = !_showEmoji),
          ),
          IconButton(
            tooltip: '发送图片（支持 Ctrl+V 粘贴 / 拖拽）',
            icon: const FdbIcon(FdbIconName.infoMediaPhoto, size: 20),
            onPressed: () => _pickAndSendFile(isImage: true),
          ),
          IconButton(
            tooltip: '发送文件',
            icon: const FdbIcon(FdbIconName.inputAttach, size: 20),
            onPressed: () => _pickAndSendFile(isImage: false),
          ),
          IconButton(
            tooltip: '常用话术模板',
            icon: const FdbIcon(FdbIconName.quickReply, size: 20),
            onPressed: _showQuickReplySheet,
          ),
          if (widget.conversation.isGroup)
            IconButton(
              tooltip: '发起群投票',
              icon: const FdbIcon(FdbIconName.poll, size: 20),
              onPressed: _openPollCreator,
            ),
          const SizedBox(width: 2),
          Expanded(
            child: Focus(
              onKeyEvent: (_, event) {
                if (event is KeyDownEvent) {
                  if (event.logicalKey == LogicalKeyboardKey.enter &&
                      !HardwareKeyboard.instance.isShiftPressed) {
                    _sendText();
                    return KeyEventResult.handled;
                  }
                  if (event.logicalKey == LogicalKeyboardKey.escape) {
                    setState(() {
                      _replyingTo = null;
                      _showEmoji = false;
                      _showSearch = false;
                      _mentionQuery = null;
                      _multiSelectMode = false;
                      _selectedMsgIds.clear();
                    });
                    return KeyEventResult.handled;
                  }
                  if (event.logicalKey == LogicalKeyboardKey.arrowUp &&
                      _inputCtrl.text.isEmpty) {
                    _editLastOwnMessage();
                    return KeyEventResult.handled;
                  }
                  if (event.logicalKey == LogicalKeyboardKey.keyV &&
                      (HardwareKeyboard.instance.isControlPressed ||
                          HardwareKeyboard.instance.isMetaPressed)) {
                    unawaited(_handlePasteShortcut());
                  }
                }
                return KeyEventResult.ignored;
              },
              child: TextField(
                controller: _inputCtrl,
                focusNode: _inputFocus,
                minLines: 1,
                maxLines: 5,
                decoration: InputDecoration(
                  hintText: _isRecording
                      ? '正在录音中... 点击右侧停止键发送'
                      : '输入消息（Enter 发送，↑ 编辑上条，Ctrl+V 贴图）...',
                  isDense: true,
                ),
              ),
            ),
          ),
          const SizedBox(width: 4),
          // Scheduled message button (with badge when queue has pending tasks)
          Tooltip(
            message: _inputCtrl.text.trim().isNotEmpty
                ? '定时发送当前输入内容'
                : '查看定时发送队列 ($pendingScheduledCount)',
            child: Stack(
              clipBehavior: Clip.none,
              children: [
                IconButton(
                  icon: FdbIcon(
                    FdbIconName.inputSchedule,
                    size: 20,
                    color: pendingScheduledCount > 0
                        ? BrandConfig.primaryColor
                        : null,
                  ),
                  onPressed: _openScheduleAction,
                ),
                if (pendingScheduledCount > 0)
                  Positioned(
                    right: 4,
                    top: 4,
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 4, vertical: 1),
                      decoration: BoxDecoration(
                        color: BrandConfig.primaryColor,
                        borderRadius: BorderRadius.circular(8),
                      ),
                      child: Text(
                        '$pendingScheduledCount',
                        style: const TextStyle(
                            color: Colors.white,
                            fontSize: 9.5,
                            fontWeight: FontWeight.w700),
                      ),
                    ),
                  ),
              ],
            ),
          ),
          IconButton(
            tooltip: _isRecording ? '停止并发送语音' : '录制语音消息',
            icon: FdbIcon(
              _isRecording
                  ? FdbIconName.inputRecordFilled
                  : FdbIconName.inputRecord,
              size: 20,
              color: _isRecording ? Colors.red : null,
            ),
            onPressed: _toggleVoiceRecord,
          ),
          const SizedBox(width: 4),
          FilledButton(
            onPressed: _sendText,
            style: FilledButton.styleFrom(
              padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 12),
              minimumSize: const Size(44, 44),
            ),
            child: const FdbIcon(FdbIconName.send,
                size: 18, color: Colors.white),
          ),
        ],
      ),
    );
  }
}
