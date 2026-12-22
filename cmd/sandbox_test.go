// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/logview"
	"github.com/NVIDIA/NOCA/internal/managedgateway"
	"github.com/NVIDIA/NOCA/internal/openshell"
	"github.com/NVIDIA/NOCA/internal/sandbox"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
	"github.com/NVIDIA/NOCA/internal/vm"
)

func stubManagedGatewayManifest(t *testing.T) {
	t.Helper()
	original := loadGatewayManifest
	loadGatewayManifest = func() (managedgateway.Manifest, error) {
		return managedgateway.Manifest{Name: "noca-test", Endpoint: "https://127.0.0.1:8080", Ownership: managedgateway.OwnershipOwned, Lifecycle: managedgateway.LifecycleRunning}, nil
	}
	t.Cleanup(func() { loadGatewayManifest = original })
}

func TestSandboxLogCommandExecutesThroughCobra(t *testing.T) {
	oldRunner := sandboxLogRunner
	defer func() { sandboxLogRunner = oldRunner }()
	defer rootCmd.SetArgs(nil)

	var gotTarget string
	sandboxLogRunner = func(target string) error {
		gotTarget = target
		return nil
	}

	rootCmd.SetArgs([]string{"sandbox", "log", "abc123"})

	err := rootCmd.Execute()
	if err != nil {
		t.Fatalf("Execute() returned error: %v", err)
	}

	if gotTarget != "abc123" {
		t.Fatalf("runner target = %q, want %q", gotTarget, "abc123")
	}
}

