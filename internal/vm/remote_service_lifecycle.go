// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/NVIDIA/NOCA/internal/openrc"
)

type lifecycleSSHOperation func(context.Context, RemoteServiceInstaller, sshClient, string) (ServiceLifecycleStatus, error)

func (i RemoteServiceInstaller) ObserveServices(ctx context.Context, opts ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return i.runServiceLifecycle(ctx, opts, false, func(ctx context.Context, i RemoteServiceInstaller, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
		return i.observeServices(ctx, client, opts.Platform, stageDir)
	})
}

func (i RemoteServiceInstaller) StartServices(ctx context.Context, opts ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return i.runServiceLifecycle(ctx, opts, true, func(ctx context.Context, i RemoteServiceInstaller, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
		return i.startServicesLocked(ctx, client, opts, stageDir)
	})
}
func (i RemoteServiceInstaller) startServicesLocked(ctx context.Context, client sshClient, opts ServiceLifecycleOptions, stageDir string) (ServiceLifecycleStatus, error) {
	before, err := i.observeServices(ctx, client, opts.Platform, stageDir)
	if err != nil {
		return ServiceLifecycleStatus{}, err
	}
	if before.State == ServiceStateRunning || (isMacOSServicePlatform(opts.Platform) && before.State == ServiceStateDegraded) {
		if opts.Platform == "windows" {
			_, err := i.runCommand()(ctx, client, windowsScheduledTaskClearRetryCommand(stageDir, windowsScheduledTaskName(stageVersion(stageDir))))
			return before, err
		}
		return before, nil
	}
	if before.State == ServiceStateConflict {
		return before, fmt.Errorf("refusing to start NOCA services while required ports are owned by another executable")
	}
	if err := i.preflightServiceStart(ctx, client, opts.Platform, stageDir); err != nil {
		return before, err
	}
	if before.State != ServiceStateStopped {
		if err := i.stopServices(ctx, client, opts.Platform, stageDir); err != nil {
			return before, err
		}
	}

	return i.launchServicesLocked(ctx, client, opts, stageDir, before)
}

func (i RemoteServiceInstaller) launchServicesLocked(ctx context.Context, client sshClient, opts ServiceLifecycleOptions, stageDir string, before ServiceLifecycleStatus) (ServiceLifecycleStatus, error) {
	startCommand, verifyCommand := linuxServiceLifecycleStartCommand(stageDir), linuxServiceLifecycleVerifyCommand(stageDir)
	if isMacOSServicePlatform(opts.Platform) {
		startCommand, verifyCommand = macOSServiceCommand(stageDir, "start"), macOSServiceCommand(stageDir, "status")
	}
	windowsTaskName := ""
	if strings.TrimSpace(opts.Platform) == "windows" {
		if err := i.writeWindowsLaunchFiles(ctx, client, stageDir, windowsScheduledTaskName(stageVersion(stageDir))); err != nil {
			return before, err
		}
		windowsTaskName = windowsScheduledTaskName(stageVersion(stageDir))
		startCommand = windowsScheduledTaskStartCommand(stageDir, windowsTaskName)
		verifyCommand = windowsServiceVerifyCommand(stageDir)
	}
	if i.openrc {
		if err := openrc.SaveSession(); err != nil {
			return before, fmt.Errorf("record session for controller services: %w", err)
		}
		startCommand = openrcServiceCommand(stageDir, "restart")
	}
	output, err := i.runCommand()(ctx, client, startCommand)
	if err != nil {
		return ServiceLifecycleStatus{}, remoteServiceCommandError("start NOCA services", stageDir, err, "launch", output)
	}
	output, err = i.runCommand()(ctx, client, verifyCommand)
	if err != nil {
		verifyErr := remoteServiceCommandError("verify started NOCA services", stageDir, err, "verify", output)
		return i.observeAfterServiceFailure(ctx, client, opts.Platform, stageDir, verifyErr)
	}
	if windowsTaskName != "" {
		output, err = i.runCommand()(ctx, client, windowsScheduledTaskClearRetryCommand(stageDir, windowsTaskName))
		if err != nil {
			cleanupErr := remoteServiceCommandError("clear successful Windows service retry", stageDir, err, "cleanup", output)
			return i.observeAfterServiceFailure(ctx, client, opts.Platform, stageDir, cleanupErr)
		}
	}
	after, err := i.observeServices(ctx, client, opts.Platform, stageDir)
	if err != nil {
		return ServiceLifecycleStatus{}, err
	}
	if after.State != ServiceStateRunning && (!isMacOSServicePlatform(opts.Platform) || after.State != ServiceStateDegraded) {
		return after, fmt.Errorf("NOCA services started but observed state is %s", after.State)
	}
	return after, nil
}

