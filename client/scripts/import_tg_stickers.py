#!/usr/bin/env python3
"""
Download & verify 30 authentic Telegram Desktop .tgs (gzipped Lottie JSON)
animated stickers & UI micro-animations into an isolated placeholder directory:
  client/assets/stickers/tg_placeholder/

All 30 placeholder .tgs files are physically isolated from business logic so
they can be replaced in one command via switch_sticker_pack.py later.
"""

import argparse
import gzip
import json
import sys
import urllib.request
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

BASE_URL = "https://raw.githubusercontent.com/telegramdesktop/tdesktop/dev/Telegram/Resources/animations"

# 30 authentic .tgs assets grouped into 3 clean buckets:
# - 12 Daily Chat Stickers
# - 8 Fun Interactive Dice / Celebration Stickers
# - 10 UI Toast & Reaction Micro-Animations
STICKER_MAP = {
    # Pack 1: 12 Daily Animated Stickers
    "greeting": "greeting.tgs",
    "cake": "cake.tgs",
    "diamond": "diamond.tgs",
    "sleep": "sleep.tgs",
    "writing": "writing.tgs",
    "robot": "robot.tgs",
    "dog_empty": "dog_empty.tgs",
    "hello_status": "hello_status.tgs",
    "palette": "palette.tgs",
    "stats": "stats.tgs",
    "hours": "hours.tgs",
    "stop": "stop.tgs",
    # Pack 2: 8 Fun Dice / Sports / Celebration Stickers
    "dice_idle": "dice/dice_idle.tgs",
    "dice_6": "dice/dice_6.tgs",
    "dart_idle": "dice/dart_idle.tgs",
    "bball_idle": "dice/bball_idle.tgs",
    "fball_idle": "dice/fball_idle.tgs",
    "slot_pull": "dice/slot_pull.tgs",
    "winners": "dice/winners.tgs",
    "sparkles_emoji": "chat/sparkles_emoji.tgs",
    # Pack 3: 10 UI Toast & Reaction Micro-Animations
    "toast_copy": "toast/copy.tgs",
    "toast_pin": "toast/pin.tgs",
    "toast_unpin": "toast/unpin.tgs",
    "toast_mute": "toast/mute.tgs",
    "toast_unmute": "toast/unmute.tgs",
    "toast_forward": "toast/forward.tgs",
    "toast_delete": "toast/delete.tgs",
    "toast_archived": "toast/chats_archived.tgs",
    "toast_saved": "toast/saved_messages.tgs",
    "reaction_effect": "star_reaction/effect1.tgs",
}


def validate_tgs_bytes(raw: bytes, name: str) -> None:
    try:
        decompressed = gzip.decompress(raw)
    except Exception as e:
        raise ValueError(f"{name}.tgs is not valid gzip: {e}")
    try:
        data = json.loads(decompressed.decode("utf-8"))
    except Exception as e:
        raise ValueError(f"{name}.tgs is not valid JSON: {e}")
    if not isinstance(data, dict) or "layers" not in data or "fr" not in data:
        raise ValueError(f"{name}.tgs missing Lottie keys (layers/fr)")


def fetch_one(name: str, rel_path: str, out_dir: Path) -> str:
    url = f"{BASE_URL}/{rel_path}"
    req = urllib.request.Request(url, headers={"User-Agent": "FaDianBao-StickerImporter/2.2"})
    with urllib.request.urlopen(req, timeout=25) as resp:
        raw = resp.read()
    validate_tgs_bytes(raw, name)
    dst = out_dir / f"{name}.tgs"
    dst.write_bytes(raw)
    return f"{name}.tgs ({len(raw)} B)"


def verify_all(out_dir: Path) -> int:
    missing = []
    invalid = []
    total_bytes = 0
    for name in STICKER_MAP:
        dst = out_dir / f"{name}.tgs"
        if not dst.exists():
            missing.append(name)
            continue
        raw = dst.read_bytes()
        total_bytes += len(raw)
        try:
            validate_tgs_bytes(raw, name)
        except Exception as e:
            invalid.append(str(e))
    if missing or invalid:
        print(f"VERIFY FAILED: missing={missing}, invalid={invalid}", file=sys.stderr)
        return 1
    print(
        f"VERIFIED: All {len(STICKER_MAP)} .tgs animated stickers exist and decode as valid Lottie JSON "
        f"(total {total_bytes / 1024:.1f} KB)!"
    )
    return 0


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--verify", action="store_true", help="Verify all 30 .tgs assets without downloading")
    args = parser.parse_args()

    out_dir = Path(__file__).resolve().parent.parent / "assets" / "stickers" / "tg_placeholder"
    out_dir.mkdir(parents=True, exist_ok=True)

    if args.verify:
        return verify_all(out_dir)

    print(f"Downloading {len(STICKER_MAP)} authentic .tgs assets into {out_dir}...")
    errors = []
    with ThreadPoolExecutor(max_workers=8) as pool:
        futs = {
            pool.submit(fetch_one, name, rel, out_dir): name
            for name, rel in STICKER_MAP.items()
        }
        for fut in as_completed(futs):
            name = futs[fut]
            try:
                msg = fut.result()
                print(f"  OK: {msg}")
            except Exception as e:
                errors.append(f"{name}: {e}")
    if errors:
        print("ERRORS:\n  " + "\n  ".join(errors), file=sys.stderr)
        return 1
    return verify_all(out_dir)


if __name__ == "__main__":
    raise SystemExit(main())
