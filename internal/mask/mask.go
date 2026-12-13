package mask

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

// Tape returns a masked copy of t. Events may be shared with other recordings, so
// t itself is left alone. An error means something could not be decoded; such a
// recording must not be saved, because it may still contain personal data.
func Tape(t *tape.Tape, extra, keep []string) (*tape.Tape, error) {
	m := newMasker(extra, keep)
	// The first pass finds secrets by field name, the second one replaces them
	// everywhere, including places without a name such as SQL parameters.
	if _, err := m.tape(t, func(table, name string, v []byte) []byte {
		if m.sensitive(table, name) {
			m.learn(v)
		}
		return v
	}); err != nil {
		return nil, err
	}
	return m.tape(t, func(table, name string, v []byte) []byte {
		if listed(m.keep, table, name) {
			return v
		}
		if m.sensitive(table, name) {
			return m.scramble(v)
		}
		return m.text(v)
	})
}

type fieldFunc func(table, name string, v []byte) []byte

func (m *masker) tape(t *tape.Tape, f fieldFunc) (*tape.Tape, error) {
	// Values may be JSON documents themselves, in database columns for example.
	visit := func(name string, v []byte) []byte { return f("", name, v) }
	out := *t
	out.Masked = true
	var err error
	if t.IsCommand() {
		out.Command = slices.Clone(t.Command)
		for i, arg := range out.Command {
			out.Command[i] = string(f("", "", []byte(arg)))
		}
		out.Request.URI = strings.Join(out.Command, " ")
		out.Response.Body = f("", "", t.Response.Body) // output, plain text
	} else {
		out.Request.URI = uri(t.Request.URI, visit)
		out.Request.Header = m.headers(t.Request.Header, visit)
		out.Request.Body = document(t.Request.Body, t.Request.Header.Get("Content-Type"), visit)
		body, err := decode(t.Response.Body, t.Response.Encoding)
		if err != nil && !t.Response.Truncated {
			return nil, fmt.Errorf("response: %w", err)
		}
		out.Response.Encoding = ""
		out.Response.Body = document(body, t.Response.Type, visit)
	}

	if out.Calls, err = m.calls(t.Calls, visit); err != nil {
		return nil, err
	}
	if out.BackgroundCalls, err = m.calls(t.BackgroundCalls, visit); err != nil {
		return nil, err
	}
	if out.Events, err = events(t.Events, f); err != nil {
		return nil, err
	}
	if out.Background, err = events(t.Background, f); err != nil {
		return nil, err
	}
	out.Exchanges, out.BackgroundExchanges = exchanges(t.Exchanges, f), exchanges(t.BackgroundExchanges, f)
	return &out, nil
}

func (m *masker) calls(list []*tape.Call, visit visitor) ([]*tape.Call, error) {
	out := make([]*tape.Call, len(list))
	for i, c := range list {
		n := *c
		n.URL = uri(c.URL, visit)
		n.RequestBody = document(c.RequestBody, "application/x-www-form-urlencoded", visit)
		if !strings.Contains(string(c.RequestBody), "=") {
			n.RequestBody = document(c.RequestBody, "", visit)
		}
		body, err := decode(c.Body, c.Header.Get("Content-Encoding"))
		if err != nil && c.Error == "" {
			return nil, fmt.Errorf("outbound response: %w", err)
		}
		n.RequestHeader = m.headers(c.RequestHeader, visit)
		n.Header = m.headers(c.Header, visit)
		n.Trailer = m.headers(c.Trailer, visit)
		if isGRPC(c.Header.Get("Content-Type")) {
			text := func(v []byte) []byte { return visit("", v) }
			if n.RequestBody, err = grpcMessages(c.RequestBody, text); err != nil {
				return nil, err
			}
			if n.Body, err = grpcMessages(body, text); err != nil {
				return nil, err
			}
			out[i] = &n
			continue
		}
		n.Body = document(body, c.Header.Get("Content-Type"), visit)
		if !bytes.Equal(n.Body, c.Body) {
			n.Header.Del("Content-Encoding")
			if c.Error == "" {
				n.Header.Del("Content-Length")
			}
		}
		out[i] = &n
	}
	return out, nil
}

