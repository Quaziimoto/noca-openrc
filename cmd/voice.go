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

type voiceManager interface {
	VoiceOn(context.Context, string, vm.VoiceOptions) (vm.VoiceStatus, error)
	VoiceOff(context.Context) (vm.VoiceStatus, error)
	VoiceStatus(context.Context) (vm.VoiceStatus, error)
	ScreenOff(context.Context, string) (vm.ScreenStatus, error)
}

func newVoiceCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "voice",
		Short: "Ask for things aloud: \"Hey Noca, ...\"",
	}
	run := func(operation func(context.Context, voiceManager, string) (vm.VoiceStatus, error)) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			manager, ok := newVMManager().(voiceManager)
			if !ok {
				return errors.New("this build has no voice control")
			}
			ctx, stop := vmServiceContext(cmd)
			defer stop()
			status, err := operation(ctx, manager, args[0])
			if err != nil {
				return err
			}
			if wantJSON() {
				return writeJSON(cmd.OutOrStdout(), status)
			}
			return renderVoiceStatus(cmd.OutOrStdout(), status, args[0])
		}
	}
	var options vm.VoiceOptions
	on := &cobra.Command{
		Use:   "on <name>",
		Short: "Listen for the wake phrase, which alone gives control of your screen",
		Args:  cobra.ExactArgs(1),
		RunE: run(func(ctx context.Context, manager voiceManager, id string) (vm.VoiceStatus, error) {
			return manager.VoiceOn(ctx, id, options)
		}),
	}
	on.Flags().StringVar(&options.Name, "name", "Hey Noca", "wake phrase, in common English words")
	on.Flags().StringVar(&options.Model, "model", "", "Claude model (default: your usual one)")
	command.AddCommand(on, &cobra.Command{
		Use:   "off <name>",
		Short: "Stop listening and return to the private desktop",
		Args:  cobra.ExactArgs(1),
		RunE: run(func(ctx context.Context, manager voiceManager, id string) (vm.VoiceStatus, error) {
			status, err := manager.VoiceOff(ctx)
			if err == nil {
				_, err = manager.ScreenOff(ctx, id)
			}
			return status, err
		}),
	}, &cobra.Command{
		Use:   "status <name>",
		Short: "Show whether voice control is listening",
		Args:  cobra.ExactArgs(1),
		RunE: run(func(ctx context.Context, manager voiceManager, _ string) (vm.VoiceStatus, error) {
			return manager.VoiceStatus(ctx)
		}),
	})
	return command
}

func renderVoiceStatus(out io.Writer, status vm.VoiceStatus, id string) error {
	if !status.On {
		_, err := fmt.Fprintln(out, "Voice control is off. The microphone is not used.")
		return err
	}
	doing := "listening"
	switch {
	case status.Paused:
		doing = "paused, press Mod+Ctrl+R to let it go on"
	case status.Working:
		doing = "working"
	}
	_, err := fmt.Fprintf(out, "Voice control is on (%s). Say %q and what you want.\n"+
		"Say %q, or press Mod+Ctrl+Escape, to stop a task. Touch the mouse or keyboard to pause it.\n"+
		"Turn it off with: noca voice off %s\n", doing, status.Name, status.Name+", stop", id)
	return err
}

func init() { rootCmd.AddCommand(newVoiceCommand()) }
