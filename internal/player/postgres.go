package player

import (
	"bufio"
	"encoding/binary"
	"github.com/mustafaomereser/reqtape/internal/localtls"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// ServePostgres is a PostgreSQL server that answers from the recording.
func (p *Player) ServePostgres(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			c := &pgConn{
				p: p, r: bufio.NewReader(conn), w: bufio.NewWriter(conn),
				session: pgwire.NewSession(), status: 'I', open: map[*pgwire.Portal]*result{},
			}
			c.serve(conn)
		}()
	}
}

type pgConn struct {
	p       *Player
	r       *bufio.Reader
	w       *bufio.Writer
	session *pgwire.Session
	status  byte // I idle, T in a transaction, E in a failed one
	failed  bool // ignore everything up to Sync
	open    map[*pgwire.Portal]*result
}

// result is an answer. When it was looked up for Describe it waits for Execute.
type result struct {
	fields pgwire.Message // nil when unknown
	rest   []pgwire.Message
}

func (c *pgConn) serve(conn net.Conn) error {
	for {
		code, _, err := pgwire.ReadStartup(c.r)
		if err != nil {
			return err
		}
		if code == pgwire.CancelRequest {
			return nil
		}
		if code == pgwire.SSLRequest && c.p.LocalTLS != nil {
			if _, err := conn.Write([]byte{'S'}); err != nil {
				return err
			}
			secured, err := localtls.Server(conn, c.r, c.p.LocalTLS)
			if err != nil {
				return err
			}
			conn, c.r, c.w = secured, bufio.NewReader(secured), bufio.NewWriter(secured)
			continue
		}
		if code != pgwire.SSLRequest && code != pgwire.GSSRequest {
			break
		}
		if _, err := conn.Write([]byte{'N'}); err != nil {
			return err
		}
	}
	c.send(pgwire.New(pgwire.Authentication, 0, 0, 0, 0))
	settings := map[string]string{
		"server_version": "16.0", "server_encoding": "UTF8", "client_encoding": "UTF8", "DateStyle": "ISO, MDY",
		"TimeZone": "UTC", "integer_datetimes": "on", "standard_conforming_strings": "on",
	}
	maps.Copy(settings, c.p.tape.PostgresSettings)
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		c.send(pgwire.New(pgwire.ParameterStatus, []byte(k+"\x00"+settings[k]+"\x00")...))
	}
	c.send(pgwire.New('K', 0, 0, 0, 1, 0, 0, 0, 1)) // needed to cancel queries
	c.ready()

	for {
		if c.r.Buffered() == 0 {
			if err := c.w.Flush(); err != nil {
				return err
			}
		}
		m, err := pgwire.Read(c.r)
		if err != nil || m.Type() == pgwire.Quit {
			return err
		}
		if c.failed && m.Type() != pgwire.Sync {
			continue
		}
		if err := c.handle(m); err != nil {
			return err
		}
	}
}

func (c *pgConn) send(list ...pgwire.Message) {
	for _, m := range list {
		pgwire.Write(c.w, m) // errors surface in Flush
	}
}

func (c *pgConn) ready() {
	c.failed = false
	c.send(pgwire.New(pgwire.Ready, c.status))
}

func (c *pgConn) fail(m pgwire.Message) {
	c.send(m)
	c.failed = true
	if c.status == 'T' {
		c.status = 'E'
	}
}

func (c *pgConn) handle(m pgwire.Message) error {
	switch m.Type() {
	case pgwire.Query:
		cmd := wire.Command{Op: pgwire.Query, Query: m[1:max(1, len(m)-1)]}
		if err := c.stream(cmd.Query, c.find(cmd)); err != nil {
			return err
		}
		c.ready()
	case pgwire.Sync:
		c.ready()
	case pgwire.Parse:
		st, err := c.session.Parse(m)
		if err != nil {
			return err
		}
		// Only statements that the server refused are recorded.
		if e := c.p.matcher.Find(wire.Command{Op: pgwire.Parse, Query: st.Query, Args: st.Given}); e != nil {
			c.fail(e.Response[0])
			return nil
		}
		c.send(pgwire.New(pgwire.ParseComplete))
	case pgwire.Bind:
		if _, err := c.session.Bind(m); err != nil {
			return err
		}
		c.send(pgwire.New(pgwire.BindComplete))
	case pgwire.Close:
		c.session.Close(m)
		c.send(pgwire.New(pgwire.CloseComplete))
	case pgwire.Describe:
		c.describe(c.session.Describe(m))
	case pgwire.Execute:
		portal, limit := c.session.Execute(m)
		if portal == nil || portal.Stmt == nil {
			c.fail(pgwire.Fail("34000", "reqtape: portal does not exist"))
			return nil
		}
		res := c.open[portal]
		if res == nil {
			res = c.execute(portal, limit)
		}
		delete(c.open, portal)
		return c.stream(portal.Stmt.Query, res.rest)
	}
	return nil // Flush needs no answer, and late COPY data is ignored
}

