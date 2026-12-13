package recorder

import (
	"bytes"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Outbound forwards and records the calls the app makes to other services.
func (r *Recorder) Outbound(transport http.RoundTripper) http.Handler {
	tunnel := &httputil.ReverseProxy{Transport: transport, Rewrite: func(p *httputil.ProxyRequest) { p.Out.URL = p.In.URL }}
	h2c := transport // gRPC without TLS speaks HTTP/2 without asking first
	if t, ok := transport.(*http.Transport); ok {
		c := t.Clone()
		c.Protocols = new(http.Protocols)
		c.Protocols.SetUnencryptedHTTP2(true)
		h2c = c
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isUpgrade(req) {
			log.Printf("outbound WebSocket to %s: passed through, not recorded", req.URL.Host)
			tunnel.ServeHTTP(w, req)
			return
		}
		out := req.Clone(req.Context())
		out.RequestURI = ""
		// A gRPC call may stream both ways at once, with the app waiting for
		// answers before it sends more, so its body is passed on as it comes.
		streamed := isGRPC(req.Header)
		var sent *limitedBuffer
		var body []byte
		if streamed {
			sent = &limitedBuffer{r: req.Body, max: maxRequestBody, full: func() { r.reject("outbound request body too large") }}
			out.Body, out.ContentLength = io.NopCloser(sent), -1
		} else {
			var err error
			if body, err = io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1)); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
		switch {
		case streamed:
		case len(body) > maxRequestBody:
			r.reject("outbound request body too large")
			out.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), req.Body))
		case len(body) == 0:
			out.Body, out.ContentLength = nil, 0
		default:
			out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		}
		if _, ok := out.Header["User-Agent"]; !ok {
			out.Header["User-Agent"] = nil // keep Go from adding its own
		}

		header := req.Header.Clone()
		header.Del("Proxy-Authorization")
		rec := r.startCall(&tape.Call{Method: req.Method, URL: req.URL.String(), RequestHeader: header, RequestBody: body})
		if r.ReadOnly && req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != http.MethodOptions {
			log.Printf("outbound %s %s: blocked, recording is read-only", req.Method, req.URL.Host)
			rec.update(func(c *tape.Call) { c.Error = "blocked while recording read-only" })
			panic(http.ErrAbortHandler)
		}
		via := transport
		if req.ProtoMajor == 2 && req.URL.Scheme == "http" {
			via = h2c
		}
		res, err := via.RoundTrip(out)
		if err != nil {
			log.Printf("outbound %s %s: %v", req.Method, req.URL.Host, err)
			rec.update(func(c *tape.Call) { c.Error = err.Error() })
			panic(http.ErrAbortHandler) // the app sees a broken connection
		}
		defer res.Body.Close()
		outbound.StripHopHeaders(res.Header)
		maps.Copy(w.Header(), res.Header)
		rec.update(func(c *tape.Call) { c.Status, c.Header = res.StatusCode, res.Header.Clone() })
		w.WriteHeader(res.StatusCode)

		buf := make([]byte, 32<<10)
		var total int64
		for {
			n, err := res.Body.Read(buf)
			total += int64(n)
			// Record before forwarding: once the app has the last byte it may
			// finish the request, which closes the tape.
			rec.update(func(c *tape.Call) {
				c.Body = append(c.Body, buf[:n]...)
				if err == io.EOF || res.ContentLength > 0 && total == res.ContentLength {
					c.Error = ""
				} else if err != nil {
					c.Error = err.Error()
				}
			})
			if n > 0 {
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				http.NewResponseController(w).Flush()
			}
			if err == io.EOF {
				if sent != nil {
					rec.update(func(c *tape.Call) { c.RequestBody = sent.bytes() })
				}
				if len(res.Trailer) > 0 {
					rec.update(func(c *tape.Call) { c.Trailer = res.Trailer.Clone() })
					for k, v := range res.Trailer {
						w.Header()[http.TrailerPrefix+k] = v
					}
				}
				rec.done()
				return
			}
			if err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	})
}

func isGRPC(h http.Header) bool {
	return strings.HasPrefix(h.Get("Content-Type"), "application/grpc")
}

// limitedBuffer keeps a copy of what is read through it, up to max bytes.
type limitedBuffer struct {
	r    io.Reader
	max  int
	full func()

	mu   sync.Mutex
	buf  []byte
	over bool
}

func (b *limitedBuffer) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over && len(b.buf)+n > b.max {
		b.over = true
		b.full()
	}
	if !b.over {
		b.buf = append(b.buf, p[:n]...)
	}
	return n, err
}

func (b *limitedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf)
}

type callRecord struct {
	r    *Recorder
	in   *capture // nil for calls made outside any request
	call *tape.Call
	at   time.Time
}

// startCall puts the call on the tape immediately, so that one the app gives up
// on (a timeout) is still recorded as a failure.
func (r *Recorder) startCall(c *tape.Call) *callRecord {
	c.Error = "did not finish"
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil && r.current.rejected == "" {
		r.current.tape.Calls = append(r.current.tape.Calls, c)
		r.current.grow(len(c.RequestBody))
	}
	return &callRecord{r: r, in: r.current, call: c, at: time.Now()}
}

func (c *callRecord) update(f func(*tape.Call)) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	before := len(c.call.Body)
	if c.in == nil {
		if before <= maxBackgroundSize {
			f(c.call)
		}
		return
	}
	// Once the request is over its tape is being written and must not change.
	if c.in != c.r.current || c.in.rejected != "" {
		return
	}
	f(c.call)
	c.call.Timing = c.in.tape.Since(c.at)
	c.in.grow(len(c.call.Body) - before)
}

// done keeps a finished call that was made outside any request.
func (c *callRecord) done() {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.in != nil || c.call.Error != "" || len(c.call.Body) > maxBackgroundSize {
		return
	}
	c.r.outsideCalls = remember(c.r.outsideCalls, c.call, func(o *tape.Call) bool {
		return o.Method == c.call.Method && o.URL == c.call.URL && bytes.Equal(o.RequestBody, c.call.RequestBody)
	})
}
