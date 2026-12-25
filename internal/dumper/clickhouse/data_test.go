package clickhouse

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
)

func TestSplitTopLevelExpressions(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"empty", "", nil},
		{"explicit unsorted", "tuple()", nil},
		{"single column", "id", []string{"id"}},
		{"composite columns", "customer_id, created_at", []string{"customer_id", "created_at"}},
		{"function with internal comma must not split", "toStartOfMonth(created_at), id", []string{"toStartOfMonth(created_at)", "id"}},
		{"multi-arg function internal commas preserved", "dateDiff('day', a, b), id", []string{"dateDiff('day', a, b)", "id"}},
		{"nested parens", "if(a > 0, f(a, b), g(c, d)), id", []string{"if(a > 0, f(a, b), g(c, d))", "id"}},
		{"array literal commas preserved", "arrayElement([a, b, c], 1), id", []string{"arrayElement([a, b, c], 1)", "id"}},
		{"extra whitespace trimmed", "  id  ,  created_at  ", []string{"id", "created_at"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitTopLevelExpressions(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("splitTopLevelExpressions(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildChunkQuery_FirstChunkOnlyComparableKeys(t *testing.T) {
	e := &entity{Database: "shop", Name: "orders"}
	query, args := buildChunkQuery(e, []string{"id"}, nil, 1000)

	wantQuery := "SELECT *, (id) AS __dbdump_key0 FROM `shop`.`orders` WHERE ifNull((id) >= (id), 0) ORDER BY id LIMIT 1000"
	if query != wantQuery {
		t.Errorf("query = %q, want %q", query, wantQuery)
	}
	if args != nil {
		t.Errorf("expected no bind args for the first chunk, got %v", args)
	}
}

func TestBuildChunkQuery_SubsequentChunkHasWhere(t *testing.T) {
	e := &entity{Database: "shop", Name: "orders"}
	query, args := buildChunkQuery(e, []string{"id"}, []any{int64(42)}, 1000)

	wantQuery := "SELECT *, (id) AS __dbdump_key0 FROM `shop`.`orders` WHERE ifNull((id) >= (id), 0) AND (id) > ($1) ORDER BY id LIMIT 1000"
	if query != wantQuery {
		t.Errorf("query = %q, want %q", query, wantQuery)
	}
	if !reflect.DeepEqual(args, []any{int64(42)}) {
		t.Errorf("args = %v, want [42]", args)
	}
}

func TestBuildChunkQuery_CompositeKey(t *testing.T) {
	e := &entity{Database: "shop", Name: "events"}
	query, args := buildChunkQuery(e, []string{"toDate(created_at)", "id"}, []any{"2026-01-01", int64(7)}, 500)

	wantQuery := "SELECT *, (toDate(created_at)) AS __dbdump_key0, (id) AS __dbdump_key1 FROM `shop`.`events` " +
		"WHERE ifNull((toDate(created_at), id) >= (toDate(created_at), id), 0) AND (toDate(created_at), id) > ($1, $2) ORDER BY toDate(created_at), id LIMIT 500"
	if query != wantQuery {
		t.Errorf("query = %q, want %q", query, wantQuery)
	}
	if !reflect.DeepEqual(args, []any{"2026-01-01", int64(7)}) {
		t.Errorf("args = %v, want [2026-01-01, 7]", args)
	}
}

// Bug 0012: the rows the cursor cannot reach are exactly the complement
// of the condition every chunk carries.
func TestIncomparableKeysPredicateIsTheComplement(t *testing.T) {
	keys := []string{"toDate(created_at)", "id"}
	want := "NOT ifNull((toDate(created_at), id) >= (toDate(created_at), id), 0)"
	if got := incomparableKeysPredicate(keys); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := "NOT " + comparableKeysPredicate(keys); got != want {
		t.Errorf("complement mismatch: %q", got)
	}
}

func TestIsRetryableErr_ServerErrorNeverRetried(t *testing.T) {
	err := fmt.Errorf("fetch range: %w", &serverError{Status: 500, Message: "Unexpected EOF, connection reset, i/o timeout"})
	if isRetryableErr(err) {
		t.Error("an error the server reported must not be retried")
	}
}

func TestIsRetryableErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"net.Error timeout", &net.DNSError{IsTimeout: true}, true},
		{"wrapped i/o timeout message", fmt.Errorf("clickhouse [Decode]: read: read tcp [::1]:1->[::1]:2: i/o timeout"), true},
		{"connection reset message", errors.New("read: connection reset by peer"), true},
		{"plain data error", errors.New("code: 60, DB::Exception: Table does not exist"), false},
		{"scan type mismatch", errors.New("clickhouse: converting UInt64 to string is unsupported"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableErr(tc.err); got != tc.want {
				t.Errorf("isRetryableErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// Issue #38: a large table written as single-row INSERTs gets a warning
// that names the faster ways; a small one, or a batched one, does not.
func TestSingleRowInsertWarning(t *testing.T) {
	if got := singleRowInsertWarning("shop", "orders", singleRowInsertWarnRows-1, false); got != "" {
		t.Errorf("small table: got %q, want no warning", got)
	}
	if got := singleRowInsertWarning("shop", "orders", 5_000_000, true); got != "" {
		t.Errorf("batched dump: got %q, want no warning", got)
	}
	got := singleRowInsertWarning("shop", "orders", singleRowInsertWarnRows, false)
	for _, want := range []string{"shop.orders", "100000 rows", "--split-insert-size", "--format=native", "--format=portable"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q does not mention %q", got, want)
		}
	}
}
