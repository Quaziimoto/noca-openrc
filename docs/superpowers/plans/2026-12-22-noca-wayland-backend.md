# NOCA Wayland Backend Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `noca vm screen on laptop` lets NOCA see and control the user's driftwm session, under the control state built in part 1.

**Architecture:** A pure-Python Wayland client and a driftwm IPC client back a second "native" class with the same methods as `X11VisualNative`, so the visual adapter, planning and HTTP API stay as they are. The mode is chosen by `NOCA_SCREEN_BACKEND=driftwm`, which only the screen launcher sets. The controller runs from this checkout's source in a private Python 3.12.

**Tech Stack:** Python 3.12, Pillow, Go, bash. No new Python dependency.

**Spec:** `docs/superpowers/specs/2026-12-22-real-screen-design.md`

## Global Constraints

- Without `NOCA_SCREEN_BACKEND=driftwm` nothing changes: same provider `linux-x11`, same backends, same errors.
- No input leaves NOCA unless driftwm reports `Active`. Refusals are `paused_by_user` and `remote_input_off`.
- No second route to input in screen mode: no `pyautogui`, no XTest, no AT-SPI actions (accessibility is off).
- When remote input is `Off`, captures and window lists are refused too: no frame on the screen means nobody is looking. Paused still allows them.
- Never on after a reboot: the switch is a link in `$XDG_RUNTIME_DIR`.
- The screen launcher does not run `run_executables.sh`: it calls `xhost +local:`, which would open the real display.
- Downloaded packages keep their signature check. Only the computer controller is ours.
- Tests never touch the user's session: they use fakes, or a nested driftwm with its own socket.

## Decisions

- **Desktop pixels** are the output layout times one scale, the largest of all outputs. With one monitor, or equal scales, that is exactly the physical pixel. Smaller-scale monitors are enlarged. The origin is the primary output's top-left.
- **Primary** is the output at layout (0, 0), or else the topmost, then leftmost.
- **Window ids** are driftwm's plus one, because ids start at 0 and NOCA needs a positive number.
- **A window's bounds** are its visible part on the output that shows most of it: every monitor has its own view, so a window never continues on the next. A window shown nowhere is not visible. Stand-ins are not listed.
- **Screen position** on an output: `((x - camera.x) * zoom + width / 2, (camera.y - y) * zoom + height / 2)`.
- **Order** for occlusion: windows as listed with the focused one moved to the top, then pinned, then fullscreen.
- **Releases always count as submitted:** driftwm lets go of everything itself on a pause, and a failed release would poison NOCA's input session.
- **Keymap:** US, compiled by driftwm, plus twelve spare keys (F13 to F24) bound to other characters on demand.

## Review Focus

1. The user takes over in the middle of typing: typing stops, the error says `paused_by_user`, and the next action after a resume works.
2. A window at zoom 0.68 on the second monitor: a click at its picture lands in it.
3. driftwm restarts: the next call reconnects instead of failing until a restart.
4. A program title or text with emoji, accents or Cyrillic.
5. A monitor is unplugged between the screenshot and the click: refused, not clicked elsewhere.

---

### Task 1: Wayland client, driftwm client, screen capture

**Files:** create `controllers/computer_controller/platforms/linux/{wayland_client,driftwm_ipc,driftwm_screen}.py`; test `controllers/computer_controller/tests/test_driftwm_screen.py`.

**Interfaces — produces:**
- `WaylandConnection(path)`: `bind(interface, max_version) -> int`, `new_id(handler) -> int`, `request(obj, opcode, *args, fd=None)`, `roundtrip(timeout=5.0)`, `close()`; raises `WaylandError`.
- `DriftwmIPC(path)`: `state() -> dict`, `focused_id() -> int | None`, `cursor() -> tuple[float, float]`, `remote_input() -> str` (`off`, `active`, `paused`); raises `DriftwmError`.
- `ScreenLayout`: `outputs: tuple[ScreenOutput, ...]`, `scale`, `left`, `top`, `width`, `height`, `root_point(x, y) -> tuple[int, int]`. Built by `layout_from(outputs)`.
- `DriftwmScreen(env)`: `layout()`, `capture_output(name) -> Image`, `ipc`, `connection`, `close()`.

