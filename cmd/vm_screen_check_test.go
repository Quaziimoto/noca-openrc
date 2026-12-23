// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/vm"
)

func TestScreenCheckSaysWhatWorksAndWhatDoesNot(t *testing.T) {
	var out strings.Builder
	desktop := vm.Desktop{Title: "KDE Plasma", Ready: true, Resume: "Mod+Ctrl+R", Stop: "Mod+Ctrl+Backspace", Limits: []string{"a limit"}}
	if err := renderDesktop(&out, "laptop", desktop); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"KDE Plasma", "Mod+Ctrl+Backspace stops it", "  - a limit\n", "noca vm screen on laptop"} {
		if !strings.Contains(out.String(), expected) {
			t.Errorf("no %q in:\n%s", expected, out.String())
		}
	}
	out.Reset()
	if err := renderDesktop(&out, "laptop", vm.Desktop{Problems: []string{"GNOME is not supported"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cannot use") || strings.Contains(out.String(), "screen on") {
		t.Errorf("unexpected:\n%s", out.String())
	}
}

func TestScreenStatusNamesTheStopShortcutAndTheReason(t *testing.T) {
	var out strings.Builder
	status := vm.ScreenStatus{VM: "laptop", Shared: true, Control: "off", Reason: "the screen is locked", Resume: "Mod+Ctrl+R", Stop: "Mod+Ctrl+Backspace"}
	if err := renderScreenStatus(&out, status); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Reason: the screen is locked.", "Mod+Ctrl+Backspace stops it"} {
		if !strings.Contains(out.String(), expected) {
			t.Errorf("no %q in:\n%s", expected, out.String())
		}
	}
}
