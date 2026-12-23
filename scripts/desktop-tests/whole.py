# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The probe, the launcher, the controller and voice control's tools together, on a real compositor.

Only NOCA's browser and terminal controllers are stand-ins. On Wayland, /dev/input
holds the pipes that run.sh made. Usage: whole.py <expected backend>
"""

import faulthandler
import hashlib
import io
import json
import os
import shutil
import signal
import ssl
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

from noca_voice import desktop, tools
from noca_voice.control import Control
from PIL import Image

faulthandler.dump_traceback_later(70, exit=True)
SOURCE, BACKEND = Path("/src"), sys.argv[1]
# Plasma types only what is in the layout.
TEXT = os.environ.get("TEXT") or "Hello from NOCA! {1}" if BACKEND == "kde" else "Hello from NOCA é 1"
runtime, results = Path(os.environ["XDG_RUNTIME_DIR"]), []


def note(what: str, good: bool, detail="") -> None:
    results.append((what, good))
    print(f"{'ok  ' if good else 'FAIL'} {what}  {str(detail)[:900]}", flush=True)


def wait(condition, seconds=5.0) -> bool:
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if condition():
            return True
        time.sleep(0.05)
    return False


if os.environ.get("OLD"):  # The code before there was a probe, to compare driftwm with.
    report = {"backend": "driftwm", "ready": True, "problems": [], "limits": [], "session": {}}
else:
    command = [sys.executable, "-m", "computer_controller.platforms.linux.screen.probe"]
    report = json.loads(subprocess.run(command, capture_output=True, text=True, check=True).stdout)
note("the probe finds the desktop", report["backend"] == BACKEND and report["ready"], {k: report[k] for k in ("backend", "problems", "limits")})

# What `noca vm add local` and `noca vm screen on` leave behind.
work = Path(tempfile.mkdtemp())
stage, home = work / "stage", work / "screen"
stage.mkdir()
(home / "python/bin").mkdir(parents=True)
(home / "source").symlink_to(SOURCE / "controllers")
(home / "python/bin/python3.12").write_text(f'#!/bin/sh\nexec {sys.executable} "$@"\n')
(home / "python/bin/python3.12").chmod(0o755)
(stage / "screen_controller").symlink_to(home / "python/bin/python3.12")
shutil.copy(SOURCE / "internal/vm/openrc_desktop.sh", stage / "launcher.sh")
for name in ("browser_controller", "terminal_controller", "launch-persistent-chromium.sh"):
    (stage / name).write_text("#!/bin/sh\nexec sleep 1000\n")
    (stage / name).chmod(0o755)
subprocess.run(
    ["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "1",
     "-subj", "/CN=localhost", "-keyout", work / "noca-tls-key", "-out", work / "cert.pem"],
    check=True, capture_output=True,
)  # fmt: skip
(work / "tokens").write_text("sha256:" + hashlib.sha256(b"test").hexdigest() + "\n")
(work / "bin").mkdir()
(work / "bin/curl").write_text("#!/bin/sh\nexit 0\n")  # The stand-in browser never answers.
(work / "bin/curl").chmod(0o755)
session = runtime / "noca-screen-session"
session.mkdir(mode=0o700)
for name, value in report["session"].items():
    (session / name).write_text(value)
# A service knows only these about the session. The rest must come from the files.
clean = {name: os.environ[name] for name in ("HOME", "XDG_RUNTIME_DIR", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS", "PYTHONDONTWRITEBYTECODE") if name in os.environ}
clean |= {
    "PATH": f"{work}/bin:{os.environ['PATH']}", "CREDENTIALS_DIRECTORY": str(work),
    "NOCA_SERVICE_TLS_CERT_FILE": str(work / "cert.pem"), "NOCA_SERVICE_AUTH_TOKEN_FILE": str(work / "tokens"),
}  # fmt: skip
launcher = subprocess.Popen(["bash", str(stage / "launcher.sh")], env=clean, start_new_session=True)


class Noca:
    """Voice control's connection, without the sandbox between it and the controller."""

    def __init__(self) -> None:
        self._tls = ssl.create_default_context(cafile=str(work / "cert.pem"))
        self._tls.check_hostname = False

    def send(self, service, method, path, body):
        request = urllib.request.Request(
            f"https://127.0.0.1:8000{path}", method=method, data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": "Bearer test", "Content-Type": "application/json"},
        )  # fmt: skip
        try:
            with urllib.request.urlopen(request, timeout=20, context=self._tls) as reply:
                return reply.status, json.loads(reply.read())
        except urllib.error.HTTPError as error:
            return error.code, json.loads(error.read())
        except urllib.error.URLError as error:
            if path == "/accessibility/windows":
                raise
            return 0, {"error": f"nobody answers: {error.reason}"}

    def view(self):
        import base64

        status, reply = self.send("computer", "GET", "/screenshot/", None)
        if status != 200:
            raise RuntimeError(reply["error"])
        data = reply["data"]
        raw = next(value for key, value in _walk(data) if key in ("data_base64", "image_base64", "base64", "data") and isinstance(value, str))
        state = next(value for key, value in _walk(data) if key == "state_id")
        return state, Image.open(io.BytesIO(base64.b64decode(raw)))


