// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"context"
	"encoding/hex"
	"errors"
	"os/exec"
	"strings"
)

// FindSandboxContainer selects one running container by its OpenShell compute identity.
func FindSandboxContainer(ctx context.Context, dockerHost, instance, gateway, workspace string) (string, error) {
	if dockerHost == "" || instance == "" || gateway == "" || workspace == "" {
		return "", errors.New("sandbox has no managed Docker compute identity")
	}
	output, err := exec.CommandContext(ctx, "docker", "--host", dockerHost, "ps", "--no-trunc",
		"--filter", "label=openshell.ai/sandbox-id="+instance,
		"--filter", "label=openshell.ai/sandbox-namespace="+gateway,
		"--filter", "label=openshell.ai/sandbox-workspace="+workspace,
		"--format", "{{.ID}}").Output()
	ids := strings.Fields(string(output))
	if err != nil {
		return "", errors.New("cannot query the managed Docker compute plane")
	}
	if len(ids) != 1 {
		return "", errors.New("expected one running container for the managed sandbox")
	}
	if id, err := hex.DecodeString(ids[0]); err != nil || len(id) != 32 {
		return "", errors.New("managed Docker returned an invalid container ID")
	}
	return ids[0], nil
}
