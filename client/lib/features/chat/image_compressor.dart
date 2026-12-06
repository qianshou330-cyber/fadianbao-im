import 'dart:io';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:image/image.dart' as img;
import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';

import '../../core/models/models.dart';

class PreparedMediaFile {
  final File file;
  final String fileName;
  final int originalBytes;
  final int finalBytes;
  final int width;
  final int height;
  final bool isOriginal;
  final bool isImage;

  const PreparedMediaFile({
    required this.file,
    required this.fileName,
    required this.originalBytes,
    required this.finalBytes,
    required this.width,
    required this.height,
    required this.isOriginal,
    required this.isImage,
  });
}

class ImageDimensions {
  final int width;
  final int height;
  const ImageDimensions(this.width, this.height);
}

/// Pure-Dart background Isolate image compression vs 0-loss Original File engine.
class ImageCompressor {
  static const imageExtensions = {
    '.png',
    '.jpg',
    '.jpeg',
    '.webp',
    '.bmp',
    '.gif',
  };

  static bool isImagePath(String path) =>
      imageExtensions.contains(p.extension(path).toLowerCase());

  static String formatBytes(int bytes) {
    if (bytes < 1024) return '$bytes B';
    if (bytes < 1024 * 1024) return '${(bytes / 1024).toStringAsFixed(1)} KB';
    return '${(bytes / (1024 * 1024)).toStringAsFixed(2)} MB';
  }

  /// Quickly inspects dimensions of an image file without mutating it.
  static Future<ImageDimensions> inspectDimensions(File file) async {
    try {
      final raw = await file.readAsBytes();
      return await Isolate.run(() {
        final decoded = img.decodeImage(raw);
        if (decoded == null) return const ImageDimensions(0, 0);
        return ImageDimensions(decoded.width, decoded.height);
      });
    } catch (_) {
      return const ImageDimensions(0, 0);
    }
  }

  /// Compresses raw image bytes inside a background Isolate according to
  /// [quality]. Under [SendImageQuality.originalFile], returns original bytes
  /// untouched (0-loss!).
  static Future<(Uint8List bytes, int width, int height)> processBytes(
    Uint8List raw,
    SendImageQuality quality,
  ) async {
    if (quality == SendImageQuality.originalFile) {
      final dims = await Isolate.run(() {
        final d = img.decodeImage(raw);
        return d == null ? (0, 0) : (d.width, d.height);
      });
      return (raw, dims.$1, dims.$2);
    }

    final maxDim = quality == SendImageQuality.hd2560 ? 2560 : 1280;
    final jpegQuality = quality == SendImageQuality.hd2560 ? 90 : 85;

    return Isolate.run(() {
      final decoded = img.decodeImage(raw);
      if (decoded == null) return (raw, 0, 0);

      img.Image working = decoded;
      final longest =
          decoded.width >= decoded.height ? decoded.width : decoded.height;
      if (longest > maxDim) {
        if (decoded.width >= decoded.height) {
          working = img.copyResize(
            decoded,
            width: maxDim,
            interpolation: img.Interpolation.linear,
          );
        } else {
          working = img.copyResize(
            decoded,
            height: maxDim,
            interpolation: img.Interpolation.linear,
          );
        }
      }
      final encoded = Uint8List.fromList(
        img.encodeJpg(working, quality: jpegQuality),
      );
      return (encoded, working.width, working.height);
    });
  }

  /// Prepares a local file for sending according to [quality].
  /// - `originalFile`: zero modification, returns original [File] directly.
  /// - `standard1280` / `hd2560`: resizes & encodes JPEG in temp dir.
  static Future<PreparedMediaFile> prepareFile(
    File source, {
    required SendImageQuality quality,
    Directory? tempDirOverride,
  }) async {
    final origSize = await source.length();
    final isImg = isImagePath(source.path);
    final baseName = p.basename(source.path);

    if (!isImg || quality == SendImageQuality.originalFile) {
      final dims =
          isImg ? await inspectDimensions(source) : const ImageDimensions(0, 0);
      return PreparedMediaFile(
        file: source,
        fileName: baseName,
        originalBytes: origSize,
        finalBytes: origSize,
        width: dims.width,
        height: dims.height,
        isOriginal: true,
        isImage: isImg,
      );
    }

    final raw = await source.readAsBytes();
    final (compressed, w, h) = await processBytes(raw, quality);
    Directory dir;
    if (tempDirOverride != null) {
      dir = tempDirOverride;
    } else {
      try {
        dir = await getTemporaryDirectory();
      } catch (_) {
        dir = Directory.systemTemp;
      }
    }
    final stem = p.basenameWithoutExtension(baseName);
    final outName = '${stem}_compressed.jpg';
    final outFile = File(
      p.join(
        dir.path,
        'fdb_cmp_${DateTime.now().microsecondsSinceEpoch}_$outName',
      ),
    );
    await outFile.writeAsBytes(compressed, flush: true);

    return PreparedMediaFile(
      file: outFile,
      fileName: outName,
      originalBytes: origSize,
      finalBytes: compressed.length,
      width: w,
      height: h,
      isOriginal: false,
      isImage: true,
    );
  }
}