def _walk(value):
    if isinstance(value, dict):
        for key, item in value.items():
            yield key, item
            yield from _walk(item)
    elif isinstance(value, list):
        for item in value:
            yield from _walk(item)


noca = Noca()


def up() -> bool:
    try:
        return noca.send("computer", "GET", "/accessibility/windows", None)[0] > 0
    except OSError:
        return False


note("the launcher starts everything", wait(up, 25), "")
switch = desktop.DriftwmSwitch(os.environ) if BACKEND == "driftwm" else desktop.open_switch(os.environ)
control = Control(switch, resume_wait=0.5)
screen = tools.ScreenTools(noca, control, lambda question, yes_no: "yes")


def call(name, **arguments):
    try:
        content = screen.call(name, arguments)
    except Exception as error:
        return None, f"{type(error).__name__}: {error}"
    return content, " ".join(item.get("text", "<picture>") for item in content)


note("before a task nothing is seen", call("look")[0] is None, call("look")[1])
status, reply = noca.send("computer", "GET", "/screenshot/", None)
note("off: the controller refuses a picture", status != 200, reply.get("error"))
typed = work / "typed"
terminal = ["xterm", "-u8", "-e"] if BACKEND == "x11" else ["foot"]
subprocess.Popen([*terminal, "sh", "-c", f"cat > {typed}"], stderr=subprocess.DEVNULL)
time.sleep(1.5)
trouble = control.begin()
note("voice control takes control", trouble is None and switch.state() == "active", trouble)
content, text = call("look")
note("it sees the monitors and the window", content is not None and f"Monitor {1 if BACKEND in ('x11', 'niri', 'driftwm') else 2}" in text and ("XTerm" if BACKEND == "x11" else "foot") in text, text)
if len(getattr(screen, "_monitors", ())) > 0:
    left, top, width, height = screen._monitors[-1 if BACKEND in ("sway",) else 0]
    number = len(screen._monitors) if BACKEND in ("sway",) else 1
    scale = screen._scales[number - 1]
    content, text = call("click", monitor=number, x=int(width * scale / 2), y=int(height * scale / 2))
    note("it clicks", content is not None, text)
content, text = call("type_text", text=TEXT)
note("it types", content is not None, text)
content, text = call("press_keys", keys=["enter"])
wait(lambda: typed.exists() and typed.read_text())
note("the terminal got the text", typed.exists() and typed.read_text() == TEXT + "\n", typed.exists() and typed.read_text())


