package main

import (
	"flag"
	"slices"
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	set := &settings{}
	fs.Var(set, "set", "")
	db, workers := fs.String("db", "", ""), fs.Int("workers", 4, "")
	if err := fs.Parse([]string{"--set", "A=flag", "--db", "flag:1"}); err != nil {
		t.Fatal(err)
	}
	command, err := applyConfig(fs, []byte(`{"cmd": ["node", "app.js"], "set": ["A=file", "B=1"], "db": "file:1", "workers": 2, "redis": "x:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(command, []string{"node", "app.js"}) || *db != "flag:1" || *workers != 2 || strings.Join(*set, " ") != "A=file B=1 A=flag" {
		t.Errorf("%q %s %d %q", command, *db, *workers, *set)
	}
	for _, bad := range []string{`{"dbb": "x"}`, `{"cmd": "node app.js"}`, `{"workers": "many"}`, `{"workers": [1, 2]}`, `{"set": ["A"]}`, `{"workers": null}`} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		fs.Int("workers", 4, "")
		fs.Var(&settings{}, "set", "")
		if _, err := applyConfig(fs, []byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}
