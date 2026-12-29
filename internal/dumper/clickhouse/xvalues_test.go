package clickhouse

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/littlebitlabs/dbdr/internal/schema"
)

func chType(t *testing.T, s string) schema.Type {
	t.Helper()
	typ, _, ok := schema.ParseCHType(s)
	if !ok {
		t.Fatalf("no type %s", s)
	}
	return typ
}

func utc(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05.999999999", s)
	if err != nil {
		panic(err)
	}
	return t
}

// Bug 0028: the slice was made of the first element's type, which an
// empty array does not have, and a NULL one is not.
func TestColumnLoad_Arrays(t *testing.T) {
	one, text := int32(1), "a"
	for _, c := range []struct {
		from, to string
		v, want  any
	}{
		{"Array(Int32)", "Array(Int32)", []any{int64(1)}, []int32{1}},
		{"Array(Int32)", "Array(Int32)", []any{}, []int32{}},
		{"Array(Int32)", "Array(Int32)", nil, []int32{}},
		{"Array(Nullable(Int32))", "Array(Nullable(Int32))", []any{int64(1), nil}, []*int32{&one, nil}},
		{"Array(String)", "Array(LowCardinality(Nullable(String)))", []any{"a"}, []*string{&text}},
		{"Array(Array(UInt8))", "Array(Array(UInt8))", []any{[]any{}, []any{uint64(7)}}, [][]uint8{{}, {7}}},
		{"Array(Array(Int32))", "Array(Array(Int32))", []any{}, [][]int32{}},
		{"Array(Float32)", "Array(Float32)", []any{1.5}, []float32{1.5}},
		{"Array(Bool)", "Array(Bool)", []any{true}, []bool{true}},
		{"Array(Decimal(5,2))", "Array(Decimal(5,2))", []any{"1.50"}, []decimal.Decimal{decimal.RequireFromString("1.50")}},
		{"Array(Decimal(5,2))", "Array(String)", []any{"1.50"}, []string{"1.50"}},
		{"Array(Date32)", "Array(Date32)", []any{utc("1960-05-06 00:00:00")}, []time.Time{utc("1960-05-06 00:00:00")}},
		{"Array(Date32)", "Array(String)", []any{utc("1960-05-06 00:00:00")}, []string{"1960-05-06"}},
	} {
		l := newColumnLoad(schema.Column{Name: "c", Type: chType(t, c.from)}, "`d`.`t`", c.to, knownSpans[0], false)
		got, err := l.row(c.v)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s into %s: %#v, %v", c.from, c.to, got, err)
		}
		if (c.v == nil) != (l.emptied == 1) {
			t.Errorf("%s: %d emptied", c.from, l.emptied)
		}
	}

	for _, c := range []struct {
		from, to, want string
		v              any
	}{
		{"Array(Nullable(Int32))", "Array(Int32)", "Create it as Array(Nullable(Int32))", []any{nil}},
		{"Array(Array(Int32))", "Array(Int32)", "Create it as Array(Array(Int32))", []any{[]any{int64(1)}}},
	} {
		l := newColumnLoad(schema.Column{Name: "c", Type: chType(t, c.from)}, "`d`.`t`", c.to, knownSpans[0], false)
		if _, err := l.row(c.v); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s into %s: %v", c.from, c.to, err)
		}
	}
}

// Bug 0027: the driver cuts or wraps what a column does not hold, and
// says nothing.
func TestColumnLoad_Moments(t *testing.T) {
	pg, pgDate := schema.Type{Kind: schema.KindDateTime, Width: 64, Precision: 6}, schema.Type{Kind: schema.KindDate, Width: 32}
	oldTime := schema.Type{Kind: schema.KindDateTime}
	oldSpan := knownSpans[1] // 1900 to 2299
	for _, c := range []struct {
		name string
		from schema.Type
		to   string
		v    any
		want any // the value, or a string in the error
		cut  int
	}{
		{"fits", pg, "DateTime64(6, 'UTC')", utc("1960-01-02 03:04:05.678901"), nil, 0},
		{"whole seconds", pg, "DateTime", utc("2026-01-02 03:04:05"), nil, 0},
		{"a fraction, into a column that is there", pg, "DateTime", utc("2026-01-02 03:04:05.5"), nil, 1},
		{"a shorter fraction", pg, "DateTime64(3)", utc("2026-01-02 03:04:05.6789"), nil, 1},
		{"before 1970", pg, "DateTime", utc("1960-01-01 00:00:00"), "MODIFY COLUMN `c` DateTime64(6)", 0},
		{"after 2106", pg, "Nullable(DateTime)", utc("2200-01-01 00:00:00"), "MODIFY COLUMN `c` Nullable(DateTime64(6))", 0},
		{"by an old dbdr, from any source", oldTime, "DateTime", utc("2026-01-02 03:04:05.5"), "MODIFY COLUMN `c` DateTime64(9)", 0},
		{"past what the driver sends", pg, "DateTime64(6)", utc("2290-01-01 00:00:00"), "MODIFY COLUMN `c` String", 0},
		{"far away", pg, "DateTime64(6)", utc("9999-12-31 23:59:59.999999"), "MODIFY COLUMN `c` String", 0},
		{"infinity", pg, "DateTime64(6)", pgtype.Infinity, "holds infinity", 0},
		{"far away, as text", pg, "String", utc("9999-12-31 23:59:59.999999"), "9999-12-31 23:59:59.999999", 0},
		{"infinity, as text", pg, "String", pgtype.NegativeInfinity, "-infinity", 0},
		{"a date", pgDate, "Date32", utc("1960-05-06 00:00:00"), nil, 0},
		{"the zero time, before this server's Date32", pgDate, "Date32", time.Time{}, "MODIFY COLUMN `c` String", 0},
		{"a date for Date32 only", pgDate, "Date", utc("1960-05-06 00:00:00"), "MODIFY COLUMN `c` Date32", 0},
		{"a date past this server's Date32", pgDate, "Date32", utc("9999-12-31 00:00:00"), "MODIFY COLUMN `c` String", 0},
		{"a date before Christ", pgDate, "String", time.Date(-43, 3, 15, 0, 0, 0, 0, time.UTC), "0044-03-15 BC", 0},
		{"a date by a very old dbdr, not at midnight", pgDate, "Date32", utc("2026-01-01 18:30:00"), nil, 0},
		{"a time into a date", pg, "Date32", utc("2026-01-02 03:04:05"), "cannot be loaded as Date32", 0},
	} {
		l := newColumnLoad(schema.Column{Name: "c", Type: c.from}, "`d`.`t`", c.to, oldSpan, false)
		got, err := l.row(c.v)
		want, isText := c.want.(string)
		switch {
		case c.want == nil:
			if err != nil || got != c.v || l.cut != c.cut {
				t.Errorf("%s: %v, %v, cut %d", c.name, got, err, l.cut)
			}
		case isText && c.to == "String":
			if err != nil || got != want {
				t.Errorf("%s: %v, %v", c.name, got, err)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, %v", c.name, got, err)
			}
		}
	}
}

