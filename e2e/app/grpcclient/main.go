// Command grpcclient is a test app that calls a gRPC method over HTTP/2 through
// the proxy in HTTPS_PROXY. It trusts the CAs in SSL_CERT_FILE on every system.
// GET /user?id=N answers 500 when the call fails, unless DEMO_MODE=fixed.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
)

func frame(s string) []byte {
	msg := append([]byte{0x0a, byte(len(s))}, s...)
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
}

func main() {
	roots := x509.NewCertPool()
	if b, err := os.ReadFile(os.Getenv("SSL_CERT_FILE")); err == nil {
		roots.AppendCertsFromPEM(b)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots}}}
	http.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequest("POST", os.Getenv("API_URL")+"/users.Users/Get", strings.NewReader(string(frame("user "+r.URL.Query().Get("id")))))
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("Te", "trailers")
		res, err := client.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		w.Header().Set("X-Protocol", res.Proto)
		switch status := res.Trailer.Get("Grpc-Status"); {
		case status == "0" && len(body) > 7:
			w.Write(body[7:])
		case status == "5" && os.Getenv("DEMO_MODE") == "fixed":
			http.Error(w, "no such user", http.StatusNotFound)
		default:
			http.Error(w, "grpc status "+status+": "+res.Trailer.Get("Grpc-Message"), http.StatusInternalServerError)
		}
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("APP_PORT"), nil))
}
