package clickhouse

import (
	"errors"
	"reflect"
	"testing"
)

func TestBuildRangePredicates_NoBoundaries(t *testing.T) {
	got := buildRangePredicates("id", nil)
	want := []string{""}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBuildRangePredicates_SingleColumnKey(t *testing.T) {
	boundaries := []string{"100", "200"}
	got := buildRangePredicates("id", boundaries)
	want := []string{
		"(id) <= 100",
		"(id) > 100 AND (id) <= 200",
		"(id) > 200",
		"NOT ifNull((id) = (id), 0)", // bug 0012: NULL and NaN keys match no range
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBuildRangePredicates_RangeCount(t *testing.T) {
	boundaries := []string{"1", "2", "3"}
	got := buildRangePredicates("id", boundaries)
	if len(got) != len(boundaries)+2 {
		t.Errorf("expected %d predicates for %d boundaries, got %d", len(boundaries)+2, len(boundaries), len(got))
	}
}

func TestIsUnsupportedQuantileType(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"illegal type code", errors.New("code: 43, DB::Exception: Illegal type String of argument for aggregate function quantiles. (ILLEGAL_TYPE_OF_ARGUMENT)"), true},
		{"illegal type message", errors.New("DB::Exception: Illegal type of argument"), true},
		{"unrelated error", errors.New("connection reset by peer"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnsupportedQuantileType(tc.err); got != tc.want {
				t.Errorf("isUnsupportedQuantileType(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
