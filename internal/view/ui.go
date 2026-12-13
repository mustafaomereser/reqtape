package view

import (
	_ "embed"
	"html/template"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

//go:embed page.html
var page string

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"text": Text, "steps": Steps, "repeats": Repeats, "join": strings.Join,
	"local": func(t *tape.Tape) string { return t.Time.Local().Format(time.DateTime) },
	"percent": func(part int64, t *tape.Tape) float64 {
		return min(100, float64(part)/float64(max(t.DurationMS, 1))/10)
	},
}).Parse(page))

// Handler serves pages about the recordings in dir. Only requests for this
// address are answered: another site could otherwise point its name here and read
// the recordings from the visitor's browser.
func Handler(dir, addr string) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	mux := http.NewServeMux()
	render := func(w http.ResponseWriter, name string, data any) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := pages.ExecuteTemplate(w, name, data); err != nil {
			log.Print(err)
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		list, err := tape.List(dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		render(w, "list", list)
	})
	mux.HandleFunc("GET /{id}", func(w http.ResponseWriter, r *http.Request) {
		t, err := tape.Load(dir, r.PathValue("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		render(w, "recording", t)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr && r.Host != "localhost:"+port && r.Host != "127.0.0.1:"+port {
			http.Error(w, "unexpected host name", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