func (c *pgConn) describe(st *pgwire.Stmt, portal *pgwire.Portal) {
	switch {
	case st != nil:
		answer := c.find(wire.Command{Op: pgwire.Describe, Query: st.Query, Args: st.Given})
		if len(answer) > 0 && answer[0].Type() == pgwire.ErrorResponse {
			c.fail(answer[0])
			return
		}
		st.Described(answer)
		c.send(answer...)
	case portal != nil && portal.Stmt != nil:
		// The row limit is not known yet; 0 means all rows.
		res := c.execute(portal, 0)
		if res.fields == nil {
			if len(res.rest) > 0 && res.rest[0].Type() == pgwire.ErrorResponse {
				c.fail(res.rest[0])
				return
			}
			if res.fields = portal.Fields(); res.fields == nil {
				res.fields = pgwire.New(pgwire.NoData)
			}
		}
		c.open[portal] = res
		c.send(res.fields)
	default:
		c.fail(pgwire.Fail("26000", "reqtape: statement does not exist"))
	}
}

func (c *pgConn) execute(portal *pgwire.Portal, limit int) *result {
	res := &result{rest: c.find(wire.Command{Op: pgwire.Execute, Query: portal.Stmt.Query, Args: portal.Args(limit)})}
	if len(res.rest) > 0 {
		if t := res.rest[0].Type(); t == pgwire.RowDescription || t == pgwire.NoData {
			res.fields, res.rest = res.rest[0], res.rest[1:]
		}
	}
	return res
}

// find looks a command up, or makes up an answer for one that needs no data.
func (c *pgConn) find(cmd wire.Command) []pgwire.Message {
	e, kind := c.p.lookup(cmd)
	if e != nil {
		out := make([]pgwire.Message, len(e.Response))
		for i, b := range e.Response {
			out[i] = b
		}
		return out
	}
	if kind == tape.Missing {
		return []pgwire.Message{pgwire.Fail("XX000", "reqtape: query was not recorded: "+string(cmd.Query))}
	}
	if cmd.Op == pgwire.Describe {
		return []pgwire.Message{parameters(cmd), pgwire.New(pgwire.NoData)}
	}
	tag := c.tag(tape.Keyword(cmd.Query))
	if tag == "" {
		return []pgwire.Message{pgwire.New(pgwire.EmptyQuery)}
	}
	return []pgwire.Message{pgwire.New(pgwire.Complete, append([]byte(tag), 0)...)}
}

func (c *pgConn) tag(keyword string) string {
	switch keyword {
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		return pgwire.WriteTag(keyword)
	case "START":
		return "START TRANSACTION"
	case "COMMIT", "END":
		if c.status == 'E' {
			return "ROLLBACK"
		}
		return "COMMIT"
	case "ABORT":
		return "ROLLBACK"
	case "DISCARD":
		return "DISCARD ALL"
	case "CLOSE":
		return "CLOSE CURSOR"
	}
	return keyword
}

var placeholder = regexp.MustCompile(`\$(\d+)`)

// parameters describes the parameters of a write that was not recorded. They are
// text unless the client said otherwise.
func parameters(cmd wire.Command) pgwire.Message {
	n := 0
	for _, m := range placeholder.FindAllSubmatch(cmd.Query, -1) {
		i, _ := strconv.Atoi(string(m[1]))
		n = max(n, min(i, 1<<16-1))
	}
	out := binary.BigEndian.AppendUint16([]byte{pgwire.ParameterTypes}, uint16(n))
	for i := range n {
		oid := uint32(25)
		if len(cmd.Args) >= 4*i+4 {
			if given := binary.BigEndian.Uint32(cmd.Args[4*i:]); given != 0 {
				oid = given
			}
		}
		out = binary.BigEndian.AppendUint32(out, oid)
	}
	return out
}

var rollbackTo = regexp.MustCompile(`(?i)^\s*rollback\s+(?:work\s+|transaction\s+)?to\b`)

// stream sends the answer of a command and follows the state of the transaction.
func (c *pgConn) stream(query []byte, answer []pgwire.Message) error {
	for _, m := range answer {
		if m.Type() == pgwire.ErrorResponse {
			c.fail(m)
			continue
		}
		c.send(m)
		switch m.Type() {
		case pgwire.CopyIn:
			if err := c.discardCopy(); err != nil {
				return err
			}
		case pgwire.Complete:
			switch tag := strings.TrimRight(string(m.Body()), "\x00"); tag {
			case "BEGIN", "START TRANSACTION":
				c.status = 'T'
			case "COMMIT", "PREPARE TRANSACTION":
				c.status = 'I'
			case "ROLLBACK":
				c.status = 'I'
				if rollbackTo.Match(query) {
					c.status = 'T'
				}
			}
		}
	}
	return nil
}

// discardCopy reads the data of COPY FROM STDIN, which is not compared.
func (c *pgConn) discardCopy() error {
	if err := c.w.Flush(); err != nil {
		return err
	}
	for {
		m, err := pgwire.Read(c.r)
		if err != nil {
			return err
		}
		if m.Type() == pgwire.CopyDone || m.Type() == pgwire.CopyFail {
			return nil
		}
	}
}
