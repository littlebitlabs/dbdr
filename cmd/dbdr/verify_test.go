package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/report"
)

type fakeProfiler map[string]struct {
	rows int64
	sum  string
	err  error
}

func (f fakeProfiler) ProfileTable(_ context.Context, _ *config.Config, database, table string, checksum bool) (int64, string, error) {
	p, ok := f[database+"."+table]
	if !ok {
		return 0, "", errors.New("no such table")
	}
	if !checksum {
		return p.rows, "", p.err
	}
	return p.rows, p.sum, p.err
}

func TestCompareTables(t *testing.T) {
	run := &report.Run{Engine: "postgres", Databases: []report.Database{{
		Name: "shop",
		Tables: []report.Table{
			{Name: "public.same", Rows: 10, RowsExact: true, Checksum: "c1"},
			{Name: "public.fewer", Rows: 10, RowsExact: true},
			{Name: "public.altered", Rows: 10, RowsExact: true, Checksum: "c2"},
			{Name: "public.gone", Rows: 1, RowsExact: true},
			{Name: "public.loose", Rows: 10, RowsExact: false},
		},
		LeftOut: []string{"scratch (table filter)"},
	}}}
	db := fakeProfiler{
		"copy.public.same":    {rows: 10, sum: "c1"},
		"copy.public.fewer":   {rows: 9},
		"copy.public.altered": {rows: 10, sum: "XX"},
		"copy.public.loose":   {rows: 11},
	}

	var out bytes.Buffer
	n := compareTables(context.Background(), &out, db, &config.Config{}, run, &verifyArgs{Database: "copy"}, true)
	got := out.String()
	if n != 3 {
		t.Errorf("failures = %d, want 3 (fewer rows, altered content, missing table)\n%s", n, got)
	}
	for _, want := range []string{
		"ok   table copy.public.same: 10 rows, checksum as recorded",
		"FAIL table copy.public.fewer: 9 rows, the manifest says 10",
		"FAIL table copy.public.altered: 10 rows as recorded, but the content differs",
		"FAIL table copy.public.gone: no such table",
		"note table copy.public.loose: 11 rows, the manifest says 10",
		"note shop: not in the dump: scratch (table filter)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q\n%s", want, got)
		}
	}

	// --strict: the inexact count is a failure too.
	out.Reset()
	if n := compareTables(context.Background(), &out, db, &config.Config{}, run, &verifyArgs{Database: "copy", Strict: true}, true); n != 4 {
		t.Errorf("--strict: failures = %d, want 4\n%s", n, out.String())
	}

	// Another engine: checksums are not compared, rows still are.
	out.Reset()
	n = compareTables(context.Background(), &out, db, &config.Config{}, run, &verifyArgs{Database: "copy"}, false)
	if n != 2 || !strings.Contains(out.String(), "ok   table copy.public.altered: 10 rows (checksum not compared") {
		t.Errorf("other engine: failures = %d, want 2\n%s", n, out.String())
	}
}

func TestParseVerifyArgs(t *testing.T) {
	for _, args := range [][]string{
		{"d.zip.manifest.json"},
		{"d.zip.manifest.json", "-un=u", "-e=postgres", "--tls=disable", "-db=copy", "--strict"},
		{"-un=u", "--tls=disable", "d.zip.manifest.json"},
	} {
		va, err := parseVerifyArgs(args)
		if err != nil || va.Manifest != "d.zip.manifest.json" {
			t.Errorf("%v: got %+v, %v", args, va, err)
		}
	}
	for _, args := range [][]string{
		{"a.json", "b.json"},
		{"-un=u"},
		{"a.json", "--strict"},
		{"a.json", "-db=copy"},
	} {
		if _, err := parseVerifyArgs(args); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
}
