package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Bug 0012: rows whose split column is NULL match no range.
func TestBuildRangePredicates(t *testing.T) {
	if got := buildRangePredicates(`"k"`, nil); !reflect.DeepEqual(got, []string{""}) {
		t.Errorf("no boundaries: got %v", got)
	}
	got := buildRangePredicates(`"k"`, []string{"100", "o'brien"})
	want := []string{
		`"k" <= '100'`,
		`"k" > '100' AND "k" <= 'o''brien'`,
		`"k" > 'o''brien'`,
		`"k" IS NULL`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func testSpool(t *testing.T) *compress.Spool {
	t.Helper()
	s, err := compress.NewSpool(filepath.Join(t.TempDir(), "dump.zip"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func copyStream(rows []byte) []byte {
	return append(append(append([]byte{}, pgCopyHeader...), rows...), pgCopyTrailer...)
}

// Bug 0014: the header and trailer are stripped from the spooled stream
// exactly as they were from the in-memory one.
func TestSpoolRange_StripsHeaderAndTrailer(t *testing.T) {
	oneRow := []byte{0, 1, 0, 0, 0, 4, 0, 0, 0, 7}
	for name, rows := range map[string][]byte{
		"empty range": nil,
		"one row":     oneRow,
		"large range": bytes.Repeat(oneRow, 500_000),
	} {
		t.Run(name, func(t *testing.T) {
			spool := testSpool(t)
			copyOut := func(_ context.Context, w io.Writer, _ string) error {
				_, err := w.Write(copyStream(rows))
				return err
			}
			var out bytes.Buffer
			if err := spoolRange(context.Background(), copyOut, spool, 0, "COPY", &out, time.Sleep); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), rows) {
				t.Errorf("got %d bytes, want the %d bytes of row data", out.Len(), len(rows))
			}
			if size, _ := spool.Size(); size != 0 {
				t.Errorf("spool still holds %d bytes", size)
			}
		})
	}
}

func TestSpoolRange_FailedAttemptLeavesNothingBehind(t *testing.T) {
	spool := testSpool(t)
	attempts := 0
	copyOut := func(_ context.Context, w io.Writer, _ string) error {
		attempts++
		if attempts == 1 {
			_, _ = w.Write(append(append([]byte{}, pgCopyHeader...), []byte("half a row that must not survive")...))
			return errors.New("connection reset by peer")
		}
		_, err := w.Write(copyStream([]byte("ROWS")))
		return err
	}
	var out bytes.Buffer
	var slept []time.Duration
	err := spoolRange(context.Background(), copyOut, spool, 5, "COPY", &out, func(d time.Duration) { slept = append(slept, d) })
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "ROWS" || attempts != 2 || len(slept) != 1 {
		t.Errorf("output %q after %d attempts and %d waits", out.String(), attempts, len(slept))
	}
}

func TestSpoolRange_EveryAttemptFails(t *testing.T) {
	spool := testSpool(t)
	copyOut := func(_ context.Context, w io.Writer, _ string) error {
		_, _ = w.Write([]byte("partial"))
		return errors.New("connection reset by peer")
	}
	var out bytes.Buffer
	err := spoolRange(context.Background(), copyOut, spool, 2, "COPY", &out, func(time.Duration) {})
	if err == nil || out.Len() != 0 {
		t.Fatalf("err=%v, output=%d bytes", err, out.Len())
	}
	if size, _ := spool.Size(); size != 0 {
		t.Errorf("spool still holds %d bytes after the range was given up", size)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(spool.Path()); !os.IsNotExist(serr) {
		t.Errorf("spool file left behind: %v", serr)
	}
}

func TestSpoolRange_ShortResponse(t *testing.T) {
	spool := testSpool(t)
	copyOut := func(_ context.Context, w io.Writer, _ string) error {
		_, err := w.Write([]byte("PGCOPY"))
		return err
	}
	if err := spoolRange(context.Background(), copyOut, spool, 0, "COPY", io.Discard, time.Sleep); err == nil {
		t.Error("a response shorter than its own framing must be an error")
	}
}

// Bug 0010: only a lost connection is worth a second COPY; an error the
// server reported would be reported again.
func TestRetryableLoadError(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		connClosed bool
		want       bool
	}{
		{"connection lost", errors.New("unexpected EOF"), true, true},
		{"server reported an error", &pgconn.PgError{Code: "23505", Message: "duplicate key"}, false, false},
		{"server reported an error, then closed", &pgconn.PgError{Code: "57P01", Message: "terminating connection"}, true, false},
		{"client-side error on a live connection", errors.New("open zip entry: bad CRC"), false, false},
	}
	for _, c := range cases {
		if got := retryableLoadError(c.err, c.connClosed); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// Bug 0026: "a.b".c and a."b.c" are two tables, and only an archive with
// an escaped name needs the later format version.
func TestDottedSchema(t *testing.T) {
	x, y := &entity{Schema: "a.b", Name: "c", Kind: kindTable}, &entity{Schema: "a", Name: "b.c", Kind: kindTable}
	if x.key() == y.key() || x.plainName() != y.plainName() || (relRef{"a.b", "c"}).key() != x.key() {
		t.Errorf("keys %q and %q", x.key(), y.key())
	}
	view := &entity{Schema: "a.b", Name: "v", Kind: kindView}
	for _, c := range []struct {
		db   string
		es   []*entity
		want int
	}{
		{"shop", []*entity{y, view}, formatver.Current}, {"shop", []*entity{y, x}, formatver.EscapedNames},
		{"a/b", []*entity{y}, formatver.EscapedNames}, {"a.b", nil, formatver.Current},
	} {
		if got, _ := nativeVersion(c.db, c.es, false); got != c.want {
			t.Errorf("%s: version %d, want %d", c.db, got, c.want)
		}
	}
	// Patterns are matched against the plain name: both tables fit.
	f, err := tablefilter.New([]string{"a.b.c"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := applyTableFilter([]*entity{x, y, tbl("z")}, &config.Config{Tables: f}, false)
	if err != nil || len(kept) != 2 {
		t.Errorf("kept %d, %v", len(kept), err)
	}
}

// Bug 0017: generated columns are computed by the destination, so they
// are neither read into the archive nor named in the load.
func TestSelectList(t *testing.T) {
	plain := tbl("plain")
	if got := selectList(plain); got != "*" {
		t.Errorf("no generated column: got %q, want * (the query must not change)", got)
	}
	g := tbl("g")
	g.Columns = append(g.Columns,
		column{Name: "total", Type: "integer", Generated: "STORED"},
		column{Name: `we"ird`, Type: "text"},
		column{Name: "v", Type: "integer", Generated: "VIRTUAL"})
	if got, want := selectList(g), `"id", "ts", "we""ird"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCopyFromQuery(t *testing.T) {
	const target = `"public"."t"`
	plain := []destColumn{{Name: "id"}, {Name: "ts"}}
	if got, want := copyFromQuery(target, plain), `COPY "public"."t" FROM STDIN (FORMAT binary)`; got != want {
		t.Errorf("no generated column: got %q, want %q (the statement must not change)", got, want)
	}
	gen := []destColumn{{Name: "id"}, {Name: "total", Generated: true}, {Name: `we"ird`}}
	if got, want := copyFromQuery(target, gen), `COPY "public"."t" ("id", "we""ird") FROM STDIN (FORMAT binary)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Issue #22: a fetch that failed because the snapshot is gone is not
// tried again, since a retry could only read another moment.
func TestSpoolRange_SnapshotLostIsNotRetried(t *testing.T) {
	spool := testSpool(t)
	calls := 0
	copyOut := func(_ context.Context, _ io.Writer, _ string) error {
		calls++
		return fmt.Errorf("%w: %w", errSnapshotLost, errors.New("conn closed"))
	}
	err := spoolRange(context.Background(), copyOut, spool, 5, "COPY", io.Discard, func(time.Duration) { t.Error("must not wait to retry") })
	if err == nil || !errors.Is(err, errSnapshotLost) || calls != 1 {
		t.Fatalf("got %v after %d call(s); want one call and the snapshot error", err, calls)
	}
}
