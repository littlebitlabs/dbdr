package clickhouse

import (
	"testing"
	"time"
)

// Bug 0001: range boundaries for a Date key must not carry a time part.

func TestQuantileElemType(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Array(Date)", "Date"},
		{"Array(Date32)", "Date32"},
		{"Array(Nullable(Date))", "Date"},
		{"Array(LowCardinality(Date32))", "Date32"},
		{"Array(LowCardinality(Nullable(Date)))", "Date"},
		{"Array(DateTime)", "DateTime"},
		{"Array(DateTime64(3))", "DateTime64(3)"},
		{"Array(UInt32)", "UInt32"},
		{"Array(Float64)", "Float64"},
		{"UInt32", "UInt32"}, // not an array: returned unwrapped as-is
	}
	for _, c := range cases {
		if got := quantileElemType(c.in); got != c.want {
			t.Errorf("quantileElemType(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatRangeBoundary(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 5, 5, 0, 0, 0, 0, time.UTC)
	ts := time.Date(2026, 5, 5, 13, 4, 5, 0, time.UTC)
	cases := []struct {
		name   string
		v      any
		chType string
		want   string
	}{
		{"date", day, "Date", "toDate('2026-05-05')"},
		{"date32", day, "Date32", "toDate32('2026-05-05')"},
		{"datetime keeps time", ts, "DateTime", "toDateTime('2026-05-05 13:04:05', 'UTC')"},
		{"datetime at midnight keeps time", day, "DateTime", "toDateTime('2026-05-05 00:00:00', 'UTC')"},
		// 02:30 on this night was there twice.
		{"first 02:30 in Berlin", time.Unix(1792888200, 0).In(berlin), "DateTime('Europe/Berlin')", "toDateTime('2026-10-25 00:30:00', 'UTC')"},
		{"second 02:30 in Berlin", time.Unix(1792891800, 5e6).In(berlin), "DateTime64(3, 'Europe/Berlin')", "toDateTime64('2026-10-25 01:30:00.005000000', 9, 'UTC')"},
		{"uint32 unchanged", uint32(42), "UInt32", "42"},
		{"float unchanged", float64(1.5), "Float64", formatValue(float64(1.5))},
	}
	for _, c := range cases {
		if got := formatRangeBoundary(c.v, c.chType); got != c.want {
			t.Errorf("%s: formatRangeBoundary(%v, %q) = %s, want %s", c.name, c.v, c.chType, got, c.want)
		}
	}
}
