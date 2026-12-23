// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package openrc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const awkward = `/opt/NOCA Tools/it's $HOME "x" ; %n`

func TestQuoteRoundTrip(t *testing.T) {
	for _, value := range []string{"", "plain", awkward, "''"} {
		quoted, err := Quote(value)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := Unquote(quoted); !ok || got != value {
			t.Fatalf("round trip of %q = %q, %v", value, got, ok)
		}
	}
	if _, err := Quote("a\nb"); err == nil {
		t.Fatal("newline was accepted")
	}
	if _, ok := Unquote(`'a'$(id)'b'`); ok {
		t.Fatal("unquoted text was accepted")
	}
}

// The script is evaluated by a real shell the way supervise-daemon.sh does it.
func TestRenderedScriptKeepsLiteralValues(t *testing.T) {
	data, err := Service{
		Description: "test", Command: []string{awkward, "--name", awkward},
		Environment: [][2]string{{"SAMPLE", awkward}}, LogPath: awkward, StopTimeout: 1,
	}.Render()
	if err != nil {
		t.Fatal(err)
	}
	program, environment := Parse(string(data))
	if program != awkward || environment["SAMPLE"] != awkward {
		t.Fatalf("parsed program %q environment %q", program, environment)
	}
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/bus")
	t.Setenv("WAYLAND_DISPLAY", "")
	if err := SaveSession(); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", "-c", string(data)+`
eval printf "'%s\n'" $command $command_args $output_log
printf '%s\n' "$SAMPLE" "$DBUS_SESSION_BUS_ADDRESS"`)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "XDG_RUNTIME_DIR=" + runtimeDir}
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := strings.Join([]string{awkward, "--name", awkward, awkward, awkward, "unix:path=/bus", ""}, "\n")
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestSaveSession(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", directory)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/bus")
	if err := SaveSession(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, sessionDirectory, "DBUS_SESSION_BUS_ADDRESS")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info, err)
	}
	if data, _ := os.ReadFile(path); string(data) != "unix:path=/bus" {
		t.Fatalf("saved %q", data)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if err := SaveSession(); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "unix:path=/bus" {
		t.Fatalf("a caller without a session erased it: %q", data)
	}
}

func TestSaveSessionForgetsAnEarlierWaylandSession(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", directory)
	saved := func(name string) string {
		content, _ := os.ReadFile(filepath.Join(directory, sessionDirectory, name))
		return string(content)
	}
	save := func(wayland, display, kind string) {
		t.Helper()
		t.Setenv("WAYLAND_DISPLAY", wayland)
		t.Setenv("DISPLAY", display)
		t.Setenv("XDG_SESSION_TYPE", kind)
		if err := SaveSession(); err != nil {
			t.Fatal(err)
		}
	}
	save("wayland-1", ":0", "wayland")
	// Outside a session nothing is forgotten.
	save("", "", "tty")
	if saved("WAYLAND_DISPLAY") != "wayland-1" {
		t.Fatal("the Wayland session was forgotten")
	}
	save("", ":1", "x11")
	if saved("WAYLAND_DISPLAY") != "" || saved("DISPLAY") != ":1" {
		t.Fatalf("saved %q and %q", saved("WAYLAND_DISPLAY"), saved("DISPLAY"))
	}
}
