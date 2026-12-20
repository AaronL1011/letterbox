# /// script
# dependencies = ["pillow==13.0.0", "resvg-py==0.5.0"]
# ///
"""Refresh the checked-in icons with `uv run scripts/pwa-icons.py` (not needed to build)."""

from io import BytesIO
from pathlib import Path
from xml.etree import ElementTree

import resvg_py
from PIL import Image, ImageDraw

ROOT = Path(__file__).resolve().parents[1] / "web/static/root"
# Drop the animation and the header's :target rules that hide the envelope.
svg = ElementTree.parse(ROOT / "icon.svg").getroot()
svg.remove(svg.find("{*}style"))
markup = ElementTree.tostring(svg, encoding="unicode")
mailbox = Image.open(BytesIO(resvg_py.svg_to_bytes(svg_string=markup)))
assert mailbox.size == (40, 36)
assert mailbox.getpixel((16, 21))[:3] == (255, 240, 214), "missing envelope"


def tile(name, size, scale, rounded=False):
    # Round only the desktop tile. Apple and Android apply their own masks.
    paper = "#fff4df"
    if rounded:
        n = size * 4
        image = Image.new("RGBA", (n, n))
        ImageDraw.Draw(image).rounded_rectangle((0, 0, n - 1, n - 1), n * 0.22, fill=paper)
        image = image.resize((size, size), Image.Resampling.LANCZOS)
    else:
        image = Image.new("RGB", (size, size), paper)
    mark = mailbox.resize((40 * scale, 36 * scale), Image.Resampling.NEAREST)
    # Centre the body optically, allowing for the open door at bottom left.
    image.paste(mark, (size // 2 - 21 * scale, size // 2 - 17 * scale), mark)
    if name == "icon-maskable.png":
        # No foreground pixel may fall outside Android's circular safe zone.
        for y in range(size):
            for x in range(size):
                if (x - size / 2) ** 2 + (y - size / 2) ** 2 > (size * 0.4) ** 2:
                    assert image.getpixel((x, y)) == image.getpixel((0, 0))
    image.save(ROOT / name, optimize=True)


tile("icon-192.png", 192, 4, rounded=True)
tile("icon-512.png", 512, 10, rounded=True)
tile("icon-maskable.png", 512, 8)  # Entire mark inside the central 80% diameter.
tile("apple-touch-icon.png", 180, 4)

# The compose shortcut uses the same pencil as navIcon("pencil") in views.templ.
pencil = '''<svg xmlns="http://www.w3.org/2000/svg" width="96" height="96" viewBox="-4 -4 32 32">
  <circle cx="12" cy="12" r="16" fill="#fff4df"/>
  <path d="m16 3 5 5M4 20l4-1L20 7a2.2 2.2 0 0 0-3-3L5 16l-1 4Z" fill="none"
        stroke="#9e402b" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>
</svg>'''
(ROOT / "compose.png").write_bytes(resvg_py.svg_to_bytes(svg_string=pencil))

# Legacy favicon requests: give the mailbox the full canvas at tab sizes.
favicon = Image.new("RGBA", (40, 40))
favicon.paste(mailbox, (0, 2))
favicon.resize((240, 240), Image.Resampling.NEAREST).save(
    ROOT / "favicon.ico", sizes=[(16, 16), (32, 32), (48, 48)]
)
