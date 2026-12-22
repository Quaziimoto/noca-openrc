// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package managedgateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

const (
	gatewayDatabaseFilename = "openshell.db"
	systemdUserManager      = "systemd-user"
)

// Observe reports actual service state without migrating or mutating it.
func (m *Manager) Observe(ctx context.Context, v Manifest) (string, string) {
	m.defaults()
	if err := v.ValidateCompatible(); err != nil {
		return v.Lifecycle, err.Error()
	}
	databasePath := manifestDatabasePath(v)
	observed, reportLifecycle, issue := m.observeRecordedService(ctx, v, databasePath)
	if issue != "" {
		return reportLifecycle, issue
	}
	if issue := additionalServiceIssue(v, databasePath, m.UID, observed); issue != "" {
		return observed.actual, issue
	}
	if issue := m.databaseUserIssue(ctx, databasePath, observed.pid); issue != "" {
		return observed.actual, issue
	}
	if issue := m.gatewayListenerIssue(ctx, v.Port, observed.pid); issue != "" {
		return observed.actual, issue
	}
	return observed.actual, lifecycleObservationIssue(v, observed.actual)
}

type observedService struct {
	actual   string
	pid      int
	services []ServiceState
}

func manifestDatabasePath(v Manifest) string {
	if v.DatabasePath != "" {
		return v.DatabasePath
	}
	return filepath.Join(v.DataDir, gatewayDatabaseFilename)
}

func (m *Manager) observeRecordedService(ctx context.Context, v Manifest, databasePath string) (observedService, string, string) {
	if v.ServiceManager == "standalone" {
		observed, issue := m.observeStandaloneService(ctx, v, databasePath)
		return observed, observed.actual, issue
	}
	observed, issue := m.observeManagedService(ctx, v, databasePath)
	return observed, v.Lifecycle, issue
}

func (m *Manager) observeStandaloneService(ctx context.Context, v Manifest, databasePath string) (observedService, string) {
	observed := observedService{actual: LifecycleStopped}
	pid := v.ProcessID
	if pid < 1 && (v.Lifecycle == LifecycleStarting || v.Lifecycle == LifecycleDestroying) {
		candidate, found, err := m.standaloneAdoptionCandidate(ctx, v)
		if err != nil {
			return observed, err.Error()
		}
		if found {
			pid = candidate
		}
	}
	if pid > 0 && m.validateStandaloneProcess(pid, v, databasePath) == nil {
		observed.actual, observed.pid = LifecycleRunning, pid
	}
	return observed, ""
}

func (m *Manager) observeManagedService(ctx context.Context, v Manifest, databasePath string) (observedService, string) {
	observed := observedService{actual: LifecycleStopped}
	services, err := m.ServiceController.Services(ctx, v.ServiceManager, m.UID)
	if err != nil {
		return observed, fmt.Sprintf("inspect managed service: %v", err)
	}
	observed.services = services
	for _, service := range services {
		if service.Identity != v.ServiceIdentity {
			continue
		}
		if !serviceUsesManifest(service, v, databasePath, m.UID) {
			return observed, "recorded service identity is loaded with unverified executable or environment"
		}
		if service.Running {
			observed.actual, observed.pid = LifecycleRunning, service.PID
		}
		break
	}
	return observed, ""
}

func additionalServiceIssue(v Manifest, databasePath string, uid int, observed observedService) string {
	root, err := canonicalGatewayRoot(false)
	if err != nil {
		return ""
	}
	for _, service := range observed.services {
		if service.Identity != v.ServiceIdentity && (serviceUsesRoot(service, root, databasePath, uid) || serviceDefinitionInsideRoot(service, root)) {
			return fmt.Sprintf("additional managed service %s uses the gateway root", service.Identity)
		}
	}
	return ""
}

func (m *Manager) databaseUserIssue(ctx context.Context, databasePath string, observedPID int) string {
	users, err := m.ProcessInspector.DatabaseUsers(ctx, databasePath)
	if err != nil {
		return fmt.Sprintf("inspect gateway database users: %v", err)
	}
	for _, pid := range users {
		if pid != observedPID {
			return fmt.Sprintf("gateway database is also used by unverified PID %d", pid)
		}
	}
	return ""
}

