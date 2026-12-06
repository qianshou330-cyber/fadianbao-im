import 'dart:async';
import 'dart:io';

import 'package:audioplayers/audioplayers.dart';
import 'package:desktop_drop/desktop_drop.dart';
import 'package:file_picker/file_picker.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:intl/intl.dart';
import 'package:pasteboard/pasteboard.dart';
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';
import 'package:record/record.dart';

import '../../core/accounts/account_manager.dart';
import '../../core/models/models.dart';
import '../../core/network/endpoint_router.dart';
import '../../core/storage/account_database.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../shell/tg_peer_avatar.dart';
import '../stickers/sticker_registry.dart';
import '../stickers/tg_emoji_sticker_panel.dart';
import '../stickers/tgs_sticker_view.dart';
import '../updater/update_service.dart';
import 'chat_wallpaper.dart';
import 'forward_dialog.dart';
import 'image_compressor.dart';
import 'image_lightbox.dart';
import 'poll_widgets.dart';
import 'scheduled_dialog.dart';
import 'tg_album_bubble.dart';
import 'tg_animations.dart';
import 'tg_bubble_shape.dart';
import 'tg_drag_drop_overlay.dart';
import 'tg_rich_text.dart';
import 'tg_send_files_dialog.dart';
import 'tg_spoiler_overlay.dart';

