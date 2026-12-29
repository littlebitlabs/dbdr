// Cross-engine, engine-neutral dump/restore (--format=portable). See
// internal/schema and internal/portable's package docs for the overall
// design: the dump side never names a destination engine at all
// (ToSchema/DumpPortableData), and the destination-specific work
// (ApplyPortableSchema/LoadPortableData) only happens at restore time,
// driven by whichever backend `-dt` selects there.
package clickhouse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/shopspring/decimal"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// chColumn is one column's introspected shape, queried separately from
// entity's own create_table_query text since that text is ClickHouse
// DDL syntax and the portable path needs to rebuild the column list
// generically against the neutral IR instead.
type chColumn struct {
	Name        string
	Type        string
	DefaultExpr string
	Comment     string
	IsOrderKey  bool
}

func introspectColumnsPortable(ctx context.Context, d *Dumper, database string) (map[string][]chColumn, error) {
	rows, err := d.conn.Query(ctx, `
		SELECT table, name, type, default_expression, comment, is_in_primary_key
		FROM system.columns
		WHERE database = $1
		ORDER BY table, position`, database)
	if err != nil {
		return nil, fmt.Errorf("query system.columns: %w", err)
	}
	defer rows.Close()

	result := map[string][]chColumn{}
	for rows.Next() {
		var table string
		var c chColumn
		var isKey uint8
		if err := rows.Scan(&table, &c.Name, &c.Type, &c.DefaultExpr, &c.Comment, &isKey); err != nil {
			return nil, fmt.Errorf("scan system.columns row: %w", err)
		}
		c.IsOrderKey = isKey != 0
		result[table] = append(result[table], c)
	}
	return result, rows.Err()
}

// portableTables introspects cfg.Database and returns the hasData()
// tables to include (schema and data both use the same filtered list,
// so this is shared): Views have no storage, MaterializedViews have no
// clean neutral equivalent for a live insert trigger writing into a
// separate table, and Distributed/Dictionary/streaming engines source
// data elsewhere -- hasData() already encodes exactly this distinction.
func portableTables(ctx context.Context, d *Dumper, cfg *config.Config) ([]*entity, error) {
	entities, err := introspect(ctx, d.conn, cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: introspect database %q: %w", cfg.Database, err)
	}
	// The portable format carries tables only, so nothing kept can
	// depend on something left out.
	if entities, err = applyTableFilter(entities, cfg, false); err != nil {
		return nil, err
	}
	var tables []*entity
	for _, e := range entities {
		if e.isInternal() {
			continue
		}
		if !e.hasData() {
			if e.Engine == "MaterializedView" || e.Engine == "View" {
				where := "its data doesn't live here to begin with"
				if e.MVTarget != "" {
					where = "its data is in the table it writes to, " + e.MVTarget
				}
				fmt.Fprintf(safe.Stderr, "warning: %s.%s (%s) has no portable equivalent, not included -- %s\n", e.Database, e.Name, e.Engine, where)
			}
			continue
		}
		tables = append(tables, e)
	}
	if !cfg.SchemaOnly {
		leaveElsewhere(safe.Stderr, entities, cfg)
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name }) // no real inter-table dependencies exist among plain ClickHouse tables (no FKs)
	return tables, nil
}

