# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from noca_voice import apps
from noca_voice.agent import Agent, command, environment
from noca_voice.__main__ import Noca
from noca_voice.assistant import Assistant, spoken_and_shown
from noca_voice.control import Control, Refused
from noca_voice.listener import BLOCK, RATE, Listener
from noca_voice.tools import TOOLS, ScreenTools, answer
from noca_voice.wake import WakePhrase, is_off, is_stop, is_yes, sounds_unfinished

NOCA = WakePhrase("Hey Noca")


class WakeTests(unittest.TestCase):
    def test_what_the_recogniser_really_wrote(self):
        for text, rest in {
            "Hey Noka.": "", "Heinoka.": "", "Hinoka stop.": "stop", "He no ka stop.": "stop",
            "A noca": "", "Hey Nova, stop.": "stop", "Hey Nuka, stop": "stop",
            "Hey Noka, open my browser and look up the weather.": "open my browser and look up the weather",
        }.items():  # fmt: skip
            self.assertEqual(NOCA.command(text), rest, text)

    def test_lookalikes_are_refused(self):
        for text in ("Hey, no car is coming.", "Hey Monica, how are you?", "Hey Noah, call me later.", "Okay, no cap.",
                     "Hey, no calls today.", "They know Carl from work.", "He took a mocha.", "Hey, not a chance.", "Hinoa, call me later.", "Hey Nick, stop.", ""):  # fmt: skip
            self.assertIsNone(NOCA.command(text, anywhere=True), text)

    def test_the_phrase_counts_only_at_the_start_unless_asked(self):
        text = "And then I said hey Noka, stop"
        self.assertIsNone(NOCA.command(text))
        self.assertEqual(NOCA.command(text, anywhere=True), "stop")

    def test_other_names(self):
        self.assertEqual(WakePhrase("Hey Computer").command("Hey computer, open mail"), "open mail")
        with self.assertRaises(ValueError):
            WakePhrase("Noca")

    def test_stop(self):
        for text in ("stop", "Stop it.", "please stop now", "never mind", "Cancel that."):
            self.assertTrue(is_stop(text), text)
        for text in ("stop the music", "start", "open the bus stop page", ""):
            self.assertFalse(is_stop(text), text)

    def test_off_is_only_the_whole_phrase(self):
        for text in ("turn off", "Turn off.", "please turn off now", "Turn yourself off, please."):
            self.assertTrue(is_off(text), text)
        for text in ("turn off the lights", "turn off my music", "turn it off", "turn on", "stop", "off", ""):
            self.assertFalse(is_off(text), text)

    def test_only_a_clear_yes_is_a_yes(self):
        for text in ("Yes.", "yeah, go ahead", "Yes please", "Sure, do it", "Okay."):
            self.assertTrue(is_yes(text), text)
        for text in (None, "", "No.", "Yes, no, wait", "not yet", "yes but change the title", "hmm", "don't do it", "yesterday"):
            self.assertFalse(is_yes(text), text)


    def test_a_hanging_sentence_is_noticed(self):
        for text in ("open my", "look up", "Search for.", "open my browser and", "tell me what the...", "um."):
            self.assertTrue(sounds_unfinished(text), text)
        for text in ("open my browser.", "What time is it?", "stop", ""):
            self.assertFalse(sounds_unfinished(text), text)


class FakeSpeech:
    """Blocks carry their meaning: 0 silence, 1 speech, 2 speech with the phrase."""

    def __init__(self):
        self.texts = []

    def spotted(self, block):
        return block[0] == 2

    def speaking(self, block):
        return block[0] > 0

    def text(self, samples):
        return self.texts.pop(0)


