# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Tries one backend on a real compositor without a visible window.

Runs inside the container of run.sh. The user's hand is imitated with input
events in pipes, since a container has no input devices.
"""

import faulthandler
import io
import os
import struct
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

from PIL import Image

from computer_controller.contracts.scalars import MouseButton
from computer_controller.platforms.linux.screen import backends, control, touch
from computer_controller.platforms.linux.screen.control_client import ControlError, control_path
from computer_controller.platforms.linux.x11 import X11Unavailable
from computer_controller.services import input_controller

faulthandler.dump_traceback_later(55, exit=True)
NAME = sys.argv[1]
results: list[tuple[str, bool, str]] = []


def note(what: str, good: bool, detail="") -> None:
    results.append((what, good, str(detail)))
    print(f"{'ok  ' if good else 'FAIL'} {what}  {detail}", flush=True)


def attempt(what: str, call):
    try:
        good, detail = call()
    except Exception as error:
        good, detail = False, f"{type(error).__name__}: {getattr(error, 'reason', error)}"
    note(what, good, detail)


def wait(condition, seconds=4.0) -> bool:
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if condition():
            return True
        time.sleep(0.05)
    return False


class FakeHand:
    """A keyboard and a mouse in /dev/input as far as the watcher can tell."""

    def __init__(self) -> None:
        self.root = Path(tempfile.mkdtemp())
        self.pipes = {}
        keys = (1 << 1 | 1 << 19 | 1 << 29, 0, 0)
        for name, key, rel in (("event0", keys[0], 0), ("event1", 1 << 0x110, 3)):
            capabilities = self.root / "sys" / name / "device/capabilities"
            capabilities.mkdir(parents=True)
            words = []
            while key:
                words.insert(0, f"{key & (1 << 64) - 1:x}")
                key >>= 64
            (capabilities / "key").write_text(" ".join(words))
            (capabilities / "rel").write_text(f"{rel:x}")
            (capabilities / "abs").write_text("0")
            (self.root / "dev").mkdir(exist_ok=True)
            os.mkfifo(self.root / "dev" / name)
            self.pipes[name] = os.open(self.root / "dev" / name, os.O_RDWR)

    def watch(self, hand, lost):
        return touch.EvdevWatcher(hand, lost, devices=self.root / "dev", sysfs=self.root / "sys")

    def event(self, name: str, kind: int, code: int, value: int) -> None:
        os.write(self.pipes[name], struct.pack("llHHi", 0, 0, kind, code, value))

    def tap(self, *codes: int) -> None:
        for code in codes:
            self.event("event0", 1, code, 1)
        for code in reversed(codes):
            self.event("event0", 1, code, 0)

    def mouse(self, x: int) -> None:
        self.event("event1", 2, 0, x)


class OuterHand:
    """The session runs in Xephyr, so input to the X server around it reaches it
    through Xephyr's own mouse and keyboard, as from hardware."""

    def __init__(self) -> None:
        from Xlib import X, display
        from Xlib.ext import xtest

        self._x, self._xtest = X, xtest
        self._display = display.Display(os.environ["OUTER_DISPLAY"])
        self._at = 640
        self._go()

    def _go(self) -> None:
        self._xtest.fake_input(self._display, self._x.MotionNotify, x=self._at, y=300)
        self._display.sync()

    def mouse(self, x: int) -> None:
        self._at += x if x > 5 else 0
        self._go()

    def tap(self, *codes: int) -> None:
        for event, order in ((self._x.KeyPress, codes), (self._x.KeyRelease, codes[::-1])):
            for code in order:
                self._xtest.fake_input(self._display, event, code + 8)
                self._display.sync()
                time.sleep(0.03)


hand = OuterHand() if NAME == "x11" else FakeHand()
env = dict(os.environ)


def build(allowed):
    parts = backends.build(NAME, env, allowed)
    if NAME != "x11":
        parts.watch = hand.watch
    return parts


guard = control.Guard(build, NAME)
server = control.Server(guard, control_path(env))
threading.Thread(target=server.serve, daemon=True).start()
native = backends.visual_native(NAME, env)
agent = input_controller._ControlBackend()
client = agent._client


def deadline() -> int:
    return time.monotonic_ns() + 5_000_000_000


