package clickhouse

import (
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/report"
)

func incEntity() *entity {
	return &entity{Database: "db", Name: "t", Engine: "MergeTree", UUID: "u-1", CreateQuery: "CREATE TABLE db.t (a Int8)"}
}

func fingerprints(st tableState) map[string]string {
	m := map[string]string{}
	for _, p := range st.partitions {
		m[p.ID] = p.Fingerprint
	}
	return m
}

// Whatever happens to the parts of a partition must change its
// fingerprint, and nothing else may.
func TestStateOf(t *testing.T) {
	base := []part{{"1", 5, "a"}, {"1", 5, "b"}, {"2", 7, "c"}}
	was := stateOf(incEntity(), base, false)
	if len(was.partitions) != 2 || was.definition == "" {
		t.Fatalf("%+v", was)
	}
	for name, tc := range map[string]struct {
		parts  []part
		change []string
	}{
		"nothing":             {base, nil},
		"insert":              {append(append([]part{}, base...), part{"2", 1, "d"}), []string{"2"}},
		"merge":               {[]part{{"1", 10, "ab"}, base[2]}, []string{"1"}},
		"mutation":            {[]part{base[0], base[1], {"2", 7, "c2"}}, []string{"2"}},
		"one of two dropped":  {base[1:], []string{"1"}},
		"lightweight updates": {append(append([]part{}, base...), part{"patch-x-1", 1, "p"}), []string{"1", "2"}},
	} {
		now := stateOf(incEntity(), tc.parts, false)
		before, after := fingerprints(was), fingerprints(now)
		var changed []string
		for _, id := range []string{"1", "2"} {
			if before[id] != after[id] {
				changed = append(changed, id)
			}
		}
		if len(after) != 2 || !reflect.DeepEqual(changed, tc.change) || now.definition != was.definition {
			t.Errorf("%s: changed %v, want %v (%v)", name, changed, tc.change, after)
		}
	}

	other := incEntity()
	other.UUID = "u-2" // dropped and created again
	if st := stateOf(other, base, false); st.definition == was.definition || st.partitions[0] == was.partitions[0] {
		t.Error("another table has the same fingerprints")
	}
	altered := incEntity()
	altered.CreateQuery += " TTL a"
	if stateOf(altered, base, false).definition == was.definition {
		t.Error("an altered table has the same definition")
	}
	if one := stateOf(incEntity(), base, true); len(one.partitions) != 1 || one.partitions[0].ID != onePiece {
		t.Errorf("a view's table: %+v", one.partitions)
	}
}

func TestLayerOf(t *testing.T) {
	e := incEntity()
	st := stateOf(e, []part{{"1", 5, "a"}, {"2", 7, "c"}}, false)
	base, err := increment.NewBase("m", &report.Run{Engine: "clickhouse", Format: "native", DumpID: "x", Databases: []report.Database{{Name: "db",
		Tables: []report.Table{{Name: "t", Definition: st.definition, Partitions: st.partitions}}}}}, "clickhouse")
	if err != nil {
		t.Fatal(err)
	}
	if l, f := layerOf(&config.Config{}, e, st); !l.Whole || f != "" {
		t.Errorf("a full dump: %+v %q", l, f)
	}
	cfg := &config.Config{Base: base}
	if l, f := layerOf(cfg, e, st); !l.Unchanged() || f != "" {
		t.Errorf("unchanged: %+v %q", l, f)
	}
	now := stateOf(e, []part{{"1", 5, "a"}, {"2", 7, "c2"}, {"it's", 1, "z"}}, false)
	l, f := layerOf(cfg, e, now)
	if l.Whole || !reflect.DeepEqual(l.Replaced, []string{"2", "it's"}) || !strings.HasPrefix(f, "_partition_id IN ('2', 'it") || strings.Contains(f, "'it's'") {
		t.Errorf("changed: %+v %q", l, f)
	}
	if l, _ := layerOf(cfg, e, tableState{}); !l.Whole {
		t.Errorf("a table whose parts say nothing: %+v", l)
	}
}
