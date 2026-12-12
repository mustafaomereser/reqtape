// Package mask replaces personal data and credentials in a recording.
//
// The same value always becomes the same substitute within one recording, whether
// it appears in the request, a query or a response. Without that, a masked
// recording could not be replayed. Substitutes keep the length, letter case and
// punctuation of the original. The key is thrown away after each recording.
package mask

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"sort"
)

type masker struct {
	key     []byte
	extra   []string // additional fields to mask, "column" or "table.column"
	keep    []string // fields never to mask by name
	secrets map[string]bool
	byHead  map[[headLen]byte][]string // lowercase secrets by their first bytes, longest first
}

const headLen = 3

func newMasker(extra, keep []string) *masker {
	key := make([]byte, 32)
	rand.Read(key)
	return &masker{key: key, extra: extra, keep: keep, secrets: map[string]bool{}, byHead: map[[headLen]byte][]string{}}
}

// learn marks a value as secret wherever it appears. Very short values are
// ignored: replacing every "1" would change what the program does.
func (m *masker) learn(v []byte) {
	if len(v) < headLen {
		return
	}
	s := string(lower(v))
	if m.secrets[s] {
		return
	}
	m.secrets[s] = true
	h := [headLen]byte([]byte(s[:headLen]))
	m.byHead[h] = append(m.byHead[h], s)
	sort.Slice(m.byHead[h], func(i, j int) bool { return len(m.byHead[h][i]) > len(m.byHead[h][j]) })
}

// scramble returns the substitute of v. It ignores case when choosing it, so
// that upper- and lowercase copies of a value still match after masking.
func (m *masker) scramble(v []byte) []byte {
	out := make([]byte, len(v))
	var stream []byte
	low := lower(v)
	digits, first := 0, true
	for i, c := range v {
		if i%sha256.Size == 0 {
			h := hmac.New(sha256.New, m.key)
			binary.Write(h, binary.BigEndian, uint64(i))
			h.Write(low)
			stream = h.Sum(nil)
		}
		r := stream[i%sha256.Size]
		switch {
		case c >= '0' && c <= '9':
			out[i] = '0' + r%10
			if first && c != '0' {
				out[i] = '1' + r%9 // keep the magnitude of numbers
			}
			digits++
		case c >= 'A' && c <= 'Z':
			out[i] = 'A' + r%26
		case c >= 'a' && c <= 'z', c >= 0x80:
			out[i] = 'a' + r%26
		default:
			out[i] = c
			continue
		}
		first = false
	}
	if digits >= 13 && isCard(v) {
		fixLuhn(out)
	}
	return out
}

var patterns = []*regexp.Regexp{
	regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+`),     // email
	regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{5,}\.[A-Za-z0-9_\-]{5,}\.[A-Za-z0-9_\-]*`), // JWT
	regexp.MustCompile(`\$2[abxy]\$\d\d\$[./A-Za-z0-9]{53}`),                         // bcrypt
	regexp.MustCompile(`\$argon2(?:id|i|d)\$[A-Za-z0-9+/=,$]+`),
}

var cardPattern = regexp.MustCompile(`\b\d(?:[ \-]?\d){12,18}\b`)

// text masks every known secret and recognizable pattern in v. The result has the
// same length; v itself is returned when nothing changed.
func (m *masker) text(v []byte) []byte {
	if m.secrets[string(lower(v))] {
		return m.scramble(v)
	}
	type span struct{ from, to int }
	var spans []span
	for _, p := range patterns {
		for _, s := range p.FindAllIndex(v, -1) {
			spans = append(spans, span{s[0], s[1]})
		}
	}
	for _, s := range cardPattern.FindAllIndex(v, -1) {
		if isCard(v[s[0]:s[1]]) {
			spans = append(spans, span{s[0], s[1]})
		}
	}
	if len(m.secrets) > 0 {
		low := lower(v)
		for i := 0; i+headLen <= len(low); i++ {
			for _, s := range m.byHead[[headLen]byte(low[i:i+headLen])] {
				end := i + len(s)
				if len(s) < 4 || end > len(low) || string(low[i:end]) != s {
					continue
				}
				// Short values must stand alone, or they would match inside words.
				if len(s) < 8 && (i > 0 && isAlnum(low[i-1]) || end < len(low) && isAlnum(low[end])) {
					continue
				}
				spans = append(spans, span{i, end})
				break
			}
		}
	}
	if len(spans) == 0 {
		return v
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].from != spans[j].from {
			return spans[i].from < spans[j].from
		}
		return spans[i].to > spans[j].to
	})
	out, done := append([]byte(nil), v...), 0
	for _, s := range spans {
		if s.from < done {
			if s.to <= done {
				continue
			}
			s.from = done // mask the rest of an overlapping match too
		}
		copy(out[s.from:s.to], m.scramble(v[s.from:s.to]))
		done = s.to
	}
	return out
}

func lower(v []byte) []byte {
	out := make([]byte, len(v))
	for i, c := range v {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// isCard reports 13 to 19 digits, optionally separated, with a valid check digit.
func isCard(v []byte) bool {
	n, ok := 0, true
	for _, c := range v {
		if c >= '0' && c <= '9' {
			n++
		} else if c != ' ' && c != '-' {
			ok = false
		}
	}
	return ok && n >= 13 && n <= 19 && luhn(v) == 0
}

// luhn returns the checksum of the digits in v modulo 10; 0 means valid.
func luhn(v []byte) int {
	sum, double := 0, false
	for i := len(v) - 1; i >= 0; i-- {
		if v[i] < '0' || v[i] > '9' {
			continue
		}
		d := int(v[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum % 10
}

// fixLuhn adjusts the last digit, so that masked cards still pass validation.
func fixLuhn(v []byte) {
	for i := len(v) - 1; i >= 0; i-- {
		if v[i] >= '0' && v[i] <= '9' {
			v[i] = '0'
			v[i] = '0' + byte((10-luhn(v))%10)
			return
		}
	}
}
