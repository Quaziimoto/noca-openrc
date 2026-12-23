#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

# Installs the computer controller that can use your own screen, for
# `noca vm screen on`. NVIDIA's package has no Wayland support, so this one runs
# from this checkout's source, in a Python of its own. Run it again after
# `git pull` to update. See docs/openrc.md.

set -eu

uv_version=0.14.0
python_version=3.12

screen_dir="$HOME/.local/share/noca/screen"
source_dir="$(CDPATH='' cd -- "$(dirname -- "$0")/../controllers" && pwd)"

fail() {
	echo "install-screen: $*" >&2
	exit 1
}

[ "$(id -u)" != 0 ] || fail "run this as your normal user, not root"
[ "$(uname -s)" = Linux ] || fail "this needs Linux"
python3 -c 'import venv, ensurepip' 2>/dev/null || fail "install Python 3 with venv and pip first"
[ ! -e "${XDG_RUNTIME_DIR:-/nonexistent}/noca-screen" ] ||
	fail "your screen is shared now; run 'noca vm screen off <name>' first"

mkdir -p "$(dirname -- "$screen_dir")"
tmp_dir="$(mktemp -d "$screen_dir.new.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT
trap 'exit 1' HUP INT TERM

echo "Downloading Python $python_version..."
python3 -m venv "$tmp_dir/uv"
"$tmp_dir/uv/bin/pip" install --quiet --disable-pip-version-check "uv==$uv_version"
uv="$tmp_dir/uv/bin/uv"
"$uv" python install --quiet --no-bin --install-dir "$tmp_dir/pythons" "$python_version"
for directory in "$tmp_dir"/pythons/cpython-"$python_version".*; do
	[ -L "$directory" ] || mv "$directory" "$tmp_dir/python"
done
[ -x "$tmp_dir/python/bin/python$python_version" ] || fail "Python did not install"

echo "Installing the controller..."
"$uv" pip install --quiet --python "$tmp_dir/python/bin/python$python_version" \
	--break-system-packages -r "$source_dir/computer_controller/requirements-screen.txt"
# pyautogui brings python3-xlib, an old copy that writes to the same folder. Whichever
# is installed last wins, and the old one fails without an ~/.Xauthority file.
"$uv" pip install --quiet --python "$tmp_dir/python/bin/python$python_version" \
	--break-system-packages --no-deps --reinstall-package python-xlib python-xlib==0.33
"$tmp_dir/python/bin/python$python_version" -c 'from Xlib.support.unix_connect import SUPPORTED_PROTOCOLS' ||
	fail "the wrong Xlib was installed"
mkdir "$tmp_dir/source"
cp -R "$source_dir/computer_controller" "$source_dir/service_transport.py" "$tmp_dir/source/"
rm -rf "$tmp_dir/source/computer_controller/tests" "$tmp_dir/uv" "$tmp_dir/pythons"
PYTHONPATH="$tmp_dir/source" "$tmp_dir/python/bin/python$python_version" -c \
	'import computer_controller.main, computer_controller.platforms.linux.driftwm_input, computer_controller.platforms.linux.screen.probe, jeepney' ||
	fail "the controller does not start"

rm -rf "$screen_dir"
mv "$tmp_dir" "$screen_dir"
chmod 0700 "$screen_dir"
trap - EXIT
echo "Installed in $screen_dir. Next: noca vm screen on <name>"
