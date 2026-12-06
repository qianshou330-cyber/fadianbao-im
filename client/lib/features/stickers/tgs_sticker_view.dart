import 'dart:io';

import 'package:flutter/material.dart';
import 'package:lottie/lottie.dart';

/// Pure-Dart 60fps Telegram `.tgs` (gzipped Lottie JSON), `.json` Lottie,
/// and `.webp/.png` sticker renderer with optional tap spring-bounce replay.
class TgsStickerView extends StatefulWidget {
  final String assetPath;
  final String localPath;
  final String mediaUrl;
  final String format; // 'tgs' | 'lottie_json' | 'webp' | 'png'
  final String fallbackEmoji;
  final double size;
  final bool animate;
  final bool repeat;
  final bool playOnceOnTap;
  final VoidCallback? onTap;

  const TgsStickerView({
    super.key,
    this.assetPath = '',
    this.localPath = '',
    this.mediaUrl = '',
    this.format = 'tgs',
    this.fallbackEmoji = '✨',
    this.size = 176,
    this.animate = true,
    this.repeat = true,
    this.playOnceOnTap = false,
    this.onTap,
  });

  @override
  State<TgsStickerView> createState() => _TgsStickerViewState();
}

class _TgsStickerViewState extends State<TgsStickerView>
    with TickerProviderStateMixin {
  late final AnimationController _lottieCtrl;
  late final AnimationController _bounceCtrl;
  late final Animation<double> _bounceScale;
  bool _loaded = false;

  bool get _isTgs =>
      widget.format == 'tgs' ||
      widget.assetPath.toLowerCase().endsWith('.tgs') ||
      widget.localPath.toLowerCase().endsWith('.tgs') ||
      widget.mediaUrl.toLowerCase().endsWith('.tgs');

  bool get _isLottieJson =>
      widget.format == 'lottie_json' ||
      widget.assetPath.toLowerCase().endsWith('.json') ||
      widget.localPath.toLowerCase().endsWith('.json') ||
      widget.mediaUrl.toLowerCase().endsWith('.json');

  @override
  void initState() {
    super.initState();
    _lottieCtrl = AnimationController(vsync: this);
    _bounceCtrl = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 280),
    );
    _bounceScale = TweenSequence<double>([
      TweenSequenceItem(tween: Tween(begin: 1.0, end: 0.90), weight: 30),
      TweenSequenceItem(tween: Tween(begin: 0.90, end: 1.06), weight: 40),
      TweenSequenceItem(tween: Tween(begin: 1.06, end: 1.0), weight: 30),
    ]).animate(CurvedAnimation(parent: _bounceCtrl, curve: Curves.easeOut));
  }

  @override
  void didUpdateWidget(covariant TgsStickerView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (_loaded && oldWidget.animate != widget.animate) {
      if (widget.animate) {
        if (widget.repeat) {
          _lottieCtrl.repeat();
        } else {
          _lottieCtrl.forward(from: 0);
        }
      } else {
        _lottieCtrl.stop();
        _lottieCtrl.value = 0;
      }
    }
  }

  @override
  void dispose() {
    _lottieCtrl.dispose();
    _bounceCtrl.dispose();
    super.dispose();
  }

  void _handleLoaded(LottieComposition comp) {
    _loaded = true;
    _lottieCtrl.duration = comp.duration;
    if (widget.animate) {
      if (widget.repeat) {
        _lottieCtrl.repeat();
      } else {
        _lottieCtrl.forward(from: 0);
      }
    } else {
      _lottieCtrl.value = 0;
    }
  }

  void _triggerTap() {
    if (widget.playOnceOnTap) {
      _bounceCtrl.forward(from: 0);
      if (_loaded) {
        if (widget.animate && widget.repeat) {
          _lottieCtrl.forward(from: 0).then((_) {
            if (mounted && widget.animate && widget.repeat) {
              _lottieCtrl.repeat();
            }
          });
        } else {
          _lottieCtrl.forward(from: 0);
        }
      }
    }
    widget.onTap?.call();
  }

  Widget _fallbackWidget() {
    return SizedBox(
      width: widget.size,
      height: widget.size,
      child: Center(
        child: Text(
          widget.fallbackEmoji.isNotEmpty ? widget.fallbackEmoji : '✨',
          style: TextStyle(fontSize: (widget.size * 0.48).clamp(16, 72)),
        ),
      ),
    );
  }

  Widget _buildContent() {
    final decoder = _isTgs ? LottieComposition.decodeGZip : null;

    // 1. Raster image stickers (.webp / .png / .gif)
    if (!_isTgs && !_isLottieJson) {
      if (widget.localPath.isNotEmpty && File(widget.localPath).existsSync()) {
        return Image.file(
          File(widget.localPath),
          width: widget.size,
          height: widget.size,
          fit: BoxFit.contain,
          errorBuilder: (_, __, ___) => _fallbackWidget(),
        );
      }
      if (widget.mediaUrl.isNotEmpty) {
        return Image.network(
          widget.mediaUrl,
          width: widget.size,
          height: widget.size,
          fit: BoxFit.contain,
          errorBuilder: (_, __, ___) => _fallbackWidget(),
        );
      }
      if (widget.assetPath.isNotEmpty) {
        return Image.asset(
          widget.assetPath,
          width: widget.size,
          height: widget.size,
          fit: BoxFit.contain,
          errorBuilder: (_, __, ___) => _fallbackWidget(),
        );
      }
      return _fallbackWidget();
    }

    // 2. Vector Lottie / Telegram `.tgs` animated stickers
    if (widget.assetPath.isNotEmpty) {
      return Lottie.asset(
        widget.assetPath,
        width: widget.size,
        height: widget.size,
        fit: BoxFit.contain,
        controller: _lottieCtrl,
        decoder: decoder,
        onLoaded: _handleLoaded,
        errorBuilder: (_, __, ___) => _fallbackWidget(),
      );
    }
    if (widget.localPath.isNotEmpty && File(widget.localPath).existsSync()) {
      return Lottie.file(
        File(widget.localPath),
        width: widget.size,
        height: widget.size,
        fit: BoxFit.contain,
        controller: _lottieCtrl,
        decoder: decoder,
        onLoaded: _handleLoaded,
        errorBuilder: (_, __, ___) => _fallbackWidget(),
      );
    }
    if (widget.mediaUrl.isNotEmpty) {
      return Lottie.network(
        widget.mediaUrl,
        width: widget.size,
        height: widget.size,
        fit: BoxFit.contain,
        controller: _lottieCtrl,
        decoder: decoder,
        onLoaded: _handleLoaded,
        errorBuilder: (_, __, ___) => _fallbackWidget(),
      );
    }
    return _fallbackWidget();
  }

  @override
  Widget build(BuildContext context) {
    final child = SizedBox(
      width: widget.size,
      height: widget.size,
      child: ScaleTransition(
        scale: _bounceScale,
        child: _buildContent(),
      ),
    );
    if (!widget.playOnceOnTap && widget.onTap == null) return child;
    return GestureDetector(
      behavior: HitTestBehavior.opaque,
      onTap: _triggerTap,
      child: child,
    );
  }
}
