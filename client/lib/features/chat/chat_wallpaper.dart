import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/material.dart';

import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';

/// Telegram-authentic chat canvas background supporting TG Classic Doodle
/// (default), 4 additional procedural themes, and custom local wallpaper images.
class ChatWallpaper extends StatelessWidget {
  final WallpaperPreset preset;
  final String customImagePath;
  final Widget child;

  const ChatWallpaper({
    super.key,
    required this.preset,
    this.customImagePath = '',
    required this.child,
  });

  @override
  Widget build(BuildContext context) {
    final isDark = Theme.of(context).brightness == Brightness.dark;
    final fdb = context.fdbColors;

    return Stack(
      fit: StackFit.expand,
      children: [
        _buildBackdrop(isDark, fdb),
        child,
      ],
    );
  }

  Widget _buildBackdrop(bool isDark, FaDianBaoColors fdb) {
    if (preset == WallpaperPreset.customImage &&
        customImagePath.isNotEmpty &&
        File(customImagePath).existsSync()) {
      return Stack(
        fit: StackFit.expand,
        children: [
          Image.file(
            File(customImagePath),
            fit: BoxFit.cover,
            errorBuilder: (_, __, ___) => ColoredBox(color: fdb.chatCanvasBg),
          ),
          ColoredBox(
            color: isDark
                ? Colors.black.withValues(alpha: 0.42)
                : Colors.white.withValues(alpha: 0.14),
          ),
        ],
      );
    }

    switch (preset) {
      case WallpaperPreset.tgClassicDoodle:
        return DecoratedBox(
          decoration: BoxDecoration(
            gradient: LinearGradient(
              begin: Alignment.topLeft,
              end: Alignment.bottomRight,
              colors: isDark
                  ? [
                      fdb.chatCanvasBg,
                      Color.lerp(fdb.chatCanvasBg, fdb.dialogActiveBg, 0.14)!,
                      fdb.chatCanvasBg,
                    ]
                  : const [
                      Color(0xFFCADDB8),
                      Color(0xFFDCE6C6),
                      Color(0xFFBDDBBD),
                      Color(0xFFD5E4C5),
                    ],
            ),
          ),
          child: CustomPaint(
            painter: _TgDoodlePainter(isDark: isDark),
          ),
        );

      case WallpaperPreset.emeraldPattern:
        return DecoratedBox(
          decoration: BoxDecoration(
            gradient: LinearGradient(
              begin: Alignment.topLeft,
              end: Alignment.bottomRight,
              colors: isDark
                  ? const [Color(0xFF091610), Color(0xFF0E2318), Color(0xFF08120D)]
                  : const [Color(0xFFE7F5EC), Color(0xFFDDF0E4), Color(0xFFEBF6EE)],
            ),
          ),
          child: CustomPaint(
            painter: _EmeraldPatternPainter(isDark: isDark),
          ),
        );

      case WallpaperPreset.midnightAurora:
        return DecoratedBox(
          decoration: BoxDecoration(
            gradient: LinearGradient(
              begin: Alignment.topRight,
              end: Alignment.bottomLeft,
              colors: isDark
                  ? const [Color(0xFF081A24), Color(0xFF0D2620), Color(0xFF07131B)]
                  : const [Color(0xFFE1F3F2), Color(0xFFE5F0FA), Color(0xFFE7F5EE)],
            ),
          ),
          child: CustomPaint(
            painter: _AuroraPainter(isDark: isDark),
          ),
        );

      case WallpaperPreset.minimalDots:
        return ColoredBox(
          color: isDark ? const Color(0xFF0C1511) : const Color(0xFFF5F8F6),
          child: CustomPaint(
            painter: _MinimalDotsPainter(isDark: isDark),
          ),
        );

      case WallpaperPreset.pureSolid:
      case WallpaperPreset.customImage:
        return ColoredBox(color: fdb.chatCanvasBg);
    }
  }
}

/// Delicate Telegram-style subtle repeating vector motifs (chat bubbles, stars,
/// paper planes, locks, waves) matching official TG Desktop default wallpaper.
class _TgDoodlePainter extends CustomPainter {
  final bool isDark;
  const _TgDoodlePainter({required this.isDark});

