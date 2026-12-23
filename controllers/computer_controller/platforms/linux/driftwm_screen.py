# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The monitors of a driftwm session, and driftwm's own socket."""

from __future__ import annotations

from collections.abc import Mapping

from computer_controller.platforms.linux.driftwm_ipc import DriftwmError, DriftwmIPC, ipc_path
from computer_controller.platforms.linux.screen.wayland import (
    ScreenLayout,
    ScreenOutput,
    WaylandScreen,
    _Output,
    _upright,
    layout_from,
)
from computer_controller.platforms.linux.wayland_client import WaylandError


class DriftwmScreen(WaylandScreen):
    """A Wayland and an IPC connection to one driftwm. Not thread-safe."""

    def __init__(self, env: Mapping[str, str], *, connection=None, ipc=None) -> None:
        super().__init__(env, connection=connection)
        try:
            self.ipc = ipc or DriftwmIPC(self._existing(ipc_path(env)))
        except (DriftwmError, WaylandError):
            self.connection.close()
            raise

    def close(self) -> None:
        super().close()
        self.ipc.close()


__all__ = [
    "DriftwmScreen",
    "ScreenLayout",
    "ScreenOutput",
    "_Output",
    "_upright",
    "layout_from",
]
