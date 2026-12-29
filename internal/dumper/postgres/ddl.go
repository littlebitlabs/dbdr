package postgres

import (
	"fmt"
	"sort"
	"strings"
)

// viewBody strips the trailing statement terminator pg_get_viewdef()
// includes in its own output, since the caller (writeSchema) adds its
// own -- left in place, it would split the CREATE statement into two
// (the second an invalid bare "WITH NO DATA"/fragment).
func viewBody(def string) string {
	return strings.TrimSuffix(strings.TrimSpace(def), ";")
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// createStatement builds the CREATE statement(s) for e. Tables and
// sequences can need more than one statement (CREATE TABLE plus separate
// CREATE INDEX statements; CREATE SEQUENCE plus a setval() to restore its
// current value and an ALTER SEQUENCE OWNED BY), so this returns them
// joined, ready to write out as-is.
func createStatement(e *entity) string {
	switch e.Kind {
	case kindTable:
		return createTableStatement(e)
	case kindView:
		return fmt.Sprintf("CREATE VIEW %s%s AS\n%s", e.qualifiedName(), withOptions(e.Options), viewBody(e.ViewDef))
	case kindMatview:
		return fmt.Sprintf("CREATE MATERIALIZED VIEW %s%s%s AS\n%s\nWITH NO DATA", e.qualifiedName(), using(e.AccessMethod), withOptions(e.Options), viewBody(e.ViewDef))
	case kindSequence:
		return createSequenceStatement(e)
	default:
		return ""
	}
}

// withOptions is the WITH clause for a relation's options. A view's
// matter for security: without security_invoker, a view reads its
// tables with its owner's rights and past their row-level policies.
func withOptions(options []string) string {
	if len(options) == 0 {
		return ""
	}
	return " WITH (" + optionList(options) + ")"
}

func optionList(options []string) string {
	parts := make([]string, len(options))
	for i, o := range options {
		name, value, _ := strings.Cut(o, "=")
		of := ""
		if rest, ok := strings.CutPrefix(name, "toast."); ok {
			of, name = "toast.", rest
		}
		parts[i] = of + quoteIdent(name) + "=" + quoteLiteral(value)
	}
	return strings.Join(parts, ", ")
}

// newerOptions are the storage parameters of a table that came after
// PostgreSQL 12: with one of them in its CREATE TABLE, an older server would
// not make the table. They are about when to vacuum, and no row depends on
// them.
var newerOptions = map[string]bool{
	"autovacuum_vacuum_insert_threshold": true, "autovacuum_vacuum_insert_scale_factor": true, // 13
	"autovacuum_vacuum_max_threshold": true, "vacuum_max_eager_freeze_failure_rate": true, // 18
}

func splitOptions(options []string) (all, newer []string) {
	for _, o := range options {
		name, _, _ := strings.Cut(o, "=")
		if newerOptions[strings.TrimPrefix(name, "toast.")] {
			newer = append(newer, o)
		} else {
			all = append(all, o)
		}
	}
	return all, newer
}

// optional marks a statement that a restore goes on without, with a warning,
// if the server refuses it: one about an object that the restore may not have
// made, and so may not change, or one that an older server does not know and
// that no row and no other object depends on.
func optional(statement string) string { return "-- dbdr:optional\n" + statement }

func using(accessMethod string) string {
	if accessMethod == "" {
		return ""
	}
	return " USING " + quoteIdent(accessMethod)
}

func createTableStatement(e *entity) string {
	var lines []string
	for _, c := range e.Columns {
		if e.PartitionOf != nil {
			// A partition shares its parent's identity sequence, and
			// Postgres refuses to attach a table that has an identity
			// column of its own. The column stays NOT NULL; values
			// inserted through the parent come from the parent's column.
			c.Identity = ""
		}
		lines = append(lines, "    "+columnDDL(c))
	}
	for _, con := range e.Constraints {
		lines = append(lines, fmt.Sprintf("    CONSTRAINT %s %s", quoteIdent(con.Name), con.Def))
	}

	var b strings.Builder
	unlogged := ""
	if e.Unlogged {
		unlogged = "UNLOGGED "
	}
	fmt.Fprintf(&b, "CREATE %sTABLE %s (\n", unlogged, e.qualifiedName())
	b.WriteString(strings.Join(lines, ",\n"))
	b.WriteString("\n)")
	if e.PartitionKey != "" {
		b.WriteString(" PARTITION BY " + e.PartitionKey)
	}
	options, newer := splitOptions(e.Options)
	b.WriteString(using(e.AccessMethod) + withOptions(options))
	for _, o := range newer {
		b.WriteString(";\n" + optional(fmt.Sprintf("ALTER TABLE %s SET (%s)", e.qualifiedName(), optionList([]string{o}))))
	}
	for _, c := range e.Columns {
		if c.NoInherit {
			b.WriteString(";\n" + optional(fmt.Sprintf("ALTER TABLE %s ALTER CONSTRAINT %s NO INHERIT", e.qualifiedName(), quoteIdent(c.NotNullName))))
		}
	}

	if !e.indexesAfterData() {
		for _, idx := range e.IndexDefs {
			b.WriteString(";\n")
			b.WriteString(idx)
		}
	}
	return b.String()
}

// indexStatements returns the CREATE INDEX statements that run after
// the rows are loaded, for tables in the given order (see
// entity.indexesAfterData).
func indexStatements(ordered []*entity) []string {
	var out []string
	for _, e := range ordered {
		if e.indexesAfterData() {
			out = append(out, e.IndexDefs...)
		}
	}
	return out
}

func columnDDL(c column) string {
	parts := []string{quoteIdent(c.Name), c.Type}
	if c.Collation != "" {
		parts = append(parts, "COLLATE", c.Collation)
	}
	switch {
	case c.Generated != "":
		// The value is computed from other columns. Written as a
		// DEFAULT it is refused ("cannot use column reference in
		// DEFAULT expression"), and the table could not be restored
		// (bug 0017).
		parts = append(parts, "GENERATED ALWAYS AS", "("+c.Default+")", c.Generated)
	case c.Identity != "":
		parts = append(parts, "GENERATED", c.Identity, "AS IDENTITY"+identityOptions(c.Sequence))
	case c.Default != "":
		parts = append(parts, "DEFAULT", c.Default)
	}
	switch {
	case c.NotNullName != "":
		// An older server takes the name and forgets it.
		parts = append(parts, "CONSTRAINT", quoteIdent(c.NotNullName), "NOT NULL")
	case c.NotNull:
		parts = append(parts, "NOT NULL")
	}
	return strings.Join(parts, " ")
}

// createSequenceStatement recreates a sequence and restores its current
// counter value via setval (so
// subsequent application inserts don't collide with already-restored
// rows). Re-linking it to its owning column (ALTER SEQUENCE ... OWNED
// BY) is deliberately not done here -- that needs the owning *table* to
// already exist, which is the opposite of the DEFAULT nextval() ordering
// requirement that puts the sequence before its table. See
// ownedByStatement, emitted in its own pass after every table exists.
func createSequenceStatement(e *entity) string {
	cycle := ""
	if e.SeqCycle {
		cycle = " CYCLE"
	}
	if e.SeqCache > 1 {
		cycle = fmt.Sprintf(" CACHE %d", e.SeqCache) + cycle
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE SEQUENCE %s AS %s START WITH %d INCREMENT BY %d MINVALUE %d MAXVALUE %d%s",
		e.qualifiedName(), e.SeqDataType, e.SeqStart, e.SeqIncrement, e.SeqMin, e.SeqMax, cycle)
	if e.Unlogged { // PostgreSQL 15
		b.WriteString(";\n" + optional(fmt.Sprintf("ALTER SEQUENCE %s SET UNLOGGED", e.qualifiedName())))
	}
	if s := setvalStatement(e); s != "" {
		b.WriteString(";\n" + s)
	}
	return b.String()
}

// ownedByStatement returns the ALTER SEQUENCE ... OWNED BY statement for
// a column-owned sequence, meant to be emitted only after its owning
// table has already been created.
func ownedByStatement(e *entity) string {
	return fmt.Sprintf("ALTER SEQUENCE %s OWNED BY %s.%s.%s",
		e.qualifiedName(), quoteIdent(e.SeqOwnerSchema), quoteIdent(e.SeqOwnerTable), quoteIdent(e.SeqOwnerColumn))
}

// attachStatements returns the statements that put every partition back
// under its parent, and every inheritance child back under its parents,
// for entities in the given (dependency) order. They run after every
// table has been created.
//
// A partition is created as a complete table of its own, with its own
// columns, constraints and indexes, and attached afterwards -- not with
// CREATE TABLE ... PARTITION OF. Created that way it would inherit the
// parent's key and indexes, and dbdr would have to work out which of the
// partition's own to leave out; with ATTACH PARTITION, Postgres matches
// the partition's existing constraints and indexes to the parent's.
//
// Because ordered lists a parent before its children, a partition that
// is itself partitioned is attached to its parent before its own
// partitions are attached to it.
func attachStatements(ordered []*entity) []string {
	var out []string
	for _, e := range ordered {
		if e.Kind != kindTable {
			continue
		}
		if e.PartitionOf != nil {
			out = append(out, fmt.Sprintf("ALTER TABLE %s ATTACH PARTITION %s %s",
				e.PartitionOf.qualifiedName(), e.qualifiedName(), e.PartitionBound))
		}
		for _, parent := range e.Inherits {
			out = append(out, fmt.Sprintf("ALTER TABLE %s INHERIT %s", e.qualifiedName(), parent.qualifiedName()))
		}
	}
	return out
}

// generatedKind turns pg_attribute.attgenerated into the keyword that
// closes a GENERATED ALWAYS AS (...) clause.
func generatedKind(attgenerated string) string {
	switch attgenerated {
	case "s":
		return "STORED"
	case "v":
		return "VIRTUAL"
	default:
		return ""
	}
}

// sortedForeignKeys returns e's foreign keys by constraint name.
func sortedForeignKeys(e *entity) []namedDef {
	fks := append([]namedDef(nil), e.ForeignKeys...)
	sort.Slice(fks, func(i, j int) bool { return fks[i].Name < fks[j].Name })
	return fks
}

// notValidStatements returns the statements that add the constraints of
// tables that are not valid, for tables in the given (dependency) order.
// Children come first: PostgreSQL then merges the parent's with theirs,
// and refuses a child's that it has from its parent already.
func notValidStatements(ordered []*entity) []string {
	var out []string
	for i := len(ordered) - 1; i >= 0; i-- {
		for _, c := range ordered[i].NotValid {
			s := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s", ordered[i].qualifiedName(), quoteIdent(c.Name), c.Def)
			if strings.HasPrefix(c.Def, "NOT NULL ") { // PostgreSQL 18
				s = optional(s)
			}
			out = append(out, s)
		}
	}
	return out
}

// foreignKeyStatements returns the statements that add every foreign
// key, for tables in the given order and by constraint name within a
// table. They run after every table has been created and every
// partition attached, so the order of the tables no longer decides
// whether a foreign key can be created (bug 0018).
func foreignKeyStatements(ordered []*entity) []string {
	var out []string
	for _, e := range ordered {
		if e.Kind != kindTable {
			continue
		}
		for _, fk := range sortedForeignKeys(e) {
			out = append(out, fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s", e.qualifiedName(), quoteIdent(fk.Name), fk.Def))
		}
	}
	return out
}

// dropForeignKeyStatements returns the statements that remove the same
// foreign keys from a database that may or may not have them. With
// --add-drop-statement they run before any table is dropped: tables are
// dropped without CASCADE, and a table another one still references
// cannot be dropped.
func dropForeignKeyStatements(ordered []*entity) []string {
	var out []string
	for _, e := range ordered {
		if e.Kind != kindTable {
			continue
		}
		for _, fk := range sortedForeignKeys(e) {
			out = append(out, fmt.Sprintf("ALTER TABLE IF EXISTS %s DROP CONSTRAINT IF EXISTS %s", e.qualifiedName(), quoteIdent(fk.Name)))
		}
	}
	return out
}

// quoteLiteral writes s as a string. One with a backslash is an E string,
// as quote_literal writes it: a plain one would mean something else, and
// could end early, in a session with standard_conforming_strings off.
func quoteLiteral(s string) string {
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// entityLabel is a human-readable label for an entity's comment header.
func entityLabel(e *entity) string {
	switch e.Kind {
	case kindView:
		return "View"
	case kindMatview:
		return "Materialized View"
	case kindSequence:
		return "Sequence"
	default:
		return "Table"
	}
}
