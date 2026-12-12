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
	go func() { cmd.Wait(); close(a.exited) }()
	for !open(addr) {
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

func open(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
