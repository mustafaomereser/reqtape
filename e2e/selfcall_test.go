package e2e

import (
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// An app that calls its own public address during a request needs a second
// copy while the first waits. reqtape starts one instead of deadlocking.
func TestSelfCall(t *testing.T) {
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	app := filepath.Join(tmp, "wsapp.exe")
	if b, err := exec.Command("go", "build", "-o", app, "./app/wsapp").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	front := freeAddr(t)
	start(t, front, nil, reqtape, "record", "--workers", "1", "--dir", filepath.Join(tmp, "tapes"), "--listen", front,
		"--set", "APP_PORT={app_port}", "--set", "SELF_URL=http://"+front, "--", app)
	res, err := (&http.Client{Timeout: 60 * time.Second}).Get("http://" + front + "/outer")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "inner" {
		t.Errorf("%d %q", res.StatusCode, body)
	}
}
