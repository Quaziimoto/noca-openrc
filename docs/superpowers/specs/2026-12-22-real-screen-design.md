# Let NOCA use the real Wayland screen

## Why

NOCA on OpenRC controls a private X11 desktop shown in a window. The user wants to
ask for something and watch the AI do it in the applications they already have open.

## Goals

- An opt-in mode in which NOCA sees and controls the driftwm session.
- The private desktop stays the default. Only one mode runs at a time, because
  NOCA's service ports (8000 to 8002) are fixed.
- Off until the user turns it on. Never on at boot or login.
- Touching the physical mouse, keyboard, touchpad, touchscreen or pen pauses the AI at
  once. Only the user's shortcut or command continues it. Another shortcut stops it.
- A visible marker whenever the mode is active or paused.
- No control of the lock screen: locking stops the mode.

Not now: voice, live video, other compositors. Must not happen: input that lands after
the user took over, a stuck button or key, a weaker signature check for NVIDIA's
packages, or changes to how existing on-screen keyboards work.

## Approaches

1. **Control state in driftwm, backend in NOCA (chosen).** The compositor alone can tell
   physical input from synthetic, so it owns off, active and paused. NOCA cannot skip it.
2. Everything in NOCA through `/dev/uinput`. Needs root-level device access, and the
   compositor then sees the AI as a real mouse, so takeover cannot be detected.
3. RemoteDesktop portal and libei. The most standard, but driftwm, its portal backend and
   its Smithay version have none of it. Much more to build for one user of it.

## Part 1: driftwm

- State `off`, `active`, `paused`. `driftwm msg remote-input [start|pause|resume|stop]`
  changes it; without an argument it prints it.
- `zwlr_virtual_pointer_v1` through Smithay's implementation. Events are dropped unless
  the state is `active`. A pointer created without a seat is ignored, because its client
  cannot be identified.
- A client that creates a virtual pointer is a *remote client*. Its virtual keyboards are
  also dropped unless active. Other virtual keyboards are untouched.
- Physical input while active pauses. Pointer motion counts once it adds up to 10 logical
  pixels within 500 ms, so a bumped desk does not pause. Releases do not count.
- Pausing and stopping release every button and key the remote client holds.
- `mod+ctrl+escape` runs `stop-remote-input`; `mod+ctrl+r` runs `resume-remote-input`,
  which only continues after a pause. A pause key is not needed: any key pauses.
- A 4 px frame round every output: orange while active, grey while paused.
- Locking stops it. Starting while locked is an error. Switching to another VT pauses it.

## Part 2: NOCA

- A Wayland backend beside `X11VisualNative`, with the same results: capture through
  `zwlr_screencopy`, input through the virtual pointer and keyboard, windows, focus and
  the pointer through driftwm's IPC socket.
- It refuses all input unless driftwm reports `active`, and says `paused_by_user` so the
  agent waits instead of retrying.
- `noca vm screen on|off|status <vm>` switches the registered local target between the
  private desktop and the real screen. This replaces the separate `screen` target first
  proposed: both would share the ports, and a second one needs a new link each time.
- Our controller is built from this repository into `~/.local/share/noca/screen`. Only the
  screen launcher runs it. Downloaded packages keep their signature check.

## Limits to state in the documentation

The AI sees everything on the screen. Its terminal runs as the user, so it could run
`driftwm msg remote-input resume` itself: pausing guards against accidents, not against a
hostile agent. Asking before sending, buying or deleting is the agent's job.
