// Package player replays a recording without contacting the real database or services.
package player

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"github.com/mustafaomereser/reqtape/internal/localtls"
	"io"
	"log"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

type Verdict int

const (
	Same       Verdict = iota // recorded healthy, same response
	Fixed                     // recorded 5xx, no longer
	StillFails                // 5xx then and now
	Different                 // the response changed
	Incomplete                // unrecorded data was requested; the outcome proves nothing
)

type Result struct {
	Verdict  Verdict
	Status   int
	Body     []byte
	SameBody bool
	Missing  []string // reads and calls that were not recorded
	Assumed  []string // unrecorded writes, assumed to succeed
	Loose    []string // matched although values differ
	Outside  []string // answered from background traffic
	Unused   []string // recorded but not used this time
	// Unreached are recorded databases that the app did not connect to: it may
	// have used a real one instead.
	Unreached []string
}

type Player struct {
	tape    *tape.Tape
	matcher *tape.Matcher
	calls   *tape.CallMatcher
	streams []*tape.ExchangeMatcher
	mu      sync.Mutex
	active  bool // the request was sent; earlier traffic belongs to app startup
	reached map[string]bool
	res     Result

	// LocalTLS, if set, lets the app use TLS to reach the databases.
	LocalTLS *tls.Config
}

func New(t *tape.Tape) *Player {
	return &Player{
		tape:    t,
		matcher: tape.NewMatcher(t.Events, t.Background),
		calls:   tape.NewCallMatcher(t.Calls, t.BackgroundCalls),
	}
}

// Run sends the recorded request to app and judges the outcome.
func (p *Player) Run(ctx context.Context, app string) (*Result, error) {
	in := p.tape.Request
	req, err := http.NewRequestWithContext(ctx, in.Method, "http://"+app+in.URI, bytes.NewReader(in.Body))
	if err != nil {
		return nil, err
	}
	req.Header = in.Header.Clone()
	outbound.StripHopHeaders(req.Header)
	req.Host = in.Host
	p.mu.Lock()
	p.active = true
	p.mu.Unlock()
	tr := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return p.judge(resp.StatusCode, body, sameBody(p.tape.Response, body, resp.Header.Get("Content-Encoding"))), nil
}

// RunCommand runs a recorded command line with run, which returns its exit code
// and output, and judges the outcome.
func (p *Player) RunCommand(run func() (int, []byte, error)) (*Result, error) {
	p.mu.Lock()
	p.active = true
	p.mu.Unlock()
	code, output, err := run()
	if err != nil {
		return nil, err
	}
	return p.judge(code, output, sameBody(tape.Response{Body: p.tape.Response.Body, Truncated: p.tape.Response.Truncated}, output, "")), nil
}

func (p *Player) judge(status int, body []byte, same bool) *Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.res
	r.Status, r.Body, r.SameBody = status, body, same
	for _, e := range p.matcher.Remaining() {
		r.Unused = append(r.Unused, e.SQL)
	}
	for _, c := range p.calls.Remaining() {
		r.Unused = append(r.Unused, c.String())
	}
	for _, m := range p.streams {
		for _, e := range m.Remaining() {
			r.Unused = append(r.Unused, describe(e.Service, e.Request))
		}
	}
	for _, name := range p.usedDatabases() {
		if !p.reached[name] {
			r.Unreached = append(r.Unreached, name)
		}
	}
	was, now := p.tape.Response.Status, r.Status
	switch {
	case len(r.Missing) > 0:
		r.Verdict = Incomplete
	case p.tape.FailedAt(was, p.tape.Response.Body) && p.tape.FailedAt(now, body):
		r.Verdict = StillFails
	case p.tape.FailedAt(was, p.tape.Response.Body):
		r.Verdict = Fixed
	case was == now && r.SameBody:
		r.Verdict = Same
	default:
		r.Verdict = Different
	}
	return &r
}

// sameBody compares a new response body with the recorded one. Masking stores
// bodies uncompressed and may change how JSON strings are escaped.
func sameBody(was tape.Response, now []byte, encoding string) bool {
	if encoding == "gzip" && was.Encoding == "" {
		if z, err := gzip.NewReader(bytes.NewReader(now)); err == nil {
			if plain, err := io.ReadAll(z); err == nil {
				now = plain
			}
		}
	}
	if was.Truncated {
		return bytes.HasPrefix(now, was.Body)
	}
	if bytes.Equal(now, was.Body) {
		return true
	}
	var a, b any
	return json.Unmarshal(was.Body, &a) == nil && json.Unmarshal(now, &b) == nil && reflect.DeepEqual(a, b)
}

// Serve answers for one of the recorded databases.
func (p *Player) Serve(database string, l net.Listener) error {
	l = &countingListener{Listener: l, accepted: func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.reached == nil {
			p.reached = map[string]bool{}
		}
		p.reached[database] = true
	}}
	switch database {
	case "mysql":
		return p.ServeDB(l)
	case "postgres":
		return p.ServePostgres(localtls.Listener(l, p.LocalTLS))
	case "redis":
		return p.ServeRedis(localtls.Listener(l, p.LocalTLS))
	case "mongo":
		return p.ServeMongo(localtls.Listener(l, p.LocalTLS))
	}
	return fmt.Errorf("unknown database %q", database)
}

