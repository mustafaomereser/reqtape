package wire

import (
	"slices"
	"testing"
)

func TestParamTexts(t *testing.T) {
	// INT -2, unsigned TINYINT 200, NULL, VARCHAR, DATETIME
	args := []byte{0, 1, 0, 0, 0, 0b100, 1, 0x03, 0, 0x01, 0x80, 0x03, 0, 0xfd, 0, 0x0c, 0,
		0xfe, 0xff, 0xff, 0xff, 200, 2, 'h', 'i', 7, 0xea, 7, 12, 13, 4, 5, 6}
	want := []string{"-2", "200", "NULL", `"hi"`, "2026-12-13 04:05:06"}
	if got := ParamTexts(args, 5); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	for n := range args {
		ParamTexts(args[:n], 5) // must not panic
	}
}
