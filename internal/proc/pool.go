package proc

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Worker is one copy of the app with its own recorder. It handles one request at
// a time, which is what ties database traffic to the right request without any
// help from the app.
type Worker struct {
	Handler http.Handler
	Start   func() (*App, error)

	app *App
}

// Pool spreads requests over workers.
type Pool struct {
	// Extra, if set, makes another worker when a request has waited for one too
	// long, as when the app calls itself during a request. There are at most Max.
	Extra func() (*Worker, error)
	Max   int

	free chan *Worker

	mu      sync.Mutex
	workers []*Worker
	closed  bool
	next    int // for upgraded connections
	growing bool
}

// IsUpgrade reports a request for a WebSocket or another protocol that keeps the
// connection open for as long as the client likes.
func IsUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" && strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// NewPool starts all workers at once and fails if any of them does not start.
func NewPool(workers []*Worker) (*Pool, error) {
	p := &Pool{free: make(chan *Worker, 1024), workers: workers}
	errs := make(chan error, len(workers))
	for _, w := range workers {
		go func() { errs <- p.start(w) }()
	}
	var failed error
	for range workers {
		if err := <-errs; err != nil {
			failed = err
		}
	}
	if failed != nil {
		p.Close()
		return nil, failed
	}
	return p, nil
}

func (p *Pool) start(w *Worker) error {
	app, err := w.Start()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		app.Stop()
		return nil
	}
	w.app = app
	p.free <- w
	return nil
}

func (p *Pool) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if IsUpgrade(r) {
		// Such a connection would keep a worker busy for good. It goes to a worker
		// that may be handling a request at the same time, and is not recorded.
		p.mu.Lock()
		w := p.workers[p.next%len(p.workers)]
		p.next++
		p.mu.Unlock()
		w.Handler.ServeHTTP(rw, r)
		return
	}
	var w *Worker
	select {
	case w = <-p.free:
	default:
		wait := time.NewTimer(2 * time.Second)
		defer wait.Stop()
		for w == nil {
			select {
			case w = <-p.free:
			case <-wait.C:
				p.grow()
			case <-r.Context().Done():
				return
			}
		}
	}
	defer p.release(w)
	w.Handler.ServeHTTP(rw, r)
}

// grow starts another worker, unless there are enough or one is starting.
func (p *Pool) grow() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Extra == nil || p.growing || p.closed || len(p.workers) >= p.Max {
		return
	}
	p.growing = true
	go func() {
		defer func() {
			p.mu.Lock()
			p.growing = false
			p.mu.Unlock()
		}()
		w, err := p.Extra()
		if err != nil {
			log.Printf("cannot add a copy of the app: %v", err)
			return
		}
		p.mu.Lock()
		p.workers = append(p.workers, w)
		n := len(p.workers)
		p.mu.Unlock()
		log.Printf("all copies of the app were busy for 2 seconds, starting another one (%d now)", n)
		if err := p.start(w); err != nil {
			log.Printf("cannot add a copy of the app: %v", err)
		}
	}()
}

// release returns a worker to the pool, restarting its app first if it died.
func (p *Pool) release(w *Worker) {
	p.mu.Lock()
	dead := w.app.Exited()
	p.mu.Unlock()
	if !dead {
		p.free <- w
		return
	}
	go func() {
		for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
			log.Print("the app exited, restarting it")
			err := p.start(w)
			if err == nil {
				return
			}
			log.Printf("restart failed: %v", err)
			time.Sleep(wait)
		}
	}()
}

// Close stops every app.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, w := range p.workers {
		if w.app != nil {
			w.app.Stop()
		}
	}
}
