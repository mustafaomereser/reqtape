// Package fuzz feeds damaged data to everything that decodes network traffic. A
// panic there would stop the recorder, and the site with it.
//
//	go test -fuzz FuzzMySQL ./internal/fuzz
package fuzz

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/mask"
	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/view"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

func same(b []byte) []byte { return b }

func FuzzMySQL(f *testing.F) {
	f.Add([]byte("\x01\x00\x00\x00\x03\x05\x00\x00\x01\x17\x01\x00\x00\x00"), []byte{0, 1, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0}, byte(wire.ComQuery))
	f.Add(wire.Greeting("8.0.0"), []byte("\x01\x00\x00\x01\x01\x05\x00\x00\x02\xfe\x00\x00\x02\x00"), byte(wire.ComStmtExecute))
	f.Fuzz(func(t *testing.T, sent, received []byte, op byte) {
		s := wire.NewSession()
		s.Prepared([]byte("SELECT ?, ?"), [][]byte{received})
		for part := range bytes.SplitSeq(sent, []byte{0xaa}) {
			if len(part) == 0 {
				continue
			}
			c := s.Decode(part)
			wire.MapParams(c.Args, c.Params, same)
			wire.ParamTexts(c.Args, c.Params)
			wire.WithoutTimes(c.Args, c.Params)
			tape.CanAssume(c)
		}
		greeting := bytes.Clone(sent)
		wire.OffersTLS(greeting)
		if _, err := wire.RestrictGreeting(greeting); err == nil {
			wire.Nonce(greeting)
		}
		if hello := bytes.Clone(sent); wire.RestrictClient(hello) == nil {
			wire.WithTLS(hello)
		}
		var response [][]byte
		err := wire.ReadResponse(bufio.NewReader(bytes.NewReader(received)), op, func(p wire.Packet) error {
			response = append(response, p.Payload)
			return nil
		})
		wire.Status(response, 0)
		if err != nil {
			return
		}
		wire.MapResponse(op, response, func(_ wire.Column, v []byte) []byte { return v }, same)
	})
}

func FuzzPostgres(f *testing.F) {
	parse := append([]byte{pgwire.Parse, 0, 0, 0, 17}, "\x00SELECT $1\x00\x00\x00"...)
	bind := []byte{pgwire.Bind, 0, 0, 0, 17, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1, '7', 0, 0}
	f.Add(append(parse, bind...))
	f.Add([]byte("\x00\x00\x00\x08\x04\xd2\x16\x2f"))
	f.Fuzz(func(t *testing.T, data []byte) {
		pgwire.ReadStartup(bufio.NewReader(bytes.NewReader(data)))
		s, r := pgwire.NewSession(), bytes.NewReader(data)
		var all [][]byte
		for {
			m, err := pgwire.Read(r)
			if err != nil {
				break
			}
			all = append(all, m)
			pgwire.Setting(m)
			pgwire.WithoutChannelBinding(m)
			if st, err := s.Parse(m); err == nil && st != nil {
				st.Described([]pgwire.Message{m})
			}
			if p, err := s.Bind(m); err == nil && p != nil && p.Stmt != nil {
				pgwire.MapArgs(p.Args(0), same)
				p.Fields()
				p.Formatted(m)
			}
			s.Describe(m)
			s.Execute(m)
			s.Close(m)
		}
		pgwire.MapResponse(all, func(_ string, v []byte) []byte { return v }, same)
	})
}

func FuzzRedis(f *testing.F) {
	f.Add([]byte("*2\r\n$4\r\nHGET\r\n$1\r\na\r\n"), []byte("*2\r\n$1\r\na\r\n%1\r\n+b\r\n:5\r\n"))
	f.Add([]byte("PING\r\n"), []byte("_\r\n"))
	f.Add([]byte("EVAL x 9223372036854775807 a\r\n"), []byte("_\r\n"))
	f.Fuzz(func(t *testing.T, sent, received []byte) {
		args, _, err := resp.ReadCommand(bufio.NewReader(bytes.NewReader(sent)))
		if err != nil {
			return
		}
		command := resp.Format(args)
		resp.Shape(command)
		field := func(_ string, v []byte) []byte { return v }
		if again, err := resp.MapCommand(command, field); err != nil || !bytes.Equal(again, command) {
			t.Errorf("command: %q, then %q: %v", command, again, err)
		}
		reply, err := resp.ReadReply(bufio.NewReader(bytes.NewReader(received)))
		if err != nil {
			return
		}
		resp.MapReply(command, reply, field)
	})
}

