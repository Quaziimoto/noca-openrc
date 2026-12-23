# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Which keys type a character in the user's own keyboard layout.

Some desktops only let a program use the user's keys and not bring its own. Then
a character that is on no key cannot be typed, and NOCA must know that before.
"""

from __future__ import annotations

import os
import re
from collections.abc import Callable, Mapping

from computer_controller.platforms.linux.wayland_client import WaylandConnection, WaylandError

SHIFT, ALTGR = "shift", "altgr"
# How each level of a key is reached, for the key types that this is true of.
_LEVELS = ((), (SHIFT,), (ALTGR,), (SHIFT, ALTGR))
_PLAIN_TYPES = re.compile(r"(TWO_LEVEL|ALPHABETIC|ONE_LEVEL|(EIGHT|FOUR)_LEVEL\w*)$")
# Older names of characters outside Latin-1 have the bytes of these alphabets.
_ALPHABETS = {
    0x01: "iso8859-2", 0x02: "iso8859-3", 0x03: "iso8859-4", 0x06: "koi8-r",
    0x07: "iso8859-7", 0x0C: "iso8859-8", 0x13: "iso8859-15",
}  # fmt: skip
_PUNCTUATION = {
    0xAA9: "\u2014", 0xAAA: "\u2013", 0xAAE: "\u2026", 0xAD0: "\u2018", 0xAD1: "\u2019",
    0xAD2: "\u201c", 0xAD3: "\u201d", 0xAFD: "\u201a", 0xAFE: "\u201e", 0xAC9: "\u2122",
}  # fmt: skip
_CODE = re.compile(r"<([^>]+)>\s*=\s*(\d+)\s*;")
_KEY = re.compile(r"\bkey\s*<([^>]+)>\s*\{(.*?)\}\s*;", re.S)
_GROUP = re.compile(r"(?:symbols\[(?:Group)?(\d+)\]\s*=\s*)?\[([^\]]*)\]")
_TYPE = re.compile(r'type(?:\[(?:Group)?(\d+)\])?\s*=\s*"([^"]*)"')


def character(symbol: str, number: Callable[[str], int]) -> str | None:
    """The character of one key symbol, or None for a key such as Escape."""
    if re.fullmatch(r"U[0-9A-Fa-f]{4,6}", symbol):
        return chr(int(symbol[1:], 16))
    value = int(symbol, 16) if symbol.startswith("0x") else number(symbol)
    if 0x20 <= value <= 0x7E or 0xA0 <= value <= 0xFF:
        return chr(value)
    if 0x01000100 <= value <= 0x0110FFFF:
        return chr(value - 0x01000000)
    if value == 0x20AC:
        return "\u20ac"
    if value in _PUNCTUATION:
        return _PUNCTUATION[value]
    alphabet = _ALPHABETS.get(value >> 8)
    if alphabet and value & 0xFF >= 0xA0:
        found = bytes([value & 0xFF]).decode(alphabet, "ignore")
        return found or None
    return None


def read_layout(
    keymap: str, number: Callable[[str], int], group: int = 0
) -> dict[str, tuple[int, tuple[str, ...]]]:
    """character -> (event code, modifiers to hold), from a compiled XKB keymap."""
    codes = {name: int(code) - 8 for name, code in _CODE.findall(keymap)}
    found: dict[str, tuple[int, tuple[str, ...]]] = {}
    for name, body in _KEY.findall(keymap):
        if name.startswith("KP") or name not in codes:
            continue
        groups = [(int(which) if which else place) for place, (which, _) in enumerate(_GROUP.findall(body), 1)]
        lists = dict(zip(groups, (symbols for _, symbols in _GROUP.findall(body)), strict=True))
        if not lists:
            continue
        # A key with fewer layouts than the others uses its own again.
        chosen = group % len(lists) + 1
        types = {int(which or 0): kind for which, kind in _TYPE.findall(body)}
        kind = types.get(chosen, types.get(0, "TWO_LEVEL"))
        levels = _LEVELS if _PLAIN_TYPES.match(kind) else _LEVELS[:1]
        for hold, symbol in zip(levels, lists.get(chosen, "").split(","), strict=False):
            typed = character(symbol.strip(), number)
            if typed is not None:
                now = found.get(typed)
                if now is None or len(hold) < len(now[1]):
                    found[typed] = codes[name], hold
    return found


def session_keymap(env: Mapping[str, str], path: str) -> str | None:
    """The keymap that the compositor gives to programs, or None without a keyboard."""
    connection = WaylandConnection(path)
    kept: list[int] = []
    try:
        connection.keep_descriptors(kept)
        capable, sizes = [], []
        seat = connection.bind("wl_seat", 1, lambda opcode, fields: opcode == 0 and capable.append(fields.uint()))
        connection.roundtrip()
        if not capable or not capable[-1] & 2:
            return None
        keyboard = connection.new_id(
            lambda opcode, fields: opcode == 0 and sizes.append((fields.uint(), fields.uint()))
        )
        connection.request(seat, 1, keyboard)
        connection.roundtrip()
        if not sizes or not kept or sizes[0][0] != 1:
            return None
        return os.pread(kept[0], sizes[0][1], 0).rstrip(b"\0").decode("utf-8", "replace")
    except OSError as error:
        raise WaylandError("the keyboard layout cannot be read") from error
    finally:
        for descriptor in kept:
            os.close(descriptor)
        connection.close()


__all__ = ["ALTGR", "SHIFT", "character", "read_layout", "session_keymap"]
