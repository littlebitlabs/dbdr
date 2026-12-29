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

	seqEntities, err := introspectOwnedSequences(ctx, conn, entities)
	if err != nil {
		return nil, err
	}
	entities = append(entities, seqEntities...)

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
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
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
		var options []string
		if err := rows.Scan(&schema, &name, &relkind, &oid, &partKey, &isPartition, &partBound, &options); err != nil {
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

		e := &entity{Schema: schema, Name: name, Kind: kind, PartitionKey: partKey, Options: options}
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
		       COALESCE(to_jsonb(a)->>'attgenerated', '')
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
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
		if err := rows.Scan(&schema, &name, &col.Name, &col.Type, &col.NotNull, &col.Default, &col.Comment, &identity, &generated); err != nil {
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

// introspectConstraintsAndIndexes fills in Constraints (PK/UNIQUE/CHECK),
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
		WHERE (con.contype IN ('p', 'u', 'c', 'f')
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
				e.Columns[i].NotNull = false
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
	// since names alone aren't reliably joinable across schemas.
	idxRows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class c ON c.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p')
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.oid)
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

// introspectOwnedSequences finds sequences owned by a plain (non-identity)
// column default -- classic SERIAL -- and returns them as their own
// entities. Identity-column sequences (attidentity != ”) are implicit in
// the column's GENERATED ... AS IDENTITY clause and don't need one.
func introspectOwnedSequences(ctx context.Context, conn *pgx.Conn, entities []*entity) ([]*entity, error) {
	rows, err := conn.Query(ctx, `
		SELECT sn.nspname, s.relname, tn.nspname, t.relname, a.attname,
		       ps.data_type, ps.start_value, ps.min_value, ps.max_value,
		       ps.increment_by, ps.cycle, ps.last_value
		FROM pg_class s
		JOIN pg_namespace sn ON sn.oid = s.relnamespace
		JOIN pg_depend d ON d.objid = s.oid AND d.deptype = 'a'
		JOIN pg_class t ON t.oid = d.refobjid
		JOIN pg_namespace tn ON tn.oid = t.relnamespace
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
		JOIN pg_sequences ps ON ps.schemaname = sn.nspname AND ps.sequencename = s.relname
		WHERE s.relkind = 'S' AND a.attidentity = ''`)
	if err != nil {
		return nil, fmt.Errorf("query owned sequences: %w", err)
	}
	defer rows.Close()

	byKey := make(map[string]*entity, len(entities))
	for _, e := range entities {
		byKey[e.key()] = e
	}

	var seqs []*entity
	for rows.Next() {
		se := &entity{Kind: kindSequence}
		var lastValue *int64
		if err := rows.Scan(&se.Schema, &se.Name, &se.SeqOwnerSchema, &se.SeqOwnerTable, &se.SeqOwnerColumn,
			&se.SeqDataType, &se.SeqStart, &se.SeqMin, &se.SeqMax, &se.SeqIncrement, &se.SeqCycle, &lastValue); err != nil {
			return nil, fmt.Errorf("scan owned sequence row: %w", err)
		}
		if lastValue != nil {
			se.SeqLastValue = *lastValue
		} else {
			se.SeqLastValue = se.SeqStart
		}
		seqs = append(seqs, se)
		if owner, ok := byKey[tablekey.Postgres(se.SeqOwnerSchema, se.SeqOwnerTable)]; ok {
			owner.addDependency(se.key())
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate owned sequences: %w", err)
	}
	return seqs, nil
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

// identitySeq is a GENERATED ... AS IDENTITY column's implicit sequence
// and its current value at dump time.
type identitySeq struct {
	SeqName   string // schema-qualified, quoted -- e.g. `"shop"."products_id_seq"`
	TableKey  string // the owning table, as entity.key() spells it
	LastValue int64
}

// introspectIdentitySequences finds the implicit sequence backing every
// identity column and its current value. Unlike a classic owned (SERIAL)
// sequence, GENERATED ... AS IDENTITY creates its backing sequence purely
// as a side effect of the column definition -- there's no separate CREATE
// SEQUENCE to emit for it, but its counter still needs to be restored to
// match the dumped data (COPY doesn't advance an identity sequence the
// way a normal INSERT would), via a setval() deferred until after the
// owning table exists, same pass as ownedByStatement.
func introspectIdentitySequences(ctx context.Context, conn *pgx.Conn) ([]identitySeq, error) {
	// Resolved by OID (via a regclass cast) rather than by parsing
	// pg_get_serial_sequence()'s text output, so there's no need to
	// hand-parse its schema-qualified, sometimes-quoted result.
	rows, err := conn.Query(ctx, `
		SELECT sn.nspname, sc.relname, ps.last_value, `+tablekey.PostgresSQL("n.nspname", "c.relname")+`
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class sc ON sc.oid = pg_get_serial_sequence(
		       quote_ident(n.nspname) || '.' || quote_ident(c.relname), a.attname)::regclass
		JOIN pg_namespace sn ON sn.oid = sc.relnamespace
		JOIN pg_sequences ps ON ps.schemaname = sn.nspname AND ps.sequencename = sc.relname
		WHERE a.attidentity != '' AND a.attnum > 0 AND NOT a.attisdropped
		  AND c.relkind IN ('r', 'p')`)
	if err != nil {
		return nil, fmt.Errorf("query identity sequences: %w", err)
	}
	defer rows.Close()

	var seqs []identitySeq
	for rows.Next() {
		var schema, name string
		var lastValue *int64
		var tableKey string
		if err := rows.Scan(&schema, &name, &lastValue, &tableKey); err != nil {
			return nil, fmt.Errorf("scan identity sequence row: %w", err)
		}
		s := identitySeq{SeqName: quoteIdent(schema) + "." + quoteIdent(name), TableKey: tableKey}
		if lastValue != nil {
			s.LastValue = *lastValue
		} else {
			s.LastValue = 1 // never called yet -- no rows inserted through identity generation
		}
		seqs = append(seqs, s)
	}
	return seqs, rows.Err()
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
