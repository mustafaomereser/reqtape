package mask

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// visitor sees every value of a document with the name of its field and returns
// a replacement of the same length.
type visitor func(name string, value []byte) []byte

// unit is one step of an encoded string: raw is how it is written, val the bytes
// it stands for. Masking rewrites only the units that change, which leaves the
// encoding exactly as the app itself would have produced it.
type unit struct{ raw, val []byte }

func rewrite(raw []byte, units []unit, f func([]byte) []byte) []byte {
	var val []byte
	for _, u := range units {
		val = append(val, u.val...)
	}
	masked := f(val)
	if bytes.Equal(masked, val) {
		return raw
	}
	var out []byte
	for _, u := range units {
		n := len(u.val)
		if bytes.Equal(masked[:n], u.val) {
			out = append(out, u.raw...)
		} else {
			out = append(out, masked[:n]...)
		}
		masked = masked[n:]
	}
	return out
}

func jsonUnits(s []byte) []unit {
	var out []unit
	for i := 0; i < len(s); {
		if s[i] != '\\' || i+1 >= len(s) {
			out = append(out, unit{s[i : i+1], s[i : i+1]})
			i++
			continue
		}
		if s[i+1] != 'u' || i+6 > len(s) {
			v := s[i+1]
			if j := strings.IndexByte("bfnrt", v); j >= 0 {
				v = "\b\f\n\r\t"[j]
			}
			out = append(out, unit{s[i : i+2], []byte{v}})
			i += 2
			continue
		}
		hex := func(at int) rune {
			if at+6 > len(s) || s[at] != '\\' || s[at+1] != 'u' {
				return utf8.RuneError
			}
			n, err := strconv.ParseUint(string(s[at+2:at+6]), 16, 16)
			if err != nil {
				return utf8.RuneError
			}
			return rune(n)
		}
		r, size := hex(i), 6
		if utf16.IsSurrogate(r) {
			r, size = utf16.DecodeRune(r, hex(i+6)), 12
			if r == utf8.RuneError {
				size = 6
			}
		}
		out = append(out, unit{s[i : i+size], utf8.AppendRune(nil, r)})
		i += size
	}
	return out
}

func urlUnits(s []byte, plus bool) []unit {
	var out []unit
	for i := 0; i < len(s); {
		if s[i] == '%' && i+3 <= len(s) {
			if n, err := strconv.ParseUint(string(s[i+1:i+3]), 16, 8); err == nil {
				out = append(out, unit{s[i : i+3], []byte{byte(n)}})
				i += 3
				continue
			}
		}
		v := s[i : i+1]
		if plus && s[i] == '+' {
			v = []byte{' '}
		}
		out = append(out, unit{s[i : i+1], v})
		i++
	}
	return out
}

func sqlUnits(s []byte, backslash bool) []unit {
	var out []unit
	for i := 0; i < len(s); {
		switch {
		case backslash && s[i] == '\\' && i+1 < len(s):
			v := s[i+1]
			if j := strings.IndexByte("0bnrtZ", v); j >= 0 {
				v = "\x00\b\n\r\t\x1a"[j]
			}
			out = append(out, unit{s[i : i+2], []byte{v}})
			i += 2
		case i+1 < len(s) && s[i] == '\'' && s[i+1] == '\'':
			out = append(out, unit{s[i : i+2], s[i : i+1]})
			i += 2
		default:
			out = append(out, unit{s[i : i+1], s[i : i+1]})
			i++
		}
	}
	return out
}

