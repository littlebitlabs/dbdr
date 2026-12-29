package clickhouse

import (
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// Bug 0025: a view can write through a table that keeps no rows.

func TestFollow(t *testing.T) {
	on := onServer(
		newViewInfo("g", "own", "CREATE MATERIALIZED VIEW g.own (`h` Int8) ENGINE = MergeTree ORDER BY h AS SELECT h FROM g.src"),
		newViewInfo("g", "to", "CREATE MATERIALIZED VIEW g.to TO g.buf AS SELECT h FROM g.src"),
	)
	on.tables = map[dumper.TableRef]tableEngine{
		ref("g", "t"):         {"ReplicatedMergeTree", ""},
		ref("g", "file"):      {"File", ""},
		ref("g", "dist"):      {"Distributed", "Distributed('default', 'g', 't', rand())"},
		ref("g", "bare"):      {"Distributed", "Distributed(default, g, t)"},
		ref("g", "nodb"):      {"Distributed", "Distributed('default', '', 't')"},
		ref("g", "expr"):      {"Distributed", "Distributed('default', concat('g', ''), 't')"},
		ref("g", "buf"):       {"Buffer", `Buffer('g', 'dist', 1, 10, 100, 10000, 1000000, 10000000, 100000000)`},
		ref("g", "drop"):      {"Buffer", "Buffer('g', '', 1, 10, 100, 10000, 1000000, 10000000, 100000000)"},
		ref("g", "a.b"):       {"MergeTree", ""},
		ref("g", "alias"):     {"Alias", "Alias('t')"},
		ref("g", "alias2"):    {"Alias", "Alias('g', 't')"},
		ref("g", "alias3"):    {"Alias", "Alias('g.t')"},
		ref("g", "alias4"):    {"Alias", "Alias('a.b')"},
		ref("g", "null"):      {"Null", ""},
		ref("g", "kafka"):     {"Kafka", ""},
		ref("g", "toview"):    {"Buffer", "Buffer('g', 'to', 1)"},
		ref("g", "toown"):     {"Buffer", "Buffer('g', 'own', 1)"},
		ref("g", "circle"):    {"Buffer", "Buffer('g', 'circle2', 1)"},
		ref("g", "circle2"):   {"Buffer", "Buffer('g', 'circle', 1)"},
		ref("g", "elsewhere"): {"Distributed", "Distributed('c', 'g', 'only_there')"},
		ref("g", "it's"):      {"Buffer", `Buffer('g', 'a.b', 1)`},
	}
	for start, want := range map[string]struct {
		passes string
		kind   destinationKind
	}{
		"t": {"t", kept}, "file": {"file", kept}, "dist": {"dist t", kept}, "bare": {"bare t", kept},
		"nodb": {"nodb", outside}, "expr": {"expr", outside}, "buf": {"buf dist t", kept}, "drop": {"drop", nowhere},
		"alias": {"alias t", kept}, "alias2": {"alias2 t", kept}, "alias3": {"alias3 t", kept}, "alias4": {"alias4 a.b", kept},
		"null": {"null", nowhere}, "kafka": {"kafka", outside}, "toview": {"toview to buf dist t", kept}, "toown": {"toown own", kept},
		"circle": {"circle circle2", outside}, "elsewhere": {"elsewhere only_there", outside}, "missing": {"missing", outside},
		"it's": {"it's a.b", kept},
	} {
		d := on.follow(ref("g", start))
		var passes []string
		for _, p := range d.passes {
			passes = append(passes, p.Table)
		}
		if got := strings.Join(passes, " "); got != want.passes || d.kind != want.kind {
			t.Errorf("%s: goes %q, kind %d; want %q, %d", start, got, d.kind, want.passes, want.kind)
		}
	}
}

func TestViewsToDetach_ThroughOtherTables(t *testing.T) {
	to := func(name, target string) viewInfo { return viewInfo{"g", name, "g", target, "", refreshNone} }
	server := func() serverViews {
		on := onServer(to("dv", "dist"), to("kv", "kafka"), to("nv", "null"), to("ov", "other"))
		on.tables[ref("g", "dist")] = tableEngine{"Distributed", "Distributed('c', 'g', 't')"}
		on.tables[ref("g", "t")] = tableEngine{"MergeTree", ""}
		on.tables[ref("g", "kafka")] = tableEngine{"Kafka", ""}
		on.tables[ref("g", "null")] = tableEngine{"Null", ""}
		return on
	}
	on := server()
	if got, want := off(t, on, loadOf(t, nil, "t")), []string{"g.dv", "g.kv"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off: %v, want %v", got, want)
	}
	if got, want := off(t, on, loadOf(t, nil)), []string{"g.kv"}; !reflect.DeepEqual(got, want) {
		t.Errorf("t is not in the archive: off %v, want %v", got, want)
	}
	// Readers of every table on the way get the rows.
	on.views = append(on.views, viewInfo{"off", "far", "fo", "t", "", refreshNone})
	for _, on2 := range []string{"dist", "t", "null"} {
		on.readers[ref("g", on2)] = []dumper.TableRef{ref("off", "far")}
		if got, want := off(t, on, loadOf(t, nil)), []string{"g.kv", "off.far"}; !reflect.DeepEqual(got, want) {
			t.Errorf("a view that reads %s: off %v, want %v", on2, got, want)
		}
		delete(on.readers, ref("g", on2))
	}
	for name, want := range map[string]string{
		"dv": "while g.t is loaded from the archive (it writes there through g.dist)",
		"kv": "for the load: it writes to g.kafka, whose engine Kafka does not keep rows on this server; nothing is sent there",
	} {
		for _, v := range on.views {
			if v.Name == name {
				if got := on.whyOff(v, loadOf(t, nil, "t")); got != want {
					t.Errorf("%s: %q, want %q", name, got, want)
				}
			}
		}
	}
}

func TestViewsToDetach_Renamed(t *testing.T) {
	on := onServer(viewInfo{"g", "mv", "old", "t", "", refreshNone})
	on.tables[ref("g", "t")] = tableEngine{"MergeTree", ""}
	load := loadOf(t, nil, "t")
	load.renamedFrom = "old"
	if got, want := off(t, on, load), []string{"g.mv"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off: %v, want %v", got, want)
	}
	if got, want := on.whyOff(on.views[0], load), "; rows inserted into g.src from now on go to old.t"; !strings.HasSuffix(got, want) {
		t.Errorf("%q does not end with %q", got, want)
	}
	load = loadOf(t, nil)
	load.renamedFrom = "old"
	const stays = "g.t stays empty"
	if got := captureStderr(t, func() { on.sayNotInDump(load) }); !strings.Contains(got, stays) {
		t.Errorf("an archive without the mark: %q, want %q", got, stays)
	}
	load.viewsFire = true
	_, err := viewsToDetach(on, load)
	if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "TO `g`.`t`") {
		t.Errorf("--rebuild-mv-data: got %v, want a refusal", err)
	}
	// A view that always wrote elsewhere is not in the way.
	load.renamedFrom = "another"
	if got, want := off(t, on, load), []string{"g.mv"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off: %v, want %v", got, want)
	}
}

