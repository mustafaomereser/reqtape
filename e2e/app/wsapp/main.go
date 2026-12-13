// Command wsapp is a test app with a WebSocket that echoes what it gets, and
// pages that fail. With UPSTREAM_WS set, /relay opens a WebSocket to that URL
// through the proxy in HTTPS_PROXY and returns its first answer.
package main

import (
	"bufio"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func accept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

func main() {
	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept(r.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		io.Copy(conn, rw) // the frames themselves do not matter here
	})
	http.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "broken", 500) })
	// /outer calls the app's own public address, SELF_URL, during the request.
	http.HandleFunc("/inner", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "inner") })
	http.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
		res, err := http.Get(os.Getenv("SELF_URL") + "/inner")
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer res.Body.Close()
		io.Copy(w, res.Body)
	})
	http.HandleFunc("/relay", func(w http.ResponseWriter, r *http.Request) {
		answer, err := relay(os.Getenv("UPSTREAM_WS"))
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		io.WriteString(w, answer)
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("APP_PORT"), nil))
}

// relay connects to a wss:// URL through the proxy, sends "ping" and returns what comes back.
func relay(target string) (string, error) {
	u, _ := url.Parse(target)
	proxy, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: u.Host}})
	if err != nil || proxy == nil {
		return "", fmt.Errorf("no proxy: %v", err)
	}
	conn, err := net.Dial("tcp", proxy.Host)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", net.JoinHostPort(u.Hostname(), "443"))
	br := bufio.NewReader(conn)
	if res, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"}); err != nil || res.StatusCode != 200 {
		return "", fmt.Errorf("CONNECT via %s: %v %v", proxy.Host, res, err)
	}
	roots := x509.NewCertPool()
	if b, err := os.ReadFile(os.Getenv("SSL_CERT_FILE")); err == nil {
		roots.AppendCertsFromPEM(b)
	}
	secure := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), RootCAs: roots, NextProtos: []string{"http/1.1"}})
	fmt.Fprintf(secure, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", u.RequestURI(), u.Host)
	sr := bufio.NewReader(secure)
	res, err := http.ReadResponse(sr, nil)
	if err != nil {
		return "", err
	}
	if res.StatusCode != 101 {
		return "", fmt.Errorf("upgrade: %s", res.Status)
	}
	io.WriteString(secure, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(sr, buf); err != nil {
		return "", err
	}
	return strings.ToUpper(string(buf)), nil
}