// ToSchema converts tables/cols (as already introspected) into the
// neutral IR.
func toSchemaTables(tables []*entity, columnsByTable map[string][]chColumn) []schema.Table {
	out := make([]schema.Table, 0, len(tables))
	for _, e := range tables {
		var cols []schema.Column
		var flaggedKey, names []string
		for _, c := range columnsByTable[e.Name] {
			names = append(names, c.Name)
		}
		for _, c := range columnsByTable[e.Name] {
			t, nullable, ok := schema.ParseCHType(c.Type)
			if !ok {
				fmt.Fprintf(safe.Stderr, "warning: %s.%s: column %q has type %q with no recognized neutral equivalent, mapped to string\n", e.Database, e.Name, c.Name, c.Type)
				t, nullable = schema.Type{Kind: schema.KindString}, true
			}
			userComment, origin, hasMarker := schema.DecodeComment(c.Comment)
			if hasMarker {
				// This column's native type (c.Type) is a destination
				// engine's best lossy stand-in for whatever it actually
				// was upstream (e.g. Decimal(20,0) standing in for a
				// UInt64 with no matching Postgres type) -- the marker
				// left by a previous ApplyPortableSchema recovers the
				// original exactly instead of re-inferring the lossy one.
				t = *origin
			}
			col := schema.Column{Name: c.Name, Type: t, Nullable: nullable, Comment: userComment}
			if c.DefaultExpr != "" {
				col.Default = &schema.Expr{SourceDialect: string(config.ClickHouse), Text: c.DefaultExpr}
			}
			cols = append(cols, col)
			if c.IsOrderKey {
				flaggedKey = append(flaggedKey, c.Name)
			}
		}
		// The sorting key's own text gives the key's column order;
		// system.columns only says *whether* a column is in the key, and
		// lists columns in table order (bug 0002). The flags remain the
		// fallback for a key that names no column at all.
		orderKey := orderKeyColumns(splitTopLevelExpressions(e.SortingKey), names)
		if len(orderKey) == 0 {
			orderKey = flaggedKey
		}
		out = append(out, schema.Table{Name: e.Name, Columns: cols, OrderKey: orderKey})
	}
	return out
}

// checkUTF8 refuses names that the portable schema, which is JSON, would
// change: two of them could become the same one.
func checkUTF8(tables []schema.Table) error {
	for _, t := range tables {
		names := []string{t.Name}
		for _, c := range t.Columns {
			names = append(names, c.Name)
		}
		for _, n := range names {
			if !utf8.ValidString(n) {
				return exitcode.Wrap(exitcode.Refused, fmt.Errorf("table %q: the name %q is not UTF-8, which the portable format cannot hold. Nothing was written. Use --exclude-table, or --format=native or sql", t.Name, n))
			}
		}
	}
	return nil
}

// DumpPortableSchema writes cfg.Database's schema as engine-neutral JSON.
func (d *Dumper) DumpPortableSchema(ctx context.Context, w io.Writer, cfg *config.Config) error {
	if d.conn == nil {
		return fmt.Errorf("clickhouse: not connected")
	}
	tables, err := portableTables(ctx, d, cfg)
	if err != nil {
		return err
	}
	columnsByTable, err := introspectColumnsPortable(ctx, d, cfg.Database)
	if err != nil {
		return fmt.Errorf("clickhouse: introspect columns: %w", err)
	}

	schemaTables := toSchemaTables(tables, columnsByTable)
	if err := checkUTF8(schemaTables); err != nil {
		return err
	}
	version := portable.VersionFor(schemaTables)
	cfg.Report.NeedsVersion(version)
	db := schema.Database{FormatVersion: version, DbdrVersion: formatver.Writer,
		Name: cfg.Database, Tables: schemaTables}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(db)
}

