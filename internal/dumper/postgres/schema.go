package postgres

import (
	"fmt"
	"io"
	"sort"
)

// writeSchemaCreates emits CREATE SCHEMA IF NOT EXISTS for every distinct
// non-public schema referenced by entities. Postgres's namespace layer
// (database.schema.table) has no ClickHouse equivalent -- CH is just
// database.table -- so unlike every table/view/sequence CREATE here,
// which are schema-qualified names assuming the schema already exists,
// the schema itself has to be created explicitly first. "public" is
// never emitted since every Postgres database already has it.
func writeSchemaCreates(w io.Writer, entities []*entity) {
	seen := map[string]bool{"public": true}
	var schemas []string
	for _, e := range entities {
		if !seen[e.Schema] {
			seen[e.Schema] = true
			schemas = append(schemas, e.Schema)
		}
	}
	if len(schemas) == 0 {
		return
	}
	sort.Strings(schemas)

	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- Schemas\n")
	fmt.Fprintf(w, "-- ----------------------------\n")
	for _, s := range schemas {
		fmt.Fprintf(w, "CREATE SCHEMA IF NOT EXISTS %s;\n", quoteIdent(s))
	}
	fmt.Fprintln(w)
}

// writeDropPreamble drops every view and materialized view in entities up
// front, before any table is touched -- same rationale as ClickHouse's
// writeDropViewsPreamble: a view/matview left over from a previous load
// shouldn't be able to interact with data being reloaded below it. Tables
// aren't included here since their own CREATE (with DROP if addDrop is
// set) handles them individually, in dependency order.
//
// The foreign keys of those tables are dropped here too. A table is
// dropped without CASCADE, so one that another table still references
// could not be dropped, and a schema file could not be applied twice.
func writeDropPreamble(w io.Writer, entities []*entity) {
	if drops := dropForeignKeyStatements(entities); len(drops) > 0 {
		fmt.Fprintf(w, "-- ----------------------------\n")
		fmt.Fprintf(w, "-- Drop existing foreign keys first, so the tables below can be dropped\n")
		fmt.Fprintf(w, "-- ----------------------------\n")
		for _, stmt := range drops {
			fmt.Fprintf(w, "%s;\n", stmt)
		}
		fmt.Fprintln(w)
	}

	var names []string
	for _, e := range entities {
		if e.Kind == kindView || e.Kind == kindMatview {
			names = append(names, e.qualifiedName())
		}
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)

	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- Drop existing views/materialized views first so none are left around\n")
	fmt.Fprintf(w, "-- to conflict with the schema being (re)created below.\n")
	fmt.Fprintf(w, "-- ----------------------------\n")
	for _, name := range names {
		fmt.Fprintf(w, "DROP VIEW IF EXISTS %s CASCADE;\n", name)
	}
	fmt.Fprintln(w)
}

// writeSchema emits the CREATE statement(s) for a single entity, preceded
// by a DROP IF EXISTS only when addDrop is set. Views/matviews are
// skipped here even when addDrop is set -- writeDropPreamble already
// dropped every one of them up front.
func writeSchema(w io.Writer, e *entity, addDrop bool) error {
	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- %s: %s\n", entityLabel(e), e.qualifiedName())
	fmt.Fprintf(w, "-- ----------------------------\n")

	isViewOrMatview := e.Kind == kindView || e.Kind == kindMatview
	if addDrop && !isViewOrMatview {
		dropKind := "TABLE"
		if e.Kind == kindSequence {
			dropKind = "SEQUENCE"
		}
		fmt.Fprintf(w, "DROP %s IF EXISTS %s;\n", dropKind, e.qualifiedName())
	}

	fmt.Fprintf(w, "%s;\n\n", createStatement(e))
	return nil
}
