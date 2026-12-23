// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/vm"
)

type offFake struct {
	fakeVMManager
	calls []string
	fail  string
}

func (f *offFake) call(name string) error {
	f.calls = append(f.calls, name)
	if name == f.fail {
		return errors.New("it hangs")
	}
	return nil
}

func (f *offFake) List(context.Context) ([]vm.Record, error) {
	return []vm.Record{
		{ID: "laptop", DisplayName: "laptop", Kind: vm.KindLocal},
		{ID: "remote", DisplayName: "remote", Kind: vm.KindBYOVM},
	}, f.call("list")
}
func (f *offFake) ReleaseScreen(context.Context) { _ = f.call("release") }
func (f *offFake) VoiceOff(context.Context) (vm.VoiceStatus, error) {
	return vm.VoiceStatus{}, f.call("voice")
}
func (f *offFake) TargetOff(_ context.Context, id string) error { return f.call(id) }

func runOff(t *testing.T, fail string, arguments ...string) (*offFake, string, []string, error) {
	t.Helper()
	fake := &offFake{fail: fail}
	oldManager, oldGateway, oldNotify := newVMManager, stopGatewayQuietly, notifyDesktop
	t.Cleanup(func() { newVMManager, stopGatewayQuietly, notifyDesktop = oldManager, oldGateway, oldNotify })
	newVMManager = func() vmManager { return fake }
	stopGatewayQuietly = func(context.Context) error { return fake.call("gateway") }
	var notified []string
	notifyDesktop = func(_ context.Context, title, body string) error {
		notified = append(notified, title, body)
		return nil
	}
	var out bytes.Buffer
	command := newOffCommand()
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(arguments)
	err := command.ExecuteContext(context.Background())
	return fake, out.String(), notified, err
}

func TestOffStopsEverythingLocalInOrder(t *testing.T) {
	fake, out, notified, err := runOff(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"release", "voice", "list", "laptop", "gateway"}; !slices.Equal(fake.calls, want) {
		t.Fatalf("calls = %q, want %q", fake.calls, want)
	}
	for _, want := range []string{"NOCA is off", "noca gateway start", "noca voice on laptop"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if notified != nil {
		t.Errorf("notified %q without being asked to", notified)
	}
}

func TestOffGoesOnAfterAFailureAndNeverClaimsToBeOff(t *testing.T) {
	for _, fail := range []string{"voice", "list", "laptop", "gateway"} {
		fake, out, notified, err := runOff(t, fail, "--notify")
		if err == nil {
			t.Errorf("%s: no error", fail)
		}
		if fake.calls[len(fake.calls)-1] != "gateway" {
			t.Errorf("%s: gave up after %q", fail, fake.calls)
		}
		if strings.Contains(out, "NOCA is off") || !strings.Contains(out, "it hangs") {
			t.Errorf("%s:\n%s", fail, out)
		}
		if len(notified) != 2 || !strings.Contains(notified[0], "not completely off") || !strings.Contains(notified[1], "it hangs") {
			t.Errorf("%s: notified %q", fail, notified)
		}
	}
}