// jsonValues visits the strings and numbers of a JSON document. Values in an
// array carry the name of the array.
func jsonValues(b []byte, visit visitor) ([]byte, bool) {
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) == 0 || t[0] != '{' && t[0] != '[' {
		return b, false
	}
	type level struct {
		object, value bool // value: the next token in an object is a value
		name          string
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out []byte
	stack := []level{{}}
	copied, prev := 0, 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return b, false
		}
		end := int(dec.InputOffset())
		start := prev
		for start < end && strings.IndexByte(" \t\r\n:,", b[start]) >= 0 {
			start++
		}
		prev = end
		top := &stack[len(stack)-1]
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				name := top.name
				top.value = false
				stack = append(stack, level{object: d == '{', name: name})
			default:
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if top.object && !top.value {
			top.name, _ = tok.(string)
			top.value = true
			continue
		}
		top.value = false
		raw := b[start:end]
		var masked []byte
		switch tok.(type) {
		case string:
			inner := raw[1 : len(raw)-1]
			m := rewrite(inner, jsonUnits(inner), func(v []byte) []byte { return visit(top.name, v) })
			masked = append(append([]byte{'"'}, m...), '"')
		case json.Number:
			if bytes.ContainsAny(raw, "eE") {
				continue
			}
			masked = visit(top.name, raw)
		default:
			continue
		}
		out = append(append(out, b[copied:start]...), masked...)
		copied = end
	}
	if len(stack) != 1 {
		return b, false
	}
	return append(out, b[copied:]...), true
}

// formValues visits the values of a query string or an urlencoded body.
func formValues(b []byte, visit visitor) []byte {
	pairs := bytes.Split(b, []byte("&"))
	for i, p := range pairs {
		k, v, ok := bytes.Cut(p, []byte("="))
		if !ok {
			continue
		}
		name, err := url.QueryUnescape(string(k))
		if err != nil {
			name = string(k)
		}
		v = rewrite(v, urlUnits(v, true), func(v []byte) []byte { return visit(name, v) })
		pairs[i] = append(append(bytes.Clone(k), '='), v...)
	}
	return bytes.Join(pairs, []byte("&"))
}

// uri visits the path segments and query values of a URL.
func uri(s string, visit visitor) string {
	s, query, hasQuery := strings.Cut(s, "?")
	prefix := ""
	if i := strings.Index(s, "://"); i >= 0 {
		if j := strings.IndexByte(s[i+3:], '/'); j >= 0 {
			prefix, s = s[:i+3+j], s[i+3+j:]
		} else {
			prefix, s = s, ""
		}
	}
	segments := strings.Split(s, "/")
	for i, seg := range segments {
		b := []byte(seg)
		segments[i] = string(rewrite(b, urlUnits(b, false), func(v []byte) []byte { return visit("", v) }))
	}
	s = prefix + strings.Join(segments, "/")
	if hasQuery {
		s += "?" + string(formValues([]byte(query), visit))
	}
	return s
}

func multipartValues(b []byte, boundary string, visit visitor) ([]byte, bool) {
	var out bytes.Buffer
	w := multipart.NewWriter(&out)
	if w.SetBoundary(boundary) != nil {
		return b, false
	}
	r := multipart.NewReader(bytes.NewReader(b), boundary)
	for {
		p, err := r.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return b, false
		}
		v, err := io.ReadAll(p)
		if err != nil {
			return b, false
		}
		if p.FileName() == "" || utf8.Valid(v) {
			v = visit(p.FormName(), v)
		}
		dst, err := w.CreatePart(p.Header)
		if err != nil {
			return b, false
		}
		dst.Write(v)
	}
	w.Close()
	return out.Bytes(), true
}

// document visits the values of an HTTP body in whatever format it is.
func document(b []byte, contentType string, visit visitor) []byte {
	if len(b) == 0 {
		return b
	}
	if out, ok := jsonValues(b, visit); ok {
		return out
	}
	kind, params, _ := mime.ParseMediaType(contentType)
	switch {
	case kind == "application/x-www-form-urlencoded":
		return formValues(b, visit)
	case kind == "multipart/form-data":
		if out, ok := multipartValues(b, params["boundary"], visit); ok {
			return out
		}
	}
	if utf8.Valid(b) {
		return visit("", b)
	}
	return b // images and other binary content
}
