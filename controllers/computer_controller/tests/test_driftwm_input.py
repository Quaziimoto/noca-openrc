# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""NOCA's mouse and keyboard in the user's driftwm session."""

from __future__ import annotations

import os
import re
import unittest
from unittest import mock

from computer_controller.contracts.scalars import MouseButton
from computer_controller.core.physical_input import (
    resolve_desktop_resource_key,
    screen_backend_enabled,
)
from computer_controller.platforms.linux.driftwm_input import DriftwmInputExecutor
from computer_controller.platforms.linux.visual import XTestInputExecutor
from computer_controller.platforms.linux.x11 import X11Unavailable
from computer_controller.services import input_controller
from computer_controller.tests.test_driftwm_screen import FakeScreen

SUBMITTED = input_controller._SubmissionState.SUBMITTED
NOT_SUBMITTED = input_controller._SubmissionState.NOT_SUBMITTED
SCREEN_MODE = {"NOCA_SCREEN_BACKEND": "driftwm", "WAYLAND_DISPLAY": "wayland-9"}


class FakeConnection:
    def __init__(self) -> None:
        self.names: dict[int, str] = {}
        self.sent: list[tuple[str, int, tuple]] = []
        self.keymaps: list[bytes] = []
        self._next = 10

    def bind(self, interface: str, _version: int) -> int:
        self._next += 1
        self.names[self._next] = interface
        return self._next

    def new_id(self) -> int:
        self._next += 1
        self.names[self._next] = {15: "keyboard", 14: "pointer"}[self._next]
        return self._next

    def request(self, target: int, opcode: int, *args, fd=None) -> None:
        if fd is not None:
            os.lseek(fd, 0, os.SEEK_SET)
            self.keymaps.append(os.read(fd, 1 << 20))
        self.sent.append((self.names[target], opcode, args))

    def roundtrip(self) -> None:
        pass


class InputTests(unittest.TestCase):
    def setUp(self) -> None:
        self.screen = FakeScreen()
        self.connection = self.screen.connection = FakeConnection()
        self.backend = input_controller._DriftwmBackend(screen=self.screen)
        self.backend._SPARE_IDLE_SECONDS = 0
        self.keymap = self.backend._keymap
        self.assertEqual(
            [item[0] for item in self.connection.sent[:2]],
            ["zwlr_virtual_pointer_manager_v1", "zwp_virtual_keyboard_manager_v1"],
        )
        self.connection.sent.clear()

    def sent(self) -> list[tuple]:
        """What was sent since the last call, without the timestamps."""
        found = []
        for target, opcode, args in self.connection.sent:
            timed = (target, opcode) in {("pointer", 1), ("pointer", 2), ("pointer", 7), ("keyboard", 1)}
            found.append((target, opcode, *(args[1:] if timed else args)))
        self.connection.sent.clear()
        return found

    def type(self, text: str):
        trace = input_controller.InputExecutionTrace()
        self.execute(input_controller.execute_type_text, text=text, trace=trace)
        return trace

    def wheel(self, x: int, y: int) -> None:
        self.execute(input_controller.execute_scroll, x=5, y=5, delta_x=x, delta_y=y)

    def execute(self, execute, **arguments):
        with mock.patch.object(input_controller, "_load_backend", return_value=self.backend):
            return execute(mock.MagicMock(), required_backend="driftwm", **arguments)

    def spare_symbols(self) -> list[str]:
        """What the spare keys type in the keymap that was sent last."""
        text = self.connection.keymaps[-1].decode()
        return re.findall(r"key <FK(?:1[3-9]|2[0-4])> .*\[ (\w+) \]", text)

    def test_a_move_spans_both_monitors(self):
        self.assertEqual(self.backend.move(2900, 40), SUBMITTED)
        self.assertEqual(
            self.sent(), [("pointer", 1, 2900, 40, 3840, 1080), ("pointer", 4)]
        )
        self.assertEqual(self.backend.pointer_position(), (2000, 10))

    def test_buttons(self):
        self.backend.button_down(MouseButton.RIGHT)
        self.backend.button_up(MouseButton.RIGHT)
        self.assertEqual(
            self.sent(),
            [("pointer", 2, 0x111, 1), ("pointer", 4), ("pointer", 2, 0x111, 0), ("pointer", 4)],
        )

    def test_scrolling_up_is_negative_and_right_is_positive(self):
        self.wheel(0, 2)
        self.wheel(3, 0)
        wheel = [item for item in self.sent() if item[1] == 7]
        self.assertEqual(
            wheel, [("pointer", 7, 0, -30 * 256, -2), ("pointer", 7, 1, 45 * 256, 3)]
        )

    def test_shift_is_held_round_a_capital(self):
        self.type("aB")
        self.assertEqual(
            self.sent(),
            [
                ("keyboard", 1, 30, 1),
                ("keyboard", 1, 30, 0),
                ("keyboard", 1, 42, 1),
                ("keyboard", 2, 1, 0, 0, 0),
                ("keyboard", 1, 48, 1),
                ("keyboard", 1, 48, 0),
                ("keyboard", 1, 42, 0),
                ("keyboard", 2, 0, 0, 0, 0),
            ],
        )

    def test_other_characters_get_a_spare_key(self):
        self.type("é😀é")
        keys = [item[2] for item in self.sent() if item[:2] == ("keyboard", 1) and item[3]]
        self.assertEqual(keys, [183, 184, 183])
        self.assertEqual(self.spare_symbols(), ["U00E9", "U1F600"])

    def test_more_characters_than_spare_keys(self):
        alphabet = "абвгдежзийклмнопрстуфхцчшщъыьэюя"
        self.type(alphabet)
        # The last twelve letters, in the keys their predecessors had.
        self.assertEqual(len(self.spare_symbols()), 12)
        self.assertEqual(self.keymap.bind("я")[1], False)
        self.assertEqual(self.keymap.bind("а")[1], True)

    def test_every_key_the_api_offers_has_a_code(self):
        from computer_controller.core import lifespan

        for key in lifespan._LINUX_VISUAL_KEYS | set(lifespan._COMMON_VISUAL_KEY_ALIASES):
            self.assertTrue(self.backend.supports("key_press", keys=(key,)), key)
        self.assertFalse(self.backend.supports("key_press", keys=("nonsense",)))

    def test_nothing_is_pressed_without_control(self):
        for state in ("paused", "off"):
            self.screen.ipc.control = state
            for call in (
                lambda: self.backend.move(1, 1),
                lambda: self.backend.button_down(MouseButton.LEFT),
                lambda: self.backend.key_down("a"),
                lambda: self.backend.key_down("é"),
            ):
                self.assertEqual(call(), NOT_SUBMITTED)
            with self.assertRaises(input_controller._InputSubmissionError):
                self.wheel(0, 1)
        self.assertEqual(self.sent(), [])

    def test_a_release_after_a_takeover_is_not_a_failed_cleanup(self):
        self.backend.button_down(MouseButton.LEFT)
        self.backend.key_down("shift")
        self.screen.ipc.control = "paused"
        self.assertEqual(self.backend.button_up(MouseButton.LEFT), SUBMITTED)
        self.assertEqual(self.backend.key_up("shift"), SUBMITTED)
        self.assertEqual(self.sent()[-1], ("keyboard", 2, 0, 0, 0, 0))

    def test_typing_stops_when_the_user_takes_over(self):
        states = iter(["active"] * 9)
        self.screen.ipc.remote_input = lambda: next(states, "paused")
        with self.assertRaises(input_controller._InputSubmissionError):
            self.type("a" * 50)
        pressed = [item for item in self.sent() if item[:2] == ("keyboard", 1) and item[3]]
        self.assertLess(len(pressed), 6)


