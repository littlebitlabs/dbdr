package clickhouse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/jsonentry"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// maxNativeRanges bounds how many chunks a single table is split into,
// regardless of how large it is relative to --fetch-batch-size. Without
// this, a huge table with the default batch size could ask for thousands
// of quantile levels and thousands of sequential HTTP round trips; capping
// it just means each range is bigger, not that chunking stops working.
const maxNativeRanges = 256

// DumpNative writes each dumpable entity's data into a single zip archive
// at zipPath, as one <database>/<table>.native entry per table
// (cfg.Compression selects zip.Deflate vs zip.Store for those entries --
// either way the result is one file, not a loose directory tree, so it's
// one thing to scp/rsync/move around instead of many).
//
// Native format is the columnar block format ClickHouse's own wire
// protocol already uses, so extracting it is close to a pure byte copy:
// no per-row scanning, reflection, or text formatting on our end. That
// speed comes at a cost -- because we never decode the bytes, we can't
// read "the last row's key" out of them the way the SQL data path does
// for its cursor-based pagination. So large tables are split differently
// here: into a fixed set of non-overlapping ranges on the table's leading
// sorting-key column, computed once up front via a single quantiles()
// aggregate pass (not dependent on any previous chunk's result), each
// fetched as its own query and appended to the entry. Since the ranges
// don't depend on each other, a failed range is trivially safe to retry
// (same bounds, same query) and could in principle be fetched concurrently
// (not done yet).
func (d *Dumper) DumpNative(ctx context.Context, zipPath string, cfg *config.Config) (written []string, err error) {
	if d.conn == nil {
		return nil, fmt.Errorf("clickhouse: not connected")
	}

	entities, err := d.entities(ctx, cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: introspect database %q: %w", cfg.Database, err)
	}
	if entities, err = applyTableFilter(entities, cfg, false); err != nil {
		return nil, err
	}
	if len(entities) == 0 && !cfg.Base.Has(cfg.Database) {
		return nil, d.sayLeftOut(ctx, safe.Stderr, nil, cfg)
	}

	ordered, _ := topoSort(entities)
	mvTargets := mvTargetSet(ordered)
	warnRebuiltByViews(safe.Stderr, ordered, cfg.DumpMVData)
	leaveElsewhere(safe.Stderr, ordered, cfg)
	if err := d.sayLeftOut(ctx, safe.Stderr, ordered, cfg); err != nil {
		return nil, err
	}

	if err := cfg.Resume.CheckTables(cfg.Database, shapes(ordered)); err != nil {
		return nil, err
	}

	version := nativeVersion(ordered, cfg.DumpMVData)
	if tablekey.EscapedDatabase(cfg.Database) {
		if err := cfg.Base.TakesEscapedNames(cfg.Database); err != nil {
			return nil, err
		}
		version = formatver.EscapedNames
	}
	cfg.Report.NeedsVersion(version)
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

	client, err := newHTTPClient(cfg)
	if err != nil {
		return nil, err
	}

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
	fetcher := &nativeFetcher{client: client, cfg: cfg, spool: spool}

	var layer []increment.Table
	columns := config.NativeColumnsFile{Version: 1, Tables: map[string][]config.Column{}}
	for _, e := range ordered {
		if !shouldDumpData(e, cfg.DumpMVData, mvTargets) {
			continue
		}

		entryName := tablekey.In(e.Database, e.Name) + ".native"
		if t := cfg.Resume.Finished(e.Database, e.Name); t != nil {
			written = append(written, entryName)
			if len(t.Columns) > 0 {
				columns.Tables[e.Name] = t.Columns
			}
			if t.Layer != nil {
				layer = append(layer, *t.Layer)
			}
			continue
		}
		if archive.Whole() {
			return written, errNewTable(e)
		}
		st, err := d.tableState(ctx, e)
		if err != nil {
			return written, err
		}
		held, filter := layerOf(cfg, e, st)
		sayLayer(e, held, len(st.partitions))
		rowCount, err := countRows(ctx, d, e, "")
		if err != nil {
			return written, fmt.Errorf("%s.%s: %w", e.Database, e.Name, err)
		}
		// The Native stream is copied without being decoded, so its rows
		// are not counted as they pass. The count for the manifest is this
		// one, taken before the table is read: exact on a quiet table, a few
		// rows off on one that is being written to.
		cfg.Report.AddRows(e.Database, e.Name, int64(rowCount), false)
		if held.Whole || len(held.Replaced) > 0 {
			entryWriter, err := archive.Entry(entryName)
			if err != nil {
				return written, err
			}
			if filter != "" {
				if rowCount, err = countRows(ctx, d, e, filter); err != nil {
					return written, fmt.Errorf("%s.%s: %w", e.Database, e.Name, err)
				}
			}
			if err := dumpEntityNative(ctx, d, fetcher, e, cfg, rowCount, filter, entryWriter); err != nil {
				return written, fmt.Errorf("%s.%s: %w", e.Database, e.Name, err)
			}
			if err := archive.EndEntry(); err != nil {
				return written, err
			}
			written = append(written, entryName)
			if len(e.Stored) > 0 {
				columns.Tables[e.Name] = e.Stored
			}
		}
		switch {
		case held.Unchanged():
			cfg.Report.SetHeld(e.Database, e.Name, report.HeldNone)
		case !held.Whole:
			cfg.Report.SetHeld(e.Database, e.Name, report.HeldPartitions)
		}
		if err := d.recordState(ctx, cfg, e, st); err != nil {
			return written, err
		}
		if err := archive.TableDone(ctx, e.Database, e.Name, resume.Finished{Shape: shape(e), Columns: e.Stored, Layer: &held}); err != nil {
			return written, err
		}
		layer = append(layer, held)
	}
	d.sayUseless(cfg)
	if err := archive.Layer(cfg, cfg.Database, layer); err != nil {
		return written, err
	}
	// The columns of the tables that have a MATERIALIZED one, whose values
	// the server stores only if they are named (bug 0028).
	if len(columns.Tables) > 0 && !archive.Whole() {
		cw, err := archive.Entry(tablekey.In(cfg.Database, config.NativeColumnsEntry))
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

// shape identifies a table's definition, for a dump that is resumed.
func shape(e *entity) string {
	sum := sha256.Sum256([]byte(e.CreateQuery))
	return hex.EncodeToString(sum[:])
}

func shapes(entities []*entity) map[string]string {
	m := make(map[string]string, len(entities))
	for _, e := range entities {
		m[e.Name] = shape(e)
	}
	return m
}

// errNewTable is for a table that appeared after an interrupted dump had
// closed the archive of its database.
func errNewTable(e *entity) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s.%s was created after the data of its database had been written; delete the --resume file to start from the beginning", e.Database, e.Name))
}

// countRows counts the rows of e that filter selects.
func countRows(ctx context.Context, d *Dumper, e *entity, filter string) (uint64, error) {
	var n uint64
	count := "count()"
	if filter != "" {
		// 24.8 answers count() from the index alone, and counts the rows
		// whose key is NaN too.
		count = "countIf(NOT ignore(" + filter + "))"
	}
	if err := d.conn.QueryRow(ctx, "SELECT "+count+" FROM "+quoteIdent(e.Database)+"."+quoteIdent(e.Name)+where(filter)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count rows: %w", err)
	}
	return n, nil
}

// both is the condition that two conditions hold, either of them "".
func both(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return "(" + a + ") AND (" + b + ")"
}

// where is the clause for a condition, or nothing for "".
func where(condition string) string {
	if condition == "" {
		return ""
	}
	return " WHERE " + condition
}

// dumpEntityNative writes the rows of e that filter selects ("" for all),
// about rowCount of them.
func dumpEntityNative(ctx context.Context, d *Dumper, f *nativeFetcher, e *entity, cfg *config.Config, rowCount uint64, filter string, dst io.Writer) error {
	cw := &report.Counter{W: dst}
	dst = cw
	cfg.Report.Begin(e.Database, e.Name)
	defer func() { cfg.Report.End(e.Database, e.Name, cw.N) }()

	keyExprs := splitTopLevelExpressions(e.SortingKey)
	if len(keyExprs) == 0 {
		return fetchRangeNative(ctx, f, e, filter, dst)
	}
	splitExpr := keyExprs[0] // quantile aggregates take one expression; splitting on the leading key column is enough to partition every row into exactly one range

	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}

	numRanges := int(rowCount / uint64(chunkSize))
	if numRanges < 1 {
		numRanges = 1
	}
	if numRanges > maxNativeRanges {
		numRanges = maxNativeRanges
	}
	if numRanges == 1 {
		return fetchRangeNative(ctx, f, e, filter, dst)
	}

	fmt.Fprintf(safe.Stderr, "\n  %s.%s: computing %d range boundaries on %s...", e.Database, e.Name, numRanges-1, splitExpr)
	start := time.Now()
	boundaries, err := computeRangeBoundaries(ctx, d.conn, e, splitExpr, filter, numRanges)
	if err != nil {
		if isUnsupportedQuantileType(err) {
			// quantiles() doesn't support this column's type (e.g. String
			// -- ILLEGAL_TYPE_OF_ARGUMENT). Falling back to a single
			// unchunked fetch is always correct, just not chunked; the
			// alternative (offset-sampling a huge table one row position
			// at a time) is what caused the regression this replaced.
			fmt.Fprintf(safe.Stderr, " unsupported key type, falling back to a single unchunked fetch\n")
			return fetchRangeNative(ctx, f, e, filter, dst)
		}
		fmt.Fprintln(safe.Stderr)
		return fmt.Errorf("compute range boundaries: %w", err)
	}
	fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))

	predicates := buildRangePredicates(splitExpr, boundaries)
	for i, predicate := range predicates {
		fmt.Fprintf(safe.Stderr, "  %s.%s: range %d/%d...", e.Database, e.Name, i+1, len(predicates))
		rangeStart := time.Now()
		if err := fetchRangeNative(ctx, f, e, both(filter, predicate), dst); err != nil {
			fmt.Fprintln(safe.Stderr)
			return err
		}
		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(rangeStart).Round(time.Millisecond))
	}
	return nil
}

