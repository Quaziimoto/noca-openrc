# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""The only things the voice session of Claude can do, as an MCP tool server."""

import base64
import io
import json
import os
import time
from collections.abc import Callable
from typing import Any

from PIL import Image

from . import apps
from .control import Control, Refused

VIEW_WIDTH = 1536
APP_WAIT = 6.0  # seconds for a new window to appear
PAGE_CHARACTERS = 40000
FRESH_SECONDS = 25.0  # NOCA forgets a screenshot after 30.
_DIRECTIONS = ["up", "down", "left", "right"]


def _schema(required: str = "", **properties: dict) -> dict:
    return {"type": "object", "properties": properties, "required": required.split(), "additionalProperties": False}


_INT, _TEXT = {"type": "integer"}, {"type": "string"}
_AT = {"monitor": {**_INT, "description": "Monitor number from look"}, "x": _INT, "y": _INT}
_AFTER = " Coordinates are pixels in that monitor's latest picture. Returns a new picture."
TOOLS = [
    ("look", "See the screen: one picture per monitor, and the open windows.", _schema(monitor=_INT)),
    ("click", "Click." + _AFTER, _schema("monitor x y", **_AT, button={"enum": ["left", "right", "middle"]}, count={"enum": [1, 2, 3]})),
    ("drag", "Drag with the left button on one monitor." + _AFTER, _schema("monitor x y to_x to_y", **_AT, to_x=_INT, to_y=_INT)),
    ("scroll", "Scroll at a point." + _AFTER, _schema("monitor x y direction", **_AT, direction={"enum": _DIRECTIONS}, amount={"type": "integer", "minimum": 1, "maximum": 20})),
    ("type_text", "Type into the focused window. Look first: it must be the right one.", _schema("text", text=_TEXT)),
    ("press_keys", "Press one key or a chord, such as ['enter'] or ['ctrl','l'].", _schema("keys", keys={"type": "array", "items": _TEXT, "minItems": 1, "maxItems": 4})),
    ("open_app", "Open one of the user's installed applications by name. 'browser', 'file manager', 'mail' and 'text editor' open their default one. Always use this instead of clicking an icon you would have to guess.", _schema("name", name=_TEXT)),
    ("wait", "Wait for the screen to change, then look.", _schema("seconds", seconds={"type": "number", "minimum": 0.2, "maximum": 10})),
    ("browser_open", "Open a web address in NOCA's own browser window, which is not the user's. For using or reading a website yourself. Returns the text of the page: no need to read it again.", _schema("url", url=_TEXT)),
    ("browser_read", "Read the text and numbered elements of the page in NOCA's browser. Long pages come in parts.", _schema(start=_INT)),
    ("browser_scroll", "Scroll the page in NOCA's browser to load or reach more of it.", _schema("direction", direction={"enum": ["up", "down"]})),
    ("browser_click", "Click a numbered element in NOCA's browser.", _schema("index", index=_INT)),
    ("browser_type", "Type into a numbered element in NOCA's browser.", _schema("index text", index=_INT, text=_TEXT)),
    ("ask_user", "Ask the user aloud and wait for the spoken answer. Required, with yes_no, before sending, buying, deleting or anything else hard to undo.", _schema("question yes_no", question=_TEXT, yes_no={"type": "boolean"})),
]


