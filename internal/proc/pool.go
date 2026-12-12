package proc

import (
	"log"
	"net/http"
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
	free chan *Worker

	mu      sync.Mutex
	workers []*Worker
	closed  bool
}

// NewPool starts all workers at once and fails if any of them does not start.
func NewPool(workers []*Worker) (*Pool, error) {
	p := &Pool{free: make(chan *Worker, len(workers)), workers: workers}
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
	var w *Worker
	select {
	case w = <-p.free:
	case <-r.Context().Done():
		return
	}
	defer p.release(w)
	w.Handler.ServeHTTP(rw, r)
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
