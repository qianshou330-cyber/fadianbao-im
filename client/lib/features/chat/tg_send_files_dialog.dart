import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:path/path.dart' as p;

import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import 'image_compressor.dart';

class SendFilesEntry {
  final File file;
  final String fileName;
  final int fileSize;
  final bool isImage;
  bool hasSpoiler;

  SendFilesEntry({
    required this.file,
    required this.fileName,
    required this.fileSize,
    required this.isImage,
    this.hasSpoiler = false,
  });
}

class SendFilesResult {
  final List<SendFilesEntry> entries;
  final SendImageQuality quality;
  final bool groupAsAlbum;
  final bool spoilerAll;
  final bool isSilent;
  final bool scheduleAfter;
  final String caption;

  const SendFilesResult({
    required this.entries,
    required this.quality,
    required this.groupAsAlbum,
    required this.spoilerAll,
    required this.isSilent,
    required this.scheduleAfter,
    required this.caption,
  });
}

/// 1:1 Official `telegramdesktop/tdesktop` `SendFilesBox`:
/// Unified dialog for 1..N dropped, multi-picked, or clipboard-pasted images &
/// files with real-time switching between:
/// - Standard 1280px compressed photo / grouped collage album
/// - HD 2560px photo
/// - Original 0-loss uncompressed file
/// Plus spoiler mask, reorder, delete, add more, caption & silent/schedule send.
class TgSendFilesDialog extends StatefulWidget {
  final List<File> initialFiles;
  final String targetTitle;
  final SendImageQuality initialQuality;
  final bool initialGroupAlbum;

  const TgSendFilesDialog({
    super.key,
    required this.initialFiles,
    required this.targetTitle,
    this.initialQuality = SendImageQuality.standard1280,
    this.initialGroupAlbum = true,
  });

  static Future<SendFilesResult?> show(
    BuildContext context, {
    required List<File> files,
    required String targetTitle,
    SendImageQuality initialQuality = SendImageQuality.standard1280,
    bool initialGroupAlbum = true,
  }) {
    return showDialog<SendFilesResult>(
      context: context,
      builder: (_) => TgSendFilesDialog(
        initialFiles: files,
        targetTitle: targetTitle,
        initialQuality: initialQuality,
        initialGroupAlbum: initialGroupAlbum,
      ),
    );
  }

  @override
  State<TgSendFilesDialog> createState() => _TgSendFilesDialogState();
}

class _TgSendFilesDialogState extends State<TgSendFilesDialog> {
  final List<SendFilesEntry> _entries = [];
  final _captionCtrl = TextEditingController();

  late SendImageQuality _quality;
  late bool _groupAsAlbum;
  bool _spoilerAll = false;

  @override
  void initState() {
    super.initState();
    _quality = widget.initialQuality;
    _groupAsAlbum = widget.initialGroupAlbum;
    for (final f in widget.initialFiles) {
      if (!f.existsSync()) continue;
      final size = f.lengthSync();
      final isImg = ImageCompressor.isImagePath(f.path);
      _entries.add(SendFilesEntry(
        file: f,
        fileName: p.basename(f.path),
        fileSize: size,
        isImage: isImg,
      ));
    }
    if (_entries.isNotEmpty && _entries.every((e) => !e.isImage)) {
      _quality = SendImageQuality.originalFile;
    }
  }

  @override
  void dispose() {
    _captionCtrl.dispose();
    super.dispose();
  }

  bool get _hasAnyImages => _entries.any((e) => e.isImage);
  bool get _allImages =>
      _entries.isNotEmpty && _entries.every((e) => e.isImage);
  bool get _isCompressedPhotoMode =>
      _hasAnyImages && _quality != SendImageQuality.originalFile;

  int get _totalBytes => _entries.fold<int>(0, (s, e) => s + e.fileSize);

  Future<void> _addMoreFiles() async {
    try {
      final picked = await FilePicker.pickFiles(
        type: FileType.any,
      );
      if (picked.isEmpty) return;
      setState(() {
        for (final pf in picked) {
          if (pf.path == null) continue;
          final f = File(pf.path!);
          if (!f.existsSync()) continue;
          _entries.add(SendFilesEntry(
            file: f,
            fileName: p.basename(f.path),
            fileSize: f.lengthSync(),
            isImage: ImageCompressor.isImagePath(f.path),
            hasSpoiler: _spoilerAll,
          ));
        }
      });
    } catch (_) {}
  }

  void _submit({bool isSilent = false, bool scheduleAfter = false}) {
    if (_entries.isEmpty) return;
    Navigator.pop(
      context,
      SendFilesResult(
        entries: List<SendFilesEntry>.from(_entries),
        quality: _quality,
        groupAsAlbum: _groupAsAlbum && _isCompressedPhotoMode && _entries.length > 1,
        spoilerAll: _spoilerAll,
        isSilent: isSilent,
        scheduleAfter: scheduleAfter,
        caption: _captionCtrl.text.trim(),
      ),
    );
  }

