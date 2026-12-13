//go:build !windows

package proc

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// prepare gives the app its own process group, so that its children can be
// killed with it.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	dieWithParent(cmd.SysProcAttr)
}

// attach returns a function that kills the app's process group. A small
// watcher kills it too if reqtape dies without doing so, even by SIGKILL: it
// waits for the end of a pipe whose other end only reqtape holds, which the
// system closes when reqtape ends.
func attach(cmd *exec.Cmd) (kill func()) {
	pid := cmd.Process.Pid
	r, w, err := os.Pipe() // not inherited by the app: Go opens it close-on-exec
	if err != nil {
		return func() { syscall.Kill(-pid, syscall.SIGKILL) }
	}
	watcher := exec.Command("/bin/sh", "-c", "read _; kill -9 -- -"+strconv.Itoa(pid)+" 2>/dev/null || kill -9 -"+strconv.Itoa(pid)+" 2>/dev/null")
	watcher.Stdin = r
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // spared by Ctrl+C in the terminal
	if watcher.Start() == nil {
		go watcher.Wait()
	}
	r.Close()
	return func() {
		syscall.Kill(-pid, syscall.SIGKILL)
		w.Close()
	}
}
