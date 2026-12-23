# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The driftwm session as NOCA sees it: monitors, pixels, windows and focus."""

from __future__ import annotations

import os
import socket
import struct
import threading
import time
import unittest

from PIL import Image

from computer_controller.contracts.scalars import RootKind
from computer_controller.platforms.linux.driftwm_ipc import DriftwmError, DriftwmIPC, ipc_path
from computer_controller.platforms.linux.driftwm_native import (
    DriftwmVisualNative,
    place_windows,
)
from computer_controller.platforms.linux.driftwm_screen import (
    ScreenOutput,
    _Output,
    _upright,
    layout_from,
)
from computer_controller.platforms.linux.wayland_client import (
    WaylandConnection,
    WaylandError,
)
from computer_controller.platforms.linux.x11 import NativeRect, X11Unavailable

LAPTOP = ScreenOutput("eDP-1", 0, 0, 1920, 1080, 1920, 1080)
MONITOR = ScreenOutput("HDMI-A-1", 1920, 0, 1920, 1080, 1920, 1080)
ZOOM = 0.6804180762538764


def deadline() -> int:
    return time.monotonic_ns() + 5_000_000_000


def view(name: str, camera=(0.0, 0.0), zoom=1.0) -> dict:
    return {"name": name, "camera": list(camera), "zoom": zoom}


def window(window_id: int, position=(0, 0), size=(800, 600), **more) -> dict:
    return {
        "id": window_id,
        "app_id": f"app{window_id}",
        "title": f"title {window_id}",
        "position": list(position),
        "size": list(size),
        "pid": os.getpid(),
        **more,
    }


class WireTests(unittest.TestCase):
    def setUp(self) -> None:
        ours, self.server = socket.socketpair()
        self.addCleanup(ours.close)
        self.addCleanup(self.server.close)
        self.received = b""
        self.ours = ours

    def serve(self, *replies: bytes) -> threading.Thread:
        """Answer each request burst with the next reply."""

        def run() -> None:
            for reply in replies:
                burst = b""
                # The client sends a burst in several writes. A line or a sync ends it.
                while not burst.endswith(b"\n") and burst[-12:-4] != struct.pack("=IHH", 1, 0, 12):
                    data = self.server.recv(65536)
                    if not data:
                        return
                    burst += data
                self.received += burst
                self.server.sendall(reply)

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        return thread

    @staticmethod
    def event(target: int, opcode: int, body: bytes = b"") -> bytes:
        return struct.pack("=IHH", target, opcode, 8 + len(body)) + body

    def hello(self) -> bytes:
        seat = struct.pack("=II", 7, 8) + b"wl_seat\0" + struct.pack("=I", 9)
        return self.event(2, 0, seat) + self.event(3, 0, struct.pack("=I", 0))

    def test_it_lists_globals_and_encodes_a_bind(self):
        thread = self.serve(self.hello())
        connection = WaylandConnection(sock=self.ours)
        thread.join()
        self.assertEqual(connection.find("wl_seat"), [(7, 9)])
        connection.bind("wl_seat", 5)
        self.assertEqual(
            self.server.recv(4096),
            struct.pack("=IHH", 2, 0, 32)
            + struct.pack("=II", 7, 8)
            + b"wl_seat\0"
            + struct.pack("=II", 5, 4),
        )
        with self.assertRaisesRegex(WaylandError, "zwlr_screencopy"):
            connection.bind("zwlr_screencopy_manager_v1", 3)

    def test_a_negative_argument_is_sent_as_twos_complement(self):
        self.serve(self.hello())
        connection = WaylandConnection(sock=self.ours)
        connection.request(9, 3, -2)
        self.assertTrue(self.server.recv(64).endswith(struct.pack("=i", -2)))

    def test_a_protocol_error_and_a_lost_connection_are_errors(self):
        message = struct.pack("=III", 4, 2, 5) + b"nope\0\0\0\0"
        self.serve(self.hello(), self.event(1, 0, message))
        connection = WaylandConnection(sock=self.ours)
        with self.assertRaisesRegex(WaylandError, "protocol error 2: nope"):
            connection.roundtrip()
        self.server.close()
        with self.assertRaises(WaylandError):
            connection.roundtrip()

    def test_a_silent_compositor_does_not_hang_the_caller(self):
        self.serve(self.hello())
        connection = WaylandConnection(sock=self.ours)
        with self.assertRaisesRegex(WaylandError, "in time"):
            connection.roundtrip(timeout=0.05)

    def test_ipc_replies_and_refusals(self):
        self.serve(b'{"Ok":{"RemoteInput":"Paused"}}\n', b'{"Err":"no such request"}\n')
        client = DriftwmIPC(sock=self.ours)
        self.addCleanup(client.close)
        self.assertEqual(client.remote_input(), "paused")
        with self.assertRaisesRegex(DriftwmError, "no such request"):
            client.remote_input()

    def test_the_ipc_socket_belongs_to_the_wayland_display(self):
        env = {"XDG_RUNTIME_DIR": "/run/user/1", "WAYLAND_DISPLAY": "wayland-3"}
        self.assertEqual(ipc_path(env), "/run/user/1/driftwm/ipc-wayland-3.sock")
        self.assertIsNone(ipc_path({"XDG_RUNTIME_DIR": "/run/user/1"}))


