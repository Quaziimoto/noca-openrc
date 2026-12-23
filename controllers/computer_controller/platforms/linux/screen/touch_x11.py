# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The user's hand on an X11 session.

XInput2 raw events name the device they came from, also while a program has
grabbed the keyboard. The agent's own input comes from the server's two XTEST
devices, and only those are passed over.
"""

from __future__ import annotations

import select
import socket
import struct
import threading
from collections.abc import Callable
from dataclasses import dataclass, field

from computer_controller.platforms.linux.screen.touch import Hand

_ALL_MASTERS, _GENERIC = 1, 35
_HIERARCHY, _KEY, _KEY_UP, _BUTTON, _MOTION, _TOUCH = 11, 13, 14, 15, 17, 22
_REPEAT = 1 << 16
_HEAD = struct.Struct("=HIIHHI4x")


@dataclass
class _Source:
    ours: bool
    absolute: frozenset[int] = frozenset()
    last: dict[int, float] = field(default_factory=dict)


def parse_raw(data: bytes) -> tuple[int, int, int, dict[int, float]]:
    """(source device, detail, flags, values by axis) of an XIRawEvent."""
    _, _, detail, source, words, flags = _HEAD.unpack_from(data)
    at = _HEAD.size
    mask = int.from_bytes(data[at : at + 4 * words], "little")
    at += 4 * words
    values = {}
    for axis in range(32 * words):
        if mask >> axis & 1:
            whole, part = struct.unpack_from("=iI", data, at)
            values[axis] = whole + part / 2**32
            at += 8
    return source, detail, flags, values


class X11Watcher:
    def __init__(
        self, hand: Hand, lost: Callable[[str], None], *, name: str | None = None, display=None
    ) -> None:
        self._hand, self._lost, self._name = hand, lost, name
        self._display = display
        self._sources: dict[int, _Source] = {}
        self._wake, self._waker = socket.socketpair()
        self._closed = False
        self._thread: threading.Thread | None = None

    def problem(self) -> str | None:
        return None  # start() fails if the server cannot tell devices apart.

    @property
    def running(self) -> bool:
        return self._thread is not None and self._thread.is_alive()

    def start(self) -> None:
        from Xlib.display import Display
        from Xlib.ext import xinput

        if self._display is None:
            self._display = Display(self._name)
        display = self._display
        if not display.has_extension("XInputExtension"):
            raise RuntimeError("the X server has no XInput extension")
        self._xinput, self._opcode = xinput, display.display.get_extension_major("XInputExtension")
        # Version 2.0 would keep raw events back while a program holds a grab.
        reply = xinput.XIQueryVersion(
            display=display.display, opcode=self._opcode, major_version=2, minor_version=2
        )
        if (reply.major_version, reply.minor_version) < (2, 2):
            raise RuntimeError("the X server's XInput extension is too old")
        if not any(source.ours for source in map(self._source, self._devices())):
            raise RuntimeError("the X server does not name the devices of programs")
        mask = sum(1 << event for event in (_HIERARCHY, _KEY, _KEY_UP, _BUTTON, _MOTION, _TOUCH))
        # Hierarchy changes are only reported for all devices, which is 0.
        display.screen().root.xinput_select_events(
            [(_ALL_MASTERS, mask & ~(1 << _HIERARCHY)), (0, 1 << _HIERARCHY)]
        )
        display.sync()
        self._thread = threading.Thread(target=self._run, name="touch", daemon=True)
        self._thread.start()

    def close(self) -> None:
        self._closed = True
        self._waker.send(b"x")
        if self._thread is not None:
            self._thread.join(2)
        if self._display is not None:
            self._display.close()

    def _devices(self) -> list[int]:
        return [item.deviceid for item in self._display.xinput_query_device(0).devices]

    def _source(self, number: int) -> _Source:
        found = self._sources.get(number)
        if found is None:
            found = _Source(ours=False)
            for item in self._display.xinput_query_device(0).devices:
                if item.deviceid == number:
                    name = item.name.decode() if isinstance(item.name, bytes) else item.name
                    axes = [part for part in item.classes if part.type == 2]
                    found = _Source(
                        ours=name in ("Virtual core XTEST pointer", "Virtual core XTEST keyboard"),
                        absolute=frozenset(part.number for part in axes if part.mode == 1),
                    )
            self._sources[number] = found
        return found

    def _run(self) -> None:
        try:
            while not self._closed:
                if not self._display.pending_events():
                    select.select([self._display.fileno(), self._wake], [], [])
                    if self._closed:
                        return
                for _ in range(self._display.pending_events()):
                    event = self._display.next_event()
                    if event.type == _GENERIC and event.extension == self._opcode:
                        self.handle(event.evtype, event.data)
        except Exception as error:
            if not self._closed:
                self._lost(f"touches can no longer be noticed ({type(error).__name__})")

    def handle(self, kind: int, data) -> None:
        if kind == _HIERARCHY:
            self._sources.clear()
            return
        if kind not in (_KEY, _KEY_UP, _BUTTON, _MOTION, _TOUCH):
            return
        number, detail, flags, values = parse_raw(data)
        source = self._source(number)
        if source.ours:
            return
        if kind in (_KEY, _KEY_UP):
            if not flags & _REPEAT:
                self._hand.key(detail - 8, kind == _KEY, number)
        elif kind in (_BUTTON, _TOUCH):
            self._hand.touched()
        else:
            self._motion(source, values)

    def _motion(self, source: _Source, values: dict[int, float]) -> None:
        if any(axis > 1 for axis in values) and not source.absolute:
            self._hand.touched()  # A wheel that scrolls smoothly.
        moved = [0.0, 0.0]
        for axis in (0, 1):
            if axis in values:
                value = values[axis]
                if axis in source.absolute:
                    before = source.last.get(axis, value)
                    source.last[axis] = value
                    value -= before
                moved[axis] = value
        self._hand.moved(*moved)


__all__ = ["X11Watcher", "parse_raw"]
