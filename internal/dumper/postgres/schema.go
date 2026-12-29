package postgres

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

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
			names = append(names, strings.ToUpper(entityLabel(e))+" IF EXISTS "+e.qualifiedName())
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
		fmt.Fprintf(w, "DROP %s CASCADE;\n", name)
	}
	fmt.Fprintln(w)
}
