package tablefilter

import (
	"reflect"
	"strings"
	"testing"
)

func mustNew(t *testing.T, inc, exc []string) *Filter {
	t.Helper()
	f, err := New(inc, exc)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestKeep(t *testing.T) {
	var none *Filter
	if !none.Keep("t") || none.Active() || none.Unmatched() != nil {
		t.Error("a nil filter keeps everything")
	}
	if f := mustNew(t, nil, nil); !f.Keep("t") || f.Active() {
		t.Error("an empty filter keeps everything")
	}

	f := mustNew(t, []string{"orders", "audit.*"}, []string{"audit.tmp_*", "scratch"})
	for name, tc := range map[string]struct {
		names []string
		want  bool
	}{
		"bare name, any schema":      {[]string{"public.orders", "orders"}, true},
		"schema pattern":             {[]string{"audit.log", "log"}, true},
		"excluded inside an include": {[]string{"audit.tmp_1", "tmp_1"}, false},
		"not included":               {[]string{"public.items", "items"}, false},
	} {
		if got := f.Keep(tc.names...); got != tc.want {
			t.Errorf("%s: Keep(%v) = %v, want %v", name, tc.names, got, tc.want)
		}
	}

	only := mustNew(t, nil, []string{"scratch", "tmp_?"})
	if only.Keep("scratch") || only.Keep("tmp_1") || !only.Keep("tmp_10") || !only.Keep("orders") {
		t.Error("exclude-only filter: wrong tables kept")
	}
	// A * stops at nothing, neither a dot nor a slash (bug 0021).
	if !mustNew(t, []string{"*"}, nil).Keep("public.orders") {
		t.Error("* must match a schema-qualified name")
	}
	for _, p := range []string{"public.*", "public.p?q", "public.p/q", "p[/]q", "*/*"} {
		if !mustNew(t, []string{p}, nil).Keep("public.p/q", "p/q") {
			t.Errorf("%s must match a name with a slash", p)
		}
	}
}

func TestUnmatched(t *testing.T) {
	f := mustNew(t, []string{"orders,items", "nope*"}, nil)
	f.Keep("orders")
	if got, want := f.Unmatched(), []string{"items", "nope*"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	err := f.UnmatchedError(`database "shop"`)
	if err == nil || !strings.Contains(err.Error(), "items, nope*") || !strings.Contains(err.Error(), `database "shop"`) {
		t.Errorf("got %v", err)
	}
	f.Keep("items")
	f.Keep("nope1")
	if f.UnmatchedError("x") != nil {
		t.Error("every pattern matched, so no error")
	}
	f.Reset()
	if len(f.Unmatched()) != 3 {
		t.Error("Reset must forget the matches")
	}
	// An excluded table still counts as found by its include pattern.
	g := mustNew(t, []string{"a*"}, []string{"ab"})
	if g.Keep("ab") || len(g.Unmatched()) != 0 {
		t.Error("an include pattern that matched an excluded table is not unmatched")
	}
}

func TestNew_BadPatterns(t *testing.T) {
	for _, bad := range [][]string{{""}, {"a,,b"}, {"[a"}} {
		if _, err := New(bad, nil); err == nil {
			t.Errorf("include %q: want an error", bad)
		}
		if _, err := New(nil, bad); err == nil {
			t.Errorf("exclude %q: want an error", bad)
		}
	}
}
