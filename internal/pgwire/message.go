// Package pgwire reads and writes the parts of the PostgreSQL protocol (version 3)
// that reqtape needs.
package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Message types sent by the client. Query, Parse, Describe and Execute are also
// used as the operation of recorded events. 'D' and 'E' mean something else when
// the server sends them.
const (
	Query    = 'Q'
	Parse    = 'P'
	Bind     = 'B'
	Describe = 'D'
	Execute  = 'E'
	Close    = 'C'
	Flush    = 'H'
	Sync     = 'S'
	Quit     = 'X'
	CopyData = 'd'
	CopyDone = 'c'
	CopyFail = 'f'
)

// Message types sent by the server.
const (
	Authentication  = 'R'
	ParameterStatus = 'S'
	Ready           = 'Z'
	RowDescription  = 'T'
	NoData          = 'n'
	ParameterTypes  = 't'
	DataRow         = 'D'
	Complete        = 'C'
	EmptyQuery      = 'I'
	Suspended       = 's'
	ErrorResponse   = 'E'
	Notice          = 'N'
	Notification    = 'A'
	ParseComplete   = '1'
	BindComplete    = '2'
	CloseComplete   = '3'
	CopyIn          = 'G'
	CopyOut         = 'H'
	CopyBoth        = 'W'
)

// Codes sent in place of a protocol version.
const (
	CancelRequest = 80877102
	SSLRequest    = 80877103
	GSSRequest    = 80877104
)

const maxMessage = 1 << 30

// Message is a message without its length: the type byte followed by the payload.
type Message []byte

func (m Message) Type() byte              { return m[0] }
func (m Message) Body() []byte            { return m[1:] }
func New(kind byte, body ...byte) Message { return append(Message{kind}, body...) }

func Read(r io.Reader) (Message, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n < 4 || n > maxMessage {
		return nil, fmt.Errorf("invalid message length %d", n)
	}
	m := make(Message, n-3)
	m[0] = head[0]
	_, err := io.ReadFull(r, m[1:])
	return m, err
}

// Write sends m; w is usually buffered.
func Write(w io.Writer, m Message) error {
	head := binary.BigEndian.AppendUint32([]byte{m[0]}, uint32(len(m)+3))
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := w.Write(m[1:])
	return err
}

// ReadStartup reads the first message of a connection, which has no type.
func ReadStartup(r *bufio.Reader) (code uint32, raw []byte, err error) {
	head := make([]byte, 8)
	if _, err := io.ReadFull(r, head); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head)
	if n < 8 || n > 10000 { // the server's own limit
		return 0, nil, fmt.Errorf("invalid startup message")
	}
	raw = append(head, make([]byte, n-8)...)
	_, err = io.ReadFull(r, raw[8:])
	return binary.BigEndian.Uint32(head[4:]), raw, err
}

// Fail builds an error message.
func Fail(code, text string) Message {
	return New(ErrorResponse, []byte("SERROR\x00VERROR\x00C"+code+"\x00M"+text+"\x00\x00")...)
}

// reader takes fields off a payload. After a failure everything is zero and bad is set.
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) bytes(n int) []byte {
	if r.bad || n < 0 || n > len(r.b) {
		r.bad = true
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) int16() int {
	if b := r.bytes(2); b != nil {
		return int(binary.BigEndian.Uint16(b))
	}
	return 0
}

func (r *reader) int32() int {
	if b := r.bytes(4); b != nil {
		return int(int32(binary.BigEndian.Uint32(b)))
	}
	return 0
}

func (r *reader) string() string {
	if r.bad {
		return ""
	}
	for i, c := range r.b {
		if c == 0 {
			return string(r.bytes(i + 1)[:i])
		}
	}
	r.bad = true
	return ""
}

// value reads a length and that many bytes; nil is NULL.
func (r *reader) value() []byte {
	n := r.int32()
	if n == -1 {
		return nil
	}
	if v := r.bytes(n); v != nil {
		return v
	}
	return []byte{}
}

func appendValue(out, v []byte) []byte {
	if v == nil {
		return append(out, 0xff, 0xff, 0xff, 0xff)
	}
	return append(binary.BigEndian.AppendUint32(out, uint32(len(v))), v...)
}

// Setting decodes a ParameterStatus message.
func Setting(m Message) (name, value string) {
	r := &reader{b: m.Body()}
	return r.string(), r.string()
}

// WantTLS is the message that asks a server to switch to TLS.
func WantTLS() []byte {
	return binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 8), SSLRequest)
}

// WithoutChannelBinding removes the login method that ties a password to the TLS
// connection. The client has another connection than the server.
func WithoutChannelBinding(m Message) Message {
	if m.Type() != Authentication || len(m) < 5 || binary.BigEndian.Uint32(m[1:]) != 10 {
		return m
	}
	return bytes.Replace(m, []byte("SCRAM-SHA-256-PLUS\x00"), nil, 1)
}

// WriteTag returns the completion tag of a write that changed one row.
func WriteTag(keyword string) string {
	if keyword == "INSERT" {
		return "INSERT 0 1"
	}
	return keyword + " 1"
}
