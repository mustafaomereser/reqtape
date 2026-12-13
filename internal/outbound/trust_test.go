package outbound

import (
	"crypto/x509"
	"os"
	"testing"
	"time"
)

// A lasting authority is used for every run, and its certificates are valid
// with a clock frozen long before it was made. Adding it to the system store is
// not tested: the system asks the user to confirm.
func TestLoad(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"APPDATA", "XDG_CONFIG_HOME", "HOME"} {
		t.Setenv(k, home)
	}
	at := time.Date(2015, 6, 1, 12, 0, 0, 0, time.UTC)
	fresh, err := Load(at)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := TrustDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := create(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir + "/ca-key.pem"); err != nil || (info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("key file: %v %v", info, err)
	}
	a, err := Load(at)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if string(a.PEM) != string(b.PEM) || string(a.PEM) == string(fresh.PEM) {
		t.Fatal("the lasting authority was not used")
	}
	leaf, err := a.leaf("api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(b.PEM)
	cert, _ := x509.ParseCertificate(leaf.Certificate[0])
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "api.example.com", CurrentTime: at}); err != nil {
		t.Error(err)
	}
}
