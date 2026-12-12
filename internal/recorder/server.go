package recorder

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strings"
	"time"
)

// Server is a real database; the zero value means there is none.
type Server struct {
	addr string
	tls  *tls.Config // nil for an unencrypted connection
}

// ParseServer reads HOST:PORT, optionally after tls:// or, to accept any
// certificate, tls+insecure://.
func ParseServer(s string, roots *x509.CertPool) (Server, error) {
	if s == "" {
		return Server{}, nil
	}
	out := Server{addr: s}
	if scheme, addr, ok := strings.Cut(s, "://"); ok {
		if scheme != "tls" && scheme != "tls+insecure" {
			return Server{}, fmt.Errorf("%s: unknown scheme; use HOST:PORT, tls://HOST:PORT or tls+insecure://HOST:PORT", s)
		}
		out.addr, out.tls = addr, &tls.Config{RootCAs: roots, InsecureSkipVerify: scheme == "tls+insecure"}
	}
	host, _, err := net.SplitHostPort(out.addr)
	if err != nil {
		return Server{}, err
	}
	if out.tls != nil {
		out.tls.ServerName = host
	}
	return out, nil
}

func (s Server) dial() (net.Conn, error) {
	return net.DialTimeout("tcp", s.addr, 10*time.Second)
}

// secure starts TLS on an open connection, if it is wanted.
func (s Server) secure(conn net.Conn) (net.Conn, error) {
	if s.tls == nil {
		return conn, nil
	}
	t := tls.Client(conn, s.tls)
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := t.Handshake(); err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return t, nil
}

// dialSecure is for databases that use TLS from the first byte.
func (s Server) dialSecure() (net.Conn, error) {
	conn, err := s.dial()
	if err != nil {
		return nil, err
	}
	t, err := s.secure(conn)
	if err != nil {
		conn.Close()
	}
	return t, err
}

// Database is one that has its own proxy.
type Database struct {
	Name  string
	Serve func(*Recorder, net.Listener) error
}

func (r *Recorder) Databases() []Database {
	var out []Database
	for _, d := range []struct {
		Database
		server Server
	}{
		{Database{"mysql", (*Recorder).ServeDB}, r.DB},
		{Database{"postgres", (*Recorder).ServePostgres}, r.Postgres},
		{Database{"redis", (*Recorder).ServeRedis}, r.Redis},
		{Database{"mongo", (*Recorder).ServeMongo}, r.Mongo},
	} {
		if d.server.addr != "" {
			out = append(out, d.Database)
		}
	}
	return out
}

func (r *Recorder) databases() []string {
	var out []string
	for _, d := range r.Databases() {
		out = append(out, d.Name)
	}
	return out
}
