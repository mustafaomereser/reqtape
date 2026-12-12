// Package recorder uygulamanın önünde HTTP, veritabanının önünde MySQL vekili çalıştırıp istekleri kaydeder.
package recorder

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"replay/internal/tape"
	"replay/internal/wire"
)

const (
	maxRequestBody  = 10 << 20
	maxResponseBody = 1 << 20
	maxEventBytes   = 64 << 20
	maxBackground   = 200     // istek dışı sorgu sayısı
	maxBackgroundSz = 1 << 20 // istek dışı tek sorgunun cevabı
)

type Recorder struct {
	Dir     string
	DB      string // gerçek veritabanı adresi
	KeepAll bool   // false ise yalnızca 5xx saklanır

	// Prototip sınırı: hangi sorgunun hangi isteğe ait olduğu, istekler
	// tek tek geçirilerek garanti edilir.
	serial sync.Mutex

	mu      sync.Mutex
	current *capture
	version string
	outside []*tape.Event
}

type capture struct {
	tape     *tape.Tape
	prepared map[string]bool // bu istekte kayda giren prepare'ler
	size     int
	rejected string // doluysa kayıt eksiktir ve saklanmaz
}

// Handler app'e yönlendiren ve kaydeden HTTP vekilini döner.
func (r *Recorder) Handler(app *url.URL) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.serial.Lock()
		defer r.serial.Unlock()

		c := &capture{prepared: map[string]bool{}, tape: &tape.Tape{
			Version: tape.Version, ID: tape.NewID(), Time: time.Now(),
			Request: tape.Request{Method: req.Method, URI: req.URL.RequestURI(), Host: req.Host, Header: req.Header.Clone()},
		}}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1))
		if err != nil {
			http.Error(w, "istek gövdesi okunamadı", http.StatusBadRequest)
			return
		}
		if len(body) > maxRequestBody {
			c.rejected = "istek gövdesi çok büyük"
			req.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
		} else {
			c.tape.Request.Body = body
			req.Body = io.NopCloser(bytes.NewReader(body))
		}

		sum := &bodySum{hash: sha256.New()}
		proxy := &httputil.ReverseProxy{
			FlushInterval: -1,
			Rewrite: func(p *httputil.ProxyRequest) {
				p.SetURL(app)
				p.Out.Host = p.In.Host
				p.SetXForwarded()
			},
			ModifyResponse: func(res *http.Response) error {
				c.tape.Response.Status = res.StatusCode
				res.Body = struct {
					io.Reader
					io.Closer
				}{io.TeeReader(res.Body, sum), res.Body}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				r.reject("uygulamaya ulaşılamadı")
				log.Printf("uygulama hatası: %v", err)
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		r.mu.Lock()
		r.current = c
		r.mu.Unlock()
		defer func() { r.finish(sum) }() // istemci koparsa ReverseProxy panikler; yine de kapat
		proxy.ServeHTTP(w, req)
	})
}

func (r *Recorder) finish(sum *bodySum) {
	r.mu.Lock()
	c := r.current
	r.current = nil
	version := r.version
	outside := append([]*tape.Event(nil), r.outside...)
	r.mu.Unlock()

	t := c.tape
	t.Background = outside
	t.DurationMS = time.Since(t.Time).Milliseconds()
	t.ServerVersion = version
	t.Response.SHA256 = hex.EncodeToString(sum.hash.Sum(nil))
	t.Response.Body = sum.head
	if !r.KeepAll && t.Response.Status < 500 {
		return
	}
	if c.rejected != "" {
		log.Printf("kaydedilmedi: %s %s (%s)", t.Request.Method, t.Request.URI, c.rejected)
		return
	}
	if err := tape.Save(r.Dir, t); err != nil {
		log.Printf("kayıt yazılamadı: %v", err)
		return
	}
	log.Printf("kaydedildi: %s  %d  %s %s  (%d db olayı)", t.ID, t.Response.Status, t.Request.Method, t.Request.URI, len(t.Events))
}

func (r *Recorder) reject(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil {
		r.current.rejected = why
	}
}

