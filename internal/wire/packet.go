// Package wire, MySQL istemci/sunucu protokolünün kayıt ve oynatma için gereken kısmıdır.
package wire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const maxChunk = 0xffffff

// Packet mantıksal bir pakettir; 16 MB'ı aşıp telde bölünmüş paketler birleştirilmiş gelir.
// Seq son parçanın sıra numarasıdır.
type Packet struct {
	Seq     byte
	Payload []byte
}

func ReadPacket(r io.Reader) (Packet, error) {
	var p Packet
	for {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return p, err
		}
		n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		p.Seq = h[3]
		start := len(p.Payload)
		p.Payload = append(p.Payload, make([]byte, n)...)
		if _, err := io.ReadFull(r, p.Payload[start:]); err != nil {
			return p, err
		}
		if n < maxChunk {
			return p, nil
		}
	}
}

// WritePacket paketi seq'ten başlayarak yazar ve sıradaki numarayı döner.
func WritePacket(w io.Writer, seq byte, payload []byte) (byte, error) {
	for {
		n := min(len(payload), maxChunk)
		h := [4]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}
		if _, err := w.Write(h[:]); err != nil {
			return seq, err
		}
		if _, err := w.Write(payload[:n]); err != nil {
			return seq, err
		}
		seq++
		payload = payload[n:]
		if n < maxChunk {
			return seq, nil
		}
	}
}

const (
	ComQuit         = 0x01
	ComInitDB       = 0x02
	ComQuery        = 0x03
	ComFieldList    = 0x04
	ComStatistics   = 0x09
	ComPing         = 0x0e
	ComChangeUser   = 0x11
	ComBinlogDump   = 0x12
	ComStmtPrepare  = 0x16
	ComStmtExecute  = 0x17
	ComStmtLongData = 0x18
	ComStmtClose    = 0x19
	ComStmtReset    = 0x1a
	ComStmtFetch    = 0x1c
	ComResetConn    = 0x1f
)

const (
	statusCursorExists = 0x0040
	statusMoreResults  = 0x0008
)

var ErrUnsupported = errors.New("desteklenmeyen protokol özelliği")

// HasResponse, sunucunun cevap göndermediği komutlar için false döner.
func HasResponse(cmd byte) bool {
	return cmd != ComStmtClose && cmd != ComStmtLongData && cmd != ComQuit
}

// ReadResponse bir komutun cevabını sonuna kadar okur, her paketi emit'e verir.
// Müzakerede CLIENT_DEPRECATE_EOF kapatıldığı için sonuç kümeleri hep EOF ile biter.
func ReadResponse(r *bufio.Reader, cmd byte, emit func(Packet) error) error {
	next := func() ([]byte, error) {
		p, err := ReadPacket(r)
		if err != nil {
			return nil, err
		}
		if len(p.Payload) == 0 {
			return nil, errors.New("boş cevap paketi")
		}
		return p.Payload, emit(p)
	}
	untilEOF := func() (status uint16, failed bool, err error) {
		for {
			b, err := next()
			if err != nil {
				return 0, false, err
			}
			if b[0] == 0xff {
				return 0, true, nil
			}
			if isEOF(b) {
				return eofStatus(b), false, nil
			}
		}
	}

	switch cmd {
	case ComQuery, ComStmtExecute:
		for {
			b, err := next()
			if err != nil {
				return err
			}
			var status uint16
			switch b[0] {
			case 0xff:
				return nil
			case 0xfb:
				return fmt.Errorf("%w: LOAD DATA LOCAL", ErrUnsupported)
			case 0x00:
				status = okStatus(b)
			default:
				st, failed, err := untilEOF() // sütun tanımları
				if err != nil || failed || st&statusCursorExists != 0 {
					return err
				}
				if status, failed, err = untilEOF(); err != nil || failed { // satırlar
					return err
				}
			}
			if status&statusMoreResults == 0 {
				return nil
			}
		}
	case ComStmtPrepare:
		b, err := next()
		if err != nil || b[0] == 0xff {
			return err
		}
		if len(b) < 9 {
			return errors.New("kısa prepare cevabı")
		}
		for _, n := range []uint16{binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[5:])} {
			if n > 0 {
				if _, _, err := untilEOF(); err != nil {
					return err
				}
			}
		}
		return nil
	case ComStmtFetch, ComFieldList:
		_, _, err := untilEOF()
		return err
	case ComChangeUser, ComBinlogDump:
		return fmt.Errorf("%w: komut 0x%02x", ErrUnsupported, cmd)
	default:
		_, err := next()
		return err
	}
}

func isEOF(b []byte) bool { return b[0] == 0xfe && len(b) < 9 }

func eofStatus(b []byte) uint16 {
	if len(b) < 5 {
		return 0
	}
	return binary.LittleEndian.Uint16(b[3:])
}

func okStatus(b []byte) uint16 {
	i := 1
	for range 2 { // affected_rows, last_insert_id
		if i >= len(b) {
			return 0
		}
		switch b[i] {
		case 0xfc:
			i += 3
		case 0xfd:
			i += 4
		case 0xfe:
			i += 9
		default:
			i++
		}
	}
	if i+2 > len(b) {
		return 0
	}
	return binary.LittleEndian.Uint16(b[i:])
}
