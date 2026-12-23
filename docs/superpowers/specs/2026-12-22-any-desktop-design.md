# Own screen and voice control on more desktops than driftwm

## Context

`noca vm screen` and `noca voice` work only on a patched driftwm. The user wants them to work on as many
window managers and compositors on OpenRC as is realistic, with the same safety: off by default, pause on touch,
stop on lock. driftwm must keep working as it does now.

The hard part is not capture or clicking. **driftwm itself is the safety gate**: it tells a real hand from the agent,
draws the frame, handles the two shortcuts, stops on lock, and drops the agent's input. No other compositor does
this, so NOCA needs its own gate for them.

Decided by the user:
- Test in throwaway containers.
- **GNOME is left out**: NOCA says that it is not supported.
- If NOCA cannot notice the user's hand, it **refuses and explains**. No privileged helper.

## What depends on driftwm today

| Where | What |
|---|---|
| `controllers/computer_controller/platforms/linux/driftwm_{ipc,screen,native,input}.py` | State, windows, focus and cursor over driftwm's socket. Capture itself is standard `wlr-screencopy`. |
| `.../services/input_controller.py` `_DriftwmBackend` | Standard virtual pointer and keyboard, but asks driftwm for permission before each press |
| `.../core/physical_input.py`, `core/lifespan.py` | `NOCA_SCREEN_BACKEND == "driftwm"` is the only accepted value |
| `internal/vm/openrc_screen.go`, `voice.go`, `openrc_desktop.sh` | Run `driftwm msg remote-input`; the launcher hardcodes the backend |
| `internal/openrc/openrc.go` | Restores only the D-Bus and Wayland addresses, so services cannot find Sway, Hyprland, niri or X11 |
| `internal/vm/openrc.go` | `vm add local` refuses without Wayland, because its private desktop uses Xwayland |
| `voice/noca_voice/desktop.py` | `DriftwmSwitch`; the mascot needs `wlr-layer-shell` |
| `assistant.py`, `agent.py`, `control.py`, `__main__.py`, `cmd/vm_screen.go`, `cmd/voice.go`, install scripts, docs | driftwm's name, module names and fixed shortcut text |

`wayland_client.py`, `xkb_keymap.py`, `LinuxVisualProfile` and `X11VisualNative` can be reused.

## Design

```
noca CLI / voice ──► gate ◄── computer controller
                      ├─ driftwm: the compositor, unchanged
                      └─ others:  noca-control, a new small process
```

**1. Backend interface** (new package `platforms/linux/screen/`). A backend is made of:
- `Gate`: `state`, `start`, `pause`, `stop`, and the reason for the last change
- `Capture`: monitor layout and the pixels of one monitor
- `Windows`: list, focus; position and pid may be unknown
- `Input`: move, button, scroll, key, release everything
- `Overlay`: frame and mascot
- `Limits`: what this backend lacks, in words for the user

driftwm is the first implementation. Its files stay and are wrapped, not rewritten. The existing driftwm tests must
pass with their assertions unchanged.

**2. `noca-control`**, the gate for everything except driftwm. The screen launcher starts and supervises it.
- It has the states `off`, `active`, `paused`, and starts `off`.
- It **owns the virtual mouse and keyboard**. The controller sends it actions; the check and the action happen under one
  lock. A pause releases every held key and button at once.
- It uses a private socket in `$XDG_RUNTIME_DIR` (mode 0600). There is no `resume` command on it: only the physical
  shortcut resumes.
- It fails closed. If touch detection, lock detection or the frame is lost, it stops and gives the reason. If it dies, the
  controller refuses all input. On X11 its next start releases keys left pressed.

**3. Noticing the user's hand**, with driftwm's rules: any press, scroll or touch counts; motion counts from about 10 pixels
within 500 ms; releases and key repeats do not count.
- Wayland: read `/dev/input`. The agent's Wayland input never appears there. Devices from remappers such as keyd are
  included, because they hide the real keyboard. New devices are picked up; an unreadable one means refusal.
- X11: XInput2 raw events, which carry the source device, so the agent's XTEST devices can be excluded. No special
  access is needed. The first X11 test must prove this, also while a program grabs the keyboard.
