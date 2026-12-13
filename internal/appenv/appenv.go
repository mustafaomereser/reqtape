// Package appenv builds the environment that makes common runtimes send their
// outbound HTTP traffic through reqtape and trust its certificates.
package appenv

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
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
	prepend := filepath.Join(phpDir(dir), "reqtape-prepend.php")
	if err := os.WriteFile(prepend, []byte(prependPHP()), 0o644); err != nil {
		return err
	}
	ini += "auto_prepend_file=\"" + filepath.ToSlash(prepend) + "\"\n"
	if replaying {
		ini += "SMTP=127.0.0.1\nsmtp_port=1\nsendmail_path=\"reqtape-mail-disabled\"\n"
	}
	return os.WriteFile(filepath.Join(phpDir(dir), "reqtape.ini"), []byte(ini), 0o644)
}

// prependPHP runs before every PHP script. PHP's built-in server keeps the
// environment out of $_SERVER, which is the only place where Guzzle looks for
// proxy settings outside the command line. HTTP_PROXY is left out: Guzzle ignores
// it there on purpose, since a request header could set it. A prepend file the
// app already has still runs.
func prependPHP() string {
	out := `<?php
// Written by reqtape.
foreach (['HTTPS_PROXY', 'https_proxy', 'NO_PROXY', 'no_proxy'] as $reqtapeName) {
    if (!isset($_SERVER[$reqtapeName]) && ($reqtapeValue = getenv($reqtapeName)) !== false) {
        $_SERVER[$reqtapeName] = $reqtapeValue;
    }
}
unset($reqtapeName, $reqtapeValue);
// URL streams such as file_get_contents() ignore proxy variables, but use the
// default context when the call has no context of its own.
if (($reqtapeProxy = parse_url((string) getenv('HTTPS_PROXY'))) && isset($reqtapeProxy['host'], $reqtapeProxy['port'])) {
    stream_context_set_default(['http' => ['proxy' => 'tcp://' . $reqtapeProxy['host'] . ':' . $reqtapeProxy['port'], 'request_fulluri' => true]]);
}
unset($reqtapeProxy);
`
	if php, err := exec.LookPath("php"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if before, err := exec.CommandContext(ctx, php, "-r", "echo ini_get('auto_prepend_file');").Output(); err == nil && len(bytes.TrimSpace(before)) > 0 {
			quoted := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(string(bytes.TrimSpace(before)))
			out += "require '" + quoted + "';\n"
		}
	}
	return out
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
		"SSL_CERT_FILE=" + ca, "REQUESTS_CA_BUNDLE=" + ca, "CURL_CA_BUNDLE=" + ca, "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=" + ca, "PGSSLROOTCERT=" + ca,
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
