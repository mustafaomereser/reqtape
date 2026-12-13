package recorder

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/mustafaomereser/reqtape/internal/localtls"
	"io"
	"log"
	"net"
	"slices"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// ServePostgres runs the PostgreSQL proxy.
func (r *Recorder) ServePostgres(l net.Listener) error {
	l = localtls.Listener(l, r.LocalTLS)
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			if err := r.proxyPostgres(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				r.reject("PostgreSQL connection: " + err.Error())
				log.Printf("PostgreSQL connection: %v", err)
			}
		}()
	}
}

func (r *Recorder) proxyPostgres(client net.Conn) error {
	server, err := r.dialPostgres()
	if err != nil {
		return err
	}
	defer server.Close()
	cr, sr := bufio.NewReader(client), bufio.NewReader(server)

	for {
		code, raw, err := pgwire.ReadStartup(cr)
		if err != nil {
			return nil // port checks connect and leave
		}
		if code == pgwire.SSLRequest && r.LocalTLS != nil {
			if _, err := client.Write([]byte{'S'}); err != nil {
				return err
			}
			if client, err = localtls.Server(client, cr, r.LocalTLS); err != nil {
				return err
			}
			cr = bufio.NewReader(client)
			continue
		}
		if code == pgwire.SSLRequest || code == pgwire.GSSRequest {
			if _, err := client.Write([]byte{'N'}); err != nil { // encryption is not available
				return err
			}
			continue
		}
		if r.ReadOnly && code != pgwire.CancelRequest {
			raw = startupWith(raw, "default_transaction_read_only", "on")
		}
		if _, err := server.Write(raw); err != nil {
			return err
		}
		if code == pgwire.CancelRequest {
			io.Copy(io.Discard, sr) // the server closes the connection when it is done
			return nil
		}
		break
	}
	if ok, err := r.postgresAuth(cr, sr, client, server); err != nil || !ok {
		return err
	}

	c := &pgConn{r: r, session: pgwire.NewSession()}
	// Both directions run on their own: clients may send many messages before
	// reading the first answer.
	fromClient := make(chan error, 1)
	go func() {
		err := c.forwardClient(cr, server)
		fromClient <- err
		server.Close()
	}()
	err = c.forwardServer(sr, client)
	client.Close()
	if cerr := <-fromClient; cerr != nil {
		return cerr
	}
	return err
}

func (r *Recorder) dialPostgres() (net.Conn, error) {
	conn, err := r.Postgres.dial()
	if err != nil || r.Postgres.tls == nil {
		return conn, err
	}
	answer := make([]byte, 1)
	if _, err = conn.Write(pgwire.WantTLS()); err == nil {
		_, err = io.ReadFull(conn, answer)
	}
	if err == nil && answer[0] != 'S' {
		err = errors.New("the PostgreSQL server does not offer TLS")
	}
	if err == nil {
		var secured net.Conn
		if secured, err = r.Postgres.secure(conn); err == nil {
			return secured, nil
		}
	}
	conn.Close()
	return nil, err
}

// postgresAuth passes authentication through. None of it is recorded.
func (r *Recorder) postgresAuth(cr, sr *bufio.Reader, client, server net.Conn) (bool, error) {
	settings := map[string]string{}
	for {
		m, err := pgwire.Read(sr)
		if err != nil {
			return false, err
		}
		if err := pgwire.Write(client, pgwire.WithoutChannelBinding(m)); err != nil {
			return false, err
		}
		switch m.Type() {
		case pgwire.ErrorResponse:
			return false, nil
		case pgwire.ParameterStatus:
			name, value := pgwire.Setting(m)
			if name != "session_authorization" { // the database user
				settings[name] = value
			}
		case pgwire.Ready:
			r.mu.Lock()
			r.settings = settings
			r.mu.Unlock()
			return true, nil
		case pgwire.Authentication:
			if len(m) < 5 {
				return false, errors.New("invalid authentication message")
			}
			if kind := binary.BigEndian.Uint32(m[1:]); kind == 0 || kind == 12 { // done
				continue
			}
			p, err := pgwire.Read(cr)
			if err != nil {
				return false, nil // clients leave to ask for a password
			}
			if err := pgwire.Write(server, p); err != nil {
				return false, err
			}
		}
	}
}

// pgConn pairs the messages of a client with the answers of the server.
type pgConn struct {
	r       *Recorder
	session *pgwire.Session // used by forwardClient only

	mu       sync.Mutex
	queue    []*pgStep
	copying  bool // the server is reading COPY data and ignores Sync
	skipping bool // after an error the server ignores everything up to Sync
	last     *tape.Event
	lastIn   *capture
}

