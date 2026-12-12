// Package recorder captures requests using proxies in front of the app, the database and the network.
package recorder

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"time"

	"replay/internal/pgwire"
	"replay/internal/tape"
	"replay/internal/wire"
)

const (
	maxRequestBody    = 10 << 20
	maxResponseBody   = 1 << 20
	maxEventBytes     = 64 << 20
	maxBackground     = 200     // entries kept from outside any request
	maxBackgroundSize = 1 << 20 // size limit of each
)

type Recorder struct {
	Dir      string
	DB       string   // address of the real database
	Postgres string   // address of the real PostgreSQL server, if there is one
	KeepAll  bool     // keep every request, not only 5xx
	Services []string // names passed to ServeTCP
	// Mask turns a recording into what may be written to disk; nil keeps it as it is.
	Mask func(*tape.Tape) (*tape.Tape, error)

	// Requests are handled one at a time: for now that is how traffic is
	// attributed to the right request.
	serial sync.Mutex

	mu               sync.Mutex
	current          *capture
	version          string
	settings         map[string]string // reported by PostgreSQL
	outside          []*tape.Event
	prepared         []*tape.Event // statements prepared during earlier requests
	outsideCalls     []*tape.Call
	outsideExchanges []*tape.Exchange
}

type capture struct {
	tape     *tape.Tape
	prepared map[string]bool // statements whose prepare is already on the tape
	size     int
	rejected string // when set the tape is incomplete and will not be saved
}

func (c *capture) grow(n int) {
	if c.size += n; c.size > maxEventBytes && c.rejected == "" {
		c.rejected = "recorded traffic too large"
		c.tape.Events, c.tape.Calls, c.tape.Exchanges = nil, nil, nil
	}
}

// Handler forwards requests to app and records them.
func (r *Recorder) Handler(app *url.URL) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.serial.Lock()
		defer r.serial.Unlock()

		c := &capture{prepared: map[string]bool{}, tape: &tape.Tape{
			Version: tape.Version, ID: tape.NewID(), Time: time.Now(),
			Request: tape.Request{Method: req.Method, URI: req.URL.RequestURI(), Host: req.Host, Header: req.Header.Clone()},
		}}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1))
		if err != nil {
			http.Error(w, "replay: cannot read request body", http.StatusBadRequest)
			return
		}
		if len(body) > maxRequestBody {
			c.rejected = "request body too large"
			req.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
		} else {
			c.tape.Request.Body = body
			req.Body = io.NopCloser(bytes.NewReader(body))
		}

		response := &bodyHead{}
		proxy := &httputil.ReverseProxy{
			FlushInterval: -1,
			Rewrite: func(p *httputil.ProxyRequest) {
				p.SetURL(app)
				p.Out.Host = p.In.Host
				p.SetXForwarded()
			},
			ModifyResponse: func(res *http.Response) error {
				c.tape.Response.Status = res.StatusCode
				c.tape.Response.Type = res.Header.Get("Content-Type")
				c.tape.Response.Encoding = res.Header.Get("Content-Encoding")
				res.Body = struct {
					io.Reader
					io.Closer
				}{io.TeeReader(res.Body, response), res.Body}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				r.reject("app unreachable")
				log.Printf("app: %v", err)
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		r.mu.Lock()
		r.current = c
		r.mu.Unlock()
		defer func() { r.finish(response) }() // ReverseProxy panics when the client disconnects
		proxy.ServeHTTP(w, req)
	})
}

