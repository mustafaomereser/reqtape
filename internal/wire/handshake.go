package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Kaydı baytı baytına tekrar oynatabilmek için cevabın biçimini değiştiren
// yetenekler müzakereden çıkarılır; kayıt ve oynatma aynı lehçeyi konuşur.
const maskedCaps uint32 = 1<<5 | // COMPRESS
	1<<7 | // LOCAL_FILES
	1<<11 | // SSL
	1<<23 | // SESSION_TRACK
	1<<24 | // DEPRECATE_EOF
	1<<25 | // OPTIONAL_RESULTSET_METADATA
	1<<26 | // ZSTD
	1<<27 | // QUERY_ATTRIBUTES
	1<<28 // MULTI_FACTOR_AUTH

// RestrictGreeting sunucu selamından desteklenmeyen yetenekleri siler ve sunucu sürümünü döner.
func RestrictGreeting(b []byte) (version string, err error) {
	end := bytes.IndexByte(b, 0)
	if len(b) == 0 || b[0] != 10 || end < 1 {
		return "", errors.New("beklenmeyen sunucu selamı")
	}
	// sürüm\0, thread id(4), scramble(8), filler(1), caps alt(2), charset(1), status(2), caps üst(2), authlen(1), reserved(10)
	lo := end + 1 + 4 + 8 + 1
	hi := lo + 2 + 1 + 2
	if len(b) < hi+2+1+10 {
		return "", errors.New("kısa sunucu selamı")
	}
	caps := uint32(binary.LittleEndian.Uint16(b[lo:])) | uint32(binary.LittleEndian.Uint16(b[hi:]))<<16
	caps &^= maskedCaps
	binary.LittleEndian.PutUint16(b[lo:], uint16(caps))
	binary.LittleEndian.PutUint16(b[hi:], uint16(caps>>16))
	clear(b[hi+3 : hi+13]) // MariaDB genişletilmiş yetenekleri burada taşır
	return string(b[1:end]), nil
}

// RestrictClient, bazı sürücülerin sunucu sunmasa da gönderdiği yetenekleri siler.
func RestrictClient(b []byte) error {
	if len(b) < 4 {
		return errors.New("kısa istemci selamı")
	}
	caps := binary.LittleEndian.Uint32(b)
	if caps&(1<<11) != 0 {
		return errors.New("istemci SSL istiyor; uygulamanın vekile bağlantısında SSL kapatılmalı")
	}
	binary.LittleEndian.PutUint32(b, caps&^maskedCaps)
	return nil
}

// Greeting oynatıcının selamıdır; parola kontrolü yapılmaz.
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

// OK, basit bir başarı paketidir.
func OK(affected byte) []byte { return []byte{0, affected, 0, 2, 0, 0, 0} }

// Error, HY000 durumlu hata paketidir.
func Error(msg string) []byte {
	return append([]byte{0xff, 0x51, 0x04, '#', 'H', 'Y', '0', '0', '0'}, msg...) // 1105
}

// PrepareOK, sonuç döndürmeyen bir deyim için prepare cevabı üretir.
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
