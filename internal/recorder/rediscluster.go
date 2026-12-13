package recorder

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/resp"
)

// The app sees reqtape as a cluster with one node, itself. reqtape sends each
// command to the master that holds its key and follows redirections, so that
// the app never learns the real nodes' addresses. Commands are handled one at a
// time.
func (r *Recorder) proxyRedisCluster(client net.Conn) error {
	c := &redisConn{r: r}
	cl := &cluster{seed: r.Redis, nodes: map[string]*clusterNode{}}
	defer cl.close()
	from, w := bufio.NewReader(client), bufio.NewWriter(client)
	self := client.LocalAddr().String()
	for {
		if from.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return nil
			}
		}
		args, raw, err := resp.ReadCommand(from)
		if err != nil {
			return nil // the client left
		}
		if len(args) == 0 {
			continue
		}
		name := resp.Name(args)
		if reply := resp.ClusterReply(args, self); reply != nil {
			w.Write(reply) // not recorded: a replay gives the same answers itself
			continue
		}
		if resp.Subscribes(name) {
			w.WriteString("-ERR reqtape does not support subscriptions through Redis Cluster\r\n")
			continue
		}
		if err := c.sent(args, len(raw)); err != nil {
			return err
		}
		reply, err := cl.do(args, raw, name)
		if err != nil {
			return err
		}
		if err := c.received(reply); err != nil {
			return err
		}
		w.Write(reply)
		if name == "QUIT" {
			return w.Flush()
		}
	}
}

type clusterNode struct {
	conn net.Conn
	r    *bufio.Reader
}

type cluster struct {
	seed  Server
	nodes map[string]*clusterNode
	slots []string // the master of each slot, once known
	setup [][]byte // commands that each new connection to a node must get first

	tx      string // the node of the transaction or of WATCH
	multi   bool   // MULTI was answered, the node is not known yet
	inMulti bool
}

func (cl *cluster) close() {
	for _, n := range cl.nodes {
		n.conn.Close()
	}
}

// node returns a connection to addr, opened with the setup commands.
func (cl *cluster) node(addr string) (*clusterNode, error) {
	if n := cl.nodes[addr]; n != nil {
		return n, nil
	}
	s := cl.seed
	s.addr = addr
	if s.tls != nil {
		s.tls = s.tls.Clone()
		s.tls.ServerName, _, _ = net.SplitHostPort(addr)
	}
	conn, err := s.dialSecure()
	if err != nil {
		return nil, err
	}
	n := &clusterNode{conn: conn, r: bufio.NewReader(conn)}
	for _, raw := range cl.setup {
		if _, err := n.call(raw); err != nil {
			conn.Close()
			return nil, err
		}
	}
	cl.nodes[addr] = n
	return n, nil
}

func (n *clusterNode) call(raw []byte) ([]byte, error) {
	if _, err := n.conn.Write(raw); err != nil {
		return nil, err
	}
	return resp.ReadReply(n.r)
}

// any is the node for commands without keys.
func (cl *cluster) any() string {
	if cl.tx != "" {
		return cl.tx
	}
	for addr := range cl.nodes {
		return addr
	}
	return cl.seed.addr
}

// learn asks a node which master holds which slots.
func (cl *cluster) learn(addr string) error {
	n, err := cl.node(addr)
	if err != nil {
		return err
	}
	reply, err := n.call([]byte("*2\r\n$7\r\nCLUSTER\r\n$5\r\nSLOTS\r\n"))
	if err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(addr)
	ranges, err := resp.ParseSlots(reply, host)
	if err != nil {
		return fmt.Errorf("Redis Cluster: %w", err)
	}
	cl.slots = make([]string, resp.Slots)
	for _, s := range ranges {
		for i := max(s.First, 0); i <= min(s.Last, resp.Slots-1); i++ {
			cl.slots[i] = s.Addr
		}
	}
	return nil
}

// route returns the node for a command.
func (cl *cluster) route(args [][]byte) (string, error) {
	i := resp.KeyIndex(args)
	if i < 0 {
		return cl.any(), nil
	}
	if cl.slots == nil {
		if err := cl.learn(cl.any()); err != nil {
			return "", err
		}
	}
	if addr := cl.slots[resp.Slot(args[i])]; addr != "" {
		return addr, nil
	}
	return cl.any(), nil
}

func (cl *cluster) do(args [][]byte, raw []byte, name string) ([]byte, error) {
	switch name {
	case "AUTH", "HELLO", "SELECT", "CLIENT":
		// Every connection to a node needs these, and each node answers alike.
		n, err := cl.node(cl.any())
		if err != nil {
			return nil, err
		}
		reply, err := n.call(raw)
		if err == nil && reply[0] != '-' && (name != "CLIENT" || len(args) > 1 && strings.EqualFold(string(args[1]), "SETNAME")) {
			cl.setup = append(cl.setup, raw)
		}
		return reply, err
	case "MULTI":
		cl.inMulti, cl.multi = true, true
		return []byte("+OK\r\n"), nil // sent once the node is known
	case "EXEC", "DISCARD":
		defer func() { cl.inMulti, cl.multi, cl.tx = false, false, "" }()
		if cl.multi { // nothing was queued
			if name == "EXEC" {
				return []byte("*0\r\n"), nil
			}
			return []byte("+OK\r\n"), nil
		}
	case "UNWATCH":
		if !cl.inMulti {
			defer func() { cl.tx = "" }()
		}
	}
	addr := cl.tx
	if addr == "" {
		var err error
		if addr, err = cl.route(args); err != nil {
			return nil, err
		}
	}
	if name == "WATCH" || cl.inMulti {
		cl.tx = addr // the rest of the transaction must go there too
	}
	if cl.multi {
		n, err := cl.node(addr)
		if err != nil {
			return nil, err
		}
		if reply, err := n.call([]byte("*1\r\n$5\r\nMULTI\r\n")); err != nil || reply[0] == '-' {
			return reply, err
		}
		cl.multi = false
	}
	for range 5 {
		n, err := cl.node(addr)
		if err != nil {
			return nil, err
		}
		reply, err := n.call(raw)
		if err != nil {
			return nil, err
		}
		// Redirections go to nodes the app must not know about.
		moved, ask := bytes.HasPrefix(reply, []byte("-MOVED ")), bytes.HasPrefix(reply, []byte("-ASK "))
		if !moved && !ask {
			return reply, nil
		}
		if cl.inMulti || name == "WATCH" {
			return []byte("-ERR reqtape: a Redis Cluster transaction was redirected; try again\r\n"), nil
		}
		fields := strings.Fields(strings.TrimSpace(string(reply)))
		if len(fields) != 3 {
			return reply, nil
		}
		target := fields[2]
		if host, _, _ := net.SplitHostPort(target); host == "" {
			seedHost, _, _ := net.SplitHostPort(addr)
			target = seedHost + target
		}
		if moved {
			if err := cl.learn(target); err != nil {
				return nil, err
			}
			addr = target
			continue
		}
		t, err := cl.node(target)
		if err != nil {
			return nil, err
		}
		if _, err := t.call([]byte("*1\r\n$6\r\nASKING\r\n")); err != nil {
			return nil, err
		}
		return t.call(raw)
	}
	return nil, errors.New("Redis Cluster: too many redirections")
}
