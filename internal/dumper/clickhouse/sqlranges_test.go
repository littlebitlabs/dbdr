package clickhouse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
)

// tableConn is a server with one table: the key of every row, in order.
type tableConn struct {
	driver.Conn
	keys    []int64
	mixedUp bool     // the server says that boundaries do not ascend
	short   int      // so many of the next results end early, without an error
	queries []string // the SELECTs of rows
}

func (c *tableConn) matching(query string) []int64 {
	var lo, hi int64 = -1 << 62, 1 << 62
	if i := strings.Index(query, "(k) > "); i >= 0 {
		fmt.Sscan(query[i+len("(k) > "):], &lo)
	}
	if i := strings.Index(query, "(k) <= "); i >= 0 {
		fmt.Sscan(query[i+len("(k) <= "):], &hi)
	}
	var out []int64
	for _, k := range c.keys {
		if k > lo && k <= hi && !strings.Contains(query, "NOT ifNull") {
			out = append(out, k)
		}
	}
	return out
}

func (c *tableConn) QueryRow(_ context.Context, query string, _ ...any) driver.Row {
	if strings.HasPrefix(query, "SELECT ifNull(") {
		return countRow{n: map[bool]uint64{false: 1}[c.mixedUp]}
	}
	return countRow{n: uint64(len(c.matching(query)))}
}

type countRow struct {
	driver.Row
	n uint64
}

func (r countRow) Scan(dest ...any) error {
	reflect.ValueOf(dest[0]).Elem().SetUint(r.n)
	return nil
}

func (c *tableConn) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	if strings.Contains(query, "quantiles") {
		n := strings.Count(query, ",") + 1
		q := make([]int64, n)
		for i := range q {
			q[i] = c.keys[(i+1)*len(c.keys)/(n+1)]
		}
		return &fakeRows{name: "Array(Int64)", vals: []any{q}}, nil
	}
	c.queries = append(c.queries, query)
	keys := c.matching(query)
	if c.short > 0 && len(keys) > 1 {
		c.short--
		keys = keys[:len(keys)/2]
	}
	rows := &fakeRows{name: "String"}
	for _, k := range keys {
		rows.vals = append(rows.vals, fmt.Sprintf("(%d)", k))
	}
	return rows, nil
}

type fakeRows struct {
	driver.Rows
	name string
	vals []any
	next int
}

type fakeColumn struct {
	driver.ColumnType
	name string
	t    reflect.Type
}

func (c fakeColumn) ScanType() reflect.Type   { return c.t }
func (c fakeColumn) DatabaseTypeName() string { return c.name }

func (r *fakeRows) ColumnTypes() []driver.ColumnType {
	t := reflect.TypeFor[int64]()
	if len(r.vals) > 0 {
		t = reflect.TypeOf(r.vals[0])
	}
	return []driver.ColumnType{fakeColumn{name: r.name, t: t}}
}
func (r *fakeRows) Columns() []string { return []string{"k"} }
func (r *fakeRows) Next() bool        { r.next++; return r.next <= len(r.vals) }
func (r *fakeRows) Scan(dest ...any) error {
	reflect.ValueOf(dest[0]).Elem().Set(reflect.ValueOf(r.vals[r.next-1]))
	return nil
}
func (r *fakeRows) Err() error   { return nil }
func (r *fakeRows) Close() error { return nil }

func dumpKeys(t *testing.T, c *tableConn, cfg *config.Config) (string, error) {
	t.Helper()
	spool, err := compress.OpenSpool(filepath.Join(t.TempDir(), "d.sql"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	var out bytes.Buffer
	e := &entity{Database: "d", Name: "t", SortingKey: "k", sqlRows: &sqlRows{columns: []string{"k"}}}
	err = writeData(context.Background(), &Dumper{conn: c}, &out, e, cfg, spool)
	return out.String(), err
}

// A sorting key is not unique, and a chunk may end between two rows that
// share it (bug 0030).
func TestSQLDataWithDuplicateKeys(t *testing.T) {
	keys := map[string][]int64{"one key": make([]int64, 250), "one row": {7}, "none": nil}
	for i := range int64(250) {
		keys["30 rows a key"] = append(keys["30 rows a key"], i/30)
		keys["unique"] = append(keys["unique"], i)
	}
	for name, k := range keys {
		c := &tableConn{keys: k}
		out, err := dumpKeys(t, c, &config.Config{FetchBatchSize: 20, DataCompact: true})
		if err != nil {
			t.Fatal(name, err)
		}
		var want strings.Builder
		for _, k := range k {
			fmt.Fprintf(&want, "INSERT INTO `d`.`t` (`k`) VALUES (%d);\n", k)
		}
		if strings.TrimSpace(out) != strings.TrimSpace(want.String()) {
			t.Errorf("%s: %d rows of %d, or in another order", name, strings.Count(out, "INSERT"), len(k))
		}
		if name == "unique" && len(c.queries) < 5 {
			t.Errorf("read in %d queries", len(c.queries))
		}
	}
}

// Boundaries that do not ascend would make ranges that overlap: the table
// is read whole (bug 0030).
func TestSQLDataWithBoundariesOutOfOrder(t *testing.T) {
	c := &tableConn{mixedUp: true}
	for i := range int64(250) {
		c.keys = append(c.keys, i)
	}
	out, err := dumpKeys(t, c, &config.Config{FetchBatchSize: 20, DataCompact: true})
	if err != nil || strings.Count(out, "INSERT") != 250 || len(c.queries) != 1 {
		t.Errorf("%d rows in %d queries, %v", strings.Count(out, "INSERT"), len(c.queries), err)
	}
	if got, want := ascending([]string{"1", "2", "3"}), "ifNull(1 = 1 AND 1 < 2 AND 2 < 3, 0)"; got != want {
		t.Errorf("got %s", got)
	}
}

// A dropped connection can end a result early without an error.
func TestSQLDataShortRead(t *testing.T) {
	c := &tableConn{keys: []int64{1, 1, 2, 3}, short: 1}
	d := &Dumper{conn: c}
	if err := checkAllRead(context.Background(), d, &entity{}, "", 4, 2); !errors.Is(err, errShortRead) || !isRetryableErr(err) {
		t.Errorf("got %v", err)
	}
	// Rows that are gone by now were deleted, or merged away.
	if err := checkAllRead(context.Background(), d, &entity{}, "", 9, 4); err != nil {
		t.Errorf("got %v", err)
	}
	if out, err := dumpKeys(t, c, &config.Config{}); !errors.Is(err, errShortRead) || out != "" {
		t.Errorf("got %v and %q", err, out)
	}
}
