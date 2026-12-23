# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""`python -m noca_voice run ...` is started by `noca voice on`."""

import argparse
import fcntl
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import threading
from pathlib import Path

NOCA_TIMEOUT = 60


def runtime() -> Path:
    return Path(os.environ["XDG_RUNTIME_DIR"]) / "noca-voice"


class Noca:
    """Reaches the target through the sandbox, as every other NOCA agent does."""

    def __init__(self, vm: str) -> None:
        self._noca = os.environ.get("NOCA_BIN", "noca")
        self._lock = threading.Lock()
        self._stream: subprocess.Popen | None = None
        listed = json.loads(self._run("sandbox", "list", "-o", "json"))["sandboxes"]
        names = [item["name"] for item in listed if item.get("linked_vm") == vm and item.get("interface") == "lite" and item.get("state") == "ready"]
        if not names:
            raise RuntimeError(f"no ready Lite sandbox is linked to {vm}")
        self._sandbox = names[0]
        try:
            self._run("task", "session", "start", self._sandbox)
        except RuntimeError as error:
            if "session_running" not in str(error):
                raise

    def _run(self, *arguments: str) -> str:
        done = subprocess.run([self._noca, *arguments], capture_output=True, text=True, timeout=NOCA_TIMEOUT)
        if done.returncode:
            raise RuntimeError((done.stderr or done.stdout).strip()[-600:])
        return done.stdout

    def _ask(self, request: dict) -> dict:
        with self._lock:
            if self._stream is None or self._stream.poll() is not None:
                self._stream = subprocess.Popen(
                    [self._noca, "task", "stream", self._sandbox],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
                )  # fmt: skip
                self._stream.stdout.readline()  # It says when it is ready.
            stream = self._stream
            watchdog = threading.Timer(NOCA_TIMEOUT, stream.kill)
            watchdog.start()
            try:
                stream.stdin.write(json.dumps(request) + "\n")
                stream.stdin.flush()
                line = stream.stdout.readline()
            except OSError:
                line = ""
            finally:
                watchdog.cancel()
            if not line:
                # Never repeated here: the action may have happened.
                self.close()
                self._stream = None
                raise RuntimeError("the connection to the sandbox was lost; look at the screen before trying again")
        answer = json.loads(line)
        if not answer.get("ok"):
            raise RuntimeError(str((answer.get("error") or {}).get("code")))
        return answer["data"]

    def warm(self) -> None:
        """Open the connection before it is needed. A failure shows up in the first request."""
        threading.Thread(target=self.send, args=("terminal", "GET", "/command/working-directory", None), daemon=True).start()

    def close(self) -> None:
        if self._stream is not None:
            self._stream.kill()
            self._stream.communicate()

    def send(self, service: str, method: str, path: str, body: dict | None) -> tuple[int, dict]:
        request = {"service": service, "method": method, "path": path}
        if body is not None:
            request["json"] = json.dumps(body)
        answer = self._ask(request)
        found = answer.get("body")
        return answer["status_code"], found if isinstance(found, dict) else {"error": found}

    def view(self):
        import base64
        import io

        from PIL import Image

        answer = self._ask({"view": True})
        return answer["state_id"], Image.open(io.BytesIO(base64.b64decode(answer["screenshot"])))


def turn_off(stopping: threading.Event) -> None:
    """Run `noca off` on its own, because it ends this program too."""
    try:
        subprocess.Popen(
            [os.environ.get("NOCA_BIN", "noca"), "off", "--notify"], start_new_session=True,
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )  # fmt: skip
    except OSError:
        stopping.set()  # At least stop listening.


