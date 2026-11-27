// Package cli implements the hubctl commands.
package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jxdn/gpucloud-api/version"
)

// NewRootCmd builds the hubctl command tree.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "hubctl",
		Short:         "Command-line client for NUS-IT GPU Cloud",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.AddCommand(newVersionCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the hubctl version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "hubctl", version.String())
			return err
		},
	}
}
