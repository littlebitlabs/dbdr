package config

import (
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/safe"
)

// TLSMode says whether, and how strictly, connections to the database are
// encrypted. There is deliberately no "prefer" or "allow": a mode that
// quietly falls back to plain text is how bug 0007 happened.
type TLSMode string

const (
	// TLSVerifyFull encrypts and checks the server's certificate chain and
	// host name. The default.
	TLSVerifyFull TLSMode = "verify-full"
	// TLSRequire encrypts but doesn't check the certificate: protects
	// against eavesdropping, not against an attacker in the middle.
	TLSRequire TLSMode = "require"
	// TLSDisable sends everything, credentials included, in plain text.
	TLSDisable TLSMode = "disable"
)

// TLS holds the --tls, --tls-ca, --tls-server-name, --tls-cert and --tls-key settings, shared by
// every command and every engine (bugs 0006, 0007).
type TLS struct {
	Mode       TLSMode
	CAFile     string // PEM bundle of trusted CAs; empty means the system trust store
	ServerName string // name to verify the certificate against; empty means the host
	CertFile   string // PEM certificate to show a server that asks clients for one; empty means none
	KeyFile    string // the private key of CertFile
}

// Enabled reports whether connections are encrypted.
func (t TLS) Enabled() bool { return t.Mode != TLSDisable }

// DisableWarning is printed to stderr whenever --tls=disable is chosen.
const DisableWarning = "warning: --tls=disable: the password and all data cross the network in plain text"

// ParseTLSMode parses a --tls value. Empty means the default, verify-full.
func ParseTLSMode(s string) (TLSMode, error) {
	switch m := TLSMode(strings.ToLower(strings.TrimSpace(s))); m {
	case "":
		return TLSVerifyFull, nil
	case TLSVerifyFull, TLSRequire, TLSDisable:
		return m, nil
	default:
		return "", fmt.Errorf("invalid --tls value %q: must be verify-full, require, or disable", s)
	}
}

// ClientConfig builds the *tls.Config for connecting to host, or returns
// nil when TLS is disabled. TLS 1.2 is the minimum.
func (t TLS) ClientConfig(host string) (*tls.Config, error) {
	if !t.Enabled() {
		return nil, nil
	}
	c := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
	}
	if t.ServerName != "" {
		c.ServerName = t.ServerName
	}
	if t.CAFile != "" {
		pemBytes, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read --tls-ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("--tls-ca %s: no PEM certificates found", t.CAFile)
		}
		c.RootCAs = pool
	}
	if t.CertFile != "" {
		cert, err := clientCertificate(t.CertFile, t.KeyFile)
		if err != nil {
			return nil, err
		}
		c.Certificates = []tls.Certificate{cert}
	}
	if t.Mode == TLSRequire {
		c.InsecureSkipVerify = true // encrypt only; documented as such
	}
	return c, nil
}

// clientCertificate reads the pair of --tls-cert and --tls-key. The key is a
// secret, so its file is held to the rule of --password-file.
func clientCertificate(certFile, keyFile string) (tls.Certificate, error) {
	key, err := readPrivateFile("--tls-key", keyFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("--tls-cert: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("--tls-cert %s with --tls-key %s: %w", certFile, keyFile, err)
	}
	return cert, nil
}

// RegisterTLSFlags adds --tls, --tls-ca, --tls-server-name, --tls-cert and --tls-key to fs, and
// returns a function that, after fs.Parse, validates them (including
// that --tls-ca is a readable PEM bundle) and prints DisableWarning when
// plain text was asked for.
func RegisterTLSFlags(fs *flag.FlagSet) func() (TLS, error) {
	mode := fs.String("tls", string(TLSVerifyFull), "Connection encryption: verify-full (encrypt and verify the server certificate; default) | require (encrypt, don't verify) | disable (plain text)")
	ca := fs.String("tls-ca", "", "PEM file of CA certificates to trust for --tls=verify-full (default: the system trust store)")
	serverName := fs.String("tls-server-name", "", "Name to verify the server certificate against, when it differs from --hostname (e.g. through a tunnel)")
	cert := fs.String("tls-cert", "", "PEM file of the certificate to show a server that asks its clients for one; needs --tls-key")
	key := fs.String("tls-key", "", "PEM file of the private key of --tls-cert. The file must not be readable by group or others")
	return func() (TLS, error) {
		m, err := ParseTLSMode(*mode)
		if err != nil {
			return TLS{}, err
		}
		if (*cert == "") != (*key == "") {
			return TLS{}, fmt.Errorf("--tls-cert and --tls-key go together; only one was given")
		}
		if m == TLSDisable && *cert != "" {
			return TLS{}, fmt.Errorf("--tls-cert needs TLS, and --tls=disable turns it off")
		}
		t := TLS{Mode: m, CAFile: *ca, ServerName: *serverName, CertFile: *cert, KeyFile: *key}
		if _, err := t.ClientConfig("validate"); err != nil {
			return TLS{}, err
		}
		if m == TLSDisable {
			fmt.Fprintln(safe.Stderr, DisableWarning)
		}
		return t, nil
	}
}

// DefaultHTTPPort is ClickHouse's HTTPS port with TLS, its HTTP port without.
func DefaultHTTPPort(tlsEnabled bool) int {
	if tlsEnabled {
		return 8443
	}
	return 8123
}
