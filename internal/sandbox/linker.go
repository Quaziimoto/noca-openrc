// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/sandboxcfg"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
	"github.com/NVIDIA/NOCA/internal/vm"
)

const defaultToolServerBaseHost = sandboxcfg.DefaultToolServerBaseHost

var (
	vmPolicyBinaries = []string{
		"/usr/bin/bash*",
		"/usr/bin/curl",
		"/usr/bin/node*",
		"/usr/bin/python*",
		"/usr/local/bin/codex*",
		"/usr/local/bin/noca-*",
		"/usr/local/bin/node*",
		"/usr/local/bin/python*",
		"/usr/local/bin/uvicorn*",
		"/usr/local/lib/node_modules/@openai/codex/bin/codex.js",
	}
)

type ConfigRuntime interface {
	sandboxcfg.CommandRunner
}

type Linker struct {
	// DeliverToken sets or removes the memory-backed token for a managed sandbox.
	DeliverToken     func(context.Context, Record, string) error
	ReconcileRelay   func(context.Context, Record) error
	Sandboxes        *Store
	VMs              *vm.Store
	Runtime          ConfigRuntime
	RuntimeForRecord func(Record) (ConfigRuntime, error)
}

var (
	ErrNoRegisteredVMs = errors.New("no registered VMs available")
	ErrNoAvailableVMs  = errors.New("no available VMs")
)

type Suggestion struct {
	VM             vm.Record
	PreferUnlinked bool
}

type LinkResult struct {
	Sandbox Record
	VM      vm.Record
}

type UnlinkResult struct {
	Sandbox    Record
	PreviousVM vm.Record
}

func NewLinker(sandboxes *Store, vms *vm.Store, runtime ConfigRuntime) *Linker {
	return &Linker{Sandboxes: sandboxes, VMs: vms, Runtime: runtime}
}

func (l *Linker) runtimeForRecord(record Record) (ConfigRuntime, error) {
	if err := sandboxpkg.ValidateRuntime(record.AgentRuntime); err != nil {
		return nil, err
	}
	if l.RuntimeForRecord != nil {
		return l.RuntimeForRecord(record)
	}
	if l.Runtime == nil {
		return nil, errors.New("sandbox runtime is required")
	}
	return l.Runtime, nil
}

func IsSuggestVMUnavailable(err error) bool {
	return errors.Is(err, ErrNoRegisteredVMs) || errors.Is(err, ErrNoAvailableVMs)
}

func (l *Linker) SuggestVM() (Suggestion, error) {
	vmRecords, err := l.VMs.List()
	if err != nil {
		return Suggestion{}, err
	}
	if len(vmRecords) == 0 {
		return Suggestion{}, ErrNoRegisteredVMs
	}
	sandboxRecords, err := l.Sandboxes.ListSandboxes()
	if err != nil {
		return Suggestion{}, err
	}
	linkedSandboxByVM := BuildVMLinkIndex(sandboxRecords)
	sort.Slice(vmRecords, func(i, j int) bool {
		return vmRecords[i].DisplayName < vmRecords[j].DisplayName
	})
	for _, record := range vmRecords {
		if linkedSandboxByVM[record.ID] == "" {
			return Suggestion{VM: record, PreferUnlinked: true}, nil
		}
	}
	return Suggestion{}, fmt.Errorf("%w; unlink an existing sandbox or create another VM", ErrNoAvailableVMs)
}

func (l *Linker) EnsureLinkedForTask(sandboxID string) (Record, error) {
	var record Record
	err := withSandboxPolicyLock(context.Background(), sandboxID, func() error {
		var err error
		record, err = l.ensureLinkedForTaskUnlocked(sandboxID)
		return err
	})
	return record, err
}

