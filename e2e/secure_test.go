package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// certificate creates one for 127.0.0.1 that is also its own CA.
func certificate(t *testing.T, dir string) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "reqtape test"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	b, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for file, block := range map[string]*pem.Block{cert: {Type: "CERTIFICATE", Bytes: der}, key: {Type: "PRIVATE KEY", Bytes: b}} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cert, key
}

// maybeTLS makes half of the apps use an encrypted connection to the server, and
// the other half when called with "not " and the name.
func maybeTLS(name, addr string) string {
	switch name {
	case "php", "node", "java", "not python", "not go", "not csharp", "not ruby":
		return "tls://" + addr
	}
	return addr
}

func query(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// readOnly runs the corrected app, which writes, and checks that the database
// stays as it is. count returns something that the writes would change.
func (s *session) readOnly(t *testing.T, path string, count func() string, flags ...string) {
	t.Helper()
	before := count()
	front := freeAddr(t)
	args := append([]string{"record", "--read-only", "--workers", "1", "--dir", s.tapes + "-readonly", "--listen", front}, flags...)
	args = append(args, "--")
	for _, c := range s.command {
		if s.app != "" { // record filled it in
			c = strings.ReplaceAll(c, s.app, "{app}")
		}
		args = append(args, c)
	}
	stop := start(t, front, []string{"DEMO_MODE=fixed"}, s.reqtape, args...)
	defer stop()
	(&session{front: front}).get(t, path, 200)
	if after := count(); after != before {
		t.Errorf("%s: data was changed while recording read-only: %s, then %s", s.command[0], before, after)
	}
}

// MySQL 8 logs in differently than MariaDB. Over TLS it wants the password itself;
// without, encrypted with its key. REQTAPE_MYSQL8 is the address of a server with
// the user root:mysql-hunter2 and the data of app/mysql.sql.
func TestMySQL8(t *testing.T) {
	db := os.Getenv("REQTAPE_MYSQL8")
	if db == "" {
		t.Skip("REQTAPE_MYSQL8 is not set")
	}
	tmp := t.TempDir()
	reqtape := buildReplay(t, tmp)
	set := []string{"--set", "DB_PORT={mysql_port}", "--set", "APP_PORT={app_port}", "--set", "DB_PASSWORD=mysql-hunter2"}
	for name, command := range languages(t, tmp) {
		if name == "ruby" {
			continue // mysql2 can only log in to MySQL 8 over TLS, which the proxy does not offer
		}
		for scheme, prefix := range map[string]string{"plain": "", "tls": "tls+insecure://"} {
			t.Run(name+"-"+scheme, func(t *testing.T) {
				// Forgets the logins that the server has already checked.
				query(t, exec.Command("docker", "exec", "mysql8", "mysql", "-h127.0.0.1", "-uroot", "-pmysql-hunter2", "-e", "FLUSH PRIVILEGES"))
				s := &session{reqtape: reqtape, tapes: filepath.Join(tmp, name+scheme), front: freeAddr(t), command: command}
				args := append([]string{"record", "--workers", "1", "--dir", s.tapes, "--listen", s.front, "--db", prefix + db}, set...)
				stop := start(t, s.front, nil, reqtape, append(append(args, "--"), command...)...)
				s.get(t, "/order?id=1", 200)
				s.get(t, "/order?id=2", 500)
				id := s.newest(t, 1)
				stop()
				for mode, want := range map[string]string{"": "STILL FAILING", "fixed": "FIXED"} {
					args := append([]string{"run", "--dir", s.tapes, "--app", freeAddr(t), "--db-listen", freeAddr(t), "--out-listen", freeAddr(t)}, set...)
					cmd := exec.Command(reqtape, append(append(args, id, "--"), command...)...)
					cmd.Env = append(os.Environ(), "DEMO_MODE="+mode)
					out, _ := cmd.CombinedOutput()
					if !strings.Contains(string(out), "\n"+want) {
						t.Errorf("mode %q: want %s\n%s", mode, want, out)
					}
				}
			})
		}
	}
}
