package resp

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

func words(s ...string) [][]byte {
	var out [][]byte
	for _, w := range s {
		out = append(out, []byte(w))
	}
	return out
}

func TestReadCommand(t *testing.T) {
	const in = "*2\r\n$3\r\nget\r\n$3\r\na\r\n\r\nPING x\r\n"
	r := bufio.NewReader(strings.NewReader(in))
	args, raw, err := ReadCommand(r)
	if err != nil || string(Format(args)) != `GET "a\r\n"` || string(raw) != in[:len(in)-8] {
		t.Errorf("%s %q %v", Format(args), raw, err)
	}
	if args, _, err = ReadCommand(r); err != nil || string(Format(args)) != `PING "x"` {
		t.Errorf("%s %v", Format(args), err)
	}
	for _, bad := range []string{"*1\r\n$-5\r\n", "*1\r\n:1\r\n", "*x\r\n", "*1\r\n$9\r\nab"} {
		if _, _, err := ReadCommand(bufio.NewReader(strings.NewReader(bad))); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestReadReply(t *testing.T) {
	all := []string{"+OK\r\n", "$-1\r\n", "$2\r\n\r\n\r\n", "*2\r\n:1\r\n*1\r\n$1\r\na\r\n", "%1\r\n+a\r\n#t\r\n", "|1\r\n+k\r\n+v\r\n:5\r\n", "*-1\r\n", "_\r\n"}
	r := bufio.NewReader(strings.NewReader(strings.Join(all, "")))
	for _, want := range all {
		if got, err := ReadReply(r); err != nil || string(got) != want {
			t.Errorf("got %q, want %q: %v", got, want, err)
		}
	}
	if _, err := ReadReply(bufio.NewReader(strings.NewReader(strings.Repeat("*1\r\n", 1000)))); err == nil {
		t.Error("endless nesting was accepted")
	}
}

func TestFormatHidesCredentials(t *testing.T) {
	for _, c := range []struct {
		args [][]byte
		want string
	}{
		{words("auth", "user", "secret"), "AUTH"},
		{words("HELLO", "3", "AUTH", "user", "secret", "SETNAME", "x"), `HELLO "3" "SETNAME" "x"`},
	} {
		if got := string(Format(c.args)); got != c.want {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

func TestShape(t *testing.T) {
	for in, want := range map[string]string{
		`SET "a b" "1" "NX"`:            `SET "a b"`,
		`EVALSHA "f00" "1" "lock" "t1"`: `EVALSHA "f00" "1" "lock"`,
		`DEL`:                           `DEL`,
	} {
		if got := string(Shape([]byte(in))); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

// Everything that belongs to a field called "secret" is put in upper case.
func TestMap(t *testing.T) {
	f := func(field string, v []byte) []byte {
		if field == "secret" {
			return bytes.ToUpper(v)
		}
		return v
	}
	for _, c := range []struct{ command, reply, wantCommand, wantReply string }{
		{`HSET "k" "secret" "x" "b" "y"`, ":1\r\n", `HSET "k" "secret" "X" "b" "y"`, ":1\r\n"},
		{`SET "u:1:secret" "x"`, "+ok\r\n", `SET "u:1:secret" "X"`, "+ok\r\n"},
		{`HGETALL "k"`, "*4\r\n$6\r\nsecret\r\n$1\r\nx\r\n$1\r\nb\r\n$1\r\ny\r\n", `HGETALL "k"`, "*4\r\n$6\r\nsecret\r\n$1\r\nX\r\n$1\r\nb\r\n$1\r\ny\r\n"},
		{`HGETALL "k"`, "%1\r\n$6\r\nsecret\r\n$1\r\nx\r\n", `HGETALL "k"`, "%1\r\n$6\r\nsecret\r\n$1\r\nX\r\n"},
		{`HMGET "k" "a" "secret"`, "*2\r\n$1\r\nx\r\n$1\r\nx\r\n", `HMGET "k" "a" "secret"`, "*2\r\n$1\r\nx\r\n$1\r\nX\r\n"},
		{`GET "secret"`, "+queued\r\n", `GET "secret"`, "+queued\r\n"},
	} {
		command, err := MapCommand([]byte(c.command), f)
		if err != nil || string(command) != c.wantCommand {
			t.Errorf("got %s, want %s: %v", command, c.wantCommand, err)
		}
		reply, err := MapReply([]byte(c.command), []byte(c.reply), f)
		if err != nil || string(reply) != c.wantReply {
			t.Errorf("%s: got %q, want %q: %v", c.command, reply, c.wantReply, err)
		}
	}
}
