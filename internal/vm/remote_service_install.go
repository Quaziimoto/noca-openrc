// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"unicode/utf16"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type InstallOptions struct {
	Connection        SSHConnectionInfo
	Package           ServicePackageRef
	WindowsPythonPath string
	ServiceAuthToken  string
	SecureCredentials bool
	ServiceTLS        *ServiceTLSMaterial
	Progress          RemoteInstallProgressFunc
}

type ServiceStatusOptions struct {
	Connection SSHConnectionInfo
	Platform   string
}

type ServiceAuthOptions struct {
	Connection        SSHConnectionInfo
	Platform          string
	ServiceAuthToken  string
	SecureCredentials bool
	ServiceTLS        *ServiceTLSMaterial
	Progress          RemoteInstallProgressFunc
}

type ServiceLifecycleOptions struct {
	ServiceAuthToken  string
	SecureCredentials bool
	Connection        SSHConnectionInfo
	Platform          string
}

type RemoteInstallProgressFunc func(string)

const (
	windowsServiceLaunchLogDeadlineSeconds = 30
	windowsServiceLauncherHeartbeatSeconds = 5
	windowsTempDirMarker                   = "NOCA_WINDOWS_TEMP_DIR="
	serviceReadinessTimeoutSeconds         = 900
	linuxServiceInstallRoot                = "/opt/noca/services"
	serviceActiveStageFileName             = "active-stage.json"
	linuxARM64ServicePlatform              = "linux-arm64"
	linuxX8664ServicePlatform              = "linux-x86_64"
	serviceTLSDirectoryName                = "service-tls"
	shellCommandPrefix                     = "sh -lc "
	unsupportedServicePackagePlatformError = "unsupported service package platform %q"
)

type activeServiceStage struct {
	Version string `json:"version"`
	Path    string `json:"path"`
}

type RemoteServiceInstaller struct {
	RunInput      func(context.Context, sshClient, string, []byte) error
	local         bool
	openrc        bool // local target managed by OpenRC user services
	verifyPackage func(context.Context, ServicePackageRef) error
	LockServices  func(context.Context, sshClient, string, RemoteServiceInstaller) (RemoteServiceInstaller, func(), error)
	Dial          sshDialFunc
	UploadArchive func(context.Context, sshClient, string, string) error
	UploadText    func(context.Context, sshClient, string, string, os.FileMode) error
	RunCommand    func(context.Context, sshClient, string) (string, error)
}

func NewRemoteServiceInstaller() RemoteServiceInstaller {
	return RemoteServiceInstaller{}
}

