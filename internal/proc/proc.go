// Package proc runs the app under test together with everything it spawns.
package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type App struct {
	kill   func()
	exited chan struct{}
}

// Start runs command and waits until addr accepts connections.
func Start(ctx context.Context, addr string, command, env []string, stdout, stderr io.Writer) (*App, error) {
	// A port that was just released can stay open for a moment: a process that is
	// being started at the same time holds a copy of it until it is running.
	for i := 0; open(addr); i++ {
		if i == 20 {
			return nil, fmt.Errorf("%s is already in use; another app would be used instead", addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 2 * time.Second // a surviving grandchild may hold the output pipes
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	a := &App{exited: make(chan struct{}), kill: attach(cmd)}
	// Once it exits, what it started goes too, and so does the watcher.
	go func() { cmd.Wait(); a.kill(); close(a.exited) }()
	for i := 0; !ready(addr, i < 40) || !open(addr); i++ {
		select {
		case <-a.exited:
			a.kill()
			return nil, errors.New("the app exited before it started listening")
		case <-ctx.Done():
			a.Stop()
			return nil, fmt.Errorf("the app did not open %s", addr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return a, nil
}

// Stop kills the app and its children.
func (a *App) Stop() {
	a.kill()
	<-a.exited
}

func (a *App) Exited() bool {
	select {
	case <-a.exited:
		return true
	default:
		return false
	}
}

// ready reports whether connecting to addr makes sense. Some servers, such as .NET's
// HttpListener, crash if a client connects while they are still starting, so
// where the system tells who is listening, they get a moment after that. If not
// strict, ports that are forwarded by the system and have no listener count too.
func ready(addr string, strict bool) bool {
	_, port, err := net.SplitHostPort(addr)
	n, err2 := strconv.Atoi(port)
	if err != nil || err2 != nil {
		return true
	}
	known := false
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} { // Linux only
		list, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		known = true
		for line := range strings.Lines(string(list)) {
			// number, local address, remote address, state (0A is LISTEN)
			if f := strings.Fields(line); len(f) > 3 && f[3] == "0A" && strings.HasSuffix(f[1], fmt.Sprintf(":%04X", n)) {
				time.Sleep(50 * time.Millisecond)
				return true
			}
		}
	}
	return !known || !strict
}

// Listening reports, on Linux, whether something listens on the port of addr,
// so that a program that is still starting is not connected to. Some are
// harmed by that. Unless strict, it also says yes when it cannot tell.
func Listening(addr string, strict bool) bool { return ready(addr, strict) }

func open(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
