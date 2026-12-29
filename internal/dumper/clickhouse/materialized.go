package clickhouse

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// A MATERIALIZED column is stored, but SELECT * leaves it out and INSERT
// takes no value for it. So a dump lost the values it had, and the
// restore computed new ones, which for rand64() or now64() are others
// (bug 0028).

// storeMaterialized makes an INSERT that names a MATERIALIZED column
// store the value it is given.
const storeMaterialized = "insert_allow_materialized_columns = 1"

// readMaterialized gives each of the entities that has a MATERIALIZED
// column the list of its stored columns.
func readMaterialized(ctx context.Context, conn driver.Conn, database string, entities []*entity) error {
	rows, err := conn.Query(ctx, `
		SELECT table, name, type, default_kind
		FROM system.columns
		WHERE database = $1 AND table IN (
			SELECT table FROM system.columns WHERE database = $1 AND default_kind = 'MATERIALIZED')
		ORDER BY table, position`, database)
	if err != nil {
		return fmt.Errorf("query system.columns: %w", err)
	}
	defer rows.Close()
	byName := map[string]*entity{}
	for _, e := range entities {
		byName[e.Name] = e
	}
	for rows.Next() {
		var table, name, typ, kind string
		if err := rows.Scan(&table, &name, &typ, &kind); err != nil {
			return fmt.Errorf("scan system.columns row: %w", err)
		}
		if e := byName[table]; e != nil && storedKind(kind) {
			e.Stored = append(e.Stored, config.Column{Name: name, Type: typ})
		}
	}
	return rows.Err()
}

// storedKind reports whether a column of this default_kind has values of
// its own in the table.
func storedKind(kind string) bool { return kind != "ALIAS" && kind != "EPHEMERAL" }

// selectList is what a native or SQL dump of e reads.
func (e *entity) selectList() string {
	if len(e.Stored) == 0 {
		return "*"
	}
	names := make([]string, len(e.Stored))
	for i, c := range e.Stored {
		names[i] = quoteIdent(c.Name)
	}
	return strings.Join(names, ", ")
}

// insertSettings is what an INSERT into e says after its column list.
func (e *entity) insertSettings() string {
	if len(e.Stored) == 0 {
		return ""
	}
	return " SETTINGS " + storeMaterialized
}

// destKind is one column of the destination.
type destKind struct {
	Name string `json:"name"`
	Kind string `json:"default_kind"`
}

// destKinds reads the columns of a table as it is on the server now.
func (l *nativeLoader) destKinds(ctx context.Context, database, table string) ([]destKind, error) {
	body, err := l.query(ctx, fmt.Sprintf("SELECT name, default_kind FROM system.columns WHERE database = %s AND table = %s ORDER BY position FORMAT JSONEachRow",
		quoteString(database), quoteString(l.hidden.of(database, table))))
	if err != nil {
		return nil, err
	}
	var out []destKind
	for line := range strings.Lines(body) {
		var c destKind
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// insertStatement is the INSERT that loads a table's rows from an archive
// into target, and what there is to say about its MATERIALIZED columns.
// dump is the column list the archive has for the table, nil if it has
// none: it is by an older dbdr, or the table had no such column.
func insertStatement(target string, dump []config.Column, dest []destKind) (statement string, notes []string) {
	kinds := make(map[string]string, len(dest))
	for _, c := range dest {
		kinds[c.Name] = c.Kind
	}
	inDump := make(map[string]bool, len(dump))
	var names, left []string
	for _, c := range dump {
		inDump[c.Name] = true
		if kind, ok := kinds[c.Name]; len(dest) > 0 && (!ok || !storedKind(kind)) {
			left = append(left, c.Name)
			continue
		}
		names = append(names, quoteIdent(c.Name))
	}
	var computed []string
	for _, c := range dest {
		if c.Kind == "MATERIALIZED" && !inDump[c.Name] {
			computed = append(computed, c.Name)
		}
	}
	if len(left) > 0 {
		notes = append(notes, fmt.Sprintf("the destination does not store column(s) %s of the archive, left out", quoted(left)))
	}
	if len(computed) > 0 {
		notes = append(notes, fmt.Sprintf("the archive has no values of the MATERIALIZED column(s) %s; the server computed them anew", quoted(computed)))
	}
	if len(names) == 0 {
		return fmt.Sprintf("INSERT INTO %s FORMAT Native", target), notes
	}
	settings := storeMaterialized
	if len(left) > 0 {
		settings += ", input_format_skip_unknown_fields = 1"
	}
	return fmt.Sprintf("INSERT INTO %s (%s) SETTINGS %s FORMAT Native", target, strings.Join(names, ", "), settings), notes
}

func quoted(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(out, ", ")
}

// say prints notes about a table, each once: an archive and its
// increments are loaded one by one.
func (l *nativeLoader) say(name string, notes []string) {
	for _, n := range notes {
		if l.said[name+n] {
			continue
		}
		if l.said != nil {
			l.said[name+n] = true
		}
		fmt.Fprintf(safe.Stderr, "\n  note: %s: %s", name, n)
	}
}

// storing returns ctx for the INSERTs of a portable load into a table. If
// that has a MATERIALIZED column, the server takes the file's values for it.
func (d *Dumper) storing(ctx context.Context, database, table string) (context.Context, error) {
	var n uint64
	err := d.conn.QueryRow(ctx, "SELECT count() FROM system.columns WHERE database = ? AND table = ? AND default_kind = 'MATERIALIZED'", database, table).Scan(&n)
	if err != nil {
		return ctx, fmt.Errorf("query system.columns: %w", err)
	}
	if n == 0 {
		return ctx, nil
	}
	name, value, _ := strings.Cut(storeMaterialized, " = ")
	return withSettings(ctx, []setting{{name, value}}), nil
}