func (r *Recorder) finish(body *bodyHead) {
	r.mu.Lock()
	c := r.current
	r.current = nil
	version, settings := r.version, r.settings
	outside, outsideCalls := slices.Concat(r.outside, r.prepared), slices.Clone(r.outsideCalls)
	outsideExchanges := slices.Clone(r.outsideExchanges)
	r.mu.Unlock()

	t := c.tape
	t.Background, t.BackgroundCalls, t.BackgroundExchanges = outside, outsideCalls, outsideExchanges
	t.Services = r.Services
	t.DurationMS = time.Since(t.Time).Milliseconds()
	t.ServerVersion = version
	t.Postgres, t.PostgresSettings = r.Postgres != "", settings
	t.Response.Body, t.Response.Truncated = body.head, body.truncated
	if !r.KeepAll && t.Response.Status < 500 {
		return
	}
	if c.rejected != "" {
		log.Printf("not recorded: %s %s (%s)", t.Request.Method, t.Request.URI, c.rejected)
		return
	}
	if r.Mask != nil {
		masked, err := r.Mask(t)
		if err != nil {
			log.Printf("not recorded: %s %s (masking: %v)", t.Request.Method, t.Request.URI, err)
			return
		}
		t = masked
	}
	if err := tape.Save(r.Dir, t); err != nil {
		log.Printf("cannot save recording: %v", err)
		return
	}
	log.Printf("recorded: %s  %d  %s %s  (%d database events, %d outbound calls, %d other exchanges)", t.ID, t.Response.Status, t.Request.Method, t.Request.URI, len(t.Events), len(t.Calls), len(t.Exchanges))
}

func (r *Recorder) reject(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil {
		r.current.rejected = why
	}
}

// begin returns the active request when a command starts, so that a late
// response is never attributed to the next request.
func (r *Recorder) begin() *capture {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func isPrepare(e *tape.Event) bool { return e.Op == wire.ComStmtPrepare || e.Op == pgwire.Describe }

// add records e. earlier is the event that prepared its statement, if any.
func (r *Recorder) add(c *capture, earlier, e *tape.Event, size int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c != nil && isPrepare(e) && size <= maxBackgroundSize && !bytes.ContainsRune(e.Query, '\'') {
		// The app may use what it learned here in any later request, even without
		// running the statement. Values in the SQL would belong to this request.
		r.prepared = remember(r.prepared, e, func(o *tape.Event) bool {
			return o.Op == e.Op && bytes.Equal(o.Query, e.Query) && bytes.Equal(o.Args, e.Args)
		})
	}
	if c == nil {
		if size <= maxBackgroundSize {
			r.outside = remember(r.outside, e, func(o *tape.Event) bool {
				return o.Op == e.Op && bytes.Equal(o.Query, e.Query) && bytes.Equal(o.Args, e.Args) && bytes.Equal(o.Long, e.Long)
			})
		}
		return
	}
	if c != r.current || c.rejected != "" {
		return
	}
	key := func(e *tape.Event) string { return string(e.Op) + string(e.Query) }
	if isPrepare(e) {
		c.prepared[key(e)] = true
	} else if earlier != nil && !c.prepared[key(earlier)] {
		// A pooled connection prepared this earlier; the replayed app will prepare it again.
		c.prepared[key(earlier)] = true
		c.tape.Events = append(c.tape.Events, earlier)
	}
	if c.grow(size); c.rejected != "" {
		return
	}
	c.tape.Events = append(c.tape.Events, e)
}

// remember appends v, replacing an equal older entry and dropping the oldest when full.
func remember[T any](list []*T, v *T, same func(*T) bool) []*T {
	if i := slices.IndexFunc(list, same); i >= 0 {
		list[i] = v
		return list
	}
	if len(list) == maxBackground {
		list = slices.Delete(list, 0, 1)
	}
	return append(list, v)
}

// bodyHead keeps the beginning of a response body.
type bodyHead struct {
	head      []byte
	truncated bool
}

func (b *bodyHead) Write(p []byte) (int, error) {
	n := min(len(p), maxResponseBody-len(b.head))
	b.head = append(b.head, p[:n]...)
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

// ServeDB runs the MySQL proxy.
func (r *Recorder) ServeDB(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			if err := r.proxyDB(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				r.reject("database connection: " + err.Error())
				log.Printf("database connection: %v", err)
			}
		}()
	}
}

