package recorder

import (
	"os"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

func TestLimits(t *testing.T) {
	l := &Limits{PerFailure: 2, Total: 2}
	failure := func(uri string, status int) *tape.Tape {
		return &tape.Tape{Request: tape.Request{Method: "GET", URI: uri}, Response: tape.Response{Status: status}}
	}
	for i, c := range []struct {
		uri    string
		status int
		want   bool
	}{
		{"/user/1?a=b", 500, true}, {"/user/22", 500, true}, {"/user/333?x", 500, false},
		{"/user/1", 502, true}, {"/users", 500, true},
	} {
		if got := l.allow(failure(c.uri, c.status)); got != c.want {
			t.Errorf("%d: %s %d: %v", i, c.uri, c.status, got)
		}
	}
	for _, times := range l.seen {
		for i := range times {
			times[i] = times[i].Add(-2 * time.Hour)
		}
	}
	if !l.allow(failure("/user/1", 500)) {
		t.Error("still refused after an hour")
	}

	dir := t.TempDir()
	for i, id := range []string{"00000003", "00000001", "00000002"} {
		if err := tape.Save(dir, &tape.Tape{Version: tape.Version, ID: id}); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		if err := os.Chtimes(dir+"/"+id+".json", at, at); err != nil {
			t.Fatal(err)
		}
	}
	l.trim(dir)
	if _, err := tape.Load(dir, "00000003"); err == nil {
		t.Error("the oldest recording is still there")
	}
	if list, _ := tape.List(dir); len(list) != 2 {
		t.Errorf("%d recordings, want 2", len(list))
	}
}
