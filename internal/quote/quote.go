// Package quote writes binary values as readable text and finds them again.
package quote

import (
	"regexp"
	"strconv"
)

func Append(out, v []byte) []byte { return strconv.AppendQuote(out, string(v)) }

var pattern = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// Map rewrites every quoted value in b. f gets the position of the value.
func Map(b []byte, f func(i int, v []byte) []byte) ([]byte, error) {
	var err error
	i := -1
	out := pattern.ReplaceAllFunc(b, func(q []byte) []byte {
		i++
		s, e := strconv.Unquote(string(q))
		if e != nil {
			err = e
			return q
		}
		return Append(nil, f(i, []byte(s)))
	})
	return out, err
}
