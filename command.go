package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"github.com/mustafaomereser/reqtape/internal/appenv"
	"github.com/mustafaomereser/reqtape/internal/recorder"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// execute runs a command line once, such as a queue job or a cron script, and
// records it when it fails. It exits with the command's exit code.
func execute(args []string) (int, error) {
	fs := flag.NewFlagSet("exec", flag.ExitOnError)
	c := commonFlags(fs)
	rf := recordFlags(fs)
	all := fs.Bool("all", false, "keep the recording even when the command succeeds")
	readOnly := fs.Bool("read-only", false, "do not let the command change anything in the databases or through outbound calls")
	perFailure := fs.Int("per-failure", 10, "recordings per hour of the same failing command; 0 for no limit")
	maxRecordings := fs.Int("max-recordings", 1000, "delete the oldest recordings beyond this number; 0 for no limit")
	notify := fs.String("notify", "", "webhook that gets a JSON message {\"text\": ...} for every recording, e.g. of Slack")
	if _, err := parse(fs, args); err != nil { // "cmd" of the settings file starts the web app, not this
		return 2, err
	}
	command := commandArgs(fs.Args())
	if len(command) == 0 {
		return 2, errors.New("a command is required, e.g. reqtape exec -- php artisan queue:work --once")
	}
	k, err := rf.kit(c, *c.dir, *readOnly)
	if err != nil {
		return 2, err
	}
	r := k.recorder()
	r.KeepAll, r.Limits = *all, &recorder.Limits{PerFailure: *perFailure, Total: *maxRecordings}
	if *notify != "" {
		r.Saved = func(t *tape.Tape) { sendNotice(*notify, t) } // before exiting
	}
	outl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 2, err
	}
	addrs, err := k.serve(r, outl, func(string) string { return "127.0.0.1:0" })
	if err != nil {
		return 2, err
	}
	for name, upstream := range k.others {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 2, err
		}
		addrs[name] = l.Addr().String()
		go r.ServeTCP(l, name, upstream)
	}
	vars, err := appenv.Vars(k.envDir, outl.Addr().String())
	if err != nil {
		return 2, err
	}
	env := append(vars, expand(*c.set, addrs)...)
	argv := expand(command, addrs)
	return r.Command(command, func(output io.Writer) (int, error) {
		return runCommand(argv, env, io.MultiWriter(os.Stdout, output), io.MultiWriter(os.Stderr, output))
	})
}

// runCommand runs argv in the foreground and returns its exit code. Interrupts
// reach the command; reqtape waits for it, so that its traffic is complete.
func runCommand(argv, env []string, stdout, stderr io.Writer) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return 127, err
	}
	go func() {
		for s := range signals {
			if s == syscall.SIGTERM { // Ctrl+C reaches the command by itself
				cmd.Process.Signal(s)
			}
		}
	}()
	err := cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		if code := exit.ExitCode(); code >= 0 {
			return code, nil
		}
		return 1, nil // ended by a signal
	default:
		return 1, fmt.Errorf("%s: %w", argv[0], err)
	}
}

// head keeps the first megabyte of a command's output, like a recording does.
type head struct {
	mu sync.Mutex
	b  []byte
}

func (h *head) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.b = append(h.b, p[:min(len(p), 1<<20-len(h.b))]...)
	return len(p), nil
}
