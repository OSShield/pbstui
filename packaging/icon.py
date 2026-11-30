"""Renders packaging/icon.svg to packaging/pbstui.ico (Pillow only).

Run: python3 packaging/icon.py. Sizes up to 24 px use the design's heavier
small-size variant so the strokes stay visible.
"""
from math import sqrt
from pathlib import Path

from PIL import Image, ImageDraw

TILE, FG, ACCENT = "#16181D", "#F2F0EA", "#E57000"
SS = 8  # supersampling


def stroke(d, a, b, w, s):
    """Square-capped segment a-b of width w: together, two of these meet in
    the miter join of the 90 degree chevron."""
    (x1, y1), (x2, y2) = a, b
    ln = sqrt((x2 - x1) ** 2 + (y2 - y1) ** 2)
    ux, uy = (x2 - x1) / ln * w / 2, (y2 - y1) / ln * w / 2  # along, half width
    nx, ny = -uy, ux
    pts = [(x1 - ux + nx, y1 - uy + ny), (x2 + ux + nx, y2 + uy + ny),
           (x2 + ux - nx, y2 + uy - ny), (x1 - ux - nx, y1 - uy - ny)]
    d.polygon([(x * s, y * s) for x, y in pts], fill=FG)


def render(px):
    small = px <= 24
    w, bar = (56, (262, 320, 390, 376)) if small else (46, (262, 329, 390, 375))
    size = px * SS
    s = size / 512
    img = Image.new("RGBA", (size, size), (0, 0, 0, 0))
    d = ImageDraw.Draw(img)
    d.rounded_rectangle((0, 0, size - 1, size - 1), radius=112 * s, fill=TILE)
    stroke(d, (222, 160), (126, 256), w, s)
    stroke(d, (126, 256), (222, 352), w, s)
    d.rectangle([c * s for c in bar], fill=ACCENT)
    return img.resize((px, px), Image.LANCZOS)


if __name__ == "__main__":
    out = Path(__file__).with_name("pbstui.ico")
    sizes = [16, 24, 32, 48, 64, 128, 256]
    imgs = [render(p) for p in sizes]
    imgs[-1].save(out, sizes=[(p, p) for p in sizes], append_images=imgs[:-1])
    render(512).save(out.with_name("icon.png"))
    print("wrote", out)
