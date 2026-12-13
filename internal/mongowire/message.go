package mongowire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Op is the operation of recorded MongoDB commands.
const Op = 0x81

const (
	opReply = 1
	opQuery = 2004 // only used to open a connection
	opMsg   = 2013

	flagChecksum = 1 << 0
	flagMore     = 1 << 1  // no answer wanted, or more answers follow
	flagExhaust  = 1 << 16 // the client accepts several answers
)

const maxMessage = 48_000_000 + 16<<10

// ErrProtocol is returned for messages that cannot be decoded.
var ErrProtocol = errors.New("malformed MongoDB message")

// Message is a command or an answer to one.
type Message struct {
	ID, To int32
	Doc    []byte
	Raw    []byte // as it arrived, but asking for a single answer
	Silent bool   // the client does not want an answer
	legacy bool   // sent or to be answered in the format older than OP_MSG
}

func Read(r io.Reader) (*Message, error) {
	var head [16]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := int32(binary.LittleEndian.Uint32(head[:]))
	if n < 21 || n > maxMessage {
		return nil, ErrProtocol
	}
	raw := append(head[:], make([]byte, n-16)...)
	if _, err := io.ReadFull(r, raw[16:]); err != nil {
		return nil, err
	}
	b := raw[16:]
	m := &Message{ID: int32(binary.LittleEndian.Uint32(raw[4:])), To: int32(binary.LittleEndian.Uint32(raw[8:])), Raw: raw}
	switch code := binary.LittleEndian.Uint32(raw[12:]); code {
	case opMsg:
		flags := binary.LittleEndian.Uint32(b)
		m.Silent = flags&flagMore != 0
		if flags&flagChecksum == 0 { // a checksum would cover the flags
			binary.LittleEndian.PutUint32(b, flags&^flagExhaust)
		}
		if b = b[4:]; flags&flagChecksum != 0 {
			if len(b) < 4 {
				return nil, ErrProtocol
			}
			b = b[:len(b)-4]
		}
		return m, m.sections(b)
	case opQuery: // flags, collection, two numbers, document
		m.legacy = true
		_, rest, err := cstring(b[4:])
		if err != nil || len(rest) < 12 {
			return nil, ErrProtocol
		}
		rest = rest[8:]
		size, err := valueSize(kindDocument, rest)
		if err != nil {
			return nil, err
		}
		m.Doc = rest[:size]
		return m, nil
	case opReply: // flags, cursor, two numbers, documents
		m.legacy = true
		if len(b) < 25 {
			return nil, ErrProtocol
		}
		m.Doc = b[20:]
		return m, nil
	default:
		return nil, fmt.Errorf("%w: type %d", ErrProtocol, code)
	}
}

// sections folds document sequences into the command, where they belong.
func (m *Message) sections(b []byte) error {
	var extra []Element
	for len(b) > 0 {
		kind := b[0]
		b = b[1:]
		size, err := valueSize(kindDocument, b)
		if err != nil {
			return err
		}
		part := b[:size]
		b = b[size:]
		switch kind {
		case 0:
			m.Doc = part
		case 1:
			name, rest, err := cstring(part[4:])
			if err != nil {
				return err
			}
			var docs [][]byte
			for len(rest) > 0 {
				n, err := valueSize(kindDocument, rest)
				if err != nil {
					return err
				}
				docs = append(docs, rest[:n])
				rest = rest[n:]
			}
			extra = append(extra, Array(name, docs))
		default:
			return ErrProtocol
		}
	}
	if m.Doc == nil {
		return ErrProtocol
	}
	if len(extra) > 0 {
		list, err := Elements(m.Doc)
		if err != nil {
			return err
		}
		// Right after the command itself; the rest is order independent.
		m.Doc = Document(slices.Insert(list, min(1, len(list)), extra...)...)
	}
	return nil
}

