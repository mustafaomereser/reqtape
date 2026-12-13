package e2e

import (
	"path/filepath"
	"testing"
)

// PHP answers a fatal error with 200 while display_errors is on. --fail-on
// records such a response, and a replay judges by the same text.
func TestFailOn(t *testing.T) {
	reqtape, tmp, db, stopDB := setup(t)
	defer stopDB()
	command := []string{"php", "-d", "display_errors=1", "-S", "{app}", "app/fatal.php"}
	s := record(t, reqtape, filepath.Join(tmp, "tapes"), db, command, nil, nil, "--fail-on", "Fatal error")
	s.get(t, "/", 200)
	id := s.newest(t, 1)
	s.stopApp()
	s.stopRec()
	s.run(t, id, 1, nil, "STILL FAILING")
	s.run(t, id, 0, []string{"DEMO_MODE=fixed"}, "FIXED")
}