func (i RemoteServiceInstaller) StopServices(ctx context.Context, opts ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return i.runServiceLifecycle(ctx, opts, true, func(ctx context.Context, i RemoteServiceInstaller, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
		return i.stopServicesLocked(ctx, client, opts, stageDir)
	})
}
func (i RemoteServiceInstaller) stopServicesLocked(ctx context.Context, client sshClient, opts ServiceLifecycleOptions, stageDir string) (ServiceLifecycleStatus, error) {
	before, err := i.observeServices(ctx, client, opts.Platform, stageDir)
	if err != nil {
		return ServiceLifecycleStatus{}, err
	}
	if before.State == ServiceStateConflict {
		return before, fmt.Errorf("refusing to stop NOCA services because a required port is owned by another executable")
	}
	if err := i.stopServices(ctx, client, opts.Platform, stageDir); err != nil {
		return before, err
	}
	after, err := i.observeServices(ctx, client, opts.Platform, stageDir)
	if err != nil {
		return ServiceLifecycleStatus{}, err
	}
	if after.State != ServiceStateStopped {
		return after, fmt.Errorf("NOCA services stop completed but observed state is %s", after.State)
	}
	return after, nil
}
func (i RemoteServiceInstaller) RestartServices(ctx context.Context, opts ServiceLifecycleOptions) (ServiceLifecycleStatus, error) {
	return i.runServiceLifecycle(ctx, opts, true, func(ctx context.Context, i RemoteServiceInstaller, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
		if err := i.preflightServiceStart(ctx, client, opts.Platform, stageDir); err != nil {
			return ServiceLifecycleStatus{}, err
		}
		stopped, err := i.stopServicesLocked(ctx, client, opts, stageDir)
		if err != nil {
			return stopped, err
		}
		return i.startServicesLocked(ctx, client, opts, stageDir)
	})
}

func (i RemoteServiceInstaller) runServiceLifecycle(ctx context.Context, opts ServiceLifecycleOptions, mutate bool, operation lifecycleSSHOperation) (ServiceLifecycleStatus, error) {
	if opts.Connection.Local {
		i = i.withLocalTransport()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	platform := strings.TrimSpace(opts.Platform)
	if platform != "windows" && !isLinuxServicePlatform(platform) && !isMacOSServicePlatform(platform) {
		err := fmt.Errorf("service lifecycle control is not supported for platform %q", platform)
		return ServiceLifecycleStatus{Platform: platform, State: ServiceStateError, Services: []ServiceProcessStatus{}, Error: err.Error()}, err
	}
	client, err := i.connect(ctx, opts.Connection)
	if err != nil {
		err = fmt.Errorf("connect for service lifecycle operation: %w", err)
		return ServiceLifecycleStatus{Platform: platform, State: ServiceStateUnreachable, Services: []ServiceProcessStatus{}, Error: err.Error()}, err
	}
	defer func() { _ = client.Close() }()
	if mutate {
		var release func()
		i, release, err = i.lockServices(ctx, client, platform)
		if err != nil {
			return ServiceLifecycleStatus{Platform: platform, State: ServiceStateError, Services: []ServiceProcessStatus{}, Error: err.Error()}, err
		}
		defer release()
	}
	stageDir, err := i.existingServiceStage(ctx, client, platform)
	if err != nil {
		return ServiceLifecycleStatus{Platform: platform, State: ServiceStateError, Services: []ServiceProcessStatus{}, Error: err.Error()}, err
	}
	i, err = i.prepareLifecycleCredentials(ctx, client, opts, platform, stageDir)
	if err != nil {
		return ServiceLifecycleStatus{Platform: platform, ActiveStage: stageDir, Version: stageVersion(stageDir), State: ServiceStateError, Services: []ServiceProcessStatus{}, Error: err.Error()}, err
	}
	status, err := operation(ctx, i, client, stageDir)
	status.Platform = platform
	status.ActiveStage = stageDir
	status.Version = stageVersion(stageDir)
	if err != nil {
		if status.State == "" {
			status.State = ServiceStateError
		}
		if status.Services == nil {
			status.Services = []ServiceProcessStatus{}
		}
		status.Error = err.Error()
	}
	return status, err
}

func isLinuxServicePlatform(platform string) bool {
	platform = strings.TrimSpace(platform)
	return platform == linuxX8664ServicePlatform || platform == linuxARM64ServicePlatform
}

func (i RemoteServiceInstaller) observeServices(ctx context.Context, client sshClient, platform, stageDir string) (ServiceLifecycleStatus, error) {
	if isMacOSServicePlatform(platform) {
		return i.observeMacOSServices(ctx, client, stageDir)
	}
	if strings.TrimSpace(platform) == "windows" {
		return i.observeWindowsServices(ctx, client, stageDir)
	}
	return i.observeLinuxServices(ctx, client, stageDir)
}

func (i RemoteServiceInstaller) stopServices(ctx context.Context, client sshClient, platform, stageDir string) error {
	if isMacOSServicePlatform(platform) {
		return i.stopMacOSServices(ctx, client, stageDir)
	}
	if strings.TrimSpace(platform) == "windows" {
		return i.stopWindowsServices(ctx, client, stageDir)
	}
	return i.stopLinuxServices(ctx, client, stageDir)
}

func (i RemoteServiceInstaller) observeWindowsServices(ctx context.Context, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
	output, err := i.runCommand()(ctx, client, windowsServiceObservationCommand(stageDir))
	if err != nil {
		return ServiceLifecycleStatus{}, remoteServiceCommandError("observe NOCA services", stageDir, err, "status", output)
	}
	var status ServiceLifecycleStatus
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &status); err != nil {
		return ServiceLifecycleStatus{}, fmt.Errorf("decode NOCA service status: %w; output: %s", err, strings.TrimSpace(output))
	}
	if status.State == "" || len(status.Services) != 3 {
		return ServiceLifecycleStatus{}, fmt.Errorf("decode NOCA service status: expected aggregate state and three services")
	}
	return status, nil
}

