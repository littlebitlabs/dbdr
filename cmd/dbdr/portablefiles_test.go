package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Bug 0020: a restore knows which files belong to a portable dump, and
// refuses to start if one is missing.

// rowsFile is a .dbdata file with an empty section for each table.
func rowsFile(t *testing.T, tables ...string) []byte {
	t.Helper()
	return rowsFileOf(t, formatver.Current, tables...)
}

func rowsFileOf(t *testing.T, version int, tables ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := portable.NewWriter(&b)
	w.SetVersion(version)
	for _, n := range tables {
		if err := w.WriteTable(n, []schema.Column{{Name: "id", Type: schema.Type{Kind: schema.KindInt, Width: 64}}}); err != nil {
			t.Fatal(err)
		}
		if err := w.EndTable(); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func manifestOf(engine string, dbs map[string][]string, files ...string) *report.Run {
	r := &report.Run{ManifestVersion: 1, Engine: engine, Format: "portable", Finished: time.Unix(1000, 0)}
	for _, name := range []string{"shop", "shop_eu"} {
		if tables, ok := dbs[name]; ok {
			d := report.Database{Name: name}
			for _, t := range tables {
				d.Tables = append(d.Tables, report.Table{Name: t, Rows: 3000})
			}
			r.Databases = append(r.Databases, d)
		}
	}
	for _, f := range files {
		r.Files = append(r.Files, report.File{Path: f})
	}
	return r
}

func putManifest(t *testing.T, path string, r *report.Run) {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stderrOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out := make(chan string)
	go func() { b, _ := io.ReadAll(r); out <- string(b) }()
	func() {
		defer func() { os.Stderr = old; _ = w.Close() }()
		f()
	}()
	return <-out
}

type locateCase struct {
	files            map[string][]string // file -> tables in it
	manifests        map[string]*report.Run
	data             string
	schema           []string
	include, exclude []string

	want   []string // the files to load
	fail   []string // or what the error names
	stderr string
}

func (c locateCase) run(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for n, tables := range c.files {
		if err := os.WriteFile(filepath.Join(dir, n), rowsFile(t, tables...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for n, m := range c.manifests {
		putManifest(t, filepath.Join(dir, n+".manifest.json"), m)
	}
	var db *schema.Database
	if c.schema != nil {
		db = &schema.Database{Name: "shop"}
		for _, n := range c.schema {
			s, name, ok := strings.Cut(n, ".")
			if !ok {
				s, name = "", n
			}
			db.Tables = append(db.Tables, schema.Table{Schema: s, Name: name})
		}
	}
	f, err := tablefilter.New(c.include, c.exclude)
	if err != nil {
		t.Fatal(err)
	}
	if c.data == "" {
		c.data = "shop.dbdata"
	}
	df := newDumpFiles(nil)
	defer df.close()
	var got []string
	stderr := stderrOf(t, func() { got, err = df.locatePortableData(filepath.Join(dir, c.data), db, f) })
	if !strings.Contains(stderr, c.stderr) || c.stderr == "" && stderr != "" {
		t.Errorf("stderr %q, want %q in it", stderr, c.stderr)
	}
	if c.fail != nil {
		if err == nil {
			t.Fatalf("accepted, with %v", got)
		}
		if exitcode.Of(err) != exitcode.Archive {
			t.Errorf("class %s", exitcode.Of(err))
		}
		for _, w := range append(c.fail, "Nothing was changed") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error %q does not mention %q", err, w)
			}
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		got[i] = filepath.Base(got[i])
	}
	slices.Sort(got)
	slices.Sort(c.want)
	if !slices.Equal(got, c.want) {
		t.Errorf("files %v, want %v", got, c.want)
	}
}

func TestLocatePortableData(t *testing.T) {
	const all = "shop.dbdata shop_orders.dbdata shop_events.dbdata"
	tables := []string{"small", "nothing", "orders", "events"}
	there := func(names string) map[string][]string {
		m := map[string][]string{}
		for _, n := range strings.Fields(names) {
			switch strings.TrimSuffix(n, ".enc") {
			case "shop.dbdata":
				m[n] = []string{"small", "nothing"}
			case "shop_orders.dbdata":
				m[n] = []string{"orders"}
			case "shop_events.dbdata":
				m[n] = []string{"events"}
			default:
				m[n] = []string{"other"}
			}
		}
		return m
	}
	ch := func(files string) map[string]*report.Run {
		return map[string]*report.Run{"shop.dbdata": manifestOf("clickhouse", map[string][]string{"shop": tables}, strings.Fields(files)...)}
	}
	enc := func(s string) string { return strings.ReplaceAll(s, ".dbdata", ".dbdata.enc") }

	for name, c := range map[string]locateCase{
		"manifest: all":              {files: there(all), manifests: ch(all), want: strings.Fields(all)},
		"manifest: own missing":      {files: there("shop.dbdata shop_events.dbdata"), manifests: ch(all), fail: []string{"1 file(s)", "shop_orders.dbdata (orders, 3000 rows)", "manifest.json"}},
		"manifest: grouped missing":  {files: there("shop_orders.dbdata shop_events.dbdata"), manifests: ch(all), fail: []string{"shop.dbdata (small, 3000 rows, nothing, 3000 rows)"}},
		"manifest: two missing":      {files: there("shop.dbdata"), manifests: ch(all), fail: []string{"2 file(s)", "shop_orders.dbdata", "shop_events.dbdata"}},
		"manifest: every one gone":   {manifests: ch(all), fail: []string{"3 file(s)"}},
		"manifest: excluded":         {files: there("shop.dbdata shop_events.dbdata"), manifests: ch(all), exclude: []string{"orders"}, want: []string{"shop.dbdata", "shop_events.dbdata"}},
		"manifest: another included": {files: there("shop_events.dbdata"), manifests: ch(all), include: []string{"events"}, want: []string{"shop_events.dbdata"}},
		"manifest: it is included":   {files: there("shop.dbdata shop_events.dbdata"), manifests: ch(all), include: []string{"orders"}, fail: []string{"shop_orders.dbdata"}},
		"manifest, schema":           {files: there(all), manifests: ch(all), schema: tables, want: strings.Fields(all)},
		"manifest, schema: missing":  {files: there("shop.dbdata shop_events.dbdata"), manifests: ch(all), schema: tables, fail: []string{"shop_orders.dbdata"}},
		// The schema has a table the data was dumped without.
		"manifest, schema: left out": {files: there(all), manifests: ch(all), schema: append([]string{"audit"}, tables...), want: strings.Fields(all)},
		"manifest: leftover": {files: there(all), manifests: ch("shop.dbdata shop_events.dbdata"), want: []string{"shop.dbdata", "shop_events.dbdata"},
			stderr: "shop_orders.dbdata is not part of this dump"},
		"manifest, schema: leftover": {files: there(all), manifests: ch("shop.dbdata shop_events.dbdata"), schema: tables, want: []string{"shop.dbdata", "shop_events.dbdata"},
			stderr: "shop_orders.dbdata is not part of this dump"},
		"manifest: a neighbour": {files: there(all + " shop_eu.dbdata"), manifests: ch(all), want: strings.Fields(all), stderr: "shop_eu.dbdata is not part of this dump"},
		"manifest: leftover grouped file": {files: there(all), manifests: map[string]*report.Run{"shop.dbdata": manifestOf("clickhouse", map[string][]string{"shop": {"orders", "events"}}, "shop_orders.dbdata", "shop_events.dbdata")},
			want: []string{"shop_orders.dbdata", "shop_events.dbdata"}, stderr: "shop.dbdata is not part of this dump"},
		"manifest: postgres names": {files: there(all), manifests: map[string]*report.Run{"shop.dbdata": manifestOf("postgres", map[string][]string{"shop": {"public.small", "public.orders", "public.events"}}, strings.Fields(all)...)},
			schema: []string{"public.small", "public.orders", "public.events"}, want: strings.Fields(all)},
		"manifest: postgres missing": {files: there("shop.dbdata shop_events.dbdata"), manifests: map[string]*report.Run{"shop.dbdata": manifestOf("postgres", map[string][]string{"shop": {"public.small", "public.orders", "public.events"}}, strings.Fields(all)...)},
			fail: []string{"shop_orders.dbdata (public.orders, 3000 rows)"}},
		"manifest: postgres excluded": {files: there("shop.dbdata shop_events.dbdata"), manifests: map[string]*report.Run{"shop.dbdata": manifestOf("postgres", map[string][]string{"shop": {"public.small", "public.orders", "public.events"}}, strings.Fields(all)...)},
			exclude: []string{"public.orders"}, want: []string{"shop.dbdata", "shop_events.dbdata"}},
		"manifest: renamed files": {files: map[string][]string{"copy.dbdata": {"small"}, "copy_orders.dbdata": {"orders"}}, manifests: map[string]*report.Run{"copy.dbdata": ch(all)["shop.dbdata"]},
			data: "copy.dbdata", fail: []string{"not a name a file of copy.dbdata has"}},

		"encrypted: all":     {files: there(enc(all)), manifests: ch(enc(all)), data: "shop.dbdata.enc", want: strings.Fields(enc(all))},
		"encrypted: missing": {files: there(enc("shop.dbdata shop_events.dbdata") + " shop_orders.dbdata"), manifests: ch(enc(all)), data: "shop.dbdata.enc", fail: []string{"shop_orders.dbdata.enc"}},
		"decrypted: all":     {files: there(all), manifests: ch(enc(all)), want: strings.Fields(all)},
		"decrypted: missing": {files: there("shop.dbdata shop_events.dbdata"), manifests: ch(enc(all)), fail: []string{"shop_orders.dbdata"}},

		"schema: all":              {files: there(all), schema: tables, want: strings.Fields(all)},
		"schema: own missing":      {files: there("shop.dbdata shop_events.dbdata"), schema: tables, fail: []string{"1 table(s)", "orders (no shop_orders.dbdata)", "--data alone"}},
		"schema: grouped missing":  {files: there("shop_orders.dbdata shop_events.dbdata"), schema: tables, fail: []string{"2 table(s)", "small", "nothing", "shop.dbdata is missing"}},
		"schema: two missing":      {files: there("shop.dbdata"), schema: tables, fail: []string{"orders", "events"}},
		"schema: every one gone":   {schema: tables, fail: []string{"4 table(s)"}},
		"schema: excluded":         {files: there("shop.dbdata shop_events.dbdata"), schema: tables, exclude: []string{"orders"}, want: []string{"shop.dbdata", "shop_events.dbdata"}},
		"schema: another included": {files: there("shop_events.dbdata"), schema: tables, include: []string{"events"}, want: []string{"shop_events.dbdata"}},
		"schema: in both":          {files: map[string][]string{"shop.dbdata": {"orders"}, "shop_orders.dbdata": {"orders"}}, schema: []string{"orders"}, fail: []string{"table orders is in", "no manifest"}},
		"schema: encrypted name":   {files: there(enc("shop.dbdata shop_events.dbdata")), data: "shop.dbdata.enc", schema: tables, fail: []string{"no shop_orders.dbdata.enc"}},

		"neither":          {files: there("shop.dbdata shop_events.dbdata"), want: []string{"shop.dbdata", "shop_events.dbdata"}, stderr: "cannot tell whether every file"},
		"neither: nothing": {fail: []string{"no portable data file"}},
		"another format's": {files: there("shop.dbdata"), manifests: map[string]*report.Run{"shop.dbdata": {ManifestVersion: 1, Format: "sql"}}, want: []string{"shop.dbdata"}, stderr: "cannot tell"},
	} {
		t.Run(name, c.run)
	}
}

// Bug 0024: however --data is written, each file is loaded once, and it
// is the one in that directory.
func TestLocatePortableDataOnce(t *testing.T) {
	top := t.TempDir()
	// Directories that a[1] and b* would match as patterns, and one that
	// link/.. is not, if it is shortened as text.
	for _, d := range []string{"dump", "a[1]", "a1", "b*", "bb", "far/away"} {
		if runtime.GOOS == "windows" && d == "b*" {
			continue
		}
		dir := filepath.Join(top, d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, ext := range []string{"", ".enc"} {
			for _, n := range []string{"shop", "shop_orders"} {
				if err := os.WriteFile(filepath.Join(dir, n+".dbdata"+ext), rowsFile(t, "x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	paths := []string{"dump/", "./dump/", "dump//", "dump/../dump/", top + "/dump/", top + "//dump/", "a[1]/", "./a[1]/"}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(top, "far", "away"), filepath.Join(top, "link")); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "b*/", "link/", "link/../away/")
	}
	t.Chdir(top)
	for _, ext := range []string{"", ".enc"} {
		m := manifestOf("clickhouse", map[string][]string{"shop": {"small", "orders"}}, "shop.dbdata"+ext, "shop_orders.dbdata"+ext)
		for _, path := range paths {
			for _, withManifest := range []bool{true, false} {
				_ = os.Remove(path + "shop.dbdata.manifest.json")
				if withManifest {
					putManifest(t, path+"shop.dbdata.manifest.json", m)
				}
				var got []string
				var err error
				stderrOf(t, func() { got, err = newDumpFiles(nil).locatePortableData(path+"shop.dbdata"+ext, nil, nil) })
				if want := []string{path + "shop.dbdata" + ext, path + "shop_orders.dbdata" + ext}; err != nil || !slices.Equal(got, want) {
					t.Errorf("%sshop.dbdata%s, manifest %v: %v, %v", path, ext, withManifest, got, err)
				}
			}
		}
	}
}

// One run of two databases: one manifest, named after --output.
func TestLocatePortableDataOfSeveralDatabases(t *testing.T) {
	names := "d_shop.dbdata d_shop_orders.dbdata d_shop_eu.dbdata d_shop_eu_orders.dbdata"
	m := func() map[string]*report.Run {
		return map[string]*report.Run{"d.dbdata": manifestOf("clickhouse", map[string][]string{"shop": {"small", "orders"}, "shop_eu": {"small", "orders"}}, strings.Fields(names)...)}
	}
	files := func(without string) map[string][]string {
		out := map[string][]string{}
		for _, n := range strings.Fields(names) {
			if n != without {
				out[n] = []string{"x"}
			}
		}
		return out
	}
	both := m()
	old := manifestOf("clickhouse", map[string][]string{"shop": {"small", "orders"}}, "d_shop.dbdata")
	old.Finished = time.Unix(500, 0)
	both["d_shop.dbdata"] = old

	for name, c := range map[string]locateCase{
		"the first":         {files: files(""), manifests: m(), data: "d_shop.dbdata", want: []string{"d_shop.dbdata", "d_shop_orders.dbdata"}},
		"the second":        {files: files(""), manifests: m(), data: "d_shop_eu.dbdata", want: []string{"d_shop_eu.dbdata", "d_shop_eu_orders.dbdata"}},
		"missing":           {files: files("d_shop_orders.dbdata"), manifests: m(), data: "d_shop.dbdata", fail: []string{"d_shop_orders.dbdata"}},
		"missing elsewhere": {files: files("d_shop_eu_orders.dbdata"), manifests: m(), data: "d_shop.dbdata", want: []string{"d_shop.dbdata", "d_shop_orders.dbdata"}},
		"the run's name":    {files: files(""), manifests: m(), data: "d.dbdata", fail: []string{"2 databases", "d_shop.dbdata, d_shop_eu.dbdata"}},
		// A dump of shop alone was here before.
		"an older manifest": {files: files(""), manifests: both, data: "d_shop.dbdata", want: []string{"d_shop.dbdata", "d_shop_orders.dbdata"}},
	} {
		t.Run(name, c.run)
	}
}

func TestLocatePortableDataUnreadableManifest(t *testing.T) {
	for name, content := range map[string]string{
		"damaged": `{"manifest_version": 1, "data`,
		"newer":   `{"manifest_version": 99, "dbdr_version": "v9.9.9"}`,
	} {
		dir := t.TempDir()
		data := filepath.Join(dir, "shop.dbdata")
		_ = os.WriteFile(data, rowsFile(t, "small"), 0o600)
		_ = os.WriteFile(data+".manifest.json", []byte(content), 0o600)
		_, err := newDumpFiles(nil).locatePortableData(data, nil, nil)
		if exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), "without this check") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The refusal comes before the server is connected to, in a dry run too.
func TestRunRestoreMissingPortableFile(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "shop.dbdata")
	_ = os.WriteFile(data, rowsFile(t, "small"), 0o600)
	putManifest(t, data+".manifest.json", manifestOf("clickhouse", map[string][]string{"shop": {"small", "orders"}}, "shop.dbdata", "shop_orders.dbdata"))
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		resetFake(t)
		err := runRestore(append([]string{"-e=mysql", "-un=u", "-db=shop", "-d=" + data}, extra...))
		if exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), "shop_orders.dbdata") {
			t.Errorf("%v: %v", extra, err)
		}
		if lastFake != nil && lastFake.connected {
			t.Errorf("%v: the server was connected to", extra)
		}
	}
}
