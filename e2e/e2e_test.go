// Package e2e gerçek PHP ve MariaDB ile kayıt/oynatma testidir.
// REPLAY_MYSQL_BIN (mysqld'nin bulunduğu klasör) verilmezse atlanır.
package e2e

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"replay/internal/tape"
)

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func port(addr string) string { _, p, _ := net.SplitHostPort(addr); return p }

func start(t *testing.T, addr string, env []string, name string, args ...string) (stop func()) {
	t.Helper()
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cmd.Process.Kill()
			cmd.Wait()
			if t.Failed() {
				t.Logf("%s:\n%s", filepath.Base(name), out.String())
			}
		}
	}
	t.Cleanup(stop)
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return stop
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s açılmadı", name)
	return nil
}

// setup replay'i derler ve örnek verili geçici bir MariaDB açar.
func setup(t *testing.T) (replay, tmp, db string, stopDB func()) {
	t.Helper()
	bin := os.Getenv("REPLAY_MYSQL_BIN")
	if bin == "" {
		t.Skip("REPLAY_MYSQL_BIN verilmedi")
	}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	tmp = t.TempDir()
	replay = filepath.Join(tmp, "replay"+exe)
	if out, err := exec.Command("go", "build", "-o", replay, "..").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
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
		"--port="+port(db), "--bind-address=127.0.0.1", "--max-allowed-packet=64M", "--innodb-log-file-size=256M")
	sql := exec.Command(filepath.Join(bin, "mysql"+exe), "--no-defaults", "-h127.0.0.1", "-P"+port(db), "-uroot", "--default-character-set=utf8mb4")
	sql.Stdin = strings.NewReader(`CREATE DATABASE demo CHARACTER SET utf8mb4; USE demo;
		CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50), email VARCHAR(90) UNIQUE);
		CREATE TABLE orders (id INT PRIMARY KEY, customer_id INT, total DECIMAL(9,2), note VARCHAR(90), created_at DATETIME, big LONGTEXT);
		CREATE TABLE views (id INT AUTO_INCREMENT PRIMARY KEY, order_id INT, who VARCHAR(50));
		INSERT INTO customers VALUES (1, 'Ada', 'ada@example.com');
		INSERT INTO orders VALUES (1, 1, 10.5, 'şeker', '2020-01-01', REPEAT('x', 17000000)), (2, 99, 20, 'ığüşöç', '2020-01-01', NULL);`)
	if out, err := sql.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return
}

