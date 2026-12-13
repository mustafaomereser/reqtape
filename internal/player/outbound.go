package player

import (
	"bytes"
	"encoding/binary"
	"io"
	"log"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Outbound answers the app's calls to other services from the recording.
func (p *Player) Outbound() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		url := r.URL.String()
		var c *tape.Call
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			body, open := readGRPC(r)
			if open { // it streams both ways: the app waits for answers
				body = p.streamed(r.Method, url, body)
			}
			c = p.call(r.Method, url, body)
		} else {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			c = p.call(r.Method, url, body)
		}
		if c == nil {
			http.Error(w, "reqtape: call was not recorded: "+r.Method+" "+url, http.StatusBadGateway)
			return
		}
		if c.Status != 0 {
			maps.Copy(w.Header(), c.Header)
			w.WriteHeader(c.Status)
			w.Write(c.Body)
			for k, v := range c.Trailer {
				w.Header()[http.TrailerPrefix+k] = v
			}
		}
		if c.Error != "" {
			if c.Status != 0 {
				http.NewResponseController(w).Flush()
			}
			panic(http.ErrAbortHandler) // fail the way the real call did
		}
	})
}

// readGRPC reads the messages of a gRPC call. When the app stops sending, after
// a whole message, without ending the call, it is waiting for answers: readGRPC
// then returns what came so far and true, and the rest is read and dropped.
func readGRPC(r *http.Request) ([]byte, bool) {
	chunks := make(chan []byte)
	go func() {
		defer close(chunks)
		for {
			buf := make([]byte, 32<<10)
			n, err := r.Body.Read(buf)
			if n > 0 {
				select {
				case chunks <- buf[:n]:
				case <-r.Context().Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var body []byte
	for {
		wait := make(<-chan time.Time) // forever, in the middle of a message
		if whole(body) {
			wait = time.After(300 * time.Millisecond)
		}
		select {
		case b, ok := <-chunks:
			if !ok {
				return body, false
			}
			body = append(body, b...)
		case <-wait:
			go func() {
				for range chunks {
				}
			}()
			return body, true
		case <-r.Context().Done():
			return body, false
		}
	}
}

// whole reports whether b ends where a gRPC message ends.
func whole(b []byte) bool {
	for len(b) >= 5 {
		n := 5 + int(binary.BigEndian.Uint32(b[1:5]))
		if n > len(b) {
			return false
		}
		b = b[n:]
	}
	return len(b) == 0
}

// streamed finds the recorded body of a call that began with the messages in
// start, so that it can be matched before the app has sent the rest.
func (p *Player) streamed(method, url string, start []byte) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, list := range [][]*tape.Call{p.tape.Calls, p.tape.BackgroundCalls} {
		for _, c := range list {
			if c.Method == method && c.URL == url && bytes.HasPrefix(c.RequestBody, start) {
				return c.RequestBody
			}
		}
	}
	return start
}

func (p *Player) call(method, url string, body []byte) *tape.Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	name := method + " " + url
	if !p.active {
		c, kind := p.calls.Idle(method, url, body)
		if kind == tape.Missing {
			log.Printf("startup call was not recorded: %s", name)
		}
		return c
	}
	c, kind := p.calls.Next(method, url, body)
	switch kind {
	case tape.TimeOnly, tape.Shape:
		p.res.Loose = append(p.res.Loose, name)
	case tape.Outside:
		p.res.Outside = append(p.res.Outside, name)
	case tape.Missing:
		p.res.Missing = append(p.res.Missing, name)
	}
	return c
}
