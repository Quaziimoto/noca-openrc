// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

const macOSPermissionsNotice = "macOS permissions required: enable Screen Recording and Accessibility for the installed computer_controller (computer-interaction-service in older packages) in System Settings > Privacy & Security, then restart services. Run as the logged-in desktop user with an unlocked Aqua session; install Chrome/Chromium."

func localServicePlatform() (string, error) {
	return servicePlatformForHost(runtime.GOOS, runtime.GOARCH)
}

func servicePlatformForHost(goos, arch string) (string, error) {
	switch goos {
	case "darwin":
		if arch == "arm64" {
			return macOSARM64ServicePlatform, nil
		}
		if arch == "amd64" {
			return macOSX8664ServicePlatform, nil
		}
	case "linux":
		if arch == "arm64" {
			return linuxARM64ServicePlatform, nil
		}
		if arch == "amd64" {
			return linuxX8664ServicePlatform, nil
		}
	case "windows":
		if arch == "amd64" || arch == "arm64" {
			return "windows", nil
		}
	}
	return "", fmt.Errorf("unsupported local service platform %s/%s", goos, arch)
}

func (w *vmAddWorkflow) initializeLocal() error {
	if strings.TrimSpace(w.opts.DisplayName) == "" {
		return fmt.Errorf("local VM name is required")
	}
	if w.opts.Password != "" || w.opts.InstanceName != "" {
		return fmt.Errorf("local targets do not accept SSH passwords or Multipass instances")
	}
	if _, err := localServicePlatform(); err != nil {
		return err
	}
	records, err := w.manager.Store.Load()
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Kind == KindLocal {
			return fmt.Errorf("this machine is already registered as %q; use vm services start/status/stop/restart", record.DisplayName)
		}
	}
	identity, err := user.Current()
	if err != nil {
		return fmt.Errorf("identify local desktop user: %w", err)
	}
	w.opts.Username = identity.Username
	w.opts.Port = 0
	if w.address == "" {
		w.address, err = detectLocalServiceAddress()
		if err != nil {
			return err
		}
		w.progress("[OK] Detected local service address: " + w.address)
	}
	return nil
}

// The shared installer still owns package layout, credentials, launchers,
// observation and the platform's lifecycle lock protocol. Only transport changes.
func (i RemoteServiceInstaller) withLocalTransport() RemoteServiceInstaller {
	i.local = true
	i.openrc = openrc.Available()
	if i.RunCommand == nil {
		i.RunCommand = runLocalServiceCommand
	}
	if i.UploadArchive == nil {
		i.UploadArchive = copyLocalServiceArchive
	}
	if i.UploadText == nil {
		i.UploadText = writeLocalServiceText
	}
	return i
}

type localServiceClient struct{}

func (localServiceClient) Close() error { return nil }
func (localServiceClient) NewSession() (sshSession, error) {
	return nil, fmt.Errorf("local targets do not use SSH sessions")
}

func runLocalServiceCommand(ctx context.Context, _ sshClient, command string) (string, error) {
	process := localServiceCommand(ctx, command)
	var stdout, stderr bytes.Buffer
	process.Stdout, process.Stderr = &stdout, &stderr
	// Status probes consume machine-readable stdout. PowerShell can emit
	// progress CLIXML on stderr even when the command succeeds.
	if err := process.Run(); err != nil {
		if stderr.Len() > 0 {
			return stdout.String(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func copyLocalServiceArchive(ctx context.Context, _ sshClient, source, destination string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	return writeLocalServiceFile(destination, src, 0o600)
}

func writeLocalServiceText(ctx context.Context, _ sshClient, destination, content string, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o600
	}
	return writeLocalServiceFile(destination, strings.NewReader(content), mode)
}

func writeLocalServiceFile(destination string, content io.Reader, mode os.FileMode) error {
	destination = filepath.FromSlash(destination)
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(destination), ".noca-upload-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	_, copyErr := io.Copy(file, content)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), destination)
}

type localLockSession struct {
	command  *exec.Cmd
	waitOnce sync.Once
	done     chan struct{}
	err      error
}

func (s *localLockSession) Wait() error {
	s.waitOnce.Do(func() { go func() { s.err = s.command.Wait(); close(s.done) }() })
	<-s.done
	return s.err
}
func (s *localLockSession) Close() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	err := terminateLocalServiceCommand(s.command)
	_ = s.Wait()
	return err
}

func openLocalServiceLockStream(command, platform string) (*serviceLockStream, error) {
	process := localServiceCommand(context.Background(), command)
	stdin, err := process.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := process.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	process.Stderr = io.Discard
	if err := process.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	ending := "\n"
	if platform == "windows" {
		ending = "\r\n"
	}
	return &serviceLockStream{session: &localLockSession{command: process, done: make(chan struct{})}, stdin: stdin, reader: bufio.NewReader(stdout), ending: ending, done: make(chan struct{})}, nil
}

func localLinuxHostSetupCommand(stage string) string {
	return shellCommandPrefix + shellQuote("set -eu\ncd "+shellQuote(stage)+`
if [ "$(id -u)" -eq 0 ]; then exec ./noca-host-setup.sh; fi
sudo -n true || { echo 'Linux host setup needs sudo. Run sudo -v in this terminal, then retry vm add local; keep service execution under the desktop user.' >&2; exit 1; }
exec sudo -n -E ./noca-host-setup.sh
`)
}
