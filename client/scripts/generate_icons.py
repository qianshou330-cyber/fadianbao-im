#!/usr/bin/env python3
"""Generate Windows .ico, Inno Setup bitmaps, Android mipmaps, and Flutter assets from brand/logo_source.png."""
import os
from pathlib import Path
from PIL import Image, ImageDraw

CLIENT_DIR = Path(__file__).resolve().parent.parent
SRC_LOGO = CLIENT_DIR / "brand" / "logo_source.png"


def make_rounded(img: Image.Image, radius_ratio: float = 0.22) -> Image.Image:
    rgba = img.convert("RGBA")
    w, h = rgba.size
    radius = int(min(w, h) * radius_ratio)
    mask = Image.new("L", (w, h), 0)
    draw = ImageDraw.Draw(mask)
    draw.rounded_rectangle([(0, 0), (w - 1, h - 1)], radius=radius, fill=255)
    out = Image.new("RGBA", (w, h), (0, 0, 0, 0))
    out.paste(rgba, (0, 0), mask)
    return out


def make_circle(img: Image.Image) -> Image.Image:
    rgba = img.convert("RGBA")
    w, h = rgba.size
    mask = Image.new("L", (w, h), 0)
    draw = ImageDraw.Draw(mask)
    draw.ellipse([(0, 0), (w - 1, h - 1)], fill=255)
    out = Image.new("RGBA", (w, h), (0, 0, 0, 0))
    out.paste(rgba, (0, 0), mask)
    return out


def generate_inno_wizard_large(src: Image.Image, dst: Path) -> None:
    # 164x314 24-bit BMP with obsidian charcoal vertical gradient matching logo + rounded logo centered
    w, h = 164, 314
    canvas = Image.new("RGB", (w, h))
    top_rgb = (44, 46, 51)
    mid_rgb = (22, 24, 28)
    bot_rgb = (10, 11, 13)
    px = canvas.load()
    for y in range(h):
        t = y / (h - 1)
        if t < 0.5:
            u = t * 2
            r = int(top_rgb[0] * (1 - u) + mid_rgb[0] * u)
            g = int(top_rgb[1] * (1 - u) + mid_rgb[1] * u)
            b = int(top_rgb[2] * (1 - u) + mid_rgb[2] * u)
        else:
            u = (t - 0.5) * 2
            r = int(mid_rgb[0] * (1 - u) + bot_rgb[0] * u)
            g = int(mid_rgb[1] * (1 - u) + bot_rgb[1] * u)
            b = int(mid_rgb[2] * (1 - u) + bot_rgb[2] * u)
        for x in range(w):
            px[x, y] = (r, g, b)

    badge = make_rounded(src.resize((104, 104), Image.Resampling.LANCZOS), 0.24)
    # Soft white border ring
    ring = Image.new("RGBA", (112, 112), (0, 0, 0, 0))
    d = ImageDraw.Draw(ring)
    d.rounded_rectangle([(0, 0), (111, 111)], radius=28, fill=(255, 255, 255, 70))
    ring.paste(badge, (4, 4), badge)

    canvas_rgba = canvas.convert("RGBA")
    canvas_rgba.alpha_composite(ring, ((w - 112) // 2, 72))
    dst.parent.mkdir(parents=True, exist_ok=True)
    canvas_rgba.convert("RGB").save(dst, format="BMP")


def generate_inno_wizard_small(src: Image.Image, dst: Path) -> None:
    # 55x58 24-bit BMP
    canvas = Image.new("RGB", (55, 58), (255, 255, 255))
    icon = make_rounded(src.resize((52, 52), Image.Resampling.LANCZOS), 0.22)
    rgba = canvas.convert("RGBA")
    rgba.alpha_composite(icon, (1, 3))
    dst.parent.mkdir(parents=True, exist_ok=True)
    rgba.convert("RGB").save(dst, format="BMP")


def main() -> None:
    if not SRC_LOGO.exists():
        raise FileNotFoundError(f"Missing logo source: {SRC_LOGO}")

    raw = Image.open(SRC_LOGO).convert("RGBA")
    # Center-crop to square if needed
    side = min(raw.size)
    left = (raw.width - side) // 2
    top = (raw.height - side) // 2
    square = raw.crop((left, top, left + side, top + side))

    # 1. Flutter app assets
    assets_dir = CLIENT_DIR / "assets"
    assets_dir.mkdir(parents=True, exist_ok=True)
    square.resize((512, 512), Image.Resampling.LANCZOS).save(assets_dir / "logo.png")
    make_rounded(square.resize((512, 512), Image.Resampling.LANCZOS), 0.22).save(
        assets_dir / "logo_rounded.png"
    )

    # 2. Windows multi-size .ico (rounded corners look super sharp on Windows 10/11 taskbar & desktop)
    win_ico = CLIENT_DIR / "windows" / "runner" / "resources" / "app_icon.ico"
    win_ico.parent.mkdir(parents=True, exist_ok=True)
    ico_base = make_rounded(square.resize((256, 256), Image.Resampling.LANCZOS), 0.20)
    ico_sizes = [(16, 16), (24, 24), (32, 32), (48, 48), (64, 64), (128, 128), (256, 256)]
    ico_base.save(win_ico, format="ICO", sizes=ico_sizes)

    # 3. Inno Setup wizard bitmaps
    installer_dir = CLIENT_DIR / "windows" / "installer"
    generate_inno_wizard_large(square, installer_dir / "wizard_large.bmp")
    generate_inno_wizard_small(square, installer_dir / "wizard_small.bmp")

    # 4. Android launcher mipmaps
    android_res = CLIENT_DIR / "android" / "app" / "src" / "main" / "res"
    mipmap_sizes = {
        "mipmap-mdpi": 48,
        "mipmap-hdpi": 72,
        "mipmap-xhdpi": 96,
        "mipmap-xxhdpi": 144,
        "mipmap-xxxhdpi": 192,
    }
    for folder, px in mipmap_sizes.items():
        d = android_res / folder
        d.mkdir(parents=True, exist_ok=True)
        resized = square.resize((px, px), Image.Resampling.LANCZOS)
        make_rounded(resized, 0.22).save(d / "ic_launcher.png")
        make_circle(resized).save(d / "ic_launcher_round.png")

    print("Generated all FaDianBao icons successfully:")
    print(f"  - {assets_dir / 'logo.png'}")
    print(f"  - {assets_dir / 'logo_rounded.png'}")
    print(f"  - {win_ico}")
    print(f"  - {installer_dir / 'wizard_large.bmp'}")
    print(f"  - {installer_dir / 'wizard_small.bmp'}")
    print(f"  - {android_res}/mipmap-*/ic_launcher*.png")


if __name__ == "__main__":
    main()