def capture(**more):
    shot = native.capture(absolute_deadline_monotonic_ns=deadline(), media_type="image/png", **more)
    return shot, Image.open(io.BytesIO(shot.image_bytes)).convert("RGB")


def roots():
    return native.enumerate_roots(absolute_deadline_monotonic_ns=deadline(), include_transient=True, pid=None)


def windows():
    return [root for root in roots() if root.kind.value == "window"]


def refused(call):
    try:
        call()
    except (X11Unavailable, ControlError) as error:
        return getattr(error, "reason", str(error))
    return None


note("off at the start", client.state() == "off", client.ask("status")["reason"])
note("off: nothing is seen", refused(capture) == "remote_input_off")
note("off: nothing is moved", agent.move(5, 5) == input_controller._SubmissionState.NOT_SUBMITTED)

typed = Path(tempfile.mkdtemp()) / "typed"
terminal = ["xterm", "-u8", "-e"] if NAME == "x11" else ["foot"]
programs = [subprocess.Popen([*terminal, "sh", "-c", f"cat > {typed}"], stderr=subprocess.DEVNULL)]
time.sleep(1.5)
note("start", (client.start(), client.state())[1] == "active", client.state())


def monitors():
    shot, image = capture()
    found = [root for root in roots() if root.kind.value == "display"]
    return len(found) == (1 if NAME in ("niri", "x11") else 2) and image.size == (shot.bounds.width, shot.bounds.height), [
        (root.surface_identity, root.bounds.width, root.bounds.height) for root in found
    ] + [image.size]


attempt("two monitors in one picture", monitors)


