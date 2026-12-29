// Cross-engine, engine-neutral dump/restore (--format=portable). See
// internal/schema and internal/portable's package docs for the overall
// design, and clickhouse/xportable.go for the reverse direction.
package postgres

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// bufSize is the buffer size portable-format output files are wrapped
// in. portable.Writer issues many small Write calls per row (a
// length-prefixed field at a time); writing straight to an unbuffered
// *os.File turns each one into its own syscall -- measured ~65x slower
// than a buffered writer on a real 100k-row chunk.
const bufSize = 1 << 20 // 1 MiB

// portableTables introspects cfg.Database and returns the tables to
// include -- same shared filtering entity.hasData() already does for
// --format=native: views/matviews/sequences are skipped (with a warning
// for views/matviews; sequences have no row data of their own).
func portableTables(ctx context.Context, conn *pgx.Conn, cfg *config.Config) ([]*entity, error) {
	entities, err := introspect(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("postgres: introspect database %q: %w", cfg.Database, err)
	}
	// The portable format carries tables only, so nothing kept can
	// depend on something left out.
	if entities, err = applyTableFilter(entities, cfg, false); err != nil {
		return nil, err
	}
	var tables []*entity
	for _, e := range entities {
		switch e.Kind {
		case kindTable:
			if e.PartitionOf != nil {
				// The portable schema has no notion of partitioning. A
				// partitioned table is carried as one table holding every
				// row, read through the parent, so its partitions are
				// left out: including them too would carry each row
				// twice (bug 0016).
				continue
			}
			tables = append(tables, e)
		case kindView, kindMatview:
			fmt.Fprintf(os.Stderr, "warning: %s has no portable equivalent, not included (skipped)\n", e.qualifiedName())
		case kindSequence:
			// No sequence concept in every destination; the owning
			// column's already-generated values still transfer as plain data.
		}
	}
	return tables, nil
}

func toSchemaTables(tables []*entity) []schema.Table {
	out := make([]schema.Table, 0, len(tables))
	for _, e := range tables {
		var cols []schema.Column
		for _, c := range e.Columns {
			t, ok := schema.ParsePGType(c.Type)
			if !ok {
				fmt.Fprintf(os.Stderr, "warning: %s.%s: column %q has type %q with no recognized neutral equivalent, mapped to string\n", e.Schema, e.Name, c.Name, c.Type)
				t = schema.Type{Kind: schema.KindString}
			}
			userComment, origin, hasMarker := schema.DecodeComment(c.Comment)
			if hasMarker {
				// This column's native type (c.Type) is a destination
				// engine's best lossy stand-in for whatever it actually
				// was upstream (e.g. numeric(20,0) standing in for a
				// ClickHouse UInt64, which no Postgres integer type
				// covers) -- the marker left by a previous
				// ApplyPortableSchema recovers the original exactly
				// instead of re-inferring the lossy one.
				t = *origin
			}
			col := schema.Column{Name: c.Name, Type: t, Nullable: !c.NotNull, Comment: userComment}
			switch {
			case c.Generated != "":
				// The portable schema has no generated columns. The
				// column is carried as an ordinary one with its values,
				// and that is said, not done silently (bug 0017). Its
				// expression is not a default and is not carried as one.
				fmt.Fprintf(os.Stderr, "%s.%s.%s: generated column, carried as plain values\n", e.Schema, e.Name, c.Name)
			case c.Default != "":
				col.Default = &schema.Expr{SourceDialect: string(config.Postgres), Text: c.Default}
			}
			cols = append(cols, col)
		}
		out = append(out, schema.Table{Schema: e.Schema, Name: e.Name, Columns: cols, OrderKey: e.PrimaryKey})
	}
	return out
}

// DumpPortableSchema writes cfg.Database's schema as engine-neutral JSON.
func (d *Dumper) DumpPortableSchema(ctx context.Context, w io.Writer, cfg *config.Config) error {
	conn, err := d.snapshot(ctx, cfg.Database)
	if err != nil {
		return err
	}
	tables, err := portableTables(ctx, conn, cfg)
	if err != nil {
		return err
	}

	db := schema.Database{FormatVersion: formatver.Current, DbdrVersion: formatver.Writer,
		Name: cfg.Database, Tables: toSchemaTables(tables)}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(db)
}

