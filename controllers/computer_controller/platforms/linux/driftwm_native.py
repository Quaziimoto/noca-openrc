# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Windows and pointer of the user's driftwm session, which guards itself."""

from __future__ import annotations

from computer_controller.platforms.linux.driftwm_ipc import DriftwmError
from computer_controller.platforms.linux.driftwm_screen import (
    DriftwmScreen,
    ScreenLayout,
    ScreenOutput,
)
from computer_controller.platforms.linux.screen.native import PlacedWindow, ScreenVisualNative
from computer_controller.platforms.linux.wayland_client import WaylandError
from computer_controller.platforms.linux.x11 import NativeRect

DRIFTWM_PROVIDER = "linux-driftwm"
DRIFTWM_SURFACE_PREFIX = "driftwm"


def place_windows(
    state: dict, layout: ScreenLayout, focused: int | None
) -> tuple[PlacedWindow, ...]:
    """Every window from the lowest to the topmost."""
    outputs = {item.name: item for item in layout.outputs}
    views = [
        (outputs[view["name"]], view["camera"], view["zoom"])
        for view in state.get("outputs", [])
        if view["name"] in outputs
    ]

    def on_screen(output: ScreenOutput, center_x, center_y, width, height) -> NativeRect | None:
        """Clip a box given in the logical pixels of a monitor to that monitor."""
        left = max(center_x - width / 2, 0)
        top = max(center_y - height / 2, 0)
        right = min(center_x + width / 2, output.logical_width)
        bottom = min(center_y + height / 2, output.logical_height)
        x, y, _, _ = layout.root_rect(output)
        x1, y1 = x + round(left * layout.scale), y + round(top * layout.scale)
        x2, y2 = x + round(right * layout.scale), y + round(bottom * layout.scale)
        return NativeRect(x1, y1, x2 - x1, y2 - y1) if x2 > x1 and y2 > y1 else None

    def placed(entry: dict, bounds: NativeRect | None) -> PlacedWindow:
        window_id = int(entry["id"])
        return PlacedWindow(
            window_id=window_id,
            title=(entry.get("title") or None),
            app_id=(entry.get("app_id") or None),
            pid=entry.get("pid"),
            bounds=bounds or NativeRect(0, 0, 1, 1),
            visible=bounds is not None,
            focused=window_id == focused,
        )

    windows = []
    for entry in state.get("windows", []):
        if entry.get("suspended"):
            continue
        (x, y), (width, height) = entry["position"], entry["size"]
        shown = [
            bounds
            for output, camera, zoom in views
            if (
                bounds := on_screen(
                    output,
                    (x - camera[0]) * zoom + output.logical_width / 2,
                    (camera[1] - y) * zoom + output.logical_height / 2,
                    width * zoom,
                    height * zoom,
                )
            )
        ]
        largest = max(shown, key=lambda item: item.width * item.height, default=None)
        windows.append(placed(entry, largest))
    # driftwm lists the focused window first, whatever its place in the stack.
    windows.sort(key=lambda item: item.focused)
    for entry in state.get("pinned", []):
        output = outputs.get(entry["output"])
        if output is None:
            continue
        (x, y), (width, height) = entry["position"], entry["size"]
        center = (output.logical_width / 2 + x, output.logical_height / 2 - y)
        windows.append(placed(entry, on_screen(output, *center, width, height)))
    for entry in state.get("fullscreen", []):
        output = outputs.get(entry["output"])
        if output is not None:
            windows.append(placed(entry, NativeRect(*layout.root_rect(output))))
    return tuple(windows)


class DriftwmVisualNative(ScreenVisualNative):
    provider = DRIFTWM_PROVIDER
    prefix = DRIFTWM_SURFACE_PREFIX
    errors = (WaylandError, DriftwmError)

    def __init__(self, *, open_screen=DriftwmScreen, **more) -> None:
        super().__init__(open_screen=open_screen, **more)

    def _control(self, screen) -> str:
        return screen.ipc.remote_input()

    def _windows(self, screen, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        return place_windows(screen.ipc.state(), layout, screen.ipc.focused_id())

    def _pointer(self, screen) -> tuple[float, float]:
        return screen.ipc.cursor()


__all__ = [
    "DRIFTWM_PROVIDER",
    "DRIFTWM_SURFACE_PREFIX",
    "DriftwmVisualNative",
    "PlacedWindow",
    "place_windows",
]
