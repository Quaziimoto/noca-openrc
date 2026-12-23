# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The desktop portal: a session that may see the monitors and use the input.

KDE asks the user once. The token it gives then lets later sessions start
without a question, until the user takes the permission back in its settings.
"""

from __future__ import annotations

import os
import secrets
import subprocess
import threading
import time
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path

from computer_controller.platforms.linux.screen.native import ScreenError

_PATH, _BUS = "/org/freedesktop/portal/desktop", "org.freedesktop.portal.Desktop"
_REMOTE, _CAST = "org.freedesktop.portal.RemoteDesktop", "org.freedesktop.portal.ScreenCast"
_SESSION = "org.freedesktop.portal.Session"
_REFUSAL = "you did not allow it in the window that your desktop showed"


@dataclass(frozen=True)
class Stream:
    """One monitor. The place and size are in the output layout."""

    node: int
    x: int
    y: int
    width: int
    height: int


def token_file(env: Mapping[str, str]) -> Path:
    home = Path(env.get("HOME") or Path.home())
    state = env.get("XDG_STATE_HOME", "").strip()
    return (Path(state) if os.path.isabs(state) else home / ".local/state") / "noca/kde-screen-token"


class PortalSession:
    """Not usable after ``close`` or after the desktop ended it."""

    PATIENCE = 120.0  # The user may have to answer a question first.

    def __init__(self, token: Path) -> None:
        self._token_file = token
        self._lock = threading.RLock()
        self._handle = ""
        self.streams: tuple[Stream, ...] = ()
        self.asked = 0.0  # Seconds that starting took.
        from jeepney.io.blocking import open_dbus_connection

        try:
            self._bus = open_dbus_connection("SESSION", enable_fds=True)
        except (OSError, KeyError, ValueError) as error:
            raise ScreenError("the session bus does not answer") from error
        try:
            self._open()
        except Exception:
            self.close()
            raise

    # D-Bus

    def _call(self, interface: str, method: str, signature: str = "", *body, timeout: float = 10.0):
        from jeepney import DBusAddress, new_method_call
        from jeepney.wrappers import DBusErrorResponse, unwrap_msg

        message = new_method_call(DBusAddress(_PATH, _BUS, interface), method, signature or None, body)
        try:
            with self._lock:
                return unwrap_msg(self._bus.send_and_get_reply(message, timeout=timeout))
        except DBusErrorResponse as error:
            raise ScreenError(f"the desktop portal refused {method}: {error}") from error
        except (OSError, RuntimeError, ValueError) as error:
            raise ScreenError("the desktop portal does not answer") from error

    def _request(self, interface: str, method: str, signature: str, *body, options: dict) -> dict:
        """A call whose answer comes later, as a signal."""
        from jeepney import MatchRule

        name = "noca" + secrets.token_hex(8)
        sender = self._bus.unique_name[1:].replace(".", "_")
        path = f"{_PATH}/request/{sender}/{name}"
        rule = MatchRule(type="signal", interface="org.freedesktop.portal.Request", member="Response", path=path)
        self._subscribe(rule)
        options = options | {"handle_token": ("s", name)}
        with self._bus.filter(rule) as found:
            self._call(interface, method, signature, *body, options)
            try:
                reply = self._bus.recv_until_filtered(found, timeout=self.PATIENCE)
            except (OSError, TimeoutError) as error:
                raise ScreenError("nobody answered the question that your desktop showed") from error
        code, results = reply.body
        if code != 0:
            raise ScreenError(_REFUSAL if code == 1 else f"the desktop portal ended {method}")
        return {key: value for key, (_, value) in results.items()}

    def _subscribe(self, rule) -> None:
        from jeepney import message_bus
        from jeepney.wrappers import unwrap_msg

        unwrap_msg(self._bus.send_and_get_reply(message_bus.AddMatch(rule), timeout=5))

    # The session

    def _open(self) -> None:
        from jeepney import MatchRule

        token = {"session_handle_token": ("s", "noca" + secrets.token_hex(8))}
        made = self._request(_REMOTE, "CreateSession", "a{sv}", options=token)
        self._handle = made["session_handle"]
        rule = MatchRule(type="signal", interface=_SESSION, member="Closed", path=self._handle)
        self._subscribe(rule)
        self._filter = self._bus.filter(rule)
        self._closing = self._filter.__enter__()
        keyboard, pointer, until_revoked = 1, 2, 2
        devices = {"types": ("u", keyboard | pointer), "persist_mode": ("u", until_revoked)}
        if saved := self._saved_token():
            devices["restore_token"] = ("s", saved)
        self._request(_REMOTE, "SelectDevices", "oa{sv}", self._handle, options=devices)
        monitor, drawn_in = 1, 2
        sources = {"types": ("u", monitor), "multiple": ("b", True), "cursor_mode": ("u", drawn_in)}
        self._request(_CAST, "SelectSources", "oa{sv}", self._handle, options=sources)
        begun = time.monotonic()
        started = self._request(_REMOTE, "Start", "osa{sv}", self._handle, "", options={})
        self.asked = time.monotonic() - begun
        if started.get("restore_token"):
            self._save_token(started["restore_token"])
        if started.get("devices", 0) & (keyboard | pointer) != keyboard | pointer:
            raise ScreenError("you did not allow the use of the mouse and keyboard")
        self.streams = tuple(
            Stream(node, *facts["position"][1], *facts["size"][1])
            for node, facts in started.get("streams", ())
            if "position" in facts and "size" in facts
        )
        if not self.streams:
            raise ScreenError("you did not allow any monitor to be seen")

    def _saved_token(self) -> str:
        try:
            return self._token_file.read_text().strip()
        except OSError:
            return ""

    def _save_token(self, token: str) -> None:
        self._token_file.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        new = self._token_file.with_suffix(".new")
        new.unlink(missing_ok=True)
        with open(os.open(new, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as stream:
            stream.writelines([token])
        new.replace(self._token_file)

    def pipewire(self) -> int:
        """A new connection to the pictures, for the caller to close."""
        (descriptor,) = self._call(_CAST, "OpenPipeWireRemote", "oa{sv}", self._handle, {})
        return descriptor.to_raw_fd()

    def notify(self, method: str, signature: str, *values) -> None:
        """One movement or press of the agent."""
        self._call(_REMOTE, method, "oa{sv}" + signature, self._handle, {}, *values)

    def alive(self) -> bool:
        with self._lock:
            try:
                while True:
                    self._bus.recv_messages(timeout=0)
            except TimeoutError:
                return not self._closing
            except OSError:
                return False

    def close(self) -> None:
        with self._lock:
            if self._handle:
                from jeepney import DBusAddress, new_method_call

                try:
                    address = DBusAddress(self._handle, _BUS, _SESSION)
                    self._bus.send_and_get_reply(new_method_call(address, "Close"), timeout=2)
                except (OSError, RuntimeError, ValueError):
                    pass
                self._handle = ""
            self._bus.close()


def missing() -> str | None:
    """Why the portal cannot be used, or None. Asks the user nothing."""
    from jeepney import DBusAddress, Properties
    from jeepney.io.blocking import open_dbus_connection
    from jeepney.wrappers import unwrap_msg

    question = Properties(DBusAddress(_PATH, _BUS, _REMOTE)).get("AvailableDeviceTypes")
    try:
        with open_dbus_connection("SESSION") as bus:
            types = unwrap_msg(bus.send_and_get_reply(question, timeout=5))[0][1]
    except (OSError, KeyError, RuntimeError, ValueError):
        return "the desktop portal (xdg-desktop-portal-kde) does not answer"
    return None if types & 3 == 3 else "the desktop portal does not share the mouse and keyboard"


class Pictures:
    """The latest picture of one monitor. GStreamer takes them from PipeWire.

    PipeWire may not know a stream yet in its first moment, so until there is a
    picture this tries again. After that, an end is an end.
    """

    PATIENCE = 6.0

    def __init__(self, session: PortalSession, stream: Stream, width: int, height: int) -> None:
        self.size = width, height
        self._session, self._stream = session, stream
        self._lock = threading.Condition()
        self._latest: bytes | None = None
        self._process: subprocess.Popen | None = None
        self._closed = self._ended = False
        self._thread = threading.Thread(target=self._run, name="pictures", daemon=True)
        self._thread.start()

    def _launch(self) -> bool:
        width, height = self.size
        descriptor = self._session.pipewire()
        # Four bytes for each pixel: then no row is padded.
        shape = f"video/x-raw,format=BGRx,width={width},height={height},pixel-aspect-ratio=1/1"
        command = [
            "gst-launch-1.0", "-q", "pipewiresrc", f"fd={descriptor}", f"path={self._stream.node}", "always-copy=true",
            "!", "videoconvert", "!", "videoscale", "!", shape, "!", "fdsink", "fd=1", "sync=false",
        ]  # fmt: skip
        try:
            with self._lock:
                if self._closed:
                    return False
                self._process = subprocess.Popen(
                    command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, pass_fds=(descriptor,)
                )
                return True
        finally:
            os.close(descriptor)

    def _run(self) -> None:
        end = time.monotonic() + self.PATIENCE
        length = self.size[0] * self.size[1] * 4
        try:
            while self._latest is None and time.monotonic() < end and self._launch():
                with self._process.stdout as pipe:
                    while len(pixels := pipe.read(length)) == length:
                        with self._lock:
                            self._latest = pixels
                            self._lock.notify_all()
                self._process.wait()
                time.sleep(0.1)
        except (OSError, ScreenError):
            pass
        with self._lock:
            self._latest, self._ended = None, True
            self._lock.notify_all()

    def latest(self) -> bytes:
        """The pixels, four bytes each: blue, green, red, nothing."""
        with self._lock:
            self._lock.wait_for(lambda: self._latest is not None or self._ended, self.PATIENCE + 1)
            if self._latest is None:
                raise ScreenError("the desktop sends no picture through PipeWire and GStreamer")
            return self._latest

    @property
    def running(self) -> bool:
        return not self._ended

    def close(self) -> None:
        with self._lock:
            self._closed = True
            process = self._process
        if process is not None and process.poll() is None:
            process.terminate()
            try:
                process.wait(1)
            except subprocess.TimeoutExpired:
                process.kill()
        self._thread.join(2)


__all__ = ["Pictures", "PortalSession", "Stream", "missing", "token_file"]
