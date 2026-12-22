// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/harnesscli"
	"github.com/NVIDIA/NOCA/internal/logview"
	"github.com/NVIDIA/NOCA/internal/managedgateway"
	"github.com/NVIDIA/NOCA/internal/openshell"
	"github.com/NVIDIA/NOCA/internal/sandbox"
	"github.com/NVIDIA/NOCA/internal/sandboxcfg"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
	"github.com/NVIDIA/NOCA/internal/vm"
)

var sandboxCmd = &cobra.Command{
	Use:   "sandbox",
	Short: "Manage sandboxes (provisioning, lifecycle, task execution)",
}

var gatewayCmd = &cobra.Command{
	Use:   "gateway",
	Short: "Manage the OpenShell gateway used by NOCA",
}

var gatewayStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show gateway status and information",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewayStatus(cmd.Context(), cmd.OutOrStdout())
	},
}

var gatewayStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the OpenShell gateway",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewayStart(cmd.Context(), cmd.OutOrStdout())
	},
}

var gatewayStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the NOCA-managed OpenShell gateway",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewayStop(cmd.Context(), cmd.OutOrStdout())
	},
}

var gatewayDestroyCmd = &cobra.Command{
	Use:   "destroy",
	Short: "Destroy the NOCA-managed OpenShell gateway",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewayDestroy(cmd.Context(), cmd.OutOrStdout(), mustGetBool(cmd, "yes"))
	},
}

var gatewayInfoCmd = &cobra.Command{
	Use:   "info",
	Short: "Show managed gateway details",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewayInfo(cmd.Context(), cmd.OutOrStdout())
	},
}

var gatewaySelectCmd = &cobra.Command{
	Use:   "select <gateway>",
	Short: "Restore and select the managed OpenShell gateway",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGatewaySelect(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var sandboxCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new sandbox pair (agent + target)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSandboxCreate(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), sandboxCreateFlags{
			name:       mustGetString(cmd, "name"),
			byovm:      mustGetString(cmd, "byovm"),
			codex:      mustGetBool(cmd, "codex"),
			baseTag:    mustGetString(cmd, "base-tag"),
			agentImage: mustGetString(cmd, "agent-image"),
			pullPolicy: mustGetString(cmd, "pull-policy"),
			lite:       mustGetBool(cmd, "lite"),
			parser:     mustGetBool(cmd, "parser"),

			skipImageVerification: mustGetBool(cmd, "skip-image-verification"),
		})
	},
}

var postCreateSandboxVMLink = maybePromptSandboxVMLink

var isInteractiveSession = func(stdout io.Writer) bool {
	stdoutFile, ok := stdout.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(stdoutFile.Fd()))
}

var promptForConfirmation = func(stdout io.Writer, prompt string) (bool, error) {
	if _, err := fmt.Fprint(stdout, prompt); err != nil {
		return false, err
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	value := strings.ToLower(strings.TrimSpace(line))
	return value == "y" || value == "yes", nil
}

var sandboxDestroyCmd = &cobra.Command{
	Use:   "destroy <target>",
	Short: "Tear down a sandbox pair",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		manager, err := newSandboxLifecycleManager(cmd.OutOrStdout())
		if err != nil {
			return err
		}
		if err := manager.Destroy(cmd.Context(), args[0]); err != nil {
			return err
		}
		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newSandboxDestroyJSON(args[0]))
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "destroyed sandbox %s\n", args[0]); err != nil {
			return err
		}
		return nil
	},
}

var sandboxEditCmd = &cobra.Command{
	Use:   "edit <target>",
	Short: "Update sandbox interface flags",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateSandboxEditModeFlags(cmd.Flags().Changed("lite")); err != nil {
			return err
		}
		parserEnabled, parserChanged, err := parserEditFlag(cmd)
		if err != nil {
			return err
		}
		return runSandboxEdit(cmd.Context(), cmd.OutOrStdout(), args[0], parserEnabled, parserChanged)
	},
}

var sandboxListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all sandboxes with their states",
	RunE: func(cmd *cobra.Command, args []string) error {
		manager, err := newSandboxLifecycleManager(cmd.OutOrStdout())
		if err != nil {
			return err
		}
		views, err := manager.List(cmd.Context())
		if err != nil {
			return err
		}
		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newSandboxListJSON(views))
		}
		if len(views) == 0 {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "No managed sandboxes tracked"); err != nil {
				return err
			}
			return nil
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		if _, err := fmt.Fprintln(tw, "NAME\tSTATE\tINTERFACE\tLINKED_VM\tPARSER\tOPENSHELL_VERSION\tAGENT\tSANDBOX_IMAGE\tBASE_IMAGE"); err != nil {
			return err
		}
		for _, view := range views {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\n", view.Record.ID, view.Record.State, sandboxInterfaceLabel(view.Record), view.Record.LinkedVM, view.Record.ParserEnabled, view.Record.OpenShellVersion, sandboxAgentLabel(view.Record), view.Record.SandboxPackage, sandboxBaseImageTag(view.Record)); err != nil {
				return err
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		return nil
	},
}

