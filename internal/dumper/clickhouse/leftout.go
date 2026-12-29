package clickhouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// What a dump leaves out, it says, on the terminal and in the manifest
// (bugs 0023 and 0025): what is not in system.tables, and rows that a
// SELECT does not give.

// entities reads the database's tables, and finds out which of them cannot
// be read.
func (d *Dumper) entities(ctx context.Context, database string) ([]*entity, error) {
	entities, err := introspect(ctx, d.conn, database)
	if err != nil {
		return nil, err
	}
	for _, e := range entities {
		switch e.Engine {
		case "Set", "TimeSeries", "File":
			rows, err := d.conn.Query(ctx, "SELECT * FROM "+tableName(e.Database, e.Name)+" LIMIT 1")
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				_ = rows.Close()
			}
			// Any other error is one for the run that reads the table.
			var ex *ch.Exception
			if errors.As(err, &ex) {
				e.NotReadable, e.NoFile = ex.Code == notImplemented, ex.Code == noFile
			}
		}
	}
	return entities, nil
}

// offList is what is there and does not work: tables and views that are
// detached, and views whose schedule is stopped. dbdr leaves views like
// that if it is killed during a restore.
type offList struct {
	detached, stopped []string
	// unchecked says why one of the lists could not be read.
	unchecked []string
}

// listOff reads what is off in a database. A server too old to have
// view_refreshes has no such views.
func listOff(ctx context.Context, ask func(context.Context, string) (string, error), database string) (o offList, err error) {
	read := func(table, query string) ([]string, error) {
		out, err := ask(ctx, query+" WHERE database = "+quoteString(database)+" ORDER BY name FORMAT JSONEachRow")
		switch code := serverCode(err); {
		case code == unknownTable && table == "view_refreshes":
			return nil, nil
		case code == unknownTable:
			o.unchecked = append(o.unchecked, "detached tables (this server has no system."+table+")")
			return nil, nil
		case code == 497 && table == "view_refreshes":
			o.unchecked = append(o.unchecked, "stopped views (this login may not read system."+table+")")
			return nil, nil
		case code == 497:
			o.unchecked = append(o.unchecked, "detached tables (this login may not read system."+table+")")
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("read system.%s: %w", table, err)
		}
		var names []string
		for dec := json.NewDecoder(strings.NewReader(out)); dec.More(); {
			var row struct {
				Name string `json:"name"`
			}
			if err := dec.Decode(&row); err != nil {
				return nil, fmt.Errorf("read system.%s: %w", table, err)
			}
			names = append(names, row.Name)
		}
		return names, nil
	}
	// A server before 26 lists what a refresh worked with, long gone.
	if o.detached, err = read("detached_tables", "SELECT table AS name FROM system.detached_tables"); err != nil {
		return o, err
	}
	o.detached = slices.DeleteFunc(o.detached, func(name string) bool { return strings.HasPrefix(name, ".tmp.inner") })
	o.stopped, err = read("view_refreshes", "SELECT view AS name FROM (SELECT * FROM system.view_refreshes WHERE status = '"+disabled+"')")
	return o, err
}

const killedRestore = "An interrupted restore can be the cause"

// sayOffAlready tells what was off in the loaded databases before the load.
// dbdr leaves it so: it cannot know who took it off, or why. told are views
// that something was said about already.
func (l *nativeLoader) sayOffAlready(ctx context.Context, load nativeLoad, told func(dumper.TableRef) bool) error {
	var seen []string
	for _, t := range load.tables {
		if slices.Contains(seen, t.Database) {
			continue
		}
		seen = append(seen, t.Database)
		o, err := listOff(ctx, l.query, t.Database)
		if err != nil {
			return err
		}
		for _, n := range o.detached {
			fmt.Fprintf(safe.Stderr, "%s.%s is detached and will stay so (ATTACH TABLE %s). %s\n", t.Database, n, tableName(t.Database, n), killedRestore)
		}
		for _, n := range o.stopped {
			if !told(dumper.TableRef{Database: t.Database, Table: n}) {
				fmt.Fprintf(safe.Stderr, "%s.%s does not refresh and will stay so (SYSTEM START VIEW %s). %s\n", t.Database, n, tableName(t.Database, n), killedRestore)
			}
		}
		for _, u := range o.unchecked {
			fmt.Fprintf(safe.Stderr, "%s: not checked for %s\n", t.Database, u)
		}
	}
	return nil
}

