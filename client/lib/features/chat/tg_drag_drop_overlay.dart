import 'package:flutter/material.dart';

import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';

enum TgDropZone {
  fileOriginal, // Top 1/3: Send as uncompressed original file
  photoCompressed, // Bottom 2/3: Send as compressed photo / grouped album
}

/// 1:1 Official `telegramdesktop/tdesktop` (`history_drag_area.cpp`) Dual-Zone
/// Drag & Drop Overlay:
/// - Top 1/3 zone: Send as File / Uncompressed Original (0-loss)
/// - Bottom 2/3 zone: Send as Photo / Grouped Album (fast compressed)
class TgDragDropOverlay extends StatelessWidget {
  final TgDropZone activeZone;

  const TgDragDropOverlay({
    super.key,
    required this.activeZone,
  });

  /// Computes which zone the cursor currently hovers over inside [height].
  static TgDropZone zoneForPosition(double dy, double height) {
    if (height <= 0) return TgDropZone.photoCompressed;
    return dy < height / 3.0
        ? TgDropZone.fileOriginal
        : TgDropZone.photoCompressed;
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;
    final topActive = activeZone == TgDropZone.fileOriginal;
    final bottomActive = activeZone == TgDropZone.photoCompressed;

    return Container(
      key: const Key('tg_dual_drag_overlay'),
      color: fdb.sidebarBg.withValues(alpha: 0.90),
      padding: const EdgeInsets.all(14),
      child: Column(
        children: [
          // Top 1/3: Send without compression / Send as File
          Expanded(
            flex: 1,
            child: _DropZoneCard(
              key: const Key('tg_drag_zone_original'),
              active: topActive,
              icon: FdbIconName.file,
              title: '以文件 / 原图方式发送（无压缩）',
              subtitle: '松手后默认保持 100% 原始分辨率与文件格式，不损失画质',
              fdb: fdb,
            ),
          ),
          const SizedBox(height: 12),
          // Bottom 2/3: Send as compressed Photo / Grouped Album
          Expanded(
            flex: 2,
            child: _DropZoneCard(
              key: const Key('tg_drag_zone_compressed'),
              active: bottomActive,
              icon: FdbIconName.infoMediaPhoto,
              title: '以图片 / 合并相册方式发送（快速压缩）',
              subtitle: '松手后自动打开统一发送框，支持标准 1280 / 高清 2560 / 原图自由切换、拼图相册与防剧透',
              fdb: fdb,
            ),
          ),
        ],
      ),
    );
  }
}

class _DropZoneCard extends StatelessWidget {
  final bool active;
  final FdbIconName icon;
  final String title;
  final String subtitle;
  final FaDianBaoColors fdb;

  const _DropZoneCard({
    super.key,
    required this.active,
    required this.icon,
    required this.title,
    required this.subtitle,
    required this.fdb,
  });

  @override
  Widget build(BuildContext context) {
    return AnimatedContainer(
      duration: const Duration(milliseconds: 140),
      curve: Curves.easeOut,
      width: double.infinity,
      decoration: BoxDecoration(
        color: active
            ? fdb.accent.withValues(alpha: 0.14)
            : fdb.searchBg.withValues(alpha: 0.65),
        borderRadius: BorderRadius.circular(14),
        border: Border.all(
          color: active ? fdb.accent : fdb.dividerColor,
          width: active ? 2.2 : 1.4,
        ),
      ),
      child: Center(
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 20),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              AnimatedScale(
                scale: active ? 1.12 : 1.0,
                duration: const Duration(milliseconds: 140),
                child: Container(
                  width: 48,
                  height: 48,
                  decoration: BoxDecoration(
                    shape: BoxShape.circle,
                    color: active
                        ? fdb.accent.withValues(alpha: 0.18)
                        : fdb.dividerColor.withValues(alpha: 0.4),
                  ),
                  child: Center(
                    child: FdbIcon(
                      icon,
                      size: 24,
                      color: active ? fdb.accent : fdb.subtleText,
                    ),
                  ),
                ),
              ),
              const SizedBox(height: 10),
              Text(
                title,
                textAlign: TextAlign.center,
                style: TextStyle(
                  fontSize: 15,
                  fontWeight: FontWeight.w700,
                  color: active ? fdb.accent : null,
                ),
              ),
              const SizedBox(height: 4),
              Text(
                subtitle,
                textAlign: TextAlign.center,
                style: TextStyle(fontSize: 12, color: fdb.subtleText),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
