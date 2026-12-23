#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0
#
# Runs in the container: starts one desktop without a screen, then live.py.
export XDG_RUNTIME_DIR=/tmp/rt PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=/src/controllers
mkdir -m 700 -p $XDG_RUNTIME_DIR
export WLR_BACKENDS=headless WLR_RENDERER=pixman WLR_LIBINPUT_NO_DEVICES=1 WLR_HEADLESS_OUTPUTS=2
say='env | grep -E "^(SWAYSOCK|WAYLAND_DISPLAY|NIRI_SOCKET|HYPRLAND_INSTANCE_SIGNATURE)=" > /tmp/env; touch /tmp/ready'
printf '#!/bin/sh\n%s\n' "$say" > /tmp/say.sh; chmod +x /tmp/say.sh
desktop=$1 backend=$1
case $desktop in
  sway)
    printf 'output HEADLESS-1 resolution 1280x720 position 0 0\noutput HEADLESS-2 resolution 1600x900 position 1280 0 scale 1.25\nexec /tmp/say.sh\n' > /tmp/cfg
    sway -c /tmp/cfg > /tmp/log 2>&1 & ;;
  labwc)
    backend=wlroots
    labwc -s /tmp/say.sh > /tmp/log 2>&1 & ;;
  hyprland|niri|driftwm)
    # Neither starts without a screen, so each gets a window in a labwc without one.
    WLR_RENDERER=gles2 WLR_RENDER_DRM_DEVICE=/dev/dri/renderD128 WLR_HEADLESS_OUTPUTS=1 labwc > /tmp/host 2>&1 &
    for _ in $(seq 50); do [ -S $XDG_RUNTIME_DIR/wayland-0 ] && break; sleep 0.1; done
    sleep 0.3
    export WAYLAND_DISPLAY=wayland-0
    if [ $desktop = niri ]; then
      printf 'spawn-at-startup "/tmp/say.sh"\nhotkey-overlay { skip-at-startup; }\n' > /tmp/niri.kdl
      niri -c /tmp/niri.kdl > /tmp/log 2>&1 &
    elif [ $desktop = driftwm ]; then
      # Its own binary, from outside the container. The host around it is the user's hand.
      LD_LIBRARY_PATH=/opt/driftlibs /opt/driftwm --backend winit > /tmp/log 2>&1 &
      for _ in $(seq 60); do [ -S $XDG_RUNTIME_DIR/driftwm/ipc-wayland-1.sock ] && break; sleep 0.1; done
      export OUTER_DISPLAY=wayland-0 WAYLAND_DISPLAY=wayland-1
      sleep 1
      /tmp/say.sh
    else
      Hyprland > /tmp/log 2>&1 &
      for _ in $(seq 60); do
        for d in $XDG_RUNTIME_DIR/hypr/*/; do [ -S "$d.socket.sock" ] && break 2; done; sleep 0.1
      done
      export HYPRLAND_INSTANCE_SIGNATURE=$(basename "$d")
      sleep 1
      hyprctl output create headless > /dev/null
      export WAYLAND_DISPLAY=$(basename "$(ls -t $XDG_RUNTIME_DIR/wayland-? | head -1)")
      pkill hyprland-welco  # A window that would take the focus.
      /tmp/say.sh
    fi ;;
  kde)
    export XDG_CURRENT_DESKTOP=KDE XDG_SESSION_TYPE=wayland KDE_FULL_SESSION=true KDE_SESSION_VERSION=6
    export DBUS_SESSION_BUS_ADDRESS=unix:path=$XDG_RUNTIME_DIR/bus
    dbus-daemon --session --address=$DBUS_SESSION_BUS_ADDRESS --nopidfile --fork > /dev/null 2>&1
    if [ -n "$LAYOUT" ]; then
      mkdir -p ~/.config
      printf '[Layout]\nLayoutList=%s\nUse=true\n' "$LAYOUT" > ~/.config/kxkbrc
    fi
    kwin_wayland --virtual --width 1280 --height 720 --output-count 2 > /tmp/log 2>&1 &
    for _ in $(seq 80); do [ -S $XDG_RUNTIME_DIR/wayland-0 ] && break; sleep 0.1; done
    export WAYLAND_DISPLAY=wayland-0
    sleep 0.5
    kscreen-doctor output.2.scale.1.25 > /tmp/kscreen 2>&1
    dbus-update-activation-environment WAYLAND_DISPLAY XDG_CURRENT_DESKTOP XDG_RUNTIME_DIR XDG_SESSION_TYPE KDE_FULL_SESSION KDE_SESSION_VERSION
    pipewire > /tmp/pipewire 2>&1 & sleep 0.3
    wireplumber > /tmp/wireplumber 2>&1 & sleep 0.5
    # The answer that the user would give in Plasma's window.
    [ -n "$NO_CONSENT" ] || for what in remote-desktop screencast; do
      gdbus call --session -d org.freedesktop.impl.portal.PermissionStore -o /org/freedesktop/impl/portal/PermissionStore \
        -m org.freedesktop.impl.portal.PermissionStore.SetPermission kde-authorized true $what "" "['yes']" > /dev/null 2>&1
    done
    /usr/lib/xdg-desktop-portal-kde > /tmp/portal-kde 2>&1 & sleep 0.7
    /usr/lib/xdg-desktop-portal > /tmp/portal 2>&1 & sleep 1.5
    /tmp/say.sh ;;
  i3|openbox|xfwm4)
    backend=x11
    Xvfb :1 -screen 0 1400x900x24 > /tmp/log 2>&1 &
    sleep 0.7
    DISPLAY=:1 Xephyr :2 -screen 1280x800 -resizeable > /tmp/log 2>&1 &
    sleep 0.7
    export DISPLAY=:2 OUTER_DISPLAY=:1 XDG_SESSION_TYPE=x11
    case $desktop in
      i3) printf 'font pango:monospace 10\n' > /tmp/i3; i3 -c /tmp/i3 > /tmp/log 2>&1 & ;;
      xfwm4) dbus-run-session -- xfwm4 > /tmp/log 2>&1 & ;;
      *) $desktop > /tmp/log 2>&1 & ;;
    esac
    sleep 1; touch /tmp/env /tmp/ready ;;
esac
for _ in $(seq 100); do [ -e /tmp/ready ] && break; sleep 0.1; done
[ -e /tmp/ready ] || { echo "$desktop did not start"; tail -25 /tmp/log; exit 2; }
set -a; . /tmp/env; set +a
PYTHONPATH=$PYTHONPATH:/src/voice "${PYTHON:-python3}" "/src/scripts/desktop-tests/${2:-live}.py" "$backend" $3; code=$?
[ $code = 0 ] || tail -5 /tmp/log
exit $code