func TestSandboxLogCommandTailModeExecutesThroughCobra(t *testing.T) {
	oldRunner := sandboxLogTailRunner
	t.Cleanup(func() {
		sandboxLogTailRunner = oldRunner
		_ = sandboxLogCmd.Flags().Set("tail", "0")
		sandboxLogCmd.Flags().Lookup("tail").Changed = false
		rootCmd.SetArgs(nil)
	})

	var gotTarget string
	var gotTail int
	sandboxLogTailRunner = func(_ io.Writer, target string, tail int) error {
		gotTarget = target
		gotTail = tail
		return nil
	}

	rootCmd.SetArgs([]string{"sandbox", "log", "abc123", "--tail", "80"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("Execute() returned error: %v", err)
	}
	if gotTarget != "abc123" || gotTail != 80 {
		t.Fatalf("tail runner called with target=%q tail=%d, want abc123/80", gotTarget, gotTail)
	}
}

func TestSandboxLogCommandRejectsNonPositiveTail(t *testing.T) {
	t.Cleanup(func() {
		_ = sandboxLogCmd.Flags().Set("tail", "0")
		sandboxLogCmd.Flags().Lookup("tail").Changed = false
	})
	if err := sandboxLogCmd.Flags().Set("tail", "0"); err != nil {
		t.Fatal(err)
	}
	sandboxLogCmd.Flags().Lookup("tail").Changed = true

	err := sandboxLogCmd.RunE(sandboxLogCmd, []string{"abc123"})
	if err == nil || !strings.Contains(err.Error(), "positive integer") {
		t.Fatalf("RunE() error = %v, want positive integer validation", err)
	}
}

func TestTailLogLinesReturnsMostRecentLines(t *testing.T) {
	got := tailLogLines([]string{"one", "two", "three", "four"}, 2)
	if strings.Join(got, ",") != "three,four" {
		t.Fatalf("tailLogLines() = %#v, want last two lines", got)
	}
}

func TestSandboxLogCommandDelegatesToRunner(t *testing.T) {
	oldRunner := sandboxLogRunner
	defer func() { sandboxLogRunner = oldRunner }()

	var gotTarget string
	sandboxLogRunner = func(target string) error {
		gotTarget = target
		return nil
	}

	err := sandboxLogCmd.RunE(sandboxLogCmd, []string{"abc123"})
	if err != nil {
		t.Fatalf("RunE() returned error: %v", err)
	}

	if gotTarget != "abc123" {
		t.Fatalf("runner target = %q, want %q", gotTarget, "abc123")
	}
}

func TestSandboxLogCommandReturnsRunnerError(t *testing.T) {
	oldRunner := sandboxLogRunner
	defer func() { sandboxLogRunner = oldRunner }()

	wantErr := errors.New("boom")
	sandboxLogRunner = func(target string) error {
		return wantErr
	}

	err := sandboxLogCmd.RunE(sandboxLogCmd, []string{"abc123"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("RunE() error = %v, want %v", err, wantErr)
	}
}

func TestRunSandboxLogViewerUsesManagedManifestScopeForEveryLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	if err := sandbox.NewStore(config.SandboxesPath()).UpsertSandbox(sandbox.Record{ID: "logs", Mode: "managed", Workspace: "other"}); err != nil {
		t.Fatal(err)
	}
	originalResolve, originalManaged, originalSimulated := resolveGatewayRuntime, managedSandboxLogViewer, simulatedSandboxLogViewer
	t.Cleanup(func() {
		resolveGatewayRuntime, managedSandboxLogViewer, simulatedSandboxLogViewer = originalResolve, originalManaged, originalSimulated
	})
	fake := &fakeGatewayRuntime{}
	resolveGatewayRuntime = func(io.Writer) (gatewayCommandRunner, error) { return fake, nil }
	managedSandboxLogViewer = func(target string, runtime logview.ManagedCommandRunner) error {
		if target != "logs" {
			t.Fatalf("target = %q", target)
		}
		if _, err := runtime.Run(t.Context(), "sandbox", "exec", "-n", target); err != nil {
			return err
		}
		_, err := runtime.Run(t.Context(), "sandbox", "exec", "-n", target)
		return err
	}
	simulatedSandboxLogViewer = func(string) error {
		t.Fatal("managed sandbox fell back to simulated logs")
		return nil
	}

	if err := runSandboxLogViewer("logs"); err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{"--gateway", "noca-test", "--gateway-endpoint", "https://127.0.0.1:8080", "--workspace", "other"}
	if len(fake.argsHistory) != 2 {
		t.Fatalf("calls = %#v", fake.argsHistory)
	}
	for _, args := range fake.argsHistory {
		if len(args) < len(wantPrefix) || strings.Join(args[:len(wantPrefix)], "\x00") != strings.Join(wantPrefix, "\x00") {
			t.Fatalf("unscoped log call = %#v", args)
		}
	}
	record, err := sandbox.NewStore(config.SandboxesPath()).GetSandbox("logs")
	if err != nil {
		t.Fatal(err)
	}
	if record.GatewayName != "" || record.GatewayEndpoint != "" {
		t.Fatalf("legacy record was rewritten: %#v", record)
	}
}

func TestRunSandboxLogViewerRejectsManagedBindingDrift(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	if err := sandbox.NewStore(config.SandboxesPath()).UpsertSandbox(sandbox.Record{ID: "logs", Mode: "managed", GatewayName: "external", GatewayEndpoint: "https://external"}); err != nil {
		t.Fatal(err)
	}
	originalResolve, originalManaged, originalSimulated := resolveGatewayRuntime, managedSandboxLogViewer, simulatedSandboxLogViewer
	t.Cleanup(func() {
		resolveGatewayRuntime, managedSandboxLogViewer, simulatedSandboxLogViewer = originalResolve, originalManaged, originalSimulated
	})
	resolveGatewayRuntime = func(io.Writer) (gatewayCommandRunner, error) {
		t.Fatal("binding drift must fail before runtime resolution")
		return nil, nil
	}
	managedSandboxLogViewer = func(string, logview.ManagedCommandRunner) error {
		t.Fatal("managed viewer started despite binding drift")
		return nil
	}
	simulatedSandboxLogViewer = func(string) error {
		t.Fatal("managed viewer fell back to simulated logs")
		return nil
	}
	if err := runSandboxLogViewer("logs"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("error = %v", err)
	}
}

func TestSandboxHelpDoesNotListTaskSubcommand(t *testing.T) {
	var stdout bytes.Buffer
	sandboxCmd.SetOut(&stdout)
	sandboxCmd.SetErr(&stdout)

	if err := sandboxCmd.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	output := stdout.String()
	if strings.Contains(output, "\n  task") {
		t.Fatalf("help = %q", output)
	}
}

func TestSandboxMCPSyncCommandIsNestedAndValidatesArguments(t *testing.T) {
	if got := sandboxMCPCmd.Parent(); got != sandboxCmd {
		t.Fatalf("sandbox mcp parent = %v, want sandbox command", got)
	}
	if got := sandboxMCPCmd.Short; got != "Manage local MCP access for sandboxes" {
		t.Fatalf("sandbox mcp short help = %q", got)
	}
	if got := sandboxMCPSyncCmd.Parent(); got != sandboxMCPCmd {
		t.Fatalf("sandbox mcp sync parent = %v, want sandbox mcp command", got)
	}
	if got := sandboxMCPSyncCmd.Use; got != "sync <target>" {
		t.Fatalf("sandbox mcp sync use = %q", got)
	}
	if err := sandboxMCPSyncCmd.Args(sandboxMCPSyncCmd, nil); err == nil {
		t.Fatal("sandbox mcp sync accepted no target")
	}
	if err := sandboxMCPSyncCmd.Args(sandboxMCPSyncCmd, []string{"sbx_one", "sbx_two"}); err == nil {
		t.Fatal("sandbox mcp sync accepted multiple targets")
	}
	if err := sandboxMCPSyncCmd.Args(sandboxMCPSyncCmd, []string{"sbx_one"}); err != nil {
		t.Fatalf("sandbox mcp sync rejected one target: %v", err)
	}
}

func TestSandboxMCPSyncCallsTargetAndPrintsSuccess(t *testing.T) {
	oldRestart := restartSyncedRelay
	t.Cleanup(func() { restartSyncedRelay = oldRestart })
	var restarted string
	restartSyncedRelay = func(_ context.Context, target string) error { restarted = target; return nil }
	oldFactory := newSandboxLocalMCPSyncer
	t.Cleanup(func() { newSandboxLocalMCPSyncer = oldFactory })
	fake := &fakeSandboxLocalMCPSyncer{}
	newSandboxLocalMCPSyncer = func(io.Writer) (sandboxLocalMCPSyncer, error) {
		return fake, nil
	}

	var stdout bytes.Buffer
	cmd := *sandboxMCPSyncCmd
	cmd.SetOut(&stdout)

	if err := cmd.RunE(&cmd, []string{"sbx_sync"}); err != nil {
		t.Fatalf("RunE() error = %v", err)
	}
	if fake.target != "sbx_sync" {
		t.Fatalf("SyncLocalMCP() target = %q, want sbx_sync", fake.target)
	}
	if restarted != "sbx_sync" {
		t.Fatalf("restarted %q, want only sbx_sync", restarted)
	}
	if got, want := stdout.String(), "local MCP policy and discovery synchronized for sbx_sync\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestSandboxMCPSyncReturnsFactoryError(t *testing.T) {
	oldFactory := newSandboxLocalMCPSyncer
	t.Cleanup(func() { newSandboxLocalMCPSyncer = oldFactory })
	wantErr := errors.New("factory failed")
	newSandboxLocalMCPSyncer = func(io.Writer) (sandboxLocalMCPSyncer, error) {
		return nil, wantErr
	}

	err := sandboxMCPSyncCmd.RunE(sandboxMCPSyncCmd, []string{"sbx_sync"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("RunE() error = %v, want %v", err, wantErr)
	}
}

func TestSandboxMCPSyncReturnsSyncErrorWithoutSuccessOutput(t *testing.T) {
	oldRestart := restartSyncedRelay
	t.Cleanup(func() { restartSyncedRelay = oldRestart })
	restartSyncedRelay = func(context.Context, string) error {
		t.Fatal("failed sync restarted relay")
		return nil
	}
	oldFactory := newSandboxLocalMCPSyncer
	t.Cleanup(func() { newSandboxLocalMCPSyncer = oldFactory })
	wantErr := errors.New("sync failed")
	newSandboxLocalMCPSyncer = func(io.Writer) (sandboxLocalMCPSyncer, error) {
		return &fakeSandboxLocalMCPSyncer{err: wantErr}, nil
	}

	var stdout bytes.Buffer
	cmd := *sandboxMCPSyncCmd
	cmd.SetOut(&stdout)

	err := cmd.RunE(&cmd, []string{"sbx_sync"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("RunE() error = %v, want %v", err, wantErr)
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q, want no success output", got)
	}
}

func TestSandboxMCPSyncReportsRestartFailure(t *testing.T) {
	oldFactory, oldRestart := newSandboxLocalMCPSyncer, restartSyncedRelay
	t.Cleanup(func() { newSandboxLocalMCPSyncer, restartSyncedRelay = oldFactory, oldRestart })
	fake := &fakeSandboxLocalMCPSyncer{}
	newSandboxLocalMCPSyncer = func(io.Writer) (sandboxLocalMCPSyncer, error) { return fake, nil }
	want := errors.New("service restart failed")
	restartSyncedRelay = func(_ context.Context, target string) error {
		if fake.target != target {
			t.Fatal("restart ran before target sync")
		}
		return want
	}
	var output bytes.Buffer
	command := *sandboxMCPSyncCmd
	command.SetOut(&output)
	if err := command.RunE(&command, []string{"one"}); !errors.Is(err, want) {
		t.Fatalf("lost restart error: %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("reported success on restart failure: %s", output.String())
	}
}

func TestSandboxToolsRunsNOCAAgentCatalogForFullSandbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubManagedGatewayManifest(t)
	registryPath := config.MCPServersRegistryPath()
	if err := os.MkdirAll(filepath.Dir(registryPath), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(registryPath, []byte("servers:\n  documents:\n    url: http://host.openshell.internal:8091/mcp\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := sandbox.NewStore(config.SandboxesPath()).UpsertSandbox(sandbox.Record{ID: "sbx_full", AgentRuntime: sandboxpkg.RuntimeCodex}); err != nil {
		t.Fatalf("UpsertSandbox() error = %v", err)
	}

	oldResolver := resolveGatewayRuntime
	defer func() { resolveGatewayRuntime = oldResolver }()
	runtime := &fakeGatewayRuntime{currentAgent: true, result: openshell.Result{Stdout: `{"version":1,"tools":[{"name":"computer.screenshot","service":"computer","method":"GET","path":"/screenshot/","available":true,"description":"Capture current desktop state"},{"name":"agent.computer_control","service":"agent","method":"tool_call","path":"computer_control","available":true,"description":"FULL AGENT PROMPT"}]}`}}
	resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
		return runtime, nil
	}

	var stdout bytes.Buffer
	if err := runSandboxTools(t.Context(), &stdout, "sbx_full"); err != nil {
		t.Fatalf("runSandboxTools() error = %v", err)
	}

	wantArgs := []string{"--gateway", "noca-test", "--gateway-endpoint", "https://127.0.0.1:8080", "--workspace", "default", "sandbox", "exec", "-n", "sbx_full", "--no-tty", "--timeout", "60", "--", "sh", "-c", "set -eu; if [ -f /app/runtime.env ]; then set -a; . /app/runtime.env; set +a; fi; exec \"$@\"", "noca-native", "python3", "/app/run_with_harness.py", "--config", "/app/config/config.toml", "--state-dir", "/app/.noca_runs", "tools"}
	if strings.Join(runtime.args, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("last args = %#v, want %#v", runtime.args, wantArgs)
	}
	wantHistory := [][]string{wantArgs}
	if len(runtime.argsHistory) != len(wantHistory) {
		t.Fatalf("args history = %#v, want %#v", runtime.argsHistory, wantHistory)
	}
	for i := range wantHistory {
		if strings.Join(runtime.argsHistory[i], "\x00") != strings.Join(wantHistory[i], "\x00") {
			t.Fatalf("argsHistory[%d] = %#v, want %#v", i, runtime.argsHistory[i], wantHistory[i])
		}
	}
	output := stdout.String()
	for _, want := range []string{"NAME", "SERVICE", "METHOD", "PATH", "computer.screenshot", "/screenshot/", "Capture current desktop state", "agent.computer_control", "tool_call"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "FULL AGENT PROMPT") {
		t.Fatalf("output includes agent prompt:\n%s", output)
	}
}

func TestSandboxToolsRunsNOCAAgentCatalogForLiteSandbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stubManagedGatewayManifest(t)
	if err := sandbox.NewStore(config.SandboxesPath()).UpsertSandbox(sandbox.Record{ID: "sbx_lite", Lite: true, AgentRuntime: sandboxpkg.RuntimeNative}); err != nil {
		t.Fatalf("UpsertSandbox() error = %v", err)
	}

	oldResolver := resolveGatewayRuntime
	defer func() { resolveGatewayRuntime = oldResolver }()
	runtime := &fakeGatewayRuntime{currentAgent: true, result: openshell.Result{Stdout: `{"version":1,"tools":[]}`}}
	resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
		return runtime, nil
	}

	if err := runSandboxTools(t.Context(), io.Discard, "sbx_lite"); err != nil {
		t.Fatalf("runSandboxTools() error = %v", err)
	}

	wantArgs := []string{"--gateway", "noca-test", "--gateway-endpoint", "https://127.0.0.1:8080", "--workspace", "default", "sandbox", "exec", "-n", "sbx_lite", "--no-tty", "--timeout", "30", "--", "sh", "-c", "set -eu; if [ -f /app/runtime.env ]; then set -a; . /app/runtime.env; set +a; fi; exec \"$@\"", "noca-native", "python3", "-m", "noca_agent", "--config", "/app/config/config.toml", "--mcp-registry", "/sandbox/.noca/mcp/servers.yaml", "--state-dir", "/app/.noca_runs", "lite-tools"}
	if strings.Join(runtime.args, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("args = %#v, want %#v", runtime.args, wantArgs)
	}
}

func TestSandboxCreateRejectsByovmInManagedPhase(t *testing.T) {
	err := runSandboxCreate(t.Context(), &bytes.Buffer{}, io.Discard, sandboxCreateFlags{byovm: "user@host"})
	if err == nil || !strings.Contains(err.Error(), "--byovm") {
		t.Fatalf("error = %v, want byovm validation", err)
	}
}

func TestSandboxCreateUsesLifecycleManager(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldLinkerFactory := newSandboxLinker
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_123",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{}, nil
	}
	postCreateSandboxVMLink = maybePromptSandboxVMLink

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{name: "lucid-forge"}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if fake.createOpts.Name != "lucid-forge" {
		t.Fatalf("CreateManaged Name = %q, want lucid-forge", fake.createOpts.Name)
	}

	if !strings.Contains(stdout.String(), "created sandbox sbx_123") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "sandbox connect") {
		t.Fatalf("stdout = %q, expected create to exit without connecting", stdout.String())
	}
}

