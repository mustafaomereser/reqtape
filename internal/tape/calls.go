package tape

import (
	"bytes"
	"strings"
	"sync"
)

// CallMatcher consumes recorded outbound calls in order.
type CallMatcher struct {
	mu         sync.Mutex
	calls      []*Call
	background []*Call
	used       []bool
}

func NewCallMatcher(calls, background []*Call) *CallMatcher {
	return &CallMatcher{calls: calls, background: background, used: make([]bool, len(calls))}
}

// Idle answers a call made before the request is sent, without consuming anything.
func (m *CallMatcher) Idle(method, url string, body []byte) (*Call, Kind) {
	same := sameCall(method, url, body)
	for _, c := range m.background {
		if same(c) {
			return c, Outside
		}
	}
	for _, c := range m.calls {
		if same(c) {
			return c, Exact
		}
	}
	return nil, Missing
}

// Next finds the first unused call. Calls that may change something match on
// endpoint alone as a last resort, since their bodies often carry random IDs.
func (m *CallMatcher) Next(method, url string, body []byte) (*Call, Kind) {
	m.mu.Lock()
	defer m.mu.Unlock()
	same := sameCall(method, url, body)
	if c := m.take(same); c != nil {
		return c, Exact
	}
	maskedURL, maskedBody := maskTime([]byte(url)), maskTime(body)
	if c := m.take(func(c *Call) bool {
		return c.Method == method && bytes.Equal(maskTime([]byte(c.URL)), maskedURL) &&
			bytes.Equal(maskTime(c.RequestBody), maskedBody)
	}); c != nil {
		return c, TimeOnly
	}
	if method != "GET" && method != "HEAD" {
		if c := m.take(func(c *Call) bool {
			return c.Method == method && endpoint(c.URL) == endpoint(url)
		}); c != nil {
			return c, Shape
		}
	}
	for _, c := range m.background {
		if same(c) {
			return c, Outside
		}
	}
	return nil, Missing
}

func (m *CallMatcher) take(match func(*Call) bool) *Call {
	for i, c := range m.calls {
		if !m.used[i] && match(c) {
			m.used[i] = true
			return c
		}
	}
	return nil
}

// Remaining returns the calls that were not used.
func (m *CallMatcher) Remaining() []*Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Call
	for i, c := range m.calls {
		if !m.used[i] {
			out = append(out, c)
		}
	}
	return out
}

func sameCall(method, url string, body []byte) func(*Call) bool {
	return func(c *Call) bool {
		return c.Method == method && c.URL == url && bytes.Equal(c.RequestBody, body)
	}
}

func endpoint(url string) string {
	e, _, _ := strings.Cut(url, "?")
	return e
}
