// Package tape holds a recorded request, its on-disk form and the matching done during replay.
package tape

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const Version = 3

type Tape struct {
	Version       int       `json:"version"`
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	DurationMS    int64     `json:"duration_ms"`
	ServerVersion string    `json:"server_version"`
	Masked        bool      `json:"masked"`
	// Expect is the status that "reqtape test" wants; 0 means anything but an error.
	Expect int `json:"expect,omitempty"`
	// Command is set for a recorded command line, with its placeholders. Its
	// request is then "EXEC" and the command, and its status is the exit code.
	Command []string `json:"command,omitempty"`
	// FailText, when set, made a response count as a failure despite its status.
	FailText string   `json:"fail_text,omitempty"`
	Request  Request  `json:"request"`
	Response Response `json:"response"`
	Events   []*Event `json:"events"`
	Calls    []*Call  `json:"calls,omitempty"`
	// Databases are the ones the app was given an address for.
	Databases []string `json:"databases,omitempty"`
	// PostgresSettings is what the server reports to every client that connects.
	PostgresSettings map[string]string `json:"postgres_settings,omitempty"`
	MongoSettings    map[string]string `json:"mongo_settings,omitempty"` // from its answer to a handshake
	Services         []string          `json:"services,omitempty"`       // names used in Exchanges
	Exchanges        []*Exchange       `json:"exchanges,omitempty"`
	// Background traffic ran outside any request (app startup, pool checks).
	Background          []*Event    `json:"background,omitempty"`
	BackgroundCalls     []*Call     `json:"background_calls,omitempty"`
	BackgroundExchanges []*Exchange `json:"background_exchanges,omitempty"`
}

// IsCommand reports a recording of a command line rather than an HTTP request.
func (t *Tape) IsCommand() bool { return len(t.Command) > 0 }

// Failed reports whether status means failure for this kind of recording: an
// exit code other than 0, or a server error.
// FailedAt reports whether a response is a failure: by its status, or because
// it contains the text that made the recorded one count as one.
func (t *Tape) FailedAt(status int, body []byte) bool {
	return t.Failed(status) || t.FailText != "" && bytes.Contains(body, []byte(t.FailText))
}

func (t *Tape) Failed(status int) bool {
	if t.IsCommand() {
		return status != 0
	}
	return status >= 500
}

type Request struct {
	Method string      `json:"method"`
	URI    string      `json:"uri"`
	Host   string      `json:"host"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

type Response struct {
	Status    int    `json:"status"`
	Type      string `json:"type,omitempty"`
	Encoding  string `json:"encoding,omitempty"`
	Body      []byte `json:"body,omitempty"`
	Truncated bool   `json:"truncated,omitempty"` // Body is only the beginning
}

// Timing is in microseconds, counted from the start of the request.
type Timing struct {
	Start int64 `json:"start_us,omitempty"`
	Took  int64 `json:"took_us,omitempty"`
}

// Since returns the timing of something that began at start and is over now.
func (t *Tape) Since(start time.Time) Timing {
	return Timing{Start: start.Sub(t.Time).Microseconds(), Took: time.Since(start).Microseconds()}
}

// Call is an outbound HTTP request and its response. Request headers are kept for
// people to read; matching ignores them.
type Call struct {
	Method        string      `json:"method"`
	URL           string      `json:"url"`
	RequestHeader http.Header `json:"request_header,omitempty"`
	RequestBody   []byte      `json:"request_body,omitempty"`
	Status        int         `json:"status,omitempty"`
	Header        http.Header `json:"header,omitempty"`
	Body          []byte      `json:"body,omitempty"`
	Trailer       http.Header `json:"trailer,omitempty"` // gRPC sends its status here
	Error         string      `json:"error,omitempty"`   // connection failed or was cut short
	Timing
}

func (c *Call) String() string { return c.Method + " " + c.URL }

// Event is a database command and its response. Op is a MySQL command or a
// PostgreSQL message type; the two do not overlap.
type Event struct {
	Op       byte     `json:"op"`
	SQL      string   `json:"sql"` // for humans; matching uses Query
	Query    []byte   `json:"query"`
	Args     []byte   `json:"args,omitempty"`
	Params   int      `json:"params,omitempty"` // number of parameters in Args
	Long     []byte   `json:"long,omitempty"`   // parameter data sent ahead of the execution
	Response [][]byte `json:"response"`
	Assumed  bool     `json:"assumed,omitempty"` // made up while recording read-only
	Timing
}

func NewID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// Init creates the recording directory. Recordings contain real user data, so
// the directory makes git ignore it.
func Init(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o600)
}

// Save atomically writes the tape to a file only the current user can read.
func Save(dir string, t *Tape) error {
	if err := Init(dir); err != nil {
		return err
	}
	return write(dir, t, 0o600)
}

// Keep saves a recording that is meant to be shared, as a test.
func Keep(dir string, t *Tape) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return write(dir, t, 0o644)
}

// Remove deletes a recording.
func Remove(dir, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("invalid recording ID: %q", id)
	}
	return os.Remove(filepath.Join(dir, id+".json"))
}

// Trim deletes the oldest recordings until at most n are left.
func Trim(dir string, n int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type file struct {
		id  string
		mod time.Time
	}
	var files []file
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !idPattern.MatchString(id) {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, file{id, info.ModTime()})
		}
	}
	if len(files) <= n {
		return nil
	}
	slices.SortFunc(files, func(a, b file) int { return a.mod.Compare(b.mod) })
	for _, f := range files[:len(files)-n] {
		if err := Remove(dir, f.id); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func write(dir string, t *Tape, perm os.FileMode) error {
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, t.ID+".json")
	if err := os.WriteFile(path+".tmp", b, perm); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func Load(dir, id string) (*Tape, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid recording ID: %q", id)
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, err
	}
	t := &Tape{}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", id, err)
	}
	if t.Version != Version {
		return nil, fmt.Errorf("%s: unsupported recording version %d", id, t.Version)
	}
	return t, nil
}

// List returns recordings newest first, skipping unreadable ones.
func List(dir string) ([]*Tape, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []*Tape
	for _, f := range files {
		name := filepath.Base(f)
		if t, err := Load(dir, name[:len(name)-len(".json")]); err == nil {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}