// sayLeftOut tells what of the database is not in the dump of entities.
func (d *Dumper) sayLeftOut(ctx context.Context, w io.Writer, entities []*entity, cfg *config.Config) error {
	lines, err := d.leftOut(ctx, entities, cfg)
	if err != nil {
		return err
	}
	o, err := listOff(ctx, d.askNative, cfg.Database)
	if err != nil {
		return err
	}
	for _, n := range o.detached {
		if cfg.Tables.Keep(n) {
			lines = append(lines, fmt.Sprintf("%s.%s: detached, not in this dump (ATTACH TABLE %s to include it)", cfg.Database, n, tableName(cfg.Database, n)))
		}
	}
	for _, u := range o.unchecked {
		lines = append(lines, fmt.Sprintf("%s: not checked for %s", cfg.Database, u))
	}
	for _, line := range lines {
		d.say(w, line)
		cfg.Report.AddLeftOut(cfg.Database, line)
	}
	// Such a view is in the dump, and runs where it is restored.
	for _, n := range o.stopped {
		if cfg.Tables.Keep(n) {
			d.say(w, fmt.Sprintf("%s.%s does not refresh on this server (SYSTEM START VIEW %s). %s", cfg.Database, n, tableName(cfg.Database, n), killedRestore))
		}
	}
	return nil
}

// say prints a line once, although a run may come by twice, for the schema
// and for the rows.
func (d *Dumper) say(w io.Writer, line string) {
	if slices.Contains(d.printed, line) {
		return
	}
	if len(d.printed) == 0 {
		fmt.Fprintln(w) // the caller's progress line is still open
	}
	d.printed = append(d.printed, line)
	fmt.Fprintf(w, "  %s\n", line)
}

// size is what system.tables says of a table's rows; nil is unknown.
type size struct {
	Database string  `json:"database"`
	Name     string  `json:"name"`
	Rows     *uint64 `json:"total_rows"`
}

func (d *Dumper) sizes(ctx context.Context, where string) ([]size, error) {
	out, err := d.askNative(ctx, "SELECT database, name, total_rows FROM system.tables WHERE "+where+" ORDER BY name FORMAT JSONEachRow")
	if err != nil {
		return nil, fmt.Errorf("read system.tables: %w", err)
	}
	var all []size
	for dec := json.NewDecoder(strings.NewReader(out)); dec.More(); {
		var s size
		if err := dec.Decode(&s); err != nil {
			return nil, fmt.Errorf("read system.tables: %w", err)
		}
		all = append(all, s)
	}
	return all, nil
}

