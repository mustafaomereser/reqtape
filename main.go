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

For sites behind Cloudflare whose hosting cannot run replay:
  replay cloudflare init --route "example.com/*"   create a Worker that captures failing requests
  replay fetch     [--dir .replay]                 download and list captured requests
  replay reproduce [flags] <capture> -- cmd        run one against the real databases, read-only,
                                                   and record it for replay run

In cmd and --set, {app}, {app_port}, {mysql} and {mysql_port} are replaced with
the addresses the app has to use. --pg adds {postgres} and {postgres_port},
--redis and --mongo work the same way, and --tcp NAME=... adds {NAME} and {NAME_port}.

Run "replay <command> -h" for flags.

Exit codes of run: 0 fixed or same, 1 still failing or different,
2 could not run, 3 recording is incomplete. reproduce exits with 1 when the
request did not fail the same way.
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
	case "cloudflare":
		err = cloudflare(os.Args[2:])
	case "fetch":
		err = fetch(os.Args[2:])
	case "reproduce":
		code, err = reproduce(os.Args[2:])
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
	dir, app, outListen *string
	listen              map[string]*string // by database
	set                 *settings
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
		if name == "" || name == "app" || out[name] != "" {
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
		set: set,
		dir: fs.String("dir", ".replay", "recording directory"),
		app: fs.String("app", "127.0.0.1:8000", "address of the app"),
		listen: map[string]*string{
			"mysql":    fs.String("db-listen", "127.0.0.1:3307", "MySQL address the app connects to"),
			"postgres": fs.String("pg-listen", "127.0.0.1:5433", "PostgreSQL address the app connects to"),
			"redis":    fs.String("redis-listen", "127.0.0.1:6380", "Redis address the app connects to"),
			"mongo":    fs.String("mongo-listen", "127.0.0.1:27018", "MongoDB address the app connects to"),
		},
		outListen: fs.String("out-listen", "127.0.0.1:3128", "proxy address for the app's outbound HTTP calls"),
	}
}

func record(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	c := commonFlags(fs)
	rf := recordFlags(fs)
	listen := fs.String("listen", "127.0.0.1:8080", "address that receives HTTP requests")
	all := fs.Bool("all", false, "keep every request, not only 5xx responses")
	readOnly := fs.Bool("read-only", false, "do not let the app change anything in the databases or through outbound calls")
	workers := fs.Int("workers", 4, "copies of the app to run, each handling one request at a time; needs cmd")
	fs.Parse(args)
	command := commandArgs(fs.Args())
	if *workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	if len(*rf.tcp) > 0 && len(command) == 0 {
		return errors.New("--tcp needs a command that starts the app")
	}

	// Registered before any app starts: apps have their own process group, so only
	// replay gets the signal and has to stop them.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	k, err := rf.kit(c, *c.dir, *readOnly)
	if err != nil {
		return err
	}
	newRecorder := func() *recorder.Recorder {
		r := k.recorder()
		r.KeepAll = *all
		return r
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	var handler http.Handler
	if len(command) == 0 {
		outl, err := net.Listen("tcp", *c.outListen)
		if err != nil {
			return err
		}
		r := newRecorder()
		addrs, err := k.serve(r, outl, func(name string) string { return *c.listen[name] })
		if err != nil {
			return err
		}
		handler = r.Handler(&url.URL{Scheme: "http", Host: *c.app})
		fmt.Printf("%-9s %s -> %s\n", "http", *listen, *c.app)
		for _, name := range slices.Sorted(maps.Keys(addrs)) {
			fmt.Printf("%-9s %s\n", name, addrs[name])
		}
		fmt.Printf("%-9s %s\n\nStart the app after this, with the variables from \"replay env\".\n\n", "outbound", *c.outListen)
	} else {
		list := make([]*proc.Worker, *workers)
		for i := range list {
			r := newRecorder()
			if list[i], err = k.worker(ctx, r, command, *c.set); err != nil {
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
		k.errc <- s.Serve(l)
	}()
	select {
	case err := <-k.errc:
		return err
	case <-ctx.Done():
		return nil
	}
}

// worker prepares one copy of the app on its own free ports.
func (k *kit) worker(ctx context.Context, r *recorder.Recorder, command, set []string) (*proc.Worker, error) {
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
	addrs, err := k.serve(r, outl, func(string) string { return "127.0.0.1:0" })
	if err != nil {
		return nil, err
	}
	addrs["app"] = app
	for name, upstream := range k.others {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		addrs[name] = l.Addr().String()
		go r.ServeTCP(l, name, upstream)
	}
	vars, err := appenv.Vars(k.envDir, outl.Addr().String())
	if err != nil {
		return nil, err
	}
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
func upstream(roots *x509.CertPool, self string) (*http.Transport, error) {
	for _, scheme := range []string{"http", "https"} {
		u, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: scheme, Host: "example.com"}})
		if err == nil && u != nil && u.Host == self {
			return nil, errors.New("replay itself is running with the app's environment; unset HTTP_PROXY and HTTPS_PROXY")
		}
	}
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, DisableCompression: true, IdleConnTimeout: 90 * time.Second}
	if roots != nil {
		t.TLSClientConfig = &tls.Config{RootCAs: roots}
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
	p := player.New(t)
	addrs := map[string]string{"app": *c.app}
	for _, name := range t.Databases {
		if c.listen[name] == nil {
			return 2, fmt.Errorf("the recording uses an unknown database: %s", name)
		}
		l, err := net.Listen("tcp", *c.listen[name])
		if err != nil {
			return 2, err
		}
		defer l.Close()
		addrs[name] = l.Addr().String()
		go p.Serve(name, l)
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