// The driver stores 1970-01-01 for the zero time.
func TestColumnLoad_ZeroTime(t *testing.T) {
	l := newColumnLoad(schema.Column{Name: "c", Type: chType(t, "Date32")}, "`d`.`t`", "Date32", knownSpans[0], false)
	if v, err := l.row(time.Time{}); err != nil || v.(time.Time).IsZero() || v.(time.Time).Format(time.DateOnly) != "0001-01-01" {
		t.Errorf("%v, %v", v, err)
	}
}

func TestColumnType(t *testing.T) {
	old, oldDate := schema.Type{Kind: schema.KindDateTime}, schema.Type{Kind: schema.KindDate}
	for _, c := range []struct {
		t      schema.Type
		fromPG bool
		want   string
	}{
		{old, true, "DateTime64(6, 'UTC')"},
		{old, false, "DateTime"},
		{oldDate, true, "Date32"},
		{oldDate, false, "Date"},
		{schema.Type{Kind: schema.KindDateTime, Width: 64, Precision: 3}, true, "DateTime64(3, 'UTC')"},
		{schema.Type{Kind: schema.KindDateTime, Width: 64, Precision: 3}, false, "DateTime64(3)"},
		{schema.Type{Kind: schema.KindDateTime, Width: 32}, true, "DateTime"},
		{schema.Type{Kind: schema.KindArray, Elem: &old}, true, "Array(DateTime64(6, 'UTC'))"},
	} {
		if got := columnType(c.t, c.fromPG); got != c.want {
			t.Errorf("%+v: %s, want %s", c.t, got, c.want)
		}
	}
}

func TestPortableSelectAndTicks(t *testing.T) {
	cols := []chColumn{{Name: "id", Type: "UInt32"}, {Name: "a", Type: "Nullable(DateTime64(3))"}, {Name: "b", Type: "DateTime64(8, 'UTC')"},
		{Name: "c", Type: "DateTime64(9)"}, {Name: "d", Type: "Array(Array(DateTime64(6)))"}, {Name: "e", Type: "Map(String, Int32)"}}
	want := "`id`, toUnixTimestamp64Micro(`a`), toDecimal128(`b`, 8), `c`, arrayMap(x -> arrayMap(x -> toUnixTimestamp64Micro(x), x), `d`), toString(`e`)"
	if got := portableSelect(cols); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	micros := int64(253402300799999999)
	far := utc("9999-12-31 23:59:59.999999")
	for _, c := range []struct{ v, want any }{
		{micros, far},
		{&micros, far},
		{(*int64)(nil), nil},
		{decimal.RequireFromString("253402300799.9999999"), utc("9999-12-31 23:59:59.9999999")},
		{decimal.RequireFromString("-0.1"), utc("1969-12-31 23:59:59.9")},
		{[][]*int64{{&micros, nil}, {}}, []any{[]any{far, nil}, []any{}}},
	} {
		if got := fromTicks(c.v); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v, want %v", c.v, got, c.want)
		}
	}
}

func TestPortableColumns(t *testing.T) {
	e := &entity{Database: "d", Name: "t"}
	got := portableColumns([]*entity{e}, map[string][]chColumn{"t": {
		{Name: "a"}, {Name: "m", Kind: "MATERIALIZED", DefaultExpr: "rand()"}, {Name: "al", Kind: "ALIAS"}, {Name: "ep", Kind: "EPHEMERAL"},
		{Name: "d", Kind: "DEFAULT", DefaultExpr: "1"}}})["t"]
	want := []chColumn{{Name: "a"}, {Name: "m", Kind: "MATERIALIZED"}, {Name: "d", Kind: "DEFAULT", DefaultExpr: "1"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
}
