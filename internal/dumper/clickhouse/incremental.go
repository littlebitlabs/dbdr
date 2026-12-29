package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// This file finds what changed since an earlier dump (issue #35;
// docs/design/0035-incremental.md).

const nilUUID = "00000000-0000-0000-0000-000000000000"

// onePiece is the ID a table's partitions are recorded under when the
// table is only ever dumped whole or not at all.
const onePiece = "*"

// tableState is what a table's parts say of its content. A definition of
// "" means that they say nothing for certain.
type tableState struct {
	definition string
	partitions []report.Partition
}

// part is a row of system.parts.
type part struct {
	Partition string
	Rows      uint64
	Hash      string // the server's checksum of all the part's files
}

// tableState reads the active parts of e.
func (d *Dumper) tableState(ctx context.Context, e *entity) (tableState, error) {
	storage, whole := e.Name, false
	switch {
	case e.UUID == "" || e.UUID == nilUUID:
		return tableState{}, nil
	case e.Engine == "MaterializedView": // its own table, not a TO target
		storage, whole = ".inner_id."+e.UUID, true
	case !strings.Contains(e.Engine, "MergeTree"):
		return tableState{}, nil
	}
	rows, err := d.conn.Query(ctx, `
		SELECT partition_id, rows, hash_of_all_files
		FROM system.parts WHERE database = $1 AND table = $2 AND active ORDER BY partition_id, hash_of_all_files`, e.Database, storage)
	if err != nil {
		return d.noParts(e, err)
	}
	defer rows.Close()
	var parts []part
	var total uint64
	for rows.Next() {
		var p part
		if err := rows.Scan(&p.Partition, &p.Rows, &p.Hash); err != nil {
			return tableState{}, fmt.Errorf("scan system.parts row: %w", err)
		}
		if p.Hash == "" { // a part without checksums says nothing
			return tableState{}, nil
		}
		total += p.Rows
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return d.noParts(e, err)
	}
	if total == 0 {
		// Empty, or rows that this login sees and parts that it does not.
		var n uint64
		if err := d.conn.QueryRow(ctx, fmt.Sprintf("SELECT count() FROM %s.%s", quoteIdent(e.Database), quoteIdent(e.Name))).Scan(&n); err != nil {
			return tableState{}, fmt.Errorf("count rows: %w", err)
		}
		if n > 0 {
			return tableState{}, nil
		}
	}
	return stateOf(e, parts, whole), nil
}

// noParts is for a login that may not read system.parts: its dumps are
// full ones, and nothing is lost but the saving.
func (d *Dumper) noParts(e *entity, err error) (tableState, error) {
	const accessDenied = 497
	var ex *clickhouse.Exception
	if errors.As(err, &ex) && ex.Code == accessDenied {
		d.partsDenied = true
		return tableState{}, nil
	}
	return tableState{}, fmt.Errorf("query system.parts for %s.%s: %w", e.Database, e.Name, err)
}

