package postgres

import "github.com/littlebitlabs/dbdr/internal/tablekey"

// entityKind identifies what kind of catalog object an entity represents.
// Phase 1 covers ordinary/partitioned tables, views, materialized views,
// and column-owned sequences (for identity/serial defaults) -- foreign
// tables and standalone (unowned) sequences aren't handled yet.
type entityKind string

const (
	kindTable    entityKind = "table"
	kindView     entityKind = "view"
	kindMatview  entityKind = "matview"
	kindSequence entityKind = "sequence"
)

// namedDef is a named constraint or similar SQL clause pair.
type namedDef struct {
	Name string
	Def  string
}

// column is one column of a table, enough to reconstruct its DDL.
type column struct {
	Name    string
	Type    string // format_type() result, e.g. "integer", "character varying(64)"
	NotNull bool
	Default string // pg_get_expr() result; "" if the column has no default

	// Not part of what a row is made of, so not of the shape an increment
	// compares (see shape).
	Collation string `json:"-"` // in SQL; "" if it is the type's own
	// PostgreSQL 18: the name of the NOT NULL constraint, if it is not the one
	// a new column has or if NoInherit is set, for which it is needed.
	NotNullName string  `json:"-"`
	NoInherit   bool    `json:"-"`
	Sequence    *entity `json:"-"` // an identity column's sequence
	Comment     string  // col_description() result; "" if the column has no comment

	// Identity is "ALWAYS", "BY DEFAULT", or "" (not an identity column;
	// a plain nextval() default, if any, is in Default instead). Mirrors
	// pg_attribute.attidentity's 'a'/'d'/'' values.
	Identity string

	// Generated is "STORED", "VIRTUAL", or "" (not a generated column).
	// Mirrors pg_attribute.attgenerated's 's'/'v'/'' values. For such a
	// column Default holds the generation expression, not a default.
	Generated string
}

// entity is one dumpable object in a Postgres database: a table, view,
// materialized view, or column-owned sequence.
type entity struct {
	Schema string
	Name   string
	Kind   entityKind

	// membership is of a table, view or sequence that an extension makes.
	membership

	Columns []column // tables only

	// Options is pg_class.reloptions, "name=value" each: a table's
	// storage parameters, a view's security_invoker, security_barrier
	// and check_option.
	Options []string

	Unlogged     bool   // tables and sequences: not in the write-ahead log
	AccessMethod string // of an extension; "" for heap
	OfType       string // the composite type a typed table is made from, in SQL

	ViewDef string // views/matviews only: pg_get_viewdef() body

	// Constraints holds PRIMARY KEY/UNIQUE/EXCLUDE/CHECK constraints, name plus
	// clause (from pg_get_constraintdef()), ready to append inside the
	// CREATE TABLE's column list as "CONSTRAINT name clause".
	Constraints []namedDef

	// NotValid holds the constraints that the server has not checked for
	// the rows the table already had. Rows may break them, so they are
	// added once the rows are loaded (bug 0028).
	NotValid []namedDef

	// ForeignKeys holds the FOREIGN KEY constraints, in the same form.
	// They are not written inside CREATE TABLE: each is added with ALTER
	// TABLE after every table exists, so tables whose foreign keys form
	// a cycle can be created (bug 0018). A foreign key a partition has
	// only because its parent has it is not listed; adding the parent's
	// creates it.
	ForeignKeys []namedDef

	// IndexDefs holds CREATE INDEX statements (from pg_get_indexdef()) for
	// indexes not already implied by a constraint above.
	IndexDefs []string

	// Sequence details (Kind == kindSequence only), from pg_sequences.
	SeqDataType    string
	SeqStart       int64
	SeqMin         int64
	SeqMax         int64
	SeqIncrement   int64
	SeqCycle       bool
	SeqLastValue   int64
	SeqOwnerSchema string // table that owns this sequence, for the ALTER SEQUENCE OWNED BY clause
	SeqOwnerTable  string
	SeqOwnerColumn string

	SeqCache       int64
	SeqIdentity    bool // the owner is an identity column
	SeqNeverCalled bool // the next nextval() returns SeqLastValue itself
	SeqUnread      bool // where it stands is not known (see introspectSequences)
	seqReadable    bool

	// PrimaryKey is the ordered PK column list, or the first usable unique
	// index's columns if there's no PK. Used as the chunking key for
	// --format=native; empty means "no usable key, fetch unchunked".
	PrimaryKey []string

	// PartitionKey is the partitioning clause of a partitioned table, as
	// pg_get_partkeydef() gives it (e.g. "RANGE (ts)"); "" for a table
	// that is not partitioned. A partitioned table stores no rows itself.
	PartitionKey string

	// PartitionOf is the table this one is a partition of, and
	// PartitionBound its bound as pg_get_expr(relpartbound) gives it
	// ("FOR VALUES FROM (...) TO (...)", or "DEFAULT"). nil for a table
	// that is not a partition. A partition can itself be partitioned.
	PartitionOf    *relRef
	PartitionBound string

	// Inherits lists the tables this one inherits from in the older,
	// non-partition sense (CREATE TABLE ... INHERITS), in order.
	Inherits []relRef

	// dependsOn holds the qualified names (see key()) of entities that
	// must be created before this one.
	dependsOn map[string]struct{}

	// createDeps is dependsOn without the tables this one's foreign
	// keys reference. Foreign keys are added after every table exists,
	// so they do not decide the order tables are created in.
	createDeps map[string]struct{}
}

