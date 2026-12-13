// Package mongowire reads and writes the parts of the MongoDB protocol that reqtape
// needs.
package mongowire

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

// Element is one field of a BSON document. Value is encoded as on the wire.
type Element struct {
	Kind  byte
	Name  string
	Value []byte
}

// Types of BSON values.
const (
	kindDouble   = 0x01
	kindString   = 0x02
	kindDocument = 0x03
	kindArray    = 0x04
	kindBinary   = 0x05
	kindObjectID = 0x07
	kindBool     = 0x08
	kindDate     = 0x09
	kindNull     = 0x0a
	kindInt32    = 0x10
	kindInt64    = 0x12
)

const maxDepth = 200

var errBSON = fmt.Errorf("%w: malformed BSON", ErrProtocol)

func cstring(b []byte) (string, []byte, error) {
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return "", nil, errBSON
	}
	return string(b[:i]), b[i+1:], nil
}

// valueSize returns the encoded size of a value at the beginning of b.
func valueSize(kind byte, b []byte) (int, error) {
	length := func(extra int) (int, error) {
		if len(b) < 4 {
			return 0, errBSON
		}
		n := int64(int32(binary.LittleEndian.Uint32(b))) + int64(extra)
		if n < int64(extra) || n < 4 || n > int64(len(b)) {
			return 0, errBSON
		}
		return int(n), nil
	}
	size := 0
	switch kind {
	case kindDouble, kindDate, 0x11, kindInt64:
		size = 8
	case kindString, 0x0d, 0x0e:
		if n, err := length(4); err != nil || n > 4 { // even "" ends with a zero byte
			return n, err
		}
		return 0, errBSON
	case kindDocument, kindArray, 0x0f:
		return length(0)
	case kindBinary:
		return length(5)
	case 0x06, kindNull, 0x7f, 0xff:
	case kindObjectID:
		size = 12
	case kindBool:
		size = 1
	case 0x0b: // regular expression: pattern and options
		_, rest, err := cstring(b)
		if err != nil {
			return 0, err
		}
		if _, rest, err = cstring(rest); err != nil {
			return 0, err
		}
		return len(b) - len(rest), nil
	case 0x0c: // DBPointer
		return length(16)
	case kindInt32:
		size = 4
	case 0x13:
		size = 16
	default:
		return 0, fmt.Errorf("%w: type 0x%02x", errBSON, kind)
	}
	if len(b) < size {
		return 0, errBSON
	}
	return size, nil
}

// Elements splits a document into its fields.
func Elements(doc []byte) ([]Element, error) {
	if len(doc) < 5 || int(binary.LittleEndian.Uint32(doc)) != len(doc) || doc[len(doc)-1] != 0 {
		return nil, errBSON
	}
	var out []Element
	for b := doc[4 : len(doc)-1]; len(b) > 0; {
		kind := b[0]
		name, rest, err := cstring(b[1:])
		if err != nil {
			return nil, err
		}
		n, err := valueSize(kind, rest)
		if err != nil {
			return nil, err
		}
		out = append(out, Element{kind, name, rest[:n]})
		b = rest[n:]
	}
	return out, nil
}

// Document is the opposite of Elements.
func Document(list ...Element) []byte {
	out := make([]byte, 4)
	for _, e := range list {
		out = append(append(append(out, e.Kind), e.Name...), 0)
		out = append(out, e.Value...)
	}
	out = append(out, 0)
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	return out
}

func String(name, v string) Element {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(v)+1))
	return Element{kindString, name, append(append(b, v...), 0)}
}

func Int(name string, v int) Element {
	return Element{kindInt32, name, binary.LittleEndian.AppendUint32(nil, uint32(v))}
}

func Double(name string, v float64) Element {
	return Element{kindDouble, name, binary.LittleEndian.AppendUint64(nil, math.Float64bits(v))}
}

func Bool(name string, v bool) Element {
	if v {
		return Element{kindBool, name, []byte{1}}
	}
	return Element{kindBool, name, []byte{0}}
}

func Date(name string, t time.Time) Element {
	return Element{kindDate, name, binary.LittleEndian.AppendUint64(nil, uint64(t.UnixMilli()))}
}

func Nested(name string, list ...Element) Element {
	return Element{kindDocument, name, Document(list...)}
}

func Array(name string, docs [][]byte) Element {
	list := make([]Element, len(docs))
	for i, d := range docs {
		list[i] = Element{kindDocument, strconv.Itoa(i), d}
	}
	return Element{kindArray, name, Document(list...)}
}

