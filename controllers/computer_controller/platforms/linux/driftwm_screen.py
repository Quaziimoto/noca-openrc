# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The monitors of a driftwm session: their layout and their pixels."""

from __future__ import annotations

import mmap
import os
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field

from PIL import Image

from computer_controller.platforms.linux.driftwm_ipc import DriftwmIPC, DriftwmError, ipc_path
from computer_controller.platforms.linux.wayland_client import (
    Fields,
    WaylandConnection,
    WaylandError,
    socket_path,
)

_SCREENCOPY = "zwlr_screencopy_manager_v1"
_XDG_OUTPUT = "zxdg_output_manager_v1"
_FORMATS = {0: "BGRA", 1: "BGRX", 0x34324258: "RGBX", 0x34324241: "RGBA"}

# How to turn a capture back for the transforms normal, 90, 180 and 270.
_TURNS = (
    None,
    Image.Transpose.ROTATE_270,
    Image.Transpose.ROTATE_180,
    Image.Transpose.ROTATE_90,
)


@dataclass(frozen=True)
class ScreenOutput:
    """One monitor. ``x``, ``y`` and the logical size are in the output layout."""

    name: str
    x: int
    y: int
    logical_width: int
    logical_height: int
    pixel_width: int
    pixel_height: int

    @property
    def scale(self) -> float:
        return self.pixel_width / self.logical_width


@dataclass(frozen=True)
class ScreenLayout:
    """All monitors on one grid of ``scale`` pixels per logical pixel."""

    outputs: tuple[ScreenOutput, ...]
    primary: ScreenOutput
    scale: float
    left: int
    top: int
    logical_width: int
    logical_height: int

    @property
    def width(self) -> int:
        return round(self.logical_width * self.scale)

    @property
    def height(self) -> int:
        return round(self.logical_height * self.scale)

    def root_point(self, x: float, y: float) -> tuple[int, int]:
        """A layout point as a pixel of the picture of all monitors."""
        return (
            min(max(int((x - self.left) * self.scale), 0), self.width - 1),
            min(max(int((y - self.top) * self.scale), 0), self.height - 1),
        )

    def root_rect(self, output: ScreenOutput) -> tuple[int, int, int, int]:
        left = round((output.x - self.left) * self.scale)
        top = round((output.y - self.top) * self.scale)
        right = round((output.x - self.left + output.logical_width) * self.scale)
        bottom = round((output.y - self.top + output.logical_height) * self.scale)
        return left, top, right - left, bottom - top


def layout_from(outputs: Iterable[ScreenOutput]) -> ScreenLayout:
    ordered = tuple(outputs)
    if not ordered:
        raise WaylandError("no monitor is connected")
    left = min(item.x for item in ordered)
    top = min(item.y for item in ordered)
    return ScreenLayout(
        outputs=ordered,
        primary=min(ordered, key=lambda item: ((item.x, item.y) != (0, 0), item.y, item.x)),
        scale=max(item.scale for item in ordered),
        left=left,
        top=top,
        logical_width=max(item.x + item.logical_width for item in ordered) - left,
        logical_height=max(item.y + item.logical_height for item in ordered) - top,
    )


