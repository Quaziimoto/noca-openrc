# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Notices the user's hand on the mouse, keyboard, touchpad, screen or pen.

Which keys are pressed is compared with the two shortcuts and forgotten: it is
never stored, logged or sent anywhere.
"""

from __future__ import annotations

import os
import select
import socket
import struct
import threading
import time
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path

# Linux input event codes.
_ESC, _BACKSPACE, _R = 1, 14, 19
_MODIFIERS = {
    125: "mod", 126: "mod", 29: "ctrl", 97: "ctrl",
    42: "shift", 54: "shift", 56: "alt", 100: "alt",
}  # fmt: skip
_CHORD = {"mod", "ctrl"}


@dataclass(frozen=True)
class Shortcuts:
    """What the user presses, and how it is written and spoken."""

    stop_key: int = _ESC
    resume_text: str = "Mod+Ctrl+R"
    stop_text: str = "Mod+Ctrl+Escape"

    @classmethod
    def with_backspace(cls) -> Shortcuts:
        return cls(stop_key=_BACKSPACE, stop_text="Mod+Ctrl+Backspace")


class Hand:
    """Turns what the user does into ``pause``, ``resume`` and ``stop``."""

    # A bumped desk moves the mouse a little. That is not taking over.
    DISTANCE, WINDOW = 10.0, 0.5

    def __init__(
        self,
        *,
        pause: Callable[[str], None],
        resume: Callable[[], None],
        stop: Callable[[str], None],
        shortcuts: Shortcuts = Shortcuts(),
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._pause, self._resume, self._stop = pause, resume, stop
        self._shortcuts, self._clock = shortcuts, clock
        self._held: dict[object, str] = {}
        self._resuming = False
        self._moved: list[tuple[float, float, float]] = []

    def key(self, code: int, pressed: bool, device: object = None) -> None:
        """A press or release. Repeats are not passed on."""
        modifier = _MODIFIERS.get(code)
        if not pressed:
            self._held.pop((device, code), None)
            if self._resuming and not self._held:
                # Not sooner, or the agent would type with the user's Mod held.
                self._resuming = False
                self._moved.clear()
                self._resume()
            return
        self._resuming = False
        chord = set(self._held.values()) == _CHORD
        if modifier is not None:
            self._held[device, code] = modifier
        self._pause("the keyboard was touched")
        if chord and code == self._shortcuts.stop_key:
            self._stop("the user stopped it")
        elif chord and code == _R:
            self._resuming = True

    def forget(self, device: object) -> None:
        """The device is gone, and what was held on it is not held any more."""
        for key in [item for item in self._held if item[0] == device]:
            del self._held[key]

    def touched(self) -> None:
        self._pause("the mouse, touchpad or screen was touched")

    def moved(self, x: float, y: float) -> None:
        now = self._clock()
        self._moved = [item for item in self._moved if now - item[0] <= self.WINDOW]
        self._moved.append((now, x, y))
        far_x = sum(item[1] for item in self._moved)
        far_y = sum(item[2] for item in self._moved)
        if far_x * far_x + far_y * far_y >= self.DISTANCE**2:
            self._moved.clear()
            self._pause("the mouse was moved")


_EVENT = struct.Struct("llHHi")
_KEY, _REL, _ABS = 1, 2, 3
_BTN_LEFT, _BTN_TOUCH = 0x110, 0x14A
_TOOLS = range(0x140, 0x150)  # A pen that comes near is not a touch yet.
_WHEELS = {6, 8, 11, 12}


def _bits(path: Path) -> int:
    try:
        words = path.read_text().split()
    except OSError:
        return 0
    value = 0
    for word in words:
        value = value << (8 * struct.calcsize("l")) | int(word, 16)
    return value


@dataclass(frozen=True)
class DeviceKind:
    keyboard: bool = False
    # Moves by position and has no touch key, as the mouse of a virtual machine.
    tablet_mouse: bool = False
    pointer: bool = False
    span: tuple[int, int] = (65535, 65535)

    @property
    def watched(self) -> bool:
        return self.keyboard or self.pointer

    @classmethod
    def of(cls, capabilities: Path) -> DeviceKind:
        """What sysfs, which everybody may read, says about a device."""
        keys, moves, places = (_bits(capabilities / name) for name in ("key", "rel", "abs"))
        mouse = bool(keys >> _BTN_LEFT & 1)
        touch = bool(keys >> _BTN_TOUCH & 1)
        return cls(
            keyboard=bool(keys >> _ESC & 1 and keys >> _R & 1 and keys >> 29 & 1),
            tablet_mouse=mouse and not touch and bool(places & 3) and not moves & 3,
            # Media keys and buttons of any kind are the user's hand as well.
            pointer=bool(keys or moves & 3),
        )


class EvdevWatcher:
    """Reads /dev/input. Wayland compositors do not put a program's virtual
    input there, so everything here is the user, or a remapper working for them.

    ``lost(reason)`` is called when the user's hand could go unnoticed.
    """

    RESCAN, GRACE = 0.5, 2.0  # A new device belongs to root for a moment.

    def __init__(
        self,
        hand: Hand,
        lost: Callable[[str], None],
        *,
        devices: Path = Path("/dev/input"),
        sysfs: Path = Path("/sys/class/input"),
    ) -> None:
        self._hand, self._lost, self._devices, self._sysfs = hand, lost, devices, sysfs
        self._open: dict[str, int] = {}
        self._kinds: dict[str, DeviceKind] = {}
        self._denied: dict[str, float] = {}
        self._last: dict[tuple[str, int], int] = {}
        self._wake, self._waker = socket.socketpair()
        self._closed = False
        self._thread: threading.Thread | None = None

    def problem(self) -> str | None:
        """Why the user's hand could go unnoticed, or None."""
        denied, keyboards = [], 0
        for name, kind in self._present().items():
            if not kind.watched:
                continue
            if name in self._open:
                keyboards += kind.keyboard
            elif os.access(self._devices / name, os.R_OK):
                keyboards += kind.keyboard
            else:
                denied.append(name)
        if denied:
            return (
                "NOCA cannot notice when you touch the mouse or keyboard, because it may not read "
                f"{self._devices} ({len(denied)} devices). Members of the 'input' group may. That group lets "
                "every program you run read every key you press, so NOCA does not change it for you"
            )
        return None if keyboards else "no keyboard was found, so the stop shortcut would not work"

    def _present(self) -> dict[str, DeviceKind]:
        found = {}
        try:
            names = [entry for entry in os.listdir(self._devices) if entry.startswith("event")]
        except OSError:
            return {}
        # The guard's thread comes here as well as the one that reads.
        for name in names:
            kind = self._kinds.get(name)
            if kind is None:
                kind = DeviceKind.of(self._sysfs / name / "device/capabilities")
                # Only a watched device tells when it goes. Another may take the
                # name of an unwatched one unnoticed, so that is asked each time.
                if kind.watched:
                    self._kinds[name] = kind
            found[name] = kind
        for name in set(self._kinds) - set(names):
            self._kinds.pop(name, None)
        return found

    def start(self) -> None:
        self._scan()
        self._thread = threading.Thread(target=self._run, name="touch", daemon=True)
        self._thread.start()

    @property
    def running(self) -> bool:
        return self._thread is not None and self._thread.is_alive()

    def close(self) -> None:
        self._closed = True
        self._waker.send(b"x")
        if self._thread is not None:
            self._thread.join(2)
        for descriptor in self._open.values():
            os.close(descriptor)
        self._wake.close()
        self._waker.close()
        self._open.clear()

    def _scan(self) -> None:
        now = time.monotonic()
        present = self._present()
        for name in set(self._open) - set(present):
            self._drop(name)
        for name in set(self._denied) - set(present):
            del self._denied[name]
        for name, kind in present.items():
            if name in self._open or not kind.watched:
                continue
            try:
                flags = os.O_RDONLY | os.O_NONBLOCK | os.O_CLOEXEC
                self._open[name] = os.open(self._devices / name, flags)
                self._denied.pop(name, None)
            except OSError:
                if now - self._denied.setdefault(name, now) > self.GRACE:
                    self._lost("an input device cannot be read")

    def _drop(self, name: str) -> None:
        os.close(self._open.pop(name))
        self._kinds.pop(name, None)
        self._hand.forget(name)

    def _run(self) -> None:
        try:
            scanned = time.monotonic()
            while not self._closed:
                names = {descriptor: name for name, descriptor in self._open.items()}
                ready, _, _ = select.select([*names, self._wake], [], [], self.RESCAN)
                for descriptor in ready:
                    if descriptor in names:
                        self._read(names[descriptor], descriptor)
                if time.monotonic() - scanned >= self.RESCAN:
                    self._scan()
                    scanned = time.monotonic()
        except Exception as error:
            self._lost(f"touches can no longer be noticed ({type(error).__name__})")

    def _read(self, name: str, descriptor: int) -> None:
        try:
            data = os.read(descriptor, _EVENT.size * 64)
        except BlockingIOError:
            return
        except OSError:
            data = b""
        if not data:
            self._drop(name)  # Unplugged.
            return
        kind = self._kinds.get(name, DeviceKind())
        for at in range(0, len(data) - _EVENT.size + 1, _EVENT.size):
            _, _, event, code, value = _EVENT.unpack_from(data, at)
            self.handle(name, kind, event, code, value)

    def handle(self, name: str, kind: DeviceKind, event: int, code: int, value: int) -> None:
        if event == _KEY and value in (0, 1):
            if code < 0x100 or code >= 0x160:
                self._hand.key(code, bool(value), name)
            elif value and (code not in _TOOLS or code == _BTN_TOUCH):
                self._hand.touched()
        elif event == _REL and code in (0, 1):
            self._hand.moved(*((value, 0) if code == 0 else (0, value)))
        elif event == _REL and code in _WHEELS and value:
            self._hand.touched()
        elif event == _ABS and code in (0, 1) and kind.tablet_mouse:
            before = self._last.get((name, code), value)
            self._last[name, code] = value
            pixels = (value - before) * 1920 / kind.span[code]
            self._hand.moved(*((pixels, 0) if code == 0 else (0, pixels)))


__all__ = ["DeviceKind", "EvdevWatcher", "Hand", "Shortcuts"]
