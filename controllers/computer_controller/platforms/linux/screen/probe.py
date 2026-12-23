# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Finds out which desktop runs, and what NOCA can do there. Changes nothing.

`noca vm screen check` and `noca vm screen on` run this in the user's session.
A desktop's name and variables can be left over from another session, so the
process that really owns the display decides.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import socket
import struct
import subprocess
import sys
from collections.abc import Mapping
from dataclasses import asdict, dataclass, field
from pathlib import Path

from computer_controller.core.physical_input import SCREEN_BACKENDS
from computer_controller.platforms.linux import driftwm_ipc
from computer_controller.platforms.linux.screen import backends, portal
from computer_controller.platforms.linux.screen.native import ScreenError
from computer_controller.platforms.linux.screen.touch import EvdevWatcher, Hand, Shortcuts
from computer_controller.platforms.linux.wayland_client import (
    WaylandConnection,
    WaylandError,
    socket_path,
)

_NEEDED = {
    "zwlr_screencopy_manager_v1": "take pictures of the screen",
    "zwlr_virtual_pointer_manager_v1": "move the mouse",
    "zwp_virtual_keyboard_manager_v1": "type",
    "zwlr_layer_shell_v1": "draw the frame round the screen",
}
_REFUSED = {"gnome-shell": "GNOME", "cosmic-comp": "COSMIC", "weston": "Weston"}
# The addresses that the services need, since they do not run in the session.
_ADDRESSES = {
    "driftwm": (),
    "sway": ("SWAYSOCK",),
    "hyprland": ("HYPRLAND_INSTANCE_SIGNATURE",),
    "niri": ("NIRI_SOCKET",),
    "x11": ("DISPLAY", "XAUTHORITY"),
}


@dataclass
class Report:
    backend: str = ""
    title: str = ""
    problems: list[str] = field(default_factory=list)
    limits: list[str] = field(default_factory=list)
    resume: str = Shortcuts().resume_text
    stop: str = Shortcuts().stop_text
    session: dict[str, str] = field(default_factory=dict)

    @property
    def ready(self) -> bool:
        return bool(self.backend) and not self.problems


