package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// Objects that belong to an extension (bug 0032). CREATE EXTENSION makes
// them, so a schema file has none of them. What a user did to them is
// another matter: the rows of a table the extension registers
// (pg_extension_config_dump), the values of its sequences, privileges, and
// triggers with a function of the user's own.
//
// An extension registers a table with a condition, which says which rows
// are the user's: "WHERE NOT builtin", or "" for all of them. The others
// are there as soon as the extension is, so whatever looks at such a table
// looks through the condition.

// membership is what the catalogs say of a table that belongs to an
// extension.
type membership struct {
	Extension  string // "" if it belongs to none
	Registered bool
	Condition  string
}

// membershipColumns and membershipJoin add a relation's membership to a
// query; c is the pg_class alias.
const (
	membershipColumns = `coalesce(xt.extname, ''), xt.cond IS NOT NULL, coalesce(xt.cond, '')`
	membershipJoin    = `
		LEFT JOIN LATERAL (
			SELECT e.extname::text, (SELECT e.extcondition[i] FROM generate_subscripts(e.extconfig, 1) i WHERE e.extconfig[i] = c.oid) AS cond
			FROM pg_depend d JOIN pg_extension e ON e.oid = d.refobjid
			WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.objsubid = 0
			  AND d.refclassid = 'pg_extension'::regclass AND d.deptype = 'e'
		) xt ON true`
)

