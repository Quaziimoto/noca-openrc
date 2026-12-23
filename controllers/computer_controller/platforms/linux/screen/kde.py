# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""KDE Plasma on Wayland: the desktop portal for pictures and input, and a small
KWin script for the windows and the pointer."""

from __future__ import annotations

import json
import os
import secrets
import tempfile
import threading
import uuid
from collections.abc import Mapping
from pathlib import Path

from PIL import Image

from computer_controller.platforms.linux.screen.native import PlacedWindow, ScreenError
from computer_controller.platforms.linux.screen.portal import (
    Pictures,
    PortalSession,
    Stream,
    token_file,
)
from computer_controller.platforms.linux.screen.wayland import ScreenLayout, WaylandScreen
from computer_controller.platforms.linux.screen.windows import place

_KWIN = "org.kde.KWin"
_NAME = "org.noca.Screen"
# KWin runs this once for each question and sends the answer over D-Bus.
_SCRIPT = """
// Panels and NOCA's own frame count as normal windows too, but nobody can move them.
const found = workspace.stackingOrder.filter(
  w => (w.normalWindow || w.dialog) && (w.moveable || w.resizeable || w.fullScreen)
).map(w => ({
  id: String(w.internalId), title: String(w.caption), app: String(w.resourceClass), pid: w.pid,
  x: w.clientGeometry.x, y: w.clientGeometry.y, width: w.clientGeometry.width, height: w.clientGeometry.height,
  shown: !w.minimized && (w.onAllDesktops || w.desktops.some(d => d.id === workspace.currentDesktop.id)),
  focused: w === workspace.activeWindow,
}));
callDBus("@BUS@", "/", "org.noca.Screen", "Answer", "@SECRET@", JSON.stringify(
  {windows: found, pointer: [workspace.cursorPos.x, workspace.cursorPos.y]}));
