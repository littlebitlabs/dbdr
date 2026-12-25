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
// one: the extension is. plpgsql is in every database and is not listed.
//
// Ownership is reported as the roles, other than the one dbdr connected
// as, that own a relation: a restore creates every object as the role
// that runs it.
const leftOutQuery = `
WITH ns AS (
	SELECT oid, nspname FROM pg_namespace
	WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname NOT LIKE 'pg\_%'
)
SELECT 'extension' AS kind, e.extname::text AS name
FROM pg_extension e WHERE e.extname <> 'plpgsql'
UNION ALL
SELECT CASE p.prokind WHEN 'p' THEN 'procedure' WHEN 'a' THEN 'aggregate' ELSE 'function' END,
       ns.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')'
FROM pg_proc p JOIN ns ON ns.oid = p.pronamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
UNION ALL
SELECT 'trigger', ns.nspname || '.' || c.relname || '.' || t.tgname
FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN ns ON ns.oid = c.relnamespace
WHERE NOT t.tgisinternal
UNION ALL
SELECT 'standalone sequence', ns.nspname || '.' || c.relname
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
WHERE c.relkind = 'S'
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i', 'e'))
UNION ALL
SELECT CASE t.typtype WHEN 'e' THEN 'enum type' WHEN 'd' THEN 'domain' WHEN 'r' THEN 'range type' ELSE 'composite type' END,
       ns.nspname || '.' || t.typname
FROM pg_type t JOIN ns ON ns.oid = t.typnamespace
WHERE (t.typtype IN ('e', 'd', 'r')
       OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c')))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
UNION ALL
SELECT 'row-level policy', ns.nspname || '.' || c.relname || '.' || p.polname
FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN ns ON ns.oid = c.relnamespace
UNION ALL
SELECT 'foreign table', ns.nspname || '.' || c.relname
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace WHERE c.relkind = 'f'
UNION ALL
SELECT 'grants on', ns.nspname || '.' || c.relname
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND c.relacl IS NOT NULL
UNION ALL
SELECT DISTINCT 'owner other than ' || current_user, pg_get_userbyid(c.relowner)::text
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND pg_get_userbyid(c.relowner) <> current_user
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
