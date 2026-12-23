package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

// WO-436: far above any token or key; a longer file is the wrong file
const maxSecretFileBytes = 64 * 1024

// addSecretFileFlags gives each named flag of cmd, which holds a token or a key, a second form that reads it
// from a file, so that it need not stand in the process arguments, where other users of the machine can see it.
// WO-436: one place for the three flags, filled in before the command runs.
func addSecretFileFlags(cmd *cobra.Command, targets map[string]*string) {
	paths := make(map[string]*string, len(targets))
	for name := range targets {
		paths[name] = cmd.Flags().String(name+"-file", "", "file holding the --"+name+" value, readable by you alone")
	}
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		for name, target := range targets {
			if !cmd.Flags().Changed(name + "-file") {
				continue
			}
			cmd.SilenceUsage = true
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("pass --%s or --%s-file, not both", name, name)
			}
			value, err := readSecretFile(*paths[name])
			if err != nil {
				return fmt.Errorf("--%s-file: %w", name, err)
			}
			*target = value
		}
		return nil
	}
}

// WO-436: refuses a file that others can read. Windows has no such permission bits.
func readSecretFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("it needs a path")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()

	// of the file that was opened, not of whatever the path names now
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s can be read by others (mode %04o): run chmod 600 %s", path, info.Mode().Perm(), path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSecretFileBytes {
		return "", fmt.Errorf("%s is too long to hold a token or a key", path)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return value, nil
}
