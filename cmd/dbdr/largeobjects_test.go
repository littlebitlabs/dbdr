package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/report"
)

// Bug 0033 at the level of the commands. The servers' part is in the
// integration case pg-large-objects.

// largeArchive is what largeZip writes for one database.
type largeArchive struct {
	db, id, base string
	tables       []string
	list, data   string // "" writes no entry
}

func largeZip(t *testing.T, as ...largeArchive) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	put := func(name, content string) {
		w, err := zw.Create(name)
		if err == nil {
			_, err = w.Write([]byte(content))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range as {
		for _, tb := range a.tables {
			put(a.db+"/"+tb+".native", "rows")
		}
		if a.list != "" {
			put(a.db+"/"+largeobject.ListEntry, a.list)
		}
		if a.data != "" {
			put(a.db+"/"+largeobject.DataEntry, a.data)
		}
		if a.base != "" {
			var b bytes.Buffer
			var ts []increment.Table
			for _, tb := range a.tables {
				ts = append(ts, increment.Table{Name: tb, Whole: true})
			}
			if err := increment.Write(&b, ts); err != nil {
				t.Fatal(err)
			}
			put(a.db+"/"+increment.Entry, b.String())
		}
	}
	_ = zw.SetComment(formatver.NativeComment(formatver.LargeObjects, as[0].id, as[0].base, false))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	oneObject = `{"version":1,"held":"all","count":1,"bytes":1}` + "\n" + `{"oid":5,"size":1,"owner":"app","privileges":[{"role":"r","privilege":"SELECT"}]}` + "\n"
	noObject  = `{"version":1,"held":"all","count":0,"bytes":0}` + "\n"
	unchanged = `{"version":1,"held":"none","count":1,"bytes":1}` + "\n"
	content   = "content"
)

func (f largeFake) CheckLargeObjects(ctx context.Context, cfg *config.Config, database string, list dumper.Opener) error {
	f.events = append(f.events, "look up "+database)
	return fakeTaken
}
func (f largeFake) LoadLargeObjects(ctx context.Context, cfg *config.Config, database string, list, data dumper.Opener) error {
	r, err := data()
	if err != nil {
		return err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	f.events = append(f.events, "large "+database+" "+string(b))
	return err
}
func (f largeFake) ProfileLargeObjects(ctx context.Context, cfg *config.Config, database string, checksum bool) (dumper.LargeProfile, int64, error) {
	return dumper.LargeProfile{}, 0, nil
}
func (f largeFake) CheckRoles(ctx context.Context, roles dumper.RolesNeeded) (dumper.RolesLacking, error) {
	f.events = append(f.events, "roles "+strings.Join(roles.All, ",")+" owners "+strings.Join(roles.Owners, ",")+" creators "+strings.Join(roles.Creators, ","))
	return dumper.RolesLacking{NotMember: fakeNotMember}, nil
}

func fakeLarge(t *testing.T) {
	resetFake(t)
	resetOutcome(t)
	fakeHasLarge = true
	t.Cleanup(func() { fakeHasLarge, fakeTaken, fakeNotMember = false, nil, nil })
}

func has(events []string, what string) bool {
	for _, e := range events {
		if strings.HasPrefix(e, what) {
			return true
		}
	}
	return false
}

func TestRestoreLargeObjects(t *testing.T) {
	fakeLarge(t)
	restore := func(path string, args ...string) error {
		lastFake = nil
		return runRestore(append([]string{"-e=mysql", "-un=u", "-d=" + path}, args...))
	}
	both := largeZip(t, largeArchive{db: "a", id: "f", tables: []string{"t"}, list: oneObject, data: content})
	if err := restore(both); err != nil {
		t.Fatal(err)
	}
	// Checks before anything is loaded, tables before objects.
	want := []string{"roles app,r owners  creators app", "look up a", "check a.t", "before", "load a.t", "after", "large a content"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("%q\nwant %q", lastFake.events, want)
	}

	// They are named, and not loaded, with some tables only.
	if err := restore(both, "--include-table=t"); err != nil || has(lastFake.events, "large") || has(lastFake.events, "look up") {
		t.Errorf("%v %q", err, lastFake.events)
	}
	if err := restore(both, "--exclude-table=t"); err != nil || !has(lastFake.events, "large a") || has(lastFake.events, "load") {
		t.Errorf("no table: %v %q", err, lastFake.events)
	}
	if err := restore(both, "-db=b"); err != nil || !has(lastFake.events, "large b") || !has(lastFake.events, "look up b") {
		t.Errorf("another database: %v %q", err, lastFake.events)
	}

	// A database without a table.
	only := largeZip(t, largeArchive{db: "a", id: "f", list: oneObject, data: content})
	if err := restore(only, "-db=b"); err != nil || !has(lastFake.events, "large b") {
		t.Errorf("%v %q", err, lastFake.events)
	}

	// Several databases, one with objects.
	two := largeZip(t, largeArchive{db: "a", id: "f", tables: []string{"t"}}, largeArchive{db: "b", tables: []string{"t"}, list: oneObject, data: content})
	if err := restore(two); err != nil || !has(lastFake.events, "large b") || has(lastFake.events, "large a") {
		t.Errorf("%v %q", err, lastFake.events)
	}
	if err := restore(two, "-db=c"); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("two databases into one: %v", err)
	}
	if err := restore(largeZip(t, largeArchive{db: "a", id: "f", tables: []string{"t"}}, largeArchive{db: "b", list: oneObject, data: content}), "-db=c"); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("the tables of one and the objects of another: %v", err)
	}

	fakeTaken = exitcode.Wrap(exitcode.Refused, errors.New("taken"))
	if err := restore(both, "--append"); exitcode.Of(err) != exitcode.Refused || has(lastFake.events, "load") || has(lastFake.events, "large") {
		t.Errorf("a number is taken: %v %q", err, lastFake.events)
	}
	fakeTaken, fakeNotMember = nil, []string{"app"}
	if err := restore(both); exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "--no-owner") || has(lastFake.events, "look up") {
		t.Errorf("not a member of the owner: %v %q", err, lastFake.events)
	}

	for name, a := range map[string]largeArchive{
		"no content":                 {list: oneObject},
		"no list":                    {data: content},
		"unchanged, in no increment": {list: unchanged},
		"a newer list":               {list: strings.Replace(oneObject, `"version":1`, `"version":2`, 1), data: content},
	} {
		a.db, a.id, a.tables = "a", "f", []string{"t"}
		if err := restore(largeZip(t, a)); exitcode.Of(err) != exitcode.Archive || lastFake != nil && lastFake.connected {
			t.Errorf("%s: %v", name, err)
		}
	}

	if err := restore(both, "--large-objects=none"); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("the flag with another engine: %v", err)
	}
	for _, args := range [][]string{{"-e=postgres", "-un=u", "-s=x.sql", "--large-objects=all"}, {"-e=postgres", "-un=u", "-db=a", "-d=x.dbdata", "--large-objects=all"}, {"-e=postgres", "-un=u", "-d=x.zip", "--large-objects=some"}} {
		if _, err := parseRestoreArgs(args); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
	if ra, err := parseRestoreArgs([]string{"-e=postgres", "-un=u", "-d=x.zip", "--large-objects=None"}); err != nil || ra.LargeObjects != "none" {
		t.Errorf("%v %+v", err, ra)
	}

	fakeHasLarge = false
	if err := restore(both); exitcode.Of(err) != exitcode.Refused || lastFake.connected {
		t.Errorf("an engine that has none: %v", err)
	}
}