class LayoutTests(unittest.TestCase):
    def test_one_fractional_monitor_keeps_its_own_pixels(self):
        layout = layout_from([ScreenOutput("a", 0, 0, 1280, 800, 1920, 1200)])
        self.assertEqual((layout.width, layout.height, layout.scale), (1920, 1200, 1.5))
        self.assertEqual(layout.root_point(640.5, 400), (960, 600))
        self.assertEqual(layout.root_point(1280, 800), (1919, 1199))

    def test_unequal_scales_share_one_grid(self):
        small = ScreenOutput("small", -1000, 100, 1000, 500, 1000, 500)
        large = ScreenOutput("large", 0, 0, 1000, 700, 2000, 1400)
        layout = layout_from([small, large])
        self.assertIs(layout.primary, large)
        self.assertEqual((layout.width, layout.height), (4000, 1400))
        self.assertEqual(layout.root_rect(small), (0, 200, 2000, 1000))
        self.assertEqual(layout.root_rect(large), (2000, 0, 2000, 1400))

    def test_no_monitor_is_an_error(self):
        with self.assertRaises(WaylandError):
            layout_from([])

    def test_a_rotated_monitor_swaps_its_mode(self):
        output = _Output(1, name="a", mode=(1920, 1080), transform=1, logical=(1080, 1920))
        shown = output.snapshot()
        self.assertEqual((shown.pixel_width, shown.pixel_height), (1080, 1920))

    def test_every_monitor_transform_is_undone(self):
        width, height = 5, 3
        # Where Smithay stores the pixel (x, y) of what the user sees:
        # `transform.invert().transform_rect_in`, by wl_output.transform.
        stored = (
            lambda x, y: (x, y),
            lambda x, y: (y, width - 1 - x),
            lambda x, y: (width - 1 - x, height - 1 - y),
            lambda x, y: (height - 1 - y, x),
            lambda x, y: (width - 1 - x, y),
            lambda x, y: (y, x),
            lambda x, y: (x, height - 1 - y),
            lambda x, y: (height - 1 - y, width - 1 - x),
        )
        for transform, place in enumerate(stored):
            with self.subTest(transform=transform):
                size = (height, width) if transform % 2 else (width, height)
                buffer = Image.new("RGB", size)
                for x in range(width):
                    for y in range(height):
                        buffer.putpixel(place(x, y), (x, y, 9))
                upright = _upright(buffer, transform)
                self.assertEqual(upright.size, (width, height))
                for x in range(width):
                    for y in range(height):
                        self.assertEqual(upright.getpixel((x, y)), (x, y, 9))