// isUnsupportedQuantileType reports whether err looks like ClickHouse
// rejecting quantiles()'s argument type (e.g. String), as opposed to a
// transient/connection error that should propagate normally.
func isUnsupportedQuantileType(err error) bool {
	return strings.Contains(err.Error(), "ILLEGAL_TYPE_OF_ARGUMENT") ||
		strings.Contains(err.Error(), "Illegal type")
}

// computeRangeBoundaries splits the table into numRanges ranges by
// computing numRanges-1 approximate quantiles of splitExpr in a single
// aggregate query -- one pass over the table, not one query per boundary.
// (An earlier version sampled each boundary individually via `ORDER BY
// splitExpr LIMIT 1 OFFSET n`; since MergeTree's primary index accelerates
// range filtering, not row-position seeking, OFFSET still had to stream
// and discard roughly n rows each time. With hundreds or thousands of
// boundaries on a table with hundreds of millions of rows, that's
// quadratic-ish and can run for tens of minutes without producing a
// single byte of output -- exactly what quantiles() avoids by computing
// every boundary from one scan.)
func computeRangeBoundaries(ctx context.Context, conn driver.Conn, e *entity, splitExpr, filter string, numRanges int) ([]string, error) {
	levels := make([]string, numRanges-1)
	for i := 1; i < numRanges; i++ {
		levels[i-1] = strconv.FormatFloat(float64(i)/float64(numRanges), 'f', -1, 64)
	}
	query := fmt.Sprintf("SELECT arraySort(arrayDistinct(quantiles(%s)(%s))) FROM %s.%s%s",
		strings.Join(levels, ", "), splitExpr, quoteIdent(e.Database), quoteIdent(e.Name), where(filter))

	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columnTypes := rows.ColumnTypes()
	if len(columnTypes) != 1 {
		return nil, fmt.Errorf("unexpected column count %d from quantiles()", len(columnTypes))
	}

	if !rows.Next() {
		return nil, rows.Err()
	}
	dest := reflect.New(columnTypes[0].ScanType())
	if err := rows.Scan(dest.Interface()); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	arr := dest.Elem()
	if arr.Kind() != reflect.Slice && arr.Kind() != reflect.Array {
		return nil, fmt.Errorf("expected an array result from quantiles(), got %s", arr.Kind())
	}

	elemType := quantileElemType(columnTypes[0].DatabaseTypeName())
	var boundaries []string
	for i := 0; i < arr.Len(); i++ {
		literal := formatRangeBoundary(arr.Index(i).Interface(), elemType)
		if len(boundaries) > 0 && boundaries[len(boundaries)-1] == literal {
			continue // duplicate boundary (heavy skew in the key's distribution); collapses into the previous range
		}
		boundaries = append(boundaries, literal)
	}
	if len(boundaries) == 0 {
		return nil, nil
	}
	var ok uint8
	if err := conn.QueryRow(ctx, "SELECT "+ascending(boundaries)).Scan(&ok); err != nil {
		return nil, fmt.Errorf("check the order of the boundaries: %w", err)
	}
	if ok == 0 {
		return nil, nil
	}
	return boundaries, nil
}

