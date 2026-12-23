#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

# Installs voice control ("Hey Noca") for the current user: its own Python, the
# speech models and the program in voice/. Speech is recognised on this computer.
# Run it again after `git pull` to update. See docs/openrc.md.

set -eu

uv_version=0.14.0
python_version=3.12
models=https://github.com/k2-fsa/sherpa-onnx/releases/download

voice_dir="$HOME/.local/share/noca/voice"
source_dir="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"

fail() {
	echo "install-voice: $*" >&2
	exit 1
}

[ "$(id -u)" != 0 ] || fail "run this as your normal user, not root"
[ "$(uname -s)" = Linux ] || fail "this needs Linux"
missing=
for tool in curl tar bzip2 sha256sum parecord pacat; do
	command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
done
[ -z "$missing" ] || fail "install these first:$missing (parecord and pacat are in PulseAudio's tools)"
python3 -c 'import venv, ensurepip' 2>/dev/null || fail "install Python 3 with venv and pip first"
[ ! -S "${XDG_RUNTIME_DIR:-/nonexistent}/noca-voice/socket" ] ||
	fail "voice control is on; run 'noca voice off <name>' first"

mkdir -p "$(dirname -- "$voice_dir")"
tmp_dir="$(mktemp -d "$voice_dir.new.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT
trap 'exit 1' HUP INT TERM

# fetch <release>/<file> <sha256>
fetch() {
	file="$tmp_dir/${1##*/}"
	curl -fL --progress-bar -o "$file" "$models/$1"
	echo "$2  $file" | sha256sum -c - >/dev/null || fail "checksum does not match: $1"
}

# model <release>/<archive> <sha256> <folder>
model() {
	mkdir "$tmp_dir/models/$3"
	old="$voice_dir/models/$3"
	if [ -f "$old/.sha256" ] && [ "$(cat "$old/.sha256")" = "$2" ]; then
		cp -R "$old/." "$tmp_dir/models/$3/"
		return
	fi
	fetch "$1" "$2"
	tar -xjf "$file" -C "$tmp_dir/models/$3" --strip-components=1 --no-same-owner
	rm -rf "$file" "$tmp_dir/models/$3/test_wavs"
	echo "$2" >"$tmp_dir/models/$3/.sha256"
}

echo "Downloading Python $python_version..."
python3 -m venv "$tmp_dir/uv"
"$tmp_dir/uv/bin/pip" install --quiet --disable-pip-version-check "uv==$uv_version"
uv="$tmp_dir/uv/bin/uv"
"$uv" python install --quiet --no-bin --install-dir "$tmp_dir/pythons" "$python_version"
for directory in "$tmp_dir"/pythons/cpython-"$python_version".*; do
	[ -L "$directory" ] || mv "$directory" "$tmp_dir/python"
done
python="$tmp_dir/python/bin/python$python_version"
[ -x "$python" ] || fail "Python did not install"
"$uv" pip install --quiet --python "$python" --break-system-packages --require-hashes \
	-r "$source_dir/voice/requirements.txt"

echo "Downloading the speech models (about 600 MB the first time)..."
mkdir "$tmp_dir/models"
model kws-models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2 \
	68447f4fbc67e70eee3a93961f36e81e98f47aef73ce7e7ca00885c6cd3616a6 kws
model asr-models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v2-int8.tar.bz2 \
	6fc4426b54aa549a0019b8a75b8dea59164e71790a37ac56a045ad57f915f714 asr
model tts-models/vits-piper-en_US-libritts_r-medium.tar.bz2 \
	10dc268f3e371696d721486123e2705a9fc1faa113491979fde4d88dba1f1b1c tts
fetch asr-models/silero_vad.onnx 9e2449e1087496d8d4caba907f23e0bd3f78d91fa552479bb9c23ac09cbb1fd6
mv "$file" "$tmp_dir/models/silero_vad.onnx"

cp -R "$source_dir/voice/noca_voice" "$tmp_dir/noca_voice"
rm -rf "$tmp_dir/noca_voice/__pycache__" "$tmp_dir/uv" "$tmp_dir/pythons"
mkdir "$tmp_dir/noca_voice/platform"
mkdir "$tmp_dir/noca_voice/platform/screen"
for module in driftwm_ipc wayland_client screen/control_client; do
	cp "$source_dir/controllers/computer_controller/platforms/linux/$module.py" "$tmp_dir/noca_voice/platform/$module.py"
done
PYTHONPATH="$tmp_dir" "$python" -c 'import noca_voice.desktop, noca_voice.speech, noca_voice.assistant' ||
	fail "the voice program does not start"

rm -rf "$voice_dir"
mv "$tmp_dir" "$voice_dir"
chmod 0700 "$voice_dir"
trap - EXIT
echo "Installed in $voice_dir. Next: noca voice on <name>"