func (m *Manager) gatewayListenerIssue(ctx context.Context, port, observedPID int) string {
	listeners, err := m.ProcessInspector.ListenerPIDs(ctx, port)
	if err != nil {
		return fmt.Sprintf("inspect gateway listeners: %v", err)
	}
	for _, pid := range listeners {
		if pid != observedPID {
			return fmt.Sprintf("gateway port is also used by unverified PID %d", pid)
		}
	}
	return ""
}

func lifecycleObservationIssue(v Manifest, actual string) string {
	switch v.Lifecycle {
	case LifecycleStarting:
		return fmt.Sprintf("gateway start is incomplete; managed service is %s", actual)
	case LifecycleStopping:
		return fmt.Sprintf("gateway stop is incomplete; managed service is %s", actual)
	case LifecycleDestroying:
		return fmt.Sprintf("gateway destruction is incomplete at %s stage; managed service is %s", v.DestroyStage, actual)
	case LifecycleProvisioning:
		return fmt.Sprintf("gateway provisioning is incomplete; managed service is %s", actual)
	default:
		if actual != v.Lifecycle {
			return fmt.Sprintf("manifest lifecycle is %s but the managed service is %s", v.Lifecycle, actual)
		}
	}
	return ""
}

// Prepare verifies that every process using
// the managed database belongs to the one recorded NOCA gateway. It may be
// called repeatedly under the caller's gateway mutation lock.
func (m *Manager) Prepare(ctx context.Context, v *Manifest) error {
	m.defaults()
	if v == nil {
		return errors.New("gateway manifest is required")
	}
	if err := v.ValidateCompatible(); err != nil {
		return err
	}
	return m.reconcileExclusive(ctx, v)
}

// PreflightNew fails before provisioning files when stale or foreign service
// state exists without a recoverable manifest.
func (m *Manager) PreflightNew(ctx context.Context, port int) error {
	m.defaults()
	if operation, err := LoadDestroyOperation(); err == nil {
		return fmt.Errorf("gateway destruction for %q is incomplete at the state stage; rerun `noca gateway destroy`", operation.Name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect gateway destroy operation: %w", err)
	}
	root, err := canonicalGatewayRoot(true)
	if err != nil {
		return err
	}
	databasePath := filepath.Join(root, "data", gatewayDatabaseFilename)
	manager := m.platformServiceManager()
	services, err := m.ServiceController.Services(ctx, manager, m.UID)
	if err != nil {
		return err
	}
	users, err := m.ProcessInspector.DatabaseUsers(ctx, databasePath)
	if err != nil {
		return err
	}
	for _, service := range services {
		if !serviceUsesRoot(service, root, databasePath, m.UID) {
			continue
		}
		return fmt.Errorf("service %q uses the managed gateway root but no manifest establishes its ownership; no gateway files were changed", service.Identity)
	}
	for _, pid := range users {
		return fmt.Errorf("gateway database %s is used by unverifiable PID %d; no second gateway was started", databasePath, pid)
	}
	listeners, err := m.ProcessInspector.ListenerPIDs(ctx, port)
	if err != nil {
		return err
	}
	for _, pid := range listeners {
		return fmt.Errorf("gateway port %d is used by unverifiable PID %d; no second gateway was started", port, pid)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("managed gateway state exists at %s without a manifest; no files were changed", root)
	}
	return nil
}

func (m *Manager) platformServiceManager() string {
	if m.GOOS == "darwin" {
		return "launchd"
	}
	return m.linuxServiceManager()
}

func (m *Manager) linuxServiceManager() string {
	if m.GOOS == "linux" && openrc.Available() {
		return openrcUserManager
	}
	return systemdUserManager
}

func (m *Manager) reconcileExclusive(ctx context.Context, v *Manifest) error {
	services, err := m.ServiceController.Services(ctx, serviceInspectionManager(*v), m.UID)
	if err != nil {
		return err
	}
	_, err = m.verifyDatabaseOwnership(ctx, *v, services, v.DatabasePath)
	return err
}

func serviceInspectionManager(v Manifest) string {
	if v.ServiceManager == "standalone" {
		return systemdUserManager
	}
	return v.ServiceManager
}

func (m *Manager) observedCurrentService(ctx context.Context, v Manifest) (ServiceState, bool, error) {
	if v.ServiceManager == "standalone" {
		if v.ProcessID < 1 {
			return ServiceState{}, false, nil
		}
		if err := m.validateStandaloneProcess(v.ProcessID, v, v.DatabasePath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ServiceState{}, false, nil
			}
			return ServiceState{}, false, err
		}
		return ServiceState{Manager: "standalone", Identity: v.ServiceIdentity, UID: m.UID, Loaded: true, Running: true, PID: v.ProcessID, Program: v.GatewayBinary, Environment: expectedServiceEnvironment(v, v.DatabasePath)}, true, nil
	}
	services, err := m.ServiceController.Services(ctx, v.ServiceManager, m.UID)
	if err != nil {
		return ServiceState{}, false, err
	}
	for _, service := range services {
		if service.Identity != v.ServiceIdentity {
			continue
		}
		if !serviceUsesManifest(service, v, v.DatabasePath, m.UID) {
			return ServiceState{}, false, fmt.Errorf("service identity %s is loaded with unverified executable or environment", service.Identity)
		}
		return service, true, nil
	}
	return ServiceState{}, false, nil
}

