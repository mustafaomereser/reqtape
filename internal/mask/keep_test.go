package mask

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Signed cookies are only valid unchanged, so it must be possible to keep them.
func TestKeep(t *testing.T) {
	const signed, other = "ada%7C1797127556%7C0123456789abcdef", "fedcba9876543210fedc"
	const hash = "$wp$2y$10$abcdefghijklmnopqrstuuABCDEFGHIJKLMNOPQRSTUVWXYZ01234"
	in := &tape.Tape{Request: tape.Request{Method: "POST", URI: "/",
		Header: http.Header{"Cookie": {"sid=" + other + "; login_5f=" + signed}, "Content-Type": {"application/json"}},
		Body:   []byte(`{"user_pass":"` + hash + `","password":"hunter2"}`)}}
	for _, keep := range []bool{false, true} {
		var list []string
		if keep {
			list = []string{"login_*", "user_pass"}
		}
		out, err := Tape(in, nil, list)
		if err != nil {
			t.Fatal(err)
		}
		cookies, body := out.Request.Header.Get("Cookie"), string(out.Request.Body)
		if strings.Contains(cookies, signed) != keep || strings.Contains(body, hash) != keep {
			t.Errorf("keep %t: %s %s", keep, cookies, body)
		}
		if strings.Contains(cookies, other) || strings.Contains(body, "hunter2") {
			t.Errorf("keep %t: other secrets were kept: %s %s", keep, cookies, body)
		}
	}
}

func TestOutboundHeaders(t *testing.T) {
	in := &tape.Tape{Request: tape.Request{Method: "GET", URI: "/"}, Calls: []*tape.Call{{Method: "GET", URL: "https://api.test/",
		RequestHeader: http.Header{"Authorization": {"Bearer sk-live-0123456789"}, "X-Api-Key": {"key-abcdef123456"}, "Accept": {"application/json"}}}}}
	out, err := Tape(in, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := out.Calls[0].RequestHeader
	if strings.Contains(h.Get("Authorization"), "0123456789") || strings.Contains(h.Get("X-Api-Key"), "abcdef123456") || h.Get("Accept") != "application/json" {
		t.Errorf("headers: %v", h)
	}
}
