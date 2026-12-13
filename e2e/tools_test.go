package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Everything is set in reqtape.json; no command gets a flag that could be there.
func TestTools(t *testing.T) {
	reqtape, tmp, db, stopDB := setup(t)
	var notices atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `"500 GET /`) || strings.Contains(string(b), "id=2") {
			t.Errorf("notice: %s", b)
		}
		notices.Add(1)
	}))
	defer hook.Close()
	project := filepath.Join(tmp, "project")
	app, err := filepath.Abs("app/php.php")
	if err != nil {
		t.Fatal(err)
	}
	front, page := freeAddr(t), freeAddr(t)
	config, _ := json.Marshal(map[string]any{
		"cmd": []string{"php", "-S", "{app}", app}, "set": []string{"DB_PORT={mysql_port}"}, "db": db, "listen": front,
		"workers": 1, "per-failure": 2, "notify": hook.URL, "app": freeAddr(t), "db-listen": freeAddr(t), "out-listen": freeAddr(t), "ui-listen": page,
	})
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "reqtape.json"), config, 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(code int, want string, env []string, args ...string) {
		t.Helper()
		cmd := exec.Command(reqtape, args...)
		cmd.Dir, cmd.Env = project, append(os.Environ(), env...)
		out, _ := cmd.CombinedOutput()
		t.Logf("%s\n%s", args, out)
		if !strings.Contains(string(out), want) || cmd.ProcessState.ExitCode() != code {
			t.Errorf("%s: exit code %d, want %d and %q", args, cmd.ProcessState.ExitCode(), code, want)
		}
	}

	t.Chdir(project)
	stop := start(t, front, nil, reqtape, "record")
	s := &session{front: front, tapes: ".reqtape"}
	for range 4 {
		s.get(t, "/order?id=2", 500)
	}
	s.get(t, "/each", 500)
	newest := s.newest(t, 3) // the limit is 2 of the same
	s.get(t, "/leap", 500)
	leap := s.newest(t, 4)
	stop()
	if n := notices.Load(); n != 4 {
		t.Errorf("%d notices, want 4", n)
	}
	stopDB()
	all, _ := tape.List(".reqtape")
	order := all[2].ID
	if os.Getenv("REQTAPE_FAKETIME") != "" {
		all[0].Time = time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC)
		if err := tape.Save(".reqtape", all[0]); err != nil {
			t.Fatal(err)
		}
		run(1, "STILL FAILING", nil, "run", leap)
		run(0, "FIXED", nil, "run", "--freeze-clock", leap)
	}

	run(0, "6×", nil, "show", newest)
	run(0, `["6"]`, nil, "show", newest)
	run(1, "STILL FAILING", nil, "run", order)
	run(0, "Kept", nil, "keep", "--expect", "200", order)
	run(1, "0 of 1 passed", nil, "test")
	run(0, "1 of 1 passed", []string{"DEMO_MODE=fixed"}, "test")
	run(1, "not recorded", []string{"DEMO_MODE=newread"}, "test")

	stopUI := start(t, page, nil, reqtape, "ui")
	get := func(host, path string) (int, string) {
		req, _ := http.NewRequest("GET", "http://"+page+path, nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := get(page, "/"); code != 200 || !strings.Contains(body, order) {
		t.Errorf("list: %d %s", code, body)
	}
	if code, body := get(page, "/"+newest); code != 200 || !strings.Contains(body, "SELECT note FROM orders") || !strings.HasSuffix(strings.TrimSpace(body), "</pre>") {
		t.Errorf("recording: %d %s", code, body)
	}
	if code, _ := get("evil.example", "/"); code != 403 {
		t.Errorf("another host name got %d", code)
	}
	stopUI()
	run(0, "1 deleted", nil, "rm", order)
	run(2, "invalid recording ID", nil, "rm", "../../x")
}