func TestSandboxCreateCommandExposesNameFlag(t *testing.T) {
	flag := sandboxCreateCmd.Flags().Lookup("name")
	if flag == nil {
		t.Fatal("sandbox create --name flag is not registered")
	}
	if flag.DefValue != "" {
		t.Fatalf("sandbox create --name default = %q, want empty", flag.DefValue)
	}
}

func TestSandboxCreateSerializesWithGatewayDestroyMutation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	t.Cleanup(func() {
		newSandboxLifecycleManager = oldFactory
		postCreateSandboxVMLink = oldPostCreateLink
	})

	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})
	fake := &fakeLifecycleManager{createFn: func(context.Context, sandbox.CreateOptions) (sandbox.View, error) {
		close(createEntered)
		<-releaseCreate
		return sandbox.View{Record: sandbox.Record{ID: "created-before-destroy", OpenShellVersion: openshell.Version, SandboxPackage: "package"}}, nil
	}}
	newSandboxLifecycleManager = func(io.Writer) (sandboxLifecycleManager, error) { return fake, nil }
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	createDone := make(chan error, 1)
	go func() {
		createDone <- runSandboxCreate(context.Background(), io.Discard, io.Discard, sandboxCreateFlags{})
	}()
	<-createEntered

	destroyEntered := make(chan struct{})
	destroyDone := make(chan error, 1)
	go func() {
		destroyDone <- withGatewayMutation(context.Background(), func() error {
			close(destroyEntered)
			return nil
		})
	}()
	select {
	case <-destroyEntered:
		t.Fatal("gateway destroy mutation entered while sandbox creation was still committing")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseCreate)
	if err := <-createDone; err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	select {
	case <-destroyEntered:
	case <-time.After(time.Second):
		t.Fatal("gateway destroy mutation did not resume after sandbox creation committed")
	}
	if err := <-destroyDone; err != nil {
		t.Fatalf("destroy mutation error = %v", err)
	}
}

