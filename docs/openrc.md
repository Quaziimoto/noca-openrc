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

OpenRC removes the session bus and Wayland addresses from service environments.
NOCA saves them in `$XDG_RUNTIME_DIR/noca-session` before each start.

## Local target

`noca vm add local` needs no root and no VM. It runs the signed controllers in a
private X11 desktop (rootful Xwayland, shown as a window) with its own session
bus and window manager. Files live in `~/.noca/services`; the TLS key stays in
the credential store. Missing packages are listed before anything is changed.

**It is not isolated.** Whatever controls this target acts as your user, with
your files. The packaged controllers listen on every interface on ports 8000 to
8002, protected by TLS and a bearer token; block those ports in your firewall.

Pass `--host 172.17.0.1` so sandboxes reach the target over Docker's bridge.
