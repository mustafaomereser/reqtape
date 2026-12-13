// Package localtls lets apps reach reqtape's databases over TLS, for drivers set
// to require it. The certificate comes from reqtape's own authority, which apps
// are told to trust through SSL_CERT_FILE and the like.
package localtls

import (
	"bufio"
	"crypto/tls"
	"net"
	"sync"
)

// handshake is the first byte of a TLS connection. No database protocol that
// reqtape speaks starts with it.
const handshake = 0x16

// Listener wraps the connections of l in TLS when the client starts with a
// TLS handshake, as rediss://, MongoDB with tls=true and PostgreSQL with
// sslnegotiation=direct do. Other connections are left as they are. Only for
// protocols where the client speaks first.
func Listener(l net.Listener, config *tls.Config) net.Listener {
	if config == nil {
		return l
	}
	return &listener{Listener: l, config: config}
}

type listener struct {
	net.Listener
	config *tls.Config
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &sniffed{Conn: c, config: l.config}, nil
}

// sniffed decides on its first read or write, so that Accept does not wait for
// a slow client.
type sniffed struct {
	net.Conn
	config *tls.Config
	once   sync.Once
	inner  net.Conn
}

func (c *sniffed) setup() {
	b := Buffered(c.Conn)
	if first, err := b.r.Peek(1); err == nil && first[0] == handshake {
		c.inner = tls.Server(b, c.config)
		return
	}
	c.inner = b
}

func (c *sniffed) Read(p []byte) (int, error) {
	c.once.Do(c.setup)
	return c.inner.Read(p)
}

func (c *sniffed) Write(p []byte) (int, error) {
	c.once.Do(c.setup)
	return c.inner.Write(p)
}

// BufferedConn is a connection whose reads go through a bufio.Reader, so that
// what was peeked is not lost.
type BufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Buffered wraps conn.
func Buffered(conn net.Conn) *BufferedConn {
	return &BufferedConn{Conn: conn, r: bufio.NewReader(conn)}
}

// With wraps conn, reading first what r holds. r must read from conn.
func With(conn net.Conn, r *bufio.Reader) *BufferedConn {
	return &BufferedConn{Conn: conn, r: r}
}

func (c *BufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// Server starts TLS on a connection whose client asked for it, keeping what r
// has already read from conn.
func Server(conn net.Conn, r *bufio.Reader, config *tls.Config) (*tls.Conn, error) {
	s := tls.Server(With(conn, r), config)
	if err := s.Handshake(); err != nil {
		return nil, err
	}
	return s, nil
}
