// Package edge captures failing requests with a Cloudflare Worker in front of the
// site, for hosting where reqtape itself cannot run.
package edge

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

//go:embed worker.js
var worker []byte

// Config is what only the owner of the site has.
type Config struct {
	URL        string `json:"url"`
	Token      string `json:"token"`
	PrivateKey []byte `json:"private_key"`
}

func configFile(dir string) string { return filepath.Join(dir, "cloudflare.json") }

// LoadConfig reads the file that Init wrote.
func LoadConfig(dir string) (*Config, error) {
	b, err := os.ReadFile(configFile(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s does not exist; run \"reqtape cloudflare init\" first", configFile(dir))
	}
	if err != nil {
		return nil, err
	}
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s: %w", configFile(dir), err)
	}
	return c, nil
}

var notName = regexp.MustCompile(`[^a-z0-9]+`)

// Init creates the Worker project in out. An existing key in dir is kept, so that
// earlier captures stay readable.
func Init(dir, out, site string, routes []string, days int) error {
	if len(routes) == 0 {
		return errors.New("--route is required, e.g. --route \"example.com/*\"")
	}
	if site == "" {
		host, _, _ := strings.Cut(routes[0], "/")
		if strings.Contains(host, "*") {
			return errors.New("--url is required when the route has a * in its host name")
		}
		site = "https://" + host
	}
	u, err := url.Parse(site)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("--url %s: not a web address", site)
	}
	if u.Scheme == "http" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		return errors.New("--url must start with https://, or the token could be read on the way")
	}
	if days < 1 {
		return errors.New("--keep-days must be at least 1")
	}
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("%s already exists", out)
	}
	if err := tape.Init(dir); err != nil {
		return err
	}

	c, err := LoadConfig(dir)
	if _, serr := os.Stat(configFile(dir)); errors.Is(serr, os.ErrNotExist) {
		key, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		c = &Config{Token: rand.Text(), PrivateKey: key.Bytes()}
	} else if err != nil {
		return err
	}
	c.URL = u.Scheme + "://" + u.Host
	key, err := ecdh.P256().NewPrivateKey(c.PrivateKey)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(configFile(dir), b, 0o600); err != nil {
		return err
	}

	hash := sha256.Sum256([]byte(c.Token))
	project, err := json.MarshalIndent(map[string]any{
		"name":               "reqtape-" + strings.Trim(notName.ReplaceAllString(strings.ToLower(u.Host), "-"), "-"),
		"main":               "worker.js",
		"compatibility_date": "2025-10-01",
		"workers_dev":        false,
		"preview_urls":       false,
		"routes":             routes,
		"kv_namespaces":      []any{map[string]string{"binding": "CAPTURES"}},
		"vars": map[string]any{
			"PUBLIC_KEY":   base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
			"TOKEN_SHA256": hex.EncodeToString(hash[:]),
			"KEEP_DAYS":    days,
		},
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "wrangler.jsonc"), append(project, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "worker.js"), worker, 0o644)
}

// Fetch downloads captures that are not in dir yet. They stay encrypted on disk.
func Fetch(ctx context.Context, dir string) (int, error) {
	c, err := LoadConfig(dir)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(capturesDir(dir), 0o700); err != nil {
		return 0, err
	}
	client := &http.Client{
		Timeout: time.Minute,
		// A redirect could take the token elsewhere; it also means the Worker is not there.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	get := func(path string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", c.URL+"/__reqtape/captures"+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return nil, fmt.Errorf("%s answered with status %d; is the Worker deployed with the current key, and does Cloudflare let this computer through?", c.URL, res.StatusCode)
		}
		return io.ReadAll(io.LimitReader(res.Body, 25<<20))
	}
	n, cursor := 0, ""
	for {
		b, err := get("?cursor=" + url.QueryEscape(cursor))
		if err != nil {
			return n, err
		}
		var list struct {
			IDs    []string `json:"ids"`
			Cursor string   `json:"cursor"`
		}
		if err := json.Unmarshal(b, &list); err != nil {
			return n, fmt.Errorf("%s did not answer like the Worker; is it deployed?", c.URL)
		}
		for _, id := range list.IDs {
			if !idPattern.MatchString(id) {
				return n, fmt.Errorf("unexpected capture ID %q", id)
			}
			if _, err := os.Stat(captureFile(dir, id)); err == nil {
				continue
			}
			b, err := get("/" + id)
			if err != nil {
				return n, err
			}
			if err := os.WriteFile(captureFile(dir, id)+".tmp", b, 0o600); err != nil {
				return n, err
			}
			if err := os.Rename(captureFile(dir, id)+".tmp", captureFile(dir, id)); err != nil {
				return n, err
			}
			n++
		}
		if cursor = list.Cursor; cursor == "" {
			return n, nil
		}
	}
}
