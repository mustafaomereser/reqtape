package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Killing reqtape with SIGKILL must not leave the app running, nor what the app
// started.
func TestKilled(t *testing.T) {
	python, err := exec.LookPath("python3")
	if runtime.GOOS == "windows" || err != nil {
		t.Skip("needs Unix and python3")
	}
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	front, portFile := freeAddr(t), filepath.Join(tmp, "port")
	// The app starts a child of its own, with a marker to find it by.
	script := "echo {app_port} > " + portFile + "; sleep 3071 & exec " + python + " -m http.server --bind 127.0.0.1 {app_port}"
	cmd := exec.Command(reqtape, "record", "--workers", "1", "--dir", filepath.Join(tmp, "tapes"), "--listen", front, "--", "sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if c, err := net.Dial("tcp", front); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	b, err := os.ReadFile(portFile)
	if err != nil {
		cmd.Process.Kill()
		t.Fatal(err)
	}
	appAddr := "127.0.0.1:" + strings.TrimSpace(string(b))
	child := func() bool { return exec.Command("pgrep", "-f", "sleep 3071").Run() == nil }
	if !child() {
		cmd.Process.Kill()
		t.Fatal("the app's child is not running")
	}
	cmd.Process.Kill()
	cmd.Wait()
	app := true
	for range 50 {
		c, err := net.Dial("tcp", appAddr)
		if app = err == nil; app {
			c.Close()
		}
		if !app && !child() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	ps, _ := exec.Command("ps", "-eo", "pid,pgid,ppid,args").Output()
	t.Errorf("after reqtape was killed: app still listening %v, its child still running %v\n%s", app, child(), ps)
}
