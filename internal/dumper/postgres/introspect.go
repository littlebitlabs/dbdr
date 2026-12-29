package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// systemSchemas are never meaningful dump targets.
var systemSchemas = map[string]bool{
	"pg_catalog":         true,
	"information_schema": true,
	"pg_toast":           true,
}

func isTempSchema(name string) bool {
	return len(name) >= 8 && name[:8] == "pg_temp_"
}

// introspect builds the full entity list for a database: tables, views,
// materialized views, and column-owned sequences, across every
// non-system schema, plus their dependency edges.
func introspect(ctx context.Context, conn *pgx.Conn) ([]*entity, error) {
	entities, oidByKey, err := introspectRelations(ctx, conn)
	if err != nil {
		return nil, err
	}
	if len(entities) == 0 {
		return nil, nil
	}

	if err := introspectColumns(ctx, conn, entities); err != nil {
		return nil, err
	}
	if err := introspectConstraintsAndIndexes(ctx, conn, entities); err != nil {
		return nil, err
	}
	if err := introspectPrimaryKeys(ctx, conn, entities); err != nil {
		return nil, err
	}
	if err := introspectViewDefs(ctx, conn, entities); err != nil {
		return nil, err
	}

	seqs, err := introspectSequences(ctx, conn)
	if err != nil {
		return nil, err
	}
	entities = append(entities, ownedSequences(entities, seqs)...)

	if err := introspectDependencies(ctx, conn, entities, oidByKey); err != nil {
		return nil, err
	}
	for _, e := range entities {
		e.createDeps = make(map[string]struct{}, len(e.dependsOn))
		for dep := range e.dependsOn {
			e.createDeps[dep] = struct{}{}
		}
	}
	if err := introspectForeignKeyDependencies(ctx, conn, entities); err != nil {
		return nil, err
	}

	return entities, nil
}

// ownedSequences returns the sequences of serial columns, which are
// created before their table, and gives each identity column its own.
func ownedSequences(entities, seqs []*entity) []*entity {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		byKey[e.key()] = e
	}
	var out []*entity
	for _, s := range seqs {
		owner := byKey[tablekey.Postgres(s.SeqOwnerSchema, s.SeqOwnerTable)]
		switch {
		case s.standalone() || owner == nil:
		case s.SeqIdentity:
			for i := range owner.Columns {
				if owner.Columns[i].Name == s.SeqOwnerColumn {
					owner.Columns[i].Sequence = s
				}
			}
		default:
			owner.addDependency(s.key())
			out = append(out, s)
		}
	}
	return out
}

