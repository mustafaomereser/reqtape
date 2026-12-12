package tape

import (
	"testing"

	"replay/internal/wire"
)

func q(s string) wire.Command { return wire.Command{Op: wire.ComQuery, Query: []byte(s)} }

func TestMatcher(t *testing.T) {
	for _, c := range []struct {
		recorded, asked string
		want            Kind
	}{
		{"SELECT 1", "SELECT 1", Exact},
		{"SELECT * FROM a WHERE d < '2026-01-01 10:00:00'", "SELECT * FROM a WHERE d < '2026-01-02 11:30:00'", TimeOnly},
		{"SELECT * FROM a WHERE id = 5", "SELECT * FROM a WHERE id = 6", Missing},
		{"INSERT INTO t VALUES ('abc')", "INSERT INTO t VALUES ('x''y')", Shape},
		{"SELECT 1", "INSERT INTO t VALUES (1)", Assumed},
		{"SELECT 1", "SET NAMES utf8mb4", Exact},
		{"SELECT 1", "SELECT 2", Missing},
	} {
		m := NewMatcher([]*Event{{Op: wire.ComQuery, Query: []byte(c.recorded)}}, nil)
		if _, got := m.Next(q(c.asked)); got != c.want {
			t.Errorf("%q: %v, beklenen %v", c.asked, got, c.want)
		}
	}
}

func TestMatcherConsumesInOrder(t *testing.T) {
	a, b := &Event{Op: wire.ComQuery, Query: []byte("SELECT 1")}, &Event{Op: wire.ComQuery, Query: []byte("SELECT 1")}
	m := NewMatcher([]*Event{a, b}, nil)
	x, _ := m.Next(q("SELECT 1"))
	y, _ := m.Next(q("SELECT 1"))
	if x != a || y != b {
		t.Error("olaylar sırayla tüketilmedi")
	}
	if _, k := m.Next(q("SELECT 1")); k != Missing {
		t.Error("tükenen kayıt tekrar kullanıldı")
	}
}

func TestLoadRejectsPath(t *testing.T) {
	if _, err := Load(t.TempDir(), "../../x"); err == nil {
		t.Error("yol içeren kayıt numarası kabul edildi")
	}
}
