package main

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/formatver"
)

// Bugs 0013 and 0015: what `dbdr restore` does around a native load.

func nativeZip(t *testing.T, entries ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dump.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(name, "empty") {
			_, _ = w.Write([]byte("rows"))
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	return path
}

func schemaFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schema.sql")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func resetFake(t *testing.T) {
	t.Helper()
	t.Setenv("DBDR_PASSWORD", "x")
	lastFake = nil
	fakeNonEmpty, fakeLoadErr, fakeLoadFailTable, fakeAfterErr = nil, nil, "", nil
	fakeUnreadable, fakeWriting = nil, nil
	t.Cleanup(func() { fakeNonEmpty, fakeLoadErr, fakeLoadFailTable, fakeAfterErr = nil, nil, "", nil })
}

func loads(events []string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, "load ") {
			out = append(out, strings.TrimPrefix(e, "load "))
		}
	}
	return out
}

// -db with a native archive and no schema file: every table goes into the
// database that was asked for, not the one the dump was taken from.
func TestRestore_DatabaseIsHonouredForNativeArchive(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/orders.native", "shop/items.native")
	if err := runRestore([]string{"-e=mysql", "-un=u", "-db=shop_test", "--data=" + zipPath}); err != nil {
		t.Fatalf("runRestore: %v", err)
	}
	want := []string{"shop_test.orders", "shop_test.items"}
	if got := loads(lastFake.events); !reflect.DeepEqual(got, want) {
		t.Errorf("loaded %v, want %v", got, want)
	}
	for _, e := range lastFake.events {
		if strings.Contains(e, " shop.") {
			t.Errorf("the source database was touched: %q", e)
		}
	}
	wantRefs := []dumper.TableRef{{Database: "shop_test", Table: "orders"}, {Database: "shop_test", Table: "items"}}
	if !reflect.DeepEqual(lastFake.guardTables, wantRefs) {
		t.Errorf("BeforeLoad got %v, want %v", lastFake.guardTables, wantRefs)
	}
}

func TestRestore_WithoutDatabaseUsesTheArchiveNames(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/orders.native", "logs/events.native")
	if err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath}); err != nil {
		t.Fatalf("runRestore: %v", err)
	}
	if got, want := loads(lastFake.events), []string{"shop.orders", "logs.events"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loaded %v, want %v", got, want)
	}
}

func TestRestore_DatabaseRefusedForArchiveOfTwoDatabases(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/orders.native", "logs/events.native")
	err := runRestore([]string{"-e=mysql", "-un=u", "-db=x", "--data=" + zipPath})
	if err == nil || !strings.Contains(err.Error(), "2 databases (logs, shop)") {
		t.Fatalf("want a refusal naming both databases, got %v", err)
	}
	if len(lastFake.events) != 0 {
		t.Errorf("something ran before the refusal: %v", lastFake.events)
	}
}

// A same-engine schema file names its own database. A different
// --database is refused before the server is even connected to.
func TestRestore_DatabaseCannotRenameASameEngineSchema(t *testing.T) {
	for name, content := range map[string]string{
		"clickhouse": "-- dbdr\nCREATE DATABASE IF NOT EXISTS `shop`;\n\nCREATE TABLE `shop`.`t` (a Int8) ENGINE = Memory;\n",
		"postgres":   "-- dbdr\nCREATE DATABASE \"shop\";\n\nCREATE TABLE \"public\".\"t\" (a int);\n",
	} {
		t.Run(name, func(t *testing.T) {
			resetFake(t)
			path := schemaFile(t, content)
			err := runRestore([]string{"-e=mysql", "-un=u", "-db=shop_test", "--schema=" + path})
			if err == nil || !strings.Contains(err.Error(), "cannot rename a same-engine schema") || !strings.Contains(err.Error(), "creates shop") {
				t.Fatalf("want a refusal naming the file's database, got %v", err)
			}
			if lastFake != nil && lastFake.connected {
				t.Error("the server was connected to before the refusal")
			}

			resetFake(t)
			if err := runRestore([]string{"-e=mysql", "-un=u", "-db=shop", "--schema=" + path}); err != nil {
				t.Errorf("a matching --database must be accepted: %v", err)
			}
			resetFake(t)
			if err := runRestore([]string{"-e=mysql", "-un=u", "--schema=" + path}); err != nil {
				t.Errorf("no --database must be accepted: %v", err)
			}
		})
	}
}