// ascending is the condition that the server takes every boundary for
// greater than the one before, and the first for equal to itself, which
// NaN is not. If they were not, ranges would overlap, and the rows in both
// would be dumped twice (bug 0030).
func ascending(boundaries []string) string {
	conds := []string{fmt.Sprintf("%s = %s", boundaries[0], boundaries[0])}
	for i := 1; i < len(boundaries); i++ {
		conds = append(conds, fmt.Sprintf("%s < %s", boundaries[i-1], boundaries[i]))
	}
	return "ifNull(" + strings.Join(conds, " AND ") + ", 0)"
}

// quantileElemType returns the element type of a quantiles() result
// type such as "Array(Nullable(Date))", with any Nullable/LowCardinality
// wrappers removed ("Date"). A non-array type is returned unwrapped.
func quantileElemType(chType string) string {
	t := strings.TrimSpace(chType)
	if strings.HasPrefix(t, "Array(") && strings.HasSuffix(t, ")") {
		t = t[len("Array(") : len(t)-1]
	}
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = t[len("Nullable(") : len(t)-1]
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = t[len("LowCardinality(") : len(t)-1]
		default:
			return t
		}
	}
}

// formatRangeBoundary renders one quantiles() value as a SQL literal that
// compares correctly against a key column of type chType. clickhouse-go
// hands a Date back as a time.Time, and formatValue writes every
// time.Time with a time part, which ClickHouse refuses to compare against
// a Date (bug 0001) -- so dates are written as dates. A time is written
// in UTC: by the clock of the column's zone, an hour of the year is there
// twice, and a boundary in it would be another moment than was meant.
func formatRangeBoundary(v any, chType string) string {
	t, ok := v.(time.Time)
	switch {
	case !ok:
		return formatValue(v)
	case chType == "Date":
		return "toDate(" + quoteString(t.Format("2006-01-02")) + ")"
	case chType == "Date32":
		return "toDate32(" + quoteString(t.Format("2006-01-02")) + ")"
	case strings.HasPrefix(chType, "DateTime64("):
		return "toDateTime64(" + quoteString(t.UTC().Format("2006-01-02 15:04:05.000000000")) + ", 9, 'UTC')"
	default:
		return "toDateTime(" + quoteString(t.UTC().Format("2006-01-02 15:04:05")) + ", 'UTC')"
	}
}

