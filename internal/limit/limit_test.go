package limit

import (
	"bytes"
	"context"
	"flag"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"1048576": 1 << 20, "20MB": 20e6, "20mb": 20e6, "1.5GiB": 3 << 29,
		"64 KiB": 64 << 10, "7B": 7, "3kB": 3000,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-5MB", "20M", "MB", "1e9", "infGB", "NaN", "0x10", "99999999999GiB", "5 MB/s"} {
		if got, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestRegisterFlags(t *testing.T) {
	parse := func(args ...string) (Limits, error) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		get := RegisterFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return get()
	}
	l, err := parse()
	if err != nil || l != (Limits{}) {
		t.Errorf("no flags: %+v, %v", l, err)
	}
	l, err = parse("--max-threads=2", "--max-memory=1GiB", "--max-rate=5MB")
	if err != nil || l.Threads != 2 || l.Memory != 1<<30 || l.Rate.PerSecond() != 5e6 {
		t.Errorf("all flags: %+v, %v", l, err)
	}
	for arg, want := range map[string]string{
		"--max-threads=-1":  "--max-threads",
		"--max-memory=lots": "--max-memory",
		"--max-rate=1kB":    "at least 256KiB",
	} {
		if _, err := parse(arg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want one naming %q", arg, err, want)
		}
	}
}

// fakeClock makes a Rate's sleeps move its own time.
func fakeClock(r *Rate) *time.Time {
	now := time.Unix(0, 0)
	r.now = func() time.Time { return now }
	r.sleep = func(d time.Duration) { now = now.Add(d) }
	return &now
}

// memConn is a connection that reads from in and writes to out.
type memConn struct {
	net.Conn
	in  io.Reader
	out bytes.Buffer
}

func (m *memConn) Read(p []byte) (int, error)  { return m.in.Read(p) }
func (m *memConn) Write(p []byte) (int, error) { return m.out.Write(p) }

func TestRateIsSharedAndBothWays(t *testing.T) {
	r := NewRate(1 << 20)
	now := fakeClock(r)
	data := bytes.Repeat([]byte("abcdefgh"), 256<<10) // 2 MiB
	a := &memConn{in: bytes.NewReader(data)}
	b := &memConn{in: bytes.NewReader(nil)}
	conns := []net.Conn{a, b}
	dial := r.Dial(func(context.Context, string, string) (net.Conn, error) {
		c := conns[0]
		conns = conns[1:]
		return c, nil
	})
	ca, _ := dial(context.Background(), "tcp", "")
	cb, _ := dial(context.Background(), "tcp", "")

	got, err := io.ReadAll(ca)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, %v; want the same %d", len(got), err, len(data))
	}
	if n, err := cb.Write(data); err != nil || n != len(data) || !bytes.Equal(b.out.Bytes(), data) {
		t.Fatalf("wrote %d bytes, %v", n, err)
	}
	// 4 MiB over the two at 1 MiB/s.
	if d := now.Sub(time.Unix(0, 0)); d < 3999*time.Millisecond || d > 4001*time.Millisecond {
		t.Errorf("took %v, want 4s", d)
	}
}

func TestRateSavesNothingUp(t *testing.T) {
	r := NewRate(1 << 20)
	now := fakeClock(r)
	r.pay(1 << 20)
	*now = now.Add(time.Hour)
	start := *now
	r.pay(1 << 20)
	if d := now.Sub(start); d != time.Second {
		t.Errorf("after an idle hour 1 MiB took %v, want 1s", d)
	}
}

func TestNilRate(t *testing.T) {
	var r *Rate
	c := &memConn{}
	got, _ := r.Dial(func(context.Context, string, string) (net.Conn, error) { return c, nil })(context.Background(), "", "")
	if got != net.Conn(c) || r.PerSecond() != 0 {
		t.Error("a nil Rate must leave connections alone")
	}
}