func (m *Manager) verifyDatabaseOwnership(ctx context.Context, v Manifest, services []ServiceState, databasePath string) ([]ServiceState, error) {
	users, err := m.ProcessInspector.DatabaseUsers(ctx, databasePath)
	if err != nil {
		return nil, err
	}
	userSet := pidSet(users)
	verified, verifiedByPID, err := m.verifiedDatabaseServices(v, services, databasePath)
	if err != nil {
		return nil, err
	}
	verified, verifiedByPID = m.addVerifiedStandalone(v, databasePath, verified, verifiedByPID)
	if err := verifyOwnedPIDSet(userSet, verifiedByPID, func(pid int) error {
		return fmt.Errorf("gateway database %s is used by unverifiable PID %d; no managed service was changed", databasePath, pid)
	}); err != nil {
		return nil, err
	}
	listeners, err := m.ProcessInspector.ListenerPIDs(ctx, v.Port)
	if err != nil {
		return nil, err
	}
	if err := verifyOwnedPIDs(listeners, verifiedByPID, func(pid int) error {
		return fmt.Errorf("gateway port %d is used by unverifiable PID %d; no managed service was changed", v.Port, pid)
	}); err != nil {
		return nil, err
	}
	return verified, nil
}

func (m *Manager) verifiedDatabaseServices(v Manifest, services []ServiceState, databasePath string) ([]ServiceState, map[int]ServiceState, error) {
	verifiedByPID := map[int]ServiceState{}
	var verified []ServiceState
	for _, service := range services {
		root := mustCanonicalGatewayRoot()
		usesManagedState := serviceUsesRoot(service, root, databasePath, m.UID) || serviceDefinitionInsideRoot(service, root)
		if usesManagedState && !serviceUsesManifest(service, v, databasePath, m.UID) {
			return nil, nil, fmt.Errorf("service %q uses the managed gateway root but its ownership is unverifiable; no managed service was changed", service.Identity)
		}
		if !serviceUsesManifest(service, v, databasePath, m.UID) {
			continue
		}
		if service.Identity != v.ServiceIdentity {
			continue
		}
		verified = append(verified, service)
		if service.PID > 0 {
			verifiedByPID[service.PID] = service
		}
	}
	return verified, verifiedByPID, nil
}

func (m *Manager) addVerifiedStandalone(v Manifest, databasePath string, verified []ServiceState, verifiedByPID map[int]ServiceState) ([]ServiceState, map[int]ServiceState) {
	if v.ServiceManager == "standalone" && v.ProcessID > 0 {
		if err := m.validateStandaloneProcess(v.ProcessID, v, databasePath); err == nil {
			state := ServiceState{Manager: "standalone", Identity: v.ServiceIdentity, UID: m.UID, Loaded: true, Running: true, PID: v.ProcessID, Program: v.GatewayBinary, Environment: expectedServiceEnvironment(v, databasePath)}
			verified = append(verified, state)
			verifiedByPID[v.ProcessID] = state
		}
	}

	return verified, verifiedByPID
}

