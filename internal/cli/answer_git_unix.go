//go:build unix

package cli

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// WO-518@v1: git starts the user's filters as its children. In a process group of their own, a stop or the time limit
// ends them with git.
func stopsWithItsChildren(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
