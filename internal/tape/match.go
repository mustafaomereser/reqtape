package tape

import (
	"bytes"
	"regexp"
	"strings"
	"sync"

	"replay/internal/wire"
)

type Kind int

const (
	Exact    Kind = iota // birebir aynı
	TimeOnly             // yalnızca tarih/saat değerleri farklı
	Shape                // yazma sorgusu, değerleri farklı
	Assumed              // kayıtta yok, başarılı varsayıldı
	Outside              // istek dışında kaydedilmiş bir cevap; eski olabilir
	Missing              // kayıtta yok, cevaplanamaz
)

// Matcher kayıttaki olayları sırayla tüketir.
type Matcher struct {
	mu         sync.Mutex
	events     []*Event
	background []*Event
	used       []bool
}

func NewMatcher(events, background []*Event) *Matcher {
	return &Matcher{events: events, background: background, used: make([]bool, len(events))}
}

// Idle, istek henüz gönderilmemişken (uygulama açılırken) gelen komutu
// isteğin olaylarını tüketmeden cevaplar.
func (m *Matcher) Idle(c wire.Command) (*Event, Kind) {
	if e := find(m.background, c); e != nil {
		return e, Outside
	}
	if e := find(m.events, c); e != nil {
		return e, Exact
	}
	if isNeutral(c) {
		return nil, Exact
	}
	return nil, Missing
}

func find(events []*Event, c wire.Command) *Event {
	for _, e := range events {
		if e.Op == c.Op && bytes.Equal(e.Query, c.Query) && bytes.Equal(e.Args, c.Args) {
			return e
		}
	}
	return nil
}

// Next komuta karşılık gelen ilk kullanılmamış olayı bulur.
// Okumalarda değer farkına göz yumulmaz: başka bir satırın verisini sessizce
// döndürmek, cevap vermemekten kötüdür.
func (m *Matcher) Next(c wire.Command) (*Event, Kind) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Prepare veri taşımaz; her bağlantı aynı deyimi yeniden hazırlayabilir.
	if c.Op == wire.ComStmtPrepare {
		if e := find(m.events, c); e != nil {
			return e, Exact
		}
	}
	if e := m.take(c, func(b []byte) []byte { return b }, false); e != nil {
		return e, Exact
	}
	if e := m.take(c, maskTime, false); e != nil {
		return e, TimeOnly
	}
	if isWrite(c.Query) {
		if e := m.take(c, maskValues, true); e != nil {
			return e, Shape
		}
		return nil, Assumed
	}
	if isNeutral(c) {
		return nil, Exact
	}
	if e := find(m.background, c); e != nil {
		return e, Outside
	}
	return nil, Missing
}

func (m *Matcher) take(c wire.Command, f func([]byte) []byte, ignoreArgs bool) *Event {
	q, a := f(c.Query), f(c.Args)
	for i, e := range m.events {
		if m.used[i] || e.Op != c.Op || !bytes.Equal(f(e.Query), q) {
			continue
		}
		if !ignoreArgs && !bytes.Equal(f(e.Args), a) {
			continue
		}
		m.used[i] = true
		return e
	}
	return nil
}

// Remaining kullanılmayan sorguları döner.
func (m *Matcher) Remaining() []*Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Event
	for i, e := range m.events {
		if !m.used[i] && (e.Op == wire.ComQuery || e.Op == wire.ComStmtExecute) {
			out = append(out, e)
		}
	}
	return out
}

var (
	timePattern  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}([ T]\d{2}:\d{2}(:\d{2})?(\.\d+)?)?|\b1\d{9}\b`)
	valuePattern = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"|\b\d+(?:\.\d+)?\b`)
)

func maskTime(b []byte) []byte   { return timePattern.ReplaceAll(b, []byte("<t>")) }
func maskValues(b []byte) []byte { return valuePattern.ReplaceAll(b, []byte("?")) }

// Params SQL'deki yer tutucuları sayar.
func Params(q []byte) int { return bytes.Count(valuePattern.ReplaceAll(q, nil), []byte("?")) }

func keyword(q []byte) string {
	f := strings.FieldsFunc(string(q[:min(len(q), 64)]), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	if len(f) == 0 {
		return ""
	}
	return strings.ToUpper(f[0])
}

func isWrite(q []byte) bool {
	switch keyword(q) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	}
	return false
}

// isNeutral veri döndürmeyen bağlantı/transaction komutlarıdır; kayıtta olmasalar da OK denebilir.
func isNeutral(c wire.Command) bool {
	switch c.Op {
	case wire.ComPing, wire.ComInitDB, wire.ComResetConn, wire.ComStmtReset:
		return true
	case wire.ComQuery:
		switch keyword(c.Query) {
		case "SET", "USE", "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE":
			return true
		}
	}
	return false
}