// DumpPortableData writes cfg.Database's data in the neutral binary row
// format. Tables at or under --fetch-batch-size are grouped into one
// file at outputBase; a table over that threshold gets its own
// "<base>_<table>.dbdata" instead, extracted via retried, key-paginated
// chunks (as writeData in data.go does, built for the same
// reason: a single unbounded query over a 100M+ row table risks
// stalling past clickhouse-go's read timeout with no way to resume
// other than restarting the whole table) -- so a billion-row table is
// neither one unbroken query nor one huge file to move whole, and a
// transient failure only costs that table's progress.
func (d *Dumper) DumpPortableData(ctx context.Context, outputBase string, cfg *config.Config) (written []string, err error) {
	if d.conn == nil {
		return nil, fmt.Errorf("clickhouse: not connected")
	}
	tables, err := portableTables(ctx, d, cfg)
	if err != nil {
		return nil, err
	}
	columnsByTable, err := introspectColumnsPortable(ctx, d, cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: introspect columns: %w", err)
	}
	schemaTables := toSchemaTables(tables, columnsByTable)
	if err := checkUTF8(schemaTables); err != nil {
		return nil, err
	}

	if err := cfg.Resume.CheckTables(cfg.Database, shapes(tables)); err != nil {
		return nil, err
	}

	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}

	files := compress.NewRowFiles(outputBase, cfg, schemaTables)
	if err := cfg.Resume.CheckNames(cfg.Database, portable.VersionFor(schemaTables)); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			files.Abort()
			written = nil
		}
	}()

	dumpTable := func(i int, pw *portable.Writer, rowCount uint64) error {
		e := tables[i]
		n, err := dumpOneTablePortable(ctx, d, pw, files.Section(schemaTables[i]), e, schemaTables[i].Columns, cfg, rowCount, chunkSize)
		if err != nil {
			return fmt.Errorf("clickhouse: stream data for %s: %w", e.Name, err)
		}
		cfg.Report.AddRows(cfg.Database, e.Name, int64(n), true)
		own, err := files.TableDone(ctx, cfg.Database, e.Name, resume.Finished{Shape: shape(e)})
		if err != nil {
			return err
		}
		if own != "" {
			own = " -> " + own
		}
		fmt.Fprintf(safe.Stderr, "  %s.%s: %d row(s)%s\n", e.Database, e.Name, n, own)
		return nil
	}

	// Small tables first, all in one file; see compress.RowFiles.
	type large struct {
		index int
		rows  uint64
	}
	var later []large
	for i, e := range tables {
		if t := cfg.Resume.Finished(cfg.Database, e.Name); t != nil {
			files.Skip(t)
			continue
		}
		var rowCount uint64
		countQuery := fmt.Sprintf("SELECT count() FROM %s.%s", quoteIdent(e.Database), quoteIdent(e.Name))
		if err := d.conn.QueryRow(ctx, countQuery).Scan(&rowCount); err != nil {
			return nil, fmt.Errorf("clickhouse: count rows for %s: %w", e.Name, err)
		}
		if rowCount > uint64(chunkSize) {
			later = append(later, large{i, rowCount})
			continue
		}
		pw, err := files.Small()
		if err != nil {
			return nil, err
		}
		if pw == nil {
			later = append(later, large{i, rowCount})
			continue
		}
		if err := dumpTable(i, pw, rowCount); err != nil {
			return nil, err
		}
	}
	if err := files.SmallDone(); err != nil {
		return nil, err
	}
	for _, l := range later {
		pw, err := files.Large(schemaTables[l.index])
		if err != nil {
			return nil, err
		}
		if err := dumpTable(l.index, pw, l.rows); err != nil {
			return nil, err
		}
	}
	return files.Files(), nil
}

// dumpOneTablePortable writes e's table header, with section as its name
// there, and its rows to pw, using
// retried key-range chunking when e has a usable sorting key, or a
// single unchunked query otherwise (a keyless table -- Log-family
// engines, an explicit ORDER BY tuple() -- has no column to paginate
// by; it still lands in its own file if it's large, just without
// mid-table retry).
func dumpOneTablePortable(ctx context.Context, d *Dumper, pw *portable.Writer, section string, e *entity, cols []schema.Column, cfg *config.Config, rowCount uint64, chunkSize int) (int, error) {
	before := pw.Bytes()
	cfg.Report.Begin(e.Database, e.Name)
	defer func() { cfg.Report.End(e.Database, e.Name, pw.Bytes()-before) }()

	if err := pw.WriteTable(section, cols); err != nil {
		return 0, fmt.Errorf("write table header: %w", err)
	}
	keyExprs := splitTopLevelExpressions(e.SortingKey)
	var n int
	var err error
	if len(keyExprs) > 0 {
		splitExpr := keyExprs[0] // quantile aggregates take one expression; splitting on the leading key column is enough to partition every row into exactly one range
		n, err = streamTableRowsChunked(ctx, d, pw, e, cols, cfg, splitExpr, rowCount, chunkSize)
	} else {
		var want uint64
		if want, err = countRows(ctx, d, e, ""); err != nil {
			return 0, err
		}
		if n, err = streamTableRows(ctx, d.conn, pw, e, cols); err == nil {
			err = checkAllRead(ctx, d, e, "", want, n)
		}
	}
	if err != nil {
		return n, err
	}
	return n, pw.EndTable()
}

