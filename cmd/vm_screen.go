// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/vm"
)

type screenManager interface {
	ScreenOn(context.Context, string) (vm.ScreenStatus, error)
	ScreenOff(context.Context, string) (vm.ScreenStatus, error)
	ScreenStatus(context.Context, string) (vm.ScreenStatus, error)
}

type screenOperation func(screenManager, context.Context, string) (vm.ScreenStatus, error)

func newVMScreenCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "screen",
		Short: "Let a local target use your own driftwm session instead of its private desktop",
	}
	add := func(name, short string, operation screenOperation) {
		command.AddCommand(&cobra.Command{
			Use:   name + " <name>",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				ctx, stop := vmServiceContext(cmd)
				defer stop()
				manager, ok := newVMManager().(screenManager)
				if !ok {
					return errors.New("this build cannot share the screen")
				}
				status, err := operation(manager, ctx, args[0])
				if err != nil {
					return err
				}
				if wantJSON() {
					return writeJSON(cmd.OutOrStdout(), status)
				}
				return renderScreenStatus(cmd.OutOrStdout(), status)
			},
		})
	}
	add("on", "Share your screen and give control of the mouse and keyboard", screenManager.ScreenOn)
	add("off", "Take control back and return to the private desktop", screenManager.ScreenOff)
	add("status", "Show which desktop the target uses and who has control", screenManager.ScreenStatus)
	return command
}

func renderScreenStatus(out io.Writer, status vm.ScreenStatus) error {
	if !status.Shared {
		_, err := fmt.Fprintf(out, "%s uses its private desktop (services: %s).\n", status.VM, status.Services)
		return err
	}
	if _, err := fmt.Fprintf(out, "%s uses YOUR screen (services: %s, control: %s).\n", status.VM, status.Services, valueOrDash(status.Control)); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "Touch the mouse or keyboard to pause it. Mod+Ctrl+R lets it go on, Mod+Ctrl+Escape stops it.\nReturn to the private desktop with: noca vm screen off %s\n", status.VM)
	return err
}

func init() { vmCmd.AddCommand(newVMScreenCommand()) }
