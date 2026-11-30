#!/usr/bin/env python3
"""Regenerate the README's retention diagram (Python 3, Pillow, DejaVu Sans)."""

from collections import Counter
from functools import lru_cache
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont


OUT = Path(__file__).resolve().parents[1] / "docs/diagrams/priority-eviction.gif"
W, H = 960, 606
BG = "#101827"
PANEL = "#172336"
SHELF = "#111d2f"
LINE = "#34465f"
INK = "#f5f8ff"
MUTED = "#b7c7dc"
BLUE = ("#a9d7ff", "#203b57")
VIOLET = ("#d6c7ff", "#342951")
AMBER = ("#ffda98", "#4a3926")
RED = ("#ffb5ae", "#532f39")
GREEN = ("#a4f0cc", "#18463e")

FILES = (
    ("project.tar", 50, BLUE, ("AB", "AC", "AJ")),
    ("photos.tar", 20, VIOLET, ("DE", "DF")),
    ("cache.bin", 5, AMBER, ("GH", "GI")),
)
COLORS = {part: color for _, _, color, versions in FILES
          for parts in versions for part in parts}
COLORS["J"] = GREEN
SLOTS = "ABCDEFGIH"  # Leave H at the end so J can visibly take the same slot.
INCOMING = (0, 2)
VICTIM = (2, 0)

STEPS = ("Storage is full", "Pick a version", "Free one part", "Save new version")
NOTES = (
    ("project.tar v3 needs just one more slot.",
     "It reuses A from previous versions. Only J needs to be uploaded."),
    ("cache.bin has the lowest priority, so its v1 goes first.",
     "Both cache versions are the same size, so the less recent one goes first."),
    ("Only H is freed. G is still needed.",
     "H was unique to cache.bin v1. The surviving v2 still references G."),
    ("J takes the free slot. All higher-priority versions stay.",
     "project.tar now has 3 versions, photos.tar keeps both, and cache.bin keeps v2."),
)


@lru_cache
def font(size, bold=False):
    name = "DejaVuSans-Bold.ttf" if bold else "DejaVuSans.ttf"
    return ImageFont.truetype(name, size)


