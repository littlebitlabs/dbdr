// Native-format support for Postgres: --format=native writes each table's
// data using Postgres's own binary COPY wire format instead of INSERT
// statements, the same value proposition as ClickHouse's Native format --
// no per-row text formatting/parsing, close to a raw server-side encode.
//
// Unlike ClickHouse, one connection can drive both metadata and data here
// (no separate HTTP port needed): pgx's PgConn.CopyTo/CopyFrom stream raw
// COPY bytes directly over the same protocol connection used for
// introspection.
//
// Chunking a large table works differently than both ClickHouse's
// quantiles()-pass and the SQL path's cursor pagination: Postgres tables
// have no equivalent of a MergeTree sorting key, so a table's primary key
// (or first usable unique index) is used as the split column instead, and
// range boundaries are read from pg_stats.histogram_bounds -- maintained
// by ANALYZE, so this is a metadata read, not a table scan, cheaper even
// than ClickHouse's single quantiles() pass. If the histogram is empty
// (e.g. the table was never analyzed, or is too small to get one), this
// falls back to percentile_disc(), a single aggregate pass, same shape as
// ClickHouse's own fallback for unsupported quantile types.
//
// One real wrinkle Postgres's binary format has that ClickHouse's Native
// format doesn't: each COPY TO STDOUT response is a complete, self
// contained stream with its own 19-byte header and 2-byte EOF trailer.
// Naively concatenating two ranges' raw output (the way ClickHouse's
// Native blocks can just be appended) produces a stream with a spurious
// mid-file EOF marker that Postgres's COPY FROM rejects outright
// ("received copy data after EOF marker") -- verified live against a real
// server before relying on it. So each range's header/trailer is stripped
// before appending it to the entry, and the entry gets exactly one
// header (written once, up front) and one trailer (written once, at the
// very end, after every range).
package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/jsonentry"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// maxNativeRanges bounds how many chunks a single table is split into,
// regardless of size -- same rationale as ClickHouse's identical constant.
const maxNativeRanges = 256

const defaultFetchBatchSize = 100_000

// pgCopyHeader is the fixed 19-byte preamble every Postgres binary COPY
// stream starts with: an 11-byte signature, a 4-byte flags field (always
// zero -- OIDs-in-data was the only defined flag bit, and OID system
// columns no longer exist), and a 4-byte header extension length (always
// zero -- nothing has ever used this). Verified against a real server
// (see the package doc) rather than assumed from the docs alone.
var pgCopyHeader = []byte("PGCOPY\n\xff\r\n\x00\x00\x00\x00\x00\x00\x00\x00\x00")

// pgCopyTrailer is the 2-byte end-of-data marker (-1 as an int16).
var pgCopyTrailer = []byte{0xff, 0xff}

