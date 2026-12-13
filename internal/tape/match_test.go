package tape

import (
	"testing"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/pgwire"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/wire"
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
			t.Errorf("%q: %v, want %v", c.asked, got, c.want)
		}
	}
}

func TestMatcherBinaryTimes(t *testing.T) {
	// The number 2 and a DATETIME.
	args := func(id, second byte) []byte {
		return []byte{0, 1, 0, 0, 0, 0, 1, 0x03, 0, 0x0c, 0, id, 0, 0, 0, 7, 0xea, 7, 1, 2, 3, 4, second}
	}
	query := []byte("SELECT * FROM a WHERE id = ? AND d < ?")
	for want, asked := range map[Kind][]byte{Exact: args(2, 5), TimeOnly: args(2, 6), Missing: args(3, 5)} {
		m := NewMatcher([]*Event{{Op: wire.ComStmtExecute, Query: query, Args: args(2, 5), Params: 2}}, nil)
		if _, got := m.Next(wire.Command{Op: wire.ComStmtExecute, Query: query, Args: asked, Params: 2}); got != want {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

func TestMatcherPostgres(t *testing.T) {
	for _, c := range []struct {
		recorded, asked string
		want            Kind
	}{
		{`INSERT INTO "a" VALUES ('x')`, `INSERT INTO "a" VALUES (E'it\'s')`, Shape},
		{`INSERT INTO "a" VALUES ('x')`, `INSERT INTO "b" VALUES ('x')`, Assumed},
		{`SELECT 1`, `INSERT INTO "b" VALUES ('x') RETURNING id`, Missing},
		{`SELECT 1`, `DEALLOCATE x`, Exact},
		{`SELECT 1`, `-- ping`, Exact},
		{`SELECT 1`, "-- note\nSELECT 2", Missing},
	} {
		m := NewMatcher([]*Event{{Op: pgwire.Query, Query: []byte(c.recorded)}}, nil)
		if _, got := m.Next(wire.Command{Op: pgwire.Query, Query: []byte(c.asked)}); got != c.want {
			t.Errorf("%q: %v, want %v", c.asked, got, c.want)
		}
	}
}

func TestMatcherRedis(t *testing.T) {
	for _, c := range []struct {
		recorded, asked string
		want            Kind
	}{
		{`GET "a"`, `GET "b"`, Missing},
		{`SET "lock" "t1" "NX"`, `SET "lock" "t2" "NX"`, Shape},
		{`SET "a" "1"`, `SET "b" "1"`, Assumed},
		{`EVAL "s" "1" "lock" "t1"`, `EVAL "s" "1" "lock" "t2"`, Shape},
		{`GET "a"`, `EVAL "s" "1" "lock" "t2"`, Missing},
		{`GET "a"`, `MULTI`, Exact},
	} {
		m := NewMatcher([]*Event{{Op: resp.Op, Query: []byte(c.recorded)}}, nil)
		if _, got := m.Next(wire.Command{Op: resp.Op, Query: []byte(c.asked)}); got != c.want {
			t.Errorf("%s: %v, want %v", c.asked, got, c.want)
		}
	}
}

func TestMatcherMongo(t *testing.T) {
	for _, c := range []struct {
		recorded, asked string
		want            Kind
	}{
		{`{"find":"a","filter":{"x":1}}`, `{"find":"a","filter":{"x":2}}`, Missing},
		{`{"find":"a","filter":{"d":{"$date":"2026-01-01 10:00:00.123"}}}`, `{"find":"a","filter":{"d":{"$date":"2026-01-02 11:00:00.456"}}}`, TimeOnly},
		{`{"insert":"a","documents":[{"x":1}]}`, `{"insert":"a","documents":[{"y":2}]}`, Shape},
		{`{"insert":"a","documents":[{"x":1}]}`, `{"insert":"b","documents":[{"x":1}]}`, Assumed},
		{`{"ping":1}`, `{"findAndModify":"a"}`, Missing},
		{`{"find":"a"}`, `{"ping":1}`, Exact},
	} {
		m := NewMatcher([]*Event{{Op: mongowire.Op, Query: []byte(c.recorded)}}, nil)
		if _, got := m.Next(wire.Command{Op: mongowire.Op, Query: []byte(c.asked)}); got != c.want {
			t.Errorf("%s: %v, want %v", c.asked, got, c.want)
		}
	}
}

func TestMatcherConsumesInOrder(t *testing.T) {
	a, b := &Event{Op: wire.ComQuery, Query: []byte("SELECT 1")}, &Event{Op: wire.ComQuery, Query: []byte("SELECT 1")}
	m := NewMatcher([]*Event{a, b}, nil)
	x, _ := m.Next(q("SELECT 1"))
	y, _ := m.Next(q("SELECT 1"))
	if x != a || y != b {
		t.Error("events were not consumed in order")
	}
	if _, k := m.Next(q("SELECT 1")); k != Missing {
		t.Error("a consumed event was reused")
	}
}

func TestLoadRejectsPath(t *testing.T) {
	if _, err := Load(t.TempDir(), "../../x"); err == nil {
		t.Error("an ID containing a path was accepted")
	}
}