func membershipOf(ctx context.Context, conn *pgx.Conn, schema, name string) (membership, error) {
	var m membership
	err := conn.QueryRow(ctx, `SELECT `+membershipColumns+` FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace`+membershipJoin+`
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&m.Extension, &m.Registered, &m.Condition)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, fmt.Errorf("look up the extension of %s.%s: %w", schema, name, err)
	}
	return m, nil
}

// rowsWhere is a table's own rows for which condition holds, to read FROM.
func rowsWhere(schema, name, condition string) string {
	target := "ONLY " + quoteIdent(schema) + "." + quoteIdent(name)
	if condition == "" {
		return target
	}
	return "(SELECT * FROM " + target + " " + condition + "\n) AS " + quoteIdent(name)
}

// withoutMembers returns the entities without those that an extension
// makes. keepRows keeps the tables whose rows a dump of the data holds.
//
// A sequence that a user gave to an extension's table stands by itself:
// the column that owns it is not written.
func withoutMembers(entities []*entity, keepRows bool) []*entity {
	members := map[string]bool{}
	for _, e := range entities {
		if e.Extension != "" {
			members[e.key()] = true
		}
	}
	if len(members) == 0 {
		return entities
	}
	var out []*entity
	for _, e := range entities {
		if e.Extension != "" && !(keepRows && e.Registered && e.hasData()) {
			continue
		}
		if e.Kind == kindSequence && e.Extension == "" && members[tablekey.Postgres(e.SeqOwnerSchema, e.SeqOwnerTable)] {
			e.SeqOwnerSchema, e.SeqOwnerTable, e.SeqOwnerColumn = "", "", ""
		}
		out = append(out, e)
	}
	return out
}

// reportMemberRows names the rows of an extension's tables that a dump of
// the data does not hold: those of tables that the extension does not
// register, and those a condition does not select.
func reportMemberRows(ctx context.Context, conn *pgx.Conn, cfg *config.Config, entities []*entity) error {
	var unregistered, skipped []string
	for _, e := range entities {
		if e.Extension == "" || !e.hasData() || e.Registered && e.Condition == "" {
			continue
		}
		var readable bool
		if err := conn.QueryRow(ctx, "SELECT has_schema_privilege($1::text, 'USAGE') AND has_table_privilege($2::text, 'SELECT')", e.Schema, e.qualifiedName()).Scan(&readable); err != nil {
			return fmt.Errorf("%s: %w", e.qualifiedName(), err)
		}
		if !e.Registered {
			has := !readable // it is not known
			if readable {
				var err error
				if has, err = hasRows(ctx, conn, "ONLY "+e.qualifiedName()); err != nil {
					return fmt.Errorf("%s: %w", e.qualifiedName(), explainRowSecurity(err))
				}
			}
			if has {
				unregistered = append(unregistered, fmt.Sprintf("%s of %s", e.plainName(), e.Extension))
			}
			continue
		}
		if !readable {
			continue // reading it will fail, and say why
		}
		var n int64
		if err := conn.QueryRow(ctx, fmt.Sprintf("SELECT (SELECT count(*) FROM ONLY %s) - (SELECT count(*) FROM %s)", e.qualifiedName(), e.dataSource())).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", e.qualifiedName(), explainRowSecurity(err))
		}
		if n > 0 {
			skipped = append(skipped, fmt.Sprintf("%s %d", e.plainName(), n))
		}
	}
	var items []leftOut
	if len(unregistered) > 0 {
		items = append(items, leftOut{Kind: "table of an extension, with rows the extension does not mark for a dump", Names: unregistered})
	}
	if len(skipped) > 0 {
		items = append(items, leftOut{Kind: "table with rows the extension says are its own", Names: skipped})
	}
	if len(items) > 0 {
		reportLeftOut(cfg, "rows that belong to an extension and are not in this dump (a portable dump has them)", items)
	}
	return nil
}

// markedRows is where the rows of a table are that a dump holds, if the
// dump says that an extension registers the table. marked is false for any
// other table, and for one that the extension does not register here.
//
// The condition must be the one the dump was made with, since the rows
// were chosen by it. The two are compared as text; what runs is the
// catalog's own.
func markedRows(ctx context.Context, conn *pgx.Conn, cfg *config.Config, database, table, schema, name string) (condition string, marked bool, err error) {
	want, ok := cfg.ExtensionCondition(database, table)
	if !ok {
		return "", false, nil
	}
	m, err := membershipOf(ctx, conn, schema, name)
	if err != nil || !m.Registered {
		return "", false, err
	}
	if m.Condition != want {
		return "", false, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s.%s: extension %s marks the rows of a user with %s here, and the dump was made with %s. They may be two versions of the extension. Rows could be lost or doubled: create the version the source has, or leave the table out with --exclude-table",
			schema, name, m.Extension, conditionText(m.Condition), conditionText(want)))
	}
	return m.Condition, true, nil
}

func conditionText(condition string) string {
	if condition == "" {
		return "no condition"
	}
	return fmt.Sprintf("%q", condition)
}

// removeRows removes a table's own rows for which condition holds, and
// returns how many there were. It runs inside a transaction of the caller.
//
// No trigger fires, and nothing outside the table changes: if a foreign key
// of another table would remove or change rows there, it refuses.
func removeRows(ctx context.Context, conn *pgx.Conn, schema, name, condition string) (int64, error) {
	target := quoteIdent(schema) + "." + quoteIdent(name)
	// Rows whose COMMIT is going on are not seen yet, and a DELETE does not
	// wait for them. This does, and keeps others from adding some.
	if _, err := conn.Exec(ctx, "LOCK TABLE ONLY "+target+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return 0, err
	}
	has, err := hasRows(ctx, conn, rowsWhere(schema, name, condition))
	if err != nil || !has {
		return 0, err
	}
	rows, err := conn.Query(ctx, `
		SELECT DISTINCT quote_ident(n.nspname) || '.' || quote_ident(c.relname)
		FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE k.contype = 'f' AND k.confdeltype IN ('c', 'n', 'd') AND k.conrelid <> k.confrelid
		  AND k.confrelid = (SELECT t.oid FROM pg_class t JOIN pg_namespace tn ON tn.oid = t.relnamespace WHERE tn.nspname = $1 AND t.relname = $2)
		ORDER BY 1`, schema, name)
	if err != nil {
		return 0, err
	}
	referencing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, other := range referencing {
		has, err := hasRows(ctx, conn, other)
		if err != nil {
			return 0, err
		}
		if has {
			return 0, exitcode.Wrap(exitcode.Refused, fmt.Errorf("a foreign key of %s would change or remove its rows if those of %s were removed, so nothing was. Empty %s yourself, or leave %s out with --exclude-table", other, target, other, target))
		}
	}
	trigs, err := loadTriggers(ctx, conn, schema, name)
	if err != nil {
		return 0, fmt.Errorf("read the table's triggers: %w", err)
	}
	if err := switchTriggersOff(ctx, conn, trigs); err != nil {
		return 0, err
	}
	tag, err := conn.Exec(ctx, "DELETE FROM ONLY "+target+" WHERE ctid IN (SELECT ctid FROM ONLY "+target+" "+condition+"\n)")
	if err != nil {
		return 0, err
	}
	// A trigger cannot be switched on again while a deferred check waits.
	if _, err := conn.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), switchTriggersOn(ctx, conn, trigs)
}

// inTransaction runs do in a transaction of its own.
func inTransaction(ctx context.Context, conn *pgx.Conn, do func() error) error {
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		return err
	}
	err := do()
	if err == nil {
		_, err = conn.Exec(ctx, "COMMIT")
	}
	if err != nil && !conn.IsClosed() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
	}
	return err
}

// parseCreateExtension returns the name in a CREATE EXTENSION statement as
// extensionStatement writes it.
func parseCreateExtension(statement string) (name string, ok bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(statement), "CREATE EXTENSION IF NOT EXISTS \"")
	if !ok {
		return "", false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] != '"' {
			continue
		}
		if i+1 < len(rest) && rest[i+1] == '"' {
			i++
			continue
		}
		return strings.ReplaceAll(rest[:i], `""`, `"`), true
	}
	return "", false
}

