// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package openshell

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed" // Enables the go:embed directive for compatibility.json.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/buildinfo"
	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
)

//go:embed compatibility.json
var compatibilityJSON []byte

const (
	Version                          = "v0.1.4"
	SupervisorImage                  = "ghcr.io/nvidia/openshell/supervisor@sha256:aa681d8264af6ee860e38349ed3c76609a51778eb6d0f02743df03787b80a290"
	defaultBinaryVersionProbeTimeout = 10 * time.Second
	linuxAMD64Platform               = "linux-amd64"
	linuxARM64Platform               = "linux-arm64"
	outputFlag                       = "--output"
	runCommandErrorFormat            = "run %s %s: %w: %s"
)

type manifest struct {
	SchemaVersion       int              `json:"schema_version"`
	OpenShellVersion    string           `json:"openshell_version"`
	ChecksumsURL        string           `json:"checksums_url"`
	GatewayChecksumsURL string           `json:"gateway_checksums_url"`
	SandboxChecksumsURL string           `json:"sandbox_checksums_url"`
	SandboxPackage      string           `json:"sandbox_package"`
	HostAlias           string           `json:"host_alias"`
	PolicyReadMode      string           `json:"policy_read_mode"`
	SupervisorImage     string           `json:"supervisor_image"`
	Assets              map[string]Asset `json:"assets"`
	GatewayAssets       map[string]Asset `json:"gateway_assets"`
	SandboxAssets       map[string]Asset `json:"sandbox_assets"`
}

type Compatibility struct {
	NOCAVersion         string           `json:"noca_version"`
	OpenShellVersion    string           `json:"openshell_version"`
	ChecksumsURL        string           `json:"checksums_url"`
	SandboxPackage      string           `json:"sandbox_package"`
	Assets              map[string]Asset `json:"assets"`
	GatewayChecksumsURL string           `json:"gateway_checksums_url,omitempty"`
	SandboxChecksumsURL string           `json:"sandbox_checksums_url,omitempty"`
	GatewayAssets       map[string]Asset `json:"gateway_assets,omitempty"`
	SandboxAssets       map[string]Asset `json:"sandbox_assets,omitempty"`
	HostAlias           string           `json:"host_alias,omitempty"`
	PolicyReadMode      string           `json:"policy_read_mode,omitempty"`
	SupervisorImage     string           `json:"supervisor_image,omitempty"`
}