func (i RemoteServiceInstaller) stopWindowsServices(ctx context.Context, client sshClient, stageDir string) error {
	output, err := i.runCommand()(ctx, client, windowsServiceStopCommand(stageDir, windowsScheduledTaskName(stageVersion(stageDir))))
	if err != nil {
		return remoteServiceCommandError("stop NOCA services", stageDir, err, "stop", output)
	}
	if !strings.Contains(output, "NOCA_SERVICES_STOPPED=true") {
		return fmt.Errorf("stop NOCA services in %s: missing completion marker", stageDir)
	}
	return nil
}

func (i RemoteServiceInstaller) observeLinuxServices(ctx context.Context, client sshClient, stageDir string) (ServiceLifecycleStatus, error) {
	output, err := i.runCommand()(ctx, client, linuxServiceObservationCommand(stageDir))
	if err != nil {
		return ServiceLifecycleStatus{}, remoteServiceCommandError("observe NOCA services", stageDir, err, "status", output)
	}
	status, err := parseLinuxServiceObservation(output)
	if err != nil {
		return ServiceLifecycleStatus{}, err
	}
	return status, nil
}

func (i RemoteServiceInstaller) stopLinuxServices(ctx context.Context, client sshClient, stageDir string) error {
	if i.openrc {
		if err := i.stopOpenRCServices(ctx, client, stageDir); err != nil {
			return err
		}
	}
	output, err := i.runCommand()(ctx, client, linuxServiceStopCommand(stageDir))
	if err != nil {
		return remoteServiceCommandError("stop NOCA services", stageDir, err, "stop", output)
	}
	if !strings.Contains(output, "NOCA_SERVICES_STOPPED=true") {
		return fmt.Errorf("stop NOCA services in %s: missing completion marker", stageDir)
	}
	return nil
}

func parseLinuxServiceObservation(output string) (ServiceLifecycleStatus, error) {
	var status ServiceLifecycleStatus
	for _, line := range strings.Split(strings.TrimRight(output, "\r\n"), "\n") {
		parts := strings.SplitN(strings.TrimSuffix(line, "\r"), "\t", 10)
		if len(parts) == 0 {
			continue
		}
		switch parts[0] {
		case "NOCA_STATE":
			if len(parts) != 3 {
				return ServiceLifecycleStatus{}, fmt.Errorf("decode NOCA Linux service status: malformed aggregate line %q", line)
			}
			status.State = ServiceLifecycleState(parts[1])
			status.Diagnostic = parts[2]
		case "NOCA_SERVICE":
			service, err := parseLinuxServiceLine(parts, line)
			if err != nil {
				return ServiceLifecycleStatus{}, err
			}
			status.Services = append(status.Services, service)
		}
	}
	if status.State == "" || len(status.Services) != 3 {
		return ServiceLifecycleStatus{}, fmt.Errorf("decode NOCA Linux service status: expected aggregate state and three services; output: %s", strings.TrimSpace(output))
	}
	return status, nil
}

func linuxServiceDefinitionsScript(stageDir string) string {
	return fmt.Sprintf(`stage=%s
token_file="$stage/service-auth-token"
ca_file="$stage/service-tls/ca.pem"
auth_token="${NOCA_SERVICE_RUNTIME_TOKEN:-}"
if [ -z "$auth_token" ] && [ -s "$token_file" ]; then auth_token=$(tail -n 1 "$token_file" | tr -d '\r\n'); fi
credential_curl() {
  escaped_auth=$(printf '%%s' "$auth_token" | sed 's/\\/\\\\/g;s/"/\\"/g')
  printf 'header = "Authorization: Bearer %%s"\n' "$escaped_auth" | curl --config - "$@"
}
`, shellQuote(stageDir))
}

func linuxServiceObservationCommand(stageDir string) string {
	return posixServiceObservationCommand(stageDir, false)
}

