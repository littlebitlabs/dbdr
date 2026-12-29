// Package limit holds the caps a run puts on its own load: threads and
// memory per query, which the server enforces, and bytes per second,
// which this package enforces on the run's connections (issue #30).
package limit

import (
	"context"
	"flag"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits is what --max-threads, --max-memory and --max-rate ask for. The
// zero value limits nothing.
type Limits struct {
	Threads int   // per query; 0 is no limit
	Memory  int64 // bytes per query; 0 is no limit
	Rate    *Rate // nil is no limit
}

// MinRate is the lowest --max-rate. Under it, a full socket buffer takes
// longer to drain than ClickHouse's HTTP send timeout of 30 seconds.
const MinRate = 256 << 10

// RegisterFlags adds the three flags to fs and returns a function that
// validates them after fs.Parse.
func RegisterFlags(fs *flag.FlagSet) func() (Limits, error) {
	threads := fs.Int("max-threads", 0, "Threads the server may use for one query. Postgres: that many processes, counting parallel workers. Default: the server's own setting")
	memory := fs.String("max-memory", "", "ClickHouse: memory one query may use, e.g. 500MiB; the server fails a query that needs more. Default: the server's own setting")
	rate := fs.String("max-rate", "", "Bytes per second to exchange with the server, over all connections together, e.g. 20MB. Default: no limit")
	return func() (Limits, error) {
		var l Limits
		if *threads < 0 {
			return l, fmt.Errorf("--max-threads must not be negative, got %d", *threads)
		}
		l.Threads = *threads
		if *memory != "" {
			n, err := ParseSize(*memory)
			if err != nil {
				return l, fmt.Errorf("--max-memory: %w", err)
			}
			l.Memory = n
		}
		if *rate != "" {
			n, err := ParseSize(*rate)
			if err != nil {
				return l, fmt.Errorf("--max-rate: %w", err)
			}
			if n < MinRate {
				return l, fmt.Errorf("--max-rate must be at least 256KiB (a second), got %s", *rate)
			}
			l.Rate = NewRate(n)
		}
		return l, nil
	}
}

var units = []struct {
	suffix string
	factor float64
}{
	{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30},
	{"kb", 1e3}, {"mb", 1e6}, {"gb", 1e9},
	{"b", 1}, {"", 1},
}

// ParseSize reads a positive number of bytes: "1048576", "20MB", "1.5GiB".
func ParseSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	for _, u := range units {
		num, ok := strings.CutSuffix(t, u.suffix)
		if !ok {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err != nil || strings.Trim(strings.TrimSpace(num), "0123456789.") != "" {
			break
		}
		v := n * u.factor
		if v < 1 || v >= math.MaxInt64 {
			break
		}
		return int64(v), nil
	}
	return 0, fmt.Errorf("%q is not a size: give a number of bytes, or a number with kB, MB, GB, KiB, MiB or GiB", s)
}

// Rate paces every connection wrapped by it to one shared number of
// bytes per second. A nil *Rate paces nothing.
type Rate struct {
	perSecond int64

	mu   sync.Mutex
	next time.Time // when everything booked so far has been paid for

	now   func() time.Time
	sleep func(time.Duration)
}

// NewRate returns a Rate of perSecond bytes.
func NewRate(perSecond int64) *Rate {
	return &Rate{perSecond: perSecond, now: time.Now, sleep: time.Sleep}
}

// PerSecond is the rate in bytes, 0 for nil.
func (r *Rate) PerSecond() int64 {
	if r == nil {
		return 0
	}
	return r.perSecond
}

// pay books n bytes and sleeps until they fit under the rate. Time in
// which nothing was moved is not saved up for a burst later.
func (r *Rate) pay(n int) {
	if n <= 0 {
		return
	}
	cost := time.Duration(float64(n) / float64(r.perSecond) * float64(time.Second))
	r.mu.Lock()
	now := r.now()
	if r.next.Before(now) {
		r.next = now
	}
	r.next = r.next.Add(cost)
	wait := r.next.Sub(now)
	r.mu.Unlock()
	r.sleep(wait)
}

// piece is the most one read or write moves before it pays: a tenth of a
// second's worth, so that no sleep is long.
func (r *Rate) piece() int {
	return int(min(max(r.perSecond/10, 1), 256<<10))
}

// Dial wraps dial so that its connections share the rate. For a nil Rate
// it returns dial itself.
func (r *Rate) Dial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if r == nil {
		return dial
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &conn{Conn: c, rate: r}, nil
	}
}

type conn struct {
	net.Conn
	rate *Rate
}

func (c *conn) Read(p []byte) (int, error) {
	if m := c.rate.piece(); len(p) > m {
		p = p[:m]
	}
	n, err := c.Conn.Read(p)
	c.rate.pay(n)
	return n, err
}

func (c *conn) Write(p []byte) (int, error) {
	written := 0
	for {
		q := p[written:]
		if m := c.rate.piece(); len(q) > m {
			q = q[:m]
		}
		n, err := c.Conn.Write(q)
		written += n
		c.rate.pay(n)
		if err != nil || written >= len(p) {
			return written, err
		}
	}
}