// DumpNative writes each dumpable table's data into a single zip archive
// at zipPath, as one <database>/<schema>.<table>.native entry per table.
// Views have no storage; materialized views are excluded here too (see
// entity.hasData) since COPY is rejected against them -- Finalize
// repopulates them after restore instead.
func (d *Dumper) DumpNative(ctx context.Context, zipPath string, cfg *config.Config) (written []string, err error) {
	conn, err := d.snapshot(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}

	entities, err := introspect(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("postgres: introspect database %q: %w", cfg.Database, err)
	}
	if entities, err = applyTableFilter(entities, cfg, false); err != nil {
		return nil, err
	}
	members := entities
	entities = withoutMembers(entities, true)
	largeDone := cfg.Resume.LargeObjectsFinished(cfg.Database)
	var large *largeReader
	if !largeDone {
		if large, err = planLarge(ctx, conn, cfg); err != nil {
			return nil, err
		}
	}
	if len(entities) == 0 && large == nil && !largeDone && !cfg.Base.Has(cfg.Database) {
		return nil, nil
	}

	ordered, _ := topoSort(entities)
	if err := checkRowSecurity(ctx, conn, cfg.Database, ordered); err != nil {
		return nil, err
	}

	if err := reportMemberRows(ctx, conn, cfg, members); err != nil {
		return nil, err
	}

	if err := cfg.Resume.CheckTables(cfg.Database, shapes(ordered)); err != nil {
		return nil, err
	}
	if err := cfg.Resume.CheckNoneNew(cfg.Database, slices.Sorted(maps.Keys(shapes(ordered)))); err != nil {
		return nil, err
	}

	version, escaped := nativeVersion(cfg.Database, ordered, large != nil || largeDone)
	if escaped {
		if err := cfg.Base.TakesEscapedNames(cfg.Database); err != nil {
			return nil, err
		}
	}
	cfg.Report.NeedsVersion(version)
	escapedNames(cfg, ordered)
	prefix := tablekey.Prefix(cfg.Database)
	archive, err := compress.CreateArchive(zipPath, cfg, version)
	if err != nil {
		return nil, err
	}
	zipPath = archive.Path()
	defer func() {
		if err != nil {
			_ = archive.Abort()
			written = nil
		}
	}()

	// Each range is written to this file before it goes into the archive,
	// so a failed attempt leaves nothing in a zip entry and dbdr's memory
	// does not grow with the range (bug 0014). It is removed on every
	// path out of this function.
	spool, err := compress.OpenSpool(zipPath, cfg.EncryptTo)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := spool.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("remove spool file: %w", cerr)
		}
	}()

	var layer []increment.Table
	columns := config.NativeColumnsFile{Version: 1, Tables: map[string][]config.Column{}}
	for _, e := range ordered {
		if !e.hasData() {
			continue
		}
		if e.Registered {
			columns.MarkExtensionRows(e.key(), e.Condition)
			cfg.MarkExtensionRows(cfg.Database, e.key(), e.Condition)
			cfg.Report.SetExtensionRows(cfg.Database, e.key(), e.Condition)
		}

		entryName := prefix + e.key() + ".native"
		if t := cfg.Resume.Finished(cfg.Database, e.key()); t != nil {
			written = append(written, entryName)
			columns.Tables[e.key()] = t.Columns
			if t.Layer != nil {
				layer = append(layer, *t.Layer)
			}
			continue
		}
		if archive.Whole() {
			return written, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s was created after the data of its database had been written; delete the --resume file to start from the beginning", e.qualifiedName()))
		}
		cfg.Report.SetShape(cfg.Database, e.key(), shape(e))
		held, err := d.layerOf(ctx, cfg, e)
		if err != nil {
			return written, err
		}
		if held.Unchanged() {
			if err := archive.TableDone(ctx, cfg.Database, e.key(), resume.Finished{Shape: shape(e), Columns: dumpColumns(e), Layer: &held}); err != nil {
				return written, err
			}
			layer = append(layer, held)
			continue
		}
		entryWriter, err := archive.Entry(entryName)
		if err != nil {
			return written, err
		}
		if err := dumpEntityNative(ctx, conn, spool, e, cfg, entryWriter); err != nil {
			return written, fmt.Errorf("%s: %w", e.qualifiedName(), explainRowSecurity(err))
		}
		if err := archive.EndEntry(); err != nil {
			return written, err
		}
		cols := dumpColumns(e)
		if err := archive.TableDone(ctx, cfg.Database, e.key(), resume.Finished{Shape: shape(e), Columns: cols, Layer: &held}); err != nil {
			return written, err
		}
		written = append(written, entryName)
		columns.Tables[e.key()] = cols
		layer = append(layer, held)
	}
	// Last, so that no row that was read refers to an object created since.
	if large != nil {
		if archive.Whole() {
			return written, exitcode.Wrap(exitcode.Refused, errors.New("the first large objects of the database were created after its data had been written; delete the --resume file to start from the beginning"))
		}
		if err := large.dump(ctx, cfg, archive); err != nil {
			return written, err
		}
	}
	if err := archive.Layer(cfg, cfg.Database, layer); err != nil {
		return written, err
	}

	// Each table's column list, so that a load names the columns it
	// fills and does not go by their position at the destination
	// (issue #24). An entry of its own: a dbdr from before it looks
	// only at the .native entries.
	if len(columns.Tables) > 0 && !archive.Whole() {
		cw, err := archive.Entry(prefix + config.NativeColumnsEntry)
		if err == nil {
			err = jsonentry.Encode(cw, config.NativeColumnsEntry, columns, "Dump the tables in groups, with --include-table")
		}
		if err == nil {
			err = archive.EndEntry()
		}
		if err != nil {
			return written, fmt.Errorf("write the column lists to %q: %w", zipPath, err)
		}
	}
	return written, archive.Close()
}