  Future<void> _showSendMenu(Offset globalPos) async {
    final choice = await showMenu<String>(
      context: context,
      position: RelativeRect.fromLTRB(
        globalPos.dx,
        globalPos.dy - 90,
        globalPos.dx + 1,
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
      _submit(isSilent: true);
    } else if (choice == 'schedule') {
      _submit(scheduleAfter: true);
    }
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final count = _entries.length;
    final titleText = _isCompressedPhotoMode
        ? (count > 1 ? '发送 $count 张图片' : '发送图片')
        : (count > 1 ? '以原图 / 文件发送 ($count 项)' : '以原图 / 文件发送');

    return Dialog(
      key: const Key('tg_send_files_dialog'),
      shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(14)),
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 460, maxHeight: 650),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            // Header
            Padding(
              padding: const EdgeInsets.fromLTRB(18, 14, 10, 10),
              child: Row(
                children: [
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text(
                          titleText,
                          style: const TextStyle(
                              fontSize: 16.5, fontWeight: FontWeight.w700),
                        ),
                        Text(
                          '发送给 ${widget.targetTitle} · 原始总计 ${ImageCompressor.formatBytes(_totalBytes)}',
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(fontSize: 12, color: fdb.subtleText),
                        ),
                      ],
                    ),
                  ),
                  TextButton.icon(
                    onPressed: _addMoreFiles,
                    icon: const Icon(Icons.add, size: 17),
                    label: const Text('继续添加', style: TextStyle(fontSize: 12.5)),
                  ),
                  IconButton(
                    icon: FdbIcon(FdbIconName.infoClose,
                        size: 18, color: fdb.subtleText),
                    onPressed: () => Navigator.pop(context),
                  ),
                ],
              ),
            ),

            // Preview area: Photo Collage Grid vs Original File List
            Flexible(
              child: _entries.isEmpty
                  ? const Center(
                      child: Padding(
                        padding: EdgeInsets.all(28),
                        child: Text('已清空待发项目，请点击「继续添加」或取消'),
                      ),
                    )
                  : _isCompressedPhotoMode
                      ? _buildPhotoGridPreview(fdb)
                      : _buildFileListPreview(fdb),
            ),

            Divider(height: 1, color: fdb.dividerColor),

            // Quality & Options Panel (3-tier Official + Original File + Album + Spoiler)
            Padding(
              padding: const EdgeInsets.fromLTRB(16, 10, 16, 6),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  if (_hasAnyImages) ...[
                    Row(
                      children: SendImageQuality.values.map((q) {
                        final selected = _quality == q;
                        return Expanded(
                          child: Padding(
                            padding: const EdgeInsets.symmetric(horizontal: 2.5),
                            child: InkWell(
                              key: Key('quality_${q.key}'),
                              borderRadius: BorderRadius.circular(8),
                              onTap: () => setState(() => _quality = q),
                              child: AnimatedContainer(
                                duration: const Duration(milliseconds: 140),
                                padding: const EdgeInsets.symmetric(
                                    vertical: 7, horizontal: 6),
                                decoration: BoxDecoration(
                                  borderRadius: BorderRadius.circular(8),
                                  color: selected
                                      ? fdb.accent.withValues(alpha: 0.14)
                                      : fdb.searchBg,
                                  border: Border.all(
                                    color: selected
                                        ? fdb.accent
                                        : fdb.dividerColor,
                                  ),
                                ),
                                child: Column(
                                  children: [
                                    Text(
                                      q == SendImageQuality.standard1280
                                          ? '压缩图片'
                                          : (q == SendImageQuality.hd2560
                                              ? '高清 2560'
                                              : '原图 / 文件'),
                                      style: TextStyle(
                                        fontSize: 12,
                                        fontWeight: FontWeight.w700,
                                        color: selected ? fdb.accent : null,
                                      ),
                                    ),
                                    Text(
                                      q == SendImageQuality.standard1280
                                          ? '1280px 省流'
                                          : (q == SendImageQuality.hd2560
                                              ? '超清画质'
                                              : '0 压缩无损'),
                                      style: TextStyle(
                                        fontSize: 10,
                                        color: fdb.subtleText,
                                      ),
                                    ),
                                  ],
                                ),
                              ),
                            ),
                          ),
                        );
                      }).toList(),
                    ),
                    const SizedBox(height: 8),
                    Wrap(
                      spacing: 12,
                      runSpacing: 4,
                      children: [
                        if (_entries.length > 1 && _isCompressedPhotoMode)
                          InkWell(
                            key: const Key('toggle_group_album'),
                            onTap: () =>
                                setState(() => _groupAsAlbum = !_groupAsAlbum),
                            child: Row(
                              mainAxisSize: MainAxisSize.min,
                              children: [
                                SizedBox(
                                  width: 22,
                                  height: 22,
                                  child: Checkbox(
                                    value: _groupAsAlbum,
                                    onChanged: (v) => setState(
                                        () => _groupAsAlbum = v ?? true),
                                  ),
                                ),
                                const SizedBox(width: 4),
                                const Text('合并为相册拼图',
                                    style: TextStyle(fontSize: 12.5)),
                              ],
                            ),
                          ),
                        if (_isCompressedPhotoMode)
                          InkWell(
                            key: const Key('toggle_spoiler_all'),
                            onTap: () {
                              setState(() {
                                _spoilerAll = !_spoilerAll;
                                for (final e in _entries) {
                                  if (e.isImage) e.hasSpoiler = _spoilerAll;
                                }
                              });
                            },
                            child: Row(
                              mainAxisSize: MainAxisSize.min,
                              children: [
                                SizedBox(
                                  width: 22,
                                  height: 22,
                                  child: Checkbox(
                                    value: _spoilerAll,
                                    onChanged: (v) {
                                      setState(() {
                                        _spoilerAll = v ?? false;
                                        for (final e in _entries) {
                                          if (e.isImage) {
                                            e.hasSpoiler = _spoilerAll;
                                          }
                                        }
                                      });
                                    },
                                  ),
                                ),
                                const SizedBox(width: 4),
                                const Text('防剧透马赛克',
                                    style: TextStyle(fontSize: 12.5)),
                              ],
                            ),
                          ),
                      ],
                    ),
                  ],
                  const SizedBox(height: 8),
                  TextField(
                    controller: _captionCtrl,
                    minLines: 1,
                    maxLines: 3,
                    style: const TextStyle(fontSize: 13.5),
                    decoration: InputDecoration(
                      hintText: _allImages && _isCompressedPhotoMode
                          ? '添加图片说明（支持 **粗体**、||防剧透||）...'
                          : '添加文件说明（可选）...',
                      isDense: true,
                      filled: true,
                      fillColor: fdb.searchBg,
                      contentPadding: const EdgeInsets.symmetric(
                          horizontal: 12, vertical: 10),
                      border: OutlineInputBorder(
                        borderRadius: BorderRadius.circular(10),
                        borderSide: BorderSide.none,
                      ),
                    ),
                    onSubmitted: (_) => _submit(),
                  ),
                ],
              ),
            ),

            // Footer Actions
            Padding(
              padding: const EdgeInsets.fromLTRB(16, 4, 16, 14),
              child: Row(
                children: [
                  Text(
                    '右键「发送」可静音或定时',
                    style: TextStyle(fontSize: 11, color: fdb.subtleText),
                  ),
                  const Spacer(),
                  TextButton(
                    onPressed: () => Navigator.pop(context),
                    child: const Text('取消'),
                  ),
                  const SizedBox(width: 8),
                  GestureDetector(
                    onSecondaryTapUp: (d) => _showSendMenu(d.globalPosition),
                    onLongPressStart: (d) => _showSendMenu(d.globalPosition),
                    child: FilledButton(
                      key: const Key('send_files_confirm_btn'),
                      onPressed: _entries.isEmpty ? null : () => _submit(),
                      style: FilledButton.styleFrom(
                        backgroundColor: fdb.accent,
                        foregroundColor: Colors.white,
                        padding: const EdgeInsets.symmetric(
                            horizontal: 22, vertical: 11),
                      ),
                      child: Text(
                        _quality == SendImageQuality.originalFile
                            ? '原图发送 ($count)'
                            : '发送 ($count)',
                      ),
                    ),
                  ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _buildPhotoGridPreview(FaDianBaoColors fdb) {
    if (_entries.length == 1 && _entries.first.isImage) {
      final item = _entries.first;
      return Padding(
        padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 6),
        child: Stack(
          alignment: Alignment.center,
          children: [
            ClipRRect(
              borderRadius: BorderRadius.circular(10),
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxHeight: 260),
                child: Image.file(
                  item.file,
                  fit: BoxFit.contain,
                  errorBuilder: (_, __, ___) => _brokenImageBox(fdb),
                ),
              ),
            ),
            if (item.hasSpoiler)
              Positioned(
                bottom: 8,
                left: 8,
                child: _spoilerBadge(),
              ),
          ],
        ),
      );
    }

    return GridView.builder(
      shrinkWrap: true,
      padding: const EdgeInsets.fromLTRB(16, 4, 16, 10),
      gridDelegate: SliverGridDelegateWithFixedCrossAxisCount(
        crossAxisCount: _entries.length == 2 ? 2 : 3,
        crossAxisSpacing: 6,
        mainAxisSpacing: 6,
      ),
      itemCount: _entries.length,
      itemBuilder: (ctx, i) {
        final item = _entries[i];
        return Stack(
          fit: StackFit.expand,
          children: [
            ClipRRect(
              borderRadius: BorderRadius.circular(8),
              child: item.isImage
                  ? Image.file(
                      item.file,
                      fit: BoxFit.cover,
                      errorBuilder: (_, __, ___) => _brokenImageBox(fdb),
                    )
                  : Container(
                      color: fdb.searchBg,
                      padding: const EdgeInsets.all(6),
                      child: Column(
                        mainAxisAlignment: MainAxisAlignment.center,
                        children: [
                          FdbIcon(FdbIconName.file,
                              size: 24, color: fdb.accent),
                          const SizedBox(height: 4),
                          Text(
                            item.fileName,
                            maxLines: 2,
                            overflow: TextOverflow.ellipsis,
                            textAlign: TextAlign.center,
                            style: const TextStyle(fontSize: 10.5),
                          ),
                        ],
                      ),
                    ),
            ),
            // Top-right controls: reorder left & remove
            Positioned(
              top: 4,
              right: 4,
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  if (i > 0)
                    _miniCircleBtn(
                      icon: Icons.arrow_back,
                      tooltip: '前移',
                      onTap: () {
                        setState(() {
                          final moved = _entries.removeAt(i);
                          _entries.insert(i - 1, moved);
                        });
                      },
                    ),
                  const SizedBox(width: 3),
                  _miniCircleBtn(
                    icon: Icons.close,
                    tooltip: '移除',
                    onTap: () => setState(() => _entries.removeAt(i)),
                  ),
                ],
              ),
            ),
            if (item.hasSpoiler)
              Positioned(
                bottom: 4,
                left: 4,
                child: _spoilerBadge(),
              ),
          ],
        );
      },
    );
  }

  Widget _buildFileListPreview(FaDianBaoColors fdb) {
    return ListView.separated(
      shrinkWrap: true,
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 6),
      itemCount: _entries.length,
      separatorBuilder: (_, __) => Divider(height: 1, color: fdb.dividerColor),
      itemBuilder: (ctx, i) {
        final item = _entries[i];
        return ListTile(
          dense: true,
          contentPadding: const EdgeInsets.symmetric(horizontal: 4, vertical: 2),
          leading: item.isImage
              ? ClipRRect(
                  borderRadius: BorderRadius.circular(6),
                  child: Image.file(
                    item.file,
                    width: 40,
                    height: 40,
                    fit: BoxFit.cover,
                    errorBuilder: (_, __, ___) =>
                        FdbIcon(FdbIconName.file, size: 24, color: fdb.accent),
                  ),
                )
              : Container(
                  width: 40,
                  height: 40,
                  decoration: BoxDecoration(
                    color: fdb.accent.withValues(alpha: 0.14),
                    borderRadius: BorderRadius.circular(8),
                  ),
                  child: Center(
                    child: FdbIcon(FdbIconName.file,
                        size: 20, color: fdb.accent),
                  ),
                ),
          title: Text(
            item.fileName,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: const TextStyle(fontSize: 13, fontWeight: FontWeight.w600),
          ),
          subtitle: Text(
            '${ImageCompressor.formatBytes(item.fileSize)} · 无损原文件',
            style: TextStyle(fontSize: 11.5, color: fdb.subtleText),
          ),
          trailing: IconButton(
            tooltip: '移除',
            icon: FdbIcon(FdbIconName.delete, size: 17, color: fdb.subtleText),
            onPressed: () => setState(() => _entries.removeAt(i)),
          ),
        );
      },
    );
  }

  Widget _miniCircleBtn({
    required IconData icon,
    required String tooltip,
    required VoidCallback onTap,
  }) {
    return Tooltip(
      message: tooltip,
      child: InkWell(
        onTap: onTap,
        child: Container(
          width: 22,
          height: 22,
          decoration: BoxDecoration(
            color: Colors.black.withValues(alpha: 0.58),
            shape: BoxShape.circle,
          ),
          child: Icon(icon, size: 13, color: Colors.white),
        ),
      ),
    );
  }

  Widget _spoilerBadge() {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: BoxDecoration(
        color: Colors.black.withValues(alpha: 0.62),
        borderRadius: BorderRadius.circular(8),
      ),
      child: const Text(
        '防剧透',
        style: TextStyle(color: Colors.white, fontSize: 10),
      ),
    );
  }

  Widget _brokenImageBox(FaDianBaoColors fdb) {
    return Container(
      width: 140,
      height: 110,
      color: fdb.searchBg,
      child: Center(
        child: FdbIcon(FdbIconName.infoMediaPhoto, size: 28, color: fdb.subtleText),
      ),
    );
  }
}