def frame(step, motion=1):
    im = Image.new("RGB", (W, H), BG)
    d = ImageDraw.Draw(im)
    removed = step >= 2
    saved = step == 3 and motion == 1
    refs = Counter(part
                   for row, (_, _, _, versions) in enumerate(FILES)
                   for col, parts in enumerate(versions)
                   if ((row, col) != INCOMING or saved)
                   and ((row, col) != VICTIM or not removed)
                   for part in parts)

    def box(bounds, fill, border=None, radius=10):
        d.rounded_rectangle(bounds, radius, fill, outline=border)

    def label(x, y, message, size, color=INK, bold=False, anchor="lt"):
        d.text((x, y), message, fill=color, font=font(size, bold), anchor=anchor)

    def chip(x, y, part, w=32, h=30, marked=False):
        front, back = RED if marked else COLORS[part]
        box((x, y, x + w - 1, y + h - 1), back, front, 7)
        label(x + w // 2, y + h // 2, part, 16, front, True, "mm")

    label(32, 22, "SIMPLE BACKUPER  /  RETENTION", 13, BLUE[0], True)
    label(32, 46, "Keep more versions of important files", 35, bold=True)
    for i, name in enumerate(STEPS):
        x = 32 + i * 226
        active = i == step
        box((x, 101, x + 217, 139), BLUE[1] if active else PANEL,
            BLUE[0] if active else LINE, 8)
        label(x + 12, 112, f"{i + 1:02}", 14, BLUE[0] if active else MUTED, True)
        label(x + 43, 111, name, 15, INK if active else MUTED, True)

    label(48, 157, "FILE / PRIORITY", 13, MUTED, True)
    label(270, 157, "VERSIONS  ·  OLDEST FIRST", 13, MUTED, True)
    for row, (name, priority, color, versions) in enumerate(FILES):
        y = 178 + row * 82
        box((32, y, 928, y + 72), PANEL, LINE)
        label(48, y + 13, name, 20, bold=True)
        label(48, y + 42, f"Priority {priority}", 15, color[0], True)
        for col, parts in enumerate(versions):
            x = 270 + 218 * col
            incoming = (row, col) == INCOMING
            victim = (row, col) == VICTIM
            picked = victim and step == 1
            gone = victim and removed
            border = RED[0] if picked else GREEN[0] if incoming and saved else LINE
            box((x, y + 9, x + 210, y + 63), SHELF, border, 8)
            label(x + 14, y + 36, f"v{col + 1}", 17,
                  MUTED if gone else INK, True, "lm")
            if gone:
                label(x + 56, y + 36, "VERSION REMOVED", 12, RED[0], True, "lm")
                continue
            for k, part in enumerate(parts):
                if not (part == "J" and step == 3 and not saved):
                    chip(x + 55 + 40 * k, y + 21, part, marked=picked and part == "H")
            if picked or incoming:
                status = "SELECTED" if picked else "SAVED" if saved else "INCOMING"
                accent = RED[0] if picked else GREEN[0]
                label(x + 136, y + 36, status, 11, accent, True, "lm")

    used = len(refs) + int(step == 2 and motion < 1)
    label(32, 422, "STORAGE  /  ONE SLOT PER STORED PART", 13, MUTED, True)
    label(928, 420, f"{used} / {len(SLOTS)} slots used", 16, INK, True, "rt")
    box((32, 447, 928, 520), SHELF, LINE)
    for i, part in enumerate(SLOTS):
        x = 43 + i * 98
        box((x, 456, x + 89, 510), PANEL, LINE, 7)
        if part == "H" and saved:
            part = "J"
        if part == "H" and removed:
            if step == 2 and motion < 1:
                # Shrink the unique part into its slot until it vanishes.
                width = round(88 * (1 - motion))
                if width >= 8:
                    dx = (90 - width) // 2
                    box((x + dx, 460, x + dx + width - 1, 506), RED[1], RED[0], 6)
                if width >= 20:
                    label(x + 45, 483, "H", 19, RED[0], True, "mm")
            else:
                label(x + 45, 483, "FREE", 13, MUTED, True, "mm")
            continue
        front, back = RED if part == "H" and step == 1 else COLORS[part]
        box((x, 456, x + 89, 510), back, front, 7)
        label(x + 45, 464, part, 19, front, True, "mt")
        n = refs[part]
        label(x + 45, 489, f"{n} ref{'s' if n > 1 else ''}", 12, front, False, "mt")

    if step == 3 and not saved:
        # Move the incoming part from its version card to the freed slot.
        ease = motion * motion * (3 - 2 * motion)
        x = round(801 + 55 * ease)
        y = round(199 + 269 * ease)
        chip(x, y, "J")

    title, detail = NOTES[step]
    box((32, 535, 928, 585), PANEL, LINE)
    d.rounded_rectangle((32, 535, 38, 584), 3, (BLUE, RED, AMBER, GREEN)[step][0])
    label(50, 542, title, 18, bold=True)
    label(50, 566, detail, 14, MUTED)
    return im


def main():
    scenes = [(0, 1, 3100), (1, 1, 3500)]
    for step, intervals in ((2, 14), (3, 24)):
        scenes.extend((step, i / intervals, 50) for i in range(1, intervals))
        scenes.append((step, 1, 3400))
    frames = [frame(step, motion) for step, motion, _ in scenes]
    # A shared palette keeps the text and background stable during playback.
    samples = Image.new("RGB", (W, 4 * H))
    for step in range(4):
        samples.paste(frame(step), (0, step * H))
    palette = samples.quantize(colors=128)
    frames = [im.quantize(palette=palette, dither=Image.Dither.NONE) for im in frames]
    OUT.parent.mkdir(parents=True, exist_ok=True)
    frames[0].save(OUT, save_all=True, append_images=frames[1:],
                   duration=[ms for _, _, ms in scenes], loop=0, optimize=True)


if __name__ == "__main__":
    main()
