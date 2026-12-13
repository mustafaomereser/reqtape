package tape

import (
	"bytes"
	"sync"
)

// Exchange is one round trip with a service whose protocol reqtape does not know:
// everything the app sent until the service answered, and that answer. Request is
// empty when the service speaks first.
type Exchange struct {
	Service  string `json:"service"`
	Request  []byte `json:"request"`
	Response []byte `json:"response"`
}

// ExchangeMatcher consumes the exchanges of one service in order.
type ExchangeMatcher struct {
	mu                sync.Mutex
	items, background []*Exchange
	used              []bool
}

func NewExchangeMatcher(service string, items, background []*Exchange) *ExchangeMatcher {
	m := &ExchangeMatcher{items: only(service, items), background: only(service, background)}
	m.used = make([]bool, len(m.items))
	return m
}

func only(service string, list []*Exchange) []*Exchange {
	var out []*Exchange
	for _, e := range list {
		if e.Service == service {
			out = append(out, e)
		}
	}
	return out
}

// Greeting returns what the service sends before the app says anything.
func (m *ExchangeMatcher) Greeting() []byte {
	for _, list := range [][]*Exchange{m.background, m.items} {
		for _, e := range list {
			if len(e.Request) == 0 {
				return e.Response
			}
		}
	}
	return nil
}

// Next finds the longest recorded request that sent starts with. Outside is
// returned for background traffic. more reports that sent may still become a
// longer recorded request. While idle, before the request is replayed, nothing
// is consumed.
func (m *ExchangeMatcher) Next(sent []byte, idle bool) (found *Exchange, kind Kind, more bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kind = Missing
	at := -1
	consider := func(e *Exchange, i int, k Kind) {
		switch {
		case len(e.Request) == 0:
		case bytes.HasPrefix(sent, e.Request):
			if found == nil || len(e.Request) > len(found.Request) {
				found, kind, at = e, k, i
			}
		case bytes.HasPrefix(e.Request, sent):
			more = true
		}
	}
	if idle {
		for _, e := range m.background {
			consider(e, -1, Outside)
		}
	}
	for i, e := range m.items {
		if !m.used[i] {
			consider(e, i, Exact)
		}
	}
	if !idle {
		for _, e := range m.background {
			consider(e, -1, Outside)
		}
	}
	if at >= 0 && !idle && !more {
		m.used[at] = true
	}
	return found, kind, more
}

// Use consumes an exchange returned by Next while more was still possible.
func (m *ExchangeMatcher) Use(e *Exchange) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		if m.items[i] == e {
			m.used[i] = true
		}
	}
}

// Remaining returns the exchanges that were not used.
func (m *ExchangeMatcher) Remaining() []*Exchange {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Exchange
	for i, e := range m.items {
		if !m.used[i] && len(e.Request) > 0 {
			out = append(out, e)
		}
	}
	return out
}
