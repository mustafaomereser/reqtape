package recorder

import (
	"bytes"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

const setupExchanges = 3

// ServeTCP forwards and records connections to a service with a request and
// response protocol that reqtape does not need to understand.
func (r *Recorder) ServeTCP(l net.Listener, service, upstream string) error {
	for {
		client, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer client.Close()
			server, err := net.DialTimeout("tcp", upstream, 10*time.Second)
			if err != nil {
				r.reject(service + " unreachable")
				log.Printf("%s: %v", service, err)
				return
			}
			defer server.Close()
			c := &conversation{r: r, service: service}
			var wg sync.WaitGroup
			wg.Go(func() { pipe(server, client, c.sent) })
			wg.Go(func() { pipe(client, server, c.received) })
			wg.Wait()
			c.finish()
		}()
	}
}

// pipe copies src to dst. Data is recorded before it is passed on, because the
// app may finish its request as soon as it has an answer.
func pipe(dst, src net.Conn, record func([]byte)) {
	buf := make([]byte, 64<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			record(buf[:n])
			if _, err := dst.Write(buf[:n]); err != nil {
				break
			}
		}
		if err != nil {
			if err != io.EOF {
				src.Close()
			}
			break
		}
	}
	dst.Close()
}

// conversation splits the traffic of one connection into exchanges: a new one
// starts when the app sends something after the service has answered.
type conversation struct {
	r       *Recorder
	service string
	current *tape.Exchange
	in      *capture
	count   int  // exchanges so far
	partial bool // current went on after its request was over
}

func (c *conversation) sent(b []byte) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.current == nil || len(c.current.Response) > 0 {
		c.begin()
	}
	c.append(&c.current.Request, b)
}

func (c *conversation) received(b []byte) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.current == nil {
		c.begin()
	}
	c.append(&c.current.Response, b)
}

func (c *conversation) begin() {
	c.keep()
	c.current, c.in = &tape.Exchange{Service: c.service}, c.r.current
	c.count, c.partial = c.count+1, false
	if c.in != nil && c.in.rejected == "" {
		c.in.tape.Exchanges = append(c.in.tape.Exchanges, c.current)
	}
}

func (c *conversation) append(to *[]byte, b []byte) {
	if c.in == nil {
		if len(*to) <= maxBackgroundSize {
			*to = append(*to, b...)
		}
		return
	}
	// Once the request is over its tape is being written and must not change.
	if c.in == c.r.current && c.in.rejected == "" {
		*to = append(*to, b...)
		c.in.grow(len(b))
	} else {
		c.partial = true
	}
}

// keep remembers a completed exchange that happened outside any request. The first
// ones of a connection are kept in any case: they set the connection up, and a
// later request that uses it has to do that again during its replay.
func (c *conversation) keep() {
	e := c.current
	if e == nil || c.partial || c.in != nil && c.count > setupExchanges || len(e.Response) == 0 || len(e.Request) > maxBackgroundSize || len(e.Response) > maxBackgroundSize {
		return
	}
	c.r.outsideExchanges = remember(c.r.outsideExchanges, e, func(o *tape.Exchange) bool {
		return o.Service == e.Service && bytes.Equal(o.Request, e.Request)
	})
}

func (c *conversation) finish() {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	c.keep()
}