// buildRangePredicates turns a sequence of boundary values for splitExpr
// into the WHERE predicates for the ranges between (and around) them: <=
// first, > prev AND <= next for each middle range, > last for the tail.
// A single unbounded range (empty predicate) is returned if there are no
// boundaries at all.
//
// One more predicate follows the ranges: the rows whose key compares with
// no boundary at all, because it is NULL or NaN. Those are the rows whose
// key is not equal to itself, and without this fetch they were in no
// range and silently left out of the dump (bug 0012). The ranges
// themselves are unchanged, so they still use the primary index.
func buildRangePredicates(splitExpr string, boundaries []string) []string {
	if len(boundaries) == 0 {
		return []string{""}
	}
	splitExpr = "(" + splitExpr + ")" // it may have an operator that binds less than a comparison

	predicates := make([]string, 0, len(boundaries)+2)
	predicates = append(predicates, fmt.Sprintf("%s <= %s", splitExpr, boundaries[0]))
	for i := 1; i < len(boundaries); i++ {
		predicates = append(predicates, fmt.Sprintf("%s > %s AND %s <= %s", splitExpr, boundaries[i-1], splitExpr, boundaries[i]))
	}
	predicates = append(predicates, fmt.Sprintf("%s > %s", splitExpr, boundaries[len(boundaries)-1]))
	predicates = append(predicates, incomparableKeyPredicate(splitExpr))
	return predicates
}