def run(options: argparse.Namespace) -> None:
    from .agent import Agent, command
    from .assistant import Assistant
    from .control import Control
    from .desktop import Label, open_switch
    from .listener import Listener
    from .speech import Engines, Voice, microphone
    from .tools import ScreenTools
    from .wake import WakePhrase

    folder = runtime()
    folder.mkdir(mode=0o700, exist_ok=True)
    lock = open(folder / "lock", "w")
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        sys.exit("voice control is already on")
    phrase = WakePhrase(options.name)
    engines, voice = Engines(options.models, phrase, folder), Voice(options.models)
    noca, switch = Noca(options.vm), open_switch(os.environ)
    noca.warm()
    control = Control(switch)
    address = folder / "socket"
    address.unlink(missing_ok=True)
    server = socket.socket(socket.AF_UNIX)
    server.bind(str(address))
    server.listen()
    stopping = threading.Event()
    for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(number, lambda *_: stopping.set())
    bridge = [sys.executable, "-m", "noca_voice", "bridge", str(address)]
    workplace = tempfile.mkdtemp(dir=folder)
    label = Label(os.environ, voice.mouth)
    assistant = Assistant(
        phrase, control, voice, label,
        lambda done, doing: Agent(command(bridge, phrase.phrase.split()[-1], options.model), workplace, done, doing=doing),
        lambda: turn_off(stopping),
    )  # fmt: skip
    tools = ScreenTools(noca, control, assistant.ask)
    assistant.listener = Listener(engines, phrase, assistant.heard)
    failure: list[str] = []

    def listen() -> None:
        try:
            microphone(assistant.listener.feed, stopping)
        except Exception as error:
            if not stopping.is_set():
                failure.append(f"{type(error).__name__}: {error}")
        stopping.set()

    threading.Thread(target=listen, daemon=True).start()
    status = {"ok": True, "vm": options.vm, "name": phrase.phrase, "pid": os.getpid()}
    threading.Thread(target=_serve, args=(server, tools, status, control, stopping), daemon=True).start()
    print("ready", flush=True)
    try:
        while not stopping.wait(0.5):
            assistant.watch()
    except Exception as error:
        failure.append(f"the control of the screen is gone: {error}")
    finally:
        try:
            control.end()
        except Exception:
            pass  # Without the switch there is no control to give back.
        voice.silence()
        assistant.agent.close()
        noca.close()
        label.close()
        address.unlink(missing_ok=True)
        os.rmdir(workplace)
    if failure:
        sys.exit(failure[0])


def _serve(server: socket.socket, tools, status: dict, control, stopping: threading.Event) -> None:
    while True:
        connection, _ = server.accept()
        threading.Thread(target=_client, args=(connection, tools, status, control, stopping), daemon=True).start()


def _client(connection: socket.socket, tools, status: dict, control, stopping: threading.Event) -> None:
    from .tools import answer

    with connection, connection.makefile("rw", encoding="utf-8") as stream:
        first = stream.readline().strip()
        if first == "tools":
            for line in stream:
                reply = answer(tools, json.loads(line))
                if reply is not None:
                    stream.write(json.dumps(reply) + "\n")
                    stream.flush()
            return
        if first == "quit":
            stopping.set()
        stream.write(json.dumps({**status, "working": control.working, "paused": control.working and control.paused()}) + "\n")


def bridge(address: str) -> None:
    """Claude starts this. It only joins Claude's pipes to the running assistant."""
    connection = socket.socket(socket.AF_UNIX)
    connection.connect(address)
    connection.sendall(b"tools\n")

    def forward() -> None:
        while data := os.read(0, 65536):
            connection.sendall(data)
        connection.shutdown(socket.SHUT_WR)

    threading.Thread(target=forward, daemon=True).start()
    while data := connection.recv(65536):
        view = memoryview(data)
        while view:
            view = view[os.write(1, view) :]


def main() -> None:
    parser = argparse.ArgumentParser(prog="noca_voice")
    commands = parser.add_subparsers(dest="command", required=True)
    start = commands.add_parser("run")
    start.add_argument("--vm", required=True)
    start.add_argument("--name", default="Hey Noca")
    start.add_argument("--models", type=Path, required=True)
    start.add_argument("--model")
    commands.add_parser("bridge").add_argument("address")
    options = parser.parse_args()
    if options.command == "bridge":
        bridge(options.address)
    else:
        # `noca voice on` looks for this line.
        try:
            run(options)
        except SystemExit as error:
            if error.code:
                sys.exit(f"noca-voice failed: {error.code}")
        except Exception as error:
            sys.exit(f"noca-voice failed: {error or type(error).__name__}")


if __name__ == "__main__":
    main()
