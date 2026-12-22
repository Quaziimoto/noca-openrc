// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandboxcfg

import (
	"context"
	_ "embed" // Required by go:embed.
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/managedgateway"
)

//go:embed assets/service_token.py
var serviceTokenScript string

// DeliverServiceToken passes the token directly to the managed container over stdin.
func DeliverServiceToken(ctx context.Context, dockerHost, instance, gateway, workspace, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	container, err := managedgateway.FindSandboxContainer(ctx, dockerHost, instance, gateway, workspace)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "docker", "--host", dockerHost, "exec", "--interactive", "--user", "sandbox:sandbox",
		container, "/usr/local/bin/python3", "-I", "-S", "-c", serviceTokenScript, strconv.Itoa(len(token)))
	cmd.Stdin = strings.NewReader(token)
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) != "NOCA_TOKEN_PLACED" {
		return errors.New("managed Docker could not update the sandbox service token in private memory storage")
	}
	return nil
}
