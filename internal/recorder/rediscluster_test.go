package recorder

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/resp"
)

// fakeNode is a cluster node that holds the slots from first to last. It
// redirects other keys to the other node, and the key "ask" with ASK.
type fakeNode struct {
	name        string
	l           net.Listener
	first, last int
	other       *fakeNode
	stale       string // what CLUSTER SLOTS says: everything is on this node
	mu          sync.Mutex
	authed      int
}

func (n *fakeNode) serve() {
	for {
		conn, err := n.l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			r := bufio.NewReader(conn)
			asking, multi := false, []string(nil)
			inMulti := false
			for {
				args, _, err := resp.ReadCommand(r)
				if err != nil {
					return
				}
				name := resp.Name(args)
				var reply string
				switch {
				case name == "AUTH":
					n.mu.Lock()
					n.authed++
					n.mu.Unlock()
					reply = "+OK\r\n"
				case name == "ASKING":
					asking, reply = true, "+OK\r\n"
				case name == "CLUSTER":
					host, port, _ := net.SplitHostPort(n.stale)
					reply = fmt.Sprintf("*1\r\n*3\r\n:0\r\n:16383\r\n*2\r\n$%d\r\n%s\r\n:%s\r\n", len(host), host, port)
					if n.stale == "" { // the truth
						reply = fmt.Sprintf("*2\r\n*3\r\n:%d\r\n:%d\r\n*2\r\n$9\r\n127.0.0.1\r\n:%s\r\n*3\r\n:%d\r\n:%d\r\n*2\r\n$9\r\n127.0.0.1\r\n:%s\r\n",
							n.first, n.last, port0(n.l), n.other.first, n.other.last, port0(n.other.l))
					}
				case name == "MULTI":
					inMulti, multi, reply = true, nil, "+OK\r\n"
				case name == "EXEC":
					reply = fmt.Sprintf("*%d\r\n%s", len(multi), strings.Join(multi, ""))
					inMulti = false
				default:
					key := string(args[1])
					slot := resp.Slot(args[1])
					one := fmt.Sprintf("$%d\r\n%s\r\n", len(n.name+":"+key), n.name+":"+key)
					switch {
					case key == "ask" && n.name == "a":
						reply = fmt.Sprintf("-ASK %d %s\r\n", slot, n.other.l.Addr())
					case key == "ask" && !asking:
						reply = fmt.Sprintf("-MOVED %d %s\r\n", slot, n.other.l.Addr())
					case key != "ask" && (slot < n.first || slot > n.last):
						reply = fmt.Sprintf("-MOVED %d %s\r\n", slot, n.other.l.Addr())
					case inMulti:
						multi, reply = append(multi, one), "+QUEUED\r\n"
					default:
						reply = one
					}
					asking = false
				}
				conn.Write([]byte(reply))
			}
		}()
	}
}

func port0(l net.Listener) string { _, p, _ := net.SplitHostPort(l.Addr().String()); return p }

func TestCluster(t *testing.T) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	a := &fakeNode{name: "a", l: listen(), first: 0, last: 8191}
	b := &fakeNode{name: "b", l: listen(), first: 8192, last: 16383}
	a.other, b.other = b, a
	a.stale = a.l.Addr().String() // a first claims every slot
	go a.serve()
	go b.serve()

	cl := &cluster{seed: Server{addr: a.l.Addr().String(), cluster: true}, nodes: map[string]*clusterNode{}}
	defer cl.close()
	do := func(want string, words ...string) {
		t.Helper()
		var args [][]byte
		raw := fmt.Sprintf("*%d\r\n", len(words))
		for _, w := range words {
			args = append(args, []byte(w))
			raw += fmt.Sprintf("$%d\r\n%s\r\n", len(w), w)
		}
		reply, err := cl.do(args, []byte(raw), resp.Name(args))
		if err != nil || string(reply) != want {
			t.Fatalf("%v: %q %v, want %q", words, reply, err, want)
		}
	}
	do("+OK\r\n", "AUTH", "secret")
	do("$5\r\na:bar\r\n", "GET", "bar") // slot 5061
	do("$5\r\nb:foo\r\n", "GET", "foo") // slot 12182: MOVED, then the real layout
	do("$5\r\nb:ask\r\n", "GET", "ask") // ASK
	do("$5\r\nb:foo\r\n", "GET", "foo") // straight to b now
	do("+OK\r\n", "MULTI")
	do("+QUEUED\r\n", "SET", "{foo}x", "1")
	do("+QUEUED\r\n", "SET", "{foo}y", "1")
	do("*2\r\n$8\r\nb:{foo}x\r\n$8\r\nb:{foo}y\r\n", "EXEC")
	do("+OK\r\n", "MULTI") // an empty transaction never reaches a node
	do("*0\r\n", "EXEC")
	if b.authed != 1 || a.authed != 1 {
		t.Errorf("AUTH reached a %d and b %d times, want once each", a.authed, b.authed)
	}
}
