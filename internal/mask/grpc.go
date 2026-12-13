package mask

import (
	"encoding/binary"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

func isGRPC(contentType string) bool {
	return contentType == "application/grpc" || strings.HasPrefix(contentType, "application/grpc+") || strings.HasPrefix(contentType, "application/grpc;")
}

// grpcMessages masks the text in a stream of gRPC messages: a flag for
// compression, a length and a protobuf message each. The result has the same
// length, so the lengths stay valid.
func grpcMessages(b []byte, text func([]byte) []byte) ([]byte, error) {
	out := append([]byte(nil), b...)
	for rest := out; len(rest) > 0; {
		if len(rest) < 5 {
			return nil, errors.New("cannot decode a gRPC message")
		}
		n := binary.BigEndian.Uint32(rest[1:5])
		if rest[0] != 0 {
			return nil, errors.New("cannot mask compressed gRPC messages")
		}
		if uint64(n) > uint64(len(rest)-5) {
			return nil, errors.New("cannot decode a gRPC message")
		}
		msg := rest[5 : 5+n]
		if !protobuf(msg, text, 0) {
			copy(msg, text(msg)) // not protobuf, perhaps JSON
		}
		rest = rest[5+n:]
	}
	return out, nil
}

// protobuf masks, in place, the strings of a message whose schema is unknown.
// Field names are not part of the encoding, so only values that are recognized
// as secrets, or were learned as such elsewhere in the recording, are masked.
// It reports false, leaving b alone, if b is not a valid message.
func protobuf(b []byte, text func([]byte) []byte, depth int) bool {
	if depth > 32 {
		return false
	}
	var strs [][2]int // positions of length-delimited values
	for i := 0; i < len(b); {
		key, n := binary.Uvarint(b[i:])
		if n <= 0 || key>>3 == 0 {
			return false
		}
		i += n
		switch key & 7 {
		case 0:
			if _, n = binary.Uvarint(b[i:]); n <= 0 {
				return false
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			size, n := binary.Uvarint(b[i:])
			if n <= 0 || size > uint64(len(b)-i-n) {
				return false
			}
			i += n
			strs = append(strs, [2]int{i, i + int(size)})
			i += int(size)
		default:
			return false // groups are long deprecated
		}
		if i > len(b) {
			return false
		}
	}
	for _, s := range strs {
		v := b[s[0]:s[1]]
		switch {
		case printable(v):
			copy(v, text(v))
		case protobuf(v, text, depth+1): // a nested message, masked by now
		}
	}
	return true
}

// printable reports text: valid UTF-8 without control characters. Nested
// messages almost always contain those, in their field keys.
func printable(v []byte) bool {
	if len(v) == 0 || !utf8.Valid(v) {
		return false
	}
	for _, r := range string(v) {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}
