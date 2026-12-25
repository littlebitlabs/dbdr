package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNilRunRecordsNothing(t *testing.T) {
	var r *Run
	r.StartDatabase("shop")
	r.AddRows("shop", "orders", 5, true)
	r.SetChecksum("shop", "orders", "x")
	r.AddLeftOut("shop", "scratch")
	r.AddFile("a.zip")
	if r.Paths() != nil {
		t.Error("a nil Run must record nothing")
	}
}

func TestRun_RowsAddUpAndInexactSticks(t *testing.T) {
	r := &Run{}
	r.StartDatabase("empty")
	r.AddRows("shop", "orders", 100, true)
	r.AddRows("shop", "orders", 23, true)
	r.AddRows("shop", "events", 7, false)
	r.AddRows("shop", "events", 1, true)
	r.AddRows("shop", "none", 0, true)
	r.AddLeftOut("shop", "scratch")
	r.AddLeftOut("shop")

	if len(r.Databases) != 2 || len(r.Databases[0].Tables) != 0 {
		t.Fatalf("databases: %+v", r.Databases)
	}
	shop := r.Databases[1]
	if got := shop.Tables[0]; got.Rows != 123 || !got.RowsExact {
		t.Errorf("orders: %+v", got)
	}
	if got := shop.Tables[1]; got.Rows != 8 || got.RowsExact {
		t.Errorf("events: %+v, want 8 rows, not exact", got)
	}
	if got := shop.Tables[2]; got.Rows != 0 || !got.RowsExact {
		t.Errorf("an empty table must be listed: %+v", got)
	}
	if len(shop.LeftOut) != 1 {
		t.Errorf("left out: %v", shop.LeftOut)
	}
}

func writeDump(t *testing.T) (dir, manifest string) {
	t.Helper()
	dir = t.TempDir()
	data := filepath.Join(dir, "shop.zip")
	schema := filepath.Join(dir, "shop.sql")
	if err := os.WriteFile(data, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schema, []byte("CREATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Run{DbdrVersion: "v1", Engine: "postgres", Format: "native", Started: time.Unix(1, 0).UTC()}
	r.AddRows("shop", "b", 2, true)
	r.AddRows("shop", "a", 1, true)
	r.AddFile(schema)
	r.AddFile(data)
	manifest = data + ManifestSuffix
	if err := r.Finish(manifest, time.Unix(2, 0).UTC()); err != nil {
		t.Fatal(err)
	}
	return dir, manifest
}

func TestFinishAndLoad(t *testing.T) {
	_, manifest := writeDump(t)
	info, err := os.Stat(manifest)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("manifest: %v, mode %v; want a file private to its owner", err, info.Mode().Perm())
	}
	r, err := Load(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if r.ManifestVersion != ManifestVersion || len(r.Files) != 2 || r.Files[1].Path != "shop.zip" || r.Files[1].Bytes != 10 {
		t.Errorf("loaded: %+v", r)
	}
	if r.Files[1].SHA256 != "84d89877f0d4041efb6bf91a16f0248f2fd573e6af05c19f96bedb9f882f7882" {
		t.Errorf("sha256 of 0123456789: %s", r.Files[1].SHA256)
	}
	if r.Databases[0].Tables[0].Name != "a" {
		t.Error("tables must be sorted by name")
	}
	if p := r.VerifyFiles(manifest); len(p) != 0 {
		t.Errorf("an untouched dump must verify: %v", p)
	}
}

func TestVerifyFiles_ReportsEachKindOfDamage(t *testing.T) {
	for name, tc := range map[string]struct {
		damage func(dir string)
		want   string
	}{
		"missing":   {func(d string) { _ = os.Remove(filepath.Join(d, "shop.zip")) }, "shop.zip: missing"},
		"truncated": {func(d string) { _ = os.WriteFile(filepath.Join(d, "shop.zip"), []byte("01234"), 0o600) }, "shop.zip: truncated: 5 bytes, the manifest says 10"},
		"grown":     {func(d string) { _ = os.WriteFile(filepath.Join(d, "shop.zip"), []byte("0123456789x"), 0o600) }, "shop.zip: changed: 11 bytes"},
		"changed":   {func(d string) { _ = os.WriteFile(filepath.Join(d, "shop.zip"), []byte("0123456780"), 0o600) }, "shop.zip: changed: same size"},
	} {
		dir, manifest := writeDump(t)
		tc.damage(dir)
		r, err := Load(manifest)
		if err != nil {
			t.Fatal(err)
		}
		p := r.VerifyFiles(manifest)
		if len(p) != 1 || !strings.Contains(p[0], tc.want) {
			t.Errorf("%s: got %v, want one problem containing %q", name, p, tc.want)
		}
	}
}

func TestLoad_Refusals(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"not a manifest": `{"Name":"shop"}`,
		"newer":          `{"manifest_version":99,"dbdr_version":"v9"}`,
		"not json":       `nope`,
	} {
		p := filepath.Join(dir, "m.json")
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := Load(p); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