- Keys are compared with the two shortcuts and never stored, logged or sent.

**4. Shortcuts** are recognised in that same input stream, so no compositor configuration is needed and the agent cannot
fake them. The default is `Mod+Ctrl+R` and `Mod+Ctrl+Escape`. On KDE, stop becomes `Mod+Ctrl+Backspace`, because I believe
Plasma uses `Mod+Ctrl+Escape` to kill a window; I will verify that. The backend supplies the text shown and spoken.

**5. Lock detection**
| Desktop | Source |
|---|---|
| Hyprland | `hyprctl locked`, plus its lock-notify protocol |
| niri | elogind `LockedHint`, which niri sets itself |
| KDE | `org.freedesktop.ScreenSaver` signal and query |
| Sway, other wlroots | No query exists. Known lockers (swaylock, gtklock, waylock, hyprlock), elogind, and the frame no longer being drawn, if tests show that this works |
| X11 | Known lockers, the screensaver extension and elogind |

Locking by hand always pauses first, because it is a touch, and resume is refused while locked. The remaining gap is an
unknown locker started by a timer on Sway-like or X11 desktops. `check` and the docs will say so.

**6. Frame and mascot**: `wlr-layer-shell` on Wayland, click-through X11 windows on X11. Without a frame there is no
control. Without a mascot, voice still works and says so.

## Backends, in order

1. **Common wlroots protocols, with Sway window data** (also river, labwc and Wayfire with fewer features)
2. **Hyprland**, then **niri**: the same capture and input, with their own window data
3. **X11 window managers** (i3, openbox, Xfce and others with EWMH): `X11VisualNative` and XTEST
4. **KDE Plasma 6 on Wayland**: RemoteDesktop and ScreenCast portals, and a small KWin script for windows

## What each one can support

| | driftwm | Sway | Hyprland | niri | river, labwc, Wayfire | X11 | KDE |
|---|---|---|---|---|---|---|---|
| Several monitors | yes | yes | yes | yes | yes | yes | yes, after a consent dialog |
| Mouse, keyboard | yes | yes | yes | yes | yes | yes | yes |
| Characters outside your layout | yes | yes | yes | yes | yes | to test | **not promised** |
| Window list, focus | yes | yes | yes | yes | yes | yes | yes |
| Window positions | yes | yes | yes | **floating only** | **no** | yes | yes |
| Pointer position | yes | newer versions | yes | to test | newer versions | yes | from the video stream |
| Frame, mascot | yes | yes | yes | yes | yes | yes | yes |
| Pause on touch | compositor | `/dev/input` | `/dev/input` | `/dev/input` | `/dev/input` | X server | `/dev/input` |
| Stop on lock | certain | **best effort** | certain | certain with elogind | **best effort** | **best effort** | certain |
| Shortcuts hidden from the focused program | yes | **no** | **no** | **no** | **no** | **no** | **no** |

- "Yes" is what the protocols and sources indicate. Only driftwm has been tried; the docs get a separate "tested" column.
- **Weaker than driftwm everywhere else:** NOCA enforces the pause, not the compositor. A few milliseconds of agent input may
  land after a touch, and another program running as the user can go around it.
- Where a position is unknown, it is reported as unknown, never guessed. The agent then works from the picture.
- Hyprland with `enforce_permissions` asks before capture. KDE needs GStreamer with its PipeWire plugin.
- **Not supported, with a clear message:** GNOME, COSMIC, Weston, and any compositor without the needed protocols.

### What the tests changed

The table above is the plan. `docs/openrc.md` has the result. The differences:

- niri never tells where the pointer is. Sway tells it only until the next picture. On KDE KWin is asked, not the video.
- Characters outside the layout work on X11. On KDE they are refused.
- On Sway and labwc an unknown locker is noticed about two seconds late, because the frame is no longer drawn.
  Hyprland and niri keep drawing it, so there it proves nothing.
- niri's lock state needs elogind. Without it, only known lockers are noticed, and `check` says so.
- KDE's stop shortcut is `Mod+Ctrl+Backspace`: Plasma does use `Mod+Ctrl+Escape` to kill a window.
- driftwm was tested in a container as well, nested in another compositor.
- river and Wayfire were not tested.

## Choosing the backend

