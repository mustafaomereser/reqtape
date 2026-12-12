package pgwire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

const (
	oidBytea       = 17
	oidJSONB       = 3802
	oidDate        = 1082
	oidTimestamp   = 1114
	oidTimestamptz = 1184
	firstUserOID   = 16384
)

// Types without text a person could have written: numbers, booleans, dates, UUIDs.
var plain = map[uint32]bool{16: true, 20: true, 21: true, 23: true, 26: true, 700: true, 701: true, 790: true,
	oidDate: true, 1083: true, oidTimestamp: true, oidTimestamptz: true, 1186: true, 1266: true, 1700: true, 2950: true}

// Types whose binary format is the text itself: bytea, char, name, text, json,
// xml, unknown, bpchar, varchar.
var textual = map[uint32]bool{oidBytea: true, 18: true, 19: true, 25: true, 114: true, 142: true, 705: true, 1042: true, 1043: true}

// Arrays of those types, and of jsonb.
var arrays = map[uint32]bool{199: true, 143: true, 1001: true, 1002: true, 1003: true, 1009: true, 1014: true, 1015: true, 3807: true}

type field struct {
	name   string
	oid    uint32
	binary bool
}

func parseFields(m Message) ([]field, bool) {
	r := &reader{b: m.Body()}
	out := make([]field, 0, 8)
	for range r.int16() {
		f := field{name: r.string()}
		r.bytes(6) // table and column number
		f.oid = uint32(r.int32())
		r.bytes(6) // type size and modifier
		f.binary = r.int16() == 1
		out = append(out, f)
	}
	return out, !r.bad
}

// MapResponse rewrites the text values in a recorded response: cell gets the
// values of rows and message the text of errors. The input is not modified.
func MapResponse(list [][]byte, cell func(column string, v []byte) []byte, message func([]byte) []byte) ([][]byte, error) {
	out := make([][]byte, len(list))
	var fields []field
	known := false
	for i, b := range list {
		out[i] = b
		if len(b) == 0 {
			return nil, errMessage
		}
		m := Message(b)
		switch m.Type() {
		case RowDescription:
			if fields, known = parseFields(m); !known {
				return nil, errMessage
			}
		case Complete:
			known = false
		case DataRow:
			if !known {
				return nil, errors.New("cannot mask rows with unknown columns")
			}
			r := &reader{b: m.Body()}
			n := r.int16()
			if n != len(fields) {
				return nil, errMessage
			}
			row := binary.BigEndian.AppendUint16([]byte{DataRow}, uint16(n))
			for _, f := range fields {
				v := r.value()
				if v != nil {
					v = f.mapValue(v, func(v []byte) []byte { return cell(f.name, v) })
				}
				row = appendValue(row, v)
			}
			if r.bad {
				return nil, errMessage
			}
			out[i] = row
		case ErrorResponse:
			out[i] = mapError(m, message)
		case CopyData, CopyOut:
			return nil, errors.New("cannot mask COPY data")
		}
	}
	return out, nil
}

func (f field) mapValue(v []byte, mask func([]byte) []byte) []byte {
	switch {
	case plain[f.oid]:
		return v
	case !f.binary && f.oid == oidBytea && bytes.HasPrefix(v, []byte(`\x`)):
		raw, err := hex.DecodeString(string(v[2:]))
		if err != nil {
			return v
		}
		return append([]byte(`\x`), hex.EncodeToString(mask(raw))...)
	case !f.binary || textual[f.oid]:
		return mask(v)
	case f.oid == oidJSONB && len(v) > 0: // starts with a version number
		return append([]byte{v[0]}, mask(v[1:])...)
	case arrays[f.oid]:
		return mapArray(v, mask)
	case f.oid >= firstUserOID: // enums, citext and other extension types
		return mask(v)
	}
	return v
}

func mapArray(v []byte, mask func([]byte) []byte) []byte {
	r := &reader{b: v}
	dims := r.int32()
	r.int32() // has NULLs
	element := field{oid: uint32(r.int32()), binary: true}
	r.bytes(8 * dims)
	if r.bad {
		return v
	}
	out := bytes.Clone(v[:len(v)-len(r.b)])
	for len(r.b) > 0 {
		e := r.value()
		if e != nil {
			e = element.mapValue(e, mask)
		}
		out = appendValue(out, e)
	}
	if r.bad {
		return v
	}
	return out
}

func mapError(m Message, f func([]byte) []byte) Message {
	out := Message{m.Type()}
	for _, part := range bytes.Split(bytes.TrimRight(m.Body(), "\x00"), []byte{0}) {
		if len(part) == 0 {
			continue
		}
		out = append(out, part[0])
		switch part[0] {
		case 'M', 'D', 'H', 'W', 'q':
			out = append(out, f(part[1:])...)
		default:
			out = append(out, part[1:]...)
		}
		out = append(out, 0)
	}
	return append(out, 0)
}
