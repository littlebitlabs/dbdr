package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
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
	got, err := nativeColumnsFromZip(zr)
	want := map[string][]config.Column{"shop/public.t": {{Name: "id", Type: "integer"}, {Name: "note", Type: "text"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	// The column list is not taken for a table.
	if e := nativeEntriesFromZip(zr); len(e) != 1 || e[0].Table != "public.t" {
		t.Errorf("entries: %v", e)
	}

	if got, err := nativeColumnsFromZip(zipWith(t, map[string]string{"shop/t.native": "x"})); err != nil || len(got) != 0 {
		t.Errorf("an archive with no list: %v, %v", got, err)
	}
	if _, err := nativeColumnsFromZip(zipWith(t, map[string]string{"shop/columns.json": `{"version":2}`})); err == nil || !strings.Contains(err.Error(), "newer dbdr") {
		t.Errorf("a list of a later version is refused: %v", err)
	}
	if _, err := nativeColumnsFromZip(zipWith(t, map[string]string{"shop/columns.json": `{`})); err == nil {
		t.Errorf("a damaged list is refused")
	}
}

func TestRolesError(t *testing.T) {
	if err := rolesError("s.sql", nil, nil); err != nil {
		t.Errorf("no problem, no error: %v", err)
	}
	err := rolesError("s.sql", []string{"app"}, []string{"ops"})
	if exitcode.Of(err) != exitcode.Refused {
		t.Errorf("class: %v", exitcode.Of(err))
	}
	for _, want := range []string{"no role app", "member of ops", "--no-owner", "--no-privileges", "Nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message lacks %q: %v", want, err)
		}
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
