// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/credentials"
	"github.com/NVIDIA/NOCA/internal/openrc"
)

func openrcInstaller(t *testing.T) RemoteServiceInstaller {
	t.Helper()
	previous := openrc.Available
	openrc.Available = func() bool { return true }
	t.Cleanup(func() { openrc.Available = previous })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	return RemoteServiceInstaller{}.withLocalTransport()
}

func TestOpenRCTargetNeedsNoRootOrSystemd(t *testing.T) {
	installer := openrcInstaller(t)
	stage, archive, create, extract, auth, setup, launch, verify, err := installer.buildLinuxPlan(InstallOptions{SecureCredentials: true}, "1.2.3", "package.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(os.Getenv("HOME"), ".noca", "services", "1.2.3"); stage != want {
		t.Fatalf("stage = %q, want %q", stage, want)
	}
	for _, command := range []string{archive, create, extract, auth, setup, launch, verify, openrcServiceCommand(stage, "restart")} {
		for _, forbidden := range []string{"sudo", "systemctl", "apt", "/opt/"} {
			if strings.Contains(command, forbidden) {
				t.Errorf("%q contains %q", command, forbidden)
			}
		}
	}
	for _, version := range []string{"..", "../x", "."} {
		if _, _, _, _, _, _, _, _, err := installer.buildLinuxPlan(InstallOptions{}, version, "p"); err == nil {
			t.Errorf("version %q was accepted", version)
		}
	}
}

func TestOpenRCServiceLinkIsVerified(t *testing.T) {
	installer := openrcInstaller(t)
	stage := filepath.Join(openrcServiceRoot(), "1.2.3")
	target := filepath.Join(stage, openrcServiceName(stage))
	if err := installer.verifyOpenRCDefinition(stage); err == nil {
		t.Fatal("missing service was accepted")
	}
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/sbin/openrc-run\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 { // linking again is a no-op
		if err := linkOpenRCService(stage, target); err != nil {
			t.Fatal(err)
		}
	}
	if err := installer.verifyOpenRCDefinition(stage); err != nil {
		t.Fatal(err)
	}
	link, _ := openrcServiceLink(stage)
	if err := errors.Join(os.Remove(link), os.WriteFile(link, []byte("mine"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := linkOpenRCService(stage, target); err == nil {
		t.Fatal("a foreign service was replaced")
	}
	if err := installer.verifyOpenRCDefinition(stage); err == nil {
		t.Fatal("a foreign service was accepted")
	}
}

func TestRestoreLocalServiceKeyRejectsOtherPaths(t *testing.T) {
	openrcInstaller(t)
	root := openrcServiceRoot()
	for _, key := range []string{"", "/etc/passwd", filepath.Join(root, "1", "service-tls", "other"), root + "/../x/1/service-tls/noca-tls-key", filepath.Join(root, "a", "b", "service-tls", openrcTLSKeyName)} {
		if err := RestoreLocalServiceKey(context.Background(), credentials.Default(), key); !errors.Is(err, credentials.ErrDenied) {
			t.Errorf("key %q: %v", key, err)
		}
	}
}

func TestOpenRCDesktopScriptParses(t *testing.T) {
	command := exec.Command("bash", "-n")
	command.Stdin = strings.NewReader(openrcDesktopScript)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
