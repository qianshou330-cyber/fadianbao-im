import 'dart:math' as math;
import 'dart:ui';

import 'package:flutter/material.dart';

/// 1:1 Telegram Sparkling Stardust Spoiler overlay for images & albums.
/// Covers child with blurred dark-frosted shimmer dots; tapping smoothly
/// dissipates the veil to reveal the underlying media.
class TgSpoilerOverlay extends StatefulWidget {
  final bool initiallyHidden;
  final bool animate;
  final Widget child;
  final BorderRadius borderRadius;

  const TgSpoilerOverlay({
    super.key,
    required this.initiallyHidden,
    this.animate = true,
    this.borderRadius = const BorderRadius.all(Radius.circular(10)),
    required this.child,
  });

  @override
  State<TgSpoilerOverlay> createState() => _TgSpoilerOverlayState();
}

class _TgSpoilerOverlayState extends State<TgSpoilerOverlay>
    with SingleTickerProviderStateMixin {
  late bool _hidden;
  late final AnimationController _dustCtrl;

  @override
  void initState() {
    super.initState();
    _hidden = widget.initiallyHidden;
    _dustCtrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 2400),
    );
    if (_hidden && widget.animate) {
      _dustCtrl.repeat();
    }
  }

  @override
  void didUpdateWidget(covariant TgSpoilerOverlay oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.animate != widget.animate) {
      if (_hidden && widget.animate) {
        _dustCtrl.repeat();
      } else {
        _dustCtrl.stop();
      }
    }
  }

  @override
  void dispose() {
    _dustCtrl.dispose();
    super.dispose();
  }

  void _reveal() {
    if (!_hidden) return;
    _dustCtrl.stop();
    setState(() => _hidden = false);
  }

  @override
  Widget build(BuildContext context) {
    if (!widget.initiallyHidden) return widget.child;
    return ClipRRect(
      borderRadius: widget.borderRadius,
      child: Stack(
        fit: StackFit.passthrough,
        children: [
          widget.child,
          Positioned.fill(
            child: IgnorePointer(
              ignoring: !_hidden,
              child: AnimatedOpacity(
                opacity: _hidden ? 1.0 : 0.0,
                duration: const Duration(milliseconds: 280),
                curve: Curves.easeOutCubic,
                child: GestureDetector(
                  behavior: HitTestBehavior.opaque,
                  onTap: _reveal,
                  child: Stack(
                    fit: StackFit.expand,
                    children: [
                      BackdropFilter(
                        filter: ImageFilter.blur(sigmaX: 20, sigmaY: 20),
                        child: Container(
                          color: Colors.black.withValues(alpha: 0.34),
                        ),
                      ),
                      AnimatedBuilder(
                        animation: _dustCtrl,
                        builder: (ctx, _) => CustomPaint(
                          painter: _StardustPainter(_dustCtrl.value),
                        ),
                      ),
                      Center(
                        child: Container(
                          padding: const EdgeInsets.symmetric(
                              horizontal: 10, vertical: 5),
                          decoration: BoxDecoration(
                            color: Colors.black.withValues(alpha: 0.45),
                            borderRadius: BorderRadius.circular(14),
                          ),
                          child: const Row(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              Icon(Icons.auto_awesome,
                                  size: 13, color: Colors.white),
                              SizedBox(width: 4),
                              Text(
                                '防剧透 · 点击查看',
                                style: TextStyle(
                                  color: Colors.white,
                                  fontSize: 11.5,
                                  fontWeight: FontWeight.w600,
                                ),
                              ),
                            ],
                          ),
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
    );
  }
}

class _StardustPainter extends CustomPainter {
  final double progress;
  _StardustPainter(this.progress);

  @override
  void paint(Canvas canvas, Size size) {
    final rng = math.Random(2026);
    final paint = Paint()..style = PaintingStyle.fill;
    final count = ((size.width * size.height) / 550).clamp(32, 160).toInt();

    for (var i = 0; i < count; i++) {
      final baseX = rng.nextDouble() * size.width;
      final baseY = rng.nextDouble() * size.height;
      final phase = rng.nextDouble() * math.pi * 2;
      final radius = 0.9 + rng.nextDouble() * 1.4;

      final dx = math.sin(progress * math.pi * 2 + phase) * 5.0;
      final dy = math.cos(progress * math.pi * 2 + phase * 1.3) * 5.0;
      final alpha = 0.25 + 0.65 * (0.5 + 0.5 * math.sin(progress * math.pi * 4 + phase));

      paint.color = Colors.white.withValues(alpha: alpha);
      canvas.drawCircle(
        Offset((baseX + dx) % size.width, (baseY + dy) % size.height),
        radius,
        paint,
      );
    }
  }

  @override
  bool shouldRepaint(covariant _StardustPainter oldDelegate) =>
      oldDelegate.progress != progress;
}