class ListenerTests(unittest.TestCase):
    def setUp(self):
        self.speech, self.events = FakeSpeech(), []
        self.listener = Listener(self.speech, NOCA, lambda *event: self.events.append(event))

    def play(self, value, seconds):
        for _ in range(round(seconds * RATE / BLOCK)):
            self.listener.feed(np.full(BLOCK, value, np.float32))

    def spot(self):
        self.listener.feed(np.full(BLOCK, 2, np.float32))

    def test_a_request_in_one_breath(self):
        self.speech.texts = ["Hey Noka", "Hey Noka, open my mail."]
        self.spot()
        self.assertEqual(self.events, [("wake", "")])
        self.play(1, 2)
        self.play(0, 1.9)
        self.assertEqual(self.events[1:], [("hearing", "open my mail"), ("command", "open my mail")])

    def test_a_pause_in_the_middle_does_not_end_the_request(self):
        self.speech.texts = ["Hey Noka", "Hey Noka, open my browser.", "Hey Noka, open my browser and", "Hey Noka, open my browser and go to maps."]
        self.spot()
        self.play(1, 1)
        self.play(0, 1.2)
        self.play(1, 1)
        self.play(0, 2.7)  # "and" asks for more patience.
        self.assertNotIn("command", [kind for kind, _ in self.events])
        self.play(1, 1)
        self.play(0, 1.9)
        self.assertEqual(self.events[-1], ("command", "open my browser and go to maps"))

    def test_a_long_request_is_taken_whole(self):
        self.speech.texts = ["Hey Noka", "Hey Noka, a long story"]
        self.spot()
        self.play(1, 45)
        self.assertEqual(self.events, [("wake", "")])
        self.play(0, 1.9)
        self.assertEqual(self.events[-1], ("command", "a long story"))

    def test_the_last_phrase_in_one_breath_counts(self):
        self.speech.texts = ["Hey Noka", "Hey Noka, look at the screen. Hey Noga, stop"]
        self.spot()
        self.play(1, 2)
        self.play(0, 1)
        self.assertEqual(self.events[1:], [("command", "stop")])

    def test_the_request_may_come_after_a_pause(self):
        self.speech.texts = ["Hey Noka", "Hey Noka.", "Open my mail."]
        self.spot()
        self.play(0, 3)
        self.play(1, 1)
        self.play(0, 1.9)
        self.assertEqual(self.events, [("wake", ""), ("hearing", "Open my mail."), ("command", "Open my mail.")])

    def test_the_name_alone_times_out(self):
        self.speech.texts = ["Hey Noka", "Hey Noka."]
        self.spot()
        self.play(0, 11)
        self.assertEqual(self.events, [("wake", ""), ("missed", "")])

    def test_a_lookalike_does_nothing(self):
        self.speech.texts = ["Hey no car", "Hey, no car is coming."]
        self.spot()
        self.play(1, 1)
        self.play(0, 2)
        self.assertEqual(self.events, [])

    def test_speech_without_the_phrase_is_never_recognised(self):
        self.play(1, 30)  # FakeSpeech.text would raise.
        self.assertEqual(self.events, [])

    def test_answers(self):
        self.speech.texts = ["Yes."]
        self.listener.expect_answer(20)
        self.play(0, 5)
        self.play(1, 0.5)
        self.play(0, 1.9)
        self.assertEqual(self.events, [("answer", "Yes.")])
        self.listener.expect_answer(20)
        self.play(0, 19)
        self.assertEqual(len(self.events), 1)
        self.play(0, 2)
        self.assertEqual(self.events[1:], [("answer", None)])

    def test_stop_works_while_an_answer_is_expected(self):
        self.speech.texts = ["Hey Noka", "Hey Noka stop."]
        self.listener.expect_answer(20)
        self.play(0, 1)
        self.spot()
        self.play(0, 1)
        self.assertEqual(self.events, [("wake", ""), ("command", "stop")])

    def test_an_endless_sentence_ends(self):
        self.speech.texts = ["Hey Noka", "Hey Noka, blah"]
        self.spot()
        self.play(1, 61)
        self.assertEqual(self.events[-1], ("command", "blah"))


class FakeSwitch:
    def __init__(self, state="off", locked=False):
        self.value, self.locked = state, locked

    def state(self):
        return self.value

    def start(self):
        if self.locked:
            raise RuntimeError("locked")
        self.value = "active"

    def stop(self):
        self.value = "off"


