package tape

import (
	"bytes"
	"regexp"
	"strings"
	"sync"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/wire"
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
	if e := m.take(c, func(b []byte) []byte { return b }, func(args []byte, _ int) []byte { return args }); e != nil {
		return e, Exact
	}
	if e := m.take(c, maskTime, maskArgTimes(c.Op)); e != nil {
		return e, TimeOnly
	}
	if isWrite(c) {
		if e := m.take(c, shapeOf(c.Op), nil); e != nil {
			return e, Shape
		}
		if needsData(c) {
			return nil, Missing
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

// take uses the first event that is equal after query and args were applied to both
// sides. Without args, the arguments are not compared.
func (m *Matcher) take(c wire.Command, query func([]byte) []byte, args func([]byte, int) []byte) *Event {
	q := query(c.Query)
	for i, e := range m.events {
		if m.used[i] || e.Op != c.Op || !bytes.Equal(query(e.Query), q) {
			continue
		}
		if args != nil && (!bytes.Equal(args(e.Args, e.Params), args(c.Args, c.Params)) || !bytes.Equal(e.Long, c.Long)) {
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
		if !m.used[i] && c.Runs() && !(e.Op >= 0x40 && isNeutral(c)) {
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

// IsPostgres tells the operations of the databases apart.
func IsPostgres(op byte) bool { return op >= 0x40 && op < 0x80 }

func maskPostgresValues(b []byte) []byte { return postgresPattern.ReplaceAll(b, []byte("?")) }

// maskArgTimes also covers dates that MySQL clients send in binary form.
func maskArgTimes(op byte) func([]byte, int) []byte {
	return func(args []byte, params int) []byte {
		if op == wire.ComStmtExecute {
			args = wire.WithoutTimes(args, params)
		}
		return maskTime(args)
	}
}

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

func isWrite(c wire.Command) bool {
	switch c.Op {
	case mongowire.Op:
		switch name, _, _ := strings.Cut(MongoTarget(c.Query), " "); name {
		case "insert", "update", "delete", "findAndModify":
			return true
		}
		return false
	case resp.Op:
		name := Keyword(c.Query)
		return resp.Assumed(name) != nil || name == "EVAL" || name == "EVALSHA" || name == "FCALL"
	}
	switch Keyword(c.Query) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE":
		return true
	}
	return false
}

// CanAssume reports writes that can be answered without running them.
func CanAssume(c wire.Command) bool { return isWrite(c) && !needsData(c) }

// needsData reports writes whose answer cannot be made up.
func needsData(c wire.Command) bool {
	if c.Op == mongowire.Op {
		return strings.HasPrefix(MongoTarget(c.Query), "findAndModify ")
	}
	if c.Op == resp.Op {
		return resp.Assumed(Keyword(c.Query)) == nil
	}
	return returning.Match(c.Query)
}

var mongoTarget = regexp.MustCompile(`^\{"([^"\\]*)":(?:"((?:[^"\\]|\\.)*)")?`)

// MongoTarget returns the command and its collection, such as "find users".
func MongoTarget(q []byte) string {
	m := mongoTarget.FindSubmatch(q)
	if m == nil {
		return ""
	}
	return string(m[1]) + " " + string(m[2])
}

// Shape identifies commands that differ only in their values.
func (e *Event) Shape() string { return string(e.Op) + string(shapeOf(e.Op)(e.Query)) }

// shapeOf returns the function that removes the values from a write.
func shapeOf(op byte) func([]byte) []byte {
	switch {
	case op == mongowire.Op:
		return func(q []byte) []byte { return []byte(MongoTarget(q)) }
	case op == resp.Op:
		return resp.Shape
	case IsPostgres(op):
		return maskPostgresValues
	}
	return maskValues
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
	case mongowire.Op:
		switch name, _, _ := strings.Cut(MongoTarget(c.Query), " "); name {
		case "ping", "endSessions", "killCursors", "commitTransaction", "abortTransaction", "refreshSessions":
			return true
		}
	case resp.Op:
		switch name := Keyword(c.Query); name {
		case "MULTI", "EXEC", "DISCARD", "WATCH", "UNWATCH":
			return true
		default:
			return resp.Setup(name)
		}
	}
	return false
}
