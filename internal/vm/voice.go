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

	"github.com/gofrs/flock"
)

// Voice control is a program in the user's session. Its socket in the runtime
// directory says whether it runs, so it is off after a reboot.

const (
	voicePython      = "python/bin/python3.12"
	voiceStartWait   = 60 * time.Second
	voiceStopWait    = 15 * time.Second
	voicePollingTime = 200 * time.Millisecond
)

// VoiceOptions are the choices `noca voice on` offers.
type VoiceOptions struct {
	Name  string // wake phrase
	Model string // Claude model; empty for the user's default
}

// VoiceStatus describes the running voice control, if there is one.
type VoiceStatus struct {
	On      bool   `json:"on"`
	VM      string `json:"vm,omitempty"`
	Name    string `json:"name,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Working bool   `json:"working"`
	Paused  bool   `json:"paused"`
}

// startVoice runs the program detached from this command. Tests replace it.
var startVoice = func(ctx context.Context, python string, arguments, environment []string, log *os.File) error {
	command := exec.CommandContext(ctx, "setsid", append([]string{"--fork", python}, arguments...)...)
	command.Env, command.Stdout, command.Stderr = environment, log, log
	return command.Run()
}

func voiceInstallRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "noca", "voice"), nil
}

func voiceDirectory() (string, error) {
	directory := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(directory) {
		return "", errors.New("XDG_RUNTIME_DIR is required for voice control")
	}
	return filepath.Join(directory, "noca-voice"), nil
}

func askVoice(ctx context.Context, request string) (VoiceStatus, error) {
	directory, err := voiceDirectory()
	if err != nil {
		return VoiceStatus{}, err
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	connection, err := dialer.DialContext(ctx, "unix", filepath.Join(directory, "socket"))
	if err != nil {
		return VoiceStatus{}, nil //nolint:nilerr // Nobody listens: it is off.
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(connection, request); err != nil {
		return VoiceStatus{}, err
	}
	line, err := bufio.NewReader(connection).ReadBytes('\n')
	if err != nil {
		return VoiceStatus{}, fmt.Errorf("voice control did not answer: %w", err)
	}
	status := VoiceStatus{On: true}
	return status, json.Unmarshal(line, &status)
}

// VoiceStatus reports without changing anything.
func (m *Manager) VoiceStatus(ctx context.Context) (VoiceStatus, error) {
	return askVoice(ctx, "status")
}

// VoiceOn starts listening. The target must use the user's own screen, so that is
// turned on too, but control stays off until the wake phrase is heard.
func (m *Manager) VoiceOn(ctx context.Context, id string, options VoiceOptions) (VoiceStatus, error) {
	if err := m.requireLocalOpenRC(id); err != nil {
		return VoiceStatus{}, err
	}
	if len(strings.Fields(options.Name)) < 2 {
		return VoiceStatus{}, errors.New("the wake phrase needs at least two words, such as \"Hey Noca\"")
	}
	root, err := voiceInstallRoot()
	if err != nil {
		return VoiceStatus{}, err
	}
	python := filepath.Join(root, voicePython)
	if _, err := os.Stat(python); err != nil {
		return VoiceStatus{}, errors.New("voice control is not installed; run scripts/install-voice.sh from the NOCA source first")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		return VoiceStatus{}, errors.New("voice control needs the claude command; install Claude Code and log in first")
	}
	if status, err := askVoice(ctx, "status"); err != nil || status.On {
		return status, err
	}
	if !screenShared() {
		if _, err := m.ScreenOn(ctx, id, ""); err != nil {
			return VoiceStatus{}, err
		}
	}
	if _, err := remoteInput(ctx, "stop"); err != nil {
		return VoiceStatus{}, err
	}
	directory, err := voiceDirectory()
	if err != nil {
		return VoiceStatus{}, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return VoiceStatus{}, err
	}
	logPath := filepath.Join(directory, "log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return VoiceStatus{}, err
	}
	defer log.Close()
	noca, err := os.Executable()
	if err != nil {
		return VoiceStatus{}, err
	}
	arguments := []string{"-m", "noca_voice", "run", "--vm", id, "--name", options.Name, "--models", filepath.Join(root, "models")}
	if options.Model != "" {
		arguments = append(arguments, "--model", options.Model)
	}
	environment := append(os.Environ(), "PYTHONPATH="+root, "PYTHONUNBUFFERED=1", "NOCA_BIN="+noca)
	if err := startVoice(ctx, python, arguments, environment, log); err != nil {
		return VoiceStatus{}, fmt.Errorf("start voice control: %w", err)
	}
	return waitForVoice(ctx, directory, logPath)
}

func waitForVoice(ctx context.Context, directory, logPath string) (VoiceStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, voiceStartWait)
	defer cancel()
	for {
		status, err := askVoice(ctx, "status")
		if err == nil && status.On {
			return status, nil
		}
		content, _ := os.ReadFile(logPath)
		if reason, failed := voiceFailure(string(content)); failed {
			return VoiceStatus{}, fmt.Errorf("voice control did not start: %s", reason)
		}
		select {
		case <-ctx.Done():
			return VoiceStatus{}, fmt.Errorf("voice control did not start in time; see %s", filepath.Join(directory, "log"))
		case <-time.After(voicePollingTime):
		}
	}
}

// voiceFailure finds the line with which the program says that it gave up.
func voiceFailure(log string) (string, bool) {
	for _, line := range strings.Split(log, "\n") {
		if reason, found := strings.CutPrefix(line, "noca-voice failed: "); found {
			return reason, true
		}
	}
	return "", false
}

// waitWhileVoiceStarts returns once the program can be asked to quit, or is not
// there. It holds its lock from the start, but answers only when it has loaded.
func waitWhileVoiceStarts(ctx context.Context) error {
	directory, err := voiceDirectory()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(directory, "lock")); err != nil {
		return nil //nolint:nilerr // It never ran in this session.
	}
	ctx, cancel := context.WithTimeout(ctx, voiceStartWait)
	defer cancel()
	for {
		lock := flock.New(filepath.Join(directory, "lock"))
		free, err := lock.TryLock()
		_ = lock.Close()
		if err != nil || free {
			return err
		}
		if status, err := askVoice(ctx, "status"); err != nil || status.On {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("voice control is still starting, and does not answer")
		case <-time.After(voicePollingTime):
		}
	}
}

// VoiceOff stops listening and takes control back. It is safe to repeat.
func (m *Manager) VoiceOff(ctx context.Context) (VoiceStatus, error) {
	if err := waitWhileVoiceStarts(ctx); err != nil {
		return VoiceStatus{}, err
	}
	status, err := askVoice(ctx, "quit")
	if err != nil || !status.On {
		return VoiceStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, voiceStopWait)
	defer cancel()
	for {
		now, err := askVoice(ctx, "status")
		if err == nil && !now.On {
			return VoiceStatus{}, nil
		}
		select {
		case <-ctx.Done():
			return status, fmt.Errorf("voice control did not stop; its process is %d", status.PID)
		case <-time.After(voicePollingTime):
		}
	}
}