class Pipes:
    """The input devices that run.sh made."""

    def __init__(self) -> None:
        self._mouse, self._keyboard = (os.open(f"/dev/input/event{number}", os.O_RDWR) for number in (1, 0))

    def mouse(self) -> None:
        os.write(self._mouse, struct.pack("llHHi", 0, 0, 2, 0, 40))

    def tap(self, *codes: int) -> None:
        for value, order in ((1, codes), (0, codes[::-1])):
            for code in order:
                os.write(self._keyboard, struct.pack("llHHi", 0, 0, 1, code, value))


class Outside:
    """driftwm runs in a window: what happens to that window comes from a hand."""

    KEYS = {125: os.environ.get("MOD", "win"), 29: "ctrl", 19: "r"}

    def __init__(self) -> None:
        from types import SimpleNamespace

        from computer_controller.platforms.linux.driftwm_screen import DriftwmScreen
        from computer_controller.services import input_controller

        outer = dict(os.environ, WAYLAND_DISPLAY=os.environ["OUTER_DISPLAY"])
        try:
            from computer_controller.platforms.linux.screen.wayland import WaylandScreen

            screen = WaylandScreen(outer)
        except ImportError:  # The code before there were other desktops.
            screen = DriftwmScreen(outer, ipc=SimpleNamespace(close=lambda: None))
        screen.ipc = SimpleNamespace(remote_input=lambda: "active", close=lambda: None)
        self._hand = input_controller._DriftwmBackend(screen=screen)
        self._hand.move(600, 300)

    def mouse(self) -> None:
        for x in range(610, 700, 10):
            self._hand.move(x, 330)

    def tap(self, *codes: int) -> None:
        for code in codes:
            self._hand.key_down(self.KEYS[code])
        for code in codes[::-1]:
            self._hand.key_up(self.KEYS[code])


if BACKEND != "x11":
    hand = Outside() if BACKEND == "driftwm" else Pipes()
    if BACKEND == "driftwm":
        time.sleep(0.5)
        if switch.state() == "paused":  # Its first position was a movement too.
            hand.tap(125, 29, 19)
            wait(lambda: switch.state() == "active")
    hand.mouse()
    note("a hand on the mouse pauses it", wait(lambda: switch.state() == "paused"), switch.state())
    status, reply = noca.send("computer", "POST", "/keyboard/type", {"state_id": screen._state_id, "target": {"focused": True}, "text": "no"})
    done = reply.get("data", {}).get("results", [{}])[0]
    note("paused: the controller does not type", done.get("dispatched") is False and done["execution"]["native_error_category"] == "paused_by_user", done or reply)
    content, text = call("press_keys", keys=["a"])
    note("paused: voice control gives up in the end", content is None, text)
    before = typed.read_text()
    hand.tap(125, 29, 19)
    note("the shortcut lets it go on", wait(lambda: switch.state() == "active"), switch.state())
    note("nothing was typed in between", typed.read_text() == before)
control.end()
note("the end of a task takes control away", switch.state() == "off")
if BACKEND != "driftwm":
    guard = subprocess.run(["pgrep", "-f", "linux.screen.control$"], capture_output=True, text=True).stdout.split()
    control.begin()
    os.kill(int(guard[-1]), signal.SIGKILL)
    time.sleep(0.3)
    status, reply = noca.send("computer", "GET", "/screenshot/", None)
    note("without noca-control the controller refuses", status != 200, reply.get("error"))
    note("and the launcher ends, to be started anew", wait(lambda: launcher.poll() is not None, 12), launcher.poll())
bad = [name for name, good in results if not good]
if bad:
    for log in ("noca_control", "computer_controller"):
        path = stage / "logs" / f"{log}.log"
        print(f"--- {log}\n", "\n".join(path.read_text().splitlines()[-25:]) if path.exists() else "no log")
print(f"== whole {BACKEND}: {len(results) - len(bad)} of {len(results)}; not: {bad}", flush=True)
os._exit(bool(bad))
