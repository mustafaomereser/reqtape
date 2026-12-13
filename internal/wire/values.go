package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
)

// Column is the part of a column definition that identifies its content.
type Column struct {
	Table, Name, Alias string
	Type               byte
}

var errValues = errors.New("cannot decode MySQL values")

// MapResponse rewrites the text values of a command response: cell gets the values
// of result sets and message the text of errors. The input is not modified.
func MapResponse(op byte, packets [][]byte, cell func(Column, []byte) []byte, message func([]byte) []byte) ([][]byte, error) {
	out := slices.Clone(packets)
	fail := func(i int) {
		if b := packets[i]; len(b) > 9 {
			out[i] = slices.Concat(b[:9], message(b[9:])) // 0xff, code, '#', SQLSTATE
		}
	}
	if op == ComStmtFetch {
		return nil, errors.New("cannot decode server-side cursors")
	}
	if op != ComQuery && op != ComStmtExecute {
		if len(packets) > 0 && len(packets[0]) > 0 && packets[0][0] == 0xff {
			fail(0)
		}
		return out, nil
	}
	if slices.ContainsFunc(packets, func(b []byte) bool { return len(b) == 0 }) {
		return nil, errValues
	}
	for i := 0; i < len(packets); {
		switch packets[i][0] {
		case 0xff:
			fail(i)
			return out, nil
		case 0x00:
			i++
			continue
		case 0xfb: // LOAD DATA LOCAL, followed by OK or an error
			out[i] = append([]byte{0xfb}, message(packets[i][1:])...)
			i++
			continue
		}
		var cols []Column
		for i++; i < len(packets) && !isEOF(packets[i]); i++ {
			if packets[i][0] == 0xff {
				fail(i)
				return out, nil
			}
			c, ok := column(packets[i])
			if !ok {
				return nil, errValues
			}
			cols = append(cols, c)
		}
		if i == len(packets) {
			return nil, errValues
		}
		if eofStatus(packets[i])&statusCursorExists != 0 {
			return out, nil
		}
		for i++; i < len(packets) && !isEOF(packets[i]); i++ {
			if packets[i][0] == 0xff {
				fail(i)
				return out, nil
			}
			row, ok := mapRow(packets[i], cols, op == ComStmtExecute, cell)
			if !ok {
				return nil, errValues
			}
			out[i] = row
		}
		i++
	}
	return out, nil
}

func column(b []byte) (c Column, ok bool) {
	var parts [6][]byte // catalog, schema, table, original table, alias, name
	for i := range parts {
		if parts[i], b, ok = lenencString(b); !ok {
			return c, false
		}
	}
	if len(b) < 8 { // length byte, charset(2), length(4), type
		return c, false
	}
	return Column{Table: string(parts[3]), Alias: string(parts[4]), Name: string(parts[5]), Type: b[7]}, true
}

func mapRow(b []byte, cols []Column, binaryRow bool, f func(Column, []byte) []byte) ([]byte, bool) {
	var out []byte
	if !binaryRow {
		for _, c := range cols {
			if len(b) > 0 && b[0] == 0xfb { // NULL
				out, b = append(out, 0xfb), b[1:]
				continue
			}
			v, rest, ok := lenencString(b)
			if !ok {
				return nil, false
			}
			if isText(c.Type) {
				v = f(c, v)
			}
			out, b = appendLenenc(out, v), rest
		}
		return out, len(b) == 0
	}
	nulls := (len(cols) + 9) / 8
	if len(b) < 1+nulls {
		return nil, false
	}
	bitmap := b[1 : 1+nulls]
	out, b = append(out, b[:1+nulls]...), b[1+nulls:]
	for i, c := range cols {
		if bitmap[(i+2)/8]&(1<<((i+2)%8)) != 0 {
			continue
		}
		var ok bool
		if out, b, ok = mapBinary(out, b, c.Type, func(v []byte) []byte { return f(c, v) }); !ok {
			return nil, false
		}
	}
	return out, len(b) == 0
}

// MapParams rewrites the text parameters of an execute payload as normalized by
// Session.
func MapParams(args []byte, n int, f func([]byte) []byte) ([]byte, error) {
	if n == 0 {
		return args, nil
	}
	flag := 5 + (n+7)/8
	values := flag + 1 + 2*n
	if len(args) < values || args[flag] != 1 {
		return nil, errValues
	}
	out, ok := mapParams(args, n, values, f)
	if !ok {
		return nil, errValues
	}
	return out, nil
}

// WithoutTimes empties the dates among the n parameters of an execution. Arguments
// it cannot decode are returned as they are.
func WithoutTimes(args []byte, n int) []byte {
	flag := 5 + (n+7)/8
	values := flag + 1 + 2*n
	if n == 0 || len(args) < values || args[flag] != 1 {
		return args
	}
	same := func(b []byte) []byte { return b }
	bitmap, types := args[5:], args[flag+1:]
	out, rest := append([]byte(nil), args[:values]...), args[values:]
	for i := range n {
		if bitmap[i/8]&(1<<(i%8)) != 0 {
			continue
		}
		start, ok := len(out), false
		if out, rest, ok = mapBinary(out, rest, types[2*i], same); !ok {
			return args
		}
		switch types[2*i] {
		case 0x07, 0x0a, 0x0c: // TIMESTAMP, DATE, DATETIME
			out = append(out[:start], 0)
		}
	}
	return append(out, rest...)
}

