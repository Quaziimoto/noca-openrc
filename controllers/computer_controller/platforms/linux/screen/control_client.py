# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Client for noca-control. Uses nothing but the standard library, because voice
control loads this file on its own."""

from __future__ import annotations

import json
import os
import socket
import threading
from collections.abc import Mapping


class ControlError(RuntimeError):
    """noca-control is not there, or refused. The message is for the user."""

    @property
    def for_user(self) -> str:
        return str(self)


def control_path(env: Mapping[str, str]) -> str:
    runtime = env.get("XDG_RUNTIME_DIR", "").strip()
    if not os.path.isabs(runtime):
        raise ControlError("XDG_RUNTIME_DIR is required")
    return os.path.join(runtime, "noca-control", "socket")


class ControlClient:
    START_TIMEOUT = 135.0

    def __init__(self, path: str, *, timeout: float = 10.0) -> None:
        self._path, self._timeout = path, timeout
        self._lock = threading.Lock()
        self._stream = None

    def close(self) -> None:
        with self._lock:
            self._drop()

    def _drop(self) -> None:
        stream, self._stream = self._stream, None
        if stream is not None:
            stream[1].close()
            stream[0].close()

    def _open(self):
        if self._stream is None:
            connection = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM | socket.SOCK_CLOEXEC)
            try:
                connection.settimeout(self._timeout)
                connection.connect(self._path)
            except OSError:
                connection.close()
                raise
            self._stream = connection, connection.makefile("rb")
        return self._stream

    def ask(self, request: str, **more):
        """The answer. Never repeated by itself: an action may have happened."""
        with self._lock:
            try:
                connection, reader = self._open()
                # The desktop may first ask the user whether NOCA may do this.
                connection.settimeout(self.START_TIMEOUT if request == "start" else self._timeout)
                connection.sendall(json.dumps({"ask": request, **more}).encode() + b"\n")
                line = reader.readline()
                answer = json.loads(line) if line else None
            except (OSError, ValueError) as error:
                self._drop()
                raise ControlError("noca-control does not answer") from error
            if not isinstance(answer, dict):
                self._drop()
                raise ControlError("noca-control ended the connection")
        if "error" in answer:
            raise ControlError(str(answer["error"]))
        return answer.get("answer")

    def state(self) -> str:
        return self.ask("status")["state"]

    def start(self) -> None:
        self.ask("start")

    def stop(self) -> None:
        self.ask("stop")


__all__ = ["ControlClient", "ControlError", "control_path"]