// DumpPortableData writes cfg.Database's data in the neutral binary row
// format. Tables at or under --fetch-batch-size are grouped into one
// file at outputBase; a table over that threshold gets its own
// "<base>_<table>.dbdata" instead, extracted via retried range-chunked
// queries (reusing the same boundary computation as --format=native's
// Postgres chunking) -- so a billion-row table is neither one unbroken
// query nor one huge file to move whole, and a transient failure only
// costs that table's progress.
func (d *Dumper) DumpPortableData(ctx context.Context, outputBase string, cfg *config.Config) (written []string, err error) {
	conn, err := d.snapshot(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	tables, err := portableTables(ctx, conn, cfg)
	if err != nil {
		return nil, err
	}
	schemaTables := toSchemaTables(tables)
	if err := checkRowSecurity(ctx, conn, cfg.Database, tables); err != nil {
		return nil, err
	}

	outputBase = compress.EnsureExt(outputBase, ".dbdata")
	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}

	var group *portable.Writer
	var groupFile io.WriteCloser
	var groupBuf *bufio.Writer
	groupClosed := false

	// On any failure every file this dump created is removed: a .dbdata
	// file cut off mid-table still decodes as a clean, shorter stream,
	// and `dbdr restore` would load it as if it were complete (bug 0001).
	var created compress.Created
	defer func() {
		if err == nil {
			return
		}
		if groupFile != nil && !groupClosed {
			_ = groupFile.Close()
		}
		_ = created.RemoveAll()
		written = nil
	}()
	openGroup := func() error {
		if group != nil {
			return nil
		}
		wc, actualPath, err := compress.Open(outputBase, cfg.Compression, cfg.EncryptTo...)
		if err != nil {
			return fmt.Errorf("create %q: %w", outputBase, err)
		}
		groupBuf = bufio.NewWriterSize(wc, bufSize)
		group, groupFile = portable.NewWriter(groupBuf), wc
		created.Add(actualPath)
		written = append(written, actualPath)
		return nil
	}

	for i, e := range tables {
		cols := schemaTables[i].Columns

		var rowCount int64
		countQuery := fmt.Sprintf("SELECT count(*) FROM %s", e.dataSource())
		if err := conn.QueryRow(ctx, countQuery).Scan(&rowCount); err != nil {
			return written, fmt.Errorf("postgres: count rows for %s: %w", e.qualifiedName(), err)
		}

		if rowCount <= int64(chunkSize) {
			if err := openGroup(); err != nil {
				return written, err
			}
			n, err := dumpOneTablePortable(ctx, conn, group, e, cols, cfg, rowCount, chunkSize)
			if err != nil {
				return written, fmt.Errorf("postgres: stream data for %s: %w", e.qualifiedName(), err)
			}
			fmt.Fprintf(os.Stderr, "  %s: %d row(s)\n", e.qualifiedName(), n)
			cfg.Report.AddRows(cfg.Database, e.key(), int64(n), true)
			continue
		}

		tablePath := compress.InsertSuffix(outputBase, e.Name)
		wc, actualPath, err := compress.Open(tablePath, cfg.Compression, cfg.EncryptTo...)
		if err != nil {
			return written, fmt.Errorf("create %q: %w", tablePath, err)
		}
		created.Add(actualPath)
		bw := bufio.NewWriterSize(wc, bufSize)
		pw := portable.NewWriter(bw)
		n, err := dumpOneTablePortable(ctx, conn, pw, e, cols, cfg, rowCount, chunkSize)
		if err != nil {
			_ = wc.Close()
			return written, fmt.Errorf("postgres: stream data for %s: %w", e.qualifiedName(), err)
		}
		if err := pw.Close(); err != nil {
			_ = wc.Close()
			return written, err
		}
		if err := bw.Flush(); err != nil {
			_ = wc.Close()
			return written, fmt.Errorf("flush %q: %w", tablePath, err)
		}
		if err := wc.Close(); err != nil {
			return written, fmt.Errorf("finalize %q: %w", tablePath, err)
		}
		written = append(written, actualPath)
		fmt.Fprintf(os.Stderr, "  %s: %d row(s) -> %s\n", e.qualifiedName(), n, actualPath)
		cfg.Report.AddRows(cfg.Database, e.key(), int64(n), true)
	}

	if group != nil {
		if err := group.Close(); err != nil {
			return written, err
		}
		if err := groupBuf.Flush(); err != nil {
			return written, fmt.Errorf("flush %q: %w", outputBase, err)
		}
		groupClosed = true
		if err := groupFile.Close(); err != nil {
			return written, fmt.Errorf("finalize %q: %w", outputBase, err)
		}
	}
	return written, nil
}

