package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// minServerVersionNum is the oldest PostgreSQL a dump can read: dbdr
// uses pg_sequences and the declarative-partitioning catalogs, both new
// in PostgreSQL 10.
const minServerVersionNum = 100000

// testedMajors are the PostgreSQL majors the integration suite runs on.
var testedMajors = []int{17, 18}

func serverVersion(ctx context.Context, conn *pgx.Conn) (text string, num int, err error) {
	err = conn.QueryRow(ctx, "SELECT current_setting('server_version'), current_setting('server_version_num')::int").Scan(&text, &num)
	return text, num, err
}

func versionCheck(text string, num int) dumper.Check {
	c := dumper.Check{Name: "version", Status: dumper.CheckOK, Detail: "PostgreSQL " + text}
	major := num / 10000
	tested := false
	for _, m := range testedMajors {
		tested = tested || m == major
	}
	switch {
	case num < minServerVersionNum:
		c.Status = dumper.CheckFail
		c.Detail = fmt.Sprintf("PostgreSQL %s is older than 10, the oldest release dbdr can read", text)
	case !tested:
		c.Status = dumper.CheckNote
		c.Detail = fmt.Sprintf("PostgreSQL %s: dbdr is tested on %v; this release is not", text, testedMajors)
	}
	return c
}

// PreflightDump checks a dump of cfg.Database without reading a row of
// its tables: the server's version, that the login may read every
// selected table and sequence, and how much there is to read.
func (d *Dumper) PreflightDump(ctx context.Context, cfg *config.Config) ([]dumper.Check, dumper.DumpEstimate, error) {
	var est dumper.DumpEstimate
	conn, err := d.ensureDB(ctx, cfg.Database)
	if err != nil {
		return nil, est, err
	}
	text, num, err := serverVersion(ctx, conn)
	if err != nil {
		return nil, est, err
	}
	checks := []dumper.Check{versionCheck(text, num)}

	entities, err := introspect(ctx, conn)
	if err != nil {
		return nil, est, err
	}
	// The filter also applies --require-table; what it refuses, the
	// dump would refuse.
	if entities, err = applyTableFilter(entities, cfg, !cfg.DataOnly); err != nil {
		return append(checks, dumper.Check{Name: "tables", Status: dumper.CheckFail, Detail: err.Error()}), est, nil
	}
	if cfg.Format != config.FormatPortable {
		entities = withoutMembers(entities, !cfg.SchemaOnly)
	}
	selected := map[string]*entity{}
	for _, e := range entities {
		selected[e.key()] = e
	}

	rows, err := conn.Query(ctx, `
		SELECT `+tablekey.PostgresSQL("n.nspname", "c.relname")+`,
		       has_schema_privilege(n.oid, 'USAGE') AND has_table_privilege(c.oid, 'SELECT'),
		       pg_table_size(c.oid), greatest(c.reltuples, 0)::bigint
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'm', 'v', 'S')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'`)
	if err != nil {
		return nil, est, fmt.Errorf("read privileges: %w", err)
	}
	defer rows.Close()
	batch := int64(cfg.FetchBatchSize)
	if batch <= 0 {
		batch = int64(defaultFetchBatchSize)
	}
	var denied []string
	for rows.Next() {
		var key string
		var allowed bool
		var size, tuples int64
		if err := rows.Scan(&key, &allowed, &size, &tuples); err != nil {
			return nil, est, err
		}
		e, ok := selected[key]
		if !ok {
			continue
		}
		if !allowed && e.Kind != kindSequence { // for those see below
			denied = append(denied, e.plainName())
		}
		if cfg.SchemaOnly || !e.hasData() {
			continue
		}
		est.Tables++
		est.DataBytes += size
		spool := size
		if tuples > batch {
			spool = size / tuples * batch
		}
		if spool > est.SpoolBytes {
			est.SpoolBytes = spool
		}
	}
	if err := rows.Err(); err != nil {
		return nil, est, err
	}

	sort.Strings(denied)
	// Tables a row-level security policy would filter for this login: a
	// dump refuses them (bug 0019), so the dry run fails on them too.
	var filtered []string
	if !cfg.SchemaOnly {
		byPolicy, err := rowFilteredTables(ctx, conn)
		if err != nil {
			return nil, est, err
		}
		for key, e := range selected {
			if e.hasData() && byPolicy[key] {
				filtered = append(filtered, key)
			}
		}
		sort.Strings(filtered)
	}
	g := dumper.Check{Name: "grants", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("the login may read all %d selected object(s) of database %q", len(selected), cfg.Database)}
	var problems []string
	if len(denied) > 0 {
		problems = append(problems, fmt.Sprintf("the login lacks SELECT (or USAGE on the schema) on %d object(s) of database %q: %s",
			len(denied), cfg.Database, strings.Join(denied, ", ")))
	}
	if len(filtered) > 0 {
		problems = append(problems, fmt.Sprintf("row-level security would filter the rows this login reads from %d table(s) of database %q: %s. %s",
			len(filtered), cfg.Database, strings.Join(filtered, ", "), rowSecurityAdvice))
	}
	if len(problems) > 0 {
		g.Status = dumper.CheckFail
		g.Detail = strings.Join(problems, "; ")
	}
	checks = append(checks, g)
	large, size, err := checkLargeDump(ctx, conn, cfg)
	if err != nil {
		return nil, est, err
	}
	if large != nil {
		checks = append(checks, *large)
	}
	est.DataBytes += size
	if cfg.DataOnly && cfg.SchemaOutput == "" {
		return checks, est, nil
	}
	seqs, err := introspectSequences(ctx, conn)
	if err != nil {
		return nil, est, err
	}
	var unread []string
	for _, s := range seqs {
		if s.SeqUnread && (s.standalone() || selected[tablekey.Postgres(s.SeqOwnerSchema, s.SeqOwnerTable)] != nil) {
			unread = append(unread, s.plainName())
		}
	}
	if len(unread) > 0 {
		checks = append(checks, dumper.Check{Name: "sequences", Status: dumper.CheckNote,
			Detail: fmt.Sprintf("the login may not read the value of %d sequence(s) of database %q: %s. The dump says so and writes them without it (--strict-schema makes that an error). GRANT SELECT on them to have it",
				len(unread), cfg.Database, strings.Join(unread, ", "))})
	}
	return checks, est, nil
}