func TestSandboxCreateJSONKeepsOperationalOutputOnStderr(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldOutput := output
	oldPostCreateLink := postCreateSandboxVMLink
	t.Cleanup(func() {
		newSandboxLifecycleManager = oldFactory
		output = oldOutput
		postCreateSandboxVMLink = oldPostCreateLink
	})

	output = "json"
	newSandboxLifecycleManager = func(operationalOutput io.Writer) (sandboxLifecycleManager, error) {
		_, _ = io.WriteString(operationalOutput, "progress and OpenShell build output\n")
		return &fakeLifecycleManager{
			createView: sandbox.View{Record: sandbox.Record{
				ID:                       "sbx_json",
				ImageVerificationSkipped: true,
				State:                    "created",
				OpenShellVersion:         "v0.0.106",
				SandboxPackage:           "noca-ubuntu-24.04",
			}},
		}, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error {
		return errors.New("JSON create should not prompt for VM linking")
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, &stderr, sandboxCreateFlags{}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}

	var payload struct {
		Sandbox struct {
			ID                       string `json:"id"`
			ImageVerificationSkipped bool   `json:"image_verification_skipped"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\nstdout=%q", err, stdout.String())
	}
	if payload.Sandbox.ID != "sbx_json" {
		t.Fatalf("sandbox id = %q, want sbx_json", payload.Sandbox.ID)
	}
	if !payload.Sandbox.ImageVerificationSkipped {
		t.Fatal("JSON output omitted skipped image verification")
	}
	if got := stderr.String(); !strings.Contains(got, "progress and OpenShell build output") {
		t.Fatalf("stderr = %q, want operational output", got)
	}
}

func TestSandboxCoreDisplaysNOCAVersion(t *testing.T) {
	var stdout bytes.Buffer
	view := sandbox.View{Record: sandbox.Record{NOCAVersion: "1.2.3"}}
	if err := renderSandboxCore(&stdout, view); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "noca_version: 1.2.3\n") {
		t.Fatalf("missing NOCA version in sandbox details: %s", stdout.String())
	}
}

func TestSandboxStatusAndInfoHonorJSONOutput(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldOutput := output
	oldStatusOut := sandboxStatusCmd.OutOrStdout()
	oldInfoOut := sandboxInfoCmd.OutOrStdout()
	t.Cleanup(func() {
		newSandboxLifecycleManager = oldFactory
		output = oldOutput
		sandboxStatusCmd.SetOut(oldStatusOut)
		sandboxInfoCmd.SetOut(oldInfoOut)
	})

	output = "json"
	view := sandbox.View{Record: sandbox.Record{
		ID:                "sbx-json",
		State:             "ready",
		Lite:              true,
		OpenShellObjectID: "obj-json",
		Workspace:         "default",
		GatewayName:       "noca-test",
		GatewayEndpoint:   "https://127.0.0.1:8080",
		OpenShellVersion:  "v0.0.106",
		SandboxPackage:    "noca-ubuntu-24.04",
	}}
	newSandboxLifecycleManager = func(io.Writer) (sandboxLifecycleManager, error) {
		return &fakeLifecycleManager{statusView: view, infoView: view}, nil
	}

	for name, command := range map[string]*cobra.Command{"status": sandboxStatusCmd, "info": sandboxInfoCmd} {
		var stdout bytes.Buffer
		command.SetOut(&stdout)
		if err := command.RunE(command, []string{"sbx-json"}); err != nil {
			t.Fatalf("%s RunE() error = %v", name, err)
		}
		var payload struct {
			Sandbox struct {
				ID        string `json:"id"`
				ObjectID  string `json:"openshell_object_id"`
				Workspace string `json:"workspace"`
				Gateway   string `json:"gateway"`
				Interface string `json:"interface"`
			} `json:"sandbox"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("%s stdout is not JSON: %v; stdout=%q", name, err, stdout.String())
		}
		if payload.Sandbox.ID != "sbx-json" || payload.Sandbox.ObjectID != "obj-json" || payload.Sandbox.Workspace != "default" || payload.Sandbox.Gateway != "noca-test" {
			t.Fatalf("%s payload = %#v", name, payload.Sandbox)
		}
		if payload.Sandbox.Interface != "lite" {
			t.Fatalf("%s interface = %q, want lite", name, payload.Sandbox.Interface)
		}
	}
}

func TestRenderSandboxStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		parserEnabled bool
		want          string
	}{
		"parser disabled": {
			want: "Sandbox:    pepp-falc-9c9dcbf2\nState:      ready\nInterface:  regular\nParser:     disabled\n",
		},
		"parser enabled": {
			parserEnabled: true,
			want:          "Sandbox:    pepp-falc-9c9dcbf2\nState:      ready\nInterface:  regular\nParser:     enabled\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout bytes.Buffer
			view := sandbox.View{Record: sandbox.Record{
				ID:            "pepp-falc-9c9dcbf2",
				State:         "ready",
				ParserEnabled: tc.parserEnabled,
			}}

			if err := renderSandboxStatus(&stdout, view); err != nil {
				t.Fatalf("renderSandboxStatus() error = %v", err)
			}
			if got := stdout.String(); got != tc.want {
				t.Fatalf("renderSandboxStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenderSandboxViewShowsInterfaceWithoutInternalMode(t *testing.T) {
	var stdout bytes.Buffer
	view := sandbox.View{Record: sandbox.Record{
		ID:    "sbx-lite",
		Mode:  "managed",
		State: "ready",
		Lite:  true,
	}}

	if err := renderSandboxView(&stdout, view); err != nil {
		t.Fatalf("renderSandboxView() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "interface: lite\n") {
		t.Fatalf("renderSandboxView() = %q, want lite interface", output)
	}
	if strings.Contains(output, "mode: managed") {
		t.Fatalf("renderSandboxView() = %q, must not expose internal managed mode", output)
	}
}

func TestSandboxCreatePassesParserFlagToLifecycleManager(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_parser",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
			ParserEnabled:    true,
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{parser: true}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if !fake.createOpts.Parser {
		t.Fatalf("CreateManaged Parser option = false, want true")
	}
}

func TestSandboxCreatePassesCodexFlagToLifecycleManager(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_codex",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{codex: true}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if !fake.createOpts.Codex {
		t.Fatalf("CreateManaged Codex option = false, want true")
	}
}

func TestSandboxCreatePassesBaseTagToLifecycleManager(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_base_tag",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{baseTag: "v0.0.1"}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if fake.createOpts.BaseTag != "v0.0.1" {
		t.Fatalf("CreateManaged BaseTag = %q, want v0.0.1", fake.createOpts.BaseTag)
	}
}

func TestSandboxCreatePassesPullPolicyToLifecycleManager(t *testing.T) {
	t.Setenv("AWS_ENV", "")
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_pull_policy",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	if err := runSandboxCreate(t.Context(), io.Discard, io.Discard, sandboxCreateFlags{pullPolicy: " ALWAYS "}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if fake.createOpts.PullPolicy != sandboxpkg.PullPolicyAlways {
		t.Fatalf("CreateManaged PullPolicy = %q, want always", fake.createOpts.PullPolicy)
	}
}

func TestSandboxCreateSkipVerificationFlagReachesLifecycleManager(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_ENV", "")
	oldFactory, oldPostCreateLink := newSandboxLifecycleManager, postCreateSandboxVMLink
	t.Cleanup(func() {
		newSandboxLifecycleManager, postCreateSandboxVMLink = oldFactory, oldPostCreateLink
	})
	fake := &fakeLifecycleManager{createView: sandbox.View{Record: sandbox.Record{ID: "local-agent"}}}
	newSandboxLifecycleManager = func(io.Writer) (sandboxLifecycleManager, error) { return fake, nil }
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }
	command := &cobra.Command{Use: "create", RunE: sandboxCreateCmd.RunE}
	command.Flags().AddFlagSet(sandboxCreateCmd.Flags())
	for _, name := range []string{"agent-image", "pull-policy", "skip-image-verification"} {
		flag := command.Flags().Lookup(name)
		previous, changed := flag.Value.String(), flag.Changed
		t.Cleanup(func() { _ = flag.Value.Set(previous); flag.Changed = changed })
	}
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--agent-image", "noca-agent:relay-fix", "--pull-policy", "never", "--skip-image-verification"})
	if err := command.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !fake.createOpts.SkipImageVerification || fake.createOpts.AgentImage != "noca-agent:relay-fix" || fake.createOpts.PullPolicy != sandboxpkg.PullPolicyNever {
		t.Fatalf("local image options: %+v", fake.createOpts)
	}
	if flag := sandboxCreateCmd.Flags().Lookup("skip-image-verification"); flag.DefValue != "false" {
		t.Fatalf("verification skip is enabled by default: %s", flag.DefValue)
	}
}

func TestSandboxCreateRejectsInvalidPullPolicyBeforeCreatingManager(t *testing.T) {
	t.Setenv("AWS_ENV", "")
	oldFactory := newSandboxLifecycleManager
	defer func() { newSandboxLifecycleManager = oldFactory }()
	newSandboxLifecycleManager = func(io.Writer) (sandboxLifecycleManager, error) {
		return nil, errors.New("lifecycle manager should not be created")
	}

	err := runSandboxCreate(t.Context(), io.Discard, io.Discard, sandboxCreateFlags{pullPolicy: "sometimes"})
	if err == nil || !strings.Contains(err.Error(), "always, missing, or never") {
		t.Fatalf("runSandboxCreate() error = %v, want pull-policy validation", err)
	}
}

func TestSandboxCreateEnablesAWSModeOnlyWhenAWSEnvIsOne(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createView: sandbox.View{Record: sandbox.Record{
			ID:               "sbx_aws",
			OpenShellVersion: "v0.0.25",
			SandboxPackage:   "noca-ubuntu-24.04",
		}},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	postCreateSandboxVMLink = func(context.Context, io.Writer, string) error { return nil }

	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "1", want: true},
		{value: "0", want: false},
		{value: "", want: false},
		{value: "true", want: false},
	} {
		t.Run("AWS_ENV="+test.value, func(t *testing.T) {
			t.Setenv("AWS_ENV", test.value)
			if err := runSandboxCreate(t.Context(), io.Discard, io.Discard, sandboxCreateFlags{}); err != nil {
				t.Fatalf("runSandboxCreate() error = %v", err)
			}
			if fake.createOpts.AWS != test.want {
				t.Fatalf("CreateManaged AWS option = %t, want %t", fake.createOpts.AWS, test.want)
			}
		})
	}
}

