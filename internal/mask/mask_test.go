package mask

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/wire"
)

func TestSensitive(t *testing.T) {
	m := newMasker([]string{"customers.name", "x_*"}, []string{"page_token"})
	for name, want := range map[string]bool{
		"password": true, "user_email": true, "userEmail": true, "user[password]": true, "X-Api-Key": true,
		"first_name": true, "PHPSESSID": false, "email_verified": false, "name": false, "token_type": false,
		"customers.name": true, "orders.name": false, "x_ref": true, "page_token": false, "passenger": false,
	} {
		table, column, ok := strings.Cut(name, ".")
		if !ok {
			table, column = "", name
		}
		if got := m.sensitive(table, column); got != want {
			t.Errorf("%s: got %t, want %t", name, got, want)
		}
	}
}

func TestScramble(t *testing.T) {
	m := newMasker(nil, nil)
	a, b := m.scramble([]byte("Ada.Byron@Example.com")), m.scramble([]byte("ADA.BYRON@EXAMPLE.COM"))
	if !strings.EqualFold(string(a), string(b)) {
		t.Errorf("letter case changed the substitute: %s %s", a, b)
	}
	if a[3] != '.' || a[9] != '@' || a[0] < 'A' || a[0] > 'Z' {
		t.Errorf("shape was not kept: %s", a)
	}
	if card := m.scramble([]byte("4111 1111 1111 1111")); !isCard(card) || string(card) == "4111 1111 1111 1111" {
		t.Errorf("card is not valid after masking: %s", card)
	}
}

func lenenc(parts ...string) []byte {
	var b []byte
	for _, p := range parts {
		b = append(append(b, byte(len(p))), p...)
	}
	return b
}

func column(table, name string) []byte {
	return append(lenenc("def", "db", table, table, name, name), 12, 45, 0, 0, 0, 0, 0, 0xfd, 0, 0, 0, 0, 0)
}

func TestTape(t *testing.T) {
	const email, secret, name = "ada@example.com", "s3cret/şifre", "O'Ada \"Byron\""
	esc := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	z.Write([]byte(`{"owner":{"email":"` + email + `"},"id":7}`))
	z.Close()
	eof := []byte{0xfe, 0, 0, 2, 0}
	params := append([]byte{0, 1, 0, 0, 0, 0, 1, 0xfd, 0, 0x08, 0}, lenenc(strings.ToUpper(email))...)
	params = append(params, 1, 2, 3, 4, 5, 6, 7, 8)

	in := &tape.Tape{
		Request: tape.Request{
			Method: "POST", URI: "/users/ada%40example.com?lang=en&api_key=abcdef123456",
			Header: http.Header{"Content-Type": {"application/json"}, "Cookie": {"lang=en; s=0123456789abcdef0123"}, "Authorization": {"Bearer tok-abcdef-9"}},
			Body:   []byte(`{"email": "` + email + `", "password": "s3cret\/şifre", "full_name":` + esc(name) + `, "amount": 5}`),
		},
		Response: tape.Response{Status: 500, Type: "text/html", Body: []byte("<p>no user " + email + "</p>")},
		Calls: []*tape.Call{{
			Method: "GET", URL: "https://api.test/u?q=ada%40example.com", Status: 200,
			Header: http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/json"}}, Body: zipped.Bytes(),
		}},
		Events: []*tape.Event{
			{Op: wire.ComQuery, Query: []byte(`SELECT email FROM users WHERE email = 'ada@example.com' AND pw='s3cret/şifre' AND n='O\'Ada \"Byron\"' AND type='admin'`),
				Response: [][]byte{{2}, column("users", "email"), column("users", "note"), eof, lenenc(email, `{"phone":"5551234567"}`), eof}},
			{Op: wire.ComStmtExecute, Query: []byte("SELECT ?, ?"), Params: 2, Args: params,
				Response: [][]byte{append([]byte{0xff, 0x26, 0x04}, "#23000Duplicate entry 'ada@example.com'"...)}},
		},
	}
	before, _ := json.Marshal(in)
	out, err := Tape(in, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(in); !bytes.Equal(before, after) {
		t.Error("the input was modified")
	}

	var all bytes.Buffer // everything that ends up on disk, undecoded
	all.WriteString(out.Request.URI)
	for _, v := range out.Request.Header {
		all.WriteString(strings.Join(v, " "))
	}
	all.Write(out.Request.Body)
	all.Write(out.Response.Body)
	all.WriteString(out.Calls[0].URL)
	all.Write(out.Calls[0].Body)
	for _, e := range out.Events {
		all.Write(e.Query)
		all.WriteString(e.SQL)
		all.Write(e.Args)
		all.Write(bytes.Join(e.Response, nil))
	}
	low := strings.ToLower(all.String())
	for _, leak := range []string{"ada@", "ada%40", "example.com", "s3cret", "şifre", "015f", "byron", "abcdef", "5551234567"} {
		if strings.Contains(low, leak) {
			t.Errorf("%q leaked:\n%s", leak, all.String())
		}
	}

	// The same value has the same substitute everywhere.
	var body struct {
		Email, Password string
		Full_name       string
		Amount          int
	}
	if err := json.Unmarshal(out.Request.Body, &body); err != nil || body.Amount != 5 {
		t.Fatalf("request body is damaged: %v\n%s", err, out.Request.Body)
	}
	for what, where := range map[string]string{
		"result set": string(out.Events[0].Response[4]), "SQL": string(out.Events[0].Query), "page": string(out.Response.Body),
		"API response": string(out.Calls[0].Body), "error": string(out.Events[1].Response[0]),
	} {
		if !strings.Contains(where, body.Email) {
			t.Errorf("%s does not contain the substitute %s: %q", what, body.Email, where)
		}
	}
	if !bytes.Contains(out.Events[1].Args, []byte(strings.ToUpper(body.Email))) || !bytes.HasSuffix(out.Events[1].Args, []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Errorf("parameters: %q", out.Events[1].Args)
	}
	query := string(out.Events[0].Query)
	for _, keep := range []string{"SELECT email FROM users WHERE email = '", "type='admin'", "pw='" + body.Password + "'", `\"`} {
		if !strings.Contains(query, keep) {
			t.Errorf("SQL lacks %q: %s", keep, query)
		}
	}
	if !strings.Contains(out.Request.URI, "lang=en") || !strings.HasPrefix(out.Request.URI, "/users/") {
		t.Errorf("URI: %s", out.Request.URI)
	}
}

func TestTapeFailsClosed(t *testing.T) {
	for name, in := range map[string]*tape.Tape{
		"cursor":   {Events: []*tape.Event{{Op: wire.ComStmtFetch, Response: [][]byte{{0}}}}},
		"garbage":  {Events: []*tape.Event{{Op: wire.ComQuery, Response: [][]byte{{1}, {9, 9}}}}},
		"encoding": {Response: tape.Response{Encoding: "br", Body: []byte("x")}},
	} {
		if _, err := Tape(in, nil, nil); err == nil {
			t.Errorf("%s: undecodable recording was accepted", name)
		}
	}
}
