import 'dart:io';
import 'dart:ui';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:path/path.dart' as p;

import '../../core/models/models.dart';
import '../../theme/fadianbao_theme.dart';
import '../../theme/fdb_icons.dart';
import 'sticker_registry.dart';
import 'tgs_sticker_view.dart';

/// 1:1 Official `telegramdesktop/tdesktop` (`chat_helpers.style`):
/// - `emojiPanWidth: 345px`, `emojiPanDuration: 200ms` scale from bottom-right
/// - 3 tabs with animated indicator: Emoji / Animated Stickers / Custom & Fav
/// - Hover-to-play 5-column sticker grid (saves CPU when idle!)
/// - Long-press / right-click 220x220 frosted magnifier preview popup
/// - Import custom `.tgs` / `.json` / `.webp` / `.png` stickers
class TgEmojiStickerPanel extends StatefulWidget {
  final List<StickerPack> customPacks;
  final List<String> recentStickerIds;
  final List<String> favoriteStickerIds;
  final bool animationsEnabled;
  final ValueChanged<String> onSelectEmoji;
  final ValueChanged<StickerItem> onSelectSticker;
  final ValueChanged<StickerItem> onToggleFavorite;
  final Future<void> Function(File file, String emoji)? onImportCustomSticker;
  final VoidCallback onClose;

  const TgEmojiStickerPanel({
    super.key,
    this.customPacks = const [],
    this.recentStickerIds = const [],
    this.favoriteStickerIds = const [],
    this.animationsEnabled = true,
    required this.onSelectEmoji,
    required this.onSelectSticker,
    required this.onToggleFavorite,
    this.onImportCustomSticker,
    required this.onClose,
  });

  @override
  State<TgEmojiStickerPanel> createState() => _TgEmojiStickerPanelState();
}

