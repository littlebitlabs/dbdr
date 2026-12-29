package postgres

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/resume"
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
// The objects say what became of a transaction, and not its ID alone, which
// the server can give again after a crash.
func TestLanded(t *testing.T) {
	for name, c := range map[string]struct {
		want, there, ours int64
		is                int
	}{
		"all are there":             {5, 5, 5, largeCommitted},
		"none is there":             {5, 0, 0, largeNotCommitted},
		"some are":                  {5, 3, 3, largeUnknown},
		"somebody else's":           {5, 5, 0, largeUnknown},
		"one was changed since":     {5, 5, 4, largeUnknown},
		"the list has none of them": {0, 0, 0, largeUnknown},
	} {
		if got := landed(c.want, c.there, c.ours); got != c.is {
			t.Errorf("%s: %d, want %d", name, got, c.is)
		}
	}
}

// A run that goes on reads what it does not load again, and refuses if that
// is not what was loaded, whatever about it is different.
func TestSameArchive(t *testing.T) {
	digest := func(change func(o *largeobject.Object, data []byte)) string {
		l := &largeLoader{cfg: &config.Config{}, state: &resume.LargeLoad{Last: 7}, sum: largeobject.NewSum()}
		o, data := &largeobject.Object{OID: 7, Size: 3, Owner: "o", Comment: "c"}, []byte("abc")
		change(o, data)
		if err := errors.Join(l.Begin(o), l.Piece(0, data), l.End()); err != nil {
			t.Fatal(err)
		}
		return l.sum.String()
	}
	was := digest(func(*largeobject.Object, []byte) {})
	for name, change := range map[string]func(o *largeobject.Object, data []byte){
		"same":    func(*largeobject.Object, []byte) {},
		"content": func(_ *largeobject.Object, data []byte) { data[1]++ },
		"owner":   func(o *largeobject.Object, _ []byte) { o.Owner = "p" },
		"comment": func(o *largeobject.Object, _ []byte) { o.Comment = "d" },
		"number":  func(o *largeobject.Object, _ []byte) { o.OID = 6 },
	} {
		if now := digest(change); (now == was) != (name == "same") {
			t.Errorf("%s: %s, and it was %s", name, now, was)
		}
	}
	for _, c := range []struct {
		last    uint32
		digest  string
		refused bool
	}{{0, "", false}, {7, largeobject.NewSum().String(), false}, {7, "another", true}, {7, "", true}} {
		l := &largeLoader{state: &resume.LargeLoad{Last: c.last, Digest: c.digest}, sum: largeobject.NewSum()}
		if err := l.sameArchive(); (exitcode.Of(err) == exitcode.Refused) != c.refused {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// A comment and privileges count as content does.
func TestLargeWeight(t *testing.T) {
	o := &largeobject.Object{Size: 10, Comment: strings.Repeat("x", 1000), Privileges: largeobject.Grants{{Role: strings.Repeat("r", 50), Privilege: "SELECT"}}}
	for _, c := range []struct {
		none bool
		want int64
	}{{false, 1160}, {true, 1010}} {
		l := &largeLoader{cfg: &config.Config{NoPrivileges: c.none}}
		if got := l.weight(o); got != c.want {
			t.Errorf("--no-privileges=%v: %d, want %d", c.none, got, c.want)
		}
	}
}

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
