// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/vm"
)

type offManager interface {
	List(context.Context) ([]vm.Record, error)
	ReleaseScreen(context.Context)
	VoiceOff(context.Context) (vm.VoiceStatus, error)
	TargetOff(context.Context, string) error
}

type offReport struct {
	Off      bool     `json:"off"`
	Problems []string `json:"problems,omitempty"`
	Targets  []string `json:"targets,omitempty"`
}

// Tests replace these two, so they never reach the session they run in.
var (
	stopGatewayQuietly = func(ctx context.Context) error { return runGatewayStop(ctx, io.Discard) }
	notifyDesktop      = func(ctx context.Context, title, body string) error {
		return exec.CommandContext(ctx, "notify-send", "--app-name=NOCA", "--icon=system-shutdown", title, body).Run()
	}
)

// turnOff goes on after a failure, so one stuck part never keeps the others running.
func turnOff(ctx context.Context, manager offManager) offReport {
	var report offReport
	check := func(what string, err error) {
		if err != nil {
			report.Problems = append(report.Problems, fmt.Sprintf("%s: %v", what, err))
		}
	}
	manager.ReleaseScreen(ctx)
	_, err := manager.VoiceOff(ctx)
	check("Voice control may still be listening", err)
	records, err := manager.List(ctx)
	check("Local targets may still be running", err)
	for _, record := range records {
		if record.Kind == vm.KindLocal {
			report.Targets = append(report.Targets, record.DisplayName)
			check(fmt.Sprintf("The services of %s may still be running", record.DisplayName), manager.TargetOff(ctx, record.ID))
		}
	}
	check("The gateway may still be running", stopGatewayQuietly(ctx))
	report.Off = len(report.Problems) == 0
	return report
}

func newOffCommand() *cobra.Command {
	var notify bool
	command := &cobra.Command{
		Use:   "off",
		Short: "Turn NOCA off: voice, screen control, local services and the gateway",
		Long: "Turn NOCA off: voice, screen control, the services of local targets and the gateway.\n" +
			"Sandboxes, settings and logins stay. Docker and other machines are left alone.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			manager, ok := newVMManager().(offManager)
			if !ok {
				return errors.New("this build cannot turn everything off")
			}
			ctx, stop := vmServiceContext(cmd)
			defer stop()
			report := turnOff(ctx, manager)
			if notify {
				title, body := "NOCA is off", "It does not listen, and cannot use your screen."
				if !report.Off {
					title, body = "NOCA is not completely off", strings.Join(report.Problems, "\n")
				}
				if err := notifyDesktop(ctx, title, body); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "could not show a notification: %v\n", err)
				}
			}
			var err error
			if wantJSON() {
				err = writeJSON(cmd.OutOrStdout(), report)
			} else {
				err = renderOffReport(cmd.OutOrStdout(), report)
			}
			if !report.Off {
				return errors.New("NOCA is not completely off")
			}
			return err
		},
	}
	command.Flags().BoolVar(&notify, "notify", false, "also show the result as a desktop notification")
	return command
}

func renderOffReport(out io.Writer, report offReport) error {
	var text strings.Builder
	if !report.Off {
		text.WriteString("Some parts did not stop:\n")
		writeList(&text, report.Problems)
	} else {
		text.WriteString("NOCA is off. It does not listen, and cannot use your screen.\nTo turn it on again:\n  noca gateway start\n")
		for _, target := range report.Targets {
			fmt.Fprintf(&text, "  noca voice on %s   (or, without voice: noca vm services start %s)\n", target, target)
		}
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func init() { rootCmd.AddCommand(newOffCommand()) }
