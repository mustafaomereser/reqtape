// Package recorder captures requests using proxies in front of the app, the database and the network.
package recorder

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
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
	DB       Server // the real MySQL server
	Postgres Server // the others are optional
	Redis    Server
	Mongo    Server
	KeepAll  bool     // keep every request, not only 5xx
	Services []string // names passed to ServeTCP
	// ReadOnly keeps the app from changing anything in the databases or elsewhere.
	ReadOnly bool
	// Limits may be shared by several recorders; nil keeps everything.
	Limits *Limits
	// Saved, if set, is called with each recording that was written to disk.
	Saved func(*tape.Tape)
	// Mask turns a recording into what may be written to disk; nil keeps it as it is.
	Mask func(*tape.Tape) (*tape.Tape, error)
	// FailOn are texts that make a response a failure whatever its status.
	FailOn []string
	// LocalTLS, if set, lets the app use TLS to reach the proxies.
	LocalTLS *tls.Config

	// Requests are handled one at a time: for now that is how traffic is
	// attributed to the right request.
	serial sync.Mutex

	mu               sync.Mutex
	current          *capture
	version          string
	settings         map[string]string // reported by PostgreSQL
	mongo            map[string]string // reported by MongoDB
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
	passThrough := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(app)
		p.Out.Host = p.In.Host
		p.SetXForwarded()
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isUpgrade(req) {
			passThrough.ServeHTTP(w, req) // WebSockets are not recorded
			return
		}
		r.serial.Lock()
		defer r.serial.Unlock()

		c := &capture{prepared: map[string]bool{}, tape: &tape.Tape{
			Version: tape.Version, ID: tape.NewID(), Time: time.Now(),
			Request: tape.Request{Method: req.Method, URI: req.URL.RequestURI(), Host: req.Host, Header: req.Header.Clone()},
		}}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1))
		if err != nil {
			http.Error(w, "reqtape: cannot read request body", http.StatusBadRequest)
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
				// What a web server in front of reqtape says must reach the app.
				p.Out.Header["X-Forwarded-For"] = p.In.Header["X-Forwarded-For"]
				p.SetXForwarded()
				for _, name := range []string{"Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					if v := p.In.Header[name]; v != nil {
						p.Out.Header[name] = v
					}
				}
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
	version, settings, mongo := r.version, r.settings, r.mongo
	outside, outsideCalls := slices.Concat(r.outside, r.prepared), slices.Clone(r.outsideCalls)
	outsideExchanges := slices.Clone(r.outsideExchanges)
	r.mu.Unlock()

	t := c.tape
	t.Background, t.BackgroundCalls, t.BackgroundExchanges = outside, outsideCalls, outsideExchanges
	t.Services = r.Services
	t.DurationMS = time.Since(t.Time).Milliseconds()
	t.ServerVersion = version
	t.Databases, t.PostgresSettings, t.MongoSettings = r.databases(), settings, mongo
	t.Response.Body, t.Response.Truncated = body.head, body.truncated
	for _, text := range r.FailOn {
		if !t.Failed(t.Response.Status) && bytes.Contains(body.head, []byte(text)) {
			t.FailText = text
			break
		}
	}
	if !r.KeepAll && !t.FailedAt(t.Response.Status, t.Response.Body) {
		return
	}
	if c.rejected != "" {
		log.Printf("not recorded: %s %s (%s)", t.Request.Method, t.Request.URI, c.rejected)
		return
	}
	if !r.KeepAll && !r.Limits.allow(t) {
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
	log.Printf("recorded: %s  %d  %s %s  (%s, %s, %s)", t.ID, t.Response.Status, t.Request.Method, t.Request.URI,
		count(len(t.Events), "database event"), count(len(t.Calls), "outbound call"), count(len(t.Exchanges), "other exchange"))
	r.Limits.trim(r.Dir)
	if r.Saved != nil {
		r.Saved(t)
	}
}

func (r *Recorder) reject(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil {
		r.current.rejected = why
	}
}

// moment is when a command started.
type moment struct {
	*capture // nil outside any request
	at       time.Time
}

