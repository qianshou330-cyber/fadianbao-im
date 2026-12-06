#!/usr/bin/env python3
"""
Drop-in commercial icon pack swapper for FaDianBao (发电报).
Replaces client/assets/icons/tg_placeholder/ with your own custom/MIT/Apache PNG icons
without touching any Flutter UI code.

Usage:
  python3 scripts/switch_icon_pack.py /path/to/your_custom_icons_dir
"""
import shutil
import sys
from pathlib import Path

from import_tg_icons import ICON_MANIFEST, OUT_DIR


def main() -> None:
    if len(sys.argv) < 2:
        print("Usage: python3 scripts/switch_icon_pack.py <custom_icons_dir>")
        print(f"Expected {len(ICON_MANIFEST)} PNG names (e.g. reply.png, copy.png, send.png...)")
        sys.exit(1)

    src = Path(sys.argv[1]).resolve()
    if not src.exists():
        print(f"Directory not found: {src}", file=sys.stderr)
        sys.exit(1)

    replaced = 0
    missing = []
    for name in ICON_MANIFEST:
        p1 = src / f"{name}.png"
        if not p1.exists():
            missing.append(name)
            continue
        shutil.copy2(p1, OUT_DIR / f"{name}.png")
        for scale in ("2.0x", "3.0x"):
            ps = src / scale / f"{name}.png"
            shutil.copy2(ps if ps.exists() else p1, OUT_DIR / scale / f"{name}.png")
        replaced += 1

    print(f"Replaced {replaced}/{len(ICON_MANIFEST)} icons from {src}")
    if missing:
        print(f"Remaining placeholder icons ({len(missing)}): {', '.join(missing[:15])}")


if __name__ == "__main__":
    main()
