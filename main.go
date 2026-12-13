// reqtape records failing requests in production and replays them locally,
// without the database or the services they talked to.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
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

	"github.com/mustafaomereser/reqtape/internal/appenv"
	"github.com/mustafaomereser/reqtape/internal/outbound"
	"github.com/mustafaomereser/reqtape/internal/player"
	"github.com/mustafaomereser/reqtape/internal/proc"
	"github.com/mustafaomereser/reqtape/internal/recorder"
	"github.com/mustafaomereser/reqtape/internal/resp"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

const usage = `Usage:
  reqtape record [flags] [-- cmd]         record requests; cmd starts the app
  reqtape exec   [flags] -- cmd           run a command, such as a queue job, and record it if it fails
  reqtape env    [flags]                  print the environment the recorded app needs
  reqtape trust  [--remove]               make Go and .NET on Windows, and Go on macOS, trust reqtape
  reqtape list   [--dir .reqtape]          list recordings
  reqtape show   <id>                     show what happened during a recording
  reqtape ui                              the same in the browser
  reqtape run    [flags] <id> [-- cmd]    replay a recording; cmd starts the app
  reqtape keep   [--expect 200] <id>      turn a recording into a test in reqtape-tests
  reqtape test   [flags] [-- cmd]         replay all tests
  reqtape rm     <id>...                  delete recordings
  reqtape rm     --older-than 168h        delete old recordings
  reqtape version

For sites behind Cloudflare whose hosting cannot run reqtape:
  reqtape cloudflare init --route "example.com/*"   create a Worker that captures failing requests
  reqtape fetch     [--dir .reqtape]                 download and list captured requests
  reqtape reproduce [flags] <capture> -- cmd        run one against the real databases, read-only,
                                                   and record it for reqtape run

In cmd and --set, {app}, {app_port}, {mysql} and {mysql_port} are replaced with
the addresses the app has to use. --pg adds {postgres} and {postgres_port},
--redis and --mongo work the same way, --redis also adds {redis_sentinel}, a Sentinel
that points to it, and --tcp NAME=... adds {NAME} and {NAME_port}.

Flags and cmd can also come from reqtape.json in the current directory:
  {"cmd": ["php", "-S", "{app}"], "set": ["DB_PORT={mysql_port}"], "db": "127.0.0.1:3306"}

Run "reqtape <command> -h" for flags.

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
	case "exec":
		code, err = execute(os.Args[2:])
	case "trust":
		err = trust(os.Args[2:])
	case "env":
		err = env(os.Args[2:])
	case "list":
		err = list(os.Args[2:])
	case "run":
		code, err = run(os.Args[2:])
	case "show":
		err = show(os.Args[2:])
	case "ui":
		err = ui(os.Args[2:])
	case "keep":
		err = keep(os.Args[2:])
	case "test":
		code, err = test(os.Args[2:])
	case "rm":
		err = remove(os.Args[2:])
	case "version":
		fmt.Println(programVersion())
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
	freeze              *bool // only for replays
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

// serveSentinel gives apps configured for Redis Sentinel one that points to
// reqtape's Redis, at {redis_sentinel}. It runs until reqtape ends.
func serveSentinel(addrs map[string]string) error {
	if addrs["redis"] == "" {
		return nil
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addrs["redis_sentinel"] = l.Addr().String()
	go resp.ServeSentinel(l, addrs["redis"])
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
		dir: fs.String("dir", ".reqtape", "recording directory"),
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
	perFailure := fs.Int("per-failure", 10, "recordings per hour of the same failure, judged by method, path and status; 0 for no limit")
	maxRecordings := fs.Int("max-recordings", 1000, "delete the oldest recordings beyond this number; 0 for no limit")
	notify := fs.String("notify", "", "webhook that gets a JSON message {\"text\": ...} for every recording, e.g. of Slack")
	command, err := parse(fs, args)
	if err != nil {
		return err
	}
	if given := commandArgs(fs.Args()); len(given) > 0 {
		command = given
	}
	if *workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	if len(*rf.tcp) > 0 && len(command) == 0 {
		return errors.New("--tcp needs a command that starts the app")
	}

	// Registered before any app starts: apps have their own process group, so only
	// reqtape gets the signal and has to stop them.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	k, err := rf.kit(c, *c.dir, *readOnly)
	if err != nil {
		return err
	}
	limits := &recorder.Limits{PerFailure: *perFailure, Total: *maxRecordings}
	newRecorder := func() *recorder.Recorder {
		r := k.recorder()
		r.KeepAll, r.Limits = *all, limits
		if *notify != "" {
			r.Saved = func(t *tape.Tape) { go sendNotice(*notify, t) }
		}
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
		fmt.Printf("%-9s %s\n\nStart the app after this, with the variables from \"reqtape env\".\n\n", "outbound", *c.outListen)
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
		// An app that calls itself during a request needs a second copy.
		pool.Max = max(2**workers, *workers+4)
		pool.Extra = func() (*proc.Worker, error) { return k.worker(ctx, newRecorder(), command, *c.set) }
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
// of reqtape's own environment.
func upstream(roots *x509.CertPool, self string) (*http.Transport, error) {
	for _, scheme := range []string{"http", "https"} {
		u, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: scheme, Host: "example.com"}})
		if err == nil && u != nil && u.Host == self {
			return nil, errors.New("reqtape itself is running with the app's environment; unset HTTP_PROXY and HTTPS_PROXY")
		}
	}
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, DisableCompression: true, IdleConnTimeout: 90 * time.Second}
	if roots != nil {
		t.TLSClientConfig = &tls.Config{RootCAs: roots}
	}
	return t, nil
}

func trust(args []string) error {
	fs := flag.NewFlagSet("trust", flag.ExitOnError)
	remove := fs.Bool("remove", false, "stop trusting reqtape's authority and delete it")
	fs.Parse(args)
	if *remove {
		if err := outbound.Untrust(); err != nil {
			return err
		}
		fmt.Println("reqtape's authority is no longer trusted, and was deleted")
		return nil
	}
	cert, err := outbound.Trust()
	if err != nil {
		return err
	}
	fmt.Printf("trusted: %s\nreqtape now uses this authority for every run. Its key is next to it, readable only by you;\n\"reqtape trust --remove\" undoes this.\n", cert)
	return nil
}

func env(args []string) error {
	fs := flag.NewFlagSet("env", flag.ExitOnError)
	c := commonFlags(fs)
	if _, err := parse(fs, args); err != nil {
		return err
	}
	vars, err := appenv.Vars(*c.dir, *c.outListen)
	if err != nil {
		return err
	}
	fmt.Println(strings.Join(vars, "\n"))
	return nil
}

func list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	if _, err := parse(fs, args); err != nil {
		return err
	}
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
	c.freeze = freezeFlag(fs)
	command, err := parse(fs, args)
	if err != nil {
		return 2, err
	}
	if fs.NArg() == 0 {
		return 2, errors.New("recording ID required (see reqtape list)")
	}
	given := commandArgs(fs.Args()[1:])
	if len(given) > 0 {
		command = given
	}
	t, err := tape.Load(*c.dir, fs.Arg(0))
	if err != nil {
		return 2, err
	}
	if t.IsCommand() && len(given) > 0 {
		t.Command = given // the command line has changed
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	res, err := play(ctx, c, t, command, os.Stderr)
	if err != nil {
		return 2, err
	}
	return report(t, res), nil
}

// play sends the recorded request to the app, which it starts if there is a command.
func play(ctx context.Context, c common, t *tape.Tape, command []string, stderr io.Writer) (*player.Result, error) {
	p := player.New(t)
	now := time.Now()
	if *c.freeze {
		now = t.Time
	}
	ca, err := outbound.Load(now)
	if err != nil {
		return nil, err
	}
	p.LocalTLS = ca.Local()
	addrs := map[string]string{"app": *c.app}
	for _, name := range t.Databases {
		if c.listen[name] == nil {
			return nil, fmt.Errorf("the recording uses an unknown database: %s", name)
		}
		l, err := net.Listen("tcp", *c.listen[name])
		if err != nil {
			return nil, err
		}
		defer l.Close()
		addrs[name] = l.Addr().String()
		go p.Serve(name, l)
	}
	if err := serveSentinel(addrs); err != nil {
		return nil, err
	}
	for _, name := range t.Services {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer l.Close()
		addrs[name] = l.Addr().String()
		go p.ServeTCP(l, name)
	}
	if t.IsCommand() {
		command = t.Command
	}
	if len(command) > 0 {
		outl, err := net.Listen("tcp", *c.outListen)
		if err != nil {
			return nil, err
		}
		defer outl.Close()
		go (&outbound.Proxy{CA: ca, Handler: p.Outbound()}).Serve(outl)
		if err := tape.Init(*c.dir); err != nil {
			return nil, err
		}
		// Separate from the recorder's files, which a running app may be using.
		dir := filepath.Join(*c.dir, "run")
		if err := appenv.Write(dir, ca.PEM, true); err != nil {
			return nil, err
		}
		vars, err := appenv.Vars(dir, outl.Addr().String())
		if err != nil {
			return nil, err
		}
		env := append(append(vars, "REQTAPE=1", "REQTAPE_TIME="+t.Time.UTC().Format(time.RFC3339)), expand(*c.set, addrs)...)
		if *c.freeze {
			clock, err := appenv.Clock(t.Time)
			if err != nil {
				return nil, err
			}
			env = append(env, clock...)
		}
		if t.IsCommand() {
			argv := expand(command, addrs)
			return p.RunCommand(func() (int, []byte, error) {
				output := &head{}
				code, err := runCommand(argv, env, io.MultiWriter(stderr, output), io.MultiWriter(stderr, output))
				return code, output.b, err
			})
		}
		app, err := proc.Start(ctx, *c.app, expand(command, addrs), env, nil, stderr)
		if err != nil {
			return nil, err
		}
		defer app.Stop()
	} else if len(t.Calls) > 0 {
		fmt.Fprintln(stderr, "warning: reqtape did not start the app, so its outbound calls may reach the real services")
	}
	return p.Run(ctx, *c.app)
}

func freezeFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("freeze-clock", false, "start the app at the time of the recording; Linux only, needs libfaketime, no effect on Go programs")
}

func report(t *tape.Tape, r *player.Result) int {
	body := "different"
	if r.SameBody {
		body = "same"
	}
	if t.IsCommand() {
		fmt.Printf("$ %s\nrecorded: exit %d   now: exit %d   output: %s\n\n", t.Request.URI, t.Response.Status, r.Status, body)
	} else {
		fmt.Printf("%s %s\nrecorded: %d   now: %d   body: %s\n\n", t.Request.Method, t.Request.URI, t.Response.Status, r.Status, body)
	}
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
	section("Never connected to, so the app may have used a real one (is --set missing?):", r.Unreached)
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
