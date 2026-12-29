package clickhouse

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// testedRelease is the ClickHouse release the integration suite runs on.
const testedRelease = "26.10"

func (d *Dumper) versionNote(ctx context.Context) (string, dumper.Check, error) {
	v, err := d.ServerVersion(ctx)
	if err != nil {
		return "", dumper.Check{}, err
	}
	c := dumper.Check{Name: "version", Status: dumper.CheckOK, Detail: "ClickHouse " + v}
	if !strings.HasPrefix(v, testedRelease+".") {
		c.Status = dumper.CheckNote
		c.Detail = fmt.Sprintf("ClickHouse %s: dbdr is tested on %s; this release is not", v, testedRelease)
	}
	return v, c, nil
}

// checkGrant asks the server whether the login holds a privilege. known
// is false when the server does not have CHECK GRANT (older releases).
func (d *Dumper) checkGrant(ctx context.Context, privilege, on string) (held, known bool) {
	var n uint8
	if err := d.conn.QueryRow(ctx, fmt.Sprintf("CHECK GRANT %s ON %s", privilege, on)).Scan(&n); err != nil {
		return false, false
	}
	return n == 1, true
}

// PreflightDump checks a dump of cfg.Database without reading a row of
// its tables: the server's version, that the login may read every
// selected table, and how much there is to read.
//
// ClickHouse shows a login only the tables it has a grant on, so a table
// the login may not read at all is simply absent here: --require-table
// is what turns that into a failure.
func (d *Dumper) PreflightDump(ctx context.Context, cfg *config.Config) ([]dumper.Check, dumper.DumpEstimate, error) {
	var est dumper.DumpEstimate
	_, vc, err := d.versionNote(ctx)
	if err != nil {
		return nil, est, err
	}
	checks := []dumper.Check{vc}

	entities, err := d.entities(ctx, cfg.Database)
	if err != nil {
		return nil, est, err
	}
	if entities, err = applyTableFilter(entities, cfg, !cfg.DataOnly); err != nil {
		return append(checks, dumper.Check{Name: "tables", Status: dumper.CheckFail, Detail: err.Error()}), est, nil
	}

	type size struct{ bytes, rows uint64 }
	sizes := map[string]size{}
	rows, err := d.conn.Query(ctx, "SELECT table, sum(data_uncompressed_bytes), sum(rows) FROM system.parts WHERE database = ? AND active GROUP BY table", cfg.Database)
	if err != nil {
		return nil, est, fmt.Errorf("read table sizes: %w", err)
	}
	for rows.Next() {
		var name string
		var s size
		if err := rows.Scan(&name, &s.bytes, &s.rows); err != nil {
			rows.Close()
			return nil, est, err
		}
		sizes[name] = s
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, est, err
	}

	batch := uint64(cfg.FetchBatchSize)
	if cfg.FetchBatchSize <= 0 {
		batch = defaultFetchBatchSize
	}
	mvTargets := mvTargetSet(entities)
	var denied []string
	unknown := false
	for _, e := range entities {
		if e.isView() || e.isDictionary() {
			continue
		}
		held, known := d.checkGrant(ctx, "SELECT", quoteIdent(e.Database)+"."+quoteIdent(e.Name))
		unknown = unknown || !known
		if known && !held {
			denied = append(denied, e.Name)
		}
		if cfg.SchemaOnly || !shouldDumpData(e, cfg.DumpMVData, mvTargets) {
			continue
		}
		s := sizes[e.Name]
		est.Tables++
		est.DataBytes += int64(s.bytes)
		spool := s.bytes
		if s.rows > batch {
			spool = s.bytes / s.rows * batch
		}
		if int64(spool) > est.SpoolBytes {
			est.SpoolBytes = int64(spool)
		}
	}

	sort.Strings(denied)
	g := dumper.Check{Name: "grants", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("the login may read all %d table(s) it can see in database %q (a table it has no grant on is not shown to it; name the tables that must be there with --require-table)", len(entities), cfg.Database)}
	switch {
	case len(denied) > 0:
		g.Status = dumper.CheckFail
		g.Detail = fmt.Sprintf("the login lacks SELECT on %d table(s) of database %q: %s", len(denied), cfg.Database, strings.Join(denied, ", "))
	case unknown:
		g.Status = dumper.CheckNote
		g.Detail = "this server does not answer CHECK GRANT, so the login's grants were not checked"
	}
	checks = append(checks, g)
	if cfg.Format == config.FormatSQL && !cfg.SchemaOnly && g.Status != dumper.CheckFail {
		if err := planSQLRows(ctx, d, withRows(entities, cfg, mvTargets)); err != nil {
			if exitcode.Of(err) != exitcode.Refused {
				return nil, est, err
			}
			checks = append(checks, dumper.Check{Name: "values", Status: dumper.CheckFail, Detail: err.Error()})
		}
	}
	return checks, est, nil
}

