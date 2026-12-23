# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Plasma's permission: kept in a token, asked for without one, and taken back."""

import faulthandler
import os
import stat
import subprocess
import time
from pathlib import Path

from computer_controller.platforms.linux.screen.kde import KdeDesktop
from computer_controller.platforms.linux.screen.native import ScreenError
from computer_controller.platforms.linux.screen.portal import PortalSession, token_file
from computer_controller.platforms.linux.screen.wayland import WaylandScreen

faulthandler.dump_traceback_later(50, exit=True)
results = []


def note(what, good, detail=""):
    results.append(bool(good))
    print("ok  " if good else "FAIL", what, "", detail, flush=True)


def allow(answer):
    for what in ("remote-desktop", "screencast"):
        subprocess.run(
            ["gdbus", "call", "--session", "-d", "org.freedesktop.impl.portal.PermissionStore",
             "-o", "/org/freedesktop/impl/portal/PermissionStore", "-m",
             "org.freedesktop.impl.portal.PermissionStore.SetPermission", "kde-authorized", "true", what, "", f"['{answer}']"],
            check=True, capture_output=True,
        )  # fmt: skip


env = dict(os.environ)
(Path(env["XDG_RUNTIME_DIR"]) / "noca-control").mkdir(exist_ok=True)
screen = WaylandScreen(env)
note("the monitors", True, [(o.name, o.x, o.logical_width, o.pixel_width, o.scale) for o in screen.layout().outputs])
desktop = KdeDesktop(env, screen)
desktop.open()
token = token_file(env)
note("a private token is kept", token.exists() and stat.S_IMODE(token.stat().st_mode) == 0o600)
name = screen.layout().outputs[-1].name
path, width, height = desktop.save_picture(name)
note("a picture of the scaled monitor has all its pixels", (width, height) == (1280, 720), (width, height))
desktop.close()
allow("no")
begun = time.monotonic()
try:
    desktop.open()
    note("with the token there is no second question", desktop.problem() is None, f"{time.monotonic() - begun:.2f} s")
except ScreenError as error:
    note("with the token there is no second question", False, error)
subprocess.run(["pkill", "-f", "xdg-desktop-portal-kde"])
time.sleep(0.7)
note("when the desktop ends the sharing, it is noticed", desktop.problem() is not None, desktop.problem())
desktop.close()
subprocess.Popen(["/usr/lib/xdg-desktop-portal-kde"], stderr=subprocess.DEVNULL)
time.sleep(1.5)
token.unlink(missing_ok=True)
PortalSession.PATIENCE = 4.0
begun = time.monotonic()
try:
    desktop.open()
    note("without permission and token it does not start", False, "it started")
except ScreenError as error:
    note("without permission and token it does not start", True, f"{time.monotonic() - begun:.1f} s: {error}")
print(f"== consent: {sum(results)} of {len(results)}", flush=True)
os._exit(not all(results))