// key identifies this entity among those of its database, wherever one
// is looked up or named: see package tablekey.
func (e *entity) key() string { return tablekey.Postgres(e.Schema, e.Name) }

// plainName is what a table pattern is matched against, and what a
// person reads.
func (e *entity) plainName() string { return e.Schema + "." + e.Name }

// qualifiedName is this entity's name as it should appear in emitted SQL.
func (e *entity) qualifiedName() string {
	return quoteIdent(e.Schema) + "." + quoteIdent(e.Name)
}

func (e *entity) addDependency(key string) {
	if key == "" || key == e.key() {
		return
	}
	if e.dependsOn == nil {
		e.dependsOn = map[string]struct{}{}
	}
	e.dependsOn[key] = struct{}{}
}

// standalone reports whether e is a sequence no column owns.
func (e *entity) standalone() bool {
	return e.Kind == kindSequence && e.SeqOwnerTable == ""
}

// indexesAfterData reports whether e's indexes are created after its
// rows are loaded, which is faster than keeping them up to date row by
// row. Primary keys and unique constraints are not indexes in this
// sense; they are part of CREATE TABLE.
//
// A partitioned table and a partition keep their indexes with the
// table: ATTACH PARTITION pairs a partition's indexes with its
// parent's, and that needs both to exist when it runs.
func (e *entity) indexesAfterData() bool {
	return e.Kind == kindTable && e.PartitionOf == nil && e.PartitionKey == ""
}

// isPartitioned reports whether e is a partitioned table: one that only
// routes rows to its partitions and stores none itself.
func (e *entity) isPartitioned() bool {
	return e.Kind == kindTable && e.PartitionKey != ""
}

// dataSource is what a data query reads e's rows FROM.
//
// An ordinary table is read with ONLY, so that a table other tables
// inherit from yields its own rows and not theirs as well: those are
// dumped under the children, and without ONLY every such row was dumped
// twice (bug 0016). A partitioned table has no rows of its own, so the
// one path that reads it (the portable format, which carries it as a
// single table) reads it whole.
func (e *entity) dataSource() string {
	if e.isPartitioned() {
		return e.qualifiedName()
	}
	// Of an extension's table, the rows that are a user's.
	return rowsWhere(e.Schema, e.Name, e.Condition)
}

// hasData reports whether this entity's data should be extracted for
// --format=native. Views have no storage; materialized views physically
// store data but reject COPY (only REFRESH MATERIALIZED VIEW can populate
// one) -- so they're dumped WITH NO DATA and repopulated by
// Dumper.Finalize after the base tables they depend on are restored,
// which is also strictly more correct than replaying a stale snapshot
// would be. Sequences have no row data of their own (their current value
// is captured as part of their DDL instead, see ddl.go).
//
// A partitioned table has none either: its rows live in its partitions
// and are dumped there. Dumping them under the parent as well doubled
// every row on restore (bug 0016).
func (e *entity) hasData() bool {
	return e.Kind == kindTable && !e.isPartitioned()
}

// relRef names another relation.
type relRef struct {
	Schema string
	Name   string
}

func (r relRef) key() string { return tablekey.Postgres(r.Schema, r.Name) }

func (r relRef) qualifiedName() string {
	return quoteIdent(r.Schema) + "." + quoteIdent(r.Name)
}
