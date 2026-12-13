package proc

import "syscall"

// dieWithParent ends the app when reqtape is killed with SIGKILL, which it cannot
// catch to stop the app itself.
func dieWithParent(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