- [x] Tests: wire encoding of ints, strings and new ids against a fake compositor on a socket pair; protocol errors raise; `layout_from` for one output at 1.5, two outputs at equal and unequal scales, an output left of the origin; IPC `Err` raises.
- [x] Implement, run, commit.

### Task 2: Windows, focus and coordinates

**Files:** create `platforms/linux/driftwm_native.py`; test `tests/test_driftwm_native.py`.

**Interfaces — produces:** `DriftwmVisualNative(env=None, screen=None, clock=...)` with every public method of `X11VisualNative`, returning the same dataclasses and raising `X11Unavailable`; `place_windows(state, layout, focused) -> tuple[PlacedWindow, ...]`, lowest first.

- [x] Tests: the position formula at zoom 1 and 0.68 on a second output; clipping at the edge; off-screen is not visible; focus on top; pinned and fullscreen; id 0 becomes 1; `Off` refuses capture and roots, `Paused` allows; provider generation changes after a reconnect.
- [x] Implement, run, commit.

### Task 3: Pointer and keyboard

**Files:** create `platforms/linux/{xkb_keymap,driftwm_input}.py`; modify `services/input_controller.py` (the backend itself, since NOCA's tests allow input code only there; operation order in screen mode, status); test `tests/test_driftwm_input.py`.

**Interfaces — produces:** `_DriftwmBackend` (`name = "driftwm"`) meeting `_InputBackend`; `UsKeymap.keycode(key)`, `.bind(character) -> int`, `.text`; `screen_backend_enabled(env=None) -> bool` in `core/physical_input.py`.

- [x] Tests: extents and coordinates of a move; scroll direction; Shift sends its mask before the letter; `é` and `😀` bind a spare key; inactive refuses presses and sends nothing; releases are submitted while paused; in screen mode every operation's order is `("driftwm",)` and `pyautogui` is never loaded.
- [x] Implement, run, commit.

### Task 4: Wire it into the controller

**Files:** modify `platforms/linux/visual.py` (a `LinuxVisualProfile(provider, surface_prefix, input_backend)`, default X11), `core/lifespan.py`, `core/physical_input.py` (`resolve_desktop_resource_key` gives `wayland:<display>`); test in `tests/test_driftwm_native.py`.

- [x] Tests: provider and identities are `linux-driftwm`; a pause before an action is `paused_by_user` with nothing sent; a pause during it is `paused_by_user`; the X11 adapter tests pass unchanged.
- [x] Implement. Run the whole controller test suite, before and after. Commit.
- [x] Run the controller against a nested driftwm on another port: capture, click, type `héllo 😀`, scroll, pause in the middle, resume.

### Task 5: Installer, launcher and `noca vm screen`

**Files:** create `scripts/install-screen.sh`, `internal/vm/openrc_screen.go`, `cmd/vm_screen.go`; modify `internal/vm/openrc_desktop.sh`, `internal/vm/controller_executables.go`; tests beside them.

**Interfaces — produces:** `(*Manager).ScreenOn/ScreenOff/ScreenStatus(ctx, id) (ScreenStatus, error)`.

- `install-screen.sh` puts Python 3.12, the pinned requirements and a copy of the controller source into `~/.local/share/noca/screen`.
- `$stage/screen_controller` links to `$XDG_RUNTIME_DIR/noca-screen`, which links to that Python while the mode is on. `controller_executable` prefers it for the computer service, so ownership checks stay exact.
- `on`: needs a local OpenRC target, the installed controller, and a driftwm that answers `remote-input`; restarts the services, then `remote-input start`. `off`: `remote-input stop`, removes the link, restarts. A failed `on` goes back to the private desktop.
- [x] Tests: link on and off, dangling link means private desktop, missing pieces name the fix, script parses, no `xhost`. Implement, `go test ./...`, `go vet`, commit.

### Task 6: Documentation and a full run

- [x] `docs/openrc.md`: how to use it, its limits. `README.md` line.
- [x] After the user has installed the new driftwm and said yes: `noca vm screen on laptop`, then a task from the `claude` sandbox. Never start it on their session without their yes.
