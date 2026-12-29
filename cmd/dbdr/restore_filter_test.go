package main

import (
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Issue #27: --include-table and --exclude-table on restore.

func mustFilter(t *testing.T, include, exclude []string) *tablefilter.Filter {
	t.Helper()
	f, err := tablefilter.New(include, exclude)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func entryNames(entries []nativeEntry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Table)
	}
	return strings.Join(out, ",")
}

func TestFilterNativeEntries(t *testing.T) {
	archive := func() []nativeEntry {
		return []nativeEntry{{Database: "shop", Table: "public.orders"}, {Database: "shop", Table: "public.items"}, {Database: "shop", Table: "audit.orders"}}
	}
	got, err := filterNativeEntries(archive(), mustFilter(t, []string{"items"}, nil), config.Postgres, "a.zip", false)
	if err != nil || entryNames(got) != "public.items" {
		t.Errorf("one table of the archive: got %q, %v", entryNames(got), err)
	}
	got, err = filterNativeEntries(archive(), mustFilter(t, []string{"orders"}, []string{"audit.*"}), config.Postgres, "a.zip", false)
	if err != nil || entryNames(got) != "public.orders" {
		t.Errorf("got %q, %v", entryNames(got), err)
	}
	if got, err := filterNativeEntries(archive(), nil, config.Postgres, "a.zip", false); err != nil || len(got) != 3 {
		t.Errorf("no filter: got %d, %v", len(got), err)
	}
	if _, err := filterNativeEntries(archive(), mustFilter(t, []string{"nope"}, nil), config.Postgres, "a.zip", false); err == nil || !strings.Contains(err.Error(), "a.zip") {
		t.Errorf("unmatched include: got %v", err)
	}
	if _, err := filterNativeEntries(archive(), mustFilter(t, nil, []string{"*"}), config.Postgres, "a.zip", false); err == nil {
		t.Error("excluding everything must be an error")
	}
	// ClickHouse has no schemas: a dot is part of the table's name.
	ch := []nativeEntry{{Database: "shop", Table: "a.b"}}
	if got, err := filterNativeEntries(archive(), mustFilter(t, nil, []string{"*"}), config.Postgres, "a.zip", true); err != nil || len(got) != 0 {
		t.Errorf("no table, and large objects: %v %v", got, err)
	}
	if _, err := filterNativeEntries(ch, mustFilter(t, []string{"b"}, nil), config.ClickHouse, "a.zip", false); err == nil {
		t.Error("ClickHouse: b must not match the table a.b")
	}
}

func TestFilterPortableSchema(t *testing.T) {
	db := &schema.Database{Tables: []schema.Table{{Schema: "public", Name: "orders"}, {Name: "items"}}}
	if err := filterPortableSchema(db, mustFilter(t, []string{"public.orders"}, nil), "a.dbschema"); err != nil {
		t.Fatal(err)
	}
	if len(db.Tables) != 1 || db.Tables[0].Name != "orders" {
		t.Errorf("got %+v", db.Tables)
	}
	if err := filterPortableSchema(db, mustFilter(t, []string{"nope"}, nil), "a.dbschema"); err == nil {
		t.Error("unmatched include must be an error")
	}
}

func TestRunRestore_FilterWithSQLSchemaIsRefused(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	schemaFile := writeFile(t, "s.sql", []byte("CREATE DATABASE shop;"))
	err := runRestore([]string{"-un=u", "-hn=host.invalid", "--tls=disable", "-s=" + schemaFile, "--include-table=orders"})
	if err == nil || !strings.Contains(err.Error(), "cannot be applied to a same-engine schema file") {
		t.Fatalf("got %v", err)
	}
}
