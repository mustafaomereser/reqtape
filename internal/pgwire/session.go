package pgwire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Stmt is a prepared statement.
type Stmt struct {
	Query  []byte
	Given  []byte    // parameter types sent with Parse, as they are on the wire
	Types  []byte    // parameter types reported by the server, if it was asked
	Fields Message   // result columns in text format (RowDescription or NoData), if known
	Answer []Message // complete answer to Describe, if known
}

// Described stores what the server said about the statement.
func (s *Stmt) Described(answer []Message) {
	for _, m := range answer {
		switch m.Type() {
		case ParameterTypes:
			if len(m) >= 3 {
				s.Types = m[3:]
			}
		case RowDescription, NoData:
			s.Fields = m
		}
	}
	s.Answer = answer
}

func (s *Stmt) paramType(i int) uint32 {
	for _, t := range [][]byte{s.Types, s.Given} {
		if len(t) >= 4*i+4 {
			if oid := binary.BigEndian.Uint32(t[4*i:]); oid != 0 {
				return oid
			}
		}
	}
	return 0
}

// Portal is a statement with its parameters.
type Portal struct {
	Stmt    *Stmt
	formats []int
	params  [][]byte
	results []int
}

var errMessage = errors.New("malformed PostgreSQL message")

// Session tracks the statements and portals of one connection.
type Session struct {
	stmts   map[string]*Stmt
	portals map[string]*Portal
}

func NewSession() *Session {
	return &Session{stmts: map[string]*Stmt{}, portals: map[string]*Portal{}}
}

func (s *Session) Parse(m Message) (*Stmt, error) {
	r := &reader{b: m.Body()}
	name := r.string()
	st := &Stmt{Query: []byte(r.string())}
	st.Given = r.bytes(4 * r.int16())
	if r.bad {
		return nil, errMessage
	}
	s.stmts[name] = st
	return st, nil
}

// Bind returns a nil statement in the portal when it is not known, for example
// because it was created with the SQL command PREPARE.
func (s *Session) Bind(m Message) (*Portal, error) {
	r := &reader{b: m.Body()}
	name := r.string()
	p := &Portal{Stmt: s.stmts[r.string()]}
	for range r.int16() {
		p.formats = append(p.formats, r.int16())
	}
	for range r.int16() {
		p.params = append(p.params, r.value())
	}
	for range r.int16() {
		p.results = append(p.results, r.int16())
	}
	if r.bad {
		return nil, errMessage
	}
	s.portals[name] = p
	return p, nil
}

// Describe returns the statement or the portal that m refers to, or neither.
func (s *Session) Describe(m Message) (*Stmt, *Portal) {
	r := &reader{b: m.Body()}
	kind := r.bytes(1)
	name := r.string()
	if r.bad {
		return nil, nil
	}
	if kind[0] == 'S' {
		return s.stmts[name], nil
	}
	return nil, s.portals[name]
}

func (s *Session) Execute(m Message) (p *Portal, limit int) {
	r := &reader{b: m.Body()}
	p = s.portals[r.string()]
	return p, r.int32()
}

func (s *Session) Close(m Message) {
	if len(m) < 3 {
		return
	}
	name := string(m[2 : len(m)-1])
	if m[1] == 'S' {
		delete(s.stmts, name)
	} else {
		delete(s.portals, name)
	}
}

func format(list []int, i int) int {
	switch {
	case len(list) == 1:
		return list[0]
	case i < len(list):
		return list[i]
	}
	return 0
}

// Args renders the parameters as text, e.g. `"5", NULL`. Dates sent in binary
// are spelled out, so that matching can recognize them. The requested result
// formats are part of it, because they decide what the recorded rows look like.
func (p *Portal) Args(limit int) []byte {
	parts := make([]string, len(p.params))
	for i, v := range p.params {
		if v == nil {
			parts[i] = "NULL"
			continue
		}
		s := string(v)
		if format(p.formats, i) == 1 && p.Stmt != nil {
			s = spellTime(p.Stmt.paramType(i), v)
		}
		parts[i] = strconv.Quote(s)
	}
	out := strings.Join(parts, ", ")
	if slices.Contains(p.results, 1) {
		out += fmt.Sprintf(" formats %v", p.results)
	}
	if limit > 0 {
		out += fmt.Sprintf(" limit %d", limit)
	}
	return []byte(out)
}

func spellTime(oid uint32, v []byte) string {
	epoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	switch {
	case (oid == oidTimestamp || oid == oidTimestamptz) && len(v) == 8:
		n := int64(binary.BigEndian.Uint64(v))
		sec := n / 1e6
		if n%1e6 < 0 {
			sec--
		}
		return time.Unix(epoch.Unix()+sec, (n-sec*1e6)*1000).UTC().Format("2006-01-02 15:04:05.000000")
	case oid == oidDate && len(v) == 4:
		return epoch.AddDate(0, 0, int(int32(binary.BigEndian.Uint32(v)))).Format("2006-01-02")
	}
	return string(v)
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// MapArgs rewrites the parameters in the output of Args.
func MapArgs(args []byte, f func([]byte) []byte) ([]byte, error) {
	var err error
	out := quoted.ReplaceAllFunc(args, func(q []byte) []byte {
		s, e := strconv.Unquote(string(q))
		if e != nil {
			err = e
			return q
		}
		return strconv.AppendQuote(nil, string(f([]byte(s))))
	})
	return out, err
}

// Fields returns the description of the portal's result, if the statement was
// described before.
func (p *Portal) Fields() Message {
	if p.Stmt == nil || p.Stmt.Fields == nil {
		return nil
	}
	return p.Formatted(p.Stmt.Fields)
}

// Formatted sets the portal's result formats in a RowDescription.
func (p *Portal) Formatted(fields Message) Message {
	if fields.Type() != RowDescription {
		return fields
	}
	out := slices.Clone(fields)
	r := &reader{b: out.Body()}
	for i := range r.int16() {
		r.string()
		if b := r.bytes(18); b != nil {
			binary.BigEndian.PutUint16(b[16:], uint16(format(p.results, i)))
		}
	}
	return out
}
