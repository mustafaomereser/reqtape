// Package outbound is an HTTP proxy that also decrypts HTTPS, so that the calls
// an app makes to other services can be recorded and replayed.
package outbound

import (
	"bufio"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// Proxy passes every request to Handler with an absolute URL.
type Proxy struct {
	CA      *CA
	Handler http.Handler
}

func (p *Proxy) Serve(l net.Listener) error { return newServer(p).Serve(l) }

func newServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		if !r.URL.IsAbs() {
			http.Error(w, "reqtape: this is an HTTP proxy", http.StatusBadRequest)
			return
		}
		StripHopHeaders(r.Header)
		p.Handler.ServeHTTP(w, r)
		return
	}

	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "reqtape: bad CONNECT target", http.StatusBadRequest)
		return
	}
	authority := strings.TrimSuffix(r.Host, ":443")
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		conn.Close()
		return
	}
	if b, err := rw.Reader.Peek(1); err != nil || b[0] != 0x16 { // TLS handshake record
		if err == nil {
			log.Printf("closed non-TLS tunnel to %s: not supported", r.Host)
		}
		conn.Close()
		return
	}
	secure := tls.Server(&bufferedConn{conn, rw.Reader}, &tls.Config{
		NextProtos:     []string{"h2", "http/1.1"}, // gRPC needs HTTP/2
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.CA.leaf(host) },
	})
	newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Scheme, r.URL.Host = "https", authority
		StripHopHeaders(r.Header)
		p.Handler.ServeHTTP(w, r)
	})).Serve(&singleListener{conn: secure})
}

// StripHopHeaders removes headers that only apply to a single connection.
func StripHopHeaders(h http.Header) {
	trailers := strings.EqualFold(h.Get("Te"), "trailers") // gRPC servers insist on it
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(name)
	}
	if trailers {
		h.Set("Te", "trailers")
	}
}

// bufferedConn keeps the bytes the HTTP server had already read before hijacking.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// singleListener hands one connection to an http.Server, which keeps serving it
// after Accept fails.
type singleListener struct{ conn net.Conn }

func (l *singleListener) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, io.EOF
	}
	c := l.conn
	l.conn = nil
	return c, nil
}
func (l *singleListener) Close() error   { return nil }
func (l *singleListener) Addr() net.Addr { return &net.TCPAddr{} }
