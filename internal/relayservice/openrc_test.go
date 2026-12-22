// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package relayservice

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestOpenRCRelayLifecycle(t *testing.T) {
	useOpenRC(t)
	status := 3
	var calls []string
	service := Service{Home: t.TempDir(), Executable: "/opt/NOCA Tools/noca", Target: "box", Instance: "one"}
	service.Run = func(_ context.Context, name string, args ...string) error {
		calls = append(calls, name+" "+args[len(args)-1])
		if args[len(args)-1] == "status" && status != 0 {
			return exec.Command("sh", "-c", "exit "+strconv.Itoa(status)).Run()
		}
		return nil
	}
	expect := func(want string, action func(context.Context) error) {
		t.Helper()
		calls = nil
		if err := action(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(calls, ","); got != want {
			t.Fatalf("calls = %q, want %q", got, want)
		}
	}
	path, _ := service.path()
	expect("rc-service status,rc-service start", service.Ensure)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("definition: %v, %v", info, err)
	}
	status = 0
	expect("rc-service status,rc-service start", service.Ensure)
	status = 32
	expect("rc-service status,rc-service restart", service.Ensure)
	expect("rc-service restart", service.Restart)
	service.Config = "/changed.yaml"
	expect("rc-service restart", service.Ensure)

	t.Setenv(selfVariable, service.Label())
	expect("setsid "+path, service.Remove)
	t.Setenv(selfVariable, "")
	expect("rc-service stop", service.Remove)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("definition remains: %v", err)
	}
	expect("", service.Remove)
}
