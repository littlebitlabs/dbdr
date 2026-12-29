package schema

import (
	"reflect"
	"testing"
)

func TestCHRoundTripThroughPG(t *testing.T) {
	cases := []struct {
		ch     string
		wantPG string
	}{
		{"UInt64", "numeric(20,0)"},
		{"UInt16", "integer"},
		{"UInt8", "smallint"},
		{"Float64", "double precision"},
		{"String", "text"},
		{"DateTime", "timestamp"},
		{"Bool", "boolean"},
		{"Array(String)", "text[]"},
		{"Nullable(UInt32)", "bigint"},
		{"LowCardinality(String)", "text"},
		{"Decimal(18, 4)", "numeric(18,4)"},
	}
	for _, c := range cases {
		typ, _, ok := ParseCHType(c.ch)
		if !ok {
			t.Errorf("ParseCHType(%q): ok=false", c.ch)
			continue
		}
		if got := typ.RenderPG(); got != c.wantPG {
			t.Errorf("ParseCHType(%q).RenderPG() = %q, want %q", c.ch, got, c.wantPG)
		}
	}
}

func TestPGRoundTripThroughCH(t *testing.T) {
	cases := []struct {
		pg     string
		wantCH string
	}{
		{"smallint", "Int16"},
		{"integer", "Int32"},
		{"bigint", "Int64"},
		{"text", "String"},
		{"boolean", "Bool"},
		// Bug 0027: DateTime and Date hold 1970 to 2106 and 2149.
		{"timestamp with time zone", "DateTime64(6)"},
		{"timestamp(3) without time zone", "DateTime64(3)"},
		{"timestamp without time zone[]", "Array(DateTime64(6))"},
		{"date", "Date32"},
		// Bug 0028.
		{"numeric", "String"},
		{"numeric(5,-2)", "Decimal(7,0)"},
		{"integer[]", "Array(Int32)"},
		{"numeric(10,2)", "Decimal(10,2)"},
		{"character varying(100)", "String"},
	}
	for _, c := range cases {
		typ, ok := ParsePGType(c.pg)
		if !ok {
			t.Errorf("ParsePGType(%q): ok=false", c.pg)
			continue
		}
		if got := typ.RenderCH(); got != c.wantCH {
			t.Errorf("ParsePGType(%q).RenderCH() = %q, want %q", c.pg, got, c.wantCH)
		}
	}
}

func TestRenderDefault(t *testing.T) {
	if _, ok := RenderDefault(&Expr{Text: "murmurHash3_64(now())"}); ok {
		t.Error("expected an unrecognized expression to report ok=false")
	}
	text, ok := RenderDefault(&Expr{Text: "now()"})
	if !ok || text != "now()" {
		t.Errorf("RenderDefault(now()) = (%q, %v), want (\"now()\", true)", text, ok)
	}
}

func TestParseCHType_SaysWhatTheSourceHeld(t *testing.T) {
	for ch, want := range map[string]Type{
		"Date":                                  {Kind: KindDate, Width: 16},
		"Date32":                                {Kind: KindDate, Width: 32},
		"DateTime":                              {Kind: KindDateTime, Width: 32},
		"DateTime('Asia/Kolkata')":              {Kind: KindDateTime, Width: 32},
		"DateTime64(3)":                         {Kind: KindDateTime, Width: 64, Precision: 3},
		"DateTime64(9, 'UTC')":                  {Kind: KindDateTime, Width: 64, Precision: 9},
		"IPv4":                                  {Kind: KindINet, Width: 32},
		"IPv6":                                  {Kind: KindINet, Width: 128},
		"Array(Nullable(Int8))":                 {Kind: KindArray, Elem: &Type{Kind: KindInt, Width: 8, Nullable: true}},
		"Array(LowCardinality(Nullable(Date)))": {Kind: KindArray, Elem: &Type{Kind: KindDate, Width: 16, Nullable: true}},
	} {
		if got, _, ok := ParseCHType(ch); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", ch, got, ok)
		}
	}
	// They do not fit 64 bits, and are carried as text.
	for _, ch := range []string{"Int128", "UInt128", "Int256", "UInt256", "Array(UInt256)"} {
		if got, _, ok := ParseCHType(ch); ok {
			t.Errorf("%s: %+v", ch, got)
		}
	}
}

func TestRecover(t *testing.T) {
	date := func(w int) Type { return Type{Kind: KindDate, Width: w} }
	moment := func(w, p int) Type { return Type{Kind: KindDateTime, Width: w, Precision: p} }
	array := func(e Type) Type { return Type{Kind: KindArray, Elem: &e} }
	str := Type{Kind: KindString}
	number := func(k Kind, w int) Type { return Type{Kind: k, Width: w} }
	decimal := func(p, s int) Type { return Type{Kind: KindDecimal, Precision: p, Scale: s} }
	for _, c := range []struct {
		name                 string
		native, origin, want Type
		exact                bool
	}{
		{"an old marker says less than the column", date(32), date(0), date(32), true},
		{"the same in PostgreSQL", moment(64, 6), moment(0, 0), moment(64, 6), false},
		{"the column was made wider", moment(64, 9), moment(32, 0), moment(64, 9), true},
		{"PostgreSQL has one type for all", moment(64, 6), moment(32, 0), moment(32, 0), false},
		{"the column was made text", str, moment(64, 6), str, true},
		{"text that was a uuid", str, Type{Kind: KindUUID}, Type{Kind: KindUUID}, true},
		{"the column was made a numeric without limit", Type{Kind: KindDecimal}, Type{Kind: KindUint, Width: 64}, Type{Kind: KindDecimal}, false},
		{"the column was made a wider integer", number(KindInt, 64), number(KindInt, 32), number(KindInt, 64), true},
		{"the same in PostgreSQL, bigint", number(KindInt, 64), number(KindInt, 32), number(KindInt, 64), false},
		{"more digits after the point", decimal(20, 6), decimal(20, 2), decimal(20, 6), true},
		{"a wider one in an array", array(number(KindUint, 32)), array(number(KindUint, 8)), array(number(KindUint, 32)), true},
		{"numeric(20,0) for a UInt64", decimal(20, 0), number(KindUint, 64), number(KindUint, 64), false},
		{"bigint for a UInt32", number(KindInt, 64), number(KindUint, 32), number(KindUint, 32), false},
		{"smallint for a UInt8 in an array", array(number(KindInt, 16)), array(number(KindUint, 8)), array(number(KindUint, 8)), false},
		{"in an array", array(date(32)), array(date(16)), array(date(32)), true},
	} {
		standIn := StandInPG
		if c.exact {
			standIn = StandInCH
		}
		if got := Recover(c.native, c.origin, c.exact, standIn); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
