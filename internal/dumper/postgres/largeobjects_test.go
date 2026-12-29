package postgres

import (
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

func TestLargePrivileges(t *testing.T) {
	sel := func(role string) largeobject.Grant { return largeobject.Grant{Role: role, Privilege: "SELECT"} }
	upd := func(role string, opt bool) largeobject.Grant {
		return largeobject.Grant{Role: role, Privilege: "UPDATE", Grantable: opt}
	}
	public := largeobject.Grant{Public: true, Privilege: "SELECT"}
	for name, c := range map[string]struct {
		privs   []largeobject.Grant
		noOwner bool
		def     *defaultPrivileges
		want    []string
	}{
		"default": {nil, false, nil, nil},
		"none, not even the owner's": {[]largeobject.Grant{}, false, nil,
			[]string{`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "o"`}},
		"some": {[]largeobject.Grant{public, sel("o"), upd("o", false), sel(`a"b`), upd("w", true), sel("PUBLIC")}, false, nil, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "o"`,
			`GRANT SELECT ON LARGE OBJECT 7 TO PUBLIC`,
			`GRANT SELECT, UPDATE ON LARGE OBJECT 7 TO "o"`,
			`GRANT SELECT ON LARGE OBJECT 7 TO "a""b"`,
			`GRANT UPDATE ON LARGE OBJECT 7 TO "w" WITH GRANT OPTION`,
			`GRANT SELECT ON LARGE OBJECT 7 TO "PUBLIC"`,
		}},
		"one privilege with the option": {[]largeobject.Grant{sel("r"), upd("r", true)}, false, nil, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "o"`,
			`GRANT SELECT ON LARGE OBJECT 7 TO "r"`,
			`GRANT UPDATE ON LARGE OBJECT 7 TO "r" WITH GRANT OPTION`,
		}},
		"default privileges of the server, none in the archive": {nil, false, &defaultPrivileges{Roles: []string{"x", "o"}}, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "o", "x"`,
			`GRANT ALL ON LARGE OBJECT 7 TO "o"`,
		}},
		"default privileges of the server, others in the archive": {[]largeobject.Grant{sel("r")}, false, &defaultPrivileges{Roles: []string{"x"}}, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "o", "x"`,
			`GRANT SELECT ON LARGE OBJECT 7 TO "r"`,
		}},
		"--no-owner keeps the login's own": {[]largeobject.Grant{sel("o")}, true, nil, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC`,
			`GRANT SELECT ON LARGE OBJECT 7 TO "o"`,
		}},
		"--no-owner, default privileges": {nil, true, &defaultPrivileges{Roles: []string{"x"}}, []string{
			`REVOKE ALL ON LARGE OBJECT 7 FROM PUBLIC, "x"`,
			`GRANT ALL ON LARGE OBJECT 7 TO CURRENT_USER`,
		}},
	} {
		o := &largeobject.Object{OID: 7, Owner: "o", Privileges: c.privs}
		if got := largePrivileges(o, c.noOwner, c.def); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

// How many objects go into a transaction.
func TestLargeBatches(t *testing.T) {
	count := func(n int, size int64, heavy bool) (batches []int) {
		b := &largeBatch{}
		for range n {
			if b.full(size, heavy) {
				batches = append(batches, b.objects)
				*b = largeBatch{}
			}
			b.add(size, heavy)
		}
		return append(batches, b.objects)
	}
	const mib = 1 << 20
	for name, c := range map[string]struct {
		n     int
		size  int64
		heavy bool
		want  []int
	}{
		"small":               {2500, 10, false, []int{1000, 1000, 500}},
		"with a comment":      {450, 10, true, []int{200, 200, 50}},
		"5 MiB each":          {7, 5 * mib, false, []int{3, 3, 1}},
		"16 MiB each":         {3, 16 * mib, false, []int{1, 1, 1}},
		"larger than a batch": {3, 100 * mib, false, []int{1, 1, 1}},
		"none":                {0, 0, false, []int{0}},
	} {
		if got := count(c.n, c.size, c.heavy); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestNativeVersion(t *testing.T) {
	plain, dotted := []*entity{{Schema: "public", Name: "t", Kind: kindTable}}, []*entity{{Schema: "a.b", Name: "t", Kind: kindTable}}
	for _, c := range []struct {
		entities []*entity
		large    bool
		want     int
		escaped  bool
	}{
		{plain, false, formatver.Current, false}, {dotted, false, formatver.EscapedNames, true},
		{plain, true, formatver.LargeObjects, false}, {dotted, true, formatver.LargeObjects, true},
	} {
		v, escaped := nativeVersion("db", c.entities, c.large)
		if v != c.want || escaped != c.escaped {
			t.Errorf("%v, large objects %v: %d %v", c.entities[0].Schema, c.large, v, escaped)
		}
	}
}

func TestLargeLeftOutLine(t *testing.T) {
	some, _ := tablefilter.New([]string{"t"}, nil)
	for want, cfg := range map[string]*config.Config{
		"large object (3) (--large-objects=none)":                                {LargeObjects: "none", Format: config.FormatNative},
		"large object (3): not with --include-table, unless --large-objects=all": {Tables: some, Format: config.FormatNative},
		"large object (3): --format=native is the only one that has them":        {Format: config.FormatPortable},
		"large object (3): rows, in a dump with --only=data and --format=native": {Format: config.FormatSQL, SchemaOnly: true},
	} {
		if got := largeLeftOut(cfg, 3); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
