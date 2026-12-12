package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Capabilities that change the response format are negotiated away, so that
// recorded bytes can be replayed to any client.
const maskedCaps uint32 = 1<<5 | // COMPRESS
	1<<7 | // LOCAL_FILES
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
	if len(b) < 4 {
		return errors.New("short client handshake")
	}
	caps := binary.LittleEndian.Uint32(b)
	if caps&(1<<11) != 0 {
		return errors.New("client requires SSL; disable it for the app's connection to the proxy")
	}
	binary.LittleEndian.PutUint32(b, caps&^maskedCaps)
	return nil
}

// Greeting is the replay server's greeting. Passwords are not checked.
func Greeting(version string) []byte {
	const caps uint32 = 1 | 2 | 4 | 8 | 1<<8 | 1<<9 | 1<<13 | 1<<15 | 1<<16 | 1<<17 | 1<<18 | 1<<19 | 1<<20 | 1<<21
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

// OK builds a plain success packet.
func OK(affected byte) []byte { return []byte{0, affected, 0, 2, 0, 0, 0} }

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