// leftOut are the rows that a SELECT of the entities does not give.
func (d *Dumper) leftOut(ctx context.Context, entities []*entity, cfg *config.Config) ([]string, error) {
	if cfg.SchemaOnly {
		return nil, nil // the rest is about rows
	}
	hidden, err := d.sizes(ctx, "database = "+quoteString(cfg.Database)+" AND startsWith(name, '.inner')")
	if err != nil {
		return nil, err
	}
	names, err := d.askNative(ctx, "SELECT name, toString(uuid) AS uuid FROM system.tables WHERE database = "+quoteString(cfg.Database)+" AND NOT startsWith(name, '.inner') FORMAT JSONEachRow")
	if err != nil {
		return nil, fmt.Errorf("read system.tables: %w", err)
	}
	owners := map[string]bool{} // the endings of a hidden table's name
	for dec := json.NewDecoder(strings.NewReader(names)); dec.More(); {
		var t struct{ Name, UUID string }
		if err := dec.Decode(&t); err != nil {
			return nil, fmt.Errorf("read system.tables: %w", err)
		}
		owners[".inner."+t.Name] = true
		if t.UUID != nilUUID {
			owners[t.UUID] = true
		}
	}
	lines := orphans(cfg, hidden, owners)

	for _, e := range entities {
		switch {
		case e.Engine == "Buffer":
			line, err := d.waiting(ctx, e)
			if err != nil {
				return nil, err
			}
			if line != "" {
				lines = append(lines, line)
			}
		case e.Engine == "WindowView" && slices.ContainsFunc(hidden, func(s size) bool { return s.Name == ".inner.target."+e.UUID }):
			lines = append(lines, fmt.Sprintf("%s: a window view with a table of its own; the rows in it are not in this dump", e.qualifiedName()))
		case e.NotReadable:
			lines = append(lines, fmt.Sprintf("%s: this server cannot read a table with engine %s; its rows are not in this dump", e.qualifiedName(), e.Engine))
		case e.Engine == "Alias":
			t, ok := serverViews{}.passedTo(e.ref(), tableEngine{e.Engine, e.EngineFull})
			if !ok || !slices.Contains(cfg.Databases, t.Database) {
				lines = append(lines, fmt.Sprintf("%s: an Alias of %s.%s; its rows are not in this dump, dump database %s as well", e.qualifiedName(), t.Database, t.Table, t.Database))
			}
		}
	}
	return lines, nil
}

// orphans tells which hidden tables have no view that they belong to: it
// is detached, and shown to nobody on an older server.
func orphans(cfg *config.Config, hidden []size, owners map[string]bool) (lines []string) {
	for _, h := range hidden {
		uuid := h.Name[strings.LastIndexByte(h.Name, '.')+1:]
		if owners[uuid] || owners[h.Name] || !cfg.Tables.Keep(h.Name) {
			continue
		}
		rows := "its rows"
		if h.Rows != nil {
			rows = fmt.Sprintf("its %d row(s)", *h.Rows)
		}
		lines = append(lines, fmt.Sprintf("%s.%s: the table of a view that is not there, detached or not shown to this login; %s are not in this dump", h.Database, h.Name, rows))
	}
	return lines
}

// waiting tells about rows that a Buffer table has not written on yet. The
// server counts those of the table behind it with them.
func (d *Dumper) waiting(ctx context.Context, e *entity) (string, error) {
	t, ok := serverViews{}.passedTo(e.ref(), tableEngine{e.Engine, e.EngineFull})
	if !ok {
		return "", nil
	}
	is := func(t dumper.TableRef) string {
		return "database = " + quoteString(t.Database) + " AND name = " + quoteString(t.Table)
	}
	found, err := d.sizes(ctx, is(e.ref())+" OR "+is(t))
	if err != nil {
		return "", err
	}
	return waitingLine(e, t, found), nil
}

func waitingLine(e *entity, t dumper.TableRef, found []size) string {
	var all, behind uint64
	for _, s := range found {
		if s.Rows == nil {
			return "" // of a table that does not know, a Distributed one
		}
		if s.Database == e.Database && s.Name == e.Name {
			all = *s.Rows
		} else {
			behind = *s.Rows
		}
	}
	if all <= behind {
		return ""
	}
	if t.Table == "" {
		return fmt.Sprintf("%s: a Buffer without a table behind it; its %d row(s) are not in this dump", e.qualifiedName(), all)
	}
	return fmt.Sprintf("%s: %d row(s) not yet in %s.%s, and not in this dump (OPTIMIZE TABLE %s writes them on)",
		e.qualifiedName(), all-behind, t.Database, t.Table, tableName(e.Database, e.Name))
}