// dumpOneTablePortable writes e's table header and rows to pw, using
// retried range-chunking when e has a usable primary key, or a single
// unchunked query otherwise (a table with no primary key has no column
// to split ranges on; it still lands in its own file if it's large,
// just without mid-table retry).
func dumpOneTablePortable(ctx context.Context, conn *pgx.Conn, pw *portable.Writer, e *entity, cols []schema.Column, cfg *config.Config, rowCount int64, chunkSize int) (int, error) {
	before := pw.Bytes()
	cfg.Report.Begin(cfg.Database, e.key())
	defer func() { cfg.Report.End(cfg.Database, e.key(), pw.Bytes()-before) }()

	if err := pw.WriteTable(e.Name, cols); err != nil {
		return 0, fmt.Errorf("write table header: %w", err)
	}
	var n int
	var err error
	if len(e.PrimaryKey) > 0 {
		n, err = streamTableRowsChunked(ctx, conn, pw, e, cols, cfg, rowCount, chunkSize)
	} else {
		n, err = streamTableRows(ctx, conn, pw, e, cols)
	}
	if err != nil {
		return n, err
	}
	return n, pw.EndTable()
}

// streamTableRows fetches e's data in one unbounded query -- used for
// tables small enough not to need chunking, and as the fallback for a
// large table with no primary key to split ranges on.
func streamTableRows(ctx context.Context, conn *pgx.Conn, pw *portable.Writer, e *entity, cols []schema.Column) (int, error) {
	query := fmt.Sprintf("SELECT * FROM %s", e.dataSource())
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	rowCount := 0
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return rowCount, fmt.Errorf("scan row %d: %w", rowCount+1, err)
		}
		if err := pw.WriteRow(cols, vals); err != nil {
			return rowCount, err
		}
		rowCount++
	}
	return rowCount, rows.Err()
}

// streamTableRowsChunked splits e's data into non-overlapping ranges on
// its primary key's leading column (same boundary computation as
// --format=native's Postgres chunking -- pg_stats.histogram_bounds,
// falling back to percentile_disc()), fetching one range at a time into
// memory and only writing it to pw once the range's read completes in
// full -- so a failed/retried range never leaves partial or duplicate
// rows in pw's output.
func streamTableRowsChunked(ctx context.Context, conn *pgx.Conn, pw *portable.Writer, e *entity, cols []schema.Column, cfg *config.Config, rowCount int64, chunkSize int) (int, error) {
	splitColRaw := e.PrimaryKey[0] // multi-column keys: splitting on the leading column still partitions every row into exactly one range
	splitCol := quoteIdent(splitColRaw)

	numRanges := int(rowCount / int64(chunkSize))
	if numRanges < 1 {
		numRanges = 1
	}
	if numRanges > maxNativeRanges {
		numRanges = maxNativeRanges
	}
	if numRanges == 1 {
		return fetchRangePortable(ctx, conn, cfg, e, "", pw, cols)
	}

	fmt.Fprintf(os.Stderr, "\n  %s: computing %d range boundaries on %s...", e.qualifiedName(), numRanges-1, splitCol)
	start := time.Now()
	boundaries, err := computeRangeBoundaries(ctx, conn, e, splitColRaw, splitCol, numRanges)
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return 0, fmt.Errorf("compute range boundaries: %w", err)
	}
	fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))

	predicates := buildRangePredicates(splitCol, boundaries)
	totalRows := 0
	for i, predicate := range predicates {
		fmt.Fprintf(os.Stderr, "  %s: range %d/%d...", e.qualifiedName(), i+1, len(predicates))
		rangeStart := time.Now()
		n, err := fetchRangePortable(ctx, conn, cfg, e, predicate, pw, cols)
		totalRows += n
		if err != nil {
			fmt.Fprintln(os.Stderr)
			return totalRows, err
		}
		fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(rangeStart).Round(time.Millisecond))
	}
	return totalRows, nil
}