// exchanges masks known secrets and patterns only. The result has the same length,
// so length prefixes of the unknown protocol stay valid.
func exchanges(list []*tape.Exchange, f fieldFunc) []*tape.Exchange {
	out := make([]*tape.Exchange, len(list))
	for i, e := range list {
		out[i] = &tape.Exchange{Service: e.Service, Request: f("", "", e.Request), Response: f("", "", e.Response)}
	}
	return out
}

func decode(b []byte, encoding string) ([]byte, error) {
	switch {
	case encoding == "" || encoding == "identity" || len(b) == 0:
		return b, nil
	case encoding != "gzip":
		return nil, fmt.Errorf("cannot mask %s content", encoding)
	}
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	const limit = 256 << 20
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if len(out) > limit {
		return nil, fmt.Errorf("compressed content too large")
	}
	return out, err
}

func (m *masker) headers(h http.Header, visit visitor) http.Header {
	out := h.Clone()
	for name, values := range out {
		for i, v := range values {
			switch name {
			case "Cookie":
				parts := strings.Split(v, ";")
				for j, p := range parts {
					k, v, ok := strings.Cut(p, "=")
					if ok {
						parts[j] = k + "=" + m.cookie(k, v, visit)
					}
				}
				values[i] = strings.Join(parts, ";")
			case "Set-Cookie":
				first, rest, _ := strings.Cut(v, ";")
				k, v, _ := strings.Cut(first, "=")
				values[i] = k + "=" + m.cookie(k, v, visit)
				if rest != "" {
					values[i] += ";" + rest
				}
			case "Authorization", "Proxy-Authorization":
				scheme, credentials, ok := strings.Cut(v, " ")
				if !ok {
					values[i] = string(visit("authorization", []byte(v)))
					continue
				}
				if plain, err := base64.StdEncoding.DecodeString(credentials); err == nil && strings.EqualFold(scheme, "basic") {
					user, pass, _ := bytes.Cut(plain, []byte(":"))
					plain = slices.Concat(visit("", user), []byte(":"), visit("password", pass))
					values[i] = scheme + " " + base64.StdEncoding.EncodeToString(plain)
				} else {
					values[i] = scheme + " " + string(visit("token", []byte(credentials)))
				}
			case "Referer", "Location":
				values[i] = uri(v, visit)
			case "Content-Length", "Content-Type", "Content-Encoding", "Date", "Etag":
			default:
				values[i] = string(visit(name, []byte(v)))
			}
		}
	}
	return out
}

// cookie treats long values as session identifiers whatever they are called.
func (m *masker) cookie(name, v string, visit visitor) string {
	name = strings.TrimSpace(name)
	if len(v) >= 16 && !listed(m.keep, "", name) {
		name = "cookie"
	}
	b := []byte(v)
	return string(rewrite(b, urlUnits(b, false), func(v []byte) []byte { return visit(name, v) }))
}

func events(list []*tape.Event, f fieldFunc) ([]*tape.Event, error) {
	value := func(v []byte) []byte { return cell("", "", v, f) }
	out := make([]*tape.Event, len(list))
	for i, e := range list {
		n := *e
		if e.Op == mongowire.Op {
			if err := mongo(&n, f); err != nil {
				return nil, err
			}
			out[i] = &n
			continue
		}
		if e.Op == resp.Op {
			if err := redis(&n, f); err != nil {
				return nil, err
			}
			out[i] = &n
			continue
		}
		if tape.IsPostgres(e.Op) {
			if err := postgres(&n, f); err != nil {
				return nil, err
			}
			out[i] = &n
			continue
		}
		n.Query = sql(e.Query, mysqlString, true, f)
		n.SQL = string(n.Query)
		if len(e.Long) > 0 {
			return nil, fmt.Errorf("cannot mask streamed statement parameters")
		}
		var err error
		if e.Op == wire.ComStmtExecute {
			if n.Args, err = wire.MapParams(e.Args, e.Params, value); err != nil {
				return nil, err
			}
		}
		if n.Response, err = wire.MapResponse(e.Op, e.Response, func(c wire.Column, v []byte) []byte {
			name := c.Name
			if name == "" {
				name = c.Alias
			}
			return cell(c.Table, name, v, f)
		}, value); err != nil {
			return nil, err
		}
		out[i] = &n
	}
	return out, nil
}

