# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The frame round every monitor: orange while the agent has control, gray while
the user has it paused. It lets clicks through."""

from __future__ import annotations

import os
import threading
import time

from computer_controller.platforms.linux.screen.gate import ACTIVE, OFF
from computer_controller.platforms.linux.wayland_client import (
    Fields,
    WaylandConnection,
    WaylandError,
)

THICKNESS = 4
_COLOURS = {"active": (255, 115, 0), "paused": (140, 140, 140)}


class FrameLost(RuntimeError):
    """The frame is not on the screen."""


class WaylandFrame:
    """Four strips on the overlay layer of each monitor."""

    _OVERLAY = 3
    # A compositor stops asking for new pictures of what it does not show, and a
    # lock screen hides the frame. So the frame notices lockers nobody knows.
    HIDDEN = 1.5
    # Anchors: top 1, bottom 2, left 4, right 8. The first two strips are level.
    _EDGES = (1 | 4 | 8, 2 | 4 | 8, 4 | 1 | 2, 8 | 1 | 2)

    def __init__(self, path: str) -> None:
        self._lock = threading.RLock()
        self._path = path
        self._open()

    def _open(self) -> None:
        self._wire = wire = WaylandConnection(self._path)
        self._lost = False
        self._compositor = wire.bind("wl_compositor", 4)
        self._shm = wire.bind("wl_shm", 1)
        self._shell = wire.bind("zwlr_layer_shell_v1", 1)
        self._region = wire.new_id()
        wire.request(self._compositor, 1, self._region)
        self._outputs: dict[int, int] = {}
        self._strips: dict[int, list[_Strip]] = {}
        self._state = OFF

    def close(self) -> None:
        self._wire.close()

    def show(self, state: str) -> None:
        with self._lock:
            if self._lost and state == ACTIVE:
                # Only when control is given: a frame lost before that ended it.
                self._wire.close()
                try:
                    self._open()
                except WaylandError as error:
                    self._lost = True
                    raise FrameLost(str(error)) from error
            self._state = state
            self.check()

    def check(self) -> None:
        """Follow plugged monitors. Raises when the frame is gone."""
        with self._lock:
            if self._lost:
                raise FrameLost("its connection was lost")
            try:
                self._update()
            except (WaylandError, OSError, FrameLost) as error:
                self._lost = True
                raise FrameLost(str(error)) from error

    def _update(self) -> None:
        wire = self._wire
        wire.roundtrip()
        present = {name for name, _ in wire.find("wl_output")}
        for name in set(self._outputs) - present:
            del self._outputs[name]
            for strip in self._strips.pop(name, []):
                strip.destroy()
        for name in present - set(self._outputs):
            self._outputs[name] = wire.bind("wl_output", 1, name=name)
        if self._state == OFF:
            for strip in [item for strips in self._strips.values() for item in strips]:
                strip.destroy()
            self._strips.clear()
            wire.roundtrip()
            return
        if not present:
            raise FrameLost("no monitor is connected")
        for name in present - set(self._strips):
            self._strips[name] = [_Strip(self, self._outputs[name], edge) for edge in self._EDGES]
        strips = [item for found in self._strips.values() for item in found]
        wire.wait(lambda: all(item.size or item.closed for item in strips))
        wire.roundtrip()
        still = {name for name, _ in wire.find("wl_output")}
        for name, found in list(self._strips.items()):
            if name in still and any(item.closed for item in found):
                raise FrameLost("the compositor closed it")
            for item in found:
                item.paint(self._state)
            found[0].beat()
        wire.roundtrip()
        beats = [found[0].silence() for found in self._strips.values()]
        if min(beats) > self.HIDDEN:
            raise FrameLost("the frame is hidden, as by a lock screen")


class _Strip:
    def __init__(self, frame: WaylandFrame, output: int, edge: int) -> None:
        self._frame, self._wire = frame, frame._wire
        self.size: tuple[int, int] | None = None
        self.closed = self._gone = False
        self._painted = None
        self._asked: float | None = None
        wire = self._wire
        self._surface = wire.new_id()
        wire.request(frame._compositor, 0, self._surface)
        wire.request(self._surface, 5, frame._region)
        self._layer = wire.new_id(self._on_layer)
        wire.request(
            frame._shell, 0, self._layer, self._surface, output, frame._OVERLAY, "noca-frame"
        )
        level = edge in frame._EDGES[:2]
        wire.request(self._layer, 0, *((0, THICKNESS) if level else (THICKNESS, 0)))
        wire.request(self._layer, 1, edge)
        wire.request(self._layer, 2, -1)  # Over panels, not beside them.
        wire.request(self._surface, 6)

    def _on_layer(self, opcode: int, fields: Fields) -> None:
        if self._gone:
            return  # Sent before the compositor heard that it is destroyed.
        if opcode == 0:
            self._wire.request(self._layer, 6, fields.uint())
            self.size = (fields.uint() or THICKNESS, fields.uint() or THICKNESS)
        else:
            self.closed = True

    def paint(self, state: str) -> None:
        if self._painted == (state, self.size):
            return
        self._painted = (state, self.size)
        wire, (width, height) = self._wire, self.size
        red, green, blue = _COLOURS[state]
        size = width * height * 4
        descriptor = os.memfd_create("noca-frame", os.MFD_CLOEXEC)
        try:
            with os.fdopen(os.dup(descriptor), "wb") as target:
                target.writelines([bytes((blue, green, red, 255)) * (width * height)])
            pool, buffer = wire.new_id(), wire.new_id()
            wire.request(self._frame._shm, 0, pool, size, fd=descriptor)
        finally:
            os.close(descriptor)
        wire.request(pool, 0, buffer, 0, width, height, width * 4, 0)
        wire.request(pool, 1)
        wire.request(self._surface, 1, buffer, 0, 0)
        wire.request(self._surface, 2, 0, 0, width, height)
        wire.request(self._surface, 6)
        wire.request(buffer, 0)

    def beat(self) -> None:
        """Ask to be told when the compositor shows this strip."""
        if self._asked is None:
            self._asked = time.monotonic()
            self._wire.request(self._surface, 3, self._wire.new_id(self._on_shown))
            self._wire.request(self._surface, 6)

    def _on_shown(self, opcode: int, fields: Fields) -> None:
        self._asked = None

    def silence(self) -> float:
        """Seconds without an answer."""
        return 0.0 if self._asked is None else time.monotonic() - self._asked

    def destroy(self) -> None:
        self._gone = True
        self._wire.request(self._layer, 7)
        self._wire.request(self._surface, 0)


class X11Frame:
    """Four windows round each monitor that no window manager touches."""

    def __init__(self, name: str | None = None) -> None:
        from Xlib.display import Display

        self._lock = threading.RLock()
        self._display = Display(name)
        self._failures: list[object] = []
        self._display.set_error_handler(lambda error, request: self._failures.append(error))
        if not (self._display.has_extension("SHAPE") and self._display.has_extension("RANDR")):
            raise FrameLost("the X server lacks the SHAPE or RANDR extension")
        self._windows: dict[tuple[int, int, int, int], object] = {}
        self._state = OFF

    def close(self) -> None:
        self._display.close()

    def _places(self) -> set[tuple[int, int, int, int]]:
        root, places = self._display.screen().root, set()
        resources = root.xrandr_get_screen_resources_current()
        if not resources.crtcs:  # Nobody has made the server look for monitors yet.
            resources = root.xrandr_get_screen_resources()
        for crtc in resources.crtcs:
            info = self._display.xrandr_get_crtc_info(crtc, resources.config_timestamp)
            x, y, w, h, t = info.x, info.y, info.width, info.height, THICKNESS
            if w and h:
                places |= {(x, y, w, t), (x, y + h - t, w, t), (x, y, t, h), (x + w - t, y, t, h)}
        return places

    def show(self, state: str) -> None:
        from Xlib import X
        from Xlib.error import XError
        from Xlib.ext import shape

        with self._lock:
            self._state = state
            try:
                places = self._places() if state != OFF else set()
                if state != OFF and not places:
                    raise FrameLost("no monitor is connected")
                for place in set(self._windows) - places:
                    self._windows.pop(place).destroy()
                red, green, blue = _COLOURS.get(state, (0, 0, 0))
                screen = self._display.screen()
                colour = screen.default_colormap.alloc_color(red * 257, green * 257, blue * 257).pixel
                for place in places - set(self._windows):
                    window = screen.root.create_window(
                        *place, 0, screen.root_depth, X.InputOutput, X.CopyFromParent,
                        background_pixel=colour, override_redirect=True,
                    )  # fmt: skip
                    window.set_wm_name("noca-frame")
                    window.shape_rectangles(shape.SO.Set, shape.SK.Input, 0, 0, 0, [])
                    window.map()
                    self._windows[place] = window
                for window in self._windows.values():
                    window.change_attributes(background_pixel=colour)
                    window.clear_area()
                    window.configure(stack_mode=X.Above)
                self._display.sync()
                for window in self._windows.values():
                    if window.get_attributes().map_state != X.IsViewable:
                        raise FrameLost("the X server does not show it")
                if self._failures:
                    raise FrameLost("the X server refused it")
            except (OSError, XError) as error:
                raise FrameLost(str(error)) from error

    def check(self) -> None:
        self.show(self._state)


__all__ = ["FrameLost", "WaylandFrame", "X11Frame"]
