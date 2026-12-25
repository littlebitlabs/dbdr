package postgres

import (
	"reflect"
	"strings"
	"testing"
)

// Issue #39: what a schema dump leaves out is named, kind by kind.
func TestLeftOutLines(t *testing.T) {
	items := []leftOut{
		{Kind: "extension", Names: []string{"pg_trgm"}},
		{Kind: "trigger", Names: []string{"public.orders.audit", "public.t.x"}},
	}
	want := []string{"extension (1): pg_trgm", "trigger (2): public.orders.audit, public.t.x"}
	if got := leftOutLines(items); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := leftOutLines(nil); len(got) != 0 {
		t.Errorf("nothing left out, but got %v", got)
	}
}

func TestLeftOutError(t *testing.T) {
	if err := leftOutError("shop", nil); err != nil {
		t.Errorf("nothing left out must not be an error: %v", err)
	}
	err := leftOutError("shop", []leftOut{{Kind: "trigger", Names: []string{"public.orders.audit"}}})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"--strict-schema", `"shop"`, "trigger (1): public.orders.audit", "nothing was written"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}
