package tablekey

import "testing"

func TestThereAndBack(t *testing.T) {
	names := []string{"a", "b", "a.b", "b.c", "c", "a/b", "b/c", "a%2Eb", "a%", "25", "%25", "a.b.c", ".", "%", "/", "%2F", `x"y`, "ü"}
	keys, ins := map[string][2]string{}, map[string][2]string{}
	for _, a := range names {
		for _, b := range names {
			k := Postgres(a, b)
			if had, ok := keys[k]; ok {
				t.Errorf("%q and %q.%q have one key %q", had, a, b, k)
			}
			keys[k] = [2]string{a, b}
			if s, n := SplitPostgres(k); s != a || n != b {
				t.Errorf("%q.%q came back as %q.%q", a, b, s, n)
			}
			in := In(a, b)
			if had, ok := ins[in]; ok {
				t.Errorf("%q and %q/%q are both %q", had, a, b, in)
			}
			ins[in] = [2]string{a, b}
			if d, n, ok := SplitDatabase(in); !ok || d != a || n != b {
				t.Errorf("%q/%q came back as %q/%q", a, b, d, n)
			}
		}
	}
}

func TestPlainNames(t *testing.T) {
	for in, want := range map[string]string{"public.t": "public.t", "a.b.c": "a.b.c", "t": "t", "x%y.t": "x%25y.t", "a%2Eb.c": "a%252Eb.c"} {
		if got := FromPlain(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
	if s, n := SplitPostgres("t"); s != "public" || n != "t" {
		t.Errorf("got %s, %s", s, n)
	}
	// An ordinary name is its own key.
	if Postgres("public", "x.y") != "public.x.y" || In("shop", "public.t") != "shop/public.t" || EscapedSchema("public") || EscapedDatabase("a.b") {
		t.Error("an ordinary name changed")
	}
}
