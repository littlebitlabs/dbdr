package postgres

import (
	"slices"
	"testing"
)

func TestRowsOfExtensionTables(t *testing.T) {
	e := &entity{Schema: "tiny", Name: "config", Kind: kindTable}
	if got, want := e.dataSource(), `ONLY "tiny"."config"`; got != want {
		t.Errorf("without a condition: %s, want %s", got, want)
	}
	plain := shape(e)
	e.membership = membership{Extension: "x", Registered: true, Condition: "WHERE NOT builtin"}
	if got, want := e.dataSource(), "(SELECT * FROM ONLY \"tiny\".\"config\" WHERE NOT builtin\n) AS \"config\""; got != want {
		t.Errorf("with a condition: %s, want %s", got, want)
	}
	with := shape(e)
	e.Condition = "WHERE true"
	if plain == with || with == shape(e) {
		t.Error("the condition is not part of the shape: an increment would not notice that it changed")
	}
}

func TestWithoutMembers(t *testing.T) {
	x := membership{Extension: "x"}
	reg := membership{Extension: "x", Registered: true}
	entities := func() []*entity {
		return []*entity{
			{Schema: "t", Name: "registered", Kind: kindTable, membership: reg},
			{Schema: "t", Name: "other", Kind: kindTable, membership: x},
			{Schema: "t", Name: "view", Kind: kindView, membership: x},
			{Schema: "t", Name: "seq", Kind: kindSequence, membership: reg},
			{Schema: "t", Name: "own", Kind: kindSequence, SeqOwnerSchema: "t", SeqOwnerTable: "other", SeqOwnerColumn: "added"},
			{Schema: "public", Name: "mine", Kind: kindTable},
		}
	}
	names := func(es []*entity) (out []string) {
		for _, e := range es {
			out = append(out, e.Name)
		}
		return out
	}
	schema := withoutMembers(entities(), false)
	if got := names(schema); !slices.Equal(got, []string{"own", "mine"}) {
		t.Errorf("schema: %v", got)
	}
	if !schema[0].standalone() {
		t.Error("a sequence is still owned by a column that is not written")
	}
	if got := names(withoutMembers(entities(), true)); !slices.Equal(got, []string{"registered", "own", "mine"}) {
		t.Errorf("data: %v", got)
	}
}

func TestMemberSequences(t *testing.T) {
	reg := membership{Extension: "x", Registered: true}
	stmts, left := memberSequenceStatements([]*entity{
		{Schema: "t", Name: "fresh", membership: reg, SeqStart: 1, SeqLastValue: 1, SeqNeverCalled: true},
		{Schema: "t", Name: "used", membership: reg, SeqLastValue: 41},
		{Schema: "t", Name: "hidden", membership: reg, SeqUnread: true},
		{Schema: "t", Name: "internal", membership: membership{Extension: "x"}, SeqLastValue: 3},
		{Schema: "t", Name: "idle", membership: membership{Extension: "x"}, SeqLastValue: 1, SeqNeverCalled: true},
	})
	want := []string{`SELECT pg_catalog.setval('"t"."fresh"', 1, false)`, `SELECT pg_catalog.setval('"t"."used"', 41, true)`}
	if !slices.Equal(stmts, want) {
		t.Errorf("setval: %v, want %v", stmts, want)
	}
	if !slices.Equal(left, []string{"t.internal of x"}) {
		t.Errorf("named: %v", left)
	}
}

func TestMemberPrivilegeStatements(t *testing.T) {
	table := ownedObject{Kind: "VIEW", Schema: "t", Name: "v", Owner: "o"}
	fn := ownedObject{Kind: "ROUTINE", Schema: "t", Name: "f", Args: "integer"}
	got := memberPrivilegeStatements([]memberPrivilege{
		{Object: table, Privilege: "SELECT", Before: true},
		{Object: table, Grantee: "r", Privilege: "UPDATE", Before: true, Now: true, BeforeOption: true},
		{Object: table, Grantee: "r", Privilege: "INSERT", Now: true},
		{Object: table, Grantee: "r", Privilege: "SELECT", Column: "a b", Now: true},
		{Object: table, Grantee: "r", Privilege: "DELETE", Now: true, NowOption: true},
		{Object: fn, Privilege: "EXECUTE", Before: true},
		{Object: ownedObject{Kind: "SCHEMA", Name: "t"}, Grantee: "r", Privilege: "USAGE", Now: true},
		{Object: ownedObject{Kind: "LANGUAGE", Name: "l"}, Privilege: "USAGE", Before: true},
	})
	want := []string{
		`REVOKE SELECT ON TABLE "t"."v" FROM PUBLIC`,
		`REVOKE GRANT OPTION FOR UPDATE ON TABLE "t"."v" FROM "r"`,
		`GRANT INSERT, SELECT ("a b") ON TABLE "t"."v" TO "r"`,
		`GRANT DELETE ON TABLE "t"."v" TO "r" WITH GRANT OPTION`,
		`REVOKE EXECUTE ON ROUTINE "t"."f"(integer) FROM PUBLIC`,
		`GRANT USAGE ON SCHEMA "t" TO "r"`,
		`REVOKE USAGE ON LANGUAGE "l" FROM PUBLIC`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestParseCreateExtension(t *testing.T) {
	for _, name := range []string{"citext", `odd "x" y`} {
		if got, ok := parseCreateExtension(extensionStatement(pgExtension{Name: name, Schema: `a"b`})); !ok || got != name {
			t.Errorf("%q: %q, %v", name, got, ok)
		}
	}
	if _, ok := parseCreateExtension("CREATE TABLE t ()"); ok {
		t.Error("CREATE TABLE is no extension")
	}
}