// nativeVersion is the format version of a native archive of these tables, and
// of large objects if there are any. escaped says that a name in it is not as
// it is in the database.
func nativeVersion(database string, entities []*entity, large bool) (version int, escaped bool) {
	version = formatver.Current
	escaped = tablekey.EscapedDatabase(database) || slices.ContainsFunc(entities, func(e *entity) bool { return e.hasData() && tablekey.EscapedSchema(e.Schema) })
	if escaped {
		version = formatver.EscapedNames
	}
	if large {
		version = formatver.LargeObjects
	}
	return version, escaped
}

// escapedNames has the manifest say that a table's name in it is a key
// and not "schema.table", if one is not the other.
func escapedNames(cfg *config.Config, entities []*entity) {
	if slices.ContainsFunc(entities, func(e *entity) bool { return e.hasData() && tablekey.EscapedSchema(e.Schema) }) {
		cfg.Report.SetEscapedNames()
	}
}

// layerOf decides whether an increment must hold e. The table is counted
// and summed in the dump's snapshot, which the manifest needs in any
// case.
func (d *Dumper) layerOf(ctx context.Context, cfg *config.Config, e *entity) (increment.Table, error) {
	t := increment.Table{Name: e.key(), Whole: true}
	if !cfg.Base.Has(cfg.Database) {
		return t, nil
	}
	rows, sum, err := d.ProfileTable(ctx, cfg, cfg.Database, e.key(), true)
	if err != nil {
		return t, fmt.Errorf("%s: %w", e.qualifiedName(), err)
	}
	if err := cfg.Report.SetProfile(cfg.Database, e.key(), rows, sum); err != nil {
		return t, err
	}
	base, now := cfg.Base.Table(cfg.Database, e.key()), cfg.Report.Table(cfg.Database, e.key())
	if base != nil && base.Fingerprint != "" && base.Fingerprint == now.Fingerprint {
		t.Whole = false
		cfg.Report.AddRows(cfg.Database, e.key(), rows, true)
		cfg.Report.SetHeld(cfg.Database, e.key(), report.HeldNone)
		fmt.Fprintf(safe.Stderr, "\n  %s: unchanged", e.qualifiedName())
	}
	return t, nil
}

