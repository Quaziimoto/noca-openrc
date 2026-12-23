# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Puts the parts of each backend together, for noca-control and the controller."""

from __future__ import annotations

from collections.abc import Callable, Mapping
from dataclasses import dataclass
from types import SimpleNamespace

from computer_controller.platforms.linux.screen import kde, lock, windows
from computer_controller.platforms.linux.screen.control import Parts
from computer_controller.platforms.linux.screen.control_client import (
    ControlClient,
    ControlError,
    control_path,
)
from computer_controller.platforms.linux.screen.native import (
    PlacedWindow,
    ScreenError,
    ScreenVisualNative,
)
from computer_controller.platforms.linux.screen.touch import EvdevWatcher, Shortcuts
from computer_controller.platforms.linux.screen.wayland import ScreenLayout, WaylandScreen
from computer_controller.platforms.linux.wayland_client import WaylandError, socket_path

_KEYS_LIMIT = "The program in front also receives the two shortcuts"
_LOCK_LIMIT = (
    "This desktop does not say when it is locked. NOCA knows the usual lock programs, "
    "and notices others up to two seconds late"
)
_NIRI_LOCK_LIMIT = (
    "The login service (elogind) does not answer, so NOCA only notices the usual lock programs. "
    "With another one, stop it yourself before you leave"
)
_KDE_LIMITS = (
    "Plasma asks you once which monitors NOCA may see and whether it may use the mouse and keyboard",
    "NOCA can only type characters that are in your keyboard layout",
    _KEYS_LIMIT,
)
_X11_LOCK_LIMIT = (
    "X11 does not say when the screen is locked, so NOCA only notices the usual lock programs. "
    "With another one, stop it yourself before you leave"
)


@dataclass(frozen=True)
class Kind:
    """One Wayland desktop with the wlroots protocols."""

    windows: type
    title: str
    limits: tuple[str, ...]
    # Whether the pointer can be followed through screen capture.
    follows_pointer: bool = True


KINDS = {
    "sway": Kind(windows.SwayWindows, "Sway", (_LOCK_LIMIT, _KEYS_LIMIT)),
    "wlroots": Kind(
        windows.ToplevelWindows,
        "a compositor with the wlroots protocols",
        ("This desktop does not say where windows are, only which one has focus", _LOCK_LIMIT, _KEYS_LIMIT),
    ),
    "hyprland": Kind(
        windows.HyprlandWindows,
        "Hyprland",
        (_KEYS_LIMIT,),
    ),
    "niri": Kind(
        windows.NiriWindows,
        "niri",
        ("niri says where floating windows are, but not tiled ones", _KEYS_LIMIT),
        follows_pointer=False,
    ),
}


def lock_probe(name: str, env: Mapping[str, str]) -> tuple[lock.LockProbe, tuple[str, ...]]:
    """How to notice the lock screen, and what that misses."""
    login = lock.LoginSession(env)
    if name == "hyprland":
        return lock.LockProbe((lambda: lock.hyprland_locked(env),)), ()
    if name == "kde":
        return lock.LockProbe((lock.kde_locked,)), ()
    if name == "niri":
        # niri tells the login service. It keeps drawing the frame while locked.
        try:
            login.locked()
        except ScreenError:
            return lock.LockProbe(), (_NIRI_LOCK_LIMIT,)
        return lock.LockProbe((login.locked,)), ()
    return lock.LockProbe(hints=(lock.locker_runs, login.locked)), ()


def title(name: str) -> str:
    return {"x11": "X11", "kde": "KDE Plasma"}.get(name) or KINDS[name].title


def limits(name: str) -> tuple[str, ...]:
    if name == "x11":
        return _X11_LOCK_LIMIT, _KEYS_LIMIT
    return _KDE_LIMITS if name == "kde" else KINDS[name].limits


def shortcuts(name: str) -> Shortcuts:
    # Plasma has its own use for Mod+Ctrl+Escape: it kills a window.
    return Shortcuts.with_backspace() if name == "kde" else Shortcuts()


class ControlledScreen(WaylandScreen):
    """What the controller sees: monitors, windows, and the state of noca-control."""

    def __init__(self, env: Mapping[str, str], kind: Kind) -> None:
        super().__init__(env)
        try:
            self.control = ControlClient(control_path(env))
            self.source = kind.windows(env, self)
            self._pointer = getattr(self.source, "pointer", None)
            self._follower = (
                windows.CursorFollower(self)
                if self._pointer is None and kind.follows_pointer
                else None
            )
        except Exception:
            self.connection.close()
            raise

    def pointer(self) -> tuple[float, float] | None:
        if self._pointer is not None:
            return self._pointer()
        return None if self._follower is None else self._follower.position(self.layout())

    def close(self) -> None:
        super().close()
        self.control.close()


