package postgres

import (
	"fmt"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// applyTableFilter returns the entities --include-table and
// --exclude-table keep, and says on the terminal which were left out
// (issue #27). A pattern is matched against "schema.table" and "table".
// A sequence a column owns is not named by itself: it stays or goes with
// its table.
//
// An include pattern that matches nothing in this database is an error.
// So is, when the run writes the schema, a kept object that depends on
// one that was left out -- a view over it, a foreign key to it, a
// partition of it: the schema file would not apply. A data-only run has
// no such rule. An extension's table is there in any case.
func applyTableFilter(entities []*entity, cfg *config.Config, writesSchema bool) ([]*entity, error) {
	if err := checkRequiredTables(entities, cfg); err != nil {
		return nil, err
	}
	f := cfg.Tables
	if !f.Active() {
		return entities, nil
	}
	f.Reset()

	left := map[string]bool{}
	member := map[string]bool{} // there as soon as the extension is
	var names []string
	for _, e := range entities {
		member[e.key()] = e.Extension != ""
		if e.Kind != kindSequence && !f.Keep(e.plainName(), e.Name) {
			left[e.key()] = true
			names = append(names, e.plainName())
		}
	}
	if err := f.UnmatchedError(fmt.Sprintf("database %q", cfg.Database)); err != nil {
		return nil, exitcode.Wrap(exitcode.Refused, err)
	}

	var kept []*entity
	for _, e := range entities {
		switch {
		case left[e.key()]:
		case e.Kind == kindSequence && left[tablekey.Postgres(e.SeqOwnerSchema, e.SeqOwnerTable)]:
		default:
			kept = append(kept, e)
		}
	}

	if writesSchema {
		var broken []string
		for _, e := range kept {
			for dep := range e.dependsOn {
				if left[dep] && !member[dep] {
					broken = append(broken, fmt.Sprintf("%s %s depends on %s", strings.ToLower(entityLabel(e)), e.plainName(), dep))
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
		sort.Strings(names)
		fmt.Fprintf(safe.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(names), strings.Join(names, ", "))
		for _, n := range names {
			cfg.Report.AddLeftOut(cfg.Database, n+" (table filter)")
		}
	}
	return kept, nil
}

// checkRequiredTables fails the dump if a --require-table pattern finds
// no table in the database (issue #21).
func checkRequiredTables(entities []*entity, cfg *config.Config) error {
	req := cfg.RequireTables
	if !req.Active() {
		return nil
	}
	req.Reset()
	for _, e := range entities {
		if e.Kind != kindSequence {
			req.Keep(e.plainName(), e.Name)
		}
	}
	if missing := req.Unmatched(); len(missing) > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("--require-table: database %q does not show %s to this login (the table does not exist, or the login may not see it). Nothing was written",
			cfg.Database, strings.Join(missing, ", ")))
	}
	return nil
}