// fetchRangePortable fetches one range's rows into memory and only
// writes them to pw once the whole range succeeds, retrying (same
// backoff as --format=native's Postgres range fetch) on failure with
// the exact same (static) query.
func fetchRangePortable(ctx context.Context, conn *pgx.Conn, cfg *config.Config, e *entity, predicate string, pw *portable.Writer, cols []schema.Column) (int, error) {
	query := fmt.Sprintf("SELECT * FROM %s", e.dataSource())
	if predicate != "" {
		query += " WHERE " + predicate
	}

	maxAttempts := cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		rangeRows, err := fetchRangeRows(ctx, conn, query)
		if err == nil {
			for _, vals := range rangeRows {
				if err := pw.WriteRow(cols, vals); err != nil {
					return 0, err
				}
			}
			return len(rangeRows), nil
		}
		lastErr = err
		if attempt == maxAttempts {
			return 0, fmt.Errorf("fetch range (attempt %d/%d): %w", attempt, maxAttempts, err)
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		time.Sleep(backoff)
	}
	return 0, lastErr
}

func fetchRangeRows(ctx context.Context, conn *pgx.Conn, query string) ([][]any, error) {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	var out [][]any
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("scan row %d: %w", len(out)+1, err)
		}
		out = append(out, vals)
	}
	return out, rows.Err()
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

// ApplyPortableSchema renders db into Postgres DDL and applies it.
func (d *Dumper) ApplyPortableSchema(ctx context.Context, cfg *config.Config, db *schema.Database) error {
	dbName := portableSchemaDatabaseName(cfg, db)
	// Mirrors Exec()'s own CREATE DATABASE handling: create it via the
	// maintenance connection, treating "already exists" as success, then
	// route everything else to a connection scoped to it.
	if err := d.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", quoteIdent(dbName))); err != nil {
		return fmt.Errorf("postgres: create database %q: %w", dbName, err)
	}

	seenSchemas := map[string]bool{"public": true}
	for _, t := range db.Tables {
		schemaName := t.Schema
		if schemaName == "" {
			schemaName = "public"
		}
		if !seenSchemas[schemaName] {
			seenSchemas[schemaName] = true
			if err := d.Exec(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", quoteIdent(schemaName))); err != nil {
				return fmt.Errorf("postgres: create schema %q: %w", schemaName, err)
			}
		}
		if err := d.Exec(ctx, renderCreateTable(schemaName, t)); err != nil {
			return fmt.Errorf("postgres: create table %s.%s: %w", schemaName, t.Name, err)
		}
	}
	return nil
}