func TestRestoreLargeObjectsOfAChain(t *testing.T) {
	fakeLarge(t)
	a := func(id, base, list, data string, tables ...string) string {
		return largeZip(t, largeArchive{db: "a", id: id, base: base, list: list, data: data, tables: tables})
	}
	full, same, other := a("f", "", oneObject, content, "t"), a("i", "f", unchanged, "", "t"), a("i", "f", oneObject, "other", "t")
	gone, silent := a("i", "f", noObject, "", "t"), a("i", "f", "", "", "t")
	for name, c := range map[string]struct {
		files []string
		want  string
		class exitcode.Class
	}{
		"unchanged":              {[]string{full, same}, "large a content", exitcode.OK},
		"changed":                {[]string{full, other}, "large a other", exitcode.OK},
		"all gone":               {[]string{full, gone}, "", exitcode.OK},
		"not said":               {[]string{full, silent}, "", exitcode.Refused},
		"objects only, all gone": {[]string{a("f", "", oneObject, content), a("i", "f", noObject, "")}, "", exitcode.Archive},
		"objects only":           {[]string{a("f", "", oneObject, content), a("i", "f", unchanged, "")}, "large a content", exitcode.OK},
	} {
		lastFake = nil
		err := runRestore([]string{"-e=mysql", "-un=u", "-d=" + c.files[0], "--increment=" + c.files[1]})
		if exitcode.Of(err) != c.class {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.class == exitcode.OK && (c.want == "" && has(lastFake.events, "large") || !has(lastFake.events, c.want)) {
			t.Errorf("%s: %q", name, lastFake.events)
		}
	}
}

type largeProfiler struct {
	fakeProfiler
	largeFake
	have   dumper.LargeProfile
	unread int64
}

func (p largeProfiler) ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (int64, string, error) {
	return p.fakeProfiler.ProfileTable(ctx, cfg, database, table, checksum)
}
func (p largeProfiler) ProfileLargeObjects(ctx context.Context, cfg *config.Config, database string, checksum bool) (dumper.LargeProfile, int64, error) {
	return p.have, p.unread, nil
}

func TestCompareLarge(t *testing.T) {
	want := &report.LargeObjects{Count: 3, Bytes: 10, Checksum: "s"}
	good := dumper.LargeProfile{Count: 3, Bytes: 10, Checksum: "s"}
	for name, c := range map[string]struct {
		have   dumper.LargeProfile
		unread int64
		ok     bool
		say    string
	}{
		"same":    {good, 0, true, "ok   large objects of b: 3 with 10 bytes, checksum as recorded"},
		"count":   {dumper.LargeProfile{Count: 2}, 0, false, "2, the manifest says 3"},
		"bytes":   {dumper.LargeProfile{Count: 3, Bytes: 9}, 0, false, "9 bytes, the manifest says 10"},
		"content": {dumper.LargeProfile{Count: 3, Bytes: 10, Checksum: "x"}, 0, false, "content differs"},
		"may not": {dumper.LargeProfile{Count: 3}, 1, false, "not compared: the login may not read 1 of the 3"},
	} {
		ok, line := compareLarge(context.Background(), largeProfiler{have: c.have, unread: c.unread}, &config.Config{}, "b", want, true)
		if ok != c.ok || !strings.Contains(line, c.say) {
			t.Errorf("%s: %v %s", name, ok, line)
		}
	}
	if ok, line := compareLarge(context.Background(), fakeProfiler{}, &config.Config{}, "b", want, true); ok || !strings.Contains(line, "not compared") {
		t.Errorf("an engine without any: %s", line)
	}
}
