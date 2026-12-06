import 'dart:async';
import 'dart:math' as math;
import 'dart:ui';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import '../stickers/tgs_sticker_view.dart';

/// 1. 1:1 Telegram `MessageSendingAnimation` (240ms `easeOutQuint` slide + scale + fade)
/// Only triggers when [animate] is true (newly sent/received messages).
class TgMessageEntrance extends StatefulWidget {
  final bool animate;
  final bool isMine;
  final Widget child;

  const TgMessageEntrance({
    super.key,
    required this.animate,
    required this.isMine,
    required this.child,
  });

  @override
  State<TgMessageEntrance> createState() => _TgMessageEntranceState();
}

class _TgMessageEntranceState extends State<TgMessageEntrance>
    with SingleTickerProviderStateMixin {
  AnimationController? _ctrl;

  @override
  void initState() {
    super.initState();
    if (widget.animate) {
      _ctrl = AnimationController(
        vsync: this,
        duration: const Duration(milliseconds: 240),
      )..forward();
    }
  }

  @override
  void dispose() {
    _ctrl?.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final ctrl = _ctrl;
    if (ctrl == null) return widget.child;
    return AnimatedBuilder(
      animation: ctrl,
      builder: (ctx, child) {
        final t = Curves.easeOutQuint.transform(ctrl.value);
        return Opacity(
          opacity: t.clamp(0.0, 1.0),
          child: Transform.translate(
            offset: Offset(0, (1.0 - t) * 18.0),
            child: Transform.scale(
              alignment:
                  widget.isMine ? Alignment.bottomRight : Alignment.bottomLeft,
              scale: 0.92 + 0.08 * t,
              child: child,
            ),
          ),
        );
      },
      child: widget.child,
    );
  }
}

/// 2. 1:1 Telegram Swipe-to-Reply with rubber-band drag damping, 56px haptic
/// threshold, rotating circular reply indicator, and spring return.
class TgSwipeToReply extends StatefulWidget {
  final bool enabled;
  final VoidCallback onReply;
  final Widget child;

  const TgSwipeToReply({
    super.key,
    this.enabled = true,
    required this.onReply,
    required this.child,
  });

  @override
  State<TgSwipeToReply> createState() => _TgSwipeToReplyState();
}

class _TgSwipeToReplyState extends State<TgSwipeToReply>
    with SingleTickerProviderStateMixin {
  static const _threshold = 56.0;
  static const _maxDrag = 72.0;

  double _offset = 0;
  bool _triggered = false;
  late final AnimationController _returnCtrl;
  Animation<double>? _returnAnim;

  @override
  void initState() {
    super.initState();
    _returnCtrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 220),
    )..addListener(() {
        if (_returnAnim != null) {
          setState(() => _offset = _returnAnim!.value);
        }
      });
  }

  @override
  void dispose() {
    _returnCtrl.dispose();
    super.dispose();
  }

  void _onDragUpdate(DragUpdateDetails d) {
    if (!widget.enabled) return;
    _returnCtrl.stop();
    final next = (_offset + d.delta.dx).clamp(-_maxDrag, 0.0);
    if (next.abs() >= _threshold && !_triggered) {
      _triggered = true;
      HapticFeedback.lightImpact();
    } else if (next.abs() < _threshold) {
      _triggered = false;
    }
    setState(() => _offset = next);
  }

  void _onDragEnd(DragEndDetails _) {
    if (!widget.enabled) return;
    final fire = _triggered;
    _triggered = false;
    _returnAnim = Tween<double>(begin: _offset, end: 0).animate(
      CurvedAnimation(parent: _returnCtrl, curve: Curves.easeOutBack),
    );
    _returnCtrl.forward(from: 0);
    if (fire) {
      widget.onReply();
    }
  }

  @override
  Widget build(BuildContext context) {
    if (!widget.enabled) return widget.child;
    final fdb = context.fdbColors;
    final progress = (_offset.abs() / _threshold).clamp(0.0, 1.0);

    return GestureDetector(
      behavior: HitTestBehavior.translucent,
      onHorizontalDragUpdate: _onDragUpdate,
      onHorizontalDragEnd: _onDragEnd,
      child: Stack(
        alignment: Alignment.centerRight,
        children: [
          if (_offset < -2)
            Positioned(
              right: 8,
              child: Opacity(
                opacity: progress,
                child: Transform.scale(
                  scale: 0.65 + 0.35 * progress + (_triggered ? 0.12 : 0.0),
                  child: Container(
                    width: 30,
                    height: 30,
                    decoration: BoxDecoration(
                      shape: BoxShape.circle,
                      color: _triggered
                          ? fdb.accent
                          : Colors.black.withValues(alpha: 0.38),
                    ),
                    child: const Center(
                      child: FdbIcon(
                        FdbIconName.reply,
                        size: 16,
                        color: Colors.white,
                      ),
                    ),
                  ),
                ),
              ),
            ),
          Transform.translate(
            offset: Offset(_offset, 0),
            child: widget.child,
          ),
        ],
      ),
    );
  }
}

