# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Sends the adapter's actions to driftwm while the user allows it."""

from __future__ import annotations

from computer_controller.platforms.linux.driftwm_native import DriftwmVisualNative
from computer_controller.platforms.linux.visual import XTestInputExecutor
from computer_controller.platforms.linux.x11 import X11Unavailable

DRIFTWM_INPUT_BACKEND = "driftwm"


class DriftwmInputExecutor(XTestInputExecutor):
    """Says that the user has control, whether before an action or during it."""

    backend = DRIFTWM_INPUT_BACKEND
    _native: DriftwmVisualNative

    def dispatch_pointer(self, session, request, trace) -> None:
        self._controlled(super().dispatch_pointer, session, request, trace)

    def dispatch_keyboard(self, session, request, trace) -> None:
        self._controlled(super().dispatch_keyboard, session, request, trace)

    def _controlled(self, dispatch, session, request, trace) -> None:
        self._native.require_control()
        try:
            dispatch(session, request, trace)
        finally:
            # driftwm drops what arrives after a takeover without an error.
            try:
                self._native.require_control()
            except X11Unavailable as exc:
                trace.native_error_category = exc.reason
                raise


__all__ = ["DRIFTWM_INPUT_BACKEND", "DriftwmInputExecutor"]
