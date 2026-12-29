package portable

import (
	"bytes"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// Bugs 0027 and 0028: what format version 1 has no room for.

// store writes v in a format version and reads it back.
func store(t *testing.T, version int, typ schema.Type, v any) (any, schema.Type, error) {
	t.Helper()
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.SetVersion(version)
	cols := []schema.Column{{Name: "c", Type: typ}}
	if err := w.WriteTable("t", cols); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow(cols, []any{v}); err != nil {
		return nil, typ, err
	}
	if err := w.EndTable(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&buf)
	_, got, _, err := r.NextTable()
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := r.NextRow(got)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.NextRow(got); ok || err != nil {
		t.Fatalf("more than was written: %v", err)
	}
	return row[0], got[0].Type, nil
}

func TestMoments(t *testing.T) {
	date, moment := schema.Type{Kind: schema.KindDate, Width: 32}, schema.Type{Kind: schema.KindDateTime, Width: 64, Precision: 9}
	for _, c := range []struct {
		typ    schema.Type
		v      any
		needs6 bool
	}{
		{date, time.Date(1960, 5, 6, 0, 0, 0, 0, time.UTC), false},
		{date, time.Date(1677, 9, 22, 0, 0, 0, 0, time.UTC), false},
		{date, time.Date(2262, 4, 11, 0, 0, 0, 0, time.UTC), false},
		{date, time.Date(1677, 9, 21, 0, 0, 0, 0, time.UTC), true},
		{date, time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), true},
		{date, time.Date(-4712, 1, 1, 0, 0, 0, 0, time.UTC), true},
		{moment, time.Date(1960, 5, 6, 1, 2, 3, 4, time.UTC), false},
		{moment, time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC), true},
		{moment, time.Date(294276, 12, 31, 23, 59, 59, 999999000, time.UTC), true},
		{moment, pgtype.Infinity, true},
		{date, pgtype.NegativeInfinity, true},
	} {
		same := func(got any) bool {
			if want, ok := c.v.(time.Time); ok {
				g, ok := got.(time.Time)
				return ok && g.Equal(want)
			}
			return got == c.v
		}
		got, _, err := store(t, formatver.WideValues, c.typ, c.v)
		if err != nil || !same(got) {
			t.Errorf("version 6: %v became %v, %v", c.v, got, err)
		}
		// It wrapped around: 9999-12-31 was read as 1816-03-29.
		got, _, err = store(t, formatver.Current, c.typ, c.v)
		if c.needs6 != (err != nil) || err == nil && !same(got) {
			t.Errorf("version 1: %v became %v, %v", c.v, got, err)
		}
	}
}

func TestArraysWithNull(t *testing.T) {
	inner := schema.Type{Kind: schema.KindArray, Elem: &schema.Type{Kind: schema.KindInt, Width: 32, Nullable: true}}
	typ := schema.Type{Kind: schema.KindArray, Elem: &inner}
	v := []any{[]any{int64(1), nil}, []any{}, []any{nil, int64(4)}}
	got, gotType, err := store(t, formatver.WideValues, typ, v)
	if err != nil || !reflect.DeepEqual(got, v) || !reflect.DeepEqual(gotType, typ) {
		t.Errorf("%v of %+v, %v", got, gotType, err)
	}
	if _, _, err := store(t, formatver.Current, typ, v); err == nil || !strings.Contains(err.Error(), "NULL inside an array") {
		t.Errorf("version 1: %v", err)
	}
	// As ClickHouse's driver has them.
	one := int32(1)
	got, _, err = store(t, formatver.WideValues, inner, []*int32{&one, nil})
	if err != nil || !reflect.DeepEqual(got, []any{int64(1), nil}) {
		t.Errorf("%v, %v", got, err)
	}
}

func TestMappedAddressKeepsItsForm(t *testing.T) {
	ip := net.ParseIP("::ffff:1.2.3.4")
	for width, want := range map[int]string{128: "::ffff:1.2.3.4", 32: "1.2.3.4"} {
		if got, _, err := store(t, formatver.Current, schema.Type{Kind: schema.KindINet, Width: width}, ip); got != want || err != nil {
			t.Errorf("%d bits: %v, %v", width, got, err)
		}
	}
}

// Older versions wrote a date that is far away 2^64 nanoseconds off, or a
// multiple of that, which can be undone.
func TestUnwrapDate(t *testing.T) {
	for _, want := range []time.Time{
		time.Date(1960, 5, 6, 0, 0, 0, 0, time.UTC),
		time.Date(1677, 9, 21, 0, 0, 0, 0, time.UTC),
		time.Date(2262, 4, 12, 0, 0, 0, 0, time.UTC),
		time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(-4712, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
		time.Date(5874897, 12, 31, 0, 0, 0, 0, time.UTC),
	} {
		if got := unwrapDate(unixNanoToTime(want.UnixNano())); !got.Equal(want) {
			t.Errorf("%v became %v", want, got)
		}
	}
	// Before bug 0005 was fixed a date was midnight in the server's zone.
	if d := time.Date(2026, 1, 1, 18, 30, 0, 0, time.UTC); !unwrapDate(d).Equal(d) {
		t.Errorf("%v became %v", d, unwrapDate(d))
	}
}