class ScreenTools:
    """`send(service, method, path, body)` and `view()` reach NOCA through the sandbox."""

    def __init__(self, noca, control: Control, ask: Callable[[str, bool], str], *, settle: float = 0.35) -> None:
        self._noca, self._control, self._ask, self._settle = noca, control, ask, settle
        self._state_id: str | None = None
        self._looked_at = 0.0
        self._monitors: list[tuple[int, int, int, int]] = []
        self._scales: list[float] = []
        self._browser: str | None = None

    def call(self, name: str, arguments: dict[str, Any]) -> list[dict]:
        task = self._control.current()
        self._control.check(task)
        if name == "ask_user":
            answer = self._ask(arguments["question"], arguments["yes_no"])
            self._control.check(task)
            return [_text(answer)]
        handler = getattr(self, f"_do_{name}")
        self._guard = lambda: self._control.check(task)
        return handler(**arguments)

    def _send(self, service: str, method: str, path: str, body: dict | None = None) -> dict:
        self._guard()
        status, answer = self._noca.send(service, method, path, body)
        if status != 200 or answer.get("ok") is False or answer.get("success") is False:
            raise Refused(f"NOCA refused: {json.dumps(answer.get('error') or answer)[:600]}")
        return answer

    # -- the screen

    def _do_look(self, monitor: int | None = None, *, focused: bool = False) -> list[dict]:
        self._guard()
        self._looked_at = time.monotonic()
        self._state_id, picture = self._noca.view()
        # Not /accessibility/windows: that leaves the monitors out.
        roots = self._send("computer", "GET", "/accessibility/roots")["data"]["roots"]
        displays = [root["bounds"] for root in roots if root["kind"] == "display"]
        self._monitors = sorted(
            (int(b["x"]), int(b["y"]), int(b["width"]), int(b["height"])) for b in displays
        ) or [(0, 0, *picture.size)]
        self._scales = [min(1.0, VIEW_WIDTH / width) for _, _, width, _ in self._monitors]
        windows = self._windows(roots)
        if focused and monitor is None:
            # One picture is quicker to send and to understand than all of them.
            monitor = next((window["monitor"] for window in windows if window["focused"]), None)
        content = [_text("Windows: " + json.dumps(windows))]
        for index, (x, y, width, height) in enumerate(self._monitors, 1):
            if monitor in (None, index):
                scale = self._scales[index - 1]
                view = picture.crop((x, y, x + width, y + height)).convert("RGB")
                view = view.resize((round(width * scale), round(height * scale)), Image.LANCZOS)
                content += [_text(f"Monitor {index}, {view.width}x{view.height}:"), _picture(view)]
        return content

    def _windows(self, roots: list[dict]) -> list[dict]:
        found = []
        for root in roots:
            if root["kind"] != "window":
                continue
            where = None
            if b := root.get("bounds"):  # Some desktops do not say where a window is.
                x, y = b["x"] + b["width"] / 2, b["y"] + b["height"] / 2
                where = next(
                    (i for i, (left, top, w, h) in enumerate(self._monitors, 1) if left <= x < left + w and top <= y < top + h),
                    None,
                )
            found.append({"app": root.get("app_name"), "title": root.get("title"), "monitor": where, "focused": root.get("focused")})
        return found

    def _point(self, monitor: int, x: int, y: int) -> dict:
        if not 1 <= monitor <= len(self._monitors):
            raise Refused("Look first, then use a monitor number from the answer.")
        left, top, width, height = self._monitors[monitor - 1]
        scale = self._scales[monitor - 1]
        if not (0 <= x < width * scale and 0 <= y < height * scale):
            raise Refused("That point is outside the picture.")
        return {"point": {"space": "capture_px", "x": left + int((x + 0.5) / scale), "y": top + int((y + 0.5) / scale)}}

    def _act(self, path: str, monitor: int | None, **body: Any) -> list[dict]:
        if self._state_id is None:
            raise Refused("Look first.")
        if time.monotonic() - self._looked_at > FRESH_SECONDS:
            return [_text("NOT done: your picture was too old. This is the screen now; try again."), *self._do_look()]
        self._send("computer", "POST", path, {"state_id": self._state_id, **body})
        time.sleep(self._settle)
        return self._do_look(monitor, focused=True)

    def _do_click(self, monitor: int, x: int, y: int, button: str = "left", count: int = 1) -> list[dict]:
        return self._act("/mouse/click", monitor, target=self._point(monitor, x, y), button=button, count=count)

    def _do_drag(self, monitor: int, x: int, y: int, to_x: int, to_y: int) -> list[dict]:
        start, end = self._point(monitor, x, y), self._point(monitor, to_x, to_y)
        return self._act("/mouse/drag", monitor, **{"from": start, "to": end})

    def _do_scroll(self, monitor: int, x: int, y: int, direction: str, amount: int = 5) -> list[dict]:
        return self._act("/mouse/scroll", monitor, target=self._point(monitor, x, y), direction=direction, amount=amount)

    def _do_type_text(self, text: str) -> list[dict]:
        return self._act("/keyboard/type", None, target={"focused": True}, text=text)

    def _do_press_keys(self, keys: list[str]) -> list[dict]:
        if len(keys) == 1:
            return self._act("/keyboard/keyPress", None, target={"focused": True}, key=keys[0])
        return self._act("/keyboard/hotkey", None, target={"focused": True}, keys=keys)

    def _do_wait(self, seconds: float) -> list[dict]:
        time.sleep(min(10.0, max(0.2, seconds)))
        return self._do_look()

    def _do_open_app(self, name: str) -> list[dict]:
        known = apps.installed(os.environ)
        found = apps.find(name, known)
        if len(found) != 1:
            names = sorted({app.name for app in found or known.values() if found or not app.hidden}, key=str.casefold)
            problem = "Several match" if found else "Nothing by that name. Installed"
            raise Refused(f"Nothing was opened. {problem}: {', '.join(names)[:3000]}")
        before = self._count_windows()
        self._guard()
        apps.start(found[0], os.environ)
        deadline = time.monotonic() + APP_WAIT
        while self._count_windows() <= before and time.monotonic() < deadline:
            time.sleep(0.15)
        time.sleep(self._settle)
        return [_text(f"Started {found[0].name}. If you see no new window yet, wait."), *self._do_look(focused=True)]

    def _count_windows(self) -> int:
        roots = self._send("computer", "GET", "/accessibility/windows")["data"]["roots"]
        return sum(root["kind"] == "window" for root in roots)

    # -- NOCA's browser

    def _page(self, path: str, **body: Any) -> dict:
        if self._browser is None:
            self._browser = self._send("browser", "POST", "/session/initiate", {"browser_args": []})["session_id"]
        try:
            return self._send("browser", "POST", path, {"session_id": self._browser, **body})
        except Refused:
            self._browser = None
            raise

    def _do_browser_open(self, url: str) -> list[dict]:
        if not url.lower().startswith(("http://", "https://")):
            raise Refused("Only http and https addresses.")
        self._page("/navigation/go_to_url", url=url)
        return self._do_browser_read()

    def _do_browser_read(self, start: int = 0) -> list[dict]:
        page = self._page("/state/get_current_state")["result"]
        body = str(page.get("interactive_elements") or "")
        start = max(0, start)
        part = body[start : start + PAGE_CHARACTERS]
        rest = len(body) - start - len(part)
        tabs = [tab.get("title") for tab in page.get("tabs") or []]
        head = f"{page.get('title')}\n{page.get('url')}\nTabs: {tabs}\n"
        scroll = page.get("scroll_info") or {}
        head += f"Pixels above the view: {scroll.get('pixels_above')}, below: {scroll.get('pixels_below')}\n\n"
        tail = f"\n\n[{rest} more characters: browser_read with start={start + len(part)}]" if rest > 0 else ""
        return [_text(head + part + tail)]

    def _do_browser_click(self, index: int) -> list[dict]:
        self._page("/interaction/click_element", index=index)
        time.sleep(self._settle)
        return self._do_browser_read()

    def _do_browser_scroll(self, direction: str) -> list[dict]:
        self._page("/interaction/scroll", x=0, y=700 if direction == "down" else -700)
        return self._do_browser_read()

    def _do_browser_type(self, index: int, text: str) -> list[dict]:
        self._page("/interaction/input_text", index=index, text=text)
        return self._do_browser_read()


