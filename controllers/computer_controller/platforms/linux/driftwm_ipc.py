# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Client for driftwm's JSON socket (docs/ipc-protocol.md in driftwm)."""

from __future__ import annotations

import json
import os
import socket
from collections.abc import Mapping

_REMOTE_INPUT_STATES = {"Off": "off", "Active": "active", "Paused": "paused"}


class DriftwmError(RuntimeError):
    """driftwm did not answer, or refused the request."""


def ipc_path(env: Mapping[str, str]) -> str | None:
    named = env.get("DRIFTWM_SOCKET", "").strip()
    if named:
        return named
    runtime = env.get("XDG_RUNTIME_DIR", "").strip()
    display = os.path.basename(env.get("WAYLAND_DISPLAY", "").strip())
    if not runtime or not display:
        return None
    return os.path.join(runtime, "driftwm", f"ipc-{display}.sock")


class DriftwmIPC:
    """One request at a time. Not thread-safe: its owner holds a lock."""

    def __init__(self, path: str | None = None, *, sock=None) -> None:
        if sock is None:
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM | socket.SOCK_CLOEXEC)
            try:
                sock.settimeout(5.0)
                sock.connect(path)
            except OSError as exc:
                sock.close()
                raise DriftwmError("cannot connect to driftwm") from exc
        self._sock = sock
        self._file = sock.makefile("rb")

    def close(self) -> None:
        self._file.close()
        self._sock.close()

    def request(self, value: object) -> object:
        try:
            self._sock.sendall(json.dumps(value).encode() + b"\n")
            line = self._file.readline()
            reply = json.loads(line) if line else None
        except (OSError, ValueError) as exc:
            raise DriftwmError("the connection to driftwm was lost") from exc
        if not isinstance(reply, dict) or "Ok" not in reply:
            detail = reply.get("Err") if isinstance(reply, dict) else None
            raise DriftwmError(str(detail or "driftwm closed the connection"))
        return reply["Ok"]

    def _field(self, value: object, name: str):
        reply = self.request(value)
        if not isinstance(reply, dict) or name not in reply:
            raise DriftwmError("driftwm sent an unexpected reply")
        return reply[name]

    def state(self) -> dict:
        return self._field("State", "State")

    def focused_id(self) -> int | None:
        focused = self._field({"Focus": None}, "Focused")
        return None if focused is None else int(focused["id"])

    def cursor(self) -> tuple[float, float]:
        """The pointer in the output layout: logical pixels, y down."""
        cursor = self._field("Cursor", "Cursor")
        return float(cursor["x"]), float(cursor["y"])

    def remote_input(self) -> str:
        state = self._field({"RemoteInput": None}, "RemoteInput")
        if state not in _REMOTE_INPUT_STATES:
            raise DriftwmError("driftwm sent an unexpected reply")
        return _REMOTE_INPUT_STATES[state]


__all__ = ["DriftwmError", "DriftwmIPC", "ipc_path"]