def owner(path: str) -> int:
    """The process that listens on a socket, or 0."""
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(2)
        try:
            connection.connect(path)
            return struct.unpack("3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))[0]
        except OSError:
            return 0


def _process(pid: int, proc: Path = Path("/proc")) -> str:
    try:
        return (proc / str(pid) / "comm").read_text().strip()
    except OSError:
        return ""


def _compositor_sockets(env: Mapping[str, str]) -> dict[str, str]:
    found = {"driftwm": driftwm_ipc.ipc_path(env) or "", "sway": env.get("SWAYSOCK", "")}
    found["niri"] = env.get("NIRI_SOCKET", "")
    signature, runtime = env.get("HYPRLAND_INSTANCE_SIGNATURE", ""), env.get("XDG_RUNTIME_DIR", "")
    if signature and runtime:
        found["hyprland"] = os.path.join(runtime, "hypr", signature, ".socket.sock")
    return {name: path for name, path in found.items() if path}


def choose_wayland(pid: int, process: str, names: set[str], owners: Mapping[str, int]) -> tuple[str, str]:
    """(backend, why there is none). ``owners`` says who answers on each socket."""
    for name, other in owners.items():
        if other and other == pid:
            return name, ""
    for start, title in _REFUSED.items():
        if process.startswith(start):
            return "", f"{title} is not supported: it does not let NOCA guard your screen"
    if process.startswith("kwin_wayland"):
        return "kde", ""
    if process.startswith("driftwm"):
        return "", "this driftwm does not answer on its socket"
    missing = [why for name, why in _NEEDED.items() if name not in names]
    if missing:
        return "", f"this desktop ({process or 'unknown'}) does not let programs " + ", ".join(missing)
    return "wlroots", ""


def _wayland(env: Mapping[str, str], report: Report, forced: str) -> None:
    path = socket_path(env)
    try:
        connection = WaylandConnection(path)
    except WaylandError as error:
        report.problems.append(f"your Wayland session does not answer: {error}")
        return
    try:
        names = {name for name, _ in connection.globals.values()}
    finally:
        connection.close()
    pid = owner(path)
    owners = {name: owner(place) for name, place in _compositor_sockets(env).items()}
    report.backend, why = choose_wayland(pid, _process(pid), names, owners)
    if forced and report.backend != "driftwm":
        report.backend, why = forced, ""
    if why:
        report.problems.append(why)
        return
    if report.backend == "driftwm":
        _driftwm(env, report)
        return
    if report.backend == "kde":
        _kde(names, report)
    if report.backend in backends.KINDS:
        report.problems += [
            f"this desktop does not let programs {why}" for name, why in _NEEDED.items() if name not in names
        ]
        if report.backend == "wlroots" and "zwlr_foreign_toplevel_manager_v1" not in names:
            report.problems.append("this desktop does not tell which windows there are")
    _touch(report)


def _driftwm(env: Mapping[str, str], report: Report) -> None:
    report.title = "driftwm"
    try:
        connection = driftwm_ipc.DriftwmIPC(driftwm_ipc.ipc_path(env))
        try:
            connection.remote_input()
        finally:
            connection.close()
    except driftwm_ipc.DriftwmError as error:
        report.problems.append(f"this driftwm has no remote-input command: {error}")


def _kde(names: set[str], report: Report) -> None:
    if "zwlr_layer_shell_v1" not in names:
        report.problems.append("this Plasma does not let programs draw the frame round the screen")
    if shutil.which("gst-launch-1.0") is None or subprocess.run(
        ["gst-inspect-1.0", "--exists", "pipewiresrc"], stderr=subprocess.DEVNULL, check=False
    ).returncode:
        report.problems.append("GStreamer with its PipeWire plugin is not installed")
    if problem := portal.missing():
        report.problems.append(problem)


def _touch(report: Report) -> None:
    nothing = lambda *_: None  # noqa: E731
    watcher = EvdevWatcher(Hand(pause=nothing, resume=nothing, stop=nothing), nothing)
    if problem := watcher.problem():
        report.problems.append(problem)


def _x11(env: Mapping[str, str], report: Report) -> None:
    from computer_controller.platforms.linux.screen.touch_x11 import X11Watcher
    from computer_controller.platforms.linux.x11 import X11VisualNative

    report.backend = "x11"
    native = X11VisualNative(env=env)
    try:
        snapshot = native.capabilities()
        if snapshot.reason:
            report.problems.append(f"this X11 session cannot be used: {snapshot.reason}")
            return
        if native.is_xwayland():
            report.problems.append(
                "this is only the X11 part of a Wayland session; run this in a terminal of that session"
            )
            return
    finally:
        native.close()
    nothing = lambda *_: None  # noqa: E731
    watcher = X11Watcher(Hand(pause=nothing, resume=nothing, stop=nothing), nothing, name=env["DISPLAY"])
    try:
        watcher.start()
    except Exception as error:
        report.problems.append(f"NOCA cannot notice when you touch the mouse or keyboard: {error}")
    finally:
        watcher.close()


def probe(env: Mapping[str, str], forced: str = "") -> Report:
    report = Report()
    if env.get("WAYLAND_DISPLAY", "").strip():
        if forced == "x11":
            report.problems.append("this is a Wayland session; NOCA does not control it through X11")
            return report
        _wayland(env, report, forced)
    elif env.get("XDG_SESSION_TYPE", "").strip() == "wayland":
        report.problems.append("this is a Wayland session, but WAYLAND_DISPLAY is not set here")
    elif env.get("DISPLAY", "").strip():
        if forced not in ("", "x11"):
            report.problems.append(f"this is an X11 session, not {forced}")
            return report
        _x11(env, report)
    else:
        report.problems.append("no graphical session was found; run this in a terminal of your desktop")
    if not report.backend:
        return report
    if report.backend != "driftwm":
        report.title = backends.title(report.backend)
        shortcuts = backends.shortcuts(report.backend)
        report.resume, report.stop = shortcuts.resume_text, shortcuts.stop_text
        try:
            lock, limits = backends.lock_probe(report.backend, env)
            report.limits = [*limits, *backends.limits(report.backend)]
            if obstacle := lock.obstacle():
                report.problems.append(obstacle)
        except (ScreenError, OSError) as error:
            report.problems.append(str(error))
    report.session = {"NOCA_SCREEN_BACKEND": report.backend}
    wanted = _ADDRESSES.get(report.backend, ())
    if report.backend != "driftwm":
        wanted += ("XDG_SESSION_ID", "XDG_CURRENT_DESKTOP")
        if report.backend != "x11":
            wanted += ("WAYLAND_DISPLAY",)
    report.session |= {name: env[name] for name in wanted if env.get(name)}
    return report


def main() -> None:
    parser = argparse.ArgumentParser(prog="noca-screen-probe")
    parser.add_argument("--backend", default="", choices=("", *SCREEN_BACKENDS))
    report = probe(os.environ, parser.parse_args().backend)
    json.dump({**asdict(report), "ready": report.ready}, sys.stdout)
    print()


if __name__ == "__main__":
    main()
