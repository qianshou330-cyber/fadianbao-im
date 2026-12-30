import { existsSync, readFileSync } from 'fs';
import path from 'path';
import { gunzipSync } from 'zlib';
import { describe, expect, it } from 'vitest';

import { dispatchFdbMethod, REACTION_TGS_BY_EMOJI } from './methods';
import { getBundledBuiltinStickerUrl, isBundledBuiltinStickerId } from './stickers';

const BUILTIN_STICKERS_DIR = path.resolve(__dirname, '../../../public/stickers/builtin');
const REACTION_CENTER_DIR = path.resolve(__dirname, '../../../public/stickers/reaction_center');

describe('Reaction CenterIcon 50%-Centered Official Alignment', () => {
  it('returns all 18 canonical reactions with distinct 50%-centered centerIcon .tgs assets on disk', async () => {
    const reactions = await dispatchFdbMethod('fetchAvailableReactions', []);
    expect(reactions).toHaveLength(18);

    const byEmoji = new Map<string, any>();
    for (const r of reactions) {
      if (r.reaction?.type === 'emoji') {
        byEmoji.set(r.reaction.emoticon, r);
      }
    }

    // Core semantic alignment assertions (no 👍->👋 or ❤️->❤️‍🔥)
    expect(byEmoji.get('👍')?.selectAnimation?.id).toBe('900611');
    expect(byEmoji.get('👍')?.centerIcon?.id).toBe('905001');
    expect(byEmoji.get('❤️')?.selectAnimation?.id).toBe('900601');
    expect(byEmoji.get('❤️')?.centerIcon?.id).toBe('905002');
    expect(byEmoji.get('🔥')?.selectAnimation?.id).toBe('900708');
    expect(byEmoji.get('🔥')?.centerIcon?.id).toBe('905003');
    expect(byEmoji.get('😂')?.selectAnimation?.id).toBe('900501');
    expect(byEmoji.get('😂')?.centerIcon?.id).toBe('905004');
    expect(byEmoji.get('👎')?.selectAnimation?.id).toBe('900612');
    expect(byEmoji.get('👎')?.centerIcon?.id).toBe('905010');

    for (const r of reactions) {
      const emoji = r.reaction.emoticon;
      const spec = REACTION_TGS_BY_EMOJI[emoji];
      expect(spec, `Missing REACTION_TGS_BY_EMOJI entry for ${emoji}`).toBeDefined();
      expect(r.centerIcon?.id).toBe(spec.centerDocId);
      expect(r.centerIcon?.id).not.toBe(r.selectAnimation?.id);
      expect(isBundledBuiltinStickerId(spec.centerDocId)).toBe(true);
      expect(getBundledBuiltinStickerUrl(spec.centerDocId)).toContain(`/reaction_center/${spec.centerDocId}.tgs`);

      const fullPath = path.join(BUILTIN_STICKERS_DIR, `${spec.iconDocId}.tgs`);
      const centerPath = path.join(REACTION_CENTER_DIR, `${spec.centerDocId}.tgs`);
      expect(existsSync(fullPath), `Missing full TGS ${fullPath}`).toBe(true);
      expect(existsSync(centerPath), `Missing center TGS ${centerPath}`).toBe(true);

      const json = JSON.parse(gunzipSync(readFileSync(centerPath)).toString('utf8'));
      expect(json.layers).toHaveLength(1);
      expect(json.layers[0].ty).toBe(0);
      expect(json.layers[0].ks.s.k[0]).toBe(50);
      expect(json.layers[0].ks.s.k[1]).toBe(50);
      expect(json.layers[0].ks.p.k[0]).toBe(256);
      expect(json.layers[0].ks.p.k[1]).toBe(256);
      expect(json.layers[0].ks.a.k[0]).toBe(256);
      expect(json.layers[0].ks.a.k[1]).toBe(256);
    }
  });
});