var sandboxStatusCmd = &cobra.Command{
	Use:   "status <target>",
	Short: "Show the current sandbox state and interface",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		manager, err := newSandboxLifecycleManager(cmd.OutOrStdout())
		if err != nil {
			return err
		}
		view, err := manager.Status(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newSandboxCreateJSON(view))
		}
		return renderSandboxStatus(cmd.OutOrStdout(), view)
	},
}

var sandboxInfoCmd = &cobra.Command{
	Use:   "info <target>",
	Short: "Show sandbox config and interface mode",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		manager, err := newSandboxLifecycleManager(cmd.OutOrStdout())
		if err != nil {
			return err
		}
		view, err := manager.Info(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if wantJSON() {
			return writeJSON(cmd.OutOrStdout(), newSandboxCreateJSON(view))
		}
		return renderSandboxView(cmd.OutOrStdout(), view)
	},
}

var sandboxToolsCmd = &cobra.Command{
	Use:   "tools <target>",
	Short: "List tools reported by the sandbox runtime",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSandboxTools(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var sandboxMCPCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Manage local MCP access for sandboxes",
}

var sandboxMCPSyncCmd = &cobra.Command{
	Use:   "sync <target>",
	Short: "Synchronize local MCP policy and discovery",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		manager, err := newSandboxLocalMCPSyncer(cmd.OutOrStdout())
		if err != nil {
			return err
		}
		if err := manager.SyncLocalMCP(cmd.Context(), args[0]); err != nil {
			return err
		}
		if err := restartSyncedRelay(cmd.Context(), args[0]); err != nil {
			return fmt.Errorf("MCP sync completed but managed relay restart failed: %w", err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "local MCP policy and discovery synchronized for %s\n", args[0])
		return err
	},
}

func sandboxAgentLabel(record sandbox.Record) string {
	// The interface column marks Lite sandboxes. Lite sandboxes without a runtime
	// predate Lite on the native agent and are unsupported; recreate them.
	if record.Lite && strings.TrimSpace(record.AgentRuntime) == "" {
		return "noca (recreate required)"
	}
	if record.AgentRuntime == sandboxpkg.RuntimeNative {
		return "noca-agent"
	}
	if strings.TrimSpace(record.AgentRuntime) == "codex" {
		return "codex"
	}
	return "noca"
}

func sandboxInterfaceLabel(record sandbox.Record) string {
	if record.Lite {
		return "lite"
	}
	return "regular"
}

func sandboxBaseImageTag(record sandbox.Record) string {
	image := strings.TrimSpace(record.SandboxBaseImage)
	if image == "" {
		image = sandboxpkg.DefaultSandboxBaseImage
		if strings.TrimSpace(record.AgentRuntime) == "codex" {
			image = sandboxpkg.CodexSandboxBaseImage
		}
	}
	return imageTag(image)
}

func imageTag(image string) string {
	image = strings.TrimSpace(image)
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon > lastSlash {
		return image[lastColon+1:]
	}
	return image
}

var sandboxModelCmd = &cobra.Command{
	Use:   "model <target>",
	Short: "Per-sandbox model alias overrides (not implemented)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return phaseNotImplemented("sandbox model")
	},
}

var sandboxLinkCmd = &cobra.Command{
	Use:   "link <sandbox> <vm>",
	Short: "Link a sandbox to a registered VM",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSandboxLink(cmd.Context(), cmd.OutOrStdout(), args[0], args[1])
	},
}

var sandboxUnlinkCmd = &cobra.Command{
	Use:   "unlink <sandbox>",
	Short: "Remove a sandbox's linked VM",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSandboxUnlink(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

var sandboxLogCmd = &cobra.Command{
	Use:   "log <target>",
	Short: "View sandbox logs",
	Long:  "Open the interactive sandbox log viewer. With --tail, print the most recent container log lines without starting another TUI.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		tail, _ := cmd.Flags().GetInt("tail")
		if cmd.Flags().Changed("tail") {
			if tail <= 0 {
				return errors.New("sandbox log --tail must be a positive integer")
			}
			return sandboxLogTailRunner(cmd.OutOrStdout(), args[0], tail)
		}
		return sandboxLogRunner(args[0])
	},
}

var sandboxLogRunner = runSandboxLogViewer
var sandboxLogTailRunner = runSandboxLogTail
var managedSandboxLogViewer = logview.RunManagedSandboxViewer
var simulatedSandboxLogViewer = logview.RunSimulatedSandboxViewer

func runSandboxLogViewer(target string) error {
	record, err := sandbox.NewStore(config.SandboxesPath()).GetSandbox(target)
	if err == nil && record.Mode == "managed" {
		runtime, err := resolveRuntimeForSandboxRecord(record, io.Discard)
		if err != nil {
			return err
		}
		return managedSandboxLogViewer(target, runtime)
	}
	return simulatedSandboxLogViewer(target)
}

func runSandboxLogTail(stdout io.Writer, target string, limit int) error {
	var source logview.DatasetLoader
	record, err := sandbox.NewStore(config.SandboxesPath()).GetSandbox(target)
	if err == nil && record.Mode == "managed" {
		runtime, err := resolveRuntimeForSandboxRecord(record, io.Discard)
		if err != nil {
			return err
		}
		source = logview.NewManagedSandboxLogSource(target, runtime)
	} else {
		source = logview.NewDefaultSimulatedSandboxLogSource(target)
	}

	data, err := source.Load()
	if err != nil {
		return err
	}
	for _, line := range tailLogLines(data.ContainerLines, limit) {
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			return err
		}
	}
	return nil
}

