#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Runs the NOCA controllers in their own X11 desktop, shown as one window in the
# user's session, or in that session itself after `noca vm screen on`. OpenRC's
# supervise-daemon supervises this script: it stays in the foreground, exits when
# any part dies, and takes everything with it.
set -euo pipefail
cd "$(dirname "$0")"

# Own a process group so cleanup reaches every descendant and nothing else.
if [ "$(ps -o pgid= -p $$ | tr -d ' ')" != "$$" ]; then exec setsid bash "$PWD/${0##*/}"; fi

state=$(mktemp -d "$XDG_RUNTIME_DIR/noca-desktop.XXXXXX")
cleanup() {
  trap '' TERM INT
  trap - EXIT
  kill -TERM 0 2>/dev/null || true
  for _ in {1..40}; do
    [ -n "$(ps -o pid= -g $$ | grep -vwE "$$|$BASHPID" || true)" ] || break
    sleep 0.1
  done
  rm -rf -- "$state"
  kill -KILL 0
}
trap cleanup EXIT
trap 'exit 0' TERM INT

# Exit, and so restart everything, when any of these processes dies.
supervise() {
  while sleep 2 & wait $!; do
    for pid in "$@"; do
      kill -0 "$pid" 2>/dev/null || { echo "Process $pid exited; restarting" >&2; exit 1; }
    done
  done
}

if [ -z "${BROWSER_EXECUTABLE_PATH:-}" ] && [ -x "$HOME/.noca-browsers/chrome-linux64/chrome" ]; then
  export BROWSER_EXECUTABLE_PATH="$HOME/.noca-browsers/chrome-linux64/chrome"
fi

