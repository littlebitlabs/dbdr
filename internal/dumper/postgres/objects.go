package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// What a schema file holds besides tables, views and their sequences
// (issue #23): extensions, types, functions, standalone sequences,
// triggers, row-level policies, owners and grants.
//
// An object that belongs to an extension is never written by itself:
// CREATE EXTENSION makes it.

// userNamespace limits a catalog query to schemas a dump covers; n is
// the pg_namespace alias.
const userNamespace = `n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'`

// notExtensionMember is true for an object no extension owns; class is
// the catalog the object is in and oid the expression for its OID.
func notExtensionMember(class, oid string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = '%s'::regclass AND xd.objid = %s AND xd.deptype = 'e')`, class, oid)
}

// unsupportedAggregate is true for an aggregate dbdr does not write:
// anything but a plain aggregate made of a state function and the
// optional final, combine and (de)serialization functions. a is the
// pg_aggregate alias. Such an aggregate is reported as left out.
const unsupportedAggregate = `(a.aggkind <> 'n' OR a.aggmtransfn::oid <> 0 OR a.aggsortop <> 0 OR a.aggfinalextra OR a.aggfinalmodify <> 'r' OR a.aggtransspace <> 0)`

// schemaItem is one object a schema file creates before any row is
// loaded: a type, a function, a sequence, a table or a view.
type schemaItem struct {
	// ID names the item among all items: "ty:schema.name",
	// "fn:schema.name(args)" or "rel:schema.name", the names joined as
	// package tablekey does.
	ID string
	// Rank orders items that do not depend on each other: types, then
	// sequences, then functions, then tables and views.
	Rank int

	Label  string // "Type", "Function", ... for the comment above it
	Name   string // as written in SQL
	Create string // the statement(s), without the final ";"
	Drop   string // the DROP statement --add-drop-statement writes

	NotValid []string // the statements that add a domain's constraints that are not valid

	Entity *entity // set for a table, view or sequence
}

const (
	rankType = iota
	rankSequence
	rankFunction
	rankRelation
)

func relationID(key string) string { return "rel:" + key }

// orderItems puts every item after the items it depends on. deps maps
// an item's ID to the IDs it needs. Items that do not depend on each
// other come out by rank, then by ID, so the order is the same on every
// run. Items caught in a cycle are appended in that order and their IDs
// returned.
func orderItems(items []*schemaItem, deps map[string]map[string]bool) (ordered []*schemaItem, cyclic []string) {
	byID := make(map[string]*schemaItem, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	inDegree := make(map[string]int, len(items))
	dependents := map[string][]string{}
	for _, it := range items {
		for dep := range deps[it.ID] {
			if _, ok := byID[dep]; !ok || dep == it.ID {
				continue
			}
			inDegree[it.ID]++
			dependents[dep] = append(dependents[dep], it.ID)
		}
	}
	less := func(a, b string) bool {
		if byID[a].Rank != byID[b].Rank {
			return byID[a].Rank < byID[b].Rank
		}
		return a < b
	}

	var ready []string
	for _, it := range items {
		if inDegree[it.ID] == 0 {
			ready = append(ready, it.ID)
		}
	}
	done := make(map[string]bool, len(items))
	for len(ready) > 0 {
		sort.Slice(ready, func(i, j int) bool { return less(ready[i], ready[j]) })
		id := ready[0]
		ready = ready[1:]
		done[id] = true
		ordered = append(ordered, byID[id])
		for _, dep := range dependents[id] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				ready = append(ready, dep)
			}
		}
	}
	for _, it := range items {
		if !done[it.ID] {
			cyclic = append(cyclic, it.ID)
		}
	}
	sort.Slice(cyclic, func(i, j int) bool { return less(cyclic[i], cyclic[j]) })
	for _, id := range cyclic {
		ordered = append(ordered, byID[id])
	}
	return ordered, cyclic
}

// introspectItemDeps reads which types, functions, sequences, tables and
// views need which others to exist first, as item IDs.
//
// pg_depend records a dependency between catalog rows: a column default
// on a function, a column on a type, a view's rule on a table, a
// function on its argument types. Each row is mapped to the item that
// creates it (a default, a constraint and an index to their table; an
// array or row type to its element type or table), and the pairs that
// join two different items are the edges.
//
// Only normal dependencies count. An automatic one (a sequence on the
// column that owns it) points the other way round from creation order,
// and foreign keys are added after every table exists.
func introspectItemDeps(ctx context.Context, conn *pgx.Conn) (map[string]map[string]bool, error) {
	rows, err := conn.Query(ctx, `
		WITH rel AS (
			SELECT c.oid, 'rel:' || `+tablekey.PostgresSQL("n.nspname", "c.relname")+` AS id
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND `+userNamespace+`
		), typ AS (
			SELECT t.oid, 'ty:' || `+tablekey.PostgresSQL("n.nspname", "t.typname")+` AS id
			FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			WHERE `+userNamespace+`
			  AND (t.typtype IN ('e', 'd', 'r')
			       OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class tc WHERE tc.oid = t.typrelid AND tc.relkind = 'c')))
		), node AS (
			SELECT 'pg_class'::regclass::oid AS classid, oid AS objid, id FROM rel
			UNION ALL
			SELECT 'pg_class'::regclass, ix.indexrelid, rel.id FROM pg_index ix JOIN rel ON rel.oid = ix.indrelid
			UNION ALL
			SELECT 'pg_type'::regclass, t.oid, rel.id FROM pg_type t JOIN rel ON rel.oid = t.typrelid
			UNION ALL
			SELECT 'pg_type'::regclass, arr.oid, rel.id
			FROM pg_type arr JOIN pg_type t ON t.oid = arr.typelem AND arr.typcategory = 'A' JOIN rel ON rel.oid = t.typrelid
			UNION ALL
			SELECT 'pg_type'::regclass, oid, id FROM typ
			UNION ALL
			SELECT 'pg_type'::regclass, arr.oid, typ.id
			FROM pg_type arr JOIN typ ON typ.oid = arr.typelem AND arr.typcategory = 'A'
			UNION ALL
			SELECT 'pg_type'::regclass, (to_jsonb(r)->>'rngmultitypid')::oid, typ.id
			FROM pg_range r JOIN typ ON typ.oid = r.rngtypid
			WHERE to_jsonb(r) ? 'rngmultitypid'
			UNION ALL
			SELECT 'pg_proc'::regclass, p.oid,
			       'fn:' || `+tablekey.PostgresSQL("n.nspname", "p.proname")+` || '(' || pg_get_function_identity_arguments(p.oid) || ')'
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE `+userNamespace+`
			UNION ALL
			SELECT 'pg_attrdef'::regclass, ad.oid, rel.id FROM pg_attrdef ad JOIN rel ON rel.oid = ad.adrelid
			UNION ALL
			SELECT 'pg_constraint'::regclass, con.oid, rel.id
			FROM pg_constraint con JOIN rel ON rel.oid = con.conrelid WHERE con.contype <> 'f'
			UNION ALL
			SELECT 'pg_constraint'::regclass, con.oid, typ.id FROM pg_constraint con JOIN typ ON typ.oid = con.contypid
			UNION ALL
			SELECT 'pg_rewrite'::regclass, r.oid, rel.id FROM pg_rewrite r JOIN rel ON rel.oid = r.ev_class
		)
		SELECT DISTINCT a.id, b.id
		FROM pg_depend d
		JOIN node a ON a.classid = d.classid AND a.objid = d.objid
		JOIN node b ON b.classid = d.refclassid AND b.objid = d.refobjid
		WHERE d.deptype = 'n' AND a.id <> b.id`)
	if err != nil {
		return nil, fmt.Errorf("query pg_depend: %w", err)
	}
	defer rows.Close()

	deps := map[string]map[string]bool{}
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return nil, err
		}
		if deps[from] == nil {
			deps[from] = map[string]bool{}
		}
		deps[from][to] = true
	}
	return deps, rows.Err()
}

// pgSchema is a schema (namespace) of the database.
type pgSchema struct {
	Name  string
	Owner string
	// OwnerIsDefault: the owner is the one every database starts with
	// (the bootstrap superuser, or pg_database_owner), which a restore
	// has no reason to set and may not be allowed to.
	OwnerIsDefault bool
}

func introspectSchemas(ctx context.Context, conn *pgx.Conn) ([]pgSchema, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, pg_get_userbyid(n.nspowner)::text,
		       n.nspowner = 10 OR pg_get_userbyid(n.nspowner) = 'pg_database_owner'
		FROM pg_namespace n
		WHERE `+userNamespace+` AND `+notExtensionMember("pg_namespace", "n.oid")+`
		ORDER BY n.nspname`)
	if err != nil {
		return nil, fmt.Errorf("query pg_namespace: %w", err)
	}
	defer rows.Close()
	var out []pgSchema
	for rows.Next() {
		var s pgSchema
		if err := rows.Scan(&s.Name, &s.Owner, &s.OwnerIsDefault); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// pgExtension is an installed extension and the schema its objects are in.
type pgExtension struct{ Name, Schema string }

// introspectExtensions lists the extensions in the order they were
// installed, so one that needs another comes after it. plpgsql is in
// every database.
func introspectExtensions(ctx context.Context, conn *pgx.Conn) ([]pgExtension, error) {
	rows, err := conn.Query(ctx, `
		SELECT e.extname::text, n.nspname::text
		FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname <> 'plpgsql'
		ORDER BY e.oid`)
	if err != nil {
		return nil, fmt.Errorf("query pg_extension: %w", err)
	}
	defer rows.Close()
	var out []pgExtension
	for rows.Next() {
		var e pgExtension
		if err := rows.Scan(&e.Name, &e.Schema); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func extensionStatement(e pgExtension) string {
	return fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s WITH SCHEMA %s", quoteIdent(e.Name), quoteIdent(e.Schema))
}

func qualified(schema, name string) string {
	return quoteIdent(schema) + "." + quoteIdent(name)
}

func typeItem(schema, name, label, create string) *schemaItem {
	q := qualified(schema, name)
	return &schemaItem{
		ID: "ty:" + tablekey.Postgres(schema, name), Rank: rankType, Label: label, Name: q,
		Create: create, Drop: "DROP TYPE IF EXISTS " + q,
	}
}

func enumStatement(schema, name string, labels []string) string {
	lits := make([]string, len(labels))
	for i, l := range labels {
		lits[i] = quoteLiteral(l)
	}
	return fmt.Sprintf("CREATE TYPE %s AS ENUM (%s)", qualified(schema, name), strings.Join(lits, ", "))
}

func compositeStatement(schema, name string, attrs []string) string {
	if len(attrs) == 0 {
		return fmt.Sprintf("CREATE TYPE %s AS ()", qualified(schema, name))
	}
	return fmt.Sprintf("CREATE TYPE %s AS (\n    %s\n)", qualified(schema, name), strings.Join(attrs, ",\n    "))
}

// domainDef is what CREATE DOMAIN needs.
type domainDef struct {
	Schema, Name string
	BaseType     string
	Collation    string // "" unless it differs from the base type's
	Default      string
	NotNull      bool
	Checks       []namedDef
	NotValid     []namedDef // to be added after the rows
}

func domainStatement(d domainDef) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE DOMAIN %s AS %s", qualified(d.Schema, d.Name), d.BaseType)
	if d.Collation != "" {
		b.WriteString(" COLLATE " + d.Collation)
	}
	if d.Default != "" {
		b.WriteString(" DEFAULT " + d.Default)
	}
	if d.NotNull {
		b.WriteString(" NOT NULL")
	}
	for _, c := range d.Checks {
		fmt.Fprintf(&b, "\n    CONSTRAINT %s %s", quoteIdent(c.Name), c.Def)
	}
	return b.String()
}

// rangeDef is what CREATE TYPE ... AS RANGE needs.
type rangeDef struct {
	Schema, Name string
	Subtype      string
	OpClass      string // "" for the subtype's default operator class
	Collation    string // "" unless it differs from the subtype's
	SubtypeDiff  string
	Multirange   string // the multirange type's name; "" before PostgreSQL 14
}

// defaultMultirangeName is the name PostgreSQL gives a range type's
// multirange type when CREATE TYPE names none.
func defaultMultirangeName(rangeName string) string {
	if i := strings.Index(rangeName, "range"); i >= 0 {
		return rangeName[:i] + "multirange" + rangeName[i+len("range"):]
	}
	return rangeName + "_multirange"
}

func rangeStatement(r rangeDef) string {
	opts := []string{"SUBTYPE = " + r.Subtype}
	if r.OpClass != "" {
		opts = append(opts, "SUBTYPE_OPCLASS = "+r.OpClass)
	}
	if r.Collation != "" {
		opts = append(opts, "COLLATION = "+r.Collation)
	}
	if r.SubtypeDiff != "" {
		opts = append(opts, "SUBTYPE_DIFF = "+r.SubtypeDiff)
	}
	if r.Multirange != "" && r.Multirange != defaultMultirangeName(r.Name) {
		opts = append(opts, "MULTIRANGE_TYPE_NAME = "+qualified(r.Schema, r.Multirange))
	}
	return fmt.Sprintf("CREATE TYPE %s AS RANGE (%s)", qualified(r.Schema, r.Name), strings.Join(opts, ", "))
}

// collationName is the SQL for the qualified name of the collation
// whose OID is the expression oid.
func collationName(oid string) string {
	return fmt.Sprintf(`(SELECT quote_ident(cn.nspname) || '.' || quote_ident(co.collname)
		FROM pg_collation co JOIN pg_namespace cn ON cn.oid = co.collnamespace WHERE co.oid = %s)`, oid)
}

// domainNotValidStatements returns the statements that add d's constraints
// that are not valid.
func domainNotValidStatements(d domainDef) []string {
	var out []string
	for _, c := range d.NotValid {
		out = append(out, fmt.Sprintf("ALTER DOMAIN %s ADD CONSTRAINT %s %s", qualified(d.Schema, d.Name), quoteIdent(c.Name), c.Def))
	}
	return out
}

// introspectTypes returns the enum, domain, composite and range types
// of the database's own schemas. A range type with a canonical function
// is not among them (it is reported as left out): creating one needs
// the function to exist before the type it takes.
func introspectTypes(ctx context.Context, conn *pgx.Conn) ([]*schemaItem, error) {
	const from = ` FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE ` + userNamespace + ` AND `
	notExt := notExtensionMember("pg_type", "t.oid")
	var items []*schemaItem

	rows, err := conn.Query(ctx, `
		SELECT n.nspname, t.typname,
		       ARRAY(SELECT e.enumlabel::text FROM pg_enum e WHERE e.enumtypid = t.oid ORDER BY e.enumsortorder)`+
		from+`t.typtype = 'e' AND `+notExt)
	if err != nil {
		return nil, fmt.Errorf("query enum types: %w", err)
	}
	for rows.Next() {
		var schema, name string
		var labels []string
		if err := rows.Scan(&schema, &name, &labels); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, typeItem(schema, name, "Enum type", enumStatement(schema, name, labels)))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = conn.Query(ctx, `
		SELECT n.nspname, t.typname,
		       ARRAY(SELECT quote_ident(a.attname) || ' ' || format_type(a.atttypid, a.atttypmod)
		                    || CASE WHEN a.attcollation <> 0 AND a.attcollation <> at.typcollation
		                            THEN ' COLLATE ' || `+collationName("a.attcollation")+` ELSE '' END
		             FROM pg_attribute a JOIN pg_type at ON at.oid = a.atttypid
		             WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped
		             ORDER BY a.attnum)`+
		from+`t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class tc WHERE tc.oid = t.typrelid AND tc.relkind = 'c') AND `+notExt)
	if err != nil {
		return nil, fmt.Errorf("query composite types: %w", err)
	}
	for rows.Next() {
		var schema, name string
		var attrs []string
		if err := rows.Scan(&schema, &name, &attrs); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, typeItem(schema, name, "Composite type", compositeStatement(schema, name, attrs)))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = conn.Query(ctx, `
		SELECT n.nspname, t.typname, format_type(t.typbasetype, t.typtypmod), t.typnotnull,
		       coalesce(pg_get_expr(t.typdefaultbin, 0), t.typdefault, ''),
		       coalesce(CASE WHEN t.typcollation <> 0 AND t.typcollation <> bt.typcollation
		                     THEN `+collationName("t.typcollation")+` END, ''),
		       ARRAY(SELECT con.conname::text FROM pg_constraint con WHERE con.contypid = t.oid AND con.contype = 'c' ORDER BY con.conname),
		       ARRAY(SELECT pg_get_constraintdef(con.oid) FROM pg_constraint con WHERE con.contypid = t.oid AND con.contype = 'c' ORDER BY con.conname),
		       ARRAY(SELECT con.convalidated FROM pg_constraint con WHERE con.contypid = t.oid AND con.contype = 'c' ORDER BY con.conname)
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace JOIN pg_type bt ON bt.oid = t.typbasetype
		WHERE `+userNamespace+` AND t.typtype = 'd' AND `+notExt)
	if err != nil {
		return nil, fmt.Errorf("query domains: %w", err)
	}
	for rows.Next() {
		var d domainDef
		var names, defs []string
		var valid []bool
		if err := rows.Scan(&d.Schema, &d.Name, &d.BaseType, &d.NotNull, &d.Default, &d.Collation, &names, &defs, &valid); err != nil {
			rows.Close()
			return nil, err
		}
		for i := range names {
			def := namedDef{Name: names[i], Def: defs[i]}
			if valid[i] {
				d.Checks = append(d.Checks, def)
			} else {
				d.NotValid = append(d.NotValid, def)
			}
		}
		it := typeItem(d.Schema, d.Name, "Domain", domainStatement(d))
		it.Drop = "DROP DOMAIN IF EXISTS " + it.Name
		it.NotValid = domainNotValidStatements(d)
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = conn.Query(ctx, `
		SELECT n.nspname, t.typname, format_type(r.rngsubtype, NULL),
		       CASE WHEN opc.opcdefault THEN '' ELSE quote_ident(opn.nspname) || '.' || quote_ident(opc.opcname) END,
		       coalesce(CASE WHEN r.rngcollation <> 0 AND r.rngcollation <> st.typcollation
		                     THEN `+collationName("r.rngcollation")+` END, ''),
		       CASE WHEN r.rngsubdiff::oid <> 0 THEN r.rngsubdiff::regproc::text ELSE '' END,
		       coalesce((SELECT mt.typname::text FROM pg_type mt WHERE mt.oid = (to_jsonb(r)->>'rngmultitypid')::oid), '')
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		JOIN pg_range r ON r.rngtypid = t.oid
		JOIN pg_type st ON st.oid = r.rngsubtype
		JOIN pg_opclass opc ON opc.oid = r.rngsubopc JOIN pg_namespace opn ON opn.oid = opc.opcnamespace
		WHERE `+userNamespace+` AND t.typtype = 'r' AND r.rngcanonical::oid = 0 AND `+notExt)
	if err != nil {
		return nil, fmt.Errorf("query range types: %w", err)
	}
	for rows.Next() {
		var r rangeDef
		if err := rows.Scan(&r.Schema, &r.Name, &r.Subtype, &r.OpClass, &r.Collation, &r.SubtypeDiff, &r.Multirange); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, typeItem(r.Schema, r.Name, "Range type", rangeStatement(r)))
	}
	rows.Close()
	return items, rows.Err()
}

// aggregateDef is what CREATE AGGREGATE needs, for the aggregates dbdr
// writes (see unsupportedAggregate).
type aggregateDef struct {
	Schema, Name, Args string
	SFunc, SType       string
	FinalFunc          string
	CombineFunc        string
	SerialFunc         string
	DeserialFunc       string
	InitCond           *string
	Parallel           string // pg_proc.proparallel: s, r or u
}

func aggregateStatement(a aggregateDef) string {
	args := a.Args
	if args == "" {
		args = "*"
	}
	opts := []string{"SFUNC = " + a.SFunc, "STYPE = " + a.SType}
	for _, o := range []struct{ key, val string }{
		{"FINALFUNC", a.FinalFunc}, {"COMBINEFUNC", a.CombineFunc},
		{"SERIALFUNC", a.SerialFunc}, {"DESERIALFUNC", a.DeserialFunc},
	} {
		if o.val != "" {
			opts = append(opts, o.key+" = "+o.val)
		}
	}
	if a.InitCond != nil {
		opts = append(opts, "INITCOND = "+quoteLiteral(*a.InitCond))
	}
	switch a.Parallel {
	case "s":
		opts = append(opts, "PARALLEL = SAFE")
	case "r":
		opts = append(opts, "PARALLEL = RESTRICTED")
	}
	return fmt.Sprintf("CREATE AGGREGATE %s(%s) (\n    %s\n)", qualified(a.Schema, a.Name), args, strings.Join(opts, ",\n    "))
}

func routineItem(schema, name, args, label, create string) *schemaItem {
	sig := qualified(schema, name) + "(" + args + ")"
	return &schemaItem{
		ID: "fn:" + tablekey.Postgres(schema, name) + "(" + args + ")", Rank: rankFunction, Label: label, Name: sig,
		Create: create, Drop: "DROP ROUTINE IF EXISTS " + sig,
	}
}

// introspectRoutines returns the functions, procedures and aggregates
// of the database's own schemas, each as the statement that creates it.
// The functions PostgreSQL makes for a type (a range type's
// constructors) are created with the type and are not listed.
func introspectRoutines(ctx context.Context, conn *pgx.Conn) ([]*schemaItem, error) {
	notOwned := `NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = 'pg_proc'::regclass AND xd.objid = p.oid AND xd.deptype IN ('e', 'i'))`
	var items []*schemaItem

	rows, err := conn.Query(ctx, `
		SELECT n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), p.prokind::text,
		       rtrim(pg_get_functiondef(p.oid), E' \n\t;')
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE `+userNamespace+` AND p.prokind <> 'a' AND `+notOwned+`
		ORDER BY p.oid`)
	if err != nil {
		return nil, fmt.Errorf("query functions: %w", err)
	}
	for rows.Next() {
		var schema, name, args, kind, def string
		if err := rows.Scan(&schema, &name, &args, &kind, &def); err != nil {
			rows.Close()
			return nil, err
		}
		label := "Function"
		if kind == "p" {
			label = "Procedure"
		}
		items = append(items, routineItem(schema, name, args, label, def))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	fn := func(col string) string {
		return fmt.Sprintf("CASE WHEN a.%s::oid <> 0 THEN a.%s::regproc::text ELSE '' END", col, col)
	}
	rows, err = conn.Query(ctx, `
		SELECT n.nspname, p.proname, pg_get_function_identity_arguments(p.oid),
		       a.aggtransfn::regproc::text, format_type(a.aggtranstype, NULL),
		       `+fn("aggfinalfn")+`, `+fn("aggcombinefn")+`, `+fn("aggserialfn")+`, `+fn("aggdeserialfn")+`,
		       a.agginitval, p.proparallel::text
		FROM pg_aggregate a JOIN pg_proc p ON p.oid = a.aggfnoid JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE `+userNamespace+` AND NOT `+unsupportedAggregate+` AND `+notOwned+`
		ORDER BY p.oid`)
	if err != nil {
		return nil, fmt.Errorf("query aggregates: %w", err)
	}
	for rows.Next() {
		var a aggregateDef
		if err := rows.Scan(&a.Schema, &a.Name, &a.Args, &a.SFunc, &a.SType, &a.FinalFunc, &a.CombineFunc,
			&a.SerialFunc, &a.DeserialFunc, &a.InitCond, &a.Parallel); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, routineItem(a.Schema, a.Name, a.Args, "Aggregate", aggregateStatement(a)))
	}
	rows.Close()
	return items, rows.Err()
}

// introspectStandaloneSequences returns the sequences no column owns:
// neither a serial column's nor an identity column's (issue #23).
func introspectStandaloneSequences(ctx context.Context, conn *pgx.Conn) ([]*entity, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, ps.data_type::text, ps.start_value, ps.min_value, ps.max_value,
		       ps.increment_by, ps.cycle, ps.cache_size, ps.last_value
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_sequences ps ON ps.schemaname = n.nspname AND ps.sequencename = c.relname
		WHERE c.relkind = 'S' AND `+userNamespace+`
		  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = 'pg_class'::regclass AND xd.objid = c.oid AND xd.deptype IN ('a', 'i', 'e'))
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, fmt.Errorf("query standalone sequences: %w", err)
	}
	defer rows.Close()
	var out []*entity
	for rows.Next() {
		e := &entity{Kind: kindSequence}
		var last *int64
		if err := rows.Scan(&e.Schema, &e.Name, &e.SeqDataType, &e.SeqStart, &e.SeqMin, &e.SeqMax,
			&e.SeqIncrement, &e.SeqCycle, &e.SeqCache, &last); err != nil {
			return nil, err
		}
		if last != nil {
			e.SeqLastValue = *last
		} else {
			e.SeqNeverCalled = true
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// trigger is a user trigger on a table or view.
type trigger struct {
	Table   relRef
	Name    string
	Def     string // pg_get_triggerdef(); "" for a partition's copy of its parent's trigger
	Enabled string // pg_trigger.tgenabled: O, D, R or A
}

// triggerStatements returns the statements that create t and, if it is
// not in the state a new trigger has, put it in the state it had.
func triggerStatements(t trigger) []string {
	var out []string
	state := ""
	if t.Def != "" {
		out = append(out, t.Def)
	} else {
		state = "ENABLE TRIGGER" // a copy is made in its parent's state, which is not this one
	}
	switch t.Enabled {
	case "D":
		state = "DISABLE TRIGGER"
	case "R":
		state = "ENABLE REPLICA TRIGGER"
	case "A":
		state = "ENABLE ALWAYS TRIGGER"
	}
	if state != "" {
		out = append(out, fmt.Sprintf("ALTER TABLE ONLY %s %s %s", t.Table.qualifiedName(), state, quoteIdent(t.Name)))
	}
	return out
}

// introspectTriggers returns the user triggers, those created outright
// first. A trigger a partition has only because its parent has it is
// made by creating the parent's; it is listed, with no Def, only if it
// is in another state (disabled, say) than the parent's.
func introspectTriggers(ctx context.Context, conn *pgx.Conn) ([]trigger, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, t.tgname,
		       CASE WHEN pt.oid IS NULL THEN pg_get_triggerdef(t.oid) ELSE '' END, t.tgenabled::text
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_trigger pt ON pt.oid = (to_jsonb(t)->>'tgparentid')::oid
		WHERE (NOT t.tgisinternal OR pt.oid IS NOT NULL) AND `+userNamespace+`
		  AND (pt.oid IS NULL OR (NOT pt.tgisinternal AND pt.tgenabled <> t.tgenabled))
		ORDER BY pt.oid IS NOT NULL, n.nspname, c.relname, t.tgname`)
	if err != nil {
		return nil, fmt.Errorf("query pg_trigger: %w", err)
	}
	defer rows.Close()
	var out []trigger
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.Table.Schema, &t.Table.Name, &t.Name, &t.Def, &t.Enabled); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// rowSecurity says which of a table's row-security switches are on.
type rowSecurity struct {
	Table           relRef
	Enabled, Forced bool
}

func rowSecurityStatements(r rowSecurity) []string {
	var out []string
	if r.Enabled {
		out = append(out, fmt.Sprintf("ALTER TABLE %s ENABLE ROW LEVEL SECURITY", r.Table.qualifiedName()))
	}
	if r.Forced {
		out = append(out, fmt.Sprintf("ALTER TABLE %s FORCE ROW LEVEL SECURITY", r.Table.qualifiedName()))
	}
	return out
}

// policy is a row-level security policy.
type policy struct {
	Table      relRef
	Name       string
	Permissive bool
	Command    string   // pg_policy.polcmd: r, a, w, d or *
	Roles      []string // "" stands for PUBLIC
	Using      string
	WithCheck  string
}

func policyStatement(p policy) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE POLICY %s ON %s", quoteIdent(p.Name), p.Table.qualifiedName())
	if !p.Permissive {
		b.WriteString(" AS RESTRICTIVE")
	}
	cmd := map[string]string{"r": "SELECT", "a": "INSERT", "w": "UPDATE", "d": "DELETE", "*": "ALL"}[p.Command]
	if cmd == "" {
		cmd = "ALL"
	}
	b.WriteString(" FOR " + cmd)
	roles := make([]string, len(p.Roles))
	for i, r := range p.Roles {
		roles[i] = roleName(r)
	}
	if len(roles) == 0 {
		roles = []string{"PUBLIC"}
	}
	b.WriteString(" TO " + strings.Join(roles, ", "))
	if p.Using != "" {
		b.WriteString(" USING (" + p.Using + ")")
	}
	if p.WithCheck != "" {
		b.WriteString(" WITH CHECK (" + p.WithCheck + ")")
	}
	return b.String()
}

// roleName is a role as written in SQL; "" is PUBLIC.
func roleName(role string) string {
	if role == "" {
		return "PUBLIC"
	}
	return quoteIdent(role)
}

func introspectRowSecurity(ctx context.Context, conn *pgx.Conn) ([]rowSecurity, []policy, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND (c.relrowsecurity OR c.relforcerowsecurity) AND `+userNamespace+`
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, nil, fmt.Errorf("query row security: %w", err)
	}
	var rls []rowSecurity
	for rows.Next() {
		var r rowSecurity
		if err := rows.Scan(&r.Table.Schema, &r.Table.Name, &r.Enabled, &r.Forced); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rls = append(rls, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = conn.Query(ctx, `
		SELECT n.nspname, c.relname, p.polname, p.polpermissive, p.polcmd::text,
		       ARRAY(SELECT CASE WHEN r = 0 THEN '' ELSE pg_get_userbyid(r)::text END FROM unnest(p.polroles) AS r ORDER BY 1),
		       coalesce(pg_get_expr(p.polqual, p.polrelid), ''),
		       coalesce(pg_get_expr(p.polwithcheck, p.polrelid), '')
		FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userNamespace+`
		ORDER BY n.nspname, c.relname, p.polname`)
	if err != nil {
		return nil, nil, fmt.Errorf("query pg_policy: %w", err)
	}
	defer rows.Close()
	var pols []policy
	for rows.Next() {
		var p policy
		if err := rows.Scan(&p.Table.Schema, &p.Table.Name, &p.Name, &p.Permissive, &p.Command, &p.Roles, &p.Using, &p.WithCheck); err != nil {
			return nil, nil, err
		}
		pols = append(pols, p)
	}
	return rls, pols, rows.Err()
}

// ownedObject is an object and the role that owns it.
type ownedObject struct {
	Kind         string // the word ALTER takes: TABLE, VIEW, SEQUENCE, TYPE, DOMAIN, ROUTINE, ...
	Schema, Name string
	Args         string // a routine's argument list
	Owner        string
}

// sqlName is the object's name as written in SQL.
func (o ownedObject) sqlName() string {
	switch {
	case o.Kind == "SCHEMA":
		return quoteIdent(o.Name)
	case o.Kind == "ROUTINE":
		return qualified(o.Schema, o.Name) + "(" + o.Args + ")"
	}
	return qualified(o.Schema, o.Name)
}

// isRelation reports whether the object is a table, view or sequence,
// which a table filter can leave out.
func (o ownedObject) isRelation() bool {
	switch o.Kind {
	case "TABLE", "VIEW", "MATERIALIZED VIEW", "SEQUENCE":
		return true
	}
	return false
}

func ownerStatement(o ownedObject) string {
	return fmt.Sprintf("ALTER %s %s OWNER TO %s", o.Kind, o.sqlName(), quoteIdent(o.Owner))
}

// introspectOwners returns every table, view, sequence, type and
// routine of the database's own schemas with its owner. A sequence a
// column owns is left to its table: it always has the table's owner.
func introspectOwners(ctx context.Context, conn *pgx.Conn) ([]ownedObject, error) {
	rows, err := conn.Query(ctx, `
		SELECT kind, schema, name, args, owner FROM (
			SELECT CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END AS kind,
			       n.nspname::text AS schema, c.relname::text AS name, '' AS args, pg_get_userbyid(c.relowner)::text AS owner, 2 AS ord
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND `+userNamespace+`
			  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = 'pg_class'::regclass AND xd.objid = c.oid AND xd.deptype IN ('a', 'i', 'e'))
			UNION ALL
			SELECT CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, n.nspname, t.typname, '', pg_get_userbyid(t.typowner), 0
			FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			WHERE `+userNamespace+` AND `+notExtensionMember("pg_type", "t.oid")+`
			  AND ((t.typtype = 'r' AND EXISTS (SELECT 1 FROM pg_range r WHERE r.rngtypid = t.oid AND r.rngcanonical::oid = 0))
			       OR t.typtype IN ('e', 'd')
			       OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class tc WHERE tc.oid = t.typrelid AND tc.relkind = 'c')))
			UNION ALL
			SELECT 'ROUTINE', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), pg_get_userbyid(p.proowner), 1
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE `+userNamespace+`
			  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = 'pg_proc'::regclass AND xd.objid = p.oid AND xd.deptype IN ('e', 'i'))
			  AND NOT EXISTS (SELECT 1 FROM pg_aggregate a WHERE a.aggfnoid = p.oid AND `+unsupportedAggregate+`)
		) o ORDER BY ord, schema, name, args`)
	if err != nil {
		return nil, fmt.Errorf("query owners: %w", err)
	}
	defer rows.Close()
	var out []ownedObject
	for rows.Next() {
		var o ownedObject
		if err := rows.Scan(&o.Kind, &o.Schema, &o.Name, &o.Args, &o.Owner); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// grant is the privileges one role has on one object (or one column of
// a table), with or without the right to grant them on. An object whose
// privileges were all revoked has one grant with no Privileges.
type grant struct {
	Object     ownedObject // Owner is the object's owner
	Column     string
	Grantee    string // "" is PUBLIC
	Privileges string // "SELECT, UPDATE"; "" for an object nobody holds a privilege on
	Grantable  bool
}

func (g grant) onClause() string {
	kind := g.Object.Kind
	if kind == "VIEW" || kind == "MATERIALIZED VIEW" {
		kind = "TABLE"
	}
	return kind + " " + g.Object.sqlName()
}

// grantStatements turns the grants of a database, in the order
// introspectGrants returns them, into statements. Before an object's
// first grant, what a new object gives PUBLIC and its owner is revoked,
// so that the object ends up with exactly the privileges listed: a
// function PUBLIC may no longer execute stays that way.
//
// A grant is made by the role that runs the restore. Who made it at the
// source (a role that held it with the grant option) is not carried.
func grantStatements(grants []grant) []string {
	var out []string
	last := ""
	for _, g := range grants {
		if g.Column == "" {
			if on := g.onClause(); on != last {
				last = on
				out = append(out, "REVOKE ALL ON "+on+" FROM PUBLIC", "REVOKE ALL ON "+on+" FROM "+quoteIdent(g.Object.Owner))
			}
		}
		if g.Privileges == "" {
			continue
		}
		privs := g.Privileges
		if g.Column != "" {
			parts := strings.Split(privs, ", ")
			for i, p := range parts {
				parts[i] = p + " (" + quoteIdent(g.Column) + ")"
			}
			privs = strings.Join(parts, ", ")
		}
		stmt := fmt.Sprintf("GRANT %s ON %s TO %s", privs, g.onClause(), roleName(g.Grantee))
		if g.Grantable {
			stmt += " WITH GRANT OPTION"
		}
		out = append(out, stmt)
	}
	return out
}

// introspectGrants returns the privileges granted on schemas, tables,
// views, sequences, columns, types and routines, for every object whose
// privileges are not the ones it started with. Whole-object grants of an
// object come before its column grants.
func introspectGrants(ctx context.Context, conn *pgx.Conn) ([]grant, error) {
	rows, err := conn.Query(ctx, `
		WITH obj AS (
			SELECT CASE c.relkind WHEN 'S' THEN 'SEQUENCE' WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'TABLE' END AS kind,
			       n.nspname::text AS schema, c.relname::text AS name, '' AS args, '' AS col,
			       c.relacl AS acl, c.relowner AS owner, 'pg_class'::regclass::oid AS classid, c.oid AS objid, 0 AS subid, 1 AS ord
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND `+userNamespace+`
			UNION ALL
			SELECT 'TABLE', n.nspname, c.relname, '', a.attname, a.attacl, c.relowner, 'pg_class'::regclass, c.oid, a.attnum, 1
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm') AND a.attnum > 0 AND NOT a.attisdropped AND `+userNamespace+`
			UNION ALL
			SELECT 'ROUTINE', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), '', p.proacl, p.proowner, 'pg_proc'::regclass, p.oid, 0, 2
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE `+userNamespace+`
			  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = 'pg_proc'::regclass AND xd.objid = p.oid AND xd.deptype = 'i')
			  AND NOT EXISTS (SELECT 1 FROM pg_aggregate a WHERE a.aggfnoid = p.oid AND `+unsupportedAggregate+`)
			UNION ALL
			SELECT CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, n.nspname, t.typname, '', '', t.typacl, t.typowner, 'pg_type'::regclass, t.oid, 0, 3
			FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			WHERE `+userNamespace+` AND t.typtype IN ('e', 'd', 'r', 'c')
			UNION ALL
			SELECT 'SCHEMA', '', n.nspname, '', '', n.nspacl, n.nspowner, 'pg_namespace'::regclass, n.oid, 0, 0
			FROM pg_namespace n WHERE `+userNamespace+`
		)
		SELECT o.kind, o.schema, o.name, o.args, o.col, pg_get_userbyid(o.owner)::text,
		       coalesce(CASE WHEN x.grantee = 0 THEN '' ELSE pg_get_userbyid(x.grantee)::text END, ''),
		       coalesce(x.is_grantable, false),
		       coalesce(string_agg(x.privilege_type, ', ' ORDER BY x.privilege_type), '')
		FROM obj o LEFT JOIN LATERAL aclexplode(o.acl) AS x ON true
		WHERE o.acl IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM pg_init_privs ip
		                  WHERE ip.classoid = o.classid AND ip.objoid = o.objid AND ip.objsubid = o.subid AND ip.initprivs::text = o.acl::text)
		  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = o.classid AND xd.objid = o.objid AND xd.deptype = 'e')
		GROUP BY o.ord, o.kind, o.schema, o.name, o.args, o.col, o.owner, x.grantee, x.is_grantable
		ORDER BY o.ord, o.schema, o.name, o.args, o.col <> '', o.col, 7, 8`)
	if err != nil {
		return nil, fmt.Errorf("query grants: %w", err)
	}
	defer rows.Close()
	var out []grant
	for rows.Next() {
		var g grant
		if err := rows.Scan(&g.Object.Kind, &g.Object.Schema, &g.Object.Name, &g.Object.Args, &g.Column,
			&g.Object.Owner, &g.Grantee, &g.Grantable, &g.Privileges); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
