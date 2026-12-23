package main

import (
	"fmt"
	"os"

	"github.com/obstalabs/hivebus/internal/cli"
)

// WO-1: delegates to the CLI and exits nonzero on error
func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
