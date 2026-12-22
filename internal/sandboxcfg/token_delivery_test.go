// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandboxcfg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/openshell"
)

func TestDeliverServiceTokenUsesComputeIdentityAndStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake executable")
	}
	directory := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_LOG\"\nif [ \"$3\" = ps ]; then printf '%s\\n' \"$TEST_CONTAINER_IDS\"; exit 0; fi\ncat > \"$TEST_LOG.stdin\"\n[ -z \"$TEST_FAILURE\" ] || { echo \"$TEST_FAILURE\" >&2; exit 1; }\necho NOCA_TOKEN_PLACED\n"
	if err := os.WriteFile(filepath.Join(directory, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(directory, "arguments")
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_LOG", log)
	id := strings.Repeat("a", 64)
	t.Setenv("TEST_CONTAINER_IDS", id)
	const token = "synthetic-service-token"
	deliver := func() error {
		return DeliverServiceToken(context.Background(), "unix:///managed", "instance", "gateway", "workspace", token)
	}
	if err := deliver(); err != nil {
		t.Fatal(err)
	}
	arguments, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--host unix:///managed ps", "sandbox-id=instance", "sandbox-namespace=gateway", "sandbox-workspace=workspace", "exec --interactive --user sandbox:sandbox " + id + " /usr/local/bin/python3 -I -S -c"} {
		if !strings.Contains(string(arguments), want) {
			t.Fatalf("docker arguments missing %q: %s", want, arguments)
		}
	}
	if strings.Contains(string(arguments), token) {
		t.Fatal("token appeared in process arguments")
	}
	if input, _ := os.ReadFile(log + ".stdin"); string(input) != token {
		t.Fatalf("stdin = %q", input)
	}
	t.Setenv("TEST_FAILURE", token)
	if err := deliver(); err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("unexpected delivery error: %v", err)
	}
	t.Setenv("TEST_FAILURE", "")
	for _, containers := range []string{"", "invalid", id + "\n" + strings.Repeat("b", 64)} {
		t.Setenv("TEST_CONTAINER_IDS", containers)
		if err := deliver(); err == nil {
			t.Fatalf("accepted containers %q", containers)
		}
	}
	if err := DeliverServiceToken(context.Background(), "unix:///managed", "", "gateway", "workspace", token); err == nil {
		t.Fatal("accepted a sandbox without a compute identity")
	}
}

type recordingRunner struct {
	events *[]string
	args   []string
	result openshell.Result
	err    error
}

func (r *recordingRunner) Run(_ context.Context, args ...string) (openshell.Result, error) {
	*r.events = append(*r.events, "config")
	r.args = args
	return r.result, r.err
}

func TestSetSecureNativeServicesOrdersTokenAndConfig(t *testing.T) {
	const token = "synthetic-service-token"
	ready := openshell.Result{Stdout: "NOCA_RUNTIME_CREDENTIAL_READY\n"}
	for _, tt := range []struct {
		name          string
		token         string
		skipDelivery  bool
		deliveryError error
		configError   error
		configStderr  string
		wantError     bool
		wantEvents    []string
	}{
		{name: "link", token: token, wantEvents: []string{"token:" + token, "config"}},
		{name: "unlink", wantEvents: []string{"config", "token:"}},
		{name: "missing delivery", token: token, skipDelivery: true, wantError: true},
		{
			name:          "delivery failed",
			token:         token,
			deliveryError: errors.New("no container"),
			wantError:     true,
			wantEvents:    []string{"token:" + token},
		},
		{
			name:         "link config failed",
			token:        token,
			configError:  errors.New("exit 1"),
			configStderr: "\x1b[2Kcredential_access_denied Linked OK\n",
			wantError:    true,
			wantEvents:   []string{"token:" + token, "config"},
		},
		{
			name:        "unlink config failed",
			configError: errors.New("exit 1"),
			wantError:   true,
			wantEvents:  []string{"config", "token:"},
		},
		{
			name:         "config output remains private",
			token:        token,
			configError:  errors.New("exit 1"),
			configStderr: "\x1b]0;title\aLinked OK",
			wantError:    true,
			wantEvents:   []string{"token:" + token, "config"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			deliver := func(_ context.Context, value string) error {
				events = append(events, "token:"+value)
				return tt.deliveryError
			}
			if tt.skipDelivery {
				deliver = nil
			}
			runner := &recordingRunner{events: &events, result: ready, err: tt.configError}
			runner.result.Stderr = tt.configStderr
			err := SetSecureNativeServices(t.Context(), runner, deliver, "sbx", "10.0.0.1", "Authorization", tt.token, ServiceTLSCAPath)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error: %t", err, tt.wantError)
			}
			if !slices.Equal(events, tt.wantEvents) {
				t.Fatalf("events = %v, want %v", events, tt.wantEvents)
			}
			if strings.Contains(strings.Join(runner.args, " "), token) {
				t.Fatal("token appeared in sandbox exec arguments")
			}
			assertCredentialConfigErrorRedacted(t, err)
		})
	}
}

func assertCredentialConfigErrorRedacted(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if message := err.Error(); strings.ContainsAny(message, "\x1b\a") || strings.Contains(message, "Linked OK") || strings.Contains(message, "credential_access_denied") {
		t.Fatalf("sandbox text reached the error: %q", err)
	}
}
