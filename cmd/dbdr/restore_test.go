package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
)

func TestReadSQLStatements(t *testing.T) {
	content := `-- dbdr: ClickHouse dump of database "shop"
-- generated: 2026-07-12T00:00:00Z

CREATE DATABASE IF NOT EXISTS shop;

-- ----------------------------
-- Table: shop.customers (MergeTree)
-- ----------------------------
CREATE TABLE shop.customers (id UInt32) ENGINE = MergeTree ORDER BY id;
`
	dir := t.TempDir()
	path := filepath.Join(dir, "schema.sql")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := newDumpFiles(nil).readSQLFile(path, config.ClickHouse)
	if err != nil {
		t.Fatalf("readSQLFile: %v", err)
	}
	stmts := f.texts()
	want := []string{
		"CREATE DATABASE IF NOT EXISTS shop",
		"CREATE TABLE shop.customers (id UInt32) ENGINE = MergeTree ORDER BY id",
	}
	if !reflect.DeepEqual(stmts, want) {
		t.Errorf("got %#v, want %#v", stmts, want)
	}
}

func TestNativeEntriesFromZip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "dump.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range []string{"shop/customers.native", "shop/orders.native", "billing/invoices.native"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	// a stray non-.native entry and a directory entry must both be ignored
	if _, err := zw.Create("shop/notes.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Create("empty-dir/"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	entries := (&dumpFiles{}).nativeEntriesFromZip(&zr.Reader)

	type pair struct{ db, table string }
	var got []pair
	for _, e := range entries {
		got = append(got, pair{e.Database, e.Table})
	}
	sort.Slice(got, func(i, j int) bool {
		if got[i].db != got[j].db {
			return got[i].db < got[j].db
		}
		return got[i].table < got[j].table
	})

	want := []pair{
		{"billing", "invoices"},
		{"shop", "customers"},
		{"shop", "orders"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}
