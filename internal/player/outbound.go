package player

import (
	"io"
	"log"
	"maps"
	"net/http"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Outbound answers the app's calls to other services from the recording.
func (p *Player) Outbound() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		url := r.URL.String()
		c := p.call(r.Method, url, body)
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
