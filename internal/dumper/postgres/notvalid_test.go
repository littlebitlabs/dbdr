package postgres

import (
	"reflect"
	"strings"
	"testing"
)

// Bug 0028: rows that break such a constraint could not be loaded.
func TestNotValidStatements(t *testing.T) {
	nv := []namedDef{{Name: "v_ok", Def: "CHECK ((v > 0)) NOT VALID"}}
	parent := &entity{Schema: "public", Name: "p", Kind: kindTable, NotValid: nv, Columns: []column{{Name: "v", Type: "integer"}}}
	child := &entity{Schema: "public", Name: "c", Kind: kindTable, NotValid: nv}
	got := notValidStatements([]*entity{parent, child})
	want := []string{
		`ALTER TABLE "public"."c" ADD CONSTRAINT "v_ok" CHECK ((v > 0)) NOT VALID`,
		`ALTER TABLE "public"."p" ADD CONSTRAINT "v_ok" CHECK ((v > 0)) NOT VALID`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	if s := createTableStatement(parent); strings.Contains(s, "v_ok") {
		t.Errorf("created with it: %s", s)
	}
	// PostgreSQL 18 alone has this one.
	child.NotValid = []namedDef{{Name: "n", Def: "NOT NULL v NOT VALID"}}
	if got := notValidStatements([]*entity{child}); !reflect.DeepEqual(got, []string{"-- dbdr:optional\n" + `ALTER TABLE "public"."c" ADD CONSTRAINT "n" NOT NULL v NOT VALID`}) {
		t.Errorf("%q", got)
	}
	d := domainDef{Schema: "public", Name: "d", BaseType: "integer", NotValid: nv}
	if s := domainStatement(d); strings.Contains(s, "v_ok") {
		t.Errorf("created with it: %s", s)
	}
	if got := domainNotValidStatements(d); !reflect.DeepEqual(got, []string{`ALTER DOMAIN "public"."d" ADD CONSTRAINT "v_ok" CHECK ((v > 0)) NOT VALID`}) {
		t.Errorf("%q", got)
	}
}
