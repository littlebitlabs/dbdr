package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// dumpColumns is the columns a native dump of e holds, in the order it
// holds them: every column but the generated ones, whose values the
// destination computes (see selectList).
func dumpColumns(e *entity) []config.Column {
	var out []config.Column
	for _, c := range e.Columns {
		if c.Generated == "" {
			out = append(out, config.Column{Name: c.Name, Type: c.Type})
		}
	}
	return out
}

// copyFromQueryFor is the statement that loads a table's rows from an
// archive into target.
//
// dump is the column list the archive recorded for the table. With it
// the load names those columns, so each value goes to the column of the
// same name, whatever order the destination table's columns are in
// (issue #24). A destination that lacks one of them, or computes it
// (a generated column), cannot take the rows, and that is an error
// before anything is sent. A destination column the dump does not have
// gets its default.
//
// An archive from a dbdr that recorded no column list (dump is nil) is
// loaded by position, as it always was.
func copyFromQueryFor(target string, dest []destColumn, dump []config.Column) (query string, extra []string, err error) {
	if dump == nil {
		return copyFromQuery(target, dest), nil, nil
	}
	byName := make(map[string]destColumn, len(dest))
	for _, c := range dest {
		byName[c.Name] = c
	}
	inDump := make(map[string]bool, len(dump))
	var names, missing, generated []string
	for _, c := range dump {
		inDump[c.Name] = true
		names = append(names, quoteIdent(c.Name))
		switch dc, ok := byName[c.Name]; {
		case !ok:
			missing = append(missing, c.Name)
		case dc.Generated:
			generated = append(generated, c.Name)
		}
	}
	if len(missing) > 0 || len(generated) > 0 {
		var why []string
		if len(missing) > 0 {
			why = append(why, "the destination table has no column "+strings.Join(missing, ", "))
		}
		if len(generated) > 0 {
			why = append(why, "the destination computes "+strings.Join(generated, ", ")+" (a generated column) and takes no value for it")
		}
		return "", nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("load %s: the dump holds the columns (%s) and %s. Nothing was loaded into this table",
			target, strings.Join(names, ", "), strings.Join(why, "; ")))
	}
	for _, c := range dest {
		if !c.Generated && !inDump[c.Name] {
			extra = append(extra, c.Name)
		}
	}
	return fmt.Sprintf("COPY %s (%s) FROM STDIN (FORMAT binary)", target, strings.Join(names, ", ")), extra, nil
}

// loadTrigger is a trigger that would fire for a row loaded into a
// table: an enabled user trigger on the table itself or, for a
// partitioned table, on a partition the row is routed to.
type loadTrigger struct {
	Table   string // qualified, quoted
	Name    string
	Enabled string // pg_trigger.tgenabled: O (the default) or A (ALWAYS)
}