// createExtension runs CREATE EXTENSION. If that makes the extension, the
// rows it brings that the dump holds too are removed in the same
// transaction: nobody else has seen them, and a restore that goes on after
// it was killed finds either no extension or tables without those rows, so
// there is nothing for it to remember. An extension that was there before
// keeps its rows.
func (d *Dumper) createExtension(ctx context.Context, conn *pgx.Conn, name, statement string) error {
	return inTransaction(ctx, conn, func() error {
		var there bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = $1)", name).Scan(&there); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, statement); err != nil || there {
			return err
		}
		// Last table first: the archive has a table after those that its
		// foreign keys need.
		for _, t := range slices.Backward(d.restore.ExtensionRows) {
			if t.Database != d.currentDatabase {
				continue
			}
			schema, table, err := tableOf(ctx, conn, &d.restore, t.Table)
			if err != nil {
				return err
			}
			m, err := membershipOf(ctx, conn, schema, table)
			if err != nil {
				return err
			}
			if m.Extension != name {
				continue
			}
			condition, marked, err := markedRows(ctx, conn, &d.restore, t.Database, t.Table, schema, table)
			if err != nil {
				return err
			}
			if !marked {
				continue
			}
			n, err := removeRows(ctx, conn, schema, table, condition)
			if err != nil {
				return fmt.Errorf("replace the rows that extension %s puts into %s.%s by those of the dump: %w", name, schema, table, err)
			}
			if n > 0 {
				fmt.Fprintf(safe.Stderr, "%s.%s: %d row(s) that extension %s came with are replaced by the dump's\n", schema, table, n, name)
			}
		}
		return nil
	})
}

// ExtensionOf is part of dumper.ExtensionTeller.
func (d *Dumper) ExtensionOf(ctx context.Context, cfg *config.Config, database, table string) (string, error) {
	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return "", err
	}
	schema, name, err := tableOf(ctx, conn, cfg, table)
	if err != nil {
		return "", err
	}
	m, err := membershipOf(ctx, conn, schema, name)
	return m.Extension, err
}

// Refused is part of dumper.ExtensionTeller. After a FATAL error the
// connection is gone, and the next statement would fail as well.
func (d *Dumper) Refused(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Severity == "ERROR"
}

// memberSequenceStatements sets the sequences of extensions whose value a
// dump holds, and names the others that were used.
func memberSequenceStatements(seqs []*entity) (stmts []string, unregistered []string) {
	for _, s := range seqs {
		switch {
		case s.Registered && !s.SeqUnread:
			// Always: the extension's script may have moved it.
			stmts = append(stmts, fmt.Sprintf("SELECT pg_catalog.setval(%s, %d, %t)", quoteLiteral(s.qualifiedName()), s.SeqLastValue, !s.SeqNeverCalled))
		case !s.Registered && !s.SeqUnread && !s.SeqNeverCalled:
			unregistered = append(unregistered, fmt.Sprintf("%s of %s", s.plainName(), s.Extension))
		}
	}
	return stmts, unregistered
}

// memberPrivilege is one privilege that a role has on an extension's object
// and did not have when the extension was created, or the other way round.
type memberPrivilege struct {
	Object    ownedObject
	Column    string
	Grantee   string // "" is PUBLIC
	Privilege string
	// Before and Now: whether the role had it, and with the grant option.
	Before, Now             bool
	BeforeOption, NowOption bool
}

// memberPrivilegeStatements turns the differences, in the order
// introspectMemberPrivileges returns them, into statements.
func memberPrivilegeStatements(privs []memberPrivilege) []string {
	var out []string
	type group struct{ start, end string }
	var last group
	var names []string
	flush := func() {
		if len(names) > 0 {
			out = append(out, last.start+strings.Join(names, ", ")+last.end)
		}
		names = nil
	}
	for _, p := range privs {
		on := " ON " + grant{Object: p.Object}.onClause()
		var g group
		switch {
		case p.Before && !p.Now:
			g = group{"REVOKE ", on + " FROM " + roleName(p.Grantee)}
		case p.Before && p.Now && p.BeforeOption:
			g = group{"REVOKE GRANT OPTION FOR ", on + " FROM " + roleName(p.Grantee)}
		case p.NowOption:
			g = group{"GRANT ", on + " TO " + roleName(p.Grantee) + " WITH GRANT OPTION"}
		default:
			g = group{"GRANT ", on + " TO " + roleName(p.Grantee)}
		}
		if g != last {
			flush()
			last = g
		}
		name := p.Privilege
		if p.Column != "" {
			name += " (" + quoteIdent(p.Column) + ")"
		}
		names = append(names, name)
	}
	flush()
	return out
}

