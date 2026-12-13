package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// traffic sends n requests, 16 at a time, and returns how often each status came.
// Status 0 is a broken connection.
func traffic(n int, url func(i int) string) (count map[int]int, median time.Duration) {
	count = map[int]int{}
	var took []time.Duration
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := make(chan int)
	client := &http.Client{Timeout: 30 * time.Second}
	for range 16 {
		wg.Go(func() {
			for i := range next {
				at, status := time.Now(), 0
				if res, err := client.Get(url(i)); err == nil {
					io.Copy(io.Discard, res.Body)
					res.Body.Close()
					status = res.StatusCode
				}
				mu.Lock()
				count[status]++
				took = append(took, time.Since(at))
				mu.Unlock()
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	slices.Sort(took)
	return count, took[len(took)/2]
}

// eventually repeats a request until it has the wanted status.
func eventually(t *testing.T, url string, want int) {
	t.Helper()
	status := 0
	for range 100 {
		if res, err := http.Get(url); err == nil {
			res.Body.Close()
			if status = res.StatusCode; status == want {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s: still %d, want %d", url, status, want)
}

// The recorder must never be the reason that a site is down.
func TestHardship(t *testing.T) {
	replay, tmp, db, stopDB := setup(t)
	mysqld := filepath.Join(os.Getenv("REQTAPE_MYSQL_BIN"), "mysqld")
	startDB := func() func() {
		return start(t, db, nil, mysqld, "--no-defaults", "--datadir="+filepath.Join(tmp, "data"), "--port="+port(db),
			"--bind-address=127.0.0.1", "--socket="+filepath.Join(tmp, "db.sock"), "--max-allowed-packet=64M", "--innodb-log-file-size=256M")
	}
	for name, command := range languages(t, tmp) {
		if name != "php" && name != "node" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			front, tapes := freeAddr(t), filepath.Join(tmp, "tapes-"+name)
			args := []string{"record", "--workers", "4", "--dir", tapes, "--listen", front, "--db", db,
				"--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}", "--"}
			start(t, front, nil, replay, append(args, command...)...)

			count, median := traffic(600, func(i int) string { return fmt.Sprintf("http://%s/order?id=%d", front, i%2+1) })
			t.Logf("load: %v, median %v", count, median)
			if count[200] != 300 || count[500] != 300 {
				t.Errorf("under load: %v, want 300 of 200 and 500", count)
			}
			if all, _ := tape.List(tapes); len(all) != 10 {
				t.Errorf("%d recordings of one failure, want 10", len(all))
			}

			stopDB()
			count, _ = traffic(40, func(int) string { return "http://" + front + "/order?id=1" })
			t.Logf("without the database: %v", count)
			if count[200] != 0 || count[0] != 0 {
				t.Errorf("without the database: %v, want errors from the app", count)
			}
			stopDB = startDB()
			eventually(t, "http://"+front+"/order?id=1", 200)
			count, _ = traffic(100, func(int) string { return "http://" + front + "/order?id=1" })
			if count[200] != 100 {
				t.Errorf("after the database came back: %v", count)
			}

			if name == "node" {
				for range 4 { // every copy of the app
					if res, err := http.Get("http://" + front + "/crash"); err == nil {
						res.Body.Close()
					}
				}
				eventually(t, "http://"+front+"/order?id=1", 200)
				time.Sleep(3 * time.Second)
				if count, _ = traffic(100, func(int) string { return "http://" + front + "/order?id=1" }); count[200] != 100 {
					t.Errorf("after the app crashed: %v", count)
				}
			}
		})
	}
	stopDB()
}

// The Worker must not change anything on its way, whatever the size, and has to
// keep the site working next to failures.
func TestWorkerTraffic(t *testing.T) {
	if _, err := os.Stat("cloudflare/node_modules/miniflare"); err != nil {
		t.Skip("miniflare is not installed")
	}
	tmp := t.TempDir()
	replay := buildReplay(t, tmp)
	site := listen(t)
	go http.Serve(site, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("X-Sum", fmt.Sprintf("%x", sha256.Sum256(body)))
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/fails":
			http.Error(w, "broken", 500)
		default:
			w.Write(body)
		}
	}))
	front, project := freeAddr(t), filepath.Join(tmp, "worker")
	if out, err := exec.Command(replay, "cloudflare", "init", "--dir", filepath.Join(tmp, "tapes"), "--out", project, "--route", "shop.example/*", "--url", "http://"+front).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	start(t, front, nil, "node", "cloudflare/serve.js", project, port(front), site.Addr().String())

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, size := range []int{0, 1, 1 << 20, 1<<20 + 1, 20 << 20} {
		for _, chunked := range []bool{false, true} {
			data := make([]byte, size)
			rand.Read(data)
			var body io.Reader = bytes.NewReader(data)
			if chunked {
				body = struct{ io.Reader }{body} // hides the length
			}
			res, err := client.Post("http://"+front+"/echo", "application/octet-stream", body)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 200 || !bytes.Equal(got, data) || res.Header.Get("X-Sum") != fmt.Sprintf("%x", sha256.Sum256(data)) || len(res.Header["Set-Cookie"]) != 2 {
				t.Errorf("%d bytes, chunked %t: status %d, %d bytes back, cookies %v", size, chunked, res.StatusCode, len(got), res.Header["Set-Cookie"])
			}
		}
	}
	res, err := client.Get("http://" + front + "/moved")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || res.Header.Get("Location") != "/elsewhere" {
		t.Errorf("redirect: %d to %q", res.StatusCode, res.Header.Get("Location"))
	}

	count, median := traffic(1000, func(i int) string { return "http://" + front + []string{"/", "/", "/fails", "/?a=b"}[i%4] })
	t.Logf("%v, median %v on %s", count, median, runtime.GOOS)
	if count[200] != 750 || count[500] != 250 {
		t.Errorf("under load: %v", count)
	}
	time.Sleep(time.Second)
	out, err := exec.Command(replay, "fetch", "--dir", filepath.Join(tmp, "tapes")).CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "1 new") {
		t.Errorf("the same failure should be captured once: %v\n%s", err, out)
	}
}
