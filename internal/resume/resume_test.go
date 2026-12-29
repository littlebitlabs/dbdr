package resume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/store"
)

func wantRefused(t *testing.T, what string, err error, text string) {
	t.Helper()
	if err == nil || exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), text) {
		t.Errorf("%s: %v", what, err)
	}
}

func TestStateIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	now := time.Now()
	d, err := OpenDump(path, "v1", now, Settings{"--output": "a", "--format": "native"})
	if err != nil {
		t.Fatal(err)
	}
	d.SetReport(&report.Run{})
	_, err = OpenDump(path, "v1", now, Settings{})
	wantRefused(t, "a second run at the same time", err, "in use")
	if err := d.DatabaseDone("db", []string{"f"}); err != nil {
		t.Fatal(err)
	}
	if !d.Fail() {
		t.Fatal("nothing kept")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}

	_, err = OpenDump(path, "v1", now, Settings{"--output": "b", "--format": "native"})
	wantRefused(t, "another output", err, `--output was "a" and is now "b"`)
	_, err = OpenDump(path, "v2", now, Settings{"--output": "a", "--format": "native"})
	wantRefused(t, "another version", err, "dbdr v1 wrote it")
	_, err = OpenRestore(path, "v1", now, Settings{"--output": "a", "--format": "native"})
	wantRefused(t, "a restore", err, "belongs to a dump")

	d, err = OpenDump(path, "v1", now, Settings{"--output": "a", "--format": "native"})
	if err != nil || !d.Continues() || !d.DatabaseFinished("db") || len(d.Runs()) != 2 {
		t.Fatalf("continue: %v", err)
	}
	d.Succeed()
	if left, _ := filepath.Glob(path + "*"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}

	if err := os.WriteFile(path, []byte("a precious file"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = OpenDump(path, "v1", now, nil)
	wantRefused(t, "something else", err, "not a state file")
	if data, _ := os.ReadFile(path); string(data) != "a precious file" {
		t.Errorf("the file was changed: %q", data)
	}
}

func TestDumpTables(t *testing.T) {
	SaveAlways()
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	d, err := OpenDump(path, "v", time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d.SetReport(&report.Run{})
	if d.Fail() {
		t.Error("a dump that finished nothing was kept")
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a state was written")
	}

	d, _ = OpenDump(path, "v", time.Now(), nil)
	d.SetReport(&report.Run{})
	o, err := d.Create(filepath.Join(dir, "o"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.TableDone(context.Background(), o, "db", "t", Finished{Shape: "1"}); err != nil {
		t.Fatal(err)
	}
	begun, _ := d.Create(filepath.Join(dir, "begun"), nil)
	_, _ = begun.Write([]byte("x"))
	if !d.Fail() {
		t.Fatal("not kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "begun"+store.Partial)); err == nil {
		t.Error("an output with nothing finished in it was kept")
	}

	d, err = OpenDump(path, "v", time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Fail()
	if d.Finished("db", "t") == nil || !d.Begun("db") || d.Begun("d") {
		t.Error("the finished table is not known")
	}
	if err := d.CheckTables("db", map[string]string{"t": "1", "new": "2"}); err != nil {
		t.Error(err)
	}
	wantRefused(t, "a changed table", d.CheckTables("db", map[string]string{"t": "2"}), "changed")
	wantRefused(t, "a dropped table", d.CheckTables("db", nil), "no longer")
}

func TestRestoreSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	errExists, errOther := errors.New("exists"), errors.New("other")
	exists := func(err error) bool { return err == errExists }
	open := func() *Restore {
		r, err := OpenRestore(path, "v", time.Now(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	var ran []int
	again := false // whether step 0 sets the session
	step := func(r *Restore, i int, result error) error {
		return r.Step("schema", i == 0 && r.Continues() && again, func() error { ran = append(ran, i); return result }, exists)
	}

	r := open()
	if err := step(r, 0, errExists); err != errExists {
		t.Errorf("the first run took %v for success", err)
	}
	r.Fail()
	if _, err := os.Stat(path); err == nil {
		t.Error("a state was written though nothing was changed")
	}

	r = open()
	for i := range 2 {
		if err := step(r, i, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := step(r, 2, errOther); err != errOther {
		t.Fatal(err)
	}
	r.Fail()

	r, ran = open(), nil
	for i, result := range []error{nil, nil, errExists} {
		if err := step(r, i, result); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if err := step(r, 3, errExists); err != errExists {
		t.Errorf("only the first step may exist already: %v", err)
	}
	if len(ran) != 2 {
		t.Errorf("ran %v", ran)
	}
	r.Fail()
	r, ran, again = open(), nil, true
	for i := range 3 {
		if err := step(r, i, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(ran) != 1 || ran[0] != 0 {
		t.Errorf("only the statement that sets the session runs again: %v", ran)
	}

	if err := r.Begin("db", "a"); err != nil {
		t.Fatal(err)
	}
	r.Done("db", "a", 5)
	if err := r.Begin("db", "b"); err != nil {
		t.Fatal(err)
	}
	r.Fail()
	r = open()
	if f := r.Finished("db", "a"); f == nil || f.Rows != 5 || r.InProgress("db", "a") || !r.InProgress("db", "b") || r.Finished("db", "b") != nil {
		t.Errorf("tables: %+v", r.state)
	}
	r.Succeed()
}

// Bug 0026: the table b/c.t of the database a is not c.t of a/b.
func TestSlashInDatabaseName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	d, err := OpenDump(path, "v", time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer Forget(d)
	d.state.Tables[key("a", "b/c.t")] = &Finished{Shape: "s"}
	if d.Finished("a", "b/c.t") == nil || d.Finished("a/b", "c.t") != nil {
		t.Error("the two tables have one key")
	}
	if !d.Begun("a") || d.Begun("a/b") {
		t.Error("the wrong database was begun")
	}
	if err := d.CheckTables("a/b", map[string]string{"c.t": "other"}); err != nil {
		t.Error(err)
	}
	if err := d.CheckTables("a", map[string]string{"b/c.t": "s"}); err != nil {
		t.Error(err)
	}
}

// Bug 0033: the large objects of a database are one unit of a dump, and not
// one of its tables.
func TestLargeObjects(t *testing.T) {
	SaveAlways()
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	d, err := OpenDump(path, "v", time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d.SetReport(&report.Run{})
	o, err := d.Create(filepath.Join(dir, "o"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.LargeObjectsDone(o, "only"); err != nil {
		t.Fatal(err)
	}
	if err := d.TableDone(context.Background(), o, "db", "t", Finished{}); err != nil {
		t.Fatal(err)
	}
	if err := d.CheckNoneNew("db", []string{"t", "new"}); err != nil {
		t.Errorf("the large objects are still to be read: %v", err)
	}
	if err := d.LargeObjectsDone(o, "db"); err != nil {
		t.Fatal(err)
	}
	d.Fail()
	if d, err = OpenDump(path, "v", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	defer d.Fail()
	if !d.LargeObjectsFinished("db") || d.LargeObjectsFinished("other") || !d.Begun("only") || d.FinishedTables() != 1 {
		t.Error("what is finished is not known")
	}
	if err := d.CheckNoneNew("db", []string{"t"}); err != nil {
		t.Error(err)
	}
	wantRefused(t, "a table created since", d.CheckNoneNew("db", []string{"new", "t"}), "db.new was created since")
	if n := (*Dump)(nil); n.LargeObjectsFinished("db") || n.CheckNoneNew("db", []string{"t"}) != nil || n.LargeObjectsDone(nil, "db") != nil {
		t.Error("a dump without --resume has a state")
	}
}

func TestLargeObjectsLoaded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	r, err := OpenRestore(path, "v", time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := LargeLoad{Last: 7, TxID: 1 << 40, TxLast: 4294967295}
	if r.Begun() || r.LargeObjects("db") != (LargeLoad{}) {
		t.Error("something is there at the start")
	}
	if err := r.SetLargeObjects("db", want); err != nil {
		t.Fatal(err)
	}
	// Killed: nothing else is called.
	r.f.close(false)
	if r, err = OpenRestore(path, "v", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	defer r.Succeed()
	if r.LargeObjects("db") != want || !r.Begun() || r.FinishedTables() != 0 {
		t.Errorf("%+v", r.LargeObjects("db"))
	}
	if n := (*Restore)(nil); n.LargeObjects("db") != (LargeLoad{}) || n.SetLargeObjects("db", want) != nil {
		t.Error("a restore without --resume has a state")
	}
}
