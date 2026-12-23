# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Capture, geometry and window facts of the user's driftwm session.

Meets the interface of :class:`X11VisualNative` and shares its data types, so
the visual adapter works with either.
"""

from __future__ import annotations

import os
import threading
import time
from collections.abc import Mapping
from dataclasses import dataclass
from io import BytesIO

from PIL import Image

from computer_controller.contracts.scalars import RootKind
from computer_controller.platforms.linux.driftwm_ipc import DriftwmError
from computer_controller.platforms.linux.driftwm_screen import (
    DriftwmScreen,
    ScreenLayout,
    ScreenOutput,
)
from computer_controller.platforms.linux.wayland_client import WaylandError
from computer_controller.platforms.linux.x11 import (
    NativeCapture,
    NativeDisplay,
    NativePointHit,
    NativeRect,
    NativeRoot,
    NativeScreenGeometry,
    NativeWindowPreflight,
    X11CapabilitySnapshot,
    X11CoordinateTransform,
    X11Unavailable,
    X11VisualNative,
    _timestamp,
)

DRIFTWM_PROVIDER = "linux-driftwm"
DRIFTWM_SURFACE_PREFIX = "driftwm"
PAUSED = "paused_by_user"
OFF = "remote_input_off"
_UNAVAILABLE = "driftwm_connection_unavailable"
_UNSUPPORTED = "driftwm_remote_input_unsupported"


@dataclass(frozen=True)
class PlacedWindow:
    """A window and the part of it that one monitor shows, in root pixels."""

    window_id: int
    title: str | None
    app_id: str | None
    pid: int | None
    bounds: NativeRect
    visible: bool
    focused: bool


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


class DriftwmVisualNative:
    provider = DRIFTWM_PROVIDER
    capture_backend = "wlr-screencopy"

    def __init__(
        self,
        *,
        env: Mapping[str, str] | None = None,
        open_screen=DriftwmScreen,
        clock=time.monotonic_ns,
    ) -> None:
        self._env = dict(os.environ if env is None else env)
        self._open_screen = open_screen
        self._clock = clock
        self._lock = threading.RLock()
        self._screen: DriftwmScreen | None = None
        self._generation = 0
        self._closed = False

    # Connection and state

    def close(self) -> None:
        with self._lock:
            self._closed = True
            self._drop()

    def _drop(self) -> None:
        screen, self._screen = self._screen, None
        if screen is not None:
            screen.close()

    def _call(self, operation):
        """Run ``operation(screen)``. A lost connection is opened anew next time."""
        with self._lock:
            if self._closed:
                raise X11Unavailable("driftwm_connection_closed")
            try:
                if self._screen is None:
                    self._screen = self._open_screen(self._env)
                    self._generation += 1
                return operation(self._screen)
            except (WaylandError, DriftwmError) as exc:
                self._drop()
                raise X11Unavailable(_UNAVAILABLE) from exc

    def remote_input(self) -> str:
        return self._call(lambda screen: screen.ipc.remote_input())

    def require_control(self) -> None:
        """Raise unless the user lets NOCA use the mouse and keyboard now."""
        state = self.remote_input()
        if state != "active":
            raise X11Unavailable(PAUSED if state == "paused" else OFF)

    def _require_shared(self) -> None:
        # Without the frame round the screen nobody may be looking at it.
        if self.remote_input() == "off":
            raise X11Unavailable(OFF)

    def capabilities(self) -> X11CapabilitySnapshot:
        details: dict[str, object] = {
            "session_type": "wayland",
            "coordinate_unit": "physical_pixels",
            "desktop_origin": "primary_display_top_left",
            "wayland_backend": "driftwm",
        }
        reason = None
        with self._lock:
            try:
                self._call(lambda screen: screen.layout())
            except X11Unavailable as exc:
                reason = exc.reason
            else:
                try:
                    details["remote_input"] = self.remote_input()
                except X11Unavailable:
                    reason = _UNSUPPORTED
            details["provider_generation"] = self._generation
        if reason is not None:
            details["unavailable_reason"] = reason
        ready = reason is None
        return X11CapabilitySnapshot(
            session_type="wayland",
            capture_ready=ready,
            geometry_ready=ready,
            roots_ready=ready,
            preflight_ready=ready,
            xtest_ready=ready,
            reason=reason,
            platform_details=details,
        )

    def provider_generation(self) -> int:
        with self._lock:
            self._call(lambda screen: None)
            return self._generation

    def _checkpoint(self, deadline_ns: int) -> None:
        if self._clock() >= deadline_ns:
            raise X11Unavailable("native_deadline_exceeded")

    # Geometry

    def _layout(self, deadline_ns: int, expected_generation: int | None = None) -> ScreenLayout:
        self._checkpoint(deadline_ns)
        layout = self._call(lambda screen: screen.layout())
        if expected_generation is not None and expected_generation != self._generation:
            raise X11Unavailable("provider_generation_changed")
        return layout

    @staticmethod
    def _geometry(layout: ScreenLayout) -> NativeScreenGeometry:
        origin_x, origin_y, _, _ = layout.root_rect(layout.primary)
        transform = X11CoordinateTransform(
            root_origin_desktop_x=-origin_x,
            root_origin_desktop_y=-origin_y,
            root_width=layout.width,
            root_height=layout.height,
        )
        return NativeScreenGeometry(
            virtual_bounds=transform.root_bounds_desktop,
            displays=tuple(
                NativeDisplay(
                    display_id=item.name,
                    bounds=transform.root_rect_to_desktop(NativeRect(*layout.root_rect(item))),
                    scale=item.scale,
                    primary=item is layout.primary,
                )
                for item in layout.outputs
            ),
            transform=transform,
        )

    def screen_geometry(
        self,
        absolute_deadline_monotonic_ns: int,
        *,
        expected_provider_generation: int | None = None,
    ) -> NativeScreenGeometry:
        with self._lock:
            return self._geometry(
                self._layout(absolute_deadline_monotonic_ns, expected_provider_generation)
            )

    def coordinate_transform(self, absolute_deadline_monotonic_ns: int) -> X11CoordinateTransform:
        return self.screen_geometry(absolute_deadline_monotonic_ns).transform

    def cursor_position(self, absolute_deadline_monotonic_ns: int) -> tuple[int, int]:
        with self._lock:
            layout = self._layout(absolute_deadline_monotonic_ns)
            return self._cursor(layout, self._geometry(layout).transform)

    def _cursor(self, layout: ScreenLayout, transform: X11CoordinateTransform) -> tuple[int, int]:
        point = self._call(lambda screen: screen.ipc.cursor())
        return transform.root_to_desktop(*layout.root_point(*point))

    # Windows

    def _roots(self, layout: ScreenLayout, transform: X11CoordinateTransform) -> list[NativeRoot]:
        """Windows from the lowest to the topmost."""
        state, focused = self._call(
            lambda screen: (screen.ipc.state(), screen.ipc.focused_id())
        )
        return [
            self._root(window, transform) for window in place_windows(state, layout, focused)
        ]

    @staticmethod
    def _root(window: PlacedWindow, transform: X11CoordinateTransform) -> NativeRoot:
        # driftwm counts from 0, and an id must be positive here.
        surface_id = window.window_id + 1
        generation = X11VisualNative._process_generation(window.pid)
        return NativeRoot(
            provider_identity=f"driftwm-window:{surface_id}",
            surface_identity=f"driftwm:window:{surface_id}",
            surface_id=surface_id,
            kind=RootKind.WINDOW,
            title=None if window.title is None else window.title[:4096],
            app_name=None if window.app_id is None else window.app_id[:1024],
            pid=None if generation is None else window.pid,
            process_generation=generation,
            bounds=transform.root_rect_to_desktop(window.bounds),
            active=window.focused,
            focused=window.focused,
            visible=window.visible,
            minimized=False,
            transient=False,
        )

    @staticmethod
    def _screen_root(kind: RootKind, name: str, bounds: NativeRect, active: bool) -> NativeRoot:
        return NativeRoot(
            provider_identity=f"driftwm-{kind.value}:{name}",
            surface_identity=f"driftwm:{kind.value}:{name}",
            surface_id=None,
            kind=kind,
            title=None,
            app_name=None,
            pid=None,
            process_generation=None,
            bounds=bounds,
            active=active,
            focused=False,
            visible=True,
            minimized=False,
            transient=False,
        )

    def enumerate_roots(
        self, *, absolute_deadline_monotonic_ns: int, include_transient: bool, pid: int | None
    ) -> tuple[NativeRoot, ...]:
        return self.enumerate_roots_with_generation(
            absolute_deadline_monotonic_ns=absolute_deadline_monotonic_ns,
            include_transient=include_transient,
            pid=pid,
        )[1]

    def enumerate_roots_with_generation(
        self, *, absolute_deadline_monotonic_ns: int, include_transient: bool, pid: int | None
    ) -> tuple[int, tuple[NativeRoot, ...]]:
        del include_transient
        with self._lock:
            self._require_shared()
            layout = self._layout(absolute_deadline_monotonic_ns)
            geometry = self._geometry(layout)
            roots = []
            if pid is None:
                roots.append(
                    self._screen_root(RootKind.DESKTOP, "0", geometry.virtual_bounds, True)
                )
                roots.extend(
                    self._screen_root(RootKind.DISPLAY, item.display_id, item.bounds, item.primary)
                    for item in geometry.displays
                )
            roots.extend(
                root
                for root in self._roots(layout, geometry.transform)
                if pid is None or root.pid == pid
            )
            self._checkpoint(absolute_deadline_monotonic_ns)
            return self._generation, tuple(roots)

    @staticmethod
    def _find(roots: list[NativeRoot], surface_id: int, pid, generation) -> NativeRoot | None:
        root = next((item for item in roots if item.surface_id == surface_id), None)
        if root is not None:
            X11VisualNative._require_process_generation(
                root, expected_pid=pid, expected_process_generation=generation
            )
        return root

    def preflight_window(
        self,
        *,
        absolute_deadline_monotonic_ns: int,
        surface_id: int,
        points: tuple[tuple[int, int], ...],
        expected_provider_generation: int | None = None,
        expected_pid: int | None = None,
        expected_process_generation: int | None = None,
    ) -> NativeWindowPreflight:
        with self._lock:
            self._require_shared()
            layout = self._layout(absolute_deadline_monotonic_ns, expected_provider_generation)
            roots = self._roots(layout, self._geometry(layout).transform)
            root = self._find(roots, surface_id, expected_pid, expected_process_generation)
            focused = next((item.surface_id for item in roots if item.focused), None)
            hits = []
            for x, y in points:
                hit = next(
                    (
                        item
                        for item in reversed(roots)
                        if item.visible and item.bounds.contains(x, y)
                    ),
                    None,
                )
                occluded = hit is not None and hit.surface_id != surface_id
                hits.append(
                    NativePointHit(
                        x=x,
                        y=y,
                        hit_surface_id=None if hit is None else hit.surface_id,
                        occluded=occluded,
                        occluder_class=RootKind.WINDOW.value if occluded else None,
                    )
                )
            self._checkpoint(absolute_deadline_monotonic_ns)
            return NativeWindowPreflight(
                root=root,
                active_surface_id=focused,
                focus_surface_id=focused,
                points=tuple(hits),
            )

    # Capture

    def _focused_root(
        self, layout: ScreenLayout, transform: X11CoordinateTransform
    ) -> NativeRoot | None:
        return next(
            (
                root
                for root in self._roots(layout, transform)
                if root.focused and root.visible and root.process_generation is not None
            ),
            None,
        )

    def capture(
        self,
        *,
        absolute_deadline_monotonic_ns: int,
        media_type: str,
        display_id: str | None = None,
        surface_id: int | None = None,
        expected_provider_generation: int | None = None,
        expected_pid: int | None = None,
        expected_process_generation: int | None = None,
    ) -> NativeCapture:
        if media_type not in {"image/png", "image/jpeg"}:
            raise X11Unavailable("capture_media_type_unsupported")
        with self._lock:
            self._require_shared()
            layout = self._layout(absolute_deadline_monotonic_ns, expected_provider_generation)
            geometry = self._geometry(layout)
            transform = geometry.transform
            display = None
            if display_id is not None:
                display = next(
                    (item for item in geometry.displays if item.display_id == display_id), None
                )
                if display is None:
                    raise X11Unavailable("display_not_found")
                bounds = display.bounds
            elif surface_id is not None:
                root = self._find(
                    self._roots(layout, transform),
                    surface_id,
                    expected_pid,
                    expected_process_generation,
                )
                if root is None:
                    raise X11Unavailable("root_not_found")
                if not root.visible:
                    raise X11Unavailable("root_not_visible")
                bounds = root.bounds
            else:
                bounds = geometry.virtual_bounds
            focused = self._focused_root(layout, transform)
            box = transform.desktop_crop_box(bounds)
            image = self._picture(layout, box)
            cursor = self._cursor(layout, transform)
            if focused != self._focused_root(layout, transform):
                focused = None
            output = BytesIO()
            if media_type == "image/png":
                image.save(output, format="PNG", compress_level=3)
            else:
                image.save(output, format="JPEG", quality=90)
            self._checkpoint(absolute_deadline_monotonic_ns)
            return NativeCapture(
                image_bytes=output.getvalue(),
                media_type=media_type,
                bounds=bounds,
                scale=1.0 if display is None else display.scale,
                display_id=None if display is None else display.display_id,
                cursor_position=cursor,
                captured_at=_timestamp(),
                focused_window=focused,
            )

    def _picture(self, layout: ScreenLayout, box: tuple[int, int, int, int]) -> Image.Image:
        """The pixels in ``box``. Space that no monitor shows is black."""
        left, top, right, bottom = box
        picture = Image.new("RGB", (right - left, bottom - top))
        for output in layout.outputs:
            x, y, width, height = layout.root_rect(output)
            if x >= right or y >= bottom or x + width <= left or y + height <= top:
                continue
            image = self._call(
                lambda screen, name=output.name: screen.capture_output(name)
            )
            if image.size != (width, height):
                image = image.resize((width, height), Image.Resampling.LANCZOS)
            picture.paste(image, (x - left, y - top))
        return picture


__all__ = [
    "DRIFTWM_PROVIDER",
    "DRIFTWM_SURFACE_PREFIX",
    "DriftwmVisualNative",
    "PlacedWindow",
    "place_windows",
]