// shape identifies a table's columns, and which of its rows are dumped, for
// a dump that is resumed.
func shape(e *entity) string {
	data, _ := json.Marshal(e.Columns)
	if e.Registered {
		data = append(data, "\x00"+e.Condition...)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func shapes(entities []*entity) map[string]string {
	m := make(map[string]string, len(entities))
	for _, e := range entities {
		if e.hasData() {
			m[e.key()] = shape(e)
		}
	}
	return m
}

func dumpEntityNative(ctx context.Context, conn *pgx.Conn, spool *compress.Spool, e *entity, cfg *config.Config, dst io.Writer) error {
	cw := &report.Counter{W: dst}
	dst = cw
	cfg.Report.Begin(cfg.Database, e.key())
	defer func() { cfg.Report.End(cfg.Database, e.key(), cw.N) }()

	if _, err := dst.Write(pgCopyHeader); err != nil {
		return err
	}

	if len(e.PrimaryKey) == 0 {
		if err := fetchRangeNative(ctx, conn, spool, cfg, e, "", dst); err != nil {
			return err
		}
		_, err := dst.Write(pgCopyTrailer)
		return err
	}
	splitColRaw := e.PrimaryKey[0] // multi-column keys: splitting on the leading column still partitions every row into exactly one range
	splitCol := quoteIdent(splitColRaw)

	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}

	var rowCount int64
	countQuery := fmt.Sprintf("SELECT count(*) FROM %s", e.dataSource())
	if err := conn.QueryRow(ctx, countQuery).Scan(&rowCount); err != nil {
		return fmt.Errorf("count rows: %w", err)
	}

	numRanges := int(rowCount / int64(chunkSize))
	if numRanges < 1 {
		numRanges = 1
	}
	if numRanges > maxNativeRanges {
		numRanges = maxNativeRanges
	}
	if numRanges == 1 {
		if err := fetchRangeNative(ctx, conn, spool, cfg, e, "", dst); err != nil {
			return err
		}
		_, err := dst.Write(pgCopyTrailer)
		return err
	}

	fmt.Fprintf(safe.Stderr, "\n  %s: computing %d range boundaries on %s...", e.qualifiedName(), numRanges-1, splitCol)
	start := time.Now()
	boundaries, err := computeRangeBoundaries(ctx, conn, e, splitColRaw, splitCol, numRanges)
	if err != nil {
		fmt.Fprintln(safe.Stderr)
		return fmt.Errorf("compute range boundaries: %w", err)
	}
	fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))

	predicates := buildRangePredicates(splitCol, boundaries)
	for i, predicate := range predicates {
		fmt.Fprintf(safe.Stderr, "  %s: range %d/%d...", e.qualifiedName(), i+1, len(predicates))
		rangeStart := time.Now()
		if err := fetchRangeNative(ctx, conn, spool, cfg, e, predicate, dst); err != nil {
			fmt.Fprintln(safe.Stderr)
			return err
		}
		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(rangeStart).Round(time.Millisecond))
	}

	_, err = dst.Write(pgCopyTrailer)
	return err
}

// computeRangeBoundaries splits the table into numRanges ranges using
// splitCol's values. It first tries pg_stats.histogram_bounds (already
// maintained by ANALYZE -- a metadata read, not a table scan); if that's
// empty (never analyzed, or too small/uniform a table to get one), it
// falls back to a single percentile_disc() aggregate pass, which is still
// just one query regardless of how many boundaries are requested.
func computeRangeBoundaries(ctx context.Context, conn *pgx.Conn, e *entity, splitColRaw, splitCol string, numRanges int) ([]string, error) {
	levels := make([]string, numRanges-1)
	for i := 1; i < numRanges; i++ {
		levels[i-1] = strconv.FormatFloat(float64(i)/float64(numRanges), 'f', -1, 64)
	}
	levelsList := strings.Join(levels, ",")

	var histText *string
	err := conn.QueryRow(ctx,
		// pg_stats can hold two rows for a column: the table's own rows
		// (inherited = false) and the table's with its children's
		// (inherited = true). The one wanted is the one that describes
		// the rows dataSource() reads.
		`SELECT histogram_bounds::text FROM pg_stats WHERE schemaname = $1 AND tablename = $2 AND attname = $3 AND inherited = $4`,
		e.Schema, e.Name, splitColRaw, e.isPartitioned(),
	).Scan(&histText)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) { // no row: never analyzed, use the fallback below
		return nil, fmt.Errorf("query pg_stats: %w", err)
	}
	if histText != nil {
		bounds := parsePGArrayLiteral(*histText)
		if usable := pickEvenBoundaries(bounds, numRanges); len(usable) > 0 {
			return usable, nil
		}
	}

	// Fallback: histogram_bounds was empty/unusable -- compute exact
	// percentiles directly, one aggregate pass over the table.
	var raw string
	query := fmt.Sprintf("SELECT (percentile_disc(ARRAY[%s]) WITHIN GROUP (ORDER BY %s))::text FROM %s",
		levelsList, splitCol, e.dataSource())
	if err := conn.QueryRow(ctx, query).Scan(&raw); err != nil {
		return nil, fmt.Errorf("percentile_disc: %w", err)
	}
	return dedupeBoundaries(parsePGArrayLiteral(raw)), nil
}

