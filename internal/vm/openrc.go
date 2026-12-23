// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/credentials"
	"github.com/NVIDIA/NOCA/internal/openrc"
)

// On OpenRC, `vm add local` runs the packaged controllers as one user service in
// a private X11 desktop. Nothing needs root: files live under ~/.noca, and the
// TLS key stays in the credential store and is restored to memory on start.

//go:embed openrc_desktop.sh
var openrcDesktopScript string

const (
	openrcLauncherName = "openrc-desktop.sh"
	// run_executables.sh requires this file name in CREDENTIALS_DIRECTORY.
	openrcTLSKeyName = "noca-tls-key"
)

func openrcServiceRoot() string { return filepath.Join(config.Dir(), "services") }

func (i RemoteServiceInstaller) linuxServiceRoot() string {
	if i.openrc {
		return openrcServiceRoot()
	}
	return linuxServiceInstallRoot
}

func openrcServiceName(stage string) string {
	return strings.TrimSuffix(secureLinuxUnit(stage), ".service")
}

func openrcServiceCommand(stage, action string) string {
	return "rc-service --user " + shellQuote(openrcServiceName(stage)) + " " + action
}

func openrcServiceLink(stage string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(openrc.InitDirectory(home), openrcServiceName(stage)), nil
}

func (i RemoteServiceInstaller) buildOpenRCPlan(version, fileName string) (string, string, string, string, string, string, string, string, error) {
	stage := path.Join(openrcServiceRoot(), version)
	if version != path.Base(version) || version == "." || version == ".." {
		return "", "", "", "", "", "", "", "", fmt.Errorf("invalid service package version %q", version)
	}
	archive := path.Join(stage, fileName)
	create := "install -d -m 0700 " + shellQuote(openrcServiceRoot()) + " " + shellQuote(stage)
	extract := "tar -xzf " + shellQuote(archive) + " -C " + shellQuote(stage) + " && rm -f -- " + shellQuote(archive)
	// Credentials, launch and verification all use the secure Linux path.
	return stage, archive, create, extract, "", "", "", "", nil
}

// preflightOpenRC reports everything missing at once, before any change.
func (i RemoteServiceInstaller) preflightOpenRC() error {
	var missing []string
	need := func(description string, alternatives ...string) {
		for _, name := range alternatives {
			if _, err := exec.LookPath(name); err == nil {
				return
			}
		}
		missing = append(missing, description)
	}
	wayland, x11 := os.Getenv("WAYLAND_DISPLAY") != "", os.Getenv("DISPLAY") != ""
	if wayland || !x11 {
		need("Xwayland (x11-base/xwayland)", "Xwayland")
	} else {
		need("Xephyr (x11-base/xorg-server with USE=xephyr)", "Xephyr")
	}
	need("xauth (x11-apps/xauth)", "xauth")
	need("a window manager (x11-wm/openbox, icewm, jwm, xfwm4 or twm)", "openbox", "icewm", "jwm", "xfwm4", "twm")
	need("dbus-daemon and dbus-send (sys-apps/dbus)", "dbus-daemon")
	need("lsof (sys-process/lsof)", "lsof")
	need("curl (net-misc/curl)", "curl")
	need("setsid (sys-apps/util-linux)", "setsid")
	need("a screenshot tool (media-gfx/scrot or media-gfx/imagemagick)", "scrot", "import", "maim")
	browser := filepath.Join(filepath.Dir(config.Dir()), ".noca-browsers", "chrome-linux64", "chrome")
	need("Chrome or Chromium (system package, or unpacked at "+browser+")", "/usr/bin/google-chrome-stable", "/usr/bin/google-chrome", "/usr/bin/chromium-browser", "/usr/bin/chromium", browser)
	if len(missing) > 0 {
		return fmt.Errorf("the local desktop needs: %s", strings.Join(missing, "; "))
	}
	if !wayland && !x11 {
		return errors.New("the local desktop opens as a window in your session; run this from a terminal in that session")
	}
	return nil
}

