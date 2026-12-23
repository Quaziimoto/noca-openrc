# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The switch that gives control, and the mascot that shows what voice control is doing."""

import importlib.util
import os
import queue
import threading
import time
from collections.abc import Callable, Mapping
from pathlib import Path
from types import ModuleType

from PIL import Image, ImageDraw, ImageFont

_HERE = Path(__file__).resolve().parent
_COLOURS = {
    "listening": (110, 110, 118),
    "heard": (46, 140, 87),
    "working": (255, 122, 0),
    "question": (40, 110, 220),
    "talking": (217, 130, 150),
    "paused": (150, 150, 150),
    "sorry": (91, 143, 208),
}
# The rows and columns of mascot.png, see voice/mascot/draw.py.
_MOODS = ("listening", "heard", "working", "question", "talking", "paused", "sorry")
REST, BLINK = 0, 3
FRAME, BLINK_EVERY = 0.08, 4.5  # seconds
_WIDTH, _PADDING, _TEXT_SIZE, _LINES = 460, 14, 16, 22
_TAIL, _RAISED = 14, 30
_PAPER, _INK = (255, 248, 245, 255), (74, 44, 51)


def _platform(name: str) -> ModuleType:
    """Load one dependency-free module of the computer controller, without the rest of it."""
    for folder in (_HERE / "platform", _HERE.parents[1] / "controllers/computer_controller/platforms/linux"):
        if (folder / f"{name}.py").is_file():
            spec = importlib.util.spec_from_file_location(f"noca_voice_{name.replace('/', '_')}", folder / f"{name}.py")
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
            return module
    raise ImportError(name)


ipc = _platform("driftwm_ipc")
wayland = _platform("wayland_client")
guard = _platform("screen/control_client")


def screen_backend(env: Mapping[str, str]) -> str:
    """The desktop that `noca vm screen on` recorded. Before there was a record, it was driftwm."""
    try:
        found = (Path(env["XDG_RUNTIME_DIR"]) / "noca-screen-session/NOCA_SCREEN_BACKEND").read_text()
    except (KeyError, OSError):
        return "driftwm"
    return found.strip() or "driftwm"


def open_switch(env: Mapping[str, str]):
    if screen_backend(env) == "driftwm":
        return DriftwmSwitch(env)
    return guard.ControlClient(guard.control_path(env))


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


def _bubble(kind: str, title: str, text: str) -> Image.Image:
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
    widest = max([bold.getlength(title) + _PADDING + 4, *map(plain.getlength, lines)])
    width, height = int(widest) + 2 * _PADDING, 2 * _PADDING + 20 + 21 * len(lines)
    image = Image.new("RGBA", (width + _TAIL, height), (0, 0, 0, 0))
    draw = ImageDraw.Draw(image)
    draw.rounded_rectangle((0, 0, width - 1, height - 1), 14, _PAPER, _COLOURS[kind], 2)
    tip = height - 24
    draw.polygon([(width - 2, tip - 8), (width + _TAIL - 1, tip + 4), (width - 2, tip + 8)], _COLOURS[kind])
    draw.polygon([(width - 3, tip - 5), (width + _TAIL - 5, tip + 3), (width - 3, tip + 5)], _PAPER)
    draw.ellipse((_PADDING, _PADDING + 5, _PADDING + 10, _PADDING + 15), _COLOURS[kind])
    draw.text((2 * _PADDING + 4, _PADDING), title, _INK, bold)
    for row, line in enumerate(lines):
        draw.text((_PADDING, _PADDING + 24 + 21 * row), line, _INK, plain)
    return image


class Mascot:
    """The girl in the corner, and what she says beside her."""

    def __init__(self) -> None:
        sheet = Image.open(_HERE / "mascot.png").convert("RGBA")
        width, height = sheet.width // 4, sheet.height // len(_MOODS)
        self._faces = {
            (mood, face): sheet.crop((face * width, row * height, (face + 1) * width, (row + 1) * height))
            for row, mood in enumerate(_MOODS)
            for face in range(4)
        }
        self._said, self._bubble = None, None

    def draw(self, kind: str, title: str = "", text: str = "", face: int = REST) -> Image.Image:
        girl = self._faces[kind, face]
        if not title:
            return girl
        if self._said != (kind, title, text):
            self._said, self._bubble = (kind, title, text), _bubble(kind, title, text)
        bubble = self._bubble
        image = Image.new("RGBA", (bubble.width + girl.width, max(girl.height, bubble.height + _RAISED)), (0, 0, 0, 0))
        image.paste(bubble, (0, image.height - _RAISED - bubble.height))
        image.paste(girl, (bubble.width, image.height - girl.height))
        return image


