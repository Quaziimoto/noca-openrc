// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package relayservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

// selfVariable lets a worker recognize that it is removing its own service.
const selfVariable = "NOCA_RELAY_SERVICE"

func (s Service) openrcScript() (string, error) {
	data, err := openrc.Service{
		Description:  "NOCA sandbox relay",
		Command:      s.args(),
		Environment:  [][2]string{{selfVariable, s.Label()}},
		LogPath:      s.logPath(),
		RespawnDelay: 5,
		StopTimeout:  30,
	}.Render()
	return string(data), err
}

func (s Service) ensureOpenRC(ctx context.Context, path string, restart bool) error {
	content, err := s.openrcScript()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	previous, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if string(previous) != content {
		if err := s.writeDefinition(path, content, 0o700); err != nil {
			return err
		}
		restart = restart || len(previous) > 0
	}
	if err := openrc.SaveSession(); err != nil {
		return fmt.Errorf("record session for the relay service: %w", err)
	}
	if !restart {
		// OpenRC still counts a crashed service as started and ignores `start`.
		code, ok := openrc.StatusCode(s.command(ctx, "rc-service", "--user", s.Label(), "status"))
		restart = ok && code != openrc.StatusStarted && code != openrc.StatusStarting && code != openrc.StatusStopped
	}
	action := "start"
	if restart {
		action = "restart"
	}
	return s.command(ctx, "rc-service", "--user", s.Label(), action)
}

func (s Service) removeOpenRC(ctx context.Context, path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// OpenRC needs the script to stop the service, so it is deleted last.
	if os.Getenv(selfVariable) == s.Label() {
		// Stopping waits for this process to exit. Hand it to a new session.
		return s.command(ctx, "setsid", "--fork", "sh", "-c", `exec </dev/null >/dev/null 2>&1; rc-service --user "$1" stop && rm -f -- "$2"`, "noca-relay-remove", s.Label(), path)
	}
	if err := s.command(ctx, "rc-service", "--user", s.Label(), "stop"); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
