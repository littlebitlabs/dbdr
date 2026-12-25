package postgres

import (
	"reflect"
	"strings"
	"testing"
)

// Bug 0016: a dump of a partitioned table must keep its partitioning and
// carry each row once.

func tbl(name string) *entity {
	return &entity{Schema: "public", Name: name, Kind: kindTable,
		Columns: []column{{Name: "id", Type: "integer", NotNull: true}, {Name: "ts", Type: "date", NotNull: true}}}
}

func partitionOf(name, parent, bound string) *entity {
	e := tbl(name)
	e.PartitionOf = &relRef{Schema: "public", Name: parent}
	e.PartitionBound = bound
	e.addDependency("public." + parent)
	return e
}

func TestCreateTable_PartitionedParentKeepsItsKey(t *testing.T) {
	for _, key := range []string{"RANGE (ts)", "LIST (id)", "HASH (id)"} {
		e := tbl("ev")
		e.PartitionKey = key
		e.IndexDefs = []string{"CREATE INDEX ev_ts ON ONLY public.ev USING btree (ts)"}
		got := createTableStatement(e)
		if !strings.Contains(got, "\n) PARTITION BY "+key+";\nCREATE INDEX ev_ts") {
			t.Errorf("key %q: PARTITION BY must close the CREATE TABLE, before its indexes:\n%s", key, got)
		}
	}
}

func TestCreateTable_PlainTableUnchanged(t *testing.T) {
	got := createTableStatement(tbl("plain"))
	want := "CREATE TABLE \"public\".\"plain\" (\n    \"id\" integer NOT NULL,\n    \"ts\" date NOT NULL\n)"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A partition is created as a whole table and never with PARTITION OF.
// Its identity column loses the identity: Postgres refuses to attach a
// table that has one of its own.
func TestCreateTable_PartitionIsACompleteTableWithoutIdentity(t *testing.T) {
	e := partitionOf("ev_2026", "ev", "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')")
	e.Columns[0].Identity = "ALWAYS"
	e.Constraints = []namedDef{{Name: "ev_2026_pkey", Def: "PRIMARY KEY (id, ts)"}}
	got := createTableStatement(e)
	if strings.Contains(got, "PARTITION") || strings.Contains(got, "IDENTITY") {
		t.Errorf("partition DDL must be a plain table without identity:\n%s", got)
	}
	if !strings.Contains(got, `"id" integer NOT NULL`) || !strings.Contains(got, `CONSTRAINT "ev_2026_pkey" PRIMARY KEY (id, ts)`) {
		t.Errorf("partition DDL lost a column property or its key:\n%s", got)
	}
}

func TestAttachStatements_TwoLevelsDefaultAndInheritance(t *testing.T) {
	ev := tbl("ev")
	ev.PartitionKey = "RANGE (ts)"
	y26 := partitionOf("ev_2026", "ev", "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')")
	y26.PartitionKey = "LIST (id)"
	y26a := partitionOf("ev_2026_a", "ev_2026", "FOR VALUES IN (1, 2, 3)")
	def := partitionOf("ev_def", "ev", "DEFAULT")
	base := tbl("base")
	child := tbl("child")
	child.Inherits = []relRef{{Schema: "public", Name: "base"}}
	child.addDependency("public.base")
	view := &entity{Schema: "public", Name: "v", Kind: kindView}

	// Given out of order on purpose: topoSort must put parents first.
	ordered, cyclic := topoSort([]*entity{y26a, def, child, view, y26, base, ev})
	if len(cyclic) != 0 {
		t.Fatalf("unexpected cycle: %v", cyclic)
	}
	got := attachStatements(ordered)
	want := []string{
		`ALTER TABLE "public"."child" INHERIT "public"."base"`,
		`ALTER TABLE "public"."ev" ATTACH PARTITION "public"."ev_2026" FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
		`ALTER TABLE "public"."ev_2026" ATTACH PARTITION "public"."ev_2026_a" FOR VALUES IN (1, 2, 3)`,
		`ALTER TABLE "public"."ev" ATTACH PARTITION "public"."ev_def" DEFAULT`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A parent is always attached before its own partitions are.
	pos := map[string]int{}
	for i, s := range got {
		pos[s] = i
	}
	if pos[want[1]] > pos[want[2]] {
		t.Error("ev_2026 must be attached to ev before ev_2026_a is attached to ev_2026")
	}
}

func TestHasDataAndDataSource(t *testing.T) {
	parent := tbl("ev")
	parent.PartitionKey = "RANGE (ts)"
	part := partitionOf("ev_2026", "ev", "DEFAULT")
	subParent := partitionOf("ev_2027", "ev", "DEFAULT")
	subParent.PartitionKey = "LIST (id)"
	plain := tbl("plain")

	cases := []struct {
		e       *entity
		hasData bool
		source  string
	}{
		{parent, false, `"public"."ev"`},
		{part, true, `ONLY "public"."ev_2026"`},
		{subParent, false, `"public"."ev_2027"`},
		{plain, true, `ONLY "public"."plain"`},
		{&entity{Schema: "public", Name: "mv", Kind: kindMatview}, false, `ONLY "public"."mv"`},
	}
	for _, c := range cases {
		if got := c.e.hasData(); got != c.hasData {
			t.Errorf("%s: hasData = %v, want %v", c.e.Name, got, c.hasData)
		}
		if got := c.e.dataSource(); got != c.source {
			t.Errorf("%s: dataSource = %q, want %q", c.e.Name, got, c.source)
		}
	}
}