// Without returns a document without the named fields.
func Without(doc []byte, names ...string) ([]byte, error) {
	list, err := Elements(doc)
	if err != nil {
		return nil, err
	}
	return Document(slices.DeleteFunc(list, func(e Element) bool { return slices.Contains(names, e.Name) })...), nil
}

// Number returns a numeric field, or 0.
func (e Element) Number() int64 {
	switch e.Kind {
	case kindInt32:
		return int64(int32(binary.LittleEndian.Uint32(e.Value)))
	case kindInt64, kindDate:
		return int64(binary.LittleEndian.Uint64(e.Value))
	case kindDouble:
		return int64(math.Float64frombits(binary.LittleEndian.Uint64(e.Value)))
	case kindBool:
		return int64(e.Value[0])
	}
	return 0
}

// Text returns a string field, or "".
func (e Element) Text() string {
	if e.Kind == kindString && len(e.Value) > 4 {
		return string(e.Value[4 : len(e.Value)-1])
	}
	return ""
}

// JSON renders a document as extended JSON. Numbers of different types that are
// equal look the same.
func JSON(doc []byte) ([]byte, error) { return appendJSON(nil, kindDocument, doc, 0) }

func quoted(out []byte, s string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return append(out, bytes.TrimRight(b.Bytes(), "\n")...)
}

func appendJSON(out []byte, kind byte, v []byte, depth int) ([]byte, error) {
	if depth > maxDepth {
		return nil, errBSON
	}
	special := func(name, value string) []byte {
		return append(quoted(append(out, `{"`+name+`":`...), value), '}')
	}
	switch kind {
	case kindDocument, kindArray:
		list, err := Elements(v)
		if err != nil {
			return nil, err
		}
		open, end := byte('{'), byte('}')
		if kind == kindArray {
			open, end = '[', ']'
		}
		out = append(out, open)
		for i, e := range list {
			if i > 0 {
				out = append(out, ',')
			}
			if kind == kindDocument {
				out = append(quoted(out, e.Name), ':')
			}
			if out, err = appendJSON(out, e.Kind, e.Value, depth+1); err != nil {
				return nil, err
			}
		}
		return append(out, end), nil
	case kindString:
		return quoted(out, Element{Kind: kind, Value: v}.Text()), nil
	case kindInt32, kindInt64:
		return strconv.AppendInt(out, Element{Kind: kind, Value: v}.Number(), 10), nil
	case kindDouble:
		f := math.Float64frombits(binary.LittleEndian.Uint64(v))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return special("$numberDouble", strconv.FormatFloat(f, 'g', -1, 64)), nil
		}
		return strconv.AppendFloat(out, f, 'f', -1, 64), nil
	case kindBool:
		return strconv.AppendBool(out, v[0] != 0), nil
	case kindNull:
		return append(out, "null"...), nil
	case kindDate:
		return special("$date", time.UnixMilli(Element{Kind: kind, Value: v}.Number()).UTC().Format("2006-01-02 15:04:05.000")), nil
	case kindObjectID:
		return special("$oid", hex.EncodeToString(v)), nil
	case kindBinary:
		return special("$binary", base64.StdEncoding.EncodeToString(v[4:])), nil
	}
	return special("$type"+strconv.Itoa(int(kind)), base64.StdEncoding.EncodeToString(v)), nil
}

// Map rewrites the strings and text-like binary values of a document. Values in an
// array carry the name of the array.
func Map(doc []byte, f func(name string, v []byte) []byte) ([]byte, error) {
	return mapDocument(doc, "", false, f, 0)
}

func mapDocument(doc []byte, parent string, array bool, f func(string, []byte) []byte, depth int) ([]byte, error) {
	if depth > maxDepth {
		return nil, errBSON
	}
	list, err := Elements(doc)
	if err != nil {
		return nil, err
	}
	for i, e := range list {
		name := e.Name
		if array {
			name = parent
		}
		switch e.Kind {
		case kindDocument, kindArray:
			if list[i].Value, err = mapDocument(e.Value, name, e.Kind == kindArray, f, depth+1); err != nil {
				return nil, err
			}
		case kindString:
			list[i].Value = String("", string(f(name, []byte(e.Text())))).Value
		case kindBinary:
			if e.Value[4] == 0 && len(e.Value) > 5 {
				v := f(name, e.Value[5:])
				list[i].Value = append(append(binary.LittleEndian.AppendUint32(nil, uint32(len(v))), 0), v...)
			}
		}
	}
	return Document(list...), nil
}
