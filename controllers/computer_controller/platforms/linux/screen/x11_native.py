# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The user's own X11 session, seen only while noca-control shows its frame."""

from __future__ import annotations

import os
from collections.abc import Mapping

from computer_controller.platforms.linux.screen.control_client import (
    ControlClient,
    ControlError,
    control_path,
)
from computer_controller.platforms.linux.screen.native import OFF, PAUSED
from computer_controller.platforms.linux.x11 import X11Unavailable, X11VisualNative


class X11ScreenNative(X11VisualNative):
    prefix = "x11"

    def __init__(self, *, env: Mapping[str, str] | None = None, control=None, **more) -> None:
        env = dict(os.environ if env is None else env)
        self._control = control or ControlClient(control_path(env))
        super().__init__(env=env, **more)

    def close(self) -> None:
        super().close()
        self._control.close()

    def remote_input(self) -> str:
        try:
            return self._control.state()
        except ControlError as exc:
            raise X11Unavailable("noca_control_unavailable") from exc

    def require_control(self) -> None:
        """Raise unless the user lets NOCA use the mouse and keyboard now."""
        state = self.remote_input()
        if state != "active":
            raise X11Unavailable(PAUSED if state == "paused" else OFF)

    def _require_shared(self) -> None:
        if self.remote_input() == "off":
            raise X11Unavailable(OFF)

    def capture(self, **request):
        self._require_shared()
        return super().capture(**request)

    def enumerate_roots_with_generation(self, **request):
        self._require_shared()
        return super().enumerate_roots_with_generation(**request)

    def preflight_window(self, **request):
        self._require_shared()
        return super().preflight_window(**request)


__all__ = ["X11ScreenNative"]
