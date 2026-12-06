import '../../core/models/models.dart';

/// Registry of all 30 physically isolated authentic Telegram `.tgs` assets
/// stored under `client/assets/stickers/tg_placeholder/`.
/// Replaceable in 1 command via `client/scripts/switch_sticker_pack.py`.
class StickerRegistry {
  static const _base = 'assets/stickers/tg_placeholder';

  // Toast & UI micro-animation .tgs paths
  static const String toastCopy = '$_base/toast_copy.tgs';
  static const String toastPin = '$_base/toast_pin.tgs';
  static const String toastUnpin = '$_base/toast_unpin.tgs';
  static const String toastMute = '$_base/toast_mute.tgs';
  static const String toastUnmute = '$_base/toast_unmute.tgs';
  static const String toastForward = '$_base/toast_forward.tgs';
  static const String toastDelete = '$_base/toast_delete.tgs';
  static const String toastArchived = '$_base/toast_archived.tgs';
  static const String toastSaved = '$_base/toast_saved.tgs';
  static const String reactionEffect = '$_base/reaction_effect.tgs';
  static const String greetingTgs = '$_base/greeting.tgs';

  static const StickerPack dailyPack = StickerPack(
    packId: 'tg_daily_anim',
    title: '经典日常动效',
    iconEmoji: '👋',
    isBuiltIn: true,
    isPublic: true,
    items: [
      StickerItem(id: 'tg_greeting', packId: 'tg_daily_anim', emoji: '👋', label: '打招呼 你好 hi', assetPath: '$_base/greeting.tgs'),
      StickerItem(id: 'tg_cake', packId: 'tg_daily_anim', emoji: '🎂', label: '生日 庆祝 蛋糕', assetPath: '$_base/cake.tgs'),
      StickerItem(id: 'tg_diamond', packId: 'tg_daily_anim', emoji: '💎', label: '钻石 棒 珍贵 VIP', assetPath: '$_base/diamond.tgs'),
      StickerItem(id: 'tg_sleep', packId: 'tg_daily_anim', emoji: '😴', label: '晚安 睡觉 休息', assetPath: '$_base/sleep.tgs'),
      StickerItem(id: 'tg_writing', packId: 'tg_daily_anim', emoji: '✍️', label: '记录 写字 办公', assetPath: '$_base/writing.tgs'),
      StickerItem(id: 'tg_robot', packId: 'tg_daily_anim', emoji: '🤖', label: '机器人 AI 自动', assetPath: '$_base/robot.tgs'),
      StickerItem(id: 'tg_dog_empty', packId: 'tg_daily_anim', emoji: '🐶', label: '小狗 呆萌 卖萌', assetPath: '$_base/dog_empty.tgs'),
      StickerItem(id: 'tg_hello_status', packId: 'tg_daily_anim', emoji: '🙌', label: '挥手 欢迎 来了', assetPath: '$_base/hello_status.tgs'),
      StickerItem(id: 'tg_palette', packId: 'tg_daily_anim', emoji: '🎨', label: '设计 创意 调色', assetPath: '$_base/palette.tgs'),
      StickerItem(id: 'tg_stats', packId: 'tg_daily_anim', emoji: '📈', label: '暴涨 业绩 达标', assetPath: '$_base/stats.tgs'),
      StickerItem(id: 'tg_hours', packId: 'tg_daily_anim', emoji: '⏳', label: '稍等 倒计时 时间', assetPath: '$_base/hours.tgs'),
      StickerItem(id: 'tg_stop', packId: 'tg_daily_anim', emoji: '🛑', label: '停止 禁止 注意', assetPath: '$_base/stop.tgs'),
    ],
  );

  static const StickerPack funPack = StickerPack(
    packId: 'tg_fun_anim',
    title: '趣味骰子与礼花',
    iconEmoji: '🎲',
    isBuiltIn: true,
    isPublic: true,
    items: [
      StickerItem(id: 'tg_dice_6', packId: 'tg_fun_anim', emoji: '🎲', label: '骰子 六点 手气', assetPath: '$_base/dice_6.tgs'),
      StickerItem(id: 'tg_dice_idle', packId: 'tg_fun_anim', emoji: '🎯', label: '摇骰子 运气', assetPath: '$_base/dice_idle.tgs'),
      StickerItem(id: 'tg_dart_idle', packId: 'tg_fun_anim', emoji: '🎯', label: '飞镖 命中 红心', assetPath: '$_base/dart_idle.tgs'),
      StickerItem(id: 'tg_bball_idle', packId: 'tg_fun_anim', emoji: '🏀', label: '篮球 投篮 进球', assetPath: '$_base/bball_idle.tgs'),
      StickerItem(id: 'tg_fball_idle', packId: 'tg_fun_anim', emoji: '⚽', label: '足球 射门', assetPath: '$_base/fball_idle.tgs'),
      StickerItem(id: 'tg_slot_pull', packId: 'tg_fun_anim', emoji: '🎰', label: '抽奖 老虎机 大奖', assetPath: '$_base/slot_pull.tgs'),
      StickerItem(id: 'tg_winners', packId: 'tg_fun_anim', emoji: '🎉', label: '礼花 胜利 恭喜 庆祝', assetPath: '$_base/winners.tgs'),
      StickerItem(id: 'tg_sparkles', packId: 'tg_fun_anim', emoji: '✨', label: '星光 闪耀 厉害', assetPath: '$_base/sparkles_emoji.tgs'),
    ],
  );

  static List<StickerPack> get builtInPacks => const [dailyPack, funPack];

  static List<StickerItem> get allBuiltInItems => [
        ...dailyPack.items,
        ...funPack.items,
      ];

  static StickerItem? findById(String id, [List<StickerPack> custom = const []]) {
    for (final s in allBuiltInItems) {
      if (s.id == id) return s;
    }
    for (final p in custom) {
      for (final s in p.items) {
        if (s.id == id) return s;
      }
    }
    return null;
  }

  static List<StickerItem> search(
    String query, {
    List<StickerPack> customPacks = const [],
  }) {
    final q = query.trim().toLowerCase();
    final all = [
      ...allBuiltInItems,
      for (final p in customPacks) ...p.items,
    ];
    if (q.isEmpty) return all;
    return all
        .where((s) =>
            s.emoji.contains(q) ||
            s.label.toLowerCase().contains(q) ||
            s.id.toLowerCase().contains(q) ||
            s.fileName.toLowerCase().contains(q))
        .toList();
  }
}
