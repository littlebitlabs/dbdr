package clickhouse

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// Bug 0006: native data must go over HTTPS when TLS is on, with the
// credentials inside the TLS session, and the certificate verified.

func serverCfg(t *testing.T, srv *httptest.Server, tls config.TLS) *config.Config {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return &config.Config{Hostname: u.Hostname(), HTTPPort: port, Username: "dumper", Password: "s3cret", TLS: tls}
}

func caFileFor(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHTTPNativeUsesTLSAndCarriesCredentialsInside(t *testing.T) {
	var gotTLS bool
	var gotUser, gotPass string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTLS = r.TLS != nil
		gotUser, gotPass, _ = r.BasicAuth()
		_, _ = io.WriteString(w, "native-bytes")
	}))
	defer srv.Close()

	cfg := serverCfg(t, srv, config.TLS{Mode: config.TLSVerifyFull, CAFile: caFileFor(t, srv)})
	client, err := newHTTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	buf, err := fetchForTest(t, client, cfg, "shop", "SELECT 1")
	if err != nil {
		t.Fatalf("httpFetchNative over verified TLS: %v", err)
	}
	if !gotTLS || gotUser != "dumper" || gotPass != "s3cret" || string(buf) != "native-bytes" {
		t.Errorf("tls=%v user=%q pass=%q body=%q", gotTLS, gotUser, gotPass, string(buf))
	}

	open := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader([]byte("x"))), nil }
	if err := httpInsertNative(context.Background(), client, cfg, "shop", "INSERT INTO t FORMAT Native", "", open); err != nil {
		t.Errorf("httpInsertNative over verified TLS: %v", err)
	}
}

func TestHTTPNativeVerifyFullRejectsUnknownCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	cfg := serverCfg(t, srv, config.TLS{Mode: config.TLSVerifyFull}) // system roots only: the test cert is unknown
	client, err := newHTTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetchForTest(t, client, cfg, "shop", "SELECT 1"); err == nil {
		t.Error("verify-full accepted a certificate from an unknown CA")
	}

	cfg.TLS = config.TLS{Mode: config.TLSRequire} // encrypt without verifying
	client, _ = newHTTPClient(cfg)
	if _, err := fetchForTest(t, client, cfg, "shop", "SELECT 1"); err != nil {
		t.Errorf("require should accept any certificate: %v", err)
	}
}

func TestHTTPNativePlainOnlyWhenDisabled(t *testing.T) {
	var gotTLS bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotTLS = r.TLS != nil }))
	defer srv.Close()

	cfg := serverCfg(t, srv, config.TLS{Mode: config.TLSDisable})
	client, _ := newHTTPClient(cfg)
	if _, err := fetchForTest(t, client, cfg, "shop", "SELECT 1"); err != nil || gotTLS {
		t.Errorf("disable: err=%v tls=%v, want a plain request", err, gotTLS)
	}

	cfg.TLS = config.TLS{Mode: config.TLSRequire} // plain server, TLS client: must fail, never fall back
	client, _ = newHTTPClient(cfg)
	if _, err := fetchForTest(t, client, cfg, "shop", "SELECT 1"); err == nil {
		t.Error("a TLS client fell back to plain HTTP")
	}
}

func TestNativeClientOptionsCarryTLS(t *testing.T) {
	opts, err := clientOptions(&config.Config{Hostname: "db.example", Port: 9440, Username: "u", TLS: config.TLS{Mode: config.TLSVerifyFull}})
	if err != nil {
		t.Fatal(err)
	}
	if opts.TLS == nil || opts.TLS.InsecureSkipVerify || opts.TLS.ServerName != "db.example" {
		t.Errorf("native TCP TLS = %+v, want a verifying config for db.example", opts.TLS)
	}
	opts, _ = clientOptions(&config.Config{Hostname: "h", Port: 9000, TLS: config.TLS{Mode: config.TLSDisable}})
	if opts.TLS != nil {
		t.Error("disable must leave native TCP TLS off")
	}
}
