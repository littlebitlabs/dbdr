package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// What a table or view has beyond what its CREATE statement can say
// (bug 0026). Each is one ALTER statement, listed under its table so that
// a table filter applies to it.

// tableStatement is one statement about one table, view or index of it.
type tableStatement struct {
	Table string // key
	SQL   string
}

func statementsFor(all []tableStatement, inFile map[string]bool) []string {
	var out []string
	for _, s := range all {
		if inFile[s.Table] {
			out = append(out, s.SQL)
		}
	}
	return out
}

// columnDetail is what one column has that a new one would not.
type columnDetail struct {
	Relation    relRef
	Name        string
	Storage     string // pg_attribute.attstorage if not the type's own: p, e, m or x
	Compression string // pg_attribute.attcompression: p, l or ""
	Statistics  *int
	Options     []string
	ViewDefault string
}

func columnDetailStatements(c columnDetail) []string {
	column := fmt.Sprintf("ALTER TABLE ONLY %s ALTER COLUMN %s ", c.Relation.qualifiedName(), quoteIdent(c.Name))
	var out []string
	if c.ViewDefault != "" {
		out = append(out, column+"SET DEFAULT "+c.ViewDefault)
	}
	if s := map[string]string{"p": "PLAIN", "e": "EXTERNAL", "m": "MAIN", "x": "EXTENDED"}[c.Storage]; s != "" {
		out = append(out, column+"SET STORAGE "+s)
	}
	if s := map[string]string{"p": "pglz", "l": "lz4"}[c.Compression]; s != "" {
		// PostgreSQL 14, and lz4 only if the server is built with it.
		out = append(out, optional(column+"SET COMPRESSION "+s))
	}
	if c.Statistics != nil {
		out = append(out, column+fmt.Sprintf("SET STATISTICS %d", *c.Statistics))
	}
	if options := settableOptions(c.Options); len(options) > 0 {
		out = append(out, column+"SET ("+optionList(options)+")")
	}
	return out
}

// settableOptions leaves out pg_attver, which PostgreSQL 18.7 keeps among
// the options of every column. It is the server's own: pg_dump does not
// write it, and on a column of a view the server refuses it (bug 0035).
func settableOptions(options []string) []string {
	var out []string
	for _, o := range options {
		if !strings.HasPrefix(o, "pg_attver=") {
			out = append(out, o)
		}
	}
	return out
}

// introspectColumnDetails reads them for tables, views and materialized
// views. The columns read as JSON are not in every version.
func introspectColumnDetails(ctx context.Context, conn *pgx.Conn) ([]tableStatement, error) {
	rows, err := conn.Query(ctx, `
		SELECT * FROM (
			SELECT n.nspname, c.relname, a.attname,
			       CASE WHEN a.attstorage <> t.typstorage AND c.relkind <> 'v' THEN a.attstorage::text ELSE '' END AS storage,
			       coalesce(to_jsonb(a)->>'attcompression', '') AS compression,
			       nullif((to_jsonb(a)->>'attstattarget')::int, -1) AS stats,
			       coalesce(a.attoptions, '{}') AS options,
			       CASE WHEN c.relkind = 'v' THEN coalesce(pg_get_expr(ad.adbin, ad.adrelid), '') ELSE '' END AS viewdefault
			FROM pg_attribute a
			JOIN pg_class c ON c.oid = a.attrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_type t ON t.oid = a.atttypid
			LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
			WHERE c.relkind IN ('r', 'p', 'v', 'm') AND a.attnum > 0 AND NOT a.attisdropped AND `+userNamespace+`
			ORDER BY n.nspname, c.relname, a.attnum
		) d WHERE storage <> '' OR compression <> '' OR stats IS NOT NULL OR options <> '{}' OR viewdefault <> ''`)
	if err != nil {
		return nil, fmt.Errorf("query column details: %w", err)
	}
	defer rows.Close()
	var out []tableStatement
	for rows.Next() {
		var c columnDetail
		if err := rows.Scan(&c.Relation.Schema, &c.Relation.Name, &c.Name, &c.Storage, &c.Compression, &c.Statistics, &c.Options, &c.ViewDefault); err != nil {
			return nil, fmt.Errorf("scan column details: %w", err)
		}
		for _, s := range columnDetailStatements(c) {
			out = append(out, tableStatement{c.Relation.key(), s})
		}
	}
	return out, rows.Err()
}

