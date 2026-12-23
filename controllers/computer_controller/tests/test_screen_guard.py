# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The guard of the user's screen, without a desktop: the rules every backend shares."""

import json
import os
import socket
import struct
import tempfile
import threading
import time
import unittest
from pathlib import Path

from computer_controller.platforms.linux.screen import control, lock, probe, windows
from computer_controller.platforms.linux.screen.control_client import (
    ControlClient,
    ControlError,
    control_path,
)
from computer_controller.platforms.linux.screen.gate import ACTIVE, OFF, PAUSED, Gate, GateRefused
from computer_controller.platforms.linux.screen.kde import kwin_windows
from computer_controller.platforms.linux.screen.layout_keys import read_layout
from computer_controller.platforms.linux.screen.native import ScreenError
from computer_controller.platforms.linux.screen.portal import Stream
from computer_controller.platforms.linux.screen.touch import EvdevWatcher, Hand, Shortcuts
from computer_controller.platforms.linux.screen.touch_x11 import parse_raw
from computer_controller.platforms.linux.screen.wayland import ScreenLayout, ScreenOutput
from computer_controller.services import input_controller
from computer_controller.services.input_controller import MouseButton, _SubmissionState

MOD, CTRL, SHIFT, R, ESC, BACKSPACE, A = 125, 29, 42, 19, 1, 14, 30


def until(condition, seconds=3.0) -> bool:
    end = time.monotonic() + seconds
    while not condition():
        if time.monotonic() > end:
            return False
        time.sleep(0.005)
    return True


class GateTests(unittest.TestCase):
    def setUp(self):
        self.obstacle, self.log = None, []
        self.gate = Gate(
            release=lambda: self.log.append("release"),
            blocked=lambda: self.obstacle,
            changed=lambda state: self.log.append(state),
        )

    def test_it_is_off_at_first_and_a_pause_does_not_start_it(self):
        self.gate.pause("touched")
        self.gate.resume()
        self.assertEqual((self.gate.state, self.log), (OFF, []))

    def test_a_pause_releases_everything_and_only_a_resume_ends_it(self):
        self.gate.start()
        self.gate.pause("touched")
        self.assertEqual(self.log, [ACTIVE, "release", PAUSED])
        with self.assertRaises(GateRefused):
            self.gate.start()
        self.assertEqual(self.gate.state, PAUSED)
        self.gate.resume()
        self.assertEqual(self.gate.state, ACTIVE)

    def test_a_locked_screen_refuses_a_start_and_turns_a_resume_into_a_stop(self):
        self.gate.start()
        self.gate.pause("touched")
        self.obstacle = "the screen is locked"
        self.gate.resume()
        self.assertEqual((self.gate.state, self.gate.reason), (OFF, "the screen is locked"))
        with self.assertRaisesRegex(GateRefused, "locked"):
            self.gate.start()

    def test_without_a_frame_there_is_no_control(self):
        def broken(state):
            raise OSError("no frame")

        gate = Gate(changed=broken)
        with self.assertRaisesRegex(GateRefused, "frame"):
            gate.start()
        self.assertEqual(gate.state, OFF)


class HandTests(unittest.TestCase):
    def setUp(self):
        self.now, self.log = 0.0, []

    def hand(self, shortcuts=Shortcuts()):
        return Hand(
            pause=lambda reason: self.log.append("pause"),
            resume=lambda: self.log.append("resume"),
            stop=lambda reason: self.log.append("stop"),
            shortcuts=shortcuts,
            clock=lambda: self.now,
        )

    def test_a_small_bump_is_not_a_hand_but_a_movement_is(self):
        hand = self.hand()
        for _ in range(20):  # A slow drift never adds up.
            hand.moved(4, 0)
            self.now += 0.3
        self.assertEqual(self.log, [])
        hand.moved(8, 0)
        hand.moved(8, 0)
        self.assertIn("pause", self.log)

    def test_resume_waits_until_the_keys_are_released(self):
        hand = self.hand()
        for key in (MOD, CTRL, R):
            hand.key(key, True)
        hand.key(R, False)
        hand.key(CTRL, False)
        self.assertNotIn("resume", self.log)
        hand.key(MOD, False)
        self.assertEqual(self.log[-1], "resume")

    def test_only_the_exact_shortcuts_count(self):
        hand = self.hand()
        for key in (MOD, CTRL, SHIFT, ESC):
            hand.key(key, True)
        self.assertNotIn("stop", self.log)
        self.assertIn("pause", self.log)

    def test_stop_acts_at_once_and_can_be_another_key(self):
        for shortcuts, key in ((Shortcuts(), ESC), (Shortcuts.with_backspace(), BACKSPACE)):
            self.log.clear()
            hand = self.hand(shortcuts)
            for code in (MOD, CTRL, key):
                hand.key(code, True)
            self.assertEqual(self.log[-1], "stop", shortcuts.stop_text)


class EvdevTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        (self.root / "dev").mkdir()
        self.log, self.pipes = [], {}

    def add(self, name, key="", rel="0", mode=0o600):
        folder = self.root / "sys" / name / "device/capabilities"
        folder.mkdir(parents=True)
        for kind, value in (("key", key or "0"), ("rel", rel), ("abs", "0")):
            (folder / kind).write_text(value)
        os.mkfifo(self.root / "dev" / name, mode)
        if mode & 0o400:
            self.pipes[name] = os.open(self.root / "dev" / name, os.O_RDWR | os.O_NONBLOCK)
            self.addCleanup(os.close, self.pipes[name])

    def watcher(self):
        hand = Hand(
            pause=lambda reason: self.log.append("pause"),
            resume=lambda: self.log.append("resume"),
            stop=lambda reason: self.log.append("stop"),
        )
        found = EvdevWatcher(hand, self.log.append, devices=self.root / "dev", sysfs=self.root / "sys")
        self.addCleanup(found.close)
        return found

    def send(self, name, *events):
        for kind, code, value in events:
            os.writev(self.pipes[name], [struct.pack("llHHi", 0, 0, kind, code, value)])

    KEYBOARD = f"{1 << ESC | 1 << R | 1 << CTRL | 1 << A:x}"
    MOUSE = "10000 0 0 0 0"

    def test_no_keyboard_means_no_stop_shortcut(self):
        self.add("event0", key=self.MOUSE, rel="3")
        self.assertIn("no keyboard", self.watcher().problem())

    @unittest.skipIf(os.getuid() == 0, "root may read everything")
    def test_a_device_that_cannot_be_read_is_a_problem(self):
        self.add("event0", key=self.KEYBOARD)
        self.add("event1", key=self.MOUSE, rel="3", mode=0o000)
        self.assertIn("'input' group", self.watcher().problem())

    def test_a_press_pauses_but_a_release_and_a_repeat_do_not(self):
        self.add("event0", key=self.KEYBOARD)
        watcher = self.watcher()
        self.assertIsNone(watcher.problem())
        watcher.start()
        self.send("event0", (1, A, 0), (1, A, 2))
        time.sleep(0.05)
        self.assertEqual(self.log, [])
        self.send("event0", (1, A, 1))
        self.assertTrue(until(lambda: self.log == ["pause"]))

    def test_the_shortcut_works_across_two_keyboards(self):
        self.add("event0", key=self.KEYBOARD)
        self.add("event1", key=self.KEYBOARD)
        self.watcher().start()
        self.send("event0", (1, MOD, 1), (1, CTRL, 1))
        time.sleep(0.05)
        self.send("event1", (1, ESC, 1))
        self.assertTrue(until(lambda: "stop" in self.log))


class RawEventTests(unittest.TestCase):
    def test_it_names_the_device_and_the_axes(self):
        data = struct.pack("=HIIHHI4x", 2, 1, 0, 9, 1, 0) + struct.pack("=I", 0b101)
        data += struct.pack("=iI", 3, 1 << 31) + struct.pack("=iI", -2, 0)
        self.assertEqual(parse_raw(data), (9, 0, 0, {0: 3.5, 2: -2.0}))


