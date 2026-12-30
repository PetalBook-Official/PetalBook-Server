package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"petalbook.app/core/client/cmdenv"
	"petalbook.app/server/internal/webdist"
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
	root.AddCommand(newServe(), newUser(), newSecurity(), newDraft(), newToken(), newBackup(), newAttachments(), newVersion())
	return root
}

func newVersion() *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Long:  "Print the version. With -v, also the version of Core the binary is built against and whether its web app is built in and served (\"web app: built in, stamp ok\", \"not built in\", or \"stamp mismatch\" and why).",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "petalbook %s\n", version)
			if verbose {
				fmt.Fprintf(out, "core %s\nweb app: %s\n", webdist.CoreVersion(), webStatus(webdist.FS(), webdist.Verify))
			}
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "also print the version of Core and the state of the web app")
	return cmd
}
