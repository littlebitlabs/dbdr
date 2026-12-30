package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Bugs 0006 and 0007: one --tls setting for every command and engine,
// secure by default.

// writeTestCA writes a self-signed CA certificate as PEM and returns its path.
func writeTestCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "dbdr test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseTLSMode(t *testing.T) {
	for in, want := range map[string]TLSMode{
		"": TLSVerifyFull, "verify-full": TLSVerifyFull, "VERIFY-FULL": TLSVerifyFull,
		"require": TLSRequire, "disable": TLSDisable, " disable ": TLSDisable,
	} {
		got, err := ParseTLSMode(in)
		if err != nil || got != want {
			t.Errorf("ParseTLSMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"prefer", "allow", "verify-ca", "on", "true"} {
		if _, err := ParseTLSMode(bad); err == nil {
			t.Errorf("ParseTLSMode(%q) succeeded, want an error (no silent-fallback modes)", bad)
		}
	}
}

func TestTLSClientConfig(t *testing.T) {
	ca := writeTestCA(t)

	if c, err := (TLS{Mode: TLSDisable}).ClientConfig("db.example"); err != nil || c != nil {
		t.Errorf("disable: got %v, %v; want nil config", c, err)
	}

	c, err := (TLS{Mode: TLSRequire}).ClientConfig("db.example")
	if err != nil || c == nil || !c.InsecureSkipVerify {
		t.Errorf("require: got %+v, %v; want InsecureSkipVerify", c, err)
	}

	c, err = (TLS{Mode: TLSVerifyFull, CAFile: ca}).ClientConfig("db.example")
	if err != nil || c == nil {
		t.Fatalf("verify-full: %v", err)
	}
	if c.InsecureSkipVerify {
		t.Error("verify-full must verify the certificate")
	}
	if c.ServerName != "db.example" {
		t.Errorf("ServerName = %q, want the host", c.ServerName)
	}
	if c.RootCAs == nil {
		t.Error("verify-full with --tls-ca must use that CA")
	}
	if c.MinVersion < 0x0303 { // tls.VersionTLS12
		t.Errorf("MinVersion = %#x, want at least TLS 1.2", c.MinVersion)
	}

	c, _ = (TLS{Mode: TLSVerifyFull, ServerName: "cert.name"}).ClientConfig("127.0.0.1")
	if c.ServerName != "cert.name" {
		t.Errorf("ServerName = %q, want the --tls-server-name override", c.ServerName)
	}
	if c.RootCAs != nil {
		t.Error("without --tls-ca the system trust store must be used (RootCAs nil)")
	}

	if _, err := (TLS{Mode: TLSVerifyFull, CAFile: filepath.Join(t.TempDir(), "missing.pem")}).ClientConfig("h"); err == nil {
		t.Error("an unreadable --tls-ca must be an error")
	}
	junk := filepath.Join(t.TempDir(), "junk.pem")
	_ = os.WriteFile(junk, []byte("not a certificate"), 0o600)
	if _, err := (TLS{Mode: TLSVerifyFull, CAFile: junk}).ClientConfig("h"); err == nil {
		t.Error("a --tls-ca with no certificates must be an error")
	}
}

func TestDefaultPortFollowsTLS(t *testing.T) {
	cases := []struct {
		engine DatabaseType
		tls    bool
		want   int
	}{
		{ClickHouse, true, 9440}, {ClickHouse, false, 9000},
		{Postgres, true, 5432}, {Postgres, false, 5432},
		{MySQL, true, 3306}, {MySQL, false, 3306},
		{"nosuch", true, 0},
	}
	for _, c := range cases {
		if got := DefaultPort(c.engine, c.tls); got != c.want {
			t.Errorf("DefaultPort(%q, tls=%v) = %d, want %d", c.engine, c.tls, got, c.want)
		}
	}
	if DefaultHTTPPort(true) != 8443 || DefaultHTTPPort(false) != 8123 {
		t.Errorf("DefaultHTTPPort = %d/%d, want 8443 with TLS, 8123 without", DefaultHTTPPort(true), DefaultHTTPPort(false))
	}
}

func TestParse_TLSDefaultsToVerifyFull(t *testing.T) {
	cfg, err := Parse([]string{"-db=a", "-un=u"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLS.Mode != TLSVerifyFull {
		t.Errorf("TLS.Mode = %q, want verify-full by default", cfg.TLS.Mode)
	}
	if cfg.Port != 9440 || cfg.HTTPPort != 8443 {
		t.Errorf("ports = %d/%d, want the TLS defaults 9440/8443", cfg.Port, cfg.HTTPPort)
	}
}

func TestParse_TLSDisableUsesPlainPorts(t *testing.T) {
	cfg, err := Parse([]string{"-db=a", "-un=u", "--tls=disable"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLS.Mode != TLSDisable || cfg.Port != 9000 || cfg.HTTPPort != 8123 {
		t.Errorf("got mode %q ports %d/%d, want disable 9000/8123", cfg.TLS.Mode, cfg.Port, cfg.HTTPPort)
	}
}

func TestParse_TLSExplicitPortsWin(t *testing.T) {
	cfg, err := Parse([]string{"-db=a", "-un=u", "-pn=19000", "--http-port=18123"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 19000 || cfg.HTTPPort != 18123 {
		t.Errorf("ports = %d/%d, want the explicit 19000/18123", cfg.Port, cfg.HTTPPort)
	}
}

func TestParse_TLSFlags(t *testing.T) {
	ca := writeTestCA(t)
	cfg, err := Parse([]string{"-db=a", "-un=u", "--tls=require", "--tls-ca=" + ca, "--tls-server-name=db.internal"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLS != (TLS{Mode: TLSRequire, CAFile: ca, ServerName: "db.internal"}) {
		t.Errorf("TLS = %+v", cfg.TLS)
	}
	if _, err := Parse([]string{"-db=a", "-un=u", "--tls=prefer"}); err == nil {
		t.Error("--tls=prefer must be rejected")
	}
	if _, err := Parse([]string{"-db=a", "-un=u", "--tls-ca=/no/such/ca.pem"}); err == nil {
		t.Error("a missing --tls-ca must be rejected at parse time")
	}
}

func TestRegisterTLSFlags(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	get := RegisterTLSFlags(fs)
	if err := fs.Parse([]string{"--tls=disable"}); err != nil {
		t.Fatal(err)
	}
	got, err := get()
	if err != nil || got.Mode != TLSDisable {
		t.Errorf("got %+v, %v; want disable", got, err)
	}
}

// writeTestPair writes a certificate and its key as PEM, the key with mode.
func writeTestPair(t *testing.T, mode os.FileMode) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "dbdr test client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "c.crt"), filepath.Join(dir, "c.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), mode); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestClientCertificateFlags(t *testing.T) {
	crt, key := writeTestPair(t, 0o600)
	_, open := writeTestPair(t, 0o640)
	_, other := writeTestPair(t, 0o600)
	for name, c := range map[string]struct {
		args []string
		ok   bool
	}{
		"both":           {[]string{"--tls-cert=" + crt, "--tls-key=" + key}, true},
		"no key":         {[]string{"--tls-cert=" + crt}, false},
		"no certificate": {[]string{"--tls-key=" + key}, false},
		"readable key":   {[]string{"--tls-cert=" + crt, "--tls-key=" + open}, false},
		"another's key":  {[]string{"--tls-cert=" + crt, "--tls-key=" + other}, false},
		"without TLS":    {[]string{"--tls=disable", "--tls-cert=" + crt, "--tls-key=" + key}, false},
	} {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		resolve := RegisterTLSFlags(fs)
		if err := fs.Parse(c.args); err != nil {
			t.Fatal(err)
		}
		got, err := resolve()
		if (err == nil) != c.ok {
			t.Errorf("%s: error %v; want ok %v", name, err, c.ok)
		}
		if !c.ok || err != nil {
			continue
		}
		conf, err := got.ClientConfig("db.example")
		if err != nil || len(conf.Certificates) != 1 {
			t.Errorf("%s: %d certificates, %v; want the one given", name, len(conf.Certificates), err)
		}
	}
}
