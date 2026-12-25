// Package schema is the engine-neutral intermediate representation (IR)
// cross-engine dumps are built around: a source backend converts its own
// introspected entities into this IR (ToSchema) and serializes it to disk
// as JSON, with no destination engine named anywhere -- the destination
// is chosen later, at restore time, by whichever backend's FromSchema
// renders the IR back into that engine's own DDL. This is what makes one
// dump usable against any supported destination without re-dumping.
package schema

// Kind is a closed set of logical types every supported engine can map
// to/from -- not every engine-specific type (composite types, domains,
// etc. are out of scope; see the per-backend ToSchema for what gets
// folded into which Kind).
type Kind string

const (
	KindInt      Kind = "int"     // signed integer, Width bits (8/16/32/64)
	KindUint     Kind = "uint"    // unsigned integer, Width bits (8/16/32/64)
	KindFloat    Kind = "float"   // Width bits (32/64)
	KindDecimal  Kind = "decimal" // Precision, Scale
	KindString   Kind = "string"
	KindBytes    Kind = "bytes"
	KindBool     Kind = "bool"
	KindDate     Kind = "date"
	KindDateTime Kind = "datetime"
	KindUUID     Kind = "uuid"
	KindINet     Kind = "inet"
	KindJSON     Kind = "json"
	KindArray    Kind = "array" // Elem holds the element type
)

// Type is one column's engine-neutral type.
type Type struct {
	Kind      Kind
	Width     int   `json:",omitempty"` // bit width for Int/Uint/Float
	Precision int   `json:",omitempty"` // Decimal
	Scale     int   `json:",omitempty"` // Decimal
	Elem      *Type `json:",omitempty"` // Array element type
}

// Expr holds a literal SQL fragment (a DEFAULT, most commonly) that can't
// be neutralized the way typed values and column shapes can -- SQL syntax
// genuinely differs per engine, not just per value. Tagged with its
// source dialect so a destination's FromSchema knows what it's
// translating *from* when deciding whether it recognizes the expression.
type Expr struct {
	SourceDialect string // "clickhouse" | "postgres"
	Text          string // verbatim as introspected from the source
}

// Column is one table column, enough to reconstruct its DDL on any
// destination engine.
type Column struct {
	Name     string
	Type     Type
	Nullable bool
	Default  *Expr `json:",omitempty"`

	// Comment is the column's own, user-authored comment (if any) as
	// introspected from the source -- with any dbdr origin-type marker
	// (see EncodeComment/DecodeComment) already stripped out. It's kept
	// separate from Type so a destination's own DDL renderer can restore
	// the user's comment and re-embed a fresh marker without the two
	// getting tangled together.
	Comment string `json:",omitempty"`
}

// Table is one dumpable table.
type Table struct {
	// Schema is the Postgres schema a table came from (e.g. "public");
	// empty for ClickHouse, which has no schema concept of its own (a
	// destination ClickHouse database is inherently flat -- see the
	// FromSchema implementations for how multiple Postgres schemas
	// collapse into that flat namespace).
	Schema string `json:",omitempty"`

	Name    string
	Columns []Column

	// OrderKey is the source's own idea of a natural key -- ClickHouse's
	// ORDER BY, or a Postgres primary/unique key. It is NOT necessarily
	// unique (ClickHouse's ORDER BY is a physical sort/merge order, not a
	// uniqueness constraint -- MergeTree-family engines routinely have
	// duplicate key values in normal operation), so a destination must
	// never render this as a PRIMARY KEY/UNIQUE constraint outright; a
	// plain index is the safe use of it.
	OrderKey []string `json:",omitempty"`
}

// Database is the top-level artifact ToSchema produces and FromSchema
// consumes -- everything needed to recreate one database on any
// supported destination engine.
type Database struct {
	// FormatVersion and DbdrVersion say which version of the format
	// this file is and which dbdr wrote it (see internal/formatver). A
	// file from before versioning has neither: version 0.
	FormatVersion int    `json:"format_version,omitempty"`
	DbdrVersion   string `json:"dbdr_version,omitempty"`

	Name   string
	Tables []Table
}