func TestSandboxCreateRejectsBaseTagWithCodex(t *testing.T) {
	err := runSandboxCreate(t.Context(), &bytes.Buffer{}, io.Discard, sandboxCreateFlags{codex: true, baseTag: "v0.0.1"})
	if err == nil || !strings.Contains(err.Error(), "--base-tag cannot be used with --codex") {
		t.Fatalf("error = %v, want base-tag/codex validation", err)
	}
}

func TestSandboxCreateRequiresCodexForPublishedImage(t *testing.T) {
	for _, flags := range []sandboxCreateFlags{
		{agentImage: sandboxpkg.CodexSandboxBaseImage},
		{baseTag: sandboxpkg.CodexSandboxImageTag},
		{agentImage: sandboxpkg.CodexSandboxImageRepo, baseTag: sandboxpkg.CodexSandboxImageTag},
		{agentImage: "mirror.example/agent:" + sandboxpkg.CodexSandboxImageTag},
		{agentImage: sandboxpkg.CodexSandboxBaseImage + "@sha256:abc"},
		{baseTag: sandboxpkg.CodexSandboxImageTag, lite: true},
		{agentImage: sandboxpkg.CodexSandboxBaseImage, parser: true},
	} {
		err := runSandboxCreate(t.Context(), &bytes.Buffer{}, io.Discard, flags)
		if err == nil || !strings.Contains(err.Error(), "requires --codex") {
			t.Fatalf("flags=%+v: expected explicit Codex selection, got %v", flags, err)
		}
	}
	for _, flags := range []sandboxCreateFlags{
		{codex: true},
		{codex: true, agentImage: sandboxpkg.CodexSandboxBaseImage},
		{codex: true, agentImage: "noca-codex:local"},
		{agentImage: sandboxpkg.DefaultSandboxBaseImage},
		{baseTag: "v0.1.0"},
	} {
		if err := validateSandboxCreateFlags(flags); err != nil {
			t.Fatalf("flags=%+v: %v", flags, err)
		}
	}
}

func TestSandboxCreateRejectsLiteWithCodex(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	defer func() { newSandboxLifecycleManager = oldFactory }()

	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return nil, errors.New("lifecycle manager should not be created")
	}

	err := runSandboxCreate(t.Context(), &bytes.Buffer{}, io.Discard, sandboxCreateFlags{codex: true, lite: true})
	if err == nil || !strings.Contains(err.Error(), "--lite cannot be used with --codex") {
		t.Fatalf("error = %v, want lite/codex validation", err)
	}
}

func TestParserEditFlagRejectsConflictingParserFlags(t *testing.T) {
	cmd := sandboxEditCmd
	if err := cmd.Flags().Set("parser", "true"); err != nil {
		t.Fatalf("set parser flag: %v", err)
	}
	if err := cmd.Flags().Set("no-parser", "true"); err != nil {
		t.Fatalf("set no-parser flag: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Flags().Set("parser", "false")
		_ = cmd.Flags().Set("no-parser", "false")
		cmd.Flags().Lookup("parser").Changed = false
		cmd.Flags().Lookup("no-parser").Changed = false
	})

	_, _, err := parserEditFlag(cmd)
	if err == nil || !strings.Contains(err.Error(), "use only one of --parser or --no-parser") {
		t.Fatalf("parserEditFlag() error = %v", err)
	}
}

func TestSandboxDestroyUsesLifecycleManager(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	defer func() { newSandboxLifecycleManager = oldFactory }()

	fake := &fakeLifecycleManager{}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}

	var stdout bytes.Buffer
	sandboxDestroyCmd.SetOut(&stdout)
	err := sandboxDestroyCmd.RunE(sandboxDestroyCmd, []string{"sbx_123"})
	if err != nil {
		t.Fatalf("RunE() error = %v", err)
	}

	if fake.destroyID != "sbx_123" {
		t.Fatalf("destroyID = %q", fake.destroyID)
	}
}

