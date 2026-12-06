import 'dart:io';

import 'package:flutter/material.dart';

import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import 'tg_spoiler_overlay.dart';

/// 1:1 Telegram Golden-Ratio Grouped Photo Album Collage Bubble (`MsgTypes.album`).
/// Arranges 2..9 images cleanly with 2px inner seams, optional stardust spoiler,
/// and tap-to-open multi-image gallery lightbox at the exact clicked index.
class TgAlbumBubble extends StatelessWidget {
  final List<AlbumMediaItem> items;
  final bool hasSpoiler;
  final bool animateSpoiler;
  final ValueChanged<int> onTapItem;

  const TgAlbumBubble({
    super.key,
    required this.items,
    this.hasSpoiler = false,
    this.animateSpoiler = true,
    required this.onTapItem,
  });

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    if (items.isEmpty) return const SizedBox.shrink();

    Widget collage;
    if (items.length == 1) {
      collage = SizedBox(
        width: 280,
        height: 210,
        child: _tile(0, fdb),
      );
    } else if (items.length == 2) {
      collage = SizedBox(
        width: 310,
        height: 175,
        child: Row(
          children: [
            Expanded(child: _tile(0, fdb)),
            const SizedBox(width: 2),
            Expanded(child: _tile(1, fdb)),
          ],
        ),
      );
    } else if (items.length == 3) {
      collage = SizedBox(
        width: 320,
        height: 220,
        child: Row(
          children: [
            Expanded(flex: 3, child: _tile(0, fdb)),
            const SizedBox(width: 2),
            Expanded(
              flex: 2,
              child: Column(
                children: [
                  Expanded(child: _tile(1, fdb)),
                  const SizedBox(height: 2),
                  Expanded(child: _tile(2, fdb)),
                ],
              ),
            ),
          ],
        ),
      );
    } else if (items.length == 4) {
      collage = SizedBox(
        width: 320,
        height: 240,
        child: Column(
          children: [
            Expanded(
              child: Row(
                children: [
                  Expanded(child: _tile(0, fdb)),
                  const SizedBox(width: 2),
                  Expanded(child: _tile(1, fdb)),
                ],
              ),
            ),
            const SizedBox(height: 2),
            Expanded(
              child: Row(
                children: [
                  Expanded(child: _tile(2, fdb)),
                  const SizedBox(width: 2),
                  Expanded(child: _tile(3, fdb)),
                ],
              ),
            ),
          ],
        ),
      );
    } else {
      final shown = items.length > 9 ? 9 : items.length;
      final rows = (shown / 3).ceil();
      collage = SizedBox(
        width: 324,
        height: rows * 106.0,
        child: GridView.builder(
          physics: const NeverScrollableScrollPhysics(),
          padding: EdgeInsets.zero,
          gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
            crossAxisCount: 3,
            crossAxisSpacing: 2,
            mainAxisSpacing: 2,
          ),
          itemCount: shown,
          itemBuilder: (ctx, i) {
            final extra = i == 8 && items.length > 9 ? items.length - 9 : 0;
            return Stack(
              fit: StackFit.expand,
              children: [
                _tile(i, fdb),
                if (extra > 0)
                  IgnorePointer(
                    child: Container(
                      color: Colors.black.withValues(alpha: 0.48),
                      child: Center(
                        child: Text(
                          '+$extra',
                          style: const TextStyle(
                            color: Colors.white,
                            fontSize: 22,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                    ),
                  ),
              ],
            );
          },
        ),
      );
    }

    return ClipRRect(
      borderRadius: BorderRadius.circular(9),
      child: TgSpoilerOverlay(
        initiallyHidden: hasSpoiler,
        animate: animateSpoiler,
        borderRadius: BorderRadius.circular(9),
        child: collage,
      ),
    );
  }

  Widget _tile(int idx, FaDianBaoColors fdb) {
    final item = items[idx];
    Widget imgWidget;
    if (item.localPath.isNotEmpty && File(item.localPath).existsSync()) {
      imgWidget = Image.file(
        File(item.localPath),
        fit: BoxFit.cover,
        errorBuilder: (_, __, ___) => _placeholder(fdb),
      );
    } else if (item.mediaUrl.isNotEmpty) {
      imgWidget = Image.network(
        item.mediaUrl,
        fit: BoxFit.cover,
        errorBuilder: (_, __, ___) => _placeholder(fdb),
      );
    } else {
      imgWidget = _placeholder(fdb);
    }

    return GestureDetector(
      onTap: () => onTapItem(idx),
      child: SizedBox.expand(child: imgWidget),
    );
  }

  Widget _placeholder(FaDianBaoColors fdb) {
    return Container(
      color: fdb.searchBg,
      child: Center(
        child: FdbIcon(FdbIconName.infoMediaPhoto, size: 24, color: fdb.subtleText),
      ),
    );
  }
}
