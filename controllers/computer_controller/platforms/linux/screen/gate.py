# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Whether the agent may use the mouse and keyboard, and who says so.

driftwm decides this itself. Everywhere else this does, with the same rules:
it starts off, the user's hand pauses it, and only the user's hand resumes it.
"""

from __future__ import annotations

import contextlib
import threading
from collections.abc import Callable

OFF, ACTIVE, PAUSED = "off", "active", "paused"


class GateRefused(RuntimeError):
    """Control was not given. The message is for the user."""


class Gate:
    """``release`` lets go of everything the agent holds, on every way out of
    ``active``. ``blocked`` says why control is impossible now, or None."""

    def __init__(
        self,
        *,
        release: Callable[[], None] = lambda: None,
        blocked: Callable[[], str | None] = lambda: None,
        changed: Callable[[str], None] = lambda state: None,
    ) -> None:
        self._release, self._blocked, self._changed = release, blocked, changed
        self._lock = threading.RLock()
        self._state = OFF
        self._reason = "not started"

    @property
    def state(self) -> str:
        # Read without the lock: a waiting action must see a pause at once.
        return self._state

    @property
    def reason(self) -> str:
        """Why the state is what it is."""
        return self._reason

    def start(self) -> None:
        with self._lock:
            if self._state == PAUSED:
                raise GateRefused("the user paused it; only the user's shortcut continues it")
            obstacle = self._blocked()
            if obstacle is not None:
                raise GateRefused(obstacle)
            self._set(ACTIVE, "started")

    def pause(self, reason: str) -> None:
        with self._lock:
            if self._state == ACTIVE:
                self._set(PAUSED, reason)

    def resume(self) -> None:
        """Only the user's shortcut calls this. It is not offered to programs."""
        with self._lock:
            if self._state != PAUSED:
                return
            obstacle = self._blocked()
            if obstacle is None:
                with contextlib.suppress(GateRefused):
                    self._set(ACTIVE, "resumed")
            else:
                self._set(OFF, obstacle)

    def stop(self, reason: str) -> None:
        with self._lock:
            if self._state != OFF:
                self._set(OFF, reason)

    def _set(self, state: str, reason: str) -> None:
        was = self._state
        if state == ACTIVE:
            # The frame comes first: no control without it.
            try:
                self._changed(state)
            except Exception as error:
                self._state, self._reason = OFF, f"the frame round the screen cannot be shown ({error})"
                raise GateRefused(self._reason) from error
        self._state, self._reason = state, reason
        if state != ACTIVE:
            try:
                if was == ACTIVE:
                    self._release()
            finally:
                self._changed(state)


__all__ = ["ACTIVE", "Gate", "GateRefused", "OFF", "PAUSED"]
