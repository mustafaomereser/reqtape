package proc

import (
	"log"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	createJobObject    = kernel32.NewProc("CreateJobObjectW")
	setInformationJob  = kernel32.NewProc("SetInformationJobObject")
	assignProcessToJob = kernel32.NewProc("AssignProcessToJobObject")
)

const (
	extendedLimitInformation = 9
	limitKillOnJobClose      = 0x2000
	processSetQuota          = 0x0100
	processTerminate         = 0x0001
)

// jobLimits is JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
type jobLimits struct {
	perProcessUserTime, perJobUserTime int64
	limitFlags                         uint32
	minWorkingSet, maxWorkingSet       uintptr
	activeProcessLimit                 uint32
	affinity                           uintptr
	priorityClass, schedulingClass     uint32
	io                                 [6]uint64
	processMemory, jobMemory           uintptr
	peakProcessMemory, peakJobMemory   uintptr
}

func prepare(*exec.Cmd) {}

// attach puts the app in a job that dies with its last handle, so the app never
// outlives reqtape, even when reqtape itself is killed.
func attach(cmd *exec.Cmd) (kill func()) {
	job, err := newJob(uint32(cmd.Process.Pid))
	if err != nil {
		log.Printf("cannot track child processes of the app: %v", err)
		return func() { cmd.Process.Kill() }
	}
	return sync.OnceFunc(func() { syscall.CloseHandle(job) })
}

func newJob(pid uint32) (syscall.Handle, error) {
	h, _, err := createJobObject.Call(0, 0)
	if h == 0 {
		return 0, err
	}
	job := syscall.Handle(h)
	limits := jobLimits{limitFlags: limitKillOnJobClose}
	if ok, _, err := setInformationJob.Call(h, extendedLimitInformation, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		syscall.CloseHandle(job)
		return 0, err
	}
	p, err := syscall.OpenProcess(processSetQuota|processTerminate, false, pid)
	if err != nil {
		syscall.CloseHandle(job)
		return 0, err
	}
	defer syscall.CloseHandle(p)
	if ok, _, err := assignProcessToJob.Call(h, uintptr(p)); ok == 0 {
		syscall.CloseHandle(job)
		return 0, err
	}
	return job, nil
}
