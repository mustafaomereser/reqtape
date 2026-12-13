package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"regexp"
)

// Capabilities that change the response format are negotiated away, so that
// recorded bytes can be replayed to any client.
const maskedCaps uint32 = 1<<5 | // COMPRESS
	1<<11 | // SSL
	1<<23 | // SESSION_TRACK
	1<<24 | // DEPRECATE_EOF
	1<<25 | // OPTIONAL_RESULTSET_METADATA
	1<<26 | // ZSTD
	1<<27 | // QUERY_ATTRIBUTES
	1<<28 // MULTI_FACTOR_AUTH

// RestrictGreeting clears masked capabilities in the server greeting and returns the server version.
func RestrictGreeting(b []byte) (version string, err error) {
	end := bytes.IndexByte(b, 0)
	if len(b) == 0 || b[0] != 10 || end < 1 {
		return "", errors.New("unexpected server greeting")
	}
	// version\0, thread id(4), scramble(8), filler(1), caps low(2), charset(1), status(2), caps high(2), authlen(1), reserved(10)
	lo := end + 1 + 4 + 8 + 1
	hi := lo + 2 + 1 + 2
	if len(b) < hi+2+1+10 {
		return "", errors.New("short server greeting")
	}
	caps := uint32(binary.LittleEndian.Uint16(b[lo:])) | uint32(binary.LittleEndian.Uint16(b[hi:]))<<16
	caps &^= maskedCaps
	binary.LittleEndian.PutUint16(b[lo:], uint16(caps))
	binary.LittleEndian.PutUint16(b[hi:], uint16(caps>>16))
	clear(b[hi+3 : hi+13]) // MariaDB puts its extended capabilities here
	return string(b[1:end]), nil
}

// RestrictClient clears capabilities that some drivers send even when the server does not offer them.
func RestrictClient(b []byte) error {
	if len(b) < 32 {
		return errors.New("short client handshake")
	}
	binary.LittleEndian.PutUint32(b, binary.LittleEndian.Uint32(b)&^maskedCaps)
	return nil
}

// Greeting is the reqtape server's greeting. Passwords are not checked.
func Greeting(version string) []byte {
	const caps uint32 = 1 | 2 | 4 | 8 | 1<<7 | 1<<8 | 1<<9 | 1<<13 | 1<<15 | 1<<16 | 1<<17 | 1<<18 | 1<<19 | 1<<20 | 1<<21
	b := append([]byte{10}, version...)
	b = append(b, 0, 1, 0, 0, 0)
	b = append(b, "replay00"...)
	b = append(b, 0)
	b = binary.LittleEndian.AppendUint16(b, uint16(caps&0xffff))
	b = append(b, 45, 2, 0)
	b = binary.LittleEndian.AppendUint16(b, uint16(caps>>16))
	b = append(b, 21)
	b = append(b, make([]byte, 10)...)
	b = append(b, "replay000000\x00"...)
	return append(b, "mysql_native_password\x00"...)
}

// StatusAutocommit is the server status outside a transaction.
const StatusAutocommit uint16 = 2

const statusInTransaction uint16 = 1

// OK builds a plain success packet. Some drivers learn from the status whether a
// transaction is open.
func OK(affected byte, status uint16) []byte {
	return []byte{0, affected, 0, byte(status), byte(status >> 8), 0, 0}
}

// Status returns the server status after a response.
func Status(response [][]byte, before uint16) uint16 {
	if len(response) == 0 {
		return before
	}
	switch last := response[len(response)-1]; {
	case len(last) > 0 && last[0] == 0:
		return okStatus(last) & (statusInTransaction | StatusAutocommit)
	case isEOF(last):
		return eofStatus(last) & (statusInTransaction | StatusAutocommit)
	}
	return before
}

var (
	beginPattern = regexp.MustCompile(`(?i)^\s*(?:begin|start\s+transaction)\b`)
	endPattern   = regexp.MustCompile(`(?i)^\s*(?:commit|rollback(?:\s+work)?\s*(?:;|$|and))`)
)

// StatusAfter returns the server status after a transaction command.
func StatusAfter(query []byte, before uint16) uint16 {
	switch {
	case beginPattern.Match(query):
		return before | statusInTransaction
	case endPattern.Match(query):
		return before &^ statusInTransaction
	}
	return before
}

// OffersTLS reports whether a greeting allows TLS. Call it before RestrictGreeting.
func OffersTLS(greeting []byte) bool {
	lo := bytes.IndexByte(greeting, 0) + 14
	return lo >= 14 && len(greeting) >= lo+2 && binary.LittleEndian.Uint16(greeting[lo:])&(1<<11) != 0
}

// Nonce returns the random value of a checked greeting, which passwords are mixed with.
func Nonce(greeting []byte) []byte {
	first := bytes.IndexByte(greeting, 0) + 5
	second := first + 8 + 1 + 2 + 1 + 2 + 2 + 1 + 10
	if len(greeting) < second+12 {
		return nil
	}
	return append(append([]byte(nil), greeting[first:first+8]...), greeting[second:second+12]...)
}

// OfferTLS marks a greeting as offering TLS.
func OfferTLS(greeting []byte) []byte {
	out := append([]byte(nil), greeting...)
	if lo := bytes.IndexByte(out, 0) + 14; lo >= 14 && len(out) >= lo+2 {
		binary.LittleEndian.PutUint16(out[lo:], binary.LittleEndian.Uint16(out[lo:])|1<<11)
	}
	return out
}

// AsksTLS reports a client's short handshake that asks to switch to TLS before
// it sends the rest.
func AsksTLS(hello []byte) bool {
	return len(hello) == 32 && binary.LittleEndian.Uint32(hello)&(1<<11) != 0
}

// WithTLS marks a client handshake as belonging to a connection with TLS.
func WithTLS(hello []byte) []byte {
	out := append([]byte(nil), hello...)
	binary.LittleEndian.PutUint32(out, binary.LittleEndian.Uint32(out)|1<<11)
	return out
}

// Error builds an error packet with SQLSTATE HY000.
func Error(msg string) []byte {
	return append([]byte{0xff, 0x51, 0x04, '#', 'H', 'Y', '0', '0', '0'}, msg...) // 1105
}

// PrepareOK builds a prepare response for a statement that returns no rows.
func PrepareOK(params int) [][]byte {
	head := []byte{0, 0, 0, 0, 0, 0, 0, byte(params), byte(params >> 8), 0, 0, 0}
	out := [][]byte{head}
	if params == 0 {
		return out
	}
	def := []byte{3, 'd', 'e', 'f', 0, 0, 0, 1, '?', 0, 12, 63, 0, 0, 0, 0, 0, 0xfd, 0, 0, 0, 0, 0}
	for range params {
		out = append(out, def)
	}
	return append(out, []byte{0xfe, 0, 0, 2, 0})
}