A probe in the controller's Python, used by the Go CLI:
1. A forced choice, `--backend`, for testing. It never skips a safety check.
2. On Wayland, identify the process behind the display socket, then check which protocols and sockets answer. The desktop's
   name alone is never trusted; a leftover `SWAYSOCK` must not mislead it. driftwm with `remote-input` always uses its own gate.
3. X11 only when there is no Wayland session. NOCA never controls a Wayland session through Xwayland.
4. If capture, input, touch detection, frame or lock detection is missing, refuse and list what is missing.

New command: `noca vm screen check <vm>` prints the backend, each feature and each limit, and changes nothing. `screen on` prints
the limits too. The choice is stored in the runtime directory, so it is gone after a reboot.

## Steps

Each step ends with passing tests and a local commit.

0. **Worktree**: `git worktree add ~/projects/noca-any-desktop -b any-desktop voice-control`. This checkout is not touched
   again. Save this design in `docs/superpowers/specs/`.
1. **Interface only.** Move driftwm behind it in Python, Go and voice. No behaviour change.
2. **Gate.** `noca-control`, touch detection, shortcuts, lock detection, frame, probe and `screen check`. The launcher reads the
   extra session addresses itself, so installed targets need no reinstall; the private desktop must not inherit them.
3. **Sway and common wlroots.** Make position, pid and pointer optional in `x11.py`, `visual.py` and `voice/noca_voice/tools.py`
   (the public contract already allows this). Without a pid, focus is tied to the compositor's window handle.
4. **Hyprland and niri.**
5. **X11**, including the private desktop in Xephyr when there is no Wayland, so `vm add local` works there.
6. **KDE**: portal session with a stored restore token (mode 0600), PipeWire frames through `gst-launch-1.0`, KWin script. A closed
   portal session means stop.
7. **Voice and texts**: gate client, X11 mascot, shortcut names, `agent.py` prompt, both install scripts, README and
   `docs/openrc.md` with the tables above.

If a container test disproves something here, I change the table and tell the user, rather than working around it.

## Tests

- **Existing suites** before and after each step: `go test ./internal/vm ./internal/openrc ./cmd`, the controller tests with
  `python -m unittest discover -s computer_controller/tests`, and `voice/tests`.
- **One contract suite for every backend**: off at start; no input when off or paused; pause releases held keys; resume only
  by shortcut and never while locked; lock stops; lost frame, input device or gate stops.
- **Unit tests** with recorded replies from Sway, Hyprland, niri and KWin, recorded input events, and detection with misleading
  variables, nested sessions and unsupported desktops.
- **Containers without a visible window**: Sway, labwc, Hyprland (if it runs on the render device), niri, i3 and openbox on Xvfb, and KWin
  with its virtual screen. Each: two monitors at different scales, capture, click, type, window list, frame, lock. They get no access to the
  user's session, and I remove the containers and images afterwards.

**Will remain untested unless the user tries it:** a real hand on a real mouse, touchpads, touchscreens and pens, real monitors and
GPUs, real lock screens on idle, suspend and VT switching, KDE's consent dialog, voice with a microphone, and the final result on the real
driftwm session. For that last one I will give exact commands; `install-screen.sh` replaces the installed controller, so the user runs it.

## Limits I will keep

No push, no installation on the system, no system settings, and no stopping or restarting of NOCA services or voice control. Tests never
use the user's display, microphone or `~/.local/share/noca`. Test containers use their own runtime directory.

## Sources checked

[niri window layout](https://docs.rs/niri-ipc/26.4.0/src/niri_ipc/lib.rs.html) ·
[Hyprland permissions](https://wiki.hypr.land/configuring/core/advanced-configuration/permissions/) ·
[Hyprland lock-notify](https://wayland.app/protocols/hyprland-lock-notify-v1) ·
[image copy capture](https://wayland.app/protocols/ext-image-copy-capture-v1) ·
[KDE portal persistence](https://invent.kde.org/plasma/xdg-desktop-portal-kde/-/merge_requests/223) ·
[KWin scripting](https://develop.kde.org/docs/plasma/kwin/api/) ·
[XInput2](https://www.x.org/releases/current/doc/inputproto/XI2proto.txt)
