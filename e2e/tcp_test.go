package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"replay/internal/mask"
	"replay/internal/player"
	"replay/internal/recorder"
	"replay/internal/tape"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// store is a small in-memory server that speaks the Redis protocol.
func store(l net.Listener) {
	var mu sync.Mutex
	data := map[string]string{}
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			r := bufio.NewReader(conn)
			for {
				args, err := readCommand(r)
				if err != nil {
					return
				}
				mu.Lock()
				switch strings.ToUpper(args[0]) {
				case "SET":
					data[args[1]] = args[2]
					io.WriteString(conn, "+OK\r\n")
				case "GET":
					if v, ok := data[args[1]]; ok {
						fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
					} else {
						io.WriteString(conn, "$-1\r\n")
					}
				default:
					io.WriteString(conn, "-ERR unknown command\r\n")
				}
				mu.Unlock()
			}
		}()
	}
}

func readCommand(r *bufio.Reader) ([]string, error) {
	number := func() (int, error) {
		line, err := r.ReadString('\n')
		if err != nil || len(line) < 4 {
			return 0, io.ErrUnexpectedEOF
		}
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	n, err := number()
	args := make([]string, n)
	for i := 0; i < n && err == nil; i++ {
		var size int
		if size, err = number(); err == nil {
			b := make([]byte, size+2)
			_, err = io.ReadFull(r, b)
			args[i] = string(b[:size])
		}
	}
	return args, err
}

func command(args ...string) string {
	s := fmt.Sprintf("*%d\r\n", len(args))
	for _, a := range args {
		s += fmt.Sprintf("$%d\r\n%s\r\n", len(a), a)
	}
	return s
}

// The app keeps one connection open, writes a session, reads it twice in a
// pipeline and fails on what it finds.
func TestTCP(t *testing.T) {
	real := listen(t)
	go store(real)

	var addr string // where the app finds the store
	var conn net.Conn
	var r *bufio.Reader
	extra := false
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if conn == nil {
			var err error
			if conn, err = net.Dial("tcp", addr); err != nil {
				http.Error(w, "no store", http.StatusInternalServerError)
				return
			}
			r = bufio.NewReader(conn)
		}
		email := req.URL.Query().Get("email")
		io.WriteString(conn, command("SET", "session", `{"email":"`+email+`"}`))
		answer, _ := r.ReadString('\n')
		io.WriteString(conn, command("GET", "session")+command("GET", "nothing"))
		for range 3 {
			line, _ := r.ReadString('\n')
			answer += line
		}
		if extra {
			io.WriteString(conn, command("GET", "unrecorded"))
			r.ReadString('\n')
		}
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, answer)
	}))
	defer app.Close()
	appURL, _ := url.Parse(app.URL)

	dir, proxy := t.TempDir(), listen(t)
	rec := &recorder.Recorder{Dir: dir, Mask: func(t *tape.Tape) (*tape.Tape, error) { return mask.Tape(t, nil, nil) }}
	go rec.ServeTCP(proxy, "redis", real.Addr().String())
	addr = proxy.Addr().String()
	front := httptest.NewServer(rec.Handler(appURL))
	defer front.Close()
	res, err := http.Get(front.URL + "/?email=ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), "ada@example.com") {
		t.Fatalf("recording changed the response: %q", body)
	}
	front.Close()
	real.Close()

	tapes, err := tape.List(dir)
	if err != nil || len(tapes) != 1 || len(tapes[0].Exchanges) != 2 {
		t.Fatalf("expected one recording with two exchanges: %v", err)
	}
	for _, e := range tapes[0].Exchanges {
		if strings.Contains(string(e.Request)+string(e.Response), "ada@") {
			t.Errorf("the recording contains an email address: %q %q", e.Request, e.Response)
		}
	}

	for _, c := range []struct {
		extra bool
		want  player.Verdict
	}{{false, player.StillFails}, {true, player.Incomplete}} {
		p := player.New(tapes[0])
		fake := listen(t)
		go p.ServeTCP(fake, "redis")
		addr, conn, extra = fake.Addr().String(), nil, c.extra
		got, err := p.Run(context.Background(), appURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		if got.Verdict != c.want || !got.SameBody || len(got.Unused) != 0 {
			t.Errorf("extra read %t: %+v\nnow:      %q\nrecorded: %q", c.extra, got, got.Body, tapes[0].Response.Body)
		}
	}
}

// The same through the command line, with a real app, a real client library and,
// if REPLAY_REDIS_SERVER names its program, a real Redis.
func TestTCPCommand(t *testing.T) {
	replay, tmp, db, stopDB := setup(t)
	redis, stopRedis := "", func() {}
	if bin := os.Getenv("REPLAY_REDIS_SERVER"); bin != "" {
		redis = freeAddr(t)
		stopRedis = start(t, redis, nil, bin, "--port", port(redis), "--bind", "127.0.0.1", "--save", "", "--dir", tmp)
	} else {
		real := listen(t)
		go store(real)
		redis, stopRedis = real.Addr().String(), func() { real.Close() }
	}
	set := []string{"--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}", "--set", "STORE={redis}"}
	sessions, ids := map[string]*session{}, map[string]string{}
	for name, command := range languages(t, tmp) {
		if name == "php" && exec.Command("php", "-r", "exit(class_exists('Redis') ? 0 : 1);").Run() != nil {
			t.Log("php skipped: the redis extension is not installed")
			continue
		}
		s := &session{replay: replay, tapes: filepath.Join(tmp, "tapes-"+name), front: freeAddr(t), command: command}
		args := append([]string{"record", "--workers", "1", "--dir", s.tapes, "--listen", s.front, "--db", db, "--tcp", "redis=" + redis}, set...)
		stop := start(t, s.front, nil, replay, append(append(args, "--"), command...)...)
		s.get(t, "/store?key=a", 500) // some clients connect here and keep the connection
		s.newest(t, 1)
		s.get(t, "/store?key=b", 500)
		ids[name] = s.newest(t, 2)
		stop()
		sessions[name] = s
	}
	stopDB()
	stopRedis()

	for name, s := range sessions {
		t.Run(name, func(t *testing.T) {
			for mode, want := range map[string]string{"": "STILL FAILING", "fixed": "FIXED"} {
				args := append([]string{"run", "--dir", s.tapes, "--app", freeAddr(t), "--db-listen", freeAddr(t), "--out-listen", freeAddr(t)}, set...)
				cmd := exec.Command(replay, append(append(args, ids[name], "--"), s.command...)...)
				cmd.Env = append(os.Environ(), "DEMO_MODE="+mode)
				out, _ := cmd.CombinedOutput()
				t.Logf("\n%s", out)
				if !strings.Contains(string(out), "\n"+want) {
					t.Errorf("mode %q: want %s", mode, want)
				}
			}
		})
	}
}
