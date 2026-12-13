// Package resp reads the Redis protocol, versions 2 and 3.
package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/mustafaomereser/reqtape/internal/quote"
)

// Op is the operation of recorded Redis commands.
const Op = 0x80

const (
	maxBulk  = 512 << 20 // the server's own limit
	maxItems = 1 << 24
	maxDepth = 64
)

var errProtocol = errors.New("malformed Redis message")

func readLine(r *bufio.Reader, raw []byte) (line, all []byte, err error) {
	b, err := r.ReadBytes('\n')
	if err != nil {
		return nil, raw, err
	}
	return bytes.TrimRight(b, "\r\n"), append(raw, b...), nil
}

func readBulk(r *bufio.Reader, raw []byte, n int) (v, all []byte, err error) {
	if n < 0 || n > maxBulk {
		return nil, raw, errProtocol
	}
	start := len(raw)
	raw = append(raw, make([]byte, n+2)...)
	if _, err := io.ReadFull(r, raw[start:]); err != nil {
		return nil, raw, err
	}
	return raw[start : start+n], raw, nil
}

// ReadCommand reads a command and returns its words and the bytes it was sent as.
func ReadCommand(r *bufio.Reader) (args [][]byte, raw []byte, err error) {
	line, raw, err := readLine(r, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(line) == 0 || line[0] != '*' {
		return bytes.Fields(line), raw, nil // typed by a person or a health check
	}
	n, err := strconv.Atoi(string(line[1:]))
	if err != nil || n > maxItems {
		return nil, nil, errProtocol
	}
	for range n {
		if line, raw, err = readLine(r, raw); err != nil {
			return nil, nil, err
		}
		if len(line) < 2 || line[0] != '$' {
			return nil, nil, errProtocol
		}
		size, err := strconv.Atoi(string(line[1:]))
		if err != nil {
			return nil, nil, errProtocol
		}
		var v []byte
		if v, raw, err = readBulk(r, raw, size); err != nil {
			return nil, nil, err
		}
		args = append(args, bytes.Clone(v))
	}
	return args, raw, nil
}

// ReadReply reads one complete reply.
func ReadReply(r *bufio.Reader) ([]byte, error) {
	return readReply(r, nil, 0)
}

func readReply(r *bufio.Reader, raw []byte, depth int) ([]byte, error) {
	line, raw, err := readLine(r, raw)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 || depth > maxDepth {
		return nil, errProtocol
	}
	items := 0
	switch line[0] {
	case '+', '-', ':', ',', '#', '(', '_':
		return raw, nil
	case '$', '=', '!', '*', '~', '>', '%', '|':
		if items, err = strconv.Atoi(string(line[1:])); err != nil || items > maxBulk {
			return nil, errProtocol
		}
	default:
		return nil, errProtocol
	}
	if items < 0 { // null
		return raw, nil
	}
	switch line[0] {
	case '$', '=', '!':
		_, raw, err = readBulk(r, raw, items)
		return raw, err
	case '%':
		items *= 2
	case '|': // attributes precede the actual reply
		items = items*2 + 1
	}
	for range items {
		if raw, err = readReply(r, raw, depth+1); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// Name returns the command in upper case.
func Name(args [][]byte) string {
	if len(args) == 0 {
		return ""
	}
	return strings.ToUpper(string(args[0]))
}

// Format writes a command as readable text, such as `GET "user:1"`. Credentials
// are left out.
func Format(args [][]byte) []byte {
	name := Name(args)
	out := bytes.Map(func(r rune) rune {
		if r <= ' ' || r == '"' || r >= 0x7f {
			return '?' // not a command; would be mistaken for a value
		}
		return r
	}, []byte(name))
	if name == "AUTH" {
		return out
	}
	for i := 1; i < len(args); i++ {
		if name == "HELLO" && strings.EqualFold(string(args[i]), "AUTH") {
			i += 2
			continue
		}
		out = quote.Append(append(out, ' '), args[i])
	}
	return out
}

// Setup reports commands that prepare a connection and do not depend on data.
func Setup(name string) bool {
	switch name {
	case "HELLO", "AUTH", "CLIENT", "SELECT", "PING", "ECHO", "INFO", "COMMAND", "CONFIG", "READONLY", "READWRITE", "QUIT", "RESET", "SCRIPT":
		return true
	}
	return false
}

// Subscribes reports commands after which the server sends messages on its own.
func Subscribes(name string) bool {
	switch name {
	case "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE", "MONITOR", "SYNC", "PSYNC":
		return true
	}
	return false
}

// Assumed returns the usual reply of a command that only changes data, or nil.
func Assumed(name string) []byte {
	switch name {
	case "SET", "SETEX", "PSETEX", "MSET", "HMSET", "RENAME", "LSET", "LTRIM", "FLUSHDB", "FLUSHALL":
		return []byte("+OK\r\n")
	case "SETNX", "MSETNX", "DEL", "UNLINK", "EXPIRE", "PEXPIRE", "EXPIREAT", "PEXPIREAT", "PERSIST", "TOUCH",
		"HSET", "HSETNX", "HDEL", "SADD", "SREM", "ZADD", "ZREM", "LPUSH", "RPUSH", "LREM", "PUBLISH", "SPUBLISH",
		"INCR", "INCRBY", "DECR", "DECRBY", "HINCRBY", "SETBIT", "PFADD", "XACK", "XDEL", "XTRIM",
		"ZREMRANGEBYSCORE", "ZREMRANGEBYRANK":
		return []byte(":1\r\n")
	}
	return nil
}

// Shape reduces a formatted command to the part that identifies what a write
// changes: its name and key, or the script and keys.
func Shape(b []byte) []byte {
	name, _, _ := strings.Cut(string(b), " ")
	var parts [][]byte
	quote.Map(b, func(_ int, v []byte) []byte { parts = append(parts, v); return v })
	n := 1
	if name == "EVAL" || name == "EVALSHA" || name == "FCALL" {
		if len(parts) >= 2 {
			keys, _ := strconv.Atoi(string(parts[1]))
			n = 2 + min(max(0, keys), len(parts)) // the number comes from the app
		}
	}
	out := []byte(name)
	for _, p := range parts[:min(n, len(parts))] {
		out = quote.Append(append(out, ' '), p)
	}
	return out
}

// MapCommand rewrites the values of a formatted command. f gets the name of the
// field a value belongs to, as far as it is known.
func MapCommand(b []byte, f func(field string, v []byte) []byte) ([]byte, error) {
	name, _, _ := strings.Cut(string(b), " ")
	key, previous := "", ""
	return quote.Map(b, func(i int, v []byte) []byte {
		field := ""
		switch name {
		case "HSET", "HMSET", "HSETNX":
			if i >= 2 && i%2 == 0 {
				field = previous
			}
		case "MSET", "MSETNX":
			if i%2 == 1 {
				field = lastPart(previous)
			}
		case "SET", "SETNX", "GETSET":
			if i == 1 {
				field = key
			}
		case "SETEX", "PSETEX":
			if i == 2 {
				field = key
			}
		}
		previous = string(v)
		if i == 0 {
			key = lastPart(previous)
		}
		return f(field, v)
	})
}

// lastPart returns "token" for a key such as "user:5:token".
func lastPart(key string) string { return key[strings.LastIndexAny(key, ":/.")+1:] }

// MapReply rewrites the strings in a reply to the formatted command.
func MapReply(command, reply []byte, f func(field string, v []byte) []byte) ([]byte, error) {
	var args []string
	quote.Map(command, func(_ int, v []byte) []byte { args = append(args, string(v)); return v })
	name, _, _ := strings.Cut(string(command), " ")
	m := &mapper{r: bufio.NewReader(bytes.NewReader(reply)), f: f}
	field := func(int) string { return "" }
	switch name {
	case "GET", "GETSET", "GETDEL", "GETEX":
		if len(args) > 0 {
			m.field = lastPart(args[0])
		}
	case "HGET":
		if len(args) > 1 {
			m.field = args[1]
		}
	case "MGET":
		field = func(i int) string { return lastPart(at(args, i)) }
	case "HMGET":
		field = func(i int) string { return at(args, i+1) }
	case "HGETALL":
		m.pairs = true
	}
	m.names = field
	if err := m.value(0); err != nil {
		return nil, err
	}
	return m.out, nil
}

func at(list []string, i int) string {
	if i < len(list) {
		return list[i]
	}
	return ""
}

type mapper struct {
	r     *bufio.Reader
	f     func(field string, v []byte) []byte
	out   []byte
	field string           // of the next value
	names func(int) string // of the items of the outermost array
	pairs bool             // the outermost array alternates names and values
	last  string           // last string read
}

func (m *mapper) value(depth int) error {
	line, _, err := readLine(m.r, nil)
	if err != nil {
		return err
	}
	if len(line) == 0 || depth > maxDepth {
		return errProtocol
	}
	switch line[0] {
	case '+', '-': // a status or an error, never the value itself
		m.out = append(append(append(m.out, line[0]), m.f("", line[1:])...), "\r\n"...)
		return nil
	case ':', ',', '#', '(', '_':
		m.out = append(append(m.out, line...), "\r\n"...)
		return nil
	}
	n, err := strconv.Atoi(string(line[1:]))
	if err != nil {
		return errProtocol
	}
	if n < 0 {
		m.out = append(append(m.out, line...), "\r\n"...)
		return nil
	}
	switch line[0] {
	case '$', '=', '!':
		v, _, err := readBulk(m.r, nil, n)
		if err != nil {
			return err
		}
		m.last = string(v)
		v = m.f(m.field, v)
		m.out = append(m.out, fmt.Sprintf("%c%d\r\n", line[0], len(v))...)
		m.out = append(append(m.out, v...), "\r\n"...)
		return nil
	}
	m.out = append(append(m.out, line...), "\r\n"...)
	items, pairs := n, m.pairs && depth == 0
	switch line[0] {
	case '%':
		items, pairs = n*2, true
	case '|':
		items = n*2 + 1
	}
	for i := range items {
		m.field = ""
		if pairs && i%2 == 1 {
			m.field = m.last
		} else if depth == 0 && !pairs {
			m.field = m.names(i)
		}
		if err := m.value(depth + 1); err != nil {
			return err
		}
	}
	return nil
}

// Confirms returns the command, in upper case, that a reply of a subscribed
// connection confirms, such as UNSUBSCRIBE, or "" for a message.
func Confirms(reply []byte) string {
	v, err := parse(bufio.NewReader(bytes.NewReader(reply)), 0)
	list, _ := v.([]any)
	if err != nil || len(list) == 0 {
		return ""
	}
	kind, _ := list[0].(string)
	switch kind = strings.ToUpper(kind); kind {
	case "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE", "SUNSUBSCRIBE":
		return kind
	}
	return ""
}