// pickEvenBoundaries picks numRanges-1 boundaries, evenly spaced, out of
// a histogram's bounds (which may have a different bucket count than
// requested -- default_statistics_target controls that independently of
// --fetch-batch-size). Returns nil if bounds has too few distinct usable
// values to be worth chunking on.
func pickEvenBoundaries(bounds []string, numRanges int) []string {
	if len(bounds) < 2 {
		return nil
	}
	want := numRanges - 1
	if want >= len(bounds) {
		return dedupeBoundaries(bounds)
	}
	picked := make([]string, 0, want)
	for i := 1; i <= want; i++ {
		idx := i * (len(bounds) - 1) / (want + 1)
		picked = append(picked, bounds[idx])
	}
	return dedupeBoundaries(picked)
}

func dedupeBoundaries(bounds []string) []string {
	var out []string
	for _, b := range bounds {
		if len(out) > 0 && out[len(out)-1] == b {
			continue
		}
		out = append(out, b)
	}
	return out
}

// buildRangePredicates mirrors ClickHouse's function of the same name:
// turns boundary values into non-overlapping WHERE predicates. Every
// boundary is embedded as a quoted string literal -- Postgres implicitly
// casts a string literal to whatever the comparison needs (numeric, date,
// uuid, ...), verified live, so there's no need to know splitCol's
// concrete type here.
//
// One more predicate follows the ranges: the rows whose key is NULL,
// which no comparison matches. A primary key cannot be NULL, but the
// split column may come from a unique constraint, which can; without
// this fetch those rows were silently left out (bug 0012). NaN needs no
// such care here: Postgres sorts it above every other value, so it is in
// the last range.
func buildRangePredicates(splitCol string, boundaries []string) []string {
	if len(boundaries) == 0 {
		return []string{""}
	}
	lits := make([]string, len(boundaries))
	for i, b := range boundaries {
		lits[i] = quoteLiteral(b)
	}

	predicates := make([]string, 0, len(lits)+2)
	predicates = append(predicates, fmt.Sprintf("%s <= %s", splitCol, lits[0]))
	for i := 1; i < len(lits); i++ {
		predicates = append(predicates, fmt.Sprintf("%s > %s AND %s <= %s", splitCol, lits[i-1], splitCol, lits[i]))
	}
	predicates = append(predicates, fmt.Sprintf("%s > %s", splitCol, lits[len(lits)-1]))
	predicates = append(predicates, splitCol+" IS NULL")
	return predicates
}

// selectList is what a native dump reads from e: every column, or, if e
// has generated columns, every other column by name in column order. A
// generated column's value is computed by the destination, and COPY
// refuses a value for it (bug 0017). For a table without one the query
// is the same as it always was.
func selectList(e *entity) string {
	var names []string
	generated := false
	for _, c := range e.Columns {
		if c.Generated != "" {
			generated = true
			continue
		}
		names = append(names, quoteIdent(c.Name))
	}
	if !generated {
		return "*"
	}
	return strings.Join(names, ", ")
}

// destColumn is one column of the table a load goes into.
type destColumn struct {
	Name      string
	Generated bool
}

