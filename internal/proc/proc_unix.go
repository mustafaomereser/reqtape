//go:build !windows

package proc

import (
	"os/exec"
	"syscall"
)

// prepare gives the app its own process group, so that its children can be
// killed with it.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	dieWithParent(cmd.SysProcAttr)
}

func attach(cmd *exec.Cmd) (kill func()) {
	pid := cmd.Process.Pid
	return func() { syscall.Kill(-pid, syscall.SIGKILL) }
}
