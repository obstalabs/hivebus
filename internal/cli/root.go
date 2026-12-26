package cli

import "github.com/spf13/cobra"

// WO-1: build information stamped into release binaries
var (
	// Version is set at build time via -ldflags.
	Version = "dev"
	// Commit is set at build time via -ldflags.
	Commit = "none"
	// BuildDate is set at build time via -ldflags.
	BuildDate = "unknown"
)

// NewRootCommand builds the hivebus CLI.
// WO-1: assembles the command tree
func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hivebus",
		Short: "Secure threaded coordination bus for agents",
		Long: `hivebus is a machine-native coordination layer for agent systems.

It models issue intake, evidence exchange, structured investigation, and
work-order derivation as typed JSON threads instead of ad hoc text blobs.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	cmd.AddCommand(newVersionCommand())
	cmd.AddCommand(newSpecCommand())
	cmd.AddCommand(newSampleCommand())
	cmd.AddCommand(newAskCommand())    // WO-84: signed read-only query/answer primitive.
	cmd.AddCommand(newAnswerCommand()) // WO-95: conservative registered answerer loop.
	cmd.AddCommand(newServeCommand())
	cmd.AddCommand(newWatchCommand())
	cmd.AddCommand(newSayCommand())    // WO-153: standalone generic boardroom send.
	cmd.AddCommand(newInboxCommand())  // WO-153: standalone generic boardroom inbox.
	cmd.AddCommand(newListenCommand()) // WO-153: bounded boardroom inbox polling.
	cmd.AddCommand(newGuideCommand())  // WO-476: how an agent uses the three commands above.

	showErrors(cmd) // WO-485@v1: last, so no command is missed
	return cmd
}

// Execute runs the hivebus CLI.
// WO-1: the single entry point main calls
func Execute() error {
	return NewRootCommand().Execute()
}
