package player

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// moreWait is how long to wait for the rest of a request when what has arrived
// already is a complete recorded request, but also the start of a longer one.
const moreWait = 50 * time.Millisecond

// ServeTCP imitates a service recorded with Recorder.ServeTCP.
func (p *Player) ServeTCP(l net.Listener, service string) error {
	m := p.exchanges(service)
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			p.converse(conn, service, m)
		}()
	}
}

func (p *Player) exchanges(service string) *tape.ExchangeMatcher {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := tape.NewExchangeMatcher(service, p.tape.Exchanges, p.tape.BackgroundExchanges)
	p.streams = append(p.streams, m)
	return m
}

func (p *Player) converse(conn net.Conn, service string, m *tape.ExchangeMatcher) {
	if _, err := conn.Write(m.Greeting()); err != nil {
		return
	}
	var sent []byte
	buf := make([]byte, 64<<10)
	for {
		p.mu.Lock()
		idle := !p.active
		p.mu.Unlock()
		for len(sent) > 0 {
			e, kind, more := m.Next(sent, idle)
			if more {
				if e == nil {
					break
				}
				conn.SetReadDeadline(time.Now().Add(moreWait))
				n, err := conn.Read(buf)
				conn.SetReadDeadline(time.Time{})
				sent = append(sent, buf[:n]...)
				if n > 0 {
					continue
				}
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					return
				}
				if !idle {
					m.Use(e)
				}
			}
			if e == nil {
				p.missingExchange(service, sent, idle)
				return // without knowing the protocol, the only possible answer is a closed connection
			}
			if kind == tape.Outside && !idle {
				p.mu.Lock()
				p.res.Outside = append(p.res.Outside, describe(service, e.Request))
				p.mu.Unlock()
			}
			if _, err := conn.Write(e.Response); err != nil {
				return
			}
			sent = sent[len(e.Request):]
		}
		n, err := conn.Read(buf)
		sent = append(sent, buf[:n]...)
		if err != nil {
			return
		}
	}
}

func (p *Player) missingExchange(service string, sent []byte, idle bool) {
	name := describe(service, sent)
	if idle {
		log.Printf("startup traffic was not recorded: %s", name)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.res.Missing = append(p.res.Missing, name)
}

func describe(service string, b []byte) string {
	return fmt.Sprintf("%s: %.100q", service, b)
}