func TestRecordReplay(t *testing.T) {
	replay, tmp, db, stopDB := setup(t)
	dbProxy, app, front := freeAddr(t), freeAddr(t), freeAddr(t)
	tapes := filepath.Join(tmp, "tapes")

	php := []string{"php", "-d", "memory_limit=512M", "-S", app, "app/php.php"}
	stopApp := start(t, app, []string{"DB_PORT=" + port(dbProxy)}, php[0], php[1:]...)
	stopRec := start(t, front, nil, replay, "record", "--all", "--dir", tapes, "--listen", front, "--app", app, "--db-listen", dbProxy, "--db", db)

	ids := map[string]string{}
	do := func(name string, want int, f func() (*http.Response, error)) {
		t.Helper()
		res, err := f()
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s: %d, beklenen %d: %s", name, res.StatusCode, want, body)
		}
		// Kayıt, cevap istemciye ulaştıktan hemen sonra yazılır.
		for range 50 {
			all, _ := tape.List(tapes)
			for _, x := range all {
				known := false
				for _, id := range ids {
					known = known || id == x.ID
				}
				if !known {
					ids[name] = x.ID
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s kaydedilmedi", name)
	}
	get := func(path string) func() (*http.Response, error) {
		return func() (*http.Response, error) { return http.Get("http://" + front + path) }
	}
	do("ok", 200, get("/order?id=1"))
	do("null", 500, get("/order?id=2"))
	do("big", 200, get("/list"))
	do("dup", 500, func() (*http.Response, error) {
		return http.PostForm("http://"+front+"/signup", url.Values{"name": {"O'Ada"}, "email": {"ada@example.com"}})
	})

	// Bundan sonrası gerçek veritabanı olmadan çalışmalı.
	stopRec()
	stopApp()
	stopDB()
	time.Sleep(1100 * time.Millisecond) // zamana bağlı sorgu farklı bir saniyeye düşsün

	for _, c := range []struct {
		tape, mode string
		code       int
		want       []string
	}{
		{"ok", "", 0, []string{"AYNI", "Değeri farklı eşleşenler"}},
		{"null", "", 1, []string{"HÂLÂ HATA VERİYOR"}},
		{"null", "fixed", 0, []string{"DÜZELDİ", "başarılı varsayılan yazmalar"}},
		{"null", "newread", 3, []string{"KAYIT YETERSİZ", "SELECT * FROM customers"}},
		{"big", "", 0, []string{"AYNI"}},
		{"dup", "", 1, []string{"HÂLÂ HATA VERİYOR"}},
	} {
		t.Run(fmt.Sprintf("%s-%s", c.tape, c.mode), func(t *testing.T) {
			args := append([]string{"run", "--dir", tapes, "--app", app, "--db-listen", dbProxy, ids[c.tape], "--"}, php...)
			cmd := exec.Command(replay, args...)
			cmd.Env = append(os.Environ(), "DB_PORT="+port(dbProxy), "DEMO_MODE="+c.mode)
			out, _ := cmd.CombinedOutput()
			t.Logf("\n%s", out)
			if got := cmd.ProcessState.ExitCode(); got != c.code {
				t.Errorf("çıkış kodu %d, beklenen %d", got, c.code)
			}
			for _, w := range c.want {
				if !strings.Contains(string(out), w) {
					t.Errorf("çıktıda %q yok", w)
				}
			}
		})
	}
}

// Bağlantıyı istekler arasında açık tutan diller. Hatalı istek, deyimin
// hazırlandığı istekten sonra gelir.
func TestPooledLanguages(t *testing.T) {
	replay, tmp, db, stopDB := setup(t)
	goApp := filepath.Join(tmp, "goapp.exe")
	build := exec.Command("go", "build", "-o", goApp, ".")
	build.Dir = "app/go"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	python := os.Getenv("REPLAY_PYTHON")
	if python == "" {
		python = "python"
	}
	type lang struct {
		name, id string
		command  []string
		app, dbp string
		tapes    string
	}
	var langs []*lang
	for _, l := range []*lang{
		{name: "node", command: []string{"node", "app/node/app.js"}},
		{name: "python", command: []string{python, "app/python/app.py"}},
		{name: "go", command: []string{goApp}},
	} {
		if l.name == "node" && exec.Command("node", "-e", "require('./app/node/node_modules/mysql2')").Run() != nil ||
			l.name == "python" && exec.Command(python, "-c", "import pymysql").Run() != nil {
			t.Logf("%s atlandı: bağımlılık kurulu değil", l.name)
			continue
		}
		l.app, l.dbp, l.tapes = freeAddr(t), freeAddr(t), filepath.Join(tmp, "tapes-"+l.name)
		front := freeAddr(t)
		stopRec := start(t, front, nil, replay, "record", "--dir", l.tapes, "--listen", front, "--app", l.app, "--db-listen", l.dbp, "--db", db)
		stopApp := start(t, l.app, []string{"DB_PORT=" + port(l.dbp), "APP_PORT=" + port(l.app)}, l.command[0], l.command[1:]...)
		for _, c := range []struct{ id, want int }{{1, 200}, {2, 500}} {
			res, err := http.Get(fmt.Sprintf("http://%s/order?id=%d", front, c.id))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != c.want {
				t.Fatalf("%s id=%d: %d", l.name, c.id, res.StatusCode)
			}
		}
		for range 50 {
			if all, _ := tape.List(l.tapes); len(all) == 1 {
				l.id = all[0].ID
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if l.id == "" {
			t.Fatalf("%s: tam olarak bir kayıt bekleniyordu", l.name)
		}
		stopApp()
		stopRec()
		langs = append(langs, l)
	}
	stopDB()

	for _, l := range langs {
		for mode, want := range map[string]int{"": 1, "fixed": 0} {
			t.Run(l.name+"-"+mode, func(t *testing.T) {
				args := append([]string{"run", "--dir", l.tapes, "--app", l.app, "--db-listen", l.dbp, l.id, "--"}, l.command...)
				cmd := exec.Command(replay, args...)
				cmd.Env = append(os.Environ(), "DB_PORT="+port(l.dbp), "APP_PORT="+port(l.app), "DEMO_MODE="+mode)
				out, _ := cmd.CombinedOutput()
				t.Logf("\n%s", out)
				if got := cmd.ProcessState.ExitCode(); got != want {
					t.Errorf("çıkış kodu %d, beklenen %d", got, want)
				}
			})
		}
	}
}