"""


class KWin:
    """Asks KWin for its windows. Not thread-safe: its owner holds a lock."""

    lasting_ids = True

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen | None = None) -> None:
        self._runtime = env["XDG_RUNTIME_DIR"]
        self._bus = None

    def close(self) -> None:
        bus, self._bus = self._bus, None
        if bus is not None:
            bus.close()

    def _call(self, path: str, interface: str, method: str, signature: str | None = None, body=()):
        from jeepney import DBusAddress, new_method_call
        from jeepney.wrappers import unwrap_msg

        message = new_method_call(DBusAddress(path, _KWIN, interface), method, signature, body)
        return unwrap_msg(self._bus.send_and_get_reply(message, timeout=3))

    def ask(self) -> dict:
        from jeepney import MatchRule
        from jeepney.io.blocking import open_dbus_connection

        try:
            if self._bus is None:
                self._bus = open_dbus_connection("SESSION")
            name, secret = "noca-" + secrets.token_hex(8), secrets.token_hex(16)
            text = _SCRIPT.replace("@BUS@", self._bus.unique_name).replace("@SECRET@", secret)
            with tempfile.NamedTemporaryFile("w", suffix=".js", dir=self._runtime) as script:
                script.writelines([text])
                script.flush()
                scripting = "org.kde.kwin.Scripting"
                number = self._call("/Scripting", scripting, "loadScript", "ss", (script.name, name))[0]
                try:
                    rule = MatchRule(type="method_call", interface=_NAME, member="Answer")
                    with self._bus.filter(rule) as answers:
                        self._call(f"/Scripting/Script{number}", "org.kde.kwin.Script", "run")
                        while True:
                            given, content = self._bus.recv_until_filtered(answers, timeout=3).body
                            if given == secret:
                                return json.loads(content)
                finally:
                    self._call("/Scripting", scripting, "unloadScript", "s", (name,))
        except (OSError, KeyError, RuntimeError, ValueError) as error:
            self.close()
            raise ScreenError("KWin does not tell its windows") from error

    def windows(self, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        return kwin_windows(self.ask()["windows"], layout)

    def pointer(self) -> tuple[float, float]:
        x, y = self.ask()["pointer"]
        return float(x), float(y)


def kwin_windows(windows: list, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
    found = []
    for item in windows:
        bounds = place(layout, item["x"], item["y"], item["width"], item["height"])
        found.append(
            PlacedWindow(
                window_id=uuid.UUID(item["id"]).int >> 80,
                title=item["title"] or None,
                app_id=item["app"] or None,
                pid=item["pid"] if item["pid"] > 0 else None,
                bounds=bounds,
                visible=bool(item["shown"] and bounds),
                focused=bool(item["focused"]),
            )
        )
    return tuple(found)


class KdeDesktop:
    """The portal session of noca-control. It exists only while control is on."""

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen) -> None:
        self._env, self.screen = env, screen
        self._lock = threading.RLock()
        self._session: PortalSession | None = None
        self._pictures: dict[Stream, Pictures] = {}
        self._folder = Path(env["XDG_RUNTIME_DIR"]) / "noca-control"

    def open(self) -> float:
        """Start seeing and acting. Returns how long the user's desktop took to allow it."""
        with self._lock:
            if self._session is not None:
                return 0.0
            session = PortalSession(token_file(self._env))
            try:
                self._session = session
                places = {(item.x, item.y): item for item in self.screen.layout().outputs}
                for stream in session.streams:
                    if (output := places.get((stream.x, stream.y))) is None:
                        raise ScreenError("the monitors changed")
                    self._pictures[stream] = Pictures(
                        session, stream, output.pixel_width, output.pixel_height
                    )
                for pictures in self._pictures.values():
                    pictures.latest()
                if problem := self.problem():
                    raise ScreenError(problem)
            except Exception:
                self.close()
                raise
            return session.asked

    def close(self) -> None:
        with self._lock:
            pictures, self._pictures = self._pictures, {}
            session, self._session = self._session, None
            for item in pictures.values():
                item.close()
            if session is not None:
                session.close()

    def problem(self) -> str | None:
        with self._lock:
            if self._session is None or not self._session.alive():
                return "your desktop ended the sharing"
            if not all(item.running for item in self._pictures.values()):
                return "the desktop sends no more pictures"
            places = {(item.x, item.y) for item in self.screen.layout().outputs}
            if not {(stream.x, stream.y) for stream in self._pictures} <= places:
                return "the monitors changed"
            return None

    def notify(self, method: str, signature: str, *values) -> bool:
        with self._lock:
            if self._session is None:
                return False
            self._session.notify(method, signature, *values)
            return True

    def layout(self) -> ScreenLayout:
        with self._lock:
            return self.screen.layout()

    def stream_at(self, x: float, y: float) -> tuple[Stream, float, float] | None:
        """The shared monitor at a layout point, and the point on it."""
        for stream in self._pictures:
            if stream.x <= x < stream.x + stream.width and stream.y <= y < stream.y + stream.height:
                return stream, x - stream.x, y - stream.y
        return None

    def save_picture(self, name: str) -> list:
        """[file, width, height] of a monitor's picture, for the reader to delete."""
        with self._lock:
            output = next((item for item in self.screen.layout().outputs if item.name == name), None)
            found = [item for stream, item in self._pictures.items() if output and (stream.x, stream.y) == (output.x, output.y)]
            if not found:
                raise ScreenError("you did not share this monitor")
            (width, height), pixels = found[0].size, found[0].latest()
        for old in self._folder.glob("picture-*"):
            old.unlink(missing_ok=True)  # Left by a reader that ended early.
        descriptor, path = tempfile.mkstemp(prefix="picture-", dir=self._folder)
        with open(descriptor, "wb") as stream:
            stream.writelines([pixels])
        return [path, width, height]


def read_saved(path: str, width: int, height: int) -> Image.Image:
    try:
        with open(path, "rb") as stream:
            return Image.frombytes("RGB", (width, height), stream.read(), "raw", "BGRX")
    except (OSError, ValueError) as error:
        raise ScreenError("the picture of the monitor was lost") from error
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass


def layout_number() -> int:
    """Which of the user's keyboard layouts is in use. The first, if KDE does not say."""
    from jeepney import DBusAddress, new_method_call
    from jeepney.io.blocking import open_dbus_connection
    from jeepney.wrappers import unwrap_msg

    address = DBusAddress("/Layouts", "org.kde.keyboard", "org.kde.KeyboardLayouts")
    try:
        with open_dbus_connection("SESSION") as bus:
            return int(unwrap_msg(bus.send_and_get_reply(new_method_call(address, "getLayout"), timeout=1))[0])
    except (OSError, KeyError, RuntimeError, ValueError):
        return 0


__all__ = ["KWin", "KdeDesktop", "layout_number", "kwin_windows", "read_saved"]
