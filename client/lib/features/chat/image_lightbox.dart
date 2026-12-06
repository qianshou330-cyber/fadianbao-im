import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:pasteboard/pasteboard.dart';

import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import 'image_compressor.dart';

class LightboxMediaEntry {
  final String localPath;
  final String imageUrl;
  final String title;
  final String caption;
  final int fileSize;

  const LightboxMediaEntry({
    this.localPath = '',
    this.imageUrl = '',
    this.title = '图片预览',
    this.caption = '',
    this.fileSize = 0,
  });
}

/// 1:1 Telegram Desktop Media Viewer (`ImageLightboxDialog`):
/// - Multi-image / album gallery navigation (`← / →` keys + overlay arrows + filmstrip)
/// - Pinch / wheel zoom + reset + 90° rotation
/// - 1-click Copy Image to Clipboard (`Pasteboard.writeImage`)
/// - Save As local file + `Esc` to close
class ImageLightboxDialog extends StatefulWidget {
  final List<LightboxMediaEntry> items;
  final int initialIndex;

  const ImageLightboxDialog({
    super.key,
    required this.items,
    this.initialIndex = 0,
  });

  static Future<void> show(
    BuildContext context, {
    String localPath = '',
    String imageUrl = '',
    String title = '图片预览',
    String caption = '',
    List<LightboxMediaEntry>? gallery,
    int initialIndex = 0,
  }) {
    final entries = (gallery != null && gallery.isNotEmpty)
        ? gallery
        : [
            LightboxMediaEntry(
              localPath: localPath,
              imageUrl: imageUrl,
              title: title,
              caption: caption,
            ),
          ];
    return showDialog<void>(
      context: context,
      barrierColor: Colors.black.withValues(alpha: 0.90),
      builder: (_) => ImageLightboxDialog(
        items: entries,
        initialIndex: initialIndex.clamp(0, entries.length - 1),
      ),
    );
  }

  @override
  State<ImageLightboxDialog> createState() => _ImageLightboxDialogState();
}

class _ImageLightboxDialogState extends State<ImageLightboxDialog> {
  final _transformCtrl = TransformationController();
  late int _index;
  int _quarterTurns = 0;

  @override
  void initState() {
    super.initState();
    _index = widget.initialIndex;
  }

  @override
  void dispose() {
    _transformCtrl.dispose();
    super.dispose();
  }

  LightboxMediaEntry get _current => widget.items[_index];

  void _step(int delta) {
    final next = _index + delta;
    if (next < 0 || next >= widget.items.length) return;
    setState(() {
      _index = next;
      _quarterTurns = 0;
      _transformCtrl.value = Matrix4.identity();
    });
  }