func mapParams(args []byte, n, values int, f func([]byte) []byte) ([]byte, bool) {
	bitmap, types := args[5:], args[values-2*n:]
	out, rest := append([]byte(nil), args[:values]...), args[values:]
	for i := range n {
		if bitmap[i/8]&(1<<(i%8)) != 0 {
			continue
		}
		var ok bool
		if out, rest, ok = mapBinary(out, rest, types[2*i], f); !ok {
			return nil, false
		}
	}
	return out, len(rest) == 0
}

func mapBinary(out, b []byte, kind byte, f func([]byte) []byte) ([]byte, []byte, bool) {
	n := 0
	switch kind {
	case 0x06: // NULL
	case 0x01:
		n = 1
	case 0x02, 0x0d:
		n = 2
	case 0x03, 0x04, 0x09:
		n = 4
	case 0x05, 0x08:
		n = 8
	case 0x07, 0x0a, 0x0b, 0x0c: // dates and times start with their length
		if len(b) == 0 {
			return nil, nil, false
		}
		n = 1 + int(b[0])
	default:
		v, rest, ok := lenencString(b)
		if !ok {
			return nil, nil, false
		}
		if isText(kind) {
			v = f(v)
		}
		return appendLenenc(out, v), rest, true
	}
	if len(b) < n {
		return nil, nil, false
	}
	return append(out, b[:n]...), b[n:], true
}

// isText reports VARCHAR, ENUM, SET, JSON, BLOB and CHAR types; TEXT is a BLOB
// on the wire.
func isText(kind byte) bool {
	return kind == 0x0f || kind == 0xf5 || kind >= 0xf7 && kind <= 0xfe
}

func lenencString(b []byte) (v, rest []byte, ok bool) {
	if len(b) == 0 {
		return nil, nil, false
	}
	size, n := 1, uint64(b[0])
	switch b[0] {
	case 0xfb, 0xff:
		return nil, nil, false
	case 0xfc:
		size = 3
	case 0xfd:
		size = 4
	case 0xfe:
		size = 9
	}
	if len(b) < size {
		return nil, nil, false
	}
	if size > 1 {
		var full [8]byte
		copy(full[:], b[1:size])
		n = binary.LittleEndian.Uint64(full[:])
	}
	if n > uint64(len(b)-size) {
		return nil, nil, false
	}
	end := size + int(n)
	return b[size:end], b[end:], true
}

func appendLenenc(out, v []byte) []byte {
	switch n := len(v); {
	case n < 0xfb:
		out = append(out, byte(n))
	case n < 1<<16:
		out = append(out, 0xfc, byte(n), byte(n>>8))
	case n < 1<<24:
		out = append(out, 0xfd, byte(n), byte(n>>8), byte(n>>16))
	default:
		out = binary.LittleEndian.AppendUint64(append(out, 0xfe), uint64(n))
	}
	return append(out, v...)
}

// ParamTexts returns the n parameters of an execution in readable form, or nothing
// if they cannot be decoded.
func ParamTexts(args []byte, n int) []string {
	flag := 5 + (n+7)/8
	values := flag + 1 + 2*n
	if n == 0 || len(args) < values || args[flag] != 1 {
		return nil
	}
	bitmap, types, rest := args[5:], args[flag+1:], args[values:]
	var out []string
	for i := range n {
		if bitmap[i/8]&(1<<(i%8)) != 0 {
			out = append(out, "NULL")
			continue
		}
		text := "…"
		v, after, ok := mapBinary(nil, rest, types[2*i], func(b []byte) []byte {
			text = strconv.Quote(string(b))
			return b
		})
		if !ok {
			return nil
		}
		switch types[2*i] {
		case 0x01, 0x02, 0x03, 0x08, 0x09, 0x0d: // integers, little endian
			var u uint64
			for j, b := range v {
				u |= uint64(b) << (8 * j)
			}
			text = strconv.FormatUint(u, 10)
			if types[2*i+1]&0x80 == 0 { // signed
				shift := 64 - 8*len(v)
				text = strconv.FormatInt(int64(u<<shift)>>shift, 10)
			}
		case 0x04:
			text = strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(v))), 'g', -1, 32)
		case 0x05:
			text = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(v)), 'g', -1, 64)
		case 0x07, 0x0a, 0x0c:
			if len(v) >= 5 {
				text = fmt.Sprintf("%04d-%02d-%02d", binary.LittleEndian.Uint16(v[1:]), v[3], v[4])
			}
			if len(v) >= 8 {
				text += fmt.Sprintf(" %02d:%02d:%02d", v[5], v[6], v[7])
			}
		}
		out, rest = append(out, text), after
	}
	return out
}
