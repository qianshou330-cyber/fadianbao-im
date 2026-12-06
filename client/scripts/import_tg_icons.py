#!/usr/bin/env python3
"""
Import curated monochrome placeholder icons from telegramdesktop/tdesktop
(excluding Telegram's paper-plane logo!) and convert their black-background RGB
alpha masks into Flutter-native pure-white transparent RGBA resolution-aware
assets (1.0x, 2.0x, 3.0x) under client/assets/icons/tg_placeholder/.

Usage:
  python3 scripts/import_tg_icons.py [--source /tmp/tg_icons_src]
  python3 scripts/import_tg_icons.py --verify
"""
import argparse
import shutil
import subprocess
import sys
from pathlib import Path
from PIL import Image

CLIENT_DIR = Path(__file__).resolve().parent.parent
OUT_DIR = CLIENT_DIR / "assets" / "icons" / "tg_placeholder"

# 76 curated icons mapped as: target_name -> relative stem under Telegram/Resources/icons/
# Strictly excludes Telegram logo assets (FaDianBao retains its own emerald paper-plane logo).
ICON_MANIFEST: dict[str, str] = {
    # Navigation, rail, accounts & actions
    "add": "menu/add",
    "add_account": "menu/add_account",
    "admin": "menu/admin",
    "archive": "menu/archive",
    "archive_open": "menu/archive_open",
    "broadcast": "menu/boosts",
    "cancel": "menu/cancel",
    "channel": "menu/channel",
    "clear": "menu/clear",
    "copy": "menu/copy",
    "delete": "menu/delete",
    "download": "menu/download",
    "edit": "menu/edit",
    "emoji": "menu/emoji",
    "export_chat": "menu/export",
    "file": "menu/file",
    "forward": "menu/forward",
    "groups": "menu/groups",
    "info": "menu/info",
    "lock": "menu/lock",
    "mute": "menu/mute",
    "night_mode": "menu/night_mode",
    "pin": "menu/pin",
    "unpin": "menu/unpin",
    "poll": "menu/create_poll",
    "profile": "menu/profile",
    "reply": "menu/reply",
    "saved_messages": "menu/saved_messages",
    "save_image": "menu/save_image",
    "search": "menu/search",
    "select": "menu/select",
    "send": "menu/send",
    "settings": "menu/settings",
    "share": "menu/share",
    "shield": "menu/factcheck",
    "star": "menu/star",
    "tag_filter": "menu/tag_filter",
    "unmute": "menu/unmute",
    "add_to_folder": "menu/add_to_folder",
    "all_media": "menu/all_media",
    "group_log": "menu/group_log",
    # Chat input, history & dialogs
    "input_attach": "chat/input_attach",
    "input_record": "chat/input_record",
    "input_record_filled": "chat/input_record_filled",
    "input_schedule": "chat/input_schedule",
    "input_save": "chat/input_save",
    "input_smile": "chat/input_smile_face",
    "quick_reply": "chat/input_bot_command",
    "dialogs_lock_on": "dialogs/dialogs_lock_on",
    "dialogs_lock_off": "dialogs/dialogs_lock_off",
    "dialogs_mention": "dialogs/dialogs_mention",
    "dialogs_mute": "dialogs/dialogs_mute",
    "dialogs_pinned": "dialogs/dialogs_pinned",
    "dialogs_sent": "dialogs/dialogs_sent",
    "dialogs_received": "dialogs/dialogs_received",
    "menu": "dialogs/dialogs_menu",
    "history_down": "history_down_arrow",
    "bubble_tail": "bubble_tail",
    # Audio / media player
    "play": "player/player_play",
    "pause": "player/player_pause",
    "speed": "player/player_speed",
    # Right Info & Shared Media drawer
    "info_media_photo": "info/info_media_photo",
    "info_media_file": "info/info_media_file",
    "info_media_voice": "info/info_media_voice",
    "info_media_link": "info/info_media_link",
    "info_members": "info/info_members",
    "info_permissions": "info/info_permissions",
    "info_add_member": "info/info_add_member",
    "info_back": "info/info_back",
    "info_close": "info/info_close",
    # Settings
    "settings_palette": "settings/palette",
    "settings_notifications": "settings/notifications",
    "settings_folders": "settings/folders",
    # 12 Folder / Tag Icons
    "folder_all": "folders/folders_all",
    "folder_favorite": "folders/folders_favorite",
    "folder_group": "folders/folders_group",
    "folder_channels": "folders/folders_channels",
    "folder_private": "folders/folders_private",
    "folder_work": "folders/folders_work",
    "folder_crown": "folders/folders_crown",
    "folder_unread": "folders/folders_unread",
    "folder_custom": "folders/folders_custom",
    "folder_edit": "folders/folders_edit",
    "folder_note": "folders/folders_note",
    "folder_home": "folders/folders_home",
}