  Future<void> _copyToClipboard() async {
    try {
      if (_current.localPath.isNotEmpty &&
          File(_current.localPath).existsSync()) {
        final bytes = await File(_current.localPath).readAsBytes();
        await Pasteboard.writeImage(bytes);
        if (mounted) {
          ScaffoldMessenger.of(context).showSnackBar(
            const SnackBar(content: Text('已复制图片到剪贴板')),
          );
        }
        return;
      }
      if (_current.imageUrl.isNotEmpty) {
        await Clipboard.setData(ClipboardData(text: _current.imageUrl));
        if (mounted) {
          ScaffoldMessenger.of(context).showSnackBar(
            const SnackBar(content: Text('已复制图片链接到剪贴板')),
          );
        }
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          SnackBar(content: Text('复制失败：$e')),
        );
      }
    }
  }

  Future<void> _saveCopy() async {
    try {
      if (_current.localPath.isEmpty ||
          !File(_current.localPath).existsSync()) {
        return;
      }
      final bytes = await File(_current.localPath).readAsBytes();
      final saveUri = await FilePicker.saveFile(
        dialogTitle: '另存图片',
        fileName: _current.title.isNotEmpty ? _current.title : 'image.png',
        bytes: bytes,
      );
      if (saveUri == null) return;
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('已保存至 ${saveUri.toFilePath()}')));
      }
    } catch (e) {
      if (mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('保存失败：$e')));
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final hasLocal =
        _current.localPath.isNotEmpty && File(_current.localPath).existsSync();
    final hasMulti = widget.items.length > 1;

    return CallbackShortcuts(
      bindings: {
        const SingleActivator(LogicalKeyboardKey.escape): () =>
            Navigator.pop(context),
        const SingleActivator(LogicalKeyboardKey.arrowLeft): () => _step(-1),
        const SingleActivator(LogicalKeyboardKey.arrowRight): () => _step(1),
      },
      child: Focus(
        autofocus: true,
        child: Scaffold(
          backgroundColor: Colors.transparent,
          body: SafeArea(
            child: Column(
              children: [
                // Top toolbar
                Padding(
                  padding:
                      const EdgeInsets.symmetric(horizontal: 14, vertical: 10),
                  child: Row(
                    children: [
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            Text(
                              hasMulti
                                  ? '${_current.title}  (${_index + 1}/${widget.items.length})'
                                  : _current.title,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: const TextStyle(
                                color: Colors.white,
                                fontSize: 15,
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                            if (_current.fileSize > 0)
                              Text(
                                ImageCompressor.formatBytes(_current.fileSize),
                                style: const TextStyle(
                                    color: Colors.white60, fontSize: 11.5),
                              ),
                          ],
                        ),
                      ),
                      IconButton(
                        tooltip: '旋转 90°',
                        icon: const Icon(Icons.rotate_right,
                            color: Colors.white, size: 21),
                        onPressed: () =>
                            setState(() => _quarterTurns = (_quarterTurns + 1) % 4),
                      ),
                      IconButton(
                        tooltip: '复制图片',
                        icon: const FdbIcon(FdbIconName.copy,
                            size: 19, color: Colors.white),
                        onPressed: _copyToClipboard,
                      ),
                      IconButton(
                        tooltip: '重置缩放',
                        icon: const Icon(Icons.center_focus_strong,
                            color: Colors.white, size: 20),
                        onPressed: () =>
                            _transformCtrl.value = Matrix4.identity(),
                      ),
                      if (hasLocal)
                        IconButton(
                          tooltip: '另存为',
                          icon: const FdbIcon(FdbIconName.download,
                              size: 20, color: Colors.white),
                          onPressed: _saveCopy,
                        ),
                      IconButton(
                        tooltip: '关闭 (Esc)',
                        icon: const FdbIcon(FdbIconName.infoClose,
                            size: 20, color: Colors.white),
                        onPressed: () => Navigator.pop(context),
                      ),
                    ],
                  ),
                ),

                // Main interactive canvas + left/right gallery arrows
                Expanded(
                  child: Stack(
                    alignment: Alignment.center,
                    children: [
                      GestureDetector(
                        onTap: () => Navigator.pop(context),
                        child: InteractiveViewer(
                          transformationController: _transformCtrl,
                          minScale: 0.4,
                          maxScale: 5.0,
                          child: GestureDetector(
                            onTap: () {},
                            child: RotatedBox(
                              quarterTurns: _quarterTurns,
                              child: hasLocal
                                  ? Image.file(
                                      File(_current.localPath),
                                      fit: BoxFit.contain,
                                    )
                                  : (_current.imageUrl.isNotEmpty
                                      ? Image.network(
                                          _current.imageUrl,
                                          fit: BoxFit.contain,
                                        )
                                      : const Text(
                                          '图片暂不可用',
                                          style:
                                              TextStyle(color: Colors.white70),
                                        )),
                            ),
                          ),
                        ),
                      ),
                      if (hasMulti && _index > 0)
                        Positioned(
                          left: 16,
                          child: _galleryArrow(
                            icon: Icons.chevron_left,
                            onTap: () => _step(-1),
                          ),
                        ),
                      if (hasMulti && _index < widget.items.length - 1)
                        Positioned(
                          right: 16,
                          child: _galleryArrow(
                            icon: Icons.chevron_right,
                            onTap: () => _step(1),
                          ),
                        ),
                    ],
                  ),
                ),

                if (_current.caption.isNotEmpty)
                  Padding(
                    padding: const EdgeInsets.fromLTRB(24, 6, 24, 6),
                    child: Text(
                      _current.caption,
                      textAlign: TextAlign.center,
                      style: const TextStyle(color: Colors.white, fontSize: 14),
                    ),
                  ),

                // Bottom thumbnail filmstrip for multi-image albums
                if (hasMulti)
                  SizedBox(
                    height: 62,
                    child: ListView.separated(
                      scrollDirection: Axis.horizontal,
                      padding: const EdgeInsets.symmetric(
                          horizontal: 20, vertical: 8),
                      itemCount: widget.items.length,
                      separatorBuilder: (_, __) => const SizedBox(width: 6),
                      itemBuilder: (ctx, i) {
                        final it = widget.items[i];
                        final active = i == _index;
                        return GestureDetector(
                          onTap: () => setState(() {
                            _index = i;
                            _quarterTurns = 0;
                            _transformCtrl.value = Matrix4.identity();
                          }),
                          child: AnimatedContainer(
                            duration: const Duration(milliseconds: 140),
                            width: 46,
                            height: 46,
                            decoration: BoxDecoration(
                              borderRadius: BorderRadius.circular(6),
                              border: Border.all(
                                color: active
                                    ? context.fdbColors.accent
                                    : Colors.white24,
                                width: active ? 2.2 : 1,
                              ),
                            ),
                            child: ClipRRect(
                              borderRadius: BorderRadius.circular(4),
                              child: it.localPath.isNotEmpty &&
                                      File(it.localPath).existsSync()
                                  ? Image.file(File(it.localPath),
                                      fit: BoxFit.cover)
                                  : (it.imageUrl.isNotEmpty
                                      ? Image.network(it.imageUrl,
                                          fit: BoxFit.cover)
                                      : const Icon(Icons.image,
                                          color: Colors.white54)),
                            ),
                          ),
                        );
                      },
                    ),
                  ),
              ],
            ),
          ),
        ),
      ),
    );
  }

  Widget _galleryArrow({
    required IconData icon,
    required VoidCallback onTap,
  }) {
    return Material(
      color: Colors.black.withValues(alpha: 0.45),
      shape: const CircleBorder(),
      child: InkWell(
        customBorder: const CircleBorder(),
        onTap: onTap,
        child: SizedBox(
          width: 44,
          height: 44,
          child: Icon(icon, color: Colors.white, size: 28),
        ),
      ),
    );
  }
}

