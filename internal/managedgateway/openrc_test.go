// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

func exitError(t *testing.T, code int) error {
	t.Helper()
	if code == 0 {
		return nil
	}
	return fmt.Errorf("run rc-service: %w", exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run())
}

func TestOpenRCServiceStates(t *testing.T) {
	for _, test := range []struct {
		code                 int
		loaded, running, bad bool
	}{
		{code: openrc.StatusStarted, loaded: true, running: true},
		{code: openrc.StatusStarting, loaded: true, running: true},
		{code: openrc.StatusStopped},
		{code: openrc.StatusCrashed, loaded: true},
		{code: openrc.StatusUnsupervised, loaded: true},
		{code: 1, bad: true},
	} {
		t.Run(strconv.Itoa(test.code), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useOpenRC(t)
			manifest := testOwnedManifest(t, "linux")
			if manifest.ServiceManager != openrcUserManager {
				t.Fatalf("service manager = %q", manifest.ServiceManager)
			}
			root := mustCanonicalGatewayRoot()
			if err := installManagedLink(openrcServiceLink(manifest.ServiceIdentity), manifest.ServiceFile, root); err != nil {
				t.Fatal(err)
			}
			options := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "openrc", "options", manifest.ServiceIdentity)
			if err := os.MkdirAll(options, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(options, "child_pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(context.Context, string, []string, []string) ([]byte, error) { return nil, exitError(t, test.code) }
			states, err := systemStateInspector{run: run, goos: "linux"}.Services(context.Background(), openrcUserManager, os.Getuid())
			if test.bad {
				if err == nil {
					t.Fatal("unknown status was accepted")
				}
				return
			}
			if err != nil || len(states) != 1 {
				t.Fatalf("states = %#v, %v", states, err)
			}
			state := states[0]
			if state.Loaded != test.loaded || state.Running != test.running || (state.PID == os.Getpid()) != test.loaded {
				t.Fatalf("state = %#v", state)
			}
			if !serviceUsesManifest(state, manifest, manifest.DatabasePath, os.Getuid()) {
				t.Fatalf("rendered definition does not match its own manifest: %#v", state)
			}
		})
	}
}

func TestOpenRCStartRestartsCrashedService(t *testing.T) {
	for _, test := range []struct {
		loaded bool
		want   string
	}{{false, "start"}, {true, "restart"}} {
		t.Run(test.want, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useOpenRC(t)
			manifest := testOwnedManifest(t, "linux")
			var calls []string
			manager := Manager{GOOS: "linux", RunCommand: func(_ context.Context, name string, args, _ []string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return nil, nil
			}}
			manager.defaults()
			if err := manager.startService(context.Background(), &manifest, ServiceState{Loaded: test.loaded}, true); err != nil {
				t.Fatal(err)
			}
			if want := "rc-service --user " + manifest.ServiceIdentity + " " + test.want; len(calls) != 1 || calls[0] != want {
				t.Fatalf("calls = %q, want %q", calls, want)
			}
			info, err := os.Stat(openrcServiceLink(manifest.ServiceIdentity))
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("installed definition: %v, %v", info, err)
			}
		})
	}
}
