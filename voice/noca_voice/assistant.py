# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Joins listening, control, Claude and the label. Holds no device or model itself."""

import queue
import re
import threading
from collections.abc import Callable

from .control import Control
from .listener import Listener
from .wake import WakePhrase, is_stop, is_yes

ANSWER_SECONDS = 20.0
READING_SPEED = 18.0  # characters a second


def spoken_and_shown(reply: str) -> tuple[str, str]:
    """The first paragraph is spoken. Markdown is removed from both parts."""
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", reply.strip())
    text = re.sub(r"[*_`#]+", "", text)
    first = re.split(r"\n\s*\n", text, maxsplit=1)[0]
    return " ".join(first.split()), text


class Assistant:
    def __init__(self, phrase: WakePhrase, control: Control, voice, label, agent_factory: Callable) -> None:
        self._phrase, self._control, self._voice, self._label = phrase, control, voice, label
        self.listener: Listener | None = None
        self.agent = agent_factory(self.finished)
        self._answer: queue.Queue | None = None
        self._speech: queue.Queue = queue.Queue()
        self._paused = self._told = False
        self._request = ""
        self._replies = 0
        threading.Thread(target=self._speak, daemon=True).start()
        self.idle()

    # -- what the user hears and sees

    def idle(self) -> None:
        self._label.show("listening")

    def say(self, text: str, then: Callable[[], None] | None = None) -> None:
        self._speech.put((text, then))

    def _speak(self) -> None:
        while True:
            text, then = self._speech.get()
            try:
                self._voice.say(text)
            finally:
                if then is not None:
                    then()

    # -- events from the listener

    def heard(self, kind: str, text: str | None) -> None:
        if kind == "answer":
            self._resolve(text)
        elif kind == "wake":
            self._replies += 1  # An older reply may no longer clear the label.
            self._voice.silence()
            self._voice.chime()
            self._label.show("heard", "Listening...")
        elif kind == "missed":
            self._voice.chime(up=False)
            self._back()
        elif is_stop(text):
            self.stop("Stopped.")
        elif self._answer is not None:
            self._resolve(text)
        else:
            self._start(text)

    def _back(self) -> None:
        if self._control.working:
            self._label.show("working", "Working", self._request)
        else:
            self.idle()

    def _start(self, text: str) -> None:
        refusal = self._control.begin()
        if refusal is not None:
            self._label.show("paused", "Not now", refusal)
            self.say(refusal, self._back)
            return
        self._request, self._paused, self._told = text, False, False
        self._label.show("working", "Working", text)
        # Asking can wait for an interrupted request to end; listening must not.
        threading.Thread(target=self._ask_agent, args=(text, self._control.current()), daemon=True).start()

    def _ask_agent(self, text: str, task: int) -> None:
        try:
            if self._control.current() == task:
                self.agent.ask(text)
        except OSError:
            self.finished("", False)

    # -- endings

    def stop(self, words: str | None = None) -> None:
        """Take control away first; everything else can follow."""
        was = self._control.end()
        self._voice.silence()
        self._resolve(None)
        self.agent.interrupt()
        self.idle()
        if words and was:
            self.say(words)

    def finished(self, text: str, ok: bool) -> None:
        if not self._control.end():
            return
        self._resolve(None)
        spoken, shown = spoken_and_shown(text) if ok and text.strip() else ("Done.",) * 2 if ok else ("Sorry, that did not work.",) * 2
        self._label.show("talking" if ok else "sorry", "Finished" if ok else "Problem", shown)
        self._replies += 1
        number = self._replies
        # Leave time to read what is not spoken.
        left = min(60.0, max(0, len(shown) - len(spoken)) / READING_SPEED)
        self.say(spoken, lambda: self._after_reply(number, left))

    def _after_reply(self, number: int, seconds: float) -> None:
        def back() -> None:
            if number == self._replies and not self._control.working:
                self.idle()

        if seconds <= 0:
            back()
            return
        timer = threading.Timer(seconds, back)
        timer.daemon = True
        timer.start()

    def watch(self) -> None:
        """Called twice a second: follow what the user does in driftwm."""
        if self._control.lost():
            self.stop()
            return
        paused = self._control.working and self._control.paused()
        if paused != self._paused:
            self._paused = paused
            if paused:
                self._label.show("paused", "Paused", "You touched the mouse or keyboard. Press Mod+Ctrl+R to let me go on.")
                if not self._told:  # Once for each task: a hand on the mouse can pause it often.
                    self._told = True
                    self.say("I paused, because you touched the mouse or keyboard. Press mod control R to let me go on.")
            else:
                self._back()

    # -- questions from Claude, on the tool server's thread

    def ask(self, question: str, yes_no: bool) -> str:
        answers = self._answer = queue.Queue()
        self._label.show("question", "Yes or no?" if yes_no else "Question", question)
        spoken = threading.Event()
        self.say(question, spoken.set)
        spoken.wait(60)
        if self._answer is answers:
            self.listener.expect_answer(ANSWER_SECONDS)
        try:
            text = answers.get(timeout=ANSWER_SECONDS + 30)
        except queue.Empty:
            text = None
        self._answer = None
        self.listener.cancel_answer()
        self._back()
        if not yes_no:
            return f"The user said: {text}" if text else "The user did not answer."
        if is_yes(text):
            return "The user said yes."
        return f"The user did NOT say yes (heard: {text or 'nothing'}). Do not do it."

    def _resolve(self, text: str | None) -> None:
        answers, self._answer = self._answer, None
        if answers is not None:
            answers.put(text)