class ExecutorTests(unittest.TestCase):
    def run_with(self, *states: str):
        native = mock.Mock()
        native.require_control.side_effect = [
            None if state == "active" else X11Unavailable(state) for state in states
        ]
        trace = input_controller.InputExecutionTrace()
        with mock.patch.object(XTestInputExecutor, "dispatch_pointer") as dispatch:
            try:
                DriftwmInputExecutor(native).dispatch_pointer(None, None, trace)
                reason = None
            except X11Unavailable as exc:
                reason = exc.reason
        return dispatch.called, reason, trace.native_error_category

    def test_a_pause_is_named_before_and_during_an_action(self):
        self.assertEqual(self.run_with("active", "active"), (True, None, None))
        self.assertEqual(self.run_with("paused_by_user")[:2], (False, "paused_by_user"))
        self.assertEqual(
            self.run_with("active", "paused_by_user"),
            (True, "paused_by_user", "paused_by_user"),
        )


class ScreenModeTests(unittest.TestCase):
    def test_only_the_switch_turns_it_on(self):
        with mock.patch.dict(os.environ, {"XDG_SESSION_TYPE": "wayland"}, clear=True):
            self.assertFalse(screen_backend_enabled())
            self.assertNotIn("driftwm", input_controller._operation_order("click"))
        env = {**SCREEN_MODE, "DISPLAY": ":0"}
        self.assertEqual(
            resolve_desktop_resource_key(platform_name="Linux", env=env),
            "desktop:wayland%3Awayland-9",
        )
        self.assertEqual(
            resolve_desktop_resource_key(platform_name="Linux", env={"DISPLAY": ":0"}),
            "desktop:x11%3A%3A0",
        )

    def test_there_is_no_way_past_the_users_pause(self):
        loaded = []

        def load(name):
            loaded.append(name)
            return None

        with (
            mock.patch.dict(os.environ, SCREEN_MODE),
            mock.patch.object(input_controller, "_load_backend", load),
        ):
            for operation in input_controller._DEFAULT_BACKEND_ORDER:
                self.assertEqual(input_controller._operation_order(operation), ("driftwm",))
            input_controller.get_input_backend_status()
            for call in (input_controller.get_screen_size, input_controller.get_pointer_position):
                with self.assertRaises(RuntimeError):
                    call()
        self.assertEqual(set(loaded), {"driftwm"})


if __name__ == "__main__":
    unittest.main()
