package edge

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Capture is a request that failed on the live site.
type Capture struct {
	ID       string      `json:"-"`
	Time     time.Time   `json:"time"`
	Method   string      `json:"method"`
	URI      string      `json:"uri"`
	Host     string      `json:"host"`
	Headers  [][2]string `json:"headers"`
	Status   int         `json:"status"`
	Complete bool        `json:"complete"` // false when the body was too large
	Body     []byte      `json:"-"`
}

var idPattern = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)

func capturesDir(dir string) string     { return filepath.Join(dir, "captures") }
func captureFile(dir, id string) string { return filepath.Join(capturesDir(dir), id+".bin") }

// Load decrypts a downloaded capture.
func Load(dir, id string) (*Capture, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid capture ID: %q", id)
	}
	c, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(captureFile(dir, id))
	if err != nil {
		return nil, err
	}
	out, err := open(c.PrivateKey, b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	out.ID = id
	return out, nil
}

// List returns the downloaded captures, oldest first.
func List(dir string) ([]*Capture, error) {
	files, err := filepath.Glob(filepath.Join(capturesDir(dir), "*.bin"))
	if err != nil {
		return nil, err
	}
	var out []*Capture
	for _, f := range files { // sorted by name, which starts with the time
		c, err := Load(dir, strings.TrimSuffix(filepath.Base(f), ".bin"))
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Request returns the captured request as a server would receive it.
func (c *Capture) Request() (*http.Request, error) {
	if !c.Complete {
		return nil, errors.New("the request body was too large to be captured")
	}
	req, err := http.NewRequest(c.Method, "http://"+c.Host+c.URI, bytes.NewReader(c.Body))
	if err != nil {
		return nil, err
	}
	for _, h := range c.Headers {
		req.Header.Add(h[0], h[1])
	}
	req.Header.Del("Host")
	req.Header.Del("Content-Length") // set from the body
	return req, nil
}

const pointSize = 65 // of an uncompressed P-256 public key

// open is the counterpart of seal in worker.js.
func open(private, sealed []byte) (*Capture, error) {
	if len(sealed) < 1+pointSize || sealed[0] != 1 {
		return nil, errors.New("not a capture")
	}
	key, err := ecdh.P256().NewPrivateKey(private)
	if err != nil {
		return nil, err
	}
	theirs, err := ecdh.P256().NewPublicKey(sealed[1 : 1+pointSize])
	if err != nil {
		return nil, err
	}
	shared, err := key.ECDH(theirs)
	if err != nil {
		return nil, err
	}
	salt := append(theirs.Bytes(), key.PublicKey().Bytes()...)
	secret, err := hkdf.Key(sha256.New, shared, salt, "reqtape capture 1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, make([]byte, gcm.NonceSize()), sealed[1+pointSize:], nil)
	if err != nil {
		return nil, errors.New("cannot be decrypted with the key in cloudflare.json")
	}
	head, body, _ := bytes.Cut(plain, []byte("\n"))
	c := &Capture{Body: body}
	if err := json.Unmarshal(head, c); err != nil {
		return nil, err
	}
	return c, nil
}
