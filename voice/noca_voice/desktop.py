# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""driftwm: its control switch, and the label that shows what voice control is doing."""

import importlib.util
import os
import queue
import threading
import time
from collections.abc import Mapping
from pathlib import Path
from types import ModuleType

from PIL import Image, ImageDraw, ImageFont

_HERE = Path(__file__).resolve().parent
_COLOURS = {
    "listening": (110, 110, 118),
    "heard": (46, 140, 87),
    "working": (255, 122, 0),
    "question": (40, 110, 220),
    "paused": (150, 150, 150),
}
_WIDTH, _PADDING, _TEXT_SIZE, _LINES = 460, 14, 16, 22


def _platform(name: str) -> ModuleType:
    """Load one dependency-free module of the computer controller, without the rest of it."""
    for folder in (_HERE / "platform", _HERE.parents[1] / "controllers/computer_controller/platforms/linux"):
        if (folder / f"{name}.py").is_file():
            spec = importlib.util.spec_from_file_location(f"noca_voice_{name}", folder / f"{name}.py")
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
            return module
    raise ImportError(name)


ipc = _platform("driftwm_ipc")
wayland = _platform("wayland_client")


class DriftwmSwitch:
    def __init__(self, env: Mapping[str, str]) -> None:
        self._path = ipc.ipc_path(env)

    def _ask(self, request) -> str:
        connection = ipc.DriftwmIPC(self._path)
        try:
            return request(connection)
        finally:
            connection.close()

    def state(self) -> str:
        return self._ask(lambda connection: connection.remote_input())

    def start(self) -> None:
        self._ask(lambda connection: connection.request({"RemoteInput": "Start"}))

    def stop(self) -> None:
        self._ask(lambda connection: connection.request({"RemoteInput": "Stop"}))


def draw_label(kind: str, title: str, text: str = "") -> Image.Image:
    bold, plain = ImageFont.load_default(_TEXT_SIZE), ImageFont.load_default(_TEXT_SIZE - 1)
    lines: list[str] = []
    for paragraph in filter(str.strip, text.splitlines()):
        lines.append("")
        for word in paragraph.split():
            if lines[-1] and plain.getlength(f"{lines[-1]} {word}") > _WIDTH - 2 * _PADDING:
                lines.append(word)
            else:
                lines[-1] = f"{lines[-1]} {word}".strip()
    if len(lines) > _LINES:
        lines = [*lines[: _LINES - 1], lines[_LINES - 1] + " ..."]
    width = _WIDTH if lines else int(bold.getlength(title)) + 3 * _PADDING + 10
    image = Image.new("RGBA", (width, 2 * _PADDING + 20 + 21 * len(lines)), (0, 0, 0, 0))
    draw = ImageDraw.Draw(image)
    draw.rounded_rectangle((0, 0, image.width - 1, image.height - 1), 14, (28, 28, 32, 255), _COLOURS[kind], 2)
    draw.ellipse((_PADDING, _PADDING + 5, _PADDING + 10, _PADDING + 15), _COLOURS[kind])
    draw.text((2 * _PADDING + 8, _PADDING), title, (255, 255, 255), bold)
    for row, line in enumerate(lines):
        draw.text((_PADDING, _PADDING + 24 + 21 * row), line, (225, 225, 230), plain)
    return image


class Label:
    """A small box above every window. Clicks go through it."""

    def __init__(self, env: Mapping[str, str]) -> None:
        self._path = wayland.socket_path(env)
        self._queue: queue.Queue = queue.Queue()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def show(self, kind: str, title: str, text: str = "") -> None:
        self._queue.put((kind, title, text))

    def close(self) -> None:
        self._queue.put(None)
        self._thread.join(3)

    def _run(self) -> None:
        connection = None
        shown = None
        while True:
            try:
                item = self._queue.get(timeout=2)
                while not self._queue.empty():
                    item = self._queue.get() if item is not None else item
                if item is None:
                    break
                if item != shown:
                    if connection is None:
                        connection = _Surface(self._path)
                    connection.draw(draw_label(*item))
                    shown = item
            except queue.Empty:
                if connection is not None:
                    try:
                        connection.wire.roundtrip()
                    except (wayland.WaylandError, OSError):
                        connection, shown = None, None
            except (wayland.WaylandError, OSError):
                # Voice control still works without its label.
                connection, shown = None, None
                time.sleep(1)
        if connection is not None:
            connection.wire.close()


class _Surface:
    def __init__(self, path: str) -> None:
        self.wire = wire = wayland.WaylandConnection(path)
        self._configured = 0
        compositor = wire.bind("wl_compositor", 4)
        self._shm = wire.bind("wl_shm", 1)
        shell = wire.bind("zwlr_layer_shell_v1", 1)
        self._surface = wire.new_id()
        wire.request(compositor, 0, self._surface)
        region = wire.new_id()
        wire.request(compositor, 1, region)
        wire.request(self._surface, 5, region)  # An empty input region.
        self._layer = wire.new_id(self._on_layer)
        overlay, bottom, right = 3, 2, 8
        wire.request(shell, 0, self._layer, self._surface, 0, overlay, "noca-voice")
        wire.request(self._layer, 1, bottom | right)
        wire.request(self._layer, 3, 0, 20, 20, 0)

    def _on_layer(self, opcode: int, fields) -> None:
        if opcode == 0:
            self.wire.request(self._layer, 6, fields.uint())
            self._configured += 1
        else:
            raise wayland.WaylandError("the label was closed")

    def draw(self, image: Image.Image) -> None:
        wire, (width, height) = self.wire, image.size
        before = self._configured
        wire.request(self._layer, 0, width, height)
        wire.request(self._surface, 6)
        if before == 0:
            wire.wait(lambda: self._configured > before)
        else:
            wire.roundtrip()
        pixels = image.convert("RGBa").tobytes("raw", "BGRa")
        fd = os.memfd_create("noca-voice", os.MFD_CLOEXEC)
        try:
            os.write(fd, pixels)
            pool, buffer = wire.new_id(), wire.new_id()
            wire.request(self._shm, 0, pool, len(pixels), fd=fd)
        finally:
            os.close(fd)
        wire.request(pool, 0, buffer, 0, width, height, width * 4, 0)
        wire.request(pool, 1)
        wire.request(self._surface, 1, buffer, 0, 0)
        wire.request(self._surface, 2, 0, 0, width, height)
        wire.request(self._surface, 6)
        wire.request(buffer, 0)
        wire.roundtrip()