// streamTableRows fetches e's data in one unbounded query -- used for
// tables small enough not to need chunking, and as the fallback for a
// large table with no usable sorting key to paginate by.
func streamTableRows(ctx context.Context, conn driver.Conn, pw *portable.Writer, e *entity, cols []schema.Column) (int, error) {
	query := fmt.Sprintf("SELECT * FROM %s.%s", quoteIdent(e.Database), quoteIdent(e.Name))
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	columnTypes := rows.ColumnTypes()
	scanTypes := make([]reflect.Type, len(columnTypes))
	for i, ct := range columnTypes {
		scanTypes[i] = ct.ScanType()
	}

	rowCount := 0
	for rows.Next() {
		dest := make([]any, len(scanTypes))
		for i, t := range scanTypes {
			dest[i] = reflect.New(t).Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return rowCount, fmt.Errorf("scan row %d: %w", rowCount+1, err)
		}
		vals := make([]any, len(dest))
		for i, dv := range dest {
			vals[i] = reflect.ValueOf(dv).Elem().Interface()
		}
		if err := pw.WriteRow(cols, vals); err != nil {
			return rowCount, err
		}
		rowCount++
	}
	return rowCount, rows.Err()
}

// streamTableRowsChunked paginates e's data via non-overlapping static
// ranges on splitExpr (its leading sorting-key expression), computed once
// up front from a single quantiles() pass -- not a keyset cursor. A
// cursor (`WHERE key > lastValue ORDER BY key LIMIT n`) silently drops
// rows that tie with the boundary value across two separate chunk
// queries whenever the key isn't unique, since ClickHouse doesn't
// guarantee stable ordering for tied values across queries; a static
// range's bounds are self-contained, so every row lands in exactly one
// range regardless of ties. Mirrors dumpEntityNative in native.go, which
// established this exact pattern for --format=native.
func streamTableRowsChunked(ctx context.Context, d *Dumper, pw *portable.Writer, e *entity, cols []schema.Column, cfg *config.Config, splitExpr string, rowCount uint64, chunkSize int) (int, error) {
	numRanges := int(rowCount / uint64(chunkSize))
	if numRanges < 1 {
		numRanges = 1
	}
	if numRanges > maxNativeRanges {
		numRanges = maxNativeRanges
	}
	if numRanges == 1 {
		return fetchRangePortable(ctx, d, cfg, pw, e, cols, "")
	}

	boundaries, err := computeRangeBoundaries(ctx, d.conn, e, splitExpr, "", numRanges)
	if err != nil {
		if isUnsupportedQuantileType(err) {
			// quantiles() doesn't support this column's type (e.g.
			// String). A single unchunked fetch is always correct, just
			// not chunked.
			return fetchRangePortable(ctx, d, cfg, pw, e, cols, "")
		}
		return 0, fmt.Errorf("compute range boundaries: %w", err)
	}

	predicates := buildRangePredicates(splitExpr, boundaries)
	totalRows := 0
	for _, predicate := range predicates {
		n, err := fetchRangePortable(ctx, d, cfg, pw, e, cols, predicate)
		totalRows += n
		if err != nil {
			return totalRows, fmt.Errorf("fetch range (after %d row(s) already dumped): %w", totalRows, err)
		}
	}
	return totalRows, nil
}

