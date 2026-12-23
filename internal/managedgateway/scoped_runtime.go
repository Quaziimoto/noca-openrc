// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/NVIDIA/NOCA/internal/openshell"
)

// ScopedCommandRunner is the common OpenShell command surface wrapped by a managed
// gateway scope.
type ScopedCommandRunner interface {
	Run(context.Context, ...string) (openshell.Result, error)
}

type binaryEnsurer interface {
	EnsureBinary(context.Context) (string, error)
}

type compatibilityProvider interface {
	CurrentCompatibility() openshell.Compatibility
}

// ScopedRuntime forces every command through one managed gateway and,
// optionally, one workspace.
type ScopedRuntime struct {
	base      ScopedCommandRunner
	name      string
	endpoint  string
	workspace string
}

func NewScopedRuntime(base ScopedCommandRunner, manifest Manifest, workspace string) (*ScopedRuntime, error) {
	if base == nil {
		return nil, errors.New("managed gateway runtime is required")
	}
	name := strings.TrimSpace(manifest.Name)
	endpoint := strings.TrimSpace(manifest.Endpoint)
	if name == "" || endpoint == "" {
		return nil, errors.New("managed gateway identity is incomplete")
	}
	return &ScopedRuntime{base: base, name: name, endpoint: endpoint, workspace: defaultWorkspace(workspace)}, nil
}

func (r *ScopedRuntime) ManagedGatewayIdentity() (string, string) {
	return r.name, r.endpoint
}

func (r *ScopedRuntime) CurrentCompatibility() openshell.Compatibility {
	if runtime, ok := r.base.(compatibilityProvider); ok {
		return runtime.CurrentCompatibility()
	}
	return openshell.Compatibility{}
}

func (r *ScopedRuntime) EnsureBinary(ctx context.Context) (string, error) {
	if runtime, ok := r.base.(binaryEnsurer); ok {
		return runtime.EnsureBinary(ctx)
	}
	return "", errors.New("managed OpenShell runtime cannot ensure its binary")
}

func (r *ScopedRuntime) Run(ctx context.Context, args ...string) (openshell.Result, error) {
	scoped, err := r.bindArgs(args)
	if err != nil {
		return openshell.Result{}, err
	}
	return r.base.Run(ctx, scoped...)
}

// RunWithInput keeps private stdin delivery bound to the same gateway and
// workspace as ordinary commands. A runtime without streaming support fails.
func (r *ScopedRuntime) RunWithInput(ctx context.Context, input io.Reader, args ...string) (openshell.Result, error) {
	scoped, err := r.bindArgs(args)
	if err != nil {
		return openshell.Result{}, err
	}
	runtime, ok := r.base.(interface {
		RunWithInput(context.Context, io.Reader, ...string) (openshell.Result, error)
	})
	if !ok {
		return openshell.Result{}, errors.New("managed OpenShell runtime does not support private stdin delivery")
	}
	return runtime.RunWithInput(ctx, input, scoped...)
}

// Stream keeps a long-running command bound to the same gateway and workspace.
func (r *ScopedRuntime) Stream(ctx context.Context, input io.Reader, output, diagnostics io.Writer, args ...string) error {
	scoped, err := r.bindArgs(args)
	if err != nil {
		return err
	}
	runtime, ok := r.base.(interface {
		Stream(context.Context, io.Reader, io.Writer, io.Writer, ...string) error
	})
	if !ok {
		return errors.New("managed OpenShell runtime cannot keep a command open")
	}
	return runtime.Stream(ctx, input, output, diagnostics, scoped...)
}

// RunQuiet preserves gateway/workspace binding while capturing polling output.
func (r *ScopedRuntime) RunQuiet(ctx context.Context, args ...string) (openshell.Result, error) {
	scoped, err := r.bindArgs(args)
	if err != nil {
		return openshell.Result{}, err
	}
	if quiet, ok := r.base.(interface {
		RunQuiet(context.Context, ...string) (openshell.Result, error)
	}); ok {
		return quiet.RunQuiet(ctx, scoped...)
	}
	return r.base.Run(ctx, scoped...)
}

func (r *ScopedRuntime) bindArgs(args []string) ([]string, error) {
	scope, remaining, err := parseCommandScope(args)
	if err != nil {
		return nil, err
	}
	if scope.hasGatewayName != scope.hasGatewayEndpoint {
		return nil, errors.New("OpenShell command contains an incomplete gateway scope")
	}
	if scope.hasGatewayName && (scope.gatewayName != r.name || scope.gatewayEndpoint != r.endpoint) {
		return nil, errors.New("OpenShell command gateway scope conflicts with the managed manifest")
	}
	if r.workspace != "" && scope.hasWorkspace && scope.workspace != r.workspace {
		return nil, errors.New("OpenShell command workspace conflicts with the managed sandbox record")
	}
	if r.workspace != "" {
		scope.workspace, scope.hasWorkspace = r.workspace, true
	}

	bound := make([]string, 0, len(remaining)+6)
	bound = append(bound, "--gateway", r.name, "--gateway-endpoint", r.endpoint)
	if scope.hasWorkspace {
		bound = append(bound, "--workspace", scope.workspace)
	}
	bound = append(bound, remaining...)
	return bound, nil
}

type commandScope struct {
	gatewayName        string
	gatewayEndpoint    string
	workspace          string
	hasGatewayName     bool
	hasGatewayEndpoint bool
	hasWorkspace       bool
}

