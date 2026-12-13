package recorder

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// ServeRedis runs the Redis proxy.
func (r *Recorder) ServeRedis(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			if err := r.proxyRedis(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				r.reject("Redis connection: " + err.Error())
				log.Printf("Redis connection: %v", err)
			}
		}()
	}
}

type redisStep struct {
	in      moment
	name    string
	command []byte
	size    int
}

type redisConn struct {
	r *Recorder

	mu         sync.Mutex
	queue      []redisStep
	subscribed bool // the server sends messages on its own from now on
}

func (r *Recorder) proxyRedis(client net.Conn) error {
	server, err := r.Redis.dialSecure()
	if err != nil {
		return err
	}
	defer server.Close()
	if r.ReadOnly {
		return r.redisReadOnly(client, server)
	}
	c := &redisConn{r: r}
	fromClient := make(chan error, 1)
	go func() {
		fromClient <- c.forwardClient(bufio.NewReader(client), server)
		server.Close()
	}()
	err = c.forwardServer(bufio.NewReader(server), client)
	client.Close()
	if cerr := <-fromClient; cerr != nil {
		return cerr
	}
	return err
}

func (c *redisConn) forwardClient(from *bufio.Reader, server net.Conn) error {
	w := bufio.NewWriter(server)
	for {
		args, raw, err := resp.ReadCommand(from)
		if err != nil {
			if from.Buffered() > 0 {
				return err
			}
			return nil // the client left
		}
		if len(args) > 0 {
			if err := c.sent(args, len(raw)); err != nil {
				return err
			}
		}
		if _, err := w.Write(raw); err != nil {
			return nil // forwardServer reports why the server is gone
		}
		if from.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return nil
			}
		}
	}
}

func (c *redisConn) sent(args [][]byte, size int) error {
	name, in := resp.Name(args), c.r.begin()
	c.mu.Lock()
	defer c.mu.Unlock()
	if name == "CLIENT" && len(args) > 1 && bytes.EqualFold(args[1], []byte("REPLY")) {
		return errors.New("CLIENT REPLY is not supported")
	}
	if c.subscribed || resp.Subscribes(name) {
		c.subscribed = true
		if in.capture != nil {
			c.r.reject(fmt.Sprintf("Redis subscriptions are not recorded (%s)", name))
		}
		return nil
	}
	c.queue = append(c.queue, redisStep{in: in, name: name, command: resp.Format(args), size: size})
	return nil
}

func (c *redisConn) forwardServer(from *bufio.Reader, client net.Conn) error {
	w := bufio.NewWriter(client)
	for {
		reply, err := resp.ReadReply(from)
		if err != nil {
			w.Flush()
			return err
		}
		// Recorded before the client sees it; otherwise the request could finish
		// first and lose its last command.
		if err := c.received(reply); err != nil {
			return err
		}
		if _, err := w.Write(reply); err != nil {
			return nil // the client left
		}
		if from.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return nil
			}
		}
	}
}

func (c *redisConn) received(reply []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reply[0] == '>' { // a message of protocol version 3 that answers nothing
		return nil
	}
	if len(c.queue) == 0 {
		if c.subscribed {
			return nil
		}
		return errors.New("unexpected reply")
	}
	s := c.queue[0]
	c.queue = c.queue[1:]
	c.r.add(s.in, nil, &tape.Event{Op: resp.Op, SQL: string(s.command), Query: s.command, Response: [][]byte{reply}}, s.size+len(reply))
	return nil
}