func (l *Linker) ensureLinkedForTaskUnlocked(sandboxID string) (Record, error) {
	record, err := l.Sandboxes.GetSandbox(sandboxID)
	if err != nil {
		return Record{}, err
	}
	if strings.TrimSpace(record.LinkedVM) == "" {
		return Record{}, fmt.Errorf("sandbox %s is not linked to a VM; run `noca sandbox link %s <vm>` before sending a task", sandboxID, sandboxID)
	}
	host := strings.TrimSpace(record.LinkedVMHost)
	if host == "" {
		return Record{}, fmt.Errorf("sandbox %s is linked to VM %s but has no VM host; run `noca sandbox link %s %s` to repair it", sandboxID, record.LinkedVM, sandboxID, record.LinkedVM)
	}
	vmRecords, err := l.VMs.Load()
	if err != nil {
		return Record{}, err
	}
	var linkedVM *vm.Record
	for _, vmRecord := range vmRecords {
		if vmRecord.ID == record.LinkedVM {
			vmCopy := vmRecord
			linkedVM = &vmCopy
			break
		}
	}
	if linkedVM == nil {
		return Record{}, fmt.Errorf("sandbox %s references VM %s, which is missing from the local VM registry; re-add the VM or relink the sandbox to another VM", sandboxID, record.LinkedVM)
	}
	runtime, err := l.runtimeForRecord(record)
	if err != nil {
		return Record{}, err
	}
	if err := l.setSandboxVMToolServers(context.Background(), runtime, record, *linkedVM); err != nil {
		return Record{}, fmt.Errorf("repair sandbox %s tool-server host for linked VM %s: %w", sandboxID, record.LinkedVM, err)
	}
	if l.ReconcileRelay != nil {
		if err := l.ReconcileRelay(context.Background(), record); err != nil {
			return Record{}, err
		}
	}
	return record, nil
}

func (l *Linker) Link(ctx context.Context, sandboxID, vmID string) (LinkResult, error) {
	var result LinkResult
	err := withSandboxPolicyLock(ctx, sandboxID, func() error {
		var err error
		result, err = l.linkUnlocked(ctx, sandboxID, vmID)
		return err
	})
	return result, err
}

func (l *Linker) linkUnlocked(ctx context.Context, sandboxID, vmID string) (LinkResult, error) {
	op, err := l.prepareLink(sandboxID, vmID)
	if err != nil {
		return LinkResult{}, err
	}
	sandboxRecord := op.oldSandbox
	sandboxRecord.LinkedVM = op.targetVM.ID
	sandboxRecord.LinkedVMHost = op.targetVM.Address
	now := time.Now()
	if strings.TrimSpace(op.oldSandbox.LinkedVM) != op.targetVM.ID || op.oldSandbox.LinkedAt.IsZero() {
		sandboxRecord.LinkedAt = now
	}
	sandboxRecord.LastRefreshAt = now
	if err := l.Sandboxes.UpsertSandbox(sandboxRecord); err != nil {
		return LinkResult{}, err
	}
	if err := l.setSandboxVMToolServers(ctx, op.runtime, op.oldSandbox, op.targetVM); err != nil {
		return LinkResult{}, joinLinkRollbackError(err, op.rollback(ctx))
	}
	if err := l.addSandboxVMPolicy(ctx, op.runtime, sandboxID, op.targetVM.Address); err != nil {
		return LinkResult{}, joinLinkRollbackError(err, op.rollback(ctx))
	}
	if l.ReconcileRelay != nil {
		if err := l.ReconcileRelay(ctx, sandboxRecord); err != nil {
			return LinkResult{}, fmt.Errorf("VM linked but relay setup failed; relink to retry: %w", err)
		}
	}
	return LinkResult{Sandbox: sandboxRecord, VM: op.targetVM}, nil
}

type linkOperation struct {
	linker     *Linker
	runtime    ConfigRuntime
	vmRecords  []vm.Record
	oldSandbox Record
	targetVM   vm.Record
}

func (l *Linker) prepareLink(sandboxID, vmID string) (linkOperation, error) {
	sandboxRecord, err := l.Sandboxes.GetSandbox(sandboxID)
	if err != nil {
		return linkOperation{}, err
	}
	runtime, err := l.runtimeForRecord(sandboxRecord)
	if err != nil {
		return linkOperation{}, err
	}
	vmRecords, err := l.VMs.Load()
	if err != nil {
		return linkOperation{}, err
	}
	sandboxRecords, err := l.Sandboxes.ListSandboxes()
	if err != nil {
		return linkOperation{}, err
	}
	targetVM, ok := findVMRecord(vmRecords, vmID)
	if !ok {
		return linkOperation{}, fmt.Errorf("vm %q was not found in the local registry", vmID)
	}
	linkedSandboxID := BuildVMLinkIndex(sandboxRecords)[targetVM.ID]
	if linkedSandboxID != "" && linkedSandboxID != sandboxID {
		return linkOperation{}, fmt.Errorf("vm %s is already linked to sandbox %s; unlink it first with 'noca sandbox unlink %s'", targetVM.DisplayName, linkedSandboxID, linkedSandboxID)
	}
	for n := range vmRecords {
		if vmRecords[n].ID == sandboxRecord.LinkedVM {
			resolved, err := l.VMs.ResolveCredentials(vmRecords[n])
			if err != nil {
				return linkOperation{}, err
			}
			vmRecords[n] = resolved
		}
	}
	return linkOperation{linker: l, runtime: runtime, vmRecords: vmRecords, oldSandbox: sandboxRecord, targetVM: targetVM}, nil
}