class FakeInput(input_controller._BaseBackend):
    name = "fake"

    def __init__(self):
        self.log, self.result = [], _SubmissionState.SUBMITTED

    def move(self, x, y):
        self.log.append(("move", x, y))
        return self.result

    def _act(self, name, value):
        self.log.append((name, getattr(value, "value", value)))
        return self.result

    def button_down(self, button):
        return self._act("button_down", button)

    def button_up(self, button):
        return self._act("button_up", button)

    def key_down(self, key):
        return self._act("key_down", key)

    def key_up(self, key):
        return self._act("key_up", key)

    def probe(self):
        return True

    def screen_size(self):
        return 800, 600


class OwnedInputTests(unittest.TestCase):
    def setUp(self):
        self.allowed, self.backend = True, FakeInput()
        self.owned = input_controller.OwnedInput(self.backend, lambda: self.allowed)

    def test_nothing_happens_without_permission(self):
        self.allowed = False
        for action, arguments in (("move", [1, 2]), ("button_down", ["left"]), ("key_down", ["a"]), ("scroll", [1, False])):
            self.assertFalse(self.owned.perform(action, arguments))
        self.assertEqual(self.backend.log, [])

    def test_releasing_works_without_permission_but_only_what_is_held(self):
        self.owned.perform("key_down", ["shift"])
        self.owned.perform("button_down", ["left"])
        self.allowed = False
        self.owned.release_all()
        self.assertEqual(self.backend.log[-2:], [("button_up", "left"), ("key_up", "shift")])
        self.assertTrue(self.owned.perform("key_up", ["shift"]))
        self.assertEqual(len(self.backend.log), 4)

    def test_a_press_that_failed_half_way_is_still_let_go(self):
        self.backend.result = _SubmissionState.UNKNOWN
        self.assertFalse(self.owned.perform("button_down", [MouseButton.LEFT.value]))
        self.owned.release_all()
        self.assertEqual(self.backend.log[-1], ("button_up", "left"))

    def test_other_methods_cannot_be_reached(self):
        with self.assertRaises(ValueError):
            self.owned.perform("release_all", [])


class FakeFrame:
    def __init__(self):
        self.shown, self.error = [], None

    def show(self, state):
        self.shown.append(state)

    def check(self):
        if self.error:
            raise self.error

    def close(self):
        pass


class FakeWatcher:
    def __init__(self, hand, lost):
        self.hand, self.lost, self.running, self.trouble = hand, lost, True, None

    def start(self):
        pass

    def problem(self):
        return self.trouble

    def close(self):
        pass


