#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0
#
# Tries the own screen on real desktops, side by side, each in a container without
# a network, a screen or anything of yours. Building the image takes about 5 GB.
#
#   run.sh                      every desktop, every test
#   run.sh sway kde             only these
#   DRIFTWM=/usr/local/bin/driftwm run.sh driftwm
#
# Remove the image afterwards with: docker rmi noca-desktop-tests
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd) image=noca-desktop-tests
source=$(cd "$here/../.." && pwd)
docker build -q -t $image -f "$here/Dockerfile" "$source/controllers/computer_controller" > /dev/null
[ $# -gt 0 ] || set -- sway labwc hyprland niri kde i3 openbox xfwm4
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
declare -A running
for desktop in "$@"; do
  tests="live whole"
  [ "$desktop" != kde ] || tests="live whole consent"
  [ "$desktop" != driftwm ] || tests=whole
  for name in $tests; do
    # Pipes in the place of a keyboard and a mouse.
    f=$work/$desktop-$name more=()
    mkdir -p "$f"/{dev,sys/event{0,1}/device/capabilities}
    mkfifo "$f"/dev/event{0,1}
    chmod -R a+rwX "$f"
    echo 20080002 > "$f/sys/event0/device/capabilities/key"
    echo 10000 0 0 0 0 > "$f/sys/event1/device/capabilities/key"
    echo 0 | tee "$f"/sys/event{0,1}/device/capabilities/abs > "$f/sys/event0/device/capabilities/rel"
    echo 3 > "$f/sys/event1/device/capabilities/rel"
    [ "$name" != whole ] || more+=(-v "$f/dev:/dev/input" -v "$f/sys:/sys/class/input")
    case $desktop in hyprland | niri | kde | driftwm) more+=(--device /dev/dri/renderD128) ;; esac
    if [ "$desktop" = driftwm ]; then
      libraries=$work/libraries
      mkdir -p "$libraries"
      cp -L "$(ldd "$DRIFTWM" | awk '/libdisplay-info/ {print $3}')" "$libraries/"
      more+=(-e MOD=alt -v "$DRIFTWM:/opt/driftwm:ro" -v "$libraries:/opt/driftlibs:ro")
    fi
    timeout 90 docker run --rm --network none --init --memory 2g --cpus 3 --user "$(id -u)" -e HOME=/tmp/home \
      -e PYTHON=/opt/python/bin/python -v "$source:/src:ro" "${more[@]}" $image \
      bash -c 'mkdir -p $HOME; exec bash /src/scripts/desktop-tests/inside.sh "$@"' - "$desktop" "$name" > "$f.log" 2>&1 &
    running[$desktop-$name]=$!
    # Not more at once than the computer can carry, or slow answers look like faults.
    while [ "$(jobs -rp | wc -l)" -ge $(( $(nproc) / 3 + 1 )) ]; do sleep 0.2; done
  done
done
bad=0
for name in "${!running[@]}"; do
  if wait "${running[$name]}"; then
    grep "^==" "$work/$name.log"
  else
    bad=1
    echo "FAILED: $name"
    grep -vE "^ok " "$work/$name.log" | tail -30
  fi
done
exit $bad
