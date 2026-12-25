package postgres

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

func keys(entities []*entity) []string {
	out := make([]string, len(entities))
	for i, e := range entities {
		out[i] = e.key()
	}
	return out
}

func filterFixture() []*entity {
	orders := tbl("orders")
	items := tbl("items")
	items.addDependency("public.orders") // a foreign key
	scratch := tbl("scratch")
	audit := &entity{Schema: "audit", Name: "orders", Kind: kindTable}
	seq := &entity{Schema: "public", Name: "scratch_id_seq", Kind: kindSequence, SeqOwnerSchema: "public", SeqOwnerTable: "scratch"}
	v := &entity{Schema: "public", Name: "order_view", Kind: kindView}
	v.addDependency("public.orders")
	return []*entity{orders, items, scratch, audit, seq, v}
}

func TestApplyTableFilter(t *testing.T) {
	got, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{"scratch"}), true)
	if err != nil {
		t.Fatal(err)
	}
	// The sequence the table's column owns goes with it.
	if want := []string{"public.orders", "public.items", "audit.orders", "public.order_view"}; !reflect.DeepEqual(keys(got), want) {
		t.Errorf("exclude scratch: got %v, want %v", keys(got), want)
	}

	// A bare name finds the table in every schema; a qualified one in one.
	got, _ = applyTableFilter(filterFixture(), filterCfg(t, []string{"orders"}, nil), false)
	if want := []string{"public.orders", "audit.orders"}; !reflect.DeepEqual(keys(got), want) {
		t.Errorf("include orders: got %v, want %v", keys(got), want)
	}
	got, _ = applyTableFilter(filterFixture(), filterCfg(t, []string{"audit.*"}, nil), true)
	if want := []string{"audit.orders"}; !reflect.DeepEqual(keys(got), want) {
		t.Errorf("include audit.*: got %v, want %v", keys(got), want)
	}
}

func TestApplyTableFilter_Refusals(t *testing.T) {
	_, err := applyTableFilter(filterFixture(), filterCfg(t, []string{"nope"}, nil), false)
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("unmatched include: got %v", err)
	}
	_, err = applyTableFilter(filterFixture(), filterCfg(t, nil, []string{"public.orders"}), true)
	if err == nil || !strings.Contains(err.Error(), "table public.items depends on public.orders") ||
		!strings.Contains(err.Error(), "view public.order_view depends on public.orders") {
		t.Errorf("exclude a referenced table: got %v, want a refusal naming both dependents", err)
	}
	if _, err := applyTableFilter(filterFixture(), filterCfg(t, nil, []string{"public.orders"}), false); err != nil {
		t.Errorf("data only: %v", err)
	}
}
