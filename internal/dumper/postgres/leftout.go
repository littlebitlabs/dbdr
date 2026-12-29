package postgres

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// leftOut is one kind of object the source database has and a schema
// dump does not write, with the names of the objects of that kind.
type leftOut struct {
	Kind  string
	Names []string
	// Count is how many there are, where naming each would help nobody.
	Count int
	// Usual: every database has it, so --strict-schema does not fail on it.
	Usual bool
}

// leftOutQuery lists, by kind and name, what a schema dump leaves out
// (issue #39). Objects that belong to an extension are not listed one by
// one: the extension is written, and creates them.
//
// Extensions, types, functions, triggers, standalone sequences, policies,
// owners and grants used to be on this list and are now dumped (issue
// #23). What is left is what dbdr still does not write.
var leftOutQuery = `
WITH ns AS (
	SELECT oid, nspname FROM pg_namespace
	WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname NOT LIKE 'pg\_%'
)
SELECT 'foreign table' AS kind, ns.nspname || '.' || c.relname AS name, c.oid AS rel
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace WHERE c.relkind = 'f'
UNION ALL
SELECT 'aggregate (ordered-set, moving, or with a sort operator)',
       ns.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')', NULL::oid
FROM pg_aggregate a JOIN pg_proc p ON p.oid = a.aggfnoid JOIN ns ON ns.oid = p.pronamespace
WHERE ` + unsupportedAggregate + `
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
UNION ALL
SELECT 'range type with a canonical function', ns.nspname || '.' || t.typname, NULL
FROM pg_range r JOIN pg_type t ON t.oid = r.rngtypid JOIN ns ON ns.oid = t.typnamespace
WHERE r.rngcanonical::oid <> 0
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
UNION ALL
SELECT 'rule', ns.nspname || '.' || c.relname || '.' || r.rulename, c.oid
FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN ns ON ns.oid = c.relnamespace
WHERE r.rulename <> '_RETURN'
UNION ALL
SELECT 'index on a materialized view', ns.nspname || '.' || i.relname, c.oid
FROM pg_index ix JOIN pg_class c ON c.oid = ix.indrelid AND c.relkind = 'm'
JOIN pg_class i ON i.oid = ix.indexrelid JOIN ns ON ns.oid = c.relnamespace
UNION ALL
SELECT 'operator', ns.nspname || '.' || o.oprname, NULL
FROM pg_operator o JOIN ns ON ns.oid = o.oprnamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_operator'::regclass AND d.objid = o.oid AND d.deptype = 'e')
UNION ALL
SELECT 'cast', format_type(c.castsource, NULL) || ' AS ' || format_type(c.casttarget, NULL), NULL
FROM pg_cast c
WHERE c.oid >= 16384
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_cast'::regclass AND d.objid = c.oid AND d.deptype IN ('e', 'i'))
UNION ALL
SELECT 'statistics object', ns.nspname || '.' || s.stxname, s.stxrelid
FROM pg_statistic_ext s JOIN ns ON ns.oid = s.stxnamespace
UNION ALL
SELECT 'event trigger', e.evtname::text, NULL
FROM pg_event_trigger e
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_event_trigger'::regclass AND d.objid = e.oid AND d.deptype = 'e')
UNION ALL
SELECT 'publication', p.pubname::text, NULL FROM pg_publication p
UNION ALL
SELECT 'foreign server', s.srvname::text, NULL FROM pg_foreign_server s
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_foreign_server'::regclass AND d.objid = s.oid AND d.deptype = 'e')
UNION ALL
SELECT 'default privileges', coalesce(n.nspname, '(every schema)') || ' for role ' || pg_get_userbyid(d.defaclrole), NULL
FROM pg_default_acl d LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace
UNION ALL
SELECT 'foreign-data wrapper', w.fdwname::text, NULL FROM pg_foreign_data_wrapper w
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_foreign_data_wrapper'::regclass AND d.objid = w.oid AND d.deptype = 'e')
UNION ALL
-- Its options can hold a password, and are not read.
SELECT 'user mapping', 'server ' || m.srvname || ' for ' || coalesce(m.usename, 'public'), NULL FROM pg_user_mappings m
UNION ALL
SELECT 'text search configuration', ns.nspname || '.' || x.cfgname, NULL FROM pg_ts_config x JOIN ns ON ns.oid = x.cfgnamespace
WHERE ` + notExtensionMember("pg_ts_config", "x.oid") + `
UNION ALL
SELECT 'text search dictionary', ns.nspname || '.' || x.dictname, NULL FROM pg_ts_dict x JOIN ns ON ns.oid = x.dictnamespace
WHERE ` + notExtensionMember("pg_ts_dict", "x.oid") + `
UNION ALL
SELECT 'text search parser', ns.nspname || '.' || x.prsname, NULL FROM pg_ts_parser x JOIN ns ON ns.oid = x.prsnamespace
WHERE ` + notExtensionMember("pg_ts_parser", "x.oid") + `
UNION ALL
SELECT 'text search template', ns.nspname || '.' || x.tmplname, NULL FROM pg_ts_template x JOIN ns ON ns.oid = x.tmplnamespace
WHERE ` + notExtensionMember("pg_ts_template", "x.oid") + `
UNION ALL
SELECT 'operator class', ns.nspname || '.' || x.opcname || ' for ' || am.amname, NULL
FROM pg_opclass x JOIN ns ON ns.oid = x.opcnamespace JOIN pg_am am ON am.oid = x.opcmethod
WHERE ` + notExtensionMember("pg_opclass", "x.oid") + `
UNION ALL
SELECT 'operator family', ns.nspname || '.' || x.opfname || ' for ' || am.amname, NULL
FROM pg_opfamily x JOIN ns ON ns.oid = x.opfnamespace JOIN pg_am am ON am.oid = x.opfmethod
WHERE ` + notExtensionMember("pg_opfamily", "x.oid") + `
UNION ALL
SELECT 'conversion', ns.nspname || '.' || x.conname, NULL FROM pg_conversion x JOIN ns ON ns.oid = x.connamespace
WHERE ` + notExtensionMember("pg_conversion", "x.oid") + `
UNION ALL
SELECT 'language', x.lanname::text, NULL FROM pg_language x
WHERE x.lanispl AND x.oid >= 16384 AND ` + notExtensionMember("pg_language", "x.oid") + `
UNION ALL
SELECT 'transform', format_type(x.trftype, NULL) || ' for ' || l.lanname, NULL FROM pg_transform x JOIN pg_language l ON l.oid = x.trflang
WHERE ` + notExtensionMember("pg_transform", "x.oid") + `
UNION ALL
SELECT 'access method', x.amname::text, NULL FROM pg_am x
WHERE x.oid >= 16384 AND ` + notExtensionMember("pg_am", "x.oid") + `
UNION ALL
-- By column: the connection string can hold a password, and a login that is
-- not a superuser may not read it.
SELECT 'subscription', s.subname::text, NULL FROM pg_subscription s
WHERE s.subdbid = (SELECT oid FROM pg_database WHERE datname = current_database())
UNION ALL
-- A tablespace is part of the server. One that is missing would stop the
-- restore, so the table is written without it.
SELECT CASE WHEN c.relkind IN ('i', 'I') THEN 'index in a tablespace' WHEN c.relkind = 'm' THEN 'materialized view in a tablespace' ELSE 'table in a tablespace' END,
       ns.nspname || '.' || c.relname || ' in ' || ts.spcname, coalesce(ix.indrelid, c.oid)
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace JOIN pg_tablespace ts ON ts.oid = c.reltablespace
LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
WHERE c.relkind IN ('r', 'p', 'm', 'i', 'I')
UNION ALL
SELECT 'security label', x.provider || ' on ' || i.type || ' ' || i.identity, NULL
FROM (SELECT provider, classoid, objoid, objsubid FROM pg_seclabel
      UNION ALL
      SELECT provider, classoid, objoid, 0 FROM pg_shseclabel
      WHERE classoid = 'pg_database'::regclass AND objoid = (SELECT oid FROM pg_database WHERE datname = current_database())) x
CROSS JOIN LATERAL pg_identify_object(x.classoid, x.objoid, x.objsubid) i
UNION ALL
-- Names only: a setting can hold a secret.
SELECT 'setting of the database', split_part(cfg, '=', 1) || CASE WHEN s.setrole = 0 THEN '' ELSE ' for role ' || pg_get_userbyid(s.setrole) END, NULL
FROM pg_db_role_setting s, unnest(s.setconfig) AS cfg
WHERE s.setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())
UNION ALL
SELECT 'property of the database', x.what, NULL
FROM pg_database b CROSS JOIN LATERAL (VALUES
	('privileges', b.datacl IS NOT NULL),
	('connection limit ' || b.datconnlimit, b.datconnlimit >= 0)) AS x (what, is_set)
WHERE b.datname = current_database() AND x.is_set
UNION ALL
-- 10 is the superuser every server starts with.
SELECT 'owner of the database', pg_get_userbyid(b.datdba), NULL
FROM pg_database b WHERE b.datname = current_database() AND b.datdba <> 10
UNION ALL
SELECT 'privileges on an object of an extension', i.type || ' ' || i.identity, CASE WHEN x.classid = 'pg_class'::regclass THEN x.objid END
FROM (SELECT 'pg_class'::regclass AS classid, oid AS objid, relacl AS acl FROM pg_class
      UNION ALL SELECT 'pg_proc'::regclass, oid, proacl FROM pg_proc
      UNION ALL SELECT 'pg_type'::regclass, oid, typacl FROM pg_type) x
JOIN pg_depend d ON d.classid = x.classid AND d.objid = x.objid AND d.objsubid = 0 AND d.deptype = 'e'
CROSS JOIN LATERAL pg_identify_object(x.classid, x.objid, 0) i
WHERE x.acl IS NOT NULL
  AND x.acl::text IS DISTINCT FROM (SELECT ip.initprivs::text FROM pg_init_privs ip WHERE ip.classoid = x.classid AND ip.objoid = x.objid AND ip.objsubid = 0)`