// begin komut başladığında etkin isteği döner; cevap geç gelse de olay doğru isteğe yazılır.
func (r *Recorder) begin() *capture {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func (r *Recorder) add(c *capture, st *wire.Stmt, e *tape.Event, size int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c == nil {
		r.addOutside(e, size)
		return
	}
	if c != r.current || c.rejected != "" {
		return
	}
	if e.Op == wire.ComStmtPrepare {
		c.prepared[string(e.Query)] = true
	} else if st != nil && !c.prepared[string(st.Query)] {
		// Havuzdaki bağlantı bu deyimi önceki bir istekte hazırlamış; oynatmada yeniden hazırlanacak.
		c.prepared[string(st.Query)] = true
		c.tape.Events = append(c.tape.Events, &tape.Event{Op: wire.ComStmtPrepare, SQL: string(st.Query), Query: st.Query, Response: st.Response})
	}
	if c.size += size; c.size > maxEventBytes {
		c.rejected = "veritabanı cevapları çok büyük"
		c.tape.Events = nil
		return
	}
	c.tape.Events = append(c.tape.Events, e)
}

// addOutside istek dışı sorguyu saklar; aynı sorgunun yalnızca son cevabı tutulur.
func (r *Recorder) addOutside(e *tape.Event, size int) {
	if size > maxBackgroundSz {
		return
	}
	for i, o := range r.outside {
		if o.Op == e.Op && bytes.Equal(o.Query, e.Query) && bytes.Equal(o.Args, e.Args) {
			r.outside[i] = e
			return
		}
	}
	if len(r.outside) == maxBackground {
		r.outside = r.outside[1:]
	}
	r.outside = append(r.outside, e)
}

type bodySum struct {
	hash hash.Hash
	head []byte
}

func (b *bodySum) Write(p []byte) (int, error) {
	b.hash.Write(p)
	b.head = append(b.head, p[:min(len(p), maxResponseBody-len(b.head))]...)
	return len(p), nil
}

// ServeDB MySQL vekilini çalıştırır.
func (r *Recorder) ServeDB(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			if err := r.proxyDB(conn); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				r.reject("veritabanı bağlantısı: " + err.Error())
				log.Printf("veritabanı bağlantısı: %v", err)
			}
		}()
	}
}

func (r *Recorder) proxyDB(client net.Conn) error {
	server, err := net.DialTimeout("tcp", r.DB, 10*time.Second)
	if err != nil {
		return err
	}
	defer server.Close()
	cr, sr := bufio.NewReader(client), bufio.NewReader(server)
	cw := bufio.NewWriter(client)

	if ok, err := r.relayAuth(cr, sr, client, server); err != nil || !ok {
		return err
	}

	session := wire.NewSession()
	for {
		p, err := wire.ReadPacket(cr)
		if err != nil {
			return nil // istemci QUIT göndermeden kapatabilir
		}
		if len(p.Payload) == 0 {
			return errors.New("boş komut")
		}
		active := r.begin()
		cmd := session.Decode(p.Payload)
		if _, err := wire.WritePacket(server, 0, p.Payload); err != nil {
			return err
		}
		if cmd.Op == wire.ComQuit {
			return nil
		}
		if !wire.HasResponse(cmd.Op) {
			continue
		}

		e := &tape.Event{Op: cmd.Op, SQL: string(cmd.Query), Query: cmd.Query, Args: cmd.Args}
		size, seq := len(p.Payload), byte(1)
		err = wire.ReadResponse(sr, cmd.Op, func(q wire.Packet) error {
			if size += len(q.Payload); size <= maxEventBytes {
				e.Response = append(e.Response, q.Payload)
			}
			var err error
			if seq, err = wire.WritePacket(cw, seq, q.Payload); err != nil {
				return err
			}
			if sr.Buffered() == 0 {
				return cw.Flush()
			}
			return nil
		})
		// Olay, istemci cevabı görmeden önce kayda girmeli; yoksa istek
		// biterken son sorgu kaçabilir.
		if err == nil {
			if cmd.Op == wire.ComStmtPrepare {
				session.Prepared(cmd.Query, e.Response)
			}
			r.add(active, cmd.Stmt, e, size)
		}
		if ferr := cw.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return err
		}
	}
}

// relayAuth kimlik doğrulamayı olduğu gibi aktarır; hiçbir parçası kaydedilmez.
func (r *Recorder) relayAuth(cr, sr *bufio.Reader, client, server net.Conn) (bool, error) {
	forward := func(from *bufio.Reader, to net.Conn) ([]byte, error) {
		p, err := wire.ReadPacket(from)
		if err != nil {
			return nil, err
		}
		if len(p.Payload) == 0 {
			p.Payload = []byte{}
		}
		_, err = wire.WritePacket(to, p.Seq, p.Payload)
		return p.Payload, err
	}

	g, err := wire.ReadPacket(sr)
	if err != nil {
		return false, err
	}
	if len(g.Payload) > 0 && g.Payload[0] == 0xff {
		_, err = wire.WritePacket(client, g.Seq, g.Payload)
		return false, err
	}
	version, err := wire.RestrictGreeting(g.Payload)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	r.version = version
	r.mu.Unlock()
	if _, err := wire.WritePacket(client, g.Seq, g.Payload); err != nil {
		return false, err
	}

	hello, err := wire.ReadPacket(cr)
	if err != nil {
		return false, err
	}
	if err := wire.RestrictClient(hello.Payload); err != nil {
		return false, err
	}
	if _, err := wire.WritePacket(server, hello.Seq, hello.Payload); err != nil {
		return false, err
	}
	for {
		b, err := forward(sr, client)
		if err != nil {
			return false, err
		}
		if len(b) == 0 {
			return false, errors.New("boş kimlik doğrulama paketi")
		}
		switch {
		case b[0] == 0x00:
			return true, nil
		case b[0] == 0xff:
			return false, nil
		case b[0] == 0x01 && len(b) == 2 && b[1] == 3: // caching_sha2: hızlı doğrulama tamam
			continue
		}
		if _, err := forward(cr, server); err != nil {
			return false, err
		}
	}
}