// fetchRangePortable runs one bounded, range-predicated SELECT and
// writes its rows to pw, retrying (with reconnect) on a transient error.
// Rows are buffered in full before any of them are written to pw, so a
// failed/retried attempt never leaves partial or duplicate rows in the
// output -- a retry just re-issues the exact same (static) query.
func fetchRangePortable(ctx context.Context, d *Dumper, cfg *config.Config, pw *portable.Writer, e *entity, cols []schema.Column, predicate string) (int, error) {
	maxAttempts := cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	query := fmt.Sprintf("SELECT * FROM %s.%s", quoteIdent(e.Database), quoteIdent(e.Name))
	if predicate != "" {
		query += " WHERE " + predicate
	}

	var rows [][]any
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var want uint64
		if want, err = countRows(ctx, d, e, predicate); err == nil {
			rows, err = fetchRowsBuffered(ctx, d.conn, query, len(cols))
		}
		if err == nil {
			err = checkAllRead(ctx, d, e, predicate, want, len(rows))
		}
		if err == nil {
			break
		}
		if attempt == maxAttempts || !isRetryableErr(err) {
			break
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		time.Sleep(backoff)

		if rerr := d.reconnect(ctx, cfg); rerr != nil {
			return 0, fmt.Errorf("reconnect after fetch failure: %w", rerr)
		}
	}
	if err != nil {
		return 0, err
	}

	for _, vals := range rows {
		if err := pw.WriteRow(cols, vals); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// fetchRowsBuffered runs query and scans every returned row into a plain
// [][]any via reflection, the same generic scan streamTableRows uses.
func fetchRowsBuffered(ctx context.Context, conn driver.Conn, query string, numCols int) ([][]any, error) {
	res, err := conn.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("select data: %w", err)
	}
	defer res.Close()

	columnTypes := res.ColumnTypes()
	if len(columnTypes) != numCols {
		return nil, fmt.Errorf("unexpected column count %d, want %d", len(columnTypes), numCols)
	}
	scanTypes := make([]reflect.Type, len(columnTypes))
	for i, ct := range columnTypes {
		scanTypes[i] = ct.ScanType()
	}

	var rows [][]any
	for res.Next() {
		dest := make([]any, len(scanTypes))
		for i, t := range scanTypes {
			dest[i] = reflect.New(t).Interface()
		}
		if err := res.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan row %d: %w", len(rows)+1, err)
		}
		vals := make([]any, len(dest))
		for i, dv := range dest {
			vals[i] = reflect.ValueOf(dv).Elem().Interface()
		}
		rows = append(rows, vals)
	}
	return rows, res.Err()
}

// portableSchemaDatabaseName picks which database ApplyPortableSchema
// targets: cfg.Database (the destination `dbdr restore`'s -db flag may
// have set, possibly different from wherever the dump was taken from)
// takes precedence, falling back to db.Name -- the dump's own source
// database -- only when cfg.Database was left unset.
func portableSchemaDatabaseName(cfg *config.Config, db *schema.Database) string {
	if cfg.Database != "" {
		return cfg.Database
	}
	return db.Name
}

// ApplyPortableSchema renders db into ClickHouse DDL and applies it.
func (d *Dumper) ApplyPortableSchema(ctx context.Context, cfg *config.Config, db *schema.Database) error {
	dbName := portableSchemaDatabaseName(cfg, db)
	if err := d.Exec(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", quoteIdent(dbName))); err != nil {
		return fmt.Errorf("clickhouse: create database %q: %w", dbName, err)
	}
	for _, t := range db.Tables {
		stmt := renderCreateTable(dbName, t)
		if err := cfg.Loaded.Step("portable schema", false, func() error { return d.Exec(ctx, stmt) }, d.AlreadyExists); err != nil {
			return fmt.Errorf("clickhouse: create table %s.%s: %w", dbName, t.Name, err)
		}
	}
	return nil
}

