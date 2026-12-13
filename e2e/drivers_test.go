package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/resp"
)

// Apps whose drivers insist on TLS, and check the certificate, or that find
// Redis through Sentinel, must work with reqtape's proxies while recording and
// with its fakes in a replay.
func TestDrivers(t *testing.T) {
	python := os.Getenv("REQTAPE_PYTHON")
	if python == "" {
		python = "python"
	}
	if exec.Command(python, "-c", "import pymysql, psycopg, redis, pymongo").Run() != nil {
		t.Skip("the Python database drivers are not installed")
	}
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	cert, key := certificate(t, tmp)
	app := []string{python, "app/python/drivers.py"}

	type target struct {
		record, replay []string // flags
		env            []string // --set values
	}
	targets := map[string]target{}
	if os.Getenv("REQTAPE_MYSQL_BIN") != "" {
		_, _, db, stop := setup(t)
		defer stop()
		targets["mysql"] = target{[]string{"--db", db}, []string{"--db-listen", freeAddr(t)}, []string{"TARGET={mysql}"}}
		// LOAD DATA LOCAL, whose file is sent to the server but not recorded
		targets["mysql-load"] = target{[]string{"--db", db}, []string{"--db-listen", freeAddr(t)}, []string{"TARGET={mysql}", "LOAD=1"}}
	}
	if db := os.Getenv("REQTAPE_MYSQL8"); db != "" { // caching_sha2_password, which sends the password itself over TLS
		targets["mysql8"] = target{[]string{"--db", db}, []string{"--db-listen", freeAddr(t)}, []string{"TARGET={mysql}", "DB_PASSWORD=mysql-hunter2"}}
	}
	if os.Getenv("REQTAPE_POSTGRES_BIN") != "" {
		pg, stop := startPostgres(t, tmp, cert, key)
		defer stop()
		targets["postgres"] = target{[]string{"--pg", pg}, []string{"--pg-listen", freeAddr(t)}, []string{"TARGET={postgres}"}}
		// Channel binding cannot pass through reqtape when both sides use TLS.
		targets["postgres-tls"] = target{[]string{"--pg", "tls://" + pg, "--upstream-ca", cert}, []string{"--pg-listen", freeAddr(t)}, []string{"TARGET={postgres}", "PG_EXTRA=channel_binding=disable"}}
	}
	redis, password := "", ""
	if bin := os.Getenv("REQTAPE_REDIS_SERVER"); bin != "" {
		redis, password = freeAddr(t), "redis-hunter2"
		defer start(t, redis, nil, bin, "--port", port(redis), "--bind", "127.0.0.1", "--save", "", "--dir", tmp, "--requirepass", password)()
	} else {
		l := listen(t)
		go store(l)
		defer l.Close()
		redis = l.Addr().String()
	}
	targets["redis"] = target{[]string{"--redis", redis}, []string{"--redis-listen", freeAddr(t)}, []string{"TARGET={redis}", "REDIS_PASSWORD=" + password}}

	// The app asks reqtape's Sentinel, and reqtape asks the real one.
	var sentinel string
	if bin := os.Getenv("REQTAPE_REDIS_SERVER"); bin != "" {
		master, conf := freeAddr(t), filepath.Join(tmp, "sentinel.conf")
		defer start(t, master, nil, bin, "--port", port(master), "--bind", "127.0.0.1", "--save", "", "--dir", tmp)()
		sentinel = freeAddr(t)
		os.WriteFile(conf, []byte("port "+port(sentinel)+"\nbind 127.0.0.1\nsentinel monitor mymaster 127.0.0.1 "+port(master)+" 1\n"), 0o600)
		defer start(t, sentinel, nil, bin, conf, "--sentinel")()
	} else {
		l := listen(t)
		go resp.ServeSentinel(l, redis)
		defer l.Close()
		sentinel = l.Addr().String()
	}
	if os.Getenv("REQTAPE_REDIS_SERVER") != "" { // the fake store has no subscriptions
		targets["pubsub"] = target{[]string{"--redis", redis}, []string{"--redis-listen", freeAddr(t)}, []string{"TARGET={redis}", "REDIS_PASSWORD=" + password}}
	}
	if bin := os.Getenv("REQTAPE_REDIS_SERVER"); bin != "" {
		var nodes []string
		for i := range 3 {
			addr, dir := freeAddr(t), filepath.Join(tmp, fmt.Sprintf("node%d", i))
			os.MkdirAll(dir, 0o700)
			defer start(t, addr, nil, bin, "--port", port(addr), "--bind", "127.0.0.1", "--save", "", "--dir", dir, "--cluster-enabled", "yes")()
			nodes = append(nodes, addr)
		}
		cli := filepath.Join(filepath.Dir(bin), "redis-cli")
		if out, err := exec.Command(cli, append(append([]string{"--cluster", "create"}, nodes...), "--cluster-replicas", "0", "--cluster-yes")...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for range 100 {
			out, _ := exec.Command(cli, "-h", "127.0.0.1", "-p", port(nodes[0]), "cluster", "info").Output()
			if strings.Contains(string(out), "cluster_state:ok") {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		targets["cluster"] = target{[]string{"--redis", "cluster://" + nodes[0]}, []string{"--redis-listen", freeAddr(t)}, []string{"TARGET={redis}"}}
	}
	targets["sentinel"] = target{[]string{"--redis", "sentinel://" + sentinel + "/mymaster"}, []string{"--redis-listen", freeAddr(t)}, []string{"TARGET={redis_sentinel}"}}
	if mongo := os.Getenv("REQTAPE_MONGO"); mongo != "" { // replays cannot log clients in
		// A member that cannot be reached comes first: reqtape looks for the primary.
		targets["changestream"] = target{[]string{"--mongo", mongo}, []string{"--mongo-listen", freeAddr(t)}, []string{"TARGET={mongo}"}}
		targets["mongo"] = target{[]string{"--mongo", "127.0.0.1:1," + mongo}, []string{"--mongo-listen", freeAddr(t)}, []string{"TARGET={mongo}"}}
	}

	for name, tg := range targets {
		t.Run(name, func(t *testing.T) {
			kind, _, _ := strings.Cut(strings.TrimSuffix(name, "8"), "-")
			set := []string{"--set", "APP_PORT={app_port}", "--set", "KIND=" + kind}
			for _, e := range tg.env {
				set = append(set, "--set", e)
			}
			s := &session{reqtape: reqtape, tapes: filepath.Join(tmp, "tapes-"+name), front: freeAddr(t)}
			args := append(append([]string{"record", "--workers", "1", "--dir", s.tapes, "--listen", s.front}, tg.record...), set...)
			stop := start(t, s.front, nil, reqtape, append(append(args, "--"), app...)...)
			s.get(t, "/check", 500)
			if name == "mysql-load" {
				res, err := http.Get("http://" + s.front + "/check")
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if string(body) != "ada,grace,linus" {
					t.Fatalf("LOAD DATA LOCAL: %q", body)
				}
			}
			id := s.newest(t, 1)
			stop()
			for mode, want := range map[string]string{"": "STILL FAILING", "fixed": "FIXED"} {
				args := append(append([]string{"run", "--dir", s.tapes, "--app", freeAddr(t), "--out-listen", freeAddr(t)}, tg.replay...), set...)
				cmd := exec.Command(reqtape, append(append(args, id, "--"), app...)...)
				cmd.Env = append(os.Environ(), "DEMO_MODE="+mode)
				out, _ := cmd.CombinedOutput()
				if !strings.Contains(string(out), "\n"+want) {
					t.Errorf("mode %q: want %s\n%s", mode, want, out)
				}
			}
		})
	}
}