func posixServiceObservationCommand(stageDir string, macOS bool) string {
	processPath := `readlink -f "/proc/$pid/exe" 2>/dev/null || true`
	if macOS {
		processPath = `ps -p "$pid" -o comm= 2>/dev/null || true`
	}
	script := fmt.Sprintf(`set -eu
%s
if ! command -v lsof >/dev/null 2>&1; then
  echo "lsof is required to inspect NOCA service listeners" >&2
  exit 1
fi

listening_count=0
owned_count=0
live_count=0
ready_count=0
conflict_count=0
service_lines=""

inspect_service() {
  name=$1
  port=$2
  executable=$3
  live_path=$4
  ready_path=$5
  executable=$(controller_executable "$executable")
  expected_path=$(readlink -f "$stage/$executable" 2>/dev/null || printf '%%s' "$stage/$executable")
  pids=$(lsof -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null | sort -u || true)
  listening=false
  owned=false
  pid_value=0
  actual_path=""
  diagnostic=""
  pid_count=0
  if [ -n "$pids" ]; then
    listening=true
    owned=true
    listening_count=$((listening_count+1))
    for pid in $pids; do
      pid_count=$((pid_count+1))
      process_path=$(%s)
      if [ "$pid_value" -eq 0 ]; then pid_value=$pid; actual_path=$process_path; fi
      if [ -z "$process_path" ] || [ "$process_path" != "$expected_path" ]; then owned=false; fi
    done
    if [ "$owned" = false ]; then
      diagnostic="listener is not owned by the active NOCA service stage"
      conflict_count=$((conflict_count+1))
    elif [ "$pid_count" -gt 1 ]; then
      diagnostic="multiple listener processes were found"
    fi
  fi

  live_code=0
  ready_code=0
  live=false
  ready=false
  if [ "$owned" = true ]; then
    owned_count=$((owned_count+1))
    if [ -n "$auth_token" ] && [ -s "$ca_file" ] && command -v curl >/dev/null 2>&1; then
      live_code=$(credential_curl --silent --show-error --output /dev/null --write-out '%%{http_code}' --max-time 5 --cacert "$ca_file" "https://127.0.0.1:${port}${live_path}" 2>/dev/null || printf '0')
      ready_code=$(credential_curl --silent --show-error --output /dev/null --write-out '%%{http_code}' --max-time 5 --cacert "$ca_file" "https://127.0.0.1:${port}${ready_path}" 2>/dev/null || printf '0')
    fi
    if [ "$live_code" = 200 ]; then live=true; live_count=$((live_count+1)); fi
    if [ "$ready_code" = 200 ]; then ready=true; ready_count=$((ready_count+1)); fi
    if [ "$live" = false ]; then diagnostic="liveness check returned HTTP $live_code"
    elif [ "$ready" = false ]; then diagnostic="readiness check returned HTTP $ready_code"
    fi
  fi
  service_lines="${service_lines}NOCA_SERVICE\t${name}\t${port}\t${pid_value}\t${actual_path}\t${listening}\t${owned}\t${live}\t${ready}\t${diagnostic}
"
}

inspect_service computer 8000 computer-interaction-service /health/live /health/ready
inspect_service browser 8001 browser-use-service /health /health
inspect_service terminal 8002 terminal-use-service /health /health

state=running
diagnostic=""
if [ "$conflict_count" -gt 0 ]; then
  state=conflict; diagnostic="one or more required ports are owned by another executable"
elif [ "$listening_count" -eq 0 ]; then
  state=stopped
elif [ "$owned_count" -ne 3 ] || [ "$live_count" -ne 3 ]; then
  state=partial; diagnostic="only part of the NOCA service bundle is live"
elif [ "$ready_count" -ne 3 ]; then
  state=degraded; diagnostic="all NOCA services are live but at least one is not ready"
fi
printf 'NOCA_STATE\t%%s\t%%s\n' "$state" "$diagnostic"
printf '%%b' "$service_lines"
`, linuxServiceDefinitionsScript(stageDir), processPath)
	return shellCommandPrefix + shellQuote(posixControllerExecutableResolver+script)
}

