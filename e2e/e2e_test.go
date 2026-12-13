// Package e2e records and replays real apps against a real MariaDB server.
// Those tests are skipped unless REQTAPE_MYSQL_BIN names the directory of mysqld.
package e2e

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/proc"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

var given sync.Map // the addresses that freeAddr returned

func freeAddr(t *testing.T) string {
	t.Helper()
	for {
		l, err := proc.Reserve()
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		if _, again := given.LoadOrStore(addr, true); !again {
			return addr
		}
	}
}

func port(addr string) string { _, p, _ := net.SplitHostPort(addr); return p }

func start(t *testing.T, addr string, env []string, name string, args ...string) (stop func()) {
	t.Helper()
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			// Windows has no SIGTERM; killing reqtape there also ends its apps.
			if cmd.Process.Signal(syscall.SIGTERM) != nil {
				cmd.Process.Kill()
			}
			timer := time.AfterFunc(20*time.Second, func() {
				t.Errorf("%s did not stop", filepath.Base(name))
				cmd.Process.Kill()
			})
			cmd.Wait()
			timer.Stop()
			if t.Failed() {
				t.Logf("%s:\n%s", filepath.Base(name), out.String())
			}
		}
	}
	t.Cleanup(stop)
	for i := range 200 {
		if !proc.Listening(addr, i < 40) { // .NET's HttpListener crashes when reached while starting
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return stop
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not start", name)
	return nil
}

func buildReplay(t *testing.T, tmp string) string {
	t.Helper()
	reqtape := filepath.Join(tmp, "reqtape.exe")
	if out, err := exec.Command("go", "build", "-o", reqtape, "..").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return reqtape
}

// setup builds reqtape and starts a throwaway MariaDB with sample data.
func setup(t *testing.T) (reqtape, tmp, db string, stopDB func()) {
	t.Helper()
	bin := os.Getenv("REQTAPE_MYSQL_BIN")
	if bin == "" {
		t.Skip("REQTAPE_MYSQL_BIN is not set")
	}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	tmp = t.TempDir()
	reqtape = buildReplay(t, tmp)
	data := filepath.Join(tmp, "data")
	install := []string{"--datadir=" + data}
	if runtime.GOOS != "windows" {
		install = append(install, "--auth-root-authentication-method=normal")
	}
	if out, err := exec.Command(filepath.Join(bin, "mysql_install_db"+exe), install...).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	db = freeAddr(t)
	stopDB = start(t, db, nil, filepath.Join(bin, "mysqld"+exe), "--no-defaults", "--datadir="+data,
		"--port="+port(db), "--bind-address=127.0.0.1", "--socket="+filepath.Join(tmp, "db.sock"), "--max-allowed-packet=64M", "--innodb-log-file-size=256M")
	client := []string{"--no-defaults", "-h127.0.0.1", "-P" + port(db), "-uroot", "--default-character-set=utf8mb4"}
	for range 100 { // the port may be open before the server is ready
		if exec.Command(filepath.Join(bin, "mysql"+exe), append(client, "-e", "SELECT 1")...).Run() == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	sql := exec.Command(filepath.Join(bin, "mysql"+exe), client...)
	schema, err := os.ReadFile("app/mysql.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql.Stdin = bytes.NewReader(schema)
	if out, err := sql.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return
}

// session is one app with its own recorder.
type session struct {
	reqtape, tapes, app, db, out, front string
	command                             []string
	stopRec, stopApp                    func()
}

func (s *session) env(extra ...string) []string {
	return append([]string{"DB_PORT=" + port(s.db), "APP_PORT=" + port(s.app)}, extra...)
}

func record(t *testing.T, reqtape, tapes, db string, command, recEnv, appEnv []string, flags ...string) *session {
	t.Helper()
	s := &session{reqtape: reqtape, tapes: tapes, app: freeAddr(t), db: freeAddr(t), out: freeAddr(t), front: freeAddr(t)}
	for _, c := range command {
		s.command = append(s.command, strings.ReplaceAll(c, "{app}", s.app))
	}
	args := append([]string{"record", "--dir", tapes, "--listen", s.front, "--app", s.app,
		"--db-listen", s.db, "--db", db, "--out-listen", s.out}, flags...)
	s.stopRec = start(t, s.front, recEnv, reqtape, args...)
	vars, err := exec.Command(reqtape, "env", "--dir", tapes, "--out-listen", s.out).Output()
	if err != nil {
		t.Fatal(err)
	}
	env := append(strings.Split(strings.TrimSpace(strings.ReplaceAll(string(vars), "\r", "")), "\n"), s.env(appEnv...)...)
	s.stopApp = start(t, s.app, env, s.command[0], s.command[1:]...)
	return s
}

func (s *session) get(t *testing.T, path string, want int) {
	t.Helper()
	res, err := http.Get("http://" + s.front + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); res.StatusCode != want {
		t.Fatalf("%s: got %d, want %d: %s", path, res.StatusCode, want, body)
	}
}

// newest waits for the nth recording, which is written just after the response is sent.
func (s *session) newest(t *testing.T, n int) string {
	t.Helper()
	for range 50 {
		if all, _ := tape.List(s.tapes); len(all) == n {
			return all[0].ID
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("expected %d recordings", n)
	return ""
}

func (s *session) run(t *testing.T, id string, code int, env []string, want ...string) {
	t.Helper()
	args := append([]string{"run", "--dir", s.tapes, "--app", s.app, "--db-listen", s.db, "--out-listen", s.out, id, "--"}, s.command...)
	cmd := exec.Command(s.reqtape, args...)
	cmd.Env = append(os.Environ(), s.env(env...)...)
	out, _ := cmd.CombinedOutput()
	t.Logf("\n%s", out)
	if got := cmd.ProcessState.ExitCode(); got != code {
		t.Errorf("exit code %d, want %d", got, code)
	}
	for _, w := range want {
		if !strings.Contains(string(out), w) {
			t.Errorf("output lacks %q", w)
		}
	}
}

var php = []string{"php", "-d", "memory_limit=512M", "-S", "{app}", "app/php.php"}

func TestDatabase(t *testing.T) {
	reqtape, tmp, db, stopDB := setup(t)
	s := record(t, reqtape, filepath.Join(tmp, "tapes"), db, php, nil, nil, "--all")

	ids := map[string]string{}
	s.get(t, "/order?id=1", 200)
	ids["ok"] = s.newest(t, 1)
	s.get(t, "/order?id=2", 500)
	ids["null"] = s.newest(t, 2)
	s.get(t, "/list", 200)
	ids["big"] = s.newest(t, 3)
	res, err := http.PostForm("http://"+s.front+"/signup", url.Values{"name": {"O'Ada"}, "email": {"ada@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	ids["duplicate"] = s.newest(t, 4)
	duplicate, err := tape.Load(s.tapes, ids["duplicate"])
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range append(duplicate.Events, &tape.Event{Query: duplicate.Request.Body}) {
		if all := string(e.Query) + string(bytes.Join(e.Response, nil)); strings.Contains(all, "ada@") || strings.Contains(all, "ada%40") {
			t.Errorf("the recording contains an email address: %q", all)
		}
	}

	// Everything below has to work without the real database.
	s.stopRec()
	s.stopApp()
	stopDB()
	time.Sleep(1100 * time.Millisecond) // moves the time-dependent query to another second

	for _, c := range []struct {
		tape, mode string
		code       int
		want       []string
	}{
		{"ok", "", 0, []string{"SAME", "Matched with different values"}},
		{"null", "", 1, []string{"STILL FAILING"}},
		{"null", "fixed", 0, []string{"FIXED", "assumed to succeed"}},
		{"null", "newread", 3, []string{"INCOMPLETE", "SELECT * FROM customers"}},
		{"big", "", 0, []string{"SAME"}},
		{"duplicate", "", 1, []string{"STILL FAILING", "Duplicate entry"}},
	} {
		t.Run(c.tape+"-"+c.mode, func(t *testing.T) {
			s.run(t, ids[c.tape], c.code, []string{"DEMO_MODE=" + c.mode}, c.want...)
		})
	}
}

// languages returns the commands of the sample apps whose dependencies are installed.
func languages(t *testing.T, tmp string) map[string][]string {
	t.Helper()
	langs := map[string][]string{"php": php}
	goApp := filepath.Join(tmp, "goapp.exe")
	build := exec.Command("go", "build", "-o", goApp, ".")
	build.Dir = "app/go"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	langs["go"] = []string{goApp}
	if exec.Command("node", "-e", "require('./app/node/node_modules/mysql2')").Run() == nil {
		langs["node"] = []string{"node", "app/node/app.js"}
	} else {
		t.Log("node skipped: mysql2 is not installed")
	}
	python := os.Getenv("REQTAPE_PYTHON")
	if python == "" {
		python = "python"
	}
	if exec.Command(python, "-c", "import pymysql").Run() == nil {
		langs["python"] = []string{python, "app/python/app.py"}
	} else {
		t.Log("python skipped: PyMySQL is not installed")
	}
	// These know only /order, with MySQL or PostgreSQL, and /pay.
	if _, err := os.Stat("app/java/lib"); err == nil {
		langs["java"] = []string{"java", "-cp", "app/java/lib/*", "app/java/App.java"}
	} else {
		t.Log("java skipped: no libraries in app/java/lib")
	}
	if _, err := os.Stat("app/csharp/out/app.dll"); err == nil {
		langs["csharp"] = []string{"dotnet", "app/csharp/out/app.dll"}
	} else {
		t.Log("csharp skipped: the app is not built in app/csharp/out")
	}
	if exec.Command("ruby", "-e", "require 'mysql2'; require 'pg'").Run() == nil {
		langs["ruby"] = []string{"ruby", "app/ruby/app.rb"}
	} else {
		t.Log("ruby skipped: mysql2 or pg is not installed")
	}
	return langs
}

// fullApp reports whether a sample app has the routes for Redis and MongoDB.
func fullApp(name string) bool { return name != "java" && name != "csharp" && name != "ruby" }

// The failing request comes after the one in which its statement was prepared.
func TestLanguages(t *testing.T) {
	reqtape, tmp, db, stopDB := setup(t)
	sessions, ids := map[string]*session{}, map[string]string{}
	for name, command := range languages(t, tmp) {
		s := record(t, reqtape, filepath.Join(tmp, "tapes-"+name), db, command, nil, nil)
		s.get(t, "/order?id=1", 200)
		s.get(t, "/order?id=2", 500)
		ids[name] = s.newest(t, 1)
		s.stopApp()
		s.stopRec()
		sessions[name] = s
	}
	count := func() string {
		return query(t, exec.Command(filepath.Join(os.Getenv("REQTAPE_MYSQL_BIN"), "mysql"), "--no-defaults", "-h127.0.0.1", "-P"+port(db), "-uroot", "-N", "-e", "SELECT COUNT(*) FROM demo.views"))
	}
	for _, s := range sessions {
		s.readOnly(t, "/order?id=2", count, "--db", db, "--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}")
	}
	stopDB()
	for name, s := range sessions {
		t.Run(name, func(t *testing.T) {
			s.run(t, ids[name], 1, nil, "STILL FAILING")
			s.run(t, ids[name], 0, []string{"DEMO_MODE=fixed"}, "FIXED")
		})
	}
}

// looksUp knows how the sample apps pass the ID.
func looksUp(e *tape.Event, id string) bool {
	if e.Op == mysqlQuery {
		return strings.HasSuffix(e.SQL, "'"+id+"'") || strings.Contains(e.SQL, "o.id = "+id+" ")
	}
	return bytes.HasSuffix(e.Args, []byte(id)) || // a string, the only parameter
		bytes.Contains(e.Args, []byte("\x01"+id+"\x13")) || // followed by a date as text
		bytes.Contains(e.Args, []byte{0x0c, 0, id[0] - '0', 0, 0, 0}) // a number after the types
}

// Parallel requests must not leak into each other's recordings.
func TestConcurrent(t *testing.T) {
	reqtape, tmp, db, _ := setup(t)
	for name, command := range languages(t, tmp) {
		t.Run(name, func(t *testing.T) {
			front, tapes := freeAddr(t), filepath.Join(tmp, "parallel-"+name)
			args := []string{"record", "--all", "--workers", "4", "--dir", tapes, "--listen", front, "--db", db,
				"--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}", "--"}
			stop := start(t, front, nil, reqtape, append(args, command...)...)
			const n = 40
			errs := make(chan error, n)
			for i := range n {
				go func() {
					id, want := i%2+1, []int{200, 500}[i%2]
					res, err := http.Get(fmt.Sprintf("http://%s/order?id=%d&n=%d", front, id, i))
					if err == nil {
						res.Body.Close()
						if res.StatusCode != want {
							err = fmt.Errorf("id %d: got %d, want %d", id, res.StatusCode, want)
						}
					}
					errs <- err
				}()
			}
			for range n {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			var all []*tape.Tape
			for range 50 {
				if all, _ = tape.List(tapes); len(all) == n {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			stop()
			if len(all) != n {
				t.Fatalf("%d recordings, want %d", len(all), n)
			}
			overlaps := 0
			for i, a := range all {
				u, _ := url.Parse(a.Request.URI)
				id, lookups := u.Query().Get("id"), 0
				for _, e := range a.Events {
					if !strings.Contains(e.SQL, "WHERE o.id") || e.Op != mysqlExecute && e.Op != mysqlQuery {
						continue
					}
					lookups++
					if !looksUp(e, id) {
						t.Errorf("recording of order %s contains a query for another order: %s %q", id, e.SQL, e.Args)
					}
				}
				if lookups != 1 {
					t.Errorf("recording of order %s has %d lookups, want 1", id, lookups)
					for _, e := range a.Events {
						t.Logf("  %#x %s %.200q", e.Op, e.SQL, e.Response)
					}
				}
				for _, b := range all[i+1:] {
					if a.Time.Before(b.Time.Add(time.Duration(b.DurationMS)*time.Millisecond)) &&
						b.Time.Before(a.Time.Add(time.Duration(a.DurationMS)*time.Millisecond)) {
						overlaps++
					}
				}
			}
			if overlaps == 0 {
				t.Error("no two requests ran at the same time")
			}
		})
	}
}

const (
	mysqlQuery   = 0x03
	mysqlExecute = 0x17
)

// The app talks to example.com, which a proxy in front of the recorder maps to a
// local server. Replays must never reach that server.
func TestOutboundLanguages(t *testing.T) {
	reqtape, tmp, db, stopDB := setup(t)
	var hits atomic.Int32
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"charge":null}`)
	})
	plain, secure := httptest.NewServer(api), httptest.NewTLSServer(api)
	defer plain.Close()
	defer secure.Close()
	plainURL, _ := url.Parse(plain.URL)
	forward := httputil.NewSingleHostReverseProxy(plainURL)
	mapping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			forward.ServeHTTP(w, r)
			return
		}
		up, err := net.Dial("tcp", secure.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		conn, _, _ := http.NewResponseController(w).Hijack()
		io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { io.Copy(up, conn); up.Close() }()
		go func() { io.Copy(conn, up); conn.Close() }()
	}))
	defer mapping.Close()
	ca := filepath.Join(tmp, "api.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	upstream := []string{"HTTP_PROXY=" + mapping.URL, "HTTPS_PROXY=" + mapping.URL, "NO_PROXY="}

	type recorded struct {
		*session
		id  string
		env []string
	}
	all := map[string]recorded{}
	clients := languages(t, tmp)
	// file_get_contents(), without a router script, which PHP 8.3 would not prepend to
	clients["php-streams"] = []string{"php", "-S", "{app}", "-t", "app/phpweb"}
	for name, command := range clients {
		env := []string{"API_URL=https://example.com"}
		if (name == "go" || name == "csharp") && runtime.GOOS == "windows" {
			env[0] = "API_URL=http://example.com" // SSL_CERT_FILE is ignored there
		}
		if name == "php-streams" {
			env = append(env, "PHP_STREAMS=1")
		}
		before := hits.Load()
		s := record(t, reqtape, filepath.Join(tmp, "tapes-"+name), db, command, upstream, env, "--upstream-ca", ca)
		s.get(t, "/pay", 500)
		id := s.newest(t, 1)
		s.stopApp()
		s.stopRec()
		if hits.Load() == before {
			t.Fatalf("%s did not reach the API while recording", name)
		}
		all[name] = recorded{s, id, env}
	}
	stopDB()
	before := hits.Load()
	for name, r := range all {
		t.Run(name, func(t *testing.T) {
			r.run(t, r.id, 1, r.env, "STILL FAILING")
			r.run(t, r.id, 0, append(r.env, "DEMO_MODE=fixed"), "FIXED")
		})
	}
	if n := hits.Load() - before; n != 0 {
		t.Errorf("replays reached the real API %d times", n)
	}
}

func TestMain(m *testing.M) {
	// The tests' own requests must not go through a proxy.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if err := os.Unsetenv(k); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	os.Exit(m.Run())
}