func tailLogLines(lines []string, limit int) []string {
	if limit >= len(lines) {
		return lines
	}
	return lines[len(lines)-limit:]
}

type gatewayCommandRunner interface {
	Run(context.Context, ...string) (openshell.Result, error)
}

var resolveGatewayRuntime = func(stdout io.Writer) (gatewayCommandRunner, error) {
	return openshell.ResolveRuntimeWithWriters(stdout, stdout)
}

func resolveManifestBoundRuntime(stdout, stderr io.Writer) (*managedgateway.BoundRuntime, error) {
	manifest, _, err := loadGatewayLifecycleState()
	if os.IsNotExist(err) {
		return nil, errors.New("no NOCA-managed gateway is configured; run `noca gateway start`")
	}
	if err != nil {
		return nil, err
	}
	if manifest.Lifecycle != "" && manifest.Lifecycle != managedgateway.LifecycleRunning {
		return nil, gatewayLifecycleActionError(manifest)
	}
	runtime, err := openshell.ResolveRuntimeWithWriters(stdout, stderr)
	if err != nil {
		return nil, err
	}
	// Manifest-level operations use the managed gateway's default workspace.
	// Pass it explicitly so an ambient OPENSHELL_WORKSPACE cannot redirect
	// post-create synchronization or other unrecorded operations.
	return managedgateway.NewBoundRuntime(runtime, manifest, "default")
}

func resolveManifestScopedCommandRuntime(stdout io.Writer) (gatewayCommandRunner, error) {
	manifest, _, err := loadGatewayLifecycleState()
	if os.IsNotExist(err) {
		return nil, errors.New("no NOCA-managed gateway is configured; run `noca gateway start`")
	}
	if err != nil {
		return nil, err
	}
	if manifest.Lifecycle != "" && manifest.Lifecycle != managedgateway.LifecycleRunning {
		return nil, gatewayLifecycleActionError(manifest)
	}
	runtime, err := resolveGatewayRuntime(stdout)
	if err != nil {
		return nil, err
	}
	// Router provider/inference configuration belongs to the managed default
	// workspace and must not inherit an arbitrary active OpenShell workspace.
	return managedgateway.NewScopedRuntime(runtime, manifest, "default")
}

func resolveRuntimeForSandboxRecord(record sandbox.Record, stdout io.Writer) (gatewayCommandRunner, error) {
	manifest, _, err := loadGatewayLifecycleState()
	if os.IsNotExist(err) {
		return nil, errors.New("no NOCA-managed gateway is configured; run `noca gateway start`")
	}
	if err != nil {
		return nil, err
	}
	if manifest.Lifecycle != "" && manifest.Lifecycle != managedgateway.LifecycleRunning {
		return nil, gatewayLifecycleActionError(manifest)
	}
	workspace, err := record.ManagedGatewayWorkspace(manifest.Name, manifest.Endpoint)
	if err != nil {
		return nil, err
	}
	runtime, err := resolveGatewayRuntime(stdout)
	if err != nil {
		return nil, err
	}
	return managedgateway.NewScopedRuntime(runtime, manifest, workspace)
}

func buildSandboxManager(stdout io.Writer) (*sandbox.Manager, error) {
	// Capture OpenShell stdout for parsing/rendering instead of streaming it
	// directly during list/status/info refreshes.
	runtime, err := resolveManifestBoundRuntime(io.Discard, stdout)
	if err != nil {
		return nil, err
	}
	packages := sandboxpkg.NewManager()
	packages.Stdout = stdout
	manager := sandbox.NewManager(
		sandbox.NewStore(config.SandboxesPath()),
		runtime,
		packages,
		stdout,
	)
	manager.RuntimeForRecord = func(record sandbox.Record) (sandbox.Runtime, error) {
		name, endpoint := runtime.ManagedGatewayIdentity()
		workspace, err := record.ManagedGatewayWorkspace(name, endpoint)
		if err != nil {
			return nil, err
		}
		return runtime.ForWorkspace(workspace)
	}
	return manager, nil
}

var newSandboxLifecycleManager = func(stdout io.Writer) (sandboxLifecycleManager, error) {
	return buildSandboxManager(stdout)
}

var newSandboxLocalMCPSyncer = func(stdout io.Writer) (sandboxLocalMCPSyncer, error) {
	return buildSandboxManager(stdout)
}

func awsEnvironmentEnabled() bool {
	return strings.TrimSpace(os.Getenv("AWS_ENV")) == "1"
}