func renderCreateTable(pgSchema string, t schema.Table) string {
	var lines []string
	var pkCols []string
	for _, c := range t.Columns {
		line := quoteIdent(c.Name) + " " + c.Type.RenderPG()
		if c.Default != nil {
			if text, ok := schema.RenderDefault(c.Default); ok {
				line += " DEFAULT " + text
			} else {
				fmt.Fprintf(os.Stderr, "warning: %s.%s: column %q's DEFAULT %q has no portable equivalent, dropped (column becomes nullable with no default)\n", pgSchema, t.Name, c.Name, c.Default.Text)
				c.Nullable = true
			}
		}
		if !c.Nullable {
			line += " NOT NULL"
		}
		lines = append(lines, "    "+line)
	}
	// Deliberately NOT a PRIMARY KEY: a source's OrderKey (ClickHouse's
	// ORDER BY, most commonly) has no uniqueness guarantee -- see
	// schema.Table.OrderKey's doc. A plain index gives back some of the
	// query-performance intent without rejecting legitimately duplicate
	// key values on load.
	if len(t.OrderKey) > 0 {
		for _, c := range t.OrderKey {
			pkCols = append(pkCols, quoteIdent(c))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s.%s (\n%s\n)", quoteIdent(pgSchema), quoteIdent(t.Name), strings.Join(lines, ",\n"))
	if len(pkCols) > 0 {
		fmt.Fprintf(&b, ";\nCREATE INDEX ON %s.%s (%s)", quoteIdent(pgSchema), quoteIdent(t.Name), strings.Join(pkCols, ", "))
	}
	// Always carries an origin-type marker (see schema.EncodeComment),
	// alongside the column's own comment if it had one -- this is what
	// lets a later dump of this same column recover its exact original
	// type instead of re-inferring a possibly different one from
	// whatever Postgres type it landed as here.
	for _, c := range t.Columns {
		fmt.Fprintf(&b, ";\nCOMMENT ON COLUMN %s.%s.%s IS %s",
			quoteIdent(pgSchema), quoteIdent(t.Name), quoteIdent(c.Name), quoteLiteral(schema.EncodeComment(c.Type, c.Comment)))
	}
	return b.String()
}

// LoadPortableData reads the neutral binary row format and bulk-loads it
// via pgx's binary COPY protocol (not SQL text).
func (d *Dumper) LoadPortableData(ctx context.Context, cfg *config.Config, r io.Reader) error {
	conn, err := d.ensureDB(ctx, cfg.Database)
	if err != nil {
		return err
	}

	pr := portable.NewReader(r)
	for {
		name, cols, ok, err := pr.NextTable()
		if err != nil {
			return fmt.Errorf("postgres: read table header: %w", err)
		}
		if !ok {
			return nil
		}

		schemaName, tableName, ok := strings.Cut(name, ".")
		if !ok {
			schemaName, tableName = "public", name
		}
		if !cfg.Tables.Keep(name, tableName) {
			if err := pr.SkipTable(cols); err != nil {
				return fmt.Errorf("postgres: skip table %q: %w", name, err)
			}
			fmt.Fprintf(os.Stderr, "  %s: left out by --include-table/--exclude-table\n", name)
			continue
		}
		colNames := make([]string, len(cols))
		for i, c := range cols {
			colNames[i] = c.Name
		}

		var readErr error
		rowCount := 0
		src := pgx.CopyFromFunc(func() ([]any, error) {
			values, ok, err := pr.NextRow(cols)
			if err != nil {
				readErr = err
				return nil, err
			}
			if !ok {
				return nil, nil
			}
			converted := make([]any, len(values))
			for i, v := range values {
				converted[i], err = pgGoValue(v, cols[i].Type)
				if err != nil {
					readErr = err
					return nil, err
				}
			}
			rowCount++
			return converted, nil
		})

		err = withTriggersOff(ctx, conn, cfg, schemaName, tableName, func() error {
			_, err := conn.CopyFrom(ctx, pgx.Identifier{schemaName, tableName}, colNames, src)
			return err
		})
		if err != nil {
			if exitcode.Of(err) == exitcode.Refused && readErr == nil {
				return err
			}
			if readErr != nil {
				return fmt.Errorf("postgres: load %s: %w", name, readErr)
			}
			return fmt.Errorf("postgres: load %s: %w", name, err)
		}
		fmt.Fprintf(os.Stderr, "  %s: %d row(s)\n", name, rowCount)
		cfg.Report.AddRows(cfg.Database, name, int64(rowCount), true)
	}
}

// pgGoValue converts a portable-decoded canonical value (see
// internal/portable's doc) into the concrete Go type pgx's CopyFrom
// expects for the given neutral type.
func pgGoValue(v any, t schema.Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t.Kind {
	case schema.KindInt:
		return v.(int64), nil // pgx accepts int64 for any integer-family column via implicit assignment casting
	case schema.KindUint:
		n := v.(uint64)
		if t.Width > 32 {
			// A full 64-bit unsigned value (e.g. a UInt64 hash column)
			// can exceed math.MaxInt64, which int64 can't represent --
			// RenderPG maps this width to numeric(20,0), so hand it a
			// decimal text literal instead (same path as KindDecimal
			// below; pgx's binary COPY encodes a numeric destination
			// from a text string fine).
			return strconv.FormatUint(n, 10), nil
		}
		return int64(n), nil // fits any narrower integer-family column via implicit assignment casting
	case schema.KindFloat:
		return v.(float64), nil
	case schema.KindDecimal:
		s := v.(string)
		return s, nil // pgx/Postgres parse a text numeric literal via CopyFrom's binary encoder fine
	case schema.KindArray:
		return pgArray(v, t)
	default:
		// String/Bytes/UUID/INet/JSON/Bool/Date/DateTime all already
		// decode to the exact Go type pgx expects (string, bool, time.Time).
		return v, nil
	}
}

func pgArray(v any, t schema.Type) (any, error) {
	elems := v.([]any)
	elemType := schema.Type{Kind: schema.KindString}
	if t.Elem != nil {
		elemType = *t.Elem
	}
	out := make([]string, len(elems))
	for i, e := range elems {
		cv, err := pgGoValue(e, elemType)
		if err != nil {
			return nil, err
		}
		out[i] = fmt.Sprint(cv)
	}
	return out, nil
}