func linuxServiceStopCommand(stageDir string) string {
	script := fmt.Sprintf(`set -eu
stage=%s
if ! command -v lsof >/dev/null 2>&1; then
  echo "lsof is required to inspect NOCA service listeners" >&2
  exit 1
fi

assert_owned_listener() {
  port=$1
  executable=$2
  executable=$(controller_executable "$executable")
  expected_path=$(readlink -f "$stage/$executable" 2>/dev/null || printf '%%s' "$stage/$executable")
  pids=$(lsof -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null | sort -u || true)
  for pid in $pids; do
    actual_path=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
    if [ -z "$actual_path" ] || [ "$actual_path" != "$expected_path" ]; then
      echo "refusing to stop foreign listener on port $port: pid=$pid, path=$actual_path" >&2
      exit 1
    fi
  done
}

assert_owned_listener 8000 computer-interaction-service
assert_owned_listener 8001 browser-use-service
assert_owned_listener 8002 terminal-use-service
secure_unit="noca-services-$(printf '%%s' "$stage" | sha256sum | cut -c1-16).service"
if [ -s "$stage/$secure_unit" ]; then sudo -n systemctl stop "$secure_unit"; fi

owned_pids=""
for proc_exe in /proc/[0-9]*/exe; do
  [ -e "$proc_exe" ] || continue
  actual_path=$(readlink -f "$proc_exe" 2>/dev/null || true)
  case "$actual_path" in
    "$stage/computer-interaction-service"|"$stage/browser-use-service"|"$stage/terminal-use-service"|"$stage/computer_controller"|"$stage/browser_controller"|"$stage/terminal_controller")
      pid=${proc_exe#/proc/}; pid=${pid%%/*}
      owned_pids="$owned_pids $pid"
      ;;
  esac
done

if [ -n "$owned_pids" ]; then
  kill $owned_pids 2>/dev/null || true
  deadline=$(($(date +%%s)+5))
  while true; do
    remaining=""
    for pid in $owned_pids; do
      if kill -0 "$pid" 2>/dev/null; then remaining="$remaining $pid"; fi
    done
    [ -z "$remaining" ] && break
    [ "$(date +%%s)" -ge "$deadline" ] && break
    sleep 1
  done
  for pid in $remaining; do
    actual_path=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
    case "$actual_path" in
      "$stage/computer-interaction-service"|"$stage/browser-use-service"|"$stage/terminal-use-service"|"$stage/computer_controller"|"$stage/browser_controller"|"$stage/terminal_controller") kill -9 "$pid" 2>/dev/null || true ;;
    esac
  done
fi

deadline=$(($(date +%%s)+5))
while true; do
  occupied=""
  for port in 8000 8001 8002; do
    if lsof -tiTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then occupied="$occupied $port"; fi
  done
  remaining=""
  for pid in $owned_pids; do
    actual_path=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
    case "$actual_path" in
      "$stage/computer-interaction-service"|"$stage/browser-use-service"|"$stage/terminal-use-service"|"$stage/computer_controller"|"$stage/browser_controller"|"$stage/terminal_controller") remaining="$remaining $pid" ;;
    esac
  done
  [ -z "$occupied$remaining" ] && break
  if [ "$(date +%%s)" -ge "$deadline" ]; then
    echo "services did not stop: remaining PIDs:$remaining; occupied ports:$occupied" >&2
    exit 1
  fi
  sleep 0.1
done
printf 'NOCA_SERVICES_STOPPED=true\n'
`, shellQuote(stageDir))
	return shellCommandPrefix + shellQuote(posixControllerExecutableResolver+script)
}

func linuxServiceLifecycleStartCommand(stageDir string) string {
	script := fmt.Sprintf(`set -eu
stage=%s
secure_unit="noca-services-$(printf '%%s' "$stage" | sha256sum | cut -c1-16).service"
if [ -s "$stage/$secure_unit" ]; then sudo -n systemctl start "$secure_unit"; printf 'NOCA_SERVICES_LAUNCH_STARTED=true\n'; exit 0; fi
for required in run_executables.sh service-auth-token service-tls/server-cert.pem service-tls/server-key.pem service-tls/ca.pem; do
  if [ ! -s "$stage/$required" ]; then echo "active NOCA services stage is missing $required: $stage" >&2; exit 1; fi
done
cd "$stage"
nohup env NOCA_SERVICE_START_MODE=background NOCA_SERVICE_AUTH_TOKEN_FILE="$stage/service-auth-token" NOCA_SERVICE_TLS_CERT_FILE="$stage/service-tls/server-cert.pem" NOCA_SERVICE_TLS_KEY_FILE="$stage/service-tls/server-key.pem" ./run_executables.sh > "$stage/noca-services-lifecycle.log" 2>&1 < /dev/null &
printf 'NOCA_SERVICES_LAUNCH_STARTED=true\n'
`, shellQuote(stageDir))
	return shellCommandPrefix + shellQuote(script)
}

func linuxServiceLifecycleVerifyCommand(stageDir string) string {
	script := fmt.Sprintf(`set -eu
%s
if [ -z "$auth_token" ]; then echo "active NOCA service auth token is empty" >&2; exit 1; fi
deadline=$(($(date +%%s)+%d))
while true; do
  missing=""
  for port in 8000 8001 8002; do
    health_path=/health
    if [ "$port" = 8000 ]; then health_path=/health/ready; fi
    if credential_curl -fsS --max-time 5 --cacert "$stage/service-tls/ca.pem" "https://127.0.0.1:${port}${health_path}" >/dev/null 2>&1; then continue; fi
    missing="$missing $port"
  done
  if [ -z "$missing" ]; then exit 0; fi
  if [ "$(date +%%s)" -ge "$deadline" ]; then
    echo "NOCA services did not pass authenticated health checks on ports:$missing" >&2
    if [ -f "$stage/noca-services-lifecycle.log" ]; then tail -n 100 "$stage/noca-services-lifecycle.log" >&2 || true; fi
    exit 1
  fi
  sleep 2
done
`, linuxServiceDefinitionsScript(stageDir), serviceReadinessTimeoutSeconds)
	return shellCommandPrefix + shellQuote(script)
}