type sandboxLinker interface {
	Link(context.Context, string, string) (sandbox.LinkResult, error)
	Unlink(context.Context, string) (sandbox.UnlinkResult, error)
	SuggestVM() (sandbox.Suggestion, error)
	EnsureLinkedForTask(string) (sandbox.Record, error)
}

func deliverSandboxToken(ctx context.Context, record sandbox.Record, token string) error {
	manifest, _, err := loadGatewayLifecycleState()
	if err != nil {
		return err
	}
	if manifest.Lifecycle != "" && manifest.Lifecycle != managedgateway.LifecycleRunning {
		return gatewayLifecycleActionError(manifest)
	}
	workspace, err := record.ManagedGatewayWorkspace(manifest.Name, manifest.Endpoint)
	if err != nil {
		return err
	}
	return sandboxcfg.DeliverServiceToken(ctx, manifest.DockerHost, record.OpenShellObjectID, manifest.Name, workspace, token)
}

func buildSandboxLinker(vms *vm.Store) *sandbox.Linker {
	linker := sandbox.NewLinker(sandbox.NewStore(config.SandboxesPath()), vms, nil)
	linker.DeliverToken = deliverSandboxToken
	linker.RuntimeForRecord = func(record sandbox.Record) (sandbox.ConfigRuntime, error) {
		return resolveRuntimeForSandboxRecord(record, io.Discard)
	}
	return linker
}

var newSandboxLinker = func() (sandboxLinker, error) {
	linker := buildSandboxLinker(vm.NewStore(config.VMsPath()))
	linker.ReconcileRelay = reconcileLinkedRelay
	return linker, nil
}

type sandboxLifecycleManager interface {
	CreateManaged(context.Context, sandbox.CreateOptions) (sandbox.View, error)
	Destroy(context.Context, string) error
	List(context.Context) ([]sandbox.View, error)
	Status(context.Context, string) (sandbox.View, error)
	Info(context.Context, string) (sandbox.View, error)
}

type sandboxLocalMCPSyncer interface {
	SyncLocalMCP(context.Context, string) error
}

type sandboxCreateFlags struct {
	name       string
	byovm      string
	codex      bool
	baseTag    string
	agentImage string
	pullPolicy string
	lite       bool
	parser     bool

	skipImageVerification bool
}

func init() {
	gatewayDestroyCmd.Flags().Bool("yes", false, "confirm destructive gateway or sandbox removal")
	sandboxCreateCmd.Flags().String("name", "", "Exact sandbox name (lowercase letters, digits, and hyphens; maximum 19 characters)")
	sandboxCreateCmd.Flags().String("byovm", "", "SSH target for Bring Your Own VM mode (user@host)")
	sandboxCreateCmd.Flags().Bool("codex", false, "Use the Codex sandbox image")
	sandboxCreateCmd.Flags().String("base-tag", "", "Agent image tag; defaults to latest")
	sandboxCreateCmd.Flags().String("agent-image", "", "NOCA agent image repository or full tag/digest reference")
	sandboxCreateCmd.Flags().String("pull-policy", "", "Sandbox image pull policy: always, missing, or never (default: always for latest, missing for versioned tags)")
	sandboxCreateCmd.Flags().Bool("skip-image-verification", false, "Skip agent image signature verification for this creation (allows unsigned development images)")
	sandboxCreateCmd.Flags().Bool("lite", false, "Create a Lite sandbox for direct service requests (task view, send and session)")
	sandboxCreateCmd.Flags().Bool("parser", false, "Enable screenshot parser for the sandbox agent")

	sandboxEditCmd.Flags().String("lite", "", "Unsupported after creation; select Lite mode with sandbox create")
	sandboxEditCmd.Flags().Bool("parser", false, "Enable screenshot parser for the sandbox agent")
	sandboxEditCmd.Flags().Bool("no-parser", false, "Disable screenshot parser for the sandbox agent")

	sandboxModelCmd.Flags().StringArray("set", nil, "Set model alias (alias=provider/model)")
	sandboxModelCmd.Flags().Bool("list", false, "List current model aliases")
	sandboxLogCmd.Flags().Int("tail", 0, "Print the most recent N container log lines without opening the interactive viewer")

	sandboxCmd.AddCommand(sandboxCreateCmd)
	sandboxCmd.AddCommand(sandboxDestroyCmd)
	sandboxCmd.AddCommand(sandboxEditCmd)
	sandboxCmd.AddCommand(sandboxListCmd)
	sandboxCmd.AddCommand(sandboxStatusCmd)
	sandboxCmd.AddCommand(sandboxInfoCmd)
	sandboxCmd.AddCommand(sandboxToolsCmd)
	sandboxMCPCmd.AddCommand(sandboxMCPSyncCmd)
	sandboxCmd.AddCommand(sandboxMCPCmd)
	sandboxCmd.AddCommand(sandboxModelCmd)
	sandboxCmd.AddCommand(sandboxLinkCmd)
	sandboxCmd.AddCommand(sandboxUnlinkCmd)
	sandboxCmd.AddCommand(sandboxLogCmd)
	gatewayCmd.AddCommand(gatewayStatusCmd)
	gatewayCmd.AddCommand(gatewayStartCmd)
	gatewayCmd.AddCommand(gatewayStopCmd)
	gatewayCmd.AddCommand(gatewayDestroyCmd)
	gatewayCmd.AddCommand(gatewayInfoCmd)
	gatewayCmd.AddCommand(gatewaySelectCmd)

	rootCmd.AddCommand(sandboxCmd)
	rootCmd.AddCommand(gatewayCmd)
}