func FuzzMongo(f *testing.F) {
	var message bytes.Buffer
	mongowire.Write(&message, &mongowire.Message{ID: 1, Doc: mongowire.Document(mongowire.String("find", "a"), mongowire.Array("x", [][]byte{mongowire.Document()}))})
	f.Add(message.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		if m, err := mongowire.Read(bytes.NewReader(data)); err == nil {
			mongowire.Handshake(m.Name())
			m.Format()
			mongowire.Single(m.Doc)
			m.Outside()
			mongowire.Write(io.Discard, m.Answer(2, m.Doc))
		}
		text, err := mongowire.JSON(data)
		if err != nil {
			return
		}
		mapped, err := mongowire.Map(data, func(_ string, v []byte) []byte { return v })
		if err != nil {
			t.Fatalf("readable, but not for masking: %s: %v", text, err)
		}
		if again, err := mongowire.JSON(mapped); err != nil || !bytes.Equal(again, text) {
			t.Errorf("%s became %s: %v", text, again, err)
		}
	})
}

// Whatever was recorded, masking and showing it must not fail badly.
func FuzzMask(f *testing.F) {
	ops := []byte{wire.ComQuery, wire.ComStmtPrepare, wire.ComStmtExecute, pgwire.Query, pgwire.Execute, resp.Op, mongowire.Op}
	f.Add([]byte(`{"email":"a@b.co","password":"xİ"}`), []byte{0xff, 1, 2, '#'}, "/a?email=%zz&token=1", "application/json", 2, byte(0))
	f.Add([]byte(`SET "a" "password=hunter2"`), []byte("$1\r\na\r\n"), "/", "application/x-www-form-urlencoded", 0, byte(5))
	f.Add([]byte("--x\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nhunter2\r\n--x--"), []byte{}, "//", "multipart/form-data; boundary=x", 1, byte(6))
	f.Fuzz(func(t *testing.T, a, b []byte, uri, kind string, n int, op byte) {
		n &= 0xff
		e := &tape.Event{Op: ops[int(op)%len(ops)], Query: a, SQL: string(a), Args: b, Params: n, Response: [][]byte{b, a}}
		in := &tape.Tape{
			Request:   tape.Request{Method: "POST", URI: uri, Header: http.Header{"Content-Type": {kind}, "Cookie": {string(a)}}, Body: a},
			Response:  tape.Response{Status: 500, Type: kind, Body: b},
			Events:    []*tape.Event{e},
			Calls:     []*tape.Call{{Method: "GET", URL: uri, RequestBody: b, Header: http.Header{"Content-Type": {kind}}, Body: a}},
			Exchanges: []*tape.Exchange{{Service: "x", Request: a, Response: b}},
		}
		out, err := mask.Tape(in, nil, nil)
		if err != nil {
			out = in
		}
		view.Print(io.Discard, out)
		m := tape.NewMatcher(out.Events, nil)
		m.Next(wire.Command{Op: e.Op, Query: b, Args: a, Params: n})
	})
}

// Masking gRPC messages decodes protobuf without a schema.
func FuzzGRPC(f *testing.F) {
	f.Add([]byte("\x00\x00\x00\x00\x13\x0a\x11ada@example.com\x10\x01"), []byte("\x00\x00\x00\x00\x02\x12\x00"))
	f.Fuzz(func(t *testing.T, reply, request []byte) {
		in := &tape.Tape{Response: tape.Response{Status: 500}, Calls: []*tape.Call{{Method: "POST", URL: "https://x/a.B/C",
			RequestBody: request, Status: 200, Header: http.Header{"Content-Type": {"application/grpc"}}, Body: reply}}}
		out, err := mask.Tape(in, nil, nil)
		if err == nil && (len(out.Calls[0].Body) != len(reply) || len(out.Calls[0].RequestBody) != len(request)) {
			t.Errorf("lengths changed: %q became %q", reply, out.Calls[0].Body)
		}
	})
}

// Redis Cluster layouts and subscription replies come from servers.
func FuzzRedisReplies(f *testing.F) {
	f.Add([]byte("*1\r\n*3\r\n:0\r\n:16383\r\n*2\r\n$9\r\n127.0.0.1\r\n:7000\r\n"))
	f.Add([]byte("*3\r\n$9\r\nsubscribe\r\n$4\r\njobs\r\n:1\r\n"))
	f.Add([]byte(">3\r\n$7\r\nmessage\r\n$4\r\njobs\r\n$2\r\nhi\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		resp.ParseSlots(b, "127.0.0.1")
		resp.Confirms(b)
		resp.KeyIndex(bytes.Fields(b))
		resp.Slot(b)
	})
}
