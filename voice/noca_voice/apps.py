# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Open installed applications by name, so that nobody has to guess what an icon means."""

import configparser
import os
import re
import subprocess
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from pathlib import Path

# What people call a kind of application: how to ask for the default one, and its category.
_KINDS = {
    "browser": ("x-scheme-handler/https", "WebBrowser"),
    "file manager": ("inode/directory", "FileManager"),
    "mail": ("x-scheme-handler/mailto", "Email"),
    "text editor": ("text/plain", "TextEditor"),
    "terminal": (None, "TerminalEmulator"),
}
_ALSO = {
    "web browser": "browser", "internet browser": "browser", "internet": "browser", "files": "file manager",
    "file browser": "file manager", "email": "mail", "e mail": "mail", "mail client": "mail", "editor": "text editor",
}  # fmt: skip
_OURS = ("PYTHON", "NOCA_", "CLAUDE")


@dataclass(frozen=True)
class App:
    file: Path
    name: str
    words: str
    categories: frozenset[str]
    hidden: bool


def _plain(text: str) -> str:
    return " ".join(re.findall(r"[^\W_]+", text.casefold()))


def _folders(env: Mapping[str, str]) -> list[Path]:
    home = env.get("XDG_DATA_HOME") or os.path.join(env.get("HOME", "/"), ".local/share")
    others = (env.get("XDG_DATA_DIRS") or "/usr/local/share:/usr/share").split(":")
    return [Path(folder) / "applications" for folder in (home, *others) if folder]


def installed(env: Mapping[str, str]) -> dict[str, App]:
    """Every graphical application by its desktop file id. The user's own files win."""
    found: dict[str, App | None] = {}
    for folder in _folders(env):
        for file in sorted(folder.rglob("*.desktop")):
            key = "-".join(file.relative_to(folder).parts)
            if key in found:
                continue
            found[key] = None
            parser = configparser.RawConfigParser(strict=False, interpolation=None)
            try:
                parser.read(file, encoding="utf-8")
                entry = parser["Desktop Entry"]
            except (configparser.Error, KeyError, UnicodeDecodeError, OSError):
                continue
            if entry.get("Type") != "Application" or not entry.get("Name") or not entry.get("Exec"):
                continue
            if entry.get("Hidden") == "true" or entry.get("Terminal") == "true":
                continue
            words = _plain(" ".join(entry.get(field, "") for field in ("Name", "GenericName", "Keywords")))
            categories = frozenset(entry.get("Categories", "").split(";"))
            found[key] = App(file, entry["Name"], words, categories, entry.get("NoDisplay") == "true")
    return {key: app for key, app in found.items() if app is not None}


def _default(mime: str) -> str:
    try:
        done = subprocess.run(["xdg-mime", "query", "default", mime], check=False, capture_output=True, text=True, timeout=5)
    except (OSError, subprocess.TimeoutExpired):
        return ""
    return done.stdout.strip()


def find(name: str, apps: Mapping[str, App], default: Callable[[str], str] = _default) -> list[App]:
    """One application when the name is clear, several when it is not, none when unknown."""
    wanted = re.sub(r"^(the|my|a) | (app|application|program)$", "", _plain(name))
    shown = [app for app in apps.values() if not app.hidden]
    exact = [app for app in shown if _plain(app.name) == wanted]
    if exact:
        return exact[:1]
    kind = _KINDS.get(_ALSO.get(wanted, wanted))
    if kind is not None:
        mime, category = kind
        chosen = apps.get(default(mime)) if mime else None
        return [chosen] if chosen else [app for app in shown if category in app.categories]
    if not wanted:
        return []
    for text in (lambda app: _plain(app.name), lambda app: app.words):
        matches = [app for app in shown if f" {wanted} " in f" {text(app)} "]
        if matches:
            return matches
    return []


def start(app: App, env: Mapping[str, str]) -> None:
    clean = {key: value for key, value in env.items() if not key.startswith(_OURS)}
    subprocess.Popen(
        ["gio", "launch", str(app.file)], env=clean, cwd=env.get("HOME", "/"), start_new_session=True,
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )  # fmt: skip
