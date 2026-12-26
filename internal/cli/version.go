package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"runtime/debug"

	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/spf13/cobra"
)

// WO-1: version fields in machine-readable form
type versionOutput struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
}

// resolveVersion prefers the LDFLAGS-injected version (from `make build`); when that is
// absent — a plain `go install module@version` build — it falls back to the module version
// embedded in the binary by the Go toolchain, so a released binary reports its real version
// instead of the "dev" default.
// WO-142: a binary from go install still reports its real version
func resolveVersion() string {
	if Version != "dev" {
		return Version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return Version
}

// WO-1: reports which build is running
func newVersionCommand() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print build information",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolved := resolveVersion()
			out := versionOutput{
				Version:   resolved,
				Commit:    Commit,
				BuildDate: BuildDate,
			}

			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), out)
			}

			_, err := io.WriteString(
				cmd.OutOrStdout(),
				"hivebus "+resolved+" ("+Commit+") built "+BuildDate+"\n",
			)
			return err
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit build information as JSON")

	return cmd
}

// WO-1: shared indented JSON output
func writeJSON(w io.Writer, value any) error {
	printed, err := encodeJSON(value)
	if err != nil {
		return err
	}

	_, err = w.Write(printed)
	return err
}

// WO-492@v1: exactly what writeJSON writes, so that its size can be measured before it is written
func encodeJSON(value any) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}

	return safetext.JSON(encoded.Bytes()), nil // WO-485@v1: nothing hidden reaches the terminal
}