func renderCreateTable(database string, t schema.Table) string {
	nullable := make(map[string]bool, len(t.Columns))
	var lines []string
	for _, c := range t.Columns {
		nullable[c.Name] = c.Nullable
		chType := c.Type.RenderCH()
		if c.Nullable {
			chType = "Nullable(" + chType + ")"
		}
		line := quoteIdent(c.Name) + " " + chType
		if c.Default != nil {
			if text, ok := schema.RenderDefault(c.Default); ok {
				line += " DEFAULT " + text
			} else {
				fmt.Fprintf(safe.Stderr, "warning: %s.%s: column %q's DEFAULT %q has no portable equivalent, dropped\n", database, t.Name, c.Name, c.Default.Text)
			}
		}
		// Always carries an origin-type marker (see schema.EncodeComment),
		// alongside the column's own comment if it had one -- this is
		// what lets a later dump of this same column (even after it
		// passed through a lossy destination type, e.g. a UInt64 that
		// became a Postgres numeric(20,0)) recover the exact original
		// type instead of re-inferring a possibly different one.
		line += " COMMENT " + quoteString(schema.EncodeComment(c.Type, c.Comment))
		lines = append(lines, "    "+line)
	}

	orderBy := t.OrderKey
	if len(orderBy) == 0 && len(t.Columns) > 0 {
		orderBy = []string{t.Columns[0].Name} // MergeTree requires an ORDER BY; the first column is a reasonable universal fallback
	}
	orderByQuoted := make([]string, len(orderBy))
	orderByHasNullable := false
	for i, c := range orderBy {
		orderByQuoted[i] = quoteIdent(c)
		if nullable[c] {
			orderByHasNullable = true
		}
	}

	stmt := fmt.Sprintf("CREATE TABLE %s.%s (\n%s\n) ENGINE = MergeTree ORDER BY (%s)",
		quoteIdent(database), quoteIdent(t.Name), strings.Join(lines, ",\n"), strings.Join(orderByQuoted, ", "))
	if orderByHasNullable {
		// A source column that's part of the ORDER BY can end up Nullable
		// here even though it wasn't on the source engine -- e.g. a
		// dropped DEFAULT (see the warning above) forces Nullable on this
		// same column. ClickHouse rejects a Nullable sorting key unless
		// this setting is on; there's no lossy alternative that doesn't
		// either reintroduce a fake default or reject legitimate NULLs.
		stmt += " SETTINGS allow_nullable_key = 1"
	}
	return stmt
}

// plainName matches the names that the driver reads correctly in the text
// of an INSERT. It looks for the column list with a pattern that knows
// neither quotes nor escapes: given a column "a(b" it finds no list, and
// the values go by position.
var plainName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// portableInsert is the statement that a batch of rows is sent with. If
// a column's name is not a plain one there is no column list in it
// (byList is false), and the values go in the order of the columns that
// the server answers with. A table's name that is not plain is written
// with every other byte as an escape, which leaves the driver nothing to
// take for a list, or for a VALUES or FORMAT of the statement.
func portableInsert(database, table string, cols []schema.Column) (query string, byList bool) {
	query = "INSERT INTO " + driverIdent(database) + "." + driverIdent(table)
	names := make([]string, len(cols))
	for i, c := range cols {
		if !plainName.MatchString(c.Name) {
			return query, false
		}
		names[i] = quoteIdent(c.Name)
	}
	return query + " (" + strings.Join(names, ", ") + ")", true
}

func driverIdent(name string) string {
	if plainName.MatchString(name) {
		return quoteIdent(name)
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if plainName.MatchString(name[i : i+1]) {
			b.WriteByte(name[i])
		} else {
			fmt.Fprintf(&b, `\x%02x`, name[i])
		}
	}
	return "`" + b.String() + "`"
}

// matchColumns finds each column of a table among those of the file. The
// two must be the same: without a column list the server expects a value
// for every one.
func matchColumns(there []string, cols []schema.Column) ([]int, error) {
	at := map[string]int{}
	for i, c := range cols {
		at[c.Name] = i
	}
	from := make([]int, len(there))
	var extra []string
	for i, name := range there {
		j, ok := at[name]
		if !ok {
			extra = append(extra, fmt.Sprintf("%q", name))
		}
		from[i] = j
		delete(at, name)
	}
	var missing []string
	for _, c := range cols {
		if _, ok := at[c.Name]; ok {
			missing = append(missing, fmt.Sprintf("%q", c.Name))
		}
	}
	if len(extra)+len(missing) == 0 {
		return from, nil
	}
	return nil, fmt.Errorf("a column's name has other characters than letters, digits and _, and then the table and the file must have the same columns; only the table has [%s], only the file has [%s]",
		strings.Join(extra, ", "), strings.Join(missing, ", "))
}