func findVMRecord(records []vm.Record, id string) (vm.Record, bool) {
	index := -1
	for i := range records {
		if records[i].ID == id {
			index = i
		}
	}
	if index < 0 {
		return vm.Record{}, false
	}
	return records[index], true
}

func (op linkOperation) restoreRecord() error {
	return op.linker.Sandboxes.UpsertSandbox(op.oldSandbox)
}

func (op linkOperation) rollback(ctx context.Context) error {
	runtimeErr := op.rollbackRuntime(ctx)
	if err := op.restoreRecord(); err != nil {
		return errors.Join(runtimeErr, fmt.Errorf("restore sandbox link record: %w", err))
	}
	return runtimeErr
}

func (op linkOperation) rollbackRuntime(ctx context.Context) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := op.restoreToolServers(recovery); err != nil {
		return fmt.Errorf("restore previous VM CA and service configuration: %w", err)
	}
	return nil
}

func (op linkOperation) restoreToolServers(ctx context.Context) error {
	for _, record := range op.vmRecords {
		if record.ID == op.oldSandbox.LinkedVM {
			return op.linker.setSandboxVMToolServers(ctx, op.runtime, op.oldSandbox, record)
		}
	}
	host, authHeader, authToken := oldSandboxToolServers(op.oldSandbox, op.vmRecords)
	return op.linker.setSandboxToolServers(ctx, op.runtime, op.oldSandbox, host, authHeader, authToken)
}

func joinLinkRollbackError(original, rollback error) error {
	if rollback == nil {
		return original
	}
	return errors.Join(original, fmt.Errorf("rollback sandbox link: %w", rollback))
}

func (l *Linker) Unlink(ctx context.Context, sandboxID string) (UnlinkResult, error) {
	var result UnlinkResult
	err := withSandboxPolicyLock(ctx, sandboxID, func() error {
		var err error
		result, err = l.unlinkUnlocked(ctx, sandboxID)
		return err
	})
	return result, err
}

func (l *Linker) unlinkUnlocked(ctx context.Context, sandboxID string) (UnlinkResult, error) {
	sandboxRecord, err := l.Sandboxes.GetSandbox(sandboxID)
	if err != nil {
		return UnlinkResult{}, err
	}
	runtime, err := l.runtimeForRecord(sandboxRecord)
	if err != nil {
		return UnlinkResult{}, err
	}
	if sandboxRecord.LinkedVM == "" {
		return UnlinkResult{}, fmt.Errorf("sandbox %s is not linked to a VM", sandboxID)
	}
	vmRecords, err := l.VMs.Load()
	if err != nil {
		return UnlinkResult{}, err
	}

	vmIndex := -1
	for i := range vmRecords {
		if vmRecords[i].ID == sandboxRecord.LinkedVM {
			vmIndex = i
			break
		}
	}
	if vmIndex < 0 {
		return UnlinkResult{}, fmt.Errorf("vm %q was not found in the local registry", sandboxRecord.LinkedVM)
	}

	oldSandbox := sandboxRecord
	previousVM := vmRecords[vmIndex]
	op := linkOperation{linker: l, runtime: runtime, vmRecords: vmRecords, oldSandbox: oldSandbox}

	if err := l.setSandboxToolServers(ctx, runtime, oldSandbox, defaultToolServerBaseHost, "", ""); err != nil {
		return UnlinkResult{}, joinLinkRollbackError(err, op.rollbackRuntime(ctx))
	}
	if err := l.removeSandboxVMPolicy(ctx, runtime, sandboxID, previousVM.Address); err != nil {
		return UnlinkResult{}, joinLinkRollbackError(err, op.rollbackRuntime(ctx))
	}

	// Keep the original VM and sandbox identity in the registry until cleanup
	// succeeds so an interrupted unlink can be retried, including by VM removal.
	sandboxRecord.LinkedVM = ""
	sandboxRecord.LinkedVMHost = ""
	sandboxRecord.LinkedAt = time.Time{}
	sandboxRecord.LastRefreshAt = time.Now()
	if err := l.Sandboxes.UpsertSandbox(sandboxRecord); err != nil {
		return UnlinkResult{}, fmt.Errorf("save sandbox unlink; retry unlink: %w", err)
	}

	if l.ReconcileRelay != nil {
		if err := l.ReconcileRelay(ctx, sandboxRecord); err != nil {
			return UnlinkResult{}, fmt.Errorf("VM unlinked but relay cleanup failed: %w", err)
		}
	}
	return UnlinkResult{
		Sandbox:    sandboxRecord,
		PreviousVM: previousVM,
	}, nil
}

