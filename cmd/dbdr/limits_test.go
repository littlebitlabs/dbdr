package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/jsonentry"
)

// Bug 0037: a file that cannot be right is refused by name, with the exit
// status of an unreadable archive.
func TestRestore_DamagedFiles(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	long := func(open string) string { return open + strings.Repeat("a", jsonentry.Max) }

	// The name of the writer is 2^62 bytes long, says the file.
	if err := os.WriteFile(path("bad.dbdata"), []byte("DBDR\x01\x80\x80\x80\x80\x80\x80\x80\x80\x40"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := func(name, base, entry, content string) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "db/t.native", Method: zip.Store})
		_, _ = w.Write([]byte("rows"))
		w, _ = zw.Create("db/" + entry)
		_, _ = w.Write([]byte(content))
		_ = zw.SetComment(formatver.NativeComment(formatver.Current, name, base, false))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(name), buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	chainZip(t, path("full.zip"), "f", "", []string{"t"}, nil)
	archive("inc.zip", "f", increment.Entry, long(`{"version":1,"tables":[{"name":"`))
	archive("cols.zip", "", config.NativeColumnsEntry, long(`{"version":1,"tables":{"`))

	for name, c := range map[string]struct {
		args []string
		says string
	}{
		"bad.dbdata": {[]string{"-db=db", "-d=" + path("bad.dbdata")}, "64 KiB"},
		"inc.zip":    {[]string{"-d=" + path("full.zip"), "--increment=" + path("inc.zip")}, "increment.json is longer than 64 MiB"},
		"cols.zip":   {[]string{"-d=" + path("cols.zip")}, "columns.json is longer than 64 MiB"},
	} {
		resetFake(t)
		resetOutcome(t)
		err := runRestore(append([]string{"-e=mysql", "-un=u"}, c.args...))
		if err == nil || exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: got %v (class %s), want an archive error with [%s] and the file's name", name, err, exitcode.Of(err), c.says)
		}
	}
}