func (r *Recorder) proxyDB(client net.Conn) error {
	server, err := net.DialTimeout("tcp", r.DB, 10*time.Second)
	if err != nil {
		return err
	}
	defer server.Close()
	cr, sr := bufio.NewReader(client), bufio.NewReader(server)
	cw := bufio.NewWriter(client)

	if ok, err := r.relayAuth(cr, sr, client, server); err != nil || !ok {
		return err
	}

	session := wire.NewSession()
	for {
		p, err := wire.ReadPacket(cr)
		if err != nil {
			return nil // clients may disconnect without QUIT
		}
		if len(p.Payload) == 0 {
			return errors.New("empty command")
		}
		active := r.begin()
		cmd := session.Decode(p.Payload)
		if _, err := wire.WritePacket(server, 0, p.Payload); err != nil {
			return err
		}
		if cmd.Op == wire.ComQuit {
			return nil
		}
		if !wire.HasResponse(cmd.Op) {
			continue
		}

		e := &tape.Event{Op: cmd.Op, SQL: string(cmd.Query), Query: cmd.Query, Args: cmd.Args, Params: cmd.Params, Long: cmd.Long}
		size, seq := len(p.Payload), byte(1)
		// Each packet is held back until the next one arrives. The last one is sent
		// after the event was recorded; otherwise the request could finish first and
		// lose its last query.
		var held []byte
		release := func() (err error) {
			if held != nil {
				seq, err = wire.WritePacket(cw, seq, held)
				held = nil
			}
			return err
		}
		err = wire.ReadResponse(sr, cmd.Op, func(q wire.Packet) error {
			if size += len(q.Payload); size <= maxEventBytes {
				e.Response = append(e.Response, q.Payload)
			}
			if err := release(); err != nil {
				return err
			}
			held = q.Payload
			if sr.Buffered() == 0 {
				return cw.Flush()
			}
			return nil
		})
		if err == nil {
			if cmd.Op == wire.ComStmtPrepare {
				session.Prepared(cmd.Query, e.Response)
			}
			var earlier *tape.Event
			if st := cmd.Stmt; st != nil {
				earlier = &tape.Event{Op: wire.ComStmtPrepare, SQL: string(st.Query), Query: st.Query, Response: st.Response}
			}
			r.add(active, earlier, e, size)
		}
		if rerr := release(); err == nil {
			err = rerr
		}
		if ferr := cw.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return err
		}
	}
}

// relayAuth passes authentication through. None of it is recorded.
func (r *Recorder) relayAuth(cr, sr *bufio.Reader, client, server net.Conn) (bool, error) {
	forward := func(from *bufio.Reader, to net.Conn) ([]byte, error) {
		p, err := wire.ReadPacket(from)
		if err != nil {
			return nil, err
		}
		if len(p.Payload) == 0 {
			p.Payload = []byte{}
		}
		_, err = wire.WritePacket(to, p.Seq, p.Payload)
		return p.Payload, err
	}

	g, err := wire.ReadPacket(sr)
	if err != nil {
		return false, err
	}
	if len(g.Payload) > 0 && g.Payload[0] == 0xff {
		_, err = wire.WritePacket(client, g.Seq, g.Payload)
		return false, err
	}
	version, err := wire.RestrictGreeting(g.Payload)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	r.version = version
	r.mu.Unlock()
	if _, err := wire.WritePacket(client, g.Seq, g.Payload); err != nil {
		return false, err
	}

	hello, err := wire.ReadPacket(cr)
	if err != nil {
		return false, err
	}
	if err := wire.RestrictClient(hello.Payload); err != nil {
		return false, err
	}
	if _, err := wire.WritePacket(server, hello.Seq, hello.Payload); err != nil {
		return false, err
	}
	for {
		b, err := forward(sr, client)
		if err != nil {
			return false, err
		}
		if len(b) == 0 {
			return false, errors.New("empty authentication packet")
		}
		switch {
		case b[0] == 0x00:
			return true, nil
		case b[0] == 0xff:
			return false, nil
		case b[0] == 0x01 && len(b) == 2 && b[1] == 3: // caching_sha2 fast authentication succeeded
			continue
		}
		if _, err := forward(cr, server); err != nil {
			return false, err
		}
	}
}
