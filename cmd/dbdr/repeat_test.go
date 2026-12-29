package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// Bug 0034: a portable load that is run twice doubles the rows, so it is
// refused as a native one is, and for the tables that it loads only.
func TestRestore_PortableNonEmptyTableIsRefused(t *testing.T) {
	path := writeFile(t, "shop.dbdata", rowsFile(t, "orders", "items", "users"))
	run := func(t *testing.T, args ...string) error {
		t.Helper()
		return runRestore(append([]string{"-e=mysql", "-un=u", "-db=shop", "--data=" + path}, args...))
	}
	for name, c := range map[string]struct {
		args   []string
		setup  func()
		events []string
		says   []string // nil: it loads
	}{
		"rows": {nil, func() { fakeNonEmpty = map[string]bool{"shop.items": true} },
			[]string{"check shop.orders", "check shop.items", "check shop.users"}, []string{"shop.items", "TRUNCATE", "--append"}},
		"rows, --append": {[]string{"--append"}, func() { fakeNonEmpty = map[string]bool{"shop.items": true} },
			[]string{"before", "load portable", "after"}, nil},
		"rows in a table that is not included": {[]string{"--include-table=orders"}, func() { fakeNonEmpty = map[string]bool{"shop.items": true} },
			[]string{"check shop.orders", "before", "load portable", "after"}, nil},
		"rows in a table that is excluded": {[]string{"--exclude-table=items"}, func() { fakeNonEmpty = map[string]bool{"shop.items": true} },
			[]string{"check shop.orders", "check shop.users", "before", "load portable", "after"}, nil},
		// Before the look for rows, which can wait for what it finds.
		"a writer": {nil, func() { fakeWriting = []string{"process 7 is"} }, nil, []string{"process 7 is", "Nothing was loaded"}},
		"a writer, --append": {[]string{"--append"}, func() { fakeWriting = []string{"process 7 is"} },
			[]string{"before", "load portable", "after"}, nil},
		"not readable": {nil, func() { fakeUnreadable = map[string]bool{"shop.orders": true} },
			[]string{"check shop.orders"}, []string{"GRANT SELECT ON x TO u", "--append"}},
	} {
		t.Run(name, func(t *testing.T) {
			resetFake(t)
			c.setup()
			err := run(t, c.args...)
			if (err == nil) != (c.says == nil) || err != nil && exitcode.Of(err) != exitcode.Refused {
				t.Fatalf("got %v", err)
			}
			for _, s := range c.says {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("%v does not say %q", err, s)
				}
			}
			if !reflect.DeepEqual(lastFake.events, c.events) {
				t.Errorf("events %q, want %q", lastFake.events, c.events)
			}
		})
	}
}

// The sessions of runs that were killed are ended before the state file names
// those of the run that goes on, and none is forgotten: a run with another login
// cannot end them.
func TestRestore_ResumeEndsTheOldSessionsFirst(t *testing.T) {
	resetFake(t)
	fakeResumes, fakeStateFile = true, filepath.Join(t.TempDir(), "state")
	t.Cleanup(func() { fakeResumes, fakeStateFile = false, "" })
	args := []string{"-e=mysql", "-un=u", "--data=" + nativeZip(t, "shop/a.native", "shop/b.native"), "--resume=" + fakeStateFile}
	saved := func() []string {
		var s struct{ Sessions []string }
		raw, err := os.ReadFile(fakeStateFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		return s.Sessions
	}
	fakeLoadErr, fakeLoadFailTable = errors.New("connection lost"), "b"
	var want []string
	for i := range 3 {
		if err := runRestore(args); err == nil {
			t.Fatal("want the load error")
		}
		if !reflect.DeepEqual(lastFake.ended, want) {
			t.Errorf("run %d: ended, with so many in the file: %q, want %q", i, lastFake.ended, want)
		}
		names := saved()
		if len(names) != i+1 || !strings.HasPrefix(names[i], "dbdr-") || i > 0 && names[i] == names[i-1] {
			t.Fatalf("run %d: the file names %q", i, names)
		}
		want = nil
		for _, n := range names {
			want = append(want, fmt.Sprintf("%s of %d", n, len(names)))
		}
	}

	// A run that is refused leaves no file.
	resetFake(t)
	fakeStateFile = filepath.Join(t.TempDir(), "state")
	fakeWriting = []string{"process 7 is"}
	args[len(args)-1] = "--resume=" + fakeStateFile
	if err := runRestore(args); exitcode.Of(err) != exitcode.Refused {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(fakeStateFile); !os.IsNotExist(err) {
		t.Errorf("a refused run left a state file (%v)", err)
	}
}