class GuardTests(unittest.TestCase):
    """The contract of every backend that noca-control guards."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = control_path({"XDG_RUNTIME_DIR": folder.name})
        self.backend, self.frame, self.locked = FakeInput(), FakeFrame(), False

        def build(allowed):
            return control.Parts(
                owned=input_controller.OwnedInput(self.backend, allowed),
                frame=self.frame,
                lock=lock.LockProbe((lambda: self.locked,), hints=()),
                watch=FakeWatcher,
                limits=("a limit",),
            )

        self.guard = control.Guard(build, "fake")
        self.addCleanup(self.guard.close)
        self.guard.TICK = 0.01
        server = control.Server(self.guard, self.path)
        self.addCleanup(server.close)
        threading.Thread(target=server.serve, daemon=True).start()
        self.client = ControlClient(self.path)
        self.addCleanup(self.client.close)
        self.agent = input_controller._ControlBackend(client=self.client)

    def test_it_is_off_at_first_and_then_nothing_acts(self):
        self.assertEqual(self.client.state(), "off")
        self.assertEqual(self.agent.move(1, 2), _SubmissionState.NOT_SUBMITTED)
        self.assertEqual(self.backend.log, [])

    def test_a_touch_releases_and_only_the_hand_resumes(self):
        self.client.start()
        self.agent.key_down("shift")
        self.guard.watcher.hand.touched()
        self.assertEqual(self.client.state(), "paused")
        self.assertEqual(self.backend.log[-1], ("key_up", "shift"))
        self.assertEqual(self.agent.key_down("a"), _SubmissionState.NOT_SUBMITTED)
        with self.assertRaises(ControlError):
            self.client.start()
        with self.assertRaises(ControlError):
            self.client.ask("resume")
        for pressed in (True, False):
            for key in (MOD, CTRL, R):
                self.guard.watcher.hand.key(key, pressed)
        self.assertEqual(self.client.state(), "active")

    def test_whatever_is_lost_ends_it(self):
        def lock_it():
            self.locked = True

        def lose_frame():
            self.frame.error = OSError("gone")

        def lose_input():
            self.backend.probe = lambda: False

        def lose_devices():
            self.guard.watcher.trouble = "a device cannot be read"

        def lose_watcher():
            self.guard.watcher.running = False

        for lose in (lock_it, lose_frame, lose_input, lose_devices, lose_watcher):
            with self.subTest(lose.__name__):
                self.locked, self.frame.error, self.backend.probe = False, None, lambda: True
                self.guard.watcher.trouble, self.guard.watcher.running = None, True
                self.client.start()
                lose()
                self.assertTrue(until(lambda: self.client.state() == "off"))
                self.assertNotEqual(self.guard.gate.reason, "started")

    def test_a_lock_check_that_does_not_answer_counts_as_locked(self):
        def silent():
            raise ScreenError("no answer")

        self.guard.parts.lock = lock.LockProbe((silent,), hints=())
        with self.assertRaisesRegex(ControlError, "not known"):
            self.client.start()

    def test_the_socket_is_private_and_there_is_one_guard(self):
        self.assertEqual(os.stat(self.path).st_mode & 0o777, 0o600)
        self.assertEqual(os.stat(os.path.dirname(self.path)).st_mode & 0o777, 0o700)
        with self.assertRaisesRegex(RuntimeError, "already"):
            control.Server(self.guard, self.path)

    def test_nonsense_gets_an_error_and_the_connection_goes_on(self):
        for request in ("nonsense", "do"):
            with self.assertRaises(ControlError):
                self.client.ask(request)
        self.assertEqual(self.client.ask("status")["limits"], ["a limit"])

    def test_without_the_guard_the_agent_gets_an_error(self):
        lost = input_controller._ControlBackend(client=ControlClient(self.path + ".gone"))
        with self.assertRaises(ControlError):
            lost.move(1, 1)


def layout(scale=1.0) -> ScreenLayout:
    left = ScreenOutput("A", 0, 0, 1000, 500, 1000, 500)
    right = ScreenOutput("B", 1000, 0, 800, 600, 800, 600)
    return ScreenLayout((left, right), left, scale, 0, 0, 1800, 600)


class WindowTests(unittest.TestCase):
    def test_sway(self):
        def leaf(number, **more):
            rect = {"x": 10, "y": 20, "width": 300, "height": 200}
            base = {"id": number, "type": "con", "pid": 7, "name": "n", "app_id": "foot", "rect": rect, "visible": True, "focused": False}
            return base | more

        inner = {"x": 2, "y": 22, "width": 296, "height": 176}
        tree = {
            "type": "root",
            "nodes": [
                {"type": "output", "name": "__i3", "nodes": [leaf(1)]},
                {
                    "type": "output",
                    "name": "A",
                    "nodes": [leaf(2, focused=True, window_rect=inner), leaf(3, visible=False, rect={"x": -9000, "y": 0, "width": 5, "height": 5})],
                    "floating_nodes": [leaf(4, type="floating_con", app_id=None, window_properties={"class": "XTerm"})],
                },
            ],
        }
        found = {item.window_id: item for item in windows.sway_windows(tree, layout())}
        self.assertEqual(sorted(found), [2, 3, 4])
        box = found[2].bounds
        self.assertEqual((box.x, box.y, box.width, box.height), (12, 42, 296, 176))
        self.assertTrue(found[2].focused)
        self.assertEqual((found[3].visible, found[3].bounds), (False, None))
        self.assertEqual(found[4].app_id, "XTerm")

    def test_hyprland(self):
        def client(address, workspace, **more):
            base = {"address": address, "mapped": True, "hidden": False, "at": [1100, 50], "size": [200, 100], "pid": 5, "class": "foot", "title": "t"}
            return base | {"workspace": {"id": workspace}, "focusHistoryID": 0} | more

        monitors = [{"activeWorkspace": {"id": 1, "name": "1"}, "specialWorkspace": {"id": 0, "name": ""}}]
        clients = [client("0x1", 1), client("0x2", 2), client("0x3", 1, floating=True)]
        found = windows.hyprland_windows(clients, monitors, {"address": "0x3"}, layout())
        self.assertEqual([item.window_id for item in found if item.visible], [1, 3])
        self.assertEqual([item.window_id for item in found if item.focused], [3])
        self.assertEqual((found[-1].bounds.x, found[-1].bounds.width), (1100, 200))

    def test_niri_does_not_guess_where_a_tiled_window_is(self):
        def window(number, floating):
            place = {"window_size": [100, 80], "window_offset_in_tile": [1, 1]}
            place["tile_pos_in_workspace_view"] = [50, 60] if floating else None
            return {"id": number, "title": "t", "app_id": "a", "pid": 3, "workspace_id": 9, "is_focused": floating, "is_floating": floating, "layout": place}

        spaces = [{"id": 9, "output": "B", "is_active": True}]
        tiled, floating = windows.niri_windows([window(1, False), window(2, True)], spaces, layout())
        self.assertIsNone(tiled.bounds)
        self.assertTrue(tiled.visible)
        self.assertEqual((floating.bounds.x, floating.bounds.y), (1051, 61))

    def test_a_window_across_two_monitors_is_cut_to_the_larger_part(self):
        box = windows.place(layout(2.0), 900, 0, 400, 100)
        self.assertEqual((box.x, box.y, box.width, box.height), (2000, 0, 600, 200))


class ProbeTests(unittest.TestCase):
    ALL = set(probe._NEEDED)

    def choose(self, process="x", names=None, owners=None):
        return probe.choose_wayland(50, process, self.ALL if names is None else names, owners or {})

    def test_the_owner_of_the_display_decides_and_not_a_leftover_variable(self):
        self.assertEqual(self.choose(owners={"sway": 50})[0], "sway")
        self.assertEqual(self.choose(owners={"sway": 49, "niri": 50})[0], "niri")
        self.assertEqual(self.choose("labwc", owners={"sway": 49, "hyprland": 0})[0], "wlroots")

    def test_desktops_that_cannot_be_guarded_are_named(self):
        for process, title in (("gnome-shell", "GNOME"), ("cosmic-comp", "COSMIC"), ("weston", "Weston")):
            backend, why = self.choose(process)
            self.assertEqual(backend, "")
            self.assertIn(title, why)

    def test_missing_protocols_are_explained(self):
        backend, why = self.choose("other", names=self.ALL - {"zwlr_layer_shell_v1"})
        self.assertEqual(backend, "")
        self.assertIn("frame", why)

    def test_an_old_driftwm_is_not_taken_for_a_common_compositor(self):
        self.assertEqual(self.choose("driftwm")[0], "")

    def test_the_owner_of_a_socket_is_found(self):
        with tempfile.TemporaryDirectory() as folder, socket.socket(socket.AF_UNIX) as listener:
            listener.bind(f"{folder}/s")
            listener.listen()
            self.assertEqual(probe.owner(f"{folder}/s"), os.getpid())
            self.assertEqual(probe.owner(f"{folder}/none"), 0)

    def test_without_a_session_it_says_so(self):
        self.assertIn("terminal", probe.probe({}).problems[0])
        self.assertIn("WAYLAND_DISPLAY", probe.probe({"XDG_SESSION_TYPE": "wayland", "DISPLAY": ":0"}).problems[0])


KEYMAP = """
xkb_keymap {
xkb_keycodes "x" { <ESC> = 9; <AE01> = 10; <AD01> = 24; <AC10> = 47; <KP1> = 87; <AE12> = 21; };
xkb_symbols "x" {
  key <ESC>  { [ Escape ] };
  key <AE01> { [ 1, exclam ] };
  key <AD01> { type[1]= "FOUR_LEVEL", symbols[1]= [ q, Q, at, Greek_OMEGA ], symbols[2]= [ Cyrillic_shorti, Cyrillic_SHORTI ] };
  key <AC10> { type= "ALPHABETIC", symbols[1]= [ odiaeresis, Odiaeresis ], symbols[2]= [ U0436, 0x1000416 ] };
  key <KP1>  { type= "KEYPAD", [ KP_End, 1 ] };
  key <AE12> { [ dead_acute, dead_grave ] };
};
};
"""
_NAMES = {
    "exclam": 0x21, "at": 0x40, "Greek_OMEGA": 0x7D9, "Cyrillic_shorti": 0x6CA, "Cyrillic_SHORTI": 0x6EA,
    "odiaeresis": 0xF6, "Odiaeresis": 0xD6, "Escape": 0xFF1B, "KP_End": 0xFF9C, "dead_acute": 0xFE51, "dead_grave": 0xFE50,
}  # fmt: skip


def number(name):
    return _NAMES.get(name) or (ord(name) if len(name) == 1 else 0)


class LayoutTests(unittest.TestCase):
    def test_each_character_has_its_key_and_modifiers(self):
        found = read_layout(KEYMAP, number)
        self.assertEqual(found["q"], (16, ()))
        self.assertEqual(found["Q"], (16, ("shift",)))
        self.assertEqual(found["@"], (16, ("altgr",)))
        self.assertEqual(found["\u03a9"], (16, ("shift", "altgr")))
        self.assertEqual(found["\u00d6"], (39, ("shift",)))
        self.assertEqual(found["1"], (2, ()))
        self.assertNotIn("\u0439", found)

    def test_the_second_layout_and_keys_without_one(self):
        found = read_layout(KEYMAP, number, 1)
        self.assertEqual(found["\u0439"], (16, ()))
        self.assertEqual(found["\u0416"], (39, ("shift",)))
        self.assertEqual(found["!"], (2, ("shift",)))


class ReplacedDeviceTests(unittest.TestCase):
    def test_a_keyboard_that_takes_the_name_of_an_unwatched_device_is_seen(self):
        with tempfile.TemporaryDirectory() as folder:
            devices, sysfs = Path(folder, "dev"), Path(folder, "sys")
            kinds = sysfs / "event0/device/capabilities"
            devices.mkdir()
            kinds.mkdir(parents=True)
            (devices / "event0").touch()
            for name in ("key", "rel", "abs"):
                (kinds / name).write_text("0\n")
            hand = Hand(pause=lambda reason: None, resume=lambda: None, stop=lambda reason: None)
            watcher = EvdevWatcher(hand, lambda reason: None, devices=devices, sysfs=sysfs)
            self.assertFalse(watcher._present()["event0"].watched)
            (kinds / "key").write_text("20080002\n")
            self.assertTrue(watcher._present()["event0"].keyboard)


class PortalInputTests(unittest.TestCase):
    def setUp(self):
        self.sent, self.up = [], True
        test = self

        class Desktop:
            def layout(self):
                return layout()

            def notify(self, method, signature, *values):
                if test.up:
                    test.sent.append((method, *values))
                return test.up

            def stream_at(self, x, y):
                stream = Stream(7 if x < 1000 else 8, 0 if x < 1000 else 1000, 0, 1000, 500)
                return stream, x - stream.x, y - stream.y

        self.backend = input_controller._PortalBackend(Desktop(), lambda: KEYMAP, lambda: 0)

    def keys(self):
        return [values for method, *values in self.sent if method == "NotifyKeyboardKeycode"]

    def test_text_that_the_layout_lacks_is_refused_before_anything_is_typed(self):
        self.assertTrue(self.backend.supports("type", text="qQ@\n"))
        self.assertFalse(self.backend.supports("type", text="q\u4e2d"))
        self.assertEqual(self.sent, [])

    def test_a_character_holds_and_releases_its_modifiers(self):
        self.backend.text_down(ord("@"))
        self.backend.text_up(ord("@"))
        self.assertEqual(self.keys(), [[100, 1], [16, 1], [16, 0], [100, 0]])

    def test_a_shift_that_the_caller_holds_is_left_alone(self):
        for call, key in (("key_down", "shift"), ("key_down", "Q"), ("key_up", "Q"), ("key_up", "shift")):
            getattr(self.backend, call)(key)
        self.assertEqual(self.keys(), [[42, 1], [16, 1], [16, 0], [42, 0]])

    def test_the_pointer_goes_to_the_right_monitor(self):
        self.backend.move(1200, 40)
        self.assertEqual(self.sent, [("NotifyPointerMotionAbsolute", 8, 200.25, 40.25)])

    def test_without_a_session_nothing_is_said_to_have_happened(self):
        self.up = False
        self.assertEqual(self.backend.key_down("q"), _SubmissionState.NOT_SUBMITTED)


class SharingTests(unittest.TestCase):
    """A desktop that shares pictures and input only for a while."""

    def test_the_sharing_lasts_as_long_as_the_control(self):
        log = []

        class Sharing:
            trouble = None

            def open(self):
                log.append("open")
                return 0.0

            def close(self):
                log.append("close")

            def problem(self):
                return self.trouble

        sharing, locked = Sharing(), []

        def build(allowed):
            return control.Parts(
                owned=input_controller.OwnedInput(FakeInput(), allowed),
                frame=FakeFrame(),
                lock=lock.LockProbe((lambda: bool(locked),), hints=()),
                watch=FakeWatcher,
                sharing=sharing,
            )

        guard = control.Guard(build, "fake")
        self.addCleanup(guard.close)
        locked.append(1)
        with self.assertRaises(GateRefused):
            guard.answer({"ask": "start"})
        self.assertEqual(log, [])  # A locked screen shows no question.
        with self.assertRaises(GateRefused):
            guard.answer({"ask": "picture", "name": "A"})
        locked.clear()
        guard.answer({"ask": "start"})
        guard.watcher.hand.touched()
        self.assertEqual(log, ["open"])
        sharing.trouble = "your desktop ended the sharing"
        self.assertTrue(until(lambda: guard.gate.state == OFF))
        self.assertEqual((log, guard.gate.reason), (["open", "close"], sharing.trouble))

    def test_kwin_windows(self):
        base = {"title": "t", "app": "foot", "pid": 4, "x": 10, "y": 20, "width": 30, "height": 40, "shown": True, "focused": True}
        windows_found = [base | {"id": "{6f1c2a34-0000-4001-8000-000000000000}"}, base | {"id": "{b20d9e11-0000-4002-8000-000000000000}", "shown": False, "pid": 0}]
        first, second = kwin_windows(windows_found, layout())
        self.assertNotEqual(first.window_id, second.window_id)
        self.assertEqual((first.bounds.x, first.pid, second.visible, second.pid), (10, 4, False, None))


class LockTests(unittest.TestCase):
    def test_known_lockers_are_found_by_name(self):
        with tempfile.TemporaryDirectory() as folder:
            for number, name in (("10", "bash"), ("x", "swaylock")):
                (Path(folder) / number).mkdir()
                (Path(folder) / number / "comm").write_text(name + "\n")
            self.assertFalse(lock.locker_runs(Path(folder)))
            (Path(folder) / "11").mkdir()
            (Path(folder) / "11/comm").write_text("swaylock\n")
            self.assertTrue(lock.locker_runs(Path(folder)))

    def test_a_silent_hint_is_no_obstacle(self):
        def silent():
            raise ScreenError("no answer")

        self.assertIsNone(lock.LockProbe(hints=(silent,)).obstacle())
        self.assertIn("locked", lock.LockProbe(hints=(silent, lambda: True)).obstacle())


class ClientTests(unittest.TestCase):
    def test_a_request_is_never_sent_twice(self):
        with tempfile.TemporaryDirectory() as folder, socket.socket(socket.AF_UNIX) as listener:
            listener.bind(f"{folder}/s")
            listener.listen()
            got = []

            def serve():
                connection, _ = listener.accept()
                with connection:
                    got.append(json.loads(connection.recv(4096)))

            thread = threading.Thread(target=serve, daemon=True)
            thread.start()
            with self.assertRaisesRegex(ControlError, "ended the connection"):
                ControlClient(f"{folder}/s").ask("do", action="key_down", arguments=["a"])
            thread.join(2)
            self.assertEqual(len(got), 1)


if __name__ == "__main__":
    unittest.main()