/// Legacy single-image preview dialog preserved for backwards compatibility.
class SendImagePreviewDialog extends StatefulWidget {
  final File? file;
  final Uint8List? memoryBytes;
  final String fileName;
  final String targetTitle;

  const SendImagePreviewDialog({
    super.key,
    this.file,
    this.memoryBytes,
    required this.fileName,
    required this.targetTitle,
  });

  static Future<String?> show(
    BuildContext context, {
    File? file,
    Uint8List? memoryBytes,
    required String fileName,
    required String targetTitle,
  }) {
    return showDialog<String>(
      context: context,
      builder: (_) => SendImagePreviewDialog(
        file: file,
        memoryBytes: memoryBytes,
        fileName: fileName,
        targetTitle: targetTitle,
      ),
    );
  }

  @override
  State<SendImagePreviewDialog> createState() => _SendImagePreviewDialogState();
}

class _SendImagePreviewDialogState extends State<SendImagePreviewDialog> {
  final _captionCtrl = TextEditingController();

  @override
  void dispose() {
    _captionCtrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    return AlertDialog(
      title: Text('发送图片给 ${widget.targetTitle}'),
      content: SizedBox(
        width: 400,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            ClipRRect(
              borderRadius: BorderRadius.circular(12),
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxHeight: 260),
                child: widget.memoryBytes != null
                    ? Image.memory(widget.memoryBytes!, fit: BoxFit.contain)
                    : (widget.file != null
                        ? Image.file(widget.file!, fit: BoxFit.contain)
                        : const SizedBox.shrink()),
              ),
            ),
            const SizedBox(height: 12),
            TextField(
              controller: _captionCtrl,
              autofocus: true,
              decoration: InputDecoration(
                labelText: '图片说明（可选）',
                hintText: widget.fileName,
                filled: true,
                fillColor: fdb.searchBg,
                border: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(10),
                  borderSide: BorderSide.none,
                ),
              ),
              onSubmitted: (_) => Navigator.pop(context, _captionCtrl.text),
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
          onPressed: () => Navigator.pop(context, _captionCtrl.text),
          style: FilledButton.styleFrom(backgroundColor: fdb.accent),
          child: const Text('立即发送'),
        ),
      ],
    );
  }
}