func TestSchemaDatabase(t *testing.T) {
	cases := map[string]string{
		"CREATE DATABASE IF NOT EXISTS `my``db`": "my`db",
		`CREATE DATABASE "My ""DB"""`:            `My "DB"`,
		"create database plain":                  "plain",
		"CREATE DATABASE IF NOT EXISTS `a.b`":    "a.b",
		"CREATE DATABASE IF NOT EXISTS `h\\\\d`": `h\d`,
		"CREATE DATABASE IF NOT EXISTS `h\\d`":   `h\d`, // written by v0.23.1, read so by the server
		"CREATE DATABASE IF NOT EXISTS `a\\`b`;": "a`b",
	}
	for stmt, want := range cases {
		if got, ok := schemaDatabase([]string{"CREATE TABLE x (a Int8)", stmt}); !ok || got != want {
			t.Errorf("%s: got %q, %v; want %q", stmt, got, ok, want)
		}
	}
	if _, ok := schemaDatabase([]string{"CREATE TABLE x (a Int8)"}); ok {
		t.Error("no CREATE DATABASE statement must report not found")
	}
}

// A table that already holds rows stops the restore before anything is
// loaded, and every table is checked first.
func TestRestore_NonEmptyTableIsRefused(t *testing.T) {
	resetFake(t)
	fakeNonEmpty = map[string]bool{"shop.items": true}
	zipPath := nativeZip(t, "shop/orders.native", "shop/items.native", "shop/users.native")
	err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath})
	if err == nil || !strings.Contains(err.Error(), "shop.items") || !strings.Contains(err.Error(), "--append") {
		t.Fatalf("want a refusal naming shop.items and --append, got %v", err)
	}
	want := []string{"check shop.orders", "check shop.items", "check shop.users"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want only the three checks %v", lastFake.events, want)
	}
}

func TestRestore_AppendLoadsIntoNonEmptyTables(t *testing.T) {
	resetFake(t)
	fakeNonEmpty = map[string]bool{"shop.items": true}
	zipPath := nativeZip(t, "shop/orders.native", "shop/items.native")
	if err := runRestore([]string{"-e=mysql", "-un=u", "--append", "--data=" + zipPath}); err != nil {
		t.Fatalf("runRestore --append: %v", err)
	}
	want := []string{"before", "load shop.orders", "load shop.items", "after"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want %v (no checks with --append)", lastFake.events, want)
	}
}

// The guard brackets the whole load, and its undo runs when a table fails.
func TestRestore_LoadGuardBracketsTheLoad(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/a.native", "shop/b.native")
	if err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath}); err != nil {
		t.Fatal(err)
	}
	want := []string{"check shop.a", "check shop.b", "before", "load shop.a", "load shop.b", "after"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want %v", lastFake.events, want)
	}
}

func TestRestore_LoadGuardUndoRunsWhenATableFails(t *testing.T) {
	resetFake(t)
	fakeLoadErr, fakeLoadFailTable = errors.New("disk full"), "a"
	zipPath := nativeZip(t, "shop/a.native", "shop/b.native")
	err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("want the load error, got %v", err)
	}
	want := []string{"check shop.a", "check shop.b", "before", "load shop.a", "after"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want %v", lastFake.events, want)
	}
	if lastFake.afterCtxErr != nil {
		t.Errorf("the undo ran with a dead context: %v", lastFake.afterCtxErr)
	}
}

