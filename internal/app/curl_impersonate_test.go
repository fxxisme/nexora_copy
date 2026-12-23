package app

import (
	"bufio"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestCurlImageHomepageKeepsSessionOutOfArguments(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "curl-fixture")
	const script = `#!/bin/sh
set -eu
test "$1" = "--disable"
test "$2" = "--header"
test "$3" = "@-"
for arg do
  case "$arg" in *secret-*|--data-binary|--location) exit 1;; esac
done
headers=$(cat)
case "$headers" in *"Authorization: Bearer secret-token"*) ;; *) exit 2;; esac
case "$headers" in *"Oai-Device-Id: secret-device"*) ;; *) exit 3;; esac
case "$headers" in *"Oai-Session-Id: secret-session"*) ;; *) exit 4;; esac
printf 'HTTP/2 200 OK\r\n\r\n<html></html>'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	client := &UpstreamClient{
		client: &curlImpersonateClient{binGetter: func() (string, error) { return bin, nil }},
		token:  "secret-token", deviceID: "secret-device", sessionID: "secret-session",
	}
	if err := client.bootstrapWithRetry(t.Context(), true); err != nil {
		t.Fatal(err)
	}
}

func TestCurlSOCKSResolvesRemotelyAndVerifiesTLS(t *testing.T) {
	bin, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is not installed")
	}
	version, err := exec.Command(bin, "--version").Output()
	if err != nil || !strings.Contains(string(version), "HTTP2") {
		t.Skip("curl with HTTP2 support is required")
	}
	upstream := httptest.NewTLSServer(nil)
	defer upstream.Close()
	cert := upstream.Certificate()
	if len(cert.DNSNames) == 0 {
		t.Fatal("fixture certificate has no DNS hostname")
	}
	certPath := filepath.Join(t.TempDir(), "fixture-ca.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURL_CA_BUNDLE", certPath)
	t.Setenv("SSL_CERT_FILE", certPath)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	target, _ := url.Parse(upstream.URL)
	_, port, _ := net.SplitHostPort(target.Host)
	type socksTarget struct {
		kind byte
		host string
	}
	targets := make(chan socksTarget, 4)
	gateway, _ := registerSOCKSRetryFixture(t, target.Host, false, func(kind byte, address []byte) {
		targets <- socksTarget{kind, string(address)}
	})
	client, err := newCurlImpersonateClient(gateway, func() (string, error) { return bin, nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{cert.DNSNames[0], true},
		{"wrong-certificate.invalid", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(tc.host, port)+"/fixture", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if tc.ok {
				if err != nil {
					t.Fatalf("proxy DNS request with a trusted certificate failed: %v", err)
				}
				_, readErr := io.ReadAll(resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil || closeErr != nil {
					t.Fatalf("proxy DNS response failed: read=%v close=%v", readErr, closeErr)
				}
			} else {
				var exit *exec.ExitError
				if resp != nil {
					resp.Body.Close()
				}
				if !errors.As(err, &exit) || exit.ExitCode() != 60 {
					t.Fatalf("hostname mismatch did not fail certificate verification: %v", err)
				}
			}
			select {
			case observed := <-targets:
				if observed.kind != 3 || observed.host != tc.host {
					t.Fatal("curl resolved the destination locally instead of sending the hostname to SOCKS")
				}
			case <-ctx.Done():
				t.Fatal("SOCKS gateway did not receive the destination hostname")
			}
		})
	}
}

func TestReadCurlResponseHeaderSkipsProxyConnect(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader("HTTP/1.1 200 Connection established\r\nProxy-Agent: test\r\n\r\nHTTP/2 200\r\nContent-Type: application/json\r\n\r\n{\"ok\":true}"))
	status, _, header, err := readCurlResponseHeader(reader)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 || header.Get("Content-Type") != "application/json" || string(body) != `{"ok":true}` {
		t.Fatalf("status=%d headers=%v body=%q", status, header, body)
	}
}
