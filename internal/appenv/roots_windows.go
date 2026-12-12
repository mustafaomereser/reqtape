package appenv

import (
	"bytes"
	"encoding/pem"
	"syscall"
	"unsafe"
)

// systemRoots exports the root certificates of the Windows store as PEM.
func systemRoots() []byte {
	name, err := syscall.UTF16PtrFromString("ROOT")
	if err != nil {
		return nil
	}
	store, err := syscall.CertOpenSystemStore(0, name)
	if err != nil {
		return nil
	}
	defer syscall.CertCloseStore(store, 0)
	var out bytes.Buffer
	var cert *syscall.CertContext
	for {
		if cert, err = syscall.CertEnumCertificatesInStore(store, cert); err != nil || cert == nil {
			return out.Bytes()
		}
		pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: unsafe.Slice(cert.EncodedCert, cert.Length)})
	}
}