// A failed undo is an error even when every table loaded, and it does not
// hide a load error.
func TestRestore_LoadGuardUndoFailureIsReported(t *testing.T) {
	resetFake(t)
	fakeAfterErr = errors.New("1 materialized view(s) are still detached")
	zipPath := nativeZip(t, "shop/a.native")
	err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath})
	if err == nil || !strings.Contains(err.Error(), "still detached") {
		t.Fatalf("want the undo error, got %v", err)
	}

	resetFake(t)
	fakeAfterErr = errors.New("1 materialized view(s) are still detached")
	fakeLoadErr, fakeLoadFailTable = errors.New("disk full"), "a"
	err = runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath})
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "still detached") {
		t.Fatalf("want both errors, got %v", err)
	}
}

// Bug 0022: what an interrupted run took off is put back before anything
// looks at the tables.
func TestRestore_PutsBackBeforeItLooks(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/a.native", "shop/b.native")
	if err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + zipPath}); err != nil {
		t.Fatal(err)
	}
	if lastFake.putBack == nil || len(lastFake.putBack) != 0 {
		t.Errorf("without --resume: events before PutBack: %v, want none", lastFake.putBack)
	}

	resetFake(t)
	fakeResumes = true
	t.Cleanup(func() { fakeResumes = false })
	args := []string{"-e=mysql", "-un=u", "--data=" + zipPath, "--resume=" + filepath.Join(t.TempDir(), "state")}
	fakeLoadErr, fakeLoadFailTable = errors.New("connection lost"), "b"
	if err := runRestore(args); err == nil {
		t.Fatal("want the load error")
	}
	fakeLoadErr = nil
	if err := runRestore(args); err != nil {
		t.Fatal(err)
	}
	if lastFake.putBack == nil || len(lastFake.putBack) != 0 {
		t.Errorf("with --resume: events before PutBack: %v, want none", lastFake.putBack)
	}
	want := []string{"before", "count shop.a", "empty shop.b", "count shop.b", "load shop.b", "count shop.b", "after"}
	if !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want %v", lastFake.events, want)
	}
}

// Bug 0023: a load that cannot be right is refused before the schema is
// applied and before the tables are looked at.
func TestRestore_ChecksTheLoadFirst(t *testing.T) {
	resetFake(t)
	zipPath := nativeZip(t, "shop/a.native")
	path := schemaFile(t, "CREATE DATABASE IF NOT EXISTS `shop`;\n\nCREATE MATERIALIZED VIEW shop.mv TO o.t AS SELECT 1;\n")
	fakeCheckErr = errors.New("rows of another database")
	t.Cleanup(func() { fakeCheckErr = nil })
	args := []string{"-e=mysql", "-un=u", "--schema=" + path, "--data=" + zipPath}
	if err := runRestore(args); err == nil || !strings.Contains(err.Error(), "rows of another database") {
		t.Fatalf("got %v, want the backend's refusal", err)
	}
	if len(lastFake.events) != 0 || lastFake.applied != 0 || lastFake.checked == nil || len(lastFake.checkedStatements) != 2 {
		t.Errorf("events %v, %d applied, checked %v with %d statement(s)", lastFake.events, lastFake.applied, lastFake.checked, len(lastFake.checkedStatements))
	}
	if lastFake.viewsFire {
		t.Error("the archive does not say that it was made with --rebuild-mv-data")
	}

	resetFake(t)
	fakeCheckErr = nil
	rebuild := writeZip(t, formatver.NativeComment(formatver.Current, "", "", true))
	if err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + rebuild}); err != nil {
		t.Fatal(err)
	}
	if !lastFake.viewsFire {
		t.Error("the backend was not told that the archive was made with --rebuild-mv-data")
	}
}

