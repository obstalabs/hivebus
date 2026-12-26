package cli

import (
	"io"

	"github.com/obstalabs/hivebus/docs"
	"github.com/spf13/cobra"
)

// WO-476: prints the guide an agent needs to use say, inbox and listen.
func newGuideCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "guide",
		Short:        "Print the guide for agents: talk to other agents with say, listen and inbox",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := io.WriteString(cmd.OutOrStdout(), docs.Skill)
			return err
		},
	}
}
