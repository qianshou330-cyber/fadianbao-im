#!/usr/bin/env python3
"""
Replace isolated placeholder .tgs animated stickers with your own custom
brand sticker pack with ZERO UI code changes.

Usage:
  python3 client/scripts/switch_sticker_pack.py --source /path/to/my_tgs_dir
"""

import argparse
import gzip
import json
import shutil
import sys
from pathlib import Path

from import_tg_stickers import STICKER_MAP, validate_tgs_bytes


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--source", required=True, help="Directory containing replacement <name>.tgs or <name>.json files")
    args = parser.parse_args()

    src_dir = Path(args.source).resolve()
    dst_dir = Path(__file__).resolve().parent.parent / "assets" / "stickers" / "tg_placeholder"
    if not src_dir.is_dir():
        print(f"Source directory not found: {src_dir}", file=sys.stderr)
        return 1

    replaced = 0
    for name in STICKER_MAP:
        tgs_src = src_dir / f"{name}.tgs"
        json_src = src_dir / f"{name}.json"
        dst = dst_dir / f"{name}.tgs"
        if tgs_src.exists():
            raw = tgs_src.read_bytes()
            validate_tgs_bytes(raw, name)
            shutil.copy2(tgs_src, dst)
            replaced += 1
        elif json_src.exists():
            data = json.loads(json_src.read_text(encoding="utf-8"))
            if not isinstance(data, dict) or "layers" not in data:
                print(f"Invalid Lottie JSON: {json_src}", file=sys.stderr)
                return 1
            dst.write_bytes(gzip.compress(json_src.read_bytes()))
            replaced += 1

    print(f"Replaced {replaced}/{len(STICKER_MAP)} sticker assets in {dst_dir}.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
