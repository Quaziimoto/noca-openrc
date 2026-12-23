# driftwm Remote Input Implementation Plan (part 1 of 2)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Let a program move the mouse in driftwm, only while the user allows it.

**Architecture:** A pure state machine in the lib crate decides what is allowed. The bin crate feeds it physical input, gates Smithay's virtual pointer and driftwm's own virtual keyboard with it, and draws the marker.

**Tech Stack:** Rust 2024, Smithay rev 0eee9828, driftwm v0.24.0.

**Spec:** `docs/superpowers/specs/2026-12-22-real-screen-design.md`

## Global Constraints

- Work in `~/projects/driftwm`, branch `remote-input`. Follow its `AGENTS.md`.
- Never send input to, or run `driftwm msg` against, the user's own session in tests. Pin `DRIFTWM_SOCKET`.
- Do not install over `/usr/local/bin/driftwm`, push, or open a pull request without the user's yes.
- 10 logical px within 500 ms; frame 4 px; `mod+ctrl+escape`, `mod+ctrl+r`.

## Review Focus

- The user presses a key while the AI drags: the button is released and later motion is dropped (task 2).
- The AI holds Shift when paused: the user's next key is not shifted (task 3).
- The client dies while active: nothing stays held (task 2).
- The screen locks while active: state is off and stays off after unlock (task 2).
- An on-screen keyboard is used while paused: it still types (task 3).

### Task 1: State machine

**Files:** create `src/remote_input.rs`; modify `src/lib.rs`.
**Produces:** `RemoteInputState::{Off, Active, Paused}`; `RemoteInput::{state, start, pause, resume, stop, toggle, note_activity, note_motion(dx, dy, now_ms)}`. Every method that can change the state returns `bool`: whether it changed.

- [ ] Unit tests: starts off; pause and resume do nothing when off; activity pauses only when active; 9 px does not pause, 10 px does; 6 px, 501 ms, 6 px does not; toggle does nothing when off; stop works from any state.
- [ ] Implement, run `cargo test --lib remote_input`, commit.

### Task 2: Virtual pointer, takeover and lock

**Files:** create `src/state/remote_input.rs`, `src/tests/remote_input.rs`; modify `src/input/mod.rs`, `src/handlers/mod.rs`, `src/state/{mod,init}.rs`, `src/backend/udev.rs`, `src/tests/{mod,client}.rs`.
**Consumes:** task 1. **Produces:** `DriftWm::{set_remote_input(RemoteInputCommand) -> Result<RemoteInputState, String>, is_remote_client(&ClientId) -> bool}`.

- [ ] Fixture tests: motion and click reach the window only while active; a physical key pauses and releases a held button; motion after that is dropped; locking gives off; start while locked is an error; a client that dies holding a button leaves `held_buttons` empty.
- [ ] Split `process_input_event` into the physical entry, which notes activity, and the shared dispatch the virtual pointer also uses. Run, commit.

### Task 3: Virtual keyboard

**Files:** modify `src/protocols/virtual_keyboard.rs`, `src/handlers/mod.rs`, `src/tests/remote_input.rs`.
**Produces:** `VirtualKeyboardBindingHandler::accepts_virtual_keys(&self, &ClientId) -> bool`; `release_client_keys(state, seat, clients)`.

- [ ] Fixture tests: a remote client's key is dropped when paused; a held key and modifier are released on pause; a keyboard of another client works in every state.
- [ ] Implement, run, commit.

### Task 4: Command, shortcuts and marker

**Files:** modify `src/ipc/{protocol,mod,client}.rs`, `src/config/{types,parse,display}.rs`, `src/input/actions.rs`, `config.reference.toml`, `docs/`; create `src/render/remote_frame.rs`.

- [ ] Tests: IPC round trip for each command; both actions parse and are bound by default; the frame is orange when active, grey when paused, absent when off.
- [ ] Implement, regenerate `docs/config.md` and `docs/cli.md`, run, commit.

### Task 5: Check it for real

- [ ] `dev/scripts/ci-local`.
- [ ] In `dev/scripts/nested`: a small test client moves and clicks in a terminal, with screenshots of active, paused and off.
- [ ] Ask the user before installing. Keep the old binary as `driftwm.old`.

## Part 2 outline (its own plan, written once part 1 works)

1. Wayland client and capture. 2. Pointer and keyboard. 3. Windows, focus and coordinates, including zoom. 4. Building the controller and `noca vm screen`. 5. Documentation and a full run from the `claude` sandbox.
