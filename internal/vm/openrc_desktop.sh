#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Runs the NOCA controllers in their own X11 desktop, shown as one window in the
# user's Wayland session. OpenRC's supervise-daemon supervises this script: it
# stays in the foreground, exits when any part dies, and takes everything with it.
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

# Only clients holding this cookie can see or control the desktop.
cookie=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
export XAUTHORITY="$state/xauthority"
(umask 077 && : > "$XAUTHORITY")
xauth -q -f "$XAUTHORITY" add :0 . "$cookie"
mkfifo "$state/display"
Xwayland -displayfd 3 -auth "$XAUTHORITY" -geometry "${NOCA_DESKTOP_GEOMETRY:-1280x800}" -noreset -nolisten tcp 3>"$state/display" &
xserver=$!
read -r -t 20 number < "$state/display" || { echo "Xwayland did not start; is the Wayland session running?" >&2; exit 1; }
export DISPLAY=":$number"
xauth -q -f "$XAUTHORITY" add "$DISPLAY" . "$cookie"

# Applications here must use this desktop, not the user's own session.
unset WAYLAND_DISPLAY WAYLAND_SOCKET SWAYSOCK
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

if [ -z "${BROWSER_EXECUTABLE_PATH:-}" ] && [ -x "$HOME/.noca-browsers/chrome-linux64/chrome" ]; then
  export BROWSER_EXECUTABLE_PATH="$HOME/.noca-browsers/chrome-linux64/chrome"
fi

bash ./run_executables.sh &
wait $!

controllers=$(cat logs/{computer,browser,terminal}_controller.pid)
while sleep 2 & wait $!; do
  for pid in $xserver $bus $window_manager $controllers; do
    kill -0 "$pid" 2>/dev/null || { echo "Process $pid exited; restarting the desktop" >&2; exit 1; }
  done
done
