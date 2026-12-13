package e2e

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The app runs somewhere else, with only the Worker in front of it.
func TestCloudflare(t *testing.T) {
	if _, err := os.Stat("cloudflare/node_modules/miniflare"); err != nil {
		t.Skip("miniflare is not installed")
	}
	reqtape, tmp, db, stopDB := setup(t)
	site, front, tapes, project := freeAddr(t), freeAddr(t), filepath.Join(tmp, "tapes"), filepath.Join(tmp, "worker")
	stopSite := start(t, site, []string{"DB_PORT=" + port(db)}, "php", "-S", site, "app/php.php")
	run := func(want string, env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(reqtape, args...)
		cmd.Env = append(os.Environ(), env...)
		out, _ := cmd.CombinedOutput()
		t.Logf("%s\n%s", args[0], out)
		if !strings.Contains(string(out), want) {
			t.Errorf("%s: the output lacks %q", args[0], want)
		}
		return string(out)
	}
	run("wrangler deploy", nil, "cloudflare", "init", "--dir", tapes, "--out", project, "--route", "shop.example/*", "--url", "http://"+front)
	check := exec.Command("node", "node_modules/wrangler/bin/wrangler.js", "deploy", "--dry-run", "--config", filepath.Join(project, "wrangler.jsonc"))
	check.Dir = "cloudflare"
	check.Env = append(os.Environ(), "WRANGLER_SEND_METRICS=false")
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("wrangler: %v\n%s", err, out)
	}
	stopWorker := start(t, front, nil, "node", "cloudflare/serve.js", project, port(front), site)

	s := &session{front: front}
	s.get(t, "/order?id=1", 200)
	s.get(t, "/order?id=2", 500)
	s.get(t, "/order?id=2", 500) // the same again is not captured
	post := func(path string, form url.Values) {
		t.Helper()
		res, err := http.PostForm("http://"+front+path, form)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 500 {
			t.Errorf("%s: got %d", path, res.StatusCode)
		}
	}
	form := url.Values{"name": {"O'Ada"}, "email": {"ada@example.com"}}
	post("/signup", form)
	large, err := http.NewRequest("PUT", "http://"+front+"/order?id=2", strings.NewReader(strings.Repeat("x", 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := http.DefaultClient.Do(large); err != nil || res.StatusCode != 500 {
		t.Errorf("large request: %v %v", res, err)
	}

	res, err := http.Get("http://" + front + "/__reqtape/captures")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(res.Body); bytes.Contains(body, []byte("ids")) {
		t.Errorf("captures are listed without the token: %s", body)
	}
	res.Body.Close()

	time.Sleep(time.Second) // captures are stored after the answer
	list := run("3 new", nil, "fetch", "--dir", tapes)
	run("0 new", nil, "fetch", "--dir", tapes)
	ids := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^(\S+)  .*  500  (\w+ )[^/]*(/\w+)`).FindAllStringSubmatch(list, -1) {
		ids[m[2]+m[3]] = m[1]
	}
	if !strings.Contains(list, "body too large") || ids["GET /order"] == "" || ids["POST /signup"] == "" {
		t.Fatalf("captures are missing: %v", ids)
	}
	if b, err := os.ReadFile(filepath.Join(tapes, "captures", ids["POST /signup"]+".bin")); err != nil || bytes.Contains(b, []byte("ada")) {
		t.Errorf("not encrypted, or missing: %v", err)
	}
	stopWorker()
	stopSite()

	app := append([]string{"--"}, php...)
	set := []string{"--dir", tapes, "--set", "DB_PORT={mysql_port}"}
	reproduce := func(want, id string, flags ...string) string {
		t.Helper()
		args := append(append([]string{"reproduce", "--db", db}, set...), flags...)
		return run(want, nil, append(append(args, id), app...)...)
	}
	reproduce("NOT REPRODUCED", ids["POST /signup"])
	reproduce("\nREPRODUCED", ids["POST /signup"], "--allow-writes")
	out := reproduce("\nREPRODUCED", ids["GET /order"])
	stopDB()
	m := regexp.MustCompile(`reqtape run (\w+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatal("no recording")
	}
	for mode, want := range map[string]string{"": "STILL FAILING", "fixed": "FIXED"} {
		args := append([]string{"run", "--app", freeAddr(t), "--db-listen", freeAddr(t), "--out-listen", freeAddr(t)}, set...)
		run("\n"+want, []string{"DEMO_MODE=" + mode}, append(append(args, m[1]), app...)...)
	}
}