// LoadPortableData reads the neutral binary row format and bulk-loads it
// via clickhouse-go's native-protocol batch insert (not SQL text).
func (d *Dumper) LoadPortableData(ctx context.Context, cfg *config.Config, r io.Reader) error {
	if d.conn == nil {
		return fmt.Errorf("clickhouse: not connected")
	}
	pr := portable.NewReader(r)
	for {
		t, ok, err := pr.NextNamed(cfg.PortableTable)
		if err != nil {
			return fmt.Errorf("clickhouse: read table header: %w", err)
		}
		if !ok {
			return nil
		}
		// ClickHouse has no schemas: the table keeps its own name.
		name, cols := t.Name, t.Columns
		names := []string{name}
		if t.Schema != "" {
			names = append(names, t.Schema+"."+name)
		}
		if !cfg.Tables.Keep(names...) {
			if err := pr.SkipTable(cols); err != nil {
				return fmt.Errorf("clickhouse: skip table %q: %w", name, err)
			}
			fmt.Fprintf(safe.Stderr, "  %s: left out by --include-table/--exclude-table\n", name)
			continue
		}

		if cfg.BeforeTable != nil {
			skip, err := cfg.BeforeTable(ctx, name)
			if err != nil {
				return err
			}
			if skip {
				if err := pr.SkipTable(cols); err != nil {
					return fmt.Errorf("clickhouse: skip table %q: %w", name, err)
				}
				continue
			}
		}

		insertQuery, byList := portableInsert(cfg.Database, name, cols)
		batch, err := d.conn.PrepareBatch(ctx, insertQuery)
		if err != nil {
			return fmt.Errorf("clickhouse: prepare batch for %s: %w", name, err)
		}
		// from[i] is the place in the file of the batch's column i.
		from := make([]int, len(cols))
		for i := range cols {
			from[i] = i
		}
		if !byList {
			var there []string
			for _, c := range batch.Columns() {
				there = append(there, c.Name())
			}
			if from, err = matchColumns(there, cols); err != nil {
				_ = batch.Abort()
				return exitcode.Wrap(exitcode.Refused, fmt.Errorf("clickhouse: load %s: %w. No row of it was loaded", name, err))
			}
		}

		// batch.Append buffers every row in memory until Send -- fine for
		// a small table, but one uninterrupted batch for a 100M+ row
		// table (e.g. an analytics table) exhausts memory and gets
		// OOM-killed. Flush and start a fresh batch every chBatchFlushSize
		// rows; pgx's CopyFrom on the Postgres side streams row-by-row
		// instead and doesn't have this problem.
		const chBatchFlushSize = 100_000
		rowCount := 0
		sinceFlush := 0
		for {
			values, ok, err := pr.NextRow(cols)
			if err != nil {
				_ = batch.Abort()
				return fmt.Errorf("clickhouse: read row for %s: %w", name, err)
			}
			if !ok {
				break
			}
			converted := make([]any, len(values))
			for i, j := range from {
				converted[i], err = chGoValue(values[j], cols[j].Type)
				if err != nil {
					_ = batch.Abort()
					return fmt.Errorf("clickhouse: convert value for %s.%s: %w", name, cols[j].Name, err)
				}
			}
			if err := batch.Append(converted...); err != nil {
				_ = batch.Abort()
				return fmt.Errorf("clickhouse: append row to %s: %w", name, err)
			}
			rowCount++
			sinceFlush++
			if sinceFlush >= chBatchFlushSize {
				if err := batch.Send(); err != nil {
					return fmt.Errorf("clickhouse: send batch for %s: %w", name, err)
				}
				batch, err = d.conn.PrepareBatch(ctx, insertQuery)
				if err != nil {
					return fmt.Errorf("clickhouse: prepare batch for %s: %w", name, err)
				}
				sinceFlush = 0
			}
		}
		if err := batch.Send(); err != nil {
			return fmt.Errorf("clickhouse: send batch for %s: %w", name, err)
		}
		fmt.Fprintf(safe.Stderr, "  %s.%s: %d row(s)\n", cfg.Database, name, rowCount)
		cfg.Report.AddRows(cfg.Database, name, int64(rowCount), true)
		if cfg.AfterTable != nil {
			if err := cfg.AfterTable(ctx, name, int64(rowCount)); err != nil {
				return err
			}
		}
	}
}