// incomparableKeyPredicate matches the rows whose key expression is NULL
// or NaN: the comparison of such a key with itself is NULL or false.
func incomparableKeyPredicate(keyExpr string) string {
	return fmt.Sprintf("NOT ifNull(%s = %s, 0)", keyExpr, keyExpr)
}

// nativeFetcher fetches ranges in Native format over HTTP for one dump.
type nativeFetcher struct {
	client *http.Client
	cfg    *config.Config
	spool  *compress.Spool

	// waitEnd is set once a server is found that does not mark a failure
	// inside a 200 response (see httpFetchNative); every later request
	// then asks the server to finish the query before it answers.
	waitEnd bool

	// sleep waits between attempts; nil means time.Sleep. Tests replace it.
	sleep func(time.Duration)
}

func (f *nativeFetcher) wait(d time.Duration) {
	if f.sleep != nil {
		f.sleep(d)
		return
	}
	time.Sleep(d)
}

// fetchRangeNative fetches one range's data in Native format over HTTP and
// appends it to dst. The response goes to the spool file first and is
// copied to dst only when it is complete, so a failed attempt never
// leaves partial bytes in the output -- a retry re-issues the exact same
// (static) query. Only network failures are retried: an error the server
// reported would be reported again (bug 0011).
func fetchRangeNative(ctx context.Context, f *nativeFetcher, e *entity, predicate string, dst io.Writer) error {
	query := fmt.Sprintf("SELECT %s FROM %s.%s", e.selectList(), quoteIdent(e.Database), quoteIdent(e.Name))
	if predicate != "" {
		query += " WHERE " + predicate
	}
	query += " FORMAT Native"

	maxAttempts := f.cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	f.spool.PassTo(dst, 0)
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := httpFetchNative(ctx, f, e.Database, query)
		if err == nil {
			if err := f.spool.CopyTo(dst, 0, 0); err != nil {
				return err
			}
			// Give the disk back before the next range is fetched.
			return f.spool.Reset()
		}
		lastErr = err
		if f.spool.Passed() {
			_ = f.spool.Reset()
			return fmt.Errorf("fetch range (it is larger than the spool file may be, so it is not retried; give TMPDIR more space): %w", err)
		}
		if attempt == maxAttempts || !isRetryableErr(err) {
			_ = f.spool.Reset()
			return fmt.Errorf("fetch range (attempt %d/%d): %w", attempt, maxAttempts, err)
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		fmt.Fprintf(safe.Stderr, "\n  %s.%s: fetch attempt %d/%d failed (%v), retrying in %s...", e.Database, e.Name, attempt, maxAttempts, err, backoff)
		f.wait(backoff)
	}
	return lastErr
}

// serverError is a failure the ClickHouse server itself reported, either
// as a non-200 status or as an exception inside a 200 response. It is
// never retried: the same query would fail the same way, and its text
// must reach the operator as the server wrote it (bug 0011).
type serverError struct {
	Status  int    // HTTP status of the response, 0 if it was not HTTP
	Code    int    // ClickHouse error code, 0 if not known
	Message string // the server's own text
}

func (e *serverError) Error() string {
	if e.Status == http.StatusOK {
		// The query failed after the server had already answered 200.
		return "clickhouse failed the query part-way through its response: " + e.Message
	}
	if e.Status == 0 { // over the native protocol
		return "clickhouse: " + e.Message
	}
	return fmt.Sprintf("clickhouse http %d: %s", e.Status, e.Message)
}

var exceptionCodeRE = regexp.MustCompile(`^Code: (\d+)`)

func newServerError(status int, headerCode, message string) *serverError {
	message = strings.TrimSpace(message)
	code, _ := strconv.Atoi(headerCode)
	if code == 0 {
		if m := exceptionCodeRE.FindStringSubmatch(message); m != nil {
			code, _ = strconv.Atoi(m[1])
		}
	}
	return &serverError{Status: status, Code: code, Message: message}
}

// exceptionTagHeader names the response header that carries the random
// tag ClickHouse uses to mark an exception inside a response body.
const exceptionTagHeader = "X-ClickHouse-Exception-Tag"

// exceptionTailSize is how much of the end of a response is examined for
// an exception marker. A server message is far shorter than this.
const exceptionTailSize = compress.SpoolTail