// Write sends an answer in the format of the command.
func Write(w io.Writer, m *Message) error {
	var body []byte
	code := uint32(opMsg)
	if m.legacy {
		code = opReply
		body = make([]byte, 20)
		body[0] = 8  // AwaitCapable, always set
		body[16] = 1 // number of documents
	} else {
		body = make([]byte, 5) // flags and the type of the only section
		if m.Silent {
			body[0] = flagMore
		}
	}
	out := make([]byte, 16, 16+len(body)+len(m.Doc))
	binary.LittleEndian.PutUint32(out, uint32(16+len(body)+len(m.Doc)))
	binary.LittleEndian.PutUint32(out[4:], uint32(m.ID))
	binary.LittleEndian.PutUint32(out[8:], uint32(m.To))
	binary.LittleEndian.PutUint32(out[12:], code)
	_, err := w.Write(append(append(out, body...), m.Doc...))
	return err
}

// Answer builds the reply to m.
func (m *Message) Answer(id int32, doc []byte) *Message {
	return &Message{ID: id, To: m.ID, Doc: doc, legacy: m.legacy}
}

// Name returns the command, which is the first field.
func (m *Message) Name() string {
	if list, err := Elements(m.Doc); err == nil && len(list) > 0 {
		return list[0].Name
	}
	return ""
}

// Handshake reports the commands that open or watch a connection.
func Handshake(name string) bool {
	return strings.EqualFold(name, "hello") || strings.EqualFold(name, "isMaster")
}

// Login reports commands that carry credentials or derived values.
func Login(name string) bool {
	switch name {
	case "saslStart", "saslContinue", "authenticate", "logout", "getnonce":
		return true
	}
	return false
}

// Format renders a command for matching, without what changes on every run:
// session, cluster time and transaction number.
func (m *Message) Format() ([]byte, error) {
	doc, err := Without(m.Doc, "lsid", "$clusterTime", "txnNumber", "recoveryToken", "comment")
	if err != nil {
		return nil, err
	}
	return JSON(doc)
}

// clusterFields make a driver connect to the members of a replica set directly,
// past reqtape.
var clusterFields = []string{"setName", "setVersion", "hosts", "passives", "arbiters", "primary", "me", "tags",
	"electionId", "lastWrite", "topologyVersion", "secondary", "isreplicaset", "compression"}

// Single rewrites the answer to a handshake so that the driver talks to this
// address only. A member of a replica set is presented as a mongos, which supports
// the same transactions.
func Single(doc []byte) ([]byte, error) {
	list, err := Elements(doc)
	if err != nil {
		return nil, err
	}
	member := slices.ContainsFunc(list, func(e Element) bool { return e.Name == "setName" })
	list = slices.DeleteFunc(list, func(e Element) bool { return slices.Contains(clusterFields, e.Name) })
	if member {
		list = append(list, String("msg", "isdbgrid"))
	}
	return Document(list...), nil
}

// Outside returns the command as if it did not belong to a transaction.
func (m *Message) Outside() (*Message, error) {
	doc, err := Without(m.Doc, "autocommit", "startTransaction", "txnNumber")
	if err != nil {
		return nil, err
	}
	out := &Message{ID: m.ID, Doc: doc, Silent: m.Silent}
	var raw bytes.Buffer
	if err := Write(&raw, out); err != nil {
		return nil, err
	}
	out.Raw = raw.Bytes()
	return out, nil
}

// AskPrimary asks a member of a replica set whether it is the primary, and
// which member is, if it knows. hello needs no login.
func AskPrimary(conn io.ReadWriter) (primary bool, known string, err error) {
	if err := Write(conn, &Message{ID: 1, Doc: Document(Int("hello", 1), String("$db", "admin"))}); err != nil {
		return false, "", err
	}
	m, err := Read(conn)
	if err != nil {
		return false, "", err
	}
	list, err := Elements(m.Doc)
	if err != nil {
		return false, "", err
	}
	for _, e := range list {
		switch e.Name {
		case "isWritablePrimary", "ismaster":
			primary = primary || e.Number() != 0
		case "primary":
			known = e.Text()
		}
	}
	return primary, known, nil
}
