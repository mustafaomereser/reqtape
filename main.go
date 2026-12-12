// replay: canlıda hata veren isteği kaydeder, yerelde veritabanı olmadan yeniden oynatır.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"replay/internal/player"
	"replay/internal/recorder"
	"replay/internal/tape"
)

const usage = `Kullanım:
  replay record [seçenekler]                  istekleri kaydet
  replay list   [--dir .replay]               kayıtları listele
  replay run    [seçenekler] <id> [-- komut]  kaydı oynat; komut verilirse uygulamayı da başlatır

Seçenekler için: replay record -h, replay run -h

run çıkış kodları: 0 düzeldi/aynı, 1 hâlâ hatalı/farklı, 2 çalıştırılamadı, 3 kayıt yetersiz
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var code int
	var err error
	switch os.Args[1] {
	case "record":
		err = record(os.Args[2:])
	case "list":
		err = list(os.Args[2:])
	case "run":
		code, err = run(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hata:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

func record(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	dir := fs.String("dir", ".replay", "kayıt klasörü")
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP'nin dinleneceği adres")
	app := fs.String("app", "127.0.0.1:8000", "uygulamanın adresi")
	dbListen := fs.String("db-listen", "127.0.0.1:3307", "uygulamanın bağlanacağı MySQL adresi")
	db := fs.String("db", "127.0.0.1:3306", "gerçek MySQL adresi")
	all := fs.Bool("all", false, "yalnızca 5xx değil, bütün istekleri sakla")
	fs.Parse(args)

	dbl, err := net.Listen("tcp", *dbListen)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	r := &recorder.Recorder{Dir: *dir, DB: *db, KeepAll: *all}
	fmt.Printf("HTTP  %s -> %s\nMySQL %s -> %s\n", *listen, *app, *dbListen, *db)
	errc := make(chan error, 2)
	go func() { errc <- r.ServeDB(dbl) }()
	go func() {
		s := &http.Server{Handler: r.Handler(&url.URL{Scheme: "http", Host: *app}), ReadHeaderTimeout: 10 * time.Second}
		errc <- s.Serve(l)
	}()
	return <-errc
}

func list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	dir := fs.String("dir", ".replay", "kayıt klasörü")
	fs.Parse(args)
	tapes, err := tape.List(*dir)
	if err != nil {
		return err
	}
	if len(tapes) == 0 {
		fmt.Println("Kayıt yok.")
	}
	for _, t := range tapes {
		fmt.Printf("%s  %s  %d  %s %s\n", t.ID, t.Time.Local().Format("2006-01-02 15:04:05"), t.Response.Status, t.Request.Method, t.Request.URI)
	}
	return nil
}

func run(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("dir", ".replay", "kayıt klasörü")
	app := fs.String("app", "127.0.0.1:8000", "uygulamanın adresi")
	dbListen := fs.String("db-listen", "127.0.0.1:3307", "sahte MySQL'in dinleyeceği adres")
	timeout := fs.Duration("timeout", 30*time.Second, "en uzun bekleme süresi")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return 2, errors.New("kayıt numarası gerekli (replay list)")
	}
	command := fs.Args()[1:]
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}

	t, err := tape.Load(*dir, fs.Arg(0))
	if err != nil {
		return 2, err
	}
	l, err := net.Listen("tcp", *dbListen)
	if err != nil {
		return 2, err
	}
	defer l.Close()
	p := player.New(t)
	go p.ServeDB(l)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if len(command) > 0 {
		stop, err := startApp(ctx, *app, command)
		if err != nil {
			return 2, err
		}
		defer stop()
	}
	res, err := p.Run(ctx, *app)
	if err != nil {
		return 2, err
	}
	return report(t, res), nil
}

// startApp uygulamayı başlatır ve portu açılana kadar bekler. Ölü vekil adresi,
// curl ile yapılan dış çağrıların oynatma sırasında gerçekten gitmesini engeller.
func startApp(ctx context.Context, addr string, command []string) (func(), error) {
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		c.Close()
		return nil, fmt.Errorf("%s zaten kullanımda; başka bir uygulama test edilmiş olurdu", addr)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stderr = os.Stderr
	const dead = "http://127.0.0.1:1"
	cmd.Env = append(os.Environ(), "REPLAY=1",
		"http_proxy="+dead, "https_proxy="+dead, "HTTPS_PROXY="+dead, "ALL_PROXY="+dead, "NO_PROXY=")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	stop := func() { cmd.Process.Kill(); <-exited }
	for {
		if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
			c.Close()
			return stop, nil
		}
		select {
		case <-exited:
			return nil, errors.New("uygulama başlamadan kapandı")
		case <-ctx.Done():
			stop()
			return nil, fmt.Errorf("uygulama %s adresinde açılmadı", addr)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func report(t *tape.Tape, r *player.Result) int {
	fmt.Printf("%s %s\nkayıt: %d   şimdi: %d   gövde: %s\n\n", t.Request.Method, t.Request.URI, t.Response.Status, r.Status,
		map[bool]string{true: "aynı", false: "farklı"}[r.SameBody])
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Println(title)
		for _, s := range items {
			s = strings.Join(strings.Fields(s), " ")
			if rs := []rune(s); len(rs) > 120 {
				s = string(rs[:120]) + "…"
			}
			fmt.Println("  -", s)
		}
		fmt.Println()
	}
	section("Kayıtta olmayan okumalar:", r.Missing)
	section("Kayıtta olmayan, başarılı varsayılan yazmalar:", r.Assumed)
	section("Değeri farklı eşleşenler:", r.Loose)
	section("İstek dışında kaydedilmiş (eski olabilecek) cevapla karşılananlar:", r.Outside)
	section("Kayıtta olup bu sefer çalışmayanlar:", r.Unused)
	switch r.Verdict {
	case player.Fixed:
		fmt.Println("DÜZELDİ")
		return 0
	case player.Same:
		fmt.Println("AYNI")
		return 0
	case player.StillFails:
		fmt.Println("HÂLÂ HATA VERİYOR")
		return 1
	case player.Different:
		fmt.Println("FARKLI CEVAP")
		return 1
	default:
		fmt.Println("KAYIT YETERSİZ: kod yeni veri istedi, sonuca güvenme")
		return 3
	}
}