class ControlTests(unittest.TestCase):
    def test_the_phrase_gives_control_and_the_end_returns_it(self):
        switch = FakeSwitch()
        control = Control(switch)
        self.assertIsNone(control.begin())
        control.check(control.current())
        self.assertTrue(control.end())
        self.assertEqual(switch.value, "off")

    def test_a_hand_pause_and_a_lock_are_respected(self):
        switch = FakeSwitch("paused")
        self.assertIn("paused", Control(switch).begin())
        self.assertEqual(switch.value, "paused")
        self.assertIn("locked", Control(FakeSwitch(locked=True)).begin())

    def test_an_old_task_can_never_act_again(self):
        control = Control(FakeSwitch())
        control.begin()
        old = control.current()
        control.end()
        control.begin()
        with self.assertRaises(Refused):
            control.check(old)
        control.check(control.current())

    def test_a_pause_is_waited_out(self):
        switch, waits = FakeSwitch(), []

        def sleep(seconds):
            waits.append(seconds)
            if len(waits) == 3:
                switch.value = "active"

        control = Control(switch, sleep=sleep)
        control.begin()
        switch.value = "paused"
        control.check(control.current())
        self.assertEqual(len(waits), 3)

    def test_a_long_pause_and_a_stop_during_a_pause_refuse(self):
        switch = FakeSwitch()
        control = Control(switch, resume_wait=1, sleep=lambda _: None)
        control.begin()
        switch.value = "paused"
        with self.assertRaisesRegex(Refused, "paused"):
            control.check(control.current())
        control = Control(switch, sleep=lambda _: control.end())
        switch.value = "off"
        control.begin()
        switch.value = "paused"
        with self.assertRaisesRegex(Refused, "stopped"):
            control.check(control.current())


class FakeNoca:
    def __init__(self):
        self.sent, self.views = [], 0
        self.answers = {}

    def view(self):
        self.views += 1
        return f"state-{self.views}", Image.new("RGB", (3840, 1080), "red")

    def send(self, service, method, path, body):
        self.sent.append((path, body))
        if path in ("/accessibility/roots", "/accessibility/windows"):
            def root(kind, x, width, **more):
                return {"kind": kind, "bounds": {"x": x, "y": 0, "width": width, "height": 1080}, **more}
            return 200, {"ok": True, "data": {"roots": [
                root("desktop", 0, 3840), root("display", 1920, 1920), root("display", 0, 1920),
                root("window", 2000, 400, app_name="mail", title="Inbox", focused=True),
            ]}}  # fmt: skip
        return self.answers.get(path, (200, {"ok": True}))


