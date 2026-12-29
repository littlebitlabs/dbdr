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
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/report"
)

// chainZip writes an archive that holds rows of the tables given.
func chainZip(t *testing.T, path, id, base string, rows []string, layer []increment.Table) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range rows {
		w, _ := zw.Create("db/" + name + ".native")
		_, _ = w.Write([]byte("rows"))
	}
	if base != "" {
		w, _ := zw.Create("db/" + increment.Entry)
		if err := increment.Write(w, layer); err != nil {
			t.Fatal(err)
		}
	}
	_ = zw.SetComment(formatver.NativeComment(formatver.Current, id, base, false))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestRestoreChain(t *testing.T) {
	resetFake(t)
	resetOutcome(t)
	dir := t.TempDir()
	full, one, two := filepath.Join(dir, "full.zip"), filepath.Join(dir, "1.zip"), filepath.Join(dir, "2.zip")
	chainZip(t, full, "f", "", []string{"same", "changed", "dropped"}, nil)
	chainZip(t, one, "i1", "f", []string{"changed"}, []increment.Table{{Name: "same"}, {Name: "changed", Whole: true}, {Name: "dropped"}})
	chainZip(t, two, "i2", "i1", []string{"new"}, []increment.Table{{Name: "same"}, {Name: "changed"}, {Name: "new", Whole: true}})
	args := func(files ...string) []string {
		a := []string{"-e=mysql", "-un=u", "-d=" + files[0]}
		for _, f := range files[1:] {
			a = append(a, "--increment="+f)
		}
		return a
	}
	if err := runRestore(args(full, one, two)); err != nil {
		t.Fatal(err)
	}
	var loads []string
	for _, e := range lastFake.events {
		if l, ok := strings.CutPrefix(e, "load db."); ok {
			loads = append(loads, l)
		}
	}
	if !reflect.DeepEqual(loads, []string{"same", "changed", "new"}) {
		t.Errorf("loaded %v", loads)
	}
	for name, files := range map[string][]string{
		"increment alone": {one}, "missing": {full, two}, "wrong order": {full, two, one}, "twice": {full, one, one}, "full on top": {full, one, full},
	} {
		lastFake = nil
		if err := runRestore(args(files...)); exitcode.Of(err) != exitcode.Refused {
			t.Errorf("%s: %v", name, err)
		}
		if lastFake != nil && lastFake.connected {
			t.Errorf("%s: refused only after connecting", name)
		}
	}
	if err := runRestore(append(args(full, one), "--append")); err == nil {
		t.Error("--append was accepted")
	}
}

func TestStartRecord(t *testing.T) {
	dir := t.TempDir()
	manifest := func(name string, r report.Run) string {
		p := filepath.Join(dir, name+".zip.manifest.json")
		r.Engine, r.Format, r.DumpID = "postgres", "native", "x"
		r.Databases = []report.Database{{Name: "db", Tables: []report.Table{{Name: "t", Fingerprint: "f"}}}}
		if err := r.Finish(p, r.Started); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := manifest("base", report.Run{})
	cfg := func() *config.Config {
		return &config.Config{DatabaseType: config.Postgres, Format: config.FormatNative, Output: filepath.Join(dir, "next"), BaseFile: base}
	}
	rep := &report.Run{}
	c := cfg()
	if err := startRecord(c, rep); err != nil || rep.Base.DumpID != "x" || rep.DumpID == "" || !c.Base.Has("db") {
		t.Fatalf("%v %+v", err, rep)
	}
	c = cfg()
	c.Output = filepath.Join(dir, "base.zip")
	if err := startRecord(c, &report.Run{}); exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "written over") {
		t.Errorf("an increment over its base: %v", err)
	}

	key := filepath.Join(dir, "key")
	// In this order: the cases below use the good key.
	for _, tc := range []struct {
		content string
		ok      bool
	}{{"short", false}, {strings.Repeat("0a", 32) + "\n", true}} {
		if err := os.WriteFile(key, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadFingerprintKey(key); (err == nil) != tc.ok {
			t.Errorf("a key of %d characters: %v", len(tc.content), err)
		}
	}
	c = cfg()
	c.FingerprintKeyFile = key
	if err := startRecord(c, &report.Run{}); exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "another --fingerprint-key") {
		t.Errorf("a base without the key: %v", err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadFingerprintKey(key); err == nil {
		t.Error("a key others can read was accepted")
	}
}