// introspectLeftOut returns what the database has that a schema dump
// does not write, grouped by kind, kinds and names in order.
// keep says whether a line about this table concerns the dump: a table
// left out by --exclude-table is not missing from it.
func introspectLeftOut(ctx context.Context, conn *pgx.Conn, keep func(key, plain, name string) bool) ([]leftOut, error) {
	rows, err := conn.Query(ctx, `
		SELECT l.kind, l.name, coalesce(n.nspname, ''), coalesce(c.relname, '')
		FROM (`+leftOutQuery+`) l LEFT JOIN pg_class c ON c.oid = l.rel LEFT JOIN pg_namespace n ON n.oid = c.relnamespace
		ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("query objects a schema dump leaves out: %w", err)
	}
	defer rows.Close()

	var out []leftOut
	for rows.Next() {
		var kind, name, schema, table string
		if err := rows.Scan(&kind, &name, &schema, &table); err != nil {
			return nil, err
		}
		if table != "" && !keep(tablekey.Postgres(schema, table), schema+"."+table, table) {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Kind == kind {
			out[n-1].Names = append(out[n-1].Names, name)
		} else {
			out = append(out, leftOut{Kind: kind, Names: []string{name}, Usual: kind == "owner of the database"})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	large, err := largeObjects(ctx, conn)
	return append(out, large...), err
}

// largeObjects counts the large objects. They are rows, not schema, and
// no format of dbdr has them, so a dump of the data says so too.
func largeObjects(ctx context.Context, conn *pgx.Conn) ([]leftOut, error) {
	var n int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM pg_largeobject_metadata").Scan(&n); err != nil {
		return nil, fmt.Errorf("count large objects: %w", err)
	}
	if n == 0 {
		return nil, nil
	}
	return []leftOut{{Kind: "large object", Count: n}}, nil
}

// unreadSequences lists the sequences written without their value.
func unreadSequences(seqs []*entity) []leftOut {
	var names []string
	for _, s := range seqs {
		if s.SeqUnread {
			names = append(names, s.plainName())
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return []leftOut{{Kind: "value of a sequence (the login may not read it, or this is a standby)", Names: names}}
}

// reportLeftOut says what is left out on the terminal and in the manifest.
func reportLeftOut(cfg *config.Config, what string, items []leftOut) {
	fmt.Fprintf(safe.Stderr, "note: database %q has %s:\n", cfg.Database, what)
	for _, line := range leftOutLines(items) {
		cfg.Report.AddLeftOut(cfg.Database, line)
		fmt.Fprintf(safe.Stderr, "  %s\n", line)
	}
}

// reportLargeObjects is for a dump of the data alone. With a schema file
// in the same run, that has the line.
func reportLargeObjects(ctx context.Context, conn *pgx.Conn, cfg *config.Config) error {
	if cfg.SchemaOutput != "" && cfg.Format == config.FormatNative {
		return nil
	}
	large, err := largeObjects(ctx, conn)
	if err != nil || len(large) == 0 {
		return err
	}
	reportLeftOut(cfg, "rows this dump does not hold", large)
	return nil
}

// leftOutLines is the report of what is left out, one line per kind,
// each object by name: "trigger (2): public.orders.audit, public.t.x".
func leftOutLines(items []leftOut) []string {
	lines := make([]string, 0, len(items))
	for _, it := range items {
		if it.Count > 0 {
			lines = append(lines, fmt.Sprintf("%s (%d)", it.Kind, it.Count))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s (%d): %s", it.Kind, len(it.Names), strings.Join(it.Names, ", ")))
	}
	return lines
}

// leftOutError is what --strict-schema turns the report into.
func leftOutError(database string, items []leftOut) error {
	items = slices.DeleteFunc(slices.Clone(items), func(it leftOut) bool { return it.Usual })
	if len(items) == 0 {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("--strict-schema: database %q has objects a schema dump does not write, and nothing was written:\n  %s\nTo dump all the same, leave out --strict-schema: the schema file then names them in its header, for you to recreate",
		database, strings.Join(leftOutLines(items), "\n  ")))
}
