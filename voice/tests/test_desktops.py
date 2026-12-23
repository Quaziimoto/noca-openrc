# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Voice control on other desktops than driftwm."""

import json
import socket
import tempfile
import threading
import unittest
from pathlib import Path

from noca_voice import desktop
from noca_voice.control import Control
from noca_voice.tools import ScreenTools
from PIL import Image


class SwitchTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.runtime = Path(folder.name)
        self.env = {"XDG_RUNTIME_DIR": folder.name, "WAYLAND_DISPLAY": "wayland-9"}

    def record(self, name):
        (self.runtime / "noca-screen-session").mkdir()
        (self.runtime / "noca-screen-session/NOCA_SCREEN_BACKEND").write_text(name)

    def test_without_a_record_it_is_driftwm(self):
        self.assertIsInstance(desktop.open_switch(self.env), desktop.DriftwmSwitch)

    def test_elsewhere_it_asks_noca_control(self):
        self.record("sway")
        (self.runtime / "noca-control").mkdir()
        states, asked = {"state": "off"}, []
        listener = socket.socket(socket.AF_UNIX)
        self.addCleanup(listener.close)
        listener.bind(str(self.runtime / "noca-control/socket"))
        listener.listen()

        def serve():
            connection, _ = listener.accept()
            with connection, connection.makefile("rw") as stream:
                for line in stream:
                    request = json.loads(line)["ask"]
                    asked.append(request)
                    states["state"] = {"start": "active", "stop": "off"}.get(request, states["state"])
                    stream.write(json.dumps({"answer": states}) + "\n")
                    stream.flush()

        threading.Thread(target=serve, daemon=True).start()
        switch = desktop.open_switch(self.env)
        self.addCleanup(switch.close)
        control = Control(switch)
        self.assertIsNone(control.begin())
        self.assertTrue(control.end())
        self.assertEqual(asked, ["status", "start", "status", "stop"])


class UnknownPlaceTests(unittest.TestCase):
    def test_a_window_whose_place_is_unknown_has_no_monitor(self):
        class Noca:
            def view(self):
                return "state", Image.new("RGB", (200, 100))

            def send(self, service, method, path, body):
                display = {"kind": "display", "bounds": {"x": 0, "y": 0, "width": 200, "height": 100}}
                window = {"kind": "window", "app_name": "foot", "title": "shell", "focused": True}
                return 200, {"ok": True, "data": {"roots": [display, window]}}

        class Allowed:
            def check(self, task): ...

            def current(self):
                return 1

        content = ScreenTools(Noca(), Allowed(), lambda *_: "yes").call("look", {})
        self.assertIn('"monitor": null', content[0]["text"])


if __name__ == "__main__":
    unittest.main()