/// 1:1 Telegram Desktop & Android Chat Pane (v2.2.0):
/// - 54px minimalist top bar + live route failover indicator
/// - Dual-zone drag-and-drop overlay (Original File vs Compressed Album)
/// - Unified SendFilesBox + golden-ratio photo album + stardust spoiler
/// - 345px floating Emoji & `.tgs` animated sticker panel + bubbleless 192px stickers
/// - 12 official Telegram interactive animations + rich markdown/code blocks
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
  final _chatStackKey = GlobalKey();
  final Map<String, GlobalKey> _messageKeys = {};

  AudioPlayer? _audioPlayer;
  AudioRecorder? _audioRecorder;

  ChatMessage? _replyingTo;
  String _quotedSnippet = '';
  bool _showSearch = false;
  bool _showEmoji = false;
  bool _isRecording = false;
  bool _isDraggingFile = false;
  TgDropZone _activeDropZone = TgDropZone.photoCompressed;
  bool _showScrollToBottom = false;
  bool _hasInputText = false;
  bool _hasInputSelection = false;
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

  static const _reactionEmojis = ['👍', '❤️', '🔥', '😂', '🎉', '🙏', '👀'];

  bool get _isDesktop =>
      !kIsWeb && (Platform.isWindows || Platform.isLinux || Platform.isMacOS);

  @override
  void initState() {
    super.initState();
    _inputCtrl.text = widget.conversation.draftText;
    _hasInputText = _inputCtrl.text.trim().isNotEmpty;
    _inputCtrl.addListener(_onInputChanged);
    _scrollCtrl.addListener(_onScrollChanged);
  }

  @override
  void didUpdateWidget(covariant ChatPane oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.conversation.channelKey != widget.conversation.channelKey) {
      _draftTimer?.cancel();
      unawaited(widget.manager.saveDraft(oldWidget.conversation, _inputCtrl.text));
      _inputCtrl.removeListener(_onInputChanged);
      _inputCtrl.text = widget.conversation.draftText;
      _inputCtrl.selection =
          TextSelection.collapsed(offset: _inputCtrl.text.length);
      _hasInputText = _inputCtrl.text.trim().isNotEmpty;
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

  void toggleSearchBar({bool openOnly = false}) {
    setState(() {
      _showSearch = openOnly ? true : !_showSearch;
      if (!_showSearch) _searchCtrl.clear();
    });
  }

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
    final currentText = _inputCtrl.text;
    final nonEmpty = currentText.trim().isNotEmpty;
    final hasSel = _inputCtrl.selection.isValid &&
        !_inputCtrl.selection.isCollapsed;
    if (nonEmpty != _hasInputText || hasSel != _hasInputSelection) {
      setState(() {
        _hasInputText = nonEmpty;
        _hasInputSelection = hasSel;
      });
    }

    _draftTimer?.cancel();
    final conv = widget.conversation;
    _draftTimer = Timer(const Duration(milliseconds: 300), () {
      if (mounted) {
        unawaited(widget.manager.saveDraft(conv, currentText));
      }
    });

    if (widget.conversation.isGroup) {
      final sel = _inputCtrl.selection;
      final cursor = sel.isValid ? sel.baseOffset : currentText.length;
      final before = cursor >= 0 && cursor <= currentText.length
          ? currentText.substring(0, cursor)
          : '';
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

  Future<void> _sendText({bool isSilent = false}) async {
    final text = _inputCtrl.text.trim();
    if (text.isEmpty) return;
    _draftTimer?.cancel();
    _inputCtrl.clear();
    final reply = _replyingTo;
    final quote = _quotedSnippet;
    setState(() {
      _replyingTo = null;
      _quotedSnippet = '';
      _mentionQuery = null;
      _hasInputText = false;
      _hasInputSelection = false;
    });
    await widget.manager.sendMessage(
      conv: widget.conversation,
      text: text,
      replyTo: reply,
      quotedSnippet: quote,
      isSilent: isSilent,
    );
    _scrollToBottom();
  }

  void _scrollToBottom() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (_scrollCtrl.hasClients) {
        _scrollCtrl.animateTo(
          _scrollCtrl.position.maxScrollExtent + 180,
          duration: const Duration(milliseconds: 220),
          curve: Curves.easeOut,
        );
      }
    });
  }

  Future<void> _openUnifiedSendFilesDialog(
    List<File> files, {
    required SendImageQuality initialQuality,
  }) async {
    final existing = files.where((f) => f.existsSync()).toList();
    if (existing.isEmpty || !mounted) return;

    final result = await TgSendFilesDialog.show(
      context,
      files: existing,
      targetTitle: widget.conversation.title,
      initialQuality: initialQuality,
      initialGroupAlbum: widget.manager.preferredGroupAlbum,
    );
    if (result == null || !mounted) return;

    await widget.manager.sendMediaBatch(
      conv: widget.conversation,
      result: result,
    );
    _scrollToBottom();
    if (mounted) {
      final modeLabel = result.quality == SendImageQuality.originalFile
          ? '已按原图/无损文件发送 ${result.entries.length} 项'
          : (result.groupAsAlbum
              ? '已合并发送 ${result.entries.length} 张相册图片'
              : '已发送 ${result.entries.length} 项媒体');
      TgAnimatedToast.show(
        context,
        modeLabel,
        tgsAsset: StickerRegistry.toastForward,
        animate: widget.manager.animationsEnabled,
      );
    }
  }

  Future<void> _handlePasteShortcut() async {
    try {
      // 1. Explorer Ctrl+C multiple files / images -> Ctrl+V opens TgSendFilesDialog!
      final copiedPaths = await Pasteboard.files();
      if (copiedPaths.isNotEmpty && mounted) {
        final files = copiedPaths.map(File.new).where((f) => f.existsSync()).toList();
        if (files.isNotEmpty) {
          await _openUnifiedSendFilesDialog(
            files,
            initialQuality: widget.manager.preferredImageQuality,
          );
          return;
        }
      }

      // 2. Screenshot bitmap in clipboard -> opens TgSendFilesDialog!
      final imgBytes = await Pasteboard.image;
      if (imgBytes != null && imgBytes.isNotEmpty && mounted) {
        final dir = await getTemporaryDirectory();
        final file = File(p.join(
            dir.path, 'fdb_paste_${DateTime.now().millisecondsSinceEpoch}.png'));
        await file.writeAsBytes(imgBytes);
        await _openUnifiedSendFilesDialog(
          [file],
          initialQuality: widget.manager.preferredImageQuality,
        );
      }
    } catch (_) {}
  }

  Future<void> _handleDroppedFiles(
    List<DropItem> items, {
    required TgDropZone zone,
  }) async {
    final files = <File>[];
    for (final item in items) {
      if (item.path.isEmpty) continue;
      final f = File(item.path);
      if (f.existsSync()) files.add(f);
    }
    if (files.isEmpty) return;

    final hasImages = files.any((f) => ImageCompressor.isImagePath(f.path));
    final initialQuality = (!hasImages || zone == TgDropZone.fileOriginal)
        ? SendImageQuality.originalFile
        : (widget.manager.preferredImageQuality == SendImageQuality.originalFile
            ? SendImageQuality.standard1280
            : widget.manager.preferredImageQuality);

    await _openUnifiedSendFilesDialog(files, initialQuality: initialQuality);
  }

  Future<void> _pickAndSendFile({required bool isImage}) async {
    try {
      final picked = await FilePicker.pickFiles(
        type: isImage ? FileType.image : FileType.any,
      );
      if (picked.isEmpty) return;
      final files = picked
          .where((pf) => pf.path != null)
          .map((pf) => File(pf.path!))
          .where((f) => f.existsSync())
          .toList();
      if (files.isEmpty) return;

      await _openUnifiedSendFilesDialog(
        files,
        initialQuality: isImage
            ? widget.manager.preferredImageQuality
            : SendImageQuality.originalFile,
      );
    } catch (e) {
      if (mounted) {
        TgAnimatedToast.show(
          context,
          '选择附件失败：$e',
          animate: widget.manager.animationsEnabled,
        );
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

  Future<void> _promptPartialQuote(ChatMessage msg) async {
    final ctrl = TextEditingController(
      text: msg.text.length > 60 ? msg.text.substring(0, 60) : msg.text,
    );
    final snippet = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('引用局部消息片段'),
        content: TextField(
          controller: ctrl,
          autofocus: true,
          maxLines: 3,
          decoration: const InputDecoration(
            labelText: '编辑或保留要精准引用的片段文字',
          ),
        ),
        actions: [
          TextButton(
              onPressed: () => Navigator.pop(ctx), child: const Text('取消')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, ctrl.text.trim()),
            child: const Text('引用回复'),
          ),
        ],
      ),
    );
    if (snippet != null && snippet.isNotEmpty && mounted) {
      setState(() {
        _replyingTo = msg;
        _quotedSnippet = snippet;
      });
      _inputFocus.requestFocus();
    }
  }

  Future<void> _showMessageMenu(ChatMessage msg, Offset? globalPos) async {
    final session = widget.manager.activeSession;
    if (session == null) return;
    final isMine = msg.fromUid == session.profile.uid;
    final canRecall = isMine || session.profile.isAdmin;

    final menuItems = <TgContextMenuItem>[
      const TgContextMenuItem(
          value: 'reply', label: '引用回复', icon: FdbIconName.reply),
      if (msg.msgType == MsgTypes.text && msg.text.isNotEmpty && !msg.isRedacted)
        const TgContextMenuItem(
            value: 'quote', label: '引用局部片段', icon: FdbIconName.quickReply),
      const TgContextMenuItem(
          value: 'forward', label: '转发消息', icon: FdbIconName.forward),
      const TgContextMenuItem(
          value: 'pin', label: '置顶到会话顶部', icon: FdbIconName.pin),
      const TgContextMenuItem(
          value: 'multiselect', label: '多选消息', icon: FdbIconName.select),
      const TgContextMenuItem(
          value: 'copy', label: '复制文本', icon: FdbIconName.copy),
      if (isMine && msg.msgType == MsgTypes.text && !msg.isRecalled)
        const TgContextMenuItem(
            value: 'edit', label: '编辑消息', icon: FdbIconName.edit),
      if (canRecall && !msg.isRecalled)
        const TgContextMenuItem(
          value: 'recall',
          label: '撤回（触发防撤回留存）',
          icon: FdbIconName.shield,
          color: Colors.orange,
        ),
      const TgContextMenuItem(
        value: 'delete_local',
        label: '仅从本地移除',
        icon: FdbIconName.delete,
        color: Colors.redAccent,
      ),
    ];

    final box = Overlay.of(context).context.findRenderObject() as RenderBox;
    final pos = globalPos ?? box.size.center(Offset.zero);
    final action = await TgContextMenuOverlay.show(
      context,
      globalPosition: pos,
      reactionEmojis: _reactionEmojis,
      items: menuItems,
    );
    if (!mounted || action == null) return;
    if (action.startsWith('react:')) {
      final emoji = action.substring(6);
      if (widget.manager.animationsEnabled) {
        TgReactionBurstOverlay.show(context, origin: pos, emoji: emoji);
      }
      await widget.manager.toggleReaction(msg, emoji);
      return;
    }
    switch (action) {
      case 'reply':
        setState(() {
          _replyingTo = msg;
          _quotedSnippet = '';
        });
        _inputFocus.requestFocus();
        break;
      case 'quote':
        await _promptPartialQuote(msg);
        break;
      case 'forward':
        await _forwardMessages([msg]);
        break;
      case 'pin':
        await widget.manager.pinMessage(widget.conversation, msg);
        if (mounted) {
          TgAnimatedToast.show(
            context,
            '已置顶消息到会话顶部',
            tgsAsset: StickerRegistry.toastPin,
            animate: widget.manager.animationsEnabled,
          );
        }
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
          TgAnimatedToast.show(
            context,
            '已复制到剪贴板',
            tgsAsset: StickerRegistry.toastCopy,
            animate: widget.manager.animationsEnabled,
          );
        }
        break;
      case 'edit':
        await _showEditDialog(msg);
        break;
      case 'recall':
        await widget.manager.recallMessage(msg);
        if (mounted) {
          TgAnimatedToast.show(
            context,
            '已撤回：根据防撤回策略，本地已留存原文',
            tgsAsset: StickerRegistry.toastDelete,
            animate: widget.manager.animationsEnabled,
          );
        }
        break;
      case 'delete_local':
        await widget.manager.deleteMessageLocally(msg);
        if (mounted) {
          TgAnimatedToast.show(
            context,
            '已从本地移除该消息',
            tgsAsset: StickerRegistry.toastDelete,
            animate: widget.manager.animationsEnabled,
          );
        }
        break;
    }
  }

  Future<void> _showQuickReplySheet() async {
    final fdb = context.fdbColors;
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
                  leading: FdbIcon(FdbIconName.quickReply,
                      size: 19, color: fdb.accent),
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

    final routeState = widget.manager.routeEngine.healthState;
    final animOn = widget.manager.animationsEnabled;

    Widget body = Column(
      children: [
        _buildTgHeader(fdb),
        // Live Anti-DDoS / Failover slim banner (only visible while switching/reconnecting)
        AnimatedSize(
          duration: const Duration(milliseconds: 200),
          curve: Curves.easeOutCubic,
          child: routeState == RouteHealthState.healthy
              ? const SizedBox.shrink()
              : Container(
                  key: const Key('tg_route_status_bar'),
                  height: 30,
                  width: double.infinity,
                  padding: const EdgeInsets.symmetric(horizontal: 14),
                  color: routeState == RouteHealthState.offline
                      ? Colors.red.shade700
                      : fdb.accent,
                  child: Row(
                    mainAxisAlignment: MainAxisAlignment.center,
                    children: [
                      const SizedBox(
                        width: 12,
                        height: 12,
                        child: CircularProgressIndicator(
                          strokeWidth: 1.8,
                          valueColor:
                              AlwaysStoppedAnimation<Color>(Colors.white),
                        ),
                      ),
                      const SizedBox(width: 8),
                      Flexible(
                        child: Text(
                          widget.manager.routeEngine.statusDetail.isNotEmpty
                              ? widget.manager.routeEngine.statusDetail
                              : routeState.label,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: const TextStyle(
                            color: Colors.white,
                            fontSize: 12,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
        ),
        if (widget.manager.recalledOnlyFilter)
          Container(
            height: 32,
            padding: const EdgeInsets.symmetric(horizontal: 14),
            color: fdb.recalledBannerBg,
            child: Row(
              children: [
                FdbIcon(FdbIconName.shield,
                    size: 14, color: fdb.recalledBannerText),
                const SizedBox(width: 6),
                Expanded(
                  child: Text(
                    '当前仅显示本会话防撤回留存消息',
                    style: TextStyle(
                      fontSize: 12,
                      fontWeight: FontWeight.w600,
                      color: fdb.recalledBannerText,
                    ),
                  ),
                ),
                TextButton(
                  style: TextButton.styleFrom(
                    visualDensity: VisualDensity.compact,
                    padding: const EdgeInsets.symmetric(horizontal: 8),
                  ),
                  onPressed: widget.manager.toggleRecalledOnlyFilter,
                  child: const Text('退出筛选', style: TextStyle(fontSize: 12)),
                ),
              ],
            ),
          ),
        AnimatedSize(
          duration: const Duration(milliseconds: 180),
          curve: Curves.easeOutCubic,
          child: !_showSearch
              ? const SizedBox.shrink()
              : Container(
                  height: 44,
                  padding: const EdgeInsets.symmetric(horizontal: 14),
                  decoration: BoxDecoration(
                    color: fdb.sidebarBg,
                    border:
                        Border(bottom: BorderSide(color: fdb.dividerColor)),
                  ),
                  child: Row(
                    children: [
                      FdbIcon(FdbIconName.search,
                          size: 17, color: fdb.subtleText),
                      const SizedBox(width: 10),
                      Expanded(
                        child: TextField(
                          controller: _searchCtrl,
                          autofocus: true,
                          style: const TextStyle(fontSize: 13.5),
                          decoration: InputDecoration(
                            hintText: '搜索当前会话内的消息或文件名...',
                            hintStyle: TextStyle(color: fdb.subtleText),
                            border: InputBorder.none,
                            enabledBorder: InputBorder.none,
                            focusedBorder: InputBorder.none,
                            filled: false,
                            isDense: true,
                          ),
                          onChanged: (_) => setState(() {}),
                        ),
                      ),
                      IconButton(
                        icon: FdbIcon(FdbIconName.clear,
                            size: 16, color: fdb.subtleText),
                        onPressed: () {
                          setState(() {
                            _searchCtrl.clear();
                            _showSearch = false;
                          });
                        },
                      ),
                    ],
                  ),
                ),
        ),

        // Pinned Message Banner
        if (widget.conversation.hasPinnedMessage) _buildPinnedBanner(fdb),

        // Message List + Wallpaper + Scroll FAB + Floating 345px Sticker Panel + Dual-Zone Drag Overlay
        Expanded(
          child: ChatWallpaper(
            preset: widget.manager.wallpaperPreset,
            customImagePath: widget.manager.customWallpaperPath,
            child: Stack(
              key: _chatStackKey,
              children: [
                msgs.isEmpty
                    ? Center(
                        child: widget.manager.recalledOnlyFilter
                            ? Container(
                                padding: const EdgeInsets.symmetric(
                                    horizontal: 16, vertical: 8),
                                decoration: BoxDecoration(
                                  color: fdb.servicePillBg,
                                  borderRadius: BorderRadius.circular(16),
                                ),
                                child: const Text(
                                  '本会话暂无已撤回留存的消息',
                                  style: TextStyle(
                                    color: Colors.white,
                                    fontSize: 13,
                                    fontWeight: FontWeight.w500,
                                  ),
                                ),
                              )
                            : InkWell(
                                borderRadius: BorderRadius.circular(16),
                                onTap: () async {
                                  await widget.manager.sendSticker(
                                    conv: widget.conversation,
                                    sticker: StickerRegistry.dailyPack.items.first,
                                  );
                                  _scrollToBottom();
                                },
                                child: Container(
                                  padding: const EdgeInsets.symmetric(
                                      horizontal: 22, vertical: 16),
                                  decoration: BoxDecoration(
                                    color: fdb.servicePillBg,
                                    borderRadius: BorderRadius.circular(16),
                                  ),
                                  child: Column(
                                    mainAxisSize: MainAxisSize.min,
                                    children: [
                                      TgsStickerView(
                                        assetPath: StickerRegistry.greetingTgs,
                                        size: 120,
                                        animate: animOn &&
                                            widget.manager.loopAnimatedStickers,
                                        fallbackEmoji: '👋',
                                      ),
                                      const SizedBox(height: 8),
                                      const Text(
                                        '暂无消息 · 点击发送打招呼动态贴纸 👋',
                                        style: TextStyle(
                                          color: Colors.white,
                                          fontSize: 13,
                                          fontWeight: FontWeight.w600,
                                        ),
                                      ),
                                    ],
                                  ),
                                ),
                              ),
                      )
                    : ListView.builder(
                        controller: _scrollCtrl,
                        padding: const EdgeInsets.fromLTRB(12, 10, 12, 14),
                        itemCount: msgs.length,
                        itemBuilder: (ctx, i) {
                          final m = msgs[i];
                          final prev = i > 0 ? msgs[i - 1] : null;
                          final next = i < msgs.length - 1 ? msgs[i + 1] : null;
                          final isMine = m.fromUid == session?.profile.uid;

                          final showDateHeader = prev == null ||
                              !_isSameDay(prev.createdAt, m.createdAt);
                          final groupedWithPrev = !showDateHeader &&
                              prev.fromUid == m.fromUid &&
                              m.createdAt.difference(prev.createdAt).inMinutes <
                                  2 &&
                              !m.isRecalled &&
                              !prev.isRecalled;
                          final groupedWithNext = next != null &&
                              _isSameDay(next.createdAt, m.createdAt) &&
                              next.fromUid == m.fromUid &&
                              next.createdAt.difference(m.createdAt).inMinutes <
                                  2 &&
                              !m.isRecalled &&
                              !next.isRecalled;

                          final itemKey = _messageKeys.putIfAbsent(
                              m.messageId, () => GlobalKey());

                          return Column(
                            key: itemKey,
                            children: [
                              if (showDateHeader)
                                _buildDatePill(m.createdAt, fdb),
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

                // Animated Floating Scroll-to-Bottom Button (exact TG circular 40px button)
                Positioned(
                  right: 16,
                  bottom: 14,
                  child: IgnorePointer(
                    ignoring: !_showScrollToBottom,
                    child: AnimatedScale(
                      scale: _showScrollToBottom ? 1.0 : 0.72,
                      duration: const Duration(milliseconds: 180),
                      curve: Curves.easeOutCubic,
                      child: AnimatedOpacity(
                        opacity: _showScrollToBottom ? 1.0 : 0.0,
                        duration: const Duration(milliseconds: 180),
                        child: Material(
                          elevation: 3,
                          shape: const CircleBorder(),
                          color: fdb.sidebarBg,
                          child: InkWell(
                            customBorder: const CircleBorder(),
                            onTap: _scrollToBottom,
                            child: SizedBox(
                              width: 40,
                              height: 40,
                              child: Center(
                                child: FdbIcon(
                                  FdbIconName.historyDown,
                                  size: 19,
                                  color: fdb.subtleText,
                                ),
                              ),
                            ),
                          ),
                        ),
                      ),
                    ),
                  ),
                ),

                // 1:1 Official 345px Floating Emoji & `.tgs` Animated Sticker Panel (200ms bottom-right scale!)
                if (_showEmoji)
                  Positioned(
                    right: 10,
                    bottom: 8,
                    child: TweenAnimationBuilder<double>(
                      tween: Tween(begin: 0.0, end: 1.0),
                      duration: Duration(milliseconds: animOn ? 200 : 1),
                      curve: Curves.easeOutCubic,
                      builder: (ctx, t, child) => Opacity(
                        opacity: t,
                        child: Transform.scale(
                          alignment: Alignment.bottomRight,
                          scale: 0.88 + 0.12 * t,
                          child: child,
                        ),
                      ),
                      child: TgEmojiStickerPanel(
                        customPacks: widget.manager.customStickerPacks,
                        recentStickerIds: widget.manager.recentStickerIds,
                        favoriteStickerIds: widget.manager.favoriteStickerIds,
                        animationsEnabled: animOn,
                        onClose: () => setState(() => _showEmoji = false),
                        onSelectEmoji: (e) {
                          _inputCtrl.text = '${_inputCtrl.text}$e';
                          _inputCtrl.selection = TextSelection.collapsed(
                              offset: _inputCtrl.text.length);
                        },
                        onSelectSticker: (st) async {
                          setState(() => _showEmoji = false);
                          await widget.manager.sendSticker(
                            conv: widget.conversation,
                            sticker: st,
                          );
                          _scrollToBottom();
                        },
                        onToggleFavorite: (st) async {
                          await widget.manager.toggleFavoriteSticker(st);
                          if (context.mounted) {
                            TgAnimatedToast.show(
                              context,
                              widget.manager.favoriteStickerIds.contains(st.id)
                                  ? '已收藏该动态贴纸'
                                  : '已取消收藏贴纸',
                              tgsAsset: StickerRegistry.toastSaved,
                              animate: animOn,
                            );
                          }
                        },
                        onImportCustomSticker: (file, emoji) async {
                          final imported = await widget.manager
                              .importCustomSticker(file, emoji: emoji);
                          if (imported != null && context.mounted) {
                            TgAnimatedToast.show(
                              context,
                              '已导入自定义贴纸 ${imported.fileName}',
                              tgsAsset: StickerRegistry.toastSaved,
                              animate: animOn,
                            );
                          }
                        },
                      ),
                    ),
                  ),

                // 1:1 Official Dual-Zone Drag & Drop Overlay (Original File vs Compressed Album!)
                if (_isDraggingFile)
                  Positioned.fill(
                    child: TgDragDropOverlay(activeZone: _activeDropZone),
                  ),
              ],
            ),
          ),
        ),

        // @ Mention Popup
        if (_mentionQuery != null && widget.conversation.isGroup)
          _buildMentionBar(_mentionCandidates(allMsgs), fdb),

        // Smooth Animated Reply / Partial Quote Bar
        AnimatedSize(
          duration: const Duration(milliseconds: 170),
          curve: Curves.easeOutCubic,
          child: _replyingTo == null
              ? const SizedBox.shrink()
              : _buildReplyBar(fdb),
        ),

        // Floating Rich Text Format Toolbar when text is selected in compose box
        if (_hasInputSelection && !_multiSelectMode) _buildFormatBar(fdb),

        // Multi-Select Batch Bar OR 1:1 46px Flat Borderless Telegram Compose Bar
        if (_multiSelectMode)
          _buildMultiSelectBar(allMsgs, fdb)
        else
          _buildTgComposerBar(pendingScheduled.length, fdb),
      ],
    );

    if (_isDesktop) {
      body = DropTarget(
        onDragEntered: (d) {
          final box =
              _chatStackKey.currentContext?.findRenderObject() as RenderBox?;
          final h = box?.size.height ?? 600.0;
          setState(() {
            _isDraggingFile = true;
            _activeDropZone =
                TgDragDropOverlay.zoneForPosition(d.localPosition.dy, h);
          });
        },
        onDragUpdated: (d) {
          final box =
              _chatStackKey.currentContext?.findRenderObject() as RenderBox?;
          final h = box?.size.height ?? 600.0;
          final nextZone =
              TgDragDropOverlay.zoneForPosition(d.localPosition.dy, h);
          if (nextZone != _activeDropZone) {
            setState(() => _activeDropZone = nextZone);
          }
        },
        onDragExited: (_) => setState(() => _isDraggingFile = false),
        onDragDone: (details) {
          final dropZone = _activeDropZone;
          setState(() => _isDraggingFile = false);
          unawaited(_handleDroppedFiles(details.files, zone: dropZone));
        },
        child: body,
      );
    }

    return body;
  }

  /// 1:1 Official Telegram Desktop `54px` minimalist Top Bar (exact 3 icons right).
  Widget _buildTgHeader(FaDianBaoColors fdb) {
    final conv = widget.conversation;
    final isMobile = widget.onBackMobile != null;

    return Container(
      height: 54,
      padding: EdgeInsets.only(left: isMobile ? 4 : 16, right: 6),
      decoration: BoxDecoration(
        color: fdb.sidebarBg,
        border: Border(bottom: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        children: [
          if (isMobile) ...[
            IconButton(
              icon: const FdbIcon(FdbIconName.infoBack, size: 20),
              onPressed: widget.onBackMobile,
            ),
            TgPeerAvatar.fromConversation(conv, size: 36),
            const SizedBox(width: 10),
          ],
          Expanded(
            child: InkWell(
              hoverColor: Colors.transparent,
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
                            fontSize: 14.5,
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
                        : (conv.isGroup ? '${conv.memberCount} 位成员' : '在线'),
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(fontSize: 12, color: fdb.subtleText),
                  ),
                ],
              ),
            ),
          ),
          IconButton(
            tooltip: '会话内搜索 (Ctrl+F)',
            icon: FdbIcon(
              _showSearch ? FdbIconName.clear : FdbIconName.search,
              size: 19,
              color: _showSearch ? fdb.accent : fdb.subtleText,
            ),
            onPressed: () => toggleSearchBar(),
          ),
          if (widget.onToggleInfoDrawer != null)
            IconButton(
              key: const Key('toggle_info_drawer_btn'),
              tooltip: '资料与共享媒体面板',
              icon: FdbIcon(
                FdbIconName.info,
                size: 19,
                color: widget.infoDrawerOpen ? fdb.accent : fdb.subtleText,
              ),
              onPressed: widget.onToggleInfoDrawer,
            ),
          PopupMenuButton<String>(
            tooltip: '更多会话选项',
            icon: Icon(Icons.more_vert_rounded,
                size: 20, color: fdb.subtleText),
            onSelected: (v) {
              switch (v) {
                case 'recalled':
                  widget.manager.toggleRecalledOnlyFilter();
                  break;
                case 'mute':
                  widget.manager.toggleMuteConversation(conv);
                  break;
                case 'export_html':
                  _exportChat('html');
                  break;
                case 'export_txt':
                  _exportChat('txt');
                  break;
                case 'export_json':
                  _exportChat('json');
                  break;
              }
            },
            itemBuilder: (_) => [
              PopupMenuItem(
                value: 'recalled',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(
                    FdbIconName.shield,
                    size: 17,
                    color: widget.manager.recalledOnlyFilter
                        ? Colors.amber.shade700
                        : null,
                  ),
                  title: Text(widget.manager.recalledOnlyFilter
                      ? '显示全部消息'
                      : '仅查看防撤回留存消息'),
                ),
              ),
              PopupMenuItem(
                value: 'mute',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(
                      conv.isMuted ? FdbIconName.unmute : FdbIconName.mute,
                      size: 17),
                  title: Text(conv.isMuted ? '开启消息提醒' : '静音此会话'),
                ),
              ),
              const PopupMenuDivider(),
              const PopupMenuItem(
                value: 'export_html',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.exportChat, size: 17),
                  title: Text('导出聊天记录 (HTML)'),
                ),
              ),
              const PopupMenuItem(
                value: 'export_txt',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.file, size: 17),
                  title: Text('导出聊天记录 (TXT)'),
                ),
              ),
              const PopupMenuItem(
                value: 'export_json',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.download, size: 17),
                  title: Text('导出聊天记录 (JSON)'),
                ),
              ),
            ],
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
          height: 46,
          padding: const EdgeInsets.symmetric(horizontal: 14),
          decoration: BoxDecoration(
            border: Border(bottom: BorderSide(color: fdb.dividerColor)),
          ),
          child: Row(
            children: [
              Container(
                width: 2.5,
                height: 28,
                decoration: BoxDecoration(
                  color: fdb.accent,
                  borderRadius: BorderRadius.circular(2),
                ),
              ),
              const SizedBox(width: 10),
              Expanded(
                child: Column(
                  mainAxisAlignment: MainAxisAlignment.center,
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text(
                      '置顶消息',
                      style: TextStyle(
                        fontSize: 12,
                        fontWeight: FontWeight.w700,
                        color: fdb.accent,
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
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 10),
      child: Center(
        child: Container(
          padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 3.5),
          decoration: BoxDecoration(
            color: fdb.servicePillBg,
            borderRadius: BorderRadius.circular(14),
          ),
          child: Text(
            _formatDayLabel(dt),
            style: const TextStyle(
              fontSize: 12,
              fontWeight: FontWeight.w600,
              color: Colors.white,
            ),
          ),
        ),
      ),
    );
  }

  void _handleDoubleTapBubble(ChatMessage m) {
    if (m.isRecalled && m.isRedacted) return;
    if (widget.manager.doubleClickAction == DoubleClickBubbleAction.reply) {
      setState(() {
        _replyingTo = m;
        _quotedSnippet = '';
      });
      _inputFocus.requestFocus();
    } else {
      unawaited(widget.manager.toggleReaction(m, '❤️'));
    }
  }

  void _openChatGalleryAt(ChatMessage clickedMsg, {int albumIndex = 0}) {
    final allMsgs = widget.manager.activeMessages;
    final entries = <LightboxMediaEntry>[];
    var targetIdx = 0;

    for (final msg in allMsgs) {
      if (msg.isRedacted) continue;
      if (msg.msgType == MsgTypes.image &&
          (msg.localPath.isNotEmpty || msg.mediaUrl.isNotEmpty)) {
        if (msg.messageId == clickedMsg.messageId) {
          targetIdx = entries.length;
        }
        entries.add(LightboxMediaEntry(
          localPath: msg.localPath,
          imageUrl: msg.mediaUrl,
          title: msg.fileName.isNotEmpty ? msg.fileName : '图片预览',
          caption: msg.text,
          fileSize: msg.fileSize,
        ));
      } else if (msg.msgType == MsgTypes.album && msg.albumItems.isNotEmpty) {
        for (var i = 0; i < msg.albumItems.length; i++) {
          final item = msg.albumItems[i];
          if (msg.messageId == clickedMsg.messageId && i == albumIndex) {
            targetIdx = entries.length;
          }
          entries.add(LightboxMediaEntry(
            localPath: item.localPath,
            imageUrl: item.mediaUrl,
            title: item.fileName.isNotEmpty ? item.fileName : '相册图片 ${i + 1}',
            caption: msg.text,
            fileSize: item.fileSize,
          ));
        }
      }
    }

    if (entries.isEmpty) return;
    unawaited(ImageLightboxDialog.show(
      context,
      gallery: entries,
      initialIndex: targetIdx,
    ));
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
    final animOn = widget.manager.animationsEnabled;
    final isFreshMessage =
        DateTime.now().difference(m.createdAt).inSeconds.abs() <= 2;

    Widget rowContent = Row(
      mainAxisAlignment:
          isMine ? MainAxisAlignment.end : MainAxisAlignment.start,
      crossAxisAlignment: CrossAxisAlignment.end,
      children: [
        if (_multiSelectMode)
          Padding(
            padding: const EdgeInsets.only(right: 6, bottom: 4),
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
        // Group peer avatar at bottom-left of last bubble in group (exact TG Desktop!)
        if (!isMine && widget.conversation.isGroup) ...[
          if (isLastInGroup)
            TgPeerAvatar(
              seedId: m.fromUid,
              displayName: m.fromName.isNotEmpty ? m.fromName : m.fromUid,
              size: 32,
            )
          else
            const SizedBox(width: 32),
          const SizedBox(width: 4),
        ],
        if (isMine && isHovered && _isDesktop) _buildHoverToolbar(m, fdb),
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
        if (!isMine && isHovered && _isDesktop) _buildHoverToolbar(m, fdb),
      ],
    );

    if (_multiSelectMode) {
      rowContent = InkWell(
        borderRadius: BorderRadius.circular(10),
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
                ? fdb.accent.withValues(alpha: 0.14)
                : Colors.transparent,
            borderRadius: BorderRadius.circular(10),
          ),
          child: rowContent,
        ),
      );
    } else {
      rowContent = TgSwipeToReply(
        enabled: animOn,
        onReply: () {
          setState(() {
            _replyingTo = m;
            _quotedSnippet = '';
          });
          _inputFocus.requestFocus();
        },
        child: rowContent,
      );
    }

    return TgMessageEntrance(
      key: ValueKey('entrance_${m.messageId}'),
      animate: animOn && isFreshMessage,
      isMine: isMine,
      child: MouseRegion(
        onEnter: (_) => setState(() => _hoveredMsgId = m.messageId),
        onExit: (_) {
          if (_hoveredMsgId == m.messageId) {
            setState(() => _hoveredMsgId = null);
          }
        },
        child: Padding(
          padding: EdgeInsets.only(bottom: isLastInGroup ? 8 : 2.5),
          child: rowContent,
        ),
      ),
    );
  }

  Widget _buildHoverToolbar(ChatMessage m, FaDianBaoColors fdb) {
    return Container(
      margin: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 2),
      decoration: BoxDecoration(
        color: fdb.sidebarBg.withValues(alpha: 0.96),
        borderRadius: BorderRadius.circular(16),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: 0.10),
            blurRadius: 6,
            offset: const Offset(0, 1),
          ),
        ],
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _hoverActionBtn(
            tooltip: '点赞 👍',
            onTap: () => widget.manager.toggleReaction(m, '👍'),
            child: const Text('👍', style: TextStyle(fontSize: 13.5)),
          ),
          _hoverActionBtn(
            tooltip: '回复',
            onTap: () {
              setState(() {
                _replyingTo = m;
                _quotedSnippet = '';
              });
              _inputFocus.requestFocus();
            },
            child: FdbIcon(FdbIconName.reply, size: 14, color: fdb.subtleText),
          ),
          _hoverActionBtn(
            tooltip: '转发',
            onTap: () => _forwardMessages([m]),
            child:
                FdbIcon(FdbIconName.forward, size: 14, color: fdb.subtleText),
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
          padding: const EdgeInsets.all(4.5),
          child: child,
        ),
      ),
    );
  }

  Widget _buildStickerBubble(
    ChatMessage m, {
    required bool isMine,
    required bool isHighlighted,
    required FaDianBaoColors fdb,
  }) {
    final animOn = widget.manager.animationsEnabled;
    final loopStickers = widget.manager.loopAnimatedStickers;
    final meta = m.stickerMeta;
    final st = meta != null ? StickerItem.fromJson(meta) : null;
    final registryMatch = st != null ? StickerRegistry.findById(st.id) : null;
    final resolvedAsset = (st?.assetPath.isNotEmpty ?? false)
        ? st!.assetPath
        : (registryMatch?.assetPath ?? '');
    final resolvedLocal = (st?.localPath.isNotEmpty ?? false)
        ? st!.localPath
        : m.localPath;
    final resolvedUrl = (st?.mediaUrl.isNotEmpty ?? false)
        ? st!.mediaUrl
        : m.mediaUrl;
    final resolvedFormat = st?.format ?? 'tgs';
    final resolvedEmoji = st?.emoji ?? '✨';

    return Container(
      key: ValueKey('sticker_bubble_${m.messageId}'),
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: isHighlighted
          ? BoxDecoration(
              borderRadius: BorderRadius.circular(14),
              border: Border.all(color: fdb.accent, width: 1.8),
            )
          : null,
      child: Stack(
        alignment: isMine ? Alignment.bottomRight : Alignment.bottomLeft,
        children: [
          Padding(
            padding: const EdgeInsets.only(bottom: 6),
            child: TgsStickerView(
              assetPath: resolvedAsset,
              localPath: resolvedLocal,
              mediaUrl: resolvedUrl,
              format: resolvedFormat,
              fallbackEmoji: resolvedEmoji,
              size: 184,
              animate: animOn && loopStickers,
              repeat: loopStickers,
              playOnceOnTap: true,
            ),
          ),
          // 1:1 Official translucent dark pill timestamp on bubbleless sticker
          Positioned(
            right: 4,
            bottom: 2,
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 7, vertical: 2),
              decoration: BoxDecoration(
                color: Colors.black.withValues(alpha: 0.44),
                borderRadius: BorderRadius.circular(10),
              ),
              child: _buildMetaRow(m, isMine, Colors.white),
            ),
          ),
        ],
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
    final bg = m.isRecalled
        ? fdb.recalledBannerBg
        : (isMine ? fdb.outgoingBubble : fdb.incomingBubble);
    final textColor = isMine ? fdb.outgoingBubbleText : fdb.incomingBubbleText;
    final metaColor = isMine ? fdb.outgoingMetaFg : fdb.incomingMetaFg;
    final myUid = widget.manager.activeSession?.profile.uid ?? '';
    final animOn = widget.manager.animationsEnabled;
    final isSticker =
        m.msgType == MsgTypes.sticker && !m.isRedacted && !m.isRecalled;
    final isInlineText = m.msgType == MsgTypes.text &&
        !m.isRedacted &&
        !m.text.contains('```');

    return GestureDetector(
      onDoubleTap: _multiSelectMode ? null : () => _handleDoubleTapBubble(m),
      onSecondaryTapDown: (d) => _showMessageMenu(m, d.globalPosition),
      onLongPressStart: (d) => _showMessageMenu(m, d.globalPosition),
      child: Column(
        crossAxisAlignment:
            isMine ? CrossAxisAlignment.end : CrossAxisAlignment.start,
        children: [
          if (isSticker)
            _buildStickerBubble(
              m,
              isMine: isMine,
              isHighlighted: isHighlighted,
              fdb: fdb,
            )
          else
            TgBubbleContainer(
              color: bg,
              isMine: isMine,
              isFirstInGroup: isFirstInGroup,
              isLastInGroup: isLastInGroup,
              highlightBorderColor: isHighlighted
                  ? fdb.accent
                  : (m.isRecalled ? fdb.recalledBannerBorder : null),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: [
                  if (!isMine && widget.conversation.isGroup && isFirstInGroup)
                    Padding(
                      padding: const EdgeInsets.only(bottom: 3),
                      child: Text(
                        m.fromName.isNotEmpty ? m.fromName : m.fromUid,
                        style: TextStyle(
                          fontSize: 12.5,
                          fontWeight: FontWeight.w700,
                          color: fdb.accent,
                        ),
                      ),
                    ),
                  if (m.forwardedFrom.isNotEmpty)
                    Padding(
                      padding: const EdgeInsets.only(bottom: 3),
                      child: Text(
                        '转发自 ${m.forwardedFrom}',
                        style: TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w600,
                          color: fdb.accent,
                        ),
                      ),
                    ),
                  if (m.isRecalled)
                    Container(
                      margin: const EdgeInsets.only(bottom: 5),
                      padding: const EdgeInsets.symmetric(
                          horizontal: 7, vertical: 2.5),
                      decoration: BoxDecoration(
                        color: fdb.recalledBannerBorder.withValues(alpha: 0.16),
                        borderRadius: BorderRadius.circular(5),
                      ),
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          FdbIcon(FdbIconName.shield,
                              size: 12.5, color: fdb.recalledBannerText),
                          const SizedBox(width: 4),
                          Text(
                            m.isRedacted
                                ? '对方已撤回（仅管理员可见原文）'
                                : '对方已撤回 · 防撤回已留存原文',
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
                        margin: const EdgeInsets.only(bottom: 5),
                        padding: const EdgeInsets.symmetric(
                            horizontal: 8, vertical: 4),
                        decoration: BoxDecoration(
                          color: fdb.accent.withValues(alpha: 0.10),
                          borderRadius: BorderRadius.circular(6),
                          border: Border(
                            left: BorderSide(color: fdb.accent, width: 2.5),
                          ),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            if (m.quotedSnippet.isNotEmpty) ...[
                              Icon(Icons.format_quote_rounded,
                                  size: 13, color: fdb.accent),
                              const SizedBox(width: 3),
                            ],
                            Flexible(
                              child: Text(
                                m.quotedSnippet.isNotEmpty
                                    ? '「${m.quotedSnippet}」'
                                    : m.replyPreview,
                                maxLines: 2,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                    fontSize: 12, color: fdb.subtleText),
                              ),
                            ),
                          ],
                        ),
                      ),
                    ),
                  if (isInlineText)
                    _buildInlineTimestampedText(
                        m, isMine, textColor, metaColor, fdb)
                  else ...[
                    _buildMessageContent(m, textColor, fdb),
                    const SizedBox(height: 4),
                    Align(
                      alignment: Alignment.centerRight,
                      widthFactor: 1,
                      child: _buildMetaRow(m, isMine, metaColor),
                    ),
                  ],
                ],
              ),
            ),

          // Animated Telegram Emoji Reaction Pills (spring pop + burst + rolling counter!)
          if (m.reactions.isNotEmpty)
            Padding(
              padding: EdgeInsets.only(
                top: 3,
                left: isMine ? 0 : 10,
                right: isMine ? 10 : 0,
              ),
              child: Wrap(
                spacing: 4,
                runSpacing: 4,
                children: m.reactions.entries.map((entry) {
                  final voted = entry.value.contains(myUid);
                  return TgReactionPill(
                    emoji: entry.key,
                    count: entry.value.length,
                    reactedByMe: voted,
                    animate: animOn,
                    onTap: () => widget.manager.toggleReaction(m, entry.key),
                  );
                }).toList(),
              ),
            ),
        ],
      ),
    );
  }

  /// 1:1 Telegram inline bottom-right timestamp tucked on the same final line!
  Widget _buildInlineTimestampedText(
    ChatMessage m,
    bool isMine,
    Color textColor,
    Color metaColor,
    FaDianBaoColors fdb,
  ) {
    final spacerUnits = (isMine ? 11 : 8) +
        (m.isEdited ? 7 : 0) +
        (m.isSilent ? 3 : 0);
    final trailingSpacer = '\u00A0' * spacerUnits;
    return Stack(
      children: [
        _buildRichText(m.text, textColor, fdb, trailingSpacer: trailingSpacer),
        Positioned(
          right: 0,
          bottom: 0,
          child: _buildMetaRow(m, isMine, metaColor),
        ),
      ],
    );
  }

  Widget _buildMetaRow(ChatMessage m, bool isMine, Color metaColor) {
    final timeStr = DateFormat('HH:mm').format(m.createdAt);
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        if (m.isSilent)
          Padding(
            padding: const EdgeInsets.only(right: 3),
            child: Tooltip(
              message: '静音发送',
              child: Icon(Icons.notifications_off_outlined,
                  size: 11.5, color: metaColor),
            ),
          ),
        if (m.isEdited)
          Padding(
            padding: const EdgeInsets.only(right: 4),
            child: Text(
              '已编辑',
              style: TextStyle(fontSize: 10.5, color: metaColor),
            ),
          ),
        Text(
          timeStr,
          style: TextStyle(fontSize: 11, color: metaColor),
        ),
        if (isMine) ...[
          const SizedBox(width: 3),
          if (m.isPendingSend)
            Tooltip(
              message: '弱网/切线排队中，恢复后自动补发',
              child: Icon(Icons.schedule_rounded, size: 12.5, color: metaColor),
            )
          else
            FdbIcon(
              m.isReadByPeer
                  ? FdbIconName.dialogsReceived
                  : FdbIconName.dialogsSent,
              size: 13.5,
              color: metaColor,
            ),
        ],
      ],
    );
  }

  Widget _buildMessageContent(
      ChatMessage m, Color textColor, FaDianBaoColors fdb) {
    final session = widget.manager.activeSession;
    final animOn = widget.manager.animationsEnabled;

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
                  FdbIcon(FdbIconName.forward, size: 15, color: fdb.accent),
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
                      color: fdb.accent.withValues(alpha: 0.55),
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
                style: TextStyle(
                  fontSize: 11.5,
                  color: fdb.accent,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ],
          ),
        ),
      );
    }

    if (m.msgType == MsgTypes.album &&
        m.albumItems.isNotEmpty &&
        !m.isRedacted) {
      return Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          TgAlbumBubble(
            items: m.albumItems,
            hasSpoiler: m.hasSpoiler,
            animateSpoiler: animOn,
            onTapItem: (idx) => _openChatGalleryAt(m, albumIndex: idx),
          ),
          if (m.text.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 6),
              child: _buildRichText(m.text, textColor, fdb),
            ),
        ],
      );
    }

    if (m.msgType == MsgTypes.image && !m.isRedacted) {
      Widget? img;
      if (m.localPath.isNotEmpty && File(m.localPath).existsSync()) {
        img = Image.file(File(m.localPath), width: 260, fit: BoxFit.cover);
      } else if (m.mediaUrl.isNotEmpty) {
        img = Image.network(m.mediaUrl, width: 260, fit: BoxFit.cover);
      }
      return Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          if (img != null)
            TgSpoilerOverlay(
              initiallyHidden: m.hasSpoiler,
              animate: animOn,
              borderRadius: BorderRadius.circular(10),
              child: InkWell(
                onTap: () => _openChatGalleryAt(m),
                child: ClipRRect(
                  borderRadius: BorderRadius.circular(10),
                  child: img,
                ),
              ),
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
              child: _buildRichText(m.text, textColor, fdb),
            ),
        ],
      );
    }

    if (m.msgType == MsgTypes.file && !m.isRedacted) {
      final sizeLabel = ImageCompressor.formatBytes(m.fileSize);
      return InkWell(
        onTap: m.localPath.isNotEmpty
            ? () => UpdateService.openLocalFile(m.localPath)
            : null,
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Container(
              width: 40,
              height: 40,
              decoration: BoxDecoration(
                color: fdb.accent,
                shape: BoxShape.circle,
              ),
              child: const Center(
                child: FdbIcon(FdbIconName.file, size: 20, color: Colors.white),
              ),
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
                  Text('$sizeLabel · 原文件无损 · 点击打开',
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
              backgroundColor: fdb.accent,
              child: FdbIcon(
                playing ? FdbIconName.pause : FdbIconName.play,
                color: Colors.white,
                size: 16,
              ),
            ),
            const SizedBox(width: 10),
            Row(
              children: List.generate(
                14,
                (idx) => Container(
                  width: 3,
                  height: 6.0 + ((idx * 7) % 15),
                  margin: const EdgeInsets.symmetric(horizontal: 1.5),
                  decoration: BoxDecoration(
                    color: playing
                        ? fdb.accent
                        : fdb.accent.withValues(alpha: 0.45),
                    borderRadius: BorderRadius.circular(2),
                  ),
                ),
              ),
            ),
            const SizedBox(width: 10),
            Text('${sec}s',
                style: TextStyle(
                    fontWeight: FontWeight.w600,
                    fontSize: 12.5,
                    color: textColor)),
          ],
        ),
      );
    }

    return _buildRichText(m.text, textColor, fdb);
  }

  Widget _buildRichText(
    String text,
    Color textColor,
    FaDianBaoColors fdb, {
    String trailingSpacer = '',
  }) {
    return TgRichText(
      text: '$text$trailingSpacer',
      baseStyle: TextStyle(fontSize: 14, height: 1.38, color: textColor),
      accentColor: fdb.accent,
      onCopied: (msg) {
        if (!mounted) return;
        TgAnimatedToast.show(
          context,
          msg,
          tgsAsset: StickerRegistry.toastCopy,
          animate: widget.manager.animationsEnabled,
        );
      },
    );
  }

  Widget _buildMentionBar(List<String> candidates, FaDianBaoColors fdb) {
    if (candidates.isEmpty) return const SizedBox.shrink();
    return Container(
      width: double.infinity,
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 6),
      decoration: BoxDecoration(
        color: fdb.composeBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Wrap(
        spacing: 8,
        runSpacing: 6,
        crossAxisAlignment: WrapCrossAlignment.center,
        children: [
          Text('提及成员：', style: TextStyle(fontSize: 12, color: fdb.subtleText)),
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
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 7),
      decoration: BoxDecoration(
        color: fdb.composeBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        children: [
          FdbIcon(FdbIconName.reply, size: 18, color: fdb.accent),
          const SizedBox(width: 10),
          Container(
            width: 2.5,
            height: 28,
            decoration: BoxDecoration(
              color: fdb.accent,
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
                  style: TextStyle(
                    fontSize: 12,
                    fontWeight: FontWeight.w700,
                    color: fdb.accent,
                  ),
                ),
                Text(
                  _quotedSnippet.isNotEmpty
                      ? '「$_quotedSnippet」'
                      : _replyingTo!.previewText,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(fontSize: 12, color: fdb.subtleText),
                ),
              ],
            ),
          ),
          IconButton(
            icon: FdbIcon(FdbIconName.infoClose,
                size: 16, color: fdb.subtleText),
            onPressed: () => setState(() {
              _replyingTo = null;
              _quotedSnippet = '';
            }),
          ),
        ],
      ),
    );
  }

  /// Floating Telegram formatting bar shown automatically when selecting text
  Widget _buildFormatBar(FaDianBaoColors fdb) {
    Widget fmtBtn(String label, String tip, String pre, String suf) => Tooltip(
          message: tip,
          child: InkWell(
            borderRadius: BorderRadius.circular(6),
            onTap: () => TgRichText.wrapSelection(_inputCtrl, pre, suf),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 9, vertical: 5),
              child: Text(
                label,
                style: TextStyle(
                  fontSize: 12.5,
                  fontWeight: FontWeight.w700,
                  color: fdb.accent,
                ),
              ),
            ),
          ),
        );

    return Container(
      height: 34,
      padding: const EdgeInsets.symmetric(horizontal: 10),
      decoration: BoxDecoration(
        color: fdb.composeBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        children: [
          Text('格式：', style: TextStyle(fontSize: 11.5, color: fdb.subtleText)),
          fmtBtn('B', '粗体 (Ctrl+B)', '**', '**'),
          fmtBtn('I', '斜体 (Ctrl+I)', '__', '__'),
          fmtBtn('S', '删除线 (Ctrl+Shift+X)', '~~', '~~'),
          fmtBtn('</>', '等宽代码 (Ctrl+Shift+M)', '`', '`'),
          fmtBtn('||密文||', '防剧透 (Ctrl+Shift+P)', '||', '||'),
        ],
      ),
    );
  }

  Widget _buildMultiSelectBar(List<ChatMessage> allMsgs, FaDianBaoColors fdb) {
    final chosen =
        allMsgs.where((m) => _selectedMsgIds.contains(m.messageId)).toList();
    return Container(
      height: 50,
      padding: const EdgeInsets.symmetric(horizontal: 16),
      decoration: BoxDecoration(
        color: fdb.composeBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        children: [
          Text(
            '已选择 ${chosen.length} 条消息',
            style: const TextStyle(fontWeight: FontWeight.w700, fontSize: 13.5),
          ),
          const Spacer(),
          FilledButton.icon(
            onPressed: chosen.isEmpty ? null : () => _forwardMessages(chosen),
            icon: const FdbIcon(FdbIconName.forward,
                size: 15, color: Colors.white),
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
                size: 15, color: Colors.redAccent),
            label: const Text('移除'),
          ),
          const SizedBox(width: 6),
          TextButton(
            onPressed: () => setState(() {
              _multiSelectMode = false;
              _selectedMsgIds.clear();
            }),
            child: const Text('取消'),
          ),
        ],
      ),
    );
  }

  Future<void> _showSendButtonMenu(Offset globalPos) async {
    final choice = await showMenu<String>(
      context: context,
      position: RelativeRect.fromLTRB(
        globalPos.dx - 160,
        globalPos.dy - 98,
        globalPos.dx,
        globalPos.dy,
      ),
      items: const [
        PopupMenuItem(
          value: 'silent',
          child: Row(
            children: [
              Icon(Icons.notifications_off_outlined, size: 17),
              SizedBox(width: 8),
              Text('静音发送（对方不响铃）'),
            ],
          ),
        ),
        PopupMenuItem(
          value: 'schedule',
          child: Row(
            children: [
              Icon(Icons.schedule_send_outlined, size: 17),
              SizedBox(width: 8),
              Text('定时发送'),
            ],
          ),
        ),
      ],
    );
    if (choice == 'silent') {
      await _sendText(isSilent: true);
    } else if (choice == 'schedule') {
      await _openScheduleAction();
    }
  }

  /// 1:1 Official Telegram Desktop `46px` flat borderless compose bar:
  /// `[📎 menu]` | borderless `写消息...` (or live voice pulse) | `[😊]` `[⏰]` `[🎤 ⇄ ➤]`
  Widget _buildTgComposerBar(int pendingScheduledCount, FaDianBaoColors fdb) {
    final useCtrlEnter = widget.manager.sendWithCtrlEnter;

    return Container(
      key: const Key('tg_compose_bar'),
      constraints: const BoxConstraints(minHeight: 46),
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 3),
      decoration: BoxDecoration(
        color: fdb.composeBg,
        border: Border(top: BorderSide(color: fdb.dividerColor)),
      ),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.end,
        children: [
          // Left Attach Popup Menu (keeps compose bar 100% pure TG!)
          PopupMenuButton<String>(
            tooltip: '附件 / 多图相册 / 群投票 / 话术',
            icon: FdbIcon(FdbIconName.inputAttach,
                size: 21, color: fdb.subtleText),
            onSelected: (v) {
              switch (v) {
                case 'image':
                  _pickAndSendFile(isImage: true);
                  break;
                case 'file':
                  _pickAndSendFile(isImage: false);
                  break;
                case 'poll':
                  _openPollCreator();
                  break;
                case 'quick_reply':
                  _showQuickReplySheet();
                  break;
                case 'schedule':
                  _openScheduleAction();
                  break;
              }
            },
            itemBuilder: (_) => [
              const PopupMenuItem(
                value: 'image',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.infoMediaPhoto, size: 18),
                  title: Text('发送图片 / 多图相册（支持原图/压缩）'),
                ),
              ),
              const PopupMenuItem(
                value: 'file',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.file, size: 18),
                  title: Text('发送文件（支持多选与双热区拖拽）'),
                ),
              ),
              if (widget.conversation.isGroup)
                const PopupMenuItem(
                  value: 'poll',
                  child: ListTile(
                    dense: true,
                    contentPadding: EdgeInsets.zero,
                    leading: FdbIcon(FdbIconName.poll, size: 18),
                    title: Text('发起群投票'),
                  ),
                ),
              const PopupMenuItem(
                value: 'quick_reply',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.quickReply, size: 18),
                  title: Text('插入常用话术模板'),
                ),
              ),
              const PopupMenuItem(
                value: 'schedule',
                child: ListTile(
                  dense: true,
                  contentPadding: EdgeInsets.zero,
                  leading: FdbIcon(FdbIconName.inputSchedule, size: 18),
                  title: Text('定时发送 / 定时队列'),
                ),
              ),
            ],
          ),

          // Center Seamless Borderless Text Input (or Live Voice Recording Pulse)
          Expanded(
            child: _isRecording
                ? Padding(
                    padding:
                        const EdgeInsets.symmetric(horizontal: 8, vertical: 10),
                    child: Row(
                      children: [
                        TgVoiceRecordPulse(
                          color: Colors.redAccent,
                          animate: widget.manager.animationsEnabled,
                        ),
                        const SizedBox(width: 10),
                        const Expanded(
                          child: Text(
                            '正在录制语音... 点击右侧红色按钮停止并发送',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              fontSize: 13,
                              color: Colors.redAccent,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                        ),
                      ],
                    ),
                  )
                : Padding(
                    padding: const EdgeInsets.symmetric(vertical: 2),
                    child: Focus(
                      onKeyEvent: (_, event) {
                        if (event is KeyDownEvent) {
                          final ctrl = HardwareKeyboard.instance.isControlPressed ||
                              HardwareKeyboard.instance.isMetaPressed;
                          final shift = HardwareKeyboard.instance.isShiftPressed;

                          if (event.logicalKey == LogicalKeyboardKey.enter) {
                            if (useCtrlEnter ? ctrl : !shift) {
                              _sendText();
                              return KeyEventResult.handled;
                            }
                          }
                          if (ctrl && event.logicalKey == LogicalKeyboardKey.keyB) {
                            TgRichText.wrapSelection(_inputCtrl, '**', '**');
                            return KeyEventResult.handled;
                          }
                          if (ctrl && event.logicalKey == LogicalKeyboardKey.keyI) {
                            TgRichText.wrapSelection(_inputCtrl, '__', '__');
                            return KeyEventResult.handled;
                          }
                          if (ctrl &&
                              shift &&
                              event.logicalKey == LogicalKeyboardKey.keyX) {
                            TgRichText.wrapSelection(_inputCtrl, '~~', '~~');
                            return KeyEventResult.handled;
                          }
                          if (ctrl &&
                              shift &&
                              event.logicalKey == LogicalKeyboardKey.keyM) {
                            TgRichText.wrapSelection(_inputCtrl, '`', '`');
                            return KeyEventResult.handled;
                          }
                          if (ctrl &&
                              shift &&
                              event.logicalKey == LogicalKeyboardKey.keyP) {
                            TgRichText.wrapSelection(_inputCtrl, '||', '||');
                            return KeyEventResult.handled;
                          }
                          if (event.logicalKey == LogicalKeyboardKey.escape) {
                            setState(() {
                              _replyingTo = null;
                              _quotedSnippet = '';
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
                          if (ctrl && event.logicalKey == LogicalKeyboardKey.keyV) {
                            unawaited(_handlePasteShortcut());
                          }
                        }
                        return KeyEventResult.ignored;
                      },
                      child: TextField(
                        controller: _inputCtrl,
                        focusNode: _inputFocus,
                        minLines: 1,
                        maxLines: 6,
                        style: const TextStyle(fontSize: 14),
                        decoration: InputDecoration(
                          hintText: useCtrlEnter
                              ? '写消息...（Ctrl+Enter 发送）'
                              : '写消息...',
                          hintStyle:
                              TextStyle(fontSize: 14, color: fdb.subtleText),
                          border: InputBorder.none,
                          enabledBorder: InputBorder.none,
                          focusedBorder: InputBorder.none,
                          filled: false,
                          isDense: true,
                          contentPadding: const EdgeInsets.symmetric(
                              horizontal: 6, vertical: 10),
                        ),
                      ),
                    ),
                  ),
          ),

          // Right icons: Scheduled queue badge + Emoji/Stickers + Animated Mic ⇄ Send
          if (pendingScheduledCount > 0)
            Tooltip(
              message: '查看待发定时消息 ($pendingScheduledCount)',
              child: Stack(
                clipBehavior: Clip.none,
                children: [
                  IconButton(
                    icon: FdbIcon(FdbIconName.inputSchedule,
                        size: 20, color: fdb.accent),
                    onPressed: _openScheduleAction,
                  ),
                  Positioned(
                    right: 5,
                    top: 5,
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 4, vertical: 0.5),
                      decoration: BoxDecoration(
                        color: fdb.accent,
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
            key: const Key('tg_emoji_sticker_btn'),
            tooltip: '表情与 .tgs 动态贴纸',
            icon: FdbIcon(
              FdbIconName.inputSmile,
              size: 21,
              color: _showEmoji ? fdb.accent : fdb.subtleText,
            ),
            onPressed: () => setState(() => _showEmoji = !_showEmoji),
          ),
          // 1:1 Animated Morphing `[🎤] ⇄ [➤]` with Silent/Schedule right-click menu!
          AnimatedSwitcher(
            duration: Duration(
                milliseconds: widget.manager.animationsEnabled ? 180 : 1),
            transitionBuilder: (child, anim) => RotationTransition(
              turns: Tween<double>(begin: 0.88, end: 1.0).animate(anim),
              child: ScaleTransition(scale: anim, child: child),
            ),
            child: _hasInputText
                ? GestureDetector(
                    key: const ValueKey('send_btn'),
                    onSecondaryTapUp: (d) =>
                        _showSendButtonMenu(d.globalPosition),
                    onLongPressStart: (d) =>
                        _showSendButtonMenu(d.globalPosition),
                    child: IconButton(
                      tooltip: '发送消息（右键或长按可静音 / 定时发送）',
                      icon:
                          FdbIcon(FdbIconName.send, size: 22, color: fdb.accent),
                      onPressed: _sendText,
                    ),
                  )
                : IconButton(
                    key: const ValueKey('mic_btn'),
                    tooltip: _isRecording ? '停止并发送语音' : '录制语音消息',
                    icon: FdbIcon(
                      _isRecording
                          ? FdbIconName.inputRecordFilled
                          : FdbIconName.inputRecord,
                      size: 21,
                      color: _isRecording ? Colors.red : fdb.subtleText,
                    ),
                    onPressed: _toggleVoiceRecord,
                  ),
          ),
        ],
      ),
    );
  }
}