// PreflightRestore checks a restore into plan.Database without changing
// it: the version pair, the login's grants, the server's free disk, and
// that the tables it would load are empty.
func (d *Dumper) PreflightRestore(ctx context.Context, cfg *config.Config, plan dumper.RestorePlan) ([]dumper.Check, error) {
	v, err := d.ServerVersion(ctx)
	if err != nil {
		return nil, err
	}
	checks := []dumper.Check{dumper.VersionPairCheck(plan.SourceEngine, plan.SourceVersion, config.ClickHouse, v)}

	on := quoteIdent(plan.Database) + ".*"
	var need []string
	if plan.AppliesSchema {
		need = append(need, "CREATE DATABASE", "CREATE TABLE")
	}
	if len(plan.Tables) > 0 {
		need = append(need, "INSERT")
	}
	if plan.DropsPartitions {
		need = append(need, "ALTER DELETE")
	}
	var missing []string
	unknown := false
	for _, p := range need {
		held, known := d.checkGrant(ctx, p, on)
		unknown = unknown || !known
		if known && !held {
			missing = append(missing, p)
		}
	}
	g := dumper.Check{Name: "grants", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("the login holds %s on %s", strings.Join(need, ", "), on)}
	switch {
	case len(missing) > 0:
		g.Status = dumper.CheckFail
		g.Detail = fmt.Sprintf("the login lacks %s on %s", strings.Join(missing, ", "), on)
	case unknown:
		g.Status = dumper.CheckNote
		g.Detail = "this server does not answer CHECK GRANT, so the login's grants were not checked"
	case len(need) == 0:
		g.Detail = "nothing to create or load"
	}
	checks = append(checks, g)

	var nonEmpty, absent, unlike, unread, busy []string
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
		var exists uint64
		if err := d.conn.QueryRow(ctx, "SELECT count() FROM system.tables WHERE database = ? AND name = ?", plan.Database, t).Scan(&exists); err != nil {
			return nil, fmt.Errorf("look up %s.%s: %w", plan.Database, t, err)
		}
		if exists == 0 {
			absent = append(absent, t)
			continue
		}
		if cols := plan.Columns[t]; len(cols) > 0 {
			if _, byList := portableInsert(plan.Database, t, cols); !byList {
				there, err := d.insertColumns(ctx, plan.Database, t)
				if err != nil {
					return nil, fmt.Errorf("read the columns of %s.%s: %w", plan.Database, t, err)
				}
				if _, err := matchColumns(there, cols); err != nil {
					unlike = append(unlike, fmt.Sprintf("%s: %v", t, err))
				}
			}
		}
		var n uint64
		if err := d.conn.QueryRow(ctx, fmt.Sprintf("SELECT count() FROM %s.%s", quoteIdent(plan.Database), quoteIdent(t))).Scan(&n); denied(err) {
			unread = append(unread, t)
			continue
		} else if err != nil && !keepsNoRows(err) {
			return nil, fmt.Errorf("check %s.%s for rows: %w", plan.Database, t, err)
		}
		if n > 0 {
			nonEmpty = append(nonEmpty, t)
		}
	}
	e := dumper.Check{Name: "empty", Status: dumper.CheckOK, Detail: fmt.Sprintf("none of the %d table(s) to load holds rows", len(plan.Tables))}
	switch {
	case len(absent) > 0 && !plan.AppliesSchema:
		e.Status = dumper.CheckFail
		e.Detail = fmt.Sprintf("%d table(s) to load do not exist in database %q and no --schema is given to create them: %s", len(absent), plan.Database, strings.Join(absent, ", "))
	case len(busy) > 0:
		e.Status = dumper.CheckFail
		e.Detail = strings.Join(busy, ". ")
	case len(unread) > 0 && !plan.Append:
		e.Status = dumper.CheckFail
		e.Detail = fmt.Sprintf("the login may not read %s, so it cannot be seen whether they hold rows (GRANT SELECT ON them, or --append)", strings.Join(unread, ", "))
	case len(nonEmpty) > 0 && plan.Append:
		e.Status = dumper.CheckNote
		e.Detail = fmt.Sprintf("%d table(s) already hold rows and --append adds to them: %s", len(nonEmpty), strings.Join(nonEmpty, ", "))
	case len(nonEmpty) > 0:
		e.Status = dumper.CheckFail
		e.Detail = fmt.Sprintf("%d destination table(s) already hold rows: %s", len(nonEmpty), strings.Join(nonEmpty, ", "))
	}
	checks = append(checks, e)
	if len(unlike) > 0 {
		checks = append(checks, dumper.Check{Name: "columns", Status: dumper.CheckFail, Detail: strings.Join(unlike, "; ")})
	}

	disk := dumper.Check{Name: "disk", Status: dumper.CheckOK}
	var free uint64
	if err := d.conn.QueryRow(ctx, "SELECT free_space FROM system.disks WHERE name = 'default'").Scan(&free); err != nil {
		disk.Status = dumper.CheckNote
		disk.Detail = fmt.Sprintf("%s of data to load; the server's free disk could not be read (%v), so that was not checked", humanBytes(plan.DataBytes), firstLine(err))
	} else if uint64(plan.DataBytes) > free {
		disk.Status = dumper.CheckFail
		disk.Detail = fmt.Sprintf("%s of data to load (uncompressed), and the server's default disk has %s free", humanBytes(plan.DataBytes), humanBytes(int64(free)))
	} else {
		disk.Detail = fmt.Sprintf("%s of data to load (uncompressed; it takes less once stored), and the server's default disk has %s free", humanBytes(plan.DataBytes), humanBytes(int64(free)))
	}
	return append(checks, disk), nil
}

// insertColumns are the columns that an INSERT without a column list has a
// value for.
func (d *Dumper) insertColumns(ctx context.Context, database, table string) ([]string, error) {
	rows, err := d.conn.Query(ctx, "SELECT name FROM system.columns WHERE database = ? AND table = ? AND default_kind NOT IN ('MATERIALIZED', 'ALIAS', 'EPHEMERAL') ORDER BY position", database, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func firstLine(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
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