class Label:
    """The mascot above every window. Clicks go through her.

    `mouth` says how far her mouth is open: None in silence, otherwise 0 to 2.
    """

    def __init__(self, env: Mapping[str, str], mouth: Callable[[], int | None] = lambda: None) -> None:
        if screen_backend(env) == "x11":
            self._open = lambda: _X11Surface(env.get("DISPLAY"))
        else:
            path = wayland.socket_path(env)
            self._open = lambda: _Surface(path)
        self._mouth = mouth
        self._queue: queue.Queue = queue.Queue()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def show(self, kind: str, title: str = "", text: str = "") -> None:
        self._queue.put((kind, title, text))

    def close(self) -> None:
        self._queue.put(None)
        self._thread.join(3)

    def _face(self, now: float) -> int:
        opened = self._mouth()
        if opened is not None:
            return opened
        return BLINK if now % BLINK_EVERY < 0.15 else REST

    def _run(self) -> None:
        mascot = Mascot()
        connection = item = shown = None
        checked = 0.0
        while True:
            try:
                item = self._queue.get(timeout=FRAME)
                while item is not None and not self._queue.empty():
                    item = self._queue.get()
                if item is None:
                    break
            except queue.Empty:
                pass
            if item is None:
                continue  # Nothing to show yet.
            now = time.monotonic()
            wanted = (*item, self._face(now))
            try:
                if wanted != shown:
                    if connection is None:
                        connection = self._open()
                    connection.draw(mascot.draw(*wanted))
                    shown, checked = wanted, now
                elif now - checked > 2:
                    connection.check()
                    checked = now
            except (wayland.WaylandError, OSError, ImportError, _X11Lost):
                # Voice control still works without its mascot.
                connection, shown = None, None
                time.sleep(1)
        if connection is not None:
            connection.close()


class _X11Lost(Exception):
    """The X server went away, or refused the window."""


class _X11Surface:
    """A window cut to the mascot's shape, so that it needs no compositor."""

    def __init__(self, name: str | None) -> None:
        from Xlib import X, display, error
        from Xlib.ext import shape

        self._x, self._shape, self._errors = X, shape, (error.XError, error.DisplayError, error.ConnectionClosedError)
        try:
            self._display = display.Display(name)
            screen = self._display.screen()
            self._size, self._depth = (screen.width_in_pixels, screen.height_in_pixels), screen.root_depth
            self._corner = self._primary(screen.root)
            self._window = screen.root.create_window(
                0, 0, 1, 1, 0, self._depth, X.InputOutput, X.CopyFromParent, override_redirect=True
            )
            self._window.set_wm_name("noca-voice")
            self._gc = self._window.create_gc()
            self._window.shape_rectangles(shape.SO.Set, shape.SK.Input, 0, 0, 0, [])
        except self._errors as found:
            raise _X11Lost(str(found)) from found
        self._shown = False

    def _primary(self, root) -> tuple[int, int]:
        """The bottom right corner of the main monitor."""
        try:
            main = root.xrandr_get_output_primary().output
            info = self._display.xrandr_get_output_info(main, 0)
            place = self._display.xrandr_get_crtc_info(info.crtc, 0)
            return place.x + place.width, place.y + place.height
        except (*self._errors, AttributeError):
            return self._size

    def check(self) -> None:
        try:
            self._window.configure(stack_mode=self._x.Above)
            self._display.sync()
        except (*self._errors, OSError) as found:
            raise _X11Lost(str(found)) from found

    def draw(self, image: Image.Image) -> None:
        width, height = image.size
        x, shape = self._x, self._shape
        solid = image.getchannel("A").point(lambda alpha: 255 if alpha > 127 else 0).convert("1", dither=Image.Dither.NONE)
        # X bitmaps have the leftmost pixel in the lowest bit.
        bits = solid.tobytes("raw", "1;R")
        pixels = image.convert("RGBX").tobytes("raw", "BGRX")
        try:
            mask = self._window.create_pixmap(width, height, 1)
            pen = mask.create_gc(foreground=1, background=0)
            stride = -(-width // 8)
            padded = -(-width // 32) * 4
            rows = [bits[row * stride : (row + 1) * stride].ljust(padded, b"\0") for row in range(height)]
            mask.put_image(pen, 0, 0, width, height, x.XYPixmap, 1, 0, b"".join(rows))
            self._window.configure(
                x=self._corner[0] - width - 8, y=self._corner[1] - height - 12, width=width, height=height, stack_mode=x.Above
            )
            self._window.shape_mask(shape.SO.Set, shape.SK.Bounding, 0, 0, mask)
            if not self._shown:
                self._window.map()
                self._shown = True
            step = max(1, 200_000 // (width * 4))  # X limits the size of one request.
            for top in range(0, height, step):
                part = pixels[top * width * 4 : (top + step) * width * 4]
                self._window.put_image(self._gc, 0, top, width, len(part) // (width * 4), x.ZPixmap, self._depth, 0, part)
            pen.free()
            mask.free()
            self._display.sync()
        except (*self._errors, OSError) as found:
            raise _X11Lost(str(found)) from found

    def close(self) -> None:
        self._display.close()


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
        wire.request(self._layer, 3, 0, 12, 0, 0)

    def check(self) -> None:
        self.wire.roundtrip()

    def close(self) -> None:
        self.wire.close()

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
