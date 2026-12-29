package main

import (
	"reflect"
	"testing"
)

func texts(f *sqlFile) []string {
	var out []string
	for _, s := range f.Stmts {
		out = append(out, s.Text)
	}
	return out
}

func TestSplitSQLPostgres(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"plain", "CREATE TABLE a (x int);\nCREATE TABLE b (y int);\n", []string{"CREATE TABLE a (x int)", "CREATE TABLE b (y int)"}},
		{"no final semicolon", "SELECT 1;\nSELECT 2", []string{"SELECT 1", "SELECT 2"}},
		{"two on a line", "SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"string with semicolon", "INSERT INTO t VALUES ('a;\nb');\nSELECT 1;", []string{"INSERT INTO t VALUES ('a;\nb')", "SELECT 1"}},
		{"doubled quote", "SELECT 'it''s;';\nSELECT 2;", []string{"SELECT 'it''s;'", "SELECT 2"}},
		{"backslash is not an escape in a plain string", `SELECT 'a\';` + "\nSELECT 2;", []string{`SELECT 'a\'`, "SELECT 2"}},
		{"backslash is an escape in an E string", `SELECT E'a\';b';` + "\nSELECT 2;", []string{`SELECT E'a\';b'`, "SELECT 2"}},
		{"quoted identifier", `CREATE TABLE "a;b" (x int);` + "\nSELECT 1;", []string{`CREATE TABLE "a;b" (x int)`, "SELECT 1"}},
		{"dollar body", "CREATE FUNCTION f() RETURNS int LANGUAGE plpgsql AS $$\nBEGIN\n  RETURN 1;\nEND;\n$$;\nSELECT 1;",
			[]string{"CREATE FUNCTION f() RETURNS int LANGUAGE plpgsql AS $$\nBEGIN\n  RETURN 1;\nEND;\n$$", "SELECT 1"}},
		{"tagged dollar body holding another", "CREATE FUNCTION f() RETURNS text AS $fn$ SELECT $$a;b$$; $fn$ LANGUAGE sql;\nSELECT 1;",
			[]string{"CREATE FUNCTION f() RETURNS text AS $fn$ SELECT $$a;b$$; $fn$ LANGUAGE sql", "SELECT 1"}},
		{"a parameter is not a dollar quote", "PREPARE p AS SELECT $1; SELECT 2;", []string{"PREPARE p AS SELECT $1", "SELECT 2"}},
		{"identifier with a dollar sign", "SELECT a$b$c; SELECT 2;", []string{"SELECT a$b$c", "SELECT 2"}},
		{"begin atomic", "CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql\nBEGIN ATOMIC\n SELECT CASE WHEN a > 0 THEN 1 ELSE 2 END;\n SELECT a;\nEND;\nSELECT 1;",
			[]string{"CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql\nBEGIN ATOMIC\n SELECT CASE WHEN a > 0 THEN 1 ELSE 2 END;\n SELECT a;\nEND", "SELECT 1"}},
		{"line comments are dropped", "-- a; b\nSELECT 1; -- c;\nSELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"a comment marker inside a string stays", "SELECT '--x;';\nSELECT 2;", []string{"SELECT '--x;'", "SELECT 2"}},
		{"block comment", "SELECT /* a; /* b; */ c; */ 1;\nSELECT 2;", []string{"SELECT /* a; /* b; */ c; */ 1", "SELECT 2"}},
		{"empty statements", ";;\n ;SELECT 1;;", []string{"SELECT 1"}},
	}
	for _, c := range cases {
		got := texts(splitSQL(c.src, postgresDialect))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestSplitSQLClickHouse(t *testing.T) {
	src := "CREATE TABLE `a;b` (x String COMMENT 'it\\'s; here') ENGINE = Memory;\nSELECT 1;\n"
	want := []string{"CREATE TABLE `a;b` (x String COMMENT 'it\\'s; here') ENGINE = Memory", "SELECT 1"}
	if got := texts(splitSQL(src, clickhouseDialect)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestSplitSQLSectionsAndRoles(t *testing.T) {
	src := `-- dbdr: Postgres dump
-- dbdr:role owners "app owner"
-- dbdr:role grants "reader"
-- dbdr:role post-data "tenant"
CREATE DATABASE "d";
-- dbdr:section pre-data
CREATE TABLE t (x int);
-- dbdr:section post-data
CREATE INDEX i ON t (x);
-- dbdr:section owners
ALTER TABLE t OWNER TO "app owner";
-- dbdr:section grants
GRANT SELECT ON TABLE t TO "reader";
`
	f := splitSQL(src, postgresDialect)
	var got []string
	for _, s := range f.Stmts {
		got = append(got, s.Section)
	}
	if want := []string{"", "pre-data", "post-data", "owners", "grants"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sections: got %q want %q", got, want)
	}
	wantRoles := map[string][]string{"owners": {"app owner"}, "grants": {"reader"}, "post-data": {"tenant"}}
	if !reflect.DeepEqual(f.Roles, wantRoles) {
		t.Errorf("roles: got %v want %v", f.Roles, wantRoles)
	}
	if !f.hasSections() {
		t.Errorf("hasSections: want true")
	}
	if splitSQL("SELECT 1;", postgresDialect).hasSections() {
		t.Errorf("a file with no marker has no sections")
	}
}

func TestSchemaFileSelect(t *testing.T) {
	f := &sqlFile{Stmts: []schemaStmt{
		{Text: "CREATE DATABASE d", Section: ""}, {Text: "CREATE TABLE t ()", Section: "pre-data"}, {Text: "CREATE INDEX i", Section: "post-data"},
		{Text: "ALTER TABLE t OWNER TO o", Section: "owners"}, {Text: "GRANT x", Section: "grants"},
	}}
	cases := []struct {
		name                  string
		section               string
		noOwner, noPrivs      bool
		wantBefore, wantAfter []string
	}{
		{"everything", "", false, false, []string{"CREATE DATABASE d", "CREATE TABLE t ()"}, []string{"CREATE INDEX i", "ALTER TABLE t OWNER TO o", "GRANT x"}},
		{"no owner", "", true, false, []string{"CREATE DATABASE d", "CREATE TABLE t ()"}, []string{"CREATE INDEX i", "GRANT x"}},
		{"no privileges", "", false, true, []string{"CREATE DATABASE d", "CREATE TABLE t ()"}, []string{"CREATE INDEX i", "ALTER TABLE t OWNER TO o"}},
		{"pre-data only", "pre-data", false, false, []string{"CREATE DATABASE d", "CREATE TABLE t ()"}, nil},
		{"post-data only keeps the database statement", "post-data", true, true, []string{"CREATE DATABASE d"}, []string{"CREATE INDEX i"}},
	}
	for _, c := range cases {
		before, after := f.plan(c.section, c.noOwner, c.noPrivs)
		if !reflect.DeepEqual(before, c.wantBefore) || !reflect.DeepEqual(after, c.wantAfter) {
			t.Errorf("%s: got %q / %q, want %q / %q", c.name, before, after, c.wantBefore, c.wantAfter)
		}
	}
}

// A statement about an extension's object may be refused; the mark is for one
// statement and does not pass on.
func TestOptionalStatements(t *testing.T) {
	f := splitSQL("-- dbdr:section grants\nGRANT a;\n-- dbdr:optional\nGRANT b;\nGRANT c\n-- dbdr:optional\n;\nGRANT d;\n", postgresDialect)
	got := f.optional()
	if len(f.Stmts) != 4 || len(got) != 1 || !got["GRANT b"] {
		t.Errorf("optional = %v of %v, want GRANT b alone", got, f.Stmts)
	}
}
