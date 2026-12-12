// replay records failing requests in production and replays them locally,
// without the database or the services they talked to.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"replay/internal/appenv"
	"replay/internal/mask"
	"replay/internal/outbound"
	"replay/internal/player"
	"replay/internal/proc"
	"replay/internal/recorder"
	"replay/internal/tape"
)

const usage = `Usage:
  replay record [flags] [-- cmd]         record requests; cmd starts the app
  replay env    [flags]                  print the environment the recorded app needs
  replay list   [--dir .replay]          list recordings
  replay run    [flags] <id> [-- cmd]    replay a recording; cmd starts the app

In cmd and --set, {app}, {app_port}, {mysql} and {mysql_port} are replaced with
the addresses the app has to use. --pg adds {postgres} and {postgres_port}, and
--tcp NAME=... adds {NAME} and {NAME_port}.

Run "replay <command> -h" for flags.

Exit codes of run: 0 fixed or same, 1 still failing or different,
2 could not run, 3 recording is incomplete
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
	case "env":
		err = env(os.Args[2:])
	case "list":
		err = list(os.Args[2:])
	case "run":
		code, err = run(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

type common struct {
	dir, app, dbListen, pgListen, outListen *string
	set                                     *settings
}

// settings collects repeated --set KEY=VALUE flags.
type settings []string

func (s *settings) String() string { return strings.Join(*s, " ") }
func (s *settings) Set(v string) error {
	if !strings.Contains(v, "=") {
		return errors.New("expected KEY=VALUE")
	}
	*s = append(*s, v)
	return nil
}

// expand fills in the address placeholders of a command line or environment.
func expand(values []string, addrs map[string]string) []string {
	var pairs []string
	for name, addr := range addrs {
		_, port, _ := net.SplitHostPort(addr)
		pairs = append(pairs, "{"+name+"}", addr, "{"+name+"_port}", port)
	}
	r := strings.NewReplacer(pairs...)
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = r.Replace(v)
	}
	return out
}

// services parses repeated --tcp NAME=ADDRESS flags.
func services(list []string) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range list {
		name, addr, _ := strings.Cut(v, "=")
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return nil, fmt.Errorf("--tcp %s: %w", v, err)
		}
		if name == "" || name == "app" || name == "mysql" || name == "postgres" || out[name] != "" {
			return nil, fmt.Errorf("--tcp %s: the name is taken", v)
		}
		out[name] = addr
	}
	return out, nil
}

func commaList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

func commandArgs(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

func commonFlags(fs *flag.FlagSet) common {
	set := &settings{}
	fs.Var(set, "set", "environment variable for the started app, as KEY=VALUE; repeatable")
	return common{
		set:       set,
		dir:       fs.String("dir", ".replay", "recording directory"),
		app:       fs.String("app", "127.0.0.1:8000", "address of the app"),
		dbListen:  fs.String("db-listen", "127.0.0.1:3307", "MySQL address the app connects to"),
		pgListen:  fs.String("pg-listen", "127.0.0.1:5433", "PostgreSQL address the app connects to"),
		outListen: fs.String("out-listen", "127.0.0.1:3128", "proxy address for the app's outbound HTTP calls"),
	}
}

func record(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	c := commonFlags(fs)
	listen := fs.String("listen", "127.0.0.1:8080", "address that receives HTTP requests")
	db := fs.String("db", "127.0.0.1:3306", "address of the real MySQL server")
	pg := fs.String("pg", "", "address of the real PostgreSQL server, e.g. 127.0.0.1:5432")
	upstreamCA := fs.String("upstream-ca", "", "PEM file with extra CAs to trust for outbound calls")
	all := fs.Bool("all", false, "keep every request, not only 5xx responses")
	noMask := fs.Bool("no-mask", false, "store passwords, tokens and personal data as they are")
	maskFields := fs.String("mask", "", "more fields to mask, comma separated: name or table.column, * allowed")
	keepFields := fs.String("keep", "", "fields not to mask by name, comma separated")
	tcp := &settings{}
	fs.Var(tcp, "tcp", "another service to record, as NAME=HOST:PORT, e.g. redis=127.0.0.1:6379; repeatable, needs cmd")
	workers := fs.Int("workers", 4, "copies of the app to run, each handling one request at a time; needs cmd")
	fs.Parse(args)
	command := commandArgs(fs.Args())
	if *workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	others, err := services(*tcp)
	if err != nil {
		return err
	}
	if len(others) > 0 && len(command) == 0 {
		return errors.New("--tcp needs a command that starts the app")
	}

	// Registered before any app starts: apps have their own process group, so only
	// replay gets the signal and has to stop them.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	transport, err := upstream(*upstreamCA, *c.outListen)
	if err != nil {
		return err
	}
	ca, err := outbound.NewCA()
	if err != nil {
		return err
	}
	if err := tape.Init(*c.dir); err != nil {
		return err
	}
	if err := appenv.Write(*c.dir, ca.PEM, false); err != nil {
		return err
	}
	newRecorder := func() *recorder.Recorder {
		r := &recorder.Recorder{Dir: *c.dir, DB: *db, Postgres: *pg, KeepAll: *all, Services: slices.Sorted(maps.Keys(others))}
		if !*noMask {
			r.Mask = func(t *tape.Tape) (*tape.Tape, error) {
				return mask.Tape(t, commaList(*maskFields), commaList(*keepFields))
			}
		}
		return r
	}
	errc := make(chan error, 1)
	// serve runs the proxies that belong to one recorder.
	serve := func(r *recorder.Recorder, dbl, pgl, outl net.Listener) {
		go func() { errc <- r.ServeDB(dbl) }()
		if pgl != nil {
			go func() { errc <- r.ServePostgres(pgl) }()
		}
		go func() { errc <- (&outbound.Proxy{CA: ca, Handler: r.Outbound(transport)}).Serve(outl) }()
	}

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	var handler http.Handler
	if len(command) == 0 {
		dbl, err := net.Listen("tcp", *c.dbListen)
		if err != nil {
			return err
		}
		outl, err := net.Listen("tcp", *c.outListen)
		if err != nil {
			return err
		}
		var pgl net.Listener
		if *pg != "" {
			if pgl, err = net.Listen("tcp", *c.pgListen); err != nil {
				return err
			}
			fmt.Printf("Postgres  %s -> %s\n", *c.pgListen, *pg)
		}
		r := newRecorder()
		serve(r, dbl, pgl, outl)
		handler = r.Handler(&url.URL{Scheme: "http", Host: *c.app})
		fmt.Printf("HTTP      %s -> %s\nMySQL     %s -> %s\nOutbound  %s\n\nStart the app after this, with the variables from \"replay env\".\n\n",
			*listen, *c.app, *c.dbListen, *db, *c.outListen)
	} else {
		list := make([]*proc.Worker, *workers)
		for i := range list {
			r := newRecorder()
			if list[i], err = worker(ctx, r, serve, others, *c.dir, command, *c.set); err != nil {
				return err
			}
		}
		pool, err := proc.NewPool(list)
		if err != nil {
			return err
		}
		defer pool.Close()
		handler = pool
		fmt.Printf("HTTP  %s -> %d workers\n", *listen, *workers)
	}
	go func() {
		s := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		errc <- s.Serve(l)
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return nil
	}
}

// worker prepares one copy of the app on its own free ports.
func worker(ctx context.Context, r *recorder.Recorder, serve func(r *recorder.Recorder, mysql, postgres, outbound net.Listener), others map[string]string, dir string, command, set []string) (*proc.Worker, error) {
	dbl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	outl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	// Released just before the app starts.
	appl, err := proc.Reserve()
	if err != nil {
		return nil, err
	}
	app := appl.Addr().String()
	addrs := map[string]string{"app": app, "mysql": dbl.Addr().String()}
	var pgl net.Listener
	if r.Postgres != "" {
		if pgl, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, err
		}
		addrs["postgres"] = pgl.Addr().String()
	}
	for name, upstream := range others {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		addrs[name] = l.Addr().String()
		go r.ServeTCP(l, name, upstream)
	}
	vars, err := appenv.Vars(dir, outl.Addr().String())
	if err != nil {
		return nil, err
	}
	serve(r, dbl, pgl, outl)
	env, args := append(vars, expand(set, addrs)...), expand(command, addrs)
	return &proc.Worker{
		Handler: r.Handler(&url.URL{Scheme: "http", Host: app}),
		Start: func() (*proc.App, error) {
			appl.Close()
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return proc.Start(ctx, app, args, env, os.Stdout, os.Stderr)
		},
	}, nil
}

// upstream is the transport for real outbound calls. It honors proxy variables
// of replay's own environment.
func upstream(caFile, self string) (*http.Transport, error) {
	for _, scheme := range []string{"http", "https"} {
		u, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: scheme, Host: "example.com"}})
		if err == nil && u != nil && u.Host == self {
			return nil, errors.New("replay itself is running with the app's environment; unset HTTP_PROXY and HTTPS_PROXY")
		}
	}
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, DisableCompression: true, IdleConnTimeout: 90 * time.Second}
	if caFile != "" {
		b, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("no certificates in %s", caFile)
		}
		t.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	return t, nil
}

func env(args []string) error {
	fs := flag.NewFlagSet("env", flag.ExitOnError)
	c := commonFlags(fs)
	fs.Parse(args)
	vars, err := appenv.Vars(*c.dir, *c.outListen)
	if err != nil {
		return err
	}
	fmt.Println(strings.Join(vars, "\n"))
	return nil
}

func list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	dir := fs.String("dir", ".replay", "recording directory")
	fs.Parse(args)
	tapes, err := tape.List(*dir)
	if err != nil {
		return err
	}
	if len(tapes) == 0 {
		fmt.Println("No recordings.")
	}
	for _, t := range tapes {
		fmt.Printf("%s  %s  %d  %s %s\n", t.ID, t.Time.Local().Format("2006-01-02 15:04:05"), t.Response.Status, t.Request.Method, t.Request.URI)
	}
	return nil
}

func run(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	c := commonFlags(fs)
	timeout := fs.Duration("timeout", 30*time.Second, "maximum time to wait")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return 2, errors.New("recording ID required (see replay list)")
	}

	t, err := tape.Load(*c.dir, fs.Arg(0))
	if err != nil {
		return 2, err
	}
	l, err := net.Listen("tcp", *c.dbListen)
	if err != nil {
		return 2, err
	}
	defer l.Close()
	p := player.New(t)
	go p.ServeDB(l)
	addrs := map[string]string{"app": *c.app, "mysql": *c.dbListen}
	if t.Postgres {
		l, err := net.Listen("tcp", *c.pgListen)
		if err != nil {
			return 2, err
		}
		defer l.Close()
		addrs["postgres"] = *c.pgListen
		go p.ServePostgres(l)
	}
	for _, name := range t.Services {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 2, err
		}
		defer l.Close()
		addrs[name] = l.Addr().String()
		go p.ServeTCP(l, name)
	}
	command := expand(commandArgs(fs.Args()[1:]), addrs)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	if len(command) > 0 {
		outl, err := net.Listen("tcp", *c.outListen)
		if err != nil {
			return 2, err
		}
		defer outl.Close()
		ca, err := outbound.NewCA()
		if err != nil {
			return 2, err
		}
		go (&outbound.Proxy{CA: ca, Handler: p.Outbound()}).Serve(outl)
		// Separate from the recorder's files, which a running app may be using.
		dir := filepath.Join(*c.dir, "run")
		if err := appenv.Write(dir, ca.PEM, true); err != nil {
			return 2, err
		}
		vars, err := appenv.Vars(dir, *c.outListen)
		if err != nil {
			return 2, err
		}
		env := append(append(vars, "REPLAY=1"), expand(*c.set, addrs)...)
		app, err := proc.Start(ctx, *c.app, command, env, nil, os.Stderr)
		if err != nil {
			return 2, err
		}
		defer app.Stop()
	} else if len(t.Calls) > 0 {
		fmt.Fprintln(os.Stderr, "warning: replay did not start the app, so its outbound calls may reach the real services")
	}
	res, err := p.Run(ctx, *c.app)
	if err != nil {
		return 2, err
	}
	return report(t, res), nil
}

func report(t *tape.Tape, r *player.Result) int {
	body := "different"
	if r.SameBody {
		body = "same"
	}
	fmt.Printf("%s %s\nrecorded: %d   now: %d   body: %s\n\n", t.Request.Method, t.Request.URI, t.Response.Status, r.Status, body)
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
	section("Requested but not recorded:", r.Missing)
	section("Unrecorded writes, assumed to succeed:", r.Assumed)
	section("Matched with different values:", r.Loose)
	section("Answered from traffic outside the request (may be stale):", r.Outside)
	section("Recorded but not used this time:", r.Unused)
	switch r.Verdict {
	case player.Fixed:
		fmt.Println("FIXED")
		return 0
	case player.Same:
		fmt.Println("SAME")
		return 0
	case player.StillFails:
		fmt.Println("STILL FAILING")
		return 1
	case player.Different:
		fmt.Println("DIFFERENT RESPONSE")
		return 1
	default:
		fmt.Println("INCOMPLETE RECORDING: the code asked for data that was not recorded, do not trust this result")
		return 3
	}
}
