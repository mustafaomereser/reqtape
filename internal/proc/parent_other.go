//go:build !linux && !windows

package proc

import "syscall"

func dieWithParent(*syscall.SysProcAttr) {}