func (i RemoteServiceInstaller) installOpenRCCredentials(ctx context.Context, client sshClient, opts InstallOptions, stage string) error {
	if path.Dir(stage) != openrcServiceRoot() {
		return errors.New("invalid secure service stage")
	}
	contract, err := i.readSecureLinuxFile(ctx, client, path.Join(stage, "credential-contract.json"), false)
	if err != nil || !validCredentialContract([]byte(contract)) {
		return errors.New("signed service package does not support secure credential delivery")
	}
	tls := opts.ServiceTLS
	if tls == nil || tls.ServerPrivateKey == "" {
		return errors.New("service TLS material required")
	}
	directory := path.Join(stage, serviceTLSDirectoryName)
	for name, value := range map[string]string{"ca.pem": tls.CACertificate, "server-cert.pem": tls.ServerCertificate} {
		if err := i.uploadText()(ctx, client, path.Join(directory, name), value, 0o600); err != nil {
			return err
		}
	}
	key := path.Join(directory, openrcTLSKeyName)
	if err := storeLocalServiceKey(ctx, credentials.Default(), key, []byte(tls.ServerPrivateKey)); err != nil {
		return fmt.Errorf("store service TLS key: %w", err)
	}
	if err := i.writeSecureVerifier(ctx, client, stage, opts.ServiceAuthToken); err != nil {
		return fmt.Errorf("stage service verifier: %w", err)
	}
	launcher := path.Join(stage, openrcLauncherName)
	if err := i.uploadText()(ctx, client, launcher, openrcDesktopScript, 0o700); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	definition, err := openrc.Service{
		Description: "NOCA controllers and their X11 desktop",
		Command:     []string{"/bin/bash", launcher},
		Environment: [][2]string{
			{"NOCA_SECURE_CREDENTIALS", "1"},
			{"CREDENTIALS_DIRECTORY", directory},
			{"NOCA_SERVICE_AUTH_TOKEN_FILE", path.Join(stage, "service-auth-token")},
			{"NOCA_SERVICE_TLS_CERT_FILE", path.Join(directory, "server-cert.pem")},
		},
		LogPath:      path.Join(stage, "openrc-desktop.log"),
		RespawnDelay: 5,
		StopTimeout:  20,
		StartPre:     []string{executable, "credentials", "prepare-services", key},
	}.Render()
	if err != nil {
		return err
	}
	target := path.Join(stage, openrcServiceName(stage))
	if err := i.uploadText()(ctx, client, target, string(definition), 0o700); err != nil {
		return err
	}
	return linkOpenRCService(stage, target)
}

func linkOpenRCService(stage, target string) error {
	link, err := openrcServiceLink(stage)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return err
	}
	current, err := os.Readlink(link)
	if err == nil && current == target {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("refuse to replace OpenRC service %s", link)
	}
	return os.Symlink(target, link)
}

// storeLocalServiceKey replaces the key, then deletes the superseded one.
func storeLocalServiceKey(ctx context.Context, store *credentials.Store, key string, value []byte) error {
	reference := key + ".credential-ref"
	previous, err := credentials.ReadPrivate(reference, false)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(previous) > 0 {
		if err := store.ReleaseProtectedFile(key); err != nil {
			return err
		}
	}
	next, err := store.Create(ctx, "service-tls", key, value)
	if err != nil {
		return err
	}
	if err := credentials.WritePrivate(reference, []byte(next+"\n")); err != nil {
		return err
	}
	if err := os.Remove(key); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := store.ProtectFile(ctx, key, "service-tls", key); err != nil {
		return err
	}
	if len(previous) > 0 {
		return store.Delete(ctx, strings.TrimSpace(string(previous)))
	}
	return nil
}

// RestoreLocalServiceKey makes the stored controller key readable in memory. It
// accepts only the key of an installed local controller stage.
func RestoreLocalServiceKey(ctx context.Context, store *credentials.Store, key string) error {
	stage := path.Dir(path.Dir(key))
	if key != path.Join(stage, serviceTLSDirectoryName, openrcTLSKeyName) || path.Dir(stage) != openrcServiceRoot() {
		return credentials.ErrDenied
	}
	if _, err := credentials.ReadPrivate(key+".credential-ref", false); err != nil {
		return err
	}
	return store.ProtectFile(ctx, key, "service-tls", key)
}

func (i RemoteServiceInstaller) verifyOpenRCDefinition(stage string) error {
	link, err := openrcServiceLink(stage)
	if err != nil {
		return err
	}
	if target, err := os.Readlink(link); err != nil || target != path.Join(stage, openrcServiceName(stage)) {
		return errors.New("the OpenRC controller service is not installed correctly; run `noca vm add local` again")
	}
	if _, err := os.Stat(link); err != nil {
		return fmt.Errorf("OpenRC controller service: %w", err)
	}
	return nil
}

func (i RemoteServiceInstaller) launchSecureLinuxServices(ctx context.Context, client sshClient, stage string) error {
	if i.openrc {
		return i.launchOpenRCServices(ctx, client, stage)
	}
	_, err := i.runCommand()(ctx, client, secureLinuxLaunchCommand(stage))
	return err
}

func (i RemoteServiceInstaller) launchOpenRCServices(ctx context.Context, client sshClient, stage string) error {
	if err := openrc.SaveSession(); err != nil {
		return fmt.Errorf("record session for controller services: %w", err)
	}
	// Restart also recovers a crashed service, which OpenRC counts as started.
	output, err := i.runCommand()(ctx, client, openrcServiceCommand(stage, "restart")+" 2>&1")
	if err != nil {
		return remoteServiceCommandError("start OpenRC controller service", stage, err, "launch", output)
	}
	return nil
}

func (i RemoteServiceInstaller) stopOpenRCServices(ctx context.Context, client sshClient, stage string) error {
	link, err := openrcServiceLink(stage)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(link); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	output, err := i.runCommand()(ctx, client, openrcServiceCommand(stage, "stop")+" 2>&1")
	if err != nil {
		return remoteServiceCommandError("stop OpenRC controller service", stage, err, "stop", output)
	}
	return nil
}
