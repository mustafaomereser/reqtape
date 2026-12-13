package recorder

import (
	"io"
	"strings"
	"time"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// Command records one run of a command line, such as a queue job or a cron
// script. args are kept as given, with their placeholders. run starts the
// command, copies its output to the writer and returns its exit code; an error
// means that it did not run, and nothing is recorded.
func (r *Recorder) Command(args []string, run func(output io.Writer) (int, error)) (int, error) {
	r.serial.Lock()
	defer r.serial.Unlock()
	c := &capture{prepared: map[string]bool{}, tape: &tape.Tape{
		Version: tape.Version, ID: tape.NewID(), Time: time.Now(), Command: args,
		Request: tape.Request{Method: "EXEC", URI: strings.Join(args, " ")},
	}}
	c.tape.Response.Type = "text/plain"
	r.mu.Lock()
	r.current = c
	r.mu.Unlock()
	output := &bodyHead{}
	code, err := run(output)
	if err != nil {
		c.rejected = "the command did not run"
	}
	c.tape.Response.Status = code
	r.finish(output)
	return code, err
}