func parseCommandScope(args []string) (commandScope, []string, error) {
	scope := commandScope{}
	remaining := make([]string, 0, len(args))
	for idx := 0; idx < len(args); idx++ {
		arg := args[idx]
		// Everything after -- belongs to the workload command, not OpenShell.
		if arg == "--" {
			remaining = append(remaining, args[idx:]...)
			break
		}
		if !isScopeFlag(arg) {
			remaining = append(remaining, arg)
			continue
		}
		flag, value, consumesNext, err := scopeFlagValue(args, idx)
		if err != nil {
			return commandScope{}, nil, err
		}
		if err := scope.add(flag, value); err != nil {
			return commandScope{}, nil, err
		}
		if consumesNext {
			idx++
		}
	}
	return scope, remaining, nil
}

func isScopeFlag(value string) bool {
	flag, _, _ := strings.Cut(value, "=")
	return flag == "--gateway" || flag == "--gateway-endpoint" || flag == "--workspace"
}

func scopeFlagValue(args []string, index int) (string, string, bool, error) {
	flag, inlineValue, inline := strings.Cut(args[index], "=")
	if inline {
		value := strings.TrimSpace(inlineValue)
		if value == "" {
			return "", "", false, fmt.Errorf("%s requires a non-empty value", flag)
		}
		return flag, value, false, nil
	}
	if index+1 >= len(args) {
		return "", "", false, fmt.Errorf("%s requires a value", flag)
	}
	value := strings.TrimSpace(args[index+1])
	if value == "" {
		return "", "", false, fmt.Errorf("%s requires a non-empty value", flag)
	}
	return flag, value, true, nil
}

func (s *commandScope) add(flag, value string) error {
	switch flag {
	case "--gateway":
		if s.hasGatewayName && s.gatewayName != value {
			return errors.New("OpenShell command contains conflicting gateway names")
		}
		s.gatewayName, s.hasGatewayName = value, true
	case "--gateway-endpoint":
		if s.hasGatewayEndpoint && s.gatewayEndpoint != value {
			return errors.New("OpenShell command contains conflicting gateway endpoints")
		}
		s.gatewayEndpoint, s.hasGatewayEndpoint = value, true
	case "--workspace":
		if s.hasWorkspace && s.workspace != value {
			return errors.New("OpenShell command contains conflicting workspaces")
		}
		s.workspace, s.hasWorkspace = value, true
	}
	return nil
}

// BoundRuntime preserves the full OpenShell runtime surface while forcing all
// commands and sandbox creation through a managed gateway scope.
type BoundRuntime struct {
	base     *openshell.Runtime
	scoped   *ScopedRuntime
	manifest Manifest
}

func NewBoundRuntime(base *openshell.Runtime, manifest Manifest, workspace string) (*BoundRuntime, error) {
	scoped, err := NewScopedRuntime(base, manifest, workspace)
	if err != nil {
		return nil, err
	}
	return &BoundRuntime{base: base, scoped: scoped, manifest: manifest}, nil
}

func (r *BoundRuntime) ManagedGatewayIdentity() (string, string) {
	return r.scoped.ManagedGatewayIdentity()
}

func (r *BoundRuntime) ForWorkspace(workspace string) (*ScopedRuntime, error) {
	return NewScopedRuntime(r.base, r.manifest, workspace)
}

func (r *BoundRuntime) CurrentCompatibility() openshell.Compatibility {
	return r.base.CurrentCompatibility()
}

func (r *BoundRuntime) EnsureBinary(ctx context.Context) (string, error) {
	return r.base.EnsureBinary(ctx)
}

func (r *BoundRuntime) EnsureGatewayBinary(ctx context.Context) (string, error) {
	return r.base.EnsureGatewayBinary(ctx)
}

func (r *BoundRuntime) EnsureSandboxBinary(ctx context.Context, architecture string) (string, error) {
	return r.base.EnsureSandboxBinary(ctx, architecture)
}

func (r *BoundRuntime) Run(ctx context.Context, args ...string) (openshell.Result, error) {
	return r.scoped.Run(ctx, args...)
}

func (r *BoundRuntime) RunWithInput(ctx context.Context, input io.Reader, args ...string) (openshell.Result, error) {
	return r.scoped.RunWithInput(ctx, input, args...)
}

func (r *BoundRuntime) Stream(ctx context.Context, input io.Reader, output, diagnostics io.Writer, args ...string) error {
	return r.scoped.Stream(ctx, input, output, diagnostics, args...)
}

func (r *BoundRuntime) RunQuiet(ctx context.Context, args ...string) (openshell.Result, error) {
	return r.scoped.RunQuiet(ctx, args...)
}

func (r *BoundRuntime) CreateSandboxOwnedWithEnv(ctx context.Context, id, packagePath string, env, labels map[string]string) (openshell.Result, error) {
	name, endpoint := r.scoped.ManagedGatewayIdentity()
	workspace := r.scoped.workspace
	if workspace == "" {
		workspace = "default"
	}
	buildEnv := make(map[string]string, len(env)+1)
	for key, value := range env {
		buildEnv[key] = value
	}
	buildEnv["DOCKER_HOST"] = r.manifest.DockerHost
	return r.base.CreateSandboxOwnedAtGatewayWithEnv(ctx, name, endpoint, workspace, id, packagePath, buildEnv, labels)
}

func defaultWorkspace(value string) string {
	if strings.TrimSpace(value) == "" {
		return "default"
	}
	return strings.TrimSpace(value)
}
