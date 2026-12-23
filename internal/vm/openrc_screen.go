// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

// A local target controls its private desktop, or the user's own session
// while the link in the runtime directory exists. The runtime directory does not
// survive a reboot, so sharing never starts by itself.

const (
	screenControllerName = "screen_controller"
	screenLinkName       = "noca-screen"
	screenPython         = "python/bin/python3.12"
)

// ScreenStatus says which desktop a local target controls.
type ScreenStatus struct {
	VM       string                `json:"vm"`
	Shared   bool                  `json:"shared"`
	Desktop  string                `json:"desktop,omitempty"`
	Control  string                `json:"control,omitempty"`
	Reason   string                `json:"reason,omitempty"`
	Resume   string                `json:"resume,omitempty"`
	Stop     string                `json:"stop,omitempty"`
	Limits   []string              `json:"limits,omitempty"`
	Services ServiceLifecycleState `json:"services"`
}

// driftwmRemoteInput reads or changes who controls the session's input. Tests
// replace it, so they never reach the session they run in.
var driftwmRemoteInput = func(ctx context.Context, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "driftwm", append([]string{"msg", "remote-input"}, arguments...)...)
	output, err := command.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return "", errors.New(text)
	}
	return text, nil
}

func screenInstallRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "noca", "screen"), nil
}

func screenLink() (string, error) { return runtimePath(screenLinkName) }

func screenShared() bool {
	link, err := screenLink()
	if err != nil {
		return false
	}
	_, err = os.Stat(link)
	return err == nil
}

// ScreenStatus reports without changing anything.
func (m *Manager) ScreenStatus(ctx context.Context, id string) (ScreenStatus, error) {
	if err := m.requireLocalOpenRC(id); err != nil {
		return ScreenStatus{VM: id}, err
	}
	services, err := m.ServicesStatus(ctx, id)
	return m.screenStatus(ctx, services), err
}

func (m *Manager) screenStatus(ctx context.Context, services ServiceLifecycleStatus) ScreenStatus {
	status := ScreenStatus{VM: services.VM, Shared: screenShared(), Services: services.State}
	if status.Shared {
		status.Desktop, status.Resume, status.Stop = screenBackend(), "Mod+Ctrl+R", "Mod+Ctrl+Escape"
		if status.Desktop == driftwmBackend {
			status.Control, _ = driftwmRemoteInput(ctx)
			return status
		}
		if guard, err := askGuard(ctx, "status"); err == nil {
			status.Control, status.Reason, status.Limits = guard.State, guard.Reason, guard.Limits
			status.Resume, status.Stop = guard.Resume, guard.Stop
		}
	}
	return status
}

// ScreenOn moves the target from its private desktop to the user's session and
// gives it control. If that fails, the private desktop comes back.
// The backend is empty, or a desktop that NOCA should assume.
func (m *Manager) ScreenOn(ctx context.Context, id, backend string) (ScreenStatus, error) {
	status := ScreenStatus{VM: id}
	if err := m.requireLocalOpenRC(id); err != nil {
		return status, err
	}
	python, err := screenPythonPath()
	if err != nil {
		return status, err
	}
	desktop, err := findDesktop(ctx, python, backend)
	if err != nil {
		return status, err
	}
	if !desktop.Ready {
		return status, fmt.Errorf("NOCA cannot share this screen: %s", strings.Join(desktop.Problems, "; "))
	}
	services, err := m.ServicesStatus(ctx, id)
	if err != nil {
		return status, err
	}
	if !screenShared() || screenBackend() != desktop.Backend {
		if _, err := m.ServicesStop(ctx, id); err != nil {
			return status, err
		}
	}
	err = saveScreenSession(desktop)
	if err != nil {
		return status, err
	}
	err = enableScreen(services.ActiveStage, python)
	if err == nil {
		services, err = m.ServicesStart(ctx, id)
	}
	if err == nil {
		_, err = remoteInput(ctx, "start")
	}
	if err != nil {
		if _, offErr := m.ScreenOff(ctx, id); offErr != nil {
			err = errors.Join(err, fmt.Errorf("return to the private desktop: %w", offErr))
		}
		return status, fmt.Errorf("share the screen: %w", err)
	}
	return m.screenStatus(ctx, services), nil
}

// ScreenOff takes control away first, then returns to the private desktop.
func (m *Manager) ScreenOff(ctx context.Context, id string) (ScreenStatus, error) {
	if err := m.requireLocalOpenRC(id); err != nil {
		return ScreenStatus{VM: id}, err
	}
	if err := m.stopSharing(ctx, id); err != nil {
		return ScreenStatus{VM: id}, err
	}
	services, err := m.ServicesStart(ctx, id)
	return m.screenStatus(ctx, services), err
}

func (m *Manager) stopSharing(ctx context.Context, id string) error {
	link, err := screenLink()
	if err != nil {
		return err
	}
	// The session may be gone, and then so is its control.
	_, _ = remoteInput(ctx, "stop")
	// Stop while the link still says which executable owns the port.
	if _, err := m.ServicesStop(ctx, id); err != nil {
		return err
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return forgetScreenSession()
}

// ReleaseScreen takes control of the screen away at once. It cannot fail in a way
// that matters: a session that does not answer is gone, and so is its control.
func (m *Manager) ReleaseScreen(ctx context.Context) {
	if screenShared() {
		_, _ = remoteInput(ctx, "stop")
	}
}

// TargetOff stops a local target completely. Unlike ScreenOff, it does not
// start the private desktop. It is safe to repeat.
func (m *Manager) TargetOff(ctx context.Context, id string) error {
	if screenShared() {
		return m.stopSharing(ctx, id)
	}
	_, err := m.ServicesStop(ctx, id)
	return err
}

func (m *Manager) requireLocalOpenRC(id string) error {
	if m == nil || m.Store == nil {
		return errors.New("store is required")
	}
	record, err := m.Store.Get(id)
	if err != nil {
		return err
	}
	if record.Kind != KindLocal || !openrc.Available() {
		return fmt.Errorf("%q is not a local target on OpenRC; only that can use your own screen", id)
	}
	return nil
}

func enableScreen(stage, python string) error {
	if filepath.Dir(stage) != openrcServiceRoot() {
		return errors.New("the local target is not installed correctly; run `noca vm add local` again")
	}
	link, err := screenLink()
	if err != nil {
		return err
	}
	// A target installed by an older NOCA has a launcher without this mode.
	launcher := filepath.Join(stage, openrcLauncherName)
	if err := os.WriteFile(launcher+".new", []byte(openrcDesktopScript), 0o700); err != nil {
		return err
	}
	if err := os.Rename(launcher+".new", launcher); err != nil {
		return err
	}
	if err := replaceLink(link, filepath.Join(stage, screenControllerName)); err != nil {
		return err
	}
	return replaceLink(python, link)
}

func replaceLink(target, link string) error {
	if info, err := os.Lstat(link); err == nil && info.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("refuse to replace %s", link)
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Symlink(target, link)
}
