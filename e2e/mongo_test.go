package e2e

import (
	"bufio"
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mustafaomereser/reqtape/internal/mongowire"
	"github.com/mustafaomereser/reqtape/internal/tape"
)

// The servers have to be running: REQTAPE_MONGO is the address of the primary of a
// replica set, REQTAPE_MONGO_LOGIN that of a server with the user root:mongo-hunter2.
func TestMongo(t *testing.T) {
	replicaSet, login := os.Getenv("REQTAPE_MONGO"), os.Getenv("REQTAPE_MONGO_LOGIN")
	if replicaSet == "" || login == "" {
		t.Skip("REQTAPE_MONGO or REQTAPE_MONGO_LOGIN is not set")
	}
	reqtape, tmp, db, stopDB := setup(t)
	set := []string{"--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}", "--set"}
	sessions, ids := map[string]*session{}, map[string]string{}
	for name, command := range languages(t, tmp) {
		if !fullApp(name) {
			continue
		}
		if name == "php" && exec.Command("php", "-r", "exit(class_exists('MongoDB\\Driver\\Manager') ? 0 : 1);").Run() != nil {
			t.Log("php skipped: the mongodb extension is not installed")
			continue
		}
		server, url := replicaSet, "MONGO=mongodb://{mongo}/"
		if name == "php" || name == "python" {
			server, url = login, "MONGO=mongodb://root:mongo-hunter2@{mongo}/"
		}
		s := &session{reqtape: reqtape, tapes: filepath.Join(tmp, "tapes-"+name), front: freeAddr(t), command: command}
		args := append([]string{"record", "--workers", "1", "--dir", s.tapes, "--listen", s.front, "--db", db, "--mongo", server}, append(set, url)...)
		stop := start(t, s.front, nil, reqtape, append(append(args, "--"), command...)...)
		s.get(t, "/doc?id=a", 500)
		s.newest(t, 1)
		s.get(t, "/doc?id=b", 500)
		ids[name] = s.newest(t, 2)
		stop()
		sessions[name] = s
		if server == replicaSet {
			s.readOnly(t, "/doc?id=b", func() string { return countViews(t, replicaSet) }, append([]string{"--db", db, "--mongo", server}, append(set, url)...)...)
		}

		file, err := os.ReadFile(filepath.Join(s.tapes, ids[name]+".json"))
		if err != nil {
			t.Fatal(err)
		}
		recorded, err := tape.Load(s.tapes, ids[name])
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range append(recorded.Events, recorded.Background...) {
			file = append(append(file, e.Query...), bytes.Join(e.Response, nil)...)
		}
		for _, secret := range []string{"hunter2", "ada@"} {
			if bytes.Contains(file, []byte(secret)) {
				t.Errorf("%s: the recording contains %q", name, secret)
			}
		}
	}
	stopDB()

	for name, s := range sessions {
		t.Run(name, func(t *testing.T) {
			for mode, want := range map[string]string{"": "STILL FAILING", "fixed": "FIXED"} {
				args := append([]string{"run", "--dir", s.tapes, "--app", freeAddr(t), "--db-listen", freeAddr(t), "--mongo-listen", freeAddr(t), "--out-listen", freeAddr(t)},
					append(set, "MONGO=mongodb://{mongo}/")...)
				cmd := exec.Command(reqtape, append(append(args, ids[name], "--"), s.command...)...)
				cmd.Env = append(os.Environ(), "DEMO_MODE="+mode)
				out, _ := cmd.CombinedOutput()
				t.Logf("\n%s", out)
				if !strings.Contains(string(out), "\n"+want) {
					t.Errorf("mode %q: want %s", mode, want)
				}
			}
		})
	}
}

func countViews(t *testing.T, addr string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := mongowire.Write(conn, &mongowire.Message{ID: 1, Doc: mongowire.Document(mongowire.String("count", "views"), mongowire.String("$db", "demo"))}); err != nil {
		t.Fatal(err)
	}
	m, err := mongowire.Read(bufio.NewReader(conn))
	if err != nil {
		t.Fatal(err)
	}
	list, err := mongowire.Elements(m.Doc)
	for _, e := range list {
		if e.Name == "n" {
			return strconv.FormatInt(e.Number(), 10)
		}
	}
	t.Fatalf("no count: %v", err)
	return ""
}