class ToolTests(unittest.TestCase):
    def setUp(self):
        self.noca, self.switch = FakeNoca(), FakeSwitch()
        self.control = Control(self.switch, resume_wait=0)
        self.control.begin()
        self.tools = ScreenTools(self.noca, self.control, lambda question, yes_no: "The user said yes.", settle=0)

    def rpc(self, name, /, **arguments):
        message = {"id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}}
        return answer(self.tools, message)["result"]

    def test_look_gives_one_picture_per_monitor(self):
        content = self.rpc("look")["content"]
        self.assertEqual([item["type"] for item in content], ["text", "text", "image", "text", "image"])
        self.assertIn('"monitor": 2', content[0]["text"])
        self.assertIn("1536x864", content[1]["text"])

    def test_clicks_land_on_the_right_monitor_and_pixel(self):
        self.rpc("look")
        self.assertNotIn("isError", self.rpc("click", monitor=2, x=768, y=432))
        path, body = next(item for item in self.noca.sent if item[0] == "/mouse/click")
        self.assertEqual(body["state_id"], "state-1")
        self.assertEqual(body["target"], {"point": {"space": "capture_px", "x": 2880, "y": 540}})
        for wrong in ({"monitor": 3, "x": 1, "y": 1}, {"monitor": 1, "x": 1600, "y": 1}):
            self.assertTrue(self.rpc("click", **wrong)["isError"])

    def test_nothing_happens_without_control(self):
        self.rpc("look")
        for state in ("paused", "off"):
            self.switch.value = state
            self.noca.sent.clear()
            for name, arguments in (
                ("click", {"monitor": 1, "x": 1, "y": 1}), ("type_text", {"text": "x"}), ("look", {}),
                ("browser_open", {"url": "https://example.com"}),
            ):  # fmt: skip
                self.assertTrue(self.rpc(name, **arguments)["isError"], name)
            self.assertEqual(self.noca.sent, [])

    def test_a_stop_in_the_middle_of_a_tool_ends_it(self):
        self.noca.answers["/session/initiate"] = (200, {"session_id": "7"})
        send = self.noca.send

        def stop_after_first(service, method, path, body):
            result = send(service, method, path, body)
            self.control.end()
            return result

        self.noca.send = stop_after_first
        self.assertTrue(self.rpc("browser_open", url="https://example.com")["isError"])
        self.assertEqual([path for path, _ in self.noca.sent], ["/session/initiate"])

    def test_refusals_reach_claude(self):
        self.rpc("look")
        self.noca.answers["/keyboard/type"] = (409, {"ok": False, "error": {"code": "paused_by_user"}})
        result = self.rpc("type_text", text="x")
        self.assertTrue(result["isError"])
        self.assertIn("paused_by_user", result["content"][0]["text"])

    def test_an_old_picture_is_never_acted_on(self):
        self.rpc("look")
        self.tools._looked_at -= 26
        result = self.rpc("click", monitor=1, x=1, y=1)
        self.assertIn("NOT done", result["content"][0]["text"])
        self.assertNotIn("/mouse/click", [path for path, _ in self.noca.sent])
        self.rpc("click", monitor=1, x=1, y=1)
        self.assertIn("/mouse/click", [path for path, _ in self.noca.sent])

    def test_an_unclear_application_is_not_opened(self):
        with mock.patch.object(apps, "start") as start:
            result = self.rpc("open_app", name="no such program")
            self.assertTrue(result["isError"])
            self.assertIn("Installed", result["content"][0]["text"])
            start.assert_not_called()
            self.switch.value = "off"
            self.rpc("open_app", name="browser")
            start.assert_not_called()

    def test_long_pages_come_in_parts(self):
        body = "a" * 40000 + "THE END"
        self.noca.answers["/session/initiate"] = (200, {"session_id": "7"})
        self.noca.answers["/state/get_current_state"] = (200, {"result": {"title": "T", "url": "u", "interactive_elements": body}})
        first = self.rpc("browser_read")["content"][0]["text"]
        self.assertIn("start=40000", first)
        self.assertNotIn("THE END", first)
        self.assertIn("THE END", self.rpc("browser_read", start=40000)["content"][0]["text"])

    def test_only_web_addresses_open(self):
        self.assertTrue(self.rpc("browser_open", url="file:///etc/passwd")["isError"])
        self.assertEqual(self.noca.sent, [])

    def test_there_is_no_terminal(self):
        self.assertFalse([name for name, _, _ in TOOLS if "terminal" in name or "command" in name or "file" in name])
        reply = answer(self.tools, {"id": 1, "method": "tools/call", "params": {"name": "terminal"}})
        self.assertIn("error", reply)


CLAUDE = """
import json, sys
for line in sys.stdin:
    message = json.loads(line)
    if message["type"] == "control_request":
        print(json.dumps({"type": "result", "subtype": "error_during_execution", "is_error": True}), flush=True)
        continue
    text = message["message"]["content"]
    if text == "die": sys.exit(1)
    if text != "hang": print(json.dumps({"type": "result", "subtype": "success", "result": "did " + text}), flush=True)
"""


class AgentTests(unittest.TestCase):
    def setUp(self):
        self.results = []
        self.agent = Agent([sys.executable, "-c", CLAUDE], tempfile.gettempdir(), lambda *r: self.results.append(r), log=None)
        self.addCleanup(self.agent.close)

    def wait(self, count):
        deadline = time.monotonic() + 5
        while len(self.results) < count and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertEqual(len(self.results), count)

    def test_requests_interrupts_and_crashes(self):
        self.agent.ask("one")
        self.wait(1)
        self.agent.ask("hang")
        self.agent.interrupt()
        self.agent.ask("two")
        self.wait(3)
        self.agent.ask("die")
        self.wait(4)
        self.agent.ask("three")
        self.wait(5)
        self.assertEqual([r for r in self.results if r[1]], [("did one", True), ("did two", True), ("did three", True)])

    def test_claude_gets_only_our_tools(self):
        line = command(["python", "-m", "noca_voice", "bridge", "/s"], "Noca", None)
        self.assertEqual(line[line.index("--tools") + 1], "WebSearch")
        self.assertEqual(line[line.index("--allowedTools") + 1], "mcp__noca,WebSearch")
        self.assertEqual(line[line.index("--setting-sources") + 1], "")
        self.assertIn("--strict-mcp-config", line)
        self.assertIn("--no-session-persistence", line)
        self.assertEqual(environment({"CLAUDECODE": "1", "CLAUDE_CODE_X": "1", "HOME": "/h"}), {"HOME": "/h"})


class FakeVoice:
    def __init__(self):
        self.said, self.silenced = [], 0

    def say(self, text):
        self.said.append(text)

    def chime(self, up=True):
        pass

    def silence(self):
        self.silenced += 1


class FakeAgent:
    def __init__(self, done, doing):
        self.doing = doing
        self.done, self.asked, self.interrupted = done, [], 0

    def ask(self, text):
        self.asked.append(text)

    def interrupt(self):
        self.interrupted += 1


class FakeLabel:
    def __init__(self):
        self.shown = []

    def show(self, *item):
        self.shown.append(item)


class AssistantTests(unittest.TestCase):
    def setUp(self):
        self.switch, self.voice, self.label = FakeSwitch(), FakeVoice(), FakeLabel()
        self.control = Control(self.switch)
        self.turned_off = []
        self.assistant = Assistant(
            NOCA, self.control, self.voice, self.label, FakeAgent, lambda: self.turned_off.append(list(self.voice.said))
        )
        self.assistant.listener = Listener(FakeSpeech(), NOCA, self.assistant.heard)
        self.agent = self.assistant.agent

    def until(self, condition):
        deadline = time.monotonic() + 5
        while not condition() and time.monotonic() < deadline:
            time.sleep(0.005)
        self.assertTrue(condition())

    def test_a_whole_task(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked == ["open mail"])
        self.assertEqual(self.switch.value, "active")
        self.agent.done("Your mail is open.", True)
        self.until(lambda: self.voice.said == ["Your mail is open."])
        self.assertEqual(self.switch.value, "off")
        self.until(lambda: self.label.shown[-1][0] == "listening")

    def test_what_is_going_on_is_said_once_and_shown(self):
        self.assistant.heard("command", "weather in paris")
        self.until(lambda: self.agent.asked)
        search = {"name": "WebSearch", "input": {"query": "paris weather"}}
        self.agent.doing("Let me look that up.", None)
        self.agent.doing("", search)
        self.assertEqual(self.label.shown[-1], ("working", "Searching the web", "paris weather"))
        self.agent.doing("One more search.", None)
        self.agent.doing("", search)
        self.until(lambda: self.voice.said == ["Let me look that up."])
        self.agent.doing("It is cold.", None)
        self.agent.done("It is cold.", True)
        self.until(lambda: self.voice.said == ["Let me look that up.", "It is cold."])

    def test_stop_takes_control_away_before_anything_else(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked)
        self.agent.interrupt = lambda: self.assertEqual(self.switch.value, "off")
        self.assistant.heard("command", "stop")
        self.agent.done("too late", True)
        self.until(lambda: self.voice.said == ["Stopped."])

    def test_turn_off_ends_the_task_and_says_goodbye_first(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked)
        self.assistant.heard("command", "turn off")
        self.assertEqual(self.switch.value, "off")
        self.assertEqual(self.agent.interrupted, 1)
        self.until(lambda: self.turned_off == [["Goodbye."]])
        self.assertEqual(self.agent.asked, ["open mail"])

    def test_turn_off_something_else_is_a_request(self):
        self.assistant.heard("command", "turn off the lights")
        self.until(lambda: self.agent.asked == ["turn off the lights"])
        self.assertEqual(self.turned_off, [])

    def test_the_stop_shortcut_ends_the_task(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked)
        self.switch.value = "off"
        self.assistant.watch()
        self.assertEqual(self.agent.interrupted, 1)
        self.assertFalse(self.control.working)

    def test_a_hand_pause_is_shown_and_not_undone_by_voice(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked)
        self.switch.value = "paused"
        self.assistant.watch()
        self.assertEqual(self.label.shown[-1][0], "paused")
        self.until(lambda: len(self.voice.said) == 1 and "mod control R" in self.voice.said[0])
        self.assistant.heard("command", "go on")
        self.until(lambda: len(self.voice.said) == 2)
        self.assertIn("I am paused", self.voice.said[1])
        self.assertEqual(self.switch.value, "paused")
        self.assertEqual(self.agent.asked, ["open mail"])

    def test_the_pause_is_spoken_once_for_each_task(self):
        self.assistant.heard("command", "open mail")
        self.until(lambda: self.agent.asked)
        for value in ("paused", "active", "paused"):
            self.switch.value = value
            self.assistant.watch()
        self.assertEqual([item[0] for item in self.label.shown[-3:]], ["paused", "working", "paused"])
        self.assistant.stop("Stopped.")
        self.until(lambda: self.voice.said[-1:] == ["Stopped."])
        self.assertEqual(len(self.voice.said), 2)

    def ask(self, reply, yes_no=True):
        self.assistant.heard("command", "send it")
        found = []
        thread = threading.Thread(target=lambda: found.append(self.assistant.ask("Send this to Dana?", yes_no)))
        thread.start()
        self.until(lambda: self.voice.said and self.assistant.listener._answer_wait is not None)
        reply()
        thread.join(5)
        return found[0]

    def test_yes(self):
        self.assertEqual(self.ask(lambda: self.assistant.heard("answer", "Yes.")), "The user said yes.")

    def test_silence_is_a_no(self):
        self.assertIn("NOT", self.ask(lambda: self.assistant.heard("answer", None)))

    def test_stop_instead_of_an_answer(self):
        self.assertIn("NOT", self.ask(lambda: self.assistant.heard("command", "stop")))
        self.assertEqual(self.switch.value, "off")

    def test_an_open_question(self):
        self.assertEqual(self.ask(lambda: self.assistant.heard("answer", "The blue one"), False), "The user said: The blue one")


class AppTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.env = {"XDG_DATA_HOME": f"{folder.name}/user", "XDG_DATA_DIRS": f"{folder.name}/system", "HOME": folder.name}
        self.add("system", "zen", "Zen", "Categories=Network;WebBrowser;")
        self.add("system", "firefox", "Firefox", "Categories=WebBrowser;")
        self.add("user", "zen-default", "Zen", "Categories=WebBrowser;\nNoDisplay=true")
        self.add("user", "hydra", "Hydra Launcher", "Categories=Game;")
        self.add("system", "code", "Visual Studio Code", "Keywords=vscode;")
        self.add("system", "htop", "Htop", "Terminal=true")
        self.add("system", "gone", "Gone", "")
        self.add("user", "gone", "Gone", "Hidden=true")
        self.apps = apps.installed(self.env)

    def add(self, where, key, name, more):
        file = Path(self.env["HOME"]) / where / "applications" / f"{key}.desktop"
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(f"[Desktop Entry]\nType=Application\nName={name}\nExec=true %u\n{more}\n")

    def names(self, wanted, default=""):
        return [app.file.stem for app in apps.find(wanted, self.apps, lambda mime: default)]

    def test_a_browser_is_the_default_browser(self):
        for wanted in ("browser", "web browser", "my browser", "the internet"):
            self.assertEqual(self.names(wanted, "zen-default.desktop"), ["zen-default"], wanted)
        self.assertCountEqual(self.names("browser"), ["zen", "firefox"])

    def test_names(self):
        self.assertEqual(self.names("zen"), ["zen"])
        self.assertEqual(self.names("Hydra"), ["hydra"])
        self.assertEqual(self.names("VSCode"), ["code"])
        for unknown in ("htop", "gone", "photoshop", "", "en"):
            self.assertEqual(self.names(unknown), [], unknown)


class ReplyTests(unittest.TestCase):
    def test_only_the_first_paragraph_is_spoken(self):
        spoken, shown = spoken_and_shown("It is **cold**,\nabout 5 degrees.\n\nSources: [Meteo](https://m.example)")
        self.assertEqual(spoken, "It is cold, about 5 degrees.")
        self.assertTrue(shown.endswith("Sources: Meteo"))


NOCA_PROGRAM = """#!%s
import json, sys
if sys.argv[1:3] == ["sandbox", "list"]:
    print(json.dumps({"sandboxes": [{"name": "s", "linked_vm": "v", "interface": "lite", "state": "ready"}]}))
elif sys.argv[1:3] == ["task", "stream"]:
    print('{"ok": true, "ready": true}', flush=True)
    for number, line in enumerate(sys.stdin, 1):
        request = json.loads(line)
        if request["path"] == "/die": sys.exit(1)
        if request["path"] == "/bad": print(json.dumps({"ok": False, "error": {"code": "unknown_route"}}), flush=True)
        else: print(json.dumps({"ok": True, "data": {"status_code": 200, "body": {"number": number}}}), flush=True)
"""


class StreamTests(unittest.TestCase):
    def test_one_connection_serves_every_request(self):
        with tempfile.TemporaryDirectory() as folder:
            program = Path(folder) / "noca"
            program.write_text(NOCA_PROGRAM % sys.executable)
            program.chmod(0o700)
            with mock.patch.dict("os.environ", NOCA_BIN=str(program)):
                noca = Noca("v")
            self.addCleanup(noca.close)
            self.assertEqual([noca.send("computer", "GET", "/x", None)[1]["number"] for _ in range(3)], [1, 2, 3])
            with self.assertRaisesRegex(RuntimeError, "unknown_route"):
                noca.send("computer", "GET", "/bad", None)
            with self.assertRaisesRegex(RuntimeError, "lost"):
                noca.send("computer", "POST", "/die", {})
            self.assertEqual(noca.send("computer", "GET", "/x", None), (200, {"number": 1}))


class LabelTests(unittest.TestCase):
    def test_every_mood_has_a_face_and_she_stays_in_her_corner(self):
        from noca_voice import desktop

        mascot = desktop.Mascot()
        alone = mascot.draw("listening")
        self.assertEqual(set(desktop._COLOURS), set(desktop._MOODS))
        for kind in desktop._MOODS:
            faces = {mascot.draw(kind, face=face).tobytes() for face in range(4)}
            self.assertGreaterEqual(len(faces), 3, kind)
            said = mascot.draw(kind, "Title", "word " * 900)
            self.assertLess(said.height, 560)
            corner = said.crop((said.width - alone.width, said.height - alone.height, said.width, said.height))
            self.assertEqual(corner.tobytes(), mascot.draw(kind).tobytes())

    def test_the_mouth_follows_the_sound(self):
        import numpy as np
        from noca_voice.speech import mouth_shapes

        sound = np.concatenate([np.full(800, level, np.float32) for level in (0, 0.2, 0.9)])
        self.assertEqual(list(mouth_shapes(sound, 10000)), [0, 1, 2])
        self.assertEqual(list(mouth_shapes(np.zeros(1600, np.float32), 10000)), [0, 0])
        self.assertEqual(len(mouth_shapes(np.zeros(0, np.float32), 10000)), 0)



if __name__ == "__main__":
    unittest.main()
