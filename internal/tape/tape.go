// Package tape bir isteğin kaydını, diskteki halini ve oynatma sırasındaki eşleştirmeyi içerir.
package tape

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

const Version = 1

type Tape struct {
	Version       int       `json:"version"`
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	DurationMS    int64     `json:"duration_ms"`
	ServerVersion string    `json:"server_version"`
	Request       Request   `json:"request"`
	Response      Response  `json:"response"`
	Events        []*Event  `json:"events"`
	// Background istek dışında çalışan sorgulardır (açılış, havuz kontrolü).
	Background []*Event `json:"background,omitempty"`
}

type Request struct {
	Method string      `json:"method"`
	URI    string      `json:"uri"`
	Host   string      `json:"host"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

type Response struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Body   []byte `json:"body,omitempty"` // yalnızca baş kısmı
}

// Event bir veritabanı komutu ve cevabıdır.
type Event struct {
	Op       byte     `json:"op"`
	SQL      string   `json:"sql"` // insan için; eşleştirme Query ile yapılır
	Query    []byte   `json:"query"`
	Args     []byte   `json:"args,omitempty"`
	Response [][]byte `json:"response"`
}

func NewID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// Save kaydı yalnızca kullanıcının okuyabileceği bir dosyaya atomik olarak yazar.
func Save(dir string, t *Tape) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Kayıtlar gerçek kullanıcı verisi taşır; yanlışlıkla commit edilmesin.
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, t.ID+".json")
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func Load(dir, id string) (*Tape, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("geçersiz kayıt numarası: %q", id)
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, err
	}
	t := &Tape{}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, fmt.Errorf("%s okunamadı: %w", id, err)
	}
	if t.Version != Version {
		return nil, fmt.Errorf("%s: kayıt sürümü %d desteklenmiyor", id, t.Version)
	}
	return t, nil
}

// List kayıtları yeniden eskiye döner; okunamayanları atlar.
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
