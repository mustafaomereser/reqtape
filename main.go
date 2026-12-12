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
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"replay/internal/appenv"
	"replay/internal/outbound"
	"replay/internal/player"
	"replay/internal/recorder"
	"replay/internal/tape"
)

const usage = `Usage:
  replay record [flags]                  record requests
  replay env    [flags]                  print the environment the recorded app needs
  replay list   [--dir .replay]          list recordings
  replay run    [flags] <id> [-- cmd]    replay a recording; cmd starts the app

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

type common struct{ dir, app, dbListen, outListen *string }

func commonFlags(fs *flag.FlagSet) common {
	return common{
		dir:       fs.String("dir", ".replay", "recording directory"),
		app:       fs.String("app", "127.0.0.1:8000", "address of the app"),
		dbListen:  fs.String("db-listen", "127.0.0.1:3307", "MySQL address the app connects to"),
		outListen: fs.String("out-listen", "127.0.0.1:3128", "proxy address for the app's outbound HTTP calls"),
	}
}

func record(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	c := commonFlags(fs)
	listen := fs.String("listen", "127.0.0.1:8080", "address that receives HTTP requests")
	db := fs.String("db", "127.0.0.1:3306", "address of the real MySQL server")
	upstreamCA := fs.String("upstream-ca", "", "PEM file with extra CAs to trust for outbound calls")
	all := fs.Bool("all", false, "keep every request, not only 5xx responses")
	fs.Parse(args)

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
	dbl, err := net.Listen("tcp", *c.dbListen)
	if err != nil {
		return err
	}
	outl, err := net.Listen("tcp", *c.outListen)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	r := &recorder.Recorder{Dir: *c.dir, DB: *db, KeepAll: *all}
	fmt.Printf("HTTP      %s -> %s\nMySQL     %s -> %s\nOutbound  %s\n\nStart the app after this, with the variables from \"replay env\".\n\n",
		*listen, *c.app, *c.dbListen, *db, *c.outListen)
	errc := make(chan error, 3)
	go func() { errc <- r.ServeDB(dbl) }()
	go func() { errc <- (&outbound.Proxy{CA: ca, Handler: r.Outbound(transport)}).Serve(outl) }()
	go func() {
		s := &http.Server{Handler: r.Handler(&url.URL{Scheme: "http", Host: *c.app}), ReadHeaderTimeout: 10 * time.Second}
		errc <- s.Serve(l)
	}()
	return <-errc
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
	command := fs.Args()[1:]
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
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

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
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
		stop, err := startApp(ctx, *c.app, command, append(vars, "REPLAY=1"))
		if err != nil {
			return 2, err
		}
		defer stop()
	} else if len(t.Calls) > 0 {
		fmt.Fprintln(os.Stderr, "warning: replay did not start the app, so its outbound calls may reach the real services")
	}
	res, err := p.Run(ctx, *c.app)
	if err != nil {
		return 2, err
	}
	return report(t, res), nil
}

// startApp starts the app and waits until its port is open.
func startApp(ctx context.Context, addr string, command, env []string) (func(), error) {
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		c.Close()
		return nil, fmt.Errorf("%s is already in use; another app would be tested instead", addr)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), env...)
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
			return nil, errors.New("the app exited before it started listening")
		case <-ctx.Done():
			stop()
			return nil, fmt.Errorf("the app did not open %s", addr)
		case <-time.After(50 * time.Millisecond):
		}
	}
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