func stageVersion(stageDir string) string {
	normalized := strings.TrimRight(normalizeRemoteWindowsPath(stageDir), "/")
	if index := strings.LastIndex(normalized, "/"); index >= 0 {
		return normalized[index+1:]
	}
	return normalized
}

func windowsServiceDefinitionsScript(stageDir string) string {
	return fmt.Sprintf(`$stageDir = %s
$definitions = @(
    [ordered]@{ name = 'computer'; port = 8000; executable = 'computer-interaction-service.exe'; live_path = '/health/live'; ready_path = '/health/ready' },
    [ordered]@{ name = 'browser'; port = 8001; executable = 'browser-use-service.exe'; live_path = '/health'; ready_path = '/health' },
    [ordered]@{ name = 'terminal'; port = 8002; executable = 'terminal-use-service.exe'; live_path = '/health'; ready_path = '/health' }
)
foreach ($definition in $definitions) {
    $controller = switch ($definition.name) {
        'computer' { 'computer_controller.exe' }
        'browser' { 'browser_controller.exe' }
        'terminal' { 'terminal_controller.exe' }
    }
    if (Test-Path -LiteralPath (Join-Path $stageDir $controller) -PathType Leaf) {
        $definition.executable = $controller
    }
}
`, powershellSingleQuote(stageDir))
}