type Asset struct {
	Platform string `json:"platform"`
	Filename string `json:"filename"`
	URL      string `json:"url"`
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type Runtime struct {
	compat     Compatibility
	asset      Asset
	httpClient *http.Client
	stdout     io.Writer
	stderr     io.Writer
	stdin      io.Reader
	execRunner func(context.Context, string, ...string) (Result, error)
	// versionProbeTimeout is optional and primarily supports bounded callers and
	// tests. A zero value uses defaultBinaryVersionProbeTimeout.
	versionProbeTimeout time.Duration
}

func CurrentCompatibility() (Compatibility, error) {
	return loadCompatibility()
}

func ResolveRuntime() (*Runtime, error) {
	return ResolveRuntimeWithWriters(os.Stdout, os.Stderr)
}

func ResolveRuntimeWithWriters(stdout, stderr io.Writer) (*Runtime, error) {
	compat, err := CurrentCompatibility()
	if err != nil {
		return nil, err
	}

	asset, err := assetForHost(compat)
	if err != nil {
		return nil, err
	}

	return &Runtime{
		compat:     compat,
		asset:      asset,
		httpClient: http.DefaultClient,
		stdout:     stdout,
		stderr:     stderr,
		stdin:      os.Stdin,
	}, nil
}

func (r *Runtime) CurrentCompatibility() Compatibility {
	return r.compat
}

func (r *Runtime) EnsureBinary(ctx context.Context) (string, error) {
	cacheDir, binaryPath, err := r.prepareBinaryCache()
	if err != nil {
		return "", err
	}
	if ready, err := r.reuseBinary(ctx, cacheDir, binaryPath); ready || err != nil {
		return pathIfReady(binaryPath, ready), err
	}
	if err := r.downloadBinary(ctx, cacheDir); err != nil {
		return "", err
	}
	if err := binaryReportsVersionWithTimeout(ctx, binaryPath, r.compat.OpenShellVersion, r.binaryVersionProbeTimeout()); err != nil {
		return "", err
	}

	return binaryPath, nil
}

func (r *Runtime) prepareBinaryCache() (string, string, error) {
	cacheDir, err := config.EnsureDir(config.OpenShellCacheDir(r.compat.OpenShellVersion, r.asset.Platform))
	if err != nil {
		return "", "", err
	}
	if err := os.Chmod(cacheDir, 0o700); err != nil {
		return "", "", err
	}
	return cacheDir, filepath.Join(cacheDir, "openshell"), nil
}

func (r *Runtime) reuseBinary(ctx context.Context, cacheDir, binaryPath string) (bool, error) {
	candidate := discoverExternalBinary(ctx, r.compat.OpenShellVersion, binaryPath, r.binaryVersionProbeTimeout())
	if candidate != "" {
		current, _ := filepath.EvalSymlinks(binaryPath)
		if current != candidate {
			if err := installCacheSymlink(cacheDir, binaryPath, candidate); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	if info, err := os.Stat(binaryPath); err == nil && info.Mode().IsRegular() {
		probeErr := binaryReportsVersionWithTimeout(ctx, binaryPath, r.compat.OpenShellVersion, r.binaryVersionProbeTimeout())
		if probeErr == nil {
			return true, nil
		}
		if !isConfirmedVersionMismatch(probeErr) {
			return false, fmt.Errorf("validate cached OpenShell binary without replacing it: %w", probeErr)
		}
	}
	if _, err := os.Lstat(binaryPath); err == nil {
		if err := os.Remove(binaryPath); err != nil {
			return false, fmt.Errorf("remove stale OpenShell cache entry: %w", err)
		}
	}
	return false, nil
}

func (r *Runtime) downloadBinary(ctx context.Context, cacheDir string) error {
	if r.stdout != nil {
		if _, err := fmt.Fprintf(r.stdout, "pulling pinned OpenShell %s for %s\n", r.compat.OpenShellVersion, r.asset.Platform); err != nil {
			return fmt.Errorf("announce OpenShell download: %w", err)
		}
	}
	archiveBytes, err := r.download(ctx, r.asset.URL)
	if err != nil {
		return fmt.Errorf("download OpenShell archive: %w", err)
	}
	checksumsBytes, err := r.download(ctx, r.compat.ChecksumsURL)
	if err != nil {
		return fmt.Errorf("download OpenShell checksums: %w", err)
	}
	wantChecksum, err := checksumForFilename(checksumsBytes, r.asset.Filename)
	if err != nil {
		return err
	}
	gotChecksum := sha256.Sum256(archiveBytes)
	if hex.EncodeToString(gotChecksum[:]) != wantChecksum {
		return fmt.Errorf("OpenShell archive checksum mismatch for %s", r.asset.Filename)
	}
	if err := extractBinary(archiveBytes, cacheDir); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(cacheDir, "openshell"), 0o700); err != nil {
		return fmt.Errorf("chmod OpenShell binary: %w", err)
	}
	return nil
}

// EnsureGatewayBinary resolves the fixed host gateway executable. Compatible
// externally installed binaries may be reused through a cache symlink and are
// never modified.
func (r *Runtime) EnsureGatewayBinary(ctx context.Context) (string, error) {
	asset, ok := r.compat.GatewayAssets[runtime.GOOS+"-"+runtime.GOARCH]
	if !ok {
		return "", fmt.Errorf("OpenShell gateway %s is unsupported on %s-%s", Version, runtime.GOOS, runtime.GOARCH)
	}
	cacheDir, err := config.EnsureDir(config.OpenShellCacheDir(Version, asset.Platform))
	if err != nil {
		return "", err
	}
	return r.ensureComponent(ctx, asset, r.compat.GatewayChecksumsURL, cacheDir, "openshell-gateway", "NEMOCLAW_OPENSHELL_GATEWAY_BIN", true)
}

// EnsureSandboxBinary downloads the Linux supervisor matching the Docker
// daemon architecture, which can differ from the host architecture on macOS.
func (r *Runtime) EnsureSandboxBinary(ctx context.Context, dockerArch string) (string, error) {
	platform := "linux-" + normalizeArch(dockerArch)
	asset, ok := r.compat.SandboxAssets[platform]
	if !ok {
		return "", fmt.Errorf("OpenShell sandbox %s is unsupported for Docker architecture %q", Version, dockerArch)
	}
	cacheDir, err := config.EnsureDir(filepath.Join(config.OpenShellRootDir(), Version, "supervisor", platform))
	if err != nil {
		return "", err
	}
	probeOnHost := runtime.GOOS == "linux" && normalizeArch(runtime.GOARCH) == normalizeArch(dockerArch)
	return r.ensureComponent(ctx, asset, r.compat.SandboxChecksumsURL, cacheDir, "openshell-sandbox", "NEMOCLAW_OPENSHELL_SANDBOX_BIN", probeOnHost)
}

func normalizeArch(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "x86_64", "x86-64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func (r *Runtime) ensureComponent(ctx context.Context, asset Asset, checksumsURL, cacheDir, binaryName, overrideEnv string, probeOnHost bool) (string, error) {
	path := filepath.Join(cacheDir, binaryName)
	if ready, err := r.installComponentOverride(ctx, cacheDir, path, overrideEnv, probeOnHost); ready || err != nil {
		return pathIfReady(path, ready), err
	}
	if ready, err := r.validateCachedComponent(ctx, path, binaryName, probeOnHost); ready || err != nil {
		return pathIfReady(path, ready), err
	}
	if err := r.downloadAndExtractComponent(ctx, asset, checksumsURL, cacheDir, binaryName); err != nil {
		return "", err
	}
	if err := r.verifyAndRecordComponent(ctx, path, binaryName, probeOnHost); err != nil {
		return "", err
	}
	return path, nil
}

func pathIfReady(path string, ready bool) string {
	if ready {
		return path
	}
	return ""
}

func (r *Runtime) installComponentOverride(ctx context.Context, cacheDir, path, overrideEnv string, probeOnHost bool) (bool, error) {
	override := strings.TrimSpace(os.Getenv(overrideEnv))
	if !probeOnHost || !filepath.IsAbs(override) {
		return false, nil
	}
	resolved, err := filepath.EvalSymlinks(override)
	if err != nil || binaryReportsVersionWithTimeout(ctx, resolved, Version, r.binaryVersionProbeTimeout()) != nil {
		return false, nil
	}
	if err := installCacheSymlink(cacheDir, path, resolved); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runtime) validateCachedComponent(ctx context.Context, path, binaryName string, probeOnHost bool) (bool, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return false, nil
	}
	if probeOnHost {
		probeErr := binaryReportsVersionWithTimeout(ctx, path, Version, r.binaryVersionProbeTimeout())
		if probeErr == nil {
			return true, nil
		}
		if !isConfirmedVersionMismatch(probeErr) {
			return false, fmt.Errorf("validate cached %s without replacing it: %w", binaryName, probeErr)
		}
	} else if cachedHashMatches(path) {
		return true, nil
	}
	if err := os.Remove(path); err != nil {
		return false, fmt.Errorf("remove mismatched cached %s: %w", binaryName, err)
	}
	return false, nil
}

func (r *Runtime) downloadAndExtractComponent(ctx context.Context, asset Asset, checksumsURL, cacheDir, binaryName string) error {
	archive, err := r.download(ctx, asset.URL)
	if err != nil {
		return fmt.Errorf("download %s: %w", binaryName, err)
	}
	checksums, err := r.download(ctx, checksumsURL)
	if err != nil {
		return fmt.Errorf("download %s checksums: %w", binaryName, err)
	}
	want, err := checksumForFilename(checksums, asset.Filename)
	if err != nil {
		return err
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("OpenShell archive checksum mismatch for %s", asset.Filename)
	}
	if err := extractNamedBinary(archive, cacheDir, binaryName); err != nil {
		return err
	}
	return nil
}

func (r *Runtime) verifyAndRecordComponent(ctx context.Context, path, binaryName string, probeOnHost bool) error {
	if probeOnHost {
		if err := binaryReportsVersionWithTimeout(ctx, path, Version, r.binaryVersionProbeTimeout()); err != nil {
			if isConfirmedVersionMismatch(err) {
				_ = os.Remove(path)
			}
			return fmt.Errorf("verify downloaded %s: %w", binaryName, err)
		}
	}
	binaryHash, err := hashFile(path)
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := writeAtomicFile(path+".sha256", []byte(binaryHash+"\n"), 0o600); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func cachedHashMatches(path string) bool {
	want, err := os.ReadFile(path + ".sha256")
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}\n$`).Match(want) {
		return false
	}
	got, err := hashFile(path)
	return err == nil && got == strings.TrimSpace(string(want))
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeAtomicFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".openshell-metadata-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func installCacheSymlink(cacheDir, binaryPath, target string) error {
	placeholder, err := os.CreateTemp(cacheDir, ".openshell-link-*")
	if err != nil {
		return err
	}
	tmp := placeholder.Name()
	if err := placeholder.Close(); err != nil {
		return err
	}
	if err := os.Remove(tmp); err != nil {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("link external OpenShell binary: %w", err)
	}
	if err := os.Rename(tmp, binaryPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install OpenShell binary link: %w", err)
	}
	dir, err := os.Open(cacheDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func discoverExternalBinary(ctx context.Context, version, cachePath string, probeTimeout time.Duration) string {
	var candidates []string
	if explicit := strings.TrimSpace(os.Getenv("NEMOCLAW_OPENSHELL_BIN")); filepath.IsAbs(explicit) {
		candidates = append(candidates, explicit)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "openshell"))
	}
	if xdgBin := strings.TrimSpace(os.Getenv("XDG_BIN_HOME")); filepath.IsAbs(xdgBin) {
		candidates = append(candidates, filepath.Join(xdgBin, "openshell"))
	}
	if path, err := exec.LookPath("openshell"); err == nil {
		candidates = append(candidates, path)
	}
	candidates = append(candidates, "/opt/homebrew/bin/openshell", "/usr/local/bin/openshell", "/usr/bin/openshell")

	seen := map[string]bool{}
	for _, candidate := range candidates {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil || resolved == cachePath || seen[resolved] {
			continue
		}
		seen[resolved] = true
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		err = binaryReportsVersionWithTimeout(ctx, resolved, version, probeTimeout)
		if err == nil {
			return resolved
		}
	}
	return ""
}

func binaryReportsVersionWithTimeout(ctx context.Context, path, version string, timeout time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := binaryReportsVersion(probeCtx, path, version)
	if probeCtx.Err() != nil {
		return fmt.Errorf("probe OpenShell binary %s was inconclusive: %w", path, probeCtx.Err())
	}
	return err
}

type binaryVersionMismatchError struct {
	path     string
	reported string
	want     string
}

func (e *binaryVersionMismatchError) Error() string {
	return fmt.Sprintf("OpenShell binary %s reports %q, want exactly %s", e.path, e.reported, e.want)
}

func isConfirmedVersionMismatch(err error) bool {
	var mismatch *binaryVersionMismatchError
	return errors.As(err, &mismatch)
}

func binaryReportsVersion(ctx context.Context, path, version string) error {
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("probe OpenShell binary %s: %w", path, err)
	}
	want := strings.TrimPrefix(version, "v")
	reported := strings.TrimSpace(string(out))
	fields := strings.Fields(reported)
	if len(fields) == 0 || strings.TrimPrefix(fields[len(fields)-1], "v") != want {
		return &binaryVersionMismatchError{path: path, reported: reported, want: version}
	}
	return nil
}

func (r *Runtime) binaryVersionProbeTimeout() time.Duration {
	if r.versionProbeTimeout > 0 {
		return r.versionProbeTimeout
	}
	return defaultBinaryVersionProbeTimeout
}

// RunQuiet captures output without streaming it to the terminal. Errors retain
// the captured stderr so callers can report unexpected failures.
func (r *Runtime) RunQuiet(ctx context.Context, args ...string) (Result, error) {
	quiet := *r
	quiet.stdout, quiet.stderr = io.Discard, io.Discard
	return quiet.Run(ctx, args...)
}

func (r *Runtime) Run(ctx context.Context, args ...string) (Result, error) {
	binaryPath, err := r.EnsureBinary(ctx)
	if err != nil {
		return Result{}, err
	}

	runner := r.execRunner
	if runner == nil {
		runner = r.runCommand
	}

	return runner(ctx, binaryPath, args...)
}

// RunWithInput carries secret-bearing payloads on stdin, with diagnostics withheld.
func (r *Runtime) RunWithInput(ctx context.Context, input io.Reader, args ...string) (Result, error) {
	binary, err := r.EnsureBinary(ctx)
	if err != nil {
		return Result{}, err
	}
	command := exec.CommandContext(ctx, binary, args...)
	command.Stdin = input
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = io.Discard
	err = command.Run()
	result := Result{Stdout: stdout.String()}
	if command.ProcessState != nil {
		result.ExitCode = command.ProcessState.ExitCode()
	}
	if err != nil {
		return Result{}, errors.New("OpenShell stdin operation failed (diagnostics withheld)")
	}
	return result, nil
}

// RunWithEnv executes the pinned CLI with narrowly scoped environment
// overrides, used when importing an existing local mTLS bundle.
// Stream connects a long-running command to the caller's own pipes.
func (r *Runtime) Stream(ctx context.Context, input io.Reader, output, diagnostics io.Writer, args ...string) error {
	binary, err := r.EnsureBinary(ctx)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, binary, args...)
	command.Stdin, command.Stdout, command.Stderr = input, output, diagnostics
	return command.Run()
}

func (r *Runtime) RunWithEnv(ctx context.Context, env map[string]string, args ...string) (Result, error) {
	binaryPath, err := r.EnsureBinary(ctx)
	if err != nil {
		return Result{}, err
	}
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = io.MultiWriter(&stdout, writerOrDiscard(r.stdout))
	cmd.Stderr = io.MultiWriter(&stderr, writerOrDiscard(r.stderr))
	err = cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return result, fmt.Errorf(runCommandErrorFormat, binaryPath, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return result, nil
}

func (r *Runtime) CreateSandboxUntilReady(ctx context.Context, id, packagePath string) (Result, error) {
	return r.CreateSandboxUntilReadyWithEnv(ctx, id, packagePath, nil)
}

func (r *Runtime) CreateSandboxUntilReadyWithEnv(ctx context.Context, id, packagePath string, env map[string]string) (Result, error) {
	binaryPath, err := r.EnsureBinary(ctx)
	if err != nil {
		return Result{}, err
	}

	return r.createSandboxUntilReady(ctx, binaryPath, id, packagePath, env)
}

func (r *Runtime) CreateSandboxOwnedWithEnv(ctx context.Context, id, packagePath string, env, labels map[string]string) (Result, error) {
	return r.CreateSandboxOwnedAtGatewayWithEnv(ctx, "", "", "default", id, packagePath, env, labels)
}

func (r *Runtime) CreateSandboxOwnedAtGatewayWithEnv(ctx context.Context, gatewayName, gatewayEndpoint, workspace, id, packagePath string, env, labels map[string]string) (Result, error) {
	binary, err := r.EnsureBinary(ctx)
	if err != nil {
		return Result{}, err
	}
	image, err := r.buildSandboxImage(ctx, packagePath, env)
	if err != nil {
		return Result{}, err
	}
	args := make([]string, 0, 16+2*len(labels))
	if gatewayName != "" && gatewayEndpoint != "" {
		args = append(args, "--gateway", gatewayName, "--gateway-endpoint", gatewayEndpoint)
	}
	if workspace != "" {
		args = append(args, "--workspace", workspace)
	}
	args = append(args, "sandbox", "create", "--name", id, "--from", image, "--policy", filepath.Join(packagePath, "policy.yaml"), "--no-tty", "--no-auto-providers")
	// The supervisor replaces the image HOME with its writable workspace before
	// starting the SSH login shell. Configure HOME in the workload environment so
	// startup files remain immutable; env below belongs to the host CLI process.
	// The package also supplies settings needed by SSH commands, such as the
	// skill directory, because image ENV is not carried into their environment.
	args = append(args, sandboxEnvArgs(packagePath)...)
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--label", key+"="+labels[key])
	}
	args = append(args, outputFlag, "json")
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = io.MultiWriter(&stdout, writerOrDiscard(r.stdout))
	cmd.Stderr = io.MultiWriter(&stderr, writerOrDiscard(r.stderr))
	err = cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return result, fmt.Errorf(runCommandErrorFormat, binary, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return result, nil
}

func loadCompatibility() (Compatibility, error) {
	var data manifest
	decoder := json.NewDecoder(bytes.NewReader(compatibilityJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&data); err != nil {
		return Compatibility{}, fmt.Errorf("decode OpenShell release manifest: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Compatibility{}, errors.New("decode OpenShell release manifest: trailing data")
	}
	if data.SchemaVersion != 1 || data.OpenShellVersion != Version || data.HostAlias != "host.openshell.internal" || data.PolicyReadMode != "base" {
		return Compatibility{}, errors.New("invalid embedded OpenShell v0.1.4 release manifest")
	}
	if !strings.Contains(data.SupervisorImage, "@sha256:") {
		return Compatibility{}, errors.New("OpenShell supervisor image must be digest-pinned")
	}
	if err := validateAssetSet(data.Assets, []string{"darwin-arm64", linuxAMD64Platform, linuxARM64Platform}); err != nil {
		return Compatibility{}, fmt.Errorf("CLI assets: %w", err)
	}
	if err := validateAssetSet(data.GatewayAssets, []string{"darwin-arm64", linuxAMD64Platform, linuxARM64Platform}); err != nil {
		return Compatibility{}, fmt.Errorf("gateway assets: %w", err)
	}
	if err := validateAssetSet(data.SandboxAssets, []string{linuxAMD64Platform, linuxARM64Platform}); err != nil {
		return Compatibility{}, fmt.Errorf("sandbox assets: %w", err)
	}
	return Compatibility{
		NOCAVersion: buildinfo.Version, OpenShellVersion: data.OpenShellVersion,
		ChecksumsURL: data.ChecksumsURL, SandboxPackage: data.SandboxPackage, Assets: data.Assets,
		GatewayChecksumsURL: data.GatewayChecksumsURL, SandboxChecksumsURL: data.SandboxChecksumsURL,
		GatewayAssets: data.GatewayAssets, SandboxAssets: data.SandboxAssets,
		HostAlias:      data.HostAlias,
		PolicyReadMode: data.PolicyReadMode, SupervisorImage: data.SupervisorImage,
	}, nil
}

func validateAssetSet(assets map[string]Asset, platforms []string) error {
	if len(assets) != len(platforms) {
		return fmt.Errorf("want exactly %d platform assets", len(platforms))
	}
	for _, platform := range platforms {
		asset, ok := assets[platform]
		if !ok || asset.Platform != platform || asset.Filename == "" || !strings.HasPrefix(asset.URL, "https://github.com/NVIDIA/OpenShell/releases/download/v0.1.4/") {
			return fmt.Errorf("invalid asset for %s", platform)
		}
	}
	return nil
}

func assetForHost(compat Compatibility) (Asset, error) {
	key := runtime.GOOS + "-" + runtime.GOARCH
	asset, ok := compat.Assets[key]
	if !ok {
		return Asset{}, fmt.Errorf(
			"OpenShell %s is not supported on host platform %s; NOCA sandbox management is unavailable on this platform",
			compat.OpenShellVersion,
			key,
		)
	}

	return asset, nil
}

func (r *Runtime) download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d for %s", resp.StatusCode, url)
	}

	const maxDownload = 256 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownload {
		return nil, fmt.Errorf("download from %s exceeds 256 MiB", url)
	}
	return data, nil
}

func checksumForFilename(checksums []byte, filename string) (string, error) {
	if len(checksums) > 1<<20 {
		return "", errors.New("OpenShell checksum manifest exceeds 1 MiB")
	}
	want := ""
	checksumPattern := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		candidate := strings.TrimPrefix(fields[1], "*")
		if candidate == filename {
			if want != "" {
				return "", fmt.Errorf("duplicate checksum for %s", filename)
			}
			if !checksumPattern.MatchString(fields[0]) {
				return "", fmt.Errorf("invalid SHA-256 checksum for %s", filename)
			}
			want = fields[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("checksum for %s not found in OpenShell checksums", filename)
	}
	return want, nil
}

func extractBinary(archiveBytes []byte, dstDir string) error {
	return extractNamedBinary(archiveBytes, dstDir, "openshell")
}

func extractNamedBinary(archiveBytes []byte, dstDir, binaryName string) error {
	gzr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return fmt.Errorf("open OpenShell archive: %w", err)
	}
	defer func() {
		_ = gzr.Close()
	}()

	tmp, err := extractNamedBinaryTemp(tar.NewReader(gzr), dstDir, binaryName)
	if err != nil {
		return err
	}
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	if err := os.Rename(tmp, filepath.Join(dstDir, binaryName)); err != nil {
		return fmt.Errorf("install OpenShell binary: %w", err)
	}
	tmp = ""
	return syncDirectory(dstDir)
}

func extractNamedBinaryTemp(tr *tar.Reader, dstDir, binaryName string) (tmp string, resultErr error) {
	defer func() {
		if resultErr != nil && tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return tmp, fmt.Errorf("read OpenShell archive: %w", err)
		}
		tmp, err = extractArchiveEntry(tr, hdr, dstDir, binaryName, tmp)
		if err != nil {
			return tmp, err
		}
	}
	if tmp == "" {
		return "", fmt.Errorf("OpenShell archive did not contain %s", binaryName)
	}
	return tmp, nil
}

func extractArchiveEntry(reader io.Reader, header *tar.Header, dstDir, binaryName, currentTemp string) (string, error) {
	if filepath.Base(header.Name) != binaryName {
		return currentTemp, nil
	}
	if currentTemp != "" {
		return currentTemp, fmt.Errorf("OpenShell archive contains duplicate %s entries", binaryName)
	}
	if !header.FileInfo().Mode().IsRegular() {
		return currentTemp, fmt.Errorf("OpenShell archive entry %s is not a regular file", header.Name)
	}
	return writeArchiveBinary(reader, dstDir)
}

func writeArchiveBinary(reader io.Reader, dstDir string) (string, error) {
	file, err := os.CreateTemp(dstDir, ".openshell-component-*")
	if err != nil {
		return "", fmt.Errorf("create OpenShell binary: %w", err)
	}
	tmp := file.Name()
	if err := file.Chmod(0o755); err != nil {
		_ = file.Close()
		return tmp, err
	}
	if _, err := io.Copy(file, reader); err != nil {
		_ = file.Close()
		return tmp, fmt.Errorf("write OpenShell binary: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return tmp, fmt.Errorf("sync OpenShell binary: %w", err)
	}
	if err := file.Close(); err != nil {
		return tmp, fmt.Errorf("close OpenShell binary: %w", err)
	}
	return tmp, nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (r *Runtime) runCommand(ctx context.Context, binary string, args ...string) (Result, error) {
	return r.runCommandWithIO(ctx, binary, r.stdout, r.stderr, args...)
}

func (r *Runtime) runCommandWithIO(ctx context.Context, binary string, stdoutWriter, stderrWriter io.Writer, args ...string) (Result, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if shouldAttachStdin(args) {
		cmd.Stdin = r.stdin
	}
	cmd.Stdout = io.MultiWriter(&stdout, writerOrDiscard(stdoutWriter))
	cmd.Stderr = io.MultiWriter(&stderr, writerOrDiscard(stderrWriter))

	err := cmd.Run()
	result := Result{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}

	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}

	if err != nil {
		return result, fmt.Errorf(runCommandErrorFormat, binary, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return result, nil
}

func (r *Runtime) createSandboxUntilReady(ctx context.Context, binary, id, packagePath string, env map[string]string) (Result, error) {
	fromPath, err := r.buildSandboxImage(ctx, packagePath, env)
	if err != nil {
		return Result{}, err
	}
	policyPath := filepath.Join(packagePath, "policy.yaml")
	args := []string{"sandbox", "create", "--name", id, "--from", fromPath, "--policy", policyPath, "--no-tty", "--no-auto-providers", outputFlag, "json"}
	args = append(args, sandboxEnvArgs(packagePath)...)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = io.MultiWriter(&stdout, writerOrDiscard(r.stdout))
	cmd.Stderr = io.MultiWriter(&stderr, writerOrDiscard(r.stderr))

	err = cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return result, fmt.Errorf(runCommandErrorFormat, binary, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return result, nil
}

// isSandboxReady is retained as a read-only verifier for callers and tests. It
// is not used to race or terminate `sandbox create`; v0.1.4 waits for Ready.
func (r *Runtime) isSandboxReady(ctx context.Context, binary, id string) (bool, error) {
	result, err := r.runCommandWithIO(ctx, binary, io.Discard, io.Discard, "sandbox", "get", id, outputFlag, "json")
	if err != nil {
		return false, err
	}
	var value struct {
		Name  string `json:"name"`
		Phase string `json:"phase"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &value); err != nil {
		return false, fmt.Errorf("decode OpenShell sandbox status: %w", err)
	}
	return value.Name == id && strings.EqualFold(value.Phase, "ready"), nil
}