func mongo(e *tape.Event, f fieldFunc) (err error) {
	// The collection is the value of the first field: {"find":"users",...}
	_, table, _ := strings.Cut(tape.MongoTarget(e.Query), " ")
	value := func(name string, v []byte) []byte { return f(table, name, v) }
	var ok bool
	if e.Query, ok = jsonValues(e.Query, value); !ok {
		return fmt.Errorf("cannot decode a MongoDB command")
	}
	e.SQL = string(e.Query)
	e.Response = slices.Clone(e.Response)
	for i, doc := range e.Response {
		if e.Response[i], err = mongowire.Map(doc, value); err != nil {
			return err
		}
	}
	return nil
}

func redis(e *tape.Event, f fieldFunc) (err error) {
	value := func(field string, v []byte) []byte { return cell("", field, v, f) }
	command := e.Query
	if e.Query, err = resp.MapCommand(command, value); err != nil {
		return err
	}
	e.SQL = string(e.Query)
	e.Response = slices.Clone(e.Response)
	for i, b := range e.Response {
		if e.Response[i], err = resp.MapReply(command, b, value); err != nil {
			return err
		}
	}
	return nil
}

func postgres(e *tape.Event, f fieldFunc) (err error) {
	value := func(v []byte) []byte { return cell("", "", v, f) }
	e.Query = sql(e.Query, postgresString, false, f)
	e.SQL = string(e.Query)
	if e.Op == pgwire.Execute {
		if e.Args, err = pgwire.MapArgs(e.Args, value); err != nil {
			return err
		}
	}
	e.Response, err = pgwire.MapResponse(e.Response, func(column string, v []byte) []byte { return cell("", column, v, f) }, value)
	return err
}

// cell masks a database value, looking inside it when it is a JSON document.
func cell(table, name string, v []byte, f fieldFunc) []byte {
	if out, ok := jsonValues(v, func(n string, v []byte) []byte {
		if masked := f("", n, v); !bytes.Equal(masked, v) {
			return masked
		}
		return f(table, name, v)
	}); ok {
		return out
	}
	return f(table, name, v)
}

func sqlEscape(v []byte, backslash bool) []byte {
	if backslash {
		return []byte(strings.NewReplacer(`\`, `\\`, `'`, `\'`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\x00", `\0`).Replace(string(v)))
	}
	return bytes.ReplaceAll(v, []byte("'"), []byte("''"))
}

var (
	mysqlString = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"`)
	// Double quotes enclose names there, and backslashes are only special after E.
	postgresString = regexp.MustCompile(`(?i:\bE)'(?:[^'\\]|\\.|'')*'|'(?:[^']|'')*'`)
	sqlNumber      = regexp.MustCompile(`\b\d{6,}\b`)
)

// sql masks the literals of a statement and leaves everything else alone, since a
// secret may well be spelled like a keyword or a column name.
func sql(q []byte, literal *regexp.Regexp, backslash bool, f fieldFunc) []byte {
	var out []byte
	pos := 0
	between := func(b []byte) {
		out = append(out, sqlNumber.ReplaceAllFunc(b, func(n []byte) []byte { return f("", "", n) })...)
	}
	for _, s := range literal.FindAllIndex(q, -1) {
		between(q[pos:s[0]])
		backslash := backslash
		if c := q[s[0]]; c == 'E' || c == 'e' {
			out = append(out, c)
			s[0]++
			backslash = true
		}
		inner := q[s[0]+1 : s[1]-1]
		out = append(out, q[s[0]])
		var resized []byte // masking shortened escapes inside a JSON document
		masked := rewrite(inner, sqlUnits(inner, backslash), func(v []byte) []byte {
			m := cell("", "", v, f)
			if len(m) != len(v) {
				resized = m
				return v
			}
			return m
		})
		if resized != nil {
			masked = sqlEscape(resized, backslash)
		}
		out = append(out, masked...)
		out = append(out, q[s[0]])
		pos = s[1]
	}
	between(q[pos:])
	return out
}