func runSandboxCreate(ctx context.Context, stdout, stderr io.Writer, flags sandboxCreateFlags) error {
	if err := validateSandboxCreateFlags(flags); err != nil {
		return err
	}
	pullPolicy, err := sandboxpkg.ParsePullPolicy(flags.pullPolicy)
	if err != nil {
		return err
	}
	aws := awsEnvironmentEnabled()
	operationalOutput := stdout
	if wantJSON() {
		operationalOutput = stderr
	}
	view, err := createManagedSandbox(ctx, operationalOutput, flags, pullPolicy, aws)
	if err != nil {
		return err
	}
	if wantJSON() {
		return writeJSON(stdout, newSandboxCreateJSON(view))
	}
	return renderSandboxCreateResult(ctx, stdout, view)
}

func validateSandboxCreateFlags(flags sandboxCreateFlags) error {
	if err := sandboxpkg.ValidateAgentImageOptions(flags.agentImage, flags.baseTag, flags.codex); err != nil {
		return err
	}
	if flags.byovm != "" {
		return errors.New("sandbox create --byovm is not implemented in this managed-lifecycle phase")
	}
	if flags.codex && strings.TrimSpace(flags.baseTag) != "" {
		return errors.New("sandbox create --base-tag cannot be used with --codex")
	}
	if flags.codex && flags.lite {
		return errors.New("sandbox create --lite cannot be used with --codex")
	}
	if flags.codex && flags.parser {
		return errors.New("sandbox create --parser cannot be used with --codex")
	}
	return nil
}

func createManagedSandbox(ctx context.Context, output io.Writer, flags sandboxCreateFlags, pullPolicy sandboxpkg.PullPolicy, aws bool) (sandbox.View, error) {
	var view sandbox.View
	err := withGatewayMutation(ctx, func() error {
		manager, err := newSandboxLifecycleManager(output)
		if err != nil {
			return err
		}
		view, err = manager.CreateManaged(ctx, sandbox.CreateOptions{
			Name:       strings.TrimSpace(flags.name),
			AgentImage: strings.TrimSpace(flags.agentImage),
			Codex:      flags.codex, BaseTag: strings.TrimSpace(flags.baseTag), PullPolicy: pullPolicy,
			AWS: aws, Lite: flags.lite, Parser: flags.parser,

			SkipImageVerification: flags.skipImageVerification,
		})
		if err != nil {
			writeOpenShellErrorOutput(output, err)
		}
		return err
	})
	return view, err
}

func renderSandboxCreateResult(ctx context.Context, stdout io.Writer, view sandbox.View) error {
	if _, err := fmt.Fprintf(stdout, "created sandbox %s with OpenShell %s and package %s\n", view.Record.ID, view.Record.OpenShellVersion, view.Record.SandboxPackage); err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(view.OpenShellOutput); trimmed != "" && !strings.HasPrefix(trimmed, "Created sandbox:") {
		if _, err := fmt.Fprintf(stdout, "%s\n", trimmed); err != nil {
			return err
		}
	}

	if err := postCreateSandboxVMLink(ctx, stdout, view.Record.ID); err != nil {
		if _, writeErr := fmt.Fprintf(stdout, "Sandbox %s was created successfully but is still unlinked because VM linking failed. It was not destroyed.\n", view.Record.ID); writeErr != nil {
			return err
		}
		if _, writeErr := fmt.Fprintf(stdout, "Finish setup with `noca sandbox link %s <vm>`.\n", view.Record.ID); writeErr != nil {
			return err
		}
		return err
	}
	return nil
}

func parserEditFlag(cmd *cobra.Command) (bool, bool, error) {
	parserChanged := cmd.Flags().Changed("parser")
	noParserChanged := cmd.Flags().Changed("no-parser")
	if parserChanged && noParserChanged {
		return false, false, errors.New("use only one of --parser or --no-parser")
	}
	if parserChanged {
		return true, true, nil
	}
	if noParserChanged {
		return false, true, nil
	}
	return false, false, nil
}

func validateSandboxEditModeFlags(liteChanged bool) error {
	if liteChanged {
		return errors.New("sandbox edit cannot change --lite after creation: runtime conversion is not implemented; create a replacement with `noca sandbox create --lite`")
	}
	return nil
}

