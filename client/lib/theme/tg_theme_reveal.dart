import 'dart:math' as math;
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';

/// 1:1 Telegram signature 380ms Circular Reveal Day/Night Theme transition.
/// Captures the pre-switch screen frame via [RepaintBoundary] and radially
/// reveals the new theme expanding smoothly from the user's tap coordinates.
class TgCircularRevealScope extends StatefulWidget {
  final Widget child;
  final bool enabled;

  const TgCircularRevealScope({
    super.key,
    required this.child,
    this.enabled = true,
  });

  static TgCircularRevealScopeState? maybeOf(BuildContext context) {
    return context.findAncestorStateOfType<TgCircularRevealScopeState>();
  }

  @override
  State<TgCircularRevealScope> createState() => TgCircularRevealScopeState();
}

class TgCircularRevealScopeState extends State<TgCircularRevealScope>
    with SingleTickerProviderStateMixin {
  final GlobalKey _boundaryKey = GlobalKey();
  late final AnimationController _ctrl;
  ui.Image? _snapshot;
  Offset _origin = Offset.zero;
  bool _animating = false;

  @override
  void initState() {
    super.initState();
    _ctrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 380),
    )..addStatusListener((status) {
        if (status == AnimationStatus.completed) {
          _snapshot?.dispose();
          _snapshot = null;
          if (mounted) {
            setState(() => _animating = false);
          }
        }
      });
  }

  @override
  void dispose() {
    _snapshot?.dispose();
    _ctrl.dispose();
    super.dispose();
  }

  /// Captures current theme frame, invokes [onSwitchTheme], then plays the
  /// 380ms expanding circular reveal centered at [globalOrigin].
  Future<void> triggerThemeReveal({
    required Offset globalOrigin,
    required VoidCallback onSwitchTheme,
  }) async {
    if (!widget.enabled || _animating) {
      onSwitchTheme();
      return;
    }
    try {
      final renderObj = _boundaryKey.currentContext?.findRenderObject();
      if (renderObj is RenderRepaintBoundary) {
        final dpr = MediaQuery.of(context).devicePixelRatio;
        final img = await renderObj.toImage(pixelRatio: dpr.clamp(1.0, 2.0));
        _snapshot?.dispose();
        _snapshot = img;
        final box = renderObj as RenderBox;
        _origin = box.globalToLocal(globalOrigin);
        setState(() => _animating = true);
        onSwitchTheme();
        await _ctrl.forward(from: 0);
        return;
      }
    } catch (_) {
      // Gracefully fall back if rendering snapshot is unavailable (e.g. headless test)
    }
    onSwitchTheme();
  }

  @override
  Widget build(BuildContext context) {
    return Stack(
      fit: StackFit.expand,
      children: [
        RepaintBoundary(
          key: _boundaryKey,
          child: widget.child,
        ),
        if (_animating && _snapshot != null)
          Positioned.fill(
            child: IgnorePointer(
              child: AnimatedBuilder(
                animation: _ctrl,
                builder: (ctx, _) {
                  final t = Curves.easeInOutCubic.transform(_ctrl.value);
                  return ClipPath(
                    clipper: _InvertedCircleRevealClipper(
                      center: _origin,
                      progress: t,
                    ),
                    child: RawImage(
                      image: _snapshot,
                      fit: BoxFit.fill,
                    ),
                  );
                },
              ),
            ),
          ),
      ],
    );
  }
}

class _InvertedCircleRevealClipper extends CustomClipper<Path> {
  final Offset center;
  final double progress;

  _InvertedCircleRevealClipper({required this.center, required this.progress});

  @override
  Path getClip(Size size) {
    final maxDx = math.max(center.dx, size.width - center.dx);
    final maxDy = math.max(center.dy, size.height - center.dy);
    final maxR = math.sqrt(maxDx * maxDx + maxDy * maxDy);
    final currentR = maxR * progress;

    // Show old snapshot OUTSIDE the expanding circle, revealing the new theme INSIDE!
    final outer = Path()..addRect(Offset.zero & size);
    final hole = Path()
      ..addOval(Rect.fromCircle(center: center, radius: currentR));
    return Path.combine(PathOperation.difference, outer, hole);
  }

  @override
  bool shouldReclip(covariant _InvertedCircleRevealClipper oldClipper) =>
      oldClipper.progress != progress || oldClipper.center != center;
}