// PreflightRestore checks a restore into plan.Database without changing
// it: the version pair, that the login may create and load what the run
// would, and that the tables it would load are empty.
func (d *Dumper) PreflightRestore(ctx context.Context, cfg *config.Config, plan dumper.RestorePlan) ([]dumper.Check, error) {
	maint, err := d.ensureDB(ctx, maintenanceDatabase)
	if err != nil {
		return nil, err
	}
	text, num, err := serverVersion(ctx, maint)
	if err != nil {
		return nil, err
	}
	checks := []dumper.Check{dumper.VersionPairCheck(plan.SourceEngine, plan.SourceVersion, config.Postgres, text)}
	if num < minServerVersionNum {
		checks = append(checks, versionCheck(text, num))
	}

	var exists, mayCreateDB bool
	if err := maint.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1),
		(SELECT rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user)`, plan.Database).Scan(&exists, &mayCreateDB); err != nil {
		return nil, fmt.Errorf("look up database %q: %w", plan.Database, err)
	}

	// Roles the schema file names: checked first, and whether or not
	// the database exists, because roles belong to the server.
	if len(plan.Roles.All) > 0 {
		r := dumper.Check{Name: "roles", Status: dumper.CheckOK,
			Detail: fmt.Sprintf("the server has all %d role(s) that the restore needs", len(plan.Roles.All))}
		lacking, err := d.CheckRoles(ctx, plan.Roles)
		if err != nil {
			return nil, err
		}
		if why, help := lacking.Why(); why != "" {
			r.Status = dumper.CheckFail
			r.Detail = why + ". " + help + "; or restore with --no-owner and/or --no-privileges"
		}
		checks = append(checks, r)
	}

	g := dumper.Check{Name: "grants", Status: dumper.CheckOK}
	e := dumper.Check{Name: "empty", Status: dumper.CheckOK}
	if plan.LargeObjects != nil {
		l := dumper.Check{Name: "large objects", Status: dumper.CheckOK, Detail: fmt.Sprintf("no number of a large object in the dump is taken in database %q", plan.Database)}
		if err := d.CheckLargeObjects(ctx, cfg, plan.Database, plan.LargeObjects); exitcode.Of(err) == exitcode.Refused {
			l.Status, l.Detail = dumper.CheckFail, err.Error()
		} else if err != nil {
			return nil, err
		}
		checks = append(checks, l)
	}
	switch {
	case !exists && !plan.AppliesSchema:
		g.Status = dumper.CheckFail
		g.Detail = fmt.Sprintf("database %q does not exist and no --schema is given to create it", plan.Database)
		return append(checks, g), nil
	case !exists && !mayCreateDB:
		g.Status = dumper.CheckFail
		g.Detail = fmt.Sprintf("database %q does not exist and the login may not create one (it has neither CREATEDB nor superuser)", plan.Database)
		return append(checks, g), nil
	case !exists:
		g.Detail = fmt.Sprintf("database %q does not exist; the login may create it and will own what it creates", plan.Database)
		e.Detail = fmt.Sprintf("database %q does not exist yet, so nothing is in the way", plan.Database)
		return append(checks, g, e), nil
	}

	conn, err := d.ensureDB(ctx, plan.Database)
	if err != nil {
		return nil, err
	}
	var problems, nonEmpty, present, notes []string
	// Row-level security at the destination: a row a policy rejects
	// stops the load with an error, so nothing is lost silently; said
	// here so that it is not a surprise (bug 0019).
	byPolicy, err := rowFilteredTables(ctx, conn)
	if err != nil {
		return nil, err
	}
	if plan.AppliesSchema {
		var mayCreate bool
		if err := conn.QueryRow(ctx, "SELECT has_database_privilege(current_database(), 'CREATE')").Scan(&mayCreate); err != nil {
			return nil, err
		}
		if !mayCreate {
			problems = append(problems, fmt.Sprintf("no CREATE on database %q (needed to create schemas)", plan.Database))
		}
	}
	var busy []string
	if !plan.Append {
		refs := make([]dumper.TableRef, len(plan.Tables))
		for i, t := range plan.Tables {
			refs[i] = dumper.TableRef{Database: plan.Database, Table: t}
		}
		if busy, err = d.Writing(ctx, cfg, refs); err != nil {
			return nil, err
		}
	}
	for _, t := range plan.Tables {
		schema, name, err := tableOf(ctx, conn, cfg, t)
		if err != nil {
			return nil, err
		}
		var mayInsert, schemaExists, mayCreateIn bool
		err = conn.QueryRow(ctx, `SELECT has_table_privilege(c.oid, 'INSERT') FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&mayInsert)
		if errors.Is(err, pgx.ErrNoRows) {
			// The table is not there. With a schema file the run creates it.
			if !plan.AppliesSchema {
				problems = append(problems, fmt.Sprintf("table %s does not exist and no --schema is given to create it", t))
				continue
			}
			if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1),
				COALESCE((SELECT has_schema_privilege(oid, 'CREATE') FROM pg_namespace WHERE nspname = $1), false)`, schema).Scan(&schemaExists, &mayCreateIn); err != nil {
				return nil, err
			}
			if schemaExists && !mayCreateIn {
				problems = append(problems, fmt.Sprintf("no CREATE on schema %s (needed to create %s)", schema, t))
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look up %s: %w", t, err)
		}
		present = append(present, t)
		if !mayInsert {
			problems = append(problems, "no INSERT on "+t)
			continue
		}
		// Triggers that would fire for the loaded rows are switched off
		// for the load, which only the table's owner or a superuser may
		// do (issue #24).
		if !cfg.FireTriggers {
			trigs, err := loadTriggers(ctx, conn, schema, name)
			if err != nil {
				return nil, fmt.Errorf("read the triggers of %s: %w", t, err)
			}
			var mayAlter bool
			if err := conn.QueryRow(ctx, `SELECT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) OR pg_has_role(c.relowner, 'USAGE')
				FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&mayAlter); err != nil {
				return nil, err
			}
			switch {
			case len(trigs) > 0 && !mayAlter:
				problems = append(problems, fmt.Sprintf("%s has %d trigger(s) that would fire for every loaded row, and the login does not own the table, so it cannot switch them off for the load (--fire-triggers loads with them firing)", t, len(trigs)))
			case len(trigs) > 0:
				notes = append(notes, fmt.Sprintf("%d trigger(s) on %s are switched off for the load", len(trigs), t))
			}
		}
		if byPolicy[tablekey.Postgres(schema, name)] {
			notes = append(notes, fmt.Sprintf("row-level security policies apply to this login on %s: a row a policy rejects stops the load", t))
		}
		if len(busy) > 0 {
			continue // the look could wait for ever
		}
		has, err := d.HasRows(ctx, cfg, plan.Database, t)
		if nr := (*dumper.NotReadable)(nil); errors.As(err, &nr) {
			if !plan.Append {
				problems = append(problems, fmt.Sprintf("the login may not read %s, so it cannot be seen whether it holds rows (%s, or --append)", t, nr.Grant))
			}
			continue
		}
		if exitcode.Of(err) == exitcode.Refused {
			problems = append(problems, err.Error())
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check %s for rows: %w", t, err)
		}
		if has {
			nonEmpty = append(nonEmpty, t)
		}
	}

	if len(problems) > 0 {
		g.Status = dumper.CheckFail
		g.Detail = strings.Join(problems, "; ")
	} else {
		g.Detail = fmt.Sprintf("the login may create and load what this restore needs in database %q", plan.Database)
		if len(notes) > 0 {
			g.Status = dumper.CheckNote
			g.Detail += "; " + strings.Join(notes, "; ")
		}
	}
	switch {
	case len(busy) > 0:
		e.Status = dumper.CheckFail
		e.Detail = "something else is writing to the tables to load: " + strings.Join(busy, ". ")
	case len(nonEmpty) > 0 && plan.Append:
		e.Status = dumper.CheckNote
		e.Detail = fmt.Sprintf("%d table(s) already hold rows and --append adds to them: %s", len(nonEmpty), strings.Join(nonEmpty, ", "))
	case len(nonEmpty) > 0:
		e.Status = dumper.CheckFail
		e.Detail = fmt.Sprintf("%d destination table(s) already hold rows: %s", len(nonEmpty), strings.Join(nonEmpty, ", "))
	case len(present) > 0 && plan.AppliesSchema:
		e.Status = dumper.CheckNote
		e.Detail = fmt.Sprintf("%d table(s) the schema names already exist in database %q, empty: %s. A schema file that does not drop them first will stop at its CREATE TABLE",
			len(present), plan.Database, strings.Join(present, ", "))
	default:
		e.Detail = fmt.Sprintf("none of the %d table(s) to load holds rows", len(plan.Tables))
	}
	checks = append(checks, g, e, dumper.Check{Name: "disk", Status: dumper.CheckNote,
		Detail: fmt.Sprintf("%s of data to load; PostgreSQL does not tell a client how much disk the server has free, so that was not checked", humanBytes(plan.DataBytes))})
	return checks, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
