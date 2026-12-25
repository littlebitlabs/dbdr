package clickhouse

import (
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Issue #27: --include-table and --exclude-table.

func filterCfg(t *testing.T, include, exclude []string) *config.Config {
	t.Helper()
	f, err := tablefilter.New(include, exclude)
	if err != nil {
		t.Fatal(err)
	}
	return &config.Config{Database: "shop", Tables: f}
}

func filterFixture() []*entity {
	orders := &entity{Database: "shop", Name: "orders", Engine: "MergeTree"}
	scratch := &entity{Database: "shop", Name: "scratch", Engine: "MergeTree"}
	daily := &entity{Database: "shop", Name: "daily", Engine: "SummingMergeTree"}
	mv := &entity{Database: "shop", Name: "daily_mv", Engine: "MaterializedView", MVTarget: "daily"}
	mv.addDependency("orders")
	mv.addDependency("daily")
	inner := &entity{Database: "shop", Name: ".inner_id.1234", Engine: "MergeTree"}
	return []*entity{orders, scratch, daily, mv, inner}
}

func TestApplyTableFilter(t *testing.T) {
	all := filterFixture()
	if got, err := applyTableFilter(all, &config.Config{Database: "shop"}, true); err != nil || len(got) != len(all) {
		t.Fatalf("no filter: got %d entities, %v", len(got), err)
	}

	got, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{"scratch"}), true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"orders", "daily", "daily_mv", ".inner_id.1234"}; !reflect.DeepEqual(names(got), want) {
		t.Errorf("exclude scratch: got %v, want %v", names(got), want)
	}

	got, err = applyTableFilter(filterFixture(), filterCfg(t, []string{"orders"}, nil), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"orders", ".inner_id.1234"}; !reflect.DeepEqual(names(got), want) {
		t.Errorf("include orders, data only: got %v, want %v", names(got), want)
	}
}

func TestApplyTableFilter_Refusals(t *testing.T) {
	_, err := applyTableFilter(filterFixture(), filterCfg(t, []string{"orders", "nope"}, nil), false)
	if err == nil || !strings.Contains(err.Error(), "nope") || !strings.Contains(err.Error(), `database "shop"`) {
		t.Errorf("unmatched include: got %v", err)
	}

	// A materialized view is kept while the table it writes to, or the
	// one it reads from, is left out: refused when the schema is written.
	for _, gone := range []string{"daily", "orders"} {
		_, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{gone}), true)
		if err == nil || !strings.Contains(err.Error(), "daily_mv (MaterializedView) depends on "+gone) {
			t.Errorf("exclude %s: got %v, want a refusal naming the view", gone, err)
		}
		// Data only: nothing to break.
		if _, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{gone}), false); err != nil {
			t.Errorf("exclude %s, data only: %v", gone, err)
		}
		// Leaving the view out as well is the way through.
		if _, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{gone, "daily_mv"}), true); err != nil {
			t.Errorf("exclude %s and the view: %v", gone, err)
		}
	}
}
