package recorder

import (
	"bytes"
	"io"
	"log"
	"maps"
	"net/http"
	"time"

	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Outbound forwards and records the calls the app makes to other services.
func (r *Recorder) Outbound(transport http.RoundTripper) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1))
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		out := req.Clone(req.Context())
		out.RequestURI = ""
		switch {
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

		rec := r.startCall(&tape.Call{Method: req.Method, URL: req.URL.String(), RequestBody: body})
		if r.ReadOnly && req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != http.MethodOptions {
			log.Printf("outbound %s %s: blocked, recording is read-only", req.Method, req.URL.Host)
			rec.update(func(c *tape.Call) { c.Error = "blocked while recording read-only" })
			panic(http.ErrAbortHandler)
		}
		res, err := transport.RoundTrip(out)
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
