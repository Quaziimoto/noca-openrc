# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""noca-control: guards the user's own session where the compositor cannot.

It owns the agent's mouse and keyboard, the frame round the screen and the two
shortcuts, and notices the user's hand and the lock screen. Whatever it cannot
do ends the agent's control. `noca vm screen on` runs it beside the controller.
"""

from __future__ import annotations

import json
import logging
import os
import signal
import socket
import struct
import sys
import threading
import time
from collections.abc import Mapping
from dataclasses import dataclass, field

from computer_controller.core.physical_input import screen_backend
from computer_controller.platforms.linux.screen.control_client import control_path
from computer_controller.platforms.linux.screen.gate import ACTIVE, OFF, Gate, GateRefused
from computer_controller.platforms.linux.screen.touch import Hand, Shortcuts

logger = logging.getLogger("noca-control")
_LINE = 1 << 20


@dataclass
class Parts:
    """What a backend gives the guard. ``hand`` is filled in by the guard."""

    owned: object  # OwnedInput
    frame: object  # show(state), check(), close()
    lock: object  # LockProbe
    watch: object  # (hand, lost) -> a watcher
    shortcuts: Shortcuts = Shortcuts()
    limits: tuple[str, ...] = ()
    # Where the desktop shares pictures and input only for a while: open(), close(),
    # problem() and save_picture(name).
    sharing: object | None = None
    closing: list = field(default_factory=list)


class Guard:
    TICK = 0.25
    # A question on the screen was answered by hand. Let that hand come to rest.
    REST = 1.5

    def __init__(self, build, name: str) -> None:
        self.name = name
        self.gate = Gate(release=self._release, blocked=self._obstacle, changed=self._show)
        self.parts: Parts = build(lambda: self.gate.state == ACTIVE)
        hand = Hand(
            pause=self.gate.pause,
            resume=self._resume,
            stop=self.gate.stop,
            shortcuts=self.parts.shortcuts,
        )
        self.watcher = self.parts.watch(hand, self.gate.stop)
        self._closing = threading.Event()
        self._starting = threading.Lock()
        self._touch_problem: str | None = None
        try:
            self.watcher.start()
        except Exception as error:
            self._touch_problem = f"NOCA cannot notice when you touch the mouse or keyboard: {error}"
        self._ticker = threading.Thread(target=self._tick, name="guard", daemon=True)
        self._ticker.start()

    def _resume(self) -> None:
        self.gate.resume()

    def _release(self) -> None:
        self.parts.owned.release_all()

    def _show(self, state: str) -> None:
        try:
            self.parts.frame.show(state)
        except Exception as error:
            if state == ACTIVE:
                raise
            logger.info("the frame is gone: %s", error)
        if state == OFF and self.parts.sharing is not None:
            self.parts.sharing.close()
        logger.info("control: %s (%s)", state, self.gate.reason)

    def _obstacle(self) -> str | None:
        if self._touch_problem:
            return self._touch_problem
        problem = self.watcher.problem()
        if problem is None and not self.watcher.running:
            problem = "NOCA cannot notice when you touch the mouse or keyboard any more"
        return problem or self.parts.lock.obstacle()

    def _start(self) -> None:
        sharing = self.parts.sharing
        with self._starting:
            if sharing is not None and self.gate.state == OFF:
                if obstacle := self._obstacle():
                    raise GateRefused(obstacle)
                if sharing.open() > self.REST:
                    time.sleep(self.REST)
            try:
                self.gate.start()
            except GateRefused:
                if sharing is not None and self.gate.state == OFF:
                    sharing.close()
                raise

    def _tick(self) -> None:
        while not self._closing.wait(self.TICK):
            if self.gate.state == OFF:
                continue
            try:
                obstacle = self._obstacle()
                if obstacle is None:
                    self.parts.frame.check()
                    if self.parts.sharing is not None:
                        obstacle = self.parts.sharing.problem()
                    if obstacle is None and not self.parts.owned.alive():
                        obstacle = "the agent's mouse and keyboard are gone"
            except Exception as error:
                obstacle = f"the screen is not guarded any more: {error or type(error).__name__}"
            if obstacle is not None:
                self.gate.stop(obstacle)

    def close(self) -> None:
        self._closing.set()
        self.gate.stop("noca-control ended")
        self._ticker.join(3)
        self.watcher.close()
        for item in (self.parts.frame, *self.parts.closing):
            item.close()

    # Requests. There is no way to resume here: only the user's hand does that.

    def answer(self, request: dict):
        ask = request.get("ask")
        owned = self.parts.owned
        if ask == "status":
            return self.status()
        if ask == "start":
            self._start()
            return self.status()
        if ask == "pause":
            self.gate.pause("a program asked for it")
            return self.status()
        if ask == "stop":
            self.gate.stop("a program asked for it")
            return self.status()
        if ask == "do":
            return owned.perform(request["action"], request["arguments"])
        if ask == "supports":
            return owned.supports(request["operation"], tuple(request["keys"]), request["text"])
        if ask == "size":
            return owned.screen_size()
        if ask == "pointer":
            return owned.pointer_position()
        if ask == "picture":
            if self.gate.state == OFF or self.parts.sharing is None:
                raise GateRefused("control is off")
            return self.parts.sharing.save_picture(request["name"])
        if ask == "alive":
            return owned.alive()
        raise ValueError("unknown request")

    def status(self) -> dict:
        shortcuts = self.parts.shortcuts
        owned_text = self.parts.owned.supports_unicode_text
        return {
            "backend": self.name,
            "state": self.gate.state,
            "reason": self.gate.reason,
            "resume": shortcuts.resume_text,
            "stop": shortcuts.stop_text,
            "limits": list(self.parts.limits),
            "unicode_text": owned_text,
        }


class Server:
    def __init__(self, guard: Guard, path: str) -> None:
        self._guard, self._path = guard, path
        os.makedirs(os.path.dirname(path), mode=0o700, exist_ok=True)
        os.chmod(os.path.dirname(path), 0o700)
        self._listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM | socket.SOCK_CLOEXEC)
        # Whoever answers there now would be a second guard.
        with socket.socket(socket.AF_UNIX) as other:
            if other.connect_ex(path) == 0:
                raise RuntimeError("noca-control runs already")
        if os.path.lexists(path):
            os.unlink(path)
        self._listener.bind(path)
        os.chmod(path, 0o600)
        self._listener.listen(8)

    def serve(self) -> None:
        while True:
            try:
                connection, _ = self._listener.accept()
            except OSError:
                return
            threading.Thread(target=self._client, args=(connection,), daemon=True).start()

    def close(self) -> None:
        self._listener.shutdown(socket.SHUT_RDWR)
        self._listener.close()
        os.unlink(self._path)

    def _client(self, connection: socket.socket) -> None:
        with connection, connection.makefile("rb") as reader:
            peer = connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12)
            if struct.unpack("3i", peer)[1] != os.getuid():
                return
            while line := reader.readline(_LINE):
                try:
                    answer = {"answer": self._guard.answer(json.loads(line))}
                except GateRefused as error:
                    answer = {"error": str(error)}
                except Exception as error:
                    answer = {"error": f"{type(error).__name__}: {error}"}
                try:
                    connection.sendall(json.dumps(answer).encode() + b"\n")
                except OSError:
                    return


def main(env: Mapping[str, str] = os.environ) -> None:
    from computer_controller.platforms.linux.screen.backends import build

    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(message)s")
    name = screen_backend(env)
    if name in (None, "driftwm"):
        sys.exit("noca-control: this session does not need it")
    stopping = threading.Event()
    for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(number, lambda *_: stopping.set())
    guard = Guard(lambda allowed: build(name, env, allowed), name)
    try:
        server = Server(guard, control_path(env))
        threading.Thread(target=server.serve, daemon=True).start()
        logger.info("ready: %s", name)
        stopping.wait()
        server.close()
    finally:
        guard.close()


if __name__ == "__main__":
    main()
