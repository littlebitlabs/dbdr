package postgres

import (
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/littlebitlabs/dbdr/internal/schema"
)

func arrayOf(t schema.Type) schema.Type { return schema.Type{Kind: schema.KindArray, Elem: &t} }

// Bug 0028: pgx takes no text for a bytea, and no []any for an array.
func TestPGColumnValues(t *testing.T) {
	str, integer := schema.Type{Kind: schema.KindString}, schema.Type{Kind: schema.KindInt, Width: 32}
	dims := func(n ...int32) []pgtype.ArrayDimension {
		out := []pgtype.ArrayDimension{}
		for _, l := range n {
			out = append(out, pgtype.ArrayDimension{Length: l, LowerBound: 1})
		}
		return out
	}
	array := func(d []pgtype.ArrayDimension, elems ...any) pgtype.Array[any] {
		if elems == nil {
			elems = []any{}
		}
		return pgtype.Array[any]{Elements: elems, Dims: d, Valid: true}
	}
	for _, c := range []struct {
		name    string
		typ     schema.Type
		v, want any
		emptied int
	}{
		{"bytea", schema.Type{Kind: schema.KindBytes}, "\x00\xff", []byte("\x00\xff"), 0},
		{"NULL", arrayOf(str), nil, nil, 0},
		{"array", arrayOf(str), []any{"a", nil}, array(dims(2), "a", nil), 0},
		{"empty array", arrayOf(str), []any{}, array(dims()), 0},
		{"bytea in an array", arrayOf(schema.Type{Kind: schema.KindBytes}), []any{"\xff"}, array(dims(1), []byte("\xff")), 0},
		{"unsigned in an array", arrayOf(schema.Type{Kind: schema.KindUint, Width: 64}), []any{uint64(1<<64 - 1)}, array(dims(1), "18446744073709551615"), 0},
		{"two dimensions", arrayOf(arrayOf(integer)), []any{[]any{int64(1), int64(2), int64(3)}, []any{int64(4), int64(5), int64(6)}},
			array(dims(2, 3), int64(1), int64(2), int64(3), int64(4), int64(5), int64(6)), 0},
		{"three dimensions", arrayOf(arrayOf(arrayOf(integer))), []any{[]any{[]any{int64(1)}, []any{int64(2)}}}, array(dims(1, 2, 1), int64(1), int64(2)), 0},
		{"empty arrays in an array", arrayOf(arrayOf(integer)), []any{[]any{}, []any{}}, array(dims()), 1},
	} {
		col := pgColumn{Column: schema.Column{Name: "c", Type: c.typ}}
		got, err := col.value(c.v, c.typ)
		if err != nil || !reflect.DeepEqual(got, c.want) || col.emptied != c.emptied {
			t.Errorf("%s: %#v, %v, emptied %d", c.name, got, err, col.emptied)
		}
	}

	typ := arrayOf(arrayOf(integer))
	for _, v := range []any{[]any{[]any{int64(1), int64(2)}, []any{int64(3)}}, []any{[]any{int64(1)}, []any{}}} {
		if _, err := (&pgColumn{}).value(v, typ); err != errRagged {
			t.Errorf("%v: %v", v, err)
		}
	}

	col := pgColumn{}
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if v, err := col.value([]any{at, at.Truncate(time.Microsecond)}, arrayOf(schema.Type{Kind: schema.KindDateTime, Width: 64, Precision: 9})); err != nil || col.cut != 1 {
		t.Errorf("%v, %v: %d cut", v, err, col.cut)
	}
	if v, err := col.value(pgtype.NegativeInfinity, schema.Type{Kind: schema.KindDate, Width: 32}); err != nil || v != pgInfinity(pgtype.NegativeInfinity) {
		t.Errorf("%v, %v", v, err)
	}
}

func TestPortableSelect(t *testing.T) {
	e := &entity{Schema: "public", Name: "t", Kind: kindTable, Columns: []column{
		{Name: "id", Type: "integer"}, {Name: "n", Type: "numeric"}, {Name: "n2", Type: "numeric(5,2)"},
		{Name: "j", Type: "jsonb[]"}, {Name: "m", Type: `"My mood"`}, {Name: "d", Type: "date[]"}}}
	want := `"id", "n"::text, "n2", "j"::text[], CASE WHEN "m" IS DISTINCT FROM NULL THEN pg_catalog.format('%s', "m") END, "d"`
	if got := portableSelect(e); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if columns, _ := factsOf(e); !reflect.DeepEqual(columns, []int{3, 5}) {
		t.Errorf("looks through columns %v", columns)
	}
}

func TestFactsMakeTheTypes(t *testing.T) {
	integer := schema.Type{Kind: schema.KindInt, Width: 32}
	table := schema.Table{Columns: []schema.Column{{Type: integer}, {Type: arrayOf(integer)}, {Type: arrayOf(integer)}, {Type: arrayOf(integer)}}}
	(&tableFacts{arrays: map[int]arrayFacts{1: {dims: 0}, 2: {dims: 1, nulls: true}, 3: {dims: 3}}}).apply(&table)
	withNull := integer
	withNull.Nullable = true
	for i, want := range []schema.Type{integer, arrayOf(integer), arrayOf(withNull), arrayOf(arrayOf(arrayOf(integer)))} {
		if got := table.Columns[i].Type; !reflect.DeepEqual(got, want) {
			t.Errorf("column %d: %+v, want %+v", i, got, want)
		}
	}
	got := nest([]any{1, 2, 3, 4}, []pgtype.ArrayDimension{{Length: 2}, {Length: 1}, {Length: 2}})
	if want := []any{[]any{[]any{1, 2}}, []any{[]any{3, 4}}}; !reflect.DeepEqual(got, want) {
		t.Errorf("nest: %v", got)
	}
}
