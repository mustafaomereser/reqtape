package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/tape"
)

// A command line, such as a queue job, is recorded when it fails and replayed
// without the database.
func TestCommand(t *testing.T) {
	if _, err := exec.LookPath("php"); err != nil {
		t.Skip("php is not installed")
	}
	reqtape, tmp, db, stopDB := setup(t)
	tapes := filepath.Join(tmp, "tapes")
	reqtapeRun := func(code int, env []string, want string, args ...string) string {
		t.Helper()
		cmd := exec.Command(reqtape, args...)
		cmd.Env = append(os.Environ(), env...)
		out, _ := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != code || !strings.Contains(string(out), want) {
			t.Errorf("%v: exit code %d, want %d and %q\n%s", args, got, code, want, out)
		}
		return string(out)
	}
	job := func(id string) []string {
		return []string{"exec", "--dir", tapes, "--db", db, "--set", "DB_PORT={mysql_port}", "--", "php", "app/job.php", id, "ada@example.com"}
	}
	reqtapeRun(0, nil, "sent confirmation of order 1 to ada@example.com", job("1")...)
	reqtapeRun(3, nil, "customer has no email", job("2")...)
	list, err := tape.List(tapes)
	if err != nil || len(list) != 1 {
		t.Fatalf("%d recordings, want 1: %v", len(list), err)
	}
	rec := list[0]
	if rec.Response.Status != 3 || !strings.Contains(string(rec.Response.Body), "customer has no email") {
		t.Errorf("exit code %d, output %q", rec.Response.Status, rec.Response.Body)
	}
	if line := strings.Join(rec.Command, " "); strings.Contains(line, "ada@") || !strings.Contains(line, "{mysql_port}") && !strings.Contains(line, "job.php 2") {
		t.Errorf("command line: %s", line)
	}
	stopDB()

	replay := []string{"run", "--dir", tapes, "--set", "DB_PORT={mysql_port}", rec.ID}
	reqtapeRun(1, nil, "STILL FAILING", replay...)
	reqtapeRun(0, []string{"DEMO_MODE=fixed"}, "FIXED", replay...)
	out := reqtapeRun(0, []string{"DEMO_MODE=fixed"}, "recorded: exit 3   now: exit 0", replay...)
	if strings.Contains(out, "query was not recorded") {
		t.Errorf("the replay asked for data that was not recorded:\n%s", out)
	}

	// A wrong address would let the job reach a real database; say so.
	reqtapeRun(1, nil, "is --set missing?", "run", "--dir", tapes, "--set", "DB_PORT=1", rec.ID)

	tests := filepath.Join(tmp, "tests")
	reqtapeRun(0, nil, "", "keep", "--dir", tapes, "--tests", tests, rec.ID)
	reqtapeRun(1, nil, "0 of 1 passed", "test", "--tests", tests, "--set", "DB_PORT={mysql_port}")
	reqtapeRun(0, []string{"DEMO_MODE=fixed"}, "1 of 1 passed", "test", "--tests", tests, "--set", "DB_PORT={mysql_port}")
}