// introspectIndexDetails reads what can only be said once the indexes
// exist: the one a table is clustered on, the one that identifies its
// rows to a subscriber, and statistics targets of indexed expressions.
func introspectIndexDetails(ctx context.Context, conn *pgx.Conn) ([]tableStatement, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, x.sql
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL (
			SELECT 1 AS ord, format('ALTER TABLE ONLY %I.%I CLUSTER ON %I', n.nspname, c.relname, i.relname) AS sql
			FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid
			WHERE ix.indrelid = c.oid AND ix.indisclustered
			UNION ALL
			SELECT 2, format('ALTER TABLE ONLY %I.%I REPLICA IDENTITY USING INDEX %I', n.nspname, c.relname, i.relname)
			FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid
			WHERE ix.indrelid = c.oid AND ix.indisreplident AND c.relreplident = 'i'
			UNION ALL
			SELECT 2, format('ALTER TABLE ONLY %I.%I REPLICA IDENTITY %s', n.nspname, c.relname,
			                 CASE c.relreplident WHEN 'n' THEN 'NOTHING' ELSE 'FULL' END)
			WHERE c.relreplident IN ('n', 'f')
			UNION ALL
			SELECT 3, format('ALTER INDEX %I.%I ALTER COLUMN %s SET STATISTICS %s', n.nspname, i.relname, a.attnum, to_jsonb(a)->>'attstattarget')
			FROM pg_index ix JOIN pg_class i ON i.oid = ix.indexrelid JOIN pg_attribute a ON a.attrelid = i.oid
			WHERE ix.indrelid = c.oid AND (to_jsonb(a)->>'attstattarget')::int >= 0
		) x
		WHERE c.relkind IN ('r', 'p') AND `+userNamespace+`
		ORDER BY n.nspname, c.relname, x.ord, x.sql`)
	if err != nil {
		return nil, fmt.Errorf("query index details: %w", err)
	}
	defer rows.Close()
	var out []tableStatement
	for rows.Next() {
		var r relRef
		var sql string
		if err := rows.Scan(&r.Schema, &r.Name, &sql); err != nil {
			return nil, err
		}
		out = append(out, tableStatement{r.key(), sql})
	}
	return out, rows.Err()
}

// comment is a comment on one object of the file.
type comment struct {
	Type     string // as pg_identify_object says it: "table column", "function", ...
	Identity string // the object's name in SQL, as pg_identify_object gives it
	Text     string
	Table    string // key of the table or view it belongs to, or ""
	// Optional: the restore may not own the object, or the server not have
	// it (see optional).
	Optional bool
}

// commentStatement is the COMMENT ON statement, or "" for a type of
// object no schema file has.
func commentStatement(c comment) string {
	s := commentSQL(c)
	if s != "" && c.Optional {
		s = optional(s)
	}
	return s
}

func commentSQL(c comment) string {
	kind := map[string]string{
		"table": "TABLE", "view": "VIEW", "materialized view": "MATERIALIZED VIEW", "sequence": "SEQUENCE", "index": "INDEX",
		"table column": "COLUMN", "view column": "COLUMN", "materialized view column": "COLUMN", "composite type column": "COLUMN",
		"table constraint": "CONSTRAINT", "domain constraint": "CONSTRAINT", "trigger": "TRIGGER", "policy": "POLICY",
		"function": "FUNCTION", "procedure": "PROCEDURE", "aggregate": "AGGREGATE",
		"type": "TYPE", "schema": "SCHEMA", "extension": "EXTENSION", "collation": "COLLATION",
	}[c.Type]
	name := c.Identity
	switch c.Type {
	case "database":
		// The database can be restored under another name.
		return "DO " + quoteLiteral("BEGIN EXECUTE pg_catalog.format('COMMENT ON DATABASE %I IS %L', pg_catalog.current_database(), "+quoteLiteral(c.Text)+"); END")
	case "aggregate":
		// CREATE and ALTER ROUTINE take "()" for one without arguments.
		if rest, ok := strings.CutSuffix(name, "()"); ok {
			name = rest + "(*)"
		}
	case "domain constraint":
		// "name on schema.domain", both as identifiers: the last " on "
		// outside quotes is the word.
		if at := lastWord(name, " on "); at >= 0 {
			name = name[:at] + " ON DOMAIN " + name[at+len(" on "):]
		}
	}
	if kind == "" {
		return ""
	}
	return fmt.Sprintf("COMMENT ON %s %s IS %s", kind, name, quoteLiteral(c.Text))
}

// lastWord is the index of the last word in s that is not inside a
// quoted identifier, or -1.
func lastWord(s, word string) int {
	at, quoted := -1, false
	for i := range len(s) {
		if s[i] == '"' {
			quoted = !quoted
		} else if !quoted && strings.HasPrefix(s[i:], word) {
			at = i
		}
	}
	return at
}

// introspectComments returns the comments on what a schema file holds.
// Those that every database or extension starts with are not written: to
// set them again could need rights the restore does not have. Those on what
// can be there before the restore, and belong to somebody else, are optional:
// the database, a schema, an extension. So is one on a NOT NULL constraint,
// which has a name only from PostgreSQL 18 on.
func introspectComments(ctx context.Context, conn *pgx.Conn) ([]comment, error) {
	rows, err := conn.Query(ctx, `
		WITH o AS (
			SELECT d.classoid, d.objoid, d.objsubid, d.description,
			       CASE d.classoid
			         WHEN 'pg_class'::regclass THEN coalesce((SELECT ix.indrelid FROM pg_index ix WHERE ix.indexrelid = d.objoid), d.objoid)
			         WHEN 'pg_constraint'::regclass THEN (SELECT nullif(con.conrelid, 0) FROM pg_constraint con WHERE con.oid = d.objoid)
			         WHEN 'pg_trigger'::regclass THEN (SELECT t.tgrelid FROM pg_trigger t WHERE t.oid = d.objoid)
			         WHEN 'pg_policy'::regclass THEN (SELECT p.polrelid FROM pg_policy p WHERE p.oid = d.objoid)
			       END AS rel
			FROM pg_description d
			WHERE d.classoid IN ('pg_class'::regclass, 'pg_constraint'::regclass, 'pg_trigger'::regclass, 'pg_policy'::regclass,
			                     'pg_proc'::regclass, 'pg_type'::regclass, 'pg_namespace'::regclass, 'pg_extension'::regclass, 'pg_collation'::regclass)
			  AND (d.objoid >= 16384 OR (d.classoid = 'pg_namespace'::regclass AND d.objoid = 'public'::regnamespace))
		)
		SELECT i.type, i.identity, o.description,
		       coalesce((SELECT `+tablekey.PostgresSQL("n.nspname", "c.relname")+`
		                 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = o.rel AND c.relkind <> 'c'), ''),
		       o.classoid = 'pg_class'::regclass AND i.type LIKE '%index' AND EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = o.rel AND c.relkind = 'm'),
		       o.classoid IN ('pg_namespace'::regclass, 'pg_extension'::regclass)
		         OR o.classoid = 'pg_constraint'::regclass AND EXISTS (SELECT 1 FROM pg_constraint con WHERE con.oid = o.objoid AND con.contype = 'n')
		FROM o CROSS JOIN LATERAL pg_identify_object(o.classoid, o.objoid, o.objsubid) i
		WHERE coalesce(i.schema, '') NOT IN ('pg_catalog', 'information_schema') AND coalesce(i.schema, '') NOT LIKE 'pg\_%'
		  AND NOT EXISTS (SELECT 1 FROM pg_depend xd WHERE xd.classid = o.classoid AND xd.objid = o.objoid AND xd.deptype = 'e')
		  AND NOT (o.classoid = 'pg_namespace'::regclass AND i.identity = 'public' AND o.description = 'standard public schema')
		  AND NOT (o.classoid = 'pg_extension'::regclass
		           AND (i.identity = 'plpgsql' OR EXISTS (SELECT 1 FROM pg_available_extensions x
		                WHERE quote_ident(x.name) = i.identity AND x.comment = o.description)))
		  -- What the left-out list names is not in the file.
		  AND NOT (o.classoid = 'pg_proc'::regclass AND EXISTS (SELECT 1 FROM pg_aggregate a WHERE a.aggfnoid = o.objoid AND `+unsupportedAggregate+`))
		  AND NOT (o.classoid = 'pg_type'::regclass AND EXISTS (SELECT 1 FROM pg_range r WHERE r.rngtypid = o.objoid AND r.rngcanonical::oid <> 0))
		UNION ALL
		SELECT 'database', quote_ident(b.datname), s.description, '', false, true
		FROM pg_shdescription s JOIN pg_database b ON b.oid = s.objoid AND s.classoid = 'pg_database'::regclass
		WHERE b.datname = current_database()
		ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("query comments: %w", err)
	}
	defer rows.Close()
	var out []comment
	for rows.Next() {
		var c comment
		var onMatviewIndex bool
		if err := rows.Scan(&c.Type, &c.Identity, &c.Text, &c.Table, &onMatviewIndex, &c.Optional); err != nil {
			return nil, err
		}
		if !onMatviewIndex {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// collation is what CREATE COLLATION needs.
type collation struct {
	Schema, Name     string
	Provider         string // pg_collation.collprovider: c, i or b
	Collate, CType   string // libc
	Locale           string // icu and builtin
	Rules            string
	Nondeterministic bool
}

func collationStatement(c collation) string {
	var o []string
	switch c.Provider {
	case "c":
		o = append(o, "PROVIDER = libc")
	case "i":
		o = append(o, "PROVIDER = icu")
	case "b":
		o = append(o, "PROVIDER = builtin")
	}
	switch {
	case c.Locale != "":
		o = append(o, "LOCALE = "+quoteLiteral(c.Locale))
	case c.Collate == c.CType:
		o = append(o, "LOCALE = "+quoteLiteral(c.Collate))
	default:
		o = append(o, "LC_COLLATE = "+quoteLiteral(c.Collate), "LC_CTYPE = "+quoteLiteral(c.CType))
	}
	if c.Nondeterministic {
		o = append(o, "DETERMINISTIC = false")
	}
	if c.Rules != "" {
		o = append(o, "RULES = "+quoteLiteral(c.Rules))
	}
	return fmt.Sprintf("CREATE COLLATION %s (%s)", qualified(c.Schema, c.Name), strings.Join(o, ", "))
}

// introspectCollations returns the collations made in the database. Up
// to PostgreSQL 14 an ICU locale was in collcollate, and from 17 on its
// column has another name.
func introspectCollations(ctx context.Context, conn *pgx.Conn) ([]*schemaItem, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.collname, c.collprovider::text, coalesce(c.collcollate, ''), coalesce(c.collctype, ''),
		       coalesce(j.j->>'colllocale', j.j->>'colliculocale', ''), coalesce(j.j->>'collicurules', ''),
		       NOT coalesce((j.j->>'collisdeterministic')::boolean, true)
		FROM pg_collation c JOIN pg_namespace n ON n.oid = c.collnamespace, LATERAL (SELECT to_jsonb(c) AS j) j
		WHERE `+userNamespace+` AND `+notExtensionMember("pg_collation", "c.oid"))
	if err != nil {
		return nil, fmt.Errorf("query collations: %w", err)
	}
	defer rows.Close()
	var out []*schemaItem
	for rows.Next() {
		var c collation
		if err := rows.Scan(&c.Schema, &c.Name, &c.Provider, &c.Collate, &c.CType, &c.Locale, &c.Rules, &c.Nondeterministic); err != nil {
			return nil, err
		}
		q := qualified(c.Schema, c.Name)
		out = append(out, &schemaItem{ID: "co:" + tablekey.Postgres(c.Schema, c.Name), Rank: rankCollation, Label: "Collation", Name: q,
			Create: collationStatement(c), Drop: "DROP COLLATION IF EXISTS " + q})
	}
	return out, rows.Err()
}

// databaseLocale is how the database stores and compares text, in one
// line: "encoding=UTF8 provider=c collate=en_US.utf8 ctype=en_US.utf8".
// A locale of ICU or of PostgreSQL itself follows as "locale=".
func databaseLocale(ctx context.Context, conn *pgx.Conn) (string, error) {
	return localeOf(ctx, conn, "current_database()")
}

func localeOf(ctx context.Context, conn *pgx.Conn, database string, args ...any) (string, error) {
	var s string
	err := conn.QueryRow(ctx, `
		SELECT concat_ws(' ', 'encoding=' || pg_encoding_to_char(b.encoding), 'provider=' || coalesce(j.j->>'datlocprovider', 'c'),
		                 'collate=' || b.datcollate, 'ctype=' || b.datctype,
		                 'locale=' || coalesce(j.j->>'datlocale', j.j->>'daticulocale'))
		FROM pg_database b, LATERAL (SELECT to_jsonb(b) AS j) j WHERE b.datname = `+database, args...).Scan(&s)
	if err != nil {
		return "", fmt.Errorf("read the locale of the database: %w", err)
	}
	return s, nil
}

// LocaleNote implements dumper.LocaleChecker. A database that is not
// there yet is created as a copy of template1.
func (d *Dumper) LocaleNote(ctx context.Context, database, source string) (string, error) {
	conn, err := d.ensureDB(ctx, maintenanceDatabase)
	if err != nil {
		return "", err
	}
	here, err := localeOf(ctx, conn, "coalesce((SELECT datname FROM pg_database WHERE datname = $1), 'template1')", database)
	if err != nil {
		return "", err
	}
	return localeNote(database, source, here), nil
}

func localeNote(database, source, here string) string {
	// libc knows en_US.utf8 and en_US.UTF-8 as the same.
	same := func(s string) string { return strings.ReplaceAll(strings.ToLower(s), "utf-8", "utf8") }
	if same(source) == same(here) {
		return ""
	}
	return fmt.Sprintf("the source database had %s, and %q has %s. Text can sort in another order, and an encoding that cannot hold a character refuses it. To have the source's, create the database with it before the restore (CREATE DATABASE ... TEMPLATE template0 ENCODING ... LOCALE ...)", source, database, here)
}
