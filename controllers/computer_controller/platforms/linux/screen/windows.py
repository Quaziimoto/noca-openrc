# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The window list, focus and pointer of each compositor.

A place that a compositor does not tell is None. It is never guessed.
"""

from __future__ import annotations

import json
import os
import socket
import struct
import time
from collections.abc import Mapping
from dataclasses import dataclass, field

from computer_controller.platforms.linux.screen.native import PlacedWindow, ScreenError
from computer_controller.platforms.linux.screen.wayland import ScreenLayout, WaylandScreen
from computer_controller.platforms.linux.wayland_client import Fields, WaylandConnection
from computer_controller.platforms.linux.x11 import NativeRect

_LIMIT = 1 << 26


def place(layout: ScreenLayout, x: float, y: float, width: float, height: float) -> NativeRect | None:
    """A box in the output layout, cut to the monitor that shows most of it."""
    shown = []
    for output in layout.outputs:
        left, top = max(x, output.x), max(y, output.y)
        right = min(x + width, output.x + output.logical_width)
        bottom = min(y + height, output.y + output.logical_height)
        if right > left and bottom > top:
            x1, y1 = (round((v - o) * layout.scale) for v, o in ((left, layout.left), (top, layout.top)))
            x2, y2 = (round((v - o) * layout.scale) for v, o in ((right, layout.left), (bottom, layout.top)))
            if x2 > x1 and y2 > y1:
                shown.append(NativeRect(x1, y1, x2 - x1, y2 - y1))
    return max(shown, key=lambda item: item.width * item.height, default=None)


def _connect(path: str | None, name: str) -> socket.socket:
    if not path:
        raise ScreenError(f"{name} did not say where its socket is")
    connection = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM | socket.SOCK_CLOEXEC)
    try:
        connection.settimeout(3.0)
        connection.connect(path)
    except OSError as error:
        connection.close()
        raise ScreenError(f"cannot connect to {name}") from error
    return connection


def _receive(connection: socket.socket, size: int) -> bytes:
    data = b""
    while len(data) < size:
        part = connection.recv(min(size - len(data), 1 << 20))
        if not part:
            raise ScreenError("the compositor closed the connection")
        data += part
    return data


# Sway


class SwayWindows:
    lasting_ids = True
    _OUTPUTS, _TREE, _MAGIC = 3, 4, b"i3-ipc"

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen) -> None:
        self._path = env.get("SWAYSOCK", "").strip()

    def _ask(self, kind: int):
        try:
            with _connect(self._path, "Sway") as connection:
                connection.sendall(self._MAGIC + struct.pack("=II", 0, kind))
                head = _receive(connection, 14)
                size, _ = struct.unpack("=II", head[6:])
                if head[:6] != self._MAGIC or size > _LIMIT:
                    raise ScreenError("Sway sent an unexpected reply")
                return json.loads(_receive(connection, size))
        except (OSError, ValueError) as error:
            raise ScreenError("Sway did not answer") from error

    def windows(self, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        return sway_windows(self._ask(self._TREE), layout)


def sway_windows(tree: dict, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
    found: list[tuple[int, PlacedWindow]] = []

    def visit(node: dict, level: int) -> None:
        if node.get("type") == "output" and node.get("name") == "__i3":
            return  # The scratchpad, which no monitor shows.
        level = max(level, 2 if node.get("fullscreen_mode") else 0)
        for child in node.get("nodes") or []:
            visit(child, level)
        for child in node.get("floating_nodes") or []:
            visit(child, max(level, 1))
        if node.get("type") not in ("con", "floating_con") or node.get("pid") is None:
            return
        rect, inner = node["rect"], node.get("window_rect") or {}
        bounds = place(
            layout,
            rect["x"] + inner.get("x", 0),
            rect["y"] + inner.get("y", 0),
            inner.get("width") or rect["width"],
            inner.get("height") or rect["height"],
        )
        visible = bool(node.get("visible")) and bounds is not None
        names = node.get("window_properties") or {}
        window = PlacedWindow(
            window_id=int(node["id"]),
            title=node.get("name") or None,
            app_id=node.get("app_id") or names.get("class") or None,
            pid=node["pid"] or None,
            bounds=bounds or NativeRect(0, 0, 1, 1),
            visible=visible,
            focused=bool(node.get("focused")),
        )
        found.append((level, window))

    visit(tree, 0)
    # Focus comes last among windows of one level, because it was raised.
    found.sort(key=lambda item: (item[0], item[1].focused))
    return tuple(window for _, window in found)


# Hyprland


def hyprland_request(env: Mapping[str, str], command: str):
    signature, runtime = env.get("HYPRLAND_INSTANCE_SIGNATURE", ""), env.get("XDG_RUNTIME_DIR", "")
    if not signature or not runtime or os.path.basename(signature) != signature:
        raise ScreenError("Hyprland did not say where its socket is")
    path = os.path.join(runtime, "hypr", signature, ".socket.sock")
    try:
        with _connect(path, "Hyprland") as connection:
            connection.sendall(f"j/{command}".encode())
            data = b""
            while part := connection.recv(1 << 20):
                data += part
                if len(data) > _LIMIT:
                    raise ScreenError("Hyprland sent an unexpected reply")
        return json.loads(data)
    except (OSError, ValueError) as error:
        raise ScreenError("Hyprland did not answer") from error


class HyprlandWindows:
    lasting_ids = False  # An address can be used again.

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen) -> None:
        self._env = env

    def windows(self, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        clients, monitors, active = (
            hyprland_request(self._env, name) for name in ("clients", "monitors", "activewindow")
        )
        return hyprland_windows(clients, monitors, active, layout)

    def pointer(self) -> tuple[float, float]:
        point = hyprland_request(self._env, "cursorpos")
        return float(point["x"]), float(point["y"])


def hyprland_windows(
    clients: list, monitors: list, active: dict, layout: ScreenLayout
) -> tuple[PlacedWindow, ...]:
    shown = {
        monitor[name]["id"]
        for monitor in monitors
        for name in ("activeWorkspace", "specialWorkspace")
        if monitor.get(name, {}).get("name")
    }

    def height(client: dict) -> tuple:
        return (
            bool(client.get("fullscreen")),
            bool(client.get("pinned")),
            bool(client.get("floating")),
            -int(client.get("focusHistoryID", 0)),
        )

    found = []
    for client in sorted(clients, key=height):
        if not client.get("mapped", True) or client.get("hidden"):
            continue
        bounds = place(layout, *client["at"], *client["size"])
        on_screen = client.get("pinned") or client["workspace"]["id"] in shown
        found.append(
            PlacedWindow(
                window_id=int(client["address"], 16),
                title=client.get("title") or None,
                app_id=client.get("class") or None,
                pid=client["pid"] if client.get("pid", 0) > 0 else None,
                bounds=bounds or NativeRect(0, 0, 1, 1),
                visible=bool(on_screen and bounds),
                focused=client["address"] == (active or {}).get("address"),
            )
        )
    return tuple(found)


# niri


class NiriWindows:
    lasting_ids = True

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen) -> None:
        self._path = env.get("NIRI_SOCKET", "").strip()

    def windows(self, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        answers = {}
        try:
            with _connect(self._path, "niri") as connection, connection.makefile("rb") as stream:
                for request in ("Windows", "Workspaces"):
                    connection.sendall(json.dumps(request).encode() + b"\n")
                    answers[request] = json.loads(stream.readline(_LIMIT))["Ok"][request]
        except (OSError, ValueError, KeyError, TypeError) as error:
            raise ScreenError("niri did not answer") from error
        return niri_windows(answers["Windows"], answers["Workspaces"], layout)


def niri_windows(windows: list, workspaces: list, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
    shown = {item["id"]: item["output"] for item in workspaces if item.get("is_active")}
    outputs = {item.name: item for item in layout.outputs}
    found = []
    for window in sorted(windows, key=lambda item: (item["is_floating"], item["is_focused"])):
        output = outputs.get(shown.get(window.get("workspace_id")))
        place_in_view = window["layout"].get("tile_pos_in_workspace_view")
        bounds = None
        if output is not None and place_in_view is not None:
            inset = window["layout"].get("window_offset_in_tile") or (0, 0)
            bounds = place(
                layout,
                output.x + place_in_view[0] + inset[0],
                output.y + place_in_view[1] + inset[1],
                *window["layout"]["window_size"],
            )
        found.append(
            PlacedWindow(
                window_id=int(window["id"]),
                title=window.get("title") or None,
                app_id=window.get("app_id") or None,
                pid=window.get("pid") if (window.get("pid") or 0) > 0 else None,
                bounds=bounds,
                visible=output is not None,
                focused=bool(window["is_focused"]),
            )
        )
    return tuple(found)


# Every compositor with wlr-foreign-toplevel-management


@dataclass
class _Toplevel:
    number: int
    title: str = ""
    app_id: str = ""
    states: frozenset[int] = field(default_factory=frozenset)


class ToplevelWindows:
    """Names and focus only: the protocol has no places and no processes."""

    lasting_ids = True
    protocol = "zwlr_foreign_toplevel_manager_v1"
    _MINIMIZED, _ACTIVATED = 1, 2

    def __init__(self, env: Mapping[str, str], screen: WaylandScreen) -> None:
        self._connection: WaylandConnection = screen.connection
        self._found: dict[int, _Toplevel] = {}
        self._count = 0
        self._connection.bind(self.protocol, 3, self._on_manager)

    def _on_manager(self, opcode: int, fields: Fields) -> None:
        if opcode != 0:
            raise ScreenError("the compositor ended the window list")
        handle = fields.uint()
        self._count += 1
        self._found[handle] = item = _Toplevel(self._count)
        self._connection.adopt(handle, lambda event, more: self._on_window(handle, item, event, more))

    def _on_window(self, handle: int, item: _Toplevel, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            item.title = fields.string()
        elif opcode == 1:
            item.app_id = fields.string()
        elif opcode == 4:
            raw = fields.array()
            item.states = frozenset(struct.unpack(f"={len(raw) // 4}I", raw))
        elif opcode == 6:
            self._found.pop(handle, None)
            self._connection.forget(handle)
            self._connection.request(handle, 7)

    def windows(self, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        self._connection.roundtrip()
        active = [item for item in self._found.values() if self._ACTIVATED in item.states]
        return tuple(
            PlacedWindow(
                window_id=item.number,
                title=item.title or None,
                app_id=item.app_id or None,
                pid=None,
                bounds=None,
                visible=self._MINIMIZED not in item.states,
                # Two active windows, one on each monitor: no way to tell.
                focused=len(active) == 1 and item is active[0],
            )
            for item in self._found.values()
        )


# The pointer, where a compositor can follow it for screen capture


class CursorFollower:
    _CAPTURE, _SOURCE = "ext_image_copy_capture_manager_v1", "ext_output_image_capture_source_manager_v1"

    def __init__(self, screen: WaylandScreen) -> None:
        self._screen = screen
        self._at: dict[str, tuple[int, int]] = {}
        self._entered: str | None = None
        self._followed: dict[str, tuple[int, int]] = {}
        self._capable = False
        connection = screen.connection
        self._manager = self._sources = self._pointer = None
        if connection.find(self._CAPTURE) and connection.find(self._SOURCE):
            self._manager = connection.bind(self._CAPTURE, 1)
            self._sources = connection.bind(self._SOURCE, 1)
            self._seat = connection.bind("wl_seat", 1, self._on_seat)

    def _on_seat(self, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            self._capable = bool(fields.uint() & 1)

    def _follow(self) -> bool:
        """Follow monitors that are new. True if there were any."""
        connection, before = self._screen.connection, len(self._followed)
        if self._pointer is None:
            self._pointer = connection.new_id()
            connection.request(self._seat, 0, self._pointer)
        for name, output in self._screen.outputs().items():
            if name not in self._followed:
                source, session = connection.new_id(), connection.new_id(self._listener(name))
                connection.request(self._sources, 0, source, output)
                connection.request(self._manager, 1, session, source, self._pointer)
                self._followed[name] = session, source
        return len(self._followed) > before

    def _restart(self) -> None:
        """wlroots never reports a pointer that first appeared after we asked."""
        for session, source in self._followed.values():
            self._screen.connection.request(session, 0)
            self._screen.connection.request(source, 0)
        self._followed.clear()
        self._at.clear()

    def _listener(self, name: str):
        def on_event(opcode: int, fields: Fields) -> None:
            if opcode == 0:
                self._entered = name
            elif opcode == 1 and self._entered == name:
                self._entered = None
            elif opcode == 2:
                self._at[name] = (fields.int(), fields.int())

        return on_event

    def position(self, layout: ScreenLayout) -> tuple[float, float] | None:
        """The pointer in the output layout."""
        if self._manager is None:
            return None
        self._screen.connection.roundtrip()
        if not self._capable:
            return None
        # The first report about a monitor takes the compositor a moment.
        for _ in range(3 if self._follow() else 1):
            self._screen.connection.roundtrip()
            if self._entered is not None:
                break
            time.sleep(0.02)
        output = next((item for item in layout.outputs if item.name == self._entered), None)
        if output is None or output.name not in self._at:
            self._restart()
            return None
        x, y = self._at[output.name]
        return output.x + x / output.scale, output.y + y / output.scale


__all__ = [
    "CursorFollower",
    "HyprlandWindows",
    "NiriWindows",
    "SwayWindows",
    "ToplevelWindows",
    "hyprland_request",
    "hyprland_windows",
    "niri_windows",
    "place",
    "sway_windows",
]