func runSandboxEdit(ctx context.Context, stdout io.Writer, target string, parserEnabled bool, parserChanged bool) error {
	if !parserChanged {
		return errors.New("sandbox edit requires at least one flag to change")
	}

	store := sandbox.NewStore(config.SandboxesPath())
	record, err := store.GetSandbox(target)
	if err != nil {
		return err
	}
	if record.AgentRuntime == "codex" {
		return errors.New("sandbox edit parser flags cannot be used with a Codex sandbox")
	}

	runtime, err := resolveRuntimeForSandboxRecord(record, io.Discard)
	if err != nil {
		return err
	}
	if err := sandboxcfg.SetSandboxParserEnabled(ctx, runtime, target, parserEnabled); err != nil {
		return err
	}

	record.ParserEnabled = parserEnabled
	now := time.Now()
	record.UpdatedAt = now
	record.LastRefreshAt = now
	if err := store.UpsertSandbox(record); err != nil {
		return err
	}

	state := "disabled"
	if parserEnabled {
		state = "enabled"
	}
	_, err = fmt.Fprintf(stdout, "Parser %s for sandbox %s\n", state, target)
	return err
}

func runSandboxLink(ctx context.Context, stdout io.Writer, sandboxID, vmID string) error {
	linker, err := newSandboxLinker()
	if err != nil {
		return err
	}
	result, err := linker.Link(ctx, sandboxID, vmID)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "Linked sandbox %s to VM %s (%s)\n", result.Sandbox.ID, result.VM.DisplayName, result.VM.Address); err != nil {
		return err
	}
	return nil
}