// begin returns the active request when a command starts, so that a late
// response is never attributed to the next request.
func (r *Recorder) begin() moment {
	r.mu.Lock()
	defer r.mu.Unlock()
	return moment{r.current, time.Now()}
}

// isPrepare reports commands that a connection needs once, however long it is used.
func isPrepare(e *tape.Event) bool {
	return e.Op == wire.ComStmtPrepare || e.Op == pgwire.Describe || e.Op == resp.Op && resp.Setup(tape.Keyword(e.Query))
}

var serverQuestion = regexp.MustCompile(`(?i)^\s*(?:SHOW\s+(?:SESSION\s+|GLOBAL\s+)?(?:VARIABLES|STATUS|COLLATION)\b|SHOW\s+\w+\s*;?\s*$|SELECT\s+(?:@@|VERSION\(\)))|\bpg_type\b|\bpg_catalog\b`)

// asksAboutServer reports queries that drivers send once per connection, which may
// be opened during any request, to find out about settings and types.
func asksAboutServer(e *tape.Event) bool {
	switch e.Op {
	case wire.ComQuery, pgwire.Query, pgwire.Describe, pgwire.Execute:
		return serverQuestion.Match(e.Query)
	}
	return false
}

// add records e. earlier is the event that prepared its statement, if any.
func (r *Recorder) add(m moment, earlier, e *tape.Event, size int) {
	c := m.capture
	if c != nil {
		e.Timing = c.tape.Since(m.at)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c != nil && size <= maxBackgroundSize && (isPrepare(e) && !bytes.ContainsRune(e.Query, '\'') || asksAboutServer(e)) {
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
	mu        sync.Mutex // a command writes from two pipes
	head      []byte
	truncated bool
}

func (b *bodyHead) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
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
	conn, err := r.DB.dial()
	if err != nil {
		return err
	}
	defer conn.Close()
	user, login := &mysqlSide{conn: client, r: bufio.NewReader(client)}, &mysqlSide{conn: conn, r: bufio.NewReader(conn)}
	if ok, err := r.relayAuth(user, login); err != nil || !ok {
		return err
	}
	cr, sr, server := user.r, login.r, login.conn
	client = user.conn // TLS may have started
	cw := bufio.NewWriter(client)
	if r.ReadOnly {
		if err := mysqlReadOnly(server, sr); err != nil {
			return err
		}
	}

	status := wire.StatusAutocommit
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
		if r.ReadOnly {
			if answer, assumed := mysqlLocal(cmd, status); answer != nil {
				r.add(active, nil, &tape.Event{
					Op: cmd.Op, SQL: string(cmd.Query), Query: cmd.Query, Args: cmd.Args, Params: cmd.Params, Long: cmd.Long,
					Response: [][]byte{answer}, Assumed: assumed,
				}, len(p.Payload))
				if _, err := wire.WritePacket(client, 1, answer); err != nil {
					return nil
				}
				continue
			}
			if cmd.Op == wire.ComQuery || cmd.Op == wire.ComStmtPrepare {
				p.Payload = readWrite.ReplaceAll(p.Payload, []byte("READ ONLY"))
			}
			if cmd.Op == wire.ComStmtPrepare && tape.CanAssume(wire.Command{Op: wire.ComQuery, Query: cmd.Query}) {
				p.Payload = append([]byte{wire.ComStmtPrepare}, harmlessSQL(tape.Params(cmd.Query))...)
			}
		}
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
		emit := func(q wire.Packet) error {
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
		}
		for {
			err = wire.ReadResponse(sr, cmd.Op, emit)
			if !errors.Is(err, wire.ErrLocalFile) {
				break
			}
			// The file goes to the server but not into the recording.
			if err = release(); err == nil {
				err = cw.Flush()
			}
			var last byte
			if err == nil {
				last, err = wire.RelayFile(cr, server)
			}
			if err != nil {
				break
			}
			seq = last + 1
		}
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
		status = wire.Status(e.Response, status)
		if r.ReadOnly && cmd.Op == wire.ComResetConn {
			if err := mysqlReadOnly(server, sr); err != nil {
				return err
			}
		}
	}
}

func isUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" && strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// count writes n with the noun, in the plural unless n is 1.
func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return strconv.Itoa(n) + " " + noun
}
