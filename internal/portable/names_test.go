package portable

import (
	"bytes"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

func TestSectionNames(t *testing.T) {
	const v = formatver.QualifiedNames
	seen := map[string]schema.Table{}
	parts := []string{"a", "b", "a_b", "b_c", "c", "a.b", "a%2Eb", "%", "%25", "p/q", `p\q`, ".", "T", "t", "é", "\x00", "%00", "../../x"}
	for _, s := range append([]string{""}, parts...) {
		for _, n := range parts {
			in := schema.Table{Schema: s, Name: n}
			name := SectionName(v, in)
			if other, ok := seen[name]; ok {
				t.Errorf("%+v and %+v are both %q", in, other, name)
			}
			seen[name] = in
			gs, gn, err := ParseSectionName(v, name)
			if err != nil || gs != s || gn != n {
				t.Errorf("%q: got %q, %q, %v; want %q, %q", name, gs, gn, err, s, n)
			}
		}
	}
	for _, c := range []struct{ schema, name, want string }{
		{"a", "t", "a.t"}, {"public", "x.y", "public.x%2Ey"}, {"public", "p/q", "public.p%2Fq"}, {"", "x/y", "x%2Fy"},
	} {
		if got := SectionName(v, schema.Table{Schema: c.schema, Name: c.name}); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	for _, bad := range []string{"a.b.c", ".b", "a."} {
		if _, _, err := ParseSectionName(v, bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	// Before that version a name is the table's, whatever is in it.
	if s, n, err := ParseSectionName(1, "x.y"); s != "" || n != "x.y" || err != nil {
		t.Errorf("version 1: %q, %q, %v", s, n, err)
	}
	if got := SectionName(1, schema.Table{Schema: "public", Name: "t"}); got != "t" {
		t.Errorf("version 1: %q", got)
	}
}

func TestVersionFor(t *testing.T) {
	for _, c := range []struct {
		tables []schema.Table
		want   int
	}{
		{nil, 1},
		{[]schema.Table{{Schema: "public", Name: "a"}, {Schema: "public", Name: "b"}}, 1},
		{[]schema.Table{{Schema: "public", Name: "a"}, {Schema: "audit", Name: "b"}}, 3},
		{[]schema.Table{{Schema: "public", Name: "a.b"}}, 3},
		{[]schema.Table{{Schema: "public", Name: "a/b"}}, 3},
		{[]schema.Table{{Name: "a\x00"}}, 3},
		{[]schema.Table{{Name: "a"}, {Name: "a.b"}, {Name: "a%b"}}, 1},
		{[]schema.Table{{Name: "a/b"}}, 3},
		{[]schema.Table{{Name: "a"}, {Name: "b", Columns: []schema.Column{{Type: schema.Type{Kind: schema.KindDecimal}}}}}, 6},
	} {
		if got := VersionFor(c.tables); got != c.want {
			t.Errorf("%+v: version %d, want %d", c.tables, got, c.want)
		}
	}
}

func TestWriterVersion(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	w.SetVersion(formatver.QualifiedNames)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if v, _, err := NewReader(&b).Header(); v != 3 || err != nil {
		t.Errorf("version %d, %v", v, err)
	}
}