// exceptionInTail reports whether tail, the end of a 200 response whose
// headers carried tag, ends with ClickHouse's exception marker, and
// returns the server's message if so.
//
// A query that fails after the server has sent its 200 status cannot
// change that status any more. The server instead ends the body with
//
//	\r\n__exception__\r\n<tag>\r\n<message>\n<length> <tag>\r\n__exception__\r\n
//
// where <tag> is a random string sent in the response headers, so the
// data cannot contain it by accident.
func exceptionInTail(tail []byte, tag string) (string, bool) {
	suffix := []byte(" " + tag + "\r\n__exception__\r\n")
	if tag == "" || !bytes.HasSuffix(tail, suffix) {
		return "", false
	}
	rest := tail[:len(tail)-len(suffix)]
	// rest now ends with "<message>\n<length>".
	if i := bytes.LastIndexByte(rest, '\n'); i >= 0 {
		rest = rest[:i]
	}
	opening := []byte("__exception__\r\n" + tag + "\r\n")
	if i := bytes.LastIndex(rest, opening); i >= 0 {
		rest = rest[i+len(opening):]
	}
	return string(rest), true
}

// httpFetchNative runs query and writes the response body to f.spool,
// which it empties first. It returns a *serverError for a failure the
// server reported and the transport's error for a network failure.
func httpFetchNative(ctx context.Context, f *nativeFetcher, database, query string) error {
	for {
		retry, err := httpFetchNativeOnce(ctx, f, database, query)
		if !retry {
			return err
		}
	}
}

func httpFetchNativeOnce(ctx context.Context, f *nativeFetcher, database, query string) (again bool, err error) {
	if err := f.spool.Reset(); err != nil {
		return false, err
	}

	params := url.Values{"database": {database}}
	if f.waitEnd {
		params.Set("wait_end_of_query", "1")
	}
	u := queryURL(f.cfg, params)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(query))
	if err != nil {
		return false, err
	}
	if f.cfg.Username != "" {
		req.SetBasicAuth(f.cfg.Username, f.cfg.Password)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, exceptionTailSize))
		return false, newServerError(resp.StatusCode, resp.Header.Get("X-ClickHouse-Exception-Code"), string(body))
	}

	tag := resp.Header.Get(exceptionTagHeader)
	if tag == "" && !f.waitEnd {
		// This server does not mark a failure inside a 200 response, so a
		// body that stops early could not be told from a complete one.
		// Ask it to finish each query before answering instead: a
		// failure then arrives as an error status.
		f.waitEnd = true
		fmt.Fprintf(safe.Stderr, "\n  note: this server does not mark failed responses; using wait_end_of_query=1 for the rest of the dump\n")
		return true, nil
	}

	_, copyErr := io.Copy(f.spool, resp.Body)

	// Look for the server's own report before the transport's: on a direct
	// connection a failed query also ends the response early, and the
	// server's message is the useful one.
	if tag != "" {
		tail, err := f.spool.Tail(exceptionTailSize)
		if err != nil {
			return false, err
		}
		if msg, ok := exceptionInTail(tail, tag); ok {
			return false, newServerError(resp.StatusCode, "", msg)
		}
	}
	return false, copyErr
}

// newHTTPClient returns the client used for native data over ClickHouse's
// HTTP interface: HTTPS with the --tls settings unless --tls=disable, so
// the Basic-auth credentials sent with every request travel inside TLS
// (bug 0006). A TLS client never falls back to plain HTTP.
func newHTTPClient(cfg *config.Config) (*http.Client, error) {
	tlsCfg, err := cfg.TLS.ClientConfig(cfg.Hostname)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	tr.DialContext = cfg.Limits.Rate.Dial(tr.DialContext)
	return &http.Client{Transport: tr}, nil
}

// queryURL is the address of a query with these parameters and the
// settings that limit its load.
func queryURL(cfg *config.Config, params url.Values) string {
	for _, s := range querySettings(cfg.Limits) {
		params.Set(s.name, s.value)
	}
	return httpBaseURL(cfg) + "/?" + params.Encode()
}

// httpBaseURL is the scheme, host and port of ClickHouse's HTTP(S)
// interface for cfg.
func httpBaseURL(cfg *config.Config) string {
	scheme := "http"
	if cfg.TLS.Enabled() {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(cfg.Hostname, strconv.Itoa(cfg.HTTPPort)))
}
