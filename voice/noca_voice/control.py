# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Who may act, and when.

The desktop, or noca-control, owns the switch (off, active, paused). This adds the task: every action
belongs to one task, and stopping makes everything still under way refused.
"""

import threading
import time
from collections.abc import Callable
from typing import Protocol


class Refused(Exception):
    """An action must not happen. The message is written for the agent."""


class Switch(Protocol):
    def state(self) -> str: ...
    def start(self) -> None: ...
    def stop(self) -> None: ...


class Control:
    def __init__(self, switch: Switch, *, resume_wait: float = 120.0, sleep: Callable[[float], None] = time.sleep) -> None:
        self._switch, self._resume_wait, self._sleep = switch, resume_wait, sleep
        self._lock = threading.Lock()
        self._task = 0
        self._running = False

    @property
    def working(self) -> bool:
        return self._running

    def begin(self) -> str | None:
        """Take control for a new task. Returns why not, in words to speak."""
        with self._lock:
            state = self._switch.state()
            if state == "paused":
                return "I am paused. Press mod control R to let me go on, or say my name and stop to end it."
            if self._running:
                return "I am still working. Say my name and stop to end it."
            if state != "active":
                try:
                    self._switch.start()
                except Exception as error:
                    # noca-control says why. driftwm only refuses for a lock.
                    why = getattr(error, "for_user", "")
                    return f"I cannot use the screen: {why}." if why else "I cannot use the screen while it is locked."
                if self._switch.state() != "active":
                    return "I could not take control of the screen."
            self._task += 1
            self._running = True
            return None

    def end(self) -> bool:
        """Give control back. True if a task was running."""
        with self._lock:
            was, self._running = self._running, False
            self._task += 1
            self._switch.stop()
            return was

    def current(self) -> int:
        return self._task

    def lost(self) -> bool:
        """The user stopped control while a task was running."""
        return self._running and self._switch.state() == "off"

    def paused(self) -> bool:
        return self._switch.state() == "paused"

    def check(self, task: int) -> None:
        """Return when this task may act. A pause is waited out, up to a limit."""
        waited = 0.0
        while True:
            if not self._running or task != self._task:
                raise Refused("The user stopped this task. Do nothing more.")
            state = self._switch.state()
            if state == "active":
                return
            if state != "paused":
                raise Refused("The user took control away. Do nothing more.")
            if waited >= self._resume_wait:
                raise Refused("The user paused you and has not resumed. End the task and say so.")
            self._sleep(0.25)
            waited += 0.25