// introspectMemberPrivileges compares the privileges on every member of an
// extension with those it had when the extension was created
// (pg_init_privs), or, if the extension's script granted nothing, with those
// of any new object.
func introspectMemberPrivileges(ctx context.Context, conn *pgx.Conn) ([]memberPrivilege, error) {
	rows, err := conn.Query(ctx, `
		WITH obj AS (
			SELECT CASE c.relkind WHEN 'S' THEN 'SEQUENCE' WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'TABLE' END AS kind,
			       n.nspname::text AS schema, c.relname::text AS name, '' AS args, '' AS col,
			       c.relacl AS acl, acldefault(CASE c.relkind WHEN 'S' THEN 's' ELSE 'r' END::"char", c.relowner) AS standard,
			       c.relowner AS owner, 'pg_class'::regclass::oid AS classid, c.oid AS objid, 0 AS subid
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
			UNION ALL
			SELECT 'TABLE', n.nspname, c.relname, '', a.attname, a.attacl, acldefault('c', c.relowner), c.relowner, 'pg_class'::regclass, c.oid, a.attnum
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND a.attnum > 0 AND NOT a.attisdropped
			UNION ALL
			SELECT 'ROUTINE', n.nspname, p.proname, oidvectortypes(p.proargtypes), '', p.proacl, acldefault('f', p.proowner), p.proowner, 'pg_proc'::regclass, p.oid, 0
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			UNION ALL
			SELECT CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, n.nspname, t.typname, '', '', t.typacl, acldefault('T', t.typowner), t.typowner, 'pg_type'::regclass, t.oid, 0
			FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			UNION ALL
			SELECT 'SCHEMA', '', n.nspname, '', '', n.nspacl, acldefault('n', n.nspowner), n.nspowner, 'pg_namespace'::regclass, n.oid, 0
			FROM pg_namespace n
			UNION ALL
			SELECT 'LANGUAGE', '', l.lanname, '', '', l.lanacl, acldefault('l', l.lanowner), l.lanowner, 'pg_language'::regclass, l.oid, 0
			FROM pg_language l
			UNION ALL
			SELECT 'FOREIGN DATA WRAPPER', '', w.fdwname, '', '', w.fdwacl, acldefault('F', w.fdwowner), w.fdwowner, 'pg_foreign_data_wrapper'::regclass, w.oid, 0
			FROM pg_foreign_data_wrapper w
			UNION ALL
			SELECT 'FOREIGN SERVER', '', s.srvname, '', '', s.srvacl, acldefault('S', s.srvowner), s.srvowner, 'pg_foreign_server'::regclass, s.oid, 0
			FROM pg_foreign_server s
		)
		SELECT o.kind, o.schema, o.name, o.args, o.col, pg_get_userbyid(o.owner)::text,
		       CASE WHEN d.grantee = 0 THEN '' ELSE pg_get_userbyid(d.grantee)::text END, d.priv,
		       d.before IS NOT NULL, d.now IS NOT NULL, coalesce(d.before, false), coalesce(d.now, false)
		FROM obj o
		LEFT JOIN pg_init_privs ip ON ip.classoid = o.classid AND ip.objoid = o.objid AND ip.objsubid = o.subid
		CROSS JOIN LATERAL (
			SELECT coalesce(b.grantee, a.grantee) AS grantee, coalesce(b.privilege_type, a.privilege_type) AS priv, b.opt AS before, a.opt AS now
			FROM (SELECT grantee, privilege_type, bool_or(is_grantable) AS opt FROM aclexplode(coalesce(ip.initprivs, o.standard)) GROUP BY 1, 2) b
			FULL JOIN (SELECT grantee, privilege_type, bool_or(is_grantable) AS opt FROM aclexplode(coalesce(o.acl, o.standard)) GROUP BY 1, 2) a
			  ON a.grantee = b.grantee AND a.privilege_type = b.privilege_type
			WHERE a.opt IS DISTINCT FROM b.opt
		) d
		WHERE EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = o.classid AND x.objid = o.objid AND x.objsubid = 0 AND x.deptype = 'e')
		ORDER BY o.kind = 'SCHEMA' DESC, o.kind, o.schema, o.name, o.args, d.now IS NOT NULL, 7, d.before IS NOT NULL, d.now, o.col, d.priv`)
	if err != nil {
		return nil, fmt.Errorf("query the privileges on extensions' objects: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (memberPrivilege, error) {
		var p memberPrivilege
		err := row.Scan(&p.Object.Kind, &p.Object.Schema, &p.Object.Name, &p.Object.Args, &p.Column, &p.Object.Owner,
			&p.Grantee, &p.Privilege, &p.Before, &p.Now, &p.BeforeOption, &p.NowOption)
		return p, err
	})
}