  @override
  void paint(Canvas canvas, Size size) {
    final paint = Paint()
      ..color = isDark
          ? const Color(0xFF5EB5F7).withValues(alpha: 0.045)
          : const Color(0xFF4F7A4A).withValues(alpha: 0.105)
      ..style = PaintingStyle.stroke
      ..strokeWidth = 1.35
      ..strokeCap = StrokeCap.round
      ..strokeJoin = StrokeJoin.round;

    const tile = 92.0;
    var row = 0;
    for (double y = 18; y < size.height + tile; y += tile) {
      var col = 0;
      final shiftX = row.isOdd ? tile * 0.5 : 0.0;
      for (double x = 18 - shiftX; x < size.width + tile; x += tile) {
        final kind = (row * 3 + col) % 4;
        if (kind == 0) {
          // Paper plane motif
          final path = Path()
            ..moveTo(x - 9, y + 1)
            ..lineTo(x + 9, y - 6)
            ..lineTo(x + 3, y + 8)
            ..lineTo(x - 1, y + 2)
            ..close();
          canvas.drawPath(path, paint);
        } else if (kind == 1) {
          // Chat bubble motif
          final rect = RRect.fromRectAndRadius(
            Rect.fromCenter(center: Offset(x, y), width: 17, height: 12),
            const Radius.circular(5),
          );
          canvas.drawRRect(rect, paint);
        } else if (kind == 2) {
          // Four-point sparkle / star motif
          canvas.drawLine(Offset(x - 6, y), Offset(x + 6, y), paint);
          canvas.drawLine(Offset(x, y - 6), Offset(x, y + 6), paint);
          canvas.drawCircle(Offset(x, y), 2.2, paint);
        } else {
          // Signal arc / cloud dot motif
          canvas.drawArc(
            Rect.fromCircle(center: Offset(x, y + 3), radius: 7),
            math.pi * 1.15,
            math.pi * 0.7,
            false,
            paint,
          );
          canvas.drawCircle(Offset(x, y + 4), 1.6, paint);
        }
        col++;
      }
      row++;
    }
  }

  @override
  bool shouldRepaint(covariant _TgDoodlePainter oldDelegate) =>
      oldDelegate.isDark != isDark;
}

class _EmeraldPatternPainter extends CustomPainter {
  final bool isDark;
  const _EmeraldPatternPainter({required this.isDark});

  @override
  void paint(Canvas canvas, Size size) {
    final strokeColor = isDark
        ? const Color(0xFF22C55E).withValues(alpha: 0.06)
        : const Color(0xFF15803D).withValues(alpha: 0.065);
    final paint = Paint()
      ..color = strokeColor
      ..strokeWidth = 1.2
      ..style = PaintingStyle.stroke;

    const step = 44.0;
    for (double x = -size.height; x < size.width + size.height; x += step) {
      canvas.drawLine(
        Offset(x, 0),
        Offset(x + size.height * 0.6, size.height),
        paint,
      );
    }

    final motifPaint = Paint()
      ..color = isDark
          ? const Color(0xFF4ADE80).withValues(alpha: 0.05)
          : const Color(0xFF16A34A).withValues(alpha: 0.07)
      ..style = PaintingStyle.stroke
      ..strokeWidth = 1.3;

    const tile = 96.0;
    for (double y = 24; y < size.height + tile; y += tile) {
      for (double x = 24; x < size.width + tile; x += tile) {
        final offsetX = ((y ~/ tile).isEven ? 0.0 : tile / 2);
        final cx = x + offsetX;
        final path = Path()
          ..moveTo(cx - 8, y)
          ..lineTo(cx + 8, y - 5)
          ..lineTo(cx + 2, y + 7)
          ..close();
        canvas.drawPath(path, motifPaint);
      }
    }
  }

  @override
  bool shouldRepaint(covariant _EmeraldPatternPainter oldDelegate) =>
      oldDelegate.isDark != isDark;
}

class _AuroraPainter extends CustomPainter {
  final bool isDark;
  const _AuroraPainter({required this.isDark});

  @override
  void paint(Canvas canvas, Size size) {
    final blobs = [
      (
        Offset(size.width * 0.2, size.height * 0.25),
        math.max(size.width, size.height) * 0.34,
        isDark
            ? const Color(0xFF10B981).withValues(alpha: 0.12)
            : const Color(0xFF34D399).withValues(alpha: 0.16),
      ),
      (
        Offset(size.width * 0.82, size.height * 0.72),
        math.max(size.width, size.height) * 0.38,
        isDark
            ? const Color(0xFF0EA5E9).withValues(alpha: 0.10)
            : const Color(0xFF38BDF8).withValues(alpha: 0.15),
      ),
    ];
    for (final (center, radius, color) in blobs) {
      final paint = Paint()
        ..shader = RadialGradient(
          colors: [color, color.withValues(alpha: 0)],
        ).createShader(Rect.fromCircle(center: center, radius: radius));
      canvas.drawCircle(center, radius, paint);
    }
  }

  @override
  bool shouldRepaint(covariant _AuroraPainter oldDelegate) =>
      oldDelegate.isDark != isDark;
}

class _MinimalDotsPainter extends CustomPainter {
  final bool isDark;
  const _MinimalDotsPainter({required this.isDark});

  @override
  void paint(Canvas canvas, Size size) {
    final paint = Paint()
      ..color = isDark
          ? Colors.white.withValues(alpha: 0.06)
          : const Color(0xFF16A34A).withValues(alpha: 0.10);
    const spacing = 22.0;
    for (double y = 11; y < size.height; y += spacing) {
      for (double x = 11; x < size.width; x += spacing) {
        canvas.drawCircle(Offset(x, y), 1.3, paint);
      }
    }
  }

  @override
  bool shouldRepaint(covariant _MinimalDotsPainter oldDelegate) =>
      oldDelegate.isDark != isDark;
}
