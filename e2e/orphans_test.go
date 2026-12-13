package e2e

import (
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Killing reqtape with SIGKILL must not leave the app running.
func TestKilled(t *testing.T) {
	python, err := exec.LookPath("python3")
	if runtime.GOOS != "linux" || err != nil {
		t.Skip("needs Linux and python3")
	}
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	front := freeAddr(t)
	cmd := exec.Command(reqtape, "record", "--workers", "1", "--dir", filepath.Join(tmp, "tapes"), "--listen", front, "--",
		python, "-m", "http.server", "--bind", "127.0.0.1", "{app_port}")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var appAddr string
	for range 100 {
		if c, err := net.Dial("tcp", front); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The worker's address is not printed, so find the python server by its port range.
	out, _ := exec.Command("sh", "-c", "ss -ltnp | grep python | grep -o '127.0.0.1:[0-9]*' | head -1").Output()
	appAddr = string(out)
	if len(appAddr) < 10 {
		cmd.Process.Kill()
		t.Fatalf("the app is not listening: %q", out)
	}
	appAddr = appAddr[:len(appAddr)-1]
	cmd.Process.Kill()
	cmd.Wait()
	for range 50 {
		c, err := net.Dial("tcp", appAddr)
		if err != nil {
			return
		}
		c.Close()
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the app at %s still runs after reqtape was killed", appAddr)
}
