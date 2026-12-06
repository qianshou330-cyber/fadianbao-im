// Isolated Local Animated Lottie (.tgs) Sticker Packs + Server Public Sticker Packs
import type { ApiSticker, ApiStickerSet } from '../types';

export interface LocalStickerEntry {
  id: string;
  file: string;
  emoji: string;
}

const PACK_OFFICIAL: LocalStickerEntry[] = [
  { id: '900101', file: 'greeting.tgs', emoji: '👋' },
  { id: '900105', file: 'cake.tgs', emoji: '🎂' },
  { id: '900103', file: 'sparkles_emoji.tgs', emoji: '✨' },
  { id: '900104', file: 'reaction_effect.tgs', emoji: '❤️' },
  { id: '900106', file: 'diamond.tgs', emoji: '💎' },
  { id: '900107', file: 'winners.tgs', emoji: '🏆' },
  { id: '900108', file: 'robot.tgs', emoji: '🤖' },
  { id: '900109', file: 'palette.tgs', emoji: '🎨' },
  { id: '900110', file: 'writing.tgs', emoji: '✍️' },
  { id: '900102', file: 'hello_status.tgs', emoji: '😊' },
];

const PACK_GAMES: LocalStickerEntry[] = [
  { id: '900201', file: 'dice_6.tgs', emoji: '🎲' },
  { id: '900202', file: 'dice_idle.tgs', emoji: '🎯' },
  { id: '900203', file: 'dart_idle.tgs', emoji: '🏹' },
  { id: '900204', file: 'bball_idle.tgs', emoji: '🏀' },
  { id: '900205', file: 'fball_idle.tgs', emoji: '⚽' },
  { id: '900206', file: 'slot_pull.tgs', emoji: '🎰' },
  { id: '900207', file: 'dog_empty.tgs', emoji: '🐶' },
  { id: '900208', file: 'sleep.tgs', emoji: '😴' },
  { id: '900209', file: 'hours.tgs', emoji: '⏰' },
  { id: '900210', file: 'stats.tgs', emoji: '📊' },
];

const PACK_ACTIONS: LocalStickerEntry[] = [
  { id: '900301', file: 'stop.tgs', emoji: '🛑' },
  { id: '900302', file: 'toast_pin.tgs', emoji: '📌' },
  { id: '900303', file: 'toast_unpin.tgs', emoji: '📍' },
  { id: '900304', file: 'toast_saved.tgs', emoji: '🔖' },
  { id: '900305', file: 'toast_copy.tgs', emoji: '📋' },
  { id: '900306', file: 'toast_forward.tgs', emoji: '↪️' },
  { id: '900307', file: 'toast_archived.tgs', emoji: '📦' },
  { id: '900308', file: 'toast_mute.tgs', emoji: '🔇' },
  { id: '900309', file: 'toast_unmute.tgs', emoji: '🔔' },
  { id: '900310', file: 'toast_delete.tgs', emoji: '🗑️' },
];

function buildSticker(entry: LocalStickerEntry, shortName: string): ApiSticker {
  return {
    mediaType: 'sticker',
    id: entry.id,
    stickerSetInfo: { shortName },
    emoji: entry.emoji,
    isLottie: true,
    isVideo: false,
    width: 512,
    height: 512,
    isFree: true,
  };
}

export const BUILTIN_STICKER_URL_BY_ID = new Map<string, string>();
export const BUILTIN_STICKER_BY_ID = new Map<string, ApiSticker>();

function buildPack(
  id: string,
  shortName: string,
  title: string,
  entries: LocalStickerEntry[],
): ApiStickerSet {
  const stickers = entries.map((e) => {
    const s = buildSticker(e, shortName);
    BUILTIN_STICKER_URL_BY_ID.set(e.id, `./stickers/tg_placeholder/${e.file}`);
    BUILTIN_STICKER_BY_ID.set(e.id, s);
    return s;
  });
  if (entries.length > 0) {
    BUILTIN_STICKER_URL_BY_ID.set(id, `./stickers/tg_placeholder/${entries[0].file}`);
  }
  return {
    id,
    accessHash: id,
    shortName,
    title,
    count: stickers.length,
    installedDate: 1735689600,
    hasAnimatedThumb: true,
    stickers,
    covers: stickers.slice(0, 5),
  };
}

export const BUILTIN_STICKER_SETS: ApiStickerSet[] = [
  buildPack('9001', 'fdb_official_tgs', '发电报动态贴纸', PACK_OFFICIAL),
  buildPack('9002', 'fdb_games_tgs', '趣味互动贴纸', PACK_GAMES),
  buildPack('9003', 'fdb_status_tgs', '快捷状态贴纸', PACK_ACTIONS),
];

export function findBuiltinStickerSet(shortName?: string, id?: string): ApiStickerSet | undefined {
  return BUILTIN_STICKER_SETS.find((s) => (shortName && s.shortName === shortName) || (id && s.id === id));
}
