package recorder

import (
	"net"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
)

// The primary of a replica set is found among its members, also when only a
// member that knows it is listed.
func TestPrimary(t *testing.T) {
	member := func(primary bool, names func() string) net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					for {
						m, err := mongowire.Read(conn)
						if err != nil {
							return
						}
						doc := mongowire.Document(mongowire.Bool("isWritablePrimary", primary), mongowire.String("primary", names()), mongowire.Double("ok", 1))
						if mongowire.Write(conn, m.Answer(1, doc)) != nil {
							return
						}
					}
				}()
			}
		}()
		return l
	}
	var b net.Listener
	a := member(false, func() string { return b.Addr().String() })
	b = member(true, func() string { return b.Addr().String() })
	dead := "127.0.0.1:1"
	for _, list := range []string{dead + "," + a.Addr().String(), a.Addr().String() + "," + dead} {
		s, err := ParseServer(list, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := s.dialSecure()
		if err != nil {
			t.Fatalf("%s: %v", list, err)
		}
		if got := conn.RemoteAddr().String(); got != b.Addr().String() {
			t.Errorf("%s: connected to %s, want the primary %s", list, got, b.Addr())
		}
		conn.Close()
	}
}