func shouldAttachStdin(args []string) bool {
	return len(args) >= 2 && args[0] == "sandbox" && args[1] == "connect"
}

func writerOrDiscard(writer io.Writer) io.Writer {
	if writer == nil {
		return io.Discard
	}
	return writer
}

// sandboxEnvArgs passes the package's optional sandbox.env KEY=VALUE lines to
// OpenShell. They are non-secret runtime settings such as HOME.
func sandboxEnvArgs(packagePath string) []string {
	data, err := os.ReadFile(filepath.Join(packagePath, "sandbox.env"))
	if err != nil {
		return nil
	}
	var args []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		args = append(args, "--env", line)
	}
	return args
}

// buildSandboxImage leaves registry credentials in the host environment only.
// Docker's cache keys include the immutable verified FROM and generated context.
func (r *Runtime) buildSandboxImage(ctx context.Context, packagePath string, env map[string]string) (string, error) {
	hash, err := sandboxpkg.DirectoryHash(packagePath)
	if err != nil {
		return "", fmt.Errorf("hash sandbox build context: %w", err)
	}
	image := "localhost/noca/agent:" + hash
	cmd := exec.CommandContext(ctx, "docker", "build", "--tag", image, "--file", filepath.Join(packagePath, "Dockerfile"), packagePath)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdout = writerOrDiscard(r.stdout)
	cmd.Stderr = writerOrDiscard(r.stderr)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("build sandbox image: %w", err)
	}
	inspect := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", `{"id":"{{.Id}}","os":"{{.Os}}","architecture":"{{.Architecture}}"}`, image)
	inspect.Env = cmd.Env
	data, err := inspect.Output()
	if err != nil {
		return "", fmt.Errorf("inspect built sandbox image: %w", err)
	}
	var built struct {
		ID           string `json:"id"`
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	}
	if err := json.Unmarshal(data, &built); err != nil {
		return "", fmt.Errorf("decode built sandbox image: %w", err)
	}
	digest := strings.TrimPrefix(built.ID, "sha256:")
	if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size || digest == built.ID || built.OS != "linux" || (built.Architecture != "amd64" && built.Architecture != "arm64") {
		return "", errors.New("docker build did not produce a supported Linux image with an immutable SHA-256 ID")
	}
	// Address the exact inspected image, even if its cache tag is moved later.
	return built.ID, nil
}