func (l *Linker) setSandboxToolServers(ctx context.Context, runtime ConfigRuntime, record Record, host, authHeader, authToken string) error {
	caFile := ""
	if authToken != "" {
		caFile = sandboxcfg.ServiceTLSCAPath
	}
	if l.VMs.Secrets != nil {
		return sandboxcfg.SetSecureNativeServices(ctx, runtime, l.tokenDelivery(record), record.ID, host, authHeader, authToken, caFile)
	}
	return sandboxcfg.SetSandboxServices(ctx, runtime, record.ID, host, authHeader, authToken, caFile)
}

func (l *Linker) setSandboxVMToolServers(ctx context.Context, runtime ConfigRuntime, sandbox Record, record vm.Record) error {
	var resolveErr error
	record, resolveErr = l.VMs.ResolveCredentials(record)
	if resolveErr != nil {
		return resolveErr
	}

	if record.ServiceTransport != vm.ServiceTransportHTTPS {
		return fmt.Errorf("VM %s does not support the required HTTPS service transport; reinstall or re-add the VM", record.DisplayName)
	}
	authHeader, authToken := vmAuthConfig(record)
	localCAPath := vm.ServiceTLSCAPath(record.ID)
	// Generated trust material must be transferred even when the credential root
	// is inside a Git-ignored directory.
	if _, err := runtime.Run(ctx, "sandbox", "upload", sandbox.ID, localCAPath, sandboxcfg.ServiceTLSCAPath, "--no-git-ignore"); err != nil {
		return fmt.Errorf("upload service TLS CA to sandbox %s: %w", sandbox.ID, err)
	}
	if l.VMs.Secrets != nil {
		return sandboxcfg.SetSecureNativeServices(ctx, runtime, l.tokenDelivery(sandbox), sandbox.ID, record.Address, authHeader, authToken, sandboxcfg.ServiceTLSCAPath)
	}
	return sandboxcfg.SetSandboxServices(ctx, runtime, sandbox.ID, record.Address, authHeader, authToken, sandboxcfg.ServiceTLSCAPath)
}

func (l *Linker) tokenDelivery(record Record) func(context.Context, string) error {
	if l.DeliverToken == nil {
		return nil
	}
	return func(ctx context.Context, token string) error {
		return l.DeliverToken(ctx, record, token)
	}
}

func (l *Linker) addSandboxVMPolicy(ctx context.Context, runtime ConfigRuntime, sandboxID, host string) error {
	return updateVMPolicy(ctx, runtime, sandboxID, host, true)
}

func (l *Linker) removeSandboxVMPolicy(ctx context.Context, runtime ConfigRuntime, sandboxID, host string) error {
	return updateVMPolicy(ctx, runtime, sandboxID, host, false)
}

func oldSandboxBaseHost(record Record) string {
	if record.LinkedVMHost != "" {
		return record.LinkedVMHost
	}
	return defaultToolServerBaseHost
}

func oldSandboxToolServers(record Record, vmRecords []vm.Record) (string, string, string) {
	host := oldSandboxBaseHost(record)
	if host == defaultToolServerBaseHost {
		return host, "", ""
	}
	for _, vmRecord := range vmRecords {
		if vmRecord.ID == record.LinkedVM {
			authHeader, authToken := vmAuthConfig(vmRecord)
			return host, authHeader, authToken
		}
	}
	return host, "", ""
}

func vmAuthConfig(record vm.Record) (string, string) {
	authToken := strings.TrimSpace(record.ServiceAuthToken)
	if authToken == "" {
		return "", ""
	}
	return "Authorization", authToken
}
