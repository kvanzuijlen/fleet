//go:build unix

package transport

import (
	"os/exec"
	"syscall"
)

func configureExecProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Kill the entire process group so orphaned grandchildren cannot hold stdout/stderr open.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
