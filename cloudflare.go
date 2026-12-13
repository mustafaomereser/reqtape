package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/mustafaomereser/reqtape/internal/edge"
	"github.com/mustafaomereser/reqtape/internal/proc"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

func cloudflare(args []string) error {
	if len(args) == 0 || args[0] != "init" {
		return errors.New("usage: reqtape cloudflare init --route \"example.com/*\"")
	}
	fs := flag.NewFlagSet("cloudflare init", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory; gets the key that decrypts captures")
	out := fs.String("out", "reqtape-worker", "directory to create for the Worker")
	routes := &settings{}
	fs.Func("route", "requests to watch, e.g. \"example.com/*\"; repeatable", func(s string) error {
		*routes = append(*routes, s)
		return nil
	})
	site := fs.String("url", "", "address to download captures from (default: the host of the first route)")
	days := fs.Int("keep-days", 7, "days after which Cloudflare deletes a capture")
	fs.Parse(args[1:])
	if err := edge.Init(*dir, *out, *site, *routes, *days); err != nil {
		return err
	}
	fmt.Printf(`Created %s. Next:

  1. cd %s
     npx wrangler deploy
  2. In the Cloudflare dashboard, set the Worker's route to "Fail open". Otherwise
     the site shows errors once the daily request limit of the free plan is reached.
  3. reqtape fetch

%s decrypts the captures. Keep it, and keep it secret.
`, *out, *out, filepath.Join(*dir, "cloudflare.json"))
	return nil
}

func fetch(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	dir := fs.String("dir", ".reqtape", "recording directory")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	n, err := edge.Fetch(ctx, *dir)
	if err != nil {
		return err
	}
	list, err := edge.List(*dir)
	if err != nil {
		return err
	}
	fmt.Printf("%d new\n", n)
	for _, c := range list {
		note := ""
		if !c.Complete {
			note = "  (body too large, cannot be reproduced)"
		}
		fmt.Printf("%s  %s  %d  %s %s%s\n", c.ID, c.Time.Local().Format("2006-01-02 15:04:05"), c.Status, c.Method, c.Host+c.URI, note)
	}
	return nil
}

func reproduce(args []string) (int, error) {
	fs := flag.NewFlagSet("reproduce", flag.ExitOnError)
	c := commonFlags(fs)
	rf := recordFlags(fs)
	writes := fs.Bool("allow-writes", false, "let the app change real data")
	timeout := fs.Duration("timeout", time.Minute, "maximum time to wait")
	command, err := parse(fs, args)
	if err != nil {
		return 2, err
	}
	if fs.NArg() > 1 {
		command = commandArgs(fs.Args()[1:])
	}
	if fs.NArg() == 0 || len(command) == 0 {
		return 2, errors.New("a capture ID (see reqtape fetch) and a command that starts the app are required")
	}
	capture, err := edge.Load(*c.dir, fs.Arg(0))
	if err != nil {
		return 2, err
	}
	req, err := capture.Request()
	if err != nil {
		return 2, err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	k, err := rf.kit(c, filepath.Join(*c.dir, "reproduce"), !*writes)
	if err != nil {
		return 2, err
	}
	r := k.recorder()
	r.KeepAll = true
	var saved *tape.Tape
	r.Saved = func(t *tape.Tape) { saved = t }
	w, err := k.worker(ctx, r, command, *c.set)
	if err != nil {
		return 2, err
	}
	pool, err := proc.NewPool([]*proc.Worker{w})
	if err != nil {
		return 2, err
	}
	defer pool.Close()
	pool.ServeHTTP(&discard{header: http.Header{}}, req.WithContext(ctx))
	if saved == nil {
		return 2, errors.New("the request could not be recorded")
	}
	fmt.Printf("\n%s %s\ncaptured: %d   now: %d\n\n", capture.Method, capture.URI, capture.Status, saved.Response.Status)
	for _, call := range saved.Calls {
		if call.Error != "" {
			fmt.Printf("failed outbound call: %s (%s)\n\n", call, call.Error)
		}
	}
	if saved.Response.Status < 500 {
		fmt.Println("NOT REPRODUCED: the data may have changed since, or the local code or settings differ")
		if slices.ContainsFunc(saved.Events, func(e *tape.Event) bool { return e.Assumed }) {
			fmt.Println("Writes were not executed, so errors they cause do not show up. With a copy of the database, try --allow-writes.")
		}
		return 1, nil
	}
	fmt.Printf("REPRODUCED. Fix the code, then run it without the databases:\n  reqtape run %s -- ...\n", saved.ID)
	return 0, nil
}

// discard is a client that is only interested in the recording.
type discard struct{ header http.Header }

func (d *discard) Header() http.Header         { return d.header }
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(int)             {}
