package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestConnectAddressPreservesTLSIdentity(t *testing.T) {
	var host, sni string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, sni = r.Host, r.TLS.ServerName
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	name := server.Certificate().DNSNames[0]
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = previous; transport.CloseIdleConnections() }()
	m := testMonitor()
	m.Target = "https://" + name + "/"
	m.ConnectAddress = server.Listener.Addr().String()
	m.ExpectedStatus = http.StatusNoContent
	if ok, _, detail := check(context.Background(), m, nil); !ok {
		t.Fatal(detail)
	}
	if host != name || sni != name {
		t.Fatalf("identity changed: host=%q sni=%q", host, sni)
	}
	m.Target = "https://wrong.example.invalid/"
	if ok, _, _ := check(context.Background(), m, nil); ok {
		t.Fatal("accepted certificate for a different hostname")
	}
}

func TestConnectAddressRedirectUsesOtherAuthority(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer source.Close()
	m := testMonitor()
	m.Target = "http://origin.example.invalid/"
	m.ConnectAddress = source.Listener.Addr().String()
	m.ExpectedStatus = http.StatusNoContent
	if ok, _, detail := check(context.Background(), m, nil); !ok {
		t.Fatal(detail)
	}
	m.DisableRedirects = true
	m.ExpectedStatus = http.StatusFound
	if ok, _, detail := check(context.Background(), m, nil); !ok {
		t.Fatal(detail)
	}
}

func TestConnectAddressValidation(t *testing.T) {
	for _, value := range []string{"192.0.2.1:443", "[2001:db8::1]:443", "example.invalid:443", "192.0.2.1:0", "192.0.2.1:65536", "192.0.2.1"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "owner_user: test\nowner_password_env: TEST_PASSWORD\nmonitors:\n  - id: test\n    type: http\n    target: https://example.invalid/\n    connect_address: '" + value + "'\n"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig(path)
		valid := value == "192.0.2.1:443" || value == "[2001:db8::1]:443"
		if (err == nil) != valid {
			t.Fatalf("%q: %v", value, err)
		}
	}
}
