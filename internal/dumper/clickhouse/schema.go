package clickhouse

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// writeDropViewsPreamble drops every View and MaterializedView in entities
// up front, before any table is touched.
//
// Without this, a materialized view left over from a previous load of this
// same dump (or any destination that already has these objects) stays live
// while its dependency-ordered source table is recreated and repopulated
// later in the file. That source table's INSERT statements would fire the
// still-existing MV's trigger, forwarding rows into its target on top of
// the target's own explicitly dumped data -- silently duplicating rows.
// Dropping every view/MV before any data loads at all closes that window
// regardless of what the destination looked like beforehand.
func writeDropViewsPreamble(w io.Writer, database string, entities []*entity) {
	var names []string
	for _, e := range entities {
		if e.Engine == "View" || e.Engine == "MaterializedView" {
			names = append(names, e.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)

	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- Drop existing views/materialized views first so none are left running\n")
	fmt.Fprintf(w, "-- to double-populate their targets while source tables are reloaded below.\n")
	fmt.Fprintf(w, "-- ----------------------------\n")
	for _, name := range names {
		// Views and materialized views are dropped with DROP TABLE (same
		// as writeSchema uses per-entity below) -- ClickHouse doesn't
		// require DROP VIEW for them.
		fmt.Fprintf(w, "DROP TABLE IF EXISTS %s.%s;\n", quoteIdent(database), quoteIdent(name))
	}
	fmt.Fprintln(w)
}

// writeSchema emits the CREATE statement for a single entity, preceded by
// a DROP IF EXISTS only when addDrop is set. Views and materialized views
// are skipped here even when addDrop is set: writeDropViewsPreamble
// already drops every one of them up front, and repeating the same DROP
// again right before the CREATE would just be a no-op duplicate.
//
// A refreshable view gets EMPTY if the file has rows too: it would run as
// soon as it is created, and add to them or replace them (bug 0025).
func writeSchema(w io.Writer, e *entity, cfg *config.Config) error {
	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- %s\n", safe.Line(fmt.Sprintf("%s: %s.%s (%s)", entityLabel(e), e.Database, e.Name, e.Engine)))
	fmt.Fprintf(w, "-- ----------------------------\n")

	isViewOrMV := e.Engine == "View" || e.Engine == "MaterializedView"
	if cfg.AddDropStatement && !isViewOrMV {
		dropKind := "TABLE"
		if e.isDictionary() {
			dropKind = "DICTIONARY"
		}
		fmt.Fprintf(w, "DROP %s IF EXISTS %s.%s;\n", dropKind, quoteIdent(e.Database), quoteIdent(e.Name))
	}

	stmt := strings.TrimSpace(e.CreateQuery)
	stmt = strings.TrimSuffix(stmt, ";")
	if e.Refreshes && !cfg.SchemaOnly {
		stmt, _ = insertEmpty(stmt)
	}
	fmt.Fprintf(w, "%s;\n\n", stmt)

	return nil
}

func entityLabel(e *entity) string {
	switch e.Engine {
	case "View":
		return "View"
	case "MaterializedView":
		return "Materialized View"
	case "Dictionary":
		return "Dictionary"
	case "Distributed":
		return "Distributed Table"
	default:
		return "Table"
	}
}

// quoteIdent writes a name for SQL as the server itself does in
// create_table_query. A backslash is an escape between backticks too, so
// that a name with one that is not escaped is another name, and can end
// the quotes early (bug 0029).
func quoteIdent(name string) string { return quote(name, '`') }

// quote puts s between two quote characters: a name between backticks, a
// string between single quotes. It goes byte by byte, because a name or a
// String need not be UTF-8.
func quote(s string, q byte) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte(q)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if e := strings.IndexByte(escaped, c); e >= 0 {
			b.WriteByte('\\')
			c = escapes[e]
		} else if c == '\\' || c == q {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte(q)
	return b.String()
}

// The characters that the server writes, and reads, as a backslash and a
// letter. clauseReader.quoted undoes them.
const (
	escaped = "\b\f\n\r\t\x00"
	escapes = "bfnrt0"
)