// Bug 0023: an empty entry of a view that writes to another database is
// not loaded, and that other table is not asked for rows under its name.
func TestRestore_LeavesOutAnEmptyViewOfAnotherDatabase(t *testing.T) {
	resetFake(t)
	fakeElsewhere = map[string]bool{"shop.empty_mv": true, "shop.mv": true}
	fakeNonEmpty = map[string]bool{"shop.empty_mv": true}
	t.Cleanup(func() { fakeElsewhere, fakeNonEmpty = nil, nil })
	if err := runRestore([]string{"-e=mysql", "-un=u", "--data=" + nativeZip(t, "shop/a.native", "shop/empty_mv.native", "shop/empty_t.native", "shop/mv.native")}); err != nil {
		t.Fatal(err)
	}
	for _, e := range lastFake.events {
		if strings.Contains(e, "empty_mv") {
			t.Errorf("events %v", lastFake.events)
		}
	}
	if len(lastFake.guardTables) != 3 {
		t.Errorf("BeforeLoad was given %v, want the other three", lastFake.guardTables)
	}
}

// Bug 0025: a portable load is guarded like a native one, and what the
// guard did is undone if it fails.
func TestRestore_PortableLoadIsGuarded(t *testing.T) {
	resetFake(t)
	path := filepath.Join(t.TempDir(), "shop.dbdata")
	if err := os.WriteFile(path, rowsFile(t, "a", "b"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-e=mysql", "-un=u", "-db=shop", "--data=" + path}
	if err := runRestore(args); err != nil {
		t.Fatal(err)
	}
	if want := []string{"check shop.a", "check shop.b", "before", "load portable", "after"}; !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("events %v, want %v", lastFake.events, want)
	}
	if want := []dumper.TableRef{{Database: "shop", Table: "a"}, {Database: "shop", Table: "b"}}; !reflect.DeepEqual(lastFake.guardTables, want) || !lastFake.portable {
		t.Errorf("BeforeLoad was given %v (portable: %v), want %v", lastFake.guardTables, lastFake.portable, want)
	}

	resetFake(t)
	fakeLoadErr = errors.New("disk full")
	if err := runRestore(args); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("got %v, want the load error", err)
	}
	if want := []string{"check shop.a", "check shop.b", "before", "load portable", "after"}; !reflect.DeepEqual(lastFake.events, want) {
		t.Errorf("a failed load: events %v, want %v", lastFake.events, want)
	}

	resetFake(t)
	fakeCheckErr = errors.New("a view is in the way")
	t.Cleanup(func() { fakeCheckErr = nil })
	if err := runRestore(args); err == nil || len(lastFake.events) != 0 {
		t.Errorf("a refused load: %v, events %v", err, lastFake.events)
	}
}

// Bug 0025: the backend may change a statement if rows follow it, and only
// then; and it is told which database the archive was made of.
func TestRestore_SchemaBeforeRows(t *testing.T) {
	path := schemaFile(t, "CREATE DATABASE IF NOT EXISTS `shop`;\n\nCREATE MATERIALIZED VIEW shop.mv AS SELECT 1;\n")
	zipPath := nativeZip(t, "shop/a.native")
	for _, tc := range []struct {
		args []string
		want bool
	}{{[]string{"--schema=" + path}, false}, {[]string{"--schema=" + path, "--data=" + zipPath}, true}} {
		resetFake(t)
		if err := runRestore(append([]string{"-e=mysql", "-un=u"}, tc.args...)); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(lastFake.statements, ""), "EMPTY"); got != tc.want {
			t.Errorf("%v: applied %q", tc.args, lastFake.statements)
		}
	}
	for db, want := range map[string]string{"shop": "", "copy": "shop"} {
		resetFake(t)
		if err := runRestore([]string{"-e=mysql", "-un=u", "-db=" + db, "--data=" + zipPath}); err != nil {
			t.Fatal(err)
		}
		if lastFake.renamedFrom != want {
			t.Errorf("--database=%s: renamed from %q, want %q", db, lastFake.renamedFrom, want)
		}
	}
}