// destColumns reads target's columns, in column order.
func destColumns(ctx context.Context, conn *pgx.Conn, schema, name string) ([]destColumn, error) {
	rows, err := conn.Query(ctx, `
		SELECT a.attname, COALESCE(to_jsonb(a)->>'attgenerated', '') <> ''
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
		  AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, schema, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []destColumn
	for rows.Next() {
		var c destColumn
		if err := rows.Scan(&c.Name, &c.Generated); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// copyFromQuery is the statement that loads an archive's rows into
// target. If the table has generated columns, the others are named, in
// column order, which is what the dump read (see selectList); otherwise
// the statement is the same as it always was.
func copyFromQuery(target string, cols []destColumn) string {
	var names []string
	generated := false
	for _, c := range cols {
		if c.Generated {
			generated = true
			continue
		}
		names = append(names, quoteIdent(c.Name))
	}
	if !generated {
		return fmt.Sprintf("COPY %s FROM STDIN (FORMAT binary)", target)
	}
	return fmt.Sprintf("COPY %s (%s) FROM STDIN (FORMAT binary)", target, strings.Join(names, ", "))
}

// errSnapshotLost marks a failed fetch that must not be tried again.
var errSnapshotLost = exitcode.Wrap(exitcode.ConnectionLost, errors.New("the snapshot this dump reads from is gone, so the fetch is not retried (a retry would read another moment); run the dump again"))

// copyOuter runs a COPY ... TO STDOUT and writes its output to w. It is
// what fetchRangeNative needs from a connection, so tests can supply one.
type copyOuter func(ctx context.Context, w io.Writer, copyQuery string) error

// fetchRangeNative fetches one range's data in binary COPY format and
// appends its row data (header/trailer stripped -- see the package doc)
// to dst. The response goes to the spool file first and is copied to dst
// only when it is complete, so a failed attempt never leaves partial
// bytes in the output -- a retry re-issues the exact same (static) query.
func fetchRangeNative(ctx context.Context, conn *pgx.Conn, spool *compress.Spool, cfg *config.Config, e *entity, predicate string, dst io.Writer) error {
	query := fmt.Sprintf("SELECT %s FROM %s", selectList(e), e.dataSource())
	if predicate != "" {
		query += " WHERE " + predicate
	}
	copyQuery := fmt.Sprintf("COPY (%s) TO STDOUT (FORMAT binary)", query)

	// The server says how many rows each COPY sent ("COPY 1234"). Added
	// up, that is the number of rows this table has in the archive,
	// from the statements that put them there.
	var rows int64
	copyOut := func(ctx context.Context, w io.Writer, q string) error {
		tag, err := conn.PgConn().CopyTo(ctx, w, q)
		if err == nil {
			rows = tag.RowsAffected()
		}
		// The dump reads from one snapshot, which is a transaction on
		// this connection (see Dumper.snapshot). Once the connection is
		// gone or the transaction has failed there is nothing to retry
		// on: a new connection would read another moment.
		if err != nil && (conn.IsClosed() || conn.PgConn().TxStatus() == 'E') {
			return fmt.Errorf("%w: %w", errSnapshotLost, err)
		}
		return err
	}
	if err := spoolRange(ctx, copyOut, spool, cfg.FetchRetries, copyQuery, dst, time.Sleep); err != nil {
		return err
	}
	cfg.Report.AddRows(cfg.Database, e.key(), rows, true)
	return nil
}

// spoolRange runs copyQuery into spool, retrying on failure, then copies
// the rows (without the stream's own header and trailer) to dst.
func spoolRange(ctx context.Context, copyOut copyOuter, spool *compress.Spool, retries int, copyQuery string, dst io.Writer, sleep func(time.Duration)) error {
	maxAttempts := retries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	spool.PassTo(dst, int64(len(pgCopyHeader)))
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := spool.Reset(); err != nil {
			return err
		}
		err := copyOut(ctx, spool, copyQuery)
		if err == nil {
			size, serr := spool.Size()
			if serr != nil {
				return serr
			}
			if size < int64(len(pgCopyHeader)+len(pgCopyTrailer)) {
				return fmt.Errorf("unexpectedly short COPY response (%d bytes)", size)
			}
			if err := spool.CopyTo(dst, int64(len(pgCopyHeader)), int64(len(pgCopyTrailer))); err != nil {
				return err
			}
			// Give the disk back before the next range is fetched.
			return spool.Reset()
		}
		lastErr = err
		if errors.Is(err, errSnapshotLost) {
			_ = spool.Reset()
			return fmt.Errorf("fetch range: %w", err)
		}
		if spool.Passed() {
			_ = spool.Reset()
			return fmt.Errorf("fetch range (it is larger than the spool file may be, so it is not retried; give TMPDIR more space): %w", err)
		}
		if attempt == maxAttempts {
			_ = spool.Reset()
			return fmt.Errorf("fetch range (attempt %d/%d): %w", attempt, maxAttempts, err)
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		fmt.Fprintf(safe.Stderr, "\n  fetch attempt %d/%d failed (%v), retrying in %s...", attempt, maxAttempts, err, backoff)
		sleep(backoff)
	}
	return lastErr
}

// tableOf finds the table with this key. A name in an archive from before
// names were escaped does not say where the schema's ends: with a dot in
// what follows the first one the server is asked, and two tables that read
// the same are refused, since rows could go into the wrong one.
func tableOf(ctx context.Context, conn *pgx.Conn, cfg *config.Config, key string) (schema, name string, err error) {
	schema, name = tablekey.SplitPostgres(key)
	if !cfg.PlainNames || !strings.Contains(name, ".") {
		return schema, name, nil
	}
	plain := schema + "." + name
	rows, err := conn.Query(ctx, `SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname || '.' || c.relname = $1 AND c.relkind IN ('r', 'p', 'f', 'v', 'm')`, plain)
	if err != nil {
		return "", "", fmt.Errorf("look up %s: %w", plain, err)
	}
	defer rows.Close()
	found := 0
	for ; rows.Next(); found++ {
		if err := rows.Scan(&schema, &name); err != nil {
			return "", "", fmt.Errorf("look up %s: %w", plain, err)
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", fmt.Errorf("look up %s: %w", plain, err)
	}
	if found > 1 {
		return "", "", exitcode.Wrap(exitcode.Refused, fmt.Errorf("the database has %d tables that read %q, which differ in where the schema's name ends, and the dump does not say which one it means: dbdr cannot tell them apart. Take a new dump, or leave the table out with --exclude-table", found, plain))
	}
	return schema, name, nil
}

// HasRows reports whether database's table holds at least one row.
func (d *Dumper) HasRows(ctx context.Context, cfg *config.Config, database, table string) (bool, error) {
	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return false, err
	}
	schema, name, err := tableOf(ctx, conn, cfg, table)
	if err != nil {
		return false, err
	}
	condition, marked, err := markedRows(ctx, conn, cfg, database, table, schema, name)
	if err != nil {
		return false, err
	}
	if marked {
		has, err := hasRows(ctx, conn, rowsWhere(schema, name, condition))
		return has, d.notReadable(quoteIdent(schema)+"."+quoteIdent(name), err)
	}
	// ONLY, as in EmptyTable: rows of a table that inherits from this one are
	// a load of their own. A partitioned table has none of its own.
	var only string
	if err := conn.QueryRow(ctx, `SELECT CASE WHEN c.relkind = 'r' THEN 'ONLY ' ELSE '' END FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&only); err != nil {
		return false, fmt.Errorf("look up %s.%s: %w", schema, name, err)
	}
	has, err := hasRows(ctx, conn, only+quoteIdent(schema)+"."+quoteIdent(name))
	return has, d.notReadable(quoteIdent(schema)+"."+quoteIdent(name), err)
}

