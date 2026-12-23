// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

type voiceFixture struct {
	*screenFixture
	started     []string
	environment []string
	fail        string
}

func newVoiceFixture(t *testing.T) *voiceFixture {
	t.Helper()
	f := &voiceFixture{screenFixture: newScreenFixture(t)}
	// Socket paths have a short limit, so t.TempDir() can be too long.
	short, err := os.MkdirTemp("", "nv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	t.Setenv("XDG_RUNTIME_DIR", short)
	root, err := voiceInstallRoot()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for _, file := range []string{filepath.Join(root, voicePython), filepath.Join(bin, "claude")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	previous := startVoice
	t.Cleanup(func() { startVoice = previous })
	startVoice = func(_ context.Context, _ string, arguments, environment []string, log *os.File) error {
		f.started, f.environment = arguments, environment
		if f.fail != "" {
			_, err := fmt.Fprintf(log, "noise\nnoca-voice failed: %s\n", f.fail)
			return err
		}
		f.serve(t, short)
		return nil
	}
	return f
}

// serve answers like the voice program until it is told to quit.
func (f *voiceFixture) serve(t *testing.T, runtime string) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(runtime, "noca-voice", "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			request, _ := bufio.NewReader(connection).ReadString('\n')
			fmt.Fprintln(connection, `{"ok":true,"vm":"laptop","name":"Hey Noca","pid":7,"working":false}`)
			connection.Close()
			if request == "quit\n" {
				listener.Close()
			}
		}
	}()
}

func TestVoiceOnAndOff(t *testing.T) {
	f := newVoiceFixture(t)
	ctx := context.Background()
	status, err := f.manager.VoiceOn(ctx, "laptop", VoiceOptions{Name: "Hey Noca", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !status.On || status.Name != "Hey Noca" || !screenShared() {
		t.Fatalf("status = %+v, shared = %v", status, screenShared())
	}
	if f.control != "off" {
		t.Fatalf("control = %q before the phrase was said", f.control)
	}
	for _, want := range []string{"laptop", "Hey Noca", "m"} {
		if !slices.Contains(f.started, want) {
			t.Errorf("arguments %q lack %q", f.started, want)
		}
	}
	if !slices.ContainsFunc(f.environment, func(v string) bool { return strings.HasPrefix(v, "NOCA_BIN=/") }) {
		t.Error("the program does not know which noca to use")
	}
	f.started = nil
	if _, err := f.manager.VoiceOn(ctx, "laptop", VoiceOptions{Name: "Hey Noca"}); err != nil || f.started != nil {
		t.Fatalf("a second start: %v, %q", err, f.started)
	}
	for range 2 {
		if status, err = f.manager.VoiceOff(ctx); err != nil || status.On {
			t.Fatalf("off: %+v, %v", status, err)
		}
	}
}

func TestVoiceOffWaitsForAProgramThatIsStillStarting(t *testing.T) {
	f := newVoiceFixture(t)
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if err := os.MkdirAll(filepath.Join(runtime, "noca-voice"), 0o700); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(runtime, "noca-voice", "lock"))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatal(locked, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	quit := make(chan struct{})
	go func() {
		time.Sleep(3 * voicePollingTime)
		f.serve(t, runtime)
		close(quit)
	}()
	if _, err := f.manager.VoiceOff(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-quit:
	default:
		t.Fatal("off was reported while the program was still starting")
	}
	if status, err := askVoice(context.Background(), "status"); err != nil || status.On {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func TestVoiceOnExplainsAFailure(t *testing.T) {
	f := newVoiceFixture(t)
	f.fail = "the microphone stopped"
	_, err := f.manager.VoiceOn(context.Background(), "laptop", VoiceOptions{Name: "Hey Noca"})
	if err == nil || !strings.Contains(err.Error(), "the microphone stopped") {
		t.Fatalf("error = %v", err)
	}
}

func TestVoiceOnSaysWhatIsMissingBeforeChangingAnything(t *testing.T) {
	f := newVoiceFixture(t)
	ctx := context.Background()
	if _, err := f.manager.VoiceOn(ctx, "laptop", VoiceOptions{Name: "Noca"}); err == nil || !strings.Contains(err.Error(), "two words") {
		t.Errorf("one word: %v", err)
	}
	if _, err := f.manager.VoiceOn(ctx, "remote", VoiceOptions{Name: "Hey Noca"}); err == nil || !strings.Contains(err.Error(), "local target") {
		t.Errorf("remote target: %v", err)
	}
	root, _ := voiceInstallRoot()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.VoiceOn(ctx, "laptop", VoiceOptions{Name: "Hey Noca"}); err == nil || !strings.Contains(err.Error(), "install-voice.sh") {
		t.Errorf("not installed: %v", err)
	}
	if f.started != nil || screenShared() || len(f.asked) != 0 {
		t.Fatal("something was changed")
	}
}
