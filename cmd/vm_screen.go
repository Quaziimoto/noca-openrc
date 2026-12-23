// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/vm"
)

type screenManager interface {
	ScreenOn(context.Context, string, string) (vm.ScreenStatus, error)
	ScreenOff(context.Context, string) (vm.ScreenStatus, error)
	ScreenStatus(context.Context, string) (vm.ScreenStatus, error)
	ScreenCheck(context.Context, string, string) (vm.Desktop, error)
}

type screenOperation func(screenManager, context.Context, string) (vm.ScreenStatus, error)

func newVMScreenCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "screen",
		Short: "Let a local target use your own screen instead of its private desktop",
	}
	var backend string
	add := func(name, short string, operation screenOperation) *cobra.Command {
		added := &cobra.Command{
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
		}
		command.AddCommand(added)
		return added
	}
	choose := func(command *cobra.Command) {
		command.Flags().StringVar(&backend, "backend", "", "Assume this desktop instead of finding out (sway, wlroots, hyprland, niri, kde, x11)")
	}
	choose(add("on", "Share your screen and give control of the mouse and keyboard",
		func(manager screenManager, ctx context.Context, id string) (vm.ScreenStatus, error) {
			return manager.ScreenOn(ctx, id, backend)
		}))
	add("off", "Take control back and return to the private desktop", screenManager.ScreenOff)
	add("status", "Show which desktop the target uses and who has control", screenManager.ScreenStatus)
	check := &cobra.Command{
		Use:   "check <name>",
		Short: "Say whether NOCA can use your screen here, and what it cannot do. Changes nothing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := vmServiceContext(cmd)
			defer stop()
			manager, ok := newVMManager().(screenManager)
			if !ok {
				return errors.New("this build cannot share the screen")
			}
			desktop, err := manager.ScreenCheck(ctx, args[0], backend)
			if err != nil {
				return err
			}
			if wantJSON() {
				return writeJSON(cmd.OutOrStdout(), desktop)
			}
			return renderDesktop(cmd.OutOrStdout(), args[0], desktop)
		},
	}
	choose(check)
	command.AddCommand(check)
	return command
}

func renderDesktop(out io.Writer, id string, desktop vm.Desktop) error {
	var text strings.Builder
	if desktop.Ready {
		fmt.Fprintf(&text, "NOCA can use your screen here (%s).\n", desktop.Title)
		fmt.Fprintf(&text, "Touching the mouse or keyboard pauses it. %s lets it go on, %s stops it.\n", desktop.Resume, desktop.Stop)
	} else {
		text.WriteString("NOCA cannot use your screen here:\n")
		writeList(&text, desktop.Problems)
	}
	if len(desktop.Limits) > 0 {
		text.WriteString("Limits:\n")
		writeList(&text, desktop.Limits)
	}
	if desktop.Ready {
		fmt.Fprintf(&text, "Turn it on with: noca vm screen on %s\n", id)
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func writeList(text *strings.Builder, items []string) {
	for _, item := range items {
		fmt.Fprintf(text, "  - %s\n", item)
	}
}

func renderScreenStatus(out io.Writer, status vm.ScreenStatus) error {
	if !status.Shared {
		_, err := fmt.Fprintf(out, "%s uses its private desktop (services: %s).\n", status.VM, status.Services)
		return err
	}
	if _, err := fmt.Fprintf(out, "%s uses YOUR screen (services: %s, control: %s).\n", status.VM, status.Services, valueOrDash(status.Control)); err != nil {
		return err
	}
	var text strings.Builder
	if status.Reason != "" && status.Control != "active" {
		fmt.Fprintf(&text, "Reason: %s.\n", status.Reason)
	}
	fmt.Fprintf(&text, "Touch the mouse or keyboard to pause it. %s lets it go on, %s stops it.\n", status.Resume, status.Stop)
	if len(status.Limits) > 0 {
		text.WriteString("Limits:\n")
		writeList(&text, status.Limits)
	}
	fmt.Fprintf(&text, "Return to the private desktop with: noca vm screen off %s\n", status.VM)
	_, err := io.WriteString(out, text.String())
	return err
}

func init() { vmCmd.AddCommand(newVMScreenCommand()) }
