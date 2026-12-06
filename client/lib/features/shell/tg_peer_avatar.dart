import 'package:flutter/material.dart';

import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

/// 1:1 replica of official `tdesktop` circular dual-stop gradient peer avatars
/// (exact 7 `historyPeer{1..7}UserpicBg` pairs from `tdesktop` palettes).
class TgPeerAvatar extends StatelessWidget {
  final String seedId;
  final String displayName;
  final double size;
  final bool isSavedMessages;
  final bool isGroup;

  const TgPeerAvatar({
    super.key,
    required this.seedId,
    required this.displayName,
    this.size = 46,
    this.isSavedMessages = false,
    this.isGroup = false,
  });

  factory TgPeerAvatar.fromConversation(
    ChatConversation c, {
    Key? key,
    double size = 46,
  }) {
    return TgPeerAvatar(
      key: key,
      seedId: c.channelId,
      displayName: c.title,
      size: size,
      isSavedMessages: c.isSavedMessages,
      isGroup: c.isGroup,
    );
  }

  /// Official 7 Telegram Desktop dual-stop avatar gradients.
  static const List<(Color, Color)> _palettes = [
    (Color(0xFFFF845E), Color(0xFFD45246)), // 1 Red
    (Color(0xFF9AD164), Color(0xFF46BA43)), // 2 Green
    (Color(0xFFF6B54C), Color(0xFFE08B27)), // 3 Orange/Amber
    (Color(0xFF5CAFFA), Color(0xFF408ACF)), // 4 Blue
    (Color(0xFFB694F9), Color(0xFF6C61DF)), // 5 Purple
    (Color(0xFFFF8AAC), Color(0xFFD95574)), // 6 Pink
    (Color(0xFF5BCBE3), Color(0xFF359AD4)), // 7 Sea/Cyan
  ];

  static String _initials(String name) {
    final trimmed = name.trim();
    if (trimmed.isEmpty) return '?';
    final parts = trimmed.split(RegExp(r'\s+')).where((e) => e.isNotEmpty).toList();
    if (parts.length >= 2) {
      final a = parts.first.characters.first;
      final b = parts[1].characters.first;
      return '$a$b'.toUpperCase();
    }
    return trimmed.characters.first.toUpperCase();
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    if (isSavedMessages) {
      return Container(
        width: size,
        height: size,
        decoration: BoxDecoration(
          shape: BoxShape.circle,
          gradient: LinearGradient(
            begin: Alignment.topCenter,
            end: Alignment.bottomCenter,
            colors: [
              fdb.accent.withValues(alpha: 0.92),
              fdb.dialogActiveBg,
            ],
          ),
        ),
        child: Center(
          child: FdbIcon(
            FdbIconName.savedMessages,
            size: size * 0.48,
            color: Colors.white,
          ),
        ),
      );
    }

    final idx = seedId.codeUnits.fold<int>(0, (a, b) => a + b) % _palettes.length;
    final (topColor, bottomColor) = _palettes[idx];

    return Container(
      width: size,
      height: size,
      decoration: BoxDecoration(
        shape: BoxShape.circle,
        gradient: LinearGradient(
          begin: Alignment.topCenter,
          end: Alignment.bottomCenter,
          colors: [topColor, bottomColor],
        ),
      ),
      child: Center(
        child: Text(
          _initials(displayName),
          style: TextStyle(
            color: Colors.white,
            fontSize: size * 0.39,
            fontWeight: FontWeight.w600,
            letterSpacing: -0.3,
          ),
        ),
      ),
    );
  }
}
