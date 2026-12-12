package appenv

import (
	"crypto/sha1"
	"encoding/binary"
	"encoding/pem"
	"strconv"
)

// keyStore converts PEM certificates to the JKS format, as Java does not read PEM.
// The file holds nothing secret, so its password is Java's customary one.
func keyStore(bundle []byte) []byte {
	var entries []byte
	count := uint32(0)
	text := func(b []byte, s string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
	}
	for {
		var block *pem.Block
		if block, bundle = pem.Decode(bundle); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		entries = binary.BigEndian.AppendUint32(entries, 2) // a trusted certificate
		entries = text(entries, "ca"+strconv.Itoa(int(count)))
		entries = binary.BigEndian.AppendUint64(entries, 0) // creation date
		entries = text(entries, "X.509")
		entries = binary.BigEndian.AppendUint32(entries, uint32(len(block.Bytes)))
		entries = append(entries, block.Bytes...)
		count++
	}
	out := binary.BigEndian.AppendUint32([]byte{0xfe, 0xed, 0xfe, 0xed, 0, 0, 0, 2}, count)
	out = append(out, entries...)
	h := sha1.New()
	for _, c := range []byte("changeit") {
		h.Write([]byte{0, c})
	}
	h.Write([]byte("Mighty Aphrodite")) // part of the format
	h.Write(out)
	return h.Sum(out)
}