class _TgEmojiStickerPanelState extends State<TgEmojiStickerPanel>
    with SingleTickerProviderStateMixin {
  late final TabController _tabCtrl;
  final _searchCtrl = TextEditingController();
  String _selectedPackId = StickerRegistry.dailyPack.packId;
  String? _hoveredStickerId;

  static const _emojiCategories = <(String, List<String>)>[
    (
      '常用表情',
      [
        '😀', '😂', '🤣', '😊', '🥰', '😍', '😘', '😎',
        '🤩', '🥳', '🤔', '😅', '😭', '😤', '🤯', '😴',
        '👍', '👎', '👏', '🙏', '🤝', '👌', '✌️', '💪',
        '❤️', '🧡', '💛', '💚', '💙', '🔥', '✨', '🎉',
      ]
    ),
    (
      '商务与效率',
      [
        '🚀', '⚡', '✅', '❌', '📌', '📍', '💡', '📊',
        '📈', '💼', '📦', '🛡️', '🔒', '🔑', '📝', '📅',
        '⏰', '🔔', '📢', '💬', '🎯', '🏆', '💎', '🌟',
      ]
    ),
  ];

  @override
  void initState() {
    super.initState();
    // Default straight to Stickers tab (index 1) or Emoji tab (0) - start at Stickers so users discover .tgs immediately!
    _tabCtrl = TabController(length: 3, vsync: this, initialIndex: 1);
  }

  @override
  void dispose() {
    _tabCtrl.dispose();
    _searchCtrl.dispose();
    super.dispose();
  }

  List<StickerPack> get _allPacks => [
        ...StickerRegistry.builtInPacks,
        ...widget.customPacks,
      ];

  Future<void> _pickCustomSticker() async {
    if (widget.onImportCustomSticker == null) return;
    try {
      final picked = await FilePicker.pickFiles(
        type: FileType.custom,
        allowedExtensions: const ['tgs', 'json', 'webp', 'png', 'gif'],
      );
      if (picked.isEmpty || picked.first.path == null) return;
      final file = File(picked.first.path!);
      if (!file.existsSync()) return;
      await widget.onImportCustomSticker!(file, '🎨');
    } catch (_) {}
  }

  Future<void> _showMagnifierPreview(StickerItem item) async {
    final isFav = widget.favoriteStickerIds.contains(item.id);
    final fdb = context.fdbColors;
    await showDialog<void>(
      context: context,
      barrierColor: Colors.black.withValues(alpha: 0.45),
      builder: (ctx) => Dialog(
        backgroundColor: Colors.transparent,
        elevation: 0,
        child: ClipRRect(
          borderRadius: BorderRadius.circular(18),
          child: BackdropFilter(
            filter: ImageFilter.blur(sigmaX: 16, sigmaY: 16),
            child: Container(
              width: 280,
              padding: const EdgeInsets.all(18),
              decoration: BoxDecoration(
                color: fdb.sidebarBg.withValues(alpha: 0.90),
                borderRadius: BorderRadius.circular(18),
                border: Border.all(color: fdb.dividerColor),
              ),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                children: [
                  TgsStickerView(
                    assetPath: item.assetPath,
                    localPath: item.localPath,
                    mediaUrl: item.mediaUrl,
                    format: item.format,
                    fallbackEmoji: item.emoji,
                    size: 210,
                    animate: widget.animationsEnabled,
                    repeat: true,
                  ),
                  const SizedBox(height: 8),
                  Text(
                    '${item.emoji}  ${item.label.isNotEmpty ? item.label.split(' ').first : p.basenameWithoutExtension(item.fileName)}',
                    style: const TextStyle(
                        fontSize: 13.5, fontWeight: FontWeight.w600),
                  ),
                  const SizedBox(height: 12),
                  Row(
                    children: [
                      Expanded(
                        child: OutlinedButton(
                          onPressed: () {
                            widget.onToggleFavorite(item);
                            Navigator.pop(ctx);
                          },
                          child: Text(isFav ? '取消收藏' : '收藏贴纸',
                              style: const TextStyle(fontSize: 12.5)),
                        ),
                      ),
                      const SizedBox(width: 8),
                      Expanded(
                        child: FilledButton(
                          style: FilledButton.styleFrom(
                              backgroundColor: fdb.accent),
                          onPressed: () {
                            Navigator.pop(ctx);
                            widget.onSelectSticker(item);
                          },
                          child: const Text('发送贴纸',
                              style: TextStyle(fontSize: 12.5)),
                        ),
                      ),
                    ],
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final fdb = context.fdbColors;

    return Container(
      key: const Key('tg_emoji_sticker_panel'),
      width: 345,
      height: 368,
      decoration: BoxDecoration(
        color: fdb.sidebarBg,
        borderRadius: BorderRadius.circular(12),
        border: Border.all(color: fdb.dividerColor),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: 0.16),
            blurRadius: 22,
            offset: const Offset(0, 6),
          ),
        ],
      ),
      child: Column(
        children: [
          // Top 3-Tab Header matching TG TabbedPanel
          Container(
            height: 40,
            decoration: BoxDecoration(
              border: Border(bottom: BorderSide(color: fdb.dividerColor)),
            ),
            child: Row(
              children: [
                Expanded(
                  child: TabBar(
                    controller: _tabCtrl,
                    indicatorColor: fdb.accent,
                    indicatorWeight: 2.5,
                    labelColor: fdb.accent,
                    unselectedLabelColor: fdb.subtleText,
                    labelStyle: const TextStyle(
                        fontSize: 12.5, fontWeight: FontWeight.w700),
                    tabs: const [
                      Tab(text: '表情'),
                      Tab(text: '动态贴纸'),
                      Tab(text: '收藏/自定义'),
                    ],
                  ),
                ),
                IconButton(
                  tooltip: '关闭面板',
                  visualDensity: VisualDensity.compact,
                  icon: FdbIcon(FdbIconName.infoClose,
                      size: 15, color: fdb.subtleText),
                  onPressed: widget.onClose,
                ),
              ],
            ),
          ),

          Expanded(
            child: TabBarView(
              controller: _tabCtrl,
              children: [
                _buildEmojiTab(fdb),
                _buildStickersTab(fdb),
                _buildCustomAndFavoritesTab(fdb),
              ],
            ),
          ),
        ],
      ),
    );
  }

  Widget _buildEmojiTab(FaDianBaoColors fdb) {
    return ListView(
      padding: const EdgeInsets.all(10),
      children: _emojiCategories.map((cat) {
        return Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(4, 4, 4, 6),
              child: Text(
                cat.$1,
                style: TextStyle(
                    fontSize: 11.5,
                    fontWeight: FontWeight.w600,
                    color: fdb.subtleText),
              ),
            ),
            GridView.builder(
              shrinkWrap: true,
              physics: const NeverScrollableScrollPhysics(),
              gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
                crossAxisCount: 8,
                mainAxisSpacing: 2,
                crossAxisSpacing: 2,
              ),
              itemCount: cat.$2.length,
              itemBuilder: (ctx, i) {
                final em = cat.$2[i];
                return InkWell(
                  borderRadius: BorderRadius.circular(8),
                  onTap: () => widget.onSelectEmoji(em),
                  child: Center(
                    child: Text(em, style: const TextStyle(fontSize: 22)),
                  ),
                );
              },
            ),
            const SizedBox(height: 8),
          ],
        );
      }).toList(),
    );
  }

  Widget _buildStickersTab(FaDianBaoColors fdb) {
    final q = _searchCtrl.text.trim();
    final packs = _allPacks;
    final activePack = packs.firstWhere(
      (p) => p.packId == _selectedPackId,
      orElse: () => packs.first,
    );
    final shownItems = q.isNotEmpty
        ? StickerRegistry.search(q, customPacks: widget.customPacks)
        : activePack.items;

    return Column(
      children: [
        // Search box
        Padding(
          padding: const EdgeInsets.fromLTRB(10, 8, 10, 6),
          child: Container(
            height: 32,
            padding: const EdgeInsets.symmetric(horizontal: 10),
            decoration: BoxDecoration(
              color: fdb.searchBg,
              borderRadius: BorderRadius.circular(16),
            ),
            child: Row(
              children: [
                FdbIcon(FdbIconName.search, size: 14, color: fdb.subtleText),
                const SizedBox(width: 6),
                Expanded(
                  child: TextField(
                    controller: _searchCtrl,
                    style: const TextStyle(fontSize: 12.5),
                    decoration: InputDecoration(
                      hintText: '搜索贴纸（如 庆祝、骰子、打招呼）...',
                      hintStyle: TextStyle(fontSize: 12, color: fdb.subtleText),
                      border: InputBorder.none,
                      enabledBorder: InputBorder.none,
                      focusedBorder: InputBorder.none,
                      filled: false,
                      isDense: true,
                      contentPadding: EdgeInsets.zero,
                    ),
                    onChanged: (_) => setState(() {}),
                  ),
                ),
                if (q.isNotEmpty)
                  GestureDetector(
                    onTap: () => setState(() => _searchCtrl.clear()),
                    child: FdbIcon(FdbIconName.clear,
                        size: 13, color: fdb.subtleText),
                  ),
              ],
            ),
          ),
        ),

        // 5-column animated .tgs sticker grid (hover activates 60fps playback!)
        Expanded(
          child: shownItems.isEmpty
              ? Center(
                  child: Text(
                    '未找到匹配的贴纸',
                    style: TextStyle(fontSize: 12.5, color: fdb.subtleText),
                  ),
                )
              : GridView.builder(
                  padding: const EdgeInsets.fromLTRB(8, 4, 8, 8),
                  gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
                    crossAxisCount: 5,
                    crossAxisSpacing: 4,
                    mainAxisSpacing: 4,
                  ),
                  itemCount: shownItems.length,
                  itemBuilder: (ctx, i) => _buildStickerTile(shownItems[i], fdb),
                ),
        ),

        // Bottom Pack Switcher Strip + Import button
        Container(
          height: 38,
          padding: const EdgeInsets.symmetric(horizontal: 6),
          decoration: BoxDecoration(
            border: Border(top: BorderSide(color: fdb.dividerColor)),
          ),
          child: Row(
            children: [
              Expanded(
                child: ListView.separated(
                  scrollDirection: Axis.horizontal,
                  itemCount: packs.length,
                  separatorBuilder: (_, __) => const SizedBox(width: 4),
                  itemBuilder: (ctx, i) {
                    final pack = packs[i];
                    final sel = pack.packId == activePack.packId && q.isEmpty;
                    return Tooltip(
                      message: pack.title,
                      child: InkWell(
                        borderRadius: BorderRadius.circular(8),
                        onTap: () => setState(() {
                          _searchCtrl.clear();
                          _selectedPackId = pack.packId;
                        }),
                        child: Container(
                          width: 34,
                          height: 30,
                          margin: const EdgeInsets.symmetric(vertical: 4),
                          decoration: BoxDecoration(
                            color: sel
                                ? fdb.accent.withValues(alpha: 0.16)
                                : Colors.transparent,
                            borderRadius: BorderRadius.circular(8),
                          ),
                          child: Center(
                            child: Text(pack.iconEmoji,
                                style: const TextStyle(fontSize: 17)),
                          ),
                        ),
                      ),
                    );
                  },
                ),
              ),
              if (widget.onImportCustomSticker != null)
                Tooltip(
                  message: '导入自定义 .tgs / JSON / WebP / PNG 贴纸',
                  child: InkWell(
                    borderRadius: BorderRadius.circular(8),
                    onTap: _pickCustomSticker,
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 8, vertical: 5),
                      decoration: BoxDecoration(
                        color: fdb.accent.withValues(alpha: 0.12),
                        borderRadius: BorderRadius.circular(8),
                      ),
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Icon(Icons.add, size: 15, color: fdb.accent),
                          Text(
                            '导入',
                            style: TextStyle(
                              fontSize: 11.5,
                              fontWeight: FontWeight.w700,
                              color: fdb.accent,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ),
                ),
            ],
          ),
        ),
      ],
    );
  }

  Widget _buildCustomAndFavoritesTab(FaDianBaoColors fdb) {
    final favItems = widget.favoriteStickerIds
        .map((id) => StickerRegistry.findById(id, widget.customPacks))
        .whereType<StickerItem>()
        .toList();
    final recentItems = widget.recentStickerIds
        .map((id) => StickerRegistry.findById(id, widget.customPacks))
        .whereType<StickerItem>()
        .toList();
    final customItems = [
      for (final p in widget.customPacks) ...p.items,
    ];

    return ListView(
      padding: const EdgeInsets.all(10),
      children: [
        if (widget.onImportCustomSticker != null)
          Padding(
            padding: const EdgeInsets.only(bottom: 10),
            child: OutlinedButton.icon(
              onPressed: _pickCustomSticker,
              icon: const Icon(Icons.upload_file, size: 16),
              label: const Text('导入自定义 .tgs / Lottie / WebP / PNG 贴纸',
                  style: TextStyle(fontSize: 12)),
            ),
          ),
        if (favItems.isNotEmpty) ...[
          _sectionTitle('我收藏的贴纸', fdb),
          _stickerSubGrid(favItems, fdb),
          const SizedBox(height: 10),
        ],
        if (recentItems.isNotEmpty) ...[
          _sectionTitle('最近使用', fdb),
          _stickerSubGrid(recentItems, fdb),
          const SizedBox(height: 10),
        ],
        if (customItems.isNotEmpty) ...[
          _sectionTitle('自定义贴纸包', fdb),
          _stickerSubGrid(customItems, fdb),
        ],
        if (favItems.isEmpty && recentItems.isEmpty && customItems.isEmpty)
          Padding(
            padding: const EdgeInsets.only(top: 48),
            child: Center(
              child: Text(
                '长按或右键任意贴纸可放大预览并收藏\n也可点击上方导入专属 .tgs 动态贴纸',
                textAlign: TextAlign.center,
                style: TextStyle(fontSize: 12.5, color: fdb.subtleText),
              ),
            ),
          ),
      ],
    );
  }

  Widget _sectionTitle(String text, FaDianBaoColors fdb) => Padding(
        padding: const EdgeInsets.fromLTRB(4, 2, 4, 6),
        child: Text(
          text,
          style: TextStyle(
              fontSize: 11.5,
              fontWeight: FontWeight.w600,
              color: fdb.subtleText),
        ),
      );

  Widget _stickerSubGrid(List<StickerItem> items, FaDianBaoColors fdb) {
    return GridView.builder(
      shrinkWrap: true,
      physics: const NeverScrollableScrollPhysics(),
      gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
        crossAxisCount: 5,
        crossAxisSpacing: 4,
        mainAxisSpacing: 4,
      ),
      itemCount: items.length,
      itemBuilder: (ctx, i) => _buildStickerTile(items[i], fdb),
    );
  }

  Widget _buildStickerTile(StickerItem item, FaDianBaoColors fdb) {
    final hovered = _hoveredStickerId == item.id;
    return MouseRegion(
      onEnter: (_) => setState(() => _hoveredStickerId = item.id),
      onExit: (_) {
        if (_hoveredStickerId == item.id) {
          setState(() => _hoveredStickerId = null);
        }
      },
      child: GestureDetector(
        key: Key('sticker_tile_${item.id}'),
        onTap: () => widget.onSelectSticker(item),
        onLongPress: () => _showMagnifierPreview(item),
        onSecondaryTap: () => _showMagnifierPreview(item),
        child: AnimatedContainer(
          duration: const Duration(milliseconds: 120),
          decoration: BoxDecoration(
            color: hovered ? fdb.searchBg : Colors.transparent,
            borderRadius: BorderRadius.circular(8),
          ),
          child: Center(
            child: AnimatedScale(
              scale: hovered ? 1.14 : 1.0,
              duration: const Duration(milliseconds: 120),
              child: TgsStickerView(
                assetPath: item.assetPath,
                localPath: item.localPath,
                mediaUrl: item.mediaUrl,
                format: item.format,
                fallbackEmoji: item.emoji,
                size: 52,
                // Hover-to-play saves CPU while keeping instant 60fps preview!
                animate: widget.animationsEnabled && hovered,
                repeat: true,
              ),
            ),
          ),
        ),
      ),
    );
  }
}
