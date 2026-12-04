package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"petalbook.app/server/internal/cmdenv"
)

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "petalbook",
		Short:         "Self-hosted notes and writing, kept as Markdown in Git",
		Long:          "PetalBook serves a folder of Markdown pages, kept in a Git repository, to a web app.\n\nEvery flag can also be set with an environment variable: PETALBOOK_ plus the flag name in upper case with dashes as underscores (--state-dir is PETALBOOK_STATE_DIR).",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return cmdenv.ApplyEnv(cmd.Flags())
		},
	}
	root.SetVersionTemplate("petalbook {{.Version}}\n")
	root.AddCommand(newServe(), newUser(), newSecurity(), newDraft(), newToken(), newVersion())
	return root
}

func newVersion() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "petalbook %s\n", version)
		},
	}
}