// stateOf makes the fingerprints. The table's UUID is in each: it is
// random and in no manifest, so that a reader of one cannot test a guess
// at the definition or the content.
//
// A part's name is not used: a mutation gives a new one to every part of
// the table, also to those it does not change.
func stateOf(e *entity, parts []part, whole bool) tableState {
	hash := func(kind string, items ...string) string {
		h := sha256.New()
		for _, s := range append([]string{kind, e.UUID}, items...) {
			fmt.Fprintf(h, "%d:%s", len(s), s)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	// A patch part holds updates to rows of other parts, which reads
	// apply. Which rows it is for is not looked into: it counts for all.
	var patches []string
	byID := map[string][]string{}
	var order []string
	for _, p := range parts {
		desc := fmt.Sprintf("%d %s", p.Rows, p.Hash)
		id := p.Partition
		if strings.HasPrefix(id, "patch-") {
			patches = append(patches, desc)
			continue
		}
		if whole {
			id = onePiece
		}
		if byID[id] == nil {
			order = append(order, id)
		}
		byID[id] = append(byID[id], desc)
	}
	st := tableState{definition: hash("definition", e.CreateQuery)}
	for _, id := range order {
		st.partitions = append(st.partitions, report.Partition{ID: id,
			Fingerprint: hash("partition", append(append([]string{id}, byID[id]...), patches...)...)})
	}
	return st
}

// layerOf decides what an increment must hold of e, and the condition
// that selects the rows ("" for all).
func layerOf(cfg *config.Config, e *entity, st tableState) (increment.Table, string) {
	if !cfg.Base.Has(e.Database) {
		return increment.Table{Name: e.Name, Whole: true}, ""
	}
	t := increment.Compare(e.Name, cfg.Base.Table(e.Database, e.Name), st.definition, st.partitions)
	if t.Whole || len(t.Replaced) == 0 {
		return t, ""
	}
	ids := make([]string, len(t.Replaced))
	for i, id := range t.Replaced {
		ids[i] = quoteString(id)
	}
	return t, "_partition_id IN (" + strings.Join(ids, ", ") + ")"
}

// recordState puts into the manifest what the next increment compares
// with: st was read before the rows.
func (d *Dumper) recordState(ctx context.Context, cfg *config.Config, e *entity, st tableState) error {
	if st.definition == "" {
		return nil
	}
	after, err := d.tableState(ctx, e)
	if err != nil {
		return err
	}
	cfg.Report.SetPartitions(e.Database, e.Name, st.definition, increment.Settled(st.partitions, after.partitions))
	return nil
}

// sayUseless says why an increment came out as large as a full dump, when
// that is not because of the data.
func (d *Dumper) sayUseless(cfg *config.Config) {
	switch {
	case !cfg.Base.Has(cfg.Database):
	case d.partsDenied:
		fmt.Fprintf(safe.Stderr, "\nwarning: this login may not read system.parts, so nothing tells what changed: every table of %q was dumped whole, and the next increment will be too. Grant it: GRANT SELECT ON system.parts TO %s\n", cfg.Database, quoteIdent(cfg.Username))
	case !cfg.Base.Records(cfg.Database):
		fmt.Fprintf(safe.Stderr, "\nwarning: the base does not say what the partitions of %q held (its login could not read system.parts, or no table is a MergeTree table in a database with UUIDs), so every table was dumped whole\n", cfg.Database)
	}
}

func sayLayer(e *entity, t increment.Table, of int) {
	switch {
	case t.Whole:
	case t.Unchanged():
		fmt.Fprintf(safe.Stderr, "\n  %s.%s: unchanged", e.Database, e.Name)
	default:
		fmt.Fprintf(safe.Stderr, "\n  %s.%s: %d of %d partition(s) changed, %d gone", e.Database, e.Name, len(t.Replaced), of, len(t.Gone))
	}
}

// MayDropPartitions refuses tables that an attached materialized view
// reads from: it would write its result for the rows that are dropped
// again, and once more for those that replace them.
func (d *Dumper) MayDropPartitions(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) error {
	l, err := d.loader(cfg)
	if err != nil {
		return err
	}
	for _, t := range tables {
		views, err := l.dependentViews(ctx, t.Database, t.Table)
		if err != nil {
			return fmt.Errorf("look for materialized views that read from %s.%s: %w", t.Database, t.Table, err)
		}
		if len(views) > 0 {
			return exitcode.Wrap(exitcode.Refused, fmt.Errorf("an increment replaces partitions of %s.%s, and the materialized view(s) %s read from it while the rows of the table they write to are not in the last archive: they would count the replaced rows twice. No row was loaded. Drop the view(s) or DETACH them for the restore, or restore a full dump",
				t.Database, t.Table, strings.Join(views, ", ")))
		}
	}
	return nil
}

// DropPartitions removes partitions, by ID, from a table that the running
// restore has filled. One that is not there is not an error.
func (d *Dumper) DropPartitions(ctx context.Context, cfg *config.Config, database, table string, ids []string) error {
	l, err := d.loader(cfg)
	if err != nil {
		return err
	}
	for _, id := range ids {
		// The server's limit on the size of what may be dropped guards
		// against mistakes; these rows are this restore's own.
		q := fmt.Sprintf("ALTER TABLE %s DROP PARTITION ID %s SETTINGS max_partition_size_to_drop = 0, alter_sync = 2", l.tableName(database, table), quoteString(id))
		if _, err := l.query(ctx, q); err != nil {
			return fmt.Errorf("drop partition %s of %s.%s, which an increment replaces: %w", id, database, table, err)
		}
	}
	return nil
}