func TestSandboxListShowsLinkedVMColumn(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	defer func() { newSandboxLifecycleManager = oldFactory }()

	fake := &fakeLifecycleManager{
		listViews: []sandbox.View{
			{Record: sandbox.Record{ID: "sbx_1", State: "ready", LinkedVM: "vm-alpha", ParserEnabled: true, OpenShellVersion: "v0.0.25", SandboxPackage: "noca-ubuntu-24.04", SandboxBaseImage: "ghcr.io/nvidia/noca:v0.0.1"}},
			{Record: sandbox.Record{ID: "sbx_2", State: "running", Lite: true, OpenShellVersion: "v0.0.26", AgentRuntime: "codex", SandboxPackage: "noca-ubuntu-24.04"}},
		},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}

	var stdout bytes.Buffer
	oldOut := sandboxListCmd.OutOrStdout()
	t.Cleanup(func() { sandboxListCmd.SetOut(oldOut) })
	sandboxListCmd.SetOut(&stdout)

	if err := sandboxListCmd.RunE(sandboxListCmd, nil); err != nil {
		t.Fatalf("RunE() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "LINKED_VM") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "INTERFACE") || !strings.Contains(output, "regular") || !strings.Contains(output, "lite") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "AGENT") || !strings.Contains(output, "noca") || !strings.Contains(output, "codex") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "PARSER") || !strings.Contains(output, "true") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "sbx_1") || !strings.Contains(output, "vm-alpha") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "BASE_IMAGE") || !strings.Contains(output, "v0.0.1") || !strings.Contains(output, sandboxpkg.CodexSandboxImageTag) {
		t.Fatalf("stdout = %q", output)
	}
	if strings.Contains(output, "ghcr.io/nvidia/noca:v0.0.1") {
		t.Fatalf("stdout = %q, want BASE_IMAGE tag only", output)
	}
}

type fakeLifecycleManager struct {
	createView sandbox.View
	createErr  error
	createFn   func(context.Context, sandbox.CreateOptions) (sandbox.View, error)
	createOpts sandbox.CreateOptions
	destroyID  string
	listViews  []sandbox.View
	statusView sandbox.View
	infoView   sandbox.View
}

type fakeSandboxLocalMCPSyncer struct {
	target string
	err    error
}

func (f *fakeSandboxLocalMCPSyncer) SyncLocalMCP(_ context.Context, target string) error {
	f.target = target
	return f.err
}

func (f *fakeLifecycleManager) CreateManaged(ctx context.Context, opts sandbox.CreateOptions) (sandbox.View, error) {
	f.createOpts = opts
	if f.createFn != nil {
		return f.createFn(ctx, opts)
	}
	return f.createView, f.createErr
}

func (f *fakeLifecycleManager) Destroy(_ context.Context, id string) error {
	f.destroyID = id
	return nil
}

func (f *fakeLifecycleManager) List(context.Context) ([]sandbox.View, error) {
	return f.listViews, nil
}

func (f *fakeLifecycleManager) Status(context.Context, string) (sandbox.View, error) {
	return f.statusView, nil
}

func (f *fakeLifecycleManager) Info(context.Context, string) (sandbox.View, error) {
	return f.infoView, nil
}

type fakeGatewayRuntime struct {
	currentAgent bool
	args         []string
	argsHistory  [][]string
	runFn        func([]string) (openshell.Result, error)
	result       openshell.Result
	results      []openshell.Result
	err          error
	errs         []error
}

func (f *fakeGatewayRuntime) Run(_ context.Context, args ...string) (result openshell.Result, err error) {
	// Array fixtures describe inventory items. Render the pinned CLI envelope
	// only for sandbox list; gateway registration list still returns an array.
	defer func() {
		var payload map[string]json.RawMessage
		if f.currentAgent && json.Unmarshal([]byte(result.Stdout), &payload) == nil && payload != nil && payload["ok"] == nil {
			result.Stdout = `{"ok":true,"data":` + result.Stdout + `}`
		}
		if strings.Contains(strings.Join(args, " "), "sandbox list") && strings.HasPrefix(strings.TrimSpace(result.Stdout), "[") {
			result.Stdout = `{"sandboxes":` + result.Stdout + `,"next_page_token":""}`
		}
	}()

	f.args = append([]string(nil), args...)
	f.argsHistory = append(f.argsHistory, append([]string(nil), args...))
	if f.currentAgent && strings.HasSuffix(strings.Join(args, " "), "noca_agent --help") {
		return openshell.Result{Stdout: "--mcp-registry PATH"}, nil
	}
	if f.runFn != nil {
		return f.runFn(f.args)
	}
	err = f.err
	if len(f.errs) > 0 {
		err = f.errs[0]
		f.errs = f.errs[1:]
	}
	if len(f.results) > 0 {
		result := f.results[0]
		f.results = f.results[1:]
		return result, err
	}
	if f.result != (openshell.Result{}) {
		return f.result, err
	}
	return openshell.Result{Stdout: "ok\n"}, err
}

func (f *fakeGatewayRuntime) RunWithEnv(ctx context.Context, _ map[string]string, args ...string) (openshell.Result, error) {
	return f.Run(ctx, args...)
}

func (f *fakeGatewayRuntime) EnsureBinary(context.Context) (string, error) {
	return "/tmp/openshell", nil
}

func (f *fakeGatewayRuntime) EnsureGatewayBinary(context.Context) (string, error) {
	return "/tmp/openshell-gateway", nil
}

func (f *fakeGatewayRuntime) EnsureSandboxBinary(context.Context, string) (string, error) {
	return "/tmp/openshell-sandbox", nil
}

func (f *fakeGatewayRuntime) CurrentCompatibility() openshell.Compatibility {
	return openshell.Compatibility{OpenShellVersion: openshell.Version}
}

type fakeSandboxLinker struct {
	linkResult    sandbox.LinkResult
	linkErr       error
	unlinkResult  sandbox.UnlinkResult
	unlinkErr     error
	suggestion    sandbox.Suggestion
	suggestErr    error
	ensureRecord  sandbox.Record
	ensureErr     error
	gotLink       []string
	gotUnlink     string
	gotEnsureTask string
}

func (f *fakeSandboxLinker) Link(_ context.Context, sandboxID, vmID string) (sandbox.LinkResult, error) {
	f.gotLink = []string{sandboxID, vmID}
	return f.linkResult, f.linkErr
}

func (f *fakeSandboxLinker) Unlink(_ context.Context, sandboxID string) (sandbox.UnlinkResult, error) {
	f.gotUnlink = sandboxID
	return f.unlinkResult, f.unlinkErr
}

func (f *fakeSandboxLinker) SuggestVM() (sandbox.Suggestion, error) {
	return f.suggestion, f.suggestErr
}

func (f *fakeSandboxLinker) EnsureLinkedForTask(sandboxID string) (sandbox.Record, error) {
	f.gotEnsureTask = sandboxID
	return f.ensureRecord, f.ensureErr
}

func TestSandboxCreatePrintsOpenShellOutputOnFailure(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldLinkerFactory := newSandboxLinker
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{
		createErr: &sandbox.OpenShellError{
			Err:    errors.New("boom"),
			Output: "open shell said hello",
		},
	}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{}, nil
	}
	postCreateSandboxVMLink = maybePromptSandboxVMLink

	var stdout bytes.Buffer
	err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v, want boom", err)
	}
	if !strings.Contains(stdout.String(), "open shell said hello") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestSandboxCreateAllowsAgentImageWithLiteAndCodex(t *testing.T) {
	if err := validateSandboxCreateFlags(sandboxCreateFlags{lite: true, agentImage: "registry.example/agent:v1"}); err != nil {
		t.Fatalf("validateSandboxCreateFlags() error = %v", err)
	}
	if err := validateSandboxCreateFlags(sandboxCreateFlags{codex: true, agentImage: "registry.example/agent:v1"}); err != nil {
		t.Fatalf("custom Codex image rejected: %v", err)
	}
}

func TestCodexParserFlagsRejectedBeforeExecution(t *testing.T) {
	if err := validateSandboxCreateFlags(sandboxCreateFlags{codex: true, parser: true}); err == nil {
		t.Fatal("Codex accepted parser at creation")
	}
	installTaskSandboxRecord(t, sandbox.Record{ID: "codex-parser", AgentRuntime: sandboxpkg.RuntimeCodex})
	for _, enabled := range []bool{false, true} {
		err := runSandboxEdit(t.Context(), io.Discard, "codex-parser", enabled, true)
		if err == nil || !strings.Contains(err.Error(), "parser flags cannot be used") {
			t.Fatalf("enabled=%v: %v", enabled, err)
		}
	}
}

func TestSandboxCreateAllowsLiteAndRunsVMLinkPrompt(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	fake := &fakeLifecycleManager{createView: sandbox.View{Record: sandbox.Record{
		ID:               "sbx_lite",
		OpenShellVersion: "v0.0.25",
		SandboxPackage:   "noca-ubuntu-24.04",
		Lite:             true,
	}}}
	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return fake, nil
	}
	linkCalls := 0
	var linkedSandboxID string
	postCreateSandboxVMLink = func(_ context.Context, _ io.Writer, sandboxID string) error {
		linkCalls++
		linkedSandboxID = sandboxID
		return nil
	}

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{lite: true}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	if !fake.createOpts.Lite {
		t.Fatalf("create opts lite = false, want true")
	}
	if linkCalls != 1 {
		t.Fatalf("post-create VM link calls = %d, want 1 for Lite sandbox", linkCalls)
	}
	if linkedSandboxID != "sbx_lite" {
		t.Fatalf("post-create VM link sandbox ID = %q, want sbx_lite", linkedSandboxID)
	}
	if !strings.Contains(stdout.String(), "created sandbox sbx_lite") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestSandboxCreateCommandRejectsPositionalArgs(t *testing.T) {
	err := sandboxCreateCmd.Args(sandboxCreateCmd, []string{"lite"})
	if err == nil {
		t.Fatal("expected positional args to be rejected")
	}
}