func windowsServiceObservationCommand(stageDir string) string {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
%s
$tokenPath = Join-Path $stageDir 'service-auth-token'
$caPath = Join-Path $stageDir 'service-tls\ca.pem'
$authToken = if (Test-Path -LiteralPath $tokenPath -PathType Leaf) { (Get-Content -LiteralPath $tokenPath -Tail 1).Trim() } else { '' }

function Test-NOCAHealth {
    param([int]$Port, [string]$Path)
    if ([string]::IsNullOrWhiteSpace($authToken) -or -not (Test-Path -LiteralPath $caPath -PathType Leaf)) { return 0 }
    $code = & curl.exe --silent --show-error --output NUL --write-out '%%{http_code}' --max-time 5 --ssl-no-revoke --cacert $caPath -H ('Authorization: Bearer ' + $authToken) ('https://127.0.0.1:' + $Port + $Path)
    if ($LASTEXITCODE -ne 0) { return 0 }
    $parsed = 0
    if ([int]::TryParse(([string]$code).Trim(), [ref]$parsed)) { return $parsed }
    return 0
}

$services = @()
foreach ($definition in $definitions) {
    $expectedPath = [System.IO.Path]::GetFullPath((Join-Path $stageDir $definition.executable))
    $listeners = @(Get-NetTCPConnection -LocalPort $definition.port -State Listen -ErrorAction SilentlyContinue)
    $pids = @($listeners | Select-Object -ExpandProperty OwningProcess -Unique)
    $listening = $pids.Count -gt 0
    $owned = $false
    $pidValue = 0
    $actualPath = ''
    $diagnostic = ''
    if ($listening) {
        $owned = $true
        foreach ($processId in $pids) {
            $process = Get-CimInstance Win32_Process -Filter ('ProcessId=' + $processId) -ErrorAction SilentlyContinue
            $processPath = if ($null -ne $process) { [string]$process.ExecutablePath } else { '' }
            if ($pidValue -eq 0) { $pidValue = [int]$processId; $actualPath = $processPath }
            if ([string]::IsNullOrWhiteSpace($processPath) -or -not [string]::Equals([System.IO.Path]::GetFullPath($processPath), $expectedPath, [System.StringComparison]::OrdinalIgnoreCase)) {
                $owned = $false
            }
        }
        if (-not $owned) { $diagnostic = 'listener is not owned by the active NOCA service stage' }
        elseif ($pids.Count -gt 1) { $diagnostic = 'multiple listener processes were found' }
    }
    $liveCode = if ($owned) { Test-NOCAHealth $definition.port $definition.live_path } else { 0 }
    $readyCode = if ($owned) { Test-NOCAHealth $definition.port $definition.ready_path } else { 0 }
    $live = $liveCode -eq 200
    $ready = $readyCode -eq 200
    if ($owned -and -not $live) { $diagnostic = 'liveness check returned HTTP ' + $liveCode }
    elseif ($owned -and $live -and -not $ready) { $diagnostic = 'readiness check returned HTTP ' + $readyCode }
    $services += [ordered]@{
        name = $definition.name
        port = $definition.port
        process_id = $pidValue
        executable_path = $actualPath
        listening = $listening
        owned = $owned
        live = $live
        ready = $ready
        diagnostic = $diagnostic
    }
}

$conflicts = @($services | Where-Object { $_.listening -and -not $_.owned }).Count
$listeningCount = @($services | Where-Object { $_.listening }).Count
$ownedCount = @($services | Where-Object { $_.owned }).Count
$liveCount = @($services | Where-Object { $_.live }).Count
$readyCount = @($services | Where-Object { $_.ready }).Count
$state = if ($conflicts -gt 0) { 'conflict' } elseif ($listeningCount -eq 0) { 'stopped' } elseif ($ownedCount -ne $definitions.Count -or $liveCount -ne $definitions.Count) { 'partial' } elseif ($readyCount -ne $definitions.Count) { 'degraded' } else { 'running' }
$diagnostic = switch ($state) {
    'conflict' { 'one or more required ports are owned by another executable' }
    'partial' { 'only part of the NOCA service bundle is live' }
    'degraded' { 'all NOCA services are live but at least one is not ready' }
    default { '' }
}
[ordered]@{ state = $state; services = $services; diagnostic = $diagnostic } | ConvertTo-Json -Depth 5 -Compress
`, windowsServiceDefinitionsScript(stageDir))
	return encodedPowerShellCommand(script)
}

func windowsServiceStopCommand(stageDir, taskName string) string {
	return windowsStopCommand([]string{stageDir}, []string{taskName})
}

func windowsServiceStopStagesCommand(stages []string) string {
	var tasks []string
	for _, stage := range stages {
		tasks = append(tasks, windowsScheduledTaskName(stageVersion(stage)))
	}
	return windowsStopCommand(stages, tasks)
}

func windowsStopCommand(stages, tasks []string) string {
	var definitions strings.Builder
	definitions.WriteString("$expectedPaths = @{}\n")
	for _, stage := range stages {
		definitions.WriteString(windowsServiceDefinitionsScript(stage))
		definitions.WriteString(`
foreach ($definition in $definitions) {
 $expectedPaths[[System.IO.Path]::GetFullPath((Join-Path $stageDir $definition.executable)).ToLowerInvariant()] = $true
}
`)
	}
	var names []string
	for _, task := range tasks {
		names = append(names, powershellSingleQuote(task))
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
%s
foreach ($definition in $definitions) {
    $listeners = @(Get-NetTCPConnection -LocalPort $definition.port -State Listen -ErrorAction SilentlyContinue)
    foreach ($listener in $listeners) {
        $process = Get-CimInstance Win32_Process -Filter ('ProcessId=' + $listener.OwningProcess) -ErrorAction SilentlyContinue
        $actualPath = if ($null -ne $process) { [string]$process.ExecutablePath } else { '' }
        $normalized = if ([string]::IsNullOrWhiteSpace($actualPath)) { '' } else { [System.IO.Path]::GetFullPath($actualPath).ToLowerInvariant() }
        if (-not $expectedPaths.ContainsKey($normalized)) {
            throw ('refusing to stop foreign listener on port ' + $definition.port + ': pid=' + $listener.OwningProcess + ', path=' + $actualPath)
        }
    }
}

# Validate every listener against both stages before changing scheduled tasks.
foreach ($taskName in @(%s)) {
 $task = Get-ScheduledTask -ErrorAction Stop | Where-Object { $_.TaskName -eq $taskName -and $_.TaskPath -eq '\' }
 if ($null -ne $task) {
  Disable-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction Stop | Out-Null
  Stop-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction Stop
  Unregister-ScheduledTask -TaskName $taskName -TaskPath '\' -Confirm:$false -ErrorAction Stop
 }
}

$ownedProcesses = @(Get-CimInstance Win32_Process | Where-Object {
    $candidate = [string]$_.ExecutablePath
    -not [string]::IsNullOrWhiteSpace($candidate) -and $expectedPaths.ContainsKey([System.IO.Path]::GetFullPath($candidate).ToLowerInvariant())
})
$ownedPids = @($ownedProcesses | Select-Object -ExpandProperty ProcessId -Unique)
if ($ownedPids.Count -gt 0) {
    Stop-Process -Id $ownedPids -ErrorAction SilentlyContinue
    $deadline = (Get-Date).AddSeconds(5)
    do {
        $remaining = @($ownedPids | Where-Object { Get-Process -Id $_ -ErrorAction SilentlyContinue })
        if ($remaining.Count -eq 0) { break }
        Start-Sleep -Milliseconds 200
    } while ((Get-Date) -lt $deadline)
    if ($remaining.Count -gt 0) {
        Stop-Process -Id $remaining -Force -ErrorAction Stop
    }
}

# Wait for all owned executable processes (including detached workers) to exit
# before the installer can overwrite their binaries or DLLs.
$deadline = (Get-Date).AddSeconds(5)
do {
 $remaining = @(Get-CimInstance Win32_Process | Where-Object {
  $candidate = [string]$_.ExecutablePath
  -not [string]::IsNullOrWhiteSpace($candidate) -and $expectedPaths.ContainsKey([System.IO.Path]::GetFullPath($candidate).ToLowerInvariant())
 })
 $listeners = @(foreach ($definition in $definitions) {
  Get-NetTCPConnection -LocalPort $definition.port -State Listen -ErrorAction SilentlyContinue
 })
 if ($remaining.Count -eq 0 -and $listeners.Count -eq 0) { break }
 if ((Get-Date) -ge $deadline) { throw 'controller processes or listeners remain after stop' }
 Start-Sleep -Milliseconds 100
} while ($true)
Write-Output 'NOCA_SERVICES_STOPPED=true'
`, definitions.String(), strings.Join(names, ","))
	return encodedPowerShellCommand(script)
}

