# Voice control for NOCA: "Hey Noca"

**Goal:** say "Hey Noca, …" and Claude does the task on your real screen. Typing still works as it does now.

## How it behaves
- `noca voice on|off|status laptop`. Off by default, and off again after a reboot. `on` also turns on real-screen mode.
- A small on-screen label shows the state: listening, heard you, working, needs an answer, paused. It also shows your words.
- "Hey Noca" alone gives control. It does nothing while the screen is locked.
- After a hand pause (mouse or keyboard), only `Mod+Ctrl+R` continues. "Hey Noca" just says that it is paused.
- "Hey Noca, stop" ends the task and takes control away at once, without waiting for Claude.
- Before sending, buying or deleting, Claude asks aloud. Only a clear "yes" continues; silence for 20 seconds means no.
- The name is a setting: `noca voice on laptop --name "Hey Computer"`.

## Decisions to check
- **Speech runs on your computer** with sherpa-onnx: phrase spotting, speech to text, and the spoken voice. English only at first; about 600 MB to download.
- **Recordings are never saved.** Claude gets your words as text, plus screenshots.
- **A separate Claude session** does the work with your existing login, and counts toward your usage. It keeps context until voice is turned off.
- **That session gets only NOCA's screen and browser actions**, through a small tool server. It gets no NOCA terminal, shell or file access.
- **A limit:** it could still open a terminal window by clicking, as you can. The ask-first rule is an instruction to Claude, not a technical lock.

## Build steps (tests first in each)
1. **Try the phrase first:** measure missed calls and false alarms on synthetic voices and ordinary speech, then with your voice. If "Hey Noca" is unreliable, I stop and show you the numbers and alternatives.
2. **Listener:** microphone, phrase, end of sentence, text. It ignores NOCA's own spoken voice. Tested with audio files.
3. **Control rules:** start, hand pause, stop, lock and yes/no as one small state machine. Tested without a microphone or screen.
4. **Screen tools for Claude:** look, click, type, scroll and browse through the `claude` sandbox, plus "ask the user". Every action is refused unless control is active.
5. **Claude session:** start it, pass on requests, speak short answers, and cancel cleanly on "stop".
6. **On-screen label and sounds:** drawn with our own Wayland code, so there is nothing extra to install system-wide.
7. **Commands and installer:** `noca voice`, `scripts/install-voice.sh` with pinned, checksummed downloads, and a section in `docs/openrc.md`.
8. **Full test** in the separate test driftwm, then one harmless task on your real screen, only after you say yes.

## Not included
- Other languages, recognising who is speaking, talking over its answers (except "Hey Noca, stop"), and starting at login.
- Changes to driftwm. Nothing is pushed to GitHub until you approve it.
