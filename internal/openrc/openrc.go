// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package openrc describes OpenRC user services: where definitions live, how
// values are quoted, and how to read the state of a supervised service.
package openrc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Status codes returned by `rc-service <service> status` for services that use
// supervise-daemon. Any other code means the state could not be determined.
const (
	StatusStarted      = 0
	StatusStopped      = 3
	StatusStopping     = 4
	StatusStarting     = 8
	StatusInactive     = 16
	StatusCrashed      = 32
	StatusUnsupervised = 64
)

var sessionVariables = []string{"DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY"}

// displayVariables are recorded too, but only the private desktop's launcher
// reads them: a service that got DISPLAY could open windows in an X11 session.
var displayVariables = []string{"DISPLAY", "XAUTHORITY"}

// Available reports whether this host was booted with OpenRC and supports user
// services. Tests replace it so results do not depend on the host.
var Available = func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return false
	}
	if _, err := os.Stat("/run/openrc/softlevel"); err != nil {
		return false
	}
	if _, err := exec.LookPath("rc-service"); err != nil {
		return false
	}
	directory, err := stateDirectory()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(directory, "softlevel"))
	return err == nil
}

// InitDirectory holds the current user's service scripts.
func InitDirectory(home string) string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "rc", "init.d")
}

func runtimeDirectory() (string, error) {
	directory := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(directory) {
		return "", errors.New("XDG_RUNTIME_DIR is required for OpenRC user services")
	}
	return directory, nil
}

func stateDirectory() (string, error) {
	directory, err := runtimeDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, "openrc"), nil
}

// ChildPID returns the supervised process, or 0 while there is none.
func ChildPID(service string) int {
	directory, err := stateDirectory()
	if err != nil {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(directory, "options", service, "child_pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid < 1 {
		return 0
	}
	return pid
}

// StatusCode extracts the rc-service exit status from a command error.
func StatusCode(err error) (int, bool) {
	if err == nil {
		return StatusStarted, true
	}
	var exit interface{ ExitCode() int }
	if !errors.As(err, &exit) {
		return 0, false
	}
	switch code := exit.ExitCode(); code {
	case StatusStopped, StatusStopping, StatusStarting, StatusInactive, StatusCrashed, StatusUnsupervised:
		return code, true
	default:
		return 0, false
	}
}

// Quote encodes one literal POSIX shell word.
func Quote(value string) (string, error) {
	if strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("OpenRC values must not contain NUL or newlines")
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", nil
}

// Unquote reverses Quote and rejects anything Quote does not produce.
func Unquote(value string) (string, bool) {
	if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
		return "", false
	}
	parts := strings.Split(value[1:len(value)-1], `'\''`)
	for _, part := range parts {
		if strings.Contains(part, "'") {
			return "", false
		}
	}
	return strings.Join(parts, "'"), true
}

// Service is a supervise-daemon user service.
type Service struct {
	Description string
	Command     []string
	Environment [][2]string
	LogPath     string
	// RespawnDelay is in seconds. Respawning is never abandoned.
	RespawnDelay int
	// StopTimeout is in seconds, after which the process is killed.
	StopTimeout int
	// RequiredSocket must exist before the service starts, when set.
	RequiredSocket string
	// StartPre is an optional command that must succeed before each start.
	StartPre []string
}

// Render returns the service script. supervise-daemon.sh evaluates the command
// and log settings a second time, so those are quoted twice.
func (s Service) Render() ([]byte, error) {
	if len(s.Command) == 0 {
		return nil, errors.New("OpenRC service has no command")
	}
	w := &scriptWriter{}
	w.line("#!/sbin/openrc-run")
	w.line("# Managed by NOCA; changes are overwritten or rejected.")
	w.line("description=%s", w.quote(s.Description))
	w.line("supervisor=supervise-daemon")
	w.line("command=%s", w.quote(w.quote(s.Command[0])))
	if len(s.Command) > 1 {
		w.line("command_args=%s", w.quote(w.words(s.Command[1:])))
	}
	w.line("respawn_delay=%d", s.RespawnDelay)
	w.line("respawn_max=0")
	w.line("retry=TERM/%d/KILL/5", s.StopTimeout)
	w.line("output_log=%s", w.quote(w.quote(s.LogPath)))
	w.line("error_log=%s", w.quote(w.quote(s.LogPath)))
	for _, entry := range s.Environment {
		w.line("export %s=%s", entry[0], w.quote(entry[1]))
	}
	// OpenRC drops these from the environment; see SaveSession.
	w.line("for noca_name in %s; do", strings.Join(sessionVariables, " "))
	w.line(`	if [ -r "${XDG_RUNTIME_DIR}/%s/${noca_name}" ]; then`, sessionDirectory)
	w.line(`		export "${noca_name}=$(cat "${XDG_RUNTIME_DIR}/%s/${noca_name}")"`, sessionDirectory)
	w.line("	fi")
	w.line("done")
	if s.RequiredSocket != "" || len(s.StartPre) > 0 {
		w.line("start_pre() {")
		if s.RequiredSocket != "" {
			socket := w.quote(s.RequiredSocket)
			w.line("	if [ ! -S %s ]; then", socket)
			w.line("		eerror %s", w.quote("Socket "+s.RequiredSocket+" is missing; start its service first"))
			w.line("		return 1")
			w.line("	fi")
		}
		if len(s.StartPre) > 0 {
			w.line("	%s", w.words(s.StartPre))
		}
		w.line("}")
	}
	if w.err != nil {
		return nil, w.err
	}
	return []byte(w.out.String()), nil
}

type scriptWriter struct {
	out strings.Builder
	err error
}

func (w *scriptWriter) line(format string, args ...any) {
	fmt.Fprintf(&w.out, format+"\n", args...)
}

func (w *scriptWriter) quote(value string) string {
	quoted, err := Quote(value)
	if err != nil && w.err == nil {
		w.err = err
	}
	return quoted
}

func (w *scriptWriter) words(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = w.quote(value)
	}
	return strings.Join(quoted, " ")
}

// Parse reads the program and exported environment from a rendered script.
func Parse(script string) (program string, environment map[string]string) {
	environment = map[string]string{}
	for _, line := range strings.Split(script, "\n") {
		if value, ok := strings.CutPrefix(line, "command="); ok {
			if outer, ok := Unquote(value); ok {
				program, _ = Unquote(outer)
			}
			continue
		}
		assignment, ok := strings.CutPrefix(line, "export ")
		if !ok {
			continue
		}
		key, quoted, _ := strings.Cut(assignment, "=")
		if value, ok := Unquote(quoted); ok {
			environment[key] = value
		}
	}
	return program, environment
}

const sessionDirectory = "noca-session"

// SaveSession records where the caller's session bus and display are,
// for service scripts to restore. The files are private, live in the runtime
// directory, and are refreshed before every start.
func SaveSession() error {
	base, err := runtimeDirectory()
	if err != nil {
		return err
	}
	directory := filepath.Join(base, sessionDirectory)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if os.Getenv("DISPLAY") != "" && os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("XDG_SESSION_TYPE") == "x11" {
		// The user left an earlier Wayland session for this one.
		if err := os.Remove(filepath.Join(directory, "WAYLAND_DISPLAY")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, name := range append(append([]string{}, sessionVariables...), displayVariables...) {
		// A caller outside the session must not erase what a session recorded.
		if value := os.Getenv(name); value != "" {
			if err := writeAtomic(directory, name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeAtomic(directory, name, value string) error {
	file, err := os.CreateTemp(directory, "."+name+"-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.WriteString(value)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(directory, name))
}
