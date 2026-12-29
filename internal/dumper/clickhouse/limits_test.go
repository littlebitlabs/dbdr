package clickhouse

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/limit"
)

var wantLimited = map[string]string{
	"max_threads": "2", "max_memory_usage": "1000000", "max_execution_speed_bytes": "5000000",
	"timeout_before_checking_execution_speed": "0", "min_execution_speed": "0", "min_execution_speed_bytes": "0",
}

func limited() limit.Limits {
	return limit.Limits{Threads: 2, Memory: 1e6, Rate: limit.NewRate(5e6)}
}

func TestLimitsOnTCPOptions(t *testing.T) {
	opts, err := clientOptions(&config.Config{Hostname: "h", Port: 9000, TLS: config.TLS{Mode: config.TLSDisable}, Limits: limited()})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range wantLimited {
		if opts.Settings[k] != v {
			t.Errorf("%s = %v, want %s", k, opts.Settings[k], v)
		}
	}
	if opts.DialContext == nil || opts.ReadTimeout < time.Hour {
		t.Error("a rate needs a paced dialer and no five-minute read timeout")
	}

	opts, _ = clientOptions(&config.Config{Hostname: "h", Port: 9000, TLS: config.TLS{Mode: config.TLSDisable}})
	if len(opts.Settings) != 0 || opts.DialContext != nil || opts.ReadTimeout != 0 {
		t.Errorf("without limits nothing may change: %v", opts.Settings)
	}
}

// Every HTTP request dbdr makes must carry the limits.
func TestLimitsOnEveryHTTPRequest(t *testing.T) {
	var got []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query())
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(exceptionTagHeader, "tag")
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	_, port, _ := net.SplitHostPort(u.Host)
	cfg := &config.Config{Hostname: "127.0.0.1", TLS: config.TLS{Mode: config.TLSDisable}, Limits: limited()}
	cfg.HTTPPort, _ = net.LookupPort("tcp", port)
	client, err := newHTTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetchForTest(t, client, cfg, "a b", "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&nativeLoader{client: client, cfg: cfg}).query(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("rows")), nil }
	if err := httpInsertNative(context.Background(), client, cfg, "a b", "INSERT INTO `t&x` FORMAT Native", "q1", open); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("%d requests, want 3", len(got))
	}
	for i, q := range got {
		for k, v := range wantLimited {
			if q.Get(k) != v {
				t.Errorf("request %d: %s = %q, want %s", i, k, q.Get(k), v)
			}
		}
	}
	if got[0].Get("database") != "a b" || got[2].Get("query") != "INSERT INTO `t&x` FORMAT Native" || got[2].Get("query_id") != "q1" {
		t.Errorf("the request's own parameters were changed: %v", got)
	}
}

// The driver leaves TLS to a custom dialer, so a paced connection must
// bring its own: one layer, and never plain text.
func TestPacedConnectionUsesTLSOnce(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS() // for its certificate
	defer ts.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: ts.TLS.Certificates})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	first := make(chan byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, 1)
		if _, err := io.ReadFull(c, b); err != nil {
			b[0] = 0xff // handshake failed
		}
		first <- b[0]
	}()
	cfg := &config.Config{Hostname: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "u",
		TLS: config.TLS{Mode: config.TLSRequire}, Limits: limited()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = New().Connect(ctx, cfg) // the server hangs up; only what it saw matters
	select {
	case b := <-first:
		if b != 0 { // the client's hello packet, inside TLS
			t.Errorf("first decrypted byte is %#x, want the protocol's hello (0)", b)
		}
	case <-ctx.Done():
		t.Error("the server saw no TLS connection")
	}
}
