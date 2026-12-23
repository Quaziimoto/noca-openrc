#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

# Builds NOCA with OpenRC support from this checkout and installs it for the
# current user. Run it again after `git pull` to update. See docs/openrc.md.

set -eu

noca_version=0.0.1
cosign_version=3.1.3
marker="# NVIDIA NOCA with native OpenRC support"

bin_dir="${NOCA_INSTALL_DIR:-"$HOME/.local/bin"}"
data_dir="${NOCA_DATA_DIR:-"$HOME/.local/share/noca"}"
source_dir="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"

fail() {
	echo "install-openrc: $*" >&2
	exit 1
}

[ "$(id -u)" != 0 ] || fail "run this as your normal user, not root"
for dir in "$bin_dir" "$data_dir"; do
	case "$dir" in
		*\'*) fail "the install path must not contain a quote: $dir" ;;
		/*) ;;
		*) fail "the install path must be absolute: $dir" ;;
	esac
done

case "$(uname -s)/$(uname -m)" in
	Linux/x86_64) arch=amd64 cosign_sha256=4629c757b7618056f8ddd7e2625ae9fdd94c0372a65049520bc7d9df9efc7f71 ;;
	Linux/aarch64) arch=arm64 cosign_sha256=c5d324e091826b0d7a78eb16fef316450b4eb9aaec045611c08ba06f5e73220a ;;
	*) fail "unsupported platform: $(uname -s)/$(uname -m)" ;;
esac

missing=
for tool in go curl sha256sum; do
	command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
done
[ -z "$missing" ] || fail "install these first:$missing"

wrapper="$bin_dir/noca"
if [ -e "$wrapper" ] || [ -L "$wrapper" ]; then
	grep -qF "$marker" "$wrapper" 2>/dev/null ||
		fail "$wrapper is a different NOCA install; move it away or set NOCA_INSTALL_DIR"
fi

mkdir -p "$bin_dir" "$data_dir/bin"
tmp_dir="$(mktemp -d "$data_dir/bin/.install.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT
trap 'exit 1' HUP INT TERM

echo "Building NOCA $noca_version..."
commit="$(git -C "$source_dir" rev-parse --short HEAD 2>/dev/null || echo unknown)"
info=github.com/NVIDIA/NOCA/internal/buildinfo
(
	cd "$source_dir"
	CGO_ENABLED=0 go build -trimpath -o "$tmp_dir/noca" -ldflags \
		"-s -w -X $info.Version=$noca_version -X $info.Commit=$commit -X $info.Date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" .
)

# NOCA uses Cosign to check the signature of the agent image.
cosign="$data_dir/bin/cosign"
if ! echo "$cosign_sha256  $cosign" | sha256sum -c - >/dev/null 2>&1; then
	echo "Downloading Cosign $cosign_version..."
	curl -fL --progress-bar -o "$tmp_dir/cosign" \
		"https://github.com/sigstore/cosign/releases/download/v$cosign_version/cosign-linux-$arch"
	echo "$cosign_sha256  $tmp_dir/cosign" | sha256sum -c - >/dev/null || fail "Cosign checksum does not match"
	chmod 0755 "$tmp_dir/cosign"
	mv -f "$tmp_dir/cosign" "$cosign"
fi

cat > "$tmp_dir/wrapper" <<WRAPPER
#!/bin/sh
$marker, installed by scripts/install-openrc.sh.
D='$data_dir'
export NOCA_COSIGN_BIN="\${NOCA_COSIGN_BIN:-\$D/bin/cosign}" DOCKER_HOST="\${DOCKER_HOST:-unix:///var/run/docker.sock}"
exec "\$D/bin/noca" "\$@"
WRAPPER
cat > "$tmp_dir/noca-off.desktop" <<DESKTOP
[Desktop Entry]
Type=Application
Name=Turn off NOCA
Comment=Stop voice, screen control, the local services and the gateway
Exec="$wrapper" off --notify
Icon=system-shutdown
Terminal=false
Categories=Utility;
Keywords=noca;stop;quit;voice;
DESKTOP
chmod 0755 "$tmp_dir/noca" "$tmp_dir/wrapper"
# Renaming is safe while an older copy is running.
mv -f "$tmp_dir/noca" "$data_dir/bin/noca"
mv -f "$tmp_dir/wrapper" "$wrapper"
applications="${XDG_DATA_HOME:-"$HOME/.local/share"}/applications"
mkdir -p "$applications"
mv -f "$tmp_dir/noca-off.desktop" "$applications/noca-off.desktop"

echo "Installed $("$wrapper" version)"
echo "  $wrapper"
case ":$PATH:" in
	*":$bin_dir:"*) ;;
	*) echo "Add $bin_dir to PATH before running noca." ;;
esac
echo "Next: follow \"First start\" in docs/openrc.md."