def frame():
    _, image = capture(display_id=next(r for r in roots() if r.kind.value == "display").surface_identity.split(":")[2])
    points = [image.getpixel(at) for at in ((image.width // 2, 1), (1, image.height // 2), (image.width - 2, image.height // 2), (image.width // 2, image.height - 2))]
    return all(r > 200 and 80 < g < 150 and b < 60 for r, g, b in points), points


attempt("orange frame on all four sides", frame)


def listed():
    wait(lambda: bool(windows()))
    found = windows()
    return len(found) == 1 and found[0].focused, [(w.app_name, w.title, w.pid, w.bounds, w.visible) for w in found]


attempt("window list and focus", listed)


def pointer():
    agent.move(300, 200)
    time.sleep(0.2)
    first = refused(lambda: native.cursor_position(deadline()))
    if first:
        # niri does not tell, and Sway forgets the pointer after each picture.
        # Unknown is honest, wrong is not.
        return NAME in ("sway", "niri") and first == "pointer_position_unknown", first
    at = native.cursor_position(deadline())
    agent.move(900, 300)
    time.sleep(0.2)
    second = native.cursor_position(deadline())
    return at == (300, 200) and second == (900, 300), (at, second)


attempt("pointer goes where it should", pointer)


def focus_window() -> bool:
    """Click the window, as an agent would. Focus may follow the pointer."""
    spots = [w.bounds for w in windows() if w.bounds is not None]
    spots = spots or [r.bounds for r in roots() if r.kind.value == "display"]
    for spot in spots:
        agent.move(spot.x + spot.width // 2, spot.y + spot.height // 2)
        agent.button_down(MouseButton.LEFT)
        agent.button_up(MouseButton.LEFT)
        if wait(lambda: any(w.focused for w in windows()), 1):
            return True
    return False


attempt("a click gives focus", lambda: (focus_window(), ""))


def typing():
    if NAME == "kde":  # Its text goes another way, which whole.py tests.
        for key in ("h", "i", "enter"):
            agent.key_down(key)
            agent.key_up(key)
        wait(lambda: typed.exists() and typed.read_text())
        honest = agent.supports("type", text="Hello {ok}!") and not agent.supports("type", text="я")
        return typed.read_text() == "hi\n" and honest, repr(typed.read_text())
    text = "Hello, World! 42 {ok} é ß 😀 я"
    for character in text:
        key = input_controller._LinuxXTestBackend._text_key(character)
        shift = character in input_controller._LinuxXTestBackend._SHIFTED_TEXT_KEYS or character.isascii() and character.isupper()
        if shift:
            agent.key_down("shift")
        agent.key_down(key)
        agent.key_up(key)
        if shift:
            agent.key_up("shift")
    agent.key_down("enter")
    agent.key_up("enter")
    wait(lambda: typed.exists() and typed.read_text().endswith("\n"))
    got = typed.read_text().rstrip("\n")
    return got == text, repr(got)


attempt("typing, with characters outside the layout", typing)


def click():
    where = next((w for w in windows() if w.bounds is not None), None)
    x, y = (200, 200) if where is None else (where.bounds.x + where.bounds.width // 2, where.bounds.y + where.bounds.height // 2)
    agent.move(x, y)
    good = [agent.button_down(MouseButton.LEFT), agent.button_up(MouseButton.LEFT), agent.scroll(2, horizontal=False)]
    return all(item == input_controller._SubmissionState.SUBMITTED for item in good), good[0].name


attempt("click and scroll are accepted", click)

if True:
    agent.key_down("shift")
    agent.button_down(MouseButton.LEFT)
    hand.mouse(3)
    time.sleep(0.2)
    note("a small bump does not pause", client.state() == "active")
    start = time.monotonic()
    hand.mouse(30)
    paused = wait(lambda: guard.gate.state == "paused")
    note("the mouse pauses", paused, f"{(time.monotonic() - start) * 1000:.0f} ms, {guard.gate.reason}")
    note("a pause lets go of everything", not guard.parts.owned._held)
    note("paused: no input", agent.key_down("a") == input_controller._SubmissionState.NOT_SUBMITTED)
    note("paused: a release is fine", agent.key_up("shift") == input_controller._SubmissionState.SUBMITTED)
    note("paused: start is refused", bool(refused(client.start)), refused(client.start))
    attempt("paused: the frame is gray", lambda: ((c := capture()[1].getpixel((300, 1))) == (140, 140, 140), c))
    hand.tap(125, 29, 19)
    note("Mod+Ctrl+R goes on", wait(lambda: client.state() == "active"))
    hand.tap(30)
    note("a key pauses", wait(lambda: client.state() == "paused"))
    hand.tap(125, 29, 14 if NAME == "kde" else 1)
    note(f"{guard.parts.shortcuts.stop_text} stops", wait(lambda: client.state() == "off"), guard.gate.reason)
    note("after a stop nothing is seen", refused(capture) == "remote_input_off")

if NAME == "x11":
    from Xlib import X, display

    client.start()
    other = display.Display()
    grabbed = other.screen().root.grab_keyboard(True, X.GrabModeAsync, X.GrabModeAsync, X.CurrentTime)
    other.sync()
    agent.key_down("a")
    agent.key_up("a")
    time.sleep(0.3)
    note("a grab: the agent's own keys do not pause", grabbed == 0 and client.state() == "active", grabbed)
    hand.tap(30)
    note("a grab: the user's key still pauses", wait(lambda: client.state() == "paused"))
    other.ungrab_keyboard(X.CurrentTime)
    other.close()
    client.stop()

client.start()
lock_kde = ["gdbus", "call", "--session", "-d", "org.freedesktop.ScreenSaver", "-o", "/ScreenSaver", "-m", "org.freedesktop.ScreenSaver.Lock"]
locker = {"x11": ["i3lock", "-n"], "kde": lock_kde}.get(NAME, ["swaylock"])
subprocess.Popen(locker, stderr=subprocess.DEVNULL)
begin = time.monotonic()
note("locking stops it", wait(lambda: client.state() == "off", 5), f"{time.monotonic() - begin:.2f} s, {guard.gate.reason}")
time.sleep(0.5)
note("locked: start is refused", bool(refused(client.start)), refused(client.start))
hand_lock = guard.parts.lock
guard.parts.lock = type("Unknown", (), {"obstacle": lambda self: None})()
if NAME in ("sway", "wlroots"):  # Elsewhere the frame stays, or the desktop says it itself.
    try:
        client.start()
        time.sleep(2.5)
        note("unknown locker: noticed by the frame", client.state() == "off", guard.gate.reason)
    except ControlError as error:
        note("unknown locker: noticed by the frame", True, error)
guard.close()
bad = [name for name, good, _ in results if not good]
print(f"== {NAME}: {len(results) - len(bad)} of {len(results)}; not: {bad}")
sys.stdout.flush()
os._exit(bool(bad))
