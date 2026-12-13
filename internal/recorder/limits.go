package recorder

import (
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Limits keep a failure that repeats from filling the disk.
type Limits struct {
	PerFailure int // recordings of the same failure in an hour; 0 for no limit
	Total      int // recordings to keep; 0 for no limit

	mu   sync.Mutex
	seen map[string][]time.Time
}

// Numbers and long hexadecimal strings in a path are usually IDs.
var pathID = regexp.MustCompile(`[0-9a-fA-F-]{16,}|\d+`)

// allow reports whether a recording of this failure is wanted, and counts it.
func (l *Limits) allow(t *tape.Tape) bool {
	if l == nil || l.PerFailure <= 0 {
		return true
	}
	path, _, _ := strings.Cut(t.Request.URI, "?")
	key := t.Request.Method + " " + pathID.ReplaceAllString(path, "0") + " " + strconv.Itoa(t.Response.Status)
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := func(list []time.Time) []time.Time {
		for len(list) > 0 && time.Since(list[0]) > time.Hour {
			list = list[1:]
		}
		return list
	}
	if len(l.seen) >= 1000 {
		for k, list := range l.seen {
			if len(recent(list)) == 0 {
				delete(l.seen, k)
			}
		}
	}
	list := recent(l.seen[key])
	if len(list) >= l.PerFailure {
		return false
	}
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	if l.seen[key] = append(list, time.Now()); len(list)+1 == l.PerFailure {
		log.Print("no more recordings of this failure for now (--per-failure)")
	}
	return true
}

func (l *Limits) trim(dir string) {
	if l == nil || l.Total <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := tape.Trim(dir, l.Total); err != nil {
		log.Printf("cannot delete old recordings: %v", err)
	}
}
