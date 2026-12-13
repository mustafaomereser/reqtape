// Package view shows what happened during a recorded request.
package view

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// manyTimes is how often a read has to be repeated to be pointed out.
const manyTimes = 5

// Step is something the app did while it handled the request.
type Step struct {
	Kind    string // mysql, postgres, redis, mongo, http or the name of a service
	Text    string
	Values  []string
	Error   string
	Assumed bool
	tape.Timing
}

// At and Duration are for people.
func (s Step) At() string       { return millis(s.Start) }
func (s Step) Duration() string { return millis(s.Took) }

func millis(us int64) string { return fmt.Sprintf("%.1f ms", float64(us)/1000) }

// Repeat is a command that ran many times, usually in a loop.
type Repeat struct {
	Count int
	Text  string
	Took  int64
}

func (r Repeat) Duration() string { return millis(r.Took) }

func kind(op byte) string {
	switch {
	case op == resp.Op:
		return "redis"
	case op == mongowire.Op:
		return "mongo"
	case tape.IsPostgres(op):
		return "postgres"
	}
	return "mysql"
}

// Steps returns what the app did, in order.
func Steps(t *tape.Tape) []Step {
	var out []Step
	for _, e := range t.Events {
		if !(wire.Command{Op: e.Op}).Runs() {
			continue // preparing a statement
		}
		out = append(out, Step{Kind: kind(e.Op), Text: string(e.Query), Values: values(e), Error: failure(e), Assumed: e.Assumed, Timing: e.Timing})
	}
	for _, c := range t.Calls {
		s := Step{Kind: "http", Text: c.String(), Error: c.Error, Timing: c.Timing}
		if c.Status != 0 {
			s.Text += fmt.Sprintf(" → %d", c.Status)
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b Step) int { return cmp.Compare(a.Start, b.Start) })
	for _, e := range t.Exchanges { // their time is not known
		out = append(out, Step{Kind: e.Service, Text: Text(e.Request)})
	}
	return out
}

// Repeats returns reads that ran again and again with other values.
func Repeats(t *tape.Tape) []Repeat {
	count := map[string]*Repeat{}
	for _, e := range t.Events {
		c := wire.Command{Op: e.Op, Query: e.Query}
		if !c.Runs() || tape.CanAssume(c) {
			continue
		}
		r := count[e.Shape()]
		if r == nil {
			r = &Repeat{Text: string(e.Query)}
			count[e.Shape()] = r
		}
		r.Count++
		r.Took += e.Took
	}
	var out []Repeat
	for _, r := range count {
		if r.Count >= manyTimes {
			out = append(out, *r)
		}
	}
	slices.SortFunc(out, func(a, b Repeat) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Text, b.Text))
	})
	return out
}

// values returns the parameters of a prepared statement.
func values(e *tape.Event) []string {
	var out []string
	switch e.Op {
	case wire.ComStmtExecute:
		return wire.ParamTexts(e.Args, e.Params)
	case pgwire.Execute:
		pgwire.MapArgs(e.Args, func(v []byte) []byte {
			out = append(out, Text(v))
			return v
		})
	}
	return out
}

// failure returns the error message a database answered with.
func failure(e *tape.Event) string {
	for _, b := range e.Response {
		if len(b) == 0 {
			continue
		}
		switch kind(e.Op) {
		case "mysql":
			if b[0] == 0xff && len(b) > 9 {
				return string(b[9:]) // after the code and the SQL state
			}
		case "postgres":
			if b[0] == pgwire.ErrorResponse {
				for _, field := range bytes.Split(b[1:], []byte{0}) {
					if len(field) > 0 && field[0] == 'M' {
						return string(field[1:])
					}
				}
				return "error"
			}
		case "redis":
			if b[0] == '-' {
				return strings.TrimSpace(string(b[1:]))
			}
		case "mongo":
			list, _ := mongowire.Elements(b)
			for _, f := range list {
				if f.Name == "errmsg" {
					return f.Text()
				}
			}
		}
	}
	return ""
}

// Text makes bytes readable, or says how many there are.
func Text(b []byte) string {
	if !utf8.Valid(b) || bytes.ContainsFunc(b, func(r rune) bool { return unicode.IsControl(r) && !unicode.IsSpace(r) }) {
		return fmt.Sprintf("(%d bytes)", len(b))
	}
	return string(b)
}

// shorten also removes control characters, which could change the terminal.
func shorten(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return '�'
		}
		return r
	}, strings.Join(strings.Fields(s), " "))
	if rs := []rune(s); len(rs) > n {
		return string(rs[:n]) + "…"
	}
	return s
}

// Print writes the recording for a terminal.
func Print(w io.Writer, t *tape.Tape) {
	fmt.Fprintf(w, "%s %s\n%s  %s  status %d  %d ms\n\n", t.Request.Method, shorten(t.Request.URI, 1000), t.ID,
		t.Time.Local().Format(time.DateTime), t.Response.Status, t.DurationMS)
	for _, name := range slices.Sorted(maps.Keys(t.Request.Header)) {
		fmt.Fprintf(w, "  %s: %s\n", name, shorten(strings.Join(t.Request.Header[name], ", "), 200))
	}
	if len(t.Request.Body) > 0 {
		fmt.Fprintf(w, "\n  %s\n", shorten(Text(t.Request.Body), 500))
	}
	if len(t.Response.Body) > 0 {
		fmt.Fprintf(w, "\nResponse\n  %s\n", shorten(Text(t.Response.Body), 500))
	}
	steps := Steps(t)
	if len(steps) > 0 {
		fmt.Fprintln(w, "\nSteps: start, duration")
	}
	for _, s := range steps {
		fmt.Fprintf(w, "  %10s %10s  %-8s  %s", s.At(), s.Duration(), s.Kind, shorten(s.Text, 200))
		if len(s.Values) > 0 {
			fmt.Fprintf(w, "  [%s]", shorten(strings.Join(s.Values, ", "), 100))
		}
		if s.Assumed {
			fmt.Fprint(w, "  (not executed)")
		}
		fmt.Fprintln(w)
		if s.Error != "" {
			fmt.Fprintf(w, "%35s! %s\n", "", shorten(s.Error, 200))
		}
	}
	if list := Repeats(t); len(list) > 0 {
		fmt.Fprintln(w, "\nRepeated many times; could one query do?")
		for _, r := range list {
			fmt.Fprintf(w, "  %d×  %s in total  %s\n", r.Count, r.Duration(), shorten(r.Text, 200))
		}
	}
}
