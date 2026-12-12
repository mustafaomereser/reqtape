package tape

import (
	"bytes"
	"regexp"
	"strings"
	"sync"

	"replay/internal/pgwire"
	"replay/internal/wire"
)

type Kind int

const (
	Exact    Kind = iota // identical
	TimeOnly             // only date/time values differ
	Shape                // a write whose values differ
	Assumed              // a write that was not recorded; assumed to succeed
	Outside              // answered from background traffic; may be stale
	Missing              // not recorded, cannot be answered
)

// Matcher consumes recorded database events in order.
type Matcher struct {
	mu         sync.Mutex
	events     []*Event
	background []*Event
	used       []bool
}

func NewMatcher(events, background []*Event) *Matcher {
	return &Matcher{events: events, background: background, used: make([]bool, len(events))}
}

// Idle answers a command that arrives before the request is sent (app startup)
// without consuming the request's events.
func (m *Matcher) Idle(c wire.Command) (*Event, Kind) {
	if e := find(m.background, c); e != nil {
		return e, Outside
	}
	if e := find(m.events, c); e != nil {
		return e, Exact
	}
	if isNeutral(c) {
		return nil, Exact
	}
	return nil, Missing
}

// Find returns an event without consuming it.
func (m *Matcher) Find(c wire.Command) *Event {
	if e := find(m.events, c); e != nil {
		return e
	}
	return find(m.background, c)
}

func find(events []*Event, c wire.Command) *Event {
	for _, e := range events {
		if e.Op == c.Op && bytes.Equal(e.Query, c.Query) && bytes.Equal(e.Args, c.Args) && bytes.Equal(e.Long, c.Long) {
			return e
		}
	}
	return nil
}

// Next finds the first unused event for a command. Reads never match when their
// values differ: silently returning another row is worse than no answer.
func (m *Matcher) Next(c wire.Command) (*Event, Kind) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Preparing carries no data, and every connection may repeat it.
	if c.Op == wire.ComStmtPrepare || c.Op == pgwire.Describe {
		if e := m.Find(c); e != nil {
			return e, Exact
		}
	}
	if e := m.take(c, func(b []byte) []byte { return b }, false); e != nil {
		return e, Exact
	}
	if e := m.take(c, maskTime, false); e != nil {
		return e, TimeOnly
	}
	if isWrite(c.Query) {
		values := maskValues
		if IsPostgres(c.Op) {
			values = maskPostgresValues
		}
		if e := m.take(c, values, true); e != nil {
			return e, Shape
		}
		if returning.Match(c.Query) {
			return nil, Missing // the answer would need data
		}
		return nil, Assumed
	}
	if isNeutral(c) {
		return nil, Exact
	}
	if e := find(m.background, c); e != nil {
		return e, Outside
	}
	return nil, Missing
}

func (m *Matcher) take(c wire.Command, f func([]byte) []byte, ignoreArgs bool) *Event {
	q, a := f(c.Query), f(c.Args)
	for i, e := range m.events {
		if m.used[i] || e.Op != c.Op || !bytes.Equal(f(e.Query), q) {
			continue
		}
		if !ignoreArgs && (!bytes.Equal(f(e.Args), a) || !bytes.Equal(e.Long, c.Long)) {
			continue
		}
		m.used[i] = true
		return e
	}
	return nil
}

// Remaining returns the queries that were not used.
func (m *Matcher) Remaining() []*Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Event
	for i, e := range m.events {
		c := wire.Command{Op: e.Op, Query: e.Query}
		if !m.used[i] && c.Runs() && !(IsPostgres(e.Op) && isNeutral(c)) {
			out = append(out, e)
		}
	}
	return out
}

var (
	timePattern  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}([ T]\d{2}:\d{2}(:\d{2})?(\.\d+)?)?|\b1\d{9}\b`)
	valuePattern = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"|\b\d+(?:\.\d+)?\b`)
)

// In PostgreSQL double quotes enclose names, and those have to match.
var (
	postgresPattern = regexp.MustCompile(`(?i:\bE)'(?:[^'\\]|\\.|'')*'|'(?:[^']|'')*'|\b\d+(?:\.\d+)?\b`)
	returning       = regexp.MustCompile(`(?i)\bRETURNING\b`)
)

// IsPostgres tells the operations of the two databases apart.
func IsPostgres(op byte) bool { return op >= 0x40 }

func maskPostgresValues(b []byte) []byte { return postgresPattern.ReplaceAll(b, []byte("?")) }

func maskTime(b []byte) []byte   { return timePattern.ReplaceAll(b, []byte("<t>")) }
func maskValues(b []byte) []byte { return valuePattern.ReplaceAll(b, []byte("?")) }

// Params counts the placeholders in a statement.
func Params(q []byte) int { return bytes.Count(valuePattern.ReplaceAll(q, nil), []byte("?")) }

// Keyword returns the first word of a statement in upper case.
func Keyword(q []byte) string {
	if line := bytes.TrimSpace(q); bytes.HasPrefix(line, []byte("--")) && !bytes.Contains(line, []byte("\n")) {
		return "" // pgx checks connections with a comment
	}
	f := strings.FieldsFunc(string(q[:min(len(q), 64)]), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	if len(f) == 0 {
		return ""
	}
	return strings.ToUpper(f[0])
}

func isWrite(q []byte) bool {
	switch Keyword(q) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE":
		return true
	}
	return false
}

// isNeutral reports connection and transaction commands that return no data and
// can be acknowledged even when they were not recorded.
func isNeutral(c wire.Command) bool {
	switch c.Op {
	case wire.ComPing, wire.ComInitDB, wire.ComResetConn, wire.ComStmtReset:
		return true
	case wire.ComQuery:
		switch Keyword(c.Query) {
		case "SET", "USE", "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE":
			return true
		}
	case pgwire.Query, pgwire.Execute, pgwire.Describe:
		switch Keyword(c.Query) {
		case "", "SET", "RESET", "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE",
			"DISCARD", "DEALLOCATE", "CLOSE", "LISTEN", "UNLISTEN":
			return true
		}
	}
	return false
}
