# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Turn microphone samples into events. Samples are never written anywhere."""

import threading
from collections import deque
from collections.abc import Callable
from typing import Protocol

import numpy as np

from .wake import WakePhrase, is_stop, sounds_unfinished

RATE = 16000
BLOCK = 512
_LOOKBACK = int(1.9 * RATE)
# A pause this long is looked at. What was said so far decides how long to wait for more.
_PAUSE_CHECK = 0.7
_PAUSE_ENDS = 1.7
_PAUSE_UNFINISHED = 3.5
_LONGEST = 60.0
_COMMAND_WAIT = 8.0


class Speech(Protocol):
    def spotted(self, block: np.ndarray) -> bool: ...
    def speaking(self, block: np.ndarray) -> bool: ...
    def text(self, samples: np.ndarray) -> str: ...


def _patience(text: str) -> float:
    if is_stop(text):
        return 0.0
    return _PAUSE_UNFINISHED if sounds_unfinished(text) else _PAUSE_ENDS


class Listener:
    """Feed it blocks from one thread; `events` is called from that thread.

    Events: ("wake", ""), ("hearing", text so far), ("command", text), ("missed", "")
    and ("answer", text or None).
    """

    def __init__(self, speech: Speech, phrase: WakePhrase, events: Callable[[str, str | None], None]) -> None:
        self._speech, self._phrase, self._events = speech, phrase, events
        self._recent: deque[np.ndarray] = deque(maxlen=_LOOKBACK // BLOCK)
        self._lock = threading.Lock()
        self._answer_wait: float | None = None
        self._reset()

    def _reset(self) -> None:
        self._mode = "idle"
        self._recorded: list[np.ndarray] = []
        self._confirmed = self._heard = False
        self._silence = self._elapsed = 0.0
        self._so_far: str | None = None  # Recognised in the current pause.

    def expect_answer(self, seconds: float) -> None:
        """Take the next sentence as an answer, without the wake phrase."""
        with self._lock:
            self._answer_wait = seconds

    def cancel_answer(self) -> None:
        with self._lock:
            self._answer_wait = None
            if self._mode == "answer":
                self._reset()

    def feed(self, block: np.ndarray) -> None:
        with self._lock:
            events = self._feed(block)
        for event in events:
            self._events(*event)

    def _feed(self, block: np.ndarray) -> list[tuple[str, str | None]]:
        spotted = self._speech.spotted(block)
        speaking = self._speech.speaking(block)
        self._recent.append(block)
        if spotted and self._mode in ("idle", "answer"):
            # In an answer, only "Hey Noca, stop" matters; the caller decides.
            self._reset()
            self._mode = "command"
            self._recorded = list(self._recent)
            self._heard = True
            if self._phrase.command(self._said(), anywhere=True) is not None:
                self._confirmed = True
                return [("wake", "")]
            return []
        if self._mode == "idle":
            if self._answer_wait is None:
                return []
            self._reset()
            self._mode = "answer"
        self._recorded.append(block)
        step = len(block) / RATE
        self._elapsed += step
        self._silence = 0.0 if speaking else self._silence + step
        if speaking:
            self._so_far = None
        if speaking and not self._heard:
            self._heard = True
            # Keep a little of what came before, or the first sound is cut off.
            self._recorded = list(self._recent)[-12:]
            self._elapsed = 0.0
        if self._mode == "answer":
            return self._feed_answer()
        return self._feed_command()

    def _said(self) -> str:
        return self._speech.text(np.concatenate(self._recorded))

    def _look_at_pause(self) -> bool:
        """Recognise what was said, once for each pause. False while there is no pause."""
        if self._silence < _PAUSE_CHECK and self._elapsed < _LONGEST:
            return False
        if self._so_far is None:
            self._so_far = self._said()
        return True

    def _feed_answer(self) -> list[tuple[str, str | None]]:
        if not self._heard:
            if self._elapsed < (self._answer_wait or 0):
                return []
            answer = None
        else:
            if not self._look_at_pause():
                return []
            if self._elapsed < _LONGEST and self._silence < _patience(self._so_far):
                return []
            answer = self._so_far or None
        self._answer_wait = None
        self._reset()
        return [("answer", answer)]

    def _feed_command(self) -> list[tuple[str, str | None]]:
        if not self._heard:
            if self._elapsed < _COMMAND_WAIT:
                return []
            self._reset()
            return [("missed", "")]
        new = self._so_far is None
        if not self._look_at_pause():
            return []
        text = self._so_far
        confirmed = self._confirmed
        command = self._phrase.command(text, anywhere=True)
        # "Hey Noca, open ... Hey Noca, stop": the last one counts.
        while command and (later := self._phrase.command(command, anywhere=True)) is not None:
            command = later
        if command is None:
            if not confirmed:
                self._reset()
                return []
            command = text.strip()
        if command and self._elapsed < _LONGEST and self._silence < _patience(command):
            if not new:
                return []
            self._confirmed = True
            return [*([] if confirmed else [("wake", "")]), ("hearing", command)]
        self._reset()
        events: list[tuple[str, str | None]] = [] if confirmed else [("wake", "")]
        if command:
            return [*events, ("command", command)]
        # Only the name was said: the request comes next.
        self._mode, self._confirmed = "command", True
        return events
