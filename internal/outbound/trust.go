package outbound

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// TrustDir holds the authority that "reqtape trust" adds to the system's trusted
// ones, for programs that ignore SSL_CERT_FILE: Go and .NET on Windows, Go on
// macOS. Its key is on disk, readable only by this user, unlike the key of an
// authority made for one run.
func TrustDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "reqtape"), nil
}

// Load returns the trusted authority if "reqtape trust" made one, and otherwise
// a new one that exists only in memory.
func Load(at time.Time) (*CA, error) {
	dir, err := TrustDir()
	if err != nil {
		return NewCA(at)
	}
	certPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if errors.Is(err, os.ErrNotExist) {
		return NewCA(at)
	}
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("the authority in %s: %w", dir, err)
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the authority in %s has an unexpected key", dir)
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	return &CA{PEM: certPEM, cert: cert, key: key, at: at, leaves: map[string]*tls.Certificate{}}, nil
}

// Trust creates the lasting authority if there is none and adds it to the
// trusted ones of this user. The system may ask the user to confirm.
func Trust() (string, error) {
	dir, err := TrustDir()
	if err != nil {
		return "", err
	}
	cert := filepath.Join(dir, "ca.pem")
	if _, err := os.Stat(cert); errors.Is(err, os.ErrNotExist) {
		if err := create(dir); err != nil {
			return "", err
		}
	}
	return cert, system(true, cert)
}

// Untrust removes the lasting authority from the trusted ones and deletes it.
func Untrust() error {
	dir, err := TrustDir()
	if err != nil {
		return err
	}
	cert := filepath.Join(dir, "ca.pem")
	if _, err := os.Stat(cert); err != nil {
		return err
	}
	if err := system(false, cert); err != nil {
		return err
	}
	return errors.Join(os.Remove(cert), os.Remove(filepath.Join(dir, "ca-key.pem")))
}

func create(dir string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	// Valid from long ago, for replays with a frozen clock.
	tmpl := template("reqtape trusted CA", time.Now())
	tmpl.NotBefore, tmpl.NotAfter = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Now().AddDate(10, 0, 0)
	tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.MaxPathLenZero = true, true, true
	tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// system adds the certificate to the trusted ones of this user, or removes it.
func system(add bool, cert string) error {
	var cmds [][]string
	keychain := filepath.Join(os.Getenv("HOME"), "Library", "Keychains", "login.keychain-db")
	switch {
	case runtime.GOOS == "windows" && add:
		cmds = [][]string{{"certutil", "-user", "-addstore", "Root", cert}}
	case runtime.GOOS == "windows":
		cmds = [][]string{{"certutil", "-user", "-delstore", "Root", "reqtape trusted CA"}}
	case runtime.GOOS == "darwin" && add:
		cmds = [][]string{{"security", "add-trusted-cert", "-r", "trustRoot", "-k", keychain, cert}}
	case runtime.GOOS == "darwin":
		cmds = [][]string{{"security", "remove-trusted-cert", cert}, {"security", "delete-certificate", "-c", "reqtape trusted CA", keychain}}
	}
	// Elsewhere programs read SSL_CERT_FILE, so there is nothing to do.
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %v\n%s", c[0], err, out)
		}
	}
	return nil
}
