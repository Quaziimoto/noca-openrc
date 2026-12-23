# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Whether the screen is locked. The agent must never act on a lock screen."""

from __future__ import annotations

import os
import time
from collections.abc import Callable, Mapping
from pathlib import Path

from computer_controller.platforms.linux.screen.native import ScreenError

# As the kernel shows them: at most 15 characters.
_LOCKERS = frozenset(
    {
        "swaylock", "gtklock", "waylock", "hyprlock", "i3lock", "slock", "xlock", "xtrlock",
        "xsecurelock", "physlock", "xscreensaver-au", "kscreenlocker_g",
    }
)  # fmt: skip

Check = Callable[[], bool]


def locker_runs(proc: Path = Path("/proc")) -> bool:
    """A known lock program runs, whoever owns it: some give up their user."""
    for entry in os.listdir(proc):
        if entry.isdigit():
            try:
                if (proc / entry / "comm").read_text().strip() in _LOCKERS:
                    return True
            except OSError:
                pass
    return False


def hyprland_locked(env: Mapping[str, str]) -> bool:
    from computer_controller.platforms.linux.screen.windows import hyprland_request

    answer = hyprland_request(env, "locked")
    if not isinstance(answer, dict) or not isinstance(answer.get("locked"), bool):
        raise ScreenError("Hyprland does not say whether the screen is locked")
    return answer["locked"]


class LoginSession:
    """The LockedHint of systemd-logind or elogind, for desktops that set it."""

    def __init__(self, env: Mapping[str, str]) -> None:
        self._id = env.get("XDG_SESSION_ID", "").strip()
        self._bus = self._path = None
        self._silent_until = 0.0

    def locked(self) -> bool:
        if time.monotonic() < self._silent_until:
            raise ScreenError("the login service does not answer")
        try:
            return self._read()
        except ScreenError:
            self._silent_until = time.monotonic() + 10
            raise

    def _read(self) -> bool:
        from jeepney import DBusAddress, Properties, new_method_call
        from jeepney.io.blocking import open_dbus_connection

        if not self._id:
            raise ScreenError("the login session is unknown")
        try:
            if self._bus is None:
                self._bus = open_dbus_connection("SYSTEM")
                manager = DBusAddress(
                    "/org/freedesktop/login1",
                    "org.freedesktop.login1",
                    "org.freedesktop.login1.Manager",
                )
                self._path = self._ask(new_method_call(manager, "GetSession", "s", (self._id,)))[0]
            session = DBusAddress(
                self._path, "org.freedesktop.login1", "org.freedesktop.login1.Session"
            )
            return bool(self._ask(Properties(session).get("LockedHint"))[0][1])
        except (OSError, KeyError, RuntimeError, ValueError) as error:
            bus, self._bus = self._bus, None
            if bus is not None:
                bus.close()
            raise ScreenError("the login service does not answer") from error

    def _ask(self, message) -> tuple:
        from jeepney.wrappers import unwrap_msg

        return unwrap_msg(self._bus.send_and_get_reply(message, timeout=2))


def kde_locked() -> bool:
    from jeepney import DBusAddress, new_method_call
    from jeepney.io.blocking import open_dbus_connection
    from jeepney.wrappers import unwrap_msg

    address = DBusAddress(
        "/ScreenSaver", "org.freedesktop.ScreenSaver", "org.freedesktop.ScreenSaver"
    )
    try:
        with open_dbus_connection("SESSION") as bus:
            reply = bus.send_and_get_reply(new_method_call(address, "GetActive"), timeout=2)
            return bool(unwrap_msg(reply)[0])
    except (OSError, KeyError, RuntimeError, ValueError) as error:
        raise ScreenError("KDE does not say whether the screen is locked") from error


class LockProbe:
    """``certain`` checks must answer, or the screen counts as locked.

    On Wayland the frame notices lockers that none of these know, a little later.
    """

    def __init__(
        self, certain: tuple[Check, ...] = (), hints: tuple[Check, ...] = (locker_runs,)
    ) -> None:
        self._certain, self._hints = certain, hints

    def obstacle(self) -> str | None:
        for check in self._certain:
            try:
                if check():
                    return "the screen is locked"
            except (ScreenError, OSError) as error:
                return f"it is not known whether the screen is locked: {error}"
        for check in self._hints:
            try:
                if check():
                    return "the screen is locked"
            except (ScreenError, OSError):
                pass
        return None


__all__ = ["LockProbe", "LoginSession", "hyprland_locked", "kde_locked", "locker_runs"]
