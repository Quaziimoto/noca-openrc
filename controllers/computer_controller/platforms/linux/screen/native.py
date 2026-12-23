# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Capture, geometry and window facts of the user's own session.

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
from computer_controller.platforms.linux.screen.wayland import ScreenLayout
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

PAUSED = "paused_by_user"
OFF = "remote_input_off"


class ScreenError(RuntimeError):
    """The compositor did not answer, or answered something unexpected."""


@dataclass(frozen=True)
class PlacedWindow:
    """A window and the part of it that one monitor shows, in root pixels.

    ``bounds`` is None when the compositor does not say where the window is.
    """

    window_id: int
    title: str | None
    app_id: str | None
    pid: int | None
    bounds: NativeRect | None
    visible: bool
    focused: bool


class ScreenVisualNative:
    """What every backend shares. A subclass says how to ask its compositor."""

    provider: str
    prefix: str
    capture_backend = "wlr-screencopy"
    # Whether a window id is never given to a second window. Then a window whose
    # process is unknown can still be recognised.
    lasting_ids = False
    errors: tuple[type[Exception], ...] = (WaylandError, ScreenError)

    def __init__(
        self,
        *,
        env: Mapping[str, str] | None = None,
        open_screen,
        clock=time.monotonic_ns,
    ) -> None:
        self._env = dict(os.environ if env is None else env)
        self._open_screen = open_screen
        self._clock = clock
        self._lock = threading.RLock()
        self._screen = None
        self._generation = 0
        self._closed = False

    # What a backend provides. ``screen`` is what ``open_screen`` returned.

    def _control(self, screen) -> str:
        """``off``, ``active`` or ``paused``."""
        raise NotImplementedError

    def _windows(self, screen, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        """Every window from the lowest to the topmost."""
        raise NotImplementedError

    def _pointer(self, screen) -> tuple[float, float] | None:
        """The pointer in the output layout, or None where nobody can tell."""
        raise NotImplementedError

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
                raise X11Unavailable(f"{self.prefix}_connection_closed")
            try:
                if self._screen is None:
                    self._screen = self._open_screen(self._env)
                    self._generation += 1
                return operation(self._screen)
            except self.errors as exc:
                self._drop()
                raise X11Unavailable(f"{self.prefix}_connection_unavailable") from exc

    def remote_input(self) -> str:
        return self._call(self._control)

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
            "wayland_backend": self.prefix,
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
                    reason = f"{self.prefix}_remote_input_unsupported"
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
            position = self._cursor(layout, self._geometry(layout).transform)
        if position is None:
            raise X11Unavailable("pointer_position_unknown")
        return position

    def _cursor(
        self, layout: ScreenLayout, transform: X11CoordinateTransform
    ) -> tuple[int, int] | None:
        point = self._call(self._pointer)
        if point is None:
            return None
        return transform.root_to_desktop(*layout.root_point(*point))

    # Windows

    def _roots(self, layout: ScreenLayout, transform: X11CoordinateTransform) -> list[NativeRoot]:
        """Windows from the lowest to the topmost."""
        windows = self._call(lambda screen: self._windows(screen, layout))
        return [self._root(window, transform) for window in windows]

    def _root(self, window: PlacedWindow, transform: X11CoordinateTransform) -> NativeRoot:
        # Some compositors count from 0, and an id must be positive here.
        surface_id = window.window_id + 1
        generation = X11VisualNative._process_generation(window.pid)
        return NativeRoot(
            provider_identity=f"{self.prefix}-window:{surface_id}",
            surface_identity=f"{self.prefix}:window:{surface_id}",
            surface_id=surface_id,
            kind=RootKind.WINDOW,
            title=None if window.title is None else window.title[:4096],
            app_name=None if window.app_id is None else window.app_id[:1024],
            pid=None if generation is None else window.pid,
            process_generation=generation,
            bounds=(
                None if window.bounds is None else transform.root_rect_to_desktop(window.bounds)
            ),
            active=window.focused,
            focused=window.focused,
            visible=window.visible,
            minimized=False,
            transient=False,
        )

    def _screen_root(
        self, kind: RootKind, name: str, bounds: NativeRect, active: bool
    ) -> NativeRoot:
        return NativeRoot(
            provider_identity=f"{self.prefix}-{kind.value}:{name}",
            surface_identity=f"{self.prefix}:{kind.value}:{name}",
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
                        if item.visible and item.bounds is not None and item.bounds.contains(x, y)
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
                if root.focused
                and root.visible
                and (self.lasting_ids or root.process_generation is not None)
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
                if root.bounds is None:
                    raise X11Unavailable("window_position_unknown")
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


__all__ = ["OFF", "PAUSED", "PlacedWindow", "ScreenError", "ScreenVisualNative"]
