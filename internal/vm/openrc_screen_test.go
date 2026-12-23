// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// screenController records each service operation and which executable owned
// the computer port at that time.
type screenController struct {
	stage     string
	calls     []string
	failStart bool
}

func (c *screenController) record(name string) ServiceLifecycleStatus {
	owner := "desktop"
	if screenShared() {
		owner = "screen"
	}
	c.calls = append(c.calls, name+" "+owner)
	return ServiceLifecycleStatus{State: ServiceStateRunning, ActiveStage: c.stage}
}

func (c *screenController) ObserveServices(context.Context, ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return ServiceLifecycleStatus{State: ServiceStateRunning, ActiveStage: c.stage}, nil
}

func (c *screenController) StopServices(context.Context, ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return c.record("stop"), nil
}

func (c *screenController) StartServices(context.Context, ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	status := c.record("start")
	if c.failStart && screenShared() {
		return status, errors.New("not ready")
	}
	return status, nil
}

func (c *screenController) RestartServices(context.Context, ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return c.record("restart"), nil
}

type screenFixture struct {
	manager    *Manager
	controller *screenController
	control    string
	asked      []string
	refusal    error
	desktop    Desktop
	guard      guardStatus
}

func newScreenFixture(t *testing.T) *screenFixture {
	t.Helper()
	openrcInstaller(t)
	stage := filepath.Join(openrcServiceRoot(), "1.2.3")
	root, err := screenInstallRoot()
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(root, screenPython)
	for _, directory := range []string{stage, filepath.Dir(python)} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{python, filepath.Join(stage, "computer_controller")} {
		if err := os.WriteFile(file, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	for _, record := range []Record{
		{ID: "laptop", DisplayName: "laptop", Kind: KindLocal, Address: "127.0.0.1", ServiceAuthToken: "t", ServicePlatform: linuxX8664ServicePlatform},
		{ID: "remote", DisplayName: "remote", Address: "10.0.0.1", Port: 22, Username: "u", ServiceAuthToken: "t", ServicePlatform: linuxX8664ServicePlatform},
	} {
		if err := store.Upsert(record); err != nil {
			t.Fatal(err)
		}
	}
	f := &screenFixture{controller: &screenController{stage: stage}, control: "off"}
	f.manager = &Manager{Store: store, ServiceController: f.controller}
	previous := driftwmRemoteInput
	t.Cleanup(func() { driftwmRemoteInput = previous })
	driftwmRemoteInput = func(_ context.Context, arguments ...string) (string, error) {
		if len(arguments) == 0 {
			return f.control, f.refusal
		}
		f.asked = append(f.asked, arguments[0])
		if f.refusal != nil {
			return "", f.refusal
		}
		f.control = map[string]string{"start": "active", "stop": "off"}[arguments[0]]
		return f.control, nil
	}
	previousProbe, previousGuard := probeDesktop, askGuard
	t.Cleanup(func() { probeDesktop, askGuard = previousProbe, previousGuard })
	f.desktop = Desktop{Problems: []string{"this driftwm has no remote-input command"}}
	probeDesktop = func(context.Context, string, string) (Desktop, error) { return f.desktop, nil }
	askGuard = func(_ context.Context, request string) (guardStatus, error) {
		if request != "status" {
			f.asked = append(f.asked, "guard "+request)
			f.guard.State = map[string]string{"start": "active", "stop": "off"}[request]
		}
		return f.guard, nil
	}
	return f
}

// useSway makes the session one that driftwm does not run.
func (f *screenFixture) useSway() {
	f.refusal = errors.New("driftwm is not running")
	f.desktop = Desktop{
		Backend: "sway", Title: "Sway", Ready: true,
		Session: map[string]string{"NOCA_SCREEN_BACKEND": "sway", "SWAYSOCK": "/run/sway.sock"},
	}
	f.guard = guardStatus{State: "off", Resume: "Mod+Ctrl+R", Stop: "Mod+Ctrl+Escape", Limits: []string{"a limit"}}
}

// computerExecutable resolves the computer controller as the service checks do.
func (f *screenFixture) computerExecutable(t *testing.T) string {
	t.Helper()
	script := "stage=$1\n" + posixControllerExecutableResolver + "\ncontroller_executable computer-interaction-service"
	out, err := exec.Command("sh", "-c", script, "sh", f.controller.stage).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestScreenOnAndOff(t *testing.T) {
	f := newScreenFixture(t)
	ctx := context.Background()
	status, err := f.manager.ScreenOn(ctx, "laptop", "")
	if err != nil {
		t.Fatal(err)
	}
	if !status.Shared || status.Control != "active" || status.VM != "laptop" {
		t.Fatalf("status = %+v", status)
	}
	if got := f.computerExecutable(t); got != screenControllerName {
		t.Fatalf("computer executable = %q while shared", got)
	}
	if status, err = f.manager.ScreenOff(ctx, "laptop"); err != nil || status.Shared {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if got := f.computerExecutable(t); got != "computer_controller" {
		t.Fatalf("computer executable = %q when private", got)
	}
	want := []string{"stop desktop", "start screen", "stop screen", "start desktop"}
	if !reflect.DeepEqual(f.controller.calls, want) {
		t.Fatalf("calls = %q, want %q", f.controller.calls, want)
	}
	if !reflect.DeepEqual(f.asked, []string{"start", "stop"}) {
		t.Fatalf("driftwm was asked to %q", f.asked)
	}
}

func TestTargetOffStartsNothingAgain(t *testing.T) {
	f := newScreenFixture(t)
	ctx := context.Background()
	if _, err := f.manager.ScreenOn(ctx, "laptop", ""); err != nil {
		t.Fatal(err)
	}
	f.controller.calls, f.asked = nil, nil
	f.manager.ReleaseScreen(ctx)
	if f.control != "off" {
		t.Fatalf("control = %q", f.control)
	}
	for range 2 {
		if err := f.manager.TargetOff(ctx, "laptop"); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"stop screen", "stop desktop"}; !reflect.DeepEqual(f.controller.calls, want) {
		t.Fatalf("calls = %q, want %q", f.controller.calls, want)
	}
	if screenShared() {
		t.Fatal("the screen is still shared")
	}
}

func TestScreenSharingEndsWithTheRuntimeDirectory(t *testing.T) {
	f := newScreenFixture(t)
	if _, err := f.manager.ScreenOn(context.Background(), "laptop", ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if err := os.Remove(mustReadlink(t, filepath.Join(f.controller.stage, screenControllerName))); err != nil {
		t.Fatal(err)
	}
	if screenShared() || f.computerExecutable(t) != "computer_controller" {
		t.Fatal("the screen is still shared after a reboot")
	}
}

func mustReadlink(t *testing.T, link string) string {
	t.Helper()
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestScreenOnReturnsToThePrivateDesktopWhenItFails(t *testing.T) {
	f := newScreenFixture(t)
	f.controller.failStart = true
	if _, err := f.manager.ScreenOn(context.Background(), "laptop", ""); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("error = %v", err)
	}
	if screenShared() || f.controller.calls[len(f.controller.calls)-1] != "start desktop" {
		t.Fatalf("calls = %q", f.controller.calls)
	}
	if f.control != "off" {
		t.Fatalf("control = %q", f.control)
	}
}

func TestScreenOnSaysWhatIsMissingBeforeChangingAnything(t *testing.T) {
	f := newScreenFixture(t)
	ctx := context.Background()
	if _, err := f.manager.ScreenOn(ctx, "remote", ""); err == nil || !strings.Contains(err.Error(), "local target") {
		t.Errorf("remote target: %v", err)
	}
	f.refusal = errors.New("unrecognized subcommand 'remote-input'")
	if _, err := f.manager.ScreenOn(ctx, "laptop", ""); err == nil || !strings.Contains(err.Error(), "driftwm") {
		t.Errorf("old driftwm: %v", err)
	}
	f.refusal = nil
	root, _ := screenInstallRoot()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.ScreenOn(ctx, "laptop", ""); err == nil || !strings.Contains(err.Error(), "install-screen.sh") {
		t.Errorf("no controller: %v", err)
	}
	if len(f.controller.calls) != 0 || len(f.asked) != 0 {
		t.Fatalf("changed something: %q, %q", f.controller.calls, f.asked)
	}
}

func TestOpenRCScreenModeNeverOpensTheUsersDisplay(t *testing.T) {
	_, mode, found := strings.Cut(openrcDesktopScript, "share_screen() {")
	mode, private, ended := strings.Cut(mode, "\n}\n")
	if !found || !ended {
		t.Fatal("the launcher has no screen mode")
	}
	// The private desktop must not learn where the user's own session is.
	if strings.Contains(private, screenSessionName) {
		t.Error("the private desktop reads the addresses of the user's session")
	}
	for _, forbidden := range []string{"xhost", "bash ./run_executables.sh", "Xwayland"} {
		if strings.Contains(mode, forbidden) {
			t.Errorf("screen mode uses %s", forbidden)
		}
	}
}

func TestAnotherDesktopIsGuardedByNocaControl(t *testing.T) {
	f := newScreenFixture(t)
	f.useSway()
	ctx := context.Background()
	status, err := f.manager.ScreenOn(ctx, "laptop", "")
	if err != nil {
		t.Fatal(err)
	}
	if status.Desktop != "sway" || status.Control != "active" || !reflect.DeepEqual(status.Limits, []string{"a limit"}) {
		t.Fatalf("status = %+v", status)
	}
	directory := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), screenSessionName)
	address, err := os.ReadFile(filepath.Join(directory, "SWAYSOCK"))
	if err != nil || string(address) != "/run/sway.sock" {
		t.Fatalf("SWAYSOCK = %q, %v", address, err)
	}
	if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("session directory: %v, %v", info, err)
	}
	if _, err := f.manager.ScreenOff(ctx, "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the session is still recorded: %v", err)
	}
	// The guard is asked, and driftwm never is.
	if !reflect.DeepEqual(f.asked, []string{"guard start", "guard stop"}) {
		t.Fatalf("asked %q", f.asked)
	}
}

func TestAnUnsupportedDesktopChangesNothing(t *testing.T) {
	f := newScreenFixture(t)
	f.useSway()
	f.desktop.Ready, f.desktop.Problems = false, []string{"GNOME is not supported", "second"}
	ctx := context.Background()
	if desktop, err := f.manager.ScreenCheck(ctx, "laptop", ""); err != nil || desktop.Ready {
		t.Fatalf("check = %+v, %v", desktop, err)
	}
	_, err := f.manager.ScreenOn(ctx, "laptop", "")
	if err == nil || !strings.Contains(err.Error(), "GNOME is not supported; second") {
		t.Fatalf("error = %v", err)
	}
	if len(f.controller.calls)+len(f.asked) != 0 || screenShared() {
		t.Fatalf("calls = %q, asked = %q", f.controller.calls, f.asked)
	}
}

func TestMovingToAnotherDesktopRestartsTheServices(t *testing.T) {
	f := newScreenFixture(t)
	ctx := context.Background()
	if _, err := f.manager.ScreenOn(ctx, "laptop", ""); err != nil {
		t.Fatal(err)
	}
	f.useSway()
	f.controller.calls = nil
	if _, err := f.manager.ScreenOn(ctx, "laptop", ""); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.controller.calls, []string{"stop screen", "start screen"}) {
		t.Fatalf("calls = %q", f.controller.calls)
	}
}

func TestGuardAnswers(t *testing.T) {
	ask := func(reply string) (guardStatus, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			line, _ := bufio.NewReader(server).ReadString('\n')
			if line == "{\"ask\":\"start\"}\n" {
				_, _ = server.Write([]byte(reply + "\n"))
			}
		}()
		return askGuardOver(client, "start")
	}
	if status, err := ask(`{"answer":{"state":"active","reason":""}}`); err != nil || status.State != "active" {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := ask(`{"error":"the screen is locked"}`); err == nil || err.Error() != "the screen is locked" {
		t.Fatalf("error = %v", err)
	}
}
