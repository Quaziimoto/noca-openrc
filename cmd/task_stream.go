// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package cmd

import "github.com/spf13/cobra"

var taskStreamCmd = &cobra.Command{
	Use:   "stream <target>",
	Short: "Send many Lite requests over one open connection",
	Long: "Read one JSON request per line and write one JSON answer per line, without starting the sandbox agent again each time. " +
		"A request is {\"service\",\"method\",\"path\",\"json\"} as in `noca task send`, or {\"view\":true} for a screenshot.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := ensureLiteSandbox(args[0]); err != nil {
			return err
		}
		if err := ensureLinkedTarget(args[0]); err != nil {
			return err
		}
		client, err := newHarnessClient(args[0])
		if err != nil {
			return err
		}
		return client.LiteStream(cmd.Context(), args[0], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

func init() { taskCmd.AddCommand(taskStreamCmd) }
