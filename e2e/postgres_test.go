package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// startPostgres starts a throwaway PostgreSQL server that asks for a password.
func startPostgres(t *testing.T, tmp, cert, key string) (addr string, stop func()) {
	t.Helper()
	bin := os.Getenv("REQTAPE_POSTGRES_BIN")
	if bin == "" {
		t.Skip("REQTAPE_POSTGRES_BIN is not set")
	}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	data, password := filepath.Join(tmp, "pgdata"), filepath.Join(tmp, "password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(bin, "initdb"+exe), "-D", data, "-U", "demo", "-E", "UTF8", "--locale=C",
		"--auth=scram-sha-256", "--pwfile="+password).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	addr = freeAddr(t)
	stop = start(t, addr, nil, filepath.Join(bin, "postgres"+exe), "-D", data, "-p", port(addr), "-h", "127.0.0.1", "-c", "unix_socket_directories=",
		"-c", "ssl=on", "-c", "ssl_cert_file="+cert, "-c", "ssl_key_file="+key)
	var out []byte
	var err error
	for range 100 { // the port may be open before the server is ready
		sql := psql(addr)
		sql.Stdin = strings.NewReader(`
			CREATE TABLE customers (id SERIAL PRIMARY KEY, name TEXT, email TEXT UNIQUE);
			CREATE TABLE orders (id INT PRIMARY KEY, customer_id INT, note TEXT, created_at TIMESTAMPTZ);
			CREATE TABLE views (id SERIAL PRIMARY KEY, order_id INT, who TEXT);
			INSERT INTO customers (name, email) VALUES ('Ada', 'ada@example.com');
			INSERT INTO orders VALUES (1, 1, 'sugar', '2020-01-01'), (2, 99, 'naïve 日本 🎲', '2020-01-01');`)
		if out, err = sql.CombinedOutput(); err == nil {
			return addr, stop
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%v\n%s", err, out)
	return
}

func psql(addr string, args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(os.Getenv("REQTAPE_POSTGRES_BIN"), "psql"), append([]string{"-X", "-v", "ON_ERROR_STOP=1", "-1", "-h", "127.0.0.1", "-p", port(addr), "-U", "demo", "-d", "postgres"}, args...)...)
	cmd.Env = append(os.Environ(), "PGPASSWORD=secret", "PGCLIENTENCODING=UTF8")
	return cmd
}

func TestPostgres(t *testing.T) {
	tmp := t.TempDir()
	cert, key := certificate(t, tmp)
	db, stopDB := startPostgres(t, tmp, cert, key)
	reqtape := buildReplay(t, tmp)
	commands := map[string][]string{"php": {"php", "-S", "{app}", "app/postgres.php"}}
	for name, command := range languages(t, tmp) {
		switch name {
		case "node":
			commands[name] = []string{command[0], "app/node/postgres.js"}
		case "python":
			commands[name] = []string{command[0], "app/python/postgres.py"}
		case "go", "java", "csharp", "ruby":
			commands[name] = command
		}
	}
	address := func(name string) string {
		if strings.HasSuffix(name, "csharp") {
			return db // Npgsql cannot log in when only reqtape's own connection uses TLS
		}
		return maybeTLS(name, db)
	}
	set := []string{"--set", "PG_PORT={postgres_port}", "--set", "APP_PORT={app_port}"}
	sessions, ids := map[string]*session{}, map[string]string{}
	signup := ""
	for name, command := range commands {
		s := &session{reqtape: reqtape, tapes: filepath.Join(tmp, "tapes-"+name), front: freeAddr(t), command: command}
		args := append([]string{"record", "--workers", "1", "--dir", s.tapes, "--listen", s.front, "--pg", address(name), "--upstream-ca", cert}, set...)
		stop := start(t, s.front, nil, reqtape, append(append(args, "--"), command...)...)
		if name == "php" {
			s.get(t, "/signup?email=ada@example.com", 500)
			signup = s.newest(t, 1)
		}
		s.get(t, "/order?id=1", 200) // prepares the statements
		s.get(t, "/order?id=2", 500)
		n := 1
		if name == "php" {
			n = 2
		}
		ids[name] = s.newest(t, n)
		stop()
		sessions[name] = s

		all, _ := tape.List(s.tapes)
		for _, r := range all {
			for _, e := range r.Events {
				if b := append(bytes.Join(e.Response, nil), e.Query...); bytes.Contains(append(b, e.Args...), []byte("ada@")) {
					t.Errorf("%s: the recording contains an email address: %s %q", name, e.SQL, e.Response)
				}
			}
		}
	}
	count := func() string { return query(t, psql(db, "-At", "-c", "SELECT count(*) FROM views")) }
	for name, s := range sessions {
		if name == "go" {
			continue // uses COPY, which is refused
		}
		s.readOnly(t, "/order?id=2", count, append([]string{"--pg", address("not " + name), "--upstream-ca", cert}, set...)...)
	}
	stopDB()
	time.Sleep(1100 * time.Millisecond) // moves the time-dependent queries to another second

	run := func(t *testing.T, name, id, mode, want string) {
		s := sessions[name]
		args := append([]string{"run", "--dir", s.tapes, "--app", freeAddr(t), "--pg-listen", freeAddr(t), "--db-listen", freeAddr(t), "--out-listen", freeAddr(t)}, set...)
		cmd := exec.Command(reqtape, append(append(args, id, "--"), s.command...)...)
		cmd.Env = append(os.Environ(), "DEMO_MODE="+mode)
		out, _ := cmd.CombinedOutput()
		t.Logf("\n%s", out)
		if !strings.Contains(string(out), "\n"+want) {
			t.Errorf("mode %q: want %s", mode, want)
		}
	}
	for name := range sessions {
		t.Run(name, func(t *testing.T) {
			run(t, name, ids[name], "", "STILL FAILING")
			run(t, name, ids[name], "fixed", "FIXED")
		})
	}
	t.Run("duplicate", func(t *testing.T) { run(t, "php", signup, "", "STILL FAILING") })
}