func loadTriggers(ctx context.Context, conn *pgx.Conn, schema, name string) ([]loadTrigger, error) {
	rows, err := conn.Query(ctx, `
		WITH RECURSIVE t AS (
			SELECT c.oid, c.relkind FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2
			UNION ALL
			SELECT ch.oid, ch.relkind FROM pg_inherits i JOIN t ON t.oid = i.inhparent AND t.relkind = 'p'
			JOIN pg_class ch ON ch.oid = i.inhrelid
		)
		SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname), tg.tgname::text, tg.tgenabled::text
		FROM pg_trigger tg JOIN t ON t.oid = tg.tgrelid
		JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT tg.tgisinternal AND tg.tgenabled IN ('O', 'A')
		ORDER BY 1, 2`, schema, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []loadTrigger
	for rows.Next() {
		var t loadTrigger
		if err := rows.Scan(&t.Table, &t.Name, &t.Enabled); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func triggerNames(trigs []loadTrigger) string {
	names := make([]string, len(trigs))
	for i, t := range trigs {
		names[i] = t.Name + " on " + t.Table
	}
	return strings.Join(names, ", ")
}

func isInsufficientPrivilege(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// withTriggersOff runs load, which loads rows into schema.name, with the
// table's user triggers switched off (issue #24). A restore puts back
// rows that already went through those triggers once at the source: an
// audit trigger that fired again would record every restored row as a
// new change.
//
// The triggers are switched off, the rows loaded and the triggers
// switched back on in one transaction. PostgreSQL's DDL is
// transactional, so whatever stops the load -- an error, a lost
// connection, dbdr being killed -- rolls all of it back, and a trigger
// is never left off. Until the transaction ends the table is locked
// against other writers, which therefore cannot slip a row past a
// switched-off trigger. Foreign keys are not affected: they are checked
// for every loaded row.
//
// Only the table's owner (or a superuser) may switch a trigger off. A
// login that may not is refused, with --fire-triggers as the way to
// load anyway, triggers firing.
//
// A table with no enabled user trigger is loaded as it always was, with
// no transaction around it. So is every table of a restore that applies
// the schema and loads the data in one run: the triggers are created
// after the rows.
func withTriggersOff(ctx context.Context, conn *pgx.Conn, cfg *config.Config, schema, name string, load func() error) error {
	if cfg.FireTriggers {
		return load()
	}
	target := quoteIdent(schema) + "." + quoteIdent(name)
	trigs, err := loadTriggers(ctx, conn, schema, name)
	if err != nil {
		return fmt.Errorf("load %s: read the table's triggers: %w", target, err)
	}
	if len(trigs) == 0 {
		return load()
	}

	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		return fmt.Errorf("load %s: %w", target, err)
	}
	rollback := func() {
		if !conn.IsClosed() {
			_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}
	if err := switchTriggersOff(ctx, conn, trigs); err != nil {
		rollback()
		if isInsufficientPrivilege(err) {
			return exitcode.Wrap(exitcode.Refused, fmt.Errorf("load %s: the table has %d trigger(s) that would fire for every loaded row (%s), and this login may not switch them off (%v). Load as the table's owner or a superuser, or pass --fire-triggers to load with the triggers firing. Nothing was loaded into this table",
				target, len(trigs), triggerNames(trigs), err))
		}
		return fmt.Errorf("load %s: %w", target, err)
	}
	fmt.Fprintf(safe.Stderr, " (%d trigger(s) switched off for the load)", len(trigs))
	if err := load(); err != nil {
		rollback()
		return err
	}
	if err := switchTriggersOn(ctx, conn, trigs); err != nil {
		rollback()
		return fmt.Errorf("load %s: %w (the load was rolled back)", target, err)
	}
	if _, err := conn.Exec(ctx, "COMMIT"); err != nil {
		rollback()
		return fmt.Errorf("load %s: commit: %w", target, err)
	}
	return nil
}

// switchTriggersOff disables triggers, inside a transaction.
//
// ONLY: a partition's trigger is on the list by itself. Without it,
// switching the parent's back on would also switch on a partition's
// that was off before the load.
func switchTriggersOff(ctx context.Context, conn *pgx.Conn, trigs []loadTrigger) error {
	for _, t := range trigs {
		if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER TABLE ONLY %s DISABLE TRIGGER %s", t.Table, quoteIdent(t.Name))); err != nil {
			return fmt.Errorf("switch off trigger %s: %w", t.Name, err)
		}
	}
	return nil
}

func switchTriggersOn(ctx context.Context, conn *pgx.Conn, trigs []loadTrigger) error {
	for _, t := range trigs {
		state := "ENABLE TRIGGER"
		if t.Enabled == "A" {
			state = "ENABLE ALWAYS TRIGGER"
		}
		if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER TABLE ONLY %s %s %s", t.Table, state, quoteIdent(t.Name))); err != nil {
			return fmt.Errorf("switch trigger %s back on: %w", t.Name, err)
		}
	}
	return nil
}

// CheckRoles is part of dumper.RoleChecker. Roles belong to the server, not to
// a database, so no dump creates them.
//
// A login that is neither a superuser nor a member of a role cannot give it
// anything. From PostgreSQL 16 on a membership can lack the SET option, which
// a login that created the role does not get by that. ALTER ... OWNER TO needs
// it only if the owner changes, so for owners that is left to the server; to
// create a large object as its owner always takes it.
func (d *Dumper) CheckRoles(ctx context.Context, roles dumper.RolesNeeded) (lacking dumper.RolesLacking, err error) {
	conn, err := d.ensureDB(ctx, maintenanceDatabase)
	if err != nil {
		return lacking, err
	}
	look := func(where string, names []string) ([]string, error) {
		if len(names) == 0 {
			return nil, nil
		}
		rows, err := conn.Query(ctx, "SELECT DISTINCT r FROM unnest($1::text[]) AS r WHERE "+where+" ORDER BY 1", names)
		if err != nil {
			return nil, fmt.Errorf("look up roles: %w", err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("look up roles: %w", err)
		}
		return found, nil
	}
	const (
		exists = `EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r)`
		plain  = exists + ` AND NOT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`
	)
	if lacking.Missing, err = look("NOT "+exists, roles.All); err != nil {
		return lacking, err
	}
	if lacking.NotMember, err = look(plain+` AND NOT pg_has_role(current_user, r, 'MEMBER')`, slices.Concat(roles.Owners, roles.Creators)); err != nil {
		return lacking, err
	}
	if lacking.NotSet, err = look(plain+` AND pg_has_role(current_user, r, 'MEMBER')
		AND NOT pg_has_role(current_user, r, CASE WHEN current_setting('server_version_num')::int >= 160000 THEN 'SET' ELSE 'MEMBER' END)`, roles.Creators); err != nil || len(lacking.NotSet) == 0 {
		return lacking, err
	}
	var login string
	if err := conn.QueryRow(ctx, "SELECT current_user").Scan(&login); err != nil {
		return lacking, err
	}
	for _, r := range lacking.NotSet {
		lacking.Grants = append(lacking.Grants, fmt.Sprintf("GRANT %s TO %s WITH SET TRUE", quoteIdent(r), quoteIdent(login)))
	}
	return lacking, nil
}

// ---- row-level security (bug 0019) ----

// rowSecurityOff makes the server refuse, rather than silently filter,
// any query of this session that a row-level security policy applies
// to. Any role may set it; it grants nothing.
func rowSecurityOff(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, "SET row_security = off"); err != nil {
		return fmt.Errorf("postgres: set row_security off: %w", err)
	}
	return nil
}

// rowFilteredTables returns the tables, by key, whose rows
// row-level security would filter for the login: tables with row
// security on, unless the login is a superuser, has BYPASSRLS, or owns
// the table and the table does not force its policies on its owner.
func rowFilteredTables(ctx context.Context, conn *pgx.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, `
		SELECT `+tablekey.PostgresSQL("n.nspname", "c.relname")+`
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relrowsecurity AND c.relkind IN ('r', 'p')
		  AND NOT (SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)
		  AND (c.relforcerowsecurity OR NOT pg_has_role(c.relowner, 'USAGE'))`)
	if err != nil {
		return nil, fmt.Errorf("read row-level security: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

const rowSecurityAdvice = "Dump as a role that owns the table or has BYPASSRLS, or leave the table out with --exclude-table"

// checkRowSecurity refuses a dump of tables whose rows a row-level
// security policy would filter for the login: such a dump would hold
// only the rows the policy lets the login see, and look complete
// (bug 0019). It runs before any row is read or any file created.
func checkRowSecurity(ctx context.Context, conn *pgx.Conn, database string, tables []*entity) error {
	filtered, err := rowFilteredTables(ctx, conn)
	if err != nil {
		return fmt.Errorf("postgres: database %q: %w", database, err)
	}
	var hit []string
	for _, e := range tables {
		if e.Kind == kindTable && filtered[e.key()] {
			hit = append(hit, e.plainName())
		}
	}
	if len(hit) == 0 {
		return nil
	}
	sort.Strings(hit)
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("postgres: row-level security would filter the rows this login reads from %d table(s) of database %q: %s. A dump of them would hold only the rows the policies allow. %s. Nothing was written",
		len(hit), database, strings.Join(hit, ", "), rowSecurityAdvice))
}

// explainRowSecurity turns the server's refusal to run a query that a
// row-level security policy applies to (which row_security = off asks
// for) into dbdr's own error, with what to do about it. Any other error
// is returned as it is.
func explainRowSecurity(err error) error {
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "row-level security") {
		return err
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%w. dbdr reads with row_security off, so that a policy cannot quietly shorten a dump. %s", err, rowSecurityAdvice))
}
