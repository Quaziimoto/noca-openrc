# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Draws noca_voice/mascot.png: one row for each mood, and in each row the face at
rest, two open mouths and a blink. Needs rsvg-convert. Run it after a change:

    python3 voice/mascot/draw.py
"""

import subprocess
from pathlib import Path

MOODS = ("listening", "heard", "working", "question", "talking", "paused", "sorry")
SCALE, WIDTH, HEIGHT = 0.6, 168, 168  # of one cell, in pixels
INK, HAIR, SHADE, SKIN, BLUE = "#4a2c33", "#ffb0ba", "#f28d9c", "#ffeae4", "#7fa8ee"
CLOSED = {"talking": -1.5, "paused": 0.9}  # Eyes that are shut: smiling or asleep.


def path(d, fill="none", stroke=INK, width=5):
    return f'<path d="{d}" fill="{fill}" stroke="{stroke}" stroke-width="{width}" stroke-linecap="round" stroke-linejoin="round"/>'


def oval(x, y, rx, ry, fill, stroke="none", width=0):
    return f'<ellipse cx="{x}" cy="{y}" rx="{rx}" ry="{ry}" fill="{fill}" stroke="{stroke}" stroke-width="{width}"/>'


def letter(x, y, size, colour, text):
    return f'<text x="{x}" y="{y}" font-family="sans-serif" font-weight="bold" font-size="{size}" fill="{colour}">{text}</text>'


def eyes(mood, blink):
    out = ""
    for x in (-38, 38):
        if mood in CLOSED or blink:
            out += path(f"M{x - 15} 24 q15 {15 * CLOSED.get(mood, 0.6)} 30 0", width=6)
            continue
        look = {"working": (0, 6), "question": (3, -5), "sorry": (0, 5)}.get(mood, (0, 0))
        out += oval(x, 22, 15, 21, INK) + oval(x + look[0], 28 + look[1] * 0.4, 11, 11.5, "#c2566a")
        out += oval(x - 4.5 + look[0], 14.5 + look[1], 5, 5, "#fff") + oval(x + 5, 29, 2.6, 2.6, "#fff")
    return out


def mouth(mood, opened):
    if opened == 2:
        return path("M-13 52 q13 -5 26 0 q-2 22 -13 22 q-11 0 -13 -22z", "#b8434f", width=4) + oval(0, 68, 6, 4, "#f59aa5")
    if opened == 1:
        return path("M-9 54 q9 -4 18 0 q-1 11 -9 11 q-8 0 -9 -11z", "#b8434f", width=4)
    if mood == "question":
        return oval(0, 59, 5, 6, "#b8434f", INK, 4)
    if mood == "working":
        return path("M-8 58 h16")
    if mood == "paused":
        return path("M-6 59 q6 4 12 0", width=4)
    if mood == "sorry":
        return path("M-11 62 q11 -10 22 0")
    return path("M-14 54 q7 9 14 0 q7 9 14 0", width=4.5)


def sign(mood):
    if mood == "question":
        return letter(119, -66, 54, "#286edc", "?")
    if mood == "paused":
        return "".join(letter(94 + 15 * i, -78 - 18 * i, 20 + 7 * i, "#8a8a94", "z") for i in range(3))
    if mood == "heard":
        return "".join(path(f"M{108 + 13 * i} {-34 - 9 * i} q{12 + 4 * i} {22 + 8 * i} 0 {46 + 17 * i}", stroke="#2e8c57") for i in range(2))
    if mood == "working":
        return "".join(oval(100 + 16 * i, -92 - 7 * i, 5 + 1.6 * i, 5 + 1.6 * i, "#ff7a00") for i in range(3))
    if mood == "sorry":
        return path("M106 -52 q-12 18 0 22 q12 -4 0 -22z", "#a9cdf7", "#5b8fd0", 4)
    return ""


def girl(mood, opened=0, blink=False):
    tilt = {"question": 7, "paused": -5, "sorry": -4}.get(mood, 0)
    out = path("M-42 74 q-10 52 -14 72 h112 q-4 -20 -14 -72z", "#fff") + path("M-20 78 l20 18 l20 -18", BLUE)
    out += path("M0 96 l-9 26 l9 8 l9 -8z", BLUE, width=4) + f'<g transform="rotate({tilt} 0 70)">'
    out += path("M-92 0 q-22 60 -8 104 q22 4 34 -18 h132 q12 22 34 18 q14 -44 -8 -104z", SHADE)
    for s in (-1, 1):
        out += path(f"M{s * 88} -28 q{s * 10} -58 {-s * 2} -92 q{-s * 36} 8 {-s * 56} 38z", HAIR)
        out += path(f"M{s * 76} -50 q{s * 4} -26 {-s * 2} -44 q{-s * 18} 8 {-s * 28} 22z", "#fff7f5", width=3)
    out += path("M-86 0 q-4 82 86 84 q90 -2 86 -84 q-2 -76 -86 -78 q-84 2 -86 78z", SKIN)
    out += eyes(mood, blink) + oval(-60, 50, 12, 6.6, "#f58f9b") + oval(60, 50, 12, 6.6, "#f58f9b") + mouth(mood, opened)
    out += path(
        "M-96 24 q-14 -112 96 -114 q110 2 96 114 q-14 -10 -20 -34 q-8 14 -10 24 q-22 -14 -28 -46 q-6 22 -14 32 "
        "q-22 -8 -30 -36 q-8 28 -24 40 q-6 -12 -8 -26 q-10 34 -30 44 q-2 -10 -6 -22 q-6 28 -22 24z", HAIR,
    )  # fmt: skip
    out += path("M40 -76 l22 -12 l2 26z", BLUE, width=4) + path("M40 -76 l-22 -10 l-1 25z", BLUE, width=4) + oval(40, -75, 6, 6, "#fff", INK, 4)
    return out + "</g>" + sign(mood)


def sheet():
    out = f'<svg xmlns="http://www.w3.org/2000/svg" width="{4 * WIDTH}" height="{len(MOODS) * HEIGHT}">'
    for row, mood in enumerate(MOODS):
        for column, picture in enumerate((girl(mood), girl(mood, 1), girl(mood, 2), girl(mood, blink=True))):
            # A nested svg cuts off what does not fit its cell.
            out += f'<svg x="{column * WIDTH}" y="{row * HEIGHT}" width="{WIDTH}" height="{HEIGHT}">'
            out += f'<g transform="translate({WIDTH * 0.43} {HEIGHT - 137 * SCALE}) scale({SCALE})">{picture}</g></svg>'
    return out + "</svg>"


if __name__ == "__main__":
    target = Path(__file__).resolve().parents[1] / "noca_voice" / "mascot.png"
    subprocess.run(["rsvg-convert", "-o", str(target)], input=sheet().encode(), check=True)