@dataclass
class _Output:
    global_name: int
    proxy: int = 0
    name: str = ""
    mode: tuple[int, int] = (0, 0)
    transform: int = 0
    position: tuple[int, int] = (0, 0)
    logical: tuple[int, int] = (0, 0)

    def on_output(self, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            for _ in range(5):
                fields.int()
            fields.string()
            fields.string()
            self.transform = fields.int()
        elif opcode == 1:
            current = fields.uint() & 1
            size = (fields.int(), fields.int())
            if current:
                self.mode = size
        elif opcode == 4:
            self.name = fields.string()

    def on_xdg_output(self, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            self.position = (fields.int(), fields.int())
        elif opcode == 1:
            self.logical = (fields.int(), fields.int())

    def snapshot(self) -> ScreenOutput | None:
        width, height = self.mode if self.transform % 2 == 0 else self.mode[::-1]
        if not self.name or min(width, height, *self.logical) <= 0:
            return None
        return ScreenOutput(self.name, *self.position, *self.logical, width, height)


def _upright(image: Image.Image, transform: int) -> Image.Image:
    """Undo the ``wl_output.transform`` that a capture is stored with."""
    turn = _TURNS[transform % 4]
    if turn is not None:
        image = image.transpose(turn)
    if transform >= 4:
        image = image.transpose(Image.Transpose.FLIP_LEFT_RIGHT)
    return image


@dataclass
class _Frame:
    formats: list[tuple[int, int, int, int]] = field(default_factory=list)
    described: bool = False
    inverted: bool = False
    ready: bool = False
    failed: bool = False

    def on_event(self, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            self.formats.append((fields.uint(), fields.uint(), fields.uint(), fields.uint()))
        elif opcode == 1:
            self.inverted = bool(fields.uint() & 1)
        elif opcode == 2:
            self.ready = True
        elif opcode == 3:
            self.failed = True
        elif opcode == 6:
            self.described = True


class DriftwmScreen:
    """A Wayland and an IPC connection to one driftwm. Not thread-safe."""

    def __init__(self, env: Mapping[str, str], *, connection=None, ipc=None) -> None:
        self.connection = connection or WaylandConnection(self._existing(socket_path(env)))
        try:
            self.ipc = ipc or DriftwmIPC(self._existing(ipc_path(env)))
        except (DriftwmError, WaylandError):
            self.connection.close()
            raise
        self._outputs: dict[int, _Output] = {}
        self._shm: int | None = None
        self._screencopy: int | None = None
        self._xdg_outputs = self.connection.bind(_XDG_OUTPUT, 3)

    @staticmethod
    def _existing(path: str | None) -> str:
        if path is None:
            raise WaylandError("no Wayland session is configured")
        return path

    def close(self) -> None:
        self.connection.close()
        self.ipc.close()

    def layout(self) -> ScreenLayout:
        self.connection.roundtrip()
        present = {name for name, _ in self.connection.find("wl_output")}
        for name in set(self._outputs) - present:
            del self._outputs[name]
        added = present - set(self._outputs)
        for name in added:
            output = _Output(name)
            output.proxy = self.connection.bind("wl_output", 4, output.on_output, name=name)
            xdg = self.connection.new_id(output.on_xdg_output)
            self.connection.request(self._xdg_outputs, 1, xdg, output.proxy)
            self._outputs[name] = output
        if added:
            self.connection.roundtrip()
        return layout_from(
            item
            for _, output in sorted(self._outputs.items())
            if (item := output.snapshot()) is not None
        )

    def capture_output(self, name: str) -> Image.Image:
        """What the monitor shows now, with the pointer drawn in."""
        output = next((item for item in self._outputs.values() if item.name == name), None)
        if output is None:
            raise WaylandError("the monitor is gone")
        if self._screencopy is None:
            self._shm = self.connection.bind("wl_shm", 1)
            self._screencopy = self.connection.bind(_SCREENCOPY, 3)
        frame = _Frame()
        proxy = self.connection.new_id(frame.on_event)
        self.connection.request(self._screencopy, 0, proxy, 1, output.proxy)
        try:
            self.connection.wait(lambda: frame.described or frame.failed)
            chosen = next((item for item in frame.formats if item[0] in _FORMATS), None)
            if frame.failed or chosen is None:
                raise WaylandError("the monitor cannot be captured")
            return _upright(self._copy(proxy, frame, *chosen), output.transform)
        finally:
            self.connection.request(proxy, 1)

    def _copy(
        self, proxy: int, frame: _Frame, pixel_format: int, width: int, height: int, stride: int
    ) -> Image.Image:
        size = stride * height
        if width <= 0 or height <= 0 or stride < width * 4 or size > 1 << 30:
            raise WaylandError("the monitor cannot be captured")
        descriptor = os.memfd_create("noca-capture", os.MFD_CLOEXEC)
        try:
            os.ftruncate(descriptor, size)
            pool, buffer = self.connection.new_id(), self.connection.new_id()
            self.connection.request(self._shm, 0, pool, size, fd=descriptor)
            self.connection.request(pool, 0, buffer, 0, width, height, stride, pixel_format)
            self.connection.request(pool, 1)
            self.connection.request(proxy, 0, buffer)
            try:
                self.connection.wait(lambda: frame.ready or frame.failed)
            finally:
                self.connection.request(buffer, 0)
            if frame.failed:
                raise WaylandError("the monitor cannot be captured")
            with mmap.mmap(descriptor, size, prot=mmap.PROT_READ) as pixels:
                image = Image.frombytes(
                    "RGB",
                    (width, height),
                    pixels[:],
                    "raw",
                    _FORMATS[pixel_format].replace("A", "X"),
                    stride,
                    -1 if frame.inverted else 1,
                )
        finally:
            os.close(descriptor)
        return image


__all__ = ["DriftwmScreen", "ScreenLayout", "ScreenOutput", "layout_from"]
