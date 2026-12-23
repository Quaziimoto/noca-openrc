# OpenRC support

On a Linux host booted with OpenRC (0.60 or newer, with user services running),
NOCA uses `rc-service --user` instead of `systemctl --user`. It is detected at
run time; systemd and macOS hosts are unaffected.

| Part | OpenRC service | Log |
| --- | --- | --- |
| Gateway | `noca-openshell-<hash>` | `~/.noca/openshell/gateway/logs/gateway.log` |
| Sandbox relay | `com.nvidia.noca.relay.<hash>` | `~/.noca/relay/` |
| Local target | `noca-services-<hash>` | `~/.noca/services/<version>/openrc-desktop.log` |

`supervise-daemon` restarts each one if it dies. None is added to a runlevel:
at login the keyring and Docker are usually not ready yet. Start them with
`noca gateway start` and `noca vm services start <name>`.

OpenRC removes the session bus and display addresses from service environments.
NOCA saves them in `$XDG_RUNTIME_DIR/noca-session` before each start.

## Install

You need:

- OpenRC 0.60 or newer with user services. `rc-status --user` must work.
- Go 1.26.12 or newer, Git and curl, to build and install.
- Docker, running, and usable without root. `docker ps` must work as your user.
- A credential store: an unlocked Secret Service keyring, such as GNOME Keyring.
- For the local target: a Wayland session with Xwayland, or an X11 session with
  Xephyr; also xauth, D-Bus, lsof, a small
  window manager such as openbox, a screenshot tool such as scrot, and Chrome or
  Chromium.

```sh
git clone https://github.com/Quaziimoto/noca-openrc.git
cd noca-openrc
./scripts/install-openrc.sh
```

This builds `noca` from source, downloads a checksum-verified Cosign, and installs
for your user only: a `noca` command in `~/.local/bin` and the programs in
`~/.local/share/noca`. To update, run `git pull` and the script again.

Do not use `scripts/install.sh`. It downloads NVIDIA's release, which has no
OpenRC support.

## First start

