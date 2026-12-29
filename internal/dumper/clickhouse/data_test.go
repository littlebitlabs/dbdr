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