def convert_rgb_mask_to_rgba(src_path: Path, dst_path: Path) -> None:
    """Convert tdesktop monochrome black-bg RGB/opaque-RGBA mask PNG to pure-white transparent RGBA PNG."""
    im = Image.open(src_path)
    if im.mode == "RGBA":
        a_ch = im.getchannel("A")
        if a_ch.getpixel((0, 0)) < 10 and a_ch.getpixel((im.width - 1, 0)) < 10:
            alpha = a_ch
        else:
            alpha = im.convert("L")
    else:
        alpha = im.convert("L")
    if alpha.getpixel((0, 0)) > 200 and alpha.getpixel((im.width - 1, 0)) > 200:
        alpha = alpha.point(lambda p: 255 - p)
    out = Image.new("RGBA", im.size, (255, 255, 255, 0))
    out.putalpha(alpha)
    dst_path.parent.mkdir(parents=True, exist_ok=True)
    out.save(dst_path, format="PNG", optimize=True)


def ensure_source_repo(src_dir: Path) -> Path:
    icons_root = src_dir / "Telegram" / "Resources" / "icons"
    if icons_root.exists():
        return icons_root
    print(f"Cloning tdesktop icons sparsely into {src_dir}...")
    if src_dir.exists():
        shutil.rmtree(src_dir)
    subprocess.run(
        [
            "git",
            "clone",
            "--depth=1",
            "--filter=blob:none",
            "--sparse",
            "https://github.com/telegramdesktop/tdesktop.git",
            str(src_dir),
        ],
        check=True,
    )
    subprocess.run(
        ["git", "-C", str(src_dir), "sparse-checkout", "set", "Telegram/Resources/icons"],
        check=True,
    )
    return icons_root


def import_icons(src_dir: Path) -> None:
    icons_root = ensure_source_repo(src_dir)
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    (OUT_DIR / "2.0x").mkdir(parents=True, exist_ok=True)
    (OUT_DIR / "3.0x").mkdir(parents=True, exist_ok=True)

    missing = []
    for name, stem in ICON_MANIFEST.items():
        p1 = icons_root / f"{stem}.png"
        p2 = icons_root / f"{stem}@2x.png"
        p3 = icons_root / f"{stem}@3x.png"
        if not p1.exists() or not p2.exists() or not p3.exists():
            missing.append(f"{name} ({stem})")
            continue
        convert_rgb_mask_to_rgba(p1, OUT_DIR / f"{name}.png")
        convert_rgb_mask_to_rgba(p2, OUT_DIR / "2.0x" / f"{name}.png")
        convert_rgb_mask_to_rgba(p3, OUT_DIR / "3.0x" / f"{name}.png")

    if missing:
        print("ERROR: Missing icons:", ", ".join(missing), file=sys.stderr)
        sys.exit(1)

    readme = OUT_DIR / "README.md"
    readme.write_text(
        "# Placeholder Icons (Isolated Directory)\n\n"
        "This directory contains temporary UI placeholder icons converted to transparent RGBA PNGs\n"
        "from `telegramdesktop/tdesktop` (GNU GPLv3), **excluding** the Telegram logo.\n\n"
        "- All UI components load icons exclusively through `lib/theme/fdb_icons.dart` (`FdbIcon`).\n"
        "- Before closed-source commercial redistribution, swap this directory with your own custom\n"
        "  or MIT/Apache icon pack using `python3 scripts/switch_icon_pack.py <your_icons_dir>`.\n",
        encoding="utf-8",
    )
    print(f"Successfully imported and RGBA-converted {len(ICON_MANIFEST)} icons (x3 scales = {len(ICON_MANIFEST)*3} PNGs) into {OUT_DIR}")


def verify_icons() -> None:
    errors = []
    for name in ICON_MANIFEST:
        for rel in [f"{name}.png", f"2.0x/{name}.png", f"3.0x/{name}.png"]:
            path = OUT_DIR / rel
            if not path.exists():
                errors.append(f"missing: {rel}")
                continue
            im = Image.open(path)
            if im.mode != "RGBA":
                errors.append(f"not RGBA: {rel} ({im.mode})")
                continue
            # Check background corners are transparent (tiny 8px slash icon touches 1 corner)
            if name != "bubble_tail":
                corners = [
                    im.getpixel((0, 0))[3],
                    im.getpixel((im.width - 1, 0))[3],
                    im.getpixel((0, im.height - 1))[3],
                    im.getpixel((im.width - 1, im.height - 1))[3],
                ]
                if sum(1 for a in corners if a > 120) >= 3:
                    errors.append(f"opaque corners({corners}): {rel}")
    if errors:
        print("Icon verification FAILED:", file=sys.stderr)
        for e in errors[:20]:
            print("  -", e, file=sys.stderr)
        sys.exit(1)
    print(f"VERIFIED: All {len(ICON_MANIFEST)} icons ({len(ICON_MANIFEST)*3} PNGs) exist in RGBA transparent format!")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--source", default="/tmp/tg_icons_src")
    parser.add_argument("--verify", action="store_true")
    args = parser.parse_args()
    if args.verify:
        verify_icons()
    else:
        import_icons(Path(args.source))
        verify_icons()


if __name__ == "__main__":
    main()