// ServeDB is a MySQL server that answers from the recording.
func (p *Player) ServeDB(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			p.serve(conn)
		}()
	}
}

func (p *Player) serve(conn net.Conn) error {
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	version := p.tape.ServerVersion
	if version == "" {
		version = "8.0.0-reqtape"
	}
	greeting := wire.Greeting(version)
	if p.LocalTLS != nil {
		greeting = wire.OfferTLS(greeting)
	}
	if _, err := wire.WritePacket(conn, 0, greeting); err != nil {
		return err
	}
	hello, err := wire.ReadPacket(r)
	if err != nil {
		return err
	}
	if p.LocalTLS != nil && wire.AsksTLS(hello.Payload) {
		secured, err := localtls.Server(conn, r, p.LocalTLS)
		if err != nil {
			return err
		}
		conn, r, w = secured, bufio.NewReader(secured), bufio.NewWriter(secured)
		if hello, err = wire.ReadPacket(r); err != nil {
			return err
		}
	}
	if err := wire.RestrictClient(hello.Payload); err != nil {
		wire.WritePacket(conn, hello.Seq+1, wire.Error("reqtape: "+err.Error()))
		return err
	}
	if _, err := wire.WritePacket(conn, hello.Seq+1, wire.OK(0, wire.StatusAutocommit)); err != nil {
		return err
	}

	session := wire.NewSession()
	var stmtID uint32
	status := wire.StatusAutocommit
	for {
		in, err := wire.ReadPacket(r)
		if err != nil || len(in.Payload) == 0 {
			return err
		}
		cmd := session.Decode(in.Payload)
		if cmd.Op == wire.ComQuit {
			return nil
		}
		if !wire.HasResponse(cmd.Op) {
			continue
		}
		packets, recorded := p.answer(cmd, status)
		if recorded {
			status = wire.Status(packets, status)
		} else {
			status = wire.StatusAfter(cmd.Query, status)
		}
		if cmd.Op == wire.ComStmtPrepare && len(packets[0]) >= 5 && packets[0][0] == 0 {
			// Recorded IDs come from different connections and may collide.
			stmtID++
			head := bytes.Clone(packets[0])
			binary.LittleEndian.PutUint32(head[1:], stmtID)
			packets = append([][]byte{head}, packets[1:]...)
			session.Prepared(cmd.Query, packets)
		}
		seq := byte(1)
		for _, b := range packets {
			if seq, err = wire.WritePacket(w, seq, b); err != nil {
				return err
			}
			if len(b) > 0 && b[0] == 0xfb && (cmd.Op == wire.ComQuery || cmd.Op == wire.ComStmtExecute) {
				if err := w.Flush(); err != nil { // LOAD DATA LOCAL: the file is read and dropped
					return err
				}
				last, err := wire.RelayFile(r, nil)
				if err != nil {
					return err
				}
				seq = last + 1
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
}

// lookup finds the recorded event for a command and notes in the result how well
// it matched.
func (p *Player) lookup(c wire.Command) (*tape.Event, tape.Kind) {
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	sql := string(c.Query)
	if !active {
		e, kind := p.matcher.Idle(c)
		if kind == tape.Missing {
			log.Printf("startup query was not recorded: %s", sql)
		}
		return e, kind
	}
	e, kind := p.matcher.Next(c)
	if e != nil && e.Assumed {
		kind = tape.Assumed
	}
	if !c.Runs() && kind != tape.Missing {
		return e, kind
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch kind {
	case tape.TimeOnly, tape.Shape:
		p.res.Loose = append(p.res.Loose, sql)
	case tape.Assumed:
		p.res.Assumed = append(p.res.Assumed, sql)
	case tape.Outside:
		p.res.Outside = append(p.res.Outside, sql)
	case tape.Missing:
		if sql == "" {
			sql = fmt.Sprintf("command 0x%02x", c.Op)
		}
		p.res.Missing = append(p.res.Missing, sql)
	}
	return e, kind
}

// answer also reports whether the answer was recorded.
func (p *Player) answer(c wire.Command, status uint16) ([][]byte, bool) {
	e, kind := p.lookup(c)
	switch {
	case e != nil:
		return e.Response, true
	case kind == tape.Missing:
		return [][]byte{wire.Error("reqtape: query was not recorded: " + string(c.Query))}, false
	case kind == tape.Assumed && c.Op == wire.ComStmtPrepare:
		return wire.PrepareOK(tape.Params(c.Query)), false
	case kind == tape.Assumed:
		return [][]byte{wire.OK(1, status)}, false
	default:
		return [][]byte{wire.OK(0, wire.StatusAfter(c.Query, status))}, false
	}
}

// usedDatabases are those that the request used while it was recorded.
func (p *Player) usedDatabases() []string {
	var out []string
	for _, e := range p.tape.Events {
		name := "mysql"
		switch {
		case e.Op == mongowire.Op:
			name = "mongo"
		case e.Op == resp.Op:
			name = "redis"
		case tape.IsPostgres(e.Op):
			name = "postgres"
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

type countingListener struct {
	net.Listener
	accepted func()
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted()
	}
	return c, err
}
