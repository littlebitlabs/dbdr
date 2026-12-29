package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/formatver"
)

// Issue #33: restore asks every file for its format version before it
// connects to anything, and refuses a version it does not know.

func writeZip(t *testing.T, comment string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dump.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	if comment != "" {
		if err := zw.SetComment(comment); err != nil {
			t.Fatal(err)
		}
	}
	w, _ := zw.Create("shop/orders.native")
	_, _ = w.Write([]byte("rows"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	return path
}

func writeFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckFormatVersions_Accepts(t *testing.T) {
	for name, tc := range map[string]struct{ schema, data string }{
		"native, current":       {"", writeZip(t, formatver.NativeComment(formatver.Current, "", "", false))},
		"native, unversioned":   {"", writeZip(t, "")},
		"portable, unversioned": {writeFile(t, "a.dbschema", []byte(`{"Name":"shop","Tables":[]}`)), writeFile(t, "a.dbdata", []byte{0})},
		"portable, current": {writeFile(t, "b.dbschema", []byte(`{"format_version":1,"dbdr_version":"v0.13.1","Name":"shop","Tables":[]}`)),
			writeFile(t, "b.dbdata", append([]byte("DBDR"), 1, 2, 'v', '1', 0))},
		"sql schema only": {writeFile(t, "s.sql", []byte("CREATE DATABASE x;")), ""},
	} {
		if err := newDumpFiles(nil).checkFormatVersions(tc.schema, tc.data, nil, config.ClickHouse); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckFormatVersions_RefusesNewer(t *testing.T) {
	for name, tc := range map[string]struct{ schema, data string }{
		"native":   {"", writeZip(t, `{"format":"dbdr-native","format_version":99,"dbdr_version":"v9.9.9"}`)},
		"dbschema": {writeFile(t, "a.dbschema", []byte(`{"format_version":99,"dbdr_version":"v9.9.9","Name":"shop","Tables":[]}`)), ""},
		"dbdata":   {"", writeFile(t, "a.dbdata", append([]byte("DBDR"), 99, 6, 'v', '9', '.', '9', '.', '9', 0))},
	} {
		err := newDumpFiles(nil).checkFormatVersions(tc.schema, tc.data, nil, config.ClickHouse)
		if err == nil {
			t.Errorf("%s: a file of format version 99 was accepted", name)
			continue
		}
		for _, want := range []string{"format version 99", "v9.9.9", "Nothing was changed"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: message %q does not mention %q", name, err, want)
			}
		}
	}
}

// The refusal comes before the server is connected to: these arguments
// name a server that does not exist, and the error is the version's.
func TestRunRestore_NewerFileRefusedBeforeConnecting(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	data := writeZip(t, `{"format":"dbdr-native","format_version":99,"dbdr_version":"v9.9.9"}`)
	err := runRestore([]string{"-un=u", "-hn=host.invalid", "--tls=disable", "-d=" + data})
	if err == nil || !strings.Contains(err.Error(), "format version 99") {
		t.Fatalf("got %v, want the format version refusal", err)
	}
}
