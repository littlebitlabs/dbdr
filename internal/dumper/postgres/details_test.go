package postgres

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Bug 0026: what a schema dump writes beside the tables themselves.

func TestColumnDetailStatements(t *testing.T) {
	n := 500
	got := columnDetailStatements(columnDetail{Relation: relRef{"s", "t"}, Name: `a"b`, Storage: "e", Compression: "l", Statistics: &n,
		Options: []string{"n_distinct=-0.5"}, ViewDefault: "42"})
	on := `ALTER TABLE ONLY "s"."t" ALTER COLUMN "a""b" `
	want := []string{on + "SET DEFAULT 42", on + "SET STORAGE EXTERNAL", "-- dbdr:optional\n" + on + "SET COMPRESSION lz4", on + "SET STATISTICS 500", on + `SET ("n_distinct"='-0.5')`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	if got := columnDetailStatements(columnDetail{Relation: relRef{"s", "t"}, Name: "a"}); got != nil {
		t.Errorf("an ordinary column: %q", got)
	}
	// Bug 0035: PostgreSQL 18.7 keeps an option of its own on every column.
	if got := columnDetailStatements(columnDetail{Relation: relRef{"s", "v"}, Name: "a", Options: []string{"pg_attver=240350056"}}); got != nil {
		t.Errorf("the server's own option: %q", got)
	}
	got = columnDetailStatements(columnDetail{Relation: relRef{"s", "t"}, Name: "a", Options: []string{"pg_attver=1", "n_distinct=5"}})
	if want := []string{`ALTER TABLE ONLY "s"."t" ALTER COLUMN "a" SET ("n_distinct"='5')`}; !reflect.DeepEqual(got, want) {
		t.Errorf("beside the server's own option: %q", got)
	}
}

func TestCreateTableClauses(t *testing.T) {
	e := tbl("t")
	e.Unlogged, e.AccessMethod, e.Options = true, "columnar", []string{"fillfactor=70", "toast.autovacuum_enabled=false"}
	e.Options = append(e.Options, "autovacuum_vacuum_max_threshold=9", "toast.vacuum_max_eager_freeze_failure_rate=0")
	e.Columns[0].Collation, e.Columns[1].NotNullName, e.Columns[1].NoInherit = `public.nocase`, "a there", true
	want := `CREATE UNLOGGED TABLE "public"."t" (
    "id" integer COLLATE public.nocase NOT NULL,
    "ts" date CONSTRAINT "a there" NOT NULL
) USING "columnar" WITH ("fillfactor"='70', toast."autovacuum_enabled"='false');
-- dbdr:optional
ALTER TABLE "public"."t" SET ("autovacuum_vacuum_max_threshold"='9');
-- dbdr:optional
ALTER TABLE "public"."t" SET (toast."vacuum_max_eager_freeze_failure_rate"='0');
-- dbdr:optional
ALTER TABLE "public"."t" ALTER CONSTRAINT "a there" NO INHERIT`
	if got := createTableStatement(e); got != want {
		t.Errorf("got %s", got)
	}
}

func TestIdentityOptions(t *testing.T) {
	seq := func(f func(*entity)) *entity {
		s := &entity{Schema: "public", Name: "t_id_seq", Kind: kindSequence, SeqDataType: "integer", SeqStart: 1, SeqMin: 1, SeqMax: 1<<31 - 1, SeqIncrement: 1,
			SeqCache: 1, SeqOwnerSchema: "public", SeqOwnerTable: "t", SeqOwnerColumn: "id", SeqIdentity: true}
		if f != nil {
			f(s)
		}
		return s
	}
	for _, c := range []struct {
		seq  *entity
		want string
	}{
		{nil, ""}, {seq(nil), ""},
		{seq(func(s *entity) { s.Name = "numbers" }), ` (SEQUENCE NAME "public"."numbers")`},
		{seq(func(s *entity) { s.SeqStart, s.SeqIncrement, s.SeqCache, s.SeqCycle = 100, 5, 20, true }), " (START WITH 100 INCREMENT BY 5 CACHE 20 CYCLE)"},
		{seq(func(s *entity) { s.SeqMin, s.SeqMax, s.SeqStart = 10, 99, 10 }), " (MINVALUE 10 MAXVALUE 99)"},
		// Counting down, and all else as a new one has it.
		{seq(func(s *entity) { s.SeqIncrement, s.SeqMin, s.SeqMax, s.SeqStart = -1, -1<<31, -1, -1 }), " (INCREMENT BY -1)"},
	} {
		if got := identityOptions(c.seq); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	if got := columnDDL(column{Name: "id", Type: "integer", Identity: "ALWAYS", NotNull: true, Sequence: seq(nil)}); got != `"id" integer GENERATED ALWAYS AS IDENTITY NOT NULL` {
		t.Errorf("an identity column with nothing special: %s", got)
	}
}

func TestSetval(t *testing.T) {
	for _, c := range []struct {
		last          int64
		never, unread bool
		want          string
	}{
		{7, false, false, "7, true"}, {1, false, false, "1, true"}, // the first value was used
		{1, true, false, ""},             // new
		{101, true, false, "101, false"}, // RESTART WITH 101
		{0, false, true, ""},
	} {
		e := &entity{Schema: "public", Name: "s", SeqStart: 1, SeqLastValue: c.last, SeqNeverCalled: c.never, SeqUnread: c.unread}
		got := setvalStatement(e)
		if c.want == "" && got != "" || c.want != "" && got != `SELECT pg_catalog.setval('"public"."s"', `+c.want+")" {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestIdentityPersistence(t *testing.T) {
	logged, not := tbl("t"), tbl("u")
	not.Unlogged = true
	tables := map[string]*entity{logged.key(): logged, not.key(): not}
	seqs := []*entity{
		{Schema: "public", Name: "a", SeqOwnerSchema: "public", SeqOwnerTable: "t", Unlogged: true},
		{Schema: "public", Name: "b", SeqOwnerSchema: "public", SeqOwnerTable: "u"},
		{Schema: "public", Name: "c", SeqOwnerSchema: "public", SeqOwnerTable: "u", Unlogged: true},
	}
	want := []string{"-- dbdr:optional\n" + `ALTER SEQUENCE "public"."a" SET UNLOGGED`, "-- dbdr:optional\n" + `ALTER SEQUENCE "public"."b" SET LOGGED`}
	if got := identityPersistence(seqs, tables, 170000); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	if got := identityPersistence(seqs, tables, 140000); got != nil {
		t.Errorf("PostgreSQL 14 has no unlogged sequences: %q", got)
	}
}

func TestCommentStatement(t *testing.T) {
	for _, c := range []struct {
		in   comment
		want string
	}{
		{comment{Type: "table column", Identity: `public.t."a b"`, Text: "it's\na \\ b"}, "COMMENT ON COLUMN public.t.\"a b\" IS E'it''s\na \\\\ b'"},
		{comment{Type: "domain constraint", Identity: `"c on d" on "x on y"."d on e"`, Text: "x"}, `COMMENT ON CONSTRAINT "c on d" ON DOMAIN "x on y"."d on e" IS 'x'`},
		{comment{Type: "table constraint", Identity: `c on public.t`, Text: "x"}, `COMMENT ON CONSTRAINT c on public.t IS 'x'`},
		{comment{Type: "function", Identity: `public.f(integer)`, Text: "x"}, `COMMENT ON FUNCTION public.f(integer) IS 'x'`},
		{comment{Type: "operator", Identity: `public.===`, Text: "x"}, ""},
		// COMMENT ON AGGREGATE, unlike CREATE and ALTER ROUTINE, wants a star.
		{comment{Type: "aggregate", Identity: `public.cnt()`, Text: "x"}, `COMMENT ON AGGREGATE public.cnt(*) IS 'x'`},
		{comment{Type: "aggregate", Identity: `public."f()"(integer[])`, Text: "x"}, `COMMENT ON AGGREGATE public."f()"(integer[]) IS 'x'`},
		// Of something the restore may not have made.
		{comment{Type: "schema", Identity: `public`, Text: "x", Optional: true}, "-- dbdr:optional\nCOMMENT ON SCHEMA public IS 'x'"},
		// Whatever the database is called where it is restored.
		{comment{Type: "database", Identity: `shop`, Text: "it's"}, `DO 'BEGIN EXECUTE pg_catalog.format(''COMMENT ON DATABASE %I IS %L'', pg_catalog.current_database(), ''it''''s''); END'`},
	} {
		if got := commentStatement(c.in); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

func TestUnloggedSequence(t *testing.T) {
	e := &entity{Schema: "public", Name: "s", Kind: kindSequence, SeqDataType: "bigint", SeqStart: 1, SeqMin: 1, SeqMax: 9, SeqIncrement: 1, SeqLastValue: 3, Unlogged: true}
	want := `CREATE SEQUENCE "public"."s" AS bigint START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 9;
-- dbdr:optional
ALTER SEQUENCE "public"."s" SET UNLOGGED;
SELECT pg_catalog.setval('"public"."s"', 3, true)`
	if got := createSequenceStatement(e); got != want {
		t.Errorf("got %s", got)
	}
}

func TestCollationStatement(t *testing.T) {
	for _, c := range []struct {
		in   collation
		want string
	}{
		{collation{Schema: "public", Name: "nocase", Provider: "i", Locale: "und", Nondeterministic: true, Rules: "& a < 'b'"},
			`CREATE COLLATION "public"."nocase" (PROVIDER = icu, LOCALE = 'und', DETERMINISTIC = false, RULES = '& a < ''b''')`},
		{collation{Schema: "public", Name: "c", Provider: "c", Collate: "C", CType: "C"}, `CREATE COLLATION "public"."c" (PROVIDER = libc, LOCALE = 'C')`},
		{collation{Schema: "public", Name: "c", Provider: "c", Collate: "C", CType: "POSIX"}, `CREATE COLLATION "public"."c" (PROVIDER = libc, LC_COLLATE = 'C', LC_CTYPE = 'POSIX')`},
	} {
		if got := collationStatement(c.in); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

func TestLocaleNote(t *testing.T) {
	if got := localeNote("shop", "encoding=UTF8 collate=en_US.UTF-8", "encoding=UTF8 collate=en_US.utf8"); got != "" {
		t.Errorf("two names of one locale: %s", got)
	}
	if got := localeNote("shop", "collate=en_US.utf8", "collate=C"); !strings.Contains(got, "en_US.utf8") || !strings.Contains(got, "collate=C") {
		t.Errorf("got %q", got)
	}
}

func TestLeftOutUsual(t *testing.T) {
	items := []leftOut{{Kind: "owner of the database", Names: []string{"app"}, Usual: true}}
	if got := leftOutLines(items); !reflect.DeepEqual(got, []string{"owner of the database (1): app"}) {
		t.Errorf("got %q", got)
	}
	if err := leftOutError("shop", items); err != nil {
		t.Errorf("every database has an owner: %v", err)
	}
	items = append(items, leftOut{Kind: "event trigger", Names: []string{"audit"}})
	if err := leftOutError("shop", items); err == nil || strings.Contains(err.Error(), "owner") {
		t.Errorf("got %v", err)
	}
	// Secrets are not read: neither the options of a user mapping or a
	// subscription, nor the value of a setting.
	for _, secret := range []string{"umoptions", "subconninfo", "srvoptions"} {
		if strings.Contains(leftOutQuery, secret) {
			t.Errorf("the query reads %s", secret)
		}
	}
}

// Every catalog of PostgreSQL is written, reported or not part of a
// database (testdata/catalogs.txt). One that is written or reported is
// named in a query of this package. scripts/integration.sh compares the
// list with the server's, so that a new version's new catalog is noticed.
func TestCatalogs(t *testing.T) {
	var source strings.Builder
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.go") {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			source.Write(b)
		}
	}
	list, err := os.ReadFile("testdata/catalogs.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			t.Fatalf("line %q", line)
		}
		switch f[1] {
		case "written", "reported":
			if !strings.Contains(source.String(), f[0]) {
				t.Errorf("%s is said to be %s, and no query names it", f[0], f[1])
			}
		case "no":
			if len(f) < 3 {
				t.Errorf("%s: why not?", f[0])
			}
		default:
			t.Errorf("line %q", line)
		}
	}
}
