// Package appenv builds the environment that makes common runtimes send their
// outbound HTTP traffic through reqtape and trust its certificates.
package appenv

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Write stores the CA bundle and PHP settings that Vars refers to. When replaying,
// it also turns off PHP features that would bypass the proxy and reach the network.
func Write(dir string, ca []byte, replaying bool) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(phpDir(dir), 0o700); err != nil {
		return err
	}
	// These settings replace the default bundle, so keep the system roots for
	// connections that do not use the proxy.
	bundle := append(append(bytes.Clone(ca), '\n'), systemRoots()...)
	if err := os.WriteFile(caFile(dir), bundle, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.jks"), keyStore(bundle), 0o644); err != nil {
		return err
	}
	// PHP's curl ignores curl.cainfo when openssl.cafile is set.
	path := "\"" + filepath.ToSlash(caFile(dir)) + "\"\n"
	ini := "openssl.cafile=" + path + "curl.cainfo=" + path
	if replaying {
		ini += "allow_url_fopen=Off\nSMTP=127.0.0.1\nsmtp_port=1\nsendmail_path=\"reqtape-mail-disabled\"\n"
	}
	return os.WriteFile(filepath.Join(phpDir(dir), "reqtape.ini"), []byte(ini), 0o644)
}

// Vars returns the KEY=VALUE pairs an app has to be started with.
func Vars(dir, proxy string) ([]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(proxy)
	if err != nil {
		return nil, err
	}
	java := fmt.Sprintf("-Dhttp.proxyHost=%s -Dhttp.proxyPort=%s -Dhttps.proxyHost=%[1]s -Dhttps.proxyPort=%[2]s -Dhttp.nonProxyHosts= \"-Djavax.net.ssl.trustStore=%[3]s\" -Djavax.net.ssl.trustStoreType=JKS",
		host, port, filepath.Join(dir, "ca.jks"))
	url, ca := "http://"+proxy, caFile(dir)
	vars := []string{
		"HTTP_PROXY=" + url, "HTTPS_PROXY=" + url, "NO_PROXY=",
		"NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS=" + ca,
		"SSL_CERT_FILE=" + ca, "REQUESTS_CA_BUNDLE=" + ca, "CURL_CA_BUNDLE=" + ca,
		"JAVA_TOOL_OPTIONS=" + strings.TrimSpace(os.Getenv("JAVA_TOOL_OPTIONS")+" "+java),
		// The leading separator keeps PHP's own scan directory.
		"PHP_INI_SCAN_DIR=" + os.Getenv("PHP_INI_SCAN_DIR") + string(os.PathListSeparator) + phpDir(dir),
	}
	if runtime.GOOS != "windows" { // names are case-insensitive there
		vars = append(vars, "http_proxy="+url, "https_proxy="+url, "no_proxy=")
	}
	return vars, nil
}

func caFile(dir string) string { return filepath.Join(dir, "ca.pem") }
func phpDir(dir string) string { return filepath.Join(dir, "php") }