func (i RemoteServiceInstaller) ServicesActive(ctx context.Context, opts ServiceStatusOptions) (bool, error) {
	if opts.Connection.Local {
		i = i.withLocalTransport()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cmd, err := serviceStatusCommand(opts.Platform)
	if err != nil {
		return false, err
	}

	client, err := i.connect(ctx, opts.Connection)
	if err != nil {
		return false, fmt.Errorf("connect for service status check: %w", err)
	}
	defer func() {
		_ = client.Close()
	}()

	output, err := i.runCommand()(ctx, client, cmd)
	if err != nil {
		return false, fmt.Errorf("check service ports on %s:%d: %w", opts.Connection.Host, opts.Connection.Port, err)
	}
	return parseServiceStatusOutput(output)
}

func (i RemoteServiceInstaller) RefreshServiceAuth(ctx context.Context, opts ServiceAuthOptions) error {
	if opts.Connection.Local {
		i = i.withLocalTransport()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	token := strings.TrimSpace(opts.ServiceAuthToken)
	if token == "" {
		return fmt.Errorf("service auth token is required")
	}
	if opts.ServiceTLS == nil {
		return fmt.Errorf("service TLS material is required")
	}
	client, err := i.connect(ctx, opts.Connection)
	if err != nil {
		return fmt.Errorf("connect for service auth refresh: %w", err)
	}
	defer func() {
		_ = client.Close()
	}()
	i, release, err := i.lockServices(ctx, client, opts.Platform)
	if err != nil {
		return err
	}
	defer release()
	stageDir, err := i.existingServiceStage(ctx, client, opts.Platform)
	if err != nil {
		return err
	}
	secure, err := i.secureAuthRefreshRequired(ctx, client, opts, stageDir)
	if err != nil {
		return err
	}
	if secure {
		return i.refreshSecureLinuxAuth(ctx, client, opts, stageDir, token)
	}
	if err := i.installServiceTLS(ctx, client, opts.Platform, stageDir, *opts.ServiceTLS); err != nil {
		return err
	}
	if strings.TrimSpace(opts.Platform) == "windows" {
		if err := i.writeWindowsLaunchFiles(ctx, client, stageDir, windowsScheduledTaskName(stageVersion(stageDir))); err != nil {
			return err
		}
	}
	cmd, err := serviceAuthRefreshCommand(opts.Platform, stageDir, token)
	if err != nil {
		return err
	}

	return i.runServiceAuthRefresh(ctx, client, opts, cmd)
}

func (i RemoteServiceInstaller) runServiceAuthRefresh(ctx context.Context, client sshClient, opts ServiceAuthOptions, cmd string) error {
	remoteInstallProgress(opts.Progress, "Writing NOCA services auth token file and restarting services")
	output, err := i.runCommand()(ctx, client, cmd)
	if err != nil {
		if strings.TrimSpace(output) != "" {
			return fmt.Errorf("refresh service auth on %s:%d: %w; output: %s", opts.Connection.Host, opts.Connection.Port, err, strings.TrimSpace(output))
		}
		return fmt.Errorf("refresh service auth on %s:%d: %w", opts.Connection.Host, opts.Connection.Port, err)
	}
	if stageDir := strings.TrimSpace(lastNonEmptyLine(output)); stageDir != "" {
		remoteInstallProgress(opts.Progress, "NOCA services auth token refreshed in %s", stageDir)
	}
	return nil
}

func (i RemoteServiceInstaller) Install(ctx context.Context, opts InstallOptions) error {
	if opts.Connection.Local {
		i = i.withLocalTransport()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateInstallOptions(&opts); err != nil {
		return err
	}
	client, err := i.connect(ctx, opts.Connection)
	if err != nil {
		return fmt.Errorf("connect for service deployment: %w", err)
	}
	defer func() { _ = client.Close() }()
	i, release, err := i.lockServices(ctx, client, opts.Package.Platform)
	if err != nil {
		return err
	}
	defer release()
	remoteInstallProgress(opts.Progress, "Verifying signed NOCA services package before deployment")
	verifyPackage := i.verifyPackage
	if verifyPackage == nil {
		verifyPackage = verifyCachedServicePackage
	}
	if err := verifyPackage(ctx, opts.Package); err != nil {
		return fmt.Errorf("verify service package before deployment: %w", err)
	}
	if err := i.preflightSecureInstall(ctx, client, opts); err != nil {
		return err
	}
	stageDir, remoteArchive, createCmd, extractCmd, authCmd, hostSetupCmd, launchCmd, verifyCmd, err := i.buildPlan(ctx, client, opts)
	if err != nil {
		return err
	}
	plan := remoteInstallPlan{
		stageDir: stageDir, remoteArchive: remoteArchive, createCmd: createCmd,
		extractCmd: extractCmd, authCmd: authCmd, hostSetupCmd: hostSetupCmd,
		launchCmd: launchCmd, verifyCmd: verifyCmd,
	}
	return i.executeInstallPlan(ctx, client, opts, plan)
}

type remoteInstallPlan struct {
	stageDir      string
	remoteArchive string
	createCmd     string
	extractCmd    string
	authCmd       string
	hostSetupCmd  string
	launchCmd     string
	verifyCmd     string
}

func validateInstallOptions(opts *InstallOptions) error {
	opts.ServiceAuthToken = strings.TrimSpace(opts.ServiceAuthToken)
	if opts.ServiceAuthToken == "" {
		return fmt.Errorf("service auth token is required")
	}
	if opts.ServiceTLS == nil {
		return fmt.Errorf("service TLS material is required")
	}
	return nil
}

func (i RemoteServiceInstaller) executeInstallPlan(ctx context.Context, client sshClient, opts InstallOptions, plan remoteInstallPlan) (err error) {
	replacementStarted := false
	defer func() {
		if err != nil && replacementStarted {
			err = fmt.Errorf("%w; controller replacement failed after a managed-service stop was attempted; controllers may remain stopped and no automatic rollback was performed", err)
		}
	}()
	if err := i.prepareRemoteInstall(ctx, client, opts, plan, &replacementStarted); err != nil {
		return err
	}
	if err := i.runRemoteHostSetup(ctx, client, opts.Progress, plan); err != nil {
		return err
	}
	launchOutput, err := i.launchRemoteServices(ctx, client, opts, plan)
	if err != nil {
		return err
	}
	if err := i.verifyRemoteServices(ctx, client, opts, plan, launchOutput); err != nil {
		return err
	}
	if strings.TrimSpace(opts.Package.Platform) == "windows" {
		taskName := windowsScheduledTaskName(opts.Package.Version)
		output, err := i.runCommand()(ctx, client, windowsScheduledTaskClearRetryCommand(plan.stageDir, taskName))
		if err != nil {
			return remoteServiceCommandError("clear successful Windows service retry", plan.stageDir, err, "cleanup", output)
		}
	}
	return i.writeActiveServiceStage(ctx, client, opts.Package.Platform, opts.Package.Version, plan.stageDir)
}

func (i RemoteServiceInstaller) prepareRemoteInstall(ctx context.Context, client sshClient, opts InstallOptions, plan remoteInstallPlan, replacementStarted *bool) error {
	remoteInstallProgress(opts.Progress, "Preparing service staging directory: %s", plan.stageDir)
	if _, err := i.runCommand()(ctx, client, plan.createCmd); err != nil {
		return fmt.Errorf("prepare remote staging dir %s: %w", plan.stageDir, err)
	}
	if i.local {
		remoteInstallProgress(opts.Progress, "Copying cached NOCA services archive to %s", plan.remoteArchive)
	} else {
		remoteInstallProgress(opts.Progress, "Uploading NOCA services archive to %s", plan.remoteArchive)
	}
	if isMacOSServicePlatform(opts.Package.Platform) {
		remoteInstallProgress(opts.Progress, "Grant Screen Recording and Accessibility to: %s/computer_controller (computer-interaction-service in older packages)", plan.stageDir)
	}
	if err := i.uploadArchiveWithProgress()(ctx, client, opts.Package.LocalPath, plan.remoteArchive, opts.Progress); err != nil {
		return fmt.Errorf("upload archive to %s: %w", plan.remoteArchive, err)
	}
	var stopErr error
	*replacementStarted, stopErr = i.stopServicesForInstall(ctx, client, opts, plan.stageDir)
	if stopErr != nil {
		return stopErr
	}
	remoteInstallProgress(opts.Progress, "Extracting NOCA services archive in %s", plan.stageDir)
	if _, err := i.runCommand()(ctx, client, plan.extractCmd); err != nil {
		return fmt.Errorf("extract service package in %s: %w", plan.stageDir, err)
	}
	remoteInstallProgress(opts.Progress, "Installing NOCA services TLS certificate")
	if opts.SecureCredentials && strings.HasPrefix(opts.Package.Platform, "linux-") {
		if err := i.installSecureLinuxCredentials(ctx, client, opts, plan.stageDir); err != nil {
			return err
		}
		return nil
	}
	if err := i.installServiceTLS(ctx, client, opts.Package.Platform, plan.stageDir, *opts.ServiceTLS); err != nil {
		return err
	}
	remoteInstallProgress(opts.Progress, "Writing NOCA services auth token file")
	if _, err := i.runCommand()(ctx, client, plan.authCmd); err != nil {
		return fmt.Errorf("write service auth token in %s: %w", plan.stageDir, err)
	}
	return nil
}

func (i RemoteServiceInstaller) runRemoteHostSetup(ctx context.Context, client sshClient, progress RemoteInstallProgressFunc, plan remoteInstallPlan) error {
	if plan.hostSetupCmd == "" {
		return nil
	}
	if i.openrc {
		remoteInstallProgress(progress, "Checking desktop prerequisites")
	} else {
		remoteInstallProgress(progress, "Installing Linux host prerequisites with sudo")
	}
	setupOutput, err := i.runCommand()(ctx, client, plan.hostSetupCmd)
	if err != nil {
		return remoteServiceCommandError("run Linux host setup", plan.stageDir, err, "setup", setupOutput)
	}
	return nil
}

func (i RemoteServiceInstaller) launchRemoteServices(ctx context.Context, client sshClient, opts InstallOptions, plan remoteInstallPlan) (string, error) {
	if opts.SecureCredentials && strings.HasPrefix(opts.Package.Platform, "linux-") {
		if err := i.launchSecureLinuxServices(ctx, client, plan.stageDir); err != nil {
			return "", err
		}
		if err := i.verifySecureLinuxServices(ctx, client, plan.stageDir, opts.ServiceAuthToken); err != nil {
			return "", err
		}
		return "NOCA_SECURE_SERVICES_READY", nil
	}

	remoteInstallProgress(opts.Progress, "Starting NOCA services")
	if strings.TrimSpace(opts.Package.Platform) == "windows" {
		taskName := windowsScheduledTaskName(opts.Package.Version)
		if err := i.writeWindowsLaunchFiles(ctx, client, plan.stageDir, taskName); err != nil {
			return "", err
		}
		plan.launchCmd = windowsScheduledTaskStartCommand(plan.stageDir, taskName)
	}
	launchOutput, err := i.runCommand()(ctx, client, plan.launchCmd)
	if err != nil {
		return "", remoteServiceCommandError("launch service package", plan.stageDir, err, "launch", launchOutput)
	}
	return launchOutput, nil
}

func (i RemoteServiceInstaller) verifyRemoteServices(ctx context.Context, client sshClient, opts InstallOptions, plan remoteInstallPlan, launchOutput string) error {
	if opts.SecureCredentials && strings.HasPrefix(opts.Package.Platform, "linux-") {
		return nil
	}
	if plan.verifyCmd == "" {
		return nil
	}
	remoteInstallProgress(opts.Progress, "Waiting for NOCA services ports 8000, 8001, and 8002")
	if strings.TrimSpace(opts.Package.Platform) == "windows" {
		if err := i.writeWindowsVerifierFile(ctx, client, plan.stageDir); err != nil {
			return err
		}
	}
	verifyOutput, err := i.runCommand()(ctx, client, plan.verifyCmd)
	if err == nil {
		return nil
	}
	if strings.TrimSpace(verifyOutput) != "" {
		return remoteServiceCommandError("verify service package", plan.stageDir, err, "verify", verifyOutput)
	}
	return remoteServiceCommandError("verify service package", plan.stageDir, err, "launch", launchOutput)
}

func (i RemoteServiceInstaller) connect(ctx context.Context, conn SSHConnectionInfo) (sshClient, error) {
	if conn.Local {
		return localServiceClient{}, nil
	}
	return i.dial()(ctx, "tcp", targetAddress(conn.Host, conn.Port), &ssh.ClientConfig{
		User:              conn.Username,
		Auth:              passwordAuthMethods(conn.Password),
		HostKeyCallback:   managedHostKeyCallback(),
		HostKeyAlgorithms: ManagedHostKeyAlgorithms(conn.Host, conn.Port),
	})
}

func remoteServiceCommandError(action, stageDir string, err error, outputLabel, output string) error {
	output = strings.TrimSpace(output)
	if output != "" {
		return fmt.Errorf("%s in %s: %w; %s output: %s", action, stageDir, err, outputLabel, output)
	}
	return fmt.Errorf("%s in %s: %w", action, stageDir, err)
}

func remoteInstallProgress(progress RemoteInstallProgressFunc, format string, args ...any) {
	if progress == nil {
		return
	}
	progress(fmt.Sprintf(format, args...))
}

const (
	serviceStatusActiveMarker   = "NOCA_SERVICES_ACTIVE=true"
	serviceStatusInactiveMarker = "NOCA_SERVICES_ACTIVE=false"
)

func serviceStatusCommand(platform string) (string, error) {
	if isMacOSServicePlatform(platform) {
		return macOSServiceStatusCommand(), nil
	}
	switch strings.TrimSpace(platform) {
	case linuxX8664ServicePlatform, linuxARM64ServicePlatform:
		return `sh -lc 'missing=""; for port in 8000 8001 8002; do if command -v ss >/dev/null 2>&1 && ss -ltn | grep -q ":${port} "; then continue; fi; if netstat -an 2>/dev/null | grep -q ":${port} .*LISTEN"; then continue; fi; missing="$missing $port"; done; if [ -z "$missing" ]; then echo NOCA_SERVICES_ACTIVE=true; else echo NOCA_SERVICES_ACTIVE=false; echo "missing_ports:$missing"; fi'`, nil
	case "windows":
		return windowsServiceStatusCommand(), nil
	default:
		return "", fmt.Errorf(unsupportedServicePackagePlatformError, platform)
	}
}

func serviceAuthRefreshCommand(platform, stageDir, token string) (string, error) {
	if isMacOSServicePlatform(platform) {
		return linuxServiceAuthTokenCommand(stageDir, token) + " && " + macOSServiceCommand(stageDir, "stop") + " && " + macOSServiceCommand(stageDir, "start"), nil
	}
	switch strings.TrimSpace(platform) {
	case linuxX8664ServicePlatform, linuxARM64ServicePlatform:
		return linuxServiceAuthRefreshCommand(stageDir, token), nil
	case "windows":
		return windowsServiceAuthRefreshCommand(stageDir, token), nil
	default:
		return "", fmt.Errorf(unsupportedServicePackagePlatformError, platform)
	}
}

func windowsServiceStatusCommand() string {
	script := `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$missing = @()
foreach ($port in 8000,8001,8002) {
    $listening = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue
    if (-not $listening) {
        $missing += $port
    }
}
if ($missing.Count -eq 0) {
    Write-Output 'NOCA_SERVICES_ACTIVE=true'
} else {
    Write-Output 'NOCA_SERVICES_ACTIVE=false'
    Write-Output ('missing_ports:' + ($missing -join ','))
}
`
	return encodedPowerShellCommand(script)
}

func parseServiceStatusOutput(output string) (bool, error) {
	for _, line := range strings.Split(output, "\n") {
		switch strings.TrimSpace(line) {
		case serviceStatusActiveMarker:
			return true, nil
		case serviceStatusInactiveMarker:
			return false, nil
		}
	}
	return false, fmt.Errorf("unexpected service status output: %s", strings.TrimSpace(output))
}

func lastNonEmptyLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}

func (i RemoteServiceInstaller) buildPlan(ctx context.Context, client sshClient, opts InstallOptions) (string, string, string, string, string, string, string, string, error) {
	platform := strings.TrimSpace(opts.Package.Platform)
	version := strings.TrimSpace(opts.Package.Version)
	fileName := strings.TrimSpace(opts.Package.FileName)
	if platform == "" {
		return "", "", "", "", "", "", "", "", fmt.Errorf("service package platform is required")
	}
	if version == "" {
		return "", "", "", "", "", "", "", "", fmt.Errorf("service package version is required")
	}
	if fileName == "" {
		return "", "", "", "", "", "", "", "", fmt.Errorf("service package file name is required")
	}

	switch platform {
	case macOSARM64ServicePlatform, macOSX8664ServicePlatform:
		return i.buildMacOSPlan(ctx, client, opts)
	case linuxX8664ServicePlatform, linuxARM64ServicePlatform:
		return i.buildLinuxPlan(opts, version, fileName)
	case "windows":
		tempDirOutput, err := i.runCommand()(ctx, client, windowsTempDirCommand())
		if err != nil {
			return "", "", "", "", "", "", "", "", fmt.Errorf("detect remote windows temp dir: %w", err)
		}
		stageRoot, err := parseRemoteWindowsTempDir(tempDirOutput)
		if err != nil {
			return "", "", "", "", "", "", "", "", fmt.Errorf("detect remote windows temp dir: %w", err)
		}
		stageDir := windowsJoinPath(stageRoot, "noca-services", version)
		remoteArchive := windowsJoinPath(stageDir, fileName)
		taskName := windowsScheduledTaskName(version)
		createCmd := fmt.Sprintf(`powershell -NoProfile -Command "& { New-Item -ItemType Directory -Force -LiteralPath %s }"`, powershellSingleQuote(stageDir))
		extractCmd := fmt.Sprintf(`powershell -NoProfile -Command "& { Expand-Archive -ErrorAction Stop -Force -LiteralPath %s -DestinationPath %s }"`, powershellSingleQuote(remoteArchive), powershellSingleQuote(stageDir))
		authCmd := windowsServiceAuthTokenCommand(stageDir, opts.ServiceAuthToken)
		launchCmd := windowsServiceLaunchCommand(stageDir, taskName)
		verifyCmd := windowsServiceVerifyCommand(stageDir)
		return stageDir, remoteArchive, createCmd, extractCmd, authCmd, "", launchCmd, verifyCmd, nil
	default:
		return "", "", "", "", "", "", "", "", fmt.Errorf(unsupportedServicePackagePlatformError, platform)
	}
}

func (i RemoteServiceInstaller) dial() sshDialFunc {
	if i.Dial != nil {
		return i.Dial
	}
	return SSHValidator{}.dial()
}

func (i RemoteServiceInstaller) runCommand() func(context.Context, sshClient, string) (string, error) {
	if i.RunCommand != nil {
		return i.RunCommand
	}
	return runSSHCommand
}

func (i RemoteServiceInstaller) uploadText() func(context.Context, sshClient, string, string, os.FileMode) error {
	if i.UploadText != nil {
		return i.UploadText
	}
	return defaultRemoteTextUploadMode
}

func (i RemoteServiceInstaller) installServiceTLS(ctx context.Context, client sshClient, platform, stageDir string, material ServiceTLSMaterial) error {
	if strings.TrimSpace(material.CACertificate) == "" || strings.TrimSpace(material.ServerCertificate) == "" || strings.TrimSpace(material.ServerPrivateKey) == "" {
		return fmt.Errorf("complete service TLS material is required")
	}
	tlsDir := path.Join(stageDir, serviceTLSDirectoryName)
	if strings.TrimSpace(platform) == "windows" {
		tlsDir = windowsJoinPath(stageDir, serviceTLSDirectoryName)
	}
	for _, file := range []struct {
		name    string
		content string
	}{
		{name: "ca.pem", content: material.CACertificate},
		{name: "server-cert.pem", content: material.ServerCertificate},
		{name: "server-key.pem", content: material.ServerPrivateKey},
	} {
		remotePath := path.Join(tlsDir, file.name)
		if strings.TrimSpace(platform) == "windows" {
			remotePath = windowsJoinPath(tlsDir, file.name)
		}
		if err := i.uploadText()(ctx, client, remotePath, file.content, 0o600); err != nil {
			return fmt.Errorf("upload service TLS file %s: %w", file.name, err)
		}
	}

	var protectCommand string
	if strings.TrimSpace(platform) == "windows" {
		protectCommand = encodedPowerShellCommand(fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$tlsDir = %s
$identity = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
icacls.exe $tlsDir /inheritance:r /grant:r ($identity + ':(OI)(CI)F') | Out-Null
`, powershellSingleQuote(tlsDir)))
	} else {
		protectCommand = fmt.Sprintf("chmod 700 %s && chmod 600 %s/*", shellQuote(tlsDir), shellQuote(tlsDir))
	}
	if _, err := i.runCommand()(ctx, client, protectCommand); err != nil {
		return fmt.Errorf("protect service TLS files: %w", err)
	}
	return nil
}

func (i RemoteServiceInstaller) existingServiceStage(ctx context.Context, client sshClient, platform string) (string, error) {
	var command string
	macRoot := ""
	if isMacOSServicePlatform(platform) {
		var err error
		macRoot, err = i.macOSServiceRoot(ctx, client)
		if err != nil {
			return "", err
		}
	}
	switch strings.TrimSpace(platform) {
	case macOSARM64ServicePlatform, macOSX8664ServicePlatform:
		command = "cat " + shellQuote(path.Join(macRoot, serviceActiveStageFileName))
	case linuxX8664ServicePlatform, linuxARM64ServicePlatform:
		markerPath := path.Join(i.linuxServiceRoot(), serviceActiveStageFileName)
		script := fmt.Sprintf("test -s %s && cat %s", shellQuote(markerPath), shellQuote(markerPath))
		command = shellCommandPrefix + shellQuote(script)
	case "windows":
		command = encodedPowerShellCommand(`$root = Join-Path $env:TEMP 'noca-services'
$marker = Join-Path $root 'active-stage.json'
if (-not (Test-Path -LiteralPath $marker -PathType Leaf)) { throw ('missing active service stage marker: ' + $marker) }
Get-Content -LiteralPath $marker -Raw
`)
	default:
		return "", fmt.Errorf(unsupportedServicePackagePlatformError, platform)
	}
	output, err := i.runCommand()(ctx, client, command)
	if err != nil {
		return "", fmt.Errorf("read active NOCA services stage: %w", err)
	}
	var marker activeServiceStage
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &marker); err != nil {
		return "", fmt.Errorf("decode active NOCA services stage marker: %w", err)
	}
	root := macRoot
	if isLinuxServicePlatform(platform) {
		root = i.linuxServiceRoot()
	}
	return validateActiveServiceStage(marker, platform, root)
}

func validateActiveServiceStage(marker activeServiceStage, platform, root string) (string, error) {
	marker.Version = strings.TrimSpace(marker.Version)
	marker.Path = normalizeRemoteWindowsPath(marker.Path)
	if marker.Version == "" || marker.Path == "" {
		return "", fmt.Errorf("active NOCA services stage marker requires version and path")
	}
	if strings.TrimSpace(platform) == "windows" {
		if !isWindowsDriveAbsolutePath(marker.Path) || !strings.Contains(strings.ToLower(marker.Path), "/noca-services/") {
			return "", fmt.Errorf("active NOCA services stage marker contains invalid path %q", marker.Path)
		}
	} else if isMacOSServicePlatform(platform) && path.Dir(marker.Path) != root {
		return "", fmt.Errorf("active macOS services stage marker contains invalid path %q", marker.Path)
	} else if !isMacOSServicePlatform(platform) && path.Dir(marker.Path) != root {
		return "", fmt.Errorf("active NOCA services stage marker contains invalid path %q", marker.Path)
	}
	if path.Base(marker.Path) != marker.Version {
		return "", fmt.Errorf("active NOCA services stage marker version %q does not match path %q", marker.Version, marker.Path)
	}
	return marker.Path, nil
}

func (i RemoteServiceInstaller) writeActiveServiceStage(ctx context.Context, client sshClient, platform, version, stageDir string) error {
	marker := activeServiceStage{Version: strings.TrimSpace(version), Path: normalizeRemoteWindowsPath(stageDir)}
	if marker.Version == "" || marker.Path == "" {
		return fmt.Errorf("active NOCA services stage requires version and path")
	}
	contents, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("encode active NOCA services stage marker: %w", err)
	}
	contents = append(contents, '\n')

	var markerPath string
	switch strings.TrimSpace(platform) {
	case macOSARM64ServicePlatform, macOSX8664ServicePlatform:
		root, err := i.macOSServiceRoot(ctx, client)
		if err != nil {
			return err
		}
		if path.Dir(stageDir) != root {
			return fmt.Errorf("invalid macOS service stage %q", stageDir)
		}
		markerPath = path.Join(root, serviceActiveStageFileName)
	case linuxX8664ServicePlatform, linuxARM64ServicePlatform:
		markerPath = path.Join(i.linuxServiceRoot(), serviceActiveStageFileName)
	case "windows":
		markerPath = windowsJoinPath(path.Dir(marker.Path), serviceActiveStageFileName)
	default:
		return fmt.Errorf(unsupportedServicePackagePlatformError, platform)
	}
	temporaryPath := markerPath + ".tmp"
	if err := i.uploadText()(ctx, client, temporaryPath, string(contents), 0o600); err != nil {
		return fmt.Errorf("write active NOCA services stage marker: %w", err)
	}
	var activateCommand string
	if strings.TrimSpace(platform) == "windows" {
		activateCommand = encodedPowerShellCommand(fmt.Sprintf("Move-Item -Force -LiteralPath %s -Destination %s", powershellSingleQuote(temporaryPath), powershellSingleQuote(markerPath)))
	} else {
		activateCommand = fmt.Sprintf("mv -f %s %s", shellQuote(temporaryPath), shellQuote(markerPath))
	}
	if _, err := i.runCommand()(ctx, client, activateCommand); err != nil {
		return fmt.Errorf("activate NOCA services stage marker: %w", err)
	}
	return nil
}

func (i RemoteServiceInstaller) uploadArchiveWithProgress() func(context.Context, sshClient, string, string, RemoteInstallProgressFunc) error {
	if i.UploadArchive != nil {
		return func(ctx context.Context, client sshClient, localPath, remotePath string, _ RemoteInstallProgressFunc) error {
			return i.UploadArchive(ctx, client, localPath, remotePath)
		}
	}
	return defaultRemoteArchiveUpload
}

func defaultRemoteArchiveUpload(ctx context.Context, client sshClient, localPath, remotePath string, progress RemoteInstallProgressFunc) error {
	raw, ok := client.(interface{ rawClient() *ssh.Client })
	if !ok {
		return fmt.Errorf("unsupported ssh client %T for sftp upload", client)
	}

	sshClient := raw.rawClient()
	if sshClient == nil {
		return fmt.Errorf("ssh client is nil")
	}

	sftpClient, err := sftp.NewClient(sshClient, sftp.UseConcurrentWrites(true))
	if err != nil {
		return fmt.Errorf("create sftp client: %w", err)
	}
	defer func() {
		_ = sftpClient.Close()
	}()

	uploadPath := sftpRemotePath(remotePath)
	if err := sftpClient.MkdirAll(path.Dir(uploadPath)); err != nil {
		return fmt.Errorf("prepare remote archive directory: %w", err)
	}

	src, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local service archive: %w", err)
	}
	defer func() {
		_ = src.Close()
	}()
	stat, err := src.Stat()
	if err != nil {
		return fmt.Errorf("stat local service archive: %w", err)
	}

	dst, err := sftpClient.Create(uploadPath)
	if err != nil {
		return fmt.Errorf("create remote service archive: %w", err)
	}

	if _, err := copySFTPWithProgress(dst, src, stat.Size(), "Uploaded NOCA services archive", progress); err != nil {
		_ = dst.Close()
		_ = sftpClient.Remove(uploadPath)
		return fmt.Errorf("copy remote service archive: %w", err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close remote service archive: %w", err)
	}

	return nil
}

type concurrentSFTPWriter interface {
	ReadFromWithConcurrency(io.Reader, int) (int64, error)
}

func copySFTPWithProgress(dst concurrentSFTPWriter, src io.Reader, total int64, label string, progress func(string)) (int64, error) {
	reader := io.Reader(src)
	if progress != nil {
		reader = newProgressReader(src, total, label, progress)
	}
	written, err := dst.ReadFromWithConcurrency(reader, 64)
	if err == nil && progress != nil {
		progress(formatByteProgress(label, written, total))
	}
	return written, err
}

type progressReader struct {
	reader     io.Reader
	total      int64
	label      string
	progress   func(string)
	read       int64
	nextReport int64
}

func newProgressReader(reader io.Reader, total int64, label string, progress func(string)) *progressReader {
	return &progressReader{
		reader:     reader,
		total:      total,
		label:      label,
		progress:   progress,
		nextReport: int64(progressReportEveryBytes),
	}
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.read += int64(n)
		if r.read >= r.nextReport && (r.total <= 0 || r.read < r.total) {
			r.progress(formatByteProgress(r.label, r.read, r.total))
			for r.read >= r.nextReport {
				r.nextReport += int64(progressReportEveryBytes)
			}
		}
	}
	return n, err
}

func sftpRemotePath(remotePath string) string {
	remotePath = strings.ReplaceAll(strings.TrimSpace(remotePath), `\`, "/")
	if len(remotePath) >= 3 && remotePath[1] == ':' && remotePath[2] == '/' {
		return "/" + remotePath
	}
	return remotePath
}

func windowsTempDirCommand() string {
	script := `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$temp = [System.IO.Path]::GetTempPath()
Write-Output ('` + windowsTempDirMarker + `' + $temp)
`
	return encodedPowerShellCommand(script)
}

func parseRemoteWindowsTempDir(output string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if markerIndex := strings.Index(line, windowsTempDirMarker); markerIndex >= 0 {
			value := normalizeRemoteWindowsPath(line[markerIndex+len(windowsTempDirMarker):])
			if value != "" {
				return value, nil
			}
		}
	}

	// Older tests and some SSH servers return just the value. Ignore banners,
	// prompts, and echoed commands by accepting only a standalone drive path.
	for i := len(lines) - 1; i >= 0; i-- {
		value := normalizeRemoteWindowsPath(lines[i])
		if isWindowsDriveAbsolutePath(value) {
			return value, nil
		}
	}

	return "", fmt.Errorf("empty value")
}

func normalizeRemoteWindowsPath(path string) string {
	path = strings.TrimSpace(path)
	path = strings.ReplaceAll(path, `"`, "")
	path = strings.ReplaceAll(path, `\`, "/")
	path = strings.TrimRight(path, "/")
	return path
}

func isWindowsDriveAbsolutePath(path string) bool {
	return len(path) >= 3 && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) && path[1] == ':' && path[2] == '/'
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func powershellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func powershellDoubleQuote(value string) string {
	value = strings.ReplaceAll(value, "`", "``")
	value = strings.ReplaceAll(value, `"`, "`"+`"`)
	return `"` + value + `"`
}

func linuxServiceAuthTokenCommand(stageDir, token string) string {
	script := fmt.Sprintf(`set -eu
umask 077
token_file=%s/service-auth-token
if [ -s "$token_file" ]; then
  printf '\n%%s\n' %s >> "$token_file"
else
  printf '%%s\n' %s > "$token_file"
fi
chmod 600 "$token_file"
`, shellQuote(stageDir), shellQuote(token), shellQuote(token))
	return shellCommandPrefix + shellQuote(script)
}

func linuxServiceAuthRefreshCommand(stageDir, token string) string {
	script := fmt.Sprintf(`set -eu
stage=%s
if [ ! -f "$stage/run_executables.sh" ]; then
  echo "active NOCA services stage is missing run_executables.sh: $stage" >&2
  exit 1
fi
echo "NOCA_SERVICE_AUTH_REFRESH_STAGE=$stage"
umask 077
token_file="$stage/service-auth-token"
if [ -s "$token_file" ]; then
  printf '\n%%s\n' %s >> "$token_file"
else
  printf '%%s\n' %s > "$token_file"
fi
chmod 600 "$token_file"
if ! command -v curl >/dev/null 2>&1; then
  echo "curl is required to verify authenticated NOCA service health checks" >&2
  exit 1
fi
for port in 8000 8001 8002; do
  if command -v lsof >/dev/null 2>&1; then
    pids=$(lsof -ti TCP:"$port" -sTCP:LISTEN 2>/dev/null || true)
    if [ -n "$pids" ]; then
      kill -9 $pids 2>/dev/null || true
    fi
  elif command -v fuser >/dev/null 2>&1; then
    fuser -k "${port}/tcp" 2>/dev/null || true
  fi
done
sleep 1
cd "$stage"
nohup env NOCA_SERVICE_AUTH_TOKEN_FILE="$stage/service-auth-token" NOCA_SERVICE_TLS_CERT_FILE="$stage/service-tls/server-cert.pem" NOCA_SERVICE_TLS_KEY_FILE="$stage/service-tls/server-key.pem" ./run_executables.sh > "$stage/noca-services-refresh.log" 2>&1 &
auth_header=%s
deadline=$(($(date +%%s)+%d))
while true; do
  missing=""
  for port in 8000 8001 8002; do
    health_path=health
    if [ "$port" = "8000" ]; then health_path=health/ready; fi
    if curl -fsS --cacert "$stage/service-tls/ca.pem" -H "$auth_header" "https://127.0.0.1:${port}/${health_path}" >/dev/null 2>&1; then
      continue
    fi
    missing="$missing $port"
  done
  if [ -z "$missing" ]; then echo "$stage"; exit 0; fi
  if [ "$(date +%%s)" -ge "$deadline" ]; then
    echo "NOCA services did not pass authenticated health checks on ports:$missing" >&2
    for log in \
      "$stage/noca-services-refresh.log" \
      "$stage/logs/chromium.log" \
      "$stage/logs/browser_use.log" \
      "$stage/logs/computer_use.log" \
      "$stage/logs/terminal_use.log" \
      "$stage/logs/computer_controller.log" \
      "$stage/logs/terminal_controller.log"; do
      if [ -f "$log" ]; then
        echo "===== tail: $log =====" >&2
        tail -n 80 "$log" >&2 || true
      fi
    done
    exit 1
  fi
  sleep 2
done`, shellQuote(stageDir), shellQuote(token), shellQuote(token), shellQuote("Authorization: Bearer "+token), serviceReadinessTimeoutSeconds)
	return shellCommandPrefix + shellQuote(script)
}

func linuxServiceVerifyCommand(stageDir, token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		script := fmt.Sprintf(`deadline=$(($(date +%%s)+%d)); while true; do missing=""; for port in 8000 8001 8002; do if command -v ss >/dev/null 2>&1 && ss -ltn | grep -q ":${port} "; then continue; fi; if netstat -an 2>/dev/null | grep -q ":${port} .*LISTEN"; then continue; fi; missing="$missing $port"; done; if [ -z "$missing" ]; then exit 0; fi; if [ "$(date +%%s)" -ge "$deadline" ]; then echo "NOCA services are not listening on ports:$missing" >&2; exit 1; fi; sleep 2; done`, serviceReadinessTimeoutSeconds)
		return shellCommandPrefix + shellQuote(script)
	}
	tlsCurlArgs := fmt.Sprintf("--cacert %s ", shellQuote(path.Join(stageDir, serviceTLSDirectoryName, "ca.pem")))
	script := fmt.Sprintf(`deadline=$(($(date +%%s)+%d))
auth_header=%s
while true; do
  missing=""
  for port in 8000 8001 8002; do
    if command -v curl >/dev/null 2>&1; then
      health_path=health
      if [ "$port" = "8000" ]; then health_path=health/ready; fi
      if curl -fsS %s-H "$auth_header" "https://127.0.0.1:${port}/${health_path}" >/dev/null 2>&1; then
        continue
      fi
    fi
    missing="$missing $port"
  done
  if [ -z "$missing" ]; then exit 0; fi
  if [ "$(date +%%s)" -ge "$deadline" ]; then echo "NOCA services did not pass authenticated health checks on ports:$missing" >&2; exit 1; fi
  sleep 2
done`, serviceReadinessTimeoutSeconds, shellQuote("Authorization: Bearer "+token), tlsCurlArgs)
	return shellCommandPrefix + shellQuote(script)
}

func windowsServiceAuthTokenCommand(stageDir, token string) string {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
%s
$tokenPath = Join-Path %s 'service-auth-token'
Add-NOCAServiceAuthToken $tokenPath %s
`, windowsAppendServiceAuthTokenFunction(), powershellSingleQuote(stageDir), powershellSingleQuote(token))
	return encodedPowerShellCommand(script)
}

func windowsAppendServiceAuthTokenFunction() string {
	return `$utf8 = [System.Text.UTF8Encoding]::new($false)
function Add-NOCAServiceAuthToken {
    param([string]$TokenPath, [string]$Token)
    if ((Test-Path -LiteralPath $TokenPath) -and ((Get-Item -LiteralPath $TokenPath).Length -gt 0)) {
        [System.IO.File]::AppendAllText($TokenPath, [Environment]::NewLine + $Token, $utf8)
    } else {
        [System.IO.File]::WriteAllText($TokenPath, $Token, $utf8)
    }
}
`
}

func windowsServiceAuthRefreshCommand(stageDir, token string) string {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
%s
$stage = Get-Item -LiteralPath %s -ErrorAction Stop
if (-not (Test-Path -LiteralPath (Join-Path $stage.FullName 'run_executables.bat') -PathType Leaf)) {
    throw ('active NOCA services stage is missing run_executables.bat: ' + $stage.FullName)
}
Write-Output ('NOCA_SERVICE_AUTH_REFRESH_STAGE=' + $stage.FullName)
$tokenPath = Join-Path $stage.FullName 'service-auth-token'
Add-NOCAServiceAuthToken $tokenPath %s
$taskName = 'NOCAServices-' + ($stage.Name -replace '[^A-Za-z0-9_-]', '-')
Get-ScheduledTask -TaskName 'NOCAServices-*' -ErrorAction SilentlyContinue | Stop-ScheduledTask -ErrorAction SilentlyContinue
foreach ($port in 8000,8001,8002) {
    Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty OwningProcess -Unique |
        ForEach-Object { Stop-Process -Id $_ -Force -ErrorAction SilentlyContinue }
}
$wrapperPath = Join-Path $stage.FullName 'noca-launch.ps1'
if (-not (Test-Path -LiteralPath $wrapperPath)) {
    throw ('could not find NOCA services launcher wrapper: ' + $wrapperPath)
}
$tlsCAPath = Join-Path $stage.FullName 'service-tls\ca.pem'
if (-not (Test-Path -LiteralPath $tlsCAPath -PathType Leaf)) {
    throw ('active NOCA services stage is missing TLS CA: ' + $tlsCAPath)
}
$statusPath = Join-Path $stage.FullName 'noca-services.status.json'
$exitCodePath = Join-Path $stage.FullName 'noca-services.exitcode'
$pidPath = Join-Path $stage.FullName 'noca-services.pid'
$logPath = Join-Path $stage.FullName 'noca-services.log'
Remove-Item -Force -LiteralPath $statusPath,$exitCodePath,$pidPath,$logPath -ErrorAction SilentlyContinue
$startedAt = (Get-Date).ToUniversalTime().ToString('o')
$payload = [ordered]@{
    state = 'never-started'
    started_at = $startedAt
    updated_at = $startedAt
    stage = 'launcher'
    pid = $null
    exit_code = $null
    message = 'NOCA services wrapper has not started yet'
}
$payload | ConvertTo-Json -Compress | Set-Content -LiteralPath $statusPath -Encoding ASCII
$action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument ('-NoLogo -NoProfile -ExecutionPolicy Bypass -File "' + $wrapperPath + '"') -WorkingDirectory $stage.FullName
$action.Arguments += ' -LockOwner ' + $env:NOCA_SERVICE_LOCK_OWNER
$trigger = New-ScheduledTaskTrigger -Once -At ((Get-Date).AddMinutes(1))
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $taskName
$deadline = (Get-Date).AddSeconds(%d)
do {
    $missing = @()
    foreach ($port in 8000,8001,8002) {
        $paths = if ($port -eq 8000) { @('/health/ready') } else { @('/health') }
        $healthy = $false
        foreach ($path in $paths) {
            try {
                & curl.exe --fail --silent --show-error --max-time 3 --ssl-no-revoke --cacert $tlsCAPath -H ('Authorization: ' + %s) ('https://127.0.0.1:' + $port + $path) | Out-Null
                if ($LASTEXITCODE -ne 0) { throw ('curl.exe exited with ' + $LASTEXITCODE) }
                $healthy = $true
                break
            } catch {
            }
        }
        if (-not $healthy) {
            $missing += $port
        }
    }
    if ($missing.Count -eq 0) {
        $task = Get-ScheduledTask -TaskName $taskName -ErrorAction Stop
        $task.Triggers = @()
        Set-ScheduledTask -InputObject $task | Out-Null
        Write-Output $stage.FullName
        exit 0
    }
    if ((Get-Date) -ge $deadline) {
        throw ('NOCA services did not pass authenticated health checks on ports: ' + ($missing -join ' '))
    }
    Start-Sleep -Seconds 2
} while ($true)
`, windowsAppendServiceAuthTokenFunction(), powershellSingleQuote(stageDir), powershellSingleQuote(token), serviceReadinessTimeoutSeconds, powershellSingleQuote("Bearer "+token))
	return encodedPowerShellCommand(script)
}

func linuxHostSetupCommand(stageDir, sudoPassword string) string {
	script := fmt.Sprintf(`set -eu
cd %s
if [ ! -x ./noca-host-setup.sh ]; then
  echo "missing ./noca-host-setup.sh in $PWD" >&2
  exit 1
fi
if [ "$(id -u)" -eq 0 ]; then
  ./noca-host-setup.sh 2>&1
else
  if ! command -v sudo >/dev/null 2>&1; then
    echo "sudo is required to install Linux host prerequisites. Run: sudo -E ./noca-host-setup.sh" >&2
    exit 1
  fi
  printf '%%s\n' %s | sudo -S -E -p '' ./noca-host-setup.sh 2>&1
fi
`, shellQuote(stageDir), shellQuote(sudoPassword))
	return shellCommandPrefix + shellQuote(script)
}

func linuxServiceLaunchCommand(stageDir string) string {
	script := fmt.Sprintf(`set -eu
cd %s
env NOCA_SERVICE_AUTH_TOKEN_FILE="$PWD/service-auth-token" NOCA_SERVICE_TLS_CERT_FILE="$PWD/service-tls/server-cert.pem" NOCA_SERVICE_TLS_KEY_FILE="$PWD/service-tls/server-key.pem" ./run_executables.sh 2>&1
`, shellQuote(stageDir))
	return shellCommandPrefix + shellQuote(script)
}

func windowsScheduledTaskName(version string) string {
	return "NOCAServices-" + strings.NewReplacer(".", "-", "_", "-", "/", "-", `\`, "-").Replace(version)
}

func (i RemoteServiceInstaller) writeWindowsLaunchFiles(ctx context.Context, client sshClient, stageDir, taskName string) error {
	launcherPath := windowsJoinPath(stageDir, "noca-launch.cmd")
	wrapperPath := windowsJoinPath(stageDir, "noca-launch.ps1")
	if err := i.writeWindowsTextFile(ctx, client, launcherPath, windowsLauncherScript()); err != nil {
		return fmt.Errorf("write windows service launcher %s: %w", launcherPath, err)
	}
	if err := i.writeWindowsTextFile(ctx, client, wrapperPath, windowsLauncherWrapperScript()); err != nil {
		return fmt.Errorf("write windows service launcher wrapper %s: %w", wrapperPath, err)
	}
	if err := i.writeWindowsVerifierFile(ctx, client, stageDir); err != nil {
		return err
	}
	return nil
}

func (i RemoteServiceInstaller) writeWindowsVerifierFile(ctx context.Context, client sshClient, stageDir string) error {
	verifyPath := windowsJoinPath(stageDir, "noca-verify.ps1")
	if err := i.writeWindowsTextFile(ctx, client, verifyPath, windowsServiceVerifyScript()); err != nil {
		return fmt.Errorf("write windows service verifier %s: %w", verifyPath, err)
	}
	return nil
}

func (i RemoteServiceInstaller) writeWindowsTextFile(ctx context.Context, client sshClient, remotePath, content string) error {
	if _, ok := client.(interface{ rawClient() *ssh.Client }); ok {
		return defaultRemoteTextUpload(ctx, client, remotePath, content)
	}
	_, err := i.runCommand()(ctx, client, windowsWriteASCIIFileCommand(remotePath, content))
	return err
}

func defaultRemoteTextUpload(ctx context.Context, client sshClient, remotePath, content string) error {
	return defaultRemoteTextUploadMode(ctx, client, remotePath, content, 0o600)
}

func defaultRemoteTextUploadMode(ctx context.Context, client sshClient, remotePath, content string, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, ok := client.(interface{ rawClient() *ssh.Client })
	if !ok {
		return fmt.Errorf("unsupported ssh client %T for sftp text upload", client)
	}

	sshClient := raw.rawClient()
	if sshClient == nil {
		return fmt.Errorf("ssh client is nil")
	}

	sftpClient, err := sftp.NewClient(sshClient)
	if err != nil {
		return fmt.Errorf("create sftp client: %w", err)
	}
	defer func() {
		_ = sftpClient.Close()
	}()

	uploadPath := sftpRemotePath(remotePath)
	if err := sftpClient.MkdirAll(path.Dir(uploadPath)); err != nil {
		return fmt.Errorf("prepare remote file directory: %w", err)
	}
	dst, err := sftpClient.Create(uploadPath)
	if err != nil {
		return fmt.Errorf("create remote file: %w", err)
	}
	if _, err := io.Copy(dst, strings.NewReader(content)); err != nil {
		_ = dst.Close()
		_ = sftpClient.Remove(uploadPath)
		return fmt.Errorf("copy remote file: %w", err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close remote file: %w", err)
	}
	if err := sftpClient.Chmod(uploadPath, mode); err != nil {
		return fmt.Errorf("protect remote file: %w", err)
	}
	stat, err := sftpClient.Stat(uploadPath)
	if err != nil {
		return fmt.Errorf("stat remote file: %w", err)
	}
	if stat.Size() <= 0 {
		return fmt.Errorf("remote file is empty: %s", remotePath)
	}
	return nil
}

func windowsWriteASCIIFileCommand(remotePath, content string) string {
	contentBase64 := gzipBase64String(content)
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
function Convert-NOCACompressedBase64ToString {
    param([string]$Value)
    $bytes = [Convert]::FromBase64String($Value)
    $inputStream = New-Object System.IO.MemoryStream
    $inputStream.Write($bytes, 0, $bytes.Length)
    $inputStream.Position = 0
    $gzipStream = New-Object System.IO.Compression.GzipStream($inputStream, [System.IO.Compression.CompressionMode]::Decompress)
    $reader = New-Object System.IO.StreamReader($gzipStream, [Text.Encoding]::ASCII)
    try {
        return $reader.ReadToEnd()
    } finally {
        $reader.Dispose()
        $gzipStream.Dispose()
        $inputStream.Dispose()
    }
}
$content = Convert-NOCACompressedBase64ToString %s
Set-Content -LiteralPath %s -Value $content -Encoding ASCII
$written = Get-Item -LiteralPath %s -ErrorAction Stop
if ($written.Length -le 0) {
    throw ('staged file is empty: ' + $written.FullName)
}
`, powershellSingleQuote(contentBase64), powershellSingleQuote(remotePath), powershellSingleQuote(remotePath))

	return encodedPowerShellCommand(script)
}

func windowsServiceLaunchCommand(stageDir, taskName string) string {
	return windowsScheduledTaskStartCommand(stageDir, taskName)
}

func windowsScheduledTaskStartCommand(stageDir, taskName string) string {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$stageDir = %s
$taskName = %s
$wrapperPath = Join-Path $stageDir 'noca-launch.ps1'
$statusPath = Join-Path $stageDir 'noca-services.status.json'
$exitCodePath = Join-Path $stageDir 'noca-services.exitcode'
$pidPath = Join-Path $stageDir 'noca-services.pid'
$logPath = Join-Path $stageDir 'noca-services.log'
Remove-Item -Force -LiteralPath $statusPath,$exitCodePath,$pidPath,$logPath -ErrorAction SilentlyContinue
$startedAt = (Get-Date).ToUniversalTime().ToString('o')
$payload = [ordered]@{
    state = 'never-started'
    started_at = $startedAt
    updated_at = $startedAt
    stage = 'launcher'
    pid = $null
    exit_code = $null
    message = 'NOCA services wrapper has not started yet'
}
$payload | ConvertTo-Json -Compress | Set-Content -LiteralPath $statusPath -Encoding ASCII
$action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument ('-NoLogo -NoProfile -ExecutionPolicy Bypass -File "' + $wrapperPath + '"') -WorkingDirectory $stageDir
$action.Arguments += ' -LockOwner ' + $env:NOCA_SERVICE_LOCK_OWNER
$trigger = New-ScheduledTaskTrigger -Once -At ((Get-Date).AddMinutes(1))
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $taskName
Write-Output ('scheduled task ' + $taskName + ' started')
`, powershellSingleQuote(stageDir), powershellSingleQuote(taskName))

	return encodedPowerShellCommand(script)
}

func windowsScheduledTaskClearRetryCommand(stageDir, taskName string) string {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$task = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if ($null -ne $task) {
 $task.Triggers = @()
 Set-ScheduledTask -InputObject $task | Out-Null
}
Write-Output 'scheduled task retry cleared'
`, powershellSingleQuote(taskName))
	return encodedPowerShellCommand(script)
}

func gzipBase64String(value string) string {
	var buf bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = writer.Write([]byte(value))
	_ = writer.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func windowsLauncherScript() string {
	return `@echo off
setlocal EnableExtensions EnableDelayedExpansion
set "NOCA_SERVICE_AUTH_TOKEN_FILE=%~dp0service-auth-token"
set "NOCA_SERVICE_TLS_CERT_FILE=%~dp0service-tls\server-cert.pem"
set "NOCA_SERVICE_TLS_KEY_FILE=%~dp0service-tls\server-key.pem"
set "LOG_PATH=%~dp0noca-services.log"
cd /d "%~dp0"
set "EXIT_CODE=0"
(
echo NOCA services launcher started at %DATE% %TIME%
call run_executables.bat
set "EXIT_CODE=!ERRORLEVEL!"
echo NOCA services launcher exited with !EXIT_CODE! at %DATE% %TIME%
) > "%LOG_PATH%" 2>&1
exit /b !EXIT_CODE!
`
}

func windowsLauncherWrapperScript() string {
	return fmt.Sprintf(`param([string]$LockOwner = '')
%s
$ErrorActionPreference = 'Continue'
$ProgressPreference = 'SilentlyContinue'
$stageDir = $PSScriptRoot
$launcherPath = Join-Path $stageDir 'noca-launch.cmd'
$statusPath = Join-Path $stageDir 'noca-services.status.json'
$exitCodePath = Join-Path $stageDir 'noca-services.exitcode'
$pidPath = Join-Path $stageDir 'noca-services.pid'
$startedAt = (Get-Date).ToUniversalTime().ToString('o')
$stalledAfterSeconds = %d
$heartbeatMilliseconds = %d * 1000
$deadline = (Get-Date).ToUniversalTime().AddSeconds($stalledAfterSeconds)

function Write-NOCAStatus {
    param(
        [string]$State,
        [string]$Stage,
        [string]$Message,
        $ExitCode = $null
    )
    $payload = [ordered]@{
        state = $State
        started_at = $startedAt
        updated_at = (Get-Date).ToUniversalTime().ToString('o')
        stage = $Stage
        pid = $PID
        exit_code = $ExitCode
        message = $Message
    }
    $payload | ConvertTo-Json -Compress | Set-Content -LiteralPath $statusPath -Encoding ASCII
}

try {
    Set-Content -LiteralPath $pidPath -Value $PID -Encoding ASCII
    Remove-Item -Force -LiteralPath $exitCodePath -ErrorAction SilentlyContinue
    Write-NOCAStatus -State 'running' -Stage 'launcher' -Message 'Starting NOCA services launcher'
    $process = Start-Process -FilePath 'cmd.exe' -ArgumentList @('/d','/c',('"' + $launcherPath + '"')) -WorkingDirectory $stageDir -WindowStyle Hidden -PassThru
    while (-not $process.WaitForExit($heartbeatMilliseconds)) {
        if ((Get-Date).ToUniversalTime() -ge $deadline) {
            Stop-Process -Id $process.Id -Force -ErrorAction SilentlyContinue
            Set-Content -LiteralPath $exitCodePath -Value 124 -Encoding ASCII
            Write-NOCAStatus -State 'stalled' -Stage 'launcher' -Message ('NOCA services launcher stalled after ' + $stalledAfterSeconds + ' seconds without completing') -ExitCode 124
            exit 124
        }
        Write-NOCAStatus -State 'running' -Stage 'launcher' -Message 'NOCA services launcher still running'
    }
    $exitCode = $process.ExitCode
    Set-Content -LiteralPath $exitCodePath -Value $exitCode -Encoding ASCII
    if ($exitCode -eq 0) {
        Write-NOCAStatus -State 'succeeded' -Stage 'launcher' -Message 'NOCA services launcher completed' -ExitCode $exitCode
    } else {
        Write-NOCAStatus -State 'failed' -Stage 'launcher' -Message ('NOCA services launcher failed with exit code ' + $exitCode) -ExitCode $exitCode
    }
    exit $exitCode
} catch {
    Set-Content -LiteralPath $exitCodePath -Value 1 -Encoding ASCII
    Write-NOCAStatus -State 'failed' -Stage 'launcher' -Message $_.Exception.Message -ExitCode 1
    exit 1
}
} finally {
 if ($mutationOwned) { $mutationMutex.ReleaseMutex() }
 if ($null -ne $mutationMutex) { $mutationMutex.Dispose() }
 $launchGate.ReleaseMutex()
 $launchGate.Dispose()
}
`, windowsLauncherLockScript, serviceReadinessTimeoutSeconds, windowsServiceLauncherHeartbeatSeconds)
}

func windowsServiceVerifyCommand(stageDir string) string {
	verifyPath := windowsJoinPath(stageDir, "noca-verify.ps1")
	return fmt.Sprintf(`powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -File %s`, powershellDoubleQuote(verifyPath))
}

func windowsServiceVerifyScript() string {
	healthRequest := `& curl.exe -fsS --max-time 5 --ssl-no-revoke --cacert (Join-Path $stageDir 'service-tls\ca.pem') -H ('Authorization: Bearer ' + $authToken) ('https://127.0.0.1:' + $Port + $Path) | Out-Null
        if ($LASTEXITCODE -ne 0) { return $false }`
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$stageDir = $PSScriptRoot
$logPath = Join-Path $stageDir 'noca-services.log'
$statusPath = Join-Path $stageDir 'noca-services.status.json'
$exitCodePath = Join-Path $stageDir 'noca-services.exitcode'
$authTokenPath = Join-Path $stageDir 'service-auth-token'
$authToken = ''
if (Test-Path -LiteralPath $authTokenPath) {
    $authToken = Get-Content -LiteralPath $authTokenPath -ErrorAction SilentlyContinue | ? { $_.Trim() } | %% { $_.Trim() } | select -Last 1
}
$startedAt = Get-Date
$deadline = $startedAt.AddSeconds(%d)
$statusDeadline = $startedAt.AddSeconds(%d)
function Get-LogStatus {
    if (Test-Path -LiteralPath $logPath) {
        $logTail = (Get-Content -LiteralPath $logPath -Tail 80 -ErrorAction SilentlyContinue) -join [Environment]::NewLine
        if ($logTail) {
            return ([Environment]::NewLine + 'noca-services.log tail:' + [Environment]::NewLine + $logTail)
        }
    }
    return '; noca-services.log was not created'
}
function Read-LauncherStatus {
    if (-not (Test-Path -LiteralPath $statusPath)) {
        return $null
    }
    try {
        return (Get-Content -LiteralPath $statusPath -Raw -ErrorAction Stop | ConvertFrom-Json)
    } catch {
        return $null
    }
}
function Format-LauncherStatus {
    param($Status)
    if ($null -eq $Status) {
        return ''
    }
    $summary = '; launcher status: state=' + $Status.state
    if ($Status.stage) {
        $summary += ', stage=' + $Status.stage
    }
    if ($Status.message) {
        $summary += ', message=' + $Status.message
    }
    if ($null -ne $Status.exit_code) {
        $summary += ', exit_code=' + $Status.exit_code
    }
    return $summary
}
function Test-Health {
    param($Port, $Path)
    try {
        %s
        return $true
    } catch {
        return $false
    }
}
do {
    $missing = @()
    foreach ($port in 8000,8001,8002) {
        $ok = $false
        if (-not [string]::IsNullOrWhiteSpace($authToken)) {
            $healthPath = if ($port -eq 8000) { '/health/ready' } else { '/health' }
            $ok = Test-Health $port $healthPath
        } else {
            $listening = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue
            $ok = [bool]$listening
        }
        if (-not $ok) {
            $missing += $port
        }
    }
    $status = Read-LauncherStatus
    if ($null -ne $status -and $status.state -eq 'stalled') {
        Write-Output ('NOCA services launcher stalled' + (Format-LauncherStatus $status) + (Get-LogStatus))
        exit 1
    }
    if ($missing.Count -eq 0) {
        exit 0
    }
    if (Test-Path -LiteralPath $exitCodePath) {
        $exitCodeText = (Get-Content -LiteralPath $exitCodePath -Raw -ErrorAction SilentlyContinue).Trim()
        $exitCode = 0
	if ([int]::TryParse($exitCodeText, [ref]$exitCode)) {
	    if ($exitCode -ne 0) {
	        Write-Output ('NOCA services launcher failed with exit code ' + $exitCode + (Format-LauncherStatus $status) + (Get-LogStatus))
	        exit 1
	    }
	}
    }
    if ($null -ne $status -and $status.state -eq 'failed') {
        Write-Output ('NOCA services launcher failed' + (Format-LauncherStatus $status) + (Get-LogStatus))
        exit 1
    }
    if ($null -eq $status -and (Get-Date) -ge $statusDeadline) {
        Write-Output ('NOCA services launcher status was not created within %d seconds' + (Get-LogStatus))
        exit 1
    }
    if ((Get-Date) -ge $deadline) {
        Write-Output ('NOCA services are not listening on ports: ' + ($missing -join ', ') + (Format-LauncherStatus $status) + (Get-LogStatus))
        exit 1
    }
    Start-Sleep -Seconds 2
} while ($true)
`, serviceReadinessTimeoutSeconds, windowsServiceLaunchLogDeadlineSeconds, healthRequest, windowsServiceLaunchLogDeadlineSeconds)
}

func encodedPowerShellCommand(script string) string {
	return "powershell -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + encodePowerShellCommand(script)
}

func encodePowerShellCommand(script string) string {
	encoded := utf16.Encode([]rune(script))
	data := make([]byte, 0, len(encoded)*2)
	for _, value := range encoded {
		data = append(data, byte(value), byte(value>>8))
	}
	return base64.StdEncoding.EncodeToString(data)
}

func windowsJoinPath(parts ...string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.Trim(strings.TrimSpace(part), `\/`); part != "" {
			cleaned = append(cleaned, part)
		}
	}
	return strings.Join(cleaned, "/")
}

func (i RemoteServiceInstaller) refreshSecureLinuxAuth(ctx context.Context, client sshClient, opts ServiceAuthOptions, stageDir, token string) error {

	install := InstallOptions{Connection: opts.Connection, ServiceAuthToken: token, ServiceTLS: opts.ServiceTLS, SecureCredentials: true}
	if err := i.installSecureLinuxCredentials(ctx, client, install, stageDir); err != nil {
		return err
	}
	if i.openrc {
		if err := i.launchOpenRCServices(ctx, client, stageDir); err != nil {
			return err
		}
	} else if _, err := i.runCommand()(ctx, client, "sudo -n systemctl restart "+shellQuote(secureLinuxUnit(stageDir))); err != nil {
		return err
	}
	return i.verifySecureLinuxServices(ctx, client, stageDir, token)
}

func (i RemoteServiceInstaller) buildLinuxPlan(opts InstallOptions, version, fileName string) (string, string, string, string, string, string, string, string, error) {
	if i.openrc {
		return i.buildOpenRCPlan(version, fileName)
	}

	stageDir := path.Join(linuxServiceInstallRoot, version)
	remoteArchive := path.Join(stageDir, fileName)
	createCmd := fmt.Sprintf(
		"sudo install -d -m 0755 -o \"$(id -u)\" -g \"$(id -g)\" %s %s",
		shellQuote(linuxServiceInstallRoot),
		shellQuote(stageDir),
	)
	if i.local || opts.SecureCredentials {
		createCmd = strings.Replace(createCmd, "sudo install", "sudo -n install", 1)
	}
	extractCmd := fmt.Sprintf("tar -xzf %s -C %s", shellQuote(remoteArchive), shellQuote(stageDir))
	authCmd := linuxServiceAuthTokenCommand(stageDir, opts.ServiceAuthToken)
	hostSetupCmd := linuxHostSetupCommand(stageDir, opts.Connection.Password)
	if i.local || opts.SecureCredentials {
		hostSetupCmd = localLinuxHostSetupCommand(stageDir)
	}
	launchCmd := linuxServiceLaunchCommand(stageDir)
	if opts.SecureCredentials {
		launchCmd = secureLinuxLaunchCommand(stageDir)
	}
	verifyCmd := linuxServiceVerifyCommand(stageDir, opts.ServiceAuthToken)
	return stageDir, remoteArchive, createCmd, extractCmd, authCmd, hostSetupCmd, launchCmd, verifyCmd, nil
}