// Validate launch assets before stopping a running bundle. Existing Windows
// wrapper/verifier files are refreshed by start, but the package must exist.
func (i RemoteServiceInstaller) preflightServiceStart(ctx context.Context, client sshClient, platform, stage string) error {
	if i.openrc {
		return i.verifyOpenRCDefinition(stage)
	}
	script := fmt.Sprintf(`set -eu
stage=%s
secure_unit="noca-services-$(printf '%%s' "$stage" | sha256sum | cut -c1-16).service"
if [ -s "$stage/$secure_unit" ]; then test -s "$stage/service-tls/server-key.cred"; exit 0; fi
for file in run_executables.sh computer-interaction-service browser-use-service terminal-use-service service-auth-token service-tls/ca.pem service-tls/server-cert.pem service-tls/server-key.pem; do
 file=$(controller_executable "$file")
 [ -s "$stage/$file" ] || { echo "missing launch asset: $file" >&2; exit 1; }
done`, shellQuote(stage))
	command := shellCommandPrefix + shellQuote(posixControllerExecutableResolver+script)
	if isMacOSServicePlatform(platform) {
		script += "\ntest -s " + shellQuote(stage+"/run_macos.sh") + "\nlaunchctl print gui/$(id -u) >/dev/null"
		command = shellCommandPrefix + shellQuote(posixControllerExecutableResolver+script)
	}
	if strings.TrimSpace(platform) == "windows" {
		command = encodedPowerShellCommand(fmt.Sprintf(`$ErrorActionPreference = 'Stop'
%s
$stage = $stageDir
$files = @('run_executables.bat','service-auth-token','service-tls/ca.pem','service-tls/server-cert.pem','service-tls/server-key.pem') + @($definitions | ForEach-Object { $_.executable })
foreach ($file in $files) {
 $asset = Get-Item -LiteralPath (Join-Path $stage $file) -ErrorAction Stop
 if ($asset.Length -le 0) { throw ('missing launch asset: ' + $file) }
}`, windowsServiceDefinitionsScript(stage)))
	}
	out, err := i.runCommand()(ctx, client, command)
	if err != nil {
		return remoteServiceCommandError("validate service launch assets", stage, err, "preflight", out)
	}
	return nil
}

func parseLinuxServiceLine(parts []string, line string) (ServiceProcessStatus, error) {
	if len(parts) != 10 {
		return ServiceProcessStatus{}, fmt.Errorf("decode NOCA Linux service status: malformed service line %q", line)
	}
	port, portErr := strconv.Atoi(parts[2])
	pid, pidErr := strconv.Atoi(parts[3])
	listening, listeningErr := strconv.ParseBool(parts[5])
	owned, ownedErr := strconv.ParseBool(parts[6])
	live, liveErr := strconv.ParseBool(parts[7])
	ready, readyErr := strconv.ParseBool(parts[8])
	if portErr != nil || pidErr != nil || listeningErr != nil || ownedErr != nil || liveErr != nil || readyErr != nil {
		return ServiceProcessStatus{}, fmt.Errorf("decode NOCA Linux service status: invalid service values in %q", line)
	}
	return ServiceProcessStatus{
		Name: parts[1], Port: port, ProcessID: pid, ExecutablePath: parts[4],
		Listening: listening, Owned: owned, Live: live, Ready: ready, Diagnostic: parts[9],
	}, nil
}

func (i RemoteServiceInstaller) observeAfterServiceFailure(ctx context.Context, client sshClient, platform, stageDir string, cause error) (ServiceLifecycleStatus, error) {
	after, err := i.observeServices(ctx, client, platform, stageDir)
	if err == nil {
		return after, cause
	}
	return ServiceLifecycleStatus{}, fmt.Errorf("%w; additionally failed to observe services: %v", cause, err)
}

func (i RemoteServiceInstaller) prepareLifecycleCredentials(ctx context.Context, client sshClient, opts ServiceLifecycleOptions, platform, stageDir string) (RemoteServiceInstaller, error) {
	if !isLinuxServicePlatform(platform) {
		return i, nil
	}
	secure, err := i.secureLinuxDeployment(ctx, client, stageDir)
	if err != nil {
		return i, err
	}
	if !secure {
		return i, nil
	}
	if strings.TrimSpace(opts.ServiceAuthToken) == "" || strings.ContainsAny(opts.ServiceAuthToken, "\r\n\x00") {
		return i, errors.New("invalid runtime service credential")
	}
	return i.withRuntimeToken(opts.ServiceAuthToken), nil
}