// pgStep is a client message that the server has yet to answer.
type pgStep struct {
	kind   byte
	in     moment
	query  []byte
	stmt   *pgwire.Stmt
	portal *pgwire.Portal
	limit  int
	answer []pgwire.Message
	size   int
	// With Recorder.ReadOnly, something harmless was sent instead and its answer
	// is replaced with one of these.
	assumed, refused bool
}

func (c *pgConn) forwardClient(from *bufio.Reader, server net.Conn) error {
	w := bufio.NewWriter(server)
	for {
		m, err := pgwire.Read(from)
		if err != nil {
			return nil // clients may disconnect without saying so
		}
		if m, err = c.sent(m); err != nil {
			return err
		}
		if err := pgwire.Write(w, m); err != nil {
			return nil // forwardServer reports why the server is gone
		}
		if from.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return nil
			}
		}
	}
}

// sent returns the message to pass on, which is usually m.
func (c *pgConn) sent(m pgwire.Message) (pgwire.Message, error) {
	s := &pgStep{kind: m.Type(), in: c.r.begin(), size: len(m)}
	var err error
	switch m.Type() {
	case pgwire.Query:
		s.query = m[1:max(1, len(m)-1)]
	case pgwire.Parse:
		s.stmt, err = c.session.Parse(m)
	case pgwire.Bind:
		s.portal, err = c.session.Bind(m)
	case pgwire.Describe:
		s.stmt, s.portal = c.session.Describe(m)
	case pgwire.Execute:
		s.portal, s.limit = c.session.Execute(m)
	case pgwire.Close:
		c.session.Close(m)
	case pgwire.Sync:
	case pgwire.CopyDone, pgwire.CopyFail:
		c.mu.Lock()
		c.copying = false
		c.mu.Unlock()
		return m, nil
	case pgwire.CopyData, pgwire.Flush, pgwire.Quit:
		return m, nil
	default:
		return nil, fmt.Errorf("unsupported message %q", m.Type())
	}
	if err != nil {
		return nil, err
	}
	if c.r.ReadOnly {
		m = s.harmless(m)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.kind != pgwire.Sync || !c.copying {
		c.queue = append(c.queue, s)
	}
	return m, nil
}

// harmless decides what the server gets to see with Recorder.ReadOnly. Whatever is
// not recognized here is refused by the server.
func (s *pgStep) harmless(m pgwire.Message) pgwire.Message {
	switch m.Type() {
	case pgwire.Query:
		switch {
		case unlocks.Match(s.query):
			s.refused = true
			return pgwire.New(pgwire.Query, []byte("SELECT refused_by_reqtape\x00")...)
		case tape.CanAssume(wire.Command{Op: pgwire.Query, Query: s.query}):
			s.assumed = true
			return pgwire.New(pgwire.Query, 0) // answered with EmptyQuery
		}
		return readWrite.ReplaceAll(m, []byte("READ ONLY"))
	case pgwire.Parse:
		if unlocks.Match(s.stmt.Query) {
			s.refused = true
			return pgwire.New(pgwire.Parse, []byte("\x00SELECT refused_by_reqtape\x00\x00\x00")...)
		}
		return readWrite.ReplaceAll(m, []byte("READ ONLY"))
	case pgwire.Execute:
		if s.portal != nil && s.portal.Stmt != nil && tape.CanAssume(wire.Command{Op: pgwire.Execute, Query: s.portal.Stmt.Query}) {
			s.assumed = true
			return pgwire.New(pgwire.Close, []byte("Preplay does not exist\x00")...) // always succeeds
		}
	}
	return m
}

func (c *pgConn) forwardServer(from *bufio.Reader, client net.Conn) error {
	w := bufio.NewWriter(client)
	for {
		m, err := pgwire.Read(from)
		if err != nil {
			w.Flush()
			return err
		}
		// Recorded before the client sees it; otherwise the request could finish
		// first and lose its last query.
		if m, err = c.received(m); err != nil {
			return err
		}
		if err := pgwire.Write(w, m); err != nil {
			return nil // the client left
		}
		if from.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return nil
			}
		}
	}
}

// received returns the message to pass on, which is usually m.
func (c *pgConn) received(m pgwire.Message) (pgwire.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) > 0 && !c.skipping {
		switch s := c.queue[0]; {
		case s.assumed && (m.Type() == pgwire.EmptyQuery || m.Type() == pgwire.CloseComplete):
			query := s.query
			if s.portal != nil {
				query = s.portal.Stmt.Query
			}
			m = pgwire.New(pgwire.Complete, append([]byte(pgwire.WriteTag(tape.Keyword(query))), 0)...)
		case s.refused && m.Type() == pgwire.ErrorResponse:
			m = pgwire.Fail("25006", errReadOnly.Error())
		}
	}
	return m, c.pair(m)
}

