import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';

import '../../brand/brand_config.dart';
import '../../theme/fdb_icons.dart';
import '../updater/update_service.dart';

/// Fullscreen zoomable image viewer (Lightbox) matching Telegram Desktop UX.
class ImageLightboxDialog extends StatefulWidget {
  final String? localPath;
  final String? imageUrl;
  final String title;
  final String caption;

  const ImageLightboxDialog({
    super.key,
    this.localPath,
    this.imageUrl,
    this.title = '图片预览',
    this.caption = '',
  });

  static Future<void> show(
    BuildContext context, {
    String? localPath,
    String? imageUrl,
    String title = '图片预览',
    String caption = '',
  }) {
    return showDialog<void>(
      context: context,
      barrierColor: Colors.black.withValues(alpha: 0.88),
      builder: (_) => ImageLightboxDialog(
        localPath: localPath,
        imageUrl: imageUrl,
        title: title,
        caption: caption,
      ),
    );
  }

  @override
  State<ImageLightboxDialog> createState() => _ImageLightboxDialogState();
}

class _ImageLightboxDialogState extends State<ImageLightboxDialog> {
  final _transformCtrl = TransformationController();
  double _zoom = 1.0;

  @override
  void dispose() {
    _transformCtrl.dispose();
    super.dispose();
  }

  void _setZoom(double next) {
    final clamped = next.clamp(0.5, 4.0);
    setState(() {
      _zoom = clamped;
      _transformCtrl.value = Matrix4.identity()..scale(clamped);
    });
  }

  Future<void> _saveLocalCopy() async {
    try {
      if (widget.localPath != null && File(widget.localPath!).existsSync()) {
        final docs = await getApplicationDocumentsDirectory();
        final base = p.basename(widget.localPath!);
        final dest = p.join(
            docs.path, 'FaDianBao_${DateTime.now().millisecondsSinceEpoch}_$base');
        await File(widget.localPath!).copy(dest);
        if (mounted) {
          ScaffoldMessenger.of(context).showSnackBar(
            SnackBar(
              content: Text('图片已另存至：$dest'),
              action: SnackBarAction(
                label: '打开',
                onPressed: () => UpdateService.openLocalFile(dest),
              ),
            ),
          );
        }
      } else if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          const SnackBar(content: Text('当前为远程图片链接，可直接右键另存或下载')),
        );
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
    Widget content;
    if (widget.localPath != null &&
        widget.localPath!.isNotEmpty &&
        File(widget.localPath!).existsSync()) {
      content = Image.file(File(widget.localPath!), fit: BoxFit.contain);
    } else if (widget.imageUrl != null && widget.imageUrl!.isNotEmpty) {
      content = Image.network(widget.imageUrl!, fit: BoxFit.contain);
    } else {
      content = const Center(
        child: Text('无法加载图片资源', style: TextStyle(color: Colors.white70)),
      );
    }

    return Dialog.fullscreen(
      backgroundColor: Colors.transparent,
      child: Stack(
        children: [
          Positioned.fill(
            child: GestureDetector(
              onTap: () => Navigator.pop(context),
              child: const ColoredBox(color: Colors.transparent),
            ),
          ),
          Center(
            child: InteractiveViewer(
              transformationController: _transformCtrl,
              minScale: 0.5,
              maxScale: 5.0,
              onInteractionEnd: (_) {
                setState(() {
                  _zoom = _transformCtrl.value.getMaxScaleOnAxis();
                });
              },
              child: content,
            ),
          ),
          // Top toolbar
          Positioned(
            top: 0,
            left: 0,
            right: 0,
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 12),
              color: Colors.black54,
              child: Row(
                children: [
                  Expanded(
                    child: Text(
                      widget.title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: const TextStyle(
                        color: Colors.white,
                        fontSize: 15,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
                  IconButton(
                    tooltip: '缩小',
                    icon: const Icon(Icons.zoom_out, color: Colors.white),
                    onPressed: () => _setZoom(_zoom - 0.35),
                  ),
                  Text(
                    '${(_zoom * 100).round()}%',
                    style: const TextStyle(color: Colors.white70, fontSize: 12),
                  ),
                  IconButton(
                    tooltip: '放大',
                    icon: const Icon(Icons.zoom_in, color: Colors.white),
                    onPressed: () => _setZoom(_zoom + 0.35),
                  ),
                  IconButton(
                    tooltip: '重置大小',
                    icon: const Icon(Icons.fit_screen, color: Colors.white),
                    onPressed: () => _setZoom(1.0),
                  ),
                  IconButton(
                    tooltip: '另存为图片',
                    icon: const FdbIcon(FdbIconName.saveImage,
                        size: 20, color: Colors.white),
                    onPressed: _saveLocalCopy,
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
          ),
          if (widget.caption.isNotEmpty)
            Positioned(
              left: 0,
              right: 0,
              bottom: 0,
              child: Container(
                padding:
                    const EdgeInsets.symmetric(horizontal: 20, vertical: 14),
                color: Colors.black54,
                child: Text(
                  widget.caption,
                  textAlign: TextAlign.center,
                  style: const TextStyle(color: Colors.white, fontSize: 14),
                ),
              ),
            ),
        ],
      ),
    );
  }
}

/// Preview & Caption confirmation modal used for Ctrl+V clipboard image paste
/// and Drag & Drop image sending.
class SendImagePreviewDialog extends StatefulWidget {
  final Uint8List? memoryBytes;
  final File? file;
  final String fileName;
  final String targetTitle;

  const SendImagePreviewDialog({
    super.key,
    this.memoryBytes,
    this.file,
    required this.fileName,
    required this.targetTitle,
  });

  /// Returns caption text if user confirmed sending, or `null` if cancelled.
  static Future<String?> show(
    BuildContext context, {
    Uint8List? memoryBytes,
    File? file,
    required String fileName,
    required String targetTitle,
  }) {
    return showDialog<String>(
      context: context,
      builder: (_) => SendImagePreviewDialog(
        memoryBytes: memoryBytes,
        file: file,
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
    return AlertDialog(
      title: Row(
        children: [
          const FdbIcon(FdbIconName.infoMediaPhoto,
              size: 20, color: BrandConfig.primaryColor),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              '发送图片给 ${widget.targetTitle}',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: const TextStyle(fontSize: 16, fontWeight: FontWeight.w700),
            ),
          ),
        ],
      ),
      content: SizedBox(
        width: 420,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            ClipRRect(
              borderRadius: BorderRadius.circular(12),
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxHeight: 280),
                child: widget.memoryBytes != null
                    ? Image.memory(widget.memoryBytes!, fit: BoxFit.contain)
                    : (widget.file != null
                        ? Image.file(widget.file!, fit: BoxFit.contain)
                        : const SizedBox(height: 120)),
              ),
            ),
            const SizedBox(height: 12),
            TextField(
              controller: _captionCtrl,
              autofocus: true,
              decoration: InputDecoration(
                labelText: '添加图片说明（选填）',
                hintText: widget.fileName,
                isDense: true,
              ),
              onSubmitted: (v) => Navigator.pop(context, v.trim()),
            ),
          ],
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('取消'),
        ),
        FilledButton.icon(
          onPressed: () => Navigator.pop(context, _captionCtrl.text.trim()),
          icon: const FdbIcon(FdbIconName.send, size: 16, color: Colors.white),
          label: const Text('确认发送'),
        ),
      ],
    );
  }
}