func TestEngineArgs(t *testing.T) {
	for full, want := range map[string][]string{
		`Buffer('a\'b', 'c,d', 1, (2), 'x')`:                               {"a'b", "c,d", "1", "", "x"},
		"Distributed('c', 'd', 't', cityHash64(a, b), 'p') SETTINGS x = 1": {"c", "d", "t", "", "p"},
		"Alias()": nil,
	} {
		name, _, _ := strings.Cut(full, "(")
		if got, ok := engineArgs(tableEngine{name, full}); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, %v; want %q", full, got, ok, want)
		}
	}
	for _, full := range []string{"", "Alias", "Buffer('a", "Buffer(f(1), 'b')"} {
		name, _, _ := strings.Cut(full, "(")
		if got, ok := engineArgs(tableEngine{name, full}); ok {
			t.Errorf("%q: read as %q", full, got)
		}
	}
}

func TestReadTable(t *testing.T) {
	const s = "CREATE TABLE IF NOT EXISTS g.`a b` (`x` Int8 DEFAULT 'ENGINE = Null') ENGINE = Buffer('g', 't', 1)"
	if name, e, ok := readTable(s); !ok || name != ref("g", "a b") || e != (tableEngine{"Buffer", "Buffer('g', 't', 1)"}) {
		t.Errorf("read %v %v %v", name, e, ok)
	}
	for _, s := range []string{"", "CREATE VIEW g.v AS SELECT 1", "CREATE TABLE g.t AS g.u", "CREATE TABLE g.t (`x"} {
		if _, _, ok := readTable(s); ok {
			t.Errorf("%q was read", s)
		}
	}
}

func TestSurplusEntries(t *testing.T) {
	on := onServer(viewInfo{"g", "v", "g", "t", "", refreshNone})
	on.tables[ref("g", "al")] = tableEngine{"Alias", "Alias('t')"}
	some := func(dumper.TableRef) bool { return false }
	for _, tc := range []struct {
		name          string
		exclude, more []string
		want          []dumper.TableRef
		refused       bool
		line          string
	}{
		{"a view, and its target", nil, []string{"v", "t"}, []dumper.TableRef{ref("g", "v")}, false, "g.v: the archive has its rows twice, also as g.t; loaded once"},
		{"a view alone", nil, []string{"v"}, nil, true, ""},
		{"its target is not loaded", []string{"t"}, []string{"v", "t"}, nil, true, ""},
		{"an Alias, and its table", nil, []string{"al", "t"}, []dumper.TableRef{ref("g", "al")}, false, "g.al: the archive has its rows twice"},
		{"an Alias alone", nil, []string{"al"}, nil, false, "g.al is an Alias of g.t: its rows are loaded into that table"},
	} {
		load := loadOf(t, tc.exclude, tc.more...)
		var got []dumper.TableRef
		if out := captureStderr(t, func() { got = on.surplusEntries(load, some) }); !strings.Contains(out, tc.line) {
			t.Errorf("%s: said %q, want %q", tc.name, out, tc.line)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: left out %v, want %v", tc.name, got, tc.want)
		}
		var rest []dumper.TableRef
		for _, r := range load.tables {
			if len(got) == 0 || r != got[0] {
				rest = append(rest, r)
			}
		}
		load.tables = rest
		if _, err := viewsToDetach(on, load); (exitcode.Of(err) == exitcode.Refused) != tc.refused {
			t.Errorf("%s: %v, want a refusal: %v", tc.name, err, tc.refused)
		}
	}
}
