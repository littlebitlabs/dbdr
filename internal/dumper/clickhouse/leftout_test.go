package clickhouse

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestListOff_NotShown(t *testing.T) {
	for _, tc := range []struct {
		code int
		want []string
	}{
		{497, []string{"detached tables (this login may not read system.detached_tables)", "stopped views (this login may not read system.view_refreshes)"}},
		{60, []string{"detached tables (this server has no system.detached_tables)"}},
	} {
		o, err := listOff(context.Background(), func(context.Context, string) (string, error) { return "", &serverError{Code: tc.code} }, "g")
		if err != nil || !reflect.DeepEqual(o.unchecked, tc.want) {
			t.Errorf("code %d: %q, %v; want %q", tc.code, o.unchecked, err, tc.want)
		}
	}
	if _, err := listOff(context.Background(), func(context.Context, string) (string, error) { return "", &serverError{Code: 241} }, "g"); err == nil {
		t.Error("any other error is one")
	}
}

func rows(n uint64) *uint64 { return &n }

func TestOrphans(t *testing.T) {
	hidden := []size{
		{"g", ".inner_id." + innerUUID, rows(7)},
		{"g", ".inner_id.data.11111111-0000-0000-0000-000000000000", rows(1)},
		{"g", ".inner.old", nil},
		{"g", ".inner.here", rows(3)},
	}
	owners := map[string]bool{"11111111-0000-0000-0000-000000000000": true, ".inner.here": true}
	got := orphans(filterCfg(t, nil, nil), hidden, owners)
	if len(got) != 2 || !strings.Contains(got[0], innerUUID) || !strings.Contains(got[0], "7 row(s)") || !strings.HasPrefix(got[1], "g..inner.old:") {
		t.Errorf("got %q", got)
	}
}

func TestWaitingLine(t *testing.T) {
	e := &entity{Database: "g", Name: "buf"}
	for _, tc := range []struct {
		name   string
		behind string
		found  []size
		want   string
	}{
		{"rows wait", "t", []size{{"g", "buf", rows(5)}, {"g", "t", rows(2)}}, "g.buf: 3 row(s) not yet in g.t"},
		{"none wait", "t", []size{{"g", "buf", rows(2)}, {"g", "t", rows(2)}}, ""},
		{"nobody knows", "t", []size{{"g", "buf", rows(5)}, {"g", "t", nil}}, ""},
		{"no table behind it", "", []size{{"g", "buf", rows(5)}}, "its 5 row(s) are not"},
	} {
		if got := waitingLine(e, ref("g", tc.behind), tc.found); !strings.Contains(got, tc.want) || (got == "") != (tc.want == "") {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHasData_Engines(t *testing.T) {
	for _, e := range []*entity{{Engine: "Alias"}, {Engine: "File", NoFile: true}, {Engine: "Set", NotReadable: true}, {Engine: "TimeSeries", NotReadable: true}} {
		if e.hasData() {
			t.Errorf("%s has data", e.Engine)
		}
	}
	for _, engine := range []string{"File", "Set", "TimeSeries"} {
		if !(&entity{Engine: engine}).hasData() {
			t.Errorf("%s has no data", engine)
		}
	}
}