/// 3. 1:1 Telegram Floating Dual-Layer Context Menu:
/// - Top pill: 7 emojis bouncing in with 22ms stagger + 1.32x hover zoom
/// - Bottom card: compact frosted rounded action list scaling 160ms from click
class TgContextMenuItem {
  final String value;
  final String label;
  final FdbIconName icon;
  final Color? color;

  const TgContextMenuItem({
    required this.value,
    required this.label,
    required this.icon,
    this.color,
  });
}

class TgContextMenuOverlay {
  static Future<String?> show(
    BuildContext context, {
    required Offset globalPosition,
    required List<String> reactionEmojis,
    required List<TgContextMenuItem> items,
  }) {
    return showGeneralDialog<String>(
      context: context,
      barrierDismissible: true,
      barrierLabel: 'tg_context_menu',
      barrierColor: Colors.black.withValues(alpha: 0.14),
      transitionDuration: const Duration(milliseconds: 160),
      pageBuilder: (ctx, anim, _) => _TgDualLayerMenuWidget(
        anchor: globalPosition,
        reactionEmojis: reactionEmojis,
        items: items,
        animation: anim,
      ),
    );
  }
}

class _TgDualLayerMenuWidget extends StatefulWidget {
  final Offset anchor;
  final List<String> reactionEmojis;
  final List<TgContextMenuItem> items;
  final Animation<double> animation;

  const _TgDualLayerMenuWidget({
    required this.anchor,
    required this.reactionEmojis,
    required this.items,
    required this.animation,
  });

  @override
  State<_TgDualLayerMenuWidget> createState() => _TgDualLayerMenuWidgetState();
}

