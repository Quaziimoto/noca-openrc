// SPDX-License-Identifier: Apache-2.0

// Package relayservice installs a per-sandbox host service. The OS owns process
// restart and termination; registry PIDs are diagnostic, never kill targets.
package relayservice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/openrc"
)

type Service struct {
	Home, Executable, Config, Target, Instance string
	Run                                        func(context.Context, string, ...string) error
}

func (s Service) Label() string {
	sum := sha256.Sum256([]byte(s.Target + "\x00" + s.Instance))
	return fmt.Sprintf("com.nvidia.noca.relay.%x", sum[:16])
}
func (s Service) command(ctx context.Context, name string, args ...string) error {
	if s.Run != nil {
		return s.Run(ctx, name, args...)
	}
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
func (s Service) args() []string {
	args := []string{s.Executable, "relay-worker", s.Target, "--instance", s.Instance}
	if s.Config != "" {
		args = append(args, "--config", s.Config)
	}
	return args
}
func (s Service) path() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(s.Home, "Library", "LaunchAgents", s.Label()+".plist"), nil
	case "linux":
		if openrc.Available() {
			return filepath.Join(openrc.InitDirectory(s.Home), s.Label()), nil
		}
		return filepath.Join(s.Home, ".config", "systemd", "user", s.Label()+".service"), nil
	default:
		return "", fmt.Errorf("managed relay is unsupported on %s", runtime.GOOS)
	}
}
func xmlText(v string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(v))
	return b.String()
}
func (s Service) plist() string {
	var args strings.Builder
	for _, arg := range s.args() {
		fmt.Fprintf(&args, "<string>%s</string>", xmlText(arg))
	}
	return `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>` + s.Label() + `</string><key>ProgramArguments</key><array>` + args.String() + `</array><key>StandardOutPath</key><string>` + xmlText(s.logPath()) + `</string><key>StandardErrorPath</key><string>` + xmlText(s.logPath()) + `</string><key>WorkingDirectory</key><string>` + xmlText(s.Home) + `</string><key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>5</integer><key>EnvironmentVariables</key><dict><key>PATH</key><string>` + xmlText(os.Getenv("PATH")) + `</string></dict></dict></plist>`
}
func unitQuote(v string) string {
	return strconv.Quote(strings.ReplaceAll(strings.ReplaceAll(v, "%", "%%"), "$", "$$"))
}
func (s Service) unit() string {
	args := s.args()
	for i := range args {
		args[i] = unitQuote(args[i])
	}
	return "[Unit]\nDescription=NOCA sandbox relay\nStartLimitIntervalSec=0\n[Service]\nExecStart=" + strings.Join(args, " ") + "\nRestart=always\nRestartSec=5\n[Install]\nWantedBy=default.target\n"
}
func (s Service) Ensure(ctx context.Context) error {
	return s.ensure(ctx, false)
}

// Restart refreshes only this sandbox instance's managed worker.
func (s Service) Restart(ctx context.Context) error {
	return s.ensure(ctx, true)
}

func (s Service) ensure(ctx context.Context, restart bool) error {
	path, err := s.path()
	if err != nil {
		return err
	}
	if openrc.Available() {
		return s.ensureOpenRC(ctx, path, restart)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	content := s.unit()
	if runtime.GOOS == "darwin" {
		content = s.plist()
	}
	previous, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	changed := len(previous) > 0 && string(previous) != content
	if err = s.writeDefinition(path, content, 0o600); err != nil {
		return err
	}
	if restart && !changed && runtime.GOOS == "darwin" {
		if err := s.activate(ctx, path, false); err != nil {
			return err
		}
		// Restart a loaded job in place. Bootout/bootstrap can mistake the
		// still-unloading old job for a successful concurrent bootstrap.
		return s.command(ctx, "launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", os.Getuid(), s.Label()))
	}
	return s.activate(ctx, path, changed || restart)
}

func (s Service) Remove(ctx context.Context) error {
	path, err := s.path()
	if err != nil {
		return err
	}
	if openrc.Available() {
		return s.removeOpenRC(ctx, path)
	}
	if runtime.GOOS == "linux" {
		return s.removeLinux(ctx, path)
	}
	return s.removeDarwin(ctx, path)
}

func (s Service) removeDarwin(ctx context.Context, path string) error {
	// Remove persistence before stopping the service, including self-removal.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	domain := fmt.Sprintf("gui/%d/%s", os.Getuid(), s.Label())
	if s.command(ctx, "launchctl", "print", domain) != nil {
		return nil
	}
	return s.command(ctx, "launchctl", "bootout", domain)
}

func (s Service) removeLinux(ctx context.Context, path string) error {
	unit := s.Label() + ".service"
	if _, err := os.Stat(path); err == nil {
		// Disable while the definition exists, but do not stop yet: the
		// caller may be the worker removing its own orphaned service.
		if err := s.command(ctx, "systemctl", "--user", "disable", unit); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.command(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	// Queue the stop only after persistence is removed. A stop job suppresses
	// Restart=always, and --no-block avoids waiting for our own process to exit.
	err := s.command(ctx, "systemctl", "--user", "stop", "--no-block", unit)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 5 {
		return nil // systemd reports that the unit is already not loaded.
	}
	return err
}

func (s Service) logPath() string {
	return filepath.Join(s.Home, config.DirName, "relay", s.Label()+".log")
}
func (s Service) writeDefinition(path, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(s.logPath()), 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(s.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = log.Close(); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".relay-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.WriteString(content)
	err = errors.Join(err, file.Chmod(mode), file.Close())
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (s Service) activate(ctx context.Context, path string, changed bool) error {
	if runtime.GOOS == "darwin" {
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		if s.command(ctx, "launchctl", "print", domain+"/"+s.Label()) == nil {
			if !changed {
				return nil
			}
			if err := s.command(ctx, "launchctl", "bootout", domain+"/"+s.Label()); err != nil {
				return err
			}
		}
		return s.bootstrap(ctx, domain, path)
	}
	if err := s.command(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := s.command(ctx, "systemctl", "--user", "enable", "--now", s.Label()+".service"); err != nil {
		return err
	}
	if changed {
		return s.command(ctx, "systemctl", "--user", "restart", s.Label()+".service")
	}
	return nil
}

// launchd may acknowledge bootout before releasing the old job. Retry startup
// briefly, also accepting a concurrent successful bootstrap of this same job.
func (s Service) bootstrap(ctx context.Context, domain, path string) error {
	var err error
	for attempt := 0; attempt < 40; attempt++ {
		err = s.command(ctx, "launchctl", "bootstrap", domain, path)
		if err == nil {
			return nil
		}
		if s.command(ctx, "launchctl", "print", domain+"/"+s.Label()) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return err
}