func TestSandboxCreatePrintsLinkGuidanceWhenNotInteractive(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldLinkerFactory := newSandboxLinker
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return &fakeLifecycleManager{
			createView: sandbox.View{Record: sandbox.Record{
				ID:               "sbx_123",
				OpenShellVersion: "v0.0.25",
				SandboxPackage:   "noca-ubuntu-24.04",
			}},
		}, nil
	}
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{suggestErr: errors.New("no registered VMs available")}, nil
	}
	postCreateSandboxVMLink = maybePromptSandboxVMLink

	var stdout bytes.Buffer
	if err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{}); err != nil {
		t.Fatalf("runSandboxCreate() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "sandbox sbx_123 is not linked to a VM; use `noca sandbox link sbx_123 <vm>`") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestMaybePromptSandboxVMLinkShowsFriendlyGuidanceWhenNoVMsRegistered(t *testing.T) {
	oldLinkerFactory := newSandboxLinker
	oldInteractiveSession := isInteractiveSession
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { isInteractiveSession = oldInteractiveSession }()

	isInteractiveSession = func(io.Writer) bool { return true }
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{suggestErr: sandbox.ErrNoRegisteredVMs}, nil
	}

	var stdout bytes.Buffer
	if err := maybePromptSandboxVMLink(t.Context(), &stdout, "sbx_123"); err != nil {
		t.Fatalf("maybePromptSandboxVMLink() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "No available VMs for linking.") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "Later link with `noca sandbox link sbx_123 <vm>`.") {
		t.Fatalf("stdout = %q", output)
	}
	if strings.Contains(output, "Unable to suggest a VM for linking:") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestMaybePromptSandboxVMLinkShowsFriendlyGuidanceWhenAllVMsOccupied(t *testing.T) {
	oldLinkerFactory := newSandboxLinker
	oldInteractiveSession := isInteractiveSession
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { isInteractiveSession = oldInteractiveSession }()

	isInteractiveSession = func(io.Writer) bool { return true }
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{suggestErr: sandbox.ErrNoAvailableVMs}, nil
	}

	var stdout bytes.Buffer
	if err := maybePromptSandboxVMLink(t.Context(), &stdout, "sbx_123"); err != nil {
		t.Fatalf("maybePromptSandboxVMLink() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "No available VMs for linking.") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "Create one with `noca vm create` or `noca vm add`, or unlink an existing sandbox first.") {
		t.Fatalf("stdout = %q", output)
	}
	if strings.Contains(output, "Unable to suggest a VM for linking:") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestMaybePromptSandboxVMLinkPrintsVerboseUnexpectedSuggestionError(t *testing.T) {
	oldLinkerFactory := newSandboxLinker
	oldInteractiveSession := isInteractiveSession
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { isInteractiveSession = oldInteractiveSession }()

	isInteractiveSession = func(io.Writer) bool { return true }
	newSandboxLinker = func() (sandboxLinker, error) {
		return &fakeSandboxLinker{suggestErr: errors.New("read vm registry: permission denied")}, nil
	}

	var stdout bytes.Buffer
	err := maybePromptSandboxVMLink(t.Context(), &stdout, "sbx_123")
	if err == nil || !strings.Contains(err.Error(), "read vm registry: permission denied") {
		t.Fatalf("error = %v, want verbose suggestion failure", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "Unable to suggest a VM for linking: read vm registry: permission denied") {
		t.Fatalf("stdout = %q", output)
	}
	if strings.Contains(output, "No available VMs for linking.") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestMaybePromptSandboxVMLinkLinksSuggestedVMWhenConfirmed(t *testing.T) {
	oldLinkerFactory := newSandboxLinker
	oldInteractiveSession := isInteractiveSession
	oldPromptForConfirmation := promptForConfirmation
	defer func() { newSandboxLinker = oldLinkerFactory }()
	defer func() { isInteractiveSession = oldInteractiveSession }()
	defer func() { promptForConfirmation = oldPromptForConfirmation }()

	isInteractiveSession = func(io.Writer) bool { return true }
	promptForConfirmation = func(io.Writer, string) (bool, error) { return true, nil }
	fake := &fakeSandboxLinker{
		suggestion: sandbox.Suggestion{
			VM: vm.Record{ID: "vm-alpha", DisplayName: "vm-alpha", Address: "10.0.0.10"},
		},
		linkResult: sandbox.LinkResult{
			Sandbox: sandbox.Record{ID: "sbx_123"},
			VM:      vm.Record{ID: "vm-alpha", DisplayName: "vm-alpha", Address: "10.0.0.10"},
		},
	}
	newSandboxLinker = func() (sandboxLinker, error) { return fake, nil }

	var stdout bytes.Buffer
	if err := maybePromptSandboxVMLink(t.Context(), &stdout, "sbx_123"); err != nil {
		t.Fatalf("maybePromptSandboxVMLink() error = %v", err)
	}
	if got := fake.gotLink; len(got) != 2 || got[0] != "sbx_123" || got[1] != "vm-alpha" {
		t.Fatalf("gotLink = %#v", got)
	}
	if !strings.Contains(stdout.String(), "Linked sandbox sbx_123 to VM vm-alpha (10.0.0.10)") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestSandboxCreateNotesSandboxSurvivesLinkFailure(t *testing.T) {
	oldFactory := newSandboxLifecycleManager
	oldPostCreateLink := postCreateSandboxVMLink
	defer func() { newSandboxLifecycleManager = oldFactory }()
	defer func() { postCreateSandboxVMLink = oldPostCreateLink }()

	newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
		return &fakeLifecycleManager{
			createView: sandbox.View{Record: sandbox.Record{
				ID:               "sbx_123",
				OpenShellVersion: "v0.0.25",
				SandboxPackage:   "noca-ubuntu-24.04",
			}},
		}, nil
	}
	postCreateSandboxVMLink = func(_ context.Context, _ io.Writer, sandboxID string) error {
		if sandboxID != "sbx_123" {
			t.Fatalf("sandboxID = %q", sandboxID)
		}
		return errors.New("link rewrite failed")
	}

	var stdout bytes.Buffer
	err := runSandboxCreate(t.Context(), &stdout, io.Discard, sandboxCreateFlags{})
	if err == nil || !strings.Contains(err.Error(), "link rewrite failed") {
		t.Fatalf("error = %v, want link failure", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "Sandbox sbx_123 was created successfully but is still unlinked because VM linking failed. It was not destroyed.") {
		t.Fatalf("stdout = %q", output)
	}
	if !strings.Contains(output, "Finish setup with `noca sandbox link sbx_123 <vm>`.") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestSandboxLinkDelegatesToLinker(t *testing.T) {
	oldLinkerFactory := newSandboxLinker
	defer func() { newSandboxLinker = oldLinkerFactory }()

	fake := &fakeSandboxLinker{
		linkResult: sandbox.LinkResult{
			Sandbox: sandbox.Record{ID: "sbx_123"},
			VM:      vm.Record{ID: "vm-alpha", DisplayName: "vm-alpha", Address: "10.0.0.10"},
		},
	}
	newSandboxLinker = func() (sandboxLinker, error) { return fake, nil }

	var stdout bytes.Buffer
	if err := runSandboxLink(t.Context(), &stdout, "sbx_123", "vm-alpha"); err != nil {
		t.Fatalf("runSandboxLink() error = %v", err)
	}
	if got := fake.gotLink; len(got) != 2 || got[0] != "sbx_123" || got[1] != "vm-alpha" {
		t.Fatalf("gotLink = %#v", got)
	}
	if output := stdout.String(); !strings.Contains(output, "Linked sandbox sbx_123 to VM vm-alpha (10.0.0.10)") || strings.Contains(output, "linked to:") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestSandboxUnlinkDelegatesToLinker(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldLinkerFactory := newSandboxLinker
	defer func() { newSandboxLinker = oldLinkerFactory }()

	fake := &fakeSandboxLinker{
		unlinkResult: sandbox.UnlinkResult{
			Sandbox:    sandbox.Record{ID: "sbx_123"},
			PreviousVM: vm.Record{ID: "vm-alpha", DisplayName: "vm-alpha", Address: "10.0.0.10"},
		},
	}
	newSandboxLinker = func() (sandboxLinker, error) { return fake, nil }

	var stdout bytes.Buffer
	if err := runSandboxUnlink(t.Context(), &stdout, "sbx_123"); err != nil {
		t.Fatalf("runSandboxUnlink() error = %v", err)
	}
	if fake.gotUnlink != "sbx_123" {
		t.Fatalf("gotUnlink = %q", fake.gotUnlink)
	}
	if output := stdout.String(); !strings.Contains(output, "Unlinked sandbox sbx_123 from VM vm-alpha (10.0.0.10)") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestSandboxUnlinkWaitsForGatewayMutation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	linker := &fakeSandboxLinker{}
	err := withGatewayMutation(t.Context(), func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := unlinkSandboxWithGatewayLock(ctx, linker, "sbx_123")
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) || linker.gotUnlink != "" {
		t.Fatalf("unlink ran while the gateway lock was held: sandbox %q, error %v", linker.gotUnlink, err)
	}
}

func TestProductionSandboxLinkerResolvesRecordWorkspaceScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	record := sandbox.Record{ID: "sbx-linked", Mode: "managed", Workspace: "other"}
	if err := sandbox.NewStore(config.SandboxesPath()).UpsertSandbox(record); err != nil {
		t.Fatal(err)
	}
	originalResolve := resolveGatewayRuntime
	t.Cleanup(func() { resolveGatewayRuntime = originalResolve })
	fake := &fakeGatewayRuntime{}
	resolveGatewayRuntime = func(io.Writer) (gatewayCommandRunner, error) { return fake, nil }
	value, err := newSandboxLinker()
	if err != nil {
		t.Fatal(err)
	}
	linker, ok := value.(*sandbox.Linker)
	if !ok {
		t.Fatalf("linker = %T", value)
	}
	runtime, err := linker.RuntimeForRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Run(t.Context(), "policy", "get", record.ID); err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{"--gateway", "noca-test", "--gateway-endpoint", "https://127.0.0.1:8080", "--workspace", "other"}
	if len(fake.args) < len(wantPrefix) || strings.Join(fake.args[:len(wantPrefix)], "\x00") != strings.Join(wantPrefix, "\x00") {
		t.Fatalf("linker args = %#v", fake.args)
	}
}

func TestSandboxEditEnablesParserAndPersistsFlag(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	oldResolver := resolveGatewayRuntime
	defer func() { resolveGatewayRuntime = oldResolver }()

	fakeRuntime := &fakeGatewayRuntime{
		result: openshell.Result{Stdout: "enabled = true\n"},
	}
	resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
		return fakeRuntime, nil
	}

	store := sandbox.NewStore(config.SandboxesPath())
	before := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	if err := store.UpsertSandbox(sandbox.Record{ID: "sbx_123", Mode: "managed", UpdatedAt: before, LastRefreshAt: before}); err != nil {
		t.Fatalf("UpsertSandbox() error = %v", err)
	}

	var stdout bytes.Buffer
	if err := runSandboxEdit(t.Context(), &stdout, "sbx_123", true, true); err != nil {
		t.Fatalf("runSandboxEdit() error = %v", err)
	}
	record, err := store.GetSandbox("sbx_123")
	if err != nil {
		t.Fatalf("GetSandbox() error = %v", err)
	}
	if !record.ParserEnabled {
		t.Fatalf("ParserEnabled = false, want true")
	}
	if !record.UpdatedAt.After(before) {
		t.Fatalf("UpdatedAt = %v, want after %v", record.UpdatedAt, before)
	}
	if !record.LastRefreshAt.Equal(record.UpdatedAt) {
		t.Fatalf("LastRefreshAt = %v, want same as UpdatedAt %v", record.LastRefreshAt, record.UpdatedAt)
	}
	if got := strings.Join(fakeRuntime.args, " "); !strings.Contains(got, "[parser]") || !strings.Contains(got, "enabled") {
		t.Fatalf("runtime args = %q", got)
	}
	if !strings.Contains(stdout.String(), "Parser enabled for sandbox sbx_123") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestSandboxEditDisablesParserAndPersistsFlag(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	oldResolver := resolveGatewayRuntime
	defer func() { resolveGatewayRuntime = oldResolver }()

	fakeRuntime := &fakeGatewayRuntime{
		result: openshell.Result{Stdout: "enabled = false\n"},
	}
	resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
		return fakeRuntime, nil
	}

	store := sandbox.NewStore(config.SandboxesPath())
	if err := store.UpsertSandbox(sandbox.Record{ID: "sbx_123", Mode: "managed", ParserEnabled: true}); err != nil {
		t.Fatalf("UpsertSandbox() error = %v", err)
	}

	var stdout bytes.Buffer
	if err := runSandboxEdit(t.Context(), &stdout, "sbx_123", false, true); err != nil {
		t.Fatalf("runSandboxEdit() error = %v", err)
	}
	record, err := store.GetSandbox("sbx_123")
	if err != nil {
		t.Fatalf("GetSandbox() error = %v", err)
	}
	if record.ParserEnabled {
		t.Fatalf("ParserEnabled = true, want false")
	}
	if !strings.Contains(stdout.String(), "Parser disabled for sandbox sbx_123") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestSandboxEditDoesNotPersistWhenRewriteFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubManagedGatewayManifest(t)
	oldResolver := resolveGatewayRuntime
	defer func() { resolveGatewayRuntime = oldResolver }()

	resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
		return &fakeGatewayRuntime{err: context.DeadlineExceeded}, nil
	}

	store := sandbox.NewStore(config.SandboxesPath())
	if err := store.UpsertSandbox(sandbox.Record{ID: "sbx_123", Mode: "managed"}); err != nil {
		t.Fatalf("UpsertSandbox() error = %v", err)
	}

	if err := runSandboxEdit(t.Context(), &bytes.Buffer{}, "sbx_123", true, true); err == nil {
		t.Fatal("runSandboxEdit() error = nil, want rewrite failure")
	}
	record, err := store.GetSandbox("sbx_123")
	if err != nil {
		t.Fatalf("GetSandbox() error = %v", err)
	}
	if record.ParserEnabled {
		t.Fatalf("ParserEnabled = true, want unchanged false")
	}
}

func TestSandboxEditRejectsRuntimeModeConversion(t *testing.T) {
	err := validateSandboxEditModeFlags(true)
	if err == nil || !strings.Contains(err.Error(), "cannot change --lite after creation") ||
		!strings.Contains(err.Error(), "sandbox create --lite") {
		t.Fatalf("validateSandboxEditModeFlags() error = %v", err)
	}
	if err := validateSandboxEditModeFlags(false); err != nil {
		t.Fatalf("validateSandboxEditModeFlags(false) error = %v", err)
	}
}

func TestSandboxModelReportsLaterIntegrationPhase(t *testing.T) {
	err := sandboxModelCmd.RunE(sandboxModelCmd, []string{"sbx_123"})
	if err == nil {
		t.Fatal("sandbox model error = nil")
	}
	if want := "sandbox model is reserved for a later OpenShell integration phase"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

func TestSandboxAgentLabelMarksLiteSandboxes(t *testing.T) {
	for _, test := range []struct {
		record sandbox.Record
		want   string
	}{
		{sandbox.Record{AgentRuntime: sandboxpkg.RuntimeNative}, "noca-agent"},
		{sandbox.Record{AgentRuntime: sandboxpkg.RuntimeNative, Lite: true}, "noca-agent"},
		{sandbox.Record{Lite: true}, "noca (recreate required)"},
		{sandbox.Record{AgentRuntime: "codex"}, "codex"},
	} {
		if got := sandboxAgentLabel(test.record); got != test.want {
			t.Errorf("sandboxAgentLabel(%+v) = %q, want %q", test.record, got, test.want)
		}
	}
}

func TestSandboxEditCommandRejectsLiteChange(t *testing.T) {
	flag := sandboxEditCmd.Flags().Lookup("lite")
	t.Cleanup(func() { _ = flag.Value.Set(flag.DefValue); flag.Changed = false })
	if err := sandboxEditCmd.Flags().Set("lite", "on"); err != nil {
		t.Fatal(err)
	}
	err := sandboxEditCmd.RunE(sandboxEditCmd, []string{"sbx"})
	if err == nil || !strings.Contains(err.Error(), "cannot change --lite after creation") {
		t.Fatalf("error = %v", err)
	}
}