func runSandboxUnlink(ctx context.Context, stdout io.Writer, sandboxID string) error {
	linker, err := newSandboxLinker()
	if err != nil {
		return err
	}
	result, err := unlinkSandboxWithGatewayLock(ctx, linker, sandboxID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Unlinked sandbox %s from VM %s (%s)\n", result.Sandbox.ID, result.PreviousVM.DisplayName, result.PreviousVM.Address)
	return err
}

func unlinkSandboxWithGatewayLock(ctx context.Context, linker sandboxLinker, sandboxID string) (sandbox.UnlinkResult, error) {
	var result sandbox.UnlinkResult
	err := withGatewayMutation(ctx, func() error {
		var err error
		result, err = linker.Unlink(ctx, sandboxID)
		return err
	})
	return result, err
}

func runSandboxTools(ctx context.Context, stdout io.Writer, target string) error {
	record, err := sandbox.NewStore(config.SandboxesPath()).GetSandbox(target)
	if err != nil {
		return err
	}
	runtime, err := resolveRuntimeForSandboxRecord(record, io.Discard)
	if err != nil {
		return err
	}
	raw, err := (&harnesscli.Client{Runtime: runtime, AgentRuntime: record.AgentRuntime}).ToolCatalog(ctx, target, record.Lite)
	if err != nil {
		return err
	}
	if wantJSON() {
		return writeJSONPayload(stdout, raw)
	}
	return renderSandboxToolCatalog(stdout, raw)
}

type sandboxToolCatalog struct {
	Version int                `json:"version"`
	Tools   []sandboxToolEntry `json:"tools"`
}

type sandboxToolEntry struct {
	Name        string `json:"name"`
	Service     string `json:"service"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Available   bool   `json:"available"`
	Description string `json:"description"`
}

func renderSandboxToolCatalog(stdout io.Writer, raw json.RawMessage) error {
	var catalog sandboxToolCatalog
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return fmt.Errorf("decode sandbox tool catalog: %w", err)
	}
	if len(catalog.Tools) == 0 {
		_, err := fmt.Fprintln(stdout, "No tools reported")
		return err
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "NAME\tSERVICE\tMETHOD\tPATH\tAVAILABLE\tDESCRIPTION"); err != nil {
		return err
	}
	for _, tool := range catalog.Tools {
		description := tool.Description
		if tool.Method == "tool_call" {
			description = ""
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\n", tool.Name, tool.Service, tool.Method, tool.Path, tool.Available, description); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func renderSandboxView(stdout io.Writer, view sandbox.View) error {
	if err := renderSandboxCore(stdout, view); err != nil {
		return err
	}
	if err := renderSandboxIdentity(stdout, view); err != nil {
		return err
	}
	return renderSandboxLink(stdout, view)
}

func renderSandboxCore(stdout io.Writer, view sandbox.View) error {
	if _, err := fmt.Fprintf(stdout, "id: %s\n", view.Record.ID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "interface: %s\n", sandboxInterfaceLabel(view.Record)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "state: %s\n", view.Record.State); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "noca_version: %s\n", view.Record.NOCAVersion); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "openshell_version: %s\n", view.Record.OpenShellVersion); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "sandbox_package: %s\n", view.Record.SandboxPackage); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "sandbox_package_hash: %s\n", view.Record.SandboxPackageHash); err != nil {
		return err
	}
	if view.Record.AgentRuntime != "" {
		if _, err := fmt.Fprintf(stdout, "agent_runtime: %s\n", view.Record.AgentRuntime); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "host_platform: %s\n", view.Record.HostPlatform); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "parser_enabled: %t\n", view.Record.ParserEnabled); err != nil {
		return err
	}
	return nil
}

func renderSandboxIdentity(stdout io.Writer, view sandbox.View) error {
	if view.Record.OpenShellObjectID != "" {
		if _, err := fmt.Fprintf(stdout, "openshell_object_id: %s\n", view.Record.OpenShellObjectID); err != nil {
			return err
		}
	}
	if view.Record.Workspace != "" {
		if _, err := fmt.Fprintf(stdout, "workspace: %s\n", view.Record.Workspace); err != nil {
			return err
		}
	}
	if view.Record.GatewayName != "" {
		if _, err := fmt.Fprintf(stdout, "gateway: %s\n", view.Record.GatewayName); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "gateway_endpoint: %s\n", view.Record.GatewayEndpoint); err != nil {
			return err
		}
	}
	if view.Drifted {
		if _, err := fmt.Fprintf(stdout, "drifted: true\n"); err != nil {
			return err
		}
	}
	return nil
}

func renderSandboxLink(stdout io.Writer, view sandbox.View) error {
	if view.Record.LinkedVM != "" {
		if _, err := fmt.Fprintf(stdout, "linked_vm: %s\n", view.Record.LinkedVM); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "linked_vm_host: %s\n", view.Record.LinkedVMHost); err != nil {
			return err
		}
	}
	return nil
}

func renderSandboxStatus(stdout io.Writer, view sandbox.View) error {
	parserStatus := "disabled"
	if view.Record.ParserEnabled {
		parserStatus = "enabled"
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintf(tw, "Sandbox:\t%s\n", view.Record.ID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(tw, "State:\t%s\n", view.Record.State); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(tw, "Interface:\t%s\n", sandboxInterfaceLabel(view.Record)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(tw, "Parser:\t%s\n", parserStatus); err != nil {
		return err
	}
	return tw.Flush()
}

func writeOpenShellErrorOutput(stdout io.Writer, err error) {
	var openShellErr *sandbox.OpenShellError
	if !errors.As(err, &openShellErr) {
		return
	}
	if strings.TrimSpace(openShellErr.Output) == "" {
		return
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", strings.TrimSpace(openShellErr.Output))
}

func phaseNotImplemented(command string) error {
	return fmt.Errorf("%s is reserved for a later OpenShell integration phase", command)
}

func mustGetString(cmd *cobra.Command, name string) string {
	value, _ := cmd.Flags().GetString(name)
	return value
}

func mustGetInt(cmd *cobra.Command, name string) int {
	value, _ := cmd.Flags().GetInt(name)
	return value
}

func mustGetBool(cmd *cobra.Command, name string) bool {
	value, _ := cmd.Flags().GetBool(name)
	return value
}

func maybePromptSandboxVMLink(ctx context.Context, stdout io.Writer, sandboxID string) error {
	linker, err := newSandboxLinker()
	if err != nil {
		return err
	}
	if !isInteractiveSession(stdout) {
		_, err := fmt.Fprintf(stdout, "sandbox %s is not linked to a VM; use `noca sandbox link %s <vm>`\n", sandboxID, sandboxID)
		return err
	}

	suggestion, err := linker.SuggestVM()
	if err != nil {
		return reportVMLinkSuggestionError(stdout, sandboxID, err)
	}

	confirmed, err := promptForConfirmation(stdout, fmt.Sprintf("Link sandbox %s to VM %s (%s) now? [y/N]: ", sandboxID, suggestion.VM.DisplayName, suggestion.VM.Address))
	if err != nil {
		return err
	}
	if !confirmed {
		_, err := fmt.Fprintf(stdout, "sandbox %s is not linked to a VM; use `noca sandbox link %s <vm>`\n", sandboxID, sandboxID)
		return err
	}

	result, err := linker.Link(ctx, sandboxID, suggestion.VM.ID)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "Linked sandbox %s to VM %s (%s)\n", result.Sandbox.ID, result.VM.DisplayName, result.VM.Address); err != nil {
		return err
	}
	return nil
}

func reportVMLinkSuggestionError(stdout io.Writer, sandboxID string, err error) error {
	if !sandbox.IsSuggestVMUnavailable(err) {
		if _, writeErr := fmt.Fprintf(stdout, "Unable to suggest a VM for linking: %v\n", err); writeErr != nil {
			return writeErr
		}
		return err
	}
	if _, writeErr := fmt.Fprintln(stdout, "No available VMs for linking."); writeErr != nil {
		return writeErr
	}
	if _, writeErr := fmt.Fprintln(stdout, "Create one with `noca vm create` or `noca vm add`, or unlink an existing sandbox first."); writeErr != nil {
		return writeErr
	}
	_, writeErr := fmt.Fprintf(stdout, "Later link with `noca sandbox link %s <vm>`.\n", sandboxID)
	return writeErr
}

// ─── JSON output (consumed by the TUI runtime) ──────────────────────────────
//
// Field names intentionally mirror the decode structs in
// internal/tui/state/cli_backend.go. Keep them in sync; the TUI's 5-second
// lifecycle refresh fails if a key drifts.

type sandboxRecordJSON struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	State             string    `json:"state"`
	Interface         string    `json:"interface"`
	Image             string    `json:"image"`
	Region            string    `json:"region"`
	Gateway           string    `json:"gateway"`
	GatewayEndpoint   string    `json:"gateway_endpoint,omitempty"`
	Workspace         string    `json:"workspace,omitempty"`
	OpenShellObjectID string    `json:"openshell_object_id,omitempty"`
	SandboxPackage    string    `json:"sandbox_package"`
	OpenShellVersion  string    `json:"openshell_version"`
	AgentVersion      string    `json:"agent_version"`
	AgentRuntime      string    `json:"agent_runtime,omitempty"`
	ParserEnabled     bool      `json:"parser_enabled"`
	Agent             string    `json:"agent"`
	LastError         string    `json:"last_error"`
	VCPUs             int       `json:"vcpus"`
	RAMGi             int       `json:"ram_gib"`
	DiskGi            int       `json:"disk_gib"`
	BridgePort        int       `json:"bridge_port"`
	LinkedVM          string    `json:"linked_vm,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	StateEntered      time.Time `json:"state_entered"`
	LastRefreshAt     time.Time `json:"last_refresh_at"`

	ImageVerificationSkipped bool `json:"image_verification_skipped,omitempty"`
}

type bindingRecordJSON struct {
	SandboxID string     `json:"sandbox_id"`
	VMID      string     `json:"vm_id"`
	Role      string     `json:"role"`
	Since     *time.Time `json:"since,omitempty"`
}

type sandboxListJSON struct {
	Sandboxes []sandboxRecordJSON `json:"sandboxes"`
	Bindings  []bindingRecordJSON `json:"bindings"`
}

type sandboxCreateJSON struct {
	Sandbox sandboxRecordJSON `json:"sandbox"`
}

type sandboxDestroyJSON struct {
	Sandbox struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"sandbox"`
}

func newSandboxListJSON(views []sandbox.View) sandboxListJSON {
	out := sandboxListJSON{
		Sandboxes: make([]sandboxRecordJSON, 0, len(views)),
		Bindings:  make([]bindingRecordJSON, 0),
	}
	for _, view := range views {
		out.Sandboxes = append(out.Sandboxes, sandboxRecordToJSON(view.Record))
		if vmID := strings.TrimSpace(view.Record.LinkedVM); vmID != "" {
			binding := bindingRecordJSON{
				SandboxID: view.Record.ID,
				VMID:      vmID,
			}
			if since := sandboxBindingSince(view.Record); !since.IsZero() {
				binding.Since = &since
			}
			out.Bindings = append(out.Bindings, binding)
		}
	}
	sort.SliceStable(out.Sandboxes, func(i, j int) bool { return out.Sandboxes[i].ID < out.Sandboxes[j].ID })
	sort.SliceStable(out.Bindings, func(i, j int) bool {
		if out.Bindings[i].SandboxID == out.Bindings[j].SandboxID {
			return out.Bindings[i].VMID < out.Bindings[j].VMID
		}
		return out.Bindings[i].SandboxID < out.Bindings[j].SandboxID
	})
	return out
}

func newSandboxCreateJSON(view sandbox.View) sandboxCreateJSON {
	return sandboxCreateJSON{Sandbox: sandboxRecordToJSON(view.Record)}
}

func newSandboxDestroyJSON(id string) sandboxDestroyJSON {
	var out sandboxDestroyJSON
	out.Sandbox.ID = id
	out.Sandbox.State = "destroyed"
	return out
}

func sandboxRecordToJSON(r sandbox.Record) sandboxRecordJSON {
	gateway := strings.TrimSpace(r.GatewayName)
	if gateway == "" {
		gateway = "openshell"
	}
	return sandboxRecordJSON{
		ID:                r.ID,
		Name:              r.ID,
		State:             r.State,
		Interface:         sandboxInterfaceLabel(r),
		Image:             sandboxImageForJSON(r),
		Region:            "local",
		Gateway:           gateway,
		GatewayEndpoint:   r.GatewayEndpoint,
		Workspace:         r.Workspace,
		OpenShellObjectID: r.OpenShellObjectID,
		SandboxPackage:    r.SandboxPackage,
		OpenShellVersion:  r.OpenShellVersion,
		AgentVersion:      r.OpenShellVersion,
		AgentRuntime:      r.AgentRuntime,
		ParserEnabled:     r.ParserEnabled,
		Agent:             sandboxAgentLabel(r),
		VCPUs:             8,
		RAMGi:             16,
		DiskGi:            80,
		BridgePort:        8765,
		LinkedVM:          r.LinkedVM,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
		StateEntered:      sandboxStateEntered(r),
		LastRefreshAt:     r.LastRefreshAt,

		ImageVerificationSkipped: r.ImageVerificationSkipped,
	}
}

func sandboxImageForJSON(r sandbox.Record) string {
	if image := strings.TrimSpace(r.SandboxPackage); image != "" {
		return image
	}
	return "managed"
}

func sandboxStateEntered(r sandbox.Record) time.Time {
	if !r.LastRefreshAt.IsZero() {
		return r.LastRefreshAt
	}
	if !r.UpdatedAt.IsZero() {
		return r.UpdatedAt
	}
	return r.CreatedAt
}

func sandboxBindingSince(r sandbox.Record) time.Time {
	return r.LinkedAt
}
