import 'package:flutter/material.dart';

/// 1:1 Telegram Desktop message bubble with authentic curved bottom tail
/// (`CustomPainter`), dynamic corner radii (`16px` / `6px` for grouped msgs),
/// and subtle `2px` drop shadow without heavy gray outline borders.
class TgBubbleContainer extends StatelessWidget {
  final Widget child;
  final Color color;
  final bool isMine;
  final bool isFirstInGroup;
  final bool isLastInGroup;
  final Color? highlightBorderColor;
  final EdgeInsetsGeometry padding;

  const TgBubbleContainer({
    super.key,
    required this.child,
    required this.color,
    required this.isMine,
    required this.isFirstInGroup,
    required this.isLastInGroup,
    this.highlightBorderColor,
    this.padding = const EdgeInsets.fromLTRB(11, 7, 11, 7),
  });

  @override
  Widget build(BuildContext context) {
    const tailWidth = 8.0;
    return Padding(
      padding: EdgeInsets.only(
        left: isMine ? 0 : 2,
        right: isMine ? 2 : 0,
      ),
      child: CustomPaint(
        painter: _TgBubblePainter(
          color: color,
          isMine: isMine,
          isFirstInGroup: isFirstInGroup,
          isLastInGroup: isLastInGroup,
          tailWidth: tailWidth,
          borderColor: highlightBorderColor,
        ),
        child: Container(
          constraints: const BoxConstraints(maxWidth: 438, minWidth: 64),
          padding: EdgeInsets.only(
            left: isMine ? 0 : tailWidth,
            right: isMine ? tailWidth : 0,
          ),
          child: Padding(
            padding: padding,
            child: child,
          ),
        ),
      ),
    );
  }
}

class _TgBubblePainter extends CustomPainter {
  final Color color;
  final bool isMine;
  final bool isFirstInGroup;
  final bool isLastInGroup;
  final double tailWidth;
  final Color? borderColor;

  const _TgBubblePainter({
    required this.color,
    required this.isMine,
    required this.isFirstInGroup,
    required this.isLastInGroup,
    required this.tailWidth,
    this.borderColor,
  });

  @override
  void paint(Canvas canvas, Size size) {
    final path = _buildPath(size);

    // Subtle Telegram Desktop 2px soft elevation shadow
    canvas.drawShadow(
      path,
      Colors.black.withValues(alpha: 0.16),
      1.6,
      false,
    );

    final fillPaint = Paint()
      ..color = color
      ..style = PaintingStyle.fill;
    canvas.drawPath(path, fillPaint);

    if (borderColor != null) {
      final strokePaint = Paint()
        ..color = borderColor!
        ..strokeWidth = 1.6
        ..style = PaintingStyle.stroke;
      canvas.drawPath(path, strokePaint);
    }
  }

  Path _buildPath(Size size) {
    const rLarge = 15.0;
    const rSmall = 6.0;
    final left = isMine ? 0.0 : tailWidth;
    final right = isMine ? size.width - tailWidth : size.width;
    final top = 0.0;
    final bottom = size.height;

    final tl = (!isMine && !isFirstInGroup) ? rSmall : rLarge;
    final tr = (isMine && !isFirstInGroup) ? rSmall : rLarge;
    final bl = (!isMine && !isLastInGroup) ? rSmall : rLarge;
    final br = (isMine && !isLastInGroup) ? rSmall : rLarge;

    if (!isLastInGroup) {
      return Path()
        ..addRRect(RRect.fromLTRBAndCorners(
          left,
          top,
          right,
          bottom,
          topLeft: Radius.circular(tl),
          topRight: Radius.circular(tr),
          bottomLeft: Radius.circular(bl),
          bottomRight: Radius.circular(br),
        ));
    }

    // Authentic curved TG bottom tail on the last message of a group
    final path = Path();
    if (isMine) {
      path.moveTo(left + tl, top);
      path.lineTo(right - tr, top);
      path.quadraticBezierTo(right, top, right, top + tr);
      path.lineTo(right, bottom - 12);
      // Outgoing right curved tail
      path.quadraticBezierTo(right, bottom - 2, right + tailWidth, bottom);
      path.quadraticBezierTo(right - 1, bottom + 0.5, right - 9, bottom - 2);
      path.quadraticBezierTo(right - 13, bottom, right - 18, bottom);
      path.lineTo(left + bl, bottom);
      path.quadraticBezierTo(left, bottom, left, bottom - bl);
      path.lineTo(left, top + tl);
      path.quadraticBezierTo(left, top, left + tl, top);
    } else {
      path.moveTo(left + tl, top);
      path.lineTo(right - tr, top);
      path.quadraticBezierTo(right, top, right, top + tr);
      path.lineTo(right, bottom - br);
      path.quadraticBezierTo(right, bottom, right - br, bottom);
      path.lineTo(left + 18, bottom);
      path.quadraticBezierTo(left + 13, bottom, left + 9, bottom - 2);
      // Incoming left curved tail
      path.quadraticBezierTo(left + 1, bottom + 0.5, left - tailWidth, bottom);
      path.quadraticBezierTo(left, bottom - 2, left, bottom - 12);
      path.lineTo(left, top + tl);
      path.quadraticBezierTo(left, top, left + tl, top);
    }
    path.close();
    return path;
  }

  @override
  bool shouldRepaint(covariant _TgBubblePainter oldDelegate) =>
      oldDelegate.color != color ||
      oldDelegate.isMine != isMine ||
      oldDelegate.isFirstInGroup != isFirstInGroup ||
      oldDelegate.isLastInGroup != isLastInGroup ||
      oldDelegate.borderColor != borderColor;
}
