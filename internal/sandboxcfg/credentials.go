// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandboxcfg

import (
	"context"
	_ "embed" // Required by go:embed.
	"encoding/json"
	"errors"
	"strings"
)

//go:embed assets/configure_services.py
var configureServicesScript string

// SetSecureNativeServices updates the agent config under the sandbox policy.
// The managed compute plane writes the token before it is referenced and
// removes it after the config stops referencing it.
func SetSecureNativeServices(ctx context.Context, runner CommandRunner, deliver func(context.Context, string) error, sandboxID, host, header, token, ca string) error {
	if deliver == nil {
		return errors.New("sandbox service credentials require managed Docker delivery")
	}
	if token != "" {
		if err := deliver(ctx, token); err != nil {
			return err
		}
	}
	public, _ := json.Marshal(map[string]any{"config": ConfigPath, "host": host, "header": header, "ca": ca, "use_token": token != ""})
	result, err := runner.Run(ctx, "sandbox", "exec", "-n", sandboxID, "--no-tty", "--timeout", "10", "--", "python", "-c", configureServicesScript, string(public))
	var configErr error
	if err != nil || !strings.Contains(result.Stdout, "NOCA_RUNTIME_CREDENTIAL_READY") {
		configErr = errors.New("sandbox service credential configuration failed; check the agent image and sandbox config")
	}
	if token == "" {
		// Revoke the token even if a failed link left us unable to rewrite config.
		return errors.Join(configErr, deliver(ctx, ""))
	}
	return configErr
}
