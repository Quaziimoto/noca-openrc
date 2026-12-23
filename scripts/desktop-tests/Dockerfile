# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

FROM archlinux:latest
RUN pacman -Syu --noconfirm --needed sway swaybg labwc river hyprland niri i3-wm openbox xfwm4 \
  xorg-server-xvfb xorg-server-xephyr xorg-xwayland xorg-xinput xorg-xrandr xorg-xauth xterm xsecurelock i3lock \
  foot swaylock gtklock mesa vulkan-swrast libxkbcommon ttf-dejavu dbus wev wayland-utils jq procps-ng \
  kwin xdg-desktop-portal xdg-desktop-portal-kde kscreenlocker gst-plugin-pipewire gst-plugins-base gstreamer pipewire wireplumber \
  && pacman -Scc --noconfirm
RUN useradd -m tester
# A container without extra rights refuses programs that have file capabilities.
RUN for f in sway labwc kwin_wayland niri gst-ptp-helper; do p=$(command -v $f) && setcap -r "$(readlink -f $p)" 2>/dev/null; done; true
RUN pacman -S --noconfirm --needed uv kscreen && pacman -Scc --noconfirm
COPY requirements.txt requirements-screen.txt /tmp/
RUN uv venv --python 3.12 --python-preference only-managed /opt/python && \
  uv pip install --python /opt/python -r /tmp/requirements-screen.txt && \
  uv pip install --python /opt/python --no-deps --reinstall-package python-xlib python-xlib==0.33 && \
  /opt/python/bin/python -c 'from Xlib.support.unix_connect import SUPPORTED_PROTOCOLS' && chmod -R a+rX /root /root/.local
USER tester