# run_executables.sh is not used here: it opens the X display to every local user.
share_screen() {
  local python browser_port=35427 name file guard=()
  python=$(readlink -f ./screen_controller)
  # `noca vm screen on` left here which desktop this is and where it answers.
  export NOCA_SCREEN_BACKEND=driftwm XDG_SESSION_TYPE=wayland
  for name in NOCA_SCREEN_BACKEND WAYLAND_DISPLAY DISPLAY XAUTHORITY SWAYSOCK HYPRLAND_INSTANCE_SIGNATURE \
    NIRI_SOCKET XDG_SESSION_ID XDG_CURRENT_DESKTOP; do
    file=$XDG_RUNTIME_DIR/noca-screen-session/$name
    if [ -r "$file" ]; then export "$name=$(cat "$file")"; fi
  done
  if [ "$NOCA_SCREEN_BACKEND" = x11 ]; then
    unset WAYLAND_DISPLAY
    export XDG_SESSION_TYPE=x11
    : "${DISPLAY:?the X11 session is not running}"
  else
    : "${WAYLAND_DISPLAY:?the Wayland session is not running}"
  fi
  mkdir -p logs
  export NOCA_SERVICE_CREDENTIAL_FORMAT=sha256-v1
  export NOCA_SERVICE_TLS_KEY_FILE="${CREDENTIALS_DIRECTORY:?}/noca-tls-key"
  export NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost
  unset http_proxy https_proxy all_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY

  local source=${python%/python/bin/*}/source
  if [ "$NOCA_SCREEN_BACKEND" != driftwm ]; then
    # driftwm guards the screen itself. Elsewhere this does, and nothing works without it.
    rm -f "$XDG_RUNTIME_DIR/noca-control/socket"
    PYTHONPATH="$source" "$python" -m computer_controller.platforms.linux.screen.control > logs/noca_control.log 2>&1 &
    guard=($!)
    for _ in {1..100}; do
      if [ -S "$XDG_RUNTIME_DIR/noca-control/socket" ]; then break; fi
      kill -0 "${guard[0]}" 2>/dev/null || { cat logs/noca_control.log >&2; exit 1; }
      sleep 0.1
    done
  fi

  export NOCA_BROWSER_ROOT="$HOME/.noca-browsers"
  export BROWSER_USER_DATA_DIR="$NOCA_BROWSER_ROOT/profile/default"
  export BROWSER_CDP_LAUNCHER="$PWD/launch-persistent-chromium.sh"
  export BROWSER_CDP_URL="http://127.0.0.1:$browser_port"
  "$BROWSER_CDP_LAUNCHER" --remote-debugging-address=127.0.0.1 \
    --remote-debugging-port="$browser_port" about:blank > logs/chromium.log 2>&1 &
  for _ in {1..60}; do
    curl -fsS "$BROWSER_CDP_URL/json/version" >/dev/null 2>&1 && break
    sleep 0.5
  done

  "$PWD/browser_controller" > logs/browser_controller.log 2>&1 &
  local browser=$!
  "$PWD/terminal_controller" > logs/terminal_controller.log 2>&1 &
  local terminal=$!
  COMPUTER_INTERACTION_PORT=8000 PYTHONPATH="$source" \
    "$python" "$source/computer_controller/run_server.py" > logs/computer_controller.log 2>&1 &
  supervise "$browser" "$terminal" $! "${guard[@]}"
}
if [ -x ./screen_controller ]; then share_screen; exit 1; fi

# Only clients holding this cookie can see or control the desktop.
cookie=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
export XAUTHORITY="$state/xauthority"
(umask 077 && : > "$XAUTHORITY")
xauth -q -f "$XAUTHORITY" add :0 . "$cookie"
mkfifo "$state/display"
size=${NOCA_DESKTOP_GEOMETRY:-1280x800} session=$XDG_RUNTIME_DIR/noca-session
if [ -n "${WAYLAND_DISPLAY:-}" ]; then
  Xwayland -displayfd 3 -auth "$XAUTHORITY" -geometry "$size" -noreset -nolisten tcp 3>"$state/display" &
elif [ -r "$session/DISPLAY" ]; then
  # An X11 session: Xephyr shows the desktop as a window there.
  outer=$HOME/.Xauthority
  if [ -r "$session/XAUTHORITY" ]; then outer=$(cat "$session/XAUTHORITY"); fi
  DISPLAY=$(cat "$session/DISPLAY") XAUTHORITY=$outer \
    Xephyr -displayfd 3 -auth "$XAUTHORITY" -screen "$size" -title NOCA -noreset -nolisten tcp 3>"$state/display" &
else
  echo "No graphical session is known; run noca from a terminal in your desktop" >&2; exit 1
fi
xserver=$!
read -r -t 20 number < "$state/display" || { echo "The private desktop did not start; is your session running?" >&2; exit 1; }
export DISPLAY=":$number"
xauth -q -f "$XAUTHORITY" add "$DISPLAY" . "$cookie"

# Applications here must use this desktop, not the user's own session.
unset WAYLAND_DISPLAY WAYLAND_SOCKET SWAYSOCK HYPRLAND_INSTANCE_SIGNATURE NIRI_SOCKET
export XDG_SESSION_TYPE=x11 GDK_BACKEND=x11 QT_QPA_PLATFORM=xcb
export DBUS_SESSION_BUS_ADDRESS="unix:path=$state/bus"
dbus-daemon --session --nofork --nopidfile --address="$DBUS_SESSION_BUS_ADDRESS" &
bus=$!
for _ in {1..50}; do [ -S "$state/bus" ] && break; sleep 0.1; done
dbus-send --session --print-reply --dest=org.a11y.Bus /org/a11y/bus org.freedesktop.DBus.Properties.Set \
  string:org.a11y.Status string:IsEnabled variant:boolean:true >/dev/null || echo "Accessibility bus is unavailable" >&2

for manager in openbox icewm jwm xfwm4 twm; do
  if command -v "$manager" >/dev/null; then break; fi
done
"$manager" &
window_manager=$!

bash ./run_executables.sh &
wait $!

controllers=$(cat logs/{computer,browser,terminal}_controller.pid)
supervise $xserver $bus $window_manager $controllers
