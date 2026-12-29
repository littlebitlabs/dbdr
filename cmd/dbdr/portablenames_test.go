package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Bug 0021: a portable restore knows which schema a table is of.

// namesCase is a dump on disk; a file is written with version, and its
// name is what comes before the colon.
type namesCase struct {
	version  int
	files    []string       // "d.dbdata: section section"
	schema   []schema.Table // --schema
	manifest []string       // the tables in the manifest, which lists the files
	include  []string
	engine   config.DatabaseType

	want  []string // the tables found in the files to load, as "schema|name"
	class exitcode.Class
	says  []string
}

func (c namesCase) run(t *testing.T) {
	dir := t.TempDir()
	var names []string
	for _, f := range c.files {
		name, sections, _ := strings.Cut(f, ":")
		version := c.version
		if old, ok := strings.CutPrefix(name, "1/"); ok { // of version 1 all the same
			name, version = old, 1
		}
		if err := os.WriteFile(filepath.Join(dir, name), rowsFileOf(t, version, strings.Fields(sections)...), 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	data := filepath.Join(dir, "d.dbdata")
	if c.manifest != nil {
		m := manifestOf("postgres", map[string][]string{"shop": c.manifest}, names...)
		m.FormatVersion = c.version
		putManifest(t, data+".manifest.json", m)
	}
	var db *schema.Database
	if c.schema != nil {
		db = &schema.Database{Name: "shop", FormatVersion: c.version, Tables: c.schema}
	}
	f, err := tablefilter.New(c.include, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := c.engine
	if engine == "" {
		engine = config.Postgres
	}
	df := newDumpFiles(nil)
	defer df.close()
	var got []string
	stderrOf(t, func() {
		if df.rows, err = df.locatePortableData(data, db, f); err != nil {
			return
		}
		if err = df.checkNamesFor(engine, data, db, f); err != nil {
			return
		}
		var in []schema.Table
		in, err = df.portableTables(df.rows, data)
		for _, t := range in {
			got = append(got, t.Schema+"|"+t.Name)
		}
	})
	if c.class != "" {
		if exitcode.Of(err) != c.class {
			t.Fatalf("got %v, class %s, want %s", err, exitcode.Of(err), c.class)
		}
		for _, w := range append(c.says, "Nothing was changed") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error %q does not mention %q", err, w)
			}
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	slices.Sort(c.want)
	if !slices.Equal(got, c.want) {
		t.Errorf("tables %v, want %v", got, c.want)
	}
}

func TestPortableTableNames(t *testing.T) {
	tables := func(names ...string) []schema.Table {
		var out []schema.Table
		for _, n := range names {
			s, name, _ := strings.Cut(n, "|")
			out = append(out, schema.Table{Schema: s, Name: name})
		}
		return out
	}
	twice := tables("audit|t", "public|t")
	for name, c := range map[string]namesCase{
		// Files from before version 3.
		"old, by schema":   {version: 1, files: []string{"d.dbdata: log u", "d_big.dbdata: big"}, schema: tables("audit|log", "public|u", "audit|big"), want: []string{"audit|log", "public|u", "audit|big"}},
		"old, by manifest": {version: 1, files: []string{"d.dbdata: log u", "d_big.dbdata: big"}, manifest: []string{"audit.log", "public.u", "audit.big"}, want: []string{"audit|log", "public|u", "audit|big"}},
		"old, by both":     {version: 1, files: []string{"d.dbdata: log"}, manifest: []string{"audit.log"}, schema: tables("audit|log"), want: []string{"audit|log"}},
		"old, by neither":  {version: 1, files: []string{"d.dbdata: log x.y"}, want: []string{"|log", "|x.y"}},
		"old, dot":         {version: 1, files: []string{"d.dbdata: x.y"}, schema: tables("public|x.y"), want: []string{"public|x.y"}},
		"old, dot in both": {version: 1, files: []string{"d.dbdata: x.y"}, manifest: []string{"a.b.x.y"}, schema: tables("a.b|x.y"), want: []string{"a.b|x.y"}},
		// Without a schema file only a table outside public is in doubt.
		"old, twice":            {version: 1, files: []string{"d.dbdata: t t"}, schema: twice, class: exitcode.Archive, says: []string{"audit.t", "public.t", "new dump"}},
		"old, twice, manifest":  {version: 1, files: []string{"d.dbdata: ", "d_t.dbdata: t"}, manifest: []string{"audit.t", "public.t"}, class: exitcode.Archive, says: []string{"audit.t", "public.t"}},
		"old, twice, one asked": {version: 1, files: []string{"d.dbdata: t t"}, schema: twice, include: []string{"audit.t"}, class: exitcode.Archive, says: []string{"audit.t"}},
		"old, twice, not asked": {version: 1, files: []string{"d.dbdata: t t u"}, schema: append(tables("audit|u"), twice...), include: []string{"u"}, want: []string{"audit|t", "audit|t", "audit|u"}},
		// The data was dumped with --include-table=audit.*: one t in it.
		"old, twice in the schema only": {version: 1, files: []string{"d.dbdata: t"}, manifest: []string{"audit.t"}, schema: tables("public|t", "audit|t"), want: []string{"audit|t"}},

		"new, by schema":     {version: 3, files: []string{"d.dbdata: public.u", "d_audit.t.dbdata: audit.t", "d_public.t.dbdata: public.t"}, schema: append(tables("public|u"), twice...), want: []string{"audit|t", "public|t", "public|u"}},
		"new, by manifest":   {version: 3, files: []string{"d.dbdata: public.x%2Ey", "d_audit.t.dbdata: audit.t", "d_public.p%2Fq.dbdata: public.p%2Fq"}, manifest: []string{"public.x.y", "audit.t", "public.p/q"}, want: []string{"audit|t", "public|x.y", "public|p/q"}},
		"new, by neither":    {version: 3, files: []string{"d.dbdata: a_b.c a.b_c"}, want: []string{"a_b|c", "a|b_c"}},
		"new, dotted schema": {version: 3, files: []string{"d.dbdata: ", "d_a%2Eb.c.dbdata: a%2Eb.c"}, manifest: []string{"a.b.c"}, want: []string{"a.b|c"}},
		// The first is the table y of schema x; so was the table "x.y" named once.
		"new, one name in two versions":        {version: 3, files: []string{"d.dbdata: ", "d_x.y.dbdata: x.y", "d_public.x%2Ey.dbdata: public.x%2Ey"}, schema: tables("public|x.y", "x|y"), want: []string{"public|x.y", "x|y"}},
		"new, not in the schema":               {version: 3, files: []string{"d.dbdata: ", "d_x.y.dbdata: x.y", "d_public.x%2Ey.dbdata: public.x%2Ey"}, schema: tables("public|x.y"), want: []string{"public|x.y"}},
		"new, missing, but another's is there": {version: 3, files: []string{"d.dbdata: ", "d_x.y.dbdata: x.y"}, schema: tables("public|x.y", "x|y"), class: exitcode.Archive, says: []string{"public.x.y (no d_public.x%2Ey.dbdata)"}},
		"new, missing":                         {version: 3, files: []string{"d.dbdata: public.u", "d_public.t.dbdata: public.t"}, schema: append(tables("public|u"), twice...), class: exitcode.Archive, says: []string{"audit.t (no d_audit.t.dbdata)"}},

		"new, schema with a dot first": {version: 3, files: []string{"d.dbdata: ", "d_%2Ea.t.dbdata: %2Ea.t"}, manifest: []string{".a.t"}, want: []string{".a|t"}},
		"files of two dumps":           {version: 3, files: []string{"d.dbdata: ", "d_public.t.dbdata: public.t", "1/d_t.dbdata: t"}, class: exitcode.Archive, says: []string{"two dumps"}},
		// The schema file came from ClickHouse, or was edited.
		"into ClickHouse, a schema without schemas": {version: 1, engine: config.ClickHouse, files: []string{"d.dbdata: t"}, manifest: []string{"public.t"}, schema: tables("|t"), want: []string{"public|t"}},
		"into ClickHouse":                  {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.u"}, schema: tables("audit|t", "public|u"), want: []string{"audit|t", "public|u"}},
		"into ClickHouse, twice":           {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.t"}, schema: twice, class: exitcode.Refused, says: []string{"audit.t", "public.t", "--include-table='audit.*'"}},
		"into ClickHouse, twice, manifest": {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.t"}, manifest: []string{"audit.t", "public.t"}, class: exitcode.Refused, says: []string{"audit.t"}},
		"into ClickHouse, twice, neither":  {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.t"}, class: exitcode.Refused, says: []string{"audit.t"}},
		"into ClickHouse, more data":       {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.t"}, schema: tables("audit|t"), class: exitcode.Refused, says: []string{"audit.t"}},
		"into ClickHouse, one schema":      {version: 3, engine: config.ClickHouse, files: []string{"d.dbdata: audit.t public.t"}, schema: twice, include: []string{"audit.*"}, want: []string{"audit|t", "public|t"}},
	} {
		t.Run(name, c.run)
	}
}

// The schema of version 3 and data of version 1: the schema was dumped
// whole, the data with --include-table=public.*.
func TestPortableSchemaNewerThanData(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "d.dbdata")
	_ = os.WriteFile(data, rowsFile(t, "u"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "d_big.dbdata"), rowsFile(t, "big"), 0o600)
	db := &schema.Database{Name: "shop", FormatVersion: 3, Tables: []schema.Table{{Schema: "public", Name: "u"}, {Schema: "public", Name: "big"}, {Schema: "audit", Name: "log"}}}
	m := manifestOf("postgres", map[string][]string{"shop": {"public.u", "public.big"}}, "d.dbdata", "d_big.dbdata")
	m.FormatVersion = 3
	putManifest(t, data+".manifest.json", m)
	got, err := newDumpFiles(nil).locatePortableData(data, db, nil)
	if err != nil || len(got) != 2 {
		t.Errorf("got %v, %v", got, err)
	}
}

// Two schemas into ClickHouse are refused before the server is connected
// to, with the schema alone, with data, and in a dry run.
func TestRunRestoreSameNameIntoClickHouse(t *testing.T) {
	dir := t.TempDir()
	data, sch := filepath.Join(dir, "d.dbdata"), filepath.Join(dir, "d.dbschema")
	_ = os.WriteFile(data, rowsFileOf(t, 3, "audit.t", "public.t"), 0o600)
	_ = os.WriteFile(sch, []byte(`{"format_version":3,"Name":"shop","Tables":[{"Schema":"audit","Name":"t"},{"Schema":"public","Name":"t"}]}`), 0o600)
	for i, args := range [][]string{{"-s=" + sch}, {"-s=" + sch, "-d=" + data}, {"-d=" + data}, {"-s=" + sch, "-d=" + data, "--dry-run"}} {
		// Nothing listens on this port: a connection would be another class.
		err := runRestore(append([]string{"-e=clickhouse", "-un=u", "-db=shop", "-hn=127.0.0.1", "-pn=1"}, args...))
		if exitcode.Of(err) != exitcode.Refused || !strings.Contains(fmt.Sprint(err), "audit.t and public.t") {
			t.Errorf("%d: %v", i, err)
		}
	}
}

// Dumps written by v0.20.2, which left the schema out of the names.
func TestPortableDumpsOfV0202(t *testing.T) {
	for _, withSchema := range []bool{true, false} {
		load := func(name string) ([]schema.Table, error) {
			sch := ""
			if withSchema {
				sch = "testdata/v0.20.2/" + name + ".dbschema"
			}
			data := "testdata/v0.20.2/" + name + ".dbdata"
			df := newDumpFiles(nil)
			defer df.close()
			if err := df.checkFormatVersions(sch, data, nil, config.Postgres); err != nil {
				return nil, err
			}
			return df.portableTables(df.rows, data)
		}
		in, err := load("shop")
		var got []string
		for _, t := range in {
			got = append(got, t.Schema+"|"+t.Name)
		}
		slices.Sort(got)
		if want := []string{"audit|big", "audit|log", "public|x.y"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("schema %v: %v, %v", withSchema, got, err)
		}
		if _, err := load("twice"); exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), "audit.t and public.t") {
			t.Errorf("schema %v: %v", withSchema, err)
		}
	}
}

// A dump by v0.23.1 does not say what its dates and times could be. All
// that it holds is read, and 9999-12-31, which it wrote as another date,
// is that again (bug 0027).
func TestPortableDumpOfV0231(t *testing.T) {
	const base = "testdata/v0.23.1/shop"
	if err := newDumpFiles(nil).checkFormatVersions(base+".dbschema", base+".dbdata", nil, config.ClickHouse); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(base + ".dbschema")
	if err != nil {
		t.Fatal(err)
	}
	var db schema.Database
	if err := json.Unmarshal(b, &db); err != nil {
		t.Fatal(err)
	}
	if c := db.Tables[0].Columns; c[1].Type.Width != 0 || c[2].Type.Width != 0 || c[3].Type.Elem.Width != 0 {
		t.Errorf("%+v", c)
	}
	f, err := os.Open(base + ".dbdata")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := portable.NewReader(f)
	if v, writer, err := r.Header(); v != 1 || writer != "v0.23.1" || err != nil {
		t.Fatalf("version %d by %s, %v", v, writer, err)
	}
	_, cols, _, err := r.NextTable()
	if err != nil {
		t.Fatal(err)
	}
	at := func(y int, m time.Month, d, h, min, s, ns int) time.Time {
		return time.Date(y, m, d, h, min, s, ns, time.UTC)
	}
	for _, want := range [][]any{
		{int64(1), at(1960, 5, 6, 0, 0, 0, 0), at(1960, 5, 6, 1, 2, 3, 456789000), []any{at(2026, 1, 2, 0, 0, 0, 0)}},
		{int64(2), at(9999, 12, 31, 0, 0, 0, 0), at(2200, 1, 1, 0, 0, 0, 0), nil},
	} {
		if got, _, err := r.NextRow(cols); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got  %v, %v\nwant %v", got, err, want)
		}
	}
}

// The manifest has one version for all databases of a run. A database
// whose values need version 6 has the schemas in its file names, and the
// one beside it has not.
func TestLocateFilesOfWideValues(t *testing.T) {
	for file, m := range map[string]int{"d_public.big.dbdata": 6, "d_big.dbdata": 6} {
		dir := t.TempDir()
		data := filepath.Join(dir, "d.dbdata")
		_ = os.WriteFile(data, rowsFileOf(t, 6, "public.u"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, file), rowsFileOf(t, 6, "public.big"), 0o600)
		db := &schema.Database{Name: "shop", FormatVersion: 6, Tables: []schema.Table{{Schema: "public", Name: "u"}, {Schema: "public", Name: "big"}}}
		run := manifestOf("postgres", map[string][]string{"shop": {"public.u", "public.big"}}, "d.dbdata", file)
		run.FormatVersion = m
		putManifest(t, data+".manifest.json", run)
		got, err := newDumpFiles(nil).locatePortableData(data, db, nil)
		if err != nil || len(got) != 2 {
			t.Errorf("%s: got %v, %v", file, got, err)
		}
	}
}