The local target's ports are open to your network. Block them first, for example
with [noca-guard](https://github.com/Quaziimoto/noca-guard).

Run these in a terminal inside your desktop session. The names `laptop` and
`demo` are examples.

```sh
noca credentials doctor          # should report "ready"
noca gateway start
noca vm add local --name laptop --host 172.17.0.1
noca sandbox create --lite --name demo
noca sandbox link demo laptop
```

`172.17.0.1` is Docker's usual bridge address; check yours with
`ip -4 addr show docker0`. A Lite sandbox needs no model or API key. Try it with:

```sh
noca task session start demo
noca task view demo
```

After a reboot, start Docker, then:

```sh
noca gateway start
noca vm services start laptop
```

## Turn it off

```sh
noca off
```

This stops voice control, takes screen control away, and stops the services of local targets
and the gateway. "Turn off NOCA" in your application launcher does the same, and so does
saying "Hey Noca, turn off". If a part doesn't stop, it says which one. Sandboxes, settings and
logins stay. Docker, other machines, and the optional model router and Guardrails are left alone.

## Uninstall

```sh
noca off
rm ~/.local/share/applications/noca-off.desktop
rm ~/.local/bin/noca ~/.local/share/noca/bin/noca ~/.local/share/noca/bin/cosign
```

Settings and sandbox data stay in `~/.noca`.

## Local target

`noca vm add local` needs no root and no VM. It runs the signed controllers in a
private X11 desktop (rootful Xwayland, shown as a window) with its own session
bus and window manager. Files live in `~/.noca/services`; the TLS key stays in
the credential store. Missing packages are listed before anything is changed.

**It is not isolated.** Whatever controls this target acts as your user, with
your files. The packaged controllers listen on every interface on ports 8000 to
8002, protected by TLS and a bearer token; block those ports in your firewall.

Pass `--host 172.17.0.1` so sandboxes reach the target over Docker's bridge.

## Your own screen

A local target can use your real session instead of its private desktop. This is off
until you turn it on, and it is off again after a reboot. NVIDIA's controller package
cannot do this, so this repository installs its own:

```sh
./scripts/install-screen.sh      # once, and again after each `git pull`
noca vm screen check laptop      # does it work here, and what does not? Changes nothing
noca vm screen on laptop
noca vm screen off laptop        # back to the private desktop
noca vm screen status laptop
```

| | |
| --- | --- |
| Orange frame round the screen | The agent sees your screen and can use the mouse and keyboard |
| You touch the mouse or keyboard | It pauses, and the frame turns gray |
| `Mod+Ctrl+R` | It goes on, once you release the keys |
| `Mod+Ctrl+Escape` (Plasma: `Mod+Ctrl+Backspace`), or locking the screen | It stops, and can no longer see the screen |

Mod is the Super or Windows key. On driftwm it is the Mod key of your configuration.
The agent gets `paused_by_user` or `remote_input_off` as the reason when it is refused.

### Which desktops work

NOCA finds out which desktop runs. If it cannot see the screen, act, draw the frame, notice your
hand or notice the lock screen, it refuses and says what is missing.

| | driftwm | Sway | Hyprland | niri | labwc and similar | X11 | KDE Plasma 6 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Pictures, mouse, keyboard | yes | yes | yes | yes | yes | yes | yes, asks you once |
| Characters outside your layout | yes | yes | yes | yes | yes | yes | **no**, refused |
| Window list and focus | yes | yes | yes | yes | yes | yes | yes |
| Window positions | yes | yes | yes | **floating only** | **no** | yes | yes |
| Pointer position | yes | **sometimes** | yes | **no** | yes | yes | yes |
| Who enforces a pause | driftwm | NOCA | NOCA | NOCA | NOCA | NOCA | NOCA |
| Notices the lock screen | always | known lockers, others 2 s late | always | always, with elogind | known lockers, others 2 s late | **known lockers only** | always |
| Hides the two shortcuts from programs | yes | no | no | no | no | no | no |
| Tried on, in containers | 0.24.0 | 1.12 | 0.57 | 26.04 | labwc 0.20 | i3, openbox, xfwm4 | 6.8 |

- **"Labwc and similar"** means a compositor with the wlroots protocols for screen capture, virtual
  input, layers and window lists. Wayfire and river should work, but have not been tried.
- **Not supported:** GNOME, COSMIC and Weston. They do not let NOCA guard the screen.
- What is unknown is reported as unknown, never guessed. The agent then works from the picture.
- Known lockers are the usual ones, such as swaylock, gtklock, hyprlock, i3lock and xsecurelock. On
  X11, stop NOCA yourself before you leave if you use another one, or if something locks by itself.

driftwm needs the `remote-input` command, which is only in the `remote-input` branch of
[this fork](https://github.com/Quaziimoto/driftwm/tree/remote-input), based on driftwm 0.24.0. Install
[driftwm's build dependencies](https://github.com/malbiruk/driftwm/blob/main/docs/install.md) first, then
log out and back in after:

```sh
git clone -b remote-input https://github.com/Quaziimoto/driftwm.git
cd driftwm && cargo build --release && sudo make install
```

The other Wayland desktops need permission to read `/dev/input`, or NOCA could not notice your
hand. Members of the `input` group have it. Think before you join: then **every program you run can read
every key you press**, passwords too. NOCA does not change this for you. X11 needs no permission,
because there every program can do that already. NOCA compares keys with the two shortcuts and forgets them.

Plasma needs `xdg-desktop-portal-kde`, PipeWire, and GStreamer with its PipeWire plugin. The first
time, Plasma asks which monitors to share and whether NOCA may use the mouse and keyboard. It
remembers the answer until you remove it in the system settings.

### What to know before you use it

- **The agent sees everything on every monitor** while the frame is there, also when gray.
- **Pausing guards against accidents, not against a hostile agent.** The terminal service
  runs as your user, so it can give itself control again. The terminal and the browser that
  NOCA opens don't stop when you pause.
- **On all desktops but driftwm the pause is a little weaker.** NOCA itself stops acting, a few
  thousandths of a second after your touch. A last key or click can still land. If NOCA's guard
  (`noca-control`) dies, the agent can do nothing, and the services start again with control off.
- Only one desktop at a time: both use ports 8000 to 8002.
- `/accessibility/snapshot` is unavailable. It presses buttons inside programs directly,
  which a pause could not stop. The agent works from screenshots.
- Typing needs a focused window, so it can't type into a launcher or panel.
- With monitors of different scales, pictures of the smaller-scale ones are enlarged.

## Voice

With your own screen set up as above, you can ask for things aloud. You also need
[Claude Code](https://claude.com/claude-code), logged in, and a Lite sandbox linked to the
target.

```sh
./scripts/install-voice.sh       # once, and again after each `git pull`; about 1 GB
noca voice on laptop             # also turns on `noca vm screen`
noca voice off laptop            # and returns to the private desktop; `noca off` stops everything
```

Say "Hey Noca, open my browser and look up the weather". The cat-eared girl in the corner
shows what it heard and what it is doing. She says the answer aloud, and her speech bubble
shows any details. Touching the mouse or keyboard pauses a task: she falls asleep until you
press `Mod+Ctrl+R`, and the task ends after two minutes. Clicks go through her.

You can pause to think: she shows what she has heard so far, and starts about two seconds
after a finished sentence, or four after one that breaks off ("open my..."). "Stop" works sooner.

- **The phrase alone gives control of your screen**, whoever says it: a video can too. The
  frame turns orange, and control ends with the task. It does nothing while the screen is
  locked.
- "Hey Noca, stop" or the stop shortcut ends a task. Touching the mouse or keyboard pauses it,
  and only `Mod+Ctrl+R` continues.
- "Hey Noca, turn off" [turns all of NOCA off](#turn-it-off). "Turn off the lights" does not.
- It asks before it sends, buys or deletes, and only a clear "yes" within 20 seconds counts. This is
  an instruction to Claude, not a lock.
- `--name "Hey Computer"` changes the phrase. A longer one works better in a noisy room.
- Voice is off after a reboot. Only English is supported.

**What leaves your computer:** the text of your requests and answers, and pictures of your
screen, go to Claude under your account, and Claude searches the web when a question needs it. Sound does
not leave: it is recognised here and never saved. The conversation is not stored on disk.
Claude gets NOCA's screen and browser actions, web search, and opening an installed
application by name. It gets nothing else: no terminal service, commands or files.

**How well it hears:** on 300 generated calls it heard 92% in a quiet room. Loud
background speech hides most calls. It was not set off by 400 similar phrases or by two hours
of recorded speech.

The speech models are downloaded, not part of this repository: a sherpa-onnx keyword
spotting model, NVIDIA Parakeet TDT 0.6B v2 (CC BY 4.0), Silero VAD (MIT) and the Piper
voice LibriTTS-R (CC BY 4.0). sherpa-onnx's packages include eSpeak NG (GPL 3).
