# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The part of the Wayland wire protocol that capture and input need."""

from __future__ import annotations

import array
import os
import select
import socket
import struct
import time
from collections.abc import Callable, Mapping


class WaylandError(RuntimeError):
    """The connection failed or the compositor reported a protocol error."""


class Fields:
    """Reads the arguments of one event in order."""

    def __init__(self, data: bytes) -> None:
        self._data = data
        self._at = 0

    def uint(self) -> int:
        return self._take("=I")

    def int(self) -> int:
        return self._take("=i")

    def string(self) -> str:
        length = self.uint()
        raw = self._data[self._at : self._at + max(0, length - 1)]
        self._at += (length + 3) & ~3
        return raw.decode("utf-8", "replace")

    def array(self) -> bytes:
        length = self.uint()
        raw = self._data[self._at : self._at + length]
        self._at += (length + 3) & ~3
        return raw

    def _take(self, layout: str) -> int:
        try:
            (value,) = struct.unpack_from(layout, self._data, self._at)
        except struct.error as exc:
            raise WaylandError("malformed event") from exc
        self._at += 4
        return value


Handler = Callable[[int, Fields], None]
_DISPLAY = 1


def socket_path(env: Mapping[str, str]) -> str | None:
    name = env.get("WAYLAND_DISPLAY", "").strip()
    if not name:
        return None
    if os.path.isabs(name):
        return name
    runtime = env.get("XDG_RUNTIME_DIR", "").strip()
    return os.path.join(runtime, name) if runtime else None


class WaylandConnection:
    """One client connection. Not thread-safe: its owner holds a lock."""

    def __init__(self, path: str | None = None, *, sock=None) -> None:
        if sock is None:
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM | socket.SOCK_CLOEXEC)
            try:
                sock.settimeout(5.0)
                sock.connect(path)
            except OSError as exc:
                sock.close()
                raise WaylandError("cannot connect to the Wayland display") from exc
        self._sock = sock
        self._buffer = b""
        self._handlers: dict[int, Handler] = {_DISPLAY: self._on_display}
        self._next_id = 2
        self._free_ids: list[int] = []
        self._closed = False
        # name -> (interface, version)
        self._kept: list[int] | None = None
        self.globals: dict[int, tuple[str, int]] = {}
        self._registry = self.new_id(self._on_registry)
        self.request(_DISPLAY, 1, self._registry)
        self.roundtrip()

    def close(self) -> None:
        self._closed = True
        self._sock.close()

    def new_id(self, handler: Handler | None = None) -> int:
        if self._free_ids:
            value = self._free_ids.pop()
        else:
            value, self._next_id = self._next_id, self._next_id + 1
        self._handlers[value] = handler or (lambda opcode, fields: None)
        return value

    def adopt(self, value: int, handler: Handler) -> None:
        """Listen to an object that the compositor created."""
        self._handlers[value] = handler

    def forget(self, value: int) -> None:
        self._handlers.pop(value, None)

    def request(self, target: int, opcode: int, *args: int | str, fd: int | None = None) -> None:
        body = b""
        for value in args:
            if isinstance(value, str):
                raw = value.encode() + b"\0"
                body += struct.pack("=I", len(raw)) + raw + b"\0" * (-len(raw) % 4)
            else:
                body += struct.pack("=I", value & 0xFFFFFFFF)
        message = struct.pack("=IHH", target, opcode, 8 + len(body)) + body
        ancillary = (
            []
            if fd is None
            else [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array.array("i", [fd]))]
        )
        if self._closed:
            raise WaylandError("the Wayland connection is closed")
        try:
            sent = self._sock.sendmsg([message], ancillary)
            if sent < len(message):
                self._sock.sendall(message[sent:])
        except OSError as exc:
            raise WaylandError("the Wayland connection was lost") from exc

    def find(self, interface: str) -> list[tuple[int, int]]:
        """(name, version) of every advertised global of this interface."""
        return [
            (name, version)
            for name, (kind, version) in sorted(self.globals.items())
            if kind == interface
        ]

    def bind(
        self,
        interface: str,
        max_version: int,
        handler: Handler | None = None,
        *,
        name: int | None = None,
    ) -> int:
        found = [item for item in self.find(interface) if name in (None, item[0])]
        if not found:
            raise WaylandError(f"the compositor does not offer {interface}")
        global_name, version = found[0]
        version = min(version, max_version)
        value = self.new_id(handler)
        self.request(self._registry, 0, global_name, interface, version, value)
        return value

    def roundtrip(self, timeout: float = 5.0) -> None:
        """Return once the compositor has handled every request sent so far."""
        done: list[bool] = []
        callback = self.new_id(lambda opcode, fields: done.append(True))
        self.request(_DISPLAY, 0, callback)
        self.wait(lambda: bool(done), timeout)

    def keep_descriptors(self, kept: list[int]) -> None:
        """Put received descriptors here from now on. The caller closes them."""
        self._kept = kept

    def wait(self, finished: Callable[[], bool], timeout: float = 5.0) -> None:
        deadline = time.monotonic() + timeout
        while not finished():
            self._dispatch(deadline)

    def _dispatch(self, deadline: float) -> None:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([self._sock], [], [], remaining)[0]:
            raise WaylandError("the compositor did not answer in time")
        try:
            data, ancillary, _, _ = self._sock.recvmsg(65536, socket.CMSG_SPACE(64 * 4))
        except OSError as exc:
            raise WaylandError("the Wayland connection was lost") from exc
        for level, kind, raw in ancillary:
            if level == socket.SOL_SOCKET and kind == socket.SCM_RIGHTS:
                descriptors = array.array("i")
                descriptors.frombytes(raw[: len(raw) - len(raw) % descriptors.itemsize])
                if self._kept is not None:
                    self._kept.extend(descriptors)
                    continue
                # Nothing bound here sends a descriptor that is needed.
                for descriptor in descriptors:
                    os.close(descriptor)
        if not data:
            raise WaylandError("the compositor closed the connection")
        self._buffer += data
        while len(self._buffer) >= 8:
            target, opcode, size = struct.unpack_from("=IHH", self._buffer)
            if size < 8:
                raise WaylandError("malformed event")
            if len(self._buffer) < size:
                break
            body, self._buffer = self._buffer[8:size], self._buffer[size:]
            handler = self._handlers.get(target)
            if handler is not None:
                handler(opcode, Fields(body))

    def _on_display(self, opcode: int, fields: Fields) -> None:
        if opcode == 0:
            fields.uint()
            code = fields.uint()
            raise WaylandError(f"protocol error {code}: {fields.string()}")
        if opcode == 1:
            value = fields.uint()
            if self._handlers.pop(value, None) is not None:
                self._free_ids.append(value)

    def _on_registry(self, opcode: int, fields: Fields) -> None:
        name = fields.uint()
        if opcode == 0:
            self.globals[name] = (fields.string(), fields.uint())
        elif opcode == 1:
            self.globals.pop(name, None)


__all__ = ["Fields", "WaylandConnection", "WaylandError", "socket_path"]