class _TgDualLayerMenuWidgetState extends State<_TgDualLayerMenuWidget>
    with SingleTickerProviderStateMixin {
  int _hoveredReaction = -1;
  late final AnimationController _staggerCtrl;

  @override
  void initState() {
    super.initState();
    _staggerCtrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 280),
    )..forward();
  }

  @override
  void dispose() {
    _staggerCtrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final media = MediaQuery.of(context).size;
    final menuWidth = 228.0;
    final pillWidth = 278.0;
    final estHeight = widget.items.length * 38.0 + 70.0;

    final left = widget.anchor.dx
        .clamp(12.0, math.max(12.0, media.width - pillWidth - 12))
        .toDouble();
    final top = widget.anchor.dy
        .clamp(16.0, math.max(16.0, media.height - estHeight - 16))
        .toDouble();

    return Stack(
      children: [
        Positioned.fill(
          child: GestureDetector(
            behavior: HitTestBehavior.translucent,
            onTap: () => Navigator.pop(context),
          ),
        ),
        Positioned(
          left: left,
          top: top,
          child: FadeTransition(
            opacity: CurvedAnimation(
              parent: widget.animation,
              curve: Curves.easeOut,
            ),
            child: ScaleTransition(
              alignment: Alignment.topLeft,
              scale: Tween<double>(begin: 0.90, end: 1.0).animate(
                CurvedAnimation(
                  parent: widget.animation,
                  curve: Curves.easeOutCubic,
                ),
              ),
              child: Material(
                color: Colors.transparent,
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    // Top Staggered Reaction Pill
                    Container(
                      key: const Key('tg_reaction_strip_menu'),
                      padding: const EdgeInsets.symmetric(
                          horizontal: 8, vertical: 5),
                      decoration: BoxDecoration(
                        color: fdb.sidebarBg.withValues(alpha: 0.96),
                        borderRadius: BorderRadius.circular(24),
                        border: Border.all(
                            color: fdb.dividerColor.withValues(alpha: 0.8)),
                        boxShadow: [
                          BoxShadow(
                            color: Colors.black.withValues(alpha: 0.18),
                            blurRadius: 16,
                            offset: const Offset(0, 4),
                          ),
                        ],
                      ),
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: List.generate(widget.reactionEmojis.length, (i) {
                          final em = widget.reactionEmojis[i];
                          final start = (i * 0.08).clamp(0.0, 0.55);
                          final end = (start + 0.45).clamp(0.1, 1.0);
                          final itemAnim = CurvedAnimation(
                            parent: _staggerCtrl,
                            curve: Interval(start, end, curve: Curves.easeOutBack),
                          );
                          final hovered = _hoveredReaction == i;
                          return MouseRegion(
                            onEnter: (_) => setState(() => _hoveredReaction = i),
                            onExit: (_) => setState(() => _hoveredReaction = -1),
                            child: ScaleTransition(
                              scale: itemAnim,
                              child: GestureDetector(
                                onTap: () => Navigator.pop(context, 'react:$em'),
                                child: AnimatedScale(
                                  scale: hovered ? 1.32 : 1.0,
                                  duration: const Duration(milliseconds: 120),
                                  curve: Curves.easeOutBack,
                                  child: Padding(
                                    padding: const EdgeInsets.symmetric(
                                        horizontal: 6, vertical: 2),
                                    child: Text(em,
                                        style: const TextStyle(fontSize: 20)),
                                  ),
                                ),
                              ),
                            ),
                          );
                        }),
                      ),
                    ),
                    const SizedBox(height: 6),
                    // Bottom Frosted Rounded Action Menu
                    ClipRRect(
                      borderRadius: BorderRadius.circular(12),
                      child: BackdropFilter(
                        filter: ImageFilter.blur(sigmaX: 10, sigmaY: 10),
                        child: Container(
                          width: menuWidth,
                          padding: const EdgeInsets.symmetric(vertical: 4),
                          decoration: BoxDecoration(
                            color: fdb.sidebarBg.withValues(alpha: 0.94),
                            borderRadius: BorderRadius.circular(12),
                            border: Border.all(
                                color: fdb.dividerColor.withValues(alpha: 0.8)),
                            boxShadow: [
                              BoxShadow(
                                color: Colors.black.withValues(alpha: 0.18),
                                blurRadius: 18,
                                offset: const Offset(0, 6),
                              ),
                            ],
                          ),
                          child: Column(
                            mainAxisSize: MainAxisSize.min,
                            children: widget.items.map((item) {
                              return InkWell(
                                onTap: () => Navigator.pop(context, item.value),
                                child: Padding(
                                  padding: const EdgeInsets.symmetric(
                                      horizontal: 14, vertical: 8.5),
                                  child: Row(
                                    children: [
                                      FdbIcon(
                                        item.icon,
                                        size: 17,
                                        color: item.color ?? fdb.subtleText,
                                      ),
                                      const SizedBox(width: 12),
                                      Expanded(
                                        child: Text(
                                          item.label,
                                          style: TextStyle(
                                            fontSize: 13.5,
                                            fontWeight: FontWeight.w500,
                                            color: item.color,
                                          ),
                                        ),
                                      ),
                                    ],
                                  ),
                                ),
                              );
                            }).toList(),
                          ),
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
    );
  }
}

/// 4. Reaction Pill with spring pop & vertical rolling counter (`AnimatedSwitcher`)
class TgReactionPill extends StatefulWidget {
  final String emoji;
  final int count;
  final bool reactedByMe;
  final bool animate;
  final VoidCallback onTap;

  const TgReactionPill({
    super.key,
    required this.emoji,
    required this.count,
    required this.reactedByMe,
    this.animate = true,
    required this.onTap,
  });

  @override
  State<TgReactionPill> createState() => _TgReactionPillState();
}

class _TgReactionPillState extends State<TgReactionPill>
    with SingleTickerProviderStateMixin {
  late final AnimationController _popCtrl;
  late final Animation<double> _popScale;

  @override
  void initState() {
    super.initState();
    _popCtrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 280),
    );
    _popScale = TweenSequence<double>([
      TweenSequenceItem(tween: Tween(begin: 1.0, end: 1.24), weight: 45),
      TweenSequenceItem(tween: Tween(begin: 1.24, end: 0.94), weight: 30),
      TweenSequenceItem(tween: Tween(begin: 0.94, end: 1.0), weight: 25),
    ]).animate(CurvedAnimation(parent: _popCtrl, curve: Curves.easeOut));
  }

  @override
  void didUpdateWidget(covariant TgReactionPill oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.animate &&
        (oldWidget.count != widget.count ||
            oldWidget.reactedByMe != widget.reactedByMe)) {
      _popCtrl.forward(from: 0);
    }
  }

  @override
  void dispose() {
    _popCtrl.dispose();
    super.dispose();
  }

  void _handleTap(TapUpDetails details) {
    if (widget.animate) {
      _popCtrl.forward(from: 0);
      TgReactionBurstOverlay.show(
        context,
        origin: details.globalPosition,
        emoji: widget.emoji,
      );
    }
    widget.onTap();
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    return GestureDetector(
      onTapUp: _handleTap,
      child: ScaleTransition(
        scale: _popScale,
        child: AnimatedContainer(
          duration: const Duration(milliseconds: 160),
          padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 3),
          decoration: BoxDecoration(
            color: widget.reactedByMe
                ? fdb.accent.withValues(alpha: 0.22)
                : fdb.sidebarBg.withValues(alpha: 0.92),
            borderRadius: BorderRadius.circular(14),
            border: Border.all(
              color: widget.reactedByMe ? fdb.accent : fdb.dividerColor,
            ),
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Text(widget.emoji, style: const TextStyle(fontSize: 13)),
              const SizedBox(width: 4),
              AnimatedSwitcher(
                duration: const Duration(milliseconds: 180),
                transitionBuilder: (child, anim) => SlideTransition(
                  position: Tween<Offset>(
                    begin: const Offset(0, 0.45),
                    end: Offset.zero,
                  ).animate(anim),
                  child: FadeTransition(opacity: anim, child: child),
                ),
                child: Text(
                  '${widget.count}',
                  key: ValueKey(widget.count),
                  style: TextStyle(
                    fontSize: 11.5,
                    fontWeight: FontWeight.w700,
                    color: widget.reactedByMe ? fdb.accent : null,
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// 5. Radial Emoji & Sparkle Particle Burst Overlay on reaction tap
class TgReactionBurstOverlay {
  static void show(
    BuildContext context, {
    required Offset origin,
    required String emoji,
  }) {
    final overlay = Overlay.maybeOf(context);
    if (overlay == null) return;
    late OverlayEntry entry;
    entry = OverlayEntry(
      builder: (_) => _ReactionBurstWidget(
        origin: origin,
        emoji: emoji,
        onDone: () {
          if (entry.mounted) entry.remove();
        },
      ),
    );
    overlay.insert(entry);
  }
}

class _ReactionBurstWidget extends StatefulWidget {
  final Offset origin;
  final String emoji;
  final VoidCallback onDone;

  const _ReactionBurstWidget({
    required this.origin,
    required this.emoji,
    required this.onDone,
  });

  @override
  State<_ReactionBurstWidget> createState() => _ReactionBurstWidgetState();
}

class _ReactionBurstWidgetState extends State<_ReactionBurstWidget>
    with SingleTickerProviderStateMixin {
  late final AnimationController _ctrl;

  @override
  void initState() {
    super.initState();
    _ctrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 520),
    )
      ..addStatusListener((s) {
        if (s == AnimationStatus.completed) widget.onDone();
      })
      ..forward();
  }

  @override
  void dispose() {
    _ctrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return IgnorePointer(
      child: AnimatedBuilder(
        animation: _ctrl,
        builder: (ctx, _) => CustomPaint(
          size: MediaQuery.of(ctx).size,
          painter: _BurstParticlesPainter(
            origin: widget.origin,
            progress: _ctrl.value,
          ),
        ),
      ),
    );
  }
}

class _BurstParticlesPainter extends CustomPainter {
  final Offset origin;
  final double progress;

  _BurstParticlesPainter({required this.origin, required this.progress});

  static const _colors = [
    Color(0xFF419FD9),
    Color(0xFFFFB703),
    Color(0xFFE63946),
    Color(0xFF22C55E),
    Color(0xFF8B5CF6),
    Color(0xFFEC4899),
  ];

  @override
  void paint(Canvas canvas, Size size) {
    final t = Curves.easeOutCubic.transform(progress);
    final opacity = (1.0 - progress).clamp(0.0, 1.0);
    final paint = Paint()..style = PaintingStyle.fill;

    const count = 10;
    for (var i = 0; i < count; i++) {
      final angle = (math.pi * 2 / count) * i + 0.3;
      final dist = 10.0 + t * (28.0 + (i % 3) * 10.0);
      final pos = Offset(
        origin.dx + math.cos(angle) * dist,
        origin.dy + math.sin(angle) * dist - t * 8.0,
      );
      final r = (3.4 - t * 2.2).clamp(0.6, 4.0);
      paint.color = _colors[i % _colors.length].withValues(alpha: opacity);
      canvas.drawCircle(pos, r, paint);
    }
  }

  @override
  bool shouldRepaint(covariant _BurstParticlesPainter oldDelegate) =>
      oldDelegate.progress != progress;
}

/// 6. 1:1 Official Telegram Dark Translucent Pill Toast with live `.tgs` icon!
class TgAnimatedToast {
  static OverlayEntry? _activeEntry;
  static Timer? _dismissTimer;

  static void dismiss() {
    _dismissTimer?.cancel();
    _dismissTimer = null;
    if (_activeEntry?.mounted == true) {
      _activeEntry?.remove();
    }
    _activeEntry = null;
  }

  static void show(
    BuildContext context,
    String message, {
    String? tgsAsset,
    bool animate = true,
    Duration duration = const Duration(milliseconds: 2200),
  }) {
    final overlay = Overlay.maybeOf(context);
    if (overlay == null) return;
    dismiss();

    final entry = OverlayEntry(
      builder: (ctx) => Positioned(
        top: 66,
        left: 0,
        right: 0,
        child: IgnorePointer(
          child: Center(
            child: TweenAnimationBuilder<double>(
              tween: Tween(begin: 0.0, end: 1.0),
              duration: const Duration(milliseconds: 180),
              curve: Curves.easeOutCubic,
              builder: (c, v, child) => Opacity(
                opacity: v,
                child: Transform.translate(
                  offset: Offset(0, (1 - v) * -10),
                  child: child,
                ),
              ),
              child: Material(
                color: Colors.transparent,
                child: Container(
                  key: const Key('tg_animated_toast'),
                  constraints: const BoxConstraints(maxWidth: 420),
                  padding:
                      const EdgeInsets.symmetric(horizontal: 14, vertical: 9),
                  decoration: BoxDecoration(
                    color: const Color(0xDD1A222C),
                    borderRadius: BorderRadius.circular(12),
                    boxShadow: [
                      BoxShadow(
                        color: Colors.black.withValues(alpha: 0.24),
                        blurRadius: 16,
                        offset: const Offset(0, 4),
                      ),
                    ],
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      if (tgsAsset != null && tgsAsset.isNotEmpty) ...[
                        TgsStickerView(
                          assetPath: tgsAsset,
                          size: 24,
                          animate: animate,
                          repeat: false,
                          fallbackEmoji: '✓',
                        ),
                        const SizedBox(width: 9),
                      ],
                      Flexible(
                        child: Text(
                          message,
                          maxLines: 2,
                          overflow: TextOverflow.ellipsis,
                          style: const TextStyle(
                            color: Colors.white,
                            fontSize: 13,
                            fontWeight: FontWeight.w500,
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    );
    _activeEntry = entry;
    overlay.insert(entry);
    _dismissTimer = Timer(duration, dismiss);
  }
}

/// 7. Silky 3-Dot Wave Typing Indicator
class TgTypingDots extends StatefulWidget {
  final Color color;
  final bool animate;

  const TgTypingDots({
    super.key,
    required this.color,
    this.animate = true,
  });

  @override
  State<TgTypingDots> createState() => _TgTypingDotsState();
}

class _TgTypingDotsState extends State<TgTypingDots>
    with SingleTickerProviderStateMixin {
  late final AnimationController _ctrl;

  @override
  void initState() {
    super.initState();
    _ctrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 900),
    );
    if (widget.animate) _ctrl.repeat();
  }

  @override
  void dispose() {
    _ctrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: _ctrl,
      builder: (_, __) => Row(
        mainAxisSize: MainAxisSize.min,
        children: List.generate(3, (i) {
          final phase = (_ctrl.value * math.pi * 2) - i * 0.8;
          final dy = widget.animate ? math.sin(phase) * 2.2 : 0.0;
          return Transform.translate(
            offset: Offset(0, dy),
            child: Container(
              width: 4.5,
              height: 4.5,
              margin: const EdgeInsets.symmetric(horizontal: 1.5),
              decoration: BoxDecoration(
                color: widget.color,
                shape: BoxShape.circle,
              ),
            ),
          );
        }),
      ),
    );
  }
}

/// 8. Voice Recording Pulsing Dual-Ring Indicator + Waveform Bars
class TgVoiceRecordPulse extends StatefulWidget {
  final Color color;
  final bool animate;

  const TgVoiceRecordPulse({
    super.key,
    required this.color,
    this.animate = true,
  });

  @override
  State<TgVoiceRecordPulse> createState() => _TgVoiceRecordPulseState();
}

class _TgVoiceRecordPulseState extends State<TgVoiceRecordPulse>
    with SingleTickerProviderStateMixin {
  late final AnimationController _ctrl;

  @override
  void initState() {
    super.initState();
    _ctrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 1100),
    );
    if (widget.animate) _ctrl.repeat();
  }

  @override
  void dispose() {
    _ctrl.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return AnimatedBuilder(
      animation: _ctrl,
      builder: (_, __) {
        final t = _ctrl.value;
        return Row(
          mainAxisSize: MainAxisSize.min,
          children: List.generate(7, (i) {
            final wave = 0.35 + 0.65 * (0.5 + 0.5 * math.sin(t * math.pi * 2 + i * 0.9));
            return Container(
              width: 3,
              height: 6 + wave * 12,
              margin: const EdgeInsets.symmetric(horizontal: 1.5),
              decoration: BoxDecoration(
                color: widget.color,
                borderRadius: BorderRadius.circular(2),
              ),
            );
          }),
        );
      },
    );
  }
}