def _text(text: str) -> dict:
    return {"type": "text", "text": text}


def _picture(image: Image.Image) -> dict:
    data = io.BytesIO()
    image.save(data, "JPEG", quality=85)
    return {"type": "image", "mimeType": "image/jpeg", "data": base64.b64encode(data.getvalue()).decode()}


def answer(tools: ScreenTools, message: dict) -> dict | None:
    """Handle one MCP message. Notifications have no answer."""
    if "id" not in message:
        return None
    method, params = message.get("method"), message.get("params") or {}
    if method == "initialize":
        result: dict = {
            "protocolVersion": params.get("protocolVersion", "2025-06-18"),
            "capabilities": {"tools": {}},
            "serverInfo": {"name": "noca", "version": "1"},
        }
    elif method == "ping":
        result = {}
    elif method == "tools/list":
        result = {"tools": [{"name": n, "description": d, "inputSchema": s} for n, d, s in TOOLS]}
    elif method == "tools/call" and params.get("name") in {name for name, _, _ in TOOLS}:
        try:
            result = {"content": tools.call(params["name"], params.get("arguments") or {})}
        except Refused as error:
            result = {"content": [_text(str(error))], "isError": True}
        except Exception as error:  # The session must survive one failed action.
            result = {"content": [_text(f"Failed: {type(error).__name__}: {error}"[:600])], "isError": True}
    else:
        return {"jsonrpc": "2.0", "id": message["id"], "error": {"code": -32601, "message": "not supported"}}
    return {"jsonrpc": "2.0", "id": message["id"], "result": result}
