//go:build !unix

package cli

import (
	"os/exec"
)

// WO-518@v1: without process groups a stop ends git, and a filter it started may run on until it ends by itself
func stopsWithItsChildren(*exec.Cmd) {}