// introspectRelations lists every table/partitioned-table/view/matview in
// a non-system schema, along with each one's OID (needed by the later
// per-entity introspection passes; not kept on entity itself since it's
// only meaningful within this one connection/transaction).
func introspectRelations(ctx context.Context, conn *pgx.Conn) ([]*entity, map[string]uint32, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, c.relkind, c.oid,
		       CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) ELSE '' END,
		       c.relispartition,
		       coalesce(pg_get_expr(c.relpartbound, c.oid), ''),
		       coalesce(c.reloptions, '{}')
		         || ARRAY(SELECT 'toast.' || o FROM pg_class tc, unnest(tc.reloptions) AS o WHERE tc.oid = c.reltoastrelid),
		       c.relpersistence = 'u' AND c.relkind = 'r',
		       coalesce((SELECT am.amname::text FROM pg_am am WHERE am.oid = c.relam AND c.relkind <> 'v'
		                 AND EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_am'::regclass AND d.objid = am.oid AND d.deptype = 'e')), ''),
		       CASE WHEN c.reloftype <> 0 THEN format_type(c.reloftype, NULL) ELSE '' END,
		       `+membershipColumns+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace`+membershipJoin+`
		WHERE c.relkind IN ('r', 'p', 'v', 'm')
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, nil, fmt.Errorf("query pg_class: %w", err)
	}
	defer rows.Close()

	var entities []*entity
	oidByKey := map[string]uint32{}
	partitions := map[string]bool{}
	for rows.Next() {
		var schema, name, relkind, partKey, partBound string
		var oid uint32
		var isPartition bool
		e := &entity{}
		if err := rows.Scan(&schema, &name, &relkind, &oid, &partKey, &isPartition, &partBound, &e.Options, &e.Unlogged, &e.AccessMethod, &e.OfType,
			&e.Extension, &e.Registered, &e.Condition); err != nil {
			return nil, nil, fmt.Errorf("scan pg_class row: %w", err)
		}
		if systemSchemas[schema] || isTempSchema(schema) {
			continue
		}

		var kind entityKind
		switch relkind {
		case "r", "p":
			kind = kindTable
		case "v":
			kind = kindView
		case "m":
			kind = kindMatview
		}

		e.Schema, e.Name, e.Kind, e.PartitionKey = schema, name, kind, partKey
		if isPartition {
			e.PartitionBound = partBound
			partitions[e.key()] = true
		}
		entities = append(entities, e)
		oidByKey[e.key()] = oid
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate pg_class: %w", err)
	}
	if err := introspectParents(ctx, conn, entities, partitions); err != nil {
		return nil, nil, err
	}
	return entities, oidByKey, nil
}

// introspectParents records, for every table that has one, the table it
// is a partition of or the tables it inherits from, and makes the child
// depend on each so that parents are created (and dropped) first.
func introspectParents(ctx context.Context, conn *pgx.Conn, entities []*entity, partitions map[string]bool) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		byKey[e.key()] = e
	}

	rows, err := conn.Query(ctx, `
		SELECT cn.nspname, c.relname, pn.nspname, p.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_namespace cn ON cn.oid = c.relnamespace
		JOIN pg_class p ON p.oid = i.inhparent
		JOIN pg_namespace pn ON pn.oid = p.relnamespace
		WHERE c.relkind IN ('r', 'p')
		ORDER BY cn.nspname, c.relname, i.inhseqno`)
	if err != nil {
		return fmt.Errorf("query pg_inherits: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var schema, name string
		var parent relRef
		if err := rows.Scan(&schema, &name, &parent.Schema, &parent.Name); err != nil {
			return fmt.Errorf("scan pg_inherits row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok {
			continue
		}
		if partitions[e.key()] {
			p := parent
			e.PartitionOf = &p
		} else {
			e.Inherits = append(e.Inherits, parent)
		}
		e.addDependency(parent.key())
	}
	return rows.Err()
}

// introspectColumns fills in Columns for every table entity.
func introspectColumns(ctx context.Context, conn *pgx.Conn, entities []*entity) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		if e.Kind == kindTable {
			byKey[e.key()] = e
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, a.attname,
		       format_type(a.atttypid, a.atttypmod),
		       a.attnotnull,
		       COALESCE(pg_get_expr(ad.adbin, ad.adrelid), ''),
		       COALESCE(col_description(a.attrelid, a.attnum), ''),
		       a.attidentity,
		       -- attgenerated came with PostgreSQL 12; read this way the
		       -- query also runs on a server that has no such column.
		       COALESCE(to_jsonb(a)->>'attgenerated', ''),
		       COALESCE(CASE WHEN a.attcollation <> 0 AND a.attcollation <> t.typcollation
		                     THEN `+collationName("a.attcollation")+` END, ''),
		       COALESCE((SELECT CASE WHEN con.conname <> c.relname || '_' || a.attname || '_not_null'
		                             THEN 'CONSTRAINT ' || quote_ident(con.conname) || ' ' ELSE '' END || 'NOT NULL'
		                        || CASE WHEN con.connoinherit THEN ' NO INHERIT' ELSE '' END
		                 FROM pg_constraint con WHERE con.conrelid = c.oid AND con.contype = 'n' AND con.conkey = ARRAY[a.attnum]), '')
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		WHERE c.relkind IN ('r', 'p')
		  AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY n.nspname, c.relname, a.attnum`)
	if err != nil {
		return fmt.Errorf("query pg_attribute: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var schema, name string
		var col column
		var identity, generated string
		if err := rows.Scan(&schema, &name, &col.Name, &col.Type, &col.NotNull, &col.Default, &col.Comment, &identity, &generated, &col.Collation, &col.NotNull18); err != nil {
			return fmt.Errorf("scan pg_attribute row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok {
			continue
		}
		switch identity {
		case "a":
			col.Identity = "ALWAYS"
		case "d":
			col.Identity = "BY DEFAULT"
		}
		col.Generated = generatedKind(generated)
		e.Columns = append(e.Columns, col)
	}
	return rows.Err()
}

// introspectConstraintsAndIndexes fills in Constraints (PK/UNIQUE/EXCLUDE/CHECK),
// ForeignKeys and IndexDefs for every table entity. The dependency edges
// that foreign keys add are read separately, by
// introspectForeignKeyDependencies.
func introspectConstraintsAndIndexes(ctx context.Context, conn *pgx.Conn, entities []*entity) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		if e.Kind == kindTable {
			byKey[e.key()] = e
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	conRows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, con.conname, pg_get_constraintdef(con.oid),
		       con.contype = 'f', con.conparentid <> 0,
		       con.contype IN ('c', 'n') AND NOT con.convalidated, con.conislocal,
		       CASE con.contype WHEN 'n' THEN (SELECT a.attname::text FROM pg_attribute a
		                                       WHERE a.attrelid = con.conrelid AND a.attnum = con.conkey[1]) ELSE '' END
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE (con.contype IN ('p', 'u', 'x', 'c', 'f')
		       -- PostgreSQL 18 has a NOT NULL that is not valid. The others
		       -- are written with their column.
		       OR con.contype = 'n' AND NOT con.convalidated)
		  -- A foreign key that references a partitioned table has one more
		  -- pg_constraint row per partition, on the same referencing
		  -- table. They are created by Postgres from the one real
		  -- constraint and must not be created again by name.
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint parent
		                  WHERE parent.oid = con.conparentid AND parent.conrelid = con.conrelid)
		ORDER BY n.nspname, c.relname, con.contype, con.conname`)
	if err != nil {
		return fmt.Errorf("query pg_constraint: %w", err)
	}
	defer conRows.Close()

	for conRows.Next() {
		var schema, name, conname, def string
		var notNull string // the column of a NOT NULL constraint
		var foreignKey, fromParent, notValid, local bool
		if err := conRows.Scan(&schema, &name, &conname, &def, &foreignKey, &fromParent, &notValid, &local, &notNull); err != nil {
			return fmt.Errorf("scan pg_constraint row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok {
			continue
		}
		for i := range e.Columns {
			if e.Columns[i].Name == notNull {
				e.Columns[i].NotNull, e.Columns[i].NotNull18 = false, ""
			}
		}
		switch {
		case notValid && !local:
			// Adding the parent's gives it to the child as well.
		case notValid:
			e.NotValid = append(e.NotValid, namedDef{Name: conname, Def: def})
		case !foreignKey:
			e.Constraints = append(e.Constraints, namedDef{Name: conname, Def: def})
		case fromParent:
			// A partition's copy of its parent's foreign key. Adding
			// the parent's, after the partitions are attached, creates
			// it; adding it by name as well would fail.
		default:
			e.ForeignKeys = append(e.ForeignKeys, namedDef{Name: conname, Def: def})
		}
	}
	if err := conRows.Err(); err != nil {
		return fmt.Errorf("iterate pg_constraint: %w", err)
	}

	// Indexes not already backing a constraint above (pg_get_indexdef
	// gives a full CREATE INDEX statement, ready to emit standalone).
	// Matched by OID (via pg_index/pg_constraint.conindid), not by name,
	// since names alone aren't reliably joinable across schemas. A foreign
	// key has a conindid too, that of the unique index it refers to: only
	// the constraints that make their index count (bug 0026).
	idxRows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class c ON c.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p')
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.oid AND con.contype IN ('p', 'u', 'x'))
		ORDER BY n.nspname, c.relname, i.relname`)
	if err != nil {
		return fmt.Errorf("query pg_index: %w", err)
	}
	defer idxRows.Close()

	for idxRows.Next() {
		var schema, name, def string
		if err := idxRows.Scan(&schema, &name, &def); err != nil {
			return fmt.Errorf("scan pg_index row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok {
			continue
		}
		e.IndexDefs = append(e.IndexDefs, def)
	}
	return idxRows.Err()
}

// introspectPrimaryKeys fills in PrimaryKey (falling back to the first
// usable unique index's columns) for every table entity -- this is the
// chunking key --format=native uses.
func introspectPrimaryKeys(ctx context.Context, conn *pgx.Conn, entities []*entity) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		if e.Kind == kindTable {
			byKey[e.key()] = e
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, con.contype, array_agg(a.attname ORDER BY k.ord)
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
		WHERE con.contype IN ('p', 'u')
		GROUP BY n.nspname, c.relname, con.contype, con.oid
		ORDER BY n.nspname, c.relname, con.contype`) // 'p' sorts before 'u', so a PK wins if both exist
	if err != nil {
		return fmt.Errorf("query pg_constraint (keys): %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var schema, name, contype string
		var cols []string
		if err := rows.Scan(&schema, &name, &contype, &cols); err != nil {
			return fmt.Errorf("scan key row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok || len(e.PrimaryKey) > 0 {
			continue // already have a PK (or an earlier, preferred unique key)
		}
		e.PrimaryKey = cols
	}
	return rows.Err()
}

// introspectViewDefs fills in ViewDef for every view/matview entity.
func introspectViewDefs(ctx context.Context, conn *pgx.Conn, entities []*entity) error {
	for _, e := range entities {
		if e.Kind != kindView && e.Kind != kindMatview {
			continue
		}
		var def string
		err := conn.QueryRow(ctx, `SELECT pg_get_viewdef(($1 || '.' || $2)::regclass, true)`, quoteIdent(e.Schema), quoteIdent(e.Name)).Scan(&def)
		if err != nil {
			return fmt.Errorf("pg_get_viewdef(%s.%s): %w", e.Schema, e.Name, err)
		}
		e.ViewDef = def
	}
	return nil
}

// introspectDependencies fills in dependsOn edges for views/matviews (the
// tables/views they select from) via pg_depend/pg_rewrite.
func introspectDependencies(ctx context.Context, conn *pgx.Conn, entities []*entity, oidByKey map[string]uint32) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		byKey[e.key()] = e
	}
	byOID := make(map[uint32]*entity, len(oidByKey))
	for key, oid := range oidByKey {
		if e, ok := byKey[key]; ok {
			byOID[oid] = e
		}
	}

	rows, err := conn.Query(ctx, `
		SELECT DISTINCT r.ev_class, d.refobjid
		FROM pg_depend d
		JOIN pg_rewrite r ON r.oid = d.objid
		WHERE d.deptype = 'n'
		  AND d.classid = 'pg_rewrite'::regclass
		  AND r.ev_class != d.refobjid`)
	if err != nil {
		return fmt.Errorf("query pg_depend: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var depOID, refOID uint32
		if err := rows.Scan(&depOID, &refOID); err != nil {
			return fmt.Errorf("scan pg_depend row: %w", err)
		}
		dep, depOK := byOID[depOID]
		ref, refOK := byOID[refOID]
		if !depOK || !refOK {
			continue // outside our schema set (e.g. a system catalog view)
		}
		dep.addDependency(ref.key())
	}
	return rows.Err()
}

// introspectForeignKeyDependencies adds a dependency edge from each table
// to every table its foreign keys reference, so a child table's parent is
// always created first.
func introspectForeignKeyDependencies(ctx context.Context, conn *pgx.Conn, entities []*entity) error {
	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		byKey[e.key()] = e
	}

	rows, err := conn.Query(ctx, `
		SELECT cn.nspname, c.relname, fn.nspname, fc.relname
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace cn ON cn.oid = c.relnamespace
		JOIN pg_class fc ON fc.oid = con.confrelid
		JOIN pg_namespace fn ON fn.oid = fc.relnamespace
		WHERE con.contype = 'f'`)
	if err != nil {
		return fmt.Errorf("query FK constraints: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var schema, name, refSchema, refName string
		if err := rows.Scan(&schema, &name, &refSchema, &refName); err != nil {
			return fmt.Errorf("scan FK row: %w", err)
		}
		e, ok := byKey[tablekey.Postgres(schema, name)]
		if !ok {
			continue
		}
		e.addDependency(tablekey.Postgres(refSchema, refName))
	}
	return rows.Err()
}
