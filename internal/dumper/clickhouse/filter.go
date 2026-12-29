package clickhouse

import (
	"fmt"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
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
//
// What is left must be views whose target is known (bug 0023).
func applyTableFilter(entities []*entity, cfg *config.Config, writesSchema bool) ([]*entity, error) {
	kept, err := filterTables(entities, cfg, writesSchema)
	if err != nil {
		return nil, err
	}
	var unread []unreadView
	for _, e := range kept {
		if e.Unread {
			v, _ := readView(e.CreateQuery)
			unread = append(unread, unreadView{e.qualifiedName(), v.stopped})
		}
	}
	if len(unread) > 0 {
		return nil, unreadError(unread, "grant it SHOW COLUMNS on the view (SELECT includes it)",
			fmt.Sprintf("Nothing of database %q was written. To dump the rest without the view, use --exclude-table=<view>", cfg.Database))
	}
	return kept, nil
}

// unreadView is a view, as "db.view", whose target is not known. stopped
// is its statement as far as it could be read, "" if the server does not
// show it.
type unreadView struct{ name, stopped string }

// unreadError is the refusal to go on with such views. grant is what a
// login that is not shown one needs, rest what was not done and how to go
// on without the view.
func unreadError(views []unreadView, grant, rest string) error {
	var hidden, why []string
	for _, v := range views {
		if v.stopped == "" {
			hidden = append(hidden, v.name)
			continue
		}
		why = append(why, fmt.Sprintf("cannot read which table materialized view %s writes to: this dbdr does not know what its statement says at the end of [%s]. Use a newer dbdr", v.name, v.stopped))
	}
	if len(hidden) > 0 {
		why = append(why, fmt.Sprintf("cannot read which table materialized view(s) %s write to: the server does not show this login their CREATE statement; %s", strings.Join(hidden, ", "), grant))
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s. %s", strings.Join(why, ". Also, "), rest))
}

func filterTables(entities []*entity, cfg *config.Config, writesSchema bool) ([]*entity, error) {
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
		fmt.Fprintf(safe.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(names), strings.Join(names, ", "))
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
