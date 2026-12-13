package resp

import "testing"

func TestSlot(t *testing.T) {
	for key, want := range map[string]int{"foo": 12182, "bar": 5061, "{user1000}.following": Slot([]byte("user1000")), "{}x": Slot([]byte("{}x")), "123456789": 12739} {
		if got := Slot([]byte(key)); got != want {
			t.Errorf("%s: %d, want %d", key, got, want)
		}
	}
	split := func(s ...string) [][]byte {
		var out [][]byte
		for _, a := range s {
			out = append(out, []byte(a))
		}
		return out
	}
	for _, c := range []struct {
		args []string
		want int
	}{{[]string{"GET", "k"}, 1}, {[]string{"PING"}, -1}, {[]string{"EVAL", "s", "1", "k"}, 3}, {[]string{"EVAL", "s", "0"}, -1},
		{[]string{"XREAD", "COUNT", "2", "STREAMS", "s", "0"}, 4}, {[]string{"BLMPOP", "1", "2", "a", "b", "LEFT"}, 3}} {
		if got := KeyIndex(split(c.args...)); got != c.want {
			t.Errorf("%v: %d, want %d", c.args, got, c.want)
		}
	}
	slots, err := ParseSlots(ClusterReply(split("CLUSTER", "SLOTS"), "127.0.0.1:7000"), "x")
	if err != nil || len(slots) != 1 || slots[0] != (SlotRange{0, Slots - 1, "127.0.0.1:7000"}) {
		t.Errorf("%v %v", slots, err)
	}
}
