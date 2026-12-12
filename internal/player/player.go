// Package player bir kaydı, gerçek veritabanına hiç bağlanmadan yeniden oynatır.
package player

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"

	"replay/internal/tape"
	"replay/internal/wire"
)

type Verdict int

const (
	Same       Verdict = iota // sağlıklı kayıt, aynı cevap
	Fixed                     // kayıtta 5xx, şimdi değil
	StillFails                // kayıtta da şimdi de 5xx
	Different                 // cevap değişti
	Incomplete                // kayıtta olmayan veri istendi, sonuca güvenilmez
)

type Result struct {
	Verdict  Verdict
	Status   int
	Body     []byte
	SameBody bool
	Missing  []string // kayıtta olmayan okumalar
	Assumed  []string // başarılı varsayılan yazmalar
	Loose    []string // değeri farklı eşleşenler
	Outside  []string // istek dışında kaydedilmiş cevapla karşılananlar
	Unused   []string // kayıtta olup bu sefer çalışmayanlar
}

type Player struct {
	tape    *tape.Tape
	matcher *tape.Matcher
	mu      sync.Mutex
	active  bool // istek gönderildi; önceki sorgular uygulamanın açılışına ait
	res     Result
}

func New(t *tape.Tape) *Player {
	return &Player{tape: t, matcher: tape.NewMatcher(t.Events, t.Background)}
}

// Run kaydedilen isteği app'e gönderir ve sonucu değerlendirir.
func (p *Player) Run(ctx context.Context, app string) (*Result, error) {
	in := p.tape.Request
	req, err := http.NewRequestWithContext(ctx, in.Method, "http://"+app+in.URI, bytes.NewReader(in.Body))
	if err != nil {
		return nil, err
	}
	req.Header = in.Header.Clone()
	for _, h := range []string{"Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade", "Te", "Trailer", "Proxy-Connection"} {
		req.Header.Del(h)
	}
	req.Host = in.Host
	p.mu.Lock()
	p.active = true
	p.mu.Unlock()
	tr := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.res
	r.Status, r.Body = resp.StatusCode, body
	sum := sha256.Sum256(body)
	r.SameBody = hex.EncodeToString(sum[:]) == p.tape.Response.SHA256
	for _, e := range p.matcher.Remaining() {
		r.Unused = append(r.Unused, e.SQL)
	}
	was, now := p.tape.Response.Status, r.Status
	switch {
	case len(r.Missing) > 0:
		r.Verdict = Incomplete
	case was >= 500 && now >= 500:
		r.Verdict = StillFails
	case was >= 500:
		r.Verdict = Fixed
	case was == now && r.SameBody:
		r.Verdict = Same
	default:
		r.Verdict = Different
	}
	return &r, nil
}

// ServeDB kayıttan cevap veren sahte MySQL sunucusudur.
func (p *Player) ServeDB(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			p.serve(conn)
		}()
	}
}

func (p *Player) serve(conn net.Conn) error {
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	version := p.tape.ServerVersion
	if version == "" {
		version = "8.0.0-replay"
	}
	if _, err := wire.WritePacket(conn, 0, wire.Greeting(version)); err != nil {
		return err
	}
	hello, err := wire.ReadPacket(r)
	if err != nil {
		return err
	}
	if err := wire.RestrictClient(hello.Payload); err != nil {
		wire.WritePacket(conn, hello.Seq+1, wire.Error("replay: "+err.Error()))
		return err
	}
	if _, err := wire.WritePacket(conn, hello.Seq+1, wire.OK(0)); err != nil {
		return err
	}

	session := wire.NewSession()
	var stmtID uint32
	for {
		in, err := wire.ReadPacket(r)
		if err != nil || len(in.Payload) == 0 {
			return err
		}
		cmd := session.Decode(in.Payload)
		if cmd.Op == wire.ComQuit {
			return nil
		}
		if !wire.HasResponse(cmd.Op) {
			continue
		}
		packets := p.answer(cmd)
		if cmd.Op == wire.ComStmtPrepare && len(packets[0]) >= 5 && packets[0][0] == 0 {
			// Kayıttaki numaralar farklı bağlantılardan gelip çakışabilir; yenisini ver.
			stmtID++
			head := bytes.Clone(packets[0])
			binary.LittleEndian.PutUint32(head[1:], stmtID)
			packets = append([][]byte{head}, packets[1:]...)
			session.Prepared(cmd.Query, packets)
		}
		seq := byte(1)
		for _, b := range packets {
			if seq, err = wire.WritePacket(w, seq, b); err != nil {
				return err
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
}

func (p *Player) answer(c wire.Command) [][]byte {
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	next := p.matcher.Idle
	if active {
		next = p.matcher.Next
	}
	e, kind := next(c)
	sql := string(c.Query)
	if !active {
		if kind == tape.Missing {
			log.Printf("açılış sorgusu kayıtta yok: %s", sql)
		}
	} else if c.Op == wire.ComStmtExecute || c.Op == wire.ComQuery || kind == tape.Missing {
		p.mu.Lock()
		switch kind {
		case tape.TimeOnly, tape.Shape:
			p.res.Loose = append(p.res.Loose, sql)
		case tape.Assumed:
			p.res.Assumed = append(p.res.Assumed, sql)
		case tape.Outside:
			p.res.Outside = append(p.res.Outside, sql)
		case tape.Missing:
			if sql == "" {
				sql = fmt.Sprintf("komut 0x%02x", c.Op)
			}
			p.res.Missing = append(p.res.Missing, sql)
		}
		p.mu.Unlock()
	}
	switch {
	case e != nil:
		return e.Response
	case kind == tape.Missing:
		return [][]byte{wire.Error("replay: bu sorgu kayıtta yok: " + sql)}
	case kind == tape.Assumed && c.Op == wire.ComStmtPrepare:
		return wire.PrepareOK(tape.Params(c.Query))
	case kind == tape.Assumed:
		return [][]byte{wire.OK(1)}
	default:
		return [][]byte{wire.OK(0)}
	}
}