func hasRows(ctx context.Context, conn *pgx.Conn, target string) (bool, error) {
	var exists bool
	err := conn.QueryRow(ctx, fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s)", target)).Scan(&exists)
	return exists, err
}

// retryableLoadError reports whether a failed COPY may be sent again: the
// connection is gone, and the failure was not one the server reported.
// An error the server reported (bad data, a constraint, a missing table)
// would be reported again.
func retryableLoadError(err error, connClosed bool) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return false
	}
	return connClosed
}

// RestoreNative loads a binary-COPY-format data stream into
// schema.table via COPY FROM STDIN, for `dbdr restore`. open is called
// fresh for each attempt, so no seekable stream is required.
//
// A COPY that fails is rolled back by the server, with one exception: if
// the connection is lost after the server has committed but before dbdr
// has its reply, the rows are there and dbdr cannot know. So a COPY is
// repeated only after a lost connection, only if the table was empty
// before the load, and only after the table has been emptied again
// (bug 0010). The session of the failed attempt is ended before that, or what
// it did would not be final (bug 0034). Every other failure ends the load.
func (d *Dumper) RestoreNative(ctx context.Context, cfg *config.Config, database, table string, open func() (io.ReadCloser, error)) error {
	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return err
	}

	schema, name, err := tableOf(ctx, conn, cfg, table)
	if err != nil {
		return err
	}
	target := quoteIdent(schema) + "." + quoteIdent(name)
	cols, err := destColumns(ctx, conn, schema, name)
	if err != nil {
		return fmt.Errorf("load %s: read the table's columns: %w", target, err)
	}
	query, extra, err := copyFromQueryFor(target, cols, cfg.DumpColumns[tablekey.In(database, table)])
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		fmt.Fprintf(safe.Stderr, " (the dump has no value for %s: left to the column default)", strings.Join(extra, ", "))
	}

	hadRows, err := d.HasRows(ctx, cfg, database, table)
	if nr := (*dumper.NotReadable)(nil); errors.As(err, &nr) {
		hadRows, err = true, nil // --append: it may, so the load is not repeated
	}
	if err != nil {
		return fmt.Errorf("load %s: check for existing rows: %w", target, err)
	}

	maxAttempts := cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 1; ; attempt++ {
		err := withTriggersOff(ctx, conn, cfg, schema, name, func() error {
			return copyFromOpen(ctx, conn, query, open)
		})
		if err == nil {
			return nil
		}
		if exitcode.Of(err) == exitcode.Refused {
			return err
		}
		fail := func(why string) error {
			return fmt.Errorf("load %s (attempt %d/%d): %w; %s", target, attempt, maxAttempts, err, why)
		}
		if !retryableLoadError(err, conn.IsClosed()) {
			return fmt.Errorf("load %s (attempt %d/%d): %w", target, attempt, maxAttempts, err)
		}

		const unknown = "the connection was lost, so the table may or may not hold this load"
		switch {
		case attempt == maxAttempts:
			return fail(unknown)
		case hadRows:
			return fail("not retried, because the table held rows before the load and the failed attempt cannot be undone; " + unknown)
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		time.Sleep(backoff)

		lost := nameOf(conn)
		newConn, cerr := d.ensureDB(ctx, database)
		if cerr != nil {
			return fail(fmt.Sprintf("not retried, because reconnecting failed (%v); %s", cerr, unknown))
		}
		conn = newConn
		terr := endSessions(ctx, conn, lost)
		if terr == nil {
			terr = d.EmptyTable(ctx, cfg, database, table)
		}
		if terr != nil {
			return fail(fmt.Sprintf("not retried, because the table could not be emptied first (%v); %s", terr, unknown))
		}
		fmt.Fprintf(safe.Stderr, "\n  retrying %s (attempt %d/%d) after: %v; table emptied...", target, attempt+1, maxAttempts, err)
	}
}

func copyFromOpen(ctx context.Context, conn *pgx.Conn, query string, open func() (io.ReadCloser, error)) error {
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	_, err = conn.PgConn().CopyFrom(ctx, r, query)
	return err
}