// chGoValue converts a portable-decoded canonical value (see
// internal/portable's doc) into the concrete Go type clickhouse-go's
// batch.Append expects for the given neutral type.
func chGoValue(v any, t schema.Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t.Kind {
	case schema.KindInt:
		n := v.(int64)
		switch {
		case t.Width <= 8:
			return int8(n), nil
		case t.Width <= 16:
			return int16(n), nil
		case t.Width <= 32:
			return int32(n), nil
		default:
			return n, nil
		}
	case schema.KindUint:
		n := v.(uint64)
		switch {
		case t.Width <= 8:
			return uint8(n), nil
		case t.Width <= 16:
			return uint16(n), nil
		case t.Width <= 32:
			return uint32(n), nil
		default:
			return n, nil
		}
	case schema.KindFloat:
		f := v.(float64)
		if t.Width <= 32 {
			return float32(f), nil
		}
		return f, nil
	case schema.KindDecimal:
		s := v.(string)
		dec, err := decimal.NewFromString(s)
		if err != nil {
			return nil, err
		}
		return dec, nil
	case schema.KindArray:
		return chGoArray(v, t)
	default:
		// String/Bytes/UUID/INet/JSON/Bool/Date/DateTime all already
		// decode to the exact Go type clickhouse-go expects (string,
		// bool, time.Time).
		return v, nil
	}
}

func chGoArray(v any, t schema.Type) (any, error) {
	elems := v.([]any)
	elemType := schema.Type{Kind: schema.KindString}
	if t.Elem != nil {
		elemType = *t.Elem
	}
	switch elemType.Kind {
	case schema.KindString, schema.KindBytes, schema.KindUUID, schema.KindINet, schema.KindJSON:
		out := make([]string, len(elems))
		for i, e := range elems {
			cv, err := chGoValue(e, elemType)
			if err != nil {
				return nil, err
			}
			out[i], _ = cv.(string)
		}
		return out, nil
	default:
		// Generic fallback for other element types: build a concrete
		// slice via reflection so clickhouse-go sees []T, not []any.
		converted := make([]any, len(elems))
		var sample any
		for i, e := range elems {
			cv, err := chGoValue(e, elemType)
			if err != nil {
				return nil, err
			}
			converted[i] = cv
			sample = cv
		}
		if sample == nil {
			return []string{}, nil
		}
		out := reflect.MakeSlice(reflect.SliceOf(reflect.TypeOf(sample)), len(converted), len(converted))
		for i, cv := range converted {
			out.Index(i).Set(reflect.ValueOf(cv))
		}
		return out.Interface(), nil
	}
}

// orderKeyColumns returns the columns of a sorting key, in key order.
// keyExprs is the key split into top-level expressions (see
// splitTopLevelExpressions); columns are the table's column names.
//
// An expression that is itself a column name (optionally backticked)
// contributes that column. Any other expression, e.g.
// toStartOfMonth(created_at), contributes each column it mentions as a
// whole identifier, in the order they appear. A column already taken by
// an earlier expression is not repeated.
func orderKeyColumns(keyExprs []string, columns []string) []string {
	known := make(map[string]bool, len(columns))
	for _, c := range columns {
		known[c] = true
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if known[name] && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, expr := range keyExprs {
		if name := UnquoteIdent(expr); known[name] {
			add(name)
			continue
		}
		for _, ident := range identifierRe.FindAllString(expr, -1) {
			add(UnquoteIdent(ident))
		}
	}
	return out
}

// identifierRe matches a backticked identifier or a bare word -- every
// token in an expression that could name a column. Function names and
// keywords match too, but are discarded by orderKeyColumns because they
// aren't columns of the table.
var identifierRe = regexp.MustCompile(quotedName + "|[A-Za-z_][A-Za-z0-9_]*")