func verifyOwnedPIDs(pids []int, verifiedByPID map[int]ServiceState, unverifiedError func(int) error) error {
	for _, pid := range pids {
		if _, ok := verifiedByPID[pid]; !ok {
			return unverifiedError(pid)
		}
	}
	return nil
}

func pidSet(pids []int) map[int]struct{} {
	result := make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		result[pid] = struct{}{}
	}
	return result
}

func verifyOwnedPIDSet(pids map[int]struct{}, verifiedByPID map[int]ServiceState, unverifiedError func(int) error) error {
	for pid := range pids {
		if _, ok := verifiedByPID[pid]; !ok {
			return unverifiedError(pid)
		}
	}
	return nil
}

func (m *Manager) validateStandaloneProcess(pid int, v Manifest, databasePath string) error {
	process, err := m.ProcessInspector.Process(pid)
	if err != nil {
		return err
	}
	if process.UID != m.UID || !sameExecutable(process.Executable, v.GatewayBinary) {
		return errors.New("standalone gateway process UID or executable does not match the manifest")
	}
	for key, value := range expectedServiceEnvironment(v, databasePath) {
		if process.Environment[key] != value {
			return fmt.Errorf("standalone gateway process environment %s does not match the manifest", key)
		}
	}
	return nil
}

func serviceUsesManifest(service ServiceState, v Manifest, databasePath string, uid int) bool {
	if service.Manager != v.ServiceManager && (v.ServiceManager != "standalone" || service.Manager != systemdUserManager) {
		return false
	}
	if service.UID != uid {
		return false
	}
	if service.Identity != v.ServiceIdentity {
		return false
	}
	if !sameExecutable(service.Program, v.GatewayBinary) {
		return false
	}
	return serviceEnvironmentMatches(service, v, databasePath) && serviceDefinitionMatchesManifest(service, v)
}

func serviceEnvironmentMatches(service ServiceState, v Manifest, databasePath string) bool {
	for key, value := range expectedServiceEnvironment(v, databasePath) {
		if service.Environment[key] != value {
			return false
		}
	}
	return true
}

func serviceDefinitionMatchesManifest(service ServiceState, v Manifest) bool {
	if service.Manager == "standalone" {
		return true
	}
	if service.Identity != v.ServiceIdentity {
		return serviceDefinitionInsideRoot(service, mustCanonicalGatewayRoot())
	}
	observed, err := canonicalPath(service.ServiceFile)
	if err != nil {
		return false
	}
	expected, err := canonicalPath(v.ServiceFile)
	return err == nil && observed == expected
}

func serviceUsesRoot(service ServiceState, root, databasePath string, uid int) bool {
	configPath := service.Environment["OPENSHELL_GATEWAY_CONFIG"]
	databaseURL := service.Environment["OPENSHELL_DB_URL"]
	return service.UID == uid && containedPath(root, configPath) && databaseURL == "sqlite:"+databasePath
}

func serviceDefinitionInsideRoot(service ServiceState, root string) bool {
	if service.ServiceFile == "" {
		return false
	}
	resolved, err := canonicalPath(service.ServiceFile)
	return err == nil && containedPath(root, resolved)
}

func mustCanonicalGatewayRoot() string {
	root, _ := canonicalGatewayRoot(false)
	return root
}

func expectedServiceEnvironment(v Manifest, databasePath string) map[string]string {
	return map[string]string{
		"DOCKER_HOST":              v.DockerHost,
		"OPENSHELL_GATEWAY_CONFIG": v.ConfigPath,
		"OPENSHELL_BIND_ADDRESS":   wildcardIPv4Address,
		"OPENSHELL_SERVER_PORT":    strconv.Itoa(v.Port),
		"OPENSHELL_DB_URL":         "sqlite:" + databasePath,
	}
}

func sameExecutable(observed, expected string) bool {
	if observed == "" || expected == "" {
		return false
	}
	observedReal, observedErr := filepath.EvalSymlinks(observed)
	expectedReal, expectedErr := filepath.EvalSymlinks(expected)
	if observedErr == nil && expectedErr == nil {
		return observedReal == expectedReal
	}
	return filepath.Clean(observed) == filepath.Clean(expected)
}

