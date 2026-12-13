package e2e

import (
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// grpcFrame is one gRPC message: no compression, a length and the message. A
// protobuf message with one string field 1 is enough here.
func grpcFrame(s string) []byte {
	msg := append([]byte{0x0a, byte(len(s))}, s...)
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
}

// A gRPC call goes over HTTP/2 and reports its result in trailers. It must be
// recorded and replayed as such, with its messages masked.
func TestGRPC(t *testing.T) {
	var hits atomic.Int32
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.ProtoMajor != 2 || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") || r.Header.Get("Te") != "trailers" {
			http.Error(w, fmt.Sprintf("not gRPC: %s %v", r.Proto, r.Header), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		if strings.Contains(string(body), "user 2") {
			w.Header().Set("Grpc-Status", "5")
			w.Header().Set("Grpc-Message", "user 2 was deleted")
			return
		}
		w.Write(grpcFrame("ada@example.com"))
		w.Header().Set("Grpc-Status", "0")
	}))
	api.EnableHTTP2 = true
	api.StartTLS()
	defer api.Close()

	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	apiCA := filepath.Join(tmp, "api.pem")
	os.WriteFile(apiCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}), 0o600)
	// Go does not proxy calls to 127.0.0.1, so the apps call example.com, and
	// reqtape reaches the test server through a proxy of its own.
	mapping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", api.Listener.Addr().String())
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

	goClient := filepath.Join(tmp, "grpcclient.exe")
	if b, err := exec.Command("go", "build", "-o", goClient, "./app/grpcclient").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	clients := map[string][]string{"go": {goClient}}
	python := os.Getenv("REQTAPE_PYTHON")
	if python == "" {
		python = "python"
	}
	if exec.Command(python, "-c", "import grpc").Run() == nil {
		clients["python"] = []string{python, "app/python/grpcapp.py"} // the official library
	} else {
		t.Log("python skipped: grpcio is not installed")
	}
	set := []string{"--set", "APP_PORT={app_port}", "--set", "API_URL=https://example.com", "--set", "GRPC_TARGET=example.com:443"}

	ids := map[string]string{}
	for name, program := range clients {
		tapes := filepath.Join(tmp, "tapes-"+name)
		front := freeAddr(t)
		args := append(append([]string{"record", "--workers", "1", "--dir", tapes, "--listen", front, "--upstream-ca", apiCA}, set...), "--")
		stop := start(t, front, []string{"HTTPS_PROXY=" + mapping.URL, "NO_PROXY="}, reqtape, append(args, program...)...)
		res, err := http.Get("http://" + front + "/user?id=1")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "ada@example.com") {
			t.Fatalf("%s: %d %q", name, res.StatusCode, body)
		}
		if name == "go" && res.Header.Get("X-Protocol") != "HTTP/2.0" {
			t.Errorf("the app spoke %s to reqtape, want HTTP/2.0", res.Header.Get("X-Protocol"))
		}
		s := &session{front: front, tapes: tapes}
		s.get(t, "/user?id=2", 500)
		ids[name] = s.newest(t, 1)
		stop()
		rec, err := tape.Load(tapes, ids[name])
		if err != nil {
			t.Fatal(err)
		}
		if len(rec.Calls) != 1 || rec.Calls[0].Trailer.Get("Grpc-Status") != "5" {
			t.Fatalf("%s: calls %+v", name, rec.Calls)
		}
	}

	api.Close()
	before := hits.Load()
	for name, program := range clients {
		t.Run(name, func(t *testing.T) {
			replay := func(code int, want string, env ...string) {
				t.Helper()
				args := append(append([]string{"run", "--dir", filepath.Join(tmp, "tapes-"+name), "--app", freeAddr(t), "--out-listen", freeAddr(t)}, set...), ids[name], "--")
				cmd := exec.Command(reqtape, append(args, program...)...)
				cmd.Env = append(os.Environ(), env...)
				got, _ := cmd.CombinedOutput()
				if cmd.ProcessState.ExitCode() != code || !strings.Contains(string(got), want) {
					t.Errorf("exit code %d, want %d and %q\n%s", cmd.ProcessState.ExitCode(), code, want, got)
				}
			}
			replay(1, "STILL FAILING")
			replay(0, "FIXED", "DEMO_MODE=fixed")
		})
	}
	if hits.Load() != before {
		t.Error("a replay reached the real service")
	}
}
