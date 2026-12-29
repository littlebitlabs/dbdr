package increment

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
)

func parts(s ...string) []report.Partition {
	var out []report.Partition
	for _, p := range s {
		id, fp, _ := strings.Cut(p, "=")
		out = append(out, report.Partition{ID: id, Fingerprint: fp})
	}
	return out
}

func TestCompare(t *testing.T) {
	base := &report.Table{Name: "t", Definition: "d", Partitions: parts("1=a", "2=b", "3=")}
	whole := Table{Name: "t", Whole: true}
	for name, tc := range map[string]struct {
		base *report.Table
		def  string
		now  []report.Partition
		want Table
	}{
		"unchanged but for the unsettled": {base, "d", parts("1=a", "2=b", "3=c"), Table{Name: "t", Replaced: []string{"3"}}},
		"never settled":                   {base, "d", parts("1=a", "2=b", "3="), Table{Name: "t", Replaced: []string{"3"}}},
		"changed, new and gone":           {base, "d", parts("1=a", "2=x", "4=e"), Table{Name: "t", Replaced: []string{"2", "4"}, Gone: []string{"3"}}},
		"only gone":                       {base, "d", parts("1=a"), Table{Name: "t", Gone: []string{"2", "3"}}},
		"all changed":                     {base, "d", parts("1=x", "2=y"), whole},
		"emptied":                         {base, "d", nil, whole},
		"another definition":              {base, "e", parts("1=a", "2=b"), whole},
		"no definition known":             {&report.Table{Name: "t", Partitions: parts("1=a")}, "", parts("1=a"), whole},
		"new table":                       {nil, "d", parts("1=a"), whole},
		"empty before and now":            {&report.Table{Name: "t", Definition: "d"}, "d", nil, Table{Name: "t"}},
	} {
		if got := Compare("t", tc.base, tc.def, tc.now); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestSettled(t *testing.T) {
	got := Settled(parts("1=a", "2=b", "3=c"), parts("1=a", "2=x", "4=d"))
	if want := parts("1=a", "2=", "3=", "4="); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

func full(id string, tables ...string) Archive {
	a := Archive{Path: id + ".zip", DumpID: id, Databases: []string{"db"}}
	for _, t := range tables {
		a.Tables = append(a.Tables, Table{Name: t, Whole: true})
	}
	return a
}

func inc(id, base string, tables ...Table) Archive {
	return Archive{Path: id + ".zip", DumpID: id, BaseID: base, Databases: []string{"db"}, Tables: tables}
}

func TestCheckChain(t *testing.T) {
	f, i1, i2, i3 := full("f", "t"), inc("i1", "f"), inc("i2", "i1"), inc("i3", "i2")
	other := inc("o", "f")
	other.Databases = []string{"x"}
	old := full("", "t")
	for _, ok := range [][]Archive{{f}, {f, i1}, {f, i1, i2, i3}, {old}} {
		if err := CheckChain(ok); err != nil {
			t.Error(err)
		}
	}
	for _, tc := range []struct {
		chain []Archive
		want  string
	}{
		{[]Archive{i1}, "is an increment"},
		{[]Archive{i1, i2}, "is an increment"},
		{[]Archive{f, i2}, "missing"},
		{[]Archive{f, i1, i3}, "missing"},
		{[]Archive{f, i2, i1}, "not in order"},
		{[]Archive{f, i1, i1}, "not in order"},
		{[]Archive{f, i1, f}, "full dump, not an increment"},
		{[]Archive{full("g", "t"), i1}, "missing"},
		{[]Archive{old, i1}, "knew no increments"},
		{[]Archive{f, other}, "holds the database"},
	} {
		err := CheckChain(tc.chain)
		if err == nil || exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Nothing was changed") {
			t.Errorf("want %q: %v", tc.want, err)
		}
	}
}

func TestPlan(t *testing.T) {
	chain := []Archive{
		full("f", "same", "parts", "altered", "dropped"),
		inc("i1", "f", Table{Name: "same"}, Table{Name: "parts", Replaced: []string{"2"}}, Table{Name: "altered", Replaced: []string{"1"}}, Table{Name: "dropped"}),
		inc("i2", "i1", Table{Name: "same"}, Table{Name: "parts", Gone: []string{"1"}}, Table{Name: "altered", Whole: true}, Table{Name: "new", Whole: true}),
		inc("i3", "i2", Table{Name: "same"}, Table{Name: "parts", Replaced: []string{"2"}, Gone: []string{"3"}}, Table{Name: "altered"}, Table{Name: "new", Replaced: []string{"7"}}),
	}
	got, err := Plan(chain)
	if err != nil {
		t.Fatal(err)
	}
	want := []Load{
		{"same", []Step{{Archive: 0, Rows: true}}},
		{"parts", []Step{{Archive: 0, Rows: true}, {1, []string{"2"}, true}, {2, []string{"1"}, false}, {3, []string{"2", "3"}, true}}},
		{"altered", []Step{{Archive: 2, Rows: true}}},
		{"new", []Step{{Archive: 2, Rows: true}, {3, []string{"7"}, true}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if _, err := Plan([]Archive{full("f"), inc("i", "f", Table{Name: "t"})}); exitcode.Of(err) != exitcode.Archive {
		t.Errorf("a table no archive holds: %v", err)
	}
}

func TestLayerRoundTrip(t *testing.T) {
	in := []Table{{Name: "a", Whole: true}, {Name: "b", Replaced: []string{"1"}}, {Name: "c"}}
	var b bytes.Buffer
	if err := Write(&b, in); err != nil {
		t.Fatal(err)
	}
	if out, err := Read(&b); err != nil || !reflect.DeepEqual(in, out) {
		t.Errorf("%v %v", out, err)
	}
	if _, err := Read(strings.NewReader(`{"version":2}`)); err == nil {
		t.Error("a newer layer was read")
	}
}

func TestNewBase(t *testing.T) {
	db := func(tb report.Table) []report.Database {
		return []report.Database{{Name: "db", Tables: []report.Table{tb}}}
	}
	ok := &report.Run{Engine: "postgres", Format: "native", DumpID: "x", Databases: db(report.Table{Name: "t", Fingerprint: "f"})}
	b, err := NewBase("m", ok, "postgres")
	if err != nil || !b.Has("db") || b.Has("other") || b.Table("db", "t") == nil || b.Table("db", "u") != nil || b.ID() != "x" {
		t.Fatalf("%v %v", b, err)
	}
	for _, bad := range []*report.Run{
		{Engine: "clickhouse", Format: "native", DumpID: "x"},
		{Engine: "postgres", Format: "portable", DumpID: "x"},
		{Engine: "postgres", Format: "native"},
		{Engine: "postgres", Format: "native", DumpID: "x", Databases: db(report.Table{Name: "t"})},
	} {
		if _, err := NewBase("m", bad, "postgres"); exitcode.Of(err) != exitcode.Refused {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	var none *Base
	if none.Has("db") || none.Table("db", "t") != nil || none.ID() != "" {
		t.Error("a full dump has a base")
	}
}

// Bug 0026: a base from before names were escaped has "a.b.c" for two
// tables.
func TestTakesEscapedNames(t *testing.T) {
	for v, want := range map[int]exitcode.Class{1: exitcode.Refused, 2: exitcode.Refused, 5: exitcode.OK} {
		b := &Base{run: &report.Run{FormatVersion: v, Databases: []report.Database{{Name: "shop", Tables: []report.Table{{Name: "a.b.c"}}}}}}
		if got := exitcode.Of(b.TakesEscapedNames("shop")); got != want {
			t.Errorf("version %d: %v, want %v", v, got, want)
		}
		if err := b.TakesEscapedNames("new"); err != nil {
			t.Errorf("a database the base does not have: %v", err)
		}
	}
	if err := (*Base)(nil).TakesEscapedNames("shop"); err != nil {
		t.Error(err)
	}
}

// Bug 0033: which archive of a chain has the large objects.
func TestPlanLarge(t *testing.T) {
	for _, c := range []struct {
		name string
		says []Large
		want int
		err  exitcode.Class
	}{
		{"none ever", []Large{LargeUnsaid, LargeUnsaid}, -1, exitcode.OK},
		{"held once", []Large{LargeHeld, LargeUnchanged, LargeUnchanged}, 0, exitcode.OK},
		{"held again", []Large{LargeHeld, LargeUnchanged, LargeHeld, LargeUnchanged}, 2, exitcode.OK},
		{"the first ones later", []Large{LargeUnsaid, LargeHeld}, 1, exitcode.OK},
		{"all gone", []Large{LargeHeld, LargeGone}, -1, exitcode.OK},
		{"gone, and no word after", []Large{LargeHeld, LargeGone, LargeUnsaid}, -1, exitcode.OK},
		{"gone, and new ones", []Large{LargeHeld, LargeGone, LargeUnsaid, LargeHeld}, 3, exitcode.OK},
		{"not said", []Large{LargeHeld, LargeUnsaid}, -1, exitcode.Refused},
		{"not said, then held", []Large{LargeHeld, LargeUnsaid, LargeHeld}, -1, exitcode.Refused},
		{"unchanged from nothing", []Large{LargeUnsaid, LargeUnchanged}, -1, exitcode.Archive},
	} {
		var chain []Archive
		for _, s := range c.says {
			chain = append(chain, Archive{Large: s})
		}
		if got, err := PlanLarge(chain); got != c.want || exitcode.Of(err) != c.err {
			t.Errorf("%s: %d %v", c.name, got, err)
		}
	}
}

func TestBaseWithLargeObjectsOnly(t *testing.T) {
	run := func(l *report.LargeObjects) *report.Run {
		return &report.Run{Engine: "postgres", Format: "native", DumpID: "x", Databases: []report.Database{{Name: "db", LargeObjects: l}}}
	}
	b, err := NewBase("m", run(&report.LargeObjects{Count: 1, Fingerprint: "f"}), "postgres")
	if err != nil || !b.Has("db") || b.LargeObjects("db") == nil || b.LargeObjects("other") != nil {
		t.Fatalf("%v %v", b, err)
	}
	if _, err := NewBase("m", run(&report.LargeObjects{Count: 1}), "postgres"); exitcode.Of(err) != exitcode.Refused {
		t.Errorf("without a fingerprint: %v", err)
	}
	if b, err := NewBase("m", run(&report.LargeObjects{}), "postgres"); err != nil || b.Has("db") || b.LargeObjects("db") != nil {
		t.Errorf("a base that says they are gone: %v %v", b, err)
	}
	if (*Base)(nil).LargeObjects("db") != nil {
		t.Error("a full dump has a base")
	}
}
