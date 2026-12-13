package mask

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"strings"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

func field(n int, v []byte) []byte {
	b := binary.AppendUvarint(nil, uint64(n<<3|2))
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

func frame(msg []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
}

func TestGRPC(t *testing.T) {
	inner := join(field(1, []byte("grace@example.com")), []byte{0x10, 0x96, 0x01}, field(2, []byte("Grace Hopper"))) // with a number
	reply := frame(join(field(1, inner), field(3, []byte("ok")), []byte{0x1d, 1, 2, 3, 4}))
	request := frame(field(1, []byte("token-0123456789abcdef")))
	in := &tape.Tape{
		Request: tape.Request{Method: "POST", URI: "/", Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"name":"Grace Hopper","token":"token-0123456789abcdef"}`)},
		Response: tape.Response{Status: 500},
		Calls: []*tape.Call{{Method: "POST", URL: "https://api.test/users.Users/Get", RequestBody: request, Status: 200,
			Header: http.Header{"Content-Type": {"application/grpc"}}, Body: reply,
			Trailer: http.Header{"Grpc-Status": {"5"}, "Grpc-Message": {"no user grace@example.com"}}}},
	}
	out, err := Tape(in, []string{"name"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := out.Calls[0]
	all := string(c.Body) + string(c.RequestBody) + strings.Join(c.Trailer["Grpc-Message"], "")
	for _, leak := range []string{"grace@", "Grace Hopper", "0123456789abcdef"} {
		if strings.Contains(all, leak) {
			t.Errorf("%q leaked: %q", leak, all)
		}
	}
	if len(c.Body) != len(reply) || len(c.RequestBody) != len(request) || !bytes.Contains(c.Body, []byte("ok")) {
		t.Errorf("messages were damaged: %q", c.Body)
	}
	if !protobuf(bytes.Clone(c.Body[5:]), func(v []byte) []byte { return v }, 0) {
		t.Error("the masked reply is no longer a valid message")
	}
	if c.Trailer.Get("Grpc-Status") != "5" {
		t.Errorf("status trailer: %v", c.Trailer)
	}

	compressed := frame([]byte("x"))
	compressed[0] = 1
	in.Calls[0].Body = compressed
	if _, err := Tape(in, nil, nil); err == nil {
		t.Error("a compressed message must not be stored unmasked")
	}
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
