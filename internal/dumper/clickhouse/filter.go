package clickhouse

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// applyTableFilter returns the entities --include-table and
// --exclude-table keep, and says on the terminal which were left out
// (issue #27).
//
// An include pattern that matches nothing in this database is an error.
// So is, when the run writes the schema, a kept object that depends on
// one that was left out -- a materialized view whose source or target
// table is gone, a view over a missing table: the file would not apply,
// or the view would be created over nothing. A data-only run has no such
// rule; what it leaves out is simply not in the archive.
func applyTableFilter(entities []*entity, cfg *config.Config, writesSchema bool) ([]*entity, error) {
	if err := checkRequiredTables(entities, cfg); err != nil {
		return nil, err
	}
	f := cfg.Tables
	if !f.Active() {
		return entities, nil
	}
	f.Reset()

	var kept []*entity
	left := map[string]bool{}
	for _, e := range entities {
		// The hidden storage table of a materialized view is not
		// something to name; it follows what the dump does with it.
		if e.isInternal() || f.Keep(e.Name) {
			kept = append(kept, e)
			continue
		}
		left[e.Name] = true
	}
	if err := f.UnmatchedError(fmt.Sprintf("database %q", cfg.Database)); err != nil {
		return nil, exitcode.Wrap(exitcode.Refused, err)
	}

	if writesSchema {
		var broken []string
		for _, e := range kept {
			for dep := range e.dependsOn {
				if left[dep] {
					broken = append(broken, fmt.Sprintf("%s (%s) depends on %s", e.Name, e.Engine, dep))
				}
			}
		}
		if len(broken) > 0 {
			sort.Strings(broken)
			return nil, fmt.Errorf("--include-table/--exclude-table: in database %q, %s, which is left out. Leave out the dependent object as well, or keep what it depends on; nothing was written",
				cfg.Database, strings.Join(broken, "; "))
		}
	}

	if len(left) > 0 {
		names := make([]string, 0, len(left))
		for n := range left {
			names = append(names, cfg.Database+"."+n)
		}
		sort.Strings(names)
		fmt.Fprintf(os.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(names), strings.Join(names, ", "))
		for n := range left {
			cfg.Report.AddLeftOut(cfg.Database, n+" (table filter)")
		}
	}
	return kept, nil
}

// checkRequiredTables fails the dump if a --require-table pattern finds
// no table. ClickHouse lists only the tables the login may read, so a
// login with too few grants sees a smaller database and would otherwise
// write a smaller dump and exit 0 (issue #21).
func checkRequiredTables(entities []*entity, cfg *config.Config) error {
	req := cfg.RequireTables
	if !req.Active() {
		return nil
	}
	req.Reset()
	for _, e := range entities {
		req.Keep(e.Name)
	}
	if missing := req.Unmatched(); len(missing) > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("--require-table: database %q does not show %s to this login (the table does not exist, or the login may not read it). Nothing was written",
			cfg.Database, strings.Join(missing, ", ")))
	}
	return nil
}