func (m *Manager) stopObservedService(ctx context.Context, service ServiceState, databasePath string, port int, allowedDatabaseUsers map[int]struct{}) error {
	if err := m.stopObservedServiceProcess(ctx, service); err != nil {
		return err
	}
	deadline := time.Now().Add(m.StopTimeout)
	for {
		released, err := m.observedServiceReleased(ctx, service, databasePath, port, allowedDatabaseUsers)
		if err != nil {
			return err
		}
		if released {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service %s did not release PID, port, and database within %s", service.Identity, m.StopTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(m.PollInterval):
		}
	}
}

func (m *Manager) stopObservedServiceProcess(ctx context.Context, service ServiceState) error {
	if !service.Running && !service.Loaded {
		return nil
	}
	switch service.Manager {
	case "launchd":
		_, err := m.RunCommand(ctx, "launchctl", []string{"bootout", "gui/" + strconv.Itoa(m.UID) + "/" + service.Identity}, nil)
		return err
	case systemdUserManager:
		_, err := m.RunCommand(ctx, "systemctl", []string{"--user", "disable", "--now", service.Identity}, nil)
		return err
	case openrcUserManager:
		_, err := m.RunCommand(ctx, "rc-service", []string{"--user", service.Identity, "stop"}, nil)
		return err
	case "standalone":
		if service.PID < 1 {
			return errors.New("standalone service has no process ID")
		}
		return m.terminateStandaloneProcess(service.PID)
	default:
		return fmt.Errorf("unknown service manager %q", service.Manager)
	}
}

func (m *Manager) observedServiceReleased(ctx context.Context, service ServiceState, databasePath string, port int, allowedDatabaseUsers map[int]struct{}) (bool, error) {
	alive := service.PID > 0 && m.ProcessInspector.ProcessAlive(service.PID)
	users, err := m.ProcessInspector.DatabaseUsers(ctx, databasePath)
	if err != nil {
		return false, err
	}
	listeners, err := m.ProcessInspector.ListenerPIDs(ctx, port)
	if err != nil {
		return false, err
	}
	loaded := m.serviceLoaded(ctx, service.Manager, service.Identity)
	// The ownership preflight occurs before service mutation. Require the
	// stopped PID to release the database and reject every user that was not
	// explicitly verified before mutation. Lifecycle reconciliation may stop
	// several verified services sequentially, so those peers remain allowed.
	return !alive && databaseReleasedByService(users, service.PID, allowedDatabaseUsers) && !loaded && len(listeners) == 0, nil
}

func databaseReleasedByService(users []int, stoppedPID int, allowed map[int]struct{}) bool {
	for _, pid := range users {
		if pid == stoppedPID {
			return false
		}
		if _, ok := allowed[pid]; !ok {
			return false
		}
	}
	return true
}

func (m *Manager) serviceLoaded(ctx context.Context, manager, identity string) bool {
	inspectionManager := manager
	if manager == "standalone" {
		return false
	}
	services, err := m.ServiceController.Services(ctx, inspectionManager, m.UID)
	if err != nil {
		return true
	}
	for _, service := range services {
		if service.Identity == identity && service.Loaded {
			return true
		}
	}
	return false
}

func removeManagedLink(path, root string) error {
	target, err := os.Readlink(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("refuse to remove non-symlink service entry %s", path)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	if !containedPath(root, target) {
		return fmt.Errorf("refuse to remove service link %s outside managed root", path)
	}
	return os.Remove(path)
}

func installManagedLink(path, target, root string) error {
	if !containedPath(root, target) {
		return fmt.Errorf("service definition %s is outside managed root", target)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	current, err := os.Readlink(path)
	if err == nil {
		if !filepath.IsAbs(current) {
			current = filepath.Join(filepath.Dir(path), current)
		}
		if filepath.Clean(current) == filepath.Clean(target) {
			return nil
		}
		if !containedPath(root, current) {
			return fmt.Errorf("refuse to replace service link %s outside managed root", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("refuse to replace non-symlink service entry %s", path)
	}
	return os.Symlink(target, path)
}

func containedPath(root, path string) bool {
	if root == "" || path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func formatPIDs(values []int) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value)
	}
	return strings.Join(parts, ", ")
}
