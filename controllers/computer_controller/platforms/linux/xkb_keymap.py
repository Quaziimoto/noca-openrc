# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""A US keymap with spare keys for characters it lacks.

The text uses includes: driftwm compiles it and hands programs the full keymap.
"""

from __future__ import annotations

from collections import OrderedDict

# Linux input event codes, on a US keyboard.
_KEYS = {
    "escape": 1, "backspace": 14, "tab": 15, "enter": 28, "control": 29,
    "shift": 42, "alt": 56, "space": 57, "capslock": 58, "numlock": 69,
    "home": 102, "up": 103, "pageup": 104, "left": 105, "right": 106,
    "end": 107, "down": 108, "pagedown": 109, "insert": 110, "delete": 111,
    "super": 125,
    **{key: code for code, key in enumerate("1234567890-=", 2)},
    **{key: code for code, key in enumerate("qwertyuiop[]", 16)},
    **{key: code for code, key in enumerate("asdfghjkl;'`", 30)},
    **{key: code for code, key in enumerate("\\zxcvbnm,./", 43)},
    **{f"f{number}": 58 + number for number in range(1, 11)},
    "f11": 87, "f12": 88,
}  # fmt: skip
_ALIASES = {
    "esc": "escape", "return": "enter", "ctrl": "control", "del": "delete",
    "command": "super", "cmd": "super", "meta": "super", "win": "super", " ": "space",
}  # fmt: skip
# F13 to F24, which nothing else here can press.
_SPARE = {183 + index: f"FK{13 + index}" for index in range(12)}


class UsKeymap:
    def __init__(self) -> None:
        # character -> event code, least recently used first
        self._bound: OrderedDict[str, int] = OrderedDict()
        self.text = self._source()

    @staticmethod
    def keycode(key: str) -> int | None:
        """The event code of a named key or an unshifted US character."""
        name = key.lower() if len(key) > 1 else key
        return _KEYS.get(_ALIASES.get(name, name))

    @staticmethod
    def can_bind(character: str) -> bool:
        return (
            len(character) == 1
            and character.isprintable()
            and not 0xD800 <= ord(character) <= 0xDFFF
        )

    def bound(self, character: str) -> int | None:
        return self._bound.get(character)

    def bind(self, character: str) -> tuple[int, bool]:
        """A key that types ``character``, and whether ``text`` changed for it."""
        if character in self._bound:
            self._bound.move_to_end(character)
            return self._bound[character], False
        if len(self._bound) < len(_SPARE):
            code = next(item for item in _SPARE if item not in self._bound.values())
        else:
            code = self._bound.popitem(last=False)[1]
        self._bound[character] = code
        self.text = self._source()
        return code, True

    def _source(self) -> bytes:
        # One level only, so a held Shift cannot change the character.
        spare = "".join(
            f"override key <{_SPARE[code]}> "
            f'{{ type[Group1]="ONE_LEVEL", symbols[Group1]=[ U{ord(character):04X} ] }};\n'
            for character, code in self._bound.items()
        )
        return (
            'xkb_keymap {\nxkb_keycodes { include "evdev+aliases(qwerty)" };\n'
            'xkb_types { include "complete" };\nxkb_compat { include "complete" };\n'
            'xkb_symbols { include "pc+us+inet(evdev)"\n' + spare + "};\n};\n"
        ).encode()


__all__ = ["UsKeymap"]
