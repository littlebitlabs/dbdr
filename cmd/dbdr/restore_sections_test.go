package main

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

func zipWith(t *testing.T, entries map[string]string) *zip.Reader {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { zr.Close() })
	return &zr.Reader
}

func TestNativeColumnsFromZip(t *testing.T) {
	zr := zipWith(t, map[string]string{
		"shop/public.t.native": "x",
		"shop/columns.json":    `{"version":1,"tables":{"public.t":[{"name":"id","type":"integer"},{"name":"note","type":"text"}]}}`,
	})
	got, _, err := (&dumpFiles{engine: config.Postgres}).nativeColumnsFromZip(zr)
	want := map[string][]config.Column{"shop/public.t": {{Name: "id", Type: "integer"}, {Name: "note", Type: "text"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	// The column list is not taken for a table.
	if e := (&dumpFiles{engine: config.Postgres}).nativeEntriesFromZip(zr); len(e) != 1 || e[0].Table != "public.t" {
		t.Errorf("entries: %v", e)
	}

	if got, _, err := (&dumpFiles{engine: config.Postgres}).nativeColumnsFromZip(zipWith(t, map[string]string{"shop/t.native": "x"})); err != nil || len(got) != 0 {
		t.Errorf("an archive with no list: %v, %v", got, err)
	}
	if _, _, err := (&dumpFiles{engine: config.Postgres}).nativeColumnsFromZip(zipWith(t, map[string]string{"shop/columns.json": `{"version":2}`})); err == nil || !strings.Contains(err.Error(), "newer dbdr") {
		t.Errorf("a list of a later version is refused: %v", err)
	}
	if _, _, err := (&dumpFiles{engine: config.Postgres}).nativeColumnsFromZip(zipWith(t, map[string]string{"shop/columns.json": `{`})); err == nil {
		t.Errorf("a damaged list is refused")
	}
}

func TestRolesError(t *testing.T) {
	if err := rolesError("s.sql", dumper.RolesLacking{}); err != nil {
		t.Errorf("no problem, no error: %v", err)
	}
	err := rolesError("s.sql", dumper.RolesLacking{Missing: []string{"app"}, NotMember: []string{"ops"}})
	if exitcode.Of(err) != exitcode.Refused {
		t.Errorf("class: %v", exitcode.Of(err))
	}
	for _, want := range []string{"no role app", "member of ops", "--no-owner", "--no-privileges", "Nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message lacks %q: %v", want, err)
		}
	}
}

// A member that lacks the SET option is told so, and what gives it that.
func TestRolesErrorWithoutSet(t *testing.T) {
	const grant = `GRANT "app" TO "me" WITH SET TRUE`
	msg := rolesError("a large object in a.zip", dumper.RolesLacking{NotSet: []string{"app"}, Grants: []string{grant}}).Error()
	if !strings.Contains(msg, "is a member of app") || !strings.Contains(msg, grant) || strings.Contains(msg, "nor a member") || strings.Contains(msg, "create them first") {
		t.Error(msg)
	}
	msg = rolesError("s.sql", dumper.RolesLacking{Missing: strings.Fields(strings.Repeat("role ", 5000))}).Error()
	if len(msg) > 2000 || !strings.Contains(msg, "and 4980 more") {
		t.Errorf("%d bytes: %.300s", len(msg), msg)
	}
}

func TestSectionFlags(t *testing.T) {
	base := []string{"-e=postgres", "-un=u", "-s=x.sql"}
	ra, err := parseRestoreArgs(append(base, "--section=post-data", "--no-owner", "--no-acl", "--fire-triggers"))
	if err != nil || ra.Section != "post-data" || !ra.NoOwner || !ra.NoPrivileges || !ra.FireTriggers {
		t.Errorf("got %+v, %v", ra, err)
	}
	if _, err := parseRestoreArgs(append(base, "--section=data")); err == nil {
		t.Errorf("an unknown section is refused")
	}
	if _, err := parseRestoreArgs([]string{"-e=clickhouse", "-un=u", "-s=x.sql", "--no-owner"}); err == nil {
		t.Errorf("--no-owner is for postgres")
	}
}

// Bug 0026: from format version 5 on, the names of an archive's entries
// are escaped. Before it they are as they were, and cut at the first dot.
func TestArchiveNames(t *testing.T) {
	const lists = `{"version":1,"tables":{%q:[{"name":"id","type":"integer"}]}}`
	for _, c := range []struct {
		engine       config.DatabaseType
		version      int
		folder, name string // in the archive
		db, table    string
	}{
		{config.Postgres, 1, "shop", "a.b.c", "shop", "a.b.c"},
		{config.Postgres, 0, "shop", "x%y.t", "shop", "x%25y.t"},
		{config.Postgres, 1, "a%2Fb", "a%2Eb.c", "a%2Fb", "a%252Eb.c"},
		{config.Postgres, 5, "a%2Fb", "a%2Eb.c", "a/b", "a%2Eb.c"},
		{config.ClickHouse, 4, "a%", "x%.y", "a%", "x%.y"},
		{config.ClickHouse, 5, "a%2Fb", "x%25.y/z", "a/b", "x%25.y/z"},
	} {
		zr := zipWith(t, map[string]string{c.folder + "/" + c.name + ".native": "x", c.folder + "/columns.json": fmt.Sprintf(lists, c.name)})
		if c.version > 0 {
			zr.Comment = formatver.NativeComment(c.version, "", "", false)
		}
		fs := &dumpFiles{engine: c.engine}
		if e := fs.nativeEntriesFromZip(zr); len(e) != 1 || e[0].Database != c.db || e[0].Table != c.table {
			t.Errorf("%+v: got %+v", c, e)
		}
		if cols, _, err := fs.nativeColumnsFromZip(zr); err != nil || cols[tablekey.In(c.db, c.table)] == nil {
			t.Errorf("%+v: got %v, %v", c, cols, err)
		}
	}
}

func TestExtensionRows(t *testing.T) {
	zr := zipWith(t, map[string]string{"shop/columns.json": `{"version":1,"tables":{"cron.job":[]},"extension_rows":{"cron.job":"WHERE mine","cron.run":""}}`})
	_, conditions, err := (&dumpFiles{engine: config.Postgres}).nativeColumnsFromZip(zr)
	if err != nil || len(conditions) != 2 || conditions[tablekey.In("shop", "cron.job")] != "WHERE mine" {
		t.Fatalf("conditions = %v, %v", conditions, err)
	}
	data := &nativeData{extensionRows: conditions, entries: []nativeEntry{
		{Database: "shop", Table: "public.t"}, {Database: "shop", Table: "cron.run"}, {Database: "shop", Table: "cron.job"}}}
	args := &restoreArgs{}
	args.DatabaseType, args.Database = config.Postgres, "copy"
	got := extensionRows(data, args)
	want := []config.ExtensionRows{{Database: "copy", Table: "cron.run"}, {Database: "copy", Table: "cron.job", Condition: "WHERE mine"}}
	if !slices.Equal(got, want) {
		t.Errorf("extensionRows = %v, want %v", got, want)
	}
	cfg := &config.Config{ExtensionRows: got}
	if c, ok := cfg.ExtensionCondition("copy", "cron.run"); !ok || c != "" {
		t.Errorf("a table without a condition: %q, %v", c, ok)
	}
	if _, ok := cfg.ExtensionCondition("copy", "public.t"); ok {
		t.Error("a table of no extension is marked")
	}
}
