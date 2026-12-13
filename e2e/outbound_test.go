package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/player"
	"github.com/mustafaomereser/reqtape/internal/recorder"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// proxyClient starts an outbound proxy and returns a client that uses it.
func proxyClient(t *testing.T, h http.Handler) *http.Client {
	t.Helper()
	ca, err := outbound.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go (&outbound.Proxy{CA: ca, Handler: h}).Serve(l)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.PEM)
	return &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: l.Addr().String()}),
			TLSClientConfig:   &tls.Config{RootCAs: pool},
			DisableKeepAlives: true,
		},
	}
}

// Needs no external programs: the app is a handler whose response describes what
// it saw, so an identical body means the calls behaved identically.
func TestOutbound(t *testing.T) {
	release := make(chan struct{})
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			io.Copy(w, r.Body)
		case "/chunks":
			for range 3 {
				io.WriteString(w, strings.Repeat("x", 40_000))
				http.NewResponseController(w).Flush()
			}
		case "/cut":
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "half")
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case "/drop":
			panic(http.ErrAbortHandler)
		case "/slow":
			<-release
		case "/head":
			w.Header().Set("Content-Length", "42")
		}
	}))
	defer api.Close()
	defer close(release)

	var client *http.Client
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, _ := strings.Cut(r.URL.Query().Get("call"), " ")
		req, _ := http.NewRequest(method, api.URL+path, strings.NewReader(r.URL.Query().Get("body")))
		res, err := client.Do(req)
		if err != nil {
			http.Error(w, "call failed", http.StatusInternalServerError)
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, res.Status+res.Header.Get("Content-Length")+string(body))
		if err != nil {
			io.WriteString(w, "read failed")
		}
	}))
	defer app.Close()
	appURL, _ := url.Parse(app.URL)

	for _, c := range []struct{ call, body string }{
		{"POST /echo", "hello"},
		{"GET /chunks", ""},
		{"GET /cut", ""},
		{"GET /drop", ""},
		{"GET /slow", ""},
		{"HEAD /head", ""},
	} {
		t.Run(c.call, func(t *testing.T) {
			dir := t.TempDir()
			rec := &recorder.Recorder{Dir: dir}
			pool := x509.NewCertPool()
			pool.AddCert(api.Certificate())
			client = proxyClient(t, rec.Outbound(&http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DisableCompression: true}))
			front := httptest.NewServer(rec.Handler(appURL))
			defer front.Close()
			res, err := http.Get(front.URL + "/?" + url.Values{"call": {c.call}, "body": {c.body}}.Encode())
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			front.Close() // waits until the recording is written

			tapes, err := tape.List(dir)
			if err != nil || len(tapes) != 1 || len(tapes[0].Calls) != 1 {
				t.Fatalf("expected one recording with one call: %v %v", tapes, err)
			}
			p := player.New(tapes[0])
			client = proxyClient(t, p.Outbound())
			got, err := p.Run(context.Background(), appURL.Host)
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict != player.StillFails || !got.SameBody || len(got.Unused)+len(got.Missing) != 0 {
				t.Errorf("replay differs: verdict %d, same body %t, unused %v, missing %v\nbody sizes: call %d, recorded %d, replayed %d", got.Verdict, got.SameBody, got.Unused, got.Missing, len(tapes[0].Calls[0].Body), len(tapes[0].Response.Body), len(got.Body))
			}
		})
	}
}
