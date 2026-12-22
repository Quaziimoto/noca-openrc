// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"os"
	"testing"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

// Tests choose the init system explicitly instead of inheriting the host's.
func TestMain(m *testing.M) {
	openrc.Available = func() bool { return false }
	os.Exit(m.Run())
}

func useOpenRC(t *testing.T) {
	t.Helper()
	previous := openrc.Available
	openrc.Available = func() bool { return true }
	t.Cleanup(func() { openrc.Available = previous })
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
}
