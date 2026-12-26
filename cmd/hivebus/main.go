package main

import (
	"os"

	"github.com/obstalabs/hivebus/internal/cli"
)

// WO-1: delegates to the CLI and exits nonzero on error
func main() {
	if err := cli.Execute(); err != nil {
		cli.PrintError(os.Stderr, err) // WO-485@v1
		os.Exit(1)
	}
}