// pair finds out which step m answers.
func (c *pgConn) pair(m pgwire.Message) error {
	if m.Type() == pgwire.Notice || m.Type() == pgwire.Notification {
		return nil
	}
	if len(c.queue) == 0 {
		if m.Type() == pgwire.ParameterStatus || m.Type() == pgwire.ErrorResponse { // such as a shutdown
			return nil
		}
		return fmt.Errorf("unexpected answer %q", m.Type())
	}
	s := c.queue[0]
	pop := func() { c.queue = c.queue[1:] }
	keep := func() {
		if s.size += len(m); s.size <= maxEventBytes {
			s.answer = append(s.answer, m)
		}
	}

	switch m.Type() {
	case pgwire.ParameterStatus:
		if s.kind == pgwire.Query || s.kind == pgwire.Execute {
			keep()
		}
		return nil
	case pgwire.Ready:
		for c.skipping && c.queue[0].kind != pgwire.Sync {
			if pop(); len(c.queue) == 0 {
				return errors.New("unexpected end of a command")
			}
		}
		c.skipping, c.copying = false, false
		s = c.queue[0]
		pop()
		switch s.kind {
		case pgwire.Query:
			c.add(s, &tape.Event{Op: pgwire.Query, Query: s.query, Response: raw(s.answer), Assumed: s.assumed})
		case pgwire.Sync:
		default:
			return errors.New("unexpected end of a command")
		}
		return nil
	case pgwire.ErrorResponse:
		c.copying = false
		switch s.kind {
		case pgwire.Query:
			keep()
			return nil
		case pgwire.Sync: // the implicit commit failed
			c.amend(m)
			return nil
		}
		keep()
		c.skipping = true
		switch {
		case s.kind == pgwire.Parse:
			c.add(s, &tape.Event{Op: pgwire.Parse, Query: s.stmt.Query, Args: s.stmt.Given, Response: raw(s.answer)})
		case s.portal != nil:
			return c.executed(s)
		}
		return nil
	}

	switch s.kind {
	case pgwire.Query:
		if m.Type() == pgwire.CopyBoth {
			return errors.New("replication is not supported")
		}
		keep()
	case pgwire.Parse, pgwire.Bind, pgwire.Close:
		pop()
	case pgwire.Describe:
		keep()
		if m.Type() != pgwire.RowDescription && m.Type() != pgwire.NoData {
			return nil // parameter types come first
		}
		pop()
		if s.stmt != nil {
			s.stmt.Described(s.answer)
			c.add(s, described(s.stmt))
		} else if s.portal != nil && s.portal.Stmt != nil {
			s.portal.Stmt.Fields = m
		}
	case pgwire.Execute:
		keep()
		switch m.Type() {
		case pgwire.CopyIn:
			c.copying = true
			c.queue = slices.DeleteFunc(c.queue, func(q *pgStep) bool { return q.kind == pgwire.Sync })
		case pgwire.Complete, pgwire.EmptyQuery, pgwire.Suspended:
			pop()
			return c.executed(s)
		}
	default:
		return fmt.Errorf("unexpected answer %q", m.Type())
	}
	return nil
}

// executed records an execution. The answer starts with the description of the
// result, whether or not the client asked for it this time.
func (c *pgConn) executed(s *pgStep) error {
	p := s.portal
	if p == nil || p.Stmt == nil {
		return errors.New("execution of an unknown statement")
	}
	answer := raw(s.answer)
	if f := p.Fields(); f != nil && s.kind == pgwire.Execute {
		answer = append([][]byte{f}, answer...)
	}
	c.add(s, &tape.Event{Op: pgwire.Execute, Query: p.Stmt.Query, Args: p.Args(s.limit), Response: answer, Assumed: s.assumed})
	return nil
}

func described(st *pgwire.Stmt) *tape.Event {
	return &tape.Event{Op: pgwire.Describe, SQL: string(st.Query), Query: st.Query, Args: st.Given, Response: raw(st.Answer)}
}

func (c *pgConn) add(s *pgStep, e *tape.Event) {
	e.SQL = string(e.Query)
	var earlier *tape.Event
	if s.portal != nil && s.portal.Stmt.Answer != nil {
		earlier = described(s.portal.Stmt)
	}
	c.r.add(s.in, earlier, e, s.size)
	c.last, c.lastIn = e, s.in.capture
}

// amend adds an error that arrived late to the last event.
func (c *pgConn) amend(m pgwire.Message) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.last == nil || c.lastIn == nil || c.lastIn != c.r.current {
		return
	}
	events := c.lastIn.tape.Events
	if i := slices.Index(events, c.last); i >= 0 {
		e := *c.last
		e.Response = append(slices.Clone(e.Response), m)
		events[i] = &e
	}
}

func raw(list []pgwire.Message) [][]byte {
	out := make([][]byte, len(list))
	for i, m := range list {
		out[i] = m
	}
	return out
}