class WindowPlacementTests(unittest.TestCase):
    layout = layout_from([LAPTOP, MONITOR])

    def place(self, windows, views, focused=None, **more):
        return place_windows(
            {"windows": windows, "outputs": views, **more}, self.layout, focused
        )

    def test_a_zoomed_view_on_the_second_monitor(self):
        camera = (-174.130929189859, 1885.588506104369)
        [placed] = self.place(
            [window(4, (100, 2000), (800, 600))],
            [view("eDP-1", (0, -2608.77)), view("HDMI-A-1", camera, ZOOM)],
        )
        middle_x = 1920 + 960 + (100 - camera[0]) * ZOOM
        middle_y = 540 + (camera[1] - 2000) * ZOOM
        self.assertAlmostEqual(placed.bounds.x + placed.bounds.width / 2, middle_x, delta=1)
        self.assertAlmostEqual(placed.bounds.y + placed.bounds.height / 2, middle_y, delta=1)
        self.assertAlmostEqual(placed.bounds.width, 800 * ZOOM, delta=1)

    def test_a_window_is_clipped_to_the_monitor_that_shows_it(self):
        [placed] = self.place(
            [window(1, (960, 0))], [view("eDP-1"), view("HDMI-A-1", (0, 9000))]
        )
        self.assertEqual(placed.bounds, NativeRect(1520, 240, 400, 600))

    def test_a_window_that_no_monitor_shows_is_not_visible(self):
        [placed] = self.place([window(1, (50000, 0))], [view("eDP-1"), view("HDMI-A-1")])
        self.assertFalse(placed.visible)

    def test_order_and_kinds(self):
        placed = self.place(
            # driftwm lists the focused window first.
            [window(3), window(1), window(2), window(9, suspended=True)],
            [view("eDP-1"), view("HDMI-A-1", (0, 9000))],
            focused=3,
            pinned=[window(5, (860, 490), (200, 100), output="eDP-1")],
            fullscreen=[{"id": 6, "output": "HDMI-A-1", "app_id": None, "title": ""}],
        )
        self.assertEqual([item.window_id for item in placed], [1, 2, 3, 5, 6])
        self.assertTrue(placed[2].focused)
        self.assertEqual(placed[3].bounds, NativeRect(1720, 0, 200, 100))
        self.assertEqual(placed[4].bounds, NativeRect(1920, 0, 1920, 1080))
        self.assertIsNone(placed[4].title)


class FakeIPC:
    def __init__(self) -> None:
        self.control = "active"
        self.focused = 0
        self.windows = [window(0), window(1, (100, 0))]
        self.pointer = (2000.0, 10.0)
        self.failure: Exception | None = None

    def _check(self) -> None:
        if self.failure is not None:
            raise self.failure

    def remote_input(self) -> str:
        self._check()
        return self.control

    def state(self) -> dict:
        return {
            "windows": self.windows,
            "outputs": [view("eDP-1"), view("HDMI-A-1", (0, 9000))],
        }

    def focused_id(self):
        return self.focused

    def cursor(self):
        return self.pointer


class FakeScreen:
    def __init__(self) -> None:
        self.ipc = FakeIPC()
        self.outputs = [LAPTOP, MONITOR]
        self.captured: list[str] = []
        self.failure: Exception | None = None
        self.closed = False

    def layout(self):
        if self.failure is not None:
            raise self.failure
        return layout_from(self.outputs)

    def capture_output(self, name: str):
        self.captured.append(name)
        return Image.new("RGB", (1920, 1080), "red" if name == "eDP-1" else "blue")

    def close(self) -> None:
        self.closed = True


class DriftwmVisualNativeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.opened: list[FakeScreen] = []
        self.native = DriftwmVisualNative(env={}, open_screen=self.open)

    def open(self, _env) -> FakeScreen:
        self.opened.append(FakeScreen())
        return self.opened[-1]

    @property
    def screen(self) -> FakeScreen:
        self.native.provider_generation()
        return self.opened[-1]

    def reason(self, call) -> str:
        with self.assertRaises(X11Unavailable) as raised:
            call()
        return raised.exception.reason

    def capture(self, **more):
        return self.native.capture(
            absolute_deadline_monotonic_ns=deadline(), media_type="image/png", **more
        )

    def roots(self):
        return self.native.enumerate_roots(
            absolute_deadline_monotonic_ns=deadline(), include_transient=True, pid=None
        )

    def test_capture_joins_the_monitors(self):
        import io

        shot = self.capture()
        image = Image.open(io.BytesIO(shot.image_bytes)).convert("RGB")
        self.assertEqual(image.size, (3840, 1080))
        self.assertEqual(image.getpixel((1919, 5)), (255, 0, 0))
        self.assertEqual(image.getpixel((1920, 5)), (0, 0, 255))
        self.assertEqual(shot.cursor_position, (2000, 10))
        self.assertEqual(shot.focused_window.surface_identity, "driftwm:window:1")

    def test_a_window_capture_reads_only_its_monitor(self):
        shot = self.capture(surface_id=1)
        self.assertEqual(shot.bounds, NativeRect(560, 240, 800, 600))
        self.assertEqual(self.screen.captured, ["eDP-1"])

    def test_nothing_is_seen_while_off_and_pausing_still_shows(self):
        ipc = self.screen.ipc
        ipc.control = "off"
        points = {"absolute_deadline_monotonic_ns": deadline(), "surface_id": 1, "points": ()}
        self.assertEqual(self.reason(self.capture), "remote_input_off")
        self.assertEqual(self.reason(self.roots), "remote_input_off")
        self.assertEqual(
            self.reason(lambda: self.native.preflight_window(**points)), "remote_input_off"
        )
        self.assertEqual(self.reason(self.native.require_control), "remote_input_off")
        self.assertEqual(self.screen.captured, [])
        ipc.control = "paused"
        self.capture()
        self.assertEqual(self.reason(self.native.require_control), "paused_by_user")

    def test_roots_and_their_identities(self):
        roots = self.roots()
        self.assertEqual(
            [(root.kind, root.surface_identity) for root in roots],
            [
                (RootKind.DESKTOP, "driftwm:desktop:0"),
                (RootKind.DISPLAY, "driftwm:display:eDP-1"),
                (RootKind.DISPLAY, "driftwm:display:HDMI-A-1"),
                (RootKind.WINDOW, "driftwm:window:2"),
                (RootKind.WINDOW, "driftwm:window:1"),
            ],
        )
        self.assertEqual(roots[-1].pid, os.getpid())

    def test_a_covered_point_is_occluded(self):
        facts = self.native.preflight_window(
            absolute_deadline_monotonic_ns=deadline(),
            surface_id=2,
            points=((700, 500), (1400, 500), (5, 5)),
        )
        self.assertEqual([hit.occluded for hit in facts.points], [True, False, False])
        self.assertEqual([hit.hit_surface_id for hit in facts.points], [1, 2, None])
        self.assertEqual(facts.focus_surface_id, 1)

    def test_a_lost_compositor_is_reconnected_as_a_new_generation(self):
        self.assertEqual(self.native.provider_generation(), 1)
        first = self.screen
        first.failure = WaylandError("gone")
        self.assertEqual(self.reason(self.capture), "driftwm_connection_unavailable")
        self.assertTrue(first.closed)
        self.assertEqual(
            self.reason(lambda: self.capture(expected_provider_generation=1)),
            "provider_generation_changed",
        )
        self.assertEqual(self.native.provider_generation(), 2)

    def test_an_unplugged_monitor_is_not_found(self):
        self.screen.outputs = [LAPTOP]
        self.assertEqual(
            self.reason(lambda: self.capture(display_id="HDMI-A-1")), "display_not_found"
        )

    def test_a_driftwm_without_remote_input_is_reported(self):
        self.screen.ipc.failure = DriftwmError("unknown variant `RemoteInput`")
        facts = self.native.capabilities()
        self.assertFalse(facts.capture_ready)
        self.assertEqual(facts.reason, "driftwm_remote_input_unsupported")


if __name__ == "__main__":
    unittest.main()
