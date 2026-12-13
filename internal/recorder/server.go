package recorder

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/resp"
)

// Server is a real database; the zero value means there is none.
type Server struct {
	addr   string
	tls    *tls.Config // nil for an unencrypted connection
	master string      // for a Redis Sentinel at addr, the name of the master
	// cluster is set for a node of a Redis Cluster.
	cluster bool
	// members of a MongoDB replica set, of which the primary is used
	members []string
}

// ParseServer reads HOST:PORT, optionally after tls:// or, to accept any
// certificate, tls+insecure://.
func ParseServer(s string, roots *x509.CertPool) (Server, error) {
	if s == "" {
		return Server{}, nil
	}
	out := Server{addr: s}
	if rest, ok := strings.CutPrefix(s, "cluster://"); ok {
		out.addr, out.cluster = rest, true
	} else if rest, ok := strings.CutPrefix(s, "cluster+tls://"); ok {
		out.addr, out.cluster, out.tls = rest, true, &tls.Config{RootCAs: roots}
	} else if rest, ok := strings.CutPrefix(s, "sentinel://"); ok {
		addr, name, _ := strings.Cut(rest, "/")
		if name == "" {
			return Server{}, fmt.Errorf("%s: name the master, as in sentinel://HOST:PORT/mymaster", s)
		}
		out.addr, out.master = addr, name
	} else if scheme, addr, ok := strings.Cut(s, "://"); ok {
		if scheme != "tls" && scheme != "tls+insecure" {
			return Server{}, fmt.Errorf("%s: unknown scheme; use HOST:PORT, tls://HOST:PORT or tls+insecure://HOST:PORT", s)
		}
		out.addr, out.tls = addr, &tls.Config{RootCAs: roots, InsecureSkipVerify: scheme == "tls+insecure"}
	}
	if list := strings.Split(out.addr, ","); len(list) > 1 {
		out.addr, out.members = list[0], list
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
	if len(s.members) > 0 {
		return nil, errors.New("a list of servers is only for a MongoDB replica set")
	}
	if s.master == "" {
		return net.DialTimeout("tcp", s.addr, 10*time.Second)
	}
	// Asked again for each connection, so that a failover is followed.
	conn, err := net.DialTimeout("tcp", s.addr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	master, err := resp.AskSentinel(conn, s.master)
	conn.Close()
	if err != nil {
		return nil, err
	}
	return net.DialTimeout("tcp", master, 10*time.Second)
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
	if len(s.members) > 0 {
		return s.dialPrimary()
	}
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

// dialPrimary connects to the member of a MongoDB replica set that is the
// primary now, so that a failover is followed.
func (s Server) dialPrimary() (net.Conn, error) {
	var errs []error
	try := slices.Clone(s.members)
	for i := 0; i < len(try) && i < 10; i++ {
		addr := try[i]
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		one := s
		if s.tls != nil {
			one.tls = s.tls.Clone()
			one.tls.ServerName, _, _ = net.SplitHostPort(addr)
		}
		member, err := one.secure(conn)
		if err != nil {
			conn.Close()
			errs = append(errs, err)
			continue
		}
		member.SetDeadline(time.Now().Add(10 * time.Second))
		primary, known, err := mongowire.AskPrimary(member)
		member.Close() // drivers must send the first hello on a connection themselves
		if err == nil && primary {
			if conn, err = net.DialTimeout("tcp", addr, 10*time.Second); err == nil {
				if member, err = one.secure(conn); err == nil {
					return member, nil
				}
				conn.Close()
			}
			errs = append(errs, err)
			continue
		}
		if err != nil {
			errs = append(errs, err)
		}
		if known != "" && !slices.Contains(try, known) {
			try = append(try, known)
		} else if known != "" {
			// Ask the member it names next.
			j := slices.Index(try, known)
			if j > i+1 {
				try[i+1], try[j] = try[j], try[i+1]
			}
		}
	}
	return nil, fmt.Errorf("no primary among %s: %w", strings.Join(s.members, ","), errors.Join(errs...))
}
