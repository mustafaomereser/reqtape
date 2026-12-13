package recorder

import (
	"bufio"
	"errors"
	"github.com/mustafaomereser/reqtape/internal/localtls"
	"io"
	"log"
	"net"
	"strconv"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// ServeMongo runs the MongoDB proxy.
func (r *Recorder) ServeMongo(l net.Listener) error {
	l = localtls.Listener(l, r.LocalTLS)
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			if err := r.proxyMongo(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				r.reject("MongoDB connection: " + err.Error())
				log.Printf("MongoDB connection: %v", err)
			}
		}()
	}
}

type mongoStep struct {
	in      moment
	name    string
	command []byte
	size    int
}

type mongoConn struct {
	r *Recorder

	mu      sync.Mutex
	waiting map[int32]mongoStep // by request ID

	writing sync.Mutex // to the client
}

func (r *Recorder) proxyMongo(client net.Conn) error {
	server, err := r.Mongo.dialSecure()
	if err != nil {
		return err
	}
	defer server.Close()
	c := &mongoConn{r: r, waiting: map[int32]mongoStep{}}
	fromClient := make(chan error, 1)
	go func() {
		fromClient <- c.forwardClient(bufio.NewReader(client), server, client)
		server.Close()
	}()
	err = c.forwardServer(bufio.NewReader(server), client)
	client.Close()
	if cerr := <-fromClient; cerr != nil {
		return cerr
	}
	return err
}

func (c *mongoConn) forwardClient(from *bufio.Reader, server, client net.Conn) error {
	for {
		m, err := mongowire.Read(from)
		if err != nil {
			if errors.Is(err, mongowire.ErrProtocol) {
				return err
			}
			return nil // the client left
		}
		s := mongoStep{in: c.r.begin(), name: m.Name(), size: len(m.Raw)}
		if !mongowire.Handshake(s.name) && !mongowire.Login(s.name) {
			if s.command, err = m.Format(); err != nil {
				return err
			}
		}
		if c.r.ReadOnly {
			send, answer, err := mongoReadOnly(m, s.command)
			if err != nil {
				return err
			}
			if send == nil {
				c.r.add(s.in, nil, &tape.Event{
					Op: mongowire.Op, SQL: string(s.command), Query: s.command, Response: [][]byte{answer}, Assumed: true,
				}, s.size)
				if !m.Silent {
					c.writing.Lock()
					err = mongowire.Write(client, m.Answer(m.ID, answer))
					c.writing.Unlock()
				}
				if err != nil {
					return nil
				}
				continue
			}
			m = send
		}
		if !m.Silent {
			c.mu.Lock()
			c.waiting[m.ID] = s
			c.mu.Unlock()
		}
		if _, err := server.Write(m.Raw); err != nil {
			return nil // forwardServer reports why the server is gone
		}
	}
}

func (c *mongoConn) forwardServer(from *bufio.Reader, client net.Conn) error {
	for {
		m, err := mongowire.Read(from)
		if err != nil {
			return err
		}
		c.mu.Lock()
		s, ok := c.waiting[m.To]
		delete(c.waiting, m.To)
		c.mu.Unlock()
		if !ok {
			return errors.New("unexpected answer")
		}
		switch {
		case mongowire.Handshake(s.name):
			if m.Doc, err = mongowire.Single(m.Doc); err != nil {
				return err
			}
			c.r.mu.Lock()
			c.r.mongo = mongoSettings(m.Doc)
			c.r.mu.Unlock()
			c.writing.Lock()
			err = mongowire.Write(client, m)
			c.writing.Unlock()
			if err != nil {
				return nil
			}
			continue
		case !mongowire.Login(s.name):
			// Recorded before the client sees it; otherwise the request could finish
			// first and lose its last command.
			c.r.add(s.in, nil, &tape.Event{
				Op: mongowire.Op, SQL: string(s.command), Query: s.command, Response: [][]byte{m.Doc},
			}, s.size+len(m.Doc))
		}
		c.writing.Lock()
		_, err = client.Write(m.Raw)
		c.writing.Unlock()
		if err != nil {
			return nil // the client left
		}
	}
}

// mongoSettings keeps what decides how drivers talk to the server.
func mongoSettings(hello []byte) map[string]string {
	out := map[string]string{}
	list, _ := mongowire.Elements(hello)
	for _, e := range list {
		switch e.Name {
		case "msg":
			out[e.Name] = e.Text()
		case "minWireVersion", "maxWireVersion", "logicalSessionTimeoutMinutes":
			out[e.Name] = strconv.FormatInt(e.Number(), 10)
		}
	}
	return out
}
