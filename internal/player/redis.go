package player

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"fmt"
	"net"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// ServeRedis is a Redis server that answers from the recording.
func (p *Player) ServeRedis(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			c := &redisConn{p: p, self: conn.LocalAddr().String(), answered: map[string]int{}}
			c.serve(conn)
		}()
	}
}

type redisConn struct {
	p    *Player
	self string // the address the client reached, for Redis Cluster
	// answered counts unsubscriptions that recorded replies already confirmed.
	answered map[string]int
	multi    bool     // between MULTI and EXEC
	assumed  []string // replies to unrecorded writes since MULTI
	known    bool     // a recorded command was queued since MULTI
}

func (c *redisConn) serve(conn net.Conn) error {
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	for {
		if r.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return err
			}
		}
		args, _, err := resp.ReadCommand(r)
		if err != nil {
			return err
		}
		if len(args) == 0 {
			continue
		}
		w.Write(c.answer(args))
		if resp.Name(args) == "QUIT" {
			return w.Flush()
		}
	}
}

func (c *redisConn) answer(args [][]byte) []byte {
	name := resp.Name(args)
	cmd := wire.Command{Op: resp.Op, Query: resp.Format(args)}
	switch name {
	case "QUIT", "AUTH": // any password will do
		return []byte("+OK\r\n")
	case "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE", "SUNSUBSCRIBE":
		if strings.Contains(name, "UNSUB") && c.answered[name] > 0 {
			c.answered[name]-- // the recorded replies already confirmed it
			return nil
		}
		if e := c.p.matcher.Find(cmd); e != nil && !strings.Contains(name, "UNSUB") {
			// Every reply that came after this in the recording: confirmations,
			// and the messages that were published.
			for _, reply := range e.Response {
				if kind := resp.Confirms(reply); strings.Contains(kind, "UNSUB") {
					c.answered[kind]++
				}
			}
			return bytes.Join(e.Response, nil)
		}
		var out []byte // confirmed, but nothing will ever be published
		kind := strings.ToLower(name)
		for i, channel := range args[1:] {
			out = fmt.Appendf(out, "*3\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n:%d\r\n", len(kind), kind, len(channel), channel, i+1)
		}
		return out
	}
	if name == "CLUSTER" || name == "ASKING" {
		// Recorded only when the server was not a cluster; otherwise reqtape
		// presents itself as one, as while recording.
		if e := c.p.matcher.Find(cmd); e != nil {
			return e.Response[0]
		}
		return resp.ClusterReply(args, c.self)
	}
	if resp.Setup(name) {
		if e := c.p.matcher.Find(cmd); e != nil {
			return e.Response[0]
		}
		switch name {
		case "PING":
			return []byte("+PONG\r\n")
		case "SELECT", "CLIENT", "READONLY", "READWRITE", "RESET":
			return []byte("+OK\r\n")
		case "INFO":
			return []byte("$0\r\n\r\n")
		case "COMMAND", "CONFIG":
			return []byte("*0\r\n")
		case "SCRIPT":
			if len(args) == 3 { // LOAD answers with the hash
				return fmt.Appendf(nil, "$40\r\n%x\r\n", sha1.Sum(args[2]))
			}
		case "HELLO": // clients then use protocol version 2
			return []byte("-ERR unknown command 'HELLO'\r\n")
		}
	}
	e, kind := c.p.lookup(cmd)
	switch name {
	case "MULTI":
		c.multi, c.assumed, c.known = true, nil, false
	case "EXEC", "DISCARD":
		c.multi = false
	}
	switch {
	case e != nil:
		c.known = c.known || c.multi && name != "MULTI"
		return e.Response[0]
	case kind == tape.Missing:
		return fmt.Appendf(nil, "-ERR reqtape: command was not recorded: %.200s\r\n", cmd.Query)
	case kind == tape.Assumed:
		reply := resp.Assumed(name)
		if c.multi {
			c.assumed = append(c.assumed, string(reply))
			return []byte("+QUEUED\r\n")
		}
		return reply
	case name == "EXEC" && !c.known:
		out := fmt.Appendf(nil, "*%d\r\n", len(c.assumed))
		for _, reply := range c.assumed {
			out = append(out, reply...)
		}
		return out
	case name == "EXEC":
		return []byte("-ERR reqtape: the transaction is not the recorded one\r\n")
	}
	return []byte("+OK\r\n")
}
