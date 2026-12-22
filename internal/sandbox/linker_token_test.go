// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/credentials"
	"github.com/NVIDIA/NOCA/internal/openshell"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
	"github.com/NVIDIA/NOCA/internal/vm"
)

type memoryCredentials map[string][]byte

func (m memoryCredentials) Probe(context.Context) error { return nil }
func (m memoryCredentials) Read(_ context.Context, ref string) ([]byte, error) {
	if value, ok := m[ref]; ok {
		return value, nil
	}
	return nil, credentials.ErrMissing
}
func (m memoryCredentials) Create(_ context.Context, ref string, value []byte) error {
	m[ref] = append([]byte(nil), value...)
	return nil
}
func (m memoryCredentials) Delete(_ context.Context, ref string) error {
	delete(m, ref)
	return nil
}

// The protected VM store is the Linux default and selects host-side delivery.
func TestLinkerDeliversTokenFromHostWithProtectedStore(t *testing.T) {
	sandboxes, vms := protectedLinkStores(t)
	fail := ""
	runtime := credentialLinkRuntime(t, &fail)
	stored := ""
	linker := NewLinker(sandboxes, vms, runtime)
	linker.DeliverToken = func(_ context.Context, record Record, token string) error {
		if record.OpenShellObjectID != "object" {
			t.Errorf("delivered to %+v", record)
		}
		stored = token
		return nil
	}
	expect := func(step, token, linked string) {
		t.Helper()
		record, err := sandboxes.GetSandbox("sbx")
		if err != nil {
			t.Fatal(err)
		}
		if stored != token || record.LinkedVM != linked {
			t.Fatalf("%s: token %q, linked %q; want %q, %q", step, stored, record.LinkedVM, token, linked)
		}
	}
	fail = "sandbox exec"
	if _, err := linker.Link(t.Context(), "sbx", "vm-a"); err == nil {
		t.Fatal("link succeeded without a config change")
	}
	expect("failed first link", "", "")
	fail = ""
	if _, err := linker.Link(t.Context(), "sbx", "vm-a"); err != nil {
		t.Fatal(err)
	}
	expect("link", "token-a", "vm-a")
	fail = "policy set"
	if _, err := linker.Link(t.Context(), "sbx", "vm-b"); err == nil {
		t.Fatal("relink succeeded without a policy change")
	}
	expect("failed relink", "token-a", "vm-a")
	fail = ""
	if _, err := linker.Link(t.Context(), "sbx", "vm-b"); err != nil {
		t.Fatal(err)
	}
	expect("relink", "token-b", "vm-b")
	stored = "" // a restarted container has an empty /dev/shm
	if _, err := linker.EnsureLinkedForTask("sbx"); err != nil {
		t.Fatal(err)
	}
	expect("task start", "token-b", "vm-b")
	if _, err := linker.Unlink(t.Context(), "sbx"); err != nil {
		t.Fatal(err)
	}
	expect("unlink", "", "")
	linker.DeliverToken = nil
	if _, err := linker.Link(t.Context(), "sbx", "vm-a"); err == nil {
		t.Fatal("linked without a host-side delivery")
	}
}

func protectedLinkStores(t *testing.T) (*Store, *vm.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	sandboxes := NewStore(filepath.Join(root, "sandboxes.yaml"))
	if err := sandboxes.UpsertSandbox(Record{AgentRuntime: sandboxpkg.RuntimeNative, ID: "sbx", OpenShellObjectID: "object"}); err != nil {
		t.Fatal(err)
	}
	vms := vm.NewFileStore(filepath.Join(root, "vms.yaml"))
	vms.Secrets = &credentials.Store{Root: root, Backend: memoryCredentials{}}
	if _, err := vms.Secrets.Configure(t.Context(), "secret-service"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := vms.Upsert(vm.Record{ServiceTransport: vm.ServiceTransportHTTPS, ID: "vm-" + name, DisplayName: "vm-" + name, Address: map[string]string{"a": "10.0.0.1", "b": "10.0.0.2"}[name], ServiceAuthToken: "token-" + name}); err != nil {
			t.Fatal(err)
		}
	}
	return sandboxes, vms
}

func credentialLinkRuntime(t *testing.T, fail *string) *fakeRuntime {
	return &fakeRuntime{runContextFunc: func(_ context.Context, args ...string) (openshell.Result, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "token-a") || strings.Contains(line, "token-b") {
			t.Error("token appeared in OpenShell arguments")
		}
		if *fail != "" && strings.HasPrefix(line, *fail) {
			return openshell.Result{}, errors.New("exit status 1")
		}
		if strings.HasPrefix(line, "policy get") {
			return policyCommandOutput("version: 1\nnetwork_policies: {}\n"), nil
		}
		return openshell.Result{Stdout: "NOCA_RUNTIME_CREDENTIAL_READY"}, nil
	}}
}

func TestProtectedUnlinkKeepsLinkUntilCleanupCompletes(t *testing.T) {
	sandboxes, vms := protectedLinkStores(t)
	fail := ""
	runtime := credentialLinkRuntime(t, &fail)
	linker := NewLinker(sandboxes, vms, runtime)
	interrupted := errors.New("Docker connection lost")
	var deliveryErr error
	linker.DeliverToken = func(_ context.Context, record Record, token string) error {
		if record.OpenShellObjectID != "object" {
			t.Fatalf("unexpected sandbox object ID: %q", record.OpenShellObjectID)
		}
		if token == "" {
			assertProtectedSandboxVM(t, sandboxes, "vm-a")
		}
		return deliveryErr
	}
	if _, err := linker.Link(t.Context(), "sbx", "vm-a"); err != nil {
		t.Fatal(err)
	}

	// The command loses Docker after updating the config. Rollback also needs
	// Docker, so the registry must retain the original link for another attempt.
	deliveryErr = interrupted
	if _, err := linker.Unlink(t.Context(), "sbx"); !errors.Is(err, interrupted) {
		t.Fatalf("unlink error = %v, want %v", err, interrupted)
	}
	assertProtectedSandboxVM(t, sandboxes, "vm-a")

	deliveryErr = nil
	baseRun := runtime.runContextFunc
	runtime.runContextFunc = func(ctx context.Context, args ...string) (openshell.Result, error) {
		if strings.HasPrefix(strings.Join(args, " "), "policy get") {
			assertProtectedSandboxVM(t, sandboxes, "vm-a")
		}
		return baseRun(ctx, args...)
	}
	if _, err := linker.Unlink(t.Context(), "sbx"); err != nil {
		t.Fatal(err)
	}
	assertProtectedSandboxVM(t, sandboxes, "")
}

func assertProtectedSandboxVM(t *testing.T, store *Store, want string) {
	t.Helper()
	record, err := store.GetSandbox("sbx")
	if err != nil {
		t.Fatal(err)
	}
	if record.LinkedVM != want {
		t.Fatalf("sandbox linked VM = %q, want %q", record.LinkedVM, want)
	}
}
