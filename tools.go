package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mustafaomereser/reqtape/internal/player"
	"github.com/mustafaomereser/reqtape/internal/proc"
	"github.com/mustafaomereser/reqtape/internal/tape"
	"github.com/mustafaomereser/reqtape/internal/view"
)

var version string // set when a release is built

// programVersion also knows the version of a "go install".
func programVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "development"
}

func show(args []string) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("recording ID required (see reqtape list)")
	}
	t, err := tape.Load(*dir, fs.Arg(0))
	if err != nil {
		return err
	}
	view.Print(os.Stdout, t)
	return nil
}

func ui(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	listen := fs.String("ui-listen", "127.0.0.1:7357", "address of the web page; recordings are confidential, so keep it local")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	fmt.Printf("http://%s\n", *listen)
	s := &http.Server{Addr: *listen, Handler: view.Handler(*dir, *listen), ReadHeaderTimeout: 10 * time.Second}
	return s.ListenAndServe()
}

func keep(args []string) error {
	fs := flag.NewFlagSet("keep", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	tests := fs.String("tests", "reqtape-tests", "directory of the tests")
	expect := fs.Int("expect", 0, "status the fixed app must answer with (default: anything below 500)")
	unmasked := fs.Bool("unmasked", false, "keep the recording even if it was made with --no-mask")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("recording ID required (see reqtape list)")
	}
	t, err := tape.Load(*dir, fs.Arg(0))
	if err != nil {
		return err
	}
	if !t.Masked && !*unmasked {
		return errors.New("this recording is not masked and may contain passwords; use --unmasked to keep it anyway")
	}
	t.Expect = *expect
	if err := tape.Keep(*tests, t); err != nil {
		return err
	}
	fmt.Printf("Kept in %s. Masking is a best effort, so look through it before you commit it:\n  reqtape show --dir %[1]s %s\n", *tests, t.ID)
	return nil
}

func test(args []string) (int, error) {
	fs := flag.NewFlagSet("test", flag.ExitOnError)
	c := commonFlags(fs)
	tests := fs.String("tests", "reqtape-tests", "directory of the tests")
	timeout := fs.Duration("timeout", 30*time.Second, "maximum time for each test")
	c.freeze = freezeFlag(fs)
	command, err := parse(fs, args)
	if err != nil {
		return 2, err
	}
	if given := commandArgs(fs.Args()); len(given) > 0 {
		command = given
	}
	list, err := tape.List(*tests)
	if err != nil {
		return 2, err
	}
	// Recorded command lines start themselves; requests need the app.
	if len(command) == 0 && slices.ContainsFunc(list, func(t *tape.Tape) bool { return !t.IsCommand() }) {
		return 2, errors.New("a command that starts the app is required")
	}
	if len(list) == 0 {
		return 2, fmt.Errorf("no tests in %s (see reqtape keep)", *tests)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Free ports, so that tests run next to a recorder or a development server.
	free := "127.0.0.1:0"
	c.outListen = &free
	for name := range c.listen {
		c.listen[name] = &free
	}
	failed := 0
	for _, t := range list {
		l, err := proc.Reserve()
		if err != nil {
			return 2, err
		}
		app := l.Addr().String()
		l.Close()
		c.app = &app
		var output bytes.Buffer
		limited, cancel := context.WithTimeout(ctx, *timeout)
		res, err := play(limited, c, t, command, &output)
		cancel()
		if ctx.Err() != nil {
			return 2, ctx.Err()
		}
		problem := ""
		switch {
		case err != nil:
			problem = err.Error()
		case res.Verdict == player.Incomplete:
			problem = "asked for data that was not recorded: " + strings.Join(strings.Fields(res.Missing[0]), " ")
		case t.Expect != 0 && res.Status != t.Expect:
			problem = fmt.Sprintf("status %d, want %d", res.Status, t.Expect)
		case t.Expect == 0 && t.FailedAt(res.Status, res.Body):
			problem = fmt.Sprintf("status %d", res.Status)
		}
		if problem == "" {
			fmt.Printf("ok    %s  %s %s\n", t.ID, t.Request.Method, t.Request.URI)
			continue
		}
		failed++
		fmt.Printf("FAIL  %s  %s %s\n      %s\n", t.ID, t.Request.Method, t.Request.URI, problem)
		for line := range strings.Lines(output.String()) {
			fmt.Println("      |", strings.TrimRight(line, "\r\n"))
		}
	}
	fmt.Printf("\n%d of %d passed\n", len(list)-failed, len(list))
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}

func remove(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	older := fs.Duration("older-than", 0, "delete all recordings older than this, e.g. 168h")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ids := fs.Args()
	if *older > 0 {
		list, err := tape.List(*dir)
		if err != nil {
			return err
		}
		for _, t := range list {
			if time.Since(t.Time) > *older {
				ids = append(ids, t.ID)
			}
		}
	} else if len(ids) == 0 {
		return errors.New("recording IDs or --older-than required")
	}
	for _, id := range ids {
		if err := tape.Remove(*dir, id); err != nil {
			return err
		}
	}
	fmt.Printf("%d deleted\n", len(ids))
	return nil
}

// sendNotice leaves out the query string, which may contain personal data.
func sendNotice(url string, t *tape.Tape) {
	path, _, _ := strings.Cut(t.Request.URI, "?")
	b, err := json.Marshal(map[string]string{"text": fmt.Sprintf("%d %s %s (reqtape run %s)", t.Response.Status, t.Request.Method, path, t.ID)})
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		log.Print("--notify: the webhook could not be reached") // its address is a secret
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		log.Printf("--notify: the webhook answered with status %d", res.StatusCode)
	}
}
