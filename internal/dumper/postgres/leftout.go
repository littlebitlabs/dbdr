package postgres

import (
	"context"
	"fmt"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"strings"

	"github.com/jackc/pgx/v5"
)

// leftOut is one kind of object the source database has and a schema
// dump does not write, with the names of the objects of that kind.
type leftOut struct {
	Kind  string
	Names []string
}

// leftOutQuery lists, by kind and name, what a schema dump leaves out
// (issue #39). Objects that belong to an extension are not listed one by
// one: the extension is written, and creates them.
//
// Extensions, types, functions, triggers, standalone sequences, policies,
// owners and grants used to be on this list and are now dumped (issue
// #23). What is left is what dbdr still does not write.
const leftOutQuery = `
WITH ns AS (
	SELECT oid, nspname FROM pg_namespace
	WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname NOT LIKE 'pg\_%'
)
SELECT 'foreign table' AS kind, ns.nspname || '.' || c.relname AS name
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace WHERE c.relkind = 'f'
UNION ALL
SELECT 'aggregate (ordered-set, moving, or with a sort operator)',
       ns.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')'
FROM pg_aggregate a JOIN pg_proc p ON p.oid = a.aggfnoid JOIN ns ON ns.oid = p.pronamespace
WHERE ` + unsupportedAggregate + `
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
UNION ALL
SELECT 'range type with a canonical function', ns.nspname || '.' || t.typname
FROM pg_range r JOIN pg_type t ON t.oid = r.rngtypid JOIN ns ON ns.oid = t.typnamespace
WHERE r.rngcanonical::oid <> 0
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
UNION ALL
SELECT 'rule', ns.nspname || '.' || c.relname || '.' || r.rulename
FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN ns ON ns.oid = c.relnamespace
WHERE r.rulename <> '_RETURN'
UNION ALL
SELECT 'index on a materialized view', ns.nspname || '.' || i.relname
FROM pg_index ix JOIN pg_class c ON c.oid = ix.indrelid AND c.relkind = 'm'
JOIN pg_class i ON i.oid = ix.indexrelid JOIN ns ON ns.oid = c.relnamespace
UNION ALL
SELECT 'operator', ns.nspname || '.' || o.oprname
FROM pg_operator o JOIN ns ON ns.oid = o.oprnamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_operator'::regclass AND d.objid = o.oid AND d.deptype = 'e')
UNION ALL
SELECT 'cast', format_type(c.castsource, NULL) || ' AS ' || format_type(c.casttarget, NULL)
FROM pg_cast c
WHERE c.oid >= 16384
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_cast'::regclass AND d.objid = c.oid AND d.deptype IN ('e', 'i'))
UNION ALL
SELECT 'collation', ns.nspname || '.' || co.collname
FROM pg_collation co JOIN ns ON ns.oid = co.collnamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_collation'::regclass AND d.objid = co.oid AND d.deptype = 'e')
UNION ALL
SELECT 'statistics object', ns.nspname || '.' || s.stxname
FROM pg_statistic_ext s JOIN ns ON ns.oid = s.stxnamespace
UNION ALL
SELECT 'event trigger', e.evtname::text
FROM pg_event_trigger e
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_event_trigger'::regclass AND d.objid = e.oid AND d.deptype = 'e')
UNION ALL
SELECT 'publication', p.pubname::text FROM pg_publication p
UNION ALL
SELECT 'foreign server', s.srvname::text FROM pg_foreign_server s
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_foreign_server'::regclass AND d.objid = s.oid AND d.deptype = 'e')
UNION ALL
SELECT 'default privileges', coalesce(n.nspname, '(every schema)') || ' for role ' || pg_get_userbyid(d.defaclrole)
FROM pg_default_acl d LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace
ORDER BY 1, 2`

// introspectLeftOut returns what the database has that a schema dump
// does not write, grouped by kind, kinds and names in order.
func introspectLeftOut(ctx context.Context, conn *pgx.Conn) ([]leftOut, error) {
	rows, err := conn.Query(ctx, leftOutQuery)
	if err != nil {
		return nil, fmt.Errorf("query objects a schema dump leaves out: %w", err)
	}
	defer rows.Close()

	var out []leftOut
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].Kind == kind {
			out[n-1].Names = append(out[n-1].Names, name)
		} else {
			out = append(out, leftOut{Kind: kind, Names: []string{name}})
		}
	}
	return out, rows.Err()
}

// leftOutLines is the report of what is left out, one line per kind,
// each object by name: "trigger (2): public.orders.audit, public.t.x".
func leftOutLines(items []leftOut) []string {
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, fmt.Sprintf("%s (%d): %s", it.Kind, len(it.Names), strings.Join(it.Names, ", ")))
	}
	return lines
}

// leftOutError is what --strict-schema turns the report into.
func leftOutError(database string, items []leftOut) error {
	if len(items) == 0 {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("--strict-schema: database %q has objects a schema dump does not write, and nothing was written:\n  %s",
		database, strings.Join(leftOutLines(items), "\n  ")))
}
