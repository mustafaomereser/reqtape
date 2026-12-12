package pgwire

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func i16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) }
func i32(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func rowDescription(fields ...field) Message {
	m := join([]byte{RowDescription}, i16(len(fields)))
	for _, f := range fields {
		format := 0
		if f.binary {
			format = 1
		}
		m = join(m, []byte(f.name), []byte{0}, i32(0), i16(0), i32(int(f.oid)), i16(0), i32(0), i16(format))
	}
	return m
}

func dataRow(values ...[]byte) Message {
	m := join([]byte{DataRow}, i16(len(values)))
	for _, v := range values {
		m = appendValue(m, v)
	}
	return m
}

func TestMessage(t *testing.T) {
	var b bytes.Buffer
	for _, m := range []Message{New(Query, []byte("SELECT 1\x00")...), New(Sync)} {
		if err := Write(&b, m); err != nil {
			t.Fatal(err)
		}
		got, err := Read(&b)
		if err != nil || !bytes.Equal(got, m) {
			t.Errorf("%q became %q: %v", m, got, err)
		}
	}
	if _, err := Read(strings.NewReader("Q\x00\x00\x00\x01")); err == nil {
		t.Error("an impossible length was accepted")
	}
}

func TestArgs(t *testing.T) {
	s := NewSession()
	types := join(i32(23), i32(oidTimestamptz), i32(oidDate), i32(25))
	st, err := s.Parse(join([]byte("Pq\x00SELECT\x00"), i16(4), types))
	if err != nil {
		t.Fatal(err)
	}
	bind := func(micros int64) *Portal {
		p, err := s.Bind(join([]byte("B\x00q\x00"), i16(4), i16(0), i16(1), i16(1), i16(0), i16(4),
			appendValue(nil, []byte("5")), appendValue(nil, binary.BigEndian.AppendUint64(nil, uint64(micros))),
			appendValue(nil, i32(-1)), appendValue(nil, nil), i16(1), i16(1)))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got, want := string(bind(1500000).Args(0)), `"5", "2000-01-01 00:00:01.500000", "1999-12-31", NULL formats [1]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := string(bind(-1).Args(10)); !strings.Contains(got, "1999-12-31 23:59:59.999999") || !strings.HasSuffix(got, " limit 10") {
		t.Errorf("got %s", got)
	}
	// Results are requested in binary, which the statement itself does not know.
	st.Fields = rowDescription(field{name: "a", oid: 25})
	if f, ok := parseFields(bind(0).Fields()); !ok || !f[0].binary {
		t.Errorf("result formats were not applied: %v", f)
	}
	if f, _ := parseFields(st.Fields); f[0].binary {
		t.Error("the statement was modified")
	}
	if _, err := s.Bind(New(Bind, []byte("\x00q\x00\x00\x09")...)); err == nil {
		t.Error("a truncated message was accepted")
	}
}

func TestMapArgs(t *testing.T) {
	got, err := MapArgs([]byte(`"a\"b\x00", NULL, "x" formats [1]`), bytes.ToUpper)
	if want := `"A\"B\x00", NULL, "X" formats [1]`; err != nil || string(got) != want {
		t.Errorf("got %s: %v", got, err)
	}
}

func TestMapResponse(t *testing.T) {
	array := func(s string) []byte {
		return join(i32(1), i32(1), i32(25), i32(2), i32(1), appendValue(nil, []byte(s)), appendValue(nil, nil))
	}
	in := [][]byte{
		rowDescription(field{"id", 23, true}, field{"a", 25, false}, field{"b", oidJSONB, true}, field{"c", 1009, true}, field{"d", oidBytea, false}, field{"e", 25, true}),
		dataRow([]byte("abcd"), []byte("text"), []byte("\x01{}x"), array("ada"), []byte(`\x6869`), nil),
		New(Complete, []byte("SELECT 1\x00")...),
		Fail("23505", "duplicate ada"),
	}
	before := bytes.Clone(in[1])
	out, err := MapResponse(in, func(_ string, v []byte) []byte { return bytes.ToUpper(v) }, bytes.ToUpper)
	if err != nil {
		t.Fatal(err)
	}
	if want := dataRow([]byte("abcd"), []byte("TEXT"), []byte("\x01{}X"), array("ADA"), []byte(`\x4849`), nil); !bytes.Equal(out[1], want) {
		t.Errorf("got  %q\nwant %q", out[1], want)
	}
	if want := Fail("23505", "DUPLICATE ADA"); !bytes.Equal(out[3], want) {
		t.Errorf("got %q", out[3])
	}
	if !bytes.Equal(in[1], before) {
		t.Error("the input was modified")
	}
	for name, bad := range map[string][][]byte{
		"unknown columns": {dataRow([]byte("x"))},
		"missing column":  {rowDescription(field{name: "a"}), dataRow()},
		"cut off":         {rowDescription(field{name: "a"}), dataRow([]byte("xyz"))[:8]},
		"copy":            {New(CopyOut), New(CopyData, 'x')},
	} {
		if _, err := MapResponse(bad, unchanged, bytes.ToUpper); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func unchanged(_ string, v []byte) []byte { return v }
