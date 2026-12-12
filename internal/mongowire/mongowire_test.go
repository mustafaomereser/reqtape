package mongowire

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

func message(id, to int32, code uint32, body []byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, uint32(16+len(body)))
	out = binary.LittleEndian.AppendUint32(out, uint32(id))
	out = binary.LittleEndian.AppendUint32(out, uint32(to))
	return append(binary.LittleEndian.AppendUint32(out, code), body...)
}

func format(t *testing.T, raw []byte) string {
	t.Helper()
	m, err := Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Format()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Drivers may send the documents of an insert inside the command or next to it.
func TestSections(t *testing.T) {
	doc := Document(String("a", "x\"<"), Date("d", time.UnixMilli(1500)))
	lsid := Nested("lsid", Int("id", 1))
	inside := append([]byte{0, 0, 0, 0, 0}, Document(String("insert", "c"), Array("documents", [][]byte{doc}), lsid, String("$db", "x"))...)
	sequence := append([]byte("\x00\x00\x00\x00documents\x00"), doc...)
	binary.LittleEndian.PutUint32(sequence, uint32(len(sequence)))
	beside := append([]byte{0, 0, 0, 0, 0}, Document(String("insert", "c"), lsid, String("$db", "x"))...)
	beside = append(append(beside, 1), sequence...)

	want := `{"insert":"c","documents":[{"a":"x\"<","d":{"$date":"1970-01-01 00:00:01.500"}}],"$db":"x"}`
	for _, body := range [][]byte{inside, beside} {
		if got := format(t, message(1, 0, opMsg, body)); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

func TestLegacyHandshake(t *testing.T) {
	body := append([]byte("\x00\x00\x00\x00admin.$cmd\x00\x00\x00\x00\x00\xff\xff\xff\xff"), Document(Int("isMaster", 1))...)
	m, err := Read(bytes.NewReader(message(7, 0, opQuery, body)))
	if err != nil || m.Name() != "isMaster" {
		t.Fatalf("%v %v", m, err)
	}
	var b bytes.Buffer
	if err := Write(&b, m.Answer(1, Document(Double("ok", 1)))); err != nil {
		t.Fatal(err)
	}
	if code := binary.LittleEndian.Uint32(b.Bytes()[12:]); code != opReply {
		t.Errorf("answered with message type %d", code)
	}
	if a, err := Read(&b); err != nil || a.To != 7 || a.Name() != "ok" {
		t.Errorf("%v %v", a, err)
	}
}

func TestSingle(t *testing.T) {
	doc, err := Single(Document(String("setName", "rs0"), String("me", "db.internal:27017"), Int("maxWireVersion", 21)))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := JSON(doc); string(b) != `{"maxWireVersion":21,"msg":"isdbgrid"}` {
		t.Errorf("got %s", b)
	}
}

func TestMap(t *testing.T) {
	in := Document(String("token", "abc"), Nested("user", String("token", "def"), String("name", "ada")),
		Element{kindArray, "token", Document(String("0", "ghi"), Int("1", 5))}, Element{kindObjectID, "_id", make([]byte, 12)})
	before := bytes.Clone(in)
	out, err := Map(in, func(name string, v []byte) []byte {
		if name == "token" {
			return []byte(strings.ToUpper(string(v)) + "!")
		}
		return v
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := JSON(out); string(b) != `{"token":"ABC!","user":{"token":"DEF!","name":"ada"},"token":["GHI!",5],"_id":{"$oid":"000000000000000000000000"}}` {
		t.Errorf("got %s", b)
	}
	if !bytes.Equal(in, before) {
		t.Error("the input was modified")
	}
}

func TestMalformed(t *testing.T) {
	for name, doc := range map[string][]byte{
		"empty": {}, "wrong length": {9, 0, 0, 0, 0}, "long string": Document(Element{kindString, "a", []byte{255, 0, 0, 0, 'x', 0}}),
		"negative string": Document(Element{kindString, "a", []byte{255, 255, 255, 255, 0}}), "short string": Document(Element{kindString, "a", []byte{0, 0, 0, 0}}),
		"unknown type": Document(Element{0x55, "a", nil}), "cut number": Document(Element{kindInt64, "a", []byte{1}}),
	} {
		if _, err := JSON(doc); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := Map(doc, func(_ string, v []byte) []byte { return v }); err == nil {
			t.Errorf("%s: accepted by Map", name)
		}
	}
	deep := Document()
	for range 1000 {
		deep = Document(Element{kindDocument, "a", deep})
	}
	if _, err := JSON(deep); err == nil {
		t.Error("endless nesting was accepted")
	}
}
