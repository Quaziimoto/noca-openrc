// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/credentials"
	"github.com/NVIDIA/NOCA/internal/openrc"
)

const openrcUserManager = "openrc-user"

func openrcServiceLink(identity string) string {
	return filepath.Join(openrc.InitDirectory(os.Getenv("HOME")), identity)
}

// serviceDefinitionMode is the mode of the generated service definition. OpenRC
// runs its definitions, so they must be executable.
func serviceDefinitionMode(manager string) os.FileMode {
	if manager == openrcUserManager {
		return 0o700
	}
	return 0o600
}

func (m *Manager) renderOpenRCService(value Manifest, root string) (Manifest, []byte, error) {
	value.ServiceManager = openrcUserManager
	value.ServiceIdentity = deterministicServiceIdentity(openrcUserManager, value.GatewayRootHash)
	value.ServiceFile = filepath.Join(root, serviceDefinitionBase(openrcUserManager, value.ServiceIdentity))
	docker, err := url.Parse(value.DockerHost)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("parse Docker endpoint: %w", err)
	}
	value, err = m.recordCredentialCLI(value)
	if err != nil {
		return Manifest{}, nil, err
	}
	service := openrc.Service{
		Description:    "NOCA OpenShell gateway",
		Command:        []string{value.GatewayBinary},
		Environment:    gatewayEnvironment(value),
		LogPath:        filepath.Join(config.OpenShellGatewayDir(), "logs", "gateway.log"),
		RespawnDelay:   2,
		StopTimeout:    60,
		RequiredSocket: docker.Path,
	}
	if value.CredentialCLIPath != "" {
		service.StartPre = []string{value.CredentialCLIPath, "credentials", "prepare-gateway", "--manifest", config.OpenShellGatewayManifestPath(), "--root", credentials.DefaultRoot()}
	}
	data, err := service.Render()
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("encode OpenRC gateway service: %w", err)
	}
	return value, data, nil
}

func (m *Manager) startOpenRCService(ctx context.Context, v *Manifest, observed ServiceState, found bool, managedRoot, root string) error {
	if filepath.Dir(v.ServiceFile) != root || filepath.Base(v.ServiceFile) != v.ServiceIdentity {
		return errors.New("managed OpenRC service identity is invalid")
	}
	if _, err := os.Stat(v.ServiceFile); err != nil {
		return fmt.Errorf("managed OpenRC service file is unavailable: %w", err)
	}
	if err := ensureManagedDirectory(filepath.Join(config.OpenShellGatewayDir(), "logs")); err != nil {
		return err
	}
	if err := installManagedLink(openrcServiceLink(v.ServiceIdentity), v.ServiceFile, managedRoot); err != nil {
		return err
	}
	if err := openrc.SaveSession(); err != nil {
		return fmt.Errorf("record session for the gateway service: %w", err)
	}
	// OpenRC still counts a crashed service as started and ignores `start`.
	action := "start"
	if found && observed.Loaded {
		action = "restart"
	}
	_, err := m.RunCommand(ctx, "rc-service", []string{"--user", v.ServiceIdentity, action}, nil)
	return err
}

func (s systemStateInspector) openrcServices(ctx context.Context) ([]ServiceState, error) {
	directory := openrc.InitDirectory(os.Getenv("HOME"))
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list OpenRC gateway services: %w", err)
	}
	var states []ServiceState
	for _, entry := range entries {
		identity := entry.Name()
		if !strings.HasPrefix(identity, linuxServicePrefix) {
			continue
		}
		state := ServiceState{Manager: openrcUserManager, Identity: identity, UID: os.Getuid(), ServiceFile: filepath.Join(directory, identity), Environment: map[string]string{}}
		data, err := os.ReadFile(state.ServiceFile)
		if errors.Is(err, os.ErrNotExist) {
			// A dangling link cannot be running anything OpenRC can manage.
			states = append(states, state)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read OpenRC service %s: %w", identity, err)
		}
		state.Program, state.Environment = openrc.Parse(string(data))
		_, err = s.run(ctx, "rc-service", []string{"--user", identity, "status"}, nil)
		code, ok := openrc.StatusCode(err)
		if !ok {
			return nil, fmt.Errorf("inspect OpenRC service %s: %w", identity, err)
		}
		state.Loaded = code != openrc.StatusStopped
		state.Running = code == openrc.StatusStarted || code == openrc.StatusStarting
		if pid := openrc.ChildPID(identity); state.Loaded && pid > 0 && s.ProcessAlive(pid) {
			state.PID = pid
		}
		states = append(states, state)
	}
	return states, nil
}
