package postgres

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

func ids(items []*schemaItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func TestOrderItems(t *testing.T) {
	items := []*schemaItem{
		{ID: "rel:public.orders", Rank: rankRelation},
		{ID: "rel:public.audit", Rank: rankRelation},
		{ID: "fn:public.total(public.orders)", Rank: rankFunction}, // takes the table's row type
		{ID: "fn:public.slug(text)", Rank: rankFunction},
		{ID: "ty:public.status", Rank: rankType},
		{ID: "ty:public.money_ok", Rank: rankType}, // a domain whose CHECK calls slug()
		{ID: "rel:public.ticket_seq", Rank: rankSequence},
	}
	deps := map[string]map[string]bool{
		"rel:public.orders":              {"ty:public.status": true, "fn:public.slug(text)": true, "rel:public.ticket_seq": true, "rel:not.dumped": true},
		"fn:public.total(public.orders)": {"rel:public.orders": true},
		"ty:public.money_ok":             {"fn:public.slug(text)": true},
	}
	got, cyclic := orderItems(items, deps)
	want := []string{
		"ty:public.status",      // types first
		"rel:public.ticket_seq", // then sequences
		"fn:public.slug(text)",  // then functions that need nothing
		"ty:public.money_ok",    // the domain, once its function exists
		"rel:public.audit",
		"rel:public.orders",
		"fn:public.total(public.orders)", // after the table it takes
	}
	if !reflect.DeepEqual(ids(got), want) || len(cyclic) != 0 {
		t.Errorf("got %v (cyclic %v)\nwant %v", ids(got), cyclic, want)
	}
}

func TestOrderItemsCycle(t *testing.T) {
	items := []*schemaItem{
		{ID: "rel:public.t", Rank: rankRelation},
		{ID: "fn:public.f(public.t)", Rank: rankFunction},
		{ID: "ty:public.e", Rank: rankType},
	}
	deps := map[string]map[string]bool{
		"rel:public.t":          {"fn:public.f(public.t)": true},
		"fn:public.f(public.t)": {"rel:public.t": true},
	}
	got, cyclic := orderItems(items, deps)
	if want := []string{"ty:public.e", "fn:public.f(public.t)", "rel:public.t"}; !reflect.DeepEqual(ids(got), want) {
		t.Errorf("got %v want %v", ids(got), want)
	}
	if want := []string{"fn:public.f(public.t)", "rel:public.t"}; !reflect.DeepEqual(cyclic, want) {
		t.Errorf("cyclic: got %v want %v", cyclic, want)
	}
}

func TestTypeStatements(t *testing.T) {
	if got, want := enumStatement("public", "mood", []string{"ok", "it's"}), `CREATE TYPE "public"."mood" AS ENUM ('ok', 'it''s')`; got != want {
		t.Errorf("enum: %s", got)
	}
	if got, want := enumStatement("public", "none", nil), `CREATE TYPE "public"."none" AS ENUM ()`; got != want {
		t.Errorf("empty enum: %s", got)
	}
	got := compositeStatement("app", "pair", []string{"a integer", `"b c" text COLLATE "pg_catalog"."C"`})
	if want := "CREATE TYPE \"app\".\"pair\" AS (\n    a integer,\n    \"b c\" text COLLATE \"pg_catalog\".\"C\"\n)"; got != want {
		t.Errorf("composite: %s", got)
	}
	got = domainStatement(domainDef{Schema: "public", Name: "price", BaseType: "numeric(10,2)", Default: "0", NotNull: true,
		Checks: []namedDef{{Name: "price_check", Def: "CHECK ((VALUE >= (0)::numeric))"}}})
	if want := "CREATE DOMAIN \"public\".\"price\" AS numeric(10,2) DEFAULT 0 NOT NULL\n    CONSTRAINT \"price_check\" CHECK ((VALUE >= (0)::numeric))"; got != want {
		t.Errorf("domain: %s", got)
	}
}

func TestRangeStatement(t *testing.T) {
	for name, want := range map[string]string{"floatrange": "floatmultirange", "range_of_x": "multirange_of_x", "span": "span_multirange"} {
		if got := defaultMultirangeName(name); got != want {
			t.Errorf("defaultMultirangeName(%q) = %q, want %q", name, got, want)
		}
	}
	got := rangeStatement(rangeDef{Schema: "public", Name: "floatrange", Subtype: "double precision", SubtypeDiff: "float8mi", Multirange: "floatmultirange"})
	if want := `CREATE TYPE "public"."floatrange" AS RANGE (SUBTYPE = double precision, SUBTYPE_DIFF = float8mi)`; got != want {
		t.Errorf("range: %s", got)
	}
	got = rangeStatement(rangeDef{Schema: "public", Name: "span", Subtype: "integer", Multirange: "spans"})
	if !strings.HasSuffix(got, `MULTIRANGE_TYPE_NAME = "public"."spans")`) {
		t.Errorf("a multirange type with a name of its own is named: %s", got)
	}
}

func TestAggregateStatement(t *testing.T) {
	init := "0"
	got := aggregateStatement(aggregateDef{Schema: "public", Name: "total", Args: "integer", SFunc: "int4pl", SType: "integer", InitCond: &init, Parallel: "s"})
	want := "CREATE AGGREGATE \"public\".\"total\"(integer) (\n    SFUNC = int4pl,\n    STYPE = integer,\n    INITCOND = '0',\n    PARALLEL = SAFE\n)"
	if got != want {
		t.Errorf("got %s", got)
	}
	if got := aggregateStatement(aggregateDef{Schema: "public", Name: "n", SFunc: "f", SType: "bigint", Parallel: "u"}); !strings.Contains(got, `"n"(*)`) || strings.Contains(got, "INITCOND") {
		t.Errorf("an aggregate with no argument and no initial value: %s", got)
	}
}

func TestTriggerStatements(t *testing.T) {
	tr := trigger{Table: relRef{"public", "orders"}, Name: "audit", Def: "CREATE TRIGGER audit AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION public.f()", Enabled: "O"}
	if got := triggerStatements(tr); len(got) != 1 || got[0] != tr.Def {
		t.Errorf("an enabled trigger is one statement: %q", got)
	}
	for state, want := range map[string]string{"D": "DISABLE TRIGGER", "R": "ENABLE REPLICA TRIGGER", "A": "ENABLE ALWAYS TRIGGER"} {
		tr.Enabled = state
		got := triggerStatements(tr)
		if len(got) != 2 || got[1] != `ALTER TABLE ONLY "public"."orders" `+want+` "audit"` {
			t.Errorf("state %s: %q", state, got)
		}
	}
}

func TestTriggerStatementsPartitionCopy(t *testing.T) {
	tr := trigger{Table: relRef{"public", "p1"}, Name: "audit", Enabled: "O"}
	if got := triggerStatements(tr); !reflect.DeepEqual(got, []string{`ALTER TABLE ONLY "public"."p1" ENABLE TRIGGER "audit"`}) {
		t.Errorf("a copy that is on under a parent that is off: %q", got)
	}
	tr.Enabled = "D"
	if got := triggerStatements(tr); !reflect.DeepEqual(got, []string{`ALTER TABLE ONLY "public"."p1" DISABLE TRIGGER "audit"`}) {
		t.Errorf("a copy that is off: %q", got)
	}
}

func TestPolicyStatement(t *testing.T) {
	got := policyStatement(policy{Table: relRef{"public", "accounts"}, Name: "own rows", Permissive: true, Command: "*", Roles: []string{""}, Using: "(owner = CURRENT_USER)"})
	if want := `CREATE POLICY "own rows" ON "public"."accounts" FOR ALL TO PUBLIC USING ((owner = CURRENT_USER))`; got != want {
		t.Errorf("got %s", got)
	}
	got = policyStatement(policy{Table: relRef{"public", "accounts"}, Name: "p", Command: "a", Roles: []string{"app", "ops team"}, WithCheck: "(amount > 0)"})
	if want := `CREATE POLICY "p" ON "public"."accounts" AS RESTRICTIVE FOR INSERT TO "app", "ops team" WITH CHECK ((amount > 0))`; got != want {
		t.Errorf("got %s", got)
	}
	rs := rowSecurityStatements(rowSecurity{Table: relRef{"public", "accounts"}, Enabled: true, Forced: true})
	if len(rs) != 2 || !strings.HasSuffix(rs[0], "ENABLE ROW LEVEL SECURITY") || !strings.HasSuffix(rs[1], "FORCE ROW LEVEL SECURITY") {
		t.Errorf("row security: %q", rs)
	}
}

func TestOwnerAndGrantStatements(t *testing.T) {
	fn := ownedObject{Kind: "ROUTINE", Schema: "public", Name: "f", Args: "integer, text", Owner: "app"}
	if got, want := ownerStatement(fn), `ALTER ROUTINE "public"."f"(integer, text) OWNER TO "app"`; got != want {
		t.Errorf("got %s", got)
	}
	if got, want := ownerStatement(ownedObject{Kind: "SCHEMA", Name: "app", Owner: "o"}), `ALTER SCHEMA "app" OWNER TO "o"`; got != want {
		t.Errorf("got %s", got)
	}

	tbl := ownedObject{Kind: "TABLE", Schema: "public", Name: "orders", Owner: "app"}
	view := ownedObject{Kind: "VIEW", Schema: "public", Name: "v", Owner: "app"}
	got := grantStatements([]grant{
		{Object: tbl, Grantee: "app", Privileges: "DELETE, INSERT, SELECT"},
		{Object: tbl, Grantee: "reader", Privileges: "SELECT", Grantable: true},
		{Object: tbl, Column: "note", Grantee: "writer", Privileges: "INSERT, UPDATE"},
		{Object: fn, Privileges: ""}, // nobody may execute it any more
		{Object: view, Grantee: "", Privileges: "SELECT"},
	})
	want := []string{
		`REVOKE ALL ON TABLE "public"."orders" FROM PUBLIC`,
		`REVOKE ALL ON TABLE "public"."orders" FROM "app"`,
		`GRANT DELETE, INSERT, SELECT ON TABLE "public"."orders" TO "app"`,
		`GRANT SELECT ON TABLE "public"."orders" TO "reader" WITH GRANT OPTION`,
		`GRANT INSERT ("note"), UPDATE ("note") ON TABLE "public"."orders" TO "writer"`,
		`REVOKE ALL ON ROUTINE "public"."f"(integer, text) FROM PUBLIC`,
		`REVOKE ALL ON ROUTINE "public"."f"(integer, text) FROM "app"`,
		`REVOKE ALL ON TABLE "public"."v" FROM PUBLIC`,
		`REVOKE ALL ON TABLE "public"."v" FROM "app"`,
		`GRANT SELECT ON TABLE "public"."v" TO PUBLIC`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestSchemaContentsRoles(t *testing.T) {
	c := &schemaContents{
		policies: []policy{{Roles: []string{"", "tenant"}}},
		owners:   []ownedObject{{Owner: "app"}, {Owner: "app"}, {Owner: "ops"}},
		grants: []grant{
			{Object: ownedObject{Owner: "app"}, Grantee: "reader"},
			{Object: ownedObject{Owner: "app"}, Grantee: ""},
		},
	}
	want := map[string][]string{sectionPostData: {"tenant"}, sectionOwners: {"app", "ops"}, sectionGrants: {"app", "reader"}}
	if got := c.roles(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestSequenceStatement(t *testing.T) {
	owned := &entity{Schema: "public", Name: "t_id_seq", Kind: kindSequence, SeqDataType: "bigint", SeqStart: 1, SeqMin: 1, SeqMax: 9, SeqIncrement: 1, SeqLastValue: 7, SeqOwnerTable: "t"}
	if got := createSequenceStatement(owned); !strings.Contains(got, `setval('"public"."t_id_seq"', 7, true)`) || strings.Contains(got, "CACHE") {
		t.Errorf("owned: %s", got)
	}
	fresh := &entity{Schema: "public", Name: "ticket", Kind: kindSequence, SeqDataType: "bigint", SeqStart: 100, SeqMin: 1, SeqMax: 9999, SeqIncrement: 5, SeqCache: 20, SeqCycle: true, SeqNeverCalled: true, SeqLastValue: 100}
	got := createSequenceStatement(fresh)
	if want := `CREATE SEQUENCE "public"."ticket" AS bigint START WITH 100 INCREMENT BY 5 MINVALUE 1 MAXVALUE 9999 CACHE 20 CYCLE`; got != want {
		t.Errorf("a sequence never called has no setval, so its first value is still its start:\n got %s\nwant %s", got, want)
	}
	if !fresh.standalone() || owned.standalone() {
		t.Errorf("standalone()")
	}
}

func TestRelationOptions(t *testing.T) {
	v := &entity{Schema: "public", Name: "v", Kind: kindView, ViewDef: " SELECT 1;", Options: []string{"security_invoker=true", "check_option=local"}}
	if got, want := createStatement(v), "CREATE VIEW \"public\".\"v\" WITH (\"security_invoker\"='true', \"check_option\"='local') AS\nSELECT 1"; got != want {
		t.Errorf("view: %s", got)
	}
	tbl := &entity{Schema: "public", Name: "t", Kind: kindTable, Columns: []column{{Name: "x", Type: "integer"}}, Options: []string{"fillfactor=70"}}
	if got := createStatement(tbl); !strings.HasSuffix(got, "\n) WITH (\"fillfactor\"='70')") {
		t.Errorf("table: %s", got)
	}
	if withOptions(nil) != "" {
		t.Errorf("no options, no clause")
	}
}

func TestIndexesAfterData(t *testing.T) {
	plain := &entity{Schema: "public", Name: "t", Kind: kindTable, Columns: []column{{Name: "x", Type: "integer"}}, IndexDefs: []string{"CREATE INDEX t_x ON public.t USING btree (x)"}}
	if got := createTableStatement(plain); strings.Contains(got, "CREATE INDEX") {
		t.Errorf("a plain table's indexes are not part of its CREATE TABLE: %s", got)
	}
	part := &entity{Schema: "public", Name: "p", Kind: kindTable, PartitionKey: "RANGE (x)", Columns: plain.Columns, IndexDefs: []string{"CREATE INDEX p_x ON ONLY public.p USING btree (x)"}}
	if got := createTableStatement(part); !strings.Contains(got, "CREATE INDEX p_x") {
		t.Errorf("a partitioned table keeps its indexes with the table: %s", got)
	}
	if got := indexStatements([]*entity{plain, part}); !reflect.DeepEqual(got, plain.IndexDefs) {
		t.Errorf("indexStatements: %q", got)
	}
}

func TestCopyFromQueryFor(t *testing.T) {
	dest := []destColumn{{Name: "note"}, {Name: "id"}, {Name: "total", Generated: true}, {Name: "added"}}

	// No column list in the archive: by position, as before.
	q, extra, err := copyFromQueryFor(`"public"."t"`, []destColumn{{Name: "a"}, {Name: "b"}}, nil)
	if err != nil || q != `COPY "public"."t" FROM STDIN (FORMAT binary)` || extra != nil {
		t.Errorf("no list: %q %v %v", q, extra, err)
	}

	// The destination has the columns in another order, and one more.
	q, extra, err = copyFromQueryFor(`"public"."t"`, dest, []config.Column{{Name: "id"}, {Name: "note"}})
	if err != nil || q != `COPY "public"."t" ("id", "note") FROM STDIN (FORMAT binary)` || !reflect.DeepEqual(extra, []string{"added"}) {
		t.Errorf("reordered: %q %v %v", q, extra, err)
	}

	// A column the destination lacks, and one it computes.
	_, _, err = copyFromQueryFor(`"public"."t"`, dest, []config.Column{{Name: "id"}, {Name: "gone"}, {Name: "total"}})
	if err == nil || exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "no column gone") || !strings.Contains(err.Error(), "computes total") {
		t.Errorf("want a refusal that names both columns, got %v", err)
	}
}

func TestExplainRowSecurity(t *testing.T) {
	rls := &pgconn.PgError{Code: "42501", Message: `query would be affected by row-level security policy for table "accounts"`}
	got := explainRowSecurity(rls)
	if exitcode.Of(got) != exitcode.Refused || !strings.Contains(got.Error(), `"accounts"`) || !strings.Contains(got.Error(), "BYPASSRLS") || !strings.Contains(got.Error(), "--exclude-table") {
		t.Errorf("got %v", got)
	}
	if !errors.Is(got, error(rls)) {
		t.Errorf("the server's error stays in the chain")
	}
	denied := &pgconn.PgError{Code: "42501", Message: "permission denied for table accounts"}
	if got := explainRowSecurity(denied); got != error(denied) {
		t.Errorf("another permission error is left alone: %v", got)
	}
	if explainRowSecurity(nil) != nil {
		t.Errorf("nil stays nil")
	}
}
