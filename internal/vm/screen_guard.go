// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// driftwm guards the user's screen itself. On other desktops the launcher runs
// noca-control for that, and this file finds out which of the two it is.

const (
	driftwmBackend    = "driftwm"
	screenBackendFile = "NOCA_SCREEN_BACKEND"
	screenSessionName = "noca-screen-session"
	guardStartWait    = 15 * time.Second
	guardPollingTime  = 200 * time.Millisecond
	// The desktop may first ask the user whether NOCA may do this.
	guardAnswerWait     = 140 * time.Second
	desktopProbeTimeout = 20 * time.Second
)

// Desktop is what NOCA found out about the user's session.
type Desktop struct {
	Backend  string            `json:"backend"`
	Title    string            `json:"title"`
	Ready    bool              `json:"ready"`
	Problems []string          `json:"problems"`
	Limits   []string          `json:"limits"`
	Resume   string            `json:"resume"`
	Stop     string            `json:"stop"`
	Session  map[string]string `json:"session"`
}

// guardStatus is an answer of noca-control.
type guardStatus struct {
	State  string   `json:"state"`
	Reason string   `json:"reason"`
	Resume string   `json:"resume"`
	Stop   string   `json:"stop"`
	Limits []string `json:"limits"`
}

// probeDesktop examines the session with the installed controller. Tests replace
// it, so they never reach the session they run in.
var probeDesktop = func(ctx context.Context, python, backend string) (Desktop, error) {
	ctx, cancel := context.WithTimeout(ctx, desktopProbeTimeout)
	defer cancel()
	root := filepath.Dir(filepath.Dir(filepath.Dir(python)))
	command := exec.CommandContext(ctx, python, "-m", "computer_controller.platforms.linux.screen.probe", "--backend", backend)
	command.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "source"), "PYTHONDONTWRITEBYTECODE=1")
	var problems strings.Builder
	command.Stderr = &problems
	output, err := command.Output()
	if err != nil {
		if strings.Contains(problems.String(), "No module named") {
			return Desktop{}, errors.New("the installed screen controller is too old for this desktop; run scripts/install-screen.sh again")
		}
		lines := strings.Split(strings.TrimSpace(problems.String()), "\n")
		return Desktop{}, fmt.Errorf("examine the desktop: %w: %s", err, lines[len(lines)-1])
	}
	var desktop Desktop
	if err := json.Unmarshal(output, &desktop); err != nil {
		return Desktop{}, fmt.Errorf("examine the desktop: %w", err)
	}
	return desktop, nil
}

// findDesktop prefers driftwm's own guard, which also works with a controller
// that was installed before there were others.
func findDesktop(ctx context.Context, python, backend string) (Desktop, error) {
	if backend == "" || backend == driftwmBackend {
		_, err := driftwmRemoteInput(ctx)
		if err == nil {
			return Desktop{
				Backend: driftwmBackend, Title: driftwmBackend, Ready: true, Resume: "Mod+Ctrl+R", Stop: "Mod+Ctrl+Escape",
				Session: map[string]string{screenBackendFile: driftwmBackend},
			}, nil
		}
		if backend == driftwmBackend {
			return Desktop{}, fmt.Errorf("this session's driftwm cannot share its screen (it needs the remote-input command): %w", err)
		}
	}
	return probeDesktop(ctx, python, backend)
}

// ScreenCheck says what NOCA could do with this session. It changes nothing.
func (m *Manager) ScreenCheck(ctx context.Context, id, backend string) (Desktop, error) {
	if err := m.requireLocalOpenRC(id); err != nil {
		return Desktop{}, err
	}
	python, err := screenPythonPath()
	if err != nil {
		return Desktop{}, err
	}
	return findDesktop(ctx, python, backend)
}

func screenPythonPath() (string, error) {
	root, err := screenInstallRoot()
	if err != nil {
		return "", err
	}
	python := filepath.Join(root, screenPython)
	if _, err := os.Stat(python); err != nil {
		return "", errors.New("the screen controller is not installed; run scripts/install-screen.sh from the NOCA source first")
	}
	return python, nil
}

func runtimePath(parts ...string) (string, error) {
	directory := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(directory) {
		return "", errors.New("XDG_RUNTIME_DIR is required to share the screen")
	}
	return filepath.Join(append([]string{directory}, parts...)...), nil
}

// saveScreenSession records the desktop and its addresses for the launcher. Like
// the link, they do not survive a reboot.
func saveScreenSession(desktop Desktop) error {
	if err := forgetScreenSession(); err != nil {
		return err
	}
	directory, err := runtimePath(screenSessionName)
	if err != nil {
		return err
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		return err
	}
	for name, value := range desktop.Session {
		if name != filepath.Base(name) {
			return fmt.Errorf("unexpected session variable %q", name)
		}
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func forgetScreenSession() error {
	directory, err := runtimePath(screenSessionName)
	if err != nil {
		return err
	}
	return os.RemoveAll(directory)
}

// screenBackend is the desktop that is shared now. Without a record it is
// driftwm, which was the only one before there were records.
func screenBackend() string {
	file, err := runtimePath(screenSessionName, screenBackendFile)
	if err != nil {
		return driftwmBackend
	}
	content, err := os.ReadFile(file)
	if err != nil || len(content) == 0 {
		return driftwmBackend
	}
	return string(content)
}

// remoteInput starts or stops the agent's control, whoever guards the screen.
func remoteInput(ctx context.Context, verb string) (string, error) {
	if screenBackend() == driftwmBackend {
		return driftwmRemoteInput(ctx, verb)
	}
	status, err := askGuard(ctx, verb)
	return status.State, err
}

// askGuard sends one request to noca-control. It waits for it only to start.
var askGuard = func(ctx context.Context, request string) (guardStatus, error) {
	address, err := runtimePath("noca-control", "socket")
	if err != nil {
		return guardStatus{}, err
	}
	deadline := time.Now().Add(guardStartWait)
	for {
		connection, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", address)
		if err == nil {
			return askGuardOver(connection, request)
		}
		if request != "start" || time.Now().After(deadline) {
			return guardStatus{}, fmt.Errorf("noca-control does not run: %w", err)
		}
		select {
		case <-ctx.Done():
			return guardStatus{}, ctx.Err()
		case <-time.After(guardPollingTime):
		}
	}
}

func askGuardOver(connection net.Conn, request string) (guardStatus, error) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(guardAnswerWait))
	if err := json.NewEncoder(connection).Encode(map[string]string{"ask": request}); err != nil {
		return guardStatus{}, err
	}
	line, err := bufio.NewReader(connection).ReadBytes('\n')
	if err != nil {
		return guardStatus{}, fmt.Errorf("noca-control did not answer: %w", err)
	}
	var reply struct {
		Answer guardStatus `json:"answer"`
		Error  string      `json:"error"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return guardStatus{}, err
	}
	if reply.Error != "" {
		return guardStatus{}, errors.New(reply.Error)
	}
	return reply.Answer, nil
}