class KdeScreen(WaylandScreen):
    """What the controller sees on Plasma. The pictures come from noca-control."""

    def __init__(self, env: Mapping[str, str]) -> None:
        super().__init__(env)
        self.control = ControlClient(control_path(env))
        self.source = kde.KWin(env)

    def capture_output(self, name: str):
        return kde.read_saved(*self.control.ask("picture", name=name))

    def pointer(self) -> tuple[float, float] | None:
        return self.source.pointer()

    def close(self) -> None:
        super().close()
        self.control.close()
        self.source.close()


class ControlledVisualNative(ScreenVisualNative):
    errors = (WaylandError, ScreenError, ControlError)

    def __init__(self, name: str, *, open_screen=None, **more) -> None:
        self.provider, self.prefix = f"linux-{name}", name
        if name == "kde":
            self.capture_backend, self.lasting_ids = "desktop-portal", kde.KWin.lasting_ids
            open_screen = open_screen or KdeScreen
        else:
            kind = KINDS[name]
            self.lasting_ids = kind.windows.lasting_ids
            open_screen = open_screen or (lambda env: ControlledScreen(env, kind))
        super().__init__(open_screen=open_screen, **more)

    def _control(self, screen) -> str:
        return screen.control.state()

    def _windows(self, screen, layout: ScreenLayout) -> tuple[PlacedWindow, ...]:
        return screen.source.windows(layout)

    def _pointer(self, screen) -> tuple[float, float] | None:
        return screen.pointer()


def _build_x11(env: Mapping[str, str], allowed: Callable[[], bool]) -> Parts:
    from computer_controller.platforms.linux.screen.frame import X11Frame
    from computer_controller.platforms.linux.screen.touch_x11 import X11Watcher
    from computer_controller.services import input_controller

    display = env.get("DISPLAY", "").strip()
    if not display:
        raise ScreenError("DISPLAY is not set")
    backend = input_controller._GatedXTestBackend(allowed)
    backend.let_go()
    return Parts(
        owned=input_controller.OwnedInput(backend, allowed),
        frame=X11Frame(display),
        lock=lock_probe("x11", env)[0],
        watch=lambda hand, lost: X11Watcher(hand, lost, name=display),
        limits=limits("x11"),
        closing=[backend],
    )


def _build_kde(env: Mapping[str, str], allowed: Callable[[], bool]) -> Parts:
    from computer_controller.platforms.linux.screen.frame import WaylandFrame
    from computer_controller.platforms.linux.screen.layout_keys import session_keymap
    from computer_controller.services import input_controller

    path = socket_path(env)
    screen = WaylandScreen(env)
    desktop = kde.KdeDesktop(env, screen)
    backend = input_controller._PortalBackend(
        desktop, lambda: session_keymap(env, path), lambda: kde.layout_number()
    )
    return Parts(
        owned=input_controller.OwnedInput(backend, allowed),
        frame=WaylandFrame(path),
        lock=lock_probe("kde", env)[0],
        watch=EvdevWatcher,
        shortcuts=shortcuts("kde"),
        limits=limits("kde"),
        sharing=desktop,
        closing=[desktop, screen],
    )


def build(name: str, env: Mapping[str, str], allowed: Callable[[], bool]) -> Parts:
    """The parts with which noca-control guards this desktop."""
    if name == "x11":
        return _build_x11(env, allowed)
    if name == "kde":
        return _build_kde(env, allowed)
    from computer_controller.platforms.linux.screen.frame import WaylandFrame
    from computer_controller.services import input_controller

    kind = KINDS[name]
    screen = WaylandScreen(env)
    source = kind.windows
    ask = getattr(source, "pointer", None)

    def cursor() -> tuple[float, float]:
        if ask is None:
            raise ScreenError("this desktop does not say where the pointer is")
        return source(env, screen).pointer()

    # The interface that the driftwm backend already uses.
    screen.ipc = SimpleNamespace(
        remote_input=lambda: "active" if allowed() else "off", cursor=cursor
    )
    probe, more_limits = lock_probe(name, env)
    return Parts(
        owned=input_controller.OwnedInput(input_controller._WaylandBackend(screen=screen), allowed),
        frame=WaylandFrame(socket_path(env)),
        lock=probe,
        watch=EvdevWatcher,
        shortcuts=shortcuts(name),
        limits=more_limits + limits(name),
        closing=[screen],
    )


def visual_native(name: str, env: Mapping[str, str]):
    """What the controller sees of this desktop."""
    if name == "x11":
        from computer_controller.platforms.linux.screen.x11_native import X11ScreenNative

        return X11ScreenNative(env=env)
    return ControlledVisualNative(name, env=env)


__all__ = ["KINDS", "ControlledScreen", "ControlledVisualNative", "Kind", "build", "visual_native"]
