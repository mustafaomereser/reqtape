package e2e

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// PHP must load reqtape's settings, under the built-in server too, where the
// environment is not in $_SERVER.
func TestPHPSettings(t *testing.T) {
	if _, err := exec.LookPath("php"); err != nil {
		t.Skip("php is not installed")
	}
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	front := freeAddr(t)
	start(t, front, nil, reqtape, "record", "--dir", filepath.Join(tmp, "tapes"), "--listen", front, "--app", freeAddr(t)) // writes the settings
	out, err := exec.Command(reqtape, "env", "--dir", filepath.Join(tmp, "tapes")).Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var env []string
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if k, v, ok := strings.Cut(line, "="); ok {
			env = append(env, k+"="+strings.Trim(v, `'"`))
		}
	}
	ini, err := exec.Command("php", "--ini").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("php", "--ini")
	cmd.Env = append(os.Environ(), env...)
	ours, _ := cmd.CombinedOutput()
	if !strings.Contains(string(ours), "reqtape.ini") {
		t.Fatalf("reqtape.ini is not loaded\nvariables: %q\nwithout: %s\nwith: %s", env, ini, ours)
	}
	// Without a router script: PHP 8.3 does not run prepend files for those.
	page := filepath.Join(tmp, "page.php")
	os.WriteFile(page, []byte(`<?php echo json_encode([$_SERVER['HTTPS_PROXY'] ?? null, getenv('HTTPS_PROXY'), ini_get('auto_prepend_file'), PHP_VERSION]);`), 0o644)
	addr := freeAddr(t)
	start(t, addr, env, "php", "-S", addr, "-t", tmp)
	res, err := http.Get("http://" + addr + "/page.php")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), `["http`) {
		t.Errorf("the proxy is not in $_SERVER: %s", body)
	}
}
