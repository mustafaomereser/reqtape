package e2e

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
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
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// WebSockets must work through the recorder without keeping the only copy of
// the app busy, and outbound ones must be passed on.
func TestWebSocket(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(h[:]))
		rw.Flush()
		io.Copy(conn, rw)
	}))
	defer upstream.Close()
	mapping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", upstream.Listener.Addr().String())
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

	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	app := filepath.Join(tmp, "wsapp.exe")
	if b, err := exec.Command("go", "build", "-o", app, "./app/wsapp").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	ca := filepath.Join(tmp, "upstream.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0o600)
	tapes, front := filepath.Join(tmp, "tapes"), freeAddr(t)
	start(t, front, []string{"HTTPS_PROXY=" + mapping.URL, "NO_PROXY="}, reqtape, "record", "--workers", "1", "--dir", tapes, "--listen", front,
		"--upstream-ca", ca, "--set", "APP_PORT={app_port}", "--set", "UPSTREAM_WS=wss://example.com/socket", "--", app)

	for i := range 3 { // more than there are workers
		conn, err := net.Dial("tcp", front)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		br := bufio.NewReader(conn)
		res, err := http.ReadResponse(br, nil)
		if err != nil || res.StatusCode != 101 {
			t.Fatalf("WebSocket %d: %v %v", i, res, err)
		}
		fmt.Fprintf(conn, "hello %d", i)
		got := make([]byte, 7)
		if _, err := io.ReadFull(br, got); err != nil || string(got) != fmt.Sprintf("hello %d", i) {
			t.Fatalf("WebSocket %d echoed %q: %v", i, got, err)
		}
	}

	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Get("http://" + front + "/fail")
	if err != nil {
		t.Fatalf("a request while WebSockets are open: %v", err)
	}
	res.Body.Close()
	res, err = client.Get("http://" + front + "/relay")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "PING" {
		t.Errorf("outbound WebSocket: %d %q", res.StatusCode, body)
	}
	time.Sleep(500 * time.Millisecond)
	list, _ := tape.List(tapes)
	if len(list) != 1 || !strings.HasPrefix(list[0].Request.URI, "/fail") {
		for _, l := range list {
			t.Log(l.Request.URI)
		}
		t.Errorf("%d recordings, want only /fail", len(list))
	}
}
